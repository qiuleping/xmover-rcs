package integration

// Q1「段授权窗口过期 × 许可退避」回归（A/C/D）。
//
// 缺陷口径：首段授权窗口 = edge.cost + trafficClearance（本夹具 1s + 2s = 3s），
// 而缺省许可退避 min(2s × 2^(n-1), 30s)、预算 8 次约 120s 才用尽。窗口先过期 →
// 预约被回收/重建、授权版本递增 → 重编译内容与已下发段证据永远不等 →
// SEGMENT_AUTHORIZATION_IMMUTABLE 每 tick 拒绝，且错误在 permitRetryGate 之前返回：
// 不登记新尝试 ⇒ 连续失败段不增长 ⇒ 退避/预算冻结/复核整条链被绕过，
// 任务永久 RUNNING、许可恢复也不自愈。
//
// 修法口径：
//   - A：授权版本/有效期从“执行内容不可变”里剥离，仅版本变化时原地刷新已下发证据，
//     并写一条 renewed 台账（审计仍能看到“这一段被续过”）；
//   - C：编译前先过许可阶梯，编译阻断型错误不再绕过退避/冻结；
//   - D：任务级停摆看门狗，长时间无进展写 TASK_STALLED 台账 + 告警（只做可见性）。
//
// 回归覆盖：缺省参数不再死锁、预算用尽冻结可达、许可恢复自愈、正常路径不回归、
// 停摆可见。

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"

	"rcs.local/runtime/internal/core"
)

// segWinBuf 是并发安全的日志缓冲（worker 多协程写 slog），用于统计编译护栏日志。
type segWinBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *segWinBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *segWinBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

const (
	// segWinFirstWindow 是夹具首段授权窗口：edge.cost(1s) + trafficClearance(2s)。
	segWinFirstWindow = 3 * time.Second
	// segWinResendSlack 是调度周期与数据库时钟带来的观测容差。
	segWinResendSlack = 700 * time.Millisecond
)

// segWinOpts 是回归场景参数（0 值走 Worker 缺省：Interval 200ms、TTL 30s、
// ResendAfter 2s、ResendBudget 8）。Interval 在用例里固定 20ms 只为缩短执行时间，
// 不改变退避/窗口口径。
type segWinOpts struct {
	commandTTL   time.Duration
	resendAfter  time.Duration
	resendBudget int
	stallTimeout time.Duration
	rejectPermit bool
	autoReport   bool
	observe      time.Duration
}

// startSegWinWorker 启动一个“许可不可达/正常受理”的工作者并提交 load→wait→unload。
func startSegWinWorker(t *testing.T, extID string, opts segWinOpts) (
	*permitRejectRobot, *segWinBuf, string, string) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedWorkerSite(t, testURL, siteID, "V-1")
	robot := &permitRejectRobot{
		fakeRobotAdapter: newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1",
			opts.autoReport, newActionLedger()),
	}
	if !opts.rejectPermit {
		robot.setAllow(true)
	}
	luaClient := startLuaServer(t, []string{siteID})
	buf := &segWinBuf{}
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond,
		CommandTTL: opts.commandTTL, ResendAfter: opts.resendAfter,
		ResendBudget: opts.resendBudget, SegmentStallTimeout: opts.stallTimeout,
		Lua: luaClient, Robot: robot,
		Logger: slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	taskID := submitLoadWaitUnload(t, store, siteID, extID)
	return robot, buf, testURL, taskID
}

// segWinAttemptTimes 返回任务发送尝试的时间与尝试号（按尝试号升序）。
func segWinAttemptTimes(t *testing.T, testURL, taskID string) []time.Time {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	rows, err := conn.Query(context.Background(),
		`SELECT sent_at FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND task_id=$1 ORDER BY attempt_no`, taskID)
	if err != nil {
		t.Fatalf("读取发送尝试失败: %v", err)
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			t.Fatalf("读取发送尝试失败: %v", err)
		}
		out = append(out, at)
	}
	return out
}

// segWinWaitCount 轮询等待 SQL 计数达到 want 或超时，返回最终计数。
func segWinWaitCount(t *testing.T, testURL, sql string, want int, timeout time.Duration,
	args ...any) int {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	deadline := time.Now().Add(timeout)
	n := 0
	for time.Now().Before(deadline) {
		if err := conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
			t.Fatalf("轮询计数失败: %v", err)
		}
		if n >= want {
			return n
		}
		time.Sleep(20 * time.Millisecond)
	}
	return n
}

const (
	segWinFrozenSQL = `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
	   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`
	segWinRenewedSQL = `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id='site-a' AND action='order_contract' AND result='renewed'
	   AND detail->>'reason'='GRANT_WINDOW_RENEWED'`
	segWinStallSQL = `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id='site-a' AND action='task_stall' AND result='stalled'
	   AND detail->>'reason'='TASK_STALLED'`
)

