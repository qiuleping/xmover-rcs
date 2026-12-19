package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/platform"
)

// CallbackConfig 是 WMS 回传配置：状态回调必填，资源控制回调按站点开关启用。
type CallbackConfig struct {
	SiteID             string // 领取目的端（站点级）
	StatusURL          string // /external/v2.0/task/status 回调地址
	ResourceURL        string // /external/v2.0/resource/ctrl 回调地址
	ClientID           string // 回传报文 ClientId（RCS 身份）
	EnableResourceCtrl bool   // 可选资源控制回传开关
	HAGateDir          string // D18 HA 门禁目录（投递请求携带站点代次）
}

// OutboxWorker 回传工作者：领取核心 Outbox 事件、构造 V2.13 回调并确认投递。
// 慢回调期间入站 HTTP 仍可用：工作者独立于入站 handler 运行。
type OutboxWorker struct {
	core       rcsv1.CallbackOutboxClient
	config     CallbackConfig
	logger     *slog.Logger
	workerID   string
	httpClient *http.Client
	epoch      ha.EpochSource
}

// NewOutboxWorker 构造回传工作者；回调超时与连接池按站点配置。
func NewOutboxWorker(core rcsv1.CallbackOutboxClient, config CallbackConfig, logger *slog.Logger) *OutboxWorker {
	host, _ := os.Hostname()
	worker := &OutboxWorker{
		core:     core,
		config:   config,
		logger:   logger,
		workerID: fmt.Sprintf("%s-%d", host, os.Getpid()),
		httpClient: &http.Client{
			Timeout:   5 * time.Second,
			Transport: http.DefaultTransport,
		},
	}
	if config.HAGateDir != "" {
		// 投递属于生产角色义务：代次取自 dispatch 门禁，供核心校验领取/确认代次。
		worker.epoch = ha.NewGateEpochSource(config.HAGateDir, ha.GateDispatch)
	}
	return worker
}

// requestContext 构造投递请求上下文并携带 dispatch 门禁声明的站点代次。
func (w *OutboxWorker) requestContext() *rcsv1.RequestContext {
	reqCtx := &rcsv1.RequestContext{SiteId: w.config.SiteID}
	if w.epoch != nil {
		reqCtx.DispatchEpoch = w.epoch()
	}
	return reqCtx
}

// Run 循环领取并投递事件，直到上下文取消。
func (w *OutboxWorker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("outbox worker stopping")
			return
		default:
		}
		reply, err := w.core.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
			Context:       w.requestContext(),
			ClaimId:       fmt.Sprintf("claim-%d", time.Now().UnixNano()),
			WorkerId:      w.workerID,
			DestinationId: w.config.SiteID,
			Limit:         20,
		})
		if err != nil {
			// 核心不可用时退避重试，保持入站可用。
			w.logger.Warn("claim events", "reason", err.Error())
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if len(reply.GetEvents()) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		for _, claimed := range reply.GetEvents() {
			w.deliverOne(ctx, claimed)
		}
	}
}

// deliverOne 构造并投递单个事件回调，按 WMS 回执登记投递结果。
func (w *OutboxWorker) deliverOne(ctx context.Context, claimed *rcsv1.ClaimedEvent) {
	event := claimed.GetEvent()
	// 回传 ReqId 由事件稳定标识派生，重投沿用原值（09WMS对接架构 §4）。
	reqID := event.GetEventId()
	reqTime := platform.FormatWMSReqTime(event.GetOccurredAt().AsTime())

	var url string
	var body any
	switch p := event.GetPayload().(type) {
	case *rcsv1.CallbackEvent_StatusChanged:
		url = w.config.StatusURL
		body = map[string]any{
			"Data":     statusCallbackData(p.StatusChanged),
			"ReqTime":  reqTime,
			"ReqId":    reqID,
			"ClientId": w.config.ClientID,
		}
	case *rcsv1.CallbackEvent_ResourceControl:
		// 可选资源控制回传：未启用时不做网络调用，转待处置。
		if !w.config.EnableResourceCtrl {
			w.logger.Warn("resource control callback disabled", "eventId", event.GetEventId())
			w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_PERMANENT_FAILURE, "资源控制回传未启用")
			return
		}
		url = w.config.ResourceURL
		body = resourceCallbackData(p.ResourceControl, reqTime, reqID, w.config.ClientID)
	default:
		// 未知负载类型转待处置。
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_PERMANENT_FAILURE, "未知回调负载类型")
		return
	}

	if url == "" {
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_PERMANENT_FAILURE, "回调地址未配置")
		return
	}
	raw, err := json.Marshal(body)
	if err != nil {
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_PERMANENT_FAILURE, "构造回调失败")
		return
	}

	// 投递并解析 WMS 回执：HTTP 成功且 IsSuccess:true 才确认送达。
	resp, err := w.httpClient.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE,
			fmt.Sprintf("回调传输失败: %v", err))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE,
			fmt.Sprintf("回调 HTTP %d", resp.StatusCode))
		return
	}
	var ack V213Response
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE, "回执无法解析")
		return
	}
	if !ack.IsSuccess {
		w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE,
			fmt.Sprintf("WMS 业务拒绝: code=%d msg=%s", ack.ErrorCode, ack.Message))
		return
	}
	w.record(ctx, claimed, rcsv1.RecordDeliveryRequest_ACKNOWLEDGED, "")
}

// record 登记投递结果（租约核对由核心执行）。
func (w *OutboxWorker) record(ctx context.Context, claimed *rcsv1.ClaimedEvent,
	outcome rcsv1.RecordDeliveryRequest_Outcome, reason string) {
	reply, err := w.core.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
		Context:    w.requestContext(),
		WorkerId:   w.workerID,
		EventId:    claimed.GetEvent().GetEventId(),
		LeaseToken: claimed.GetLeaseToken(),
		Outcome:    outcome,
		Reason:     &rcsv1.Issue{Message: reason},
	})
	if err != nil {
		// 租约失效等由核心拒绝：按对账规则后续重新领取。
		if status.Code(err) != codes.FailedPrecondition {
			w.logger.Warn("record delivery", "eventId", claimed.GetEvent().GetEventId(),
				"reason", err.Error())
		}
		return
	}
	w.logger.Info("delivery recorded", "eventId", claimed.GetEvent().GetEventId(),
		"state", reply.GetState().String(), "attempt", claimed.GetDeliveryAttempt())
}

// statusCallbackData 由事件快照生成状态回调 Data（复用 D04 投影映射）。
func statusCallbackData(view *rcsv1.TaskView) any {
	sd := taskStatusData(view.GetExternalTaskId(), view)
	return map[string]any{
		"Id":        sd.Id,
		"Status":    sd.Status,
		"VehicleId": sd.VehicleId,
		"Station":   sd.Station,
		"Layer":     sd.Layer,
		"OpTime":    sd.OpTime,
	}
}

// resourceCallbackData 由资源控制事件生成回调 Data（协议 §5 资源控制）。
func resourceCallbackData(cmd *rcsv1.WmsResourceCommand, reqTime, reqID, clientID string) any {
	resType := "location"
	if cmd.GetResourceType() == rcsv1.WmsResourceCommand_STATION {
		resType = "station"
	}
	return map[string]any{
		"Data": map[string]any{
			"Operator": cmd.GetOperator(),
			"ResType":  resType,
			"ResId":    cmd.GetExternalResourceId(),
			"Params":   map[string]any{"Action": cmd.GetAction().String()},
		},
		"ReqTime":  reqTime,
		"ReqId":    reqID,
		"ClientId": clientID,
	}
}
