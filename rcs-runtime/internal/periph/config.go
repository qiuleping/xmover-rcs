// Package periph 实现 rcs-periph 的外设接入与遥测诊断（D12）：设施动作
// Schema 校验、按 profile 选择的设施驱动（模拟驱动只是其中一种）、
// PeripheralAdapter gRPC 服务、有界遥测存储与诊断查询（配额隔离）。
// 现场实物握手在 D20 验收（04机器人与设施接入.md §3）。
package periph

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// 支持的设施类型（外设动作 Schema 见 08服务间接口契约.md §4）。
// KindLift 是机器人电梯的历史取值，保留为 KindElevator 的兼容别名（24 §1、
// 25 V12-D1）：配置里写 lift 会规范化为 elevator，动作仍兼容 lift.request_floor；
// 货物提升机使用独立 KindCargoLift，禁止复用 lift，避免同名把电梯命令发到提升机。
const (
	KindGate = "gate"
	// KindElevator 是机器人电梯的正式 kind（D12-Δ1 命名冻结）。
	KindElevator = "elevator"
	// KindLift 是 KindElevator 的兼容别名：现网 `elev-01:lift` 继续可用，
	// 别名永不接受 cargoLift.*（货物提升机走独立 kind）。
	KindLift      = "lift"
	KindConveyor  = "conveyor"
	KindCharger   = "charger"
	KindCargoLift = "cargoLift"
)

// 驱动 profile 标识：默认模拟驱动，其余为现场协议 profile（按 kind 白名单校验）。
const (
	// ProfileSim 是模拟驱动 profile（允许用于全部设施类型，仅测试/联调启用）。
	ProfileSim = "periph.sim.v1"
	// ProfileChargerUDP 是充电桩 UDP 主动上报 + 控制帧 profile。
	ProfileChargerUDP = "charger.legacyUdp.v1"
	// ProfileChargerTCP 是充电桩 TCP 轮询 + 控制帧 profile。
	ProfileChargerTCP = "charger.legacyTcp.v1"
	// ProfileChargerVirtual 是虚拟桩 profile（无实体帧，充停判据来自车端证据）。
	ProfileChargerVirtual = "charger.virtual.v1"
)

