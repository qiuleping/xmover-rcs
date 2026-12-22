// Package elevator 是 D12-P5 机器人电梯驱动：把 24WCS §6.1 冻结的电梯 PLC
// 5 字寄存器语义映射为电梯反馈、写入与分步阶段机。设备语义只在本包内，
// modbus 包只认地址、功能码、字与字节，不感知"电梯"。
package elevator

import (
	"fmt"
	"strings"

	"rcs.local/runtime/internal/periph/modbus"
)

// 电梯寄存器映射（24WCS §6.1）：通道 1–5 每通道 5 字，B 为状态字、B+1 为 PLC
// 当前层（只读）、B+2 保留诊断字、B+3 门命令、B+4 目标层。地址均为 0 基原值。

// 电梯有效通道（24WCS §3.1/§6.1）。
const (
	// MinChannel 是电梯通道下界（块起点 0x01）。
	MinChannel = 1
	// MaxChannel 是电梯通道上界（块起点 0x15，块尾 0x19）。
	MaxChannel = 5
)

// 块内偏移（24WCS §6.1）：生产动作只允许写 B+3/B+4，B+1 为只读观测字。
const (
	// OffsetCurrentFloor 是 B+1：PLC 当前楼层，只读观测。
	OffsetCurrentFloor uint16 = 1
	// OffsetReserved 是 B+2：未解析保留字，只作诊断。
	OffsetReserved uint16 = 2
	// OffsetDoorCommand 是 B+3：前开/前关/后开/后关命令与回显。
	OffsetDoorCommand uint16 = 3
	// OffsetTargetFloor 是 B+4：目标楼层。
	OffsetTargetFloor uint16 = 4
)

// 状态字 B 的位（24WCS §6.1）。
const (
	// StatusBitFault 是故障位。
	StatusBitFault uint16 = 0x01
	// StatusBitFrontOpen 是前门开到位。
	StatusBitFrontOpen uint16 = 0x04
	// StatusBitFrontClose 是前门关到位。
	StatusBitFrontClose uint16 = 0x08
	// StatusBitRearOpen 是后门开到位。
	StatusBitRearOpen uint16 = 0x10
	// StatusBitRearClose 是后门关到位。
	StatusBitRearClose uint16 = 0x20
)

// 门命令字 B+3 的取值（24WCS §6.1）：1 前开、2 前关、4 后开、8 后关、0 清命令。
const (
	// DoorCommandClear 清门命令。
	DoorCommandClear uint16 = modbus.CmdClear
	// DoorFrontOpen 前门开。
	DoorFrontOpen uint16 = modbus.CmdBit0
	// DoorFrontClose 前门关。
	DoorFrontClose uint16 = modbus.CmdBit1
	// DoorRearOpen 后门开。
	DoorRearOpen uint16 = modbus.CmdBit2
	// DoorRearClose 后门关。
	DoorRearClose uint16 = modbus.CmdBit3
)

// DoorSide 是电梯门侧（24WCS §6.1：DoorIndex=1 为 FRONT，2 为 REAR）。
type DoorSide string

// 门侧取值。
const (
	// SideFront 前门。
	SideFront DoorSide = "FRONT"
	// SideRear 后门。
	SideRear DoorSide = "REAR"
)

// ParseDoorSide 解析门侧参数：大小写不敏感，其它值明确拒绝（不猜默认侧）。
func ParseDoorSide(value string) (DoorSide, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case string(SideFront):
		return SideFront, nil
	case string(SideRear):
		return SideRear, nil
	}
	return "", fmt.Errorf("%s: 门侧 %q 非法（FRONT/REAR）", ErrInvalidRequest, value)
}

