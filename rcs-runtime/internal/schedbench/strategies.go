package schedbench

// 四类策略组合：baseline 使用内置基线，main 使用当前主策略。
// 基准只调用 core/policy 内已注册实现，不修改策略代码；每类可单独切换，
// 用于隔离“任务分配 / 路径规划 / 交通管制 / 充电策略”的差异。

import (
	"context"
	"fmt"
	"time"

	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
)

// 策略预算：与 core 默认单次策略调用预算一致。
const policyBudget = 200 * time.Millisecond

// BaselinePolicies 返回四类均使用基线的组合。
func BaselinePolicies() PolicySet {
	return PolicySet{Name: "baseline", Assignment: "baseline", Route: "baseline", Traffic: "baseline", Charging: "baseline"}
}

// AllMainPolicies 返回四类均使用主策略的组合。
func AllMainPolicies() PolicySet {
	return PolicySet{Name: "all-main", Assignment: "main", Route: "main", Traffic: "main", Charging: "main"}
}

// PolicySets 返回默认对比组合：全基线、四类各自切主策略、全部主策略。
func PolicySets() []PolicySet {
	return []PolicySet{
		BaselinePolicies(),
		{Name: "assignment-main", Assignment: "main", Route: "baseline", Traffic: "baseline", Charging: "baseline"},
		{Name: "route-main", Assignment: "baseline", Route: "main", Traffic: "baseline", Charging: "baseline"},
		{Name: "traffic-main", Assignment: "baseline", Route: "baseline", Traffic: "main", Charging: "baseline"},
		{Name: "charging-main", Assignment: "baseline", Route: "baseline", Traffic: "baseline", Charging: "main"},
		AllMainPolicies(),
	}
}

// NamedPolicySet 按名称返回预设组合（命令入口使用）。
func NamedPolicySet(name string) (PolicySet, error) {
	for _, p := range PolicySets() {
		if p.Name == name {
			return p, nil
		}
	}
	return PolicySet{}, fmt.Errorf("未知策略组合 %q", name)
}

// policyStat 记录一类策略的调用次数、耗时与失败次数。
type policyStat struct {
	Calls  int
	Total  time.Duration
	Errors int
}

// strategies 是本次运行使用的四类策略实例及调用统计。
type strategies struct {
	set        PolicySet
	assignment contract.AssignmentPolicy
	route      contract.RoutePlanner
	traffic    contract.TrafficPolicy
	charging   contract.ChargingPolicy
	stats      map[string]*policyStat
}

// newStrategies 按组合构造策略实例；未知取值返回错误，避免静默退回基线。
func newStrategies(set PolicySet) (*strategies, error) {
	st := &strategies{set: set, stats: map[string]*policyStat{
		"assignment": {}, "route": {}, "traffic": {}, "charging": {},
	}}
	switch set.Assignment {
	case "baseline":
		st.assignment = policy.NewGreedyAssignment()
	case "main":
		st.assignment = policy.NewBatchAssignment()
	default:
		return nil, fmt.Errorf("未知任务分配策略 %q", set.Assignment)
	}
	switch set.Route {
	case "baseline":
		st.route = policy.NewDijkstraRoute()
	case "main":
		st.route = policy.NewAStarRoute()
	default:
		return nil, fmt.Errorf("未知路径策略 %q", set.Route)
	}
	switch set.Traffic {
	case "baseline":
		st.traffic = policy.NewSequentialTraffic()
	case "main":
		st.traffic = policy.NewWindowTraffic()
	default:
		return nil, fmt.Errorf("未知交通策略 %q", set.Traffic)
	}
	switch set.Charging {
	case "baseline":
		st.charging = policy.NewFixedThresholdCharging()
	case "main":
		st.charging = policy.NewRollingCharging()
	default:
		return nil, fmt.Errorf("未知充电策略 %q", set.Charging)
	}
	return st, nil
}

// observe 记录一次策略调用的耗时与错误。
func (s *strategies) observe(kind string, start time.Time, err error) {
	stat := s.stats[kind]
	stat.Calls++
	stat.Total += time.Since(start)
	if err != nil {
		stat.Errors++
	}
}

// assign 在预算内调用任务分配策略；超时或 panic 返回错误由调用方保持等待。
func (s *strategies) assign(in contract.AssignmentInput) (contract.AssignmentResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), policyBudget)
	defer cancel()
	start := time.Now()
	res, err := safeAssignment(ctx, s.assignment, in)
	s.observe("assignment", start, err)
	return res, err
}

// plan 在预算内调用路径策略。
func (s *strategies) plan(in contract.RouteInput) (contract.RouteResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), policyBudget)
	defer cancel()
	start := time.Now()
	res, err := safeRoute(ctx, s.route, in)
	s.observe("route", start, err)
	return res, err
}

// schedule 在预算内调用交通管制策略。
func (s *strategies) schedule(in contract.TrafficInput) (contract.TrafficResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), policyBudget)
	defer cancel()
	start := time.Now()
	res, err := safeTraffic(ctx, s.traffic, in)
	s.observe("traffic", start, err)
	return res, err
}

// recommend 在预算内调用充电策略。
func (s *strategies) recommend(in contract.ChargingInput) (contract.ChargingResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), policyBudget)
	defer cancel()
	start := time.Now()
	res, err := safeCharging(ctx, s.charging, in)
	s.observe("charging", start, err)
	return res, err
}

// safeAssignment 隔离策略 panic，保证基准进程不中断。
func safeAssignment(ctx context.Context, p contract.AssignmentPolicy, in contract.AssignmentInput) (res contract.AssignmentResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("任务分配策略 panic: %v", r)
		}
	}()
	return p.Assign(ctx, in)
}

// safeRoute 隔离策略 panic。
func safeRoute(ctx context.Context, p contract.RoutePlanner, in contract.RouteInput) (res contract.RouteResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("路径策略 panic: %v", r)
		}
	}()
	return p.Plan(ctx, in)
}

// safeTraffic 隔离策略 panic。
func safeTraffic(ctx context.Context, p contract.TrafficPolicy, in contract.TrafficInput) (res contract.TrafficResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("交通策略 panic: %v", r)
		}
	}()
	return p.Schedule(ctx, in)
}

// safeCharging 隔离策略 panic。
func safeCharging(ctx context.Context, p contract.ChargingPolicy, in contract.ChargingInput) (res contract.ChargingResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("充电策略 panic: %v", r)
		}
	}()
	return p.Recommend(ctx, in)
}
