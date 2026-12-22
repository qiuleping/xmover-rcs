package integration

// V1.2 等待图第二步回归（真 PG）：ResolveDeadlocks 异构图（节点键 T:/C:）与
// 环分类处置（P-45 ②③④），以及 RCS_WAITGRAPH_CARGO_MODE 的 off/observe/enforce
// 三种模式口径（01 等待图扩展设计 §5、03 回归开关与验收矩阵 §2/§4）。
//
// 覆盖：
//   * off（默认）：只读 wait_edges 任务维度，CARGO_TRANSFER 行不进图，全部数据零变化；
//   * observe：构建异构图并记录 would-block（HeldBlocked/ProtectedHolders/WouldFreeze），
//     但不撤预约、不清边、不冻结（业务结果与 off 一致）；
//   * enforce：持货环不撤持货预约（只登记保护持有者与冻结域）、悬挂 CT 边只清边、
//     纯任务环沿用 V1.1 处置；新写入 TASK 边 *_ref_id 为空时按 COALESCE 兜底仍可成环。
//   * worker：审计增持货计数（heldBlocked/protectedHolders）与模式字段。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
)

// typedWaitEdge 是类型化等待边（第 3 步写入链路的产物形态，本步用种子行替代）。
type typedWaitEdge struct {
	ResourceID string
	Waiter     string
	WaiterID   string
	Blocker    string
	BlockerID  string
	// Custodian 是 CT 维度的当前推进方任务（可空，仅用于映射域与预约）。
	WaiterCustodian  string
	BlockerCustodian string
}

