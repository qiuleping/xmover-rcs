package core

// 工作者持久化操作（Q01）：任务分配/执行/终态迁移、资源预约与授权释放、
// 后置依赖推进与本地步骤结果写入；与 WMS 回传 Outbox 事件同事务提交。

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// workerTaskRow 是工作者事务内锁定的任务行。
type workerTaskRow struct {
	taskID     string
	externalID string
	version    int64
	state      int32
	wmsState   string
	station    *string
	layer      *int32
	vehicle    *string
	opTime     *time.Time
}

// AssignTaskFromGrant 在调度提交首段许可后推进任务为 ASSIGNED：复核车辆唯一分配
// 属于本任务，写入车辆与首动作站点/层投影并写 WMS dispatch 事件。幂等：同车已
// 分配的重复调用直接返回。
func (s *Store) AssignTaskFromGrant(ctx context.Context, siteID, taskID, vehicleID string) error {
	if taskID == "" || vehicleID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少任务或车辆")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// R1：调度推进任务也属于关键写入，先复核租约与站点代次栅栏（与提交入口
	// 同锁序：都在业务行锁之前），并取已校验代次作为写值（S1）。
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		return err
	}
	epoch, denial, err := s.resolveEpochFenceTx(ctx, tx, siteID, nil, commitOpDispatch)
	if err != nil {
		return s.failCommitFence(ctx, tx, denial, err)
	}

	r, err := lockWorkerTask(ctx, tx, siteID, taskID)
	if err != nil {
		return err
	}
	if terminalState(rcsv1.TaskState(r.state)) {
		return nil
	}
	if rstate := rcsv1.TaskState(r.state); !schedulableState(rstate) &&
		rstate != rcsv1.TaskState_TASK_ASSIGNED {
		return nil
	}
	if rcsv1.TaskState(r.state) == rcsv1.TaskState_TASK_ASSIGNED {
		if r.vehicle != nil && *r.vehicle == vehicleID {
			return nil
		}
		return status.Errorf(codes.FailedPrecondition,
			"VERSION_CONFLICT: 任务 %s 已分配其他车辆", taskID)
	}
	// 复核车辆唯一分配由本次调度提交建立（防止工作流错误推进未放行任务）。
	var assigned *string
	err = tx.QueryRow(ctx,
		`SELECT assigned_task_id FROM rcs_core.vehicles
		 WHERE vehicle_id=$1 AND site_id=$2 FOR UPDATE`, vehicleID, siteID).Scan(&assigned)
	if err == store.ErrNoRows {
		return status.Errorf(codes.FailedPrecondition, "VEHICLE_NOT_FOUND: 车辆 %s 未登记", vehicleID)
	}
	if err != nil {
		return err
	}
	if assigned == nil || *assigned != taskID {
		return status.Errorf(codes.FailedPrecondition,
			"VEHICLE_NOT_ASSIGNED: 车辆 %s 未绑定任务 %s", vehicleID, taskID)
	}
	// 首个动作的站点/层作为 WMS 投影（任务无动作视为非法任务）。
	var station string
	var layer int32
	err = tx.QueryRow(ctx,
		`SELECT external_station_code, layer FROM rcs_core.task_actions
		 WHERE task_id=$1 ORDER BY seq LIMIT 1`, taskID).Scan(&station, &layer)
	if err == store.ErrNoRows {
		return status.Errorf(codes.FailedPrecondition, "INVALID_TASK: 任务 %s 缺少有序动作", taskID)
	}
	if err != nil {
		return err
	}
	newVersion := r.version + 1
	opTime := time.Now().UTC()
	// 任务投影同时记录已校验站点代次（S1）：不再依赖列默认 1，
	// 接管对账按代次区分切换前后的任务投影。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=$2, wms_state='dispatch',
		     wms_station=$3, wms_layer=$4, wms_vehicle_id=$5, wms_op_time=$6,
		     site_epoch=$9, updated_at=now()
		 WHERE task_id=$7 AND site_id=$8`,
		int32(rcsv1.TaskState_TASK_ASSIGNED), newVersion, station, layer, vehicleID, opTime,
		taskID, siteID, epoch); err != nil {
		return err
	}
	ws := wmsStatusFor("dispatch", &station, &layer, &vehicleID, &opTime)
	if err := s.writeTaskEvent(ctx, tx, siteID, siteID, "", taskID, r.externalID,
		uint64(newVersion), ws); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// MarkTaskRunning 推进任务进入 RUNNING 并投影当前 WMS 动作（load/unload）；
// 状态与投影都未变化时幂等返回；投影变化时写 WMS 回传事件。
func (s *Store) MarkTaskRunning(ctx context.Context, siteID, taskID, wmsState string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := lockWorkerTask(ctx, tx, siteID, taskID)
	if err != nil {
		return err
	}
	cur := rcsv1.TaskState(r.state)
	if terminalState(cur) || cur == rcsv1.TaskState_TASK_PAUSED ||
		cur == rcsv1.TaskState_TASK_CANCELED || cur == rcsv1.TaskState_TASK_CANCELING {
		return nil
	}
	if cur != rcsv1.TaskState_TASK_ASSIGNED && cur != rcsv1.TaskState_TASK_RUNNING {
		return nil
	}
	nextWms := wmsState
	if nextWms == "" {
		nextWms = r.wmsState
	}
	if cur == rcsv1.TaskState_TASK_RUNNING && nextWms == r.wmsState {
		return nil
	}
	newVersion := r.version + 1
	opTime := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=$2, wms_state=$3, wms_op_time=$4, updated_at=now()
		 WHERE task_id=$5 AND site_id=$6`,
		int32(rcsv1.TaskState_TASK_RUNNING), newVersion, nextWms, opTime, taskID, siteID); err != nil {
		return err
	}
	// 仅当 WMS 投影状态变化时写回传事件（内部状态切换不重复回传同一状态）。
	if nextWms != r.wmsState {
		ws := wmsStatusFor(nextWms, r.station, r.layer, r.vehicle, &opTime)
		if err := s.writeTaskEvent(ctx, tx, siteID, siteID, "", taskID, r.externalID,
			uint64(newVersion), ws); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// CompleteTaskExecution 将任务收敛到终态（成功/失败），同事务写 WMS 回调事件、
// 结算本任务物理占用并推进已满足依赖的后置任务。
//
// R08：终态写入在事务内复核生产租约与站点代次（栅栏），旧代次的终态提交零业务写。
// R03：任务终态与物理占用解耦——
//   - 未放行预约（RESERVED）从未产生物理占用，直接释放；
//   - 成功收敛（任务在授权终点完成，具备设备终态证据）视为离开证据，释放预约；
//   - 失败/取消且没有离开证据时保持 OCCUPIED/UNKNOWN 占用并记录保护原因，
//     容量水位不下降，预约行不删除（仍可按 taskId 查到）。
func (s *Store) CompleteTaskExecution(ctx context.Context, siteID, taskID string,
	succeeded bool, reason string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// R08：先复核生产租约与站点代次栅栏（锁序保持不变：栅栏在任何业务行锁之前）。
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		return err
	}
	if _, denial, err := s.resolveEpochFenceTx(ctx, tx, siteID, nil, commitOpTerminal); err != nil {
		return s.failCommitFence(ctx, tx, denial, err)
	}
	// 显式携带请求代次时，必须与库内当前代次一致（旧主/旧会话的终态提交被拒）。
	if reqEpoch, has := requestEpochFrom(ctx); has && reqEpoch != nil {
		if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
			denial := &epochFenceDenial{
				SiteID: siteID, Op: commitOpTerminal, Code: "STALE_EPOCH",
				Reason: err.Error(), Epoch: reqEpoch,
			}
			return s.failCommitFence(ctx, tx, denial, err)
		}
	}

	r, err := lockWorkerTask(ctx, tx, siteID, taskID)
	if err != nil {
		return err
	}
	if terminalState(rcsv1.TaskState(r.state)) {
		return nil
	}
	finalState := rcsv1.TaskState_TASK_FAILED
	finalWms := "failed"
	if succeeded {
		finalState = rcsv1.TaskState_TASK_SUCCEEDED
		finalWms = "finished"
	}
	newVersion := r.version + 1
	opTime := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=$2, wms_state=$3, wms_op_time=$4, updated_at=now()
		 WHERE task_id=$5 AND site_id=$6`,
		int32(finalState), newVersion, finalWms, opTime, taskID, siteID); err != nil {
		return err
	}
	ws := wmsStatusFor(finalWms, r.station, r.layer, r.vehicle, &opTime)
	if err := s.writeTaskEvent(ctx, tx, siteID, siteID, "", taskID, r.externalID,
		uint64(newVersion), ws); err != nil {
		return err
	}

	// R03：占用结算与任务终态解耦，逐个预约按离开证据决定释放还是保持保护。
	released, err := s.settleOccupancy(ctx, tx, siteID, taskID, succeeded)
	if err != nil {
		return err
	}
	if len(released) > 0 {
		if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, released); err != nil {
			return err
		}
	}
	// 解除车辆唯一分配并清理等待边（解绑不丢失任务与资源关联：预约行仍在）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=NULL, updated_at=now()
		 WHERE site_id=$1 AND assigned_task_id=$2`, siteID, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges WHERE site_id=$1 AND waiter_task_id=$2`,
		siteID, taskID); err != nil {
		return err
	}
	// 任务失败收敛时把未决命令意图置拒绝（证据保持只读记录）。
	if !succeeded {
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.command_intents SET result_state='rejected'
			 WHERE site_id=$1 AND task_id=$2 AND result_state IS NULL`,
			siteID, taskID); err != nil {
			return err
		}
	}
	if err := promoteDependents(ctx, tx, siteID, taskID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// settleOccupancy 结算任务占用的预约（R03）：返回已释放的资源集合（供授权父行清理）。
//
// 只有离开证据成立才释放：
//   - RESERVED 从未放行，不构成物理占用，直接释放；
//   - 任务成功收敛（设备终态证据推进到 SUCCEEDED）视为离开证据；
//   - 失败/取消时仅当实占观测明确为 clear 才释放，否则保持 OCCUPIED/UNKNOWN 保护。
func (s *Store) settleOccupancy(ctx context.Context, tx store.Tx, siteID, taskID string,
	succeeded bool) (map[string]bool, error) {
	rows, err := tx.Query(ctx,
		`SELECT reservation_id, physical_resource_id, state
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		 FOR UPDATE`, siteID, taskID)
	if err != nil {
		return nil, err
	}
	type row struct {
		id, resourceID, state string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.resourceID, &r.state); err != nil {
			rows.Close()
			return nil, err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	released := make(map[string]bool)
	for _, r := range pending {
		evidence, proven := "", false
		switch {
		case r.state == "RESERVED":
			evidence, proven = "never-entered", true
		case succeeded:
			evidence, proven = "task-terminal-evidence", true
		default:
			occ, ok, oerr := occupancyOf(ctx, tx, siteID, r.resourceID)
			if oerr != nil {
				return nil, oerr
			}
			// 无观测不得推断为空（R03-04）：读取失败或没有观测都保持保护。
			if ok && occ == "clear" {
				evidence, proven = "occupancy=clear", true
			}
		}
		if proven {
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.resource_reservations
				 SET state='RELEASED', released_at=now(), updated_at=now(),
				     released_by_evidence=$3, protection_reason=NULL
				 WHERE reservation_id=$1 AND site_id=$2`,
				r.id, siteID, evidence); err != nil {
				return nil, err
			}
			released[r.resourceID] = true
			continue
		}
		// 保持保护：占用继续计入容量，并记录可对账的保护原因。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_reservations
			 SET protection_reason=$3, protected_since=COALESCE(protected_since, now()),
			     updated_at=now()
			 WHERE reservation_id=$1 AND site_id=$2`,
			r.id, siteID, protectionReason(r.state)); err != nil {
			return nil, err
		}
	}
	return released, nil
}

// protectionReason 把保持保护的预约状态映射为稳定原因码（告警与对账可定位）。
func protectionReason(state string) string {
	if state == "UNKNOWN" {
		return "OCCUPANCY_UNKNOWN"
	}
	return "DEPARTURE_UNPROVEN"
}

// occupancyOf 读取资源当前实占观测；无观测返回 ok=false（不得据此推断为空）。
func occupancyOf(ctx context.Context, q store.Querier, siteID, resourceID string) (string, bool, error) {
	var occ string
	err := q.QueryRow(ctx,
		`SELECT occupancy FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID).Scan(&occ)
	if err == store.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return occ, true, nil
}

// promoteDependents 把前驱全部成功完成的后置任务从 WAITING_DEPENDENCY 置为 READY。
func promoteDependents(ctx context.Context, tx store.Tx, siteID, completedTaskID string) error {
	rows, err := tx.Query(ctx,
		`SELECT t.task_id FROM rcs_core.tasks t
		 WHERE t.site_id=$1 AND t.state=2
		   AND EXISTS (SELECT 1 FROM rcs_core.task_dependencies d
		               WHERE d.task_id=t.task_id AND d.predecessor_type='task'
		                 AND d.predecessor_task_id=$2)
		 FOR UPDATE OF t`, siteID, completedTaskID)
	if err != nil {
		return err
	}
	var dependents []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		dependents = append(dependents, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, depID := range dependents {
		var remaining int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.task_dependencies d
			 LEFT JOIN rcs_core.tasks p ON p.task_id=d.predecessor_task_id AND p.site_id=$1
			 WHERE d.task_id=$2 AND d.predecessor_type='task'
			   AND (p.task_id IS NULL OR p.state <> $3)`,
			siteID, depID, int32(rcsv1.TaskState_TASK_SUCCEEDED)).Scan(&remaining); err != nil {
			return err
		}
		if remaining > 0 {
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks
			 SET state=$1, task_version=task_version+1, updated_at=now()
			 WHERE task_id=$2 AND site_id=$3`,
			int32(rcsv1.TaskState_TASK_READY), depID, siteID); err != nil {
			return err
		}
	}
	return nil
}

// setIntentResultLocal 写入本地步骤（等待/不支持动作）的终态结果。
func (s *Store) setIntentResultLocal(ctx context.Context, siteID, taskID, intentID, result string) error {
	_, err := s.db.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET result_state=$4, state=$4
		 WHERE intent_id=$1 AND site_id=$2 AND task_id=$3 AND result_state IS NULL`,
		intentID, siteID, taskID, result)
	return err
}

// lockWorkerTask 事务内锁定任务行并读取工作者所需投影字段。
func lockWorkerTask(ctx context.Context, tx store.Tx, siteID, taskID string) (workerTaskRow, error) {
	var r workerTaskRow
	err := tx.QueryRow(ctx,
		`SELECT task_id, external_task_id, task_version, state, wms_state,
		        wms_station, wms_layer, wms_vehicle_id, wms_op_time
		 FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2 FOR UPDATE`,
		taskID, siteID).Scan(&r.taskID, &r.externalID, &r.version, &r.state,
		&r.wmsState, &r.station, &r.layer, &r.vehicle, &r.opTime)
	if err == store.ErrNoRows {
		return workerTaskRow{}, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	}
	return r, err
}

// wmsStatusFor 由任务投影字段构造完整 WMS 状态事件快照。
func wmsStatusFor(state string, station *string, layer *int32, vehicle *string,
	opTime *time.Time) *rcsv1.WmsTaskStatus {
	ws := &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_State(wmsStateEnum(state))}
	if station != nil {
		ws.ExternalStationCode = station
	}
	if layer != nil {
		l := uint32(*layer)
		ws.Layer = &l
	}
	if vehicle != nil {
		ws.VehicleId = vehicle
	}
	if opTime != nil {
		ws.OperationAt = timestamppb.New(*opTime)
	}
	return ws
}
