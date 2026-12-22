package charger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 充电桩动作类型（24 §2.3）。stop_only 拆分停充，release 只释放桩位。
const (
	// ActionStart 启动充电。
	ActionStart = "charger.start"
	// ActionStop 停止充电。
	ActionStop = "charger.stop"
	// ActionStopOnly 只停充、不释放桩位。
	ActionStopOnly = "charger.stop_only"
	// ActionRelease 释放桩位（要求已停充且车辆已离桩）。
	ActionRelease = "charger.release"
)

// 驱动级拒绝原因：所有"零写"场景都必须在任何网络写之前返回明确错误。
var (
	// ErrDeviceDisabled 表示桩已禁用，拒绝一切控制。
	ErrDeviceDisabled = errors.New("充电桩已禁用")
	// ErrOwnedByOther 表示桩位已被其它车/会话持有。
	ErrOwnedByOther = errors.New("充电桩位已被占用")
	// ErrWrongOwner 表示命令的 owner/会话与当前持有者不一致。
	ErrWrongOwner = errors.New("充电桩 owner 或会话不匹配")
	// ErrVehicleNotAllowed 表示车辆或车型不在白名单。
	ErrVehicleNotAllowed = errors.New("车辆不在充电白名单")
	// ErrNoFreshStatus 表示没有有效期内的状态证据，不得据旧值或无值动作。
	ErrNoFreshStatus = errors.New("缺少新鲜充电桩状态")
	// ErrNotOnPlace 表示机器人在位位不成立，拒绝启充。
	ErrNotOnPlace = errors.New("机器人未在充电位")
	// ErrDeviceFault 表示设备/杆故障位有效。
	ErrDeviceFault = errors.New("充电桩故障位有效")
	// ErrUncertainState 表示阶段证据不足（失联/矛盾），禁止新动作，需对账。
	ErrUncertainState = errors.New("充电桩阶段不明确，需对账")
	// ErrReleaseNotStopped 表示未停充即释放，非法。
	ErrReleaseNotStopped = errors.New("未确认停充，禁止释放桩位")
	// ErrStillOnDock 表示车辆仍在位，禁止释放。
	ErrStillOnDock = errors.New("车辆仍在充电位，禁止释放")
	// ErrMaintenanceRequired 表示维护复位缺少维护授权。
	ErrMaintenanceRequired = errors.New("维护复位需要维护授权")
	// ErrNoFault 表示当前没有可复位的故障。
	ErrNoFault = errors.New("当前无故障可复位")
	// ErrCommandConflict 表示同 commandId 改参数或参数非法。
	ErrCommandConflict = errors.New("命令参数与已登记命令冲突")
	// ErrBusy 表示同一桩已有未决物理动作。
	ErrBusy = errors.New("充电桩已有未决物理动作")
	// ErrSendFailed 表示控制帧未能确认写出。
	ErrSendFailed = errors.New("控制帧发送失败")
	// ErrNotOpen 表示驱动尚未连接（未调用 Open）。
	ErrNotOpen = errors.New("充电桩驱动未连接")
)

// controlSender 是控制帧发送边界（UDP/TCP 或测试替身），便于断言"零写"。
type controlSender interface {
	SendControl(ctx context.Context, frame []byte) error
}

// maxCommandRecords 是命令执行证据的保留上限（淘汰最旧终态命令）。
const maxCommandRecords = 512

// commandRecord 是一条已受理命令的执行证据。
type commandRecord struct {
	actionType string
	vehicleID  string
	sessionID  string
	state      rcsv1.ExecutionState
	sentAt     time.Time
	reason     string
}

// Driver 是充电桩现场驱动（D12-P3）：协议收发、状态解码、阶段机与物理写守卫。
//
// 责任边界：
//   - 预约唯一、功率配额与命令许可由核心完成；本驱动只做设备侧二次校验与零写守卫。
//   - 失联、超时与故障只把阶段降级为 UNKNOWN/FAULTED，从不自动释放桩位（P-13/P-14）。
//   - 控制回执不构成动作完成证据，完成判据只来自新鲜状态位与车端证据。
type Driver struct {
	cfg Config
	now func() time.Time

	mu        sync.Mutex
	m         *machine
	sender    controlSender
	closer    io.Closer
	opened    bool
	cmds      map[string]*commandRecord
	badFrames uint64
	lastBad   string
}

