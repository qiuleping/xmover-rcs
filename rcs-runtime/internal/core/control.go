package core

// D23 在途控制（取消／暂停／恢复）与腿级改派（V1.2，P-46–P-48）。
//
// 口径来源：《D23-D24 V1.2 业务流程口径》§2 取消、§3 暂停、§4 改派、§6 与既有
// 状态机关系；25 号 §8 第 8 条（P-46–P-49）。
//
// 设计边界（与既有实现的关系）：
//   - **不新增任务状态值**：只让既有 `CANCELING`/`RECONCILING` 变为可达，取消走
//     “进入 CANCELING → 停稳证据 → CANCELED”（§2.3）；
//   - **执行中取消＝分段中止**：当前段保持 `partial` 到停稳证据，后续续段意图不再
//     创建（order_segment.go 的续段闸门），已 `ENTER_GRANTED`/`OCCUPIED` 不撤销
//     （取消不作为释放依据，03 §2/R03）；
//   - **载货取消三条件**：合法停靠点 + 货物位置快照 + 待落货接管工单，缺一停在
//     `CANCELING` 并告警（§2.5-3）；
//   - **暂停＝不再下发新动作、在途不中断**：执行中只接受段边界暂停，用
//     `tasks.pending_control='PAUSE_REQUESTED'` 表达排队，不新增状态值（§3.2）；
//   - **恢复六项校验**：逐项给出稳定拒绝码并保持 `PAUSED`，不提供强制恢复（§3.3）；
//   - **UNKNOWN 优先于操作**：命令结果/预约未知时只登记操作意图，零物理写（§6.3）；
//   - **持货不可清**：任何路径都不修改 `hold_state`（§6.2 三条硬约束）；
//   - **开关默认 off**：`RCS_D23_CONTROL_MODE=off` 时 ControlTask 完全走 V1.1
//     语义（store.go 的 controlTaskLegacy），不读写 0033 新列与新表。

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// ControlMode 是 D23 在途控制开关（站点级，默认 off）。
type ControlMode string

const (
	// ControlModeOff 关闭：ControlTask 完全走 V1.1 语义，不读写 0033 新列与新表。
	ControlModeOff ControlMode = "off"
	// ControlModeEnforce 打开：C0–C3 取消、段边界暂停、恢复六项校验与腿级改派生效。
	ControlModeEnforce ControlMode = "enforce"
)

// ParseControlMode 解析站点开关取值；空值取默认 off（不改变既有行为），非法值报错。
func ParseControlMode(raw string) (ControlMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ControlModeOff):
		return ControlModeOff, nil
	case string(ControlModeEnforce), "on":
		return ControlModeEnforce, nil
	}
	return "", status.Errorf(codes.InvalidArgument,
		"INVALID_CONFIG: 未知在途控制模式 %q（取值 off/enforce）", raw)
}

// SetControlMode 装配站点在途控制开关（进程启动时注入，运行期不变）。
func (s *Store) SetControlMode(mode ControlMode) { s.controlMode = mode }

// ControlMode 返回当前在途控制开关。
func (s *Store) ControlMode() ControlMode { return s.controlMode }

// SetAllowReassignWithCargo 装配“落货后改派”站点开关（默认关）。
func (s *Store) SetAllowReassignWithCargo(allow bool) { s.allowReassignWithCargo = allow }

// AllowReassignWithCargo 返回“落货后改派”开关状态。
func (s *Store) AllowReassignWithCargo() bool { return s.allowReassignWithCargo }

// controlEnabled 判断在途控制扩展是否启用。
func (s *Store) controlEnabled() bool { return s.controlMode == ControlModeEnforce }

// 稳定拒绝/原因码（供 A24/A25 断言，只增不改）。
const (
	refuseStateConflict        = "TASK_STATE_CONFLICT"
	refuseCancelInTransfer     = "CANCEL_IN_TRANSFER"
	refuseNoSafeStopPoint      = "NO_SAFE_STOP_POINT"
	refusePauseInTransfer      = "PAUSE_IN_TRANSFER"
	refuseTaskVersionConflict  = "TASK_VERSION_CONFLICT"
	refuseVehicleRebound       = "VEHICLE_REBOUND"
	refuseAuthorizationExpired = "AUTHORIZATION_EXPIRED"
	refuseSiteNotReady         = "SITE_NOT_READY"
	refuseBindingChanged       = "BINDING_VERSION_CHANGED"
	refuseResourceProtected    = "RESOURCE_PROTECTED"
	refuseReassignBoundary     = "REASSIGN_REQUIRES_BOUNDARY"
	refuseReassignCargo        = "REASSIGN_WITH_CARGO_FORBIDDEN"
	refuseReassignCargoPending = "REASSIGN_WITH_CARGO_PENDING_DROP"
	refuseReassignTransfer     = "REASSIGN_IN_TRANSFER"
	refuseNoVehicleAssigned    = "NO_VEHICLE_ASSIGNED"
	refuseInReconciliation     = "TASK_IN_RECONCILIATION"
	refuseReassignDisabled     = "REASSIGN_DISABLED"
	refuseDualConfirmRequired  = "DUAL_CONFIRMATION_REQUIRED"
	refuseDualConfirmInvalid   = "DUAL_CONFIRMATION_INVALID"
)

// 取消/暂停阶段码（仅内部判定用，不进需求池、不落库为状态值）。
type controlPhase string

const (
	phaseTerminal   controlPhase = "DONE" // 终态：幂等返回
	phaseWait       controlPhase = "C0"   // 等待态（未下发）
	phaseDispatched controlPhase = "C1"   // 已下发未受理
	phaseAccepted   controlPhase = "C2"   // 已受理未启动
	phaseRunning    controlPhase = "C3"   // 执行中（在途、未进交接）
	phaseTransfer   controlPhase = "C4"   // 货物交接中：普通取消拒绝
	phaseReconcile  controlPhase = "C5"   // 待对账/结果未知：只登记意图
)

// controlTaskRow 是在途控制事务内锁定的任务行（0033 扩展字段）。
type controlTaskRow struct {
	siteID          string
	taskID          string
	externalID      string
	sourceID        string
	version         int64
	state           int32
	wmsState        string
	wmsStation      *string
	wmsLayer        *int32
	wmsVehicle      *string
	wmsOpTime       *time.Time
	pendingControl  string
	cancelScope     string
	cancelPoint     *string
	cancelEvidence  *string
	cargoID         *string
	cargoPosition   *string
	activationID    *string
	reassignCount   int64
	resumeDisp      string
	pauseActivation *string
	pauseWorkflow   *string
	pauseAuthVer    *int64
	pauseCtlVer     *int64
	program         []byte
}

