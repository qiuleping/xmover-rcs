// WMS 接入与回传：只读骨架 + Q9 单条重投交互留桩。
//
// 现有 HTTP：V2.13 五条入站路由（仅 WMS 入口，控制台不得调用）与 /ops/outbox-backlog 聚合。
// 回传事件明细、原始报文、重投/标记已处理均无 HTTP 出口（设计说明 §7.1 第 12 条），
// 因此明细用原型样本兜底；Q9 已定稿，重投交互完整但接口留桩。

import { api } from '../api.js';
import { OUTBOX_EVENTS } from '../fixtures.js';
import { openOutboxRetry } from '../actions.js';
import { role } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, outcomeBadge, emptyState, jsonBlock, openDrawer,
} from '../ui.js';
import { maskObject } from '../masking.js';

export const meta = {
  group: '运营',
  title: 'WMS 接入与回传',
  subtitle: '对接自检、回传积压与单条重投（Q9）；重投接口尚未落地，本版只做交互与契约展示。',
  perm: 'ops.read',
  mock: true,
};

const TABS = [
  { key: 'inbound', label: '接入自检' },
  { key: 'outbox', label: '回传处置' },
  { key: 'config', label: '接入配置' },
];

function tabLink(key) {
  return `#/wms/${key}`;
}