// New 校验配置并构造驱动；此时不建立任何 socket，Open 才监听/连接。
func New(cfg Config) (*Driver, error) {
	return newDriver(cfg, time.Now, nil)
}

// newDriver 构造驱动并可注入时钟与发送边界（单测用）。
func newDriver(cfg Config, now func() time.Time, sender controlSender) (*Driver, error) {
	cfg = cfg.withDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	d := &Driver{
		cfg:    cfg,
		now:    now,
		sender: sender,
		cmds:   make(map[string]*commandRecord),
	}
	d.m = newMachine(cfg, now)
	if sender != nil {
		d.opened = true
	}
	return d, nil
}

// DeviceID 返回设备标识。
func (d *Driver) DeviceID() string { return d.cfg.DeviceID }

// Kind 返回设备类型（与 periph 的 kind 命名一致）。
func (d *Driver) Kind() string { return "charger" }

// ActionTypes 返回本驱动支持的动作类型，供适配器能力矩阵登记。
func (d *Driver) ActionTypes() []string {
	return []string{ActionStart, ActionStop, ActionStopOnly, ActionRelease}
}

// Open 建立传输：UDP 模式启动监听，TCP 模式启动连接与轮询；虚拟桩不建立 socket。
func (d *Driver) Open(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.opened {
		return nil
	}
	if d.cfg.ChargingType == ChargingTypeVirtual {
		d.opened = true
		return nil
	}
	switch d.cfg.Transport {
	case TransportUDP:
		listener, err := startUDP(d.cfg, d.ingest)
		if err != nil {
			return err
		}
		d.sender = listener
		d.closer = listener
	case TransportTCP:
		client, err := startTCP(d.cfg, d.ingest)
		if err != nil {
			return err
		}
		d.sender = client
		d.closer = client
	default:
		return fmt.Errorf("充电桩 %s 传输方式 %q 非法", d.cfg.DeviceID, d.cfg.Transport)
	}
	d.opened = true
	return nil
}

// Close 关闭传输层；已采集的状态与会话证据保留，供对账与诊断。
func (d *Driver) Close() error {
	d.mu.Lock()
	closer := d.closer
	d.closer = nil
	d.sender = nil
	d.opened = false
	d.mu.Unlock()
	if closer != nil {
		return closer.Close()
	}
	return nil
}

// Reserve 登记桩位预约（核心完成选桩与配额后投影到驱动），同桩只允许一个持有者。
func (d *Driver) Reserve(vehicleID, sessionID string) error {
	if strings.TrimSpace(vehicleID) == "" || strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w：预约缺少车辆或会话", ErrCommandConflict)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.cfg.Enabled {
		return ErrDeviceDisabled
	}
	// 预约阶段只有车辆身份，车型白名单在启充时随动作参数校验。
	if err := d.cfg.allowsVehicleID(vehicleID); err != nil {
		return err
	}
	if d.m.owner != "" && (d.m.owner != vehicleID || d.m.sessionID != sessionID) {
		return fmt.Errorf("%w：桩 %s 已由 %s/%s 持有",
			ErrOwnedByOther, d.cfg.DeviceID, d.m.owner, d.m.sessionID)
	}
	// 已有实物阶段（充电/停充等）时重复预约只做幂等返回，不得把阶段回退成 RESERVED。
	switch d.m.phase {
	case PhaseIdle, PhaseReleased, PhaseReserved:
		d.m.markReserved(vehicleID, sessionID)
		return nil
	case PhaseDocking, PhaseStarting, PhaseCharging, PhaseStopping, PhaseStopped,
		PhaseUndocking, PhaseUnknown, PhaseFaulted:
		return nil
	}
	return nil
}

// Dock 把已预约阶段推进到对接中（车辆已获授权驶向充电位）。
func (d *Driver) Dock() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch d.m.phase {
	case PhaseReserved, PhaseIdle:
		d.m.markDocking()
		return nil
	default:
		return fmt.Errorf("%w：当前阶段 %s 不能进入对接", ErrUncertainState, d.m.phase)
	}
}

