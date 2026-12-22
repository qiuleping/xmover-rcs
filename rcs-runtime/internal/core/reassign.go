package core

// 腿级改派（D23 §4，P-48）。
//
// 粒度定案：一个腿任务换一次车；形态是“释放当前车 → 任务回 READY → 调度重选”，
// **不做单任务内换车**（25 §8-6 的“1 任务 1 车”不变量；VDA 订单不可跨车转移）。
//
// 允许/禁止（§4.2）：
//   - ASSIGNED 且未发令、PAUSED 无未决动作、RUNNING 且已到段边界 → 允许；
//   - 有在途动作 → REASSIGN_REQUIRES_BOUNDARY；
//   - 交接中 → REASSIGN_IN_TRANSFER；CANCELING/RECONCILING → TASK_IN_RECONCILIATION；
//   - 已在货 → 默认禁止 REASSIGN_WITH_CARGO_FORBIDDEN；站点开关打开时只允许
//     “落货后改派”（先落货再改派两步），且需双人确认。
//
// 原子性（§4.3）：单事务、固定锁序（任务 → 车辆 → 资源），任一条件不满足零写；
// 释放未授出预约与清车辆绑定不可拆开提交。
//
// 对外口径（§5.4-3）：改派不改变 wms_state、不写 Outbox 事件——改派不回传 WMS。

import (
	"context"
	"encoding/json"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// controlActionReassign 是改派在 operations 台账中的动作值。
// proto 的 ControlTaskRequest.Action 本步不扩展（改派入口在核心存储层，
// 控制台路由与动作码在 D24 后一半接入），因此台账用一个不与既有枚举冲突的值。
const controlActionReassign = 6

// ReassignTask 执行腿级改派：释放当前车 → 任务回 READY，等调度重选车辆。
//
// 幂等：同 operationId 返回既有结果；confirmationToken 仅在“已载货腿（落货后改派）”
// 时需要，由另一操作者发放并提交。
func (s *Store) ReassignTask(ctx context.Context, siteID, taskID, principalID, requestID,
	operationID, confirmationToken string) (*rcsv1.OperationView, error) {
	if operationID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if !s.controlEnabled() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 站点未启用在途控制（RCS_D23_CONTROL_MODE），腿级改派不可用", refuseReassignDisabled)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// 与其它控制写同锁序：先栅栏（租约 + 站点代次），再业务行锁。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		return nil, err
	}
	var existingReason string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(reason,'') FROM rcs_core.operations WHERE operation_id=$1`,
		operationID).Scan(&existingReason); err == nil {
		var view rcsv1.OperationView
		_ = json.Unmarshal([]byte(existingReason), &view)
		return &view, nil
	} else if err != store.ErrNoRows {
		return nil, err
	}
	// 动作码授权：单人实名（双人确认只在已载货腿时追加）。
	if err := s.requireTaskActionGrant(ctx, siteID, principalID, consoleActionTaskReassign); err != nil {
		return nil, err
	}

	r, err := lockControlTask(ctx, tx, siteID, taskID)
	if err != nil {
		return nil, err
	}
	before := rcsv1.TaskState(r.state)
	if terminalState(before) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 终态任务不可改派", refuseStateConflict)
	}
	if before == rcsv1.TaskState_TASK_CANCELING || before == rcsv1.TaskState_TASK_RECONCILING {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 取消处理中或对账中的任务不可改派", refuseInReconciliation)
	}
	f, err := s.loadControlFacts(ctx, tx, siteID, r)
	if err != nil {
		return nil, err
	}
	if !f.hasVehicle {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 任务当前没有绑定车辆，无可改派对象", refuseNoVehicleAssigned)
	}
	if f.handoffState != "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 车辆交接 %s 中不可改派", refuseReassignTransfer, f.handoffState)
	}
	// 已在货：默认禁止；开关打开时只允许“落货后改派”（先落货、再改派两步）。
	if f.holdCargo || f.cargoOnBoard || r.cargoID != nil {
		if !s.allowReassignWithCargo {
			return nil, status.Errorf(codes.FailedPrecondition,
				"%s: 已载货腿默认禁止改派（站点未开启落货后改派）", refuseReassignCargo)
		}
		if f.holdCargo || f.cargoOnBoard {
			return nil, status.Errorf(codes.FailedPrecondition,
				"%s: 货物尚未落位，请先落货再改派", refuseReassignCargoPending)
		}
		if _, err := s.requireDualConfirmTx(ctx, tx, siteID, consoleActionTaskReassign,
			"TASK", taskID, principalID, confirmationToken); err != nil {
			return nil, err
		}
	}
	// 段边界判定：有在途动作必须先暂停到边界或等到段末。
	if f.inFlight {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 存在在途动作，请先暂停到段边界或等到段末", refuseReassignBoundary)
	}
	// 释放未下发意图与从未授出的预约（已授出/实占保持保护）。
	if err := rejectUndispatchedIntentsTx(ctx, tx, siteID, taskID); err != nil {
		return nil, err
	}
	if err := s.releaseNeverEnteredTx(ctx, tx, siteID, taskID); err != nil {
		return nil, err
	}
	vehicleID := f.vehicleID
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=NULL, updated_at=now()
		 WHERE site_id=$1 AND vehicle_id=$2 AND assigned_task_id=$3`,
		siteID, vehicleID, taskID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges WHERE site_id=$1 AND waiter_task_id=$2`,
		siteID, taskID); err != nil {
		return nil, err
	}
	// 任务回 READY：改派计数与任务版本前进；wms_state 保持不变（不回传 WMS）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=task_version+1, reassign_count=reassign_count+1,
		     pending_control='', resume_disposition='', updated_at=now()
		 WHERE task_id=$2 AND site_id=$3`,
		int32(rcsv1.TaskState_TASK_READY), taskID, siteID); err != nil {
		return nil, err
	}

	opView := &rcsv1.OperationView{
		OperationId: operationID,
		TaskId:      taskID,
		State:       rcsv1.OperationView_SUCCEEDED,
		Task: &rcsv1.TaskView{
			TaskId: taskID, ExternalTaskId: r.externalID,
			TaskVersion: uint64(r.version + 1),
			State:       rcsv1.TaskState_TASK_READY, UpdatedAt: timestamppb.Now(),
		},
		Reason: &rcsv1.Issue{Message: "腿级改派完成：已释放车辆 " + vehicleID + "，任务回待调度"},
	}
	opJSON, _ := json.Marshal(opView)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.operations (operation_id, site_id, task_id, action, state, reason)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		operationID, siteID, taskID, controlActionReassign,
		opView.GetState().String(), string(opJSON)); err != nil {
		return nil, err
	}
	detail, _ := json.Marshal(map[string]any{
		"action": "task.reassign", "fromVehicle": vehicleID,
		"beforeState": before.String(), "reassignCount": r.reassignCount + 1,
		"at": time.Now().UTC().Format(time.RFC3339),
	})
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId: requestID, PrincipalId: principalID, Action: "task.reassign",
		ObjectKey: taskID, Result: auditResultOK, Detail: string(detail),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.logger().Info("task reassigned", "siteId", siteID, "taskId", taskID,
		"vehicleId", vehicleID, "beforeState", before.String())
	return opView, nil
}
