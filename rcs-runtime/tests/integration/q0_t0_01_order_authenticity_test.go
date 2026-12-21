package integration

// Q0 T0-01（R04+R02）订单真实性组合用例：先验证“实际外发订单只能来自已授权
// 路径与真实坐标”，再验证“车辆停车但缺少终点/边/动作证据时不得判定订单成功”。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md（docs/p0-acceptance）
// ACC-R04-00、ACC-R02-00/01；安全不变量 I01、I02、I04。本文件只写测试，不改业务
// 实现；修复前用例应稳定失败（红色），修复后不得放宽断言。
//
// Q1 断言补强（test/q1-p0-assertions）：原 R04 用例在“目标 C 不可达”时仍断言订单
// 为 `[A B]`，把“目标不可达仍下发业务动作”固化成了期望，属断言放宽。现拆成三类：
//   - 可达单跳正例：逐项核对边方向/端点、边数与节点序列对应、动作落点、释放边界
//     与授权段一致；
//   - 目标不可达负例：必须拒绝下发（零订单、零发送尝试），并保留对 `E-A-C` 伪边
//     的点名捕获能力；
//   - 多跳负例：仅首段授权时订单可以只覆盖首段，但业务动作不得提前落到首段终点
//     （ACC-R04-00“任务在 B 等待续段”，不得在 B 执行取货/放货）。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// registeredGraphEdges 返回站点调度图已登记的边 ID 集合（伪边判定基准）。
func registeredGraphEdges(t *testing.T, testURL, siteID string) map[string]bool {
	t.Helper()
	rows, err := pgxMustConn(t, testURL).Query(context.Background(),
		`SELECT edge_id FROM rcs_core.scheduling_graph WHERE site_id=$1`, siteID)
	if err != nil {
		t.Fatalf("查询调度图边失败: %v", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("读取调度图边失败: %v", err)
		}
		out[id] = true
	}
	return out
}

// seedAssignedTask 预置“已派车但尚未下发命令”的任务状态，直接复用工作者真实
// 订单编译与发令入口；调度分配本身由 TestWorkerClosesLoadWaitUnloadLoop 覆盖。
func seedAssignedTask(t *testing.T, store *core.Store, testURL, siteID, extID, station, vehicleID string) string {
	t.Helper()
	rep, err := store.SubmitTask(context.Background(), siteID, "test", "",
		taskSpec(extID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, station)))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.tasks SET state=$3, wms_state='dispatch' WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID, int32(rcsv1.TaskState_TASK_ASSIGNED)); err != nil {
		t.Fatalf("置任务 ASSIGNED 失败: %v", err)
	}
	if _, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3
		 WHERE site_id=$1 AND vehicle_id=$2`, siteID, vehicleID, taskID); err != nil {
		t.Fatalf("绑定车辆失败: %v", err)
	}
	return taskID
}

// seedRobotIntent 预置机器人命令意图；targetResource 为空表示本用例不校验资源
// 授权，只聚焦订单编译（资源授权由 T0-02 覆盖）。
func seedRobotIntent(t *testing.T, testURL, siteID, taskID, intentID, stepKey, actionType,
	targetResource, paramsJSON string) {
	t.Helper()
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, state)
		 VALUES ($1,$2,$3,$4,1,$5,$6,$7::jsonb,'committed')`,
		intentID, siteID, taskID, stepKey, actionType, targetResource, paramsJSON); err != nil {
		t.Fatalf("插入命令意图失败: %v", err)
	}
}

// reportVehiclePose 覆盖车辆最新可信位姿（订单编译读取的核心侧权威快照）。
func reportVehiclePose(t *testing.T, store *core.Store, siteID, vehicleID string,
	generation uint64, node, mapID string, x, y float64) {
	t.Helper()
	if _, err := store.ReportDeviceState(context.Background(), siteID,
		&rcsv1.ReportDeviceStateRequest{
			Context: devCtx(siteID),
			Snapshot: &rcsv1.DeviceSnapshot{
				Session:     &rcsv1.DeviceSession{DeviceId: vehicleID, SessionGeneration: generation},
				SnapshotSeq: uint64(time.Now().UnixNano()),
				ObservedAt:  timestamppb.Now(),
				Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
				Pose:        &rcsv1.Pose{FrameId: node, MapId: mapID, XM: x, YM: y},
			},
			FullSnapshot: true,
		}); err != nil {
		t.Fatalf("覆盖车辆位姿失败: %v", err)
	}
}

// runOrderWorker 启动真实工作者并在 window 内等待首个订单：返回 nil 表示窗口内
// 零外发（“必须拒绝”类断言据此判定）；同时返回发送尝试总数。
func runOrderWorker(t *testing.T, store *core.Store, sched *core.Scheduler,
	robot *fakeRobotAdapter, testURL, siteID string, window time.Duration) (*rcsv1.RobotOrder, int) {
	t.Helper()
	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		robot.mu.Lock()
		order := robot.lastOrder
		robot.mu.Unlock()
		if order != nil {
			// 再等一小段，让可能的重复下发/重发暴露在发送尝试计数里。
			time.Sleep(80 * time.Millisecond)
			robot.mu.Lock()
			order = robot.lastOrder
			robot.mu.Unlock()
			return order, queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID)
}

// orderNodeIDs 返回订单节点 ID 序列（错误信息复用）。
func orderNodeIDs(order *rcsv1.RobotOrder) []string {
	out := make([]string, 0, len(order.GetNodes()))
	for _, n := range order.GetNodes() {
		out = append(out, n.GetNodeId())
	}
	return out
}

