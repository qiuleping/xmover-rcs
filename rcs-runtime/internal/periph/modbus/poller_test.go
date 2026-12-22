package modbus

// D12-P2 采集调度单测：验证按 PlanReads 块计划周期读取、状态落观测、
// 读失败不刷新成功时间（P-03）、部分失败不拼快照、断线恢复后整轮重取（P-05/P-08）。

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// testTiming 是单测用的短周期参数，状态有效期留足余量。
func testTiming() Timing {
	return Timing{
		PollInterval:   10 * time.Millisecond,
		ActionInterval: 5 * time.Millisecond,
		IdleInterval:   20 * time.Millisecond,
		StateValidity:  time.Second,
		LostTimeout:    2 * time.Second,
	}
}

// testBlocks 生成指定类别与通道的设备块。
func testBlocks(t *testing.T, class Class, channels ...int) []Block {
	t.Helper()
	blocks := make([]Block, 0, len(channels))
	for _, channel := range channels {
		block, err := BlockFor(class, channel)
		if err != nil {
			t.Fatalf("%s 通道 %d: %v", class, channel, err)
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// newTestPoller 构造采集器。
func newTestPoller(t *testing.T, cfg PollerConfig) *Poller {
	t.Helper()
	poller, err := NewPoller(cfg)
	if err != nil {
		t.Fatalf("构造采集器: %v", err)
	}
	return poller
}

// TestPollerPlanAndSnapshot 覆盖按 PlanReads 合并后的块计划读取与快照落观测。
func TestPollerPlanAndSnapshot(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{0x0004, 0x0001, 0x0000, 0x0002})
	pool := newTestPool(t)

	var mu sync.Mutex
	var results []PollResult
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1,
		Blocks:   testBlocks(t, ClassGate, 1, 2),
		Timing:   testTiming(),
		Observer: ObserverFunc(func(r PollResult) { mu.Lock(); results = append(results, r); mu.Unlock() }),
	})
	if poller.Key() != (Key{Endpoint: plc.Addr(), UnitID: 1}) {
		t.Fatalf("采集器身份 %+v", poller.Key())
	}
	if poller.Interval() != testTiming().PollInterval {
		t.Fatalf("轮询间隔 %s", poller.Interval())
	}
	plan := poller.Plan()
	if len(plan) != 1 || plan[0].Start != 0x001A || plan[0].Words != 4 {
		t.Fatalf("读取计划 %+v，期望门 1–2 合并为 0x001A/4 字", plan)
	}
	result, err := poller.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("首轮采集: %v", err)
	}
	if result.Seq != 1 || !result.Fresh {
		t.Fatalf("首轮结果 seq=%d fresh=%v", result.Seq, result.Fresh)
	}
	snapshot := poller.Snapshot()
	if !snapshot.Valid || !snapshot.Fresh || snapshot.Seq != 1 {
		t.Fatalf("快照 valid=%v fresh=%v seq=%d", snapshot.Valid, snapshot.Fresh, snapshot.Seq)
	}
	if len(snapshot.Spans) != 1 || !slices.Equal(snapshot.Spans[0].Values, []uint16{4, 1, 0, 2}) {
		t.Fatalf("快照分块 %+v", snapshot.Spans)
	}
	if snapshot.Values[0x001A] != 4 || snapshot.Values[0x001D] != 2 {
		t.Fatalf("快照地址映射 %v", snapshot.Values)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(results) != 1 || results[0].Err != nil || results[0].Values[0x001C] != 0 {
		t.Fatalf("观察结果 %+v", results)
	}
}

// TestPollerFailureKeepsSuccessTime 覆盖 P-03/P-05：读失败置状态失效，但不刷新
// 采集成功时间、不递增序号；恢复后序号继续单调递增。
func TestPollerFailureKeepsSuccessTime(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{0x0004, 0x0001})
	pool := newTestPool(t)
	clock := time.Unix(1_000_000, 0)
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1,
		Blocks: testBlocks(t, ClassGate, 1),
		Timing: testTiming(),
		Now:    func() time.Time { return clock },
	})

	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("首轮采集: %v", err)
	}
	first := poller.Stats()
	if !first.Valid || first.Seq != 1 || !first.LastSuccessAt.Equal(clock) {
		t.Fatalf("首轮统计 %+v", first)
	}

	clock = clock.Add(time.Second)
	plc.SetException(1, byte(ExcServerDeviceFailure))
	if _, err := poller.PollOnce(context.Background()); !errors.Is(err, ErrExceptionResponse) {
		t.Fatalf("异常响应应失败，得到 %v", err)
	}
	failed := poller.Stats()
	if failed.Valid {
		t.Fatalf("读失败后状态应失效")
	}
	if failed.Seq != 1 {
		t.Fatalf("读失败后序号 %d，期望保持 1", failed.Seq)
	}
	if !failed.LastSuccessAt.Equal(first.LastSuccessAt) {
		t.Fatalf("读失败刷新了成功时间：前 %v 后 %v", first.LastSuccessAt, failed.LastSuccessAt)
	}
	if snapshot := poller.Snapshot(); snapshot.Fresh || snapshot.Seq != 1 {
		t.Fatalf("失败后快照 fresh=%v seq=%d", snapshot.Fresh, snapshot.Seq)
	}

	clock = clock.Add(time.Second)
	plc.SetException(1, 0)
	result, err := poller.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("恢复采集: %v", err)
	}
	if result.Seq != 2 || !result.Fresh {
		t.Fatalf("恢复后 seq=%d fresh=%v", result.Seq, result.Fresh)
	}
	if got := poller.Stats(); !got.LastSuccessAt.Equal(clock) {
		t.Fatalf("恢复后成功时间 %v，期望 %v", got.LastSuccessAt, clock)
	}
}

