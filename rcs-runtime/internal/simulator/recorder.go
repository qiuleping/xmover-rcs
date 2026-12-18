// Package simulator 实现独立仿真器（D07）：WMS 驱动与回调接收端、
// VDA 5050 2.1.0/3.0.1 与 XMover EP 2.0.0 MQTT 车辆、门/电梯/滚筒线/充电桩模拟。
//
// 全部消息、状态与物理动作通过固定种子记录，同一种子下可按相同顺序重放
// 重复消息、乱序、执行后丢回执、断网、电梯卡住与桩故障等场景。
package simulator

import (
	"math/rand"
	"sort"
	"sync"
)

// Recorder 以固定种子初始化随机源，并记录可重放事件与计数。
// 计数键统一为 "kind:subject"，便于按类型与对象汇总。
type Recorder struct {
	mu      sync.Mutex
	rng     *rand.Rand
	seq     uint64
	records []Record
	counts  map[string]int64
}

// Record 是仿真器的一条事件记录，全局序号唯一。
type Record struct {
	Seq     uint64 `json:"seq"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
}

// NewRecorder 创建固定种子记录器。
func NewRecorder(seed int64) *Recorder {
	return &Recorder{
		rng:    rand.New(rand.NewSource(seed)),
		counts: make(map[string]int64),
	}
}

// Record 记录一条事件，返回递增序号（与消息/动作计数互斥）。
func (r *Recorder) Record(kind, subject, detail string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.records = append(r.records, Record{Seq: r.seq, Kind: kind, Subject: subject, Detail: detail})
	return r.seq
}

// Bump 递增计数并返回新值。
func (r *Recorder) Bump(kind, subject string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := kind + ":" + subject
	r.counts[key]++
	return r.counts[key]
}

// Count 返回计数；不存在时为零。
func (r *Recorder) Count(kind, subject string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[kind+":"+subject]
}

// Counts 返回全部计数副本。
func (r *Recorder) Counts() map[string]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int64, len(r.counts))
	for k, v := range r.counts {
		out[k] = v
	}
	return out
}

// Records 返回全部事件记录副本（按序号排序）。
func (r *Recorder) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Record, len(r.records))
	copy(out, r.records)
	return out
}

// RandIntn 从固定种子随机源抽取 [0,n)，供场景时序与取值使用，保证可重放。
func (r *Recorder) RandIntn(n int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 {
		return 0
	}
	return r.rng.Intn(n)
}

// SumCount 汇总全部计数：prefix+":" 开头的键求和。
func (r *Recorder) SumCount(prefix string) int64 {
	var sum int64
	for k, v := range r.Counts() {
		if len(k) >= len(prefix)+1 && k[:len(prefix)] == prefix && k[len(prefix)] == ':' {
			sum += v
		}
	}
	return sum
}

// SortedKeys 返回全部记录中 kind 去重后的排序列表（供确定性比较）。
func (r *Recorder) SortedKeys() []string {
	seen := make(map[string]bool)
	for _, rec := range r.Records() {
		seen[rec.Kind+"|"+rec.Subject] = true
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