// seedTypedWaitEdge 写一条类型化等待边（模拟 RecordWaitEdgeRef 的产物）。
// TASK 维度同时写旧 task 投影列与 *_ref_id；CARGO_TRANSFER 维度只写 *_ref_id。
func seedTypedWaitEdge(t *testing.T, testURL, siteID, domainID string, e typedWaitEdge) {
	t.Helper()
	seedReservationCounter++
	edgeID := fmt.Sprintf("we-typed-%d-%d", time.Now().UnixNano(), seedReservationCounter)
	var waiterTask, blockerTask, waiterCustodian, blockerCustodian any
	if e.Waiter == "TASK" {
		waiterTask = e.WaiterID
	}
	if e.Blocker == "TASK" {
		blockerTask = e.BlockerID
	}
	if e.WaiterCustodian != "" {
		waiterCustodian = e.WaiterCustodian
	}
	if e.BlockerCustodian != "" {
		blockerCustodian = e.BlockerCustodian
	}
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.wait_edges
		 (edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_task_id,
		  reason, waiter_kind, waiter_ref_id, blocker_kind, blocker_ref_id,
		  waiter_custodian_task_id, blocker_custodian_task_id)
		 VALUES ($1,$2,$3,$4,$5,$6,'capacity',$7,$8,$9,$10,$11,$12)`,
		edgeID, siteID, domainID, waiterTask, e.ResourceID, blockerTask,
		e.Waiter, e.WaiterID, e.Blocker, e.BlockerID,
		waiterCustodian, blockerCustodian); err != nil {
		t.Fatalf("插入类型化等待边失败: %v", err)
	}
}

// cargoHoldCycle 是“平台被持货 + 两单互等”的种子形态（P-45 ②）：
//
//	T1 → C1（T1 等平台 plat-1，阻塞方是持货 cargoTransfer）
//	C1 → T2（C1 等 road-1，阻塞方是 T2）
//	T2 → T1（T2 等 road-9，阻塞方是 T1）
//
// 闭环：T1 → C1 → T2 → T1。
type cargoHoldCycle struct {
	HeldReservation string
	T1Reservation   string
	T2Reservation   string
}

// seedCargoHoldCycle 准备域、资源父行、三条预约与三条类型化等待边。
func seedCargoHoldCycle(t *testing.T, testURL, cargoTransferID string,
	holdWindowEnd time.Time) cargoHoldCycle {
	t.Helper()
	for _, domainID := range []string{"dom-hold", "dom-t1", "dom-t2"} {
		seedDomain(t, testURL, "site-a", domainID)
	}
	seedResourceAuth(t, testURL, "site-a", "plat-1", 1, "cg-hold")
	seedResourceAuth(t, testURL, "site-a", "road-1", 1, "cg-r1")
	seedResourceAuth(t, testURL, "site-a", "road-9", 1, "cg-r9")
	fixture := cargoHoldCycle{
		HeldReservation: seedHoldReservation(t, testURL, "site-a", "dom-hold", "plat-1", "",
			cargoTransferID, holdWindowEnd),
		T1Reservation: seedReservation(t, testURL, "site-a", "dom-t1", "road-9", "T1", "V1",
			"RESERVED", time.Now().UTC().Add(time.Minute), "WP-T1"),
		T2Reservation: seedReservation(t, testURL, "site-a", "dom-t2", "road-1", "T2", "V2",
			"RESERVED", time.Now().UTC().Add(time.Minute), "WP-T2"),
	}
	edges := []typedWaitEdge{
		{ResourceID: "plat-1", Waiter: "TASK", WaiterID: "T1", Blocker: "CARGO_TRANSFER",
			BlockerID: cargoTransferID, WaiterCustodian: "T1", BlockerCustodian: "T2"},
		{ResourceID: "road-1", Waiter: "CARGO_TRANSFER", WaiterID: cargoTransferID,
			Blocker: "TASK", BlockerID: "T2", WaiterCustodian: "T2", BlockerCustodian: "T2"},
		{ResourceID: "road-9", Waiter: "TASK", WaiterID: "T2", Blocker: "TASK", BlockerID: "T1"},
	}
	for _, e := range edges {
		seedTypedWaitEdge(t, testURL, "site-a", "dom-t1", e)
	}
	return fixture
}

// seedExtraCargoHoldCycle 再种一条与 seedCargoHoldCycle 节点集合完全不同的持货环
// （T3 → C2 → T4 → T3），用于验证“环成员变化才再次审计”。
func seedExtraCargoHoldCycle(t *testing.T, testURL, cargoTransferID string) cargoHoldCycle {
	t.Helper()
	for _, domainID := range []string{"dom-hold2", "dom-t3", "dom-t4"} {
		seedDomain(t, testURL, "site-a", domainID)
	}
	seedResourceAuth(t, testURL, "site-a", "plat-3", 1, "cg-hold2")
	seedResourceAuth(t, testURL, "site-a", "road-11", 1, "cg-r11")
	seedResourceAuth(t, testURL, "site-a", "road-19", 1, "cg-r19")
	fixture := cargoHoldCycle{
		HeldReservation: seedHoldReservation(t, testURL, "site-a", "dom-hold2", "plat-3", "",
			cargoTransferID, time.Now().UTC().Add(time.Minute)),
		T1Reservation: seedReservation(t, testURL, "site-a", "dom-t3", "road-19", "T3", "V3",
			"RESERVED", time.Now().UTC().Add(time.Minute), "WP-T3"),
		T2Reservation: seedReservation(t, testURL, "site-a", "dom-t4", "road-11", "T4", "V4",
			"RESERVED", time.Now().UTC().Add(time.Minute), "WP-T4"),
	}
	edges := []typedWaitEdge{
		{ResourceID: "plat-3", Waiter: "TASK", WaiterID: "T3", Blocker: "CARGO_TRANSFER",
			BlockerID: cargoTransferID, WaiterCustodian: "T3", BlockerCustodian: "T4"},
		{ResourceID: "road-11", Waiter: "CARGO_TRANSFER", WaiterID: cargoTransferID,
			Blocker: "TASK", BlockerID: "T4", WaiterCustodian: "T4", BlockerCustodian: "T4"},
		{ResourceID: "road-19", Waiter: "TASK", WaiterID: "T4", Blocker: "TASK", BlockerID: "T3"},
	}
	for _, e := range edges {
		seedTypedWaitEdge(t, testURL, "site-a", "dom-t3", e)
	}
	return fixture
}

// cargoBlockerEdgeCount 统计阻塞方为 CT 的等待边数（持货环可见性证据）。
func cargoBlockerEdgeCount(t *testing.T, testURL string) int {
	t.Helper()
	return queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.wait_edges
		 WHERE site_id='site-a' AND blocker_kind='CARGO_TRANSFER'`)
}

