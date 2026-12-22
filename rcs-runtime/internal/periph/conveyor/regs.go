// Package conveyor 是 D12-P6 输送线（滚筒线）驱动：把 24WCS §7 冻结的输送线
// PLC 握手语义映射为线反馈、写入与交接阶段机。设备语义只在本包内，modbus 包
// 只认地址、功能码、字与字节，不感知"输送线"。
package conveyor

import (
	"fmt"

	"rcs.local/runtime/internal/periph/modbus"
)

// 输送线寄存器映射（24WCS §7.1、D12 §5.2）：通道 1–15 每通道 2 字，
// B 为状态字、B+1 为握手命令字；块起点 0x3B+2*(n-1)（0x3B–0x57），
// 单通道复位写寄存器 0x0000=0x0400+n。地址均为 0 基原值，不加 40001。
const (
	// MinChannel 是输送线通道下界。
	MinChannel = 1
	// MaxChannel 是输送线通道上界。
	MaxChannel = 15
)

// 状态字 B 的位（24WCS §7.1）。
// 0x01 与 0x02 由基础协议冻结；0x04/0x08/0x10 是"按现场配置联合物料传感器
// 或设备侧补充能力"的扩展位，只有 profile 显式声明后才参与判定，默认不可观测。
const (
	// StatusBitFault 是设备故障 fault（冻结）。
	StatusBitFault uint16 = 0x01
	// StatusBitAllowedEnter 是允许进入 allowedEnter（冻结）。
	StatusBitAllowedEnter uint16 = 0x02
	// StatusBitInPosition 是到位反馈（现场扩展位）。
	StatusBitInPosition uint16 = 0x04
	// StatusBitJam 是堵塞反馈（现场扩展位）。
	StatusBitJam uint16 = 0x08
	// StatusBitCargoPresent 是货位有货检测（现场扩展位）。
	StatusBitCargoPresent uint16 = 0x10
)

// 握手命令字 B+1 的取值（24WCS §7.1）：AGV 视角的方向由取值表达，
// 即"正转/反转"不是独立寄存器，而是取货/放货两个方向位。
const (
	// CommandClear 清握手命令，同时表示停止申请。
	CommandClear uint16 = modbus.CmdClear
	// CommandRequestPickup 申请取货（AGV 从输送线取货，方向正转）。
	CommandRequestPickup uint16 = modbus.CmdBit0
	// CommandEntering AGV 正在进入/已进入。
	CommandEntering uint16 = modbus.CmdBit1
	// CommandLeaved AGV 已离开（退出回显）。
	CommandLeaved uint16 = modbus.CmdBit2
	// CommandRequestDropoff 申请放货（AGV 向输送线放货，方向反转）。
	CommandRequestDropoff uint16 = modbus.CmdBit3
	// CommandStopMove 是 WCS 底层停止位；普通 profile 不写（modbus 白名单
	// 只允许 0/1/2/4/8），仅保留在状态解析里识别，不能当作设备急停。
	CommandStopMove uint16 = 0x10
)

// 交接方向（24WCS §7.2）：内部语义按 AGV 视角确定，
// LOAD=AGV 取货→0x01，UNLOAD=AGV 放货→0x08。
const (
	// DirectionLoad AGV 从输送线取货。
	DirectionLoad = "LOAD"
	// DirectionUnload AGV 向输送线放货。
	DirectionUnload = "UNLOAD"
)

// 现场 profile 标识。基础 profile 只认冻结位；扩展 profile 需现场签收后启用。
const (
	// ProfileLegacy 是 24WCS §7.1 基础协议：到位/堵塞/货位有货均不可观测。
	ProfileLegacy = "conveyor.legacyPlc.v1"
	// ProfileExtended 是现场补充物料传感器后的扩展协议（需现场签收）。
	ProfileExtended = "conveyor.extendedPlc.v1"
)

// Profile 是输送线现场 profile。
// 24WCS §7.1 的基础协议只冻结故障、允许进入与四个握手回显位；到位、堵塞、
// 货位有货属于"按现场配置联合物料传感器或设备侧补充能力"，未签收前一律
// 不可观测，不得据设备回显虚构货物状态（P-42 现场签收项）。
type Profile struct {
	// ID 是 profile 标识，写入执行证据。
	ID string
	// InPosition 声明状态字 0x04 为到位反馈。
	InPosition bool
	// Jam 声明状态字 0x08 为堵塞反馈。
	Jam bool
	// CargoPresent 声明状态字 0x10 为货位有货检测。
	CargoPresent bool
	// ClearOnRelease 为 true 时释放动作写 0 并读回；false 表示清零时机由
	// 设备自身握手周期或维护复位承担，释放只读回校验（清零时机按 profile）。
	ClearOnRelease bool
}

