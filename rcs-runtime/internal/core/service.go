package core

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// Service 是 rcs-core 的 TaskControl、CallbackOutbox 与 ReleaseActivation gRPC 实现
// （D05/D06/D09）。站点隔离：请求 context.siteId 必须等于本服务站点，否则拒绝。
type Service struct {
	rcsv1.UnimplementedTaskControlServer
	rcsv1.UnimplementedCallbackOutboxServer
	rcsv1.UnimplementedReleaseActivationServer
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
