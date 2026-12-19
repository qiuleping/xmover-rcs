package integration

// R1 订单序号状态集成测试（真 PG）：planned/confirmed 只在 ATTEMPTED 或执行
// 证据确认已执行后推进，RESULT_UNKNOWN 只写 planned，确认未执行回退 planned；
// 幂等键为（发送尝试，终态结果）；工作者派发时构造类型化订单并持久化协议引用。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// seedBindingIntent 插入任务与命令意图（回执证据按 command_id 定位）。
func seedBindingIntent(t *testing.T, testURL, siteID, taskID, commandID string) {
	t.Helper()
	ctx := context.Background()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class,
		  request_digest, program)
		 VALUES ($1,$2,'test',$1,4,3,'digest','{}'::jsonb)
		 ON CONFLICT (task_id) DO NOTHING`, taskID, siteID); err != nil {
		t.Fatalf("插入任务失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, command_id, device_id, session_generation, result_state)
		 VALUES ($1,$2,$3,'load-1',1,'robot.load','P-01','{}'::jsonb,$4,'V-1',1,'attempted')
		 ON CONFLICT (intent_id) DO NOTHING`, "intent-"+commandID, siteID, taskID, commandID); err != nil {
		t.Fatalf("插入命令意图失败: %v", err)
	}
}

// TestOrderSequenceStateMachine 覆盖 ATTEMPTED/未知/已执行/未执行四类迁移与幂等。
func TestOrderSequenceStateMachine(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	ctx := context.Background()
	conn := pgxMustConn(t, testURL)
	seedBindingIntent(t, testURL, "site-a", "TASK-SEQ", "cmd-seq-1")

	rep, err := store.StartDeviceSession(ctx, "site-a", nil, "V-1", "conn-seq", "fake.v1", 0, "", "")
	if err != nil {
		t.Fatalf("登记会话失败: %v", err)
	}
	orderKey := "RO-TASK-SEQ-load-1"
	register := func(attempt uint32, planned int) {
		t.Helper()
		seq := uint32(planned)
		update := uint32(0)
		if _, err := store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
			SiteID: "site-a", DeviceID: "V-1", SessionGeneration: rep.GetSessionGeneration(),
			CommandID: "cmd-seq-1", AttemptNo: attempt, TaskID: "TASK-SEQ", StepKey: "load-1",
			StepIteration: 1,
			ProtocolRef: &rcsv1.ProtocolCommandRef{
				ProtocolVersion: "2.1.0", OrderId: orderKey,
				OrderUpdateId: &update, LastSequenceId: &seq,
			},
			ExpiresAt: timePtr(time.Now().Add(time.Minute)),
		}); err != nil {
			t.Fatalf("登记发送尝试 %d 失败: %v", attempt, err)
		}
	}

	// 1. ATTEMPTED：计划与确认同时推进。
	register(1, 2)
	if err := store.RecordSendOutcome(ctx, &core.SendOutcomeInput{
		SiteID: "site-a", DeviceID: "V-1", CommandID: "cmd-seq-1", AttemptNo: 1,
		Disposition:   rcsv1.SendCommandReply_ATTEMPTED,
		RobotOrderKey: orderKey, PlannedSeq: 2, UpdateIndex: 0,
	}); err != nil {
		t.Fatalf("ATTEMPTED 处置失败: %v", err)
	}
	seq, _ := store.LoadOrderSequence(ctx, "site-a", "V-1", orderKey)
	if !seq.Found || seq.ConfirmedSeq != 2 || seq.PlannedSeq != 2 {
		t.Fatalf("ATTEMPTED 后序号状态错误: %+v", seq)
	}

	// 2. RESULT_UNKNOWN：只写 planned，confirmed 不推进。
	register(2, 4)
	if err := store.RecordSendOutcome(ctx, &core.SendOutcomeInput{
		SiteID: "site-a", DeviceID: "V-1", CommandID: "cmd-seq-1", AttemptNo: 2,
		Disposition:   rcsv1.SendCommandReply_RESULT_UNKNOWN,
		RobotOrderKey: orderKey, PlannedSeq: 4, UpdateIndex: 0,
	}); err != nil {
		t.Fatalf("RESULT_UNKNOWN 处置失败: %v", err)
	}
	seq, _ = store.LoadOrderSequence(ctx, "site-a", "V-1", orderKey)
	if seq.PlannedSeq != 4 || seq.ConfirmedSeq != 2 {
		t.Fatalf("结果不明应只推进 planned: %+v", seq)
	}

	// 3. 查询确认已执行：补推 confirmed，一次幂等。
	ev := &rcsv1.ExecutionEvidence{
		CommandId: "cmd-seq-1", ProtocolRef: &rcsv1.ProtocolCommandRef{OrderId: orderKey},
		State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED, ObservedAt: timestamppb.Now(),
	}
	if err := store.ApplyQueryEvidence(ctx, "site-a", "V-1", ev); err != nil {
		t.Fatalf("查询证据落库失败: %v", err)
	}
	seq, _ = store.LoadOrderSequence(ctx, "site-a", "V-1", orderKey)
	if seq.ConfirmedSeq != 4 {
		t.Fatalf("确认已执行应补推 confirmed=4: %+v", seq)
	}
	if err := store.ApplyQueryEvidence(ctx, "site-a", "V-1", ev); err != nil {
		t.Fatalf("重复证据应幂等: %v", err)
	}
	seq, _ = store.LoadOrderSequence(ctx, "site-a", "V-1", orderKey)
	if seq.ConfirmedSeq != 4 {
		t.Fatalf("重复证据二次推进序号: %+v", seq)
	}

	// 4. 确认未执行：planned 回退到 confirmed。
	register(3, 6)
	if err := store.RecordSendOutcome(ctx, &core.SendOutcomeInput{
		SiteID: "site-a", DeviceID: "V-1", CommandID: "cmd-seq-1", AttemptNo: 3,
		Disposition:   rcsv1.SendCommandReply_RESULT_UNKNOWN,
		RobotOrderKey: orderKey, PlannedSeq: 6, UpdateIndex: 0,
	}); err != nil {
		t.Fatalf("再次结果不明处置失败: %v", err)
	}
	notExecuted := &rcsv1.ExecutionEvidence{
		CommandId: "cmd-seq-1", ProtocolRef: &rcsv1.ProtocolCommandRef{OrderId: orderKey},
		State: rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED, ObservedAt: timestamppb.Now(),
	}
	if err := store.ApplyQueryEvidence(ctx, "site-a", "V-1", notExecuted); err != nil {
		t.Fatalf("确认未执行落库失败: %v", err)
	}
	seq, _ = store.LoadOrderSequence(ctx, "site-a", "V-1", orderKey)
	if seq.PlannedSeq != 4 || seq.ConfirmedSeq != 4 {
		t.Fatalf("确认未执行应回退 planned 到 confirmed: %+v", seq)
	}

	// 5. ReportControlEvent 路径同样推进序号（事件幂等键 eventId + controlSeq）。
	register(4, 8)
	if _, err := store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
		Context: devCtx("site-a"),
		Session: &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: rep.GetSessionGeneration()},
		EventId: "evt-seq-1", ControlSeq: 1, ObservedAt: timestamppb.Now(),
		Evidence: &rcsv1.ReportControlEventRequest_Execution{Execution: &rcsv1.ExecutionEvidence{
			CommandId: "cmd-seq-1", ProtocolRef: &rcsv1.ProtocolCommandRef{OrderId: orderKey},
			State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED, ObservedAt: timestamppb.Now(),
		}},
	}); err != nil {
		t.Fatalf("控制事件上报失败: %v", err)
	}
	seq, _ = store.LoadOrderSequence(ctx, "site-a", "V-1", orderKey)
	if seq.ConfirmedSeq != 8 {
		t.Fatalf("控制事件应补推 confirmed=8: %+v", seq)
	}
	var disposition string
	if err := conn.QueryRow(ctx,
		`SELECT disposition FROM rcs_core.send_attempts
		 WHERE device_id='V-1' AND command_id='cmd-seq-1' AND attempt_no=4`).Scan(&disposition); err != nil {
		t.Fatalf("查询发送尝试处置失败: %v", err)
	}
	if disposition != "succeeded" {
		t.Errorf("发送尝试终态=%q，期望 succeeded", disposition)
	}
}

