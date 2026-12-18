// ============================================================================
// 原型模拟数据（MOCK）。本文件所有业务数据均为前端静态模拟，用于评审交互与信息结构。
// 字段命名尽量对齐 rcs.v1 proto（lowerCamelCase）与 V2.13 外部报文（PascalCase）。
// 除特别标注「现有路由」的接口外，本文件不对应任何已实现的后端能力。
// ============================================================================

const pad = (n) => String(n).padStart(2, '0');

export function fmtTime(d = new Date()) {
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}
export function fmtDateTime(d = new Date()) {
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}
export function fmtISO(d = new Date()) {
  return d.toISOString().replace(/\.\d{3}Z$/, 'Z');
}
function minutesAgo(m) { return new Date(Date.now() - m * 60000); }

export const SITE = {
  siteId: 'SITE-SZ-01',
  name: '深圳一号仓',
  timezone: 'Asia/Shanghai',
  dispatchEpoch: 41,
  productionMode: 'ACTIVE_SYNC',
  activeActivationId: 'ACT-20261218-0003',
};

// D18 生产控制面（06 §2）：入口 / 写入 / 派发三重门禁独立呈现，降级授权绑定
// 站点、主库时间线、派发代次、业务范围与过期时间。
export const PRODUCTION = {
  mode: 'ACTIVE_SYNC',
  gates: {
    ingress: { state: 'OPEN', reason: 'WMS 入站与运维只读已开放' },
    write: { state: 'OPEN', reason: '主库可写，复制延迟低于阈值' },
    dispatch: { state: 'OPEN', reason: '派发代次 41 与激活版本一致' },
  },
  dispatchEpoch: 41,
  pg: { role: 'PRIMARY', replayLagMs: 420, timeline: '0/3A21F80' },
  isolation: {
    confirmed: true, method: '旧主进程停止 + 网络隔离 + 数据目录只读挂载',
    evidence: '旧主 pg_controldata 显示 shutdown；旧主 IP 已在交换机 ACL 隔离',
    confirmedBy: 'ops-zhang', at: minutesAgo(96),
  },
  degradationGrant: {
    grantId: 'DG-20261218-001', grantedBy: 'admin-li', scope: ['task.control', 'fleet.control'],
    timeline: '0/3A21F80', dispatchEpoch: 41, expiresAt: minutesAgo(-42), state: 'ACTIVE',
    note: '演练窗口内允许调度员在备用主库时间线上继续派发',
  },
  reconcile: {
    state: 'DONE', progress: 6, total: 6,
    items: [
      { item: '有效订单（activeOrder）', done: true, total: 1 },
      { item: '车辆位置与载荷', done: true, total: 8 },
      { item: '设施实占', done: true, total: 6 },
      { item: '未完成回执（Outbox）', done: true, total: 2 },
    ],
    unknownTargets: [],
  },
  steps: [
    { key: 'stop-new', label: '停止新业务并确认旧主隔离', done: true, at: minutesAgo(96), by: 'ops-zhang' },
    { key: 'restore-data', label: '恢复数据并核对时间线 / 复制', done: true, at: minutesAgo(94), by: 'ops-zhang' },
    { key: 'resume-ingress', label: '恢复接入并隔离未决目标', done: true, at: minutesAgo(92), by: 'ops-zhang' },
    { key: 'open-business', label: '开放业务（写入门禁 → 派发门禁）', done: true, at: minutesAgo(90), by: 'admin-li' },
  ],
};

// ---------------------------------------------------------------------------
// 角色与权限
// 依据 06 §3「授权按角色、站点和动作检查」与 18 §2 的 map.* 权限集合。
// ---------------------------------------------------------------------------
export const PERMISSIONS = [
  { code: 'dashboard.read', label: '态势查看' },
  { code: 'task.read', label: '任务查询' },
  { code: 'task.control', label: '任务控制（暂停/恢复/取消/改优先级）' },
  { code: 'task.archive', label: '任务归档清除' },
  { code: 'fleet.read', label: '车辆与设施查看' },
  { code: 'fleet.control', label: '设备派发门禁控制' },
  { code: 'map.read', label: '地图查看' },
  { code: 'map.edit', label: '地图草稿编辑' },
  { code: 'map.publish', label: '地图发布' },
  { code: 'map.rollback', label: '地图回退' },
  { code: 'policy.read', label: '策略参数查看' },
  { code: 'policy.publish', label: '策略参数发布' },
  { code: 'alarm.read', label: '告警查看' },
  { code: 'alarm.ack', label: '告警确认与静默' },
  { code: 'takeover.request', label: '发起人工接管' },
  { code: 'takeover.confirm', label: '现场确认接管与恢复' },
  { code: 'report.read', label: '报表查看与导出' },
  { code: 'ops.read', label: '运维只读（链路/回传/诊断）' },
  { code: 'outbox.retry', label: '回传重投与标记已处理' },
  { code: 'ops.diagnostics', label: '诊断查询与证据导出' },
  { code: 'audit.read', label: '审计日志查询' },
  { code: 'system.read', label: '系统信息查看' },
  { code: 'system.manage', label: '系统与权限管理' },
];

export const ROLES = [
  {
    roleId: 'dispatcher',
    name: '调度员',
    desc: '当班调度：查看态势、控制任务、发起接管',
    perms: ['dashboard.read', 'task.read', 'task.control', 'fleet.read', 'map.read',
      'alarm.read', 'alarm.ack', 'takeover.request', 'report.read', 'ops.read'],
  },
  {
    roleId: 'ops',
    name: '运维',
    desc: '运维值班：链路与服务健康、诊断、回传积压、设备门禁',
    perms: ['dashboard.read', 'task.read', 'fleet.read', 'fleet.control', 'map.read',
      'alarm.read', 'alarm.ack', 'ops.read', 'outbox.retry', 'ops.diagnostics', 'audit.read',
      'report.read', 'system.read'],
  },
  {
    roleId: 'field',
    name: '现场负责人',
    desc: '现场处置：确认接管、模式与载荷核对、恢复确认',
    perms: ['dashboard.read', 'task.read', 'fleet.read', 'alarm.read',
      'takeover.confirm', 'takeover.request'],
  },
  {
    roleId: 'admin',
    name: '管理员',
    desc: '站点管理员：地图发布/回退、策略发布、权限与审计',
    perms: PERMISSIONS.map((p) => p.code),
  },
  {
    roleId: 'viewer',
    name: '只读访客',
    desc: '评审/审计只读',
    perms: ['dashboard.read', 'task.read', 'fleet.read', 'map.read', 'policy.read',
      'alarm.read', 'report.read', 'system.read'],
  },
];

// ---------------------------------------------------------------------------
// 调度域、依赖链路、回传积压（对齐 OpsStatus / OutboxBacklogReply）
// ---------------------------------------------------------------------------
export const DEPENDENCIES = [
  { name: 'core', label: 'rcs-core', reachable: true, latencyMs: 11 },
  { name: 'map', label: 'rcs-map', reachable: true, latencyMs: 18 },
  { name: 'periph', label: 'rcs-periph', reachable: true, latencyMs: 23 },
];

export const HEALTH = {
  activeTasks: 18, waitingTasks: 6, runningTasks: 9, failedTasks: 1,
  frozenResources: 3, activationId: 'ACT-20261218-0003', activationState: 'ACTIVE',
  outboxPending: 6,
};

export const OUTBOX = {
  totalPending: 6, totalReview: 2, oldestAgeMs: 84_000,
  destinations: [
    { destinationId: 'WMS-01', pending: 4, review: 1, oldestAgeMs: 84_000 },
    { destinationId: 'WMS-02', pending: 2, review: 1, oldestAgeMs: 21_000 },
  ],
};

export const DOMAINS = [
  { domainId: 'D-F1A', name: 'F1 A 区', state: 'active', drainState: 'OPEN', dispatchEpoch: 41, vehicles: 5, waitingTasks: 3 },
  { domainId: 'D-F1B', name: 'F1 B 区', state: 'active', drainState: 'DRAINING', dispatchEpoch: 41, vehicles: 3, waitingTasks: 2 },
  { domainId: 'D-F2B', name: 'F2 B 区（含电梯）', state: 'frozen', drainState: 'DRAINED', dispatchEpoch: 39, vehicles: 2, waitingTasks: 1 },
];

// ---------------------------------------------------------------------------
// 资源授权账本（03 §2 / §3）：五态授权、有效容量、授权版本、所属域、等待队列。
// 与设施实占（CLEAR/OCCUPIED/UNKNOWN）分开表达：前者是调度账本，后者是物理观测。
// ---------------------------------------------------------------------------
export const RESOURCES = [
  {
    resourceId: 'F1-A/AISLE-3', kind: '通道', domainId: 'D-F1A', capacity: 2,
    authState: 'OCCUPIED', authVersion: 118, holderTaskId: 'T-20261218-0007',
    holderVehicleId: 'XQE201-01', waitingTaskIds: ['T-20261218-0014'], frozen: false,
    updatedAt: minutesAgo(0.4), freshness: 'FRESH', note: '双深位取货占用中',
  },
  {
    resourceId: 'NARROW-01', kind: '冲突组', domainId: 'D-F1A', capacity: 1,
    authState: 'UNKNOWN', authVersion: 96, holderTaskId: 'T-20261218-0008',
    holderVehicleId: 'XNA151-16-01', waitingTaskIds: ['T-20261218-0012', 'T-20261218-0013'], frozen: true,
    updatedAt: minutesAgo(6.6), freshness: 'STALE', note: '旧版车辆进入窄道后失联，容量保留保护',
  },
  {
    resourceId: 'F1-A/RACK-12', kind: '库位', domainId: 'D-F1A', capacity: 1,
    authState: 'OCCUPIED', authVersion: 104, holderTaskId: 'T-20261218-0008',
    holderVehicleId: 'XNA151-16-01', waitingTaskIds: [], frozen: false,
    updatedAt: minutesAgo(6.6), freshness: 'STALE', note: '结果未知，实物状态待现场核对',
  },
  {
    resourceId: 'F1-A/LIFT-WAIT-2', kind: '等待位', domainId: 'D-F1A', capacity: 1,
    authState: 'RESERVED', authVersion: 87, holderTaskId: 'T-20261218-0011',
    holderVehicleId: 'XQE201-03', waitingTaskIds: [], frozen: false,
    updatedAt: minutesAgo(4.4), freshness: 'FRESH', note: '跨层入口等待，未取得进入授权',
  },
  {
    resourceId: 'LIFT-F1F2-01', kind: '设施', domainId: 'D-F1A', capacity: 1,
    authState: 'ENTER_GRANTED', authVersion: 73, holderTaskId: 'T-20261218-0011',
    holderVehicleId: 'XQE201-03', waitingTaskIds: ['T-20261218-0015'], frozen: false,
    updatedAt: minutesAgo(0.8), freshness: 'FRESH', note: '轿厢已到 F1，允许进入',
  },
  {
    resourceId: 'LIFT-F1F2-02', kind: '设施', domainId: 'D-F2B', capacity: 1,
    authState: 'UNKNOWN', authVersion: 61, holderTaskId: null,
    holderVehicleId: null, waitingTaskIds: ['T-20261218-0011'], frozen: true,
    updatedAt: minutesAgo(9), freshness: 'STALE', note: '控制器无心跳，通道冻结',
  },
  {
    resourceId: 'F2-B/CONV-2', kind: '工位', domainId: 'D-F2B', capacity: 1,
    authState: 'RESERVED', authVersion: 58, holderTaskId: 'T-20261218-0007',
    holderVehicleId: 'XQE201-01', waitingTaskIds: [], frozen: false,
    updatedAt: minutesAgo(0.5), freshness: 'FRESH', note: '落点等待位已补齐（D-0042 待发布）',
  },
  {
    resourceId: 'GATE-F1-01', kind: '设施', domainId: 'D-F1A', capacity: 1,
    authState: 'RELEASED', authVersion: 112, holderTaskId: null,
    holderVehicleId: null, waitingTaskIds: [], frozen: false,
    updatedAt: minutesAgo(0.7), freshness: 'FRESH', note: '最近一次通行已完成并释放',
  },
  {
    resourceId: 'CHARGER-A-01', kind: '充电桩', domainId: 'D-F1A', capacity: 1,
    authState: 'OCCUPIED', authVersion: 45, holderTaskId: null,
    holderVehicleId: 'XQE201-02', waitingTaskIds: ['XS1-01'], frozen: false,
    updatedAt: minutesAgo(0.4), freshness: 'FRESH', note: '充电会话 CHG-8821',
  },
];

