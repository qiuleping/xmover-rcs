package schedbench

// 基准夹具自测：固定种子可复现、三类争用夹具形状、短程闭环能完成任务、
// 未知策略组合显式报错。测试不依赖 PostgreSQL/MQTT。

import (
	"reflect"
	"testing"
	"time"
)

// TestRunDeterministic 固定种子重复运行应得到完全一致的业务指标。
func TestRunDeterministic(t *testing.T) {
	cfg := Config{
		Scenario: ScenarioHotspot, Vehicles: 10, Seed: 20261218,
		Warmup: 10 * time.Second, Duration: time.Minute, Tick: 500 * time.Millisecond,
		Policy: BaselinePolicies(),
	}
	a, err := Run(cfg)
	if err != nil {
		t.Fatalf("首次运行失败: %v", err)
	}
	b, err := Run(cfg)
	if err != nil {
		t.Fatalf("重复运行失败: %v", err)
	}
	// 策略耗时是真实墙钟，允许不同；其余业务指标必须一致。
	a.PolicyMsPerCall, b.PolicyMsPerCall = nil, nil
	a.ElapsedSeconds, b.ElapsedSeconds = 0, 0
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("固定种子结果不一致:\n%+v\n%+v", a, b)
	}
}

// TestScenarioFixtures 三类争用夹具应包含对应的容量 1 瓶颈资源。
func TestScenarioFixtures(t *testing.T) {
	elev, err := newSite(Config{Scenario: ScenarioElevator, Vehicles: 10, Seed: 1}.withDefaults())
	if err != nil {
		t.Fatalf("构造电梯场景失败: %v", err)
	}
	if r := elev.resources["lift-1"]; r == nil || r.capacity != 1 || r.class != classLift {
		t.Fatalf("电梯夹具应含容量 1 的 lift-1: %+v", r)
	}

	charger, err := newSite(Config{Scenario: ScenarioCharger, Vehicles: 10, Seed: 1}.withDefaults())
	if err != nil {
		t.Fatalf("构造充电场景失败: %v", err)
	}
	if len(charger.chargers) != 4 {
		t.Fatalf("充电场景应有 4 个桩位，实际 %d", len(charger.chargers))
	}
	if q := charger.resources["quota-1"]; q == nil || q.capacity != 1 || q.class != classQuota {
		t.Fatalf("充电场景应有容量 1 的共享配额: %+v", q)
	}

	hot, err := newSite(Config{Scenario: ScenarioHotspot, Vehicles: 10, Seed: 1}.withDefaults())
	if err != nil {
		t.Fatalf("构造热点场景失败: %v", err)
	}
	if len(hot.stations) != 4 {
		t.Fatalf("热点场景应有 4 个工位，实际 %d", len(hot.stations))
	}
	narrow := 0
	for _, r := range hot.resources {
		if r.class == classHotspot && r.capacity == 1 {
			narrow++
		}
	}
	if narrow == 0 {
		t.Fatalf("热点场景应存在容量 1 的窄道资源")
	}
}

// TestShortRunCompletes 短程闭环应产生到达、完成与可量化的 P95。
func TestShortRunCompletes(t *testing.T) {
	res, err := Run(Config{
		Scenario: ScenarioHotspot, Vehicles: 10, Seed: 20261218,
		Warmup: 20 * time.Second, Duration: 2 * time.Minute, Tick: 500 * time.Millisecond,
		Policy: BaselinePolicies(),
	})
	if err != nil {
		t.Fatalf("短程运行失败: %v", err)
	}
	if res.Arrivals == 0 {
		t.Fatalf("短程运行应有任务到达")
	}
	if res.Completed == 0 {
		t.Fatalf("短程运行应完成任务")
	}
	if res.P95Seconds <= 0 {
		t.Fatalf("完成时延 P95 应大于 0: %+v", res)
	}
	if res.BottleneckClass == "" {
		t.Fatalf("应识别瓶颈资源类别: %+v", res.UtilizationByClass)
	}
}

// TestUnknownPolicyRejected 未知策略组合必须显式报错，不能静默退回基线。
func TestUnknownPolicyRejected(t *testing.T) {
	if _, err := NamedPolicySet("no-such-policy"); err == nil {
		t.Fatalf("未知策略组合应报错")
	}
	if _, err := newStrategies(PolicySet{Name: "x", Assignment: "x", Route: "baseline", Traffic: "baseline", Charging: "baseline"}); err == nil {
		t.Fatalf("未知任务分配策略应报错")
	}
}

// TestQuotaCapacityWired charger 夹具的共享供电配额容量应随配置贯通，缺省保持 1。
func TestQuotaCapacityWired(t *testing.T) {
	cases := []struct {
		name     string
		set      int
		expected int
	}{
		{name: "缺省", set: 0, expected: 1},
		{name: "显式1", set: 1, expected: 1},
		{name: "显式4", set: 4, expected: 4},
	}
	for _, c := range cases {
		s, err := newSite(Config{Scenario: ScenarioCharger, Vehicles: 10, Seed: 1, QuotaCapacity: c.set}.withDefaults())
		if err != nil {
			t.Fatalf("%s: 构造充电场景失败: %v", c.name, err)
		}
		q := s.resources["quota-1"]
		if q == nil || q.class != classQuota || q.capacity != c.expected {
			t.Fatalf("%s: 供电配额容量应为 %d，实际 %+v", c.name, c.expected, q)
		}
		if got := s.fixtureSummary()["quotaCapacity"]; got != c.expected {
			t.Fatalf("%s: 夹具摘要应记录配额容量 %d，实际 %v", c.name, c.expected, got)
		}
	}
}

// TestPercentile 最近秩百分位：1..100 的 P95 应为 95。
func TestPercentile(t *testing.T) {
	var samples []time.Duration
	for i := 1; i <= 100; i++ {
		samples = append(samples, time.Duration(i)*time.Second)
	}
	if got := percentile(samples, 0.95); got != 95*time.Second {
		t.Fatalf("P95 应为 95s，实际 %v", got)
	}
	if got := percentile(nil, 0.95); got != 0 {
		t.Fatalf("空样本应返回 0，实际 %v", got)
	}
}
