package store

import (
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// envMap 构造 getenv 函数。
func envMap(m map[string]string) func(string) string {
	return func(key string) string { return m[key] }
}

// TestLoadDBConfigCompatible 验证 RCS_PG_URL 兼容入口：未配置驱动时默认 postgres。
func TestLoadDBConfigCompatible(t *testing.T) {
	cfg, err := LoadDBConfig(envMap(map[string]string{"RCS_PG_URL": "postgres://rcs@127.0.0.1:15432/rcs"}))
	if err != nil {
		t.Fatalf("RCS_PG_URL 兼容解析失败: %v", err)
	}
	if cfg.Driver != "postgres" || cfg.DSN != "postgres://rcs@127.0.0.1:15432/rcs" {
		t.Errorf("兼容配置不符: %+v", cfg)
	}
}

// TestLoadDBConfigDriverSelection 验证 RCS_DB_DRIVER/RCS_DB_DSN 选型优先。
func TestLoadDBConfigDriverSelection(t *testing.T) {
	cfg, err := LoadDBConfig(envMap(map[string]string{
		"RCS_DB_DRIVER": "postgres",
		"RCS_DB_DSN":    "postgres://rcs@127.0.0.1:15433/rcs",
	}))
	if err != nil {
		t.Fatalf("选型解析失败: %v", err)
	}
	if cfg.Driver != "postgres" || cfg.DSN != "postgres://rcs@127.0.0.1:15433/rcs" {
		t.Errorf("RCS_DB_DSN 应被采用: %+v", cfg)
	}

	// DSN 与 PG_URL 相同 → 不冲突。
	cfg, err = LoadDBConfig(envMap(map[string]string{
		"RCS_DB_DSN": "postgres://rcs@127.0.0.1:15432/rcs",
		"RCS_PG_URL": "postgres://rcs@127.0.0.1:15432/rcs",
	}))
	if err != nil || cfg.DSN != "postgres://rcs@127.0.0.1:15432/rcs" {
		t.Errorf("相同连接串应通过: %v %+v", err, cfg)
	}
}

// TestLoadDBConfigConflict 验证新旧配置同时提供且指向不同数据库时启动报冲突。
func TestLoadDBConfigConflict(t *testing.T) {
	_, err := LoadDBConfig(envMap(map[string]string{
		"RCS_DB_DSN": "postgres://a@127.0.0.1:15433/rcs",
		"RCS_PG_URL": "postgres://b@127.0.0.1:15432/rcs",
	}))
	if err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Errorf("指向不同数据库应报配置冲突，实际 %v", err)
	}
}

// TestLoadDBConfigUnknownDriver 验证未知驱动可定位。
func TestLoadDBConfigUnknownDriver(t *testing.T) {
	_, err := LoadDBConfig(envMap(map[string]string{
		"RCS_DB_DRIVER": "mysql",
		"RCS_DB_DSN":    "mysql://rcs@127.0.0.1/rcs",
	}))
	if err == nil || !strings.Contains(err.Error(), "mysql") {
		t.Errorf("未知驱动应报出驱动名，实际 %v", err)
	}
}

// TestLoadDBConfigMissingDSN 验证缺连接配置报错。
func TestLoadDBConfigMissingDSN(t *testing.T) {
	_, err := LoadDBConfig(envMap(map[string]string{}))
	if err == nil || !strings.Contains(err.Error(), "RCS_DB_DSN") {
		t.Errorf("缺连接配置应报出字段，实际 %v", err)
	}
}

// TestClassifyErrorClasses 验证错误类别转换（16数据库适配层设计 §3）。
func TestClassifyErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want ErrorClass
	}{
		{"nil", nil, ErrClassUnknown},
		{"未找到（适配层哨兵）", ErrNoRows, ErrClassNotFound},
		{"唯一冲突", &pgconn.PgError{Code: "23505"}, ErrClassUnique},
		{"序列化失败", &pgconn.PgError{Code: "40001"}, ErrClassVersionConflict},
		{"死锁", &pgconn.PgError{Code: "40P01"}, ErrClassVersionConflict},
		{"锁不可用", &pgconn.PgError{Code: "55P03"}, ErrClassVersionConflict},
		{"连接不可用", &pgconn.PgError{Code: "08006"}, ErrClassUnavailable},
		{"管理关闭", &pgconn.PgError{Code: "57P01"}, ErrClassUnavailable},
		{"网络层错误", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, ErrClassUnavailable},
		{"其他", &pgconn.PgError{Code: "22012"}, ErrClassUnknown},
	}
	for _, c := range cases {
		if got := Classify(c.err); got != c.want {
			t.Errorf("%s: Classify=%v，期望 %v", c.name, got, c.want)
		}
	}
}
