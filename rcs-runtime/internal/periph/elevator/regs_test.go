package elevator

// 电梯寄存器映射单测（D12-P5 P-22）：通道 1/5 块地址与 5 字布局、门命令
// 1/2/4/8、目标层 1/3、B+1 只读、状态位解码与矛盾判定、读取不跨类别合并。

import (
	"errors"
	"testing"

	"rcs.local/runtime/internal/periph/modbus"
)

func TestElevatorBlockAddresses(t *testing.T) {
	cases := []struct {
		channel int
		start   uint16
		end     uint16
	}{
		{channel: 1, start: 0x01, end: 0x05},
		{channel: 5, start: 0x15, end: 0x19},
	}
	for _, c := range cases {
		block, err := Block(c.channel)
		if err != nil {
			t.Fatalf("通道 %d 块失败: %v", c.channel, err)
		}
		if block.Start != c.start || block.Words != 5 || block.End() != c.end {
			t.Errorf("通道 %d 块错误: %+v", c.channel, block)
		}
		blocks, err := ReadBlocks(c.channel)
		if err != nil || len(blocks) != 1 || blocks[0].Start != c.start || blocks[0].Words != 5 {
			t.Errorf("通道 %d 读取块应为 5 字: %+v %v", c.channel, blocks, err)
		}
	}
	// -1、0、6 一律拒绝：非法通道必须零写零读。
	for _, channel := range []int{-1, 0, 6} {
		if _, err := Block(channel); !errors.Is(err, modbus.ErrUnknownChannel) {
			t.Errorf("通道 %d 应拒绝: %v", channel, err)
		}
	}
}

func TestElevatorDoorAndFloorWrites(t *testing.T) {
	block, err := Block(1)
	if err != nil {
		t.Fatalf("块失败: %v", err)
	}
	commandAddr := block.Start + OffsetDoorCommand // B+3 = 0x04
	floorAddr := block.Start + OffsetTargetFloor   // B+4 = 0x05
	doorCases := []struct {
		name string
		side DoorSide
		open uint16
		shut uint16
	}{
		{name: "前门", side: SideFront, open: DoorFrontOpen, shut: DoorFrontClose},
		{name: "后门", side: SideRear, open: DoorRearOpen, shut: DoorRearClose},
	}
	for _, c := range doorCases {
		open, err := OpenDoorWrite(1, c.side)
		if err != nil || open.Address != commandAddr || len(open.Values) != 1 || open.Values[0] != c.open {
			t.Errorf("%s 开门写 B+3=0x%02X 错误: %+v %v", c.name, c.open, open, err)
		}
		shut, err := CloseDoorWrite(1, c.side)
		if err != nil || shut.Address != commandAddr || shut.Values[0] != c.shut {
			t.Errorf("%s 关门写 B+3=0x%02X 错误: %+v %v", c.name, c.shut, shut, err)
		}
	}
	// 门命令 1/2/4/8 与 0 清零是唯一合法取值。
	for _, command := range []uint16{DoorFrontOpen, DoorFrontClose, DoorRearOpen, DoorRearClose, DoorCommandClear} {
		if _, err := DoorWrite(1, command); err != nil {
			t.Errorf("命令 0x%02X 应合法: %v", command, err)
		}
	}
	for _, command := range []uint16{0x03, 0x05, 0x10, 0xFFFF} {
		if _, err := DoorWrite(1, command); !errors.Is(err, modbus.ErrWriteValue) {
			t.Errorf("命令 0x%02X 应拒绝: %v", command, err)
		}
	}
	// 目标层 1/3 写 B+4；0 只能走清目标写入。
	for _, floor := range []uint16{1, 3} {
		write, err := TargetFloorWrite(1, floor)
		if err != nil || write.Address != floorAddr || len(write.Values) != 1 || write.Values[0] != floor {
			t.Errorf("目标层 %d 写 B+4 错误: %+v %v", floor, write, err)
		}
	}
	if _, err := TargetFloorWrite(1, 0); !errors.Is(err, modbus.ErrWriteValue) {
		t.Errorf("目标层 0 应走清目标写入: %v", err)
	}
	clear, err := ClearTargetWrite(1)
	if err != nil || clear.Address != floorAddr || clear.Values[0] != 0 {
		t.Errorf("清目标写 B+4=0 错误: %+v %v", clear, err)
	}
}

