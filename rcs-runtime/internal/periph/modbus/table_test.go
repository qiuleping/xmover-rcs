package modbus

// 寄存器表映射单测（D12-P2）：校验 24WCS §3.1 五类地址块、通道边界（P-01）、
// 命令写入白名单（P-22/P-27/P-31/P-38）与读取合并计划（P-04）。

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

// TestBlockFor 校验五类设备的块起始地址与字数与 §3.1 完全一致。
func TestBlockFor(t *testing.T) {
	cases := []struct {
		class   Class
		channel int
		start   uint16
		words   uint16
	}{
		{ClassElevator, 1, 0x01, 5},
		{ClassElevator, 2, 0x06, 5},
		{ClassElevator, 5, 0x15, 5},
		{ClassGate, 1, 0x1A, 2},
		{ClassGate, 10, 0x2C, 2},
		{ClassDrumline, 1, 0x3B, 2},
		{ClassDrumline, 15, 0x57, 2},
		{ClassCargoLift, 1, 0x6D, 5},
		{ClassCargoLift, 4, 0x7C, 5},
		{ClassRemoteIO, 0, RemoteIOStatusStart, 2},
	}
	for _, tc := range cases {
		block, err := BlockFor(tc.class, tc.channel)
		if err != nil {
			t.Fatalf("%s 通道 %d 应合法: %v", tc.class, tc.channel, err)
		}
		if block.Start != tc.start || block.Words != tc.words {
			t.Fatalf("%s 通道 %d 得到 0x%04X/%d 字，期望 0x%04X/%d 字",
				tc.class, tc.channel, block.Start, block.Words, tc.start, tc.words)
		}
		if block.End() != tc.start+tc.words-1 {
			t.Fatalf("%s 通道 %d 末地址 %d", tc.class, tc.channel, block.End())
		}
	}
}

// TestBlockForRejectsInvalidChannel 覆盖 P-01：-1、0（RemoteIO 除外）、上界+1
// 与未登记类别全部拒绝启用。
func TestBlockForRejectsInvalidChannel(t *testing.T) {
	cases := []struct {
		name    string
		class   Class
		channel int
		want    error
	}{
		{"电梯 -1", ClassElevator, -1, ErrUnknownChannel},
		{"电梯 0", ClassElevator, 0, ErrUnknownChannel},
		{"电梯 6", ClassElevator, 6, ErrUnknownChannel},
		{"电动门 -1", ClassGate, -1, ErrUnknownChannel},
		{"电动门 0", ClassGate, 0, ErrUnknownChannel},
		{"电动门 11", ClassGate, 11, ErrUnknownChannel},
		{"输送线 0", ClassDrumline, 0, ErrUnknownChannel},
		{"输送线 16", ClassDrumline, 16, ErrUnknownChannel},
		{"提升机 0", ClassCargoLift, 0, ErrUnknownChannel},
		{"提升机 5", ClassCargoLift, 5, ErrUnknownChannel},
		{"RemoteIO -1", ClassRemoteIO, -1, ErrUnknownChannel},
		{"RemoteIO 1", ClassRemoteIO, 1, ErrUnknownChannel},
		{"未登记类别", Class("charger"), 1, ErrUnknownClass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := BlockFor(tc.class, tc.channel); !errors.Is(err, tc.want) {
				t.Fatalf("得到 %v，期望 %v", err, tc.want)
			}
		})
	}
}

// TestRemoteIOBlocks 校验 RemoteIO 状态与输出两组地址分离。
func TestRemoteIOBlocks(t *testing.T) {
	status, err := BlockFor(ClassRemoteIO, 0)
	if err != nil {
		t.Fatalf("RemoteIO 状态块: %v", err)
	}
	output := RemoteIOOutput()
	if status.Start != 0x3000 || output.Start != 0x3008 {
		t.Fatalf("RemoteIO 地址 status=0x%04X output=0x%04X", status.Start, output.Start)
	}
	if status.Contains(output.Start) || output.Contains(status.Start) {
		t.Fatalf("RemoteIO 状态与输出块不应重叠")
	}
}

