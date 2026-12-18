-- core 域 0017：激活校验与排空原因留存（D08/D09，18 §6）。
-- activations.issues 保存本次激活产生的 Issue 列表（protojson 对象数组）：
-- REJECTED 保留校验拒绝原因（格式不支持、版本缺失、版本冲突），WAITING_DRAIN 保留
-- 受影响调度域与仍绑定旧激活的在途任务明细；GetActivationStatus 与前端据此展示具体原因。
ALTER TABLE rcs_core.activations ADD COLUMN issues jsonb NOT NULL DEFAULT '[]'::jsonb;
