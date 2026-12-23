-- core 域 0035：两张接管表收敛——`cargo_drop_takeovers`（0033）并入
-- `manual_takeovers`（0034），按 `takeover_id` 合并，不再并行两套语义。
--
-- 上位口径：0033 文件头第 4 条（“N04 正式接管表落地时按 takeover_id 迁移，
-- 不并行两套语义”）、0034 文件头（“存量行在 N04 稳定后按 takeover_id 迁入本表”）、
-- 04机器人与设施接入.md §4.1（`kind=CARGO_DROP` 只由载货取消链路自动开单）。
--
-- 现状与独有语义（合并前逐项比对结论）：
--   * 字段：0033 独有的只有 `stop_point_id`（站点冻结的合法停靠点）；`cargo_id`/
--     `position_node`/`state`/`reason`/`created_at`/`updated_at` 在 0034 同名同型存在；
--     0033 没有 `kind`/`forced`/`created_by`/`operation_id`/确认人列。
--   * 唯一键：0033 是 `UNIQUE (site_id, task_id)`（同一任务**永久**只开一张待落货单，
--     重复取消/重启重放幂等）；0034 是**仅未收尾**的 `(site_id, task_id)` 部分唯一索引
--     （同一任务同时只有一张未收尾工单），没有“永久唯一”约束。
--   * 状态机：两表枚举逐字一致（PENDING/ACKNOWLEDGED/SETTLED/CANCELED），0033 行实际
--     只会停在 PENDING（没有确认/收尾写路径）。
--   * 发起人：0033 无发起人列，行由取消收尾事务自动创建（系统身份）。
--
-- 本迁移只做「结构 + 回填」，不删除旧表（三步上线，见下）：
--   1. 字段：`manual_takeovers` 增补 `stop_point_id`，并约束它只能出现在
--      `kind='CARGO_DROP'` 行（其余形态无可停靠点语义）。
--   2. 唯一键：把“未收尾唯一”按形态拆开，**保持合并前的可观察行为不变**——
--      * `manual_takeovers_open_manual_task_uq`：控制台两类（FORCED/ASSIST）同一任务
--        同时只有一张未收尾工单（原 0034 索引的等价收敛）；
--      * `manual_takeovers_cargo_drop_task_uq`：CARGO_DROP 同一任务**不分状态**只有
--        一张（原 0033 `UNIQUE (site_id, task_id)` 的等价收敛，含重放开单幂等）。
--      两表并存期本来就不互斥（一张 ASSIST 与一张 PENDING 待落货可以同任务并存），
--      合并后仍不互斥，避免本次收敛顺带改变开单判定；“一任务一未收尾工单”跨形态收紧
--      属产品决策，另立变更，不在本迁移内做。
--   3. 回填：把 0033 存量行按 `takeover_id` 原值迁入，`kind='CARGO_DROP'`、
--      `forced=false`、`created_by='core:cargo-cancel'`（系统身份，非人名）、
--      `operation_id='cargo-drop:<task_id>'`（与写入路径同源，重复执行不重复落行）。
--      迁移可重复执行：加列/加约束/建索引均幂等，回填按 `takeover_id` 去重。
--   4. 冻结旧表：`cargo_drop_takeovers` 改为只读兼容表，0035 起写入路径只写本表；
--      旧表仅在 0036 删除前供旧二进制与历史 SQL 查询使用，不再产生新行。
--
-- 三步上线（先迁移、再换二进制）：
--   * 第一步（本迁移）：加列/改索引/回填；旧表只读，读取侧并集兼容（旧二进制在滚动
--     升级窗口写下的行仍能被新二进制读到）。
--   * 第二步（随本二进制）：载货取消自动开单改写 `manual_takeovers`。
--   * 第三步（0036，另行提交）：确认旧表零写入后 `DROP TABLE rcs_core.cargo_drop_takeovers`，
--     并移除读取侧并集分支。
--
-- 低锁：`ADD COLUMN` 可空无默认、约束与部分索引都只对新行生效，回填按
-- `takeover_id` 去重且行数等于旧表全量（单站点量级为百行），不重写 `tasks`/`manual_takeovers`。
--
-- 回滚（先回二进制，再执行；顺序不可颠倒）：
--   -- 1) 把 0035 之后新开的待落货工单导回旧表（旧二进制按旧表读写）：
--   INSERT INTO rcs_core.cargo_drop_takeovers
--     (takeover_id, site_id, task_id, cargo_id, position_node, stop_point_id, state, reason,
--      created_at, updated_at)
--   SELECT takeover_id, site_id, task_id, cargo_id, position_node, stop_point_id, state, reason,
--          created_at, updated_at
--     FROM rcs_core.manual_takeovers
--    WHERE kind = 'CARGO_DROP' AND created_by = 'core:cargo-cancel'
--   ON CONFLICT DO NOTHING;
--   -- 2) 删除回填行（旧表已有同 takeover_id 的原始行，数据不丢）：
--   DELETE FROM rcs_core.manual_takeovers
--    WHERE kind = 'CARGO_DROP' AND created_by = 'core:cargo-cancel';
--   -- 3) 还原索引与列：
--   DROP INDEX rcs_core.manual_takeovers_cargo_drop_task_uq;
--   DROP INDEX rcs_core.manual_takeovers_open_manual_task_uq;
--   CREATE UNIQUE INDEX manual_takeovers_open_task_uq
--       ON rcs_core.manual_takeovers (site_id, task_id)
--       WHERE state IN ('PENDING', 'ACKNOWLEDGED');
--   ALTER TABLE rcs_core.manual_takeovers
--       DROP CONSTRAINT manual_takeovers_stop_point_chk,
--       DROP COLUMN stop_point_id;
--   -- 4) 清理迁移记录，允许重新应用本迁移：
--   DELETE FROM rcs_meta.schema_migrations
--    WHERE domain = 'core' AND name = '0035_merge_cargo_drop_takeovers.sql';
--   回滚会丢失 0035 之后新开且未导回旧表的待落货工单，执行前须确认无
--   PENDING/ACKNOWLEDGED 的 CARGO_DROP 工单。

