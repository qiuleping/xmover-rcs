// 角色、权限码与导航配置（对应设计说明 §5；Q10 口径：站点级 + 动作级，
// 区域级数据过滤本版不做，但保留 scopeType/scopeId 字段供后续契约使用）。
//
// 重要：这里的权限收敛只作用于前端展示（按钮/导航），服务端按 console_grants 判定，
// 界面在角色切换处常驻该说明，避免误判。页面闸以服务端结果为准的页面（如 D18 六视图）
// 直接看 401/403/200，不因本地角色预设而拦截（见 pages/system.js 的 permFor）。

export const PERMISSIONS = [
  { code: 'dashboard.read', label: '总览查看' },
  { code: 'task.read', label: '任务查看' },
  { code: 'task.control', label: '任务控制' },
  { code: 'task.archive', label: '任务归档' },
  { code: 'fleet.read', label: '车辆/设施查看' },
  { code: 'fleet.control', label: '设施控制' },
  { code: 'map.read', label: '地图查看' },
  { code: 'map.edit', label: '地图编辑' },
  { code: 'map.publish', label: '地图发布' },
  { code: 'map.rollback', label: '地图回退' },
  { code: 'policy.read', label: '策略查看' },
  { code: 'policy.publish', label: '策略发布' },
  { code: 'alarm.read', label: '告警查看' },
  { code: 'alarm.ack', label: '告警确认' },
  { code: 'takeover.request', label: '发起接管' },
  { code: 'takeover.confirm', label: '现场确认' },
  { code: 'report.read', label: '报表查看' },
  { code: 'ops.read', label: '运维查看' },
  { code: 'outbox.retry', label: '回传重投' },
  { code: 'ops.diagnostics', label: '诊断查询' },
  { code: 'audit.read', label: '审计查看' },
  { code: 'system.read', label: '系统查看' },
  { code: 'system.manage', label: '系统管理' },
  // 22 契约 §3.2 动作码：控制台处置的动作级授权键（与 06 §3 的能力并列，不互相包含）。
  { code: 'callback.read', label: '回传事件查看' },
  { code: 'callback.resend', label: '回传单条重投（含预览）' },
  { code: 'evidence.read', label: '证据与交接查看' },
  { code: 'evidence.export', label: '证据导出' },
  { code: 'dispatch.reevaluate', label: '派发门禁申请复核' },
  { code: 'dispatch.reevaluation.read', label: '派发门禁复核查看' },
  // D23/D24 任务处置六细码（PR #70，与 rcs-core 的 console_grants 行同名）。
  // task.control 保留为粗粒度兜底，实际判定用下面六个细码。
  { code: 'task.cancel', label: '取消任务' },
  { code: 'task.pause', label: '暂停任务' },
  { code: 'task.resume', label: '恢复任务' },
  { code: 'task.reassign', label: '腿级改派' },
  { code: 'takeover.create', label: '创建接管工单' },
  { code: 'takeover.confirm', label: '接管现场确认' },
  { code: 'takeover.recover', label: '接管强制恢复' },
];

const ALL = PERMISSIONS.map((p) => p.code);

