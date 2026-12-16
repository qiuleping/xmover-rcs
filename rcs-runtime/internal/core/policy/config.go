package policy

// 策略运行时配置（13 §5.1 算法启用、切换与回退热加载）：站点默认策略 + 调度域
// 覆盖，域覆盖优先、站点默认补齐；配置随 policyRevision 生效，任务受理时固定
// 版本组合。停用主实现时启用已声明的兼容基线。

import (
	"fmt"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// KindConfig 是一种策略类别的选用配置（主实现 + 基线 + 参数）。
type KindConfig struct {
	Kind                          contract.PolicyKind
	PolicyID                      string
	ImplementationVersion         string
	InterfaceVersion              string
	FallbackPolicyID              string
	FallbackImplementationVersion string
	Parameters                    map[string]any
	Enabled                       bool // 停用主实现时启用兼容基线
}

// Config 是站点有效策略配置（按 policyRevision 固定，任务受理时绑定版本）。
type Config struct {
	SiteID          string
	Revision        uint64
	ByKind          map[contract.PolicyKind]KindConfig
	DomainOverrides map[string]map[contract.PolicyKind]KindConfig
}

// Resolve 返回域的有效配置（调度域覆盖优先、站点默认补齐，13 §5.1）。
func (c *Config) Resolve(domainID string, kind contract.PolicyKind) (KindConfig, bool) {
	if c.DomainOverrides != nil {
		if over, ok := c.DomainOverrides[domainID]; ok {
			if kc, ok := over[kind]; ok {
				return kc, true
			}
		}
	}
	kc, ok := c.ByKind[kind]
	return kc, ok
}

// ---------- 参数解析与校验 ----------

// AssignmentParamsOf 从参数映射解析分配参数（缺省取默认值，权重/候选上限）。
func AssignmentParamsOf(params map[string]any) contract.AssignmentParams {
	p := contract.AssignmentParams{MaxCandidatesPerTask: 8, PriorityWeight: 1}
	if params == nil {
		return p
	}
	if v, ok := num(params["maxCandidatesPerTask"]); ok {
		p.MaxCandidatesPerTask = int32(v)
	}
	if v, ok := num(params["priorityWeight"]); ok {
		p.PriorityWeight = v
	}
	if v, ok := num(params["deadlineWeight"]); ok {
		p.DeadlineWeight = v
	}
	if v, ok := num(params["congestionWeight"]); ok {
		p.CongestionWeight = v
	}
	if v, ok := num(params["energyWeight"]); ok {
		p.EnergyWeight = v
	}
	return p
}

// ChargingParamsOf 从参数映射解析充电参数（缺省取默认值，05 §1 电量保护值）。
func ChargingParamsOf(params map[string]any) contract.ChargingParams {
	p := contract.ChargingParams{
		ReserveThreshold: 15, IdleThreshold: 60, LeaveTarget: 90,
		MinChargeTime: 10 * time.Minute, EnergyPerTask: 5, PredictionError: 1,
		PredictionWindow: 30 * time.Minute,
	}
	if params == nil {
		return p
	}
	if v, ok := num(params["reserveThreshold"]); ok {
		p.ReserveThreshold = v
	}
	if v, ok := num(params["idleThreshold"]); ok {
		p.IdleThreshold = v
	}
	if v, ok := num(params["leaveTarget"]); ok {
		p.LeaveTarget = v
	}
	if v, ok := num(params["minChargeTimeSec"]); ok {
		p.MinChargeTime = time.Duration(v * float64(time.Second))
	}
	if v, ok := num(params["energyPerTask"]); ok {
		p.EnergyPerTask = v
	}
	if v, ok := num(params["predictionError"]); ok {
		p.PredictionError = v
	}
	if v, ok := num(params["predictionWindowSec"]); ok {
		p.PredictionWindow = time.Duration(v * float64(time.Second))
	}
	return p
}

// num 把参数映射值读为 float64（jsonb 数字解出为 float64）。
func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// validateAssignmentParams 校验分配参数（候选上限与权重范围，13 §2）。
func validateAssignmentParams(params map[string]any) error {
	if params == nil {
		return nil
	}
	if v, ok := num(params["maxCandidatesPerTask"]); ok && v < 1 {
		return fmt.Errorf("INVALID_PARAMS: maxCandidatesPerTask 必须 ≥ 1")
	}
	for _, k := range []string{"priorityWeight", "deadlineWeight", "congestionWeight", "energyWeight"} {
		if v, ok := num(params[k]); ok && v < 0 {
			return fmt.Errorf("INVALID_PARAMS: %s 必须 ≥ 0", k)
		}
	}
	return nil
}

// validateChargingParams 校验充电参数（阈值范围与相互约束，05 §1）。
func validateChargingParams(params map[string]any) error {
	if params == nil {
		return nil
	}
	read := func(k string, d float64) (float64, bool) {
		if v, ok := num(params[k]); ok {
			return v, true
		}
		return d, false
	}
	reserve, _ := read("reserveThreshold", 15)
	idle, _ := read("idleThreshold", 60)
	energy, _ := read("energyPerTask", 5)
	errRange := func(k string, v float64) error {
		if v < 0 || v > 100 {
			return fmt.Errorf("INVALID_PARAMS: %s 必须在 0..100 之间", k)
		}
		return nil
	}
	for _, kv := range [][2]string{{"reserveThreshold", "15"}, {"idleThreshold", "60"}, {"leaveTarget", "90"}} {
		k := kv[0]
		if v, ok := num(params[k]); ok {
			if err := errRange(k, v); err != nil {
				return err
			}
		}
	}
	if reserve > idle {
		return fmt.Errorf("INVALID_PARAMS: reserveThreshold 必须 ≤ idleThreshold")
	}
	if energy < 0 {
		return fmt.Errorf("INVALID_PARAMS: energyPerTask 必须 ≥ 0")
	}
	return nil
}

// ---------- 内置实现注册 ----------

// RegisterDefaults 注册内置基线与主策略实现（启动装配完成后查找表只读，13 §2）。
// 重复注册或缺失接口返回装配错误。
func RegisterDefaults(r *Registry) error {
	impls := []Implementation{
		{ID: contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "baseline.greedy", ImplementationVersion: "1.0"}, Assignment: NewGreedyAssignment()},
		{ID: contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "batch.mincost", ImplementationVersion: "1.0"}, Assignment: NewBatchAssignment(), ValidateParams: validateAssignmentParams},
		{ID: contract.PolicyID{Kind: contract.KindRoute, PolicyID: "baseline.dijkstra", ImplementationVersion: "1.0"}, Route: NewDijkstraRoute()},
		{ID: contract.PolicyID{Kind: contract.KindRoute, PolicyID: "route.astar", ImplementationVersion: "1.0"}, Route: NewAStarRoute()},
		{ID: contract.PolicyID{Kind: contract.KindTraffic, PolicyID: "baseline.sequential", ImplementationVersion: "1.0"}, Traffic: NewSequentialTraffic()},
		{ID: contract.PolicyID{Kind: contract.KindTraffic, PolicyID: "traffic.window", ImplementationVersion: "1.0"}, Traffic: NewWindowTraffic()},
		{ID: contract.PolicyID{Kind: contract.KindCharging, PolicyID: "baseline.fixed", ImplementationVersion: "1.0"}, Charging: NewFixedThresholdCharging(), ValidateParams: validateChargingParams},
		{ID: contract.PolicyID{Kind: contract.KindCharging, PolicyID: "charging.rolling", ImplementationVersion: "1.0"}, Charging: NewRollingCharging(), ValidateParams: validateChargingParams},
	}
	for _, impl := range impls {
		if err := r.Register(impl); err != nil {
			return err
		}
	}
	return nil
}
