package integration

// AL21-01 任务分配补证（真 PostgreSQL + 直连 Store/Scheduler）。
//
// 验收口径（doc/01RCS版本需求规划.md §21.3）：三车两任务，近车能力不符、远车忙，
// 唯一合法车匹配高优先级任务一次；无法匹配的任务明确等待。
//
// 库存模型说明：rcs_core.tasks 没有 vehicle_id 列，派车唯一权威落库是
// rcs_core.vehicles.assigned_task_id（见 internal/core/commit.go §6「车辆唯一分配」）。
// 本用例按该口径断言“任务→车辆只写一次”，并在重跑一轮后再次核对不产生第二条绑定
// 与第二份首段预约。任务“等待”在库内表现为仍可调度状态（TASK_ACCEPTED）且
// wms_state='wait'，调度决策为 wait 并给出原因（仓库没有独立的 TASK_WAITING 枚举）。

import (
	"context"
	"strings"
	"testing"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// al21TaskSpec 构造带车型约束的任务规格（RequiredMachineType 由受理固化到 program）。
func al21TaskSpec(extID string, priority rcsv1.TaskPriorityClass, station, machineType string) *rcsv1.TaskSpec {
	return &rcsv1.TaskSpec{
		ExternalTaskId: extID,
		PriorityClass:  priority,
		Program: &rcsv1.TaskProgram{
			RequiredMachineType: machineType,
			Actions:             []*rcsv1.TaskAction{al21ActionSpec(station)},
		},
	}
}

// al21ActionSpec 构造单动作（站点点位 = 任务基线终点节点）。
func al21ActionSpec(station string) *rcsv1.TaskAction {
	return &rcsv1.TaskAction{
		Type:                rcsv1.TaskAction_LOAD,
		ExternalStationCode: station,
		Layer:               1,
	}
}

// al21SubmitTask 受理带车型约束的任务并返回 taskID。
func al21SubmitTask(t *testing.T, store *core.Store, siteID, extID, station, machineType string,
	priority rcsv1.TaskPriorityClass) string {
	t.Helper()
	rep, err := store.SubmitTask(context.Background(), siteID, "test", "",
		al21TaskSpec(extID, priority, station, machineType))
	if err != nil {
		t.Fatalf("受理任务 %s 失败: %v", extID, err)
	}
	return rep.GetTask().GetTaskId()
}

// TestAL2101AssignmentUniqueOnceAndExplicitWait 验证三车两任务 + 无候选任务的唯一分配。
func TestAL2101AssignmentUniqueOnceAndExplicitWait(t *testing.T) {
	const siteID = "site-a"
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-a")

	// 近车：机型 agv-near，任务要求 agv → 能力不符，不得入选。
	// 远车：机型 agv，已有在途任务 → 忙，不得入选。
	// 第三车：机型 agv、空闲 → 唯一合法候选。
	seedVehicle(t, testURL, siteID, "V-NEAR", "dom-a", "agv-near")
	seedVehicle(t, testURL, siteID, "V-FAR", "dom-a", "agv")
	seedVehicle(t, testURL, siteID, "V-OK", "dom-a", "agv")
	seedGraphEdge(t, testURL, siteID, "E-NEAR", "N-NEAR", "STA-H", 1, "R-NEAR", "cg-near", "WP-H", 1)
	seedGraphEdge(t, testURL, siteID, "E-FAR", "N-FAR", "STA-H", 1, "R-FAR", "cg-far", "WP-H", 1)
	seedGraphEdge(t, testURL, siteID, "E-OK", "N-OK", "STA-H", 2, "R-OK", "cg-ok", "WP-H", 1)
	for _, r := range []struct{ id, cg string }{
		{"R-NEAR", "cg-near"}, {"R-FAR", "cg-far"}, {"R-OK", "cg-ok"},
	} {
		seedResourceAuth(t, testURL, siteID, r.id, 1, r.cg)
	}
	reportAutoVehicle(t, store, siteID, "V-NEAR", "N-NEAR")
	reportAutoVehicle(t, store, siteID, "V-FAR", "N-FAR")
	reportAutoVehicle(t, store, siteID, "V-OK", "N-OK")

	// 远车在途：绑定一个真实任务行，保证是“已分配车辆”而不仅是空指针。
	busyTask := al21SubmitTask(t, store, siteID, "EXT-AL21-01-BUSY", "STA-H", "agv",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3
		 WHERE site_id=$1 AND vehicle_id=$2`, siteID, "V-FAR", busyTask); err != nil {
		t.Fatalf("绑定远车在途任务失败: %v", err)
	}
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1`,
		busyTask, int32(rcsv1.TaskState_TASK_ASSIGNED)); err != nil {
		t.Fatalf("置在途任务 ASSIGNED 失败: %v", err)
	}

	// 先提交普通与无候选任务，再提交高优先级任务，验证排序不吃提交顺序。
	tNormal := al21SubmitTask(t, store, siteID, "EXT-AL21-01-NORMAL", "STA-H", "agv",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)
	tNoCandidate := al21SubmitTask(t, store, siteID, "EXT-AL21-01-NOCAND", "STA-H", "forklift",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)
	tHigh := al21SubmitTask(t, store, siteID, "EXT-AL21-01-HIGH", "STA-H", "agv",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_HIGH)

	r, err := sched.ScheduleDomain(ctx, siteID, "dom-a", []string{tNormal, tNoCandidate, tHigh})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	high := decisionOf(t, r, tHigh)
	if high.Status != "granted" || high.VehicleID != "V-OK" {
		t.Fatalf("高优先级任务应由唯一合法车 V-OK 承接，实际 status=%s vehicle=%s reason=%s",
			high.Status, high.VehicleID, high.Reason)
	}
	for _, id := range []string{tNormal, tNoCandidate} {
		d := decisionOf(t, r, id)
		if d.Status != "wait" {
			t.Fatalf("任务 %s 无可用候选时应明确等待，实际 status=%s reason=%s", id, d.Status, d.Reason)
		}
		if !strings.Contains(d.Reason, "无可用候选车辆") {
			t.Fatalf("任务 %s 等待原因应明确指向无候选，实际 %q", id, d.Reason)
		}
	}

	// 唯一分配：高优先级任务只绑定一台车，且就是 V-OK。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.vehicles WHERE site_id=$1 AND assigned_task_id=$2`,
		siteID, tHigh); n != 1 {
		t.Fatalf("高优先级任务应恰好绑定 1 台车，实际 %d", n)
	}
	var boundVehicle string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT vehicle_id FROM rcs_core.vehicles WHERE site_id=$1 AND assigned_task_id=$2`,
		siteID, tHigh).Scan(&boundVehicle); err != nil {
		t.Fatalf("读取任务绑定车辆失败: %v", err)
	}
	if boundVehicle != "V-OK" {
		t.Fatalf("任务绑定车辆应为 V-OK，实际 %s", boundVehicle)
	}
	// 首段预约只写一次；近车/远车资源不得被占用。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2`, siteID, tHigh); n != 1 {
		t.Fatalf("高优先级任务应只有 1 条首段预约，实际 %d", n)
	}
	for _, rid := range []string{"R-NEAR", "R-FAR"} {
		if n := activeReservationsOn(t, testURL, rid); n != 0 {
			t.Fatalf("不适格车辆资源 %s 不得产生预约，实际 %d", rid, n)
		}
	}

	// 无候选任务停在可调度等待态（TASK_ACCEPTED + wms wait），且没有任何绑定/预约。
	var state int32
	var wms string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT state, wms_state FROM rcs_core.tasks WHERE task_id=$1`, tNoCandidate).
		Scan(&state, &wms); err != nil {
		t.Fatalf("读取无候选任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_ACCEPTED || wms != "wait" {
		t.Fatalf("无候选任务应停在等待（ACCEPTED/wait），实际 state=%d wms=%s", state, wms)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.vehicles WHERE site_id=$1 AND assigned_task_id=$2`,
		siteID, tNoCandidate); n != 0 {
		t.Fatalf("无候选任务不得绑定车辆，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2`, siteID, tNoCandidate); n != 0 {
		t.Fatalf("无候选任务不得占用资源，实际 %d", n)
	}

	// 重跑一轮：已分配任务跳过，不得产生第二次车辆写入或第二份首段预约。
	r2, err := sched.ScheduleDomain(ctx, siteID, "dom-a", []string{tNormal, tNoCandidate, tHigh})
	if err != nil {
		t.Fatalf("重跑调度失败: %v", err)
	}
	if d := decisionOf(t, r2, tHigh); d.Status != "skip" {
		t.Fatalf("已分配任务重跑应跳过，实际 status=%s reason=%s", d.Status, d.Reason)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.vehicles WHERE site_id=$1 AND assigned_task_id=$2`,
		siteID, tHigh); n != 1 {
		t.Fatalf("重跑后任务→车辆绑定必须仍只有 1 条，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2`, siteID, tHigh); n != 1 {
		t.Fatalf("重跑后首段预约必须仍只有 1 条，实际 %d", n)
	}
}
