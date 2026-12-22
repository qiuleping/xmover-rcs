package charger

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Transport 是状态上报与控制的传输方式，由每台设备 profile 统一决定。
type Transport string

// 传输方式取值：充电桩走自定义 UDP/TCP，不经过 Modbus。
const (
	// TransportUDP 由充电桩主动上报状态，控制命令发往配置的设备端地址。
	TransportUDP Transport = "udp"
	// TransportTCP 由 RCS 连接充电桩并周期查询状态。
	TransportTCP Transport = "tcp"
)

// ChargingType 是充电类型：TOUCH 为实体触点/伸缩杆桩，VIRTUAL 为虚拟桩。
type ChargingType string

// 充电类型取值（旧配置 ChargingType 0/1 对应 TOUCH/VIRTUAL）。
const (
	// ChargingTypeTouch 表示实体桩：启停帧、充电位与杆回零是撤防/放行的必要证据。
	ChargingTypeTouch ChargingType = "TOUCH"
	// ChargingTypeVirtual 表示虚拟桩：只有软件标志，充停必须依赖车端证据。
	ChargingTypeVirtual ChargingType = "VIRTUAL"
)

// HandAutoPolarity 是手/自动位极性；现场未冻结时留空，驱动不得据此做联锁判断。
type HandAutoPolarity string

// 手自动极性取值。
const (
	// HandAutoUnfrozen 表示极性未冻结（24 §12 现场确认项）：该位只做诊断。
	HandAutoUnfrozen HandAutoPolarity = ""
	// HandAutoNormal 表示位为 1 即自动模式。
	HandAutoNormal HandAutoPolarity = "NORMAL"
	// HandAutoInverted 表示位为 0 才是自动模式。
	HandAutoInverted HandAutoPolarity = "INVERTED"
)

// 默认时间参数（旧 WCS 行为：TCP 查询约 0.5s、通信超时 3s、预约 300s）。
const (
	defaultIOTimeout      = 3 * time.Second
	defaultPollInterval   = 500 * time.Millisecond
	defaultStaleAfter     = 15 * time.Second
	defaultReserveTimeout = 300 * time.Second
	defaultStartTimeout   = 20 * time.Second // 旧实现 20 次按秒等待 charging
	defaultStopTimeout    = 5 * time.Second  // 旧实现 5 次等待停充
	maxPort               = 65535
)

// Endpoint 是设备端地址，也用于描述 UDP 允许的上报来源。
type Endpoint struct {
	// Host 是主机名或 IP。
	Host string
	// Port 是端口；作为 UDP 允许来源时 0 表示只固定主机、端口待现场确认。
	Port int
}

// Address 返回 host:port 形式地址（端口 0 时仅返回主机）。
func (e Endpoint) Address() string {
	if e.Port == 0 {
		return e.Host
	}
	return net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
}

// UDPListen 是 UDP 模式的本地监听与上报来源白名单。
type UDPListen struct {
	// Host 是本地监听地址。
	Host string
	// Port 是本地监听端口。
	Port int
	// AllowedSources 是允许的上报来源；为空则配置非法（来源不唯一时无法归属单桩）。
	AllowedSources []Endpoint
}

// Config 是一台充电桩的设备配置（24 §2.2 充电桩专有项）。
type Config struct {
	// SiteID/DeviceID 标识站点与设备，均为必填。
	SiteID   string
	DeviceID string
	// ProfileID 是设备 profile 标识（charger.legacyUdp.v1 等），用于诊断与版本冻结。
	ProfileID string
	// Enabled 为 false 时拒绝一切控制（禁用桩零启充）。
	Enabled bool
	// Transport 与 ChargingType 决定收发路径与判据。
	Transport    Transport
	ChargingType ChargingType

	// Endpoint 是设备端地址：UDP 控制目标或 TCP 连接目标。
	Endpoint Endpoint
	// Listen 仅 UDP 模式使用。
	Listen *UDPListen

	// AllowedVehicleIDs 与 AllowedVehicleTypes 是核心之外的第二道准入（空表示不限）。
	AllowedVehicleIDs   []string
	AllowedVehicleTypes []string

	// 资源与业务绑定：桩位资源、停靠点、功率分组。
	ResourceID   string
	DockPointID  string
	PowerGroupID string

	// ReserveTimeout 是预约有效期（历史 ReserveTime）。
	ReserveTimeout time.Duration
	// StaleAfter 是状态证据的新鲜度阈值，超过即视为失联。
	StaleAfter time.Duration
	// IOTimeout 是单次收发超时。
	IOTimeout time.Duration
	// PollInterval 是 TCP 模式的查询间隔。
	PollInterval time.Duration
	// StartTimeout/StopTimeout 是等待充电位/回零证据的最长时间，超时进入 UNKNOWN。
	StartTimeout time.Duration
	StopTimeout  time.Duration
	// HandAutoPolarity 现场冻结前保持 HandAutoUnfrozen。
	HandAutoPolarity HandAutoPolarity
}

