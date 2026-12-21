-- core 域 0027：地图节点位姿的单图版本与激活内四列唯一键（Q1 D+A，23Q0 §11.5/§11.10）。
--
-- 背景：
--   0026_order_segments_geometry.sql 已冻结，不得再修改。本迁移只做追加：
--   map_node_poses 增加单图内容版本 map_revision（16 位小写十六进制短哈希）与发布身份
--   release_id，并把主键改为 (site_id, activation_id, map_id, node_id)，使同一激活内
--   多地图的同名 node_id 不再互相覆盖。
--
-- 兼容性（两种环境都要能执行）：
--   * 只执行过原 0026 的环境：两列不存在，ADD COLUMN IF NOT EXISTS 新建；
--   * 已执行过把 map_revision 写进 0026 的分支环境：列已存在，跳过新增；若该列可空，
--     本迁移把 NULL 归一为空串后再补 NOT NULL（仅规范化空值，不做业务语义回填）。
--   * 若主键已被改为四列，下面的“先删后建”幂等重放同一约束。
--
-- 低锁与回滚：
--   * ADD COLUMN IF NOT EXISTS 只改元数据；NOT NULL 归一仅扫描本表（行数等于一次发布
--     的节点数），不触达业务大表。
--   * 回滚：DROP INDEX map_node_poses_map_node_idx → 删除四列主键并恢复
--     (site_id, activation_id, node_id) → DROP COLUMN map_revision, release_id。
--     注意：若已写入多地图同名节点，恢复旧主键会失败，回滚前必须先清理冲突行。
--
-- 编号说明：0026 保持冻结；本文件顺序号 0027。resource_reservations.entered_at 属
-- R03 恢复项，由后续 0028 承载，不在本迁移内。

ALTER TABLE rcs_core.map_node_poses
    ADD COLUMN IF NOT EXISTS map_revision text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS release_id text NOT NULL DEFAULT '';

-- 兼容分支环境里 map_revision 可空的历史定义：空值归一后再补 NOT NULL。
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'rcs_core' AND table_name = 'map_node_poses'
          AND column_name = 'map_revision' AND is_nullable = 'YES'
    ) THEN
        UPDATE rcs_core.map_node_poses SET map_revision = '' WHERE map_revision IS NULL;
        ALTER TABLE rcs_core.map_node_poses ALTER COLUMN map_revision SET NOT NULL;
    END IF;
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'rcs_core' AND table_name = 'map_node_poses'
          AND column_name = 'release_id' AND is_nullable = 'YES'
    ) THEN
        UPDATE rcs_core.map_node_poses SET release_id = '' WHERE release_id IS NULL;
        ALTER TABLE rcs_core.map_node_poses ALTER COLUMN release_id SET NOT NULL;
    END IF;
END $$;

COMMENT ON COLUMN rcs_core.map_node_poses.map_revision IS
    'D+A：节点所属地图的单图内容短哈希（16 位小写十六进制），订单 Pose.MapRevision 的来源';
COMMENT ON COLUMN rcs_core.map_node_poses.release_id IS
    'D+A：产生该节点位姿的发布身份，用于多地图站点追溯版本';

-- 主键重建：旧键 (site_id, activation_id, node_id) 无法表达“同一节点属于哪张地图”。
DO $$
DECLARE
    pk_name text;
BEGIN
    SELECT conname INTO pk_name
    FROM pg_constraint
    WHERE conrelid = 'rcs_core.map_node_poses'::regclass AND contype = 'p';
    IF pk_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE rcs_core.map_node_poses DROP CONSTRAINT %I', pk_name);
    END IF;
END $$;

ALTER TABLE rcs_core.map_node_poses
    ADD CONSTRAINT map_node_poses_pkey
    PRIMARY KEY (site_id, activation_id, map_id, node_id);

-- 按 (激活, 地图, 节点) 取位姿：订单编译必须带 activation_id 与 map_id，
-- 禁止靠 created_at/projected_at 排序猜当前版本。
CREATE INDEX IF NOT EXISTS map_node_poses_map_node_idx
    ON rcs_core.map_node_poses (site_id, map_id, node_id);
