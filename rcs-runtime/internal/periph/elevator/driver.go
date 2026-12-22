package elevator

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/modbus"
)

// 电梯动作（08契约 §4 动作表）：呼梯、入梯、关门、选层运行、开门、离开、
// 清零与释放，另有维护复位。`lift.request_floor` 保留为 `elevator.call` 的
// 兼容别名（D12-Δ1：`lift` 仅为 `elevator` 的旧名，永不承接 cargoLift）。
const (
	// ActionCall 呼梯：到源层并打开源侧门，轿厢持有给申请车辆。
	ActionCall = "elevator.call"
	// ActionBoarded 车辆进入确认：源侧门开到位且整车在轿厢内。
	ActionBoarded = "elevator.boarded"
	// ActionClose 关门：关指定门侧，需门区/车尾清空证据。
	ActionClose = "elevator.close"
	// ActionMove 选层运行：写目标层并等待真实到层，门未在安全位拒绝。
	ActionMove = "elevator.move"
	// ActionOpen 开门：到层后按目标侧开门，需出口与目标地图证据。
	ActionOpen = "elevator.open"
	// ActionExited 车辆离开确认：目标侧门开到位且车尾清空。
	ActionExited = "elevator.exited"
	// ActionClear 清零：门命令与目标层写 0 并读回。
	ActionClear = "elevator.clear"
	// ActionRelease 释放轿厢：仅当前会话持有者可释放。
	ActionRelease = "elevator.release"
	// ActionReset 单梯维护复位（仅核心维护授权）。
	ActionReset = "elevator.reset"
	// ActionRequestFloor 是 `elevator.call` 的兼容别名（旧 `lift` 客户端）。
	ActionRequestFloor = "lift.request_floor"
)

// SchemaID 返回动作的参数 Schema ID；未登记动作返回空串。
func SchemaID(action string) string {
	switch action {
	case ActionCall:
		return "rcs.elevator.call.v1"
	case ActionBoarded:
		return "rcs.elevator.boarded.v1"
	case ActionClose:
		return "rcs.elevator.close.v1"
	case ActionMove:
		return "rcs.elevator.move.v1"
	case ActionOpen:
		return "rcs.elevator.open.v1"
	case ActionExited:
		return "rcs.elevator.exited.v1"
	case ActionClear:
		return "rcs.elevator.clear.v1"
	case ActionRelease:
		return "rcs.elevator.release.v1"
	case ActionReset:
		return "rcs.elevator.reset.v1"
	case ActionRequestFloor:
		return "rcs.lift.request_floor.v1"
	}
	return ""
}

// ActionTypes 返回电梯支持的动作（稳定顺序，兼容别名置末）。
func ActionTypes() []string {
	return []string{
		ActionCall, ActionBoarded, ActionClose, ActionMove, ActionOpen,
		ActionExited, ActionClear, ActionRelease, ActionReset, ActionRequestFloor,
	}
}

// Phase 是 24WCS §6.3 的电梯分步阶段：呼梯 → 车进入 → 选层 → 运行 → 到层
// → 开门 → 车离开 → 关门 → 释放。
type Phase string

// 电梯阶段。
const (
	// PhaseAvailable 轿厢空闲可用。
	PhaseAvailable Phase = "AVAILABLE"
	// PhaseCalling 呼梯中：等待源层到达与源侧开门。
	PhaseCalling Phase = "CALLING"
	// PhaseBoarding 源侧门已开，车辆驶入轿厢。
	PhaseBoarding Phase = "BOARDING"
	// PhaseSelecting 源侧门已关，等待选层。
	PhaseSelecting Phase = "SELECTING"
	// PhaseMoving 已写目标层，等待真实到层。
	PhaseMoving Phase = "MOVING"
	// PhaseArrived 当前层等于目标层且门在安全位，等待开门授权。
	PhaseArrived Phase = "ARRIVED"
	// PhaseOpening 已写目标侧开门，等待开到位。
	PhaseOpening Phase = "OPENING"
	// PhaseExiting 目标侧门开到位，车辆可驶出。
	PhaseExiting Phase = "EXITING"
	// PhaseClosing 关门/清零阶段。
	PhaseClosing Phase = "CLOSING"
	// PhaseReleased 门已关、目标层已清，等待释放轿厢。
	PhaseReleased Phase = "RELEASED"
	// PhaseUnknown 超时、故障、矛盾或失联，禁止据旧信号放行。
	PhaseUnknown Phase = "UNKNOWN"
)

// Observation 是电梯驱动的现场观测（归一化 DeviceSnapshot 的数据源）。
type Observation struct {
	State        string // IDLE / BUSY / FAULTED
	Phase        Phase
	Fault        string
	Faults       []string
	Completed    int64
	LastActivity time.Time
	Holder       string
	Handoff      string
	CurrentFloor uint16
	TargetFloor  uint16
}

// Options 是电梯驱动参数。楼层标识必须经 profile 标定表映射为 PLC 楼层号，
// 不能由字符串直接转整数（24WCS §6.1，地下层/跳层由项目确认）。
type Options struct {
	// Channel 为电梯通道 1–5。
	Channel int
	// CallTimeout 是呼梯等待源层到达的物理超时。
	CallTimeout time.Duration
	// OpenTimeout 是开门命令等待开到位超时。
	OpenTimeout time.Duration
	// CloseTimeout 是关门命令等待关到位超时。
	CloseTimeout time.Duration
	// MoveTimeout 是运行等待真实到层超时。
	MoveTimeout time.Duration
	// ClearTimeout 是关门后清零读回超时。
	ClearTimeout time.Duration
	// StateValidity 是反馈有效期，超期不得推进命令。
	StateValidity time.Duration
	// QueueTTL 是排队请求有效期（旧流程 30s 过期）。
	QueueTTL time.Duration
	// Floors 是楼层标识到 PLC 楼层号的标定表（如 F3→3）。
	Floors map[string]uint16
	// Clock 注入时钟（测试用），缺省 time.Now。
	Clock func() time.Time
}

