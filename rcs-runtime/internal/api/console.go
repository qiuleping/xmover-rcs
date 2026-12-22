package api

// 控制台处置路由（22 控制台处置与权限契约，Q9–Q12）。
//
// 鉴权：只接受 RCS_API_CONSOLE_TOKENS 登记的 Bearer 令牌；未配置时 503
// CONSOLE_DISABLED，不回退到运维/策略令牌。令牌登记可带可读主体名
// （token:siteId:principalName），未配置时派生 console:<sha256 前 8 字节>；
// 主体写入 BusinessActor.principalId 供核心按动作授权与审计。真正的动作级
// 校验在 rcs-core，本层只做接入认证、站点匹配、参数校验与错误映射。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// maxConsoleBody 限制控制台请求体大小（导出筛选不含文件内容）。
const maxConsoleBody = 64 << 10

// registerConsoleRoutes 挂载控制台路由（22 契约 §4/§5/§6）。
func (h *AdminHandler) registerConsoleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/sites/{siteId}/callback-events/{eventId}/resend-preview", h.consolePreviewResend)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/callback-events/{eventId}/resend", h.consoleResend)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/callback-events", h.consoleListCallbackEvents)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/callback-events/{eventId}", h.consoleGetCallbackEvent)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/evidence/handovers", h.consoleListHandovers)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/evidence/handovers/{handoverId}", h.consoleGetHandover)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/evidence/commands", h.consoleListCommands)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/evidence-exports", h.consoleCreateExport)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/evidence-exports/{exportId}", h.consoleGetExport)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/evidence-exports/{exportId}/download", h.consoleDownloadExport)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/dispatch-reevaluations", h.consoleRequestReevaluation)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/dispatch-reevaluations/{reevaluationId}", h.consoleGetReevaluation)
	// D22 运营态势只读（V1.1「运营只读版」）：任务/设备/设施/资源/等待图/告警/生产控制面。
	h.registerConsoleReadRoutes(mux)
	// D23/D24 处置写入口（V1.2）：取消/暂停/恢复/改派、接管两段与双人确认令牌签发。
	h.registerConsoleWriteRoutes(mux)
}

// consoleAuth 校验控制台令牌与站点，返回主体身份与请求 ID。
// action 是本次尝试的动作码，用于拒绝审计（22 契约 §3.5）。
func (h *AdminHandler) consoleAuth(r *http.Request, siteID, action string) (string, string, error) {
	requestID := consoleRequestID(r)
	if len(h.cfg.ConsoleTokens) == 0 {
		return "", requestID, consoleHTTPError(codes.Unavailable, "CONSOLE_DISABLED",
			"未配置控制台令牌", nil)
	}
	if h.consoleClient == nil {
		return "", requestID, consoleHTTPError(codes.Unavailable, "DEPENDENCY_UNAVAILABLE",
			"核心 ConsoleOps 不可达", nil)
	}
	if siteID != h.cfg.SiteID {
		h.recordConsoleDenied(r, siteID, "console:unknown", action, "denied:SITE_ACCESS_DENIED")
		return "", requestID, consoleHTTPError(codes.PermissionDenied, "SITE_ACCESS_DENIED",
			"路径站点与网关站点不符", nil)
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		h.recordConsoleDenied(r, siteID, "console:unknown", action, "denied:UNAUTHORIZED")
		return "", requestID, consoleHTTPError(codes.Unauthenticated, "UNAUTHORIZED",
			"缺少控制台令牌", nil)
	}
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	credential, ok := h.cfg.ConsoleTokens[token]
	if !ok {
		// 运维/策略令牌不登记在控制台令牌集，按未登记拒绝。
		h.recordConsoleDenied(r, siteID, consolePrincipal(token), action, "denied:UNAUTHORIZED")
		return "", requestID, consoleHTTPError(codes.Unauthenticated, "UNAUTHORIZED",
			"控制台令牌未登记", nil)
	}
	principal := consoleCredentialPrincipal(token, credential)
	if credential.SiteID != siteID {
		h.recordConsoleDenied(r, siteID, principal, action, "denied:SITE_ACCESS_DENIED")
		return "", requestID, consoleHTTPError(codes.PermissionDenied, "SITE_ACCESS_DENIED",
			"令牌站点与路径站点不符", nil)
	}
	return principal, requestID, nil
}