// TestPollerGapSplitsReads 覆盖有间隙的块必须拆读。
func TestPollerGapSplitsReads(t *testing.T) {
	plc := newTestPLC(t)
	pool := newTestPool(t)
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1,
		Blocks: append(testBlocks(t, ClassGate, 1), testBlocks(t, ClassDrumline, 1)...),
		Timing: testTiming(),
	})
	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("采集: %v", err)
	}
	records := plc.Requests()
	if len(records) != 2 || records[0].Start != 0x001A || records[1].Start != 0x003B {
		t.Fatalf("请求 %+v，期望按 0x1A、0x3B 拆读", records)
	}
	if len(poller.Plan()) != 2 {
		t.Fatalf("计划 %+v", poller.Plan())
	}
}

// TestPollerPartialFailureKeepsPreviousSnapshot 覆盖部分块失败不拼快照：
// 先成功建立快照，再让第二块异常、第一块数值变化，失败轮不得把新值写进快照。
func TestPollerPartialFailureKeepsPreviousSnapshot(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{1, 2})
	plc.SetRegisters(1, 0x002C, []uint16{3, 4})
	pool := newTestPool(t)
	blocks := append(testBlocks(t, ClassGate, 1), testBlocks(t, ClassGate, 10)...)
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1, Blocks: blocks, Timing: testTiming(),
	})
	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("首轮采集: %v", err)
	}
	plc.SetRegisters(1, 0x001A, []uint16{9, 9})
	plc.SetAddressException(1, 0x002C, 0x002D, byte(ExcServerDeviceFailure))
	if _, err := poller.PollOnce(context.Background()); err == nil {
		t.Fatalf("第二块异常应导致整轮失败")
	}
	snapshot := poller.Snapshot()
	if freshness := poller.Freshness(); freshness.Valid || freshness.SnapshotSeq != 1 {
		t.Fatalf("新鲜度副本 %+v", freshness)
	}
	if snapshot.Valid || snapshot.Fresh {
		t.Fatalf("失败轮后快照不应有效")
	}
	if snapshot.Values[0x001A] != 1 {
		t.Fatalf("失败轮把第一块新值 %d 混入快照，期望保留 1", snapshot.Values[0x001A])
	}
	if snapshot.Values[0x002C] != 3 {
		t.Fatalf("失败轮改写了第二块 %d", snapshot.Values[0x002C])
	}

	plc.SetAddressException(1, 0x002C, 0x002D, 0)
	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("恢复采集: %v", err)
	}
	if got := poller.Snapshot().Values[0x001A]; got != 9 {
		t.Fatalf("恢复后未刷新第一块：%d", got)
	}
}

// TestPollerReconnectRefetchesFullPlan 覆盖断线恢复后整轮重取快照：失败轮之后
// 下一轮必须按完整块计划重新读取，不能沿用旧值。
func TestPollerReconnectRefetchesFullPlan(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{1, 2})
	plc.SetRegisters(1, 0x002C, []uint16{3, 4})
	pool := newTestPool(t)
	blocks := append(testBlocks(t, ClassGate, 1), testBlocks(t, ClassGate, 10)...)
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1, Blocks: blocks,
		Timing: Timing{PollInterval: 10 * time.Millisecond, StateValidity: time.Second,
			CommTimeout: 200 * time.Millisecond},
	})
	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("首轮采集: %v", err)
	}
	plc.SetRegisters(1, 0x001A, []uint16{7, 8})
	plc.SetRegisters(1, 0x002C, []uint16{9, 10})
	plc.DropConnections()
	if _, err := poller.PollOnce(context.Background()); err == nil {
		t.Fatalf("断链后本轮应失败")
	}
	result, err := poller.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("重连后采集: %v", err)
	}
	if result.Seq != 2 {
		t.Fatalf("重连后序号 %d，期望 2", result.Seq)
	}
	values := poller.Snapshot().Values
	if values[0x001A] != 7 || values[0x002D] != 10 {
		t.Fatalf("重连后快照 %v，期望两块都已刷新", values)
	}
	records := plc.Requests()
	if len(records) < 4 {
		t.Fatalf("请求记录不足：%d", len(records))
	}
	last := records[len(records)-2:]
	if last[0].Start != 0x001A || last[1].Start != 0x002C {
		t.Fatalf("重连后未按完整计划重取：%+v", last)
	}
}

