package integration

// AL21-05 插件公共管理补证（真 PostgreSQL + rcs-api HTTP 策略配置入口 + 真实 worker tick）。
//
// 验收口径（doc/01RCS版本需求规划.md §21.3）：四类策略走生产正常入口（HTTP
// PUT /api/v1/sites/{siteId}/policy-configs/{kind}），在途任务切换后版本关联不变；
// 新任务使用新版本；非法参数返回 4xx、不落库、不产生任何发令。
//
// 连接方式：AdminHandler 直接挂真实核心 Service 的 PolicyAdmin 实现（同一进程内
// 服务对象），HTTP 路由、令牌站点校验、参数校验与 copy-forward 全走生产代码；
// worker 使用真实 Scheduler tick 分配车辆并下发订单。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// al21PolicyClient 把进程内核心 Service 适配为 gRPC 客户端形状，供 AdminHandler
// 走与生产一致的 PolicyAdmin 调用路径（不绕过 HTTP 路由与令牌校验）。
type al21PolicyClient struct {
	svc *core.Service
}

// SetPolicyConfig 调用真实核心 PolicyAdmin 写入实现。
func (c al21PolicyClient) SetPolicyConfig(ctx context.Context,
	in *rcsv1.SetPolicyConfigRequest, _ ...grpc.CallOption) (*rcsv1.SetPolicyConfigReply, error) {
	return c.svc.SetPolicyConfig(ctx, in)
}

// GetPolicyConfig 调用真实核心 PolicyAdmin 读取实现。
func (c al21PolicyClient) GetPolicyConfig(ctx context.Context,
	in *rcsv1.GetPolicyConfigRequest, _ ...grpc.CallOption) (*rcsv1.PolicyConfigView, error) {
	return c.svc.GetPolicyConfig(ctx, in)
}

// al21PolicyWrite 是策略写入请求体（与 admin.go 解析字段一致）。
type al21PolicyWrite struct {
	OperationID                   string         `json:"operationId"`
	PolicyID                      string         `json:"policyId"`
	ImplementationVersion         string         `json:"implementationVersion"`
	FallbackPolicyID              string         `json:"fallbackPolicyId"`
	FallbackImplementationVersion string         `json:"fallbackImplementationVersion"`
	Parameters                    map[string]any `json:"parameters,omitempty"`
	Enabled                       bool           `json:"enabled"`
}

// al21PutPolicy 经 HTTP 策略配置入口写入一类策略，返回状态码与响应体。
func al21PutPolicy(t *testing.T, baseURL, kind string, in al21PolicyWrite) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("编码策略请求失败: %v", err)
	}
	req, err := http.NewRequest(http.MethodPut,
		baseURL+"/api/v1/sites/site-a/policy-configs/"+kind, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("构造策略请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer policy-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("策略写入请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	return resp.StatusCode, out
}

// al21PolicyRevision 从写入响应取版本号。
func al21PolicyRevision(t *testing.T, body map[string]any) uint64 {
	t.Helper()
	v, ok := body["policyRevision"].(float64)
	if !ok {
		t.Fatalf("策略写入响应缺少 policyRevision: %v", body)
	}
	return uint64(v)
}

// al21WaitVehicleBinding 等待任务绑定到指定车辆（真实 worker tick 的分配证据）。
func al21WaitVehicleBinding(t *testing.T, testURL, siteID, taskID, vehicleID string, timeout time.Duration) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var got string
		err := conn.QueryRow(context.Background(),
			`SELECT coalesce(assigned_task_id,'') FROM rcs_core.vehicles
			 WHERE site_id=$1 AND vehicle_id=$2`, siteID, vehicleID).Scan(&got)
		if err == nil && got == taskID {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 %s 未在 %v 内绑定到车辆 %s", taskID, timeout, vehicleID)
}

// al21WaitSendAttempt 等待任务产生至少一次发送尝试（证明 worker 真实下发）。
func al21WaitSendAttempt(t *testing.T, testURL, siteID, taskID string, timeout time.Duration) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var n int
		if err := conn.QueryRow(context.Background(),
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			siteID, taskID).Scan(&n); err == nil && n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 %s 未在 %v 内产生发送尝试", taskID, timeout)
}

