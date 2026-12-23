package integration

// 诊断用例（不属于产品验收）：验证“许可长期不可达 + 段授权窗口过期”组合下，
// 缺省退避参数（ResendAfter=2s/ResendBudget=8）是否会让任务卡进
// SEGMENT_AUTHORIZATION_IMMUTABLE 循环、永远走不到预算冻结。
//
// 观测口径：
//  1. 首段授权窗口 = 调度器 firstSegmentGrant：cost + trafficClearance（本用例 1s + 2s = 3s）；
//  2. 许可不可达时每次重派间隔 = min(2s × 2^(n-1), 30s)，预算 8 次 ≈ 120s 才冻结；
//  3. 窗口过期后每 tick 由 releaseExpiredGrants + CommitContinuationSegment 重建授权，
//     授权版本变化 → 重编译内容与已下发段证据不一致 → SEGMENT_AUTHORIZATION_IMMUTABLE。
//
// 本文件只在诊断时使用，不进入产品代码。

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"

	"rcs.local/runtime/internal/core"
)

// lockedBuf 是并发安全的日志缓冲（worker 多协程写 slog）。
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// dumpEvidence 把 worker 日志与关键表快照写到证据目录（SEGWIN_EVIDENCE_DIR）。
func dumpEvidence(t *testing.T, name, testURL, taskID string, buf *lockedBuf) {
	t.Helper()
	dir := os.Getenv("SEGWIN_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Logf("创建证据目录失败: %v", err)
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name+"-worker.log"), []byte(buf.String()), 0o644)
	conn := pgxMustConn(t, testURL)
	rowsSQL := []string{
		`SELECT 'task' AS k, state::text AS v, wms_state FROM rcs_core.tasks WHERE task_id='` + taskID + `'`,
		`SELECT 'intent', intent_id||'|'||COALESCE(result_state,'')||'|'||state, step_key
		   FROM rcs_core.command_intents WHERE task_id='` + taskID + `' ORDER BY intent_id`,
		`SELECT 'attempt', attempt_id||'|#'||attempt_no||'|'||disposition||'|'||sent_at::text, command_id
		   FROM rcs_core.send_attempts WHERE task_id='` + taskID + `' ORDER BY sent_at`,
		`SELECT 'order_auth', order_key||'|seq='||segment_seq||'|'||segment_state||'|grantVer='||
		        COALESCE(authorized_segments->0->>'grantVersion','-')||'|to='||COALESCE(to_node_id,''), command_id
		   FROM rcs_core.order_authorization WHERE task_id='` + taskID + `' ORDER BY created_at`,
		`SELECT 'reservation', reservation_id||'|'||state||'|ver='||authorization_version||'|winEnd='||
		        window_end::text, physical_resource_id
		   FROM rcs_core.resource_reservations WHERE task_id='` + taskID + `' ORDER BY created_at`,
		`SELECT 'resource_auth', physical_resource_id||'|ver='||authorization_version||'|'||state, ''
		   FROM rcs_core.resource_authorizations WHERE site_id='site-a'`,
		`SELECT 'audit', action||'|'||result||'|'||COALESCE(detail->>'reason',''), occurred_at::text
		   FROM rcs_core.audit_log WHERE site_id='site-a' AND action='order_contract' ORDER BY occurred_at`,
	}
	var sb strings.Builder
	for _, q := range rowsSQL {
		rows, err := conn.Query(context.Background(), q)
		if err != nil {
			sb.WriteString("QUERY ERROR: " + err.Error() + "\n")
			continue
		}
		for rows.Next() {
			var a, b, c string
			if err := rows.Scan(&a, &b, &c); err == nil {
				sb.WriteString(a + " | " + b + " | " + c + "\n")
			}
		}
		rows.Close()
	}
	_ = os.WriteFile(filepath.Join(dir, name+"-snapshot.txt"), []byte(sb.String()), 0o644)
}