// waitEdgeTotal 统计站点等待边总数（清边断言）。
func waitEdgeTotal(t *testing.T, testURL string) int {
	t.Helper()
	return queryCount(t, testURL, `SELECT count(*) FROM rcs_core.wait_edges WHERE site_id='site-a'`)
}

// TestWaitGraphCargoOffIgnoresCargoNodes off（默认）口径：CARGO_TRANSFER 行不进图，
// 异构环不被检测，预约与等待边全部零变化（等价 V1.1，原 SQL 原分支）。
func TestWaitGraphCargoOffIgnoresCargoNodes(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	// 显式钉住 off，避免 RCS_TEST_WAITGRAPH_CARGO_MODE 对照回归影响本用例口径。
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoOff)
	if store.WaitGraphCargoMode() != core.WaitGraphCargoOff {
		t.Fatalf("显式配置后应为 off，实际 %q", store.WaitGraphCargoMode())
	}
	fx := seedCargoHoldCycle(t, testURL, "ct-off", time.Now().UTC().Add(time.Minute))

	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁检测失败: %v", err)
	}
	if len(res.Cycles) != 0 {
		t.Fatalf("off 下 CT 环不应进图: %+v", res.Cycles)
	}
	if res.Mode != core.WaitGraphCargoOff {
		t.Fatalf("结果应标记 off 模式，实际 %q", res.Mode)
	}
	if n := waitEdgeTotal(t, testURL); n != 3 {
		t.Fatalf("off 下等待边不应被清理，实际 %d 条", n)
	}
	if got := reservationStateOf(t, testURL, fx.HeldReservation); got != "RESERVED" {
		t.Fatalf("持货预约不应变化，实际 %s", got)
	}
	for _, id := range []string{fx.T1Reservation, fx.T2Reservation} {
		if got := reservationStateOf(t, testURL, id); got != "RESERVED" {
			t.Fatalf("off 下普通预约不应被撤销，实际 %s", got)
		}
	}
}

// TestCargoLiftHoldCycleDetected enforce 口径：T→C→T 异构环被判死锁（不静默超时），
// 输出持货保护持有者与冻结域，且环内任何预约都不被撤销。
func TestCargoLiftHoldCycleDetected(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	fx := seedCargoHoldCycle(t, testURL, "ct-1", time.Now().UTC().Add(time.Minute))

	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁检测失败: %v", err)
	}
	if len(res.Cycles) != 1 {
		t.Fatalf("应检测到 1 个异构环，实际 %+v", res.Cycles)
	}
	// 节点键为类型化形态：task 侧 T:<taskId>，持货侧 C:<cargoTransferId>。
	joined := strings.Join(res.Cycles[0], ",")
	for _, node := range []string{"T:T1", "C:ct-1", "T:T2"} {
		if !strings.Contains(joined, node) {
			t.Fatalf("环内应含节点 %s，实际 %s", node, joined)
		}
	}
	if len(res.HeldBlocked) != 1 {
		t.Fatalf("应登记 1 个持货保护环，实际 %v", res.HeldBlocked)
	}
	if len(res.ProtectedHolders) != 1 || res.ProtectedHolders[0] != "ct-1" {
		t.Fatalf("受保护持有者应恰为 ct-1，实际 %v", res.ProtectedHolders)
	}
	if len(res.Frozen) != 1 || res.Frozen[0] != "dom-hold" {
		t.Fatalf("应冻结持货所在域 dom-hold，实际 %v", res.Frozen)
	}
	// 冻结落库即“拒绝新受理/新放行”的生效方式（调度侧按域 state 判定）。
	if got := queryString(t, testURL,
		`SELECT state FROM rcs_core.scheduling_domains WHERE domain_id='dom-hold'`); got != "frozen" {
		t.Fatalf("持货域应被冻结（拒绝新受理），实际 %s", got)
	}
	// 幂等：再跑一轮不重复推进派发代次。
	frozenEpoch := queryInt(t, testURL,
		`SELECT dispatch_epoch FROM rcs_core.scheduling_domains WHERE domain_id='dom-hold'`)
	if _, err := store.ResolveDeadlocks(ctx, "site-a"); err != nil {
		t.Fatalf("第二轮死锁检测失败: %v", err)
	}
	if got := queryInt(t, testURL,
		`SELECT dispatch_epoch FROM rcs_core.scheduling_domains WHERE domain_id='dom-hold'`); got != frozenEpoch {
		t.Fatalf("重复检测不应重复推进派发代次: %d → %d", frozenEpoch, got)
	}
	// P-45 ③：持货预约仍活跃，环内普通预约也不撤（持货环整环不撤）。
	if got := reservationStateOf(t, testURL, fx.HeldReservation); got != "RESERVED" {
		t.Fatalf("持货预约不得被撤销，实际 %s", got)
	}
	if got := queryString(t, testURL,
		`SELECT hold_state FROM rcs_core.resource_reservations WHERE reservation_id=$1`,
		fx.HeldReservation); got != "CARGO_HELD" {
		t.Fatalf("持货标记不得被清除，实际 %q", got)
	}
	if len(res.Revoked) != 0 {
		t.Fatalf("持货环不应撤销任何预约，实际 %v", res.Revoked)
	}
	for _, id := range []string{fx.T1Reservation, fx.T2Reservation} {
		if got := reservationStateOf(t, testURL, id); got != "RESERVED" {
			t.Fatalf("环内普通预约不应被撤销，实际 %s", got)
		}
	}
	// 环保留可见（等待边不在本步清除，交由持货释放事务清理）。
	if n := cargoBlockerEdgeCount(t, testURL); n != 1 {
		t.Fatalf("持货环的 CT 阻塞边应保留 1 条，实际 %d", n)
	}
}

