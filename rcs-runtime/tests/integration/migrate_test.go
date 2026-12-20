// Package integration 汇集依赖真实 PostgreSQL 的集成测试。
//
// D03 验收：真 PG 上验证迁移空库初始化、已有样本升级、并发版本冲突回滚、
// 外部任务唯一性约束与执行/制品域权限隔离。连接串取环境变量 RCS_TEST_PG_URL，
// 未设置时跳过；脚本 test-integration.sh 在依赖健康后设置该变量运行。
package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

// testPGURL 返回测试管理连接串（指向可建库的实例）：优先使用 RCS_TEST_PG_URL，
// 未设置时启动进程内 PostgreSQL（embedded-postgres），两者都不可用才跳过。
func testPGURL(t *testing.T) string {
	t.Helper()
	if url := os.Getenv("RCS_TEST_PG_URL"); url != "" {
		return url
	}
	return embeddedPGURL(t)
}

// newTestDB 用管理连接创建一次性临时库并返回其连接串，测试结束自动清理。
// 库名按 URL 路径最后一段替换（兼容 /postgres 与 /rcs 等任意管理库），保证测试相互隔离。
func newTestDB(t *testing.T, adminURL string) string {
	t.Helper()
	ctx := context.Background()
	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("解析管理库连接串失败: %v", err)
	}
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("连接管理库失败: %v", err)
	}
	defer admin.Close(ctx)
	dbName := fmt.Sprintf("rcs_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("创建测试库失败: %v", err)
	}
	// 测试库连接串沿用管理库的 host/port/user，仅替换库名。
	u.Path = "/" + dbName
	testURL := u.String()
	t.Cleanup(func() {
		dropDB(t, adminURL, dbName)
	})
	return testURL
}

