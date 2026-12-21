-- core 域 0025：任务终态与物理占用解耦（R03 未知/实占随任务终态释放修复，Q1）。
--
-- 预约行新增保护原因、保护起始时间与释放证据，使“没有离开证据就不释放”可查、
-- 可告警、可对账；UNKNOWN 占用继续计入容量水位。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * 只新增可空列，不做任何数据回填：存量 OCCUPIED/UNKNOWN 行的 protection_reason
--     保持 NULL 表示“来源未知”，避免用 now() 伪造保护起始时间（时间只由写入方按
--     真实判定时刻填写）。
--   * 结算热路径按 (site_id, task_id) 取活跃预约并 FOR UPDATE：既有索引
--     （physical_resource_id,state,window_end）/（domain_id,state）服务不了该查询，
--     终态结算会退化成全表扫描并锁住无关行，因此在本迁移内补一个部分索引。
--     迁移容器单事务执行，不能用 CREATE INDEX CONCURRENTLY；表行数受在途任务数
--     约束，建索引只短暂持有 SHARE 锁，风险低于非事务不可回滚。
--   * 旧版本二进制按旧语义工作（终态即释放），并忽略新索引。
--   * 回滚：DROP INDEX resource_reservations_site_task_active_idx；再 DROP COLUMN
--     protection_reason/protected_since/released_by_evidence（均为可空新列，回退无
--     数据损失）。
ALTER TABLE rcs_core.resource_reservations
    ADD COLUMN IF NOT EXISTS protection_reason text,
    ADD COLUMN IF NOT EXISTS protected_since timestamptz,
    ADD COLUMN IF NOT EXISTS released_by_evidence text;

COMMENT ON COLUMN rcs_core.resource_reservations.protection_reason IS
    'R03：占用保持保护的原因（DEPARTURE_UNPROVEN / OCCUPANCY_UNKNOWN / OBSERVATION_STALE 等）；NULL=来源未知';
COMMENT ON COLUMN rcs_core.resource_reservations.protected_since IS
    'R03：进入保护的时间（由写入方按真实判定时刻填写，不做历史回填）';
COMMENT ON COLUMN rcs_core.resource_reservations.released_by_evidence IS
    'R03：允许释放的离开证据摘要（position-departed / occupancy=clear / never-entered）';

-- 终态结算查询专用部分索引：只覆盖仍在占用态的预约（活跃行少，索引小）。
CREATE INDEX IF NOT EXISTS resource_reservations_site_task_active_idx
    ON rcs_core.resource_reservations (site_id, task_id)
    WHERE state IN ('RESERVED', 'ENTER_GRANTED', 'OCCUPIED', 'UNKNOWN');
