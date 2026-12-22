package conveyor

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/modbus"
)

// 输送线动作（08契约 §4 输送线动作表）：申请交接、驶入、退出、释放、停止申请
// 与维护复位。动作名只扩展 conveyor 命名空间，kind 仍为 conveyor，
// 不改 modbus 与 proto 生成物。
const (
	// ActionRequestTransfer 申请交接：按方向写 1/8，并持有工位。
	ActionRequestTransfer = "conveyor.request_transfer"
	// ActionEnter 驶入（启动）：许可新鲜返回后写 2。
	ActionEnter = "conveyor.enter"
	// ActionLeave 退出：车尾清空且车端交接成功后写 4。
	ActionLeave = "conveyor.leave"
	// ActionRelease 释放：停稳后清零（按 profile）并读回。
	ActionRelease = "conveyor.release"
	// ActionStop 停止申请：仅驶入前可中止，写 0。
	ActionStop = "conveyor.stop"
	// ActionReset 单通道维护复位（仅核心维护授权）。
	ActionReset = "conveyor.reset"
)

// SchemaID 返回动作的参数 Schema ID；未登记动作返回空串。
func SchemaID(action string) string {
	switch action {
	case ActionRequestTransfer:
		return "rcs.conveyor.request_transfer.v1"
	case ActionEnter:
		return "rcs.conveyor.enter.v1"
	case ActionLeave:
		return "rcs.conveyor.leave.v1"
	case ActionRelease:
		return "rcs.conveyor.release.v1"
	case ActionStop:
		return "rcs.conveyor.stop.v1"
	case ActionReset:
		return "rcs.conveyor.reset.v1"
	}
	return ""
}

// ActionTypes 返回输送线支持的动作（稳定顺序，首项保持既有交接动作）。
func ActionTypes() []string {
	return []string{
		ActionRequestTransfer, ActionEnter, ActionLeave,
		ActionRelease, ActionStop, ActionReset,
	}
}

// Phase 是 24WCS §7.2 的输送线交接阶段。
type Phase string

// 输送线交接阶段。
const (
	// PhaseAvailable 工位可用（无会话、无占用）。
	PhaseAvailable Phase = "AVAILABLE"
	// PhaseRequested 申请握手已写（1/8），等待新鲜允许进入。
	PhaseRequested Phase = "REQUESTED"
	// PhaseStarting 已写驶入（2），等待进入回显。
	PhaseStarting Phase = "STARTING"
	// PhaseRunning 交接运行中（进入已确认，等待车端取放结果）。
	PhaseRunning Phase = "RUNNING"
	// PhaseArrived 到位：车端交接成功且货物身份一致（扩展 profile 另有到位位）。
	PhaseArrived Phase = "ARRIVED"
	// PhaseSettled 停稳：退出回显连续新鲜稳定且无堵塞，等待释放。
	PhaseSettled Phase = "SETTLED"
	// PhaseReleased 已释放（清零读回成功，工位可复用）。
	PhaseReleased Phase = "RELEASED"
	// PhaseUnknown 超时、故障、堵塞、回显矛盾或失联，禁止据旧信号推进。
	PhaseUnknown Phase = "UNKNOWN"
)

// Observation 是输送线驱动的现场观测（归一化 DeviceSnapshot 的数据源）。
type Observation struct {
	State        string // IDLE / BUSY / FAULTED
	Phase        Phase
	Fault        string
	Faults       []string
	Completed    int64
	LastActivity time.Time
	Holder       string
	LoadID       string
	StationPoint string
}

// SessionInfo 是工位会话快照（持有车辆、交接号、货物、方向、回显与零写证据）。
type SessionInfo struct {
	Phase           Phase
	Holder          string
	HandoverID      string
	LoadID          string
	StationPointID  string
	Direction       string
	ProfileID       string
	Channel         int
	BlockStart      uint16
	ExpectedEcho    uint16
	Feedback        Feedback
	HasFeedback     bool
	PermissionArmed bool
	Faults          []string
	Writes          int
	RejectedWrites  int
	Completed       int64
}

// Options 是输送线驱动参数。
type Options struct {
	// Channel 为 PLC 输送线通道 1–15。
	Channel int
	// Profile 是现场 profile（扩展位是否可观测、清零时机）。
	Profile Profile
	// PermissionTimeout 是申请后等待允许进入的超时。
	PermissionTimeout time.Duration
	// EnterTimeout 是驶入命令等待回显的超时。
	EnterTimeout time.Duration
	// TransferTimeout 是运行阶段的交接超时。
	TransferTimeout time.Duration
	// ArriveTimeout 是退出命令等待到位/退出回显的超时。
	ArriveTimeout time.Duration
	// ClearTimeout 是释放清零读回的超时。
	ClearTimeout time.Duration
	// StateValidity 是反馈有效期，超期不得推进命令。
	StateValidity time.Duration
	// WriteFC16 为 true 时单字命令也用 FC16 写（现场兼容开关，默认 FC06）。
	WriteFC16 bool
	// Clock 注入时钟（测试用），缺省 time.Now。
	Clock func() time.Time
}

