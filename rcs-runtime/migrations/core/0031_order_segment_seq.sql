-- 0031_order_segment_seq.sql
--
-- 目的（R04 / D+A 分段授权，Q-08 段键）：
--   order_key 即段键（RO-<task>-<step>-s<N>）。本迁移保证 order_authorization.
--   segment_seq 列存在，并把新行默认值对齐为首段 1，供“订单键后缀与段状态一致”
--   校验（SEGMENT_STATE_CONFLICT）与段级审计对账使用。
--
-- 编号与兼容：
--   * 0026_order_segments_geometry 已在同一条线上追加了 segment_seq（默认 0，用于把
--     存量单段订单标记为 legacy），本迁移不修改 0026/0027/0028，只做“只追加”的对齐：
--     列缺失环境补列（默认 1）、已存在环境把默认值对齐为 1、更新列注释。
--   * 列缺失环境补列时，PostgreSQL 会把该表存量行整体填为默认值 1（不是 NULL）：
--     这只影响缺列环境的历史行，且 legacy 键（无 -s<N> 后缀）在 SEGMENT_STATE_CONFLICT
--     校验中豁免，不会被误判；同一条线上 0026 已建列，本迁移对存量行是 no-op。
--   * 不做数据回填：已有列的环境存量行保持原值（0=legacy 段），不会因本迁移被误判为已确认段。
--   * 旧版本二进制不读写新默认值；回滚：`ALTER TABLE ... ALTER COLUMN segment_seq
--     SET DEFAULT 0;`（列本身由 0026 引入，回滚本迁移不删列）。

ALTER TABLE rcs_core.order_authorization
    ADD COLUMN IF NOT EXISTS segment_seq integer NOT NULL DEFAULT 1;

ALTER TABLE rcs_core.order_authorization
    ALTER COLUMN segment_seq SET DEFAULT 1;

COMMENT ON COLUMN rcs_core.order_authorization.segment_seq IS
    'D+A/R04：同一任务步骤内的段序号，与订单键 -s<N> 后缀一致（首段为 1；0 表示 0026 前的 legacy 单段订单）';
