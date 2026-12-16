-- core 域 0005：Outbox 事件键（D06）。
-- event_id 保留 bigint 自增审计序号；event_key 承载稳定业务事件 ID（字符串），
-- 领取与投递确认按 event_key 定位，避免与自增序号类型冲突。
ALTER TABLE rcs_core.outbox ADD COLUMN event_key text;

CREATE UNIQUE INDEX outbox_event_key_idx ON rcs_core.outbox (event_key) WHERE event_key IS NOT NULL;