// DefaultOptions 返回输送线驱动默认参数：申请 10s、驶入 10s、运行 60s、
// 到位 10s、清零 3s、状态有效期 3s、基础 profile、FC06 写单字。
func DefaultOptions(channel int) Options {
	return Options{
		Channel:           channel,
		Profile:           DefaultProfile(),
		PermissionTimeout: 10 * time.Second,
		EnterTimeout:      10 * time.Second,
		TransferTimeout:   60 * time.Second,
		ArriveTimeout:     10 * time.Second,
		ClearTimeout:      3 * time.Second,
		StateValidity:     3 * time.Second,
		Clock:             time.Now,
	}
}

// commandState 是一条输送线命令的执行记录。
type commandState struct {
	id        string
	action    string
	signature string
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

// Driver 是输送线现场驱动：寄存器映射 + 交接阶段机 + 写入白名单守卫。
// 设备语义全部留在本包，Transport 只提供 FC03/FC06/FC16 读写边界。
type Driver struct {
	mu      sync.Mutex
	opts    Options
	plc     Transport
	block   modbus.Block
	profile Profile

	phase  Phase
	holder string

	handoverID     string
	loadID         string
	stationPointID string
	direction      string

	// permissionArmed 表示已观察到允许进入为低电平，之后的高电平才算本次新鲜许可。
	permissionArmed bool
	// expectedEcho/previousEcho 是本次会话的握手回显期望与上一阶段值，
	// 用于识别"未下发却回显 2/4"或"旧握手仍高"。
	expectedEcho uint16
	previousEcho uint16
	// arrivedSamples 是退出回显的连续新鲜稳定样本数（停稳确认）。
	arrivedSamples int
	// enteredAt 是进入回显确认的时间，用于运行阶段交接超时。
	enteredAt time.Time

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

// NewDriver 构造输送线驱动：通道 1–15，profile 非法时拒绝启用。
func NewDriver(opts Options, plc Transport) (*Driver, error) {
	if plc == nil {
		return nil, fmt.Errorf("conveyor: 缺少 Transport")
	}
	opts.Profile = opts.Profile.withDefaults()
	if err := opts.Profile.Validate(); err != nil {
		return nil, err
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.PermissionTimeout <= 0 {
		opts.PermissionTimeout = 10 * time.Second
	}
	if opts.EnterTimeout <= 0 {
		opts.EnterTimeout = 10 * time.Second
	}
	if opts.TransferTimeout <= 0 {
		opts.TransferTimeout = 60 * time.Second
	}
	if opts.ArriveTimeout <= 0 {
		opts.ArriveTimeout = 10 * time.Second
	}
	if opts.ClearTimeout <= 0 {
		opts.ClearTimeout = 3 * time.Second
	}
	if opts.StateValidity <= 0 {
		opts.StateValidity = 3 * time.Second
	}
	block, err := Block(opts.Channel)
	if err != nil {
		return nil, err
	}
	return &Driver{
		opts: opts, plc: plc, block: block, profile: opts.Profile,
		phase: PhaseAvailable, commands: make(map[string]*commandState),
	}, nil
}

// Kind 返回设施类型。
func (d *Driver) Kind() string { return "conveyor" }

// Channel 返回通道号。
func (d *Driver) Channel() int { return d.opts.Channel }

// ProfileID 返回 profile 标识。
func (d *Driver) ProfileID() string { return d.profile.ID }

// Capabilities 返回输送线动作能力矩阵。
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

// Send 下发输送线动作：同 commandId 幂等，同 ID 改参拒绝；物理写入前先读
// 新鲜反馈，白名单/形态/阶段守卫不通过时零写。
func (d *Driver) Send(commandID string, action *rcsv1.DeviceAction) error {
	if commandID == "" {
		return fmt.Errorf("%s: 缺少 commandId", ErrInvalidRequest)
	}
	if action == nil {
		return fmt.Errorf("%s: 缺少动作", ErrInvalidRequest)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	signature := actionSignature(action)
	if existing, ok := d.commands[commandID]; ok {
		if existing.signature != signature {
			return fmt.Errorf("%s: commandId %s 已用于 %s", ErrDuplicateCommand, commandID, existing.action)
		}
		return nil
	}
	now := d.now()
	switch action.GetActionType() {
	case ActionRequestTransfer:
		return d.requestLocked(commandID, action, now)
	case ActionEnter:
		return d.enterLocked(commandID, action, now)
	case ActionLeave:
		return d.leaveLocked(commandID, action, now)
	case ActionRelease:
		return d.releaseLocked(commandID, action, now)
	case ActionStop:
		return d.stopLocked(commandID, action, now)
	case ActionReset:
		return d.resetLocked(commandID, action, now)
	}
	return fmt.Errorf("%s: %s", ErrUnknownAction, action.GetActionType())
}

// requestLocked 执行申请交接：方向 1/8、工位持有归属、货位有货一致性，
// 全部在物理写之前判定（P-28/P-30）。
func (d *Driver) requestLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	direction := paramText(action, "direction")
	handover := paramText(action, "handoverId")
	load := paramText(action, "loadId")
	station := paramText(action, "stationPointId")
	vehicle := paramText(action, "vehicleId")
	if direction != DirectionLoad && direction != DirectionUnload {
		return fmt.Errorf("%s: 方向 %q（LOAD/UNLOAD）", ErrInvalidDirection, direction)
	}
	if handover == "" || load == "" || station == "" || vehicle == "" {
		return fmt.Errorf("%s: 缺少 handoverId/loadId/stationPointId/vehicleId", ErrInvalidRequest)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if d.holder != "" && d.holder != vehicle {
		return fmt.Errorf("%s: 工位由 %s 持有", ErrStationHeld, d.holder)
	}
	if d.holder == vehicle && d.phase != PhaseAvailable && d.phase != PhaseReleased {
		// 申请已受理但尚未驶入：重复请求不重写握手，也不再发新申请（P-28）。
		return fmt.Errorf("%s: 交接 %s 仍在 %s，不发新申请", ErrBusy, d.handoverID, d.phase)
	}
	if d.holder == vehicle && (d.handoverID != handover || (d.loadID != "" && d.loadID != load)) {
		return fmt.Errorf("%s: 交接 %s/%s 与工位持有 %s/%s 不一致",
			ErrLoadMismatch, handover, load, d.handoverID, d.loadID)
	}
	if err := d.refreshLocked(now); err != nil {
		return fmt.Errorf("%s: %w", ErrFeedbackInvalid, err)
	}
	if !d.freshLocked(now) {
		return fmt.Errorf("%s: 反馈超期", ErrFeedbackStale)
	}
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		return fmt.Errorf("%s: %s", ErrFeedbackFault, strings.Join(codes, ","))
	}
	if code := d.checkEchoLocked(); code != "" {
		return fmt.Errorf("%s: 旧握手回显 0x%02X 未清零", ErrFeedbackFault, d.feedback.Command)
	}
	if err := d.checkCargoLocked(direction); err != nil {
		return err
	}
	write, err := RequestWrite(d.opts.Channel, direction)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	d.newCommandLocked(commandID, action, now, d.opts.PermissionTimeout)
	d.phase = PhaseRequested
	d.holder = vehicle
	d.handoverID, d.loadID, d.stationPointID, d.direction = handover, load, station, direction
	d.setEchoLocked(write.Values[0])
	// 许可在申请时已为高：必须先观察到低电平，才接受本次高电平（旧许可不算数）。
	d.permissionArmed = !d.feedback.AllowedEnter
	d.arrivedSamples = 0
	d.lastActivity = now
	return nil
}

// enterLocked 执行驶入（启动）：需要新鲜允许进入、非旧高电平、无故障无堵塞。
func (d *Driver) enterLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramText(action, "vehicleId")
	handover := paramText(action, "handoverId")
	station := paramText(action, "stationPointId")
	if vehicle == "" || handover == "" || station == "" {
		return fmt.Errorf("%s: 缺少 vehicleId/handoverId/stationPointId", ErrInvalidRequest)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.blocksStepLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if err := d.requireHolderLocked(vehicle); err != nil {
		return err
	}
	if err := d.checkSessionLocked(handover, station); err != nil {
		return err
	}
	if d.phase != PhaseRequested {
		return fmt.Errorf("%s: 阶段 %s 不允许驶入", ErrPhaseNotReady, d.phase)
	}
	if err := d.refreshLocked(now); err != nil {
		return fmt.Errorf("%s: %w", ErrFeedbackInvalid, err)
	}
	if !d.freshLocked(now) {
		return fmt.Errorf("%s: 反馈超期", ErrFeedbackStale)
	}
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		return fmt.Errorf("%s: %s", ErrFeedbackFault, strings.Join(codes, ","))
	}
	if code := d.checkEchoLocked(); code != "" {
		return fmt.Errorf("%s: 回显 0x%02X 与本次申请不一致", ErrFeedbackFault, d.feedback.Command)
	}
	if !d.feedback.AllowedEnter || !d.permissionArmed {
		return fmt.Errorf("%s: 允许进入未返回或旧许可仍高", ErrPermissionPending)
	}
	write, err := EnterWrite(d.opts.Channel)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	d.newCommandLocked(commandID, action, now, d.opts.EnterTimeout)
	d.phase = PhaseStarting
	d.setEchoLocked(CommandEntering)
	d.lastActivity = now
	return nil
}

// leaveLocked 执行退出：必须同时具备车尾清空、车端交接成功与货物身份一致，
// 才允许写 4（P-29/P-30）。
func (d *Driver) leaveLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramText(action, "vehicleId")
	handover := paramText(action, "handoverId")
	station := paramText(action, "stationPointId")
	load := paramText(action, "loadId")
	tailClear := paramBool(action, "tailClear")
	transferOK := paramBool(action, "transferSucceeded")
	if vehicle == "" || handover == "" || station == "" || load == "" {
		return fmt.Errorf("%s: 缺少 vehicleId/handoverId/stationPointId/loadId", ErrInvalidRequest)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.blocksStepLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if err := d.requireHolderLocked(vehicle); err != nil {
		return err
	}
	if err := d.checkSessionLocked(handover, station); err != nil {
		return err
	}
	if load != d.loadID {
		d.isolateLocked(FaultCargoContradiction, now)
		return fmt.Errorf("%s: 货物 %s 与工位持有 %s 不一致", ErrLoadMismatch, load, d.loadID)
	}
	if d.phase != PhaseRunning && d.phase != PhaseArrived {
		return fmt.Errorf("%s: 阶段 %s 不允许退出", ErrPhaseNotReady, d.phase)
	}
	if !tailClear {
		return fmt.Errorf("%s: 缺少车尾清空证据", ErrTailNotClear)
	}
	if !transferOK {
		// 车端未成功：不提交交接，工位仍保护，且零写。
		return fmt.Errorf("%s: 车端交接未成功，不提交交接", ErrTransferUnconfirmed)
	}
	if err := d.refreshLocked(now); err != nil {
		return fmt.Errorf("%s: %w", ErrFeedbackInvalid, err)
	}
	if !d.freshLocked(now) {
		return fmt.Errorf("%s: 反馈超期", ErrFeedbackStale)
	}
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		return fmt.Errorf("%s: %s", ErrFeedbackFault, strings.Join(codes, ","))
	}
	if code := d.checkEchoLocked(); code != "" {
		return fmt.Errorf("%s: 回显 0x%02X 与本次会话不一致", ErrFeedbackFault, d.feedback.Command)
	}
	if d.profile.InPosition && !d.feedback.InPosition {
		return fmt.Errorf("%s: 到位反馈未置位，不允许退出", ErrPhaseNotReady)
	}
	if err := d.checkCargoAfterTransferLocked(); err != nil {
		return err
	}
	write, err := LeaveWrite(d.opts.Channel)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	d.newCommandLocked(commandID, action, now, d.opts.ArriveTimeout)
	// 基础 profile 无到位传感器：车端交接成功 + 货物身份一致即登记到位证据。
	d.phase = PhaseArrived
	d.setEchoLocked(CommandLeaved)
	d.arrivedSamples = 0
	d.lastActivity = now
	return nil
}

// releaseLocked 执行释放：仅停稳后可调用，按 profile 决定是否清零并读回。
func (d *Driver) releaseLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramText(action, "vehicleId")
	handover := paramText(action, "handoverId")
	station := paramText(action, "stationPointId")
	tailClear := paramBool(action, "tailClear")
	if vehicle == "" || handover == "" || station == "" {
		return fmt.Errorf("%s: 缺少 vehicleId/handoverId/stationPointId", ErrInvalidRequest)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.blocksStepLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if err := d.requireHolderLocked(vehicle); err != nil {
		return err
	}
	if err := d.checkSessionLocked(handover, station); err != nil {
		return err
	}
	if d.phase != PhaseSettled {
		return fmt.Errorf("%s: 阶段 %s 未停稳，不允许释放", ErrPhaseNotReady, d.phase)
	}
	if !tailClear {
		return fmt.Errorf("%s: 缺少车尾清空证据", ErrTailNotClear)
	}
	if err := d.refreshLocked(now); err != nil {
		return fmt.Errorf("%s: %w", ErrFeedbackInvalid, err)
	}
	if !d.freshLocked(now) {
		return fmt.Errorf("%s: 反馈超期", ErrFeedbackStale)
	}
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		return fmt.Errorf("%s: %s", ErrFeedbackFault, strings.Join(codes, ","))
	}
	if !d.profile.ClearOnRelease {
		// 清零由设备握手周期或维护复位承担：释放只读回校验，不写寄存器。
		if d.feedback.Command != CommandClear {
			return fmt.Errorf("%s: 握手回显 0x%02X 未清零", ErrHandshakeNotCleared, d.feedback.Command)
		}
		cmd := d.newCommandLocked(commandID, action, now, 0)
		cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.completed++
		d.releaseSessionLocked(now)
		return nil
	}
	write, err := ClearWrite(d.opts.Channel)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	d.newCommandLocked(commandID, action, now, d.opts.ClearTimeout)
	d.setEchoLocked(CommandClear)
	d.lastActivity = now
	return nil
}

