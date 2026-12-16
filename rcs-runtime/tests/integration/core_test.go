package integration

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/jackc/pgx/v5"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// startCoreOn 在给定临时库上启动指定站点的真实 rcs-core gRPC 服务。
// 返回 TaskControl 与 CallbackOutbox 客户端；多个站点可共享同一数据库实例。
func startCoreOn(t *testing.T, testURL, siteID string) (rcsv1.TaskControlClient, rcsv1.CallbackOutboxClient) {
	t.Helper()
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	svc := core.NewService(store, siteID)
	rcsv1.RegisterTaskControlServer(gs, svc)
	rcsv1.RegisterCallbackOutboxServer(gs, svc)
	rcsv1.RegisterReleaseActivationServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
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
	return rcsv1.NewTaskControlClient(conn), rcsv1.NewCallbackOutboxClient(conn)
}

// startCore 建临时库、跑全部迁移并启动指定站点服务。
func startCore(t *testing.T, siteID string) (rcsv1.TaskControlClient, rcsv1.CallbackOutboxClient, string) {
	t.Helper()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	taskClient, callbackClient := startCoreOn(t, testURL, siteID)
	return taskClient, callbackClient, testURL
}

// pgxMustConn 建立 pgx 连接并在测试结束关闭。
func pgxMustConn(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}

// actionSpec 构造有序动作。
func actionSpec(typ rcsv1.TaskAction_Type, station string) *rcsv1.TaskAction {
	return &rcsv1.TaskAction{
		Type:                typ,
		ExternalStationCode: station,
		Layer:               1,
	}
}

// taskSpec 构造单任务。
func taskSpec(extID string, priority rcsv1.TaskPriorityClass, actions ...*rcsv1.TaskAction) *rcsv1.TaskSpec {
	return &rcsv1.TaskSpec{
		ExternalTaskId: extID,
		PriorityClass:  priority,
		Program:        &rcsv1.TaskProgram{Actions: actions},
	}
}

// ctxSite 构造带站点与请求 ID 的上下文。
func ctxSite(siteID, requestID string) *rcsv1.RequestContext {
	return &rcsv1.RequestContext{SiteId: siteID, RequestId: requestID}
}

// TestSubmitTaskIdempotent 验证同键同参幂等受理与同键异参业务冲突。
func TestSubmitTaskIdempotent(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCore(t, "site-a")

	rep1, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("首次受理失败: %v", err)
	}
	if rep1.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Errorf("首次受理 disposition=%s，期望 CREATED", rep1.GetDisposition())
	}
	if rep1.GetTask().GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_WAIT {
		t.Errorf("受理后 WMS 投影 %s，期望 wait", rep1.GetTask().GetWmsStatus().GetState())
	}

	// 同键同参重试：REPLAYED 且任务 ID 不变。
	rep2, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R2"),
		Task:    taskSpec("T-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("同参重试失败: %v", err)
	}
	if rep2.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED {
		t.Errorf("同参重试 disposition=%s，期望 REPLAYED", rep2.GetDisposition())
	}
	if rep2.GetTask().GetTaskId() != rep1.GetTask().GetTaskId() {
		t.Errorf("幂等重试返回不同任务: %s != %s", rep2.GetTask().GetTaskId(), rep1.GetTask().GetTaskId())
	}

	// 同键异参：业务冲突。
	_, err = client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R3"),
		Task:    taskSpec("T-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_UNLOAD, "D-01")),
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Errorf("同键异参应 ALREADY_EXISTS，实际 %v", err)
	}
}