// lockControlTask 按内部任务 ID 加锁读取控制所需字段（与 V1.1 同锁序）。
func lockControlTask(ctx context.Context, tx store.Tx, siteID, taskID string) (controlTaskRow, error) {
	var r controlTaskRow
	err := tx.QueryRow(ctx,
		`SELECT task_id, external_task_id, source_id, task_version, state,
		        COALESCE(wms_state,''), wms_station, wms_layer, wms_vehicle_id, wms_op_time,
		        pending_control, cancel_scope, cancel_stop_point_id, cancel_stop_evidence,
		        cargo_id, cargo_position_node, activation_id, reassign_count,
		        resume_disposition, pause_activation_id, pause_workflow_revision,
		        pause_auth_version, pause_control_version, program
		 FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2 FOR UPDATE`,
		taskID, siteID).Scan(&r.taskID, &r.externalID, &r.sourceID, &r.version, &r.state,
		&r.wmsState, &r.wmsStation, &r.wmsLayer, &r.wmsVehicle, &r.wmsOpTime,
		&r.pendingControl, &r.cancelScope, &r.cancelPoint, &r.cancelEvidence,
		&r.cargoID, &r.cargoPosition, &r.activationID, &r.reassignCount,
		&r.resumeDisp, &r.pauseActivation, &r.pauseWorkflow,
		&r.pauseAuthVer, &r.pauseCtlVer, &r.program)
	if err == store.ErrNoRows {
		return controlTaskRow{}, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	}
	r.siteID = siteID
	return r, err
}

// controlFacts 是取消/暂停/改派判定所需的现场事实（全部来自库内可核对记录）。
type controlFacts struct {
	vehicleID       string
	controlVersion  int64
	hasVehicle      bool
	dispatched      bool // 存在已下发的命令意图（command_id 非空）
	inFlight        bool // 存在已下发且未终态的命令意图
	lastDisposition string
	lastDeviceID    string
	lastCommandID   string
	reserved        int // RESERVED（未放行）
	granted         int // ENTER_GRANTED / OCCUPIED / UNKNOWN
	unknown         bool
	holdCargo       bool // 预约标记 CARGO_HELD 或挂 cargoTransferId
	cargoOnBoard    bool // 最近一次成功的 vehicle 动作是 load
	handoffState    string
	stopPoint       string
	authVersion     int64
	positionNode    string
	positionFresh   bool
}

