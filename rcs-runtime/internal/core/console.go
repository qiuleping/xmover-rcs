package core

// 控制台处置服务实现（22 控制台处置与权限契约，Q9–Q12）。
//
//   - Q10：所有方法先校验站点与链路角色，再按动作码查询 console_grants
//     （站点级授权行）；读方法允许 wms/ops，写方法只允许 wms；授权缺失、
//     查询失败或动作码未登记一律 fail-closed 拒绝。
//   - Q9：预览只读并签发一次性确认令牌；确认重投复用原 ReqId/ReqTime/Payload，
//     只把 Outbox 行置回可领取状态，不直连 WMS。
//   - Q11：证据查询只读并默认脱敏；导出异步生成，创建/完成/下载分别审计。
//   - Q12：只申请重新评估派发门禁，异步只读复核，不强制派发、不改写证据。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// 控制台动作码（22 契约 §3.2）：授权键、审计 action 与拒绝审计的动作码。
const (
	consoleActionCallbackRead             = "callback.read"
	consoleActionCallbackResend           = "callback.resend"
	consoleActionEvidenceRead             = "evidence.read"
	consoleActionEvidenceExport           = "evidence.export"
	consoleActionDispatchReevaluationRead = "dispatch.reevaluation.read"
	consoleActionDispatchReevaluate       = "dispatch.reevaluate"
)

// 控制台参数（22 契约 §4–§6）。
const (
	consoleOperationTTL        = 30 * 24 * time.Hour // 幂等台账保留
	consoleConfirmationTTL     = 5 * time.Minute     // 确认令牌有效期
	consolePreviewInterval     = time.Second         // 预览限频（principal + event）
	consoleReevaluationPending = 5 * time.Minute     // PENDING 未开始转 EXPIRED
	consoleReevaluationCooling = 30 * time.Second    // 决策后冷却
	consoleReevaluationKeep    = 30 * 24 * time.Hour // 复核记录保留
	consoleExportArtifactTTL   = 24 * time.Hour      // 制品保留
	consoleExportStateKeep     = 7 * 24 * time.Hour  // 导出状态保留
	consoleExportMaxRows       = 200000
	consoleExportConcurrent    = 2
	consoleMaxRange            = 31 * 24 * time.Hour
	consoleDefaultRange        = 24 * time.Hour
	consoleReasonMin           = 4
	consoleReasonMax           = 512
)

// consoleActions 是动作码白名单（未登记动作一律拒绝）。
var consoleActions = map[string]bool{
	consoleActionCallbackRead:             true,
	consoleActionCallbackResend:           true,
	consoleActionEvidenceRead:             true,
	consoleActionEvidenceExport:           true,
	consoleActionDispatchReevaluationRead: true,
	consoleActionDispatchReevaluate:       true,
	// D22 运营态势只读（V1.1「运营只读版」）。
	consoleActionTaskRead:   true,
	consoleActionFleetRead:  true,
	consoleActionAlarmRead:  true,
	consoleActionSystemRead: true,
	// D-06：生产态势敏感字段（仅运维授权）。
	consoleActionSystemReadSensitive: true,
	// D23/D24 任务在途控制七细码（写入口仅限控制台令牌；双人确认只限四类）。
	consoleActionTaskCancel:      true,
	consoleActionTaskPause:       true,
	consoleActionTaskResume:      true,
	consoleActionTaskReassign:    true,
	consoleActionTakeoverNew:     true,
	consoleActionTakeoverOK:      true,
	consoleActionTakeoverRecover: true,
	// D18/L-01 降级授权授予与撤销：高风险显式授权，不进入默认集合。
	consoleActionDegradeGrant:  true,
	consoleActionDegradeRevoke: true,
}

// optionalEpoch 返回请求上下文声明的站点代次（缺省 nil，由站点策略判定）。
func optionalEpoch(reqCtx *rcsv1.RequestContext) *uint64 {
	if reqCtx == nil || reqCtx.DispatchEpoch == nil {
		return nil
	}
	v := reqCtx.GetDispatchEpoch()
	return &v
}

