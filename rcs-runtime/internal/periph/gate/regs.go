// Package gate 是 D12-P4 电动门驱动：把 24WCS §5 冻结的门 PLC / RemoteIO
// 寄存器语义映射为门反馈、写入与通行阶段机。设备语义只在本包内，modbus 包
// 只认地址、功能码、字与字节，不感知"门"。
package gate

import (
	"fmt"

	"rcs.local/runtime/internal/periph/modbus"
)

// 门寄存器映射（24WCS §5.1）：通道 1–10 每通道 2 字，B 为状态字、B+1 为命令字；
// 通道 0 为 RemoteIO，状态 0x3000,2、输出 0x3008,2。地址均为 0 基原值。

// 门有效通道（24WCS §3.1/§5.1）。
const (
	// RemoteIOChannel 是 RemoteIO 固定通道号。
	RemoteIOChannel = 0
	// MinChannel 是 PLC 门通道下界。
	MinChannel = 1
	// MaxChannel 是 PLC 门通道上界。
	MaxChannel = 10
)

// 状态字 B 的位（24WCS §5.1）。
const (
	// StatusBitFault 是故障位 Status=error。
	StatusBitFault uint16 = 0x01
	// StatusBitOpenLimit 是开到位（OpenStatus）。
	StatusBitOpenLimit uint16 = 0x04
	// StatusBitCloseLimit 是关到位（CloseStatus）。
	StatusBitCloseLimit uint16 = 0x08
)

// 命令字 B+1 的取值（24WCS §5.1）：1 开门、2 关门、0 清控制命令。
const (
	// CommandClear 清控制命令。
	CommandClear uint16 = modbus.CmdClear
	// CommandOpen 开门命令。
	CommandOpen uint16 = modbus.CmdBit0
	// CommandClose 关门命令。
	CommandClose uint16 = modbus.CmdBit1
)

// 门故障码：反馈位、超时与失联分别可定位，供快照告警与对账使用。
const (
	// FaultBit 是 PLC 状态字故障位（B bit0）。
	FaultBit = "GATE_FAULT_BIT"
	// FaultLimitContradiction 是开/关限位同时为 1 的矛盾反馈。
	FaultLimitContradiction = "GATE_LIMIT_CONTRADICTION"
	// FaultOpenTimeout 是开门命令等待开到位超时。
	FaultOpenTimeout = "GATE_OPEN_TIMEOUT"
	// FaultCloseTimeout 是关门命令等待关到位超时。
	FaultCloseTimeout = "GATE_CLOSE_TIMEOUT"
	// FaultClearTimeout 是关到位后清零读回超时。
	FaultClearTimeout = "GATE_CLEAR_TIMEOUT"
	// FaultFeedbackStale 是反馈超过状态有效期，不能推进命令。
	FaultFeedbackStale = "GATE_FEEDBACK_STALE"
	// FaultFeedbackInvalid 是读取或解析失败，状态不可信。
	FaultFeedbackInvalid = "GATE_FEEDBACK_INVALID"
	// FaultFeedbackLost 是持有/常开期间开到位信号丢失。
	FaultFeedbackLost = "GATE_FEEDBACK_LOST"
	// FaultResetUnknown 是复位已写但读回失败，结果未知。
	FaultResetUnknown = "GATE_RESET_UNKNOWN"
	// FaultRemoteIONotObservable 标记 RemoteIO 没有 PLC 故障位，故障能力不可观测。
	FaultRemoteIONotObservable = "GATE_FAULT_NOT_OBSERVABLE"
)