// withDefaults 补齐未显式配置的时间参数（不改动业务字段）。
func (c Config) withDefaults() Config {
	if c.IOTimeout <= 0 {
		c.IOTimeout = defaultIOTimeout
	}
	if c.PollInterval <= 0 {
		c.PollInterval = defaultPollInterval
	}
	if c.StaleAfter <= 0 {
		c.StaleAfter = defaultStaleAfter
	}
	if c.ReserveTimeout <= 0 {
		c.ReserveTimeout = defaultReserveTimeout
	}
	if c.StartTimeout <= 0 {
		c.StartTimeout = defaultStartTimeout
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = defaultStopTimeout
	}
	return c
}

// Validate 校验配置并在启用前完成所有静态检查（P-01/P-10 的拒绝依据）。
// 非法配置必须在建立任何 socket 之前返回错误，保证"拒绝启用且零网络写"。
func (c Config) Validate() error {
	if strings.TrimSpace(c.SiteID) == "" {
		return fmt.Errorf("充电桩配置缺少 siteId")
	}
	if strings.TrimSpace(c.DeviceID) == "" {
		return fmt.Errorf("充电桩配置缺少 deviceId")
	}
	switch c.Transport {
	case TransportUDP, TransportTCP:
	default:
		return fmt.Errorf("充电桩 %s 传输方式 %q 非法（udp/tcp）", c.DeviceID, c.Transport)
	}
	switch c.ChargingType {
	case ChargingTypeTouch, ChargingTypeVirtual:
	default:
		return fmt.Errorf("充电桩 %s 充电类型 %q 非法（TOUCH/VIRTUAL）", c.DeviceID, c.ChargingType)
	}
	switch c.HandAutoPolarity {
	case HandAutoUnfrozen, HandAutoNormal, HandAutoInverted:
	default:
		return fmt.Errorf("充电桩 %s 手自动极性 %q 非法（空/NORMAL/INVERTED）",
			c.DeviceID, c.HandAutoPolarity)
	}
	if c.ChargingType == ChargingTypeVirtual {
		// 虚拟桩不产生实体帧：地址与监听配置不参与判据，也不做存在性要求。
		return nil
	}
	if strings.TrimSpace(c.Endpoint.Host) == "" {
		return fmt.Errorf("充电桩 %s 缺少设备端地址", c.DeviceID)
	}
	if c.Endpoint.Port <= 0 || c.Endpoint.Port > maxPort {
		return fmt.Errorf("充电桩 %s 设备端端口 %d 越界（1-%d）",
			c.DeviceID, c.Endpoint.Port, maxPort)
	}
	if c.Transport != TransportUDP {
		return nil
	}
	if c.Listen == nil {
		return fmt.Errorf("充电桩 %s UDP 模式缺少本地监听配置", c.DeviceID)
	}
	if strings.TrimSpace(c.Listen.Host) == "" {
		return fmt.Errorf("充电桩 %s UDP 监听地址为空", c.DeviceID)
	}
	if c.Listen.Port <= 0 || c.Listen.Port > maxPort {
		return fmt.Errorf("充电桩 %s UDP 监听端口 %d 越界（1-%d）",
			c.DeviceID, c.Listen.Port, maxPort)
	}
	if len(c.Listen.AllowedSources) == 0 {
		return fmt.Errorf("充电桩 %s UDP 模式缺少上报来源白名单", c.DeviceID)
	}
	seen := make(map[string]struct{}, len(c.Listen.AllowedSources))
	for _, src := range c.Listen.AllowedSources {
		host := strings.TrimSpace(src.Host)
		if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
			return fmt.Errorf("充电桩 %s 上报来源 %q 非法：来源必须唯一可归属", c.DeviceID, src.Host)
		}
		if src.Port < 0 || src.Port > maxPort {
			return fmt.Errorf("充电桩 %s 上报来源端口 %d 越界（0-%d）",
				c.DeviceID, src.Port, maxPort)
		}
		key := src.Address()
		if _, dup := seen[key]; dup {
			return fmt.Errorf("充电桩 %s 上报来源 %s 重复：来源不唯一时拒绝配置",
				c.DeviceID, key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// allowsVehicle 校验车辆白名单与车型白名单；两者都为空表示由核心独占准入。
func (c Config) allowsVehicle(vehicleID, vehicleType string) error {
	if err := c.allowsVehicleID(vehicleID); err != nil {
		return err
	}
	if len(c.AllowedVehicleTypes) > 0 {
		if vehicleType == "" {
			return fmt.Errorf("%w：车辆 %s 缺少车型，无法校验车型白名单",
				ErrVehicleNotAllowed, vehicleID)
		}
		if !containsString(c.AllowedVehicleTypes, vehicleType) {
			return fmt.Errorf("%w：车型 %s 不在白名单", ErrVehicleNotAllowed, vehicleType)
		}
	}
	return nil
}

// allowsVehicleID 只校验车辆白名单（预约阶段尚未取得车型）。
func (c Config) allowsVehicleID(vehicleID string) error {
	if len(c.AllowedVehicleIDs) > 0 && !containsString(c.AllowedVehicleIDs, vehicleID) {
		return fmt.Errorf("%w：车辆 %s 不在白名单", ErrVehicleNotAllowed, vehicleID)
	}
	return nil
}

// containsString 判断字符串切片是否包含目标值。
func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