// TestCargoLiftHoldOverWindow 持货超窗：ResolveDeadlocks 与 RevokeExpiredReservations
// 都不撤销持货预约，资源仍计容量（P-45 ⑤、25 §5.1-2）。
func TestCargoLiftHoldOverWindow(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	fx := seedCargoHoldCycle(t, testURL, "ct-exp", time.Now().UTC().Add(-10*time.Minute))

	if _, err := store.ResolveDeadlocks(ctx, "site-a"); err != nil {
		t.Fatalf("死锁检测失败: %v", err)
	}
	if got := reservationStateOf(t, testURL, fx.HeldReservation); got != "RESERVED" {
		t.Fatalf("持货超窗不得被死锁处置撤销，实际 %s", got)
	}
	revoked, err := store.RevokeExpiredReservations(ctx, "site-a")
	if err != nil {
		t.Fatalf("超窗撤销失败: %v", err)
	}
	// T1/T2 的预约窗口仍在未来，故这里期望 0；关键断言是持货行不变。
	if revoked != 0 {
		t.Fatalf("窗口内普通预约不应被撤销，实际 %d 条", revoked)
	}
	if got := reservationStateOf(t, testURL, fx.HeldReservation); got != "RESERVED" {
		t.Fatalf("持货超窗不得被超窗撤销，实际 %s", got)
	}
	// 持货行仍是活跃保护态（容量水位口径由 ActiveResourceCapacity 单独承载，
	// 见 01 §6 第 4 条；本步不改容量查询）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE physical_resource_id='plat-1' AND state='RESERVED' AND hold_state='CARGO_HELD'`); n != 1 {
		t.Fatalf("持货行应保持活跃保护态，实际 %d", n)
	}
}