// DefaultProfile 返回基础 profile：扩展位全部不可观测，释放时清零。
func DefaultProfile() Profile {
	return Profile{ID: ProfileLegacy, ClearOnRelease: true}
}

// ExtendedProfile 返回现场扩展 profile：到位/堵塞/货位有货可观测，释放时清零。
// 该 profile 只在现场签收物料传感器接线与极性后启用（P-42）。
func ExtendedProfile() Profile {
	return Profile{
		ID: ProfileExtended, InPosition: true, Jam: true, CargoPresent: true,
		ClearOnRelease: true,
	}
}

// withDefaults 补齐未设置的 profile 字段：空 ID 视为基础 profile。
func (p Profile) withDefaults() Profile {
	if p.ID == "" {
		p.ID = ProfileLegacy
	}
	return p
}

// Validate 校验 profile：基础 profile 不允许只启用部分扩展位——扩展位必须
// 由现场签收整体启用，避免"到位可观测但货位不可观测"这类半套配置被误读。
func (p Profile) Validate() error {
	p = p.withDefaults()
	if !p.InPosition && !p.Jam && !p.CargoPresent {
		return nil
	}
	if !p.InPosition || !p.Jam || !p.CargoPresent {
		return fmt.Errorf("conveyor: profile %s 的扩展位必须整体启用（到位/堵塞/货位有货）", p.ID)
	}
	return nil
}

// 输送线故障码：反馈位、超时与失联分别可定位，供快照告警与对账使用。
const (
	// FaultBit 是状态字故障位（B bit0）。
	FaultBit = "CONVEYOR_FAULT_BIT"
	// FaultJam 是堵塞反馈（堵塞时禁止驶入，已运行则隔离）。
	FaultJam = "CONVEYOR_JAM"
	// FaultEchoContradiction 是握手回显与本次下发不一致（含旧握手仍高）。
	FaultEchoContradiction = "CONVEYOR_ECHO_CONTRADICTION"
	// FaultCargoContradiction 是货位有货状态与交接方向矛盾。
	FaultCargoContradiction = "CONVEYOR_CARGO_CONTRADICTION"
	// FaultPermissionTimeout 是申请已写但允许进入未返回。
	FaultPermissionTimeout = "CONVEYOR_PERMISSION_TIMEOUT"
	// FaultEnterTimeout 是进入命令等待回显超时。
	FaultEnterTimeout = "CONVEYOR_ENTER_TIMEOUT"
	// FaultTransferTimeout 是交接运行阶段超时。
	FaultTransferTimeout = "CONVEYOR_TRANSFER_TIMEOUT"
	// FaultArriveTimeout 是退出命令等待到位/退出回显超时。
	FaultArriveTimeout = "CONVEYOR_ARRIVE_TIMEOUT"
	// FaultClearTimeout 是释放清零读回超时。
	FaultClearTimeout = "CONVEYOR_CLEAR_TIMEOUT"
	// FaultFeedbackStale 是反馈超过状态有效期，不能推进命令。
	FaultFeedbackStale = "CONVEYOR_FEEDBACK_STALE"
	// FaultFeedbackInvalid 是读取或解析失败，状态不可信。
	FaultFeedbackInvalid = "CONVEYOR_FEEDBACK_INVALID"
	// FaultResetUnknown 是复位已写但读回失败，结果未知。
	FaultResetUnknown = "CONVEYOR_RESET_UNKNOWN"
)

