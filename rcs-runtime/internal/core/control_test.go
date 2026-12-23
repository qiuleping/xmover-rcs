package core

// D24 腿映射/派生投影与 D23 阶段判定的纯函数单测（无数据库）。
// 覆盖 P-49 ①②（两腿聚合与单调性）与 P-46 的阶段矩阵、P-47/P-48 的双人确认分类。

import (
	"testing"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestAggregateWmsStatusSingleLeg 单腿：派生结果与该腿状态逐字一致（V1.1 零差异）。
func TestAggregateWmsStatusSingleLeg(t *testing.T) {
	for _, status := range []string{"wait", "dispatch", "load", "unload", "finished", "failed", "cancel"} {
		got := aggregateWmsStatus([]wmsLegState{{LegSeq: 1, Role: wmsLegRoleSingle, Status: status}})
		if got != status {
			t.Fatalf("单腿投影 %s 期望 %s", got, status)
		}
	}
	if got := aggregateWmsStatus(nil); got != "" {
		t.Fatalf("无腿应返回空，实际 %s", got)
	}
}

// TestAggregateWmsStatusTwoLegs 两腿：finished 只在两腿都成功时发出（P-49-①），
// 且中间态不回退（源腿完成、目标腿在途 → unload）。
func TestAggregateWmsStatusTwoLegs(t *testing.T) {
	cases := []struct {
		name string
		legs []wmsLegState
		want string
	}{
		{"两腿都等待", []wmsLegState{
			{1, wmsLegRoleSource, "wait"}, {2, wmsLegRoleTarget, "wait"}}, "wait"},
		{"源腿在途", []wmsLegState{
			{1, wmsLegRoleSource, "dispatch"}, {2, wmsLegRoleTarget, "wait"}}, "dispatch"},
		{"源腿取货中", []wmsLegState{
			{1, wmsLegRoleSource, "load"}, {2, wmsLegRoleTarget, "wait"}}, "load"},
		{"源腿完成目标腿在途", []wmsLegState{
			{1, wmsLegRoleSource, "finished"}, {2, wmsLegRoleTarget, "unload"}}, "unload"},
		{"源腿完成目标腿未开始", []wmsLegState{
			{1, wmsLegRoleSource, "finished"}, {2, wmsLegRoleTarget, "wait"}}, "wait"},
		{"两腿都完成", []wmsLegState{
			{1, wmsLegRoleSource, "finished"}, {2, wmsLegRoleTarget, "finished"}}, "finished"},
		{"单腿取消不直接 cancel", []wmsLegState{
			{1, wmsLegRoleSource, "cancel"}, {2, wmsLegRoleTarget, "unload"}}, "unload"},
		{"全部取消", []wmsLegState{
			{1, wmsLegRoleSource, "cancel"}, {2, wmsLegRoleTarget, "cancel"}}, "cancel"},
		{"成功+取消收敛 cancel", []wmsLegState{
			{1, wmsLegRoleSource, "finished"}, {2, wmsLegRoleTarget, "cancel"}}, "cancel"},
		{"任一失败覆盖", []wmsLegState{
			{1, wmsLegRoleSource, "failed"}, {2, wmsLegRoleTarget, "unload"}}, "failed"},
	}
	for _, c := range cases {
		if got := aggregateWmsStatus(c.legs); got != c.want {
			t.Errorf("%s: 期望 %s，实际 %s", c.name, c.want, got)
		}
	}
}

// TestWmsProjectionAdvanceMonotonic 投影只前进、不进则不动、终态可覆盖前序（P-49-②）。
func TestWmsProjectionAdvanceMonotonic(t *testing.T) {
	cases := []struct {
		current, next string
		want          string
		advanced      bool
	}{
		{"", "wait", "wait", true},
		{"wait", "wait", "wait", false},
		{"wait", "dispatch", "dispatch", true},
		{"dispatch", "wait", "dispatch", false},
		{"load", "unload", "unload", true},
		{"unload", "load", "unload", false},
		{"unload", "finished", "finished", true},
		{"finished", "cancel", "cancel", true},
		{"cancel", "finished", "finished", true},
		{"dispatch", "bogus", "dispatch", false},
	}
	for _, c := range cases {
		got, advanced := wmsProjectionAdvance(c.current, c.next)
		if got != c.want || advanced != c.advanced {
			t.Errorf("投影 %s→%s: 期望 (%s,%v)，实际 (%s,%v)",
				c.current, c.next, c.want, c.advanced, got, advanced)
		}
	}
}

// TestRequiresDualConfirm 双人确认只限四类（载货取消、已载货腿改派、强制接管、强制恢复）。
func TestRequiresDualConfirm(t *testing.T) {
	cases := []struct {
		action string
		risky  bool
		name   string
		want   bool
	}{
		{consoleActionTaskCancel, true, "载货取消需双人确认", true},
		{consoleActionTaskCancel, false, "空载取消单人", false},
		{consoleActionTaskReassign, true, "已载货腿改派需双人确认", true},
		{consoleActionTaskReassign, false, "空载改派单人", false},
		{consoleActionTakeoverNew, true, "强制接管需双人确认", true},
		{consoleActionTakeoverNew, false, "常规接管创建单人", false},
		{consoleActionTakeoverRecover, true, "强制恢复恒需双人确认", true},
		{consoleActionTakeoverRecover, false, "强制恢复与现场事实无关", true},
		{consoleActionTaskPause, true, "暂停不需要双人确认", false},
		{consoleActionTaskResume, true, "恢复不需要双人确认", false},
		{consoleActionTakeoverOK, true, "现场确认不需要双人确认", false},
	}
	for _, c := range cases {
		if got := requiresDualConfirm(c.action, c.risky); got != c.want {
			t.Errorf("%s: 期望 %v，实际 %v", c.name, c.want, got)
		}
	}
	codes := TaskActionCodes()
	if len(codes) != 7 {
		t.Fatalf("任务动作细码应为 7 个，实际 %d", len(codes))
	}
	tokens := DualConfirmActionCodes()
	if len(tokens) != 4 {
		t.Fatalf("双人确认动作码应为 4 个，实际 %d", len(tokens))
	}
	for _, code := range tokens {
		if !requiresActionToken(code) {
			t.Errorf("双人确认动作码 %s 应允许签发令牌", code)
		}
	}
}

// TestClassifyCancelPhase 取消阶段矩阵（§2.1）：C0–C5 与终态各一个代表用例。
func TestClassifyCancelPhase(t *testing.T) {
	cases := []struct {
		name  string
		state rcsv1.TaskState
		facts controlFacts
		want  controlPhase
	}{
		{"终态幂等", rcsv1.TaskState_TASK_CANCELED, controlFacts{}, phaseTerminal},
		{"等待态 C0", rcsv1.TaskState_TASK_READY, controlFacts{}, phaseWait},
		{"暂停无授出 C0", rcsv1.TaskState_TASK_PAUSED, controlFacts{}, phaseWait},
		{"暂停有实占 C3", rcsv1.TaskState_TASK_PAUSED, controlFacts{granted: 1}, phaseRunning},
		{"已分配未下发 C1", rcsv1.TaskState_TASK_ASSIGNED, controlFacts{}, phaseDispatched},
		{"已分配已受理 C2", rcsv1.TaskState_TASK_ASSIGNED,
			controlFacts{dispatched: true, lastDisposition: attemptAttempted}, phaseAccepted},
		{"执行中 C3", rcsv1.TaskState_TASK_RUNNING, controlFacts{dispatched: true}, phaseRunning},
		{"交接中 C4", rcsv1.TaskState_TASK_RUNNING,
			controlFacts{handoffState: "TRANSFERRING"}, phaseTransfer},
		{"对账中 C5", rcsv1.TaskState_TASK_RECONCILING, controlFacts{}, phaseReconcile},
		{"未知结果 C5", rcsv1.TaskState_TASK_RUNNING,
			controlFacts{dispatched: true, lastDisposition: attemptUnknown}, phaseReconcile},
		{"未知预约 C5", rcsv1.TaskState_TASK_ASSIGNED, controlFacts{unknown: true}, phaseReconcile},
		{"已下发但发送前拒绝按 C1", rcsv1.TaskState_TASK_ASSIGNED,
			controlFacts{dispatched: true, lastDisposition: attemptRejected}, phaseDispatched},
	}
	for _, c := range cases {
		if got := classifyCancelPhase(c.state, c.facts); got != c.want {
			t.Errorf("%s: 期望 %s，实际 %s", c.name, c.want, got)
		}
	}
}

// TestCancelStopEvidence 停稳证据：未下发=no-movement；在途/位置不符不成立（R1/R2）。
func TestCancelStopEvidence(t *testing.T) {
	stop := "WP-1"
	row := controlTaskRow{cancelPoint: &stop}
	if got := cancelStopEvidence(row, controlFacts{inFlight: true}); got != "" {
		t.Fatalf("在途动作不应产生停稳证据，实际 %s", got)
	}
	if got := cancelStopEvidence(row, controlFacts{}); got != "no-movement" {
		t.Fatalf("未下发应为 no-movement，实际 %s", got)
	}
	if got := cancelStopEvidence(row, controlFacts{
		lastDisposition: attemptAttempted, positionFresh: true, positionNode: "N-9"}); got != "" {
		t.Fatalf("位置不在停靠点不应产生证据，实际 %s", got)
	}
	if got := cancelStopEvidence(row, controlFacts{
		lastDisposition: attemptAttempted, positionFresh: true, positionNode: "WP-1"}); got != "position-stopped:WP-1" {
		t.Fatalf("位置在停靠点应产生证据，实际 %s", got)
	}
}

// TestControlReasonHints 对外可解释性：CANCELING/PAUSED/UNKNOWN 必须给出原因与下一步。
func TestControlReasonHints(t *testing.T) {
	if code, _ := controlReasonHints("TASK_CANCELING", "", "CURRENT_SEGMENT_END", "", "", ""); code != "CANCEL_AWAITING_STOP_EVIDENCE" {
		t.Errorf("取消待停稳原因码不符: %s", code)
	}
	if code, _ := controlReasonHints("TASK_CANCELING", "", "CURRENT_SEGMENT_END", "no-movement", "", ""); code != "CANCEL_CARGO_PENDING_DROP" {
		t.Errorf("载货取消待落货原因码不符: %s", code)
	}
	if code, next := controlReasonHints("TASK_PAUSED", "", "", "", "", ""); code != "PAUSED" || next == "" {
		t.Errorf("暂停原因码/下一步不符: %s %s", code, next)
	}
	if code, _ := controlReasonHints("TASK_RECONCILING", "", "", "", "", ""); code != "RESULT_UNKNOWN" {
		t.Errorf("对账原因码不符: %s", code)
	}
	if code, _ := controlReasonHints("TASK_RUNNING", "PAUSE_REQUESTED", "", "", "", ""); code != "PAUSE_PENDING_BOUNDARY" {
		t.Errorf("边界暂停原因码不符: %s", code)
	}
	if code, _ := controlReasonHints("TASK_RUNNING", "", "", "", "", cmdUnknown); code != "RESULT_UNKNOWN" {
		t.Errorf("未知结果原因码不符: %s", code)
	}
	if code, _ := controlReasonHints("TASK_RUNNING", "", "", "", "", ""); code != "" {
		t.Errorf("正常执行不应给原因码，实际 %s", code)
	}
}

// TestParseControlMode 开关解析：空值/off 为默认，enforce/on 打开，其余报错。
func TestParseControlMode(t *testing.T) {
	for _, raw := range []string{"", "off", " OFF "} {
		mode, err := ParseControlMode(raw)
		if err != nil || mode != ControlModeOff {
			t.Fatalf("ParseControlMode(%q)=(%s,%v)，期望 off", raw, mode, err)
		}
	}
	for _, raw := range []string{"enforce", "ON"} {
		mode, err := ParseControlMode(raw)
		if err != nil || mode != ControlModeEnforce {
			t.Fatalf("ParseControlMode(%q)=(%s,%v)，期望 enforce", raw, mode, err)
		}
	}
	if _, err := ParseControlMode("bogus"); err == nil {
		t.Fatal("非法取值应报错")
	}
}