// TestWorkerPersistsTypedOrderAndSequence 覆盖类型化订单派发与协议引用持久化：
// 订单携带 startSequence/releasedThroughSequence/businessPhase，发送尝试记录
// orderId/lastSequenceId，ATTEMPTED 后序号状态推进。
func TestWorkerPersistsTypedOrderAndSequence(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	seedWorkerSite(t, testURL, "site-a", "V-1")
	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", true, ledger)
	luaClient := startLuaServer(t, []string{"site-a"})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	taskID := submitLoadWaitUnload(t, store, "site-a", "EXT-R1-1")
	waitTaskState(t, testURL, "site-a", taskID, rcsv1.TaskState_TASK_SUCCEEDED, 5*time.Second)

	robot.mu.Lock()
	order := robot.lastOrder
	robot.mu.Unlock()
	if order == nil {
		t.Fatalf("工作者未下发类型化订单")
	}
	if order.GetStartSequence() != 0 || order.GetReleasedThroughSequence() == 0 {
		t.Errorf("订单序号/释放边界错误: start=%d released=%d",
			order.GetStartSequence(), order.GetReleasedThroughSequence())
	}
	if order.GetBusinessPhase() == rcsv1.BusinessPhase_BUSINESS_PHASE_UNSPECIFIED {
		t.Errorf("订单缺少业务阶段")
	}
	if len(order.GetNodes()) == 0 || len(order.GetNodes()[len(order.GetNodes())-1].GetActions()) == 0 {
		t.Errorf("订单缺少目标节点动作: %+v", order.GetNodes())
	}

	// 协议引用持久化：orderId 与计划尾序号可在发送尝试中追溯。
	var refRaw []byte
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT protocol_ref FROM rcs_core.send_attempts
		 WHERE task_id=$1 AND command_id LIKE 'cmd-%'
		 ORDER BY sent_at LIMIT 1`, taskID).Scan(&refRaw); err != nil {
		t.Fatalf("查询发送尝试协议引用失败: %v", err)
	}
	var ref map[string]any
	if err := json.Unmarshal(refRaw, &ref); err != nil {
		t.Fatalf("协议引用解析失败: %v", err)
	}
	if ref["orderId"] == nil || ref["lastSequenceId"] == nil {
		t.Errorf("协议引用缺少订单键或计划尾序号: %s", string(refRaw))
	}
	if !strings.HasPrefix(ref["orderId"].(string), "RO-"+taskID+"-") {
		t.Errorf("订单键未按任务步骤稳定生成: %v", ref["orderId"])
	}
	// 序号状态：每个机器人步骤确认尾序号为 2（两节点）或 0（单节点）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_sequence_state
		 WHERE site_id=$1 AND device_id='V-1' AND last_confirmed_seq = last_planned_seq
		   AND robot_order_key LIKE 'RO-' || $2 || '-%'`, "site-a", taskID); n < 1 {
		t.Errorf("订单序号状态未按 ATTEMPTED 推进")
	}
}

// timePtr 返回时间指针（发送期限赋值）。
func timePtr(t time.Time) *time.Time { return &t }
