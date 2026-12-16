package store

import (
	"errors"
	"fmt"
	"strings"
)

// supportedDrivers 当前支持的数据库驱动（新增引擎在此登记）。
var supportedDrivers = map[string]bool{"postgres": true}

// DBConfig 是数据库驱动配置：driver 选型与连接串。
type DBConfig struct {
	Driver string
	DSN    string
}

// LoadDBConfig 解析数据库配置（16数据库适配层设计 §4.2）：
//   - RCS_DB_DRIVER 为空或 "postgres" 时使用 PostgreSQL；未知驱动报出可定位错误。
//   - 连接串优先 RCS_DB_DSN，缺失时回退 RCS_PG_URL（已有配置兼容入口）。
//   - RCS_PG_URL 与 RCS_DB_DSN 同时配置且指向不同数据库时报配置冲突。
func LoadDBConfig(getenv func(string) string) (DBConfig, error) {
	driver := strings.TrimSpace(getenv("RCS_DB_DRIVER"))
	dsn := strings.TrimSpace(getenv("RCS_DB_DSN"))
	pgURL := strings.TrimSpace(getenv("RCS_PG_URL"))

	if driver != "" && !supportedDrivers[driver] {
		return DBConfig{}, fmt.Errorf("未知数据库驱动 %q（当前支持 postgres，新增引擎需在适配层登记）", driver)
	}
	if driver == "" {
		driver = "postgres" // 默认驱动，保持既有行为
	}
	if dsn != "" && pgURL != "" && dsn != pgURL {
		return DBConfig{}, errors.New("配置冲突: RCS_DB_DSN 与 RCS_PG_URL 同时配置且指向不同数据库")
	}
	if dsn == "" {
		dsn = pgURL
	}
	if dsn == "" {
		return DBConfig{}, errors.New("缺少数据库连接配置: RCS_DB_DSN 或 RCS_PG_URL")
	}
	return DBConfig{Driver: driver, DSN: dsn}, nil
}
