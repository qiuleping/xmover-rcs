package core

// D18/L-01 降级授权授予与撤销的受控入口（V1.1 CLOSE 缺口）。
//
// 背景：degradation_grants 原先只能由内部 Store.GrantDegradedAuthorization 写入，
// 现场授予/撤销必须直连数据库。本文件把授予与撤销开放为受控写路由，语义严格
// 沿用 20双机接管设计.md §7.1/§9.3：
//   - 授予：双签至少两名不同审批人、禁止自批；范围=域/设施组/区域+在途限制+允许
//     动作；TTL 默认 30 分钟、最长 60 分钟、不续期（续期=新 grantId 重新审批）；
//     绑定站点当前代次与 timeline。
//   - 撤销：单人实名 + 逐条审计，立即生效；站点处于 ACTIVE_DEGRADED 时转
//     WRITE_PAUSED（由存储层在同一撤销路径内完成）。
//
// 授权与审计：动作码 ha.degrade.grant / ha.degrade.revoke 与 20 §12.2 C10 审计动作
// 同名，属高风险显式授权，不进入 seed 脚本默认集合。授予只登记授权、不自动切换
// 生产模式；模式迁移仍走 SetProductionState（本任务不新增模式切换入口）。

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// 降级授权动作码（console_grants.action 与审计 action 同值）。
const (
	consoleActionDegradeGrant  = "ha.degrade.grant"
	consoleActionDegradeRevoke = "ha.degrade.revoke"
)

// GrantDegradedAuthorization 授予降级授权：校验站点/角色/动作码与双签，再按当前
// 站点代次与 timeline 落库；返回的视图带 validNow 供前端即时展示。
func (s *Service) GrantDegradedAuthorization(ctx context.Context,
	req *rcsv1.GrantDegradedAuthorizationRequest) (*rcsv1.DegradedGrantView, error) {
	// 申请人是认证身份，请求体不得改写（自批校验与审计均以此为准）。
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionDegradeGrant, true)
	if err != nil {
		return nil, err
	}
	// 授予属“恢复前授权登记”：HA 门禁在 WRITE_PAUSED 下放行（ha.OpDegradeGrant），
	// 但仍要求持有生产租约且请求代次不落后。
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpDegradeGrant, principal); err != nil {
		return nil, consoleHAError(err)
	}

	grantID := strings.TrimSpace(req.GetGrantId())
	if !validDegradedGrantID(grantID) {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"grantId 必须为 1..128 位 [A-Za-z0-9._:-]", nil)
	}
	reason := strings.TrimSpace(req.GetReason())
	if err := validateReason(reason); err != nil {
		return nil, err
	}
	protection := strings.TrimSpace(req.GetProtectionLevel())
	if protection == "" {
		protection = ha.ProtectionDegraded
	}
	scope, err := degradedScopeFromProto(req.GetScope())
	if err != nil {
		return nil, err
	}
	evidence := make(map[string]any, len(req.GetEvidence()))
	for k, v := range req.GetEvidence() {
		evidence[k] = v
	}

	grant, err := s.store.GrantDegradedAuthorization(ctx, DegradedGrantInput{
		GrantID: grantID, SiteID: s.siteID, Scope: scope,
		ProtectionLevel: protection, Reason: reason, RequestedBy: principal,
		ApprovedBy: req.GetApprovedBy(), Ticket: strings.TrimSpace(req.GetTicket()),
		TTL: time.Duration(req.GetTtlSeconds()) * time.Second, Evidence: evidence,
	})
	if err != nil {
		return nil, wrapStoreErr(err, "授予降级授权")
	}
	// 新授权必然绑定当前代次与 timeline，validNow 直接按授权自身维度判定。
	return degradedGrantView(grant, time.Now().UTC(), grant.SiteEpoch, grant.TimelineID), nil
}

