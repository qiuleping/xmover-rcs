package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/api"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// fakeWMS 记录回调请求并按可配置策略响应，模拟 WMS 回执。
type fakeWMS struct {
	mu       sync.Mutex
	requests []map[string]any // 收到的回调请求体
	handler  func(w http.ResponseWriter, r *http.Request)
}

func newFakeWMS(handler func(w http.ResponseWriter, r *http.Request)) *fakeWMS {
	return &fakeWMS{handler: handler}
}

func (f *fakeWMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	f.handler(w, r)
}

// count 返回收到的请求数。
func (f *fakeWMS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// last 返回最近一次请求体。
func (f *fakeWMS) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return nil
	}
	return f.requests[len(f.requests)-1]
}

// waitRequests 轮询等待 WMS 收到 n 个回调。
func waitRequests(t *testing.T, wms *fakeWMS, n int, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if wms.count() >= n {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// startCallbackEnv 启动真 core、假 WMS 与回传工作者（status 回调必启）。
// 返回任务客户端、WMS 记录器、回调客户端与测试库连接串。
func startCallbackEnv(t *testing.T, enableResourceCtrl bool,
	wmsHandler func(w http.ResponseWriter, r *http.Request)) (rcsv1.TaskControlClient, *fakeWMS, rcsv1.CallbackOutboxClient, string, context.CancelFunc) {
	t.Helper()
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")

	wms := newFakeWMS(wmsHandler)
	wmsServer := httptest.NewServer(wms)
	t.Cleanup(wmsServer.Close)

	workerCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	worker := api.NewOutboxWorker(callbackClient, api.CallbackConfig{
		SiteID:             "site-a",
		StatusURL:          wmsServer.URL + "/external/v2.0/task/status",
		ResourceURL:        wmsServer.URL + "/external/v2.0/resource/ctrl",
		ClientID:           "RCS-01",
		EnableResourceCtrl: enableResourceCtrl,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go worker.Run(workerCtx)
	return taskClient, wms, callbackClient, testURL, cancel
}

// ackHandler 返回成功回执。
func ackHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"IsSuccess":true,"ReqId":"","ErrorCode":0,"Message":"","Data":null}`)
}

// rejectHandler 返回 2xx + IsSuccess:false 的业务拒绝。
func rejectHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"IsSuccess":false,"ReqId":"","ErrorCode":1,"Message":"业务拒绝","Data":null}`)
}

// TestCallbackDelivered 验证回传成功闭环：受理 → 自动回调 → 事件确认送达。
func TestCallbackDelivered(t *testing.T) {
	ctx := context.Background()
	taskClient, wms, callbackClient, _, _ := startCallbackEnv(t, false, ackHandler)

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	if !waitRequests(t, wms, 1, 5*time.Second) {
		t.Fatal("未收到状态回调")
	}
	req := wms.last()
	data, _ := req["Data"].(map[string]any)
	if data["Status"] != "wait" || data["Id"] != "T-CB-1" {
		t.Errorf("回调 Data 不符: %+v", data)
	}
	if req["ClientId"] != "RCS-01" {
		t.Errorf("回调 ClientId %v，期望 RCS-01", req["ClientId"])
	}
	// 事件已确认送达：再次领取无事件。
	reply, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), WorkerId: "w", DestinationId: "site-a", Limit: 10,
	})
	if err != nil {
		t.Fatalf("领取失败: %v", err)
	}
	if len(reply.GetEvents()) != 0 {
		t.Errorf("送达后仍可领取 %d 个事件", len(reply.GetEvents()))
	}
}

