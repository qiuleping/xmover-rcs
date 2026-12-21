-- core 域 0025：任务终态与物理占用解耦（R03 未知/实占随任务终态释放修复，Q1）。
--
-- 预约行新增保护原因、保护起始时间与释放证据，使“没有离开证据就不释放”可查、
-- 可告警、可对账；UNKNOWN 占用继续计入容量水位。
--
-- 发布与回滚（先迁移、再换二进制）：
--   * 只新增可空列，不做任何数据回填：存量 OCCUPIED/UNKNOWN 行的保护原因保持
--     NULL 表示“来源未知”，避免用 now() 伪造保护起始时间（时间只由写入方按真实
--     观测时刻填写）。
--   * 新增部分索引只服务“按任务结算活跃预约”的查询，不改变容量水位语义。
--   * 旧版本二进制按旧语义工作（终态即释放）。
--   * 回滚：DROP INDEX resource_reservations_active_task_idx; 再 DROP COLUMN
--     protection_reason/protected_since/released_by_evidence（均为可空新列，
--     旧二进制不读写，回退无数据损失）。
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

-- 结算查询：按站点+任务取出该任务仍占用的预约（部分索引，避免全表扫描）。
-- 在迁移事务内建索引会短暂持有 SHARE 锁；表行数小，风险低于 CONCURRENTLY 的
-- 非事务可回滚性问题。
CREATE INDEX IF NOT EXISTS resource_reservations_active_task_idx
    ON rcs_core.resource_reservations (site_id, task_id)
    WHERE state IN ('RESERVED', 'ENTER_GRANTED', 'OCCUPIED', 'UNKNOWN');