// consoleError 构造携带稳定 reason 与可选 retryAfterMs 的业务错误。
func consoleError(code codes.Code, reason, message string, retryAfterMs *uint32) error {
	st := status.New(code, reason+": "+message)
	detail := &rcsv1.ErrorDetail{Reason: reason}
	if retryAfterMs != nil {
		detail.RetryAfterMs = retryAfterMs
	}
	withDetail, err := st.WithDetails(detail)
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// consoleAuthorize 执行站点、链路角色与动作授权校验（fail-closed）。
func (s *Service) consoleAuthorize(ctx context.Context, reqCtx *rcsv1.RequestContext,
	actor *rcsv1.BusinessActor, action string, write bool) (string, error) {
	if err := s.checkSite(ctx, reqCtx, actor); err != nil {
		return "", err
	}
	if write {
		if err := s.checkPeerRole(ctx, roleWMS); err != nil {
			return "", err
		}
	} else if err := s.checkPeerRole(ctx, roleWMS, roleOps); err != nil {
		return "", err
	}
	principal := strings.TrimSpace(actor.GetPrincipalId())
	if principal == "" {
		return "", consoleError(codes.Unauthenticated, "UNAUTHORIZED",
			"缺少已认证操作者身份", nil)
	}
	if !consoleActions[action] {
		return "", consoleError(codes.PermissionDenied, "ACTION_ACCESS_DENIED",
			"动作码未登记", nil)
	}
	allowed, err := s.store.HasConsoleGrant(ctx, s.siteID, principal, action)
	if err != nil {
		// 授权表不可读是瞬时可重试故障：不放行（fail-closed），但返回 503
		// AUTH_STORE_UNAVAILABLE 而不是 403，避免把基础设施故障误报成无权限。
		s.logger.Warn("console grant lookup failed", "action", action, "error", err)
		return "", consoleError(codes.Unavailable, "AUTH_STORE_UNAVAILABLE",
			"授权存储不可读，请稍后重试", nil)
	}
	if !allowed {
		s.recordConsoleDenied(ctx, reqCtx, principal, action, reqCtxObject(reqCtx),
			map[string]any{"action": action})
		return "", consoleError(codes.PermissionDenied, "ACTION_ACCESS_DENIED",
			"缺少 "+action+" 授权", nil)
	}
	return principal, nil
}

// recordConsoleDenied 尽力登记拒绝审计（不改变拒绝结果）。
func (s *Service) recordConsoleDenied(ctx context.Context, reqCtx *rcsv1.RequestContext,
	principal, action, objectKey string, detail map[string]any) {
	s.recordAudit(ctx, reqCtx.GetRequestId(), principal, action, objectKey,
		"denied:ACTION_ACCESS_DENIED", detail)
}

// ---------- Q9 回传重投 ----------

// PreviewCallbackResend 校验可重投性并签发一次性确认令牌（只读，不修改 Outbox）。
func (s *Service) PreviewCallbackResend(ctx context.Context,
	req *rcsv1.PreviewCallbackResendRequest) (*rcsv1.CallbackResendPreview, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionCallbackResend, true)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleResend, principal); err != nil {
		return nil, consoleHAError(err)
	}
	eventID := strings.TrimSpace(req.GetEventId())
	if eventID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 eventId", nil)
	}
	destination := strings.TrimSpace(req.GetDestinationId())
	if destination == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 destinationId", nil)
	}
	if retry := consolePreviewAllow(principal, eventID); retry > 0 {
		ms := uint32(retry.Milliseconds())
		return nil, consoleError(codes.ResourceExhausted, "BACKPRESSURE", "预览过于频繁", &ms)
	}
	ev, err := s.store.loadOutboxEvent(ctx, s.store.db, s.siteID, eventID)
	if err != nil {
		return nil, wrapStoreErr(err, "回传事件查询")
	}
	if ev == nil {
		return nil, consoleError(codes.NotFound, "CALLBACK_EVENT_NOT_FOUND", "事件不存在", nil)
	}
	if ev.DestinationID != destination {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"destinationId 与事件原目的端不一致", nil)
	}
	meta := parseCallbackEvent(ev)
	preview := &rcsv1.CallbackResendPreview{
		EventId: ev.EventKey, DestinationId: ev.DestinationID, TaskId: meta.TaskID,
		ExternalTaskId: meta.ExternalTaskID, EventType: meta.EventType,
		ReqId: ev.EventKey, ReqTime: meta.ReqTime,
		PayloadDigest: payloadDigest(ev.PayloadText), Status: outboxStatusName(ev.Status),
		DeliveryAttempt: uint32(ev.DeliveryAttempt), ManualResendCount: uint32(ev.ManualResendCount),
		LastHttpStatus: optionalUint32(ev.LastHTTPStatus), LastErrorCode: ev.LastErrorCode,
	}
	blockReason, blockingID := s.resendBlock(ctx, ev)
	if blockReason != "" {
		preview.Resendable = false
		preview.BlockReason = blockReason
		preview.BlockingEventId = blockingID
		s.recordConsoleDenied(ctx, req.GetContext(), principal, consoleActionCallbackResend,
			"callback:"+eventID, map[string]any{
				"eventId": eventID, "status": preview.Status,
				"blockReason": blockReason, "blockingEventId": blockingID,
			})
		return preview, nil
	}
	preview.Resendable = true
	token, err := newConfirmationToken()
	if err != nil {
		return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 生成确认令牌失败")
	}
	expiresAt := time.Now().UTC().Add(consoleConfirmationTTL)
	if _, err := s.store.issueConfirmationToken(ctx, s.siteID, ev, meta, principal,
		token, expiresAt); err != nil {
		return nil, wrapStoreErr(err, "签发确认令牌")
	}
	preview.ConfirmationToken = token
	preview.ConfirmationExpiresAt = timestamppb.New(expiresAt)
	return preview, nil
}

// resendBlock 判定当前事件是否可重投，返回阻断原因与顺序阻塞事件。
func (s *Service) resendBlock(ctx context.Context, ev *outboxEvent) (string, string) {
	switch ev.Status {
	case "delivered":
		return "CALLBACK_ALREADY_DELIVERED", ""
	case "claimed":
		if ev.LeaseExpiresAt != nil && ev.LeaseExpiresAt.After(time.Now().UTC()) {
			return "CALLBACK_LEASE_ACTIVE", ""
		}
	}
	blocking, err := orderConflictEvent(ctx, s.store.db, s.siteID, ev)
	if err != nil {
		return "CALLBACK_RESEND_CONFLICT", ""
	}
	if blocking != "" {
		return "CALLBACK_ORDER_CONFLICT", blocking
	}
	return "", ""
}

