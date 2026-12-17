-- core 域 0015：地图发布激活的执行域物化记录（D09-1）。
-- 激活事务在切换生效指针前把发布制品物化为调度域、调度图、资源授权与车辆归属；
-- 本表按 (site_id, activation_id) 记录一次投影的版本与规模，供对账、幂等复核与
-- 回退证据查询。执行表本身以 release_id 作为 graph_version 与来源关联。
CREATE TABLE rcs_core.release_projections (
    site_id        text NOT NULL,
    activation_id  text NOT NULL,
    release_id     text NOT NULL,
    graph_version  text NOT NULL,
    domain_count   integer NOT NULL DEFAULT 0,
    edge_count     integer NOT NULL DEFAULT 0,
    resource_count integer NOT NULL DEFAULT 0,
    vehicle_count  integer NOT NULL DEFAULT 0,
    projected_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, activation_id)
);

-- 按发布版本查询投影历史（回退与现场核对）。
CREATE INDEX release_projections_release_idx
    ON rcs_core.release_projections (site_id, release_id);
