package maps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
}

// DraftDocument 是草稿文档：documentId 与文档原始 JSON 内容。
type DraftDocument struct {
	DocumentId string
	Content    []byte // 布局地图原始 JSON（整组保存）
}

// DraftChange 是草稿修订变更（put/remove 二选一）。
type DraftChange struct {
	Put      *DraftDocument // 写入/覆盖单个文档
	RemoveId string         // 删除文档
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
// 收据、草稿与文档在同一事务提交，保证无部分写入（整组写入）。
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
			 (request_id, map_group_id, group_hash, map_group_name, warehouse_ctx)
			 VALUES ($1,$2,$3,$4,$5)`,
			rec.RequestId, rec.MapGroupId, rec.Hash, rec.MapGroupName, whsCtx); err != nil {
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
			`UPDATE rcs_map.layout_receipts SET request_id=$1, updated_at=now()
			 WHERE map_group_id=$2`, rec.RequestId, rec.MapGroupId); err != nil {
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

// writeDraft 写入草稿：map_drafts 登记文档清单，draft_documents 保存文档内容。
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
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.draft_documents (draft_id, document_id, draft_revision, content, content_sha256)
			 VALUES ($1,$2,1,$3,$4)`,
			draftID, d.DocumentId, d.Content, hex.EncodeToString(sum[:])); err != nil {
			return err
		}
	}
	return nil
}

// GetDraft 按草稿 ID 返回草稿视图（版本与文档清单）。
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
	}, nil
}

// CreateDraft 创建空草稿（幂等：同 draftId 返回已有草稿）。
func (s *Store) CreateDraft(ctx context.Context, draftID, baseReleaseID string) (*rcsv1.DraftView, error) {
	if _, err := s.db.Exec(ctx,
		`INSERT INTO rcs_map.map_drafts (draft_id, draft_revision, base_release_id, document_ids)
		 VALUES ($1,1,$2,$3) ON CONFLICT (draft_id) DO NOTHING`,
		draftID, baseReleaseID, `[]`); err != nil {
		return nil, err
	}
	return s.GetDraft(ctx, draftID)
}

// GetDraftDocument 按草稿版本与文档 ID 返回文档内容：返回不高于指定版本的最新
// 文档（草稿版本 N 的文档 = 该版本下各文档最新内容，08契约 §5 同一版本读取）。
func (s *Store) GetDraftDocument(ctx context.Context, draftID string, revision uint64, documentID string) ([]byte, error) {
	var content []byte
	err := s.db.QueryRow(ctx,
		`SELECT content FROM rcs_map.draft_documents
		 WHERE draft_id=$1 AND document_id=$2 AND draft_revision <= $3
		 ORDER BY draft_revision DESC LIMIT 1`,
		draftID, documentID, revision).Scan(&content)
	if errors.Is(err, store.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "DOCUMENT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	return content, nil
}

// UpdateDraftDocument 修订比较更新：expectedDraftRevision 不匹配返回冲突，
// 匹配时递增草稿版本并应用 put/remove 变更（08契约 §5 并发修改返回 409）。
func (s *Store) UpdateDraftDocument(ctx context.Context, draftID string, expectedRevision uint64,
	change DraftChange) (*rcsv1.DraftView, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rev int64
	var docIDsJSON []byte
	err = tx.QueryRow(ctx,
		`SELECT draft_revision, document_ids FROM rcs_map.map_drafts WHERE draft_id=$1 FOR UPDATE`,
		draftID).Scan(&rev, &docIDsJSON)
	if errors.Is(err, store.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "DRAFT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	if uint64(rev) != expectedRevision {
		return nil, status.Errorf(codes.FailedPrecondition,
			"REVISION_CONFLICT: 当前草稿版本 %d，期望 %d", rev, expectedRevision)
	}
	var docIDs []string
	_ = json.Unmarshal(docIDsJSON, &docIDs)
	newRev := rev + 1

	switch {
	case change.Put != nil:
		// put：写入/覆盖单个文档，并把 documentId 加入清单。
		sum := sha256.Sum256(change.Put.Content)
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_map.draft_documents (draft_id, document_id, draft_revision, content, content_sha256)
			 VALUES ($1,$2,$3,$4,$5)
			 ON CONFLICT (draft_id, document_id)
			 DO UPDATE SET draft_revision=$3, content=$4, content_sha256=$5, updated_at=now()`,
			draftID, change.Put.DocumentId, newRev, change.Put.Content, hex.EncodeToString(sum[:])); err != nil {
			return nil, err
		}
		if !contains(docIDs, change.Put.DocumentId) {
			docIDs = append(docIDs, change.Put.DocumentId)
		}
	case change.RemoveId != "":
		// remove：删除文档并从清单移除。
		if _, err := tx.Exec(ctx,
			`DELETE FROM rcs_map.draft_documents WHERE draft_id=$1 AND document_id=$2`,
			draftID, change.RemoveId); err != nil {
			return nil, err
		}
		docIDs = removeID(docIDs, change.RemoveId)
	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少变更")
	}

	docIDsJSON, _ = json.Marshal(&docIDs)
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_map.map_drafts SET draft_revision=$1, document_ids=$2, updated_at=now()
		 WHERE draft_id=$3`, newRev, docIDsJSON, draftID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.DraftView{
		DraftId: draftID, DraftRevision: uint64(newRev),
		DocumentIds: docIDs,
	}, nil
}

// 草稿文档清单辅助函数。
func contains(items []string, id string) bool {
	for _, it := range items {
		if it == id {
			return true
		}
	}
	return false
}

func removeID(items []string, id string) []string {
	out := items[:0]
	for _, it := range items {
		if it != id {
			out = append(out, it)
		}
	}
	return out
}
