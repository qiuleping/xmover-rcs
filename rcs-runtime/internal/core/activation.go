package core

import (
	"bytes"
	"context"
	"encoding/json"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 激活状态（rcsv1.ReleaseView.State 对应 pending/validating/waiting_drain/active/rejected/superseded）。
const (
	actStatePending      = "pending"
	actStateValidating   = "validating"
	actStateWaitingDrain = "waiting_drain"
	actStateActive       = "active"
	actStateRejected     = "rejected"
	actStateSuperseded   = "superseded"
)

// ActivateRelease 持久登记激活请求并完成校验、排空等待与比较切换（08契约 §5）。
//
// 语义：重复 activationId 原参返回已有结果、异参冲突；expectedActiveActivationId
// 与当前生效指针不匹配时拒绝；存在绑定其他激活版本的活跃任务时进入 WAITING_DRAIN，
// 否则在事务中原子切换生效指针。任务受理时绑定激活版本（新任务锁定版本）。
func (s *Store) ActivateRelease(ctx context.Context, siteID string,
	req *rcsv1.ActivateReleaseRequest) (*rcsv1.ReleaseView, error) {
	activationID := req.GetActivationId()
	releaseID := req.GetReleaseId()
	manifest := req.GetManifest()
	if activationID == "" || releaseID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 activationId 或 releaseId")
	}
	if err := validateArtifactRef(manifest); err != nil {
		return nil, err
	}
	manifestJSON, err := protojson.Marshal(manifest)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 清单引用编码失败: %v", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 站点级稳定锁（Q06 首发竞争）：空站点生效指针无行可锁，事务级 advisory lock
	// 串行化同一站点的激活切换，保证并发首次激活不产生覆盖（替代仅依赖指针行锁）。
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-activate:'||$1))`, siteID); err != nil {
		return nil, err
	}

	// 幂等/异参检查：同 activationId 原参在终态时返回已有结果，异参冲突；
	// 原参且仍处于 waiting_drain/pending 时跳过 INSERT 继续推进切换（排空后按原 ID 续激活）。
	var storedRelease string
	var storedManifest []byte
	var storedState string
	proceed := false
	err = tx.QueryRow(ctx,
		`SELECT release_id, manifest, state FROM rcs_core.activations
		 WHERE activation_id=$1 AND site_id=$2 FOR UPDATE`, activationID, siteID).
		Scan(&storedRelease, &storedManifest, &storedState)
	switch {
	case err == nil:
		if storedRelease != releaseID || !bytes.Equal(normalizeJSON(storedManifest), normalizeJSON(manifestJSON)) {
			return nil, status.Error(codes.AlreadyExists,
				"IDEMPOTENCY_CONFLICT: 同 activationId 异参")
		}
		if storedState == actStateActive || storedState == actStateRejected || storedState == actStateSuperseded {
			// 终态原参幂等：返回已有结果（含当前生效指针）。
			activeID, _ := s.repo.CurrentActivation(ctx, tx, siteID)
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return activationView(storedState, activationID, releaseID, activeID), nil
		}
		proceed = true // 原参且在途（waiting_drain/pending）：继续推进切换。
	case err != store.ErrNoRows:
		return nil, err
	}

	if !proceed {
		// 登记激活请求。
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.activations
			 (activation_id, site_id, release_id, manifest, state, expected_active, requested_by)
			 VALUES ($1,$2,$3,$4,'pending',$5,$6)`,
			activationID, siteID, releaseID, manifestJSON,
			nullableString(req.GetExpectedActiveActivationId()), req.GetRequestedBy().GetPrincipalId()); err != nil {
			return nil, err
		}
	}

	// 锁定生效指针行（并发发布串行化，原子切换；08契约 §5）。
	current, err := lockActiveRow(ctx, tx, siteID)
	if err != nil {
		return nil, err
	}

	// 比较切换：预期激活 ID 必须等于当前生效指针（可选字段）。
	if req.ExpectedActiveActivationId != nil {
		if exp := req.GetExpectedActiveActivationId(); exp != current {
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.activations SET state='rejected', updated_at=now()
				 WHERE activation_id=$1`, activationID); err != nil {
				return nil, err
			}
			// 拒绝也是业务变更：审计与事务同写（Q04 关键审计可靠）。
			if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
				RequestId:   req.GetContext().GetRequestId(),
				PrincipalId: req.GetRequestedBy().GetPrincipalId(),
				Action:      "release.activate", ObjectKey: activationID,
				Result: "error:VERSION_CONFLICT",
			}); err != nil {
				return nil, err
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return nil, status.Errorf(codes.FailedPrecondition,
				"VERSION_CONFLICT: 预期激活 %s，当前生效 %s", exp, current)
		}
	}

	// 排空等待：存在绑定其他激活版本的活跃任务时不切换指针。
	if current != "" && current != activationID {
		var draining int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.tasks
			 WHERE site_id=$1 AND activation_id=$2 AND state NOT IN (9,10,11)`,
			siteID, current).Scan(&draining); err != nil {
			return nil, err
		}
		if draining > 0 {
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.activations SET state='waiting_drain', updated_at=now()
				 WHERE activation_id=$1`, activationID); err != nil {
				return nil, err
			}
			// 进入排空是业务变更：审计与事务同写（Q04 关键审计可靠）。
			if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
				RequestId:   req.GetContext().GetRequestId(),
				PrincipalId: req.GetRequestedBy().GetPrincipalId(),
				Action:      "release.activate", ObjectKey: activationID, Result: auditResultOK,
			}); err != nil {
				return nil, err
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return activationView(actStateWaitingDrain, activationID, releaseID, current), nil
		}
	}

	// D09-1 地图落域：切换生效指针前把发布制品物化到执行域（调度域、调度图、
	// 资源授权与车辆归属）。投影与切换同事务：失败整体回滚，原执行图和生效指针
	// 不变，修复制品后可按原 activationId 重试。
	projection, err := s.projectRelease(ctx, tx, siteID, activationID, releaseID, manifest)
	if err != nil {
		return nil, err
	}

	// 原子切换生效指针并标记激活。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.activations SET state='active', updated_at=now()
		 WHERE activation_id=$1`, activationID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
		 VALUES ($1,$2,$3)
		 ON CONFLICT (site_id) DO UPDATE
		 SET activation_id=$2, release_id=$3, updated_at=now()`,
		siteID, activationID, releaseID); err != nil {
		return nil, err
	}
	// 激活生效是业务变更：审计与事务同写（Q04 关键审计可靠）；补充投影规模，
	// 便于按 activationId 核对落域结果（D09-1）。
	detailJSON, _ := json.Marshal(map[string]any{
		"releaseId": releaseID, "graphVersion": releaseID,
		"domains": projection.Domains, "edges": projection.Edges,
		"resources": projection.Resources, "vehicles": projection.Vehicles,
	})
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId:   req.GetContext().GetRequestId(),
		PrincipalId: req.GetRequestedBy().GetPrincipalId(),
		Action:      "release.activate", ObjectKey: activationID, Result: auditResultOK,
		Detail: string(detailJSON),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return activationView(actStateActive, activationID, releaseID, activationID), nil
}