// loadControlFacts 汇总判定事实；读取失败一律向上返回（不猜测、不降级）。
func (s *Store) loadControlFacts(ctx context.Context, tx store.Tx, siteID string,
	r controlTaskRow) (controlFacts, error) {
	var f controlFacts
	err := tx.QueryRow(ctx,
		`SELECT vehicle_id, device_control_version FROM rcs_core.vehicles
		 WHERE site_id=$1 AND assigned_task_id=$2 LIMIT 1`, siteID, r.taskID).
		Scan(&f.vehicleID, &f.controlVersion)
	switch err {
	case nil:
		f.hasVehicle = true
	case store.ErrNoRows:
	default:
		return f, err
	}

	rows, err := tx.Query(ctx,
		`SELECT state, authorization_version, hold_state, cargo_transfer_id
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		siteID, r.taskID)
	if err != nil {
		return f, err
	}
	for rows.Next() {
		var state, hold string
		var cargoTransfer *string
		var authVersion int64
		if err := rows.Scan(&state, &authVersion, &hold, &cargoTransfer); err != nil {
			rows.Close()
			return f, err
		}
		switch state {
		case "RESERVED":
			f.reserved++
		case "UNKNOWN":
			f.granted++
			f.unknown = true
		default:
			f.granted++
		}
		if hold == "CARGO_HELD" || cargoTransfer != nil {
			f.holdCargo = true
		}
		if authVersion > f.authVersion {
			f.authVersion = authVersion
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return f, err
	}

	// 命令意图：已下发/在途判定，以及“最近一次成功的取放动作”（载货识别）。
	intentRows, err := tx.Query(ctx,
		`SELECT COALESCE(command_id,''), COALESCE(result_state,''), COALESCE(device_id,''),
		        action_type, iteration
		 FROM rcs_core.command_intents
		 WHERE site_id=$1 AND task_id=$2
		 ORDER BY iteration, committed_at`, siteID, r.taskID)
	if err != nil {
		return f, err
	}
	lastCargoAction := ""
	for intentRows.Next() {
		var commandID, resultState, deviceID, actionType string
		var iteration int64
		if err := intentRows.Scan(&commandID, &resultState, &deviceID, &actionType, &iteration); err != nil {
			intentRows.Close()
			return f, err
		}
		if commandID != "" {
			f.dispatched = true
			f.lastCommandID = commandID
			f.lastDeviceID = deviceID
		}
		switch resultState {
		case "", cmdCommitted, cmdAttempted, cmdFrozen:
			if commandID != "" {
				f.inFlight = true
			}
		}
		if resultState == cmdSucceeded {
			switch actionType {
			case "robot.load":
				lastCargoAction = "load"
			case "robot.unload":
				lastCargoAction = "unload"
			}
		}
	}
	intentRows.Close()
	if err := intentRows.Err(); err != nil {
		return f, err
	}
	f.cargoOnBoard = lastCargoAction == "load"
	if f.lastCommandID != "" {
		deviceID := f.lastDeviceID
		if deviceID == "" {
			deviceID = f.vehicleID
		}
		disposition, derr := latestAttemptDispositionTx(ctx, tx, siteID, deviceID, f.lastCommandID)
		if derr != nil {
			return f, derr
		}
		f.lastDisposition = trimDisposition(disposition)
	}

	if f.hasVehicle {
		var state string
		herr := tx.QueryRow(ctx,
			`SELECT state FROM rcs_core.cross_domain_handoffs
			 WHERE site_id=$1 AND vehicle_id=$2
			   AND state IN ('TRANSFERRING','ABORTED','RECONCILING')
			 ORDER BY updated_at DESC LIMIT 1`, siteID, f.vehicleID).Scan(&state)
		switch herr {
		case nil:
			f.handoffState = state
		case store.ErrNoRows:
		default:
			return f, herr
		}
	}

	// 合法停靠点：取最新授权段的出口节点（调度图边末端的合法等待点/工位）。
	var segments []byte
	serr := tx.QueryRow(ctx,
		`SELECT authorized_segments FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2
		 ORDER BY segment_seq DESC, created_at DESC LIMIT 1`, siteID, r.taskID).Scan(&segments)
	switch serr {
	case nil:
		f.stopPoint = lastSegmentExit(segments)
	case store.ErrNoRows:
	default:
		return f, serr
	}
	if f.hasVehicle {
		node, fresh, perr := trustedVehicleNode(ctx, tx, siteID, f.vehicleID, occupancyMaxAge)
		if perr == nil {
			f.positionNode, f.positionFresh = node, fresh
		}
	}
	return f, nil
}

// lastSegmentExit 取授权段 JSON 中最后一段的出口节点（停靠点判定来源）。
func lastSegmentExit(raw []byte) string {
	var segments []struct {
		ExitNodeID string `json:"exitNodeId"`
	}
	if err := json.Unmarshal(raw, &segments); err != nil {
		return ""
	}
	for i := len(segments) - 1; i >= 0; i-- {
		if segments[i].ExitNodeID != "" {
			return segments[i].ExitNodeID
		}
	}
	return ""
}

// classifyCancelPhase 按 §2.1 阶段矩阵判定取消阶段（唯一判定表）。
func classifyCancelPhase(st rcsv1.TaskState, f controlFacts) controlPhase {
	if terminalState(st) {
		return phaseTerminal
	}
	// C5：任务已在对账、预约未知或最近一次下发结果未知 → 只登记意图，零物理写。
	if st == rcsv1.TaskState_TASK_RECONCILING || f.unknown || f.lastDisposition == attemptUnknown {
		return phaseReconcile
	}
	// C4：货物交接中（交接状态机 TRANSFERRING/ABORTED/RECONCILING）拒绝普通取消。
	if f.handoffState != "" {
		return phaseTransfer
	}
	switch st {
	case rcsv1.TaskState_TASK_ACCEPTED, rcsv1.TaskState_TASK_WAITING_DEPENDENCY,
		rcsv1.TaskState_TASK_READY:
		return phaseWait
	case rcsv1.TaskState_TASK_PAUSED:
		// 暂停中取消：无授出预约等价 C0；持有占用/持货等价 C3（须先停稳与落货）。
		if f.granted > 0 || f.holdCargo || f.cargoOnBoard {
			return phaseRunning
		}
		return phaseWait
	case rcsv1.TaskState_TASK_ASSIGNED:
		if !f.dispatched {
			return phaseDispatched
		}
		if f.lastDisposition == attemptCommitted || f.lastDisposition == attemptRejected ||
			f.lastDisposition == attemptNotExecuted {
			return phaseDispatched
		}
		return phaseAccepted
	case rcsv1.TaskState_TASK_RUNNING:
		return phaseRunning
	}
	return phaseReconcile
}

// ---------- 取消 ----------

// applyCancelTx 在同一事务内执行取消判定与写入，返回取消后状态与操作台账状态。
//
// 返回值语义：
//   - phaseWait：同步单事务直接 CANCELED（含 PAUSED 且无授出预约）；
//   - phaseDispatched/phaseAccepted/phaseRunning：进入 CANCELING（分段中止），
//     后续段不再创建，已授出/实占不撤销，收尾由 AdvanceCancelingTasks 按停稳证据推进；
//   - phaseTransfer：拒绝（CANCEL_IN_TRANSFER）；
//   - phaseReconcile：只登记 APPLYING 意图，零物理写；
//   - phaseTerminal：幂等成功，不改状态。
func (s *Store) applyCancelTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts, req *rcsv1.ControlTaskRequest, siteID string) (rcsv1.TaskState,
	rcsv1.OperationView_State, string, error) {
	before := rcsv1.TaskState(r.state)
	phase := classifyCancelPhase(before, f)
	switch phase {
	case phaseTerminal:
		return before, rcsv1.OperationView_SUCCEEDED, "任务已终态，取消幂等返回", nil
	case phaseReconcile:
		// §6.3：未知结果上叠加取消会产生无法归因的第二次物理动作，只登记意图。
		return before, rcsv1.OperationView_APPLYING,
			"结果未知：已登记取消意图，待对账后落到具体阶段", nil
	case phaseTransfer:
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 货物交接中不允许普通取消，请交接完成后重试", refuseCancelInTransfer)
	case phaseWait:
		evidence := "no-movement"
		if err := s.prepareCancelEntryTx(ctx, tx, r, f); err != nil {
			return before, 0, "", err
		}
		ready, missing, err := s.checkCargoDropReadyTx(ctx, tx, r, f, evidence)
		if err != nil {
			return before, 0, "", err
		}
		if !ready {
			if err := s.enterCancelingTx(ctx, tx, r, f, evidence); err != nil {
				return before, 0, "", err
			}
			s.raiseControlAlarm(ctx, tx, siteID, r.taskID, alarmCancelCargoUnresolved, strings.Join(missing, ","))
			return rcsv1.TaskState_TASK_CANCELING, rcsv1.OperationView_APPLYING,
				"载货收尾条件未齐备，停在取消处理中", nil
		}
		if err := s.finalizeCancelTx(ctx, tx, siteID, r, evidence, ""); err != nil {
			return before, 0, "", err
		}
		return rcsv1.TaskState_TASK_CANCELED, rcsv1.OperationView_SUCCEEDED,
			"等待态取消完成", nil
	default:
		// C1/C2/C3：执行中取消只走分段中止，必须有合法停靠点（R3）。
		if phase == phaseRunning && f.stopPoint == "" {
			return before, 0, "", status.Errorf(codes.FailedPrecondition,
				"%s: 执行中取消需要站点冻结的合法停靠点，转人工接管", refuseNoSafeStopPoint)
		}
		if err := s.enterCancelingTx(ctx, tx, r, f, ""); err != nil {
			return before, 0, "", err
		}
		return rcsv1.TaskState_TASK_CANCELING, rcsv1.OperationView_APPLYING,
			"已进入取消处理中：当前段保持至停稳证据，后续段不再创建", nil
	}
}

// prepareCancelEntryTx 是取消入口的共同写入：取消覆盖暂停意图、撤销未下发意图、
// 释放从未授出的预约、清理本任务作为等待者的悬挂边；不触碰 hold_state。
func (s *Store) prepareCancelEntryTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts) error {
	if err := rejectUndispatchedIntentsTx(ctx, tx, r.siteID, r.taskID); err != nil {
		return err
	}
	if err := s.releaseNeverEnteredTx(ctx, tx, r.siteID, r.taskID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges WHERE site_id=$1 AND waiter_task_id=$2`,
		r.siteID, r.taskID)
	return err
}

