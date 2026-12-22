package integration

// AL21-03 交通管制补证（真 PostgreSQL + 真实工作者 + 替身机器人）。
//
// 验收口径（doc/01RCS版本需求规划.md §21.3）：两车争用 capacity=1 的共享窄道，
// 其中一车进入后失联，第二车不得进入且零外发；第一车恢复并到达出口（或设施
// clear）后，第二车获准续行。
//
// 失联建模：V-1 的窄道预约保持 OCCUPIED（进入已发生、无离开证据），资源父行随
// 快照归约为 OCCUPIED 保护；此时 V-2 的路径被保护资源封路，工作者保持等待且
// 不产生任何订单。另用一次真实 CommitFirstSegment 复核核心事务对同一资源返回
// RESOURCE_PROTECTED（若状态仅为容量占满则返回 CAPACITY_CONFLICT，两者均为拒绝）。
// V-1 恢复通过设施 clear 证据 + 任务终态结算释放预约，随后 V-2 由真实 worker
// tick 获准并拿到 A→B 订单。

import (
	"context"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// al21CommitIntent 构造窄道首段提交意图（使用当前快照版本）。
func al21CommitIntent(snap *core.Snapshot, taskID, vehicleID, resourceID,
	conflictGroup, waitPoint string) *core.CommitIntent {
	now := time.Now().UTC()
	return &core.CommitIntent{
		SiteID: "site-a", DomainID: "dom-a", TaskID: taskID,
		ExpectedTaskVersion:      snap.Tasks[taskID].Version,
		VehicleID:                vehicleID,
		ExpectedOwnershipVersion: snap.Vehicles[vehicleID].OwnershipVersion,
		VehicleMode:              1, // AUTOMATIC
		VehicleObservedAt:        now,
		DispatchEpoch:            snap.DispatchEpoch,
		SnapshotID:               snap.SnapshotID,
		Grants: []core.SegmentGrant{{
			ResourceID: resourceID, ConflictGroupID: conflictGroup, WaitPointID: waitPoint,
			WaitPointCapacity: 1, CapacityUnit: 1,
			WindowStart: now, WindowEnd: now.Add(30 * time.Second),
			ExpectedAuthVersion: snap.Resources[resourceID].AuthorizationVersion,
			ExpectedCapacity:    snap.Resources[resourceID].Capacity,
		}},
	}
}

// TestAL2103LostVehicleBlocksSharedNarrowLane 窄道容量 1、前车失联阻止后车，恢复后续行。
func TestAL2103LostVehicleBlocksSharedNarrowLane(t *testing.T) {
	const (
		siteID = "site-a"
		domain = "dom-a"
		resID  = "R-NARROW"
		cgID   = "cg-narrow"
		wpID   = "B"
	)
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, domain)
	// 两车机型不同：V-2 任务只接受 AGV2，避免 V-1 恢复后被误选为候选。
	seedVehicle(t, testURL, siteID, "V-1", domain, "AGV1")
	seedVehicle(t, testURL, siteID, "V-2", domain, "AGV2")
	seedGraphEdge(t, testURL, siteID, "E-NARROW", "A", "B", 30, resID, cgID, wpID, 1)
	seedResourceAuth(t, testURL, siteID, resID, 1, cgID)
	seedActiveActivation(t, testURL, siteID, "act-al21-03")
	seedMapNodePose(t, testURL, siteID, "act-al21-03", "map-lab", "A", 11, 22)
	seedMapNodePose(t, testURL, siteID, "act-al21-03", "map-lab", "B", 33, 44)

	reportAutoVehicle(t, store, siteID, "V-1", "A")
	v1Session, err := store.GetDeviceSession(ctx, siteID, "V-1")
	if err != nil {
		t.Fatalf("读取 V-1 会话失败: %v", err)
	}
	v1Generation := v1Session.GetSessionGeneration()
	v2Ledger := newActionLedger()
	v2Robot := newFakeRobotAdapter(t, store, siteID, "V-2", "conn-v2", false, v2Ledger)
	reportVehiclePose(t, store, siteID, "V-2", v2Robot.generation, "A", "map-lab", 11, 22)

	// V-1：任务仍为可调度等待态但已绑定车辆并持有窄道 OCCUPIED 预约（进入已发生）。
	v1Task := al21SubmitTask(t, store, siteID, "EXT-AL21-03-V1", "B", "AGV1",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3
		 WHERE site_id=$1 AND vehicle_id=$2`, siteID, "V-1", v1Task); err != nil {
		t.Fatalf("绑定 V-1 任务失败: %v", err)
	}
	v1Reservation := seedReservation(t, testURL, siteID, domain, resID, v1Task, "V-1",
		"OCCUPIED", time.Now().UTC().Add(-3*time.Second), wpID)

	v2Task := al21SubmitTask(t, store, siteID, "EXT-AL21-03-V2", "B", "AGV2",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: v2Robot,
	})

	// 失联期间：V-2 等待且零外发（订单/发送尝试/适配器发送均为零）。
	time.Sleep(600 * time.Millisecond)
	v2Robot.mu.Lock()
	v2Sends := v2Robot.sendCalls
	v2Last := v2Robot.lastOrder
	v2Robot.mu.Unlock()
	if v2Sends != 0 || v2Last != nil {
		key := ""
		if v2Last != nil {
			key = v2Last.GetRobotOrderKey()
		}
		t.Fatalf("V-1 失联期间 V-2 不得外发，实际 sends=%d order=%s", v2Sends, key)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
		siteID, v2Task); n != 0 {
		t.Fatalf("V-1 失联期间 V-2 不得登记发送尝试，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2`, siteID, v2Task); n != 0 {
		t.Fatalf("V-1 失联期间 V-2 不得产生订单授权，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2`, siteID, v2Task); n != 0 {
		t.Fatalf("V-1 失联期间 V-2 不得新增窄道预约，实际 %d", n)
	}

	// 调度决策持续等待：真实调度轮同样不得给出放行候选。
	round, err := sched.ScheduleDomain(ctx, siteID, "dom-a", []string{v2Task})
	if err != nil {
		t.Fatalf("V-2 调度失败: %v", err)
	}
	if d := decisionOf(t, round, v2Task); d.Status != "wait" {
		t.Fatalf("窄道被 V-1 保护时 V-2 调度决策应为 wait，实际 status=%s reason=%s",
			d.Status, d.Reason)
	}

	// 核心事务复核：同一窄道对 V-2 必须持续拒绝（保护优先，其次容量）。
	for i := 0; i < 2; i++ {
		snap, serr := store.BuildSnapshot(ctx, siteID, []string{v2Task})
		if serr != nil {
			t.Fatalf("构建 V-2 快照失败: %v", serr)
		}
		_, cerr := store.CommitFirstSegment(ctx, al21CommitIntent(snap, v2Task, "V-2",
			resID, cgID, wpID))
		if cerr == nil {
			t.Fatalf("第 %d 次提交：窄道被 V-1 保护时 V-2 不得获准进入", i+1)
		}
		if !strings.Contains(cerr.Error(), "RESOURCE_PROTECTED") &&
			!strings.Contains(cerr.Error(), "CAPACITY_CONFLICT") {
			t.Fatalf("第 %d 次提交：V-2 拒绝原因应为 RESOURCE_PROTECTED 或 CAPACITY_CONFLICT，实际 %v",
				i+1, cerr)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// V-1 恢复：可信位姿到出口 B + 设施 clear + 版本匹配 → 结算释放预约。
	reportVehiclePose(t, store, siteID, "V-1", v1Generation, "B", "map-lab", 33, 44)
	seedOccupancy(t, testURL, siteID, resID, "clear")
	if err := store.CompleteTaskExecution(ctx, siteID, v1Task, true, "al21-v1-recovered"); err != nil {
		t.Fatalf("V-1 恢复结算失败: %v", err)
	}
	if st := reservationStateOf(t, testURL, v1Reservation); st != "RELEASED" {
		t.Fatalf("V-1 带离开证据恢复后预约应释放，实际 %s", st)
	}

	// V-2 获准续行：真实 worker tick 编单并下发 A→B。
	segKey := "RO-" + v2Task + "-load-1-s1"
	order := waitOrderKey(t, v2Robot, segKey, 5*time.Second)
	nodes := orderNodeIDs(order)
	if len(nodes) != 2 || nodes[0] != "A" || nodes[1] != "B" {
		t.Fatalf("V-2 获准后订单应为 A→B，实际 %v", nodes)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.vehicles WHERE site_id=$1 AND assigned_task_id=$2`,
		siteID, v2Task); n != 1 {
		t.Fatalf("V-2 获准后任务应绑定 1 台车，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		siteID, v2Task); n != 1 {
		t.Fatalf("V-2 获准后应有 1 条窄道预约，实际 %d", n)
	}
}
