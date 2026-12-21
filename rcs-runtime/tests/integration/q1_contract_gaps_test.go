package integration

// Q1 契约缺口用例（⑨a/⑨b）：多跳续段授权是否绕过域/机型限制。
//
// 这两条在 5000781（D+A 实现，绿基线）上**仍然失败**，属实现缺口而不是用例错误：
//   ⑨a 续段取路未按机型过滤：调度路径搜索按 scheduling_graph.machine_type 过滤
//       （internal/core/policy/search.go:49、:112），而工作者续段取路的
//       nextSegmentHop（internal/core/order.go）完全没有 machine_type 条件；
//   ⑨b 续段授权未复核跨域交接冻结：首段提交 CommitReservations 有
//       VEHICLE_IN_TRANSFER 冻结检查（internal/core/commit.go），续段
//       CommitContinuationSegment（internal/core/order_segment.go）只复核租约/代次、
//       任务状态与车辆绑定，没有交接冻结与域登记/派发代次复核；
//   ⑪ 地图修订（mapRevision）见 q1_map_revision_test.go（16 位内容哈希口径）。
//
// 判定口径：多跳续段是 D+A 新增能力，必须与首段提交遵守同一套限制，否则等于用
// “续段”绕过域/机型/交接冻结；mapRevision 缺失使“订单用哪版地图编的”无法核对。

import (
	"context"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// q1mSetupTwoHop 预置 A→B→C 两跳站点（目标 C）、车辆 V-1 在 A、几何 B/C 齐备，
// 返回存储/调度/库地址/任务与首段订单键。
func q1mSetupTwoHop(t *testing.T, extTaskID string) (*core.Store, *core.Scheduler,
	string, *fakeRobotAdapter, string) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	q1mSeedActivation(t, testURL, siteID, "act-"+extTaskID)
	q1mSeedNodePose(t, testURL, siteID, "act-"+extTaskID, "map-lab", "B", 33, 44)
	q1mSeedNodePose(t, testURL, siteID, "act-"+extTaskID, "map-lab", "C", 55, 66)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, extTaskID, "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extTaskID, "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	seg1Key := "RO-" + taskID + "-load-1-s1"
	if order := q1mWaitOrderKey(t, robot, seg1Key, 5*time.Second); order != nil {
		if got := orderNodeIDs(order); len(got) != 2 || got[0] != "A" || got[1] != "B" {
			t.Fatalf("首段订单节点应为 [A B]，实际 %v（用例前提不成立）", got)
		}
	}
	return store, sched, testURL, robot, taskID
}

// TestQ1ContinuationRejectsMachineTypeMismatch（⑨a）——续段边 B→C 只允许 FORKLIFT，
// 本车是 AGV：续段取路必须与调度一致按机型过滤，不得下发该段（否则等于用续段
// 绕过机型限制，把车派到不允许的边）。
func TestQ1ContinuationRejectsMachineTypeMismatch(t *testing.T) {
	const siteID = "site-a"
	store, _, testURL, robot, taskID := q1mSetupTwoHop(t, "EXT-Q1M-MACHINE")
	// 续段边只对叉车开放（调度侧 policy/search.go 会按该字段过滤候选边）。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.scheduling_graph SET machine_type='FORKLIFT'
		 WHERE site_id=$1 AND edge_id='E-B-C'`, siteID); err != nil {
		t.Fatalf("设置续段边机型限制失败: %v", err)
	}
	seg1Key := "RO-" + taskID + "-load-1-s1"
	attempt1 := q1mLatestAttempt(t, testURL, siteID, "V-1")
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	q1mReportSucceeded(t, robot, "V-1", attempt1)
	time.Sleep(900 * time.Millisecond)

	robot.mu.Lock()
	last, calls := robot.lastOrder, robot.sendCalls
	robot.mu.Unlock()
	if last != nil && last.GetRobotOrderKey() != seg1Key {
		t.Errorf("⑨a：续段边 B→C 只允许 FORKLIFT，AGV 不得下发该段，实际下发订单 %s（nodes=%v）",
			last.GetRobotOrderKey(), orderNodeIDs(last))
	}
	if calls != 1 {
		t.Errorf("⑨a：机型不匹配的续段不得外发，总外发应为 1（仅首段），实际 %d 次", calls)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id='R-BC'
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		siteID, taskID); n != 0 {
		t.Errorf("⑨a：机型不匹配的续段不得占用资源 R-BC，实际 %d 条活跃预约", n)
	}
	state, wms := q1mTaskState(t, testURL, siteID, taskID)
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("⑨a：机型不匹配时任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
	}
}

// TestQ1ContinuationRejectsFrozenHandoff（⑨b）——车辆处于跨域交接 TRANSFERRING
// （冻结双方新动作）时，续段授权必须被拒绝：首段提交有 VEHICLE_IN_TRANSFER 检查，
// 续段不得绕过该冻结继续吃资源、下发订单。
func TestQ1ContinuationRejectsFrozenHandoff(t *testing.T) {
	const siteID = "site-a"
	store, _, testURL, robot, taskID := q1mSetupTwoHop(t, "EXT-Q1M-HANDOFF")
	seg1Key := "RO-" + taskID + "-load-1-s1"
	attempt1 := q1mLatestAttempt(t, testURL, siteID, "V-1")
	// 交接进入 TRANSFERRING：双方新动作冻结（03 §4）。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.cross_domain_handoffs
		 (handoff_id, site_id, source_domain_id, target_domain_id, task_id, vehicle_id,
		  connection_resource_id, state)
		 VALUES ('ho-q1m',$1,'dom-1','dom-2',$2,'V-1','R-conn','TRANSFERRING')`,
		siteID, taskID); err != nil {
		t.Fatalf("插入跨域交接失败: %v", err)
	}
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	q1mReportSucceeded(t, robot, "V-1", attempt1)
	time.Sleep(900 * time.Millisecond)

	robot.mu.Lock()
	last, calls := robot.lastOrder, robot.sendCalls
	robot.mu.Unlock()
	if last != nil && last.GetRobotOrderKey() != seg1Key {
		t.Errorf("⑨b：车辆交接 TRANSFERRING 冻结期间不得下发续段，实际下发 %s（nodes=%v）",
			last.GetRobotOrderKey(), orderNodeIDs(last))
	}
	if calls != 1 {
		t.Errorf("⑨b：交接冻结期间不得外发续段，总外发应为 1（仅首段），实际 %d 次", calls)
	}
	state, wms := q1mTaskState(t, testURL, siteID, taskID)
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("⑨b：交接冻结期间任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
	}
}

