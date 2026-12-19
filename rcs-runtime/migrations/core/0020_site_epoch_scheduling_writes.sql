-- D18 加固：调度侧写入的站点代次列（vehicles / resource_reservations）。
--
-- 依据《20 双机接管设计》v2.0 §3（站点代次）与 §14.1（代次列）：0019 已为
-- tasks/outbox/activations 等表补 site_epoch，但调度提交还会写车辆唯一分配与
-- 资源预约，两表缺少代次列只能依赖隐式默认 1，接管后无法按代次区分切换前后
-- 的分配与预约。
--
-- 兼容与回滚：
--   * 只加列、带 NOT NULL DEFAULT 1：存量行回填为 1（历史数据不追溯），
--     旧版本进程不写该列时继续走默认值，向前向后兼容；
--   * 回滚：DROP COLUMN site_epoch（不改变任何业务语义与索引）。
ALTER TABLE rcs_core.vehicles
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;

ALTER TABLE rcs_core.resource_reservations
    ADD COLUMN site_epoch bigint NOT NULL DEFAULT 1;
