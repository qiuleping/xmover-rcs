package charger

// 编解码单测（P-09）：8 字节命令帧字节级一致、CRC 高字节在前、17 字节状态帧
// 四组夹具全位准确、非法帧明确拒绝。

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// mustHex 把带空格的十六进制串解析为字节切片。
func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("十六进制解析失败 %q: %v", s, err)
	}
	return b
}

// TestEncodeCommandFrames 断言三类命令帧与 24 §4.1 完全一致（P-09）。
func TestEncodeCommandFrames(t *testing.T) {
	cases := []struct {
		name  string
		cmd   Command
		frame string
	}{
		{"查询状态", CommandQuery, "01 01 00 01 00 0C CF 6D"},
		{"启动充电", CommandStart, "01 05 00 04 00 01 CB 4D"},
		{"停止充电", CommandStop, "01 05 00 04 00 00 0B 8C"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := EncodeCommand(c.cmd)
			if err != nil {
				t.Fatalf("编码失败: %v", err)
			}
			want := mustHex(t, c.frame)
			if !bytes.Equal(got, want) {
				t.Fatalf("帧不一致: 得到 % X，期望 % X", got, want)
			}
			if len(got) != FrameLenCommand {
				t.Fatalf("命令帧长度 %d，期望 %d", len(got), FrameLenCommand)
			}
		})
	}
}

// TestCRCHighByteFirst 断言 CRC 以高字节在前发送（禁止照搬标准 Modbus 低字节在前）。
func TestCRCHighByteFirst(t *testing.T) {
	frame, err := EncodeCommand(CommandQuery)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	value := crc16(frame[:FrameLenCommand-2])
	if value != 0xCF6D {
		t.Fatalf("CRC 数值 %04X，期望 CF6D", value)
	}
	if frame[6] != 0xCF || frame[7] != 0x6D {
		t.Fatalf("CRC 字节顺序错误: %02X %02X（应高字节在前）", frame[6], frame[7])
	}
	// 低字节在前（标准 Modbus RTU）会得到 6D CF，必须与实现区分开。
	if frame[6] == 0x6D && frame[7] == 0xCF {
		t.Fatalf("帧使用了标准 Modbus 的低字节在前顺序")
	}
}

// TestDecodeStatusFixtures 断言 24 §4.1 四组合成状态帧全位准确（P-09）。
func TestDecodeStatusFixtures(t *testing.T) {
	cases := []struct {
		name  string
		frame string
		want  Status
	}{
		{
			name:  "在位未充电杆回零",
			frame: "01 01 0C 10 10 00 00 00 00 00 00 00 00 00 00 8D 05",
			want: Status{
				ProtocolAddress: 0x01, FunctionCode: 0x01,
				RobotOnPlace: true, ActuatorHome: true,
			},
		},
		{
			name:  "在位充电中杆伸出",
			frame: "01 01 0C 12 0A 00 00 00 00 00 00 00 00 00 00 52 89",
			want: Status{
				ProtocolAddress: 0x01, FunctionCode: 0x01,
				Charging: true, RobotOnPlace: true,
				ActuatorStretching: true, ActuatorCharging: true,
			},
		},
		{
			name:  "在位充电完成且杆回零",
			frame: "01 03 0C 14 10 00 00 00 00 00 00 00 00 00 00 80 F7",
			want: Status{
				ProtocolAddress: 0x01, FunctionCode: FunctionStatusAlt,
				ChargeDone: true, RobotOnPlace: true, ActuatorHome: true,
			},
		},
		{
			name:  "在位设备与杆故障",
			frame: "01 01 0C 11 01 00 00 00 00 00 00 00 00 00 00 72 A8",
			want: Status{
				ProtocolAddress: 0x01, FunctionCode: 0x01,
				Fault: true, RobotOnPlace: true, ActuatorFault: true,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := DecodeStatus(mustHex(t, c.frame))
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if got.ProtocolAddress != c.want.ProtocolAddress ||
				got.FunctionCode != c.want.FunctionCode ||
				got.Fault != c.want.Fault ||
				got.Charging != c.want.Charging ||
				got.ChargeDone != c.want.ChargeDone ||
				got.HandAutoRaw != c.want.HandAutoRaw ||
				got.RobotOnPlace != c.want.RobotOnPlace ||
				got.ActuatorFault != c.want.ActuatorFault ||
				got.ActuatorStretching != c.want.ActuatorStretching ||
				got.ActuatorRetracting != c.want.ActuatorRetracting ||
				got.ActuatorCharging != c.want.ActuatorCharging ||
				got.ActuatorHome != c.want.ActuatorHome {
				t.Fatalf("状态位不一致:\n得到 %+v\n期望 %+v", got, c.want)
			}
			// 索引 2 与 5–14 含义未定义：必须原值保留用于诊断，不得解释成量纲。
			if len(got.Reserved) != 11 {
				t.Fatalf("保留字节数 %d，期望 11", len(got.Reserved))
			}
			if got.Reserved[0] != 0x0C {
				t.Fatalf("索引 2 原值应保留为 0x0C，得到 %02X", got.Reserved[0])
			}
			for i, b := range got.Reserved[1:] {
				if b != 0 {
					t.Fatalf("索引 %d 原值应为 0，得到 %02X", i+5, b)
				}
			}
			if got.Healthy() != (len(got.Faults()) == 0) {
				t.Fatalf("Healthy 与 Faults 不一致: %+v", got)
			}
		})
	}
}

