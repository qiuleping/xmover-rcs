-- V1.1 签收包：控制台只读视图真实数据注入（真 PostgreSQL 17.12 / rcs_core）
-- 说明：表结构与字段取自 migrations/core 真实迁移；本脚本只写入控制台只读视图需要的
--       业务行（任务/车辆/会话/快照/资源/占用/等待边/设施动作/回传积压/跨域交接），
--       六视图本身仍由 rcs-core 从库内实时读取，不做任何前端兜底。
\set ON_ERROR_STOP on
BEGIN;

-- 清理同站点旧数据，保证可重放
DELETE FROM rcs_core.console_grants WHERE site_id='v11-site';
DELETE FROM rcs_core.degradation_grants WHERE site_id='v11-site';
DELETE FROM rcs_core.tasks WHERE site_id='v11-site';
DELETE FROM rcs_core.vehicles WHERE site_id='v11-site';
DELETE FROM rcs_core.device_sessions WHERE site_id='v11-site';
DELETE FROM rcs_core.device_states WHERE site_id='v11-site';
DELETE FROM rcs_core.scheduling_domains WHERE site_id='v11-site';
DELETE FROM rcs_core.resource_authorizations WHERE site_id='v11-site';
DELETE FROM rcs_core.resource_reservations WHERE site_id='v11-site';
DELETE FROM rcs_core.device_occupancy WHERE site_id='v11-site';
DELETE FROM rcs_core.wait_edges WHERE site_id='v11-site';
DELETE FROM rcs_core.command_intents WHERE site_id='v11-site';
DELETE FROM rcs_core.chargers WHERE site_id='v11-site';
DELETE FROM rcs_core.outbox WHERE site_id='v11-site';
DELETE FROM rcs_core.cross_domain_handoffs WHERE site_id='v11-site';

-- ---------- 调度域 ----------
INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state, dispatch_epoch) VALUES
 ('domain-1','v11-site','active',1),
 ('domain-2','v11-site','active',1);

-- ---------- 车辆 / 会话 / 快照 ----------
INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, machine_type, ownership_version, device_control_version, assigned_task_id) VALUES
 ('v11-agv-01','v11-site','domain-1','SLAM-1T',4,6,'v11-task-0003'),
 ('v11-agv-02','v11-site','domain-2','SLAM-2T',2,2,NULL);

INSERT INTO rcs_core.device_sessions (device_id, site_id, session_generation, connection_id, device_profile_revision, frozen) VALUES
 ('v11-agv-01','v11-site',7,'conn-agv-01','vda5050-2.1',false),
 ('v11-agv-02','v11-site',3,'conn-agv-02','vda5050-2.1',false);

INSERT INTO rcs_core.device_states (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at) VALUES
 ('v11-agv-01','v11-site',7,128,
  '{"snapshotSeq":"128","observedAt":"2026-12-22T08:00:00Z","mode":"AUTOMATIC","pose":{"mapId":"v11-map","mapRevision":"rev-42","frameId":"N-014","xM":12.5,"yM":-3.25,"headingRad":1.57},"socPercent":78.5}'::jsonb,
  now() - interval '5 seconds'),
 ('v11-agv-02','v11-site',3,64,
  '{"snapshotSeq":"64","observedAt":"2026-12-22T08:00:00Z","mode":"MANUAL","pose":{"mapId":"v11-map","mapRevision":"rev-42","frameId":"N-031","xM":40.0,"yM":8.75},"socPercent":41.0}'::jsonb,
  now() - interval '10 seconds');

