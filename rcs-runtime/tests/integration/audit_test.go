package integration

// D17 身份、审计与可观测性集成测试（真 PG + bufconn 互联）：操作审计记录与
// 按 ID 查询（受理/控制/发布/交接/补偿）、越权调用拒绝并审计、运维接口
// （监控链路/回传积压/诊断缺样/业务影响）、配置服务与运维节点失联时关键流程继续。

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// startCoreOps 启动真核心（含 OpsStatus）并返回任务/发布/运维/回传客户端与测试库连接串。
func startCoreOps(t *testing.T, siteID string) (rcsv1.TaskControlClient, rcsv1.ReleaseActivationClient,
	rcsv1.OpsStatusClient, rcsv1.CallbackOutboxClient, string) {
	t.Helper()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	svc := core.NewService(store, siteID)
	rcsv1.RegisterTaskControlServer(gs, svc)
	rcsv1.RegisterCallbackOutboxServer(gs, svc)
	rcsv1.RegisterReleaseActivationServer(gs, svc)
	rcsv1.RegisterDeviceEventsServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewTaskControlClient(conn), rcsv1.NewReleaseActivationClient(conn),
		rcsv1.NewOpsStatusClient(conn), rcsv1.NewCallbackOutboxClient(conn), testURL
}

// startCoreStore 返回核心存储（交接/补偿登记直调用）。
func startCoreStore(t *testing.T, testURL string) *core.Store {
	t.Helper()
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	return store
}

// TestD17AuditOperationsAndQuery 受理/控制/发布/交接/补偿审计记录与按 ID 查询。
func TestD17AuditOperationsAndQuery(t *testing.T) {
	ctx := context.Background()
	taskClient, releaseClient, opsClient, _, testURL := startCoreOps(t, "site-a")
	store := startCoreStore(t, testURL)

	// 受理：任务提交落审计（操作者/对象/结果）。
	submitReq := &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a", RequestId: "REQ-AUDIT-1"},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "wms-1"},
		Task:    taskSpec("T-AUDIT-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}
	rep, err := taskClient.SubmitTask(ctx, submitReq)
	if err != nil || rep.GetTask().GetTaskId() == "" {
		t.Fatalf("受理失败: %v %v", err, rep)
	}
	taskID := rep.GetTask().GetTaskId()

	// 控制：取消任务落审计。
	if _, err := taskClient.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     &rcsv1.RequestContext{SiteId: "site-a", RequestId: "REQ-AUDIT-2"},
		Actor:       &rcsv1.BusinessActor{PrincipalId: "operator-li"},
		OperationId: "op-cancel-1", TaskId: taskID,
		Action: rcsv1.ControlTaskRequest_CANCEL,
	}); err != nil {
		t.Fatalf("取消任务失败: %v", err)
	}

	// 发布激活：登记激活落审计（发布人身份）；D09-1 起需真实制品完成执行域投影。
	manifest := seedReleaseArtifacts(t, pgxMustConn(t, testURL), "rel-audit-1")
	activateReq := &rcsv1.ActivateReleaseRequest{
		Context:      &rcsv1.RequestContext{SiteId: "site-a", RequestId: "REQ-AUDIT-3"},
		ActivationId: "act-audit-1", ReleaseId: "rel-audit-1",
		Manifest: manifest, RequestedBy: &rcsv1.BusinessActor{PrincipalId: "operator-zhang"},
	}
	if _, err := releaseClient.ActivateRelease(ctx, activateReq); err != nil {
		t.Fatalf("发布激活失败: %v", err)
	}

	// 交接与补偿：登记落审计。
	h, err := store.RegisterHandover(ctx, &core.HandoverInput{
		SiteID: "site-a", TaskID: taskID, StepID: "S1", LoadID: "L-AUDIT",
		Outcome: int32(rcsv1.HandoverResult_CONFIRMED), OccurredAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("登记交接失败: %v", err)
	}
	if _, err := store.RegisterCompensation(ctx, "site-a", taskID,
		"CMD-AUDIT", "operator-li", "人工接管补偿"); err != nil {
		t.Fatalf("登记补偿失败: %v", err)
	}

	// 按请求 ID 审计：受理记录含操作者/对象/结果。
	reply, err := opsClient.QueryAuditLog(ctx, &rcsv1.QueryAuditLogRequest{
		Context: ctxSite("site-a", "R"), RequestId: "REQ-AUDIT-1",
	})
	if err != nil {
		t.Fatalf("按请求 ID 查询审计失败: %v", err)
	}
	found := false
	for _, rec := range reply.GetRecords() {
		if rec.GetAction() == "task.submit" && rec.GetResult() == "ok" &&
			rec.GetPrincipalId() == "wms-1" && rec.GetObjectKey() == "T-AUDIT-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("受理审计记录缺失或字段不符: %+v", reply.GetRecords())
	}

	// 按动作审计：控制/发布/交接/补偿均可查到且字段正确。
	for _, want := range []struct {
		action    string
		principal string
		objectKey string
	}{
		{"task.control", "operator-li", taskID},
		{"release.activate", "operator-zhang", "act-audit-1"},
		{"task.handover", "core:site-a", h.GetHandoverId()},
		{"task.compensation", "operator-li", "CMD-AUDIT"},
	} {
		got, err := opsClient.QueryAuditLog(ctx, &rcsv1.QueryAuditLogRequest{
			Context: ctxSite("site-a", "R"), Action: want.action,
		})
		if err != nil {
			t.Fatalf("查询审计 %s 失败: %v", want.action, err)
		}
		matched := false
		for _, rec := range got.GetRecords() {
			if rec.GetPrincipalId() == want.principal && rec.GetObjectKey() == want.objectKey &&
				rec.GetResult() == "ok" {
				matched = true
			}
		}
		if !matched {
			t.Errorf("审计动作 %s 记录不符（principal=%s object=%s）: %+v",
				want.action, want.principal, want.objectKey, got.GetRecords())
		}
	}
}

