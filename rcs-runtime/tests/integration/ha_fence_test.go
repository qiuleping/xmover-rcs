package integration

// D18 加固集成用例（真实 PostgreSQL）：提交事务内站点代次栅栏、租约丢失拒绝，
// 以及调度侧写入显式记录 site_epoch（tasks/vehicles/resource_reservations）。
// 场景对应「新主晋升后旧主仍在 tick 间隙提交」的脑裂窗口。
// 沙箱未设置 RCS_TEST_PG_URL 时由进程内 embedded-postgres 支撑。

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// hardenFence 是一套启用 HA 门禁运行时并完成启动接管的调度环境。
type hardenFence struct {
	store   *core.Store
	guard   *core.HAGuard
	coord   *core.CommitCoordinator
	siteID  string
	epoch   uint64
	taskIDs []string
	url     string
}

// newHardenFence 建库、跑迁移、种下任务与车辆后启动接管（取得代次与租约）。
func newHardenFence(t *testing.T, siteID string, tasks, vehicles int) *hardenFence {
	t.Helper()
	ctx := context.Background()
	store, _, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-h")
	for i := 0; i < vehicles; i++ {
		seedVehicle(t, testURL, siteID, vehicleID(i), "dom-h", "agv")
		seedGraphEdge(t, testURL, siteID, "E-H"+itoa(i), nodeID(i), stationID(i),
			30, resourceID(i), "cg-h"+itoa(i), waitPointID(i), 1)
		reportAutoVehicle(t, store, siteID, vehicleID(i), nodeID(i))
	}
	created := make([]string, 0, tasks)
	for i := 0; i < tasks; i++ {
		created = append(created, submitTaskAt(t, store, siteID, "T-H"+itoa(i), stationID(i)))
	}
	// 门禁运行时在种子数据之后挂载：接管前受理按兼容路径（observe）写入。
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: siteID, GateDir: t.TempDir(),
		BootID: "boot-hard", NodeID: "node-hard", LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	guard.Attach()
	result, err := guard.Bootstrap(ctx, "")
	if err != nil {
		t.Fatalf("启动接管失败: %v", err)
	}
	if result.Epoch == 0 {
		t.Fatalf("启动接管应确认站点代次: %+v", result)
	}
	return &hardenFence{
		store: store, guard: guard, coord: core.NewCommitCoordinator(store, 1),
		siteID: siteID, epoch: result.Epoch, taskIDs: created, url: testURL,
	}
}

// intent 构造首段提交意图（SiteEpoch 由协调器从门禁运行时注入）。
func (f *hardenFence) intent(t *testing.T, taskID, vehicleID string, index int) *core.CommitIntent {
	t.Helper()
	snap, err := f.store.BuildSnapshot(context.Background(), f.siteID, []string{taskID})
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	now := time.Now().UTC()
	rv := snap.Resources[resourceID(index)]
	authVer := uint64(0)
	if rv != nil {
		authVer = rv.AuthorizationVersion
	}
	return &core.CommitIntent{
		SiteID: f.siteID, DomainID: "dom-h", TaskID: taskID,
		ExpectedTaskVersion:      snap.Tasks[taskID].Version,
		VehicleID:                vehicleID,
		ExpectedOwnershipVersion: snap.Vehicles[vehicleID].OwnershipVersion,
		VehicleMode:              int32(rcsv1.DeviceSnapshot_AUTOMATIC), VehicleObservedAt: now,
		DispatchEpoch: snap.DispatchEpoch, SnapshotID: snap.SnapshotID,
		Grants: []core.SegmentGrant{{
			ResourceID: resourceID(index), ConflictGroupID: "cg-h" + itoa(index),
			WaitPointID: waitPointID(index), WaitPointCapacity: 1, CapacityUnit: 1,
			WindowStart: now, WindowEnd: now.Add(30 * time.Second),
			ExpectedAuthVersion: authVer, ExpectedCapacity: 1,
		}},
	}
}