// 电梯故障码：反馈位、矛盾、超时与失联分别可定位，供快照告警与对账使用。
const (
	// FaultBit 是 PLC 状态字故障位（B bit0）。
	FaultBit = "ELEVATOR_FAULT_BIT"
	// FaultDoorContradiction 是同侧开关同时到位或前后门同时开的矛盾反馈。
	FaultDoorContradiction = "ELEVATOR_DOOR_CONTRADICTION"
	// FaultCallTimeout 是呼梯阶段等待源层到达/开门超时。
	FaultCallTimeout = "ELEVATOR_CALL_TIMEOUT"
	// FaultOpenTimeout 是开门命令等待开到位超时。
	FaultOpenTimeout = "ELEVATOR_DOOR_OPEN_TIMEOUT"
	// FaultCloseTimeout 是关门命令等待关到位超时。
	FaultCloseTimeout = "ELEVATOR_DOOR_CLOSE_TIMEOUT"
	// FaultMoveTimeout 是目标层运行等待真实到层超时。
	FaultMoveTimeout = "ELEVATOR_MOVE_TIMEOUT"
	// FaultClearTimeout 是关门后清零读回超时。
	FaultClearTimeout = "ELEVATOR_CLEAR_TIMEOUT"
	// FaultFeedbackStale 是反馈超过状态有效期，不能推进命令。
	FaultFeedbackStale = "ELEVATOR_FEEDBACK_STALE"
	// FaultFeedbackInvalid 是读取或解析失败，状态不可信。
	FaultFeedbackInvalid = "ELEVATOR_FEEDBACK_INVALID"
	// FaultFeedbackLost 是持有轿厢期间开门/到层信号丢失。
	FaultFeedbackLost = "ELEVATOR_FEEDBACK_LOST"
	// FaultDoorsNotSafe 是运行中门不在关门安全位，立即隔离。
	FaultDoorsNotSafe = "ELEVATOR_DOORS_NOT_SAFE"
	// FaultArrivalUnconfirmed 是目标层已回显但当前层未到，不能生成出梯证据。
	FaultArrivalUnconfirmed = "ELEVATOR_ARRIVAL_UNCONFIRMED"
	// FaultExitBlocked 是目标出口/地图/门侧证据不足，停止下阶段授权。
	FaultExitBlocked = "ELEVATOR_EXIT_BLOCKED"
	// FaultQueueExpired 是排队请求超过有效期未获轿厢。
	FaultQueueExpired = "ELEVATOR_QUEUE_EXPIRED"
	// FaultResetUnknown 是复位已写但读回失败，结果未知。
	FaultResetUnknown = "ELEVATOR_RESET_UNKNOWN"
)

// 动作拒绝码（适配器最终以 FailedPrecondition 返回）。
const (
	// ErrBusy 表示已有未决命令。
	ErrBusy = "ELEVATOR_BUSY"
	// ErrHeldByVehicle 表示轿厢由原会话持有，拒绝第二辆车。
	ErrHeldByVehicle = "ELEVATOR_HELD_BY_VEHICLE"
	// ErrDoorNotClear 表示没有门区/车尾清空证据，拒绝关门或释放。
	ErrDoorNotClear = "ELEVATOR_DOOR_NOT_CLEAR"
	// ErrDoorsNotSafe 表示门未关到位，不允许运行或选层。
	ErrDoorsNotSafe = "ELEVATOR_DOORS_NOT_SAFE"
	// ErrDoorNotOpen 表示对应门侧未开到位，不允许进入或出梯。
	ErrDoorNotOpen = "ELEVATOR_DOOR_NOT_OPEN"
	// ErrFeedbackFault 表示故障位或门位矛盾，拒绝动作。
	ErrFeedbackFault = "ELEVATOR_FEEDBACK_FAULT"
	// ErrFeedbackInvalid 表示读取失败，拒绝动作。
	ErrFeedbackInvalid = "ELEVATOR_FEEDBACK_INVALID"
	// ErrFeedbackStale 表示反馈超期，拒绝动作。
	ErrFeedbackStale = "ELEVATOR_FEEDBACK_STALE"
	// ErrFloorInvalid 表示楼层标识未在 profile 标定表内或为 0。
	ErrFloorInvalid = "ELEVATOR_FLOOR_INVALID"
	// ErrExitBlocked 表示出口堵塞/目标地图未准备，停止下阶段授权。
	ErrExitBlocked = "ELEVATOR_EXIT_BLOCKED"
	// ErrSessionMismatch 表示车辆/交接单与当前轿厢会话不一致（旧会话无操作权）。
	ErrSessionMismatch = "ELEVATOR_SESSION_MISMATCH"
	// ErrPhaseInvalid 表示当前阶段不允许该动作。
	ErrPhaseInvalid = "ELEVATOR_PHASE_INVALID"
	// ErrVehicleNotBoarded 表示车辆未确认进入轿厢。
	ErrVehicleNotBoarded = "ELEVATOR_VEHICLE_NOT_BOARDED"
	// ErrWriteRejected 表示写入被白名单或形态守卫拒绝。
	ErrWriteRejected = "ELEVATOR_WRITE_REJECTED"
	// ErrWriteFailed 表示物理写入失败（可能已有副作用）。
	ErrWriteFailed = "ELEVATOR_WRITE_FAILED"
	// ErrResetUnknown 表示复位写后读回失败。
	ErrResetUnknown = "ELEVATOR_RESET_UNKNOWN"
	// ErrMaintenanceRequired 表示复位缺少维护授权参数。
	ErrMaintenanceRequired = "ELEVATOR_MAINTENANCE_REQUIRED"
	// ErrDuplicateCommand 表示同 commandId 改参重发。
	ErrDuplicateCommand = "ELEVATOR_DUPLICATE_COMMAND"
	// ErrUnknownAction 表示动作不在电梯包能力内。
	ErrUnknownAction = "ELEVATOR_UNKNOWN_ACTION"
	// ErrFaulted 表示驱动被注入故障，拒绝新动作。
	ErrFaulted = "ELEVATOR_FAULTED"
	// ErrInvalidRequest 表示缺少 commandId/车辆/交接单等请求形态错误。
	ErrInvalidRequest = "ELEVATOR_INVALID_REQUEST"
	// ErrQueued 表示请求已排队，等待轿厢释放（不产生物理写）。
	ErrQueued = "ELEVATOR_QUEUED"
)