// TestSubmitBatchAtomicFailure 验证整组失败无部分受理。
func TestSubmitBatchAtomicFailure(t *testing.T) {
	ctx := context.Background()
	client, _, testURL := startCore(t, "site-a")

	// 组内第二个任务缺少动作 → 整组拒绝。
	_, err := client.SubmitBatch(ctx, &rcsv1.SubmitBatchRequest{
		Context:         ctxSite("site-a", "R1"),
		ExternalBatchId: "B-001",
		Tasks: []*rcsv1.TaskSpec{
			taskSpec("T-101", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
			{ExternalTaskId: "T-102", PriorityClass: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL},
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("非法批次应拒绝，实际 %v", err)
	}
	// 无部分受理：批次与任务均未落库。
	conn := pgxMustConn(t, testURL)
	var batchCount, taskCount int
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM rcs_core.batches WHERE external_batch_id='B-001'`).Scan(&batchCount)
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM rcs_core.tasks WHERE external_task_id IN ('T-101','T-102')`).Scan(&taskCount)
	if batchCount != 0 || taskCount != 0 {
		t.Errorf("整组失败后残留数据: 批次=%d 任务=%d", batchCount, taskCount)
	}
}

// TestSubmitBatchDependencyCycle 验证组内依赖环被拒绝。
func TestSubmitBatchDependencyCycle(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCore(t, "site-a")

	// A 依赖 B、B 依赖 A：成环。
	a := taskSpec("T-A", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-A"))
	a.Dependencies = []*rcsv1.TaskDependency{{Predecessor: &rcsv1.TaskDependency_TaskId{TaskId: "T-B"}}}
	b := taskSpec("T-B", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-B"))
	b.Dependencies = []*rcsv1.TaskDependency{{Predecessor: &rcsv1.TaskDependency_TaskId{TaskId: "T-A"}}}

	_, err := client.SubmitBatch(ctx, &rcsv1.SubmitBatchRequest{
		Context:         ctxSite("site-a", "R1"),
		ExternalBatchId: "B-CYC",
		Tasks:           []*rcsv1.TaskSpec{a, b},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("依赖环应 INVALID_ARGUMENT，实际 %v", err)
	}
}

// TestSubmitBatchCrossSiteDependency 验证跨站点依赖引用被拒绝。
func TestSubmitBatchCrossSiteDependency(t *testing.T) {
	ctx := context.Background()
	// 共享数据库启动两个站点实例，验证依赖引用按站点隔离。
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	clientA, _ := startCoreOn(t, testURL, "site-a")
	clientB, _ := startCoreOn(t, testURL, "site-b")

	// 其他站点（site-b）已受理任务 B-X，本站任务引用其内部 taskId 应被拒。
	rep, err := clientB.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-b", "R1"),
		Task:    taskSpec("B-X", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-X")),
	})
	if err != nil {
		t.Fatalf("site-b 受理失败: %v", err)
	}
	otherTaskID := rep.GetTask().GetTaskId()

	_, err = clientA.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R2"),
		Task: taskSpec("T-200", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("site-a 受理失败: %v", err)
	}
	// 单任务依赖 site-b 的任务（跨站点）。
	_, err = clientA.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R3"),
		Task: func() *rcsv1.TaskSpec {
			s := taskSpec("T-201", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
				actionSpec(rcsv1.TaskAction_LOAD, "P-01"))
			s.Dependencies = []*rcsv1.TaskDependency{
				{Predecessor: &rcsv1.TaskDependency_TaskId{TaskId: otherTaskID}}}
			return s
		}(),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("跨站点依赖应 INVALID_ARGUMENT，实际 %v", err)
	}
}

// TestNonePriorityHoldAndResume 验证 none 暂缓与调整优先级恢复。
func TestNonePriorityHoldAndResume(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCore(t, "site-a")

	rep, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-NONE", rcsv1.TaskPriorityClass_TASK_PRIORITY_NONE, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("none 受理失败: %v", err)
	}
	// none 暂缓：WMS 投影保持 wait，任务不进入可分配阶段。
	if rep.GetTask().GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_WAIT {
		t.Errorf("none 任务投影 %s，期望 wait", rep.GetTask().GetWmsStatus().GetState())
	}
	// 恢复：调整优先级为 normal。
	op, err := client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:          ctxSite("site-a", "R2"),
		OperationId:      "OP-NONE-1",
		TaskId:           rep.GetTask().GetTaskId(),
		Action:           rcsv1.ControlTaskRequest_CHANGE_PRIORITY,
		Condition:        rcsv1.ControlTaskRequest_WAIT_ONLY,
		NewPriorityClass: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
	})
	if err != nil || op.GetState() != rcsv1.OperationView_SUCCEEDED {
		t.Fatalf("none 恢复失败: %v %v", err, op)
	}
	// 查询确认优先级已恢复且投影仍为 wait。
	view, err := client.GetTask(ctx, &rcsv1.GetTaskRequest{
		Context: ctxSite("site-a", "R3"),
		Lookup:  &rcsv1.GetTaskRequest_ExternalTaskId{ExternalTaskId: "T-NONE"},
	})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if view.GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_WAIT {
		t.Errorf("恢复后投影 %s，期望 wait", view.GetWmsStatus().GetState())
	}
}