// siteEpochOf 读取表的 site_epoch 列。
func siteEpochOf(t *testing.T, testURL, table, keyColumn, key string) uint64 {
	t.Helper()
	var epoch int64
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT site_epoch FROM rcs_core.`+table+` WHERE `+keyColumn+`=$1`, key).
		Scan(&epoch); err != nil {
		t.Fatalf("读取 %s.site_epoch 失败: %v", table, err)
	}
	return uint64(epoch)
}

// activeReservationsOfTask 返回任务的未释放预约数。
func activeReservationsOfTask(t *testing.T, testURL, taskID string) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE task_id=$1 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		taskID).Scan(&n); err != nil {
		t.Fatalf("查询任务预约失败: %v", err)
	}
	return n
}

// TestHACommitWritesSiteEpoch D18-HARDEN-03：正常提交在 tasks/vehicles/预约
// 显式写入当前代次，不再依赖列默认 1。
func TestHACommitWritesSiteEpoch(t *testing.T) {
	ctx := context.Background()
	f := newHardenFence(t, "site-hard-1", 1, 1)
	taskID := f.taskIDs[0]

	res, err := f.coord.Submit(ctx, f.intent(t, taskID, vehicleID(0), 0))
	if err != nil {
		t.Fatalf("首段提交应放行: %v", err)
	}
	if len(res.ReservationIDs) != 1 {
		t.Fatalf("应写入一份预约，实际 %v", res.ReservationIDs)
	}
	if got := siteEpochOf(t, f.url, "vehicles", "vehicle_id", vehicleID(0)); got != f.epoch {
		t.Fatalf("车辆 site_epoch=%d，期望 %d", got, f.epoch)
	}
	if got := siteEpochOf(t, f.url, "resource_reservations", "reservation_id",
		res.ReservationIDs[0]); got != f.epoch {
		t.Fatalf("预约 site_epoch=%d，期望 %d", got, f.epoch)
	}
	// 调度推进任务时同样记录代次。
	if err := f.store.AssignTaskFromGrant(ctx, f.siteID, taskID, vehicleID(0)); err != nil {
		t.Fatalf("任务分配推进失败: %v", err)
	}
	if got := siteEpochOf(t, f.url, "tasks", "task_id", taskID); got != f.epoch {
		t.Fatalf("任务 site_epoch=%d，期望 %d", got, f.epoch)
	}
}

// TestHACommitEpochFence D18-HARDEN-04：新主晋升代次后，旧主（guard 仍持旧代次）
// 的提交在事务内返回 STALE_EPOCH 且零业务写入；意图携带旧代次同样拒绝。
func TestHACommitEpochFence(t *testing.T) {
	ctx := context.Background()
	f := newHardenFence(t, "site-hard-2", 2, 2)

	// 晋升前先完成一次正常提交，供 R1（AssignTaskFromGrant 栅栏）回归。
	if _, err := f.coord.Submit(ctx, f.intent(t, f.taskIDs[0], vehicleID(0), 0)); err != nil {
		t.Fatalf("晋升前提交应放行: %v", err)
	}

	// 时间线推进：模拟新主接管后在共享库分配下一代次。
	ev, err := f.store.ReadPGEpochEvidence(ctx, "")
	if err != nil {
		t.Fatalf("读取 PG 代次证据失败: %v", err)
	}
	promoted, err := f.store.EnsureSiteEpoch(ctx, f.siteID, core.EpochEvidence{
		SystemIdentifier: ev.SystemIdentifier, TimelineID: ev.TimelineID + 1,
	})
	if err != nil {
		t.Fatalf("新时间线分配代次失败: %v", err)
	}
	if promoted.Epoch != f.epoch+1 {
		t.Fatalf("晋升后代次应为 %d，实际 %d", f.epoch+1, promoted.Epoch)
	}
	// R1：调度推进任务同样被事务内栅栏拦截。
	if err := f.store.AssignTaskFromGrant(ctx, f.siteID, f.taskIDs[0], vehicleID(0)); err == nil ||
		!strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("晋升后任务推进应 STALE_EPOCH，实际 %v", err)
	}

	// 意图显式携带与本进程不一致的代次：直接拒绝。
	intent := f.intent(t, f.taskIDs[1], vehicleID(1), 1)
	wrong := f.epoch + 5
	intent.SiteEpoch = &wrong
	if _, err := f.store.CommitFirstSegment(ctx, intent); err == nil ||
		!strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("意图代次不符应 STALE_EPOCH，实际 %v", err)
	}

	// 协调器注入旧 guard 代次：库内已晋升，事务内栅栏拒绝。
	intent = f.intent(t, f.taskIDs[1], vehicleID(1), 1)
	if _, err := f.coord.Submit(ctx, intent); err == nil ||
		!strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("旧主提交应 STALE_EPOCH，实际 %v", err)
	}
	if n := activeReservationsOfTask(t, f.url, f.taskIDs[1]); n != 0 {
		t.Fatalf("栅栏拒绝不得写业务行，实际预约 %d", n)
	}
	// 车辆分配未被旧主抢占。
	var assigned *string
	if err := pgxMustConn(t, f.url).QueryRow(ctx,
		`SELECT assigned_task_id FROM rcs_core.vehicles WHERE vehicle_id=$1`, vehicleID(1)).
		Scan(&assigned); err != nil {
		t.Fatalf("查询车辆分配失败: %v", err)
	}
	if assigned != nil {
		t.Fatalf("栅栏拒绝不得建立车辆分配，实际 %v", *assigned)
	}
	// R3：STALE_EPOCH 拒绝补写 site-epoch 门禁台账。
	if n := fenceDenyEvents(t, f.url, f.siteID, "dispatch.commit"); n == 0 {
		t.Fatal("STALE_EPOCH 拒绝应补写 ha_gate_events")
	}
}

// TestHACommitLeaseLost D18-HARDEN-05：租约过期后提交在事务内返回 LEASE_EXPIRED，
// 不产生预约/车辆分配（不依赖下一轮 tick 的兜底判定）。
func TestHACommitLeaseLost(t *testing.T) {
	ctx := context.Background()
	f := newHardenFence(t, "site-hard-3", 1, 1)
	if _, err := pgxMustConn(t, f.url).Exec(ctx,
		`UPDATE rcs_core.site_production_lease
		 SET expires_at=now()-interval '1 second' WHERE site_id=$1`, f.siteID); err != nil {
		t.Fatalf("使租约过期失败: %v", err)
	}
	if _, err := f.coord.Submit(ctx, f.intent(t, f.taskIDs[0], vehicleID(0), 0)); err == nil ||
		!strings.Contains(err.Error(), "LEASE_EXPIRED") {
		t.Fatalf("租约过期应 LEASE_EXPIRED，实际 %v", err)
	}
	if n := activeReservationsOfTask(t, f.url, f.taskIDs[0]); n != 0 {
		t.Fatalf("租约过期不得写预约，实际 %d", n)
	}
}

// fenceDenyEvents 统计提交栅栏拒绝台账条数（R3）。
func fenceDenyEvents(t *testing.T, testURL, siteID, operation string) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.ha_gate_events
		 WHERE site_id=$1 AND gate='site-epoch' AND operation=$2 AND decision='deny'`,
		siteID, operation).Scan(&n); err != nil {
		t.Fatalf("统计栅栏拒绝台账失败: %v", err)
	}
	return n
}

