-- core 域 0016：订单序号状态（R1/M6，D08 迁移）。
-- 核心按 (site_id, device_id, robot_order_key) 持久保存订单的计划序号与已确认尾序号：
-- planned 写入发送尝试协议引用；confirmed 只在适配器回 ATTEMPTED 回执后推进，
-- 是续单 startSequence 的唯一权威来源（结果不明期间禁止生成下一续单）。
-- 序号清理策略（订单归档删除或 TTL）留待 D08 设计，本迁移只建表与查询索引。
CREATE TABLE rcs_core.order_sequence_state (
    site_id                text NOT NULL,
    device_id              text NOT NULL,
    robot_order_key        text NOT NULL,
    last_planned_seq       integer NOT NULL DEFAULT 0,
    last_confirmed_seq     integer NOT NULL DEFAULT 0,
    confirmed_update_index integer NOT NULL DEFAULT 0,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, device_id, robot_order_key)
);

-- 按设备与最近更新时间查询订单序号状态（对账与清理扫描）。
CREATE INDEX order_sequence_state_device_idx
    ON rcs_core.order_sequence_state (site_id, device_id, updated_at);