// enterCancelingTx 进入 CANCELING：固定取消范围与停靠点，清待决暂停标记（取消覆盖
// 暂停意图），不写 WMS 投影（取消过程中保持最近一次已确认值）。
func (s *Store) enterCancelingTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts, evidence string) error {
	if err := s.prepareCancelEntryTx(ctx, tx, r, f); err != nil {
		return err
	}
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=task_version+1,
		     pending_control='', cancel_scope='CURRENT_SEGMENT_END',
		     cancel_stop_point_id=$2, cancel_requested_at=now(),
		     cancel_stop_evidence=NULLIF($3,''), updated_at=now()
		 WHERE task_id=$4 AND site_id=$5`,
		int32(rcsv1.TaskState_TASK_CANCELING), nullableString(f.stopPoint), evidence,
		r.taskID, r.siteID)
	return err
}

// finalizeCancelTx 在停稳证据成立后收敛为 CANCELED：按离开证据结算预约（未放行释放、
// 实占保持）、解除车辆唯一分配、清等待边、写 WMS cancel 事件并推进后置依赖。
func (s *Store) finalizeCancelTx(ctx context.Context, tx store.Tx, siteID string,
	r controlTaskRow, evidence, stopNode string) error {
	released, err := s.settleOccupancy(ctx, tx, siteID, r.taskID)
	if err != nil {
		return err
	}
	if len(released) > 0 {
		if err := s.cleanupAuthAfterRelease(ctx, tx, siteID, released); err != nil {
			return err
		}
	}
	newVersion := r.version + 1
	opTime := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=$2, wms_state='cancel', wms_op_time=$3,
		     pending_control='', cancel_stop_evidence=$4, updated_at=now()
		 WHERE task_id=$5 AND site_id=$6`,
		int32(rcsv1.TaskState_TASK_CANCELED), newVersion, opTime, evidence, r.taskID, siteID); err != nil {
		return err
	}
	ws := wmsStatusFor(wmsStatusCancel, r.wmsStation, r.wmsLayer, r.wmsVehicle, &opTime)
	if err := s.writeTaskEvent(ctx, tx, siteID, siteID, "", r.taskID, r.externalID,
		uint64(newVersion), ws); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=NULL, updated_at=now()
		 WHERE site_id=$1 AND assigned_task_id=$2`, siteID, r.taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.wait_edges WHERE site_id=$1 AND waiter_task_id=$2`,
		siteID, r.taskID); err != nil {
		return err
	}
	// 未下发的命令意图置拒绝（证据保持只读记录，不删行）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents SET result_state='rejected', state='rejected'
		 WHERE site_id=$1 AND task_id=$2 AND command_id IS NULL
		   AND (result_state IS NULL OR result_state IN ('committed','attempted'))`,
		siteID, r.taskID); err != nil {
		return err
	}
	return nil
}

// checkCargoDropReadyTx 判定载货取消三条件（§2.5-3）：合法停靠点、货物位置快照、
// 待落货接管工单。三条件齐备时写快照并开工单（幂等），否则返回缺失项。
func (s *Store) checkCargoDropReadyTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts, evidence string) (bool, []string, error) {
	cargoOnBoard := f.holdCargo || f.cargoOnBoard || r.cargoID != nil
	if !cargoOnBoard {
		return true, nil, nil
	}
	stopPoint := derefOrEmpty(r.cancelPoint)
	if stopPoint == "" {
		stopPoint = f.stopPoint
	}
	cargoID := derefOrEmpty(r.cargoID)
	if cargoID == "" {
		cargoID = cargoIDFromProgram(r.program)
	}
	position := r.cargoPosition
	node := derefOrEmpty(position)
	if node == "" && evidence != "" && f.positionFresh {
		node = f.positionNode
	}
	var missing []string
	if stopPoint == "" || node == "" || node != stopPoint {
		missing = append(missing, "STOP_POINT")
	}
	if cargoID == "" {
		missing = append(missing, "CARGO_ID")
	}
	if node == "" {
		missing = append(missing, "CARGO_POSITION")
	}
	if len(missing) > 0 {
		return false, missing, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET cargo_id=$1, cargo_position_node=$2, cargo_snapshot_at=now(), updated_at=now()
		 WHERE task_id=$3 AND site_id=$4`,
		cargoID, node, r.taskID, r.siteID); err != nil {
		return false, nil, err
	}
	// 工单写入合并后的事实源（0035）：待落货按 kind=CARGO_DROP 落 manual_takeovers，
	// takeover_id 语义不变。operation_id 以任务为键，与
	// manual_takeovers_cargo_drop_task_uq（同任务永久唯一）一起保证重复收尾幂等。
	// 旧表 cargo_drop_takeovers 自 0035 起只读，不再写入。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.manual_takeovers
		 (takeover_id, site_id, task_id, kind, forced, state, reason,
		  cargo_id, position_node, stop_point_id, created_by, operation_id)
		 VALUES ($1,$2,$3,'CARGO_DROP',false,'PENDING','D23_CARGO_CANCEL',
		         $4,$5,$6,'core:cargo-cancel','cargo-drop:'||$3)
		 ON CONFLICT DO NOTHING`,
		newID(), r.siteID, r.taskID, cargoID, node, nullableString(stopPoint)); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}

// cargoIDFromProgram 从任务程序取货物标识（carrierNos 首项；缺省为空）。
func cargoIDFromProgram(raw []byte) string {
	var prog struct {
		CarrierNos []string `json:"carrierNos"`
	}
	if err := json.Unmarshal(raw, &prog); err != nil {
		return ""
	}
	for _, v := range prog.CarrierNos {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// cancelStopEvidence 判定停稳证据（§2.4）：无在途动作且（从未物理下发，或可信位置
// 已停在取消停靠点/授权段出口节点）。证据不成立时返回空，保持 CANCELING。
func cancelStopEvidence(r controlTaskRow, f controlFacts) string {
	if f.inFlight {
		return ""
	}
	switch f.lastDisposition {
	case "", attemptCommitted, attemptRejected, attemptNotExecuted:
		// 从未物理下发（或适配器在发送前拒绝）：不存在在途动作。
		return "no-movement"
	}
	if !f.positionFresh || f.positionNode == "" {
		return ""
	}
	stopPoint := derefOrEmpty(r.cancelPoint)
	if stopPoint == "" {
		stopPoint = f.stopPoint
	}
	if stopPoint != "" && f.positionNode != stopPoint {
		return ""
	}
	return "position-stopped:" + f.positionNode
}

// AdvanceCancelingTasks 推进本站点 CANCELING 任务（工作者兜底维护调用）：
// 停稳证据成立 → 载货三条件齐备则收敛 CANCELED，否则保持 CANCELING 并告警；
// 证据不成立保持原样（零写）。开关关闭时不做任何事。
func (s *Store) AdvanceCancelingTasks(ctx context.Context, siteID string) (int, error) {
	if !s.controlEnabled() {
		return 0, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT task_id FROM rcs_core.tasks
		 WHERE site_id=$1 AND state=$2 AND archived_at IS NULL
		 ORDER BY updated_at LIMIT 50`,
		siteID, int32(rcsv1.TaskState_TASK_CANCELING))
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	advanced := 0
	var firstErr error
	for _, id := range ids {
		changed, err := s.advanceCancelingTask(ctx, siteID, id)
		if err != nil {
			s.logger().Warn("advance canceling task failed", "siteId", siteID,
				"taskId", id, "error", err.Error())
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if changed {
			advanced++
		}
	}
	return advanced, firstErr
}

