package hatest

// D18 故障注入用例的公共夹具：一次性真库、启用 HA 门禁的核心服务（bufconn）、
// 门禁文件写入与业务表计数。用例只通过产品入口（gRPC 或 Store 公开方法）注入
// 故障并断言持久化结果；仅在没有公开入口的前置状态（在途命令意图、实占行、
// Outbox 待投递事件）上使用 SQL 夹具，并在各用例中注明。

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// harness 是一套启用 HA 门禁的核心服务与客户端。
type harness struct {
	t       *testing.T
	siteID  string
	bootID  string
	gateDir string
	url     string
	store   *core.Store
	guard   *core.HAGuard
	conn    *pgx.Conn

	task     rcsv1.TaskControlClient
	device   rcsv1.DeviceEventsClient
	callback rcsv1.CallbackOutboxClient
	release  rcsv1.ReleaseActivationClient
}

// storeURLWithPool 为测试连接串追加连接池上限：pgxpool 默认容量为
// max(4, CPU 数)，而并发用例（如 D18-06 的 8 路代次分配）在事务内还可能
// 再向池申请连接，容量不足时会在持有 advisory 锁的事务里等待空闲连接而自锁。
// 夹具统一放大到 16，使并发度只受被测逻辑限制，不因池容量产生假死。
func storeURLWithPool(raw string, maxConns int) string {
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return fmt.Sprintf("%s%spool_max_conns=%d", raw, sep, maxConns)
}

// newHarness 建一次性库、跑真实迁移并启动启用 HA 的核心服务（bufconn）。
func newHarness(t *testing.T, siteID, bootID string) *harness {
	t.Helper()
	url := newTestDB(t, testPGURL(t))
	conn := mustConn(t, url)
	applyMigrations(t, conn)
	store, err := core.NewStore(context.Background(), storeURLWithPool(url, 16))
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	// 灰度基线 observe：缺失代次放行，旧/更大代次始终拒绝（20 §3.4）。
	store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)
	gateDir := t.TempDir()
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: siteID, GateDir: gateDir,
		BootID: bootID, NodeID: "node-" + bootID, LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	h := &harness{
		t: t, siteID: siteID, bootID: bootID, gateDir: gateDir, url: url,
		store: store, guard: guard, conn: conn,
	}
	h.serveCore(t, store, guard)
	return h
}

// serveCore 在给定存储与门禁运行时上启动启用 HA 的核心服务（bufconn），
// 并填充本夹具的 gRPC 客户端；双实例演练可对同一站点库启动第二个实例。
func (h *harness) serveCore(t *testing.T, store *core.Store, guard *core.HAGuard) {
	t.Helper()
	svc := core.NewServiceWithHA(store, h.siteID, nil, guard)

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterTaskControlServer(gs, svc)
	rcsv1.RegisterCallbackOutboxServer(gs, svc)
	rcsv1.RegisterReleaseActivationServer(gs, svc)
	rcsv1.RegisterDeviceEventsServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn2, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn2.Close() })
	h.task = rcsv1.NewTaskControlClient(conn2)
	h.device = rcsv1.NewDeviceEventsClient(conn2)
	h.callback = rcsv1.NewCallbackOutboxClient(conn2)
	h.release = rcsv1.NewReleaseActivationClient(conn2)
}

// newPeerInstance 在同一站点数据库上启动第二个核心实例（独立 boot_id、门禁目录
// 与本地连接），用于双机接管演练：两实例共享库，各自持有门禁运行时。
func newPeerInstance(t *testing.T, shared *harness, bootID string) *harness {
	t.Helper()
	store, err := core.NewStore(context.Background(), storeURLWithPool(shared.url, 16))
	if err != nil {
		t.Fatalf("创建第二实例存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)
	gateDir := t.TempDir()
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: shared.siteID, GateDir: gateDir,
		BootID: bootID, NodeID: "node-" + bootID, LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	peer := &harness{
		t: t, siteID: shared.siteID, bootID: bootID, gateDir: gateDir,
		url: shared.url, store: store, guard: guard, conn: mustConn(t, shared.url),
	}
	peer.serveCore(t, store, guard)
	return peer
}

// activate 完成代次分配、租约取得、双门禁写入与 ACTIVE_SYNC 状态迁移。
func (h *harness) activate(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	alloc, err := h.store.EnsureSiteEpoch(ctx, h.siteID, core.EpochEvidence{
		SystemIdentifier: "sys-test", TimelineID: 1,
	})
	if err != nil {
		t.Fatalf("分配站点代次失败: %v", err)
	}
	if alloc.Epoch != 1 || !alloc.Allocated {
		t.Fatalf("初始代次应为 1 且本次分配，实际 %+v", alloc)
	}
	lease, err := h.store.AcquireProductionLease(ctx, core.LeaseAcquireInput{
		SiteID: h.siteID, BootID: h.bootID, NodeID: "node-" + h.bootID, TTL: time.Minute,
		ProtectionTier: ha.ProtectionAsyncWAL,
	})
	if err != nil {
		t.Fatalf("取得生产租约失败: %v", err)
	}
	h.writeGates(t, alloc.Epoch)
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: h.siteID, Mode: ha.ModeActiveSync, ProtectionLevel: ha.ProtectionAsyncWAL,
		Reason: "测试接管", Actor: "test", LeaseToken: lease.LeaseToken,
	}); err != nil {
		t.Fatalf("进入 ACTIVE_SYNC 失败: %v", err)
	}
}

