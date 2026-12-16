// Package policy 提供策略注册、版本选用、有界执行与回退（13算法插件化设计与
// 实现逻辑.md §2、§4）。依赖方向：核心调度器调用 policy，实现包依赖 policy/contract。
// 注册完成后查找表只读，重复完整策略键视为装配错误。
package policy

import (
	"fmt"
	"sync"

	"rcs.local/runtime/internal/core/policy/contract"
)

// Implementation 是一次注册的策略实现（四类接口之一，注册时核对类型）。
type Implementation struct {
	ID             contract.PolicyID
	Assignment     contract.AssignmentPolicy
	Route          contract.RoutePlanner
	Traffic        contract.TrafficPolicy
	Charging       contract.ChargingPolicy
	ValidateParams contract.ParamValidator
}

// Registry 是策略注册表：注册完成后只读（13 §2 重复键视为启动装配错误）。
type Registry struct {
	mu     sync.Mutex
	closed bool
	impls  map[string]Implementation
}

// NewRegistry 构造空注册表。
func NewRegistry() *Registry {
	return &Registry{impls: make(map[string]Implementation)}
}

// Register 注册实现：重复完整策略键返回装配错误；未提供对应类别接口返回错误。
// 注册完成后调用 Register 返回错误（查找表只读）。
func (r *Registry) Register(impl Implementation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return fmt.Errorf("ASSEMBLY_ERROR: 注册表已关闭，禁止追加注册")
	}
	id := impl.ID
	if id.Kind == "" || id.PolicyID == "" || id.ImplementationVersion == "" {
		return fmt.Errorf("ASSEMBLY_ERROR: 策略标识不完整")
	}
	if id.InterfaceVersion == "" {
		id.InterfaceVersion = "v1"
		impl.ID.InterfaceVersion = "v1"
	}
	switch id.Kind {
	case contract.KindAssignment:
		if impl.Assignment == nil {
			return fmt.Errorf("ASSEMBLY_ERROR: %s 未提供分配实现", id.Key())
		}
	case contract.KindRoute:
		if impl.Route == nil {
			return fmt.Errorf("ASSEMBLY_ERROR: %s 未提供路径实现", id.Key())
		}
	case contract.KindTraffic:
		if impl.Traffic == nil {
			return fmt.Errorf("ASSEMBLY_ERROR: %s 未提供交通实现", id.Key())
		}
	case contract.KindCharging:
		if impl.Charging == nil {
			return fmt.Errorf("ASSEMBLY_ERROR: %s 未提供充电实现", id.Key())
		}
	default:
		return fmt.Errorf("ASSEMBLY_ERROR: 未知策略类别 %q", id.Kind)
	}
	key := id.Key()
	if _, ok := r.impls[key]; ok {
		return fmt.Errorf("ASSEMBLY_ERROR: 重复注册策略 %s", key)
	}
	r.impls[key] = impl
	return nil
}

// Close 完成注册：查找表只读（启动装配完成后调用）。
func (r *Registry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
}

// Lookup 按完整策略标识查找实现。
func (r *Registry) Lookup(kind contract.PolicyKind, policyID, implVersion, ifaceVersion string) (Implementation, bool) {
	if ifaceVersion == "" {
		ifaceVersion = "v1"
	}
	id := contract.PolicyID{
		Kind: kind, PolicyID: policyID,
		ImplementationVersion: implVersion, InterfaceVersion: ifaceVersion,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	impl, ok := r.impls[id.Key()]
	return impl, ok
}

// ValidateParams 按实现版本校验参数（类型、范围与相互约束，13 §2）。
func (r *Registry) ValidateParams(kind contract.PolicyKind, policyID, implVersion, ifaceVersion string,
	params map[string]any) error {
	impl, ok := r.Lookup(kind, policyID, implVersion, ifaceVersion)
	if !ok {
		return fmt.Errorf("POLICY_NOT_FOUND: %s|%s|%s|%s 未注册", kind, policyID, implVersion, ifaceVersion)
	}
	if impl.ValidateParams == nil {
		return nil
	}
	return impl.ValidateParams(params)
}
