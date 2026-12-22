package schedbench

// 基准夹具自测：固定种子可复现、三类争用夹具形状、短程闭环能完成任务、
// 未知策略组合显式报错。测试不依赖 PostgreSQL/MQTT。

import (
	"context"
	"reflect"
	"testing"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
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

// captureCharging 记录充电策略收到的输入，用于核对配置贯通（不参与业务决策）。
type captureCharging struct {
	got contract.ChargingInput
}

// Recommend 只保存输入并返回空结果，测试无需真实补电决策。
func (c *captureCharging) Recommend(_ context.Context, in contract.ChargingInput) (contract.ChargingResult, error) {
	c.got = in
	return contract.ChargingResult{}, nil
}

// TestChargingInputQuotaCapacity 充电轮次应把夹具配额容量随 ChargingInput 交给策略
// （缺省 1、显式 2），使 -quota-capacity 真正作用于策略而不只是夹具模型。
func TestChargingInputQuotaCapacity(t *testing.T) {
	cases := []struct {
		name string
		set  int
		want int32
	}{
		{name: "缺省", set: 0, want: 1},
		{name: "显式2", set: 2, want: 2},
	}
	for _, c := range cases {
		s, err := newSite(Config{Scenario: ScenarioCharger, Vehicles: 10, Seed: 1, QuotaCapacity: c.set}.withDefaults())
		if err != nil {
			t.Fatalf("%s: 构造充电场景失败: %v", c.name, err)
		}
		pol, err := newStrategies(BaselinePolicies())
		if err != nil {
			t.Fatalf("%s: 构造策略失败: %v", c.name, err)
		}
		cap := &captureCharging{}
		pol.charging = cap
		s.chargingRound(pol, &runMetrics{})
		if len(cap.got.Chargers) != len(s.chargers) {
			t.Fatalf("%s: 充电策略应收到全部 %d 个桩位，实际 %d", c.name, len(s.chargers), len(cap.got.Chargers))
		}
		for _, cv := range cap.got.Chargers {
			if cv.PowerQuotaID != "quota-1" {
				t.Fatalf("%s: %s 应共享配额 quota-1，实际 %q", c.name, cv.ChargerID, cv.PowerQuotaID)
			}
			if cv.PowerQuotaCapacity != c.want {
				t.Fatalf("%s: %s 配额容量应传 %d，实际 %d", c.name, cv.ChargerID, c.want, cv.PowerQuotaCapacity)
			}
		}
	}
}

// TestChargingQuotaParallel 配额容量 2 时两台车可并行补电、第三台等待下一轮；
// 缺省容量 1 时只允许一台（容量贯通到策略判定与资源预约两层，AL21-04）。
func TestChargingQuotaParallel(t *testing.T) {
	cases := []struct {
		name string
		set  int
		want int
	}{
		{name: "缺省", set: 0, want: 1},
		{name: "容量2", set: 2, want: 2},
	}
	for _, c := range cases {
		s, err := newSite(Config{Scenario: ScenarioCharger, Vehicles: 4, Seed: 1, QuotaCapacity: c.set}.withDefaults())
		if err != nil {
			t.Fatalf("%s: 构造充电场景失败: %v", c.name, err)
		}
		for _, v := range s.vehicles {
			v.soc = 20 // 全部低于保留阈值，触发强制补电
		}
		pol, err := newStrategies(PolicySet{Name: "charging-main", Assignment: "baseline",
			Route: "baseline", Traffic: "baseline", Charging: "main"})
		if err != nil {
			t.Fatalf("%s: 构造策略失败: %v", c.name, err)
		}
		s.chargingRound(pol, &runMetrics{})
		charging := 0
		for _, v := range s.vehicles {
			if v.state == vehicleCharging {
				charging++
			}
		}
		if charging != c.want {
			t.Fatalf("%s: 应同时补电 %d 台，实际 %d", c.name, c.want, charging)
		}
		if got := len(s.resources["quota-1"].holders); got != c.want {
			t.Fatalf("%s: 配额实际占用应为 %d，实际 %d", c.name, c.want, got)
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
