package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// V2.13 业务错误码（Int8）。成功为 0，非零按站点联调结果映射；D04 先按类别定码。
const (
	codeOK                = int32(0)
	codeInvalidRequest    = int32(1) // 报文格式或业务输入错误
	codeSiteAccessDenied  = int32(2) // 未登记客户端或站点拒绝
	codeTaskNotFound      = int32(3) // 任务不存在
	codeBusinessRejected  = int32(4) // 状态冲突或业务拒绝
	codeDependencyUnavail = int32(5) // 依赖服务不可用
	codeFeatureDisabled   = int32(6) // 可选功能未启用
)

// 入口校验错误按 HTTP 状态返回；业务结果用 HTTP 200 + IsSuccess（09WMS对接架构 §2）。
var (
	errInvalidRequest   = errors.New("无效请求")
	errSiteAccessDenied = errors.New("站点访问拒绝")
)

// Handler 承载 V2.13 入口路由：鉴权、报文映射与核心调用。
type Handler struct {
	cfg    Config
	core   rcsv1.TaskControlClient
	logger *slog.Logger
	// epoch 从 ingress 门禁读站点代次（未配置 HA 门禁时为 nil，请求不携带代次）。
	epoch ha.EpochSource
}

// NewHandler 组装 V2.13 五条路由与健康探针的 HTTP handler。
func NewHandler(cfg Config, core rcsv1.TaskControlClient, logger *slog.Logger) http.Handler {
	h := &Handler{cfg: cfg, core: core, logger: logger}
	if cfg.HAGateDir != "" {
		h.epoch = ha.NewGateEpochSource(cfg.HAGateDir, ha.GateIngress)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ep/rcs/v2.0/task", h.publish)
	mux.HandleFunc("POST /ep/rcs/v2.0/task/cancel", h.cancel)
	mux.HandleFunc("POST /ep/rcs/v2.0/task/status", h.status)
	mux.HandleFunc("POST /ep/rcs/v2.0/task/priority", h.priority)
	mux.HandleFunc("POST /ep/rcs/v2.0/task/clear", h.clear)
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("GET /readyz", h.ready)
	return mux
}

// requestContext 构造入口请求上下文：配置 HA 门禁目录时从 ingress 门禁读取
// 当前站点代次并携带，供核心按站点策略校验（D18）；读取不到保持缺省。
func (h *Handler) requestContext(requestID string) *rcsv1.RequestContext {
	reqCtx := &rcsv1.RequestContext{SiteId: h.cfg.SiteID, RequestId: requestID}
	if h.epoch != nil {
		reqCtx.DispatchEpoch = h.epoch()
	}
	return reqCtx
}

// decodeRequest 解析 V2.13 信封并做入口校验：必填字段、PascalCase、时间格式与客户端登记。
func (h *Handler) decodeRequest(r *http.Request) (V213Request, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return V213Request{}, fmt.Errorf("%w: 读取报文失败", errInvalidRequest)
	}
	// 严格按 PascalCase 校验信封键，防止大小写不一致的报文被宽松匹配。
	if err := requireKeys(body, "ReqId", "ClientId", "ReqTime", "Data"); err != nil {
		return V213Request{}, fmt.Errorf("%w: %v", errInvalidRequest, err)
	}
	var req V213Request
	if err := json.Unmarshal(body, &req); err != nil {
		return req, fmt.Errorf("%w: 报文解析失败", errInvalidRequest)
	}
	if req.ReqId == "" || req.ClientId == "" {
		return req, fmt.Errorf("%w: 缺少 ReqId 或 ClientId", errInvalidRequest)
	}
	if _, err := parseReqTime(req.ReqTime); err != nil {
		return req, fmt.Errorf("%w: %v", errInvalidRequest, err)
	}
	if err := h.cfg.checkClient(req.ClientId); err != nil {
		return req, err
	}
	return req, nil
}

// operationID 按 09 §2 由站点、来源、路由与报文流水号派生持久操作 ID。
func (h *Handler) operationID(clientID, route, reqID string) string {
	return fmt.Sprintf("%s/%s/%s/%s", h.cfg.SiteID, clientID, route, reqID)
}

// respond 写 V2.13 响应信封；业务失败与成功均为 200，入口校验按给定状态码。
func respond(w http.ResponseWriter, httpStatus int, resp V213Response) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(resp)
}

// mapCoreError 把核心 gRPC 错误映射为 V2.13 HTTP 状态与错误码。
func mapCoreError(err error) (httpStatus int, code int32, msg string) {
	st, ok := status.FromError(err)
	if !ok {
		return http.StatusServiceUnavailable, codeDependencyUnavail, "核心服务不可用"
	}
	switch st.Code() {
	case codes.NotFound:
		return http.StatusOK, codeTaskNotFound, st.Message()
	case codes.InvalidArgument:
		return http.StatusOK, codeInvalidRequest, st.Message()
	case codes.AlreadyExists, codes.Aborted, codes.FailedPrecondition:
		return http.StatusOK, codeBusinessRejected, st.Message()
	case codes.Unavailable, codes.DeadlineExceeded:
		return http.StatusServiceUnavailable, codeDependencyUnavail, st.Message()
	default:
		return http.StatusOK, codeBusinessRejected, st.Message()
	}
}