// Feedback 是电梯 5 字反馈：状态位、当前层、保留字、门命令回显与目标层。
// 门位与命令回显分别判定，同侧矛盾与前后门同开单独标记（P-24）。
type Feedback struct {
	Status            uint16
	CurrentFloor      uint16
	Reserved          uint16
	DoorCommand       uint16
	TargetFloor       uint16
	Fault             bool
	FrontOpen         bool
	FrontClose        bool
	RearOpen          bool
	RearClose         bool
	FrontConflict     bool // 前门开关同时到位
	RearConflict      bool // 后门开关同时到位
	DoorConflict      bool // 前后门同时开（车门矛盾）
	TargetEcho        bool // 目标层回显非 0（回显本身不等于到层）
	CommandObservable bool
}

// Decode 解析电梯通道的 5 字状态块（B..B+4）。
func Decode(words []uint16) (Feedback, error) {
	if len(words) != 5 {
		return Feedback{}, fmt.Errorf("elevator: 电梯状态块需要 5 字，实际 %d", len(words))
	}
	status := words[0]
	fb := Feedback{
		Status:            status,
		CurrentFloor:      words[OffsetCurrentFloor],
		Reserved:          words[OffsetReserved],
		DoorCommand:       words[OffsetDoorCommand],
		TargetFloor:       words[OffsetTargetFloor],
		Fault:             status&StatusBitFault != 0,
		FrontOpen:         status&StatusBitFrontOpen != 0,
		FrontClose:        status&StatusBitFrontClose != 0,
		RearOpen:          status&StatusBitRearOpen != 0,
		RearClose:         status&StatusBitRearClose != 0,
		TargetEcho:        words[OffsetTargetFloor] != 0,
		CommandObservable: true,
	}
	fb.FrontConflict = fb.FrontOpen && fb.FrontClose
	fb.RearConflict = fb.RearOpen && fb.RearClose
	fb.DoorConflict = fb.FrontOpen && fb.RearOpen
	return fb, nil
}

// Healthy 表示反馈可用于推进命令：无故障位且门位不矛盾。
func (f Feedback) Healthy() bool {
	return !f.Fault && !f.FrontConflict && !f.RearConflict && !f.DoorConflict
}

// DoorOpenLimit 返回指定门侧是否开到位。
func (f Feedback) DoorOpenLimit(side DoorSide) bool {
	if side == SideRear {
		return f.RearOpen
	}
	return f.FrontOpen
}

// DoorCloseLimit 返回指定门侧是否关到位。
func (f Feedback) DoorCloseLimit(side DoorSide) bool {
	if side == SideRear {
		return f.RearClose
	}
	return f.FrontClose
}

// DoorClosed 表示指定门侧已关到位且不在打开中（关门安全位证据）。
func (f Feedback) DoorClosed(side DoorSide) bool {
	return f.DoorCloseLimit(side) && !f.DoorOpenLimit(side)
}

// DoorsClosed 表示前后门都在关门安全位，才允许运行（P-24）。
func (f Feedback) DoorsClosed() bool {
	return f.DoorClosed(SideFront) && f.DoorClosed(SideRear)
}

// DoorCommandOpen 判断门命令回显是否为指定侧开门。
func (f Feedback) DoorCommandOpen(side DoorSide) bool {
	if side == SideRear {
		return f.DoorCommand == DoorRearOpen
	}
	return f.DoorCommand == DoorFrontOpen
}

// DoorCommandClose 判断门命令回显是否为指定侧关门。
func (f Feedback) DoorCommandClose(side DoorSide) bool {
	if side == SideRear {
		return f.DoorCommand == DoorRearClose
	}
	return f.DoorCommand == DoorFrontClose
}

// AtFloor 返回当前层是否等于给定标定楼层号。
func (f Feedback) AtFloor(floor uint16) bool {
	return floor != 0 && f.CurrentFloor == floor
}

// FaultCodes 返回当前反馈对应的故障码：故障位优先，其次门位矛盾。
func (f Feedback) FaultCodes() []string {
	var codes []string
	if f.Fault {
		codes = append(codes, FaultBit)
	}
	if f.FrontConflict || f.RearConflict || f.DoorConflict {
		codes = append(codes, FaultDoorContradiction)
	}
	return codes
}