// advanceCancelingTask 在独立事务内推进单个取消处理中的任务。
func (s *Store) advanceCancelingTask(ctx context.Context, siteID, taskID string) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpTerminal); err != nil {
		return false, err
	}
	r, err := lockControlTask(ctx, tx, siteID, taskID)
	if err != nil {
		return false, err
	}
	if rcsv1.TaskState(r.state) != rcsv1.TaskState_TASK_CANCELING {
		return false, nil
	}
	f, err := s.loadControlFacts(ctx, tx, siteID, r)
	if err != nil {
		return false, err
	}
	evidence := cancelStopEvidence(r, f)
	if evidence == "" {
		// 停稳证据不成立：保持 CANCELING 与全部保护，等下一轮或对账。
		return false, nil
	}
	ready, missing, err := s.checkCargoDropReadyTx(ctx, tx, r, f, evidence)
	if err != nil {
		return false, err
	}
	if !ready {
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks SET cancel_stop_evidence=$1, updated_at=now()
			 WHERE task_id=$2 AND site_id=$3`, evidence, taskID, siteID); err != nil {
			return false, err
		}
		s.raiseControlAlarm(ctx, tx, siteID, taskID, alarmCancelCargoUnresolved, strings.Join(missing, ","))
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, nil
	}
	if err := s.finalizeCancelTx(ctx, tx, siteID, r, evidence, f.positionNode); err != nil {
		return false, err
	}
	if err := completeControlOperationTx(ctx, tx, siteID, taskID,
		rcsv1.OperationView_SUCCEEDED, "取消收尾完成（停稳证据："+evidence+"）"); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.logger().Info("task canceled after stop evidence", "siteId", siteID,
		"taskId", taskID, "evidence", evidence)
	return true, nil
}

// ---------- 暂停与恢复 ----------

// applyPauseTx 执行暂停（§3.2）：P0/P1 立即生效，P2 记 PAUSE_REQUESTED 到段边界，
// P3（交接中/持货）拒绝。暂停不改 WMS 投影、不撤占用容量。
func (s *Store) applyPauseTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts, siteID string) (rcsv1.TaskState, rcsv1.OperationView_State, string, error) {
	before := rcsv1.TaskState(r.state)
	if terminalState(before) || before == rcsv1.TaskState_TASK_CANCELING ||
		before == rcsv1.TaskState_TASK_RECONCILING {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 任务当前状态不可暂停", refuseStateConflict)
	}
	if before == rcsv1.TaskState_TASK_PAUSED {
		return before, rcsv1.OperationView_SUCCEEDED, "任务已暂停，重复请求幂等返回", nil
	}
	// P3：交接中或持货时暂停会让持货侧与取货侧节奏错开（§3.1/§5.5）。
	if f.handoffState != "" || f.holdCargo || f.cargoOnBoard {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 交接中或持货时不允许暂停，请等待交接完成", refusePauseInTransfer)
	}
	pending := !f.inFlight
	if pending {
		// 无在途动作即已到段边界：立即 PAUSED（保持占用，容量继续计）。
		if err := rejectUndispatchedIntentsTx(ctx, tx, r.siteID, r.taskID); err != nil {
			return before, 0, "", err
		}
		if err := s.releaseNeverEnteredTx(ctx, tx, r.siteID, r.taskID); err != nil {
			return before, 0, "", err
		}
		if err := s.writePauseSnapshotsTx(ctx, tx, r, f); err != nil {
			return before, 0, "", err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks
			 SET state=$1, task_version=task_version+1, pending_control='', updated_at=now()
			 WHERE task_id=$2 AND site_id=$3`,
			int32(rcsv1.TaskState_TASK_PAUSED), r.taskID, siteID); err != nil {
			return before, 0, "", err
		}
		return rcsv1.TaskState_TASK_PAUSED, rcsv1.OperationView_SUCCEEDED,
			"暂停已生效（段边界无在途动作）", nil
	}
	// P2：段边界暂停排队中，任务仍为 RUNNING，不再下发新动作。
	if err := s.writePauseSnapshotsTx(ctx, tx, r, f); err != nil {
		return before, 0, "", err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks SET pending_control=$1, updated_at=now()
		 WHERE task_id=$2 AND site_id=$3`,
		pendingControlPause, r.taskID, siteID); err != nil {
		return before, 0, "", err
	}
	return before, rcsv1.OperationView_APPLYING, "暂停排队中：到段边界生效，在途动作不中断", nil
}

// pendingControlPause 是段边界暂停的待决控制标记（不新增任务状态值）。
const pendingControlPause = "PAUSE_REQUESTED"

// writePauseSnapshotsTx 写暂停时刻的绑定快照（恢复六项校验的比对基线）。
func (s *Store) writePauseSnapshotsTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts) error {
	var workflowRevision *string
	var rev string
	if err := tx.QueryRow(ctx,
		`SELECT workflow_revision FROM rcs_core.workflow_checkpoints WHERE task_id=$1`,
		r.taskID).Scan(&rev); err == nil {
		workflowRevision = &rev
	} else if err != store.ErrNoRows {
		return err
	}
	var authVersion any
	if f.authVersion > 0 {
		authVersion = f.authVersion
	}
	var controlVersion any
	if f.hasVehicle {
		controlVersion = f.controlVersion
	}
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET pause_activation_id=activation_id, pause_workflow_revision=$2,
		     pause_auth_version=$3, pause_control_version=$4, updated_at=now()
		 WHERE task_id=$1`,
		r.taskID, workflowRevision, authVersion, controlVersion)
	return err
}

