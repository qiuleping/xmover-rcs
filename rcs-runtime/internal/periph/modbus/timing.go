package modbus

import (
	"time"
)

// Timing 是 D12-P2 的传输时序初值（24WCS §3.2）：状态轮询、等待动作、空闲与
// 通信超时、状态有效期、失联判断。现场按 PLC 能力与联锁周期调整，验收需验证适用性。
type Timing struct {
	CommTimeout    time.Duration // 单次请求通信超时
	PollInterval   time.Duration // 普通状态轮询间隔
	ActionInterval time.Duration // 等待动作时的反馈读取间隔
	IdleInterval   time.Duration // 空闲轮询间隔
	StateValidity  time.Duration // 状态有效期，过期即不可用于推进命令
	LostTimeout    time.Duration // 历史失联判断
}

// DefaultTiming 返回设计初值：轮询 500 ms、等待动作 250 ms、空闲 1 s、
// 通信超时 3 s、状态有效期 3 s、失联 15 s。
func DefaultTiming() Timing {
	return Timing{
		CommTimeout:    3 * time.Second,
		PollInterval:   500 * time.Millisecond,
		ActionInterval: 250 * time.Millisecond,
		IdleInterval:   time.Second,
		StateValidity:  3 * time.Second,
		LostTimeout:    15 * time.Second,
	}
}

// Backoff 返回第 attempt 次（从 1 开始）连接退避时长：1/2/4/5 秒，之后保持 5 秒上限。
func Backoff(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return time.Second
	case attempt == 2:
		return 2 * time.Second
	case attempt == 3:
		return 4 * time.Second
	}
	return 5 * time.Second
}

// Freshness 记录一次采集成功的时间与单调快照序号，用于判断状态能否推进命令
// （P-05：空缓存、过期采样、倒序采样都不成立 FRESH）。
type Freshness struct {
	// LastSuccessAt 是最近一次合法读成功的时间。
	LastSuccessAt time.Time
	// SnapshotSeq 是单调递增的快照序号。
	SnapshotSeq uint64
	// Valid 表示当前状态是否可用；解析错误、缺字、断线后为 false。
	Valid bool
}

// Observe 记录一次成功采集：序号必须递增且时间不得倒序，迟到或倒序样本返回 false
// 且不改变已有快照（迟到消息不推进当前命令）。
func (f *Freshness) Observe(at time.Time, seq uint64) bool {
	if seq <= f.SnapshotSeq {
		return false
	}
	if f.Valid && at.Before(f.LastSuccessAt) {
		return false
	}
	f.LastSuccessAt = at
	f.SnapshotSeq = seq
	f.Valid = true
	return true
}

// Invalidate 在解析错误、缺字、断线或重连时标记状态失效；保留序号与时间用于诊断，
// 但不再据旧缓存推进命令（重连必须先全量读）。
func (f *Freshness) Invalidate() {
	f.Valid = false
}

// Fresh 判断状态在 now 时点是否可用：必须有效且未超过 maxAge。
func (f *Freshness) Fresh(now time.Time, maxAge time.Duration) bool {
	if !f.Valid {
		return false
	}
	if maxAge <= 0 {
		return false
	}
	return now.Sub(f.LastSuccessAt) <= maxAge
}
