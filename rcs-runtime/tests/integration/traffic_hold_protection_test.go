package integration

// 等待图第一步回归（真 PG）：迁移 0032 的类型化持有者维度与持货保护标记，
// 以及“任何处置都不得撤销 CARGO_HELD 预约”的三层护栏中的 SQL 层与约束层。
//
// 覆盖（01 等待图扩展设计 §3、§5.3、§6）：
//   * 结构层：wait_edges 六个新列、kind 枚举与等待方身份约束、两个类型化索引；
//     resource_reservations 的 cargo_transfer_id/hold_state、两个 CHECK 与持货索引。
//   * 效果层：持货预约超窗不被 RevokeExpiredReservations 撤销，且其父授权不因
//     同资源普通预约被撤销而误置 RELEASED（活跃计数持续计持货容量）。
//   * 效果层：死锁撤销 SQL 的硬编码护栏对持货预约同样不生效（持货行保持活跃）。
//   * 约束层：持货不得直接置 RELEASED（必须先清 hold_state）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// seedHoldReservation 插入一条货物持有预约（hold_state='CARGO_HELD'）：
// 无车、无推进任务，仅 cargo_transfer_id 标识持货方（P-45 的种子形态）。
func seedHoldReservation(t *testing.T, testURL, siteID, domainID, resourceID, taskID,
	cargoTransferID string, windowEnd time.Time) string {
	t.Helper()
	seedReservationCounter++
	reservationID := fmt.Sprintf("res-hold-%d-%d", time.Now().UnixNano(), seedReservationCounter)
	var task any
	if taskID != "" {
		task = taskID
	}
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id, state,
		  cargo_transfer_id, hold_state)
		 VALUES ($1,$2,$3,$4,'cg-hold',$5,NULL,1,now()-interval '10 minutes',$6,'WP-HOLD',
		         'RESERVED',$7,'CARGO_HELD')`,
		reservationID, siteID, domainID, resourceID, task, windowEnd,
		cargoTransferID); err != nil {
		t.Fatalf("插入持货预约失败: %v", err)
	}
	return reservationID
}

// TestWaitGraph0032Schema 结构断言：0032 新增列、默认值、约束与索引全部就位。
func TestWaitGraph0032Schema(t *testing.T) {
	ctx := context.Background()
	_, _, testURL := startScheduler(t, "site-a")
	conn := pgxMustConn(t, testURL)

	// 列与默认值：kind 默认 TASK（存量行与旧写入路径等价），其余新列可空。
	cases := []struct {
		table, column string
		notNull       bool
		defaultExpr   string
	}{
		{"wait_edges", "waiter_kind", true, "'TASK'"},
		{"wait_edges", "waiter_ref_id", false, ""},
		{"wait_edges", "blocker_kind", true, "'TASK'"},
		{"wait_edges", "blocker_ref_id", false, ""},
		{"wait_edges", "waiter_custodian_task_id", false, ""},
		{"wait_edges", "blocker_custodian_task_id", false, ""},
		{"resource_reservations", "cargo_transfer_id", false, ""},
		{"resource_reservations", "hold_state", true, "''"},
	}
	for _, c := range cases {
		var isNullable, colDefault string
		if err := conn.QueryRow(ctx,
			`SELECT is_nullable, coalesce(column_default,'') FROM information_schema.columns
			 WHERE table_schema='rcs_core' AND table_name=$1 AND column_name=$2`,
			c.table, c.column).Scan(&isNullable, &colDefault); err != nil {
			t.Fatalf("查询列 %s.%s 失败: %v", c.table, c.column, err)
		}
		if c.notNull && isNullable != "NO" {
			t.Errorf("%s.%s 应为 NOT NULL，实际 %s", c.table, c.column, isNullable)
		}
		if !c.notNull && isNullable != "YES" {
			t.Errorf("%s.%s 应为可空，实际 %s", c.table, c.column, isNullable)
		}
		if c.defaultExpr != "" {
			// information_schema 会把默认值渲染成 'TASK'::text 形态，去掉类型转换再比较。
			if got := strings.TrimSuffix(colDefault, "::text"); got != c.defaultExpr {
				t.Errorf("%s.%s 默认值 %q，期望 %q", c.table, c.column, got, c.defaultExpr)
			}
		}
	}

	// 约束与索引就位。
	for _, name := range []string{
		"wait_edges_waiter_kind_chk", "wait_edges_blocker_kind_chk", "wait_edges_waiter_ref_chk",
	} {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM pg_constraint
			 WHERE conname=$1 AND conrelid='rcs_core.wait_edges'::regclass`, name).Scan(&n); err != nil {
			t.Fatalf("查询约束 %s 失败: %v", name, err)
		}
		if n != 1 {
			t.Errorf("wait_edges 缺少约束 %s", name)
		}
	}
	for _, name := range []string{
		"resource_reservations_hold_state_chk", "resource_reservations_cargo_held_chk",
	} {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM pg_constraint
			 WHERE conname=$1 AND conrelid='rcs_core.resource_reservations'::regclass`, name).Scan(&n); err != nil {
			t.Fatalf("查询约束 %s 失败: %v", name, err)
		}
		if n != 1 {
			t.Errorf("resource_reservations 缺少约束 %s", name)
		}
	}
	for _, name := range []string{
		"wait_edges_waiter_ref_idx", "wait_edges_blocker_ref_idx", "resource_reservations_cargo_hold_idx",
	} {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM pg_indexes
			 WHERE schemaname='rcs_core' AND indexname=$1`, name).Scan(&n); err != nil {
			t.Fatalf("查询索引 %s 失败: %v", name, err)
		}
		if n != 1 {
			t.Errorf("缺少索引 %s", name)
		}
	}

	// 新版写入路径的兼容性：不写 kind/ref 的等待边仍可插入，kind 落到 TASK 投影。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.wait_edges
		 (edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_task_id, reason)
		 VALUES ('edge-legacy','site-a','dom-a','task-a','RES-1','task-b','capacity')`); err != nil {
		t.Fatalf("旧形态等待边应可插入: %v", err)
	}
	if got := queryString(t, testURL,
		`SELECT waiter_kind || '/' || coalesce(blocker_kind,'') FROM rcs_core.wait_edges
		 WHERE edge_id='edge-legacy'`); got != "TASK/TASK" {
		t.Fatalf("旧形态等待边 kind 应默认为 TASK/TASK，实际 %q", got)
	}

	// 约束：等待方身份缺失（task 与 ref 都为空）必须被拒绝。
	_, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.wait_edges
		 (edge_id, site_id, domain_id, waiter_task_id, resource_id)
		 VALUES ('edge-bad','site-a','dom-a',NULL,'RES-1')`)
	if !isCheckViolation(err, "wait_edges_waiter_ref_chk") {
		t.Fatalf("等待方身份缺失应触发 wait_edges_waiter_ref_chk，实际 %v", err)
	}
}

