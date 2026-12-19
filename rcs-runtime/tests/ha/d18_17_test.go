package hatest

// D18-17（A10/A15）发令后断链、结果未知：查询原命令、不重发、资源保持保护。
// 判定证据：send_attempts 处置与次数、order_sequence_state 回退、device_occupancy
// 未被释放（20 §5.3、§8.3、§8.4）。核心侧等价入口为 ApplyQueryEvidence
// （RobotAdapter.QueryExecution 的证据落库路径），适配器与 MQTT 链路属于现场验证。

import (
	"context"
	"testing"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// u32Ptr 返回 uint32 指针（协议引用可选字段）。
func u32Ptr(v uint32) *uint32 { return &v }

// TestD18_17ResultUnknownAfterDisconnect 验证断链后不重发、未知保持保护、对账后回退序号。
func TestD18_17ResultUnknownAfterDisconnect(t *testing.T) {
	h := newHarness(t, "site-d18-17", "boot-a")
	h.activate(t)
	ctx := context.Background()
	ep := epoch(1)
	const deviceID = "AGV-1"
	const commandID = "cmd-d18-17"
	const orderKey = "order-d18-17"

	// 前置：设备会话与真实任务；命令意图用 SQL 夹具构造（核心没有「建意图」的用例入口）。
	if _, err := h.startSession(ctx, deviceID, "conn-1", 0, ep); err != nil {
		t.Fatalf("登记设备会话失败: %v", err)
	}
	submit, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: h.reqCtx("req-d18-17-task", ep), Task: taskSpec("T-D18-17"),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := submit.GetTask().GetTaskId()
	h.exec(t,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, command_id, device_id, session_generation, result_state)
		 VALUES ($1,$2,$3,'step-1',1,'load','P-01','{}'::jsonb,$4,$5,1,'attempted')`,
		"intent-d18-17", h.siteID, taskID, commandID, deviceID)
	// 资源实占前置：该命令涉及的资源当前被占用且版本为 5，未知结果不得自动释放。
	h.exec(t,
		`INSERT INTO rcs_core.device_occupancy
		 (site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
		 VALUES ($1,'R-D18-17',$2,'occupied',5,now())`, h.siteID, deviceID)

	// 注入：登记发送尝试后适配器仅能证明「已尝试外发、无回执」→ RESULT_UNKNOWN。
	protocolRef := &rcsv1.ProtocolCommandRef{
		OrderId: orderKey, OrderUpdateId: u32Ptr(1), LastSequenceId: u32Ptr(7),
	}
	if _, err := h.store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
		SiteID: h.siteID, DeviceID: deviceID, SessionGeneration: 1,
		CommandID: commandID, AttemptNo: 1, TaskID: taskID,
		StepKey: "step-1", StepIteration: 1, ProtocolRef: protocolRef, DispatchEpoch: ep,
	}); err != nil {
		t.Fatalf("登记发送尝试失败: %v", err)
	}
	if err := h.store.RecordSendOutcome(ctx, &core.SendOutcomeInput{
		SiteID: h.siteID, DeviceID: deviceID, CommandID: commandID, AttemptNo: 1,
		Disposition:   rcsv1.SendCommandReply_RESULT_UNKNOWN,
		RobotOrderKey: orderKey, PlannedSeq: 7, UpdateIndex: 1,
	}); err != nil {
		t.Fatalf("记录结果未知失败: %v", err)
	}
	if got, err := h.store.LatestAttemptDisposition(ctx, h.siteID, deviceID, commandID); err != nil ||
		got != "unknown" {
		t.Fatalf("断链后处置应为 unknown，实际 %q err=%v", got, err)
	}

	// 期望行为 1：不重发 —— 处置非可外发状态，新的许可被拒。
	requireErrContains(t, h.checkPermit(ctx, deviceID, 1, commandID, 1, ep), "COMMAND_CLOSED")

	// 期望行为 2：查询无结果时保持未知，不按失败释放，也不推进/回退序号。
	if err := h.store.ApplyQueryEvidence(ctx, h.siteID, deviceID, &rcsv1.ExecutionEvidence{
		CommandId: commandID, State: rcsv1.ExecutionState_EXECUTION_UNKNOWN,
		ProtocolRef: &rcsv1.ProtocolCommandRef{OrderId: orderKey},
	}); err != nil {
		t.Fatalf("应用未知证据失败: %v", err)
	}
	seq, err := h.store.LoadOrderSequence(ctx, h.siteID, deviceID, orderKey)
	if err != nil {
		t.Fatalf("读取订单序号失败: %v", err)
	}
	if !seq.Found || seq.PlannedSeq != 7 || seq.ConfirmedSeq != 0 {
		t.Fatalf("未知证据不应改变序号（planned=7/confirmed=0），实际 %+v", seq)
	}
	if got, _ := h.store.LatestAttemptDisposition(ctx, h.siteID, deviceID, commandID); got != "unknown" {
		t.Fatalf("未知证据不应改变处置，实际 %q", got)
	}
	// 期望行为 3：资源保持保护，不得因结果未知而释放实占。
	if occ := h.scalarString(t,
		`SELECT occupancy FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id='R-D18-17'`, h.siteID); occ != "occupied" {
		t.Fatalf("未知结果期间资源应保持 occupied，实际 %q", occ)
	}

	// 注入：QueryExecution 确认「未执行」→ 处置终态 not_executed，planned 回退到 confirmed。
	confirmed := &rcsv1.ExecutionEvidence{
		CommandId: commandID, State: rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED,
		ProtocolRef: &rcsv1.ProtocolCommandRef{
			OrderId: orderKey, OrderUpdateId: u32Ptr(1), LastSequenceId: u32Ptr(7),
		},
	}
	if err := h.store.ApplyQueryEvidence(ctx, h.siteID, deviceID, confirmed); err != nil {
		t.Fatalf("应用确认未执行证据失败: %v", err)
	}
	if got, err := h.store.LatestAttemptDisposition(ctx, h.siteID, deviceID, commandID); err != nil ||
		got != "not_executed" {
		t.Fatalf("确认未执行后处置应为 not_executed，实际 %q err=%v", got, err)
	}
	seq, err = h.store.LoadOrderSequence(ctx, h.siteID, deviceID, orderKey)
	if err != nil {
		t.Fatalf("读取订单序号失败: %v", err)
	}
	if !seq.Found || seq.PlannedSeq != 0 || seq.ConfirmedSeq != 0 {
		t.Fatalf("确认未执行后 planned 应回退到 confirmed(0)，实际 %+v", seq)
	}
	// 幂等：重复同一终态证据不再次推进序号。
	if err := h.store.ApplyQueryEvidence(ctx, h.siteID, deviceID, confirmed); err != nil {
		t.Fatalf("重复证据失败: %v", err)
	}
	// 动作计数：整个过程只有 1 次发送尝试（未重发）。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND command_id=$2`,
		h.siteID, commandID); n != 1 {
		t.Fatalf("断链后不得重发：发送尝试数应为 1，实际 %d", n)
	}
	if n := h.scalarInt(t,
		`SELECT max(attempt_no) FROM rcs_core.send_attempts WHERE site_id=$1 AND command_id=$2`,
		h.siteID, commandID); n != 1 {
		t.Fatalf("尝试号应保持 1，实际 %d", n)
	}
	// 命令意图终态为 unknown（确认未执行保持保护，由对账流程处理），未被后续证据覆盖。
	if got := h.scalarString(t,
		`SELECT result_state FROM rcs_core.command_intents WHERE command_id=$1`, commandID); got != "unknown" {
		t.Fatalf("命令意图结果应为 unknown，实际 %q", got)
	}
	// 资源仍未释放（人工/对账确认前保持保护）。
	if occ := h.scalarString(t,
		`SELECT occupancy FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id='R-D18-17'`, h.siteID); occ != "occupied" {
		t.Fatalf("确认未执行后资源仍需人工对账，实际 %q", occ)
	}
}