// consoleCredentialPrincipal 返回登记的可读主体；未配置时回退令牌哈希身份。
func consoleCredentialPrincipal(token string, credential ConsoleCredential) string {
	if name := strings.TrimSpace(credential.PrincipalID); name != "" {
		return name
	}
	return consolePrincipal(token)
}

// consolePrincipal 从控制台令牌派生稳定身份（哈希前缀，不落原始令牌）。
func consolePrincipal(token string) string {
	if token == "" {
		return "console:unknown"
	}
	sum := sha256.Sum256([]byte(token))
	return "console:" + hex.EncodeToString(sum[:8])
}

// consoleRequestID 生成/透传请求流水并回显 X-Request-Id。
func consoleRequestID(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Request-Id")); v != "" {
		return v
	}
	return adminRequestID()
}

// consoleReqContext 构造内部请求上下文与操作身份（携带 ingress 门禁代次）。
func (h *AdminHandler) consoleReqContext(siteID, principal string,
	requestID string) (*rcsv1.RequestContext, *rcsv1.BusinessActor) {
	reqCtx := &rcsv1.RequestContext{SiteId: siteID, RequestId: requestID}
	if h.epoch != nil {
		reqCtx.DispatchEpoch = h.epoch()
	}
	return reqCtx, &rcsv1.BusinessActor{PrincipalId: principal}
}

// recordConsoleDenied 尽力登记控制台拒绝审计（失败仅记录日志）。
func (h *AdminHandler) recordConsoleDenied(r *http.Request, siteID, principal, action, result string) {
	if h.opsClient == nil {
		return
	}
	requestID := consoleRequestID(r)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if _, err := h.opsClient.RecordAudit(ctx, &rcsv1.RecordAuditRequest{
		Context: &rcsv1.RequestContext{SiteId: siteID, RequestId: requestID},
		Record: &rcsv1.AuditRecord{
			RequestId: requestID, PrincipalId: principal, Action: action,
			ObjectKey: r.URL.Path, Result: result,
		},
	}); err != nil {
		h.logger.Warn("console denied audit failed", "path", r.URL.Path, "error", err)
	}
}

// consoleHTTPError 构造携带稳定 reason 与 retryAfterMs 的错误响应。
func consoleHTTPError(code codes.Code, reason, message string, retryAfterMs *uint32) error {
	st := status.New(code, reason+": "+message)
	detail := &rcsv1.ErrorDetail{Reason: reason, RetryAfterMs: retryAfterMs}
	withDetail, err := st.WithDetails(detail)
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// readConsoleBody 读取并限制控制台请求体（64 KiB）。
func readConsoleBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxConsoleBody)
	return io.ReadAll(r.Body)
}

// decodeConsoleBody 严格解析请求体：先递归拒绝禁止字段（任意嵌套层），再用
// DisallowUnknownFields 拒绝其余未知字段。
func decodeConsoleBody(w http.ResponseWriter, r *http.Request, dst any,
	forbidden ...string) ([]byte, error) {
	body, err := readConsoleBody(w, r)
	if err != nil {
		return nil, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", "读取报文失败", nil)
	}
	if err := rejectConsoleFields(body, forbidden...); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return nil, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", "报文解析失败: "+err.Error(), nil)
	}
	return body, nil
}

