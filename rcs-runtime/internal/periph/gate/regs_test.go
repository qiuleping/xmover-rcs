package gate

// 门寄存器映射单测（D12-P4 P-16/P-17）：通道 1/10 地址与命令位、状态位解码、
// 矛盾与故障优先级、RemoteIO 两字写入形态、默认不跨类别合并读取。

import (
	"errors"
	"testing"

	"rcs.local/runtime/internal/periph/modbus"
)

func TestGateBlockAddresses(t *testing.T) {
	cases := []struct {
		channel int
		start   uint16
		command uint16
	}{
		{channel: 1, start: 0x1A, command: 0x1B},
		{channel: 10, start: 0x2C, command: 0x2D},
	}
	for _, c := range cases {
		block, err := GateBlock(c.channel)
		if err != nil {
			t.Fatalf("通道 %d 块失败: %v", c.channel, err)
		}
		if block.Start != c.start || block.Words != 2 || block.End() != c.start+1 {
			t.Errorf("通道 %d 块错误: %+v", c.channel, block)
		}
		open, err := OpenWrite(c.channel)
		if err != nil || open.Address != c.command || len(open.Values) != 1 || open.Values[0] != CommandOpen {
			t.Errorf("通道 %d 开门写入错误: %+v %v", c.channel, open, err)
		}
		closeWrite, err := CloseWrite(c.channel)
		if err != nil || closeWrite.Address != c.command || closeWrite.Values[0] != CommandClose {
			t.Errorf("通道 %d 关门写入错误: %+v %v", c.channel, closeWrite, err)
		}
		clear, err := ClearWrite(c.channel)
		if err != nil || clear.Address != c.command || clear.Values[0] != CommandClear {
			t.Errorf("通道 %d 清零写入错误: %+v %v", c.channel, clear, err)
		}
	}
	// 通道 0 属于 RemoteIO，不能按 PLC 门块解释；-1 与 11 一律拒绝。
	for _, channel := range []int{-1, 0, 11} {
		if _, err := GateBlock(channel); err == nil {
			t.Errorf("通道 %d 应被拒绝", channel)
		}
	}
}

func TestResetWriteValues(t *testing.T) {
	reset, err := ResetWrite(10)
	if err != nil {
		t.Fatalf("通道 10 复位失败: %v", err)
	}
	if reset.Address != 0x0000 || len(reset.Values) != 1 || reset.Values[0] != 0x020A {
		t.Errorf("通道 10 复位应为 0x0000=0x020A: %+v", reset)
	}
	reset1, err := ResetWrite(1)
	if err != nil || reset1.Values[0] != 0x0201 {
		t.Errorf("通道 1 复位应为 0x0201: %+v %v", reset1, err)
	}
}

func TestDecodeGateFixtures(t *testing.T) {
	cases := []struct {
		name          string
		words         []uint16
		fault         bool
		openLimit     bool
		closeLimit    bool
		openCommand   bool
		closeCommand  bool
		contradiction bool
		passable      bool
		closed        bool
	}{
		{
			name: "关门已到位命令清零", words: []uint16{0x0008, 0x0000},
			closeLimit: true, closed: true,
		},
		{
			name: "开门请求已写尚未到位", words: []uint16{0x0000, 0x0001},
			openCommand: true,
		},
		{
			name: "开门到位", words: []uint16{0x0004, 0x0001},
			openLimit: true, openCommand: true, passable: true,
		},
		{
			name: "开关到位同时有效", words: []uint16{0x000C, 0x0002},
			openLimit: true, closeLimit: true, closeCommand: true, contradiction: true,
		},
		{
			name: "故障优先不能放车进入", words: []uint16{0x0005, 0x0001},
			fault: true, openLimit: true, openCommand: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, err := DecodeGate(c.words)
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if fb.Fault != c.fault || fb.OpenLimit != c.openLimit || fb.CloseLimit != c.closeLimit {
				t.Errorf("状态位错误: %+v", fb)
			}
			if fb.OpenCommand != c.openCommand || fb.CloseCommand != c.closeCommand {
				t.Errorf("命令回显错误: %+v", fb)
			}
			if fb.Contradiction != c.contradiction || fb.Passable() != c.passable || fb.Closed() != c.closed {
				t.Errorf("判定错误: %+v", fb)
			}
			codes := fb.FaultCodes()
			if containsCode(codes, FaultBit) != c.fault {
				t.Errorf("故障位解码错误: %v", codes)
			}
			if containsCode(codes, FaultLimitContradiction) != c.contradiction {
				t.Errorf("矛盾位解码错误: %v", codes)
			}
		})
	}
	if _, err := DecodeGate([]uint16{0x0000}); err == nil {
		t.Errorf("缺字应拒绝")
	}
}

