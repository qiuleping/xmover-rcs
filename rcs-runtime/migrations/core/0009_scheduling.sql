-- core 域 0009：调度、交通与跨域（D14）。
-- 调度域（可单独冻结/排空）、车辆归属（当前域 + 所有权/控制版本）、调度图
-- （路径基线 Dijkstra 的边与物理资源关联）、资源预约状态机（RESERVED →
-- ENTER_GRANTED → OCCUPIED → UNKNOWN → RELEASED）、冲突组（跨版本互斥空间
-- ID 统一）、跨域交接（handoffId 贯穿恢复）与等待图（死锁检测）。
-- 资源授权父行（resource_authorizations，0001）增补容量、所属域与冲突组。

CREATE TABLE rcs_core.scheduling_domains (
    domain_id      text PRIMARY KEY,
    site_id        text NOT NULL,
    state          text NOT NULL DEFAULT 'active',   -- active / frozen
    dispatch_epoch bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- 车辆归属：域工作者只能为当前归属本域的车辆提交普通业务动作（03 §4）；
-- 交接 COMMITTED 时切换归属并递增所有权与控制版本。
CREATE TABLE rcs_core.vehicles (
    vehicle_id            text PRIMARY KEY,
    site_id               text NOT NULL,
    current_domain_id     text NOT NULL,
    machine_type          text,
    ownership_version     bigint NOT NULL DEFAULT 0,
    device_control_version bigint NOT NULL DEFAULT 0,
    assigned_task_id      text,
    updated_at            timestamptz NOT NULL DEFAULT now()
);

-- 调度图：路径基线（Dijkstra）的边；经过的物理资源是首段授权的对象，
-- 段末等待点容量约束放行（03 §3、13 §3.2）。
CREATE TABLE rcs_core.scheduling_graph (
    site_id           text NOT NULL,
    graph_version     text NOT NULL,
    edge_id           text NOT NULL,
    start_node        text NOT NULL,
    end_node          text NOT NULL,
    cost_seconds      double precision NOT NULL,
    resource_id       text NOT NULL,       -- 经过的物理资源（唯一 resourceId）
    conflict_group_id text NOT NULL,       -- 互斥空间 ID（跨版本统一）
    wait_point_id     text NOT NULL,       -- 段末合法等待点
    wait_capacity     integer NOT NULL DEFAULT 1,
    machine_type      text,                -- 通行车型限制；空表示全部车型
    PRIMARY KEY (site_id, graph_version, edge_id)
);

-- 资源预约：每个预约按占用区间（时窗）对共享资源计数；状态与授权状态机一致。
-- 容量水位 = 有效预约 + 已授权 + 实占 + 未知（同一授权只计一次）；RELEASED 释放。
-- handoff_id 标识跨域交接预留的预约（交接撤销时按此释放）。
CREATE TABLE rcs_core.resource_reservations (
    reservation_id        text PRIMARY KEY,
    site_id               text NOT NULL,
    domain_id             text NOT NULL,
    physical_resource_id  text NOT NULL,
    conflict_group_id     text NOT NULL,
    task_id               text,
    vehicle_id            text,
    handoff_id            text,
    capacity_unit         integer NOT NULL DEFAULT 1,
    window_start          timestamptz NOT NULL,
    window_end            timestamptz NOT NULL,
    wait_point_id         text,
    state                 text NOT NULL DEFAULT 'RESERVED',
    authorization_version bigint NOT NULL DEFAULT 0,
    released_at           timestamptz,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX resource_reservations_resource_idx ON rcs_core.resource_reservations (physical_resource_id, state, window_end);
CREATE INDEX resource_reservations_domain_idx ON rcs_core.resource_reservations (domain_id, state);

-- 冲突组：物理资源到统一互斥空间 ID 的映射，可跨地图版本（03 §1、15 §4）。
CREATE TABLE rcs_core.conflict_groups (
    conflict_group_id    text NOT NULL,
    physical_resource_id text NOT NULL,
    map_version          text NOT NULL,
    PRIMARY KEY (conflict_group_id, physical_resource_id, map_version)
);

-- 跨域交接：handoffId 贯穿恢复；PREPARED（源域推进/目标域接收预约）→
-- TRANSFERRING（按已授权连接执行并持久化证据）→ COMMITTED（原子切换归属、
-- 递增控制版本）→ ABORTED / RECONCILING（失联冻结双方动作，按现场证据恢复）。
CREATE TABLE rcs_core.cross_domain_handoffs (
    handoff_id              text PRIMARY KEY,
    site_id                 text NOT NULL,
    source_domain_id        text NOT NULL,
    target_domain_id        text NOT NULL,
    task_id                 text NOT NULL,
    vehicle_id              text NOT NULL,
    connection_resource_id  text NOT NULL,
    target_landing_point_id text,
    ownership_version       bigint NOT NULL DEFAULT 0,
    device_control_version  bigint NOT NULL DEFAULT 0,
    state                   text NOT NULL DEFAULT 'PREPARED',
    evidence                jsonb,
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX cross_domain_handoffs_state_idx ON rcs_core.cross_domain_handoffs (site_id, state, updated_at);

-- 等待图：任务/车辆等待资源 + 资源持有者（03 §3.4）；闭环检测后撤销未放行预约。
CREATE TABLE rcs_core.wait_edges (
    edge_id            text PRIMARY KEY,
    site_id            text NOT NULL,
    domain_id          text NOT NULL,
    waiter_task_id     text,
    waiter_vehicle_id  text,
    resource_id        text NOT NULL,
    blocker_task_id    text,
    blocker_vehicle_id text,
    reason             text,
    created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX wait_edges_resource_idx ON rcs_core.wait_edges (site_id, resource_id);

-- 资源授权增补调度字段：总容量、资源所属控制域与冲突组（03 §2）。
ALTER TABLE rcs_core.resource_authorizations ADD COLUMN capacity_unit bigint NOT NULL DEFAULT 1;
ALTER TABLE rcs_core.resource_authorizations ADD COLUMN owner_domain_id text;
ALTER TABLE rcs_core.resource_authorizations ADD COLUMN conflict_group_id text;
