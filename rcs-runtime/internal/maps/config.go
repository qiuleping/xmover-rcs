// Package maps 实现 rcs-map：地图草稿、布局接收与发布制品管理（D08）。
//
// 布局接收按 00布局结果接收接口.md 处理原始 data：保持 requestId、mapGroupId
// 与原 hash，整组写入仅生成草稿，不发布；幂等/冲突按 mapGroupId+hash 判定。
package maps

import (
	"errors"
	"strconv"
	"strings"
	"time"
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

	ImportTTL             time.Duration // 导入候选有效期（R5：默认 30 分钟，站点可配）
	ExportFormatVersion   string        // 草稿导出默认格式版本（R12）
	ManifestFormatVersion string        // 发布清单格式版本（R13：空按 v1；v2 需版本四项）
	// SnapshotCacheEntries 是按草稿修订缓存编译快照的条数（MAP-009 规模优化）：
	// 每个条目保存整站文档引用、节点表与连接索引，二进制制品下 10 万节点/20 万边
	// 常驻约 60 MiB，默认 2。
	SnapshotCacheEntries int
	// CompileCacheEntries 是按文档内容摘要复用单图解码结果与邻接表的条数
	// （MAP-009 S2 增量编译）：10 图站点约 10 条，默认 24（2–3 个修订的余量）。
	CompileCacheEntries int
	// PreviewSameLimit / PreviewCrossLimit 是路线预览的同图与跨图/跨层并发上限
	// （MAP-009 S3 准入）：超出立即返回可重试的 ResourceExhausted。
	PreviewSameLimit  int
	PreviewCrossLimit int
	// PreviewBudget 是单请求试算预算：超时中止并降级为不带预览的结果；0=关闭。
	PreviewBudget time.Duration
	// Prewarm 为真时编译快照后异步预热邻接表；PrewarmMaps 限制预热图数（0=全部）。
	Prewarm     bool
	PrewarmMaps int
}

// LoadConfig 从环境变量加载 rcs-map 配置，缺失必填项时报告字段名。
// 数据库连接由适配层配置（store.LoadDBConfig，RCS_DB_DSN/RCS_PG_URL）负责。
func LoadConfig(getenv func(string) string) (MapConfig, error) {
	importTTL := defaultImportTTL
	if raw := strings.TrimSpace(getenv("RCS_MAP_IMPORT_TTL_MINUTES")); raw != "" {
		minutes, err := strconv.Atoi(raw)
		if err != nil || minutes <= 0 {
			return MapConfig{}, errors.New("RCS_MAP_IMPORT_TTL_MINUTES 必须是正整数（分钟）")
		}
		importTTL = time.Duration(minutes) * time.Minute
	}
	manifestFormat := strings.TrimSpace(getenv("RCS_MAP_MANIFEST_FORMAT_VERSION"))
	if !isSupportedSchemaVersion(manifestFormat) {
		return MapConfig{}, errors.New("RCS_MAP_MANIFEST_FORMAT_VERSION 仅支持 v1/v2")
	}
	snapshotCacheEntries := 2
	if raw := strings.TrimSpace(getenv("RCS_MAP_SNAPSHOT_CACHE_ENTRIES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 8 {
			return MapConfig{}, errors.New("RCS_MAP_SNAPSHOT_CACHE_ENTRIES 必须是 1–8 的整数")
		}
		snapshotCacheEntries = n
	}
	compileCacheEntries := 24
	if raw := strings.TrimSpace(getenv("RCS_MAP_COMPILE_CACHE_ENTRIES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 8 || n > 64 {
			return MapConfig{}, errors.New("RCS_MAP_COMPILE_CACHE_ENTRIES 必须是 8–64 的整数")
		}
		compileCacheEntries = n
	}
	previewSameLimit := 8
	if raw := strings.TrimSpace(getenv("RCS_MAP_PREVIEW_SAME_LIMIT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 64 {
			return MapConfig{}, errors.New("RCS_MAP_PREVIEW_SAME_LIMIT 必须是 1–64 的整数")
		}
		previewSameLimit = n
	}
	previewCrossLimit := 4
	if raw := strings.TrimSpace(getenv("RCS_MAP_PREVIEW_CROSS_LIMIT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 64 {
			return MapConfig{}, errors.New("RCS_MAP_PREVIEW_CROSS_LIMIT 必须是 1–64 的整数")
		}
		previewCrossLimit = n
	}
	previewBudgetMs := 200
	if raw := strings.TrimSpace(getenv("RCS_MAP_PREVIEW_BUDGET_MS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 5000 {
			return MapConfig{}, errors.New("RCS_MAP_PREVIEW_BUDGET_MS 必须是 0–5000 的整数（0=关闭）")
		}
		previewBudgetMs = n
	}
	prewarm := true
	if raw := strings.TrimSpace(getenv("RCS_MAP_PREWARM")); raw != "" {
		switch raw {
		case "0", "false", "off":
			prewarm = false
		case "1", "true", "on":
			prewarm = true
		default:
			return MapConfig{}, errors.New("RCS_MAP_PREWARM 仅支持 0/1（或 true/false）")
		}
	}
	prewarmMaps := 0
	if raw := strings.TrimSpace(getenv("RCS_MAP_PREWARM_MAPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 64 {
			return MapConfig{}, errors.New("RCS_MAP_PREWARM_MAPS 必须是 0–64 的整数（0=全部）")
		}
		prewarmMaps = n
	}
	cfg := MapConfig{
		SiteID:                strings.TrimSpace(getenv("RCS_SITE_ID")),
		PGURL:                 strings.TrimSpace(getenv("RCS_PG_URL")),
		HTTPAddr:              envOr(getenv, "RCS_MAP_HTTP_ADDR", "127.0.0.1:9082"),
		GRPCAddr:              envOr(getenv, "RCS_MAP_GRPC_ADDR", "127.0.0.1:9083"),
		CoreAddr:              envOr(getenv, "RCS_CORE_ADDR", ""),
		LayoutToken:           strings.TrimSpace(getenv("RCS_MAP_LAYOUT_TOKEN")),
		GrantSecret:           strings.TrimSpace(getenv("RCS_MAP_GRANT_SECRET")),
		ImportTTL:             importTTL,
		ExportFormatVersion:   envOr(getenv, "RCS_MAP_EXPORT_FORMAT_VERSION", defaultExportFormatVersion),
		ManifestFormatVersion: normalizeSchemaVersion(manifestFormat),
		SnapshotCacheEntries:  snapshotCacheEntries,
		CompileCacheEntries:   compileCacheEntries,
		PreviewSameLimit:      previewSameLimit,
		PreviewCrossLimit:     previewCrossLimit,
		PreviewBudget:         time.Duration(previewBudgetMs) * time.Millisecond,
		Prewarm:               prewarm,
		PrewarmMaps:           prewarmMaps,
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
