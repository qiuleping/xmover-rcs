package core

// 首段交通管制（03统一资源交通与地图.md §3、13算法插件化设计与实现逻辑.md §3.3）：
// 预约时窗、容量水位（预约+授权+实占+未知，同一授权只计一次）、冲突组互斥、
// 段末等待点容量、共享资源跨域统一仲裁、等待图记录与死锁恢复（闭环撤未放行
// 预约，独立冲突组/域继续）。交通计算只读内存快照，放行前核心事务复核（commit.go）。

import (
	"context"
	"sort"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// 交通拒绝原因代码。
const (
	trafficErrNoRoute         = "NO_ROUTE"
	trafficErrCapacity        = "CAPACITY"
	trafficErrWaitPointFull   = "WAIT_POINT_FULL"
	trafficErrProtected       = "PROTECTED"
	trafficErrConflictGroup   = "CONFLICT_GROUP_BLOCKED"
	trafficErrResourceUnknown = "RESOURCE_UNKNOWN"
)

// 交通管制清空时间（进入许可时窗覆盖车辆与载荷通过及必要清空时间，13 §3.3.2）。
const trafficClearance = 2 * time.Second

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
	case trafficErrCapacity:
		return "资源容量不足: " + e.ResourceID
	case trafficErrWaitPointFull:
		return "等待点已满: " + e.WaitPointID
	case trafficErrProtected:
		return "资源保护中（实占/未知）: " + e.ResourceID
	case trafficErrConflictGroup:
		return "冲突组互斥保护: " + e.ResourceID
	case trafficErrResourceUnknown:
		return "资源未登记: " + e.ResourceID
	case trafficErrNoRoute:
		return "无可行路径"
	}
	return "交通管制拒绝: " + e.Code
}

// SegmentGrant 是首段进入许可候选（窗口覆盖路段占用与清空时间）。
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

// firstSegmentGrant 对候选路径首段生成可预约的进入许可候选（只读快照，03 §3.2）。
// 放行条件：资源容量水位、冲突组互斥、段末合法等待点容量与时窗。
func firstSegmentGrant(snap *Snapshot, route []*GraphEdge, t *TaskState, v *VehicleState, now time.Time) (*SegmentGrant, error) {
	if len(route) == 0 {
		return nil, &TrafficError{Code: trafficErrNoRoute}
	}
	first := route[0]
	rv := snap.Resources[first.ResourceID]
	if rv == nil {
		return nil, &TrafficError{Code: trafficErrResourceUnknown, ResourceID: first.ResourceID}
	}
	// 资源保护：实占/未知期间不可放行（03 §2）。
	if rv.State == "OCCUPIED" || rv.State == "UNKNOWN" {
		return nil, &TrafficError{Code: trafficErrProtected, ResourceID: first.ResourceID}
	}
	// 冲突组互斥：同组其他资源处于保护时不可放行（跨版本统一互斥空间，03 §1）。
	for _, other := range snap.ConflictGroups[first.ConflictGroupID] {
		if other == first.ResourceID {
			continue
		}
		if orv := snap.Resources[other]; orv != nil && (orv.State == "OCCUPIED" || orv.State == "UNKNOWN") {
			return nil, &TrafficError{Code: trafficErrConflictGroup, ResourceID: first.ResourceID}
		}
	}
	// 容量水位：预约+授权+实占+未知（各计一次）。
	if rv.Used+1 > rv.Capacity {
		te := &TrafficError{Code: trafficErrCapacity, ResourceID: first.ResourceID}
		if len(rv.Holders) > 0 {
			te.BlockerTaskID = rv.Holders[0].TaskID
			te.BlockerVehicleID = rv.Holders[0].VehicleID
		}
		return nil, te
	}
	// 段末等待点容量（放行需合法段末等待点，03 §2）。
	if wp := snap.WaitPoints[first.WaitPointID]; wp != nil && wp.Used+1 > first.WaitCapacity {
		return nil, &TrafficError{
			Code: trafficErrWaitPointFull, ResourceID: first.ResourceID, WaitPointID: first.WaitPointID,
		}
	}
	// 时窗：进入 = now，占用覆盖整段通过及清空时间。
	end := now.Add(first.Cost + trafficClearance)
	return &SegmentGrant{
		ResourceID:          first.ResourceID,
		ConflictGroupID:     first.ConflictGroupID,
		WaitPointID:         first.WaitPointID,
		WaitPointCapacity:   first.WaitCapacity,
		CapacityUnit:        1,
		WindowStart:         now,
		WindowEnd:           end,
		ExpectedAuthVersion: rv.AuthorizationVersion,
		ExpectedCapacity:    rv.Capacity,
	}, nil
}