// GetActivationStatus 按激活 ID 查询激活状态与当前生效指针（配置服务对账入口）。
func (s *Store) GetActivationStatus(ctx context.Context, siteID, activationID string) (*rcsv1.ReleaseView, error) {
	var releaseID, state string
	err := s.db.QueryRow(ctx,
		`SELECT release_id, state FROM rcs_core.activations
		 WHERE activation_id=$1 AND site_id=$2`, activationID, siteID).Scan(&releaseID, &state)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "ACTIVATION_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	activeID, _ := s.repo.CurrentActivation(ctx, s.db, siteID)
	return activationView(state, activationID, releaseID, activeID), nil
}

// lockActiveRow 锁定生效指针行（并发发布串行化），无行返回空串。
func lockActiveRow(ctx context.Context, tx store.Tx, siteID string) (string, error) {
	var id string
	err := tx.QueryRow(ctx,
		`SELECT activation_id FROM rcs_core.active_activation WHERE site_id=$1 FOR UPDATE`, siteID).Scan(&id)
	if err == store.ErrNoRows {
		return "", nil
	}
	return id, err
}

// validateArtifactRef 校验清单引用（ActivateReleaseRequest.Manifest）：摘要为 32 字节，长度非零。
func validateArtifactRef(m *rcsv1.ArtifactRef) error {
	if m == nil || m.GetArtifactId() == "" || len(m.GetSha256()) != 32 || m.GetSizeBytes() == 0 {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 制品摘要或长度非法（坏摘要）")
	}
	return nil
}

// normalizeJSON 规范化 JSON 字节用于幂等比较（字段顺序无关）。
func normalizeJSON(b []byte) []byte {
	var v any
	if json.Unmarshal(b, &v) == nil {
		if out, err := json.Marshal(v); err == nil {
			return out
		}
	}
	return b
}

// activationView 构造 ReleaseView。
func activationView(state, activationID, releaseID, activeID string) *rcsv1.ReleaseView {
	var st rcsv1.ReleaseView_State
	switch state {
	case actStatePending:
		st = rcsv1.ReleaseView_PENDING
	case actStateValidating:
		st = rcsv1.ReleaseView_VALIDATING
	case actStateWaitingDrain:
		st = rcsv1.ReleaseView_WAITING_DRAIN
	case actStateActive:
		st = rcsv1.ReleaseView_ACTIVE
	case actStateRejected:
		st = rcsv1.ReleaseView_REJECTED
	case actStateSuperseded:
		st = rcsv1.ReleaseView_SUPERSEDED
	default:
		st = rcsv1.ReleaseView_STATE_UNSPECIFIED
	}
	return &rcsv1.ReleaseView{
		ActivationId: activationID, ReleaseId: releaseID,
		State: st, ActiveActivationId: activeID,
	}
}

// ActivateRelease 是 ReleaseActivation 服务方法：登记并完成比较切换（站点隔离；
// 发布激活审计由存储事务同事务写入，Q04 关键审计可靠）。
func (s *Service) ActivateRelease(ctx context.Context, req *rcsv1.ActivateReleaseRequest) (*rcsv1.ReleaseView, error) {
	if err := s.checkSite(ctx, req.GetContext(), req.GetRequestedBy()); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, "map"); err != nil {
		return nil, err
	}
	return s.store.ActivateRelease(ctx, s.siteID, req)
}

// GetActivationStatus 是 ReleaseActivation 服务方法：按激活 ID 查询状态。
func (s *Service) GetActivationStatus(ctx context.Context, req *rcsv1.GetActivationStatusRequest) (*rcsv1.ReleaseView, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, "map"); err != nil {
		return nil, err
	}
	return s.store.GetActivationStatus(ctx, s.siteID, req.GetActivationId())
}