-- ---------- 1. 待落货停靠点（0033 独有语义） ----------

ALTER TABLE rcs_core.manual_takeovers
    ADD COLUMN IF NOT EXISTS stop_point_id text;

COMMENT ON COLUMN rcs_core.manual_takeovers.stop_point_id IS
    'D23：待落货工单的合法停靠点（仅 kind=CARGO_DROP），来自取消时站点冻结的停靠点';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'manual_takeovers_stop_point_chk'
                      AND conrelid = 'rcs_core.manual_takeovers'::regclass) THEN
        ALTER TABLE rcs_core.manual_takeovers
            ADD CONSTRAINT manual_takeovers_stop_point_chk
            CHECK (stop_point_id IS NULL OR kind = 'CARGO_DROP');
    END IF;
END $$;

-- ---------- 2. 唯一键按形态收敛（保持合并前行为） ----------

-- 原索引覆盖全部形态；CARGO_DROP 的“永久唯一”另立索引，两类互不干扰。
DROP INDEX IF EXISTS rcs_core.manual_takeovers_open_task_uq;

CREATE UNIQUE INDEX IF NOT EXISTS manual_takeovers_open_manual_task_uq
    ON rcs_core.manual_takeovers (site_id, task_id)
    WHERE state IN ('PENDING', 'ACKNOWLEDGED') AND kind IN ('FORCED', 'ASSIST');

COMMENT ON INDEX rcs_core.manual_takeovers_open_manual_task_uq IS
    'D23/D24：同一任务同时只有一张未收尾的控制台工单（FORCED/ASSIST），重复开单以 TAKEOVER_ALREADY_OPEN 拒绝';

CREATE UNIQUE INDEX IF NOT EXISTS manual_takeovers_cargo_drop_task_uq
    ON rcs_core.manual_takeovers (site_id, task_id)
    WHERE kind = 'CARGO_DROP';

COMMENT ON INDEX rcs_core.manual_takeovers_cargo_drop_task_uq IS
    'D23：同一任务只开一张待落货工单（不分状态），重复取消/重启重放幂等（承接 0033 的 UNIQUE(site_id, task_id)）';

-- ---------- 3. 存量回填（按 takeover_id 合并，可重复执行） ----------

INSERT INTO rcs_core.manual_takeovers
    (takeover_id, site_id, task_id, kind, forced, state, reason,
     cargo_id, position_node, stop_point_id, created_by, operation_id,
     created_at, updated_at)
SELECT c.takeover_id, c.site_id, c.task_id, 'CARGO_DROP', false, c.state, c.reason,
       c.cargo_id, c.position_node, c.stop_point_id, 'core:cargo-cancel',
       'cargo-drop:' || c.task_id, c.created_at, c.updated_at
  FROM rcs_core.cargo_drop_takeovers c
 WHERE NOT EXISTS (SELECT 1 FROM rcs_core.manual_takeovers m
                    WHERE m.takeover_id = c.takeover_id)
ON CONFLICT DO NOTHING;

-- ---------- 4. 旧表冻结为只读兼容表（0036 删除） ----------

COMMENT ON TABLE rcs_core.cargo_drop_takeovers IS
    'D23（已冻结只读）：0035 起待落货工单并入 manual_takeovers(kind=CARGO_DROP)，本表仅保留历史行供旧二进制与历史查询，0036 删除';