function fmtAge(ms) {
  if (ms == null) return '—';
  const s = Math.round(Number(ms) / 1000);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m${s % 60}s`;
  return `${Math.floor(s / 3600)}h${Math.floor((s % 3600) / 60)}m`;
}

function inboundTab() {
  const routes = [
    { method: 'POST', path: '/ep/rcs/v2.0/task', note: '发布任务（SubmitTask）' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/cancel', note: '取消（固定 WAIT_ONLY）' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/status', note: '状态查询' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/priority', note: '改优先级（可选开关）' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/clear', note: '清除/归档（可选开关，仅终态）' },
  ];
  const body = table({
    compact: true,
    columns: [
      { label: '方法', render: (r) => `<span class="mono tiny">${esc(r.method)}</span>` },
      { label: '路径', render: (r) => `<span class="mono tiny">${esc(r.path)}</span>` },
      { label: '说明', cls: 'tiny', key: 'note' },
      { label: '控制台可用性', render: () => badge('仅 WMS 入口 · 不得调用', 'violet') },
    ],
    rows: routes,
  });
  return `
    ${notice('warn', '入站路由属 WMS 专用入口', '五条 V2.13 路由的审计主体是 <span class="mono">ClientId</span>，条件固定为 <span class="mono">WAIT_ONLY</span> / <span class="mono">ARCHIVE</span>；控制台不得复用，控制台动作走 Q11 管理路由（接口待接入）。')}
    <div class="mt14">${card({ title: '入站路由（rcs-api 现有）', body, flush: true })}</div>
    <div class="mt14">${card({
      title: '客户端登记与接入自检',
      hint: '无读取接口',
      body: emptyState('接入自检项无法读取',
        '客户端登记（RCS_WMS_CLIENT_ID）、来源地址、时区、回调端点、去重保留期均只存在于进程环境变量，'
        + '没有 HTTP 读取出口（§7.1 第 14 条）；本页不臆造配置值。',
        '<a class="btn sm" href="#/system/services">查看依赖与健康</a>'),
    })}</div>`;
}

function eventsTable() {
  const r = role();
  const retryOk = can(r, 'outbox.retry');
  const rows = OUTBOX_EVENTS.map((e) => `<tr>
    <td><div class="mono">${esc(e.eventId)}</div><div class="tiny muted-2 mono">${esc(e.taskId)}</div></td>
    <td class="tiny">${esc(e.destinationId)}</td>
    <td class="tiny">${esc(e.type)}</td>
    <td>${outcomeBadge(e.state)}</td>
    <td class="num">${esc(e.attempt)}</td>
    <td class="tiny mono">${esc(e.reqId)}</td>
    <td class="tiny">${esc(e.error || '—')}</td>
    <td class="nowrap">
      <button class="btn sm ghost" data-view="${esc(e.eventId)}">原报文</button>
      <button class="btn sm" data-retry-evt="${esc(e.eventId)}"
        ${retryOk ? '' : 'disabled title="需要权限码 outbox.retry"'}>重投<span class="stub">待接入</span></button>
    </td>
  </tr>`).join('');
  return `<div class="table-wrap"><table class="data">
    <thead><tr><th>事件 / 任务</th><th>目的端</th><th>类型</th><th>状态</th><th>尝试</th><th>ReqId</th><th>最近错误</th><th>操作</th></tr></thead>
    <tbody>${rows}</tbody></table></div>`;
}

function outboxTab() {
  return `
    ${notice('', 'Q9 口径：待修复支持单条重投',
      '必填原因 → 二次确认 → 写审计 → 复用原 <span class="mono">ReqId</span> / <span class="mono">ReqTime</span> / 原报文；'
      + '重投接口（<span class="mono">POST /outbox/{eventId}/retry</span>）尚未落地，本页提交后只展示契约草案。')}
    <div class="mt14" data-backlog>${loadingState('正在读取回传积压…')}</div>
    <div class="mt14">${card({
      title: '回传事件明细',
      hint: '明细接口待建 · 原型兜底样本',
      body: `${eventsTable()}<div class="tiny muted-2" style="padding:8px 4px">原始报文在抽屉中展示，Token/载具号按 Q11 展示层脱敏。</div>`,
      flush: true,
    })}</div>`;
}

function configTab() {
  const rows = [
    ['sourceAddress', '来源地址白名单'], ['timezone', '站点时区'], ['callbackEndpoint', '回传回调端点'],
    ['dedupeRetentionDays', '去重保留期（天）'], ['features', '可选开关（priority/clear/resourceCtrl）'],
  ];
  return `
    ${notice('warn', '接入配置无读取接口', '以下字段属于 §7.1 第 14 条「WMS 接入配置」缺口；页面只列出需要的字段名，不显示任何推测值。')}
    <div class="mt14">${card({
      title: '接入配置字段（待建只读接口）',
      body: table({
        compact: true,
        columns: [
          { label: '字段', render: (r) => `<span class="mono tiny">${esc(r[0])}</span>` },
          { label: '含义', render: (r) => esc(r[1]) },
          { label: '现状', render: () => '<span class="tag-none">无后端支撑</span>' },
        ],
        rows,
      }),
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '回传通道',
      hint: 'Outbox 工作者配置为启动参数',
      body: kv([
        ['状态回传', '<span class="mono tiny">WMS /external/v2.0/task/status</span>'],
        ['资源回传', '<span class="mono tiny">WMS /external/v2.0/resource/ctrl</span>（EnableResourceCtrl）'],
        ['调用凭据', 'RCS 身份 ClientId（回调），与入站 ClientId 分离'],
      ]),
    })}</div>`;
}

export function render(ctx) {
  const sub = ctx.sub || 'inbound';
  const actions = `<a class="btn sm ${sub === 'inbound' ? 'primary' : ''}" href="${tabLink('inbound')}">接入自检</a>
    <a class="btn sm ${sub === 'outbox' ? 'primary' : ''}" href="${tabLink('outbox')}">回传处置</a>
    <a class="btn sm ${sub === 'config' ? 'primary' : ''}" href="${tabLink('config')}">接入配置</a>`;
  const body = sub === 'outbox' ? outboxTab() : sub === 'config' ? configTab() : inboundTab();
  return `
    ${pageHead(meta.title, meta.subtitle, actions)}
    ${sub === 'outbox' ? sourceBanner('mock', '积压聚合来自 /ops/outbox-backlog（真实）；事件明细为原型兜底。') : ''}
    <div class="mt14">${body}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压聚合（真实读取）' },
      { status: 'existing', path: 'POST /ep/rcs/v2.0/task*', note: '五条入站路由；仅 WMS 入口，控制台不得调用' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/outbox/events', note: '回传事件明细/原始报文待建，本页为原型兜底' },
      { status: 'doc', path: 'POST /api/v1/sites/{siteId}/outbox/{eventId}/retry', note: 'Q9 已定稿（原因必填/二次确认/审计/复用原 ReqId），后端未实现' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/wms/sources', note: '接入配置只读接口待建' },
    ], { note: '回传通道本身在 Outbox 工作者内实现，浏览器不直连 WMS。' })}`;
}

export async function mount(root, ctx) {
  if ((ctx.sub || 'inbound') !== 'outbox') return;
  const slot = root.querySelector('[data-backlog]');
  const reload = () => mount(root, ctx);

  const load = async () => {
    slot.innerHTML = loadingState('正在读取 /ops/outbox-backlog…');
    try {
      const backlog = await api.outboxBacklog();
      const rows = (backlog.destinations || []).map((d) => ({
        ...d,
      }));
      slot.innerHTML = card({
        title: '回传积压（真实接口）',
        hint: 'GET /ops/outbox-backlog',
        body: `<div class="row mb10" style="gap:18px">
            <span class="small">未确认 <b class="mono">${esc(backlog.totalPending ?? 0)}</b></span>
            <span class="small">待修复 <b class="mono">${esc(backlog.totalReview ?? 0)}</b></span>
            <span class="small">最老积压 <b class="mono">${esc(fmtAge(backlog.oldestAgeMs))}</b></span>
          </div>
          ${table({
            compact: true,
            columns: [
              { label: '目的端', key: 'destinationId', render: (b) => `<span class="mono">${esc(b.destinationId)}</span>` },
              { label: '未确认', cls: 'num', render: (b) => esc(b.pending ?? 0) },
              { label: '待修复', cls: 'num', render: (b) => esc(b.review ?? 0) },
              { label: '最老积压', cls: 'num', render: (b) => esc(fmtAge(b.oldestAgeMs)) },
            ],
            rows,
            empty: '当前无回传积压',
            emptyDesc: 'Outbox 无未确认或待修复事件。',
          })}`,
      });
    } catch (err) {
      slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '回传积压读取失败')}</div></div>`;
      bindRetry(slot, load);
    }
  };
  await load();

  // 事件行交互：原报文抽屉与 Q9 重投。
  root.addEventListener('click', (e) => {
    const viewBtn = e.target.closest('[data-view]');
    if (viewBtn) {
      const evt = OUTBOX_EVENTS.find((x) => x.eventId === viewBtn.getAttribute('data-view'));
      if (!evt) return;
      openDrawer({
        title: `原始报文 · ${evt.eventId}`,
        body: `${notice('', '只读 · Q11 展示层脱敏', `目的端 ${esc(evt.destinationId)} · 尝试 ${esc(evt.attempt)} · ReqId <span class="mono">${esc(evt.reqId)}</span>`)}
          <div class="mt10">${jsonBlock(maskObject(evt.payload), { label: 'V2.13 原始报文（PascalCase，已脱敏）' })}</div>
          <div class="mt14 tiny muted">重投时复用该 ReqId / ReqTime / 报文原文，服务端按原请求号幂等受理。</div>`,
      });
      return;
    }
    const retryBtn = e.target.closest('[data-retry-evt]');
    if (retryBtn) {
      const evt = OUTBOX_EVENTS.find((x) => x.eventId === retryBtn.getAttribute('data-retry-evt'));
      if (evt) openOutboxRetry(evt);
    }
  });
}
