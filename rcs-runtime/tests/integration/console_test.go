package integration

// 22 控制台处置与权限契约的真库用例：幂等重放、异参冲突、顺序冲突、
// 无权限 403（gRPC 与 HTTP 两层）、导出审计，以及 WRITE_PAUSED 下
// Q9/Q11 可用而 Q12 返回 503。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/platform"
)

const consoleSite = "site-console"

// consoleHarness 是控制台用例的公共夹具。
type consoleHarness struct {
	t       *testing.T
	url     string
	conn    *pgx.Conn
	store   *core.Store
	console rcsv1.ConsoleOpsClient
	ops     rcsv1.OpsStatusClient
	worker  *core.ConsoleWorker
	guard   *core.HAGuard
}

// newConsoleHarness 建一次性库、跑真实迁移并启动 ConsoleOps 服务。
func newConsoleHarness(t *testing.T) *consoleHarness {
	t.Helper()
	url := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, url)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	store, err := core.NewStore(ctx, consoleStoreURL(url))
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)
	svc := core.NewService(store, consoleSite)
	return startConsoleServer(t, url, conn, store, svc, nil)
}

// startConsoleServer 注册控制台所需服务并返回客户端与异步工作者。
func startConsoleServer(t *testing.T, url string, conn *pgx.Conn, store *core.Store,
	svc *core.Service, guard *core.HAGuard) *consoleHarness {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterConsoleOpsServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	grpcConn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = grpcConn.Close() })
	return &consoleHarness{
		t: t, url: url, conn: conn, store: store,
		console: rcsv1.NewConsoleOpsClient(grpcConn),
		ops:     rcsv1.NewOpsStatusClient(grpcConn),
		worker:  core.NewConsoleWorker(store, consoleSite, nil),
		guard:   guard,
	}
}

// activateConsoleSite 完成代次、租约、双门禁与 ACTIVE_SYNC 迁移。
func activateConsoleSite(t *testing.T, store *core.Store, gateDir, bootID string) uint64 {
	t.Helper()
	ctx := context.Background()
	alloc, err := store.EnsureSiteEpoch(ctx, consoleSite, core.EpochEvidence{
		SystemIdentifier: "sys-console", TimelineID: 1,
	})
	if err != nil {
		t.Fatalf("分配代次失败: %v", err)
	}
	lease, err := store.AcquireProductionLease(ctx, core.LeaseAcquireInput{
		SiteID: consoleSite, BootID: bootID, NodeID: "node-" + bootID, TTL: time.Minute,
		ProtectionTier: ha.ProtectionAsyncWAL,
	})
	if err != nil {
		t.Fatalf("取得租约失败: %v", err)
	}
	writeConsoleGates(t, gateDir, alloc.Epoch, bootID)
	if _, err := store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: consoleSite, Mode: ha.ModeActiveSync, ProtectionLevel: ha.ProtectionAsyncWAL,
		Reason: "测试接管", Actor: "test", LeaseToken: lease.LeaseToken,
	}); err != nil {
		t.Fatalf("进入 ACTIVE_SYNC 失败: %v", err)
	}
	return alloc.Epoch
}

// writeConsoleGates 写入 ingress/dispatch 门禁文件。
func writeConsoleGates(t *testing.T, gateDir string, epoch uint64, bootID string) {
	t.Helper()
	if err := os.MkdirAll(gateDir, 0o700); err != nil {
		t.Fatalf("创建门禁目录失败: %v", err)
	}
	for _, name := range []string{ha.GateIngress, ha.GateDispatch} {
		doc := map[string]any{
			"siteId": consoleSite, "bootId": bootID, "dispatchEpoch": epoch,
			"operator": "ops", "ticket": "CHG-CONSOLE",
			// D-06 打码用例需要真实的双签审批人与范围值。
			"approvers": []string{"ops-a", "ops-b"}, "scope": "site",
			"expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"reason":    "控制台测试",
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("编码门禁失败: %v", err)
		}
		// Checker 读取 <gate>.approved；同时保留 .json 供运行态排查与旧用例读取。
		for _, suffix := range []string{".approved", ".json"} {
			path := filepath.Join(gateDir, name+suffix)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatalf("写门禁文件失败: %v", err)
			}
		}
	}
}

// seedGrant 授权控制台身份的动作码。
func (h *consoleHarness) seedGrant(t *testing.T, principal string, actions ...string) {
	t.Helper()
	ctx := context.Background()
	for i, action := range actions {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.console_grants
			 (grant_id, site_id, principal_id, action, granted_by)
			 VALUES ($1,$2,$3,$4,'test')`,
			"grant-"+principal+"-"+action+"-"+string(rune('a'+i)), consoleSite, principal, action); err != nil {
			t.Fatalf("授权失败: %v", err)
		}
	}
}

// seedTask 写入任务状态行（交接外键与复核前置）。
func (h *consoleHarness) seedTask(t *testing.T, taskID string, state int32) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(),
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class,
		  task_version, request_digest, program)
		 VALUES ($1,$2,'wms','EXT-'||$1,$3,2,1,'digest','{}'::jsonb)
		 ON CONFLICT (task_id) DO NOTHING`, taskID, consoleSite, state); err != nil {
		t.Fatalf("写任务失败: %v", err)
	}
}

