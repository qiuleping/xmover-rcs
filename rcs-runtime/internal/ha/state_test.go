package ha

// D18 模式与保护档判定单测：覆盖五种生产模式、四档保护与降级授权范围/过期。

import (
	"errors"
	"testing"
)

// TestAllowActiveSync D18-HA-04：同步主用放行全部受控操作。
func TestAllowActiveSync(t *testing.T) {
	decision := Decision{Mode: ModeActiveSync, Protection: ProtectionSyncCritical,
		LeaseHeld: true}
	for _, op := range []string{OpQuery, OpObservation, OpSessionRegister, OpIngressAccept,
		OpDispatch, OpOutboxClaim, OpOutboxConfirm, OpActivate} {
		if err := Allow(decision, op); err != nil {
			t.Fatalf("ACTIVE_SYNC 应放行 %s: %v", op, err)
		}
	}
}

// TestAllowWritePaused D18-HA-05：停写期只允许查询、观测、会话与已提交结果投递。
func TestAllowWritePaused(t *testing.T) {
	decision := Decision{Mode: ModeWritePaused, Protection: ProtectionWriteStop,
		LeaseHeld: true}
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

// TestAllowStandbyAndReconciling D18-HA-06：待命不接受写入/观测；对账允许观测。
func TestAllowStandbyAndReconciling(t *testing.T) {
	standby := Decision{Mode: ModeStandby, Protection: ProtectionWriteStop,
		LeaseHeld: true}
	if err := Allow(standby, OpObservation); err == nil {
		t.Fatal("STANDBY 应拒绝观测")
	}
	if err := Allow(standby, OpSessionRegister); err == nil {
		t.Fatal("STANDBY 应拒绝会话登记")
	}
	reconciling := Decision{Mode: ModeReconciling, Protection: ProtectionWriteStop}
	if err := Allow(reconciling, OpObservation); err != nil {
		t.Fatalf("RECONCILING 应允许观测: %v", err)
	}
	if err := Allow(reconciling, OpOutboxClaim); err == nil {
		t.Fatal("RECONCILING 应拒绝投递")
	}
	if err := Allow(reconciling, OpIngressAccept); err == nil {
		t.Fatal("RECONCILING 应拒绝入口写入")
	}
}

// TestAllowDegraded D18-HA-07：降级模式要求授权有效且范围覆盖操作。
func TestAllowDegraded(t *testing.T) {
	base := Decision{Mode: ModeActiveDegraded, Protection: ProtectionDegraded,
		DegradedValid: true, Scope: []string{ScopeIngress}, LeaseHeld: true}
	if err := Allow(base, OpIngressAccept); err != nil {
		t.Fatalf("授权范围覆盖 ingress 应放行: %v", err)
	}
	if err := Allow(base, OpDispatch); err == nil {
		t.Fatal("授权范围未覆盖 dispatch 应拒绝")
	} else if code := codeOf(t, err); code != CodeDegradedRequired {
		t.Fatalf("范围不足码应为 %s，实际 %s", CodeDegradedRequired, code)
	}
	expired := base
	expired.DegradedValid = false
	expired.DegradedReason = "expired"
	if err := Allow(expired, OpIngressAccept); err == nil {
		t.Fatal("过期授权应拒绝")
	} else if code := codeOf(t, err); code != CodeDegradedExpired {
		t.Fatalf("过期码应为 %s，实际 %s", CodeDegradedExpired, code)
	}
}

// TestAllowLeaseAndUnknown D18-HA-08：无租约拒绝写入但允许观测；未知模式/操作拒绝。
func TestAllowLeaseAndUnknown(t *testing.T) {
	decision := Decision{Mode: ModeActiveSync, Protection: ProtectionSyncCritical,
		LeaseHeld: false}
	if err := Allow(decision, OpIngressAccept); err == nil {
		t.Fatal("无租约应拒绝入口写入")
	} else if code := codeOf(t, err); code != CodeNotProducer {
		t.Fatalf("无租约码应为 %s，实际 %s", CodeNotProducer, code)
	}
	if err := Allow(decision, OpObservation); err != nil {
		t.Fatalf("无租约仍应允许观测: %v", err)
	}
	unknown := Decision{Mode: "UNKNOWN", Protection: ProtectionWriteStop}
	if err := Allow(unknown, OpQuery); err == nil {
		t.Fatal("未知模式应拒绝（即使查询）")
	}
	valid := Decision{Mode: ModeActiveSync, Protection: ProtectionSyncCritical, LeaseHeld: true}
	if err := Allow(valid, "unknown.op"); err == nil {
		t.Fatal("未知操作应拒绝")
	}
}

// TestProtectionAndScopeHelpers D18-HA-09：保护档映射与范围归一化。
func TestProtectionAndScopeHelpers(t *testing.T) {
	if got := ProtectionForMode(ModeActiveSync); got != ProtectionSyncCritical {
		t.Fatalf("ACTIVE_SYNC 保护档应为 %s，实际 %s", ProtectionSyncCritical, got)
	}
	if got := ProtectionForMode(ModeWritePaused); got != ProtectionWriteStop {
		t.Fatalf("WRITE_PAUSED 保护档应为 %s，实际 %s", ProtectionWriteStop, got)
	}
	scope := NormalizeScope([]string{" ingress ", "dispatch", "ingress", ""})
	if len(scope) != 2 || scope[0] != ScopeIngress || scope[1] != ScopeDispatch {
		t.Fatalf("范围归一化结果不符: %v", scope)
	}
	if !HasScope(scope, ScopeDispatch) || HasScope(scope, ScopeRelease) {
		t.Fatalf("HasScope 判定不符: %v", scope)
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
