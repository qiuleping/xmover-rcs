package integration

// Q1 许可不可达退避用例（真 PG）：临时许可拒绝必须按同一命令指数退避，
// 不得每 tick 用新的尝试号重派；连续失败预算用尽后冻结对账。
//
// 口径（架构裁定）：同一 (taskId, stepKey, commandId) 连续失败第 n 次的重派间隔为
// min(ResendAfter × 2^(n-1), 30s)，ResendAfter 缺省 2s；临时许可拒绝不得新建
// commandId，只有订单内容变化或换段才换键；ResendBudget 缺省 8 次/步骤为硬上限，
// 用尽后写 frozen 台账 + 告警，任务保持 RUNNING、不写失败终态；适配器侧不重试
// 许可，只由核心重派。
//
// 适配器以“发送前拒绝”模拟许可不可达（REJECTED_BEFORE_SEND），与现场
// rcs-vda5050 在 CheckCommandPermit 失败/缺 permittedUntil 时的 fail-closed 行为一致。

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// permitRejectRobot 模拟许可不可达的机器人适配器：每次下发都在发送前拒绝，
// 且不登记命令（QueryExecution 返回未找到），因此核心只能按“未送达”处理。
type permitRejectRobot struct {
	*fakeRobotAdapter
	mu        sync.Mutex
	sendCalls int
	// allow 为 true 表示许可已恢复：下发转交真实假适配器（可成功受理并回证）。
	allow bool
}

// setAllow 切换“许可是否已恢复”，用于验证冻结意图能解冻。
func (r *permitRejectRobot) setAllow(allow bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.allow = allow
}

// SendCommand 返回 REJECTED_BEFORE_SEND（零发布语义），不产生设备动作。
func (r *permitRejectRobot) SendCommand(ctx context.Context, in *rcsv1.SendCommandRequest,
	opts ...grpc.CallOption) (*rcsv1.SendCommandReply, error) {
	r.mu.Lock()
	r.sendCalls++
	allow := r.allow
	r.mu.Unlock()
	if allow {
		return r.fakeRobotAdapter.SendCommand(ctx, in, opts...)
	}
	return &rcsv1.SendCommandReply{
		Disposition: rcsv1.SendCommandReply_REJECTED_BEFORE_SEND,
		Reason:      &rcsv1.Issue{Code: "CORE_UNREACHABLE", Message: "许可不可达"},
	}, nil
}

// QueryExecution 返回未找到：命令从未送达设备。
func (r *permitRejectRobot) QueryExecution(ctx context.Context, in *rcsv1.QueryExecutionRequest,
	opts ...grpc.CallOption) (*rcsv1.QueryExecutionReply, error) {
	r.mu.Lock()
	allow := r.allow
	r.mu.Unlock()
	if allow {
		return r.fakeRobotAdapter.QueryExecution(ctx, in, opts...)
	}
	return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 设备未受理该命令")
}

// calls 返回已受理的 SendCommand 次数。
func (r *permitRejectRobot) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sendCalls
}

// q1PermitRejectWorker 预置单站点单车辆环境并启动“许可持续不可达”的工作者，
// 返回库地址、任务与适配器。
func q1PermitRejectWorker(t *testing.T, extID string, resendAfter time.Duration,
	budget int, autoReport bool) (*core.Store, string, string, *permitRejectRobot) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedWorkerSite(t, testURL, siteID, "V-1")
	robot := &permitRejectRobot{
		fakeRobotAdapter: newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1",
			autoReport, newActionLedger()),
	}
	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: resendAfter,
		ResendBudget: budget, Lua: luaClient, Robot: robot,
	})
	taskID := submitLoadWaitUnload(t, store, siteID, extID)
	return store, testURL, taskID, robot
}

