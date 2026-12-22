package elevator

import (
	"fmt"
	"sync"
	"time"

	"rcs.local/runtime/internal/periph/modbus"
)

// Transport 是电梯驱动依赖的寄存器读写边界：只暴露 FC03 读保持寄存器、
// FC06 写单字与 FC16 写多字（24WCS §3.1）。现场由 modbus 传输层实现，
// 测试与联调用 SimulatedPLC。电梯包不直接开 socket，也不感知 MBAP/PDU。
type Transport interface {
	ReadHolding(address, quantity uint16) ([]uint16, error)
	WriteSingle(address, value uint16) error
	WriteMultiple(address uint16, values []uint16) error
}

// WriteRecord 是一次物理写入证据（地址、值、功能码与时间），用于零写断言
// 与部分写对账。
type WriteRecord struct {
	Address  uint16
	Values   []uint16
	Function uint8
	At       time.Time
}

// SimulatedPLC 是电梯包内的内存回环 PLC（联调/测试用）：保存 5 字寄存器、
// 记录全部写入，并在 autoArrive 开启时按门命令推进门位、按目标层推进当前层。
// 关闭 autoArrive 后可构造"命令已受理但门位/楼层未到"的场景（P-24）。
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

// SetAutoArrive 控制写入命令后是否自动推进门位与当前层。
func (p *SimulatedPLC) SetAutoArrive(on bool) {
	p.mu.Lock()
	p.autoArrive = on
	p.mu.Unlock()
}

// SetReadError 注入通信失败（读写都返回该错误），用于电梯失联场景；nil 恢复。
func (p *SimulatedPLC) SetReadError(err error) {
	p.mu.Lock()
	p.readErr = err
	p.mu.Unlock()
}

// SetRegisters 从 address 起写入若干寄存器（测试构造状态位与楼层）。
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

// write 记录写入并保存寄存器值；autoArrive 开启时按电梯命令推进现场状态。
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
		p.autoArriveLocked(address, values)
	}
	return nil
}

// autoArriveLocked 模拟 PLC 现场行为：门命令推进对应门位，目标层推进当前层。
// 只有前后门都在关门安全位且无故障时才允许移动，避免模拟出"开门运行"。
func (p *SimulatedPLC) autoArriveLocked(address uint16, values []uint16) {
	if len(values) != 1 {
		return
	}
	for channel := MinChannel; channel <= MaxChannel; channel++ {
		block, err := Block(channel)
		if err != nil {
			continue
		}
		if address == block.Start+OffsetDoorCommand {
			p.applyDoorCommand(block.Start, values[0])
			return
		}
		if address == block.Start+OffsetTargetFloor {
			p.applyTargetFloor(block.Start, values[0])
			return
		}
	}
}

// applyDoorCommand 把门命令投影到状态位：开门置开位清关位，关门反之，0 只清命令。
func (p *SimulatedPLC) applyDoorCommand(start, command uint16) {
	status := p.regs[start]
	switch command {
	case DoorFrontOpen:
		status |= StatusBitFrontOpen
		status &^= StatusBitFrontClose
	case DoorFrontClose:
		status |= StatusBitFrontClose
		status &^= StatusBitFrontOpen
	case DoorRearOpen:
		status |= StatusBitRearOpen
		status &^= StatusBitRearClose
	case DoorRearClose:
		status |= StatusBitRearClose
		status &^= StatusBitRearOpen
	case DoorCommandClear:
		return
	}
	p.regs[start] = status
}

// applyTargetFloor 在门位安全时把当前层推进到目标层（0 表示清目标，不移动）。
func (p *SimulatedPLC) applyTargetFloor(start, floor uint16) {
	if floor == 0 {
		return
	}
	status := p.regs[start]
	if status&StatusBitFault != 0 {
		return
	}
	frontSafe := status&StatusBitFrontClose != 0 && status&StatusBitFrontOpen == 0
	rearSafe := status&StatusBitRearClose != 0 && status&StatusBitRearOpen == 0
	if !frontSafe || !rearSafe {
		return
	}
	p.regs[start+OffsetCurrentFloor] = floor
}