// TestHoldReservationNotRevokedByWindow 持货超窗不被撤销，且同资源的清理按
// “持货持续计容量”保留父授权（不置 RELEASED、不推进授权版本）。
func TestHoldReservationNotRevokedByWindow(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedResourceAuth(t, testURL, "site-a", "plat-hold", 1, "cg-hold")
	// 资源父行先置为占用态：若清理把活跃数算成 0，会把它改写成 RELEASED 并推进版本，
	// 因此这两个断言就是“持货持续计容量”的判别信号。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='RESERVED'
		 WHERE site_id='site-a' AND physical_resource_id='plat-hold'`); err != nil {
		t.Fatalf("初始化资源父行状态失败: %v", err)
	}
	// 同一资源上：一条过期的普通预约（应被撤销）与一条过期的持货预约（必须保留）。
	expired := seedReservation(t, testURL, "site-a", "dom-a", "plat-hold", "T-EXP", "V-EXP",
		"RESERVED", time.Now().UTC().Add(-5*time.Minute), "WP-EXP")
	held := seedHoldReservation(t, testURL, "site-a", "dom-a", "plat-hold", "", "ct-1",
		time.Now().UTC().Add(-5*time.Minute))

	revoked, err := store.RevokeExpiredReservations(ctx, "site-a")
	if err != nil {
		t.Fatalf("超窗撤销失败: %v", err)
	}
	if revoked != 1 {
		t.Fatalf("应只撤销 1 条普通预约，实际 %d", revoked)
	}
	if got := reservationStateOf(t, testURL, expired); got != "RELEASED" {
		t.Fatalf("普通超窗预约应被撤销，实际 %s", got)
	}
	if got := reservationStateOf(t, testURL, held); got != "RESERVED" {
		t.Fatalf("持货预约不得因超窗被撤销，实际 %s", got)
	}
	// 活跃计数把持货视为持续占用：父授权不得被清理为 RELEASED。
	if state := queryString(t, testURL,
		`SELECT state FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='plat-hold'`); state != "RESERVED" {
		t.Fatalf("持货仍在位时父授权不应被清理，期望 RESERVED，实际 %s", state)
	}
	if ver := queryInt(t, testURL,
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='plat-hold'`); ver != 1 {
		t.Fatalf("持货仍在位时不应推进授权版本，实际 %d", ver)
	}
}

