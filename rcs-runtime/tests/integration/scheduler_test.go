package integration

// D14 调度、交通与跨域集成测试（真 PG）：内存快照、分域增量调度、基线选车/路径、
// 首段交通管制与共享资源仲裁、跨域交接与死锁恢复、提交入口按冲突键排队限流。
// 覆盖：跨域电梯争用、等待点容量、占用超窗、换域掉线、等待态互锁、跨版本物理
// 资源与独立域并行推进（03统一资源交通与地图.md、13算法插件化设计与实现逻辑.md）。

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// seedReservationCounter 生成确定性递增的预约 ID（兼容无 gen_random_uuid 的旧库）。
var seedReservationCounter int64

// startScheduler 建临时库、跑全部迁移并返回存储与调度引擎。
// RCS_TEST_WAITGRAPH_CARGO_MODE 可把整套用例切到 observe/enforce（用于对照回归，
// 未设置或 off 时行为与 V1.1 完全一致）。
func startScheduler(t *testing.T, siteID string) (*core.Store, *core.Scheduler, string) {
	t.Helper()
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	if mode := strings.TrimSpace(os.Getenv("RCS_TEST_WAITGRAPH_CARGO_MODE")); mode != "" {
		store.ConfigureWaitGraphCargo(core.WaitGraphCargoMode(mode))
	}
	return store, core.NewScheduler(store, 2), testURL
}

// ---------- 种子辅助 ----------

func seedDomain(t *testing.T, testURL, siteID, domainID string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state)
		 VALUES ($1,$2,'active') ON CONFLICT (domain_id) DO NOTHING`,
		domainID, siteID); err != nil {
		t.Fatalf("插入调度域失败: %v", err)
	}
}

func seedVehicle(t *testing.T, testURL, siteID, vehicleID, domainID, machineType string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, machine_type)
		 VALUES ($1,$2,$3,$4)
		 ON CONFLICT (vehicle_id) DO UPDATE
		 SET current_domain_id=$3, machine_type=$4`,
		vehicleID, siteID, domainID, machineType); err != nil {
		t.Fatalf("插入车辆失败: %v", err)
	}
}

func seedGraphEdge(t *testing.T, testURL, siteID, edgeID, start, end string, costSec float64,
	resourceID, conflictGroup, waitPoint string, waitCap int32) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.scheduling_graph
		 (site_id, graph_version, edge_id, start_node, end_node, cost_seconds,
		  resource_id, conflict_group_id, wait_point_id, wait_capacity)
		 VALUES ($1,'v1',$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT (site_id, graph_version, edge_id) DO NOTHING`,
		siteID, edgeID, start, end, costSec, resourceID, conflictGroup, waitPoint, waitCap); err != nil {
		t.Fatalf("插入调度图边失败: %v", err)
	}
}

func seedResourceAuth(t *testing.T, testURL, siteID, resourceID string, capacity int, conflictGroup string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.resource_authorizations
		 (site_id, physical_resource_id, authorization_version, state, capacity_unit, conflict_group_id)
		 VALUES ($1,$2,1,'RELEASED',$3,$4)
		 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
		 SET capacity_unit=$3, conflict_group_id=$4, state='RELEASED'`,
		siteID, resourceID, capacity, conflictGroup); err != nil {
		t.Fatalf("插入资源父行失败: %v", err)
	}
}

// seedActiveActivation 登记站点生效激活指针：订单几何只从“当前激活版本”的节点
// 位姿投影读取（0026 map_node_poses）。
func seedActiveActivation(t *testing.T, testURL, siteID, activationID string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
		 VALUES ($1,$2,'rel-1')
		 ON CONFLICT (site_id) DO UPDATE
		 SET activation_id=$2, release_id='rel-1', updated_at=now()`,
		siteID, activationID); err != nil {
		t.Fatalf("插入生效激活指针失败: %v", err)
	}
}

// seedMapNodePose 投影节点真实几何（D+A：订单 targetPose 不再用车辆位姿占位）。
func seedMapNodePose(t *testing.T, testURL, siteID, activationID, mapID, nodeID string,
	x, y float64) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.map_node_poses
		 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, heading_rad)
		 VALUES ($1,$2,$3,$4,$4,$5,$6,0)
		 ON CONFLICT (site_id, activation_id, map_id, node_id) DO UPDATE
		 SET map_id=$3, x_m=$5, y_m=$6`,
		siteID, activationID, mapID, nodeID, x, y); err != nil {
		t.Fatalf("插入节点位姿投影失败: %v", err)
	}
}