// orderEdgeIDs 返回订单边 ID 序列（错误信息复用）。
func orderEdgeIDs(order *rcsv1.RobotOrder) []string {
	out := make([]string, 0, len(order.GetEdges()))
	for _, e := range order.GetEdges() {
		out = append(out, e.GetEdgeId())
	}
	return out
}

// TestQ0T001OrderMatchesAuthorizedSegment（R04 正例）——车辆在 A、仅授权 A→B、
// 目标就是 B 时，订单必须严格等于该授权段：节点 [A B]、恰一条正向边 A→B、
// 动作挂在 B、释放边界只覆盖该段且与 authorizedSegments 一致。
func TestQ0T001OrderMatchesAuthorizedSegment(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	// D+A：订单 targetPose 必须来自激活发布投影的地图几何（不再以车辆位姿占位）。
	seedActiveActivation(t, testURL, siteID, "act-q0-t001")
	seedMapNodePose(t, testURL, siteID, "act-q0-t001", "map-lab", "B", 33, 44)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-T001-R04", "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-t001", "load-1",
		"robot.load", "", `{"station":"B"}`)

	order, attempts := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
	if order == nil {
		t.Fatalf("R04：起点 A 到目标 B 有已授权边，必须下发订单，实际零外发（发送尝试 %d）", attempts)
	}
	nodes := order.GetNodes()

	// 节点序列必须严格为 [A B]：不得插入未授权节点，也不得缺起点。
	if got := orderNodeIDs(order); len(got) != 2 || got[0] != "A" || got[1] != "B" {
		t.Fatalf("R04：订单节点应为 [A B]，实际 %v", got)
	}
	// 边数必须与节点序列一一对应：n 个节点只能有 n-1 条边（既不许缺边也不许伪边）。
	if len(order.GetEdges()) != len(nodes)-1 {
		t.Fatalf("R04：边数必须为节点数-1=%d，实际 %d 条 %v",
			len(nodes)-1, len(order.GetEdges()), orderEdgeIDs(order))
	}
	// 边方向与端点：必须与授权段同向，且沿节点序列首尾相接。
	registered := registeredGraphEdges(t, testURL, siteID)
	for i, e := range order.GetEdges() {
		if !registered[e.GetEdgeId()] {
			t.Errorf("R04：订单出现调度图未登记的伪边 %q（禁止构造 E-起终点）", e.GetEdgeId())
		}
		if e.GetEdgeId() != "E-A-B" {
			t.Errorf("R04：第 %d 条边应为唯一授权边 E-A-B，实际 %q", i, e.GetEdgeId())
		}
		if e.GetStartNodeId() != nodes[i].GetNodeId() || e.GetEndNodeId() != nodes[i+1].GetNodeId() {
			t.Errorf("R04：第 %d 条边端点 %s→%s 与节点序列 %s→%s 不对应",
				i, e.GetStartNodeId(), e.GetEndNodeId(),
				nodes[i].GetNodeId(), nodes[i+1].GetNodeId())
		}
		if e.GetTravelDirection() != rcsv1.RouteEdge_TRAVEL_DIRECTION_FORWARD {
			t.Errorf("R04：第 %d 条边方向必须与授权一致（FORWARD），实际 %v",
				i, e.GetTravelDirection())
		}
	}
	// 动作落点：业务动作只能挂在订单终点（本单已授权段终点 B），起点不得挂动作。
	last := nodes[len(nodes)-1]
	if n := len(nodes[0].GetActions()); n != 0 {
		t.Errorf("R04：业务动作不得挂在起点节点 A，实际 %d 个", n)
	}
	if n := len(last.GetActions()); n != 1 {
		t.Errorf("R04：业务动作应且仅应挂在终点节点 B 一次，实际 %d 个", n)
	} else {
		action := last.GetActions()[0]
		// load 在车型侧映射为 pick（nodeActionTypeFor），动作 ID 绑定命令意图。
		if action.GetActionType() != "pick" {
			t.Errorf("R04：订单动作类型应为 pick（load 的车型映射），实际 %q",
				action.GetActionType())
		}
		if action.GetActionId() != "cmd-intent-q0-t001" {
			t.Errorf("R04：订单动作应绑定本次命令意图，实际 %q", action.GetActionId())
		}
	}
	// 释放边界：只覆盖已授权段（0..2），且必须等于授权段末端序号的最大值。
	tail := order.GetReleasedThroughSequence()
	if tail != 2 {
		t.Errorf("R04：releasedThroughSequence 只覆盖已授权段（期望 2），实际 %d", tail)
	}
	segs := order.GetAuthorizedSegments()
	if len(segs) != 1 {
		t.Fatalf("R04：订单应携带一条授权段，实际 %d 条", len(segs))
	}
	seg := segs[0]
	if seg.GetFromSequence() != 0 || seg.GetToSequence() != 2 {
		t.Errorf("R04：授权段序号区间应为 0..2，实际 %d..%d",
			seg.GetFromSequence(), seg.GetToSequence())
	}
	if seg.GetEntryNodeId() != "A" || seg.GetExitNodeId() != "B" {
		t.Errorf("R04：授权段出入口应为 A→B，实际 %s→%s",
			seg.GetEntryNodeId(), seg.GetExitNodeId())
	}
	if len(seg.GetResourceIds()) != 1 || seg.GetResourceIds()[0] != "R-AB" {
		t.Errorf("R04：授权段应绑定资源 R-AB，实际 %v", seg.GetResourceIds())
	}
	if seg.GetGrantVersion() == 0 {
		t.Errorf("R04：授权段必须带授权版本（旧版本段不得复用）")
	}
	// releasedThroughSequence 与 authorizedSegments 必须一致：既不得超过授权段
	// 末端（越权续段），也不得小于（下一段被提前释放）。
	if tail != seg.GetToSequence() {
		t.Errorf("R04：releasedThroughSequence=%d 与授权段末端 %d 不一致",
			tail, seg.GetToSequence())
	}
	if int(tail) != 2*(len(nodes)-1) {
		t.Errorf("R04：releasedThroughSequence=%d 与节点序列末端序号 %d 不一致",
			tail, 2*(len(nodes)-1))
	}
	// 位姿：节点必须带地图、坐标系与真实坐标（禁止 0,0 兜底，PA Q-06）。
	for _, n := range nodes {
		p := n.GetPose()
		if p.GetMapId() == "" || p.GetFrameId() == "" {
			t.Errorf("R04：节点 %s 缺少地图/坐标系: %+v", n.GetNodeId(), p)
		}
		if p.GetXM() == 0 && p.GetYM() == 0 {
			t.Errorf("R04：节点 %s 坐标被默认成 0,0: %+v", n.GetNodeId(), p)
		}
	}
	if tp := order.GetTargetPose(); tp.GetXM() != 33 || tp.GetYM() != 44 ||
		tp.GetMapId() != "map-lab" {
		t.Errorf("R04：targetPose 必须等于终点真实地图几何（map-lab,33,44），实际 %+v", tp)
	}
}