// stopLocked 执行停止申请：只允许在驶入前中止，第三方与已驶入一律零写（P-30）。
func (d *Driver) stopLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	vehicle := paramText(action, "vehicleId")
	station := paramText(action, "stationPointId")
	if vehicle == "" || station == "" {
		return fmt.Errorf("%s: 缺少 vehicleId/stationPointId", ErrInvalidRequest)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.current != nil && d.current.action != ActionRequestTransfer {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if err := d.requireHolderLocked(vehicle); err != nil {
		return err
	}
	if station != d.stationPointID {
		return fmt.Errorf("%s: 工位 %s 与持有 %s 不一致", ErrLoadMismatch, station, d.stationPointID)
	}
	if d.phase != PhaseRequested {
		// 已驶入后直接写 0 会中断设备动作，必须走退出/释放链路。
		return fmt.Errorf("%s: 阶段 %s 不允许直接停止", ErrStopNotAllowed, d.phase)
	}
	if err := d.refreshLocked(now); err != nil {
		return fmt.Errorf("%s: %w", ErrFeedbackInvalid, err)
	}
	if !d.freshLocked(now) {
		return fmt.Errorf("%s: 反馈超期", ErrFeedbackStale)
	}
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		return fmt.Errorf("%s: %s", ErrFeedbackFault, strings.Join(codes, ","))
	}
	write, err := ClearWrite(d.opts.Channel)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	// 未决的申请命令按取消处理，停止本身登记为成功。
	if d.current != nil {
		d.current.state = rcsv1.ExecutionState_EXECUTION_CANCELED
		d.current = nil
	}
	cmd := d.newCommandLocked(commandID, action, now, 0)
	cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	d.completed++
	d.releaseSessionLocked(now)
	return nil
}