// TestCargoLiftObserveNoBlock observe 口径：异构图与持货环照常检测并记录 would-block，
// 但不撤预约、不清边、不冻结（业务结果与 off 一致）。
func TestCargoLiftObserveNoBlock(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoObserve)
	fx := seedCargoHoldCycle(t, testURL, "ct-obs", time.Now().UTC().Add(time.Minute))

	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁检测失败: %v", err)
	}
	if res.Mode != core.WaitGraphCargoObserve {
		t.Fatalf("结果应标记 observe 模式，实际 %q", res.Mode)
	}
	if len(res.Cycles) != 1 || len(res.HeldBlocked) != 1 {
		t.Fatalf("observe 仍应检测并登记持货环: cycles=%v held=%v", res.Cycles, res.HeldBlocked)
	}
	if len(res.ProtectedHolders) != 1 || res.ProtectedHolders[0] != "ct-obs" {
		t.Fatalf("observe 应记录受保护持有者，实际 %v", res.ProtectedHolders)
	}
	if len(res.Frozen) != 0 {
		t.Fatalf("observe 不得冻结域，实际 %v", res.Frozen)
	}
	if len(res.WouldFreeze) != 1 || res.WouldFreeze[0] != "dom-hold" {
		t.Fatalf("observe 应记录 would-freeze 域，实际 %v", res.WouldFreeze)
	}
	if len(res.Revoked) != 0 {
		t.Fatalf("observe 不得撤销预约，实际 %v", res.Revoked)
	}
	for _, id := range []string{fx.HeldReservation, fx.T1Reservation, fx.T2Reservation} {
		if got := reservationStateOf(t, testURL, id); got != "RESERVED" {
			t.Fatalf("observe 下预约不应变化，实际 %s", got)
		}
	}
	if n := waitEdgeTotal(t, testURL); n != 3 {
		t.Fatalf("observe 下等待边不应被清理，实际 %d 条", n)
	}
}

