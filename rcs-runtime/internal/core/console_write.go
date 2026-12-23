package core

// D23/D24 控制台处置写入口（V1.2 后一半）：六个任务动作细码的路由、确认令牌透出
// 与人工接管工单（N04 三段式的第一、二段）。
//
// 口径来源：《D23-D24 V1.2 业务流程口径》§2（取消）、§3（暂停/恢复）、§4（改派）、
// §7.3（动作码表）、25 号 §8 第 8 条（P-46–P-49）。
//
// 边界（与既有实现的关系）：
//   - **不重复实现业务判定**：取消/暂停/恢复仍走 `ControlTaskWithConfirmation`，
//     改派仍走 `ReassignTask`；本文件只做动作码归一、站点/授权校验与错误映射，
//     保证「控制台入口」与「WMS 入口」走同一套状态机。
//   - **双人确认只限四类**：载货取消、已载货腿改派、强制接管、强制恢复。判定仍由
//     核心按现场事实（`controlFacts`）与 `requiresDualConfirm` 决定，请求体不能声明
//     “我不载货”来绕过；令牌按「动作 + 目标」维度绑定，缺失返回
//     `DUAL_CONFIRMATION_REQUIRED`，错目标/过期/复用/同人提交返回
//     `DUAL_CONFIRMATION_INVALID`。
//   - **接管工单只登记不动作**：`takeover.create` 只落工单（`manual_takeovers`）与
//     审计，零物理写、不改任务状态；第二段 `takeover.confirm` 由现场实名确认；
//     第三段分两条：常规恢复复用 `task.resume`（六项系统校验），强制恢复走
//     `takeover.recover`（六项硬校验 + 位置/载货两项可降级，双人确认 + 必填
//     `forceNote`，实现见 takeover_recover.go）。
//   - **幂等**：四个任务动作沿用 `operations` 台账的 operationId 幂等；接管三段
//     用 `console_operations`（站点 + 动作 + operationId）保证重放返回同一工单。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// operations.action 取值：与 0003 注释的 `rcsv1.ControlTaskRequest_Action` 数值并列，
// 只增不改（1=CANCEL、2=PAUSE、3=RESUME、4=CHANGE_PRIORITY、5=ARCHIVE）。
const (
	// controlActionReassign 见 reassign.go（6）：腿级改派。
	controlActionTakeoverCreate  = 7 // 接管工单创建
	controlActionTakeoverConfirm = 8 // 接管工单现场确认
	controlActionTakeoverRecover = 9 // 接管工单强制恢复（N04 第三段）
)

// 接管工单种类与状态（与 0034 的 CHECK 约束逐字一致）。
const (
	takeoverKindForced        = "FORCED"     // 强制接管：创建时需双人确认
	takeoverKindAssist        = "ASSIST"     // 常规协助接管：单人实名
	takeoverKindCargoDrop     = "CARGO_DROP" // 载货取消自动开单（0033 语义）
	takeoverStatePending      = "PENDING"
	takeoverStateAcknowledged = "ACKNOWLEDGED" // 现场已确认（强制恢复前置）
	takeoverStateSettled      = "SETTLED"      // 恢复运行已收尾（只由恢复动作写入）
)

// 接管目标类型（确认令牌 target_kind）。
const (
	takeoverTargetTask     = "TASK"
	takeoverTargetTakeover = "TAKEOVER"
)

// 稳定拒绝码（供 A24/A25 断言，只增不改）。
const (
	refuseTakeoverDisabled      = "TAKEOVER_DISABLED"
	refuseTakeoverNotFound      = "TAKEOVER_NOT_FOUND"
	refuseTakeoverStateConflict = "TAKEOVER_STATE_CONFLICT"
	refuseTakeoverAlreadyOpen   = "TAKEOVER_ALREADY_OPEN"
	refuseTokenNotRequired      = "DUAL_CONFIRMATION_NOT_REQUIRED"
	refuseUnknownTaskAction     = "UNKNOWN_TASK_ACTION"
)

