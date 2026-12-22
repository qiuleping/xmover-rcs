-- core 域 0033：D23/D24 前一半——WMS 腿映射与派生投影 + 在途控制字段（V1.2）。
--
-- 上位口径：25 号 §8 第 8 条（P-46–P-49）；《D23-D24 V1.2 业务流程口径》
-- §2（取消）、§3（暂停/恢复）、§4（改派）、§5（投影）、§6（与既有状态机关系）。
--
-- 本迁移只做「结构 + 字段」，不改变任何既有判定：
--   1. wms_task_leg：外部 WMS 任务 → 车辆腿的映射行。一条外部单在 V1.x 恒为一腿，
--      两腿（cargoLift 源腿 + 目标腿）由后续步骤按同一张表追加 leg_seq=2。
--      唯一性上移到本表：tasks 侧 UNIQUE (site_id, source_id, external_task_id)
--      **本迁移不改**（25 号已定三步上线：先加表与列、双写、再切唯一约束），
--      因此在切约束前同一外部单仍只能有一条 task，两腿部署前不会出现撞键。
--   2. wms_task_projection：派生投影行，只由派生函数写、只单调前进。不得在本表
--      存放任何「只存在于此表」的业务事实（可由腿状态整表重算，D24R-2）。
--   3. tasks 在途控制字段：待决控制标记、取消范围与停靠点、货物位置快照、
--      改派计数、恢复落点与暂停期校验快照。**不新增任务状态值**，只让既有
--      CANCELING/RECONCILING 具备推进所需的落点信息。
--   4. cargo_drop_takeovers：载货取消的「待落货」接管工单（N04 第一段的最小落点），
--      由取消收尾自动创建；N04 正式接管表落地时按 takeover_id 迁移，不并行两套语义。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * 三张表均为新表，旧版本二进制不读写；tasks 只新增可空/带默认值列，
--     PostgreSQL 11+ 带默认值加列只改元数据，不重写表。
--   * 不做数据回填：腿映射与投影都由写入路径按需创建（投影是派生数据，重算即可）；
--     存量任务在开关关闭时完全不受影响。
--   * 回滚（先回二进制，再执行）：
--       DROP TABLE rcs_core.cargo_drop_takeovers;
--       DROP TABLE rcs_core.wms_task_projection;
--       DROP TABLE rcs_core.wms_task_leg;
--       DROP INDEX rcs_core.tasks_site_canceling_idx,
--                  rcs_core.tasks_site_pause_pending_idx;
--       ALTER TABLE rcs_core.tasks
--         DROP CONSTRAINT tasks_pending_control_chk,
--         DROP CONSTRAINT tasks_cancel_scope_chk,
--         DROP CONSTRAINT tasks_resume_disposition_chk;
--       ALTER TABLE rcs_core.tasks
--         DROP COLUMN pause_control_version, DROP COLUMN pause_auth_version,
--         DROP COLUMN pause_workflow_revision, DROP COLUMN pause_activation_id,
--         DROP COLUMN resume_disposition, DROP COLUMN reassign_count,
--         DROP COLUMN cargo_snapshot_at, DROP COLUMN cargo_position_node,
--         DROP COLUMN cargo_id, DROP COLUMN cancel_stop_evidence,
--         DROP COLUMN cancel_requested_at, DROP COLUMN cancel_stop_point_id,
--         DROP COLUMN cancel_scope, DROP COLUMN pending_control;
--     新列承载的在途控制信息回退后丢失，需确认无 CANCELING/PAUSED 任务后再回滚。

-- ---------- 1. 外部单 → 车辆腿映射 ----------

