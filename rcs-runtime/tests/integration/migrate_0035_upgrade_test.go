package integration

// 0035 迁移回归（真 PostgreSQL）：两张接管表按 takeover_id 收敛。
//
// 覆盖：
//   1. 结构：`manual_takeovers` 增补 `stop_point_id`（仅 CARGO_DROP 可用）、
//      控制台未收尾唯一索引与 CARGO_DROP 永久唯一索引并存、旧表冻结但仍可查；
//   2. 回填：0033 存量行按 takeover_id 原值迁入，kind/forced/state/reason/
//      cargo_id/position_node/stop_point_id/created_at 逐列保真，系统身份与
//      operation_id 可重算；
//   3. 幂等：迁移重复执行不产生重复行（回填按 takeover_id 去重）；
//   4. 回滚：文件头给出的回滚 SQL 可执行，执行后可重新应用本迁移且数据回到
//      合并后状态（旧表原始行不丢）。
//
// 本用例不依赖 0036（删旧表）——0035 只冻结旧表，删除在后续迁移。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

const m0035Migration = "0035_merge_cargo_drop_takeovers.sql"

// m0035BaseDir 复制 core 迁移目录并排除 0035，得到“合并前”基线。
func m0035BaseDir(t *testing.T) string {
	t.Helper()
	src := filepath.Join(migrateRoot(t), "migrations", "core")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("读取 core 迁移目录失败: %v", err)
	}
	dst := t.TempDir()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") || name == m0035Migration {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatalf("读取迁移 %s 失败: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			t.Fatalf("写入基线迁移 %s 失败: %v", name, err)
		}
	}
	return dst
}

// m0035MigrateReal 应用真实 core 目录（含 0035）的增量迁移。
func m0035MigrateReal(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	if err := store.Migrate(context.Background(), postgres.WrapConn(conn), "core",
		filepath.Join(migrateRoot(t), "migrations", "core")); err != nil {
		t.Fatalf("应用真实 core 迁移失败: %v", err)
	}
}

// m0035SeedTask 写入任务行（待落货工单与接管工单的外键目标）。
func m0035SeedTask(t *testing.T, conn *pgx.Conn, siteID, taskID string) {
	t.Helper()
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class,
		  request_digest, program, wms_state, wms_station, wms_layer, wms_op_time)
		 VALUES ($1,$2,'wms','EXT-'||$1,11,2,'digest','{}'::jsonb,'cancel','P-01',1,now())`,
		taskID, siteID); err != nil {
		t.Fatalf("写任务 %s 失败: %v", taskID, err)
	}
}

// m0035SeedCargoDrop 写一行 0033 待落货工单。
func m0035SeedCargoDrop(t *testing.T, conn *pgx.Conn, siteID, takeoverID, taskID,
	state, cargoID string) {
	t.Helper()
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.cargo_drop_takeovers
		 (takeover_id, site_id, task_id, cargo_id, position_node, stop_point_id, state, reason,
		  created_at, updated_at)
		 VALUES ($1,$2,$3,$4,'WP-7','WP-7',$5,'D23_CARGO_CANCEL',
		         '2026-12-01 08:00:00+08','2026-12-01 09:00:00+08')`,
		takeoverID, siteID, taskID, cargoID, state); err != nil {
		t.Fatalf("写 0033 待落货工单 %s 失败: %v", takeoverID, err)
	}
}

