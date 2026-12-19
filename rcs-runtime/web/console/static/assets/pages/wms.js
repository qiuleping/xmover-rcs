// WMS 接入与回传：只读骨架 + Q9 单条重投（预览 → 原因 → 二次确认 → 提交留桩）。
//
// 契约（22 §4/§5）：GET .../callback-events 列表、GET .../callback-events/{eventId} 详情、
// POST .../callback-events/{eventId}/resend-preview 预览、POST .../resend 提交（202）。
// 动作码：callback.read / callback.resend。接口未上线前用契约桩数据并标注「接口待接入」。

import { api } from '../api.js';
import { CALLBACK_EVENTS, CALLBACK_EVENT_DETAILS } from '../fixtures.js';
import { openCallbackResend } from '../actions.js';
import { role } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, emptyState, jsonBlock, openDrawer,
} from '../ui.js';
import { maskObject } from '../masking.js';

export const meta = {
  group: '运营',
  title: 'WMS 接入与回传',
  subtitle: '对接自检、回传事件与单条重投；重投接口尚未上线，本版按 22 契约做交互并留桩。',
  perm: 'ops.read',
  mock: true,
};

const TABS = [
  { key: 'inbound', label: '接入自检' },
  { key: 'outbox', label: '回传处置' },
  { key: 'config', label: '接入配置' },
];

function fmtAge(ms) {
  if (ms == null) return '—';
  const s = Math.round(Number(ms) / 1000);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m${s % 60}s`;
  return `${Math.floor(s / 3600)}h${Math.floor((s % 3600) / 60)}m`;
}

// statusTone 按契约状态机给回传状态上色。
function statusTone(status) {
  return {
    PENDING: 'info', CLAIMED: 'violet', NEEDS_REVIEW: 'danger', DELIVERED: 'ok',
  }[status] || '';
}

function inboundTab() {
  const routes = [
    { method: 'POST', path: '/ep/rcs/v2.0/task', note: '发布任务（SubmitTask）' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/cancel', note: '取消（固定 WAIT_ONLY）' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/status', note: '状态查询' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/priority', note: '改优先级（可选开关）' },
    { method: 'POST', path: '/ep/rcs/v2.0/task/clear', note: '清除/归档（可选开关，仅终态）' },
  ];
  return `
    ${notice('warn', '入站路由属 WMS 专用入口', '五条 V2.13 路由的审计主体是 <span class="mono">ClientId</span>，条件固定为 <span class="mono">WAIT_ONLY</span> / <span class="mono">ARCHIVE</span>；控制台不得复用。')}
    <div class="mt14">${card({
      title: '入站路由（rcs-api 现有）',
      body: table({
        compact: true,
        columns: [
          { label: '方法', render: (r) => `<span class="mono tiny">${esc(r.method)}</span>` },
          { label: '路径', render: (r) => `<span class="mono tiny">${esc(r.path)}</span>` },
          { label: '说明', cls: 'tiny', key: 'note' },
          { label: '控制台可用性', render: () => badge('仅 WMS 入口 · 不得调用', 'violet') },
        ],
        rows: routes,
      }),
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '客户端登记与接入自检',
      hint: '无读取接口',
      body: emptyState('接入自检项无法读取',
        '客户端登记（RCS_WMS_CLIENT_ID）、来源地址、时区、回调端点、去重保留期只存在于进程环境变量，'
        + '没有 HTTP 读取出口（设计说明 §7.1 第 14 条）；本页不臆造配置值。',
        '<a class="btn sm" href="#/system/services">查看依赖与健康</a>'),
    })}</div>`;
}

function eventsTable() {
  const resendOk = can(role(), 'callback.resend');
  const rows = CALLBACK_EVENTS.map((e) => `<tr>
    <td><div class="mono">${esc(e.eventId)}</div><div class="tiny muted-2 mono">${esc(e.taskId)}</div></td>
    <td class="tiny">${esc(e.destinationId)}</td>
    <td class="tiny">${esc(e.eventType)}</td>
    <td>${badge(e.status, statusTone(e.status))}</td>
    <td class="num">${esc(e.deliveryAttempt)}</td>
    <td class="num">${esc(e.manualResendCount)}</td>
    <td class="mono tiny">${esc(e.reqId)}</td>
    <td class="tiny">${esc(e.lastErrorCode || '—')}</td>
    <td class="nowrap">
      <button class="btn sm ghost" data-view="${esc(e.eventId)}">详情</button>
      <button class="btn sm" data-resend="${esc(e.eventId)}"
        ${resendOk && e.status !== 'DELIVERED' ? '' : `disabled title="${resendOk ? 'DELIVERED 为终态，不可重投' : '需要动作码 callback.resend'}"`}>重投<span class="stub">待接入</span></button>
    </td>
  </tr>`).join('');
  return `<div class="table-wrap"><table class="data">
    <thead><tr><th>事件 / 任务</th><th>目的端</th><th>类型</th><th>状态</th><th>投递尝试</th><th>人工重投</th><th>ReqId</th><th>最近错误码</th><th>操作</th></tr></thead>
    <tbody>${rows}</tbody></table></div>`;
}

function outboxTab() {
  return `
    ${notice('', 'Q9 口径（22 §4）',
      '单条重投：先预览取得一次性 confirmationToken（5 min），填原因并二次确认后提交；'
      + '服务端复用原 <span class="mono">ReqId</span> / <span class="mono">ReqTime</span> / 原报文快照，'
      + '禁止批量、禁止编辑报文、API 不直连 WMS。')}
    <div class="mt14" data-backlog>${loadingState('正在读取回传积压…')}</div>
    <div class="mt14">${card({
      title: '回传事件（契约桩）',
      hint: 'GET .../callback-events · callback.read',
      body: `${eventsTable()}<div class="tiny muted-2" style="padding:8px 4px">
        列表/详情/预览/提交均未上线，本表为按 22 契约字段构造的桩数据；详情中的 payload 已脱敏。</div>`,
      flush: true,
    })}</div>`;
}

function configTab() {
  const rows = [
    ['sourceAddress', '来源地址白名单'], ['timezone', '站点时区'], ['callbackEndpoint', '回传回调端点'],
    ['dedupeRetentionDays', '去重保留期（天）'], ['features', '可选开关（priority/clear/resourceCtrl）'],
  ];
  return `
    ${notice('warn', '接入配置无读取接口', '以下字段属于设计说明 §7.1 第 14 条缺口；页面只列字段名，不显示推测值。')}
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
  const actions = TABS.map((t) => `<a class="btn sm ${sub === t.key ? 'primary' : ''}" href="#/wms/${t.key}">${esc(t.label)}</a>`).join('');
  const body = sub === 'outbox' ? outboxTab() : sub === 'config' ? configTab() : inboundTab();
  return `
    ${pageHead(meta.title, meta.subtitle, actions)}
    ${sub === 'outbox' ? sourceBanner('mock', '积压聚合来自 /ops/outbox-backlog（真实）；回传事件为 22 契约桩数据。') : ''}
    <div class="mt14">${body}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压聚合（真实读取）' },
      { status: 'existing', path: 'POST /ep/rcs/v2.0/task*', note: '五条入站路由；仅 WMS 入口，控制台不得调用' },
      { status: 'doc', path: 'GET /api/v1/sites/{siteId}/callback-events', note: 'Q9 契约（callback.read），后端实现中' },
      { status: 'doc', path: 'POST .../callback-events/{eventId}/resend-preview', note: 'Q9 预览（callback.resend），签发一次性确认令牌' },
      { status: 'doc', path: 'POST .../callback-events/{eventId}/resend', note: 'Q9 提交重投（callback.resend），202 + resendId' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/wms/sources', note: '接入配置只读接口待建' },
    ], { note: '控制台路由只接受 RCS_API_CONSOLE_TOKENS；RCS_API_ADMIN_TOKENS / POLICY_ADMIN_TOKENS 会被拒绝。' })}`;
}

