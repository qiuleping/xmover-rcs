-- core 域 0006：激活请求、生效指针与任务版本绑定（D09）。
-- 核心持久登记配置服务（rcs-map）提交的激活请求，按预期激活 ID 比较后原子切换生效指针；
-- 任务受理时锁定激活版本，旧任务在切换后仍绑定原版本（03统一资源交通与地图.md §5）。
CREATE TABLE rcs_core.activations (
    activation_id   text PRIMARY KEY,
    site_id         text NOT NULL,
    release_id      text NOT NULL,
    manifest        jsonb NOT NULL,
    state           text NOT NULL DEFAULT 'pending',
    expected_active text,
    requested_by    text NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- 生效指针：每站点唯一激活版本，切换目标（原子比较更新）。
CREATE TABLE rcs_core.active_activation (
    site_id       text PRIMARY KEY,
    activation_id text NOT NULL,
    release_id    text NOT NULL,
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- 任务版本绑定：受理时写入当前激活版本，切换后旧任务保持原绑定。
ALTER TABLE rcs_core.tasks ADD COLUMN activation_id text;
CREATE INDEX tasks_activation_idx ON rcs_core.tasks (activation_id);
