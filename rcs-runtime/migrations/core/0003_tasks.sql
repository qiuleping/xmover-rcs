-- core 域 0003：任务状态机数据模型（D05）。
-- 任务、有序动作、批次、依赖、控制操作、交接记录；状态投影与 Outbox 事件同事务提交。
CREATE TABLE rcs_core.tasks (
    task_id           text PRIMARY KEY,
    site_id           text NOT NULL,
    source_id         text NOT NULL,
    external_task_id  text NOT NULL,
    state             integer NOT NULL,          -- rcsv1.TaskState 数值
    priority_class    integer NOT NULL,          -- rcsv1.TaskPriorityClass 数值
    task_version      bigint NOT NULL DEFAULT 1,
    request_digest    text NOT NULL,             -- 归一化摘要，幂等比对
    business_order_id text,
    program           jsonb NOT NULL,            -- 受理时固化的有序动作与派车约束
    wms_state         text NOT NULL DEFAULT 'wait',
    wms_station       text,
    wms_layer         integer,
    wms_vehicle_id    text,
    wms_op_time       timestamptz,
    archived_at       timestamptz,               -- 归档时间，终态才允许
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (site_id, source_id, external_task_id)
);

-- 有序动作：保留受理时的原始顺序与外部点位（10软件开发方案 §4.1）。
CREATE TABLE rcs_core.task_actions (
    task_id               text NOT NULL REFERENCES rcs_core.tasks(task_id),
    seq                   integer NOT NULL,
    action_type           integer NOT NULL,      -- rcsv1.TaskAction_Type 数值
    external_station_code text NOT NULL,
    layer                 integer NOT NULL,
    PRIMARY KEY (task_id, seq)
);

CREATE TABLE rcs_core.batches (
    batch_id          text PRIMARY KEY,
    site_id           text NOT NULL,
    source_id         text NOT NULL,
    external_batch_id text NOT NULL,
    state             text NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (site_id, source_id, external_batch_id)
);

CREATE TABLE rcs_core.batch_tasks (
    batch_id text NOT NULL REFERENCES rcs_core.batches(batch_id),
    task_id  text NOT NULL REFERENCES rcs_core.tasks(task_id),
    PRIMARY KEY (batch_id, task_id)
);

-- 任务依赖：前驱为已受理任务或同一批次的组内任务，同站点且无环。
CREATE TABLE rcs_core.task_dependencies (
    task_id              text NOT NULL REFERENCES rcs_core.tasks(task_id),
    predecessor_type     text NOT NULL,          -- task / batch
    predecessor_task_id  text,
    predecessor_batch_id text,
    PRIMARY KEY (task_id, predecessor_type, predecessor_task_id, predecessor_batch_id)
);

-- 控制操作：operation_id 幂等，取消/优先级/归档均记录审计。
CREATE TABLE rcs_core.operations (
    operation_id text NOT NULL,
    site_id      text NOT NULL,
    task_id      text NOT NULL REFERENCES rcs_core.tasks(task_id),
    action       integer NOT NULL,               -- rcsv1.ControlTaskRequest_Action 数值
    state        text NOT NULL,
    reason       text,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (operation_id)
);

-- 交接记录：同一交接按稳定 handover_id 生效一次（D13 起产生，D05 提供查询）。
CREATE TABLE rcs_core.handovers (
    handover_id   text PRIMARY KEY,
    site_id       text NOT NULL,
    task_id       text REFERENCES rcs_core.tasks(task_id),
    step_id       text,
    load_id       text,
    from_point_id text,
    to_point_id   text,
    outcome       integer NOT NULL,
    occurred_at   timestamptz NOT NULL,
    reason        text
);

CREATE INDEX tasks_site_state_idx ON rcs_core.tasks (site_id, state, updated_at);
CREATE INDEX handovers_task_idx ON rcs_core.handovers (task_id, occurred_at);
