package gate

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/modbus"
)

// 门动作（08契约 §4 门动作表）：通行、开门、关门、常开、常闭与维护复位。
// 动作名只扩展 gate 命名空间，kind 仍为 gate，不改 modbus 与 proto 生成物。
const (
	// ActionRequestPassage 请求通行：开门并把通道持有给申请车辆。
	ActionRequestPassage = "gate.request_passage"
	// ActionOpen 开门。
	ActionOpen = "gate.open"
	// ActionClose 关门。
	ActionClose = "gate.close"
	// ActionHoldOpen 常开：开到位后保持开命令，不自动关门。
	ActionHoldOpen = "gate.hold_open"
	// ActionHoldClose 常闭：关门并保持常闭，拒绝开门直到再次开门/关门解除。
	ActionHoldClose = "gate.hold_close"
	// ActionReset 单门维护复位（仅核心维护授权）。
	ActionReset = "gate.reset"
)

// SchemaID 返回动作的参数 Schema ID；未登记动作返回空串。
func SchemaID(action string) string {
	switch action {
	case ActionRequestPassage:
		return "rcs.gate.request_passage.v1"
	case ActionOpen:
		return "rcs.gate.open.v1"
	case ActionClose:
		return "rcs.gate.close.v1"
	case ActionHoldOpen:
		return "rcs.gate.hold_open.v1"
	case ActionHoldClose:
		return "rcs.gate.hold_close.v1"
	case ActionReset:
		return "rcs.gate.reset.v1"
	}
	return ""
}

// ActionTypes 返回门支持的动作（稳定顺序，首项保持既有通行动作）。
func ActionTypes() []string {
	return []string{
		ActionRequestPassage, ActionOpen, ActionClose,
		ActionHoldOpen, ActionHoldClose, ActionReset,
	}
}

// Phase 是 24WCS §5.2 的门通行阶段。
type Phase string

// 门通行阶段。
const (
	// PhaseAvailable 门可用（已关闭或空闲，无占用）。
	PhaseAvailable Phase = "AVAILABLE"
	// PhaseOpening 已写开门命令，等待新鲜开到位。
	PhaseOpening Phase = "OPENING"
	// PhasePassable 开到位且关到位为 false、无故障。
	PhasePassable Phase = "PASSABLE"
	// PhaseOccupied 通行会话持有通道（车辆通过中）。
	PhaseOccupied Phase = "OCCUPIED"
	// PhaseClosing 已写关门命令，等待关到位。
	PhaseClosing Phase = "CLOSING"
	// PhaseClearing 关到位后按 profile 清零并等待读回。
	PhaseClearing Phase = "CLEARING"
	// PhaseUnknown 超时、故障、矛盾或失联，禁止据旧信号放行。
	PhaseUnknown Phase = "UNKNOWN"
)

// Mode 是门运行模式：自动、常开、常闭。
type Mode string

// 门运行模式。
const (
	// ModeAutomatic 自动模式：按通行/关门动作开关门。
	ModeAutomatic Mode = "AUTO"
	// ModeHoldOpen 常开：保持开命令与开到位。
	ModeHoldOpen Mode = "HOLD_OPEN"
	// ModeHoldClose 常闭：保持关闭并拒绝开门。
	ModeHoldClose Mode = "HOLD_CLOSE"
)

// Observation 是门驱动的现场观测（归一化 DeviceSnapshot 的数据源）。
type Observation struct {
	State        string // IDLE / BUSY / FAULTED
	Phase        Phase
	Mode         Mode
	Fault        string
	Faults       []string
	Completed    int64
	LastActivity time.Time
	Holder       string
}

// Options 是门驱动参数。
type Options struct {
	// Channel 为 0（RemoteIO）或 1–10（PLC 门通道）。
	Channel int
	// OpenTimeout 是开门命令等待开到位的物理超时。
	OpenTimeout time.Duration
	// CloseTimeout 是关门命令等待关到位的物理超时。
	CloseTimeout time.Duration
	// ClearTimeout 是关到位后清零读回超时。
	ClearTimeout time.Duration
	// StateValidity 是反馈有效期，超期不得推进命令。
	StateValidity time.Duration
	// WriteFC16 为 true 时单字命令也用 FC16 写（现场兼容开关，默认 FC06）。
	WriteFC16 bool
	// ClearAfterClose 为 true 时关到位后写 0 并读回（清零时机按 profile）。
	ClearAfterClose bool
	// Clock 注入时钟（测试用），缺省 time.Now。
	Clock func() time.Time
}

