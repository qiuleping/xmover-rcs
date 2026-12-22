package api

// 运营态势只读路由（D22，V1.1「运营只读版」）。
//
// 鉴权沿用控制台方式：只接受 RCS_API_CONSOLE_TOKENS 登记的 Bearer 令牌，路径站点
// 必须与令牌站点一致；动作级授权由核心按 console_grants 判定（task.read /
// fleet.read / alarm.read / system.read）。本层只做参数解析、站点匹配与错误映射，
// 不写任何业务数据，也不承担处置语义（处置属 V1.2）。

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// registerConsoleReadRoutes 挂载 8 条只读路由（路径相对 /api/v1/sites/{siteId}）。
func (h *AdminHandler) registerConsoleReadRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/tasks", h.consoleListTasks)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/tasks/{taskId}", h.consoleGetTaskDetail)
	// D23/D24：按任务查接管工单（N04 第一、二段现状；只读，沿用 task.read）。
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/tasks/{taskId}/takeovers",
		h.consoleTaskTakeovers)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/devices", h.consoleListDevices)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/facilities", h.consoleListFacilities)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/resources", h.consoleGetResourceLedger)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/waiting-graph", h.consoleGetWaitingGraph)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/alarms", h.consoleListAlarms)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/console/production-state", h.consoleGetProductionState)
}

