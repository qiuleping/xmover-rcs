package modbus

// D12-P2 采集调度：按 PlanReads 的块计划周期性读取一台 PLC 从站的状态（24WCS §3.2）。
//
// 采集语义与 timing.go 的 Freshness 严格对齐（P-03/P-05）：
//   - 一轮采集只有在全部块都读成功后才算一次成功采样，刷新 LastSuccessAt 并递增
//     快照序号；
//   - 任一块读失败立即判定本轮失败：置 Valid=false，但不改写 LastSuccessAt 与序号，
//     即“读失败不刷新采集成功时间”；
//   - 部分块成功不拼成快照，避免把重连前后、故障前后的寄存器混成一份状态；
//   - 断线重连后下一轮仍按完整块计划读取，天然满足“恢复后整轮重取快照”。
//
// 采集结果通过 Observer 交给上层落库/落观测（遥测、诊断与控制台），本包不直接依赖
// 数据库或 gRPC。

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Observer 接收每轮采集的终态（成功快照或失败），实现方可写遥测、落库或告警。
type Observer interface {
	ObservePoll(PollResult)
}

// ObserverFunc 把函数适配为 Observer。
type ObserverFunc func(PollResult)

// ObservePoll 实现 Observer。
func (f ObserverFunc) ObservePoll(r PollResult) { f(r) }

// SpanSample 是一个读取块的实际返回值。
type SpanSample struct {
	Start  uint16
	Words  uint16
	Values []uint16
}

// PollResult 是一轮采集的终态，供落库/观测与诊断使用。
type PollResult struct {
	Key      Key               // 设备身份（端点 + unitId）
	At       time.Time         // 本轮开始时间
	Seq      uint64            // 成功时的快照序号；失败时保持上一序号
	Spans    []SpanSample      // 已成功读到的块（失败时可能不完整，仅供诊断）
	Values   map[uint16]uint16 // 全量快照（仅成功时非空）
	Err      error             // 失败原因
	Failure  FailureKind       // 失败类别（§2.3/§2.4）
	Duration time.Duration     // 本轮耗时
	Fresh    bool              // 结束时状态是否可用于推进命令
}

// Snapshot 是采集层对外的最新状态快照。
type Snapshot struct {
	Values map[uint16]uint16 // 地址 → 寄存器值（0 基）
	Spans  []SpanSample      // 按块保留的读取结果
	Seq    uint64            // 快照序号，单调递增
	At     time.Time         // 最近一次成功采样开始时间
	Valid  bool              // 是否有效（失败后为 false）
	Fresh  bool              // 在查询时点是否仍在 StateValidity 内
}

// PollStats 是采集累计观测。
type PollStats struct {
	Polls         uint64    // 成功轮数
	Failures      uint64    // 失败轮数
	Seq           uint64    // 当前快照序号
	LastSuccessAt time.Time // 最近一次成功采样时间
	Valid         bool      // 当前状态是否有效
}

// PollerConfig 是一台设备的采集配置。
type PollerConfig struct {
	Pool        *Pool
	Endpoint    string
	UnitID      uint8
	Blocks      []Block
	PlanOptions PlanOptions
	Timing      Timing
	Observer    Observer
	// Now 可注入时钟，测试用于构造倒序采样与过期判定；默认为 time.Now。
	Now func() time.Time
}

// Poller 是一台设备的周期性采集器。同一 Poller 的 PollOnce/Run 不应并发调用，
// 但 Snapshot/Stats 可被其他 goroutine 并发读取。
type Poller struct {
	key      Key
	conn     *Conn
	timing   Timing
	plan     []Span
	observer Observer
	now      func() time.Time

	mu        sync.Mutex
	freshness Freshness
	seq       uint64
	snapshot  map[uint16]uint16
	spans     []SpanSample

	polls    atomic.Uint64
	failures atomic.Uint64
}

