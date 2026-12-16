-- map 域 0001：制品域初始结构。
-- 制品域数据由 rcs-map 独占写入（地图草稿与不可变发布制品），
-- 激活结果与生效指针由 rcs-core 持有，与执行域使用独立数据库角色。
CREATE SCHEMA IF NOT EXISTS rcs_map;

-- 地图草稿：draft_revision 为乐观锁版本，更新按 expected_draft_revision 条件执行。
CREATE TABLE rcs_map.map_drafts (
    draft_id         text PRIMARY KEY,
    draft_revision   bigint NOT NULL,
    base_release_id  text,
    document_ids     jsonb NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- 不可变发布制品：发布记录与内容摘要，供 rcs-core 校验与激活。
CREATE TABLE rcs_map.releases (
    release_id          text PRIMARY KEY,
    artifact_sha256     text NOT NULL,
    artifact_size_bytes bigint NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now()
);
