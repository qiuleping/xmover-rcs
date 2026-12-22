package core

// 跨域交接（03统一资源交通与地图.md §4）：handoffId 贯穿恢复；PREPARED 原子预留
// 共享连接与目标落点（源域保有推进权、目标域仅持接收预约）；TRANSFERRING 按已授权
// 连接执行并持久化证据；COMMITTED 落点确认后原子切换车辆归属并递增所有权与控制
// 版本；ABORTED/RECONCILING 按 handoffId + 现场证据恢复，失联冻结双方动作。
// 同 handoffId 同参幂等（A13 handoffId 恢复交接）。

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// 交接预留时窗（连接与落点容量保护时长）。
const handoffHorizon = 10 * time.Minute

// 交接状态。
const (
	hoStatePrepared     = "PREPARED"
	hoStateTransferring = "TRANSFERRING"
	hoStateCommitted    = "COMMITTED"
	hoStateAborted      = "ABORTED"
	hoStateReconciling  = "RECONCILING"
)

// HandoffInput 是跨域交接输入。
type HandoffInput struct {
	SiteID               string
	HandoffID            string
	TaskID               string
	VehicleID            string
	SourceDomainID       string
	TargetDomainID       string
	ConnectionResourceID string
	TargetLandingPointID string
	// DoorResourceID 是设施联锁的可选门通道绑定（D13）：进梯/选层前门必须已关，
	// 门通道必须有“已清空且新鲜”的占用证据；为空时不做门联锁判定（既有调用方零改动）。
	DoorResourceID string
}

// HandoffView 是交接视图。
type HandoffView struct {
	HandoffID            string
	SourceDomainID       string
	TargetDomainID       string
	TaskID               string
	VehicleID            string
	ConnectionResourceID string
	TargetLandingPointID string
	State                string
	OwnershipVersion     uint64
	DeviceControlVersion uint64
	// FacilityReleases 是 COMMITTED 时设施交接资源的释放结论（D13）：
	// 有离开证据的写 released_by_evidence；证据不足的保持活跃并给出原因码。
	FacilityReleases []FacilityReleaseNote
}