// TestResetWrite 覆盖单通道复位值：电梯 0x0100+n、门 0x0200+n、线 0x0400+n、
// 提升机 0x0600+n，RemoteIO 为清输出 [0,0]。
func TestResetWrite(t *testing.T) {
	cases := []struct {
		class   Class
		channel int
		address uint16
		values  []uint16
	}{
		{ClassElevator, 1, 0x0000, []uint16{0x0101}},
		{ClassElevator, 5, 0x0000, []uint16{0x0105}},
		{ClassGate, 1, 0x0000, []uint16{0x0201}},
		{ClassGate, 10, 0x0000, []uint16{0x020A}},
		{ClassDrumline, 1, 0x0000, []uint16{0x0401}},
		{ClassDrumline, 15, 0x0000, []uint16{0x040F}},
		{ClassCargoLift, 4, 0x0000, []uint16{0x0604}},
		{ClassRemoteIO, 0, RemoteIOOutputStart, []uint16{0x0000, 0x0000}},
	}
	for _, tc := range cases {
		write, err := ResetWrite(tc.class, tc.channel)
		if err != nil {
			t.Fatalf("%s 通道 %d 复位: %v", tc.class, tc.channel, err)
		}
		if write.Address != tc.address || !slices.Equal(write.Values, tc.values) {
			t.Fatalf("%s 通道 %d 复位得到 0x%04X=%v，期望 0x%04X=%v",
				tc.class, tc.channel, write.Address, write.Values, tc.address, tc.values)
		}
	}
	if _, err := ResetWrite(ClassGate, 11); !errors.Is(err, ErrUnknownChannel) {
		t.Fatalf("门 11 复位应拒绝: %v", err)
	}
	if _, err := ResetWrite(Class("lift"), 1); !errors.Is(err, ErrUnknownClass) {
		t.Fatalf("未登记类别复位应拒绝: %v", err)
	}
}

