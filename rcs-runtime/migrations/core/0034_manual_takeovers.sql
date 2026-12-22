-- core 域 0034：D23/D24 后一半——人工接管工单（N04 三段式的正式落点）。
--
-- 上位口径：25 号 §8 第 8 条（P-46–P-49）；《D23-D24 V1.2 业务流程口径》
-- §2.5（载货取消收尾）、§3.3（不提供强制恢复）、§4.4（已载货腿改派）、
-- §7.3（`takeover.create` / `takeover.confirm` 两个动作码）。
--
-- 与 0033 `cargo_drop_takeovers` 的关系（不并行两套语义）：
--   * 0033 的 `cargo_drop_takeovers` 是“载货取消自动开单”的最小落点，只有一段
--     （PENDING → ACKNOWLEDGED/SETTLED），不带发起人、操作号与强制标记；
--   * 本表是 N04 三段式（创建 → 现场确认 → 恢复运行）的正式表，`kind` 区分
--     强制接管（FORCED）、常规协助接管（ASSIST）与载货取消自动开单（CARGO_DROP）；
--   * 按 0033 文件头约定，`cargo_drop_takeovers` 的存量行在 N04 稳定后按
--     takeover_id 迁入本表；本迁移**不迁移、不改写**既有行，两个写路径互不影响。
--
-- 本迁移只新增一张表与索引，不改任何既有表/列/约束：
--   * 旧版本二进制不读写本表；
--   * 回滚（先回二进制，再执行）：
--       DROP TABLE rcs_core.manual_takeovers;
--     回滚会丢失尚未收尾的接管工单，需确认无 PENDING/ACKNOWLEDGED 工单后再执行。

CREATE TABLE IF NOT EXISTS rcs_core.manual_takeovers (
    takeover_id   text PRIMARY KEY,
    site_id       text NOT NULL,
    task_id       text NOT NULL REFERENCES rcs_core.tasks(task_id),
    -- 工单种类：FORCED（强制接管，需双人确认）/ ASSIST（常规协助接管）/
    -- CARGO_DROP（载货取消自动开单，与 0033 同一语义）。
    kind          text NOT NULL,
    -- 强制形态标记：与 kind=FORCED 严格对应，供审计与前端直接判定。
    forced        boolean NOT NULL DEFAULT false,
    -- 三段式状态：PENDING（待现场确认）→ ACKNOWLEDGED（现场已确认）→
    -- SETTLED（恢复运行已收尾）；CANCELED 由操作者作废工单。
    state         text NOT NULL DEFAULT 'PENDING',
    reason        text NOT NULL DEFAULT '',
    -- 载货场景的货物标识与位置快照（非载货工单为空）。
    cargo_id      text,
    position_node text,
    created_by    text NOT NULL,
    operation_id  text NOT NULL,
    confirmed_by  text,
    confirmed_at  timestamptz,
    confirm_note  text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT manual_takeovers_kind_chk
        CHECK (kind IN ('FORCED', 'ASSIST', 'CARGO_DROP')),
    CONSTRAINT manual_takeovers_state_chk
        CHECK (state IN ('PENDING', 'ACKNOWLEDGED', 'SETTLED', 'CANCELED')),
    -- 强制形态只能是 FORCED，FORCED 必须带强制标记：两者不允许错配。
    CONSTRAINT manual_takeovers_forced_chk
        CHECK ((kind = 'FORCED') = forced),
    -- 同一 operationId 只落一张工单：重复提交按幂等返回既有工单。
    CONSTRAINT manual_takeovers_operation_uq UNIQUE (site_id, operation_id)
);

COMMENT ON TABLE rcs_core.manual_takeovers IS
    'D23/D24：人工接管工单（N04 创建—现场确认—恢复运行三段式），由控制台写路由创建';
COMMENT ON COLUMN rcs_core.manual_takeovers.kind IS
    '工单种类：FORCED（强制接管）/ ASSIST（常规协助）/ CARGO_DROP（载货取消自动开单）';
COMMENT ON COLUMN rcs_core.manual_takeovers.forced IS
    '强制形态标记：仅 kind=FORCED 为真，创建时必须双人确认';
COMMENT ON COLUMN rcs_core.manual_takeovers.state IS
    'PENDING（待现场确认）/ ACKNOWLEDGED（现场已确认）/ SETTLED（恢复运行已收尾）/ CANCELED';

-- 同一任务同时只允许一张未收尾工单：重复开单以 TAKEOVER_ALREADY_OPEN 拒绝，
-- 避免两个操作者各自持一张工单造成“谁确认都算”。
CREATE UNIQUE INDEX IF NOT EXISTS manual_takeovers_open_task_uq
    ON rcs_core.manual_takeovers (site_id, task_id)
    WHERE state IN ('PENDING', 'ACKNOWLEDGED');

CREATE INDEX IF NOT EXISTS manual_takeovers_state_idx
    ON rcs_core.manual_takeovers (site_id, state, created_at);
