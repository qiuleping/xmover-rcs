package integration

// D18 双机接管集成用例（真实 PostgreSQL）：站点代次幂等分配（按 timeline）、
// 代次强制灰度、停写期操作边界、生产租约唯一、门禁 boot_id/站点复核与降级
// 授权双签/TTL/范围/到期（20 §3、§4.3、§6.1、§7.1、§14）。
// 沙箱未设置 RCS_TEST_PG_URL 时按仓库约定 SKIP（见 testPGURL）。

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// haHarness 是一套启用 HA 门禁的核心服务与客户端。
type haHarness struct {
	store    *core.Store
	guard    *core.HAGuard
	siteID   string
	gateDir  string
	bootID   string
	task     rcsv1.TaskControlClient
	device   rcsv1.DeviceEventsClient
	callback rcsv1.CallbackOutboxClient
	release  rcsv1.ReleaseActivationClient
	url      string
}

// newHAHarness 建临时库、跑迁移并启动启用 HA 的核心服务（bufconn）。
func newHAHarness(t *testing.T, siteID, bootID string) *haHarness {
	t.Helper()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := core.NewStore(context.Background(), testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)
	gateDir := t.TempDir()
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: siteID, GateDir: gateDir,
		BootID: bootID, NodeID: "node-" + bootID, LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	svc := core.NewServiceWithHA(store, siteID, nil, guard)

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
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
	return &haHarness{
		store: store, guard: guard, siteID: siteID, gateDir: gateDir, bootID: bootID,
		task: rcsv1.NewTaskControlClient(conn), device: rcsv1.NewDeviceEventsClient(conn),
		callback: rcsv1.NewCallbackOutboxClient(conn),
		release:  rcsv1.NewReleaseActivationClient(conn), url: testURL,
	}
}

