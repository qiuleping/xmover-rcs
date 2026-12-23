package core

// N04 人工接管第三段（第二批）：强制恢复 `takeover.recover`。
//
// 口径来源：04机器人与设施接入.md §4.2（状态迁移）、§4.4（恢复运行第三段）、
// §4.5（残留清理范围）、§4.6（权限与审计字段）。边界：
//   - **只降第 7、8 两项**：位置一致性与载货一致性在强制路径可降级（审计记
//     `POSITION_CONSISTENCY_WAIVED`/`CARGO_CONSISTENCY_WAIVED`），第 1–6 项任一
//     失败仍返回稳定拒绝码并保持工单与任务原状，不以“现场已接管”放行；
//   - **恢复落点固定**：清车辆绑定、任务回 `READY` 由调度重选车辆，
//     不保留原车、不夹带改派（要指定车辆另走 `task.reassign`），
//     不改 `priority`/优先级档位/截止时间，`wms_state` 不变、不写 Outbox；
//   - **残留清理**：同一事务内清该任务未授出预约（含父授权段）、以该任务为
//     waiter 的等待边、无实占证据的门/电梯/滚筒/充电桩占用观测；以该任务为
//     blocker 的等待边与 `occupied`/`unknown` 实占一律保留（§4.5、P-46 ③）；
//   - **0034 枚举够用**：`SETTLED` 已在 `manual_takeovers_state_chk` 内，
//     冻结起止、解冻原因、备注、证据与残留计数全部落 `audit_log.detail`，
//     本批不新增迁移。

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 强制恢复的稳定拒绝码（§4.4 六项触发条件，供控制台与 A24/A25 断言）。
const (
	// refuseTakeoverNotAcknowledged 工单仍为 PENDING：须先现场实名确认。
	refuseTakeoverNotAcknowledged = "TAKEOVER_NOT_ACKNOWLEDGED"
	// refuseForcedRecoveryNotApplicable 常规协助接管不走强制恢复。
	refuseForcedRecoveryNotApplicable = "FORCED_RECOVERY_NOT_APPLICABLE"
	// refuseForceNoteRequired 强制恢复备注必填（去空白后 ≥ 8 字符）。
	refuseForceNoteRequired = "FORCE_NOTE_REQUIRED"
	// refuseForcedRecoveryDisabled 站点关闭了强制恢复开关。
	refuseForcedRecoveryDisabled = "FORCED_RECOVERY_DISABLED"
	// refuseFreezeInflightPending 任务仍有在途未决命令，须等其自然结束。
	refuseFreezeInflightPending = "FREEZE_INFLIGHT_PENDING"
)

// forceNoteMinRunes 是强制恢复备注的最小长度（§4.4 第 3 条，去空白后计字符）。
const forceNoteMinRunes = 8

// 强制恢复降级项（§4.4 校验表第 7、8 行，写入审计 degradedChecks）。
const (
	degradedCheckPosition = "POSITION_CONSISTENCY_WAIVED"
	degradedCheckCargo    = "CARGO_CONSISTENCY_WAIVED"
)

// TakeoverRecoverInput 是强制恢复入参（控制台写入口透传，核心不做令牌判定）。
type TakeoverRecoverInput struct {
	SiteID              string
	TakeoverID          string
	PrincipalID         string
	RequestID           string
	OperationID         string
	ForceNote           string
	EvidenceRefs        []string
	ConfirmationToken   string
	ExpectedTaskVersion *uint64
}

