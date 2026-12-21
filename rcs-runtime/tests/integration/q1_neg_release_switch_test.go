package integration

// ACC-R04-03 负例（发布版本切换后不得据旧图发单、也不得覆盖旧授权证据）。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R04-03、23Q0 §11.5（mapRevision 内容哈希口径）
// 与不变量 I04/I08。口径：
//   - 激活版本从 R4 切到 R5 后，任何新订单都必须携带 R5 的内容哈希与 R5 几何，
//     不得继续用 R4 的坐标编单；
//   - 已在途的 R4 订单不得因切换而重发（发送尝试数不变）；
//   - 已下发的 R4 授权行是“当时用哪版地图发的单”的证据，不得被新激活的几何覆盖。

import (
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
)

// TestQ1ACCR0403OldReleaseEpochZeroPublish 覆盖激活版本切换窗口内的编单与授权证据。
func TestQ1ACCR0403OldReleaseEpochZeroPublish(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	// R4 激活：B(33,44)/C(55,66)，内容哈希 q1mMapHashR4。
	q1mSeedActivation(t, testURL, siteID, "act-r4")
	q1mSeedNodePoseRev(t, testURL, siteID, "act-r4", "map-lab", "B", q1mMapHashR4, 33, 44)
	q1mSeedNodePoseRev(t, testURL, siteID, "act-r4", "map-lab", "C", q1mMapHashR4, 55, 66)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-R0403", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-r0403", "load-1",
		"robot.load", "", `{"station":"C"}`)
	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	seg1Key := "RO-" + taskID + "-load-1-s1"
	first := q1mWaitOrderKey(t, robot, seg1Key, 5*time.Second)
	q1mAssertOrderPoseRevision(t, first, q1mMapHashR4, "R4 首段")
	attempt1 := q1mLatestAttempt(t, testURL, siteID, "V-1")
	// R4 授权行的目标几何（切换前证据基线）。
	r4Revision := q1mStoredTargetRevision(t, testURL, siteID, seg1Key)
	if r4Revision != q1mMapHashR4 {
		t.Fatalf("用例前提不成立：R4 首段授权应持久化 %q，实际 %q", q1mMapHashR4, r4Revision)
	}
	var r4X, r4Y float64
	if err := pgxMustConn(t, testURL).QueryRow(t.Context(),
		`SELECT (target_pose->>'xM')::float8, (target_pose->>'yM')::float8
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		siteID, seg1Key).Scan(&r4X, &r4Y); err != nil {
		t.Fatalf("读取 R4 授权目标几何失败: %v", err)
	}

	// 切到 R5 激活：新哈希 + 新几何（坐标整体平移，便于区分来源）。
	q1mSeedActivation(t, testURL, siteID, "act-r5")
	q1mSeedNodePoseRev(t, testURL, siteID, "act-r5", "map-lab", "B", q1mMapHashR5, 331, 441)
	q1mSeedNodePoseRev(t, testURL, siteID, "act-r5", "map-lab", "C", q1mMapHashR5, 551, 661)
	// 明确跨越至少一个调度周期：切换窗口内工作者会重新编译在途段。
	time.Sleep(200 * time.Millisecond)

	// 车辆在新图坐标下到达 B 并回证段末 → 续段必须以 R5 编单。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 331, 441)
	q1mReportSucceeded(t, robot, "V-1", attempt1)
	second := q1mWaitOtherOrder(t, robot, seg1Key, 6*time.Second)
	q1mAssertOrderPoseRevision(t, second, q1mMapHashR5, "切换后续段")
	if got := second.GetTargetPose(); got.GetXM() != 551 || got.GetYM() != 661 {
		t.Errorf("① 行为错：切换后订单必须用 R5 几何 (551,661)，实际 (%v,%v)（旧图 %v,%v）",
			got.GetXM(), got.GetYM(), r4X, r4Y)
	}
	// ② 旧 R4 授权行是“当版地图发单”的证据，不得被新激活覆盖。
	if got := q1mStoredTargetRevision(t, testURL, siteID, seg1Key); got != q1mMapHashR4 {
		t.Errorf("② 行为错：切换后覆盖了在途 R4 授权行的地图版本（%q→%q），"+
			"授权证据与车端实际执行的订单版本不一致", q1mMapHashR4, got)
	}
	var nowX, nowY float64
	if err := pgxMustConn(t, testURL).QueryRow(t.Context(),
		`SELECT (target_pose->>'xM')::float8, (target_pose->>'yM')::float8
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		siteID, seg1Key).Scan(&nowX, &nowY); err != nil {
		t.Fatalf("读取 R4 授权目标几何失败: %v", err)
	}
	if nowX != r4X || nowY != r4Y {
		t.Errorf("② 行为错：切换后覆盖了在途 R4 授权行的目标几何（(%v,%v)→(%v,%v)）",
			r4X, r4Y, nowX, nowY)
	}
	// ③ 在途 R4 订单不得因切换重发。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id='V-1' AND command_id=$2`,
		siteID, attempt1.CommandID); n != 1 {
		t.Errorf("③ 行为错：切换窗口内 R4 在途订单被重发，发送尝试 %d 条，期望 1", n)
	}
	// 整段任务仍在执行（切换不得把任务判成终态）。
	if state, wms := q1mTaskState(t, testURL, siteID, taskID); state != 5 {
		t.Errorf("任务状态必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
	}
}