// TestCallbackBusinessRejectRetry 验证 2xx+IsSuccess:false 触发重试，
// 重投保留 ReqId/ReqTime，最终成功送达且尝试号递增。
func TestCallbackBusinessRejectRetry(t *testing.T) {
	ctx := context.Background()
	var calls int
	var mu sync.Mutex
	taskClient, wms, _, testURL, _ := startCallbackEnv(t, false, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			rejectHandler(w, nil)
			return
		}
		ackHandler(w, nil)
	})

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-2", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	// 第一次业务拒绝后按退避重试，第二次成功。
	if !waitRequests(t, wms, 2, 10*time.Second) {
		t.Fatalf("重试未发生，已收到 %d 次", wms.count())
	}
	// 重投保留原 ReqId 与 ReqTime。
	if wms.count() < 2 {
		t.Fatalf("回调次数 %d，期望至少 2", wms.count())
	}
	first, second := wms.requests[0], wms.requests[1]
	if first["ReqId"] != second["ReqId"] {
		t.Errorf("重投 ReqId 变化: %v != %v", first["ReqId"], second["ReqId"])
	}
	if first["ReqTime"] != second["ReqTime"] {
		t.Errorf("重投 ReqTime 变化: %v != %v", first["ReqTime"], second["ReqTime"])
	}
	// 尝试号递增：等待送达后从核心核实至少重试过一次。
	time.Sleep(500 * time.Millisecond)
	conn := pgxMustConn(t, testURL)
	var attempt int32
	_ = conn.QueryRow(ctx,
		`SELECT delivery_attempt FROM rcs_core.outbox WHERE payload::text LIKE '%T-CB-2%'`).Scan(&attempt)
	if attempt < 2 {
		t.Errorf("投递尝试号 %d，期望至少 2", attempt)
	}
}

// TestCallbackInvalidResponse 验证非法回执触发可重试失败。
func TestCallbackInvalidResponse(t *testing.T) {
	ctx := context.Background()
	taskClient, wms, callbackClient, _, _ := startCallbackEnv(t, false, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `not-json`)
	})
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-3", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	if !waitRequests(t, wms, 1, 5*time.Second) {
		t.Fatal("未收到回调")
	}
	// 非法回执按可重试失败处理：事件未送达（仍在退避中）。
	reply, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), WorkerId: "w", DestinationId: "site-a", Limit: 10,
	})
	if err != nil {
		t.Fatalf("领取失败: %v", err)
	}
	if len(reply.GetEvents()) != 0 {
		t.Errorf("非法回执后事件仍可领取（应被退避拦截）: %d", len(reply.GetEvents()))
	}
}

