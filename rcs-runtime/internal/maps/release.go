package maps

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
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

// releaseCompiled 是发布冻结的编译结果（文档门禁、制品摘要、版本与清单）。
type releaseCompiled struct {
	docs         []DraftDocument
	refs         []*rcsv1.ArtifactRef
	manifest     *rcsv1.ReleaseManifest
	manifestJSON []byte
}

// artifactContentType 是地图文档发布制品的媒体类型（MAP-009 S2：protobuf 二进制）。
// 清单与读取授权仍按 JSON 编码；存量发布制品为 application/json，读取侧两种都兼容。
const artifactContentType = "application/x-protobuf"

// compileReleaseArtifacts 执行冻结的 CPU 段：一次性解码整站文档并完成只读门禁，
// 制品摘要、版本摘要与清单编码都复用同一份解码结果，避免逐文档二次解析。
// 文档制品以 protobuf 二进制保存；存量 JSON 文档在冻结时重新编码为二进制。
func compileReleaseArtifacts(releaseID string, snap *DraftSnapshot, format string) (*releaseCompiled, error) {
	decoded := decodeSnapshotDocs(snap)
	docs := make([]DraftDocument, 0, len(decoded))
	refs := make([]*rcsv1.ArtifactRef, 0, len(decoded))
	contents := make([][]byte, 0, len(decoded))
	for _, d := range decoded {
		// 发布门禁：只读文档只能查看或在新区块中重建，禁止冻结为发布制品。
		if d.compat == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
			return nil, status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_READ_ONLY: 文档 %s 为只读（含未知字段），不能发布", d.documentID)
		}
		if d.err != nil || d.doc == nil {
			return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 文档 %s 无法解析", d.documentID)
		}
		content := d.content
		if !d.binary {
			encoded, err := encodeDraftDocument(d.doc)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 文档 %s 编码失败", d.documentID)
			}
			content = encoded
		}
		docs = append(docs, DraftDocument{DocumentId: d.documentID, Content: content})
		contents = append(contents, content)
		sum := sha256.Sum256(content)
		refs = append(refs, &rcsv1.ArtifactRef{
			ArtifactId: d.documentID, Sha256: sum[:], SizeBytes: uint64(len(content)),
			ContentType: artifactContentType,
		})
	}
	if len(docs) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "INVALID_REQUEST: 草稿没有可发布的文档")
	}
	manifest := &rcsv1.ReleaseManifest{
		Artifacts:     refs,
		Versions:      releaseVersionsFromContents(releaseID, decoded, contents),
		FormatVersion: normalizeSchemaVersion(format),
	}
	manifestJSON, err := protojson.Marshal(manifest)
	if err != nil {
		return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 发布清单编码失败")
	}
	// 发布侧提前拦（23Q0 §11.5）：mapRevision 必须是 16 位小写十六进制内容哈希。
	// 核心激活校验仍是权威门禁，这里只避免非法版本进入制品库。
	if rev := manifest.GetVersions().GetMapRevision(); !mapRevisionFormatPattern.MatchString(rev) {
		return nil, status.Errorf(codes.InvalidArgument,
			"MAP_REVISION_FORMAT_INVALID: 清单 mapRevision %q 必须是 16 位小写十六进制内容哈希", rev)
	}
	return &releaseCompiled{docs: docs, refs: refs, manifest: manifest, manifestJSON: manifestJSON}, nil
}

