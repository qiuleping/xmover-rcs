package integration

// D10 Lua 工作流集成测试（真 PG + bufconn 互联）：加载/求值/提交全链路、
// 检查点与步骤原子提交、运行器重启恢复（已提交动作只生效一次）、重复步骤、
// 旧求值响应丢弃、脚本阻塞与越权调用。

import (
	"context"
	"crypto/sha256"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/lua"
)

// startLuaServer 启动指定站点白名单的 rcs-lua gRPC 服务（bufconn）。
func startLuaServer(t *testing.T, allowed []string) rcsv1.LuaRuntimeClient {
	t.Helper()
	rt := lua.NewRuntime(lua.Options{})
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterLuaRuntimeServer(gs, lua.NewService(rt, allowed))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接 rcs-lua 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewLuaRuntimeClient(conn)
}

// loadScript 加载脚本并返回 WorkflowRef（站点上下文 site-a）。
func loadScript(t *testing.T, client rcsv1.LuaRuntimeClient, workflowID, revision, src string) *rcsv1.WorkflowRef {
	t.Helper()
	sum := sha256sum(src)
	reply, err := client.LoadWorkflow(context.Background(), &rcsv1.LoadWorkflowRequest{
		Context: ctxSite("site-a", "R-load"),
		Workflow: &rcsv1.WorkflowRef{
			WorkflowId: workflowID, WorkflowRevision: revision,
			RuntimeAbi: lua.ABI, SourceSha256: sum,
		},
		LuaSourceUtf8: []byte(src),
	})
	if err != nil {
		t.Fatalf("LoadWorkflow 失败: %v", err)
	}
	return reply.GetWorkflow()
}

// evalReq 构造求值请求（站点 site-a，任务版本 1）。
func evalReq(workflow *rcsv1.WorkflowRef, taskID string, cpVersion uint64,
	checkpoint map[string]any, evID string) *rcsv1.EvaluateNextStepRequest {
	cp := &structpb.Struct{}
	if len(checkpoint) > 0 {
		if s, err := structpb.NewStruct(checkpoint); err == nil {
			cp = s
		}
	}
	return &rcsv1.EvaluateNextStepRequest{
		Context:  ctxSite("site-a", "R-eval"),
		Workflow: workflow, TaskId: taskID, TaskVersion: 1,
		CheckpointVersion: cpVersion, EvaluationId: evID,
		Inputs:     &structpb.Struct{},
		Checkpoint: cp,
		BudgetMs:   1000,
		ReplaySeed: 7,
	}
}

// commitReq 构造核心提交输入。
func commitReq(taskID string, workflow *rcsv1.WorkflowRef, evID string, cpVersion uint64,
	reply *rcsv1.EvaluateNextStepReply) *core.WorkflowStepCommit {
	return &core.WorkflowStepCommit{
		TaskID:                    taskID,
		ExpectedTaskVersion:       1,
		Workflow:                  workflow,
		EvaluationID:              evID,
		InputsDigest:              "digest-" + evID,
		ExpectedCheckpointVersion: cpVersion,
		Reply:                     reply,
	}
}