// NewPoller 生成读取计划并绑定设备连接句柄；块配置非法时在任何网络动作前失败。
func NewPoller(cfg PollerConfig) (*Poller, error) {
	if cfg.Pool == nil {
		return nil, fmt.Errorf("modbus: 采集计划缺少连接池")
	}
	plan, err := PlanReadsWithOptions(cfg.Blocks, cfg.PlanOptions)
	if err != nil {
		return nil, err
	}
	conn, err := cfg.Pool.Conn(cfg.Endpoint, cfg.UnitID)
	if err != nil {
		return nil, err
	}
	timing := cfg.Timing
	base := DefaultTiming()
	if timing.PollInterval <= 0 {
		timing.PollInterval = base.PollInterval
	}
	if timing.ActionInterval <= 0 {
		timing.ActionInterval = base.ActionInterval
	}
	if timing.IdleInterval <= 0 {
		timing.IdleInterval = base.IdleInterval
	}
	if timing.CommTimeout <= 0 {
		timing.CommTimeout = base.CommTimeout
	}
	if timing.StateValidity <= 0 {
		timing.StateValidity = base.StateValidity
	}
	if timing.LostTimeout <= 0 {
		timing.LostTimeout = base.LostTimeout
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Poller{
		key:      conn.Key(),
		conn:     conn,
		timing:   timing,
		plan:     plan,
		observer: cfg.Observer,
		now:      now,
		snapshot: make(map[uint16]uint16),
	}, nil
}

// Key 返回设备身份。
func (p *Poller) Key() Key { return p.key }

// Plan 返回读取块计划副本。
func (p *Poller) Plan() []Span {
	out := make([]Span, len(p.plan))
	for i, span := range p.plan {
		out[i] = Span{Start: span.Start, Words: span.Words, Classes: append([]Class(nil), span.Classes...)}
	}
	return out
}

// Interval 返回当前普通轮询间隔。
func (p *Poller) Interval() time.Duration { return p.timing.PollInterval }

// PollOnce 执行一轮完整采集：按计划顺序读取全部块，全部成功才刷新快照。
func (p *Poller) PollOnce(ctx context.Context) (PollResult, error) {
	start := p.now()
	values := make(map[uint16]uint16)
	samples := make([]SpanSample, 0, len(p.plan))
	for _, span := range p.plan {
		got, err := p.conn.ReadHolding(ctx, span.Start, span.Words)
		if err != nil {
			return p.fail(start, samples, err)
		}
		samples = append(samples, SpanSample{Start: span.Start, Words: span.Words, Values: got})
		for i, v := range got {
			values[span.Start+uint16(i)] = v
		}
	}
	at := p.now()
	p.mu.Lock()
	candidate := p.seq + 1
	if !p.freshness.Observe(at, candidate) {
		// 采样时间倒序：不推进命令，也不改写已有快照（P-05 迟到样本）。
		p.mu.Unlock()
		return p.fail(start, samples, ErrStaleSample)
	}
	p.seq = candidate
	seq := candidate
	p.snapshot = values
	p.spans = samples
	fresh := p.freshness.Fresh(at, p.timing.StateValidity)
	p.mu.Unlock()

	p.polls.Add(1)
	result := PollResult{
		Key: p.key, At: start, Seq: seq, Spans: cloneSpans(samples), Values: cloneRegisters(values),
		Duration: p.now().Sub(start), Fresh: fresh,
	}
	p.notify(result)
	return result, nil
}

// cloneRegisters 复制寄存器快照，避免观察方修改内部状态。
func cloneRegisters(values map[uint16]uint16) map[uint16]uint16 {
	out := make(map[uint16]uint16, len(values))
	for addr, value := range values {
		out[addr] = value
	}
	return out
}

// cloneSpans 复制分块样本。
func cloneSpans(samples []SpanSample) []SpanSample {
	out := make([]SpanSample, len(samples))
	for i, span := range samples {
		out[i] = SpanSample{Start: span.Start, Words: span.Words,
			Values: append([]uint16(nil), span.Values...)}
	}
	return out
}

// Run 按 PollInterval 周期采集，直到 ctx 结束；单轮失败不中止循环，
// 失败信息由 Observer 与 Stats 暴露。
func (p *Poller) Run(ctx context.Context) error {
	interval := p.timing.PollInterval
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		p.PollOnce(ctx)
		timer.Reset(interval)
	}
}

// Snapshot 返回最新快照副本；Fresh 按调用时点与 StateValidity 计算。
func (p *Poller) Snapshot() Snapshot {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	return Snapshot{
		Values: cloneRegisters(p.snapshot),
		Spans:  cloneSpans(p.spans),
		Seq:    p.freshness.SnapshotSeq,
		At:     p.freshness.LastSuccessAt,
		Valid:  p.freshness.Valid,
		Fresh:  p.freshness.Fresh(now, p.timing.StateValidity),
	}
}

// Freshness 返回采集新鲜度副本，供控制层按 StateValidity 判定。
func (p *Poller) Freshness() Freshness {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.freshness
}

// Stats 返回累计观测。
func (p *Poller) Stats() PollStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return PollStats{
		Polls:         p.polls.Load(),
		Failures:      p.failures.Load(),
		Seq:           p.freshness.SnapshotSeq,
		LastSuccessAt: p.freshness.LastSuccessAt,
		Valid:         p.freshness.Valid,
	}
}

// fail 记录一轮失败：置状态失效但不改写成功时间与序号。
func (p *Poller) fail(start time.Time, samples []SpanSample, err error) (PollResult, error) {
	p.failures.Add(1)
	p.mu.Lock()
	p.freshness.Invalidate()
	seq := p.freshness.SnapshotSeq
	p.mu.Unlock()
	result := PollResult{
		Key: p.key, At: start, Seq: seq, Spans: samples, Err: err,
		Failure: Classify(err), Duration: p.now().Sub(start),
	}
	p.notify(result)
	return result, err
}

// notify 把终态交给观察方；不向调用方传播观察方故障。
func (p *Poller) notify(result PollResult) {
	if p.observer != nil {
		p.observer.ObservePoll(result)
	}
}