CREATE TABLE IF NOT EXISTS rcs_core.wms_task_leg (
    site_id           text NOT NULL,
    source_id         text NOT NULL,
    external_task_id  text NOT NULL,
    leg_seq           integer NOT NULL,
    leg_role          text NOT NULL,
    task_id           text NOT NULL REFERENCES rcs_core.tasks(task_id),
    cargo_transfer_id text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    -- 外部单内腿序号唯一：两腿场景由 (leg_seq=1,2) 区分，不依赖 tasks 侧唯一键。
    PRIMARY KEY (site_id, source_id, external_task_id, leg_seq),
    -- 一条车辆腿只归属一个外部单（腿级改派不换腿，只换车）。
    CONSTRAINT wms_task_leg_task_uq UNIQUE (task_id),
    CONSTRAINT wms_task_leg_role_chk
        CHECK (leg_role IN ('SINGLE', 'SOURCE', 'TARGET')),
    -- 腿序号与角色固定对应：单腿=1，源腿=1，目标腿=2。
    CONSTRAINT wms_task_leg_seq_chk
        CHECK ((leg_role = 'SINGLE' AND leg_seq = 1)
            OR (leg_role = 'SOURCE' AND leg_seq = 1)
            OR (leg_role = 'TARGET' AND leg_seq = 2))
);

COMMENT ON TABLE rcs_core.wms_task_leg IS
    'D24：外部 WMS 任务到车辆腿的映射（一条外部单 1–2 条腿），唯一性由本表承担';
COMMENT ON COLUMN rcs_core.wms_task_leg.leg_seq IS
    '外部单内腿序号：单腿/源腿=1，目标腿=2';
COMMENT ON COLUMN rcs_core.wms_task_leg.leg_role IS
    '腿角色：SINGLE（普通单腿）/ SOURCE（cargoLift 源腿）/ TARGET（cargoLift 目标腿）';
COMMENT ON COLUMN rcs_core.wms_task_leg.cargo_transfer_id IS
    'cargoTransfer 本体 ID（可空）：持货跟随货物而非车辆，改派不改此值';

CREATE INDEX IF NOT EXISTS wms_task_leg_site_role_idx
    ON rcs_core.wms_task_leg (site_id, leg_role);

-- ---------- 2. 派生 WMS 投影 ----------

CREATE TABLE IF NOT EXISTS rcs_core.wms_task_projection (
    site_id            text NOT NULL,
    source_id          text NOT NULL,
    external_task_id   text NOT NULL,
    wms_status         text NOT NULL,
    projection_version bigint NOT NULL DEFAULT 0,
    active_leg_seq     integer,
    wms_station        text,
    wms_layer          integer,
    wms_vehicle_id     text,
    op_time            timestamptz,
    updated_at         timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, source_id, external_task_id),
    CONSTRAINT wms_task_projection_status_chk CHECK (wms_status IN
        ('wait', 'dispatch', 'load', 'unload', 'finished', 'finished_manual',
         'failed', 'cancel')),
    CONSTRAINT wms_task_projection_version_chk CHECK (projection_version >= 0)
);

COMMENT ON TABLE rcs_core.wms_task_projection IS
    'D24：外部单的派生投影行（只由派生函数写、只单调前进，可由腿状态整表重算）';
COMMENT ON COLUMN rcs_core.wms_task_projection.projection_version IS
    '投影版本：每次前进 +1，投递与对账按此排序（09 §4-1 不越过失败事件）';
COMMENT ON COLUMN rcs_core.wms_task_projection.active_leg_seq IS
    '活跃腿序号（非终态腿中 leg_seq 最小者）；两腿都终态时为空';

CREATE INDEX IF NOT EXISTS wms_task_projection_status_idx
    ON rcs_core.wms_task_projection (site_id, wms_status, updated_at);

-- ---------- 3. tasks 在途控制字段（D23） ----------

