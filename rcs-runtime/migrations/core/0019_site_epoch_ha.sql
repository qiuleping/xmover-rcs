-- D18 双机接管核心：站点代次、生产租约、降级授权、HA 门禁事件与代次列。
--
-- 依据 20双机接管设计.md v2.0 §3（站点代次）、§4.1/§4.2（五状态与租约）、
-- §6.1（四档保护）、§7.1（降级授权）、§14.1（迁移与表）。
--
-- 合并顺序要求：策略配置分支已占用 0018_policy_config_operations.sql，
-- 本迁移编号为 0019；必须先合并策略配置迁移，再合并本迁移。
-- 若本地开发库曾应用未合并的 0018_site_epoch_ha.sql，请重建开发库或手工
-- 回滚该文件后再执行本迁移（表名与列名已按设计文档统一）。

-- ---------- M1 站点代次（只增不减，按 timeline 幂等） ----------
CREATE TABLE rcs_core.site_epoch (
    site_id        text        NOT NULL,
    epoch          bigint      NOT NULL,
    timeline_id    bigint      NOT NULL,
    previous_epoch bigint,
    promoted_at    timestamptz NOT NULL DEFAULT now(),
    promoted_by    text        NOT NULL,
    reason         text        NOT NULL,
    evidence       jsonb       NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (site_id, epoch),
    UNIQUE (site_id, timeline_id)
);

-- 当前代次只读视图：各服务不各写一份查询（20 §3.2）。
CREATE VIEW rcs_core.current_site_epoch AS
SELECT DISTINCT ON (site_id)
       site_id, epoch, timeline_id, previous_epoch, promoted_at, promoted_by, reason
FROM rcs_core.site_epoch
ORDER BY site_id, epoch DESC;

-- M6 幂等分配函数：同一 site + timeline 返回原代次；新 timeline 在最大代次上 +1。
-- SECURITY DEFINER 由迁移角色持有，应用账号只读 site_epoch。
CREATE OR REPLACE FUNCTION rcs_core.allocate_site_epoch(
    p_site_id     text,
    p_timeline_id bigint,
    p_promoted_by text  DEFAULT 'rcs-core',
    p_reason      text  DEFAULT 'promote',
    p_evidence    jsonb DEFAULT '{}'::jsonb)
RETURNS TABLE (epoch bigint, timeline_id bigint, promoted_at timestamptz)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = rcs_core, pg_temp
AS $$
DECLARE
    v_previous bigint;
    v_next     bigint;
    v_epoch    bigint;
    v_promoted timestamptz;
BEGIN
    IF p_site_id IS NULL OR btrim(p_site_id) = '' THEN
        RAISE EXCEPTION 'site_id 不能为空';
    END IF;
    IF p_timeline_id IS NULL OR p_timeline_id <= 0 THEN
        RAISE EXCEPTION 'timeline_id 必须为正数（取自主库 pg_control_checkpoint）';
    END IF;

    -- 站点级稳定锁：并发晋升/重启只允许一个事务计算下一 代次。
    PERFORM pg_advisory_xact_lock(hashtext('rcs-site-epoch:' || p_site_id));

    RETURN QUERY
        SELECT e.epoch, e.timeline_id, e.promoted_at
        FROM rcs_core.site_epoch e
        WHERE e.site_id = p_site_id AND e.timeline_id = p_timeline_id;
    IF FOUND THEN
        RETURN;
    END IF;

    SELECT COALESCE(MAX(e.epoch), 0) INTO v_previous
    FROM rcs_core.site_epoch e WHERE e.site_id = p_site_id;
    v_next := v_previous + 1;

    INSERT INTO rcs_core.site_epoch
        (site_id, epoch, timeline_id, previous_epoch, promoted_by, reason, evidence)
    VALUES
        (p_site_id, v_next, p_timeline_id, NULLIF(v_previous, 0),
         COALESCE(NULLIF(btrim(p_promoted_by), ''), 'rcs-core'),
         COALESCE(NULLIF(btrim(p_reason), ''), 'promote'),
         COALESCE(p_evidence, '{}'::jsonb))
    RETURNING site_epoch.epoch, site_epoch.promoted_at INTO v_epoch, v_promoted;

    epoch := v_epoch;
    timeline_id := p_timeline_id;
    promoted_at := v_promoted;
    RETURN NEXT;
END;
$$;