// resetLocked 执行单通道维护复位：仅工位清空且无未决命令时写复位值并清握手，
// 写后立即读回；读回失败按结果未知上报，不得假定复位成功。
func (d *Driver) resetLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	if paramText(action, "maintenanceAuthorizationId") == "" {
		return fmt.Errorf("%s: 缺少维护授权", ErrMaintenanceRequired)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.holder != "" {
		return fmt.Errorf("%s: 工位由 %s 持有", ErrStationOccupied, d.holder)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	write, err := ResetWrite(d.opts.Channel)
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyResetLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	// WCS 默认复位链在复位值之后清握手，避免旧握手回显阻塞下一会话。
	clear, err := ClearWrite(d.opts.Channel)
	if err == nil {
		if err := d.applyLocked(clear, now); err != nil {
			d.isolateLocked(FaultResetUnknown, now)
			return fmt.Errorf("%s: 清零失败: %w", ErrResetUnknown, err)
		}
		d.setEchoLocked(CommandClear)
	}
	cmd := d.newCommandLocked(commandID, action, now, 0)
	if err := d.refreshLocked(now); err != nil {
		cmd.state = rcsv1.ExecutionState_EXECUTION_UNKNOWN
		d.isolateLocked(FaultResetUnknown, now)
		return fmt.Errorf("%s: %w", ErrResetUnknown, err)
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	d.current = nil
	d.completed++
	d.faults = nil
	d.injectedFault = ""
	d.resetSessionLocked()
	d.phase = PhaseAvailable
	d.lastActivity = now
	return nil
}

// Poll 读取一次新鲜反馈并推进阶段机；now 用于超时与反馈有效期判断。
func (d *Driver) Poll(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.injectedFault != "" {
		return
	}
	if err := d.refreshLocked(now); err != nil {
		if (d.hasActiveLocked() || d.holder != "") && now.Sub(d.lastReadAt) > d.opts.StateValidity {
			d.isolateLocked(FaultFeedbackStale, now)
		}
		return
	}
	if d.checkEchoLocked() != "" {
		d.isolateLocked(FaultEchoContradiction, now)
		return
	}
	switch d.phase {
	case PhaseRequested:
		d.pollRequested(now)
	case PhaseStarting:
		d.pollStarting(now)
	case PhaseRunning:
		d.pollRunning(now)
	case PhaseArrived:
		d.pollArrived(now)
	case PhaseSettled:
		d.pollSettled(now)
	default:
		d.pollIdle(now)
	}
}

// pollRequested 处理申请阶段：许可新鲜返回即命令成功；故障/堵塞/超时隔离。
func (d *Driver) pollRequested(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.isolateLocked(codes[0], now)
		return
	}
	if !d.feedback.AllowedEnter {
		d.permissionArmed = true
	} else if d.permissionArmed {
		d.succeedCurrentLocked(now)
		return
	}
	if d.current != nil && now.After(d.current.deadline) {
		d.isolateLocked(FaultPermissionTimeout, now)
	}
}

// pollStarting 处理驶入阶段：进入回显确认后进入运行；超时隔离。
func (d *Driver) pollStarting(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.isolateLocked(codes[0], now)
		return
	}
	if d.feedback.Echo(CommandEntering) {
		d.succeedCurrentLocked(now)
		d.phase = PhaseRunning
		d.enteredAt = now
		return
	}
	if d.current != nil && now.After(d.current.deadline) {
		d.isolateLocked(FaultEnterTimeout, now)
	}
}