// activate 完成代次分配、租约取得、双门禁写入与 ACTIVE_SYNC 状态迁移。
func (h *haHarness) activate(t *testing.T) {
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

// writeGates 写入 ingress/dispatch 门禁（绑定站点、boot_id、代次与到期时间）。
func (h *haHarness) writeGates(t *testing.T, epoch uint64) {
	t.Helper()
	for _, name := range []string{ha.GateIngress, ha.GateDispatch} {
		raw, _ := json.Marshal(map[string]any{
			"siteId": h.siteID, "bootId": h.bootID, "dispatchEpoch": epoch,
			"operator": "ops", "ticket": "CHG-TEST",
			"expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"reason":    "测试批准",
		})
		if err := os.WriteFile(filepath.Join(h.gateDir, name+".approved"), raw, 0o600); err != nil {
			t.Fatalf("写门禁 %s 失败: %v", name, err)
		}
	}
}

// setMode 直接迁移生产状态（保护档按模式取值，RECONCILING 固定 ingress 子阶段）。
func (h *haHarness) setMode(t *testing.T, mode, protection string) {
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

// submit 以给定代次提交任务；nil 表示不携带代次。
func (h *haHarness) submit(t *testing.T, externalID string, epoch *uint64) error {
	t.Helper()
	_, err := h.task.SubmitTask(context.Background(), &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: h.siteID, RequestId: "req-" + externalID, DispatchEpoch: epoch},
		Task:    taskSpec(externalID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	return err
}

// TestHASiteEpochIdempotentAllocation D18-IT-01：初始代次 1；同 timeline 重启不推进；
// 新 timeline 推进 1；普通重启（同 timeline）继续幂等。
func TestHASiteEpochIdempotentAllocation(t *testing.T) {
	h := newHAHarness(t, "site-ha-1", "boot-a")
	ctx := context.Background()
	ev := core.EpochEvidence{SystemIdentifier: "sys-1", TimelineID: 1}

	first, err := h.store.EnsureSiteEpoch(ctx, h.siteID, ev)
	if err != nil || first.Epoch != 1 || !first.Allocated {
		t.Fatalf("首次分配应为 1：%+v err=%v", first, err)
	}
	replay, err := h.store.EnsureSiteEpoch(ctx, h.siteID, ev)
	if err != nil || replay.Epoch != 1 || replay.Allocated {
		t.Fatalf("普通重启应幂等返回 1 且不推进：%+v err=%v", replay, err)
	}
	changed, err := h.store.EnsureSiteEpoch(ctx, h.siteID,
		core.EpochEvidence{SystemIdentifier: "sys-1", TimelineID: 2})
	if err != nil || changed.Epoch != 2 || !changed.Allocated {
		t.Fatalf("时间线变化应推进到 2：%+v err=%v", changed, err)
	}
	again, err := h.store.EnsureSiteEpoch(ctx, h.siteID,
		core.EpochEvidence{SystemIdentifier: "sys-1", TimelineID: 2})
	if err != nil || again.Epoch != 2 || again.Allocated {
		t.Fatalf("同时间线重试不应再推进：%+v err=%v", again, err)
	}
	if epoch, has, err := h.store.CurrentSiteEpoch(ctx, h.siteID); err != nil || !has || epoch != 2 {
		t.Fatalf("当前代次应为 2：%d has=%v err=%v", epoch, has, err)
	}
}

// TestHAEpochEnforcement D18-IT-02：缺失代次先 observe；enforce 后缺失返回
// INVALID_ARGUMENT，旧/更大代次返回 STALE_EPOCH；回退 observe 需审计工单。
func TestHAEpochEnforcement(t *testing.T) {
	h := newHAHarness(t, "site-ha-2", "boot-a")
	h.activate(t)
	ctx := context.Background()

	// observe（默认）：缺失代次放行。
	if err := h.submit(t, "T-OBSERVE", nil); err != nil {
		t.Fatalf("observe 模式缺失代次应放行: %v", err)
	}
	if err := h.store.SetEpochEnforcement(ctx, h.siteID, core.EpochEnforcementEnforce,
		"test", "启用强制", ""); err != nil {
		t.Fatalf("切换 enforce 失败: %v", err)
	}
	if err := h.submit(t, "T-MISSING", nil); err == nil ||
		!strings.Contains(err.Error(), "INVALID_ARGUMENT") {
		t.Fatalf("enforce 缺失代次应 INVALID_ARGUMENT，实际 %v", err)
	}
	epoch1 := uint64(1)
	if err := h.submit(t, "T-EPOCH1", &epoch1); err != nil {
		t.Fatalf("当前代次应放行: %v", err)
	}
	epoch2 := uint64(2)
	if err := h.submit(t, "T-EPOCH2", &epoch2); err == nil || !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("更大代次应 STALE_EPOCH，实际 %v", err)
	}
	if _, err := h.device.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
		Context:  &rcsv1.RequestContext{SiteId: h.siteID, DispatchEpoch: &epoch2},
		DeviceId: "AGV-1", ConnectionId: "conn-1",
	}); err == nil || !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("旧/更大代次会话登记应 STALE_EPOCH，实际 %v", err)
	}
	if _, err := h.callback.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: &rcsv1.RequestContext{SiteId: h.siteID, DispatchEpoch: &epoch2},
		ClaimId: "claim-1", WorkerId: "w-1", DestinationId: h.siteID, Limit: 10,
	}); err == nil || !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("旧/更大代次领取应 STALE_EPOCH，实际 %v", err)
	}
	// 回退必须带审计工单号；恢复 observe 后缺失代次再次放行。
	if err := h.store.SetEpochEnforcement(ctx, h.siteID, core.EpochEnforcementObserve,
		"test", "回退观察", ""); err == nil {
		t.Fatal("回退 observe 未提供工单号应拒绝")
	}
	if err := h.store.SetEpochEnforcement(ctx, h.siteID, core.EpochEnforcementObserve,
		"test", "回退观察", "CHG-ROLLBACK-1"); err != nil {
		t.Fatalf("回退 observe 失败: %v", err)
	}
	if err := h.submit(t, "T-OBSERVE-BACK", nil); err != nil {
		t.Fatalf("回退后缺失代次应放行: %v", err)
	}
}

