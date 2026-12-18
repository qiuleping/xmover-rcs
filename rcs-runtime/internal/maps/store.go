package maps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

// LayoutDisposition 是布局接收结果。
type LayoutDisposition int

// nullableString 把空字符串转为 SQL NULL，供可空列写入。
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// 布局接收结果分类（00布局结果接收接口.md §2）。
const (
	LayoutCreated  LayoutDisposition = iota // 新地图组，整组写入草稿
	LayoutReplayed                          // 同一 mapGroupId+hash 幂等重推
	LayoutConflict                          // 同一 mapGroupId 内容冲突（hash 不同）
)

// LayoutReceipt 是布局接收收据字段（requestId、mapGroupId 与原 hash 原样保存）。
type LayoutReceipt struct {
	RequestId    string
	MapGroupId   string
	Hash         string
	MapGroupName string
	WhsId        string
	WhsAreaId    string
	RawPayload   []byte // 原报文留存，支持按 requestId 重新预览
}

// DraftDocument 是草稿文档：documentId 与文档原始 JSON 内容。
type DraftDocument struct {
	DocumentId string
	Content    []byte // 文档内容（protojson 编码的 DraftDocument 或布局原始 JSON）
}

// DraftChange 是草稿修订变更（put/remove 二选一）。
type DraftChange struct {
	Put                 *DraftDocument // 写入/追加单个文档修订
	RemoveId            string         // 删除文档（写墓碑，不物理删行）
	SchemaVersion       string         // 本次写入文档的 schema 版本（put 时为 v1/v2）
	WriterSchemaVersion string         // 写入方声明的 schema 版本（降级检测依据）
}

// DraftDocSnapshot 是某一修订下单个文档的快照（读取侧已标记兼容性）。
type DraftDocSnapshot struct {
	DocumentID    string
	Content       []byte
	ContentSHA256 string // 写入时记录的内容摘要（增量编译复用键，空=未记录）
	SchemaVersion string
	Compatibility rcsv1.DraftDocument_Compatibility
}

// DraftSnapshot 是草稿在指定修订的完整快照：文档集合按该修订的头版本解析，
// 已删除文档（墓碑）不出现。校验、路线预览、导出、差异都以同一快照为输入。
type DraftSnapshot struct {
	DraftID       string
	Revision      int64
	BaseReleaseID string
	Documents     []DraftDocSnapshot
}

// Document 按 documentId 返回快照文档。
func (s *DraftSnapshot) Document(documentID string) (*DraftDocSnapshot, bool) {
	for i := range s.Documents {
		if s.Documents[i].DocumentID == documentID {
			return &s.Documents[i], true
		}
	}
	return nil, false
}

// DocumentIDs 返回快照内的文档清单（按 documentId 排序，保证输出稳定）。
func (s *DraftSnapshot) DocumentIDs() []string {
	ids := make([]string, 0, len(s.Documents))
	for _, d := range s.Documents {
		ids = append(ids, d.DocumentID)
	}
	return ids
}

// Store 是 rcs-map 的制品域存储：布局收据、地图草稿、草稿文档与发布制品。
// 布局接收的收据、草稿与文档在同一事务整组写入（07服务化架构 §3 配置草稿权威记录）；
// 数据库访问经适配层接口（D03-1），不依赖具体驱动类型。
type Store struct {
	db store.DB
}

// NewStore 连接制品域 PostgreSQL 并建立连接池（兼容既有调用）。
func NewStore(ctx context.Context, pgURL string) (*Store, error) {
	adapter, err := postgres.Open(ctx, pgURL)
	if err != nil {
		return nil, err
	}
	return NewStoreWithDB(adapter), nil
}

// NewStoreWithDB 用适配层数据库连接构造存储（驱动由调用方按配置选择）。
func NewStoreWithDB(db store.DB) *Store {
	return &Store{db: db}
}

// Close 关闭数据库连接。
func (s *Store) Close() {
	s.db.Close()
}

