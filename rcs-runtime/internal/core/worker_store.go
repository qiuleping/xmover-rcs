package core

// 工作者持久化操作（Q01）：任务分配/执行/终态迁移、资源预约与授权释放、
// 后置依赖推进与本地步骤结果写入；与 WMS 回传 Outbox 事件同事务提交。

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// occupancyMaxAge 是“可信位置/设施反馈”作为离开证据的最长时效（R03）：
// 超过该时长的观测不能用于释放资源，只能保持保护。
const occupancyMaxAge = 5 * time.Minute

// logger 返回数据层日志出口（未注入时用默认 logger）。
func (s *Store) logger() *slog.Logger {
	return slog.Default()
}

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

// commitFenceTx 在事务内统一执行 R08 提交栅栏：生产租约 + 站点代次。
//
// 代次判定分两档：
//   - 门禁权威代次已确认（生产常态）：用 guard 代次与库内 current_site_epoch 比对，
//     旧主/脑裂一律零业务写；
//   - 本进程代次尚未确认（兼容/待确认窗口）：退化为库内代次 + 请求代次复核，
//     仍然拒绝旧代次与缺失代次（enforce 策略），不放松租约与旧代次拒绝。
func (s *Store) commitFenceTx(ctx context.Context, tx store.Tx, siteID, op string) error {
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		return err
	}
	if s.ha != nil && s.ha.Enabled() {
		if _, confirmed := s.ha.CurrentEpoch(); confirmed {
			declared, _ := requestEpochFrom(ctx)
			if _, denial, err := s.resolveEpochFenceTx(ctx, tx, siteID, declared, op); err != nil {
				return s.failCommitFence(ctx, tx, denial, err)
			}
			return nil
		}
	}
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		declared, _ := requestEpochFrom(ctx)
		denial := &epochFenceDenial{
			SiteID: siteID, Op: op, Code: "STALE_EPOCH",
			Reason: err.Error(), Epoch: declared,
		}
		return s.failCommitFence(ctx, tx, denial, err)
	}
	return nil
}

// MarkTaskRunning 推进任务进入 RUNNING 并投影当前 WMS 动作（load/unload）；
// 状态与投影都未变化时幂等返回；投影变化时写 WMS 回传事件。
func (s *Store) MarkTaskRunning(ctx context.Context, siteID, taskID, wmsState string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// R08：旧代次/旧租约不得推进任务状态（零业务写）。
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpTaskRunning); err != nil {
		return err
	}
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
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpTerminal); err != nil {
		return err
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
	released, err := s.settleOccupancy(ctx, tx, siteID, taskID)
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
// 离开证据（三项缺一不可，23P0 §3.1、ACC-R03-00）：
//   - 可信位置：车辆新鲜可信位姿已到达该段授权出口节点（已离开冲突区）；
//   - 设施反馈：device_occupancy 上报 clear，且观测时间新鲜、来源可信；
//   - 版本匹配：反馈的 authorization_version 不低于本预约登记版本。
//
// 只有「未放行（RESERVED，从未进入）」或上述离开证据成立才置 RELEASED；
// 其余（含 UNKNOWN、读取失败、观测过期、版本不匹配）一律保持保护：预约行保留、
// 容量继续计入、保护原因与起始时间落库。读取异常按“不可证明”处理，绝不回滚成释放。
func (s *Store) settleOccupancy(ctx context.Context, tx store.Tx, siteID, taskID string) (map[string]bool, error) {
	rows, err := tx.Query(ctx,
		`SELECT reservation_id, physical_resource_id, state, authorization_version, vehicle_id,
		        entered_at, COALESCE(hold_state,''), cargo_transfer_id
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		 FOR UPDATE`, siteID, taskID)
	if err != nil {
		return nil, err
	}
	type row struct {
		id, resourceID, state, vehicleID string
		holdState                        string
		cargoTransferID                  *string
		authVersion                      int64
		enteredAt                        *time.Time
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.resourceID, &r.state, &r.authVersion, &r.vehicleID,
			&r.enteredAt, &r.holdState, &r.cargoTransferID); err != nil {
			rows.Close()
			return nil, err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return map[string]bool{}, nil
	}
	// 任务授权段（R04 落库的订单授权）提供“资源 → 授权出口节点”的判据。
	segments, err := taskAuthorizedSegments(ctx, tx, siteID, taskID)
	if err != nil {
		return nil, err
	}
	released := make(map[string]bool)
	for _, r := range pending {
		// 持货保护：持货预约以货物为准，任何“离开证据/终态/取消”都不得释放
		// （0032 的 resource_reservations_cargo_held_chk 同一约束的判定侧表达）。
		if r.holdState == "CARGO_HELD" || r.cargoTransferID != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.resource_reservations
				 SET protection_reason='CARGO_HELD',
				     protected_since=COALESCE(protected_since, now()), updated_at=now()
				 WHERE reservation_id=$1 AND site_id=$2`, r.id, siteID); err != nil {
				return nil, err
			}
			continue
		}
		if r.state == "RESERVED" {
			// 从未放行：不构成物理占用，直接释放。
			if err := releaseReservation(ctx, tx, siteID, r.id, "never-entered"); err != nil {
				return nil, err
			}
			released[r.resourceID] = true
			continue
		}
		evidence, reason := s.departureEvidence(ctx, tx, siteID, segments, r.vehicleID,
			r.resourceID, r.authVersion, r.enteredAt)
		if evidence != "" {
			if err := releaseReservation(ctx, tx, siteID, r.id, evidence); err != nil {
				return nil, err
			}
			released[r.resourceID] = true
			continue
		}
		// 保持保护：容量水位不下降，记录稳定原因码与保护起始时间。
		if reason == "" {
			reason = "DEPARTURE_UNPROVEN"
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_reservations
			 SET protection_reason=$3, protected_since=COALESCE(protected_since, now()),
			     updated_at=now()
			 WHERE reservation_id=$1 AND site_id=$2`,
			r.id, siteID, reason); err != nil {
			return nil, err
		}
	}
	return released, nil
}

