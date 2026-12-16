package api

// D17 运维只读接口（08契约 §1/§7，06部署恢复监控与验收 §3）：经站点授权路由
// 提供监控链路、回传积压、诊断缺样与业务影响投影，并按请求 ID 审计。
// 路由读核心 OpsStatus、rcs-periph 诊断，不写业务数据；运维节点故障不影响调度闭环。

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// opsDeadline 是运维查询的单次 RPC 预算（短超时：监控链路快速反馈）。
const opsDeadline = 1500 * time.Millisecond

// authorizeOps 校验运维路由的令牌与路径站点（不依赖 rcs-map 配置：
// 配置服务失联时运维与核心关键流程继续）。
func (h *AdminHandler) authorizeOps(r *http.Request, siteID string) (string, error) {
	if siteID != h.cfg.SiteID {
		h.recordDeniedAudit(r, siteID, "", "denied:SITE_ACCESS_DENIED")
		return "", status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED: 路径站点与网关站点不符")
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		h.recordDeniedAudit(r, siteID, "", "denied:UNAUTHORIZED")
		return "", status.Error(codes.Unauthenticated, "UNAUTHORIZED: 缺少管理令牌")
	}
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	registered, ok := h.cfg.AdminTokens[token]
	if !ok {
		h.recordDeniedAudit(r, siteID, operatorID(token), "denied:UNAUTHORIZED")
		return "", status.Error(codes.Unauthenticated, "UNAUTHORIZED: 管理令牌未登记")
	}
	if registered != siteID {
		h.recordDeniedAudit(r, siteID, operatorID(token), "denied:FORBIDDEN")
		return "", status.Error(codes.PermissionDenied, "FORBIDDEN: 令牌站点与路径站点不符")
	}
	return token, nil
}

// opsStatus 返回监控链路（依赖可达性）与业务影响（核心业务健康投影）。
func (h *AdminHandler) opsStatus(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	if _, err := h.authorizeOps(r, siteID); err != nil {
		h.writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), opsDeadline)
	defer cancel()

	// 监控链路：逐依赖探测（核心业务健康、rcs-map 查询、rcs-periph 能力查询）。
	// 业务错误（NotFound 等）证明链路可用；仅传输层失败（拒绝/超时）视为失联。
	deps := []map[string]any{
		probeDep(ctx, "core", func() error {
			_, err := h.opsClient.GetBusinessHealth(ctx, &rcsv1.RequestContext{SiteId: siteID})
			return err
		}),
	}
	if h.mapClient != nil {
		deps = append(deps, probeDep(ctx, "map", func() error {
			_, err := h.mapClient.GetRelease(ctx, &rcsv1.GetReleaseRequest{
				Context: &rcsv1.RequestContext{SiteId: siteID}, ActivationId: "ops-probe",
			})
			return err // NotFound 也证明可达
		}))
	}
	if h.periphClient != nil {
		deps = append(deps, probeDep(ctx, "periph", func() error {
			_, err := h.periphClient.GetCapabilities(ctx, &rcsv1.DeviceRequest{
				Context: &rcsv1.RequestContext{SiteId: siteID}, DeviceId: "ops-probe",
			})
			return err
		}))
	}

	// 业务影响：核心业务健康投影（任务/资源/激活版本/回传积压）。
	health, _ := h.opsClient.GetBusinessHealth(ctx, &rcsv1.RequestContext{SiteId: siteID})
	healthJSON, _ := protojson.Marshal(health)
	resp := map[string]any{
		"dependencies": deps,
		"health":       json.RawMessage(healthJSON),
	}
	h.writeJSONMap(w, http.StatusOK, resp)
}

// probeDep 探测单个依赖可达性并记录往返时延：传输层失败视为失联，
// 业务错误（NotFound 等）证明链路可用。
func probeDep(ctx context.Context, name string, call func() error) map[string]any {
	start := time.Now()
	err := call()
	return map[string]any{
		"name": name, "reachable": !isTransportError(err),
		"latencyMs": time.Since(start).Milliseconds(),
	}
}

