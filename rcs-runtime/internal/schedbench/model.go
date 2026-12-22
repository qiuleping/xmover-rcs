// Package schedbench 提供调度容量与争用的可复现基准夹具。
//
// 该包只驱动 core/policy 中已注册的四类策略实现，不修改任何业务算法；
// 用固定种子、虚拟时钟和内存路网模拟任务到达、分配、路径、交通授权、
// 资源占用、充电与死锁处理，输出吞吐、时延、等待超时、死锁和利用率指标。
// 由于不依赖 PostgreSQL/MQTT，它验证的是内存调度层容量，不覆盖事务提交、
// 设备链路和真实地图制品。
package schedbench

import (
	"fmt"
	"math"
	"sort"
	"time"

	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 虚拟基准时间基准点：固定 Unix 时间，避免真实时钟影响可重复性。
var virtualEpoch = time.Unix(1700000000, 0).UTC()

// 场景名称。
const (
	ScenarioHotspot  = "hotspot"
	ScenarioElevator = "elevator"
	ScenarioCharger  = "charger"
)

// 资源类别（用于利用率分组与报告）。
const (
	classRoad    = "road"
	classHotspot = "hotspot"
	classLift    = "lift"
	classStation = "station"
	classCharger = "charger"
	classQuota   = "quota"
)

// 车辆运行状态。
type vehicleState int

const (
	vehicleIdle vehicleState = iota
	vehicleMoving
	vehicleService
	vehicleCharging
)

// 任务运行状态。
type taskState int

const (
	taskWaiting taskState = iota
	taskEnroute
	taskService
	taskDone
	taskFailed
)

// Config 是一次基准运行的输入：场景、车队规模、种子、时长与策略组合。
type Config struct {
	Scenario                string        // hotspot/elevator/charger
	Vehicles                int           // 在线车数
	Seed                    int64         // 固定种子
	Warmup                  time.Duration // 预热时长（只计入指标前的稳态）
	Duration                time.Duration // 测量时长
	Tick                    time.Duration // 虚拟时钟步长
	ArrivalPerVehiclePerMin float64       // 每车每分钟任务到达率
	WaitTimeout             time.Duration // 任务等待超时阈值
	MaxWait                 time.Duration // 任务强制失败阈值
	ServiceTime             time.Duration // 到站装卸服务时间
	ChargeDuration          time.Duration // 单次充电占用时长
	InitialSOCMin           float64       // 初始电量下限
	InitialSOCMax           float64       // 初始电量上限
	MaxTasksPerRound        int           // 每轮最多调度任务数（对应文档 B 上限）
	MaxCandidates           int           // 每任务候选车辆上限（对应 maxCandidatesPerTask）
	CandidatePick           string        // cost：按代价截断（与修复后核心一致）；id：按车辆 ID（仅用于历史对照）
	QueueLimit              int           // 等待队列上限（超出计为入口拒绝）
	QuotaCapacity           int           // charger 场景共享供电配额 quota-1 的容量（缺省 1）
	Policy                  PolicySet     // 四类策略组合
	EnergyPerTask           float64       // 每任务预计耗电（百分点）
	IdleThreshold           float64       // 机会补电阈值
	ReserveThreshold        float64       // 强制补电阈值
}

// PolicySet 是四类策略的组合选择：baseline 或 main。
type PolicySet struct {
	Name       string
	Assignment string
	Route      string
	Traffic    string
	Charging   string
}

// 资源：同一物理路段的正反向边共享同一个 resourceID。
type resource struct {
	id          string
	class       string
	capacity    int
	holders     map[string]contract.Holder
	authVersion uint64
}

// reserve 尝试占用一个容量单位；同一 holder 重复占用视为幂等成功。
func (r *resource) reserve(key string, h contract.Holder) bool {
	if _, ok := r.holders[key]; ok {
		return true
	}
	if len(r.holders) >= r.capacity {
		return false
	}
	r.holders[key] = h
	r.authVersion++
	return true
}

// release 释放指定 holder 的占用。
func (r *resource) release(key string) {
	if _, ok := r.holders[key]; ok {
		delete(r.holders, key)
		r.authVersion++
	}
}

// used 返回当前占用数。
func (r *resource) used() int32 { return int32(len(r.holders)) }

// holdHolders 返回按任务/车辆稳定排序的持有者列表（快照 blocker 可重复）。
func (r *resource) holdHolders() []contract.Holder {
	out := make([]contract.Holder, 0, len(r.holders))
	for _, h := range r.holders {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TaskID != out[j].TaskID {
			return out[i].TaskID < out[j].TaskID
		}
		return out[i].VehicleID < out[j].VehicleID
	})
	return out
}