// Send 下发充电桩动作：同 commandId 幂等、同 ID 改参拒绝、单桩单未决物理动作，
// 所有守卫在写之前完成，未通过守卫时零物理写。
func (d *Driver) Send(commandID string, action *rcsv1.DeviceAction) error {
	if strings.TrimSpace(commandID) == "" {
		return fmt.Errorf("%w：缺少 commandId", ErrCommandConflict)
	}
	if action == nil {
		return fmt.Errorf("%w：缺少动作载荷", ErrCommandConflict)
	}
	vehicleID := paramsString(action.GetParameters(), "vehicleId")
	sessionID := paramsString(action.GetParameters(), "sessionId")
	vehicleType := paramsString(action.GetParameters(), "vehicleType")
	if vehicleID == "" || sessionID == "" {
		return fmt.Errorf("%w：动作 %s 缺少 vehicleId/sessionId",
			ErrCommandConflict, action.GetActionType())
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.opened && d.cfg.ChargingType != ChargingTypeVirtual {
		return ErrNotOpen
	}
	if rec, ok := d.cmds[commandID]; ok {
		// 同命令重发不产生第二次物理动作；参数变化必须拒绝（P-06）。
		if rec.actionType != action.GetActionType() ||
			rec.vehicleID != vehicleID || rec.sessionID != sessionID {
			return fmt.Errorf("%w：命令 %s 参数与首次下发不一致", ErrCommandConflict, commandID)
		}
		return nil
	}
	if pending := d.pendingCommandLocked(); pending != "" {
		return fmt.Errorf("%w：%s 在途", ErrBusy, pending)
	}
	now := d.now()
	switch action.GetActionType() {
	case ActionStart:
		return d.startLocked(commandID, vehicleID, sessionID, vehicleType, now)
	case ActionStop, ActionStopOnly:
		return d.stopLocked(commandID, vehicleID, sessionID, action.GetActionType(), now)
	case ActionRelease:
		return d.releaseLocked(commandID, vehicleID, sessionID, now)
	default:
		return fmt.Errorf("动作 %s 不属于充电桩", action.GetActionType())
	}
}

// pendingCommandLocked 返回在途物理动作的命令 ID；无在途返回空串。
func (d *Driver) pendingCommandLocked() string {
	for id, rec := range d.cmds {
		if rec.state == rcsv1.ExecutionState_EXECUTION_RUNNING {
			return id
		}
	}
	return ""
}

// startLocked 处理启动充电：白名单、持有者、在位、故障与新鲜度全部通过才写启充帧。
func (d *Driver) startLocked(commandID, vehicleID, sessionID, vehicleType string, now time.Time) error {
	if !d.cfg.Enabled {
		return ErrDeviceDisabled
	}
	if err := d.cfg.allowsVehicle(vehicleID, vehicleType); err != nil {
		return err
	}
	if d.m.owner != "" && (d.m.owner != vehicleID || d.m.sessionID != sessionID) {
		return fmt.Errorf("%w：桩 %s 已由 %s/%s 持有",
			ErrOwnedByOther, d.cfg.DeviceID, d.m.owner, d.m.sessionID)
	}
	switch d.m.phase {
	case PhaseCharging:
		// 同车同会话重复启充：已在充电，幂等成功且不再产生物理动作（P-11）。
		if d.m.owner == vehicleID && d.m.sessionID == sessionID {
			d.recordLocked(commandID, ActionStart, vehicleID, sessionID,
				rcsv1.ExecutionState_EXECUTION_SUCCEEDED, now, "")
			return nil
		}
		return fmt.Errorf("%w：桩已在充电阶段", ErrOwnedByOther)
	case PhaseStarting:
		// 启充证据未到：不得把新命令直接判成功。
		return fmt.Errorf("%w：桩 %s 启充证据未到", ErrBusy, d.cfg.DeviceID)
	case PhaseFaulted:
		return fmt.Errorf("%w：桩 %s 需维护复位", ErrDeviceFault, d.cfg.DeviceID)
	case PhaseUnknown:
		return fmt.Errorf("%w：桩 %s 阶段未知", ErrUncertainState, d.cfg.DeviceID)
	}
	if d.cfg.ChargingType == ChargingTypeTouch {
		st := d.m.freshStatus(now)
		if st == nil {
			return ErrNoFreshStatus
		}
		if !st.Healthy() {
			return ErrDeviceFault
		}
		if !st.RobotOnPlace {
			return ErrNotOnPlace
		}
	}
	frame, err := EncodeCommand(CommandStart)
	if err != nil {
		return err
	}
	if err := d.writeLocked(frame); err != nil {
		// 未确认写出：不登记命令，由适配器/核心按 P-08 判定重试或对账。
		return fmt.Errorf("%w：%v", ErrSendFailed, err)
	}
	d.m.owner = vehicleID
	d.m.sessionID = sessionID
	d.m.onStartSent(now)
	d.recordLocked(commandID, ActionStart, vehicleID, sessionID,
		rcsv1.ExecutionState_EXECUTION_RUNNING, now, "")
	return nil
}

// stopLocked 处理停充：owner/会话不匹配零写；已停充时幂等成功不再写。
func (d *Driver) stopLocked(commandID, vehicleID, sessionID, actionType string, now time.Time) error {
	if d.m.owner == "" || d.m.owner != vehicleID || d.m.sessionID != sessionID {
		return fmt.Errorf("%w：桩 %s 当前持有者为 %s/%s",
			ErrWrongOwner, d.cfg.DeviceID, d.m.owner, d.m.sessionID)
	}
	switch d.m.phase {
	case PhaseStopped, PhaseUndocking, PhaseReleased:
		d.recordLocked(commandID, actionType, vehicleID, sessionID,
			rcsv1.ExecutionState_EXECUTION_SUCCEEDED, now, "")
		return nil
	}
	frame, err := EncodeCommand(CommandStop)
	if err != nil {
		return err
	}
	// 故障阶段允许经核心重新许可的安全停充（24 §4.2 UNKNOWN/FAULTED 行）。
	if err := d.writeLocked(frame); err != nil {
		return fmt.Errorf("%w：%v", ErrSendFailed, err)
	}
	d.m.onStopSent(now)
	d.recordLocked(commandID, actionType, vehicleID, sessionID,
		rcsv1.ExecutionState_EXECUTION_RUNNING, now, "")
	return nil
}

// releaseLocked 处理桩位释放：必须已停充，实体桩还要求车辆已离桩（P-15）。
func (d *Driver) releaseLocked(commandID, vehicleID, sessionID string, now time.Time) error {
	if d.m.owner == "" || d.m.owner != vehicleID || d.m.sessionID != sessionID {
		return fmt.Errorf("%w：桩 %s 当前持有者为 %s/%s",
			ErrWrongOwner, d.cfg.DeviceID, d.m.owner, d.m.sessionID)
	}
	switch d.m.phase {
	case PhaseStopped, PhaseUndocking:
	default:
		return fmt.Errorf("%w：当前阶段 %s", ErrReleaseNotStopped, d.m.phase)
	}
	if d.cfg.ChargingType == ChargingTypeTouch {
		st := d.m.freshStatus(now)
		if st == nil {
			return ErrNoFreshStatus
		}
		if st.RobotOnPlace {
			return ErrStillOnDock
		}
	} else if value := d.m.vehicleChargingFresh(now); value == nil || *value {
		// 虚拟桩没有实体在位位：离桩证据由核心持有，驱动只要求车端充电终态。
		return ErrNoFreshStatus
	}
	d.m.onReleased()
	d.recordLocked(commandID, ActionRelease, vehicleID, sessionID,
		rcsv1.ExecutionState_EXECUTION_SUCCEEDED, now, "")
	return nil
}

// ResetRequest 是故障复位/维护请求；没有维护授权一律零写（P-15）。
type ResetRequest struct {
	// Operator 是维护操作者标识（审计用）。
	Operator string
	// MaintenanceAuthorized 表示核心已核验维护权限与影响范围。
	MaintenanceAuthorized bool
	// Reason 是复位原因（审计用）。
	Reason string
}

// Reset 执行维护复位：授权通过后对实体桩发送停止帧，故障清除必须由复位之后读回的
// 新鲜无故障状态证明；虚拟桩只清软件故障标记。
func (d *Driver) Reset(ctx context.Context, req ResetRequest) error {
	if !req.MaintenanceAuthorized {
		return ErrMaintenanceRequired
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cfg.ChargingType == ChargingTypeVirtual {
		if d.m.phase != PhaseFaulted {
			return ErrNoFault
		}
		d.m.phase = PhaseUnknown
		d.m.reason = "虚拟桩软件复位"
		return nil
	}
	st := d.m.freshStatus(d.now())
	if st == nil {
		return ErrNoFreshStatus
	}
	if st.Healthy() {
		return ErrNoFault
	}
	frame, err := EncodeCommand(CommandStop)
	if err != nil {
		return err
	}
	if err := d.writeLocked(frame); err != nil {
		return fmt.Errorf("%w：%v", ErrSendFailed, err)
	}
	d.m.onResetSent(d.now())
	return nil
}

// ReportVehicleCharge 记录车端充电证据：虚拟桩的充停判据只能来自车辆，实体桩不接受
// 该证据（避免软件标志被当成真实充电位）。
func (d *Driver) ReportVehicleCharge(vehicleID string, charging bool, at time.Time) error {
	if d.cfg.ChargingType != ChargingTypeVirtual {
		return fmt.Errorf("实体桩 %s 不接受车端充电证据", d.cfg.DeviceID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m.owner != "" && d.m.owner != vehicleID {
		return fmt.Errorf("%w：桩 %s 持有者为 %s",
			ErrWrongOwner, d.cfg.DeviceID, d.m.owner)
	}
	d.m.applyVehicleEvidence(charging, at)
	d.projectLocked()
	return nil
}

// Query 返回命令执行状态；未登记命令返回 UNKNOWN（不伪造成功）。
func (d *Driver) Query(commandID string) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshLocked()
	if rec, ok := d.cmds[commandID]; ok {
		return rec.state
	}
	return rcsv1.ExecutionState_EXECUTION_UNKNOWN
}

// CommandStates 返回全部命令状态副本（适配器上报执行证据用）。
func (d *Driver) CommandStates() map[string]rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshLocked()
	out := make(map[string]rcsv1.ExecutionState, len(d.cmds))
	for id, rec := range d.cmds {
		out[id] = rec.state
	}
	return out
}

// Phase 返回当前设备阶段。
func (d *Driver) Phase() Phase {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshLocked()
	return d.m.phase
}

// Observation 是驱动现场观测（适配器归一化快照与诊断的数据源）。
type Observation struct {
	// Phase 是设备阶段。
	Phase Phase
	// Quality 是状态证据新鲜度。
	Quality Quality
	// Status 为 nil 表示无可信反馈（未知不得当作 false）。
	Status *Status
	// Faults 是当前故障码；空表示无已定义故障。
	Faults []string
	// Owner/SessionID 是当前持有者与会话（失联时保留）。
	Owner     string
	SessionID string
	// Reason 是最近一次阶段变更原因（诊断用）。
	Reason string
	// ObservedAt 是最新有效状态帧时间。
	ObservedAt time.Time
	// LastSuccessAt 是最新无故障状态帧时间。
	LastSuccessAt time.Time
	// ValidUntil 是当前证据失效时间（ObservedAt+staleAfter）。
	ValidUntil time.Time
	// BadFrames 是被丢弃的非法状态帧计数（含来源非法之外的坏帧）。
	BadFrames uint64
	// LastBadFrame 是最近一条坏帧原因。
	LastBadFrame string
}

// Observe 返回当前观测；调用会按当前时间刷新失联/超时判定。
func (d *Driver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshLocked()
	now := d.now()
	obs := Observation{
		Phase:         d.m.phase,
		Quality:       d.m.quality(now),
		Owner:         d.m.owner,
		SessionID:     d.m.sessionID,
		Reason:        d.m.reason,
		ObservedAt:    d.m.observedAt,
		LastSuccessAt: d.m.lastSuccessAt,
		BadFrames:     d.badFrames,
		LastBadFrame:  d.lastBad,
	}
	if d.m.status != nil {
		copied := *d.m.status
		obs.Status = &copied
		obs.Faults = copied.Faults()
		if !d.m.observedAt.IsZero() {
			obs.ValidUntil = d.m.observedAt.Add(d.cfg.StaleAfter)
		}
	}
	return obs
}

// FaultCode 返回故障码串（逗号分隔），供适配器 Issue.Code 投影。
func (d *Driver) FaultCode() string {
	obs := d.Observe()
	return strings.Join(obs.Faults, ",")
}

// ingest 接收传输层已通过来源校验的原始状态帧：解码失败丢弃且不刷新状态时间。
func (d *Driver) ingest(frame []byte, source string, at time.Time) {
	st, err := DecodeStatus(frame)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.badFrames++
		d.lastBad = fmt.Sprintf("%s 来源 %s: %v", d.cfg.DeviceID, source, err)
		return
	}
	d.m.applyStatus(st, at)
	d.projectLocked()
}

// refreshLocked 按当前时间重算阶段（失联、停充/启充超时），并把结果投影到命令状态。
func (d *Driver) refreshLocked() {
	d.m.advance(d.now())
	d.projectLocked()
}

// projectLocked 把阶段推进结果投影到在途命令的执行状态。
func (d *Driver) projectLocked() {
	for _, rec := range d.cmds {
		if rec.state != rcsv1.ExecutionState_EXECUTION_RUNNING {
			continue
		}
		switch rec.actionType {
		case ActionStart:
			switch d.m.phase {
			case PhaseCharging:
				rec.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
			case PhaseFaulted:
				rec.state = rcsv1.ExecutionState_EXECUTION_FAILED
				rec.reason = d.m.reason
			case PhaseUnknown:
				rec.state = rcsv1.ExecutionState_EXECUTION_UNKNOWN
				rec.reason = d.m.reason
			}
		case ActionStop, ActionStopOnly:
			switch d.m.phase {
			case PhaseStopped, PhaseUndocking, PhaseReleased:
				rec.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
			case PhaseFaulted:
				rec.state = rcsv1.ExecutionState_EXECUTION_FAILED
				rec.reason = d.m.reason
			case PhaseUnknown:
				rec.state = rcsv1.ExecutionState_EXECUTION_UNKNOWN
				rec.reason = d.m.reason
			}
		}
	}
}

// recordLocked 登记命令执行证据；记录数达到上限时淘汰最旧的已终态命令，
// 保证长期运行下内存有界（在途命令永不淘汰）。
func (d *Driver) recordLocked(commandID, actionType, vehicleID, sessionID string,
	state rcsv1.ExecutionState, at time.Time, reason string) {
	if len(d.cmds) >= maxCommandRecords {
		var oldestID string
		var oldestAt time.Time
		for id, rec := range d.cmds {
			if rec.state == rcsv1.ExecutionState_EXECUTION_RUNNING {
				continue
			}
			if oldestID == "" || rec.sentAt.Before(oldestAt) {
				oldestID, oldestAt = id, rec.sentAt
			}
		}
		if oldestID != "" {
			delete(d.cmds, oldestID)
		}
	}
	d.cmds[commandID] = &commandRecord{
		actionType: actionType, vehicleID: vehicleID, sessionID: sessionID,
		state: state, sentAt: at, reason: reason,
	}
}

// writeLocked 写出控制帧；虚拟桩没有实体帧，只保留软件标志。
func (d *Driver) writeLocked(frame []byte) error {
	if d.cfg.ChargingType == ChargingTypeVirtual {
		return nil
	}
	if d.sender == nil {
		return ErrNotOpen
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.cfg.IOTimeout)
	defer cancel()
	return d.sender.SendControl(ctx, frame)
}

// paramsString 读取动作参数的字符串字段；缺失返回空串。
func paramsString(params *structpb.Struct, key string) string {
	if params == nil {
		return ""
	}
	return params.GetFields()[key].GetStringValue()
}