// TestCheckCommandWrite 覆盖普通设备动作的写入白名单：地址、单字形态与命令值。
func TestCheckCommandWrite(t *testing.T) {
	block := func(t *testing.T, class Class, channel int) Block {
		t.Helper()
		b, err := BlockFor(class, channel)
		if err != nil {
			t.Fatalf("%s 通道 %d: %v", class, channel, err)
		}
		return b
	}
	valid := []struct {
		name    string
		class   Class
		channel int
		address uint16
		values  []uint16
	}{
		{"电梯前门开", ClassElevator, 1, 0x04, []uint16{CmdBit0}},
		{"电梯后门关", ClassElevator, 1, 0x04, []uint16{CmdBit3}},
		{"电梯清门命令", ClassElevator, 1, 0x04, []uint16{CmdClear}},
		{"电梯目标层", ClassElevator, 1, 0x05, []uint16{3}},
		{"电梯清目标层", ClassElevator, 1, 0x05, []uint16{0}},
		{"电动门开", ClassGate, 1, 0x1B, []uint16{CmdBit0}},
		{"电动门关", ClassGate, 10, 0x2D, []uint16{CmdBit1}},
		{"电动门清零", ClassGate, 1, 0x1B, []uint16{CmdClear}},
		{"输送线取货", ClassDrumline, 1, 0x3C, []uint16{CmdBit0}},
		{"输送线放货", ClassDrumline, 15, 0x58, []uint16{CmdBit3}},
		{"输送线进入", ClassDrumline, 1, 0x3C, []uint16{CmdBit1}},
		{"输送线离开", ClassDrumline, 1, 0x3C, []uint16{CmdBit2}},
		{"提升机握手", ClassCargoLift, 1, 0x6F, []uint16{CmdBit3}},
		{"提升机目标层", ClassCargoLift, 1, 0x70, []uint16{3}},
		{"提升机入口层", ClassCargoLift, 1, 0x71, []uint16{1}},
	}
	for _, tc := range valid {
		t.Run("合法/"+tc.name, func(t *testing.T) {
			if err := block(t, tc.class, tc.channel).CheckCommandWrite(tc.address, tc.values); err != nil {
				t.Fatalf("应允许: %v", err)
			}
		})
	}

	remoteIO := RemoteIOOutput()
	for _, values := range [][]uint16{{1, 0}, {0, 1}, {0, 0}} {
		if err := remoteIO.CheckCommandWrite(RemoteIOOutputStart, values); err != nil {
			t.Fatalf("RemoteIO 输出 %v 应允许: %v", values, err)
		}
	}

	invalid := []struct {
		name    string
		block   Block
		address uint16
		values  []uint16
		want    error
	}{
		{"电梯写当前层只读字", block(t, ClassElevator, 1), 0x02, []uint16{1}, ErrWriteNotAllowed},
		{"电梯写保留字", block(t, ClassElevator, 1), 0x03, []uint16{1}, ErrWriteNotAllowed},
		{"电梯门命令非法值", block(t, ClassElevator, 1), 0x04, []uint16{3}, ErrWriteValue},
		{"电梯门命令多字", block(t, ClassElevator, 1), 0x04, []uint16{1, 2}, ErrWriteShape},
		{"电梯目标层多字", block(t, ClassElevator, 1), 0x05, []uint16{1, 3}, ErrWriteShape},
		{"电动门命令非法值", block(t, ClassGate, 1), 0x1B, []uint16{CmdBit3}, ErrWriteValue},
		{"电动门命令多字", block(t, ClassGate, 1), 0x1B, []uint16{1, 2}, ErrWriteValue},
		{"电动门写状态字", block(t, ClassGate, 1), 0x1A, []uint16{1}, ErrWriteNotAllowed},
		{"电动门越界地址", block(t, ClassGate, 1), 0x1C, []uint16{1}, ErrWriteNotAllowed},
		{"输送线特殊停机位 0x10", block(t, ClassDrumline, 1), 0x3C, []uint16{0x10}, ErrWriteValue},
		{"输送线写状态字", block(t, ClassDrumline, 1), 0x3B, []uint16{1}, ErrWriteNotAllowed},
		{"电梯块拒绝输送线特殊地址 0x0002", block(t, ClassElevator, 1), 0x0002, []uint16{1}, ErrWriteNotAllowed},
		{"普通动作全局复位", block(t, ClassElevator, 1), 0x0000, []uint16{0xFFFF}, ErrGlobalReset},
		{"RemoteIO 同时开关", RemoteIOOutput(), RemoteIOOutputStart, []uint16{1, 1}, ErrWriteValue},
		{"RemoteIO 单字写", RemoteIOOutput(), RemoteIOOutputStart, []uint16{1}, ErrWriteShape},
		{"RemoteIO 写状态区", RemoteIOOutput(), RemoteIOStatusStart, []uint16{1, 0}, ErrWriteNotAllowed},
		{"空写入", block(t, ClassGate, 1), 0x1B, nil, ErrWriteShape},
	}
	for _, tc := range invalid {
		t.Run("非法/"+tc.name, func(t *testing.T) {
			if err := tc.block.CheckCommandWrite(tc.address, tc.values); !errors.Is(err, tc.want) {
				t.Fatalf("得到 %v，期望 %v", err, tc.want)
			}
		})
	}
}