// TestD17CrossSiteDeniedAudited 越权调用失败并按请求 ID 可审计。
func TestD17CrossSiteDeniedAudited(t *testing.T) {
	ctx := context.Background()
	taskClient, _, opsClient, _, _ := startCoreOps(t, "site-a")

	// 跨站点受理：PermissionDenied，且审计记录可追查。
	_, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-b", RequestId: "REQ-XS-1"},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "intruder"},
		Task:    taskSpec("T-XS-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("跨站点受理应 PermissionDenied，实际 %v", err)
	}
	reply, err := opsClient.QueryAuditLog(ctx, &rcsv1.QueryAuditLogRequest{
		Context: ctxSite("site-a", "R"), RequestId: "REQ-XS-1",
	})
	if err != nil {
		t.Fatalf("查询越权审计失败: %v", err)
	}
	matched := false
	for _, rec := range reply.GetRecords() {
		if rec.GetAction() == "access.denied" && rec.GetResult() == "denied" &&
			rec.GetPrincipalId() == "intruder" {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("越权审计缺失或字段不符: %+v", reply.GetRecords())
	}

	// 跨站点查询审计本身也被拒（站点隔离）。
	if _, err := opsClient.QueryAuditLog(ctx, &rcsv1.QueryAuditLogRequest{
		Context: ctxSite("site-b", "R"), RequestId: "REQ-XS-1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("跨站点查询审计应拒绝，实际 %v", err)
	}
}

// TestD17OpsBacklogAndBusinessHealth 运维积压与业务健康投影。
func TestD17OpsBacklogAndBusinessHealth(t *testing.T) {
	ctx := context.Background()
	taskClient, _, opsClient, _, _ := startCoreOps(t, "site-a")

	// 受理两个任务 → 两条未确认回传事件。
	for _, id := range []string{"T-BK-1", "T-BK-2"} {
		if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
			Context: ctxSite("site-a", "R-BK"), Task: taskSpec(id,
				rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
		}); err != nil {
			t.Fatalf("受理任务 %s 失败: %v", id, err)
		}
	}

	// 回传积压：未确认事件数与最老积压龄期。
	backlog, err := opsClient.GetOutboxBacklog(ctx, ctxSite("site-a", "R"))
	if err != nil {
		t.Fatalf("查询回传积压失败: %v", err)
	}
	if backlog.GetTotalPending() != 2 {
		t.Errorf("回传积压 %d，期望 2", backlog.GetTotalPending())
	}
	if len(backlog.GetDestinations()) == 0 || backlog.GetDestinations()[0].GetDestinationId() != "site-a" {
		t.Errorf("回传积压应按目的端列出: %+v", backlog.GetDestinations())
	}

	// 业务健康：活跃任务与回传积压口径一致。
	health, err := opsClient.GetBusinessHealth(ctx, ctxSite("site-a", "R"))
	if err != nil {
		t.Fatalf("查询业务健康失败: %v", err)
	}
	if health.GetActiveTasks() != 2 || health.GetOutboxPending() != 2 {
		t.Errorf("业务健康不符: active=%d outbox=%d", health.GetActiveTasks(), health.GetOutboxPending())
	}

	// 取消一条任务 → 活跃任务数下降（终态不计入）。
	rep, _ := taskClient.GetTask(ctx, &rcsv1.GetTaskRequest{
		Context: ctxSite("site-a", "R"), Lookup: &rcsv1.GetTaskRequest_ExternalTaskId{ExternalTaskId: "T-BK-1"},
	})
	if _, err := taskClient.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context: ctxSite("site-a", "R"), OperationId: "op-bk-1", TaskId: rep.GetTaskId(),
		Action: rcsv1.ControlTaskRequest_CANCEL,
	}); err != nil {
		t.Fatalf("取消任务失败: %v", err)
	}
	health, _ = opsClient.GetBusinessHealth(ctx, ctxSite("site-a", "R"))
	if health.GetActiveTasks() != 1 {
		t.Errorf("取消后活跃任务应 1，实际 %d", health.GetActiveTasks())
	}
}