// DefaultOptions 返回电梯驱动默认参数：呼梯 15s、开关门 10s、运行 30s、
// 清零 3s、状态有效期 3s、排队 30s、楼层 F1/F2/F3。
func DefaultOptions(channel int) Options {
	return Options{
		Channel:       channel,
		CallTimeout:   15 * time.Second,
		OpenTimeout:   10 * time.Second,
		CloseTimeout:  10 * time.Second,
		MoveTimeout:   30 * time.Second,
		ClearTimeout:  3 * time.Second,
		StateValidity: 3 * time.Second,
		QueueTTL:      30 * time.Second,
		Floors:        map[string]uint16{"F1": 1, "F2": 2, "F3": 3},
		Clock:         time.Now,
	}
}

// commandState 是一条电梯命令的执行记录。
type commandState struct {
	id        string
	action    string
	state     rcsv1.ExecutionState
	startedAt time.Time
	deadline  time.Time
}

// terminal 判断命令是否已进入终态。
func (c *commandState) terminal() bool {
	switch c.state {
	case rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
		rcsv1.ExecutionState_EXECUTION_FAILED,
		rcsv1.ExecutionState_EXECUTION_CANCELED,
		rcsv1.ExecutionState_EXECUTION_REJECTED,
		rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED,
		rcsv1.ExecutionState_EXECUTION_UNKNOWN:
		return true
	}
	return false
}

// session 是一次轿厢授权会话：同一 handoffId 内保持车辆、楼层与门侧连续。
type session struct {
	vehicle     string
	handoff     string
	sourceFloor uint16
	sourceSide  DoorSide
	targetFloor uint16
	targetSide  DoorSide
	boarded     bool
	exited      bool
	// sourceOpenWritten 记录本会话是否已写源侧开门（避免重复写与超时归类）。
	sourceOpenWritten bool
	// closeStage 记录当前关门阶段（source/target），空表示未在关门。
	closeStage string
	// clearPending 表示已写清零、等待读回。
	clearPending bool
}

// queueEntry 是排队等待轿厢的请求：只做有界排队与过期拒绝，绝不抢占当前
// 持有者，也绝不在过期后自动代发写入（预约排他由核心资源账本负责）。
type queueEntry struct {
	vehicle  string
	handoff  string
	floor    uint16
	side     DoorSide
	deadline time.Time
	command  string
}

// Driver 是机器人电梯现场驱动：寄存器映射 + 分步阶段机 + 写入白名单守卫。
// 设备语义全部留在本包，Transport 只提供 FC03/FC06/FC16 读写边界。
type Driver struct {
	mu    sync.Mutex
	opts  Options
	plc   Transport
	block modbus.Block

	phase  Phase
	holder string
	sess   *session
	queued *queueEntry

	current  *commandState
	commands map[string]*commandState

	feedback    Feedback
	hasFeedback bool
	freshness   modbus.Freshness
	lastReadAt  time.Time

	faults        []string
	injectedFault string
	completed     int64
	lastActivity  time.Time
	writes        int
	rejected      int
}

// NewDriver 构造电梯驱动：通道 1–5 对应 0x01+5*(n-1) 的五字块。
func NewDriver(opts Options, plc Transport) (*Driver, error) {
	if plc == nil {
		return nil, fmt.Errorf("elevator: 缺少 Transport")
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = 15 * time.Second
	}
	if opts.OpenTimeout <= 0 {
		opts.OpenTimeout = 10 * time.Second
	}
	if opts.CloseTimeout <= 0 {
		opts.CloseTimeout = 10 * time.Second
	}
	if opts.MoveTimeout <= 0 {
		opts.MoveTimeout = 30 * time.Second
	}
	if opts.ClearTimeout <= 0 {
		opts.ClearTimeout = 3 * time.Second
	}
	if opts.StateValidity <= 0 {
		opts.StateValidity = 3 * time.Second
	}
	if opts.QueueTTL <= 0 {
		opts.QueueTTL = 30 * time.Second
	}
	if len(opts.Floors) == 0 {
		opts.Floors = map[string]uint16{"F1": 1, "F2": 2, "F3": 3}
	}
	block, err := Block(opts.Channel)
	if err != nil {
		return nil, err
	}
	return &Driver{
		opts: opts, plc: plc, block: block,
		phase: PhaseAvailable, commands: make(map[string]*commandState),
	}, nil
}

// Kind 返回设施类型：正式名为 elevator，`lift` 仅作兼容别名。
func (d *Driver) Kind() string { return "elevator" }

// Channel 返回电梯通道号。
func (d *Driver) Channel() int { return d.opts.Channel }

// Capabilities 返回电梯动作能力矩阵。
func (d *Driver) Capabilities() []*rcsv1.SupportedAction {
	types := ActionTypes()
	out := make([]*rcsv1.SupportedAction, 0, len(types))
	for _, action := range types {
		out = append(out, &rcsv1.SupportedAction{
			ActionType:        action,
			ParameterSchemaId: SchemaID(action),
			CanQueryResult:    true,
			CanDeduplicate:    true,
		})
	}
	return out
}