// pollRunning 处理运行阶段：扩展 profile 的到位位置位即登记到位；超时隔离。
func (d *Driver) pollRunning(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.isolateLocked(codes[0], now)
		return
	}
	if d.profile.InPosition && d.feedback.InPosition {
		d.phase = PhaseArrived
		d.lastActivity = now
		return
	}
	if !d.enteredAt.IsZero() && now.Sub(d.enteredAt) > d.opts.TransferTimeout {
		d.isolateLocked(FaultTransferTimeout, now)
	}
}

// pollArrived 处理到位阶段：未写退出时等待车尾清空；写退出后等待回显稳定。
func (d *Driver) pollArrived(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.isolateLocked(codes[0], now)
		return
	}
	if d.current == nil {
		// 扩展 profile 已到位：等待核心给出车尾清空与退出动作。
		return
	}
	if d.feedback.Echo(CommandLeaved) {
		d.arrivedSamples++
	} else {
		d.arrivedSamples = 0
	}
	// 停稳要求连续两次新鲜样本确认退出回显稳定，避免把瞬时回显当成停稳。
	if d.arrivedSamples >= 2 {
		d.succeedCurrentLocked(now)
		d.phase = PhaseSettled
		return
	}
	if now.After(d.current.deadline) {
		d.isolateLocked(FaultArriveTimeout, now)
	}
}