// consoleListTasks 分页查询任务：state/vehicleId/sourceId/q/from/to/pageSize/pageToken。
func (h *AdminHandler) consoleListTasks(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "task.read")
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
	reply, err := h.consoleClient.ListTasks(r.Context(), &rcsv1.ListTasksRequest{
		Context: reqCtx, Actor: actor,
		State: r.URL.Query().Get("state"), VehicleId: r.URL.Query().Get("vehicleId"),
		SourceId: r.URL.Query().Get("sourceId"), Query: consoleQueryText(r),
		From: from, To: to, PageSize: pageSize, PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleGetTaskDetail 返回任务详情聚合（?includePayload=false 可省略载荷子块）。
func (h *AdminHandler) consoleGetTaskDetail(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "task.read")
	if !ok {
		return
	}
	includePayload := true
	if raw := strings.TrimSpace(r.URL.Query().Get("includePayload")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"includePayload 只接受 true/false", nil))
			return
		}
		includePayload = v
	}
	reply, err := h.consoleClient.GetTaskDetail(r.Context(), &rcsv1.GetTaskDetailRequest{
		Context: reqCtx, Actor: actor, TaskId: r.PathValue("taskId"),
		IncludePayload: includePayload,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleListDevices 返回车辆清单与派发门禁只读值。
func (h *AdminHandler) consoleListDevices(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "fleet.read")
	if !ok {
		return
	}
	if err := rejectAreaFilters(r); err != nil {
		h.writeErr(w, err)
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ListDevices(r.Context(), &rcsv1.ListDevicesRequest{
		Context: reqCtx, Actor: actor,
		DomainId:     r.URL.Query().Get("domainId"),
		Dispatchable: r.URL.Query().Get("dispatchable"),
		Query:        consoleQueryText(r), PageSize: pageSize,
		PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleListFacilities 返回设施清单与未决动作。
func (h *AdminHandler) consoleListFacilities(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "fleet.read")
	if !ok {
		return
	}
	if err := rejectAreaFilters(r); err != nil {
		h.writeErr(w, err)
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ListFacilities(r.Context(), &rcsv1.ListFacilitiesRequest{
		Context: reqCtx, Actor: actor,
		Kind: r.URL.Query().Get("kind"), DomainId: r.URL.Query().Get("domainId"),
		State: r.URL.Query().Get("state"), Query: consoleQueryText(r),
		PageSize: pageSize, PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleGetResourceLedger 返回资源账本（占用/预约/冻结）。
func (h *AdminHandler) consoleGetResourceLedger(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "fleet.read")
	if !ok {
		return
	}
	if err := rejectAreaFilters(r); err != nil {
		h.writeErr(w, err)
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	onlyFrozen := false
	if raw := strings.TrimSpace(r.URL.Query().Get("onlyFrozen")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"onlyFrozen 只接受 true/false", nil))
			return
		}
		onlyFrozen = v
	}
	reply, err := h.consoleClient.GetResourceLedger(r.Context(), &rcsv1.GetResourceLedgerRequest{
		Context: reqCtx, Actor: actor, State: r.URL.Query().Get("state"),
		DomainId: r.URL.Query().Get("domainId"), OnlyFrozen: onlyFrozen,
		Query: consoleQueryText(r), PageSize: pageSize,
		PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleGetWaitingGraph 返回等待图只读快照。
func (h *AdminHandler) consoleGetWaitingGraph(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "fleet.read")
	if !ok {
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.GetWaitingGraph(r.Context(), &rcsv1.GetWaitingGraphRequest{
		Context: reqCtx, Actor: actor, DomainId: r.URL.Query().Get("domainId"),
		ResourceId: r.URL.Query().Get("resourceId"), PageSize: pageSize,
		PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleListAlarms 返回四类告警的只读派生视图。
func (h *AdminHandler) consoleListAlarms(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "alarm.read")
	if !ok {
		return
	}
	pageSize, err := consolePageSizeFromQuery(r)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	offline, err := parseUint32Query(r, "offlineAfterSeconds")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	waitTimeout, err := parseUint32Query(r, "waitTimeoutSeconds")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	backlog, err := parseUint32Query(r, "backlogThreshold")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	battery, err := parseFloatQuery(r, "batteryThreshold")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply, err := h.consoleClient.ListAlarms(r.Context(), &rcsv1.ListAlarmsRequest{
		Context: reqCtx, Actor: actor, Category: r.URL.Query().Get("category"),
		State: r.URL.Query().Get("state"), PageSize: pageSize,
		PageToken:           r.URL.Query().Get("pageToken"),
		OfflineAfterSeconds: offline, WaitTimeoutSeconds: waitTimeout,
		BatteryThreshold: battery, BacklogThreshold: backlog,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleGetProductionState 返回 D18 六视图只读快照。
// D-06：页面闸仍为 system.read（调度员可见），敏感字段由核心按
// system.read.sensitive 打码；本层不写库，只在每次请求后输出一条结构化
// access log，用 result 区分无权限（denied）与读失败（block_error）。
func (h *AdminHandler) consoleGetProductionState(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	siteID := r.PathValue("siteId")
	principal := h.consolePrincipalOf(r)
	reqCtx, actor, ok := h.openConsole(w, r, "system.read")
	if !ok {
		h.logProductionStateAccess(r, siteID, principal,
			w.Header().Get("X-Request-Id"), "denied", nil, time.Since(started))
		return
	}
	reply, err := h.consoleClient.GetProductionState(r.Context(),
		&rcsv1.GetProductionStateRequest{Context: reqCtx, Actor: actor})
	if err != nil {
		result := "block_error"
		if status.Code(err) == codes.PermissionDenied {
			result = "denied"
		}
		h.logProductionStateAccess(r, siteID, principal,
			w.Header().Get("X-Request-Id"), result, nil, time.Since(started))
		h.writeErr(w, err)
		return
	}
	result := "ok"
	switch {
	case len(reply.GetBlockErrors()) > 0:
		result = "block_error"
	case len(reply.GetRedactedFields()) > 0 || len(reply.GetRedactedBlocks()) > 0:
		result = "redacted"
	}
	h.logProductionStateAccess(r, siteID, principal,
		w.Header().Get("X-Request-Id"), result, reply, time.Since(started))
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consolePrincipalOf 从请求令牌派生主体身份，供拒绝路径写 access log 使用。
func (h *AdminHandler) consolePrincipalOf(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return "console:unknown"
	}
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	credential, ok := h.cfg.ConsoleTokens[token]
	if !ok {
		return consolePrincipal(token)
	}
	return consoleCredentialPrincipal(token, credential)
}

// logProductionStateAccess 输出生产态势读取的结构化访问日志。
// 只读路径不写审计表：成功读取（含打码/子块失败）仅记日志，403 拒绝仍由
// consoleAuth 的 recordConsoleDenied 写审计事件。
// result 取值：ok（全量）/ redacted（按字段打码）/ block_error（子块或整体读失败）
// / denied（页面动作码未授权或令牌/站点不符）。
func (h *AdminHandler) logProductionStateAccess(r *http.Request, siteID, principal,
	requestID, result string, reply *rcsv1.ProductionStateView, elapsed time.Duration) {
	attrs := []any{
		"path", r.URL.Path, "siteId", siteID, "principalId", principal,
		"requestId", requestID, "action", "system.read", "result", result,
		"durationMs", elapsed.Milliseconds(),
	}
	if reply != nil {
		attrs = append(attrs,
			"redactedFields", len(reply.GetRedactedFields()),
			"redactedBlocks", len(reply.GetRedactedBlocks()),
			"blockErrors", len(reply.GetBlockErrors()))
	}
	h.logger.Info("console production-state access", attrs...)
}

// consoleQueryText 读取模糊查询参数，兼容 q 与 query 两种写法。
func consoleQueryText(r *http.Request) string {
	if v := strings.TrimSpace(r.URL.Query().Get("q")); v != "" {
		return v
	}
	return strings.TrimSpace(r.URL.Query().Get("query"))
}

// parseUint32Query 解析可空无符号整数查询参数（缺省 0 表示未指定）。
func parseUint32Query(r *http.Request, key string) (uint32, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", key+" 非法", nil)
	}
	return uint32(v), nil
}

// parseFloatQuery 解析可空浮点查询参数（缺省 0 表示未指定）。
func parseFloatQuery(r *http.Request, key string) (float64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST", key+" 非法", nil)
	}
	return v, nil
}