// 通道取值范围（24 §3.1 地址表）：门 0 表示 RemoteIO，其余类型从 1 开始。
// 货物提升机的通道上限（1–4）与 moveTrigger 取值由 cargoLift.go（D12-P7）登记，
// 此处不在重复声明，避免同一约束两处漂移。
const (
	gateChannelMax     = 10
	elevatorChannelMax = 5
	conveyorChannelMax = 15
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
// Kind 是规范化后的设施类型（配置写 lift 时为 elevator）；DeclaredKind 保留
// 配置原值供诊断与迁移对照。Channel/MoveTrigger 只对相应设施类型生效：
// Channel 缺省 1（门 0 表示 RemoteIO），MoveTrigger 缺省 ON_EXIT 且仅 cargoLift。
type DeviceConfig struct {
	ID           string
	Kind         string
	DeclaredKind string
	// Channel 是 PLC 通道（门 0–10、电梯 1–5、输送线 1–15、提升机 1–4）。
	Channel int
	// MoveTrigger 仅 cargoLift 使用（ON_EXIT/TARGET_WRITE）。
	MoveTrigger string
	// ProfileID 是驱动 profile；空表示模拟驱动（ProfileSim）。
	ProfileID string
	// Profile 是该设备的现场 profile 参数（无 profile 时为 nil）。
	Profile *DeviceProfile
}

// DeviceProfile 是设备 profile 参数（RCS_PERIPH_PROFILES，JSON 数组）。
// 目前只有充电桩有现场协议参数，其余设施类型的现场 profile 随 P4–P7 登记。
type DeviceProfile struct {
	DeviceID  string `json:"deviceId"`
	ProfileID string `json:"profileId"`
	// Enabled 为 false 表示桩已禁用（拒绝一切控制）；缺省视为启用。
	Enabled *bool `json:"enabled"`
	// Transport/ChargingType 仅充电桩使用（udp/tcp、TOUCH/VIRTUAL）。
	Transport    string         `json:"transport"`
	ChargingType string         `json:"chargingType"`
	Endpoint     ProfileHost    `json:"endpoint"`
	Listen       *ProfileListen `json:"listen"`
	// AllowedVehicleIDs/AllowedVehicleTypes 是核心之外的第二道准入（空表示不限）。
	AllowedVehicleIDs   []string `json:"allowedVehicleIds"`
	AllowedVehicleTypes []string `json:"allowedVehicleTypes"`
	// ResourceID/DockPointID/PowerGroupID 是桩位资源与供电配额绑定。
	ResourceID   string `json:"resourceId"`
	DockPointID  string `json:"dockPointId"`
	PowerGroupID string `json:"powerGroupId"`
}

// ProfileHost 是设备端地址（也用于 UDP 上报来源）。
type ProfileHost struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// ProfileListen 是充电桩 UDP 本地监听与上报来源白名单。
type ProfileListen struct {
	Host           string        `json:"host"`
	Port           int           `json:"port"`
	AllowedSources []ProfileHost `json:"allowedSources"`
}

// LoadConfig 从环境变量加载：RCS_PERIPH_SITE_ID 与 RCS_PERIPH_GRPC_ADDR 必填。
// 设施清单 RCS_PERIPH_DEVICES 为 id:kind[:channel[:moveTrigger]]；现场 profile
// 由 RCS_PERIPH_PROFILES 以 JSON 数组提供。任何未知 kind/profile、越界通道或
// 非法 moveTrigger 都在启动时拒绝启用（不回落模拟驱动）。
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
	profiles, err := parseProfiles(getenv("RCS_PERIPH_PROFILES"))
	if err != nil {
		return Config{}, err
	}
	if err := attachProfiles(cfg.Devices, profiles); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// parseDevice 解析设施配置项：id:kind[:channel[:moveTrigger]]。
// channel 按设施类型校验取值范围，moveTrigger 仅 cargoLift 可用；未知 kind 或
// 越界参数在启动阶段拒绝，保证非法配置不产生任何网络写（P-01/P-31/P-38）。
func parseDevice(raw string) (DeviceConfig, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) < 2 || len(parts) > 4 {
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法，需要 id:kind[:channel[:moveTrigger]]", raw)
	}
	id, declared := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	kind, ok := canonicalKind(declared)
	if !ok {
		return DeviceConfig{}, fmt.Errorf(
			"设施配置 %q 非法（kind 支持 gate/elevator(lift)/conveyor/charger/cargoLift）", raw)
	}
	if id == "" {
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法：缺少设备 ID", raw)
	}
	device := DeviceConfig{ID: id, Kind: kind, DeclaredKind: declared, ProfileID: ProfileSim}
	if kind == KindCharger {
		if len(parts) > 2 {
			return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法：充电桩不使用 channel/moveTrigger", raw)
		}
		return device, nil
	}
	device.Channel = 1
	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		channel, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil {
			return DeviceConfig{}, fmt.Errorf("设施配置 %q 通道 %q 非法：需要整数", raw, parts[2])
		}
		device.Channel = channel
	}
	if err := validateChannel(kind, device.Channel); err != nil {
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法: %w", raw, err)
	}
	if kind == KindCargoLift {
		device.MoveTrigger = MoveTriggerOnExit
		if len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
			device.MoveTrigger = strings.TrimSpace(parts[3])
		}
		// 提升机通道与 moveTrigger 另按 P7 profile 冻结口径校验（零写前置）。
		if err := validateCargoLiftProfile(cargoLiftProfileOf(&device)); err != nil {
			return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法: %w", raw, err)
		}
	} else if len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
		// 只有 cargoLift 支持 moveTrigger：其它类型带第四段直接拒绝，避免静默忽略。
		return DeviceConfig{}, fmt.Errorf("设施配置 %q 非法：仅 cargoLift 支持 moveTrigger", raw)
	}
	return device, nil
}

// validateChannel 按设施类型校验通道取值范围（门 0 为 RemoteIO）。
func validateChannel(kind string, channel int) error {
	switch kind {
	case KindGate:
		if channel < 0 || channel > gateChannelMax {
			return fmt.Errorf("门通道 %d 越界（0-%d，0 为 RemoteIO）", channel, gateChannelMax)
		}
	case KindElevator:
		if channel < 1 || channel > elevatorChannelMax {
			return fmt.Errorf("电梯通道 %d 越界（1-%d）", channel, elevatorChannelMax)
		}
	case KindConveyor:
		if channel < 1 || channel > conveyorChannelMax {
			return fmt.Errorf("输送线通道 %d 越界（1-%d）", channel, conveyorChannelMax)
		}
	case KindCargoLift:
		if channel < 1 || channel > cargoLiftChannelMax {
			return fmt.Errorf("货物提升机通道 %d 越界（1-%d）", channel, cargoLiftChannelMax)
		}
	}
	return nil
}

// canonicalKind 把配置 kind 规范化为设施类型；lift 是 elevator 的兼容别名。
func canonicalKind(kind string) (string, bool) {
	switch strings.TrimSpace(kind) {
	case KindGate:
		return KindGate, true
	case KindLift, KindElevator:
		return KindElevator, true
	case KindConveyor:
		return KindConveyor, true
	case KindCharger:
		return KindCharger, true
	case KindCargoLift:
		return KindCargoLift, true
	}
	return "", false
}

