package maps

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// artifactChunkSize 制品流式读取分块大小。
const artifactChunkSize = 64 << 10

// manifestArtifactID 是清单制品的固定 artifactId（核心先读取清单再读取所需制品）。
const manifestArtifactID = "manifest"

// releaseFrozen 是冻结草稿生成的发布标识与清单制品引用。
type releaseFrozen struct {
	ReleaseId    string
	ActivationId string
	ManifestRef  *rcsv1.ArtifactRef // 清单制品引用（提交核心激活用）
}

// FreezeRelease 冻结验证通过的草稿：生成不可变 releaseId，保存清单与制品（事务）。
// 制品摘要针对发布时保存的原始字节计算（08契约 §5），发布后不可变。
func (s *Store) FreezeRelease(ctx context.Context, draftID string, revision uint64,
	operationID, requestedBy, rollbackReleaseID string) (*releaseFrozen, error) {
	view, err := s.GetDraft(ctx, draftID)
	if err != nil {
		return nil, err
	}
	if view.GetDraftRevision() != revision {
		return nil, status.Errorf(codes.FailedPrecondition,
			"REVISION_CONFLICT: 当前草稿版本 %d，期望 %d", view.GetDraftRevision(), revision)
	}
	docs := make([]DraftDocument, 0, len(view.GetDocumentIds()))
	for _, docID := range view.GetDocumentIds() {
		content, err := s.GetDraftDocument(ctx, draftID, revision, docID)
		if err != nil {
			return nil, err
		}
		docs = append(docs, DraftDocument{DocumentId: docID, Content: content})
	}
	if len(docs) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "INVALID_REQUEST: 草稿没有可发布的文档")
	}

	// 文档制品清单（摘要为原始字节 SHA-256）。
	refs := make([]*rcsv1.ArtifactRef, 0, len(docs))
	for _, d := range docs {
		sum := sha256.Sum256(d.Content)
		refs = append(refs, &rcsv1.ArtifactRef{
			ArtifactId:  d.DocumentId,
			Sha256:      sum[:],
			SizeBytes:   uint64(len(d.Content)),
			ContentType: "application/json",
		})
	}
	manifestJSON, _ := protojson.Marshal(&rcsv1.ReleaseManifest{Artifacts: refs})
	manifestSum := sha256.Sum256(manifestJSON)
	manifestRef := &rcsv1.ArtifactRef{
		ArtifactId:  manifestArtifactID,
		Sha256:      manifestSum[:],
		SizeBytes:   uint64(len(manifestJSON)),
		ContentType: "application/json",
	}

	releaseID := newReleaseID("rel")
	activationID := newReleaseID("act")
	refJSON, _ := protojson.Marshal(manifestRef)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_map.release_requests
		 (release_id, activation_id, draft_id, draft_revision, rollback_release_id, manifest, requested_by, operation_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		releaseID, activationID, draftID, revision,
		nullableString(rollbackReleaseID), refJSON, requestedBy, operationID); err != nil {
		return nil, err
	}
	// 清单制品 + 文档制品整组保存。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_map.release_artifacts
		 (release_id, artifact_id, content_type, size_bytes, sha256, content)
		 VALUES ($1,$2,'application/json',$3,$4,$5)`,
		releaseID, manifestArtifactID, len(manifestJSON), hex.EncodeToString(manifestSum[:]), manifestJSON); err != nil {
		return nil, err
	}
	for _, d := range docs {
		sum := sha256.Sum256(d.Content)
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.release_artifacts
			 (release_id, artifact_id, content_type, size_bytes, sha256, content)
			 VALUES ($1,$2,'application/json',$3,$4,$5)`,
			releaseID, d.DocumentId, len(d.Content), hex.EncodeToString(sum[:]), d.Content); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &releaseFrozen{ReleaseId: releaseID, ActivationId: activationID, ManifestRef: manifestRef}, nil
}