// ResendCallbackEvent 原子完成重投：校验令牌/状态/顺序后把事件置回 PENDING。
func (s *Service) ResendCallbackEvent(ctx context.Context,
	req *rcsv1.ResendCallbackEventRequest) (*rcsv1.ResendCallbackEventReply, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionCallbackResend, true)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleResend, principal); err != nil {
		return nil, consoleHAError(err)
	}
	eventID := strings.TrimSpace(req.GetEventId())
	operationID := strings.TrimSpace(req.GetOperationId())
	destination := strings.TrimSpace(req.GetDestinationId())
	reason := strings.TrimSpace(req.GetReason())
	if err := validateOperationID(operationID); err != nil {
		return nil, err
	}
	if err := validateReason(reason); err != nil {
		return nil, err
	}
	if eventID == "" || destination == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 eventId 或 destinationId", nil)
	}
	digest := resendRequestDigest(eventID, destination, req.ExpectedDeliveryAttempt)

	tx, err := s.store.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.store.recheckEpochTx(ctx, tx, s.siteID); err != nil {
		return nil, err
	}
	if err := s.store.requireLeaseTx(ctx, tx, s.siteID); err != nil {
		return nil, err
	}
	op, err := lockConsoleOperation(ctx, tx, s.siteID, consoleActionCallbackResend, operationID)
	if err != nil {
		return nil, err
	}
	if op != nil {
		if op.Digest != digest {
			return nil, consoleError(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT",
				"同 operationId 业务参数不同", nil)
		}
		// 幂等重放：返回原 resendId 与当前事件状态（可能已前进）。
		return s.replayResend(ctx, tx, operationID, req.GetContext().GetRequestId(), op.ResultRef)
	}

	if strings.TrimSpace(req.GetConfirmationToken()) == "" {
		return nil, consoleError(codes.InvalidArgument, "CONFIRMATION_REQUIRED",
			"缺少确认令牌", nil)
	}
	ev, err := lockOutboxEvent(ctx, tx, s.siteID, eventID)
	if err != nil {
		return nil, err
	}
	if ev == nil {
		return nil, consoleError(codes.NotFound, "CALLBACK_EVENT_NOT_FOUND", "事件不存在", nil)
	}
	if ev.DestinationID != destination {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"destinationId 与事件原目的端不一致", nil)
	}
	// 顺序与状态校验先于令牌消费，避免无谓作废确认令牌。
	if ev.Status == "delivered" {
		return nil, consoleError(codes.FailedPrecondition, "CALLBACK_ALREADY_DELIVERED",
			"事件已确认送达", nil)
	}
	if ev.Status == "claimed" && ev.LeaseExpiresAt != nil && ev.LeaseExpiresAt.After(time.Now().UTC()) {
		retry := uint32(time.Until(*ev.LeaseExpiresAt).Milliseconds())
		if retry < 1000 {
			retry = 1000
		}
		return nil, consoleError(codes.Aborted, "CALLBACK_LEASE_ACTIVE", "事件正在投递", &retry)
	}
	if req.ExpectedDeliveryAttempt != nil && uint32(ev.DeliveryAttempt) != req.GetExpectedDeliveryAttempt() {
		return nil, consoleError(codes.Aborted, "CALLBACK_RESEND_CONFLICT",
			"尝试号已变化，请重新预览", nil)
	}
	blocking, err := orderConflictEvent(ctx, tx, s.siteID, ev)
	if err != nil {
		return nil, err
	}
	if blocking != "" {
		retry := uint32(0)
		return nil, consoleErrorWithIssue(codes.Aborted, "CALLBACK_ORDER_CONFLICT",
			"存在更新的已投递/领取中事件", "blockingEventId", blocking, &retry)
	}
	token, err := lockConfirmationToken(ctx, tx, s.siteID, req.GetConfirmationToken())
	if err != nil {
		return nil, err
	}
	if token == nil || token.UsedAt != nil {
		return nil, consoleError(codes.Aborted, "CONFIRMATION_STALE",
			"确认令牌无效或已使用，请重新预览", nil)
	}
	if !token.ExpiresAt.After(time.Now().UTC()) {
		return nil, consoleError(codes.Aborted, "CONFIRMATION_EXPIRED",
			"确认令牌已过期，请重新预览", nil)
	}
	if token.EventID != eventID || token.DestinationID != destination ||
		token.Digest != payloadDigest(ev.PayloadText) ||
		token.DeliveryAttempt != ev.DeliveryAttempt || token.PrincipalID != principal {
		return nil, consoleError(codes.Aborted, "CONFIRMATION_STALE",
			"事件状态就摘要已变化，请重新预览", nil)
	}

	resendID := "rsd-" + newID()
	before := outboxStatusName(ev.Status)
	manualCount := ev.ManualResendCount + 1
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.outbox
		 SET status='pending', retry_at=now(), lease_token=NULL, lease_expires_at=NULL,
		     claim_id=NULL, worker_id=NULL, manual_resend_count=manual_resend_count+1
		 WHERE site_id=$1 AND event_key=$2`,
		s.siteID, eventID); err != nil {
		return nil, err
	}
	if err := insertResendOperation(ctx, tx, s.siteID, ev, parseCallbackEvent(ev), resendID,
		operationID, principal, before, "PENDING", manualCount, token.TokenID, reason,
		req.GetContext().GetRequestId()); err != nil {
		if store.Classify(err) == store.ErrClassUnique {
			return nil, consoleError(codes.Aborted, "CONFIRMATION_STALE",
				"确认令牌已被使用，请重新预览", nil)
		}
		return nil, err
	}
	if err := markTokenUsed(ctx, tx, token.TokenID); err != nil {
		return nil, err
	}
	if err := insertConsoleOperation(ctx, tx, s.siteID, consoleActionCallbackResend, operationID,
		digest, resendID, principal); err != nil {
		if store.Classify(err) == store.ErrClassUnique {
			return nil, consoleError(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT",
				"同 operationId 已被并发使用", nil)
		}
		return nil, err
	}
	detail := map[string]any{
		"operationId": operationID, "resendId": resendID, "destinationId": destination,
		"taskId": ev.TaskID, "eventType": parseCallbackEvent(ev).EventType,
		"reqId": ev.EventKey, "payloadDigest": payloadDigest(ev.PayloadText),
		"beforeStatus": before, "afterStatus": "PENDING",
		"deliveryAttempt": ev.DeliveryAttempt, "manualResendCount": manualCount,
		"reason": reason, "confirmationTokenId": token.TokenID[:12],
	}
	if err := recordAuditTx(ctx, tx, s.siteID, &rcsv1.AuditRecord{
		RequestId: req.GetContext().GetRequestId(), PrincipalId: principal,
		Action: consoleActionCallbackResend, ObjectKey: "callback:" + eventID,
		Result: auditResultOK, Detail: consoleDetailJSON(detail),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	meta := parseCallbackEvent(ev)
	return &rcsv1.ResendCallbackEventReply{
		OperationId: operationID, ResendId: resendID, EventId: eventID,
		DestinationId: destination, Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
		Status: "PENDING", DeliveryAttempt: uint32(ev.DeliveryAttempt),
		ManualResendCount: uint32(manualCount), NextAttemptAt: timestamppb.Now(),
		ReqId: ev.EventKey, ReqTime: meta.ReqTime,
		PayloadDigest: payloadDigest(ev.PayloadText),
		RequestId:     req.GetContext().GetRequestId(),
	}, nil
}

// replayResend 返回幂等重放结果（当前事件状态）。
func (s *Service) replayResend(ctx context.Context, q store.Querier,
	operationID, requestID, resendID string) (*rcsv1.ResendCallbackEventReply, error) {
	op, err := s.store.getResendOperation(ctx, q, s.siteID, resendID)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 重投记录缺失")
	}
	ev, err := s.store.loadOutboxEvent(ctx, q, s.siteID, op.EventID)
	if err != nil {
		return nil, err
	}
	reply := &rcsv1.ResendCallbackEventReply{
		OperationId: operationID, ResendId: op.ResendID, EventId: op.EventID,
		DestinationId: op.DestinationID, Disposition: rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED,
		ReqId: op.EventID, PayloadDigest: op.PayloadDigest, RequestId: requestID,
	}
	if ev != nil {
		meta := parseCallbackEvent(ev)
		reply.Status = outboxStatusName(ev.Status)
		reply.DeliveryAttempt = uint32(ev.DeliveryAttempt)
		reply.ManualResendCount = uint32(ev.ManualResendCount)
		reply.NextAttemptAt = tsOrNil(timeOf(ev.RetryAt))
		reply.ReqId = ev.EventKey
		reply.ReqTime = meta.ReqTime
		reply.PayloadDigest = payloadDigest(ev.PayloadText)
	}
	return reply, nil
}

// ---------- Q9/Q11 回传事件查询 ----------

// ListCallbackEvents 分页查询回传事件。
func (s *Service) ListCallbackEvents(ctx context.Context,
	req *rcsv1.ListCallbackEventsRequest) (*rcsv1.ListCallbackEventsReply, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionCallbackRead, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleRead, principal); err != nil {
		return nil, consoleHAError(err)
	}
	rep, err := s.store.listCallbackEvents(ctx, s.siteID, req)
	return rep, wrapStoreErr(err, "回传事件查询")
}

// GetCallbackEvent 查询单事件详情并返回脱敏后的原报文快照。
func (s *Service) GetCallbackEvent(ctx context.Context,
	req *rcsv1.GetCallbackEventRequest) (*rcsv1.CallbackEventDetail, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionCallbackRead, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleRead, principal); err != nil {
		return nil, consoleHAError(err)
	}
	eventID := strings.TrimSpace(req.GetEventId())
	if eventID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 eventId", nil)
	}
	ev, err := s.store.loadOutboxEvent(ctx, s.store.db, s.siteID, eventID)
	if err != nil {
		return nil, wrapStoreErr(err, "回传事件查询")
	}
	if ev == nil {
		return nil, consoleError(codes.NotFound, "CALLBACK_EVENT_NOT_FOUND", "事件不存在", nil)
	}
	payload, masked := sanitizePayload(ev.Payload)
	return &rcsv1.CallbackEventDetail{
		Event: callbackEventView(ev), PayloadJson: payload, MaskedFields: masked,
	}, nil
}

// ---------- Q11 证据查询 ----------

// ListHandoverEvidence 分页查询交接明细。
func (s *Service) ListHandoverEvidence(ctx context.Context,
	req *rcsv1.ListHandoverEvidenceRequest) (*rcsv1.ListHandoverEvidenceReply, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionEvidenceRead, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleRead, principal); err != nil {
		return nil, consoleHAError(err)
	}
	if err := validateEvidenceRange(req.GetFrom().AsTime(), req.GetTo().AsTime(),
		req.GetFrom() != nil, req.GetTo() != nil); err != nil {
		return nil, err
	}
	rep, err := s.store.listHandoverEvidence(ctx, s.siteID, req)
	if rep != nil {
		// maskedFields 按本次结果实际发生的脱敏计算（无载具号则为空）。
		for _, item := range rep.GetItems() {
			if len(item.GetCarrierNosMasked()) > 0 {
				rep.MaskedFields = []string{"carrierNos"}
				break
			}
		}
	}
	return rep, wrapStoreErr(err, "交接证据查询")
}

// GetHandoverEvidence 读取单条交接详情。
func (s *Service) GetHandoverEvidence(ctx context.Context,
	req *rcsv1.GetHandoverEvidenceRequest) (*rcsv1.HandoverEvidence, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionEvidenceRead, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleRead, principal); err != nil {
		return nil, consoleHAError(err)
	}
	handoverID := strings.TrimSpace(req.GetHandoverId())
	if handoverID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 handoverId", nil)
	}
	view, err := s.store.getHandoverEvidence(ctx, s.siteID, handoverID)
	return view, wrapStoreErr(err, "交接证据查询")
}

// ListCommandEvidence 分页查询命令执行证据。
func (s *Service) ListCommandEvidence(ctx context.Context,
	req *rcsv1.ListCommandEvidenceRequest) (*rcsv1.ListCommandEvidenceReply, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionEvidenceRead, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleRead, principal); err != nil {
		return nil, consoleHAError(err)
	}
	if err := validateEvidenceRange(req.GetFrom().AsTime(), req.GetTo().AsTime(),
		req.GetFrom() != nil, req.GetTo() != nil); err != nil {
		return nil, err
	}
	rep, err := s.store.listCommandEvidence(ctx, s.siteID, req)
	return rep, wrapStoreErr(err, "命令证据查询")
}

// ---------- Q11 证据导出 ----------

// evidenceExportFilters 是导出筛选条件（kind/format 不参与存储键）。
type evidenceExportFilters struct {
	TaskID        string `json:"taskId,omitempty"`
	DestinationID string `json:"destinationId,omitempty"`
	Status        string `json:"status,omitempty"`
	Outcome       string `json:"outcome,omitempty"`
	DeviceID      string `json:"deviceId,omitempty"`
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
}

// CreateEvidenceExport 受理导出申请（202 语义），异步生成制品。
func (s *Service) CreateEvidenceExport(ctx context.Context,
	req *rcsv1.CreateEvidenceExportRequest) (*rcsv1.EvidenceExportView, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionEvidenceExport, true)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleExport, principal); err != nil {
		return nil, consoleHAError(err)
	}
	operationID := strings.TrimSpace(req.GetOperationId())
	kind := strings.ToUpper(strings.TrimSpace(req.GetKind()))
	format := strings.ToUpper(strings.TrimSpace(req.GetFormat()))
	reason := strings.TrimSpace(req.GetReason())
	if err := validateOperationID(operationID); err != nil {
		return nil, err
	}
	if err := validateReason(reason); err != nil {
		return nil, err
	}
	if kind != "HANDOVER" && kind != "COMMAND" && kind != "CALLBACK" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "kind 非法", nil)
	}
	if format != "JSONL" && format != "CSV" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "format 非法", nil)
	}
	filters, err := buildExportFilters(kind, req)
	if err != nil {
		return nil, err
	}
	if err := validateEvidenceRange(req.GetFrom().AsTime(), req.GetTo().AsTime(),
		req.GetFrom() != nil, req.GetTo() != nil); err != nil {
		return nil, err
	}
	filtersJSON, _ := json.Marshal(filters)
	// 幂等摘要只看显式业务筛选，不含服务端补的默认时间与时间戳。
	explicitFrom, explicitTo := "", ""
	if req.GetFrom() != nil {
		explicitFrom = req.GetFrom().AsTime().UTC().Format(time.RFC3339Nano)
	}
	if req.GetTo() != nil {
		explicitTo = req.GetTo().AsTime().UTC().Format(time.RFC3339Nano)
	}
	requestDigest := consoleDigest(operationID, kind, format, filters.TaskID,
		filters.DestinationID, filters.Status, filters.Outcome, filters.DeviceID,
		explicitFrom, explicitTo)
	digest := filterDigest(kind, format, map[string]any{
		"taskId": filters.TaskID, "destinationId": filters.DestinationID,
		"status": filters.Status, "outcome": filters.Outcome, "deviceId": filters.DeviceID,
		"from": filters.From, "to": filters.To,
	})

	tx, err := s.store.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.store.recheckEpochTx(ctx, tx, s.siteID); err != nil {
		return nil, err
	}
	if err := s.store.requireLeaseTx(ctx, tx, s.siteID); err != nil {
		return nil, err
	}
	// 站点级临界区：并发上限的“计数 + 插入”必须串行，否则并发请求会各自
	// 看到未提交的旧计数而全部受理（22 契约 §5.5 单站点最多 2 个活跃导出）。
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-console-export:'||$1))`, s.siteID); err != nil {
		return nil, err
	}
	op, err := lockConsoleOperation(ctx, tx, s.siteID, consoleActionEvidenceExport, operationID)
	if err != nil {
		return nil, err
	}
	if op != nil {
		if op.Digest != requestDigest {
			return nil, consoleError(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT",
				"同 operationId 筛选条件不同", nil)
		}
		row, err := s.store.getEvidenceExport(ctx, s.siteID, op.ResultRef)
		if err != nil {
			return nil, err
		}
		view := evidenceExportView(row)
		view.Disposition = rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED
		return view, nil
	}
	// 并发限额：每站点同时最多 2 个 QUEUED/RUNNING 导出。
	var active int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.evidence_exports
		 WHERE site_id=$1 AND state IN ('QUEUED','RUNNING')`, s.siteID).Scan(&active); err != nil {
		return nil, err
	}
	from, to, err := exportTimeRange(*filters)
	if err != nil {
		return nil, fmt.Errorf("筛选时间非法: %w", err)
	}
	estimated, err := s.store.countExportRows(ctx, tx, s.siteID, kind, *filters, from, to)
	if err != nil {
		return nil, err
	}
	if estimated > consoleExportMaxRows {
		return nil, consoleError(codes.InvalidArgument, "EXPORT_TOO_LARGE",
			"导出行数超过上限，请缩小筛选范围", nil)
	}
	if active >= consoleExportConcurrent {
		retry := uint32(2000)
		return nil, consoleError(codes.ResourceExhausted, "BACKPRESSURE", "导出并发已满", &retry)
	}
	exportID := "exp-" + newID()
	expiresAt := time.Now().UTC().Add(consoleExportArtifactTTL)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.evidence_exports
		 (export_id, site_id, operation_id, principal_id, request_id, kind, format,
		  filters, filters_digest, reason, state, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'QUEUED',$11)`,
		exportID, s.siteID, operationID, principal, req.GetContext().GetRequestId(),
		kind, format, filtersJSON, digest, reason, expiresAt); err != nil {
		return nil, err
	}
	if err := insertConsoleOperation(ctx, tx, s.siteID, consoleActionEvidenceExport, operationID,
		requestDigest, exportID, principal); err != nil {
		if store.Classify(err) == store.ErrClassUnique {
			return nil, consoleError(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT",
				"同 operationId 已被并发使用", nil)
		}
		return nil, err
	}
	if err := recordAuditTx(ctx, tx, s.siteID, &rcsv1.AuditRecord{
		RequestId: req.GetContext().GetRequestId(), PrincipalId: principal,
		Action: consoleActionEvidenceExport, ObjectKey: "export:" + exportID,
		Result: auditResultOK, Detail: consoleDetailJSON(map[string]any{
			"operationId": operationID, "kind": kind, "format": format,
			"filtersDigest": digest, "reason": reason, "rowLimit": consoleExportMaxRows,
		}),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	row, err := s.store.getEvidenceExport(ctx, s.siteID, exportID)
	if err != nil {
		return nil, err
	}
	view := evidenceExportView(row)
	view.Disposition = rcsv1.SubmissionDisposition_SUBMISSION_CREATED
	return view, nil
}

// buildExportFilters 校验并构造筛选条件（未知/不适用键拒绝）。
func buildExportFilters(kind string, req *rcsv1.CreateEvidenceExportRequest) (*evidenceExportFilters, error) {
	filters := &evidenceExportFilters{
		TaskID: strings.TrimSpace(req.GetTaskId()),
	}
	from, to := req.GetFrom().AsTime(), req.GetTo().AsTime()
	if req.GetFrom() == nil {
		from = time.Now().UTC().Add(-consoleDefaultRange)
	}
	if req.GetTo() == nil {
		to = time.Now().UTC()
	}
	filters.From = from.UTC().Format(time.RFC3339Nano)
	filters.To = to.UTC().Format(time.RFC3339Nano)
	switch kind {
	case "HANDOVER":
		if req.GetDestinationId() != "" || req.GetStatus() != "" || req.GetDeviceId() != "" {
			return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
				"HANDOVER 导出不支持 destinationId/status/deviceId", nil)
		}
		filters.Outcome = strings.ToUpper(strings.TrimSpace(req.GetOutcome()))
		if filters.Outcome != "" {
			if _, ok := handoverOutcomeValue(filters.Outcome); !ok {
				return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "outcome 非法", nil)
			}
		}
	case "COMMAND":
		if req.GetDestinationId() != "" || req.GetStatus() != "" || req.GetOutcome() != "" {
			return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
				"COMMAND 导出不支持 destinationId/status/outcome", nil)
		}
		filters.DeviceID = strings.TrimSpace(req.GetDeviceId())
	case "CALLBACK":
		if req.GetOutcome() != "" || req.GetDeviceId() != "" {
			return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
				"CALLBACK 导出不支持 outcome/deviceId", nil)
		}
		filters.DestinationID = strings.TrimSpace(req.GetDestinationId())
		filters.Status = strings.ToUpper(strings.TrimSpace(req.GetStatus()))
		if filters.Status != "" {
			if _, ok := outboxDBStatus(filters.Status); !ok {
				return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "status 非法", nil)
			}
		}
	}
	return filters, nil
}