-- ---------- 任务（覆盖在途、终态、归档与 WMS 投影） ----------
INSERT INTO rcs_core.tasks (task_id, site_id, source_id, external_task_id, state, priority_class, task_version,
  request_digest, program, wms_state, wms_station, wms_layer, wms_vehicle_id, created_at, updated_at, archived_at) VALUES
 ('v11-task-0001','v11-site','wms','WMS-1001',1,2,1,'d1','{"steps":[{"type":"load","station":"P-01"}]}'::jsonb,'wait','P-01',1,NULL, now()-interval '12 minutes', now()-interval '12 minutes', NULL),
 ('v11-task-0002','v11-site','wms','WMS-1002',2,2,1,'d2','{"steps":[{"type":"load","station":"P-02"}]}'::jsonb,'wait','P-02',1,NULL, now()-interval '9 minutes', now()-interval '9 minutes', NULL),
 ('v11-task-0003','v11-site','wms','WMS-1003',4,1,2,'d3','{"steps":[{"type":"load","station":"P-03"},{"type":"unload","station":"D-01"}]}'::jsonb,'wait','P-03',1,'v11-agv-01', now()-interval '6 minutes', now()-interval '2 minutes', NULL),
 ('v11-task-0004','v11-site','wms','WMS-1004',5,1,3,'d4','{"steps":[{"type":"load","station":"P-04"},{"type":"unload","station":"D-02"}]}'::jsonb,'operating','P-04',2,'v11-agv-02', now()-interval '4 minutes', now()-interval '30 seconds', NULL),
 ('v11-task-0005','v11-site','wms','WMS-1005',8,2,1,'d5','{"steps":[{"type":"unload","station":"D-03"}]}'::jsonb,'wait','D-03',1,NULL, now()-interval '3 minutes', now()-interval '1 minute', NULL),
 ('v11-task-0006','v11-site','wms','WMS-1006',9,2,2,'d6','{"steps":[{"type":"load","station":"P-05"}]}'::jsonb,'finished','P-05',1,'v11-agv-01', now()-interval '40 minutes', now()-interval '35 minutes', now()-interval '30 minutes'),
 ('v11-task-0007','v11-site','wms','WMS-1007',10,1,1,'d7','{"steps":[{"type":"load","station":"P-06"}]}'::jsonb,'finished','P-06',1,NULL, now()-interval '55 minutes', now()-interval '50 minutes', now()-interval '48 minutes');

-- ---------- 资源授权账本（占用/预约/冻结三态齐备） ----------
INSERT INTO rcs_core.resource_authorizations (site_id, physical_resource_id, authorization_version, state, reserved_by, capacity_unit, owner_domain_id, conflict_group_id) VALUES
 ('v11-site','R-GATE-01',5,'occupied','v11-task-0003',1,'domain-1','cg-gate'),
 ('v11-site','R-LIFT-01',3,'protected','v11-task-0004',1,'domain-2','cg-lift'),
 ('v11-site','R-CONV-01',2,'RELEASED',NULL,1,'domain-1','cg-conv'),
 ('v11-site','R-CHG-01',9,'occupied','v11-task-0005',1,'domain-1','cg-chg'),
 ('v11-site','R-AISLE-07',4,'frozen',NULL,1,'domain-1','cg-aisle');

INSERT INTO rcs_core.resource_reservations (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
  task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id, state, authorization_version) VALUES
 ('v11-res-01','v11-site','domain-1','R-GATE-01','cg-gate','v11-task-0003','v11-agv-01',1, now()-interval '3 minutes', now()+interval '7 minutes','WP-GATE-01','RESERVED',5),
 ('v11-res-02','v11-site','domain-2','R-LIFT-01','cg-lift','v11-task-0004','v11-agv-02',1, now()-interval '2 minutes', now()+interval '8 minutes','WP-LIFT-01','RESERVED',3);

INSERT INTO rcs_core.device_occupancy (site_id, physical_resource_id, device_id, occupancy, authorization_version, sensor_or_source_id, observed_at) VALUES
 ('v11-site','R-GATE-01','v11-agv-01','occupied',5,'gate-sensor-01', now()-interval '20 seconds'),
 ('v11-site','R-LIFT-01','v11-agv-02','unknown',3,'lift-sensor-02', now()-interval '45 seconds');

-- ---------- 等待图（含一条 2 环风险边） ----------
INSERT INTO rcs_core.wait_edges (edge_id, site_id, domain_id, waiter_task_id, waiter_vehicle_id, resource_id, blocker_task_id, blocker_vehicle_id, reason) VALUES
 ('v11-wait-01','v11-site','domain-1','v11-task-0003','v11-agv-01','R-GATE-01','v11-task-0004','v11-agv-02','RESOURCE_CONFLICT'),
 ('v11-wait-02','v11-site','domain-2','v11-task-0004','v11-agv-02','R-LIFT-01','v11-task-0003','v11-agv-01','WAIT_POINT_AUTH');

