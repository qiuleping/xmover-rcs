-- 0027_map_node_pose_key.sql
--
-- 目的（23Q0 §11.10 / Q-14）：多地图站点同一 node_id 在不同地图下各自保存位姿与
-- revision。map_node_poses 主键由 (site_id, activation_id, node_id) 重建为
-- (site_id, activation_id, map_id, node_id)，并按当前激活建立查询索引，避免
-- “同节点多图互相覆盖”和“按 node_id 取最新行”的歧义。
--
-- 兼容与回滚：
--   * 0026 已建表并含 map_revision/坐标列；本迁移不重复加列（IF NOT EXISTS 兜底），
--     只重建主键与索引，存量行不受影响（旧主键更严格，不会出现新键冲突）。
--   * 新主键只阻止“同激活同地图同节点重复”，历史激活的位姿继续保留（按
--     activation_id 隔离），不删除任何历史行。
--   * 回滚：DROP INDEX map_node_poses_node_idx → 删除新主键并按旧三列重建：
--     ALTER TABLE rcs_core.map_node_poses DROP CONSTRAINT IF EXISTS map_node_poses_pkey;
--     ALTER TABLE rcs_core.map_node_poses ADD CONSTRAINT map_node_poses_pkey
--       PRIMARY KEY (site_id, activation_id, node_id);
--     （多地图站点回滚前必须先确认同一激活内没有跨地图的同名节点。）
--   * 编号：0026 已发布给测试/架构复验，一律不改；主键调整统一追加在 0027。

ALTER TABLE rcs_core.map_node_poses
    ADD COLUMN IF NOT EXISTS map_revision text NOT NULL DEFAULT '';

ALTER TABLE rcs_core.map_node_poses
    DROP CONSTRAINT IF EXISTS map_node_poses_pkey;

ALTER TABLE rcs_core.map_node_poses
    ADD CONSTRAINT map_node_poses_pkey
    PRIMARY KEY (site_id, activation_id, map_id, node_id);

-- 当前激活 + 节点的查询索引：订单编译按 (站点, 激活, 节点) 先解析唯一地图，
-- 再走四列精确查；避免全表扫描与“取最新一行”。0026 建的 (site_id,node_id)
-- 索引在四列主键下冗余，先删后建（同名列，语义改为按激活隔离）。
DROP INDEX IF EXISTS rcs_core.map_node_poses_node_idx;
CREATE INDEX IF NOT EXISTS map_node_poses_node_idx
    ON rcs_core.map_node_poses (site_id, activation_id, node_id);

COMMENT ON TABLE rcs_core.map_node_poses IS
    'R02/0027：激活地图节点位姿投影，主键 (site_id,activation_id,map_id,node_id)，含单图内容哈希 map_revision';
