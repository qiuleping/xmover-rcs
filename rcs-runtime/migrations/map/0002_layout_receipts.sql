-- map 域 0002：布局接收与草稿文档。
-- 布局接收仅生成草稿（D08）：layout_receipts 按 mapGroupId 唯一做幂等/冲突判定，
-- 草稿文档按 (draft_id, document_id) 保存，draft_revision 用于乐观锁比较更新。
CREATE TABLE rcs_map.layout_receipts (
    request_id     text NOT NULL,
    map_group_id   text PRIMARY KEY,
    group_hash     text NOT NULL,
    map_group_name text NOT NULL,
    warehouse_ctx  jsonb NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE rcs_map.draft_documents (
    draft_id       text NOT NULL,
    document_id    text NOT NULL,
    draft_revision bigint NOT NULL,
    content        jsonb NOT NULL,
    content_sha256 text NOT NULL,
    updated_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (draft_id, document_id)
);

CREATE INDEX draft_documents_revision_idx ON rcs_map.draft_documents (draft_id, draft_revision);