// TestPollerStaleClock 覆盖倒序采样：不推进序号、不改写既有快照。
func TestPollerStaleClock(t *testing.T) {
	plc := newTestPLC(t)
	pool := newTestPool(t)
	clock := time.Unix(2_000_000, 0)
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1,
		Blocks: testBlocks(t, ClassGate, 1), Timing: testTiming(),
		Now: func() time.Time { return clock },
	})
	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("首轮采集: %v", err)
	}
	clock = clock.Add(-time.Second)
	if _, err := poller.PollOnce(context.Background()); !errors.Is(err, ErrStaleSample) {
		t.Fatalf("倒序采样应报 ErrStaleSample，得到 %v", err)
	}
	if stats := poller.Stats(); stats.Seq != 1 || !stats.LastSuccessAt.Equal(clock.Add(time.Second)) {
		t.Fatalf("倒序采样改写了统计：%+v", stats)
	}
}

// TestPollerRunPeriodic 覆盖周期轮询：按 PollInterval 反复采集，值变化可见，
// ctx 结束后退出。
func TestPollerRunPeriodic(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{0, 1})
	pool := newTestPool(t)
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1,
		Blocks: testBlocks(t, ClassGate, 1),
		Timing: Timing{PollInterval: 10 * time.Millisecond, StateValidity: time.Second,
			CommTimeout: 200 * time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()

	waitFor(t, 2*time.Second, func() bool { return poller.Stats().Polls >= 2 })
	plc.SetRegisters(1, 0x001A, []uint16{5, 6})
	waitFor(t, 2*time.Second, func() bool { return poller.Snapshot().Values[0x001A] == 5 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run 退出错误 %v，期望 context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run 未在 ctx 结束后退出")
	}
}

// TestPollerObserverRecordsFailure 覆盖失败轮也落观测，且带失败类别与原因。
func TestPollerObserverRecordsFailure(t *testing.T) {
	plc := newTestPLC(t)
	pool := newTestPool(t)
	var mu sync.Mutex
	var results []PollResult
	poller := newTestPoller(t, PollerConfig{
		Pool: pool, Endpoint: plc.Addr(), UnitID: 1,
		Blocks: testBlocks(t, ClassGate, 1), Timing: testTiming(),
		Observer: ObserverFunc(func(r PollResult) { mu.Lock(); results = append(results, r); mu.Unlock() }),
	})
	if _, err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("首轮采集: %v", err)
	}
	plc.SetException(1, byte(ExcServerDeviceBusy))
	if _, err := poller.PollOnce(context.Background()); err == nil {
		t.Fatalf("设备忙应失败")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(results) != 2 {
		t.Fatalf("观察结果 %d 条，期望 2", len(results))
	}
	if results[0].Fresh != true || results[0].Values == nil {
		t.Fatalf("成功结果 %+v", results[0])
	}
	if results[1].Err == nil || results[1].Failure != FailureBusy {
		t.Fatalf("失败结果 %+v，期望 FailureBusy", results[1])
	}
	if got := ReasonCode(results[1].Err); got != "DEVICE_NOT_READY" {
		t.Fatalf("设备忙原因码 %q", got)
	}
}

// TestNewPollerRejectsBadPlan 覆盖配置错误在任何网络动作前失败。
func TestNewPollerRejectsBadPlan(t *testing.T) {
	plc := newTestPLC(t)
	pool := newTestPool(t)
	if _, err := NewPoller(PollerConfig{Endpoint: plc.Addr(), UnitID: 1,
		Blocks: testBlocks(t, ClassGate, 1)}); err == nil {
		t.Fatalf("缺少连接池应失败")
	}
	if _, err := NewPoller(PollerConfig{Pool: pool, Endpoint: plc.Addr(), UnitID: 1}); !errors.Is(err, ErrNoBlocks) {
		t.Fatalf("空块计划应报 ErrNoBlocks，得到 %v", err)
	}
	if _, err := NewPoller(PollerConfig{Pool: pool, UnitID: 1,
		Blocks: testBlocks(t, ClassGate, 1)}); !errors.Is(err, ErrEmptyEndpoint) {
		t.Fatalf("空端点应报 ErrEmptyEndpoint，得到 %v", err)
	}
	if conns := plc.Stats().Connections; conns != 0 {
		t.Fatalf("配置失败不应建链，实际 %d 条", conns)
	}
}