// setMode 直接迁移生产状态（保护档按模式取值，RECONCILING 固定 ingress 子阶段）。
func (h *harness) setMode(t *testing.T, mode, protection string) {
	t.Helper()
	lease, found, err := h.store.GetProductionLease(context.Background(), h.siteID)
	if err != nil || !found {
		t.Fatalf("读取租约失败: found=%v err=%v", found, err)
	}
	token := ""
	if lease.Active(time.Now()) && lease.BootID == h.bootID {
		token = lease.LeaseToken
	}
	phase := ""
	if mode == ha.ModeReconciling {
		phase = ha.ReconcilePhaseIngress
	}
	if _, err := h.store.SetProductionState(context.Background(), core.ProductionStateInput{
		SiteID: h.siteID, Mode: mode, ReconcilePhase: phase, ProtectionLevel: protection,
		Reason: "测试切换", Actor: "test", LeaseToken: token,
	}); err != nil {
		t.Fatalf("切换 %s 失败: %v", mode, err)
	}
}

// gateDoc 构造一条合法的门禁文件内容（绑定站点、boot_id、代次与到期时间）。
func (h *harness) gateDoc(epoch uint64) map[string]any {
	return map[string]any{
		"siteId": h.siteID, "bootId": h.bootID, "dispatchEpoch": epoch,
		"operator": "ops", "ticket": "CHG-TEST",
		"expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"reason":    "测试批准",
	}
}

// writeGates 写入 ingress/dispatch 两个门禁文件。
func (h *harness) writeGates(t *testing.T, epoch uint64) {
	t.Helper()
	for _, name := range []string{ha.GateIngress, ha.GateDispatch} {
		h.writeGate(t, name, h.gateDoc(epoch))
	}
}

// writeGate 以 0600 权限写入门禁 JSON。
func (h *harness) writeGate(t *testing.T, name string, doc map[string]any) {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("编码门禁失败: %v", err)
	}
	h.writeRawGate(t, name, raw, 0o600)
}

// writeRawGate 以指定权限写入原始门禁内容（损坏/权限过宽场景使用）。
func (h *harness) writeRawGate(t *testing.T, name string, raw []byte, perm os.FileMode) {
	t.Helper()
	path := h.gatePath(name)
	if err := os.WriteFile(path, raw, perm); err != nil {
		t.Fatalf("写门禁 %s 失败: %v", name, err)
	}
	// umask 可能收窄权限，显式 chmod 保证场景可复现。
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("设置门禁权限失败: %v", err)
	}
}

// removeGate 撤销门禁文件（模拟运维先停业务再删授权）。
func (h *harness) removeGate(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(h.gatePath(name)); err != nil {
		t.Fatalf("删除门禁 %s 失败: %v", name, err)
	}
}

// gatePath 返回门禁文件路径。
func (h *harness) gatePath(name string) string {
	return filepath.Join(h.gateDir, name+".approved")
}

// epoch 返回代次指针（请求上下文使用）。
func epoch(v uint64) *uint64 { return &v }

// reqCtx 构造带站点与请求 ID 的请求上下文。
func (h *harness) reqCtx(requestID string, ep *uint64) *rcsv1.RequestContext {
	return &rcsv1.RequestContext{SiteId: h.siteID, RequestId: requestID, DispatchEpoch: ep}
}

// taskSpec 构造单任务（与集成用例同形，避免跨包复用）。
func taskSpec(extID string) *rcsv1.TaskSpec {
	return &rcsv1.TaskSpec{
		ExternalTaskId: extID,
		PriorityClass:  rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
		Program: &rcsv1.TaskProgram{Actions: []*rcsv1.TaskAction{{
			Type: rcsv1.TaskAction_LOAD, ExternalStationCode: "P-01", Layer: 1,
		}}},
	}
}

