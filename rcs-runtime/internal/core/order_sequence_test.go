package core

// R1 序号推进与订单协议引用的纯逻辑用例（不依赖数据库）：执行证据到发送
// 尝试终态的映射、已执行/未执行判定、业务阶段映射与协议引用字段。

import (
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestEvidenceAttemptDisposition 校验执行证据到（尝试，终态结果）的映射。
func TestEvidenceAttemptDisposition(t *testing.T) {
	cases := []struct {
		state    rcsv1.ExecutionState
		target   string
		executed bool
		terminal bool
	}{
		{rcsv1.ExecutionState_EXECUTION_SUCCEEDED, attemptSucceeded, true, true},
		{rcsv1.ExecutionState_EXECUTION_FAILED, attemptFailed, true, true},
		{rcsv1.ExecutionState_EXECUTION_CANCELED, attemptCanceled, true, true},
		{rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED, attemptNotExecuted, false, true},
		{rcsv1.ExecutionState_EXECUTION_REJECTED, attemptNotExecuted, false, true},
		{rcsv1.ExecutionState_EXECUTION_RUNNING, "", false, false},
		{rcsv1.ExecutionState_EXECUTION_UNKNOWN, "", false, false},
	}
	for _, c := range cases {
		target, executed, terminal := evidenceAttemptDisposition(c.state)
		if target != c.target || executed != c.executed || terminal != c.terminal {
			t.Errorf("%s: got (%q,%v,%v) want (%q,%v,%v)", c.state,
				target, executed, terminal, c.target, c.executed, c.terminal)
		}
	}
	if !isExecutedState(rcsv1.ExecutionState_EXECUTION_FAILED) ||
		isExecutedState(rcsv1.ExecutionState_EXECUTION_RUNNING) {
		t.Errorf("已执行判定错误")
	}
	if !isNotExecutedState(rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED) ||
		isNotExecutedState(rcsv1.ExecutionState_EXECUTION_SUCCEEDED) {
		t.Errorf("未执行判定错误")
	}
}

// TestProtocolRefForRobotOrder 校验机器人订单协议引用字段：订单键、更新号、
// 计划尾序号一并持久化；外设沿用 requestId 关联。
func TestProtocolRefForRobotOrder(t *testing.T) {
	start := uint32(0)
	order := &rcsv1.RobotOrder{
		RobotOrderKey: "RO-TASK-1-load-1", UpdateIndex: 0, StartSequence: &start,
	}
	it := &workerIntent{intentID: "i-1", stepKey: "load-1"}
	ref := protocolRefFor(it, "cmd-i-1", true, order, 2, "vda2.1.0")
	if ref.GetOrderId() != "RO-TASK-1-load-1" || ref.GetOrderUpdateId() != 0 ||
		ref.LastSequenceId == nil || *ref.LastSequenceId != 2 {
		t.Errorf("机器人订单协议引用错误: %+v", ref)
	}
	if ref.GetActionId() != "" {
		t.Errorf("类型化订单不应再写 actionId: %+v", ref)
	}
	if ref.GetProtocolVersion() != "vda2.1.0" {
		t.Errorf("类型化订单必须记录下发协议版本，实际 %q", ref.GetProtocolVersion())
	}
	periph := protocolRefFor(it, "cmd-i-1", false, nil, 0, "")
	if periph.GetPeripheralRequestId() != "cmd-i-1" || periph.GetProtocolVersion() != "periph.sim" {
		t.Errorf("外设协议引用错误: %+v", periph)
	}
}

// TestPermitResendBackoff 校验许可失败指数退避：第 n 次连续失败后的间隔为
// min(ResendAfter × 2^(n-1), 30s)，上限 30s 且不因溢出回绕。
func TestPermitResendBackoff(t *testing.T) {
	cases := []struct {
		base     time.Duration
		failures int
		want     time.Duration
	}{
		{2 * time.Second, 0, 2 * time.Second}, // 无失败：退回基础间隔
		{2 * time.Second, 1, 2 * time.Second},
		{2 * time.Second, 2, 4 * time.Second},
		{2 * time.Second, 3, 8 * time.Second},
		{2 * time.Second, 4, 16 * time.Second},
		{2 * time.Second, 5, 30 * time.Second}, // 32s 被上限截断
		{2 * time.Second, 64, 30 * time.Second},
		{50 * time.Millisecond, 1, 50 * time.Millisecond},
		{50 * time.Millisecond, 3, 200 * time.Millisecond},
		{50 * time.Millisecond, 10, 25600 * time.Millisecond}, // 50ms×2^9=25.6s，未到上限
		{50 * time.Millisecond, 11, 30 * time.Second},         // 51.2s 被上限截断
	}
	for _, c := range cases {
		if got := permitResendBackoff(c.base, c.failures); got != c.want {
			t.Errorf("base=%s failures=%d: got %s want %s",
				c.base, c.failures, got, c.want)
		}
	}
}

// TestBusinessPhaseAndOrderKey 校验业务阶段映射与订单键稳定性。
func TestBusinessPhaseAndOrderKey(t *testing.T) {
	cases := map[string]rcsv1.BusinessPhase{
		"load":   rcsv1.BusinessPhase_BUSINESS_PHASE_PICK,
		"unload": rcsv1.BusinessPhase_BUSINESS_PHASE_DROP,
		"charge": rcsv1.BusinessPhase_BUSINESS_PHASE_CHARGE,
		"move":   rcsv1.BusinessPhase_BUSINESS_PHASE_TRAVEL,
	}
	for action, want := range cases {
		if got := businessPhaseFor(action); got != want {
			t.Errorf("%s 业务阶段=%s 期望 %s", action, got, want)
		}
	}
	if robotOrderKey("T1", "load-1", 1) != robotOrderKey("T1", "load-1", 1) {
		t.Errorf("订单键不稳定")
	}
	if robotOrderKey("T1", "load-1", 1) == robotOrderKey("T1", "unload-1", 1) {
		t.Errorf("不同步骤订单键冲突")
	}
	// D+A：同一步骤的续段必须换键，避免下一段覆盖上一段的证据与序号状态。
	if robotOrderKey("T1", "load-1", 1) == robotOrderKey("T1", "load-1", 2) {
		t.Errorf("续段订单键与上一段冲突")
	}
	// 业务动作映射车型能力表动作，并过滤车辆移动参数（避免 ParameterKeys 拒绝）。
	if nodeActionTypeFor("load") != "pick" || nodeActionTypeFor("unload") != "drop" ||
		nodeActionTypeFor("charge") != "startCharging" {
		t.Errorf("业务动作到车型动作映射错误")
	}
	params := vehicleActionParams("load", map[string]any{
		"station": "P-01", "container": "C-1", "layer": float64(2), "vehicle": "V-1",
	})
	if params["station"] != "P-01" || params["container"] != "C-1" {
		t.Errorf("动作白名单参数丢失: %+v", params)
	}
	if _, ok := params["layer"]; ok {
		t.Errorf("车辆移动参数 layer 不应进入动作参数")
	}
	if _, ok := params["vehicle"]; ok {
		t.Errorf("车辆 ID 不应进入动作参数")
	}
}