// ---------- 等待图（死锁检测输入，03 §3.4） ----------

// RecordWaitEdge 记录任务等待资源（阻塞者 = 资源当前持有任务）。
// 同任务同资源只保留一条（确定性边键幂等，重启后可重建等待图）。
func (s *Store) RecordWaitEdge(ctx context.Context, siteID, domainID, waiterTask, waiterVehicle,
	resourceID, blockerTask, blockerVehicle, reason string) error {
	if waiterTask == "" || resourceID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 等待边缺少任务或资源")
	}
	edgeID := "we-" + siteID + "-" + waiterTask + "-" + resourceID
	_, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.wait_edges
		 (edge_id, site_id, domain_id, waiter_task_id, waiter_vehicle_id, resource_id,
		  blocker_task_id, blocker_vehicle_id, reason)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT (edge_id) DO NOTHING`,
		edgeID, siteID, domainID, waiterTask, nullableString(waiterVehicle), resourceID,
		nullableString(blockerTask), nullableString(blockerVehicle), nullableString(reason))
	return err
}

// ClearWaitEdge 清除任务对指定资源的等待记录（放行后不再作为阻塞输入）。
func (s *Store) ClearWaitEdge(ctx context.Context, siteID, taskID, resourceID string) error {
	_, err := s.db.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges
		 WHERE site_id=$1 AND waiter_task_id=$2 AND resource_id=$3`,
		siteID, taskID, resourceID)
	return err
}

// ---------- 超窗撤销与死锁恢复 ----------

