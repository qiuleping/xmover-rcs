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

// Observe 返回归一化观测：门包额外携带阶段/模式/故障码，适配器按基础字段投影。
func (d gateDriver) Observe() Observation {
	obs := d.Driver.Observe()
	return Observation{
		State:        obs.State,
		Fault:        obs.Fault,
		Completed:    obs.Completed,
		LastActivity: obs.LastActivity,
	}
}
