package periph

// 驱动工厂与 profile 注册表（24 §2.2、D12-P1-a）：按设施配置的 profile 构造
// 驱动，模拟驱动（ProfileSim）只是注册表中的一种，未知 kind/profile 一律拒绝
// 启用而不是回落到模拟驱动；profile 与设施类型不匹配同样拒绝。

import "fmt"

// driverBuilder 按设施配置构造驱动（profile 已通过静态校验）。
type driverBuilder func(siteID string, cfg *DeviceConfig) (Driver, error)

// driverProfiles 是已登记的驱动 profile 注册表。
// 现场 profile 随 P3–P7 逐类登记：当前只有充电桩三档现场 profile 可构造，
// 门/电梯/输送线/货物提升机的现场 profile 由 checkProfileKind 明确拒绝。
var driverProfiles = map[string]driverBuilder{
	ProfileSim:            func(_ string, cfg *DeviceConfig) (Driver, error) { return newSimDriver(cfg), nil },
	ProfileChargerUDP:     newChargerDriver,
	ProfileChargerTCP:     newChargerDriver,
	ProfileChargerVirtual: newChargerDriver,
}

// NewDriver 按设施配置选择驱动：先规范化设施类型（lift→elevator），再按 profile
// 查注册表。未知 kind、未登记 profile、profile 与类型不匹配、缺少现场参数都返回
// 错误，调用方必须拒绝启用该设施（不回落模拟驱动）。
func NewDriver(siteID string, cfg *DeviceConfig) (Driver, error) {
	if cfg == nil {
		return nil, fmt.Errorf("设施驱动配置为空")
	}
	kind, ok := canonicalKind(cfg.Kind)
	if !ok {
		return nil, fmt.Errorf("设施 %s 类型 %q 未登记", cfg.ID, cfg.Kind)
	}
	profile := cfg.ProfileID
	if profile == "" {
		profile = ProfileSim
	}
	if err := checkProfileKind(profile, kind); err != nil {
		return nil, fmt.Errorf("设施 %s: %w", cfg.ID, err)
	}
	build, ok := driverProfiles[profile]
	if !ok {
		return nil, fmt.Errorf("设施 %s profile %q 未登记（驱动未接线）", cfg.ID, profile)
	}
	local := *cfg
	local.Kind = kind
	return build(siteID, &local)
}

// ProfileOf 返回设施实际生效的 profile 标识（空值按模拟驱动）：
// 能力矩阵、执行证据与诊断投影都使用同一标识，避免"配置是现场、上报写模拟"。
func ProfileOf(cfg *DeviceConfig) string {
	if cfg == nil || cfg.ProfileID == "" {
		return ProfileSim
	}
	return cfg.ProfileID
}