// PrepareHandoff 准备跨域交接：锁车辆与连接/落点资源，原子预留并登记 PREPARED。
// 幂等：同 handoffId 同参返回已有（含后续推进状态），异参冲突。
func (s *Store) PrepareHandoff(ctx context.Context, in *HandoffInput) (*HandoffView, error) {
	if in == nil || in.HandoffID == "" || in.TaskID == "" || in.VehicleID == "" ||
		in.SourceDomainID == "" || in.TargetDomainID == "" || in.ConnectionResourceID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 交接缺少必要字段")
	}
	// D13 门/电梯联锁：进梯前选层要求门已关（门通道有清空证据）。联动失败只挂
	// 等待边并返回可诊断原因，不占用任何容量，也不留下半截 PREPARED 记录。
	if in.DoorResourceID != "" {
		verdict, err := s.EvaluateFacilityInterlock(ctx, FacilityInterlockInput{
			SiteID: in.SiteID, HandoffID: in.HandoffID, Action: FacilityActionRequestFloor,
			DoorResourceID: in.DoorResourceID,
		})
		if err != nil {
			return nil, err
		}
		if !verdict.Allowed {
			// 等待边以任务为等待方（0032 的 TASK 维度），原因码可定位到具体规则。
			_ = s.RecordWaitEdge(ctx, in.SiteID, in.SourceDomainID, in.TaskID, in.VehicleID,
				verdict.ResourceID, "", "", verdict.Reason())
			return nil, status.Errorf(codes.FailedPrecondition,
				"FACILITY_INTERLOCK:%s 设施资源 %s %s", verdict.Code, verdict.ResourceID, verdict.Detail)
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 幂等/异参检查（锁行）。
	var storedSrc, storedTgt, storedTask, storedVeh, storedConn, storedState string
	var storedLand *string
	var ownVer, ctlVer int64
	err = tx.QueryRow(ctx,
		`SELECT source_domain_id, target_domain_id, task_id, vehicle_id, connection_resource_id,
		         target_landing_point_id, state, ownership_version, device_control_version
		 FROM rcs_core.cross_domain_handoffs WHERE handoff_id=$1 AND site_id=$2 FOR UPDATE`,
		in.HandoffID, in.SiteID).
		Scan(&storedSrc, &storedTgt, &storedTask, &storedVeh, &storedConn, &storedLand,
			&storedState, &ownVer, &ctlVer)
	switch {
	case err == nil:
		if storedSrc != in.SourceDomainID || storedTgt != in.TargetDomainID ||
			storedTask != in.TaskID || storedVeh != in.VehicleID ||
			storedConn != in.ConnectionResourceID ||
			derefOrEmpty(storedLand) != in.TargetLandingPointID {
			return nil, status.Error(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: 同 handoffId 异参")
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return handoffView(storedState, in, uint64(ownVer), uint64(ctlVer)), nil
	case err != store.ErrNoRows:
		return nil, err
	}

	// 锁车辆行：复核归属为源域且任务归属匹配（源域保有推进权）。
	var curDomain, assigned string
	if err := tx.QueryRow(ctx,
		`SELECT current_domain_id, assigned_task_id, ownership_version, device_control_version
		 FROM rcs_core.vehicles WHERE vehicle_id=$1 AND site_id=$2 FOR UPDATE`,
		in.VehicleID, in.SiteID).Scan(&curDomain, &assigned, &ownVer, &ctlVer); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "VEHICLE_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if curDomain != in.SourceDomainID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"DOMAIN_MISMATCH: 车辆归属域 %s 与源域 %s 不符", curDomain, in.SourceDomainID)
	}
	if assigned != in.TaskID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"ASSIGNMENT_MISMATCH: 车辆任务归属 %s 与交接任务 %s 不符", assigned, in.TaskID)
	}

	// 连接与落点资源父行（固定锁序）：容量复核后预留（源域持有，目标域仅接收预约）。
	resourceIDs := []string{in.ConnectionResourceID}
	if in.TargetLandingPointID != "" && in.TargetLandingPointID != in.ConnectionResourceID {
		resourceIDs = append(resourceIDs, in.TargetLandingPointID)
	}
	sort.Strings(resourceIDs)
	now := time.Now().UTC()
	windowEnd := now.Add(handoffHorizon)
	for _, rid := range resourceIDs {
		var authState string
		var authVer, capacity int64
		err = tx.QueryRow(ctx,
			`SELECT state, authorization_version, capacity_unit
			 FROM rcs_core.resource_authorizations WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
			in.SiteID, rid).Scan(&authState, &authVer, &capacity)
		switch {
		case err == store.ErrNoRows:
			// 首次登记的交接资源按容量 1 兜底：Scan 未命中不会写 capacity，
			// 必须显式赋值，否则 capacity 保留零值会让本次交接永远判容量不足。
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_core.resource_authorizations
				 (site_id, physical_resource_id, authorization_version, state, reserved_by,
				  capacity_unit, owner_domain_id)
				 VALUES ($1,$2,1,'RELEASED',NULL,1,$3)`,
				in.SiteID, rid, in.SourceDomainID); err != nil {
				return nil, err
			}
			authVer = 1
			authState = "RELEASED"
			capacity = 1
		case err != nil:
			return nil, err
		}
		if authState == "OCCUPIED" || authState == "UNKNOWN" {
			return nil, status.Errorf(codes.FailedPrecondition,
				"RESOURCE_PROTECTED: 交接资源 %s 处于 %s 保护", rid, authState)
		}
		used, err := s.repo.ActiveResourceCapacity(ctx, tx, in.SiteID, rid)
		if err != nil {
			return nil, err
		}
		if used+1 > capacity {
			// D14：容量互斥只走 resource_authorizations.capacity_unit 的活跃合计，
			// 不用冲突组。争用返回可诊断原因并写入等待图（等待方=任务，阻塞方=
			// 当前持有者），让调度与运维能看到“谁占着轿厢/井道”，而不是只报一条
			// 无上下文的容量不足；交接状态机没有 WAITING 态，记录不落库，
			// 调用方按同一 handoffId 重试即可（03 §4 幂等恢复）。
			holder, herr := s.capacityHolder(ctx, tx, in.SiteID, rid)
			if herr != nil {
				return nil, herr
			}
			mode := s.CapacityMutexMode()
			_ = s.RecordWaitEdge(ctx, in.SiteID, in.SourceDomainID, in.TaskID, in.VehicleID,
				rid, holder.TaskID, holder.VehicleID,
				"facility_capacity:"+string(mode)+":handoff="+holder.HandoffID+
					":reservation="+holder.ReservationID)
			s.recordCapacityMutexObserve(ctx, in.SiteID, rid, in.TaskID, in.HandoffID,
				capacity, used, holder)
			ce := &FacilityCapacityError{
				ResourceID: rid, Capacity: capacity, Used: used, Holder: holder, Mode: mode,
			}
			return nil, status.Error(codes.Aborted, ce.Error())
		}
		reservationID := newID()
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.resource_reservations
			 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
			  task_id, vehicle_id, handoff_id, capacity_unit, window_start, window_end,
			  state, authorization_version)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,1,$9,$10,'RESERVED',$11)`,
			reservationID, in.SiteID, in.SourceDomainID, rid, "ho-"+in.HandoffID,
			in.TaskID, in.VehicleID, in.HandoffID, now, windowEnd, authVer); err != nil {
			return nil, err
		}
		newState := strongestState(authState, "RESERVED")
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_authorizations
			 SET authorization_version=$3, state=$4, reserved_by=$5, updated_at=now()
			 WHERE site_id=$1 AND physical_resource_id=$2`,
			in.SiteID, rid, authVer+1, newState, in.VehicleID); err != nil {
			return nil, err
		}
	}

	// 登记交接（PREPARED：源域保有推进权，目标域仅持接收预约）。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.cross_domain_handoffs
		 (handoff_id, site_id, source_domain_id, target_domain_id, task_id, vehicle_id,
		  connection_resource_id, target_landing_point_id, ownership_version,
		  device_control_version, state)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'PREPARED')`,
		in.HandoffID, in.SiteID, in.SourceDomainID, in.TargetDomainID, in.TaskID, in.VehicleID,
		in.ConnectionResourceID, nullableString(in.TargetLandingPointID), ownVer, ctlVer); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return handoffView(hoStatePrepared, in, uint64(ownVer), uint64(ctlVer)), nil
}

// CommitHandoff 推进交接：未落点确认时持久化移动证据并进入 TRANSFERRING；
// 落点确认后原子切换车辆归属到目标域并递增所有权与控制版本（COMMITTED）。
// 幂等：已 COMMITTED 时返回既有结果。
func (s *Store) CommitHandoff(ctx context.Context, siteID, handoffID string,
	evidence any, landingConfirmed bool) (*HandoffView, error) {
	if handoffID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 handoffId")
	}
	evidenceJSON, err := marshalHandoffEvidence(evidence)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 证据编码失败: %v", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var src, tgt, task, veh, conn, state string
	var land *string
	var ownVer, ctlVer int64
	if err := tx.QueryRow(ctx,
		`SELECT source_domain_id, target_domain_id, task_id, vehicle_id, connection_resource_id,
		         target_landing_point_id, state, ownership_version, device_control_version
		 FROM rcs_core.cross_domain_handoffs WHERE handoff_id=$1 AND site_id=$2 FOR UPDATE`,
		handoffID, siteID).Scan(&src, &tgt, &task, &veh, &conn, &land, &state, &ownVer, &ctlVer); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "HANDOFF_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	switch state {
	case hoStateCommitted:
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return handoffView(state, handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land)),
			uint64(ownVer), uint64(ctlVer)), nil
	case hoStateReconciling, hoStateAborted:
		return nil, status.Errorf(codes.FailedPrecondition,
			"HANDOFF_INVALID: 交接状态 %s 无法推进", state)
	}

	in := handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land))
	// D13 出口联锁：开门/进梯（转 TRANSFERRING）前目标出口（落点）必须已清空；
	// 未清空只挂等待边并返回可诊断原因，交接状态不前进（不空转、不误放行）。
	if !landingConfirmed && derefOrEmpty(land) != "" {
		verdict, err := s.EvaluateFacilityInterlock(ctx, FacilityInterlockInput{
			SiteID: siteID, HandoffID: handoffID, Action: FacilityActionOpenDoor,
			ExitResourceID: derefOrEmpty(land),
		})
		if err != nil {
			return nil, err
		}
		if !verdict.Allowed {
			_ = s.RecordWaitEdge(ctx, siteID, src, task, veh, verdict.ResourceID,
				"", "", verdict.Reason())
			return nil, status.Errorf(codes.FailedPrecondition,
				"FACILITY_INTERLOCK:%s 设施资源 %s %s", verdict.Code, verdict.ResourceID, verdict.Detail)
		}
	}
	if landingConfirmed {
		// COMMITTED：锁车辆行，原子切换归属并递增所有权与控制版本（03 §4）。
		var curDomain string
		if err := tx.QueryRow(ctx,
			`SELECT current_domain_id FROM rcs_core.vehicles WHERE vehicle_id=$1 AND site_id=$2 FOR UPDATE`,
			veh, siteID).Scan(&curDomain); err == store.ErrNoRows {
			return nil, status.Error(codes.NotFound, "VEHICLE_NOT_FOUND")
		} else if err != nil {
			return nil, err
		}
		if curDomain != src {
			return nil, status.Errorf(codes.FailedPrecondition,
				"DOMAIN_MISMATCH: 交接时车辆归属域 %s 与源域 %s 不符", curDomain, src)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.vehicles
			 SET current_domain_id=$3, ownership_version=ownership_version+1,
			     device_control_version=device_control_version+1, updated_at=now()
			 WHERE vehicle_id=$1 AND site_id=$2`,
			veh, siteID, tgt); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.cross_domain_handoffs
			 SET state='COMMITTED', evidence=$3, ownership_version=ownership_version+1,
			     device_control_version=device_control_version+1, updated_at=now()
			 WHERE handoff_id=$1 AND site_id=$2`,
			handoffID, siteID, evidenceJSON); err != nil {
			return nil, err
		}
		// D13：交接提交后按现场离开证据释放设施资源（轿厢/门通道/落点），
		// 证据不足的保持活跃并落保护原因——共享资源按各自物理释放条件清理（03 §4）。
		notes, affected, err := s.releaseHandoffFacilitiesTx(ctx, tx, siteID, handoffID, task, veh)
		if err != nil {
			return nil, err
		}
		if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, affected); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		view := handoffView(hoStateCommitted, in, uint64(ownVer)+1, uint64(ctlVer)+1)
		view.FacilityReleases = notes
		return view, nil
	}
	// TRANSFERRING：按已授权连接执行，持久化位置与现场设施证据。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.cross_domain_handoffs
		 SET state='TRANSFERRING', evidence=$3, updated_at=now()
		 WHERE handoff_id=$1 AND site_id=$2`,
		handoffID, siteID, evidenceJSON); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return handoffView(hoStateTransferring, in, uint64(ownVer), uint64(ctlVer)), nil
}