// TestPlanReads 覆盖块合并：同类别连续通道合并为一次读取，有间隙拆读；默认口径下
// 相邻的不同类别块必须拆读，仅 PlanOptions.MergeAcrossClasses 显式开启后才合并；
// 部分重叠视为配置错误。
func TestPlanReads(t *testing.T) {
	blocks := func(t *testing.T, class Class, channels ...int) []Block {
		t.Helper()
		out := make([]Block, 0, len(channels))
		for _, ch := range channels {
			b, err := BlockFor(class, ch)
			if err != nil {
				t.Fatalf("%s 通道 %d: %v", class, ch, err)
			}
			out = append(out, b)
		}
		return out
	}
	cases := []struct {
		name   string
		blocks []Block
		opts   PlanOptions
		want   []Span
	}{
		{
			name:   "电梯 5 通道合并",
			blocks: blocks(t, ClassElevator, 1, 2, 3, 4, 5),
			want:   []Span{{Start: 0x01, Words: 25, Classes: []Class{ClassElevator}}},
		},
		{
			name:   "电动门 10 通道合并",
			blocks: blocks(t, ClassGate, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10),
			want:   []Span{{Start: 0x1A, Words: 20, Classes: []Class{ClassGate}}},
		},
		{
			name:   "输送线 15 通道合并",
			blocks: blocks(t, ClassDrumline, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15),
			want:   []Span{{Start: 0x3B, Words: 30, Classes: []Class{ClassDrumline}}},
		},
		{
			name:   "提升机 4 通道合并",
			blocks: blocks(t, ClassCargoLift, 1, 2, 3, 4),
			want:   []Span{{Start: 0x6D, Words: 20, Classes: []Class{ClassCargoLift}}},
		},
		{
			name:   "电梯与门相邻默认拆读",
			blocks: append(blocks(t, ClassElevator, 1, 2, 3, 4, 5), blocks(t, ClassGate, 1)...),
			want: []Span{
				{Start: 0x01, Words: 25, Classes: []Class{ClassElevator}},
				{Start: 0x1A, Words: 2, Classes: []Class{ClassGate}},
			},
		},
		{
			name:   "开启跨类别合并后电梯与门合一次读",
			blocks: append(blocks(t, ClassElevator, 1, 2, 3, 4, 5), blocks(t, ClassGate, 1)...),
			opts:   PlanOptions{MergeAcrossClasses: true},
			want: []Span{{Start: 0x01, Words: 27,
				Classes: []Class{ClassElevator, ClassGate}}},
		},
		{
			name:   "门与输送线有间隙拆读",
			blocks: append(blocks(t, ClassGate, 1), blocks(t, ClassDrumline, 1)...),
			want: []Span{
				{Start: 0x1A, Words: 2, Classes: []Class{ClassGate}},
				{Start: 0x3B, Words: 2, Classes: []Class{ClassDrumline}},
			},
		},
		{
			name: "125 字上限拆读",
			blocks: []Block{
				{Class: ClassGate, Channel: 1, Start: 0x0000, Words: 100},
				{Class: ClassGate, Channel: 2, Start: 0x0064, Words: 30},
			},
			want: []Span{
				{Start: 0x0000, Words: 100, Classes: []Class{ClassGate}},
				{Start: 0x0064, Words: 30, Classes: []Class{ClassGate}},
			},
		},
		{
			name: "包含块只补记类别",
			blocks: []Block{
				{Class: ClassElevator, Channel: 1, Start: 0x0001, Words: 5},
				{Class: ClassGate, Channel: 1, Start: 0x0002, Words: 2},
			},
			want: []Span{{Start: 0x0001, Words: 5,
				Classes: []Class{ClassElevator, ClassGate}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PlanReadsWithOptions(tc.blocks, tc.opts)
			if err != nil {
				t.Fatalf("合并失败: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("得到 %+v，期望 %+v", got, tc.want)
			}
		})
	}

	t.Run("部分重叠拒绝", func(t *testing.T) {
		_, err := PlanReads([]Block{
			{Class: ClassGate, Channel: 1, Start: 0x0010, Words: 4},
			{Class: ClassGate, Channel: 2, Start: 0x0012, Words: 4},
		})
		if !errors.Is(err, ErrBlockOverlap) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("空配置拒绝", func(t *testing.T) {
		if _, err := PlanReads(nil); !errors.Is(err, ErrNoBlocks) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("零字数拒绝", func(t *testing.T) {
		if _, err := PlanReads([]Block{{Class: ClassGate, Channel: 1, Start: 0x1A}}); !errors.Is(err, ErrQuantityRange) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("越过地址空间拒绝", func(t *testing.T) {
		if _, err := PlanReads([]Block{{Class: ClassGate, Channel: 1, Start: 0xFFFF, Words: 2}}); !errors.Is(err, ErrAddressRange) {
			t.Fatalf("得到 %v", err)
		}
	})
}
