package ha

// D18 模式与保护档判定单测：覆盖五状态、RECONCILING(data/ingress) 子阶段、
// 四档保护与降级授权范围/过期（20 §4.1、§6.1、§7.1）。

import (
	"errors"
	"testing"
)

// TestAllowActiveSync D18-HA-04：生产状态放行全部受控操作。
func TestAllowActiveSync(t *testing.T) {
	for _, tier := range []string{ProtectionSyncCritical, ProtectionAsyncWAL} {
		decision := Decision{Mode: ModeActiveSync, Protection: tier, LeaseHeld: true}
		for _, op := range []string{OpQuery, OpObservation, OpSessionRegister, OpIngressAccept,
			OpDispatch, OpOutboxClaim, OpOutboxConfirm, OpActivate} {
			if err := Allow(decision, op); err != nil {
				t.Fatalf("ACTIVE_SYNC(%s) 应放行 %s: %v", tier, op, err)
			}
		}
	}
}

// TestAllowWritePaused D18-HA-05：停写期只允许查询、观测、会话与已提交结果投递。
func TestAllowWritePaused(t *testing.T) {
	decision := Decision{Mode: ModeWritePaused, Protection: ProtectionPaused, LeaseHeld: true}
	for _, op := range []string{OpQuery, OpObservation, OpSessionRegister,
		OpOutboxClaim, OpOutboxConfirm} {
		if err := Allow(decision, op); err != nil {
			t.Fatalf("WRITE_PAUSED 应放行 %s: %v", op, err)
		}
	}
	for _, op := range []string{OpIngressAccept, OpDispatch, OpActivate} {
		if err := Allow(decision, op); err == nil {
			t.Fatalf("WRITE_PAUSED 应拒绝 %s", op)
		} else if code := codeOf(t, err); code != CodeWritePaused {
			t.Fatalf("%s 拒绝码应为 %s，实际 %s", op, CodeWritePaused, code)
		}
	}
}

// TestAllowStandbyAndReconciling D18-HA-06：待命只读；RECONCILING 分阶段放行。
func TestAllowStandbyAndReconciling(t *testing.T) {
	standby := Decision{Mode: ModeStandby, Protection: ProtectionPaused, LeaseHeld: true}
	if err := Allow(standby, OpQuery); err != nil {
		t.Fatalf("STANDBY 应允许查询: %v", err)
	}
	for _, op := range []string{OpObservation, OpSessionRegister, OpIngressAccept, OpDispatch} {
		if err := Allow(standby, op); err == nil {
			t.Fatalf("STANDBY 应拒绝 %s", op)
		}
	}

	data := Decision{Mode: ModeReconciling, ReconcilePhase: ReconcilePhaseData,
		Protection: ProtectionPaused, LeaseHeld: true}
	if err := Allow(data, OpObservation); err != nil {
		t.Fatalf("RECONCILING(data) 应允许只读接入: %v", err)
	}
	if err := Allow(data, OpSessionRegister); err != nil {
		t.Fatalf("RECONCILING(data) 应允许会话登记: %v", err)
	}
	for _, op := range []string{OpOutboxClaim, OpIngressAccept, OpDispatch, OpActivate} {
		if err := Allow(data, op); err == nil {
			t.Fatalf("RECONCILING(data) 应拒绝 %s", op)
		}
	}

	ingress := data
	ingress.ReconcilePhase = ReconcilePhaseIngress
	if err := Allow(ingress, OpOutboxClaim); err != nil {
		t.Fatalf("RECONCILING(ingress) 应允许 Outbox 对账续投: %v", err)
	}
	if err := Allow(ingress, OpDispatch); err == nil {
		t.Fatal("RECONCILING(ingress) 应拒绝新派发")
	}
}

// TestAllowDegraded D18-HA-07：降级默认只保在途派发/投递，受理与激活需显式授权。
func TestAllowDegraded(t *testing.T) {
	base := Decision{Mode: ModeActiveDegraded, Protection: ProtectionDegraded,
		DegradedValid: true, LeaseHeld: true}
	if err := Allow(base, OpDispatch); err != nil {
		t.Fatalf("默认降级范围应允许在途派发: %v", err)
	}
	if err := Allow(base, OpOutboxClaim); err != nil {
		t.Fatalf("默认降级范围应允许已提交投递: %v", err)
	}
	for _, op := range []string{OpIngressAccept, OpActivate} {
		if err := Allow(base, op); err == nil {
			t.Fatalf("默认降级范围应拒绝 %s", op)
		} else if code := codeOf(t, err); code != CodeDegradedRequired {
			t.Fatalf("%s 范围不足码应为 %s，实际 %s", op, CodeDegradedRequired, code)
		}
	}

	scoped := base
	scoped.Scope = DegradedScope{InFlightOnly: true, AllowedActions: []string{ActionIngress}}
	if err := Allow(scoped, OpIngressAccept); err != nil {
		t.Fatalf("显式授权 ingress 应放行: %v", err)
	}
	if err := Allow(scoped, OpDispatch); err == nil {
		t.Fatal("显式动作清单未含 dispatch 应拒绝")
	}

	expired := base
	expired.DegradedValid = false
	expired.DegradedReason = "expired"
	if err := Allow(expired, OpDispatch); err == nil {
		t.Fatal("过期授权应拒绝")
	} else if code := codeOf(t, err); code != CodeDegradedExpired {
		t.Fatalf("过期码应为 %s，实际 %s", CodeDegradedExpired, code)
	}
}

