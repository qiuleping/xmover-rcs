package core

import (
	"context"
	"encoding/json"
	"log/slog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/platform"
)

// Service 是 rcs-core 的 TaskControl、CallbackOutbox、ReleaseActivation、
// DeviceEvents、OpsStatus 与 PolicyAdmin gRPC 实现（D05/D06/D09/D13，D17 运维
// 审计，20 策略配置生产入口）。
// 站点隔离：请求 context.siteId 必须等于本服务站点，越权拒绝并记录审计。
type Service struct {
	rcsv1.UnimplementedTaskControlServer
	rcsv1.UnimplementedCallbackOutboxServer
	rcsv1.UnimplementedReleaseActivationServer
	rcsv1.UnimplementedDeviceEventsServer
	rcsv1.UnimplementedOpsStatusServer
	rcsv1.UnimplementedPolicyAdminServer
	rcsv1.UnimplementedConsoleOpsServer
	store  *Store
	siteID string
	logger *slog.Logger
	ha     *HAGuard
}

// NewService 构造核心服务。
func NewService(store *Store, siteID string) *Service {
	return NewServiceWithLogger(store, siteID, nil)
}

// NewServiceWithLogger 构造核心服务（D17 提供审计日志，缺省静默）。
func NewServiceWithLogger(store *Store, siteID string, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&discardWriter{}, nil))
	}
	return &Service{store: store, siteID: siteID, logger: logger}
}

// NewServiceWithHA 构造启用双机接管门禁的核心服务（D18）：门禁运行时同时
// 挂到存储，使 gRPC 入口与内部工作者路径共用同一代次与生产状态判定。
func NewServiceWithHA(store *Store, siteID string, logger *slog.Logger,
	guard *HAGuard) *Service {
	svc := NewServiceWithLogger(store, siteID, logger)
	if guard != nil {
		guard.Attach()
		svc.ha = guard
	}
	return svc
}

// 方法级角色矩阵（Q04）：调用方证书 Subject.OU 声明的业务角色。
// 明文（无证书）调用放行兼容；证书身份角色不在允许集合时权限拒绝。
const (
	roleWMS    = "wms"    // rcs-api（WMS 任务/回传/运维查询入口）
	roleMap    = "map"    // rcs-map（发布激活）
	roleRobot  = "robot"  // rcs-vda5050（机器人适配器）
	rolePeriph = "periph" // rcs-periph（外设适配器）
	roleOps    = "ops"    // 只读运维直连（控制台读方法允许）
)

