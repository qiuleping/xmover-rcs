-- core 域 0010：策略运行时配置与充电桩（D15 智能充电与算法策略）。
-- 策略配置按 policyRevision 生效：每次变更递增版本并写入新行（历史保留），
-- 任务受理时固定版本组合（旧任务保持原版本，热加载不重启）；调度域覆盖优先、
-- 站点默认补齐（13算法插件化设计与实现逻辑.md §5.1）。
CREATE TABLE rcs_core.policy_runtime_configs (
    site_id                       text NOT NULL,
    domain_id                     text NOT NULL DEFAULT '',  -- 空串 = 站点默认
    policy_kind                   text NOT NULL,             -- assignment/route/traffic/charging
    policy_revision               bigint NOT NULL,
    policy_id                     text NOT NULL,
    implementation_version        text NOT NULL,
    interface_version             text NOT NULL DEFAULT 'v1',
    fallback_policy_id            text,
    fallback_implementation_version text,
    parameters                    jsonb NOT NULL DEFAULT '{}',
    enabled                       boolean NOT NULL DEFAULT true,
    updated_at                    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, domain_id, policy_kind, policy_revision)
);

-- 充电桩：桩位物理资源 + 兼容车型 + 共享供电配额（配额资源同一容量对所有桩计数）。
CREATE TABLE rcs_core.chargers (
    charger_id      text PRIMARY KEY,
    site_id         text NOT NULL,
    resource_id     text NOT NULL,
    machine_types   text[] NOT NULL,
    power_quota_id  text,
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- 任务绑定策略版本组合：受理时写入当前站点策略版本（0 = 无配置，用当前版本调度）。
ALTER TABLE rcs_core.tasks ADD COLUMN policy_revision bigint NOT NULL DEFAULT 0;
CREATE INDEX tasks_policy_idx ON rcs_core.tasks (site_id, policy_revision);
