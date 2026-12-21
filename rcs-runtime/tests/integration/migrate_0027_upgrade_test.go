package integration

// 0027 迁移回归：map_node_poses 的单图版本列与四列主键必须在两种 schema 上收敛：
//   * 原 0026：两列不存在，迁移新建；
//   * 被改 0026：列已存在（可空/默认值不同），迁移显式纠正，不静默跳过；
//   * 类型不符或既有值不是 16 位小写十六进制时，迁移必须报错且不记录版本，
//     避免把不合契约的数据带进新 schema。
//
// 判定口径见 23Q0 §11.5/§11.10：空串只代表 legacy/UNKNOWN，新订单不得使用空 revision。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

const (
	q1m27Migration = "0027_map_node_poses_revision.sql"
	q1m26Migration = "0026_order_segments_geometry.sql"
)

// q1m27BaseDir 复制 core 迁移目录并排除 0027，得到“0027 前置”基线；
// mutate0026 非空时用其返回值替换 0026 内容，用来模拟被改过的 0026。
func q1m27BaseDir(t *testing.T, mutate0026 func(string) string) string {
	t.Helper()
	src := filepath.Join(migrateRoot(t), "migrations", "core")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("读取 core 迁移目录失败: %v", err)
	}
	dst := t.TempDir()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") || name == q1m27Migration {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatalf("读取迁移 %s 失败: %v", name, err)
		}
		if name == q1m26Migration && mutate0026 != nil {
			data = []byte(mutate0026(string(data)))
		}
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			t.Fatalf("写入基线迁移 %s 失败: %v", name, err)
		}
	}
	return dst
}

// q1m27Apply 先应用基线，再用真实 core 目录增量应用 0027。
func q1m27Apply(t *testing.T, conn *pgx.Conn, baseDir string) error {
	t.Helper()
	ctx := context.Background()
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", baseDir); err != nil {
		t.Fatalf("应用 0027 前置迁移失败: %v", err)
	}
	return store.Migrate(ctx, postgres.WrapConn(conn), "core",
		filepath.Join(migrateRoot(t), "migrations", "core"))
}

// q1m27Column 返回列的（类型、默认值、是否可空）。
func q1m27Column(t *testing.T, conn *pgx.Conn, column string) (string, string, bool) {
	t.Helper()
	var dataType string
	var def *string
	var nullable string
	if err := conn.QueryRow(context.Background(),
		`SELECT data_type, column_default, is_nullable
		 FROM information_schema.columns
		 WHERE table_schema='rcs_core' AND table_name='map_node_poses' AND column_name=$1`,
		column).Scan(&dataType, &def, &nullable); err != nil {
		t.Fatalf("查询列 %s 失败: %v", column, err)
	}
	value := ""
	if def != nil {
		value = *def
	}
	return dataType, value, nullable == "YES"
}

// q1m27PrimaryKey 返回当前主键列（按列序）。
func q1m27PrimaryKey(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	rows, err := conn.Query(context.Background(),
		`SELECT a.attname
		 FROM pg_constraint c
		 CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord)
		 JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		 WHERE c.conrelid = 'rcs_core.map_node_poses'::regclass AND c.contype = 'p'
		 ORDER BY k.ord`)
	if err != nil {
		t.Fatalf("查询主键失败: %v", err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			t.Fatalf("读取主键列失败: %v", err)
		}
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历主键失败: %v", err)
	}
	return cols
}

// q1m27MigrationRecorded 判断 0027 是否已记录为应用。
func q1m27MigrationRecorded(t *testing.T, conn *pgx.Conn) bool {
	t.Helper()
	var ok bool
	if err := conn.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM rcs_meta.schema_migrations WHERE domain='core' AND name=$1)`,
		q1m27Migration).Scan(&ok); err != nil {
		t.Fatalf("查询 0027 迁移记录失败: %v", err)
	}
	return ok
}

// q1m27InsertPose 写入一行节点位姿；revision 为 nil 时不写该列，由列默认值决定。
// 不写 release_id：被改 0026 的基线尚无该列，默认值由 0027 补齐。
func q1m27InsertPose(t *testing.T, conn *pgx.Conn, mapID, nodeID string, revision *string) error {
	t.Helper()
	ctx := context.Background()
	if revision == nil {
		_, err := conn.Exec(ctx,
			`INSERT INTO rcs_core.map_node_poses
			 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m)
			 VALUES ('site-27', 'act-27', $1, $2, 'map', 1, 2)`,
			mapID, nodeID)
		return err
	}
	_, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.map_node_poses
		 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, map_revision)
		 VALUES ('site-27', 'act-27', $1, $2, 'map', 1, 2, $3)`,
		mapID, nodeID, *revision)
	return err
}