// 动作拒绝码（适配器最终以 FailedPrecondition 返回）。
const (
	// ErrBusy 表示设备已有未决命令。
	ErrBusy = "GATE_BUSY"
	// ErrHeldBySession 表示通道由原会话持有，拒绝第二辆车。
	ErrHeldBySession = "GATE_HELD_BY_SESSION"
	// ErrChannelNotClear 表示没有通道清空证据，拒绝关门或复位。
	ErrChannelNotClear = "GATE_CHANNEL_NOT_CLEAR"
	// ErrHoldClosed 表示常闭模式下拒绝开门。
	ErrHoldClosed = "GATE_HOLD_CLOSE_ACTIVE"
	// ErrFeedbackFault 表示故障位或限位矛盾，拒绝动作。
	ErrFeedbackFault = "GATE_FEEDBACK_FAULT"
	// ErrFeedbackInvalid 表示读取失败，拒绝动作。
	ErrFeedbackInvalid = "GATE_FEEDBACK_INVALID"
	// ErrFeedbackStale 表示反馈超期，拒绝动作。
	ErrFeedbackStale = "GATE_FEEDBACK_STALE"
	// ErrWriteRejected 表示写入被白名单或形态守卫拒绝。
	ErrWriteRejected = "GATE_WRITE_REJECTED"
	// ErrWriteFailed 表示物理写入失败（可能已有副作用）。
	ErrWriteFailed = "GATE_WRITE_FAILED"
	// ErrResetUnknown 表示复位写后读回失败。
	ErrResetUnknown = "GATE_RESET_UNKNOWN"
	// ErrMaintenanceRequired 表示复位缺少维护授权参数。
	ErrMaintenanceRequired = "GATE_MAINTENANCE_REQUIRED"
	// ErrDuplicateCommand 表示同 commandId 改参重发。
	ErrDuplicateCommand = "GATE_DUPLICATE_COMMAND"
	// ErrUnknownAction 表示动作不在门包能力内。
	ErrUnknownAction = "GATE_UNKNOWN_ACTION"
	// ErrFaulted 表示驱动被注入故障，拒绝新动作。
	ErrFaulted = "GATE_FAULTED"
	// ErrInvalidRequest 表示缺少 commandId 等请求形态错误。
	ErrInvalidRequest = "GATE_INVALID_REQUEST"
)

// Feedback 是门反馈：Gate 通道来自状态字 B 与命令字 B+1，RemoteIO 来自
// 0x3000 状态两字与 0x3008 输出两字。限位与命令回显分别判定，矛盾位单独标记。
type Feedback struct {
	Status          uint16
	Command         uint16
	Fault           bool
	FaultObservable bool
	OpenLimit       bool
	CloseLimit      bool
	OpenCommand     bool
	CloseCommand    bool
	Contradiction   bool
	RemoteIO        bool
	OpenOutput      bool
	CloseOutput     bool
	OutputConflict  bool
}

// DecodeGate 解析通道 1–10 的状态块两字（B 状态、B+1 命令）。
func DecodeGate(words []uint16) (Feedback, error) {
	if len(words) != 2 {
		return Feedback{}, fmt.Errorf("gate: 门状态块需要 2 字，实际 %d", len(words))
	}
	status, command := words[0], words[1]
	fb := Feedback{
		Status:          status,
		Command:         command,
		Fault:           status&StatusBitFault != 0,
		FaultObservable: true,
		OpenLimit:       status&StatusBitOpenLimit != 0,
		CloseLimit:      status&StatusBitCloseLimit != 0,
		OpenCommand:     command == CommandOpen,
		CloseCommand:    command == CommandClose,
	}
	fb.Contradiction = fb.OpenLimit && fb.CloseLimit
	return fb, nil
}

// DecodeRemoteIO 解析 RemoteIO 状态（开到位、关到位）与输出（开输出、关输出）。
// RemoteIO 状态没有 PLC 故障位，FaultObservable 恒为 false（24WCS §5.1）。
func DecodeRemoteIO(status, output []uint16) (Feedback, error) {
	if len(status) != 2 {
		return Feedback{}, fmt.Errorf("gate: RemoteIO 状态需要 2 字，实际 %d", len(status))
	}
	if len(output) != 2 {
		return Feedback{}, fmt.Errorf("gate: RemoteIO 输出需要 2 字，实际 %d", len(output))
	}
	fb := Feedback{
		Status:          status[0] | status[1]<<8,
		FaultObservable: false,
		OpenLimit:       status[0] != 0,
		CloseLimit:      status[1] != 0,
		RemoteIO:        true,
		OpenOutput:      output[0] != 0,
		CloseOutput:     output[1] != 0,
	}
	switch {
	case output[0] != 0 && output[1] == 0:
		fb.Command = CommandOpen
		fb.OpenCommand = true
	case output[0] == 0 && output[1] != 0:
		fb.Command = CommandClose
		fb.CloseCommand = true
	}
	fb.Contradiction = fb.OpenLimit && fb.CloseLimit
	fb.OutputConflict = fb.OpenOutput && fb.CloseOutput
	return fb, nil
}

