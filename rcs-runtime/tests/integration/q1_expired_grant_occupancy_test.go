package integration

// 超窗回收的安全边界（Q1 验收确认 1）：`releaseExpiredGrants` 释放的是本任务的
// 预约窗口，不是物理占用证据。车辆实际在资源上（资源父行 OCCUPIED）时，超窗预约
// 被释放并重建后，另一台车申请同一资源必须拿到 RESOURCE_PROTECTED；若保护其实
// 依赖预约行本身，这条用例会红——那是实现缺陷，不放宽断言。

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
)

// TestQ1ExpiredGrantDoesNotReleaseOccupiedResource 超窗回收不得放行实占资源。
func TestQ1ExpiredGrantDoesNotReleaseOccupiedResource(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedVehicle(t, testURL, siteID, "V-2", "dom-1", "AGV")
	// A→B 是唯一授权段（目标 C 无出边：走已授权前缀），资源 R-AB 容量 1。
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedActiveActivation(t, testURL, siteID, "act-exp-1")
	q1mSeedNodePose(t, testURL, siteID, "act-exp-1", "map-lab", "B", 33, 44)

	// 车辆实际在资源上：资源父行 OCCUPIED（现场占用证据，不来自预约行）。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='OCCUPIED'
		 WHERE site_id=$1 AND physical_resource_id='R-AB'`, siteID); err != nil {
		t.Fatalf("置资源实占失败: %v", err)
	}

	task1 := seedAssignedTask(t, store, testURL, siteID, "T-EXP-1", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, task1, "intent-exp-1", "load-1",
		"robot.load", "R-AB", `{"station":"C"}`)
	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)

	// 本任务入场前超窗的预约：上一轮授权已过期且没有离开证据。
	ctx := context.Background()
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
		  state, authorization_version)
		 VALUES ('res-exp-1',$1,'dom-1','R-AB','cg-ab',$2,'V-1',1,
		         now() - interval '10 minutes', now() - interval '5 minutes', 'B',
		         'ENTER_GRANTED', 1)`, siteID, task1); err != nil {
		t.Fatalf("插入超窗预约失败: %v", err)
	}

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	// 等回收发生（worker 首次申请续段授权时先回收本任务超窗预约）。
	deadline := time.Now().Add(5 * time.Second)
	var expiredState string
	for time.Now().Before(deadline) {
		if err := pgxMustConn(t, testURL).QueryRow(ctx,
			`SELECT state FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-exp-1'`).Scan(&expiredState); err != nil {
			t.Fatalf("读取超窗预约状态失败: %v", err)
		}
		if expiredState == "RELEASED" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if expiredState != "RELEASED" {
		t.Fatalf("超窗预约应被回收为 RELEASED，实际 %q", expiredState)
	}

	// 回收后父行仍是 OCCUPIED（物理占用证据不得被预约回收抹掉）。
	var authState string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT state FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id='R-AB'`, siteID).Scan(&authState); err != nil {
		t.Fatalf("读取资源父行失败: %v", err)
	}
	if authState != "OCCUPIED" {
		t.Fatalf("超窗回收不得改写物理占用状态，期望 OCCUPIED，实际 %q", authState)
	}
	// 本任务没有借回收窗口重建出可用预约（实占不放行）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id='R-AB' AND task_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND window_end > now()`, siteID, task1); n != 0 {
		t.Fatalf("资源实占时本任务不得重建有效预约，实际 %d 条", n)
	}
	// 本任务也未编出段行（授权失败即保持 RUNNING，不外发）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization WHERE task_id=$1`, task1); n != 0 {
		t.Fatalf("授权失败不得落订单证据行，实际 %d 条", n)
	}

	// 另一台车申请同一资源：必须被资源父行的实占状态挡住。
	task2 := seedAssignedTask(t, store, testURL, siteID, "T-EXP-2", "C", "V-2")
	_, err := store.CommitContinuationSegment(ctx, &core.ContinuationGrantInput{
		SiteID: siteID, TaskID: task2, VehicleID: "V-2",
		EdgeID: "E-A-B", ResourceID: "R-AB", WaitPointID: "B", WaitCapacity: 1,
	})
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "RESOURCE_PROTECTED") {
		t.Fatalf("实占资源对其他车辆必须 RESOURCE_PROTECTED，实际 %v", err)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations WHERE task_id=$1`, task2); n != 0 {
		t.Fatalf("被保护拒绝后不得留下预约行，实际 %d 条", n)
	}
}