// node 是路网节点；容量为 1 的节点（工位/电梯等待位）会被车辆占用。
type node struct {
	id          string
	capacity    int
	resourceID  string
	description string
}

// edge 是一条有向调度边；同一物理路段的正反向边共享 resourceID。
type edge struct {
	id            string
	from          string
	to            string
	cost          time.Duration
	resourceID    string
	conflictGroup string
	waitPointID   string
	waitCapacity  int32
}

// chargerDef 是充电桩定义（桩位资源 + 可选共享供电配额）。
type chargerDef struct {
	id           string
	resourceID   string
	powerQuotaID string
	machineTypes []string
}

// vehicle 是仿真车辆状态。
type vehicle struct {
	id            string
	domain        string
	machineType   string
	node          string
	soc           float64
	state         vehicleState
	taskID        string
	route         []*contract.GraphEdge
	index         int
	edgeRemain    time.Duration
	serviceRemain time.Duration
	chargeRemain  time.Duration
	chargerID     string
	holdEdge      *contract.GraphEdge
	holdNode      string
	needsNext     bool
	needsNode     bool
	waitResource  string
	waitSince     time.Duration
	waitLogged    bool
}

// task 是一个待执行任务；目标节点即首动作站点。
type task struct {
	id          string
	priority    rcsv1.TaskPriorityClass
	arrival     time.Duration
	target      string
	state       taskState
	vehicleID   string
	attempts    int
	waitCounted bool
	failReason  string
	completedAt time.Duration
}

// arrival 是预生成的任务到达事件，保证不同策略组合看到同一输入。
type arrival struct {
	at       time.Duration
	target   string
	priority rcsv1.TaskPriorityClass
}

// site 是一份内存调度站点夹具。
type site struct {
	cfg          Config
	nodes        map[string]*node
	edges        map[string]*edge
	adj          map[string][]*edge
	resources    map[string]*resource
	resourceEdge map[string]*edge
	chargers     []*chargerDef
	stations     []string
	startPool    []string
	vehicles     []*vehicle
	tasks        map[string]*task
	pending      []*task
	arrivals     []arrival
	arrivalIdx   int
	now          time.Duration
	forced       map[string]bool
	pathCosts    map[string]time.Duration
	pathMissing  map[string]bool

	// 指标累加器。
	busyByResource  map[string]time.Duration
	busyByClass     map[string]time.Duration
	capacityByClass map[string]int
	queueMax        int
}

// withDefaults 补齐基准默认值，避免命令入口漏填导致不可复现。
func (c Config) withDefaults() Config {
	if c.Seed == 0 {
		c.Seed = 20261218
	}
	if c.Warmup <= 0 {
		c.Warmup = time.Minute
	}
	if c.Duration <= 0 {
		c.Duration = 10 * time.Minute
	}
	if c.Tick <= 0 {
		c.Tick = 500 * time.Millisecond
	}
	if c.WaitTimeout <= 0 {
		c.WaitTimeout = 5 * time.Minute
	}
	if c.MaxWait <= 0 {
		c.MaxWait = 10 * time.Minute
	}
	if c.ServiceTime <= 0 {
		c.ServiceTime = 12 * time.Second
	}
	if c.ChargeDuration <= 0 {
		c.ChargeDuration = 5 * time.Minute
	}
	if c.ArrivalPerVehiclePerMin <= 0 {
		switch c.Scenario {
		case ScenarioElevator:
			c.ArrivalPerVehiclePerMin = 0.35
		case ScenarioCharger:
			c.ArrivalPerVehiclePerMin = 0.6
		default:
			c.ArrivalPerVehiclePerMin = 0.8
		}
	}
	if c.InitialSOCMin <= 0 && c.InitialSOCMax <= 0 {
		if c.Scenario == ScenarioCharger {
			c.InitialSOCMin, c.InitialSOCMax = 18, 45
		} else {
			c.InitialSOCMin, c.InitialSOCMax = 75, 100
		}
	}
	if c.InitialSOCMin <= 0 {
		c.InitialSOCMin = 20
	}
	if c.InitialSOCMax <= 0 {
		c.InitialSOCMax = 100
	}
	if c.MaxTasksPerRound <= 0 {
		c.MaxTasksPerRound = 24
	}
	if c.MaxCandidates <= 0 {
		c.MaxCandidates = 8
	}
	if c.CandidatePick == "" {
		c.CandidatePick = "cost"
	}
	if c.QueueLimit <= 0 {
		c.QueueLimit = 5000
	}
	if c.QuotaCapacity <= 0 {
		c.QuotaCapacity = 1 // 保持历史夹具：四个桩位共享容量 1 的供电配额。
	}
	if c.EnergyPerTask <= 0 {
		c.EnergyPerTask = 5
	}
	if c.IdleThreshold <= 0 {
		c.IdleThreshold = 60
	}
	if c.ReserveThreshold <= 0 {
		c.ReserveThreshold = 15
	}
	if c.Policy.Name == "" {
		c.Policy = BaselinePolicies()
	}
	return c
}