// ReconcileHandoff 失联/超时：交接进入 RECONCILING，冻结双方新动作（按 handoffId
// 幂等恢复，03 §4）。终态（COMMITTED/ABORTED）拒绝变更。
func (s *Store) ReconcileHandoff(ctx context.Context, siteID, handoffID, reason string) (*HandoffView, error) {
	if handoffID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 handoffId")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var src, tgt, task, veh, conn, state string
	var land *string
	var ownVer, ctlVer int64
	if err := tx.QueryRow(ctx,
		`SELECT source_domain_id, target_domain_id, task_id, vehicle_id, connection_resource_id,
		         target_landing_point_id, state, ownership_version, device_control_version
		 FROM rcs_core.cross_domain_handoffs WHERE handoff_id=$1 AND site_id=$2 FOR UPDATE`,
		handoffID, siteID).Scan(&src, &tgt, &task, &veh, &conn, &land, &state, &ownVer, &ctlVer); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "HANDOFF_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if state == hoStateReconciling {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return handoffView(state, handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land)),
			uint64(ownVer), uint64(ctlVer)), nil
	}
	if state == hoStateCommitted || state == hoStateAborted {
		return nil, status.Errorf(codes.FailedPrecondition,
			"HANDOFF_INVALID: 交接终态 %s 无法置为失联", state)
	}
	evidenceJSON := map[string]string{"reason": reason}
	raw, _ := json.Marshal(evidenceJSON)
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.cross_domain_handoffs
		 SET state='RECONCILING', evidence=$3, updated_at=now()
		 WHERE handoff_id=$1 AND site_id=$2`,
		handoffID, siteID, raw); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return handoffView(hoStateReconciling,
		handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land)),
		uint64(ownVer), uint64(ctlVer)), nil
}

// AbortHandoff 证实连接尚未放行且无实占时撤销交接（ABORTED）并释放预留（03 §4）。
func (s *Store) AbortHandoff(ctx context.Context, siteID, handoffID, reason string) (*HandoffView, error) {
	if handoffID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 handoffId")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var src, tgt, task, veh, conn, state string
	var land *string
	var ownVer, ctlVer int64
	if err := tx.QueryRow(ctx,
		`SELECT source_domain_id, target_domain_id, task_id, vehicle_id, connection_resource_id,
		         target_landing_point_id, state, ownership_version, device_control_version
		 FROM rcs_core.cross_domain_handoffs WHERE handoff_id=$1 AND site_id=$2 FOR UPDATE`,
		handoffID, siteID).Scan(&src, &tgt, &task, &veh, &conn, &land, &state, &ownVer, &ctlVer); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "HANDOFF_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if state == hoStateAborted {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return handoffView(state, handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land)),
			uint64(ownVer), uint64(ctlVer)), nil
	}
	if state != hoStatePrepared {
		return nil, status.Errorf(codes.FailedPrecondition,
			"HANDOFF_INVALID: 仅 PREPARED 可撤销（当前 %s）", state)
	}
	// 释放交接预留并清理受影响资源父行。
	affected := make(map[string]bool)
	rows, err := tx.Query(ctx,
		`SELECT physical_resource_id FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND handoff_id=$2 AND state='RESERVED'`, siteID, handoffID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			rows.Close()
			return nil, err
		}
		affected[rid] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.resource_reservations SET state='RELEASED', released_at=now(), updated_at=now()
		 WHERE site_id=$1 AND handoff_id=$2 AND state='RESERVED'`,
		siteID, handoffID); err != nil {
		return nil, err
	}
	if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, affected); err != nil {
		return nil, err
	}
	evidenceJSON := map[string]string{"reason": reason}
	raw, _ := json.Marshal(evidenceJSON)
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.cross_domain_handoffs
		 SET state='ABORTED', evidence=$3, updated_at=now()
		 WHERE handoff_id=$1 AND site_id=$2`,
		handoffID, siteID, raw); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return handoffView(hoStateAborted,
		handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land)),
		uint64(ownVer), uint64(ctlVer)), nil
}

// GetHandoff 按 handoffId 查询交接状态（恢复入口）。
func (s *Store) GetHandoff(ctx context.Context, siteID, handoffID string) (*HandoffView, error) {
	var src, tgt, task, veh, conn, state string
	var land *string
	var ownVer, ctlVer int64
	err := s.db.QueryRow(ctx,
		`SELECT source_domain_id, target_domain_id, task_id, vehicle_id, connection_resource_id,
		         target_landing_point_id, state, ownership_version, device_control_version
		 FROM rcs_core.cross_domain_handoffs WHERE handoff_id=$1 AND site_id=$2`,
		handoffID, siteID).Scan(&src, &tgt, &task, &veh, &conn, &land, &state, &ownVer, &ctlVer)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "HANDOFF_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	return handoffView(state, handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, derefOrEmpty(land)),
		uint64(ownVer), uint64(ctlVer)), nil
}

// handoffView 构造交接视图。
func handoffView(state string, in *HandoffInput, ownVer, ctlVer uint64) *HandoffView {
	return &HandoffView{
		HandoffID:            in.HandoffID,
		SourceDomainID:       in.SourceDomainID,
		TargetDomainID:       in.TargetDomainID,
		TaskID:               in.TaskID,
		VehicleID:            in.VehicleID,
		ConnectionResourceID: in.ConnectionResourceID,
		TargetLandingPointID: in.TargetLandingPointID,
		State:                state,
		OwnershipVersion:     ownVer,
		DeviceControlVersion: ctlVer,
	}
}

// handoffInputOf 由查询结果还原交接输入（视图构造用）。
func handoffInputOf(siteID, handoffID, task, veh, src, tgt, conn, land string) *HandoffInput {
	return &HandoffInput{
		SiteID: siteID, HandoffID: handoffID, TaskID: task, VehicleID: veh,
		SourceDomainID: src, TargetDomainID: tgt,
		ConnectionResourceID: conn, TargetLandingPointID: land,
	}
}

// marshalHandoffEvidence 编码交接证据（任意可 JSON 化对象或已有字节）。
func marshalHandoffEvidence(evidence any) ([]byte, error) {
	if evidence == nil {
		return []byte("{}"), nil
	}
	switch v := evidence.(type) {
	case []byte:
		return v, nil
	case string:
		return []byte(v), nil
	default:
		return json.Marshal(v)
	}
}
