package integration

// Q08 调度容量计算完整化集成测试（真 PG，直接调 CommitFirstSegment）：
// 现场未登记实占与已有预约共存时仍计数（容量不足拒绝）；首次资源并发竞争
// 幂等创建父行只留一行，败方得到干净的版本/容量冲突而非裸数据库错误。

import (
	"context"
	"fmt"
	"sort"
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

// TestQ08HotKeyConcurrent 热键并发压测：N 个不同任务（不同车辆）经
// CommitCoordinator 按冲突键排队争用同一资源（容量 1），记录 SQL 事务次数
// （pg_stat_database xact_commit+xact_rollback 差值）、排队时延分布与结果分布，
// 断言恰一成功、授权版本仅推进一次、有效预约恰一份（无超授）且无裸数据库错误。
func TestQ08HotKeyConcurrent(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	const n = 12
	seedDomain(t, testURL, "site-a", "dom-a")
	for i := 0; i < n; i++ {
		seedVehicle(t, testURL, "site-a", fmt.Sprintf("V-%d", i), "dom-a", "agv")
		reportAutoVehicle(t, store, "site-a", fmt.Sprintf("V-%d", i), "N-A")
	}
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA-A", 30, "hot-res", "cg-hot", "WP-H", 1)
	seedResourceAuth(t, testURL, "site-a", "hot-res", 1, "cg-hot")

	taskIDs := make([]string, n)
	snaps := make([]*core.Snapshot, n)
	for i := 0; i < n; i++ {
		taskIDs[i] = submitTaskAt(t, store, "site-a", fmt.Sprintf("T-%d", i), "STA-A")
		s, err := store.BuildSnapshot(ctx, "site-a", []string{taskIDs[i]})
		if err != nil {
			t.Fatalf("构建快照失败: %v", err)
		}
		snaps[i] = s
	}

	// 提交前 SQL 事务基线（xact_commit + xact_rollback；pg_stat 视图约 500ms 刷新）。
	time.Sleep(time.Second)
	before := pgStatXactTotal(t, testURL)
	coord := core.NewCommitCoordinator(store, 4)
	type outcome struct {
		err error
		dur time.Duration
	}
	outs := make([]outcome, n)
	var wg sync.WaitGroup
	begin := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			_, err := coord.Submit(ctx, q08Intent(snaps[i], taskIDs[i],
				fmt.Sprintf("V-%d", i), "hot-res", "cg-hot", "WP-H", 1, 1))
			outs[i] = outcome{err: err, dur: time.Since(start)}
		}(i)
	}
	wg.Wait()
	totalWall := time.Since(begin)
	time.Sleep(time.Second) // 等 pg_stat 统计刷新后再读增量
	after := pgStatXactTotal(t, testURL)

	// 结果分布与时延统计。
	durs := make([]time.Duration, 0, n)
	ok, versionConflict, capacityConflict, rawErr := 0, 0, 0, 0
	for _, o := range outs {
		durs = append(durs, o.dur)
		switch {
		case o.err == nil:
			ok++
		case status.Code(o.err) == codes.FailedPrecondition &&
			strings.Contains(o.err.Error(), "VERSION_CONFLICT"):
			versionConflict++
		case status.Code(o.err) == codes.FailedPrecondition &&
			strings.Contains(o.err.Error(), "CAPACITY_CONFLICT"):
			capacityConflict++
		default:
			rawErr++
		}
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	pct := func(p float64) time.Duration { return durs[int(float64(len(durs)-1)*p)] }
	t.Logf("热键并发: 提交=%d 成功=%d 版本冲突=%d 容量冲突=%d 裸错误=%d 总耗时=%v",
		n, ok, versionConflict, capacityConflict, rawErr, totalWall)
	t.Logf("热键并发: 排队+提交时延 min=%v p50=%v p95=%v p99=%v max=%v",
		durs[0], pct(0.5), pct(0.95), pct(0.99), durs[len(durs)-1])
	t.Logf("热键并发: SQL 事务数=%d（xact_commit+xact_rollback 差值）", after-before)

	// 无超授断言。
	if ok != 1 {
		t.Errorf("热键并发应恰一个成功，实际 %d", ok)
	}
	if rawErr != 0 {
		t.Errorf("热键并发不允许裸数据库错误，实际 %d", rawErr)
	}
	conn := pgxMustConn(t, testURL)
	var authVer int64
	if err := conn.QueryRow(ctx,
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='hot-res'`).Scan(&authVer); err != nil {
		t.Fatalf("查询授权版本失败: %v", err)
	}
	if authVer != 2 {
		t.Errorf("热键并发授权版本 %d，期望 2（初始 1 + 成功方推进一次，无超授）", authVer)
	}
	var resv int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id='site-a' AND physical_resource_id='hot-res'
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`).Scan(&resv); err != nil {
		t.Fatalf("查询预约失败: %v", err)
	}
	if resv != 1 {
		t.Errorf("热键并发有效预约数 %d，期望 1（容量 1 不超授）", resv)
	}
}

// pgStatXactTotal 返回当前库的提交+回滚事务数（SQL 事务执行次数近似）。
func pgStatXactTotal(t *testing.T, testURL string) int64 {
	t.Helper()
	ctx := context.Background()
	conn := pgxMustConn(t, testURL)
	var db string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		t.Fatalf("查询当前库失败: %v", err)
	}
	var commit, rollback int64
	if err := conn.QueryRow(ctx,
		`SELECT xact_commit, xact_rollback FROM pg_stat_database WHERE datname=$1`, db).
		Scan(&commit, &rollback); err != nil {
		t.Fatalf("查询事务统计失败: %v", err)
	}
	return commit + rollback
}