// Send 下发电梯动作：同 commandId 幂等，同 ID 改参拒绝；物理写入前先读新鲜反馈，
// 占用/门位/楼层/相位守卫不通过时零写。
func (d *Driver) Send(commandID string, action *rcsv1.DeviceAction) error {
	if commandID == "" {
		return fmt.Errorf("%s: 缺少 commandId", ErrInvalidRequest)
	}
	if action == nil {
		return fmt.Errorf("%s: 缺少动作", ErrInvalidRequest)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	actionType := action.GetActionType()
	if existing, ok := d.commands[commandID]; ok {
		if existing.action != actionType {
			return fmt.Errorf("%s: commandId %s 已用于 %s",
				ErrDuplicateCommand, commandID, existing.action)
		}
		return nil
	}
	now := d.now()
	switch actionType {
	case ActionCall:
		return d.callLocked(commandID, action, false, now)
	case ActionRequestFloor:
		return d.callLocked(commandID, action, true, now)
	case ActionBoarded:
		return d.boardedLocked(commandID, action, now)
	case ActionClose:
		return d.closeLocked(commandID, action, now)
	case ActionMove:
		return d.moveLocked(commandID, action, now)
	case ActionOpen:
		return d.openLocked(commandID, action, now)
	case ActionExited:
		return d.exitedLocked(commandID, action, now)
	case ActionClear:
		return d.clearLocked(commandID, action, now)
	case ActionRelease:
		return d.releaseLocked(commandID, action, now)
	case ActionReset:
		return d.resetLocked(commandID, action, now)
	}
	return fmt.Errorf("%s: %s", ErrUnknownAction, actionType)
}

// callLocked 执行呼梯（含兼容别名）：到源层并打开源侧门，轿厢持有给申请车辆。
// 跨层呼梯要求门在安全位才写目标层；同层呼梯直接写开门。
func (d *Driver) callLocked(commandID string, action *rcsv1.DeviceAction, alias bool, now time.Time) error {
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	vehicle := paramString(action, "vehicleId")
	handoff := paramString(action, "handoffId")
	floorID := paramString(action, "sourceFloorId")
	if alias && floorID == "" {
		// 兼容别名沿用旧参数名 targetFloorId。
		floorID = paramString(action, "targetFloorId")
	}
	if vehicle == "" || handoff == "" || floorID == "" {
		return fmt.Errorf("%s: 呼梯缺少 vehicleId/handoffId/楼层", ErrInvalidRequest)
	}
	side, err := doorSideParam(action)
	if err != nil {
		return err
	}
	floor, err := d.floorCode(floorID)
	if err != nil {
		return err
	}
	// 轿厢由他人持有：登记有界排队证据，绝不抢占、绝不代发写入（P-25）。
	if d.holder != "" && d.holder != vehicle {
		d.queued = &queueEntry{
			vehicle: vehicle, handoff: handoff, floor: floor, side: side,
			deadline: now.Add(d.opts.QueueTTL), command: commandID,
		}
		d.commands[commandID] = &commandState{
			id: commandID, action: action.GetActionType(),
			state:     rcsv1.ExecutionState_EXECUTION_RUNNING,
			startedAt: now, deadline: now.Add(d.opts.QueueTTL),
		}
		d.lastActivity = now
		return nil
	}
	if d.holder == vehicle {
		return fmt.Errorf("%s: 车辆 %s 的会话仍在 %s", ErrPhaseInvalid, vehicle, d.phase)
	}
	if d.phase != PhaseAvailable && d.phase != PhaseReleased {
		return fmt.Errorf("%s: 当前阶段 %s 不允许呼梯", ErrPhaseInvalid, d.phase)
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	sess := &session{
		vehicle: vehicle, handoff: handoff,
		sourceFloor: floor, sourceSide: side,
	}
	cmd := &commandState{
		id: commandID, action: action.GetActionType(), startedAt: now,
	}
	if d.feedback.AtFloor(floor) {
		if d.feedback.DoorOpenLimit(side) {
			// 已在源层且对应门已开到位：不重复物理写，直接以新鲜反馈完成。
			cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
			d.commands[commandID] = cmd
			d.sess = sess
			d.holder = vehicle
			d.phase = PhaseBoarding
			d.completed++
			d.lastActivity = now
			return nil
		}
		write, werr := OpenDoorWrite(d.opts.Channel, side)
		if werr != nil {
			d.rejected++
			return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
		}
		if err := d.applyLocked(write, now); err != nil {
			return fmt.Errorf("%s: %w", ErrWriteFailed, err)
		}
		sess.sourceOpenWritten = true
		cmd.state = rcsv1.ExecutionState_EXECUTION_RUNNING
		cmd.deadline = now.Add(d.opts.OpenTimeout)
		d.commands[commandID] = cmd
		d.sess = sess
		d.holder = vehicle
		d.current = cmd
		d.phase = PhaseCalling
		return nil
	}
	// 跨层呼梯：门未在安全位时绝不写目标层（24WCS §6.3）。
	if !d.feedback.DoorsClosed() {
		return fmt.Errorf("%s: 前后门未全部关到位", ErrDoorsNotSafe)
	}
	write, werr := TargetFloorWrite(d.opts.Channel, floor)
	if werr != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_RUNNING
	cmd.deadline = now.Add(d.opts.CallTimeout)
	d.commands[commandID] = cmd
	d.sess = sess
	d.holder = vehicle
	d.current = cmd
	d.phase = PhaseCalling
	return nil
}

// boardedLocked 记录车辆进入：只做证据确认，不产生物理写；源侧门必须开到位。
func (d *Driver) boardedLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramString(action, "vehicleId")
	handoff := paramString(action, "handoffId")
	if vehicle == "" || handoff == "" {
		return fmt.Errorf("%s: 入梯确认缺少 vehicleId/handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(vehicle, handoff); err != nil {
		return err
	}
	if d.phase != PhaseBoarding {
		return fmt.Errorf("%s: 当前阶段 %s 不是入梯阶段", ErrPhaseInvalid, d.phase)
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	if !d.feedback.DoorOpenLimit(d.sess.sourceSide) {
		return fmt.Errorf("%s: 源侧 %s 门未开到位", ErrDoorNotOpen, d.sess.sourceSide)
	}
	d.sess.boarded = true
	d.recordSuccessLocked(commandID, action.GetActionType(), now)
	return nil
}

// closeLocked 执行关门：必须有门区/车尾清空证据，且门侧必须与当前阶段一致。
func (d *Driver) closeLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	if !paramBool(action, "doorClear") {
		return fmt.Errorf("%s: 缺少门区清空证据", ErrDoorNotClear)
	}
	handoff := paramString(action, "handoffId")
	if handoff == "" {
		return fmt.Errorf("%s: 关门缺少 handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(paramString(action, "vehicleId"), handoff); err != nil {
		return err
	}
	side, err := doorSideParam(action)
	if err != nil {
		return err
	}
	stage := ""
	switch d.phase {
	case PhaseBoarding:
		if !d.sess.boarded {
			return fmt.Errorf("%s: 车辆未确认进入轿厢", ErrVehicleNotBoarded)
		}
		if side != d.sess.sourceSide {
			return fmt.Errorf("%s: 源侧关门门侧应为 %s", ErrPhaseInvalid, d.sess.sourceSide)
		}
		stage = "source"
	case PhaseClosing:
		if !d.sess.exited {
			return fmt.Errorf("%s: 车辆未确认离开轿厢", ErrVehicleNotBoarded)
		}
		if side != d.sess.targetSide {
			return fmt.Errorf("%s: 目标侧关门门侧应为 %s", ErrPhaseInvalid, d.sess.targetSide)
		}
		stage = "target"
	default:
		return fmt.Errorf("%s: 当前阶段 %s 不允许关门", ErrPhaseInvalid, d.phase)
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	cmd := &commandState{id: commandID, action: action.GetActionType(), startedAt: now}
	if d.feedback.DoorClosed(side) && d.feedback.DoorCommand == DoorCommandClear {
		// 已关到位且命令已清：以新鲜反馈完成，不重复写。
		cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.commands[commandID] = cmd
		d.completed++
		d.lastActivity = now
		if stage == "source" {
			d.phase = PhaseSelecting
		} else {
			d.phase = PhaseClosing
		}
		return nil
	}
	if !d.feedback.DoorClosed(side) {
		write, werr := CloseDoorWrite(d.opts.Channel, side)
		if werr != nil {
			d.rejected++
			return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
		}
		if err := d.applyLocked(write, now); err != nil {
			return fmt.Errorf("%s: %w", ErrWriteFailed, err)
		}
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_RUNNING
	cmd.deadline = now.Add(d.opts.CloseTimeout)
	d.commands[commandID] = cmd
	d.current = cmd
	d.sess.closeStage = stage
	d.phase = PhaseClosing
	return nil
}

// moveLocked 执行选层运行：门必须在安全位才能写目标层；目标层必须已在
// profile 标定表内（目标层非法零写）。
func (d *Driver) moveLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramString(action, "vehicleId")
	handoff := paramString(action, "handoffId")
	if vehicle == "" || handoff == "" {
		return fmt.Errorf("%s: 选层缺少 vehicleId/handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(vehicle, handoff); err != nil {
		return err
	}
	if d.phase != PhaseSelecting {
		return fmt.Errorf("%s: 当前阶段 %s 不允许选层", ErrPhaseInvalid, d.phase)
	}
	floor, err := d.floorCode(paramString(action, "targetFloorId"))
	if err != nil {
		return err
	}
	side, err := doorSideParam(action)
	if err != nil {
		return err
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	if !d.feedback.DoorsClosed() {
		return fmt.Errorf("%s: 关门未到安全位", ErrDoorsNotSafe)
	}
	write, werr := TargetFloorWrite(d.opts.Channel, floor)
	if werr != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	cmd := &commandState{
		id: commandID, action: action.GetActionType(),
		state:     rcsv1.ExecutionState_EXECUTION_RUNNING,
		startedAt: now, deadline: now.Add(d.opts.MoveTimeout),
	}
	d.commands[commandID] = cmd
	d.current = cmd
	d.sess.targetFloor = floor
	d.sess.targetSide = side
	d.phase = PhaseMoving
	return nil
}

// openLocked 执行到层开门：出口堵塞或目标地图未准备时停止下阶段授权且零写
// （P-26），未到目标层不产生可出梯证据。
func (d *Driver) openLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	handoff := paramString(action, "handoffId")
	if handoff == "" {
		return fmt.Errorf("%s: 开门缺少 handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(paramString(action, "vehicleId"), handoff); err != nil {
		return err
	}
	if d.phase != PhaseArrived {
		return fmt.Errorf("%s: 当前阶段 %s 不允许开门", ErrPhaseInvalid, d.phase)
	}
	side, err := doorSideParam(action)
	if err != nil {
		return err
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	if !d.feedback.AtFloor(d.sess.targetFloor) {
		d.setFaults(FaultArrivalUnconfirmed)
		return fmt.Errorf("%s: 当前层 %d 未到目标层 %d",
			ErrFeedbackFault, d.feedback.CurrentFloor, d.sess.targetFloor)
	}
	if !paramBool(action, "exitClear") || !paramBool(action, "targetMapReady") {
		// 目标出口堵塞/目标地图未准备：停止下阶段授权，零写且保持轿厢持有。
		d.setFaults(FaultExitBlocked)
		return fmt.Errorf("%s: 出口/目标地图证据不足", ErrExitBlocked)
	}
	cmd := &commandState{id: commandID, action: action.GetActionType(), startedAt: now}
	if d.feedback.DoorOpenLimit(side) && !d.feedback.DoorCloseLimit(side) {
		cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.commands[commandID] = cmd
		d.completed++
		d.lastActivity = now
		d.phase = PhaseExiting
		return nil
	}
	write, werr := OpenDoorWrite(d.opts.Channel, side)
	if werr != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_RUNNING
	cmd.deadline = now.Add(d.opts.OpenTimeout)
	d.commands[commandID] = cmd
	d.current = cmd
	d.phase = PhaseOpening
	return nil
}

// exitedLocked 记录车辆离开：目标侧门必须开到位，车尾必须清空。
func (d *Driver) exitedLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramString(action, "vehicleId")
	handoff := paramString(action, "handoffId")
	if vehicle == "" || handoff == "" {
		return fmt.Errorf("%s: 离梯确认缺少 vehicleId/handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(vehicle, handoff); err != nil {
		return err
	}
	if d.phase != PhaseExiting {
		return fmt.Errorf("%s: 当前阶段 %s 不是离梯阶段", ErrPhaseInvalid, d.phase)
	}
	if !paramBool(action, "tailClear") {
		return fmt.Errorf("%s: 缺少车尾清空证据", ErrDoorNotClear)
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	if !d.feedback.DoorOpenLimit(d.sess.targetSide) {
		return fmt.Errorf("%s: 目标侧 %s 门未开到位", ErrDoorNotOpen, d.sess.targetSide)
	}
	d.sess.exited = true
	d.recordSuccessLocked(commandID, action.GetActionType(), now)
	d.phase = PhaseClosing
	return nil
}

// clearLocked 执行清零：门命令与目标层写 0 并读回；门未在安全位不允许清零/释放。
func (d *Driver) clearLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	if !paramBool(action, "doorClear") {
		return fmt.Errorf("%s: 缺少门区清空证据", ErrDoorNotClear)
	}
	handoff := paramString(action, "handoffId")
	if handoff == "" {
		return fmt.Errorf("%s: 清零缺少 handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(paramString(action, "vehicleId"), handoff); err != nil {
		return err
	}
	if d.phase != PhaseClosing || d.sess == nil || !d.sess.exited {
		return fmt.Errorf("%s: 当前阶段 %s 不允许清零", ErrPhaseInvalid, d.phase)
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	if !d.feedback.DoorsClosed() {
		return fmt.Errorf("%s: 关门未到安全位", ErrDoorsNotSafe)
	}
	cmd := &commandState{
		id: commandID, action: action.GetActionType(),
		state:     rcsv1.ExecutionState_EXECUTION_RUNNING,
		startedAt: now, deadline: now.Add(d.opts.ClearTimeout),
	}
	if d.feedback.DoorCommand != DoorCommandClear {
		write, werr := ClearDoorWrite(d.opts.Channel)
		if werr != nil {
			d.rejected++
			return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
		}
		if err := d.applyLocked(write, now); err != nil {
			return fmt.Errorf("%s: %w", ErrWriteFailed, err)
		}
	}
	if d.feedback.TargetFloor != 0 {
		write, werr := ClearTargetWrite(d.opts.Channel)
		if werr != nil {
			d.rejected++
			return fmt.Errorf("%s: %w", ErrWriteRejected, werr)
		}
		if err := d.applyLocked(write, now); err != nil {
			return fmt.Errorf("%s: %w", ErrWriteFailed, err)
		}
	}
	d.commands[commandID] = cmd
	d.current = cmd
	d.sess.clearPending = true
	return nil
}

// releaseLocked 释放轿厢：只有当前会话持有者可以释放，必须先关门清零。
func (d *Driver) releaseLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramString(action, "vehicleId")
	handoff := paramString(action, "handoffId")
	if vehicle == "" || handoff == "" {
		return fmt.Errorf("%s: 释放缺少 vehicleId/handoffId", ErrInvalidRequest)
	}
	if err := d.requireSessionLocked(vehicle, handoff); err != nil {
		return err
	}
	if d.phase != PhaseReleased {
		return fmt.Errorf("%s: 当前阶段 %s 不允许释放", ErrPhaseInvalid, d.phase)
	}
	if err := d.requireHealthyLocked(now); err != nil {
		return err
	}
	if !d.feedback.DoorsClosed() {
		return fmt.Errorf("%s: 关门未到安全位", ErrDoorsNotSafe)
	}
	if d.feedback.TargetFloor != 0 {
		return fmt.Errorf("%s: 目标层未清零", ErrDoorNotClear)
	}
	d.holder = ""
	d.sess = nil
	d.queued = nil
	d.phase = PhaseAvailable
	d.recordSuccessLocked(commandID, action.GetActionType(), now)
	return nil
}

// resetLocked 执行单梯维护复位：仅轿厢无占用且无未决命令时写复位值，写后
// 立即读回；读回失败按结果未知上报，不得假定复位成功。
func (d *Driver) resetLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	if paramString(action, "maintenanceAuthorizationId") == "" {
		return fmt.Errorf("%s: 缺少维护授权", ErrMaintenanceRequired)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if d.holder != "" {
		return fmt.Errorf("%s: 轿厢由 %s 持有", ErrHeldByVehicle, d.holder)
	}
	write, err := ResetWrite(d.opts.Channel)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	cmd := &commandState{id: commandID, action: action.GetActionType(), startedAt: now}
	if err := d.refreshLocked(now); err != nil {
		cmd.state = rcsv1.ExecutionState_EXECUTION_UNKNOWN
		d.commands[commandID] = cmd
		d.phase = PhaseUnknown
		d.setFaults(FaultResetUnknown)
		return fmt.Errorf("%s: %w", ErrResetUnknown, err)
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	d.commands[commandID] = cmd
	d.completed++
	d.holder = ""
	d.sess = nil
	d.queued = nil
	d.phase = PhaseAvailable
	d.faults = nil
	d.injectedFault = ""
	d.lastActivity = now
	return nil
}

// Poll 读取一次新鲜反馈并推进阶段机；now 用于超时、反馈有效期与排队过期判断。
func (d *Driver) Poll(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.injectedFault != "" {
		return
	}
	d.expireQueueLocked(now)
	if err := d.refreshLocked(now); err != nil {
		if d.hasActiveLocked() && now.Sub(d.lastReadAt) > d.opts.StateValidity {
			d.failCurrent(FaultFeedbackStale, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
		}
		return
	}
	switch d.phase {
	case PhaseCalling:
		d.pollCalling(now)
	case PhaseMoving:
		d.pollMoving(now)
	case PhaseOpening:
		d.pollOpening(now)
	case PhaseClosing:
		d.pollClosing(now)
	default:
		d.pollIdle(now)
	}
}

// expireQueueLocked 让超期排队请求明确失败并告警；从不代发物理写入（P-25）。
func (d *Driver) expireQueueLocked(now time.Time) {
	if d.queued == nil || now.Before(d.queued.deadline) {
		return
	}
	entry := d.queued
	if cmd, ok := d.commands[entry.command]; ok && !cmd.terminal() {
		cmd.state = rcsv1.ExecutionState_EXECUTION_FAILED
	}
	d.setFaults(FaultQueueExpired)
	d.queued = nil
}

// pollCalling 处理呼梯阶段：到源层后按需写开门，开到位才生成可进入证据。
func (d *Driver) pollCalling(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.failCurrent(codes[0], rcsv1.ExecutionState_EXECUTION_FAILED, now)
		return
	}
	if d.current == nil || d.sess == nil {
		return
	}
	side := d.sess.sourceSide
	if !d.feedback.AtFloor(d.sess.sourceFloor) {
		if now.After(d.current.deadline) {
			d.failCurrent(FaultCallTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
		}
		return
	}
	if d.feedback.DoorOpenLimit(side) {
		d.succeedCurrent(now)
		d.phase = PhaseBoarding
		return
	}
	if !d.sess.sourceOpenWritten {
		// 已到源层：按呼梯意图补写源侧开门，并把等待条件改为开到位。
		write, err := OpenDoorWrite(d.opts.Channel, side)
		if err != nil {
			d.failCurrent(ErrWriteRejected, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
			return
		}
		if err := d.applyLocked(write, now); err != nil {
			d.failCurrent(ErrWriteFailed, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
			return
		}
		d.sess.sourceOpenWritten = true
		d.current.deadline = now.Add(d.opts.OpenTimeout)
		return
	}
	if now.After(d.current.deadline) {
		d.failCurrent(FaultOpenTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollMoving 处理运行阶段：只有当前层等于目标层且门在安全位才算到层；
// 目标层回显本身不构成到层证据（P-24）。
func (d *Driver) pollMoving(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.failCurrent(codes[0], rcsv1.ExecutionState_EXECUTION_FAILED, now)
		return
	}
	if d.current == nil || d.sess == nil {
		return
	}
	if !d.feedback.DoorsClosed() {
		// 运行中门不在安全位：立即隔离，不生成到层/出梯证据。
		d.failCurrent(FaultDoorsNotSafe, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
		return
	}
	if d.feedback.AtFloor(d.sess.targetFloor) {
		d.succeedCurrent(now)
		d.phase = PhaseArrived
		return
	}
	if now.After(d.current.deadline) {
		d.failCurrent(FaultMoveTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollOpening 处理目标侧开门：开到位且当前层未变才生成可出梯证据。
func (d *Driver) pollOpening(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.failCurrent(codes[0], rcsv1.ExecutionState_EXECUTION_FAILED, now)
		return
	}
	if d.current == nil || d.sess == nil {
		return
	}
	if d.feedback.DoorOpenLimit(d.sess.targetSide) {
		if !d.feedback.AtFloor(d.sess.targetFloor) {
			d.failCurrent(FaultArrivalUnconfirmed, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
			return
		}
		d.succeedCurrent(now)
		d.phase = PhaseExiting
		return
	}
	if now.After(d.current.deadline) {
		d.failCurrent(FaultOpenTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollClosing 处理关门与清零：先等关到位，再写门命令清零，最后读回。
func (d *Driver) pollClosing(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.failCurrent(codes[0], rcsv1.ExecutionState_EXECUTION_FAILED, now)
		return
	}
	if d.current == nil || d.sess == nil {
		return
	}
	if d.sess.clearPending {
		d.pollClearing(now)
		return
	}
	side := d.sess.targetSide
	if d.sess.closeStage == "source" {
		side = d.sess.sourceSide
	}
	if !d.feedback.DoorClosed(side) {
		if now.After(d.current.deadline) {
			d.failCurrent(FaultCloseTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
		}
		return
	}
	if d.feedback.DoorCommand != DoorCommandClear {
		write, err := ClearDoorWrite(d.opts.Channel)
		if err != nil {
			d.failCurrent(ErrWriteRejected, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
			return
		}
		if err := d.applyLocked(write, now); err != nil {
			d.failCurrent(ErrWriteFailed, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
			return
		}
		d.current.deadline = now.Add(d.opts.ClearTimeout)
		return
	}
	stage := d.sess.closeStage
	d.sess.closeStage = ""
	d.succeedCurrent(now)
	if stage == "source" {
		d.phase = PhaseSelecting
	} else {
		// 目标侧关门完成：等待 clear 清零目标层。
		d.phase = PhaseClosing
	}
}

// pollClearing 处理清零读回：门命令与目标层都读回 0 且门在安全位才完成。
func (d *Driver) pollClearing(now time.Time) {
	if d.feedback.DoorCommand == DoorCommandClear && d.feedback.TargetFloor == 0 &&
		d.feedback.DoorsClosed() {
		d.sess.clearPending = false
		d.succeedCurrent(now)
		d.phase = PhaseReleased
		return
	}
	if now.After(d.current.deadline) {
		d.failCurrent(FaultClearTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollIdle 监控无未决命令阶段的现场不变量：持有期间门位/楼层丢失即隔离。
func (d *Driver) pollIdle(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.setFaults(codes...)
		d.phase = PhaseUnknown
		return
	}
	switch d.phase {
	case PhaseBoarding:
		if d.sess != nil && !d.feedback.DoorOpenLimit(d.sess.sourceSide) {
			d.setFaults(FaultFeedbackLost)
			d.phase = PhaseUnknown
		}
	case PhaseSelecting:
		if !d.feedback.DoorsClosed() {
			d.setFaults(FaultFeedbackLost)
			d.phase = PhaseUnknown
		}
	case PhaseArrived, PhaseExiting:
		if d.sess != nil && !d.feedback.AtFloor(d.sess.targetFloor) {
			d.setFaults(FaultFeedbackLost)
			d.phase = PhaseUnknown
		}
	case PhaseUnknown:
		if d.holder == "" && !d.hasActiveLocked() {
			d.faults = nil
			d.phase = PhaseAvailable
		}
	}
}

// requireSessionLocked 校验车辆/交接单与当前轿厢会话一致；vehicle 为空表示
// 调用方只校验交接单（旧会话无释放权/无操作权，P-25）。
func (d *Driver) requireSessionLocked(vehicle, handoff string) error {
	if d.sess == nil {
		return fmt.Errorf("%s: 当前没有轿厢会话", ErrSessionMismatch)
	}
	if handoff != "" && d.sess.handoff != handoff {
		return fmt.Errorf("%s: 交接单 %s 不属于当前会话 %s",
			ErrSessionMismatch, handoff, d.sess.handoff)
	}
	if vehicle != "" && d.sess.vehicle != vehicle {
		return fmt.Errorf("%s: 车辆 %s 不是轿厢持有者 %s",
			ErrSessionMismatch, vehicle, d.sess.vehicle)
	}
	return nil
}

// requireHealthyLocked 读取新鲜反馈并校验故障位/门位矛盾：任一不成立即零写拒绝。
func (d *Driver) requireHealthyLocked(now time.Time) error {
	if err := d.refreshLocked(now); err != nil {
		return fmt.Errorf("%s: %w", ErrFeedbackInvalid, err)
	}
	if !d.freshLocked(now) {
		return fmt.Errorf("%s: 反馈超期", ErrFeedbackStale)
	}
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		return fmt.Errorf("%s: %s", ErrFeedbackFault, strings.Join(codes, ","))
	}
	return nil
}

// floorCode 按 profile 标定表把楼层标识映射为 PLC 楼层号；未登记即目标层非法。
func (d *Driver) floorCode(floorID string) (uint16, error) {
	if floorID == "" {
		return 0, fmt.Errorf("%s: 缺少楼层标识", ErrInvalidRequest)
	}
	floor, ok := d.opts.Floors[floorID]
	if !ok || floor == 0 {
		return 0, fmt.Errorf("%s: 楼层标识 %q 未在 profile 标定表内", ErrFloorInvalid, floorID)
	}
	return floor, nil
}

// succeedCurrent 将当前命令置成功并清理执行槽。
func (d *Driver) succeedCurrent(now time.Time) {
	if d.current != nil {
		d.current.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.current = nil
		d.completed++
	}
	d.lastActivity = now
}

// recordSuccessLocked 登记一条立即成功的命令（无物理写动作）。
func (d *Driver) recordSuccessLocked(commandID, actionType string, now time.Time) {
	d.commands[commandID] = &commandState{
		id: commandID, action: actionType,
		state: rcsv1.ExecutionState_EXECUTION_SUCCEEDED, startedAt: now,
	}
	d.completed++
	d.lastActivity = now
}

// failCurrent 将当前命令置失败或未知，并进入 Unknown 保护态（不自动释放轿厢）。
func (d *Driver) failCurrent(code string, state rcsv1.ExecutionState, now time.Time) {
	if d.current != nil {
		d.current.state = state
		d.current = nil
	}
	d.phase = PhaseUnknown
	d.setFaults(code)
	d.lastActivity = now
}

// setFaults 合并故障码（去重），供快照告警。
func (d *Driver) setFaults(codes ...string) {
	for _, code := range codes {
		if code == "" {
			continue
		}
		exists := false
		for _, existing := range d.faults {
			if existing == code {
				exists = true
				break
			}
		}
		if !exists {
			d.faults = append(d.faults, code)
		}
	}
}

// hasActiveLocked 判断是否有未决命令。
func (d *Driver) hasActiveLocked() bool {
	return d.current != nil && !d.current.terminal()
}

// refreshLocked 读取一次电梯 5 字反馈并更新新鲜度；读取或解析失败标记状态失效。
func (d *Driver) refreshLocked(now time.Time) error {
	words, err := d.plc.ReadHolding(d.block.Start, d.block.Words)
	if err != nil {
		d.freshness.Invalidate()
		return err
	}
	fb, err := Decode(words)
	if err != nil {
		d.freshness.Invalidate()
		return err
	}
	if !d.freshness.Observe(now, d.freshness.SnapshotSeq+1) {
		// 倒序或重复采样不推进命令（24WCS §3.2 / P-05）。
		d.freshness.Invalidate()
		return fmt.Errorf("%s: 采样时间倒序", FaultFeedbackInvalid)
	}
	d.feedback = fb
	d.hasFeedback = true
	d.lastReadAt = now
	d.lastActivity = now
	return nil
}

// freshLocked 判断反馈是否可用于推进命令。
func (d *Driver) freshLocked(now time.Time) bool {
	return d.freshness.Fresh(now, d.opts.StateValidity)
}

// applyLocked 写入守卫：地址必须在当前电梯块白名单内、命令值合法，守卫拒绝
// 时不产生任何物理写（B+1 只读字与全局复位字在此被拒，P-22/P-38）。
func (d *Driver) applyLocked(write modbus.RegisterWrite, now time.Time) error {
	if err := d.block.CheckCommandWrite(write.Address, write.Values); err != nil {
		d.rejected++
		return err
	}
	return d.dispatchLocked(write, now)
}

// dispatchLocked 外发写入并计数。
func (d *Driver) dispatchLocked(write modbus.RegisterWrite, now time.Time) error {
	var err error
	if len(write.Values) == 1 {
		err = d.plc.WriteSingle(write.Address, write.Values[0])
	} else {
		err = d.plc.WriteMultiple(write.Address, write.Values)
	}
	if err != nil {
		return err
	}
	d.writes++
	d.lastActivity = now
	return nil
}

// Query 返回命令执行状态；无记录返回 UNKNOWN。
func (d *Driver) Query(commandID string) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cmd, ok := d.commands[commandID]; ok {
		return cmd.state
	}
	return rcsv1.ExecutionState_EXECUTION_UNKNOWN
}

// CommandStates 返回全部命令状态副本（适配器上报执行证据用）。
func (d *Driver) CommandStates() map[string]rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]rcsv1.ExecutionState, len(d.commands))
	for id, cmd := range d.commands {
		out[id] = cmd.state
	}
	return out
}

// Observe 返回电梯现场观测：阶段、故障码、轿厢持有会话与楼层。
func (d *Driver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	obs := Observation{
		Phase: d.phase, Completed: d.completed,
		LastActivity: d.lastActivity, Holder: d.holder,
		Faults:       append([]string(nil), d.faults...),
		CurrentFloor: d.feedback.CurrentFloor, TargetFloor: d.feedback.TargetFloor,
	}
	if d.sess != nil {
		obs.Handoff = d.sess.handoff
	}
	if d.injectedFault != "" {
		obs.Faults = append([]string{d.injectedFault}, obs.Faults...)
	}
	obs.State = "IDLE"
	if d.hasActiveLocked() {
		obs.State = "BUSY"
	}
	if len(obs.Faults) > 0 || d.phase == PhaseUnknown {
		obs.State = "FAULTED"
	}
	if len(obs.Faults) > 0 {
		obs.Fault = obs.Faults[len(obs.Faults)-1]
	}
	return obs
}

// SetFault 注入驱动故障（联调模拟失联）；空串清除。
func (d *Driver) SetFault(fault string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.injectedFault = fault
	if fault != "" {
		d.phase = PhaseUnknown
		d.setFaults(fault)
	}
}

// Phase 返回当前电梯阶段。
func (d *Driver) Phase() Phase {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.phase
}

// Holder 返回当前轿厢持有车辆（空串表示无占用）。
func (d *Driver) Holder() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holder
}

// Session 返回当前轿厢会话（车辆、交接单、源/目标层与门侧）。
func (d *Driver) Session() (vehicle, handoff string, sourceFloor, targetFloor uint16, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sess == nil {
		return "", "", 0, 0, false
	}
	return d.sess.vehicle, d.sess.handoff, d.sess.sourceFloor, d.sess.targetFloor, true
}

// Queued 返回当前排队请求（车辆、交接单、过期时间），无排队返回 false。
func (d *Driver) Queued() (vehicle, handoff string, expires time.Time, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queued == nil {
		return "", "", time.Time{}, false
	}
	return d.queued.vehicle, d.queued.handoff, d.queued.deadline, true
}

// WriteCount 返回已发出的物理写入次数。
func (d *Driver) WriteCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.writes
}

// RejectedWrites 返回被白名单/形态守卫拒绝的写入次数（零物理写证据）。
func (d *Driver) RejectedWrites() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rejected
}

// LastFeedback 返回最近一次解析成功的电梯反馈。
func (d *Driver) LastFeedback() (Feedback, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.feedback, d.hasFeedback
}

// now 返回注入时钟的当前时间。
func (d *Driver) now() time.Time { return d.opts.Clock() }

// doorSideParam 读取门侧参数；缺省为 FRONT（兼容旧客户端与 lift 别名）。
func doorSideParam(action *rcsv1.DeviceAction) (DoorSide, error) {
	value := paramString(action, "doorSide")
	if value == "" {
		return SideFront, nil
	}
	return ParseDoorSide(value)
}

// paramString 读取 Struct 参数的字符串字段。
func paramString(action *rcsv1.DeviceAction, key string) string {
	params := action.GetParameters()
	if params == nil {
		return ""
	}
	return params.GetFields()[key].GetStringValue()
}

// paramBool 读取布尔参数：接受 bool 或字符串 "true"；缺省为 false。
func paramBool(action *rcsv1.DeviceAction, key string) bool {
	params := action.GetParameters()
	if params == nil {
		return false
	}
	value := params.GetFields()[key]
	if value == nil {
		return false
	}
	switch v := value.GetKind().(type) {
	case *structpb.Value_BoolValue:
		return v.BoolValue
	case *structpb.Value_StringValue:
		return strings.EqualFold(v.StringValue, "true")
	case *structpb.Value_NumberValue:
		return v.NumberValue != 0
	}
	return false
}