ALTER TABLE rcs_core.tasks
    -- 待决控制标记：段边界暂停排队中（不新增状态值，任务仍为 RUNNING）。
    ADD COLUMN IF NOT EXISTS pending_control text NOT NULL DEFAULT '',
    -- 取消范围：进入 CANCELING 时固定，执行中取消为 CURRENT_SEGMENT_END。
    ADD COLUMN IF NOT EXISTS cancel_scope text NOT NULL DEFAULT '',
    -- 站点冻结的合法停靠点（CURRENT_SEGMENT_END 必填）。
    ADD COLUMN IF NOT EXISTS cancel_stop_point_id text,
    ADD COLUMN IF NOT EXISTS cancel_requested_at timestamptz,
    -- 停稳证据摘要（no-movement / position-stopped:<node>），取消收尾的唯一依据。
    ADD COLUMN IF NOT EXISTS cancel_stop_evidence text,
    -- 载货取消的货物位置快照（三条件之一，缺一不得进入 CANCELED）。
    ADD COLUMN IF NOT EXISTS cargo_id text,
    ADD COLUMN IF NOT EXISTS cargo_position_node text,
    ADD COLUMN IF NOT EXISTS cargo_snapshot_at timestamptz,
    -- 腿级改派计数（每次成功改派 +1，审计与热点域限流用）。
    ADD COLUMN IF NOT EXISTS reassign_count integer NOT NULL DEFAULT 0,
    -- 恢复落点：RESUME_IN_PLACE（原段仍有效）或 REDISPATCH（原段失效回 READY）。
    ADD COLUMN IF NOT EXISTS resume_disposition text NOT NULL DEFAULT '',
    -- 暂停时刻的绑定快照，供恢复六项校验逐项比对（不改即为同一绑定）。
    ADD COLUMN IF NOT EXISTS pause_activation_id text,
    ADD COLUMN IF NOT EXISTS pause_workflow_revision text,
    ADD COLUMN IF NOT EXISTS pause_auth_version bigint,
    ADD COLUMN IF NOT EXISTS pause_control_version bigint;

COMMENT ON COLUMN rcs_core.tasks.pending_control IS
    'D23：待决控制标记（空 / PAUSE_REQUESTED）；段边界暂停排队中，任务状态仍为 RUNNING';
COMMENT ON COLUMN rcs_core.tasks.cancel_scope IS
    'D23：取消范围（空 / WAIT_ONLY / CURRENT_SEGMENT_END）；进入 CANCELING 时固定';
COMMENT ON COLUMN rcs_core.tasks.cancel_stop_point_id IS
    'D23：取消停靠点（站点冻结的合法停靠点），执行中取消的停稳目标';
COMMENT ON COLUMN rcs_core.tasks.cancel_stop_evidence IS
    'D23：停稳证据摘要（no-movement / position-stopped:<node>），仅在证据成立时写入';
COMMENT ON COLUMN rcs_core.tasks.cargo_id IS
    'D23：载货取消时的货物标识快照（来自任务程序 carrierNos/container）';
COMMENT ON COLUMN rcs_core.tasks.cargo_position_node IS
    'D23：载货取消时的货物位置节点快照（与停靠点同时成立才允许 CANCELED）';
COMMENT ON COLUMN rcs_core.tasks.resume_disposition IS
    'D23：恢复落点（空 / RESUME_IN_PLACE / REDISPATCH）';
COMMENT ON COLUMN rcs_core.tasks.pause_auth_version IS
    'D23：暂停时刻任务活跃预约的授权版本快照（恢复第 3 项校验比对）';
COMMENT ON COLUMN rcs_core.tasks.pause_control_version IS
    'D23：暂停时刻车辆控制版本快照（恢复第 2 项校验比对）';

ALTER TABLE rcs_core.tasks
    ADD CONSTRAINT tasks_pending_control_chk
        CHECK (pending_control IN ('', 'PAUSE_REQUESTED')),
    ADD CONSTRAINT tasks_cancel_scope_chk
        CHECK (cancel_scope IN ('', 'WAIT_ONLY', 'CURRENT_SEGMENT_END')),
    ADD CONSTRAINT tasks_resume_disposition_chk
        CHECK (resume_disposition IN ('', 'RESUME_IN_PLACE', 'REDISPATCH'));

-- 取消处理中 / 待决暂停的任务很少：用部分索引驱动兜底推进，避免扫全表任务。
CREATE INDEX IF NOT EXISTS tasks_site_canceling_idx
    ON rcs_core.tasks (site_id, updated_at)
    WHERE state = 7;
