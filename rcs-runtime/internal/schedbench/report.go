package schedbench

// 基准结果与报告渲染：JSON 证据保留全部档位/策略组合，Markdown 表格便于评审。

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Result 是单个场景 × 车数 × 策略组合的基准结果。
type Result struct {
	Scenario  string    `json:"scenario"`
	Vehicles  int       `json:"vehicles"`
	Seed      int64     `json:"seed"`
	Policy    PolicySet `json:"policy"`
	Arrivals  int       `json:"arrivals"`
	Completed int       `json:"completed"`
	Rejected  int       `json:"rejected"`

	ThroughputPerMin float64 `json:"throughputPerMin"`
	P50Seconds       float64 `json:"p50Seconds"`
	P95Seconds       float64 `json:"p95Seconds"`
	P99Seconds       float64 `json:"p99Seconds"`

	WaitTimeouts     int `json:"waitTimeouts"`
	DeadlockDetected int `json:"deadlockDetected"`
	DeadlockResolved int `json:"deadlockResolved"`
	Failures         int `json:"failures"`
	Retries          int `json:"retries"`
	PolicyErrors     int `json:"policyErrors"`
	QueueMax         int `json:"queueMax"`

	Utilization           float64            `json:"utilization"`
	UtilizationByClass    map[string]float64 `json:"utilizationByClass"`
	BottleneckClass       string             `json:"bottleneckClass"`
	BottleneckUtilization float64            `json:"bottleneckUtilization"`
	PolicyMsPerCall       map[string]float64 `json:"policyMsPerCall"`
	PolicyCalls           map[string]int     `json:"policyCalls"`
	Fixture               map[string]any     `json:"fixture"`
	ElapsedSeconds        float64            `json:"elapsedSeconds"`
}

// Report 是完整结果文件。
type Report struct {
	GeneratedFor string   `json:"generatedFor"`
	Note         string   `json:"note"`
	Results      []Result `json:"results"`
}

// result 把站点指标与策略统计汇总为 Result。
func (s *site) result(pol *strategies, m *runMetrics) Result {
	lat := append([]time.Duration(nil), m.latencies...)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	dur := s.cfg.Duration
	res := Result{
		Scenario: s.cfg.Scenario, Vehicles: s.cfg.Vehicles, Seed: s.cfg.Seed,
		Policy: s.cfg.Policy, Arrivals: m.arrivals, Completed: len(lat),
		Rejected: m.rejected, WaitTimeouts: m.waitTimeouts,
		DeadlockDetected: m.deadlockDetected, DeadlockResolved: m.deadlockResolved,
		Failures: m.failures, Retries: m.retries, PolicyErrors: m.policyErrors,
		QueueMax: m.queueMax, Fixture: s.fixtureSummary(),
		UtilizationByClass: make(map[string]float64),
		PolicyMsPerCall:    make(map[string]float64),
		PolicyCalls:        make(map[string]int),
	}
	if dur > 0 {
		res.ThroughputPerMin = float64(len(lat)) / dur.Minutes()
	}
	res.P50Seconds = percentile(lat, 0.50).Seconds()
	res.P95Seconds = percentile(lat, 0.95).Seconds()
	res.P99Seconds = percentile(lat, 0.99).Seconds()

	var busy time.Duration
	var capacity int
	for id, d := range s.busyByResource {
		busy += d
		if r := s.resources[id]; r != nil {
			capacity += r.capacity
		}
	}
	if capacity > 0 && dur > 0 {
		res.Utilization = float64(busy) / float64(capacity) / float64(dur)
	}
	for class, d := range s.busyByClass {
		cap := s.capacityByClass[class]
		if cap > 0 && dur > 0 {
			res.UtilizationByClass[class] = float64(d) / float64(cap) / float64(dur)
		}
	}
	// 瓶颈利用率：工位/热点/电梯/桩位/配额中最高的一类，避免大量空闲路段稀释结论。
	for _, class := range []string{classStation, classHotspot, classLift, classCharger, classQuota} {
		if u := res.UtilizationByClass[class]; u > res.BottleneckUtilization {
			res.BottleneckUtilization = u
			res.BottleneckClass = class
		}
	}
	if res.BottleneckClass == "" {
		for class, u := range res.UtilizationByClass {
			if u > res.BottleneckUtilization {
				res.BottleneckUtilization = u
				res.BottleneckClass = class
			}
		}
	}
	for kind, st := range pol.stats {
		if st.Calls > 0 {
			res.PolicyMsPerCall[kind] = float64(st.Total.Microseconds()) / 1000.0 / float64(st.Calls)
		}
		res.PolicyCalls[kind] = st.Calls
	}
	return res
}

// percentile 返回最近秩百分位；空样本返回 0。
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted))*p+0.999999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// WriteJSON 把结果写入文件（缩进 JSON，便于 diff）。
func WriteJSON(path string, r Report) error {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o644)
}

// RenderMarkdown 生成按场景分组的完整结果表。
func RenderMarkdown(r Report) string {
	var b strings.Builder
	b.WriteString("# 调度容量与争用基准原始结果\n\n")
	b.WriteString("> " + r.Note + "\n\n")
	for _, scenario := range scenariosIn(r.Results) {
		b.WriteString("## " + scenario + "\n\n")
		b.WriteString("| 车数 | 策略组合 | 吞吐(任务/min) | P95(s) | P99(s) | 等待超时 | 死锁检测/解除 | 失败 | 重试 | 瓶颈资源/利用率 |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, res := range resultsFor(r.Results, scenario) {
			b.WriteString(fmt.Sprintf("| %d | %s | %.2f | %.1f | %.1f | %d | %d/%d | %d | %d | %s/%.1f%% |\n",
				res.Vehicles, res.Policy.Name, res.ThroughputPerMin,
				res.P95Seconds, res.P99Seconds, res.WaitTimeouts,
				res.DeadlockDetected, res.DeadlockResolved,
				res.Failures, res.Retries, res.BottleneckClass, res.BottleneckUtilization*100))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// scenariosIn 返回结果中出现的场景（稳定顺序）。
func scenariosIn(results []Result) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range results {
		if !seen[r.Scenario] {
			seen[r.Scenario] = true
			out = append(out, r.Scenario)
		}
	}
	sort.Strings(out)
	return out
}

// resultsFor 返回指定场景的结果（保持输入顺序：车数升序、策略组合固定）。
func resultsFor(results []Result, scenario string) []Result {
	var out []Result
	for _, r := range results {
		if r.Scenario == scenario {
			out = append(out, r)
		}
	}
	return out
}
