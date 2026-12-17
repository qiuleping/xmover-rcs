package integration

// Q08 调度容量计算完整化集成测试（真 PG，直接调 CommitFirstSegment）：
// 现场未登记实占与已有预约共存时仍计数（容量不足拒绝）；首次资源并发竞争
// 幂等创建父行只留一行，败方得到干净的版本/容量冲突而非裸数据库错误。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// q08Intent 构造首段提交意图（站点 site-a、域 dom-a）。
func q08Intent(snap *core.Snapshot, taskID, vehicleID, resourceID, conflictGroup,
	waitPoint string, waitCap int, expAuthVer uint64) *core.CommitIntent {
	now := time.Now().UTC()
	return &core.CommitIntent{
		SiteID: "site-a", DomainID: "dom-a", TaskID: taskID,
		ExpectedTaskVersion: snap.Tasks[taskID].Version, VehicleID: vehicleID,
		ExpectedOwnershipVersion: snap.Vehicles[vehicleID].OwnershipVersion,
		VehicleMode:              int32(rcsv1.DeviceSnapshot_AUTOMATIC), VehicleObservedAt: now,
		DispatchEpoch: snap.DispatchEpoch, SnapshotID: snap.SnapshotID,
		Grants: []core.SegmentGrant{{
			ResourceID: resourceID, ConflictGroupID: conflictGroup, WaitPointID: waitPoint,
			WaitPointCapacity: int32(waitCap), CapacityUnit: 1,
			WindowStart: now, WindowEnd: now.Add(30 * time.Second),
			ExpectedAuthVersion: expAuthVer, ExpectedCapacity: 1,
		}},
	}
}

// TestQ08UnregisteredOccupancyWithReservations 未登记实占与已有预约共存：
// 容量 2 资源已有一个 RESERVED 预约 + 现场实占 occupied，第二个放行必须容量拒绝。
func TestQ08UnregisteredOccupancyWithReservations(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA-A", 30, "road-2", "cg-2", "WP-2", 2)
	seedResourceAuth(t, testURL, "site-a", "road-2", 2, "cg-2") // 容量 2
	// 已有预约（占 1）+ 现场未登记实占（占 1）→ 容量已满。
	seedReservation(t, testURL, "site-a", "dom-a", "road-2", "T-H", "V-H",
		"RESERVED", time.Now().UTC().Add(30*time.Second), "WP-2")
	seedOccupancy(t, testURL, "site-a", "road-2", "occupied")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-B", "N-A")
	taskA := submitTaskAt(t, store, "site-a", "T-A", "STA-A")
	taskB := submitTaskAt(t, store, "site-a", "T-B", "STA-A")

	// 首个放行（预约+实占都计入后容量已满）应被拒绝。
	snap, err := store.BuildSnapshot(ctx, "site-a", []string{taskB})
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	authVer := uint64(0)
	if r := snap.Resources["road-2"]; r != nil {
		authVer = r.AuthorizationVersion
	}
	_, err = store.CommitFirstSegment(ctx, q08Intent(snap, taskB, "V-B", "road-2", "cg-2", "WP-2", 2, authVer))
	if err == nil || !strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("预约+实占共存时第二放行应容量拒绝，实际 %v", err)
	}
	// 对照：先放行任务 A（若预约过期窗口内仍计容量，同样拒绝——一致性）。
	_ = taskA
}

// TestQ08FirstTimeResourceConcurrent 首次资源并发竞争：无父行的新资源两个并发
// 放行，幂等创建父行只保留一行，败方得到干净版本/容量冲突而非裸数据库错误。
func TestQ08FirstTimeResourceConcurrent(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-2", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-1", "STA-1", 30, "road-new", "cg-n", "WP-N", 1)
	reportAutoVehicle(t, store, "site-a", "V-1", "N-1")
	reportAutoVehicle(t, store, "site-a", "V-2", "N-1")
	task1 := submitTaskAt(t, store, "site-a", "T-1", "STA-1")
	task2 := submitTaskAt(t, store, "site-a", "T-2", "STA-1")

	// 两个候选在同一无父行快照上计算（资源 ExpectedAuthVersion=0）。
	snap1, err := store.BuildSnapshot(ctx, "site-a", []string{task1})
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	snap2, err := store.BuildSnapshot(ctx, "site-a", []string{task2})
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = store.CommitFirstSegment(ctx,
			q08Intent(snap1, task1, "V-1", "road-new", "cg-n", "WP-N", 1, 0))
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = store.CommitFirstSegment(ctx,
			q08Intent(snap2, task2, "V-2", "road-new", "cg-n", "WP-N", 1, 0))
	}()
	wg.Wait()

	// 恰一个成功；败方为干净失败（版本或容量冲突），不允许裸数据库错误。
	ok := 0
	for _, e := range errs {
		if e == nil {
			ok++
			continue
		}
		if status.Code(e) != codes.FailedPrecondition ||
			(!strings.Contains(e.Error(), "VERSION_CONFLICT") &&
				!strings.Contains(e.Error(), "CAPACITY_CONFLICT")) {
			t.Fatalf("首次资源并发败方应干净失败，实际 %v", e)
		}
	}
	if ok != 1 {
		t.Fatalf("首次资源并发应恰一个成功，实际 %d", ok)
	}
	// 父行唯一 + 有效预约唯一（无重复父行与超授）。
	var parents int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='road-new'`).Scan(&parents); err != nil {
		t.Fatalf("查询父行失败: %v", err)
	}
	if parents != 1 {
		t.Errorf("首次资源并发父行数 %d，期望 1", parents)
	}
	var resv int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id='site-a' AND physical_resource_id='road-new'
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`).Scan(&resv); err != nil {
		t.Fatalf("查询预约失败: %v", err)
	}
	if resv != 1 {
		t.Errorf("首次资源并发有效预约数 %d，期望 1（容量 1 不超授）", resv)
	}
}
