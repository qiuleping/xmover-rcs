package conveyor

// 输送线寄存器映射单测（D12-P6 P-27）：通道 1/15 地址与握手位、方向写入
// 1/8、复位 0x0401/0x040F、状态位解码与 profile 扩展位、回显合法性、
// 默认不跨类别合并读取与写入白名单。

import (
	"errors"
	"strings"
	"testing"

	"rcs.local/runtime/internal/periph/modbus"
)

func TestBlockAddresses(t *testing.T) {
	cases := []struct {
		channel int
		start   uint16
		command uint16
		reset   uint16
	}{
		{channel: 1, start: 0x3B, command: 0x3C, reset: 0x0401},
		{channel: 15, start: 0x57, command: 0x58, reset: 0x040F},
	}
	for _, c := range cases {
		block, err := Block(c.channel)
		if err != nil {
			t.Fatalf("通道 %d 块失败: %v", c.channel, err)
		}
		if block.Start != c.start || block.Words != 2 || block.End() != c.start+1 {
			t.Errorf("通道 %d 块错误: %+v", c.channel, block)
		}
		if block.Class != modbus.ClassDrumline {
			t.Errorf("通道 %d 类别错误: %s", c.channel, block.Class)
		}
		reset, err := ResetWrite(c.channel)
		if err != nil || reset.Address != 0x0000 || len(reset.Values) != 1 || reset.Values[0] != c.reset {
			t.Errorf("通道 %d 复位应为 0x0000=0x%04X: %+v %v", c.channel, c.reset, reset, err)
		}
	}
	// 通道 0/-1/16 一律拒绝，防止配置错误产生越权写。
	for _, channel := range []int{-1, 0, 16} {
		if _, err := Block(channel); err == nil {
			t.Errorf("通道 %d 应被拒绝", channel)
		}
		if _, err := ResetWrite(channel); err == nil {
			t.Errorf("通道 %d 复位应被拒绝", channel)
		}
	}
}

func TestDirectionAndHandshakeWrites(t *testing.T) {
	load, err := RequestWrite(1, DirectionLoad)
	if err != nil || load.Address != 0x3C || load.Values[0] != CommandRequestPickup {
		t.Errorf("取货申请应写 0x3C=0x01: %+v %v", load, err)
	}
	unload, err := RequestWrite(15, DirectionUnload)
	if err != nil || unload.Address != 0x58 || unload.Values[0] != CommandRequestDropoff {
		t.Errorf("放货申请应写 0x58=0x08: %+v %v", unload, err)
	}
	enter, err := EnterWrite(1)
	if err != nil || enter.Values[0] != CommandEntering {
		t.Errorf("驶入应写 0x02: %+v %v", enter, err)
	}
	leave, err := LeaveWrite(1)
	if err != nil || leave.Values[0] != CommandLeaved {
		t.Errorf("退出应写 0x04: %+v %v", leave, err)
	}
	clear, err := ClearWrite(1)
	if err != nil || clear.Values[0] != CommandClear {
		t.Errorf("清零应写 0x00: %+v %v", clear, err)
	}
	// 非法方向在任何写入构造前拒绝。
	for _, direction := range []string{"", "UP", "load"} {
		if _, err := RequestWrite(1, direction); err == nil || !strings.Contains(err.Error(), ErrInvalidDirection) {
			t.Errorf("方向 %q 应按 %s 拒绝: %v", direction, ErrInvalidDirection, err)
		}
	}
}