// TestQ0T001NoContinuationPointRejected（R04 负例，「段末不可解析」）——段末等待点
// 无法解析成可安全停车并重新申请授权的点时，订单编译永远收不了段，走尽已授权前缀
// 后必须拒绝下发：零订单、零发送调用、零 send_attempts。
//
// 三轮口径演变（本用例经三次改写，保留全过程便于复核，避免留下“语义已过时的绿”）：
//  1. 第 1 轮（12a10db 之前，原名 TestQ0T001UnreachableTargetRejected）：
//     以「目标 C 在调度图中不可达」作为拒绝前提。该前提在 D+A 分段实现下已失效——
//     只要存在「段末即合法等待点」的已授权前缀，先编首段在段末等待续段是
//     ACC-R04-00 的**正例**；旧用例只是碰巧因「地图几何缺失」零外发通过，
//     并非真的触发了不可达拒绝。
//  2. 第 2 轮（60f46d4）把拒绝前提收紧为「wait_point_id ≠ end_node」（等待点不是
//     段末节点即判不可续）。5307eec 起这条前提也不成立：走廊边 A→B 的等待点本就
//     允许指向更远的等待位 B2（正例见 TestQ0T001CorridorPrefixStopsAtFirstWaitPoint）。
//  3. 第 3 轮（5307eec，现行口径）：投影等待点校验改为「段末可解析性」试金石，
//     只拒绝两类制品——(1) 等待点节点不在发布节点集合中（漏发布/拼写错误）；
//     (2) 等待点从段末节点沿已发布有向边超过 32 跳不可达（maxWaitPointHops=32，
//     与订单编译 nextSegmentPath 的 32 跳预算同口径）。本用例即按这两类重写为
//     真正的负例，并显式 seed 段末几何，排除「几何缺失」导致的偶然零外发。
func TestQ0T001NoContinuationPointRejected(t *testing.T) {
	// 子例 1：等待点指向不存在的节点——段末 B 永远等不到可解析的等待点。
	t.Run("等待点节点不存在", func(t *testing.T) {
		const siteID = "site-a"
		store, sched, testURL := startScheduler(t, siteID)
		seedDomain(t, testURL, siteID, "dom-1")
		seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
		// 仅 A→B 登记并授权；目标 C 不在图上。段末等待点写 "W-4100"（发布集合中不存在）。
		seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "W-4100", 1)
		seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
		seedActiveActivation(t, testURL, siteID, "act-q0-t001-nocont")
		seedMapNodePose(t, testURL, siteID, "act-q0-t001-nocont", "map-lab", "B", 33, 44)

		ledger := newActionLedger()
		robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
		reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
		taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-T001-R04-NEG", "C", "V-1")
		seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-t001-neg", "load-1",
			"robot.load", "", `{"station":"C"}`)

		order, attempts := runOrderWorker(t, store, sched, robot, testURL, siteID, 900*time.Millisecond)
		// 零外发三重证据：适配器未收到订单、未登记发送尝试、无段行可核对。
		if order != nil {
			t.Errorf("R04：段末等待点不可解析时必须拒绝下发，实际下发订单 nodes=%v edges=%v；%s",
				orderNodeIDs(order), orderEdgeIDs(order),
				strings.Join(explainRouteAnomaly(t, testURL, siteID, order, "C",
					map[string]bool{"E-A-B": true}), "；"))
		}
		robot.mu.Lock()
		calls := robot.sendCalls
		robot.mu.Unlock()
		if calls != 0 {
			t.Errorf("R04：段末等待点不可解析时适配器发送次数必须为 0，实际 %d", calls)
		}
		if attempts != 0 {
			t.Errorf("R04：段末等待点不可解析时不得登记发送尝试，实际 %d 条", attempts)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization
			 WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != 0 {
			t.Errorf("R04：拒绝下发时不得登记段授权证据，实际 %d 条", n)
		}
		// 台账点名拒绝原因：证明拦截来自段末可解析性，而不是其它前置条件（如几何缺失）。
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action='order_contract' AND result='rejected'
			   AND detail->>'reason'='SEGMENT_END_NOT_CONTINUABLE'`, siteID); n == 0 {
			t.Errorf("R04：应记录 rejected/SEGMENT_END_NOT_CONTINUABLE 台账，实际 0 条")
		}
	})

	// 子例 2：等待点在 32 跳之外——33 条边串成走廊 A→N01→…→N33，每条边的等待点都写
	// 走廊末节点 N33：从 A 到 N33 需要 33 跳，超过 32 跳解析上限（maxWaitPointHops），
	// 任何一跳都收不了段，编译走满 32 跳预算后必须拒绝。
	t.Run("等待点超过32跳不可达", func(t *testing.T) {
		const siteID = "site-a"
		const hops = 33
		store, sched, testURL := startScheduler(t, siteID)
		seedDomain(t, testURL, siteID, "dom-1")
		seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
		prev := "A"
		for i := 1; i <= hops; i++ {
			node := fmt.Sprintf("N%02d", i)
			seedGraphEdge(t, testURL, siteID, fmt.Sprintf("E-%02d", i), prev, node, 1.0,
				fmt.Sprintf("R-%02d", i), fmt.Sprintf("cg-%02d", i), "N33", 1)
			prev = node
		}
		// 目标 C 不在图上：只能沿走廊走，且没有任何一跳能在 32 跳内解析到等待点 N33。
		seedActiveActivation(t, testURL, siteID, "act-q0-t001-far")

		ledger := newActionLedger()
		robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
		reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
		taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-T001-R04-FAR", "C", "V-1")
		seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-t001-far", "load-1",
			"robot.load", "", `{"station":"C"}`)

		// 观察窗放宽到 3s：33 跳走廊要逐跳走满 32 跳预算才会触发拒绝。
		order, attempts := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
		if order != nil {
			t.Errorf("R04：等待点超过 32 跳不可达时必须拒绝下发，实际下发订单 nodes=%v edges=%v",
				orderNodeIDs(order), orderEdgeIDs(order))
		}
		robot.mu.Lock()
		calls := robot.sendCalls
		robot.mu.Unlock()
		if calls != 0 {
			t.Errorf("R04：等待点超过 32 跳不可达时适配器发送次数必须为 0，实际 %d", calls)
		}
		if attempts != 0 {
			t.Errorf("R04：等待点超过 32 跳不可达时不得登记发送尝试，实际 %d 条", attempts)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization
			 WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != 0 {
			t.Errorf("R04：拒绝下发时不得登记段授权证据，实际 %d 条", n)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action='order_contract' AND result='rejected'
			   AND detail->>'reason'='SEGMENT_END_NOT_CONTINUABLE'`, siteID); n == 0 {
			t.Errorf("R04：应记录 rejected/SEGMENT_END_NOT_CONTINUABLE 台账，实际 0 条")
		}
	})
}

