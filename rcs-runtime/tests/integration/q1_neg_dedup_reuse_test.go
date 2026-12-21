package integration

// ACC-R05-03（跨线协议部分）：去重能力结论不得跨车型/协议复用。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R05-03、23Q0 §2.2（结果未知的分流）与不变量 I05。
// 口径：在完全相同的“已下发、结果未知”场景下，只有同时签收“结果可查 + 可去重”的
// 车型才允许按原命令重发；未签收的车型必须冻结对账、不重发（安全底线不下调），
// 说明去重结论是按车型能力取得的，不能从一台车/一条协议外推到另一台。

import (
	"context"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0503Run 预置“已下发、结果未知”的场景并观察重发行为，返回重发次数、库地址、
// 任务 ID 与假适配器基座。noDedup=true 时使用“去重能力未签收”的车型能力。
func r0503Run(t *testing.T, extID string, noDedup bool) (int, string, string, *fakeRobotAdapter) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
	seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
	seedActiveActivation(t, testURL, siteID, "act-"+extID)
	seedMapNodePose(t, testURL, siteID, "act-"+extID, "map-lab", "P-01", 30, 40)

	ledger := newActionLedger()
	base := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	var robot rcsv1.RobotAdapterClient = base
	if noDedup {
		robot = &noDedupRobotAdapter{fakeRobotAdapter: base}
	}
	reportVehiclePose(t, store, siteID, "V-1", base.generation, "N1", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, extID, "P-01", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extID, "load-1",
		"robot.load", "", `{"station":"P-01"}`)

	// 前置：命令已下发、适配器重启后不认识它（结果未知），宽限期已过。
	ctx := context.Background()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET command_id='cmd-r0503', device_id='V-1', session_generation=$2,
		     state='attempted', result_state='attempted'
		 WHERE site_id=$1 AND task_id=$3`, siteID, int64(base.generation), taskID); err != nil {
		t.Fatalf("预置命令意图失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
		 VALUES ('att-r0503',$1,'V-1',$2,'cmd-r0503',1,$3,'load-1',
		         jsonb_build_object('protocolVersion','fake','orderId',$4::text,'orderUpdateId',0),
		         'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
		siteID, int64(base.generation), taskID, "RO-"+taskID+"-load-1-s1"); err != nil {
		t.Fatalf("预置发送尝试失败: %v", err)
	}

	luaClient := startLuaServer(t, []string{siteID})
	cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	time.Sleep(600 * time.Millisecond)
	cancel()
	base.mu.Lock()
	calls := base.sendCalls
	base.mu.Unlock()
	return calls, testURL, taskID, base
}

// TestQ1ACCR0503DedupNotReusedAcrossVehicleTypes 用同一场景对比两种车型能力的分流结果。
func TestQ1ACCR0503DedupNotReusedAcrossVehicleTypes(t *testing.T) {
	// V-1：结果可查 + 可去重已签收 → 允许按原 commandId 重发一次。
	callsDedup, urlDedup, _, _ := r0503Run(t, "EXT-R0503-DEDUP", false)
	if callsDedup != 1 {
		t.Errorf("去重已签收车型：结果未知时允许按原命令重发一次，实际 SendCommand %d 次",
			callsDedup)
	}
	if n := queryCount(t, urlDedup,
		`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1'`); n != 1 {
		t.Errorf("去重已签收车型：重发必须复用原命令，实际 %d 个不同 command_id", n)
	}
	if n := queryCount(t, urlDedup,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1' AND attempt_no=2`); n != 1 {
		t.Errorf("去重已签收车型：重发必须登记 attempt_no=2，实际 %d 条", n)
	}

	// V-2：去重能力未签收 → 同一场景必须冻结对账、不重发（结论不得复用）。
	callsNoDedup, urlNoDedup, taskNoDedup, _ := r0503Run(t, "EXT-R0503-NODEDUP", true)
	if callsNoDedup != 0 {
		t.Errorf("去重未签收车型：结果未知时禁止重发，实际 SendCommand %d 次"+
			"（去重结论被跨车型复用）", callsNoDedup)
	}
	if n := queryCount(t, urlNoDedup,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`); n != 1 {
		t.Errorf("去重未签收车型：不得登记第二次发送尝试，实际 %d 条，期望 1", n)
	}
	if n := queryCount(t, urlNoDedup,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='would_freeze'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n < 1 {
		t.Errorf("证据缺失：缺少 would_freeze/DEDUP_UNPROVEN 冻结台账")
	}
	var resultState string
	if err := pgxMustConn(t, urlNoDedup).QueryRow(context.Background(),
		`SELECT coalesce(result_state,'') FROM rcs_core.command_intents
		 WHERE site_id='site-a' AND task_id=$1`, taskNoDedup).Scan(&resultState); err != nil {
		t.Fatalf("读取命令结果失败: %v", err)
	}
	if resultState != "attempted" {
		t.Errorf("observe 模式不得改写命令结果：%q，期望 attempted", resultState)
	}
}