// discardWriter 丢弃日志输出的空写入器（缺省日志器用）。
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// checkSite 校验请求站点归属；越权拒绝并记录 denied 审计（D17：越权可按 ID 审计）。
func (s *Service) checkSite(ctx context.Context, reqCtx *rcsv1.RequestContext,
	actor *rcsv1.BusinessActor) error {
	if reqCtx == nil || reqCtx.GetSiteId() != s.siteID {
		// 越权调用也落审计：结果 denied、对象为请求声明站点，可按请求 ID 追查。
		principal := ""
		if actor != nil {
			principal = actor.GetPrincipalId()
		}
		reqID := ""
		if reqCtx != nil {
			reqID = reqCtx.GetRequestId()
		}
		s.recordAudit(ctx, reqID, principal, "access.denied", reqCtxObject(reqCtx), "denied", nil)
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return nil
}

// checkPeerRole 校验调用方证书角色（Q04 方法级角色矩阵）：明文（无证书身份）
// 放行兼容既有部署与测试，有证书身份但角色不在允许集合时权限拒绝。
func (s *Service) checkPeerRole(ctx context.Context, allowed ...string) error {
	return platform.CheckPeerRole(ctx, allowed...)
}

// checkDeviceAccess 校验调用方身份与设备会话登记身份一致（Q04 设备组授权）：
// 无对端身份（明文）放行兼容；会话在明文阶段登记不收紧（升级兼容）；有身份而
// 会话登记了不同调用方身份时拒绝（同站点错误设备组不能操作他人设备）。
func (s *Service) checkDeviceAccess(ctx context.Context, deviceID string) error {
	principal, role, ok := platform.PeerIdentity(ctx)
	if !ok || principal == "" {
		return nil
	}
	storedP, storedR, err := s.store.GetDeviceSessionPeer(ctx, s.siteID, deviceID)
	if err != nil {
		return err
	}
	if storedP == "" {
		return nil
	}
	if storedP != principal || storedR != role {
		return status.Error(codes.PermissionDenied,
			"DEVICE_ACCESS_DENIED: 调用方身份与设备会话登记身份不一致")
	}
	return nil
}

// reqCtxObject 从请求上下文提取审计对象键（站点隔离拒绝时记录声明站点）。
func reqCtxObject(reqCtx *rcsv1.RequestContext) string {
	if reqCtx == nil {
		return ""
	}
	return "site:" + reqCtx.GetSiteId()
}

// recordAudit 尽力而为地写审计记录：写失败仅记录警告，不阻断业务（审计非事务内）。
func (s *Service) recordAudit(ctx context.Context, requestID, principalID, action,
	objectKey, result string, detail map[string]any) {
	detailJSON := ""
	if len(detail) > 0 {
		if raw, err := jsonMarshal(detail); err == nil {
			detailJSON = raw
		}
	}
	if err := s.store.RecordAudit(ctx, s.siteID, &rcsv1.AuditRecord{
		RequestId: requestID, PrincipalId: principalID, Action: action,
		ObjectKey: objectKey, Result: result, Detail: detailJSON,
	}); err != nil {
		s.logger.Warn("audit write failed", "action", action, "error", err)
	}
}

// jsonMarshal 序列化审计补充信息（失败返回空串）。
func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// auditOutcome 把业务错误转为审计结果：成功 ok，失败 error:<业务码>。
func auditOutcome(err error) string {
	if err == nil {
		return auditResultOK
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.OK {
		return "error:" + st.Code().String()
	}
	return "error:UNKNOWN"
}

// sourceID 从已认证接入身份解析来源；缺省用站点 ID。
func (s *Service) sourceID(actor *rcsv1.BusinessActor) string {
	if actor != nil && actor.GetPrincipalId() != "" {
		return actor.GetPrincipalId()
	}
	return s.siteID
}

// SubmitTask 受理单任务（幂等受理见 Store.SubmitTask；受理审计与业务同事务）。
func (s *Service) SubmitTask(ctx context.Context, req *rcsv1.SubmitTaskRequest) (*rcsv1.SubmitTaskReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	// D18：受理属于入口写入，校验站点代次与 ingress 门禁/生产状态。
	var err error
	if ctx, err = s.store.checkRequest(ctx, s.siteID, req.GetContext().DispatchEpoch,
		ha.OpIngressAccept, s.sourceID(req.GetActor())); err != nil {
		return nil, err
	}
	rep, err := s.store.SubmitTask(ctx, s.siteID, s.sourceID(req.GetActor()),
		req.GetContext().GetRequestId(), req.GetTask())
	return rep, wrapStoreErr(err, "任务受理")
}

// SubmitBatch 整组受理批次任务（任一非法整组拒绝；批次受理审计与业务同事务）。
func (s *Service) SubmitBatch(ctx context.Context, req *rcsv1.SubmitBatchRequest) (*rcsv1.SubmitBatchReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	// D18：整批受理同为入口写入，先过代次与门禁再落业务事务。
	var err error
	if ctx, err = s.store.checkRequest(ctx, s.siteID, req.GetContext().DispatchEpoch,
		ha.OpIngressAccept, s.sourceID(req.GetActor())); err != nil {
		return nil, err
	}
	rep, err := s.store.SubmitBatch(ctx, s.siteID, s.sourceID(req.GetActor()),
		req.GetExternalBatchId(), req.GetContext().GetRequestId(), req.GetTasks())
	return rep, wrapStoreErr(err, "批次受理")
}

// GetTask 按内部或外部任务键查询。
func (s *Service) GetTask(ctx context.Context, req *rcsv1.GetTaskRequest) (*rcsv1.TaskView, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	view, err := s.store.GetTask(ctx, s.siteID, req)
	return view, wrapStoreErr(err, "任务查询")
}

// GetBatch 按批次键查询批次及任务视图。
func (s *Service) GetBatch(ctx context.Context, req *rcsv1.GetBatchRequest) (*rcsv1.BatchView, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	batch, err := s.store.GetBatch(ctx, s.siteID, req)
	return batch, wrapStoreErr(err, "批次查询")
}

// ControlTask 执行等待态控制、暂停恢复、优先级调整或终态归档（审计同事务）。
func (s *Service) ControlTask(ctx context.Context, req *rcsv1.ControlTaskRequest) (*rcsv1.OperationView, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	if req.GetTaskId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 taskId")
	}
	// D18：取消/改优先级等控制写属于入口写入，校验代次与门禁。
	var err error
	if ctx, err = s.store.checkRequest(ctx, s.siteID, req.GetContext().DispatchEpoch,
		ha.OpIngressAccept, s.sourceID(req.GetActor())); err != nil {
		return nil, err
	}
	op, err := s.store.ControlTask(ctx, req, s.siteID, s.sourceID(req.GetActor()))
	return op, wrapStoreErr(err, "任务控制")
}

// GetOperation 查询控制操作结果。
func (s *Service) GetOperation(ctx context.Context, req *rcsv1.GetOperationRequest) (*rcsv1.OperationView, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	op, err := s.store.GetOperation(ctx, s.siteID, req.GetTaskId(), req.GetOperationId())
	return op, wrapStoreErr(err, "操作查询")
}

// ListTaskHandovers 分页查询任务交接记录。
func (s *Service) ListTaskHandovers(ctx context.Context, req *rcsv1.ListTaskHandoversRequest) (*rcsv1.ListTaskHandoversReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	if req.GetTaskId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 taskId")
	}
	rep, err := s.store.ListTaskHandovers(ctx, s.siteID, req.GetTaskId(),
		req.GetPageSize(), req.GetPageToken())
	return rep, wrapStoreErr(err, "交接查询")
}

