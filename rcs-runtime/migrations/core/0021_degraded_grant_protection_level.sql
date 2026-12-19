-- D18 缺陷修复：降级授权补 protection_level 列（幂等比对依据）。
--
-- 背景：0019 的 degradation_grants 只允许 DEGRADED 档，但未落库该字段；
-- scanDegradedGrant 因此读不到 protection_level，GrantDegradedAuthorization 的
-- 同 ID 同参幂等比对恒失败（同参重授误报 IDEMPOTENCY_CONFLICT）。
--
-- 兼容与回滚：
--   * 只加列、NOT NULL DEFAULT 'DEGRADED'：存量行回填 DEGRADED，旧版本进程
--     不写该列时继续走默认值；发布顺序为先迁移、再换二进制；
--   * 回滚：ALTER TABLE ... DROP CONSTRAINT degradation_grants_protection_level_check;
--     ALTER TABLE ... DROP COLUMN protection_level; 并删除
--     rcs_meta.schema_migrations 中 domain='core' 且
--     name='0021_degraded_grant_protection_level.sql' 的记录，否则重新迁移会跳过。
ALTER TABLE rcs_core.degradation_grants
    ADD COLUMN protection_level text NOT NULL DEFAULT 'DEGRADED';

ALTER TABLE rcs_core.degradation_grants
    ADD CONSTRAINT degradation_grants_protection_level_check
    CHECK (protection_level IN ('DEGRADED'));
