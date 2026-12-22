package conveyor

import (
	"fmt"
	"sync"
	"time"

	"rcs.local/runtime/internal/periph/modbus"
)

// Transport 是输送线驱动依赖的寄存器读写边界：只暴露 FC03 读保持寄存器、
// FC06 写单字与 FC16 写多字（24WCS §3.1）。现场由 modbus 传输层实现，
// 测试与联调用 SimulatedPLC。本包不直接开 socket，也不感知 MBAP/PDU。
type Transport interface {
	ReadHolding(address, quantity uint16) ([]uint16, error)
	WriteSingle(address, value uint16) error
	WriteMultiple(address uint16, values []uint16) error
}

// WriteRecord 是一次物理写入证据（地址、值、功能码与时间），用于零写
// 断言与部分写对账。
type WriteRecord struct {
	Address  uint16
	Values   []uint16
	Function uint8
	At       time.Time
}

// SimulatedPLC 是本包内的内存回环 PLC（联调/测试用）：保存寄存器、记录全部
// 写入，并可选按握手命令自动推进允许进入与到位位，用于构造"AMR 已回执但
// 现场未到位"等场景。关闭 autoArrive 后信号只能由 SetRegisters/SetRegisterBits
// 人工推进。
//
// 自动推进只模拟基础协议能观测到的因果关系：写下申请后 PLC 置 allowedEnter，
// 写下清零后撤销 allowedEnter；到位位仅作为扩展 profile 的物理反馈，默认
// profile 不解读，因此不会被误当成"已到位"。
type SimulatedPLC struct {
	mu         sync.Mutex
	regs       map[uint16]uint16
	writes     []WriteRecord
	readErr    error
	autoArrive bool
	now        func() time.Time
}

// NewSimulatedPLC 构造默认自动推进的回环 PLC。
func NewSimulatedPLC() *SimulatedPLC {
	return &SimulatedPLC{
		regs:       make(map[uint16]uint16),
		autoArrive: true,
		now:        time.Now,
	}
}

// SetAutoArrive 控制写入手握命令后是否自动推进允许进入/到位信号。
func (p *SimulatedPLC) SetAutoArrive(on bool) {
	p.mu.Lock()
	p.autoArrive = on
	p.mu.Unlock()
}

// SetReadError 注入通信失败（读写都返回该错误），用于通道失联场景；nil 恢复。
func (p *SimulatedPLC) SetReadError(err error) {
	p.mu.Lock()
	p.readErr = err
	p.mu.Unlock()
}

// SetRegisters 从 address 起写入若干寄存器（测试构造状态位）。
func (p *SimulatedPLC) SetRegisters(address uint16, values ...uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, v := range values {
		p.regs[address+uint16(i)] = v
	}
}

// SetRegisterBits 对 address 置位/清位（bits 为 1 的位按 set 处理）。
func (p *SimulatedPLC) SetRegisterBits(address, bits uint16, set bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if set {
		p.regs[address] |= bits
		return
	}
	p.regs[address] &^= bits
}

// Register 返回寄存器当前值（未配置为 0）。
func (p *SimulatedPLC) Register(address uint16) uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.regs[address]
}

// Writes 返回写入记录副本（按时间顺序）。
func (p *SimulatedPLC) Writes() []WriteRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]WriteRecord, len(p.writes))
	copy(out, p.writes)
	return out
}

// WriteCount 返回已受理的物理写入次数（白名单拒绝不计入）。
func (p *SimulatedPLC) WriteCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.writes)
}

// ReadHolding 读保持寄存器（FC03）。
func (p *SimulatedPLC) ReadHolding(address, quantity uint16) ([]uint16, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readErr != nil {
		return nil, p.readErr
	}
	if quantity == 0 || quantity > modbus.MaxReadRegisters {
		return nil, fmt.Errorf("%w: 读取 %d 字", modbus.ErrQuantityRange, quantity)
	}
	if int(address)+int(quantity) > 0x10000 {
		return nil, fmt.Errorf("%w: 0x%04X+%d", modbus.ErrAddressRange, address, quantity)
	}
	out := make([]uint16, quantity)
	for i := range out {
		out[i] = p.regs[address+uint16(i)]
	}
	return out, nil
}

// WriteSingle 写单个保持寄存器（FC06）。
func (p *SimulatedPLC) WriteSingle(address, value uint16) error {
	return p.write(address, []uint16{value}, modbus.FCWriteSingleRegister)
}

// WriteMultiple 写多个保持寄存器（FC16）。
func (p *SimulatedPLC) WriteMultiple(address uint16, values []uint16) error {
	return p.write(address, values, modbus.FCWriteMultipleRegisters)
}

// write 记录写入并保存寄存器值；autoArrive 开启时按握手值推进信号。
func (p *SimulatedPLC) write(address uint16, values []uint16, function uint8) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readErr != nil {
		return p.readErr
	}
	if len(values) == 0 {
		return fmt.Errorf("%w: 空写入", modbus.ErrWriteShape)
	}
	p.writes = append(p.writes, WriteRecord{
		Address: address, Values: append([]uint16(nil), values...),
		Function: function, At: p.now(),
	})
	for i, v := range values {
		p.regs[address+uint16(i)] = v
	}
	if p.autoArrive {
		p.autoAdvanceLocked(address, values)
	}
	return nil
}

// autoAdvanceLocked 模拟现场 PLC 的握手因果关系：申请后置允许进入，清零后撤销。
func (p *SimulatedPLC) autoAdvanceLocked(address uint16, values []uint16) {
	if len(values) != 1 {
		return
	}
	for channel := MinChannel; channel <= MaxChannel; channel++ {
		block, err := Block(channel)
		if err != nil || address != block.Start+1 {
			continue
		}
		switch values[0] {
		case CommandRequestPickup, CommandRequestDropoff:
			p.regs[block.Start] |= StatusBitAllowedEnter
		case CommandClear:
			p.regs[block.Start] &^= StatusBitAllowedEnter
		}
		return
	}
}
