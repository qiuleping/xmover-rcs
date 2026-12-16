package lua

// rcs-lua 运行器配置（D10）：站点、gRPC 监听地址、允许调用站点与预算/规模上限。
// 迁移与数据库由 cmd/migrate 与核心域负责，运行器本身无数据库依赖。

import (
	"fmt"
	"strconv"
	"strings"
)

// Config 是 rcs-lua 进程配置。
type Config struct {
	SiteID       string
	GRPCAddr     string
	AllowedSites []string // 允许调用本运行器的站点（核心站点白名单）
	MaxBudgetMs  int      // 单次求值预算上限（默认 2000）
	MaxScript    int      // 脚本源码字节上限（默认 1 MiB）
	MaxOutput    int      // 检查点/意图输出上限（默认 256 KiB）
}

// LoadConfig 从环境变量加载配置：RCS_SITE_ID 与 RCS_GRPC_ADDR 必填。
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		SiteID:   getenv("RCS_SITE_ID"),
		GRPCAddr: getenv("RCS_GRPC_ADDR"),
	}
	if cfg.SiteID == "" {
		return Config{}, fmt.Errorf("缺少必填配置 RCS_SITE_ID")
	}
	if cfg.GRPCAddr == "" {
		return Config{}, fmt.Errorf("缺少必填配置 RCS_GRPC_ADDR")
	}
	allowed := getenv("RCS_LUA_ALLOWED_SITES")
	if allowed == "" {
		allowed = cfg.SiteID // 缺省仅允许本站点核心
	}
	for _, s := range strings.Split(allowed, ",") {
		if s = strings.TrimSpace(s); s != "" {
			cfg.AllowedSites = append(cfg.AllowedSites, s)
		}
	}
	cfg.MaxBudgetMs = 2000
	cfg.MaxScript = 1 << 20
	cfg.MaxOutput = 256 << 10
	if v := intEnv(getenv, "RCS_LUA_MAX_BUDGET_MS"); v > 0 {
		cfg.MaxBudgetMs = v
	}
	if v := intEnv(getenv, "RCS_LUA_MAX_SCRIPT_BYTES"); v > 0 {
		cfg.MaxScript = v
	}
	if v := intEnv(getenv, "RCS_LUA_MAX_OUTPUT_BYTES"); v > 0 {
		cfg.MaxOutput = v
	}
	return cfg, nil
}

// intEnv 读取整数环境变量；非法或缺省返回 0。
func intEnv(getenv func(string) string, key string) int {
	v, err := strconv.Atoi(getenv(key))
	if err != nil {
		return 0
	}
	return v
}
