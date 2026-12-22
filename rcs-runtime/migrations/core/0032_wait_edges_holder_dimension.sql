-- core 域 0032：等待图类型化持有者维度 + 货物持有保护标记（V1.2 第一步，P-44/P-45）。
--
-- 目的（25 §8-6/§8-7、P-45 ①②③④）：
--   1. wait_edges 现有 waiter/blocker 只有 task/vehicle 两维，无法表达“由
--      cargoTransferId 持货、无 task、无车”的阻塞者。本迁移在同一张表增加
--      类型化持有者维度（*_kind + *_ref_id + 两侧 custodian_task_id），旧
--      task/vehicle 列保留为 TASK 维度的兼容投影，不改列、不改语义。
--   2. resource_reservations 增加 cargo_transfer_id + hold_state，使“平台持货”
--      成为可识别的保护态：超窗撤销、死锁撤销与释放后清理都必须绕开它。
--      **不新增预约状态值**：state 枚举被 reservationActive、strongestState、
--      ActiveResourceCapacity、续段复用、cleanupAuthAfterRelease 五处按值硬编码，
--      新增状态会同时改变这五处判定；hold_state 只影响“是否可撤/是否持续计容量”。
--
-- 编号说明：core 域当前最新迁移为 0031（0029 历史上被 D-C dependency_type_fix 占用后
-- 未落地），本文件顺延取 0032，与《01 等待图扩展设计》§3 及 DDL 草案一致。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * 只新增带默认值/可空的列，不改既有列与既有行语义；PostgreSQL 11+ 带默认值
--     加列只改元数据，不重写表。迁移由执行器单事务执行，本文件不写 BEGIN/COMMIT。
--   * 存量等待边全部是 TASK 维度：回填 *_ref_id = *_task_id，kind 取默认 TASK。
--     blocker_task_id 允许为空（容量拒绝时可能拿不到持有者任务），因此只对 waiter
--     侧加“ref 或 task 至少一个非空”的约束，blocker 侧不加，避免拒绝历史行。
--   * 旧版本二进制不读写新列；本步（仅 0032 + 撤销/清理谓词）不改变任何读写路径，
--     TASK 维度新行的 *_ref_id 仍由后续“等待边写入链路”步骤补齐，读侧按
--     COALESCE(ref_id, task_id) 兼容（见 01 §5.1）。
--   * 回滚（先回二进制，再执行）：
--       DROP INDEX rcs_core.wait_edges_waiter_ref_idx,
--                  rcs_core.wait_edges_blocker_ref_idx,
--                  rcs_core.resource_reservations_cargo_hold_idx;
--       ALTER TABLE rcs_core.wait_edges
--         DROP CONSTRAINT wait_edges_waiter_kind_chk,
--         DROP CONSTRAINT wait_edges_blocker_kind_chk,
--         DROP CONSTRAINT wait_edges_waiter_ref_chk;
--       ALTER TABLE rcs_core.wait_edges
--         DROP COLUMN waiter_custodian_task_id, DROP COLUMN blocker_custodian_task_id,
--         DROP COLUMN blocker_ref_id, DROP COLUMN blocker_kind,
--         DROP COLUMN waiter_ref_id, DROP COLUMN waiter_kind;
--       ALTER TABLE rcs_core.resource_reservations
--         DROP CONSTRAINT resource_reservations_hold_state_chk,
--         DROP CONSTRAINT resource_reservations_cargo_held_chk;
--       ALTER TABLE rcs_core.resource_reservations
--         DROP COLUMN hold_state, DROP COLUMN cargo_transfer_id;
--     新增列全部可空或带默认值，回退不丢既有列数据；hold_state/cargo_transfer_id
--     承载的持货信息在回退后丢失，需确认无持货预约后再回滚。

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

-- 一次性回填：存量行全部为 TASK 维度，保证异构图构建不丢历史边。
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
    -- 兼容历史行：等待方必须有 task 或 ref 身份（blocker 允许为空：无持有者）。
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