// pollSettled 处理停稳阶段：释放清零读回成功后结束会话。
func (d *Driver) pollSettled(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.isolateLocked(codes[0], now)
		return
	}
	if d.current == nil {
		// 停稳但核心尚未释放：工位继续保护，不自动释放资源。
		return
	}
	if d.feedback.Command == CommandClear {
		d.succeedCurrentLocked(now)
		d.releaseSessionLocked(now)
		return
	}
	if now.After(d.current.deadline) {
		d.isolateLocked(FaultClearTimeout, now)
	}
}

// pollIdle 刷新空闲/未知状态：故障告警保持 Unknown，恢复健康且无占用才回 Available。
func (d *Driver) pollIdle(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.setFaults(codes...)
		d.phase = PhaseUnknown
		return
	}
	if d.holder != "" || d.hasActiveLocked() {
		return
	}
	switch d.phase {
	case PhaseUnknown, PhaseReleased:
		d.faults = nil
		d.phase = PhaseAvailable
	}
}

// newCommandLocked 登记一条新命令并占用执行槽；timeout<=0 表示无物理等待。
func (d *Driver) newCommandLocked(commandID string, action *rcsv1.DeviceAction, now time.Time, timeout time.Duration) *commandState {
	cmd := &commandState{
		id: commandID, action: action.GetActionType(), signature: actionSignature(action),
		state: rcsv1.ExecutionState_EXECUTION_RUNNING, startedAt: now,
	}
	if timeout > 0 {
		cmd.deadline = now.Add(timeout)
	}
	d.current = cmd
	d.commands[commandID] = cmd
	return cmd
}

// succeedCurrentLocked 将当前命令置成功并清执行槽。
func (d *Driver) succeedCurrentLocked(now time.Time) {
	if d.current != nil {
		d.current.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.current = nil
		d.completed++
	}
	d.lastActivity = now
}

// isolateLocked 隔离会话：当前命令置结果未知、阶段转 Unknown、工位置保护态。
// 占用与货物状态一律保留，等待核心对账或维护复位，不自动释放。
func (d *Driver) isolateLocked(code string, now time.Time) {
	if d.current != nil {
		d.current.state = rcsv1.ExecutionState_EXECUTION_UNKNOWN
		d.current = nil
	}
	d.phase = PhaseUnknown
	d.setFaults(code)
	d.lastActivity = now
}

