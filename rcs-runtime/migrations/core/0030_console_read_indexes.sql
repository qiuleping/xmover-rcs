-- core 域 0030：运营态势只读查询索引（D22，V1.1「运营只读版」）。
--
-- 目标：支撑任务列表（10 万任务）、任务详情聚合以及车辆、设施、资源账本与等待图
-- 的只读分页，避免整表扫描。P95 仅作设计参考值，本版不作为 A23 验收证据。
-- 只新增/调整索引，不改表结构、不改既有列语义、不写业务数据；旧版本二进制不受影响。
--
-- 编号说明：0023–0026 已由 Q0 契约扩展计划（rarch 23 §4）预留；0027–0029 已由
-- 其他在途改动预留（几何、位姿版本、entered_at，其中 0029 为 D-C 的
-- dependency_type_fix），因此本迁移顺延取 0030。
--
-- 查询形态与索引对应关系（均为站点内键集分页）：
--   * GET /console/tasks 默认/时间窗：ORDER BY created_at DESC, task_id DESC → 0030-1。
--   * GET /console/tasks 状态筛选：state 等值 + 同一排序 → 0030-2。
--   * GET /console/tasks 车辆筛选（三来源各自独立子查询后 UNION，谓词不再包 COALESCE）：
--     请求车辆 program->>'requestedVehicleId' → 0030-3；
--     WMS 投影车辆 wms_vehicle_id → 0030-4；
--     当前分配车辆按 vehicle_id 取 assigned_task_id（vehicles 主键）；
--     列表展示用的分配车辆 LATERAL 走 0030-5（覆盖列，index-only）。
--   * GET /console/tasks 关键字 q：任务号/外部任务号前缀各自走 text_pattern_ops
--     B-tree（0030-13/0030-14）；默认 text_ops 下 `starts_with`（`^@`）不命中，
--     不要依赖 tasks_pkey 做前缀范围扫描。
--   * GET /console/tasks/{id}：按 task_id 主键 + handovers(task_id) 既有索引；
--     最近步骤的 LATERAL 只在已分页的 ≤ pageSize+1 行上执行。
--   * GET /console/devices：vehicles 主键排序 + 0030-6（域筛选）。
--   * GET /console/facilities：设施未决动作按目标资源回看 24h → 0030-7；
--     清单的 24h 设施动作 UNION 分支按站点+提交时间收口 → 0030-8。
--   * GET /console/resources：resource_authorizations 主键已覆盖
--     (site_id, physical_resource_id) 排序；有效预约按资源 + 窗口起始 → 0030-9。
--   * GET /console/waiting-graph：分页 ORDER BY created_at DESC, edge_id DESC → 0030-10；
--     双向等待 2 环探测 → 0030-11。
--   * 在途对账 command_intents 按站点 + 结果态计数 → 0030-12。
--
-- 写放大控制：
--   * 不再为 device_states 建 (site_id, updated_at)：该表每次快照上报都会写，
--     而 V1.1 的在线判定按主键逐车读快照、告警整体属 V1.2，索引收益低于写代价；
--     V1.2 告警实体落地时再随该迁移补。
--   * tasks 的 6 个索引（0030-1/2/3/4/13/14）分别对应默认排序、状态筛选、
--     请求车辆、WMS 车辆、任务号前缀、外部任务号前缀，均有明确查询形态，
--     不做无差别堆叠。
--   * 重叠说明：0030-2 tasks_site_state_created_idx 与 0003 既有
--     tasks_site_state_idx (site_id, state, updated_at) 在 (site_id, state)
--     前缀上重叠；前者按 created_at DESC, task_id DESC 支撑键集分页，暂时保留，
--     V1.2 随 state 查询形态统一后合并裁剪（本迁移不删既有索引）。
--
-- 发布与回滚：
--   * 发布顺序：先执行本迁移，再升级 rcs-api/rcs-core 二进制；索引创建期间只读查询
--     变慢但不阻断写入（非 CONCURRENTLY，迁移在单事务内执行；生产大表可在维护窗口
--     手工改为 CREATE INDEX CONCURRENTLY 后跳过本文件对应行）。
--   * 回滚：先回滚二进制，再按编号逆序 DROP INDEX；最后删除
--     rcs_meta.schema_migrations 中 domain='core' 且
--     name='0030_console_read_indexes.sql' 的记录，否则重新迁移会跳过。

-- 0030-1 任务列表主排序（站点内按创建时间倒序、任务号倒序键集分页）。
CREATE INDEX IF NOT EXISTS tasks_site_created_idx
    ON rcs_core.tasks (site_id, created_at DESC, task_id DESC);

