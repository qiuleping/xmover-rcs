-- core 域 0012：Outbox 同任务投影版本定序与租约绑定（Q05 修复）。
-- task_id/projection_version 用于同目的端同任务按投影版本约束队首，避免前序事件
-- 处于退避或租约中时后续版本提前出队；claim_id/worker_id 绑定领取请求与工作者，
-- 支持同一 claimId 在租约有效期内重放查询，以及确认时核对工作者归属。
ALTER TABLE rcs_core.outbox ADD COLUMN task_id text;
ALTER TABLE rcs_core.outbox ADD COLUMN projection_version bigint NOT NULL DEFAULT 0;
ALTER TABLE rcs_core.outbox ADD COLUMN claim_id text;
ALTER TABLE rcs_core.outbox ADD COLUMN worker_id text;

-- 存量事件按负载回填任务键与投影版本（protojson 的 taskVersion 为十进制字符串）。
UPDATE rcs_core.outbox
SET task_id = NULLIF(payload->>'taskId', ''),
    projection_version = CASE
        WHEN payload->>'taskVersion' ~ '^[0-9]+$' THEN (payload->>'taskVersion')::bigint
        ELSE 0
    END;

-- 同目的端同任务保序领取与队首判定使用（仅活跃事件需进入索引）。
CREATE INDEX outbox_task_order_idx ON rcs_core.outbox
    (site_id, destination_id, task_id, projection_version, event_id)
    WHERE status IN ('pending', 'claimed');

-- 同一 claimId 重放查询当前有效租约使用。
CREATE INDEX outbox_claim_id_idx ON rcs_core.outbox
    (site_id, destination_id, claim_id)
    WHERE claim_id IS NOT NULL AND status = 'claimed';