// TestHAWritePausedBoundary D18-IT-03：停写期拒绝入口写入与发令，允许会话登记
// 与已提交 Outbox 投递（门禁撤销时仍按 U9 例外放行投递）。
func TestHAWritePausedBoundary(t *testing.T) {
	h := newHAHarness(t, "site-ha-3", "boot-a")
	h.activate(t)
	h.setMode(t, ha.ModeWritePaused, ha.ProtectionPaused)
	ctx := context.Background()
	epoch := uint64(1)

	if err := h.submit(t, "T-PAUSED", &epoch); err == nil ||
		!strings.Contains(err.Error(), "WRITE_PAUSED") {
		t.Fatalf("停写期受理应 WRITE_PAUSED，实际 %v", err)
	}
	if _, err := h.device.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
		Context:  &rcsv1.RequestContext{SiteId: h.siteID, DispatchEpoch: &epoch},
		DeviceId: "AGV-1", ConnectionId: "conn-1",
	}); err != nil {
		t.Fatalf("停写期会话登记应放行: %v", err)
	}
	// 撤销 dispatch 门禁：停写期已提交 Outbox 仍可幂等投递（只校验租约/代次）。
	if err := os.Remove(filepath.Join(h.gateDir, ha.GateDispatch+".approved")); err != nil {
		t.Fatalf("删除 dispatch 门禁失败: %v", err)
	}
	if _, err := h.callback.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: &rcsv1.RequestContext{SiteId: h.siteID, DispatchEpoch: &epoch},
		ClaimId: "claim-paused", WorkerId: "w-1", DestinationId: h.siteID, Limit: 10,
	}); err != nil {
		t.Fatalf("停写期已提交结果投递应放行: %v", err)
	}
	if _, err := h.device.CheckCommandPermit(ctx, &rcsv1.CheckCommandPermitRequest{
		Context:   &rcsv1.RequestContext{SiteId: h.siteID, DispatchEpoch: &epoch},
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "cmd-1", AttemptNo: 1,
	}); err == nil || !strings.Contains(err.Error(), "WRITE_PAUSED") {
		t.Fatalf("停写期发令许可应 WRITE_PAUSED，实际 %v", err)
	}
}

// TestHALeaseAndGate D18-IT-04：生产租约唯一；门禁 boot_id/站点不符拒绝。
func TestHALeaseAndGate(t *testing.T) {
	h := newHAHarness(t, "site-ha-4", "boot-a")
	h.activate(t)
	ctx := context.Background()

	if _, err := h.store.AcquireProductionLease(ctx, core.LeaseAcquireInput{
		SiteID: h.siteID, BootID: "boot-b", TTL: time.Minute,
	}); err == nil {
		t.Fatal("其他 boot_id 不应取得未过期租约")
	}
	// 门禁 boot_id 与当前启动不符：运行时复核拒绝入口写入。
	raw, _ := json.Marshal(map[string]any{
		"siteId": h.siteID, "bootId": "boot-x", "dispatchEpoch": 1,
	})
	if err := os.WriteFile(filepath.Join(h.gateDir, ha.GateIngress+".approved"), raw, 0o600); err != nil {
		t.Fatalf("写门禁失败: %v", err)
	}
	epoch := uint64(1)
	err := h.submit(t, "T-BOOT", &epoch)
	if err == nil || !strings.Contains(err.Error(), "HA_GATE_BOOT_MISMATCH") {
		t.Fatalf("门禁 boot_id 不符应拒绝，实际 %v", err)
	}
	// 站点不符同样拒绝（防止别站门禁被复用）。
	raw, _ = json.Marshal(map[string]any{
		"siteId": "site-other", "bootId": h.bootID, "dispatchEpoch": 1,
	})
	if err := os.WriteFile(filepath.Join(h.gateDir, ha.GateIngress+".approved"), raw, 0o600); err != nil {
		t.Fatalf("写门禁失败: %v", err)
	}
	if err := h.submit(t, "T-SITE", &epoch); err == nil ||
		!strings.Contains(err.Error(), "HA_GATE_SITE_MISMATCH") {
		t.Fatalf("门禁站点不符应拒绝，实际 %v", err)
	}
	// 恢复正确门禁后放行。
	h.writeGates(t, 1)
	if err := h.submit(t, "T-BOOT-OK", &epoch); err != nil {
		t.Fatalf("恢复门禁后应放行: %v", err)
	}
}

