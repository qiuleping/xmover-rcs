package periph

// 有界遥测存储与诊断查询（08契约 §7）：单批上限与存储容量约束，拥塞时
// 合并/丢弃；查询按对象、指标与时间范围分页，暴露最新样本时间与窗口
// 完整性标记（旧样本被丢弃时 incomplete）。

import (
	"sort"
	"sync"
	"time"
)

// sample 是一条遥测样本。
type sample struct {
	subjectID  string
	metricName string
	at         time.Time
	value      float64
	labels     map[string]string
}

// TelemetryStore 是有界环形遥测存储（站点内按对象/指标索引最新样本）。
type TelemetryStore struct {
	mu       sync.Mutex
	capacity int
	ring     []sample
	latest   map[string]sample // key = subjectID|metricName → 最新样本
	minAt    time.Time         // 窗口内最早样本（完整性判定）
}

// NewTelemetryStore 构造有界遥测存储。
func NewTelemetryStore(capacity int) *TelemetryStore {
	return &TelemetryStore{
		capacity: capacity,
		latest:   make(map[string]sample),
	}
}

// Add 写入批量样本：容量满时覆盖最旧样本（合并丢弃），返回接受与丢弃数量。
func (s *TelemetryStore) Add(batch []sample) (accepted, dropped int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sp := range batch {
		// 环形覆盖：超出容量丢弃最旧样本。
		if len(s.ring) >= s.capacity {
			old := s.ring[0]
			s.ring = append(s.ring[1:], sp)
			if !s.minAt.IsZero() && old.at.Equal(s.minAt) {
				s.minAt = s.ring[0].at // 窗口起点跟随最旧样本
			}
		} else {
			if len(s.ring) == 0 || sp.at.Before(s.minAt) {
				s.minAt = sp.at
			}
			s.ring = append(s.ring, sp)
		}
		key := sp.subjectID + "|" + sp.metricName
		s.latest[key] = sp
		accepted++
	}
	return accepted, len(batch) - accepted
}

// Query 按对象、指标与时间范围查询样本，返回完整性标记与最新样本时间。
// from 早于窗口起点（历史样本已被丢弃）时 incomplete=true。
func (s *TelemetryStore) Query(subjectID, metricName string, from, to time.Time,
	limit int, after time.Time) (samples []sample, incomplete bool, lastAt *time.Time, next time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := 0
	for _, sp := range s.ring {
		if sp.subjectID != subjectID || sp.metricName != metricName {
			continue
		}
		// 时间范围：零值端点不限制（from 早于窗口起点由 incomplete 表达）。
		if !from.IsZero() && sp.at.Before(from) {
			continue
		}
		if !to.IsZero() && sp.at.After(to) {
			continue
		}
		if !after.IsZero() && !sp.at.After(after) {
			continue // 分页游标：仅返回游标之后的样本
		}
		samples = append(samples, sp)
		seen++
		if limit > 0 && seen >= limit {
			next = sp.at.Add(time.Nanosecond)
			break
		}
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].at.Before(samples[j].at) })
	if !s.minAt.IsZero() && from.Before(s.minAt) {
		incomplete = true
	}
	key := subjectID + "|" + metricName
	if latest, ok := s.latest[key]; ok {
		t := latest.at
		lastAt = &t
	}
	return samples, incomplete, lastAt, next
}
