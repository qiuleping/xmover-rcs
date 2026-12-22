package charger

// 阶段机单测（P-12/P-13/P-14 的设备层判据）：启充成功只认新鲜充电位，停充必须
// 充电位与杆位同时满足，失联/超时只降级不释放。

import (
	"testing"
	"time"
)

// fakeClock 是可推进的测试时钟。
type fakeClock struct{ at time.Time }

// Now 返回当前测试时间。
func (c *fakeClock) Now() time.Time { return c.at }

// Advance 推进测试时间。
func (c *fakeClock) Advance(d time.Duration) { c.at = c.at.Add(d) }

// newTestMachine 构造实体桩阶段机（默认 staleAfter 15s、停充 5s、启充 20s）。
func newTestMachine(clock *fakeClock, chargingType ChargingType) *machine {
	cfg := Config{
		SiteID: "site-01", DeviceID: "charge-01",
		Enabled: true, Transport: TransportUDP, ChargingType: chargingType,
		StaleAfter: defaultStaleAfter, StartTimeout: defaultStartTimeout,
		StopTimeout: defaultStopTimeout,
	}
	return newMachine(cfg.withDefaults(), clock.Now)
}

// onPlaceStatus 构造"在位、未充电、杆回零"的状态。
func onPlaceStatus() Status {
	return Status{RobotOnPlace: true, ActuatorHome: true}
}

// TestMachineStartToCharging 断言 START 之后只有新鲜 charging=true 才进入 CHARGING。
func TestMachineStartToCharging(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.onStartSent(clock.Now())

	// 回执本身不推进：仍停留在 STARTING。
	if m.phase != PhaseStarting {
		t.Fatalf("START 已发应为 STARTING，得到 %s", m.phase)
	}
	st := onPlaceStatus()
	m.applyStatus(st, clock.Now())
	if m.phase != PhaseStarting {
		t.Fatalf("未充电时应保持 STARTING，得到 %s", m.phase)
	}

	charging := Status{RobotOnPlace: true, Charging: true, ActuatorStretching: true}
	clock.Advance(time.Second)
	m.applyStatus(charging, clock.Now())
	if m.phase != PhaseCharging {
		t.Fatalf("新鲜 charging=true 应进入 CHARGING，得到 %s", m.phase)
	}
}

// TestMachineStartTimeoutUnknown 断言启充超时只降级为 UNKNOWN，不释放会话。
func TestMachineStartTimeoutUnknown(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(onPlaceStatus(), clock.Now())
	m.onStartSent(clock.Now())

	clock.Advance(defaultStartTimeout + 100*time.Millisecond)
	m.advance(clock.Now())
	if m.phase != PhaseUnknown {
		t.Fatalf("启充超时应为 UNKNOWN，得到 %s", m.phase)
	}
	if m.owner != "AGV-1" || m.sessionID != "CHG-1" {
		t.Fatalf("超时后必须保留会话: owner=%s session=%s", m.owner, m.sessionID)
	}
}

// TestMachineStopNeedsChargingOffAndHome 断言 STOP 后 charging=1 或杆未回零都停在
// STOPPING/UNKNOWN，不得提前放行离桩（P-13）。
func TestMachineStopNeedsChargingOffAndHome(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(onPlaceStatus(), clock.Now())
	m.onStartSent(clock.Now())
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())
	if m.phase != PhaseCharging {
		t.Fatalf("准备条件失败: %s", m.phase)
	}

	m.onStopSent(clock.Now())
	// 回执成功但 charging=1：保持 STOPPING。
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())
	if m.phase != PhaseStopping {
		t.Fatalf("charging=1 时应保持 STOPPING，得到 %s", m.phase)
	}

	// charging=0 但杆未回零：仍不得判停充完成。
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true}, clock.Now())
	if m.phase != PhaseStopping {
		t.Fatalf("杆未回零时应保持 STOPPING，得到 %s", m.phase)
	}

	// charging=0 且杆回零：停充完成。
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, ActuatorHome: true}, clock.Now())
	if m.phase != PhaseStopped {
		t.Fatalf("充电位与杆位满足应进入 STOPPED，得到 %s", m.phase)
	}
}

// TestMachineStopTimeoutKeepsSession 断言停充超时进入 UNKNOWN 且保留会话与桩位。
func TestMachineStopTimeoutKeepsSession(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(onPlaceStatus(), clock.Now())
	m.onStartSent(clock.Now())
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())
	m.onStopSent(clock.Now())

	clock.Advance(defaultStopTimeout + time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())
	if m.phase != PhaseUnknown {
		t.Fatalf("停充超时应为 UNKNOWN，得到 %s", m.phase)
	}
	if m.owner != "AGV-1" {
		t.Fatalf("停充超时不得释放持有者，得到 %q", m.owner)
	}
}

