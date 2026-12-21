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
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// permitRejectRobot 模拟许可不可达的机器人适配器：每次下发都在发送前拒绝，
// 且不登记命令（QueryExecution 返回未找到），因此核心只能按“未送达”处理。
type permitRejectRobot struct {
	*fakeRobotAdapter
	mu        sync.Mutex
	sendCalls int
}

// SendCommand 返回 REJECTED_BEFORE_SEND（零发布语义），不产生设备动作。
func (r *permitRejectRobot) SendCommand(context.Context, *rcsv1.SendCommandRequest,
	...grpc.CallOption) (*rcsv1.SendCommandReply, error) {
	r.mu.Lock()
	r.sendCalls++
	r.mu.Unlock()
	return &rcsv1.SendCommandReply{
		Disposition: rcsv1.SendCommandReply_REJECTED_BEFORE_SEND,
		Reason:      &rcsv1.Issue{Code: "CORE_UNREACHABLE", Message: "许可不可达"},
	}, nil
}

// QueryExecution 返回未找到：命令从未送达设备。
func (r *permitRejectRobot) QueryExecution(context.Context, *rcsv1.QueryExecutionRequest,
	...grpc.CallOption) (*rcsv1.QueryExecutionReply, error) {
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
	budget int) (string, string, *permitRejectRobot) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedWorkerSite(t, testURL, siteID, "V-1")
	robot := &permitRejectRobot{
		fakeRobotAdapter: newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1",
			false, newActionLedger()),
	}
	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: resendAfter,
		ResendBudget: budget, Lua: luaClient, Robot: robot,
	})
	taskID := submitLoadWaitUnload(t, store, siteID, extID)
	return testURL, taskID, robot
}

// TestQ1PermitUnavailableBacksOff 许可持续不可达时按同一命令指数退避：
// 1.2s 内发送尝试 ≤2、命令 ID 唯一、任务保持 RUNNING（不写失败终态）。
func TestQ1PermitUnavailableBacksOff(t *testing.T) {
	testURL, taskID, robot := q1PermitRejectWorker(t, "EXT-Q1-PERMIT-BACKOFF",
		500*time.Millisecond, 0)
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
	testURL, taskID, robot := q1PermitRejectWorker(t, "EXT-Q1-PERMIT-BUDGET",
		50*time.Millisecond, budget)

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
	// 冻结后不得继续重派（观察多个调度周期）。
	time.Sleep(300 * time.Millisecond)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`); n != attempts {
		t.Errorf("冻结对账后仍在重派：发送尝试 %d → %d", attempts, n)
	}
	if calls := robot.calls(); calls != budget {
		t.Errorf("冻结后适配器仍收到下发：SendCommand %d 次，期望 %d 次", calls, budget)
	}
	// 任务保持 RUNNING，命令结果冻结为 unknown（不写 failed/rejected 终态）。
	q1PermitAssertRunning(t, testURL, taskID)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='unknown'`, taskID); n != 1 {
		t.Errorf("预算用尽应把命令结果冻结为 unknown，实际 %d 条", n)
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
