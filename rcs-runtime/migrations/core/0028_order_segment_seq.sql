-- core 域 0028：订单段序号（R04 / D+A 分段授权，23Q0 §11）。
--
-- order_key 即段键（RO-<task>-<step>-s<N>）：同一段重试复用同一键，续段必须换新键。
-- 本列把段序号显式落库，供“订单键与段状态一致”校验、段级审计对账与续段推进使用。
--
-- 发布与回滚（先迁移、再换二进制）：
--   * 新增列带默认值 1，旧版本二进制不读写该列；旧行按首段解释。
--   * 回滚：`ALTER TABLE rcs_core.order_authorization DROP COLUMN IF EXISTS segment_seq;`
--     （新版本二进制回退前先确认无新段行写入，或按 order_key 后缀重建）。
ALTER TABLE rcs_core.order_authorization
    ADD COLUMN IF NOT EXISTS segment_seq integer NOT NULL DEFAULT 1;

COMMENT ON COLUMN rcs_core.order_authorization.segment_seq IS
    'R04：订单段序号，与 order_key 的 -s<N> 后缀一致（首段为 1）';
