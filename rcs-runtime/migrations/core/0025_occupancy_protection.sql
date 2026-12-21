-- core 域 0025：任务终态与物理占用解耦（R03 未知/实占随任务终态释放修复，Q1）。
--
-- 预约行新增保护原因、保护起始时间与释放证据，使“没有离开证据就不释放”可查、
-- 可告警、可对账；UNKNOWN 占用继续计入容量水位。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * 纯 add-only：三列均可空、无默认值、不做任何数据回填。存量 OCCUPIED/UNKNOWN
--     行的 protection_reason 保持 NULL 表示“来源未知”，避免用 now() 伪造保护
--     起始时间（时间只由写入方按真实判定时刻填写）。
--   * 不建索引、不扫表、不改既有行：迁移只取 ACCESS EXCLUSIVE 元数据锁，秒级完成。
--   * 结算查询（按站点+任务取活跃预约）走既有 resource_reservations_resource_idx
--     与 domain_idx；若后续量大需要部分索引，由运维在迁移事务外用
--     CREATE INDEX CONCURRENTLY 追加，不放在本迁移里。
--   * 旧版本二进制按旧语义工作（终态即释放）。
--   * 回滚：DROP COLUMN protection_reason/protected_since/released_by_evidence
--     （均为可空新列，旧二进制不读写，回退无数据损失）。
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
