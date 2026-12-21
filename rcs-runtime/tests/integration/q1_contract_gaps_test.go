package integration

// Q1 契约缺口用例（⑨⑪）：多跳续段授权是否绕过域/机型限制、订单是否携带地图修订。
//
// 这三条在 5000781（D+A 实现，绿基线）上**仍然失败**，属实现缺口而不是用例错误：
//   ⑨a 续段取路未按机型过滤：调度路径搜索按 scheduling_graph.machine_type 过滤
//       （internal/core/policy/search.go:49、:112），而工作者续段取路的
//       nextSegmentHop（internal/core/order.go）完全没有 machine_type 条件；
//   ⑨b 续段授权未复核跨域交接冻结：首段提交 CommitReservations 有
//       VEHICLE_IN_TRANSFER 冻结检查（internal/core/commit.go），续段
//       CommitContinuationSegment（internal/core/order_segment.go）只复核租约/代次、
//       任务状态与车辆绑定，没有交接冻结与域登记/派发代次复核；
//   ⑪ 订单位姿未携带 mapRevision：Pose.mapRevision 在 proto 已定义
//       （rcs-architecture/proto/rcs/v1/common.proto:57），发布清单对
//       mapRevision 是必填项（internal/core/activation.go:555 校验），但激活投影只把
//       map_id 写进 map_node_poses（internal/core/projection.go addMapDocument），
//       订单编译 mapNodePose 也不填 mapRevision，车端/网关无法把订单绑定到地图修订。
//
// 判定口径：多跳续段是 D+A 新增能力，必须与首段提交遵守同一套限制，否则等于用
// “续段”绕过域/机型/交接冻结；mapRevision 缺失使“订单用哪版地图编的”无法核对。

import (
	"context"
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

// TestQ1OrderPoseCarriesMapRevision（⑪）——订单位姿必须携带地图修订号，才能核对
// “这一单是用哪一版地图编的”。当前实现 targetPose 与节点位姿的 mapRevision 均为空。
func TestQ1OrderPoseCarriesMapRevision(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	q1mSeedActivation(t, testURL, siteID, "act-q1m-rev")
	q1mSeedNodePose(t, testURL, siteID, "act-q1m-rev", "map-lab", "B", 33, 44)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1M-REV", "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1m-rev", "load-1",
		"robot.load", "", `{"station":"B"}`)

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	order := q1mWaitOrderKey(t, robot, "RO-"+taskID+"-load-1-s1", 5*time.Second)

	// 目标位姿与节点位姿都必须带地图修订（同一次激活的同图版本）。
	revisions := map[string]string{}
	if rev := order.GetTargetPose().GetMapRevision(); rev == "" {
		t.Errorf("⑪：订单 targetPose 缺少 mapRevision（车端无法核对地图修订）")
	} else {
		revisions["targetPose"] = rev
	}
	for _, n := range order.GetNodes() {
		rev := n.GetPose().GetMapRevision()
		if rev == "" {
			t.Errorf("⑪：订单节点 %s 位姿缺少 mapRevision", n.GetNodeId())
			continue
		}
		revisions[n.GetNodeId()] = rev
	}
	for who, rev := range revisions {
		if rev != revisions["targetPose"] {
			t.Errorf("⑪：%s 的 mapRevision=%q 与 targetPose=%q 不一致（同一订单必须同图版本）",
				who, rev, revisions["targetPose"])
		}
	}
}