// applyPauseBoundaryIfPending 在段边界把待决暂停落为 PAUSED（工作者调用）：
// 条件是任务仍为 ASSIGNED/RUNNING、pending_control=PAUSE_REQUESTED 且无在途动作。
func (s *Store) ApplyPauseBoundaryIfPending(ctx context.Context, siteID, taskID string) (bool, error) {
	if !s.controlEnabled() {
		return false, nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpTaskRunning); err != nil {
		return false, err
	}
	r, err := lockControlTask(ctx, tx, siteID, taskID)
	if err != nil {
		return false, err
	}
	if r.pendingControl != pendingControlPause {
		return false, tx.Commit(ctx)
	}
	st := rcsv1.TaskState(r.state)
	if st != rcsv1.TaskState_TASK_ASSIGNED && st != rcsv1.TaskState_TASK_RUNNING {
		return false, tx.Commit(ctx)
	}
	f, err := s.loadControlFacts(ctx, tx, siteID, r)
	if err != nil {
		return false, err
	}
	if f.inFlight {
		return false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=task_version+1, pending_control='', updated_at=now()
		 WHERE task_id=$2 AND site_id=$3`,
		int32(rcsv1.TaskState_TASK_PAUSED), taskID, siteID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.logger().Info("task paused at segment boundary", "siteId", siteID, "taskId", taskID)
	return true, nil
}

// applyResumeTx 执行恢复（§3.3）：六项校验全过回 RUNNING；仅第 3/6 项失败回 READY
// 重新调度；其余失败稳定拒绝并保持 PAUSED（不提供强制恢复）。
func (s *Store) applyResumeTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	f controlFacts, req *rcsv1.ControlTaskRequest, siteID string) (rcsv1.TaskState,
	rcsv1.OperationView_State, string, error) {
	before := rcsv1.TaskState(r.state)
	if before != rcsv1.TaskState_TASK_PAUSED {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 任务不在暂停态", refuseStateConflict)
	}
	// 等待态暂停（无车辆绑定）：恢复即回 READY，保持 V1.1 语义。
	if !f.hasVehicle && r.pauseCtlVer == nil {
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks
			 SET state=$1, task_version=task_version+1, pending_control='',
			     resume_disposition='', updated_at=now()
			 WHERE task_id=$2 AND site_id=$3`,
			int32(rcsv1.TaskState_TASK_READY), r.taskID, siteID); err != nil {
			return before, 0, "", err
		}
		return rcsv1.TaskState_TASK_READY, rcsv1.OperationView_SUCCEEDED,
			"等待态暂停恢复为待调度", nil
	}
	// 1. 任务版本与 expectedTaskVersion 一致。
	if v := req.GetExpectedTaskVersion(); v != 0 && uint64(r.version) != v {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 任务版本已推进（当前 %d，期望 %d）", refuseTaskVersionConflict, r.version, v)
	}
	// 2. 车辆绑定仍属本任务，车辆控制版本未变。
	if !f.hasVehicle {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 任务已不再绑定原车辆，请走改派", refuseVehicleRebound)
	}
	if r.pauseCtlVer != nil && f.controlVersion != *r.pauseCtlVer {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 车辆控制版本已变化（暂停时 %d，当前 %d）",
			refuseVehicleRebound, *r.pauseCtlVer, f.controlVersion)
	}
	// 4. 站点生产态 ACTIVE + 当前代次 + 生产租约（代次与租约已在事务前置复核）。
	if err := siteActiveTx(ctx, tx, siteID); err != nil {
		return before, 0, "", err
	}
	// 5. 在途绑定的地图/流程版本未变。
	currentActivation, err := s.repo.CurrentActivation(ctx, tx, siteID)
	if err != nil {
		return before, 0, "", err
	}
	if p := derefOrEmpty(r.pauseActivation); p != "" && currentActivation != p {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 激活版本已变化（暂停时 %s，当前 %s），走 D09 在途兼容流程",
			refuseBindingChanged, p, currentActivation)
	}
	if p := derefOrEmpty(r.pauseWorkflow); p != "" {
		var rev string
		err := tx.QueryRow(ctx,
			`SELECT workflow_revision FROM rcs_core.workflow_checkpoints WHERE task_id=$1`,
			r.taskID).Scan(&rev)
		if err != nil && err != store.ErrNoRows {
			return before, 0, "", err
		}
		if err == nil && rev != "" && rev != p {
			return before, 0, "", status.Errorf(codes.FailedPrecondition,
				"%s: 流程版本已变化（暂停时 %s，当前 %s）", refuseBindingChanged, p, rev)
		}
	}
	// 3. 授权有效：授权版本未变、预约未过期（持货例外）。
	authSoft := false
	if r.pauseAuthVer != nil && f.authVersion != *r.pauseAuthVer {
		authSoft = true
	}
	var expired int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND window_end < now() AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL`,
		siteID, r.taskID).Scan(&expired); err != nil {
		return before, 0, "", err
	}
	if expired > 0 {
		authSoft = true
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
		return before, 0, "", err
	}
	if authSoft || protected > 0 {
		// 原段失效但任务可继续：回 READY 重新参与调度（释放未授出预约与车辆绑定）。
		if err := rejectUndispatchedIntentsTx(ctx, tx, r.siteID, r.taskID); err != nil {
			return before, 0, "", err
		}
		if err := s.releaseNeverEnteredTx(ctx, tx, r.siteID, r.taskID); err != nil {
			return before, 0, "", err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks
			 SET state=$1, task_version=task_version+1, pending_control='',
			     resume_disposition='REDISPATCH', updated_at=now()
			 WHERE task_id=$2 AND site_id=$3`,
			int32(rcsv1.TaskState_TASK_READY), r.taskID, siteID); err != nil {
			return before, 0, "", err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.vehicles SET assigned_task_id=NULL, updated_at=now()
			 WHERE site_id=$1 AND assigned_task_id=$2`, siteID, r.taskID); err != nil {
			return before, 0, "", err
		}
		return rcsv1.TaskState_TASK_READY, rcsv1.OperationView_SUCCEEDED,
			"原段已失效：回待调度重新派发（REDISPATCH）", nil
	}
	// 全过：回 RUNNING，不重发已完成动作（工作者按检查点续未完成部分）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks
		 SET state=$1, task_version=task_version+1, pending_control='',
		     resume_disposition='RESUME_IN_PLACE', updated_at=now()
		 WHERE task_id=$2 AND site_id=$3`,
		int32(rcsv1.TaskState_TASK_RUNNING), r.taskID, siteID); err != nil {
		return before, 0, "", err
	}
	return rcsv1.TaskState_TASK_RUNNING, rcsv1.OperationView_SUCCEEDED,
		"六项校验通过：原地恢复（RESUME_IN_PLACE）", nil
}

