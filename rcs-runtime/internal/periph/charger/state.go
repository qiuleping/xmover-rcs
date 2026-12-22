package charger

import "time"

// Phase 是充电桩设备阶段（24 §4.2）。它是设备阶段，不是订单业务阶段，
// 不得投影到 BusinessPhase。
type Phase string

// 设备阶段取值。
const (
	// PhaseIdle 表示未持有桩位（核心未授权或已释放）。
	PhaseIdle Phase = "IDLE"
	// PhaseReserved 表示已为某车某会话预约桩位。
	PhaseReserved Phase = "RESERVED"
	// PhaseDocking 表示车辆正在停靠/对接。
	PhaseDocking Phase = "DOCKING"
	// PhaseStarting 表示已发 START，等待新鲜的 charging=true。
	PhaseStarting Phase = "STARTING"
	// PhaseCharging 表示充电中（以真实充电位为证据）。
	PhaseCharging Phase = "CHARGING"
	// PhaseStopping 表示已发 STOP，等待停充与杆回零证据。
	PhaseStopping Phase = "STOPPING"
	// PhaseStopped 表示已确认停充（实体桩含杆回零），允许车辆退出。
	PhaseStopped Phase = "STOPPED"
	// PhaseUndocking 表示车辆已离桩，等待释放桩位。
	PhaseUndocking Phase = "UNDOCKING"
	// PhaseReleased 表示桩位已释放。
	PhaseReleased Phase = "RELEASED"
	// PhaseFaulted 表示设备/杆故障，保持会话与桩位。
	PhaseFaulted Phase = "FAULTED"
	// PhaseUnknown 表示证据缺失/矛盾（失联、超时、杆未回零），需对账后恢复。
	PhaseUnknown Phase = "UNKNOWN"
)

// Quality 是状态证据新鲜度，对齐 24 §2.3 的 quality 语义。
type Quality string

// 状态证据新鲜度取值。
const (
	// QualityNone 表示从未收到合法状态帧（未知，不得当作 false）。
	QualityNone Quality = "NONE"
	// QualityFresh 表示证据在有效期内。
	QualityFresh Quality = "FRESH"
	// QualityStale 表示证据已超过 staleAfter，不可用于推进命令。
	QualityStale Quality = "STALE"
)

// machine 是充电桩阶段机：只由显式动作与新鲜状态证据推进，控制回执不构成完成证据。
// 超时与失联只把阶段降级为 UNKNOWN/FAULTED，从不自动释放桩位（P-13/P-14）。
type machine struct {
	cfg Config
	now func() time.Time

	phase     Phase
	owner     string
	sessionID string
	reason    string

	status        *Status
	observedAt    time.Time
	lastSuccessAt time.Time

	startSentAt   time.Time
	startDeadline time.Time
	stopSentAt    time.Time
	stopDeadline  time.Time

	resetPending bool
	resetSentAt  time.Time

	// 车端充电证据（虚拟桩判据；实体桩不使用）。
	vehicleCharging   *bool
	vehicleObservedAt time.Time
}

// newMachine 构造阶段机。
func newMachine(cfg Config, now func() time.Time) *machine {
	return &machine{cfg: cfg, now: now, phase: PhaseIdle}
}

// freshStatus 返回有效期内的状态；无帧或已过期返回 nil。
func (m *machine) freshStatus(now time.Time) *Status {
	if m.status == nil || m.observedAt.IsZero() {
		return nil
	}
	if now.Sub(m.observedAt) > m.cfg.StaleAfter {
		return nil
	}
	return m.status
}

// quality 计算当前证据新鲜度。
func (m *machine) quality(now time.Time) Quality {
	if m.status == nil {
		return QualityNone
	}
	if now.Sub(m.observedAt) > m.cfg.StaleAfter {
		return QualityStale
	}
	return QualityFresh
}

