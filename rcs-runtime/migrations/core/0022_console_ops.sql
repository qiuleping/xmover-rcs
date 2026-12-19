-- core 域 0022：控制台处置与权限（22 控制台处置与权限契约，Q9–Q12）。
--
-- 新增控制台动作授权（站点级 + 动作级，DOMAIN/AREA 预留但不参与判定）、
-- 通用幂等台账、回传重投记录与一次性确认令牌、证据导出状态与制品、
-- 派发门禁复核记录；并为 Outbox 增补人工重投计数与最近投递结果列。
--
-- 发布与回滚（先迁移、再换二进制）：
--   * 本迁移只新增表/列与索引，不改既有列语义；旧版本二进制不读写新表，
--     新版本二进制在迁移完成前不会启动（启动不自动迁移，由发布步骤执行）。
--   * 回滚：先回滚二进制到不含 ConsoleOps 的版本，再按依赖顺序
--     DROP TABLE rcs_core.dispatch_reevaluations / evidence_exports /
--     callback_resend_operations / console_confirmation_tokens /
--     console_operations / console_grants；
--     ALTER TABLE rcs_core.outbox DROP COLUMN last_error_code,
--     DROP COLUMN last_http_status, DROP COLUMN manual_resend_count；
--     最后删除 rcs_meta.schema_migrations 中 domain='core' 且
--     name='0022_console_ops.sql' 的记录，否则重新迁移会跳过。

-- ---------- Q10 控制台动作授权 ----------
-- 本期只判定 (scope_type='SITE', scope_id='')；DOMAIN/AREA 允许建行但不放权。
CREATE TABLE rcs_core.console_grants (
    grant_id     text PRIMARY KEY,
    site_id      text NOT NULL,
    principal_id text NOT NULL,
    action       text NOT NULL,
    scope_type   text NOT NULL DEFAULT 'SITE',   -- SITE | DOMAIN | AREA
    scope_id     text NOT NULL DEFAULT '',       -- SITE 行为空；其余存域/区域 ID
    enabled      boolean NOT NULL DEFAULT true,
    granted_by   text NOT NULL,
    granted_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT console_grants_scope_type CHECK (scope_type IN ('SITE', 'DOMAIN', 'AREA')),
    UNIQUE (site_id, principal_id, action, scope_type, scope_id)
);

CREATE INDEX console_grants_lookup_idx
    ON rcs_core.console_grants (site_id, principal_id, action) WHERE enabled;

-- ---------- 通用幂等台账（保留 30 天） ----------
-- 同 (site, action, operationId) 只允许一条；request_digest 由业务字段计算，
-- reason/请求 ID/时间戳不参与比较。
CREATE TABLE rcs_core.console_operations (
    site_id        text NOT NULL,
    action         text NOT NULL,
    operation_id   text NOT NULL,
    request_digest text NOT NULL,
    result_ref     text NOT NULL DEFAULT '',
    principal_id   text NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, action, operation_id)
);

CREATE INDEX console_operations_created_idx
    ON rcs_core.console_operations (created_at);

-- ---------- Q9 一次性确认令牌 ----------
-- token_id 为 sha256(confirmationToken) 的十六进制摘要，不落令牌原文；
-- 绑定站点/事件/目的端/报文摘要/尝试号/操作者，一次性使用（used_at）。
CREATE TABLE rcs_core.console_confirmation_tokens (
    token_id         text PRIMARY KEY,
    site_id          text NOT NULL,
    event_id         text NOT NULL,
    destination_id   text NOT NULL,
    payload_digest   text NOT NULL,
    delivery_attempt integer NOT NULL,
    principal_id     text NOT NULL,
    jti              text NOT NULL,
    issued_at        timestamptz NOT NULL DEFAULT now(),
    expires_at       timestamptz NOT NULL,
    used_at          timestamptz
);

CREATE INDEX console_confirmation_tokens_event_idx
    ON rcs_core.console_confirmation_tokens (site_id, event_id, issued_at DESC);

-- ---------- Q9 重投记录 ----------
-- confirmation_token_id 唯一：同一确认令牌不能跨 operationId 复用。
CREATE TABLE rcs_core.callback_resend_operations (
    resend_id              text PRIMARY KEY,
    site_id                text NOT NULL,
    event_id               text NOT NULL,
    event_key              text NOT NULL,
    destination_id         text NOT NULL,
    operation_id           text NOT NULL,
    principal_id           text NOT NULL,
    before_status          text NOT NULL,
    after_status           text NOT NULL,
    delivery_attempt       integer NOT NULL,
    manual_resend_count    integer NOT NULL,
    payload_digest         text NOT NULL,
    confirmation_token_id  text NOT NULL,
    reason                 text NOT NULL,
    request_id             text NOT NULL,
    created_at             timestamptz NOT NULL DEFAULT now(),
    UNIQUE (confirmation_token_id)
);