func q1m27IsCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

// TestMigrate0027OnOriginal0026 验证原 0026 基线上 0027 新建两列、重建四列主键、
// 建形态约束且不引入多余索引。
func TestMigrate0027OnOriginal0026(t *testing.T) {
	conn, err := pgx.Connect(context.Background(), newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(context.Background())

	if err := q1m27Apply(t, conn, q1m27BaseDir(t, nil)); err != nil {
		t.Fatalf("应用 0027 失败: %v", err)
	}

	for _, col := range []string{"map_revision", "release_id"} {
		dataType, def, nullable := q1m27Column(t, conn, col)
		if dataType != "text" {
			t.Errorf("%s 类型 %q，期望 text", col, dataType)
		}
		if def != "''::text" {
			t.Errorf("%s 默认值 %q，期望 ''::text", col, def)
		}
		if nullable {
			t.Errorf("%s 仍可空，期望 NOT NULL", col)
		}
	}

	if got, want := q1m27PrimaryKey(t, conn),
		[]string{"site_id", "activation_id", "map_id", "node_id"}; !reflect.DeepEqual(got, want) {
		t.Errorf("主键列 %v，期望 %v", got, want)
	}

	var checkDef string
	if err := conn.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conrelid='rcs_core.map_node_poses'::regclass
		   AND conname='map_node_poses_map_revision_format'`).Scan(&checkDef); err != nil {
		t.Fatalf("查询 map_revision 约束失败: %v", err)
	}
	if !strings.Contains(checkDef, "^[0-9a-f]{16}$") {
		t.Errorf("约束定义 %q 未包含 16 位小写十六进制形态", checkDef)
	}

	var extraIndex int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname='rcs_core' AND indexname='map_node_poses_map_node_idx'`).Scan(&extraIndex); err != nil {
		t.Fatalf("查询索引失败: %v", err)
	}
	if extraIndex != 0 {
		t.Error("四列主键已覆盖当前激活查询，不应再建 map_node_poses_map_node_idx")
	}

	// 同一激活同一节点可属于两张地图（四列主键的核心目的）。
	if err := q1m27InsertPose(t, conn, "map-a", "N1", nil); err != nil {
		t.Fatalf("写入 map-a 节点失败: %v", err)
	}
	revision := "a1b2c3d4e5f60718"
	if err := q1m27InsertPose(t, conn, "map-b", "N1", &revision); err != nil {
		t.Fatalf("同名节点跨地图写入失败（四列主键未生效）: %v", err)
	}

	// 空串是 legacy/UNKNOWN，迁移允许存量行保留。
	if err := q1m27InsertPose(t, conn, "map-a", "N2", nil); err != nil {
		t.Fatalf("legacy 空 revision 行应被约束允许: %v", err)
	}
	// 非空但不是 16 位小写十六进制必须被约束拒绝。
	bad := "UNKNOWN"
	if err := q1m27InsertPose(t, conn, "map-a", "N3", &bad); !q1m27IsCheckViolation(err) {
		t.Fatalf("非法 revision 未被 CHECK 拒绝: %v", err)
	}
}

