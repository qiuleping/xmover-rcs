package contract

// 四类算法接口（13 §2、05 §2 扩展契约）：分配、路径、交通、充电。
// 输入为只读快照与预算，输出候选、原因与有效期；调用在预算内协作取消。

import (
	"context"
	"time"
)

// PolicyKind 是策略类别。
type PolicyKind string

// 策略类别常量。
const (
	KindAssignment PolicyKind = "assignment"
	KindRoute      PolicyKind = "route"
	KindTraffic    PolicyKind = "traffic"
	KindCharging   PolicyKind = "charging"
)

// PolicyID 组合定位一种实现：kind + policyId + 实现版本 + 接口版本（13 §2）。
type PolicyID struct {
	Kind                  PolicyKind
	PolicyID              string
	ImplementationVersion string
	InterfaceVersion      string
}

// Key 返回注册表查找键（完整策略标识）。
func (p PolicyID) Key() string {
	return string(p.Kind) + "|" + p.PolicyID + "|" + p.ImplementationVersion + "|" + p.InterfaceVersion
}

// ParamValidator 校验策略参数：按实现版本校验类型、范围、权重、单位与相互约束。
type ParamValidator func(params map[string]any) error

// ---------- 任务分配 ----------

// AssignmentParams 是任务分配评分参数（13 §3.1）。
type AssignmentParams struct {
	MaxCandidatesPerTask int32   // 每任务候选车辆上限
	PriorityWeight       float64 // 优先级权重
	DeadlineWeight       float64 // 截止/逾期权重
	CongestionWeight     float64 // 拥堵权重
	EnergyWeight         float64 // 耗电权重
}

// AssignmentInput 是任务分配输入：按域收集有上限的就绪任务与候选车辆，
// 代价矩阵由核心以路径基线预计算（策略不发起路径搜索）。
type AssignmentInput struct {
	SiteID     string
	DomainID   string
	Tasks      []*TaskState                        // 就绪任务（业务优先级、等待龄期排队由核心完成）
	Vehicles   []*VehicleState                     // 候选车辆
	Candidates map[string][]string                 // 任务 → 候选车辆 ID 列表（核心已过滤）
	Costs      map[string]map[string]time.Duration // 任务 → 车辆 → 预计完成代价
	Params     AssignmentParams
	Budget     time.Duration
	Seed       uint64
	Now        time.Time
}

// Assignment 是一组唯一匹配（每车每任务各一次）。
type Assignment struct {
	TaskID              string
	VehicleID           string
	EstimatedCost       time.Duration
	AlternativeVehicles []string
}

// UnassignedReason 是未分配原因（13 §2 业务正常的空候选返回明确等待原因）。
type UnassignedReason struct {
	TaskID string
	Reason string
}

// AssignmentResult 是分配结果。
type AssignmentResult struct {
	Assignments []*Assignment
	Unassigned  []*UnassignedReason
	TotalCost   time.Duration
}

// AssignmentPolicy 为一个调度域的任务批次计算唯一匹配及备选。
type AssignmentPolicy interface {
	Assign(ctx context.Context, in AssignmentInput) (AssignmentResult, error)
}

// ---------- 路径规划 ----------

// RouteInput 是路径规划输入（13 §3.2：跨域连接图 + 分域有向图）。
type RouteInput struct {
	SiteID      string
	Snapshot    *Snapshot // 只读快照（调度图、保护资源视图）
	Vehicle     *VehicleState
	GoalNode    string
	MachineType string
	Blocked     map[string]bool // 保护资源（实占/未知）所在边封路
	K           int             // 有界备选条数上限
	Budget      time.Duration
	Seed        uint64
	Now         time.Time
}

// Route 是一条可复核候选路径（合法等待点与物理资源需求）。
type Route struct {
	Edges       []*GraphEdge
	Cost        time.Duration
	ResourceIDs []string // 物理资源需求（按出现顺序去重）
	WaitPoints  []string
}