CREATE INDEX IF NOT EXISTS tasks_site_pause_pending_idx
    ON rcs_core.tasks (site_id, updated_at)
    WHERE pending_control = 'PAUSE_REQUESTED';

-- ---------- 4. 待落货接管工单（载货取消收尾） ----------

CREATE TABLE IF NOT EXISTS rcs_core.cargo_drop_takeovers (
    takeover_id    text PRIMARY KEY,
    site_id        text NOT NULL,
    task_id        text NOT NULL REFERENCES rcs_core.tasks(task_id),
    cargo_id       text NOT NULL,
    position_node  text NOT NULL,
    stop_point_id  text,
    state          text NOT NULL DEFAULT 'PENDING',
    reason         text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    -- 同一任务只开一张待落货工单：重复取消/重启重放幂等。
    CONSTRAINT cargo_drop_takeovers_task_uq UNIQUE (site_id, task_id),
    CONSTRAINT cargo_drop_takeovers_state_chk
        CHECK (state IN ('PENDING', 'ACKNOWLEDGED', 'SETTLED', 'CANCELED'))
);

COMMENT ON TABLE rcs_core.cargo_drop_takeovers IS
    'D23：载货取消自动创建的「待落货」接管工单（N04 第一段最小落点）';
COMMENT ON COLUMN rcs_core.cargo_drop_takeovers.position_node IS
    '货物位置快照节点：取消收尾时车辆所在（停稳）节点';
COMMENT ON COLUMN rcs_core.cargo_drop_takeovers.state IS
    'PENDING（待现场落货）/ ACKNOWLEDGED（现场已确认）/ SETTLED（落货完成）/ CANCELED';

CREATE INDEX IF NOT EXISTS cargo_drop_takeovers_state_idx
    ON rcs_core.cargo_drop_takeovers (site_id, state, created_at);

-- ---------- 5. 确认令牌维度泛化（动作 + 目标） ----------

-- 现状（0022）令牌只表达“回传事件重投”维度：event_id/destination_id/payload_digest/
-- delivery_attempt。任务动作（载货取消、已载货腿改派、强制接管）需要「动作 + 目标」
-- 维度，因此增列并允许两种维度共存：
--   * 事件维度：event_id <> ''（旧用法，列语义与写路径完全不变）；
--   * 动作维度：action <> '' AND target_id <> ''（新增）。
-- 事件维度列改为“有默认值的 NOT NULL”，动作维度行以空串写入，旧行不受影响。
ALTER TABLE rcs_core.console_confirmation_tokens
    ADD COLUMN IF NOT EXISTS action      text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS target_kind text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS target_id   text NOT NULL DEFAULT '',
    ALTER COLUMN event_id SET DEFAULT '',
    ALTER COLUMN destination_id SET DEFAULT '',
    ALTER COLUMN payload_digest SET DEFAULT '',
    ALTER COLUMN delivery_attempt SET DEFAULT 0;

COMMENT ON COLUMN rcs_core.console_confirmation_tokens.action IS
    'D24：动作维度令牌的动作码（task.cancel / task.reassign / takeover.create 等）；事件维度为空';
COMMENT ON COLUMN rcs_core.console_confirmation_tokens.target_kind IS
    'D24：动作维度令牌的目标类型（TASK / TAKEOVER）；事件维度为空';
COMMENT ON COLUMN rcs_core.console_confirmation_tokens.target_id IS
    'D24：动作维度令牌的目标 ID（taskId / takeoverId）；事件维度为空';

ALTER TABLE rcs_core.console_confirmation_tokens
    ADD CONSTRAINT console_confirmation_tokens_dimension_chk
        CHECK (event_id <> '' OR (action <> '' AND target_id <> ''));

-- 动作维度消费与去重查询：按 (站点, 动作, 目标) 取最近令牌。
CREATE INDEX IF NOT EXISTS console_confirmation_tokens_action_idx
    ON rcs_core.console_confirmation_tokens (site_id, action, target_id, issued_at DESC);