export async function mount(root, ctx) {
  if ((ctx.sub || 'inbound') !== 'outbox') return;
  const slot = root.querySelector('[data-backlog]');

  const load = async () => {
    slot.innerHTML = loadingState('正在读取 /ops/outbox-backlog…');
    try {
      const backlog = await api.outboxBacklog();
      const rows = backlog.destinations || [];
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

  root.addEventListener('click', (e) => {
    const viewBtn = e.target.closest('[data-view]');
    if (viewBtn) {
      const detail = CALLBACK_EVENT_DETAILS[viewBtn.getAttribute('data-view')];
      if (!detail) return;
      openDrawer({
        title: `回传事件详情 · ${detail.event.eventId}`,
        body: `${notice('', '只读 · 契约桩', 'GET .../callback-events/{eventId}?includePayload=true（callback.read）；payload 为服务端脱敏后的原报文。')}
          <div class="mt10">${kv([
            ['eventId', `<span class="mono">${esc(detail.event.eventId)}</span>`],
            ['destinationId', `<span class="mono">${esc(detail.event.destinationId)}</span>`],
            ['taskId / externalTaskId', `<span class="mono">${esc(detail.event.taskId)}</span> / ${esc(detail.event.externalTaskId)}`],
            ['eventType', `<span class="mono">${esc(detail.event.eventType)}</span>`],
            ['status', badge(detail.event.status, statusTone(detail.event.status))],
            ['reqId / reqTime', `<span class="mono">${esc(detail.event.reqId)}</span> · ${esc(detail.event.reqTime)}`],
            ['payloadDigest', `<span class="mono">${esc(detail.event.payloadDigest)}</span>`],
            ['deliveryAttempt / manualResendCount', `${esc(detail.event.deliveryAttempt)} / ${esc(detail.event.manualResendCount)}`],
            ['lastHttpStatus / lastErrorCode', `${esc(detail.event.lastHttpStatus)} / ${esc(detail.event.lastErrorCode || '—')}`],
            ['maskedFields', detail.maskedFields.length ? detail.maskedFields.map((f) => `<span class="mono tiny">${esc(f)}</span>`).join('、') : '无'],
          ])}</div>
          <div class="mt14">${jsonBlock(maskObject(detail.payload), { label: '脱敏后的原报文（payload）', note: '未知字段由服务端丢弃，只返回白名单字段' })}</div>
          <div class="mt14">${notice('warn', '不可编辑报文', '重投复用该报文快照；请求体出现 payload/reqId/reqTime/eventIds 等字段会被 400 PAYLOAD_OVERRIDE_FORBIDDEN 拒绝。')}</div>`,
      });
      return;
    }
    const resendBtn = e.target.closest('[data-resend]');
    if (resendBtn) {
      const evt = CALLBACK_EVENTS.find((x) => x.eventId === resendBtn.getAttribute('data-resend'));
      if (evt) openCallbackResend(evt);
    }
  });
}