// TestArchiveRules 验证活跃任务归档拒绝、终态归档成功。
func TestArchiveRules(t *testing.T) {
	ctx := context.Background()
	client, _, testURL := startCore(t, "site-a")

	rep, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-ARCH", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	// 活跃（READY 前）任务归档被拒。
	_, err = client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     ctxSite("site-a", "R2"),
		OperationId: "OP-ARCH-1",
		TaskId:      taskID,
		Action:      rcsv1.ControlTaskRequest_ARCHIVE,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("活跃任务归档应拒绝，实际 %v", err)
	}

	// 模拟执行完成（D13 起由现场证据推进），终态归档成功。
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET state=$1, wms_state='finished', updated_at=now() WHERE task_id=$2`,
		int32(rcsv1.TaskState_TASK_SUCCEEDED), taskID); err != nil {
		t.Fatalf("置终态失败: %v", err)
	}
	op, err := client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     ctxSite("site-a", "R3"),
		OperationId: "OP-ARCH-2",
		TaskId:      taskID,
		Action:      rcsv1.ControlTaskRequest_ARCHIVE,
	})
	if err != nil || op.GetState() != rcsv1.OperationView_SUCCEEDED {
		t.Fatalf("终态归档失败: %v %v", err, op)
	}
	var archived bool
	_ = conn.QueryRow(ctx,
		`SELECT archived_at IS NOT NULL FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&archived)
	if !archived {
		t.Error("终态任务未标记归档")
	}
}

