-- core 域 0023：命令意图记录期望终点序号（R02 订单虚假成功修复，Q1）。
--
-- 记录“本命令完成后车辆应到达的节点序号”，作为核心与适配器共同的成功判定基准：
-- 车端 lastNodeSequenceId 未达该序号时不得判定订单成功（contract §2.1）。
--
-- 发布与回滚（先迁移、再换二进制）：
--   * 本迁移只新增可空列，旧版本二进制不读写该列，保持既有语义。
--   * 回滚：保留列不删（add-only）；旧核心继续忽略该列，行为由二进制版本决定。
ALTER TABLE rcs_core.command_intents
    ADD COLUMN IF NOT EXISTS expected_last_node_sequence_id bigint;

COMMENT ON COLUMN rcs_core.command_intents.expected_last_node_sequence_id IS
    'R02：本命令完成后车辆应到达的节点序号；空表示未声明，判定层回退 UNKNOWN';
