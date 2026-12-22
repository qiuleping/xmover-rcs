// Package contract 定义四类算法接口与计算对象（13算法插件化设计与实现逻辑.md §2）。
// 依赖方向：核心调度器调用 policy，实现包依赖 policy/contract；数据库、设备连接、
// 授权与提交能力由核心持有。策略输入是只读快照（不发起数据库访问），输出候选、
// 原因与有效期，返回按稳定键归一化保证可重复计算。
package contract

import (
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// ---------- 调度快照（核心构建，策略只读） ----------

// DomainState 是调度域在快照中的状态（可单独冻结/排空）。
type DomainState struct {
	DomainID      string
	Frozen        bool
	DispatchEpoch uint64
}

// TaskState 是快照中的任务视图（版本与需求固定，提交时复核）。
type TaskState struct {
	TaskID              string
	Version             uint64
	State               rcsv1.TaskState
	Priority            rcsv1.TaskPriorityClass
	RequestedVehicle    string
	RequiredMachineType string
	StationNode         string // 基线终点：首动作外部站点码
	AssignedVehicle     string
	PolicyRevision      uint64 // 受理时固定的策略版本组合（0 = 无配置，用当前）
}

// VehicleState 是快照中的车辆可信状态（位置/模式/电量来自最新设备状态样本）。
type VehicleState struct {
	VehicleID            string
	DomainID             string
	MachineType          string
	OwnershipVersion     uint64
	DeviceControlVersion uint64
	Mode                 rcsv1.DeviceSnapshot_OperatingMode
	PositionNode         string
	SocPercent           *float64
	ObservedAt           time.Time
	AssignedTask         string
	InTransfer           string // 进行中的交接状态（空表示无交接）
}

// GraphEdge 是调度图的一条有向边（路径基线的代价与物理资源关联）。
type GraphEdge struct {
	EdgeID          string
	StartNode       string
	EndNode         string
	Cost            time.Duration
	ResourceID      string
	ConflictGroupID string
	WaitPointID     string
	WaitCapacity    int32
	MachineType     string
}

// Holder 是资源活跃预约的持有者（等待图阻塞者来源）。
type Holder struct {
	TaskID    string
	VehicleID string
}

// ResourceView 是资源在快照中的容量视图。
// 容量水位 = 有效预约 + 已授权进入 + 实占 + 未知（同一授权只计一次，03 §2）。
type ResourceView struct {
	ResourceID           string
	ConflictGroupID      string
	OwnerDomainID        string
	Capacity             int32
	AuthorizationVersion uint64
	State                string // 当前授权状态（最高保护级别）
	Used                 int32
	Holders              []Holder
}

// WaitPointView 是段末等待点的容量视图（放行需段末合法等待点）。
type WaitPointView struct {
	WaitPointID string
	Used        int32
}

// ChargerView 是充电桩视图（桩位资源容量 + 兼容车型 + 供电配额）。
type ChargerView struct {
	ChargerID    string
	ResourceID   string
	MachineTypes []string
	PowerQuotaID string // 共享供电配额资源（空表示独立供电）
	// PowerQuotaCapacity 是共享供电配额的有效容量（取自资源快照或站点配置）。
	// 0 表示调用方未提供，策略按缺省容量 1 处理，保证既有调用方零改动。
	PowerQuotaCapacity int32
	Capacity           int32
	Used               int32
	State              string
}

// Snapshot 是一轮调度的只读输入：同一轮搜索复用同一份输入（15 §2.3）。
// 快照含站点、派发代次、任务/车辆/资源版本与观测时间，策略结果带快照标识。
type Snapshot struct {
	SnapshotID     string
	SiteID         string
	DispatchEpoch  uint64
	BuiltAt        time.Time
	Domains        map[string]*DomainState
	Tasks          map[string]*TaskState
	Vehicles       map[string]*VehicleState
	GraphEdges     map[string]*GraphEdge
	Resources      map[string]*ResourceView
	WaitPoints     map[string]*WaitPointView
	ConflictGroups map[string][]string // 互斥空间 → 组内资源列表
	Chargers       map[string]*ChargerView
}

// ---------- 交通对象（首段进入许可与拒绝原因） ----------

// 交通拒绝原因代码（策略输出与等待图输入）。
const (
	TrafficErrNoRoute         = "NO_ROUTE"
	TrafficErrCapacity        = "CAPACITY"
	TrafficErrWaitPointFull   = "WAIT_POINT_FULL"
	TrafficErrProtected       = "PROTECTED"
	TrafficErrConflictGroup   = "CONFLICT_GROUP_BLOCKED"
	TrafficErrResourceUnknown = "RESOURCE_UNKNOWN"
)

// TrafficError 是首段交通管制拒绝的结构化原因（等待图输入与诊断）。
type TrafficError struct {
	Code             string
	ResourceID       string
	WaitPointID      string
	BlockerTaskID    string
	BlockerVehicleID string
}

func (e *TrafficError) Error() string {
	switch e.Code {
	case TrafficErrCapacity:
		return "资源容量不足: " + e.ResourceID
	case TrafficErrWaitPointFull:
		return "等待点已满: " + e.WaitPointID
	case TrafficErrProtected:
		return "资源保护中（实占/未知）: " + e.ResourceID
	case TrafficErrConflictGroup:
		return "冲突组互斥保护: " + e.ResourceID
	case TrafficErrResourceUnknown:
		return "资源未登记: " + e.ResourceID
	case TrafficErrNoRoute:
		return "无可行路径"
	}
	return "交通管制拒绝: " + e.Code
}

// SegmentGrant 是首段进入许可候选（窗口覆盖路段占用与清空时间，提交时复核）。
type SegmentGrant struct {
	ResourceID          string
	ConflictGroupID     string
	WaitPointID         string
	WaitPointCapacity   int32
	CapacityUnit        int32
	WindowStart         time.Time
	WindowEnd           time.Time
	ExpectedAuthVersion uint64
	ExpectedCapacity    int32
}
