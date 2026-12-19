package core

// 策略配置生产入口（20 提案 §2/§7/§8）：PolicyAdmin 服务实现。
// 写方法使用独立角色白名单（wms/policy，拒绝只读 ops），成功写入的业务行、
// 幂等账本、版本头与审计在 Store 同一事务内提交；校验失败与角色拒绝只写审计。

import (
	"context"
	"math"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// rolePolicy 是策略管理角色（写白名单）；只读运维角色 ops 不得写入。
const rolePolicy = "policy"

// SetPolicyConfig 写入或移除单 (kind, domainId) 策略配置（20 提案 §3.1）。
func (s *Service) SetPolicyConfig(ctx context.Context,
	req *rcsv1.SetPolicyConfigRequest) (*rcsv1.SetPolicyConfigReply, error) {
	reqID := req.GetContext().GetRequestId()
	principal := req.GetActor().GetPrincipalId()
	if err := s.checkSite(ctx, req.GetContext(), req.GetActor()); err != nil {
		return nil, err
	}
	// 写权限：允许 wms（网关）与 policy 角色，拒绝只读 ops 及其他角色。
	if err := s.checkPeerRole(ctx, roleWMS, rolePolicy); err != nil {
		s.recordAudit(ctx, reqID, principal, policyAuditAction,
			policyScope(contract.PolicyKind(req.GetKind()), req.GetDomainId()),
			"denied:ROLE_ACCESS_DENIED", map[string]any{"operationId": req.GetOperationId()})
		return nil, policyError(reqID, codes.PermissionDenied, "ROLE_ACCESS_DENIED",
			"调用方角色不允许写入策略配置")
	}
	in := PolicyConfigInput{
		OperationID:                   req.GetOperationId(),
		PrincipalID:                   principal,
		RequestID:                     reqID,
		ExpectedRevision:              req.ExpectedRevision,
		Remove:                        req.GetRemove(),
		Kind:                          contract.PolicyKind(req.GetKind()),
		DomainID:                      req.GetDomainId(),
		PolicyID:                      req.GetPolicyId(),
		ImplementationVersion:         req.GetImplementationVersion(),
		InterfaceVersion:              req.GetInterfaceVersion(),
		FallbackPolicyID:              req.GetFallbackPolicyId(),
		FallbackImplementationVersion: req.GetFallbackImplementationVersion(),
		Parameters:                    req.GetParameters().AsMap(),
		Enabled:                       req.GetEnabled(),
	}
	res, err := s.store.ApplyPolicyConfig(ctx, s.siteID, in)
	if err != nil {
		// 校验失败/冲突/移除目标缺失：不写业务行，仅登记尽力而为审计（§8.3）。
		s.recordAudit(ctx, reqID, principal, policyAuditAction,
			policyScope(in.Kind, in.DomainID), "error:"+policyReasonOf(err),
			map[string]any{"operationId": in.OperationID})
		return nil, err
	}
	s.logger.Info("policy config applied", "siteId", s.siteID,
		"operationId", in.OperationID, "scope", policyScope(in.Kind, in.DomainID),
		"revision", res.Revision, "disposition", res.Disposition.String())
	return &rcsv1.SetPolicyConfigReply{
		PolicyRevision: res.Revision, Disposition: res.Disposition,
	}, nil
}

// GetPolicyConfig 按版本读取配置视图（运维只读角色允许，20 提案 §3.3）。
func (s *Service) GetPolicyConfig(ctx context.Context,
	req *rcsv1.GetPolicyConfigRequest) (*rcsv1.PolicyConfigView, error) {
	reqID := req.GetContext().GetRequestId()
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, roleWMS, rolePolicy, "ops"); err != nil {
		return nil, policyError(reqID, codes.PermissionDenied, "ROLE_ACCESS_DENIED",
			"调用方角色不允许查询策略配置")
	}
	domainID := req.GetDomainId()
	if len(domainID) > 64 || (domainID != "" && !validPolicyToken(domainID)) {
		return nil, policyError(reqID, codes.InvalidArgument, policyReasonInvalid,
			"domainId 非法（<=64，[A-Za-z0-9._:-]）")
	}
	if req.GetRevision() > math.MaxInt64 {
		return nil, policyError(reqID, codes.InvalidArgument, policyReasonInvalid,
			"revision 超出范围")
	}
	return s.store.LoadPolicyConfigView(ctx, s.siteID, req.GetRevision(), domainID)
}

// policyReasonOf 从业务错误提取稳定原因码（status message 的 "REASON: ..." 前缀）。
func policyReasonOf(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return "UNKNOWN"
	}
	msg := st.Message()
	if i := strings.Index(msg, ":"); i > 0 {
		return strings.TrimSpace(msg[:i])
	}
	return msg
}