// TestAL2105PolicyEntryFourKindsSwitchAndReject 四类策略经生产入口切换、在途版本固定、非法参数拒绝。
func TestAL2105PolicyEntryFourKindsSwitchAndReject(t *testing.T) {
	const siteID = "site-a"
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-a")
	seedVehicle(t, testURL, siteID, "V-1", "dom-a", "AGV")
	seedVehicle(t, testURL, siteID, "V-2", "dom-a", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-1", "N-1", "STA-1", 1, "R-1", "cg-1", "STA-1", 1)
	seedGraphEdge(t, testURL, siteID, "E-2", "N-2", "STA-2", 1, "R-2", "cg-2", "STA-2", 1)
	seedResourceAuth(t, testURL, siteID, "R-1", 1, "cg-1")
	seedResourceAuth(t, testURL, siteID, "R-2", 1, "cg-2")
	seedActiveActivation(t, testURL, siteID, "act-al21-05")
	seedMapNodePose(t, testURL, siteID, "act-al21-05", "map-lab", "STA-1", 33, 44)
	seedMapNodePose(t, testURL, siteID, "act-al21-05", "map-lab", "STA-2", 55, 66)

	// 两个替身适配器只用于登记会话与可信位姿；worker 统一用 v1Robot 作为下发端口。
	v1Robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, newActionLedger())
	v2Robot := newFakeRobotAdapter(t, store, siteID, "V-2", "conn-v2", false, newActionLedger())
	reportVehiclePose(t, store, siteID, "V-1", v1Robot.generation, "N-1", "map-lab", 11, 22)
	reportVehiclePose(t, store, siteID, "V-2", v2Robot.generation, "N-2", "map-lab", 77, 88)

	// 生产入口：rcs-api AdminHandler 挂真实 PolicyAdmin 服务。
	handler := api.NewAdminHandler(api.Config{
		SiteID:            siteID,
		PolicyAdminTokens: map[string]string{"policy-token": siteID},
	}, nil, nil, nil, al21PolicyClient{svc: core.NewService(store, siteID)},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	// 初始四类配置（revision 1..4）。
	initial := []struct {
		kind string
		in   al21PolicyWrite
	}{
		{"assignment", al21PolicyWrite{
			OperationID: "al21-init-assignment", PolicyID: "batch.mincost",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.greedy",
			FallbackImplementationVersion: "1.0",
			Parameters:                    map[string]any{"maxCandidatesPerTask": 8.0}, Enabled: true,
		}},
		{"route", al21PolicyWrite{
			OperationID: "al21-init-route", PolicyID: "route.astar",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.dijkstra",
			FallbackImplementationVersion: "1.0", Enabled: true,
		}},
		{"traffic", al21PolicyWrite{
			OperationID: "al21-init-traffic", PolicyID: "traffic.window",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.sequential",
			FallbackImplementationVersion: "1.0", Enabled: true,
		}},
		{"charging", al21PolicyWrite{
			OperationID: "al21-init-charging", PolicyID: "baseline.fixed",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.fixed",
			FallbackImplementationVersion: "1.0",
			Parameters: map[string]any{
				"reserveThreshold": 15.0, "idleThreshold": 60.0,
				"leaveTarget": 90.0, "energyPerTask": 5.0, "predictionError": 1.0,
			},
			Enabled: true,
		}},
	}
	var initRev uint64
	for i, w := range initial {
		code, body := al21PutPolicy(t, srv.URL, w.kind, w.in)
		if code != http.StatusOK {
			t.Fatalf("初始 %s 配置写入应 200，实际 %d body=%v", w.kind, code, body)
		}
		rev := al21PolicyRevision(t, body)
		if rev != uint64(i+1) {
			t.Fatalf("初始 %s 配置应得 revision %d，实际 %d", w.kind, i+1, rev)
		}
		initRev = rev
	}

	// 启动真实 worker tick，让“在途任务”在旧版本下完成分配与发令。
	luaClient := startLuaServer(t, []string{siteID})
	cancel, done := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: v1Robot,
	})
	oldTask := al21SubmitTask(t, store, siteID, "EXT-AL21-05-OLD", "STA-1", "AGV",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)
	al21WaitVehicleBinding(t, testURL, siteID, oldTask, "V-1", 5*time.Second)
	al21WaitSendAttempt(t, testURL, siteID, oldTask, 5*time.Second)
	oldRev := taskPolicyRevision(t, testURL, oldTask)
	if oldRev != initRev {
		t.Fatalf("在途任务应固定初始版本 %d，实际 %d", initRev, oldRev)
	}

	// 四类策略各切一次（revision 5..8），全部经生产 HTTP 入口。
	switches := []struct {
		kind string
		in   al21PolicyWrite
	}{
		{"assignment", al21PolicyWrite{
			OperationID: "al21-switch-assignment", PolicyID: "baseline.greedy",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.greedy",
			FallbackImplementationVersion: "1.0",
			Parameters:                    map[string]any{"maxCandidatesPerTask": 8.0}, Enabled: true,
		}},
		{"route", al21PolicyWrite{
			OperationID: "al21-switch-route", PolicyID: "baseline.dijkstra",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.dijkstra",
			FallbackImplementationVersion: "1.0", Enabled: true,
		}},
		{"traffic", al21PolicyWrite{
			OperationID: "al21-switch-traffic", PolicyID: "baseline.sequential",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.sequential",
			FallbackImplementationVersion: "1.0", Enabled: true,
		}},
		{"charging", al21PolicyWrite{
			OperationID: "al21-switch-charging", PolicyID: "charging.rolling",
			ImplementationVersion: "1.0", FallbackPolicyID: "baseline.fixed",
			FallbackImplementationVersion: "1.0",
			Parameters: map[string]any{
				"reserveThreshold": 15.0, "idleThreshold": 60.0,
				"leaveTarget": 90.0, "energyPerTask": 5.0, "predictionError": 1.0,
			},
			Enabled: true,
		}},
	}
	var latestRev uint64
	for i, w := range switches {
		code, body := al21PutPolicy(t, srv.URL, w.kind, w.in)
		if code != http.StatusOK {
			t.Fatalf("切换 %s 应 200，实际 %d body=%v", w.kind, code, body)
		}
		rev := al21PolicyRevision(t, body)
		if rev != initRev+uint64(i+1) {
			t.Fatalf("切换 %s 应得 revision %d，实际 %d", w.kind, initRev+uint64(i+1), rev)
		}
		latestRev = rev
	}

	// 在途任务关联不变；最新版本四类配置齐全且都是新实现。
	if got := taskPolicyRevision(t, testURL, oldTask); got != oldRev {
		t.Fatalf("四类切换后在途任务版本不得变化：%d → %d", oldRev, got)
	}
	var binding string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT coalesce(assigned_task_id,'') FROM rcs_core.vehicles
		 WHERE site_id=$1 AND vehicle_id='V-1'`, siteID).Scan(&binding); err != nil {
		t.Fatalf("读取在途任务绑定失败: %v", err)
	}
	if binding != oldTask {
		t.Fatalf("四类切换后在途任务绑定不得变化，实际 %q", binding)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.policy_runtime_configs
		 WHERE site_id=$1 AND policy_revision=$2`, siteID, latestRev); n != 4 {
		t.Fatalf("最新版本应含四类配置，实际 %d", n)
	}
	for kind, policyID := range map[string]string{
		"assignment": "baseline.greedy", "route": "baseline.dijkstra",
		"traffic": "baseline.sequential", "charging": "charging.rolling",
	} {
		var got string
		if err := pgxMustConn(t, testURL).QueryRow(ctx,
			`SELECT policy_id FROM rcs_core.policy_runtime_configs
			 WHERE site_id=$1 AND policy_revision=$2 AND policy_kind=$3`,
			siteID, latestRev, kind).Scan(&got); err != nil {
			t.Fatalf("读取 %s 最新配置失败: %v", kind, err)
		}
		if got != policyID {
			t.Fatalf("%s 最新策略应为 %s，实际 %s", kind, policyID, got)
		}
	}

	// 新任务用新版本，并由真实 worker tick 分配/发令。
	newTask := al21SubmitTask(t, store, siteID, "EXT-AL21-05-NEW", "STA-2", "AGV",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)
	al21WaitVehicleBinding(t, testURL, siteID, newTask, "V-2", 5*time.Second)
	al21WaitSendAttempt(t, testURL, siteID, newTask, 5*time.Second)
	if got := taskPolicyRevision(t, testURL, newTask); got != latestRev {
		t.Fatalf("新任务应使用最新版本 %d，实际 %d", latestRev, got)
	}

	// 停止 worker 后核对非法参数：4xx、无版本推进、无幂等账本、零发令。
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("worker 未在限时内停止")
	}
	sendsBefore := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID)
	code, body := al21PutPolicy(t, srv.URL, "assignment", al21PolicyWrite{
		OperationID: "al21-invalid-assignment", PolicyID: "batch.mincost",
		ImplementationVersion: "1.0", FallbackPolicyID: "baseline.greedy",
		FallbackImplementationVersion: "1.0",
		Parameters:                    map[string]any{"maxCandidatesPerTask": 0.0}, Enabled: true,
	})
	if code < 400 || code >= 500 {
		t.Fatalf("非法参数应返回 4xx，实际 %d body=%v", code, body)
	}
	if reason, _ := body["reason"].(string); reason != "" && reason != "INVALID_PARAMS" {
		t.Fatalf("非法参数原因应为 INVALID_PARAMS，实际 %v", body)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.policy_config_operations
		 WHERE site_id=$1 AND operation_id='al21-invalid-assignment'`, siteID); n != 0 {
		t.Fatalf("非法参数不得写入幂等账本，实际 %d 条", n)
	}
	var head int64
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT current_revision FROM rcs_core.policy_revision_head WHERE site_id=$1`,
		siteID).Scan(&head); err != nil {
		t.Fatalf("读取策略版本头失败: %v", err)
	}
	if uint64(head) != latestRev {
		t.Fatalf("非法参数不得推进策略版本：应保持 %d，实际 %d", latestRev, head)
	}
	time.Sleep(200 * time.Millisecond)
	if after := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); after != sendsBefore {
		t.Fatalf("非法参数不得产生任何发令：发送尝试应保持 %d，实际 %d", sendsBefore, after)
	}
}
