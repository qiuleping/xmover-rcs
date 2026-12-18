-- core 域 0018：双机接管核心（D18）。
-- 落实生产角色唯一、站点代次、期限降级、写入门禁与可审计门禁事件
-- （06部署恢复监控与验收.md §2、07服务化架构与接口.md §5、10软件开发方案.md §5）。
--
-- 站点代次只在 PG 晋升或时间线变化时分配，普通重启不推进；存量数据统一回填
-- 初始代次 1（bigint 常量默认值在 PG 11+ 上不重写表，仅记录缺省）。
-- 迁移由执行器包在单个事务中提交，本文件不再自带 BEGIN/COMMIT。

-- 站点代次：每站点一行，dispatch_epoch 是当前生产代次（初始 1）。
-- cluster_system_identifier / timeline_id / promotion_key 记录分配依据，
-- 相同依据重复分配按幂等返回当前代次，不推进。
CREATE TABLE rcs_core.site_epochs (
    site_id                    text PRIMARY KEY,
    dispatch_epoch             bigint NOT NULL DEFAULT 1 CHECK (dispatch_epoch >= 1),
    cluster_system_identifier  text NOT NULL DEFAULT '',
    timeline_id                bigint NOT NULL DEFAULT 0 CHECK (timeline_id >= 0),
    promotion_key              text NOT NULL DEFAULT '',
    evidence                   jsonb NOT NULL DEFAULT '{}'::jsonb,
    allocated_at               timestamptz NOT NULL DEFAULT now(),
    updated_at                 timestamptz NOT NULL DEFAULT now()
);

-- 代次分配幂等键：同一站点同一「集群系统标识 + 时间线 + 晋升标识」只分配一次。
-- 重启沿用原证据命中该行，直接返回当前代次；晋升或时间线变化产生新行并推进代次。
CREATE TABLE rcs_core.site_epoch_allocations (
    site_id                    text NOT NULL,
    cluster_system_identifier  text NOT NULL DEFAULT '',
    timeline_id                bigint NOT NULL DEFAULT 0,
    promotion_key              text NOT NULL DEFAULT '',
    dispatch_epoch             bigint NOT NULL CHECK (dispatch_epoch >= 1),
    evidence                   jsonb NOT NULL DEFAULT '{}'::jsonb,
    allocated_at               timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, cluster_system_identifier, timeline_id, promotion_key),
    FOREIGN KEY (site_id) REFERENCES rcs_core.site_epochs (site_id) ON DELETE CASCADE
);