// TestCargoLiftDanglingEdgeCleared enforce 口径：持货已释放但边未清（悬挂边）时只清边，
// 不撤预约、不冻结（P-45 ④）；observe 下则只记录 would-clear。
func TestCargoLiftDanglingEdgeCleared(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-t1")
	// 一条已释放的持货预约（hold_state 必须先清，0032 的 CHECK 不允许持货直接 RELEASED）。
	released := seedHoldReservation(t, testURL, "site-a", "dom-t1", "plat-2", "", "ct-gone",
		time.Now().UTC().Add(-time.Minute))
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET hold_state='', state='RELEASED', released_at=now() WHERE reservation_id=$1`,
		released); err != nil {
		t.Fatalf("释放持货预约失败: %v", err)
	}
	// 残留悬挂环：T1 ↔ C:ct-gone。
	seedTypedWaitEdge(t, testURL, "site-a", "dom-t1", typedWaitEdge{
		ResourceID: "plat-2", Waiter: "TASK", WaiterID: "T1", Blocker: "CARGO_TRANSFER",
		BlockerID: "ct-gone", WaiterCustodian: "T1", BlockerCustodian: "T1"})
	seedTypedWaitEdge(t, testURL, "site-a", "dom-t1", typedWaitEdge{
		ResourceID: "road-9", Waiter: "CARGO_TRANSFER", WaiterID: "ct-gone",
		Blocker: "TASK", BlockerID: "T1", WaiterCustodian: "T1"})

	// observe：只记录，不清边。
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoObserve)
	obs, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("observe 死锁检测失败: %v", err)
	}
	if len(obs.HeldBlocked) != 0 {
		t.Fatalf("无活跃持货不应登记持货保护环，实际 %v", obs.HeldBlocked)
	}
	if len(obs.WouldClearCargoEdges) != 1 || obs.WouldClearCargoEdges[0] != "ct-gone" {
		t.Fatalf("observe 应记录待清理的悬挂 CT 节点，实际 %v", obs.WouldClearCargoEdges)
	}
	if n := waitEdgeTotal(t, testURL); n != 2 {
		t.Fatalf("observe 下悬挂边不应被清理，实际 %d 条", n)
	}

	// enforce：只清边，不撤预约、不冻结。
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("enforce 死锁检测失败: %v", err)
	}
	if len(res.HeldBlocked) != 0 || len(res.Revoked) != 0 || len(res.Frozen) != 0 {
		t.Fatalf("悬挂边只清边: held=%v revoked=%v frozen=%v", res.HeldBlocked, res.Revoked, res.Frozen)
	}
	if n := waitEdgeTotal(t, testURL); n != 0 {
		t.Fatalf("悬挂 CT 边应被清理，实际剩余 %d 条", n)
	}
}

// TestWaitGraphCargoEnforceTaskCycleUnchanged enforce 下纯任务环沿用 V1.1 处置：
// 新写入的 TASK 边 *_ref_id 为空（RecordWaitEdge 只写旧列），读图按 COALESCE 兜底
// 仍能成环、撤预约、清边。
func TestWaitGraphCargoEnforceTaskCycleUnchanged(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-B")
	ra := seedReservation(t, testURL, "site-a", "dom-a", "road-A", "holder-A", "V-HA",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-A")
	rb := seedReservation(t, testURL, "site-a", "dom-b", "road-B", "holder-B", "V-HB",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-B")
	// 旧写入路径（不写 kind/ref），验证 *_ref_id 为空时 COALESCE 兜底。
	for _, e := range []struct{ waiter, resource, blocker string }{
		{"holder-A", "road-B", "holder-B"},
		{"holder-B", "road-A", "holder-A"},
	} {
		if err := store.RecordWaitEdge(ctx, "site-a", "dom-a", e.waiter, "",
			e.resource, e.blocker, "", "capacity"); err != nil {
			t.Fatalf("记录等待边失败: %v", err)
		}
	}

	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁检测失败: %v", err)
	}
	if len(res.Cycles) != 1 {
		t.Fatalf("ref_id 为空时仍应检测到闭环（COALESCE 兜底），实际 %+v", res.Cycles)
	}
	if got := strings.Join(res.Cycles[0], ","); !strings.Contains(got, "T:holder-A") {
		t.Fatalf("enforce 下 Cycles 应为类型化节点键，实际 %s", got)
	}
	if len(res.Revoked) != 2 {
		t.Fatalf("闭环内两条未放行预约都应撤销，实际 %v", res.Revoked)
	}
	for _, id := range []string{ra, rb} {
		if got := reservationStateOf(t, testURL, id); got != "RELEASED" {
			t.Fatalf("闭环内未放行预约应被撤销，实际 %s", got)
		}
	}
	if n := waitEdgeTotal(t, testURL); n != 0 {
		t.Fatalf("撤销后闭环等待边应清除，实际 %d 条", n)
	}
}

// TestWorkerWaitGraphCargoHoldAudit worker 接线：持货环只告警与审计、不撤持货，
// 审计详情含 heldBlocked / protectedHolders 与模式字段（03 §4 观测口径）。
func TestWorkerWaitGraphCargoHoldAudit(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	fx := seedCargoHoldCycle(t, testURL, "ct-worker", time.Now().UTC().Add(time.Minute))

	startMaintenanceWorker(t, store, sched)
	waitUntil(t, 5*time.Second, func() bool {
		return queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id='site-a' AND action='traffic.resolve_deadlocks' AND result='ok'`) >= 1
	}, "持货环应被 worker 周期检测并写审计")

	detail := queryString(t, testURL,
		`SELECT detail FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.resolve_deadlocks' AND result='ok'
		 ORDER BY occurred_at DESC LIMIT 1`)
	for _, want := range []string{
		`"heldBlocked": 1`, `"protectedHolders": 1`, `"waitGraphCargoMode": "enforce"`,
		`"dom-hold"`,
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("审计详情应含 %s，实际 %s", want, detail)
		}
	}
	// 持货预约在整个周期内保持活跃且保护标记不丢。
	time.Sleep(150 * time.Millisecond)
	if got := reservationStateOf(t, testURL, fx.HeldReservation); got != "RESERVED" {
		t.Fatalf("worker 周期不得撤销持货预约，实际 %s", got)
	}
	if got := queryString(t, testURL,
		`SELECT hold_state FROM rcs_core.resource_reservations WHERE reservation_id=$1`,
		fx.HeldReservation); got != "CARGO_HELD" {
		t.Fatalf("worker 周期不得清除持货标记，实际 %q", got)
	}
}