// TestCurrentFloorWordReadOnly 校验 B+1（当前层）不被任何生产动作写（P-22）。
func TestCurrentFloorWordReadOnly(t *testing.T) {
	block, err := Block(1)
	if err != nil {
		t.Fatalf("块失败: %v", err)
	}
	currentFloorAddr := block.Start + OffsetCurrentFloor // B+1 = 0x02
	if err := block.CheckCommandWrite(currentFloorAddr, []uint16{3}); !errors.Is(err, modbus.ErrWriteNotAllowed) {
		t.Errorf("B+1 写入应拒绝: %v", err)
	}
	reservedAddr := block.Start + OffsetReserved
	if err := block.CheckCommandWrite(reservedAddr, []uint16{1}); !errors.Is(err, modbus.ErrWriteNotAllowed) {
		t.Errorf("B+2 保留字写入应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(0x0000, []uint16{0xFFFF}); !errors.Is(err, modbus.ErrGlobalReset) {
		t.Errorf("全局复位应拒绝: %v", err)
	}
	if err := block.CheckCommandWrite(block.Start, []uint16{1}); !errors.Is(err, modbus.ErrWriteNotAllowed) {
		t.Errorf("状态字 B 写入应拒绝: %v", err)
	}
	// 生产写入构造器只产出 B+3/B+4。
	for _, build := range []func() (modbus.RegisterWrite, error){
		func() (modbus.RegisterWrite, error) { return OpenDoorWrite(1, SideFront) },
		func() (modbus.RegisterWrite, error) { return CloseDoorWrite(1, SideRear) },
		func() (modbus.RegisterWrite, error) { return ClearDoorWrite(1) },
		func() (modbus.RegisterWrite, error) { return TargetFloorWrite(1, 3) },
		func() (modbus.RegisterWrite, error) { return ClearTargetWrite(1) },
	} {
		write, err := build()
		if err != nil {
			t.Fatalf("构造写入失败: %v", err)
		}
		offset := write.Address - block.Start
		if offset != OffsetDoorCommand && offset != OffsetTargetFloor {
			t.Errorf("生产写入落在 B+%d，只允许 B+3/B+4", offset)
		}
	}
}

func TestElevatorResetWriteValues(t *testing.T) {
	reset1, err := ResetWrite(1)
	if err != nil || reset1.Address != 0x0000 || reset1.Values[0] != 0x0101 {
		t.Errorf("通道 1 复位应为 0x0000=0x0101: %+v %v", reset1, err)
	}
	reset5, err := ResetWrite(5)
	if err != nil || reset5.Values[0] != 0x0105 {
		t.Errorf("通道 5 复位应为 0x0105: %+v %v", reset5, err)
	}
}

func TestDecodeElevatorFixtures(t *testing.T) {
	cases := []struct {
		name        string
		words       []uint16
		fault       bool
		frontOpen   bool
		frontClose  bool
		rearOpen    bool
		rearClose   bool
		conflict    bool
		healthy     bool
		doorsClosed bool
		current     uint16
		target      uint16
		command     uint16
	}{
		{
			name: "F2关门待命", words: []uint16{0x0028, 2, 0, 0, 0},
			frontClose: true, rearClose: true, healthy: true, doorsClosed: true, current: 2,
		},
		{
			name: "源层前门开到位", words: []uint16{0x0024, 1, 0, DoorFrontOpen, 0},
			frontOpen: true, rearClose: true, healthy: true, current: 1, command: 1,
		},
		{
			name: "运行中目标层已写", words: []uint16{0x0028, 2, 0, 0, 3},
			frontClose: true, rearClose: true, healthy: true, doorsClosed: true,
			current: 2, target: 3,
		},
		{
			name: "目标层后门开到位", words: []uint16{0x0018, 3, 0, DoorRearOpen, 3},
			frontClose: true, rearOpen: true, healthy: true, current: 3, target: 3, command: 4,
		},
		{
			name: "前后门同时开", words: []uint16{0x0014, 2, 0, 0, 0},
			frontOpen: true, rearOpen: true, conflict: true, current: 2,
		},
		{
			name: "前门开关同时到位", words: []uint16{0x000C, 1, 0, 0, 0},
			frontOpen: true, frontClose: true, conflict: true, current: 1,
		},
		{
			name: "故障位优先", words: []uint16{0x0029, 2, 0, 0, 0},
			fault: true, frontClose: true, rearClose: true, doorsClosed: true, current: 2,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, err := Decode(c.words)
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if fb.Fault != c.fault || fb.FrontOpen != c.frontOpen || fb.FrontClose != c.frontClose ||
				fb.RearOpen != c.rearOpen || fb.RearClose != c.rearClose {
				t.Errorf("状态位错误: %+v", fb)
			}
			if fb.Healthy() != c.healthy || fb.DoorsClosed() != c.doorsClosed {
				t.Errorf("健康/安全位判定错误: %+v", fb)
			}
			if fb.CurrentFloor != c.current || fb.TargetFloor != c.target || fb.DoorCommand != c.command {
				t.Errorf("楼层/命令解码错误: %+v", fb)
			}
			conflict := fb.FrontConflict || fb.RearConflict || fb.DoorConflict
			if conflict != c.conflict {
				t.Errorf("矛盾判定错误: %+v", fb)
			}
			codes := fb.FaultCodes()
			if containsCode(codes, FaultBit) != c.fault {
				t.Errorf("故障位解码错误: %v", codes)
			}
			if containsCode(codes, FaultDoorContradiction) != c.conflict {
				t.Errorf("矛盾码解码错误: %v", codes)
			}
		})
	}
	// 5 字以外的块一律拒绝：不允许用 2 字门块或 6 字读冒充电梯状态。
	for _, words := range [][]uint16{{}, {0x0000, 1}, {0, 1, 2, 3, 4, 5}} {
		if _, err := Decode(words); err == nil {
			t.Errorf("%d 字应拒绝", len(words))
		}
	}
}

