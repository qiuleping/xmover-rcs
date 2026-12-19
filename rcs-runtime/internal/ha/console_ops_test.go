package ha

// 22 契约 §1.4：控制台处置在 WRITE_PAUSED 下只放行读、重投与导出，
// 复核必须拒绝；STANDBY/RECONCILING 控制台操作一律拒绝。

import "testing"

func TestConsoleOpsWritePaused(t *testing.T) {
	d := Decision{Mode: ModeWritePaused, LeaseHeld: true}
	for _, op := range []string{OpConsoleRead, OpConsoleResend, OpConsoleExport} {
		if err := Allow(d, op); err != nil {
			t.Fatalf("WRITE_PAUSED 应放行 %s: %v", op, err)
		}
	}
	if err := Allow(d, OpConsoleReevaluate); err == nil {
		t.Fatalf("WRITE_PAUSED 必须拒绝 %s", OpConsoleReevaluate)
	}
}

func TestConsoleOpsStandbyAndReconciling(t *testing.T) {
	standby := Decision{Mode: ModeStandby, LeaseHeld: true}
	reconciling := Decision{Mode: ModeReconciling, LeaseHeld: true, ReconcilePhase: ReconcilePhaseIngress}
	for _, op := range []string{OpConsoleRead, OpConsoleResend, OpConsoleExport, OpConsoleReevaluate} {
		if err := Allow(standby, op); err == nil {
			t.Fatalf("STANDBY 必须拒绝 %s", op)
		}
		if err := Allow(reconciling, op); err == nil {
			t.Fatalf("RECONCILING 必须拒绝 %s", op)
		}
	}
}

func TestConsoleOpsNoLease(t *testing.T) {
	d := Decision{Mode: ModeActiveSync}
	if err := Allow(d, OpConsoleRead); err == nil {
		t.Fatalf("无租约应拒绝控制台读")
	}
}

func TestConsoleOpsDegradedScope(t *testing.T) {
	d := Decision{Mode: ModeActiveDegraded, LeaseHeld: true, DegradedValid: true,
		Scope: DegradedScope{AllowedActions: []string{ActionQuery}}}
	if err := Allow(d, OpConsoleRead); err != nil {
		t.Fatalf("降级授权含 query 应放行读: %v", err)
	}
	if err := Allow(d, OpConsoleResend); err == nil {
		t.Fatalf("降级授权未含 outbox 应拒绝重投")
	}
	if err := Allow(d, OpConsoleReevaluate); err == nil {
		t.Fatalf("降级授权未含 dispatch 应拒绝复核")
	}
}
