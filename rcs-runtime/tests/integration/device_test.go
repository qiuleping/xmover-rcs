package integration

// D13 发令与现场证据集成测试（真 PG + bufconn 模拟适配端）：
// 会话登记（重放/新连接/旧代次）、许可检查、回执去重与乱序缺口、
// 丢回执恢复、旧会话拒绝、实占确认（未知占用保持保护）、状态快照基线、
// 交接幂等与补偿登记（关联原命令及操作者）。

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// startCoreEvents 建临时库并启动含 DeviceEvents 的核心 gRPC 服务（模拟适配端）。
func startCoreEvents(t *testing.T, siteID string) (rcsv1.DeviceEventsClient, *core.Store, string) {
	t.Helper()
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterDeviceEventsServer(gs, core.NewService(store, siteID))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewDeviceEventsClient(conn), store, testURL
}

// devCtx 构造设备请求上下文。
func devCtx(siteID string) *rcsv1.RequestContext {
	return &rcsv1.RequestContext{SiteId: siteID, RequestId: "R-dev"}
}

// sessionReq 构造会话请求。
func sessionReq(siteID, deviceID, connID string, expected uint64) *rcsv1.StartDeviceSessionRequest {
	return &rcsv1.StartDeviceSessionRequest{
		Context: devCtx(siteID), DeviceId: deviceID, ConnectionId: connID,
		ExpectedSessionGeneration: expected, DeviceProfileRevision: "sim.v1",
	}
}

// TestDeviceSessionRegistration 会话登记：重放幂等、新连接取新代次、旧代次拒绝。
func TestDeviceSessionRegistration(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCoreEvents(t, "site-a")

	// 未登记返回 0。
	cur, err := client.GetDeviceSession(ctx, &rcsv1.DeviceRequest{
		Context: devCtx("site-a"), DeviceId: "AGV-1",
	})
	if err != nil || cur.GetSessionGeneration() != 0 {
		t.Fatalf("未登记应返回 0: %v %+v", err, cur)
	}
	// 新会话：代次 1。
	rep1, err := client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-1", 0))
	if err != nil || rep1.GetSessionGeneration() != 1 || !rep1.GetCurrent() {
		t.Fatalf("新会话应 gen 1: %v %+v", err, rep1)
	}
	// 同一连接重放：幂等返回原会话。
	rep2, err := client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-1", 1))
	if err != nil || rep2.GetSessionGeneration() != 1 {
		t.Fatalf("同连接重放应 gen 1: %v %+v", err, rep2)
	}
	// 新连接：比较版本取得新代次 2。
	rep3, err := client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-2", 1))
	if err != nil || rep3.GetSessionGeneration() != 2 {
		t.Fatalf("新连接应 gen 2: %v %+v", err, rep3)
	}
	// 旧代次登记：预期代次与当前不符 → VERSION_CONFLICT。
	if _, err := client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-3", 1)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("旧代次应拒绝: %v", err)
	}
	// 跨站点拒绝。
	if _, err := client.GetDeviceSession(ctx, &rcsv1.DeviceRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-other", RequestId: "R"}, DeviceId: "AGV-1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("跨站点应拒绝: %v", err)
	}
}