// normalizeTaskAction 把入参动作码归一为七个细码之一（大小写与空白不敏感）。
func normalizeTaskAction(raw string) (string, error) {
	action := strings.ToLower(strings.TrimSpace(raw))
	for _, code := range TaskActionCodes() {
		if action == code {
			return code, nil
		}
	}
	return "", status.Errorf(codes.InvalidArgument,
		"%s: 未知任务动作 %q（取值 task.cancel/task.pause/task.resume/task.reassign/takeover.create/takeover.confirm/takeover.recover）",
		refuseUnknownTaskAction, raw)
}

// requireActionTarget 校验确认令牌的目标存在：错目标在签发时即拒绝，
// 避免“拿到令牌后才发现目标不符”的半截流程。
func (s *Store) requireActionTarget(ctx context.Context, siteID, targetKind, targetID string) error {
	switch targetKind {
	case takeoverTargetTask:
		var exists bool
		if err := s.db.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2)`,
			siteID, targetID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return status.Errorf(codes.NotFound, "TASK_NOT_FOUND: 任务 %s 不存在", targetID)
		}
	case takeoverTargetTakeover:
		var exists bool
		if err := s.db.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM rcs_core.manual_takeovers
			 WHERE site_id=$1 AND takeover_id=$2)`,
			siteID, targetID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return status.Errorf(codes.NotFound, "%s: 接管工单 %s 不存在", refuseTakeoverNotFound, targetID)
		}
	default:
		return status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: targetKind 只接受 TASK 或 TAKEOVER，实际 %q", targetKind)
	}
	return nil
}

// IssueTaskActionToken 签发任务动作的一次性确认令牌（第二操作者调用）。
//
// 只有可能出现双人确认的三个动作码可以签发；其余动作单人实名执行，
// 请求令牌返回 DUAL_CONFIRMATION_NOT_REQUIRED（避免前端误以为“带了令牌就能越过校验”）。
func (s *Service) IssueTaskActionToken(ctx context.Context,
	req *rcsv1.IssueTaskActionTokenRequest) (*rcsv1.TaskActionTokenView, error) {
	action, err := normalizeTaskAction(req.GetAction())
	if err != nil {
		return nil, err
	}
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(), action, true)
	if err != nil {
		return nil, err
	}
	if !requiresActionToken(action) {
		return nil, consoleError(codes.InvalidArgument, refuseTokenNotRequired,
			"该动作单人实名执行，不需要双人确认令牌", nil)
	}
	targetKind := strings.ToUpper(strings.TrimSpace(req.GetTargetKind()))
	if targetKind == "" {
		targetKind = takeoverTargetTask
	}
	targetID := strings.TrimSpace(req.GetTargetId())
	if targetID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 targetId", nil)
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpIngressAccept, principal); err != nil {
		return nil, consoleHAError(err)
	}
	if err := s.store.requireActionTarget(ctx, s.siteID, targetKind, targetID); err != nil {
		return nil, wrapStoreErr(err, "确认令牌目标")
	}
	token, expiresAt, err := s.store.IssueActionConfirmationTokenWithExpiry(ctx, s.siteID,
		action, targetKind, targetID, principal, req.GetContext().GetRequestId())
	if err != nil {
		return nil, wrapStoreErr(err, "确认令牌签发")
	}
	return &rcsv1.TaskActionTokenView{
		Action: action, TargetKind: targetKind, TargetId: targetID,
		ConfirmationToken: token, ExpiresAt: timestamppb.New(expiresAt),
		IssuerPrincipalId: principal,
	}, nil
}