// TestLeaseExpiryAndStaleToken 验证租约过期重领与旧租约确认被拒。
func TestLeaseExpiryAndStaleToken(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	conn := pgxMustConn(t, testURL)

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-4", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}

	// 第一次领取（租约有效期内）。
	reply1, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), WorkerId: "w1", DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(reply1.GetEvents()) == 0 {
		t.Fatalf("首次领取失败: %v %+v", err, reply1)
	}
	ev1 := reply1.GetEvents()[0]
	staleToken := ev1.GetLeaseToken()

	// 模拟租约到期后另一工作者重领。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.outbox SET lease_expires_at=now()-interval '1 second'
		 WHERE lease_token=$1`, staleToken); err != nil {
		t.Fatalf("模拟租约到期失败: %v", err)
	}
	reply2, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R3"), WorkerId: "w2", DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(reply2.GetEvents()) == 0 {
		t.Fatalf("租约过期重领失败: %v %+v", err, reply2)
	}
	// 旧租约确认被拒（旧租约不能修改结果）。
	_, err = callbackClient.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R4"), WorkerId: "w1",
		EventId: ev1.GetEvent().GetEventId(), LeaseToken: staleToken,
		Outcome: rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("旧租约确认应被拒(LEASE_EXPIRED)，实际 %v", err)
	}
	// 新租约确认成功。
	if _, err := callbackClient.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R5"), WorkerId: "w2",
		EventId: ev1.GetEvent().GetEventId(), LeaseToken: reply2.GetEvents()[0].GetLeaseToken(),
		Outcome: rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
	}); err != nil {
		t.Errorf("新租约确认失败: %v", err)
	}
}

// TestSlowCallbackInboundAvailable 验证慢回调期间入站受理仍可用。
func TestSlowCallbackInboundAvailable(t *testing.T) {
	ctx := context.Background()
	taskClient, wms, _, _, _ := startCallbackEnv(t, false, func(w http.ResponseWriter, r *http.Request) {
		// 阻塞回调模拟慢 WMS。
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
		ackHandler(w, nil)
	})
	// 回调被阻塞的同时入站任务受理必须成功。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-5", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("慢回调期间入站受理失败: %v", err)
	}
	if !waitRequests(t, wms, 1, 5*time.Second) {
		t.Fatal("慢回调未最终送达")
	}
}

// TestResourceControlDisabled 验证资源控制回传未启用时不做网络调用。
func TestResourceControlDisabled(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	wms := newFakeWMS(ackHandler)
	wmsServer := httptest.NewServer(wms)
	t.Cleanup(wmsServer.Close)
	workerCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	worker := api.NewOutboxWorker(callbackClient, api.CallbackConfig{
		SiteID: "site-a", StatusURL: wmsServer.URL + "/status",
		ResourceURL: wmsServer.URL + "/resource", ClientID: "RCS-01",
		EnableResourceCtrl: false,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go worker.Run(workerCtx)

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-6", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	// 手工注入资源控制事件（D13 起由核心按开关产生）。
	conn := pgxMustConn(t, testURL)
	payload := `{"eventId":"res-1","siteId":"site-a","taskId":"t","externalTaskId":"T-CB-6","taskVersion":1,` +
		`"occurredAt":"2026-12-16T10:00:00Z","resourceControl":{"operator":"RCS","resourceType":"LOCATION",` +
		`"externalResourceId":"A-01-01","action":"OCCUPIED"}}`
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.outbox (site_id, destination_id, event_key, payload)
		 VALUES ('site-a','site-a','res-1',$1)`,
		payload); err != nil {
		t.Fatalf("注入资源控制事件失败: %v", err)
	}
	// 资源控制事件未启用：应转待处置且不产生网络调用。
	time.Sleep(2 * time.Second)
	if wms.count() != 1 {
		t.Errorf("未启用资源控制回传产生 %d 次调用（应仅状态回调 1 次）", wms.count())
	}
	// 事件进入 review（待处置）。
	var statusText string
	_ = conn.QueryRow(ctx,
		`SELECT status FROM rcs_core.outbox WHERE payload::text LIKE '%res-1%'`).Scan(&statusText)
	if statusText != "review" {
		t.Errorf("资源控制事件状态 %s，期望 review", statusText)
	}
}

// TestCallbackTimeout 验证回调超时触发可重试失败。
func TestCallbackTimeout(t *testing.T) {
	ctx := context.Background()
	taskClient, wms, callbackClient, _, _ := startCallbackEnv(t, false, func(w http.ResponseWriter, r *http.Request) {
		// 超过工作者 5s 超时。
		select {
		case <-time.After(7 * time.Second):
		case <-r.Context().Done():
		}
		ackHandler(w, nil)
	})
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CB-7", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	// 超时后回调失败，事件未送达（退避重试中）。
	if !waitRequests(t, wms, 1, 8*time.Second) {
		t.Fatal("回调未到达 WMS")
	}
	reply, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), WorkerId: "w", DestinationId: "site-a", Limit: 10,
	})
	if err != nil {
		t.Fatalf("领取失败: %v", err)
	}
	if len(reply.GetEvents()) != 0 {
		t.Errorf("超时后事件应处于退避中不可领取")
	}
}