// TestQ1ExpiredGrantReleasedAndRenewed（活性）——段预约在入场前超窗（ENTER_GRANTED
// 且无离开事件）时，不得每个 tick 都按“授权时窗已过期”挡住任务：下一 tick 必须
// 回收过期行并重建窗口，订单照常下发。
func TestQ1ExpiredGrantReleasedAndRenewed(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedActiveActivation(t, testURL, siteID, "act-expired")
	seedMapNodePose(t, testURL, siteID, "act-expired", "map-lab", "B", 33, 44)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-EXPIRED", "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-expired", "load-1",
		"robot.load", "", `{"station":"B"}`)

	// 入场前已超窗的 ENTER_GRANTED 预约（没有离开事件，RevokeExpiredReservations 不处理）。
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
		  state, authorization_version)
		 VALUES ('res-expired-1',$1,'dom-1','R-AB','cg-ab',$2,'V-1',1,
		         now() - interval '10 minutes', now() - interval '1 minute','B',
		         'ENTER_GRANTED',1)`, siteID, taskID); err != nil {
		t.Fatalf("插入超窗预约失败: %v", err)
	}

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
	if order == nil {
		t.Fatalf("超窗预约必须被回收并重建窗口，下一 tick 应能推进，实际零外发")
	}
	if key := order.GetRobotOrderKey(); !strings.HasSuffix(key, "-s1") {
		t.Errorf("应下发首段订单键，实际 %s", key)
	}
	// 过期行被置 RELEASED，且释放时间落库。
	var state string
	var releasedAt *time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT state, released_at FROM rcs_core.resource_reservations
		 WHERE reservation_id='res-expired-1'`).Scan(&state, &releasedAt); err != nil {
		t.Fatalf("读取过期预约失败: %v", err)
	}
	if state != "RELEASED" || releasedAt == nil {
		t.Errorf("超窗预约应置 RELEASED 并写 released_at，实际 state=%s released_at=%v",
			state, releasedAt)
	}
	// 新窗口已重建（活跃且未过期）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id='R-AB'
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND window_end > now()`, siteID, taskID); n != 1 {
		t.Errorf("应重建 1 条未过期预约，实际 %d 条", n)
	}
	// 不得再记“段授权过期”拒绝（该分支已由回收重建取代）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='order_contract' AND result='rejected'
		   AND detail->>'reason'='SEGMENT_AUTHORIZATION_EXPIRED'`, siteID); n != 0 {
		t.Errorf("超窗应回收重建，不应记 SEGMENT_AUTHORIZATION_EXPIRED，实际 %d 条", n)
	}
}