// callCore 执行核心调用并带统一截止时间，超时按依赖不可用映射。
func (h *Handler) callCore(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := fn(ctx); err != nil {
		return err
	}
	return nil
}

// publish 处理发布任务路由：Data.Tasks 原序映射为一次 SubmitTask。
func (h *Handler) publish(w http.ResponseWriter, r *http.Request) {
	req, err := h.decodeRequest(r)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	var data PublishData
	if err := requireKeys(req.Data, "Id", "Tasks", "Priority"); err != nil {
		h.writeError(w, fmt.Errorf("%w: %v", errInvalidRequest, err), req.ReqId)
		return
	}
	if err := json.Unmarshal(req.Data, &data); err != nil {
		h.writeError(w, fmt.Errorf("%w: Data 解析失败", errInvalidRequest), req.ReqId)
		return
	}
	taskReq, err := mapPublish(h.cfg.SiteID, data)
	if err != nil {
		h.writeError(w, fmt.Errorf("%w: %v", errInvalidRequest, err), req.ReqId)
		return
	}
	taskReq.Context.RequestId = req.ReqId
	// 外部身份在已签收的接入层绑定并传递（Q04）：ClientId 经登记校验后作为
	// 已认证操作者身份传给核心，核心按接入身份解析任务来源与审计操作者。
	taskReq.Actor = &rcsv1.BusinessActor{PrincipalId: req.ClientId}
	var reply *rcsv1.SubmitTaskReply
	err = h.callCore(r.Context(), func(ctx context.Context) error {
		var callErr error
		reply, callErr = h.core.SubmitTask(ctx, taskReq)
		return callErr
	})
	if err != nil {
		h.writeCoreError(w, err, req.ReqId)
		return
	}
	h.logger.Info("task published", "siteId", h.cfg.SiteID, "externalTaskId", data.Id,
		"disposition", reply.GetDisposition().String())
	respond(w, http.StatusOK, V213Response{
		IsSuccess: true, ReqId: req.ReqId, ErrorCode: codeOK, Message: "", Data: nil,
	})
}

// cancel 处理取消路由：仅取消等待态任务（WAIT_ONLY 由核心事务复核）。
func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	req, err := h.decodeRequest(r)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	data, err := parseIDData(req.Data)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	h.controlAction(w, req, data.Id, "cancel",
		rcsv1.ControlTaskRequest_CANCEL, rcsv1.ControlTaskRequest_WAIT_ONLY, nil)
}

// priority 处理调优先级路由（可选能力，未启用时业务拒绝）。
func (h *Handler) priority(w http.ResponseWriter, r *http.Request) {
	req, err := h.decodeRequest(r)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	if !h.cfg.EnablePriority {
		respond(w, http.StatusOK, V213Response{
			IsSuccess: false, ReqId: req.ReqId, ErrorCode: codeFeatureDisabled,
			Message: "优先级调整未启用",
		})
		return
	}
	var data PriorityData
	if err := requireKeys(req.Data, "Id", "Priority"); err != nil {
		h.writeError(w, fmt.Errorf("%w: %v", errInvalidRequest, err), req.ReqId)
		return
	}
	if err := json.Unmarshal(req.Data, &data); err != nil {
		h.writeError(w, fmt.Errorf("%w: Data 解析失败", errInvalidRequest), req.ReqId)
		return
	}
	cls, err := mapPriority(data.Priority)
	if err != nil {
		h.writeError(w, fmt.Errorf("%w: %v", errInvalidRequest, err), req.ReqId)
		return
	}
	h.controlAction(w, req, data.Id, "priority",
		rcsv1.ControlTaskRequest_CHANGE_PRIORITY, rcsv1.ControlTaskRequest_WAIT_ONLY, &cls)
}

// clear 处理强制清除路由（可选能力，仅终态任务 ARCHIVE）。
func (h *Handler) clear(w http.ResponseWriter, r *http.Request) {
	req, err := h.decodeRequest(r)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	if !h.cfg.EnableClear {
		respond(w, http.StatusOK, V213Response{
			IsSuccess: false, ReqId: req.ReqId, ErrorCode: codeFeatureDisabled,
			Message: "任务清除未启用",
		})
		return
	}
	data, err := parseIDData(req.Data)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	h.controlAction(w, req, data.Id, "clear", rcsv1.ControlTaskRequest_ARCHIVE,
		rcsv1.ControlTaskRequest_CONDITION_UNSPECIFIED, nil)
}

