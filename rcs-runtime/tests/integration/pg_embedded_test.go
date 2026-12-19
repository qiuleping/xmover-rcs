package integration

// 进程内 PostgreSQL 支撑（embedded-postgres）：未设置 RCS_TEST_PG_URL 时（无 Docker
// 的开发/沙箱环境）自动启动一次性真实 PG，供全部集成用例连接；设置环境变量时优先
// 使用外部实例，不启动进程内实例。

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

var (
	embeddedOnce sync.Once
	embeddedDB   *embeddedpostgres.EmbeddedPostgres
	embeddedURL  string
	embeddedErr  error
)

// TestMain 在全部集成用例结束后停止进程内 PostgreSQL 并释放数据目录。
func TestMain(m *testing.M) {
	code := m.Run()
	if embeddedDB != nil {
		_ = embeddedDB.Stop()
	}
	os.Exit(code)
}

// embeddedPGURL 启动进程内 PostgreSQL 并返回管理库连接串；启动失败按环境能力跳过。
func embeddedPGURL(t *testing.T) string {
	t.Helper()
	embeddedOnce.Do(func() {
		port, err := freePort()
		if err != nil {
			embeddedErr = err
			return
		}
		root, err := os.MkdirTemp("", "rcs-embedded-pg-")
		if err != nil {
			embeddedErr = err
			return
		}
		cache := filepath.Join(os.TempDir(), "rcs-embedded-pg-cache")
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
		t.Skipf("embedded-postgres 启动失败，跳过数据库集成测试: %v", embeddedErr)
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
