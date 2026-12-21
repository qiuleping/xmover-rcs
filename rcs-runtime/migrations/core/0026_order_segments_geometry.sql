-- core 域 0026：多跳续段与地图节点几何投影（Q1 D+A，23Q0 §10）。
--
-- 目的：
--   1. map_node_poses：把激活发布中的地图节点位姿投影到执行域，使订单 targetPose
--      使用真实几何（pose_source=map），不再用车辆可信位姿占位；几何缺失时订单
--      编译 fail-closed（POSE_GEOMETRY_UNAVAILABLE），两种契约模式都不外发。
--      map_revision 与位姿同源（清单 versions.mapRevision）：订单声明版本、车端
--      maps[] 声明版本三方比较（R02 ACC-R02-03），缺声明不得判成功。
--   2. order_authorization 续段列：每段订单独立 order_key，段序号与段状态（planned/
--      confirmed）随订单键持久化，旧段的 stepPartial/证据不因下一段而被覆盖。
--   3. resource_reservations.entered_at：本次预约的“进入时间”（授权随订单送达车端
--      的时刻）。R03 离开证据比较必须用它，不得用 created_at（建单/预扣时间）；
--      entered_at 为空表示进入时间不可证明，终态结算按不可证明保持保护。
--
-- 低锁与可回滚（先迁移、再换二进制）：
--   * map_node_poses 为新表，旧版本二进制不读写；投影写入与激活同事务，行数等于
--     一次发布的地图节点数，不扫既有业务表。
--   * order_authorization 只新增可空/带默认值的新列，不改既有列与既有行语义；
--     PostgreSQL 11+ 带默认值加列只改元数据，不重写表。resource_reservations.
--     entered_at 为可空列，同样只改元数据。
--   * 不做数据回填：存量订单行 segment_state 保持默认 planned，段序号默认 0 表示
--     “旧核心单段订单”，不会因此被判为已确认；存量预约 entered_at 保持 NULL，
--     表示进入时间不可证明（只能按保护处理，不得用 created_at 冒充）。
--   * 回滚：DROP INDEX order_authorization_segment_idx → ALTER TABLE ... DROP COLUMN
--     step_key, segment_seq, segment_state, confirmed_at, entered_at → DROP TABLE
--     rcs_core.map_node_poses。
--
-- 编号说明：本文件使用 0026（顺序号不跳号）。已应用历史 0026_dependency_type_fix.sql
-- 的环境按文件名记录，仍会应用本迁移；旧 0026 的 CHECK 约束与备份表
-- task_dependencies_bak_0026 需由运维单独清理（见 23Q0 §4）。
CREATE TABLE IF NOT EXISTS rcs_core.map_node_poses (
    site_id      text NOT NULL,
    activation_id text NOT NULL,
    map_id       text NOT NULL,
    node_id      text NOT NULL,
    frame_id     text NOT NULL,
    x_m          double precision NOT NULL,
    y_m          double precision NOT NULL,
    heading_rad  double precision NOT NULL DEFAULT 0,
    map_revision text NOT NULL DEFAULT '',
    projected_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, activation_id, node_id)
);

COMMENT ON TABLE rcs_core.map_node_poses IS
    'D+A：激活发布的地图节点位姿投影（订单 targetPose 的唯一几何来源）';

-- 当前激活版本按 (site_id, node_id) 取位姿：主键前缀是 (site_id, activation_id)，
-- 反向查询需要独立索引，避免订单编译按节点全表扫描。
CREATE INDEX IF NOT EXISTS map_node_poses_node_idx
    ON rcs_core.map_node_poses (site_id, node_id);

COMMENT ON COLUMN rcs_core.map_node_poses.map_revision IS
    'R02：投影时激活清单声明的地图版本（versions.mapRevision），与位姿同源';

ALTER TABLE rcs_core.order_authorization
    ADD COLUMN IF NOT EXISTS step_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS segment_seq integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS segment_state text NOT NULL DEFAULT 'planned',
    ADD COLUMN IF NOT EXISTS from_node_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS to_node_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS confirmed_at timestamptz;

COMMENT ON COLUMN rcs_core.order_authorization.segment_seq IS
    'D+A：同一任务步骤内的续段序号（从 1 起，每段新 order_key）';
COMMENT ON COLUMN rcs_core.order_authorization.segment_state IS
    'D+A：段状态 planned（已计划/已下发）或 confirmed（段末证据已确认）；confirmed 不被后续段覆盖';

-- 续段计划查询：按 (任务, 步骤) 取最大段序号决定下一段 order_key。
CREATE INDEX IF NOT EXISTS order_authorization_segment_idx
    ON rcs_core.order_authorization (site_id, task_id, step_key, segment_seq);

-- R03：预约“进入时间”。授权订单真正送达车端（ATTEMPTED）时写入，供终态结算
-- 比较“进入前的 clear 不是离开证据”。可空：NULL 表示进入时间不可证明，
-- 结算侧不得用 created_at 冒充（保持保护）。
ALTER TABLE rcs_core.resource_reservations
    ADD COLUMN IF NOT EXISTS entered_at timestamptz;

COMMENT ON COLUMN rcs_core.resource_reservations.entered_at IS
    'R03：本次预约的进入时间（订单送达车端时刻），离开证据比较基准；NULL=不可证明';