// releaseSessionLocked 结束会话并回到已释放阶段。
func (d *Driver) releaseSessionLocked(now time.Time) {
	d.phase = PhaseReleased
	d.resetSessionLocked()
	d.lastActivity = now
}

// resetSessionLocked 清空工位会话字段（持有、交接号、货物、方向、回显期望）。
func (d *Driver) resetSessionLocked() {
	d.holder = ""
	d.handoverID, d.loadID, d.stationPointID, d.direction = "", "", "", ""
	d.expectedEcho, d.previousEcho = CommandClear, CommandClear
	d.permissionArmed = false
	d.arrivedSamples = 0
	d.enteredAt = time.Time{}
}

// setEchoLocked 记录本次写入的握手期望，并保留上一阶段值用于回显滞后窗口。
func (d *Driver) setEchoLocked(value uint16) {
	d.previousEcho = d.expectedEcho
	d.expectedEcho = value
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

// blocksStepLocked 判断未决命令是否阻塞下一步动作：同一会话的申请命令不算阻塞，
// 否则"许可未返回就想驶入"会被误报成忙，而不是许可未返回（P-28）。
func (d *Driver) blocksStepLocked() bool {
	return d.hasActiveLocked() && d.current.action != ActionRequestTransfer
}

// requireHolderLocked 校验动作发起车辆就是工位持有者（第三方一律零写）。
func (d *Driver) requireHolderLocked(vehicle string) error {
	if d.holder == "" {
		return fmt.Errorf("%s: 工位无持有会话", ErrStationHeld)
	}
	if d.holder != vehicle {
		return fmt.Errorf("%s: 工位由 %s 持有", ErrStationHeld, d.holder)
	}
	return nil
}

// checkSessionLocked 校验交接号与工位与当前会话一致。
func (d *Driver) checkSessionLocked(handover, station string) error {
	if handover != d.handoverID {
		return fmt.Errorf("%s: 交接号 %s 与持有 %s 不一致", ErrLoadMismatch, handover, d.handoverID)
	}
	if station != d.stationPointID {
		return fmt.Errorf("%s: 工位 %s 与持有 %s 不一致", ErrLoadMismatch, station, d.stationPointID)
	}
	return nil
}

// checkCargoLocked 在申请前核对货位有货状态与方向：不可观测时不虚构，交由
// 车端交接证据（P-29/P-42）。
func (d *Driver) checkCargoLocked(direction string) error {
	if !d.profile.CargoPresent {
		return nil
	}
	if direction == DirectionUnload && d.feedback.CargoPresent {
		return fmt.Errorf("%s: 货位已有货，拒绝放货", ErrSlotOccupied)
	}
	if direction == DirectionLoad && !d.feedback.CargoPresent {
		return fmt.Errorf("%s: 货位无货，拒绝取货", ErrSlotEmpty)
	}
	return nil
}

// checkCargoAfterTransferLocked 在提交交接口前核对货位状态与方向一致：
// 放货后应有货、取货后应无货；矛盾时隔离且不提交交接。
func (d *Driver) checkCargoAfterTransferLocked() error {
	if !d.profile.CargoPresent {
		return nil
	}
	want := d.direction == DirectionUnload
	if d.feedback.CargoPresent == want {
		return nil
	}
	d.isolateLocked(FaultCargoContradiction, d.now())
	if want {
		return fmt.Errorf("%s: 放货后货位仍无货", ErrCargoContradiction)
	}
	return fmt.Errorf("%s: 取货后货位仍有货", ErrCargoContradiction)
}

// checkEchoLocked 判断握手回显是否与本次会话一致：允许 0（尚未回显/已清零）
// 与上一阶段值的滞后窗口，其它取值一律视为矛盾（含未下发却回显 2/4）。
func (d *Driver) checkEchoLocked() string {
	if !d.hasFeedback {
		return ""
	}
	if !d.feedback.EchoValid {
		return FaultEchoContradiction
	}
	switch d.feedback.Command {
	case CommandClear, d.expectedEcho, d.previousEcho:
		return ""
	}
	return FaultEchoContradiction
}

// refreshLocked 读取一次输送线反馈并更新新鲜度；读取或解析失败标记状态失效。
func (d *Driver) refreshLocked(now time.Time) error {
	words, err := d.plc.ReadHolding(d.block.Start, d.block.Words)
	if err != nil {
		d.freshness.Invalidate()
		return err
	}
	fb, err := DecodeFeedback(words, d.profile)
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

// applyLocked 普通动作写入守卫：地址必须在当前通道块白名单内、握手值合法，
// 守卫拒绝时不产生任何物理写（P-27/P-38）。
func (d *Driver) applyLocked(write modbus.RegisterWrite, now time.Time) error {
	if err := d.block.CheckCommandWrite(write.Address, write.Values); err != nil {
		d.rejected++
		return err
	}
	return d.dispatchLocked(write, now)
}

// applyResetLocked 维护复位写入守卫：只允许维护路径生成的两字形态，
// 普通动作不能借复位写 0x0000。
func (d *Driver) applyResetLocked(write modbus.RegisterWrite, now time.Time) error {
	expected, err := modbus.ResetWrite(modbus.ClassDrumline, d.opts.Channel)
	if err != nil {
		d.rejected++
		return err
	}
	if write.Address != expected.Address || len(write.Values) != 1 ||
		write.Values[0] != expected.Values[0] {
		d.rejected++
		return fmt.Errorf("%w: 输送线复位 %v", modbus.ErrWriteValue, write.Values)
	}
	return d.dispatchLocked(write, now)
}

// dispatchLocked 按配置功能码外发写入并计数。
func (d *Driver) dispatchLocked(write modbus.RegisterWrite, now time.Time) error {
	var err error
	if len(write.Values) == 1 && !d.opts.WriteFC16 {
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

// Observe 返回输送线现场观测：阶段、故障码、持有会话与完成计数。
func (d *Driver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	obs := Observation{
		Phase: d.phase, Completed: d.completed,
		LastActivity: d.lastActivity, Holder: d.holder,
		LoadID: d.loadID, StationPoint: d.stationPointID,
		Faults: append([]string(nil), d.faults...),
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
		// 快照只投影一个故障码；取最近一次判定，避免旧超时掩盖当前矛盾。
		obs.Fault = obs.Faults[len(obs.Faults)-1]
	}
	return obs
}

// Session 返回工位会话快照（阶段、持有、货物、回显与零写证据）。
func (d *Driver) Session() SessionInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	info := SessionInfo{
		Phase: d.phase, Holder: d.holder, HandoverID: d.handoverID,
		LoadID: d.loadID, StationPointID: d.stationPointID, Direction: d.direction,
		ProfileID: d.profile.ID, Channel: d.opts.Channel, BlockStart: d.block.Start,
		ExpectedEcho: d.expectedEcho, Feedback: d.feedback, HasFeedback: d.hasFeedback,
		PermissionArmed: d.permissionArmed, Faults: append([]string(nil), d.faults...),
		Writes: d.writes, RejectedWrites: d.rejected, Completed: d.completed,
	}
	return info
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

// Phase 返回当前交接阶段。
func (d *Driver) Phase() Phase {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.phase
}

// Holder 返回当前工位持有车辆（空串表示无占用）。
func (d *Driver) Holder() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holder
}

// LoadID 返回当前会话货物 ID（空串表示无会话）。
func (d *Driver) LoadID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.loadID
}

// WriteCount 返回已发出的物理写入次数。
func (d *Driver) WriteCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.writes
}

// RejectedWrites 返回被白名单/形态/阶段守卫拒绝的写入次数（零物理写证据）。
func (d *Driver) RejectedWrites() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rejected
}

