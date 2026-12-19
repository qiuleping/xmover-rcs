package core

// 策略运行时配置（D15 智能充电与算法策略，13 §5.1 热加载；20 提案生产入口）：
// 配置按 policyRevision 生效，任务受理时固定版本组合；调度域覆盖优先、站点默认
// 补齐。变更校验策略已注册、参数合法、基线可用，非法配置拒绝且当前版本不变。
//
// 写入语义（20 提案 §4/§5）：
//   - 每个 policyRevision 都是站点完整快照（copy-forward），旧 revision 不可变；
//   - 站点级排他锁串行化写入，锁内先复查 operationId 幂等账本（R2）；
//   - policy_revision_head 记录站点水位，remove 删空后的空快照仍可读取（R1）；
//   - 成功写入的业务行、幂等账本、版本头与审计在同一事务内提交。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 策略配置生产入口的审计动作与业务码（20 提案 §7/§8）。
const (
	policyAuditAction        = "policy.config.set"
	policyReasonInvalid      = "INVALID_REQUEST"
	policyReasonNotFound     = "POLICY_NOT_FOUND"
	policyReasonTargetGone   = "POLICY_TARGET_NOT_FOUND"
	policyReasonRevisionGone = "POLICY_REVISION_NOT_FOUND"
	policyReasonConflict     = "POLICY_REVISION_CONFLICT"
	policyReasonIdempotent   = "IDEMPOTENCY_CONFLICT"
	policyReasonParams       = "INVALID_PARAMS"
	policyReasonRegistry     = "POLICY_REGISTRY_MISSING"
)

