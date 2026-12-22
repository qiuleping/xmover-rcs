package periph

// 统一观测投影（24 §2.3、D12-P1-a）：驱动把内部状态（命令机、设备阶段、
// 持有者、资源占用、证据新鲜度）投影成同一结构，适配器据此组装
// DeviceSnapshot（模式/故障/观测时间/资源占用）与诊断视图。
// 未确认证据必须保持 UNKNOWN，不得以"无反馈"替代 false（24 §2.3）。

import "time"

// Health 是设施通信健康状态，与业务阶段（Phase）正交：
// 充电中属于业务运行，不代表通信健康；失联也不代表充电已停止。
type Health string

// 健康状态取值。
const (
	// HealthOnline 表示最近证据在有效期内。
	HealthOnline Health = "ONLINE"
	// HealthOffline 表示超过失联阈值没有可信证据。
	HealthOffline Health = "OFFLINE"
	// HealthFaulted 表示设备故障位有效。
	HealthFaulted Health = "FAULTED"
	// HealthUnknown 表示证据不足或矛盾，禁止据此推进业务。
	HealthUnknown Health = "UNKNOWN"
)

// 资源占用取值（与 device.proto OccupancyState 的语义对齐，供快照投影映射）。
const (
	// OccupancyOccupied 表示确有资源占用证据。
	OccupancyOccupied = "OCCUPIED"
	// OccupancyFree 表示确有资源空闲证据。
	OccupancyFree = "FREE"
	// OccupancyUnknown 表示没有可判定的占用证据（未知不得当作空闲）。
	OccupancyUnknown = "UNKNOWN"
)

// Holder 是设施资源的当前持有者。VehicleID 为空表示无车持有：
// 货物提升机的平台由 cargoTransfer 长期持有（跨层期间源车已退出），
// 此时持有身份由 CargoTransferID 表达，交通层不得因"没有车"而丢弃该持有者。
type Holder struct {
	// ResourceID 是被持有的设施资源（平台/桩位/通道）。
	ResourceID string
	// VehicleID 是持有车辆；空表示无车持有。
	VehicleID string
	// CargoTransferID 是货物运输单标识（无车持有的身份来源）。
	CargoTransferID string
	// SessionID 是业务会话（充电会话等）。
	SessionID string
	// Source 是持有证据来源（设备标识）。
	Source string
}

// VehicleLess 判断是否为无车持有（cargoTransfer 等）。
func (h Holder) VehicleLess() bool { return h.VehicleID == "" }

// ResourceObservation 是设施侧资源占用观测（快照 resourceObservations 来源）。
type ResourceObservation struct {
	// ResourceID 是资源标识。
	ResourceID string
	// Occupancy 是占用判定（OCCUPIED/FREE/UNKNOWN）。
	Occupancy string
	// SourceID 是观测来源设备标识。
	SourceID string
	// ObservedAt 是该占用证据时间。
	ObservedAt time.Time
}

// Observation 是驱动内部状态到统一观测结构的投影。
type Observation struct {
	// Health 是通信健康状态；空值按 ONLINE 处理（由适配器按失联阈值降级）。
	Health Health
	// Phase 是设备阶段（驱动定义，如 CHARGING/PUT_REQUESTED），仅诊断与
	// 业务判据使用，不写入订单 BusinessPhase。
	Phase string
	// Faults 是当前故障码；空表示无已定义故障。
	Faults []string
	// Quality 是状态证据新鲜度（FRESH/STALE/UNKNOWN，驱动自定义）。
	Quality string
	// Charging 是充电证据三态：nil 表示未知（不得当作未充电）。
	Charging *bool
	// ObservedAt 是最新有效证据时间。
	ObservedAt time.Time
	// LastSuccessAt 是最新无故障证据时间。
	LastSuccessAt time.Time
	// ValidUntil 是当前证据失效时间（零值表示由失联阈值判定）。
	ValidUntil time.Time
	// Completed 是已完成动作计数（模拟驱动诊断用）。
	Completed int64
	// LastActivity 是最近一次动作/证据时间（失联判定兜底）。
	LastActivity time.Time
	// Holds 是设施资源的当前持有者（含无车持有）。
	Holds []Holder
	// Resources 是设施侧资源占用观测。
	Resources []ResourceObservation
}

// HeldBy 返回指定资源的持有者列表（按资源过滤）。
func (o Observation) HeldBy(resourceID string) []Holder {
	if resourceID == "" {
		return o.Holds
	}
	var out []Holder
	for _, h := range o.Holds {
		if h.ResourceID == resourceID {
			out = append(out, h)
		}
	}
	return out
}

// lastEvidence 返回最近一次可信证据时间（ValidUntil 判定与失联判定用）。
func (o Observation) lastEvidence() time.Time {
	latest := o.ObservedAt
	if o.LastActivity.After(latest) {
		latest = o.LastActivity
	}
	return latest
}

// stale 判断观测是否已失联：显式 ValidUntil 优先，否则按最近证据时间加阈值。
func (o Observation) stale(now time.Time, threshold time.Duration) bool {
	if !o.ValidUntil.IsZero() {
		return now.After(o.ValidUntil)
	}
	latest := o.lastEvidence()
	if latest.IsZero() {
		return false
	}
	return now.Sub(latest) > threshold
}
