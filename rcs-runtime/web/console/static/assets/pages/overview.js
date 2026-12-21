// 总览 · 实时态势（只读）：数据来自 rcs-api 现有运维路由 /ops/status 与 /ops/outbox-backlog。
//
// 设计说明 §3.1 的 9 个 KPI 中，能由现有接口支撑的为任务计数、冻结资源、激活版本与
// 回传积压；车辆在线、卡住交接等无聚合出口，页面显式标注而不是编造数字。

import { api } from '../api.js';
import { setHealth } from '../state.js';
import {
  pageHead, card, kpi, table, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge,
} from '../ui.js';

export const meta = {
  group: '态势',
  title: '总览 · 实时态势',
  subtitle: '一屏判断「能否正常跑、哪里堵住、下一步点哪儿」；KPI 仅统计现有接口可得的字段。',
  perm: 'dashboard.read',
  needsCreds: true,
};

// fmtAge 把毫秒积压龄期格式化为可读文本。
function fmtAge(ms) {
  if (ms == null) return '—';
  const s = Math.round(Number(ms) / 1000);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m${s % 60}s`;
  return `${Math.floor(s / 3600)}h${Math.floor((s % 3600) / 60)}m`;
}

export function render() {
  return `
    ${pageHead(meta.title, meta.subtitle, '<button class="btn sm" data-reload>刷新</button>')}
    <div data-page-slot>${loadingState('正在读取运行状态…')}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/status', note: '依赖可达性 + 核心业务健康投影（GetBusinessHealth）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压：未确认/待修复/最老龄期/按目的端' },
      { status: 'grpc', path: 'OpsStatus.GetBusinessHealth / GetOutboxBacklog', note: '浏览器不可直连，以上两条为 rcs-api 代理' },
      { status: 'grpc', path: 'RobotAdapter.GetDeviceState', note: '车辆位姿与设备快照仅内部 gRPC' },
      { status: 'none', path: '车辆/设施列表、实时推送、资源与交接聚合', note: '无列表/订阅接口，本版不展示编造数据' },
    ], { note: 'KPI 口径：任务计数与激活版本来自 GetBusinessHealth；回传积压来自 GetOutboxBacklog。' })}`;
}

// kpiSection 由业务健康投影生成 KPI 卡。
function kpiSection(status) {
  const h = status.health || {};
  const cards = [
    kpi({ label: '活动任务', value: h.activeTasks ?? '—', meta: '非终态任务数' }),
    kpi({ label: '等待中', value: h.waitingTasks ?? '—', meta: '等依赖 / 待调度', tone: (h.waitingTasks || 0) > 5 ? 'warn' : '' }),
    kpi({ label: '执行中', value: h.runningTasks ?? '—', meta: '已分配并运行' }),
    kpi({ label: '失败', value: h.failedTasks ?? '—', meta: '需人工关注', tone: (h.failedTasks || 0) > 0 ? 'danger' : 'ok' }),
    kpi({ label: '冻结资源', value: h.frozenResources ?? '—', meta: '保护中的资源数', tone: (h.frozenResources || 0) > 0 ? 'warn' : '' }),
    kpi({ label: '回传未确认', value: h.outboxPending ?? '—', meta: 'Outbox 待确认事件', tone: (h.outboxPending || 0) > 0 ? 'warn' : '' }),
    kpi({ label: '激活版本', value: h.activationId || '—', meta: h.activationState ? `状态 ${h.activationState}` : '版本状态未知', small: true }),
  ];
  return `<div class="grid kpi">${cards.join('')}</div>`;
}

// depsSection 渲染依赖可达性表。
function depsSection(status) {
  const deps = status.dependencies || [];
  if (!deps.length) {
    return notice('warn', '依赖探测结果为空', 'rcs-api 未返回 dependencies 字段，可能是版本不一致或核心未配置。');
  }
  const body = table({
    compact: true,
    columns: [
      { label: '依赖', key: 'name', render: (d) => `<span class="mono">${esc(d.name)}</span>` },
      { label: '可达', render: (d) => (d.reachable ? badge('可达', 'ok') : badge('不可达', 'danger')) },
      { label: '往返时延', cls: 'num', render: (d) => `${esc(d.latencyMs ?? '—')} ms` },
    ],
    rows: deps,
  });
  const bad = deps.filter((d) => !d.reachable);
  return `${bad.length ? notice('danger', `${bad.length} 项依赖不可达`, '调度闭环可能已受影响；请到「系统与权限 · 服务健康」查看明细。') + '<div class="mt10"></div>' : ''}
    ${card({ title: '依赖链路', hint: '业务错误（如 NotFound）也视为链路可达', body, flush: true })}`;
}

// backlogSection 渲染回传积压（含按目的端明细）。
function backlogSection(backlog) {
  const rows = backlog.destinations || [];
  const body = table({
    compact: true,
    columns: [
      { label: '目的端', key: 'destinationId', render: (b) => `<span class="mono">${esc(b.destinationId)}</span>` },
      { label: '未确认', cls: 'num', render: (b) => esc(b.pending ?? 0) },
      { label: '待修复', cls: 'num', render: (b) => esc(b.review ?? 0) },
      { label: '最老积压', cls: 'num', render: (b) => esc(fmtAge(b.oldestAgeMs)) },
    ],
    rows,
    empty: '当前无回传积压',
    emptyDesc: 'Outbox 无未确认或待修复事件；若刚发布任务，稍后再刷新。',
  });
  const head = `<div class="row mb10" style="gap:18px">
      <span class="small">未确认 <b class="mono">${esc(backlog.totalPending ?? 0)}</b></span>
      <span class="small">待修复 <b class="mono">${esc(backlog.totalReview ?? 0)}</b></span>
      <span class="small">最老 <b class="mono">${esc(fmtAge(backlog.oldestAgeMs))}</b></span>
      <span class="spacer"></span>
      <a href="#/wms/outbox" class="small">查看回传处置 →</a>
    </div>`;
  return card({ title: '回传积压', hint: '按目的端统计（GetOutboxBacklog）', body: `${head}${body}` });
}

// renderLive 组装成功态：KPI + 依赖 + 积压 + 无接口提示。
function renderLive(status, backlog, backlogErr) {
  return `
    ${sourceBanner('live', 'KPI 与依赖来自 GET /ops/status，回传积压来自 GET /ops/outbox-backlog。')}
    <div class="mt14">${kpiSection(status)}</div>
    <div class="grid two mt14">
      ${depsSection(status)}
      ${backlogErr ? card({ title: '回传积压', body: errorState(backlogErr) }) : backlogSection(backlog)}
    </div>
    <div class="mt14">
      ${notice('', '本页未覆盖的态势项',
        '跨域交接、告警 Top4 仍无查询出口；车辆位姿/门禁见 <a href="#/fleet/vehicles">资产监控 · 车辆</a>，'
        + '设施/资源/等待图见 <a href="#/fleet/resources">资源与交通</a>，生产控制面见 '
        + '<a href="#/system/takeover">系统 · 站点接管</a>。'
        + '派发门禁的「申请重新评估」属写操作，V1.1 只读版不提供（任务详情页签同样置灰）。')}
    </div>`;
}

export async function mount(root) {
  const slot = root.querySelector('[data-page-slot]');
  const reload = () => mount(root);

  const reloadBtn = root.querySelector('[data-reload]');
  if (reloadBtn) reloadBtn.addEventListener('click', reload);

  slot.innerHTML = loadingState('正在读取 /ops/status 与 /ops/outbox-backlog…');
  const [statusRes, backlogRes] = await Promise.allSettled([api.opsStatus(), api.outboxBacklog()]);

  if (statusRes.status === 'rejected') {
    slot.innerHTML = `<div class="card"><div class="card-body">${errorState(statusRes.reason, '运行状态读取失败，KPI 与依赖不可用')}</div></div>`;
    bindRetry(slot, reload);
    return;
  }
  const status = statusRes.value;
  setHealth({ health: status.health || null, deps: status.dependencies || [] });
  const backlog = backlogRes.status === 'fulfilled' ? backlogRes.value : null;
  if (backlog) setHealth({ outbox: backlog });
  slot.innerHTML = renderLive(status, backlog, backlogRes.status === 'rejected' ? backlogRes.reason : null);
  bindRetry(slot, reload);
}
