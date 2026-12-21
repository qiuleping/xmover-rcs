-- core 域 0025：任务终态与物理占用解耦（R03 未知/实占随任务终态释放修复，Q1）。
--
-- 预约行新增保护原因、保护起始时间与释放证据，使“没有离开证据就不释放”可查、
-- 可告警、可对账；UNKNOWN 占用继续计入容量水位。
--
-- 发布与回滚（先迁移、再换二进制）：
--   * 只新增可空列；旧版本二进制按旧语义工作（终态即释放）。
--   * 回填只为存量 OCCUPIED/UNKNOWN 行标注来源，不改状态与容量水位。
--   * 回滚：保留列；语义由二进制版本控制，回退二进制即回退行为。
ALTER TABLE rcs_core.resource_reservations
    ADD COLUMN IF NOT EXISTS protection_reason text,
    ADD COLUMN IF NOT EXISTS protected_since timestamptz,
    ADD COLUMN IF NOT EXISTS released_by_evidence text;

COMMENT ON COLUMN rcs_core.resource_reservations.protection_reason IS
    'R03：占用保持保护的原因（如 DEPARTURE_UNPROVEN / OCCUPANCY_UNKNOWN）';
COMMENT ON COLUMN rcs_core.resource_reservations.protected_since IS
    'R03：进入保护的时间（任务终态后仍保持占用的起点）';
COMMENT ON COLUMN rcs_core.resource_reservations.released_by_evidence IS
    'R03：允许释放的离开证据摘要（occupancy=clear / task-terminal-evidence）';

UPDATE rcs_core.resource_reservations
   SET protection_reason = COALESCE(protection_reason, 'legacy-occupied'),
       protected_since   = COALESCE(protected_since, now())
 WHERE state IN ('OCCUPIED', 'UNKNOWN');