// TestCommandPermitAndReceipt 许可检查、执行回执去重、丢回执恢复与旧会话拒绝。
func TestCommandPermitAndReceipt(t *testing.T) {
	ctx := context.Background()
	taskClient, _, testURL := startCore(t, "site-a")
	store, _ := core.NewStore(ctx, testURL)
	t.Cleanup(store.Close)

	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: devCtx("site-a"),
		Task: taskSpec("EX-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	// 会话登记。
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "AGV-1", "conn-1", "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}

	// 创建命令意图（D10 提交链路）。
	wf := &rcsv1.WorkflowRef{WorkflowId: "wf-1", WorkflowRevision: "r1", RuntimeAbi: "rcs.lua.v1"}
	commitStep := func(key string, cpVersion uint64) {
		t.Helper()
		reply := &rcsv1.EvaluateNextStepReply{
			Step:           &rcsv1.StepKey{Key: key, Iteration: 1},
			NextCheckpoint: &structpb.Struct{},
			Intent: &rcsv1.EvaluateNextStepReply_Action{
				Action: &rcsv1.WorkflowActionIntent{
					ActionType: "conveyor.request_transfer",
					Parameters: &structpb.Struct{},
				},
			},
		}
		if _, err := store.CommitWorkflowStep(ctx, "site-a", &core.WorkflowStepCommit{
			TaskID: taskID, ExpectedTaskVersion: 1, Workflow: wf,
			EvaluationID: "ev-" + key, InputsDigest: "d-" + key,
			ExpectedCheckpointVersion: cpVersion, Reply: reply,
		}); err != nil {
			t.Fatalf("提交意图 %s 失败: %v", key, err)
		}
	}
	commitStep("pickup", 0)

	// 发令出口：登记发送尝试（命令关联意图）。
	expiresAt := time.Now().Add(time.Minute)
	sendRep, err := store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
		SiteID: "site-a", DeviceID: "AGV-1", SessionGeneration: 1,
		CommandID: "CMD-1", AttemptNo: 1, TaskID: taskID, StepKey: "pickup", StepIteration: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "2.1.0", OrderId: "RO-1", OrderUpdateId: protoU32(0)},
		ExpiresAt:   &expiresAt,
	})
	if err != nil || sendRep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("登记发送尝试失败: %v %+v", err, sendRep)
	}
	// 同命令同尝试号重试：幂等返回已有（传输重试复用原 commandId 与协议关联）。
	retry, err := store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
		SiteID: "site-a", DeviceID: "AGV-1", SessionGeneration: 1,
		CommandID: "CMD-1", AttemptNo: 1, TaskID: taskID, StepKey: "pickup", StepIteration: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "2.1.0", OrderId: "RO-1", OrderUpdateId: protoU32(0)},
		ExpiresAt:   &expiresAt,
	})
	if err != nil || retry.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("发送尝试重试应幂等: %v", err)
	}

	// 许可检查：返回最晚发令时间（到期时间）。
	permit, err := store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "CMD-1", AttemptNo: 1,
	})
	if err != nil || permit.GetPermittedUntil() == nil {
		t.Fatalf("许可检查失败: %v %+v", err, permit)
	}
	// R15/S3：携带计划 protocolRef 时核心按五字段比对（lastSequenceId 不参与）。
	if _, err := store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "CMD-1", AttemptNo: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{
			ProtocolVersion: "2.1.0", OrderId: "RO-1", OrderUpdateId: protoU32(0),
			LastSequenceId: protoU32(99), // 不参与比对
		},
	}); err != nil {
		t.Fatalf("匹配协议引用应许可: %v", err)
	}
	if _, err := store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "CMD-1", AttemptNo: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "2.1.0", OrderId: "RO-X"},
	}); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "PROTOCOL_REF_CONFLICT") {
		t.Fatalf("协议引用不一致应 PROTOCOL_REF_CONFLICT: %v", err)
	}
	// R1/M5：存在订单序号状态行时返回上一单已确认尾序号（供重启接管）。
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.order_sequence_state
		 (site_id, device_id, robot_order_key, last_planned_seq, last_confirmed_seq, confirmed_update_index)
		 VALUES ('site-a','AGV-1','RO-1',4,4,0)`); err != nil {
		t.Fatalf("写入订单序号状态失败: %v", err)
	}
	seqPermit, err := store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "CMD-1", AttemptNo: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "2.1.0", OrderId: "RO-1"},
	})
	if err != nil || seqPermit.LastConfirmedSequence == nil || *seqPermit.LastConfirmedSequence != 4 {
		t.Fatalf("已确认尾序号应返回 4: %v %+v", err, seqPermit)
	}
	// 未登记命令拒绝。
	if _, err := store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		CommandId: "CMD-NOPE", AttemptNo: 1,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("未登记命令应 NotFound: %v", err)
	}
	// 旧会话许可拒绝。
	if _, err := store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 0},
		CommandId: "CMD-1", AttemptNo: 1,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("旧会话许可应拒绝: %v", err)
	}

	// 丢回执：命令已外发但未收到回执 → 保持 attempted（重启后按原键对账）。
	if st := commandResult(t, testURL, "CMD-1"); st != "attempted" {
		t.Fatalf("丢回执后应保持 attempted: %s", st)
	}

	// 执行回执：成功事件推进命令意图（动作只生效一次）。
	recv := func(eventID string, seq uint64) (*rcsv1.ReportControlEventReply, error) {
		return store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
			Context: devCtx("site-a"),
			Session: &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Execution{
				Execution: &rcsv1.ExecutionEvidence{
					CommandId: "CMD-1", State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
					EvidenceSource: "sim.adapter",
				},
			},
		})
	}
	r1, err := recv("EV-1", 1)
	if err != nil || r1.GetCommittedControlSeq() != 1 || r1.GetDuplicate() {
		t.Fatalf("执行回执失败: %v %+v", err, r1)
	}
	// 命令意图终态确认（补报后恢复成功）。
	if st := commandResult(t, testURL, "CMD-1"); st != "succeeded" {
		t.Fatalf("命令结果 %s，期望 succeeded", st)
	}
	// 重复同事件：幂等返回原结果，不再推进。
	rdup, err := recv("EV-1", 2)
	if err != nil || !rdup.GetDuplicate() || rdup.GetCommittedControlSeq() != 1 {
		t.Fatalf("重复事件应幂等: %v %+v", err, rdup)
	}
	// 动作次数：命令意图与发送尝试各一条（动作只生效一次）。
	if n := countCommandIntents(t, testURL, taskID); n != 1 {
		t.Fatalf("命令意图 %d，期望 1（动作只生效一次）", n)
	}
	if n := countSendAttempts(t, testURL, "AGV-1"); n != 1 {
		t.Fatalf("发送尝试 %d，期望 1", n)
	}

	// 第二个命令（对应 deliver 步骤）：会话推进后旧代次回执拒绝。
	commitStep("deliver", 1)
	expires2 := time.Now().Add(time.Minute)
	if _, err := store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
		SiteID: "site-a", DeviceID: "AGV-1", SessionGeneration: 1,
		CommandID: "CMD-2", AttemptNo: 1, TaskID: taskID, StepKey: "deliver", StepIteration: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "2.1.0", OrderId: "RO-2", OrderUpdateId: protoU32(0)},
		ExpiresAt:   &expires2,
	}); err != nil {
		t.Fatalf("登记第二个发送尝试失败: %v", err)
	}
	// 会话推进后，旧代次回执拒绝（旧回执无法覆盖当前结果）。
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "AGV-1", "conn-2", "sim.v1", 1, "", ""); err != nil {
		t.Fatalf("新会话登记失败: %v", err)
	}
	if _, err := store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
		Context: devCtx("site-a"),
		Session: &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
		EventId: "EV-3", ControlSeq: 2, ObservedAt: timestamppb.Now(),
		Evidence: &rcsv1.ReportControlEventRequest_Execution{
			Execution: &rcsv1.ExecutionEvidence{CommandId: "CMD-2", State: rcsv1.ExecutionState_EXECUTION_FAILED},
		},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("旧会话回执应拒绝: %v", err)
	}
}

// TestControlEventSeqAndOccupancy 序号缺口冻结与实占确认（未知占用保持保护）。
func TestControlEventSeqAndOccupancy(t *testing.T) {
	ctx := context.Background()
	_, store, testURL := startCoreEvents(t, "site-a")
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "LIFT-1", "conn-1", "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	occ := func(eventID string, seq uint64, state rcsv1.OccupancyState) (*rcsv1.ReportControlEventReply, error) {
		ver := uint64(3)
		return store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
			Context: devCtx("site-a"),
			Session: &rcsv1.DeviceSession{DeviceId: "LIFT-1", SessionGeneration: 1},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Occupancy{
				Occupancy: &rcsv1.ResourceObservation{
					ResourceId: "lift-1", Occupancy: state, AuthorizationVersion: &ver,
					SensorOrSourceId: "LIFT-1", ObservedAt: timestamppb.Now(),
				},
			},
		})
	}
	// 实占确认。
	if _, err := occ("EV-1", 1, rcsv1.OccupancyState_OCCUPANCY_OCCUPIED); err != nil {
		t.Fatalf("实占上报失败: %v", err)
	}
	if st := occupancyState(t, testURL, "lift-1"); st != "occupied" {
		t.Fatalf("实占状态 %s，期望 occupied", st)
	}
	// 序号缺口：跳过 seq 3 → 拒绝（触发冻结与对账）。
	if _, err := occ("EV-2", 3, rcsv1.OccupancyState_OCCUPANCY_OCCUPIED); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "CONTROL_SEQ_GAP") {
		t.Fatalf("序号缺口应拒绝: %v", err)
	}
	// 重复序号：seq 1 再次 → 拒绝。
	if _, err := occ("EV-3", 1, rcsv1.OccupancyState_OCCUPANCY_CLEAR); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("重复序号应拒绝: %v", err)
	}
	// 正常推进 seq 2 → 未知占用（保持保护，不释放授权）。
	if _, err := occ("EV-4", 2, rcsv1.OccupancyState_OCCUPANCY_UNKNOWN); err != nil {
		t.Fatalf("占用上报失败: %v", err)
	}
	if st := occupancyState(t, testURL, "lift-1"); st != "unknown" {
		t.Fatalf("未知占用状态 %s，期望 unknown（保持保护）", st)
	}
}

// TestDeviceStateBaseline 状态快照：fullSnapshot 基线、旧样本与旧会话拒绝。
func TestDeviceStateBaseline(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCoreEvents(t, "site-a")
	if _, err := client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-1", 0)); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	snap := func(seq uint64) (*rcsv1.ReportDeviceStateReply, error) {
		return client.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
			Context: devCtx("site-a"),
			Snapshot: &rcsv1.DeviceSnapshot{
				Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
				SnapshotSeq: seq, Mode: rcsv1.DeviceSnapshot_AUTOMATIC,
			},
		})
	}
	// 首次上报建立基线。
	if _, err := snap(10); err != nil {
		t.Fatalf("基线快照失败: %v", err)
	}
	// 普通快照按序合并。
	if _, err := snap(11); err != nil {
		t.Fatalf("普通快照失败: %v", err)
	}
	// 旧样本拒绝。
	if _, err := snap(10); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "STALE_SNAPSHOT") {
		t.Fatalf("旧样本应拒绝: %v", err)
	}
	// 旧会话拒绝。
	if _, err := client.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
		Context: devCtx("site-a"),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 0},
			SnapshotSeq: 12,
		},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("旧会话快照应拒绝: %v", err)
	}
}

// TestHandoverAndCompensation 交接幂等与补偿登记（关联原命令及操作者）。
func TestHandoverAndCompensation(t *testing.T) {
	ctx := context.Background()
	taskClient, _, testURL := startCore(t, "site-a")
	store, _ := core.NewStore(ctx, testURL)
	t.Cleanup(store.Close)

	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: devCtx("site-a"),
		Task: taskSpec("HO-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	// 交接：稳定 ID 生效一次。
	h1, err := store.RegisterHandover(ctx, &core.HandoverInput{
		SiteID: "site-a", TaskID: taskID, StepID: "S1", LoadID: "L1",
		FromPointID: "P-A", ToPointID: "P-B", Outcome: int32(rcsv1.HandoverResult_CONFIRMED),
		OccurredAt: time.Now(), Reason: "交接确认",
	})
	if err != nil {
		t.Fatalf("交接登记失败: %v", err)
	}
	h2, err := store.RegisterHandover(ctx, &core.HandoverInput{
		SiteID: "site-a", TaskID: taskID, StepID: "S1", LoadID: "L1",
		FromPointID: "P-A", ToPointID: "P-B", Outcome: int32(rcsv1.HandoverResult_CONFIRMED),
		OccurredAt: time.Now(),
	})
	if err != nil || h1.GetHandoverId() != h2.GetHandoverId() {
		t.Fatalf("同 ID 交接应幂等: %v %s vs %s", err, h1.GetHandoverId(), h2.GetHandoverId())
	}
	if n := handoverCount(t, testURL, taskID); n != 1 {
		t.Fatalf("交接记录 %d，期望 1（同 ID 只生效一次）", n)
	}

	// 补偿登记：关联原命令与操作者。
	cid, err := store.RegisterCompensation(ctx, "site-a", taskID, "CMD-1", "operator-zhang", "人工接管补偿")
	if err != nil || cid == "" {
		t.Fatalf("补偿登记失败: %v", err)
	}
	// 同原命令二次登记：唯一约束幂等（不新增，保留首条操作者）。
	if _, err := store.RegisterCompensation(ctx, "site-a", taskID, "CMD-1", "operator-li", "重复登记"); err != nil {
		t.Fatalf("补偿重复登记应幂等: %v", err)
	}
	conn := pgxMustConn(t, testURL)
	var actor string
	if err := conn.QueryRow(ctx,
		`SELECT actor_id FROM rcs_core.compensations WHERE site_id='site-a' AND original_command_id='CMD-1'`).
		Scan(&actor); err != nil {
		t.Fatalf("补偿查询失败: %v", err)
	}
	if actor != "operator-zhang" {
		t.Fatalf("补偿操作者 %s，期望 operator-zhang（首条保留）", actor)
	}
}

// TestCommandPermitAuthoritativeGuards 发令许可权威校验（Q02）：设备控制版本、
// 调度域冻结、人工接管、发送尝试处置状态、命令完成、资源授权与序号缺口冻结。
func TestCommandPermitAuthoritativeGuards(t *testing.T) {
	ctx := context.Background()
	taskClient, _, testURL := startCore(t, "site-a")
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	conn := pgxMustConn(t, testURL)

	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: devCtx("site-a"),
		Task: taskSpec("Q02-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "AGV-1", "conn-1", "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	// 车辆登记：控制版本 2、归属调度域 D1（active）。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state) VALUES ('D1','site-a','active')`); err != nil {
		t.Fatalf("插入调度域失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, device_control_version)
		 VALUES ('AGV-1','site-a','D1',2)`); err != nil {
		t.Fatalf("插入车辆失败: %v", err)
	}

	wf := &rcsv1.WorkflowRef{WorkflowId: "wf-q02", WorkflowRevision: "r1", RuntimeAbi: "rcs.lua.v1"}
	commitAction := func(key string, cpVersion uint64, targetResource string) {
		t.Helper()
		reply := &rcsv1.EvaluateNextStepReply{
			Step:           &rcsv1.StepKey{Key: key, Iteration: 1},
			NextCheckpoint: &structpb.Struct{},
			Intent: &rcsv1.EvaluateNextStepReply_Action{
				Action: &rcsv1.WorkflowActionIntent{
					ActionType: "conveyor.request_transfer", Parameters: &structpb.Struct{},
					TargetResourceId: targetResource,
				},
			},
		}
		if _, err := store.CommitWorkflowStep(ctx, "site-a", &core.WorkflowStepCommit{
			TaskID: taskID, ExpectedTaskVersion: 1, Workflow: wf,
			EvaluationID: "ev-" + key, InputsDigest: "d-" + key,
			ExpectedCheckpointVersion: cpVersion, Reply: reply,
		}); err != nil {
			t.Fatalf("提交意图 %s 失败: %v", key, err)
		}
	}
	registerAttempt := func(device string, gen uint64, cmd, step, orderID string) {
		t.Helper()
		expires := time.Now().Add(time.Minute)
		if _, err := store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
			SiteID: "site-a", DeviceID: device, SessionGeneration: gen,
			CommandID: cmd, AttemptNo: 1, TaskID: taskID, StepKey: step, StepIteration: 1,
			ProtocolRef: &rcsv1.ProtocolCommandRef{
				ProtocolVersion: "2.1.0", OrderId: orderID, OrderUpdateId: protoU32(0),
			},
			ExpiresAt: &expires,
		}); err != nil {
			t.Fatalf("登记发送尝试 %s 失败: %v", cmd, err)
		}
	}
	permit := func(device string, gen uint64, cmd string, ctl uint64) (*rcsv1.CheckCommandPermitReply, error) {
		return store.CheckCommandPermit(ctx, "site-a", &rcsv1.CheckCommandPermitRequest{
			Context:   devCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: device, SessionGeneration: gen},
			CommandId: cmd, AttemptNo: 1, DeviceControlVersion: ctl,
		})
	}

	commitAction("pick1", 0, "")
	registerAttempt("AGV-1", 1, "CMD-G1", "pick1", "RO-1")
	commitAction("pick2", 1, "lift-1")
	registerAttempt("AGV-1", 1, "CMD-G2", "pick2", "RO-2")

	// 1. 设备控制版本不一致拒绝；一致放行。
	if _, err := permit("AGV-1", 1, "CMD-G1", 0); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "VERSION_CONFLICT") {
		t.Fatalf("控制版本不一致应拒绝: %v", err)
	}
	if _, err := permit("AGV-1", 1, "CMD-G1", 2); err != nil {
		t.Fatalf("控制版本一致应许可: %v", err)
	}
	// 2. 所属调度域冻结拒绝。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.scheduling_domains SET state='frozen' WHERE domain_id='D1'`); err != nil {
		t.Fatalf("冻结域失败: %v", err)
	}
	if _, err := permit("AGV-1", 1, "CMD-G1", 2); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "DOMAIN_FROZEN") {
		t.Fatalf("调度域冻结应拒绝: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.scheduling_domains SET state='active' WHERE domain_id='D1'`); err != nil {
		t.Fatalf("解冻域失败: %v", err)
	}
	// 3. 人工接管（MANUAL）拒绝，恢复自动模式后放行。
	if _, err := store.ReportDeviceState(ctx, "site-a", &rcsv1.ReportDeviceStateRequest{
		Context: devCtx("site-a"),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
			SnapshotSeq: 1, Mode: rcsv1.DeviceSnapshot_MANUAL,
		},
	}); err != nil {
		t.Fatalf("上报人工接管失败: %v", err)
	}
	if _, err := permit("AGV-1", 1, "CMD-G1", 2); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "MANUAL_TAKEOVER") {
		t.Fatalf("人工接管应拒绝外发: %v", err)
	}
	if _, err := store.ReportDeviceState(ctx, "site-a", &rcsv1.ReportDeviceStateRequest{
		Context: devCtx("site-a"),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
			SnapshotSeq: 2, Mode: rcsv1.DeviceSnapshot_AUTOMATIC,
		},
	}); err != nil {
		t.Fatalf("恢复自动模式失败: %v", err)
	}
	if _, err := permit("AGV-1", 1, "CMD-G1", 2); err != nil {
		t.Fatalf("恢复自动模式应许可: %v", err)
	}
	// 4. 发送尝试处置状态非可外发（disposition 读出必须用于拒绝）。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.send_attempts SET disposition='failed' WHERE command_id='CMD-G1'`); err != nil {
		t.Fatalf("设置处置态失败: %v", err)
	}
	if _, err := permit("AGV-1", 1, "CMD-G1", 2); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "COMMAND_CLOSED") {
		t.Fatalf("处置态不可外发应拒绝: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.send_attempts SET disposition='committed' WHERE command_id='CMD-G1'`); err != nil {
		t.Fatalf("恢复处置态失败: %v", err)
	}

	// 5. 协议引用冲突的执行证据拒绝，命令结果保持 attempted。
	reportExec := func(eventID string, seq uint64, orderID string, st rcsv1.ExecutionState) error {
		_, err := store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
			Context: devCtx("site-a"),
			Session: &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Execution{
				Execution: &rcsv1.ExecutionEvidence{
					CommandId: "CMD-G1", State: st, EvidenceSource: "sim.adapter",
					ProtocolRef: &rcsv1.ProtocolCommandRef{
						ProtocolVersion: "2.1.0", OrderId: orderID, OrderUpdateId: protoU32(0),
					},
				},
			},
		})
		return err
	}
	if err := reportExec("EV-MISMATCH", 1, "RO-OTHER", rcsv1.ExecutionState_EXECUTION_SUCCEEDED); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "EVIDENCE_MISMATCH") {
		t.Fatalf("协议引用冲突证据应拒绝: %v", err)
	}
	if st := commandResult(t, testURL, "CMD-G1"); st != "attempted" {
		t.Fatalf("冲突证据不应推进命令结果: %s", st)
	}
	// 匹配协议引用的执行证据推进成功，随后命令已完成拒绝再次外发。
	if err := reportExec("EV-OK", 1, "RO-1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED); err != nil {
		t.Fatalf("执行证据失败: %v", err)
	}
	if st := commandResult(t, testURL, "CMD-G1"); st != "succeeded" {
		t.Fatalf("命令结果 %s，期望 succeeded", st)
	}
	if _, err := permit("AGV-1", 1, "CMD-G1", 2); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "COMMAND_COMPLETED") {
		t.Fatalf("命令已结束应拒绝外发: %v", err)
	}

	// 6. 资源授权：无有效预约拒绝，登记本设备预约后许可。
	if _, err := permit("AGV-1", 1, "CMD-G2", 2); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "RESOURCE_AUTH_MISSING") {
		t.Fatalf("无资源授权应拒绝: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, capacity_unit, window_start, window_end, state)
		 VALUES ('res-q02','site-a','D1','lift-1','cg', $1, 'AGV-1', 1, now(), now()+interval '10 minutes', 'RESERVED')`,
		taskID); err != nil {
		t.Fatalf("插入预约失败: %v", err)
	}
	if _, err := permit("AGV-1", 1, "CMD-G2", 2); err != nil {
		t.Fatalf("有资源授权应许可: %v", err)
	}

	// 7. 序号缺口持久冻结：新设备 AGV-2 缺口后许可拒绝；新会话解除冻结但旧代次尝试拒绝。
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "AGV-2", "conn-1", "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("AGV-2 会话登记失败: %v", err)
	}
	commitAction("pick3", 2, "")
	registerAttempt("AGV-2", 1, "CMD-G3", "pick3", "RO-3")
	reportOcc := func(device string, gen uint64, eventID string, seq uint64) error {
		ver := uint64(1)
		_, err := store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
			Context: devCtx("site-a"),
			Session: &rcsv1.DeviceSession{DeviceId: device, SessionGeneration: gen},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Occupancy{
				Occupancy: &rcsv1.ResourceObservation{
					ResourceId: "lift-2", Occupancy: rcsv1.OccupancyState_OCCUPANCY_OCCUPIED,
					AuthorizationVersion: &ver, SensorOrSourceId: device, ObservedAt: timestamppb.Now(),
				},
			},
		})
		return err
	}
	if err := reportOcc("AGV-2", 1, "EV-GAP", 2); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "CONTROL_SEQ_GAP") {
		t.Fatalf("序号缺口应拒绝: %v", err)
	}
	var frozen bool
	var frozenReason *string
	if err := conn.QueryRow(ctx,
		`SELECT frozen, frozen_reason FROM rcs_core.device_sessions WHERE device_id='AGV-2'`).
		Scan(&frozen, &frozenReason); err != nil || !frozen || frozenReason == nil || *frozenReason != "CONTROL_SEQ_GAP" {
		t.Fatalf("序号缺口应持久冻结: frozen=%v reason=%v err=%v", frozen, frozenReason, err)
	}
	if _, err := permit("AGV-2", 1, "CMD-G3", 0); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "DEVICE_FROZEN") {
		t.Fatalf("设备冻结应拒绝发令许可: %v", err)
	}
	// 冻结期间现场证据仍可上报（补齐序号），不阻断对账。
	if err := reportOcc("AGV-2", 1, "EV-FILL", 1); err != nil {
		t.Fatalf("冻结期间证据上报应允许: %v", err)
	}
	// 新会话（重连）解除冻结；旧代次发送尝试仍拒绝，新代次尝试允许。
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "AGV-2", "conn-2", "sim.v1", 1, "", ""); err != nil {
		t.Fatalf("AGV-2 新会话失败: %v", err)
	}
	if _, err := permit("AGV-2", 2, "CMD-G3", 0); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "STALE_SESSION") {
		t.Fatalf("旧代次发送尝试应拒绝: %v", err)
	}
	commitAction("pick4", 3, "")
	registerAttempt("AGV-2", 2, "CMD-G4", "pick4", "RO-4")
	if _, err := permit("AGV-2", 2, "CMD-G4", 0); err != nil {
		t.Fatalf("新会话解除冻结后应许可: %v", err)
	}
}

// TestOccupancyVersionAndTimeProtection 实占证据单调与保护（Q02）：
// 旧授权版本不得释放/降级当前保护（转未知保持保护）；旧观测时间不推进状态。
func TestOccupancyVersionAndTimeProtection(t *testing.T) {
	ctx := context.Background()
	_, store, testURL := startCoreEvents(t, "site-a")
	if _, err := store.StartDeviceSession(ctx, "site-a", nil, "LIFT-1", "conn-1", "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	conn := pgxMustConn(t, testURL)
	t0 := time.Now().UTC()
	report := func(eventID string, seq uint64, state rcsv1.OccupancyState, ver uint64, at time.Time) error {
		_, err := store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
			Context: devCtx("site-a"),
			Session: &rcsv1.DeviceSession{DeviceId: "LIFT-1", SessionGeneration: 1},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.New(at),
			Evidence: &rcsv1.ReportControlEventRequest_Occupancy{
				Occupancy: &rcsv1.ResourceObservation{
					ResourceId: "lift-occ", Occupancy: state,
					AuthorizationVersion: &ver, SensorOrSourceId: "LIFT-1",
					ObservedAt: timestamppb.New(at),
				},
			},
		})
		return err
	}
	// 1. 新授权版本占用确认。
	if err := report("EV-O1", 1, rcsv1.OccupancyState_OCCUPANCY_OCCUPIED, 5, t0); err != nil {
		t.Fatalf("实占上报失败: %v", err)
	}
	if st := occupancyState(t, testURL, "lift-occ"); st != "occupied" {
		t.Fatalf("实占状态 %s，期望 occupied", st)
	}
	// 2. 旧授权版本（3 < 5）声称清空：不得释放保护，转为 unknown 且保留较新授权版本。
	if err := report("EV-O2", 2, rcsv1.OccupancyState_OCCUPANCY_CLEAR, 3, t0.Add(time.Second)); err != nil {
		t.Fatalf("旧版本证据登记失败: %v", err)
	}
	var occ string
	var ver int64
	if err := conn.QueryRow(ctx,
		`SELECT occupancy, authorization_version FROM rcs_core.device_occupancy WHERE physical_resource_id='lift-occ'`).
		Scan(&occ, &ver); err != nil {
		t.Fatalf("查询实占失败: %v", err)
	}
	if occ != "unknown" || ver != 5 {
		t.Fatalf("旧授权版本应保持保护: occupancy=%s version=%d（期望 unknown/5）", occ, ver)
	}
	// 3. 观测时间回退（旧证据）不推进实占状态。
	if err := report("EV-O3", 3, rcsv1.OccupancyState_OCCUPANCY_CLEAR, 6, t0.Add(-time.Second)); err != nil {
		t.Fatalf("旧时间证据登记失败: %v", err)
	}
	if err := conn.QueryRow(ctx,
		`SELECT occupancy, authorization_version FROM rcs_core.device_occupancy WHERE physical_resource_id='lift-occ'`).
		Scan(&occ, &ver); err != nil {
		t.Fatalf("查询实占失败: %v", err)
	}
	if occ != "unknown" || ver != 5 {
		t.Fatalf("旧观测时间不应推进实占: occupancy=%s version=%d", occ, ver)
	}
	// 4. 较新授权版本与观测时间正常清空。
	if err := report("EV-O4", 4, rcsv1.OccupancyState_OCCUPANCY_CLEAR, 6, t0.Add(2*time.Second)); err != nil {
		t.Fatalf("新版本清空失败: %v", err)
	}
	if err := conn.QueryRow(ctx,
		`SELECT occupancy, authorization_version FROM rcs_core.device_occupancy WHERE physical_resource_id='lift-occ'`).
		Scan(&occ, &ver); err != nil {
		t.Fatalf("查询实占失败: %v", err)
	}
	if occ != "clear" || ver != 6 {
		t.Fatalf("新版本清空未生效: occupancy=%s version=%d（期望 clear/6）", occ, ver)
	}
}

// TestSessionSwitchEvidenceAtomic 换会话与回执同时发生（Q02）：二者在会话行锁上
// 串行，回执要么按旧代次完整生效（结果与事件同事务落库），要么以 STALE_SESSION
// 拒绝且无部分写入。
func TestSessionSwitchEvidenceAtomic(t *testing.T) {
	ctx := context.Background()
	client, store, testURL := startCoreEvents(t, "site-a")
	taskClient, _ := startCoreOn(t, testURL, "site-a")
	conn := pgxMustConn(t, testURL)

	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: devCtx("site-a"),
		Task: taskSpec("Q02-ATOM", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	if _, err := client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-1", 0)); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	wf := &rcsv1.WorkflowRef{WorkflowId: "wf-q02-atom", WorkflowRevision: "r1", RuntimeAbi: "rcs.lua.v1"}
	if _, err := store.CommitWorkflowStep(ctx, "site-a", &core.WorkflowStepCommit{
		TaskID: taskID, ExpectedTaskVersion: 1, Workflow: wf,
		EvaluationID: "ev-atom", InputsDigest: "d-atom", ExpectedCheckpointVersion: 0,
		Reply: &rcsv1.EvaluateNextStepReply{
			Step: &rcsv1.StepKey{Key: "pick", Iteration: 1}, NextCheckpoint: &structpb.Struct{},
			Intent: &rcsv1.EvaluateNextStepReply_Action{
				Action: &rcsv1.WorkflowActionIntent{ActionType: "conveyor.request_transfer", Parameters: &structpb.Struct{}},
			},
		},
	}); err != nil {
		t.Fatalf("提交意图失败: %v", err)
	}
	if _, err := store.RegisterSendAttempt(ctx, &core.SendAttemptInput{
		SiteID: "site-a", DeviceID: "AGV-1", SessionGeneration: 1,
		CommandID: "CMD-ATOM", AttemptNo: 1, TaskID: taskID, StepKey: "pick", StepIteration: 1,
		ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "2.1.0", OrderId: "RO-ATOM", OrderUpdateId: protoU32(0)},
	}); err != nil {
		t.Fatalf("登记发送尝试失败: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var switchErr, reportErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, switchErr = client.StartDeviceSession(ctx, sessionReq("site-a", "AGV-1", "conn-2", 1))
	}()
	go func() {
		defer wg.Done()
		<-start
		_, reportErr = store.ReportControlEvent(ctx, "site-a", &rcsv1.ReportControlEventRequest{
			Context: devCtx("site-a"),
			Session: &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
			EventId: "EV-ATOM", ControlSeq: 1, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Execution{
				Execution: &rcsv1.ExecutionEvidence{
					CommandId: "CMD-ATOM", State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
					EvidenceSource: "sim.adapter",
				},
			},
		})
	}()
	close(start)
	wg.Wait()
	if switchErr != nil {
		t.Fatalf("新会话登记应成功: %v", switchErr)
	}
	var events int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.control_events WHERE device_id='AGV-1' AND event_id='EV-ATOM'`).
		Scan(&events); err != nil {
		t.Fatalf("查询控制事件失败: %v", err)
	}
	if reportErr == nil {
		// 回执先于换会话生效：结果与事件同事务落库。
		if events != 1 || commandResult(t, testURL, "CMD-ATOM") != "succeeded" {
			t.Fatalf("回执成功时应完整生效: events=%d result=%s", events, commandResult(t, testURL, "CMD-ATOM"))
		}
	} else {
		// 会话先推进：旧代次回执拒绝且无部分写入。
		if status.Code(reportErr) != codes.FailedPrecondition || !containsMsg(reportErr, "STALE_SESSION") {
			t.Fatalf("旧代次回执应 STALE_SESSION: %v", reportErr)
		}
		if events != 0 || commandResult(t, testURL, "CMD-ATOM") != "attempted" {
			t.Fatalf("拒绝的回执不应部分写入: events=%d result=%s", events, commandResult(t, testURL, "CMD-ATOM"))
		}
	}
	var gen int64
	if err := conn.QueryRow(ctx,
		`SELECT session_generation FROM rcs_core.device_sessions WHERE device_id='AGV-1'`).Scan(&gen); err != nil || gen != 2 {
		t.Fatalf("会话代次 %d，期望 2（err=%v）", gen, err)
	}
}

