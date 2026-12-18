-- map 域 0004：草稿追加修订、删除墓碑、文档 schema 版本与批量幂等回执（D08 地图编辑器）。
-- 变更要点：
-- 1) draft_documents 由「同文档覆盖写」升级为「按修订追加」：主键改为
--    (draft_id, document_id, draft_revision)，删除不物理删行而写 deleted=true 墓碑，
--    历史修订保持可读；content/摘要允许为空以承载墓碑行。
-- 2) 新增 schema_version/writer_schema_version/compatibility：写入侧据此做文档级
--    降级检测（目标文档当前为 v2 而写入方声明 v1 → 拒绝），读取侧记录 READ_ONLY 容错标记。
-- 3) 新增 draft_operations 幂等回执：按 (draft_id, operation_id) 唯一保存请求摘要与结果，
--    同键同参返回原结果、异参返回 IDEMPOTENCY_CONFLICT。
-- 4) 新增 import_previews 导入候选：绑定站点/草稿/修订/格式/源摘要，TTL 到期须重新预览。
-- 5) release_requests 追加 base_release_id 与 format_version（发布列表与清单格式回溯）。
-- 6) layout_receipts 追加 raw_payload：留存布局原报文，支持按 requestId 重新预览。

ALTER TABLE rcs_map.draft_documents DROP CONSTRAINT draft_documents_pkey;
ALTER TABLE rcs_map.draft_documents ALTER COLUMN content DROP NOT NULL;
ALTER TABLE rcs_map.draft_documents ALTER COLUMN content_sha256 DROP NOT NULL;
ALTER TABLE rcs_map.draft_documents ADD COLUMN deleted boolean NOT NULL DEFAULT false;
ALTER TABLE rcs_map.draft_documents ADD COLUMN schema_version text NOT NULL DEFAULT 'v1';
ALTER TABLE rcs_map.draft_documents ADD COLUMN writer_schema_version text NOT NULL DEFAULT '';
ALTER TABLE rcs_map.draft_documents ADD COLUMN compatibility smallint NOT NULL DEFAULT 0;
ALTER TABLE rcs_map.draft_documents
    ADD CONSTRAINT draft_documents_pkey PRIMARY KEY (draft_id, document_id, draft_revision);
CREATE INDEX draft_documents_head_idx
    ON rcs_map.draft_documents (draft_id, document_id, draft_revision DESC);

-- 存量文档按机械判定回填 v2：声明 schemaVersion=v2 或出现新增集合（regions/scenes）。
UPDATE rcs_map.draft_documents
SET schema_version = 'v2'
WHERE content IS NOT NULL
  AND (content->'mapDocument'->>'schemaVersion' = 'v2'
       OR jsonb_typeof(content->'mapDocument'->'regions') IS NOT NULL
       OR jsonb_typeof(content->'mapDocument'->'scenes') IS NOT NULL);

-- 批量变更幂等回执：同一草稿内 operation_id 唯一，保存请求摘要与返回的草稿视图。
CREATE TABLE rcs_map.draft_operations (
    draft_id       text NOT NULL,
    operation_id   text NOT NULL,
    request_digest text NOT NULL,
    draft_revision bigint NOT NULL,
    result         jsonb NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (draft_id, operation_id)
);

-- 导入候选：import_id 由服务端签发，绑定站点/草稿/修订/格式/源摘要/映射建议；过期须重新预览。
CREATE TABLE rcs_map.import_previews (
    import_id      text PRIMARY KEY,
    site_id        text NOT NULL,
    draft_id       text NOT NULL,
    draft_revision bigint NOT NULL,
    format         integer NOT NULL,
    format_version text NOT NULL,
    source_sha256  text NOT NULL,
    source_ref     text NOT NULL DEFAULT '',
    documents      jsonb NOT NULL,
    preview        jsonb NOT NULL,
    expires_at     timestamptz NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX import_previews_draft_idx ON rcs_map.import_previews (draft_id, expires_at);

-- 发布记录回溯：来源草稿基线版本与清单格式版本（发布列表展示、清单格式审计）。
ALTER TABLE rcs_map.release_requests ADD COLUMN base_release_id text;
ALTER TABLE rcs_map.release_requests ADD COLUMN format_version text NOT NULL DEFAULT '';
CREATE INDEX release_requests_created_idx ON rcs_map.release_requests (created_at DESC, activation_id DESC);

-- 布局原报文留存：按 requestId 可重新预览，避免只能要求上游重传。
ALTER TABLE rcs_map.layout_receipts ADD COLUMN raw_payload bytea;