// adminOpsReq 带请求 ID 调用管理/运维路由（越权审计按 ID 可追查）。
func adminOpsReq(t *testing.T, srv *httptest.Server, method, path, token, requestID string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestD17AdminOpsRoutesAndDeniedAudit 运维只读路由（监控链路/诊断缺样）与管理路由越权审计。
func TestD17AdminOpsRoutesAndDeniedAudit(t *testing.T) {
	ctx := context.Background()
	taskClient, releaseClient, opsClient, _, testURL := startCoreOps(t, "site-a")
	store := startCoreStore(t, testURL)
	// 受理任务并上报遥测，为积压与诊断提供数据。
	if _, err := store.SubmitTask(ctx, "site-a", "wms-1", "",
		taskSpec("T-OPS-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01"))); err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	periphClient := startPeriphServer(t, "site-a", []string{"door-01:gate"})
	if _, err := periphClient.ReportTelemetry(ctx, &rcsv1.ReportTelemetryRequest{
		Context: periphCtx("site-a"), BatchId: "B-1",
		Samples: []*rcsv1.TelemetrySample{{
			SubjectId: "AGV-1", MetricName: "soc",
			SampledAt: timestamppb.New(time.Now()), Value: 88.5,
		}},
	}); err != nil {
		t.Fatalf("遥测上报失败: %v", err)
	}
	mapClient := startMapRelease(t, releaseClient, testURL, "site-a")
	// 配置管理网关：含运维路由与越权审计（opsClient 落库）。
	cfg := api.Config{
		SiteID: "site-a", WMSClientID: "wms-test", CoreAddr: "unused",
		AdminTokens: map[string]string{"token-admin": "site-a", "token-other": "site-b"},
	}
	handler := api.NewAdminHandler(cfg, mapClient, opsClient, periphClient, nil,
		slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	// 监控链路：core/map/periph 全部可达，业务影响含任务计数。
	resp := adminOpsReq(t, srv, "GET", "/api/v1/sites/site-a/ops/status", "token-admin", "REQ-STATUS-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("运维状态应 200，实际 %d", resp.StatusCode)
	}
	var statusBody struct {
		Dependencies []struct {
			Name      string `json:"name"`
			Reachable bool   `json:"reachable"`
		} `json:"dependencies"`
		Health map[string]any `json:"health"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&statusBody)
	reach := map[string]bool{}
	for _, dep := range statusBody.Dependencies {
		reach[dep.Name] = dep.Reachable
	}
	for _, name := range []string{"core", "map", "periph"} {
		if !reach[name] {
			t.Errorf("监控链路 %s 应可达: %+v", name, statusBody.Dependencies)
		}
	}
	if statusBody.Health["activeTasks"] == nil {
		t.Errorf("业务影响投影应含任务计数: %+v", statusBody.Health)
	}

	// 回传积压：受理产生的未确认事件可见。
	resp = adminOpsReq(t, srv, "GET", "/api/v1/sites/site-a/ops/outbox-backlog", "token-admin", "REQ-BK-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("回传积压应 200，实际 %d", resp.StatusCode)
	}
	var backlog struct {
		TotalPending float64 `json:"totalPending"` // protojson uint32 → 数值
	}
	_ = json.NewDecoder(resp.Body).Decode(&backlog)
	if backlog.TotalPending != 1 {
		t.Errorf("回传积压 totalPending=%v，期望 1", backlog.TotalPending)
	}

	// 诊断缺样：按对象/指标查询样本与最新可信时间。
	resp = adminOpsReq(t, srv, "GET",
		"/api/v1/sites/site-a/ops/diagnostics?subjectId=AGV-1&metricName=soc", "token-admin", "REQ-DIAG-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("诊断查询应 200，实际 %d", resp.StatusCode)
	}
	var diag struct {
		Samples      []map[string]any `json:"samples"`
		LastSampleAt string           `json:"lastSampleAt"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&diag)
	if len(diag.Samples) != 1 || diag.LastSampleAt == "" {
		t.Errorf("诊断缺样投影不符: %+v", diag)
	}

	// 管理路由越权：无令牌 401，且按请求 ID 审计可查（action=admin.access）。
	deniedResp := adminOpsReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts", "", "REQ-DENY-1")
	if deniedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，实际 %d", deniedResp.StatusCode)
	}
	auditResp := adminOpsReq(t, srv, "GET",
		"/api/v1/sites/site-a/ops/audit?requestId=REQ-DENY-1", "token-admin", "REQ-AUDIT-1")
	if auditResp.StatusCode != http.StatusOK {
		t.Fatalf("审计查询应 200，实际 %d", auditResp.StatusCode)
	}
	var auditBody struct {
		Records []struct {
			Action    string `json:"action"`
			Result    string `json:"result"`
			RequestId string `json:"requestId"`
		} `json:"records"`
	}
	_ = json.NewDecoder(auditResp.Body).Decode(&auditBody)
	matched := false
	for _, rec := range auditBody.Records {
		if rec.Action == "admin.access" && rec.Result == "denied:UNAUTHORIZED" &&
			rec.RequestId == "REQ-DENY-1" {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("管理路由越权审计缺失: %+v", auditBody.Records)
	}

	// 受理审计经运维路由可按请求 ID 查询（受理经服务层落审计）。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a", RequestId: "REQ-SUB-1"},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "wms-2"},
		Task:    taskSpec("T-SUB-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	auditResp = adminOpsReq(t, srv, "GET",
		"/api/v1/sites/site-a/ops/audit?requestId=REQ-SUB-1", "token-admin", "REQ-AUDIT-2")
	if auditResp.StatusCode != http.StatusOK {
		t.Fatalf("受理审计查询应 200，实际 %d", auditResp.StatusCode)
	}
	var subAudit struct {
		Records []struct {
			Action      string `json:"action"`
			Result      string `json:"result"`
			PrincipalId string `json:"principalId"`
		} `json:"records"`
	}
	_ = json.NewDecoder(auditResp.Body).Decode(&subAudit)
	matched = false
	for _, rec := range subAudit.Records {
		if rec.Action == "task.submit" && rec.Result == "ok" && rec.PrincipalId == "wms-2" {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("受理审计经运维路由不可查: %+v", subAudit.Records)
	}
}

// TestD17ConfigAndOpsNodeDown 配置服务与运维节点失联时核心关键流程继续。
func TestD17ConfigAndOpsNodeDown(t *testing.T) {
	ctx := context.Background()
	// 真实核心独立运行（rcs-map 与 rcs-periph 均失联）。
	taskClient, _, opsClient, _, _ := startCoreOps(t, "site-a")
	cfg := api.Config{
		SiteID: "site-a", WMSClientID: "wms-test", CoreAddr: "unused",
		AdminTokens: map[string]string{"token-admin": "site-a"},
	}
	// 失联依赖：指向未监听端口的客户端（连接拒绝即 Unavailable）。
	mapConn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("构造 rcs-map 客户端失败: %v", err)
	}
	defer mapConn.Close()
	periphConn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("构造 rcs-periph 客户端失败: %v", err)
	}
	defer periphConn.Close()
	handler := api.NewAdminHandler(cfg, rcsv1.NewMapReleaseClient(mapConn),
		opsClient, rcsv1.NewPeripheralAdapterClient(periphConn), nil,
		slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	// 配置服务（rcs-map）失联：管理路由 503，但核心受理流程继续。
	// 用 GET 草稿路由（无请求体校验）直接命中 rcs-map 代理，连接拒绝映射 503。
	resp := adminOpsReq(t, srv, "GET", "/api/v1/sites/site-a/map-drafts/draft-x", "token-admin", "REQ-MAP-1")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rcs-map 失联管理路由应 503，实际 %d", resp.StatusCode)
	}
	submitRep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a", RequestId: "REQ-FLOW-1"},
		Task:    taskSpec("T-DOWN-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil || submitRep.GetTask().GetTaskId() == "" {
		t.Fatalf("rcs-map 失联时受理应继续成功: %v %v", err, submitRep)
	}

	// 运维节点（rcs-periph）失联：诊断路由 503；监控链路标记不可达但核心健康可见。
	resp = adminOpsReq(t, srv, "GET", "/api/v1/sites/site-a/ops/diagnostics", "token-admin", "REQ-DIAG-1")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rcs-periph 失联诊断应 503，实际 %d", resp.StatusCode)
	}
	resp = adminOpsReq(t, srv, "GET", "/api/v1/sites/site-a/ops/status", "token-admin", "REQ-STATUS-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("运维状态应 200，实际 %d", resp.StatusCode)
	}
	var statusBody struct {
		Dependencies []struct {
			Name      string `json:"name"`
			Reachable bool   `json:"reachable"`
		} `json:"dependencies"`
		Health map[string]any `json:"health"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&statusBody)
	reach := map[string]bool{}
	for _, dep := range statusBody.Dependencies {
		reach[dep.Name] = dep.Reachable
	}
	if !reach["core"] {
		t.Errorf("核心应可达: %+v", statusBody.Dependencies)
	}
	if reach["map"] || reach["periph"] {
		t.Errorf("失联依赖应标记不可达: %+v", statusBody.Dependencies)
	}
	if active, ok := statusBody.Health["activeTasks"].(float64); !ok || active != 1 {
		t.Errorf("业务健康应反映受理任务（activeTasks=1）: %+v", statusBody.Health)
	}
	_ = taskClient
}
