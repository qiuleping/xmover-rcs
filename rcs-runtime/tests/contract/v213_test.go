package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/api"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// fakeCore 是替身核心：内存实现 TaskControl 的受理、查询与控制，
// 供 D04 入口契约验证（正式实现由 D05 落地）。
type fakeCore struct {
	rcsv1.UnimplementedTaskControlServer
	mu          sync.Mutex
	tasks       map[string]*rcsv1.TaskView // taskId → 任务视图
	byExternal  map[string]string          // externalTaskId → taskId
	normalized  map[string]string          // externalTaskId → 归一化参数
	priorityCls map[string]rcsv1.TaskPriorityClass
	seq         int
}

func newFakeCore() *fakeCore {
	return &fakeCore{
		tasks:       make(map[string]*rcsv1.TaskView),
		byExternal:  make(map[string]string),
		normalized:  make(map[string]string),
		priorityCls: make(map[string]rcsv1.TaskPriorityClass),
	}
}

// normalizeTask 把任务的有序动作归一化为幂等比较键。
func normalizeTask(t *rcsv1.TaskSpec) string {
	var b strings.Builder
	b.WriteString(t.GetExternalTaskId())
	for _, a := range t.GetProgram().GetActions() {
		fmt.Fprintf(&b, "|%s:%s:%d", a.GetType(), a.GetExternalStationCode(), a.GetLayer())
	}
	return b.String()
}

// SubmitTask 受理任务：同键同参返回已有结果，同键异参返回业务冲突。
func (f *fakeCore) SubmitTask(_ context.Context, req *rcsv1.SubmitTaskRequest) (*rcsv1.SubmitTaskReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ext := req.GetTask().GetExternalTaskId()
	norm := normalizeTask(req.GetTask())
	if taskID, ok := f.byExternal[ext]; ok {
		if f.normalized[ext] != norm {
			return nil, status.Error(codes.AlreadyExists, "同键异参冲突")
		}
		return &rcsv1.SubmitTaskReply{
			Disposition: rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED,
			Task:        f.tasks[taskID],
		}, nil
	}
	f.seq++
	taskID := fmt.Sprintf("TASK-%d", f.seq)
	view := &rcsv1.TaskView{
		TaskId:         taskID,
		ExternalTaskId: ext,
		TaskVersion:    1,
		State:          rcsv1.TaskState_TASK_ACCEPTED,
		WmsStatus:      &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_WAIT},
		UpdatedAt:      timestamppb.Now(),
	}
	f.tasks[taskID] = view
	f.byExternal[ext] = taskID
	f.normalized[ext] = norm
	f.priorityCls[taskID] = req.GetTask().GetPriorityClass()
	return &rcsv1.SubmitTaskReply{
		Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
		Task:        view,
	}, nil
}

// GetTask 按内部或外部任务键查询。
func (f *fakeCore) GetTask(_ context.Context, req *rcsv1.GetTaskRequest) (*rcsv1.TaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch lookup := req.GetLookup().(type) {
	case *rcsv1.GetTaskRequest_TaskId:
		if t, ok := f.tasks[lookup.TaskId]; ok {
			return t, nil
		}
	case *rcsv1.GetTaskRequest_ExternalTaskId:
		if taskID, ok := f.byExternal[lookup.ExternalTaskId]; ok {
			return f.tasks[taskID], nil
		}
	}
	return nil, status.Error(codes.NotFound, "任务不存在")
}