// 等待图（03 §3.4）：车辆 → 资源 → 持有者；用于判断「谁在等谁」与死锁。
export const WAITS = [
  { waiterTaskId: 'T-20261218-0010', waiterVehicleId: null, resourceId: 'F1-A/AISLE-3', holderTaskId: 'T-20261218-0007', holderVehicleId: 'XQE201-01', since: minutesAgo(7.1), reason: '前驱任务占用同库区双深位' },
  { waiterTaskId: 'T-20261218-0011', waiterVehicleId: 'XQE201-03', resourceId: 'LIFT-F1F2-02', holderTaskId: null, holderVehicleId: null, since: minutesAgo(4.4), reason: '设施状态未知，入口授权未发放' },
  { waiterTaskId: 'T-20261218-0012', waiterVehicleId: 'XS1-01', resourceId: 'NARROW-01', holderTaskId: 'T-20261218-0008', holderVehicleId: 'XNA151-16-01', since: minutesAgo(12), reason: '冲突组容量 1 且持有者结果未知' },
  { waiterTaskId: 'T-20261218-0013', waiterVehicleId: 'XQE201CE-01', resourceId: 'NARROW-01', holderTaskId: 'T-20261218-0008', holderVehicleId: 'XNA151-16-01', since: minutesAgo(11), reason: '与 T-0012 争用同一冲突组' },
];

// ---------------------------------------------------------------------------
// 跨域交接（03 §4）：五态 + 控制版本 + 起讫域 + 入口/出口授权。
// 与货物交接 HandoverResult 是两件事，界面上分开命名。
// ---------------------------------------------------------------------------
export const DOMAIN_HANDOFFS = [
  {
    handoffId: 'HO-20261218-0042', taskId: 'T-20261218-0011', state: 'PREPARED',
    fromDomainId: 'D-F1A', toDomainId: 'D-F2B', controlVersion: 7,
    entryResourceId: 'LIFT-F1F2-02', exitResourceId: 'F2-B/LIFT-WAIT-1',
    preparedAt: minutesAgo(5.2), committedAt: null, stuckForMs: 4.8 * 60000,
    reason: '电梯 02 控制器失联，入口授权未确认；来源域保留推进权',
  },
  {
    handoffId: 'HO-20261218-0043', taskId: 'T-20261218-0007', state: 'TRANSFERRING',
    fromDomainId: 'D-F1A', toDomainId: 'D-F2B', controlVersion: 12,
    entryResourceId: 'F1-A/RAMP-F2', exitResourceId: 'F2-B/CONV-2',
    preparedAt: minutesAgo(3.1), committedAt: null, stuckForMs: 2.7 * 60000,
    reason: '车辆已进入坡道，等待目标域确认落点等待位',
  },
  {
    handoffId: 'HO-20261218-0044', taskId: 'T-20261218-0008', state: 'RECONCILING',
    fromDomainId: 'D-F1A', toDomainId: 'D-F1A', controlVersion: 9,
    entryResourceId: 'F1-A/RACK-12', exitResourceId: 'F1-A/RACK-12',
    preparedAt: minutesAgo(9.5), committedAt: null, stuckForMs: 6.2 * 60000,
    reason: '货叉结果未知，按同一 handoffId 恢复；目标域未取得推进权',
  },
  {
    handoffId: 'HO-20261218-0040', taskId: 'T-20261218-0009', state: 'COMMITTED',
    fromDomainId: 'D-F1A', toDomainId: 'D-F1B', controlVersion: 5,
    entryResourceId: 'F1-B/WAIT-2', exitResourceId: 'F1-B/WAIT-2',
    preparedAt: minutesAgo(8.4), committedAt: minutesAgo(8.1), stuckForMs: 0,
    reason: '原子切换完成，目标域取得推进权',
  },
  {
    handoffId: 'HO-20261218-0039', taskId: 'T-20261218-0004', state: 'ABORTED',
    fromDomainId: 'D-F1B', toDomainId: 'D-F1B', controlVersion: 3,
    entryResourceId: 'F1-B/DROP-01', exitResourceId: 'F1-B/DROP-01',
    preparedAt: minutesAgo(25), committedAt: null, stuckForMs: 0,
    reason: '现场确认不需要跨域，按原域完成；交接单关闭并保留证据',
  },
];

// ---------------------------------------------------------------------------
// 回传事件（Outbox 明细）：支持原始报文、单条重投与标记已处理。
// 字段对齐 CallbackOutbox 的 event/attempt/lease，报文为 V2.13 PascalCase。
// ---------------------------------------------------------------------------
export const OUTBOX_EVENTS = [
  {
    eventId: 'EVT-7784', destinationId: 'WMS-01', taskId: 'T-20261218-0007',
    externalTaskId: 'TASK-20261218-0007', type: 'statusChanged',
    state: 'RETRY_SCHEDULED', attempt: 2, nextRetryAt: minutesAgo(-0.3),
    httpStatus: 200, error: 'IsSuccess=false · ErrorCode=4 业务拒绝：状态 unload 不被接受',
    reqId: 'TASK-20261218-0007-a114', reqTime: '2026-12-18T14:29:12+08:00',
    payload: {
      ReqId: 'TASK-20261218-0007-a114', ClientId: '300001', ReqTime: '2026-12-18T14:29:12',
      Data: { Id: 'TASK-20261218-0007', Status: 'unload', Station: 'CONV-02', Layer: 2, VehicleId: 'XQE201-01', OpTime: '2026-12-18T14:29:12' },
    },
  },
  {
    eventId: 'EVT-7780', destinationId: 'WMS-01', taskId: 'T-20261218-0007',
    externalTaskId: 'TASK-20261218-0007', type: 'statusChanged',
    state: 'NEEDS_REVIEW', attempt: 8, nextRetryAt: null,
    httpStatus: 502, error: '网关返回 502 Bad Gateway，连续 8 次失败；后续事件按序等待',
    reqId: 'TASK-20261218-0007-8a02', reqTime: '2026-12-18T13:58:04+08:00',
    payload: {
      ReqId: 'TASK-20261218-0007-8a02', ClientId: '300001', ReqTime: '2026-12-18T13:58:04',
      Data: { Id: 'TASK-20261218-0007', Status: 'dispatch', Station: 'CONV-02', Layer: 2, VehicleId: 'XQE201-01', OpTime: '2026-12-18T13:58:04' },
    },
  },
  {
    eventId: 'EVT-7781', destinationId: 'WMS-01', taskId: 'T-20261218-0007',
    externalTaskId: 'TASK-20261218-0007', type: 'statusChanged',
    state: 'DELIVERED', attempt: 1, nextRetryAt: null,
    httpStatus: 200, error: '', reqId: 'TASK-20261218-0007-7d21', reqTime: '2026-12-18T14:15:00+08:00',
    payload: {
      ReqId: 'TASK-20261218-0007-7d21', ClientId: '300001', ReqTime: '2026-12-18T14:15:00',
      Data: { Id: 'TASK-20261218-0007', Status: 'load', Station: 'PICK-01', Layer: 1, VehicleId: 'XQE201-01', OpTime: '2026-12-18T14:15:00' },
    },
  },
  {
    eventId: 'EVT-7770', destinationId: 'WMS-02', taskId: 'T-20261218-0009',
    externalTaskId: 'TASK-20261218-0009', type: 'resourceControl',
    state: 'NEEDS_REVIEW', attempt: 5, nextRetryAt: null,
    httpStatus: 200, error: 'IsSuccess=false · ErrorCode=6 可选功能未启用（资源控制）',
    reqId: 'TASK-20261218-0009-r03', reqTime: '2026-12-18T14:20:31+08:00',
    payload: {
      ReqId: 'TASK-20261218-0009-r03', ClientId: '300002', ReqTime: '2026-12-18T14:20:31',
      Data: { Operator: 'rcs', ResType: 'location', ResId: 'WH2F-001-02', Params: { Action: 'occupied' } },
    },
  },
];

// ---------------------------------------------------------------------------
// WMS 接入配置（09 §2 / §5）：只读展示，变更走发布与审计。
// ---------------------------------------------------------------------------
export const WMS_CONFIG = [
  {
    sourceId: 'WMS-01', clientId: 'WMS-001', name: '立体库 WMS',
    sourceAddress: '10.20.3.11/32', timezone: 'Asia/Shanghai', callbackEndpoint: 'https://wms-01.local/external/v2.0/task/status',
    dedupeRetentionDays: 30, errorCodeMapping: '标准 0–6（unmapped 落 INVALID_REQUEST）',
    features: { priority: true, clear: false, resourceControl: true, subscribeStatus: false, subscribeHeartbeat: true },
  },
  {
    sourceId: 'WMS-02', clientId: 'WMS-002', name: '产线 WMS',
    sourceAddress: '10.20.4.0/24', timezone: 'Asia/Shanghai', callbackEndpoint: 'https://wms-02.local/external/v2.0/task/status',
    dedupeRetentionDays: 14, errorCodeMapping: '标准 0–6 + 自定义 101 映射到 codeBusinessRejected',
    features: { priority: false, clear: false, resourceControl: false, subscribeStatus: false, subscribeHeartbeat: false },
  },
];