// releaseReservation 以离开证据释放预约（幂等：只释放仍在占用态的预约）。
func releaseReservation(ctx context.Context, tx store.Tx, siteID, reservationID, evidence string) error {
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET state='RELEASED', released_at=now(), updated_at=now(),
		     released_by_evidence=$3, protection_reason=NULL, protected_since=NULL
		 WHERE reservation_id=$1 AND site_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		reservationID, siteID, evidence)
	return err
}

// authorizedSegmentView 是订单授权段在结算侧的只读视图。
type authorizedSegmentView struct {
	ResourceID string
	ExitNodeID string
}

// taskAuthorizedSegments 读取任务所有订单的授权段（R04 落库），无授权记录返回空。
func taskAuthorizedSegments(ctx context.Context, q store.Querier, siteID, taskID string) ([]authorizedSegmentView, error) {
	rows, err := q.Query(ctx,
		`SELECT authorized_segments FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2
		 ORDER BY created_at`, siteID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []authorizedSegmentView
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var segments []struct {
			ResourceIds []string `json:"resourceIds"`
			ExitNodeId  string   `json:"exitNodeId"`
		}
		if err := json.Unmarshal(raw, &segments); err != nil {
			// 授权段不可解析时不下结论：按无授权段处理，全部保持保护。
			continue
		}
		for _, seg := range segments {
			for _, rid := range seg.ResourceIds {
				out = append(out, authorizedSegmentView{ResourceID: rid, ExitNodeID: seg.ExitNodeId})
			}
		}
	}
	return out, rows.Err()
}

