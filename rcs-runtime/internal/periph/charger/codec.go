// Package charger 实现充电桩设备驱动（D12-P3）：8 字节命令帧与 17 字节状态帧
// 编解码、UDP 主动上报/TCP 轮询传输，以及只依据新鲜状态证据推进的充电阶段机。
//
// 协议依据 rcs-architecture/24WCS外设协议与RCS适配开发方案.md §4：
//   - 查询、启动、停止命令均为 8 字节，CRC 从 0xFFFF 起算、逐字节异或后每字节
//     循环 8 次（最低位为 1 右移后异或 0xA001），并按旧 WCS 的
//     struct.pack('!H', crc) 高字节在前发送；禁止照搬标准 Modbus TCP 的尾部。
//   - 状态报文严格 17 字节，CRC 覆盖索引 0–14；索引 2、5–14 的物理含义未由现场
//     源码定义，只保留原值用于诊断，不解释成电流、电压、SOC 或长度。
//
// 边界：
//   - 本包只承担充电桩协议与设备语义，不涉及 Modbus（D12-P2），也不承担核心侧的
//     预约唯一、功率配额与命令许可（P-11/P-12 的 core 断言不在本包）。
//   - 控制回执不构成动作完成证据，阶段推进只认新鲜的充电位、杆位与在位位。
//   - 充电电量（SOC）不在本协议内，充电完成只用 chargeDone 位表达，SOC 由车端遥测
//     提供。
package charger

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// 协议帧常量（24 §4.1）。
const (
	// FrameLenCommand 是查询/启动/停止命令帧长度。
	FrameLenCommand = 8
	// FrameLenStatus 是状态报文长度（严格 17 字节，过短过长均丢弃）。
	FrameLenStatus = 17
	// DeviceAddress 是协议要求的设备地址字节。
	DeviceAddress = 0x01
	// FunctionQuery 是查询状态帧的功能码。
	FunctionQuery = 0x01
	// FunctionStatusAlt 是旧解析器同样接受的备用状态功能码。
	FunctionStatusAlt = 0x03
	// FunctionControl 是启动/停止命令帧的功能码。
	FunctionControl = 0x05
)

// 状态报文索引 3 的位定义（设备级状态）。
const (
	statusBitFault        byte = 0x01 // ErrorStatus：设备故障
	statusBitCharging     byte = 0x02 // ChargingStatus：充电中
	statusBitChargeDone   byte = 0x04 // DoneStatus：充电完成位
	statusBitHandAutoRaw  byte = 0x08 // HandAutoStatus：手/自动原始位（极性现场冻结）
	statusBitRobotOnPlace byte = 0x10 // RobotOnPlace：机器人在位
)

// 状态报文索引 4 的位定义（触点/伸缩杆状态）。
const (
	statusBitActuatorFault      byte = 0x01 // ElescopFault：杆/触点故障
	statusBitActuatorStretching byte = 0x02 // ElescopStretch：杆伸出中
	statusBitActuatorRetracting byte = 0x04 // ElescopRetraction：杆回收中
	statusBitActuatorCharging   byte = 0x08 // ElescopCharging：杆充电位（原始状态）
	statusBitActuatorHome       byte = 0x10 // ElescopOnZero：杆回零
)

// 故障码：与 08契约 的 Issue.Code 对齐，供适配器投影故障而不复用占用枚举。
const (
	// FaultDevice 是设备级故障位（索引 3 bit0）的故障码。
	FaultDevice = "DEVICE_FAULT"
	// FaultActuator 是伸缩杆/触点故障位（索引 4 bit0）的故障码。
	FaultActuator = "ACTUATOR_FAULT"
)

// 状态报文解码错误：帧不合法时调用方必须丢弃该帧且不刷新状态时间（P-10）。
var (
	// ErrFrameTooShort 表示状态帧短于 17 字节。
	ErrFrameTooShort = errors.New("状态帧过短")
	// ErrFrameTooLong 表示状态帧超过 17 字节。
	ErrFrameTooLong = errors.New("状态帧过长")
	// ErrFrameCRC 表示状态帧 CRC 校验不符。
	ErrFrameCRC = errors.New("状态帧 CRC 不符")
	// ErrFrameAddress 表示状态帧设备地址不是 0x01。
	ErrFrameAddress = errors.New("状态帧设备地址不符")
	// ErrFrameFunction 表示状态帧功能码不是 0x01/0x03。
	ErrFrameFunction = errors.New("状态帧功能码不支持")
)

