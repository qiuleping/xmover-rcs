package core

// 首段交通管制（03统一资源交通与地图.md §3、13算法插件化设计与实现逻辑.md §3.3）：
// 预约时窗、容量水位（预约+授权+实占+未知，同一授权只计一次）、冲突组互斥、
// 段末等待点容量、共享资源跨域统一仲裁、等待图记录与死锁恢复（闭环撤未放行
// 预约，独立冲突组/域继续）。交通计算只读内存快照，放行前核心事务复核（commit.go）。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core/policy/contract"
	"rcs.local/runtime/internal/store"
)

// 交通拒绝原因代码（类型定义在 policy/contract，策略与核心共享）。
const (
	trafficErrNoRoute         = contract.TrafficErrNoRoute
	trafficErrCapacity        = contract.TrafficErrCapacity
	trafficErrWaitPointFull   = contract.TrafficErrWaitPointFull
	trafficErrProtected       = contract.TrafficErrProtected
	trafficErrConflictGroup   = contract.TrafficErrConflictGroup
	trafficErrResourceUnknown = contract.TrafficErrResourceUnknown
)

// 交通管制清空时间（进入许可时窗覆盖车辆与载荷通过及必要清空时间，13 §3.3.2）。
const trafficClearance = 2 * time.Second

// TrafficError 是首段交通管制拒绝的结构化原因（等待图输入与诊断）。
type TrafficError = contract.TrafficError

// SegmentGrant 是首段进入许可候选（窗口覆盖路段占用与清空时间）。
type SegmentGrant = contract.SegmentGrant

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
		if b := rv.Blocker(); b != nil {
			te.BlockerTaskID = b.TaskID
			te.BlockerVehicleID = b.VehicleID
			te.BlockerReservationID = b.ReservationID
			te.BlockerHandoffID = b.HandoffID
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
// 0032 的类型化持有者维度同步写入 TASK 投影（waiter/blocker kind=TASK、
// ref_id=taskId），旧 task/vehicle 列保持原语义，供后续异构图读取。
func (s *Store) RecordWaitEdge(ctx context.Context, siteID, domainID, waiterTask, waiterVehicle,
	resourceID, blockerTask, blockerVehicle, reason string) error {
	if waiterTask == "" || resourceID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 等待边缺少任务或资源")
	}
	edgeID := "we-" + siteID + "-" + waiterTask + "-" + resourceID
	_, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.wait_edges
		 (edge_id, site_id, domain_id, waiter_task_id, waiter_vehicle_id, resource_id,
		  blocker_task_id, blocker_vehicle_id, reason,
		  waiter_kind, waiter_ref_id, blocker_kind, blocker_ref_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'TASK',$4,'TASK',$7)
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
// 按现场证据推进）。货物持有保护（hold_state='CARGO_HELD' + cargo_transfer_id）
// 的超窗预约不参与撤销：持货窗口语义由 cargoTransfer 推进，超窗不等于可弃
// （25 §5.1-2、P-34/P-45）。
// D13：设施交接预约（handoff_id 非空）同样不参与超窗撤销——交接单跨门/电梯
// 连续推进期间资源持有必须保持，等现场离开证据（或 AbortHandoff）才释放。
// 返回撤销条数。
func (s *Store) RevokeExpiredReservations(ctx context.Context, siteID string) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 未放行且窗口已过、且现场无实占的预约可撤销。用 UPDATE ... RETURNING 一次
	// 完成筛选与释放：并发维护时只有真正命中的行计入撤销数，避免重复统计与
	// 对未变化资源重复清理授权（幂等）。
	affected := make(map[string]bool)
	revoked := 0
	rows, err := tx.Query(ctx,
		`UPDATE rcs_core.resource_reservations rr
		 SET state='RELEASED', released_at=now(), updated_at=now()
		 WHERE rr.site_id=$1 AND rr.state='RESERVED' AND rr.window_end < now()
		   -- 持货保护例外：CARGO_HELD 预约不因超窗被撤销（默认数据恒真，行为不变）。
		   AND rr.hold_state <> 'CARGO_HELD' AND rr.cargo_transfer_id IS NULL
		   -- 交接持有例外：设施交接预约跨交接保持，超窗不等于可弃（D13）。
		   AND rr.handoff_id IS NULL
		   AND NOT EXISTS (SELECT 1 FROM rcs_core.device_occupancy o
		     WHERE o.site_id=rr.site_id AND o.physical_resource_id=rr.physical_resource_id
		       AND o.occupancy IN ('occupied','unknown'))
		 RETURNING rr.reservation_id, rr.physical_resource_id`,
		siteID)
	if err != nil {
		return 0, err
	}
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
	if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, affected); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return revoked, nil
}