// siteActiveTx 校验站点生产态（无状态行视为未启用 HA，放行）。
func siteActiveTx(ctx context.Context, tx store.Tx, siteID string) error {
	var mode string
	err := tx.QueryRow(ctx,
		`SELECT mode FROM rcs_core.site_production_states WHERE site_id=$1`, siteID).Scan(&mode)
	if err == store.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if mode != "ACTIVE_SYNC" && mode != "ACTIVE_DEGRADED" {
		return status.Errorf(codes.FailedPrecondition,
			"%s: 站点生产态为 %s，不允许恢复", refuseSiteNotReady, mode)
	}
	return nil
}

// ---------- 公共写入 ----------

// releaseNeverEnteredTx 释放从未授出的预约（RESERVED 且无实占证据），并清理父授权；
// 已 ENTER_GRANTED/OCCUPIED/UNKNOWN 与持货预约一律保持保护（03 §2、R03）。
func (s *Store) releaseNeverEnteredTx(ctx context.Context, tx store.Tx, siteID, taskID string) error {
	rows, err := tx.Query(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET state='RELEASED', released_at=now(), updated_at=now(),
		     released_by_evidence='never-entered'
		 WHERE site_id=$1 AND task_id=$2 AND state='RESERVED'
		   AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL
		 RETURNING physical_resource_id`, siteID, taskID)
	if err != nil {
		return err
	}
	affected := make(map[string]bool)
	for rows.Next() {
		var resourceID string
		if err := rows.Scan(&resourceID); err != nil {
			rows.Close()
			return err
		}
		affected[resourceID] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(affected) == 0 {
		return nil
	}
	return s.cleanupAuthAfterRelease(ctx, tx, siteID, affected)
}

// rejectUndispatchedIntentsTx 把未下发（command_id 为空）的意图置拒绝：取消/暂停/
// 改派后不再产生新的物理动作，后续段也不再创建。
func rejectUndispatchedIntentsTx(ctx context.Context, tx store.Tx, siteID, taskID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents SET result_state='rejected', state='rejected'
		 WHERE site_id=$1 AND task_id=$2 AND command_id IS NULL
		   AND (result_state IS NULL OR result_state IN ('committed','attempted'))`,
		siteID, taskID)
	return err
}