// departureEvidence 判定单个预约是否具备离开证据，返回证据摘要或保持保护的原因。
//
// R03：设施反馈必须在“本次预约进入（entered_at）之后”观测到；进入前的 clear 只说明
// 资源曾经空，不能证明本次占用已离开，按 OBSERVATION_BEFORE_ENTRY 继续保护。
// entered_at 为空表示进入时间不可证明，此时任何 clear 都不构成离开证据
// （ENTRY_TIME_UNKNOWN），不得用 reservation.created_at 冒充进入时间。
func (s *Store) departureEvidence(ctx context.Context, tx store.Tx, siteID string,
	segments []authorizedSegmentView, vehicleID, resourceID string, authVersion int64,
	enteredAt *time.Time) (string, string) {
	// 1) 可信位置：车辆位姿新鲜且已在该段授权出口节点（已离开冲突区）。
	if vehicleID != "" {
		node, fresh, err := trustedVehicleNode(ctx, tx, siteID, vehicleID, occupancyMaxAge)
		if err != nil {
			s.logger().Warn("departure position read failed: keep protection",
				"siteId", siteID, "vehicleId", vehicleID, "resourceId", resourceID,
				"error", err.Error())
		} else if fresh {
			for _, seg := range segments {
				if seg.ResourceID == resourceID && seg.ExitNodeID != "" && seg.ExitNodeID == node {
					return "position-departed", ""
				}
			}
		}
	}
	// 2) 设施反馈：clear + 新鲜 + 来源可信 + 授权版本匹配。
	obs, err := occupancyObservation(ctx, tx, siteID, resourceID)
	if err != nil {
		// 读取失败不作任何推断：保持保护，不回滚终态事务。
		s.logger().Warn("occupancy observation read failed: keep protection",
			"siteId", siteID, "resourceId", resourceID, "error", err.Error())
		return "", "OBSERVATION_READ_FAILED"
	}
	if obs == nil {
		return "", protectionReasonFor(vehicleID, segments, resourceID)
	}
	if obs.sourceID == "" {
		return "", "OBSERVATION_UNTRUSTED"
	}
	if obs.observedAt.IsZero() || time.Since(obs.observedAt) > occupancyMaxAge {
		return "", "OBSERVATION_STALE"
	}
	if enteredAt == nil || enteredAt.IsZero() {
		// 进入时间不可证明：clear 可能发生在进入前，不能当离开证据。
		return "", "ENTRY_TIME_UNKNOWN"
	}
	if obs.observedAt.Before(*enteredAt) {
		// 进入前的 clear 不是本次占用的离开证据。
		return "", "OBSERVATION_BEFORE_ENTRY"
	}
	if obs.occupancy != "clear" {
		return "", protectionReason(obs.occupancy)
	}
	if obs.authVersion < authVersion {
		return "", "AUTH_VERSION_STALE"
	}
	return "occupancy=clear", ""
}

// occupancyObs 是 device_occupancy 的只读观测。
type occupancyObs struct {
	occupancy   string
	sourceID    string
	authVersion int64
	observedAt  time.Time
}

// occupancyObservation 读取资源实占观测；无观测返回 nil（不得据此推断为空）。
//
// R03：来源可信只认上报来源字段 sensor_or_source_id；缺省即“来源不可识别”，
// 不得回退 device_id（写入设备不等于观测来源，回退会让 UNKNOWN 来源冒充可信）。
func occupancyObservation(ctx context.Context, q store.Querier, siteID, resourceID string) (*occupancyObs, error) {
	var obs occupancyObs
	err := q.QueryRow(ctx,
		`SELECT occupancy, COALESCE(sensor_or_source_id,''), authorization_version, observed_at
		 FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID).
		Scan(&obs.occupancy, &obs.sourceID, &obs.authVersion, &obs.observedAt)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &obs, nil
}

// trustedVehicleNode 读取车辆可信位姿的图节点并判断新鲜度（超出阈值视为不可用）。
func trustedVehicleNode(ctx context.Context, q store.Querier, siteID, vehicleID string,
	maxAge time.Duration) (string, bool, error) {
	var raw []byte
	err := q.QueryRow(ctx,
		`SELECT snapshot FROM rcs_core.device_states
		 WHERE site_id=$1 AND device_id=$2`, siteID, vehicleID).Scan(&raw)
	if err == store.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var snap rcsv1.DeviceSnapshot
	if err := protojson.Unmarshal(raw, &snap); err != nil {
		return "", false, err
	}
	if maxAge > 0 {
		if at := snap.GetObservedAt(); at != nil && time.Since(at.AsTime()) > maxAge {
			return "", false, nil
		}
	}
	node := snap.GetLastNodeId()
	if node == "" {
		node = snap.GetPose().GetFrameId()
	}
	return node, node != "", nil
}

// protectionReason 把占用观测映射为稳定原因码（告警与对账可定位）。
func protectionReason(occupancy string) string {
	switch occupancy {
	case "occupied":
		return "OCCUPANCY_OCCUPIED"
	case "unknown":
		return "OCCUPANCY_UNKNOWN"
	}
	return "DEPARTURE_UNPROVEN"
}

// protectionReasonFor 在既无位置证明也无设施观测时给出可定位的保持保护原因。
func protectionReasonFor(vehicleID string, segments []authorizedSegmentView, resourceID string) string {
	if vehicleID == "" {
		return "NO_VEHICLE_POSITION"
	}
	for _, seg := range segments {
		if seg.ResourceID == resourceID && seg.ExitNodeID != "" {
			return "POSITION_NOT_DEPARTED"
		}
	}
	return "NO_DEPARTURE_EVIDENCE"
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

// setIntentResultLocal 写入本地判定的命令结果（等待/不支持动作/许可永久拒绝）。
//
// 可写条件是“尚未终态”：`result_state` 为空、`committed` 或 `attempted`。
// 只判空会漏掉已下发的情况——`RegisterSendAttempt` 在登记发送尝试时已把
// `result_state` 写成 `attempted`，此后许可永久拒绝再写 `rejected` 会命中 0 行，
// 意图永远停在 `attempted`：任务既不收敛也不释放，且每轮都会重复告警。
// 终态（succeeded/failed/rejected/unknown/recovered）保持首次判定，不被后来的本地判定覆盖。
func (s *Store) setIntentResultLocal(ctx context.Context, siteID, taskID, intentID, result string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// R08：旧代次/旧租约不得改写命令结果（零业务写）。
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return err
	}
	if err := setIntentResultTx(ctx, tx, siteID, taskID, intentID, result); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// setIntentResultTx 在给定事务内写命令意图结果：只允许从“未决/已下发待证据”
// （NULL / committed / attempted）改写，终态与冻结态保持首次判定（同一事务的段末
// 推进在这里落“段成功”）。
//
// 冻结期（frozen）不在白名单内：冻结期间到达的真实成功证据不会直接落库，而是等
// 下一次探测解冻（≤ min(ResendAfter×2^(ResendBudget-1), 30s)）后按正常路径复核并重
// 新落库。对账时看到 frozen 行上“已有设备证据但结果仍冻结”属于预期时序，不是证据
// 丢失；判定以解冻后的复核结果为准。
func setIntentResultTx(ctx context.Context, q store.Querier, siteID, taskID,
	intentID, result string) error {
	_, err := q.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET result_state=$4, state=$4
		 WHERE intent_id=$1 AND site_id=$2 AND task_id=$3
		   AND (result_state IS NULL OR result_state IN ('committed','attempted'))`,
		intentID, siteID, taskID, result)
	return err
}