// m0035SeedManual 写一行控制台接管工单（合并前只有 FORCED/ASSIST）。
func m0035SeedManual(t *testing.T, conn *pgx.Conn, siteID, takeoverID, taskID,
	kind, state string) {
	t.Helper()
	forced := kind == "FORCED"
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.manual_takeovers
		 (takeover_id, site_id, task_id, kind, forced, state, reason, created_by, operation_id)
		 VALUES ($1,$2,$3,$4,$5,$6,'现场人工接管','alice',$7)`,
		takeoverID, siteID, taskID, kind, forced, state, "op-"+takeoverID); err != nil {
		t.Fatalf("写控制台接管工单 %s 失败: %v", takeoverID, err)
	}
}

// m0035Count 读取计数。
func m0035Count(t *testing.T, conn *pgx.Conn, query string, args ...any) int {
	t.Helper()
	var v int
	if err := conn.QueryRow(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("计数查询失败: %v\nSQL: %s", err, query)
	}
	return v
}

// m0035Reload 删除 0035 版本记录并重跑迁移（验证可重复执行与回滚后重放）。
func m0035Reload(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	if _, err := conn.Exec(context.Background(),
		`DELETE FROM rcs_meta.schema_migrations WHERE domain='core' AND name=$1`,
		m0035Migration); err != nil {
		t.Fatalf("删除 0035 迁移记录失败: %v", err)
	}
	m0035MigrateReal(t, conn)
}

// TestMigrate0035MergeBackfill 回填保真 + 索引收敛 + 可重复执行。
func TestMigrate0035MergeBackfill(t *testing.T) {
	ctx := context.Background()
	url := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, url)
	site := "site-0035"

	// 基线：0035 之前（含 0033/0034）。
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", m0035BaseDir(t)); err != nil {
		t.Fatalf("应用 0035 前置迁移失败: %v", err)
	}
	for _, taskID := range []string{"t-a", "t-b", "t-c", "t-d"} {
		m0035SeedTask(t, conn, site, taskID)
	}
	m0035SeedCargoDrop(t, conn, site, "cd-a", "t-a", "PENDING", "C-A")
	m0035SeedCargoDrop(t, conn, site, "cd-b", "t-b", "SETTLED", "C-B")
	// t-c：并存期同任务既有未收尾 ASSIST、又有待落货工单（合并前两表不互斥）。
	m0035SeedManual(t, conn, site, "mt-c", "t-c", "ASSIST", "PENDING")
	m0035SeedCargoDrop(t, conn, site, "cd-c", "t-c", "PENDING", "C-C")
	// t-d：终态 ASSIST + 已确认待落货。
	m0035SeedManual(t, conn, site, "mt-d", "t-d", "ASSIST", "SETTLED")
	m0035SeedCargoDrop(t, conn, site, "cd-d", "t-d", "ACKNOWLEDGED", "C-D")

	// 应用 0035。
	m0035MigrateReal(t, conn)

	// 1. 结构：列/约束/两个唯一索引齐备，旧表仍在（冻结，不删除）。
	if n := m0035Count(t, conn, `SELECT count(*) FROM information_schema.columns
	 WHERE table_schema='rcs_core' AND table_name='manual_takeovers'
	   AND column_name='stop_point_id' AND is_nullable='YES'`); n != 1 {
		t.Fatalf("manual_takeovers 应有可空 stop_point_id 列，实际 %d", n)
	}
	for _, con := range []string{"manual_takeovers_stop_point_chk",
		"manual_takeovers_kind_chk", "manual_takeovers_forced_chk"} {
		if n := m0035Count(t, conn, `SELECT count(*) FROM pg_constraint
		 WHERE conname=$1 AND conrelid='rcs_core.manual_takeovers'::regclass`, con); n != 1 {
			t.Fatalf("缺少约束 %s", con)
		}
	}
	for _, idx := range []string{"manual_takeovers_open_manual_task_uq",
		"manual_takeovers_cargo_drop_task_uq"} {
		if n := m0035Count(t, conn, `SELECT count(*) FROM pg_indexes
		 WHERE schemaname='rcs_core' AND indexname=$1`, idx); n != 1 {
			t.Fatalf("缺少索引 %s", idx)
		}
	}
	if n := m0035Count(t, conn, `SELECT count(*) FROM pg_indexes
	 WHERE schemaname='rcs_core' AND indexname='manual_takeovers_open_task_uq'`); n != 0 {
		t.Fatalf("旧的全形态未收尾唯一索引应已移除，实际 %d", n)
	}
	if n := m0035Count(t, conn, `SELECT count(*) FROM pg_class
	 WHERE relname='cargo_drop_takeovers' AND relkind='r'`); n != 1 {
		t.Fatalf("0035 不删除旧表，应仍为普通表，实际 %d", n)
	}

	// 2. 回填保真：四行都在合并表，字段逐项对齐。
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.manual_takeovers
	 WHERE site_id=$1 AND kind='CARGO_DROP'`, site); n != 4 {
		t.Fatalf("应回填 4 张待落货工单，实际 %d", n)
	}
	for _, tc := range []struct {
		id, taskID, state, cargo string
	}{
		{"cd-a", "t-a", "PENDING", "C-A"},
		{"cd-b", "t-b", "SETTLED", "C-B"},
		{"cd-c", "t-c", "PENDING", "C-C"},
		{"cd-d", "t-d", "ACKNOWLEDGED", "C-D"},
	} {
		var (
			kind, forced, reason, createdBy, opID string
			gotTask, gotState, cargo, node, stop  string
			createdAt, updatedAt                  time.Time
		)
		if err := conn.QueryRow(ctx,
			`SELECT task_id, kind, forced::text, state, reason, cargo_id, position_node,
			        stop_point_id, created_by, operation_id, created_at, updated_at
			   FROM rcs_core.manual_takeovers
			  WHERE site_id=$1 AND takeover_id=$2`, site, tc.id).
			Scan(&gotTask, &kind, &forced, &gotState, &reason, &cargo, &node, &stop,
				&createdBy, &opID, &createdAt, &updatedAt); err != nil {
			t.Fatalf("读取回填行 %s 失败: %v", tc.id, err)
		}
		if gotTask != tc.taskID || kind != "CARGO_DROP" || forced != "false" ||
			gotState != tc.state || cargo != tc.cargo {
			t.Fatalf("回填行 %s 字段不符: task=%s kind=%s forced=%s state=%s cargo=%s",
				tc.id, gotTask, kind, forced, gotState, cargo)
		}
		if reason != "D23_CARGO_CANCEL" || stop != "WP-7" || node != "WP-7" {
			t.Fatalf("回填行 %s 语义字段不符: reason=%s stop=%s node=%s",
				tc.id, reason, stop, node)
		}
		if createdBy != "core:cargo-cancel" || opID != "cargo-drop:"+tc.taskID {
			t.Fatalf("回填行 %s 来源字段不符: created_by=%s operation_id=%s",
				tc.id, createdBy, opID)
		}
		wantCreated := time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))
		wantUpdated := time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("CST", 8*3600))
		if !createdAt.Equal(wantCreated) || !updatedAt.Equal(wantUpdated) {
			t.Fatalf("回填行 %s 时间戳未保真: created=%s updated=%s",
				tc.id, createdAt, updatedAt)
		}
	}
	// 并存期同任务的 ASSIST 与 CARGO_DROP 都保留，未被唯一索引吞掉。
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.manual_takeovers
	 WHERE site_id=$1 AND task_id='t-c'`, site); n != 2 {
		t.Fatalf("t-c 应同时保留 ASSIST 与 CARGO_DROP 两行，实际 %d", n)
	}
	// 旧表原始行保持原样（只看不写）。
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.cargo_drop_takeovers
	 WHERE site_id=$1`, site); n != 4 {
		t.Fatalf("旧表应保留 4 行原始数据，实际 %d", n)
	}

	// 3. 幂等：重跑 0035 不产生重复行、不改变回填结果。
	m0035Reload(t, conn)
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.manual_takeovers
	 WHERE site_id=$1 AND kind='CARGO_DROP'`, site); n != 4 {
		t.Fatalf("重复执行 0035 后应仍为 4 行，实际 %d", n)
	}

	// 4. 回滚：按文件头顺序执行，旧表数据不丢、可再次应用。
	for _, stmt := range []string{
		`INSERT INTO rcs_core.cargo_drop_takeovers
		   (takeover_id, site_id, task_id, cargo_id, position_node, stop_point_id, state, reason,
		    created_at, updated_at)
		 SELECT takeover_id, site_id, task_id, cargo_id, position_node, stop_point_id, state,
		        reason, created_at, updated_at
		   FROM rcs_core.manual_takeovers
		  WHERE kind='CARGO_DROP' AND created_by='core:cargo-cancel'
		 ON CONFLICT DO NOTHING`,
		`DELETE FROM rcs_core.manual_takeovers
		  WHERE kind='CARGO_DROP' AND created_by='core:cargo-cancel'`,
		`DROP INDEX rcs_core.manual_takeovers_cargo_drop_task_uq`,
		`DROP INDEX rcs_core.manual_takeovers_open_manual_task_uq`,
		`CREATE UNIQUE INDEX manual_takeovers_open_task_uq
		     ON rcs_core.manual_takeovers (site_id, task_id)
		     WHERE state IN ('PENDING', 'ACKNOWLEDGED')`,
		`ALTER TABLE rcs_core.manual_takeovers
		     DROP CONSTRAINT manual_takeovers_stop_point_chk,
		     DROP COLUMN stop_point_id`,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatalf("回滚语句执行失败: %v\nSQL: %s", err, stmt)
		}
	}
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.manual_takeovers
	 WHERE site_id=$1 AND kind='CARGO_DROP'`, site); n != 0 {
		t.Fatalf("回滚后合并表不应残留待落货行，实际 %d", n)
	}
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.cargo_drop_takeovers
	 WHERE site_id=$1`, site); n != 4 {
		t.Fatalf("回滚后旧表应仍有 4 行原始数据，实际 %d", n)
	}
	// 回滚后重新应用：结构恢复、回填恢复。
	m0035Reload(t, conn)
	if n := m0035Count(t, conn, `SELECT count(*) FROM rcs_core.manual_takeovers
	 WHERE site_id=$1 AND kind='CARGO_DROP'`, site); n != 4 {
		t.Fatalf("回滚后重新应用 0035 应回填 4 行，实际 %d", n)
	}
}