// segWinTaskState 读取任务当前状态。
func segWinTaskState(t *testing.T, testURL, taskID string) rcsv1.TaskState {
	t.Helper()
	var state int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&state); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	return rcsv1.TaskState(state)
}

// TestQ1SegmentWindowDefaultParamsNoDeadlock 缺省退避参数（ResendAfter=2s、
// ResendBudget=8、CommandTTL=30s）下窗口先过期：修复后不得再出现不可变护栏循环，
// 重派必须继续按 min(2s×2^(n-1),30s) 增长（原缺陷：尝试停在 2 次、12s 内 478 次拒绝）。
func TestQ1SegmentWindowDefaultParamsNoDeadlock(t *testing.T) {
	opts := segWinOpts{rejectPermit: true, autoReport: false, observe: 9500 * time.Millisecond}
	_, buf, testURL, taskID := startSegWinWorker(t, "EXT-SEGWIN-DEFAULT", opts)
	time.Sleep(opts.observe)

	attempts := segWinAttemptTimes(t, testURL, taskID)
	if n := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); n != 0 {
		t.Errorf("授权版本续期不得再触发不可变护栏，实际 %d 次", n)
	}
	// 0s / 2s / 6s 三次尝试（第 n 次间隔 min(2s×2^(n-1),30s)）。
	if len(attempts) < 3 {
		t.Fatalf("缺省参数下重派必须继续增长（≥3 次），实际 %d 次（原缺陷停在 2 次）", len(attempts))
	}
	if len(attempts) > 4 {
		t.Errorf("重派应受指数退避约束（9.5s 内 ≤4 次），实际 %d 次", len(attempts))
	}
	if gap := attempts[1].Sub(attempts[0]); gap < 2*time.Second-segWinResendSlack {
		t.Errorf("第 2 次重派应间隔约 2s，实际 %v", gap)
	}
	if gap := attempts[2].Sub(attempts[1]); gap < 4*time.Second-segWinResendSlack {
		t.Errorf("第 3 次重派应间隔约 4s，实际 %v", gap)
	}
	// 窗口过期后的授权续期必须留痕（A 的审计可核对性）。
	if n := queryCount(t, testURL, segWinRenewedSQL); n < 1 {
		t.Errorf("窗口过期后应写至少 1 条 renewed/GRANT_WINDOW_RENEWED 台账，实际 %d 条", n)
	}
	// 预算未用尽：不得提前冻结；任务保持 RUNNING、不写失败终态。
	if n := queryCount(t, testURL, segWinFrozenSQL); n != 0 {
		t.Errorf("预算（8 次）远未用尽，不应冻结，实际 %d 条 frozen 台账", n)
	}
	if state := segWinTaskState(t, testURL, taskID); state != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("许可不可达期间任务必须保持 RUNNING，实际 %v", state)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state IN ('failed','rejected')`, taskID); n != 0 {
		t.Errorf("许可不可达不得写失败/拒绝终态，实际 %d 条", n)
	}
}

// TestQ1SegmentWindowBudgetFreezeReachable 窗口过期场景下预算用尽仍必须冻结对账：
// 修复前编译错误挡在许可阶梯之前，frozen 台账/告警永不出现（C 的验收点）。
func TestQ1SegmentWindowBudgetFreezeReachable(t *testing.T) {
	// 预算 3、退避 2s/4s：预算用尽在 ~6s，晚于 3s 的首段窗口 ⇒ 必然跨窗口过期。
	opts := segWinOpts{rejectPermit: true, resendAfter: 2 * time.Second, resendBudget: 3}
	_, buf, testURL, taskID := startSegWinWorker(t, "EXT-SEGWIN-FREEZE", opts)

	if n := segWinWaitCount(t, testURL, segWinFrozenSQL, 1, 20*time.Second); n != 1 {
		t.Fatalf("跨窗口过期后预算用尽必须写 1 条 frozen/PERMIT_RESEND_BUDGET_EXHAUSTED 台账，实际 %d 条", n)
	}
	if n := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); n != 0 {
		t.Errorf("授权版本续期不得再触发不可变护栏，实际 %d 次", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state IN ('failed','rejected')`, taskID); n != 0 {
		t.Errorf("冻结对账不得写失败/拒绝终态，实际 %d 条", n)
	}
	if state := segWinTaskState(t, testURL, taskID); state != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("冻结期间任务必须保持 RUNNING，实际 %v", state)
	}
	if n := len(segWinAttemptTimes(t, testURL, taskID)); n < 3 {
		t.Errorf("冻结前应已用尽 3 次预算，实际 %d 次尝试", n)
	}
}

