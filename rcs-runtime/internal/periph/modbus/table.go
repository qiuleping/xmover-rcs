package modbus

import (
	"fmt"
	"sort"
)

// Class 是 PLC 上的设备类别，对应 24WCS §3.1 的五类地址块。
type Class string

// 设备类别。
const (
	// ClassElevator 机器人电梯：通道 1–5，每通道 5 字。
	ClassElevator Class = "elevator"
	// ClassGate 电动门：通道 1–10，每通道 2 字。
	ClassGate Class = "gate"
	// ClassDrumline 输送线/滚筒线：通道 1–15，每通道 2 字。
	ClassDrumline Class = "drumline"
	// ClassCargoLift 货物提升机：通道 1–4，每通道 5 字。
	ClassCargoLift Class = "cargoLift"
	// ClassRemoteIO 门 RemoteIO：仅通道 0，状态与输出各 2 字。
	ClassRemoteIO Class = "remoteIO"
)

// RemoteIO（通道 0）固定地址（24WCS §3.1）。
const (
	// RemoteIOStatusStart 是开/关到位状态读地址。
	RemoteIOStatusStart uint16 = 0x3000
	// RemoteIOOutputStart 是开/关输出读写地址（两字同时写固定 FC16）。
	RemoteIOOutputStart uint16 = 0x3008
	// RemoteIOWords 是 RemoteIO 每组的字数。
	RemoteIOWords uint16 = 2
)

// 命令字取值（24WCS §5.1/§6.1/§7.1）：0 为清零，其余位按设备 profile 解释。
const (
	// CmdClear 清控制/握手命令。
	CmdClear uint16 = 0x00
	// CmdBit0 门开 / 申请取货 / 前门开。
	CmdBit0 uint16 = 0x01
	// CmdBit1 门关 / 进入中 / 前门关。
	CmdBit1 uint16 = 0x02
	// CmdBit2 已离开 / 后门开。
	CmdBit2 uint16 = 0x04
	// CmdBit3 申请放货 / 后门关。
	CmdBit3 uint16 = 0x08
)

// layout 是设备类别的地址块布局，参数逐项来自 24WCS §3.1。
type layout struct {
	first     int    // 有效通道下界
	last      int    // 有效通道上界
	start     uint16 // 通道 1（RemoteIO 为通道 0）的块起始地址
	words     uint16 // 每通道字数
	step      uint16 // 相邻通道地址步长
	resetBase uint16 // 单通道复位值基址（写入寄存器 0x0000）
}

// layouts 是五类设备的地址块定义；未登记的类别直接拒绝（P-01）。
var layouts = map[Class]layout{
	ClassElevator:  {first: 1, last: 5, start: 0x01, words: 5, step: 5, resetBase: 0x0100},
	ClassGate:      {first: 1, last: 10, start: 0x1A, words: 2, step: 2, resetBase: 0x0200},
	ClassDrumline:  {first: 1, last: 15, start: 0x3B, words: 2, step: 2, resetBase: 0x0400},
	ClassCargoLift: {first: 1, last: 4, start: 0x6D, words: 5, step: 5, resetBase: 0x0600},
	ClassRemoteIO:  {first: 0, last: 0, start: RemoteIOStatusStart, words: RemoteIOWords},
}

// Block 是一个已配置设备通道的寄存器块（地址为 0 基原值，不加 40001）。
type Block struct {
	Class   Class
	Channel int
	Start   uint16
	Words   uint16
}

// End 返回块内末字地址（含）。
func (b Block) End() uint16 { return b.Start + b.Words - 1 }

// Contains 判断地址是否落在块内。
func (b Block) Contains(address uint16) bool {
	return address >= b.Start && address <= b.End()
}

// BlockFor 返回通道的读取块：电梯 0x01+5*(n-1)、门 0x1A+2*(n-1)、
// 输送线 0x3B+2*(n-1)、提升机 0x6D+5*(n-1)、RemoteIO 固定 0x3000。
// 通道 -1、0（RemoteIO 除外）或上界+1 一律拒绝，防止配置错误产生越权写。
func BlockFor(class Class, channel int) (Block, error) {
	lay, ok := layouts[class]
	if !ok {
		return Block{}, fmt.Errorf("%w: %q", ErrUnknownClass, class)
	}
	if channel < lay.first || channel > lay.last {
		return Block{}, fmt.Errorf("%w: %s 通道 %d 不在 %d–%d",
			ErrUnknownChannel, class, channel, lay.first, lay.last)
	}
	start := lay.start + lay.step*uint16(channel-lay.first)
	return Block{Class: class, Channel: channel, Start: start, Words: lay.words}, nil
}