// GetEvidenceExport 查询导出状态（不返回制品内容）。
func (s *Service) GetEvidenceExport(ctx context.Context,
	req *rcsv1.GetEvidenceExportRequest) (*rcsv1.EvidenceExportView, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionEvidenceExport, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleExport, principal); err != nil {
		return nil, consoleHAError(err)
	}
	exportID := strings.TrimSpace(req.GetExportId())
	if exportID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 exportId", nil)
	}
	row, err := s.store.getEvidenceExport(ctx, s.siteID, exportID)
	if err != nil {
		return nil, wrapStoreErr(err, "导出查询")
	}
	if row.State == "EXPIRED" ||
		(row.ExpiresAt != nil && row.ExpiresAt.Before(time.Now().UTC())) {
		return nil, consoleError(codes.NotFound, "EXPORT_NOT_FOUND", "导出制品已过期", nil)
	}
	return evidenceExportView(row), nil
}

// DownloadEvidenceExport 流式下发已就绪制品；未就绪 409、过期或制品不可用 404。
func (s *Service) DownloadEvidenceExport(req *rcsv1.DownloadEvidenceExportRequest,
	stream rcsv1.ConsoleOps_DownloadEvidenceExportServer) error {
	ctx := stream.Context()
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionEvidenceExport, false)
	if err != nil {
		return err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleExport, principal); err != nil {
		return err
	}
	exportID := strings.TrimSpace(req.GetExportId())
	row, err := s.store.getEvidenceExport(ctx, s.siteID, exportID)
	if err != nil {
		return wrapStoreErr(err, "导出下载")
	}
	if row.State == "QUEUED" || row.State == "RUNNING" {
		return consoleError(codes.Aborted, "EXPORT_NOT_READY", "导出尚未就绪", nil)
	}
	if row.State != "READY" || len(row.Artifact) == 0 ||
		(row.ExpiresAt != nil && row.ExpiresAt.Before(time.Now().UTC())) {
		return consoleError(codes.NotFound, "EXPORT_NOT_FOUND", "导出制品不可用", nil)
	}
	// 下载前校验制品完整性，损坏时拒绝下发（22 契约 §5.5）。
	actual := "sha256:" + hex.EncodeToString(sha256Bytes(row.Artifact))
	if row.SHA256 == "" || !strings.EqualFold(actual, row.SHA256) {
		return consoleError(codes.Internal, "ARTIFACT_DIGEST_MISMATCH",
			"导出制品校验失败，请重新导出", nil)
	}
	const chunkSize = 1 << 20
	for offset := 0; offset < len(row.Artifact); offset += chunkSize {
		end := offset + chunkSize
		if end > len(row.Artifact) {
			end = len(row.Artifact)
		}
		if err := stream.Send(&rcsv1.EvidenceExportChunk{Data: row.Artifact[offset:end]}); err != nil {
			return err
		}
	}
	// 下载审计独立事务（失败不改变已下发结果）。
	s.recordAudit(ctx, req.GetContext().GetRequestId(), principal,
		"evidence.export.download", "export:"+exportID, auditResultOK, map[string]any{
			"bytesSent": len(row.Artifact), "sha256": row.SHA256,
			"requestId": req.GetContext().GetRequestId(),
		})
	return nil
}

