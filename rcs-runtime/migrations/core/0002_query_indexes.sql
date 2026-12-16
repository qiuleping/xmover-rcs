-- core 域 0002：常用查询索引（升级样本）。
-- 已有样本数据升级时只追加索引，不修改既有行，用于验证存量数据升级路径。
CREATE INDEX external_tasks_status_idx ON rcs_core.external_tasks (site_id, status, updated_at);
CREATE INDEX resource_auth_state_idx ON rcs_core.resource_authorizations (site_id, state);