// countCommandIntents 查询任务已提交命令意图条数（真 PG）。
func countCommandIntents(t *testing.T, testURL, taskID string) int {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var n int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.command_intents WHERE task_id=$1`, taskID).Scan(&n); err != nil {
		t.Fatalf("查询命令意图失败: %v", err)
	}
	return n
}

// pickupDeliverScript 跨楼层搬运脚本：第一步取货，第二步交付（检查点驱动分支）。
const pickupDeliverScript = `
local cp = rcs.checkpoint
if not cp.pickupDone then
  rcs.step("pickup", "conveyor.request_transfer", {
    handoverId = "H0", loadId = "L1", stationPointId = "P-01", direction = "LOAD",
    targetResourceId = "conv-1"
  })
  cp.pickupDone = true
else
  rcs.step("deliver", "conveyor.request_transfer", {
    handoverId = "H1", loadId = "L1", stationPointId = "P-02", direction = "UNLOAD",
    targetResourceId = "conv-2"
  })
end
`

// TestWorkflowFullCycleAndRecovery 全链路 + 运行器重启恢复：
// 提交动作步骤与命令意图落库，重启重试不重复动作，持久化检查点推进下一步。
func TestWorkflowFullCycleAndRecovery(t *testing.T) {
	ctx := context.Background()
	taskClient, _, testURL := startCore(t, "site-a")
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task: taskSpec("WF-001", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01"), actionSpec(rcsv1.TaskAction_UNLOAD, "P-02")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	luaClient := startLuaServer(t, []string{"site-a"})
	workflow := loadScript(t, luaClient, "wf-pick", "r1", pickupDeliverScript)

	// 第一步求值 → 提交（检查点、步骤、命令意图同事务）。
	eval1, err := luaClient.EvaluateNextStep(ctx, evalReq(workflow, taskID, 0, nil, "ev-1"))
	if err != nil {
		t.Fatalf("首次求值失败: %v", err)
	}
	if eval1.GetStep().GetKey() != "pickup" {
		t.Fatalf("第一步步骤 %s，期望 pickup", eval1.GetStep().GetKey())
	}
	res1, err := store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-1", 0, eval1))
	if err != nil {
		t.Fatalf("首次提交失败: %v", err)
	}
	if res1.AlreadyCommitted || res1.CheckpointVersion != 1 {
		t.Errorf("首次提交结果 %+v，期望版本 1 且新步骤", res1)
	}
	if n := countCommandIntents(t, testURL, taskID); n != 1 {
		t.Errorf("命令意图 %d，期望 1", n)
	}

	// 恢复状态：检查点已持久化，步骤已提交。
	state, err := store.GetWorkflowState(ctx, "site-a", taskID)
	if err != nil {
		t.Fatalf("查询工作流状态失败: %v", err)
	}
	if state.CheckpointVersion != 1 || len(state.Steps) != 1 || state.Steps[0].StepKey != "pickup" {
		t.Errorf("持久化状态错误: %+v", state)
	}
	if cp := state.Checkpoint.GetFields()["pickupDone"]; cp.GetBoolValue() != true {
		t.Errorf("检查点未持久化 pickupDone: %v", state.Checkpoint)
	}

	// 提交响应丢失后的原键重试：同响应幂等重放，动作只生效一次。
	resRetry, err := store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-1", 1, eval1))
	if err != nil {
		t.Fatalf("幂等重试失败: %v", err)
	}
	if !resRetry.AlreadyCommitted {
		t.Errorf("重试应幂等重放")
	}
	if n := countCommandIntents(t, testURL, taskID); n != 1 {
		t.Errorf("重试后命令意图 %d，期望仍 1（已提交动作只生效一次）", n)
	}

	// 运行器重启恢复：以持久化检查点重新求值 → 下一步 deliver，新步骤提交成功。
	eval2, err := luaClient.EvaluateNextStep(ctx, evalReq(workflow, taskID, 1,
		map[string]any{"pickupDone": true}, "ev-2"))
	if err != nil {
		t.Fatalf("恢复求值失败: %v", err)
	}
	if eval2.GetStep().GetKey() != "deliver" {
		t.Fatalf("恢复后步骤 %s，期望 deliver", eval2.GetStep().GetKey())
	}
	res2, err := store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-2", 1, eval2))
	if err != nil {
		t.Fatalf("恢复提交失败: %v", err)
	}
	if res2.AlreadyCommitted || res2.CheckpointVersion != 2 {
		t.Errorf("恢复提交结果 %+v，期望版本 2 新步骤", res2)
	}
	if n := countCommandIntents(t, testURL, taskID); n != 2 {
		t.Errorf("恢复后命令意图 %d，期望 2", n)
	}

	// 终态：complete 意图提交后不再推进检查点冲突。
	state2, _ := store.GetWorkflowState(ctx, "site-a", taskID)
	if state2.CheckpointVersion != 2 {
		t.Errorf("最终检查点版本 %d，期望 2", state2.CheckpointVersion)
	}
}

// TestWorkflowStepIdempotencyAndStaleEvaluation 重复步骤异意图冲突与旧求值响应丢弃，
// 且冲突不产生部分写入（检查点版本不推进）。
func TestWorkflowStepIdempotencyAndStaleEvaluation(t *testing.T) {
	ctx := context.Background()
	taskClient, _, testURL := startCore(t, "site-a")
	store, _ := core.NewStore(ctx, testURL)
	t.Cleanup(store.Close)

	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task: taskSpec("WF-002", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	luaClient := startLuaServer(t, []string{"site-a"})
	workflow := loadScript(t, luaClient, "wf-idem", "r1", pickupDeliverScript)

	eval1, err := luaClient.EvaluateNextStep(ctx, evalReq(workflow, taskID, 0, nil, "ev-1"))
	if err != nil {
		t.Fatalf("首次求值失败: %v", err)
	}
	if _, err := store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-1", 0, eval1)); err != nil {
		t.Fatalf("首次提交失败: %v", err)
	}

	// 重复步骤键异意图：同 key 但动作不同 → IDEMPOTENCY_CONFLICT，且检查点不推进。
	badReply := &rcsv1.EvaluateNextStepReply{
		Step:           eval1.GetStep(), // 同 (task, step_key, iteration)
		NextCheckpoint: eval1.GetNextCheckpoint(),
		Intent: &rcsv1.EvaluateNextStepReply_Action{
			Action: &rcsv1.WorkflowActionIntent{
				ActionType: "lift.request_floor", TargetResourceId: "lift-1",
				Parameters: &structpb.Struct{},
			},
		},
	}
	_, err = store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-bad", 1, badReply))
	if status.Code(err) != codes.AlreadyExists ||
		!containsMsg(err, "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("重复步骤异意图应冲突，got %v", err)
	}
	state, _ := store.GetWorkflowState(ctx, "site-a", taskID)
	if state.CheckpointVersion != 1 || len(state.Steps) != 1 {
		t.Errorf("冲突后状态被污染: %+v", state)
	}

	// 旧求值响应丢弃：expectedCheckpointVersion 落后于当前 → CHECKPOINT_CONFLICT。
	evalNew, err := luaClient.EvaluateNextStep(ctx, evalReq(workflow, taskID, 1,
		map[string]any{"pickupDone": true}, "ev-3"))
	if err != nil {
		t.Fatalf("二次求值失败: %v", err)
	}
	stale := commitReq(taskID, workflow, "ev-stale", 0, evalNew) // 旧版本 0
	if _, err := store.CommitWorkflowStep(ctx, "site-a", stale); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "CHECKPOINT_CONFLICT") {
		t.Fatalf("旧求值响应应丢弃，got %v", err)
	}
	// 任务版本冲突：expectedTaskVersion 落后 → VERSION_CONFLICT。
	versionConflict := commitReq(taskID, workflow, "ev-v", 1, evalNew)
	versionConflict.ExpectedTaskVersion = 99
	if _, err := store.CommitWorkflowStep(ctx, "site-a", versionConflict); status.Code(err) != codes.FailedPrecondition ||
		!containsMsg(err, "VERSION_CONFLICT") {
		t.Fatalf("任务版本冲突应拒绝，got %v", err)
	}

	// 正常推进仍可用：以当前版本 1 提交 deliver 步骤。
	if _, err := store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-3", 1, evalNew)); err != nil {
		t.Fatalf("推进提交失败: %v", err)
	}
	state2, _ := store.GetWorkflowState(ctx, "site-a", taskID)
	if state2.CheckpointVersion != 2 || len(state2.Steps) != 2 {
		t.Errorf("推进后状态错误: %+v", state2)
	}
}

// TestWorkflowWaitIntentPersisted wait 意图的等待记录随检查点落库并可恢复。
func TestWorkflowWaitIntentPersisted(t *testing.T) {
	ctx := context.Background()
	taskClient, _, testURL := startCore(t, "site-a")
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	rep, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task: taskSpec("WF-003", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()

	luaClient := startLuaServer(t, []string{"site-a"})
	workflow := loadScript(t, luaClient, "wf-wait", "r1",
		`rcs.wait("gate_handshake", "gate-1", "2026-12-17T00:00:00Z")`)

	eval, err := luaClient.EvaluateNextStep(ctx, evalReq(workflow, taskID, 0, nil, "ev-1"))
	if err != nil {
		t.Fatalf("求值失败: %v", err)
	}
	if eval.GetWait() == nil {
		t.Fatalf("意图不是 wait: %+v", eval.GetIntent())
	}
	if _, err := store.CommitWorkflowStep(ctx, "site-a",
		commitReq(taskID, workflow, "ev-1", 0, eval)); err != nil {
		t.Fatalf("提交 wait 失败: %v", err)
	}
	// wait 意图不产生命令意图。
	if n := countCommandIntents(t, testURL, taskID); n != 0 {
		t.Errorf("wait 不应产生命令意图，got %d", n)
	}
	// 恢复等待：GetWorkflowState 返回等待条件与期限。
	state, err := store.GetWorkflowState(ctx, "site-a", taskID)
	if err != nil {
		t.Fatalf("查询状态失败: %v", err)
	}
	if state.Wait == nil || state.Wait.GetEventType() != "gate_handshake" ||
		state.Wait.GetSubjectId() != "gate-1" {
		t.Errorf("等待记录未持久化: %+v", state.Wait)
	}
	if state.Wait.GetWaitUntil() == nil || state.Wait.GetWaitUntil().AsTime().Year() != 2026 {
		t.Errorf("等待期限未持久化: %+v", state.Wait.GetWaitUntil())
	}
}

// TestWorkflowScriptBlockedAndUnauthorized 脚本阻塞超预算（核心不提交）与越权调用拒绝。
func TestWorkflowScriptBlockedAndUnauthorized(t *testing.T) {
	ctx := context.Background()
	luaClient := startLuaServer(t, []string{"site-a"})

	// 脚本阻塞：无限循环在预算内被终止 → EVALUATION_TIMEOUT。
	blocked := loadScript(t, luaClient, "wf-hang", "r1",
		`local i = 0; while true do i = i + 1 end`)
	req := evalReq(blocked, "task-1", 0, nil, "ev-1")
	req.BudgetMs = 50
	_, err := luaClient.EvaluateNextStep(ctx, req)
	if status.Code(err) != codes.DeadlineExceeded ||
		!containsMsg(err, "EVALUATION_TIMEOUT") {
		t.Fatalf("阻塞脚本应超预算，got %v", err)
	}

	// 越权调用：非白名单站点加载与求值均拒绝（无业务写入）。
	other := ctxSite("site-other", "R-x")
	src := `rcs.step("pickup", "conveyor.request_transfer", {})`
	sum := sha256sum(src)
	_, err = luaClient.LoadWorkflow(ctx, &rcsv1.LoadWorkflowRequest{
		Context:       other,
		Workflow:      &rcsv1.WorkflowRef{WorkflowId: "wf-x", WorkflowRevision: "r1", RuntimeAbi: lua.ABI, SourceSha256: sum},
		LuaSourceUtf8: []byte(src),
	})
	if status.Code(err) != codes.PermissionDenied ||
		!containsMsg(err, "SITE_ACCESS_DENIED") {
		t.Fatalf("越权加载应拒绝，got %v", err)
	}
	_, err = luaClient.EvaluateNextStep(ctx, &rcsv1.EvaluateNextStepRequest{
		Context: other, Workflow: blocked, TaskId: "task-1", TaskVersion: 1,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("越权求值应拒绝，got %v", err)
	}
}

// sha256sum 计算字符串 SHA-256 摘要（脚本源码摘要校验用）。
func sha256sum(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// mapToStruct 把 map 转为 protobuf Struct；空 map 返回空 Struct。
func mapToStruct(t *testing.T, m map[string]any) *structpb.Struct {
	if len(m) == 0 {
		return &structpb.Struct{}
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatalf("构造 Struct 失败: %v", err)
	}
	return s
}

// containsMsg 判断 gRPC 错误消息是否包含子串。
func containsMsg(err error, sub string) bool {
	if err == nil {
		return false
	}
	return strings.Contains(status.Convert(err).Message(), sub)
}
