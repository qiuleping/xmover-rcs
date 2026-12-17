// 进程级端到端测试的真 PG 辅助：连接串、一次性临时库与真实迁移（与集成测试同构）。
// 连接串取环境变量 RCS_TEST_PG_URL，未设置时跳过；test-e2e.sh 在依赖健康后设置。

package e2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

// testPGURL 返回测试管理连接串（指向可建库的实例），未设置 RCS_TEST_PG_URL 时跳过。
func testPGURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("RCS_TEST_PG_URL")
	if u == "" {
		t.Skip("未设置 RCS_TEST_PG_URL，跳过数据库端到端测试")
	}
	return u
}

// newTestDB 用管理连接创建一次性临时库并返回其连接串，测试结束自动清理。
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
	dbName := fmt.Sprintf("rcs_e2e_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("创建测试库失败: %v", err)
	}
	u.Path = "/" + dbName
	testURL := u.String()
	t.Cleanup(func() {
		dropE2EDB(t, adminURL, dbName)
	})
	return testURL
}

// dropE2EDB 断开目标库连接并删除临时库。
func dropE2EDB(t *testing.T, adminURL, dbName string) {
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

// applyE2EMigrations 在给定连接上应用真实迁移目录（core+map）。
func applyE2EMigrations(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	root := moduleRoot(t)
	for _, domain := range []string{"core", "map"} {
		if err := store.Migrate(ctx, postgres.WrapConn(conn), domain, filepath.Join(root, "migrations", domain)); err != nil {
			t.Fatalf("%s 域迁移失败: %v", domain, err)
		}
	}
}

// pgxE2EConn 建立 pgx 连接并在测试结束关闭。
func pgxE2EConn(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}