// TestHAChargingCommitWritesSiteEpoch S6：补电提交常驻路径同样携带已校验代次，
// 预约落 site_epoch 且不绑定任务。
func TestHAChargingCommitWritesSiteEpoch(t *testing.T) {
	ctx := context.Background()
	f := newHardenFence(t, "site-hard-5", 0, 1)
	snap, err := f.store.BuildSnapshot(ctx, f.siteID, nil)
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	now := time.Now().UTC()
	charger := snap.Vehicles[vehicleID(0)]
	if charger == nil {
		t.Fatalf("快照缺少车辆 %s", vehicleID(0))
	}
	res, err := f.coord.SubmitCharging(ctx, &core.ChargingIntent{
		SiteID: f.siteID, DomainID: "dom-h", VehicleID: vehicleID(0),
		ExpectedOwnershipVersion: charger.OwnershipVersion,
		VehicleMode:              int32(rcsv1.DeviceSnapshot_AUTOMATIC), VehicleObservedAt: now,
		DispatchEpoch: snap.DispatchEpoch,
		Grants: []core.SegmentGrant{{
			ResourceID: "charger-h0", ConflictGroupID: "cg-ch", CapacityUnit: 1,
			WindowStart: now, WindowEnd: now.Add(10 * time.Minute),
			ExpectedCapacity: 1,
		}},
	})
	if err != nil {
		t.Fatalf("补电提交应放行: %v", err)
	}
	if len(res.ReservationIDs) != 1 {
		t.Fatalf("应写入一份补电预约，实际 %v", res.ReservationIDs)
	}
	if got := siteEpochOf(t, f.url, "resource_reservations", "reservation_id",
		res.ReservationIDs[0]); got != f.epoch {
		t.Fatalf("补电预约 site_epoch=%d，期望 %d", got, f.epoch)
	}
	var taskID *string
	if err := pgxMustConn(t, f.url).QueryRow(ctx,
		`SELECT task_id FROM rcs_core.resource_reservations WHERE reservation_id=$1`,
		res.ReservationIDs[0]).Scan(&taskID); err != nil {
		t.Fatalf("查询补电预约失败: %v", err)
	}
	if taskID != nil {
		t.Fatalf("补电预约不应绑定任务，实际 %v", *taskID)
	}
}