-- 代次强制策略：站点先以 observe 观察（缺失代次放行并记录），切换 enforce 后
-- 缺失或旧/更大代次一律 STALE_EPOCH；回退开关本身写审计与门禁事件。
CREATE TABLE rcs_core.site_epoch_policies (
    site_id      text PRIMARY KEY,
    enforcement  text NOT NULL DEFAULT 'observe'
                 CHECK (enforcement IN ('observe', 'enforce')),
    updated_by   text NOT NULL DEFAULT '',
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- 生产租约：站点级唯一生产者。boot_id 绑定节点本次启动，租约到期或被释放后
-- 才能由其他节点取得；代次记录取得时的站点代次，供台账与对账核对。
CREATE TABLE rcs_core.production_leases (
    site_id        text PRIMARY KEY,
    boot_id        text NOT NULL,
    node_id        text NOT NULL DEFAULT '',
    lease_token    text NOT NULL,
    dispatch_epoch bigint NOT NULL CHECK (dispatch_epoch >= 1),
    acquired_at    timestamptz NOT NULL DEFAULT now(),
    renewed_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    released_at    timestamptz
);

-- 站点生产状态：模式、保护档与依据。缺行时由核心按部署方式决定（启用 HA 时
-- 视为 STANDBY，未启用 HA 的兼容部署不写本表）。
CREATE TABLE rcs_core.site_production_states (
    site_id                  text PRIMARY KEY,
    mode                     text NOT NULL DEFAULT 'STANDBY'
                             CHECK (mode IN ('STANDBY', 'RECONCILING', 'ACTIVE_SYNC',
                                             'WRITE_PAUSED', 'ACTIVE_DEGRADED')),
    protection_level         text NOT NULL DEFAULT 'WRITE_STOP'
                             CHECK (protection_level IN ('SYNC_CRITICAL', 'ASYNC_WAL',
                                                         'DEGRADED', 'WRITE_STOP')),
    reason                   text NOT NULL DEFAULT '',
    dispatch_epoch           bigint NOT NULL DEFAULT 0 CHECK (dispatch_epoch >= 0),
    lease_token              text,
    degraded_authorization_id text,
    updated_by               text NOT NULL DEFAULT '',
    updated_at               timestamptz NOT NULL DEFAULT now()
);

-- 降级授权：绑定站点、PG 时间线、站点代次、业务范围与过期时间（最长 30 分钟），
-- 双签记录两名不同审批人；过期后核心按 WRITE_PAUSED 处理。
CREATE TABLE rcs_core.degraded_authorizations (
    authorization_id      text PRIMARY KEY,
    site_id               text NOT NULL,
    scope                 jsonb NOT NULL DEFAULT '[]'::jsonb,
    timeline_id           bigint NOT NULL DEFAULT 0,
    dispatch_epoch        bigint NOT NULL CHECK (dispatch_epoch >= 1),
    protection_level      text NOT NULL
                          CHECK (protection_level IN ('ASYNC_WAL', 'DEGRADED')),
    requested_by          text NOT NULL DEFAULT '',
    approved_by_primary   text NOT NULL,
    approved_by_secondary text NOT NULL,
    granted_at            timestamptz NOT NULL DEFAULT now(),
    expires_at            timestamptz NOT NULL,
    revoked_at            timestamptz,
    state                 text NOT NULL DEFAULT 'active'
                          CHECK (state IN ('active', 'expired', 'revoked')),
    evidence              jsonb NOT NULL DEFAULT '{}'::jsonb,
    CONSTRAINT degraded_authorizations_dual_sign
        CHECK (approved_by_primary <> '' AND approved_by_secondary <> ''
               AND approved_by_primary <> approved_by_secondary),
    CONSTRAINT degraded_authorizations_ttl
        CHECK (expires_at > granted_at AND expires_at <= granted_at + interval '30 minutes')
);

CREATE INDEX degraded_authorizations_active_idx
    ON rcs_core.degraded_authorizations (site_id, state, expires_at DESC);

-- HA 门禁事件：模式判定、门禁拒绝、租约变化、代次分配与策略回退的追加台账。
-- 高频观测不逐条记录；拒绝与状态迁移必须记录，供按站点/时间与对象追查。
CREATE TABLE rcs_core.ha_gate_events (
    event_id       bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    site_id        text NOT NULL,
    gate           text NOT NULL,
    operation      text NOT NULL DEFAULT '',
    decision       text NOT NULL CHECK (decision IN ('allow', 'deny', 'observe', 'transition')),
    reason         text NOT NULL DEFAULT '',
    boot_id        text NOT NULL DEFAULT '',
    dispatch_epoch bigint,
    lease_token    text,
    actor          text NOT NULL DEFAULT '',
    detail         jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX ha_gate_events_site_idx
    ON rcs_core.ha_gate_events (site_id, created_at DESC);
CREATE INDEX ha_gate_events_gate_idx
    ON rcs_core.ha_gate_events (site_id, gate, created_at DESC);

-- 相关业务表增补代次列并回填初始代次 1：
--   device_sessions/control_events/send_attempts/command_intents 记录证据所属代次；
--   outbox 记录事件提交代次（跨代次仍可投递，确认按调用方代次校验）；
--   activations 记录激活提交代次；tasks 记录受理代次。
ALTER TABLE rcs_core.device_sessions
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.control_events
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.send_attempts
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.command_intents
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.outbox
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.activations
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.tasks
    ADD COLUMN dispatch_epoch bigint NOT NULL DEFAULT 1;

-- 代次维度的对账查询：按代次统计未完成回传与激活记录。
CREATE INDEX outbox_dispatch_epoch_idx
    ON rcs_core.outbox (site_id, dispatch_epoch, status);
CREATE INDEX activations_dispatch_epoch_idx
    ON rcs_core.activations (site_id, dispatch_epoch);