// RouteResult 是路径规划结果（至多 K 条备选 + 无解原因）。
type RouteResult struct {
	Routes []*Route
	Reason string
	// Blocked 表示“不封路时可达、封路后不可达”：用于区分真正图上不可达
	// （可回退已授权前缀）与临时封路/保护（应保持等待，不得越权推进前缀）。
	Blocked bool
}

// RoutePlanner 为指定车辆和起讫点返回可复核的候选路径。
type RoutePlanner interface {
	Plan(ctx context.Context, in RouteInput) (RouteResult, error)
}

// ---------- 交通管制 ----------

// TrafficRequest 是一个车辆的首段交通请求（候选路线首位边）。
type TrafficRequest struct {
	TaskID    string
	VehicleID string
	Route     *Route
	Priority  int32
	WaitAge   time.Duration
}

// TrafficGrant 是拟预约的首段时窗与进入顺序（提交前核心复核）。
type TrafficGrant struct {
	TaskID      string
	Grant       *SegmentGrant
	WaitPointID string
}

// TrafficWait 是等待方案（资源/等待点/保护原因与阻塞者）。
type TrafficWait struct {
	TaskID           string
	ResourceID       string
	WaitPointID      string
	Reason           string
	BlockerTaskID    string
	BlockerVehicleID string
	// BlockerReservationID/BlockerHandoffID 是无车持有（cargoTransfer）的阻塞者身份：
	// 无车可指时仍要能追溯到预约/交接单，不能只留"容量已满"。
	BlockerReservationID string
	BlockerHandoffID     string
}

// TrafficInput 是滚动窗口交通管制输入（13 §3.3）。
type TrafficInput struct {
	SiteID   string
	DomainID string
	Snapshot *Snapshot // 只读快照（共享资源统一视图，跨域按 resourceId 仲裁）
	Requests []*TrafficRequest
	Now      time.Time
	Horizon  time.Duration // 规划长度 H
}

// TrafficResult 是交通管制结果（拟进入顺序、等待点与阻塞关系）。
type TrafficResult struct {
	Grants []*TrafficGrant
	Waits  []*TrafficWait
}

// TrafficPolicy 在滚动窗口内计算多车进入顺序、资源预约候选与等待方案。
type TrafficPolicy interface {
	Schedule(ctx context.Context, in TrafficInput) (TrafficResult, error)
}

// ---------- 智能充电 ----------

// ChargingParams 是充电策略参数（05 §1：车型电量保护值、能耗、误差余量、窗口）。
type ChargingParams struct {
	ReserveThreshold float64       // 保留阈值（保护下限）
	IdleThreshold    float64       // 空闲补电阈值
	LeaveTarget      float64       // 离桩目标 SoC
	MinChargeTime    time.Duration // 最短充电停留时间
	EnergyPerTask    float64       // 单任务预计耗电（百分比）
	PredictionError  float64       // 估算误差余量（百分比）
	PredictionWindow time.Duration // 滚动预测窗口
}

// ChargingInput 是充电策略输入（05 §1：可行集、车桩组合与供电配额）。
type ChargingInput struct {
	SiteID   string
	DomainID string
	Vehicles []*VehicleState // 各域可用车（含电量与观测时间）
	Chargers []*ChargerView
	Params   ChargingParams
	Budget   time.Duration
	Seed     uint64
	Now      time.Time
}

// ChargingDecision 是一个补电建议（强制或机会补电）。
type ChargingDecision struct {
	VehicleID        string
	ChargerID        string
	Reason           string
	Forced           bool // 强制补电（逼近保护下限，暂停新业务分配）
	EstimatedArrival time.Duration
}

// ChargingReject 是补电落选原因（Forced 标记逼近保护下限但无可行充电目标的车辆，
// 仍须排除业务分配，05 §1 无可行充电目标时告警并按现场流程处理）。
type ChargingReject struct {
	VehicleID string
	Reason    string
	Forced    bool
}

// ChargingResult 是充电策略结果。
type ChargingResult struct {
	Decisions []*ChargingDecision
	Rejected  []*ChargingReject
}

// ChargingPolicy 结合各域任务需求、车队电量与站点容量提出补电建议。
type ChargingPolicy interface {
	Recommend(ctx context.Context, in ChargingInput) (ChargingResult, error)
}