// dropDB 断开目标库连接并删除临时库。
func dropDB(t *testing.T, adminURL, dbName string) {
	t.Helper()
	ctx := context.Background()
	// 强制断开仍可能存在的会话后再删库，避免占用冲突。
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Logf("清理时连接管理库失败: %v", err)
		return
	}
	defer admin.Close(ctx)
	_, _ = admin.Exec(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1`, dbName)
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName); err != nil {
		t.Logf("删除测试库失败: %v", err)
	}
}

// migrateRoot 从包目录向上定位模块根（含 go.mod 的目录）。
func migrateRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("获取工作目录失败: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("未找到模块根 go.mod")
		}
		dir = parent
	}
}

// applyRealMigrations 在给定连接上应用真实迁移目录（core+map）。
func applyRealMigrations(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	root := migrateRoot(t)
	for _, domain := range []string{"core", "map"} {
		if err := store.Migrate(ctx, postgres.WrapConn(conn), domain, filepath.Join(root, "migrations", domain)); err != nil {
			t.Fatalf("%s 域迁移失败: %v", domain, err)
		}
	}
}

// countMigrations 返回迁移目录下的 .sql 文件数（目录即迁移清单的真实来源）。
func countMigrations(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取迁移目录 %s 失败: %v", dir, err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			n++
		}
	}
	return n
}

// TestMigrateEmptyInit 验证空库初始化：两域迁移全部应用并写入版本记录。
func TestMigrateEmptyInit(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)

	applyRealMigrations(t, conn)

	// 版本记录应与迁移目录逐条对应（core 至少 16 版：0003 起任务状态机与回传数据
	// 模型、0006 激活与任务版本绑定、0009 调度/交通/跨域、0010 策略运行时配置与
	// 充电桩、0011 操作审计与运维查询、0012 Outbox 定序与租约绑定、0013 设备冻结
	// 与发令许可索引、0014 设备会话绑定调用方传输身份、0015 地图激活执行域投影
	// 记录、0016 订单序号状态；map 至少 5 版：0002 布局接收、0003 发布制品、
	// 0004 草稿追加修订/墓碑/schema/幂等回执/导入候选、0005 草稿文档制品 bytea）。
	root := migrateRoot(t)
	want := map[string]int{
		"core": countMigrations(t, filepath.Join(root, "migrations", "core")),
		"map":  countMigrations(t, filepath.Join(root, "migrations", "map")),
	}
	if want["core"] < 16 || want["map"] < 5 {
		t.Fatalf("迁移数量少于已知基线: core=%d map=%d", want["core"], want["map"])
	}
	for domain, expected := range want {
		var got int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_meta.schema_migrations WHERE domain=$1`, domain).Scan(&got); err != nil {
			t.Fatalf("查询 %s 域版本记录失败: %v", domain, err)
		}
		if got != expected {
			t.Errorf("%s 域版本记录 %d，期望 %d（与迁移目录一致）", domain, got, expected)
		}
	}
	var count int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_meta.schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("查询版本记录失败: %v", err)
	}
	if count != want["core"]+want["map"] {
		t.Errorf("schema_migrations 记录数 %d，期望 %d", count, want["core"]+want["map"])
	}

	// 关键表与约束就位。
	for _, rel := range []string{
		"rcs_core.external_tasks",
		"rcs_core.resource_authorizations",
		"rcs_core.outbox",
		"rcs_core.audit_log",
		"rcs_core.release_projections",
		"rcs_core.order_sequence_state",
		"rcs_map.map_drafts",
		"rcs_map.draft_documents",
		"rcs_map.releases",
	} {
		var ok bool
		if err := conn.QueryRow(ctx,
			`SELECT to_regclass($1) IS NOT NULL`, rel).Scan(&ok); err != nil {
			t.Fatalf("检查表 %s 失败: %v", rel, err)
		}
		if !ok {
			t.Errorf("表 %s 未创建", rel)
		}
	}

	// 草稿文档制品必须是 bytea（MAP-009 S2 protobuf 二进制）：jsonb 无法保存含 NUL
	// 的二进制，会让保存/校验/发布/差异在真库上失败（22021/22P02）。
	var dataType string
	if err := conn.QueryRow(ctx,
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema='rcs_map' AND table_name='draft_documents' AND column_name='content'`,
	).Scan(&dataType); err != nil {
		t.Fatalf("查询 draft_documents.content 类型失败: %v", err)
	}
	if dataType != "bytea" {
		t.Errorf("draft_documents.content 类型 %q，期望 bytea", dataType)
	}
}

// TestMigrateUpgradeSample 验证已有样本升级：先应用 0001 并写入样本，
// 再应用 0002 后样本保留且新索引可用。
func TestMigrateUpgradeSample(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)

	root := migrateRoot(t)
	coreDir := filepath.Join(root, "migrations", "core")

	// 用临时目录只放 0001，模拟旧版本基线。
	v1Dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(coreDir, "0001_init.sql"))
	if err != nil {
		t.Fatalf("读取 0001 迁移失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(v1Dir, "0001_init.sql"), data, 0o644); err != nil {
		t.Fatalf("写入 0001 迁移失败: %v", err)
	}
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", v1Dir); err != nil {
		t.Fatalf("应用 0001 失败: %v", err)
	}

	// 写入存量样本数据。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.external_tasks (site_id, source_id, external_task_id, status)
		 VALUES ('site-a', 'wms-01', 'TASK-001', 'accepted')`); err != nil {
		t.Fatalf("写入样本失败: %v", err)
	}

	// 第二步：应用完整迁移目录（0001 跳过、0002 增量）。
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", coreDir); err != nil {
		t.Fatalf("升级迁移失败: %v", err)
	}

	// 样本数据保留。
	var status string
	if err := conn.QueryRow(ctx,
		`SELECT status FROM rcs_core.external_tasks WHERE external_task_id = 'TASK-001'`,
	).Scan(&status); err != nil {
		t.Fatalf("查询样本失败: %v", err)
	}
	if status != "accepted" {
		t.Errorf("升级后样本状态 %q，期望 accepted", status)
	}

	// 0002 的索引已创建。
	var idxOK bool
	if err := conn.QueryRow(ctx,
		`SELECT count(*) > 0 FROM pg_indexes WHERE indexname = 'external_tasks_status_idx'`,
	).Scan(&idxOK); err != nil {
		t.Fatalf("检查索引失败: %v", err)
	}
	if !idxOK {
		t.Error("升级索引 external_tasks_status_idx 未创建")
	}
}