// seedReservation 插入预约并返回 reservation_id。
//
// R03：已进入态（ENTER_GRANTED/OCCUPIED/UNKNOWN）必须同时给 entered_at（进入时间），
// 离开证据只与 entered_at 比较；RESERVED 从未进入，entered_at 保持 NULL。
func seedReservation(t *testing.T, testURL, siteID, domainID, resourceID, taskID, vehicleID,
	state string, windowEnd time.Time, waitPoint string) string {
	t.Helper()
	seedReservationCounter++
	reservationID := fmt.Sprintf("res-%d-%d", time.Now().UnixNano(), seedReservationCounter)
	conn := pgxMustConn(t, testURL)
	var enteredAt *time.Time
	if state != "RESERVED" {
		at := time.Now().Add(-time.Minute)
		enteredAt = &at
	}
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id, state,
		  entered_at)
		 VALUES ($1,$2,$3,$4,'cg',$5,$6,1,now(),$7,$8,$9,$10)`,
		reservationID, siteID, domainID, resourceID, taskID, vehicleID, windowEnd, waitPoint,
		state, enteredAt); err != nil {
		t.Fatalf("插入预约失败: %v", err)
	}
	return reservationID
}

func seedOccupancy(t *testing.T, testURL, siteID, resourceID, occupancy string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	// R03：来源必须可识别，观测只认 sensor_or_source_id（不再回退 device_id）。
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.device_occupancy
		 (site_id, physical_resource_id, device_id, sensor_or_source_id, occupancy,
		  authorization_version, observed_at)
		 VALUES ($1,$2,'sensor','sensor',$3,1,now())
		 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
		 SET occupancy=$3, sensor_or_source_id='sensor', observed_at=now()`,
		siteID, resourceID, occupancy); err != nil {
		t.Fatalf("插入实占失败: %v", err)
	}
}

// reportAutoVehicle 会话登记并上报自动模式设备状态（位置节点，最新观测）。
func reportAutoVehicle(t *testing.T, store *core.Store, siteID, vehicleID, node string) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.StartDeviceSession(ctx, siteID, nil, vehicleID, "conn-"+vehicleID, "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	if _, err := store.ReportDeviceState(ctx, siteID, &rcsv1.ReportDeviceStateRequest{
		Context: devCtx(siteID),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: vehicleID, SessionGeneration: 1},
			SnapshotSeq: 1, ObservedAt: timestamppb.Now(),
			Mode: rcsv1.DeviceSnapshot_AUTOMATIC,
			Pose: &rcsv1.Pose{FrameId: node},
		},
	}); err != nil {
		t.Fatalf("设备状态上报失败: %v", err)
	}
}

// submitTaskAt 受理任务（终点节点 = 首动作站点码）并返回 taskID。
func submitTaskAt(t *testing.T, store *core.Store, siteID, extID, station string) string {
	t.Helper()
	ctx := context.Background()
	rep, err := store.SubmitTask(ctx, siteID, "test", "",
		taskSpec(extID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, station)))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	return rep.GetTask().GetTaskId()
}

// ---------- 查询辅助 ----------