// TestQ1ContinuationBlockedKeepsWaiting（封路口径）——续段被保护资源封路时
// （不封路可达、封路后不可达）必须保持 RUNNING 等待，不得回退“已授权前缀”把车
// 继续往前送；只有真不可达才允许编前缀段。
func TestQ1ContinuationBlockedKeepsWaiting(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	seedActiveActivation(t, testURL, siteID, "act-blocked")
	seedMapNodePose(t, testURL, siteID, "act-blocked", "map-lab", "B", 33, 44)
	seedMapNodePose(t, testURL, siteID, "act-blocked", "map-lab", "C", 55, 66)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-BLOCKED", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-blocked", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	seg1Key := "RO-" + taskID + "-load-1-s1"
	waitOrderKey(t, robot, seg1Key, 5*time.Second)

	// 续段资源 R-BC 被封（现场实占）：B→C 规划走不通，但 B 仍能到 C 的拓扑存在。
	if _, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='OCCUPIED'
		 WHERE site_id=$1 AND physical_resource_id='R-BC'`, siteID); err != nil {
		t.Fatalf("封路失败: %v", err)
	}
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	robot.mu.Lock()
	cmdID, ref := robot.lastCommandID, robot.lastProtocolRef
	robot.mu.Unlock()
	if err := robot.report(context.Background(), cmdID, ref); err != nil {
		t.Fatalf("回证首段失败: %v", err)
	}
	time.Sleep(600 * time.Millisecond)

	// 封路期间不得下发 s2（无论按规划缺口还是按前缀回退都不允许）。
	robot.mu.Lock()
	lastKey := ""
	if robot.lastOrder != nil {
		lastKey = robot.lastOrder.GetRobotOrderKey()
	}
	robot.mu.Unlock()
	if strings.HasSuffix(lastKey, "-s2") {
		t.Errorf("封路时不得下发续段订单，实际 %s", lastKey)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 AND order_key LIKE $3`, siteID, taskID, "%-s2"); n != 0 {
		t.Errorf("封路时不得登记续段段行，实际 %d 条", n)
	}
	// 任务保持 RUNNING（不是失败/成功）。
	var state int32
	if err := conn.QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		siteID, taskID).Scan(&state); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("封路等待期间任务应保持 RUNNING，实际 %v", rcsv1.TaskState(state))
	}
}

// TestQ1StalledSegmentRecoveredAndRedispatched（停摆恢复）——车辆已到段末、适配器
// 在 SegmentStallTimeout 内始终没有终态证据时，必须告警并确认本段、创建续段
// 意图（新订单键/新命令重派），不得无限等待。
func TestQ1StalledSegmentRecoveredAndRedispatched(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	seedActiveActivation(t, testURL, siteID, "act-stall")
	seedMapNodePose(t, testURL, siteID, "act-stall", "map-lab", "B", 33, 44)
	seedMapNodePose(t, testURL, siteID, "act-stall", "map-lab", "C", 55, 66)

	ledger := newActionLedger()
	// autoReport=false：适配器不会给终态证据，模拟“长期 UNKNOWN”。
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-STALL", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-stall", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		SegmentStallTimeout: 300 * time.Millisecond,
		Lua:                 luaClient, Robot: robot,
	})
	seg1Key := "RO-" + taskID + "-load-1-s1"
	waitOrderKey(t, robot, seg1Key, 5*time.Second)
	// 车辆到达段末 B，但不回执行证据（适配器保持 UNKNOWN）。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)

	// 超时后应确认本段并以新键重派续段。
	seg2Key := "RO-" + taskID + "-load-1-s2"
	waitOrderKey(t, robot, seg2Key, 5*time.Second)

	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='order_contract' AND result='recovered'
		   AND detail->>'reason'='SEGMENT_STALL_RECOVERED'`, siteID); n != 1 {
		t.Errorf("停摆恢复应记 recovered/SEGMENT_STALL_RECOVERED 台账，实际 %d 条", n)
	}
	// 旧意图是“位置已到、终态未知”，必须落独立终态 recovered，不得记 succeeded。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND iteration=1 AND result_state='recovered'`,
		taskID); n != 1 {
		t.Errorf("停摆恢复的旧意图应记 recovered，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND iteration=1 AND result_state='succeeded'`,
		taskID); n != 0 {
		t.Errorf("无终态证据不得把旧意图记成 succeeded，实际 %d 条", n)
	}
	var seg1State string
	var confirmedAt *time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT segment_state, confirmed_at FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, seg1Key).
		Scan(&seg1State, &confirmedAt); err != nil {
		t.Fatalf("读取首段状态失败: %v", err)
	}
	if seg1State != "confirmed" || confirmedAt == nil {
		t.Errorf("停摆恢复应确认首段，实际 state=%s confirmed_at=%v", seg1State, confirmedAt)
	}
	var seg2Seq int
	if err := conn.QueryRow(context.Background(),
		`SELECT segment_seq FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, seg2Key).Scan(&seg2Seq); err != nil {
		t.Fatalf("读取续段失败: %v", err)
	}
	if seg2Seq != 2 {
		t.Errorf("重派应使用新段序号 2，实际 %d", seg2Seq)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND iteration=2`, taskID); n != 1 {
		t.Errorf("停摆恢复应创建 iteration=2 的续段意图，实际 %d 条", n)
	}
}