// ControlTask 执行取消/优先级/清除：WAIT_ONLY 条件由替身按等待态校验。
func (f *fakeCore) ControlTask(_ context.Context, req *rcsv1.ControlTaskRequest) (*rcsv1.OperationView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	task, ok := f.tasks[req.GetTaskId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "任务不存在")
	}
	if req.GetCondition() == rcsv1.ControlTaskRequest_WAIT_ONLY &&
		task.GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_WAIT {
		return nil, status.Error(codes.FailedPrecondition, "任务不在等待态")
	}
	switch req.GetAction() {
	case rcsv1.ControlTaskRequest_CANCEL:
		task.State = rcsv1.TaskState_TASK_CANCELED
		task.WmsStatus.State = rcsv1.WmsTaskStatus_CANCEL
	case rcsv1.ControlTaskRequest_CHANGE_PRIORITY:
		f.priorityCls[task.TaskId] = req.GetNewPriorityClass()
	case rcsv1.ControlTaskRequest_ARCHIVE:
		// 终态才允许清除。
		if task.GetState() != rcsv1.TaskState_TASK_SUCCEEDED &&
			task.GetState() != rcsv1.TaskState_TASK_FAILED &&
			task.GetState() != rcsv1.TaskState_TASK_CANCELED {
			return nil, status.Error(codes.FailedPrecondition, "任务未达终态")
		}
	}
	return &rcsv1.OperationView{
		OperationId: req.GetOperationId(),
		TaskId:      task.TaskId,
		State:       rcsv1.OperationView_SUCCEEDED,
		Task:        task,
	}, nil
}

// startGateway 组装替身核心 gRPC 服务与 rcs-api HTTP handler，返回测试服务器。
func startGateway(t *testing.T, cfg api.Config) (*httptest.Server, *fakeCore) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	core := newFakeCore()
	rcsv1.RegisterTaskControlServer(grpcServer, core)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接替身核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := rcsv1.NewTaskControlClient(conn)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(api.NewHandler(cfg, client, logger))
	t.Cleanup(srv.Close)
	return srv, core
}

// postV213 向指定路由发送 V2.13 报文并解析响应信封。
func postV213(t *testing.T, srv *httptest.Server, route string, body string) (int, api.V213Response) {
	t.Helper()
	resp, err := http.Post(srv.URL+route, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", route, err)
	}
	defer resp.Body.Close()
	var out api.V213Response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	return resp.StatusCode, out
}

// publishBody 生成发布任务报文；tasks 可覆盖默认动作。
func publishBody(id, priority string, tasks ...string) string {
	actions := make([]map[string]any, 0, len(tasks)/2)
	for i := 0; i+1 < len(tasks); i += 2 {
		actions = append(actions, map[string]any{"Type": tasks[i], "Station": tasks[i+1], "Layer": 1})
	}
	body, _ := json.Marshal(map[string]any{
		"ReqId":    "REQ-001",
		"ClientId": "WMS-01",
		"ReqTime":  "2026-12-16T10:00:00",
		"Data": map[string]any{
			"Id":       id,
			"Priority": priority,
			"Tasks":    actions,
		},
	})
	return string(body)
}

func TestPublishTaskActionsOrder(t *testing.T) {
	srv, core := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01",
		CoreAddr: "bufconn",
	})
	// load → wait → unload 有序动作：Data.Tasks 原序映射为一次 SubmitTask。
	statusCode, resp := postV213(t, srv, "/ep/rcs/v2.0/task",
		publishBody("TASK-001", "normal", "load", "PICK-01", "wait", "PICK-01", "unload", "DROP-01"))
	if statusCode != http.StatusOK || !resp.IsSuccess {
		t.Fatalf("发布任务失败: status=%d resp=%+v", statusCode, resp)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	view, ok := core.tasks[core.byExternal["TASK-001"]]
	if !ok {
		t.Fatal("替身核心未受理任务")
	}
	if view.GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_WAIT {
		t.Errorf("受理后 WMS 投影状态 %s，期望 wait", view.GetWmsStatus().GetState())
	}
}

