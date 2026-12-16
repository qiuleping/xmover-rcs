-- core 域 0008：发令与现场证据（D13）。
-- 设备会话登记（重放同一连接幂等、新连接比较版本取得新代次）、发送尝试、
-- 可靠控制事件（eventId 幂等 + 会话内 controlSeq 单调）、状态快照基线、
-- 资源实占（未知占用保持保护）与补偿登记（关联原命令及操作者）。
CREATE TABLE rcs_core.device_sessions (
    device_id              text PRIMARY KEY,
    site_id                text NOT NULL,
    session_generation     bigint NOT NULL DEFAULT 0,
    connection_id          text NOT NULL,
    device_profile_revision text,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now()
);

-- 发送尝试：命令每次外发尝试一条记录（同命令同尝试号唯一）；
-- 传输重试复用原 commandId 与协议关联，补偿/确认未执行后的重发起用新 commandId。
CREATE TABLE rcs_core.send_attempts (
    attempt_id           text PRIMARY KEY,
    site_id              text NOT NULL,
    device_id            text NOT NULL,
    session_generation   bigint NOT NULL,
    command_id           text NOT NULL,
    attempt_no           integer NOT NULL,
    task_id              text,
    step_id              text,
    protocol_ref         jsonb NOT NULL,
    disposition          text NOT NULL DEFAULT 'committed',
    sent_at              timestamptz NOT NULL DEFAULT now(),
    expires_at           timestamptz,
    UNIQUE (device_id, command_id, attempt_no)
);

-- 可靠控制事件：回执/占用/模式/载荷证据，事件键幂等，会话内序号单调。
CREATE TABLE rcs_core.control_events (
    event_id            text PRIMARY KEY,
    site_id             text NOT NULL,
    device_id           text NOT NULL,
    session_generation  bigint NOT NULL,
    control_seq         bigint NOT NULL,
    kind                text NOT NULL,
    evidence            jsonb NOT NULL,
    observed_at         timestamptz NOT NULL,
    committed_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (device_id, session_generation, control_seq)
);

-- 设备状态快照基线：fullSnapshot 建立基线，普通快照按序合并，旧会话旧样本拒绝。
CREATE TABLE rcs_core.device_states (
    device_id           text PRIMARY KEY,
    site_id             text NOT NULL,
    session_generation  bigint NOT NULL,
    snapshot_seq        bigint NOT NULL,
    snapshot            jsonb NOT NULL,
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- 资源实占：按物理资源每站点一行，占用状态与授权版本；未知占用保持保护。
CREATE TABLE rcs_core.device_occupancy (
    site_id               text NOT NULL,
    physical_resource_id  text NOT NULL,
    device_id             text NOT NULL,
    occupancy             text NOT NULL,          -- unknown / clear / occupied
    authorization_version bigint NOT NULL,
    sensor_or_source_id   text,
    observed_at           timestamptz NOT NULL,
    PRIMARY KEY (site_id, physical_resource_id)
);

-- 补偿登记：关联原命令与操作者，人工接管与恢复审计可追溯（06验收 A06）。
CREATE TABLE rcs_core.compensations (
    compensation_id     text PRIMARY KEY,
    site_id             text NOT NULL,
    task_id             text NOT NULL REFERENCES rcs_core.tasks(task_id),
    original_command_id text NOT NULL,
    actor_id            text NOT NULL,
    reason              text,
    state               text NOT NULL DEFAULT 'requested',
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (site_id, original_command_id)
);

-- 命令意图补充执行字段：命令 ID、目标设备、会话与执行结果（D10 表扩展）。
ALTER TABLE rcs_core.command_intents ADD COLUMN command_id text;
ALTER TABLE rcs_core.command_intents ADD COLUMN device_id text;
ALTER TABLE rcs_core.command_intents ADD COLUMN session_generation bigint;
ALTER TABLE rcs_core.command_intents ADD COLUMN result_state text;
CREATE UNIQUE INDEX command_intents_command_idx ON rcs_core.command_intents (command_id) WHERE command_id IS NOT NULL;

CREATE INDEX send_attempts_device_idx ON rcs_core.send_attempts (device_id, session_generation, sent_at);
CREATE INDEX control_events_device_idx ON rcs_core.control_events (device_id, session_generation, control_seq);