CREATE INDEX callback_resend_operations_event_idx
    ON rcs_core.callback_resend_operations (site_id, event_id, created_at DESC);

-- ---------- Q11 证据导出 ----------
-- 制品与站点同域保存（本表 bytea 随站点主备复制），默认保留 24h；
-- 状态行保留 7 天用于审计。
CREATE TABLE rcs_core.evidence_exports (
    export_id      text PRIMARY KEY,
    site_id        text NOT NULL,
    operation_id   text NOT NULL,
    principal_id   text NOT NULL,
    request_id     text NOT NULL,
    kind           text NOT NULL,
    format         text NOT NULL,
    filters        jsonb NOT NULL DEFAULT '{}'::jsonb,
    filters_digest text NOT NULL,
    reason         text NOT NULL DEFAULT '',
    state          text NOT NULL DEFAULT 'QUEUED',
    row_count      bigint NOT NULL DEFAULT 0,
    size_bytes     bigint NOT NULL DEFAULT 0,
    sha256         text NOT NULL DEFAULT '',
    artifact       bytea,
    failure_reason text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz,
    completed_at   timestamptz,
    expires_at     timestamptz,
    CONSTRAINT evidence_exports_kind CHECK (kind IN ('HANDOVER', 'COMMAND', 'CALLBACK')),
    CONSTRAINT evidence_exports_format CHECK (format IN ('JSONL', 'CSV')),
    CONSTRAINT evidence_exports_state CHECK
        (state IN ('QUEUED', 'RUNNING', 'READY', 'FAILED', 'EXPIRED'))
);

CREATE INDEX evidence_exports_state_idx
    ON rcs_core.evidence_exports (site_id, state, created_at);
CREATE INDEX evidence_exports_expiry_idx
    ON rcs_core.evidence_exports (expires_at)
    WHERE state IN ('READY', 'FAILED');

-- ---------- Q12 派发门禁复核 ----------
-- 活跃唯一索引保证同一任务至多一条 PENDING/RUNNING 申请。
CREATE TABLE rcs_core.dispatch_reevaluations (
    reevaluation_id        text PRIMARY KEY,
    site_id                text NOT NULL,
    operation_id           text NOT NULL,
    target_type            text NOT NULL DEFAULT 'TASK',
    target_id              text NOT NULL,
    task_version           bigint NOT NULL,
    expected_task_version  bigint,
    state                  text NOT NULL DEFAULT 'PENDING',
    requested_by           text NOT NULL,
    request_id             text NOT NULL,
    reason                 text NOT NULL DEFAULT '',
    evidence_refs          jsonb NOT NULL DEFAULT '[]'::jsonb,
    site_epoch             bigint NOT NULL DEFAULT 1,
    gate_code              text NOT NULL DEFAULT '',
    gate_detail            text NOT NULL DEFAULT '',
    checks                 jsonb NOT NULL DEFAULT '[]'::jsonb,
    failure_reason         text NOT NULL DEFAULT '',
    requested_at           timestamptz NOT NULL DEFAULT now(),
    started_at             timestamptz,
    decided_at             timestamptz,
    expires_at             timestamptz,
    next_eligible_at       timestamptz,
    CONSTRAINT dispatch_reevaluations_target CHECK (target_type IN ('TASK')),
    CONSTRAINT dispatch_reevaluations_state CHECK
        (state IN ('PENDING', 'RUNNING', 'SATISFIED', 'STILL_BLOCKED', 'REJECTED', 'FAILED', 'EXPIRED'))
);

CREATE UNIQUE INDEX dispatch_reevaluations_active_idx
    ON rcs_core.dispatch_reevaluations (site_id, target_type, target_id)
    WHERE state IN ('PENDING', 'RUNNING');
CREATE INDEX dispatch_reevaluations_site_idx
    ON rcs_core.dispatch_reevaluations (site_id, requested_at DESC);

-- ---------- Outbox 人工重投与最近投递结果 ----------
-- manual_resend_count 只由人工重投递增；last_http_status/last_error_code 记录
-- 最近一次投递结果供预览与证据查询（不保存报文原文）。
ALTER TABLE rcs_core.outbox
    ADD COLUMN manual_resend_count integer NOT NULL DEFAULT 0;
ALTER TABLE rcs_core.outbox
    ADD COLUMN last_http_status integer;
ALTER TABLE rcs_core.outbox
    ADD COLUMN last_error_code text;