// DefaultOptions 返回门驱动默认参数：通道 1、开门/关门 10s、清零 3s、
// 状态有效期 3s、关到位后清零、FC06 写单字。
func DefaultOptions(channel int) Options {
	return Options{
		Channel:         channel,
		OpenTimeout:     10 * time.Second,
		CloseTimeout:    10 * time.Second,
		ClearTimeout:    3 * time.Second,
		StateValidity:   3 * time.Second,
		ClearAfterClose: true,
		Clock:           time.Now,
	}
}

// commandState 是一条门命令的执行记录。
type commandState struct {
	id         string
	action     string
	state      rcsv1.ExecutionState
	waitClosed bool
	holdOpen   bool
	holdClose  bool
	startedAt  time.Time
	deadline   time.Time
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

// Driver 是电动门现场驱动：寄存器映射 + 通行阶段机 + 写入白名单守卫。
// 设备语义全部留在本包，Transport 只提供 FC03/FC06/FC16 读写边界。
type Driver struct {
	mu     sync.Mutex
	opts   Options
	plc    Transport
	remote bool
	block  modbus.Block

	phase  Phase
	mode   Mode
	holder string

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

// NewDriver 构造门驱动：channel 0 走 RemoteIO，1–10 走 PLC 门块。
func NewDriver(opts Options, plc Transport) (*Driver, error) {
	if plc == nil {
		return nil, fmt.Errorf("gate: 缺少 Transport")
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.OpenTimeout <= 0 {
		opts.OpenTimeout = 10 * time.Second
	}
	if opts.CloseTimeout <= 0 {
		opts.CloseTimeout = 10 * time.Second
	}
	if opts.ClearTimeout <= 0 {
		opts.ClearTimeout = 3 * time.Second
	}
	if opts.StateValidity <= 0 {
		opts.StateValidity = 3 * time.Second
	}
	driver := &Driver{
		opts:     opts,
		plc:      plc,
		phase:    PhaseAvailable,
		mode:     ModeAutomatic,
		commands: make(map[string]*commandState),
	}
	if opts.Channel == RemoteIOChannel {
		driver.remote = true
		return driver, nil
	}
	block, err := GateBlock(opts.Channel)
	if err != nil {
		return nil, err
	}
	driver.block = block
	return driver, nil
}

// Kind 返回设施类型。
func (d *Driver) Kind() string { return "gate" }

// Channel 返回通道号。
func (d *Driver) Channel() int { return d.opts.Channel }

// Capabilities 返回门动作能力矩阵。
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

// Send 下发门动作：同 commandId 幂等，同 ID 改参拒绝；物理写入前先读新鲜反馈，
// 白名单/形态守卫不通过时零写。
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
			return fmt.Errorf("%s: commandId %s 已用于 %s", ErrDuplicateCommand, commandID, existing.action)
		}
		return nil
	}
	now := d.now()
	switch actionType {
	case ActionRequestPassage:
		return d.openLocked(commandID, actionType, paramString(action, "vehicleId"), false, now)
	case ActionOpen:
		return d.openLocked(commandID, actionType, "", false, now)
	case ActionHoldOpen:
		return d.openLocked(commandID, actionType, "", true, now)
	case ActionClose:
		channelClear := paramBool(action, "channelClear")
		waitClosed := paramBoolDefault(action, "waitClosed", true)
		return d.closeLocked(commandID, actionType, channelClear, waitClosed, false, now)
	case ActionHoldClose:
		return d.closeLocked(commandID, actionType, paramBool(action, "channelClear"), true, true, now)
	case ActionReset:
		return d.resetLocked(commandID, action, now)
	}
	return fmt.Errorf("%s: %s", ErrUnknownAction, actionType)
}