// ApplyTaskAction 是六个任务动作细码的统一写入口（控制台写路由的唯一写通道）。
// 入参 confirmationToken 原样透传到核心校验，本层不做任何令牌判定。
func (s *Service) ApplyTaskAction(ctx context.Context,
	req *rcsv1.ApplyTaskActionRequest) (*rcsv1.TaskActionReply, error) {
	action, err := normalizeTaskAction(req.GetAction())
	if err != nil {
		return nil, err
	}
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(), action, true)
	if err != nil {
		return nil, err
	}
	operationID := strings.TrimSpace(req.GetOperationId())
	if operationID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 operationId", nil)
	}
	reason := strings.TrimSpace(req.GetReason())
	if len([]rune(reason)) > consoleReasonMax {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"reason 超过长度上限", nil)
	}
	taskID := strings.TrimSpace(req.GetTaskId())
	// takeover.confirm / takeover.recover 以工单为目标，taskId 由工单反查。
	if action != consoleActionTakeoverOK && action != consoleActionTakeoverRecover &&
		taskID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 taskId", nil)
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpIngressAccept, principal); err != nil {
		return nil, consoleHAError(err)
	}
	reply, err := s.dispatchTaskAction(ctx, req, action, principal, operationID, reason, taskID)
	if err != nil {
		// 业务拒绝逐条落审计（A25-2：双人确认与越权拒绝可按主体/动作/对象检索）。
		s.recordTaskActionDenied(ctx, req.GetContext().GetRequestId(), principal, action,
			actionObjectKey(taskID, req.GetTakeoverId()), actionObjectType(taskID, req.GetTakeoverId()), err)
		return nil, err
	}
	return reply, nil
}

// dispatchTaskAction 按动作细码分派到既有的核心存储层方法。
func (s *Service) dispatchTaskAction(ctx context.Context, req *rcsv1.ApplyTaskActionRequest,
	action, principal, operationID, reason, taskID string) (*rcsv1.TaskActionReply, error) {
	reply := &rcsv1.TaskActionReply{Action: action, TaskId: taskID}
	switch action {
	case consoleActionTaskCancel, consoleActionTaskPause, consoleActionTaskResume:
		view, err := s.store.ControlTaskWithConfirmation(ctx,
			&rcsv1.ControlTaskRequest{
				Context: req.GetContext(), Actor: req.GetActor(),
				OperationId: operationID, TaskId: taskID, Action: controlActionOf(action),
				ExpectedTaskVersion: req.ExpectedTaskVersion, Reason: reason,
			}, s.siteID, principal, req.GetConfirmationToken())
		if err != nil {
			return nil, wrapStoreErr(err, "任务控制")
		}
		reply.Operation = view
	case consoleActionTaskReassign:
		view, err := s.store.ReassignTask(ctx, s.siteID, taskID, principal,
			req.GetContext().GetRequestId(), operationID, req.GetConfirmationToken())
		if err != nil {
			return nil, wrapStoreErr(err, "腿级改派")
		}
		reply.Operation = view
	case consoleActionTakeoverNew:
		view, err := s.store.CreateTakeover(ctx, TakeoverCreateInput{
			SiteID: s.siteID, TaskID: taskID, PrincipalID: principal,
			RequestID: req.GetContext().GetRequestId(), OperationID: operationID,
			Reason: reason, Forced: req.GetForced(),
			ConfirmationToken: req.GetConfirmationToken(),
		})
		if err != nil {
			return nil, wrapStoreErr(err, "接管工单创建")
		}
		reply.Takeover = view
		reply.TaskId = view.GetTaskId()
	case consoleActionTakeoverOK:
		takeoverID := strings.TrimSpace(req.GetTakeoverId())
		if takeoverID == "" {
			return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 takeoverId", nil)
		}
		view, err := s.store.ConfirmTakeover(ctx, TakeoverConfirmInput{
			SiteID: s.siteID, TakeoverID: takeoverID, PrincipalID: principal,
			RequestID: req.GetContext().GetRequestId(), OperationID: operationID,
			Note: strings.TrimSpace(req.GetConfirmNote()),
		})
		if err != nil {
			return nil, wrapStoreErr(err, "接管工单确认")
		}
		reply.Takeover = view
		reply.TaskId = view.GetTaskId()
	case consoleActionTakeoverRecover:
		takeoverID := strings.TrimSpace(req.GetTakeoverId())
		if takeoverID == "" {
			return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 takeoverId", nil)
		}
		view, err := s.store.RecoverTakeover(ctx, TakeoverRecoverInput{
			SiteID: s.siteID, TakeoverID: takeoverID, PrincipalID: principal,
			RequestID: req.GetContext().GetRequestId(), OperationID: operationID,
			ForceNote: req.GetForceNote(), EvidenceRefs: req.GetEvidenceRefs(),
			ConfirmationToken:   req.GetConfirmationToken(),
			ExpectedTaskVersion: req.ExpectedTaskVersion,
		})
		if err != nil {
			return nil, wrapStoreErr(err, "接管工单强制恢复")
		}
		reply.Takeover = view
		reply.TaskId = view.GetTaskId()
	}
	return reply, nil
}

