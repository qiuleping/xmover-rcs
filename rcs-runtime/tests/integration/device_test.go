package integration

// D13 发令与现场证据集成测试（真 PG + bufconn 模拟适配端）：
// 会话登记（重放/新连接/旧代次）、许可检查、回执去重与乱序缺口、
// 丢回执恢复、旧会话拒绝、实占确认（未知占用保持保护）、状态快照基线、
// 交接幂等与补偿登记（关联原命令及操作者）。

import (
	"context"
	"net"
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
	if _, err := store.StartDeviceSession(ctx, "site-a", "AGV-1", "conn-1", "sim.v1", 0); err != nil {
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
	if _, err := store.StartDeviceSession(ctx, "site-a", "AGV-1", "conn-2", "sim.v1", 1); err != nil {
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
	if _, err := store.StartDeviceSession(ctx, "site-a", "LIFT-1", "conn-1", "sim.v1", 0); err != nil {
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
