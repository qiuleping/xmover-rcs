package integration

// B3-3 配额口径证据（用户 2026-12-22 拍板：配额 2/4 降级为非验收加压项）。
//
// 三条用例的放行属性：
//   - T3 释放顺序与证据耦合：**基线证据（必跑）**，进放行门槛——对应 R03
//     「释放只认离开回执/对账证据」，窗口过期本身不是释放理由。
//   - T1 资源容量=2 两车获准 + 第三车被拒、阻塞者指向先占者：**加压覆盖**，不进门槛。
//   - T2 等待点容量=2 两车同驻 + 第三车 WAIT_POINT_FULL：**加压覆盖**，不进门槛。
//
// 断言依据：
//   - rcs-architecture/03统一资源交通与地图.md §2/§3（容量水位 = 预约+授权+实占+未知，
//     段末等待点容量，保护期间不放行）；
//   - rcs-architecture/22V1.1范围基线与验收口径.md §2 N09（配额容量从配置读取）与
//     §5.2 基准门槛；
//   - 用户口径：配额 2/4 为加压覆盖，不作为验收门槛。
//
// 实现方式：真 PostgreSQL 17.12 + 真实迁移，直接经 Store 公共入口
// （CommitFirstSegment / CompleteTaskExecution / BuildSnapshot）驱动，不新增业务代码。

import (
	"context"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
)

// b33Intent 构造首段提交意图（站点 site-a、域 dom-a），容量单元固定 1。
func b33Intent(snap *core.Snapshot, taskID, vehicleID, resourceID, conflictGroup,
	waitPoint string, waitCap, capUnit int, expAuthVer uint64, window time.Duration) *core.CommitIntent {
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
			WaitPointCapacity: int32(waitCap), CapacityUnit: int32(capUnit),
			WindowStart: now, WindowEnd: now.Add(window),
			ExpectedAuthVersion: expAuthVer, ExpectedCapacity: int32(capUnit),
		}},
	}
}

// b33Commit 以当前库内授权版本提交一次首段，返回错误（快照每次重建，避免版本竞争）。
func b33Commit(t *testing.T, store *core.Store, siteID, taskID, vehicleID, resourceID,
	conflictGroup, waitPoint string, waitCap int) error {
	t.Helper()
	ctx := context.Background()
	snap, err := store.BuildSnapshot(ctx, siteID, []string{taskID})
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	var authVer uint64
	if r := snap.Resources[resourceID]; r != nil {
		authVer = r.AuthorizationVersion
	}
	_, err = store.CommitFirstSegment(ctx, b33Intent(snap, taskID, vehicleID, resourceID,
		conflictGroup, waitPoint, waitCap, 1, authVer, 30*time.Second))
	return err
}

// b33ActiveReservations 返回资源上计入容量水位的预约数（与 ActiveResourceCapacity 同口径）。
func b33ActiveReservations(t *testing.T, testURL, siteID, resourceID string) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`,
		siteID, resourceID).Scan(&n); err != nil {
		t.Fatalf("查询资源预约失败: %v", err)
	}
	return n
}

// b33WaitPointUsed 返回等待点计数（与 ActiveWaitPointCapacity 同口径）。
func b33WaitPointUsed(t *testing.T, testURL, siteID, waitPoint string) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT coalesce(sum(capacity_unit),0) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND wait_point_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`,
		siteID, waitPoint).Scan(&n); err != nil {
		t.Fatalf("查询等待点水位失败: %v", err)
	}
	return n
}