// applyStatus 记录一条已通过解码校验的状态并推进阶段；倒序采样不推进命令。
func (m *machine) applyStatus(st Status, at time.Time) {
	if !m.observedAt.IsZero() && at.Before(m.observedAt) {
		return
	}
	copied := st
	m.status = &copied
	m.observedAt = at
	if st.Healthy() {
		m.lastSuccessAt = at
	}
	m.advance(at)
}

// applyVehicleEvidence 记录车端充电证据（虚拟桩专用），倒序证据不推进命令。
func (m *machine) applyVehicleEvidence(charging bool, at time.Time) {
	if !m.vehicleObservedAt.IsZero() && at.Before(m.vehicleObservedAt) {
		return
	}
	value := charging
	m.vehicleCharging = &value
	m.vehicleObservedAt = at
	m.advance(at)
}

// vehicleChargingFresh 返回有效期内的车端充电状态；无证据或过期返回 nil。
func (m *machine) vehicleChargingFresh(now time.Time) *bool {
	if m.vehicleCharging == nil || m.vehicleObservedAt.IsZero() {
		return nil
	}
	if now.Sub(m.vehicleObservedAt) > m.cfg.StaleAfter {
		return nil
	}
	value := *m.vehicleCharging
	return &value
}

// timeoutReached 判断是否已越过截止时间；零值表示不设截止。
func (m *machine) timeoutReached(now, deadline time.Time) bool {
	return !deadline.IsZero() && now.After(deadline)
}

// fault 进入故障阶段并记录原因；保持 owner/会话以保护桩位。
func (m *machine) fault(reason string) {
	m.phase = PhaseFaulted
	m.reason = reason
}

// markReserved 登记预约（核心完成选桩与配额后投影到驱动）。
func (m *machine) markReserved(vehicleID, sessionID string) {
	m.owner = vehicleID
	m.sessionID = sessionID
	m.phase = PhaseReserved
	m.reason = ""
}

// markDocking 把阶段从预留推进到对接中。
func (m *machine) markDocking() {
	if m.phase == PhaseReserved || m.phase == PhaseIdle {
		m.phase = PhaseDocking
	}
}

// onStartSent 记录 START 已发出：进入 STARTING 并清空旧车端证据，等待新鲜充电位。
func (m *machine) onStartSent(now time.Time) {
	m.phase = PhaseStarting
	m.startSentAt = now
	m.startDeadline = now.Add(m.cfg.StartTimeout)
	m.reason = ""
	// 虚拟桩以 START 之后的车端证据为准，清空历史证据避免旧结论推进命令。
	m.vehicleCharging = nil
	m.vehicleObservedAt = time.Time{}
}

// onStopSent 记录 STOP 已发出：进入 STOPPING，等待停充与回零（或车端终态）。
func (m *machine) onStopSent(now time.Time) {
	m.phase = PhaseStopping
	m.stopSentAt = now
	m.stopDeadline = now.Add(m.cfg.StopTimeout)
	m.reason = ""
}

// onResetSent 记录维护复位已发出；故障清除必须以复位之后的新鲜无故障帧为证据。
func (m *machine) onResetSent(now time.Time) {
	m.resetPending = true
	m.resetSentAt = now
}

// onReleased 记录桩位释放：清空会话，保留最后状态供诊断。
func (m *machine) onReleased() {
	m.phase = PhaseReleased
	m.owner = ""
	m.sessionID = ""
	m.reason = ""
	m.startDeadline = time.Time{}
	m.stopDeadline = time.Time{}
}

// stopSettled 判断停充是否已有证据：实体桩要求 charging=false 且杆回零，
// 虚拟桩要求 STOP 之后的新鲜车端充电终态（P-13/P-14）。
func (m *machine) stopSettled(fresh *Status, now time.Time) bool {
	if m.cfg.ChargingType == ChargingTypeVirtual {
		value := m.vehicleChargingFresh(now)
		if value == nil || *value {
			return false
		}
		return !m.vehicleObservedAt.Before(m.stopSentAt)
	}
	return fresh != nil && !fresh.Charging && fresh.ActuatorHome
}