// Healthy 表示反馈可用于推进命令：无故障位且限位不矛盾。
func (f Feedback) Healthy() bool { return !f.Fault && !f.Contradiction }

// Passable 表示门已开到位、关到位为 false、无故障且限位不矛盾（24WCS §5.2）。
func (f Feedback) Passable() bool {
	return f.Healthy() && f.OpenLimit && !f.CloseLimit
}

// Closed 表示门已关到位、开到位为 false、无故障且限位不矛盾。
func (f Feedback) Closed() bool {
	return f.Healthy() && f.CloseLimit && !f.OpenLimit
}

// FaultCodes 返回当前反馈对应的故障码：故障位优先，其次限位矛盾。
func (f Feedback) FaultCodes() []string {
	var codes []string
	if f.Fault {
		codes = append(codes, FaultBit)
	}
	if f.Contradiction {
		codes = append(codes, FaultLimitContradiction)
	}
	return codes
}

// GateBlock 返回门通道 1–10 的寄存器块（B 起 2 字）；通道 0 请用 RemoteIO。
func GateBlock(channel int) (modbus.Block, error) {
	if channel < MinChannel || channel > MaxChannel {
		return modbus.Block{}, fmt.Errorf("gate: 通道 %d 不在 %d–%d（RemoteIO 用通道 0）",
			channel, MinChannel, MaxChannel)
	}
	return modbus.BlockFor(modbus.ClassGate, channel)
}

// OpenWrite 返回开门写入：通道 1–10 写 B+1=1。
func OpenWrite(channel int) (modbus.RegisterWrite, error) {
	return gateCommandWrite(channel, CommandOpen)
}

// CloseWrite 返回关门写入：通道 1–10 写 B+1=2。
func CloseWrite(channel int) (modbus.RegisterWrite, error) {
	return gateCommandWrite(channel, CommandClose)
}

// ClearWrite 返回清零写入：通道 1–10 写 B+1=0。
func ClearWrite(channel int) (modbus.RegisterWrite, error) {
	return gateCommandWrite(channel, CommandClear)
}

// gateCommandWrite 校验通道并按命令字生成单字写入；写入形态交给 modbus
// CheckCommandWrite 复核（防越权地址与非法命令值）。
func gateCommandWrite(channel int, value uint16) (modbus.RegisterWrite, error) {
	block, err := GateBlock(channel)
	if err != nil {
		return modbus.RegisterWrite{}, err
	}
	address := block.Start + 1
	write := modbus.RegisterWrite{Address: address, Values: []uint16{value}}
	if err := block.CheckCommandWrite(write.Address, write.Values); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return write, nil
}

// ResetWrite 返回单门维护复位写入：通道 1–10 写 0x0000=0x0200+n。
// 该写入只允许维护路径使用，普通动作不得调用（P-21/P-38）。
func ResetWrite(channel int) (modbus.RegisterWrite, error) {
	if _, err := GateBlock(channel); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return modbus.ResetWrite(modbus.ClassGate, channel)
}

// ReadBlocks 返回通道的默认读取块：PLC 门为状态 B..B+1；RemoteIO 为
// 0x3000,2 与 0x3008,2 两块。默认口径不跨类别合并（见 PlanReads）。
func ReadBlocks(channel int) ([]modbus.Block, error) {
	if channel == RemoteIOChannel {
		return []modbus.Block{RemoteIOStatusBlock(), RemoteIOOutputBlock()}, nil
	}
	block, err := GateBlock(channel)
	if err != nil {
		return nil, err
	}
	return []modbus.Block{block}, nil
}

// PlanReads 按默认口径生成读取计划：只合并同类别且无缝相邻的块，单次不超过
// 125 字，不跨未配置地址，也不默认跨类别合并（24WCS §3.2 / D12 §5.1）。
func PlanReads(blocks []modbus.Block) ([]modbus.Span, error) {
	return modbus.PlanReads(blocks)
}