// rejectConsoleFields 递归拒绝禁止字段（批量、报文改写、强制绕过），
// 顶层与嵌套对象/数组中的同名字段都返回 PAYLOAD_OVERRIDE_FORBIDDEN。
func rejectConsoleFields(body []byte, keys ...string) error {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", "报文解析失败", nil)
	}
	forbidden := make(map[string]bool, len(keys))
	for _, key := range keys {
		forbidden[key] = true
	}
	if path := findForbiddenField(raw, forbidden); path != "" {
		return consoleHTTPError(codes.InvalidArgument, "PAYLOAD_OVERRIDE_FORBIDDEN",
			"请求包含禁止字段 "+path, nil)
	}
	return nil
}

// findForbiddenField 深度遍历 JSON，返回首个禁止字段路径（键序稳定）。
func findForbiddenField(value any, forbidden map[string]bool) string {
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if forbidden[key] {
				return key
			}
			if sub := findForbiddenField(v[key], forbidden); sub != "" {
				return key + "." + sub
			}
		}
	case []any:
		for i, item := range v {
			if sub := findForbiddenField(item, forbidden); sub != "" {
				return "[" + strconv.Itoa(i) + "]." + sub
			}
		}
	}
	return ""
}

// writeConsoleJSON 输出控制台响应；disposition 按契约输出 created/replayed。
func (h *AdminHandler) writeConsoleJSON(w http.ResponseWriter, httpStatus int,
	msg proto.Message, disposition bool) {
	raw, err := protojson.Marshal(msg)
	if err != nil {
		h.writeErr(w, status.Error(codes.Internal, "INTERNAL_ERROR: 响应编码失败"))
		return
	}
	if disposition {
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err == nil {
			if v, ok := payload["disposition"].(string); ok {
				switch v {
				case "SUBMISSION_CREATED":
					payload["disposition"] = "created"
				case "SUBMISSION_REPLAYED":
					payload["disposition"] = "replayed"
				}
				raw, _ = json.Marshal(payload)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(raw)
}

// openConsole 完成鉴权、请求上下文构造与客户端检查的公共步骤。
func (h *AdminHandler) openConsole(w http.ResponseWriter, r *http.Request, action string) (
	*rcsv1.RequestContext, *rcsv1.BusinessActor, bool) {
	siteID := r.PathValue("siteId")
	principal, requestID, err := h.consoleAuth(r, siteID, action)
	if err != nil {
		w.Header().Set("X-Request-Id", requestID)
		h.writeErr(w, err)
		return nil, nil, false
	}
	w.Header().Set("X-Request-Id", requestID)
	reqCtx, actor := h.consoleReqContext(siteID, principal, requestID)
	return reqCtx, actor, true
}

// rejectAreaFilters 拒绝区域过滤参数（本期不做区域级数据过滤）。
func rejectAreaFilters(r *http.Request) error {
	for _, key := range []string{"areaId", "regionId", "scopeId"} {
		if _, ok := r.URL.Query()[key]; ok {
			return consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"不支持区域过滤参数 "+key, nil)
		}
	}
	return nil
}

// parseConsoleTimestamp 解析 RFC 3339 查询时间。
func parseConsoleTimestamp(raw, key string) (*timestamppb.Timestamp, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", key+" 时间格式非法", nil)
	}
	return timestamppb.New(t.UTC()), nil
}

// consolePageSizeFromQuery 读取分页大小，兼容 pageSize 与 limit 两种参数名。
func consolePageSizeFromQuery(r *http.Request) (uint32, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("pageSize"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("limit"))
	}
	return parseConsolePageSize(raw)
}

// parseConsolePageSize 解析分页大小。
func parseConsolePageSize(raw string) (uint32, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", "pageSize 非法", nil)
	}
	return uint32(v), nil
}

// parseOptionalUint32 解析可空无符号整数（用于 expectedDeliveryAttempt）。
func parseOptionalUint32(raw string) (*uint32, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return nil, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", "版本号非法", nil)
	}
	out := uint32(v)
	return &out, nil
}