// TestB33T1ResourceCapacityTwoVehicles —— 加压覆盖（不进放行门槛）。
// 资源容量=2：两车同获准，第三车被容量拒绝，阻塞者指向先占者。
func TestB33T1ResourceCapacityTwoVehicles(t *testing.T) {
	start := time.Now()
	ctx := context.Background()
	const (
		siteID = "site-a"
		domain = "dom-a"
		resID  = "road-cap2"
		wpID   = "WP-CAP2"
		cgID   = "cg-cap2"
	)
	store, _, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, domain)
	seedGraphEdge(t, testURL, siteID, "E-CAP2", "N-A", "STA-A", 30, resID, cgID, wpID, 3)
	seedResourceAuth(t, testURL, siteID, resID, 2, cgID) // 容量 2

	vehicles := []string{"V-1", "V-2", "V-3"}
	tasks := make([]string, 3)
	for i, v := range vehicles {
		seedVehicle(t, testURL, siteID, v, domain, "agv")
		reportAutoVehicle(t, store, siteID, v, "N-A")
		tasks[i] = submitTaskAt(t, store, siteID, "T-CAP2-"+v, "STA-A")
	}

	// 前两车：容量 2 → 同获准（预约各计 1）。
	for i := 0; i < 2; i++ {
		if err := b33Commit(t, store, siteID, tasks[i], vehicles[i], resID, cgID, wpID, 3); err != nil {
			t.Fatalf("第 %d 车应获准，实际被拒: %v", i+1, err)
		}
	}
	if got := b33ActiveReservations(t, testURL, siteID, resID); got != 2 {
		t.Fatalf("两车获准后有效预约应为 2，实际 %d", got)
	}

	// 第三车：容量已满 → 拒绝，且原因必须是容量而不是版本/保护。
	err := b33Commit(t, store, siteID, tasks[2], vehicles[2], resID, cgID, wpID, 3)
	if err == nil {
		t.Fatalf("容量 2 已满时第三车不应获准")
	}
	if !strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("第三车应因容量被拒，实际 %v", err)
	}

	// 阻塞者指向先占者：快照持有者正是核心 firstSegmentGrant 填充
	// BlockerTaskID/BlockerVehicleID 的来源（internal/core/traffic.go:64-69）。
	snap, serr := store.BuildSnapshot(ctx, siteID, []string{tasks[2]})
	if serr != nil {
		t.Fatalf("构建第三车快照失败: %v", serr)
	}
	rv := snap.Resources[resID]
	if rv == nil {
		t.Fatalf("快照缺少资源 %s", resID)
	}
	if rv.Capacity != 2 || rv.Used != 2 {
		t.Fatalf("快照容量水位应为 2/2，实际 %d/%d", rv.Used, rv.Capacity)
	}
	prior := map[string]string{tasks[0]: vehicles[0], tasks[1]: vehicles[1]}
	if len(rv.Holders) != 2 {
		t.Fatalf("快照持有者应为 2 个先占者，实际 %d", len(rv.Holders))
	}
	for _, h := range rv.Holders {
		if want, ok := prior[h.TaskID]; !ok || want != h.VehicleID {
			t.Fatalf("快照持有者必须全部是先占者，出现 %s/%s", h.TaskID, h.VehicleID)
		}
	}
	blocker := rv.Holders[0]
	if blocker.TaskID == tasks[2] || blocker.VehicleID == vehicles[2] {
		t.Fatalf("阻塞者不得指向请求者自身: %s/%s", blocker.TaskID, blocker.VehicleID)
	}
	t.Logf("T1 加压覆盖：容量=2 两车获准、第三车 %v；阻塞者指向先占者 %s/%s；耗时 %v",
		err, blocker.TaskID, blocker.VehicleID, time.Since(start))
}