// segWinHarness 启动“许可持续不可达”的工作者并返回观测句柄。
func segWinHarness(t *testing.T, extID string, commandTTL time.Duration,
	interval, resendAfter time.Duration, budget int) (*core.Store, string, string, *permitRejectRobot, *lockedBuf) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedWorkerSite(t, testURL, siteID, "V-1")
	robot := &permitRejectRobot{
		fakeRobotAdapter: newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1",
			false, newActionLedger()),
	}
	luaClient := startLuaServer(t, []string{siteID})
	buf := &lockedBuf{}
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: interval, CommandTTL: commandTTL,
		ResendAfter: resendAfter, ResendBudget: budget,
		Lua: luaClient, Robot: robot,
		Logger: slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	taskID := submitLoadWaitUnload(t, store, siteID, extID)
	return store, testURL, taskID, robot, buf
}

// TestSegWinPermitDeadlockDefaultParams 缺省参数（2s/8，CommandTTL 30s）下：
// 首段授权窗口 3s 先于预算用尽（≈120s）过期，任务应永久卡在不可变护栏循环。
func TestSegWinPermitDeadlockDefaultParams(t *testing.T) {
	_, testURL, taskID, robot, buf := segWinHarness(t, "EXT-SEGWIN-DEFAULT",
		30*time.Second, 20*time.Millisecond, 2*time.Second, 8)

	// 观测 12s：覆盖“第 3 次重派应发生在 ~6s”的时间点，窗口已在 ~3s 过期。
	deadline := time.Now().Add(12 * time.Second)
	last := -1
	var timeline []string
	for time.Now().Before(deadline) {
		n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)
		if n != last {
			timeline = append(timeline, time.Now().Format("15:04:05.000")+
				" attempts="+itoa(n))
			last = n
		}
		time.Sleep(100 * time.Millisecond)
	}
	// 收尾再多观察一个调度周期，确认不是“刚好还没到”。
	time.Sleep(500 * time.Millisecond)

	conn := pgxMustConn(t, testURL)
	var taskState int32
	if err := conn.QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&taskState); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	frozenLedger := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`)
	frozenIntent := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents WHERE task_id=$1 AND result_state='frozen'`, taskID)
	attempts := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)
	immutable := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE")
	released := strings.Count(buf.String(), "expired segment grants released")
	authorized := strings.Count(buf.String(), "continuation segment authorized")
	attemptTimes := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1' AND sent_at > now() - interval '6 seconds'`)

	var storedGrant, authVer int
	if err := conn.QueryRow(context.Background(),
		`SELECT COALESCE((authorized_segments->0->>'grantVersion')::int, 0)
		 FROM rcs_core.order_authorization WHERE site_id='site-a' AND task_id=$1
		 ORDER BY created_at DESC LIMIT 1`, taskID).Scan(&storedGrant); err != nil {
		t.Logf("读取段证据失败（可忽略）: %v", err)
	}
	if err := conn.QueryRow(context.Background(),
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='R1'`).Scan(&authVer); err != nil {
		t.Logf("读取资源授权版本失败（可忽略）: %v", err)
	}

	t.Logf("观测时间线: %v", timeline)
	t.Logf("结果: 任务 state=%d, 发送尝试=%d（最近6s内新增=%d）, 适配器下发=%d",
		taskState, attempts, attemptTimes, robot.calls())
	t.Logf("冻结证据: frozen 台账=%d, frozen 意图=%d", frozenLedger, frozenIntent)
	t.Logf("护栏计数: IMMUTABLE=%d, 过期回收日志=%d, 续段授权日志=%d", immutable, released, authorized)
	t.Logf("版本: 已落库段证据 grantVersion=%d, 资源父行 authorization_version=%d",
		storedGrant, authVer)
	dumpEvidence(t, "default-params", testURL, taskID, buf)

	// 判定：复现“死循环 + 永不冻结”即判本例通过（诊断用例记录缺陷，不是验收）。
	if rcsv1.TaskState(taskState) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("预期任务仍 RUNNING（卡住但非失败终态），实际 %v", rcsv1.TaskState(taskState))
	}
	if frozenLedger != 0 || frozenIntent != 0 {
		t.Errorf("预期永远走不到预算冻结，实际 frozen 台账=%d 意图=%d", frozenLedger, frozenIntent)
	}
	if immutable == 0 {
		t.Errorf("预期出现 SEGMENT_AUTHORIZATION_IMMUTABLE 循环，实际 0 次")
	}
	if released == 0 {
		t.Errorf("预期出现 expired segment grants released（窗口过期重建），实际 0 次")
	}
	if attempts >= 8 {
		t.Errorf("预期预算未用尽（尝试 <8），实际 %d 次", attempts)
	}
}

// TestSegWinAcceptedNoEvidenceStalls 不需要许可故障的同类触发：适配器已受理
// （ATTEMPTED，证据 RUNNING）但车辆在窗口内未到段末、也没有终态证据时，
// 窗口过期同样进入不可变护栏循环，R05 的“结果未知/冻结对账”分支也永远不会执行。
func TestSegWinAcceptedNoEvidenceStalls(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedWorkerSite(t, testURL, siteID, "V-1")
	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	luaClient := startLuaServer(t, []string{siteID})
	buf := &lockedBuf{}
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, CommandTTL: 30 * time.Second,
		ResendAfter: 50 * time.Millisecond, ResendBudget: 8,
		Lua: luaClient, Robot: robot,
		Logger: slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	taskID := submitLoadWaitUnload(t, store, siteID, "EXT-SEGWIN-ACCEPTED")

	time.Sleep(10 * time.Second)

	attempts := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE task_id=$1`, taskID)
	unknownLedger := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log WHERE site_id='site-a'
		   AND action='order_contract' AND result IN ('frozen','rejected')`)
	frozenLedger := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`)
	immutable := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE")
	var taskState int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&taskState); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	t.Logf("已受理无证据 10s: 发送尝试=%d, IMMUTABLE=%d 次, 任务 state=%d, 冻结台账=%d, 对账台账合计=%d",
		attempts, immutable, taskState, frozenLedger, unknownLedger)
	dumpEvidence(t, "accepted-no-evidence", testURL, taskID, buf)
	if immutable == 0 {
		t.Errorf("预期窗口过期后进入不可变护栏循环，实际 0 次")
	}
	if unknownLedger != 0 {
		t.Errorf("预期 R05 冻结/对账分支被绕过（0 条台账），实际 %d 条", unknownLedger)
	}
	if rcsv1.TaskState(taskState) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("预期任务仍 RUNNING（卡住），实际 %v", rcsv1.TaskState(taskState))
	}
}