// submit 以给定代次提交任务；nil 表示不携带代次。
func (h *harness) submit(t *testing.T, extID string, ep *uint64) error {
	t.Helper()
	_, err := h.task.SubmitTask(context.Background(), &rcsv1.SubmitTaskRequest{
		Context: h.reqCtx("req-"+extID, ep), Task: taskSpec(extID),
	})
	return err
}

// countRows 统计业务表行数（零写入断言的依据）。
func (h *harness) countRows(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := h.conn.QueryRow(context.Background(),
		"SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("统计 %s 失败: %v", table, err)
	}
	return n
}

// scalarInt 执行返回单个整数的查询。
func (h *harness) scalarInt(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := h.conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("查询失败（%s）: %v", sql, err)
	}
	return n
}

// scalarString 执行返回单个字符串的查询（空值按空串返回）。
func (h *harness) scalarString(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s *string
	if err := h.conn.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("查询失败（%s）: %v", sql, err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// exec 执行不返回结果的 SQL（仅用于构造前置状态或推进过期时间）。
func (h *harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("执行 SQL 失败（%s）: %v", sql, err)
	}
}

// claimEvents 以给定代次领取 Outbox 事件（claimId 相同可重放）。
func (h *harness) claimEvents(ctx context.Context, claimID, worker string,
	ep *uint64) (*rcsv1.ClaimEventsReply, error) {
	return h.callback.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: h.reqCtx("req-"+claimID, ep), ClaimId: claimID, WorkerId: worker,
		DestinationId: h.siteID, Limit: 10,
	})
}

// startSession 登记设备会话，expected 为期望的会话代次（0 表示不指定）。
func (h *harness) startSession(ctx context.Context, deviceID, connectionID string,
	expected uint64, ep *uint64) (*rcsv1.StartDeviceSessionReply, error) {
	return h.device.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
		Context: h.reqCtx("req-session-"+connectionID, ep), DeviceId: deviceID,
		ConnectionId: connectionID, ExpectedSessionGeneration: expected,
	})
}

// checkPermit 复核命令外发许可（不存在的尝试返回 COMMAND_NOT_FOUND）。
func (h *harness) checkPermit(ctx context.Context, deviceID string, gen uint64,
	commandID string, attempt uint32, ep *uint64) error {
	_, err := h.device.CheckCommandPermit(ctx, &rcsv1.CheckCommandPermitRequest{
		Context:   h.reqCtx("req-permit-"+commandID, ep),
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
		CommandId: commandID, AttemptNo: attempt,
	})
	return err
}

// reportState 上报设备状态快照（full 标记全量基线）。
func (h *harness) reportState(ctx context.Context, deviceID string, gen, seq uint64,
	full bool, ep *uint64) error {
	_, err := h.device.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
		Context:      h.reqCtx("req-state", ep),
		FullSnapshot: full,
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
			SnapshotSeq: seq,
		},
	})
	return err
}

// reportExecution 上报执行证据（可靠控制事件）。
func (h *harness) reportExecution(ctx context.Context, deviceID string, gen, seq uint64,
	eventID string, ev *rcsv1.ExecutionEvidence, ep *uint64) (*rcsv1.ReportControlEventReply, error) {
	return h.device.ReportControlEvent(ctx, &rcsv1.ReportControlEventRequest{
		Context:    h.reqCtx("req-event-"+eventID, ep),
		Session:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
		EventId:    eventID,
		ControlSeq: seq,
		Evidence:   &rcsv1.ReportControlEventRequest_Execution{Execution: ev},
	})
}

// reportOccupancy 上报资源实占证据（可靠控制事件）。
func (h *harness) reportOccupancy(ctx context.Context, deviceID string, gen, seq uint64,
	eventID string, obs *rcsv1.ResourceObservation, ep *uint64) (*rcsv1.ReportControlEventReply, error) {
	return h.device.ReportControlEvent(ctx, &rcsv1.ReportControlEventRequest{
		Context:    h.reqCtx("req-event-"+eventID, ep),
		Session:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
		EventId:    eventID,
		ControlSeq: seq,
		Evidence:   &rcsv1.ReportControlEventRequest_Occupancy{Occupancy: obs},
	})
}

// deliver 登记 Outbox 投递结果。
func (h *harness) deliver(ctx context.Context, workerID, eventID, leaseToken string,
	outcome rcsv1.RecordDeliveryRequest_Outcome, ep *uint64) (*rcsv1.RecordDeliveryReply, error) {
	return h.callback.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context: h.reqCtx("req-deliver-"+eventID, ep), WorkerId: workerID,
		EventId: eventID, LeaseToken: leaseToken, Outcome: outcome,
	})
}

// describeErr 汇总错误的可读文本，便于断言稳定业务码。
func describeErr(err error) string {
	if err == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%v", err)
}
