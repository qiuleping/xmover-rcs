package core

// D14 调度：内存快照、分域增量调度与基线选车/路径（03统一资源交通与地图.md §3、
// 13算法插件化设计与实现逻辑.md §3.1-3.2、15调度缓存与有界持久化优化方案.md §2-3）。
// 候选计算只读内存快照（不发起数据库访问）；首段提交经冲突键排队入口复核（commit.go）；
// 版本或容量竞争返回明确错误，调用方丢弃旧候选重算。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 车辆状态新鲜度：最新可信样本超过该时长视为不可用（暂停新业务分配）。
const vehicleStateFreshness = 30 * time.Second

// 路径基线搜索步数与调度轮并发上限。
const (
	maxDijkstraSteps   = 5000
	roundConcurrency   = 4
	maxRouteAlternates = 2 // 有界备选条数（含主路径）
)

// ---------- 调度快照（类型定义在 policy/contract，D15 起核心与策略共享） ----------

// DomainState 是调度域在快照中的状态（可单独冻结/排空）。
type DomainState = contract.DomainState

// TaskState 是快照中的任务视图（版本与需求固定，提交时复核）。
type TaskState = contract.TaskState

// VehicleState 是快照中的车辆可信状态（位置/模式/电量来自最新设备状态样本）。
type VehicleState = contract.VehicleState

// GraphEdge 是调度图的一条有向边（路径基线的代价与物理资源关联）。
type GraphEdge = contract.GraphEdge

// Holder 是资源活跃预约的持有者（等待图阻塞者来源）。
type Holder = contract.Holder

// ResourceView 是资源在快照中的容量视图（容量水位 = 预约+授权+实占+未知）。
type ResourceView = contract.ResourceView

// WaitPointView 是段末等待点的容量视图（放行需段末合法等待点）。
type WaitPointView = contract.WaitPointView

