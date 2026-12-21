package integration

// 对应行为（Q1 封路口径，SEGMENT_UNAVAILABLE 不再回退“已授权前缀”）：
// 不可通行（保护资源实占/未知即封路）时，续段规划返回 Blocked，工作者必须保持
// RUNNING 等待：**零外发**——不得把已授权前缀再编一段下发，也不得换键重派续段。
// 只有“真正图上不可达”（不封路也不可达、NoRoute 且 !Blocked）才允许编前缀段。
//
// 已有用例 TestQ1ContinuationBlockedKeepsWaiting 断言了“不产生 -s2 段行、任务保持
// RUNNING”，但没有断言外发次数/发送尝试不增长（旧实现若把前缀段按同键重发即可漏过），
// 本用例补齐“封路 = 零外发”的这一环，并同时覆盖首段即封路的情形。

import (
	"context"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1NegBlockedSegmentNoPrefixDispatch 封路时零外发、不回退前缀段。
func TestQ1NegBlockedSegmentNoPrefixDispatch(t *testing.T) {
	const siteID = "site-a"

	// 种子：A→B、B→C 两跳，目标 C；B→C 的资源 R-BC 由本用例按需封路。
	seedBlockedSite := func(t *testing.T, extTaskID, activationID string) (
		*core.Store, *core.Scheduler, string, *fakeRobotAdapter, string) {
		t.Helper()
		store, sched, testURL := startScheduler(t, siteID)
		seedDomain(t, testURL, siteID, "dom-1")
		seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
		seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
		seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
		seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
		seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
		seedActiveActivation(t, testURL, siteID, activationID)
		seedMapNodePose(t, testURL, siteID, activationID, "map-lab", "B", 33, 44)
		seedMapNodePose(t, testURL, siteID, activationID, "map-lab", "C", 55, 66)

		ledger := newActionLedger()
		robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
		reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
		taskID := seedAssignedTask(t, store, testURL, siteID, extTaskID, "C", "V-1")
		seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extTaskID, "load-1",
			"robot.load", "", `{"station":"C"}`)
		return store, sched, testURL, robot, taskID
	}

	// 子例 1：续段封路——首段已下发后 B→C 被封，到段末回证也不得外发任何新订单。
	t.Run("续段封路零外发", func(t *testing.T) {
		store, sched, testURL, robot, taskID := seedBlockedSite(t, "EXT-Q1-NEG-BLOCKED-CONT", "act-blocked-cont")
		luaClient := startLuaServer(t, []string{siteID})
		runWorker(t, store, sched, core.WorkerConfig{
			SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
			Lua: luaClient, Robot: robot,
		})
		seg1Key := "RO-" + taskID + "-load-1-s1"
		waitOrderKey(t, robot, seg1Key, 5*time.Second)

		// 封路：续段资源 R-BC 被实占（03 §3.3：保护资源所在边封路）。
		if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
			`UPDATE rcs_core.resource_authorizations SET state='OCCUPIED'
			 WHERE site_id=$1 AND physical_resource_id='R-BC'`, siteID); err != nil {
			t.Fatalf("封路失败: %v", err)
		}
		reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
		robot.mu.Lock()
		baseSends := robot.sendCalls
		cmdID, ref := robot.lastCommandID, robot.lastProtocolRef
		robot.mu.Unlock()
		baseAttempts := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID)
		// 回证首段执行成功：段末证据齐备，唯一挡住续段的就是封路。
		if err := robot.report(context.Background(), cmdID, ref); err != nil {
			t.Fatalf("回证首段失败: %v", err)
		}
		time.Sleep(900 * time.Millisecond)

		robot.mu.Lock()
		lastKey := ""
		if robot.lastOrder != nil {
			lastKey = robot.lastOrder.GetRobotOrderKey()
		}
		sends := robot.sendCalls
		robot.mu.Unlock()
		if sends != baseSends {
			t.Errorf("封路时不得外发任何订单：外发次数应保持 %d，实际 %d（最近订单 %s）",
				baseSends, sends, lastKey)
		}
		if lastKey != seg1Key {
			t.Errorf("封路时不得退化下发前缀段/换键续段：最近订单应为首段 %s，实际 %s", seg1Key, lastKey)
		}
		if strings.HasSuffix(lastKey, "-s2") {
			t.Errorf("封路时不得下发续段订单，实际 %s", lastKey)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != baseAttempts {
			t.Errorf("封路时不得新增发送尝试：应保持 %d 条，实际 %d 条", baseAttempts, n)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization
			 WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != 1 {
			t.Errorf("封路时只应有首段段行，实际 %d 条", n)
		}
		if state, wms := q1mTaskState(t, testURL, siteID, taskID); rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
			t.Errorf("封路等待期间任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
		}
	})

	// 子例 2：首段即封路——B→C 在首单编译前就被封，既不得编 B→C，也不得退化成
	// 前缀段 A→B 下发（必须整体等待，零外发）。
	t.Run("首段封路零外发", func(t *testing.T) {
		store, sched, testURL, robot, taskID := seedBlockedSite(t, "EXT-Q1-NEG-BLOCKED-FIRST", "act-blocked-first")
		if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
			`UPDATE rcs_core.resource_authorizations SET state='OCCUPIED'
			 WHERE site_id=$1 AND physical_resource_id='R-BC'`, siteID); err != nil {
			t.Fatalf("封路失败: %v", err)
		}
		order, attempts := runOrderWorker(t, store, sched, robot, testURL, siteID, 900*time.Millisecond)
		if order != nil {
			t.Errorf("封路时不得下发订单（含前缀段），实际下发 %s nodes=%v",
				order.GetRobotOrderKey(), orderNodeIDs(order))
		}
		robot.mu.Lock()
		sends := robot.sendCalls
		robot.mu.Unlock()
		if sends != 0 {
			t.Errorf("封路时适配器发送次数必须为 0，实际 %d", sends)
		}
		if attempts != 0 {
			t.Errorf("封路时不得登记发送尝试，实际 %d 条", attempts)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization
			 WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != 0 {
			t.Errorf("封路时不得登记段授权证据，实际 %d 条", n)
		}
		if state, wms := q1mTaskState(t, testURL, siteID, taskID); rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
			t.Errorf("封路等待期间任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
		}
	})
}