// ---------------------------------------------------------------------------
// 充电：车辆补电状态与桩侧队列（05 §1 最小集）
// ---------------------------------------------------------------------------
export const VEHICLE_CHARGE = {
  'XQE201-01': { state: 'IDLE', protectThreshold: 18, dispatchable: true, decision: '电量 67%，按机会补电策略暂不排桩' },
  'XNA151-16-01': { state: 'SUSPENDED', protectThreshold: 20, dispatchable: false, decision: '接管中，禁止自动补电' },
  'XS1-01': { state: 'QUEUED', protectThreshold: 15, dispatchable: false, decision: '机会补电：排队第 1（CHARGER-A-01）' },
  'XQE201-02': { state: 'CHARGING', protectThreshold: 18, dispatchable: false, decision: '会话 CHG-8821，离桩目标 90%' },
  'XQE201CE-01': { state: 'IDLE', protectThreshold: 18, dispatchable: true, decision: '电量 54%，未触发补电' },
  'XNA151-16-02': { state: 'PROTECTED', protectThreshold: 20, dispatchable: false, decision: '低电量保护（12% < 20%）且离线，恢复连接后强制补电' },
  'XS1-02': { state: 'QUEUED', protectThreshold: 15, dispatchable: false, decision: '强制补电：排队第 1（CHARGER-A-02 故障，等待重排）' },
  'XQE201-03': { state: 'IDLE', protectThreshold: 18, dispatchable: false, decision: '派发关闭（域 D-F2B 冻结）' },
};

export const CHARGER_QUEUES = {
  'CHARGER-A-01': { queueLength: 2, etaMin: 14, occupiedKw: 3.1, limitKw: 30, waiting: ['XS1-01', 'XQE201-03'] },
  'CHARGER-A-02': { queueLength: 1, etaMin: 0, occupiedKw: 0, limitKw: 30, waiting: ['XS1-02'], fault: true },
};

// ---------------------------------------------------------------------------
// 策略最近决策（13 §5.3 / A14）：只读回放摘要，展示策略版本、快照摘要与落选原因。
// ---------------------------------------------------------------------------
export const DECISIONS = [
  { at: minutesAgo(0.6), kind: 'assignment', policyRevision: 'POL-2026.12.1@1.0', snapshotDigest: 'sha256:7d21…a114', candidates: 8, chosen: 'XQE201CE-01', elapsedMs: 31, fallback: false, reason: '按时限权重最低代价；3 台候选因能力/地图版本不符落选' },
  { at: minutesAgo(1.8), kind: 'route', policyRevision: 'POL-2026.12.1@1.0', snapshotDigest: 'sha256:4c02…77ab', candidates: 3, chosen: 'route.astar', elapsedMs: 12, fallback: false, reason: 'A* 命中缓存；绕开 NARROW-01 保护' },
  { at: minutesAgo(3.4), kind: 'traffic', policyRevision: 'POL-2026.12.1@1.0', snapshotDigest: 'sha256:9a03…31d0', candidates: 2, chosen: 'traffic.window', elapsedMs: 8, fallback: true, reason: '时间窗预算 8ms 超限，降级到 baseline.sequential 并记录' },
  { at: minutesAgo(6.2), kind: 'charging', policyRevision: 'POL-2026.12.1@1.0', snapshotDigest: 'sha256:1a02…ee42', candidates: 4, chosen: 'XS1-01', elapsedMs: 19, fallback: false, reason: '电量 42% < 空闲阈值但 > 保护阈值，机会补电候选；桩 A-02 故障已排除' },
];

// ---------------------------------------------------------------------------
// 车辆（DeviceSnapshot / DeviceCapabilities 字段）
// ---------------------------------------------------------------------------
export const VEHICLES = [
  {
    vehicleId: 'XQE201-01', name: '前叉 01', machineType: 'XQE201', domainId: 'D-F1A',
    agvState: 'work', mode: 'AUTOMATIC', socPercent: 67,
    pose: { mapId: 'F1-A', mapRevision: 'F1-A@31', frameId: 'site', xM: 18.4, yM: 7.2, headingRad: 1.5708 },
    x: 306, y: 240, heading: -90,
    sessionGeneration: 128, observedAt: minutesAgo(0.4), stale: false,
    taskId: 'T-20261218-0007', load: { state: 'PRESENT', loadId: 'TTV7-0001' },
    dispatchEnabled: true, activeOrder: { orderId: 'ORD-3301', orderUpdateId: 1, lastNodeId: 'F1-A/AISLE-3' },
    capabilities: {
      protocolVersion: 'VDA5050 2.1.0', profileRevision: 'XQE-201@1.1.0',
      mapRevisions: ['F1-A@31', 'F1-B@12'],
      actions: ['pick', 'drop', 'epzl-forkControl', 'cancelOrder'],
    },
    faults: [],
  },
  {
    vehicleId: 'XNA151-16-01', name: '侧叉 01', machineType: 'XNA151-16', domainId: 'D-F1A',
    agvState: 'error', mode: 'MANUAL', socPercent: 42,
    pose: { mapId: 'F1-A', mapRevision: 'F1-A@31', frameId: 'site', xM: 31.9, yM: 12.6, headingRad: 0 },
    x: 476, y: 360, heading: 0,
    sessionGeneration: 77, observedAt: minutesAgo(6.2), stale: true,
    taskId: 'T-20261218-0008', load: { state: 'PRESENT', loadId: 'TTV7-0004' },
    dispatchEnabled: false, activeOrder: { orderId: 'ORD-3307', orderUpdateId: 0, lastNodeId: 'F1-A/RACK-2' },
    capabilities: {
      protocolVersion: 'VDA5050 2.1.0', profileRevision: 'XNA-151@1.1.0',
      mapRevisions: ['F1-A@31'],
      actions: ['drop', 'epzl-forkControl', 'cancelOrder'],
    },
    faults: [
      { code: 'FORK_NOT_CONFIRMED', subject: 'forkControl', message: '货叉侧移到位信号超时，执行结果未知' },
    ],
  },
  {
    vehicleId: 'XS1-01', name: '搬运 01', machineType: 'XS1', domainId: 'D-F1B',
    agvState: 'idle', mode: 'AUTOMATIC', socPercent: 88,
    pose: { mapId: 'F1-B', mapRevision: 'F1-B@12', frameId: 'site', xM: 6.2, yM: 3.1, headingRad: 3.14 },
    x: 168, y: 120, heading: 180,
    sessionGeneration: 44, observedAt: minutesAgo(0.2), stale: false,
    taskId: null, load: { state: 'EMPTY' },
    dispatchEnabled: true, activeOrder: null,
    capabilities: {
      protocolVersion: 'VDA5050 3.0.1', profileRevision: 'XS1-153@1.1.0',
      mapRevisions: ['F1-B@12'],
      actions: ['pick', 'drop', 'cancelOrder', 'startCharging'],
    },
    faults: [],
  },
  {
    vehicleId: 'XQE201-02', name: '前叉 02', machineType: 'XQE201', domainId: 'D-F1A',
    agvState: 'charging', mode: 'AUTOMATIC', socPercent: 31,
    pose: { mapId: 'F1-A', mapRevision: 'F1-A@31', frameId: 'site', xM: 3.5, yM: 16.8, headingRad: 0 },
    x: 150, y: 400, heading: 0,
    sessionGeneration: 31, observedAt: minutesAgo(0.6), stale: false,
    taskId: null, load: { state: 'EMPTY' },
    dispatchEnabled: true, activeOrder: null,
    capabilities: {
      protocolVersion: 'VDA5050 2.1.0', profileRevision: 'XQE-201@1.1.0',
      mapRevisions: ['F1-A@31', 'F1-B@12'],
      actions: ['pick', 'drop', 'startCharging', 'cancelOrder'],
    },
    faults: [],
  },
  {
    vehicleId: 'XQE201CE-01', name: '前叉 CE 01', machineType: 'XQE201CE', domainId: 'D-F1B',
    agvState: 'work', mode: 'AUTOMATIC', socPercent: 54,
    pose: { mapId: 'F1-B', mapRevision: 'F1-B@12', frameId: 'site', xM: 24.1, yM: 9.4, headingRad: 0 },
    x: 402, y: 120, heading: 0,
    sessionGeneration: 19, observedAt: minutesAgo(0.3), stale: false,
    taskId: 'T-20261218-0009', load: { state: 'EMPTY' },
    dispatchEnabled: true, activeOrder: { orderId: 'ORD-3309', orderUpdateId: 0, lastNodeId: 'F1-B/WAIT-2' },
    capabilities: {
      protocolVersion: 'VDA5050 2.1.0', profileRevision: 'XQE-201CE@1.1.0',
      mapRevisions: ['F1-B@12'],
      actions: ['pick', 'drop', 'startCharging', 'cancelOrder'],
    },
    faults: [],
  },
  {
    vehicleId: 'XNA151-16-02', name: '侧叉 02', machineType: 'XNA151-16', domainId: 'D-F2B',
    agvState: 'offline', mode: 'OFFLINE', socPercent: 12,
    pose: { mapId: 'F2-B', mapRevision: 'F2-B@12', frameId: 'site', xM: 5.0, yM: 2.0, headingRad: 0 },
    x: 812, y: 250, heading: 0,
    sessionGeneration: 8, observedAt: minutesAgo(23), stale: true,
    taskId: null, load: { state: 'UNKNOWN' },
    dispatchEnabled: false, activeOrder: null,
    capabilities: {
      protocolVersion: 'VDA5050 2.1.0', profileRevision: 'XNA-151@1.1.0',
      mapRevisions: ['F2-B@12'],
      actions: ['drop', 'cancelOrder'],
    },
    faults: [{ code: 'DEVICE_OFFLINE', subject: 'connection', message: 'MQTT 连接断开 23 分钟' }],
  },
  {
    vehicleId: 'XS1-02', name: '搬运 02', machineType: 'XS1', domainId: 'D-F1A',
    agvState: 'idle', mode: 'AUTOMATIC', socPercent: 76,
    pose: { mapId: 'F1-A', mapRevision: 'F1-A@31', frameId: 'site', xM: 12.0, yM: 4.0, headingRad: 0 },
    x: 300, y: 120, heading: 0,
    sessionGeneration: 52, observedAt: minutesAgo(0.1), stale: false,
    taskId: null, load: { state: 'EMPTY' },
    dispatchEnabled: true, activeOrder: null,
    capabilities: {
      protocolVersion: 'VDA5050 3.0.1', profileRevision: 'XS1-61@1.1.0',
      mapRevisions: ['F1-A@31'],
      actions: ['pick', 'drop', 'startCharging'],
    },
    faults: [],
  },
  {
    vehicleId: 'XQE201-03', name: '前叉 03', machineType: 'XQE201', domainId: 'D-F2B',
    agvState: 'transition', mode: 'AUTOMATIC', socPercent: 63,
    pose: { mapId: 'F2-B', mapRevision: 'F2-B@12', frameId: 'site', xM: 2.4, yM: 6.8, headingRad: 0 },
    x: 860, y: 300, heading: 0,
    sessionGeneration: 61, observedAt: minutesAgo(0.5), stale: false,
    taskId: null, load: { state: 'EMPTY' },
    dispatchEnabled: false, activeOrder: null,
    capabilities: {
      protocolVersion: 'VDA5050 2.1.0', profileRevision: 'XQE-201@1.1.0',
      mapRevisions: ['F2-B@12'],
      actions: ['pick', 'drop', 'cancelOrder'],
    },
    faults: [],
  },
];

