package api

// D18/L-01 降级授权授予与撤销路由（V1.1 CLOSE 缺口）。
//
// 鉴权与其它控制台写路由一致：只接受 RCS_API_CONSOLE_TOKENS 登记的 Bearer 令牌，
// 路径站点必须与令牌站点一致；动作级授权由核心按 `console_grants` 判定
// （ha.degrade.grant / ha.degrade.revoke，显式授权）。本层只做接入认证、参数校验、
// 禁止字段拒绝与错误映射：
//   - 403：动作码未授权 / 站点越权（核心 ACTION_ACCESS_DENIED / SITE_ACCESS_DENIED）；
//   - 404：站点内无该有效授权（DEGRADED_GRANT_NOT_FOUND，跨站点同码不泄露）；
//   - 409：同 grantId 异参（IDEMPOTENCY_CONFLICT）或幂等重放（同参返回原记录）；
//   - 200：授权已登记/已撤销，响应体为 DegradedGrantView（含 validNow）。
//
// 申请人与撤销人身份来自认证令牌，请求体不得声明 requestedBy/state/epoch/
// grantedAt/expiresAt 等服务端字段（PAYLOAD_OVERRIDE_FORBIDDEN）。

import (
	"net/http"
	"strings"

	"google.golang.org/grpc/codes"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// registerConsoleDegradedRoutes 挂载降级授权授予与撤销路由。
func (h *AdminHandler) registerConsoleDegradedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/degraded-grants",
		h.consoleGrantDegraded)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/degraded-grants/{grantId}/revoke",
		h.consoleRevokeDegraded)
}

// consoleForbiddenDegradedFields 是降级授权请求体禁止出现的字段：授予范围、
// 申请人、站点代次、有效期与结论只能由服务端依据认证身份与库内状态生成。
var consoleForbiddenDegradedFields = []string{
	"requestedBy", "requested_by", "principalId", "principal_id",
	"siteId", "site_id", "state", "epoch", "siteEpoch", "site_epoch",
	"timelineId", "timeline_id", "grantedAt", "granted_at",
	"expiresAt", "expires_at", "revokedAt", "revoked_at",
	"validNow", "invalidReason", "scopeJson",
}

// consoleDegradedScopeBody 是授权范围请求体（字段与 proto DegradedGrantScope 对齐）。
type consoleDegradedScopeBody struct {
	Domains        []string `json:"domains"`
	FacilityGroups []string `json:"facilityGroups"`
	Areas          []string `json:"areas"`
	InFlightOnly   bool     `json:"inFlightOnly"`
	AllowedActions []string `json:"allowedActions"`
}

// consoleGrantDegradedBody 是授予降级授权请求体。
type consoleGrantDegradedBody struct {
	GrantId         string                   `json:"grantId"`
	Scope           consoleDegradedScopeBody `json:"scope"`
	ProtectionLevel string                   `json:"protectionLevel"`
	Reason          string                   `json:"reason"`
	ApprovedBy      []string                 `json:"approvedBy"`
	Ticket          string                   `json:"ticket"`
	TtlSeconds      uint32                   `json:"ttlSeconds"`
	Evidence        map[string]string        `json:"evidence"`
}

// consoleGrantDegraded 授予降级授权（双签 + 范围 + TTL，服务端绑定当前代次）。
func (h *AdminHandler) consoleGrantDegraded(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "ha.degrade.grant")
	if !ok {
		return
	}
	var in consoleGrantDegradedBody
	if _, err := decodeConsoleBody(w, r, &in, consoleForbiddenDegradedFields...); err != nil {
		h.writeErr(w, err)
		return
	}
	if strings.TrimSpace(in.GrantId) == "" {
		h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 grantId", nil))
		return
	}
	reply, err := h.consoleClient.GrantDegradedAuthorization(r.Context(),
		&rcsv1.GrantDegradedAuthorizationRequest{
			Context: reqCtx, Actor: actor, GrantId: in.GrantId,
			Scope: &rcsv1.DegradedGrantScope{
				Domains: in.Scope.Domains, FacilityGroups: in.Scope.FacilityGroups,
				Areas: in.Scope.Areas, InFlightOnly: in.Scope.InFlightOnly,
				AllowedActions: in.Scope.AllowedActions,
			},
			ProtectionLevel: in.ProtectionLevel, Reason: in.Reason,
			ApprovedBy: in.ApprovedBy, Ticket: in.Ticket,
			TtlSeconds: in.TtlSeconds, Evidence: in.Evidence,
		})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	// 只记授权维度与结论，不记审批人明细之外的敏感信息。
	h.logger.Info("degraded grant issued", "siteId", reqCtx.GetSiteId(),
		"grantId", reply.GetGrantId(), "approvedBy", len(reply.GetApprovedBy()),
		"expiresAt", reply.GetExpiresAt().AsTime(), "validNow", reply.GetValidNow())
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleRevokeDegradedBody 是撤销降级授权请求体（撤销人来自令牌）。
type consoleRevokeDegradedBody struct {
	Reason string `json:"reason"`
}

// consoleRevokeDegraded 撤销降级授权（立即生效；ACTIVE_DEGRADED 转 WRITE_PAUSED）。
func (h *AdminHandler) consoleRevokeDegraded(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "ha.degrade.revoke")
	if !ok {
		return
	}
	var in consoleRevokeDegradedBody
	if _, err := decodeConsoleBody(w, r, &in,
		append(consoleForbiddenDegradedFields, "grantId")...); err != nil {
		h.writeErr(w, err)
		return
	}
	grantID := r.PathValue("grantId")
	reply, err := h.consoleClient.RevokeDegradedAuthorization(r.Context(),
		&rcsv1.RevokeDegradedAuthorizationRequest{
			Context: reqCtx, Actor: actor, GrantId: grantID, Reason: in.Reason,
		})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("degraded grant revoked", "siteId", reqCtx.GetSiteId(),
		"grantId", grantID, "state", reply.GetState())
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}