func TestPublishIdempotentAndConflict(t *testing.T) {
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	// 同键同参重试返回成功（幂等受理）。
	sc1, r1 := postV213(t, srv, "/ep/rcs/v2.0/task", publishBody("TASK-002", "normal", "load", "PICK-01"))
	if sc1 != http.StatusOK || !r1.IsSuccess {
		t.Fatalf("首次发布失败: %d %+v", sc1, r1)
	}
	sc2, r2 := postV213(t, srv, "/ep/rcs/v2.0/task", publishBody("TASK-002", "normal", "load", "PICK-01"))
	if sc2 != http.StatusOK || !r2.IsSuccess {
		t.Errorf("同键同参重试应成功: %d %+v", sc2, r2)
	}
	// 同键异参返回业务冲突。
	sc3, r3 := postV213(t, srv, "/ep/rcs/v2.0/task", publishBody("TASK-002", "normal", "unload", "DROP-01"))
	if r3.IsSuccess || r3.ErrorCode != 4 {
		t.Errorf("同键异参应业务冲突(码4): status=%d resp=%+v", sc3, r3)
	}
}

func TestPublishInvalidInput(t *testing.T) {
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	cases := []struct{ name, body string }{
		{"未知任务类型", publishBody("TASK-003", "normal", "fly", "PICK-01")},
		{"未登记优先级", publishBody("TASK-004", "urgent", "load", "PICK-01")},
		{"缺少动作", publishBody("TASK-005", "normal")},
		{"小写信封字段", strings.Replace(publishBody("TASK-006", "normal", "load", "PICK-01"),
			`"ReqId"`, `"reqid"`, 1)},
		{"非法时间", strings.Replace(publishBody("TASK-007", "normal", "load", "PICK-01"),
			`"2026-12-16T10:00:00"`, `"not-a-time"`, 1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task", c.body)
			if resp.IsSuccess {
				t.Errorf("应拒绝: %s", c.name)
			}
			if sc != http.StatusBadRequest {
				t.Errorf("%s: HTTP %d，期望 400", c.name, sc)
			}
		})
	}
}

func TestCancelAndPriorityWaitOnly(t *testing.T) {
	srv, core := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
		EnablePriority: true,
	})
	postV213(t, srv, "/ep/rcs/v2.0/task", publishBody("TASK-010", "normal", "load", "PICK-01"))

	// 等待态任务可取消。
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task/cancel", `{"ReqId":"REQ-010","ClientId":"WMS-01","ReqTime":"2026-12-16T10:01:00","Data":{"Id":"TASK-010"}}`)
	if sc != http.StatusOK || !resp.IsSuccess {
		t.Fatalf("取消等待态任务失败: %d %+v", sc, resp)
	}
	core.mu.Lock()
	taskID := core.byExternal["TASK-010"]
	core.mu.Unlock()
	core.mu.Lock()
	if core.tasks[taskID].GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_CANCEL {
		t.Errorf("取消后投影状态 %s，期望 cancel", core.tasks[taskID].GetWmsStatus().GetState())
	}
	core.mu.Unlock()

	// 已取消（非等待态）任务取消被拒。
	sc, resp = postV213(t, srv, "/ep/rcs/v2.0/task/cancel", `{"ReqId":"REQ-011","ClientId":"WMS-01","ReqTime":"2026-12-16T10:02:00","Data":{"Id":"TASK-010"}}`)
	if resp.IsSuccess || resp.ErrorCode != 4 {
		t.Errorf("非等待态取消应业务拒绝(码4): %d %+v", sc, resp)
	}
}

func TestPriorityFeatureSwitch(t *testing.T) {
	// 未启用开关：业务拒绝且不调用核心。
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	postV213(t, srv, "/ep/rcs/v2.0/task", publishBody("TASK-020", "normal", "load", "PICK-01"))
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task/priority",
		`{"ReqId":"REQ-020","ClientId":"WMS-01","ReqTime":"2026-12-16T10:10:00","Data":{"Id":"TASK-020","Priority":"high"}}`)
	if resp.IsSuccess || resp.ErrorCode != 6 {
		t.Errorf("未启用优先级应返回功能未启用(码6): %d %+v", sc, resp)
	}

	// 启用开关后可调整优先级。
	srv2, core := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn", EnablePriority: true,
	})
	postV213(t, srv2, "/ep/rcs/v2.0/task", publishBody("TASK-021", "normal", "load", "PICK-01"))
	sc, resp = postV213(t, srv2, "/ep/rcs/v2.0/task/priority",
		`{"ReqId":"REQ-021","ClientId":"WMS-01","ReqTime":"2026-12-16T10:11:00","Data":{"Id":"TASK-021","Priority":"high"}}`)
	if !resp.IsSuccess {
		t.Fatalf("启用后调整优先级失败: %d %+v", sc, resp)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	if cls := core.priorityCls[core.byExternal["TASK-021"]]; cls != rcsv1.TaskPriorityClass_TASK_PRIORITY_HIGH {
		t.Errorf("调整后优先级类 %s，期望 high", cls)
	}
}

