-- core 域 0007：Lua 流程检查点、步骤与命令意图（D10）。
-- 检查点与本次意图产生的步骤、等待记录或命令意图同事务提交（08契约 §6）；
-- 稳定步骤键防重复动作，运行器重启后按原键复用已提交结果，已提交动作只生效一次。
CREATE TABLE rcs_core.workflow_checkpoints (
    task_id            text PRIMARY KEY REFERENCES rcs_core.tasks(task_id),
    site_id            text NOT NULL,
    workflow_id        text NOT NULL,
    workflow_revision  text NOT NULL,
    runtime_abi        text NOT NULL,
    checkpoint_version bigint NOT NULL,
    evaluation_id      text NOT NULL,
    inputs_digest      text NOT NULL,
    checkpoint         jsonb NOT NULL,
    confirmed_events   jsonb NOT NULL DEFAULT '[]',
    -- 等待记录：wait 意图的匹配条件与期限随检查点落库，重启后恢复等待。
    wait_event_type    text,
    wait_subject_id    text,
    wait_until         timestamptz,
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- 已提交步骤：稳定步骤键 (task_id, step_key, iteration) 唯一；
-- 恢复重放同键时复用原意图，无法再次产生既有的设备动作（05 §3、08契约 §6）。
CREATE TABLE rcs_core.workflow_steps (
    task_id      text NOT NULL REFERENCES rcs_core.tasks(task_id),
    step_key     text NOT NULL,
    iteration    integer NOT NULL,
    intent       jsonb NOT NULL,          -- 步骤或补偿动作意图快照（幂等比对）
    committed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, step_key, iteration)
);

-- 命令意图：动作步骤产生的待执行命令（D13 起执行下发）；
-- 同一 (task_id, step_key, iteration) 同一补偿关联只允许一条，防重复派发。
CREATE TABLE rcs_core.command_intents (
    intent_id            text PRIMARY KEY,
    site_id              text NOT NULL,
    task_id              text NOT NULL REFERENCES rcs_core.tasks(task_id),
    step_key             text NOT NULL,
    iteration            integer NOT NULL,
    action_type          text NOT NULL,
    target_resource_id   text NOT NULL,
    parameter_schema_id  text,
    parameters           jsonb NOT NULL,
    compensates_step_id  text,
    state                text NOT NULL DEFAULT 'committed',
    committed_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (task_id, step_key, iteration, compensates_step_id)
);

CREATE INDEX workflow_steps_task_idx ON rcs_core.workflow_steps (task_id, committed_at);
CREATE INDEX command_intents_task_idx ON rcs_core.command_intents (task_id, state, committed_at);
