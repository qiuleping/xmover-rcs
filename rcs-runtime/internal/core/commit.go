package core

// 提交入口（15调度缓存与有界持久化优化方案.md §4）：按冲突键排队，独立意图有界
// 并行；事务按固定锁序（任务 → 车辆 → 域 → 资源父行）复核生产角色、派发代次、
// 任务/授权版本、容量与观测新鲜度。版本或容量竞争返回明确错误，调用方丢弃旧
// 候选重算（13算法插件化设计与实现逻辑.md §4.2）。同一物理资源跨域按 resourceId
// 统一争用键排队（03统一资源交通与地图.md §4 共享资源仲裁）。

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// CommitIntent 是一次首段进入许可提交意图（候选计算产物，事务内复核）。
type CommitIntent struct {
	SiteID                   string
	DomainID                 string
	TaskID                   string
	ExpectedTaskVersion      uint64
	VehicleID                string
	ExpectedOwnershipVersion uint64
	VehicleMode              int32
	VehicleObservedAt        time.Time
	DispatchEpoch            uint64
	SnapshotID               string
	Grants                   []SegmentGrant
}

// CommitResult 是提交结果。
type CommitResult struct {
	ReservationIDs   []string
	ResourceVersions map[string]uint64 // 资源 → 提交后授权版本
	AlreadyCommitted bool
}

// lockEntry 是冲突键锁条目：进程内互斥锁 + 引用计数（当前持有/排队注册数）。
// 引用计数在协调器锁（mu）临界区内增减，释放后无持有者且无排队等待时回收，
// 避免长期运行下冲突键锁表无界增长（Q08 热点并发补充）。
type lockEntry struct {
	key  string
	m    *sync.Mutex
	refs int
}

// CommitCoordinator 按冲突键排队并限制数据库并发（15 §4.1 有界工作位）。
type CommitCoordinator struct {
	store   *Store
	workers chan struct{}
	mu      sync.Mutex
	locks   map[string]*lockEntry
}

// NewCommitCoordinator 构造提交协调器；workers 为并发事务上限（连接预算内）。
func NewCommitCoordinator(store *Store, workers int) *CommitCoordinator {
	if workers < 1 {
		workers = 1
	}
	return &CommitCoordinator{
		store:   store,
		workers: make(chan struct{}, workers),
		locks:   make(map[string]*lockEntry),
	}
}