// TestMigrateDraftDocumentByteaUpgrade 验证草稿文档制品升级路径不丢数据：
// 先在 map 0001–0004 基线（content 为 jsonb）写入存量 JSON 文档，再应用 0005 把
// content 转为 bytea；存量行仍可按 JSON 读取，随后把同一文档写回为 protobuf 二进制
// 也能正常读取，证明升级与双格式兼容都成立。
func TestMigrateDraftDocumentByteaUpgrade(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	conn, err := pgx.Connect(ctx, testURL)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)

	root := migrateRoot(t)
	mapDir := filepath.Join(root, "migrations", "map")
	// 基线：只应用 map 0001–0004，content 仍为 jsonb。
	baseDir := t.TempDir()
	for _, name := range []string{
		"0001_init.sql", "0002_layout_receipts.sql",
		"0003_releases.sql", "0004_draft_history.sql",
	} {
		data, err := os.ReadFile(filepath.Join(mapDir, name))
		if err != nil {
			t.Fatalf("读取迁移 %s 失败: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(baseDir, name), data, 0o644); err != nil {
			t.Fatalf("写入基线迁移 %s 失败: %v", name, err)
		}
	}
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "map", baseDir); err != nil {
		t.Fatalf("应用 map 基线迁移失败: %v", err)
	}

	legacy := &rcsv1.DraftDocument{
		DocumentId: "map-legacy",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "map-legacy", FloorId: "F1", SchemaVersion: "v2",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", Pose: &rcsv1.Pose{XM: 0, YM: 0}},
				{NodeId: "N2", Pose: &rcsv1.Pose{XM: 5, YM: 0}},
			},
			Edges: []*rcsv1.MapEdge{{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", LengthM: 5}},
		}},
	}
	legacyJSON, err := protojson.Marshal(legacy)
	if err != nil {
		t.Fatalf("编码存量 JSON 文档失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_map.map_drafts (draft_id, draft_revision, document_ids)
		 VALUES ('draft-up', 1, $1)`, []byte(`["map-legacy"]`)); err != nil {
		t.Fatalf("写入草稿头失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_map.draft_documents
		 (draft_id, document_id, draft_revision, content, content_sha256, deleted, schema_version)
		 VALUES ('draft-up','map-legacy',1,$1,$2,false,'v2')`,
		legacyJSON, "sha-legacy"); err != nil {
		t.Fatalf("写入存量 JSON 文档失败: %v", err)
	}

	// 升级：应用含 0005 的完整 map 迁移目录。
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "map", mapDir); err != nil {
		t.Fatalf("升级迁移失败: %v", err)
	}

	// 1) 存量行按 UTF-8 文本转换后仍可读，语义不变。
	var migrated []byte
	if err := conn.QueryRow(ctx,
		`SELECT content FROM rcs_map.draft_documents WHERE draft_id='draft-up' AND document_id='map-legacy'`,
	).Scan(&migrated); err != nil {
		t.Fatalf("读取迁移后存量行失败: %v", err)
	}
	if !json.Valid(migrated) {
		t.Fatalf("迁移后存量行不是合法 JSON: %q", string(migrated))
	}
	var migratedDoc rcsv1.DraftDocument
	if err := protojson.Unmarshal(migrated, &migratedDoc); err != nil {
		t.Fatalf("迁移后存量行无法解析为文档: %v", err)
	}
	if !proto.Equal(legacy, &migratedDoc) {
		t.Fatalf("迁移后存量文档语义变化: %+v", &migratedDoc)
	}

	// 2) 依赖 content 的索引仍可用（类型变更不需要重建）。
	for _, idx := range []string{
		"draft_documents_pkey", "draft_documents_head_idx", "draft_documents_revision_idx",
	} {
		var ok bool
		if err := conn.QueryRow(ctx,
			`SELECT count(*) > 0 FROM pg_indexes WHERE schemaname='rcs_map' AND indexname=$1`,
			idx).Scan(&ok); err != nil {
			t.Fatalf("检查索引 %s 失败: %v", idx, err)
		}
		if !ok {
			t.Errorf("索引 %s 在升级后丢失", idx)
		}
	}

	// 3) 读取路径（maps.Store）对存量 JSON 行保持可用。
	mapStore, err := maps.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建地图存储失败: %v", err)
	}
	t.Cleanup(mapStore.Close)
	raw, err := mapStore.GetDraftDocument(ctx, "draft-up", 0, "map-legacy")
	if err != nil {
		t.Fatalf("升级后读取存量文档失败: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("升级后读取的存量文档不是 JSON: %q", string(raw))
	}

	// 4) 写回 protobuf 二进制（新修订）：读取路径按首字节识别格式，内容不丢。
	binary, err := proto.Marshal(legacy)
	if err != nil {
		t.Fatalf("编码 protobuf 二进制失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_map.draft_documents
		 (draft_id, document_id, draft_revision, content, content_sha256, deleted, schema_version)
		 VALUES ('draft-up','map-legacy',2,$1,$2,false,'v2')`,
		binary, "sha-binary"); err != nil {
		t.Fatalf("写入二进制文档失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_map.map_drafts SET draft_revision=2 WHERE draft_id='draft-up'`); err != nil {
		t.Fatalf("更新草稿头失败: %v", err)
	}
	snap, err := mapStore.LoadSnapshot(ctx, "draft-up", 0)
	if err != nil {
		t.Fatalf("读取升级后快照失败: %v", err)
	}
	if len(snap.Documents) != 1 {
		t.Fatalf("快照文档数 %d，期望 1", len(snap.Documents))
	}
	if json.Valid(snap.Documents[0].Content) {
		t.Fatal("二进制制品被当作 JSON：写入路径未使用 protobuf 二进制")
	}
	var round rcsv1.DraftDocument
	if err := proto.Unmarshal(snap.Documents[0].Content, &round); err != nil {
		t.Fatalf("二进制制品解码失败: %v", err)
	}
	if !proto.Equal(legacy, &round) {
		t.Fatalf("写回二进制后内容与原文不一致（升级丢数据）: %+v", &round)
	}
}

// TestMigrateNoPartialCommit 验证失败迁移整体回滚：第二条语句失败时，
// 第一条语句的副作用与版本记录都不存在。
func TestMigrateNoPartialCommit(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)

	// 构造坏迁移目录：0001 建表成功，0002 第一条建表、第二条语法错误。
	badDir := t.TempDir()
	bad := `CREATE TABLE rcs_core.should_not_exist (id int);
CREATE TABLE rcs_core.this_is_broken (id int, 语法错误);
`
	if err := os.WriteFile(filepath.Join(badDir, "0002_bad.sql"), []byte(bad), 0o644); err != nil {
		t.Fatalf("写入坏迁移失败: %v", err)
	}

	// 先应用正常 0001（建 schema），再应用坏迁移应失败。
	root := migrateRoot(t)
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", filepath.Join(root, "migrations", "core")); err != nil {
		t.Fatalf("正常迁移失败: %v", err)
	}
	if err := store.Migrate(ctx, postgres.WrapConn(conn), "core", badDir); err == nil {
		t.Fatal("坏迁移应失败")
	}

	// 半笔回滚验证：0002 第一条建的表不存在，版本记录不存在。
	var ok bool
	if err := conn.QueryRow(ctx,
		`SELECT to_regclass('rcs_core.should_not_exist') IS NOT NULL`).Scan(&ok); err != nil {
		t.Fatalf("检查回滚表失败: %v", err)
	}
	if ok {
		t.Error("失败迁移的第一条语句未回滚，存在半笔提交")
	}
	var recorded bool
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM rcs_meta.schema_migrations WHERE domain='core' AND name='0002_bad.sql')`,
	).Scan(&recorded); err != nil {
		t.Fatalf("检查版本记录失败: %v", err)
	}
	if recorded {
		t.Error("失败迁移被错误记录为已应用")
	}
}

// TestConcurrentVersionConflict 验证资源授权乐观锁并发更新：
// 同版本并发更新仅一个成功，另一个 0 行受影响并回滚。
func TestConcurrentVersionConflict(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	conn, err := pgx.Connect(ctx, testURL)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)
	applyRealMigrations(t, conn)

	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.resource_authorizations (site_id, physical_resource_id, state)
		 VALUES ('site-a', 'crossing-01', 'reserved')`); err != nil {
		t.Fatalf("插入资源授权失败: %v", err)
	}

	// 两个连接同时读版本=1，随后各自按版本条件更新，验证仅一方成功。
	connA, err := pgx.Connect(ctx, testURL)
	if err != nil {
		t.Fatalf("连接 A 失败: %v", err)
	}
	defer connA.Close(ctx)
	connB, err := pgx.Connect(ctx, testURL)
	if err != nil {
		t.Fatalf("连接 B 失败: %v", err)
	}
	defer connB.Close(ctx)

	readVersion := func(c *pgx.Conn) (int64, error) {
		var v int64
		err := c.QueryRow(ctx,
			`SELECT authorization_version FROM rcs_core.resource_authorizations
			 WHERE site_id='site-a' AND physical_resource_id='crossing-01'`).Scan(&v)
		return v, err
	}
	updateVersion := func(c *pgx.Conn, v int64, state string) (int64, error) {
		tag, err := c.Exec(ctx,
			`UPDATE rcs_core.resource_authorizations
			 SET authorization_version = authorization_version + 1, state = $1, updated_at = now()
			 WHERE site_id='site-a' AND physical_resource_id='crossing-01'
			   AND authorization_version = $2`, state, v)
		return tag.RowsAffected(), err
	}

	start := make(chan struct{})
	var rowsA, rowsB int64
	var errA, errB error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		v, err := readVersion(connA)
		if err != nil {
			errA = err
			return
		}
		rowsA, errA = updateVersion(connA, v, "permitted")
	}()
	go func() {
		defer wg.Done()
		<-start
		v, err := readVersion(connB)
		if err != nil {
			errB = err
			return
		}
		rowsB, errB = updateVersion(connB, v, "occupied")
	}()
	close(start)
	wg.Wait()

	if errA != nil {
		t.Errorf("连接 A 更新失败: %v", errA)
	}
	if errB != nil {
		t.Errorf("连接 B 更新失败: %v", errB)
	}
	// 乐观锁保证只有一个更新成功，避免资源超授与双重派发。
	if rowsA+rowsB != 1 {
		t.Errorf("并发更新影响行数 %d，期望仅 1 行成功", rowsA+rowsB)
	}
}

