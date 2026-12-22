package periph

// 充电桩现场驱动接线（D12-P1-a + D12-P3）：把 internal/periph/charger 的设备
// 驱动适配成 periph.Driver。协议编解码、阶段机与零写守卫都在 charger 包内，
// 这里只做配置映射、能力矩阵与统一观测投影，不重复实现设备语义。
//
// 充电语义边界（24 §2.4）：`charger.start` 的完成证据是新鲜 `charging=true`，
// 该命令 SUCCEEDED 只表示"物理启充动作完成"；充电业务仍由阶段 CHARGING 表达，
// 直到 stop 证据到达才结束（长充电不得当短动作，也不得用"启动成功"判定充电结束）。

import (
	"context"
	"fmt"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/charger"
)

// chargerDriver 是充电桩现场驱动的适配器。
type chargerDriver struct {
	deviceID   string
	resourceID string
	drv        *charger.Driver
}

// newChargerDriver 按充电桩 profile 构造现场驱动：静态校验先于任何 socket 建立
// （非法配置拒绝启用且零网络写），Open 只对实体桩监听/连接。
func newChargerDriver(siteID string, cfg *DeviceConfig) (Driver, error) {
	ccfg, err := chargerConfigOf(siteID, cfg)
	if err != nil {
		return nil, err
	}
	drv, err := charger.New(ccfg)
	if err != nil {
		return nil, fmt.Errorf("充电桩 %s 配置非法: %w", cfg.ID, err)
	}
	if err := drv.Open(context.Background()); err != nil {
		return nil, fmt.Errorf("充电桩 %s 连接失败: %w", cfg.ID, err)
	}
	resourceID := cfg.Profile.ResourceID
	if resourceID == "" {
		resourceID = cfg.Profile.DockPointID
	}
	if resourceID == "" {
		resourceID = cfg.ID
	}
	return &chargerDriver{deviceID: cfg.ID, resourceID: resourceID, drv: drv}, nil
}

// chargerConfigOf 把 periph 设备 profile 映射成充电桩驱动配置。
func chargerConfigOf(siteID string, cfg *DeviceConfig) (charger.Config, error) {
	p := cfg.Profile
	if p == nil {
		return charger.Config{}, fmt.Errorf("充电桩 %s 缺少 profile 参数（RCS_PERIPH_PROFILES）", cfg.ID)
	}
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	transport := p.Transport
	// 虚拟桩不建立任何 socket，transport 仅为配置齐备占位（驱动仍要求合法取值）。
	if transport == "" && cfg.ProfileID == ProfileChargerVirtual {
		transport = string(charger.TransportUDP)
	}
	cc := charger.Config{
		SiteID:              siteID,
		DeviceID:            cfg.ID,
		ProfileID:           cfg.ProfileID,
		Enabled:             enabled,
		Transport:           charger.Transport(transport),
		ChargingType:        charger.ChargingType(p.ChargingType),
		Endpoint:            charger.Endpoint{Host: p.Endpoint.Host, Port: p.Endpoint.Port},
		AllowedVehicleIDs:   p.AllowedVehicleIDs,
		AllowedVehicleTypes: p.AllowedVehicleTypes,
		ResourceID:          p.ResourceID,
		DockPointID:         p.DockPointID,
		PowerGroupID:        p.PowerGroupID,
		HandAutoPolarity:    charger.HandAutoUnfrozen,
	}
	if p.Listen != nil {
		listen := &charger.UDPListen{Host: p.Listen.Host, Port: p.Listen.Port}
		for _, src := range p.Listen.AllowedSources {
			listen.AllowedSources = append(listen.AllowedSources,
				charger.Endpoint{Host: src.Host, Port: src.Port})
		}
		cc.Listen = listen
	}
	return cc, nil
}

// Kind 返回设施类型。
func (d *chargerDriver) Kind() string { return KindCharger }

// Capabilities 返回充电桩动作矩阵（含拆分停充与释放）。
func (d *chargerDriver) Capabilities() []*rcsv1.SupportedAction {
	return supportedFromTypes(d.drv.ActionTypes())
}

// Send 下发充电桩动作（驱动侧零写守卫：禁用/白名单/在位/故障/持有者/在途）。
func (d *chargerDriver) Send(commandID string, action *rcsv1.DeviceAction) error {
	return d.drv.Send(commandID, action)
}

// Query 返回命令执行状态。
func (d *chargerDriver) Query(commandID string) rcsv1.ExecutionState { return d.drv.Query(commandID) }

// CommandStates 返回全部命令状态副本。
func (d *chargerDriver) CommandStates() map[string]rcsv1.ExecutionState {
	return d.drv.CommandStates()
}

// Observe 把充电桩驱动观测投影成统一观测：通信健康、设备阶段、充电证据
// （三态）与桩位占用/持有分列，调用方无法从"启充成功"推断"充电结束"。
func (d *chargerDriver) Observe() Observation {
	src := d.drv.Observe()
	obs := Observation{
		Health:        chargerHealth(src),
		Phase:         string(src.Phase),
		Faults:        src.Faults,
		Quality:       string(src.Quality),
		ObservedAt:    src.ObservedAt,
		LastSuccessAt: src.LastSuccessAt,
		ValidUntil:    src.ValidUntil,
	}
	// 充电证据：有实体状态帧用帧内位；虚拟桩用阶段（阶段只由车端证据推进）。
	switch {
	case src.Status != nil:
		charging := src.Status.Charging
		obs.Charging = &charging
		occupancy := OccupancyFree
		if src.Status.RobotOnPlace {
			occupancy = OccupancyOccupied
		}
		obs.Resources = append(obs.Resources, ResourceObservation{
			ResourceID: d.resourceID, Occupancy: occupancy,
			SourceID: d.deviceID, ObservedAt: src.ObservedAt,
		})
	case src.Phase == charger.PhaseCharging:
		charging := true
		obs.Charging = &charging
	case src.Phase == charger.PhaseStopped:
		charging := false
		obs.Charging = &charging
	}
	// 桩位持有者：有 owner 才有持有，失联时驱动保留 owner，这里同样保留。
	if src.Owner != "" {
		obs.Holds = append(obs.Holds, Holder{
			ResourceID: d.resourceID, VehicleID: src.Owner,
			SessionID: src.SessionID, Source: d.deviceID,
		})
	}
	return obs
}

// ReportVehicleCharge 转发车端充电证据（虚拟桩判据）；实体桩由驱动拒绝。
func (d *chargerDriver) ReportVehicleCharge(vehicleID string, charging bool, at time.Time) bool {
	return d.drv.ReportVehicleCharge(vehicleID, charging, at) == nil
}

// Close 关闭传输层（已采集证据保留供对账与诊断）。
func (d *chargerDriver) Close() error { return d.drv.Close() }

// chargerHealth 把充电桩证据新鲜度/故障投影成通信健康状态。
func chargerHealth(src charger.Observation) Health {
	switch src.Phase {
	case charger.PhaseFaulted:
		return HealthFaulted
	case charger.PhaseUnknown:
		return HealthUnknown
	}
	switch src.Quality {
	case charger.QualityFresh:
		return HealthOnline
	case charger.QualityStale:
		return HealthOffline
	}
	// 无实体状态帧（虚拟桩等）：证据来自车端，保持未知而不是伪造在线。
	return HealthUnknown
}
