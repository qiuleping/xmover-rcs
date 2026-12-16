-- core 域 0004：Outbox 回传重试字段（D06）。
-- retry_at 控制失败后的最小重试间隔；部分索引加速领取扫描。
ALTER TABLE rcs_core.outbox ADD COLUMN retry_at timestamptz;

CREATE INDEX outbox_claimable_idx ON rcs_core.outbox
    (site_id, destination_id, status, created_at)
    WHERE status IN ('pending', 'claimed');