// PolicyConfigInput 是写入策略配置的输入（DomainID 为空表示站点默认）。
// OperationID/PrincipalID/ExpectedRevision/Remove 由管理入口提供；兼容入口
// SetPolicyConfig 会自动生成 operationId。
type PolicyConfigInput struct {
	OperationID                   string
	PrincipalID                   string
	RequestID                     string
	ExpectedRevision              *uint64
	Remove                        bool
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

// PolicyApplyResult 是策略写入结果（Revision 为本次写入或重放对应的版本）。
type PolicyApplyResult struct {
	Revision    uint64
	Disposition rcsv1.SubmissionDisposition
}

// SetPolicyRegistry 注入策略注册表（配置校验用；启动装配后调用）。
func (s *Store) SetPolicyRegistry(reg *policy.Registry) {
	s.policyReg = reg
}

// SetPolicyConfig 校验并写入策略配置（兼容入口）：自动生成 operationId，
// 返回新版本号。管理入口应使用 ApplyPolicyConfig 以获得幂等与并发语义。
func (s *Store) SetPolicyConfig(ctx context.Context, siteID string, in PolicyConfigInput) (uint64, error) {
	if in.OperationID == "" {
		in.OperationID = "compat-" + newID()
	}
	if in.PrincipalID == "" {
		in.PrincipalID = "system"
	}
	res, err := s.ApplyPolicyConfig(ctx, siteID, in)
	return res.Revision, err
}

// ApplyPolicyConfig 写入或移除单 (kind, domainId) 策略配置，生成站点完整快照
// （20 提案 §5.2 固定顺序）。
func (s *Store) ApplyPolicyConfig(ctx context.Context, siteID string,
	in PolicyConfigInput) (PolicyApplyResult, error) {
	// 1. 归一化与入参校验（不触库）：默认值、kind/domainId/operationId、数值范围。
	norm, err := normalizePolicyInput(in)
	if err != nil {
		return PolicyApplyResult{}, err
	}
	hash := policyRequestHash(norm)

	// 2. 事务外快路径：已提交的 operationId 直接重放（不校验 expectedRevision）。
	res, found, err := lookupPolicyOperation(ctx, s.db, siteID, norm.OperationID,
		norm.PrincipalID, hash)
	if err != nil || found {
		return res, err
	}

	// 3. 事务 + 站点级排他锁。
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return PolicyApplyResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, siteID); err != nil {
		return PolicyApplyResult{}, err
	}

	// 4. 锁内复查幂等账本（R2 固定第一动作）：命中即重放，不读版本头、
	// 不比较 expectedRevision、不做注册表校验、不计算 next、不 copy-forward。
	res, found, err = lookupPolicyOperation(ctx, tx, siteID, norm.OperationID,
		norm.PrincipalID, hash)
	if err != nil {
		return PolicyApplyResult{}, err
	}
	if found {
		_ = tx.Rollback(ctx)
		s.recordPolicyReplay(ctx, siteID, norm, res.Revision)
		return res, nil
	}

	// 5. 读版本头（R1：不用 max(policy_revision)）。
	cur, err := currentPolicyRevision(ctx, tx, siteID)
	if err != nil {
		return PolicyApplyResult{}, err
	}

	// 6. expectedRevision presence 比较。
	if norm.ExpectedRevision != nil && *norm.ExpectedRevision != cur {
		return PolicyApplyResult{}, policyError(norm.RequestID, codes.Aborted,
			policyReasonConflict, "expectedRevision 与站点当前版本不一致")
	}

	// 7. 校验策略/基线注册与参数（remove 不校验策略）。
	if !norm.Remove {
		if err := s.validatePolicyInput(norm); err != nil {
			return PolicyApplyResult{}, err
		}
	}

	// 8. 计算 next（cur+1 不得溢出 bigint）。
	if cur >= math.MaxInt64 {
		return PolicyApplyResult{}, policyError(norm.RequestID, codes.InvalidArgument,
			policyReasonInvalid, "站点策略版本已达上限")
	}
	next := cur + 1

	// 9. 幂等占位：主键冲突说明并发同键已提交，回读后按一致性重放或冲突。
	tag, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.policy_config_operations
		 (site_id, operation_id, principal_id, request_hash, policy_revision)
		 VALUES ($1,$2,$3,$4,$5) ON CONFLICT (site_id, operation_id) DO NOTHING`,
		siteID, norm.OperationID, norm.PrincipalID, hash, int64(next))
	if err != nil {
		return PolicyApplyResult{}, err
	}
	if tag.RowsAffected() == 0 {
		res, found, err = lookupPolicyOperation(ctx, tx, siteID, norm.OperationID,
			norm.PrincipalID, hash)
		if err != nil {
			return PolicyApplyResult{}, err
		}
		if !found {
			return PolicyApplyResult{}, policyError(norm.RequestID, codes.AlreadyExists,
				policyReasonIdempotent, "同一 operationId 并发写入未完成")
		}
		_ = tx.Rollback(ctx)
		s.recordPolicyReplay(ctx, siteID, norm, res.Revision)
		return res, nil
	}

	// 10. 移除目标必须存在：失败不记账（本事务回滚，operation 占位一并撤销）。
	scope := policyScope(norm.Kind, norm.DomainID)
	if norm.Remove {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM rcs_core.policy_runtime_configs
			  WHERE site_id=$1 AND policy_revision=$2 AND domain_id=$3 AND policy_kind=$4)`,
			siteID, int64(cur), norm.DomainID, string(norm.Kind)).Scan(&exists); err != nil {
			return PolicyApplyResult{}, err
		}
		if !exists {
			return PolicyApplyResult{}, policyError(norm.RequestID, codes.NotFound,
				policyReasonTargetGone, "移除目标配置不存在")
		}
	}

	// 11. copy-forward：cur 的全部行复制为 next（完整快照）。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.policy_runtime_configs
		 (site_id, domain_id, policy_kind, policy_revision, policy_id, implementation_version,
		  interface_version, fallback_policy_id, fallback_implementation_version, parameters, enabled)
		 SELECT site_id, domain_id, policy_kind, $3, policy_id, implementation_version,
		        interface_version, fallback_policy_id, fallback_implementation_version, parameters, enabled
		 FROM rcs_core.policy_runtime_configs WHERE site_id=$1 AND policy_revision=$2`,
		siteID, int64(cur), int64(next)); err != nil {
		return PolicyApplyResult{}, err
	}

	// 12. 在 next 中删除目标行（写入=覆盖，移除=回落）。
	if _, err := tx.Exec(ctx,
		`DELETE FROM rcs_core.policy_runtime_configs
		 WHERE site_id=$1 AND policy_revision=$2 AND domain_id=$3 AND policy_kind=$4`,
		siteID, int64(next), norm.DomainID, string(norm.Kind)); err != nil {
		return PolicyApplyResult{}, err
	}

	// 13. 非移除写入目标行（归一化后的值）。
	if !norm.Remove {
		paramsJSON, err := json.Marshal(norm.Parameters)
		if err != nil {
			return PolicyApplyResult{}, policyError(norm.RequestID, codes.InvalidArgument,
				policyReasonParams, "参数编码失败")
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.policy_runtime_configs
			 (site_id, domain_id, policy_kind, policy_revision, policy_id, implementation_version,
			  interface_version, fallback_policy_id, fallback_implementation_version, parameters, enabled)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			siteID, norm.DomainID, string(norm.Kind), int64(next), norm.PolicyID,
			norm.ImplementationVersion, norm.InterfaceVersion,
			nullableString(norm.FallbackPolicyID), nullableString(norm.FallbackImplementationVersion),
			paramsJSON, norm.Enabled); err != nil {
			return PolicyApplyResult{}, err
		}
	}

	// 14. 推进版本头（R1）：revision 存在性的唯一判据。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.policy_revision_head (site_id, current_revision, updated_at)
		 VALUES ($1,$2,now())
		 ON CONFLICT (site_id) DO UPDATE
		 SET current_revision=EXCLUDED.current_revision, updated_at=now()`,
		siteID, int64(next)); err != nil {
		return PolicyApplyResult{}, err
	}

	// 15. 成功审计与业务同事务（审计失败则整体回滚）。
	detail, err := policyAuditDetail(norm, scope, cur, next)
	if err != nil {
		return PolicyApplyResult{}, err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId: norm.RequestID, PrincipalId: norm.PrincipalID, Action: policyAuditAction,
		ObjectKey: scope, Result: auditResultOK, Detail: detail,
	}); err != nil {
		return PolicyApplyResult{}, err
	}

	// 16. 提交。
	if err := tx.Commit(ctx); err != nil {
		return PolicyApplyResult{}, err
	}
	return PolicyApplyResult{
		Revision:    next,
		Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
	}, nil
}

