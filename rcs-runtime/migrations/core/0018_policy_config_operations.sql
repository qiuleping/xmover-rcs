-- core 域 0018：策略配置生产入口（20 提案 R1/R2/M2/M3）。
-- 不改 0010 既有表：新增站点版本头与写入幂等账本，并为 copy-forward 快照补查询索引。
--
-- 版本头是 revision“是否存在/当前最新”的唯一判据：remove 删除某 revision 最后一行后，
-- 该 revision 在 policy_runtime_configs 中零行，但仍是存在且为当前版本的空快照，
-- 必须能被 GetPolicyConfig 与 LoadPolicyConfig(0) 读取，不能回退到更旧的非空版本。
CREATE TABLE rcs_core.policy_revision_head (
    site_id          text PRIMARY KEY,
    current_revision bigint NOT NULL DEFAULT 0,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- 存量初始化：以现有最大 revision 建头；无存量站点不插行，读取时 coalesce 为 0。
-- 若存量是“每次只写一行”的旧语义（非完整快照），发布前需按提案 §9.3 核对/合并基线。
INSERT INTO rcs_core.policy_revision_head (site_id, current_revision)
SELECT site_id, max(policy_revision)
FROM rcs_core.policy_runtime_configs
GROUP BY site_id
ON CONFLICT (site_id) DO NOTHING;

-- operationId 幂等账本：主键 (site_id, operation_id)，记录首次成功写入的 revision。
-- 不能用 audit_log 代替（审计无唯一约束且为尽力而为）。
CREATE TABLE rcs_core.policy_config_operations (
    site_id         text NOT NULL,
    operation_id    text NOT NULL,
    principal_id    text NOT NULL,
    request_hash    text NOT NULL,          -- 规范 JSON 的 SHA-256
    policy_revision bigint NOT NULL,        -- 首次成功写入的 revision
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, operation_id),
    UNIQUE (site_id, policy_revision)
);
CREATE INDEX policy_config_operations_rev_idx
    ON rcs_core.policy_config_operations (site_id, policy_revision);

-- copy-forward 后按站点 + revision 加载完整快照。
CREATE INDEX policy_runtime_configs_revision_idx
    ON rcs_core.policy_runtime_configs (site_id, policy_revision);