// ---------------------------------------------------------------------------
// 设施（08 §4 外设动作与 Schema ID）
// ---------------------------------------------------------------------------
export const FACILITIES = [
  {
    facilityId: 'GATE-F1-01', kind: 'gate', name: 'F1 入库门', channelId: 'periph-gw-01/ch3',
    status: 'open', statusLabel: '允许通行', lastAckAt: minutesAgo(0.7), stale: false,
    pendingAction: null, occupancy: 'CLEAR', linkedTaskId: null,
    evidence: '门位开到位反馈 + 车辆未占用',
  },
  {
    facilityId: 'LIFT-F1F2-01', kind: 'lift', name: 'F1↔F2 货梯 01', channelId: 'periph-gw-01/ch1',
    status: 'busy', statusLabel: '轿厢占用', lastAckAt: minutesAgo(0.3), stale: false,
    pendingAction: {
      schemaId: 'rcs.lift.request_floor.v1', actionType: 'lift.request_floor',
      params: { targetFloorId: 'F2', handoffId: 'HO-20261218-0042' }, requestedAt: minutesAgo(0.8),
    },
    occupancy: 'OCCUPIED', linkedTaskId: 'T-20261218-0011',
    evidence: '轿厢楼层 F1、允许进入、车辆在轿厢内',
  },
  {
    facilityId: 'LIFT-F1F2-02', kind: 'lift', name: 'F1↔F2 货梯 02', channelId: 'periph-gw-01/ch2',
    status: 'unknown', statusLabel: '状态未知', lastAckAt: minutesAgo(9), stale: true,
    pendingAction: null, occupancy: 'UNKNOWN', linkedTaskId: null,
    evidence: '控制器无心跳，最后可信状态为「空闲」',
  },
  {
    facilityId: 'CONV-F2-01', kind: 'conveyor', name: 'F2 滚筒线 01', channelId: 'periph-gw-02/ch1',
    status: 'ready', statusLabel: '工位就绪', lastAckAt: minutesAgo(0.2), stale: false,
    pendingAction: {
      schemaId: 'rcs.conveyor.request_transfer.v1', actionType: 'conveyor.request_transfer',
      params: { handoverId: 'HO-20261218-0043', loadId: 'TTV7-0001', stationPointId: 'F2-B/CONV-2', direction: 'UNLOAD' },
      requestedAt: minutesAgo(0.5),
    },
    occupancy: 'CLEAR', linkedTaskId: 'T-20261218-0007',
    evidence: '货物传感器无货、缓冲位空闲',
  },
  {
    facilityId: 'CHARGER-A-01', kind: 'charger', name: '充电桩 A-01', channelId: 'periph-gw-02/ch4',
    status: 'charging', statusLabel: '充电中', lastAckAt: minutesAgo(0.4), stale: false,
    pendingAction: null, occupancy: 'OCCUPIED', linkedTaskId: null,
    evidence: '对接确认 + 充电电流 12.4A',
    detail: { sessionId: 'CHG-8821', vehicleId: 'XQE201-02', powerKw: 3.1, quotaKw: 20 },
  },
  {
    facilityId: 'CHARGER-A-02', kind: 'charger', name: '充电桩 A-02', channelId: 'periph-gw-02/ch5',
    status: 'fault', statusLabel: '桩故障', lastAckAt: minutesAgo(31), stale: false,
    pendingAction: null, occupancy: 'CLEAR', linkedTaskId: null,
    evidence: '桩上报 E-104 绝缘故障',
    detail: { sessionId: null, vehicleId: null, powerKw: 0, quotaKw: 20 },
  },
];

// ---------------------------------------------------------------------------
// 任务
// ---------------------------------------------------------------------------
const VERSIONS = {
  releaseId: 'REL-0031', mapRevision: 'F2-B@12', domainRevision: 'D-F2B@3',
  deviceProfileRevision: 'XNA-151@1.1.0', workflowRevision: 'WF-INBOUND@7',
  policyRevision: 'POL-2026.12.1',
};

function step(id, key, iteration, title, state, extra = {}) {
  return { stepId: id, stepKey: key, iteration, title, state, ...extra };
}