// ---------- Q12 派发门禁复核 ----------

// RequestDispatchReevaluation 受理复核申请（只登记，异步只读复核）。
func (s *Service) RequestDispatchReevaluation(ctx context.Context,
	req *rcsv1.RequestDispatchReevaluationRequest) (*rcsv1.DispatchReevaluationView, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionDispatchReevaluate, true)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleReevaluate, principal); err != nil {
		return nil, consoleHAError(err)
	}
	operationID := strings.TrimSpace(req.GetOperationId())
	reason := strings.TrimSpace(req.GetReason())
	targetType := strings.ToUpper(strings.TrimSpace(req.GetTargetType()))
	taskID := strings.TrimSpace(req.GetTaskId())
	if err := validateOperationID(operationID); err != nil {
		return nil, err
	}
	if err := validateReason(reason); err != nil {
		return nil, err
	}
	if targetType == "" {
		targetType = "TASK"
	}
	if targetType != "TASK" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"本期仅支持 TASK 目标", nil)
	}
	if taskID == "" {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 taskId", nil)
	}
	digest := consoleDigest(operationID, targetType, taskID, fmt.Sprint(req.GetExpectedTaskVersion()))

	task, err := s.store.loadTaskState(ctx, s.store.db, s.siteID, taskID)
	if err != nil {
		return nil, wrapStoreErr(err, "任务查询")
	}
	if task == nil {
		return nil, consoleError(codes.NotFound, "TASK_NOT_FOUND", "任务不存在", nil)
	}
	if terminalTaskState(task.State) {
		return nil, consoleError(codes.FailedPrecondition, "TASK_STATE_CONFLICT",
			"任务已终态或取消中", nil)
	}
	if req.ExpectedTaskVersion != nil && req.GetExpectedTaskVersion() != uint64(task.Version) {
		return nil, consoleError(codes.FailedPrecondition, "TASK_VERSION_CONFLICT",
			"任务版本已变化", nil)
	}
	tx, err := s.store.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.store.recheckEpochTx(ctx, tx, s.siteID); err != nil {
		return nil, err
	}
	if err := s.store.requireLeaseTx(ctx, tx, s.siteID); err != nil {
		return nil, err
	}
	op, err := lockConsoleOperation(ctx, tx, s.siteID, consoleActionDispatchReevaluate, operationID)
	if err != nil {
		return nil, err
	}
	if op != nil {
		if op.Digest != digest {
			return nil, consoleError(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT",
				"同 operationId 目标或版本不同", nil)
		}
		row, err := s.store.getReevaluation(ctx, s.siteID, op.ResultRef, consoleReevaluationKeep)
		if err != nil {
			return nil, err
		}
		view := reevaluationView(row)
		view.Disposition = rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED
		return view, nil
	}
	// 活跃申请去重：同一任务至多一条 PENDING/RUNNING。
	var existing string
	err = tx.QueryRow(ctx,
		`SELECT reevaluation_id FROM rcs_core.dispatch_reevaluations
		 WHERE site_id=$1 AND target_type=$2 AND target_id=$3
		   AND state IN ('PENDING','RUNNING')`, s.siteID, targetType, taskID).Scan(&existing)
	if err == nil {
		retry := uint32(1000)
		return nil, consoleErrorWithIssue(codes.Aborted, "DISPATCH_REEVALUATION_IN_PROGRESS",
			"同一任务已有进行中的复核申请", "existingReevaluationId", existing, &retry)
	}
	if err != store.ErrNoRows {
		return nil, err
	}
	// 冷却：上一轮决策后 30s 内不得再次申请。
	var lastDecided *time.Time
	var nextEligible *time.Time
	err = tx.QueryRow(ctx,
		`SELECT decided_at, next_eligible_at FROM rcs_core.dispatch_reevaluations
		 WHERE site_id=$1 AND target_type=$2 AND target_id=$3
		   AND state IN ('SATISFIED','STILL_BLOCKED','REJECTED','FAILED')
		 ORDER BY decided_at DESC NULLS LAST LIMIT 1`,
		s.siteID, targetType, taskID).Scan(&lastDecided, &nextEligible)
	if err != nil && err != store.ErrNoRows {
		return nil, err
	}
	if lastDecided != nil {
		eligible := lastDecided.Add(consoleReevaluationCooling)
		if nextEligible != nil {
			eligible = *nextEligible
		}
		if eligible.After(time.Now().UTC()) {
			ms := uint32(time.Until(eligible).Milliseconds())
			if ms < 1000 {
				ms = 1000
			}
			return nil, consoleError(codes.ResourceExhausted, "REEVALUATION_COOLDOWN",
				"复核冷却期内", &ms)
		}
	}
	var epoch int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$1),1)`,
		s.siteID).Scan(&epoch); err != nil {
		return nil, err
	}
	reevaluationID := "rve-" + newID()
	refsRaw, _ := json.Marshal(req.GetEvidenceRefs())
	expiresAt := time.Now().UTC().Add(consoleReevaluationPending)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.dispatch_reevaluations
		 (reevaluation_id, site_id, operation_id, target_type, target_id, task_version,
		  expected_task_version, state, requested_by, request_id, reason, evidence_refs,
		  site_epoch, requested_at, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,'PENDING',$8,$9,$10,$11,$12,now(),$13)`,
		reevaluationID, s.siteID, operationID, targetType, taskID, task.Version,
		req.ExpectedTaskVersion, principal, req.GetContext().GetRequestId(), reason,
		refsRaw, epoch, expiresAt); err != nil {
		if store.Classify(err) == store.ErrClassUnique {
			return nil, consoleError(codes.Aborted, "DISPATCH_REEVALUATION_IN_PROGRESS",
				"同一任务已有进行中的复核申请", nil)
		}
		return nil, err
	}
	if err := insertConsoleOperation(ctx, tx, s.siteID, consoleActionDispatchReevaluate, operationID,
		digest, reevaluationID, principal); err != nil {
		if store.Classify(err) == store.ErrClassUnique {
			return nil, consoleError(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT",
				"同 operationId 已被并发使用", nil)
		}
		return nil, err
	}
	if err := recordAuditTx(ctx, tx, s.siteID, &rcsv1.AuditRecord{
		RequestId: req.GetContext().GetRequestId(), PrincipalId: principal,
		Action: consoleActionDispatchReevaluate, ObjectKey: "reevaluation:" + reevaluationID,
		Result: auditResultOK, Detail: consoleDetailJSON(map[string]any{
			"operationId": operationID, "taskId": taskID, "taskVersion": task.Version,
			"reason": reason, "evidenceRefs": req.GetEvidenceRefs(),
		}),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.DispatchReevaluationView{
		ReevaluationId: reevaluationID, State: "PENDING",
		Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
		TargetType:  targetType, TaskId: taskID, TaskVersion: uint64(task.Version),
		RequestedAt: timestamppb.Now(), ExpiresAt: timestamppb.New(expiresAt),
		OperationId: operationID, RequestedBy: principal,
	}, nil
}

// GetDispatchReevaluation 查询复核状态与逐项检查结果。
func (s *Service) GetDispatchReevaluation(ctx context.Context,
	req *rcsv1.GetDispatchReevaluationRequest) (*rcsv1.DispatchReevaluationView, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionDispatchReevaluationRead, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpConsoleRead, principal); err != nil {
		return nil, consoleHAError(err)
	}
	row, err := s.store.getReevaluation(ctx, s.siteID,
		strings.TrimSpace(req.GetReevaluationId()), consoleReevaluationKeep)
	if err != nil {
		return nil, wrapStoreErr(err, "复核查询")
	}
	return reevaluationView(row), nil
}

