-- map 域 0005：草稿文档制品由 jsonb 改为 bytea（MAP-009 S2 protobuf 二进制制品）。
-- 背景：0002 把 draft_documents.content 定义为 jsonb，只能保存 JSON 文本；S2 起草稿
-- 与发布文档制品按 protobuf 二进制保存（content_type=application/x-protobuf），jsonb
-- 会拒绝含 NUL 的二进制（SQLSTATE 22021），并把非法 JSON 文本判为 22P02。
-- 变更要点：
-- 1) content 类型 jsonb → bytea，存量 JSON 行按 UTF-8 文本转换，升级后仍可读；
-- 2) 读取侧按首字节识别 JSON / 二进制（存量行继续可读），保存与冻结时把 JSON
--    转写为二进制，导出仍输出 JSON 表示；
-- 3) 索引与约束核查：0002/0004 建立的 draft_documents_revision_idx、
--    draft_documents_head_idx 与主键只包含 draft_id / document_id / draft_revision，
--    不依赖 content，类型变更后无需重建；0004 的 schema_version 回填已在 jsonb
--    阶段完成，此后不再对 content 使用任何 jsonb 运算符。
ALTER TABLE rcs_map.draft_documents
    ALTER COLUMN content TYPE bytea
    USING convert_to(content::text, 'UTF8');

COMMENT ON COLUMN rcs_map.draft_documents.content IS
    '文档制品原始字节：protobuf 二进制（application/x-protobuf）；存量行为 JSON 文本';