// seedCallbackEvent 写入一条 Outbox 回传事件（protojson 快照）。
func (h *consoleHarness) seedCallbackEvent(t *testing.T, eventKey, destination, taskID string,
	version int64, status string, occurredAt time.Time) {
	t.Helper()
	payload, err := protojson.Marshal(&rcsv1.CallbackEvent{
		EventId: eventKey, SiteId: consoleSite, TaskId: taskID, ExternalTaskId: "EXT-" + taskID,
		TaskVersion: uint64(version), OccurredAt: timestamppb.New(occurredAt),
		Payload: &rcsv1.CallbackEvent_StatusChanged{StatusChanged: &rcsv1.TaskView{
			TaskId: taskID, State: rcsv1.TaskState_TASK_READY,
		}},
	})
	if err != nil {
		t.Fatalf("编码事件失败: %v", err)
	}
	h.seedRawCallbackEvent(t, eventKey, destination, taskID, version, status, occurredAt, payload)
}

// seedRawCallbackEvent 写入指定原始负载的 Outbox 回传事件（用于白名单用例）。
func (h *consoleHarness) seedRawCallbackEvent(t *testing.T, eventKey, destination, taskID string,
	version int64, status string, occurredAt time.Time, payload []byte) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(),
		`INSERT INTO rcs_core.outbox
		 (site_id, destination_id, event_key, task_id, projection_version, payload, status, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		consoleSite, destination, eventKey, taskID, version, payload, status, occurredAt); err != nil {
		t.Fatalf("写事件失败: %v", err)
	}
}

// consoleContext 构造携带代次的请求上下文。
func consoleContext(epoch uint64) *rcsv1.RequestContext {
	return &rcsv1.RequestContext{
		SiteId: consoleSite, RequestId: "req-" + time.Now().Format("150405.000000"),
		DispatchEpoch: &epoch,
	}
}

// consoleActor 构造已认证操作者。
func consoleActor(principal string) *rcsv1.BusinessActor {
	return &rcsv1.BusinessActor{PrincipalId: principal}
}

// TestConsoleResendIdempotentAndConflicts 覆盖幂等重放、异参冲突与一次性令牌。
func TestConsoleResendIdempotentAndConflicts(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "callback.read", "callback.resend")
	occurred := time.Date(2026, 12, 19, 10, 20, 30, 123456789, time.UTC)
	h.seedCallbackEvent(t, "evt-1", "wms-1", "T-1", 5, "review", occurred)

	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	preview, err := h.console.PreviewCallbackResend(ctx, &rcsv1.PreviewCallbackResendRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-1", DestinationId: "wms-1",
	})
	if err != nil {
		t.Fatalf("预览失败: %v", err)
	}
	if !preview.GetResendable() || preview.GetConfirmationToken() == "" {
		t.Fatalf("应可重投且返回一次性令牌: %+v", preview)
	}
	if preview.GetReqId() != "evt-1" || preview.GetPayloadDigest() == "" {
		t.Fatalf("预览应复用原 ReqId 与报文摘要: %+v", preview)
	}
	if want := platform.FormatWMSReqTime(occurred); preview.GetReqTime() != want ||
		strings.Contains(preview.GetReqTime(), "Z") {
		t.Fatalf("预览 ReqTime 必须与实际投递格式一致，期望 %q 实际 %q", want, preview.GetReqTime())
	}

	attempt := uint32(0)
	first, err := h.console.ResendCallbackEvent(ctx, &rcsv1.ResendCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-1", DestinationId: "wms-1",
		OperationId: "op-1", Reason: "现场确认需重投", ConfirmationToken: preview.GetConfirmationToken(),
		ExpectedDeliveryAttempt: &attempt,
	})
	if err != nil {
		t.Fatalf("重投失败: %v", err)
	}
	if first.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_CREATED ||
		first.GetStatus() != "PENDING" || first.GetManualResendCount() != 1 {
		t.Fatalf("首次重投结果不符: %+v", first)
	}

	// 幂等重放：同 operationId 不再要求确认令牌，返回 replayed。
	replay, err := h.console.ResendCallbackEvent(ctx, &rcsv1.ResendCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-1", DestinationId: "wms-1",
		OperationId: "op-1", Reason: "现场确认需重投", ExpectedDeliveryAttempt: &attempt,
	})
	if err != nil {
		t.Fatalf("幂等重放失败: %v", err)
	}
	if replay.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED ||
		replay.GetResendId() != first.GetResendId() {
		t.Fatalf("重放应返回原 resendId: %+v", replay)
	}

	// 异参冲突：同 operationId 改目的端 → IDEMPOTENCY_CONFLICT。
	_, err = h.console.ResendCallbackEvent(ctx, &rcsv1.ResendCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-1", DestinationId: "wms-2",
		OperationId: "op-1", Reason: "现场确认需重投", ConfirmationToken: preview.GetConfirmationToken(),
	})
	if status.Code(err) != codes.AlreadyExists || !strings.Contains(err.Error(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("异参应 AlreadyExists/IDEMPOTENCY_CONFLICT，实际 %v", err)
	}

	// 一次性令牌：换 operationId 复用旧令牌 → CONFIRMATION_STALE。
	_, err = h.console.ResendCallbackEvent(ctx, &rcsv1.ResendCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-1", DestinationId: "wms-1",
		OperationId: "op-2", Reason: "再次重投", ConfirmationToken: preview.GetConfirmationToken(),
	})
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "CONFIRMATION_STALE") {
		t.Fatalf("复用令牌应 Aborted/CONFIRMATION_STALE，实际 %v", err)
	}
}

// TestConsoleOrderConflict 覆盖顺序冲突：更新事件已投递时旧事件不可重投。
func TestConsoleOrderConflict(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "callback.resend", "callback.read")
	now := time.Now().UTC()
	h.seedCallbackEvent(t, "evt-new", "wms-1", "T-9", 6, "delivered", now.Add(-time.Minute))
	h.seedCallbackEvent(t, "evt-old", "wms-1", "T-9", 5, "review", now.Add(-2*time.Minute))

	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	preview, err := h.console.PreviewCallbackResend(ctx, &rcsv1.PreviewCallbackResendRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-old", DestinationId: "wms-1",
	})
	if err != nil {
		t.Fatalf("预览失败: %v", err)
	}
	if preview.GetResendable() || preview.GetBlockReason() != "CALLBACK_ORDER_CONFLICT" ||
		preview.GetBlockingEventId() != "evt-new" {
		t.Fatalf("应按顺序冲突阻断: %+v", preview)
	}
	_, err = h.console.ResendCallbackEvent(ctx, &rcsv1.ResendCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-old", DestinationId: "wms-1",
		OperationId: "op-old", Reason: "顺序冲突校验", ConfirmationToken: "cfm-deadbeef",
	})
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "CALLBACK_ORDER_CONFLICT") {
		t.Fatalf("确认应 Aborted/CALLBACK_ORDER_CONFLICT，实际 %v", err)
	}

	// 分页字段：cursor + pageSize + hasMore 必须可用（限制 1 条）。
	firstPage, err := h.console.ListCallbackEvents(ctx, &rcsv1.ListCallbackEventsRequest{
		Context: reqCtx, Actor: actor, PageSize: 1,
	})
	if err != nil {
		t.Fatalf("分页查询失败: %v", err)
	}
	if len(firstPage.GetItems()) != 1 || firstPage.GetPageSize() != 1 ||
		!firstPage.GetHasMore() || firstPage.GetNextPageToken() == "" {
		t.Fatalf("首页分页字段不符: %+v", firstPage)
	}
	secondPage, err := h.console.ListCallbackEvents(ctx, &rcsv1.ListCallbackEventsRequest{
		Context: reqCtx, Actor: actor, PageSize: 1, PageToken: firstPage.GetNextPageToken(),
	})
	if err != nil {
		t.Fatalf("第二页查询失败: %v", err)
	}
	if len(secondPage.GetItems()) != 1 || secondPage.GetHasMore() {
		t.Fatalf("第二页应为最后一条且 hasMore=false: %+v", secondPage)
	}
}

// TestConsoleReevaluationGateEvidence 覆盖新增门禁：资源合法持有者与前序交接。
func TestConsoleReevaluationGateEvidence(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "dispatch.reevaluate", "dispatch.reevaluation.read")
	for _, taskID := range []string{"T-60", "T-61", "T-62"} {
		h.seedTask(t, taskID, 5)
		if _, err := h.conn.Exec(ctx,
			`UPDATE rcs_core.tasks SET wms_vehicle_id='veh-1' WHERE task_id=$1`, taskID); err != nil {
			t.Fatalf("绑定任务车辆失败: %v", err)
		}
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_sessions
		 (device_id, site_id, session_generation, connection_id) VALUES ('veh-1',$1,1,'conn-1')
		 ON CONFLICT (device_id) DO NOTHING`, consoleSite); err != nil {
		t.Fatalf("写设备会话失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
		 VALUES ('veh-1',$1,1,1,'{}'::jsonb,now())
		 ON CONFLICT (device_id) DO UPDATE SET updated_at=now()`, consoleSite); err != nil {
		t.Fatalf("写设备快照失败: %v", err)
	}
	reservations := []struct{ id, task, resource, vehicle string }{
		{"res-60", "T-60", "R-60", "veh-1"},
		{"res-61", "T-61", "R-61", "veh-other"},
		{"res-62", "T-62", "R-62", "veh-1"},
	}
	for _, item := range reservations {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.resource_reservations
			 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
			  task_id, vehicle_id, window_start, window_end, state)
			 VALUES ($1,$2,'d1',$3,'cg-1',$4,$5,now()-interval '1 minute',
			         now()+interval '1 hour','RESERVED')`,
			item.id, consoleSite, item.resource, item.task, item.vehicle); err != nil {
			t.Fatalf("写资源预约失败: %v", err)
		}
	}
	handovers := []struct {
		id, task, step string
		outcome        int
		offset         time.Duration
	}{
		{"ho-60", "T-60", "S-1", 1, -10 * time.Second},
		{"ho-61", "T-61", "S-1", 1, -10 * time.Second},
		{"ho-62a", "T-62", "S-1", 2, -20 * time.Second},
		{"ho-62b", "T-62", "S-2", 1, -10 * time.Second},
	}
	for _, item := range handovers {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.handovers
			 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
			  outcome, occurred_at)
			 VALUES ($1,$2,$3,$4,'L-1','P-1','P-2',$5,$6)`,
			item.id, consoleSite, item.task, item.step, item.outcome,
			time.Now().UTC().Add(item.offset)); err != nil {
			t.Fatalf("写交接失败: %v", err)
		}
	}
	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	ids := make(map[string]string)
	for i, taskID := range []string{"T-60", "T-61", "T-62"} {
		reply, err := h.console.RequestDispatchReevaluation(ctx,
			&rcsv1.RequestDispatchReevaluationRequest{
				Context: reqCtx, Actor: actor, OperationId: fmt.Sprintf("rve-gate-%d", i),
				TargetType: "TASK", TaskId: taskID, Reason: "门禁证据复核",
			})
		if err != nil {
			t.Fatalf("受理 %s 复核失败: %v", taskID, err)
		}
		ids[taskID] = reply.GetReevaluationId()
	}
	for i := 0; i < 3; i++ {
		if _, err := h.worker.RunOnce(ctx); err != nil {
			t.Fatalf("异步复核失败: %v", err)
		}
	}
	get := func(taskID string) *rcsv1.DispatchReevaluationView {
		view, err := h.console.GetDispatchReevaluation(ctx, &rcsv1.GetDispatchReevaluationRequest{
			Context: reqCtx, Actor: actor, ReevaluationId: ids[taskID],
		})
		if err != nil {
			t.Fatalf("查询 %s 复核失败: %v", taskID, err)
		}
		return view
	}
	if view := get("T-60"); view.GetState() != "SATISFIED" {
		t.Fatalf("资源/前序交接证据齐全应 SATISFIED: %+v", view)
	}
	if view := get("T-61"); view.GetState() != "STILL_BLOCKED" ||
		view.GetGate().GetCode() != "RESOURCE_OWNER_MISMATCH" {
		t.Fatalf("预约持有者不一致应 STILL_BLOCKED/RESOURCE_OWNER_MISMATCH: %+v", view)
	}
	if view := get("T-62"); view.GetState() != "STILL_BLOCKED" ||
		view.GetGate().GetCode() != "HANDOVER_PRIOR_UNCONFIRMED" {
		t.Fatalf("前序交接未确认应 STILL_BLOCKED/HANDOVER_PRIOR_UNCONFIRMED: %+v", view)
	}
}

// TestConsolePermissionDenied 覆盖核心 403 与 HTTP 403/401。
func TestConsolePermissionDenied(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	noGrant := "console:nogrant"
	_, err := h.console.ListCallbackEvents(ctx, &rcsv1.ListCallbackEventsRequest{
		Context: consoleContext(1), Actor: consoleActor(noGrant),
	})
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "ACTION_ACCESS_DENIED") {
		t.Fatalf("无授权应 PermissionDenied/ACTION_ACCESS_DENIED，实际 %v", err)
	}
	var denied int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id=$1 AND principal_id=$2 AND action='callback.read' AND result LIKE 'denied%'`,
		consoleSite, noGrant).Scan(&denied); err != nil {
		t.Fatalf("查询拒绝审计失败: %v", err)
	}
	if denied == 0 {
		t.Fatalf("无授权拒绝应落审计")
	}

	// HTTP 层：控制台令牌但无授权 → 403；运维令牌不登记 → 401。
	okPrincipal := consoleTestPrincipal("ok-token")
	h.seedGrant(t, okPrincipal, "callback.read")
	h.seedGrant(t, "alice", "callback.read", "dispatch.reevaluate")
	handler := api.NewAdminHandlerWithConsole(api.Config{
		SiteID: consoleSite, ConsoleTokens: map[string]api.ConsoleCredential{
			"console-token": {SiteID: consoleSite},
			"ok-token":      {SiteID: consoleSite},
			"named-token":   {SiteID: consoleSite, PrincipalID: "alice"},
			"named-bad":     {SiteID: consoleSite, PrincipalID: "bob"},
		},
	}, nil, h.ops, nil, nil, h.console,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	dispatch := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet,
			"/api/v1/sites/"+consoleSite+"/callback-events", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := dispatch("admin-token"); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "UNAUTHORIZED") {
		t.Fatalf("运维令牌应 401，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := dispatch("console-token"); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "ACTION_ACCESS_DENIED") ||
		!strings.Contains(rec.Body.String(), `"requestId"`) ||
		rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("无授权应 403 且带 requestId，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := dispatch("ok-token"); rec.Code != http.StatusOK {
		t.Fatalf("有授权应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 可选可读主体：审计与核心授权使用配置名，而非令牌哈希。
	if rec := dispatch("named-token"); rec.Code != http.StatusOK {
		t.Fatalf("可读主体有授权应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := dispatch("named-bad"); rec.Code != http.StatusForbidden {
		t.Fatalf("可读主体无授权应 403，实际 %d %s", rec.Code, rec.Body.String())
	}
	var namedDenied int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id=$1 AND principal_id='bob' AND action='callback.read'
		   AND result LIKE 'denied%'`, consoleSite).Scan(&namedDenied); err != nil {
		t.Fatalf("查询可读主体审计失败: %v", err)
	}
	if namedDenied == 0 {
		t.Fatalf("拒绝审计应写配置主体名 bob")
	}
	// 禁止字段在嵌套层也必须以 PAYLOAD_OVERRIDE_FORBIDDEN 拒绝。
	body := `{"operationId":"rve-http","target":{"type":"TASK","taskId":"T-1","force":true},"reason":"人工复核"}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer named-token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "PAYLOAD_OVERRIDE_FORBIDDEN") {
		t.Fatalf("嵌套 force 应 400/PAYLOAD_OVERRIDE_FORBIDDEN，实际 %d %s",
			rec.Code, rec.Body.String())
	}
}

// consoleStoreURL 提高连接池上限，避免并发用例被默认池大小限流。
func consoleStoreURL(raw string) string {
	separator := "?"
	if strings.Contains(raw, "?") {
		separator = "&"
	}
	return raw + separator + "pool_max_conns=16"
}

// TestConsoleExportConcurrencyLimit 回归单站点导出并发上限（计数 + 插入串行化）。
func TestConsoleExportConcurrencyLimit(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "evidence.export")

	const parallel = 3
	start := make(chan struct{})
	results := make(chan error, parallel)
	for i := 0; i < parallel; i++ {
		go func(index int) {
			<-start
			_, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
				Context: consoleContext(1), Actor: consoleActor(principal),
				OperationId: fmt.Sprintf("exp-concurrent-%d", index), Kind: "CALLBACK",
				Format: "JSONL", Reason: "并发上限回归",
			})
			results <- err
		}(i)
	}
	close(start)
	accepted, throttled := 0, 0
	for i := 0; i < parallel; i++ {
		err := <-results
		if err == nil {
			accepted++
			continue
		}
		if status.Code(err) == codes.ResourceExhausted &&
			strings.Contains(err.Error(), "BACKPRESSURE") {
			throttled++
			continue
		}
		t.Fatalf("并发导出出现非预期错误: %v", err)
	}
	if accepted != consoleConcurrentExports || throttled != parallel-consoleConcurrentExports {
		t.Fatalf("并发上限失效: accepted=%d throttled=%d", accepted, throttled)
	}
	var active int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.evidence_exports
		 WHERE site_id=$1 AND state IN ('QUEUED','RUNNING')`, consoleSite).Scan(&active); err != nil {
		t.Fatalf("查询活跃导出失败: %v", err)
	}
	if active != consoleConcurrentExports {
		t.Fatalf("活跃导出应=%d，实际 %d", consoleConcurrentExports, active)
	}
}

const consoleConcurrentExports = 2

// consoleTestPrincipal 复刻 rcs-api 的令牌派生身份（sha256 前 8 字节）。
func consoleTestPrincipal(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "console:" + hex.EncodeToString(sum[:8])
}

// TestConsoleReevaluationDecision 覆盖 Q12 受理、异步复核与拒绝路径。
func TestConsoleReevaluationDecision(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "dispatch.reevaluate", "dispatch.reevaluation.read")
	h.seedTask(t, "T-30", 5)
	reqCtx := consoleContext(1)
	actor := consoleActor(principal)

	accepted, err := h.console.RequestDispatchReevaluation(ctx, &rcsv1.RequestDispatchReevaluationRequest{
		Context: reqCtx, Actor: actor, OperationId: "rve-1", TargetType: "TASK", TaskId: "T-30",
		Reason: "人工确认现场无阻塞", EvidenceRefs: []string{"evt-1"},
	})
	if err != nil {
		t.Fatalf("受理复核失败: %v", err)
	}
	if accepted.GetState() != "PENDING" || accepted.GetDisposition() !=
		rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("复核应 PENDING/created: %+v", accepted)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("异步复核失败: %v", err)
	}
	decided, err := h.console.GetDispatchReevaluation(ctx, &rcsv1.GetDispatchReevaluationRequest{
		Context: reqCtx, Actor: actor, ReevaluationId: accepted.GetReevaluationId(),
	})
	if err != nil {
		t.Fatalf("查询复核失败: %v", err)
	}
	// 任务未分配车辆 → DEVICE_STATE UNKNOWN，结论 STILL_BLOCKED。
	if decided.GetState() != "STILL_BLOCKED" || decided.GetGate().GetCode() != "DEVICE_SESSION_UNKNOWN" {
		t.Fatalf("应 STILL_BLOCKED/DEVICE_SESSION_UNKNOWN: %+v", decided)
	}
	if decided.GetNextEligibleAt() == nil {
		t.Fatalf("STILL_BLOCKED 应返回冷却截止时间")
	}
	// 冷却后的再次申请：清冷却后任务已终态 → 受理即 409 TASK_STATE_CONFLICT。
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.dispatch_reevaluations SET next_eligible_at=now()-interval '1 second'
		 WHERE reevaluation_id=$1`, accepted.GetReevaluationId()); err != nil {
		t.Fatalf("清冷却失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET state=9, task_version=2 WHERE task_id='T-30'`); err != nil {
		t.Fatalf("置终态失败: %v", err)
	}
	_, err = h.console.RequestDispatchReevaluation(ctx, &rcsv1.RequestDispatchReevaluationRequest{
		Context: reqCtx, Actor: actor, OperationId: "rve-2", TargetType: "TASK", TaskId: "T-30",
		Reason: "再次申请复核",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "TASK_STATE_CONFLICT") {
		t.Fatalf("终态任务应 409/TASK_STATE_CONFLICT，实际 %v", err)
	}
}

// TestConsoleEvidenceNestedWhitelist 覆盖详情与导出的递归白名单：
// 顶层/深层/数组内未知字段都必须丢弃，契约字段与掩码字段必须保留。
func TestConsoleEvidenceNestedWhitelist(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "callback.read", "evidence.read", "evidence.export")
	occurred := time.Now().UTC()
	payload := []byte(fmt.Sprintf(`{
		"eventId":"evt-whitelist","siteId":"%s","taskId":"T-50","externalTaskId":"EXT-T-50",
		"taskVersion":"1","occurredAt":"%s",
		"statusChanged":{"taskId":"T-50","state":"TASK_READY",
			"reason":{"code":"OK","message":"ok","deepUnknown":{"secret":"x"}},
			"blockedByTaskIds":["T-2",{"unknownArray":true}],
			"carrierNos":["ABCD1234"],
			"unknownNested":{"password":"p"}},
		"unknownTop":{"nestedUnknown":1}
	}`, consoleSite, occurred.Format(time.RFC3339Nano)))
	h.seedRawCallbackEvent(t, "evt-whitelist", "wms-1", "T-50", 1, "review", occurred, payload)

	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	detail, err := h.console.GetCallbackEvent(ctx, &rcsv1.GetCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-whitelist",
	})
	if err != nil {
		t.Fatalf("查询事件详情失败: %v", err)
	}
	assertWhitelistedPayload(t, detail.GetPayloadJson(), "详情")
	if !containsString(detail.GetMaskedFields(), "carrierNos") {
		t.Fatalf("详情应标记 carrierNos 已脱敏: %v", detail.GetMaskedFields())
	}

	created, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: "exp-whitelist", Kind: "CALLBACK",
		Format: "JSONL", Reason: "白名单回归取证",
	})
	if err != nil {
		t.Fatalf("创建导出失败: %v", err)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("异步导出失败: %v", err)
	}
	stream, err := h.console.DownloadEvidenceExport(ctx, &rcsv1.DownloadEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: created.GetExportId(),
	})
	if err != nil {
		t.Fatalf("下载导出失败: %v", err)
	}
	var data []byte
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("下载流失败: %v", err)
		}
		data = append(data, chunk.GetData()...)
	}
	ndjson := string(data)
	assertWhitelistedPayload(t, ndjson, "导出")
	if !strings.Contains(ndjson, `"eventId":"evt-whitelist"`) ||
		!strings.Contains(ndjson, `"destinationId":"wms-1"`) {
		t.Fatalf("导出应保留契约字段: %s", ndjson)
	}

	// 命令证据：protocol_ref 中的未知嵌套字段不得出现在导出 ndjson。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, step_id, protocol_ref, disposition, sent_at)
		 VALUES ('att-1',$1,'dev-1',1,'cmd-1',1,'T-50','S-1',$2,'committed',now())`,
		consoleSite, []byte(`{"orderId":"O-1","orderUpdateId":2,"actionId":"A-1",
			"unknownNested":{"secret":"x"},"deepUnknown":{"a":1}}`)); err != nil {
		t.Fatalf("写命令证据失败: %v", err)
	}
	cmdExport, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: "exp-whitelist-cmd", Kind: "COMMAND",
		Format: "JSONL", Reason: "命令证据白名单取证",
	})
	if err != nil {
		t.Fatalf("创建命令导出失败: %v", err)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("异步命令导出失败: %v", err)
	}
	cmdStream, err := h.console.DownloadEvidenceExport(ctx, &rcsv1.DownloadEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: cmdExport.GetExportId(),
	})
	if err != nil {
		t.Fatalf("下载命令导出失败: %v", err)
	}
	var cmdData []byte
	for {
		chunk, err := cmdStream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("命令导出流失败: %v", err)
		}
		cmdData = append(cmdData, chunk.GetData()...)
	}
	cmdNDJSON := string(cmdData)
	for _, forbidden := range []string{"unknownNested", "deepUnknown", "secret"} {
		if strings.Contains(cmdNDJSON, forbidden) {
			t.Fatalf("命令导出不应出现未知字段 %q: %s", forbidden, cmdNDJSON)
		}
	}
	for _, required := range []string{`"commandId":"cmd-1"`, `"orderId":"O-1"`,
		`"orderUpdateId":2`, `"actionId":"A-1"`} {
		if !strings.Contains(cmdNDJSON, required) {
			t.Fatalf("命令导出应保留契约字段 %q: %s", required, cmdNDJSON)
		}
	}
}

// assertWhitelistedPayload 断言未知嵌套字段全部消失且契约字段/掩码保留。
func assertWhitelistedPayload(t *testing.T, text, scene string) {
	t.Helper()
	for _, forbidden := range []string{"unknownNested", "unknownTop", "nestedUnknown",
		"deepUnknown", "unknownArray", "password"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("%s不应出现未知字段 %q: %s", scene, forbidden, text)
		}
	}
	for _, required := range []string{`"taskId":"T-50"`, `"state":"TASK_READY"`,
		`"code":"OK"`, `"message":"ok"`, `"blockedByTaskIds":["T-2"]`,
		`"carrierNos":["AB****34"]`} {
		if !strings.Contains(text, required) {
			t.Fatalf("%s应保留契约字段 %q: %s", scene, required, text)
		}
	}
}

// containsString 判断字符串切片是否包含目标值。
func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// TestConsoleExportAudit 覆盖导出生成、下载与三段审计。
func TestConsoleExportAudit(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "evidence.read", "evidence.export")
	h.seedTask(t, "T-11", 3)
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET program='{"carrierNos":["ABCD1234","XY9876"]}'::jsonb
		 WHERE task_id='T-11'`); err != nil {
		t.Fatalf("写任务载具失败: %v", err)
	}
	for i, oc := range []struct {
		id      string
		outcome int
	}{{"ho-1", 1}, {"ho-2", 3}} {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.handovers
			 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
			  outcome, occurred_at, reason)
			 VALUES ($1,$2,'T-11',$3,'LOAD-1','P-1','P-2',$4,now(),$5)`,
			oc.id, consoleSite, "S-"+string(rune('1'+i)), oc.outcome, "原因"); err != nil {
			t.Fatalf("写交接失败: %v", err)
		}
	}
	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	created, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: "exp-op-1", Kind: "HANDOVER",
		Format: "JSONL", Reason: "故障复盘取证",
	})
	if err != nil {
		t.Fatalf("创建导出失败: %v", err)
	}
	if created.GetState() != "QUEUED" || created.GetDisposition() !=
		rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("导出应 QUEUED/created: %+v", created)
	}
	// 幂等重放。
	replay, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: "exp-op-1", Kind: "HANDOVER",
		Format: "JSONL", Reason: "故障复盘取证",
	})
	if err != nil || replay.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED {
		t.Fatalf("导出应幂等重放: %+v err=%v", replay, err)
	}

	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("异步处理失败: %v", err)
	}
	view, err := h.console.GetEvidenceExport(ctx, &rcsv1.GetEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: created.GetExportId(),
	})
	if err != nil {
		t.Fatalf("查询导出失败: %v", err)
	}
	if view.GetState() != "READY" || view.GetRowCount() != 2 || view.GetSha256() == "" {
		t.Fatalf("导出应 READY 且 2 行: %+v", view)
	}
	// 交接证据字段必须是真实值：确认点取交接落点，载具号来自任务且已掩码。
	handovers, err := h.console.ListHandoverEvidence(ctx, &rcsv1.ListHandoverEvidenceRequest{
		Context: reqCtx, Actor: actor, TaskId: "T-11", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("交接证据查询失败: %v", err)
	}
	var confirmed *rcsv1.HandoverEvidence
	for _, item := range handovers.GetItems() {
		if item.GetHandoverId() == "ho-1" {
			confirmed = item
		}
	}
	if confirmed == nil || confirmed.GetConfirmedLoadPointId() != "P-2" {
		t.Fatalf("确认交接应返回真实 confirmedLoadPointId: %+v", confirmed)
	}
	if len(confirmed.GetCarrierNosMasked()) != 2 ||
		confirmed.GetCarrierNosMasked()[0] != "AB****34" ||
		confirmed.GetCarrierNosMasked()[1] != "XY****76" {
		t.Fatalf("载具号掩码不符: %+v", confirmed.GetCarrierNosMasked())
	}
	if !containsString(handovers.GetMaskedFields(), "carrierNos") {
		t.Fatalf("maskedFields 应按实际脱敏标记 carrierNos: %v", handovers.GetMaskedFields())
	}
	stream, err := h.console.DownloadEvidenceExport(ctx, &rcsv1.DownloadEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: created.GetExportId(),
	})
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	var data []byte
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("下载流失败: %v", err)
		}
		data = append(data, chunk.GetData()...)
	}
	handoverJSONL := string(data)
	if strings.Count(handoverJSONL, "\n") != 2 || !strings.Contains(handoverJSONL, `"handoverId":"ho-1"`) {
		t.Fatalf("JSONL 内容不符: %s", data)
	}
	if !strings.Contains(handoverJSONL, `"confirmedLoadPointId":"P-2"`) ||
		!strings.Contains(handoverJSONL, `"carrierNosMasked":["AB****34","XY****76"]`) {
		t.Fatalf("导出应包含真实确认点与掩码载具号: %s", handoverJSONL)
	}
	for _, action := range []string{"evidence.export", "evidence.export.completed", "evidence.export.download"} {
		var n int
		if err := h.conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action=$2 AND result='ok'`, consoleSite, action).Scan(&n); err != nil {
			t.Fatalf("查询审计失败: %v", err)
		}
		if n == 0 {
			t.Fatalf("缺少审计动作 %s", action)
		}
	}
	// 制品被篡改时下载必须校验 sha256 并拒绝。
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.evidence_exports SET artifact='corrupted' WHERE export_id=$1`,
		created.GetExportId()); err != nil {
		t.Fatalf("篡改制品失败: %v", err)
	}
	badStream, err := h.console.DownloadEvidenceExport(ctx, &rcsv1.DownloadEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: created.GetExportId(),
	})
	if err == nil {
		_, err = badStream.Recv()
	}
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "ARTIFACT_DIGEST_MISMATCH") {
		t.Fatalf("损坏制品应拒绝下载，实际 %v", err)
	}
}

// TestConsoleDownloadHTTPDigestMismatch 覆盖 HTTP 流式下载的摘要预检：正常制品
// 先发 200 并输出内容；摘要不一致必须在写响应头前拒绝，返回非 200 错误信封
// （reason=ARTIFACT_DIGEST_MISMATCH 且带 requestId），不得出现 200 空响应。
func TestConsoleDownloadHTTPDigestMismatch(t *testing.T) {
	h := newConsoleHarness(t)
	ctx := context.Background()
	token := "console-token"
	principal := consoleTestPrincipal(token)
	h.seedGrant(t, principal, "evidence.read", "evidence.export")
	h.seedTask(t, "T-30", 3)
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.handovers
		 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
		  outcome, occurred_at, reason)
		 VALUES ('ho-http',$1,'T-30','S-1','LOAD-1','P-1','P-2',1,now(),'完成')`,
		consoleSite); err != nil {
		t.Fatalf("写交接失败: %v", err)
	}
	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	created, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: "exp-http-1", Kind: "HANDOVER",
		Format: "JSONL", Reason: "下载完整性验证",
	})
	if err != nil {
		t.Fatalf("创建导出失败: %v", err)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("异步处理失败: %v", err)
	}
	handler := api.NewAdminHandlerWithConsole(api.Config{
		SiteID: consoleSite, ConsoleTokens: map[string]api.ConsoleCredential{
			token: {SiteID: consoleSite},
		},
	}, nil, h.ops, nil, nil, h.console, slog.New(slog.NewTextHandler(io.Discard, nil)))
	download := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sites/"+consoleSite+
			"/evidence-exports/"+created.GetExportId()+"/download", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	okRec := download()
	if okRec.Code != http.StatusOK {
		t.Fatalf("正常制品应 200，实际 %d %s", okRec.Code, okRec.Body.String())
	}
	if okRec.Body.Len() == 0 || !strings.Contains(okRec.Body.String(), `"handoverId":"ho-http"`) {
		t.Fatalf("正常制品应有内容，实际 %q", okRec.Body.String())
	}
	if cd := okRec.Header().Get("Content-Disposition"); !strings.Contains(cd, ".ndjson") {
		t.Fatalf("应带 Content-Disposition 下载名，实际 %q", cd)
	}
	// 制品被篡改：HTTP 层必须先判定摘要再写响应头。
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.evidence_exports SET artifact='corrupted' WHERE export_id=$1`,
		created.GetExportId()); err != nil {
		t.Fatalf("篡改制品失败: %v", err)
	}
	badRec := download()
	if badRec.Code == http.StatusOK {
		t.Fatalf("摘要不一致不得返回 200，实际 %d %q", badRec.Code, badRec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(badRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误响应应为 JSON 信封，实际 %q: %v", badRec.Body.String(), err)
	}
	if body["reason"] != "ARTIFACT_DIGEST_MISMATCH" {
		t.Fatalf("错误信封 reason 应为 ARTIFACT_DIGEST_MISMATCH，实际 %v", body["reason"])
	}
	if id, _ := body["requestId"].(string); id == "" ||
		badRec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("错误信封与响应头都应带 requestId，实际 %v / %q",
			body["requestId"], badRec.Header().Get("X-Request-Id"))
	}
	if !strings.Contains(badRec.Body.String(), "导出制品校验失败") {
		t.Fatalf("错误说明应可对外，实际 %q", badRec.Body.String())
	}
}

// TestConsoleWritePaused 覆盖 WRITE_PAUSED 下 Q9/Q11 可用而 Q12 503。
func TestConsoleWritePaused(t *testing.T) {
	dir := t.TempDir()
	bootID := "boot-console"
	h := newConsoleHAHarnessWithGateDir(t, bootID, dir)
	ctx := context.Background()
	principal := "console:test"
	h.seedGrant(t, principal, "callback.read", "callback.resend",
		"evidence.read", "evidence.export", "dispatch.reevaluate")
	h.seedCallbackEvent(t, "evt-pause", "wms-1", "T-20", 2, "review", time.Now().UTC())

	lease, found, err := h.store.GetProductionLease(ctx, consoleSite)
	if err != nil || !found {
		t.Fatalf("读取租约失败: %v", err)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: consoleSite, Mode: ha.ModeWritePaused, ProtectionLevel: ha.ProtectionPaused,
		Reason: "测试停写", Actor: "test", LeaseToken: lease.LeaseToken,
	}); err != nil {
		t.Fatalf("切换 WRITE_PAUSED 失败: %v", err)
	}
	reqCtx := consoleContext(1)
	actor := consoleActor(principal)
	if _, err := h.console.PreviewCallbackResend(ctx, &rcsv1.PreviewCallbackResendRequest{
		Context: reqCtx, Actor: actor, EventId: "evt-pause", DestinationId: "wms-1",
	}); err != nil {
		t.Fatalf("WRITE_PAUSED 下 Q9 预览应可用: %v", err)
	}
	if _, err := h.console.ListCallbackEvents(ctx, &rcsv1.ListCallbackEventsRequest{
		Context: reqCtx, Actor: actor,
	}); err != nil {
		t.Fatalf("WRITE_PAUSED 下 Q11 查询应可用: %v", err)
	}
	if _, err := h.console.CreateEvidenceExport(ctx, &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: "exp-pause", Kind: "CALLBACK",
		Format: "JSONL", Reason: "停写期导出证据",
	}); err != nil {
		t.Fatalf("WRITE_PAUSED 下 Q11 导出应可用: %v", err)
	}
	_, err = h.console.RequestDispatchReevaluation(ctx, &rcsv1.RequestDispatchReevaluationRequest{
		Context: reqCtx, Actor: actor, OperationId: "rve-pause", TargetType: "TASK",
		TaskId: "T-20", Reason: "停写期不应受理复核",
	})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "SITE_NOT_READY") {
		t.Fatalf("WRITE_PAUSED 下 Q12 应 503/SITE_NOT_READY，实际 %v", err)
	}
}

// newConsoleHAHarnessWithGateDir 指定门禁目录构造 HA 夹具（供停写用例复用）。
func newConsoleHAHarnessWithGateDir(t *testing.T, bootID, gateDir string) *consoleHarness {
	t.Helper()
	url := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, url)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	store, err := core.NewStore(ctx, consoleStoreURL(url))
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: consoleSite, GateDir: gateDir,
		BootID: bootID, NodeID: "node-" + bootID, LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	svc := core.NewServiceWithHA(store, consoleSite, nil, guard)
	h := startConsoleServer(t, url, conn, store, svc, guard)
	h.guard = guard
	activateConsoleSite(t, store, gateDir, bootID)
	return h
}