// advance 按当前时间与缓存证据推进阶段。
func (m *machine) advance(now time.Time) {
	fresh := m.freshStatus(now)
	if fresh != nil && !fresh.Healthy() {
		// 故障位优先于充电/完成位（旧状态优先级），进入 FAULTED 并保持会话。
		m.fault("设备/杆故障位有效")
		return
	}
	switch m.phase {
	case PhaseStarting:
		if m.cfg.ChargingType == ChargingTypeVirtual {
			value := m.vehicleChargingFresh(now)
			if value != nil && *value && !m.vehicleObservedAt.Before(m.startSentAt) {
				m.phase = PhaseCharging
				m.reason = ""
				return
			}
		} else if fresh != nil && fresh.Charging {
			m.phase = PhaseCharging
			m.reason = ""
			return
		}
		if m.cfg.ChargingType == ChargingTypeTouch && fresh == nil && !m.observedAt.IsZero() {
			m.phase = PhaseUnknown
			m.reason = "启充等待期间状态失联，保持桩位并待对账"
			return
		}
		if m.timeoutReached(now, m.startDeadline) {
			m.phase = PhaseUnknown
			m.reason = "启充等待 charging=true 超时，保持桩位并待对账"
		}
	case PhaseCharging:
		if m.cfg.ChargingType == ChargingTypeVirtual {
			if value := m.vehicleChargingFresh(now); value != nil && !*value {
				m.phase = PhaseStopped
				m.reason = "车端充电终态：已停止"
			}
			return
		}
		if fresh == nil {
			m.phase = PhaseUnknown
			m.reason = "充电中状态失联，保持桩位与会话"
			return
		}
		if !fresh.Charging {
			if fresh.ActuatorHome {
				m.phase = PhaseStopped
				m.reason = ""
			} else {
				m.phase = PhaseUnknown
				m.reason = "充电已结束但杆未回零，禁止离桩"
			}
		}
	case PhaseStopping:
		if m.stopSettled(fresh, now) {
			m.phase = PhaseStopped
			m.reason = ""
			return
		}
		if m.cfg.ChargingType == ChargingTypeTouch && fresh == nil {
			if m.timeoutReached(now, m.stopDeadline) {
				m.phase = PhaseUnknown
				m.reason = "停充等待回零期间状态失联/超时，保持桩位"
			}
			return
		}
		if m.timeoutReached(now, m.stopDeadline) {
			m.phase = PhaseUnknown
			m.reason = "停充未取得充电位与杆位证据，转 UNKNOWN 待对账"
		}
	case PhaseStopped:
		if m.cfg.ChargingType == ChargingTypeTouch && fresh != nil && !fresh.RobotOnPlace {
			m.phase = PhaseUndocking
			m.reason = "车辆已离桩，等待释放"
		}
	case PhaseFaulted:
		// 故障清除只认复位之后的新鲜无故障帧（P-15 复位需维护授权并读回）。
		if m.resetPending && fresh != nil && fresh.Healthy() &&
			!m.observedAt.Before(m.resetSentAt) {
			m.resetPending = false
			m.phase = PhaseUnknown
			m.reason = "维护复位已读回无故障，待核心重新对账后恢复"
		}
	case PhaseUnknown:
		if m.cfg.ChargingType == ChargingTypeVirtual {
			if value := m.vehicleChargingFresh(now); value != nil {
				if *value {
					m.phase = PhaseCharging
					m.reason = "状态恢复：车端充电中"
				} else {
					m.phase = PhaseStopped
					m.reason = "状态恢复：车端已停止充电"
				}
			}
			return
		}
		if fresh == nil {
			return
		}
		switch {
		case fresh.Charging:
			m.phase = PhaseCharging
			m.reason = "状态恢复：观察到充电中"
		case fresh.ActuatorHome:
			m.phase = PhaseStopped
			m.reason = "状态恢复：观察到充电结束且杆回零"
		}
	case PhaseReserved, PhaseDocking, PhaseUndocking, PhaseIdle, PhaseReleased:
		// 这些阶段由显式动作推进（对接、释放），状态证据只用于诊断与故障判定。
	}
}