// RevokeDegradedAuthorization 撤销降级授权：单人实名 + 原因，立即生效并回写审计；
// 站点仍处于 ACTIVE_DEGRADED 时由存储层转为 WRITE_PAUSED。
func (s *Service) RevokeDegradedAuthorization(ctx context.Context,
	req *rcsv1.RevokeDegradedAuthorizationRequest) (*rcsv1.DegradedGrantView, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionDegradeRevoke, true)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.checkRequest(ctx, s.siteID, optionalEpoch(req.GetContext()),
		ha.OpDegradeRevoke, principal); err != nil {
		return nil, consoleHAError(err)
	}
	grantID := strings.TrimSpace(req.GetGrantId())
	if !validDegradedGrantID(grantID) {
		return nil, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
			"grantId 必须为 1..128 位 [A-Za-z0-9._:-]", nil)
	}
	reason := strings.TrimSpace(req.GetReason())
	if err := validateReason(reason); err != nil {
		return nil, err
	}
	if err := s.store.RevokeDegradedAuthorization(ctx, s.siteID, grantID, principal, reason); err != nil {
		if status.Code(err) == codes.NotFound {
			// 跨站点 grantId 与不存在同码：不泄露其它站点是否持有该授权。
			return nil, consoleError(codes.NotFound, "DEGRADED_GRANT_NOT_FOUND",
				"站点内无该有效降级授权", nil)
		}
		return nil, wrapStoreErr(err, "撤销降级授权")
	}
	grant, found, err := queryDegradedGrant(ctx, s.store.db, grantID)
	if err != nil {
		return nil, wrapStoreErr(err, "读取降级授权")
	}
	if !found {
		return nil, consoleError(codes.NotFound, "DEGRADED_GRANT_NOT_FOUND",
			"站点内无该有效降级授权", nil)
	}
	snap, err := s.store.loadEpochSnapshot(ctx, s.store.db, s.siteID)
	if err != nil {
		return nil, wrapStoreErr(err, "读取站点代次")
	}
	return degradedGrantView(grant, time.Now().UTC(), snap.Epoch, snap.TimelineID), nil
}

// degradedScopeFromProto 校验并归一化授权范围：允许动作必须是已登记动作名，
// 白名单去空白去重；未声明范围时按 U5 默认只保在途任务。
func degradedScopeFromProto(in *rcsv1.DegradedGrantScope) (ha.DegradedScope, error) {
	scope := ha.DegradedScope{
		Domains: in.GetDomains(), FacilityGroups: in.GetFacilityGroups(),
		Areas: in.GetAreas(), InFlightOnly: in.GetInFlightOnly(),
		AllowedActions: in.GetAllowedActions(),
	}.Normalize()
	for _, action := range scope.AllowedActions {
		if !ha.ValidAction(action) {
			return ha.DegradedScope{}, consoleError(codes.InvalidArgument, "INVALID_REQUEST",
				"scope.allowedActions 含未登记动作 "+action, nil)
		}
	}
	if !scope.InFlightOnly && len(scope.Domains) == 0 &&
		len(scope.FacilityGroups) == 0 && len(scope.Areas) == 0 &&
		len(scope.AllowedActions) == 0 {
		scope.InFlightOnly = true
	}
	return scope, nil
}

// validDegradedGrantID 校验授权 ID 形态（幂等键，与 operationId 同字符集）。
func validDegradedGrantID(grantID string) bool {
	if grantID == "" || len(grantID) > 128 {
		return false
	}
	for _, r := range grantID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == ':', r == '-':
		default:
			return false
		}
	}
	return true
}

// degradedGrantView 把授权记录投影为对外视图（生产控制面与授予/撤销响应共用）。
// epoch/timeline 为判定 validNow 的站点当前维度。
func degradedGrantView(grant *DegradedGrant, now time.Time, epoch, timeline uint64) *rcsv1.DegradedGrantView {
	if grant == nil {
		return &rcsv1.DegradedGrantView{Found: false}
	}
	valid, reason := grant.ValidAt(now, epoch, timeline)
	scopeJSON := "{}"
	if raw, err := json.Marshal(grant.Scope); err == nil {
		scopeJSON = string(raw)
	}
	return &rcsv1.DegradedGrantView{
		Found: true, GrantId: grant.GrantID, State: grant.State,
		ProtectionLevel: grant.ProtectionLevel, ApprovedBy: grant.ApprovedBy,
		RequestedBy: grant.RequestedBy, Ticket: grant.Ticket,
		GrantedAt: tsOrNil(grant.GrantedAt), ExpiresAt: tsOrNil(grant.ExpiresAt),
		RevokedAt: tsOrNilPtr(grant.RevokedAt), ValidNow: valid,
		InvalidReason: reason, ScopeJson: scopeJSON,
	}
}