// mapRevisionFormatPattern 是地图内容版本的合法形态（16 位小写十六进制）。
var mapRevisionFormatPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// FreezeRelease 冻结验证通过的草稿：生成不可变 releaseId，保存清单与制品（事务）。
// 制品摘要针对发布时保存的原始字节计算（08契约 §5），发布后不可变。
// 发布门禁（N4）：草稿含只读（未知字段）或无法解析的文档时拒绝发布，不生成制品。
// formatVersion 为清单格式版本（可选，缺省 v1）：v2 时清单必填版本四项
// （releaseId/mapRevision/domainRevision/deviceProfileRevision），空值写为 "v1"。
func (s *Store) FreezeRelease(ctx context.Context, draftID string, revision uint64,
	operationID, requestedBy, rollbackReleaseID string, formatVersion ...string) (*releaseFrozen, error) {
	snap, err := s.LoadSnapshot(ctx, draftID, revision)
	if err != nil {
		return nil, err
	}
	format := ""
	if len(formatVersion) > 0 {
		format = formatVersion[0]
	}
	if snap.Revision != int64(revision) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"REVISION_CONFLICT: 当前草稿版本 %d，期望 %d", snap.Revision, revision)
	}

	releaseID := newReleaseID("rel")
	activationID := newReleaseID("act")
	compiled, err := compileReleaseArtifacts(releaseID, snap, format)
	if err != nil {
		return nil, err
	}
	manifest := compiled.manifest
	manifestJSON := compiled.manifestJSON
	manifestSum := sha256.Sum256(manifestJSON)
	manifestRef := &rcsv1.ArtifactRef{
		ArtifactId:  manifestArtifactID,
		Sha256:      manifestSum[:],
		SizeBytes:   uint64(len(manifestJSON)),
		ContentType: "application/json",
	}
	refJSON, _ := protojson.Marshal(manifestRef)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_map.release_requests
		 (release_id, activation_id, draft_id, draft_revision, rollback_release_id, manifest,
		  requested_by, operation_id, base_release_id, format_version)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		releaseID, activationID, draftID, revision,
		nullableString(rollbackReleaseID), refJSON, requestedBy, operationID,
		nullableString(snap.BaseReleaseID), manifest.GetFormatVersion()); err != nil {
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
	for i, d := range compiled.docs {
		ref := compiled.refs[i]
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.release_artifacts
			 (release_id, artifact_id, content_type, size_bytes, sha256, content)
			 VALUES ($1,$2,$3,$4,$5,$6)`,
			releaseID, d.DocumentId, ref.GetContentType(), len(d.Content),
			hex.EncodeToString(ref.GetSha256()), d.Content); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &releaseFrozen{ReleaseId: releaseID, ActivationId: activationID, ManifestRef: manifestRef}, nil
}

// releaseVersionsFromContents 从已解码文档与最终制品内容生成版本集合
// （不重复 protojson 解析；摘要取发布时保存的二进制字节）。
func releaseVersionsFromContents(releaseID string, decoded []decodedDoc, contents [][]byte) *rcsv1.VersionSet {
	mapHash := sha256.New()
	domainHash := sha256.New()
	profileHash := sha256.New()
	domains := make(map[string]bool)
	// decoded 已按快照 documentId 排序，摘要可复现。
	for i, d := range decoded {
		if d.err != nil || d.doc == nil || i >= len(contents) {
			continue
		}
		content := contents[i]
		switch {
		case d.doc.GetMapDocument() != nil:
			mapHash.Write([]byte(d.documentID))
			mapHash.Write(content)
			for _, cg := range d.doc.GetMapDocument().GetConflictGroups() {
				domains[cg.GetOwnerDomainId()] = true
			}
			if dm := d.doc.GetMapDocument().GetDomainId(); dm != "" {
				domains[dm] = true
			}
		case d.doc.GetDeviceProfile() != nil:
			profileHash.Write([]byte(d.documentID))
			profileHash.Write(content)
		}
	}
	domainIDs := make([]string, 0, len(domains))
	for dm := range domains {
		domainIDs = append(domainIDs, dm)
	}
	sort.Strings(domainIDs)
	for _, dm := range domainIDs {
		domainHash.Write([]byte(dm))
	}
	return &rcsv1.VersionSet{
		ReleaseId:             releaseID,
		MapRevision:           shortHash(mapHash.Sum(nil)),
		DomainRevision:        shortHash(domainHash.Sum(nil)),
		DeviceProfileRevision: shortHash(profileHash.Sum(nil)),
	}
}

// shortHash 截取摘要前 16 个 hex 字符作为可读版本号。
func shortHash(sum []byte) string {
	return hex.EncodeToString(sum)[:16]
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

// VerifyReleaseArtifacts 激活前制品内容查验（Q06）：读取清单制品并核对长度与
// SHA-256，缺失制品或内容与清单不符时拒绝提交激活（回退引用场景可复现缺失）。
func (s *Store) VerifyReleaseArtifacts(ctx context.Context, releaseID string,
	ref *rcsv1.ArtifactRef) error {
	if ref == nil || ref.GetArtifactId() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少清单制品引用")
	}
	sha, _, content, err := s.GetArtifact(ctx, releaseID, ref.GetArtifactId())
	if err != nil {
		return err // ARTIFACT_NOT_FOUND：缺失制品
	}
	if int64(len(content)) != int64(ref.GetSizeBytes()) {
		return status.Errorf(codes.FailedPrecondition,
			"ARTIFACT_SIZE_MISMATCH: 制品长度 %d，清单声明 %d", len(content), ref.GetSizeBytes())
	}
	sum := sha256.Sum256(content)
	sumHex := hex.EncodeToString(sum[:])
	if sumHex != sha || sumHex != hex.EncodeToString(ref.GetSha256()) {
		return status.Error(codes.FailedPrecondition,
			"ARTIFACT_DIGEST_MISMATCH: 制品内容与清单摘要不符")
	}
	return nil
}

// newReleaseID 生成发布/激活标识（随机 hex）。
func newReleaseID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand 失败属运行环境异常
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b))
}

// validateReadGrant 校验车端制品短期读取授权（Q06 签名与设备绑定）：
// 格式 siteId|deviceId|releaseId|artifactId|sha256|expiryUnix|hmacHex，
// 未配置签名密钥（RCS_MAP_GRANT_SECRET）时兼容旧 6 段未签名格式。
// 字段（含调用方设备主体）绑定不符、过期或签名非法均拒绝。
func validateReadGrant(grant, secret, siteID, deviceID, releaseID, artifactID, sha string) error {
	if grant == "" {
		return status.Error(codes.PermissionDenied, "READ_GRANT_REQUIRED: 缺少短期读取授权")
	}
	parts := strings.Split(grant, "|")
	switch len(parts) {
	case 6:
		// 兼容模式：未配置签名密钥时接受字段绑定的旧格式授权。
		if secret != "" {
			return status.Error(codes.PermissionDenied, "READ_GRANT_INVALID: 授权未签名")
		}
	case 7:
		payload := strings.Join(parts[:6], "|")
		if secret == "" || !hmacEqual(grantHMAC(secret, payload), parts[6]) {
			return status.Error(codes.PermissionDenied, "READ_GRANT_INVALID: 授权签名非法")
		}
	default:
		return status.Error(codes.PermissionDenied, "READ_GRANT_INVALID: 授权格式非法")
	}
	// 字段绑定：主体（设备）、发布、制品与摘要任一不符拒绝（错误授权主体验收）。
	if parts[0] != siteID || parts[1] != deviceID || parts[2] != releaseID ||
		parts[3] != artifactID || parts[4] != sha {
		return status.Error(codes.PermissionDenied, "READ_GRANT_MISMATCH: 授权绑定不符")
	}
	expiry, err := strconv.ParseInt(parts[5], 10, 64)
	if err != nil || expiry < time.Now().Unix() {
		return status.Error(codes.PermissionDenied, "READ_GRANT_EXPIRED: 授权已过期")
	}
	return nil
}

// grantHMAC 计算制品读取授权签名（HMAC-SHA256 前 16 字节 hex）。
func grantHMAC(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// hmacEqual 常量时间比较授权签名。
func hmacEqual(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// MakeReadGrant 构造带签名的短期读取授权（Q06）：字段绑定设备与摘要，
// 签名由 RCS_MAP_GRANT_SECRET 计算，防伪造（错误主体/过期授权拒绝）。
func MakeReadGrant(secret, siteID, deviceID, releaseID, artifactID, sha string, ttl time.Duration) string {
	payload := fmt.Sprintf("%s|%s|%s|%s|%s|%d", siteID, deviceID, releaseID, artifactID, sha,
		time.Now().Add(ttl).Unix())
	return payload + "|" + grantHMAC(secret, payload)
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
			req.GetOperationId(), req.GetActor().GetPrincipalId(), "", s.opts.ManifestFormatVersion)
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
	// 激活前制品内容查验（Q06）：读取清单制品核对长度与摘要，缺失/内容不符拒绝。
	if err := s.store.VerifyReleaseArtifacts(ctx, frozen.ReleaseId, frozen.ManifestRef); err != nil {
		return nil, err
	}
	// 提交核心激活：传入清单制品引用、清单格式版本与预期当前激活 ID（比较切换由核心事务复核）。
	view, err := s.core.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:                    req.GetContext(),
		ActivationId:               frozen.ActivationId,
		ReleaseId:                  frozen.ReleaseId,
		Manifest:                   frozen.ManifestRef,
		ExpectedActiveActivationId: optString(req.GetExpectedActiveActivationId()),
		RequestedBy:                req.GetActor(),
		FormatVersion:              normalizeSchemaVersion(s.opts.ManifestFormatVersion),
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

// FetchReleaseArtifact 是 MapRelease 服务方法：流式交付制品，校验摘要、短期读取
// 授权（签名+设备绑定）与调用方身份（Q06 错误授权主体/过期授权拒绝）。
func (s *Service) FetchReleaseArtifact(req *rcsv1.FetchReleaseArtifactRequest,
	stream rcsv1.MapRelease_FetchReleaseArtifactServer) error {
	if err := s.checkSite(stream.Context(), req.GetContext()); err != nil {
		return err
	}
	// 调用方身份与授权设备绑定（Q04 peer 身份；TLS 强制后必有对端证书）。
	if principal, _, ok := platform.PeerIdentity(stream.Context()); ok && principal != "" &&
		principal != req.GetDeviceId() {
		return status.Error(codes.PermissionDenied,
			"READ_GRANT_MISMATCH: 调用方身份与授权设备不符")
	}
	sha, _, content, err := s.store.GetArtifact(stream.Context(), req.GetReleaseId(), req.GetArtifactId())
	if err != nil {
		return err
	}
	// 摘要校验：调用方必须提供期望摘要且与存储一致（坏摘要拒绝）。
	if len(req.GetExpectedSha256()) != 32 || hex.EncodeToString(req.GetExpectedSha256()) != sha {
		return status.Error(codes.InvalidArgument, "ARTIFACT_DIGEST_MISMATCH: 制品摘要不符")
	}
	// 短期读取授权校验：签名 + 字段绑定（含设备主体） + 未过期。
	if err := validateReadGrant(string(req.GetArtifactReadGrant()), s.grantSecret,
		req.GetContext().GetSiteId(), req.GetDeviceId(),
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