// Command 是充电桩命令类型（查询/启动/停止）。
type Command string

// 命令类型取值。
const (
	// CommandQuery 是状态查询帧。
	CommandQuery Command = "query"
	// CommandStart 是启动充电帧。
	CommandStart Command = "start"
	// CommandStop 是停止充电帧。
	CommandStop Command = "stop"
)

// commandLayout 是命令帧的地址与参数（24 §4.1 表）。
type commandLayout struct {
	function byte
	address  uint16
	value    uint16
}

// commandLayouts 冻结三类 8 字节命令的地址与参数；新增命令必须回到 24 §4.1 核对。
var commandLayouts = map[Command]commandLayout{
	CommandQuery: {function: FunctionQuery, address: 0x0001, value: 0x000C},
	CommandStart: {function: FunctionControl, address: 0x0004, value: 0x0001},
	CommandStop:  {function: FunctionControl, address: 0x0004, value: 0x0000},
}

// EncodeCommand 按 24 §4.1 编码 8 字节命令帧，CRC 数值高字节在前。
func EncodeCommand(cmd Command) ([]byte, error) {
	layout, ok := commandLayouts[cmd]
	if !ok {
		return nil, fmt.Errorf("未支持的充电桩命令 %q", cmd)
	}
	frame := make([]byte, FrameLenCommand)
	frame[0] = DeviceAddress
	frame[1] = layout.function
	binary.BigEndian.PutUint16(frame[2:4], layout.address)
	binary.BigEndian.PutUint16(frame[4:6], layout.value)
	crc := crc16(frame[:FrameLenCommand-2])
	// 旧 WCS 用 struct.pack('!H', crc)：高字节先发，与标准 Modbus RTU 低字节在前相反。
	frame[6] = byte(crc >> 8)
	frame[7] = byte(crc)
	return frame, nil
}