// ClaimEvents 领取站点目的端的 Outbox 事件（D06 回传投递）。
func (s *Service) ClaimEvents(ctx context.Context, req *rcsv1.ClaimEventsRequest) (*rcsv1.ClaimEventsReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	if req.GetDestinationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 destinationId")
	}
	rep, err := s.store.ClaimEvents(ctx, s.siteID, req.GetContext().DispatchEpoch,
		req.GetClaimId(), req.GetWorkerId(), req.GetDestinationId(), req.GetLimit())
	return rep, wrapStoreErr(err, "事件领取")
}

// RecordDelivery 登记 Outbox 投递结果（租约核对与重试退避）。
func (s *Service) RecordDelivery(ctx context.Context, req *rcsv1.RecordDeliveryRequest) (*rcsv1.RecordDeliveryReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS); err != nil {
		return nil, err
	}
	rep, err := s.store.RecordDelivery(ctx, s.siteID, req.GetContext().DispatchEpoch,
		req.GetWorkerId(), req.GetEventId(), req.GetLeaseToken(), req.GetOutcome(),
		req.GetHttpStatus(), req.GetReason().GetMessage(), req.GetRetryAfterMs())
	return rep, wrapStoreErr(err, "投递登记")
}

// ---------- DeviceEvents（D13 发令与现场证据） ----------

// GetDeviceSession 返回设备当前会话代次（未登记返回 0）。
func (s *Service) GetDeviceSession(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceSession, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleRobot, rolePeriph); err != nil {
		return nil, err
	}
	if err := s.checkDeviceAccess(ctx, req.GetDeviceId()); err != nil {
		return nil, err
	}
	if req.GetDeviceId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 deviceId")
	}
	sess, err := s.store.GetDeviceSession(ctx, s.siteID, req.GetDeviceId())
	return sess, wrapStoreErr(err, "会话查询")
}

// StartDeviceSession 登记设备会话（重放幂等、新连接比较版本取得新代次；
// 会话绑定调用方传输身份，供设备组授权核验）。
func (s *Service) StartDeviceSession(ctx context.Context, req *rcsv1.StartDeviceSessionRequest) (*rcsv1.StartDeviceSessionReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleRobot, rolePeriph); err != nil {
		return nil, err
	}
	principal, role, _ := platform.PeerIdentity(ctx)
	rep, err := s.store.StartDeviceSession(ctx, s.siteID, req.GetContext().DispatchEpoch,
		req.GetDeviceId(), req.GetConnectionId(), req.GetDeviceProfileRevision(),
		req.GetExpectedSessionGeneration(), principal, role)
	return rep, wrapStoreErr(err, "会话登记")
}

