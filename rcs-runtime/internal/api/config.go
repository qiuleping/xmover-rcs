package api

import (
	"fmt"
	"strconv"
	"strings"
)

// Config 是 rcs-api 网关配置：站点与 V2.13 入口的登记信息、能力开关，
// 以及 D16 地图管理路由的 rcs-map 地址与管理令牌（token:siteId 登记）。
type Config struct {
	SiteID              string                       // 站点标识，映射内部 siteId
	WMSClientID         string                       // 登记的 WMS ClientId，请求声明必须匹配
	CoreAddr            string                       // rcs-core gRPC 地址
	HTTPAddr            string                       // 对外 HTTP 监听地址
	EnablePriority      bool                         // /ep/rcs/v2.0/task/priority 开关
	EnableClear         bool                         // /ep/rcs/v2.0/task/clear 开关
	StatusCallbackURL   string                       // /external/v2.0/task/status 回调地址
	ResourceCallbackURL string                       // /external/v2.0/resource/ctrl 回调地址
	CallbackClientID    string                       // 回传报文 ClientId（RCS 身份）
	EnableResourceCtrl  bool                         // 可选资源控制回传开关
	MapAddr             string                       // rcs-map gRPC 地址（配置后启用地图管理路由）
	AdminTokens         map[string]string            // 管理令牌 → 站点（Bearer 鉴权，08契约 §5）
	PolicyAdminTokens   map[string]string            // 策略写令牌 → 站点（独立于只读运维令牌，20 提案 §8.2）
	ConsoleTokens       map[string]ConsoleCredential // 控制台令牌 → 站点与可选主体（22 契约 Q10）
	PeriphAddr          string                       // rcs-periph gRPC 地址（配置后启用运维诊断路由，D17）
	MapUI               string                       // 地图编辑器界面模式：legacy/new/both（D16-2，默认 legacy）
	HAGateDir           string                       // D18 HA 门禁目录（配置后入站请求携带站点代次）
}

// 地图编辑器界面模式（D16-2）：旧 /ui/ 单页、新版 Vue 产物或两者并存。
const (
	mapUILegacy = "legacy"
	mapUINew    = "new"
	mapUIBoth   = "both"
)

// mapUIMode 返回规范化后的界面模式；直接构造 Config 时零值按 legacy 处理。
func (c Config) mapUIMode() string {
	if c.MapUI == "" {
		return mapUILegacy
	}
	return c.MapUI
}

// LoadConfig 从环境变量加载 rcs-api 配置，缺失必填项时报告字段名。
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		SiteID:              getenv("RCS_SITE_ID"),
		WMSClientID:         getenv("RCS_WMS_CLIENT_ID"),
		CoreAddr:            getenv("RCS_CORE_ADDR"),
		HTTPAddr:            getenv("RCS_HTTP_ADDR"),
		StatusCallbackURL:   getenv("RCS_WMS_CALLBACK_STATUS_URL"),
		ResourceCallbackURL: getenv("RCS_WMS_CALLBACK_RESOURCE_URL"),
		CallbackClientID:    getenv("RCS_WMS_CALLBACK_CLIENT_ID"),
		MapAddr:             getenv("RCS_MAP_ADDR"),
		PeriphAddr:          getenv("RCS_PERIPH_ADDR"),
		MapUI:               getenv("RCS_MAP_UI"),
		HAGateDir:           getenv("RCS_HA_GATE_DIR"),
	}
	// D16-2 界面开关：未配置默认 legacy，仅接受 legacy/new/both。
	if cfg.MapUI == "" {
		cfg.MapUI = mapUILegacy
	}
	switch cfg.MapUI {
	case mapUILegacy, mapUINew, mapUIBoth:
	default:
		return Config{}, fmt.Errorf("配置 RCS_MAP_UI 非法值 %q（可选 legacy/new/both）", cfg.MapUI)
	}
	if cfg.HTTPAddr == "" {
		cfg.HTTPAddr = "127.0.0.1:8080"
	}
	var missing []string
	if cfg.SiteID == "" {
		missing = append(missing, "RCS_SITE_ID")
	}
	if cfg.WMSClientID == "" {
		missing = append(missing, "RCS_WMS_CLIENT_ID")
	}
	if cfg.CoreAddr == "" {
		missing = append(missing, "RCS_CORE_ADDR")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("缺少必填配置: %v", missing)
	}
	// 能力开关默认关闭，站点启用后才开放对应能力（09WMS对接架构 §1）。
	for _, item := range []struct {
		key string
		dst *bool
	}{
		{"RCS_V213_ENABLE_PRIORITY", &cfg.EnablePriority},
		{"RCS_V213_ENABLE_CLEAR", &cfg.EnableClear},
		{"RCS_V213_ENABLE_RESOURCE_CTRL", &cfg.EnableResourceCtrl},
	} {
		b, err := envBool(getenv, item.key, false)
		if err != nil {
			return Config{}, err
		}
		*item.dst = b
	}
	// 管理令牌登记：RCS_API_ADMIN_TOKENS 格式 "token:siteId;token2:site2"（D16 授权管理路由）。
	cfg.AdminTokens = parseAdminTokens(getenv("RCS_API_ADMIN_TOKENS"))
	// 策略写令牌登记：独立于只读运维令牌，未配置时策略写路由 503
	// （20 提案 §8.2，不得回退到 RCS_API_ADMIN_TOKENS）。
	cfg.PolicyAdminTokens = parseAdminTokens(getenv("RCS_API_POLICY_ADMIN_TOKENS"))
	// 控制台处置令牌登记（22 契约 §3.1）：未配置时控制台路由 503 CONSOLE_DISABLED，
	// 不回退到运维或策略令牌集。
	cfg.ConsoleTokens = parseConsoleTokens(getenv("RCS_API_CONSOLE_TOKENS"))
	return cfg, nil
}

// ConsoleCredential 是控制台令牌登记的站点与可选可读主体。
// 主体为空时网关回退 console:<sha256 前 8 字节>，不落原始令牌。
type ConsoleCredential struct {
	SiteID      string
	PrincipalID string
}

// parseConsoleTokens 解析控制台令牌：token:siteId 或 token:siteId:principalName，
// 条目以分号分隔；非法条目（缺令牌/站点）跳过。
func parseConsoleTokens(raw string) map[string]ConsoleCredential {
	tokens := make(map[string]ConsoleCredential)
	for _, item := range strings.Split(raw, ";") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.SplitN(item, ":", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			continue
		}
		credential := ConsoleCredential{SiteID: parts[1]}
		if len(parts) == 3 {
			credential.PrincipalID = strings.TrimSpace(parts[2])
		}
		tokens[parts[0]] = credential
	}
	return tokens
}

// parseAdminTokens 解析管理令牌登记，非法条目（缺站点）返回空并记录跳过。
func parseAdminTokens(raw string) map[string]string {
	tokens := make(map[string]string)
	for _, item := range strings.Split(raw, ";") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.SplitN(item, ":", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			continue // 非法条目跳过（D17 审计记录）
		}
		tokens[parts[0]] = parts[1]
	}
	return tokens
}

// envBool 解析布尔环境变量，非法值返回错误。
func envBool(getenv func(string) string, key string, def bool) (bool, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("配置 %s 非法布尔值 %q", key, v)
	}
	return b, nil
}

// checkClient 校验请求 ClientId 与站点登记一致，不一致返回站点访问拒绝。
func (c Config) checkClient(clientID string) error {
	if clientID != c.WMSClientID {
		return fmt.Errorf("%w: 未登记客户端 %q", errSiteAccessDenied, clientID)
	}
	return nil
}