// ---------- 等待图货物持有维度开关（RCS_WAITGRAPH_CARGO_MODE，01 §8） ----------

// WaitGraphCargoMode 是等待图货物持有维度的站点开关（默认 off）：
//   - off：ResolveDeadlocks 走 V1.1 原 SQL 与原 task/task 图，CARGO_TRANSFER 行
//     即使存在也不进图（等价 V1.1，不是“查出来再过滤”）；
//   - observe：构建异构图并记录持货环的 would-block（结果/审计），CT 环不做处置；
//   - enforce：完整处置——只撤 RESERVED 且非 CARGO_HELD 的预约；含持货的环不撤
//     预约，改为冻结相关域 + 告警；已无活跃持货的 CT 环只清悬挂边。
type WaitGraphCargoMode string

const (
	// WaitGraphCargoOff 是默认模式：原查询、原分支。
	WaitGraphCargoOff WaitGraphCargoMode = "off"
	// WaitGraphCargoObserve 只记录 would-block，不因 CT 环撤预约或冻结域。
	WaitGraphCargoObserve WaitGraphCargoMode = "observe"
	// WaitGraphCargoEnforce 按持货保护规则完整处置。
	WaitGraphCargoEnforce WaitGraphCargoMode = "enforce"
)

// ParseWaitGraphCargoMode 解析站点开关取值；空值取默认 off，非法值报错。
// 与 RCS_ORDER_CONTRACT_MODE 同一风格：启动即失败，避免拼写错误静默降级。
func ParseWaitGraphCargoMode(raw string) (WaitGraphCargoMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(WaitGraphCargoOff):
		return WaitGraphCargoOff, nil
	case string(WaitGraphCargoObserve):
		return WaitGraphCargoObserve, nil
	case string(WaitGraphCargoEnforce):
		return WaitGraphCargoEnforce, nil
	default:
		return "", fmt.Errorf("RCS_WAITGRAPH_CARGO_MODE=%q 非法，取值 off / observe / enforce", raw)
	}
}

// ConfigureWaitGraphCargo 配置等待图货物持有维度模式（Store 零值即 off）。
func (s *Store) ConfigureWaitGraphCargo(mode WaitGraphCargoMode) {
	switch mode {
	case WaitGraphCargoObserve, WaitGraphCargoEnforce:
		s.waitGraphCargoMode = mode
	default:
		s.waitGraphCargoMode = WaitGraphCargoOff
	}
}

// WaitGraphCargoMode 返回当前生效模式（零值按 off 处理）。
func (s *Store) WaitGraphCargoMode() WaitGraphCargoMode {
	if s.waitGraphCargoMode == WaitGraphCargoObserve || s.waitGraphCargoMode == WaitGraphCargoEnforce {
		return s.waitGraphCargoMode
	}
	return WaitGraphCargoOff
}