// TestQ0T001MultiHopAuthorizedKeepsActionOffFirstHop（R04 负例，多跳）——A→B、B→C
// 均在调度图登记并授权、目标 C 时，首段订单可以只覆盖 A→B（ACC-R04-00：任务在 B
// 等待续段），但业务动作不得提前落到首段终点 B，释放边界也不得越过首段。
func TestQ0T001MultiHopAuthorizedKeepsActionOffFirstHop(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	// D+A：首段终点 B 与续段终点 C 都需要真实几何才能编单。
	seedActiveActivation(t, testURL, siteID, "act-q0-t001-multi")
	seedMapNodePose(t, testURL, siteID, "act-q0-t001-multi", "map-lab", "B", 33, 44)
	seedMapNodePose(t, testURL, siteID, "act-q0-t001-multi", "map-lab", "C", 55, 66)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-T001-R04-MULTI", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-t001-multi", "load-1",
		"robot.load", "", `{"station":"C"}`)

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
	if order == nil {
		// ACC-R04-00 的正例前提就是“下发首段订单并在 B 等待续段”，这里不接受零外发。
		t.Fatalf("R04：A→B→C 均已授权且目标可达，必须下发首段订单，实际零外发")
	}
	// 首段订单不得越过已授权首段：不出现 B→C 元素、不出现节点 C。
	for _, n := range order.GetNodes() {
		if n.GetNodeId() == "C" {
			t.Errorf("R04：首段授权只到 B，订单不得包含未授权节点 C，实际 nodes=%v",
				orderNodeIDs(order))
		}
	}
	for _, e := range order.GetEdges() {
		if e.GetEdgeId() != "E-A-B" {
			t.Errorf("R04：首段订单只允许授权边 E-A-B，实际边 %v", orderEdgeIDs(order))
		}
	}
	// 动作落点：目标 C 未到达，取货/放货动作不得挂在首段终点 B（否则等于让车辆在
	// 错误工位执行物理动作）。
	for _, n := range order.GetNodes() {
		if n.GetNodeId() == "C" {
			continue
		}
		for _, a := range n.GetActions() {
			t.Errorf("R04：目标 C 未到达，业务动作 %s(%s) 不得挂在节点 %s（首个 hop 终点）",
				a.GetActionId(), a.GetActionType(), n.GetNodeId())
		}
	}
	// 释放边界只覆盖首段（0..2）：未授权续段必须到达后重新授权。
	if tail := order.GetReleasedThroughSequence(); tail != 2 {
		t.Errorf("R04：首段订单 releasedThroughSequence 必须为 2（只覆盖已授权段），实际 %d", tail)
	}
	for _, seg := range order.GetAuthorizedSegments() {
		if seg.GetToSequence() > 2 {
			t.Errorf("R04：授权段末端不得越过首段（<=2），实际 %d..%d",
				seg.GetFromSequence(), seg.GetToSequence())
		}
	}
}