// isTransportError 判断是否为传输层失败（连接拒绝/超时/未实现服务）。
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	return ok && (st.Code() == codes.Unavailable ||
		st.Code() == codes.DeadlineExceeded || st.Code() == codes.Unimplemented)
}

// opsOutboxBacklog 返回回传积压统计（未确认事件与待修复、最老积压龄期）。
func (h *AdminHandler) opsOutboxBacklog(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	if _, err := h.authorizeOps(r, siteID); err != nil {
		h.writeErr(w, err)
		return
	}
	if h.opsClient == nil {
		h.writeErr(w, status.Error(codes.Unavailable, "DEPENDENCY_UNAVAILABLE: 未配置 rcs-core"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), opsDeadline)
	defer cancel()
	reply, err := h.opsClient.GetOutboxBacklog(ctx, &rcsv1.RequestContext{SiteId: siteID})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, reply)
}

// opsDiagnostics 代理 rcs-periph 诊断查询：对象/指标/时间范围与分页，
// 结果带最新可信样本时间与 incomplete 标记（诊断缺样可观测）。
func (h *AdminHandler) opsDiagnostics(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	if _, err := h.authorizeOps(r, siteID); err != nil {
		h.writeErr(w, err)
		return
	}
	if h.periphClient == nil {
		h.writeErr(w, status.Error(codes.Unavailable, "DEPENDENCY_UNAVAILABLE: 未配置 rcs-periph"))
		return
	}
	q := r.URL.Query()
	req := &rcsv1.QueryDiagnosticsRequest{
		Context: &rcsv1.RequestContext{SiteId: siteID, RequestId: q.Get("requestId")},
	}
	if v := q.Get("subjectId"); v != "" {
		req.SubjectId = v
	}
	if v := q.Get("metricName"); v != "" {
		req.MetricName = v
	}
	if v := q.Get("from"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			req.FromTime = timestamppb.New(t)
		}
	}
	if v := q.Get("to"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			req.ToTime = timestamppb.New(t)
		}
	}
	if v := q.Get("pageSize"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			req.PageSize = uint32(n)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), opsDeadline)
	defer cancel()
	reply, err := h.periphClient.QueryDiagnostics(ctx, req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, reply)
}

// opsAudit 按请求 ID/操作者/动作/结果查询审计记录（越权调用可按 ID 审计）。
func (h *AdminHandler) opsAudit(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	if _, err := h.authorizeOps(r, siteID); err != nil {
		h.writeErr(w, err)
		return
	}
	if h.opsClient == nil {
		h.writeErr(w, status.Error(codes.Unavailable, "DEPENDENCY_UNAVAILABLE: 未配置 rcs-core"))
		return
	}
	q := r.URL.Query()
	req := &rcsv1.QueryAuditLogRequest{Context: &rcsv1.RequestContext{SiteId: siteID}}
	if v := q.Get("requestId"); v != "" {
		req.RequestId = v
	}
	if v := q.Get("principalId"); v != "" {
		req.PrincipalId = v
	}
	if v := q.Get("action"); v != "" {
		req.Action = v
	}
	if v := q.Get("result"); v != "" {
		req.Result = v
	}
	if v := q.Get("pageSize"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			req.PageSize = uint32(n)
		}
	}
	if v := q.Get("pageToken"); v != "" {
		req.PageToken = v
	}
	ctx, cancel := context.WithTimeout(r.Context(), opsDeadline)
	defer cancel()
	reply, err := h.opsClient.QueryAuditLog(ctx, req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, reply)
}

// writeJSONMap 以 JSON 输出运维响应（非 proto 消息用）。
func (h *AdminHandler) writeJSONMap(w http.ResponseWriter, httpStatus int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(v)
}
