-- core 域 0027：地图节点位姿的单图版本与激活内四列唯一键（Q1 D+A，23Q0 §11.5/§11.10）。
--
-- 背景：
--   0026_order_segments_geometry.sql 已冻结，不得再修改。本迁移只做追加：
--   map_node_poses 增加单图内容版本 map_revision 与发布身份 release_id，并把主键改为
--   (site_id, activation_id, map_id, node_id)，使同一激活内多地图的同名 node_id 不再
--   互相覆盖。查询当前激活必须带 activation_id 与 map_id，主键已覆盖，不再额外建索引。
--
-- 版本契约：
--   * map_revision = '' 表示 legacy/UNKNOWN（迁移前的存量行或旧单），空串只允许存在于
--     历史数据；新订单必须使用非空 revision 生成与判定成功，不得以空值通过（代码侧
--     W1/W2 强制，本迁移只约束数据形态）。
--   * map_revision 非空时必须是 16 位小写十六进制内容哈希（单图 hash，不是 release
--     集合 hash，也不是递增序号）。
--   * release_id 允许 legacy 空串；新写入必须非空（投影代码强制）。
--
-- 兼容性（两种 schema 都要收敛到同一结果）：
--   * 原 0026：两列不存在，ADD COLUMN IF NOT EXISTS 新建；
--   * 被改 0026（已提前写入 map_revision）：列已存在时不再静默跳过，而是显式校验：
--       - 类型不是 text → 直接报错，要求先修正分支 schema；
--       - 默认值不是空串 → 纠正为 ''；
--       - 可空 → NULL 归一为空串后补 NOT NULL；
--       - 已存在非空且不符合 16 位小写十六进制的值 → 报错并给出行数，人工纠正后再迁移，
--         不做静默清洗。
--
-- 低锁与回滚：
--   * ADD COLUMN IF NOT EXISTS 只改元数据；NULL 归一与 CHECK 校验只扫描本表（行数等于
--     一次发布的节点数），不触达业务大表。
--   * 回滚：删除 CHECK map_node_poses_map_revision_format → 删除四列主键并恢复
--     (site_id, activation_id, node_id) → DROP COLUMN map_revision, release_id。
--     注意：若已写入多地图同名节点，恢复旧主键会失败，回滚前必须先清理冲突行。
--
-- 编号说明：0026 保持冻结；本文件顺序号 0027。resource_reservations.entered_at 属
-- R03 恢复项，由后续 0028 承载，不在本迁移内。

ALTER TABLE rcs_core.map_node_poses
    ADD COLUMN IF NOT EXISTS map_revision text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS release_id text NOT NULL DEFAULT '';

-- map_revision：类型不符直接报错；默认值与可空性显式纠正；非法既有值报错不清洗。
DO $$
DECLARE
    data_type text;
    col_default text;
    nullable text;
    bad_rows bigint;
BEGIN
    SELECT c.data_type, c.column_default, c.is_nullable
      INTO data_type, col_default, nullable
      FROM information_schema.columns c
     WHERE c.table_schema = 'rcs_core' AND c.table_name = 'map_node_poses'
       AND c.column_name = 'map_revision';

    IF data_type IS DISTINCT FROM 'text' THEN
        RAISE EXCEPTION '0027: map_node_poses.map_revision 类型为 %，期望 text；请先修正分支 schema',
            coalesce(data_type, '<missing>');
    END IF;
    IF col_default IS DISTINCT FROM '''::text' THEN
        ALTER TABLE rcs_core.map_node_poses ALTER COLUMN map_revision SET DEFAULT '';
    END IF;
    IF nullable = 'YES' THEN
        UPDATE rcs_core.map_node_poses SET map_revision = '' WHERE map_revision IS NULL;
        ALTER TABLE rcs_core.map_node_poses ALTER COLUMN map_revision SET NOT NULL;
    END IF;

    SELECT count(*) INTO bad_rows
      FROM rcs_core.map_node_poses
     WHERE map_revision <> '' AND map_revision !~ '^[0-9a-f]{16}$';
    IF bad_rows > 0 THEN
        RAISE EXCEPTION '0027: map_node_poses 有 % 行 map_revision 不是 16 位小写十六进制，需人工纠正后再迁移',
            bad_rows;
    END IF;
END $$;

-- release_id：同样纠正类型/默认值/可空性；空串仅代表 legacy，新写入由投影代码保证非空。
DO $$
DECLARE
    data_type text;
    col_default text;
    nullable text;
BEGIN
    SELECT c.data_type, c.column_default, c.is_nullable
      INTO data_type, col_default, nullable
      FROM information_schema.columns c
     WHERE c.table_schema = 'rcs_core' AND c.table_name = 'map_node_poses'
       AND c.column_name = 'release_id';

    IF data_type IS DISTINCT FROM 'text' THEN
        RAISE EXCEPTION '0027: map_node_poses.release_id 类型为 %，期望 text；请先修正分支 schema',
            coalesce(data_type, '<missing>');
    END IF;
    IF col_default IS DISTINCT FROM '''::text' THEN
        ALTER TABLE rcs_core.map_node_poses ALTER COLUMN release_id SET DEFAULT '';
    END IF;
    IF nullable = 'YES' THEN
        UPDATE rcs_core.map_node_poses SET release_id = '' WHERE release_id IS NULL;
        ALTER TABLE rcs_core.map_node_poses ALTER COLUMN release_id SET NOT NULL;
    END IF;
END $$;

COMMENT ON COLUMN rcs_core.map_node_poses.map_revision IS
    'D+A：节点所属地图的单图内容短哈希（16 位小写十六进制）；空串=legacy/UNKNOWN，新订单不得使用空值';
COMMENT ON COLUMN rcs_core.map_node_poses.release_id IS
    'D+A：产生该节点位姿的发布身份；空串仅限 legacy 行，新写入必须非空';

-- 形态约束：允许 legacy 空串，其余必须是 16 位小写十六进制。
ALTER TABLE rcs_core.map_node_poses
    DROP CONSTRAINT IF EXISTS map_node_poses_map_revision_format;
ALTER TABLE rcs_core.map_node_poses
    ADD CONSTRAINT map_node_poses_map_revision_format
    CHECK (map_revision = '' OR map_revision ~ '^[0-9a-f]{16}$');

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
