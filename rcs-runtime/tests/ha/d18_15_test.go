package hatest

// D18-15（A15）审批前/审批中/到期后分别发关键请求，以及门禁 G1–G9：
// 缺 ingress/dispatch、审批后撤销、boot_id 失效、租约优先、旧代次门禁、
// 门禁损坏、权限过宽、创建顺序错误。判定证据：请求结果、门禁台账、
// 生产状态与租约（20 §4.1、§4.3、§14.3）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	"rcs.local/runtime/internal/ha"
)

// requireErrContains 断言错误文本包含稳定业务码。
func requireErrContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("期望错误包含 %s，实际 %v", want, err)
	}
}

// provision 只分配代次并取得租约（不写门禁、不登记生产状态）。
func provision(t *testing.T, h *harness) *core.ProductionLease {
	t.Helper()
	ctx := context.Background()
	if _, err := h.store.EnsureSiteEpoch(ctx, h.siteID, core.EpochEvidence{
		SystemIdentifier: "sys-d18-15", TimelineID: 1,
	}); err != nil {
		t.Fatalf("分配站点代次失败: %v", err)
	}
	lease, err := h.store.AcquireProductionLease(ctx, core.LeaseAcquireInput{
		SiteID: h.siteID, BootID: h.bootID, NodeID: "node-" + h.bootID, TTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("取得生产租约失败: %v", err)
	}
	return lease
}

// setReconcile 迁移到指定对账子阶段（data/ingress）。
func setReconcile(t *testing.T, h *harness, phase string) {
	t.Helper()
	if _, err := h.store.SetProductionState(context.Background(), core.ProductionStateInput{
		SiteID: h.siteID, Mode: ha.ModeReconciling, ReconcilePhase: phase,
		ProtectionLevel: ha.ProtectionPaused, Reason: "测试对账阶段", Actor: "test",
	}); err != nil {
		t.Fatalf("进入 RECONCILING(%s) 失败: %v", phase, err)
	}
}

// TestD18_15ApprovalAndGateMatrix 覆盖审批前后与 G1–G9 门禁组合。
func TestD18_15ApprovalAndGateMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("审批前_待命", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-pre", "boot-a")
		// 仅分配代次，不取租约、不写门禁、不登记生产状态：安全默认 STANDBY。
		if _, err := h.store.EnsureSiteEpoch(ctx, h.siteID, core.EpochEvidence{
			SystemIdentifier: "sys-d18-15", TimelineID: 1,
		}); err != nil {
			t.Fatalf("分配代次失败: %v", err)
		}
		ep := epoch(1)
		requireErrContains(t, h.submit(t, "T-PRE", ep), "STANDBY")
		if _, err := h.claimEvents(ctx, "claim-pre", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "STANDBY") {
			t.Fatalf("待命期领取应拒绝，实际 %v", err)
		}
	})

	t.Run("审批中_接入对账", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-mid", "boot-a")
		provision(t, h)
		setReconcile(t, h, ha.ReconcilePhaseIngress)
		// 仅建立入口门禁，派发门禁尚未批准（审批中）。
		h.writeGate(t, ha.GateIngress, h.gateDoc(1))
		ep := epoch(1)
		// 新受理与新派发被拒；现场观测、会话登记与已提交 Outbox 续投放行。
		requireErrContains(t, h.submit(t, "T-MID", ep), "HA_GATE_DENIED")
		requireErrContains(t, h.checkPermit(ctx, "AGV-1", 1, "cmd-mid", 1, ep), "HA_GATE_DENIED")
		if _, err := h.startSession(ctx, "AGV-1", "conn-1", 0, ep); err != nil {
			t.Fatalf("接入对账期会话登记应放行: %v", err)
		}
		if err := h.reportState(ctx, "AGV-1", 1, 1, true, ep); err != nil {
			t.Fatalf("接入对账期状态快照应放行: %v", err)
		}
		if _, err := h.claimEvents(ctx, "claim-mid", "w-1", ep); err != nil {
			t.Fatalf("接入对账期已提交 Outbox 续投应放行: %v", err)
		}
	})

	t.Run("审批后_生产", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-post", "boot-a")
		h.activate(t)
		ep := epoch(1)
		if err := h.submit(t, "T-POST", ep); err != nil {
			t.Fatalf("审批后受理应放行: %v", err)
		}
		if _, err := h.claimEvents(ctx, "claim-post", "w-1", ep); err != nil {
			t.Fatalf("审批后领取应放行: %v", err)
		}
	})

	t.Run("G1_缺入口门禁", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g1", "boot-a")
		h.activate(t)
		h.removeGate(t, ha.GateIngress)
		ep := epoch(1)
		requireErrContains(t, h.submit(t, "T-G1", ep), "HA_GATE_DENIED")
		if _, err := h.claimEvents(ctx, "claim-g1", "w-1", ep); err != nil {
			t.Fatalf("缺入口门禁不应影响派发门禁放行的领取: %v", err)
		}
	})

	t.Run("G2_缺派发门禁", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g2", "boot-a")
		h.activate(t)
		h.removeGate(t, ha.GateDispatch)
		ep := epoch(1)
		if err := h.submit(t, "T-G2", ep); err != nil {
			t.Fatalf("缺派发门禁不应影响入口受理: %v", err)
		}
		if _, err := h.claimEvents(ctx, "claim-g2", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_DENIED") {
			t.Fatalf("缺派发门禁领取应拒绝，实际 %v", err)
		}
	})

	t.Run("G3_审批后撤销派发", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g3", "boot-a")
		h.activate(t)
		ep := epoch(1)
		h.removeGate(t, ha.GateDispatch)
		if _, err := h.claimEvents(ctx, "claim-g3", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_DENIED") {
			t.Fatalf("派发撤销后领取应拒绝，实际 %v", err)
		}
		// 入口授权仍在：受理不受影响（入口与派发分离）。
		if err := h.submit(t, "T-G3", ep); err != nil {
			t.Fatalf("派发撤销不应影响入口受理: %v", err)
		}
		// 重新批准后恢复领取（撤销不是永久状态）。
		h.writeGate(t, ha.GateDispatch, h.gateDoc(1))
		if _, err := h.claimEvents(ctx, "claim-g3-restored", "w-1", ep); err != nil {
			t.Fatalf("重新批准派发后领取应放行: %v", err)
		}
	})

	t.Run("G4_boot_id失效", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g4", "boot-a")
		h.activate(t)
		doc := h.gateDoc(1)
		doc["bootId"] = "boot-old"
		h.writeGate(t, ha.GateIngress, doc)
		h.writeGate(t, ha.GateDispatch, doc)
		ep := epoch(1)
		requireErrContains(t, h.submit(t, "T-G4", ep), "HA_GATE_BOOT_MISMATCH")
		if _, err := h.claimEvents(ctx, "claim-g4", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_BOOT_MISMATCH") {
			t.Fatalf("旧 boot_id 门禁领取应拒绝，实际 %v", err)
		}
	})

	t.Run("G5_租约优先", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g5", "boot-a")
		h.activate(t)
		lease, found, err := h.store.GetProductionLease(ctx, h.siteID)
		if err != nil || !found {
			t.Fatalf("读取租约失败: found=%v err=%v", found, err)
		}
		if err := h.store.ReleaseProductionLease(ctx, h.siteID, lease.LeaseToken, "测试释放"); err != nil {
			t.Fatalf("释放生产租约失败: %v", err)
		}
		// 双门禁仍存在，但无租约即 STANDBY：门禁不能替代租约。
		requireErrContains(t, h.submit(t, "T-G5", epoch(1)), "STANDBY")
	})

	t.Run("G6_旧代次门禁", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g6", "boot-a")
		h.activate(t)
		if _, err := h.store.EnsureSiteEpoch(ctx, h.siteID, core.EpochEvidence{
			SystemIdentifier: "sys-d18-15", TimelineID: 2,
		}); err != nil {
			t.Fatalf("推进到代次 2 失败: %v", err)
		}
		// 门禁文件仍声明代次 1，请求携带当前代次 2：门禁代次不符必须拒绝。
		requireErrContains(t, h.submit(t, "T-G6", epoch(2)), "HA_GATE_EPOCH_MISMATCH")
	})

	t.Run("G7_门禁损坏", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g7", "boot-a")
		h.activate(t)
		ep := epoch(1)
		h.writeRawGate(t, ha.GateDispatch, []byte("{not-json"), 0o600)
		if _, err := h.claimEvents(ctx, "claim-g7", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_UNAVAILABLE") {
			t.Fatalf("损坏门禁应 HA_GATE_UNAVAILABLE，实际 %v", err)
		}
		// 空文件同样视为不可用（不能按「文件存在」放行）。
		h.writeRawGate(t, ha.GateDispatch, []byte{}, 0o600)
		if _, err := h.claimEvents(ctx, "claim-g7-empty", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_UNAVAILABLE") {
			t.Fatalf("空门禁应 HA_GATE_UNAVAILABLE，实际 %v", err)
		}
	})

	t.Run("G8_门禁权限过宽", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g8", "boot-a")
		h.activate(t)
		raw, err := json.Marshal(h.gateDoc(1))
		if err != nil {
			t.Fatalf("编码门禁失败: %v", err)
		}
		h.writeRawGate(t, ha.GateDispatch, raw, 0o644)
		if _, err := h.claimEvents(ctx, "claim-g8", "w-1", epoch(1)); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_PERMISSION") {
			t.Fatalf("权限过宽门禁应 HA_GATE_PERMISSION，实际 %v", err)
		}
	})

	t.Run("G9_顺序错误_数据恢复先建派发", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-g9", "boot-a")
		provision(t, h)
		// 错误顺序：数据恢复阶段就写好两个门禁；该阶段仍不得受理/派发/投递。
		setReconcile(t, h, ha.ReconcilePhaseData)
		h.writeGates(t, 1)
		ep := epoch(1)
		requireErrContains(t, h.submit(t, "T-G9", ep), "HA_GATE_DENIED")
		if _, err := h.claimEvents(ctx, "claim-g9", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "HA_GATE_DENIED") {
			t.Fatalf("数据恢复阶段不应投递 Outbox，实际 %v", err)
		}
		// 只读观测仍允许（对账需要现场证据）。
		if _, err := h.startSession(ctx, "AGV-1", "conn-1", 0, ep); err != nil {
			t.Fatalf("数据恢复阶段会话登记应放行: %v", err)
		}
	})

	t.Run("降级授权按范围放行", func(t *testing.T) {
		h := newHarness(t, "site-d18-15-degraded", "boot-a")
		h.activate(t)
		ctx := context.Background()
		if _, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
			GrantID: "grant-d18-15", SiteID: h.siteID,
			Scope: ha.DegradedScope{
				InFlightOnly: true, AllowedActions: []string{ha.ActionIngress},
			},
			ProtectionLevel: ha.ProtectionDegraded,
			Reason:          "范围演练", RequestedBy: "alice",
			ApprovedBy: []string{"ops-lead", "site-owner"}, Ticket: "CHG-D18-15",
		}); err != nil {
			t.Fatalf("授予范围授权失败: %v", err)
		}
		if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
			SiteID: h.siteID, Mode: ha.ModeActiveDegraded,
			ProtectionLevel: ha.ProtectionDegraded, Reason: "范围降级",
			Actor: "ops-lead", DegradedGrantID: "grant-d18-15",
		}); err != nil {
			t.Fatalf("进入降级失败: %v", err)
		}
		ep := epoch(1)
		// 授权覆盖 ingress：受理放行。
		if err := h.submit(t, "T-DEG-SCOPE", ep); err != nil {
			t.Fatalf("授权覆盖的受理应放行: %v", err)
		}
		// 授权未覆盖派发/投递：一律拒绝（不得越权）。
		if _, err := h.claimEvents(ctx, "claim-deg", "w-1", ep); err == nil ||
			!strings.Contains(err.Error(), "DEGRADED_AUTH_REQUIRED") {
			t.Fatalf("授权未覆盖的领取应拒绝，实际 %v", err)
		}
		requireErrContains(t, h.checkPermit(ctx, "AGV-1", 1, "cmd-deg", 1, ep),
			"DEGRADED_AUTH_REQUIRED")
	})
}