// CheckCommandPermit 复核命令外发许可（持久化意图、会话、发送尝试与到期时间）。
func (s *Service) CheckCommandPermit(ctx context.Context, req *rcsv1.CheckCommandPermitRequest) (*rcsv1.CheckCommandPermitReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleRobot, rolePeriph); err != nil {
		return nil, err
	}
	if err := s.checkDeviceAccess(ctx, req.GetTarget().GetDeviceId()); err != nil {
		return nil, err
	}
	rep, err := s.store.CheckCommandPermit(ctx, s.siteID, req)
	return rep, wrapStoreErr(err, "命令许可")
}

// ReportControlEvent 持久化可靠控制事件（eventId 幂等、controlSeq 单调、旧代次拒绝）。
func (s *Service) ReportControlEvent(ctx context.Context, req *rcsv1.ReportControlEventRequest) (*rcsv1.ReportControlEventReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleRobot, rolePeriph); err != nil {
		return nil, err
	}
	if err := s.checkDeviceAccess(ctx, req.GetSession().GetDeviceId()); err != nil {
		return nil, err
	}
	rep, err := s.store.ReportControlEvent(ctx, s.siteID, req)
	return rep, wrapStoreErr(err, "控制事件上报")
}

// ReportDeviceState 上报设备状态快照（fullSnapshot 基线、普通快照按序合并）。
func (s *Service) ReportDeviceState(ctx context.Context, req *rcsv1.ReportDeviceStateRequest) (*rcsv1.ReportDeviceStateReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleRobot, rolePeriph); err != nil {
		return nil, err
	}
	if err := s.checkDeviceAccess(ctx, req.GetSnapshot().GetSession().GetDeviceId()); err != nil {
		return nil, err
	}
	rep, err := s.store.ReportDeviceState(ctx, s.siteID, req)
	return rep, wrapStoreErr(err, "设备状态上报")
}

// ---------- OpsStatus（D17 运维与审计接口） ----------

// GetBusinessHealth 是 OpsStatus 服务方法：返回业务影响与当前生效版本（运维只读）。
func (s *Service) GetBusinessHealth(ctx context.Context, req *rcsv1.RequestContext) (*rcsv1.BusinessHealthReply, error) {
	if err := s.checkSite(ctx, req, nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS, "ops"); err != nil {
		return nil, err
	}
	rep, err := s.store.GetBusinessHealth(ctx, s.siteID)
	return rep, wrapStoreErr(err, "业务健康查询")
}

// GetOutboxBacklog 是 OpsStatus 服务方法：返回回传积压统计（运维只读）。
func (s *Service) GetOutboxBacklog(ctx context.Context, req *rcsv1.RequestContext) (*rcsv1.OutboxBacklogReply, error) {
	if err := s.checkSite(ctx, req, nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS, "ops"); err != nil {
		return nil, err
	}
	rep, err := s.store.GetOutboxBacklog(ctx, s.siteID)
	return rep, wrapStoreErr(err, "回传积压查询")
}

// QueryAuditLog 是 OpsStatus 服务方法：按请求 ID/操作者/动作/结果查询审计（按 ID 审计）。
func (s *Service) QueryAuditLog(ctx context.Context, req *rcsv1.QueryAuditLogRequest) (*rcsv1.AuditLogReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS, "ops"); err != nil {
		return nil, err
	}
	rep, err := s.store.QueryAuditLog(ctx, s.siteID, req)
	return rep, wrapStoreErr(err, "审计查询")
}

// RecordAudit 是 OpsStatus 服务方法：供管理路由登记越权/操作审计（rcs-api 代理入口）。
func (s *Service) RecordAudit(ctx context.Context, req *rcsv1.RecordAuditRequest) (*rcsv1.RecordAuditReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS, "ops"); err != nil {
		return nil, err
	}
	if err := s.store.RecordAudit(ctx, s.siteID, req.GetRecord()); err != nil {
		return nil, wrapStoreErr(err, "审计登记")
	}
	return &rcsv1.RecordAuditReply{}, nil
}