// RecoverTakeover 执行强制恢复：校验六项触发条件与八项恢复校验，成功后在同一
// 事务内把工单置 `SETTLED`、清残留与车辆绑定、任务回 `READY` 并落审计。
//
// 幂等：同 (站点, takeover.recover, operationId) 重放返回既有工单视图，不重复写。
func (s *Store) RecoverTakeover(ctx context.Context,
	in TakeoverRecoverInput) (*rcsv1.TakeoverView, error) {
	if in.OperationID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if in.TakeoverID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 takeoverId")
	}
	if !s.controlEnabled() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 站点未启用在途控制（RCS_D23_CONTROL_MODE），接管工单不可用", refuseTakeoverDisabled)
	}
	if !s.ForcedRecoveryEnabled() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 站点已关闭强制恢复（RCS_N04_FORCED_RECOVERY）", refuseForcedRecoveryDisabled)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.recheckEpochTx(ctx, tx, in.SiteID); err != nil {
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, in.SiteID); err != nil {
		return nil, err
	}
	// 幂等重放：同 operationId 已收尾时返回既有工单，不重复清理与审计。
	if takeoverID, found, err := lookupConsoleOperationTx(ctx, tx, in.SiteID,
		consoleActionTakeoverRecover, in.OperationID); err != nil {
		return nil, err
	} else if found && takeoverID == in.TakeoverID {
		return loadTakeoverViewTx(ctx, tx, in.SiteID, takeoverID)
	} else if found {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 操作号 %s 已绑定工单 %s", refuseTakeoverStateConflict, in.OperationID, takeoverID)
	}
	if err := s.requireTaskActionGrant(ctx, in.SiteID, in.PrincipalID,
		consoleActionTakeoverRecover); err != nil {
		return nil, err
	}
	// 触发条件 1：工单必须为 FORCED 且已现场确认（§4.4 第 1 条）。
	var (
		taskID, kind, state, workNode, workCargo string
		createdAt, dbNow                         time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT task_id, kind, state, created_at, now(),
		        COALESCE(position_node,''), COALESCE(cargo_id,'')
		   FROM rcs_core.manual_takeovers
		  WHERE site_id=$1 AND takeover_id=$2 FOR UPDATE`, in.SiteID, in.TakeoverID).
		Scan(&taskID, &kind, &state, &createdAt, &dbNow, &workNode, &workCargo)
	if err == store.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "%s: 接管工单 %s 不存在",
			refuseTakeoverNotFound, in.TakeoverID)
	}
	if err != nil {
		return nil, err
	}
	if kind != takeoverKindForced {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 工单形态为 %s，强制恢复只适用于 FORCED 工单（需作废后重开强制接管）",
			refuseForcedRecoveryNotApplicable, kind)
	}
	switch state {
	case takeoverStatePending:
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 工单仍为 PENDING，须先完成现场实名确认", refuseTakeoverNotAcknowledged)
	case takeoverStateAcknowledged:
	default:
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 工单当前状态 %s，只有 ACKNOWLEDGED 可强制恢复", refuseTakeoverStateConflict, state)
	}
	r, err := lockControlTask(ctx, tx, in.SiteID, taskID)
	if err != nil {
		return nil, err
	}
	before := rcsv1.TaskState(r.state)
	if terminalState(before) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 终态任务不可强制恢复", refuseStateConflict)
	}
	if before == rcsv1.TaskState_TASK_RECONCILING {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 对账中的任务不可强制恢复", refuseInReconciliation)
	}
	if before == rcsv1.TaskState_TASK_CANCELING {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 取消处理中的任务不可强制恢复", refuseStateConflict)
	}
	// 触发条件 2：双人确认令牌（动作 takeover.recover + 目标 TASK:taskId，10 分钟一次性）。
	dual, err := s.requireDualConfirmTx(ctx, tx, in.SiteID, consoleActionTakeoverRecover,
		takeoverTargetTask, taskID, in.PrincipalID, in.ConfirmationToken)
	if err != nil {
		return nil, err
	}
	// 触发条件 3：备注必填（去空白后不少于 8 个字符）。
	forceNote := strings.TrimSpace(in.ForceNote)
	if len([]rune(forceNote)) < forceNoteMinRunes {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 强制恢复必须填写不少于 %d 个字符的现场理由",
			refuseForceNoteRequired, forceNoteMinRunes)
	}
	f, err := s.loadControlFacts(ctx, tx, in.SiteID, r)
	if err != nil {
		return nil, err
	}
	// 触发条件 5：无在途未决命令（命令意图 + 发送尝试两个来源），等其自然结束。
	if f.inFlight {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 任务仍有在途命令，须等其自然结束后再恢复", refuseFreezeInflightPending)
	}
	var pendingCommand string
	err = tx.QueryRow(ctx,
		`SELECT command_id FROM rcs_core.send_attempts
		  WHERE site_id=$1 AND task_id=$2
		    AND disposition IN ('committed','attempted','unknown')
		  ORDER BY sent_at DESC LIMIT 1`, in.SiteID, taskID).Scan(&pendingCommand)
	switch err {
	case nil:
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 发送尝试 %s 结果未定性，须等其自然结束后再恢复",
			refuseFreezeInflightPending, pendingCommand)
	case store.ErrNoRows:
	default:
		return nil, err
	}
	// 校验 1–6：任一失败保持工单与任务原状（§4.4 强制恢复边界）。
	if err := s.verifyRecoverChecksTx(ctx, tx, in.SiteID, r, f, in.ExpectedTaskVersion); err != nil {
		return nil, err
	}
	// 校验 7、8：强制路径可降级，失败记入 degradedChecks 而不拒绝。
	degraded := make([]string, 0, 2)
	positionOK, err := s.positionConsistentTx(ctx, tx, in.SiteID, workNode, f)
	if err != nil {
		return nil, err
	}
	if !positionOK {
		degraded = append(degraded, degradedCheckPosition)
	}
	if !cargoConsistentWithWorkOrder(workCargo, r, f) {
		degraded = append(degraded, degradedCheckCargo)
	}
	// 残留清理（§4.5）：先快照资源集合，再按“无物理证据可清、有实占保留”处理。
	residue, err := s.clearRecoverResidueTx(ctx, tx, in.SiteID, taskID)
	if err != nil {
		return nil, err
	}
	// 清车辆绑定：恢复后回 READY 由调度重选车辆，禁止“恢复回原车”。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=NULL, updated_at=now()
		  WHERE site_id=$1 AND assigned_task_id=$2`, in.SiteID, taskID); err != nil {
		return nil, err
	}
	// 任务回 READY：保留优先级/档位/截止时间与 wms_state，不写 Outbox（§4.4 落点）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		    SET state=$1, task_version=task_version+1, pending_control='',
		        resume_disposition='REDISPATCH', updated_at=now()
		  WHERE task_id=$2 AND site_id=$3`,
		int32(rcsv1.TaskState_TASK_READY), taskID, in.SiteID); err != nil {
		return nil, err
	}
	// 工单收尾：SETTLED 只由恢复动作写入（§4.2）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.manual_takeovers SET state=$3, updated_at=now()
		  WHERE site_id=$1 AND takeover_id=$2 AND state=$4`,
		in.SiteID, in.TakeoverID, takeoverStateSettled, takeoverStateAcknowledged); err != nil {
		return nil, err
	}
	opView := &rcsv1.OperationView{
		OperationId: in.OperationID, TaskId: taskID, State: rcsv1.OperationView_SUCCEEDED,
		Task: &rcsv1.TaskView{
			TaskId: taskID, ExternalTaskId: r.externalID,
			TaskVersion: uint64(r.version + 1),
			State:       rcsv1.TaskState_TASK_READY, UpdatedAt: timestamppb.Now(),
		},
		Reason: &rcsv1.Issue{Message: "强制恢复完成：工单已收尾，任务回待调度（已清车辆绑定）"},
	}
	// 解冻时点按“任一先到”：恢复先到记 SETTLED，超时先到记 TIMEOUT（与确认段同口径）。
	freezeUntil := createdAt.Add(s.FreezeTimeout())
	freezeReason, freezeTo := freezeEndReasonSettled, dbNow
	if !dbNow.Before(freezeUntil) {
		freezeReason, freezeTo = freezeEndReasonTimeout, freezeUntil
	}
	evidence := in.EvidenceRefs
	if evidence == nil {
		evidence = []string{}
	}
	detail := takeoverAuditDetail{
		Action: consoleActionTakeoverRecover, ObjectType: auditObjectTypeTakeover,
		TakeoverID: in.TakeoverID, TaskID: taskID, Kind: takeoverKindForced, Forced: true,
		StateBefore: takeoverStateAcknowledged, StateAfter: takeoverStateSettled,
		TaskStateBefore: taskStateName(int32(before)),
		TaskStateAfter:  taskStateName(int32(rcsv1.TaskState_TASK_READY)),
		DegradedChecks:  degraded, ForceNote: forceNote, EvidenceRefs: evidence,
		DualConfirmIssuer:    &dual.Issuer,
		DualConfirmIssuedAt:  &dual.IssuedAt,
		DualConfirmExpiresAt: &dual.ExpiresAt,
		DualConfirmAttempts:  intPtr(dual.Attempts),
		FreezeFrom:           &createdAt,
		FreezeTo:             &freezeTo,
		FreezeEndReason:      &freezeReason,
		ClearedResidue:       &residue,
		At:                   time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeTakeoverLedgersTx(ctx, tx, in.SiteID, in.PrincipalID, in.RequestID,
		consoleActionTakeoverRecover, in.OperationID, in.TakeoverID, controlActionTakeoverRecover,
		opView, detail); err != nil {
		return nil, err
	}
	view, err := loadTakeoverViewTx(ctx, tx, in.SiteID, in.TakeoverID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.logger().Info("takeover recovered", "siteId", in.SiteID, "taskId", taskID,
		"takeoverId", in.TakeoverID, "degradedChecks", degraded,
		"clearedResidue", residue)
	return view, nil
}

// verifyRecoverChecksTx 执行 §4.4 校验表第 1–6 项（强制路径不得降级）。
//
// 第 3 项只校验“预约未过期”而不比较暂停快照的授权版本：强制恢复固定回 READY
// 重新授权，原授权版本变化不是阻塞条件（授权版本仅用于原地恢复的失效判定）。
func (s *Store) verifyRecoverChecksTx(ctx context.Context, tx store.Tx, siteID string,
	r controlTaskRow, f controlFacts, expected *uint64) error {
	// 1. 任务版本与 expectedTaskVersion 一致。
	if expected != nil && uint64(r.version) != *expected {
		return status.Errorf(codes.FailedPrecondition,
			"%s: 任务版本已推进（当前 %d，期望 %d）", refuseTaskVersionConflict, r.version, *expected)
	}
	// 2. 车辆绑定仍属本任务、车辆控制版本未变（暂停快照存在时比较）。
	if r.pauseCtlVer != nil {
		if !f.hasVehicle {
			return status.Errorf(codes.FailedPrecondition,
				"%s: 任务已不再绑定原车辆，请走改派", refuseVehicleRebound)
		}
		if f.controlVersion != *r.pauseCtlVer {
			return status.Errorf(codes.FailedPrecondition,
				"%s: 车辆控制版本已变化（暂停时 %d，当前 %d）",
				refuseVehicleRebound, *r.pauseCtlVer, f.controlVersion)
		}
	}
	// 3. 授权有效：无超窗且无实占证据的非持货预约。
	var expired int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_reservations
		  WHERE site_id=$1 AND task_id=$2 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		    AND window_end < now() AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL`,
		siteID, r.taskID).Scan(&expired); err != nil {
		return err
	}
	if expired > 0 {
		return status.Errorf(codes.FailedPrecondition,
			"%s: %d 条资源预约已超窗，需重新授权后恢复", refuseAuthorizationExpired, expired)
	}
	// 4. 站点生产态 ACTIVE + 当前代次 + 生产租约（代次与租约已在事务前置复核）。
	if err := siteActiveTx(ctx, tx, siteID); err != nil {
		return err
	}
	// 5. 在途绑定的地图/流程版本未变。
	currentActivation, err := s.repo.CurrentActivation(ctx, tx, siteID)
	if err != nil {
		return err
	}
	if p := derefOrEmpty(r.pauseActivation); p != "" && currentActivation != p {
		return status.Errorf(codes.FailedPrecondition,
			"%s: 激活版本已变化（暂停时 %s，当前 %s），走 D09 在途兼容流程",
			refuseBindingChanged, p, currentActivation)
	}
	if p := derefOrEmpty(r.pauseWorkflow); p != "" {
		var rev string
		err := tx.QueryRow(ctx,
			`SELECT workflow_revision FROM rcs_core.workflow_checkpoints WHERE task_id=$1`,
			r.taskID).Scan(&rev)
		if err != nil && err != store.ErrNoRows {
			return err
		}
		if err == nil && rev != "" && rev != p {
			return status.Errorf(codes.FailedPrecondition,
				"%s: 流程版本已变化（暂停时 %s，当前 %s）", refuseBindingChanged, p, rev)
		}
	}
	// 6. 目标段资源未处于他人 OCCUPIED/UNKNOWN/FROZEN。
	var protected int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_authorizations ra
		  WHERE ra.site_id=$1 AND ra.state IN ('OCCUPIED','UNKNOWN','FROZEN')
		    AND ra.physical_resource_id IN (
		      SELECT rr.physical_resource_id FROM rcs_core.resource_reservations rr
		      WHERE rr.site_id=$1 AND rr.task_id=$2
		        AND rr.state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN'))
		    AND (ra.reserved_by IS NULL OR ra.reserved_by <> $2)`,
		siteID, r.taskID).Scan(&protected); err != nil {
		return err
	}
	if protected > 0 {
		return status.Errorf(codes.FailedPrecondition,
			"%s: %d 项目标资源处于他人实占/未知保护，需先对账", refuseResourceProtected, protected)
	}
	return nil
}