// explainRouteAnomaly 汇总订单与“授权边界”的偏差，用于在“必须零外发”断言失败时
// 点名具体错误行为：原始 `E-A-C` 伪边、未登记/未授权边、越权节点、动作落点错误。
func explainRouteAnomaly(t *testing.T, testURL, siteID string, order *rcsv1.RobotOrder,
	target string, authorized map[string]bool) []string {
	t.Helper()
	registered := registeredGraphEdges(t, testURL, siteID)
	out := make([]string, 0, 4)
	for _, e := range order.GetEdges() {
		fake := fmt.Sprintf("E-%s-%s", e.GetStartNodeId(), target)
		switch {
		case !registered[e.GetEdgeId()]:
			out = append(out, fmt.Sprintf("出现未登记伪边 %s（%s→%s，疑似 E-起终点构造 %s）",
				e.GetEdgeId(), e.GetStartNodeId(), e.GetEndNodeId(), fake))
		case !authorized[e.GetEdgeId()]:
			out = append(out, fmt.Sprintf("出现未授权边 %s", e.GetEdgeId()))
		}
	}
	for _, n := range order.GetNodes() {
		if n.GetNodeId() == target {
			out = append(out, fmt.Sprintf("订单包含未授权目标节点 %s", n.GetNodeId()))
		}
		for _, a := range n.GetActions() {
			if n.GetNodeId() != target {
				out = append(out, fmt.Sprintf("业务动作 %s(%s) 落到首个 hop 终点 %s（目标 %s 未到达）",
					a.GetActionId(), a.GetActionType(), n.GetNodeId(), target))
			}
		}
	}
	if len(out) == 0 {
		out = append(out, "订单元素未命中已知错误模式，需按 R04 授权边界人工复核")
	}
	return out
}

// TestQ0T001StoppedWithoutTerminalEvidenceIsUnknown（R02）——真实 MQTT 入站：
// 订单匹配、车辆已停、无活动动作，但缺少终点序号/节点边状态时只能 UNKNOWN；
// 只有终点、边释放、动作与位置证据齐备才允许 SUCCEEDED。
func TestQ0T001StoppedWithoutTerminalEvidenceIsUnknown(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"AGV-NEG:2.1.0", "AGV-POS:2.1.0"}, &fakePermit{}, true)

	send := func(deviceID, commandID, orderKey string) {
		t.Helper()
		rep, err := client.SendCommand(ctx, robotOrderReq("site-a", deviceID, commandID, 1,
			&rcsv1.RobotOrder{
				RobotOrderKey: orderKey, UpdateIndex: 0,
				Nodes: []*rcsv1.RouteNode{
					{NodeId: "N1", Pose: &rcsv1.Pose{MapId: "map-lab", XM: 1, YM: 1}},
					{NodeId: "N2", Pose: &rcsv1.Pose{MapId: "map-lab", XM: 5, YM: 1}},
				},
				Edges: []*rcsv1.RouteEdge{{EdgeId: "E1", StartNodeId: "N1", EndNodeId: "N2"}},
				// 授权证据（R02-S4）：空授权段是安全前置，两种模式都不得外发。
				AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
					SegmentId: "SEG-E1", FromSequence: 0, ToSequence: 2,
					EntryNodeId: "N1", ExitNodeId: "N2",
				}},
				TargetPose: &rcsv1.Pose{MapId: "map-lab", FrameId: "N2", XM: 5, YM: 1},
			}))
		if err != nil {
			t.Fatalf("下发订单 %s 失败: %v", commandID, err)
		}
		if rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
			t.Fatalf("订单 %s 未受理: %+v", commandID, rep)
		}
	}
	state := func(deviceID, orderKey string, extra map[string]any) {
		t.Helper()
		body := map[string]any{
			"headerId": 1, "timestamp": "2026-12-20T00:00:00.000Z",
			"orderId": orderKey, "orderUpdateId": 0, "driving": false,
			"lastNodeId": "N1",
			"agvPosition": map[string]any{
				"x": 1, "y": 1, "theta": 0, "mapId": "map-lab", "positionInitialized": true,
			},
		}
		for k, v := range extra {
			body[k] = v
		}
		vdaState(t, broker, "rcs/sim", deviceID, "2.1.0", body)
	}
	waitOrder := func(deviceID, orderKey string) {
		t.Helper()
		if !waitFor(t, 5*time.Second, func() bool {
			snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
				Context: vdaDeviceCtx("site-a"), DeviceId: deviceID,
			})
			if err != nil {
				return false
			}
			for _, ref := range snap.GetActiveProtocolCommands() {
				if ref.GetOrderId() == orderKey {
					return true
				}
			}
			return false
		}) {
			t.Fatalf("%s 未吸收订单 %s 状态", deviceID, orderKey)
		}
	}
	query := func(deviceID, commandID string) rcsv1.ExecutionState {
		t.Helper()
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   vdaDeviceCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: deviceID},
			CommandId: commandID,
		})
		if err != nil {
			t.Fatalf("查询 %s 执行证据失败: %v", commandID, err)
		}
		return q.GetEvidence().GetState()
	}

	// 负例：订单匹配且已停车，但没有 nodeStates/edgeStates/lastNodeSequenceId，
	// 也没有可核对的完成动作 —— 不能据此宣布成功（ACC-R02-01）。
	send("AGV-NEG", "CMD-Q0-R02-NEG", "RO-Q0-R02-NEG")
	state("AGV-NEG", "RO-Q0-R02-NEG", map[string]any{"actionStates": []any{}})
	waitOrder("AGV-NEG", "RO-Q0-R02-NEG")
	if st := query("AGV-NEG", "CMD-Q0-R02-NEG"); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("R02：缺少终点/边/动作证据时不得判成功，期望 UNKNOWN，实际 %v", st)
	}

	// 正例：终点序号、已释放边、动作 FINISHED 与终点位置齐备后才允许 SUCCEEDED。
	send("AGV-POS", "CMD-Q0-R02-POS", "RO-Q0-R02-POS")
	state("AGV-POS", "RO-Q0-R02-POS", map[string]any{
		"lastNodeId":         "N2",
		"lastNodeSequenceId": 2,
		"driving":            false,
		"nodeStates": []any{
			map[string]any{"nodeId": "N1", "sequenceId": 0, "released": true},
			map[string]any{"nodeId": "N2", "sequenceId": 2, "released": true},
		},
		"edgeStates": []any{
			map[string]any{"edgeId": "E1", "sequenceId": 1, "released": true},
		},
		"agvPosition": map[string]any{
			"x": 5, "y": 1, "theta": 0, "mapId": "map-lab", "positionInitialized": true,
		},
	})
	waitOrder("AGV-POS", "RO-Q0-R02-POS")
	if st := query("AGV-POS", "CMD-Q0-R02-POS"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("R02：终点证据齐备时应 SUCCEEDED，实际 %v", st)
	}
}

