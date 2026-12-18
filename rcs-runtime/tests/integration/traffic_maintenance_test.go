package integration

// 交通兜底维护集成测试（真 PG + bufconn Lua）：验证 worker tick 周期接入
// RevokeExpiredReservations / ResolveDeadlocks 的实际接线，覆盖等待超时回收、
// 死锁解除、资源释放、审计落库，以及重复周期下的幂等（不重复释放、不重复审计）。
// 未设置 RCS_TEST_PG_URL 时按 D03 约定跳过。

import (
	"context"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
)

// waitUntil 轮询条件直至成立或超时（交通维护为周期后台执行，需按时间收敛断言）。
func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("等待超时: %s", msg)
	}
}

// queryInt 执行单值整数查询（资源授权版本等断言）。
func queryInt(t *testing.T, testURL, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("查询整数失败: %v", err)
	}
	return n
}

// queryString 执行单值文本查询（资源授权状态等断言）。
func queryString(t *testing.T, testURL, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("查询文本失败: %v", err)
	}
	return s
}

// startMaintenanceWorker 以短周期启动带交通兜底维护的工作者。
func startMaintenanceWorker(t *testing.T, store *core.Store, sched *core.Scheduler) {
	t.Helper()
	luaClient := startLuaServer(t, []string{"site-a"})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond,
		MaintainInterval: 20 * time.Millisecond, MaintainTimeout: time.Second,
		Lua: luaClient,
	})
}

// TestWorkerMaintenanceRevokesExpired 等待超时回收：worker tick 周期撤销超窗且
// 无实占的未放行预约，释放资源授权并写审计；仍有效的预约不受影响；重复周期
// 不重复释放（授权版本只推进一次、不重复审计）。
func TestWorkerMaintenanceRevokesExpired(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedResourceAuth(t, testURL, "site-a", "road-exp", 1, "cg-exp")
	seedResourceAuth(t, testURL, "site-a", "road-keep", 1, "cg-keep")
	expired := seedReservation(t, testURL, "site-a", "dom-a", "road-exp", "T-EXP", "V-EXP",
		"RESERVED", time.Now().UTC().Add(-5*time.Minute), "WP-EXP")
	keep := seedReservation(t, testURL, "site-a", "dom-a", "road-keep", "T-KEEP", "V-KEEP",
		"RESERVED", time.Now().UTC().Add(5*time.Minute), "WP-KEEP")

	startMaintenanceWorker(t, store, sched)
	waitUntil(t, 5*time.Second, func() bool {
		return reservationStateOf(t, testURL, expired) == "RELEASED" &&
			queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id='site-a' AND action='traffic.revoke_expired' AND result='ok'`) >= 1
	}, "超窗未放行预约应被 worker 周期撤销并写审计")

	if got := reservationStateOf(t, testURL, keep); got != "RESERVED" {
		t.Fatalf("仍有效的预约不应被撤销: %s", got)
	}
	if n := activeReservationsOn(t, testURL, "road-exp"); n != 0 {
		t.Fatalf("撤销后资源仍有 %d 个有效预约", n)
	}
	if state := queryString(t, testURL,
		`SELECT state FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='road-exp'`); state != "RELEASED" {
		t.Fatalf("撤销后资源授权应置 RELEASED: %s", state)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.revoke_expired' AND result='ok'`); n != 1 {
		t.Fatalf("撤销审计应恰 1 条，实际 %d", n)
	}

	// 幂等：再经过多个维护周期，不应再次撤销同一预约或重复推进授权版本。
	version := queryInt(t, testURL,
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='road-exp'`)
	time.Sleep(150 * time.Millisecond)
	if got := queryInt(t, testURL,
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='road-exp'`); got != version {
		t.Fatalf("重复维护不应重复推进授权版本: %d → %d", version, got)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.revoke_expired' AND result='ok'`); n != 1 {
		t.Fatalf("重复维护不应重复审计，实际 %d 条", n)
	}
}

// TestWorkerMaintenanceResolvesDeadlock 死锁解除：worker 周期检测等待图闭环，
// 撤销闭环内未放行预约、清除等待边并释放资源授权；独立资源预约保持；审计落库；
// 重复周期不重复解除。
func TestWorkerMaintenanceResolvesDeadlock(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedDomain(t, testURL, "site-a", "dom-c")
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-B")
	seedResourceAuth(t, testURL, "site-a", "road-C", 1, "cg-C")
	ra := seedReservation(t, testURL, "site-a", "dom-a", "road-A", "holder-A", "V-HA",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-A")
	rb := seedReservation(t, testURL, "site-a", "dom-b", "road-B", "holder-B", "V-HB",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-B")
	// 独立资源预约不在闭环内，应保持。
	rc := seedReservation(t, testURL, "site-a", "dom-c", "road-C", "holder-C", "V-HC",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-C")
	if err := store.RecordWaitEdge(ctx, "site-a", "dom-a", "holder-A", "V-HA",
		"road-B", "holder-B", "V-HB", "capacity"); err != nil {
		t.Fatalf("记录等待边失败: %v", err)
	}
	if err := store.RecordWaitEdge(ctx, "site-a", "dom-b", "holder-B", "V-HB",
		"road-A", "holder-A", "V-HA", "capacity"); err != nil {
		t.Fatalf("记录等待边失败: %v", err)
	}

	startMaintenanceWorker(t, store, sched)
	waitUntil(t, 5*time.Second, func() bool {
		return reservationStateOf(t, testURL, ra) == "RELEASED" &&
			reservationStateOf(t, testURL, rb) == "RELEASED" &&
			queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id='site-a' AND action='traffic.resolve_deadlocks' AND result='ok'`) >= 1
	}, "等待闭环内未放行预约应被 worker 周期解除并写审计")

	if got := reservationStateOf(t, testURL, rc); got != "RESERVED" {
		t.Fatalf("独立资源预约不应被解除: %s", got)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.wait_edges
		 WHERE site_id='site-a' AND (waiter_task_id IN ('holder-A','holder-B')
		   OR blocker_task_id IN ('holder-A','holder-B'))`); n != 0 {
		t.Fatalf("解除后闭环等待边应清除，实际 %d 条", n)
	}
	for _, resourceID := range []string{"road-A", "road-B"} {
		if state := queryString(t, testURL,
			`SELECT state FROM rcs_core.resource_authorizations
			 WHERE site_id='site-a' AND physical_resource_id=$1`, resourceID); state != "RELEASED" {
			t.Fatalf("资源 %s 解除后应置 RELEASED: %s", resourceID, state)
		}
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.resolve_deadlocks' AND result='ok'`); n != 1 {
		t.Fatalf("死锁解除审计应恰 1 条，实际 %d", n)
	}

	// 幂等：等待图已清空，后续周期不再检测到闭环，不重复审计。
	time.Sleep(150 * time.Millisecond)
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic.resolve_deadlocks' AND result='ok'`); n != 1 {
		t.Fatalf("重复维护不应重复解除/审计，实际 %d 条", n)
	}
	if n := activeReservationsOn(t, testURL, "road-C"); n != 1 {
		t.Fatalf("独立资源预约应保持 1 条，实际 %d", n)
	}
}
