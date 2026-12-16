package core

// 策略运行时配置（D15 智能充电与算法策略，13 §5.1 热加载）：
// 配置按 policyRevision 生效，任务受理时固定版本组合；调度域覆盖优先、站点默认
// 补齐。变更校验策略已注册、参数合法、基线可用，非法配置拒绝且当前版本不变。

import (
	"context"
	"encoding/json"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
	"rcs.local/runtime/internal/store"
)

// PolicyConfigInput 是写入策略配置的输入（DomainID 为空表示站点默认）。
type PolicyConfigInput struct {
	Kind                          contract.PolicyKind
	DomainID                      string
	PolicyID                      string
	ImplementationVersion         string
	InterfaceVersion              string
	FallbackPolicyID              string
	FallbackImplementationVersion string
	Parameters                    map[string]any
	Enabled                       bool
}

// SetPolicyRegistry 注入策略注册表（配置校验用；启动装配后调用）。
func (s *Store) SetPolicyRegistry(reg *policy.Registry) {
	s.policyReg = reg
}

// SetPolicyConfig 校验并写入策略配置：策略与基线已注册、参数合法后递增
// policyRevision 并写入新行（历史保留，旧任务绑定版本继续生效）。返回新版本号。
func (s *Store) SetPolicyConfig(ctx context.Context, siteID string, in PolicyConfigInput) (uint64, error) {
	if in.Kind == "" || in.PolicyID == "" || in.ImplementationVersion == "" {
		return 0, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少策略标识或实现版本")
	}
	// 校验主策略与基线均已注册（13 §2 参数按实现版本校验；停用主实现需兼容基线）。
	if s.policyReg == nil {
		return 0, status.Error(codes.FailedPrecondition, "POLICY_REGISTRY_MISSING: 策略注册表未注入")
	}
	if _, ok := s.policyReg.Lookup(in.Kind, in.PolicyID, in.ImplementationVersion, in.InterfaceVersion); !ok {
		return 0, status.Errorf(codes.InvalidArgument,
			"POLICY_NOT_FOUND: 策略 %s|%s|%s|%s 未注册",
			in.Kind, in.PolicyID, in.ImplementationVersion, in.InterfaceVersion)
	}
	if in.FallbackPolicyID != "" {
		fb := in.FallbackImplementationVersion
		if fb == "" {
			fb = "1.0"
		}
		if _, ok := s.policyReg.Lookup(in.Kind, in.FallbackPolicyID, fb, in.InterfaceVersion); !ok {
			return 0, status.Errorf(codes.InvalidArgument,
				"POLICY_NOT_FOUND: 基线 %s|%s|%s|%s 未注册",
				in.Kind, in.FallbackPolicyID, fb, in.InterfaceVersion)
		}
	}
	if err := s.policyReg.ValidateParams(in.Kind, in.PolicyID, in.ImplementationVersion,
		in.InterfaceVersion, in.Parameters); err != nil {
		return 0, status.Errorf(codes.InvalidArgument, "INVALID_PARAMS: %v", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rev, err := currentPolicyRevision(ctx, tx, siteID)
	if err != nil {
		return 0, err
	}
	next := rev + 1
	paramsJSON, err := json.Marshal(in.Parameters)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument, "INVALID_PARAMS: 参数编码失败: %v", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.policy_runtime_configs
		 (site_id, domain_id, policy_kind, policy_revision, policy_id, implementation_version,
		  interface_version, fallback_policy_id, fallback_implementation_version, parameters, enabled)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		siteID, in.DomainID, string(in.Kind), next, in.PolicyID, in.ImplementationVersion,
		in.InterfaceVersion, nullableString(in.FallbackPolicyID),
		nullableString(in.FallbackImplementationVersion), paramsJSON, in.Enabled); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return next, nil
}

// LoadPolicyConfig 按版本加载站点策略配置；revision 为 0 时加载当前最新版本。
// 域覆盖行（domain_id 非空）优先，站点默认补齐。
func (s *Store) LoadPolicyConfig(ctx context.Context, siteID string, revision uint64) (*policy.Config, error) {
	if revision == 0 {
		var max int64
		if err := s.db.QueryRow(ctx,
			`SELECT coalesce(max(policy_revision),0) FROM rcs_core.policy_runtime_configs WHERE site_id=$1`,
			siteID).Scan(&max); err != nil {
			return nil, err
		}
		revision = uint64(max)
	}
	rows, err := s.db.Query(ctx,
		`SELECT domain_id, policy_kind, policy_id, implementation_version, interface_version,
		         fallback_policy_id, fallback_implementation_version, parameters, enabled
		 FROM rcs_core.policy_runtime_configs
		 WHERE site_id=$1 AND policy_revision=$2`, siteID, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cfg := &policy.Config{
		SiteID: siteID, Revision: revision,
		ByKind:          make(map[contract.PolicyKind]policy.KindConfig),
		DomainOverrides: make(map[string]map[contract.PolicyKind]policy.KindConfig),
	}
	for rows.Next() {
		var domainID, kind, policyID, implVer, ifaceVer string
		var fbPolicyID, fbImplVer *string
		var paramsJSON []byte
		var enabled bool
		if err := rows.Scan(&domainID, &kind, &policyID, &implVer, &ifaceVer,
			&fbPolicyID, &fbImplVer, &paramsJSON, &enabled); err != nil {
			return nil, err
		}
		kc := policy.KindConfig{
			Kind: contract.PolicyKind(kind), PolicyID: policyID,
			ImplementationVersion: implVer, InterfaceVersion: ifaceVer,
			FallbackPolicyID:              derefOrEmpty(fbPolicyID),
			FallbackImplementationVersion: derefOrEmpty(fbImplVer),
			Parameters:                    make(map[string]any), Enabled: enabled,
		}
		if len(paramsJSON) > 0 {
			_ = json.Unmarshal(paramsJSON, &kc.Parameters)
		}
		if domainID != "" {
			if cfg.DomainOverrides[domainID] == nil {
				cfg.DomainOverrides[domainID] = make(map[contract.PolicyKind]policy.KindConfig)
			}
			cfg.DomainOverrides[domainID][kc.Kind] = kc
		} else {
			cfg.ByKind[kc.Kind] = kc
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// currentPolicyRevision 返回站点当前策略版本（无配置返回 0）。
func currentPolicyRevision(ctx context.Context, q store.Querier, siteID string) (uint64, error) {
	var max int64
	if err := q.QueryRow(ctx,
		`SELECT coalesce(max(policy_revision),0) FROM rcs_core.policy_runtime_configs WHERE site_id=$1`,
		siteID).Scan(&max); err != nil {
		return 0, err
	}
	return uint64(max), nil
}