// TestQ0T001FirstSegmentFromPartialAuthorization（R04，架构裁定 a）——A→C 意图 +
// 仅授权 A→B 时按“已授权的连续前缀”编出首段：键后缀 -s1、segment_seq=1、
// authorizedSegments 恰为 [A→B]、releasedThroughSequence=B.seq、targetPose=B、
// 首段节点 [A,B]、动作不挂首段，任务与步骤保持 RUNNING 且不回传 finished；
// 下一 tick 不得用同一键覆盖该段证据。
func TestQ0T001FirstSegmentFromPartialAuthorization(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	// 仅登记 A→B 一条授权边（段末合法等待点 B）；B→C 与 A→C 均不存在。
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	// D+A：段末 B 需要激活发布投影的真实几何才能编单。
	seedActiveActivation(t, testURL, siteID, "act-q0-t001-partial")
	seedMapNodePose(t, testURL, siteID, "act-q0-t001-partial", "map-lab", "B", 33, 44)

	ledger := newActionLedger()
	// autoReport=false：首段只有移动、没有动作，不能提前产生执行完成证据。
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-T001-R04", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-t001", "load-1",
		"robot.load", "", `{"station":"C"}`)

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
	if order == nil {
		t.Fatalf("R04：部分授权时应编出首段订单，实际未下发")
	}

	// 键即段键：RO-<task>-<step>-s1。
	wantKey := "RO-" + taskID + "-load-1-s1"
	if order.GetRobotOrderKey() != wantKey {
		t.Errorf("首段订单键应为 %q，实际 %q", wantKey, order.GetRobotOrderKey())
	}
	// 节点：仅已授权前缀 [A,B]；不得包含未授权目标 C，且首段不得挂动作。
	for _, n := range order.GetNodes() {
		if n.GetNodeId() == "C" {
			t.Errorf("首段订单不得包含未授权目标节点 C，实际 %v", orderNodeIDs(order))
		}
		if len(n.GetActions()) > 0 {
			t.Errorf("首段不得挂动作（动作只能在到达目标站点的段）：node=%s actions=%v",
				n.GetNodeId(), n.GetActions())
		}
	}
	if ids := orderNodeIDs(order); len(ids) != 2 || ids[0] != "A" || ids[1] != "B" {
		t.Fatalf("首段节点应为 [A B]，实际 %v", ids)
	}
	if edges := orderEdgeIDs(order); len(edges) != 1 || edges[0] != "E-A-B" {
		t.Errorf("首段边应恰为 E-A-B，实际 %v", edges)
	}
	// 授权段恰为 [A→B]，释放边界到 B 的序号。
	segments := order.GetAuthorizedSegments()
	if len(segments) != 1 {
		t.Fatalf("首段授权段应恰为 1 条，实际 %d: %+v", len(segments), segments)
	}
	if segments[0].GetEntryNodeId() != "A" || segments[0].GetExitNodeId() != "B" ||
		segments[0].GetFromSequence() != 0 || segments[0].GetToSequence() != 2 {
		t.Errorf("授权段应为 A→B [0,2]，实际 %+v", segments[0])
	}
	if got := order.GetReleasedThroughSequence(); got != 2 {
		t.Errorf("releasedThroughSequence 应等于 B.seq=2，实际 %d", got)
	}
	// 目标位姿 = 首段终点 B 的地图几何。
	if pose := order.GetTargetPose(); pose.GetFrameId() != "B" || pose.GetMapId() != "map-lab" {
		t.Errorf("targetPose 应为首段终点 B，实际 %+v", pose)
	}

	// 落库：订单键与段状态一致（segment_seq=1），授权段可核对。
	var segSeq, segmentCount int
	var exitNode string
	if err := conn.QueryRow(context.Background(),
		`SELECT segment_seq, authorized_segments->0->>'exitNodeId',
		        jsonb_array_length(authorized_segments)
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		siteID, wantKey).Scan(&segSeq, &exitNode, &segmentCount); err != nil {
		t.Fatalf("读取段行失败: %v", err)
	}
	if segSeq != 1 || exitNode != "B" || segmentCount != 1 {
		t.Errorf("段行应为 segment_seq=1/exit=B/1 段，实际 seq=%d exit=%s count=%d",
			segSeq, exitNode, segmentCount)
	}

	// 任务与步骤仍 RUNNING，且未回传 finished（动作尚未执行）。
	var state int32
	var wmsState string
	if err := conn.QueryRow(context.Background(),
		`SELECT state, wms_state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		siteID, taskID).Scan(&state, &wmsState); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("首段下发后任务应保持 RUNNING，实际 %v", rcsv1.TaskState(state))
	}
	if wmsState == "finished" {
		t.Errorf("首段未到目标站点，不得写 WMS finished（wms_state=%s）", wmsState)
	}
	var finishedEvents int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND payload::text LIKE '%FINISHED%'`, siteID).Scan(&finishedEvents); err != nil {
		t.Fatalf("读取回传事件失败: %v", err)
	}
	if finishedEvents != 0 {
		t.Errorf("不得回传 WMS finished，实际 %d 条", finishedEvents)
	}

	// 下一 tick：同一段重编译内容不变，不得覆盖段行（时间戳/证据/段序号保持）。
	var updatedBefore string
	if err := conn.QueryRow(context.Background(),
		`SELECT updated_at::text FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, wantKey).Scan(&updatedBefore); err != nil {
		t.Fatalf("读取段行时间戳失败: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	var updatedAfter string
	var rows int
	if err := conn.QueryRow(context.Background(),
		`SELECT updated_at::text, count(*) OVER () FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, wantKey).Scan(&updatedAfter, &rows); err != nil {
		t.Fatalf("复查段行失败: %v", err)
	}
	if rows != 1 || updatedAfter != updatedBefore {
		t.Errorf("下一 tick 不得用同一键覆盖段行：rows=%d before=%s after=%s",
			rows, updatedBefore, updatedAfter)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 AND order_key LIKE $3`,
		siteID, taskID, "RO-"+taskID+"-load-1-s%"); n != 1 {
		t.Errorf("未到段末前不得推进新段键，实际段行 %d", n)
	}
}

// TestQ0T001EmptyAuthorizedSegmentsNoDispatch（R04 负例）——完全无已授权边（空集）时
// 首段不可编：零外发、零发送尝试，并按 rejected 记契约台账（不记 would_reject）。
func TestQ0T001EmptyAuthorizedSegmentsNoDispatch(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	// 不登记任何 A 出发的边：已授权段为空集。

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-T001-EMPTY", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-empty", "load-1",
		"robot.load", "", `{"station":"C"}`)

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, time.Second)
	if order != nil {
		t.Fatalf("空授权段不得外发订单，实际下发 %+v", order)
	}
	if !waitFor(t, 3*time.Second, func() bool {
		var n int
		if err := conn.QueryRow(context.Background(),
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action='order_contract' AND result='rejected'
			   AND detail->>'reason'='NO_AUTHORIZED_SEGMENT'`, siteID).Scan(&n); err != nil {
			return false
		}
		return n > 0
	}) {
		t.Fatalf("空授权段应在契约台账记 rejected/NO_AUTHORIZED_SEGMENT")
	}

	// 零外发：适配器未收到任何命令（等价 MQTT 发布 0）。
	robot.mu.Lock()
	sendCalls := robot.sendCalls
	robot.mu.Unlock()
	if sendCalls != 0 {
		t.Errorf("空授权段不得外发订单：sendCalls=%d", sendCalls)
	}
	// 零发送尝试、零段行：拒绝发生在发令之前。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND command_id='cmd-intent-q0-empty'`, siteID); n != 0 {
		t.Errorf("空授权段不得留下发送尝试，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != 0 {
		t.Errorf("空授权段不得留下段行，实际 %d", n)
	}
	var rejected, wouldReject int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FILTER (WHERE result='rejected'),
		        count(*) FILTER (WHERE result='would_reject')
		 FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='order_contract'`, siteID).Scan(&rejected, &wouldReject); err != nil {
		t.Fatalf("读取契约台账失败: %v", err)
	}
	if rejected == 0 || wouldReject != 0 {
		t.Errorf("空授权段属安全前置应记 rejected（不记 would_reject）：rejected=%d would=%d",
			rejected, wouldReject)
	}
}

// TestQ0T001ReachableButPartiallyAuthorized（R04，裁定 a 的常见入口）——图上
// A→B、B→C 均存在且允许该车型，但只授权到 A→B：必须编出 s1(A→B)，不得因为
// “整条路线尚未完全授权”而按空集拒绝，也不得提前消耗 B→C 的资源预约。
func TestQ0T001ReachableButPartiallyAuthorized(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	// 只授权首段资源；B→C 的 R-BC 没有 resource_authorizations 行。
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedActiveActivation(t, testURL, siteID, "act-q0-partial-reach")
	seedMapNodePose(t, testURL, siteID, "act-q0-partial-reach", "map-lab", "B", 33, 44)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-PARTIAL-REACH", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-partial-reach", "load-1",
		"robot.load", "", `{"station":"C"}`)

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
	if order == nil {
		t.Fatalf("R04：图上可达、只授权 A→B 时应编出首段，实际零外发")
	}
	wantKey := "RO-" + taskID + "-load-1-s1"
	if order.GetRobotOrderKey() != wantKey {
		t.Errorf("部分授权首段键应为 %q，实际 %q", wantKey, order.GetRobotOrderKey())
	}
	if ids := orderNodeIDs(order); len(ids) != 2 || ids[0] != "A" || ids[1] != "B" {
		t.Fatalf("部分授权首段节点应为 [A B]，实际 %v", ids)
	}
	if segs := order.GetAuthorizedSegments(); len(segs) != 1 || segs[0].GetExitNodeId() != "B" {
		t.Errorf("部分授权首段应只含 A→B，实际 %+v", segs)
	}
	if tail := order.GetReleasedThroughSequence(); tail != 2 {
		t.Errorf("部分授权首段释放边界应为 2，实际 %d", tail)
	}
	for _, n := range order.GetNodes() {
		if len(n.GetActions()) > 0 {
			t.Errorf("未到目标站点不得挂动作：node=%s", n.GetNodeId())
		}
	}
	// 未授权续段的资源不得被提前占位（授权只到 A→B）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id='R-BC'`, siteID, taskID); n != 0 {
		t.Errorf("只授权 A→B 时不得占用 R-BC，实际 %d 条", n)
	}
}

// TestQ0T001CorridorPrefixStopsAtFirstWaitPoint（R04）——A→B 的 B 是无等待位的
// 走廊节点，B→B2 的 B2 才是等待点：首段必须沿授权出边走到 B2，而不是先取 A→B
// 再按“段末不是等待点”误拒。
func TestQ0T001CorridorPrefixStopsAtFirstWaitPoint(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	// B 的等待点是 B2（不是自身），属走廊节点；B2 的等待点是自己。
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B2", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-B2", "B", "B2", 1.0, "R-BB2", "cg-bb2", "B2", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BB2", 1, "cg-bb2")
	seedActiveActivation(t, testURL, siteID, "act-q0-corridor")
	seedMapNodePose(t, testURL, siteID, "act-q0-corridor", "map-lab", "B", 33, 44)
	seedMapNodePose(t, testURL, siteID, "act-q0-corridor", "map-lab", "B2", 44, 55)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-CORRIDOR", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-corridor", "load-1",
		"robot.load", "", `{"station":"C"}`)

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, 3*time.Second)
	if order == nil {
		t.Fatalf("R04：走廊前缀存在合法等待点 B2 时应编出首段，实际零外发")
	}
	if ids := orderNodeIDs(order); len(ids) != 3 || ids[0] != "A" || ids[1] != "B" || ids[2] != "B2" {
		t.Fatalf("走廊前缀首段节点应为 [A B B2]，实际 %v", ids)
	}
	if edges := orderEdgeIDs(order); len(edges) != 2 || edges[0] != "E-A-B" || edges[1] != "E-B-B2" {
		t.Errorf("走廊前缀首段边应为 [E-A-B E-B-B2]，实际 %v", edges)
	}
	segs := order.GetAuthorizedSegments()
	if len(segs) != 1 || segs[0].GetExitNodeId() != "B2" || segs[0].GetToSequence() != 4 {
		t.Fatalf("走廊前缀应合并为一段 A→B2 [0,4]，实际 %+v", segs)
	}
	if tail := order.GetReleasedThroughSequence(); tail != 4 {
		t.Errorf("走廊前缀释放边界应为 4，实际 %d", tail)
	}
	if pose := order.GetTargetPose(); pose.GetFrameId() != "B2" {
		t.Errorf("targetPose 应为等待点 B2，实际 %s", pose.GetFrameId())
	}
	for _, n := range order.GetNodes() {
		if len(n.GetActions()) > 0 {
			t.Errorf("未到目标站点不得挂动作：node=%s", n.GetNodeId())
		}
	}
}