// ReceiveLayout 接收布局结果：按 mapGroupId 判定幂等或冲突，新建时整组写入草稿。
// 收据（含原报文）、草稿与文档在同一事务提交，保证无部分写入（整组写入）。
func (s *Store) ReceiveLayout(ctx context.Context, rec LayoutReceipt, docs []DraftDocument) (LayoutDisposition, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var storedHash string
	err = tx.QueryRow(ctx,
		`SELECT group_hash FROM rcs_map.layout_receipts WHERE map_group_id=$1 FOR UPDATE`,
		rec.MapGroupId).Scan(&storedHash)
	switch {
	case errors.Is(err, store.ErrNoRows):
		// 新地图组：收据 + 草稿 + 文档整组写入。
		whsCtx, _ := json.Marshal(map[string]string{"whsId": rec.WhsId, "whsAreaId": rec.WhsAreaId})
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.layout_receipts
			 (request_id, map_group_id, group_hash, map_group_name, warehouse_ctx, raw_payload)
			 VALUES ($1,$2,$3,$4,$5,$6)`,
			rec.RequestId, rec.MapGroupId, rec.Hash, rec.MapGroupName, whsCtx,
			emptyToNil(rec.RawPayload)); err != nil {
			return 0, err
		}
		if err := s.writeDraft(ctx, tx, rec.MapGroupId, docs); err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return LayoutCreated, nil

	case err != nil:
		return 0, err

	case storedHash == rec.Hash:
		// 同一 mapGroupId 且内容一致（hash 相同）：幂等重推，不重复写入。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_map.layout_receipts
			 SET request_id=$1, raw_payload=COALESCE($2, raw_payload), updated_at=now()
			 WHERE map_group_id=$3`, rec.RequestId, emptyToNil(rec.RawPayload), rec.MapGroupId); err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return LayoutReplayed, nil

	default:
		// 同一 mapGroupId 内容冲突（hash 不同）：拒绝。
		return LayoutConflict, nil
	}
}

// emptyToNil 把空字节切片转为 SQL NULL。
func emptyToNil(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// writeDraft 写入草稿：map_drafts 登记文档清单，draft_documents 追加首版文档。
func (s *Store) writeDraft(ctx context.Context, tx store.Tx, draftID string, docs []DraftDocument) error {
	docIDs := make([]string, 0, len(docs))
	for _, d := range docs {
		docIDs = append(docIDs, d.DocumentId)
	}
	docIDsJSON, _ := json.Marshal(&docIDs)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_map.map_drafts (draft_id, draft_revision, base_release_id, document_ids)
		 VALUES ($1, 1, NULL, $2)`,
		draftID, docIDsJSON); err != nil {
		return err
	}
	for _, d := range docs {
		sum := sha256.Sum256(d.Content)
		// 布局原始 JSON 无 schema 声明，按 v1 保存；写入方版本留空（历史数据）。
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.draft_documents
			 (draft_id, document_id, draft_revision, content, content_sha256,
			  deleted, schema_version, writer_schema_version, compatibility)
			 VALUES ($1,$2,1,$3,$4,false,$5,'',0)`,
			draftID, d.DocumentId, d.Content, hex.EncodeToString(sum[:]),
			schemaVersionV1); err != nil {
			return err
		}
	}
	return nil
}

