// Package periph 实现 rcs-periph 的外设接入与遥测诊断（D12）：四类设施动作
// Schema 校验、模拟驱动（现场握手）、PeripheralAdapter gRPC 服务、有界遥测
// 存储与诊断查询（配额隔离）。现场实物握手在 D20 验收（04机器人与设施接入.md §3）。
package periph

import (
	"fmt"
	"strconv"
	"strings"
)

// 支持的设施类型（外设动作 Schema 见 08服务间接口契约.md §4）。
const (
	KindGate     = "gate"
	KindLift     = "lift"
	KindConveyor = "conveyor"
	KindCharger  = "charger"
)

// 配额与容量默认值（08契约 §7：控制回执、遥测及查询分别配额）。
const (
	defaultTelemetryCapacity = 8192
	defaultBatchLimit        = 256 // 单批遥测样本上限
	defaultStaleAfter        = 30  // 秒：设施状态失联阈值
)

// Config 是 rcs-periph 进程配置。
type Config struct {
	SiteID            string
	GRPCAddr          string
	Devices           []DeviceConfig
	TelemetryCapacity int
	StaleAfter        int // 秒：设施状态失联阈值
}

// DeviceConfig 描述一台接入设施。
type DeviceConfig struct {
	ID   string
	Kind string
}

// LoadConfig 从环境变量加载：RCS_PERIPH_SITE_ID 与 RCS_PERIPH_GRPC_ADDR 必填。
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		SiteID:            getenv("RCS_PERIPH_SITE_ID"),
		GRPCAddr:          getenv("RCS_PERIPH_GRPC_ADDR"),
		TelemetryCapacity: envInt(getenv, "RCS_PERIPH_TELEMETRY_CAPACITY", defaultTelemetryCapacity),
		StaleAfter:        envInt(getenv, "RCS_PERIPH_STALE_AFTER", defaultStaleAfter),
	}
	if cfg.SiteID == "" {
		return Config{}, fmt.Errorf("缺少必填配置 RCS_PERIPH_SITE_ID")
	}
	if cfg.GRPCAddr == "" {
		return Config{}, fmt.Errorf("缺少必填配置 RCS_PERIPH_GRPC_ADDR")
	}
	devices := envOr(getenv, "RCS_PERIPH_DEVICES",
		"door-01:gate,elev-01:lift,roll-01:conveyor,charge-01:charger")
	for _, d := range strings.Split(devices, ",") {
		parts := strings.Split(strings.TrimSpace(d), ":")
		if len(parts) != 2 {
			return Config{}, fmt.Errorf("设施配置 %q 非法，需要 id:kind", d)
		}
		id, kind := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if id == "" || !supportedKind(kind) {
			return Config{}, fmt.Errorf("设施配置 %q 非法（kind 支持 gate/lift/conveyor/charger）", d)
		}
		cfg.Devices = append(cfg.Devices, DeviceConfig{ID: id, Kind: kind})
	}
	return cfg, nil
}

// supportedKind 判断设施类型是否受支持。
func supportedKind(kind string) bool {
	switch kind {
	case KindGate, KindLift, KindConveyor, KindCharger:
		return true
	}
	return false
}

// envOr 读取环境变量；空值时返回默认。
func envOr(getenv func(string) string, key, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return def
}

// envInt 读取整数环境变量；非法或缺省返回默认。
func envInt(getenv func(string) string, key string, def int) int {
	if v, err := strconv.Atoi(getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}