// TestQ0T001StartPositionUnknownNoDispatch（R04-01 负例）——起点定位未知/过期是
// 硬前置：零外发、零发送尝试，并记 rejected/START_POSITION_UNKNOWN 台账。
func TestQ0T001StartPositionUnknownNoDispatch(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	// 起点定位未知：快照存在但位姿未初始化（无地图、坐标为 0），不得退化为站点。
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot)
		 VALUES ('V-1',$1,1,1,'{"pose":{"mapId":"","frameId":"","xM":0,"yM":0}}'::jsonb)
		 ON CONFLICT (device_id) DO UPDATE
		 SET snapshot=EXCLUDED.snapshot, session_generation=EXCLUDED.session_generation,
		     snapshot_seq=EXCLUDED.snapshot_seq, updated_at=now()`, siteID); err != nil {
		t.Fatalf("写入未知位姿快照失败: %v", err)
	}
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q0-POS-UNKNOWN", "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q0-pos-unknown", "load-1",
		"robot.load", "", `{"station":"B"}`)

	order, _ := runOrderWorker(t, store, sched, robot, testURL, siteID, time.Second)
	if order != nil {
		t.Fatalf("起点定位未知不得外发订单，实际下发 %+v", order)
	}
	if !waitFor(t, 3*time.Second, func() bool {
		var n int
		if err := conn.QueryRow(context.Background(),
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action='order_contract' AND result='rejected'
			   AND detail->>'reason'='START_POSITION_UNKNOWN'`, siteID).Scan(&n); err != nil {
			return false
		}
		return n > 0
	}) {
		t.Fatalf("定位未知应记 rejected/START_POSITION_UNKNOWN 台账")
	}
	robot.mu.Lock()
	sendCalls := robot.sendCalls
	robot.mu.Unlock()
	if sendCalls != 0 {
		t.Errorf("定位未知不得外发：sendCalls=%d", sendCalls)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND command_id='cmd-intent-q0-pos-unknown'`, siteID); n != 0 {
		t.Errorf("定位未知不得留下发送尝试，实际 %d", n)
	}
}