// ---------- 校验与工具 ----------

// validateOperationID 校验幂等键（1..128，[A-Za-z0-9._:-]）。
func validateOperationID(operationID string) error {
	if operationID == "" {
		return consoleError(codes.InvalidArgument, "INVALID_REQUEST", "缺少 operationId", nil)
	}
	if len(operationID) > 128 {
		return consoleError(codes.InvalidArgument, "INVALID_REQUEST", "operationId 过长", nil)
	}
	for _, r := range operationID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == ':' || r == '-' {
			continue
		}
		return consoleError(codes.InvalidArgument, "INVALID_REQUEST", "operationId 含非法字符", nil)
	}
	return nil
}

// validateReason 校验操作原因（去空白后 4..512 字符）。
func validateReason(reason string) error {
	n := utf8.RuneCountInString(strings.TrimSpace(reason))
	if n < consoleReasonMin || n > consoleReasonMax {
		return consoleError(codes.InvalidArgument, "INVALID_REQUEST", "reason 长度非法", nil)
	}
	return nil
}

// validateEvidenceRange 校验时间范围（不晚于当前、最大 31 天）。
func validateEvidenceRange(from, to time.Time, hasFrom, hasTo bool) error {
	if hasFrom && hasTo && from.After(to) {
		return consoleError(codes.InvalidArgument, "INVALID_REQUEST", "from 晚于 to", nil)
	}
	if hasFrom && hasTo && to.Sub(from) > consoleMaxRange {
		return consoleError(codes.InvalidArgument, "INVALID_REQUEST", "时间跨度超过 31 天", nil)
	}
	return nil
}