func TestDecodeFeedbackProfiles(t *testing.T) {
	legacy := DefaultProfile()
	extended := ExtendedProfile()
	cases := []struct {
		name       string
		profile    Profile
		words      []uint16
		fault      bool
		allowed    bool
		inPosition bool
		jam        bool
		cargo      bool
		observable bool
		echoValid  bool
		stopMove   bool
	}{
		{name: "故障位优先", profile: legacy, words: []uint16{0x0001, 0x0000},
			fault: true, echoValid: true},
		{name: "许可与取货申请回显", profile: legacy, words: []uint16{0x0002, 0x0001},
			allowed: true, echoValid: true},
		{name: "基础 profile 不解读扩展位", profile: legacy, words: []uint16{0x0017, 0x0008},
			allowed: true, fault: true, echoValid: true},
		{name: "扩展 profile 解读到位/堵塞/货位", profile: extended, words: []uint16{0x001F, 0x0004},
			fault: true, allowed: true, inPosition: true, jam: true, cargo: true,
			observable: true, echoValid: true},
		{name: "扩展 profile 单独堵塞", profile: extended, words: []uint16{0x000A, 0x0002},
			allowed: true, jam: true, observable: true, echoValid: true},
		{name: "非法握手回显", profile: legacy, words: []uint16{0x0000, 0x0003}},
		{name: "WCS 停止位不可写入", profile: legacy, words: []uint16{0x0000, 0x0010},
			stopMove: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, err := DecodeFeedback(c.words, c.profile)
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if fb.Fault != c.fault || fb.AllowedEnter != c.allowed || fb.InPosition != c.inPosition ||
				fb.Jam != c.jam || fb.CargoPresent != c.cargo || fb.CargoObservable != c.observable ||
				fb.EchoValid != c.echoValid || fb.StopMoveCommand != c.stopMove {
				t.Errorf("解码错误: %+v", fb)
			}
			if fb.Healthy() != (c.echoValid && !c.fault && !c.jam) {
				t.Errorf("Healthy 判定错误: %+v", fb)
			}
			codes := fb.FaultCodes()
			if containsCode(codes, FaultBit) != c.fault || containsCode(codes, FaultJam) != c.jam {
				t.Errorf("故障码错误: %v", codes)
			}
		})
	}
	if _, err := DecodeFeedback([]uint16{0x0000}, legacy); err == nil {
		t.Errorf("缺字应拒绝")
	}
}

func TestProfileValidation(t *testing.T) {
	if err := DefaultProfile().Validate(); err != nil {
		t.Errorf("基础 profile 应通过: %v", err)
	}
	if err := ExtendedProfile().Validate(); err != nil {
		t.Errorf("扩展 profile 应通过: %v", err)
	}
	partial := Profile{ID: "site.half", InPosition: true}
	if err := partial.Validate(); err == nil {
		t.Errorf("半套扩展位应拒绝启用")
	}
	if DefaultProfile().ID != ProfileLegacy || ExtendedProfile().ID != ProfileExtended {
		t.Errorf("profile 标识错误")
	}
}

func TestWriteGuardRejectsIllegalShape(t *testing.T) {
	block, err := Block(1)
	if err != nil {
		t.Fatalf("块失败: %v", err)
	}
	if err := block.CheckCommandWrite(0x0000, []uint16{0xFFFF}); !errors.Is(err, modbus.ErrGlobalReset) {
		t.Errorf("全局复位应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(0x3B, []uint16{1}); !errors.Is(err, modbus.ErrWriteNotAllowed) {
		t.Errorf("状态字写入应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(0x3C, []uint16{0x03}); !errors.Is(err, modbus.ErrWriteValue) {
		t.Errorf("非法握手值应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(0x3C, []uint16{0x10}); !errors.Is(err, modbus.ErrWriteValue) {
		t.Errorf("WCS 停止位不应由普通动作写入: %v", err)
	}
}

func TestReadPlanMergesAdjacentChannels(t *testing.T) {
	blocks := make([]modbus.Block, 0, 3)
	for _, channel := range []int{1, 2, 3} {
		block, err := Block(channel)
		if err != nil {
			t.Fatalf("通道 %d 块失败: %v", channel, err)
		}
		blocks = append(blocks, block)
	}
	spans, err := PlanReads(blocks)
	if err != nil {
		t.Fatalf("读取计划失败: %v", err)
	}
	// 同类别且无缝相邻：0x3B 起 6 字合并为 1 次读，只覆盖输送线类别。
	if len(spans) != 1 || spans[0].Start != 0x3B || spans[0].Words != 6 ||
		len(spans[0].Classes) != 1 || spans[0].Classes[0] != modbus.ClassDrumline {
		t.Errorf("输送线合并错误: %+v", spans)
	}
	// 通道 1 与 15 之间有大间隙：必须拆读，不能读到未配置地址。
	gap := []modbus.Block{}
	b1, _ := Block(1)
	b15, _ := Block(15)
	gap = append(gap, b1, b15)
	spans, err = PlanReads(gap)
	if err != nil || len(spans) != 2 {
		t.Errorf("间隙应拆读: %+v %v", spans, err)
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
