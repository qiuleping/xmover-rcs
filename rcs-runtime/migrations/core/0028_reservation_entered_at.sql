-- 0028_reservation_entered_at.sql
--
-- 目的（R03 / 23Q0 §11）：resource_reservations 增加“进入时间”entered_at。
-- 任务终态结算物理占用时，离开证据的观测时间必须与“进入时间”比较，进入前的
-- clear 不能当作离开证据；不得用 created_at（建单/预扣时间）冒充进入时间。
--
-- 语义：
--   * entered_at 由核心在预约实际可进入时写入（订单送达车端 / 现场实占观测），
--     不是预约创建时间；
--   * entered_at 为 NULL 表示进入时间不可证明：结算按不可证明处理，保持保护，
--     不得释放容量（fail-closed）；
--   * 存量预约不回填，保持 NULL（只能按保护处理）。
--
-- 低锁与回滚：
--   * 带默认值 NULL 的可空列，PostgreSQL 11+ 只改元数据、不重写表；
--   * 回滚：DROP COLUMN IF EXISTS entered_at（无其他对象依赖该列）。
--
-- 编号：0026 已交付并冻结，一律不改；本列统一追加在 0028。

ALTER TABLE rcs_core.resource_reservations
    ADD COLUMN IF NOT EXISTS entered_at timestamptz;

COMMENT ON COLUMN rcs_core.resource_reservations.entered_at IS
    'R03：本次预约的进入时间（授权随订单送达/实占观测时刻）；NULL=不可证明，结算保持保护';