// recordPolicyReplay 记录幂等重放审计（独立事务、尽力而为，不重复写业务行）。
func (s *Store) recordPolicyReplay(ctx context.Context, siteID string, in PolicyConfigInput,
	revision uint64) {
	detail, err := policyAuditDetail(in, policyScope(in.Kind, in.DomainID), revision, revision)
	if err != nil {
		return
	}
	_ = s.RecordAudit(ctx, siteID, &rcsv1.AuditRecord{
		RequestId: in.RequestID, PrincipalId: in.PrincipalID, Action: policyAuditAction,
		ObjectKey: policyScope(in.Kind, in.DomainID), Result: auditResultOK, Detail: detail,
	})
}

// policyAuditDetail 构造审计补充信息：只存参数摘要与变更键，不落原始参数值。
func policyAuditDetail(in PolicyConfigInput, scope string, before, after uint64) (string, error) {
	detail := map[string]any{
		"operationId":      in.OperationID,
		"scope":            scope,
		"beforeRevision":   before,
		"afterRevision":    after,
		"enabled":          in.Enabled,
		"removed":          in.Remove,
		"replayed":         before == after,
		"parametersDigest": policyParamsDigest(in.Parameters),
		"changedKeys":      policyParamKeys(in.Parameters),
	}
	if !in.Remove {
		detail["policyId"] = in.PolicyID
		detail["implementationVersion"] = in.ImplementationVersion
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return "", status.Error(codes.Internal, "INTERNAL_ERROR: 审计补充信息编码失败")
	}
	return string(raw), nil
}

// policyScope 返回配置作用域（审计对象键与日志定位）：kind 或 kind:domain。
func policyScope(kind contract.PolicyKind, domainID string) string {
	if domainID == "" {
		return string(kind)
	}
	return string(kind) + ":" + domainID
}