// TestAllowLeaseAndUnknown D18-HA-08：无租约拒绝除只读外全部操作；未知模式/操作拒绝。
func TestAllowLeaseAndUnknown(t *testing.T) {
	decision := Decision{Mode: ModeActiveSync, Protection: ProtectionAsyncWAL, LeaseHeld: false}
	if err := Allow(decision, OpIngressAccept); err == nil {
		t.Fatal("无租约应拒绝入口写入")
	} else if code := codeOf(t, err); code != CodeNotProducer {
		t.Fatalf("无租约码应为 %s，实际 %s", CodeNotProducer, code)
	}
	if err := Allow(decision, OpObservation); err == nil {
		t.Fatal("无租约应拒绝观测（无租约即 STANDBY）")
	}
	if err := Allow(decision, OpQuery); err != nil {
		t.Fatalf("无租约仍应允许只读查询: %v", err)
	}
	unknown := Decision{Mode: "UNKNOWN", Protection: ProtectionPaused}
	if err := Allow(unknown, OpQuery); err == nil {
		t.Fatal("未知模式应拒绝（即使查询）")
	}
	valid := Decision{Mode: ModeActiveSync, Protection: ProtectionAsyncWAL, LeaseHeld: true}
	if err := Allow(valid, "unknown.op"); err == nil {
		t.Fatal("未知操作应拒绝")
	}
}

// TestProtectionAndScopeHelpers D18-HA-09：保护档映射、模式组合与范围归一化。
func TestProtectionAndScopeHelpers(t *testing.T) {
	if got := ProtectionForMode(ModeActiveSync); got != ProtectionAsyncWAL {
		t.Fatalf("ACTIVE_SYNC 默认保护档应为 %s，实际 %s", ProtectionAsyncWAL, got)
	}
	if got := ProtectionForMode(ModeWritePaused); got != ProtectionPaused {
		t.Fatalf("WRITE_PAUSED 保护档应为 %s，实际 %s", ProtectionPaused, got)
	}
	if !ValidProtectionTierForMode(ModeActiveSync, ProtectionSyncCritical) ||
		!ValidProtectionTierForMode(ModeActiveSync, ProtectionAsyncWAL) {
		t.Fatal("ACTIVE_SYNC 应允许 SYNC_CRITICAL/ASYNC_WAL")
	}
	if ValidProtectionTierForMode(ModeActiveSync, ProtectionDegraded) {
		t.Fatal("ACTIVE_SYNC 不应允许 DEGRADED")
	}
	if !ValidProtectionTierForMode(ModeActiveDegraded, ProtectionDegraded) {
		t.Fatal("ACTIVE_DEGRADED 应允许 DEGRADED")
	}
	if !ValidProtectionTierForMode(ModeWritePaused, ProtectionPaused) {
		t.Fatal("WRITE_PAUSED 应为 PAUSED")
	}

	scope := DegradedScope{
		Domains:        []string{" D1 ", "D1", ""},
		AllowedActions: []string{" dispatch ", "outbox", "dispatch"},
	}.Normalize()
	if len(scope.Domains) != 1 || scope.Domains[0] != "D1" {
		t.Fatalf("域白名单归一化不符: %v", scope.Domains)
	}
	if len(scope.AllowedActions) != 2 {
		t.Fatalf("动作清单归一化不符: %v", scope.AllowedActions)
	}
	if !scope.Allows(OpDispatch) || scope.Allows(OpActivate) {
		t.Fatalf("动作范围判定不符: %v", scope.AllowedActions)
	}
}

// codeOf 提取门禁拒绝业务码。
func codeOf(t *testing.T, err error) string {
	t.Helper()
	var denial *Denial
	if !errors.As(err, &denial) {
		t.Fatalf("错误类型应为 *Denial: %v", err)
	}
	return denial.Code
}