// recordOrderContractEvent 写订单契约判定台账（I09）：observe 记“本应拒绝/本应冻结”，
// enforce 记实际拒绝/冻结；按站点、任务与命令键可定位。
func (s *Store) recordOrderContractEvent(ctx context.Context, siteID, taskID, objectKey string,
	mode OrderContractMode, result, reason string) {
	detail, err := json.Marshal(map[string]any{
		"reason": reason, "orderContractMode": string(mode),
	})
	if err != nil {
		detail = []byte(`{}`)
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail)
		 VALUES ($1,$2,'rcs-core','order_contract',$3,$4,$5::jsonb)`,
		siteID, newID(), taskID+"/"+objectKey, result, string(detail)); err != nil {
		s.logger().Warn("order contract ledger write failed", "siteId", siteID,
			"taskId", taskID, "result", result, "error", err.Error())
	}
}

// recordOrderGrantRenewedEvent 写“已下发段授权证据原地续期”台账（窗口过期重建）。
//
// 授权版本不是执行语义，续期不改几何/资源集合，但审计必须能看出“这一段被续过”：
// 台账与冻结/拒绝同走 order_contract 动作，result=renewed，detail 带版本迁移。
func (s *Store) recordOrderGrantRenewedEvent(ctx context.Context, siteID, taskID,
	orderKey string, fromVer, toVer uint64) {
	detail, err := json.Marshal(map[string]any{
		"reason":           orderErrGrantRenewed,
		"fromGrantVersion": fromVer,
		"toGrantVersion":   toVer,
	})
	if err != nil {
		detail = []byte(`{}`)
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail)
		 VALUES ($1,$2,'rcs-core','order_contract',$3,'renewed',$4::jsonb)`,
		siteID, newID(), taskID+"/"+orderKey, string(detail)); err != nil {
		s.logger().Warn("order grant renewed ledger write failed", "siteId", siteID,
			"taskId", taskID, "orderKey", orderKey, "error", err.Error())
	}
}