// positionConsistentTx 判断工单位置快照与当前可信位姿是否“同节点或同段”
// （§4.4 第 7 项）。证据缺失（无工单节点、无新鲜位姿）按不一致处理，由强制
// 路径降级并留痕，避免把“无法核对”当成“已核对”。
func (s *Store) positionConsistentTx(ctx context.Context, tx store.Tx, siteID,
	workNode string, f controlFacts) (bool, error) {
	if workNode == "" || f.positionNode == "" || !f.positionFresh {
		return false, nil
	}
	if workNode == f.positionNode {
		return true, nil
	}
	var sameSegment bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM rcs_core.scheduling_graph
		    WHERE site_id=$1
		      AND ((start_node=$2 AND end_node=$3) OR (start_node=$3 AND end_node=$2)))`,
		siteID, workNode, f.positionNode).Scan(&sameSegment); err != nil {
		return false, err
	}
	return sameSegment, nil
}

// cargoConsistentWithWorkOrder 判断工单货物标识与当前载荷标记是否一致（第 8 项）。
// 工单无 cargo_id 时以“现场无货”为一致；有 cargo_id 时要求任务货物标识相同或
// 现场载荷标记/货物传感器仍指示在车。
func cargoConsistentWithWorkOrder(workCargo string, r controlTaskRow, f controlFacts) bool {
	current := derefOrEmpty(r.cargoID)
	if workCargo == "" {
		return current == "" && !f.cargoOnBoard && !f.holdCargo
	}
	if current == workCargo {
		return true
	}
	return f.cargoOnBoard || f.holdCargo
}

// clearRecoverResidueTx 按 §4.5 清理无物理证据残留，返回各类清理计数。
//
// 清理口径：
//   - `resource_reservations`：该任务 RESERVED 且从未进入（entered_at 空）、
//     非持货/非交接的预约；`ENTER_GRANTED`/`OCCUPIED`/`UNKNOWN` 保持保护；
//   - `resource_authorizations`：上一步释放资源对应的父授权段交给既有
//     cleanupAuthAfterRelease 收敛（已实占的转 OCCUPIED/UNKNOWN，不判空闲）；
//   - `wait_edges`：只删以该任务为 waiter 的边，blocker 边保留（否则死锁检测丢边）；
//   - `device_occupancy`：该任务预约过的资源上，删除非实占的过期观测（`clear`）；
//     表本身不带任务维度，故按资源集合收敛，`occupied`/`unknown` 一律保留；
//   - 审计、命令意图、发送尝试、回执与交接记录不删（历史证据）。
func (s *Store) clearRecoverResidueTx(ctx context.Context, tx store.Tx, siteID,
	taskID string) (clearedResidueSum, error) {
	var sum clearedResidueSum
	// 资源集合先快照：释放预约后仍要用它清理占用观测与父授权。
	resRows, err := tx.Query(ctx,
		`SELECT DISTINCT physical_resource_id FROM rcs_core.resource_reservations
		  WHERE site_id=$1 AND task_id=$2`, siteID, taskID)
	if err != nil {
		return sum, err
	}
	resourceIDs := make([]string, 0, 8)
	for resRows.Next() {
		var id string
		if err := resRows.Scan(&id); err != nil {
			resRows.Close()
			return sum, err
		}
		resourceIDs = append(resourceIDs, id)
	}
	if err := resRows.Err(); err != nil {
		resRows.Close()
		return sum, err
	}
	resRows.Close()
	// 未下发意图置拒绝：恢复后不再产生新的物理动作（与取消/改派同口径）。
	if err := rejectUndispatchedIntentsTx(ctx, tx, siteID, taskID); err != nil {
		return sum, err
	}
	// 预约：只清“从未授出/未进入且非持货”的 RESERVED 行。
	relRows, err := tx.Query(ctx,
		`UPDATE rcs_core.resource_reservations
		    SET state='RELEASED', released_at=now(), updated_at=now(),
		        released_by_evidence='takeover-recover'
		  WHERE site_id=$1 AND task_id=$2 AND state='RESERVED' AND entered_at IS NULL
		    AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL
		  RETURNING physical_resource_id`, siteID, taskID)
	if err != nil {
		return sum, err
	}
	released := make(map[string]bool)
	for relRows.Next() {
		var id string
		if err := relRows.Scan(&id); err != nil {
			relRows.Close()
			return sum, err
		}
		released[id] = true
		sum.Reservations++
	}
	if err := relRows.Err(); err != nil {
		relRows.Close()
		return sum, err
	}
	relRows.Close()
	if len(released) > 0 {
		// 父授权段：交给既有收敛逻辑（实占证据存在时转 OCCUPIED/UNKNOWN）。
		if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, released); err != nil {
			return sum, err
		}
		var authCount int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_authorizations
			  WHERE site_id=$1 AND physical_resource_id = ANY($2)`,
			siteID, keysOf(released)).Scan(&authCount); err != nil {
			return sum, err
		}
		sum.Authorizations = authCount
	}
	// 等待边：只清 waiter 边，blocker 边保留到实际释放。
	waitTag, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges WHERE site_id=$1 AND waiter_task_id=$2`,
		siteID, taskID)
	if err != nil {
		return sum, err
	}
	sum.WaitEdges = int(waitTag.RowsAffected())
	// 占用观测：按资源集合删除非实占的过期观测（clear），实占/未知保留保护。
	if len(resourceIDs) > 0 {
		occTag, err := tx.Exec(ctx,
			`DELETE FROM rcs_core.device_occupancy
			  WHERE site_id=$1 AND physical_resource_id = ANY($2)
			    AND occupancy NOT IN ('occupied','unknown')`, siteID, resourceIDs)
		if err != nil {
			return sum, err
		}
		sum.Occupancy = int(occTag.RowsAffected())
	}
	return sum, nil
}

// keysOf 返回集合键（用于 ANY($n) 参数）。
func keysOf(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	return out
}