// TestGatewayRestartResumesOutbox 验证网关重启后的 Outbox 续投（D06 完成条件"重启"注入项，A17 证据）：
// 事件被领取后在途时网关中止（投递结果未登记），租约到期后重启的网关按原 ReqId/ReqTime/负载
// 续投并确认送达；受理数与动作只发生一次。
func TestGatewayRestartResumesOutbox(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	conn := pgxMustConn(t, testURL)

	// 慢 WMS：收到请求后阻塞 3 秒，保证首次投递在领取后仍处于在途状态。
	wms := newFakeWMS(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
		ackHandler(w, nil)
	})
	wmsServer := httptest.NewServer(wms)
	t.Cleanup(wmsServer.Close)
	statusURL := wmsServer.URL + "/external/v2.0/task/status"

	// 网关 A：领取事件并投递（在途）。
	workerACtx, cancelA := context.WithCancel(ctx)
	workerA := api.NewOutboxWorker(callbackClient, api.CallbackConfig{
		SiteID: "site-a", StatusURL: statusURL, ClientID: "RCS-01", EnableResourceCtrl: false,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go workerA.Run(workerACtx)

	// 受理任务（只受理一次），Outbox 生成待投递事件。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-RST", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	var taskCount int
	_ = conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.tasks WHERE external_task_id='T-RST'`).Scan(&taskCount)
	if taskCount != 1 {
		t.Fatalf("受理任务数 %d，期望 1", taskCount)
	}

	// 等待事件被领取（进入 claimed 且带租约）。
	var leaseToken string
	if !waitFor(t, 5*time.Second, func() bool {
		err := conn.QueryRow(ctx,
			`SELECT lease_token FROM rcs_core.outbox
			 WHERE site_id='site-a' AND payload::text LIKE '%T-RST%' AND lease_token IS NOT NULL`).Scan(&leaseToken)
		return err == nil
	}) {
		t.Fatal("事件未被领取（未产生租约）")
	}

	// 模拟网关 A 重启：中止工作者。在途投递的 RecordDelivery 因上下文取消而失败，
	// 事件保持 claimed（租约未登记结果）。
	cancelA()
	if !waitFor(t, 6*time.Second, func() bool {
		var st string
		_ = conn.QueryRow(ctx,
			`SELECT status FROM rcs_core.outbox WHERE lease_token=$1`, leaseToken).Scan(&st)
		return st == "claimed"
	}) {
		t.Fatalf("重启前事件应保持 claimed（在途投递未登记）")
	}
	// 租约到期：模拟网关停机时间超过租约时长（D06 租约语义）。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.outbox SET lease_expires_at=now()-interval '1 second' WHERE lease_token=$1`, leaseToken); err != nil {
		t.Fatalf("模拟租约到期失败: %v", err)
	}

	// 网关 B（重启后的网关）：重新领取并续投。
	workerBCtx, cancelB := context.WithCancel(ctx)
	t.Cleanup(cancelB)
	workerB := api.NewOutboxWorker(callbackClient, api.CallbackConfig{
		SiteID: "site-a", StatusURL: statusURL, ClientID: "RCS-01", EnableResourceCtrl: false,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go workerB.Run(workerBCtx)

	// 续投送达：事件转 delivered，且按原 ReqId/ReqTime/负载续投。
	if !waitFor(t, 10*time.Second, func() bool {
		var st string
		_ = conn.QueryRow(ctx,
			`SELECT status FROM rcs_core.outbox WHERE site_id='site-a' AND payload::text LIKE '%T-RST%'`).Scan(&st)
		return st == "delivered"
	}) {
		var st string
		_ = conn.QueryRow(ctx,
			`SELECT status FROM rcs_core.outbox WHERE site_id='site-a' AND payload::text LIKE '%T-RST%'`).Scan(&st)
		t.Fatalf("重启后事件未送达，当前状态 %s", st)
	}
	// WMS 收到两次回调（首次在途 + 重启后续投）。
	if wms.count() < 2 {
		t.Fatalf("WMS 回调次数 %d，期望至少 2（在途 + 续投）", wms.count())
	}
	first, second := wms.requests[0], wms.requests[1]
	if first["ReqId"] != second["ReqId"] {
		t.Errorf("续投 ReqId 变化: %v != %v", first["ReqId"], second["ReqId"])
	}
	if first["ReqTime"] != second["ReqTime"] {
		t.Errorf("续投 ReqTime 变化: %v != %v", first["ReqTime"], second["ReqTime"])
	}
	// 负载一致：同一任务同一状态。
	for i, req := range []map[string]any{first, second} {
		data, _ := req["Data"].(map[string]any)
		if data["Id"] != "T-RST" || data["Status"] != "wait" {
			t.Errorf("第 %d 次回调负载不符: %+v", i+1, data)
		}
	}
	// 投递尝试号递增（首次领取 1，重启续投 2）。
	var attempt int32
	_ = conn.QueryRow(ctx,
		`SELECT delivery_attempt FROM rcs_core.outbox WHERE site_id='site-a' AND payload::text LIKE '%T-RST%'`).Scan(&attempt)
	if attempt != 2 {
		t.Errorf("投递尝试号 %d，期望 2（首次领取 + 重启续投）", attempt)
	}
}

// TestOutboxProjectionOrderBlocksLaterVersion 验证同目的端同任务按投影版本约束队首（Q05）：
// 前序事件处于退避或租约中时后续版本不出队；不同任务不受阻塞；前序送达后后续版本按序出队。
func TestOutboxProjectionOrderBlocksLaterVersion(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	conn := pgxMustConn(t, testURL)

	// 受理任务生成投影版本 1 的状态事件。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-ORD", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	var ev1Key string
	if err := conn.QueryRow(ctx,
		`SELECT event_key FROM rcs_core.outbox
		 WHERE site_id='site-a' AND payload::text LIKE '%T-ORD%' ORDER BY event_id LIMIT 1`).Scan(&ev1Key); err != nil {
		t.Fatalf("查询首事件失败: %v", err)
	}

	// 领取并登记可重试失败：事件进入退避（retry_at 在未来）。
	claim1, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), ClaimId: "claim-ord-1", WorkerId: "w1",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(claim1.GetEvents()) == 0 {
		t.Fatalf("首次领取失败: %v %+v", err, claim1)
	}
	ev1 := claim1.GetEvents()[0]
	if ev1.GetEvent().GetEventId() != ev1Key {
		t.Fatalf("首事件键 %s，期望 %s", ev1.GetEvent().GetEventId(), ev1Key)
	}
	if _, err := callbackClient.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R3"), WorkerId: "w1", EventId: ev1Key,
		LeaseToken: ev1.GetLeaseToken(), Outcome: rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE,
		Reason: &rcsv1.Issue{Message: "模拟 WMS 拒绝"},
	}); err != nil {
		t.Fatalf("登记重试失败: %v", err)
	}

	// 注入同任务投影版本 2 的事件（后续版本，负载沿用首事件并替换事件 ID）。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.outbox (site_id, destination_id, event_key, task_id, projection_version, payload)
		 SELECT site_id, destination_id, 'ev-ord-v2', task_id, 2,
		        jsonb_set(payload, '{eventId}', '"ev-ord-v2"')
		 FROM rcs_core.outbox WHERE event_key=$1`, ev1Key); err != nil {
		t.Fatalf("注入后续版本事件失败: %v", err)
	}

	// 版本 1 处于退避时：并行领取不得拿到版本 2（防同任务状态回调乱序）。
	blocked, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R4"), ClaimId: "claim-ord-2", WorkerId: "w2",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil {
		t.Fatalf("并行领取失败: %v", err)
	}
	if len(blocked.GetEvents()) != 0 {
		t.Fatalf("前序退避中后续版本出队（乱序）: %d 个事件", len(blocked.GetEvents()))
	}

	// 不同任务的事件不受同任务阻塞影响。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R5"),
		Task:    taskSpec("T-ORD-OTHER", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理其他任务失败: %v", err)
	}
	other, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R6"), ClaimId: "claim-ord-3", WorkerId: "w2",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(other.GetEvents()) != 1 {
		t.Fatalf("其他任务应可领取: %v %+v", err, other)
	}
	if other.GetEvents()[0].GetEvent().GetExternalTaskId() != "T-ORD-OTHER" {
		t.Errorf("领取到错误任务事件: %+v", other.GetEvents()[0].GetEvent())
	}
	if _, err := callbackClient.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R7"), WorkerId: "w2",
		EventId:    other.GetEvents()[0].GetEvent().GetEventId(),
		LeaseToken: other.GetEvents()[0].GetLeaseToken(),
		Outcome:    rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
	}); err != nil {
		t.Fatalf("确认其他任务失败: %v", err)
	}

	// 解除版本 1 退避后：只领取版本 1（版本 2 仍被队首阻塞）。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.outbox SET retry_at=NULL WHERE event_key=$1`, ev1Key); err != nil {
		t.Fatalf("解除退避失败: %v", err)
	}
	head, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R8"), ClaimId: "claim-ord-4", WorkerId: "w2",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(head.GetEvents()) != 1 || head.GetEvents()[0].GetEvent().GetEventId() != ev1Key {
		t.Fatalf("应仅领取版本 1: %v %+v", err, head)
	}
	// 版本 1 在租约中但仍未送达：版本 2 继续阻塞。
	still, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R9"), ClaimId: "claim-ord-5", WorkerId: "w3",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(still.GetEvents()) != 0 {
		t.Fatalf("版本 1 租约中时版本 2 不应出队: %v %+v", err, still)
	}
	// 版本 1 确认送达后版本 2 才可领取。
	if _, err := callbackClient.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R10"), WorkerId: "w2",
		EventId: ev1Key, LeaseToken: head.GetEvents()[0].GetLeaseToken(),
		Outcome: rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
	}); err != nil {
		t.Fatalf("确认版本 1 失败: %v", err)
	}
	next, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R11"), ClaimId: "claim-ord-6", WorkerId: "w3",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(next.GetEvents()) != 1 || next.GetEvents()[0].GetEvent().GetEventId() != "ev-ord-v2" {
		t.Fatalf("版本 1 送达后应领取版本 2: %v %+v", err, next)
	}
}