// TestQ1PermitUnavailableBacksOff 许可持续不可达时按同一命令指数退避：
// 1.2s 内发送尝试 ≤2、命令 ID 唯一、任务保持 RUNNING（不写失败终态）。
func TestQ1PermitUnavailableBacksOff(t *testing.T) {
	_, testURL, taskID, robot := q1PermitRejectWorker(t, "EXT-Q1-PERMIT-BACKOFF",
		500*time.Millisecond, 0, false)
	time.Sleep(1200 * time.Millisecond)

	// 验收断言：1.2s 内 send_attempts ≤2（固定 500ms 周期会有 3 次）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`); n > 2 {
		t.Errorf("许可持续不可达 1.2s 内的发送尝试应 ≤2（指数退避），实际 %d 次", n)
	}
	// 命令 ID 必须唯一：临时许可拒绝不得新建 commandId。
	if n := queryCount(t, testURL,
		`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1'`); n != 1 {
		t.Errorf("退避期间必须复用同一命令 ID，实际 %d 个不同 command_id", n)
	}
	// 任务保持 RUNNING，且不因许可不可达写失败终态。
	q1PermitAssertRunning(t, testURL, taskID)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state IN ('failed','rejected')`, taskID); n != 0 {
		t.Errorf("许可不可达属可恢复等待，不得把命令判失败/拒绝，实际 %d 条", n)
	}
	// 预算未用尽：不得提前冻结。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`); n != 0 {
		t.Errorf("预算（缺省 8 次）未用尽，不应冻结对账，实际 %d 条 frozen 台账", n)
	}
	if robot.calls() < 1 {
		t.Errorf("适配器未收到任何下发，用例前提不成立")
	}
}

// TestQ1PermitUnavailableBudgetFreezes 连续许可失败预算用尽：写 frozen 台账 +
// 告警，任务保持 RUNNING、不写失败终态，并停止继续登记发送尝试。
func TestQ1PermitUnavailableBudgetFreezes(t *testing.T) {
	const budget = 3
	// ResendAfter=200ms、预算 3 → 复核周期 min(200ms×2^2, 30s)=800ms，断言窗口留在其内。
	_, testURL, taskID, robot := q1PermitRejectWorker(t, "EXT-Q1-PERMIT-BUDGET",
		200*time.Millisecond, budget, false)

	// 等待预算用尽并冻结（指数退避 50/100/200ms，秒级内即可完成）。
	frozenSQL := `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
	   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`
	// 复用同一连接轮询：助手每次新建连接，密集轮询会打满测试库连接数。
	conn := pgxMustConn(t, testURL)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := conn.QueryRow(context.Background(), frozenSQL).Scan(&n); err != nil {
			t.Fatalf("读取 frozen 台账失败: %v", err)
		}
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := queryCount(t, testURL, frozenSQL); n != 1 {
		t.Fatalf("预算用尽必须写一条 frozen/PERMIT_RESEND_BUDGET_EXHAUSTED 台账，实际 %d 条", n)
	}
	// 硬上限：发送尝试恰好用满预算，不再继续增长。
	attempts := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)
	if attempts != budget {
		t.Errorf("预算 %d 次用尽后应停止重派，实际发送尝试 %d 次", budget, attempts)
	}
	if n := queryCount(t, testURL,
		`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1'`); n != 1 {
		t.Errorf("退避期间必须复用同一命令 ID，实际 %d 个", n)
	}
	// 冻结后不得继续重派：观察窗口取多个调度周期、但小于复核周期
	// （复核周期 = min(200ms×2^(3-1), 30s) = 800ms，见 TestQ1PermitFrozenIntentUnfreezesAfterRecovery）。
	time.Sleep(300 * time.Millisecond)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`); n != attempts {
		t.Errorf("冻结对账后仍在重派：发送尝试 %d → %d", attempts, n)
	}
	if calls := robot.calls(); calls != budget {
		t.Errorf("冻结后适配器仍收到下发：SendCommand %d 次，期望 %d 次", calls, budget)
	}
	// 任务保持 RUNNING，命令结果冻结为 frozen（受控对账态，不写 failed/rejected 终态）。
	q1PermitAssertRunning(t, testURL, taskID)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='frozen'`, taskID); n != 1 {
		t.Errorf("预算用尽应把命令结果冻结为 frozen，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state IN ('failed','rejected')`, taskID); n != 0 {
		t.Errorf("预算用尽不得写失败/拒绝终态，实际 %d 条", n)
	}
}

// q1PermitAssertRunning 断言任务仍为 RUNNING（许可不可达属可恢复等待）。
func q1PermitAssertRunning(t *testing.T, testURL, taskID string) {
	t.Helper()
	var state int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&state); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("许可不可达时任务必须保持 RUNNING，实际 %v", rcsv1.TaskState(state))
	}
}