// TestDecodeStatusRejectsInvalidFrames 断言过短/过长/错 CRC/错地址/错功能码均明确
// 拒绝（P-10：坏帧不得刷新状态）。
func TestDecodeStatusRejectsInvalidFrames(t *testing.T) {
	valid := mustHex(t, "01 01 0C 10 10 00 00 00 00 00 00 00 00 00 00 8D 05")
	short := valid[:FrameLenStatus-1]
	long := append(append([]byte{}, valid...), 0x00)
	badCRC := append([]byte{}, valid...)
	badCRC[16] ^= 0xFF
	badAddr := append([]byte{}, valid...)
	badAddr[0] = 0x02
	badFunc := append([]byte{}, valid...)
	badFunc[1] = 0x02

	cases := []struct {
		name  string
		frame []byte
		want  error
	}{
		{"16 字节", short, ErrFrameTooShort},
		{"18 字节", long, ErrFrameTooLong},
		{"CRC 不符", badCRC, ErrFrameCRC},
		{"地址不符", badAddr, ErrFrameAddress},
		{"功能码不符", badFunc, ErrFrameFunction},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := DecodeStatus(c.frame); !errors.Is(err, c.want) {
				t.Fatalf("应返回 %v，得到 %v", c.want, err)
			}
		})
	}
}

// TestStatusRoundTrip 断言构造的状态帧可被解码回同一位组合（测试夹具自洽）。
func TestStatusRoundTrip(t *testing.T) {
	st := Status{
		FunctionCode:       FunctionStatusAlt,
		Charging:           true,
		ChargeDone:         true,
		HandAutoRaw:        true,
		RobotOnPlace:       true,
		ActuatorRetracting: true,
		ActuatorCharging:   true,
		Reserved:           append([]byte{0x0C}, make([]byte, 10)...),
	}
	frame := EncodeStatus(st)
	if len(frame) != FrameLenStatus {
		t.Fatalf("状态帧长度 %d，期望 %d", len(frame), FrameLenStatus)
	}
	got, err := DecodeStatus(frame)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !got.Charging || !got.ChargeDone || !got.RobotOnPlace ||
		!got.HandAutoRaw || !got.ActuatorRetracting || !got.ActuatorCharging {
		t.Fatalf("位组合丢失: %+v", got)
	}
	if got.FunctionCode != FunctionStatusAlt {
		t.Fatalf("功能码 %02X，期望 %02X", got.FunctionCode, FunctionStatusAlt)
	}
}

// TestFaultCodes 断言故障位投影成稳定故障码（适配器 Issue.Code 用）。
func TestFaultCodes(t *testing.T) {
	device := Status{Fault: true}
	if got := device.Faults(); len(got) != 1 || got[0] != FaultDevice {
		t.Fatalf("设备故障码错误: %v", got)
	}
	both := Status{Fault: true, ActuatorFault: true}
	if got := both.Faults(); len(got) != 2 {
		t.Fatalf("双故障码数量错误: %v", got)
	}
	if got := (Status{}).Faults(); got != nil {
		t.Fatalf("无故障应返回 nil，得到 %v", got)
	}
}