// TestExternalTaskUnique 验证外部任务唯一性约束：(site_id, source_id, external_task_id) 重复插入冲突。
func TestExternalTaskUnique(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, newTestDB(t, testPGURL(t)))
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)
	applyRealMigrations(t, conn)

	insert := func() error {
		_, err := conn.Exec(ctx,
			`INSERT INTO rcs_core.external_tasks (site_id, source_id, external_task_id, status)
			 VALUES ('site-a', 'wms-01', 'TASK-001', 'accepted')`)
		return err
	}
	if err := insert(); err != nil {
		t.Fatalf("首次插入失败: %v", err)
	}
	// 同键重复插入必须违反唯一约束。
	if err := insert(); err == nil {
		t.Fatal("重复外部任务键未被唯一约束拦截")
	} else if !isUniqueViolation(err) {
		t.Errorf("重复插入错误类型不符: %v", err)
	}
}

// isUniqueViolation 判断错误是否为唯一约束冲突。
//
// 按 SQLSTATE 23505 判定而不比对数据库返回的消息文本：PostgreSQL 的错误消息随
// 服务端 lc_messages 变化（如中文环境的“重复键值违反唯一约束”），文本断言会让
// 非英文 locale 的门禁误报。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505"
}

// TestRoleIsolation 验证执行域与制品域权限隔离：core 角色无权访问 map 域表。
func TestRoleIsolation(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	conn, err := pgx.Connect(ctx, testURL)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)
	applyRealMigrations(t, conn)

	// 建 core 角色并按 init-db.sql 的授权范围授权执行域。
	role := fmt.Sprintf("rcs_core_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD 'x'"); err != nil {
		t.Fatalf("创建角色失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, "DROP ROLE IF EXISTS "+role)
	})
	if _, err := conn.Exec(ctx, `GRANT USAGE ON SCHEMA rcs_core TO `+role); err != nil {
		t.Fatalf("授权执行域失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA rcs_core TO `+role); err != nil {
		t.Fatalf("授权执行域表失败: %v", err)
	}

	// 以 core 角色连接：写执行域应成功，访问制品域应被拒。
	// 管理连接串可能带密码，不能按 "rcs@" 文本替换，解析 URL 后替换用户。
	roleURL, err := url.Parse(testURL)
	if err != nil {
		t.Fatalf("解析测试库连接串失败: %v", err)
	}
	roleURL.User = url.UserPassword(role, "x")
	roleConn, err := pgx.Connect(ctx, roleURL.String())
	if err != nil {
		t.Fatalf("角色连接失败: %v", err)
	}
	defer roleConn.Close(ctx)
	if _, err := roleConn.Exec(ctx,
		`INSERT INTO rcs_core.external_tasks (site_id, source_id, external_task_id, status)
		 VALUES ('site-a', 'wms-01', 'TASK-002', 'accepted')`); err != nil {
		t.Errorf("core 角色写执行域失败（应允许）: %v", err)
	}
	if _, err := roleConn.Exec(ctx,
		`SELECT count(*) FROM rcs_map.map_drafts`); err == nil {
		t.Error("core 角色访问制品域未被拒绝，权限隔离失效")
	}
}