// parseIDData 校验并解析仅含外部任务 Id 的 Data。
func parseIDData(raw json.RawMessage) (IDData, error) {
	if err := requireKeys(raw, "Id"); err != nil {
		return IDData{}, fmt.Errorf("%w: %v", errInvalidRequest, err)
	}
	var data IDData
	if err := json.Unmarshal(raw, &data); err != nil {
		return IDData{}, fmt.Errorf("%w: Data 解析失败", errInvalidRequest)
	}
	return data, nil
}

// controlAction 是取消/优先级/清除的公共流程：按外部 Id 定位任务后执行控制操作。
// 请求已在调用方解析完成，避免二次读取请求体。
func (h *Handler) controlAction(w http.ResponseWriter, req V213Request, externalTaskID, route string,
	action rcsv1.ControlTaskRequest_Action, condition rcsv1.ControlTaskRequest_Condition,
	newPriority *rcsv1.TaskPriorityClass) {
	// 按外部任务键定位内部任务；D04 由替身核心返回，D05 起由核心持久查询。
	var task *rcsv1.TaskView
	err := h.callCore(context.Background(), func(ctx context.Context) error {
		var callErr error
		task, callErr = h.core.GetTask(ctx, &rcsv1.GetTaskRequest{
			Context: h.requestContext(req.ReqId),
			Lookup:  &rcsv1.GetTaskRequest_ExternalTaskId{ExternalTaskId: externalTaskID},
		})
		return callErr
	})
	if err != nil {
		h.writeCoreError(w, err, req.ReqId)
		return
	}
	controlReq := &rcsv1.ControlTaskRequest{
		Context:     h.requestContext(req.ReqId),
		OperationId: h.operationID(req.ClientId, route, req.ReqId),
		TaskId:      task.GetTaskId(),
		Action:      action,
		Condition:   condition,
		// 已认证 ClientId 作为操作者身份传给核心（Q04 外部身份绑定传递）。
		Actor: &rcsv1.BusinessActor{PrincipalId: req.ClientId},
	}
	if newPriority != nil {
		controlReq.NewPriorityClass = *newPriority
	}
	err = h.callCore(context.Background(), func(ctx context.Context) error {
		_, callErr := h.core.ControlTask(ctx, controlReq)
		return callErr
	})
	if err != nil {
		h.writeCoreError(w, err, req.ReqId)
		return
	}
	respond(w, http.StatusOK, V213Response{
		IsSuccess: true, ReqId: req.ReqId, ErrorCode: codeOK, Message: "", Data: nil,
	})
}

// status 处理任务状态查询路由：核心返回 WMS 投影并生成响应 Data。
func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	req, err := h.decodeRequest(r)
	if err != nil {
		h.writeError(w, err, req.ReqId)
		return
	}
	var data IDData
	if err := requireKeys(req.Data, "Id"); err != nil {
		h.writeError(w, fmt.Errorf("%w: %v", errInvalidRequest, err), req.ReqId)
		return
	}
	if err := json.Unmarshal(req.Data, &data); err != nil {
		h.writeError(w, fmt.Errorf("%w: Data 解析失败", errInvalidRequest), req.ReqId)
		return
	}
	var task *rcsv1.TaskView
	err = h.callCore(r.Context(), func(ctx context.Context) error {
		var callErr error
		task, callErr = h.core.GetTask(ctx, &rcsv1.GetTaskRequest{
			Context: h.requestContext(req.ReqId),
			Lookup:  &rcsv1.GetTaskRequest_ExternalTaskId{ExternalTaskId: data.Id},
		})
		return callErr
	})
	if err != nil {
		h.writeCoreError(w, err, req.ReqId)
		return
	}
	respond(w, http.StatusOK, V213Response{
		IsSuccess: true, ReqId: req.ReqId, ErrorCode: codeOK, Message: "",
		Data: taskStatusData(data.Id, task),
	})
}

// health 与 ready 保留进程存活与就绪探针。
func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"service":"rcs-api","status":"ok"}`))
}

func (h *Handler) ready(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"service":"rcs-api","status":"ready"}`))
}

// writeError 写入口校验与鉴权错误（按错误类别决定 HTTP 状态）。
func (h *Handler) writeError(w http.ResponseWriter, err error, reqID string) {
	h.logger.Info("v213 request rejected", "reason", err.Error())
	switch {
	case errors.Is(err, errSiteAccessDenied):
		respond(w, http.StatusForbidden, V213Response{
			IsSuccess: false, ReqId: reqID, ErrorCode: codeSiteAccessDenied, Message: err.Error(),
		})
	default:
		respond(w, http.StatusBadRequest, V213Response{
			IsSuccess: false, ReqId: reqID, ErrorCode: codeInvalidRequest, Message: err.Error(),
		})
	}
}

// writeCoreError 写核心调用错误映射结果。
func (h *Handler) writeCoreError(w http.ResponseWriter, err error, reqID string) {
	httpStatus, code, msg := mapCoreError(err)
	h.logger.Warn("core call failed", "reason", err.Error())
	respond(w, httpStatus, V213Response{
		IsSuccess: code == codeOK, ReqId: reqID, ErrorCode: code, Message: msg,
	})
}