// 动作拒绝码（适配器最终以 FailedPrecondition 返回）。
const (
	// ErrBusy 表示通道已有未决命令或申请已受理待驶入。
	ErrBusy = "CONVEYOR_BUSY"
	// ErrStationHeld 表示工位由其它车辆持有，拒绝第三方请求。
	ErrStationHeld = "CONVEYOR_STATION_HELD"
	// ErrStationOccupied 表示工位占用未清，拒绝维护复位。
	ErrStationOccupied = "CONVEYOR_STATION_OCCUPIED"
	// ErrPermissionPending 表示允许进入未返回或旧许可仍高，拒绝驶入。
	ErrPermissionPending = "CONVEYOR_PERMISSION_PENDING"
	// ErrPhaseNotReady 表示阶段不允许该动作（越阶）。
	ErrPhaseNotReady = "CONVEYOR_PHASE_NOT_READY"
	// ErrInvalidDirection 表示方向不是 LOAD/UNLOAD。
	ErrInvalidDirection = "CONVEYOR_INVALID_DIRECTION"
	// ErrSlotOccupied 表示货位已有货，拒绝放货。
	ErrSlotOccupied = "CONVEYOR_SLOT_OCCUPIED"
	// ErrSlotEmpty 表示货位无货，拒绝取货。
	ErrSlotEmpty = "CONVEYOR_SLOT_EMPTY"
	// ErrLoadMismatch 表示货物/交接号与工位持有不一致。
	ErrLoadMismatch = "CONVEYOR_LOAD_MISMATCH"
	// ErrTransferUnconfirmed 表示车端交接未成功，拒绝提交交接。
	ErrTransferUnconfirmed = "CONVEYOR_TRANSFER_UNCONFIRMED"
	// ErrCargoContradiction 表示货位有货状态与交接方向矛盾，拒绝提交交接。
	ErrCargoContradiction = "CONVEYOR_CARGO_CONTRADICTION"
	// ErrTailNotClear 表示没有车尾清空证据，拒绝退出或释放。
	ErrTailNotClear = "CONVEYOR_TAIL_NOT_CLEAR"
	// ErrHandshakeNotCleared 表示释放时握手未清零，设备仍需复位。
	ErrHandshakeNotCleared = "CONVEYOR_HANDSHAKE_NOT_CLEARED"
	// ErrStopNotAllowed 表示已驶入后不允许直接停止，必须走退出/释放。
	ErrStopNotAllowed = "CONVEYOR_STOP_NOT_ALLOWED"
	// ErrFeedbackFault 表示故障位/堵塞/回显矛盾，拒绝动作。
	ErrFeedbackFault = "CONVEYOR_FEEDBACK_FAULT"
	// ErrFeedbackInvalid 表示读取失败，拒绝动作。
	ErrFeedbackInvalid = "CONVEYOR_FEEDBACK_INVALID"
	// ErrFeedbackStale 表示反馈超期，拒绝动作。
	ErrFeedbackStale = "CONVEYOR_FEEDBACK_STALE"
	// ErrWriteRejected 表示写入被白名单或形态守卫拒绝。
	ErrWriteRejected = "CONVEYOR_WRITE_REJECTED"
	// ErrWriteFailed 表示物理写入失败（可能已有副作用）。
	ErrWriteFailed = "CONVEYOR_WRITE_FAILED"
	// ErrResetUnknown 表示复位写后读回失败。
	ErrResetUnknown = "CONVEYOR_RESET_UNKNOWN"
	// ErrMaintenanceRequired 表示复位缺少维护授权参数。
	ErrMaintenanceRequired = "CONVEYOR_MAINTENANCE_REQUIRED"
	// ErrDuplicateCommand 表示同 commandId 改参重发。
	ErrDuplicateCommand = "CONVEYOR_DUPLICATE_COMMAND"
	// ErrUnknownAction 表示动作不在输送线包能力内。
	ErrUnknownAction = "CONVEYOR_UNKNOWN_ACTION"
	// ErrFaulted 表示驱动被注入故障，拒绝新动作。
	ErrFaulted = "CONVEYOR_FAULTED"
	// ErrInvalidRequest 表示缺少 commandId/必填参数等请求形态错误。
	ErrInvalidRequest = "CONVEYOR_INVALID_REQUEST"
)

// Feedback 是输送线反馈：状态字 B 与握手命令字 B+1。
// 扩展位是否参与判定由 profile 决定，未声明时对应字段恒为 false，
// 并与 CargoObservable 一起上报，避免把"不可观测"读成"无货"。
type Feedback struct {
	Status uint16
	// Command 是握手命令字回显；EchoValid 为 false 表示回显值非法。
	Command      uint16
	EchoValid    bool
	Fault        bool
	AllowedEnter bool
	InPosition   bool
	Jam          bool
	CargoPresent bool
	// CargoObservable 表示本 profile 是否声明货位有货检测。
	CargoObservable bool
	// StopMoveCommand 表示回显中出现 WCS 停止位（只读识别，不代表急停）。
	StopMoveCommand bool
}