// newSite 构造站点骨架并按场景生成路网、车辆与任务到达计划。
func newSite(cfg Config) (*site, error) {
	cfg = cfg.withDefaults()
	s := &site{
		cfg:             cfg,
		nodes:           make(map[string]*node),
		edges:           make(map[string]*edge),
		adj:             make(map[string][]*edge),
		resources:       make(map[string]*resource),
		resourceEdge:    make(map[string]*edge),
		tasks:           make(map[string]*task),
		forced:          make(map[string]bool),
		pathCosts:       make(map[string]time.Duration),
		pathMissing:     make(map[string]bool),
		busyByResource:  make(map[string]time.Duration),
		busyByClass:     make(map[string]time.Duration),
		capacityByClass: make(map[string]int),
	}
	if err := s.buildScenario(); err != nil {
		return nil, err
	}
	s.buildArrivalPlan()
	s.buildVehicles()
	s.accumulateCapacity()
	return s, nil
}

// addNode 登记节点；容量 >0 时创建同名节点资源。
func (s *site) addNode(id string, capacity int, desc string) {
	n := &node{id: id, capacity: capacity, resourceID: "node:" + id, description: desc}
	s.nodes[id] = n
	if capacity > 0 {
		s.addResource(n.resourceID, classStation, capacity)
	}
}

// addResource 登记物理资源；重复登记沿用首个容量并取较小值。
func (s *site) addResource(id, class string, capacity int) *resource {
	if r, ok := s.resources[id]; ok {
		if capacity < r.capacity {
			r.capacity = capacity
		}
		return r
	}
	r := &resource{id: id, class: class, capacity: capacity, holders: make(map[string]contract.Holder)}
	s.resources[id] = r
	return r
}

// addEdge 登记有向边；同一物理路段的资源容量与等待点容量由调用方保证一致。
func (s *site) addEdge(id, from, to string, cost time.Duration, resourceID, conflictGroup, waitPointID string, waitCapacity int32, class string, capacity int) {
	e := &edge{
		id: id, from: from, to: to, cost: cost,
		resourceID: resourceID, conflictGroup: conflictGroup,
		waitPointID: waitPointID, waitCapacity: waitCapacity,
	}
	s.edges[id] = e
	s.adj[from] = append(s.adj[from], e)
	s.addResource(resourceID, class, capacity)
	if old := s.resourceEdge[resourceID]; old == nil || id < old.id {
		s.resourceEdge[resourceID] = e
	}
	if waitPointID != "" {
		s.addResource("wp:"+waitPointID, class, int(waitCapacity))
	}
}

// addStation 把节点标记为容量 1 的工位，并登记到场景工位列表。
func (s *site) addStation(id string) {
	n := s.nodes[id]
	if n == nil {
		s.addNode(id, 1, "station")
	} else {
		n.capacity = 1
		n.resourceID = "node:" + id
		n.description = "station"
		s.addResource(n.resourceID, classStation, 1)
	}
	s.stations = append(s.stations, id)
}

// addBidi 登记正反向共享同一物理资源的双向边。
func (s *site) addBidi(prefix, from, to string, cost time.Duration, resourceID, conflictGroup, waitPointID string, waitCapacity int32, class string, capacity int) {
	s.addEdge(prefix+"-f", from, to, cost, resourceID, conflictGroup, waitPointID, waitCapacity, class, capacity)
	s.addEdge(prefix+"-r", to, from, cost, resourceID, conflictGroup, waitPointID, waitCapacity, class, capacity)
}

