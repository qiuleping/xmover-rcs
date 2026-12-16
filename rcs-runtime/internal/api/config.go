package api

import (
	"fmt"
	"strconv"
)

// Config 是 rcs-api 网关配置：站点与 V2.13 入口的登记信息及能力开关。
type Config struct {
	SiteID              string // 站点标识，映射内部 siteId
	WMSClientID         string // 登记的 WMS ClientId，请求声明必须匹配
	CoreAddr            string // rcs-core gRPC 地址
	HTTPAddr            string // 对外 HTTP 监听地址
	EnablePriority      bool   // /ep/rcs/v2.0/task/priority 开关
	EnableClear         bool   // /ep/rcs/v2.0/task/clear 开关
	StatusCallbackURL   string // /external/v2.0/task/status 回调地址
	ResourceCallbackURL string // /external/v2.0/resource/ctrl 回调地址
	CallbackClientID    string // 回传报文 ClientId（RCS 身份）
	EnableResourceCtrl  bool   // 可选资源控制回传开关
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
	return cfg, nil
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
