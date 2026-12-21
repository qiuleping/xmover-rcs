-- core 域 0030：运营态势只读查询索引（D22，V1.1「运营只读版」）。
--
-- 目标：支撑任务列表（10 万任务）、任务详情聚合以及车辆、设施、资源账本与等待图
-- 的只读分页。P95 仅作设计参考值，本版不作为 A23 验收证据。只新增索引，不改表
-- 结构、不改既有列语义、不写业务数据；旧版本二进制不受影响。
--
-- 编号说明：0023–0026 已由 Q0 契约扩展计划（rarch 23 §4）预留；0027–0029 已由
-- 其他在途改动预留（几何、位姿版本、entered_at，其中 0029 为 D-C 的
-- dependency_type_fix），因此本迁移顺延取 0030。
--
-- 查询形态与索引对应关系（均为站点内键集分页）：
--   * GET /console/tasks：ORDER BY created_at DESC, task_id DESC → 0030-1/0030-2；
--     按车辆筛选走 0030-3（受理固化的请求车辆表达式）与 0030-4（WMS 投影车辆），
--     分配车辆子查询走 0030-5。
--   * GET /console/tasks/{id}：按 task_id 主键 + handovers(task_id) 既有索引。
--   * GET /console/devices：vehicles 站点内按 vehicle_id 排序（主键）+ 0030-6；
--     离线告警扫描 0030-7（/console/alarms 属 V1.2，索引先行不影响只读）。
--   * GET /console/facilities：设施未决动作按目标资源回看 24h → 0030-8。
--   * GET /console/resources：resource_authorizations 主键已覆盖
--     (site_id, physical_resource_id) 排序；有效预约 → 0030-9。
--   * GET /console/waiting-graph：ORDER BY created_at DESC, edge_id DESC → 0030-10。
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
CREATE INDEX IF NOT EXISTS tasks_site_state_created_idx
    ON rcs_core.tasks (site_id, state, created_at DESC, task_id DESC);

-- 0030-3 按受理固化的请求车辆筛选（program 为 jsonb，表达式索引）。
CREATE INDEX IF NOT EXISTS tasks_requested_vehicle_idx
    ON rcs_core.tasks (site_id, (program->>'requestedVehicleId'));

-- 0030-4 按 WMS 投影车辆筛选。
CREATE INDEX IF NOT EXISTS tasks_wms_vehicle_idx
    ON rcs_core.tasks (site_id, wms_vehicle_id, created_at DESC)
    WHERE wms_vehicle_id IS NOT NULL;

-- 0030-5 由当前分配车辆反查任务（列表展示与车辆筛选的 OR 分支）。
CREATE INDEX IF NOT EXISTS vehicles_assigned_task_idx
    ON rcs_core.vehicles (site_id, assigned_task_id)
    WHERE assigned_task_id IS NOT NULL;

-- 0030-6 车辆清单按调度域筛选。
CREATE INDEX IF NOT EXISTS vehicles_domain_idx
    ON rcs_core.vehicles (site_id, current_domain_id, vehicle_id);

-- 0030-7 设备离线告警与车辆在线状态扫描（按站点 + 快照更新时间）。
CREATE INDEX IF NOT EXISTS device_states_site_updated_idx
    ON rcs_core.device_states (site_id, updated_at);

-- 0030-8 设施未决动作：按站点 + 目标资源 + 提交时间倒序。
CREATE INDEX IF NOT EXISTS command_intents_site_resource_idx
    ON rcs_core.command_intents (site_id, target_resource_id, committed_at DESC);

-- 0030-9 资源账本的有效预约（未释放行）按资源 + 窗口查询。
CREATE INDEX IF NOT EXISTS resource_reservations_site_active_idx
    ON rcs_core.resource_reservations (site_id, physical_resource_id, window_end DESC)
    WHERE released_at IS NULL;

-- 0030-10 等待图按站点 + 创建时间倒序键集分页。
CREATE INDEX IF NOT EXISTS wait_edges_site_created_idx
    ON rcs_core.wait_edges (site_id, created_at DESC, edge_id DESC);
