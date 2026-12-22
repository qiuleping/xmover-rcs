package core

// 多跳续段授权（D+A，23Q0 §10）：任务到达段末后为下一段申请授权，每段独立
// 订单键；续段授权复用首段提交事务的容量/版本/栅栏校验，避免工作者绕过调度
// 直接占用资源，也避免把整条路线一次性解锁。
//
// 语义边界：
//   - 一次只授予一段（一个调度图边对应的物理资源），段成功不释放下一段；
//   - 授权申请失败返回错误，调用方保持 RUNNING、限频告警、不重发；
//   - 续段意图（同一 WMS 步骤的下一段命令）单独一条 command_intents 记录，
//     因此命令 ID 与订单键都是新的，适配器不需要处理“同命令换订单”。

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// ContinuationGrantInput 是续段授权申请输入（单段单资源）。
type ContinuationGrantInput struct {
	SiteID       string
	TaskID       string
	VehicleID    string
	EdgeID       string
	ResourceID   string
	WaitPointID  string
	WaitCapacity int32
	CapacityUnit int32
	TTL          time.Duration
}

// CommitContinuationSegment 为任务申请下一段的资源授权，返回新的授权版本。
//
// 事务内依次执行：生产租约与站点代次栅栏 → 任务行（状态/车辆绑定）→ 资源父行
// （锁序稳定）→ 幂等复核（本任务已有活跃预约直接复用）→ 容量与保护状态复核 →
// 写 RESERVED 预约并推进父行授权版本。
func (s *Store) CommitContinuationSegment(ctx context.Context,
	in *ContinuationGrantInput) (uint64, error) {
	if in == nil || in.TaskID == "" || in.VehicleID == "" || in.ResourceID == "" {
		return 0, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 续段授权缺少任务、车辆或资源")
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	capacityUnit := in.CapacityUnit
	if capacityUnit <= 0 {
		capacityUnit = 1
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// R08：关键写入先复核租约与代次，旧主/旧代次零业务写。
	if err := s.commitFenceTx(ctx, tx, in.SiteID, commitOpDispatch); err != nil {
		return 0, err
	}

	// 任务必须仍在执行态，且车辆唯一分配仍属于本任务。
	var taskState int32
	if err := tx.QueryRow(ctx,
		`SELECT state FROM rcs_core.tasks
		 WHERE task_id=$1 AND site_id=$2 AND archived_at IS NULL FOR UPDATE`,
		in.TaskID, in.SiteID).Scan(&taskState); err == store.ErrNoRows {
		return 0, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	} else if err != nil {
		return 0, err
	}
	switch rcsv1.TaskState(taskState) {
	case rcsv1.TaskState_TASK_ASSIGNED, rcsv1.TaskState_TASK_RUNNING:
	default:
		return 0, status.Errorf(codes.FailedPrecondition,
			"TASK_NOT_ACTIVE: 任务 %s 状态 %d 不接受续段授权", in.TaskID, taskState)
	}
	var curDomain string
	var assigned *string
	if err := tx.QueryRow(ctx,
		`SELECT current_domain_id, assigned_task_id FROM rcs_core.vehicles
		 WHERE vehicle_id=$1 AND site_id=$2 FOR UPDATE`,
		in.VehicleID, in.SiteID).Scan(&curDomain, &assigned); err == store.ErrNoRows {
		return 0, status.Error(codes.NotFound, "VEHICLE_NOT_FOUND")
	} else if err != nil {
		return 0, err
	}
	if assigned == nil || *assigned != in.TaskID {
		return 0, status.Errorf(codes.FailedPrecondition,
			"VEHICLE_NOT_ASSIGNED: 车辆 %s 未绑定任务 %s", in.VehicleID, in.TaskID)
	}

	// 交接冻结（03 §4，与首段 commit.go 同口径）：TRANSFERRING/RECONCILING/ABORTED
	// 期间车辆双方的新动作都被冻结，续段授权不得放行，否则可绕过交接冻结占资源。
	var hoState string
	herr := tx.QueryRow(ctx,
		`SELECT state FROM rcs_core.cross_domain_handoffs
		 WHERE vehicle_id=$1 AND site_id=$2 AND state IN ('TRANSFERRING','RECONCILING','ABORTED')
		 LIMIT 1`, in.VehicleID, in.SiteID).Scan(&hoState)
	if herr == nil {
		return 0, status.Errorf(codes.FailedPrecondition,
			"VEHICLE_IN_TRANSFER: 车辆交接 %s 冻结双方新动作", hoState)
	}
	if herr != store.ErrNoRows {
		return 0, herr
	}

	// 幂等：本任务本车已有“未过期”的活跃预约时直接复用其授权版本（重试不重复占容量）。
	// 过期预约（window_end <= now()）不得复用，必须走重新申请；车辆维度必须一致，
	// 避免把同任务换车后的旧预约当成当前授权。
	var reusedVer int64
	err = tx.QueryRow(ctx,
		`SELECT authorization_version FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id=$3 AND vehicle_id=$4
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND window_end > now()
		 ORDER BY created_at DESC LIMIT 1`,
		in.SiteID, in.TaskID, in.ResourceID, in.VehicleID).Scan(&reusedVer)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return uint64(reusedVer), nil
	}
	if err != store.ErrNoRows {
		return 0, err
	}

	// 资源父行：保护状态与容量复核（与首段提交同一口径）。
	var authState string
	var authVer, capacity int64
	var conflictGroup *string
	if err := tx.QueryRow(ctx,
		`SELECT state, authorization_version, capacity_unit, conflict_group_id
		 FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
		in.SiteID, in.ResourceID).Scan(&authState, &authVer, &capacity, &conflictGroup); err == store.ErrNoRows {
		// 资源未登记：无法确认容量与归属，拒绝续段（不得凭空放行）。
		return 0, status.Errorf(codes.FailedPrecondition,
			"RESOURCE_NOT_REGISTERED: 资源 %s 未登记授权父行", in.ResourceID)
	} else if err != nil {
		return 0, err
	}
	if authState == "OCCUPIED" || authState == "UNKNOWN" || authState == "FROZEN" {
		return 0, status.Errorf(codes.FailedPrecondition,
			"RESOURCE_PROTECTED: 资源 %s 处于 %s 保护", in.ResourceID, authState)
	}
	used, err := s.repo.ActiveResourceCapacity(ctx, tx, in.SiteID, in.ResourceID)
	if err != nil {
		return 0, err
	}
	if used+int64(capacityUnit) > capacity {
		return 0, status.Errorf(codes.FailedPrecondition,
			"CAPACITY_CONFLICT: 资源 %s 容量不足（%d/%d）",
			in.ResourceID, used+int64(capacityUnit), capacity)
	}
	cg := "cg:" + in.ResourceID
	if conflictGroup != nil && *conflictGroup != "" {
		cg = *conflictGroup
	}
	// 等待点容量复核（与首段放行同口径）：段末必须有可用等待位。
	if in.WaitPointID != "" && in.WaitCapacity > 0 {
		wpUsed, werr := s.repo.ActiveWaitPointCapacity(ctx, tx, in.SiteID, in.WaitPointID)
		if werr != nil {
			return 0, werr
		}
		if wpUsed+int64(capacityUnit) > int64(in.WaitCapacity) {
			return 0, status.Errorf(codes.FailedPrecondition,
				"CAPACITY_CONFLICT: 段末等待点 %s 已满", in.WaitPointID)
		}
	}
	now := time.Now().UTC()
	newVer := uint64(authVer) + 1
	// 等待点必须落库：否则 ActiveWaitPointCapacity 统计不到本预约，等待点容量等于没管。
	var waitPoint *string
	if in.WaitPointID != "" {
		waitPoint = &in.WaitPointID
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
		  state, authorization_version)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'RESERVED',$12)`,
		newID(), in.SiteID, curDomain, in.ResourceID, cg, in.TaskID, in.VehicleID,
		capacityUnit, now, now.Add(ttl), waitPoint, int64(newVer)); err != nil {
		return 0, err
	}
	newState := strongestState(authState, "RESERVED")
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.resource_authorizations
		 SET authorization_version=$3, state=$4, reserved_by=$5, updated_at=now()
		 WHERE site_id=$1 AND physical_resource_id=$2`,
		in.SiteID, in.ResourceID, int64(newVer), newState, in.TaskID); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newVer, nil
}

// CreateContinuationIntent 为同一 WMS 步骤创建下一段的命令意图（D+A）。
//
// 段末证据确认后调用：迭代号取该步骤当前最大值 +1，命令意图与工作流步骤同事务
// 落库，保证“同一动作只执行一次”的幂等口径不变；重复调用返回既有意图，不新增。
func (s *Store) CreateContinuationIntent(ctx context.Context, siteID, taskID string,
	base *workerIntent) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return "", err
	}
	intentID, err := createContinuationIntentTx(ctx, tx, siteID, taskID, base)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return intentID, nil
}

// createContinuationIntentTx 在给定事务内创建续段意图（幂等：同步骤未下发的续段
// 意图直接复用），供单独调用与“段末推进”原子事务共用。
func createContinuationIntentTx(ctx context.Context, tx store.Tx, siteID, taskID string,
	base *workerIntent) (string, error) {
	if base == nil || base.stepKey == "" || base.actionType == "" {
		return "", status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 续段意图缺少步骤或动作类型")
	}
	var taskState int32
	if err := tx.QueryRow(ctx,
		`SELECT state FROM rcs_core.tasks
		 WHERE task_id=$1 AND site_id=$2 AND archived_at IS NULL FOR UPDATE`,
		taskID, siteID).Scan(&taskState); err == store.ErrNoRows {
		return "", status.Error(codes.NotFound, "TASK_NOT_FOUND")
	} else if err != nil {
		return "", err
	}
	if rcsv1.TaskState(taskState) != rcsv1.TaskState_TASK_RUNNING {
		return "", status.Errorf(codes.FailedPrecondition,
			"TASK_NOT_ACTIVE: 任务 %s 状态 %d 不接受续段意图", taskID, taskState)
	}
	// D23 分段中止：取消处理中或段边界暂停排队中一律不再创建后续段意图
	// （取消只截断未来，已授出/实占保持保护；暂停期间不下发新动作）。
	var pending, cancelScope string
	if err := tx.QueryRow(ctx,
		`SELECT pending_control, cancel_scope FROM rcs_core.tasks
		 WHERE task_id=$1 AND site_id=$2`, taskID, siteID).Scan(&pending, &cancelScope); err != nil {
		return "", err
	}
	if pending == pendingControlPause || cancelScope != "" {
		return "", status.Errorf(codes.FailedPrecondition,
			"TASK_CONTROL_PENDING: 任务 %s 处于取消/暂停控制中，不再创建续段意图", taskID)
	}
	// 幂等：本步骤最后一条意图尚未下发（command_id 为空）且为续段意图时复用。
	var existingID string
	var existingIter int64
	var existingCmd *string
	err := tx.QueryRow(ctx,
		`SELECT intent_id, iteration, command_id FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key=$2
		 ORDER BY iteration DESC LIMIT 1`,
		taskID, base.stepKey).Scan(&existingID, &existingIter, &existingCmd)
	if err == nil && existingCmd == nil && int64(base.iteration) < existingIter {
		return existingID, nil
	}
	if err != nil && err != store.ErrNoRows {
		return "", err
	}
	intentID := newID()
	iteration := existingIter + 1
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, state, committed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,'committed',now())`,
		intentID, siteID, taskID, base.stepKey, iteration, base.actionType,
		base.targetRes, string(base.parameters)); err != nil {
		return "", err
	}
	// 工作流步骤快照沿用同步骤上一条记录，保持“同步骤同意图”的可核对性。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.workflow_steps (task_id, step_key, iteration, intent)
		 SELECT task_id, step_key, $3, intent FROM rcs_core.workflow_steps
		 WHERE task_id=$1 AND step_key=$2 ORDER BY iteration DESC LIMIT 1`,
		taskID, base.stepKey, iteration); err != nil {
		return "", err
	}
	return intentID, nil
}

// AdvanceOrderSegment 在单个事务内完成段末推进（D+A）：先确认本段并创建续段意图，
// 最后才把旧命令置成功。
//
// 原子性（R08/D+A）：任何一步失败都整体回滚，不会留下“旧命令已成功、续段未建”
// 的中间态导致业务动作被跳过；重复调用幂等（段确认与续段意图都按原型判重）。
func (s *Store) AdvanceOrderSegment(ctx context.Context, siteID, deviceID, taskID string,
	base *workerIntent) (bool, error) {
	if base == nil || base.commandID == "" {
		return false, nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return false, err
	}
	// 必须用“已下发命令”的订单键（发送尝试登记），不能用本轮新编译的续段键。
	orderKey, err := latestAttemptOrderKeyTx(ctx, tx, siteID, deviceID, base.commandID)
	if err != nil || orderKey == "" {
		return false, err
	}
	partial, err := orderAuthorizationPartialTx(ctx, tx, siteID, orderKey)
	if err != nil || !partial {
		return false, err
	}
	// 段末证据：只有发送尝试已判“已执行”才推进，避免把未下发/未执行当完成。
	disposition, err := latestAttemptDispositionTx(ctx, tx, siteID, deviceID, base.commandID)
	if err != nil {
		return false, err
	}
	if trimDisposition(disposition) != attemptSucceeded {
		return false, nil
	}
	if err := confirmOrderSegmentTx(ctx, tx, siteID, orderKey); err != nil {
		return false, err
	}
	nextIntentID, err := createContinuationIntentTx(ctx, tx, siteID, taskID, base)
	if err != nil {
		return false, err
	}
	// 最后置旧命令成功：顺序保证续段已落库后本段才收敛。
	if err := setIntentResultTx(ctx, tx, siteID, taskID, base.intentID, cmdSucceeded); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.logger().Info("order segment confirmed; continuation planned",
		"siteId", siteID, "taskId", taskID, "orderKey", orderKey,
		"nextIntentId", nextIntentID, "stepKey", base.stepKey)
	return true, nil
}

// RecoverStalledSegment 处理“段末停摆”：车辆已到段末但适配器长期无终态证据时，
// 确认本段（以可信位置到达为证据）并在同一事务创建续段意图，使下一段以新订单键、
// 新命令重派；旧意图置 recovered（位置已到、终态未知，不记成成功），重复调用幂等。
//
// 与 AdvanceOrderSegment 的差异：不要求发送尝试 disposition=succeeded（正是缺失
// 终态证据才需要恢复）；仍校验段行确为 partial 段，末段不得走该路径，避免重复
// 执行目标站点的物理动作。
func (s *Store) RecoverStalledSegment(ctx context.Context, siteID, deviceID, taskID string,
	base *workerIntent) (bool, error) {
	if base == nil || base.commandID == "" {
		return false, nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return false, err
	}
	orderKey, err := latestAttemptOrderKeyTx(ctx, tx, siteID, deviceID, base.commandID)
	if err != nil || orderKey == "" {
		return false, err
	}
	partial, err := orderAuthorizationPartialTx(ctx, tx, siteID, orderKey)
	if err != nil || !partial {
		return false, err
	}
	// 幂等：本段已确认说明停摆恢复已完成，不再重复创建续段意图。
	var state string
	if err := tx.QueryRow(ctx,
		`SELECT segment_state FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2 FOR UPDATE`, siteID, orderKey).
		Scan(&state); err != nil {
		return false, err
	}
	if state == "confirmed" {
		return false, nil
	}
	if err := confirmOrderSegmentTx(ctx, tx, siteID, orderKey); err != nil {
		return false, err
	}
	nextIntentID, err := createContinuationIntentTx(ctx, tx, siteID, taskID, base)
	if err != nil {
		return false, err
	}
	if err := setIntentResultTx(ctx, tx, siteID, taskID, base.intentID, cmdRecovered); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.logger().Info("stalled segment recovered; continuation planned",
		"siteId", siteID, "taskId", taskID, "orderKey", orderKey, "nextIntentId", nextIntentID)
	return true, nil
}