// TestB33T2WaitPointCapacityTwoVehicles —— 加压覆盖（不进放行门槛）。
// 等待点容量=2：两车同驻，第三车触发 WAIT_POINT_FULL。
func TestB33T2WaitPointCapacityTwoVehicles(t *testing.T) {
	start := time.Now()
	const (
		siteID = "site-a"
		domain = "dom-a"
		resID  = "road-wp2"
		wpID   = "WP-2ONLY"
		cgID   = "cg-wp2"
	)
	store, _, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, domain)
	// 资源容量 3（资源不是瓶颈），等待点容量 2 才是瓶颈。
	seedGraphEdge(t, testURL, siteID, "E-WP2", "N-A", "STA-A", 30, resID, cgID, wpID, 2)
	seedResourceAuth(t, testURL, siteID, resID, 3, cgID)

	vehicles := []string{"V-1", "V-2", "V-3"}
	tasks := make([]string, 3)
	for i, v := range vehicles {
		seedVehicle(t, testURL, siteID, v, domain, "agv")
		reportAutoVehicle(t, store, siteID, v, "N-A")
		tasks[i] = submitTaskAt(t, store, siteID, "T-WP2-"+v, "STA-A")
	}

	for i := 0; i < 2; i++ {
		if err := b33Commit(t, store, siteID, tasks[i], vehicles[i], resID, cgID, wpID, 2); err != nil {
			t.Fatalf("等待点容量 2 时第 %d 车应获准，实际被拒: %v", i+1, err)
		}
	}
	if got := b33WaitPointUsed(t, testURL, siteID, wpID); got != 2 {
		t.Fatalf("两车同驻后等待点水位应为 2，实际 %d", got)
	}

	err := b33Commit(t, store, siteID, tasks[2], vehicles[2], resID, cgID, wpID, 2)
	if err == nil {
		t.Fatalf("等待点容量 2 已满时第三车不应获准")
	}
	// 拒绝原因必须落在等待点（资源容量仍有余量 3-2=1）。
	if !strings.Contains(err.Error(), "等待点") || !strings.Contains(err.Error(), "已满") {
		t.Fatalf("第三车应因等待点已满被拒，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("等待点满应映射为 CAPACITY_CONFLICT，实际 %v", err)
	}
	if got := b33ActiveReservations(t, testURL, siteID, resID); got != 2 {
		t.Fatalf("拒绝后资源上仍应只有 2 份预约，实际 %d", got)
	}
	t.Logf("T2 加压覆盖：等待点=%s 容量 2，两车同驻、第三车 %v；耗时 %v", wpID, err, time.Since(start))
}