// TestHoldReservationNotRevokedByDeadlock 死锁撤销 SQL 的持货护栏：环内持货预约
// 保持活跃，只撤销环内普通未放行预约（本步不改图，仅验证 SQL 层纵深防御）。
func TestHoldReservationNotRevokedByDeadlock(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-B")
	held := seedHoldReservation(t, testURL, "site-a", "dom-a", "road-A", "holder-A", "ct-2",
		time.Now().UTC().Add(time.Minute))
	plain := seedReservation(t, testURL, "site-a", "dom-b", "road-B", "holder-B", "V-HB",
		"RESERVED", time.Now().UTC().Add(time.Minute), "WP-B")
	// 双向等待：holder-A → holder-B → holder-A 构成闭环。
	edges := []struct{ waiter, resource, blocker string }{
		{"holder-A", "road-A", "holder-B"},
		{"holder-B", "road-B", "holder-A"},
	}
	for _, e := range edges {
		if err := store.RecordWaitEdge(ctx, "site-a", "dom-a", e.waiter, "",
			e.resource, e.blocker, "", "capacity"); err != nil {
			t.Fatalf("记录等待边失败: %v", err)
		}
	}

	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁解除失败: %v", err)
	}
	if len(res.Cycles) == 0 {
		t.Fatalf("应检测到等待闭环")
	}
	if got := reservationStateOf(t, testURL, held); got != "RESERVED" {
		t.Fatalf("持货预约不得被死锁撤销，实际 %s", got)
	}
	if got := reservationStateOf(t, testURL, plain); got != "RELEASED" {
		t.Fatalf("环内普通未放行预约应被撤销，实际 %s", got)
	}
	if len(res.Revoked) != 1 || res.Revoked[0] != plain {
		t.Fatalf("撤销清单应恰为普通预约 %s，实际 %v", plain, res.Revoked)
	}
}

// TestHoldReservationReleaseRequiresClearingHold 约束层：持货不得直接置 RELEASED，
// 释放必须先在同一语句/事务内清 hold_state。
func TestHoldReservationReleaseRequiresClearingHold(t *testing.T) {
	ctx := context.Background()
	_, _, testURL := startScheduler(t, "site-a")
	conn := pgxMustConn(t, testURL)
	held := seedHoldReservation(t, testURL, "site-a", "dom-a", "plat-hold", "", "ct-3",
		time.Now().UTC().Add(time.Minute))

	_, err := conn.Exec(ctx,
		`UPDATE rcs_core.resource_reservations SET state='RELEASED', released_at=now()
		 WHERE reservation_id=$1`, held)
	if !isCheckViolation(err, "resource_reservations_cargo_held_chk") {
		t.Fatalf("持货直接置 RELEASED 应触发 resource_reservations_cargo_held_chk，实际 %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET hold_state='', state='RELEASED', released_at=now()
		 WHERE reservation_id=$1`, held); err != nil {
		t.Fatalf("同一语句先清持货标记再释放应成功: %v", err)
	}
}

// isCheckViolation 判断错误是否为指定约束的 CHECK 违规（SQLSTATE 23514）。
func isCheckViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514" && pgErr.ConstraintName == constraint
}