// completeControlOperationTx 把该任务 APPLYING 的控制操作收敛为 SUCCEEDED（取消收尾）。
func completeControlOperationTx(ctx context.Context, tx store.Tx, siteID, taskID string,
	state rcsv1.OperationView_State, reason string) error {
	rows, err := tx.Query(ctx,
		`SELECT operation_id, reason FROM rcs_core.operations
		 WHERE site_id=$1 AND task_id=$2 AND state='APPLYING' FOR UPDATE`, siteID, taskID)
	if err != nil {
		return err
	}
	type pending struct{ operationID, raw string }
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.operationID, &p.raw); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range list {
		var view rcsv1.OperationView
		_ = json.Unmarshal([]byte(p.raw), &view)
		view.State = state
		view.Reason = &rcsv1.Issue{Message: reason}
		if view.Task == nil {
			view.Task = &rcsv1.TaskView{}
		}
		view.Task.TaskId = taskID
		view.Task.State = rcsv1.TaskState_TASK_CANCELED
		view.Task.UpdatedAt = timestamppb.Now()
		raw, merr := json.Marshal(&view)
		if merr != nil {
			return merr
		}
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.operations SET state=$2, reason=$3 WHERE operation_id=$1`,
			p.operationID, state.String(), string(raw)); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 告警（N02 最小集的最小落点） ----------

// 告警码（与四条在途操作告警对应；A9 告警表落地后按同一码迁入）。
const (
	alarmCancelCargoUnresolved = "CANCEL_CARGO_UNRESOLVED"
	alarmCancelStopUnproven    = "CANCEL_STOP_UNPROVEN"
)

// raiseControlAlarm 登记一条告警（当前落到审计台账 action='alarm.raise'，5 分钟同码
// 去重）。N02 的告警表与确认/恢复流程在后续批次落地，本函数是稳定的写入口。
func (s *Store) raiseControlAlarm(ctx context.Context, tx store.Tx, siteID, taskID, code, detail string) {
	var exists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='alarm.raise' AND object_key=$2
		   AND detail->>'code'=$3 AND occurred_at > now() - interval '5 minutes')`,
		siteID, taskID, code).Scan(&exists); err != nil || exists {
		return
	}
	payload, err := json.Marshal(map[string]any{"code": code, "detail": detail})
	if err != nil {
		return
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail)
		 VALUES ($1,$2,'rcs-core','alarm.raise',$3,'raised',$4::jsonb)`,
		siteID, newID(), taskID, string(payload)); err != nil {
		s.logger().Warn("control alarm write failed", "siteId", siteID,
			"taskId", taskID, "code", code, "error", err.Error())
	}
	s.logger().Warn("task control alarm", "siteId", siteID, "taskId", taskID,
		"code", code, "detail", detail)
}

// ---------- 控制主流程（扩展语义） ----------

// controlTaskV12 是开关打开后的控制入口：与 V1.1 相同的事务前置（代次/租约复核、
// operationId 幂等、任务行加锁），按动作分派到取消/暂停/恢复/优先级/归档。
func (s *Store) controlTaskV12(ctx context.Context, req *rcsv1.ControlTaskRequest,
	siteID, principalID string) (*rcsv1.OperationView, error) {
	return s.controlTaskV12WithToken(ctx, req, siteID, principalID, "")
}

// ControlTaskWithConfirmation 与 ControlTask 相同，额外携带双人确认令牌（控制台写入口）。
// 需要双人确认的动作（载货取消、已载货腿改派、强制接管）必须携带有效令牌，
// 否则稳定拒绝 DUAL_CONFIRMATION_REQUIRED；令牌一次性、绑定动作与目标。
func (s *Store) ControlTaskWithConfirmation(ctx context.Context, req *rcsv1.ControlTaskRequest,
	siteID, principalID, confirmationToken string) (*rcsv1.OperationView, error) {
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if !s.controlEnabled() {
		return s.controlTaskLegacy(ctx, req, siteID, principalID)
	}
	return s.controlTaskV12WithToken(ctx, req, siteID, principalID, confirmationToken)
}

func (s *Store) controlTaskV12WithToken(ctx context.Context, req *rcsv1.ControlTaskRequest,
	siteID, principalID, confirmationToken string) (*rcsv1.OperationView, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// D18：控制写前在同一事务内复核站点代次与生产租约（与 V1.1 同锁序）。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		return nil, err
	}
	// 操作幂等：同 operation_id 已有记录时直接返回既有结果。
	var existingState, existingReason string
	if err := tx.QueryRow(ctx,
		`SELECT state, COALESCE(reason,'') FROM rcs_core.operations WHERE operation_id=$1`,
		req.GetOperationId()).Scan(&existingState, &existingReason); err == nil {
		var view rcsv1.OperationView
		_ = json.Unmarshal([]byte(existingReason), &view)
		return &view, nil
	} else if err != store.ErrNoRows {
		return nil, err
	}
	r, err := lockControlTask(ctx, tx, siteID, req.GetTaskId())
	if err != nil {
		return nil, err
	}
	f, err := s.loadControlFacts(ctx, tx, siteID, r)
	if err != nil {
		return nil, err
	}

	var (
		after   rcsv1.TaskState
		opState rcsv1.OperationView_State
		message string
	)
	actionCode := ""
	switch req.GetAction() {
	case rcsv1.ControlTaskRequest_CANCEL:
		actionCode = consoleActionTaskCancel
		// 载货取消需双人确认（P4 定案：仅三类动作需第二人）。
		if requiresDualConfirm(actionCode, f.holdCargo || f.cargoOnBoard) &&
			req.GetCondition() != rcsv1.ControlTaskRequest_WAIT_ONLY {
			if _, err := s.requireDualConfirmTx(ctx, tx, siteID, actionCode,
				"TASK", r.taskID, principalID, confirmationToken); err != nil {
				return nil, err
			}
		}
		after, opState, message, err = s.applyCancelTx(ctx, tx, r, f, req, siteID)
	case rcsv1.ControlTaskRequest_PAUSE:
		after, opState, message, err = s.applyPauseTx(ctx, tx, r, f, siteID)
	case rcsv1.ControlTaskRequest_RESUME:
		after, opState, message, err = s.applyResumeTx(ctx, tx, r, f, req, siteID)
	case rcsv1.ControlTaskRequest_CHANGE_PRIORITY:
		after, opState, message, err = s.applyChangePriorityTx(ctx, tx, r, req)
	case rcsv1.ControlTaskRequest_ARCHIVE:
		after, opState, message, err = s.applyArchiveTx(ctx, tx, r)
	default:
		return nil, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 未知动作 %s", req.GetAction())
	}
	if err != nil {
		return nil, err
	}
	if actionCode != "" && req.GetCondition() != rcsv1.ControlTaskRequest_WAIT_ONLY {
		// 任务动作码授权（六细码，单人实名 + 审计；双人确认在上方单独判定）。
		if err := s.requireTaskActionGrant(ctx, siteID, principalID, actionCode); err != nil {
			return nil, err
		}
	}

	opView := &rcsv1.OperationView{
		OperationId: req.GetOperationId(),
		TaskId:      r.taskID,
		State:       opState,
		Task: &rcsv1.TaskView{
			TaskId: r.taskID, ExternalTaskId: r.externalID,
			TaskVersion: uint64(r.version + 1), State: after, UpdatedAt: timestamppb.Now(),
		},
		Reason: &rcsv1.Issue{Message: message},
	}
	opJSON, _ := json.Marshal(opView)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.operations (operation_id, site_id, task_id, action, state, reason)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		req.GetOperationId(), siteID, r.taskID, int32(req.GetAction()),
		opState.String(), string(opJSON)); err != nil {
		return nil, err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId: req.GetContext().GetRequestId(), PrincipalId: principalID,
		Action: "task.control", ObjectKey: r.taskID, Result: auditResultOK,
		Detail: controlAuditDetail(req.GetAction().String(), message, principalID),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return opView, nil
}

// controlAuditDetail 构造控制审计补充信息（不含令牌与凭据）。
func controlAuditDetail(action, message, principalID string) string {
	raw, err := json.Marshal(map[string]any{
		"action": action, "message": message, "principal": principalID,
	})
	if err != nil {
		return ""
	}
	return string(raw)
}

// applyChangePriorityTx 保持状态只更新优先级（与 V1.1 同一判定）。
func (s *Store) applyChangePriorityTx(ctx context.Context, tx store.Tx, r controlTaskRow,
	req *rcsv1.ControlTaskRequest) (rcsv1.TaskState, rcsv1.OperationView_State, string, error) {
	before := rcsv1.TaskState(r.state)
	if !waitLikeState(before) && before != rcsv1.TaskState_TASK_PAUSED {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 任务不可调整优先级", refuseStateConflict)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks SET priority_class=$1, updated_at=now() WHERE task_id=$2`,
		req.GetNewPriorityClass(), r.taskID); err != nil {
		return before, 0, "", err
	}
	return before, rcsv1.OperationView_SUCCEEDED, "优先级已更新", nil
}

// applyArchiveTx 只在终态归档（与 V1.1 同一判定）。
func (s *Store) applyArchiveTx(ctx context.Context, tx store.Tx,
	r controlTaskRow) (rcsv1.TaskState, rcsv1.OperationView_State, string, error) {
	before := rcsv1.TaskState(r.state)
	if !terminalState(before) {
		return before, 0, "", status.Errorf(codes.FailedPrecondition,
			"%s: 活跃任务不可归档", refuseStateConflict)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.tasks SET archived_at=now(), updated_at=now() WHERE task_id=$1`,
		r.taskID); err != nil {
		return before, 0, "", err
	}
	return before, rcsv1.OperationView_SUCCEEDED, "任务已归档", nil
}

// requireTaskActionGrant 校验任务动作码的站点级授权（单人实名，逐条审计）。
func (s *Store) requireTaskActionGrant(ctx context.Context, siteID, principalID, action string) error {
	if principalID == "" {
		return status.Errorf(codes.PermissionDenied, "%s: 缺少操作者身份", action)
	}
	ok, err := s.HasConsoleGrant(ctx, siteID, principalID, action)
	if err != nil {
		// fail-closed：查询失败按未授权处理。
		return status.Errorf(codes.PermissionDenied, "%s: 动作授权判定失败", action)
	}
	if !ok {
		return status.Errorf(codes.PermissionDenied, "%s: 操作者缺少该动作授权", action)
	}
	return nil
}