// buildVehicles 在场景给出的起点集合上均匀放置车辆，电量按固定种子生成。
func (s *site) buildVehicles() {
	rng := newRNG(s.cfg.Seed ^ 0x5bd1e995)
	starts := s.startNodes()
	if len(starts) == 0 {
		starts = []string{"N-0-0"}
	}
	machineType := "agv"
	for i := 0; i < s.cfg.Vehicles; i++ {
		start := starts[i%len(starts)]
		soc := s.cfg.InitialSOCMin + rng.Float64()*(s.cfg.InitialSOCMax-s.cfg.InitialSOCMin)
		s.vehicles = append(s.vehicles, &vehicle{
			id: fmt.Sprintf("V-%03d", i+1), domain: "dom-main", machineType: machineType,
			node: start, soc: math.Round(soc*10) / 10, state: vehicleIdle,
		})
	}
	sort.Slice(s.vehicles, func(i, j int) bool { return s.vehicles[i].id < s.vehicles[j].id })
}

// startNodes 返回场景指定的车辆停放点；未指定时取所有非工位节点。
func (s *site) startNodes() []string {
	if len(s.startPool) > 0 {
		return append([]string(nil), s.startPool...)
	}
	var out []string
	for id, n := range s.nodes {
		if n.capacity == 0 {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// buildArrivalPlan 预生成固定种子的任务到达序列：到达时刻、目标与优先级。
func (s *site) buildArrivalPlan() {
	rng := newRNG(s.cfg.Seed ^ 0x9e3779b9 ^ int64(len(s.cfg.Scenario)*31))
	rate := s.cfg.ArrivalPerVehiclePerMin * float64(s.cfg.Vehicles) / 60.0 // 每秒到达数
	if rate <= 0 {
		rate = 0.1
	}
	horizon := s.cfg.Warmup + s.cfg.Duration
	var at time.Duration
	for {
		// 指数分布间隔：-ln(U)/λ，固定种子下可重放。
		u := rng.Float64()
		if u <= 0 {
			u = 1e-9
		}
		at += time.Duration(-math.Log(u) / rate * float64(time.Second))
		if at >= horizon {
			break
		}
		priority := rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL
		if rng.Float64() < 0.1 {
			priority = rcsv1.TaskPriorityClass_TASK_PRIORITY_HIGH
		}
		s.arrivals = append(s.arrivals, arrival{at: at, target: s.pickTarget(rng), priority: priority})
	}
}

// newRNG 用固定种子构造确定性随机源（避免依赖全局随机状态）。
func newRNG(seed int64) *lockedRand {
	return &lockedRand{src: seed}
}

// lockedRand 是 math/rand 的轻量封装，保证固定种子下的序列稳定。
type lockedRand struct {
	src int64
}

// Float64 返回 [0,1) 的确定性伪随机数（线性同余推进）。
func (r *lockedRand) Float64() float64 {
	r.src = r.src*6364136223846793005 + 1442695040888963407
	v := uint64(r.src)
	// 取高 53 位映射到 [0,1)。
	return float64(v>>11) / float64(uint64(1)<<53)
}

// sortedVehicleIDs 返回稳定排序的车辆 ID。
func (s *site) sortedVehicleIDs() []string {
	out := make([]string, 0, len(s.vehicles))
	for _, v := range s.vehicles {
		out = append(out, v.id)
	}
	sort.Strings(out)
	return out
}

// sortedResourceIDs 返回稳定排序的资源 ID。
func (s *site) sortedResourceIDs() []string {
	out := make([]string, 0, len(s.resources))
	for id := range s.resources {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// accumulateCapacity 汇总各类资源的额定容量（利用率分母）。
func (s *site) accumulateCapacity() {
	for _, id := range s.sortedResourceIDs() {
		r := s.resources[id]
		s.capacityByClass[r.class] += r.capacity
	}
}

// snapshot 构造本轮只读调度快照：容量水位取当前占用，状态统一为 RESERVED
// （占用不是现场未知，不触发保护封路）。
func (s *site) snapshot() *contract.Snapshot {
	now := virtualEpoch.Add(s.now)
	snap := &contract.Snapshot{
		SiteID:         "bench-site",
		BuiltAt:        now,
		Domains:        map[string]*contract.DomainState{"dom-main": {DomainID: "dom-main"}},
		Tasks:          make(map[string]*contract.TaskState, len(s.pending)),
		Vehicles:       make(map[string]*contract.VehicleState, len(s.vehicles)),
		GraphEdges:     make(map[string]*contract.GraphEdge, len(s.edges)),
		Resources:      make(map[string]*contract.ResourceView, len(s.resources)),
		WaitPoints:     make(map[string]*contract.WaitPointView),
		ConflictGroups: make(map[string][]string),
		Chargers:       make(map[string]*contract.ChargerView),
	}
	for _, t := range s.pending {
		snap.Tasks[t.id] = &contract.TaskState{
			TaskID: t.id, Version: 1, State: rcsv1.TaskState_TASK_READY,
			Priority: t.priority, StationNode: t.target,
		}
	}
	for _, v := range s.vehicles {
		soc := v.soc
		snap.Vehicles[v.id] = &contract.VehicleState{
			VehicleID: v.id, DomainID: v.domain, MachineType: v.machineType,
			Mode: rcsv1.DeviceSnapshot_AUTOMATIC, PositionNode: v.node,
			SocPercent: &soc, ObservedAt: now,
		}
	}
	for id, e := range s.edges {
		snap.GraphEdges[id] = &contract.GraphEdge{
			EdgeID: e.id, StartNode: e.from, EndNode: e.to, Cost: e.cost,
			ResourceID: e.resourceID, ConflictGroupID: e.conflictGroup,
			WaitPointID: e.waitPointID, WaitCapacity: e.waitCapacity,
		}
	}
	for _, id := range s.sortedResourceIDs() {
		r := s.resources[id]
		state := "RELEASED"
		if len(r.holders) > 0 {
			state = "RESERVED"
		}
		snap.Resources[id] = &contract.ResourceView{
			ResourceID: id, Capacity: int32(r.capacity), State: state,
			AuthorizationVersion: r.authVersion, Used: r.used(), Holders: r.holdHolders(),
		}
	}
	// 等待点视图：等待点资源 ID 为 "wp:<id>"。
	for _, id := range s.sortedResourceIDs() {
		r := s.resources[id]
		if len(id) <= 3 || id[:3] != "wp:" {
			continue
		}
		wpID := id[3:]
		snap.WaitPoints[wpID] = &contract.WaitPointView{WaitPointID: wpID, Used: r.used()}
	}
	// 冲突组索引。
	for _, id := range s.sortedResourceIDs() {
		e := s.edgeByResource(id)
		if e == nil || e.conflictGroup == "" {
			continue
		}
		snap.ConflictGroups[e.conflictGroup] = append(snap.ConflictGroups[e.conflictGroup], id)
	}
	for group := range snap.ConflictGroups {
		sort.Strings(snap.ConflictGroups[group])
	}
	for _, ch := range s.chargers {
		r := s.resources[ch.resourceID]
		state := "RELEASED"
		if r != nil && len(r.holders) > 0 {
			state = "RESERVED"
		}
		cv := &contract.ChargerView{
			ChargerID: ch.id, ResourceID: ch.resourceID,
			MachineTypes: ch.machineTypes, PowerQuotaID: ch.powerQuotaID, State: state,
		}
		if r != nil {
			cv.Capacity = int32(r.capacity)
			cv.Used = r.used()
		}
		snap.Chargers[ch.id] = cv
	}
	return snap
}

// edgeByResource 返回共享该物理资源的稳定边（登记时保留最小边 ID）。
func (s *site) edgeByResource(resourceID string) *edge {
	return s.resourceEdge[resourceID]
}

// pathCost 返回静态路网最短到达代价；按（起点,终点,车型）缓存，避免每轮重复搜索。
func (s *site) pathCost(snap *contract.Snapshot, from, to, machineType string) (time.Duration, bool) {
	key := from + "|" + to + "|" + machineType
	if c, ok := s.pathCosts[key]; ok {
		return c, true
	}
	if s.pathMissing[key] {
		return 0, false
	}
	cost, ok := policy.PathCost(snap, from, to, machineType, nil)
	if !ok {
		s.pathMissing[key] = true
		return 0, false
	}
	s.pathCosts[key] = cost
	return cost, true
}