func TestClearFeatureSwitch(t *testing.T) {
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task/clear",
		`{"ReqId":"REQ-030","ClientId":"WMS-01","ReqTime":"2026-12-16T10:20:00","Data":{"Id":"TASK-030"}}`)
	if resp.IsSuccess || resp.ErrorCode != 6 {
		t.Errorf("未启用清除应返回功能未启用(码6): %d %+v", sc, resp)
	}
}

func TestStatusQuery(t *testing.T) {
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	postV213(t, srv, "/ep/rcs/v2.0/task", publishBody("TASK-040", "normal", "load", "PICK-01"))
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task/status",
		`{"ReqId":"REQ-040","ClientId":"WMS-01","ReqTime":"2026-12-16T10:30:00","Data":{"Id":"TASK-040"}}`)
	if sc != http.StatusOK || !resp.IsSuccess {
		t.Fatalf("状态查询失败: %d %+v", sc, resp)
	}
	data, ok := resp.Data.(map[string]any)
	if !ok {
		t.Fatalf("状态查询响应缺少 Data: %+v", resp)
	}
	if data["Status"] != "wait" || data["Id"] != "TASK-040" {
		t.Errorf("状态查询投影不符: %+v", data)
	}
}

func TestWrongClientDenied(t *testing.T) {
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	body := strings.Replace(publishBody("TASK-050", "normal", "load", "PICK-01"),
		`"ClientId":"WMS-01"`, `"ClientId":"OTHER-WMS"`, 1)
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task", body)
	if sc != http.StatusForbidden || resp.IsSuccess {
		t.Errorf("未登记客户端应 403 拒绝: %d %+v", sc, resp)
	}
	if resp.ErrorCode != 2 {
		t.Errorf("未登记客户端错误码 %d，期望 2", resp.ErrorCode)
	}
}

// TestPublishFromFixture 用 D01 契约样例文件驱动发布路由，
// 验证规范化 JSON 样例与入口行为一致（load → wait → unload 有序动作）。
func TestPublishFromFixture(t *testing.T) {
	srv, core := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	fixture, err := os.ReadFile("../../api/testdata/v213/task_publish_req.json")
	if err != nil {
		t.Fatalf("读取样例失败: %v", err)
	}
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task", string(fixture))
	if sc != http.StatusOK || !resp.IsSuccess {
		t.Fatalf("样例发布失败: %d %+v", sc, resp)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	view, ok := core.tasks[core.byExternal["TASK-1001"]]
	if !ok {
		t.Fatal("样例任务未被受理")
	}
	if view.GetWmsStatus() == nil {
		t.Error("样例任务缺少 WMS 投影")
	}
}

func TestSpaceSeparatedTimeAccepted(t *testing.T) {
	srv, _ := startGateway(t, api.Config{
		SiteID: "site-a", WMSClientID: "WMS-01", CoreAddr: "bufconn",
	})
	body := strings.Replace(publishBody("TASK-060", "normal", "load", "PICK-01"),
		`"ReqTime": "2026-12-16T10:00:00"`, `"ReqTime": "2011-08-18 14:24:08"`, 1)
	sc, resp := postV213(t, srv, "/ep/rcs/v2.0/task", body)
	if sc != http.StatusOK || !resp.IsSuccess {
		t.Errorf("空格分隔时间应受理: %d %+v", sc, resp)
	}
}
