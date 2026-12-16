package core

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// Service 是 rcs-core 的 TaskControl、CallbackOutbox、ReleaseActivation 与
// DeviceEvents gRPC 实现（D05/D06/D09/D13）。站点隔离：请求 context.siteId
// 必须等于本服务站点，否则拒绝。
type Service struct {
	rcsv1.UnimplementedTaskControlServer
	rcsv1.UnimplementedCallbackOutboxServer
	rcsv1.UnimplementedReleaseActivationServer
	rcsv1.UnimplementedDeviceEventsServer
	store  *Store
	siteID string
}

// NewService 构造核心服务。
func NewService(store *Store, siteID string) *Service {
	return &Service{store: store, siteID: siteID}
}

// checkSite 校验请求站点归属。
func (s *Service) checkSite(ctx *rcsv1.RequestContext) error {
	if ctx == nil || ctx.GetSiteId() != s.siteID {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return nil
}

// sourceID 从已认证接入身份解析来源；缺省用站点 ID。
func (s *Service) sourceID(actor *rcsv1.BusinessActor) string {
	if actor != nil && actor.GetPrincipalId() != "" {
		return actor.GetPrincipalId()
	}
	return s.siteID
}

// SubmitTask 受理单任务（幂等受理见 Store.SubmitTask）。
func (s *Service) SubmitTask(ctx context.Context, req *rcsv1.SubmitTaskRequest) (*rcsv1.SubmitTaskReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.SubmitTask(ctx, s.siteID, s.sourceID(req.GetActor()), req.GetTask())
}

// SubmitBatch 整组受理批次任务（任一非法整组拒绝）。
func (s *Service) SubmitBatch(ctx context.Context, req *rcsv1.SubmitBatchRequest) (*rcsv1.SubmitBatchReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.SubmitBatch(ctx, s.siteID, s.sourceID(req.GetActor()),
		req.GetExternalBatchId(), req.GetTasks())
}

// GetTask 按内部或外部任务键查询。
func (s *Service) GetTask(ctx context.Context, req *rcsv1.GetTaskRequest) (*rcsv1.TaskView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.GetTask(ctx, s.siteID, req)
}

// GetBatch 按批次键查询批次及任务视图。
func (s *Service) GetBatch(ctx context.Context, req *rcsv1.GetBatchRequest) (*rcsv1.BatchView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.GetBatch(ctx, s.siteID, req)
}

// ControlTask 执行等待态控制、暂停恢复、优先级调整或终态归档。
func (s *Service) ControlTask(ctx context.Context, req *rcsv1.ControlTaskRequest) (*rcsv1.OperationView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetTaskId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 taskId")
	}
	return s.store.ControlTask(ctx, req, s.siteID)
}

// GetOperation 查询控制操作结果。
func (s *Service) GetOperation(ctx context.Context, req *rcsv1.GetOperationRequest) (*rcsv1.OperationView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.GetOperation(ctx, s.siteID, req.GetTaskId(), req.GetOperationId())
}

// ListTaskHandovers 分页查询任务交接记录。
func (s *Service) ListTaskHandovers(ctx context.Context, req *rcsv1.ListTaskHandoversRequest) (*rcsv1.ListTaskHandoversReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetTaskId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 taskId")
	}
	return s.store.ListTaskHandovers(ctx, s.siteID, req.GetTaskId(),
		req.GetPageSize(), req.GetPageToken())
}

// ClaimEvents 领取站点目的端的 Outbox 事件（D06 回传投递）。
func (s *Service) ClaimEvents(ctx context.Context, req *rcsv1.ClaimEventsRequest) (*rcsv1.ClaimEventsReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetDestinationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 destinationId")
	}
	return s.store.ClaimEvents(ctx, s.siteID, req.GetClaimId(), req.GetWorkerId(),
		req.GetDestinationId(), req.GetLimit())
}

// RecordDelivery 登记 Outbox 投递结果（租约核对与重试退避）。
func (s *Service) RecordDelivery(ctx context.Context, req *rcsv1.RecordDeliveryRequest) (*rcsv1.RecordDeliveryReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.RecordDelivery(ctx, s.siteID, req.GetWorkerId(), req.GetEventId(),
		req.GetLeaseToken(), req.GetOutcome(), req.GetHttpStatus(), req.GetReason().GetMessage(),
		req.GetRetryAfterMs())
}

// ---------- DeviceEvents（D13 发令与现场证据） ----------

// GetDeviceSession 返回设备当前会话代次（未登记返回 0）。
func (s *Service) GetDeviceSession(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceSession, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetDeviceId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 deviceId")
	}
	return s.store.GetDeviceSession(ctx, s.siteID, req.GetDeviceId())
}

// StartDeviceSession 登记设备会话（重放幂等、新连接比较版本取得新代次）。
func (s *Service) StartDeviceSession(ctx context.Context, req *rcsv1.StartDeviceSessionRequest) (*rcsv1.StartDeviceSessionReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.StartDeviceSession(ctx, s.siteID, req.GetDeviceId(), req.GetConnectionId(),
		req.GetDeviceProfileRevision(), req.GetExpectedSessionGeneration())
}

// CheckCommandPermit 复核命令外发许可（持久化意图、会话、发送尝试与到期时间）。
func (s *Service) CheckCommandPermit(ctx context.Context, req *rcsv1.CheckCommandPermitRequest) (*rcsv1.CheckCommandPermitReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.CheckCommandPermit(ctx, s.siteID, req)
}

// ReportControlEvent 持久化可靠控制事件（eventId 幂等、controlSeq 单调、旧代次拒绝）。
func (s *Service) ReportControlEvent(ctx context.Context, req *rcsv1.ReportControlEventRequest) (*rcsv1.ReportControlEventReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.ReportControlEvent(ctx, s.siteID, req)
}

// ReportDeviceState 上报设备状态快照（fullSnapshot 基线、普通快照按序合并）。
func (s *Service) ReportDeviceState(ctx context.Context, req *rcsv1.ReportDeviceStateRequest) (*rcsv1.ReportDeviceStateReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.ReportDeviceState(ctx, s.siteID, req)
}
