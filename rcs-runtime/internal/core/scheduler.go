package core

// D14 调度：内存快照、分域增量调度与基线选车/路径（03统一资源交通与地图.md §3、
// 13算法插件化设计与实现逻辑.md §3.1-3.2、15调度缓存与有界持久化优化方案.md §2-3）。
// 候选计算只读内存快照（不发起数据库访问）；首段提交经冲突键排队入口复核（commit.go）；
// 版本或容量竞争返回明确错误，调用方丢弃旧候选重算。

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 车辆状态新鲜度：最新可信样本超过该时长视为不可用（暂停新业务分配）。
const vehicleStateFreshness = 30 * time.Second

// 路径基线搜索步数与调度轮并发上限。
const (
	maxDijkstraSteps   = 5000
	roundConcurrency   = 4
	maxRouteAlternates = 2 // 有界备选条数（含主路径）
)

// ---------- 调度快照 ----------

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

// Snapshot 是一轮调度的只读输入：同一轮搜索复用同一份输入（15 §2.3）。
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
}

// BuildSnapshot 从数据库加载站点调度快照：域、任务、车辆可信状态、调度图、
// 资源容量视图、等待点与在途交接。候选计算阶段只读此快照，不访问数据库。
func (s *Store) BuildSnapshot(ctx context.Context, siteID string, taskIDs []string) (*Snapshot, error) {
	snap := &Snapshot{
		SiteID:         siteID,
		BuiltAt:        time.Now().UTC(),
		Domains:        make(map[string]*DomainState),
		Tasks:          make(map[string]*TaskState),
		Vehicles:       make(map[string]*VehicleState),
		GraphEdges:     make(map[string]*GraphEdge),
		Resources:      make(map[string]*ResourceView),
		WaitPoints:     make(map[string]*WaitPointView),
		ConflictGroups: make(map[string][]string),
	}

	// 调度域与派发代次。
	rows, err := s.db.Query(ctx,
		`SELECT domain_id, state, dispatch_epoch FROM rcs_core.scheduling_domains WHERE site_id=$1`,
		siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, state string
		var epoch int64
		if err := rows.Scan(&id, &state, &epoch); err != nil {
			return nil, err
		}
		snap.Domains[id] = &DomainState{DomainID: id, Frozen: state == "frozen", DispatchEpoch: uint64(epoch)}
		if uint64(epoch) > snap.DispatchEpoch {
			snap.DispatchEpoch = uint64(epoch)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 受影响任务（状态、版本、需求与终点节点）。
	if len(taskIDs) > 0 {
		trows, err := s.db.Query(ctx,
			`SELECT task_id, task_version, state, priority_class, program
			 FROM rcs_core.tasks WHERE site_id=$1 AND task_id = ANY($2)`,
			siteID, taskIDs)
		if err != nil {
			return nil, err
		}
		defer trows.Close()
		for trows.Next() {
			var id string
			var ver, state int64
			var priority int32
			var program []byte
			if err := trows.Scan(&id, &ver, &state, &priority, &program); err != nil {
				return nil, err
			}
			t := &TaskState{
				TaskID:   id,
				Version:  uint64(ver),
				State:    rcsv1.TaskState(state),
				Priority: rcsv1.TaskPriorityClass(priority),
			}
			parseTaskProgram(program, t)
			snap.Tasks[id] = t
		}
		if err := trows.Err(); err != nil {
			return nil, err
		}
	}

	// 车辆归属与最新可信状态（设备状态快照解析）。
	vrows, err := s.db.Query(ctx,
		`SELECT vehicle_id, current_domain_id, machine_type, ownership_version,
		         device_control_version, assigned_task_id
		 FROM rcs_core.vehicles WHERE site_id=$1`, siteID)
	if err != nil {
		return nil, err
	}
	assignedByTask := make(map[string]string)
	for vrows.Next() {
		var id, domain string
		var machineType *string
		var ownVer, ctlVer int64
		var assigned *string
		if err := vrows.Scan(&id, &domain, &machineType, &ownVer, &ctlVer, &assigned); err != nil {
			vrows.Close()
			return nil, err
		}
		v := &VehicleState{
			VehicleID:            id,
			DomainID:             domain,
			OwnershipVersion:     uint64(ownVer),
			DeviceControlVersion: uint64(ctlVer),
			Mode:                 rcsv1.DeviceSnapshot_OPERATING_MODE_UNSPECIFIED,
		}
		if machineType != nil {
			v.MachineType = *machineType
		}
		if assigned != nil && *assigned != "" {
			v.AssignedTask = *assigned
			assignedByTask[*assigned] = id
		}
		snap.Vehicles[id] = v
	}
	if err := vrows.Err(); err != nil {
		return nil, err
	}

	// 在途交接（车辆换域冻结依据）。
	hrows, err := s.db.Query(ctx,
		`SELECT vehicle_id, state FROM rcs_core.cross_domain_handoffs
		 WHERE site_id=$1 AND state IN ('PREPARED','TRANSFERRING','RECONCILING','ABORTED')`,
		siteID)
	if err != nil {
		return nil, err
	}
	defer hrows.Close()
	for hrows.Next() {
		var vid, state string
		if err := hrows.Scan(&vid, &state); err != nil {
			return nil, err
		}
		if v := snap.Vehicles[vid]; v != nil {
			v.InTransfer = state
		}
	}
	if err := hrows.Err(); err != nil {
		return nil, err
	}

	// 设备状态样本（模式/位置/电量/观测时间）。
	srows, err := s.db.Query(ctx,
		`SELECT device_id, snapshot, updated_at FROM rcs_core.device_states WHERE site_id=$1`,
		siteID)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var id string
		var raw []byte
		var updatedAt time.Time
		if err := srows.Scan(&id, &raw, &updatedAt); err != nil {
			return nil, err
		}
		v := snap.Vehicles[id]
		if v == nil {
			continue // 非调度车辆的设备状态不进入快照
		}
		var ds rcsv1.DeviceSnapshot
		if err := protojson.Unmarshal(raw, &ds); err != nil {
			continue // 样本损坏：该车视为缺少观测，暂停新分配
		}
		v.Mode = ds.GetMode()
		if ds.GetObservedAt() != nil {
			v.ObservedAt = ds.GetObservedAt().AsTime()
		} else {
			v.ObservedAt = updatedAt
		}
		if ds.SocPercent != nil {
			soc := *ds.SocPercent
			v.SocPercent = &soc
		}
		if pose := ds.GetPose(); pose != nil {
			v.PositionNode = pose.GetFrameId()
		}
	}
	if err := srows.Err(); err != nil {
		return nil, err
	}
	for _, t := range snap.Tasks {
		if vid := assignedByTask[t.TaskID]; vid != "" {
			t.AssignedVehicle = vid
		}
	}

	// 调度图（路径基线输入）。
	grows, err := s.db.Query(ctx,
		`SELECT edge_id, start_node, end_node, cost_seconds, resource_id,
		         conflict_group_id, wait_point_id, wait_capacity, machine_type
		 FROM rcs_core.scheduling_graph WHERE site_id=$1`, siteID)
	if err != nil {
		return nil, err
	}
	defer grows.Close()
	for grows.Next() {
		var edgeID, start, end, resID, cgID, wpID string
		var machineType *string
		var cost float64
		var wpCap int32
		if err := grows.Scan(&edgeID, &start, &end, &cost, &resID, &cgID, &wpID, &wpCap, &machineType); err != nil {
			return nil, err
		}
		e := &GraphEdge{
			EdgeID: edgeID, StartNode: start, EndNode: end,
			Cost:       time.Duration(cost * float64(time.Second)),
			ResourceID: resID, ConflictGroupID: cgID,
			WaitPointID: wpID, WaitCapacity: wpCap,
		}
		if machineType != nil {
			e.MachineType = *machineType
		}
		snap.GraphEdges[edgeID] = e
	}
	if err := grows.Err(); err != nil {
		return nil, err
	}
	// 调度图引用的资源未登记时按容量 1 建缺省视图（首次提交时登记权威父行）。
	for _, e := range snap.GraphEdges {
		if _, ok := snap.Resources[e.ResourceID]; !ok {
			snap.Resources[e.ResourceID] = &ResourceView{
				ResourceID:      e.ResourceID,
				ConflictGroupID: e.ConflictGroupID,
				Capacity:        1,
				State:           "RELEASED",
			}
		}
	}

	// 资源父行（容量、版本、状态与冲突组）。
	rrows, err := s.db.Query(ctx,
		`SELECT physical_resource_id, authorization_version, state, capacity_unit,
		         owner_domain_id, conflict_group_id
		 FROM rcs_core.resource_authorizations WHERE site_id=$1`, siteID)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	for rrows.Next() {
		var rid, state string
		var owner *string
		var cg *string
		var ver, capacity int64
		if err := rrows.Scan(&rid, &ver, &state, &capacity, &owner, &cg); err != nil {
			return nil, err
		}
		rv := &ResourceView{
			ResourceID:           rid,
			Capacity:             int32(capacity),
			AuthorizationVersion: uint64(ver),
			State:                state,
		}
		if owner != nil {
			rv.OwnerDomainID = *owner
		}
		if cg != nil {
			rv.ConflictGroupID = *cg
		}
		snap.Resources[rid] = rv
	}
	if err := rrows.Err(); err != nil {
		return nil, err
	}

	// 活跃预约：按资源聚合容量水位、最高保护状态与持有者；按等待点聚合容量。
	ares, err := s.db.Query(ctx,
		`SELECT reservation_id, physical_resource_id, task_id, vehicle_id, capacity_unit,
		         window_start, window_end, wait_point_id, state
		 FROM rcs_core.resource_reservations WHERE site_id=$1`, siteID)
	if err != nil {
		return nil, err
	}
	defer ares.Close()
	for ares.Next() {
		var rid, resourceID, state string
		var taskID, vehicleID *string
		var wpID *string
		var capUnit int64
		var wStart, wEnd time.Time
		if err := ares.Scan(&rid, &resourceID, &taskID, &vehicleID, &capUnit, &wStart, &wEnd, &wpID, &state); err != nil {
			return nil, err
		}
		active := reservationActive(state, wEnd, time.Now().UTC())
		rv := snap.Resources[resourceID]
		if rv == nil {
			// 预约指向未登记资源：按容量 1 保护（现场未登记占用）。
			rv = &ResourceView{ResourceID: resourceID, Capacity: 1, State: "UNKNOWN"}
			snap.Resources[resourceID] = rv
		}
		if !active {
			continue
		}
		rv.Used += int32(capUnit)
		rv.State = strongestState(rv.State, state)
		if taskID != nil && *taskID != "" {
			rv.Holders = append(rv.Holders, Holder{TaskID: *taskID, VehicleID: derefOrEmpty(vehicleID)})
		}
		if wpID != nil && *wpID != "" {
			wp := snap.WaitPoints[*wpID]
			if wp == nil {
				wp = &WaitPointView{WaitPointID: *wpID}
				snap.WaitPoints[*wpID] = wp
			}
			wp.Used += int32(capUnit)
		}
	}
	if err := ares.Err(); err != nil {
		return nil, err
	}
	// 现场实占（未登记占用的资源冻结容量，03 §2）。
	orows, err := s.db.Query(ctx,
		`SELECT physical_resource_id, occupancy FROM rcs_core.device_occupancy WHERE site_id=$1`,
		siteID)
	if err != nil {
		return nil, err
	}
	defer orows.Close()
	for orows.Next() {
		var rid, occ string
		if err := orows.Scan(&rid, &occ); err != nil {
			return nil, err
		}
		if occ != "occupied" && occ != "unknown" {
			continue
		}
		rv := snap.Resources[rid]
		if rv == nil {
			rv = &ResourceView{ResourceID: rid, Capacity: 1, State: "UNKNOWN"}
			snap.Resources[rid] = rv
		}
		if len(rv.Holders) == 0 {
			rv.Used++
			rv.State = strongestState(rv.State, "UNKNOWN")
		}
	}
	if err := orows.Err(); err != nil {
		return nil, err
	}

	// 冲突组索引（组内资源跨版本统一互斥，03 §1）。
	for rid, rv := range snap.Resources {
		if rv.ConflictGroupID != "" {
			snap.ConflictGroups[rv.ConflictGroupID] = append(snap.ConflictGroups[rv.ConflictGroupID], rid)
		}
	}
	for _, group := range snap.ConflictGroups {
		sort.Strings(group)
	}

	snap.SnapshotID = snapshotID(snap)
	return snap, nil
}

// reservationActive 判断预约是否计入容量水位：RESERVED 仅窗口内计数，
// 已授权/实占/未知持续保护（03 §2 晚到超窗保留已发放许可与实占保护）。
func reservationActive(state string, windowEnd, now time.Time) bool {
	switch state {
	case "ENTER_GRANTED", "OCCUPIED", "UNKNOWN":
		return true
	case "RESERVED":
		return windowEnd.After(now)
	}
	return false
}

// strongestState 取两个授权状态中的较高保护级别。
func strongestState(a, b string) string {
	rank := func(s string) int {
		switch s {
		case "UNKNOWN":
			return 5
		case "OCCUPIED":
			return 4
		case "ENTER_GRANTED":
			return 3
		case "RESERVED":
			return 2
		case "RELEASED":
			return 1
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// derefOrEmpty 解引用字符串指针；空指针返回空串。
func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// parseTaskProgram 解析受理固化的任务程序：派车约束、车型与终点节点（首动作站点）。
func parseTaskProgram(program []byte, t *TaskState) {
	var prog struct {
		RequestedVehicleId  string `json:"requestedVehicleId"`
		RequiredMachineType string `json:"requiredMachineType"`
		Actions             []struct {
			ExternalStationCode string `json:"externalStationCode"`
		} `json:"actions"`
	}
	if len(program) == 0 {
		return
	}
	if err := json.Unmarshal(program, &prog); err != nil {
		return
	}
	t.RequestedVehicle = prog.RequestedVehicleId
	t.RequiredMachineType = prog.RequiredMachineType
	if len(prog.Actions) > 0 {
		t.StationNode = prog.Actions[0].ExternalStationCode
	}
}

// snapshotID 由站点、派发代次与对象版本派生快照标识（结果携带快照标识，13 §2）。
func snapshotID(snap *Snapshot) string {
	var buf []byte
	buf = append(buf, snap.SiteID...)
	buf = append(buf, []byte("|epoch="+itoa64(snap.DispatchEpoch))...)
	tasks := make([]string, 0, len(snap.Tasks))
	for id := range snap.Tasks {
		tasks = append(tasks, id)
	}
	sort.Strings(tasks)
	for _, id := range tasks {
		t := snap.Tasks[id]
		buf = append(buf, []byte("|t="+id+":"+itoa64(t.Version))...)
	}
	vehs := make([]string, 0, len(snap.Vehicles))
	for id := range snap.Vehicles {
		vehs = append(vehs, id)
	}
	sort.Strings(vehs)
	for _, id := range vehs {
		v := snap.Vehicles[id]
		buf = append(buf, []byte("|v="+id+":"+itoa64(v.OwnershipVersion))...)
	}
	res := make([]string, 0, len(snap.Resources))
	for id := range snap.Resources {
		res = append(res, id)
	}
	sort.Strings(res)
	for _, id := range res {
		rv := snap.Resources[id]
		buf = append(buf, []byte("|r="+id+":"+itoa64(rv.AuthorizationVersion))...)
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8])
}

// itoa64 无符号整型转十进制字符串（快照标识序列化辅助）。
func itoa64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// ---------- 分域调度 ----------

// Scheduler 是 rcs-core 的调度引擎：按域增量调度，基线选车、Dijkstra 路径与
// 首段交通管制在内存快照上计算，提交经冲突键队列（commit.go）限制并发。
type Scheduler struct {
	store *Store
	coord *CommitCoordinator
}

// NewScheduler 构造调度引擎；writeWorkers 为提交事务并发上限（数据库连接预算内）。
func NewScheduler(store *Store, writeWorkers int) *Scheduler {
	return &Scheduler{store: store, coord: NewCommitCoordinator(store, writeWorkers)}
}

// TaskDecision 是单个任务在本轮的结果。
type TaskDecision struct {
	TaskID         string
	Status         string // granted / wait / skip / retry
	Reason         string
	ReservationIDs []string
}

// DomainResult 是单个域一轮调度结果。
type DomainResult struct {
	DomainID string
	Tasks    []*TaskDecision
}

// RoundResult 是多域一轮调度结果。
type RoundResult struct {
	SiteID  string
	Domains []*DomainResult
}

// DomainTaskSet 是一个域的受影响任务集合（增量调度输入）。
type DomainTaskSet struct {
	DomainID string
	TaskIDs  []string
}

// ScheduleDomain 对单个域执行一轮调度（任务就绪/车辆或资源变化触发增量）。
func (sc *Scheduler) ScheduleDomain(ctx context.Context, siteID, domainID string, taskIDs []string) (*DomainResult, error) {
	snap, err := sc.store.BuildSnapshot(ctx, siteID, taskIDs)
	if err != nil {
		return nil, err
	}
	return sc.scheduleDomainOnSnapshot(ctx, snap, domainID, taskIDs), nil
}

// ScheduleRound 对多个域并行调度：共享同一份快照，独立域互不阻塞（03 §4）。
func (sc *Scheduler) ScheduleRound(ctx context.Context, siteID string, sets []DomainTaskSet) (*RoundResult, error) {
	var all []string
	for _, set := range sets {
		all = append(all, set.TaskIDs...)
	}
	snap, err := sc.store.BuildSnapshot(ctx, siteID, all)
	if err != nil {
		return nil, err
	}
	results := make([]*DomainResult, len(sets))
	sem := make(chan struct{}, roundConcurrency)
	var wg sync.WaitGroup
	for i, set := range sets {
		wg.Add(1)
		go func(i int, set DomainTaskSet) {
			defer wg.Done()
			sem <- struct{}{}
			results[i] = sc.scheduleDomainOnSnapshot(ctx, snap, set.DomainID, set.TaskIDs)
			<-sem
		}(i, set)
	}
	wg.Wait()
	return &RoundResult{SiteID: siteID, Domains: results}, nil
}

// 任务决策状态。
const (
	decisionGranted = "granted"
	decisionWait    = "wait"
	decisionSkip    = "skip"
	decisionRetry   = "retry"
)

// scheduleDomainOnSnapshot 在给定快照上执行单个域一轮：选车 → 路径 → 首段交通 → 提交。
func (sc *Scheduler) scheduleDomainOnSnapshot(ctx context.Context, snap *Snapshot, domainID string, taskIDs []string) *DomainResult {
	dr := &DomainResult{DomainID: domainID}
	dom := snap.Domains[domainID]
	if dom == nil {
		dr.Tasks = append(dr.Tasks, &TaskDecision{
			TaskID: taskIDs[0], Status: decisionSkip, Reason: "调度域未登记",
		})
		return dr
	}
	now := time.Now().UTC()
	for _, taskID := range taskIDs {
		dec := &TaskDecision{TaskID: taskID, Status: decisionWait}
		t := snap.Tasks[taskID]
		switch {
		case t == nil:
			dec.Reason = "任务不在快照中"
		case dom.Frozen:
			dec.Reason = "域已冻结，暂停新放行"
		case !schedulableState(t.State):
			dec.Reason = "任务未就绪（等待依赖或已进入执行）"
		case t.AssignedVehicle != "":
			dec.Status = decisionSkip
			dec.Reason = "任务已有车辆分配"
		default:
			sc.decideTask(ctx, snap, domainID, t, dec, now)
		}
		dr.Tasks = append(dr.Tasks, dec)
	}
	return dr
}

// decideTask 为单个任务完成选车、路径与首段交通，并在成功时提交意图。
func (sc *Scheduler) decideTask(ctx context.Context, snap *Snapshot, domainID string, t *TaskState, dec *TaskDecision, now time.Time) {
	// 基线选车：空闲车匹配（车型/位置/模式/电量/归属过滤，13 §3.1）。
	v := matchVehicleBaseline(snap, domainID, t)
	if v == nil {
		dec.Reason = "无可用候选车辆（车型/位置/模式/电量/归属不符或无空闲）"
		return
	}
	// 基线路径：Dijkstra 出有界备选（合法等待点与资源需求，13 §3.2）。
	routes := planRoutesBaseline(snap, v, t)
	if len(routes) == 0 {
		dec.Reason = "无可行路径（封路或目标不可达）"
		return
	}
	// 首段交通：按备选顺序尝试容量与时窗（只读快照，03 §3.2）。
	var grant *SegmentGrant
	var trafficErr *TrafficError
	for _, route := range routes {
		g, err := firstSegmentGrant(snap, route, t, v, now)
		if err == nil {
			grant = g
			break
		}
		if te, ok := err.(*TrafficError); ok {
			trafficErr = te
		} else {
			trafficErr = &TrafficError{Code: "UNKNOWN", ResourceID: route[0].ResourceID}
		}
	}
	if grant == nil {
		dec.Reason = trafficErr.Error()
		// 记录等待边（容量不足且存在持有者，03 §3.4 死锁检测输入）。
		if trafficErr.Code == trafficErrCapacity && trafficErr.BlockerTaskID != "" {
			if err := sc.store.RecordWaitEdge(ctx, snap.SiteID, domainID, t.TaskID, v.VehicleID,
				trafficErr.ResourceID, trafficErr.BlockerTaskID, trafficErr.BlockerVehicleID,
				"capacity"); err != nil {
				dec.Reason += "（等待边登记失败: " + err.Error() + "）"
			}
		}
		return
	}
	// 提交意图：核心事务复核版本、容量与观测新鲜度（13 §4.3）。
	intent := &CommitIntent{
		SiteID:                   snap.SiteID,
		DomainID:                 domainID,
		TaskID:                   t.TaskID,
		ExpectedTaskVersion:      t.Version,
		VehicleID:                v.VehicleID,
		ExpectedOwnershipVersion: v.OwnershipVersion,
		VehicleMode:              int32(v.Mode),
		VehicleObservedAt:        v.ObservedAt,
		DispatchEpoch:            snap.DispatchEpoch,
		SnapshotID:               snap.SnapshotID,
		Grants:                   []SegmentGrant{*grant},
	}
	res, err := sc.coord.Submit(ctx, intent)
	if err != nil {
		switch {
		case isVersionConflict(err):
			dec.Status = decisionRetry
			dec.Reason = "版本竞争：快照已过期，丢弃旧候选重算"
		case isCapacityConflict(err):
			dec.Status = decisionRetry
			dec.Reason = "容量竞争：提交时容量已满，丢弃旧候选重算"
		default:
			dec.Reason = err.Error()
		}
		return
	}
	dec.Status = decisionGranted
	dec.ReservationIDs = res.ReservationIDs
	if res.AlreadyCommitted {
		dec.Reason = "意图已提交（幂等重放）"
	}
}

// schedulableState 判断任务可参与本轮调度：已受理或就绪（等待依赖与执行中除外）。
func schedulableState(st rcsv1.TaskState) bool {
	switch st {
	case rcsv1.TaskState_TASK_ACCEPTED, rcsv1.TaskState_TASK_READY:
		return true
	}
	return false
}

// ---------- 基线选车与路径 ----------

// matchVehicleBaseline 基线选车：指定车辆优先，否则按预计到达时间取最小候选
// （同分按车辆 ID 稳定排序，13 §3.1 可重复计算）。
func matchVehicleBaseline(snap *Snapshot, domainID string, t *TaskState) *VehicleState {
	if t.RequestedVehicle != "" {
		v := snap.Vehicles[t.RequestedVehicle]
		if v == nil || !vehicleEligible(v, domainID, t) {
			return nil
		}
		return v
	}
	blocked := protectedResources(snap)
	var best *VehicleState
	var bestCost int64 = -1
	for _, v := range snap.Vehicles {
		if !vehicleEligible(v, domainID, t) {
			continue
		}
		cost := pathCost(snap, v.PositionNode, t.StationNode, v.MachineType, blocked)
		if cost < 0 {
			continue
		}
		if bestCost < 0 || cost < bestCost ||
			(cost == bestCost && v.VehicleID < best.VehicleID) {
			best = v
			bestCost = cost
		}
	}
	return best
}

// vehicleEligible 车辆资格：归属本域、空闲未分配、无在途交接、自动模式、
// 车型匹配且观测新鲜（13 §3.1 排除非自动、状态过期与已有互斥任务的车辆）。
func vehicleEligible(v *VehicleState, domainID string, t *TaskState) bool {
	if v.DomainID != domainID || v.AssignedTask != "" || v.InTransfer != "" {
		return false
	}
	if v.Mode != rcsv1.DeviceSnapshot_AUTOMATIC {
		return false
	}
	if t.RequiredMachineType != "" && v.MachineType != t.RequiredMachineType {
		return false
	}
	if !vehicleFresh(v, time.Now()) {
		return false
	}
	return true
}

// vehicleFresh 车辆状态新鲜度检查（缺少观测或超期视为不可用）。
func vehicleFresh(v *VehicleState, now time.Time) bool {
	return !v.ObservedAt.IsZero() && now.Sub(v.ObservedAt) <= vehicleStateFreshness
}

// protectedResources 返回处于保护状态（实占/未知）的资源集合（封路，03 §3.3）。
func protectedResources(snap *Snapshot) map[string]bool {
	blocked := make(map[string]bool)
	for rid, rv := range snap.Resources {
		if rv.State == "OCCUPIED" || rv.State == "UNKNOWN" {
			blocked[rid] = true
		}
	}
	return blocked
}

// planRoutesBaseline 基线路径：非负代价 Dijkstra，至多 maxRouteAlternates 条有界
// 备选（排除主路径首段资源后的重算，13 §3.2）。保护资源所在边视为封路。
func planRoutesBaseline(snap *Snapshot, v *VehicleState, t *TaskState) [][]*GraphEdge {
	blocked := protectedResources(snap)
	path := dijkstra(snap, v.PositionNode, t.StationNode, v.MachineType, blocked)
	if path == nil || len(path) == 0 {
		return nil
	}
	routes := [][]*GraphEdge{path}
	if maxRouteAlternates < 2 {
		return routes
	}
	altBlocked := make(map[string]bool, len(blocked)+1)
	for rid := range blocked {
		altBlocked[rid] = true
	}
	altBlocked[path[0].ResourceID] = true
	if alt := dijkstra(snap, v.PositionNode, t.StationNode, v.MachineType, altBlocked); alt != nil {
		routes = append(routes, alt)
	}
	return routes
}

// pathCost 返回起点到终点的最短路径代价；不可达返回 -1。
func pathCost(snap *Snapshot, start, goal, machineType string, blocked map[string]bool) int64 {
	path := dijkstra(snap, start, goal, machineType, blocked)
	if path == nil {
		return -1
	}
	var total time.Duration
	for _, e := range path {
		total += e.Cost
	}
	return int64(total)
}

// distItem 是 Dijkstra 优先队列元素。
type distItem struct {
	node string
	dist time.Duration
	idx  int
}

type distHeap []*distItem

func (h distHeap) Len() int           { return len(h) }
func (h distHeap) Less(i, j int) bool { return h[i].dist < h[j].dist }
func (h distHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].idx = i
	h[j].idx = j
}
func (h *distHeap) Push(x any) {
	it := x.(*distItem)
	it.idx = len(*h)
	*h = append(*h, it)
}
func (h *distHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return it
}

// dijkstra 非负代价最短路径；返回按边顺序的路径（稳定确定性：同层按边 ID 排序）。
func dijkstra(snap *Snapshot, start, goal, machineType string, blocked map[string]bool) []*GraphEdge {
	if start == goal {
		return []*GraphEdge{}
	}
	adj := make(map[string][]*GraphEdge)
	for _, e := range snap.GraphEdges {
		if blocked[e.ResourceID] {
			continue
		}
		if e.MachineType != "" && e.MachineType != machineType {
			continue
		}
		adj[e.StartNode] = append(adj[e.StartNode], e)
	}
	for _, es := range adj {
		sort.Slice(es, func(i, j int) bool { return es[i].EdgeID < es[j].EdgeID })
	}
	dist := map[string]time.Duration{start: 0}
	prevEdge := make(map[string]string) // 到达节点使用的边
	h := &distHeap{{node: start, dist: 0}}
	heap.Init(h)
	steps := 0
	for h.Len() > 0 {
		steps++
		if steps > maxDijkstraSteps {
			return nil
		}
		it := heap.Pop(h).(*distItem)
		if d, ok := dist[it.node]; ok && it.dist > d {
			continue
		}
		if it.node == goal {
			break
		}
		for _, e := range adj[it.node] {
			nd := it.dist + e.Cost
			if d, ok := dist[e.EndNode]; !ok || nd < d {
				dist[e.EndNode] = nd
				prevEdge[e.EndNode] = e.EdgeID
				heap.Push(h, &distItem{node: e.EndNode, dist: nd})
			}
		}
	}
	if _, ok := prevEdge[goal]; !ok {
		return nil
	}
	var path []*GraphEdge
	node := goal
	for node != start {
		eid := prevEdge[node]
		e := snap.GraphEdges[eid]
		path = append([]*GraphEdge{e}, path...)
		node = e.StartNode
	}
	return path
}