// openLocked 执行开门/常开/请求通行。
func (d *Driver) openLocked(commandID, actionType, vehicle string, hold bool, now time.Time) error {
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if d.mode == ModeHoldClose {
		return fmt.Errorf("%s: 常闭模式拒绝开门", ErrHoldClosed)
	}
	if d.holder != "" && d.holder != vehicle {
		return fmt.Errorf("%s: 通道由 %s 持有", ErrHeldBySession, d.holder)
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
	cmd := &commandState{
		id: commandID, action: actionType, waitClosed: false,
		holdOpen: hold, startedAt: now,
	}
	if d.feedback.Passable() {
		// 已在开到位：不重复物理写，直接以新鲜反馈完成。
		cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.commands[commandID] = cmd
		d.completed++
		d.phase = PhasePassable
		if vehicle != "" {
			d.holder = vehicle
			d.phase = PhaseOccupied
		}
		if hold {
			d.mode = ModeHoldOpen
		}
		d.lastActivity = now
		return nil
	}
	write, err := d.openWriteLocked()
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_RUNNING
	cmd.deadline = now.Add(d.opts.OpenTimeout)
	d.current = cmd
	d.commands[commandID] = cmd
	d.phase = PhaseOpening
	if vehicle != "" {
		d.holder = vehicle
	}
	return nil
}

// closeLocked 执行关门/常闭：必须带通道清空证据，关到位后按 profile 清零读回。
func (d *Driver) closeLocked(commandID, actionType string, channelClear, waitClosed, holdClose bool, now time.Time) error {
	if !channelClear {
		return fmt.Errorf("%s: 缺少通道清空证据", ErrChannelNotClear)
	}
	if d.injectedFault != "" {
		return fmt.Errorf("%s: %s", ErrFaulted, d.injectedFault)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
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
	cmd := &commandState{
		id: commandID, action: actionType, waitClosed: waitClosed,
		holdClose: holdClose, startedAt: now,
	}
	if d.feedback.Closed() {
		cmd.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		d.commands[commandID] = cmd
		d.completed++
		d.holder = ""
		d.phase = PhaseAvailable
		if holdClose {
			d.mode = ModeHoldClose
		} else {
			d.mode = ModeAutomatic
		}
		d.lastActivity = now
		return nil
	}
	write, err := d.closeWriteLocked()
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyLocked(write, now); err != nil {
		return fmt.Errorf("%s: %w", ErrWriteFailed, err)
	}
	cmd.state = rcsv1.ExecutionState_EXECUTION_RUNNING
	cmd.deadline = now.Add(d.opts.CloseTimeout)
	d.current = cmd
	d.commands[commandID] = cmd
	// 通道清空证据已由核心给出，但持有会话保持到关到位+清零确认，失败时仍受保护。
	d.phase = PhaseClosing
	return nil
}

// resetLocked 执行单门维护复位：仅通道清空且无未决命令时写复位值/清输出，
// 写后立即读回状态；读回失败按结果未知上报，不得假定复位成功。
func (d *Driver) resetLocked(commandID string, action *rcsv1.DeviceAction, now time.Time) error {
	if paramString(action, "maintenanceAuthorizationId") == "" {
		return fmt.Errorf("%s: 缺少维护授权", ErrMaintenanceRequired)
	}
	if d.hasActiveLocked() {
		return fmt.Errorf("%s: %s 执行中", ErrBusy, d.current.id)
	}
	if d.holder != "" {
		return fmt.Errorf("%s: 通道由 %s 持有", ErrChannelNotClear, d.holder)
	}
	write, err := d.resetWriteLocked()
	if err != nil {
		d.rejected++
		return fmt.Errorf("%s: %w", ErrWriteRejected, err)
	}
	if err := d.applyResetLocked(write, now); err != nil {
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
	d.mode = ModeAutomatic
	d.phase = PhaseAvailable
	d.faults = nil
	d.injectedFault = ""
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
		if d.hasActiveLocked() && now.Sub(d.lastReadAt) > d.opts.StateValidity {
			d.failCurrent(FaultFeedbackStale, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
		}
		return
	}
	switch d.phase {
	case PhaseOpening:
		d.pollOpening(now)
	case PhaseClosing:
		d.pollClosing(now)
	case PhaseClearing:
		d.pollClearing(now)
	case PhasePassable, PhaseOccupied:
		d.pollPassable(now)
	case PhaseAvailable, PhaseUnknown:
		d.pollIdle(now)
	}
}

// pollOpening 处理开门阶段：开到位则成功；故障/矛盾隔离；超时转 Unknown。
func (d *Driver) pollOpening(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.failCurrent(codes[0], rcsv1.ExecutionState_EXECUTION_FAILED, now)
		return
	}
	if d.feedback.Passable() {
		holdOpen := d.current != nil && d.current.holdOpen
		holdClose := d.current != nil && d.current.holdClose
		d.succeedCurrent(now)
		d.phase = PhasePassable
		if d.holder != "" {
			d.phase = PhaseOccupied
		}
		if holdOpen {
			d.mode = ModeHoldOpen
		}
		if holdClose {
			d.mode = ModeHoldClose
		}
		return
	}
	if d.current != nil && now.After(d.current.deadline) {
		d.failCurrent(FaultOpenTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollClosing 处理关门阶段：关到位后进入清零；故障/矛盾隔离；超时转 Unknown。
func (d *Driver) pollClosing(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.failCurrent(codes[0], rcsv1.ExecutionState_EXECUTION_FAILED, now)
		return
	}
	if d.feedback.Closed() {
		if !d.opts.ClearAfterClose {
			holdClose := d.current != nil && d.current.holdClose
			d.succeedCurrent(now)
			d.holder = ""
			d.phase = PhaseAvailable
			if holdClose {
				d.mode = ModeHoldClose
			} else {
				d.mode = ModeAutomatic
			}
			return
		}
		write, err := d.clearWriteLocked()
		if err != nil {
			d.failCurrent(ErrWriteRejected, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
			return
		}
		d.phase = PhaseClearing
		if d.current != nil {
			d.current.deadline = now.Add(d.opts.ClearTimeout)
		}
		if err := d.applyLocked(write, now); err != nil {
			d.failCurrent(ErrWriteFailed, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
		}
		return
	}
	if d.current != nil && now.After(d.current.deadline) {
		d.failCurrent(FaultCloseTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollClearing 处理清零读回：命令字回到 0 且保持关到位才认定关门阶段完成。
func (d *Driver) pollClearing(now time.Time) {
	if d.feedback.Command == CommandClear && d.feedback.Closed() {
		holdClose := d.current != nil && d.current.holdClose
		d.succeedCurrent(now)
		d.holder = ""
		d.phase = PhaseAvailable
		if holdClose {
			d.mode = ModeHoldClose
		} else {
			d.mode = ModeAutomatic
		}
		return
	}
	if d.current != nil && now.After(d.current.deadline) {
		d.failCurrent(FaultClearTimeout, rcsv1.ExecutionState_EXECUTION_UNKNOWN, now)
	}
}

// pollPassable 保持可通行条件：故障/矛盾/开到位丢失即隔离，禁止据旧信号放行。
func (d *Driver) pollPassable(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.setFaults(codes...)
		d.phase = PhaseUnknown
		return
	}
	if d.mode == ModeHoldOpen || d.holder != "" {
		if !d.feedback.OpenLimit || d.feedback.CloseLimit {
			d.setFaults(FaultFeedbackLost)
			d.phase = PhaseUnknown
		}
		return
	}
	if d.feedback.Closed() {
		d.phase = PhaseAvailable
	}
}

// pollIdle 刷新空闲/未知状态：故障告警保持 Unknown，恢复健康且无占用才回 Available。
func (d *Driver) pollIdle(now time.Time) {
	if codes := d.feedback.FaultCodes(); len(codes) > 0 {
		d.setFaults(codes...)
		d.phase = PhaseUnknown
		return
	}
	if d.phase == PhaseUnknown && d.holder == "" && !d.hasActiveLocked() {
		d.faults = nil
		d.phase = PhaseAvailable
	}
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

// failCurrent 将当前命令置失败或未知，并进入 Unknown 保护态（不自动释放占用）。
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

// hasActiveLocked 判断是否有未决命令（调用方持锁时可为 nil 安全）。
func (d *Driver) hasActiveLocked() bool {
	return d.current != nil && !d.current.terminal()
}

// refreshLocked 读取一次门反馈并更新新鲜度；读取或解析失败标记状态失效。
func (d *Driver) refreshLocked(now time.Time) error {
	var (
		fb  Feedback
		err error
	)
	if d.remote {
		var status, output []uint16
		status, err = d.plc.ReadHolding(modbus.RemoteIOStatusStart, modbus.RemoteIOWords)
		if err != nil {
			d.freshness.Invalidate()
			return err
		}
		output, err = d.plc.ReadHolding(modbus.RemoteIOOutputStart, modbus.RemoteIOWords)
		if err != nil {
			d.freshness.Invalidate()
			return err
		}
		fb, err = DecodeRemoteIO(status, output)
	} else {
		var words []uint16
		words, err = d.plc.ReadHolding(d.block.Start, d.block.Words)
		if err == nil {
			fb, err = DecodeGate(words)
		}
	}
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

// openWriteLocked 返回当前通道的开门写入。
func (d *Driver) openWriteLocked() (modbus.RegisterWrite, error) {
	if d.remote {
		return RemoteIOOpenWrite()
	}
	return OpenWrite(d.opts.Channel)
}

// closeWriteLocked 返回当前通道的关门写入。
func (d *Driver) closeWriteLocked() (modbus.RegisterWrite, error) {
	if d.remote {
		return RemoteIOCloseWrite()
	}
	return CloseWrite(d.opts.Channel)
}

// clearWriteLocked 返回当前通道的清零写入。
func (d *Driver) clearWriteLocked() (modbus.RegisterWrite, error) {
	if d.remote {
		return RemoteIOClearWrite()
	}
	return ClearWrite(d.opts.Channel)
}

// resetWriteLocked 返回维护复位写入：PLC 门 0x0000=0x0200+n，RemoteIO [0,0]。
func (d *Driver) resetWriteLocked() (modbus.RegisterWrite, error) {
	if d.remote {
		return RemoteIOClearWrite()
	}
	return ResetWrite(d.opts.Channel)
}

// applyLocked 普通动作写入守卫：地址必须在当前门块白名单内、命令值合法，
// 守卫拒绝时不产生任何物理写（P-21/P-38）。
func (d *Driver) applyLocked(write modbus.RegisterWrite, now time.Time) error {
	guard := d.block
	if d.remote {
		guard = RemoteIOOutputBlock()
	}
	if err := guard.CheckCommandWrite(write.Address, write.Values); err != nil {
		d.rejected++
		return err
	}
	return d.dispatchLocked(write, now)
}

// applyResetLocked 维护复位写入守卫：只允许维护路径生成的两类精确形态，
// 普通动作不能借复位写 0x0000 或任意地址。
func (d *Driver) applyResetLocked(write modbus.RegisterWrite, now time.Time) error {
	if d.remote {
		if write.Address != modbus.RemoteIOOutputStart || len(write.Values) != 2 ||
			write.Values[0] != 0 || write.Values[1] != 0 {
			d.rejected++
			return fmt.Errorf("%w: RemoteIO 复位 %v", modbus.ErrWriteValue, write.Values)
		}
	} else {
		expected, err := modbus.ResetWrite(modbus.ClassGate, d.opts.Channel)
		if err != nil {
			d.rejected++
			return err
		}
		if write.Address != expected.Address || len(write.Values) != 1 ||
			write.Values[0] != expected.Values[0] {
			d.rejected++
			return fmt.Errorf("%w: 门复位 %v", modbus.ErrWriteValue, write.Values)
		}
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

// Observe 返回门现场观测：阶段、模式、故障码、持有会话与完成计数。
func (d *Driver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	obs := Observation{
		Phase: d.phase, Mode: d.mode, Completed: d.completed,
		LastActivity: d.lastActivity, Holder: d.holder,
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
		// 快照只投影一个故障码；取最近一次判定，避免旧超时掩盖当前矛盾/故障位。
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

// Phase 返回当前通行阶段。
func (d *Driver) Phase() Phase {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.phase
}

// Mode 返回当前运行模式。
func (d *Driver) Mode() Mode {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mode
}

// Holder 返回当前通道持有车辆（空串表示无占用）。
func (d *Driver) Holder() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holder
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

// LastFeedback 返回最近一次解析成功的门反馈。
func (d *Driver) LastFeedback() (Feedback, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.feedback, d.hasFeedback
}

// now 返回注入时钟的当前时间。
func (d *Driver) now() time.Time { return d.opts.Clock() }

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
	return paramBoolDefault(action, key, false)
}

// paramBoolDefault 读取布尔参数并给定缺省值。
func paramBoolDefault(action *rcsv1.DeviceAction, key string, def bool) bool {
	params := action.GetParameters()
	if params == nil {
		return def
	}
	value := params.GetFields()[key]
	if value == nil {
		return def
	}
	switch v := value.GetKind().(type) {
	case *structpb.Value_BoolValue:
		return v.BoolValue
	case *structpb.Value_StringValue:
		return strings.EqualFold(v.StringValue, "true")
	case *structpb.Value_NumberValue:
		return v.NumberValue != 0
	}
	return def
}