// TaskLastProgress 返回任务最近一次“可见进展”时间：最近一次发送尝试登记或最近
// 一条命令意图提交（两者都是 append-only 的业务事实）。
//
// 只看业务推进证据，不看 order_authorization.updated_at：授权窗口过期重建会周期性
// 续期证据行，若把它算作进展，真正停摆的任务永远不会被看门狗发现。无任何进展
// 记录时返回零值。
func (s *Store) TaskLastProgress(ctx context.Context, siteID, taskID string) (time.Time, error) {
	var at time.Time
	err := s.db.QueryRow(ctx,
		`SELECT GREATEST(
		     COALESCE((SELECT max(sent_at) FROM rcs_core.send_attempts
		                WHERE site_id=$1 AND task_id=$2), 'epoch'::timestamptz),
		     COALESCE((SELECT max(committed_at) FROM rcs_core.command_intents
		                WHERE site_id=$1 AND task_id=$2), 'epoch'::timestamptz))`,
		siteID, taskID).Scan(&at)
	if err != nil {
		return time.Time{}, err
	}
	if !at.After(time.Unix(0, 0)) {
		return time.Time{}, nil
	}
	return at, nil
}

// recordTaskStallEvent 写任务级停摆台账（D，可观测）：action=task_stall、
// result=stalled，detail 带命令、步骤与已停摆时长，供运维告警与事后定位。
func (s *Store) recordTaskStallEvent(ctx context.Context, siteID, taskID, commandID,
	stepKey string, idle time.Duration) {
	detail, err := json.Marshal(map[string]any{
		"reason": taskStallReason, "commandId": commandID, "stepKey": stepKey,
		"idleSeconds": int(idle.Seconds()),
	})
	if err != nil {
		detail = []byte(`{}`)
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail)
		 VALUES ($1,$2,'rcs-core','task_stall',$3,'stalled',$4::jsonb)`,
		siteID, newID(), taskID, string(detail)); err != nil {
		s.logger().Warn("task stall ledger write failed", "siteId", siteID,
			"taskId", taskID, "commandId", commandID, "error", err.Error())
	}
}

// FreezeIntentResult 把命令意图结果冻结为 unknown（R05 对账冻结）：只改写未终态
// 的结果，幂等；同事务复核租约与代次（R08），旧代次零业务写。
//
// 终态白名单同时排除 frozen：许可失败冻结（frozen）是受控对账态，不能被 R05 改写
// 成 unknown 而退回“结果不明单向门”（冻结只由解冻出口改写）。
func (s *Store) FreezeIntentResult(ctx context.Context, siteID, taskID, intentID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET result_state=$4, state=$4
		 WHERE intent_id=$1 AND site_id=$2 AND task_id=$3
		   AND (result_state IS NULL OR result_state NOT IN ('succeeded','failed','rejected','unknown','recovered','frozen'))`,
		intentID, siteID, taskID, cmdUnknown); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// FreezePermitIntent 把命令意图置为“许可失败冻结”（result_state=frozen）。
//
// 与 FreezeIntentResult（R05 去重不可证明，冻结后不再改写）不同，frozen 是受控
// 对账态而非终态：任务保持 RUNNING，工作者按退避上限做受控复核，复核成功即解冻。
// 返回 changed=true 表示本次由未冻结迁移为冻结（调用方据此只落一条台账/告警）。
func (s *Store) FreezePermitIntent(ctx context.Context, siteID, taskID, intentID string) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return false, err
	}
	var current *string
	if err := tx.QueryRow(ctx,
		`SELECT result_state FROM rcs_core.command_intents
		 WHERE intent_id=$1 AND site_id=$2 AND task_id=$3 FOR UPDATE`,
		intentID, siteID, taskID).Scan(&current); err != nil {
		if err == store.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if current != nil && !permitFreezable(*current) {
		// 已终态（含此前冻结）：保持首次判定，不覆盖。
		return false, tx.Commit(ctx)
	}
	if current != nil && *current == cmdFrozen {
		return false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents SET result_state=$4, state=$4
		 WHERE intent_id=$1 AND site_id=$2 AND task_id=$3`,
		intentID, siteID, taskID, cmdFrozen); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// UnfreezeIntentResult 把冻结意图解冻回未决（result_state=NULL、state=committed），
// 使下一轮按正常路径（含退避重算）重新复核许可；只对 frozen 生效，返回是否改写。
func (s *Store) UnfreezeIntentResult(ctx context.Context, siteID, taskID, intentID string) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET result_state=NULL, state='committed'
		 WHERE intent_id=$1 AND site_id=$2 AND task_id=$3 AND result_state=$4`,
		intentID, siteID, taskID, cmdFrozen)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// permitFreezable 判断结果状态是否可被许可失败冻结改写（未终态）。
func permitFreezable(state string) bool {
	switch state {
	case cmdSucceeded, cmdFailed, cmdRejected, cmdUnknown, cmdRecovered:
		return false
	}
	return true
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