// conflictKeys 生成意图冲突键：任务、车辆与物理资源（固定排序，进程内防死锁）。
func (c *CommitCoordinator) conflictKeys(in *CommitIntent) []string {
	keys := map[string]bool{
		"task:" + in.SiteID + ":" + in.TaskID:   true,
		"veh:" + in.SiteID + ":" + in.VehicleID: true,
	}
	for _, g := range in.Grants {
		keys["res:"+in.SiteID+":"+g.ResourceID] = true
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// acquireLocks 按固定顺序注册并占用冲突键的进程内锁（与事务内锁序一致，防进程内
// 死锁）。注册（引用计数）先于占用：排队者也计入引用，释放时据此判断是否可回收。
func (c *CommitCoordinator) acquireLocks(keys []string) []*lockEntry {
	es := make([]*lockEntry, 0, len(keys))
	c.mu.Lock()
	for _, k := range keys {
		e := c.locks[k]
		if e == nil {
			e = &lockEntry{key: k, m: &sync.Mutex{}}
			c.locks[k] = e
		}
		e.refs++
		es = append(es, e)
	}
	c.mu.Unlock()
	for _, e := range es {
		e.m.Lock()
	}
	return es
}

// releaseLocks 逆序释放冲突键锁（与获取顺序一致）；引用计数归零且无排队等待时
// 回收锁条目（TryLock 探测：refs 计数与 mu 临界区保证此时锁必然空闲）。
func (c *CommitCoordinator) releaseLocks(es []*lockEntry) {
	for i := len(es) - 1; i >= 0; i-- {
		es[i].m.Unlock()
	}
	c.mu.Lock()
	for _, e := range es {
		e.refs--
		if e.refs <= 0 {
			e.refs = 0
			// 防御性探测：无持有者且无排队（排队者必已注册引用）才可安全删除。
			if e.m.TryLock() {
				delete(c.locks, e.key)
				e.m.Unlock()
			}
		}
	}
	c.mu.Unlock()
}

// Submit 占用全部冲突键（固定顺序）后执行事务提交；独立资源有界并行。
// Q08 先占冲突键再占工作槽：同一热键等待不堵工作槽，工作槽仅覆盖实际 DB 提交段。
func (c *CommitCoordinator) Submit(ctx context.Context, in *CommitIntent) (*CommitResult, error) {
	ms := c.acquireLocks(c.conflictKeys(in))
	defer c.releaseLocks(ms)
	select {
	case c.workers <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.workers }()
	return c.store.CommitFirstSegment(ctx, in)
}

// SubmitCharging 占用冲突键后提交补电预约（桩位 + 供电配额，D15 充电建模为资源预约）。
func (c *CommitCoordinator) SubmitCharging(ctx context.Context, in *ChargingIntent) (*CommitResult, error) {
	keys := make(map[string]bool)
	keys["veh:"+in.SiteID+":"+in.VehicleID] = true
	for _, g := range in.Grants {
		keys["res:"+in.SiteID+":"+g.ResourceID] = true
	}
	ordered := make([]string, 0, len(keys))
	for k := range keys {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)
	// Q08 先占冲突键再占工作槽：热键等待不堵工作槽，工作槽仅覆盖实际 DB 提交段。
	ms := c.acquireLocks(ordered)
	defer c.releaseLocks(ms)
	select {
	case c.workers <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.workers }()
	return c.store.CommitChargingReservation(ctx, in)
}

// CommitFirstSegment 事务内提交首段进入许可（固定锁序复核，13 §4.3）。
// 幂等：同任务同资源同窗口的 RESERVED 预约已存在时复用（恢复重放，动作只生效一次）。
func (s *Store) CommitFirstSegment(ctx context.Context, in *CommitIntent) (*CommitResult, error) {
	if in == nil || in.TaskID == "" || in.VehicleID == "" || len(in.Grants) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 提交意图缺少任务、车辆或首段")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. 锁任务行复核版本。
	var taskVersion int64
	if err := tx.QueryRow(ctx,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2 FOR UPDATE`,
		in.TaskID, in.SiteID).Scan(&taskVersion); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if uint64(taskVersion) != in.ExpectedTaskVersion {
		return nil, versionConflict("任务版本已推进")
	}

	// 2. 锁车辆行复核归属、所有权版本与唯一分配。
	var curDomain string
	var assigned *string
	var ownVer, ctlVer int64
	if err := tx.QueryRow(ctx,
		`SELECT current_domain_id, assigned_task_id, ownership_version, device_control_version
		 FROM rcs_core.vehicles WHERE vehicle_id=$1 AND site_id=$2 FOR UPDATE`,
		in.VehicleID, in.SiteID).Scan(&curDomain, &assigned, &ownVer, &ctlVer); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "VEHICLE_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if curDomain != in.DomainID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"DOMAIN_MISMATCH: 车辆归属域 %s 与提交域 %s 不符", curDomain, in.DomainID)
	}
	if uint64(ownVer) != in.ExpectedOwnershipVersion {
		return nil, versionConflict("车辆所有权版本已推进")
	}
	if assigned != nil && *assigned != "" && *assigned != in.TaskID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"VEHICLE_ASSIGNED: 车辆已分配任务 %s", *assigned)
	}

	// 3. 交接冻结：TRANSFERRING/RECONCILING/ABORTED 期间双方新动作被冻结（03 §4）。
	var hoState string
	if err := tx.QueryRow(ctx,
		`SELECT state FROM rcs_core.cross_domain_handoffs
		 WHERE vehicle_id=$1 AND site_id=$2 AND state IN ('TRANSFERRING','RECONCILING','ABORTED')
		 LIMIT 1`, in.VehicleID, in.SiteID).Scan(&hoState); err == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"VEHICLE_IN_TRANSFER: 车辆交接 %s 冻结双方新动作", hoState)
	} else if err != store.ErrNoRows {
		return nil, err
	}

	// 4. 派发代次复核（域冻结或变更后旧候选失效）。
	var epoch int64
	if err := tx.QueryRow(ctx,
		`SELECT dispatch_epoch FROM rcs_core.scheduling_domains WHERE site_id=$1 AND domain_id=$2`,
		in.SiteID, in.DomainID).Scan(&epoch); err == store.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "DOMAIN_NOT_FOUND: 调度域 %s 未登记", in.DomainID)
	} else if err != nil {
		return nil, err
	}
	if uint64(epoch) != in.DispatchEpoch {
		return nil, versionConflict("派发代次已变化")
	}

	// 5. 资源父行（按 resourceId 固定锁序）：复核授权版本、保护状态与容量。
	grants := append([]SegmentGrant(nil), in.Grants...)
	sort.Slice(grants, func(i, j int) bool { return grants[i].ResourceID < grants[j].ResourceID })
	res := &CommitResult{ResourceVersions: make(map[string]uint64)}
	allAlready := len(grants) > 0
	for _, g := range grants {
		// 幂等：同任务同资源同窗口的 RESERVED 预约已存在 → 复用。
		var existingID string
		if err := tx.QueryRow(ctx,
			`SELECT reservation_id FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id=$3
			   AND state='RESERVED' AND window_start=$4 AND window_end=$5`,
			in.SiteID, in.TaskID, g.ResourceID, g.WindowStart, g.WindowEnd).Scan(&existingID); err == nil {
			res.ReservationIDs = append(res.ReservationIDs, existingID)
			continue
		} else if err != store.ErrNoRows {
			return nil, err
		}
		allAlready = false

		// 资源父行探测：不存在视为首次登记（Q08 并发首发统一用幂等创建）。
		var authState string
		var authVer, capacity int64
		detected := true
		err = tx.QueryRow(ctx,
			`SELECT state, authorization_version, capacity_unit
			 FROM rcs_core.resource_authorizations WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
			in.SiteID, g.ResourceID).Scan(&authState, &authVer, &capacity)
		switch {
		case err == store.ErrNoRows:
			detected = false
		case err != nil:
			return nil, err
		}
		created := false
		if !detected {
			// 首次登记：旧快照带非零版本视为过期；容量来自快照。
			if g.ExpectedAuthVersion != 0 {
				return nil, versionConflict("资源授权版本已推进: " + g.ResourceID)
			}
			capacity = int64(g.ExpectedCapacity)
			if capacity < 1 {
				capacity = 1
			}
			// 幂等创建父行：并发首发只保留一行（ON CONFLICT DO NOTHING），
			// 随后锁定该行按既有容量复核推进，避免重复父行与覆盖（Q08）。
			tag, err := tx.Exec(ctx,
				`INSERT INTO rcs_core.resource_authorizations
				 (site_id, physical_resource_id, authorization_version, state,
				  capacity_unit, owner_domain_id, conflict_group_id)
				 VALUES ($1,$2,1,'RELEASED',$3,$4,$5)
				 ON CONFLICT (site_id, physical_resource_id) DO NOTHING`,
				in.SiteID, g.ResourceID, capacity,
				nullableString(in.DomainID), g.ConflictGroupID)
			if err != nil {
				return nil, err
			}
			created = tag.RowsAffected() == 1
			// 重新锁定读取（并发首发可能已被其他事务创建：按既有行复核版本与容量）。
			if err := tx.QueryRow(ctx,
				`SELECT state, authorization_version, capacity_unit
				 FROM rcs_core.resource_authorizations WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
				in.SiteID, g.ResourceID).Scan(&authState, &authVer, &capacity); err != nil {
				return nil, err
			}
			if !created && uint64(authVer) != g.ExpectedAuthVersion {
				return nil, versionConflict("资源授权版本已推进: " + g.ResourceID)
			}
		}
		if detected && uint64(authVer) != g.ExpectedAuthVersion {
			return nil, versionConflict("资源授权版本已推进: " + g.ResourceID)
		}
		// 保护状态：实占/未知期间禁止新放行（既有授权与实占按现场证据推进）。
		if authState == "OCCUPIED" || authState == "UNKNOWN" {
			return nil, status.Errorf(codes.FailedPrecondition,
				"RESOURCE_PROTECTED: 资源 %s 处于 %s 保护", g.ResourceID, authState)
		}
		// 容量复核（Q08：首次资源与既有资源统一核算；现场未登记占用与预约共存也计数）。
		used, err := activeResourceCapacity(ctx, tx, in.SiteID, g.ResourceID)
		if err != nil {
			return nil, err
		}
		if used+int64(g.CapacityUnit) > capacity {
			return nil, status.Errorf(codes.FailedPrecondition,
				"CAPACITY_CONFLICT: 资源 %s 容量不足（%d/%d）",
				g.ResourceID, used+int64(g.CapacityUnit), capacity)
		}
		newVer := uint64(authVer)
		if !created {
			newVer++
		}
		// 等待点容量复核（放行需段末合法等待点）。
		if g.WaitPointID != "" {
			wpUsed, err := activeWaitPointCapacity(ctx, tx, in.SiteID, g.WaitPointID)
			if err != nil {
				return nil, err
			}
			if wpUsed+int64(g.CapacityUnit) > int64(g.WaitPointCapacity) {
				return nil, status.Errorf(codes.FailedPrecondition,
					"CAPACITY_CONFLICT: 等待点 %s 已满", g.WaitPointID)
			}
		}
		// 写预约（RESERVED 预扣容量，可释放）并推进父行版本（旧令牌失效）。
		reservationID := newID()
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.resource_reservations
			 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
			  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
			  state, authorization_version)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'RESERVED',$12)`,
			reservationID, in.SiteID, in.DomainID, g.ResourceID, g.ConflictGroupID,
			in.TaskID, in.VehicleID, g.CapacityUnit, g.WindowStart, g.WindowEnd,
			nullableString(g.WaitPointID), newVer); err != nil {
			return nil, err
		}
		res.ReservationIDs = append(res.ReservationIDs, reservationID)
		res.ResourceVersions[g.ResourceID] = newVer
		newState := strongestState(authState, "RESERVED")
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_authorizations
			 SET authorization_version=$3, state=$4, reserved_by=$5, updated_at=now()
			 WHERE site_id=$1 AND physical_resource_id=$2`,
			in.SiteID, g.ResourceID, newVer, newState, in.TaskID); err != nil {
			return nil, err
		}
	}
	res.AlreadyCommitted = allAlready

	// 6. 车辆唯一分配（同一事务原子提交单元：车辆 + 首段资源）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3, updated_at=now()
		 WHERE vehicle_id=$1 AND site_id=$2`,
		in.VehicleID, in.SiteID, in.TaskID); err != nil {
		return nil, err
	}

	// 7. 任务已放行：清除其旧等待边（不再作为死锁输入）。
	if _, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges WHERE site_id=$1 AND waiter_task_id=$2`,
		in.SiteID, in.TaskID); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		// Q10 提交应答中断（服务器可能已提交）：重查幂等预约确认已放行。
		if errors.Is(err, store.ErrCommitUnknown) {
			for _, g := range grants {
				var existingID string
				if err := s.db.QueryRow(ctx,
					`SELECT reservation_id FROM rcs_core.resource_reservations
					 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id=$3
					   AND state='RESERVED' AND window_start=$4 AND window_end=$5`,
					in.SiteID, in.TaskID, g.ResourceID, g.WindowStart, g.WindowEnd).Scan(&existingID); err == nil {
					res.ReservationIDs = append(res.ReservationIDs, existingID)
				}
			}
			if len(res.ReservationIDs) > 0 {
				res.AlreadyCommitted = true
				return res, nil
			}
			return nil, err
		}
		return nil, err
	}
	return res, nil
}

// ChargingIntent 是补电预约提交意图（D15：充电建模为资源预约，桩位 + 供电配额）。
type ChargingIntent struct {
	SiteID                   string
	DomainID                 string
	VehicleID                string
	ExpectedOwnershipVersion uint64
	VehicleMode              int32
	VehicleObservedAt        time.Time
	DispatchEpoch            uint64
	Grants                   []SegmentGrant
}

// CommitChargingReservation 事务内提交补电预约：锁车辆（归属/交接冻结）与桩位/
// 供电配额资源父行（固定锁序），复核容量并写预约（task_id 为空，不改变任务分配）。
func (s *Store) CommitChargingReservation(ctx context.Context, in *ChargingIntent) (*CommitResult, error) {
	if in == nil || in.VehicleID == "" || len(in.Grants) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 补电意图缺少车辆或桩位")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 锁车辆行：复核归属域与交接冻结（充电车辆保持在途保护）。
	var curDomain string
	var ownVer int64
	if err := tx.QueryRow(ctx,
		`SELECT current_domain_id, ownership_version FROM rcs_core.vehicles
		 WHERE vehicle_id=$1 AND site_id=$2 FOR UPDATE`,
		in.VehicleID, in.SiteID).Scan(&curDomain, &ownVer); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "VEHICLE_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if curDomain != in.DomainID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"DOMAIN_MISMATCH: 车辆归属域 %s 与提交域 %s 不符", curDomain, in.DomainID)
	}
	if uint64(ownVer) != in.ExpectedOwnershipVersion {
		return nil, versionConflict("车辆所有权版本已推进")
	}
	var hoState string
	if err := tx.QueryRow(ctx,
		`SELECT state FROM rcs_core.cross_domain_handoffs
		 WHERE vehicle_id=$1 AND site_id=$2 AND state IN ('TRANSFERRING','RECONCILING','ABORTED')
		 LIMIT 1`, in.VehicleID, in.SiteID).Scan(&hoState); err == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"VEHICLE_IN_TRANSFER: 车辆交接 %s 冻结充电提交", hoState)
	} else if err != store.ErrNoRows {
		return nil, err
	}

	// 桩位与供电配额资源父行（固定锁序）：容量复核后写预约并推进授权版本。
	grants := append([]SegmentGrant(nil), in.Grants...)
	sort.Slice(grants, func(i, j int) bool { return grants[i].ResourceID < grants[j].ResourceID })
	res := &CommitResult{ResourceVersions: make(map[string]uint64)}
	for _, g := range grants {
		// 桩位/供电配额资源父行（固定锁序）：Q08 首次资源统一用幂等创建，
		// 容量复核含现场未登记占用与预约共存计数。
		var authState string
		var authVer, capacity int64
		detected := true
		err = tx.QueryRow(ctx,
			`SELECT state, authorization_version, capacity_unit
			 FROM rcs_core.resource_authorizations WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
			in.SiteID, g.ResourceID).Scan(&authState, &authVer, &capacity)
		switch {
		case err == store.ErrNoRows:
			detected = false
		case err != nil:
			return nil, err
		}
		created := false
		if !detected {
			if g.ExpectedAuthVersion != 0 {
				return nil, versionConflict("资源授权版本已推进: " + g.ResourceID)
			}
			capacity = int64(g.ExpectedCapacity)
			if capacity < 1 {
				capacity = 1
			}
			tag, err := tx.Exec(ctx,
				`INSERT INTO rcs_core.resource_authorizations
				 (site_id, physical_resource_id, authorization_version, state,
				  capacity_unit, owner_domain_id, conflict_group_id)
				 VALUES ($1,$2,1,'RELEASED',$3,$4,$5)
				 ON CONFLICT (site_id, physical_resource_id) DO NOTHING`,
				in.SiteID, g.ResourceID, capacity,
				nullableString(in.DomainID), g.ConflictGroupID)
			if err != nil {
				return nil, err
			}
			created = tag.RowsAffected() == 1
			if err := tx.QueryRow(ctx,
				`SELECT state, authorization_version, capacity_unit
				 FROM rcs_core.resource_authorizations WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
				in.SiteID, g.ResourceID).Scan(&authState, &authVer, &capacity); err != nil {
				return nil, err
			}
			if !created && uint64(authVer) != g.ExpectedAuthVersion {
				return nil, versionConflict("资源授权版本已推进: " + g.ResourceID)
			}
		}
		if detected && uint64(authVer) != g.ExpectedAuthVersion {
			return nil, versionConflict("资源授权版本已推进: " + g.ResourceID)
		}
		if authState == "OCCUPIED" || authState == "UNKNOWN" {
			return nil, status.Errorf(codes.FailedPrecondition,
				"RESOURCE_PROTECTED: 桩位资源 %s 处于 %s 保护", g.ResourceID, authState)
		}
		// 容量复核（首次与既有资源统一核算）。
		used, err := activeResourceCapacity(ctx, tx, in.SiteID, g.ResourceID)
		if err != nil {
			return nil, err
		}
		if used+int64(g.CapacityUnit) > capacity {
			return nil, status.Errorf(codes.FailedPrecondition,
				"CAPACITY_CONFLICT: 桩位资源 %s 容量不足（%d/%d）",
				g.ResourceID, used+int64(g.CapacityUnit), capacity)
		}
		newVer := uint64(authVer)
		if !created {
			newVer++
		}
		reservationID := newID()
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.resource_reservations
			 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
			  vehicle_id, capacity_unit, window_start, window_end, wait_point_id, state, authorization_version)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'RESERVED',$11)`,
			reservationID, in.SiteID, in.DomainID, g.ResourceID, g.ConflictGroupID,
			in.VehicleID, g.CapacityUnit, g.WindowStart, g.WindowEnd,
			nullableString(g.WaitPointID), newVer); err != nil {
			return nil, err
		}
		res.ReservationIDs = append(res.ReservationIDs, reservationID)
		res.ResourceVersions[g.ResourceID] = newVer
		newState := strongestState(authState, "RESERVED")
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_authorizations
			 SET authorization_version=$3, state=$4, reserved_by=$5, updated_at=now()
			 WHERE site_id=$1 AND physical_resource_id=$2`,
			in.SiteID, g.ResourceID, newVer, newState, in.VehicleID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return res, nil
}

// activeResourceCapacity 返回资源活跃容量水位：预约+授权+实占+未知（各计一次）。
func activeResourceCapacity(ctx context.Context, q store.Querier, siteID, resourceID string) (int64, error) {
	var used int64
	if err := q.QueryRow(ctx,
		`SELECT coalesce(sum(capacity_unit),0) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`,
		siteID, resourceID).Scan(&used); err != nil {
		return 0, err
	}
	// Q08：现场未登记占用与预约共存时也计 1（不再只在预约合计为零时加算）；
	// 若同资源已有 OCCUPIED/UNKNOWN 预约（同一物理占用的预约侧记录），避免重复计数。
	var occ string
	if err := q.QueryRow(ctx,
		`SELECT occupancy FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id=$2`,
		siteID, resourceID).Scan(&occ); err == nil && (occ == "occupied" || occ == "unknown") {
		var occReserved int64
		if err := q.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND physical_resource_id=$2 AND state IN ('OCCUPIED','UNKNOWN')`,
			siteID, resourceID).Scan(&occReserved); err == nil && occReserved == 0 {
			used++
		}
	}
	return used, nil
}

// activeWaitPointCapacity 返回等待点活跃容量水位（放行需段末合法等待点）。
func activeWaitPointCapacity(ctx context.Context, q store.Querier, siteID, waitPointID string) (int64, error) {
	var used int64
	err := q.QueryRow(ctx,
		`SELECT coalesce(sum(capacity_unit),0) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND wait_point_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`,
		siteID, waitPointID).Scan(&used)
	return used, err
}

// versionConflict 版本竞争错误（调用方丢弃旧候选重算）。
func versionConflict(detail string) error {
	return status.Errorf(codes.FailedPrecondition, "VERSION_CONFLICT: %s", detail)
}

// isVersionConflict 判断是否版本竞争（快照过期）。
func isVersionConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "VERSION_CONFLICT")
}

// isCapacityConflict 判断是否容量竞争（提交时容量已满）。
func isCapacityConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "CAPACITY_CONFLICT")
}
