-- core 域 0026：任务依赖前驱类型校正（R09 依赖类型误用修复，Q1 前置数据修正）。
--
-- 存量脏数据：有 predecessor_batch_id 但 predecessor_type≠'batch' 或
-- predecessor_task_id 为空的依赖行，会让前驱推进按类型匹配时漏判。
--
-- 发布与回滚：
--   * 先备份受影响行到 rcs_core.task_dependencies_bak_0026，再做数据修正，
--     最后加 CHECK 约束防止再次写错。
--   * 回滚：从备份表按 predecessor_type 原值回写，再 DROP CONSTRAINT
--     task_dependencies_predecessor_type_chk。
CREATE TABLE IF NOT EXISTS rcs_core.task_dependencies_bak_0026 (
    task_id             text NOT NULL,
    predecessor_type    text NOT NULL,
    predecessor_task_id text,
    predecessor_batch_id text,
    backed_up_at        timestamptz NOT NULL DEFAULT now()
);

INSERT INTO rcs_core.task_dependencies_bak_0026
    (task_id, predecessor_type, predecessor_task_id, predecessor_batch_id)
SELECT task_id, predecessor_type, predecessor_task_id, predecessor_batch_id
  FROM rcs_core.task_dependencies
 WHERE predecessor_batch_id IS NOT NULL
   AND (predecessor_task_id IS NULL OR predecessor_task_id = '');

UPDATE rcs_core.task_dependencies
   SET predecessor_type = 'batch'
 WHERE predecessor_batch_id IS NOT NULL
   AND (predecessor_task_id IS NULL OR predecessor_task_id = '');

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'task_dependencies_predecessor_type_chk') THEN
        ALTER TABLE rcs_core.task_dependencies
            ADD CONSTRAINT task_dependencies_predecessor_type_chk
            CHECK (predecessor_type IN ('task', 'batch'));
    END IF;
END $$;
