-- core 域 0024：订单授权段与目标位姿绑定（R04 订单脱离已授权路径修复，Q1）。
--
-- 订单下发前把“本次订单实际采用的授权段与目标位姿”与订单键一起持久化，
-- 使“订单只来自已授权路径”可被事后核对，而不是只存在于内存决策里。
--
-- 发布与回滚（先迁移、再换二进制）：
--   * 新表，旧版本二进制不读写；新版本二进制只在本表追加/更新自身订单键。
--   * 回滚：无写入时可直接 DROP TABLE；已有写入时先导出再删。
CREATE TABLE IF NOT EXISTS rcs_core.order_authorization (
    site_id               text NOT NULL,
    order_key             text NOT NULL,
    task_id               text NOT NULL,
    command_id            text NOT NULL DEFAULT '',
    task_version          bigint NOT NULL DEFAULT 0,
    authorized_segments   jsonb NOT NULL DEFAULT '[]'::jsonb,
    target_pose           jsonb NOT NULL DEFAULT '{}'::jsonb,
    authorization_version bigint NOT NULL DEFAULT 0,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, order_key)
);

COMMENT ON TABLE rcs_core.order_authorization IS
    'R04：订单授权段与目标位姿绑定（授权版本 + 段区间 + 目标位姿），供核对与对账';

CREATE INDEX IF NOT EXISTS order_authorization_task_idx
    ON rcs_core.order_authorization (site_id, task_id);
