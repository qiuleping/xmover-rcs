package integration

// ACC-R03-04 负例（无观测、无离开证据时不得“幽灵释放”）。本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R03-04、23Q0 §3.1（离开证据三要素）与不变量 I02/I03。
// 口径：
//   - 任务成功收敛不等于离开证据：缺设施 clear 观测与位置证明时，占用必须保持
//     OCCUPIED、容量水位不下降、资源父行不得置 RELEASED，并留下可对账的保护原因；
//   - 设施反馈投错资源 ID（错配置/不存在资源）不得影响真实资源，也不得凭空生成
//     幽灵授权行或幽灵 RELEASED 预约；
//   - 对照正例：clear 观测在进入之后且来源/版本可信时必须释放（证明不是一律保护）。

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0304RunningTask 提交单动作任务并置为 RUNNING、绑定车辆（占用结算的前置状态）。
func r0304RunningTask(t *testing.T, store *core.Store, testURL, siteID, extID, vehicleID string) string {
	t.Helper()
	ctx := context.Background()
	rep, err := store.SubmitTask(ctx, siteID, "test", "",
		taskSpec(extID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx, `UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1 AND site_id=$3`,
		taskID, int32(rcsv1.TaskState_TASK_RUNNING), siteID); err != nil {
		t.Fatalf("置任务 RUNNING 失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3 WHERE site_id=$1 AND vehicle_id=$2`,
		siteID, vehicleID, taskID); err != nil {
		t.Fatalf("绑定车辆失败: %v", err)
	}
	return taskID
}

// r0304ProtectionReason 读取预约的保护原因（无值返回空串）。
func r0304ProtectionReason(t *testing.T, testURL, reservationID string) string {
	t.Helper()
	var reason *string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT protection_reason FROM rcs_core.resource_reservations WHERE reservation_id=$1`,
		reservationID).Scan(&reason); err != nil {
		t.Fatalf("读取保护原因失败: %v", err)
	}
	if reason == nil {
		return ""
	}
	return *reason
}

// r0304AuthState 读取资源授权父行状态（不存在返回空串）。
func r0304AuthState(t *testing.T, testURL, siteID, resourceID string) string {
	t.Helper()
	if queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID) == 0 {
		return ""
	}
	var state string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID).Scan(&state); err != nil {
		t.Fatalf("读取资源父行状态失败: %v", err)
	}
	return state
}

// r0304ReportOccupancy 以控制事件上报资源实占（设施反馈入口）。
func r0304ReportOccupancy(t *testing.T, store *core.Store, siteID, deviceID string,
	gen, seq uint64, eventID, resourceID, source string) {
	t.Helper()
	ver := uint64(1)
	if _, err := store.ReportControlEvent(context.Background(), siteID,
		&rcsv1.ReportControlEventRequest{
			Context: devCtx(siteID),
			Session: &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Occupancy{
				Occupancy: &rcsv1.ResourceObservation{
					ResourceId: resourceID, Occupancy: rcsv1.OccupancyState_OCCUPANCY_CLEAR,
					AuthorizationVersion: &ver, SensorOrSourceId: source,
					ObservedAt: timestamppb.Now(),
				},
			},
		}); err != nil {
		t.Fatalf("上报资源实占失败(%s): %v", resourceID, err)
	}
}

// TestQ1ACCR0304NoObservationNoGhostRelease 覆盖无观测保持保护、错资源反馈无副作用与释放正例。
func TestQ1ACCR0304NoObservationNoGhostRelease(t *testing.T) {
	const siteID = "site-a"
	store, _, testURL := startScheduler(t, siteID)
	ctx := context.Background()
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedResourceAuth(t, testURL, siteID, "RZ-1", 1, "cg-rz")
	seedResourceAuth(t, testURL, siteID, "RZ-2", 1, "cg-rz")
	// 父行预置为 RESERVED（有活跃授权时的真实起点），才能验证“无证据结算不得改成 RELEASED”。
	for _, res := range []string{"RZ-1", "RZ-2"} {
		if _, err := pgxMustConn(t, testURL).Exec(ctx,
			`UPDATE rcs_core.resource_authorizations SET state='RESERVED'
			 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, res); err != nil {
			t.Fatalf("预置资源父行状态失败(%s): %v", res, err)
		}
	}

	// ① 无 device_occupancy 观测：终态成功也不得释放（成功 ≠ 离开）。
	taskA := r0304RunningTask(t, store, testURL, siteID, "EXT-R0304-A", "V-1")
	resA := seedReservation(t, testURL, siteID, "dom-1", "RZ-1", taskA, "V-1",
		"OCCUPIED", time.Now().Add(time.Hour), "N1")
	if err := store.CompleteTaskExecution(ctx, siteID, taskA, true, "ACC-R03-04 无观测收敛"); err != nil {
		t.Fatalf("终态收敛返回错误: %v", err)
	}
	if st := reservationStateOf(t, testURL, resA); st != "OCCUPIED" {
		t.Errorf("① 行为错：无任何离开证据时预约必须保持 OCCUPIED，实际 %q", st)
	}
	if n := activeReservationsOn(t, testURL, "RZ-1"); n != 1 {
		t.Errorf("① 行为错：容量水位必须继续保持 1（第二车可被误授权），实际 %d", n)
	}
	if st := r0304AuthState(t, testURL, siteID, "RZ-1"); st != "RESERVED" {
		t.Errorf("① 行为错：无离开证据时资源父行必须保持 RESERVED（不得改成 %q）", st)
	}
	if reason := r0304ProtectionReason(t, testURL, resA); reason != "NO_DEPARTURE_EVIDENCE" {
		t.Errorf("① 证据缺失：保持保护必须记录可对账原因 NO_DEPARTURE_EVIDENCE，实际 %q", reason)
	}

	// ② 错配置资源：设施 clear 反馈投到不存在的资源 ID，不得动真实资源、不得留幽灵行。
	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-r0304", false, ledger)
	taskB := r0304RunningTask(t, store, testURL, siteID, "EXT-R0304-B", "V-1")
	resB := seedReservation(t, testURL, siteID, "dom-1", "RZ-2", taskB, "V-1",
		"OCCUPIED", time.Now().Add(time.Hour), "N1")
	r0304ReportOccupancy(t, store, siteID, "V-1", robot.generation, 1,
		"EV-R0304-GHOST", "RZ-2-GHOST", "sensor-ghost")
	if err := store.CompleteTaskExecution(ctx, siteID, taskB, true, "ACC-R03-04 错资源反馈"); err != nil {
		t.Fatalf("终态收敛返回错误: %v", err)
	}
	if st := reservationStateOf(t, testURL, resB); st != "OCCUPIED" {
		t.Errorf("② 行为错：错资源 ID 的 clear 反馈释放了真实资源 RZ-2（预约状态 %q）", st)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id='RZ-2-GHOST'`, siteID); n != 0 {
		t.Errorf("② 行为错：错资源 ID 产生了幽灵预约行 %d 条", n)
	}
	if st := r0304AuthState(t, testURL, siteID, "RZ-2-GHOST"); st != "" {
		t.Errorf("② 行为错：错资源 ID 产生了幽灵授权父行（state=%q）", st)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND state='RELEASED' AND physical_resource_id='RZ-2-GHOST'`, siteID); n != 0 {
		t.Errorf("② 行为错：错资源 ID 留下 RELEASED 幽灵行 %d 条", n)
	}

	// 正例对照：进入之后的可信 clear 观测构成离开证据，必须释放并降容量。
	seedResourceAuth(t, testURL, siteID, "RZ-3", 1, "cg-rz")
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.resource_authorizations SET state='RESERVED'
		 WHERE site_id=$1 AND physical_resource_id='RZ-3'`, siteID); err != nil {
		t.Fatalf("预置 RZ-3 父行状态失败: %v", err)
	}
	taskC := r0304RunningTask(t, store, testURL, siteID, "EXT-R0304-C", "V-1")
	resC := seedReservation(t, testURL, siteID, "dom-1", "RZ-3", taskC, "V-1",
		"OCCUPIED", time.Now().Add(time.Hour), "N1")
	r0304ReportOccupancy(t, store, siteID, "V-1", robot.generation, 2,
		"EV-R0304-CLEAR", "RZ-3", "sensor-rz3")
	if err := store.CompleteTaskExecution(ctx, siteID, taskC, true, "ACC-R03-04 可信离开证据"); err != nil {
		t.Fatalf("终态收敛返回错误: %v", err)
	}
	if st := reservationStateOf(t, testURL, resC); st != "RELEASED" {
		t.Errorf("正例 释放过严：进入后的可信 clear 应释放预约，实际 %q", st)
	}
	if n := activeReservationsOn(t, testURL, "RZ-3"); n != 0 {
		t.Errorf("正例：释放后容量应归零，实际有效预约 %d", n)
	}
}