// TestHACommitFailClosed S6：HA 启用但代次未确认（无 Bootstrap）时提交 fail-closed，
// 返回 UNAVAILABLE/503 的 EPOCH_STATE_UNAVAILABLE，并补写拒绝台账（R3）。
func TestHACommitFailClosed(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-hard-6")
	seedDomain(t, testURL, "site-hard-6", "dom-h")
	seedVehicle(t, testURL, "site-hard-6", vehicleID(0), "dom-h", "agv")
	seedGraphEdge(t, testURL, "site-hard-6", "E-H0", nodeID(0), stationID(0),
		30, resourceID(0), "cg-h0", waitPointID(0), 1)
	reportAutoVehicle(t, store, "site-hard-6", vehicleID(0), nodeID(0))
	created := submitTaskAt(t, store, "site-hard-6", "T-H0", stationID(0))

	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: "site-hard-6", GateDir: t.TempDir(),
		BootID: "boot-hard", NodeID: "node-hard", LeaseTTL: time.Minute, Heartbeat: time.Second,
	}, nil)
	// 未执行 Bootstrap：guard 代次未确认，但租约有效（先判租约可放行）。
	if _, err := store.AcquireProductionLease(ctx, core.LeaseAcquireInput{
		SiteID: "site-hard-6", BootID: "boot-hard", NodeID: "node-hard",
		TTL: time.Minute, ProtectionTier: "ASYNC_WAL",
	}); err != nil {
		t.Fatalf("取得生产租约失败: %v", err)
	}
	guard.Attach()
	f := &hardenFence{store: store, guard: guard, coord: core.NewCommitCoordinator(store, 1),
		siteID: "site-hard-6", taskIDs: []string{created}, url: testURL}
	_, err := f.coord.Submit(ctx, f.intent(t, created, vehicleID(0), 0))
	if err == nil || !strings.Contains(err.Error(), "EPOCH_STATE_UNAVAILABLE") {
		t.Fatalf("代次未确认应 fail-closed，实际 %v", err)
	}
	if code := status.Code(err); code != codes.Unavailable {
		t.Fatalf("EPOCH_STATE_UNAVAILABLE 应为 UNAVAILABLE，实际 %v", code)
	}
	if n := fenceDenyEvents(t, testURL, "site-hard-6", "dispatch.commit"); n == 0 {
		t.Fatal("栅栏拒绝应补写 ha_gate_events")
	}
}

// TestHACommitNotProducer S6：租约被其他 boot 持有时先返回 NOT_PRODUCER（409）。
func TestHACommitNotProducer(t *testing.T) {
	ctx := context.Background()
	f := newHardenFence(t, "site-hard-7", 1, 1)
	if _, err := pgxMustConn(t, f.url).Exec(ctx,
		`UPDATE rcs_core.site_production_lease
		 SET holder_instance='boot-other', expires_at=now()+interval '1 minute'
		 WHERE site_id=$1`, f.siteID); err != nil {
		t.Fatalf("转移租约持有者失败: %v", err)
	}
	_, err := f.coord.Submit(ctx, f.intent(t, f.taskIDs[0], vehicleID(0), 0))
	if err == nil || !strings.Contains(err.Error(), "NOT_PRODUCER") {
		t.Fatalf("租约他人持有应 NOT_PRODUCER，实际 %v", err)
	}
	if code := status.Code(err); code != codes.FailedPrecondition {
		t.Fatalf("NOT_PRODUCER 应为 FAILED_PRECONDITION，实际 %v", code)
	}
}

