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
// KindLift 保持机器人电梯语义（24 §1 与 25 V12-D1），货物提升机使用独立
// KindCargoLift，不复用 lift，避免同名把电梯命令发到提升机。
const (
	KindGate      = "gate"
	KindLift      = "lift"
	KindConveyor  = "conveyor"
	KindCharger   = "charger"
	KindCargoLift = "cargoLift"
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
// Channel/MoveTrigger 只对 cargoLift 生效（24 §8.1 地址块与 §8.3 moveTrigger）：
// Channel 缺省 1，MoveTrigger 缺省 ON_EXIT；其它设施类型不接受这两个参数。
type DeviceConfig struct {
	ID          string
	Kind        string
	Channel     int
	MoveTrigger string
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
		"door-01:gate,elev-01:lift,roll-01:conveyor,charge-01:charger,clift-01:cargoLift:1:ON_EXIT")
	for _, d := range strings.Split(devices, ",") {
		device, err := parseDevice(d)
		if err != nil {
			return Config{}, err
		}
		cfg.Devices = append(cfg.Devices, device)
	}
	return cfg, nil
}

// parseDevice 解析设施配置项：id:kind[:channel[:moveTrigger]]。
// channel/moveTrigger 仅 cargoLift 可用，非法编号或非法 moveTrigger 直接拒绝启用，
// 保证非法配置不产生任何网络写（P-31/P-38 前置）。
func parseDevice(raw string) (DeviceConfig, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) < 2 || len(parts) > 4 {
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法，需要 id:kind[:channel[:moveTrigger]]", raw)
	}
	id, kind := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if id == "" || !supportedKind(kind) {
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法（kind 支持 gate/lift/conveyor/charger/cargoLift）", raw)
	}
	device := DeviceConfig{ID: id, Kind: kind}
	if kind != KindCargoLift {
		if len(parts) > 2 {
			return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法（仅 cargoLift 支持 channel/moveTrigger）", raw)
		}
		return device, nil
	}
	device.Channel, device.MoveTrigger = 1, MoveTriggerOnExit
	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		channel, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil {
			return DeviceConfig{}, fmt.Errorf("设施配置 %q 通道 %q 非法（1–4）", raw, parts[2])
		}
		device.Channel = channel
	}
	if len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
		device.MoveTrigger = strings.TrimSpace(parts[3])
	}
	if err := validateCargoLiftProfile(cargoLiftProfileOf(&device)); err != nil {
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法: %w", raw, err)
	}
	return device, nil
}

// supportedKind 判断设施类型是否受支持。
func supportedKind(kind string) bool {
	switch kind {
	case KindGate, KindLift, KindConveyor, KindCharger, KindCargoLift:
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
