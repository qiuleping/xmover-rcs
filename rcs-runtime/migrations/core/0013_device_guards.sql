-- core 域 0013：发令许可与现场证据权威校验（Q02）。
-- 设备冻结：控制事件序号缺口触发持久冻结，冻结期间拒绝新发令许可（现场证据
-- 仍可上报以便补齐序号）；新会话代次（重连）建立新基线时解除冻结。冻结原因
-- 与时间落库，供运维对账与审计追查。
ALTER TABLE rcs_core.device_sessions ADD COLUMN frozen boolean NOT NULL DEFAULT false;
ALTER TABLE rcs_core.device_sessions ADD COLUMN frozen_reason text;
ALTER TABLE rcs_core.device_sessions ADD COLUMN frozen_at timestamptz;

-- 发令许可按命令+设备定位意图（绑定校验与状态复核）。
CREATE INDEX command_intents_device_idx ON rcs_core.command_intents (site_id, device_id, command_id);