// LastFeedback 返回最近一次解析成功的输送线反馈。
func (d *Driver) LastFeedback() (Feedback, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.feedback, d.hasFeedback
}

// now 返回注入时钟的当前时间。
func (d *Driver) now() time.Time { return d.opts.Clock() }

// actionSignature 生成动作签名：动作类型 + 业务参数，用于同 commandId 改参拒绝。
func actionSignature(action *rcsv1.DeviceAction) string {
	keys := []string{
		"handoverId", "loadId", "stationPointId", "direction", "vehicleId",
		"tailClear", "transferSucceeded", "maintenanceAuthorizationId",
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(action.GetActionType())
	for _, key := range keys {
		b.WriteString("|")
		b.WriteString(key)
		b.WriteString("=")
		b.WriteString(paramText(action, key))
	}
	return b.String()
}

// paramText 读取 Struct 参数的文本形式（字符串/布尔/数值），缺省为空串。
func paramText(action *rcsv1.DeviceAction, key string) string {
	params := action.GetParameters()
	if params == nil {
		return ""
	}
	value := params.GetFields()[key]
	if value == nil {
		return ""
	}
	switch v := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		return v.StringValue
	case *structpb.Value_BoolValue:
		if v.BoolValue {
			return "true"
		}
		return "false"
	case *structpb.Value_NumberValue:
		return fmt.Sprintf("%v", v.NumberValue)
	}
	return ""
}

// paramBool 读取布尔参数：接受 bool 或字符串 "true"；缺省为 false。
func paramBool(action *rcsv1.DeviceAction, key string) bool {
	return strings.EqualFold(paramText(action, key), "true")
}