// crc16 计算 CRC-16/MODBUS：初值 0xFFFF、多项式 0xA001，返回寄存器数值。
func crc16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b)
		for i := 0; i < 8; i++ {
			if crc&0x0001 != 0 {
				crc = crc>>1 ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// Status 是一条通过长度/CRC/地址/功能码校验的状态报文（归一化字段）。
//
// 布尔字段直接对应状态位：缺帧或帧不合法时调用方拿到的是"无状态"而不是全 false，
// 避免把未知当作 false（24 §2.3 三态要求）。
type Status struct {
	// ProtocolAddress 是报文索引 0 的设备地址。
	ProtocolAddress byte
	// FunctionCode 是报文索引 1 的状态功能码（0x01/0x03）。
	FunctionCode byte

	// Fault 是设备故障位（索引 3 bit0）。
	Fault bool
	// Charging 是充电中位（索引 3 bit1），启动成功的唯一证据。
	Charging bool
	// ChargeDone 是充电完成位（索引 3 bit2）；单独不足以放行车辆离桩。
	ChargeDone bool
	// HandAutoRaw 是手/自动原始位（索引 3 bit3），极性未冻结前不得用于联锁。
	HandAutoRaw bool
	// RobotOnPlace 是机器人在位位（索引 3 bit4）。
	RobotOnPlace bool

	// ActuatorFault 是杆/触点故障位（索引 4 bit0）。
	ActuatorFault bool
	// ActuatorStretching 是杆伸出中位（索引 4 bit1）。
	ActuatorStretching bool
	// ActuatorRetracting 是杆回收中位（索引 4 bit2）。
	ActuatorRetracting bool
	// ActuatorCharging 是杆充电位（索引 4 bit3，原始状态）。
	ActuatorCharging bool
	// ActuatorHome 是杆回零位（索引 4 bit4），实体桩停充判据之一。
	ActuatorHome bool

	// Reserved 是索引 2、5–14 的原始字节（含义未定义，仅诊断）。
	Reserved []byte
}

// Faults 返回当前故障码列表；无故障返回 nil。
func (s Status) Faults() []string {
	var out []string
	if s.Fault {
		out = append(out, FaultDevice)
	}
	if s.ActuatorFault {
		out = append(out, FaultActuator)
	}
	return out
}

// Healthy 判断报文是否不含任何已定义的故障位。
func (s Status) Healthy() bool { return len(s.Faults()) == 0 }

// DecodeStatus 严格解码 17 字节状态帧：长度、设备地址、功能码与 CRC 任一不符即返回
// 明确错误，调用方必须丢弃该帧并且不刷新采集成功时间（P-10）。
func DecodeStatus(frame []byte) (Status, error) {
	if len(frame) < FrameLenStatus {
		return Status{}, fmt.Errorf("%w：收到 %d 字节", ErrFrameTooShort, len(frame))
	}
	if len(frame) > FrameLenStatus {
		return Status{}, fmt.Errorf("%w：收到 %d 字节", ErrFrameTooLong, len(frame))
	}
	if frame[0] != DeviceAddress {
		return Status{}, fmt.Errorf("%w：%#02x", ErrFrameAddress, frame[0])
	}
	if frame[1] != FunctionQuery && frame[1] != FunctionStatusAlt {
		return Status{}, fmt.Errorf("%w：%#02x", ErrFrameFunction, frame[1])
	}
	want := uint16(frame[15])<<8 | uint16(frame[16])
	if got := crc16(frame[:FrameLenStatus-2]); got != want {
		return Status{}, fmt.Errorf("%w：计算值 %04X，帧内 %04X", ErrFrameCRC, got, want)
	}
	// 索引 2、5–14 含义未定义：按原值留存诊断，不做量纲解释。
	reserved := make([]byte, 0, 11)
	reserved = append(reserved, frame[2])
	reserved = append(reserved, frame[5:15]...)
	return Status{
		ProtocolAddress:    frame[0],
		FunctionCode:       frame[1],
		Fault:              frame[3]&statusBitFault != 0,
		Charging:           frame[3]&statusBitCharging != 0,
		ChargeDone:         frame[3]&statusBitChargeDone != 0,
		HandAutoRaw:        frame[3]&statusBitHandAutoRaw != 0,
		RobotOnPlace:       frame[3]&statusBitRobotOnPlace != 0,
		ActuatorFault:      frame[4]&statusBitActuatorFault != 0,
		ActuatorStretching: frame[4]&statusBitActuatorStretching != 0,
		ActuatorRetracting: frame[4]&statusBitActuatorRetracting != 0,
		ActuatorCharging:   frame[4]&statusBitActuatorCharging != 0,
		ActuatorHome:       frame[4]&statusBitActuatorHome != 0,
		Reserved:           reserved,
	}, nil
}

// EncodeStatus 按给定状态位构造 17 字节状态帧（测试与仿真桩夹具用）。
// 生产路径只有 DecodeStatus；本函数不引入任何未定义语义。
func EncodeStatus(st Status) []byte {
	frame := make([]byte, FrameLenStatus)
	frame[0] = DeviceAddress
	frame[1] = st.FunctionCode
	if frame[1] != FunctionQuery && frame[1] != FunctionStatusAlt {
		frame[1] = FunctionQuery
	}
	if st.Fault {
		frame[3] |= statusBitFault
	}
	if st.Charging {
		frame[3] |= statusBitCharging
	}
	if st.ChargeDone {
		frame[3] |= statusBitChargeDone
	}
	if st.HandAutoRaw {
		frame[3] |= statusBitHandAutoRaw
	}
	if st.RobotOnPlace {
		frame[3] |= statusBitRobotOnPlace
	}
	if st.ActuatorFault {
		frame[4] |= statusBitActuatorFault
	}
	if st.ActuatorStretching {
		frame[4] |= statusBitActuatorStretching
	}
	if st.ActuatorRetracting {
		frame[4] |= statusBitActuatorRetracting
	}
	if st.ActuatorCharging {
		frame[4] |= statusBitActuatorCharging
	}
	if st.ActuatorHome {
		frame[4] |= statusBitActuatorHome
	}
	if len(st.Reserved) >= 11 {
		frame[2] = st.Reserved[0]
		copy(frame[5:15], st.Reserved[1:11])
	}
	crc := crc16(frame[:FrameLenStatus-2])
	frame[15] = byte(crc >> 8)
	frame[16] = byte(crc)
	return frame
}
