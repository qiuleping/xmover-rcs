package integration

// ACC-R05-02 负例（适配器重启后按原命令恢复，迟到/重复回执不得重复执行动作）。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R05-02、08 契约 §4（可靠控制事件）与不变量 I05/I07。
// 口径：
//   - 适配器重启（查询结果未知）且车型已签收去重能力时，核心按原 commandId 重发，
//     不产生新命令、不产生第二次物理动作；
//   - 旧会话迟到回执必须被 STALE_SESSION 拒绝，不推进任何结果；
//   - 同一 eventId 重复回执必须幂等（Duplicate=true），WMS finished 只写一次。

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1ACCR0502RestartLateAckSingleAction 覆盖重启重发、旧会话迟到回执与重复回执。
func TestQ1ACCR0502RestartLateAckSingleAction(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
	seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
	seedActiveActivation(t, testURL, siteID, "act-r0502")
	seedMapNodePose(t, testURL, siteID, "act-r0502", "map-lab", "P-01", 30, 40)

	ledger := newActionLedger()
	base := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	robot := &r0202RestartAdapter{fakeRobotAdapter: base}
	reportVehiclePose(t, store, siteID, "V-1", base.generation, "N1", "map-lab", 11, 22)
	// 任务由真实工作流生成命令意图（不手工插意图）：这样回执成功后工作流才能
	// 继续求值并收敛到终态，WMS 回传次数才有意义。
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-R0502", "P-01", "V-1")
	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	q1mWaitOrderKey(t, base, "RO-"+taskID+"-load-1-s1", 5*time.Second)
	first := q1mLatestAttempt(t, testURL, siteID, "V-1")

	// 适配器重启：核心查询结果未知 → 按原 commandId 重发（不产生新命令）。
	robot.restart()
	waitFor(t, 5*time.Second, func() bool {
		return queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND device_id='V-1' AND command_id=$2 AND attempt_no=2`,
			siteID, first.CommandID) == 1
	})
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id='V-1'`, siteID); n == 0 {
		t.Fatalf("重发未登记发送尝试")
	}
	if n := queryCount(t, testURL,
		`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id='V-1'`, siteID); n != 1 {
		t.Errorf("重启恢复产生了新命令：%d 个不同 command_id，期望复用原命令", n)
	}
	// 现场按命令 ID 幂等：同一命令重发不得重复执行物理动作。
	if got := ledger.count("pick"); got != 1 {
		t.Errorf("重启重发导致物理动作重复：pick 执行 %d 次，期望 1", got)
	}
	// 适配器恢复后重新认识该命令：停止“未知结果→重发”窗口，便于验证回执路径。
	robot.recover()
	time.Sleep(120 * time.Millisecond)

	// 新会话：重连后设备代次递增。
	ctx := context.Background()
	cur, err := store.GetDeviceSession(ctx, siteID, "V-1")
	if err != nil {
		t.Fatalf("读取当前会话失败: %v", err)
	}
	session, err := store.StartDeviceSession(ctx, siteID, nil, "V-1", "conn-v1-b", "fake.v1",
		cur.GetSessionGeneration(), "", "")
	if err != nil {
		t.Fatalf("登记新会话失败: %v", err)
	}
	newGen := session.GetSessionGeneration()
	if newGen <= base.generation {
		t.Fatalf("新会话代次未递增：%d（原 %d）", newGen, base.generation)
	}

	// 旧会话迟到回执：必须 STALE_SESSION 拒绝，且不写控制事件。
	_, err = store.ReportControlEvent(ctx, siteID, &rcsv1.ReportControlEventRequest{
		Context: devCtx(siteID),
		Session: &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: base.generation},
		EventId: "EV-R0502-STALE", ControlSeq: 9,
		Evidence: &rcsv1.ReportControlEventRequest_Execution{
			Execution: &rcsv1.ExecutionEvidence{
				CommandId: first.CommandID,
				ProtocolRef: &rcsv1.ProtocolCommandRef{
					ProtocolVersion: "fake", OrderId: first.OrderKey, OrderUpdateId: uint32Ptr(0),
				},
				State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
			},
		},
	})
	if err == nil || status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "STALE_SESSION") {
		t.Fatalf("旧会话迟到回执应以 STALE_SESSION 拒绝，实际 %v", err)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.control_events WHERE event_id='EV-R0502-STALE'`); n != 0 {
		t.Errorf("旧会话迟到回执写入了控制事件：%d 条", n)
	}

	// 新会话回执成功一次，同一 eventId 重复上报必须幂等。
	const eventID = "EV-R0502-1"
	ok := r0202Report(t, store, siteID, "V-1", newGen, 1, eventID, first.CommandID, first.OrderKey)
	if ok.GetDuplicate() {
		t.Fatalf("新会话首次回执不应被判重复")
	}
	dup := r0202Report(t, store, siteID, "V-1", newGen, 1, eventID, first.CommandID, first.OrderKey)
	if !dup.GetDuplicate() {
		t.Errorf("同一 eventId 重复回执未标记 Duplicate（幂等缺失）")
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.control_events WHERE event_id=$1`, eventID); n != 1 {
		t.Errorf("重复回执写入了多条控制事件：%d 条，期望 1", n)
	}

	// 回执必须落在被重发的同一条命令上（命令意图结果推进为 succeeded）。
	var resultState string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT coalesce(result_state,'') FROM rcs_core.command_intents
		 WHERE site_id=$1 AND task_id=$2 AND command_id=$3`,
		siteID, taskID, first.CommandID).Scan(&resultState); err != nil {
		t.Fatalf("读取命令意图结果失败: %v", err)
	}
	if resultState != "succeeded" {
		t.Errorf("回执未落在原命令上：command_id=%s result_state=%q，期望 succeeded",
			first.CommandID, resultState)
	}

	// 终态与 WMS 回传：finished 只允许一次，物理动作只允许一次。
	waitTaskState(t, testURL, siteID, taskID, rcsv1.TaskState_TASK_SUCCEEDED, 5*time.Second)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND task_id=$2 AND lower(payload::text) LIKE '%finished%'`,
		siteID, taskID); n != 1 {
		t.Errorf("WMS finished 回传次数 %d，期望 1", n)
	}
	if got := ledger.count("pick"); got != 1 {
		t.Errorf("全流程物理动作 pick 执行 %d 次，期望 1", got)
	}
}
