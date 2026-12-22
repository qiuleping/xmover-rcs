-- 0032（设计草案，未应用）：等待图类型化持有者维度 + 货物持有保护标记。
--
-- 目的：
--   1. wait_edges 现有 waiter/blocker 只有 task/vehicle 两维，无法表达由
--      cargoTransferId 持货、无 task、无车的阻塞者（25 §8-6、P-45）。
--   2. resource_reservations 增加 cargo_transfer_id + hold_state，使“平台持货”
--      成为可识别的保护态，超窗撤销与死锁处置都必须绕开它（25 §5.1-2、P-34）。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * 只新增带默认值/可空的列，不改既有列与既有行语义；PostgreSQL 11+ 带默认值
--     加列只改元数据，不重写表。
--   * 存量等待边全部是 TASK 维度：回填 *_ref_id = *_task_id，kind 取默认 TASK。
--   * 旧二进制不读写新列；新二进制在开关 off 时也不读写（见设计 01 §8）。
--   * 回滚：
--       DROP INDEX wait_edges_waiter_ref_idx, wait_edges_blocker_ref_idx,
--                  resource_reservations_cargo_hold_idx;
--       ALTER TABLE rcs_core.wait_edges DROP CONSTRAINT ...;
--       ALTER TABLE rcs_core.wait_edges DROP COLUMN waiter_custodian_task_id,
--         blocker_custodian_task_id, blocker_ref_id, blocker_kind,
--         waiter_ref_id, waiter_kind;
--       ALTER TABLE rcs_core.resource_reservations DROP CONSTRAINT ...;
--       ALTER TABLE rcs_core.resource_reservations DROP COLUMN hold_state,
--         cargo_transfer_id;
--
-- 编号说明：当前 core 最新迁移为 0031，本文件锁 0032（开工前由架构确认）。
-- 本文件位于设计目录，不参与 scripts/migrate.sh；实施时复制到
-- rcs-runtime/migrations/core/0032_wait_edges_holder_dimension.sql。

-- ---------- 等待图：类型化持有者维度 ----------

ALTER TABLE rcs_core.wait_edges
    ADD COLUMN IF NOT EXISTS waiter_kind text NOT NULL DEFAULT 'TASK',
    ADD COLUMN IF NOT EXISTS waiter_ref_id text,
    ADD COLUMN IF NOT EXISTS blocker_kind text NOT NULL DEFAULT 'TASK',
    ADD COLUMN IF NOT EXISTS blocker_ref_id text,
    ADD COLUMN IF NOT EXISTS waiter_custodian_task_id text,
    ADD COLUMN IF NOT EXISTS blocker_custodian_task_id text;

COMMENT ON COLUMN rcs_core.wait_edges.waiter_kind IS
    '等待方节点类型：TASK / CARGO_TRANSFER（P-45 持货可见）';
COMMENT ON COLUMN rcs_core.wait_edges.waiter_ref_id IS
    '等待方身份：kind=TASK 为 taskId，kind=CARGO_TRANSFER 为 cargoTransferId';
COMMENT ON COLUMN rcs_core.wait_edges.blocker_kind IS
    '阻塞方节点类型：TASK / CARGO_TRANSFER';
COMMENT ON COLUMN rcs_core.wait_edges.blocker_ref_id IS
    '阻塞方身份：kind=TASK 为 taskId，kind=CARGO_TRANSFER 为 cargoTransferId';
COMMENT ON COLUMN rcs_core.wait_edges.waiter_custodian_task_id IS
    'CT 等待时的当前推进方任务（映射域与预约用，可空）';
COMMENT ON COLUMN rcs_core.wait_edges.blocker_custodian_task_id IS
    'CT 持货时的当前推进方任务（映射域与预约用，可空）';

-- 一次性回填：存量行全部为 TASK 维度，保证新图构建不丢历史边。
UPDATE rcs_core.wait_edges
   SET waiter_ref_id = waiter_task_id
 WHERE waiter_ref_id IS NULL
   AND waiter_task_id IS NOT NULL;

UPDATE rcs_core.wait_edges
   SET blocker_ref_id = blocker_task_id
 WHERE blocker_ref_id IS NULL
   AND blocker_task_id IS NOT NULL;

ALTER TABLE rcs_core.wait_edges
    ADD CONSTRAINT wait_edges_waiter_kind_chk
        CHECK (waiter_kind IN ('TASK', 'CARGO_TRANSFER')),
    ADD CONSTRAINT wait_edges_blocker_kind_chk
        CHECK (blocker_kind IN ('TASK', 'CARGO_TRANSFER')),
    -- 兼容历史行：TASK 维度必须有 task 或 ref；CT 维度必须有 ref。
    ADD CONSTRAINT wait_edges_waiter_ref_chk
        CHECK (waiter_ref_id IS NOT NULL OR waiter_task_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS wait_edges_waiter_ref_idx
    ON rcs_core.wait_edges (site_id, waiter_kind, waiter_ref_id);
CREATE INDEX IF NOT EXISTS wait_edges_blocker_ref_idx
    ON rcs_core.wait_edges (site_id, blocker_kind, blocker_ref_id);

-- ---------- 预约：货物持有保护标记 ----------

ALTER TABLE rcs_core.resource_reservations
    ADD COLUMN IF NOT EXISTS cargo_transfer_id text,
    ADD COLUMN IF NOT EXISTS hold_state text NOT NULL DEFAULT '';

COMMENT ON COLUMN rcs_core.resource_reservations.cargo_transfer_id IS
    '持货运输单 ID；普通任务预约为空（无车持有维度）';
COMMENT ON COLUMN rcs_core.resource_reservations.hold_state IS
    '保护标记：CARGO_HELD = 货物在位，禁止超窗撤销与死锁撤销，释放须先清标记';

ALTER TABLE rcs_core.resource_reservations
    ADD CONSTRAINT resource_reservations_hold_state_chk
        CHECK (hold_state IN ('', 'CARGO_HELD')),
    -- 纵深防御：持货不得直接置 RELEASED，释放必须同一事务先清 hold_state。
    ADD CONSTRAINT resource_reservations_cargo_held_chk
        CHECK (hold_state <> 'CARGO_HELD'
               OR (cargo_transfer_id IS NOT NULL AND state <> 'RELEASED'));

CREATE INDEX IF NOT EXISTS resource_reservations_cargo_hold_idx
    ON rcs_core.resource_reservations (site_id, cargo_transfer_id)
    WHERE cargo_transfer_id IS NOT NULL;
