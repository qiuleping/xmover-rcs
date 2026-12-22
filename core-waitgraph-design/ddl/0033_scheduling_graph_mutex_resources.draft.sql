-- 0033（设计草案，未应用）：边级容量互斥共享资源绑定。
--
-- 目的：
--   冲突组只表达 OCCUPIED/UNKNOWN 保护，不挡 RESERVED。cargoLift 平台与 lift
--   站台/井道是两块 resourceId 时，两侧可同时 RESERVED，共享物理空间被放行两次。
--   本迁移给调度图边增加“通过本段必须同时预约的共享容量资源”列表；共享资源本身
--   仍是 resource_authorizations 的一行（容量唯一账本），不引入组容量表。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * 只新增带非空默认值的数组列，不改既有列与既有行语义；默认空数组表示
--     无额外容量互斥，行为与 V1.1 完全一致。
--   * 旧二进制不读该列；新二进制在 RCS_CAPACITY_MUTEX_MODE=off 时也不加载。
--   * 回滚：DROP INDEX scheduling_graph_mutex_resources_idx;
--           ALTER TABLE rcs_core.scheduling_graph DROP COLUMN mutex_resource_ids;
--
-- 编号说明：当前 core 最新迁移为 0031，本文件锁 0033（开工前由架构确认）。
-- 本文件位于设计目录，不参与 scripts/migrate.sh；实施时复制到
-- rcs-runtime/migrations/core/0033_scheduling_graph_mutex_resources.sql。

ALTER TABLE rcs_core.scheduling_graph
    ADD COLUMN IF NOT EXISTS mutex_resource_ids text[] NOT NULL DEFAULT '{}';

COMMENT ON COLUMN rcs_core.scheduling_graph.mutex_resource_ids IS
    '本段通过时必须同时预约的共享容量资源（同一物理空间唯一 resourceId，容量取 resource_authorizations）；空数组=无额外容量互斥';

-- 查询/清理按“哪些边绑定了某共享资源”反查；数组基数很小，GIN 足够。
CREATE INDEX IF NOT EXISTS scheduling_graph_mutex_resources_idx
    ON rcs_core.scheduling_graph USING GIN (mutex_resource_ids);

-- 校验建议（由 internal/maps/validate.go 在发布前执行，不放进迁移）：
--   1. 每个 mutex resource 必须已在本次发布文档/资源集中声明，容量 >= 1；
--   2. 不得把普通路段/路口资源绑定为 mutex resource；
--   3. 允许同一共享资源被多条边（不同设备侧）引用，这正是共享容量语义。