// TestSegWinGrantVersionRefreshUnblocks 验证修法方向：只把“授权版本”当作可刷新
// 元数据（不再算作执行内容变更）后，护栏不再阻断，退避与预算冻结链路立即恢复。
// 做法是在循环建立后用 SQL 把已落库段证据的 grantVersion 对齐到当前预约版本，
// 等价于“允许仅版本变化时原地刷新证据”，不改产品代码。
func TestSegWinGrantVersionRefreshUnblocks(t *testing.T) {
	_, testURL, taskID, robot, buf := segWinHarness(t, "EXT-SEGWIN-PATCH",
		30*time.Second, 20*time.Millisecond, 2*time.Second, 3)

	// 预算 3、退避 2s/4s：第 3 次重派要到 ~6s，而窗口 ~3s 已过期 → 循环成立。
	time.Sleep(5 * time.Second)
	if immutable := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); immutable == 0 {
		t.Fatalf("前置不成立：预期已进入不可变护栏循环，实际 0 次")
	}
	before := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE task_id=$1`, taskID)
	conn := pgxMustConn(t, testURL)
	// 模拟修法 A：只刷新授权版本，不改几何/资源集合。
	tag, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.order_authorization oa
		 SET authorized_segments = jsonb_set(oa.authorized_segments, '{0,grantVersion}',
		     to_jsonb((SELECT rr.authorization_version FROM rcs_core.resource_reservations rr
		                WHERE rr.task_id=oa.task_id AND rr.state IN ('RESERVED','ENTER_GRANTED','OCCUPIED')
		                ORDER BY rr.created_at DESC LIMIT 1)))
		 WHERE oa.site_id='site-a' AND oa.task_id=$1`, taskID)
	if err != nil {
		t.Fatalf("刷新授权版本失败: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("刷新授权版本命中 %d 行，期望 1", tag.RowsAffected())
	}

	// 刷新后：护栏不再阻断，重派与预算冻结应恢复（预算 3，退避 2s/4s）。
	frozenSQL := `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
	   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && queryCount(t, testURL, frozenSQL) == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	after := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE task_id=$1`, taskID)
	frozen := queryCount(t, testURL, frozenSQL)
	immutable := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE")
	t.Logf("刷新版本后: 发送尝试 %d → %d, frozen 台账=%d, IMMUTABLE 总次数=%d, 适配器下发=%d",
		before, after, frozen, immutable, robot.calls())
	if after <= before {
		t.Errorf("刷新授权版本后应恢复重派，实际尝试仍为 %d 次", after)
	}
	if frozen != 1 {
		t.Errorf("刷新授权版本后应能走到预算冻结，实际 frozen 台账=%d", frozen)
	}
}

