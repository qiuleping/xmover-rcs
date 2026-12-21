package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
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

// 清单格式支持集（A1/R13）：空值等价 v1，不向下游传递；v2 需清单版本四项非空。
const (
	manifestFormatV1 = "v1"
	manifestFormatV2 = "v2"
)

// manifestFormatCheck 是一次 A1 清单格式校验结果：reject 非空表示拒绝终态，
// issue 非空表示放行但需在响应与审计中记录的 Issue（空值按 v1 放行）。
type manifestFormatCheck struct {
	format string
	issue  *rcsv1.Issue
	reject *rcsv1.Issue
}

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
	var storedIssues []byte
	var storedEpoch int64
	proceed := false
	err = tx.QueryRow(ctx,
		`SELECT release_id, manifest, state, issues, site_epoch FROM rcs_core.activations
		 WHERE activation_id=$1 AND site_id=$2 FOR UPDATE`, activationID, siteID).
		Scan(&storedRelease, &storedManifest, &storedState, &storedIssues, &storedEpoch)
	switch {
	case err == nil:
		if storedRelease != releaseID || !bytes.Equal(normalizeJSON(storedManifest), normalizeJSON(manifestJSON)) {
			return nil, status.Error(codes.AlreadyExists,
				"IDEMPOTENCY_CONFLICT: 同 activationId 异参")
		}
		if storedState == actStateActive || storedState == actStateRejected || storedState == actStateSuperseded {
			// 终态原参幂等：返回已有结果（含持久化的校验 Issue 与当前生效指针）。
			// U11：已 active 且制品校验通过的激活跨代次保持有效，只刷新代次戳；
			// 不重放发布、不切换指针。
			if storedState == actStateActive {
				if _, uerr := tx.Exec(ctx,
					`UPDATE rcs_core.activations SET site_epoch=
					     COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$2),1),
					     updated_at=now()
					 WHERE activation_id=$1`, activationID, siteID); uerr != nil {
					return nil, uerr
				}
			}
			activeID, _ := s.repo.CurrentActivation(ctx, tx, siteID)
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return activationViewWithIssues(storedState, activationID, releaseID, activeID,
				decodeIssues(storedIssues)), nil
		}
		proceed = true // 原参且在途（waiting_drain/pending）：继续推进切换。
	case err != store.ErrNoRows:
		return nil, err
	}

	if !proceed {
		// D18/U11：新激活必须携带当前站点代次并通过 ingress 门禁；代次缺失按
		// 站点策略 observe/enforce 处理，旧或更大代次返回 STALE_EPOCH。
		var err error
		if ctx, err = s.checkRequest(ctx, siteID, req.GetContext().DispatchEpoch,
			ha.OpActivate, req.GetRequestedBy().GetPrincipalId()); err != nil {
			return nil, err
		}
		if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
			return nil, err
		}
		if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
			return nil, err
		}
		// 登记激活请求。
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.activations
			 (activation_id, site_id, release_id, manifest, state, expected_active, requested_by,
			  site_epoch)
			 VALUES ($1,$2,$3,$4,'pending',$5,$6,
			         COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$2),1))`,
			activationID, siteID, releaseID, manifestJSON,
			nullableString(req.GetExpectedActiveActivationId()), req.GetRequestedBy().GetPrincipalId()); err != nil {
			return nil, err
		}
	} else {
		// U11：pending/waiting_drain 激活用同一 activationId 在新代次重提，
		// 核心按 expectedActiveActivationId 重新校验，不新造 ID 规避幂等。
		var err error
		if ctx, err = s.checkRequest(ctx, siteID, req.GetContext().DispatchEpoch,
			ha.OpActivate, req.GetRequestedBy().GetPrincipalId()); err != nil {
			return nil, err
		}
		if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
			return nil, err
		}
		if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
			return nil, err
		}
		currentEpoch, _, err := currentSiteEpochQ(ctx, tx, siteID)
		if err != nil {
			return nil, err
		}
		if uint64(storedEpoch) != currentEpoch {
			// 跨代次重提：同一激活 ID 绑定到新代次，继续后续校验与切换。
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.activations SET site_epoch=$3, updated_at=now()
				 WHERE activation_id=$1 AND site_id=$2`,
				activationID, siteID, currentEpoch); err != nil {
				return nil, err
			}
		}
	}

	// A1/R13 清单格式判定：field 7 优先于清单本体。不支持的格式直接进入 REJECTED
	// 终态（OK + state=REJECTED），不进入 WAITING_DRAIN、不写激活指针、不准备车端地图。
	check := checkManifestFormat(req.GetFormatVersion())
	if check.reject != nil {
		return s.rejectActivation(ctx, tx, siteID, req, activationID, releaseID, check.reject)
	}
	var releaseIssues []*rcsv1.Issue
	if check.issue != nil {
		releaseIssues = append(releaseIssues, check.issue)
	}
	// v2 清单要求版本四项非空（A3）：核心在本事务内只读制品库核对；
	// 空值/v1 不读取清单（A1/A2），保持既有激活路径不变。
	if check.format == manifestFormatV2 {
		if issue := validateManifestVersions(ctx, tx, releaseID, manifest); issue != nil {
			return s.rejectActivation(ctx, tx, siteID, req, activationID, releaseID, issue)
		}
	} else if manifest != nil {
		// v1（legacy）：mapRevision 允许为空；非空时仍必须是 16 位小写十六进制
		// 内容哈希（23Q0 §11.5），否则同样拒绝，避免把非内容标识当版本使用。
		if issue := validateLegacyMapRevision(ctx, tx, releaseID, manifest); issue != nil {
			return s.rejectActivation(ctx, tx, siteID, req, activationID, releaseID, issue)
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
			conflictIssue := &rcsv1.Issue{
				Code:     "VERSION_CONFLICT",
				Severity: rcsv1.Issue_SEVERITY_BLOCKING,
				Message:  fmt.Sprintf("预期激活 %s，当前生效 %s", exp, current),
			}
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.activations SET state='rejected', issues=$2, updated_at=now()
				 WHERE activation_id=$1`, activationID,
				issueJSON([]*rcsv1.Issue{conflictIssue})); err != nil {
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
			// WAITING_DRAIN 可读原因：受影响调度域 + 仍绑定旧激活的在途任务明细，
			// 与状态同事务持久化，供 GetActivationStatus 反复读取（前端展示排空原因）。
			issues := append(append([]*rcsv1.Issue{}, releaseIssues...),
				buildDrainIssues(ctx, tx, siteID, current, releaseID, draining)...)
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.activations SET state='waiting_drain', issues=$2, updated_at=now()
				 WHERE activation_id=$1`, activationID, issueJSON(issues)); err != nil {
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
			return activationViewWithIssues(actStateWaitingDrain, activationID, releaseID, current,
				issues), nil
		}
	}

	// D09-1 地图落域：切换生效指针前把发布制品物化到执行域（调度域、调度图、
	// 资源授权与车辆归属）。投影与切换同事务：失败整体回滚，原执行图和生效指针
	// 不变，修复制品后可按原 activationId 重试。
	projection, err := s.projectRelease(ctx, tx, siteID, activationID, releaseID, manifest)
	if err != nil {
		return nil, err
	}

	// 原子切换生效指针并标记激活（校验 Issue 一并持久化，重建状态时仍可回读）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.activations SET state='active', issues=$2, updated_at=now()
		 WHERE activation_id=$1`, activationID, issueJSON(releaseIssues)); err != nil {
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
	return activationViewWithIssues(actStateActive, activationID, releaseID, activationID,
		releaseIssues), nil
}

// GetActivationStatus 按激活 ID 查询激活状态、校验 Issue 与当前生效指针（配置服务对账入口）。
func (s *Store) GetActivationStatus(ctx context.Context, siteID, activationID string) (*rcsv1.ReleaseView, error) {
	var releaseID, state string
	var issuesRaw []byte
	err := s.db.QueryRow(ctx,
		`SELECT release_id, state, issues FROM rcs_core.activations
		 WHERE activation_id=$1 AND site_id=$2`, activationID, siteID).
		Scan(&releaseID, &state, &issuesRaw)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "ACTIVATION_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	activeID, _ := s.repo.CurrentActivation(ctx, s.db, siteID)
	return activationViewWithIssues(state, activationID, releaseID, activeID,
		decodeIssues(issuesRaw)), nil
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

// activationViewWithIssues 构造 ReleaseView 并附加本次激活产生的 Issue
// （如空 formatVersion 按 v1 放行的 MANIFEST_FORMAT_ASSUMED_V1）。
func activationViewWithIssues(state, activationID, releaseID, activeID string,
	issues []*rcsv1.Issue) *rcsv1.ReleaseView {
	view := activationView(state, activationID, releaseID, activeID)
	for _, issue := range issues {
		if issue != nil {
			view.Issues = append(view.Issues, issue)
		}
	}
	return view
}

// issueJSON 把 Issue 列表编码为 activations.issues 的 JSONB 值（空列表写 []）。
// 单个 Issue 用 protojson 编码，保持字段名与接口一致，避免重复维护字段映射。
func issueJSON(issues []*rcsv1.Issue) []byte {
	raws := make([]json.RawMessage, 0, len(issues))
	for _, issue := range issues {
		if issue == nil {
			continue
		}
		raw, err := protojson.Marshal(issue)
		if err != nil {
			continue
		}
		raws = append(raws, raw)
	}
	out, err := json.Marshal(raws)
	if err != nil {
		return []byte("[]")
	}
	return out
}

// decodeIssues 还原 activations.issues 中的 Issue 列表；损坏条目跳过，
// 状态查询不因历史脏数据失败。
func decodeIssues(raw []byte) []*rcsv1.Issue {
	var raws []json.RawMessage
	if err := json.Unmarshal(raw, &raws); err != nil {
		return nil
	}
	issues := make([]*rcsv1.Issue, 0, len(raws))
	for _, r := range raws {
		var issue rcsv1.Issue
		if err := protojson.Unmarshal(r, &issue); err != nil {
			continue
		}
		issues = append(issues, &issue)
	}
	return issues
}

// maxDrainTaskIssues 限制 WAITING_DRAIN 视图列出的在途任务条数（其余按域汇总计数）。
const maxDrainTaskIssues = 20

// buildDrainIssues 构造 WAITING_DRAIN 的可读原因（18 §6）：受影响调度域与仍绑定
// 旧激活的在途任务明细。域从本次发布制品尽力解析，解析失败不影响排空判定本身。
func buildDrainIssues(ctx context.Context, tx store.Tx, siteID, currentActivationID,
	releaseID string, draining int) []*rcsv1.Issue {
	domains := releaseDomainIDs(ctx, tx, releaseID)
	issues := make([]*rcsv1.Issue, 0, len(domains)+maxDrainTaskIssues)
	if len(domains) == 0 {
		// 无法解析调度域时至少给出整体排空原因，不留「只有状态没有原因」。
		issues = append(issues, &rcsv1.Issue{
			Code:     "WAITING_DRAIN",
			Severity: rcsv1.Issue_SEVERITY_WARNING,
			Message: fmt.Sprintf("%d 个在途任务仍绑定激活 %s，需排空后切换",
				draining, currentActivationID),
		})
	}
	for _, domain := range domains {
		issues = append(issues, &rcsv1.Issue{
			Code: "WAITING_DRAIN", Subject: domain, ObjectId: domain,
			Severity: rcsv1.Issue_SEVERITY_WARNING,
			Message: fmt.Sprintf("调度域 %s 受本次发布影响；%d 个在途任务仍绑定激活 %s，需排空后切换",
				domain, draining, currentActivationID),
		})
	}
	rows, err := tx.Query(ctx,
		`SELECT task_id, external_task_id, state FROM rcs_core.tasks
		 WHERE site_id=$1 AND activation_id=$2 AND state NOT IN (9,10,11)
		 ORDER BY task_id LIMIT $3`,
		siteID, currentActivationID, maxDrainTaskIssues)
	if err != nil {
		return issues
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, externalID string
		var state int32
		if err := rows.Scan(&taskID, &externalID, &state); err != nil {
			return issues
		}
		issues = append(issues, &rcsv1.Issue{
			Code: "DRAIN_TASK_ACTIVE", Subject: taskID, ObjectId: taskID,
			Severity: rcsv1.Issue_SEVERITY_WARNING,
			Message: fmt.Sprintf("在途任务 %s（外部 %s，状态 %d）仍绑定激活 %s，等待终态后排空切换",
				taskID, externalID, state, currentActivationID),
		})
	}
	return issues
}

// releaseDomainIDs 从发布文档制品解析受影响调度域（地图 domainId、冲突组所有域、
// 设备配置 domainId、跨图连接两端域）；制品缺失或单文档解析失败时返回已解析部分。
func releaseDomainIDs(ctx context.Context, tx store.Tx, releaseID string) []string {
	rows, err := tx.Query(ctx,
		`SELECT artifact_id, content FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id<>$2 ORDER BY artifact_id`,
		releaseID, manifestArtifactID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	p := newReleaseProjection()
	for rows.Next() {
		var docID string
		var content []byte
		if err := rows.Scan(&docID, &content); err != nil {
			return nil
		}
		// 尽力解析：流程/策略等非执行域文档或损坏文档不产生域，不影响排空判定。
		_ = p.addDocument(docID, content)
	}
	return sortedKeys(p.domains)
}

// checkManifestFormat 按 A1 判定 ActivateReleaseRequest.formatVersion：
// 支持集 {"", "v1", "v2"}；空值等价 v1、放行并记 Issue（不读取清单）；
// 支持集外格式返回拒绝 Issue（UNSUPPORTED_MANIFEST_FORMAT）。
func checkManifestFormat(raw string) manifestFormatCheck {
	format := strings.TrimSpace(raw)
	switch format {
	case "":
		// core-first 窗口兼容旧 map：空值按 v1 放行，避免误拒全部 v1 激活。
		return manifestFormatCheck{format: manifestFormatV1, issue: &rcsv1.Issue{
			Code:     "MANIFEST_FORMAT_ASSUMED_V1",
			Severity: rcsv1.Issue_SEVERITY_INFO,
			Message:  "请求未声明 formatVersion，按 v1 放行（不读取清单）",
		}}
	case manifestFormatV1, manifestFormatV2:
		return manifestFormatCheck{format: format}
	default:
		return manifestFormatCheck{reject: &rcsv1.Issue{
			Code:     "UNSUPPORTED_MANIFEST_FORMAT",
			Severity: rcsv1.Issue_SEVERITY_BLOCKING,
			Message:  fmt.Sprintf("清单格式 %q 不在支持集 {\"\", \"v1\", \"v2\"}", raw),
		}}
	}
}

// validateManifestVersions 在激活事务内读取并核验 v2 清单的版本四项（A3/S-a）：
// releaseId/mapRevision/domainRevision/deviceProfileRevision 必填，
// workflowRevision/policyRevision 可空。读取或解析失败返回 MANIFEST_FETCH_FAILED。
func validateManifestVersions(ctx context.Context, tx store.Tx, releaseID string,
	ref *rcsv1.ArtifactRef) *rcsv1.Issue {
	content, err := loadVerifiedArtifact(ctx, tx, releaseID, ref)
	if err != nil {
		return &rcsv1.Issue{
			Code:     artifactIssueCode(err),
			Severity: rcsv1.Issue_SEVERITY_BLOCKING,
			Message:  fmt.Sprintf("读取发布清单失败: %v", err),
		}
	}
	var manifest rcsv1.ReleaseManifest
	if err := protojson.Unmarshal(content, &manifest); err != nil {
		return &rcsv1.Issue{
			Code:     "MANIFEST_FETCH_FAILED",
			Severity: rcsv1.Issue_SEVERITY_BLOCKING,
			Message:  fmt.Sprintf("发布清单无法解析: %v", err),
		}
	}
	versions := manifest.GetVersions()
	if versions == nil || versions.GetReleaseId() == "" || versions.GetMapRevision() == "" ||
		versions.GetDomainRevision() == "" || versions.GetDeviceProfileRevision() == "" {
		return &rcsv1.Issue{
			Code:     "MANIFEST_VERSIONS_MISSING",
			Severity: rcsv1.Issue_SEVERITY_BLOCKING,
			Message:  "v2 清单必填版本缺失（releaseId/mapRevision/domainRevision/deviceProfileRevision）",
		}
	}
	// mapRevision 是地图内容指纹（23Q0 §11.5）：必须是 16 位小写十六进制，禁止序号/
	// 人类可读标签；格式非法直接拒绝激活，不投影、不写 map_node_poses。
	if rev := versions.GetMapRevision(); !mapRevisionPattern.MatchString(rev) {
		return &rcsv1.Issue{
			Code:     manifestMapRevisionInvalid,
			Severity: rcsv1.Issue_SEVERITY_BLOCKING,
			Message: fmt.Sprintf("清单 mapRevision %q 必须是 16 位小写十六进制内容哈希",
				rev),
		}
	}
	return nil
}

// manifestMapRevisionInvalid 是清单地图版本格式非法的业务码（激活拒绝原因）。
const manifestMapRevisionInvalid = "MANIFEST_MAP_REVISION_INVALID"

// mapRevisionPattern 是地图内容版本的合法形态：16 位小写十六进制（23Q0 §11.5）。
var mapRevisionPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// validateLegacyMapRevision 校验 v1 清单的 mapRevision：允许为空（legacy），
// 非空必须符合内容哈希格式。v1 旧制品读取失败时保持既有激活路径（不新增拒绝）。
func validateLegacyMapRevision(ctx context.Context, tx store.Tx, releaseID string,
	ref *rcsv1.ArtifactRef) *rcsv1.Issue {
	content, err := loadVerifiedArtifact(ctx, tx, releaseID, ref)
	if err != nil {
		return nil
	}
	var manifest rcsv1.ReleaseManifest
	if err := protojson.Unmarshal(content, &manifest); err != nil {
		return nil
	}
	rev := manifest.GetVersions().GetMapRevision()
	if rev == "" || mapRevisionPattern.MatchString(rev) {
		return nil
	}
	return &rcsv1.Issue{
		Code:     manifestMapRevisionInvalid,
		Severity: rcsv1.Issue_SEVERITY_BLOCKING,
		Message:  fmt.Sprintf("清单 mapRevision %q 必须是 16 位小写十六进制内容哈希", rev),
	}
}

// artifactIssueCode 把制品读取错误映射为契约业务码：摘要/长度不符保留
// ARTIFACT_DIGEST_MISMATCH（A4），其余读取失败归 MANIFEST_FETCH_FAILED。
func artifactIssueCode(err error) string {
	if st, ok := status.FromError(err); ok {
		msg := st.Message()
		if idx := strings.Index(msg, ":"); idx > 0 {
			if code := strings.TrimSpace(msg[:idx]); code == "ARTIFACT_DIGEST_MISMATCH" {
				return code
			}
		}
	}
	return "MANIFEST_FETCH_FAILED"
}

// rejectActivation 把激活置为 REJECTED 终态并同事务写审计，返回 OK + state=REJECTED
// 的视图（契约 §5：激活被拒不产生 gRPC 错误码）。不写生效指针、不做投影。
func (s *Store) rejectActivation(ctx context.Context, tx store.Tx, siteID string,
	req *rcsv1.ActivateReleaseRequest, activationID, releaseID string,
	issue *rcsv1.Issue) (*rcsv1.ReleaseView, error) {
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.activations SET state='rejected', issues=$2, updated_at=now()
		 WHERE activation_id=$1`, activationID, issueJSON([]*rcsv1.Issue{issue})); err != nil {
		return nil, err
	}
	detail, _ := json.Marshal(map[string]any{
		"formatVersion": req.GetFormatVersion(),
		"issues":        []string{issue.GetCode()},
	})
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId:   req.GetContext().GetRequestId(),
		PrincipalId: req.GetRequestedBy().GetPrincipalId(),
		Action:      "release.activate", ObjectKey: activationID,
		Result: "error:" + issue.GetCode(), Detail: string(detail),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.ReleaseView{
		ActivationId: activationID, ReleaseId: releaseID,
		State: rcsv1.ReleaseView_REJECTED, Issues: []*rcsv1.Issue{issue},
	}, nil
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
	// D18：只读状态查询也校验站点代次，旧代次视图只作诊断（20 §3.3）。
	if err := s.store.checkDispatchEpoch(ctx, s.siteID,
		req.GetContext().DispatchEpoch, ha.OpQuery, "map"); err != nil {
		return nil, err
	}
	return s.store.GetActivationStatus(ctx, s.siteID, req.GetActivationId())
}

// GetActivationCapabilities 是 ReleaseActivation 服务方法：能力探测（N5/U1）。
// rcs-map 写 v2 清单前必须调用，返回 manifestFormats 含 "v2" 才允许冻结 v2；
// 旧核心无此方法时调用方收到 UNIMPLEMENTED（A6/A7）。
func (s *Service) GetActivationCapabilities(ctx context.Context,
	req *rcsv1.GetActivationCapabilitiesRequest) (*rcsv1.ActivationCapabilities, error) {
	if err := s.checkSite(ctx, req.GetContext(), nil); err != nil {
		return nil, err
	}
	if err := s.checkPeerRole(ctx, "map"); err != nil {
		return nil, err
	}
	return &rcsv1.ActivationCapabilities{
		ManifestFormats:          []string{manifestFormatV1, manifestFormatV2},
		MaxDocumentSchemaVersion: manifestFormatV2,
	}, nil
}