// ---------- Q9 回传重投 ----------

// consolePreviewResend 预览单条回传重投。
func (h *AdminHandler) consolePreviewResend(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "callback.resend")
	if !ok {
		return
	}
	var in struct {
		DestinationId string `json:"destinationId"`
		Reason        string `json:"reason"`
	}
	_, err := decodeConsoleBody(w, r, &in, "payload", "reqId", "reqTime", "eventIds", "batch")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.PreviewCallbackResend(r.Context(), &rcsv1.PreviewCallbackResendRequest{
		Context: reqCtx, Actor: actor, EventId: r.PathValue("eventId"),
		DestinationId: in.DestinationId,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleResend 确认单条回传重投（202）。
func (h *AdminHandler) consoleResend(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "callback.resend")
	if !ok {
		return
	}
	var in struct {
		OperationId             string  `json:"operationId"`
		DestinationId           string  `json:"destinationId"`
		Reason                  string  `json:"reason"`
		ConfirmationToken       string  `json:"confirmationToken"`
		ExpectedDeliveryAttempt *uint32 `json:"expectedDeliveryAttempt"`
	}
	_, err := decodeConsoleBody(w, r, &in, "payload", "reqId", "reqTime", "eventIds", "batch")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ResendCallbackEvent(r.Context(), &rcsv1.ResendCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: r.PathValue("eventId"),
		OperationId: in.OperationId, DestinationId: in.DestinationId, Reason: in.Reason,
		ConfirmationToken: in.ConfirmationToken, ExpectedDeliveryAttempt: in.ExpectedDeliveryAttempt,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusAccepted, reply, true)
}

// consoleListCallbackEvents 分页查询回传事件。
func (h *AdminHandler) consoleListCallbackEvents(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "callback.read")
	if !ok {
		return
	}
	if err := rejectAreaFilters(r); err != nil {
		h.writeErr(w, err)
		return
	}
	from, err := parseConsoleTimestamp(r.URL.Query().Get("from"), "from")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	to, err := parseConsoleTimestamp(r.URL.Query().Get("to"), "to")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ListCallbackEvents(r.Context(), &rcsv1.ListCallbackEventsRequest{
		Context: reqCtx, Actor: actor, Status: r.URL.Query().Get("status"),
		DestinationId: r.URL.Query().Get("destinationId"), TaskId: r.URL.Query().Get("taskId"),
		From: from, To: to, PageSize: pageSize, PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleGetCallbackEvent 查询单事件详情（payload 默认返回脱敏快照）。
func (h *AdminHandler) consoleGetCallbackEvent(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "callback.read")
	if !ok {
		return
	}
	reply, err := h.consoleClient.GetCallbackEvent(r.Context(), &rcsv1.GetCallbackEventRequest{
		Context: reqCtx, Actor: actor, EventId: r.PathValue("eventId"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	if r.URL.Query().Get("includePayload") == "false" {
		reply.PayloadJson = ""
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// ---------- Q11 证据查询 ----------

// consoleListHandovers 分页查询交接明细。
func (h *AdminHandler) consoleListHandovers(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "evidence.read")
	if !ok {
		return
	}
	if err := rejectAreaFilters(r); err != nil {
		h.writeErr(w, err)
		return
	}
	from, err := parseConsoleTimestamp(r.URL.Query().Get("from"), "from")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	to, err := parseConsoleTimestamp(r.URL.Query().Get("to"), "to")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ListHandoverEvidence(r.Context(), &rcsv1.ListHandoverEvidenceRequest{
		Context: reqCtx, Actor: actor, TaskId: r.URL.Query().Get("taskId"),
		Outcome: r.URL.Query().Get("outcome"), From: from, To: to, PageSize: pageSize,
		PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleGetHandover 查询单条交接详情。
func (h *AdminHandler) consoleGetHandover(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "evidence.read")
	if !ok {
		return
	}
	reply, err := h.consoleClient.GetHandoverEvidence(r.Context(), &rcsv1.GetHandoverEvidenceRequest{
		Context: reqCtx, Actor: actor, HandoverId: r.PathValue("handoverId"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleListCommands 分页查询命令执行证据。
func (h *AdminHandler) consoleListCommands(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "evidence.read")
	if !ok {
		return
	}
	if err := rejectAreaFilters(r); err != nil {
		h.writeErr(w, err)
		return
	}
	from, err := parseConsoleTimestamp(r.URL.Query().Get("from"), "from")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	to, err := parseConsoleTimestamp(r.URL.Query().Get("to"), "to")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ListCommandEvidence(r.Context(), &rcsv1.ListCommandEvidenceRequest{
		Context: reqCtx, Actor: actor, TaskId: r.URL.Query().Get("taskId"),
		DeviceId: r.URL.Query().Get("deviceId"), From: from, To: to, PageSize: pageSize,
		PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// ---------- Q11 导出 ----------

// consoleCreateExport 创建异步导出（202）。
func (h *AdminHandler) consoleCreateExport(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "evidence.export")
	if !ok {
		return
	}
	var in struct {
		OperationId string         `json:"operationId"`
		Kind        string         `json:"kind"`
		Format      string         `json:"format"`
		Filters     map[string]any `json:"filters"`
		Reason      string         `json:"reason"`
	}
	_, err := decodeConsoleBody(w, r, &in, "payload", "artifact", "content")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	filters, err := parseExportFilters(in.Filters)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.CreateEvidenceExport(r.Context(), &rcsv1.CreateEvidenceExportRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationId,
		Kind: in.Kind, Format: in.Format, Reason: in.Reason,
		TaskId: filters.taskID, DestinationId: filters.destinationID, Status: filters.status,
		Outcome: filters.outcome, DeviceId: filters.deviceID, From: filters.from, To: filters.to,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusAccepted, reply, true)
}

// exportFilterInput 是解析后的导出筛选条件。
type exportFilterInput struct {
	taskID, destinationID, status, outcome, deviceID string
	from, to                                         *timestamppb.Timestamp
}

// parseExportFilters 校验筛选键（未知键拒绝），解析时间字段。
func parseExportFilters(raw map[string]any) (exportFilterInput, error) {
	var out exportFilterInput
	allowed := map[string]bool{
		"taskId": true, "destinationId": true, "status": true, "outcome": true,
		"deviceId": true, "from": true, "to": true,
	}
	for key := range raw {
		if !allowed[key] {
			return out, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"未知筛选键 "+key, nil)
		}
	}
	str := func(key string) (string, error) {
		v, ok := raw[key]
		if !ok || v == nil {
			return "", nil
		}
		s, ok := v.(string)
		if !ok {
			return "", consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"筛选键 "+key+" 必须为字符串", nil)
		}
		return s, nil
	}
	var err error
	if out.taskID, err = str("taskId"); err != nil {
		return out, err
	}
	if out.destinationID, err = str("destinationId"); err != nil {
		return out, err
	}
	if out.status, err = str("status"); err != nil {
		return out, err
	}
	if out.outcome, err = str("outcome"); err != nil {
		return out, err
	}
	if out.deviceID, err = str("deviceId"); err != nil {
		return out, err
	}
	from, err := str("from")
	if err != nil {
		return out, err
	}
	to, err := str("to")
	if err != nil {
		return out, err
	}
	if out.from, err = parseConsoleTimestamp(from, "from"); err != nil {
		return out, err
	}
	if out.to, err = parseConsoleTimestamp(to, "to"); err != nil {
		return out, err
	}
	return out, nil
}

// consoleGetExport 查询导出状态。
func (h *AdminHandler) consoleGetExport(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "evidence.export")
	if !ok {
		return
	}
	reply, err := h.consoleClient.GetEvidenceExport(r.Context(), &rcsv1.GetEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: r.PathValue("exportId"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleDownloadExport 下载已就绪制品（服务端流）。
func (h *AdminHandler) consoleDownloadExport(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "evidence.export")
	if !ok {
		return
	}
	exportID := r.PathValue("exportId")
	// 先取状态以设置响应头（未就绪/过期在此提前拒绝）。
	view, err := h.consoleClient.GetEvidenceExport(r.Context(), &rcsv1.GetEvidenceExportRequest{
		Context: reqCtx, Actor: actor, ExportId: exportID,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	stream, err := h.consoleClient.DownloadEvidenceExport(r.Context(),
		&rcsv1.DownloadEvidenceExportRequest{Context: reqCtx, Actor: actor, ExportId: exportID})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	// 核心在发送任何数据前完成制品读取与 SHA-256 预检，摘要不一致会作为首个
	// Recv 错误返回。必须先预读首块再写响应头，否则客户端只会收到 200 空响应，
	// 看不到 ARTIFACT_DIGEST_MISMATCH。
	first, err := stream.Recv()
	if err != nil && !errors.Is(err, io.EOF) {
		h.writeErr(w, err)
		return
	}
	contentType := "application/x-ndjson"
	filename := exportID + ".ndjson"
	if strings.EqualFold(view.GetFormat(), "CSV") {
		contentType = "text/csv"
		filename = exportID + ".csv"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Sha256", view.GetSha256())
	w.Header().Set("X-Row-Count", strconv.FormatUint(view.GetRowCount(), 10))
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	// 首块已确认成功，落盘后再继续拉剩余分片；此后不再改变状态码。
	for err == nil {
		if _, werr := w.Write(first.GetData()); werr != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		first, err = stream.Recv()
	}
	if !errors.Is(err, io.EOF) {
		h.logger.Warn("console export stream failed", "exportId", exportID, "error", err)
	}
}

// ---------- Q12 派发门禁复核 ----------

// consoleRequestReevaluation 申请重新评估（202）。
func (h *AdminHandler) consoleRequestReevaluation(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "dispatch.reevaluate")
	if !ok {
		return
	}
	var in struct {
		OperationId string `json:"operationId"`
		Target      struct {
			Type   string `json:"type"`
			TaskId string `json:"taskId"`
		} `json:"target"`
		ExpectedTaskVersion string   `json:"expectedTaskVersion"`
		Reason              string   `json:"reason"`
		EvidenceRefs        []string `json:"evidenceRefs"`
	}
	_, err := decodeConsoleBody(w, r, &in, "force", "override", "clearUnknown", "markFree",
		"skipEvidence", "payload")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	var expected *uint64
	if strings.TrimSpace(in.ExpectedTaskVersion) != "" {
		v, err := strconv.ParseUint(strings.TrimSpace(in.ExpectedTaskVersion), 10, 64)
		if err != nil {
			h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"expectedTaskVersion 非法", nil))
			return
		}
		expected = &v
	}
	reply, err := h.consoleClient.RequestDispatchReevaluation(r.Context(),
		&rcsv1.RequestDispatchReevaluationRequest{
			Context: reqCtx, Actor: actor, OperationId: in.OperationId,
			TargetType: in.Target.Type, TaskId: in.Target.TaskId,
			ExpectedTaskVersion: expected, Reason: in.Reason, EvidenceRefs: in.EvidenceRefs,
		})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusAccepted, reply, true)
}

// consoleGetReevaluation 查询复核状态。
func (h *AdminHandler) consoleGetReevaluation(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "dispatch.reevaluation.read")
	if !ok {
		return
	}
	reply, err := h.consoleClient.GetDispatchReevaluation(r.Context(),
		&rcsv1.GetDispatchReevaluationRequest{
			Context: reqCtx, Actor: actor, ReevaluationId: r.PathValue("reevaluationId"),
		})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}