// actionObjectKey 返回拒绝审计的对象键：优先任务，接管确认退到工单 ID。
// §4.6：object_key 只落裸 ID，对象类型由 detail.objectType 区分。
func actionObjectKey(taskID, takeoverID string) string {
	if id := strings.TrimSpace(takeoverID); id != "" {
		return id
	}
	return taskID
}

// actionObjectType 返回拒绝审计的对象类型（与 actionObjectKey 同口径）。
func actionObjectType(taskID, takeoverID string) string {
	if strings.TrimSpace(takeoverID) != "" {
		return auditObjectTypeTakeover
	}
	if strings.TrimSpace(taskID) != "" {
		return takeoverTargetTask
	}
	return ""
}

// recordTaskActionDenied 尽力登记一次任务动作拒绝审计（结果码取稳定原因码）。
func (s *Service) recordTaskActionDenied(ctx context.Context, requestID, principal,
	action, objectKey, objectType string, err error) {
	result := "denied"
	if st, ok := status.FromError(err); ok {
		reason := st.Message()
		if i := strings.Index(reason, ":"); i > 0 {
			reason = strings.TrimSpace(reason[:i])
		}
		result = "denied:" + reason
	}
	s.recordAudit(ctx, requestID, principal, action, objectKey, result,
		map[string]any{"action": action, "object": objectKey, "objectType": objectType})
}

// controlActionOf 把动作细码映射为 ControlTaskRequest 的动作枚举。
func controlActionOf(action string) rcsv1.ControlTaskRequest_Action {
	switch action {
	case consoleActionTaskCancel:
		return rcsv1.ControlTaskRequest_CANCEL
	case consoleActionTaskPause:
		return rcsv1.ControlTaskRequest_PAUSE
	case consoleActionTaskResume:
		return rcsv1.ControlTaskRequest_RESUME
	}
	return rcsv1.ControlTaskRequest_ACTION_UNSPECIFIED
}

// ---------- 接管工单（N04 第一、二段） ----------

// TakeoverCreateInput 是接管工单创建入参。
type TakeoverCreateInput struct {
	SiteID            string
	TaskID            string
	PrincipalID       string
	RequestID         string
	OperationID       string
	Reason            string
	Forced            bool
	ConfirmationToken string
}

// TakeoverConfirmInput 是接管工单现场确认入参。
type TakeoverConfirmInput struct {
	SiteID      string
	TakeoverID  string
	PrincipalID string
	RequestID   string
	OperationID string
	Note        string
}

