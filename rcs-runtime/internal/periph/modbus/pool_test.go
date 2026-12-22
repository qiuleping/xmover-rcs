package modbus

// D12-P2 连接池单测：覆盖 P-04 的两层隔离——同 host 不同 port 的设备状态不串、
// 同端点不同 unitId 的从站状态不串、共享端点的不同通道写目标正确，且同一 PLC
// 上所有请求串行（PLC 侧观察到单连接、无并发重叠）。

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// newTestPool 构造连接池并在用例结束时关闭。
func newTestPool(t *testing.T) *Pool {
	t.Helper()
	pool := NewPool(fastOptions())
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

// TestPoolSeparatesEndpoints 覆盖同 host 不同 port：两台 PLC 各自返回不同状态，
// 写入只落到目标端点。
func TestPoolSeparatesEndpoints(t *testing.T) {
	plcA := newTestPLC(t)
	plcB := newTestPLC(t)
	plcA.SetRegisters(3, 0x001A, []uint16{0x0004, 0x0001})
	plcB.SetRegisters(3, 0x001A, []uint16{0x0000, 0x0002})
	pool := newTestPool(t)
	ctx := context.Background()

	connA, err := pool.Conn(plcA.Addr(), 3)
	if err != nil {
		t.Fatalf("端点 A 句柄: %v", err)
	}
	connB, err := pool.Conn(plcB.Addr(), 3)
	if err != nil {
		t.Fatalf("端点 B 句柄: %v", err)
	}
	stateA, err := connA.ReadHolding(ctx, 0x001A, 2)
	if err != nil {
		t.Fatalf("读端点 A: %v", err)
	}
	stateB, err := connB.ReadHolding(ctx, 0x001A, 2)
	if err != nil {
		t.Fatalf("读端点 B: %v", err)
	}
	if !slices.Equal(stateA, []uint16{0x0004, 0x0001}) {
		t.Fatalf("端点 A 状态 %v", stateA)
	}
	if !slices.Equal(stateB, []uint16{0x0000, 0x0002}) {
		t.Fatalf("端点 B 状态 %v", stateB)
	}
	if err := connA.WriteSingle(ctx, 0x001B, CmdBit0); err != nil {
		t.Fatalf("写端点 A: %v", err)
	}
	if got := plcA.Get(3, 0x001B); got != CmdBit0 {
		t.Fatalf("端点 A 命令字 %d", got)
	}
	if got := plcB.Get(3, 0x001B); got != 0x0002 {
		t.Fatalf("端点 B 命令字被改写为 %d，期望保留预置值 2", got)
	}
}

// TestPoolSeparatesUnitIDs 覆盖同端点不同 unitId：各从站状态独立，连接复用同一条
// socket（PLC 侧只接受 1 条连接），写入落到对应从站。
func TestPoolSeparatesUnitIDs(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{0x0004, 0x0001})
	plc.SetRegisters(2, 0x001A, []uint16{0x0000, 0x0002})
	pool := newTestPool(t)
	ctx := context.Background()

	conn1, err := pool.Conn(plc.Addr(), 1)
	if err != nil {
		t.Fatalf("从站 1 句柄: %v", err)
	}
	conn2, err := pool.Conn(plc.Addr(), 2)
	if err != nil {
		t.Fatalf("从站 2 句柄: %v", err)
	}
	state1, err := conn1.ReadHolding(ctx, 0x001A, 2)
	if err != nil {
		t.Fatalf("读从站 1: %v", err)
	}
	state2, err := conn2.ReadHolding(ctx, 0x001A, 2)
	if err != nil {
		t.Fatalf("读从站 2: %v", err)
	}
	if !slices.Equal(state1, []uint16{0x0004, 0x0001}) || !slices.Equal(state2, []uint16{0x0000, 0x0002}) {
		t.Fatalf("从站状态串了：unit1=%v unit2=%v", state1, state2)
	}
	if got := conn1.Key(); got != (Key{Endpoint: plc.Addr(), UnitID: 1}) {
		t.Fatalf("句柄身份 %+v", got)
	}
	if err := conn1.WriteSingle(ctx, 0x001B, CmdBit0); err != nil {
		t.Fatalf("写从站 1: %v", err)
	}
	if err := conn1.WriteMultiple(ctx, RemoteIOOutputStart, []uint16{1, 0}); err != nil {
		t.Fatalf("FC16 写 RemoteIO: %v", err)
	}
	if _, err := conn1.Execute(ctx, ReadHolding{TransactionID: 9, UnitID: 1, Start: 0x001A, Quantity: 2}); err != nil {
		t.Fatalf("通用 Execute: %v", err)
	}
	if stats := conn1.Stats(); stats.Requests == 0 {
		t.Fatalf("句柄统计未累计请求")
	}
	if err := conn2.WriteSingle(ctx, 0x001B, CmdBit1); err != nil {
		t.Fatalf("写从站 2: %v", err)
	}
	if got := plc.Get(1, 0x001B); got != CmdBit0 {
		t.Fatalf("从站 1 命令字 %d", got)
	}
	if got := plc.Get(2, 0x001B); got != CmdBit1 {
		t.Fatalf("从站 2 命令字 %d", got)
	}
	if got := plc.Registers(1)[RemoteIOOutputStart]; got != 1 {
		t.Fatalf("从站 1 RemoteIO 输出 %d", got)
	}
	if conns := plc.Stats().Connections; conns != 1 {
		t.Fatalf("同端点不同 unitId 建了 %d 条连接，期望复用 1 条", conns)
	}
}