// TestMachineStaleDuringCharging 断言状态过期后阶段转 UNKNOWN 且保留会话（P-14）。
func TestMachineStaleDuringCharging(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(onPlaceStatus(), clock.Now())
	m.onStartSent(clock.Now())
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())
	if m.phase != PhaseCharging {
		t.Fatalf("准备条件失败: %s", m.phase)
	}

	clock.Advance(defaultStaleAfter + time.Second)
	m.advance(clock.Now())
	if m.phase != PhaseUnknown {
		t.Fatalf("状态逾期应转 UNKNOWN，得到 %s", m.phase)
	}
	if m.owner != "AGV-1" || m.sessionID != "CHG-1" {
		t.Fatalf("失联必须保留资源证据: owner=%s session=%s", m.owner, m.sessionID)
	}
	if m.quality(clock.Now()) != QualityStale {
		t.Fatalf("逾期证据质量应为 STALE，得到 %s", m.quality(clock.Now()))
	}
}

// TestMachineFaultPriority 断言故障位优先于充电位，进入 FAULTED 并保留会话（P-14）。
func TestMachineFaultPriority(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(onPlaceStatus(), clock.Now())
	m.onStartSent(clock.Now())
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())

	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true, Fault: true}, clock.Now())
	if m.phase != PhaseFaulted {
		t.Fatalf("故障位有效应进入 FAULTED，得到 %s", m.phase)
	}
	if m.owner != "AGV-1" {
		t.Fatalf("故障不得清空持有者")
	}
}

// TestMachineVirtualNeedsVehicleEvidence 断言虚拟桩无车端证据不得判启充/停充成功（P-14）。
func TestMachineVirtualNeedsVehicleEvidence(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeVirtual)
	m.markReserved("AGV-1", "CHG-1")
	m.onStartSent(clock.Now())

	// 只有软件标志，没有车端证据：不得进入 CHARGING。
	clock.Advance(time.Second)
	m.advance(clock.Now())
	if m.phase != PhaseStarting {
		t.Fatalf("虚拟桩无证据应保持 STARTING，得到 %s", m.phase)
	}

	m.applyVehicleEvidence(true, clock.Now())
	if m.phase != PhaseCharging {
		t.Fatalf("车端充电证据应进入 CHARGING，得到 %s", m.phase)
	}

	m.onStopSent(clock.Now())
	// 停充前的旧证据（charging=true）不能作为停充证据。
	m.applyVehicleEvidence(true, clock.Now())
	if m.phase != PhaseStopping {
		t.Fatalf("车端仍充电应保持 STOPPING，得到 %s", m.phase)
	}
	clock.Advance(time.Second)
	m.applyVehicleEvidence(false, clock.Now())
	if m.phase != PhaseStopped {
		t.Fatalf("车端充电终态应进入 STOPPED，得到 %s", m.phase)
	}
}

// TestMachineStoppedToUndocking 断言停充后车辆离桩才推进到 UNDOCKING。
func TestMachineStoppedToUndocking(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(onPlaceStatus(), clock.Now())
	m.onStartSent(clock.Now())
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Charging: true}, clock.Now())
	m.onStopSent(clock.Now())
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, ActuatorHome: true}, clock.Now())
	if m.phase != PhaseStopped {
		t.Fatalf("准备条件失败: %s", m.phase)
	}

	clock.Advance(time.Second)
	m.applyStatus(Status{ActuatorHome: true}, clock.Now())
	if m.phase != PhaseUndocking {
		t.Fatalf("离桩后应进入 UNDOCKING，得到 %s", m.phase)
	}
}

// TestMachineResetNeedsReadback 断言故障复位必须读回新鲜无故障状态才清除（P-15）。
func TestMachineResetNeedsReadback(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	m := newTestMachine(clock, ChargingTypeTouch)
	m.markReserved("AGV-1", "CHG-1")
	m.applyStatus(Status{RobotOnPlace: true, Fault: true}, clock.Now())
	if m.phase != PhaseFaulted {
		t.Fatalf("准备条件失败: %s", m.phase)
	}

	m.onResetSent(clock.Now())
	// 复位后仍报故障：保持 FAULTED。
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true, Fault: true}, clock.Now())
	if m.phase != PhaseFaulted {
		t.Fatalf("故障仍在时应保持 FAULTED，得到 %s", m.phase)
	}
	// 读回无故障：转 UNKNOWN 等待核心对账。
	clock.Advance(time.Second)
	m.applyStatus(Status{RobotOnPlace: true}, clock.Now())
	if m.phase != PhaseUnknown {
		t.Fatalf("读回无故障应转 UNKNOWN，得到 %s", m.phase)
	}
}