// CreateTakeover 创建人工接管工单（N04 第一段）。
//
// 只写工单、幂等台账与审计：**不改任务状态、不写预约、不发物理动作**。
// 强制接管（forced=true）必须携带有效双人确认令牌，目标为任务本身。
func (s *Store) CreateTakeover(ctx context.Context,
	in TakeoverCreateInput) (*rcsv1.TakeoverView, error) {
	if in.OperationID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if in.TaskID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 taskId")
	}
	if !s.controlEnabled() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 站点未启用在途控制（RCS_D23_CONTROL_MODE），接管工单不可用", refuseTakeoverDisabled)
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
	// 幂等：同 (站点, 动作, operationId) 返回既有工单。
	if takeoverID, found, err := lookupConsoleOperationTx(ctx, tx, in.SiteID,
		consoleActionTakeoverNew, in.OperationID); err != nil {
		return nil, err
	} else if found {
		return loadTakeoverViewTx(ctx, tx, in.SiteID, takeoverID)
	}
	if err := s.requireTaskActionGrant(ctx, in.SiteID, in.PrincipalID,
		consoleActionTakeoverNew); err != nil {
		return nil, err
	}
	r, err := lockControlTask(ctx, tx, in.SiteID, in.TaskID)
	if err != nil {
		return nil, err
	}
	before := rcsv1.TaskState(r.state)
	if terminalState(before) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 终态任务不可创建接管工单", refuseStateConflict)
	}
	kind := takeoverKindAssist
	var dual *dualConfirmConsumption
	if in.Forced {
		// 强制接管：第二操作者签发的令牌绑定到该任务本身。
		consumed, err := s.requireDualConfirmTx(ctx, tx, in.SiteID, consoleActionTakeoverNew,
			takeoverTargetTask, in.TaskID, in.PrincipalID, in.ConfirmationToken)
		if err != nil {
			return nil, err
		}
		dual = consumed
		kind = takeoverKindForced
	}
	// 同一任务同时只允许一张未收尾的**控制台**工单（0035 起为
	// manual_takeovers_open_manual_task_uq，这里预判给出稳定码）。
	// CARGO_DROP 由载货取消链路按任务永久唯一开单，与控制台工单不互斥——与
	// 0033/0034 并存期行为一致，合并表不改变开单判定。
	var openID string
	switch err := tx.QueryRow(ctx,
		`SELECT takeover_id FROM rcs_core.manual_takeovers
		 WHERE site_id=$1 AND task_id=$2 AND state IN ('PENDING','ACKNOWLEDGED')
		   AND kind IN ('FORCED','ASSIST')`,
		in.SiteID, in.TaskID).Scan(&openID); err {
	case nil:
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 任务已有未收尾接管工单 %s", refuseTakeoverAlreadyOpen, openID)
	case store.ErrNoRows:
	default:
		return nil, err
	}
	takeoverID := newID()
	// 冻结起算点取数据库 created_at（§4.3：超时判定以工单 created_at 为起点）。
	var createdAt time.Time
	if err := tx.QueryRow(ctx,
		`INSERT INTO rcs_core.manual_takeovers
		 (takeover_id, site_id, task_id, kind, forced, state, reason, created_by, operation_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 RETURNING created_at`,
		takeoverID, in.SiteID, in.TaskID, kind, in.Forced, takeoverStatePending,
		in.Reason, in.PrincipalID, in.OperationID).Scan(&createdAt); err != nil {
		return nil, err
	}
	opView := &rcsv1.OperationView{
		OperationId: in.OperationID, TaskId: in.TaskID, State: rcsv1.OperationView_ACCEPTED,
		Task: &rcsv1.TaskView{
			TaskId: in.TaskID, ExternalTaskId: r.externalID,
			TaskVersion: uint64(r.version), State: before, UpdatedAt: timestamppb.Now(),
		},
		Reason: &rcsv1.Issue{Message: "已创建接管工单 " + takeoverID + "，等待现场确认"},
	}
	// §4.6 审计：两段都只写工单与审计；本段只登记，不改任务状态（前后一致）。
	detail := takeoverAuditDetail{
		Action: consoleActionTakeoverNew, ObjectType: auditObjectTypeTakeover,
		TakeoverID: takeoverID, TaskID: in.TaskID,
		Kind: kind, Forced: in.Forced, StateBefore: "", StateAfter: takeoverStatePending,
		TaskStateBefore: taskStateName(int32(before)), TaskStateAfter: taskStateName(int32(before)),
		DegradedChecks: []string{}, EvidenceRefs: []string{},
		At: time.Now().UTC().Format(time.RFC3339),
	}
	if dual != nil {
		detail.DualConfirmIssuer = &dual.Issuer
		detail.DualConfirmIssuedAt = &dual.IssuedAt
		detail.DualConfirmExpiresAt = &dual.ExpiresAt
		detail.DualConfirmAttempts = intPtr(dual.Attempts)
	}
	if in.Forced {
		// FORCED 建单即冻结整任务派发，冻结起点即工单创建时刻。
		detail.FreezeFrom = &createdAt
	}
	if err := writeTakeoverLedgersTx(ctx, tx, in.SiteID, in.PrincipalID, in.RequestID,
		consoleActionTakeoverNew, in.OperationID, takeoverID, controlActionTakeoverCreate,
		opView, detail); err != nil {
		return nil, err
	}
	view, err := loadTakeoverViewTx(ctx, tx, in.SiteID, takeoverID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.logger().Info("takeover created", "siteId", in.SiteID, "taskId", in.TaskID,
		"takeoverId", takeoverID, "forced", in.Forced)
	return view, nil
}