// TestMigrate0027OnModified0026 验证“被改 0026”环境（列已存在、可空、默认值不同）
// 被显式纠正：NULL 归一为空串、默认值改为空串、补 NOT NULL，结果与原 0026 一致。
func TestMigrate0027OnModified0026(t *testing.T) {
	conn, err := pgx.Connect(context.Background(), newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(context.Background())

	modified := func(s string) string {
		return s + "\nALTER TABLE rcs_core.map_node_poses ADD COLUMN map_revision text DEFAULT 'unknown';\n"
	}
	baseDir := q1m27BaseDir(t, modified)
	ctx := context.Background()
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", baseDir); err != nil {
		t.Fatalf("应用被改 0026 基线失败: %v", err)
	}
	// 显式写 NULL，验证 0027 把可空列的 NULL 归一为空串；默认值仍是 'unknown'，
	// 同时验证默认值被纠正为空串。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.map_node_poses
		 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, map_revision)
		 VALUES ('site-27', 'act-27', 'map-a', 'N1', 'map', 1, 2, NULL)`); err != nil {
		t.Fatalf("写入 NULL revision 存量行失败: %v", err)
	}

	if err := q1m27Apply(t, conn, baseDir); err != nil {
		t.Fatalf("被改 0026 上应用 0027 失败: %v", err)
	}

	dataType, def, nullable := q1m27Column(t, conn, "map_revision")
	if dataType != "text" || def != "''::text" || nullable {
		t.Errorf("map_revision 未收敛：type=%q default=%q nullable=%v", dataType, def, nullable)
	}
	var revision string
	if err := conn.QueryRow(ctx,
		`SELECT map_revision FROM rcs_core.map_node_poses
		 WHERE site_id='site-27' AND activation_id='act-27' AND map_id='map-a' AND node_id='N1'`).
		Scan(&revision); err != nil {
		t.Fatalf("读取存量行失败: %v", err)
	}
	if revision != "" {
		t.Errorf("NULL revision 应归一为空串，实际 %q", revision)
	}
	if !q1m27MigrationRecorded(t, conn) {
		t.Error("0027 应用后未记录版本")
	}
	if got, want := q1m27PrimaryKey(t, conn),
		[]string{"site_id", "activation_id", "map_id", "node_id"}; !reflect.DeepEqual(got, want) {
		t.Errorf("主键列 %v，期望 %v", got, want)
	}
}

// TestMigrate0027RejectsWrongColumnType 验证被改 0026 给了非 text 类型时显式报错，
// 而不是 IF NOT EXISTS 静默跳过。
func TestMigrate0027RejectsWrongColumnType(t *testing.T) {
	conn, err := pgx.Connect(context.Background(), newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(context.Background())

	modified := func(s string) string {
		return s + "\nALTER TABLE rcs_core.map_node_poses ADD COLUMN map_revision integer;\n"
	}
	applyErr := q1m27Apply(t, conn, q1m27BaseDir(t, modified))
	if applyErr == nil {
		t.Fatal("map_revision 为 integer 时 0027 应报错")
	}
	if !strings.Contains(applyErr.Error(), "map_revision") || !strings.Contains(applyErr.Error(), "text") {
		t.Errorf("报错未指明列与期望类型: %v", applyErr)
	}
	if q1m27MigrationRecorded(t, conn) {
		t.Error("0027 失败仍被记录为已应用")
	}
}

// TestMigrate0027RejectsInvalidExistingRevision 验证既有非空值不符合 16 位小写
// 十六进制时报错并给出行数，不做静默清洗。
func TestMigrate0027RejectsInvalidExistingRevision(t *testing.T) {
	conn, err := pgx.Connect(context.Background(), newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(context.Background())

	modified := func(s string) string {
		return s + "\nALTER TABLE rcs_core.map_node_poses ADD COLUMN map_revision text DEFAULT 'unknown';\n"
	}
	baseDir := q1m27BaseDir(t, modified)
	if err := store.Migrate(context.Background(), postgres.WrapConn(conn), "core", baseDir); err != nil {
		t.Fatalf("应用被改 0026 基线失败: %v", err)
	}
	if err := q1m27InsertPose(t, conn, "map-a", "N1", nil); err != nil {
		t.Fatalf("写入非法 revision 存量行失败: %v", err)
	}

	applyErr := q1m27Apply(t, conn, baseDir)
	if applyErr == nil {
		t.Fatal("既有非法 revision 时 0027 应报错")
	}
	if !strings.Contains(applyErr.Error(), "16 位") {
		t.Errorf("报错未提示 16 位十六进制要求: %v", applyErr)
	}
	if q1m27MigrationRecorded(t, conn) {
		t.Error("0027 失败仍被记录为已应用")
	}
}