-- 0030-2 状态筛选 + 主排序（覆盖等值状态与时间窗组合）。
-- 与 0003 的 tasks_site_state_idx (site_id, state, updated_at) 在 (site_id, state)
-- 前缀上重叠；本索引额外支撑 created_at DESC, task_id DESC 键集分页，暂保留，
-- V1.2 合并裁剪。
CREATE INDEX IF NOT EXISTS tasks_site_state_created_idx
    ON rcs_core.tasks (site_id, state, created_at DESC, task_id DESC);

-- 0030-3 按受理固化的请求车辆筛选（program 为 jsonb，表达式索引）。
CREATE INDEX IF NOT EXISTS tasks_requested_vehicle_idx
    ON rcs_core.tasks (site_id, (program->>'requestedVehicleId'));

-- 0030-4 按 WMS 投影车辆筛选（等值谓词隐含 NOT NULL，部分索引可命中）。
CREATE INDEX IF NOT EXISTS tasks_wms_vehicle_idx
    ON rcs_core.tasks (site_id, wms_vehicle_id)
    WHERE wms_vehicle_id IS NOT NULL;

-- 0030-5 列表展示的分配车辆补齐：按 (站点, 任务) 反查并按 vehicle_id 排序，
-- 覆盖列避免回表；筛选侧按 vehicle_id 走主键。
CREATE INDEX IF NOT EXISTS vehicles_assigned_task_idx
    ON rcs_core.vehicles (site_id, assigned_task_id, vehicle_id)
    WHERE assigned_task_id IS NOT NULL;

-- 0030-6 车辆清单按调度域筛选并按 vehicle_id 排序。
CREATE INDEX IF NOT EXISTS vehicles_domain_idx
    ON rcs_core.vehicles (site_id, current_domain_id, vehicle_id);

-- 0030-7 设施未决动作：按站点 + 目标资源 + 提交时间倒序回看 24h。
CREATE INDEX IF NOT EXISTS command_intents_site_resource_idx
    ON rcs_core.command_intents (site_id, target_resource_id, committed_at DESC);

-- 0030-8 设施清单的 24h 设施动作 UNION 分支：站点 + 提交时间倒序收口，
-- 避免按站点全表扫描 command_intents。
CREATE INDEX IF NOT EXISTS command_intents_site_committed_idx
    ON rcs_core.command_intents (site_id, committed_at DESC);

-- 0030-9 资源账本有效预约：按资源回查未释放预约并按窗口起始排序
-- （查询谓词为 released_at IS NULL + window_end 过滤，排序键是 window_start）。
CREATE INDEX IF NOT EXISTS resource_reservations_site_active_idx
    ON rcs_core.resource_reservations (site_id, physical_resource_id, window_start)
    WHERE released_at IS NULL;

-- 0030-10 等待图分页：站点 + 创建时间倒序、边号倒序键集。
CREATE INDEX IF NOT EXISTS wait_edges_site_created_idx
    ON rcs_core.wait_edges (site_id, created_at DESC, edge_id DESC);

-- 0030-11 等待图双向 2 环探测：按 (等待方, 阻塞方) 反查，避免每条边一次全表扫描。
CREATE INDEX IF NOT EXISTS wait_edges_reverse_idx
    ON rcs_core.wait_edges (site_id, waiter_task_id, blocker_task_id);

-- 0030-12 在途对账：按站点 + 结果态（含 NULL）统计未决命令。
-- 代价：result_state 在命令下发/回写时频繁更新，作为索引列会让这些 UPDATE 失去
-- HOT 机会（索引项必须同步维护）；收益集中在按结果态统计未决命令，若上线后写入
-- 压力明显，可改为部分索引（只索引未决态）或随 V1.2 调整。
CREATE INDEX IF NOT EXISTS command_intents_site_result_idx
    ON rcs_core.command_intents (site_id, result_state);

-- 0030-13 任务号前缀检索：starts_with（`^@`）在默认 text_ops 下不走 B-tree，
-- 必须显式 text_pattern_ops；否则 10 万任务会退化为 Seq Scan。
CREATE INDEX IF NOT EXISTS tasks_site_task_prefix_idx
    ON rcs_core.tasks (site_id, task_id text_pattern_ops);

-- 0030-14 外部任务号前缀检索（同上，text_pattern_ops）。
CREATE INDEX IF NOT EXISTS tasks_site_external_prefix_idx
    ON rcs_core.tasks (site_id, external_task_id text_pattern_ops);