// ConfirmTakeover 现场确认接管工单（N04 第二段）：实名 + 审计，不改任务状态、
// 不产生物理动作；第三段“恢复运行”复用 task.resume（六项校验照旧）。
func (s *Store) ConfirmTakeover(ctx context.Context,
	in TakeoverConfirmInput) (*rcsv1.TakeoverView, error) {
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
	if _, found, err := lookupConsoleOperationTx(ctx, tx, in.SiteID,
		consoleActionTakeoverOK, in.OperationID); err != nil {
		return nil, err
	} else if found {
		// 幂等重放：按 operationId 取回同一工单。
		ref, err := consoleOperationRef(ctx, tx, in.SiteID,
			consoleActionTakeoverOK, in.OperationID)
		if err != nil {
			return nil, err
		}
		return loadTakeoverViewTx(ctx, tx, in.SiteID, ref)
	}
	if err := s.requireTaskActionGrant(ctx, in.SiteID, in.PrincipalID,
		consoleActionTakeoverOK); err != nil {
		return nil, err
	}
	var (
		taskID, state, kind string
		createdAt, dbNow    time.Time
	)
	// now() 取数据库时间：冻结窗口与超时判定同源（§4.3 起算点为工单 created_at）。
	err = tx.QueryRow(ctx,
		`SELECT task_id, state, kind, created_at, now() FROM rcs_core.manual_takeovers
		 WHERE site_id=$1 AND takeover_id=$2 FOR UPDATE`, in.SiteID, in.TakeoverID).
		Scan(&taskID, &state, &kind, &createdAt, &dbNow)
	if err == store.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "%s: 接管工单 %s 不存在",
			refuseTakeoverNotFound, in.TakeoverID)
	}
	if err != nil {
		return nil, err
	}
	if state != takeoverStatePending {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 接管工单当前状态 %s，只有 PENDING 可确认", refuseTakeoverStateConflict, state)
	}
	// 任务状态只读：确认段不改任务状态（§4.2：PENDING → ACKNOWLEDGED，任务不变）。
	var taskState int64
	if err := tx.QueryRow(ctx,
		`SELECT state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		in.SiteID, taskID).Scan(&taskState); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.manual_takeovers
		 SET state='ACKNOWLEDGED', confirmed_by=$3, confirmed_at=now(),
		     confirm_note=$4, updated_at=now()
		 WHERE site_id=$1 AND takeover_id=$2`,
		in.SiteID, in.TakeoverID, in.PrincipalID, in.Note); err != nil {
		return nil, err
	}
	opView := &rcsv1.OperationView{
		OperationId: in.OperationID, TaskId: taskID, State: rcsv1.OperationView_SUCCEEDED,
		Reason: &rcsv1.Issue{Message: "接管工单 " + in.TakeoverID + " 已现场确认"},
	}
	detail := takeoverAuditDetail{
		Action: consoleActionTakeoverOK, ObjectType: auditObjectTypeTakeover,
		TakeoverID: in.TakeoverID, TaskID: taskID,
		Kind: kind, Forced: kind == takeoverKindForced,
		StateBefore: takeoverStatePending, StateAfter: "ACKNOWLEDGED",
		TaskStateBefore: taskStateName(int32(taskState)),
		TaskStateAfter:  taskStateName(int32(taskState)),
		DegradedChecks:  []string{}, ForceNote: "", EvidenceRefs: []string{},
		At: time.Now().UTC().Format(time.RFC3339),
	}
	if kind == takeoverKindForced {
		// 解冻时点按“任一先到”：确认先到记 CONFIRMED，超时先到记 TIMEOUT，
		// 冻结截止取确认时刻与 created_at+窗口的较早者（不把确认后的时间算进冻结）。
		freezeUntil := createdAt.Add(s.FreezeTimeout())
		reason := freezeEndReasonConfirmed
		to := dbNow
		if !dbNow.Before(freezeUntil) {
			reason, to = freezeEndReasonTimeout, freezeUntil
		}
		detail.FreezeFrom = &createdAt
		detail.FreezeTo = &to
		detail.FreezeEndReason = stringPtr(reason)
	}
	if err := writeTakeoverLedgersTx(ctx, tx, in.SiteID, in.PrincipalID, in.RequestID,
		consoleActionTakeoverOK, in.OperationID, in.TakeoverID, controlActionTakeoverConfirm,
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
	s.logger().Info("takeover confirmed", "siteId", in.SiteID, "takeoverId", in.TakeoverID)
	return view, nil
}