// TestQ1PermitFrozenIntentUnfreezesAfterRecovery 冻结不是单向门：许可中断恢复后，
// 冻结意图在复核时点（预算用尽后的下一档退避，上限 30s）被解冻并按同一命令重派，
// 复核成功即恢复正常推进（任务不因冻结永久卡死）。
func TestQ1PermitFrozenIntentUnfreezesAfterRecovery(t *testing.T) {
	const budget = 3
	// ResendAfter=50ms、预算 3 → 复核周期 min(50ms×2^(3-1), 30s)=200ms。
	_, testURL, taskID, robot := q1PermitRejectWorker(t, "EXT-Q1-PERMIT-THAW",
		50*time.Millisecond, budget, true)

	frozenSQL := `SELECT count(*) FROM rcs_core.command_intents
	 WHERE task_id=$1 AND result_state='frozen'`
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && queryCount(t, testURL, frozenSQL, taskID) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if n := queryCount(t, testURL, frozenSQL, taskID); n != 1 {
		t.Fatalf("前置不成立：预算用尽后应有 1 条 frozen 意图，实际 %d 条", n)
	}
	// 许可恢复：后续下发可被受理并回证。
	robot.setAllow(true)

	thawedSQL := `SELECT count(*) FROM rcs_core.command_intents
	 WHERE task_id=$1 AND result_state='frozen'`
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && queryCount(t, testURL, thawedSQL, taskID) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if n := queryCount(t, testURL, thawedSQL, taskID); n != 0 {
		t.Errorf("许可恢复后冻结意图必须解冻，实际仍冻结 %d 条", n)
	}
	// 解冻后继续用同一命令重派（不换键），发送尝试超过预算次数。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1' AND step_id='load-1'`); n <= budget {
		t.Errorf("解冻后应在同一命令上重派，load-1 发送尝试 %d 次（预算 %d）", n, budget)
	}
	if n := queryCount(t, testURL,
		`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1' AND step_id='load-1'`); n != 1 {
		t.Errorf("解冻重派必须复用同一命令 ID，实际 %d 个", n)
	}
	// 解冻后不得写失败终态；任务继续推进至完成或仍在 RUNNING。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state IN ('failed','rejected')`, taskID); n != 0 {
		t.Errorf("解冻后不得写失败/拒绝终态，实际 %d 条", n)
	}
	q1PermitWaitTaskSettled(t, testURL, taskID)
}

// TestQ1AttemptFailureStreakBoundary 连续失败段边界：unknown/空/未识别处置视为已有结果，
// 不参与退避累计（避免旧数据让退避与预算永不生效）。
func TestQ1AttemptFailureStreakBoundary(t *testing.T) {
	const siteID = "site-a"
	store, _, testURL := startScheduler(t, siteID)
	seedWorkerSite(t, testURL, siteID, "V-1")
	conn := pgxMustConn(t, testURL)
	insert := func(commandID string, attemptNo int, disposition string, at time.Time) {
		t.Helper()
		if _, err := conn.Exec(context.Background(),
			`INSERT INTO rcs_core.send_attempts
			 (attempt_id, site_id, device_id, session_generation, command_id,
			  attempt_no, protocol_ref, disposition, sent_at)
			 VALUES ($1,$2,$3,1,$4,$5,'{}'::jsonb,$6,$7)`,
			fmt.Sprintf("%s-%d", commandID, attemptNo), siteID, "V-1",
			commandID, attemptNo, disposition, at); err != nil {
			t.Fatalf("造发送尝试失败: %v", err)
		}
	}
	now := time.Now().UTC()
	// 连续段中断的三种写法：unknown、空串、未识别历史值。
	cases := map[string]string{
		"cmd-boundary-unknown":      "unknown",
		"cmd-boundary-empty":        "",
		"cmd-boundary-unrecognized": "legacy_state",
	}
	for commandID, breaker := range cases {
		insert(commandID, 1, "rejected", now.Add(-3*time.Second))
		insert(commandID, 2, "rejected", now.Add(-2*time.Second))
		insert(commandID, 3, breaker, now.Add(-time.Second))
		streak, err := store.AttemptFailureStreak(context.Background(), siteID, "V-1", commandID)
		if err != nil {
			t.Fatalf("读取连续失败段失败: %v", err)
		}
		if streak.Count != 0 {
			t.Errorf("disposition=%q 应中断连续段（视为已有结果），实际 Count=%d",
				breaker, streak.Count)
		}
	}
	// 纯 rejected 连续段正常累计，LastAt 取最近一次尝试时间。
	insert("cmd-boundary-reject", 1, "rejected", now.Add(-2*time.Second))
	insert("cmd-boundary-reject", 2, "committed", now.Add(-time.Second))
	streak, err := store.AttemptFailureStreak(context.Background(), siteID, "V-1",
		"cmd-boundary-reject")
	if err != nil {
		t.Fatalf("读取连续失败段失败: %v", err)
	}
	if streak.Count != 2 {
		t.Errorf("rejected+committed 连续段应为 2，实际 %d", streak.Count)
	}
	if !streak.LastAt.After(now.Add(-1500 * time.Millisecond)) {
		t.Errorf("LastAt 应为最近一次尝试时间，实际 %v", streak.LastAt)
	}
}