// TestHADegradedAuthorization D18-IT-05：双签/禁止自批、TTL 默认 30 最长 60 分钟、
// 范围控制、到期自动转 WRITE_PAUSED。
func TestHADegradedAuthorization(t *testing.T) {
	h := newHAHarness(t, "site-ha-5", "boot-a")
	h.activate(t)
	ctx := context.Background()

	if _, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-bad", SiteID: h.siteID,
		Scope:           ha.DegradedScope{InFlightOnly: true},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "测试", RequestedBy: "alice", ApprovedBy: []string{"alice", "alice"},
	}); err == nil {
		t.Fatal("同一审批人双签应拒绝")
	}
	if _, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-self", SiteID: h.siteID,
		Scope:           ha.DegradedScope{InFlightOnly: true},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "测试", RequestedBy: "alice", ApprovedBy: []string{"alice", "bob"},
	}); err == nil {
		t.Fatal("申请人自批应拒绝")
	}
	if _, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-long", SiteID: h.siteID,
		Scope:           ha.DegradedScope{InFlightOnly: true},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "测试", RequestedBy: "alice", ApprovedBy: []string{"ops-lead", "site-owner"},
		TTL: 61 * time.Minute,
	}); err == nil {
		t.Fatal("超过 60 分钟有效期应拒绝")
	}

	// 显式只授权 ingress 动作：发令应因范围不足被拒。
	grant, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-1", SiteID: h.siteID,
		Scope: ha.DegradedScope{
			InFlightOnly: true, AllowedActions: []string{ha.ActionIngress},
		},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "同步副本丢失，限 ingress", RequestedBy: "alice",
		ApprovedBy: []string{"ops-lead", "site-owner"}, TTL: 30 * time.Minute,
		Ticket: "CHG-DEGRADE-1",
	})
	if err != nil {
		t.Fatalf("授予降级授权失败: %v", err)
	}
	if grant.SiteEpoch != 1 || grant.ProtectionLevel != ha.ProtectionDegraded ||
		grant.ExpiresAt.Sub(grant.GrantedAt) > 30*time.Minute {
		t.Fatalf("授权应绑定当前代次、DEGRADED 档与默认 TTL: %+v", grant)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: h.siteID, Mode: ha.ModeActiveDegraded, ProtectionLevel: ha.ProtectionDegraded,
		Reason: "降级", Actor: "ops-lead", DegradedGrantID: "grant-1",
	}); err != nil {
		t.Fatalf("进入降级失败: %v", err)
	}
	epoch := uint64(1)
	if err := h.submit(t, "T-DEGRADED", &epoch); err != nil {
		t.Fatalf("降级授权覆盖 ingress 应放行受理: %v", err)
	}
	if _, err := h.device.CheckCommandPermit(ctx, &rcsv1.CheckCommandPermitRequest{
		Context:   &rcsv1.RequestContext{SiteId: h.siteID, DispatchEpoch: &epoch},
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "cmd-1", AttemptNo: 1,
	}); err == nil || !strings.Contains(err.Error(), "DEGRADED_AUTH_REQUIRED") {
		t.Fatalf("降级范围未覆盖发令应拒绝，实际 %v", err)
	}

	// 到期：授权失效的请求返回 DEGRADED_AUTH_EXPIRED，并把状态落为 WRITE_PAUSED。
	short, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-short", SiteID: h.siteID,
		Scope:           ha.DegradedScope{InFlightOnly: true, AllowedActions: []string{ha.ActionIngress}},
		ProtectionLevel: ha.ProtectionDegraded, Reason: "短期",
		RequestedBy: "alice", ApprovedBy: []string{"ops-lead", "site-owner"},
		TTL: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("授予短期授权失败: %v", err)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: h.siteID, Mode: ha.ModeActiveDegraded, ProtectionLevel: ha.ProtectionDegraded,
		Reason: "短期降级", Actor: "ops-lead", DegradedGrantID: short.GrantID,
	}); err != nil {
		t.Fatalf("进入短期降级失败: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	err = h.submit(t, "T-EXPIRED", &epoch)
	if err == nil || !strings.Contains(err.Error(), "DEGRADED_AUTH_EXPIRED") {
		t.Fatalf("过期授权应拒绝，实际 %v", err)
	}
	state, err := h.store.GetProductionState(ctx, h.siteID)
	if err != nil {
		t.Fatalf("读取生产状态失败: %v", err)
	}
	if state.Mode != ha.ModeWritePaused {
		t.Fatalf("授权过期后应转 WRITE_PAUSED，实际 %s", state.Mode)
	}

	// 门禁事件已按拒绝记录（可审计）。
	conn := pgxMustConn(t, h.url)
	var count int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.ha_gate_events WHERE site_id=$1`, h.siteID).Scan(&count); err != nil {
		t.Fatalf("统计门禁事件失败: %v", err)
	}
	if count == 0 {
		t.Fatal("门禁拒绝应写入 ha_gate_events")
	}
}
