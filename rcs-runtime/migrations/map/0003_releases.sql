-- map 域 0003：不可变发布制品与发布请求（D09）。
-- 制品按 (release_id, artifact_id) 保存原始字节与 SHA-256 摘要，发布后不可变；
-- 发布请求记录冻结草稿生成的发布与激活关联，回退引用已发布的 releaseId。
CREATE TABLE rcs_map.release_artifacts (
    release_id   text NOT NULL,
    artifact_id  text NOT NULL,
    content_type text NOT NULL,
    size_bytes   bigint NOT NULL,
    sha256       text NOT NULL,
    content      bytea NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (release_id, artifact_id)
);

CREATE TABLE rcs_map.release_requests (
    release_id         text PRIMARY KEY,
    activation_id      text NOT NULL,
    draft_id           text NOT NULL,
    draft_revision     bigint NOT NULL,
    rollback_release_id text,
    manifest           jsonb NOT NULL,
    requested_by       text NOT NULL,
    operation_id       text NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX release_requests_activation_idx ON rcs_map.release_requests (activation_id);