// q1PermitWaitTaskSettled 等待任务落到终态或保持 RUNNING（不得为 FAILED）。
func q1PermitWaitTaskSettled(t *testing.T, testURL, taskID string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var state int32
		if err := conn.QueryRow(context.Background(),
			`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&state); err != nil {
			t.Fatalf("读取任务状态失败: %v", err)
		}
		switch rcsv1.TaskState(state) {
		case rcsv1.TaskState_TASK_SUCCEEDED, rcsv1.TaskState_TASK_RUNNING:
			return
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// TestQ1PermitPermanentRejectionFailsTask 冻结只在暂时性许可失败下保持 RUNNING：
// 探测期间许可复核返回永久性 FailedPrecondition（如 DEVICE_FAULTED）时，核心按
// handlePermitRejection 把步骤置 rejected、任务按失败收口，不允许无限冻结。
func TestQ1PermitPermanentRejectionFailsTask(t *testing.T) {
	const budget = 2
	// ResendAfter=50ms、预算 2 → 复核周期 min(50ms×2^(2-1), 30s)=100ms。
	store, testURL, taskID, _ := q1PermitRejectWorker(t, "EXT-Q1-PERMIT-PERMREJECT",
		50*time.Millisecond, budget, false)

	frozenSQL := `SELECT count(*) FROM rcs_core.command_intents
	 WHERE task_id=$1 AND result_state='frozen'`
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && queryCount(t, testURL, frozenSQL, taskID) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if n := queryCount(t, testURL, frozenSQL, taskID); n != 1 {
		t.Fatalf("前置不成立：预算用尽后应有 1 条 frozen 意图，实际 %d 条", n)
	}

	// 车辆故障：许可复核返回 DEVICE_FAULTED（永久性、不在可重试白名单内）。
	if _, err := store.ReportDeviceState(context.Background(),
		"site-a", &rcsv1.ReportDeviceStateRequest{
			Context: devCtx("site-a"),
			Snapshot: &rcsv1.DeviceSnapshot{
				Session:     &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: 1},
				SnapshotSeq: uint64(time.Now().UnixNano()),
				ObservedAt:  timestamppb.Now(),
				Mode:        rcsv1.DeviceSnapshot_FAULTED,
				Pose:        &rcsv1.Pose{FrameId: "N1", MapId: "map-lab", XM: 11, YM: 22},
			},
			FullSnapshot: true,
		}); err != nil {
		t.Fatalf("上报车辆故障失败: %v", err)
	}

	// 永久拒绝必须让步骤 rejected、任务失败，而不是保持冻结。
	rejectedSQL := `SELECT count(*) FROM rcs_core.command_intents
	 WHERE task_id=$1 AND result_state='rejected'`
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && queryCount(t, testURL, rejectedSQL, taskID) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if n := queryCount(t, testURL, rejectedSQL, taskID); n != 1 {
		t.Errorf("永久性许可拒绝应把步骤置 rejected，实际 %d 条", n)
	}
	if n := queryCount(t, testURL, frozenSQL, taskID); n != 0 {
		t.Errorf("永久性拒绝后不得停留在冻结态，实际冻结 %d 条", n)
	}
	conn := pgxMustConn(t, testURL)
	deadline = time.Now().Add(8 * time.Second)
	var state int32
	for time.Now().Before(deadline) {
		if err := conn.QueryRow(context.Background(),
			`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&state); err != nil {
			t.Fatalf("读取任务状态失败: %v", err)
		}
		if rcsv1.TaskState(state) == rcsv1.TaskState_TASK_SUCCEEDED ||
			rcsv1.TaskState(state) == rcsv1.TaskState_TASK_FAILED {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_FAILED {
		t.Errorf("永久性许可拒绝应让任务失败终态，实际 %v", rcsv1.TaskState(state))
	}
}
