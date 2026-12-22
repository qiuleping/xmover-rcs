package periph

import "rcs.local/runtime/internal/periph/conveyor"

// conveyorDriver 把 P6 输送线驱动适配为 periph.Driver：只做观测类型转换，
// 交接阶段机、货位与车尾守卫、超时与复位等设备语义仍全部留在 conveyor 包内。
type conveyorDriver struct {
	*conveyor.Driver
}

// NewConveyorDriver 将输送线驱动接入适配器（P1 工厂与测试共用）。
func NewConveyorDriver(driver *conveyor.Driver) Driver {
	if driver == nil {
		return nil
	}
	return conveyorDriver{Driver: driver}
}

// Observe 返回归一化观测：输送线包携带阶段/故障/工位持有者，这里投影成统一观测
// （健康与业务阶段正交）。故障位或故障态一律不伪造在线；阶段 UNKNOWN 表示隔离
// （回显矛盾/超时/失联），按 UNKNOWN 投影，禁止据此推进业务。
func (d conveyorDriver) Observe() Observation {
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
	case obs.Phase == conveyor.PhaseUnknown:
		out.Health = HealthUnknown
	}
	// 工位持有者是车：工位/通道由输送线驱动与核心共同记账，这里只投影持有车辆
	// 与被持工位，便于诊断与对账时定位"谁占着这个工位"。
	if obs.Holder != "" {
		out.Holds = []Holder{{
			ResourceID: obs.StationPoint, VehicleID: obs.Holder, Source: "conveyor",
		}}
	}
	return out
}