// TestCargoLiftHoldDomainAutoUnfreeze enforce 口径：持货环消失（持货释放、悬挂边清掉）
// 后自动解冻该域，解冻审计恰 1 条；冻结台账也只建一次，不随周期重复。
func TestCargoLiftHoldDomainAutoUnfreeze(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	fx := seedCargoHoldCycle(t, testURL, "ct-unfreeze", time.Now().UTC().Add(time.Minute))

	startMaintenanceWorker(t, store, sched)
	waitUntil(t, 5*time.Second, func() bool {
		return queryString(t, testURL,
			`SELECT state FROM rcs_core.scheduling_domains WHERE domain_id='dom-hold'`) == "frozen" &&
			queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id='site-a' AND action='traffic.hold_domain_frozen'`) == 1
	}, "持货环应先冻结该域并只建一次冻结台账")

	// 持货释放：先清 hold_state 再 RELEASED（0032 CHECK 要求同语句清标记）。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_reservations
		 SET hold_state='', state='RELEASED', released_at=now() WHERE reservation_id=$1`,
		fx.HeldReservation); err != nil {
		t.Fatalf("释放持货预约失败: %v", err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		return queryString(t, testURL,
			`SELECT state FROM rcs_core.scheduling_domains WHERE domain_id='dom-hold'`) == "active" &&
			queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id='site-a' AND action='traffic.hold_domain_unfrozen'`) == 1
	}, "持货环消失后应自动解冻该域并只记一条解冻审计")

	// 幂等：再经过多个维护周期，不重复解冻、不重复审计。
	time.Sleep(300 * time.Millisecond)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.hold_domain_unfrozen'`); n != 1 {
		t.Fatalf("解冻审计应恰 1 条，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.hold_domain_frozen'`); n != 1 {
		t.Fatalf("冻结台账应恰 1 条，实际 %d 条", n)
	}
}

// TestWorkerDeadlockAuditDedup 重复审计收敛：同域同环（节点集合归一化）每周期只记一次，
// 环成员变化（新增一条不同节点的持货环）才再记一次。
func TestWorkerDeadlockAuditDedup(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	store.ConfigureWaitGraphCargo(core.WaitGraphCargoEnforce)
	seedCargoHoldCycle(t, testURL, "ct-dedup", time.Now().UTC().Add(time.Minute))

	startMaintenanceWorker(t, store, sched)
	deadlockAudits := func() int {
		return queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id='site-a' AND action='traffic.resolve_deadlocks' AND result='ok'`)
	}
	waitUntil(t, 5*time.Second, func() bool { return deadlockAudits() >= 1 }, "首次检出持货环应写审计")
	// 同一闭环跨多个维护周期只记一次。
	time.Sleep(300 * time.Millisecond)
	if n := deadlockAudits(); n != 1 {
		t.Fatalf("同域同环重复周期应只记 1 条审计，实际 %d 条", n)
	}

	// 环成员变化：新增一条节点集合不同的持货环 → 视为新事件再记一次。
	seedExtraCargoHoldCycle(t, testURL, "ct-dedup-2")
	waitUntil(t, 5*time.Second, func() bool { return deadlockAudits() == 2 }, "环成员变化应再记一条审计")
	time.Sleep(300 * time.Millisecond)
	if n := deadlockAudits(); n != 2 {
		t.Fatalf("环成员稳定后应仍为 2 条审计，实际 %d 条", n)
	}
}

// TestParseWaitGraphCargoMode 开关解析：空值与 off 等价，取值大小写不敏感，
// 非法值启动报错（避免拼写错误静默降级为观察模式）。
func TestParseWaitGraphCargoMode(t *testing.T) {
	cases := []struct {
		raw  string
		want core.WaitGraphCargoMode
	}{
		{"", core.WaitGraphCargoOff},
		{"off", core.WaitGraphCargoOff},
		{" OFF ", core.WaitGraphCargoOff},
		{"observe", core.WaitGraphCargoObserve},
		{"Enforce", core.WaitGraphCargoEnforce},
	}
	for _, c := range cases {
		got, err := core.ParseWaitGraphCargoMode(c.raw)
		if err != nil || got != c.want {
			t.Fatalf("解析 %q 期望 %q，实际 %q err=%v", c.raw, c.want, got, err)
		}
	}
	if _, err := core.ParseWaitGraphCargoMode("enforced"); err == nil {
		t.Fatalf("非法取值应报错")
	}
}