-- ---------- 设施动作（设施清单 = 授权 ∩（充电桩∪占用∪近 24h 设施命令）） ----------
INSERT INTO rcs_core.command_intents (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
  parameters, state, device_id, result_state, committed_at) VALUES
 ('v11-int-gate','v11-site','v11-task-0003','STEP-02',1,'gate.open','R-GATE-01','{}'::jsonb,'committed','v11-agv-01',NULL, now()-interval '2 minutes'),
 ('v11-int-lift','v11-site','v11-task-0004','STEP-01',1,'lift.call','R-LIFT-01','{}'::jsonb,'committed','v11-agv-02','attempted', now()-interval '90 seconds'),
 ('v11-int-conv','v11-site','v11-task-0005','STEP-01',1,'conveyor.start','R-CONV-01','{}'::jsonb,'committed','v11-agv-01','unknown', now()-interval '60 seconds'),
 ('v11-int-chg','v11-site','v11-task-0005','STEP-02',1,'charger.dock','R-CHG-01','{}'::jsonb,'committed','v11-agv-01','frozen', now()-interval '30 seconds');

INSERT INTO rcs_core.chargers (charger_id, site_id, resource_id, machine_types, power_quota_id) VALUES
 ('CHG-01','v11-site','R-CHG-01','{SLAM-1T,SLAM-2T}','QUOTA-A');

-- ---------- 回传积压与跨域交接（在途对账的非零来源） ----------
INSERT INTO rcs_core.outbox (event_id, site_id, destination_id, payload, status, task_id, created_at) VALUES
 (90001,'v11-site','wms-status','{"Id":"WMS-1003","State":"operating"}'::jsonb,'pending','v11-task-0003', now()-interval '90 seconds'),
 (90002,'v11-site','wms-status','{"Id":"WMS-1004","State":"operating"}'::jsonb,'pending','v11-task-0004', now()-interval '40 seconds'),
 (90003,'v11-site','wms-status','{"Id":"WMS-1002","State":"wait"}'::jsonb,'review','v11-task-0002', now()-interval '20 minutes');

INSERT INTO rcs_core.cross_domain_handoffs (handoff_id, site_id, source_domain_id, target_domain_id, task_id, vehicle_id,
  connection_resource_id, target_landing_point_id, state) VALUES
 ('v11-handoff-01','v11-site','domain-1','domain-2','v11-task-0004','v11-agv-02','R-LIFT-01','N-031','PREPARED');

-- ---------- 控制台动作授权（两角色差异的唯一依据） ----------
-- 运维 ops-zhang：页面闸 + 敏感字段授权 system.read.sensitive
INSERT INTO rcs_core.console_grants (grant_id, site_id, principal_id, action, granted_by) VALUES
 ('g-ops-1','v11-site','ops-zhang','task.read','seed'),
 ('g-ops-2','v11-site','ops-zhang','fleet.read','seed'),
 ('g-ops-3','v11-site','ops-zhang','alarm.read','seed'),
 ('g-ops-4','v11-site','ops-zhang','system.read','seed'),
 ('g-ops-5','v11-site','ops-zhang','system.read.sensitive','seed'),
-- 调度员 disp-li：有页面闸无敏感授权（D-06 打码路径）
 ('g-disp-1','v11-site','disp-li','task.read','seed'),
 ('g-disp-2','v11-site','disp-li','fleet.read','seed'),
 ('g-disp-3','v11-site','disp-li','alarm.read','seed'),
 ('g-disp-4','v11-site','disp-li','system.read','seed');

-- ---------- 降级授权（双签、绑定当前代次与时间线、30 分钟 TTL） ----------
INSERT INTO rcs_core.degradation_grants
 (grant_id, site_id, epoch, timeline_id, scope, reason, requested_by, approved_by, ticket,
  granted_at, expires_at, state, protection_level) VALUES
 ('v11-grant-001','v11-site',1,1,
  '{"allowedActions":["ingress.accept","dispatch","gate.open"],"domains":["domain-1"],"inFlightOnly":true}'::jsonb,
  'LIFT-01 双路 PSU 异常，按降级授权维持在途任务派发','disp-li',ARRAY['ops-a','ops-b'],'CHG-V11-0007',
  now(), now()+interval '30 minutes','active','DEGRADED');

COMMIT;