// TestSegWinPermitRecoveredStillStuck 循环建立后许可恢复：任务仍无法自愈
// （已下发段证据被不可变护栏钉在旧授权版本，重编译永远对不上，不再有任何下发）。
func TestSegWinPermitRecoveredStillStuck(t *testing.T) {
	_, testURL, taskID, robot, buf := segWinHarness(t, "EXT-SEGWIN-RECOVER",
		30*time.Second, 20*time.Millisecond, 2*time.Second, 8)

	// 先让窗口过期、循环建立（首段授权窗口 3s）。
	time.Sleep(6 * time.Second)
	before := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)
	// 许可恢复：适配器开始正常受理并回证。
	robot.setAllow(true)
	time.Sleep(8 * time.Second)

	after := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)
	var taskState int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&taskState); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	immutable := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE")
	t.Logf("许可恢复 8s 后: 发送尝试 %d → %d, 任务 state=%d, IMMUTABLE=%d 次",
		before, after, taskState, immutable)
	dumpEvidence(t, "permit-recovered", testURL, taskID, buf)
	if after != before {
		t.Errorf("许可恢复后不应再有新尝试（循环应卡死下发），实际 %d → %d", before, after)
	}
	if rcsv1.TaskState(taskState) == rcsv1.TaskState_TASK_SUCCEEDED {
		t.Errorf("预期任务无法推进（卡死），实际已成功")
	}
}

// TestSegWinPermitDeadlockShortTTLChurn 把 CommandTTL 压到 1s：每次重建窗口都推进
// 授权版本，护栏拒绝每 tick 复现，证明循环随窗口周期永久持续（不是一次性卡住）。
func TestSegWinPermitDeadlockShortTTLChurn(t *testing.T) {
	_, testURL, taskID, robot, buf := segWinHarness(t, "EXT-SEGWIN-CHURN",
		time.Second, 20*time.Millisecond, 2*time.Second, 8)

	time.Sleep(9 * time.Second)

	attempts := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)
	frozenLedger := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='PERMIT_RESEND_BUDGET_EXHAUSTED'`)
	released := strings.Count(buf.String(), "expired segment grants released")
	immutable := strings.Count(buf.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE")

	t.Logf("9s 观测: 发送尝试=%d, 适配器下发=%d, frozen 台账=%d, 过期回收=%d 次, IMMUTABLE=%d 次",
		attempts, robot.calls(), frozenLedger, released, immutable)
	dumpEvidence(t, "short-ttl-churn", testURL, taskID, buf)
	if frozenLedger != 0 {
		t.Errorf("预期永不冻结，实际 frozen 台账=%d", frozenLedger)
	}
	if released < 4 {
		t.Errorf("预期每 ~1s 重建一次窗口（≥4 次），实际 %d 次", released)
	}
	if immutable < 10 {
		t.Errorf("预期护栏拒绝持续复现（≥10 次），实际 %d 次", immutable)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents WHERE task_id=$1 AND result_state IN ('failed','rejected')`,
		taskID); n != 0 {
		t.Errorf("任务不应写失败/拒绝终态，实际 %d 条", n)
	}
}