-- ---------- 代次强制策略（observe/enforce，回退可审计） ----------
CREATE TABLE rcs_core.site_epoch_policies (
    site_id      text PRIMARY KEY,
    enforcement  text NOT NULL DEFAULT 'observe'
                 CHECK (enforcement IN ('observe', 'enforce')),
    reason       text NOT NULL DEFAULT '',
    rollback_ack text,
    expires_at   timestamptz,
    updated_by   text,
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- ---------- M2 生产租约（站点级单写者，boot_id 绑定） ----------
CREATE TABLE rcs_core.site_production_lease (
    site_id         text PRIMARY KEY,
    epoch           bigint NOT NULL,
    holder_node     text,
    holder_instance text NOT NULL,
    lease_token     text NOT NULL,
    mode            text NOT NULL DEFAULT 'ACTIVE'
                    CHECK (mode IN ('ACTIVE', 'PAUSED', 'DEGRADED')),
    protection_tier text NOT NULL DEFAULT 'ASYNC_WAL'
                    CHECK (protection_tier IN ('SYNC_CRITICAL', 'ASYNC_WAL', 'DEGRADED', 'PAUSED')),
    grant_id        text,
    heartbeat_at    timestamptz NOT NULL,
    expires_at      timestamptz NOT NULL
);

-- ---------- M3 降级授权（双签、范围、TTL 30/60 分钟、撤销） ----------
CREATE TABLE rcs_core.degradation_grants (
    grant_id     text PRIMARY KEY,
    site_id      text NOT NULL,
    epoch        bigint NOT NULL,
    timeline_id  bigint NOT NULL,
    scope        jsonb NOT NULL DEFAULT '{}'::jsonb,
    reason       text NOT NULL,
    requested_by text,
    approved_by  text[] NOT NULL,
    ticket       text,
    granted_at   timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz,
    state        text NOT NULL DEFAULT 'active'
                 CHECK (state IN ('active', 'expired', 'revoked')),
    evidence     jsonb NOT NULL DEFAULT '{}'::jsonb,
    CONSTRAINT degradation_grants_two_approvers CHECK (cardinality(approved_by) >= 2),
    CONSTRAINT degradation_grants_ttl CHECK (expires_at <= granted_at + interval '60 minutes')
);

-- ---------- 生产状态（五状态 + RECONCILING 子阶段 + 四档保护） ----------
CREATE TABLE rcs_core.site_production_states (
    site_id             text PRIMARY KEY,
    mode                text NOT NULL,
    reconcile_phase     text,
    protection_level    text NOT NULL,
    reason              text NOT NULL DEFAULT '',
    site_epoch          bigint NOT NULL DEFAULT 1,
    lease_token         text,
    degraded_grant_id   text,
    updated_by          text,
    updated_at          timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT site_production_states_mode CHECK (mode IN
        ('STANDBY', 'RECONCILING', 'ACTIVE_SYNC', 'WRITE_PAUSED', 'ACTIVE_DEGRADED')),
    CONSTRAINT site_production_states_phase CHECK (reconcile_phase IS NULL OR reconcile_phase IN ('data', 'ingress')),
    CONSTRAINT site_production_states_tier CHECK (protection_level IN
        ('SYNC_CRITICAL', 'ASYNC_WAL', 'DEGRADED', 'PAUSED'))
);

-- ---------- M5 HA 门禁事件（创建/删除、boot_id、审批人、范围、到期、工单） ----------
CREATE TABLE rcs_core.ha_gate_events (
    event_id    bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    site_id     text NOT NULL,
    gate        text NOT NULL,
    operation   text NOT NULL,
    decision    text NOT NULL CHECK (decision IN ('allow', 'deny', 'observe', 'transition')),
    reason      text NOT NULL DEFAULT '',
    boot_id     text,
    site_epoch  bigint,
    lease_token text,
    actor       text,
    approver    text,
    ticket      text,
    expires_at  timestamptz,
    detail      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX ha_gate_events_site_idx ON rcs_core.ha_gate_events (site_id, created_at DESC);
CREATE INDEX degradation_grants_site_idx ON rcs_core.degradation_grants (site_id, expires_at DESC);

-- ---------- M4 现有表代次列（默认 1 回填存量，历史数据不追溯） ----------
ALTER TABLE rcs_core.device_sessions
    ADD COLUMN session_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.send_attempts
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.command_intents
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.control_events
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.outbox
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.activations
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.tasks
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.cross_domain_handoffs
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;

-- M7 索引：按代次领取、对账与激活查询（outbox 无 available_at，按状态/创建时间）。
CREATE INDEX outbox_site_epoch_idx ON rcs_core.outbox (site_epoch, status, created_at);
CREATE INDEX send_attempts_site_epoch_idx ON rcs_core.send_attempts (site_epoch, device_id);
CREATE INDEX activations_site_epoch_idx ON rcs_core.activations (site_epoch);
CREATE INDEX device_sessions_session_epoch_idx ON rcs_core.device_sessions (session_epoch);

-- ---------- M8 存量站点回填初始代次 1（U12：历史数据不追溯） ----------
DO $$
DECLARE
    v_timeline bigint;
BEGIN
    -- timeline 优先取主库控制信息；无权限时从当前 WAL 文件名解析；再失败按 1。
    BEGIN
        SELECT c.timeline_id INTO v_timeline FROM pg_control_checkpoint() c;
    EXCEPTION WHEN OTHERS THEN
        BEGIN
            SELECT ('x' || substr(pg_walfile_name(pg_current_wal_lsn()), 1, 8))::bit(32)::bigint
            INTO v_timeline;
        EXCEPTION WHEN OTHERS THEN
            v_timeline := 1;
        END;
    END;
    IF v_timeline IS NULL OR v_timeline <= 0 THEN
        v_timeline := 1;
    END IF;

    INSERT INTO rcs_core.site_epoch
        (site_id, epoch, timeline_id, previous_epoch, promoted_by, reason, evidence)
    SELECT s.site_id, 1, v_timeline, NULL, 'migration', 'backfill',
           jsonb_build_object('note', '历史数据不追溯，初始代次 1', 'backfilledAt', now())
    FROM (
        SELECT site_id FROM rcs_core.tasks
        UNION SELECT site_id FROM rcs_core.outbox
        UNION SELECT site_id FROM rcs_core.activations
        UNION SELECT site_id FROM rcs_core.cross_domain_handoffs
        UNION SELECT site_id FROM rcs_core.scheduling_domains
    ) s
    ON CONFLICT (site_id, timeline_id) DO NOTHING;
END;
$$;