// TestB33T3ReleaseEvidenceCoupling —— 基线证据（必跑，进放行门槛）。
// 释放顺序与证据耦合：A 离开且证据成立才腾出容量；无证据/证据过期时，即使
// 2s 清空窗口（core.trafficClearance）已过，第三车仍冲突。
func TestB33T3ReleaseEvidenceCoupling(t *testing.T) {
	start := time.Now()
	ctx := context.Background()
	const (
		siteID = "site-a"
		domain = "dom-a"
	)
	store, _, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, domain)
	conn := pgxMustConn(t, testURL)

	// 三个独立资源（容量各 1）+ 各自的 A 车与 A 任务，互不干扰。
	type scenario struct {
		key      string
		resID    string
		wpID     string
		cgID     string
		taskA    string
		vehicleA string
		taskC    string
		vehicleC string
		resvID   string
	}
	mk := func(key string) scenario {
		s := scenario{
			key: key, resID: "road-" + key, wpID: "WP-" + key, cgID: "cg-" + key,
			vehicleA: "V-A-" + key, vehicleC: "V-C-" + key,
		}
		seedGraphEdge(t, testURL, siteID, "E-"+key, "N-A", "STA-A", 30, s.resID, s.cgID, s.wpID, 1)
		seedResourceAuth(t, testURL, siteID, s.resID, 1, s.cgID) // 容量 1：A 不释放则第三车必冲突
		seedVehicle(t, testURL, siteID, s.vehicleA, domain, "agv")
		seedVehicle(t, testURL, siteID, s.vehicleC, domain, "agv")
		reportAutoVehicle(t, store, siteID, s.vehicleA, "N-A")
		reportAutoVehicle(t, store, siteID, s.vehicleC, "N-A")
		s.taskA = submitTaskAt(t, store, siteID, "T-A-"+key, "STA-A")
		s.taskC = submitTaskAt(t, store, siteID, "T-C-"+key, "STA-A")
		// A 已进入该段（OCCUPIED），且预约窗口已过去 3s（> trafficClearance 2s）。
		s.resvID = seedReservation(t, testURL, siteID, domain, s.resID, s.taskA, s.vehicleA,
			"OCCUPIED", time.Now().UTC().Add(-3*time.Second), s.wpID)
		return s
	}

	// 场景 1：离开证据成立（设施 clear、新鲜、来源可信、版本匹配）→ 释放 → 第三车获准。
	ok := mk("ok")
	seedOccupancy(t, testURL, siteID, ok.resID, "clear") // observed_at=now，source=sensor，authVer=1
	if err := store.CompleteTaskExecution(ctx, siteID, ok.taskA, true, "b33-evidence-ok"); err != nil {
		t.Fatalf("场景1 任务终态提交失败: %v", err)
	}
	var state, evidence string
	if err := conn.QueryRow(ctx,
		`SELECT state, coalesce(released_by_evidence,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id=$1`, ok.resvID).Scan(&state, &evidence); err != nil {
		t.Fatalf("场景1 查询预约失败: %v", err)
	}
	if state != "RELEASED" || evidence != "occupancy=clear" {
		t.Fatalf("场景1 有离开证据应释放并记录证据，实际 state=%s evidence=%q", state, evidence)
	}
	if err := b33Commit(t, store, siteID, ok.taskC, ok.vehicleC, ok.resID, ok.cgID, ok.wpID, 1); err != nil {
		t.Fatalf("场景1 A 已带证据释放，第三车应获准，实际 %v", err)
	}

	// 场景 2：A 已离开但无证据 → 预约保持占用，第三车在窗口过期后仍冲突。
	noev := mk("noev")
	if err := store.CompleteTaskExecution(ctx, siteID, noev.taskA, false, "b33-no-evidence"); err != nil {
		t.Fatalf("场景2 任务终态提交失败: %v", err)
	}
	var reason string
	if err := conn.QueryRow(ctx,
		`SELECT state, coalesce(protection_reason,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id=$1`, noev.resvID).Scan(&state, &reason); err != nil {
		t.Fatalf("场景2 查询预约失败: %v", err)
	}
	if state != "OCCUPIED" || reason == "" {
		t.Fatalf("场景2 无离开证据必须保持占用并记录保护原因，实际 state=%s reason=%q", state, reason)
	}
	// 窗口已过 3s（>2s 清空窗口），仍必须冲突。
	var windowPassed bool
	if err := conn.QueryRow(ctx,
		`SELECT window_end < now() - interval '2 seconds' FROM rcs_core.resource_reservations
		 WHERE reservation_id=$1`, noev.resvID).Scan(&windowPassed); err != nil {
		t.Fatalf("场景2 查询窗口失败: %v", err)
	}
	if !windowPassed {
		t.Fatalf("场景2 前置不成立：预约窗口未超过 2s 清空时间")
	}
	err := b33Commit(t, store, siteID, noev.taskC, noev.vehicleC, noev.resID, noev.cgID, noev.wpID, 1)
	if err == nil || !strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("场景2 无证据时第三车必须仍冲突（窗口过期不释放），实际 %v", err)
	}

	// 场景 3：证据过期（观测超 5min 可信窗）→ 同样保持占用，第三车仍冲突。
	stale := mk("stale")
	seedOccupancy(t, testURL, siteID, stale.resID, "clear")
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.device_occupancy SET observed_at=now()-interval '10 minutes'
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, stale.resID); err != nil {
		t.Fatalf("场景3 制造过期观测失败: %v", err)
	}
	if err := store.CompleteTaskExecution(ctx, siteID, stale.taskA, false, "b33-stale-evidence"); err != nil {
		t.Fatalf("场景3 任务终态提交失败: %v", err)
	}
	if err := conn.QueryRow(ctx,
		`SELECT state, coalesce(protection_reason,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id=$1`, stale.resvID).Scan(&state, &reason); err != nil {
		t.Fatalf("场景3 查询预约失败: %v", err)
	}
	if state != "OCCUPIED" || reason != "OBSERVATION_STALE" {
		t.Fatalf("场景3 过期证据必须保持占用并标记 OBSERVATION_STALE，实际 state=%s reason=%q", state, reason)
	}
	err = b33Commit(t, store, siteID, stale.taskC, stale.vehicleC, stale.resID, stale.cgID, stale.wpID, 1)
	if err == nil || !strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("场景3 证据过期时第三车必须仍冲突，实际 %v", err)
	}

	t.Logf("T3 基线证据：有证据释放→第三车获准；无证据/证据过期→窗口过期后仍冲突；耗时 %v",
		time.Since(start))
}
