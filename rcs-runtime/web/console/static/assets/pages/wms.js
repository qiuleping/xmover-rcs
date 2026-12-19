// WMS 接入与回传：回传事件列表/详情/重投对接 ConsoleOps（22 契约 Q9）。
//
// 真实接口：GET /callback-events、GET /callback-events/{eventId}、
// POST resend-preview / resend；积压聚合仍用 /ops/outbox-backlog。
// 失败时展示 errorState（含 requestId）。

import { api, consoleApi } from '../api.js';
import { openCallbackResend } from '../actions.js';
import { role } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, emptyState, jsonBlock, openDrawer, toast,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: 'WMS 接入与回传',
  subtitle: '对接自检、回传事件与单条重投（Q9）；重投复用原报文并按顺序投递。',
  perm: 'ops.read',
  mock: false,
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

function fmtTime(v) {
  if (!v) return '—';
  return new Date(v).toLocaleString('zh-CN', { hour12: false });
}

function statusTone(status) {
  return { PENDING: 'info', CLAIMED: 'violet', NEEDS_REVIEW: 'danger', DELIVERED: 'ok' }[status] || '';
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
        '客户端登记、来源地址、时区、回调端点、去重保留期只存在于进程环境变量，没有 HTTP 读取出口（设计说明 §7.1 第 14 条）。',
        '<a class="btn sm" href="#/system/services">查看依赖与健康</a>'),
    })}</div>`;
}

function eventsTable(items) {
  const resendOk = can(role(), 'callback.resend');
  const rows = items.map((e) => `<tr>
    <td><div class="mono">${esc(e.eventId)}</div><div class="tiny muted-2 mono">${esc(e.taskId)}</div></td>
    <td class="tiny">${esc(e.destinationId)}</td>
    <td class="tiny">${esc(e.eventType)}</td>
    <td>${badge(e.status, statusTone(e.status))}</td>
    <td class="num">${esc(e.deliveryAttempt)}</td>
    <td class="num">${esc(e.manualResendCount)}</td>
    <td class="mono tiny">${esc(e.reqId)}</td>
    <td class="tiny">${esc(e.lastErrorCode || '—')}</td>
    <td class="tiny mono">${esc(fmtTime(e.occurredAt))}</td>
    <td class="nowrap">
      <button class="btn sm ghost" data-view="${esc(e.eventId)}">详情</button>
      <button class="btn sm" data-resend="${esc(e.eventId)}"
        ${resendOk && e.status !== 'DELIVERED' ? '' : `disabled title="${resendOk ? 'DELIVERED 为终态，不可重投' : '需要动作码 callback.resend'}"`}>重投</button>
    </td>
  </tr>`).join('');
  return `<div class="table-wrap"><table class="data">
    <thead><tr><th>事件 / 任务</th><th>目的端</th><th>类型</th><th>状态</th><th>投递尝试</th><th>人工重投</th><th>ReqId</th><th>最近错误码</th><th>发生时间</th><th>操作</th></tr></thead>
    <tbody>${rows || `<tr><td class="empty-row" colspan="10">当前筛选条件下没有回传事件<div class="tiny muted-2 mt6">可切换状态筛选；DELIVERED 事件不可重投</div></td></tr>`}</tbody></table></div>`;
}

function outboxTab() {
  return `
    ${notice('', 'Q9 口径（22 §4）',
      '单条重投：预览取得一次性 confirmationToken（5 min），填原因后提交；'
      + '服务端复用原 <span class="mono">ReqId</span> / <span class="mono">ReqTime</span> / 原报文快照，禁止批量与报文改写。')}
    <div class="mt14" data-backlog>${loadingState('正在读取回传积压…')}</div>
    <div class="mt14">${card({
      title: '回传事件',
      hint: 'GET /callback-events · callback.read',
      right: `<select class="select" id="cbStatus">
        <option value="">全部状态</option>
        <option value="PENDING">PENDING</option>
        <option value="CLAIMED">CLAIMED</option>
        <option value="NEEDS_REVIEW">NEEDS_REVIEW</option>
        <option value="DELIVERED">DELIVERED</option>
      </select>
      <button class="btn sm" id="cbRefresh">刷新</button>`,
      body: '<div data-events>' + loadingState('正在读取回传事件…') + '</div>',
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
    ${sub === 'outbox' ? sourceBanner('live', '积压与回传事件均来自 rcs-api 真实接口（ConsoleOps）。') : ''}
    <div class="mt14">${body}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压聚合（真实）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/callback-events', note: 'Q9 列表（callback.read，真实）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/callback-events/{eventId}', note: 'Q9 详情与脱敏报文（真实）' },
      { status: 'existing', path: 'POST .../callback-events/{eventId}/resend-preview', note: 'Q9 预览与一次性确认令牌（真实）' },
      { status: 'existing', path: 'POST .../callback-events/{eventId}/resend', note: 'Q9 提交重投，202 + resendId（真实）' },
      { status: 'existing', path: 'POST /ep/rcs/v2.0/task*', note: '五条入站路由；仅 WMS 入口，控制台不得调用' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/wms/sources', note: '接入配置只读接口待建' },
    ], { note: '控制台路由只接受 RCS_API_CONSOLE_TOKENS；管理/策略令牌会被 401 拒绝。' })}`;
}

export async function mount(root, ctx) {
  if ((ctx.sub || 'inbound') !== 'outbox') return;

  const backlogSlot = root.querySelector('[data-backlog]');
  const eventsSlot = root.querySelector('[data-events]');
  const statusSel = root.querySelector('#cbStatus');

  const loadBacklog = async () => {
    backlogSlot.innerHTML = loadingState('正在读取 /ops/outbox-backlog…');
    try {
      const backlog = await api.outboxBacklog();
      const rows = backlog.destinations || [];
      backlogSlot.innerHTML = card({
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
      backlogSlot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '回传积压读取失败')}</div></div>`;
      bindRetry(backlogSlot, loadBacklog);
    }
  };

  const loadEvents = async () => {
    eventsSlot.innerHTML = loadingState('正在读取 /callback-events…');
    try {
      const reply = await consoleApi.callbackEvents({ status: statusSel.value, pageSize: 50 });
      const items = reply.items || [];
      eventsSlot.innerHTML = `${items.length ? '' : notice('', '没有匹配事件', '可清空状态筛选；接口返回 totalCount 为 0 时仅表示未统计。')}
        ${eventsTable(items)}
        <div class="tiny muted-2" style="padding:8px 4px">
          本页 ${items.length} 条${reply.pageSize ? ` · pageSize=${esc(reply.pageSize)}` : ''}${reply.hasMore ? ' · 还有下一页（本列表未提供翻页控件，可用状态筛选缩小范围）' : ' · 已到末页'} ·
          maskedFields：${(reply.maskedFields || []).map((f) => `<span class="mono">${esc(f)}</span>`).join('、') || '无'}
        </div>`;
    } catch (err) {
      eventsSlot.innerHTML = errorState(err, '回传事件读取失败（callback.read）');
      bindRetry(eventsSlot, loadEvents);
    }
  };

  statusSel.addEventListener('change', loadEvents);
  root.querySelector('#cbRefresh').addEventListener('click', () => { loadEvents(); loadBacklog(); });

  await Promise.all([loadBacklog(), loadEvents()]);

  // 事件行交互：详情走真实接口，重投走 Q9 预览/提交，完成后刷新列表与积压。
  root.addEventListener('click', async (e) => {
    const viewBtn = e.target.closest('[data-view]');
    if (viewBtn) {
      const eventId = viewBtn.getAttribute('data-view');
      openDrawer({ title: `回传事件详情 · ${eventId}`, body: loadingState('正在读取事件详情…') });
      try {
        const detail = await consoleApi.callbackEvent(eventId);
        const ev = detail.event || {};
        let payload = null;
        if (detail.payloadJson) {
          try { payload = JSON.parse(detail.payloadJson); } catch { payload = null; }
        }
        const body = document.querySelector('.drawer-body');
        if (!body) return;
        body.innerHTML = `${kv([
          ['eventId', `<span class="mono">${esc(ev.eventId)}</span>`],
          ['destinationId', `<span class="mono">${esc(ev.destinationId)}</span>`],
          ['taskId / externalTaskId', `<span class="mono">${esc(ev.taskId)}</span> / ${esc(ev.externalTaskId)}`],
          ['eventType', `<span class="mono">${esc(ev.eventType)}</span>`],
          ['status', badge(ev.status, statusTone(ev.status))],
          ['reqId / reqTime', `<span class="mono">${esc(ev.reqId)}</span> · ${esc(ev.reqTime)}`],
          ['payloadDigest', `<span class="mono">${esc(ev.payloadDigest)}</span>`],
          ['deliveryAttempt / manualResendCount', `${esc(ev.deliveryAttempt)} / ${esc(ev.manualResendCount)}`],
          ['lastHttpStatus / lastErrorCode', `${esc(ev.lastHttpStatus ?? '—')} / ${esc(ev.lastErrorCode || '—')}`],
          ['claimedBy', `<span class="mono tiny">${esc(ev.claimedBy || '—')}</span>`],
          ['maskedFields', (detail.maskedFields || []).map((f) => `<span class="mono tiny">${esc(f)}</span>`).join('、') || '无'],
        ])}
        <div class="mt14">${payload ? jsonBlock(payload, { label: '脱敏后的原报文（payloadJson）' }) : notice('warn', '未返回报文', 'payloadJson 为空或 includePayload=false。')}</div>
        <div class="mt14">${notice('warn', '不可编辑报文', '重投复用该报文快照；请求体出现 payload/reqId/reqTime/eventIds/batch 会被 400 PAYLOAD_OVERRIDE_FORBIDDEN 拒绝。')}</div>`;
      } catch (err) {
        const body = document.querySelector('.drawer-body');
        if (body) body.innerHTML = errorState(err, '事件详情读取失败');
      }
      return;
    }
    const resendBtn = e.target.closest('[data-resend]');
    if (resendBtn) {
      if (resendBtn.disabled) {
        toast('不可重投', 'DELIVERED 为终态，或当前角色缺少 callback.resend', 'warn');
        return;
      }
      const eventId = resendBtn.getAttribute('data-resend');
      // 预览需要目的地，从当前表格行文本无法可靠取值，故先取详情再打开预览。
      try {
        const detail = await consoleApi.callbackEvent(eventId);
        openCallbackResend(detail.event || { eventId }, () => { loadEvents(); loadBacklog(); });
      } catch (err) {
        toast('读取事件失败', esc(err.message), 'danger');
      }
    }
  });
}