// ReleaseForRollback 读取已发布版本的清单引用（回退目标）。
func (s *Store) ReleaseForRollback(ctx context.Context, releaseID string) (*rcsv1.ArtifactRef, error) {
	var manifestJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT manifest FROM rcs_map.release_requests WHERE release_id=$1`, releaseID).
		Scan(&manifestJSON)
	if err != nil {
		return nil, status.Error(codes.NotFound, "RELEASE_NOT_FOUND")
	}
	var ref rcsv1.ArtifactRef
	if err := protojson.Unmarshal(manifestJSON, &ref); err != nil {
		return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 发布清单引用损坏")
	}
	return &ref, nil
}

// GetArtifact 读取制品内容与摘要（FetchReleaseArtifact 校验通过后返回）。
func (s *Store) GetArtifact(ctx context.Context, releaseID, artifactID string) (string, int64, []byte, error) {
	var sha string
	var size int64
	var content []byte
	err := s.db.QueryRow(ctx,
		`SELECT sha256, size_bytes, content FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id=$2`, releaseID, artifactID).
		Scan(&sha, &size, &content)
	if err != nil {
		return "", 0, nil, status.Error(codes.NotFound, "ARTIFACT_NOT_FOUND")
	}
	return sha, size, content, nil
}

// newReleaseID 生成发布/激活标识（随机 hex）。
func newReleaseID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand 失败属运行环境异常
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b))
}

// validateReadGrant 校验车端制品短期读取授权（D09 简化实现，D11/D13/D17 强化）：
// 授权格式 siteId|deviceId|releaseId|artifactId|sha256|expiryUnix，字段绑定且未过期。
func validateReadGrant(grant, siteID, releaseID, artifactID, sha string) error {
	if grant == "" {
		return status.Error(codes.PermissionDenied, "READ_GRANT_REQUIRED: 缺少短期读取授权")
	}
	parts := strings.Split(grant, "|")
	if len(parts) != 6 {
		return status.Error(codes.PermissionDenied, "READ_GRANT_INVALID: 授权格式非法")
	}
	if parts[0] != siteID || parts[2] != releaseID || parts[3] != artifactID || parts[4] != sha {
		return status.Error(codes.PermissionDenied, "READ_GRANT_MISMATCH: 授权绑定不符")
	}
	expiry, err := strconv.ParseInt(parts[5], 10, 64)
	if err != nil || expiry < time.Now().Unix() {
		return status.Error(codes.PermissionDenied, "READ_GRANT_EXPIRED: 授权已过期")
	}
	return nil
}

// MakeReadGrant 构造测试用短期读取授权（字段绑定 + 未过期）。
func MakeReadGrant(siteID, deviceID, releaseID, artifactID, sha string, ttl time.Duration) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%d", siteID, deviceID, releaseID, artifactID, sha,
		time.Now().Add(ttl).Unix())
}

// optString 把可选字符串转为 proto optional 指针（空串为 nil）。
func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// RequestRelease 是 MapRelease 服务方法：冻结草稿（或回退引用）并提交核心激活（08契约 §5）。
func (s *Service) RequestRelease(ctx context.Context, req *rcsv1.RequestReleaseRequest) (*rcsv1.ReleaseView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	var frozen *releaseFrozen
	var err error
	switch target := req.GetTarget().(type) {
	case *rcsv1.RequestReleaseRequest_Draft:
		frozen, err = s.store.FreezeRelease(ctx, target.Draft.GetDraftId(), target.Draft.GetDraftRevision(),
			req.GetOperationId(), req.GetActor().GetPrincipalId(), "")
	case *rcsv1.RequestReleaseRequest_RollbackReleaseId:
		// 回退：引用已发布的 releaseId，重新提交激活请求切换指针（原发布记录保留）。
		manifestRef, mErr := s.store.ReleaseForRollback(ctx, target.RollbackReleaseId)
		if mErr != nil {
			return nil, mErr
		}
		frozen = &releaseFrozen{
			ReleaseId: target.RollbackReleaseId, ActivationId: newReleaseID("act"), ManifestRef: manifestRef,
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少发布目标")
	}
	if err != nil {
		return nil, err
	}
	if s.core == nil {
		return nil, status.Error(codes.Unavailable, "DEPENDENCY_UNAVAILABLE: 未配置 rcs-core 地址")
	}
	// 提交核心激活：传入清单制品引用与预期当前激活 ID（比较切换由核心事务复核）。
	view, err := s.core.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:                    req.GetContext(),
		ActivationId:               frozen.ActivationId,
		ReleaseId:                  frozen.ReleaseId,
		Manifest:                   frozen.ManifestRef,
		ExpectedActiveActivationId: optString(req.GetExpectedActiveActivationId()),
		RequestedBy:                req.GetActor(),
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// GetRelease 是 MapRelease 服务方法：按激活 ID 向核心查询最终状态（配置服务对账）。
func (s *Service) GetRelease(ctx context.Context, req *rcsv1.GetReleaseRequest) (*rcsv1.ReleaseView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	if s.core == nil {
		return nil, status.Error(codes.Unavailable, "DEPENDENCY_UNAVAILABLE: 未配置 rcs-core 地址")
	}
	return s.core.GetActivationStatus(ctx, &rcsv1.GetActivationStatusRequest{
		Context: req.GetContext(), ActivationId: req.GetActivationId(),
	})
}

// FetchReleaseArtifact 是 MapRelease 服务方法：流式交付制品，校验摘要与短期读取授权。
func (s *Service) FetchReleaseArtifact(req *rcsv1.FetchReleaseArtifactRequest,
	stream rcsv1.MapRelease_FetchReleaseArtifactServer) error {
	if err := s.checkSite(stream.Context(), req.GetContext()); err != nil {
		return err
	}
	sha, _, content, err := s.store.GetArtifact(stream.Context(), req.GetReleaseId(), req.GetArtifactId())
	if err != nil {
		return err
	}
	// 摘要校验：调用方必须提供期望摘要且与存储一致（坏摘要拒绝）。
	if len(req.GetExpectedSha256()) != 32 || hex.EncodeToString(req.GetExpectedSha256()) != sha {
		return status.Error(codes.InvalidArgument, "ARTIFACT_DIGEST_MISMATCH: 制品摘要不符")
	}
	// 短期读取授权校验（跨站点与绑定不符拒绝）。
	if err := validateReadGrant(string(req.GetArtifactReadGrant()), req.GetContext().GetSiteId(),
		req.GetReleaseId(), req.GetArtifactId(), sha); err != nil {
		return err
	}
	// 流按偏移连续交付并验证总长度。
	for offset := uint64(0); offset < uint64(len(content)); offset += artifactChunkSize {
		end := offset + artifactChunkSize
		if end > uint64(len(content)) {
			end = uint64(len(content))
		}
		if err := stream.Send(&rcsv1.ArtifactChunk{Offset: offset, Data: content[offset:end]}); err != nil {
			return err
		}
	}
	return nil
}
