package periph

import "rcs.local/runtime/internal/periph/elevator"

// elevatorDriver 把 P5 机器人电梯驱动适配为 periph.Driver：只做观测类型转换，
// 呼梯/入梯/关门/选层/开门/离梯/清零/释放与复位等设备语义仍全部留在 elevator 包内。
// 设施 kind 正式名为 elevator，`lift` 仅作为兼容别名复用同一套动作与守卫。
type elevatorDriver struct {
	*elevator.Driver
}

// NewElevatorDriver 将电梯驱动接入适配器（P1 工厂与测试共用）。
func NewElevatorDriver(driver *elevator.Driver) Driver {
	if driver == nil {
		return nil
	}
	return elevatorDriver{Driver: driver}
}

// Observe 返回统一观测：电梯包携带阶段/门侧/楼层/多故障码/轿厢持有者，这里投影
// 成统一观测（健康与业务阶段正交）。故障位或阶段 UNKNOWN（超时/矛盾/失联）
// 一律不伪造在线，交由适配器置 FAULTED/UNKNOWN。
func (d elevatorDriver) Observe() Observation {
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
	case obs.Phase == elevator.PhaseUnknown:
		out.Health = HealthUnknown
	}
	// 轿厢持有者是车；跨层期间由同一 handoffId 独占持有，释放后才清空。
	if obs.Holder != "" {
		out.Holds = []Holder{{VehicleID: obs.Holder, SessionID: obs.Handoff, Source: "elevator"}}
	}
	return out
}