// TestHACommitFenceNoPoolSelfLock R6 回归：连接池只给 4 条连接时，4 路并发栅栏
// 拒绝必须全部完成（台账写入在回滚之后且限频），且至少落一条台账。
//
// 判据与代次分配连接池回归一致：自锁的签名是提交阻塞到上下文取消，故用独立
// 存活上限（epochAllocRoundTimeout）判定，不再用固定墙钟毫秒数。本用例不测
// 串行基线：拒绝台账按 (site, dispatch.commit, STALE_EPOCH) 在进程内 30s 去重，
// 先跑基线会让并发轮的台账写入被抑制，破坏下面的去重断言。
func TestHACommitFenceNoPoolSelfLock(t *testing.T) {
	ctx := context.Background()
	const site = "site-hard-8"
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	poolURL := testURL
	if strings.Contains(poolURL, "?") {
		poolURL += "&pool_max_conns=4"
	} else {
		poolURL += "?pool_max_conns=4"
	}
	store, err := core.NewStore(context.Background(), poolURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	seedDomain(t, testURL, site, "dom-h")
	const n = 4
	for i := 0; i < n; i++ {
		seedVehicle(t, testURL, site, vehicleID(i), "dom-h", "agv")
		seedGraphEdge(t, testURL, site, "E-H"+itoa(i), nodeID(i), stationID(i),
			30, resourceID(i), "cg-h"+itoa(i), waitPointID(i), 1)
		reportAutoVehicle(t, store, site, vehicleID(i), nodeID(i))
	}
	created := make([]string, 0, n)
	for i := 0; i < n; i++ {
		created = append(created, submitTaskAt(t, store, site, "T-H"+itoa(i), stationID(i)))
	}
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: true, Mode: "active", SiteID: site, GateDir: t.TempDir(),
		BootID: "boot-hard", NodeID: "node-hard", LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	guard.Attach()
	result, err := guard.Bootstrap(ctx, "")
	if err != nil || result.Epoch == 0 {
		t.Fatalf("启动接管失败: %+v err=%v", result, err)
	}
	ev, err := store.ReadPGEpochEvidence(ctx, "")
	if err != nil {
		t.Fatalf("读取 PG 代次证据失败: %v", err)
	}
	if _, err := store.EnsureSiteEpoch(ctx, site, core.EpochEvidence{
		SystemIdentifier: ev.SystemIdentifier, TimelineID: ev.TimelineID + 1,
	}); err != nil {
		t.Fatalf("新时间线分配代次失败: %v", err)
	}
	f := &hardenFence{store: store, guard: guard, siteID: site, epoch: result.Epoch,
		taskIDs: created, url: testURL}
	f.coord = core.NewCommitCoordinator(store, n)

	// 先在测试协程构建 4 份意图（BuildSnapshot 失败需直接终止用例）。
	intents := make([]*core.CommitIntent, n)
	for i := 0; i < n; i++ {
		intents[i] = f.intent(t, created[i], vehicleID(i), i)
	}

	// 4 路并发（恰好占满 4 条连接）提交：修法前会在台账写入处申请第 5 条连接自锁。
	// 提交用独立存活上限（模拟生产无超时的 workerCtx，但避免回归时用例永久挂起）。
	submitCtx, cancel := context.WithTimeout(ctx, epochAllocRoundTimeout)
	defer cancel()
	start := time.Now()
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.coord.Submit(submitCtx, intents[i])
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	for i, err := range errs {
		if epochRoundDeadlineError(err) {
			t.Fatalf("第 %d 路在 %v 内未返回（%v）：疑似连接池自锁"+
				"（事务持连接后再次向池申请连接）", i, epochAllocRoundTimeout, err)
		}
		if err == nil || !strings.Contains(err.Error(), "STALE_EPOCH") {
			t.Fatalf("第 %d 路应 STALE_EPOCH，实际 %v", i, err)
		}
	}
	// 去重限频：同 (site, op, code) 窗口内只落一条。
	if got := fenceDenyEvents(t, testURL, site, "dispatch.commit"); got != 1 {
		t.Fatalf("拒绝台账应去重为 1 条，实际 %d", got)
	}
	t.Logf("R6 回归：4 路并发拒绝耗时 %v，台账 1 条，pool_max_conns=4", elapsed)
}

// ---------- 用例内命名辅助（避免与其它集成用例的种子变量冲突） ----------

func itoa(i int) string { return strconv.Itoa(i) }

func vehicleID(i int) string  { return "V-H" + itoa(i) }
func nodeID(i int) string     { return "N-H" + itoa(i) }
func stationID(i int) string  { return "STA-H" + itoa(i) }
func resourceID(i int) string { return "road-h" + itoa(i) }
func waitPointID(i int) string {
	return "WP-H" + itoa(i)
}