func activeReservationsOn(t *testing.T, testURL, resourceID string) int {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var n int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE physical_resource_id=$1 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`, resourceID).Scan(&n); err != nil {
		t.Fatalf("查询预约失败: %v", err)
	}
	return n
}

func reservationStateOf(t *testing.T, testURL, reservationID string) string {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var st string
	if err := conn.QueryRow(context.Background(),
		`SELECT state FROM rcs_core.resource_reservations WHERE reservation_id=$1`, reservationID).
		Scan(&st); err != nil {
		t.Fatalf("查询预约状态失败: %v", err)
	}
	return st
}

func decisionOf(t *testing.T, dr *core.DomainResult, taskID string) *core.TaskDecision {
	t.Helper()
	for _, d := range dr.Tasks {
		if d.TaskID == taskID {
			return d
		}
	}
	t.Fatalf("域结果缺少任务 %s", taskID)
	return nil
}

// ---------- 验收用例 ----------

// TestCrossDomainElevatorContention 跨域电梯争用：容量 1 的共享电梯按 resourceId
// 统一仲裁，并发提交只保留一份有效授权（A03、A13）。
func TestCrossDomainElevatorContention(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-b", "agv")
	// 两域各自到站路径都经过同一电梯（共享物理资源，容量 1）。
	seedGraphEdge(t, testURL, "site-a", "E-A1", "N-A", "N-MID", 30, "lift-1", "cg-lift", "WP-lift", 1)
	seedGraphEdge(t, testURL, "site-a", "E-A2", "N-MID", "STA-A", 5, "road-A2", "cg-a2", "WP-A2", 1)
	seedGraphEdge(t, testURL, "site-a", "E-B1", "N-B", "N-MID2", 30, "lift-1", "cg-lift", "WP-lift", 1)
	seedGraphEdge(t, testURL, "site-a", "E-B2", "N-MID2", "STA-B", 5, "road-B2", "cg-b2", "WP-B2", 1)
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "cg-lift")
	seedResourceAuth(t, testURL, "site-a", "road-A2", 1, "cg-a2")
	seedResourceAuth(t, testURL, "site-a", "road-B2", 1, "cg-b2")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-B", "N-B")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA-A")
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA-B")

	var ra, rb *core.DomainResult
	var e1, e2 error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); ra, e1 = sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1}) }()
	go func() { defer wg.Done(); rb, e2 = sched.ScheduleDomain(ctx, "site-a", "dom-b", []string{t2}) }()
	wg.Wait()
	if e1 != nil || e2 != nil {
		t.Fatalf("调度失败: %v %v", e1, e2)
	}
	granted := 0
	loser := ""
	for _, d := range append(ra.Tasks, rb.Tasks...) {
		if d.Status == "granted" {
			granted++
		} else {
			loser = d.Status + " " + d.Reason
		}
	}
	if granted != 1 {
		t.Fatalf("电梯争用应恰好 1 辆放行，实际 %d（未放行: %s）", granted, loser)
	}
	if n := activeReservationsOn(t, testURL, "lift-1"); n != 1 {
		t.Fatalf("电梯活跃预约 %d，期望 1（同一通道最多一份有效授权）", n)
	}
}

// TestWaitPointCapacity 等待点容量：段末等待点已满时第二辆在合法位置等待，
// 路段本身仍有容量（放行需容量 + 合法段末等待点）。
func TestWaitPointCapacity(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-A2", "dom-a", "agv")
	// 路段容量 2 但段末等待点容量 1。
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "N-W", 30, "road-1", "cg-1", "WP-A", 1)
	seedGraphEdge(t, testURL, "site-a", "E2", "N-W", "STA", 5, "road-2", "cg-2", "WP-B", 1)
	seedResourceAuth(t, testURL, "site-a", "road-1", 2, "cg-1")
	seedResourceAuth(t, testURL, "site-a", "road-2", 1, "cg-2")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-A2", "N-A")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA")
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA")

	r1, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil || decisionOf(t, r1, t1).Status != "granted" {
		t.Fatalf("第一辆应放行: %v %+v", err, r1.Tasks[0])
	}
	r2, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t2})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d2 := decisionOf(t, r2, t2)
	if d2.Status != "wait" || !strings.Contains(d2.Reason, "等待点") {
		t.Fatalf("第二辆应在等待点等待: %s %s", d2.Status, d2.Reason)
	}
	if n := activeReservationsOn(t, testURL, "road-1"); n != 1 {
		t.Fatalf("路段活跃预约 %d，期望 1（等待点满不放行）", n)
	}
}

// TestOccupancyOverWindow 占用超窗：已授权/实占超窗保持保护；未放行预约超窗
// 可撤销并重算（晚到超窗重算未放行区间，保留已发放许可与实占保护）。
func TestOccupancyOverWindow(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")

	// 场景 A：ENTER_GRANTED 超窗 + 实占 → 容量保护持续，第二辆等待。
	seedVehicle(t, testURL, "site-a", "V-A1", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A1", "STA-A1", 30, "lift-1", "cg-l", "WP-L1", 1)
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "cg-l")
	seedReservation(t, testURL, "site-a", "dom-a", "lift-1", "T-H1", "V-H1",
		"ENTER_GRANTED", time.Now().UTC().Add(-5*time.Minute), "WP-L1")
	seedOccupancy(t, testURL, "site-a", "lift-1", "occupied")
	reportAutoVehicle(t, store, "site-a", "V-A1", "N-A1")
	tA := submitTaskAt(t, store, "site-a", "T-A", "STA-A1")
	rA, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{tA})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	dA := decisionOf(t, rA, tA)
	if dA.Status != "wait" {
		t.Fatalf("超窗实占应保持保护（第二辆等待）: %s %s", dA.Status, dA.Reason)
	}
	if n := activeReservationsOn(t, testURL, "lift-1"); n != 1 {
		t.Fatalf("已授权实占应持续保留容量: %d", n)
	}

	// 场景 B：未放行（RESERVED）超窗可撤销，撤销后重算放行。
	seedVehicle(t, testURL, "site-a", "V-A2", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E2", "N-A2", "STA-A2", 30, "road-X", "cg-x", "WP-X", 1)
	seedResourceAuth(t, testURL, "site-a", "road-X", 1, "cg-x")
	seedReservation(t, testURL, "site-a", "dom-a", "road-X", "T-H2", "V-H2",
		"RESERVED", time.Now().UTC().Add(-5*time.Minute), "WP-X")
	reportAutoVehicle(t, store, "site-a", "V-A2", "N-A2")
	tB := submitTaskAt(t, store, "site-a", "T-B", "STA-A2")
	revoked, err := store.RevokeExpiredReservations(ctx, "site-a")
	if err != nil || revoked != 1 {
		t.Fatalf("超窗预约应撤销 1 条: %v %d", err, revoked)
	}
	rB, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{tB})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	dB := decisionOf(t, rB, tB)
	if dB.Status != "granted" {
		t.Fatalf("撤销后应可重算放行: %s %s", dB.Status, dB.Reason)
	}
}

// TestDomainLossHandoffReconcile 换域掉线：交接进入 RECONCILING 冻结双方新动作，
// handoffId 幂等恢复（A13）。
func TestDomainLossHandoffReconcile(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "cg-l")
	seedResourceAuth(t, testURL, "site-a", "L-B", 1, "cg-lb")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA-B")
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$1 WHERE vehicle_id='V-A'`, t1); err != nil {
		t.Fatalf("绑定任务失败: %v", err)
	}
	hoIn := &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-1", TaskID: t1, VehicleID: "V-A",
		SourceDomainID: "dom-a", TargetDomainID: "dom-b",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-B",
	}

	// 准备交接：原子预留连接与落点，源域保有推进权。
	hv, err := store.PrepareHandoff(ctx, hoIn)
	if err != nil || hv.State != "PREPARED" {
		t.Fatalf("准备交接失败: %v %+v", err, hv)
	}
	// 换域掉线：失联 → RECONCILING 冻结双方动作。
	hr, err := store.ReconcileHandoff(ctx, "site-a", "HO-1", "车辆失联")
	if err != nil || hr.State != "RECONCILING" {
		t.Fatalf("失联交接应置 RECONCILING: %v %+v", err, hr)
	}

	// 源域调度新任务：车辆在途冻结，无可用候选。
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA-A")
	r2, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t2})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d2 := decisionOf(t, r2, t2)
	if d2.Status != "wait" || !strings.Contains(d2.Reason, "候选") {
		t.Fatalf("冻结车辆不应参与新分配: %s %s", d2.Status, d2.Reason)
	}

	// 提交入口复核：RECONCILING 冻结提交（VEHICLE_IN_TRANSFER）。
	// 用交接任务本身提交（车辆归属匹配），复核层应命中交接冻结。
	now := time.Now().UTC()
	_, err = store.CommitFirstSegment(ctx, &core.CommitIntent{
		SiteID: "site-a", DomainID: "dom-a", TaskID: t1, ExpectedTaskVersion: 1,
		VehicleID: "V-A", ExpectedOwnershipVersion: 0,
		VehicleMode: int32(rcsv1.DeviceSnapshot_AUTOMATIC), VehicleObservedAt: now,
		DispatchEpoch: 0,
		Grants: []core.SegmentGrant{{
			ResourceID: "road-c", ConflictGroupID: "cg-c", WaitPointID: "WP-C",
			WaitPointCapacity: 1, CapacityUnit: 1,
			WindowStart: now, WindowEnd: now.Add(30 * time.Second),
			ExpectedAuthVersion: 0, ExpectedCapacity: 1,
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "VEHICLE_IN_TRANSFER") {
		t.Fatalf("换域掉线应冻结提交: %v", err)
	}

	// handoffId 幂等恢复：同参重试返回当前状态。
	hv2, err := store.PrepareHandoff(ctx, hoIn)
	if err != nil || hv2.State != "RECONCILING" {
		t.Fatalf("同 handoffId 恢复应返回当前状态: %v %+v", err, hv2)
	}
}

// TestWaitDeadlock 等待态互锁：等待图闭环检测后撤销未放行预约，独立域继续推进。
func TestWaitDeadlock(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedDomain(t, testURL, "site-a", "dom-c")
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-B")
	seedResourceAuth(t, testURL, "site-a", "road-C", 1, "cg-C")
	// 持有者互持对方资源（holder-A 持 road-A，holder-B 持 road-B）。
	ra := seedReservation(t, testURL, "site-a", "dom-a", "road-A", "holder-A", "V-HA",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-A")
	rb := seedReservation(t, testURL, "site-a", "dom-b", "road-B", "holder-B", "V-HB",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-B")
	// 等待图闭环：A 等 B 的资源、B 等 A 的资源。
	if err := store.RecordWaitEdge(ctx, "site-a", "dom-a", "holder-A", "V-HA",
		"road-B", "holder-B", "V-HB", "capacity"); err != nil {
		t.Fatalf("记录等待边失败: %v", err)
	}
	if err := store.RecordWaitEdge(ctx, "site-a", "dom-b", "holder-B", "V-HB",
		"road-A", "holder-A", "V-HA", "capacity"); err != nil {
		t.Fatalf("记录等待边失败: %v", err)
	}

	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-b", "agv")
	seedVehicle(t, testURL, "site-a", "V-C", "dom-c", "agv")
	seedGraphEdge(t, testURL, "site-a", "E-A", "N-A", "STA-1", 30, "road-B", "cg-B", "WP-B", 1)
	seedGraphEdge(t, testURL, "site-a", "E-B", "N-B", "STA-2", 30, "road-A", "cg-A", "WP-A", 1)
	seedGraphEdge(t, testURL, "site-a", "E-C", "N-C", "STA-C", 30, "road-C", "cg-C", "WP-C", 1)
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-B", "N-B")
	reportAutoVehicle(t, store, "site-a", "V-C", "N-C")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA-1")
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA-2")
	t3 := submitTaskAt(t, store, "site-a", "T3", "STA-C")

	// 独立域继续：C 使用独立资源正常放行（闭环存在时不阻塞独立冲突组）。
	r3, err := sched.ScheduleDomain(ctx, "site-a", "dom-c", []string{t3})
	if err != nil || decisionOf(t, r3, t3).Status != "granted" {
		t.Fatalf("独立域应放行: %v %+v", err, r3.Tasks[0])
	}
	// 两域撞资源：T1 需 road-B、T2 需 road-A → 均等待并记录等待边。
	r1, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil || decisionOf(t, r1, t1).Status != "wait" {
		t.Fatalf("T1 应等待: %v %+v", err, r1.Tasks[0])
	}
	r2, err := sched.ScheduleDomain(ctx, "site-a", "dom-b", []string{t2})
	if err != nil || decisionOf(t, r2, t2).Status != "wait" {
		t.Fatalf("T2 应等待: %v %+v", err, r2.Tasks[0])
	}

	// 死锁检测：闭环先撤未放行预约，独立资源预约保持。
	dr, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁检测失败: %v", err)
	}
	if len(dr.Cycles) == 0 {
		t.Fatalf("应检测到等待闭环: %+v", dr)
	}
	if reservationStateOf(t, testURL, ra) != "RELEASED" || reservationStateOf(t, testURL, rb) != "RELEASED" {
		t.Fatalf("闭环未放行预约应被撤销: %s %s",
			reservationStateOf(t, testURL, ra), reservationStateOf(t, testURL, rb))
	}
	if n := activeReservationsOn(t, testURL, "road-C"); n != 1 {
		t.Fatalf("独立域预约应保持: %d", n)
	}
}

// TestStaleSnapshotVersionConflict 跨版本物理资源：旧快照提交版本冲突拒绝，
// 重建快照后重算成功（版本/容量竞争丢弃旧候选）。
func TestStaleSnapshotVersionConflict(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA", 30, "road-1", "cg-1", "WP-1", 1)
	seedResourceAuth(t, testURL, "site-a", "road-1", 1, "cg-1")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA")

	snap, err := store.BuildSnapshot(ctx, "site-a", []string{t1})
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	taskVer := snap.Tasks[t1].Version
	authVer := snap.Resources["road-1"].AuthorizationVersion
	now := time.Now().UTC()
	mkIntent := func(expTaskVer, expAuthVer uint64) *core.CommitIntent {
		return &core.CommitIntent{
			SiteID: "site-a", DomainID: "dom-a", TaskID: t1,
			ExpectedTaskVersion: expTaskVer, VehicleID: "V-A", ExpectedOwnershipVersion: 0,
			VehicleMode: int32(rcsv1.DeviceSnapshot_AUTOMATIC), VehicleObservedAt: now,
			DispatchEpoch: snap.DispatchEpoch, SnapshotID: snap.SnapshotID,
			Grants: []core.SegmentGrant{{
				ResourceID: "road-1", ConflictGroupID: "cg-1", WaitPointID: "WP-1",
				WaitPointCapacity: 1, CapacityUnit: 1,
				WindowStart: now, WindowEnd: now.Add(30 * time.Second),
				ExpectedAuthVersion: expAuthVer, ExpectedCapacity: 1,
			}},
		}
	}
	conn := pgxMustConn(t, testURL)

	// 资源授权版本被其他域推进 → 旧快照提交版本冲突。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.resource_authorizations SET authorization_version=authorization_version+1
		 WHERE site_id='site-a' AND physical_resource_id='road-1'`); err != nil {
		t.Fatalf("推进资源版本失败: %v", err)
	}
	if _, err := store.CommitFirstSegment(ctx, mkIntent(taskVer, authVer)); err == nil ||
		!strings.Contains(err.Error(), "VERSION_CONFLICT") {
		t.Fatalf("旧快照资源提交应版本冲突: %v", err)
	}
	// 任务版本推进同样使旧候选失效。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET task_version=task_version+1 WHERE task_id=$1`, t1); err != nil {
		t.Fatalf("推进任务版本失败: %v", err)
	}
	if _, err := store.CommitFirstSegment(ctx, mkIntent(taskVer, authVer)); err == nil ||
		!strings.Contains(err.Error(), "VERSION_CONFLICT") {
		t.Fatalf("旧任务版本提交应版本冲突: %v", err)
	}
	// 重建快照后按最新版本重算并放行。
	r, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	if d := decisionOf(t, r, t1); d.Status != "granted" {
		t.Fatalf("新快照应放行: %s %s", d.Status, d.Reason)
	}
}

// TestIndependentDomainsProgress 有争用的域保持资源保护，独立域并行推进；冻结域
// 暂停新放行，独立域不受影响。
func TestIndependentDomainsProgress(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-b", "agv")
	seedGraphEdge(t, testURL, "site-a", "E-A", "N-A", "STA-A", 30, "lift-1", "cg-l", "WP-L", 1)
	seedGraphEdge(t, testURL, "site-a", "E-B", "N-B", "STA-B", 30, "road-B", "cg-b", "WP-B", 1)
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "cg-l")
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-b")
	// dom-a 争用的电梯已有授权保护，dom-b 使用独立资源。
	seedReservation(t, testURL, "site-a", "dom-a", "lift-1", "holder-C", "V-HC",
		"ENTER_GRANTED", time.Now().UTC().Add(-5*time.Minute), "WP-L")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-B", "N-B")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA-A")
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA-B")

	// 一轮并行调度：争用域保持保护，独立域继续推进。
	round, err := sched.ScheduleRound(ctx, "site-a", []core.DomainTaskSet{
		{DomainID: "dom-a", TaskIDs: []string{t1}},
		{DomainID: "dom-b", TaskIDs: []string{t2}},
	})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d1 := decisionOf(t, round.Domains[0], t1)
	if d1.Status != "wait" || !strings.Contains(d1.Reason, "容量") {
		t.Fatalf("争用域应保持等待: %s %s", d1.Status, d1.Reason)
	}
	d2 := decisionOf(t, round.Domains[1], t2)
	if d2.Status != "granted" {
		t.Fatalf("独立域应放行: %s %s", d2.Status, d2.Reason)
	}

	// 冻结争用域：域内新放行暂停，独立域不受影响。
	if err := store.FreezeDomain(ctx, "site-a", "dom-a", true); err != nil {
		t.Fatalf("冻结域失败: %v", err)
	}
	r1b, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d1b := decisionOf(t, r1b, t1)
	if d1b.Status != "wait" || !strings.Contains(d1b.Reason, "冻结") {
		t.Fatalf("冻结域应暂停新放行: %s %s", d1b.Status, d1b.Reason)
	}
}