// policyParamKeys 返回参数键（排序后的稳定顺序）；空参数为空切片。
func policyParamKeys(params map[string]any) []string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// policyParamsDigest 返回参数规范 JSON 的 SHA-256 摘要（空参数为固定值）。
func policyParamsDigest(params map[string]any) string {
	if len(params) == 0 {
		return "sha256:-"
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "sha256:-"
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// normalizePolicyInput 归一化默认值并校验入参（20 提案 §3.1/§6，R3）。
func normalizePolicyInput(in PolicyConfigInput) (PolicyConfigInput, error) {
	// operationId：必填、1..128、字符集 [A-Za-z0-9._:-]。
	if in.OperationID == "" || len(in.OperationID) > 128 || !validPolicyToken(in.OperationID) {
		return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
			"operationId 缺失或非法（1..128，[A-Za-z0-9._:-]）")
	}
	if in.PrincipalID == "" {
		in.PrincipalID = "system"
	}
	// kind：四值白名单，非法值不得落到 POLICY_NOT_FOUND。
	switch in.Kind {
	case contract.KindAssignment, contract.KindRoute, contract.KindTraffic, contract.KindCharging:
	default:
		return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
			"kind 非法（assignment/route/traffic/charging）")
	}
	// domainId：只校验格式与长度，允许未登记域（R3）。
	if len(in.DomainID) > 64 || (in.DomainID != "" && !validPolicyToken(in.DomainID)) {
		return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
			"domainId 非法（<=64，[A-Za-z0-9._:-]）")
	}
	// expectedRevision 超过 bigint 上限时拒绝（避免被包装成 Unknown）。
	if in.ExpectedRevision != nil && *in.ExpectedRevision > math.MaxInt64 {
		return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
			"expectedRevision 超出范围")
	}
	if in.Remove {
		// 移除忽略策略字段：携带任一策略字段即视为冲突入参。
		if in.PolicyID != "" || in.ImplementationVersion != "" || in.InterfaceVersion != "" ||
			in.FallbackPolicyID != "" || in.FallbackImplementationVersion != "" ||
			len(in.Parameters) > 0 {
			return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
				"remove=true 不得携带策略字段")
		}
		return in, nil
	}
	// 主策略必填。
	if in.PolicyID == "" || in.ImplementationVersion == "" {
		return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
			"缺少策略标识或实现版本")
	}
	// interfaceVersion 空值归一 v1（避免空串覆盖数据库默认值）。
	if in.InterfaceVersion == "" {
		in.InterfaceVersion = "v1"
	}
	// fallback：声明基线时版本空值归一 1.0；未声明基线时版本必须为空。
	if in.FallbackPolicyID != "" {
		if in.FallbackImplementationVersion == "" {
			in.FallbackImplementationVersion = "1.0"
		}
	} else if in.FallbackImplementationVersion != "" {
		return in, policyError(in.RequestID, codes.InvalidArgument, policyReasonInvalid,
			"未声明 fallbackPolicyId 时不得携带 baseline 版本")
	}
	if in.Parameters == nil {
		in.Parameters = map[string]any{}
	}
	return in, nil
}

// validatePolicyInput 校验主策略、基线已注册且参数合法（13 §2）。
func (s *Store) validatePolicyInput(in PolicyConfigInput) error {
	if s.policyReg == nil {
		return policyError(in.RequestID, codes.Unavailable, policyReasonRegistry,
			"策略注册表未注入")
	}
	if _, ok := s.policyReg.Lookup(in.Kind, in.PolicyID, in.ImplementationVersion,
		in.InterfaceVersion); !ok {
		return policyError(in.RequestID, codes.InvalidArgument, policyReasonNotFound,
			"策略 "+string(in.Kind)+"|"+in.PolicyID+"|"+in.ImplementationVersion+"|"+
				in.InterfaceVersion+" 未注册")
	}
	if in.FallbackPolicyID != "" {
		if _, ok := s.policyReg.Lookup(in.Kind, in.FallbackPolicyID,
			in.FallbackImplementationVersion, in.InterfaceVersion); !ok {
			return policyError(in.RequestID, codes.InvalidArgument, policyReasonNotFound,
				"基线 "+string(in.Kind)+"|"+in.FallbackPolicyID+"|"+
					in.FallbackImplementationVersion+"|"+in.InterfaceVersion+" 未注册")
		}
	}
	if err := s.policyReg.ValidateParams(in.Kind, in.PolicyID, in.ImplementationVersion,
		in.InterfaceVersion, in.Parameters); err != nil {
		return policyErrorWithIssues(in.RequestID, codes.InvalidArgument, policyReasonParams,
			err.Error(), []*rcsv1.Issue{{
				Code: policyReasonParams, Severity: rcsv1.Issue_SEVERITY_BLOCKING,
				Message: err.Error(), Subject: policyScope(in.Kind, in.DomainID),
			}})
	}
	return nil
}