// FacilityKindFromAction 由设施动作类型（"kind.action" 的前缀）推导运营台 kind，
// 与 canonicalKind 同源：lift 与 elevator 都归 ELEVATOR（不产生两个电梯类），
// cargoLift 归 CARGO_LIFT。未知前缀返回 ok=false，调用方不得猜测类别。
func FacilityKindFromAction(actionType string) (string, bool) {
	prefix, _, found := strings.Cut(strings.TrimSpace(actionType), ".")
	if !found || prefix == "" {
		return "", false
	}
	kind, ok := canonicalKind(prefix)
	if !ok {
		return "", false
	}
	switch kind {
	case KindGate:
		return "GATE", true
	case KindElevator:
		return "ELEVATOR", true
	case KindConveyor:
		return "CONVEYOR", true
	case KindCharger:
		return "CHARGER", true
	case KindCargoLift:
		return "CARGO_LIFT", true
	}
	return "", false
}

// FacilityKindPrefixes 返回运营台 kind 对应的动作前缀（ELEVATOR 同时含 lift/elevator），
// 供只读投影把 kind 筛选下推到 action_type 前缀。未知 kind 返回 ok=false。
func FacilityKindPrefixes(kind string) ([]string, bool) {
	switch strings.ToUpper(strings.TrimSpace(kind)) {
	case "GATE":
		return []string{KindGate}, true
	case "ELEVATOR":
		return []string{KindLift, KindElevator}, true
	case "CARGO_LIFT":
		return []string{KindCargoLift}, true
	case "CONVEYOR":
		return []string{KindConveyor}, true
	case "CHARGER":
		return []string{KindCharger}, true
	}
	return nil, false
}

// parseProfiles 解析 RCS_PERIPH_PROFILES（JSON 数组）；空值返回空集合。
func parseProfiles(raw string) ([]DeviceProfile, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var profiles []DeviceProfile
	if err := json.Unmarshal([]byte(raw), &profiles); err != nil {
		return nil, fmt.Errorf("配置 RCS_PERIPH_PROFILES 非法 JSON: %w", err)
	}
	return profiles, nil
}

// attachProfiles 把 profile 绑定到设施配置：未知 profile、设备不存在、profile
// 与设施类型不匹配（例如把 charger.* 配到门上）一律拒绝启用。
func attachProfiles(devices []DeviceConfig, profiles []DeviceProfile) error {
	index := make(map[string]int, len(devices))
	for i := range devices {
		index[devices[i].ID] = i
	}
	seen := make(map[string]struct{}, len(profiles))
	for i := range profiles {
		p := &profiles[i]
		if strings.TrimSpace(p.DeviceID) == "" {
			return fmt.Errorf("设备 profile #%d 缺少 deviceId", i)
		}
		if _, dup := seen[p.DeviceID]; dup {
			return fmt.Errorf("设备 %s 重复登记 profile", p.DeviceID)
		}
		seen[p.DeviceID] = struct{}{}
		idx, ok := index[p.DeviceID]
		if !ok {
			return fmt.Errorf("设备 profile %s 没有对应的设施清单项", p.DeviceID)
		}
		kind := devices[idx].Kind
		if err := checkProfileKind(p.ProfileID, kind); err != nil {
			return fmt.Errorf("设备 %s profile 非法: %w", p.DeviceID, err)
		}
		devices[idx].ProfileID = p.ProfileID
		devices[idx].Profile = p
	}
	return nil
}

// checkProfileKind 校验 profile 是否可用于该设施类型（未登记 profile 直接拒绝）。
func checkProfileKind(profileID, kind string) error {
	switch {
	case profileID == "" || profileID == ProfileSim:
		return nil
	case strings.HasPrefix(profileID, "charger."):
		if !knownChargerProfile(profileID) {
			return fmt.Errorf("profile %q 未登记", profileID)
		}
		if kind != KindCharger {
			return fmt.Errorf("profile %q 只能用于充电桩，不能用于 %s", profileID, kind)
		}
		return nil
	case strings.HasPrefix(profileID, "gate."), strings.HasPrefix(profileID, "elevator."),
		strings.HasPrefix(profileID, "conveyor."), strings.HasPrefix(profileID, "cargoLift."):
		// 门（P4）/提升机（P7）/电梯（P5）驱动已交付但未登记进 profile 工厂
		// （由 RegisterDriver 注入），输送线（P6）现场驱动未交付：
		// 显式拒绝而不是回落模拟驱动。
		return fmt.Errorf("profile %q 未接入驱动工厂（现场驱动需注入或尚未交付）", profileID)
	}
	return fmt.Errorf("profile %q 未登记", profileID)
}

// knownChargerProfile 判断充电桩 profile 是否已登记。
func knownChargerProfile(profileID string) bool {
	switch profileID {
	case ProfileChargerUDP, ProfileChargerTCP, ProfileChargerVirtual:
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