func TestRemoteIOWritesAndFeedback(t *testing.T) {
	cases := []struct {
		name   string
		write  func() (modbus.RegisterWrite, error)
		values []uint16
	}{
		{"开门", RemoteIOOpenWrite, []uint16{1, 0}},
		{"关门", RemoteIOCloseWrite, []uint16{0, 1}},
		{"清零", RemoteIOClearWrite, []uint16{0, 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			write, err := c.write()
			if err != nil {
				t.Fatalf("构造写入失败: %v", err)
			}
			if write.Address != 0x3008 {
				t.Errorf("RemoteIO 写地址应为 0x3008: %+v", write)
			}
			if len(write.Values) != 2 || write.Values[0] != c.values[0] || write.Values[1] != c.values[1] {
				t.Errorf("RemoteIO 写入应恰好为 %v: %+v", c.values, write)
			}
		})
	}
	// 状态没有 PLC 故障位：故障能力不可观测，不能虚构 fault=true。
	fb, err := DecodeRemoteIO([]uint16{1, 0}, []uint16{1, 0})
	if err != nil {
		t.Fatalf("RemoteIO 解析失败: %v", err)
	}
	if fb.Fault || fb.FaultObservable {
		t.Errorf("RemoteIO 不应虚构故障位: %+v", fb)
	}
	if !fb.Passable() || !fb.OpenCommand || fb.CloseLimit {
		t.Errorf("RemoteIO 开门反馈错误: %+v", fb)
	}
	// 开/关到位同时为 1：矛盾隔离，不允许放行。
	bad, err := DecodeRemoteIO([]uint16{1, 1}, []uint16{1, 1})
	if err != nil {
		t.Fatalf("RemoteIO 解析失败: %v", err)
	}
	if !bad.Contradiction || bad.Passable() || !bad.OutputConflict {
		t.Errorf("RemoteIO 矛盾反馈应隔离: %+v", bad)
	}
}

func TestReadPlanKeepsClassesSeparate(t *testing.T) {
	blocks := make([]modbus.Block, 0, 4)
	for _, channel := range []int{1, 2} {
		block, err := GateBlock(channel)
		if err != nil {
			t.Fatalf("通道 %d 块失败: %v", channel, err)
		}
		blocks = append(blocks, block)
	}
	blocks = append(blocks, RemoteIOStatusBlock(), RemoteIOOutputBlock())
	spans, err := PlanReads(blocks)
	if err != nil {
		t.Fatalf("读取计划失败: %v", err)
	}
	// 默认口径：同类别相邻的门通道合并为 1 次 4 字读；RemoteIO 两块各自成段，
	// 任何一段都不跨类别。
	if len(spans) != 3 {
		t.Fatalf("读取段数 %d，期望 3: %+v", len(spans), spans)
	}
	if spans[0].Start != 0x1A || spans[0].Words != 4 || len(spans[0].Classes) != 1 ||
		spans[0].Classes[0] != modbus.ClassGate {
		t.Errorf("门块合并错误: %+v", spans[0])
	}
	for _, span := range spans {
		if len(span.Classes) != 1 {
			t.Errorf("默认口径不应跨类别合并: %+v", span)
		}
	}
}

func TestWriteGuardRejectsGlobalResetAndForeignAddress(t *testing.T) {
	block, err := GateBlock(1)
	if err != nil {
		t.Fatalf("块失败: %v", err)
	}
	if err := block.CheckCommandWrite(0x0000, []uint16{0xFFFF}); !errors.Is(err, modbus.ErrGlobalReset) {
		t.Errorf("全局复位应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(0x1A, []uint16{1}); !errors.Is(err, modbus.ErrWriteNotAllowed) {
		t.Errorf("状态字写入应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(0x1B, []uint16{0x03}); !errors.Is(err, modbus.ErrWriteValue) {
		t.Errorf("非法命令值应拒绝: %v", err)
	}
}

// containsCode 判断故障码集合是否包含指定码。
func containsCode(codes []string, want string) bool {
	for _, code := range codes {
		if code == want {
			return true
		}
	}
	return false
}
