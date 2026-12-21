package hatest

// ACC-R05-03（HA 部分）：切主推进代次后，旧主的重发必须在发令许可处被代次栅栏拒绝
// （STALE_EPOCH），零外发、发送尝试不变、任务终态与 WMS 回传零写入。
//
// 本文件只补测试，不改业务实现。断言依据：23P0 ACC-R05-03、20 §3.4（代次栅栏）与
// 不变量 I06/I08。跨线协议部分（去重结论不跨车型复用）见
// tests/integration/q1_neg_dedup_reuse_test.go。

import (
	"context"
	"strings"
	"testing"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1ACCR0503OldEpochResendFenced 验证旧代次重发被拒且零业务写，并附当前代次放行对照。
func TestQ1ACCR0503OldEpochResendFenced(t *testing.T) {
	h := newHarness(t, "site-r0503", "boot-r0503")
	// enforce：缺失/过期代次的发令一律拒绝（产品要求的 fail-closed 基线）。
	h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
	baseEpoch := activateWithGuard(t, h)
	seedHATopology(t, h)

	ctx := context.Background()
	session, err := h.startSession(ctx, "V-1", "conn-r0503", 0, epoch(baseEpoch))
	if err != nil {
		t.Fatalf("登记设备会话失败: %v", err)
	}
	gen := session.GetSessionGeneration()
	reportPositionedState(t, h, "V-1", gen, 2, "A", "map-lab", 11, 22)
	taskID := submitHAAssignedTask(t, h, "EXT-R0503", rcsv1.TaskState_TASK_RUNNING)

	// 前置：旧主已下发、结果未知的命令与“待重发”的第二次发送尝试（真实重发入口）。
	h.exec(t, `UPDATE rcs_core.command_intents
	           SET command_id='cmd-r0503', device_id='V-1', session_generation=$2,
	               state='attempted', result_state='attempted'
	           WHERE site_id=$1 AND task_id=$3`, h.siteID, int64(gen), taskID)
	h.exec(t, `INSERT INTO rcs_core.send_attempts
	           (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
	            task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
	           VALUES ('att-r0503',$1,'V-1',$2,'cmd-r0503',2,$3,'load-1',
	                   '{"protocolVersion":"fake","actionId":"cmd-r0503"}'::jsonb,
	                   'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
		h.siteID, int64(gen), taskID)
	beforeVersion := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	beforeAttempts := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID)

	// 切主：同一 timeline 推进代次，旧主上下文仍携带旧代次。
	if got := advanceEpoch(t, h, 2); got != baseEpoch+1 {
		t.Fatalf("期望代次推进到 %d，实际 %d", baseEpoch+1, got)
	}

	adapter := &epochCheckingAdapter{
		store: h.store, siteID: h.siteID, deviceID: "V-1", generation: gen,
	}
	oldReq := &rcsv1.SendCommandRequest{
		Context:   h.reqCtx("req-r0503-resend", epoch(baseEpoch)),
		Target:    &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: gen},
		CommandId: "cmd-r0503", AttemptNo: 2, TaskId: taskID, StepId: "load-1",
		Payload: &rcsv1.SendCommandRequest_RobotAction{
			RobotAction: &rcsv1.DeviceAction{ActionType: "load"},
		},
	}
	rep, err := adapter.SendCommand(ctx, oldReq)
	if err == nil || rep.GetDisposition() == rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("旧代次重发必须被拒绝，实际 rep=%+v err=%v", rep, err)
	}
	if !strings.Contains(describeErr(err), "STALE_EPOCH") {
		t.Errorf("证据缺失：旧代次重发应以 STALE_EPOCH 拒绝，实际 %v", err)
	}
	adapter.mu.Lock()
	permits, rejects := adapter.permits, adapter.rejects
	adapter.mu.Unlock()
	if permits != 0 || rejects != 1 {
		t.Errorf("旧代次重发必须零放行一次拒绝，实际 permits=%d rejects=%d", permits, rejects)
	}
	// 零业务写：发送尝试、任务版本、终态与 WMS 回传都不变。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID); n != beforeAttempts {
		t.Errorf("旧代次重发新增了发送尝试：%d 条，期望 %d 条", n, beforeAttempts)
	}
	if v := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); v != beforeVersion {
		t.Errorf("旧代次重发推进了 task_version：%d，期望 %d", v, beforeVersion)
	}
	if state := h.scalarInt(t,
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); state != int(rcsv1.TaskState_TASK_RUNNING) {
		t.Errorf("旧代次重发改写了任务状态：%d，期望 RUNNING(%d)",
			state, int(rcsv1.TaskState_TASK_RUNNING))
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND task_id=$2 AND lower(payload::text) LIKE '%finished%'`,
		h.siteID, taskID); n != 0 {
		t.Errorf("旧代次重发写了 WMS finished 回传：%d 条", n)
	}
	// 门禁台账必须可定位（发令门禁 dispatch.command + STALE_EPOCH）。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events
		 WHERE site_id=$1 AND operation='dispatch.command' AND reason LIKE '%STALE_EPOCH%'`,
		h.siteID); n == 0 {
		t.Errorf("证据缺失：缺少 dispatch.command/STALE_EPOCH 的门禁台账")
	}

	// 对照：把门禁文件同步到新代次后，当前代次下同一尝试必须放行
	// （证明拒绝来自代次栅栏，而不是夹具不可用）。
	h.writeGates(t, baseEpoch+1)
	currentReq := &rcsv1.SendCommandRequest{
		Context:   h.reqCtx("req-r0503-current", epoch(baseEpoch+1)),
		Target:    &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: gen},
		CommandId: "cmd-r0503", AttemptNo: 2, TaskId: taskID, StepId: "load-1",
		Payload: &rcsv1.SendCommandRequest_RobotAction{
			RobotAction: &rcsv1.DeviceAction{ActionType: "load"},
		},
	}
	if _, err := adapter.SendCommand(ctx, currentReq); err != nil {
		t.Fatalf("当前代次发令应放行，实际 %v", err)
	}
	adapter.mu.Lock()
	permits = adapter.permits
	adapter.mu.Unlock()
	if permits != 1 {
		t.Errorf("当前代次应放行一次，实际 %d 次（栅栏误伤）", permits)
	}
}