// RemoteIOOutput 返回 RemoteIO 输出块 0x3008,2（开门/关门/清零用 FC16 两字写）。
func RemoteIOOutput() Block {
	return Block{Class: ClassRemoteIO, Channel: 0, Start: RemoteIOOutputStart, Words: RemoteIOWords}
}

// RegisterWrite 是一次单通道写入（FC06 或 FC16 单字）。
type RegisterWrite struct {
	Address uint16
	Values  []uint16
}

// ResetWrite 返回维护复位写入：普通设备写寄存器 0x0000 的值为 0x0100+n、
// 0x0200+n、0x0400+n、0x0600+n；RemoteIO 复位为清输出 [0,0]（物理复位能力待现场确认）。
// 该动作仅限授权维护，普通设备动作不得使用（P-21/P-38）。
func ResetWrite(class Class, channel int) (RegisterWrite, error) {
	lay, ok := layouts[class]
	if !ok {
		return RegisterWrite{}, fmt.Errorf("%w: %q", ErrUnknownClass, class)
	}
	if channel < lay.first || channel > lay.last {
		return RegisterWrite{}, fmt.Errorf("%w: %s 通道 %d 不在 %d–%d",
			ErrUnknownChannel, class, channel, lay.first, lay.last)
	}
	if class == ClassRemoteIO {
		return RegisterWrite{Address: RemoteIOOutputStart, Values: []uint16{CmdClear, CmdClear}}, nil
	}
	return RegisterWrite{Address: 0x0000, Values: []uint16{lay.resetBase + uint16(channel)}}, nil
}

// 命令字允许取值：电梯门/输送线/提升机为 0/1/2/4/8，电动门为 0/1/2。
var (
	bitCommandValues = map[uint16]bool{CmdClear: true, CmdBit0: true, CmdBit1: true,
		CmdBit2: true, CmdBit3: true}
	gateCommandValues = map[uint16]bool{CmdClear: true, CmdBit0: true, CmdBit1: true}
)

// CheckCommandWrite 校验一次普通设备动作写入：只允许当前 profile 白名单寄存器、
// 单字命令值（RemoteIO 两字除外），并拒绝全局复位字与只读观测字（B+1 当前层）。
func (b Block) CheckCommandWrite(address uint16, values []uint16) error {
	if address == 0x0000 {
		return fmt.Errorf("%w: 地址 0x0000，值 %v", ErrGlobalReset, values)
	}
	if !b.Contains(address) {
		return fmt.Errorf("%w: 0x%04X 不在 %s 通道 %d 块 0x%04X–0x%04X",
			ErrWriteNotAllowed, address, b.Class, b.Channel, b.Start, b.End())
	}
	if len(values) == 0 {
		return fmt.Errorf("%w: 空写入", ErrWriteShape)
	}
	offset := address - b.Start
	switch b.Class {
	case ClassElevator:
		// B+3 门命令、B+4 目标层；B+1 为当前层只读，B+2 保留诊断字不可写。
		if offset != 3 && offset != 4 {
			return fmt.Errorf("%w: 电梯块偏移 +%d 非命令寄存器", ErrWriteNotAllowed, offset)
		}
		if len(values) != 1 {
			return fmt.Errorf("%w: 电梯写 %d 字", ErrWriteShape, len(values))
		}
		if offset == 3 && !bitCommandValues[values[0]] {
			return fmt.Errorf("%w: 电梯门命令 0x%02X", ErrWriteValue, values[0])
		}
	case ClassGate:
		if offset != 1 {
			return fmt.Errorf("%w: 电动门块偏移 +%d 非命令寄存器", ErrWriteNotAllowed, offset)
		}
		if len(values) != 1 || !gateCommandValues[values[0]] {
			return fmt.Errorf("%w: 电动门命令 %v", ErrWriteValue, values)
		}
	case ClassDrumline:
		if offset != 1 {
			return fmt.Errorf("%w: 输送线块偏移 +%d 非握手寄存器", ErrWriteNotAllowed, offset)
		}
		if len(values) != 1 || !bitCommandValues[values[0]] {
			return fmt.Errorf("%w: 输送线握手 %v", ErrWriteValue, values)
		}
	case ClassCargoLift:
		// B+2 握手、B+3 目标层、B+4 入口层；B+1 当前层只读。
		if offset != 2 && offset != 3 && offset != 4 {
			return fmt.Errorf("%w: 提升机块偏移 +%d 非命令寄存器", ErrWriteNotAllowed, offset)
		}
		if len(values) != 1 {
			return fmt.Errorf("%w: 提升机写 %d 字", ErrWriteShape, len(values))
		}
		if offset == 2 && !bitCommandValues[values[0]] {
			return fmt.Errorf("%w: 提升机握手 0x%02X", ErrWriteValue, values[0])
		}
	case ClassRemoteIO:
		// 输出两字同时写固定 FC16：开门 [1,0]、关门 [0,1]、清零 [0,0]（§5.1）。
		if address != RemoteIOOutputStart {
			return fmt.Errorf("%w: RemoteIO 写地址 0x%04X 非输出区", ErrWriteNotAllowed, address)
		}
		if len(values) != 2 {
			return fmt.Errorf("%w: RemoteIO 需要两字", ErrWriteShape)
		}
		if err := checkRemoteIOOutput(values); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: %q", ErrUnknownClass, b.Class)
	}
	return nil
}

