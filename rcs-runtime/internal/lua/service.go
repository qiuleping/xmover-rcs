package lua

// LuaRuntime gRPC 服务（D10）：LoadWorkflow 与 EvaluateNextStep。
// 只允许核心调用（08契约 §6）；本地以"允许调用站点"白名单表达调用范围
// （08契约 §1 部署清单配置允许的站点），站点私网 mTLS 在 D17 落实。

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
)

// Service 是 rcs-lua 的 LuaRuntime gRPC 实现。
type Service struct {
	rcsv1.UnimplementedLuaRuntimeServer
	rt      *Runtime
	allowed map[string]bool // 允许调用站点（核心站点白名单）
}

// NewService 构造 LuaRuntime 服务；allowedSites 为允许调用本运行器的站点集合。
func NewService(rt *Runtime, allowedSites []string) *Service {
	allowed := make(map[string]bool, len(allowedSites))
	for _, s := range allowedSites {
		if s != "" {
			allowed[s] = true
		}
	}
	return &Service{rt: rt, allowed: allowed}
}

// checkCaller 校验调用方站点是否在允许列表（越权调用拒绝）。
func (s *Service) checkCaller(ctx *rcsv1.RequestContext) error {
	if ctx == nil || !s.allowed[ctx.GetSiteId()] {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return nil
}

// LoadWorkflow 加载并缓存脚本（校验 ABI 与源码摘要）。
func (s *Service) LoadWorkflow(ctx context.Context, req *rcsv1.LoadWorkflowRequest) (*rcsv1.LoadWorkflowReply, error) {
	if err := s.checkCaller(req.GetContext()); err != nil {
		return nil, err
	}
	if err := platform.CheckPeerRole(ctx, "core"); err != nil {
		return nil, err
	}
	return s.rt.LoadWorkflow(req)
}

// EvaluateNextStep 求值下一步意图（沙箱、预算与输出规模控制）。
func (s *Service) EvaluateNextStep(ctx context.Context, req *rcsv1.EvaluateNextStepRequest) (*rcsv1.EvaluateNextStepReply, error) {
	if err := s.checkCaller(req.GetContext()); err != nil {
		return nil, err
	}
	if err := platform.CheckPeerRole(ctx, "core"); err != nil {
		return nil, err
	}
	return s.rt.Evaluate(ctx, req)
}