// Block 返回电梯通道 1–5 的寄存器块（B 起 5 字，通道 1 为 0x01，通道 5 为 0x15–0x19）。
func Block(channel int) (modbus.Block, error) {
	if channel < MinChannel || channel > MaxChannel {
		return modbus.Block{}, fmt.Errorf("%w: 电梯通道 %d 不在 %d–%d",
			modbus.ErrUnknownChannel, channel, MinChannel, MaxChannel)
	}
	return modbus.BlockFor(modbus.ClassElevator, channel)
}

// DoorWrite 返回门命令写入：B+3=0/1/2/4/8，写入形态交给 modbus
// CheckCommandWrite 复核（防越权地址与非法命令值）。
func DoorWrite(channel int, command uint16) (modbus.RegisterWrite, error) {
	block, err := Block(channel)
	if err != nil {
		return modbus.RegisterWrite{}, err
	}
	switch command {
	case DoorCommandClear, DoorFrontOpen, DoorFrontClose, DoorRearOpen, DoorRearClose:
	default:
		return modbus.RegisterWrite{}, fmt.Errorf("%w: 电梯门命令 0x%02X",
			modbus.ErrWriteValue, command)
	}
	write := modbus.RegisterWrite{
		Address: block.Start + OffsetDoorCommand, Values: []uint16{command},
	}
	if err := block.CheckCommandWrite(write.Address, write.Values); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return write, nil
}

// OpenDoorWrite 返回指定门侧的开门写入：前门 B+3=1、后门 B+3=4。
func OpenDoorWrite(channel int, side DoorSide) (modbus.RegisterWrite, error) {
	if side == SideRear {
		return DoorWrite(channel, DoorRearOpen)
	}
	return DoorWrite(channel, DoorFrontOpen)
}

// CloseDoorWrite 返回指定门侧的关门写入：前门 B+3=2、后门 B+3=8。
func CloseDoorWrite(channel int, side DoorSide) (modbus.RegisterWrite, error) {
	if side == SideRear {
		return DoorWrite(channel, DoorRearClose)
	}
	return DoorWrite(channel, DoorFrontClose)
}

// ClearDoorWrite 返回门命令清零写入：B+3=0。
func ClearDoorWrite(channel int) (modbus.RegisterWrite, error) {
	return DoorWrite(channel, DoorCommandClear)
}

// TargetFloorWrite 返回目标层写入：B+4=floor。0 不在此路径（清目标用
// ClearTargetWrite），非标定楼层号由驱动按 profile 楼层表拒绝。
func TargetFloorWrite(channel int, floor uint16) (modbus.RegisterWrite, error) {
	block, err := Block(channel)
	if err != nil {
		return modbus.RegisterWrite{}, err
	}
	if floor == 0 {
		return modbus.RegisterWrite{}, fmt.Errorf("%w: 目标层 0 请用清目标写入",
			modbus.ErrWriteValue)
	}
	write := modbus.RegisterWrite{
		Address: block.Start + OffsetTargetFloor, Values: []uint16{floor},
	}
	if err := block.CheckCommandWrite(write.Address, write.Values); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return write, nil
}

// ClearTargetWrite 返回清目标层写入：B+4=0。
func ClearTargetWrite(channel int) (modbus.RegisterWrite, error) {
	block, err := Block(channel)
	if err != nil {
		return modbus.RegisterWrite{}, err
	}
	write := modbus.RegisterWrite{
		Address: block.Start + OffsetTargetFloor, Values: []uint16{0},
	}
	if err := block.CheckCommandWrite(write.Address, write.Values); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return write, nil
}

// ResetWrite 返回单梯维护复位写入：0x0000=0x0100+n。该写入只允许维护路径
// 使用，普通动作不得调用（P-21/P-38）。
func ResetWrite(channel int) (modbus.RegisterWrite, error) {
	if _, err := Block(channel); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return modbus.ResetWrite(modbus.ClassElevator, channel)
}

// ReadBlocks 返回电梯通道的默认读取块：B..B+4 一次 5 字读。
func ReadBlocks(channel int) ([]modbus.Block, error) {
	block, err := Block(channel)
	if err != nil {
		return nil, err
	}
	return []modbus.Block{block}, nil
}

// PlanReads 按默认口径生成读取计划：电梯相邻通道块无缝相邻，可合并为一次读取，
// 但不跨设备类别（24WCS §3.2 / D12 §5.1）。
func PlanReads(blocks []modbus.Block) ([]modbus.Span, error) {
	return modbus.PlanReads(blocks)
}
