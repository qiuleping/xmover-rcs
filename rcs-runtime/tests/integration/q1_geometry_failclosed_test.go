package integration

// Q1 续段几何 fail-closed（⑥）独立验收用例：首段可以按地图几何编单，但续段目标
// 节点在当前激活发布里没有几何时，observe 与 enforce 两种契约模式都必须拒绝下发，
// 且分别登记 would_reject / rejected 台账；旧段不得重发、任务保持 RUNNING。
//
// 与 TestQ1NoGeometryFailsClosedBothModes 的区别：后者验证“首段无几何”，本用例验证
// “首段有几何、续段无几何”——这是多跳续段新增的风险面（D+A 才可能出现）。
// 基线：c417014（只有占位位姿、observe 仍外发）应失败；5000781 应通过。

import (
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1ContinuationWithoutGeometryFailsClosed 验证续段几何缺失在两种契约模式下
// 都 fail-closed：零新外发、旧段不重发、任务 RUNNING、台账原因码可定位。
func TestQ1ContinuationWithoutGeometryFailsClosed(t *testing.T) {
	cases := []struct {
		mode       string
		wantResult string
	}{
		{mode: string(core.OrderContractObserve), wantResult: "would_reject"},
		{mode: string(core.OrderContractEnforce), wantResult: "rejected"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			const siteID = "site-a"
			store, sched, testURL := startScheduler(t, siteID)
			seedDomain(t, testURL, siteID, "dom-1")
			seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
			seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
			seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
			seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
			seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
			q1mSeedActivation(t, testURL, siteID, "act-q1m-geo-"+tc.mode)
			// 只有首段终点 B 有地图几何；续段终点 C 缺几何。
			q1mSeedNodePose(t, testURL, siteID, "act-q1m-geo-"+tc.mode, "map-lab", "B", 33, 44)

			ledger := newActionLedger()
			robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
			reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
			taskID := seedAssignedTask(t, store, testURL, siteID,
				"EXT-Q1M-GEO-"+tc.mode, "C", "V-1")
			seedRobotIntent(t, testURL, siteID, taskID, "intent-q1m-geo-"+tc.mode, "load-1",
				"robot.load", "", `{"station":"C"}`)

			luaClient := startLuaServer(t, []string{siteID})
			_, _ = runWorker(t, store, sched, core.WorkerConfig{
				SiteID: siteID, Interval: 20 * time.Millisecond,
				ResendAfter: 50 * time.Millisecond, Lua: luaClient, Robot: robot,
				OrderContractMode: core.OrderContractMode(tc.mode),
			})

			// 首段终点 B 有几何：两种模式都必须正常下发（几何缺失不得扩大成“一律不发”）。
			seg1Key := "RO-" + taskID + "-load-1-s1"
			first := q1mWaitOrderKey(t, robot, seg1Key, 5*time.Second)
			if p := first.GetTargetPose(); p.GetXM() != 33 || p.GetYM() != 44 {
				t.Errorf("%s：首段目标位姿必须来自地图几何（33,44），实际 (%v,%v)",
					tc.mode, p.GetXM(), p.GetYM())
			}
			attempt1 := q1mLatestAttempt(t, testURL, siteID, "V-1")

			// 车辆到达 B 并回证：续段需要 C 的几何，缺失必须 fail-closed。
			reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
			q1mReportSucceeded(t, robot, "V-1", attempt1)
			time.Sleep(900 * time.Millisecond)

			robot.mu.Lock()
			last, calls := robot.lastOrder, robot.sendCalls
			robot.mu.Unlock()
			if last != nil && last.GetRobotOrderKey() != seg1Key {
				t.Errorf("%s：续段几何缺失必须拒绝下发，实际下发 %s（nodes=%v）",
					tc.mode, last.GetRobotOrderKey(), orderNodeIDs(last))
			}
			if calls != 1 {
				t.Errorf("%s：续段几何缺失时总外发应为 1（仅首段），实际 %d 次", tc.mode, calls)
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts
				 WHERE site_id=$1 AND device_id='V-1'`, siteID); n != 1 {
				t.Errorf("%s：续段几何缺失不得登记新发送尝试（含旧段重发），实际 %d 条",
					tc.mode, n)
			}
			// 台账：observe 记本应拒绝、enforce 记已拒绝，原因码 POSE_GEOMETRY_UNAVAILABLE。
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id=$1 AND action='order_contract' AND result=$2
				   AND detail->>'reason'='POSE_GEOMETRY_UNAVAILABLE'`,
				siteID, tc.wantResult); n == 0 {
				t.Errorf("%s：续段几何缺失必须登记 %s/POSE_GEOMETRY_UNAVAILABLE 台账，实际 0 条",
					tc.mode, tc.wantResult)
			}
			// 任务保持 RUNNING：等地图重新激活后再续段，不得判失败/成功。
			state, wms := q1mTaskState(t, testURL, siteID, taskID)
			if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
				t.Errorf("%s：续段几何缺失时任务必须保持 RUNNING(5)，实际 %d（wms=%s）",
					tc.mode, state, wms)
			}
		})
	}
}