// TestPoolSharedEndpointSerialWrites 覆盖共享端点的不同通道：门 1 与门 10 并发写
// 各自目标地址正确，且同一 PLC 请求串行、只建 1 条连接。
func TestPoolSharedEndpointSerialWrites(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetLatency(2 * time.Millisecond)
	pool := newTestPool(t)
	ctx := context.Background()

	gate1, err := BlockFor(ClassGate, 1)
	if err != nil {
		t.Fatalf("门 1 块: %v", err)
	}
	gate10, err := BlockFor(ClassGate, 10)
	if err != nil {
		t.Fatalf("门 10 块: %v", err)
	}
	conn1, err := pool.Conn(plc.Addr(), 1)
	if err != nil {
		t.Fatalf("门 1 句柄: %v", err)
	}
	conn10, err := pool.Conn(plc.Addr(), 1)
	if err != nil {
		t.Fatalf("门 10 句柄: %v", err)
	}
	if err := conn1.WriteSingle(ctx, gate1.Start+1, CmdBit0); err != nil {
		t.Fatalf("门 1 开门: %v", err)
	}
	if err := conn10.WriteSingle(ctx, gate10.Start+1, CmdBit1); err != nil {
		t.Fatalf("门 10 关门: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := conn1.ReadHolding(ctx, gate1.Start, gate1.Words); err != nil {
				t.Errorf("门 1 读失败: %v", err)
			}
			if _, err := conn10.ReadHolding(ctx, gate10.Start, gate10.Words); err != nil {
				t.Errorf("门 10 读失败: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := plc.Get(1, gate1.Start+1); got != CmdBit0 {
		t.Fatalf("门 1 命令字 %d", got)
	}
	if got := plc.Get(1, gate10.Start+1); got != CmdBit1 {
		t.Fatalf("门 10 命令字 %d", got)
	}
	stats := plc.Stats()
	if stats.Connections != 1 {
		t.Fatalf("共享端点建了 %d 条连接，期望 1 条", stats.Connections)
	}
	if stats.MaxConcurrent != 1 {
		t.Fatalf("同一 PLC 观察到 %d 个并发请求，期望串行", stats.MaxConcurrent)
	}
}

// TestPoolReusesHandles 覆盖句柄复用与关闭语义。
func TestPoolReusesHandles(t *testing.T) {
	plc := newTestPLC(t)
	pool := NewPool(fastOptions())
	first, err := pool.Conn(plc.Addr(), 1)
	if err != nil {
		t.Fatalf("首次取句柄: %v", err)
	}
	again, err := pool.Conn(plc.Addr(), 1)
	if err != nil {
		t.Fatalf("重复取句柄: %v", err)
	}
	if first != again {
		t.Fatalf("同 Key 应复用同一句柄")
	}
	other, err := pool.Conn(plc.Addr(), 2)
	if err != nil {
		t.Fatalf("取另一从站句柄: %v", err)
	}
	if first == other {
		t.Fatalf("不同 unitId 不应共享句柄")
	}
	if endpoints := pool.Endpoints(); len(endpoints) != 1 {
		t.Fatalf("建链前端点记录 %d 个，期望 1 个（惰性建链）", len(endpoints))
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("关闭连接池: %v", err)
	}
	if _, err := pool.Conn(plc.Addr(), 1); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("关闭后取句柄应报 ErrPoolClosed，得到 %v", err)
	}
	if _, err := NewPool(Options{}).Conn("", 1); !errors.Is(err, ErrEmptyEndpoint) {
		t.Fatalf("空端点应报 ErrEmptyEndpoint，得到 %v", err)
	}
}