// policyRequestHash 计算幂等请求哈希：规范 JSON（键排序由 encoding/json 保证、
// 数字稳定表示）后 SHA-256；不覆盖 context.requestId 与 principal。
func policyRequestHash(in PolicyConfigInput) string {
	var expected any
	if in.ExpectedRevision != nil {
		expected = *in.ExpectedRevision
	}
	payload := map[string]any{
		"kind":                          string(in.Kind),
		"domainId":                      in.DomainID,
		"policyId":                      in.PolicyID,
		"implementationVersion":         in.ImplementationVersion,
		"interfaceVersion":              in.InterfaceVersion,
		"fallbackPolicyId":              in.FallbackPolicyID,
		"fallbackImplementationVersion": in.FallbackImplementationVersion,
		"parameters":                    in.Parameters,
		"enabled":                       in.Enabled,
		"remove":                        in.Remove,
		"expectedRevision":              expected,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// lookupPolicyOperation 按 (site, operationId) 读幂等账本：未命中返回 found=false；
// 命中但 principal/hash 不一致返回 IDEMPOTENCY_CONFLICT（不把他人结果返回给新操作者）。
func lookupPolicyOperation(ctx context.Context, q store.Querier, siteID, operationID,
	principalID, hash string) (PolicyApplyResult, bool, error) {
	var (
		principal string
		reqHash   string
		rev       int64
	)
	err := q.QueryRow(ctx,
		`SELECT principal_id, request_hash, policy_revision
		 FROM rcs_core.policy_config_operations WHERE site_id=$1 AND operation_id=$2`,
		siteID, operationID).Scan(&principal, &reqHash, &rev)
	if errors.Is(err, store.ErrNoRows) {
		return PolicyApplyResult{}, false, nil
	}
	if err != nil {
		return PolicyApplyResult{}, false, err
	}
	if principal != principalID || reqHash != hash {
		return PolicyApplyResult{}, false, status.Error(codes.AlreadyExists,
			policyReasonIdempotent+": 同一 operationId 的参数或操作者不一致")
	}
	return PolicyApplyResult{
		Revision:    uint64(rev),
		Disposition: rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED,
	}, true, nil
}

// LoadPolicyConfig 按版本加载站点策略配置；revision 为 0 时加载版本头当前版本。
// 域覆盖行（domain_id 非空）优先，站点默认补齐；空快照返回空配置（R1）。
func (s *Store) LoadPolicyConfig(ctx context.Context, siteID string, revision uint64) (*policy.Config, error) {
	head, err := currentPolicyRevision(ctx, s.db, siteID)
	if err != nil {
		return nil, err
	}
	if revision == 0 {
		revision = head
	} else if revision > head {
		return nil, policyError("", codes.NotFound, policyReasonRevisionGone, "策略版本不存在")
	}
	rows, err := s.db.Query(ctx,
		`SELECT domain_id, policy_kind, policy_id, implementation_version, interface_version,
		         fallback_policy_id, fallback_implementation_version, parameters, enabled
		 FROM rcs_core.policy_runtime_configs
		 WHERE site_id=$1 AND policy_revision=$2`, siteID, int64(revision))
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

// LoadPolicyConfigView 按版本读取配置视图（GET 语义，20 提案 §3.3）：domainId 为空
// 返回该版本全部行；非空返回该域有效组合，站点默认补齐的行 inherited=true 且
// domainId 回填空串（R3）。
func (s *Store) LoadPolicyConfigView(ctx context.Context, siteID string, revision uint64,
	domainID string) (*rcsv1.PolicyConfigView, error) {
	head, err := currentPolicyRevision(ctx, s.db, siteID)
	if err != nil {
		return nil, err
	}
	if revision == 0 {
		revision = head
	} else if revision > head {
		return nil, policyError("", codes.NotFound, policyReasonRevisionGone, "策略版本不存在")
	}
	view := &rcsv1.PolicyConfigView{PolicyRevision: revision, LatestRevision: head}
	if revision == 0 {
		return view, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT domain_id, policy_kind, policy_id, implementation_version, interface_version,
		         fallback_policy_id, fallback_implementation_version, parameters, enabled
		 FROM rcs_core.policy_runtime_configs
		 WHERE site_id=$1 AND policy_revision=$2 ORDER BY policy_kind, domain_id`,
		siteID, int64(revision))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type policyRow struct {
		domainID string
		cfg      *rcsv1.PolicyKindConfig
	}
	var all []policyRow
	for rows.Next() {
		var domainID, kind, policyID, implVer, ifaceVer string
		var fbPolicyID, fbImplVer *string
		var paramsJSON []byte
		var enabled bool
		if err := rows.Scan(&domainID, &kind, &policyID, &implVer, &ifaceVer,
			&fbPolicyID, &fbImplVer, &paramsJSON, &enabled); err != nil {
			return nil, err
		}
		item := &rcsv1.PolicyKindConfig{
			Kind: kind, DomainId: domainID, PolicyId: policyID,
			ImplementationVersion: implVer, InterfaceVersion: ifaceVer,
			FallbackPolicyId:              derefOrEmpty(fbPolicyID),
			FallbackImplementationVersion: derefOrEmpty(fbImplVer),
			Enabled:                       enabled,
		}
		if len(paramsJSON) > 0 {
			params := map[string]any{}
			if err := json.Unmarshal(paramsJSON, &params); err == nil {
				if st, err := structpb.NewStruct(params); err == nil {
					item.Parameters = st
				}
			}
		}
		all = append(all, policyRow{domainID: domainID, cfg: item})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if domainID == "" {
		for _, r := range all {
			view.Configs = append(view.Configs, r.cfg)
		}
		return view, nil
	}
	// 按域返回有效组合：域覆盖优先，站点默认补齐并标记 inherited。
	for _, kind := range policyKinds {
		var override, fallback *rcsv1.PolicyKindConfig
		for _, r := range all {
			if r.cfg.GetKind() != string(kind) {
				continue
			}
			if r.domainID == domainID {
				override = r.cfg
			} else if r.domainID == "" {
				fallback = r.cfg
			}
		}
		switch {
		case override != nil:
			view.Configs = append(view.Configs, override)
		case fallback != nil:
			item := proto.Clone(fallback).(*rcsv1.PolicyKindConfig)
			item.DomainId = ""
			item.Inherited = true
			view.Configs = append(view.Configs, item)
		}
	}
	return view, nil
}

// policyKinds 是策略类别的固定输出顺序（按域返回时保持稳定）。
var policyKinds = []contract.PolicyKind{
	contract.KindAssignment, contract.KindRoute, contract.KindTraffic, contract.KindCharging,
}

// currentPolicyRevision 返回站点当前策略版本（版本头，R1；无头按 0 处理）。
func currentPolicyRevision(ctx context.Context, q store.Querier, siteID string) (uint64, error) {
	var head int64
	if err := q.QueryRow(ctx,
		`SELECT coalesce((SELECT current_revision FROM rcs_core.policy_revision_head
		  WHERE site_id=$1), 0)`, siteID).Scan(&head); err != nil {
		return 0, err
	}
	if head < 0 {
		head = 0
	}
	return uint64(head), nil
}

// validPolicyToken 校验标识字符集（operationId/domainId 共用）。
func validPolicyToken(v string) bool {
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == ':', r == '-':
		default:
			return false
		}
	}
	return strings.TrimSpace(v) == v
}

// policyError 构造带 ErrorDetail 的业务错误（R3：所有策略错误附 ErrorDetail）。
func policyError(requestID string, code codes.Code, reason, msg string) error {
	return policyErrorWithIssues(requestID, code, reason, msg, nil)
}

// policyErrorWithIssues 构造带 ErrorDetail（可含校验问题列表）的业务错误。
func policyErrorWithIssues(requestID string, code codes.Code, reason, msg string,
	issues []*rcsv1.Issue) error {
	st, err := status.Newf(code, "%s: %s", reason, msg).
		WithDetails(&rcsv1.ErrorDetail{Reason: reason, RequestId: requestID, Issues: issues})
	if err != nil {
		return status.Error(code, reason)
	}
	return st.Err()
}