// checkRemoteIOOutput 校验 RemoteIO 输出组合，禁止同时开门与关门。
func checkRemoteIOOutput(values []uint16) error {
	openOK := values[0] == 1 && values[1] == 0
	closeOK := values[0] == 0 && values[1] == 1
	clearOK := values[0] == 0 && values[1] == 0
	if !openOK && !closeOK && !clearOK {
		return fmt.Errorf("%w: RemoteIO 输出 %v", ErrWriteValue, values)
	}
	return nil
}

// Span 是一次 FC03 读取的地址区间及其覆盖的设备类别。默认口径下一次读取只覆盖同一
// 类别，Classes 仅作记录；开启跨类别合并或存在包含型重复配置时才会出现多个类别。
type Span struct {
	Start   uint16
	Words   uint16
	Classes []Class
}

// End 返回区间末字地址（含）。
func (s Span) End() uint16 { return s.Start + s.Words - 1 }

// PlanOptions 读取合并策略。
type PlanOptions struct {
	// MergeAcrossClasses 允许把地址无缝相邻但类别不同的块合并为一次读取。
	// 默认关闭：默认口径要求一次读取只覆盖同一设备类别，便于采集层按类别归属状态；
	// 跨类别合并留作后续可选开关。
	MergeAcrossClasses bool
}

// PlanReads 按默认口径生成读取计划：只有同类别且地址无缝相邻的块才合并，单次不超过
// 125 字；有间隙必须拆读，防止读到未配置地址；部分重叠视为配置错误。
func PlanReads(blocks []Block) ([]Span, error) {
	return PlanReadsWithOptions(blocks, PlanOptions{})
}

// PlanReadsWithOptions 按给定合并策略生成读取计划（24WCS §3.2）。
func PlanReadsWithOptions(blocks []Block, opts PlanOptions) ([]Span, error) {
	if len(blocks) == 0 {
		return nil, fmt.Errorf("%w: 未配置设备块", ErrNoBlocks)
	}
	sorted := append([]Block(nil), blocks...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Start == sorted[j].Start {
			return sorted[i].Words < sorted[j].Words
		}
		return sorted[i].Start < sorted[j].Start
	})
	spans := make([]Span, 0, len(sorted))
	for _, b := range sorted {
		if b.Words == 0 {
			return nil, fmt.Errorf("%w: %s 通道 %d 字数为 0", ErrQuantityRange, b.Class, b.Channel)
		}
		if int(b.Start)+int(b.Words) > 0x10000 {
			return nil, fmt.Errorf("%w: %s 通道 %d 块 0x%04X+%d",
				ErrAddressRange, b.Class, b.Channel, b.Start, b.Words)
		}
		if len(spans) == 0 {
			spans = append(spans, Span{Start: b.Start, Words: b.Words, Classes: []Class{b.Class}})
			continue
		}
		last := &spans[len(spans)-1]
		switch lastEnd := last.End(); {
		case b.Start <= lastEnd:
			// 已覆盖：完全包含则只补记类别，部分重叠无法安全合并。
			if b.End() > lastEnd {
				return nil, fmt.Errorf("%w: 0x%04X–0x%04X 与 0x%04X–0x%04X",
					ErrBlockOverlap, b.Start, b.End(), last.Start, lastEnd)
			}
			last.Classes = appendClass(last.Classes, b.Class)
		case b.Start == lastEnd+1 && int(last.Words)+int(b.Words) <= MaxReadRegisters &&
			(opts.MergeAcrossClasses || last.Classes[0] == b.Class):
			last.Words += b.Words
			last.Classes = appendClass(last.Classes, b.Class)
		default:
			spans = append(spans, Span{Start: b.Start, Words: b.Words, Classes: []Class{b.Class}})
		}
	}
	return spans, nil
}

// appendClass 追加设备类别并去重。
func appendClass(classes []Class, class Class) []Class {
	for _, existing := range classes {
		if existing == class {
			return classes
		}
	}
	return append(classes, class)
}