// ---------- 查询辅助 ----------

// commandResult 查询命令意图结果状态。
func commandResult(t *testing.T, testURL, commandID string) string {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var st string
	if err := conn.QueryRow(context.Background(),
		`SELECT result_state FROM rcs_core.command_intents WHERE command_id=$1`, commandID).
		Scan(&st); err != nil {
		t.Fatalf("查询命令结果失败: %v", err)
	}
	return st
}

// countSendAttempts 查询设备发送尝试条数。
func countSendAttempts(t *testing.T, testURL, deviceID string) int {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var n int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.send_attempts WHERE device_id=$1`, deviceID).Scan(&n); err != nil {
		t.Fatalf("查询发送尝试失败: %v", err)
	}
	return n
}

// occupancyState 查询资源实占状态。
func occupancyState(t *testing.T, testURL, resourceID string) string {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var st string
	if err := conn.QueryRow(context.Background(),
		`SELECT occupancy FROM rcs_core.device_occupancy WHERE physical_resource_id=$1`, resourceID).
		Scan(&st); err != nil {
		t.Fatalf("查询实占失败: %v", err)
	}
	return st
}

// handoverCount 查询任务交接记录条数（同 ID 幂等验证）。
func handoverCount(t *testing.T, testURL, taskID string) int {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var n int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.handovers WHERE task_id=$1`, taskID).Scan(&n); err != nil {
		t.Fatalf("查询交接失败: %v", err)
	}
	return n
}

// protoU32 构造可选 uint32。
func protoU32(v uint32) *uint32 { return &v }