// TestQ1SegmentWindowPermitRecoveredSelfHeals 窗口过期 + 循环建立后许可恢复：
// 修复前尝试停在 2 次不再增长（证据被钉在旧授权版本），修复后必须恢复派发并推进任务。
func TestQ1SegmentWindowPermitRecoveredSelfHeals(t *testing.T) {
	opts := segWinOpts{rejectPermit: true, autoReport: true, commandTTL: 30 * time.Second}
	robot, buf, testURL, taskID := startSegWinWorker(t, "EXT-SEGWIN-RECOVER", opts)

	// 先让首段窗口过期（3s）并建立两次失败尝试。
	time.Sleep(5 * time.Second)
	before := len(segWinAttemptTimes(t, testURL, taskID))
	if before < 2 {
		t.Fatalf("前置不成立：窗口过期前应有 ≥2 次尝试，实际 %d 次", before)
	}
	// 许可恢复：适配器开始正常受理并回证。
	robot.setAllow(true)

	// 自愈：任务必须推进到终态（修复前永久 RUNNING）。
	deadline := time.Now().Add(15 * time.Second)
	state := rcsv1.TaskState_TASK_RUNNING
	for time.Now().Before(deadline) {
		state = segWinTaskState(t, testURL, taskID)
		if state == rcsv1.TaskState_TASK_SUCCEEDED || state == rcsv1.TaskState_TASK_FAILED {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	after := len(segWinAttemptTimes(t, testURL, taskID))
	if after <= before {
		t.Errorf("许可恢复后应继续重派，实际尝试仍为 %d 次", after)
	}
	if state != rcsv1.TaskState_TASK_SUCCEEDED {
		t.Errorf("许可恢复后任务应自愈推进至成功，实际 %v", state)
	}
	if n := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); n != 0 {
		t.Errorf("授权版本续期不得再触发不可变护栏，实际 %d 次", n)
	}
}

// TestQ1SegmentWindowNormalPathUnchanged 正常路径（许可可达、短时完成）不回归：
// 任务照常成功、无护栏拒绝、无授权续期台账、无冻结与停摆告警。
func TestQ1SegmentWindowNormalPathUnchanged(t *testing.T) {
	opts := segWinOpts{rejectPermit: false, autoReport: true, stallTimeout: time.Second}
	robot, buf, testURL, taskID := startSegWinWorker(t, "EXT-SEGWIN-NORMAL", opts)

	deadline := time.Now().Add(10 * time.Second)
	state := rcsv1.TaskState_TASK_RUNNING
	for time.Now().Before(deadline) {
		state = segWinTaskState(t, testURL, taskID)
		if state == rcsv1.TaskState_TASK_SUCCEEDED || state == rcsv1.TaskState_TASK_FAILED {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if state != rcsv1.TaskState_TASK_SUCCEEDED {
		t.Fatalf("正常路径任务应成功，实际 %v", state)
	}
	if robot.calls() < 1 {
		t.Errorf("适配器未收到任何下发，用例前提不成立")
	}
	if n := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); n != 0 {
		t.Errorf("正常路径不得出现不可变护栏拒绝，实际 %d 次", n)
	}
	if n := queryCount(t, testURL, segWinRenewedSQL); n != 0 {
		t.Errorf("正常路径不应发生授权续期，实际 %d 条 renewed 台账", n)
	}
	if n := queryCount(t, testURL, segWinFrozenSQL); n != 0 {
		t.Errorf("正常路径不应冻结，实际 %d 条 frozen 台账", n)
	}
	if n := queryCount(t, testURL, segWinStallSQL); n != 0 {
		t.Errorf("正常路径不应触发停摆告警，实际 %d 条 task_stall 台账", n)
	}
}

// TestQ1SegmentWindowStallVisible 任务级停摆可见（D）：适配器已受理但长时间无终态
// 证据时任务不自动恢复，但必须留下 TASK_STALLED 台账与告警（停摆窗口取
// max(2×冻结复核周期, SegmentStallTimeout)，本例 1s）。
func TestQ1SegmentWindowStallVisible(t *testing.T) {
	opts := segWinOpts{
		rejectPermit: false, autoReport: false,
		resendAfter: 50 * time.Millisecond, resendBudget: 3, stallTimeout: time.Second,
	}
	_, buf, testURL, taskID := startSegWinWorker(t, "EXT-SEGWIN-STALL", opts)

	if n := segWinWaitCount(t, testURL, segWinStallSQL, 1, 8*time.Second); n < 1 {
		t.Fatalf("长时间无进展必须写 TASK_STALLED 台账，实际 %d 条", n)
	}
	if !strings.Contains(buf.String(), "TASK_STALLED") {
		t.Errorf("停摆必须同时输出 WARN 告警")
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state IN ('failed','rejected','succeeded')`, taskID); n != 0 {
		t.Errorf("停摆只做可见性，不得改写命令结果，实际 %d 条", n)
	}
	if state := segWinTaskState(t, testURL, taskID); state != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("停摆期间任务保持 RUNNING，实际 %v", state)
	}
}
