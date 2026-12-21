-- core 域 0026：任务依赖前驱类型校正（R09 依赖类型误用修复，Q1 前置数据修正）。
--
-- 存量脏数据：有 predecessor_batch_id 但 predecessor_type≠'batch' 或
-- predecessor_task_id 为空的依赖行，会让前驱推进按类型匹配时漏判。
--
-- 低锁、幂等、可回滚设计：
--   * 备份表带表达式唯一索引，重复执行不会重复备份（ON CONFLICT DO NOTHING）。
--   * 修正语句带“目标键不存在”守卫：task_dependencies 主键含 predecessor_type，
--     若目标行已存在则不修改，避免主键冲突导致迁移失败。
--   * CHECK 约束先 NOT VALID（只锁元数据、不扫表），再 VALIDATE CONSTRAINT
--     （SHARE UPDATE EXCLUSIVE，不阻塞并发读写）。
--   * 回滚：从备份表按原 predecessor_type 回写 → DROP CONSTRAINT →
--     DROP INDEX → DROP TABLE rcs_core.task_dependencies_bak_0026。
CREATE TABLE IF NOT EXISTS rcs_core.task_dependencies_bak_0026 (
    task_id              text NOT NULL,
    predecessor_type     text NOT NULL,
    predecessor_task_id  text,
    predecessor_batch_id text,
    backed_up_at         timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS task_dependencies_bak_0026_uniq
    ON rcs_core.task_dependencies_bak_0026
    (task_id, predecessor_type,
     COALESCE(predecessor_task_id, ''), COALESCE(predecessor_batch_id, ''));

INSERT INTO rcs_core.task_dependencies_bak_0026
    (task_id, predecessor_type, predecessor_task_id, predecessor_batch_id)
SELECT task_id, predecessor_type, predecessor_task_id, predecessor_batch_id
  FROM rcs_core.task_dependencies
 WHERE predecessor_batch_id IS NOT NULL
   AND (predecessor_task_id IS NULL OR predecessor_task_id = '')
   AND predecessor_type <> 'batch'
ON CONFLICT DO NOTHING;

UPDATE rcs_core.task_dependencies d
   SET predecessor_type = 'batch'
 WHERE d.predecessor_batch_id IS NOT NULL
   AND (d.predecessor_task_id IS NULL OR d.predecessor_task_id = '')
   AND d.predecessor_type <> 'batch'
   AND NOT EXISTS (
       SELECT 1 FROM rcs_core.task_dependencies x
        WHERE x.task_id = d.task_id
          AND x.predecessor_type = 'batch'
          AND x.predecessor_task_id IS NOT DISTINCT FROM d.predecessor_task_id
          AND x.predecessor_batch_id IS NOT DISTINCT FROM d.predecessor_batch_id);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'task_dependencies_predecessor_type_chk') THEN
        ALTER TABLE rcs_core.task_dependencies
            ADD CONSTRAINT task_dependencies_predecessor_type_chk
            CHECK (predecessor_type IN ('task', 'batch')) NOT VALID;
    END IF;
END $$;

ALTER TABLE rcs_core.task_dependencies
    VALIDATE CONSTRAINT task_dependencies_predecessor_type_chk;