// TestOutboxLeaseExpiryWithoutTakeoverRejected 验证租约到期但未被接管时确认被拒（Q05）：
// 同凭据在租约到期后不能再修改投递状态，事件保持 claimed 等待重新领取。
func TestOutboxLeaseExpiryWithoutTakeoverRejected(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	conn := pgxMustConn(t, testURL)

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-EXP", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	claim, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), ClaimId: "claim-exp-1", WorkerId: "w1",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(claim.GetEvents()) == 0 {
		t.Fatalf("领取失败: %v %+v", err, claim)
	}
	ev := claim.GetEvents()[0]
	// 仅租约到期、尚无其他工作者接管（租约令牌未变化）。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.outbox SET lease_expires_at=now()-interval '1 second'
		 WHERE event_key=$1`, ev.GetEvent().GetEventId()); err != nil {
		t.Fatalf("模拟租约到期失败: %v", err)
	}
	_, err = callbackClient.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R3"), WorkerId: "w1",
		EventId: ev.GetEvent().GetEventId(), LeaseToken: ev.GetLeaseToken(),
		Outcome: rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("过期未接管确认应被拒(LEASE_EXPIRED)，实际 %v", err)
	}
	var st string
	var leased int
	_ = conn.QueryRow(ctx,
		`SELECT status, (lease_token IS NOT NULL)::int FROM rcs_core.outbox WHERE event_key=$1`,
		ev.GetEvent().GetEventId()).Scan(&st, &leased)
	if st != "claimed" || leased != 1 {
		t.Errorf("过期确认不应改变事件状态: status=%s lease=%d", st, leased)
	}
}

// TestOutboxAckReplayStable 验证确认响应丢失后的重复确认（Q05 回归）：
// 首次确认成功后原凭据重复确认返回稳定 DELIVERED，不再因租约为空报 Unknown。
func TestOutboxAckReplayStable(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	conn := pgxMustConn(t, testURL)

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-REPLAY", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	claim, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), ClaimId: "claim-replay-1", WorkerId: "w1",
		DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(claim.GetEvents()) == 0 {
		t.Fatalf("领取失败: %v %+v", err, claim)
	}
	ev := claim.GetEvents()[0]
	req := &rcsv1.RecordDeliveryRequest{
		Context: ctxSite("site-a", "R3"), WorkerId: "w1",
		EventId: ev.GetEvent().GetEventId(), LeaseToken: ev.GetLeaseToken(),
		Outcome: rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
	}
	first, err := callbackClient.RecordDelivery(ctx, req)
	if err != nil || first.GetState() != rcsv1.RecordDeliveryReply_DELIVERED {
		t.Fatalf("首次确认失败: %v %+v", err, first)
	}
	// 原凭据重复确认：返回稳定 DELIVERED（此前因 NULL 租约扫描失败报 Unknown）。
	second, err := callbackClient.RecordDelivery(ctx, req)
	if err != nil {
		t.Fatalf("重复确认应稳定返回，实际 %v", err)
	}
	if second.GetState() != rcsv1.RecordDeliveryReply_DELIVERED {
		t.Errorf("重复确认状态 %v，期望 DELIVERED", second.GetState())
	}
	var st string
	_ = conn.QueryRow(ctx,
		`SELECT status FROM rcs_core.outbox WHERE event_key=$1`, ev.GetEvent().GetEventId()).Scan(&st)
	if st != "delivered" {
		t.Errorf("重复确认后状态 %s，期望 delivered", st)
	}
}

// TestOutboxClaimReplayByClaimID 验证同一 claimId 在租约有效期内重放返回原租约（Q05）：
// 领取响应丢失后按原 claimId 查询得到同一 leaseToken 与尝试号；租约到期后按新领取处理。
func TestOutboxClaimReplayByClaimID(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, testURL := startCore(t, "site-a")
	conn := pgxMustConn(t, testURL)

	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CLAIM", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	claimReq := &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R2"), ClaimId: "claim-replay-id",
		WorkerId: "w1", DestinationId: "site-a", Limit: 10,
	}
	first, err := callbackClient.ClaimEvents(ctx, claimReq)
	if err != nil || len(first.GetEvents()) != 1 {
		t.Fatalf("首次领取失败: %v %+v", err, first)
	}
	// 原 claimId 重放：返回同一租约与尝试号，不递增尝试次数。
	replay, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R3"), ClaimId: "claim-replay-id",
		WorkerId: "w1", DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(replay.GetEvents()) != 1 {
		t.Fatalf("claimId 重放失败: %v %+v", err, replay)
	}
	if replay.GetEvents()[0].GetLeaseToken() != first.GetEvents()[0].GetLeaseToken() {
		t.Errorf("重放租约令牌变化: %s != %s",
			replay.GetEvents()[0].GetLeaseToken(), first.GetEvents()[0].GetLeaseToken())
	}
	if replay.GetEvents()[0].GetDeliveryAttempt() != 1 {
		t.Errorf("重放尝试号 %d，期望 1", replay.GetEvents()[0].GetDeliveryAttempt())
	}
	var attempt int32
	_ = conn.QueryRow(ctx,
		`SELECT delivery_attempt FROM rcs_core.outbox WHERE event_key=$1`,
		first.GetEvents()[0].GetEvent().GetEventId()).Scan(&attempt)
	if attempt != 1 {
		t.Errorf("重放后投递尝试号 %d，期望 1（不重复递增）", attempt)
	}
	// 租约到期后同 claimId 按新领取处理：新租约、尝试号递增。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.outbox SET lease_expires_at=now()-interval '1 second'
		 WHERE event_key=$1`, first.GetEvents()[0].GetEvent().GetEventId()); err != nil {
		t.Fatalf("模拟租约到期失败: %v", err)
	}
	reclaimed, err := callbackClient.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R4"), ClaimId: "claim-replay-id",
		WorkerId: "w1", DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(reclaimed.GetEvents()) != 1 {
		t.Fatalf("到期后重新领取失败: %v %+v", err, reclaimed)
	}
	if reclaimed.GetEvents()[0].GetLeaseToken() == first.GetEvents()[0].GetLeaseToken() {
		t.Errorf("租约到期后应分配新租约")
	}
	if reclaimed.GetEvents()[0].GetDeliveryAttempt() != 2 {
		t.Errorf("到期重领尝试号 %d，期望 2", reclaimed.GetEvents()[0].GetDeliveryAttempt())
	}
}