// lookupConsoleOperationTx 查询幂等台账是否已有该操作，返回 result_ref。
func lookupConsoleOperationTx(ctx context.Context, tx store.Tx, siteID, action,
	operationID string) (string, bool, error) {
	var ref string
	err := tx.QueryRow(ctx,
		`SELECT result_ref FROM rcs_core.console_operations
		 WHERE site_id=$1 AND action=$2 AND operation_id=$3`,
		siteID, action, operationID).Scan(&ref)
	switch err {
	case nil:
		return ref, true, nil
	case store.ErrNoRows:
		return "", false, nil
	}
	return "", false, err
}

// consoleOperationRef 读取幂等台账的 result_ref（重放路径专用）。
func consoleOperationRef(ctx context.Context, tx store.Tx, siteID, action,
	operationID string) (string, error) {
	ref, found, err := lookupConsoleOperationTx(ctx, tx, siteID, action, operationID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", status.Errorf(codes.Internal, "STORE_RESULT_UNKNOWN: 幂等台账缺失 %s", operationID)
	}
	return ref, nil
}

// writeTakeoverLedgersTx 在同一事务内写幂等台账（console_operations）、控制操作台账
// （operations）与审计（§4.6 固定字段集），三步不可拆开提交。
func writeTakeoverLedgersTx(ctx context.Context, tx store.Tx, siteID, principalID,
	requestID, action, operationID, takeoverID string, ledgerAction int32,
	opView *rcsv1.OperationView, detail takeoverAuditDetail) error {
	sum := sha256.Sum256([]byte(action + "|" + operationID + "|" + takeoverID))
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.console_operations
		 (site_id, action, operation_id, request_digest, result_ref, principal_id)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		siteID, action, operationID, hex.EncodeToString(sum[:]), takeoverID,
		principalID); err != nil {
		return err
	}
	opJSON, err := json.Marshal(opView)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.operations (operation_id, site_id, task_id, action, state, reason)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		operationID, siteID, opView.GetTaskId(), ledgerAction,
		opView.GetState().String(), string(opJSON)); err != nil {
		return err
	}
	return recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId: requestID, PrincipalId: principalID, Action: action,
		ObjectKey: takeoverID, Result: auditResultOK, Detail: detail.marshal(),
	})
}

// loadTakeoverViewTx 读取接管工单视图（同一事务内可见）。
func loadTakeoverViewTx(ctx context.Context, tx store.Tx, siteID,
	takeoverID string) (*rcsv1.TakeoverView, error) {
	var (
		view                 rcsv1.TakeoverView
		confirmedBy, cargoID *string
		positionNode         *string
		note                 string
		createdAt, updatedAt time.Time
	)
	err := tx.QueryRow(ctx,
		`SELECT takeover_id, task_id, kind, state, forced, reason, created_by,
		        confirmed_by, confirm_note, cargo_id, position_node,
		        created_at, updated_at
		 FROM rcs_core.manual_takeovers WHERE site_id=$1 AND takeover_id=$2`,
		siteID, takeoverID).
		Scan(&view.TakeoverId, &view.TaskId, &view.Kind, &view.State, &view.Forced,
			&view.Reason, &view.CreatedBy, &confirmedBy, &note, &cargoID, &positionNode,
			&createdAt, &updatedAt)
	if err == store.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "%s: 接管工单 %s 不存在",
			refuseTakeoverNotFound, takeoverID)
	}
	if err != nil {
		return nil, err
	}
	view.ConfirmNote = note
	view.CargoId = derefOrEmpty(cargoID)
	view.PositionNode = derefOrEmpty(positionNode)
	view.ConfirmedBy = derefOrEmpty(confirmedBy)
	view.CreatedAt = timestamppb.New(createdAt)
	view.UpdatedAt = timestamppb.New(updatedAt)
	return &view, nil
}