// RevokeExpiredReservations 撤销未放行的超窗预约（RESERVED 且窗口已过且无实占），
// 已授权进入与实占保持保护（03 §3.3 晚到超窗重算未放行区间，已发放许可与实占
// 按现场证据推进）。返回撤销条数。
func (s *Store) RevokeExpiredReservations(ctx context.Context, siteID string) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 未放行且窗口已过、且现场无实占的预约可撤销。
	affected := make(map[string]bool)
	rows, err := tx.Query(ctx,
		`SELECT reservation_id, physical_resource_id FROM rcs_core.resource_reservations rr
		 WHERE rr.site_id=$1 AND rr.state='RESERVED' AND rr.window_end < now()
		   AND NOT EXISTS (SELECT 1 FROM rcs_core.device_occupancy o
		     WHERE o.site_id=rr.site_id AND o.physical_resource_id=rr.physical_resource_id
		       AND o.occupancy IN ('occupied','unknown'))`,
		siteID)
	if err != nil {
		return 0, err
	}
	revoked := 0
	for rows.Next() {
		var rid, resourceID string
		if err := rows.Scan(&rid, &resourceID); err != nil {
			rows.Close()
			return 0, err
		}
		affected[resourceID] = true
		revoked++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if revoked == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.resource_reservations SET state='RELEASED', released_at=now(), updated_at=now()
		 WHERE site_id=$1 AND state='RESERVED' AND window_end < now()
		   AND NOT EXISTS (SELECT 1 FROM rcs_core.device_occupancy o
		     WHERE o.site_id=resource_reservations.site_id
		       AND o.physical_resource_id=resource_reservations.physical_resource_id
		       AND o.occupancy IN ('occupied','unknown'))`,
		siteID); err != nil {
		return 0, err
	}
	if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, affected); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return revoked, nil
}

// DeadlockResult 是死锁检测与解除结果。
type DeadlockResult struct {
	Cycles  [][]string // 检测到的闭环（任务列表）
	Revoked []string   // 撤销的预约 ID
	Frozen  []string   // 含不可撤销保护的闭环涉及的域（暂停新放行）
}

// ResolveDeadlocks 检测等待图闭环：先撤销闭环内任务未放行的预约（RESERVED）；
// 闭环含已授权/实占保护时冻结相关域新放行并告警（03 §3.4 独立冲突组/域继续）。
func (s *Store) ResolveDeadlocks(ctx context.Context, siteID string) (*DeadlockResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 等待图：waiter_task → blocker_task（跳过无阻塞者的边）。
	graph := make(map[string][]string)
	rows, err := tx.Query(ctx,
		`SELECT waiter_task_id, blocker_task_id FROM rcs_core.wait_edges
		 WHERE site_id=$1 AND waiter_task_id IS NOT NULL AND blocker_task_id IS NOT NULL`,
		siteID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var waiter, blocker string
		if err := rows.Scan(&waiter, &blocker); err != nil {
			rows.Close()
			return nil, err
		}
		graph[waiter] = append(graph[waiter], blocker)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	cycles := detectCycles(graph)
	res := &DeadlockResult{}
	if len(cycles) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return res, nil
	}
	res.Cycles = cycles

	// 环内任务：撤销未放行预约；涉及授权/实占保护的域冻结。
	tasksInCycles := make(map[string]bool)
	for _, cycle := range cycles {
		for _, taskID := range cycle {
			tasksInCycles[taskID] = true
		}
	}
	cycleList := make([]string, 0, len(tasksInCycles))
	for id := range tasksInCycles {
		cycleList = append(cycleList, id)
	}
	sort.Strings(cycleList)
	affected := make(map[string]bool)
	unresolvableDomains := make(map[string]bool)
	// 先收集环内任务的活跃预约（关闭游标后再更新，避免连接复用冲突）。
	type cycleReservation struct {
		ID, ResourceID, State, Domain string
	}
	var reservations []cycleReservation
	for _, taskID := range cycleList {
		rows, err := tx.Query(ctx,
			`SELECT reservation_id, physical_resource_id, state, domain_id
			 FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND task_id=$2 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
			   AND (state <> 'RESERVED' OR window_end > now()) FOR UPDATE`,
			siteID, taskID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r cycleReservation
			if err := rows.Scan(&r.ID, &r.ResourceID, &r.State, &r.Domain); err != nil {
				rows.Close()
				return nil, err
			}
			reservations = append(reservations, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, r := range reservations {
		if r.State == "RESERVED" {
			// 未放行预约可撤销（先撤未对外放行的预约，03 §3.4）。
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.resource_reservations
				 SET state='RELEASED', released_at=now(), updated_at=now()
				 WHERE reservation_id=$1`, r.ID); err != nil {
				return nil, err
			}
			res.Revoked = append(res.Revoked, r.ID)
			affected[r.ResourceID] = true
		} else if r.Domain != "" {
			// 已授权/实占：保持保护，相关域暂停新放行并告警。
			unresolvableDomains[r.Domain] = true
		}
	}
	for d := range unresolvableDomains {
		res.Frozen = append(res.Frozen, d)
	}
	sort.Strings(res.Frozen)
	if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, affected); err != nil {
		return nil, err
	}
	// 撤销后清除闭环任务作为等待者或阻塞者的边（等待图不再含已释放预约）。
	if len(cycleList) > 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM rcs_core.wait_edges
			 WHERE site_id=$1 AND (waiter_task_id = ANY($2) OR blocker_task_id = ANY($2))`,
			siteID, cycleList); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return res, nil
}

// detectCycles 在等待图中检测闭环（DFS 三色标记，返回规范化环：按最小任务 ID 起始）。
func detectCycles(graph map[string][]string) [][]string {
	nodes := make([]string, 0, len(graph))
	for id := range graph {
		nodes = append(nodes, id)
	}
	sort.Strings(nodes)
	color := make(map[string]int) // 0 白 / 1 灰 / 2 黑
	var path []string
	var cycles [][]string
	cycleSet := make(map[string]bool)
	var dfs func(string)
	dfs = func(id string) {
		color[id] = 1
		path = append(path, id)
		nexts := append([]string(nil), graph[id]...)
		sort.Strings(nexts)
		for _, next := range nexts {
			switch color[next] {
			case 0:
				dfs(next)
			case 1:
				// 闭环：next 到 path 尾。
				start := 0
				for i, p := range path {
					if p == next {
						start = i
						break
					}
				}
				cycle := append([]string(nil), path[start:]...)
				cycle = normalizeCycle(cycle)
				key := joinCycle(cycle)
				if !cycleSet[key] {
					cycleSet[key] = true
					cycles = append(cycles, cycle)
				}
			}
		}
		path = path[:len(path)-1]
		color[id] = 2
	}
	for _, id := range nodes {
		if color[id] == 0 {
			dfs(id)
		}
	}
	sort.Slice(cycles, func(i, j int) bool { return joinCycle(cycles[i]) < joinCycle(cycles[j]) })
	return cycles
}

// normalizeCycle 旋转闭环使其以最小任务 ID 起始（同一环唯一表示）。
func normalizeCycle(cycle []string) []string {
	if len(cycle) < 2 {
		return cycle
	}
	minIdx := 0
	for i := 1; i < len(cycle); i++ {
		if cycle[i] < cycle[minIdx] {
			minIdx = i
		}
	}
	norm := append(append([]string(nil), cycle[minIdx:]...), cycle[:minIdx]...)
	return norm
}

// joinCycle 把闭环序列化为去重键。
func joinCycle(cycle []string) string {
	out := ""
	for _, id := range cycle {
		out += id + ","
	}
	return out
}

// cleanupAuthAfterRelease 释放预约后清理资源父行：无活跃预约与实占时置 RELEASED
// 并递增授权版本（旧令牌无效，03 §2 RELEASED 随状态更新版本）。
func (s *Store) cleanupAuthAfterRelease(ctx context.Context, tx store.Tx, siteID string,
	resources map[string]bool) error {
	for resourceID := range resources {
		var authState string
		var ver int64
		err := tx.QueryRow(ctx,
			`SELECT state, authorization_version FROM rcs_core.resource_authorizations
			 WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
			siteID, resourceID).Scan(&authState, &ver)
		if err == store.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		var active int64
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND physical_resource_id=$2
			   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
			   AND (state <> 'RESERVED' OR window_end > now())`,
			siteID, resourceID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			continue
		}
		newState := "RELEASED"
		var occ string
		if err := tx.QueryRow(ctx,
			`SELECT occupancy FROM rcs_core.device_occupancy
			 WHERE site_id=$1 AND physical_resource_id=$2`,
			siteID, resourceID).Scan(&occ); err == nil && (occ == "occupied" || occ == "unknown") {
			if occ == "occupied" {
				newState = "OCCUPIED"
			} else {
				newState = "UNKNOWN"
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_authorizations
			 SET authorization_version=$3, state=$4, reserved_by=NULL, updated_at=now()
			 WHERE site_id=$1 AND physical_resource_id=$2`,
			siteID, resourceID, ver+1, newState); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 调度域控制 ----------

// FreezeDomain 冻结或解冻调度域（03 §4 域可单独排空或冻结）。
// 冻结递增派发代次，旧候选按派发代次复核失效（15 §4.2）。
func (s *Store) FreezeDomain(ctx context.Context, siteID, domainID string, frozen bool) error {
	state := "active"
	if frozen {
		state = "frozen"
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE rcs_core.scheduling_domains
		 SET state=$3, dispatch_epoch=dispatch_epoch+1, updated_at=now()
		 WHERE site_id=$1 AND domain_id=$2`,
		siteID, domainID, state)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return status.Errorf(codes.NotFound, "DOMAIN_NOT_FOUND: 调度域 %s 未登记", domainID)
	}
	return nil
}