// Snapshot 是一轮调度的只读输入：同一轮搜索复用同一份输入（15 §2.3）。
type Snapshot = contract.Snapshot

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
		Chargers:       make(map[string]*contract.ChargerView),
		FrozenTasks:    make(map[string]bool),
	}

	// 分段加载：域/任务/车辆/图/资源/预约（§4.1 可维护性：按查询边界拆分，
	// 事务与组装所有权保留在本函数，锁序与原子性不受影响）。
	if err := loadScheduleDomains(ctx, s.db, siteID, snap); err != nil {
		return nil, err
	}
	if err := loadSnapshotTasks(ctx, s.db, siteID, taskIDs, snap); err != nil {
		return nil, err
	}
	// N04 接管冻结：由 0034 工单派生（FORCED ∧ PENDING ∧ 未超时），快照跳过这些任务。
	if err := s.loadSnapshotFrozenTasks(ctx, siteID, taskIDs, snap); err != nil {
		return nil, err
	}
	assignedByTask, err := loadSnapshotVehicles(ctx, s.db, siteID, snap)
	if err != nil {
		return nil, err
	}

	// 车辆绑定任务归属（loadSnapshotVehicles 返回的车辆→任务映射）。
	for _, t := range snap.Tasks {
		if vid := assignedByTask[t.TaskID]; vid != "" {
			t.AssignedVehicle = vid
		}
	}

	// 调度图（路径基线输入）。
	if err := loadGraphEdgesAndDefaults(ctx, s.db, siteID, snap); err != nil {
		return nil, err
	}
	// 资源父行（容量、版本、状态与冲突组）。
	if err := loadResourceAuths(ctx, s.db, siteID, snap); err != nil {
		return nil, err
	}

	// 活跃预约/现场实占/充电桩视图（状态归约）。
	if err := applyReservationOccupancy(ctx, s.db, siteID, snap); err != nil {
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

// ---------- BuildSnapshot 分段加载（§4.1 可维护性：按查询边界拆分） ----------

// loadScheduleDomains 加载调度域与派发代次（冻结域与全局最大派发代次）。
func loadScheduleDomains(ctx context.Context, db store.Querier, siteID string, snap *Snapshot) error {
	rows, err := db.Query(ctx,
		`SELECT domain_id, state, dispatch_epoch FROM rcs_core.scheduling_domains WHERE site_id=$1`,
		siteID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, state string
		var epoch int64
		if err := rows.Scan(&id, &state, &epoch); err != nil {
			return err
		}
		snap.Domains[id] = &DomainState{DomainID: id, Frozen: state == "frozen", DispatchEpoch: uint64(epoch)}
		if uint64(epoch) > snap.DispatchEpoch {
			snap.DispatchEpoch = uint64(epoch)
		}
	}
	return rows.Err()
}

// loadSnapshotTasks 加载受影响任务（状态、版本、需求、终点节点与策略版本）。
func loadSnapshotTasks(ctx context.Context, db store.Querier, siteID string, taskIDs []string, snap *Snapshot) error {
	if len(taskIDs) == 0 {
		return nil
	}
	trows, err := db.Query(ctx,
		`SELECT task_id, task_version, state, priority_class, program, policy_revision
		 FROM rcs_core.tasks WHERE site_id=$1 AND task_id = ANY($2)`,
		siteID, taskIDs)
	if err != nil {
		return err
	}
	defer trows.Close()
	for trows.Next() {
		var id string
		var ver, state int64
		var priority int32
		var policyRev int64
		var program []byte
		if err := trows.Scan(&id, &ver, &state, &priority, &program, &policyRev); err != nil {
			return err
		}
		t := &TaskState{
			TaskID:         id,
			Version:        uint64(ver),
			State:          rcsv1.TaskState(state),
			Priority:       rcsv1.TaskPriorityClass(priority),
			PolicyRevision: uint64(policyRev),
		}
		parseTaskProgram(program, t)
		snap.Tasks[id] = t
	}
	return trows.Err()
}

// loadSnapshotVehicles 加载车辆归属、在途交接与最新可信设备状态，返回车辆→任务
// 绑定映射（BuildSnapshot 据此回填任务 AssignedVehicle）。
func loadSnapshotVehicles(ctx context.Context, db store.Querier, siteID string,
	snap *Snapshot) (map[string]string, error) {
	assignedByTask := make(map[string]string)
	vrows, err := db.Query(ctx,
		`SELECT vehicle_id, current_domain_id, machine_type, ownership_version,
		         device_control_version, assigned_task_id
		 FROM rcs_core.vehicles WHERE site_id=$1`, siteID)
	if err != nil {
		return nil, err
	}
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
	hrows, err := db.Query(ctx,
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
	srows, err := db.Query(ctx,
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
	return assignedByTask, nil
}

// loadGraphEdgesAndDefaults 加载调度图边，并为图引用但未登记的资源建容量 1
// 缺省视图（首次提交时登记权威父行）。
func loadGraphEdgesAndDefaults(ctx context.Context, db store.Querier, siteID string, snap *Snapshot) error {
	grows, err := db.Query(ctx,
		`SELECT edge_id, start_node, end_node, cost_seconds, resource_id,
		         conflict_group_id, wait_point_id, wait_capacity, machine_type
		 FROM rcs_core.scheduling_graph WHERE site_id=$1`, siteID)
	if err != nil {
		return err
	}
	defer grows.Close()
	for grows.Next() {
		var edgeID, start, end, resID, cgID, wpID string
		var machineType *string
		var cost float64
		var wpCap int32
		if err := grows.Scan(&edgeID, &start, &end, &cost, &resID, &cgID, &wpID, &wpCap, &machineType); err != nil {
			return err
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
		return err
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
	return nil
}

// loadResourceAuths 加载资源父行（容量、版本、状态与冲突组）。
func loadResourceAuths(ctx context.Context, db store.Querier, siteID string, snap *Snapshot) error {
	rrows, err := db.Query(ctx,
		`SELECT physical_resource_id, authorization_version, state, capacity_unit,
		         owner_domain_id, conflict_group_id
		 FROM rcs_core.resource_authorizations WHERE site_id=$1`, siteID)
	if err != nil {
		return err
	}
	defer rrows.Close()
	for rrows.Next() {
		var rid, state string
		var owner *string
		var cg *string
		var ver, capacity int64
		if err := rrows.Scan(&rid, &ver, &state, &capacity, &owner, &cg); err != nil {
			return err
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
	return rrows.Err()
}

// applyReservationOccupancy 归约活跃预约/现场实占/充电桩视图：按资源聚合容量
// 水位、最高保护状态与持有者；按等待点聚合容量；实占冻结未登记资源容量。
func applyReservationOccupancy(ctx context.Context, db store.Querier, siteID string, snap *Snapshot) error {
	ares, err := db.Query(ctx,
		`SELECT reservation_id, physical_resource_id, task_id, vehicle_id, handoff_id, capacity_unit,
		         window_start, window_end, wait_point_id, state
		 FROM rcs_core.resource_reservations WHERE site_id=$1`, siteID)
	if err != nil {
		return err
	}
	defer ares.Close()
	for ares.Next() {
		var rid, resourceID, state string
		var taskID, vehicleID, handoffID *string
		var wpID *string
		var capUnit int64
		var wStart, wEnd time.Time
		if err := ares.Scan(&rid, &resourceID, &taskID, &vehicleID, &handoffID, &capUnit,
			&wStart, &wEnd, &wpID, &state); err != nil {
			ares.Close()
			return err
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
		// 持有者身份：无车持有（货物提升机平台等由 cargoTransfer 持有、源车已退出）
		// 没有 task/vehicle，只有 reservation/handoff；这类活跃预约同样要登记持有者，
		// 否则交通层只看到容量被占却找不到阻塞者。
		holder := Holder{
			TaskID:        derefOrEmpty(taskID),
			VehicleID:     derefOrEmpty(vehicleID),
			ReservationID: rid,
			HandoffID:     derefOrEmpty(handoffID),
		}
		if holder.TaskID != "" || holder.VehicleID != "" || holder.HandoffID != "" {
			rv.Holders = append(rv.Holders, holder)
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
		return err
	}

	// 现场实占（未登记占用的资源冻结容量，03 §2）。
	orows, err := db.Query(ctx,
		`SELECT physical_resource_id, occupancy FROM rcs_core.device_occupancy WHERE site_id=$1`,
		siteID)
	if err != nil {
		return err
	}
	defer orows.Close()
	for orows.Next() {
		var rid, occ string
		if err := orows.Scan(&rid, &occ); err != nil {
			orows.Close()
			return err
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
		return err
	}

	// 充电桩视图（桩位资源容量 + 兼容车型 + 共享供电配额，05 §1）。
	crows, err := db.Query(ctx,
		`SELECT charger_id, resource_id, machine_types, power_quota_id
		 FROM rcs_core.chargers WHERE site_id=$1`, siteID)
	if err != nil {
		return err
	}
	defer crows.Close()
	for crows.Next() {
		var cid, rid string
		var machineTypes []string
		var quota *string
		if err := crows.Scan(&cid, &rid, &machineTypes, &quota); err != nil {
			return err
		}
		cv := &contract.ChargerView{ChargerID: cid, ResourceID: rid, MachineTypes: machineTypes}
		if quota != nil {
			cv.PowerQuotaID = *quota
			// 供电配额容量取自资源快照；未登记时留 0，由策略按缺省 1 处理（05 §1.3）。
			if qr := snap.Resources[*quota]; qr != nil {
				cv.PowerQuotaCapacity = qr.Capacity
			}
		}
		if rv := snap.Resources[rid]; rv != nil {
			cv.Capacity = rv.Capacity
			cv.Used = rv.Used
			cv.State = rv.State
		} else {
			cv.Capacity = 1
			cv.State = "RELEASED"
		}
		snap.Chargers[cid] = cv
	}
	return crows.Err()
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

// ---------- 分域调度（D15 接入四类策略插件） ----------

// Scheduler 是 rcs-core 的调度引擎：按域增量调度，四类策略（分配/路径/交通/充电）
// 经注册表选用（站点默认 + 域覆盖），主策略失败/超时/非法转基线；候选计算只读
// 内存快照，提交经冲突键队列（commit.go）限制并发（13 §2、§4）。
type Scheduler struct {
	store        *Store
	coord        *CommitCoordinator
	reg          *policy.Registry
	exec         *policy.Executor
	policyBudget time.Duration // 单次策略调用预算（有界执行）
}

// 默认策略调用预算与交通规划时域（D15 有界执行，13 §4.1）。
const (
	defaultPolicyBudget = 200 * time.Millisecond
	trafficHorizon      = 5 * time.Minute
	chargingHorizon     = 30 * time.Minute
)

// NewScheduler 构造调度引擎；writeWorkers 为提交事务并发上限（数据库连接预算内）。
// 注册内置基线与主策略实现；重复注册视为装配错误。
func NewScheduler(store *Store, writeWorkers int) *Scheduler {
	reg := policy.NewRegistry()
	if err := policy.RegisterDefaults(reg); err != nil {
		panic("ASSEMBLY_ERROR: 内置策略注册失败: " + err.Error())
	}
	store.SetPolicyRegistry(reg)
	return &Scheduler{
		store: store, coord: NewCommitCoordinator(store, writeWorkers),
		reg: reg, exec: policy.NewExecutor(),
		policyBudget: defaultPolicyBudget,
	}
}

// RegisterPolicy 追加注册策略实现（测试注入与扩展实现，重复键返回装配错误）。
func (sc *Scheduler) RegisterPolicy(impl policy.Implementation) error {
	return sc.reg.Register(impl)
}

// SetPolicyBudget 设置单次策略调用预算（有界执行，测试与调参入口）。
func (sc *Scheduler) SetPolicyBudget(budget time.Duration) {
	if budget > 0 {
		sc.policyBudget = budget
	}
}

// TaskDecision 是单个任务在本轮的结果。
type TaskDecision struct {
	TaskID         string
	VehicleID      string // granted 时实际提交分配的车辆（生产工作者推进任务状态用）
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

// scheduleDomainOnSnapshot 在给定快照上执行单个域一轮：按任务绑定的策略版本
// 分组调度（同轮共享同一快照容量视图，新旧策略同轮按统一容量争用，13 §5.2）。
func (sc *Scheduler) scheduleDomainOnSnapshot(ctx context.Context, snap *Snapshot, domainID string, taskIDs []string) *DomainResult {
	dr := &DomainResult{DomainID: domainID}
	dom := snap.Domains[domainID]
	if dom == nil {
		if len(taskIDs) > 0 {
			dr.Tasks = append(dr.Tasks, &TaskDecision{
				TaskID: taskIDs[0], Status: decisionSkip, Reason: "调度域未登记",
			})
		}
		return dr
	}
	now := time.Now().UTC()
	// 当前策略版本（任务绑定 0 = 无配置时使用当前版本）。
	currentCfg, err := sc.store.LoadPolicyConfig(ctx, snap.SiteID, 0)
	if err != nil {
		dr.Tasks = append(dr.Tasks, &TaskDecision{
			TaskID: taskIDs[0], Status: decisionRetry, Reason: "策略配置加载失败: " + err.Error(),
		})
		return dr
	}
	groups := make(map[uint64][]*TaskState)
	for _, taskID := range taskIDs {
		dec := &TaskDecision{TaskID: taskID, Status: decisionWait}
		t := snap.Tasks[taskID]
		switch {
		case t == nil:
			dec.Reason = "任务不在快照中"
		case dom.Frozen:
			dec.Reason = "域已冻结，暂停新放行"
		case snap.FrozenTasks[taskID]:
			// N04 §4.3 第 1 条：FORCED 工单建单即冻结整任务派发（新段/续段均为 0）。
			dec.Status = decisionSkip
			dec.Reason = "任务处于接管冻结中，整任务停派"
		case !schedulableState(t.State):
			dec.Reason = "任务未就绪（等待依赖或已进入执行）"
		case t.AssignedVehicle != "":
			dec.Status = decisionSkip
			dec.Reason = "任务已有车辆分配"
		default:
			rev := t.PolicyRevision
			if rev == 0 {
				rev = currentCfg.Revision
			}
			groups[rev] = append(groups[rev], t)
			continue
		}
		dr.Tasks = append(dr.Tasks, dec)
	}
	revs := make([]uint64, 0, len(groups))
	for rev := range groups {
		revs = append(revs, rev)
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i] < revs[j] })
	for _, rev := range revs {
		cfg, err := sc.store.LoadPolicyConfig(ctx, snap.SiteID, rev)
		if err != nil {
			for _, t := range groups[rev] {
				dr.Tasks = append(dr.Tasks, &TaskDecision{
					TaskID: t.TaskID, Status: decisionRetry,
					Reason: "策略版本配置加载失败: " + err.Error(),
				})
			}
			continue
		}
		sc.scheduleGroup(ctx, snap, domainID, cfg, groups[rev], dr, now)
	}
	return dr
}

// scheduleGroup 按版本配置调度一组任务：充电先行 → 批量分配 → 分层路径 →
// 滚动时窗 → 提交（主策略失败转基线，13 §4.2）。
func (sc *Scheduler) scheduleGroup(ctx context.Context, snap *Snapshot, domainID string,
	cfg *policy.Config, tasks []*TaskState, dr *DomainResult, now time.Time) {
	// 1. 充电策略先行：强制补电车辆排除业务分配（05 §1）。
	forced := sc.chargingRound(ctx, snap, cfg, domainID, now)

	// 2. 批量分配：每任务候选车辆与代价矩阵（只读快照预计算）。
	ready := make([]*TaskState, 0, len(tasks))
	for _, t := range tasks {
		ready = append(ready, t)
	}
	assignments, unassigned := sc.assignRound(ctx, snap, cfg, domainID, ready, forced, now)
	for _, t := range ready {
		if reason, ok := unassigned[t.TaskID]; ok {
			dr.Tasks = append(dr.Tasks, &TaskDecision{
				TaskID: t.TaskID, Status: decisionWait, Reason: reason,
			})
		}
	}

	// 3. 分层路径：为匹配生成有界备选（保护资源封路，13 §3.2）。
	requests := make([]*contract.TrafficRequest, 0, len(assignments))
	type routePair struct {
		taskID    string
		vehicleID string
		route     *contract.Route
	}
	pairs := make([]routePair, 0, len(assignments))
	for _, a := range assignments {
		t := snap.Tasks[a.TaskID]
		v := snap.Vehicles[a.VehicleID]
		if t == nil || v == nil {
			continue
		}
		routeRes := sc.planRoutes(ctx, snap, cfg, v, t, now)
		if len(routeRes.Routes) == 0 {
			dr.Tasks = append(dr.Tasks, &TaskDecision{
				TaskID: a.TaskID, Status: decisionWait, Reason: routeRes.Reason,
			})
			continue
		}
		// 起点即目标：路线为空，无需交通资源预约，仍提交一次“无移动段”分配，
		// 以原子写入车辆唯一分配并复用既有任务放行事务边界。
		if len(routeRes.Routes[0].Edges) == 0 {
			sc.commitGrant(ctx, snap, domainID, a.TaskID, a.VehicleID, nil, dr)
			continue
		}
		pairs = append(pairs, routePair{taskID: a.TaskID, vehicleID: a.VehicleID, route: routeRes.Routes[0]})
		requests = append(requests, &contract.TrafficRequest{
			TaskID: a.TaskID, VehicleID: a.VehicleID, Route: routeRes.Routes[0],
			Priority: int32(t.Priority), WaitAge: 0,
		})
	}

	// 4. 滚动时窗交通：进入顺序、首段时窗与等待方案（13 §3.3）。
	trafficRes := sc.scheduleTraffic(ctx, snap, cfg, domainID, requests, now)
	grantByTask := make(map[string]*contract.TrafficGrant)
	for _, g := range trafficRes.Grants {
		grantByTask[g.TaskID] = g
	}
	vehicleByTask := make(map[string]string, len(requests))
	for _, r := range requests {
		vehicleByTask[r.TaskID] = r.VehicleID
	}
	for _, w := range trafficRes.Waits {
		dr.Tasks = append(dr.Tasks, &TaskDecision{
			TaskID: w.TaskID, Status: decisionWait, Reason: w.Reason,
		})
		// 记录等待边（存在任何持有者身份即入图：任务/车辆/预约/交接单，03 §3.4）。
		// 设施（电梯轿厢/井道/门）持有者可能没有车辆身份，只靠预约与交接单可追溯；
		// 阻塞方任务为空时边仍保留（0032 的 blocker 侧允许为空），供控制台与对账定位。
		if w.BlockerTaskID != "" || w.BlockerHandoffID != "" || w.BlockerReservationID != "" {
			reason := "capacity"
			if w.BlockerHandoffID != "" || w.BlockerReservationID != "" {
				reason = "facility_capacity:handoff=" + w.BlockerHandoffID +
					":reservation=" + w.BlockerReservationID
			}
			_ = sc.store.RecordWaitEdge(ctx, snap.SiteID, domainID, w.TaskID,
				vehicleByTask[w.TaskID], w.ResourceID,
				w.BlockerTaskID, w.BlockerVehicleID, reason)
		}
	}

	// 5. 提交首段进入许可（核心事务复核版本、容量与观测新鲜度，13 §4.3）。
	for _, p := range pairs {
		g := grantByTask[p.taskID]
		if g == nil {
			continue // 已在 waits 中记录
		}
		sc.commitGrant(ctx, snap, domainID, p.taskID, p.vehicleID, g.Grant, dr)
	}
}

// resolveKindConfig 解析某类策略的有效配置（域覆盖优先、站点默认补齐；无配置用基线）。
func resolveKindConfig(cfg *policy.Config, domainID string, kind contract.PolicyKind) policy.KindConfig {
	if kc, ok := cfg.Resolve(domainID, kind); ok {
		return kc
	}
	// 无配置：用内置基线（D14 基线行为，13 §4.2 主策略失败回退基线）。
	return baselineKindConfig(kind)
}

// baselineKindConfig 返回内置基线策略引用（无配置时的默认行为）。
func baselineKindConfig(kind contract.PolicyKind) policy.KindConfig {
	kc := policy.KindConfig{Kind: kind, Enabled: true}
	switch kind {
	case contract.KindAssignment:
		kc.PolicyID, kc.ImplementationVersion = "baseline.greedy", "1.0"
	case contract.KindRoute:
		kc.PolicyID, kc.ImplementationVersion = "baseline.dijkstra", "1.0"
	case contract.KindTraffic:
		kc.PolicyID, kc.ImplementationVersion = "baseline.sequential", "1.0"
	case contract.KindCharging:
		kc.PolicyID, kc.ImplementationVersion = "baseline.fixed", "1.0"
	}
	return kc
}

// ---------- 充电先行 ----------

// chargingRound 执行充电策略并提交补电预约（桩位 + 供电配额），返回已提交的
// 强制补电车辆集合（05 §1：先安排逼近保护下限的车辆，主策略失败转基线）。
func (sc *Scheduler) chargingRound(ctx context.Context, snap *Snapshot, cfg *policy.Config,
	domainID string, now time.Time) map[string]bool {
	forced := make(map[string]bool)
	kc := resolveKindConfig(cfg, domainID, contract.KindCharging)
	main, ok := sc.reg.Lookup(contract.KindCharging, kc.PolicyID, kc.ImplementationVersion, kc.InterfaceVersion)
	if !ok {
		return forced
	}
	baseline, bok := sc.reg.Lookup(contract.KindCharging,
		kc.FallbackPolicyID, kc.FallbackImplementationVersion, kc.InterfaceVersion)
	if !bok {
		baseline, _ = sc.reg.Lookup(contract.KindCharging, "baseline.fixed", "1.0", "v1")
	}
	// 域内车辆（稳定排序）与站点充电桩（共享容量，03 §4）。
	vehicles := make([]*contract.VehicleState, 0, len(snap.Vehicles))
	for _, v := range snap.Vehicles {
		if v.DomainID == domainID {
			vehicles = append(vehicles, v)
		}
	}
	sort.Slice(vehicles, func(i, j int) bool { return vehicles[i].VehicleID < vehicles[j].VehicleID })
	chargers := make([]*contract.ChargerView, 0, len(snap.Chargers))
	for _, cv := range snap.Chargers {
		chargers = append(chargers, cv)
	}
	sort.Slice(chargers, func(i, j int) bool { return chargers[i].ChargerID < chargers[j].ChargerID })
	in := contract.ChargingInput{
		SiteID: snap.SiteID, DomainID: domainID, Vehicles: vehicles, Chargers: chargers,
		Params: policy.ChargingParamsOf(kc.Parameters),
		Budget: sc.policyBudget, Seed: 0, Now: now,
	}
	mainKey := contract.PolicyID{Kind: contract.KindCharging, PolicyID: kc.PolicyID,
		ImplementationVersion: kc.ImplementationVersion, InterfaceVersion: kc.InterfaceVersion}.Key()
	var result contract.ChargingResult
	if kc.Enabled {
		res, outcome, err := sc.exec.Charging(ctx, mainKey, sc.policyBudget, func(ctx context.Context) (contract.ChargingResult, error) {
			return main.Charging.Recommend(ctx, in)
		})
		if policy.FallbackNeeded(outcome) {
			res, outcome, err = sc.exec.Charging(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.ChargingResult, error) {
				return baseline.Charging.Recommend(ctx, in)
			})
		}
		if err != nil {
			return forced // 基线也失败：充电禁用，本域仍可调度（独立冲突组继续）
		}
		result = res
	} else {
		// 主实现停用：直接启用兼容基线（13 §5.1）。
		res, _, err := sc.exec.Charging(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.ChargingResult, error) {
			return baseline.Charging.Recommend(ctx, in)
		})
		if err != nil {
			return forced
		}
		result = res
	}
	// 强制补电车辆一律排除业务分配（05 §1 先标记逼近保护下限的车辆为强制补电；
	// 无可行充电目标时保持等待并告警）。
	for _, d := range result.Decisions {
		if d.Forced {
			forced[d.VehicleID] = true
		}
	}
	for _, rj := range result.Rejected {
		if rj.Forced {
			forced[rj.VehicleID] = true
		}
	}
	// 提交补电预约（桩位 + 供电配额）。
	for _, d := range result.Decisions {
		v := snap.Vehicles[d.VehicleID]
		cv := snap.Chargers[d.ChargerID]
		if v == nil || cv == nil {
			continue
		}
		grants := make([]SegmentGrant, 0, 2)
		rv := snap.Resources[cv.ResourceID]
		if rv == nil {
			rv = &ResourceView{ResourceID: cv.ResourceID, Capacity: 1, State: "RELEASED"}
		}
		grants = append(grants, SegmentGrant{
			ResourceID: cv.ResourceID, ConflictGroupID: rv.ConflictGroupID,
			CapacityUnit: 1, WindowStart: now,
			WindowEnd:           now.Add(policy.ChargingParamsOf(kc.Parameters).MinChargeTime + trafficClearance),
			ExpectedAuthVersion: rv.AuthorizationVersion, ExpectedCapacity: rv.Capacity,
		})
		if cv.PowerQuotaID != "" {
			qr := snap.Resources[cv.PowerQuotaID]
			if qr == nil {
				qr = &ResourceView{ResourceID: cv.PowerQuotaID, Capacity: 1, State: "RELEASED"}
			}
			grants = append(grants, SegmentGrant{
				ResourceID: cv.PowerQuotaID, ConflictGroupID: qr.ConflictGroupID,
				CapacityUnit: 1, WindowStart: now, WindowEnd: now.Add(chargingHorizon),
				ExpectedAuthVersion: qr.AuthorizationVersion, ExpectedCapacity: qr.Capacity,
			})
		}
		if _, err := sc.coord.SubmitCharging(ctx, &ChargingIntent{
			SiteID: snap.SiteID, DomainID: domainID, VehicleID: d.VehicleID,
			ExpectedOwnershipVersion: v.OwnershipVersion,
			VehicleMode:              int32(v.Mode), VehicleObservedAt: v.ObservedAt,
			DispatchEpoch: snap.DispatchEpoch, Grants: grants,
		}); err != nil {
			continue // 容量/版本竞争：本次补电未提交，下一轮重算
		}
	}
	return forced
}

// baselineKey 返回基线实现键（无配置时用内置基线）。
func baselineKey(kc policy.KindConfig) string {
	fb := kc.FallbackPolicyID
	fbVer := kc.FallbackImplementationVersion
	if fb == "" {
		return ""
	}
	if fbVer == "" {
		fbVer = "1.0"
	}
	return contract.PolicyID{Kind: kc.Kind, PolicyID: fb,
		ImplementationVersion: fbVer, InterfaceVersion: kc.InterfaceVersion}.Key()
}

// ---------- 批量分配 ----------

// assignRound 批量匹配任务与车辆（主策略最小费用最大流，基线贪心；失败转基线）。
func (sc *Scheduler) assignRound(ctx context.Context, snap *Snapshot, cfg *policy.Config,
	domainID string, tasks []*TaskState, forced map[string]bool, now time.Time) ([]*contract.Assignment, map[string]string) {
	kc := resolveKindConfig(cfg, domainID, contract.KindAssignment)
	main, ok := sc.reg.Lookup(contract.KindAssignment, kc.PolicyID, kc.ImplementationVersion, kc.InterfaceVersion)
	baseline, bok := sc.reg.Lookup(contract.KindAssignment, kc.FallbackPolicyID, kc.FallbackImplementationVersion, kc.InterfaceVersion)
	if !ok {
		return nil, nil
	}
	if !bok {
		baseline, _ = sc.reg.Lookup(contract.KindAssignment, "baseline.greedy", "1.0", "v1")
	}
	// 候选车辆与代价矩阵（只读快照预计算，策略不发起路径搜索，13 §3.1）。
	params := policy.AssignmentParamsOf(kc.Parameters)
	candidates, costs := sc.buildAssignmentMatrix(snap, domainID, tasks, forced, now, params)
	in := contract.AssignmentInput{
		SiteID: snap.SiteID, DomainID: domainID,
		Tasks: tasks, Vehicles: sc.domainVehicles(snap, domainID),
		Candidates: candidates, Costs: costs,
		Params: params,
		Budget: sc.policyBudget, Seed: 0, Now: now,
	}
	mainKey := contract.PolicyID{Kind: contract.KindAssignment, PolicyID: kc.PolicyID,
		ImplementationVersion: kc.ImplementationVersion, InterfaceVersion: kc.InterfaceVersion}.Key()
	var result contract.AssignmentResult
	if kc.Enabled {
		res, outcome, err := sc.exec.Assignment(ctx, mainKey, sc.policyBudget, func(ctx context.Context) (contract.AssignmentResult, error) {
			return main.Assignment.Assign(ctx, in)
		})
		if policy.FallbackNeeded(outcome) {
			res, outcome, err = sc.exec.Assignment(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.AssignmentResult, error) {
				return baseline.Assignment.Assign(ctx, in)
			})
		}
		if err != nil {
			return nil, nil // 分配失败：本轮保持等待
		}
		result = res
	} else {
		res, _, err := sc.exec.Assignment(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.AssignmentResult, error) {
			return baseline.Assignment.Assign(ctx, in)
		})
		if err != nil {
			return nil, nil
		}
		result = res
	}
	reasons := make(map[string]string, len(result.Unassigned))
	for _, u := range result.Unassigned {
		reasons[u.TaskID] = u.Reason
	}
	return result.Assignments, reasons
}

// buildAssignmentMatrix 构建每任务的候选车辆与代价矩阵（过滤归属/车型/模式/新鲜/
// 空闲/在途/强制补电；代价 = 路径基线最短到达时间）。候选按到达代价升序截断，
// 同代价按车辆 ID 稳定排序；K 来自调度配置 maxCandidatesPerTask（缺省 8）。
func (sc *Scheduler) buildAssignmentMatrix(snap *Snapshot, domainID string, tasks []*TaskState,
	forced map[string]bool, now time.Time, params contract.AssignmentParams) (map[string][]string, map[string]map[string]time.Duration) {
	blocked := protectedResources(snap)
	candidates := make(map[string][]string, len(tasks))
	costs := make(map[string]map[string]time.Duration, len(tasks))
	for _, t := range tasks {
		var cands []string
		costs[t.TaskID] = make(map[string]time.Duration)
		// 指定车辆约束。
		if t.RequestedVehicle != "" {
			if v := snap.Vehicles[t.RequestedVehicle]; v != nil &&
				vehicleEligible(v, domainID, t, now) && !forced[v.VehicleID] {
				if cost, ok := policy.PathCost(snap, v.PositionNode, t.StationNode, v.MachineType, blocked); ok {
					costs[t.TaskID][v.VehicleID] = cost
					cands = append(cands, v.VehicleID)
				}
			}
		} else {
			for _, v := range snap.Vehicles {
				if !vehicleEligible(v, domainID, t, now) || forced[v.VehicleID] {
					continue
				}
				if cost, ok := policy.PathCost(snap, v.PositionNode, t.StationNode, v.MachineType, blocked); ok {
					costs[t.TaskID][v.VehicleID] = cost
					cands = append(cands, v.VehicleID)
				}
			}
		}
		// 按到达代价升序；同代价按 ID，保证结果可重复。
		sort.Slice(cands, func(i, j int) bool {
			ci, cj := costs[t.TaskID][cands[i]], costs[t.TaskID][cands[j]]
			if ci != cj {
				return ci < cj
			}
			return cands[i] < cands[j]
		})
		k := int(params.MaxCandidatesPerTask)
		if k < 1 {
			k = 8
		}
		if len(cands) > k {
			cands = cands[:k]
		}
		candidates[t.TaskID] = cands
	}
	return candidates, costs
}

// domainVehicles 返回域内车辆列表（稳定排序）。
func (sc *Scheduler) domainVehicles(snap *Snapshot, domainID string) []*contract.VehicleState {
	var out []*contract.VehicleState
	for _, v := range snap.Vehicles {
		if v.DomainID == domainID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VehicleID < out[j].VehicleID })
	return out
}

// ---------- 分层路径 ----------

// planRoutes 为匹配生成有界备选路径（主策略 A*，基线 Dijkstra；失败转基线）。
func (sc *Scheduler) planRoutes(ctx context.Context, snap *Snapshot, cfg *policy.Config,
	v *VehicleState, t *TaskState, now time.Time) contract.RouteResult {
	return sc.planRoutesTo(ctx, snap, cfg, v, t.StationNode, now)
}

// planRoutesTo 生成到指定终点的有界备选路径：续段规划与首段调度共用同一路径策略
// 与同一份快照约束（机型限制、保护资源封路、有界步数、主策略失败转基线），
// 避免续段走另一套搜索而绕开调度约束。
func (sc *Scheduler) planRoutesTo(ctx context.Context, snap *Snapshot, cfg *policy.Config,
	v *VehicleState, goalNode string, now time.Time) contract.RouteResult {
	kc := resolveKindConfig(cfg, v.DomainID, contract.KindRoute)
	main, ok := sc.reg.Lookup(contract.KindRoute, kc.PolicyID, kc.ImplementationVersion, kc.InterfaceVersion)
	baseline, bok := sc.reg.Lookup(contract.KindRoute, kc.FallbackPolicyID, kc.FallbackImplementationVersion, kc.InterfaceVersion)
	if !ok {
		return contract.RouteResult{}
	}
	if !bok {
		baseline, _ = sc.reg.Lookup(contract.KindRoute, "baseline.dijkstra", "1.0", "v1")
	}
	in := contract.RouteInput{
		SiteID: snap.SiteID, Snapshot: snap, Vehicle: v, GoalNode: goalNode,
		MachineType: v.MachineType, Blocked: protectedResources(snap), K: maxRouteAlternates,
		Budget: sc.policyBudget, Seed: 0, Now: now,
	}
	mainKey := contract.PolicyID{Kind: contract.KindRoute, PolicyID: kc.PolicyID,
		ImplementationVersion: kc.ImplementationVersion, InterfaceVersion: kc.InterfaceVersion}.Key()
	var result contract.RouteResult
	if kc.Enabled {
		res, outcome, err := sc.exec.Route(ctx, mainKey, sc.policyBudget, func(ctx context.Context) (contract.RouteResult, error) {
			return main.Route.Plan(ctx, in)
		})
		if policy.FallbackNeeded(outcome) {
			res, outcome, err = sc.exec.Route(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.RouteResult, error) {
				return baseline.Route.Plan(ctx, in)
			})
		}
		if err != nil {
			return contract.RouteResult{Reason: "路径策略执行失败，保持等待"}
		}
		result = res
	} else {
		res, _, err := sc.exec.Route(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.RouteResult, error) {
			return baseline.Route.Plan(ctx, in)
		})
		if err != nil {
			return contract.RouteResult{Reason: "路径基线执行失败，保持等待"}
		}
		result = res
	}
	return result
}

// SegmentPlan 是续段规划结果（D+A）：是否可得、是否已在目标节点、下一段有向边，
// 以及该段的等待点/资源容量约束（提交授权时按同一口径复核）。
type SegmentPlan struct {
	Found   bool
	Arrived bool
	Hop     graphHop
	Reason  string
	NoRoute bool
	// Blocked 表示不可达是封路/保护导致（不封路时可达），调用方应保持等待，
	// 不得回退“已授权前缀”继续推进。
	Blocked      bool
	WaitPointID  string
	WaitCapacity int32
}

// PlanContinuationSegment 用与调度同口径的路径策略计算续段的下一段（D+A）：
//   - 调度域：车辆所属域必须已登记且未冻结；
//   - 机型：任务要求机型与车辆机型不一致即不可得；
//   - 禁行：保护资源（实占/未知）所在边由路径策略封路；
//   - 等待点与冲突组容量：按快照容量视图在提交授权时复核（这里返回约束）。
//
// 起点使用车辆最新可信图节点（startNode），避免快照位置滞后导致规划起点漂移。
func (sc *Scheduler) PlanContinuationSegment(ctx context.Context, siteID, taskID, vehicleID,
	startNode, goalNode string) (SegmentPlan, error) {
	out := SegmentPlan{}
	snap, err := sc.store.BuildSnapshot(ctx, siteID, []string{taskID})
	if err != nil {
		return out, err
	}
	t := snap.Tasks[taskID]
	if t == nil {
		out.Reason = "任务不在调度快照中"
		return out, nil
	}
	// N04 §4.3 第 1 条：接管冻结期间不产生续段意图（在途命令仍按原回执链收尾）。
	if snap.FrozenTasks[taskID] {
		out.Reason = "任务处于接管冻结中，暂停续段"
		return out, nil
	}
	v := snap.Vehicles[vehicleID]
	if v == nil {
		out.Reason = "车辆不在调度快照中（无可信状态）"
		return out, nil
	}
	dom := snap.Domains[v.DomainID]
	if dom == nil {
		out.Reason = "调度域未登记"
		return out, nil
	}
	if dom.Frozen {
		out.Reason = "调度域已冻结，暂停放行"
		return out, nil
	}
	if t.RequiredMachineType != "" && t.RequiredMachineType != v.MachineType {
		out.Reason = "任务要求机型与车辆机型不一致"
		return out, nil
	}
	goal := goalNode
	if goal == "" {
		goal = t.StationNode
	}
	if goal == "" {
		out.Reason = "缺少目标节点"
		return out, nil
	}
	planned := *v
	if startNode != "" {
		planned.PositionNode = startNode
	}
	if planned.PositionNode == "" {
		out.Reason = "车辆缺少可信位置节点"
		return out, nil
	}
	if planned.PositionNode == goal {
		out.Found, out.Arrived = true, true
		return out, nil
	}
	cfg, err := sc.store.LoadPolicyConfig(ctx, snap.SiteID, t.PolicyRevision)
	if err != nil {
		return out, err
	}
	res := sc.planRoutesTo(ctx, snap, cfg, &planned, goal, time.Now().UTC())
	if len(res.Routes) == 0 {
		out.Reason = res.Reason
		out.NoRoute = true
		out.Blocked = res.Blocked
		return out, nil
	}
	route := res.Routes[0]
	if len(route.Edges) == 0 {
		out.Found, out.Arrived = true, true
		return out, nil
	}
	edge := route.Edges[0]
	out.Hop = graphHop{
		EdgeID: edge.EdgeID, StartNode: edge.StartNode, EndNode: edge.EndNode,
		Cost: edge.Cost.Seconds(), ResourceID: edge.ResourceID,
	}
	out.WaitPointID, out.WaitCapacity = edge.WaitPointID, edge.WaitCapacity
	// 等待点容量在授权事务内复核（CommitContinuationSegment）：规划阶段不预判，
	// 因为本任务已持有的等待位会占用快照容量，预判会把同段重试误判成“等待点已满”。
	// 冲突组容量：资源当前已满则不可放行。本任务已持有的占用不计入“他人占用”，
	// 否则同段重试会被自己的预约判成容量已满；容量权威复核仍在授权事务内。
	if edge.ResourceID != "" {
		rv := snap.Resources[edge.ResourceID]
		if rv == nil {
			out.Reason = "资源未登记授权父行"
			return out, nil
		}
		if rv.State == "OCCUPIED" || rv.State == "UNKNOWN" || rv.State == "FROZEN" {
			out.Reason = "资源处于现场保护（" + rv.State + "）"
			return out, nil
		}
		own := int32(0)
		for _, h := range rv.Holders {
			if h.TaskID == taskID {
				own++
			}
		}
		if rv.Capacity > 0 && rv.Used-own >= rv.Capacity {
			out.Reason = "资源容量已满"
			return out, nil
		}
	}
	out.Found = true
	return out, nil
}

// ---------- 滚动时窗交通 ----------
// scheduleTraffic 整批请求在滚动时域内协调进入顺序（主策略滚动时窗，基线逐车）。
func (sc *Scheduler) scheduleTraffic(ctx context.Context, snap *Snapshot, cfg *policy.Config,
	domainID string, requests []*contract.TrafficRequest, now time.Time) contract.TrafficResult {
	kc := resolveKindConfig(cfg, domainID, contract.KindTraffic)
	main, ok := sc.reg.Lookup(contract.KindTraffic, kc.PolicyID, kc.ImplementationVersion, kc.InterfaceVersion)
	baseline, bok := sc.reg.Lookup(contract.KindTraffic, kc.FallbackPolicyID, kc.FallbackImplementationVersion, kc.InterfaceVersion)
	if !ok {
		return contract.TrafficResult{}
	}
	if !bok {
		baseline, _ = sc.reg.Lookup(contract.KindTraffic, "baseline.sequential", "1.0", "v1")
	}
	in := contract.TrafficInput{
		SiteID: snap.SiteID, DomainID: domainID, Snapshot: snap,
		Requests: requests, Now: now, Horizon: trafficHorizon,
	}
	mainKey := contract.PolicyID{Kind: contract.KindTraffic, PolicyID: kc.PolicyID,
		ImplementationVersion: kc.ImplementationVersion, InterfaceVersion: kc.InterfaceVersion}.Key()
	var result contract.TrafficResult
	if kc.Enabled {
		res, outcome, err := sc.exec.Traffic(ctx, mainKey, sc.policyBudget, func(ctx context.Context) (contract.TrafficResult, error) {
			return main.Traffic.Schedule(ctx, in)
		})
		if policy.FallbackNeeded(outcome) {
			res, outcome, err = sc.exec.Traffic(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.TrafficResult, error) {
				return baseline.Traffic.Schedule(ctx, in)
			})
		}
		if err != nil {
			return contract.TrafficResult{}
		}
		result = res
	} else {
		res, _, err := sc.exec.Traffic(ctx, baselineKey(kc), sc.policyBudget, func(ctx context.Context) (contract.TrafficResult, error) {
			return baseline.Traffic.Schedule(ctx, in)
		})
		if err != nil {
			return contract.TrafficResult{}
		}
		result = res
	}
	return result
}

// commitGrant 提交单个首段进入许可（版本/容量竞争 → retry，13 §4.2 丢弃旧候选重算）。
func (sc *Scheduler) commitGrant(ctx context.Context, snap *Snapshot, domainID, taskID, vehicleID string,
	g *SegmentGrant, dr *DomainResult) {
	t := snap.Tasks[taskID]
	v := snap.Vehicles[vehicleID]
	if t == nil || v == nil {
		return
	}
	grants := []SegmentGrant{}
	if g != nil {
		grants = append(grants, *g)
	}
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
		Grants:                   grants,
		NoMovement:               g == nil,
	}
	res, err := sc.coord.Submit(ctx, intent)
	dec := &TaskDecision{TaskID: taskID, Status: decisionWait}
	switch {
	case err == nil:
		dec.Status = decisionGranted
		dec.VehicleID = vehicleID
		dec.ReservationIDs = res.ReservationIDs
		if g == nil {
			dec.Reason = "起点即目标站点，无需移动"
		}
		if res.AlreadyCommitted {
			dec.Reason = "意图已提交（幂等重放）"
		}
	case isVersionConflict(err):
		dec.Status = decisionRetry
		dec.Reason = "版本竞争：快照已过期，丢弃旧候选重算"
	case isCapacityConflict(err):
		dec.Status = decisionRetry
		dec.Reason = "容量竞争：提交时容量已满，丢弃旧候选重算"
	default:
		dec.Reason = err.Error()
	}
	dr.Tasks = append(dr.Tasks, dec)
}

// ---------- 车辆资格与就绪判断 ----------

// vehicleEligible 车辆资格：归属本域、空闲未分配、无在途交接、自动模式、
// 车型匹配且观测新鲜（13 §3.1 排除非自动、状态过期与已有互斥任务的车辆）。
func vehicleEligible(v *VehicleState, domainID string, t *TaskState, now time.Time) bool {
	if v.DomainID != domainID || v.AssignedTask != "" || v.InTransfer != "" {
		return false
	}
	if v.Mode != rcsv1.DeviceSnapshot_AUTOMATIC {
		return false
	}
	if t.RequiredMachineType != "" && v.MachineType != t.RequiredMachineType {
		return false
	}
	if !vehicleFresh(v, now) {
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

// schedulableState 判断任务可参与本轮调度：已受理或就绪（等待依赖与执行中除外）。
func schedulableState(st rcsv1.TaskState) bool {
	switch st {
	case rcsv1.TaskState_TASK_ACCEPTED, rcsv1.TaskState_TASK_READY:
		return true
	}
	return false
}
