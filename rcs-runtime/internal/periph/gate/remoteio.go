package gate

import (
	"fmt"
	"sync"
	"time"

	"rcs.local/runtime/internal/periph/modbus"
)

// Transport 是门驱动依赖的寄存器读写边界：只暴露 FC03 读保持寄存器、
// FC06 写单字与 FC16 写多字（24WCS §3.1）。现场由 modbus 传输层实现，
// 测试与联调用 SimulatedPLC。门包不直接开 socket，也不感知 MBAP/PDU。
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

// RemoteIOStatusBlock 返回 RemoteIO 状态块 0x3000,2（开到位、关到位）。
func RemoteIOStatusBlock() modbus.Block {
	return modbus.Block{
		Class: modbus.ClassRemoteIO, Channel: RemoteIOChannel,
		Start: modbus.RemoteIOStatusStart, Words: modbus.RemoteIOWords,
	}
}

// RemoteIOOutputBlock 返回 RemoteIO 输出块 0x3008,2（开输出、关输出）。
func RemoteIOOutputBlock() modbus.Block { return modbus.RemoteIOOutput() }

// RemoteIOOpenWrite 返回 RemoteIO 开门写入：FC16 两字 [1,0]。
func RemoteIOOpenWrite() (modbus.RegisterWrite, error) { return remoteIOWrite(1, 0) }

// RemoteIOCloseWrite 返回 RemoteIO 关门写入：FC16 两字 [0,1]。
func RemoteIOCloseWrite() (modbus.RegisterWrite, error) { return remoteIOWrite(0, 1) }

// RemoteIOClearWrite 返回 RemoteIO 清零写入：FC16 两字 [0,0]。
func RemoteIOClearWrite() (modbus.RegisterWrite, error) { return remoteIOWrite(0, 0) }

// remoteIOWrite 生成并校验 RemoteIO 两字输出写入；开门/关门/清零恰好三种组合。
func remoteIOWrite(open, closeValue uint16) (modbus.RegisterWrite, error) {
	block := RemoteIOOutputBlock()
	write := modbus.RegisterWrite{
		Address: block.Start, Values: []uint16{open, closeValue},
	}
	if err := block.CheckCommandWrite(write.Address, write.Values); err != nil {
		return modbus.RegisterWrite{}, err
	}
	return write, nil
}

// SimulatedPLC 是门包内的内存回环 PLC（联调/测试用）：保存寄存器、记录全部
// 写入，并可选按门命令自动推进限位，用于构造"开回执成功但限位未到"等场景。
// 关闭 autoArrive 后限位只能由 SetRegisters/SetRegisterBits 人工推进。
type SimulatedPLC struct {
	mu         sync.Mutex
	regs       map[uint16]uint16
	writes     []WriteRecord
	readErr    error
	autoArrive bool
	now        func() time.Time
}

// NewSimulatedPLC 构造默认自动到位的回环 PLC。
func NewSimulatedPLC() *SimulatedPLC {
	return &SimulatedPLC{
		regs:       make(map[uint16]uint16),
		autoArrive: true,
		now:        time.Now,
	}
}

// SetAutoArrive 控制写入门命令后是否自动推进对应限位。
func (p *SimulatedPLC) SetAutoArrive(on bool) {
	p.mu.Lock()
	p.autoArrive = on
	p.mu.Unlock()
}

// SetReadError 注入通信失败（读写都返回该错误），用于门区失联场景；nil 恢复。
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

// write 记录写入并保存寄存器值；autoArrive 开启时按门命令推进限位。
func (p *SimulatedPLC) write(address uint16, values []uint16, function uint8) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readErr != nil {
		return p.readErr
	}
	if len(values) == 0 {
		return fmt.Errorf("%w: 空写入", modbus.ErrWriteShape)
	}
	record := WriteRecord{
		Address: address, Values: append([]uint16(nil), values...),
		Function: function, At: p.now(),
	}
	p.writes = append(p.writes, record)
	for i, v := range values {
		p.regs[address+uint16(i)] = v
	}
	if p.autoArrive {
		p.autoArriveLocked(address, values)
	}
	return nil
}

// autoArriveLocked 模拟 PLC 现场行为：写入门命令后推进到位信号。
// RemoteIO 输出两字直接投影到 0x3000 状态（开到位、关到位）。
func (p *SimulatedPLC) autoArriveLocked(address uint16, values []uint16) {
	if address == modbus.RemoteIOOutputStart && len(values) == 2 {
		p.regs[modbus.RemoteIOStatusStart] = values[0]
		p.regs[modbus.RemoteIOStatusStart+1] = values[1]
		return
	}
	if len(values) != 1 {
		return
	}
	for channel := MinChannel; channel <= MaxChannel; channel++ {
		block, err := GateBlock(channel)
		if err != nil || address != block.Start+1 {
			continue
		}
		status := p.regs[block.Start]
		switch values[0] {
		case CommandOpen:
			status |= StatusBitOpenLimit
			status &^= StatusBitCloseLimit
		case CommandClose:
			status |= StatusBitCloseLimit
			status &^= StatusBitOpenLimit
		case CommandClear:
			return
		}
		p.regs[block.Start] = status
		return
	}
}
