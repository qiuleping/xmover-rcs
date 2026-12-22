package periph

import "rcs.local/runtime/internal/periph/gate"

// gateDriver 把 P4 电动门驱动适配为 periph.Driver：只做观测类型转换，
// 开关门、常开常闭、超时与复位等设备语义仍全部留在 gate 包内。
type gateDriver struct {
	*gate.Driver
}

// NewGateDriver 将门驱动接入适配器（P1 工厂与测试共用）。
func NewGateDriver(driver *gate.Driver) Driver {
	if driver == nil {
		return nil
	}
	return gateDriver{Driver: driver}
}

// Observe 返回归一化观测：门包携带阶段/模式/多故障码/通行持有者，这里投影成
// 统一观测（健康与业务阶段正交）。故障位（含 FAULTED 模式、阶段 UNKNOWN 的
// 矛盾/超时）一律不伪造在线，交由适配器置 FAULTED/UNKNOWN。
func (d gateDriver) Observe() Observation {
	obs := d.Driver.Observe()
	faults := obs.Faults
	if len(faults) == 0 && obs.Fault != "" {
		faults = []string{obs.Fault}
	}
	out := Observation{
		Health:       HealthOnline,
		Phase:        string(obs.Phase),
		Faults:       faults,
		Completed:    obs.Completed,
		LastActivity: obs.LastActivity,
	}
	switch {
	case len(faults) > 0 || obs.State == "FAULTED":
		out.Health = HealthFaulted
	case obs.Phase == gate.PhaseUnknown:
		out.Health = HealthUnknown
	}
	// 通行持有者是车（门不产生无车持有）；门的资源标识不在 gate 驱动内，
	// 只投影持有车辆，资源侧仍由核心按通行资源记账。
	if obs.Holder != "" {
		out.Holds = []Holder{{VehicleID: obs.Holder, Source: "gate"}}
	}
	return out
}
