package modbus

// D12-P2 规模用例（P-36）：100 个回环仿真 PLC、1000 个逻辑设备（每 PLC 10 个
// unitId），每端点 20 ms 响应延时，另加 3 个失联端点，持续轮询并在健康端点上
// 下发写命令，验证：
//   - 连接有界：每个端点恒为 1 条 TCP 连接，连接数不随设备数增长；
//   - 故障隔离：失联端点的重连/超时只占用自身队列，健康端点控制响应 P95 < 250 ms；
//   - 采集节奏：健康设备持续产生成功快照，采集间隔低于状态有效期；
//   - 输出控制响应 P50/P95/P99 与写入计数，作为容量证据。
//
// 用例在 -short 下跳过；-race 由 CI 执行（本机无 cgo 工具链）。

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// percentile 返回样本的 p 分位（p 取 0–1），样本为空时返回 0。
func percentile(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := int(float64(len(sorted)-1) * p)
	return sorted[index]
}

// TestScaleManyPLCsP36 覆盖 P-36 的多从站、多块轮询与故障端点隔离。
func TestScaleManyPLCsP36(t *testing.T) {
	if testing.Short() {
		t.Skip("P-36 规模用例在 -short 下跳过")
	}
	const (
		plcCount    = 100
		unitsPerPLC = 10
		offlinePLCs = 3
		latency     = 20 * time.Millisecond
		pollEvery   = 100 * time.Millisecond
		runFor      = 2 * time.Second
	)
	pool := NewPool(Options{
		DialTimeout:    100 * time.Millisecond,
		ConnectTimeout: 300 * time.Millisecond,
		CommTimeout:    300 * time.Millisecond,
		QueueDepth:     16,
		Backoff:        func(int) time.Duration { return 5 * time.Millisecond },
	})
	t.Cleanup(func() { _ = pool.Close() })

	// 100 个健康 PLC：每台 10 个从站，每从站门 1/门 2 两块（地址相邻合并为 1 次读）。
	plcs := make([]string, 0, plcCount)
	healthPLCs := make([]*testplcHandle, 0, plcCount)
	for i := 0; i < plcCount; i++ {
		plc := newTestPLC(t)
		plc.SetLatency(latency)
		for unit := 1; unit <= unitsPerPLC; unit++ {
			plc.SetRegisters(uint8(unit), 0x001A, []uint16{uint16(i), 1, 0, 2})
		}
		healthPLCs = append(healthPLCs, &testplcHandle{addr: plc.Addr(), stats: func() int {
			return plc.Stats().Connections
		}})
		plcs = append(plcs, plc.Addr())
	}
	// 3 个失联端点：先监听再关闭，端口上没有任何服务。
	offline := make([]string, 0, offlinePLCs)
	for i := 0; i < offlinePLCs; i++ {
		plc := newTestPLC(t)
		offline = append(offline, plc.Addr())
		if err := plc.Close(); err != nil {
			t.Fatalf("关闭失联 PLC: %v", err)
		}
	}

	timing := Timing{PollInterval: pollEvery, StateValidity: 3 * time.Second,
		CommTimeout: 300 * time.Millisecond}
	var pollers []*Poller
	for _, addr := range plcs {
		for unit := 1; unit <= unitsPerPLC; unit++ {
			pollers = append(pollers, newTestPoller(t, PollerConfig{
				Pool: pool, Endpoint: addr, UnitID: uint8(unit),
				Blocks: testBlocks(t, ClassGate, 1, 2), Timing: timing,
			}))
		}
	}
	healthyPollers := len(pollers)
	for _, addr := range offline {
		for unit := 1; unit <= unitsPerPLC; unit++ {
			pollers = append(pollers, newTestPoller(t, PollerConfig{
				Pool: pool, Endpoint: addr, UnitID: uint8(unit),
				Blocks: testBlocks(t, ClassGate, 1, 2), Timing: timing,
			}))
		}
	}

	// 健康控制通道：独立 PLC 上持续下发合法门命令，测量控制响应时延。
	controlPLC := newTestPLC(t)
	controlPLC.SetLatency(latency)
	control, err := pool.Conn(controlPLC.Addr(), 1)
	if err != nil {
		t.Fatalf("控制通道句柄: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var completed atomic.Int64
	for _, poller := range pollers {
		wg.Add(1)
		go func(p *Poller) {
			defer wg.Done()
			_ = p.Run(ctx)
			completed.Add(1)
		}(poller)
	}
	// 先停采集再关 PLC：避免用例提前失败时采集协程仍在重连，拖住测试 PLC 的关闭。
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		wg.Wait()
	}
	t.Cleanup(stop)

	var samples []time.Duration
	var writeErrors int
	deadline := time.Now().Add(runFor)
	for time.Now().Before(deadline) {
		start := time.Now()
		writeCtx, writeCancel := context.WithTimeout(ctx, 250*time.Millisecond)
		err := control.WriteSingle(writeCtx, 0x001B, CmdBit0)
		writeCancel()
		if err != nil {
			writeErrors++
			t.Logf("控制写失败: %v", err)
		}
		samples = append(samples, time.Since(start))
		time.Sleep(10 * time.Millisecond)
	}

	p50 := percentile(samples, 0.50)
	p95 := percentile(samples, 0.95)
	p99 := percentile(samples, 0.99)
	t.Logf("P-36 控制响应 样本=%d P50=%s P95=%s P99=%s 写入=%d 失败=%d",
		len(samples), p50, p95, p99, controlPLC.Stats().Writes, writeErrors)

	if writeErrors != 0 {
		t.Fatalf("健康端点控制写失败 %d 次，故障端点不应阻塞健康端点", writeErrors)
	}
	if p95 >= 250*time.Millisecond {
		t.Fatalf("健康控制响应 P95=%s，超过 250 ms 目标", p95)
	}

	// 连接有界：每台健康 PLC 恒定 1 条连接，总连接数等于 PLC 数。
	totalConns := 0
	for _, handle := range healthPLCs {
		conns := handle.stats()
		if conns != 1 {
			t.Fatalf("端点 %s 建了 %d 条连接，期望 1 条", handle.addr, conns)
		}
		totalConns += conns
	}
	if totalConns != plcCount {
		t.Fatalf("健康端点连接总数 %d，期望 %d", totalConns, plcCount)
	}
	if endpoints := pool.Endpoints(); len(endpoints) != plcCount+offlinePLCs+1 {
		t.Fatalf("连接池端点 %d 个，期望 %d（健康 + 失联 + 控制）",
			len(endpoints), plcCount+offlinePLCs+1)
	}

	// 采集节奏：健康设备持续成功且状态新鲜。必须在 cancel 之前采样，
	// 否则在途轮询会因 ctx 取消而置失效。
	for i := 0; i < healthyPollers; i++ {
		stats := pollers[i].Stats()
		if stats.Polls == 0 {
			t.Fatalf("健康设备 %d 轮询次数为 0", i)
		}
		if !stats.Valid || !pollers[i].Snapshot().Fresh {
			t.Fatalf("健康设备 %d 状态不新鲜：valid=%v", i, stats.Valid)
		}
	}

	// 失联端点设备在 2 s 内因串行重连只能处理有限的排队请求，其余仍在等待；
	// 先停止采集让排队请求按 ctx 返回，再统一断言失败与失效状态。
	stop()
	for i := healthyPollers; i < len(pollers); i++ {
		stats := pollers[i].Stats()
		if stats.Failures == 0 {
			t.Fatalf("失联端点设备 %d 未记录失败", i)
		}
		if stats.Valid {
			t.Fatalf("失联端点设备 %d 状态不应有效", i)
		}
	}
	if completed.Load() != int64(len(pollers)) {
		t.Fatalf("退出采集器 %d 个，期望 %d", completed.Load(), len(pollers))
	}
	t.Logf("P-36 设备=%d（健康 %d + 失联 %d） 端点数=%d 健康连接=%d 成功轮次=%d",
		len(pollers), healthyPollers, len(pollers)-healthyPollers,
		len(pool.Endpoints()), totalConns, sumPolls(pollers[:healthyPollers]))
}

// testplcHandle 保存端点地址与其连接数读取函数，避免规模用例持有具体 PLC 类型。
type testplcHandle struct {
	addr  string
	stats func() int
}

// sumPolls 汇总采集成功轮数。
func sumPolls(pollers []*Poller) uint64 {
	var total uint64
	for _, poller := range pollers {
		total += poller.Stats().Polls
	}
	return total
}
