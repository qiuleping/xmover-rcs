// Package maps 实现 rcs-map：地图草稿、布局接收与发布制品管理（D08）。
//
// 布局接收按 00布局结果接收接口.md 处理原始 data：保持 requestId、mapGroupId
// 与原 hash，整组写入仅生成草稿，不发布；幂等/冲突按 mapGroupId+hash 判定。
package maps

import (
	"errors"
	"strings"
)

// MapConfig 是 rcs-map 配置：站点、制品域数据库、监听地址与核心激活客户端地址。
type MapConfig struct {
	SiteID      string
	PGURL       string
	HTTPAddr    string
	GRPCAddr    string
	CoreAddr    string
	LayoutToken string // 布局接收 Bearer 令牌（Q04 可选身份；空则不启用）
	GrantSecret string // 制品读取授权签名密钥（Q06；空则未签名兼容）
}

// LoadConfig 从环境变量加载 rcs-map 配置，缺失必填项时报告字段名。
// 数据库连接由适配层配置（store.LoadDBConfig，RCS_DB_DSN/RCS_PG_URL）负责。
func LoadConfig(getenv func(string) string) (MapConfig, error) {
	cfg := MapConfig{
		SiteID:      strings.TrimSpace(getenv("RCS_SITE_ID")),
		PGURL:       strings.TrimSpace(getenv("RCS_PG_URL")),
		HTTPAddr:    envOr(getenv, "RCS_MAP_HTTP_ADDR", "127.0.0.1:9082"),
		GRPCAddr:    envOr(getenv, "RCS_MAP_GRPC_ADDR", "127.0.0.1:9083"),
		CoreAddr:    envOr(getenv, "RCS_CORE_ADDR", ""),
		LayoutToken: strings.TrimSpace(getenv("RCS_MAP_LAYOUT_TOKEN")),
		GrantSecret: strings.TrimSpace(getenv("RCS_MAP_GRANT_SECRET")),
	}
	var problems []error
	if cfg.SiteID == "" {
		problems = append(problems, errors.New("RCS_SITE_ID is required"))
	}
	if len(problems) > 0 {
		return MapConfig{}, errors.Join(problems...)
	}
	return cfg, nil
}

// envOr 返回环境变量值或默认值。
func envOr(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}