// DeadlockResult 是死锁检测与解除结果。
type DeadlockResult struct {
	// Cycles 是检测到的闭环：off 下为 taskId 列表（V1.1 口径）；
	// observe/enforce 下为类型化节点键（"T:<taskId>" / "C:<cargoTransferId>"）。
	Cycles  [][]string
	Revoked []string // 撤销的预约 ID
	Frozen  []string // 含不可撤销保护或持货的闭环涉及的域（暂停新放行）
	// HeldHandoffs 是环内因设施交接持有（handoff_id 非空）而保持活跃的预约 ID：
	// 这类资源不因死锁被撤销，按交接单证据释放或失联对账（D13）。
	HeldHandoffs []string
	// HeldBlocked 是含活跃货物持有的闭环标识（joinCycle 序列化，便于告警与上游裁决）。
	HeldBlocked []string
	// ProtectedHolders 是未被撤销的持货 cargoTransferId（持货保护白名单）。
	ProtectedHolders []string
	// WouldFreeze / WouldClearCargoEdges 是 observe 模式下“enforce 本会处置但未处置”
	// 的记录，只用于审计与对照报告，不改变任何业务结果。
	WouldFreeze          []string
	WouldClearCargoEdges []string
	// HoldFrozenDomains / HoldUnfrozenDomains 是本轮持货保护落库冻结/自动解冻的域，
	// 只在状态变化时出现（worker 据此各写一条域级审计，避免重复记录）。
	HoldFrozenDomains   []string
	HoldUnfrozenDomains []string
	// Mode 是本轮使用的等待图货物持有维度模式（审计与诊断用）。
	Mode WaitGraphCargoMode
}

// Signature 返回本轮处置的去重签名：闭环按“节点集合”归一化（环内节点排序、
// 环之间排序），同域同环只记一次审计；环成员、模式、撤销数或冻结域变化即视为
// 新事件再次记录（03 §4 观测口径收敛）。
func (r *DeadlockResult) Signature() string {
	if r == nil {
		return ""
	}
	cycles := make([]string, 0, len(r.Cycles))
	for _, cycle := range r.Cycles {
		nodes := append([]string(nil), cycle...)
		sort.Strings(nodes)
		cycles = append(cycles, strings.Join(nodes, "+"))
	}
	sort.Strings(cycles)
	return fmt.Sprintf("%s|revoked=%d|frozen=%s|held=%s|cycles=%s",
		r.Mode, len(r.Revoked), strings.Join(r.Frozen, ","),
		strings.Join(r.HeldBlocked, ","), strings.Join(cycles, ";"))
}

// ResolveDeadlocks 检测等待图闭环并处置：撤销闭环内未放行的预约（RESERVED 且
// 非 CARGO_HELD）；闭环含已授权/实占保护或货物持有时不撤预约，改为报告冻结域
// 并告警（03 §3.4 独立冲突组/域继续，01 §5.2 持货保护）。
// 货物持有维度由 RCS_WAITGRAPH_CARGO_MODE 控制，off 走原实现。
func (s *Store) ResolveDeadlocks(ctx context.Context, siteID string) (*DeadlockResult, error) {
	mode := s.WaitGraphCargoMode()
	if mode == WaitGraphCargoOff {
		return s.resolveDeadlocksTaskOnly(ctx, siteID)
	}
	return s.resolveDeadlocksTyped(ctx, siteID, mode)
}

