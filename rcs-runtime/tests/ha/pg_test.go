// Package hatest 承载 D18 双机接管的故障注入 A 级用例（D18-06/12/14/15/16/17/18/19）。
//
// 设计依据：20双机接管设计.md v2.0 §10、§14.5 与《D18故障注入用例设计》A 级清单。
// 用例默认启动进程内 PostgreSQL（embedded-postgres，真实库、真实迁移），不依赖
// 外部数据库；设置 RCS_TEST_PG_URL 时改用外部实例。每条用例创建一次性临时库，
// 相互隔离，结束后回收。
package hatest

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"

	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

var (
	embeddedOnce sync.Once
	embeddedDB   *embeddedpostgres.EmbeddedPostgres
	embeddedURL  string
	embeddedErr  error
)

// TestMain 在全部用例结束后停止进程内 PostgreSQL 并释放数据目录。
func TestMain(m *testing.M) {
	code := m.Run()
	if embeddedDB != nil {
		_ = embeddedDB.Stop()
	}
	os.Exit(code)
}

// testPGURL 返回可建库的管理连接串：优先外部实例，未设置时启动进程内 PostgreSQL。
// 进程内实例与 tests/integration 使用独立缓存目录，避免 go test ./... 并行跑包时
// 同时解压同一份二进制归档。
func testPGURL(t *testing.T) string {
	t.Helper()
	if u := os.Getenv("RCS_TEST_PG_URL"); u != "" {
		return u
	}
	embeddedOnce.Do(func() {
		port, err := freePort()
		if err != nil {
			embeddedErr = err
			return
		}
		root, err := os.MkdirTemp("", "rcs-ha-embedded-pg-")
		if err != nil {
			embeddedErr = err
			return
		}
		cache := filepath.Join(os.TempDir(), "rcs-embedded-pg-cache-ha")
		db := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
			Port(uint32(port)).
			CachePath(cache).
			RuntimePath(filepath.Join(root, "runtime")).
			DataPath(filepath.Join(root, "data")).
			BinariesPath(filepath.Join(root, "bin")).
			Database("postgres").
			Username("postgres").
			Password("postgres"))
		if err := db.Start(); err != nil {
			embeddedErr = err
			return
		}
		embeddedDB = db
		embeddedURL = fmt.Sprintf(
			"postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
	})
	if embeddedErr != nil {
		t.Skipf("embedded-postgres 启动失败，跳过 D18 故障注入用例: %v", embeddedErr)
	}
	return embeddedURL
}

// freePort 申请一个空闲端口供进程内 PostgreSQL 监听。
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// newTestDB 用管理连接创建一次性临时库并返回连接串，用例结束自动删除。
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
	dbName := fmt.Sprintf("rcs_ha_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("创建测试库失败: %v", err)
	}
	u.Path = "/" + dbName
	testURL := u.String()
	t.Cleanup(func() { dropDB(t, adminURL, dbName) })
	return testURL
}

// dropDB 强制断开目标库会话后删除临时库。
func dropDB(t *testing.T, adminURL, dbName string) {
	t.Helper()
	ctx := context.Background()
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

// mustConn 打开测试库连接并登记关闭。
func mustConn(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// applyMigrations 在给定连接上应用 core 与 map 两域真实迁移。
func applyMigrations(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	root := migrateRoot(t)
	for _, domain := range []string{"core", "map"} {
		dir := filepath.Join(root, "migrations", domain)
		if err := store.Migrate(ctx, postgres.WrapConn(conn), domain, dir); err != nil {
			t.Fatalf("%s 域迁移失败: %v", domain, err)
		}
	}
}