func TestReadPlanMergesAdjacentElevatorChannels(t *testing.T) {
	blocks := make([]modbus.Block, 0, 2)
	for _, channel := range []int{1, 2} {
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
	// 通道 1 为 0x01–0x05、通道 2 为 0x06–0x0A：同类别无缝相邻合并为一次 10 字读。
	if len(spans) != 1 || spans[0].Start != 0x01 || spans[0].Words != 10 {
		t.Fatalf("电梯相邻块应合并为 0x01+10: %+v", spans)
	}
	if len(spans[0].Classes) != 1 || spans[0].Classes[0] != modbus.ClassElevator {
		t.Errorf("默认口径不应跨类别合并: %+v", spans[0])
	}
}

func TestParseDoorSide(t *testing.T) {
	for _, value := range []string{"FRONT", "front", " Front "} {
		if side, err := ParseDoorSide(value); err != nil || side != SideFront {
			t.Errorf("%q 应解析为 FRONT: %v %v", value, side, err)
		}
	}
	if side, err := ParseDoorSide("REAR"); err != nil || side != SideRear {
		t.Errorf("REAR 解析失败: %v %v", side, err)
	}
	for _, value := range []string{"", "SIDE", "LEFT"} {
		if _, err := ParseDoorSide(value); err == nil {
			t.Errorf("%q 应拒绝", value)
		}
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