// resendRequestDigest 计算重投幂等摘要（业务字段；reason 不参与）。
func resendRequestDigest(eventID, destination string, expected *uint32) string {
	expectedText := ""
	if expected != nil {
		expectedText = fmt.Sprint(*expected)
	}
	return consoleDigest(eventID, destination, expectedText)
}

// consoleDigest 计算业务摘要（字段间以固定分隔符拼接后 sha256）。
func consoleDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// newConfirmationToken 生成一次性确认令牌（cfm- 前缀，24 字节随机）。
func newConfirmationToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "cfm-" + hex.EncodeToString(b), nil
}

// terminalTaskState 判断任务是否终态或取消中（不可复核）。
func terminalTaskState(state int32) bool {
	switch state {
	case 7, 9, 10, 11: // CANCELING / SUCCEEDED / FAILED / CANCELED
		return true
	}
	return false
}

// consoleErrorWithIssue 在错误 detail 中附加一个定位键值（如 blockingEventId）。
func consoleErrorWithIssue(code codes.Code, reason, message, key, value string,
	retryAfterMs *uint32) error {
	st := status.New(code, reason+": "+message)
	detail := &rcsv1.ErrorDetail{Reason: reason, Issues: []*rcsv1.Issue{{
		Code: key, Message: value, FieldPath: key,
	}}}
	if retryAfterMs != nil {
		detail.RetryAfterMs = retryAfterMs
	}
	withDetail, err := st.WithDetails(detail)
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// consolePreviewLimiter 是预览限频（principal + eventId，默认 1 次/秒）。
var consolePreviewLimiter = struct {
	mu   sync.Mutex
	last map[string]time.Time
	now  func() time.Time
}{last: make(map[string]time.Time), now: time.Now}

// consolePreviewAllow 返回需要退避的剩余时长；0 表示放行。
func consolePreviewAllow(principal, eventID string) time.Duration {
	now := consolePreviewLimiter.now()
	key := principal + "|" + eventID
	consolePreviewLimiter.mu.Lock()
	defer consolePreviewLimiter.mu.Unlock()
	if last, ok := consolePreviewLimiter.last[key]; ok {
		if elapsed := now.Sub(last); elapsed < consolePreviewInterval {
			return consolePreviewInterval - elapsed
		}
	}
	if len(consolePreviewLimiter.last) > 4096 {
		for k, v := range consolePreviewLimiter.last {
			if now.Sub(v) > time.Minute {
				delete(consolePreviewLimiter.last, k)
			}
		}
	}
	consolePreviewLimiter.last[key] = now
	return 0
}

// taskStateRow 是复核所需的任务状态行。
type taskStateRow struct {
	Version   int64
	State     int32
	UpdatedAt time.Time
	VehicleID string
}

// loadTaskState 读取任务状态与版本；不存在返回 nil。
func (s *Store) loadTaskState(ctx context.Context, q store.Querier, siteID, taskID string) (*taskStateRow, error) {
	var row taskStateRow
	err := q.QueryRow(ctx,
		`SELECT task_version, state, updated_at, COALESCE(wms_vehicle_id,'')
		 FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`, siteID, taskID).Scan(
		&row.Version, &row.State, &row.UpdatedAt, &row.VehicleID)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// sha256Bytes 计算 SHA-256 摘要。
func sha256Bytes(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// sortedAnyKeys 返回 map 键排序（导出/审计稳定输出）。
func sortedAnyKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// consoleHAError 把 D18 门禁拒绝映射为控制台稳定 503 语义：
// WRITE_PAUSED/RECONCILING/STANDBY/代次与租约问题统一 SITE_NOT_READY，
// 非生产者单独 NOT_PRODUCER（22 契约 §1.4/§4.8/§6.9）。
func consoleHAError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	msg := st.Message()
	switch {
	case strings.Contains(msg, "NOT_PRODUCER"):
		return consoleError(codes.Unavailable, "NOT_PRODUCER", msg, nil)
	case strings.Contains(msg, "WRITE_PAUSED"), strings.Contains(msg, "HA_GATE"),
		strings.Contains(msg, "STALE_EPOCH"), strings.Contains(msg, "EPOCH_STATE_UNAVAILABLE"),
		strings.Contains(msg, "HA_STATE_UNAVAILABLE"), strings.Contains(msg, "LEASE_EXPIRED"),
		strings.Contains(msg, "DEGRADED_AUTH"):
		return consoleError(codes.Unavailable, "SITE_NOT_READY", msg, nil)
	}
	return err
}