// scopeType/scopeId 为 Q10 预留：本期只有 site，区域级过滤不实现。
export const ROLES = [
  {
    roleId: 'dispatcher',
    name: '调度员',
    desc: '当班调度：查看态势、控制任务、发起接管',
    scopeType: 'site',
    scopeId: '',
    // system.read 是 22-1 §9.1 的页面闸：授予调度员，服务端返回 200 并对敏感字段打码
    // （system.read.sensitive 仍只授予运维），本地预设不得把调度员排除在六视图之外。
    perms: ['dashboard.read', 'task.read', 'task.control', 'fleet.read', 'map.read',
      'alarm.read', 'alarm.ack', 'takeover.request', 'report.read', 'ops.read',
      'system.read',
      'callback.read', 'evidence.read', 'dispatch.reevaluate', 'dispatch.reevaluation.read',
      // D23/D24：调度员执行四个任务动作并创建常规接管；强制接管仍需现场负责人确认。
      'task.cancel', 'task.pause', 'task.resume', 'task.reassign', 'takeover.create'],
  },
  {
    roleId: 'ops',
    name: '运维',
    desc: '运维值班：链路与服务健康、诊断、回传积压、设备门禁',
    scopeType: 'site',
    scopeId: '',
    perms: ['dashboard.read', 'task.read', 'fleet.read', 'fleet.control', 'map.read',
      'alarm.read', 'alarm.ack', 'ops.read', 'outbox.retry', 'ops.diagnostics',
      'audit.read', 'report.read', 'system.read',
      'callback.read', 'callback.resend', 'evidence.read', 'evidence.export', 'dispatch.reevaluation.read'],
  },
  {
    roleId: 'field',
    name: '现场负责人',
    desc: '现场处置：确认接管、模式与载荷核对、恢复确认',
    scopeType: 'area',
    scopeId: 'F1-B',
    // 现场负责人已含 takeover.confirm：它既是 V1.1 的粗粒度码，也是 D23/D24 的细码。
    perms: ['dashboard.read', 'task.read', 'fleet.read', 'alarm.read',
      'takeover.request', 'takeover.confirm', 'evidence.read', 'dispatch.reevaluation.read'],
  },
  {
    roleId: 'admin',
    name: '管理员',
    desc: '站点管理员：地图发布/回退、策略发布、权限与审计',
    scopeType: 'site',
    scopeId: '',
    perms: ALL,
  },
  {
    roleId: 'viewer',
    name: '只读访客',
    desc: '评审/审计只读',
    scopeType: 'site',
    scopeId: '',
    perms: ['dashboard.read', 'task.read', 'fleet.read', 'map.read', 'policy.read',
      'alarm.read', 'report.read', 'system.read',
      'callback.read', 'evidence.read', 'dispatch.reevaluation.read'],
  },
];

// 导航分组与页面权限：perm 缺省表示只做骨架、无数据依赖。
export const NAV = [
  {
    group: '态势',
    items: [{ key: 'overview', label: '总览 · 实时态势', hash: '#/overview', perm: 'dashboard.read' }],
  },
  {
    group: '运营',
    items: [
      { key: 'tasks', label: '任务管理', hash: '#/tasks', perm: 'task.read', badge: 'task' },
      { key: 'wms', label: 'WMS 接入与回传', hash: '#/wms', perm: 'ops.read', badge: 'outbox' },
      { key: 'alarms', label: '告警与事件', hash: '#/alarms', perm: 'alarm.read', badge: 'alarm' },
      { key: 'takeover', label: '人工接管', hash: '#/takeover', perm: 'takeover.request', badge: 'takeover' },
    ],
  },
  {
    group: '资产',
    items: [
      { key: 'fleet/vehicles', label: '车辆监控', hash: '#/fleet/vehicles', perm: 'fleet.read' },
      { key: 'fleet/facilities', label: '设施监控', hash: '#/fleet/facilities', perm: 'fleet.read' },
      { key: 'fleet/resources', label: '资源与交通', hash: '#/fleet/resources', perm: 'fleet.read' },
    ],
  },
  {
    group: '配置',
    items: [
      { key: 'maps', label: '地图与版本发布', hash: '#/maps', perm: 'map.read' },
      { key: 'policy', label: '调度策略与参数', hash: '#/policy', perm: 'policy.read' },
    ],
  },
  {
    group: '治理',
    items: [
      { key: 'reports', label: '报表与统计', hash: '#/reports', perm: 'report.read' },
      { key: 'system', label: '系统与权限', hash: '#/system', perm: 'system.read' },
    ],
  },
];

// role() 返回当前角色对象（未匹配时回退调度员）。
export function roleById(roleId) {
  return ROLES.find((r) => r.roleId === roleId) || ROLES[0];
}

// can 判断角色是否具备权限码。
export function can(role, perm) {
  return !perm || role.perms.includes(perm);
}

// permLabel 返回权限码的可读名称（按钮提示用）。
export function permLabel(perm) {
  return (PERMISSIONS.find((p) => p.code === perm) || {}).label || perm;
}