export const TASKS = [
  {
    taskId: 'T-20261218-0007', externalTaskId: 'TASK-20261218-0007', sourceId: 'WMS-01', clientId: 'WMS-001',
    batchId: null, priorityClass: 'TASK_PRIORITY_HIGH', taskVersion: 11,
    state: 'TASK_RUNNING', currentStepId: 'STEP-04',
    wmsStatus: { state: 'unload', externalStationCode: 'CONV-02', layer: 2, vehicleId: 'XQE201-01', operationAt: minutesAgo(1.2) },
    reason: null, blockedByTaskIds: [],
    createdAt: minutesAgo(14), updatedAt: minutesAgo(0.4), dueAt: minutesAgo(-26),
    vehicleId: 'XQE201-01', requestedVehicleId: '', machineType: 'XQE201',
    versions: VERSIONS,
    load: { loadId: 'TTV7-0001', loadType: 'TTV7', massKg: 480 },
    program: {
      actions: [
        { type: 'LOAD', externalStationCode: 'PICK-01', layer: 1, state: 'SUCCEEDED' },
        { type: 'UNLOAD', externalStationCode: 'CONV-02', layer: 2, state: 'RUNNING' },
      ],
    },
    steps: [
      step('STEP-01', 'accept', 1, '受理并固化版本组合', 'SUCCEEDED', { startedAt: minutesAgo(14), endedAt: minutesAgo(13.9), evidence: 'SubmitTask 幂等键 WMS-01/TASK-20261218-0007' }),
      step('STEP-02', 'assign', 1, '选车与首段资源授权', 'SUCCEEDED', { startedAt: minutesAgo(13.8), endedAt: minutesAgo(13.5), evidence: 'reservation RES-88213 → ENTER_GRANTED', commandId: 'CMD-9001' }),
      step('STEP-03', 'load', 1, 'PICK-01 取货（节点动作 pick）', 'SUCCEEDED', { startedAt: minutesAgo(11.2), endedAt: minutesAgo(5.4), evidence: 'actionState FINISHED + 载荷 PRESENT', commandId: 'CMD-9002', handoverId: 'HO-20261218-0041' }),
      step('STEP-04', 'move', 1, '跨区行驶至 F2-B 滚筒线', 'RUNNING', { startedAt: minutesAgo(5.1), evidence: '订单 ORD-3301 updateId=1，已释放至 AISLE-6', commandId: 'CMD-9003' }),
      step('STEP-05', 'unload', 1, 'CONV-02 放货与交接', 'WAITING', { commandId: null }),
      step('STEP-06', 'callback', 1, '回传 WMS 状态与交接', 'WAITING', { commandId: null }),
    ],
    commands: [
      { commandId: 'CMD-9001', attemptNo: 1, deviceId: 'XQE201-01', actionType: 'robotOrder', disposition: 'ATTEMPTED', execState: 'EXECUTION_SUCCEEDED', sentAt: minutesAgo(13.5), protocolRef: { protocolVersion: 'VDA 2.1.0', orderId: 'ORD-3301', orderUpdateId: 0 }, evidence: 'actionStates: pick FINISHED' },
      { commandId: 'CMD-9003', attemptNo: 1, deviceId: 'XQE201-01', actionType: 'robotOrder', disposition: 'ATTEMPTED', execState: 'EXECUTION_RUNNING', sentAt: minutesAgo(5.0), protocolRef: { protocolVersion: 'VDA 2.1.0', orderId: 'ORD-3301', orderUpdateId: 1 }, evidence: 'mobileRobotPosition 每 2s 上报' },
    ],
    handovers: [
      { handoverId: 'HO-20261218-0041', stepId: 'STEP-03', loadId: 'TTV7-0001', fromPointId: 'F1-A/PICK-01', toPointId: 'F1-A/PICK-01', outcome: 'CONFIRMED', occurredAt: minutesAgo(5.4), confirmedLoadPointId: 'F1-A/PICK-01' },
    ],
    callbacks: [
      { eventId: 'EVT-7781', taskVersion: 4, type: 'statusChanged', occurredAt: minutesAgo(13.5), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0007-7d21', attempt: 1, isSuccess: true } },
      { eventId: 'EVT-7782', taskVersion: 6, type: 'statusChanged', occurredAt: minutesAgo(11.1), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0007-8a02', attempt: 1, isSuccess: true } },
      { eventId: 'EVT-7783', taskVersion: 8, type: 'handover', occurredAt: minutesAgo(5.4), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0007-9c33', attempt: 1, isSuccess: true } },
      { eventId: 'EVT-7784', taskVersion: 11, type: 'statusChanged', occurredAt: minutesAgo(0.4), delivery: { state: 'RETRY_SCHEDULED', reqId: 'TASK-20261218-0007-a114', attempt: 2, isSuccess: false } },
    ],
    events: [],
  },
  {
    taskId: 'T-20261218-0008', externalTaskId: 'TASK-20261218-0008', sourceId: 'WMS-01', clientId: 'WMS-001',
    batchId: null, priorityClass: 'TASK_PRIORITY_NORMAL', taskVersion: 7,
    state: 'TASK_RECONCILING', currentStepId: 'STEP-04',
    wmsStatus: { state: 'unload', externalStationCode: 'RACK-12', layer: 3, vehicleId: 'XNA151-16-01', operationAt: minutesAgo(6.4) },
    reason: { code: 'RESULT_UNKNOWN', subject: 'CMD-9007', message: '货叉动作已发送但车端未上报完成；会话 generation 77 后状态过期，相关资源保持保护' },
    blockedByTaskIds: [],
    createdAt: minutesAgo(28), updatedAt: minutesAgo(6.2), dueAt: minutesAgo(-4),
    vehicleId: 'XNA151-16-01', requestedVehicleId: 'XNA151-16-01', machineType: 'XNA151-16',
    versions: { ...VERSIONS, deviceProfileRevision: 'XNA-151@1.1.0' },
    load: { loadId: 'TTV7-0004', loadType: 'TTV7', massKg: 520 },
    program: {
      actions: [
        { type: 'LOAD', externalStationCode: 'PICK-04', layer: 1, state: 'SUCCEEDED' },
        { type: 'UNLOAD', externalStationCode: 'RACK-12', layer: 3, state: 'RUNNING' },
      ],
    },
    steps: [
      step('STEP-01', 'accept', 1, '受理并固化版本组合', 'SUCCEEDED', { startedAt: minutesAgo(28), endedAt: minutesAgo(27.9) }),
      step('STEP-02', 'assign', 1, '指定车辆 XNA151-16-01', 'SUCCEEDED', { startedAt: minutesAgo(27.8), endedAt: minutesAgo(27.4), evidence: 'WMS 指定 VehicleId，核心校验车型与能力通过' }),
      step('STEP-03', 'load', 1, 'PICK-04 取货', 'SUCCEEDED', { startedAt: minutesAgo(24), endedAt: minutesAgo(18), evidence: 'drop 动作 + 载荷 PRESENT', handoverId: 'HO-20261218-0040' }),
      step('STEP-04', 'unload', 1, 'RACK-12 放货（货叉侧移）', 'UNKNOWN', { startedAt: minutesAgo(9), evidence: 'actionState UNKNOWN；controlSeq 缺口 3 条', commandId: 'CMD-9007' }),
      step('STEP-05', 'callback', 1, '回传交接结果', 'WAITING', {}),
    ],
    commands: [
      { commandId: 'CMD-9007', attemptNo: 2, deviceId: 'XNA151-16-01', actionType: 'robotAction', disposition: 'RESULT_UNKNOWN', execState: 'EXECUTION_UNKNOWN', sentAt: minutesAgo(9.1), protocolRef: { protocolVersion: 'VDA 2.1.0', orderId: 'ORD-3307', orderUpdateId: 0, actionId: 'ACT-5512' }, evidence: 'QueryExecution 返回 UNKNOWN，最后一次可信位姿 6 分钟前' },
      { commandId: 'CMD-9006', attemptNo: 1, deviceId: 'XNA151-16-01', actionType: 'robotAction', disposition: 'REJECTED_BEFORE_SEND', execState: 'EXECUTION_CONFIRMED_NOT_EXECUTED', sentAt: minutesAgo(10.6), protocolRef: { actionId: 'ACT-5511' }, evidence: '能力校验失败：侧移高度参数超范围' },
    ],
    handovers: [
      { handoverId: 'HO-20261218-0040', stepId: 'STEP-03', loadId: 'TTV7-0004', fromPointId: 'F1-A/PICK-04', toPointId: 'F1-A/PICK-04', outcome: 'CONFIRMED', occurredAt: minutesAgo(18), confirmedLoadPointId: 'F1-A/PICK-04' },
      { handoverId: 'HO-20261218-0044', stepId: 'STEP-04', loadId: 'TTV7-0004', fromPointId: 'F1-A/RACK-12', toPointId: 'F1-A/RACK-12', outcome: 'NEEDS_RECONCILIATION', occurredAt: minutesAgo(6.6), reason: { code: 'RESULT_UNKNOWN', subject: 'CMD-9007', message: '车端未回报货叉到位' } },
    ],
    callbacks: [
      { eventId: 'EVT-7790', taskVersion: 5, type: 'statusChanged', occurredAt: minutesAgo(18), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0008-1a02', attempt: 1, isSuccess: true } },
      { eventId: 'EVT-7791', taskVersion: 7, type: 'statusChanged', occurredAt: minutesAgo(6.4), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0008-2b31', attempt: 1, isSuccess: true } },
    ],
    events: [],
  },
  {
    taskId: 'T-20261218-0009', externalTaskId: 'TASK-20261218-0009', sourceId: 'WMS-02', clientId: 'WMS-002',
    batchId: 'B-20261218-0002', priorityClass: 'TASK_PRIORITY_NORMAL', taskVersion: 5,
    state: 'TASK_RUNNING', currentStepId: 'STEP-03',
    wmsStatus: { state: 'load', externalStationCode: 'PICK-02', layer: 1, vehicleId: 'XQE201CE-01', operationAt: minutesAgo(2.1) },
    reason: null, blockedByTaskIds: [],
    createdAt: minutesAgo(9), updatedAt: minutesAgo(0.6), dueAt: minutesAgo(-40),
    vehicleId: 'XQE201CE-01', requestedVehicleId: 'XQE201CE-01', machineType: 'XQE201CE',
    versions: { ...VERSIONS, deviceProfileRevision: 'XQE-201CE@1.1.0' },
    load: { loadId: 'TTV7-0007', loadType: 'TTV7', massKg: 300 },
    program: { actions: [{ type: 'LOAD', externalStationCode: 'PICK-02', layer: 1, state: 'RUNNING' }, { type: 'UNLOAD', externalStationCode: 'CONV-01', layer: 1, state: 'WAITING' }] },
    steps: [
      step('STEP-01', 'accept', 1, '受理并固化版本组合', 'SUCCEEDED', { startedAt: minutesAgo(9), endedAt: minutesAgo(8.9) }),
      step('STEP-02', 'assign', 1, '选车 XQE201CE-01', 'SUCCEEDED', { startedAt: minutesAgo(8.8), endedAt: minutesAgo(8.5) }),
      step('STEP-03', 'load', 1, 'PICK-02 取货', 'RUNNING', { startedAt: minutesAgo(2.1), commandId: 'CMD-9011' }),
      step('STEP-04', 'move', 1, '行驶至 CONV-01', 'WAITING', {}),
      step('STEP-05', 'unload', 1, 'CONV-01 放货', 'WAITING', {}),
    ],
    commands: [{ commandId: 'CMD-9011', attemptNo: 1, deviceId: 'XQE201CE-01', actionType: 'robotOrder', disposition: 'ATTEMPTED', execState: 'EXECUTION_RUNNING', sentAt: minutesAgo(2.0), protocolRef: { orderId: 'ORD-3309', orderUpdateId: 0 }, evidence: 'actionStates: pick RUNNING' }],
    handovers: [], callbacks: [], events: [],
  },
  {
    taskId: 'T-20261218-0010', externalTaskId: 'TASK-20261218-0010', sourceId: 'WMS-01', clientId: 'WMS-001',
    batchId: null, priorityClass: 'TASK_PRIORITY_LOW', taskVersion: 2,
    state: 'TASK_WAITING_DEPENDENCY', currentStepId: 'STEP-01',
    wmsStatus: { state: 'wait', externalStationCode: null, layer: null, vehicleId: null, operationAt: minutesAgo(7.2) },
    reason: { code: 'WAITING_DEPENDENCY', subject: 'T-20261218-0007', message: '等待前驱任务完成：同库区双深位取货' },
    blockedByTaskIds: ['T-20261218-0007'],
    createdAt: minutesAgo(7.2), updatedAt: minutesAgo(7.2), dueAt: minutesAgo(-70),
    vehicleId: null, requestedVehicleId: '', machineType: '',
    versions: VERSIONS,
    load: { loadId: 'TTV7-0011', loadType: 'TTV7', massKg: 420 },
    program: { actions: [{ type: 'LOAD', externalStationCode: 'PICK-05', layer: 2, state: 'WAITING' }, { type: 'UNLOAD', externalStationCode: 'DROP-03', layer: 1, state: 'WAITING' }] },
    steps: [
      step('STEP-01', 'accept', 1, '受理并校验依赖图', 'SUCCEEDED', { startedAt: minutesAgo(7.2), endedAt: minutesAgo(7.1) }),
      step('STEP-02', 'wait-dependency', 1, '等待前驱任务', 'RUNNING', { startedAt: minutesAgo(7.1) }),
      step('STEP-03', 'assign', 1, '选车与资源授权', 'WAITING', {}),
    ],
    commands: [], handovers: [], callbacks: [], events: [],
  },
  {
    taskId: 'T-20261218-0011', externalTaskId: 'TASK-20261218-0011', sourceId: 'WMS-01', clientId: 'WMS-001',
    batchId: null, priorityClass: 'TASK_PRIORITY_NORMAL', taskVersion: 6,
    state: 'TASK_PAUSED', currentStepId: 'STEP-03',
    wmsStatus: { state: 'dispatch', externalStationCode: 'LIFT-IN', layer: 1, vehicleId: 'XQE201-03', operationAt: minutesAgo(3.4) },
    reason: { code: 'FACILITY_FROZEN', subject: 'LIFT-F1F2-02', message: '电梯 02 状态未知，跨层通道冻结；任务在合法等待点暂停' },
    blockedByTaskIds: [],
    createdAt: minutesAgo(19), updatedAt: minutesAgo(3.2), dueAt: minutesAgo(-15),
    vehicleId: 'XQE201-03', requestedVehicleId: '', machineType: 'XQE201',
    versions: VERSIONS,
    load: { loadId: 'TTV7-0019', loadType: 'TTV7', massKg: 610 },
    program: { actions: [{ type: 'LOAD', externalStationCode: 'PICK-07', layer: 1, state: 'SUCCEEDED' }, { type: 'UNLOAD', externalStationCode: 'F2B-04', layer: 2, state: 'WAITING' }] },
    steps: [
      step('STEP-01', 'accept', 1, '受理并固化版本组合', 'SUCCEEDED', { startedAt: minutesAgo(19), endedAt: minutesAgo(18.9) }),
      step('STEP-02', 'load', 1, 'PICK-07 取货', 'SUCCEEDED', { startedAt: minutesAgo(15), endedAt: minutesAgo(9), handoverId: 'HO-20261218-0038' }),
      step('STEP-03', 'lift', 1, '电梯跨层（F1→F2）', 'PAUSED', { startedAt: minutesAgo(4.4), evidence: 'LIFT-F1F2-02 无心跳，暂停在 F1-A/LIFT-WAIT-2' }),
      step('STEP-04', 'unload', 1, 'F2B-04 放货', 'WAITING', {}),
    ],
    commands: [{ commandId: 'CMD-9015', attemptNo: 1, deviceId: 'LIFT-F1F2-02', actionType: 'peripheralAction', disposition: 'REJECTED_BEFORE_SEND', execState: 'EXECUTION_CONFIRMED_NOT_EXECUTED', sentAt: minutesAgo(4.5), protocolRef: { peripheralRequestId: 'PR-2210' }, evidence: '设备状态过期，CheckCommandPermit 未通过' }],
    handovers: [{ handoverId: 'HO-20261218-0038', stepId: 'STEP-02', loadId: 'TTV7-0019', fromPointId: 'F1-A/PICK-07', toPointId: 'F1-A/PICK-07', outcome: 'CONFIRMED', occurredAt: minutesAgo(9), confirmedLoadPointId: 'F1-A/PICK-07' }],
    callbacks: [{ eventId: 'EVT-7795', taskVersion: 6, type: 'statusChanged', occurredAt: minutesAgo(3.4), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0011-4c02', attempt: 1, isSuccess: true } }],
    events: [],
  },
  {
    taskId: 'T-20261218-0004', externalTaskId: 'TASK-20261218-0004', sourceId: 'WMS-02', clientId: 'WMS-002',
    batchId: 'B-20261218-0001', priorityClass: 'TASK_PRIORITY_NORMAL', taskVersion: 12,
    state: 'TASK_SUCCEEDED', currentStepId: 'STEP-06',
    wmsStatus: { state: 'finished', externalStationCode: 'DROP-01', layer: 1, vehicleId: 'XS1-02', operationAt: minutesAgo(21) },
    reason: null, blockedByTaskIds: [],
    createdAt: minutesAgo(42), updatedAt: minutesAgo(21), dueAt: minutesAgo(18),
    vehicleId: 'XS1-02', requestedVehicleId: '', machineType: 'XS1',
    versions: { ...VERSIONS, workflowRevision: 'WF-OUTBOUND@4' },
    load: { loadId: 'TTV7-0021', loadType: 'TTV7', massKg: 260 },
    program: { actions: [{ type: 'LOAD', externalStationCode: 'PICK-08', layer: 1, state: 'SUCCEEDED' }, { type: 'UNLOAD', externalStationCode: 'DROP-01', layer: 1, state: 'SUCCEEDED' }] },
    steps: [
      step('STEP-01', 'accept', 1, '受理并固化版本组合', 'SUCCEEDED', { startedAt: minutesAgo(42), endedAt: minutesAgo(41.9) }),
      step('STEP-02', 'assign', 1, '选车 XS1-02', 'SUCCEEDED', { startedAt: minutesAgo(41.8), endedAt: minutesAgo(41.5) }),
      step('STEP-03', 'load', 1, 'PICK-08 取货', 'SUCCEEDED', { startedAt: minutesAgo(38), endedAt: minutesAgo(32), handoverId: 'HO-20261218-0031' }),
      step('STEP-04', 'move', 1, '行驶至 DROP-01', 'SUCCEEDED', { startedAt: minutesAgo(31), endedAt: minutesAgo(25) }),
      step('STEP-05', 'unload', 1, 'DROP-01 放货', 'SUCCEEDED', { startedAt: minutesAgo(24), endedAt: minutesAgo(21.4), handoverId: 'HO-20261218-0032' }),
      step('STEP-06', 'callback', 1, '回传 finished', 'SUCCEEDED', { startedAt: minutesAgo(21.3), endedAt: minutesAgo(21), evidence: 'IsSuccess:true, attempt 1' }),
    ],
    commands: [], handovers: [
      { handoverId: 'HO-20261218-0031', stepId: 'STEP-03', loadId: 'TTV7-0021', fromPointId: 'F1-B/PICK-08', toPointId: 'F1-B/PICK-08', outcome: 'CONFIRMED', occurredAt: minutesAgo(32), confirmedLoadPointId: 'F1-B/PICK-08' },
      { handoverId: 'HO-20261218-0032', stepId: 'STEP-05', loadId: 'TTV7-0021', fromPointId: 'F1-B/DROP-01', toPointId: 'F1-B/DROP-01', outcome: 'CONFIRMED', occurredAt: minutesAgo(21.4), confirmedLoadPointId: 'F1-B/DROP-01' },
    ],
    callbacks: [
      { eventId: 'EVT-7760', taskVersion: 9, type: 'handover', occurredAt: minutesAgo(21.4), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0004-0f01', attempt: 1, isSuccess: true } },
      { eventId: 'EVT-7761', taskVersion: 12, type: 'statusChanged', occurredAt: minutesAgo(21), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0004-1a02', attempt: 1, isSuccess: true } },
    ],
    events: [],
  },
  {
    taskId: 'T-20261218-0002', externalTaskId: 'TASK-20261218-0002', sourceId: 'WMS-01', clientId: 'WMS-001',
    batchId: null, priorityClass: 'TASK_PRIORITY_NONE', taskVersion: 2,
    state: 'TASK_ACCEPTED', currentStepId: 'STEP-01',
    wmsStatus: { state: 'wait', externalStationCode: null, layer: null, vehicleId: null, operationAt: minutesAgo(35) },
    reason: { code: 'PRIORITY_NONE', subject: 'TASK-20261218-0002', message: 'V2.13 优先级 none：保持 wait，不进入可分配队列' },
    blockedByTaskIds: [],
    createdAt: minutesAgo(35), updatedAt: minutesAgo(35), dueAt: null,
    vehicleId: null, requestedVehicleId: '', machineType: '',
    versions: VERSIONS,
    load: { loadId: 'TTV7-0031', loadType: 'TTV7', massKg: 180 },
    program: { actions: [{ type: 'LOAD', externalStationCode: 'PICK-03', layer: 1, state: 'WAITING' }, { type: 'UNLOAD', externalStationCode: 'DROP-02', layer: 1, state: 'WAITING' }] },
    steps: [step('STEP-01', 'accept', 1, '受理，优先级 none 暂缓', 'SUCCEEDED', { startedAt: minutesAgo(35), endedAt: minutesAgo(35) }), step('STEP-02', 'assign', 1, '等待可执行优先级', 'WAITING', {})],
    commands: [], handovers: [], callbacks: [], events: [],
  },
];

// ---------------------------------------------------------------------------
// 告警（06 §3 信号类别；无后端聚合接口，纯模拟）
// ---------------------------------------------------------------------------
export const ALARMS = [
  {
    alarmId: 'ALM-20261218-0031', severity: 'critical', category: 'device',
    objectType: 'vehicle', objectId: 'XNA151-16-01',
    title: '车辆货叉动作结果未知，任务已进入对账',
    detail: 'CMD-9007 外发后未收到完成回执，controlSeq 缺口 3 条；车辆状态已过期 6 分钟。',
    startedAt: minutesAgo(6.2), status: 'active', owner: '当班调度',
    impact: { tasks: ['T-20261218-0008'], resources: ['F1-A/RACK-12', 'NARROW-01'], zones: 'F1-A 库区 RACK-12 周边' },
    suggestion: '先 QueryExecution 取车端证据，再决定继续/补偿；无法核对时发起人工接管。',
    link: '#/tasks/T-20261218-0008',
  },
  {
    alarmId: 'ALM-20261218-0030', severity: 'major', category: 'device',
    objectType: 'facility', objectId: 'LIFT-F1F2-02',
    title: '电梯 02 控制器心跳丢失，跨层通道冻结',
    detail: '最后可信状态 9 分钟前；受影响任务已在合法等待点暂停，通道资源转 UNKNOWN。',
    startedAt: minutesAgo(9), status: 'acked', owner: '运维值班', ackBy: 'ops-zhang',
    impact: { tasks: ['T-20261218-0011'], resources: ['LIFT-F1F2-02'], zones: 'F1↔F2 跨层通道' },
    suggestion: '核对控制器供电与网关通道；恢复后按现场证据重新授权，不自动释放。',
    link: '#/fleet/facilities',
  },
  {
    alarmId: 'ALM-20261218-0029', severity: 'major', category: 'callback',
    objectType: 'outbox', objectId: 'WMS-01',
    title: 'WMS-01 回传重试 2 次，积压 4 条',
    detail: 'Dest WMS-01 pending=4，review=1，最老积压 84s；HTTP 200 但 IsSuccess=false 1 条。',
    startedAt: minutesAgo(4.5), status: 'active', owner: '运维值班',
    impact: { tasks: ['T-20261218-0007'], resources: [], zones: 'WMS 回调链路' },
    suggestion: '查看回调报文与 WMS 侧业务拒因；必要时转待修复并对账。',
    link: '#/wms',
  },
  {
    alarmId: 'ALM-20261218-0028', severity: 'minor', category: 'resource',
    objectType: 'resource', objectId: 'NARROW-01',
    title: '窄道 NARROW-01 存在待核对占用',
    detail: '旧版车辆进入窄道后失联，容量 1 的冲突组保留保护，新任务等待。',
    startedAt: minutesAgo(12), status: 'active', owner: '当班调度',
    impact: { tasks: ['T-20261218-0012', 'T-20261218-0013'], resources: ['NARROW-01'], zones: 'F1-A ↔ F1-B 连接' },
    suggestion: '现场确认窄道清空后解除冻结；期间新任务绕行支线。',
    link: '#/alarms',
  },
  {
    alarmId: 'ALM-20261218-0027', severity: 'minor', category: 'dispatch',
    objectType: 'domain', objectId: 'D-F2B',
    title: 'D-F2B 派发暂停（等电梯）',
    detail: '域内 2 台车，1 条任务等待跨层交接；域状态 frozen，dispatchEpoch 39。',
    startedAt: minutesAgo(15), status: 'resolved', owner: '当班调度', resolvedAt: minutesAgo(2),
    impact: { tasks: ['T-20261218-0011'], resources: ['LIFT-F1F2-01'], zones: 'F2 B 区' },
    suggestion: '—',
    link: '#/fleet/vehicles',
  },
];

// ---------------------------------------------------------------------------
// 地图草稿与发布
// ---------------------------------------------------------------------------
export const DRAFTS = [
  {
    draftId: 'D-0042', draftRevision: 12, baseReleaseId: 'REL-0031',
    author: 'admin-li', updatedAt: minutesAgo(26), title: 'F2-B 滚筒线工位补齐',
    documents: [
      { documentId: 'map/F2-B', type: 'map', title: '地图 F2-B', meta: 'F2 / B 区 / 域 D-F2B' },
      { documentId: 'device-profile/XNA-151', type: 'deviceProfile', title: '车型配置 XNA151-16', meta: 'VDA5050 2.1.0' },
      { documentId: 'workflow/WF-INBOUND', type: 'workflow', title: '流程 WF-INBOUND v7', meta: 'Lua ABI 1' },
      { documentId: 'strategy/POL-2026.12', type: 'strategy', title: '策略组合 POL-2026.12', meta: 'assignment/route/traffic/charging' },
    ],
    issues: [
      { severity: 'SEVERITY_BLOCKING', code: 'MAP_005', subject: 'map/F2-B · CONN-F2B-01 · connections[0].toNodeId', message: '跨层连接缺目标侧合法等待点：F2-B/CONV-2 未配置落点等待位', documentId: 'map/F2-B', objectId: 'CONN-F2B-01', fieldPath: 'connections[0].toNodeId', fixable: true, fix: '补建 F2-B/WAIT-CONV-2 并设为落点等待位' },
      { severity: 'SEVERITY_BLOCKING', code: 'MAP_011', subject: 'map/F2-B · STATION-DUP · externalStations[3].layer', message: '工位键重复：sourceId=WMS-01 / CONV-02 / layer=2 映射到两个点位', documentId: 'map/F2-B', objectId: 'STATION-DUP', fieldPath: 'externalStations[3].layer', fixable: true, fix: '删除重复绑定，保留 CONV-2 映射' },
      { severity: 'SEVERITY_WARNING', code: 'MAP_020', subject: 'strategy/POL-2026.12 · charging.rolling · parameters.reserveThreshold', message: '充电保留阈值 18% 高于站点默认 15%，请确认现场电量策略', documentId: 'strategy/POL-2026.12', objectId: 'charging.rolling', fieldPath: 'parameters.reserveThreshold', fixable: false },
    ],
    validatedRevision: 11,
    validationState: 'failed',
    source: 'editor',
  },
  {
    draftId: 'D-0041', draftRevision: 4, baseReleaseId: 'REL-0030',
    author: 'admin-li', updatedAt: minutesAgo(180), title: 'F1-A 窄道冲突组调整',
    documents: [
      { documentId: 'map/F1-A', type: 'map', title: '地图 F1-A', meta: 'F1 / A 区 / 域 D-F1A' },
      { documentId: 'device-profile/XQE-201', type: 'deviceProfile', title: '车型配置 XQE201', meta: 'VDA5050 2.1.0' },
    ],
    issues: [
      { severity: 'SEVERITY_WARNING', code: 'MAP_031', subject: 'map/F1-A · NARROW-01 · conflictGroups[2].capacity', message: '冲突组容量由 1 调整为 2，涉及在途车辆与旧版共用账本', documentId: 'map/F1-A', objectId: 'NARROW-01', fieldPath: 'conflictGroups[2].capacity', fixable: false },
    ],
    validatedRevision: 4,
    validationState: 'passed',
    source: 'import',
  },
];

// 布局结果接收（POST /api/v1/warehouse/layouts/generate，rcs-map 提供）：
// 外部布局服务 → 草稿；工作台只做可观测与失败重试提示，不在此编辑布局。
export const LAYOUT_RECEIPTS = [
  {
    requestId: 'LYT-20261218-0007', mapGroupId: 'F2-B', hash: 'sha256:9f2c…71ab',
    receivedAt: minutesAgo(58), result: 'ACCEPTED', draftId: 'D-0042', draftRevision: 12,
    formatVersion: 'v1', error: null,
  },
  {
    requestId: 'LYT-20261218-0006', mapGroupId: 'F2-B', hash: 'sha256:31d0…ee42',
    receivedAt: minutesAgo(63), result: 'REJECTED', draftId: null, draftRevision: null,
    formatVersion: 'v2', error: 'DOCUMENT_SCHEMA_TOO_NEW：formatVersion=v2 高于本站支持的 v1',
  },
  {
    requestId: 'LYT-20261218-0005', mapGroupId: 'F1-B', hash: 'sha256:4a0c…11ee',
    receivedAt: minutesAgo(240), result: 'FAILED', draftId: null, draftRevision: null,
    formatVersion: 'v1', error: '依赖不可用：rcs-map 在接收窗口内重启，布局未落草稿；可重试',
  },
];

export const RELEASES = [
  {
    activationId: 'ACT-20261218-0003', releaseId: 'REL-0031', state: 'ACTIVE',
    requestedAt: minutesAgo(95), operator: 'admin-li', note: 'F2-B 库位映射修正',
    draftId: 'D-0039', draftRevision: 8, activeActivationId: null,
    issues: [],
    artifacts: [
      { artifactId: 'art-map-f2b-31', contentType: 'application/x-protobuf', sizeBytes: 184_320, sha256: '9f2c…71ab' },
      { artifactId: 'art-policy-31', contentType: 'application/x-protobuf', sizeBytes: 2_048, sha256: '31d0…ee42' },
    ],
  },
  {
    activationId: 'ACT-20261217-0002', releaseId: 'REL-0030', state: 'SUPERSEDED',
    requestedAt: minutesAgo(1_440), operator: 'admin-li', note: 'F1-A 主干限速',
    draftId: 'D-0038', draftRevision: 5, activeActivationId: 'ACT-20261218-0003',
    issues: [], artifacts: [],
  },
  {
    activationId: 'ACT-20261216-0001', releaseId: 'REL-0029', state: 'SUPERSEDED',
    requestedAt: minutesAgo(2_880), operator: 'admin-wang', note: '首版上线',
    draftId: 'D-0037', draftRevision: 3, activeActivationId: 'ACT-20261217-0002',
    issues: [], artifacts: [],
  },
  {
    activationId: 'ACT-20261218-0004', releaseId: 'REL-0032', state: 'REJECTED',
    requestedAt: minutesAgo(48), operator: 'admin-li', note: '导入布局后直接发布（被核心拒绝）',
    draftId: 'D-0040', draftRevision: 2, activeActivationId: 'ACT-20261218-0003',
    issues: [
      { severity: 'SEVERITY_BLOCKING', code: 'DRAIN_TASK_ACTIVE', subject: 'T-20261218-0007', message: '在途任务仍绑定旧激活版本，需等待到达交接边界或完成', documentId: null, objectId: 'T-20261218-0007', fieldPath: null },
      { severity: 'SEVERITY_BLOCKING', code: 'DOCUMENT_SCHEMA_TOO_NEW', subject: 'map/F2-B', message: '文档 formatVersion=v2 高于本站支持的 v1', documentId: 'map/F2-B', objectId: 'F2-B', fieldPath: 'formatVersion' },
      { severity: 'SEVERITY_WARNING', code: 'POLICY_VERSION_CONFLICT', subject: 'strategy/POL-2026.12', message: '策略文档修订落后于当前激活版本，已按当前版本继续校验', documentId: 'strategy/POL-2026.12', objectId: 'POL-2026.12', fieldPath: 'revision' },
    ],
    artifacts: [],
  },
];

// ---------------------------------------------------------------------------
// 策略与参数（参数键取自 rcs-runtime/internal/core/policy/config.go）
// ---------------------------------------------------------------------------
export const POLICIES = [
  {
    kind: 'assignment', label: '任务分配', policyId: 'batch.mincost', implementationVersion: '1.0',
    interfaceVersion: '1', enabled: true,
    fallbackPolicyId: 'baseline.greedy', fallbackImplementationVersion: '1.0',
    params: { maxCandidatesPerTask: 8, priorityWeight: 1.0, deadlineWeight: 1.6, congestionWeight: 0.8, energyWeight: 0.4 },
    defs: [
      { key: 'maxCandidatesPerTask', label: '每任务候选车辆上限', type: 'int', min: 1, max: 64, help: '≥1；候选越多计算越重' },
      { key: 'priorityWeight', label: '优先级权重', type: 'float', min: 0, max: 10, step: 0.1 },
      { key: 'deadlineWeight', label: '截止/逾期权重', type: 'float', min: 0, max: 10, step: 0.1 },
      { key: 'congestionWeight', label: '拥堵权重', type: 'float', min: 0, max: 10, step: 0.1 },
      { key: 'energyWeight', label: '耗电权重', type: 'float', min: 0, max: 10, step: 0.1 },
    ],
  },
  {
    kind: 'route', label: '路径规划', policyId: 'route.astar', implementationVersion: '1.0',
    interfaceVersion: '1', enabled: true,
    fallbackPolicyId: 'baseline.dijkstra', fallbackImplementationVersion: '1.0',
    params: {}, defs: [],
    note: '当前实现无可调参数；切换主实现即切换算法，回退基线由核心在停用时自动接管。',
  },
  {
    kind: 'traffic', label: '交通管制', policyId: 'traffic.window', implementationVersion: '1.0',
    interfaceVersion: '1', enabled: true,
    fallbackPolicyId: 'baseline.sequential', fallbackImplementationVersion: '1.0',
    params: {}, defs: [],
    note: '时间窗策略；容量与冲突组由发布的地图文档定义，不在策略内配置。',
  },
  {
    kind: 'charging', label: '智能充电', policyId: 'charging.rolling', implementationVersion: '1.0',
    interfaceVersion: '1', enabled: true,
    fallbackPolicyId: 'baseline.fixed', fallbackImplementationVersion: '1.0',
    params: { reserveThreshold: 18, idleThreshold: 60, leaveTarget: 90, minChargeTimeSec: 600, energyPerTask: 5, predictionError: 1, predictionWindowSec: 1800 },
    defs: [
      { key: 'reserveThreshold', label: '电量保护阈值', type: 'float', min: 0, max: 100, step: 1, unit: '%', help: '≤ idleThreshold' },
      { key: 'idleThreshold', label: '空闲补电阈值', type: 'float', min: 0, max: 100, step: 1, unit: '%' },
      { key: 'leaveTarget', label: '离桩目标电量', type: 'float', min: 0, max: 100, step: 1, unit: '%' },
      { key: 'minChargeTimeSec', label: '最短充电时长', type: 'int', min: 0, max: 7200, step: 60, unit: 's' },
      { key: 'energyPerTask', label: '单任务估算耗电', type: 'float', min: 0, max: 100, step: 0.5, unit: '%' },
      { key: 'predictionError', label: '预测误差修正', type: 'float', min: 0, max: 20, step: 0.5, unit: '%' },
      { key: 'predictionWindowSec', label: '预测窗口', type: 'int', min: 60, max: 7200, step: 60, unit: 's' },
    ],
  },
];

// ---------------------------------------------------------------------------
// 审计（audit_log 字段）与 WMS 对接
// ---------------------------------------------------------------------------
export const AUDIT = [
  { auditId: 'A-9012', requestId: '8f21c4d0a1', principalId: 'admin:li', action: 'release.activate', objectKey: 'ACT-20261218-0003', result: 'ok', occurredAt: minutesAgo(95), detail: 'releaseId=REL-0031 draft=D-0039@8' },
  { auditId: 'A-9011', requestId: '7a02bb31c9', principalId: 'admin:li', action: 'admin.access', objectKey: '/api/v1/sites/SITE-SZ-01/releases', result: 'ok', occurredAt: minutesAgo(96) },
  { auditId: 'A-9010', requestId: '61de77aa02', principalId: 'wms:WMS-001', action: 'task.submit', objectKey: 'T-20261218-0007', result: 'ok', occurredAt: minutesAgo(14) },
  { auditId: 'A-9009', requestId: '5c11ab902e', principalId: 'wms:WMS-002', action: 'task.submit', objectKey: 'T-20261218-0009', result: 'ok', occurredAt: minutesAgo(9) },
  { auditId: 'A-9008', requestId: '4be9012cd7', principalId: 'admin:unknown', action: 'admin.access', objectKey: '/api/v1/sites/SITE-SZ-02/map-drafts', result: 'denied:SITE_ACCESS_DENIED', occurredAt: minutesAgo(120), detail: '路径站点与网关站点不符' },
  { auditId: 'A-9007', requestId: '3ad7710bb1', principalId: 'wms:WMS-001', action: 'task.control', objectKey: 'T-20261218-0002', result: 'error:INVALID_REQUEST', occurredAt: minutesAgo(150), detail: 'Priority=none 调整被拒（WAIT_ONLY 条件不满足）' },
];

export const WMS_CLIENTS = [
  { clientId: 'WMS-001', sourceId: 'WMS-01', name: '立体库 WMS', routes: { publish: { ok: 412, fail: 2, lastAt: minutesAgo(0.6) }, cancel: { ok: 9, fail: 1, lastAt: minutesAgo(22) }, status: { ok: 188, fail: 0, lastAt: minutesAgo(0.2) }, priority: { ok: 3, fail: 0, lastAt: minutesAgo(70) }, clear: { ok: 0, fail: 0, lastAt: null } } },
  { clientId: 'WMS-002', sourceId: 'WMS-02', name: '产线 WMS', routes: { publish: { ok: 137, fail: 0, lastAt: minutesAgo(1.4) }, cancel: { ok: 4, fail: 0, lastAt: minutesAgo(40) }, status: { ok: 76, fail: 1, lastAt: minutesAgo(3) }, priority: { ok: 0, fail: 0, lastAt: null }, clear: { ok: 0, fail: 0, lastAt: null } } },
];

export const WMS_SAMPLES = {
  publish: {
    method: 'POST', path: '/ep/rcs/v2.0/task', status: '现有',
    body: {
      ReqId: 'REQ-017', ClientId: 'WMS-01', ReqTime: '2026-12-18T14:30:00',
      Data: {
        Id: 'TASK-017', Priority: 'normal', VehicleId: null, MachineType: null,
        Tasks: [
          { Type: 'load', Station: 'PICK-01', Layer: 1 },
          { Type: 'unload', Station: 'CONV-02', Layer: 2 },
        ],
      },
    },
  },
  cancel: {
    method: 'POST', path: '/ep/rcs/v2.0/task/cancel', status: '现有',
    body: { ReqId: 'REQ-018', ClientId: 'WMS-01', ReqTime: '2026-12-18T14:31:00', Data: { Id: 'TASK-017' } },
  },
  status: {
    method: 'POST', path: '/ep/rcs/v2.0/task/status', status: '现有',
    body: { ReqId: 'REQ-019', ClientId: 'WMS-01', ReqTime: '2026-12-18T14:32:00', Data: { Id: 'TASK-017' } },
  },
  priority: {
    method: 'POST', path: '/ep/rcs/v2.0/task/priority', status: '现有（可选，站点开关）',
    body: { ReqId: 'REQ-020', ClientId: 'WMS-01', ReqTime: '2026-12-18T14:33:00', Data: { Id: 'TASK-017', Priority: 'high' } },
  },
  clear: {
    method: 'POST', path: '/ep/rcs/v2.0/task/clear', status: '现有（可选，慎用）',
    body: { ReqId: 'REQ-021', ClientId: 'WMS-01', ReqTime: '2026-12-18T14:34:00', Data: { Id: 'TASK-017' } },
  },
  callback: {
    method: 'POST', path: 'WMS /external/v2.0/task/status（RCS → WMS）', status: '现有（Outbox 工作者）',
    body: {
      ReqId: 'TASK-017-d0488ddf21424750', ClientId: '300001', ReqTime: '2026-12-18T14:32:07',
      Data: { Id: 'TASK-017', Status: 'finished', Station: 'CONV-02', Layer: 2, VehicleId: 'XQE201-01', OpTime: '2026-12-18T14:32:07' },
    },
  },
  resource: {
    method: 'POST', path: 'WMS /external/v2.0/resource/ctrl（RCS → WMS）', status: '现有（可选）',
    body: {
      ReqId: 'TASK-017-7c11aa02', ClientId: '300001', ReqTime: '2026-12-18T14:32:08',
      Data: { Operator: 'rcs', ResType: 'location', ResId: 'WH2F-001-02', Params: { Action: 'occupied' } },
    },
  },
};

export const WMS_ERRORS = [
  { code: 0, name: 'codeOK', desc: '成功', http: '200 · IsSuccess=true' },
  { code: 1, name: 'codeInvalidRequest', desc: '报文格式或业务输入错误', http: '400（入口）/ 200 + IsSuccess=false（业务）' },
  { code: 2, name: 'codeSiteAccessDenied', desc: '未登记客户端或站点拒绝', http: '403' },
  { code: 3, name: 'codeTaskNotFound', desc: '任务不存在', http: '200 + IsSuccess=false' },
  { code: 4, name: 'codeBusinessRejected', desc: '状态冲突或业务拒绝', http: '200 + IsSuccess=false' },
  { code: 5, name: 'codeDependencyUnavail', desc: '依赖服务不可用', http: '503' },
  { code: 6, name: 'codeFeatureDisabled', desc: '可选功能未启用', http: '200 + IsSuccess=false' },
];

export const CALLBACK_FEED = [
  { eventId: 'EVT-7784', taskId: 'T-20261218-0007', externalTaskId: 'TASK-20261218-0007', type: 'statusChanged', attempt: 2, state: 'RETRY_SCHEDULED', sandbox: 'HTTP 200 / IsSuccess=false', at: minutesAgo(0.4) },
  { eventId: 'EVT-7783', taskId: 'T-20261218-0007', externalTaskId: 'TASK-20261218-0007', type: 'handover', attempt: 1, state: 'DELIVERED', sandbox: 'HTTP 200 / IsSuccess=true', at: minutesAgo(5.4) },
  { eventId: 'EVT-7791', taskId: 'T-20261218-0008', externalTaskId: 'TASK-20261218-0008', type: 'statusChanged', attempt: 1, state: 'DELIVERED', sandbox: 'HTTP 200 / IsSuccess=true', at: minutesAgo(6.4) },
  { eventId: 'EVT-7790', taskId: 'T-20261218-0008', externalTaskId: 'TASK-20261218-0008', type: 'statusChanged', attempt: 1, state: 'DELIVERED', sandbox: 'HTTP 200 / IsSuccess=true', at: minutesAgo(18) },
  { eventId: 'EVT-7761', taskId: 'T-20261218-0004', externalTaskId: 'TASK-20261218-0004', type: 'statusChanged', attempt: 1, state: 'DELIVERED', sandbox: 'HTTP 200 / IsSuccess=true', at: minutesAgo(21) },
  { eventId: 'EVT-7759', taskId: 'T-20261218-0004', externalTaskId: 'TASK-20261218-0004', type: 'resourceControl', attempt: 1, state: 'DELIVERED', sandbox: 'HTTP 200 / IsSuccess=true', at: minutesAgo(21.2) },
];

export const TAKEOVERS = [
  {
    takeoverId: 'TK-20261218-0002', scopeType: 'facility', scopeId: 'LIFT-F1F2-02',
    reason: '电梯 02 控制器失联，跨层通道人工接管并等待现场核对',
    state: 'ACTIVE', requestedBy: 'dispatcher-chen', requestedAt: minutesAgo(8),
    fieldOperator: 'field-liu', fieldConfirmedAt: minutesAgo(7.2),
    closedAt: null, result: null,
    affectedTasks: ['T-20261218-0011'], frozenResources: ['LIFT-F1F2-02'],
    evidence: { mode: 'MANUAL', pose: 'F1-A / LIFT-WAIT-2 @ (24.0, 10.2)', load: 'PRESENT / TTV7-0019', activeOrder: '—', command: 'CMD-9015 未发送（设备状态过期）' },
  },
  {
    takeoverId: 'TK-20261218-0001', scopeType: 'area', scopeId: 'F1-B / NARROW-01',
    reason: '窄道积水，现场清理需 20 分钟',
    state: 'CLOSED', requestedBy: 'dispatcher-chen', requestedAt: minutesAgo(190),
    fieldOperator: 'field-liu', fieldConfirmedAt: minutesAgo(188),
    closedAt: minutesAgo(150), result: 'CONTINUE',
    affectedTasks: ['T-20261218-0006'], frozenResources: ['NARROW-01'],
    evidence: { mode: 'MANUAL', pose: 'F1-B @ (10.2, 4.4)', load: 'EMPTY', activeOrder: '—', command: '—' },
  },
];

// ---------------------------------------------------------------------------
// 站点地图模型（用于 SVG 渲染；仅原型示意，不代表真实地图数据）
// ---------------------------------------------------------------------------
export const MAP_MODEL = {
  frameId: 'site',
  floors: [
    { floorId: 'F1', label: 'F1 一层', maps: ['F1-A', 'F1-B'] },
    { floorId: 'F2', label: 'F2 二层', maps: ['F2-B'] },
  ],
  lanes: [
    // 横向主通道
    { from: [110, 118], to: [800, 118], cls: 'main' },
    { from: [110, 238], to: [800, 238], cls: 'main' },
    { from: [110, 358], to: [800, 358], cls: 'main' },
    { from: [140, 452], to: [780, 452], cls: 'main' },
    // 纵向连接
    { from: [110, 118], to: [110, 452], cls: 'main' },
    { from: [300, 118], to: [300, 358], cls: 'branch' },
    { from: [470, 118], to: [470, 452], cls: 'branch' },
    { from: [640, 118], to: [640, 452], cls: 'branch' },
    { from: [800, 118], to: [800, 452], cls: 'main' },
    // 支线进库区
    { from: [300, 238], to: [380, 238], cls: 'branch' },
    { from: [470, 358], to: [560, 358], cls: 'branch' },
    { from: [640, 238], to: [720, 238], cls: 'branch' },
    { from: [200, 452], to: [200, 490], cls: 'branch' },
    // F2 跨层/电梯区
    { from: [800, 238], to: [880, 238], cls: 'main' },
    { from: [880, 238], to: [880, 330], cls: 'main' },
    { from: [880, 330], to: [800, 330], cls: 'main' },
  ],
  racks: [
    { x: 132, y: 140, w: 150, h: 22 }, { x: 132, y: 182, w: 150, h: 22 },
    { x: 320, y: 140, w: 132, h: 22 }, { x: 320, y: 182, w: 132, h: 22 },
    { x: 490, y: 140, w: 132, h: 22 }, { x: 490, y: 182, w: 132, h: 22 },
    { x: 660, y: 140, w: 120, h: 22 }, { x: 660, y: 182, w: 120, h: 22 },
    { x: 132, y: 262, w: 150, h: 22 }, { x: 132, y: 304, w: 150, h: 22 },
    { x: 320, y: 262, w: 132, h: 22 }, { x: 320, y: 304, w: 132, h: 22 },
    { x: 490, y: 262, w: 132, h: 22 }, { x: 490, y: 304, w: 132, h: 22 },
    { x: 660, y: 262, w: 120, h: 22 }, { x: 660, y: 304, w: 120, h: 22 },
    { x: 220, y: 380, w: 170, h: 20 }, { x: 500, y: 380, w: 170, h: 20 },
  ],
  stations: [
    { id: 'PICK-01', x: 380, y: 238, type: 'station', label: 'PICK-01' },
    { id: 'PICK-02', x: 560, y: 358, type: 'station', label: 'PICK-02' },
    { id: 'PICK-04', x: 470, y: 452, type: 'station', label: 'PICK-04' },
    { id: 'CONV-02', x: 720, y: 238, type: 'station', label: 'CONV-02' },
    { id: 'CONV-01', x: 200, y: 490, type: 'station', label: 'CONV-01' },
    { id: 'WAIT-1', x: 300, y: 118, type: 'wait', label: 'WAIT-1' },
    { id: 'WAIT-2', x: 800, y: 330, type: 'wait', label: 'WAIT-2' },
  ],
  facilities: [
    { id: 'GATE-F1-01', x: 110, y: 118, kind: 'gate', label: '门 01' },
    { id: 'LIFT-F1F2-01', x: 880, y: 238, kind: 'lift', label: '电梯 01' },
    { id: 'LIFT-F1F2-02', x: 880, y: 330, kind: 'lift', label: '电梯 02' },
    { id: 'CHARGER-A-01', x: 110, y: 400, kind: 'charger', label: '充电 A-01' },
    { id: 'CHARGER-A-02', x: 110, y: 440, kind: 'charger', label: '充电 A-02' },
  ],
  zones: [
    { id: 'F2-B', x: 820, y: 200, w: 160, h: 165, label: 'F2-B（二层，经电梯）', tone: 'violet' },
    { id: 'NARROW-01', x: 455, y: 396, w: 30, h: 16, label: 'NARROW-01', tone: 'danger', frozen: true },
  ],
};

export { minutesAgo };