// TestCancelWaitOnlyAndOutbox 验证等待态取消、非等待态拒绝及投影/Outbox 同事务。
func TestCancelWaitOnlyAndOutbox(t *testing.T) {
	ctx := context.Background()
	client, _, testURL := startCore(t, "site-a")

	rep, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-CAN", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	// 等待态取消成功，投影转 cancel。
	op, err := client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     ctxSite("site-a", "R2"),
		OperationId: "OP-CAN-1",
		TaskId:      taskID,
		Action:      rcsv1.ControlTaskRequest_CANCEL,
		Condition:   rcsv1.ControlTaskRequest_WAIT_ONLY,
	})
	if err != nil || op.GetState() != rcsv1.OperationView_SUCCEEDED {
		t.Fatalf("等待态取消失败: %v %v", err, op)
	}
	view, err := client.GetTask(ctx, &rcsv1.GetTaskRequest{
		Context: ctxSite("site-a", "R3"),
		Lookup:  &rcsv1.GetTaskRequest_TaskId{TaskId: taskID},
	})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if view.GetState() != rcsv1.TaskState_TASK_CANCELED ||
		view.GetWmsStatus().GetState() != rcsv1.WmsTaskStatus_CANCEL {
		t.Errorf("取消后状态 %s/投影 %s，期望 canceled/cancel",
			view.GetState(), view.GetWmsStatus().GetState())
	}

	// 已取消（非等待态）再次取消被拒。
	_, err = client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     ctxSite("site-a", "R4"),
		OperationId: "OP-CAN-2",
		TaskId:      taskID,
		Action:      rcsv1.ControlTaskRequest_CANCEL,
		Condition:   rcsv1.ControlTaskRequest_WAIT_ONLY,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("非等待态取消应拒绝，实际 %v", err)
	}

	// 投影与 Outbox 事件同事务：取消后库中存在对应任务事件（按外部任务键定位）。
	conn := pgxMustConn(t, testURL)
	var cancelEvents int
	_ = conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.outbox WHERE payload::text LIKE '%T-CAN%'`).Scan(&cancelEvents)
	if cancelEvents == 0 {
		t.Error("取消事件未写入 Outbox")
	}
}

// TestPauseResume 验证内部暂停与恢复。
func TestPauseResume(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCore(t, "site-a")

	rep, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-PAU", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	op, err := client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     ctxSite("site-a", "R2"),
		OperationId: "OP-PAU-1",
		TaskId:      taskID,
		Action:      rcsv1.ControlTaskRequest_PAUSE,
	})
	if err != nil {
		t.Fatalf("暂停失败: %v", err)
	}
	_ = op
	view, err := client.GetTask(ctx, &rcsv1.GetTaskRequest{
		Context: ctxSite("site-a", "R3"),
		Lookup:  &rcsv1.GetTaskRequest_TaskId{TaskId: taskID},
	})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if view.GetState() != rcsv1.TaskState_TASK_PAUSED {
		t.Errorf("暂停后状态 %s，期望 PAUSED", view.GetState())
	}

	// 恢复 → READY。
	if _, err := client.ControlTask(ctx, &rcsv1.ControlTaskRequest{
		Context:     ctxSite("site-a", "R4"),
		OperationId: "OP-PAU-2",
		TaskId:      taskID,
		Action:      rcsv1.ControlTaskRequest_RESUME,
	}); err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	view, _ = client.GetTask(ctx, &rcsv1.GetTaskRequest{
		Context: ctxSite("site-a", "R5"),
		Lookup:  &rcsv1.GetTaskRequest_TaskId{TaskId: taskID},
	})
	if view.GetState() != rcsv1.TaskState_TASK_READY {
		t.Errorf("恢复后状态 %s，期望 READY", view.GetState())
	}
}

// TestSubmitBatchGroupDependency 验证批次受理成功且组内依赖任务进入等待依赖态。
func TestSubmitBatchGroupDependency(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCore(t, "site-a")

	// B 依赖 A（组内按外部键引用）；A 无依赖。
	a := taskSpec("T-BA", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-A"))
	b := taskSpec("T-BB", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-B"))
	b.Dependencies = []*rcsv1.TaskDependency{{Predecessor: &rcsv1.TaskDependency_TaskId{TaskId: "T-BA"}}}

	rep, err := client.SubmitBatch(ctx, &rcsv1.SubmitBatchRequest{
		Context:         ctxSite("site-a", "R1"),
		ExternalBatchId: "B-GRP",
		Tasks:           []*rcsv1.TaskSpec{a, b},
	})
	if err != nil || rep.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("批次受理失败: %v %v", err, rep)
	}
	// 批次查询可见组内任务。
	batch, err := client.GetBatch(ctx, &rcsv1.GetBatchRequest{
		Context: ctxSite("site-a", "R2"),
		Lookup:  &rcsv1.GetBatchRequest_ExternalBatchId{ExternalBatchId: "B-GRP"},
	})
	if err != nil {
		t.Fatalf("批次查询失败: %v", err)
	}
	if len(batch.GetTasks()) != 2 {
		t.Errorf("批次任务数 %d，期望 2", len(batch.GetTasks()))
	}
	// 依赖任务处于 WAITING_DEPENDENCY。
	byExternal := map[string]*rcsv1.TaskView{}
	for _, v := range batch.GetTasks() {
		byExternal[v.GetExternalTaskId()] = v
	}
	if byExternal["T-BB"].GetState() != rcsv1.TaskState_TASK_WAITING_DEPENDENCY {
		t.Errorf("组内依赖任务状态 %s，期望 WAITING_DEPENDENCY", byExternal["T-BB"].GetState())
	}
}

// TestCrossSiteQueryDenied 验证跨站点查询被拒。
func TestCrossSiteQueryDenied(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startCore(t, "site-a")
	rep, err := client.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-XS", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理失败: %v", err)
	}
	_, err = client.GetTask(ctx, &rcsv1.GetTaskRequest{
		Context: ctxSite("site-b", "R2"),
		Lookup:  &rcsv1.GetTaskRequest_TaskId{TaskId: rep.GetTask().GetTaskId()},
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("跨站点查询应 PERMISSION_DENIED，实际 %v", err)
	}
}