// GetDraft 按草稿 ID 返回草稿视图（版本、文档清单与服务端支持的最高 schema 版本）。
func (s *Store) GetDraft(ctx context.Context, draftID string) (*rcsv1.DraftView, error) {
	var rev int64
	var base string
	var docIDsJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT draft_revision, COALESCE(base_release_id,''), document_ids
		 FROM rcs_map.map_drafts WHERE draft_id=$1`, draftID).
		Scan(&rev, &base, &docIDsJSON)
	if errors.Is(err, store.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "DRAFT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	var docIDs []string
	_ = json.Unmarshal(docIDsJSON, &docIDs)
	return &rcsv1.DraftView{
		DraftId: draftID, DraftRevision: uint64(rev),
		BaseReleaseId: base, DocumentIds: docIDs,
		SupportedSchemaVersion: supportedSchemaVersion,
	}, nil
}

// CreateDraft 创建草稿（幂等：同 draftId 返回已有草稿）。
// baseReleaseId 非空且首次创建时，按该发布的完整快照回填初始文档清单与内容（18 §5）：
// 发布文档制品（artifactId 即 documentId）按发布时的原始字节写入草稿修订 1，
// 保证建草稿后即可读取基线文档、发布差异有共同基线。回填失败整体回滚，不留下空草稿。
func (s *Store) CreateDraft(ctx context.Context, draftID, baseReleaseID string) (*rcsv1.DraftView, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`INSERT INTO rcs_map.map_drafts (draft_id, draft_revision, base_release_id, document_ids)
		 VALUES ($1,1,$2,$3) ON CONFLICT (draft_id) DO NOTHING`,
		draftID, nullableString(baseReleaseID), `[]`)
	if err != nil {
		return nil, err
	}
	// 仅在本次真正新建草稿时回填，重复请求（同名草稿）原样返回已有内容。
	if tag.RowsAffected() == 1 && baseReleaseID != "" {
		if err := backfillReleaseDocuments(ctx, tx, draftID, baseReleaseID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetDraft(ctx, draftID)
}

// 基线回填批大小：每批行数与字节上限，控制多张大图发布回填时的内存峰值。
const (
	backfillBatchRows  = 8
	backfillBatchBytes = 32 << 20 // 32 MiB
)

// releaseArtifact 是基线回填的一件文档制品。
type releaseArtifact struct {
	ID      string
	Content []byte
}

// backfillReleaseDocuments 把基线发布的文档制品回填为草稿修订 1（18 §5 完整快照视图）。
// 文档内容保持发布时的原始字节，读取侧仍按两段式解析；schema 版本按内容机械判定，
// 兼容性按解析结果标记。基线发布不存在返回 RELEASE_NOT_FOUND，发布没有文档制品
// 返回 RELEASE_HAS_NO_DOCUMENTS，均不产生草稿行。
//
// 同一事务连接在 rows 关闭前不能执行其它语句（pgx 会返回 conn busy），因此按批
// 「先读完并关闭游标，再逐条写入」：读取与写入不交叉，批次受行数和字节双上限约束。
func backfillReleaseDocuments(ctx context.Context, tx store.Tx, draftID, releaseID string) error {
	var exists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM rcs_map.release_requests WHERE release_id=$1)`,
		releaseID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return status.Error(codes.NotFound, "RELEASE_NOT_FOUND")
	}
	docIDs := make([]string, 0, 8)
	lastID := ""
	for {
		batch, err := readArtifactBatch(ctx, tx, releaseID, lastID)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		// 游标已关闭，当前事务连接可安全执行写入。
		for _, art := range batch {
			_, compat, err := decodeStoredDocument(art.Content, art.ID)
			if err != nil {
				return status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 基线文档 %s 无法解析", art.ID)
			}
			sum := sha256.Sum256(art.Content)
			// 发布制品的写入方版本无法回溯，留空；schema 版本按内容判定。
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_map.draft_documents
				 (draft_id, document_id, draft_revision, content, content_sha256,
				  deleted, schema_version, writer_schema_version, compatibility)
				 VALUES ($1,$2,1,$3,$4,false,$5,'',$6)`,
				draftID, art.ID, art.Content, hex.EncodeToString(sum[:]),
				schemaVersionOfStoredContent(art.Content, art.ID), int32(compat)); err != nil {
				return err
			}
			docIDs = append(docIDs, art.ID)
		}
		lastID = batch[len(batch)-1].ID
	}
	if len(docIDs) == 0 {
		return status.Error(codes.FailedPrecondition, "RELEASE_HAS_NO_DOCUMENTS: 基线发布没有文档制品")
	}
	sort.Strings(docIDs)
	docIDsJSON, _ := json.Marshal(&docIDs)
	_, err := tx.Exec(ctx,
		`UPDATE rcs_map.map_drafts SET document_ids=$1, updated_at=now() WHERE draft_id=$2`,
		docIDsJSON, draftID)
	return err
}

// readArtifactBatch 按 artifact_id 键集分页读取一批发布文档制品，并在返回前关闭游标：
// 调用方随后可在同一事务连接上写入，不会触发 pgx conn busy。批次在达到行数或
// 字节上限时结束，剩余行由下一次按 lastID 续读。
func readArtifactBatch(ctx context.Context, tx store.Tx, releaseID, afterID string) ([]releaseArtifact, error) {
	rows, err := tx.Query(ctx,
		`SELECT artifact_id, content FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id<>$2 AND artifact_id>$3
		 ORDER BY artifact_id LIMIT $4`,
		releaseID, manifestArtifactID, afterID, backfillBatchRows)
	if err != nil {
		return nil, err
	}
	batch := make([]releaseArtifact, 0, backfillBatchRows)
	total := 0
	for rows.Next() {
		var art releaseArtifact
		if err := rows.Scan(&art.ID, &art.Content); err != nil {
			rows.Close()
			return nil, err
		}
		batch = append(batch, art)
		total += len(art.Content)
		if total >= backfillBatchBytes {
			break // 达到字节上限：已读出的本批先写入，剩余行下次续读。
		}
	}
	readErr := rows.Err()
	rows.Close()
	if readErr != nil {
		return nil, readErr
	}
	return batch, nil
}

// draftHeader 在事务内锁定草稿头并返回当前修订、基线发布与文档清单。
func draftHeader(ctx context.Context, tx store.Tx, draftID string) (int64, string, []string, error) {
	var rev int64
	var base string
	var docIDsJSON []byte
	err := tx.QueryRow(ctx,
		`SELECT draft_revision, COALESCE(base_release_id,''), document_ids
		 FROM rcs_map.map_drafts WHERE draft_id=$1 FOR UPDATE`, draftID).
		Scan(&rev, &base, &docIDsJSON)
	if errors.Is(err, store.ErrNoRows) {
		return 0, "", nil, status.Error(codes.NotFound, "DRAFT_NOT_FOUND")
	}
	if err != nil {
		return 0, "", nil, err
	}
	var docIDs []string
	_ = json.Unmarshal(docIDsJSON, &docIDs)
	return rev, base, docIDs, nil
}

// documentHead 在事务内读取文档当前修订行（含墓碑）：返回是否存在、是否已删除、
// 存储 schema 版本与兼容性标记。写入侧的降级检测与只读拒绝以此为准。
func documentHead(ctx context.Context, tx store.Tx, draftID, documentID string) (
	exists, deleted bool, schemaVersion string, compatibility int32, err error) {
	err = tx.QueryRow(ctx,
		`SELECT deleted, schema_version, compatibility FROM rcs_map.draft_documents
		 WHERE draft_id=$1 AND document_id=$2
		 ORDER BY draft_revision DESC LIMIT 1`, draftID, documentID).
		Scan(&deleted, &schemaVersion, &compatibility)
	if errors.Is(err, store.ErrNoRows) {
		return false, false, "", 0, nil
	}
	if err != nil {
		return false, false, "", 0, err
	}
	return true, deleted, schemaVersion, compatibility, nil
}

// GetDraftDocument 按草稿版本与文档 ID 返回文档内容。
// revision=0 表示当前头版本；该修订下的文档取「不高于该修订的最新一行」，
// 命中的是墓碑则说明文档在该修订已删除（DOCUMENT_NOT_FOUND），历史修订仍可读。
func (s *Store) GetDraftDocument(ctx context.Context, draftID string, revision uint64, documentID string) ([]byte, error) {
	var head int64
	var docIDsJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT draft_revision, document_ids FROM rcs_map.map_drafts WHERE draft_id=$1`, draftID).
		Scan(&head, &docIDsJSON)
	if errors.Is(err, store.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "DRAFT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	rev := int64(revision)
	if rev == 0 {
		rev = head
	}
	if rev > head {
		// 读取超出当前头版本：该版本不存在（18 §5 持久化约定）。
		return nil, status.Errorf(codes.NotFound, "REVISION_NOT_FOUND: 草稿当前版本 %d，请求 %d", head, rev)
	}
	var content []byte
	var deleted bool
	err = s.db.QueryRow(ctx,
		`SELECT content, deleted FROM rcs_map.draft_documents
		 WHERE draft_id=$1 AND document_id=$2 AND draft_revision<=$3
		 ORDER BY draft_revision DESC LIMIT 1`,
		draftID, documentID, rev).Scan(&content, &deleted)
	if errors.Is(err, store.ErrNoRows) || (err == nil && deleted) {
		return nil, status.Error(codes.NotFound, "DOCUMENT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	return content, nil
}

// LoadSnapshot 读取草稿在指定修订的完整快照（revision=0 表示当前头版本）。
// 事务内一次读取全部历史行并在内存折叠为「每文档最新非墓碑行」，保证同一快照内
// 文档清单与内容一致；请求版本超出头版本时返回 REVISION_NOT_FOUND。
func (s *Store) LoadSnapshot(ctx context.Context, draftID string, revision uint64) (*DraftSnapshot, error) {
	var head int64
	var base string
	var docIDsJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT draft_revision, COALESCE(base_release_id,''), document_ids
		 FROM rcs_map.map_drafts WHERE draft_id=$1`, draftID).
		Scan(&head, &base, &docIDsJSON)
	if errors.Is(err, store.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "DRAFT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	rev := int64(revision)
	if rev == 0 {
		rev = head
	}
	if rev > head {
		return nil, status.Errorf(codes.NotFound, "REVISION_NOT_FOUND: 草稿当前版本 %d，请求 %d", head, rev)
	}
	rows, err := s.db.Query(ctx,
		`SELECT document_id, content, COALESCE(content_sha256,''), schema_version, compatibility, deleted
		 FROM rcs_map.draft_documents
		 WHERE draft_id=$1 AND draft_revision<=$2
		 ORDER BY document_id, draft_revision DESC`, draftID, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	snap := &DraftSnapshot{DraftID: draftID, Revision: rev, BaseReleaseID: base}
	for rows.Next() {
		var docID string
		var content []byte
		var contentSHA string
		var schemaVersion string
		var compatibility int32
		var deleted bool
		if err := rows.Scan(&docID, &content, &contentSHA, &schemaVersion, &compatibility, &deleted); err != nil {
			return nil, err
		}
		if seen[docID] {
			continue // 已取到该文档的最新行，历史行跳过
		}
		seen[docID] = true
		if deleted || len(content) == 0 {
			continue // 墓碑：该修订已删除
		}
		snap.Documents = append(snap.Documents, DraftDocSnapshot{
			DocumentID: docID, Content: content, ContentSHA256: contentSHA,
			SchemaVersion: schemaVersion,
			Compatibility: rcsv1.DraftDocument_Compatibility(compatibility),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(snap.Documents, func(i, j int) bool { return snap.Documents[i].DocumentID < snap.Documents[j].DocumentID })
	return snap, nil
}

// ApplyChangesInput 是一次批量草稿变更的输入（全成或全败）。
type ApplyChangesInput struct {
	DraftID             string
	ExpectedRevision    uint64
	OperationID         string
	RequestDigest       string
	WriterSchemaVersion string
	Changes             []DraftChange
}

// ApplyDraftChanges 在单个事务内应用批量草稿变更：锁定草稿头 → 命中幂等回执直接返回
// 原结果（异参返回 IDEMPOTENCY_CONFLICT）→ 比较版本 → 逐文档做降级/只读检查 →
// 追加修订行（删除写墓碑）→ 递增头版本 → 写回执，任一失败整体回滚。
func (s *Store) ApplyDraftChanges(ctx context.Context, in ApplyChangesInput) (*rcsv1.DraftView, error) {
	if len(in.Changes) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: changes 不能为空")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rev, base, docIDs, err := draftHeader(ctx, tx, in.DraftID)
	if err != nil {
		return nil, err
	}
	// 幂等回执先于版本比较：重试必须命中原结果，而不是因版本已推进报冲突。
	if in.OperationID != "" {
		var storedDigest string
		var result []byte
		err := tx.QueryRow(ctx,
			`SELECT request_digest, result FROM rcs_map.draft_operations
			 WHERE draft_id=$1 AND operation_id=$2`, in.DraftID, in.OperationID).
			Scan(&storedDigest, &result)
		switch {
		case err == nil:
			if storedDigest != in.RequestDigest {
				return nil, status.Error(codes.AlreadyExists,
					"IDEMPOTENCY_CONFLICT: 同一 operationId 的请求内容不同")
			}
			view := &rcsv1.DraftView{}
			if err := protojson.Unmarshal(result, view); err != nil {
				return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 幂等回执损坏")
			}
			return view, nil
		case !errors.Is(err, store.ErrNoRows):
			return nil, err
		}
	}
	if uint64(rev) != in.ExpectedRevision {
		return nil, status.Errorf(codes.FailedPrecondition,
			"REVISION_CONFLICT: 当前草稿版本 %d，期望 %d", rev, in.ExpectedRevision)
	}
	newRev := rev + 1

	// 写入前逐文档检查（N2/E5 文档级降级检测、N4 只读文档拒绝回写）。
	for _, ch := range in.Changes {
		docID := ch.RemoveId
		if ch.Put != nil {
			docID = ch.Put.DocumentId
		}
		exists, deleted, storedSchema, compat, err := documentHead(ctx, tx, in.DraftID, docID)
		if err != nil {
			return nil, err
		}
		if !exists || deleted {
			continue // 新建或已删除文档无历史版本，不触发降级检测
		}
		if rcsv1.DraftDocument_Compatibility(compat) == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
			return nil, status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_READ_ONLY: 文档 %s 为只读（含未知字段），只能查看或在新区块中重建", docID)
		}
		// 降级检测只针对写内容：显式删除 v2 文档不等于降级（R14 第 3 条）。
		if ch.Put != nil && normalizeSchemaVersion(storedSchema) == schemaVersionV2 &&
			normalizeSchemaVersion(in.WriterSchemaVersion) != schemaVersionV2 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_SCHEMA_TOO_NEW: 文档 %s 当前为 v2，写入方声明 %s，拒绝降级回写",
				docID, normalizeSchemaVersion(in.WriterSchemaVersion))
		}
	}

	// 追加修订行：put 写新内容，remove 写墓碑（deleted=true，content 为空）。
	for _, ch := range in.Changes {
		switch {
		case ch.Put != nil:
			sum := sha256.Sum256(ch.Put.Content)
			schemaVersion := ch.SchemaVersion
			if schemaVersion == "" {
				schemaVersion = schemaVersionOfStoredContent(ch.Put.Content, ch.Put.DocumentId)
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_map.draft_documents
				 (draft_id, document_id, draft_revision, content, content_sha256,
				  deleted, schema_version, writer_schema_version, compatibility)
				 VALUES ($1,$2,$3,$4,$5,false,$6,$7,0)`,
				in.DraftID, ch.Put.DocumentId, newRev, ch.Put.Content, hex.EncodeToString(sum[:]),
				normalizeSchemaVersion(schemaVersion),
				normalizeSchemaVersion(ch.WriterSchemaVersion)); err != nil {
				return nil, err
			}
			if !contains(docIDs, ch.Put.DocumentId) {
				docIDs = append(docIDs, ch.Put.DocumentId)
			}
		case ch.RemoveId != "":
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_map.draft_documents
				 (draft_id, document_id, draft_revision, content, content_sha256,
				  deleted, schema_version, writer_schema_version, compatibility)
				 VALUES ($1,$2,$3,NULL,NULL,true,$4,$5,0)`,
				in.DraftID, ch.RemoveId, newRev,
				normalizeSchemaVersion(ch.SchemaVersion),
				normalizeSchemaVersion(ch.WriterSchemaVersion)); err != nil {
				return nil, err
			}
			docIDs = removeID(docIDs, ch.RemoveId)
		default:
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少变更内容")
		}
	}
	sort.Strings(docIDs)
	docIDsJSON, _ := json.Marshal(&docIDs)
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_map.map_drafts SET draft_revision=$1, document_ids=$2, updated_at=now()
		 WHERE draft_id=$3`, newRev, docIDsJSON, in.DraftID); err != nil {
		return nil, err
	}

	view := &rcsv1.DraftView{
		DraftId: in.DraftID, DraftRevision: uint64(newRev), BaseReleaseId: base,
		DocumentIds: docIDs, SupportedSchemaVersion: supportedSchemaVersion,
	}
	if in.OperationID != "" {
		raw, err := protojson.Marshal(view)
		if err != nil {
			return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 幂等回执编码失败")
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.draft_operations
			 (draft_id, operation_id, request_digest, draft_revision, result)
			 VALUES ($1,$2,$3,$4,$5)`,
			in.DraftID, in.OperationID, in.RequestDigest, newRev, raw); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return view, nil
}

// UpdateDraftDocument 单文档修订更新（兼容单文档调用方）：内部走批量变更事务，
// 与批量路径共享降级检测、只读拒绝与幂等回执语义。
func (s *Store) UpdateDraftDocument(ctx context.Context, draftID string, expectedRevision uint64,
	change DraftChange) (*rcsv1.DraftView, error) {
	return s.ApplyDraftChanges(ctx, ApplyChangesInput{
		DraftID: draftID, ExpectedRevision: expectedRevision,
		WriterSchemaVersion: change.WriterSchemaVersion,
		Changes:             []DraftChange{change},
	})
}

// contains 判断文档清单是否已包含指定 ID（批量变更维护清单顺序）。
func contains(items []string, id string) bool {
	for _, it := range items {
		if it == id {
			return true
		}
	}
	return false
}

// removeID 从文档清单移除指定 ID（保持其余顺序）。
func removeID(items []string, id string) []string {
	out := items[:0]
	for _, it := range items {
		if it != id {
			out = append(out, it)
		}
	}
	return out
}