// resolveDeadlocksTaskOnly 是 V1.1 原实现（off 模式的唯一路径）：只读
// waiter_task_id/blocker_task_id 两列，不触碰类型化维度，SQL 与判定逐行不变。
func (s *Store) resolveDeadlocksTaskOnly(ctx context.Context, siteID string) (*DeadlockResult, error) {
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
	res := &DeadlockResult{Mode: WaitGraphCargoOff}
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
		ID, ResourceID, State, Domain, HandoffID string
	}
	var reservations []cycleReservation
	for _, taskID := range cycleList {
		rows, err := tx.Query(ctx,
			`SELECT reservation_id, physical_resource_id, state, domain_id, COALESCE(handoff_id,'')
			 FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND task_id=$2 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
			   AND (state <> 'RESERVED' OR window_end > now()) FOR UPDATE`,
			siteID, taskID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r cycleReservation
			if err := rows.Scan(&r.ID, &r.ResourceID, &r.State, &r.Domain, &r.HandoffID); err != nil {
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
		if r.State == "RESERVED" && r.HandoffID != "" {
			// 设施交接持有：跨交接保持，不因死锁撤销；冻结相关域并单独上报，
			// 由交接单证据释放或失联对账处置（03 §4、D13）。
			res.HeldHandoffs = append(res.HeldHandoffs, r.ID)
			if r.Domain != "" {
				unresolvableDomains[r.Domain] = true
			}
			continue
		}
		if r.State == "RESERVED" {
			// 未放行预约可撤销（先撤未对外放行的预约，03 §3.4）。
			// 仅统计真正命中的行：并发维护已释放时跳过，避免重复计数与重复清理。
			// 持货保护例外：CARGO_HELD 预约在此不可能被撤销（SQL 层硬编码护栏），
			// 环内含持货的处置由后续“异构图 + 持货保护”步骤负责（01 §5.2）。
			tag, err := tx.Exec(ctx,
				`UPDATE rcs_core.resource_reservations
				 SET state='RELEASED', released_at=now(), updated_at=now()
				 WHERE reservation_id=$1 AND state='RESERVED'
				   AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL
				   AND handoff_id IS NULL`, r.ID)
			if err != nil {
				return nil, err
			}
			if tag.RowsAffected() == 0 {
				continue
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
	sort.Strings(res.HeldHandoffs)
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

// ---------- 异构图与环分类处置（observe / enforce） ----------

const (
	// waitEdgeKindTask 是 TASK 维度持有者（旧 task/vehicle 列的类型化投影）。
	waitEdgeKindTask = "TASK"
	// waitEdgeKindCargoTransfer 是 cargoTransfer 维度持有者（无车持货）。
	waitEdgeKindCargoTransfer = "CARGO_TRANSFER"
	// waitNodeTaskPrefix / waitNodeCargoPrefix 是异构图节点键前缀（01 §5.1）。
	waitNodeTaskPrefix  = "T:"
	waitNodeCargoPrefix = "C:"
)

// cargoHold 是环内 CT 节点的活跃持货预约（hold_state='CARGO_HELD'）。
type cargoHold struct {
	ReservationID   string
	CargoTransferID string
	DomainID        string
}

// cycleReservationRow 是环内任务的活跃预约（撤销判定输入）。
type cycleReservationRow struct {
	ID              string
	ResourceID      string
	State           string
	Domain          string
	CargoHeld       bool
	CargoTransferID string
	HandoffID       string
}

// waitGraphNodeKey 把类型化持有者（kind + ref）映射为图节点键：
// TASK → "T:<ref>"，CARGO_TRANSFER → "C:<ref>"。detectCycles 只依赖节点字符串，
// 因此闭环检测算法零改动（01 §5.1）。
func waitGraphNodeKey(kind, ref string) string {
	switch kind {
	case waitEdgeKindCargoTransfer:
		return waitNodeCargoPrefix + ref
	case waitEdgeKindTask:
		return waitNodeTaskPrefix + ref
	default:
		// 历史行或未知取值按任务维度投影（kind 列默认 'TASK'）。
		return waitNodeTaskPrefix + ref
	}
}

// isCargoNode 判断节点是否为 cargoTransfer 维度。
func isCargoNode(node string) bool { return strings.HasPrefix(node, waitNodeCargoPrefix) }

// cargoNodeID 从 "C:<cargoTransferId>" 取出 cargoTransferId。
func cargoNodeID(node string) string { return strings.TrimPrefix(node, waitNodeCargoPrefix) }

// taskNodeID 从 "T:<taskId>" 取出 taskId（无前缀时按原样返回，兼容防御）。
func taskNodeID(node string) string {
	if strings.HasPrefix(node, waitNodeTaskPrefix) {
		return strings.TrimPrefix(node, waitNodeTaskPrefix)
	}
	return node
}

// resolveDeadlocksTyped 是 observe/enforce 的异构图实现（V1.2 第二步，P-45 ②③④）：
//  1. 一次性读出类型化维度（*_ref_id 为空时 COALESCE 回退 task 列）；
//  2. 环分三类：纯任务环（沿用 V1.1 处置）、持货保护环（不撤预约，冻结该域+告警）、
//     悬挂 CT 环（只清边）；
//  3. observe 下持货环与悬挂环只记录 would-block，enforce 才落冻结/清边。
func (s *Store) resolveDeadlocksTyped(ctx context.Context, siteID string, mode WaitGraphCargoMode) (*DeadlockResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 等待图：waiter 节点 → blocker 节点。*_ref_id 为空时按 COALESCE 回退 task 列
	// （0032 只加了列，TASK 写入链路尚未填 ref，读侧必须兜底）。
	graph := make(map[string][]string)
	rows, err := tx.Query(ctx,
		`SELECT waiter_kind, COALESCE(waiter_ref_id, waiter_task_id),
		        blocker_kind, COALESCE(blocker_ref_id, blocker_task_id)
		   FROM rcs_core.wait_edges
		  WHERE site_id=$1
		    AND COALESCE(waiter_ref_id, waiter_task_id) IS NOT NULL
		    AND COALESCE(blocker_ref_id, blocker_task_id) IS NOT NULL`,
		siteID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var waiterKind, waiterRef, blockerKind, blockerRef string
		if err := rows.Scan(&waiterKind, &waiterRef, &blockerKind, &blockerRef); err != nil {
			rows.Close()
			return nil, err
		}
		waiter := waitGraphNodeKey(waiterKind, waiterRef)
		graph[waiter] = append(graph[waiter], waitGraphNodeKey(blockerKind, blockerRef))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	cycles := detectCycles(graph)
	res := &DeadlockResult{Cycles: cycles, Mode: mode}
	if len(cycles) == 0 {
		// 无闭环也执行一次悬挂 CT 边防御清理（持货已释放但边残留，01 §5.4），
		// 并冲销已无持货环的冻结台账（自动解冻，避免域被永久锁死）。
		if mode == WaitGraphCargoEnforce {
			if err := pruneDanglingCargoEdges(ctx, tx, siteID); err != nil {
				return nil, err
			}
			if err := s.reconcileHoldFrozenDomains(ctx, tx, siteID, nil, res); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return res, nil
	}

	// 1. 环内节点按维度拆分；只有 CT 节点需要额外查活跃持货。
	cycleCT := make([][]string, len(cycles))
	cycleTasks := make([][]string, len(cycles))
	var ctIDs []string
	seenCT := make(map[string]bool)
	for i, cycle := range cycles {
		for _, node := range cycle {
			if isCargoNode(node) {
				id := cargoNodeID(node)
				cycleCT[i] = append(cycleCT[i], id)
				if !seenCT[id] {
					seenCT[id] = true
					ctIDs = append(ctIDs, id)
				}
				continue
			}
			cycleTasks[i] = append(cycleTasks[i], taskNodeID(node))
		}
	}
	holdsByCT, err := loadCargoHolds(ctx, tx, siteID, ctIDs)
	if err != nil {
		return nil, err
	}

	// 2. 环分类（01 §5.2）：含活跃持货的 CT 环为“持货保护”；无活跃持货的 CT 环为
	//    悬挂边；纯任务环沿用 V1.1 处置。
	heldDomains := make(map[string]bool)
	protectedHolders := make(map[string]bool)
	taskSet := make(map[string]bool)
	var danglingCT []string
	seenDangling := make(map[string]bool)
	for i, cycle := range cycles {
		if len(cycleCT[i]) == 0 {
			for _, taskID := range cycleTasks[i] {
				taskSet[taskID] = true
			}
			continue
		}
		active := false
		for _, ct := range cycleCT[i] {
			if len(holdsByCT[ct]) > 0 {
				active = true
			}
		}
		if !active {
			// 悬挂边：持货已释放但边未清，只清边，不撤预约、不冻结。
			for _, ct := range cycleCT[i] {
				if !seenDangling[ct] {
					seenDangling[ct] = true
					danglingCT = append(danglingCT, ct)
				}
			}
			continue
		}
		// 持货保护：绝不撤持货预约，只登记环标识、保护持有者与待冻结域。
		res.HeldBlocked = append(res.HeldBlocked, joinCycle(cycle))
		for _, ct := range cycleCT[i] {
			protectedHolders[ct] = true
			for _, h := range holdsByCT[ct] {
				if h.CargoTransferID != "" {
					protectedHolders[h.CargoTransferID] = true
				}
				if h.DomainID != "" {
					heldDomains[h.DomainID] = true
				}
			}
		}
	}

	// 3. 纯任务环沿用 V1.1 处置：撤 RESERVED 且非持货的预约，已授权/实占保护冻结域。
	cycleList := make([]string, 0, len(taskSet))
	for id := range taskSet {
		cycleList = append(cycleList, id)
	}
	sort.Strings(cycleList)
	if err := s.revokeCycleReservations(ctx, tx, siteID, cycleList, res); err != nil {
		return nil, err
	}
	frozenSet := make(map[string]bool)
	for _, d := range res.Frozen {
		frozenSet[d] = true
	}
	if mode == WaitGraphCargoEnforce {
		// 持货环：冻结相关域（拒绝新受理/新放行）+ 告警，不撤任何预约、不置业务终态；
		// 冻结与解冻都落库，并按台账只为状态变化各记一条域级审计。
		for d := range heldDomains {
			frozenSet[d] = true
		}
		if err := s.reconcileHoldFrozenDomains(ctx, tx, siteID, heldDomains, res); err != nil {
			return nil, err
		}
	} else {
		// observe：只记录 would-block，不改业务状态。
		for d := range heldDomains {
			res.WouldFreeze = append(res.WouldFreeze, d)
		}
		sort.Strings(res.WouldFreeze)
		res.WouldClearCargoEdges = append(res.WouldClearCargoEdges, danglingCT...)
		sort.Strings(res.WouldClearCargoEdges)
	}
	res.Frozen = make([]string, 0, len(frozenSet))
	for d := range frozenSet {
		res.Frozen = append(res.Frozen, d)
	}
	sort.Strings(res.Frozen)
	res.ProtectedHolders = make([]string, 0, len(protectedHolders))
	for id := range protectedHolders {
		res.ProtectedHolders = append(res.ProtectedHolders, id)
	}
	sort.Strings(res.ProtectedHolders)

	// 4. 清边：只清非保护环内任务的 TASK 边；CT 边只在持货释放事务内清除，
	//    这里只做“无活跃持货”的防御清理，避免悬挂边继续阻塞后续任务。
	if len(cycleList) > 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM rcs_core.wait_edges
			 WHERE site_id=$1 AND (waiter_task_id = ANY($2) OR blocker_task_id = ANY($2))`,
			siteID, cycleList); err != nil {
			return nil, err
		}
	}
	if mode == WaitGraphCargoEnforce {
		if err := pruneDanglingCargoEdges(ctx, tx, siteID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return res, nil
}

// revokeCycleReservations 是纯任务环的 V1.1 处置：撤销 RESERVED 且非持货的预约，
// 已授权/实占/未知的预约保持保护并把域加入待冻结清单（写入 res.Revoked/res.Frozen）。
func (s *Store) revokeCycleReservations(ctx context.Context, tx store.Tx, siteID string,
	cycleList []string, res *DeadlockResult) error {
	if len(cycleList) == 0 {
		return nil
	}
	// 先收集环内任务的活跃预约（关闭游标后再更新，避免连接复用冲突）。
	var reservations []cycleReservationRow
	for _, taskID := range cycleList {
		rows, err := tx.Query(ctx,
			`SELECT reservation_id, physical_resource_id, state, COALESCE(domain_id,''),
			        hold_state, COALESCE(cargo_transfer_id,''), COALESCE(handoff_id,'')
			 FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND task_id=$2 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
			   AND (state <> 'RESERVED' OR window_end > now()) FOR UPDATE`,
			siteID, taskID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r cycleReservationRow
			var holdState string
			if err := rows.Scan(&r.ID, &r.ResourceID, &r.State, &r.Domain,
				&holdState, &r.CargoTransferID, &r.HandoffID); err != nil {
				rows.Close()
				return err
			}
			r.CargoHeld = holdState == "CARGO_HELD"
			reservations = append(reservations, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	affected := make(map[string]bool)
	unresolvableDomains := make(map[string]bool)
	for _, r := range reservations {
		if r.State != "RESERVED" {
			// 已授权/实占：保持保护，相关域暂停新放行并告警。
			if r.Domain != "" {
				unresolvableDomains[r.Domain] = true
			}
			continue
		}
		// 设施交接持有（D13）：跨交接保持，不因死锁撤销；冻结相关域并单独上报，
		// 由交接单证据释放或失联对账处置（03 §4）。
		if r.HandoffID != "" {
			res.HeldHandoffs = append(res.HeldHandoffs, r.ID)
			if r.Domain != "" {
				unresolvableDomains[r.Domain] = true
			}
			continue
		}
		// 持货保护例外：CARGO_HELD（分类层）与挂 CT 的预约一律不撤；撤销 SQL 另有
		// 硬编码护栏（SQL 层），两层都不可能命中持货。
		if r.CargoHeld || r.CargoTransferID != "" {
			continue
		}
		tag, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_reservations
			 SET state='RELEASED', released_at=now(), updated_at=now()
			 WHERE reservation_id=$1 AND state='RESERVED'
			   AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL
			   AND handoff_id IS NULL`, r.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		res.Revoked = append(res.Revoked, r.ID)
		affected[r.ResourceID] = true
	}
	if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, affected); err != nil {
		return err
	}
	for d := range unresolvableDomains {
		res.Frozen = append(res.Frozen, d)
	}
	sort.Strings(res.Frozen)
	sort.Strings(res.HeldHandoffs)
	return nil
}

// loadCargoHolds 按 cargoTransferId 读取活跃持货预约（hold_state='CARGO_HELD'
// 且未释放）；返回按 CT id 分组的持货行。
func loadCargoHolds(ctx context.Context, tx store.Tx, siteID string,
	ctIDs []string) (map[string][]cargoHold, error) {
	holds := make(map[string][]cargoHold)
	if len(ctIDs) == 0 {
		return holds, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT cargo_transfer_id, reservation_id, COALESCE(domain_id,'')
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND hold_state='CARGO_HELD' AND state <> 'RELEASED'
		   AND cargo_transfer_id = ANY($2)`,
		siteID, ctIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h cargoHold
		if err := rows.Scan(&h.CargoTransferID, &h.ReservationID, &h.DomainID); err != nil {
			return nil, err
		}
		holds[h.CargoTransferID] = append(holds[h.CargoTransferID], h)
	}
	return holds, rows.Err()
}

// 持货保护域冻结台账的审计动作（worker 写入，Store 读取最新一条判定在册状态）。
const (
	// holdDomainFrozenAction 记录“持货环把该域自动冻结”（object_key = domainId）。
	holdDomainFrozenAction = "traffic.hold_domain_frozen"
	// holdDomainUnfrozenAction 记录“该域已无持货环，自动解冻”。
	holdDomainUnfrozenAction = "traffic.hold_domain_unfrozen"
)

// reconcileHoldFrozenDomains 维护持货保护的域冻结台账（仅 enforce）：
//   - 本轮持货环涉及的域落库冻结（幂等：已冻结不重复推进派发代次），台账中
//     尚未建账的域登记为本轮新冻结；
//   - 台账在册但本轮已无持货环的域自动解冻并登记一次，避免域被永久锁死——
//     持货释放后 CT 推进不会因残留冻结被反阻（01 §5.2、P-45 ③）。
func (s *Store) reconcileHoldFrozenDomains(ctx context.Context, tx store.Tx, siteID string,
	heldDomains map[string]bool, res *DeadlockResult) error {
	outstanding, err := outstandingHoldFrozenDomains(ctx, tx, siteID)
	if err != nil {
		return err
	}
	for d := range heldDomains {
		if err := freezeDomainTx(ctx, tx, siteID, d); err != nil {
			return err
		}
		if !outstanding[d] {
			res.HoldFrozenDomains = append(res.HoldFrozenDomains, d)
		}
	}
	for d := range outstanding {
		if heldDomains[d] {
			continue
		}
		if err := unfreezeDomainTx(ctx, tx, siteID, d); err != nil {
			return err
		}
		res.HoldUnfrozenDomains = append(res.HoldUnfrozenDomains, d)
	}
	sort.Strings(res.HoldFrozenDomains)
	sort.Strings(res.HoldUnfrozenDomains)
	return nil
}

// outstandingHoldFrozenDomains 返回“冻结台账仍未冲销”的域：每个 object_key 只看
// 最新一条域级审计，只有最新是 frozen 才算在册，避免把运维人工冻结的域误解冻。
func outstandingHoldFrozenDomains(ctx context.Context, tx store.Tx,
	siteID string) (map[string]bool, error) {
	rows, err := tx.Query(ctx,
		`SELECT DISTINCT ON (object_key) object_key, action
		   FROM rcs_core.audit_log
		  WHERE site_id=$1 AND object_key <> ''
		    AND action IN ('traffic.hold_domain_frozen','traffic.hold_domain_unfrozen')
		  ORDER BY object_key, occurred_at DESC, audit_id DESC`,
		siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	outstanding := make(map[string]bool)
	for rows.Next() {
		var domainID, action string
		if err := rows.Scan(&domainID, &action); err != nil {
			return nil, err
		}
		if action == holdDomainFrozenAction {
			outstanding[domainID] = true
		}
	}
	return outstanding, rows.Err()
}

// freezeDomainTx 在维护事务内冻结调度域：拒绝新受理与新放行（03 §4 域冻结），
// 幂等（已冻结不再推进派发代次）。已在途业务不撤预约、不置终态，等上游裁决。
func freezeDomainTx(ctx context.Context, tx store.Tx, siteID, domainID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.scheduling_domains
		 SET state='frozen', dispatch_epoch=dispatch_epoch+1, updated_at=now()
		 WHERE site_id=$1 AND domain_id=$2 AND state <> 'frozen'`,
		siteID, domainID)
	return err
}

// unfreezeDomainTx 在维护事务内自动解冻持货保护域（幂等：非 frozen 不动）。
func unfreezeDomainTx(ctx context.Context, tx store.Tx, siteID, domainID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.scheduling_domains
		 SET state='active', dispatch_epoch=dispatch_epoch+1, updated_at=now()
		 WHERE site_id=$1 AND domain_id=$2 AND state='frozen'`,
		siteID, domainID)
	return err
}

// pruneDanglingCargoEdges 清除“cargoTransfer 侧已无活跃持货”的残留等待边
// （释放事务漏清或进程异常退出的兜底，01 §5.4）。只清边，不撤预约、不冻结；
// 等待方与阻塞方两侧都查，避免悬挂边继续阻塞后续任务（P-45 ④）。
func pruneDanglingCargoEdges(ctx context.Context, tx store.Tx, siteID string) error {
	_, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges we
		 WHERE we.site_id=$1
		   AND ((we.blocker_kind='CARGO_TRANSFER' AND NOT EXISTS (
		           SELECT 1 FROM rcs_core.resource_reservations rr
		            WHERE rr.site_id=we.site_id AND rr.cargo_transfer_id=we.blocker_ref_id
		              AND rr.state <> 'RELEASED' AND rr.hold_state='CARGO_HELD'))
		     OR (we.waiter_kind='CARGO_TRANSFER' AND NOT EXISTS (
		           SELECT 1 FROM rcs_core.resource_reservations rr
		            WHERE rr.site_id=we.site_id AND rr.cargo_transfer_id=we.waiter_ref_id
		              AND rr.state <> 'RELEASED' AND rr.hold_state='CARGO_HELD')))`,
		siteID)
	return err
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
		// 活跃计数与超窗撤销同一口径：持货（CARGO_HELD）即使窗口已过也持续计容量，
		// 否则持货行的父授权会被误置 RELEASED（25 §5.1-2、P-34）。
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND physical_resource_id=$2
			   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
			   AND (state <> 'RESERVED' OR window_end > now() OR hold_state = 'CARGO_HELD')`,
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