// DecodeFeedback 解析通道状态块两字（B 状态、B+1 握手命令）。
// 回显值只接受 0/1/2/4/8 五个已冻结取值，其它组合标记 EchoValid=false，
// 由驱动按回显矛盾隔离（不得据未知回显推进阶段）。
func DecodeFeedback(words []uint16, profile Profile) (Feedback, error) {
	if len(words) != 2 {
		return Feedback{}, fmt.Errorf("conveyor: 状态块需要 2 字，实际 %d", len(words))
	}
	profile = profile.withDefaults()
	status, command := words[0], words[1]
	fb := Feedback{
		Status:          status,
		Command:         command,
		Fault:           status&StatusBitFault != 0,
		AllowedEnter:    status&StatusBitAllowedEnter != 0,
		InPosition:      profile.InPosition && status&StatusBitInPosition != 0,
		Jam:             profile.Jam && status&StatusBitJam != 0,
		CargoPresent:    profile.CargoPresent && status&StatusBitCargoPresent != 0,
		CargoObservable: profile.CargoPresent,
		StopMoveCommand: command&CommandStopMove != 0,
	}
	switch command {
	case CommandClear, CommandRequestPickup, CommandEntering, CommandLeaved, CommandRequestDropoff:
		fb.EchoValid = true
	}
	return fb, nil
}

// FaultCodes 返回当前反馈对应的故障码：故障位优先，其次堵塞。
// 回显矛盾由驱动按阶段单独判定，不在此处产生。
func (f Feedback) FaultCodes() []string {
	var codes []string
	if f.Fault {
		codes = append(codes, FaultBit)
	}
	if f.Jam {
		codes = append(codes, FaultJam)
	}
	return codes
}

// Healthy 表示反馈可用于推进命令：无故障位、无堵塞、回显合法。
func (f Feedback) Healthy() bool { return !f.Fault && !f.Jam && f.EchoValid }

// Echo 判断握手命令字回显是否等于 value。
func (f Feedback) Echo(value uint16) bool { return f.Command == value }

// Block 返回输送线通道 1–15 的寄存器块（B 起 2 字）。
func Block(channel int) (modbus.Block, error) {
	if channel < MinChannel || channel > MaxChannel {
		return modbus.Block{}, fmt.Errorf("conveyor: 通道 %d 不在 %d–%d",
			channel, MinChannel, MaxChannel)
	}
	return modbus.BlockFor(modbus.ClassDrumline, channel)
}

// RequestWrite 返回方向申请写入：LOAD 写 B+1=0x01、UNLOAD 写 B+1=0x08。
func RequestWrite(channel int, direction string) (modbus.RegisterWrite, error) {
	switch direction {
	case DirectionLoad:
		return commandWrite(channel, CommandRequestPickup)
	case DirectionUnload:
		return commandWrite(channel, CommandRequestDropoff)
	}
	return modbus.RegisterWrite{}, fmt.Errorf("%s: 方向 %q（LOAD/UNLOAD）", ErrInvalidDirection, direction)
}

// EnterWrite 返回进入写入：B+1=0x02（启动，允许驶入的物理动作）。
func EnterWrite(channel int) (modbus.RegisterWrite, error) {
	return commandWrite(channel, CommandEntering)
}

// LeaveWrite 返回退出写入：B+1=0x04（车尾清空后确认离开）。
func LeaveWrite(channel int) (modbus.RegisterWrite, error) {
	return commandWrite(channel, CommandLeaved)
}

// ClearWrite 返回清零写入：B+1=0x00（清握手/停止申请）。
func ClearWrite(channel int) (modbus.RegisterWrite, error) {
	return commandWrite(channel, CommandClear)
}

// commandWrite 校验通道并按握手值生成单字写入；写入形态交给
// modbus.CheckCommandWrite 复核（防越权地址与非法握手值）。
func commandWrite(channel int, value uint16) (modbus.RegisterWrite, error) {
	block, err := Block(channel)
	if err != nil {
		return modbus.RegisterWrite{}, err
	}
	write := modbus.RegisterWrite{Address: block.Start + 1, Values: []uint16{value}}
	if err := block.CheckCommandWrite(write.Address, write.Values); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return write, nil
}

// ResetWrite 返回单通道维护复位写入：通道 1–15 写 0x0000=0x0400+n
// （通道 1 → 0x0401、通道 15 → 0x040F）。
// 该写入只允许维护路径使用，普通动作不得调用（P-27/P-38）。
func ResetWrite(channel int) (modbus.RegisterWrite, error) {
	if _, err := Block(channel); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return modbus.ResetWrite(modbus.ClassDrumline, channel)
}

// ReadBlocks 返回通道的默认读取块：状态 B..B+1 一次 2 字。
func ReadBlocks(channel int) ([]modbus.Block, error) {
	block, err := Block(channel)
	if err != nil {
		return nil, err
	}
	return []modbus.Block{block}, nil
}

// PlanReads 按默认口径生成读取计划：只合并同类别且无缝相邻的块，单次不超过
// 125 字，不跨未配置地址（24WCS §3.2 / D12 §5.2）。
func PlanReads(blocks []modbus.Block) ([]modbus.Span, error) {
	return modbus.PlanReads(blocks)
}
