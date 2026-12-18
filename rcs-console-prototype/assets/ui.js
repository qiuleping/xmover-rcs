// 通用渲染与交互组件（无框架、无外部依赖）。
import { fmtTime } from './mock.js';

export function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[c]));
}

// ---------- 徽标 ----------
export function badge(text, tone = '', extra = '') {
  return `<span class="badge ${tone} ${extra}">${esc(text)}</span>`;
}

const TASK_STATE = {
  TASK_ACCEPTED: ['已受理', 'info'],
  TASK_WAITING_DEPENDENCY: ['等依赖', 'warn'],
  TASK_READY: ['待调度', 'info'],
  TASK_ASSIGNED: ['已分配', 'violet'],
  TASK_RUNNING: ['执行中', 'ok'],
  TASK_PAUSED: ['已暂停', 'warn'],
  TASK_CANCELING: ['取消处理中', 'warn'],
  TASK_RECONCILING: ['待对账', 'danger'],
  TASK_SUCCEEDED: ['已完成', 'ok'],
  TASK_FAILED: ['失败', 'danger'],
  TASK_CANCELED: ['已取消', ''],
};
export function taskStateBadge(state) {
  const [label, tone] = TASK_STATE[state] || [state, ''];
  return `<span class="badge ${tone}" title="${esc(state)}"><span class="pip"></span>${esc(label)}</span>`;
}

const WMS_STATE = {
  wait: ['wait', ''], dispatch: ['dispatch', 'info'], load: ['load', 'violet'],
  unload: ['unload', 'violet'], finished: ['finished', 'ok'],
  finished_manual: ['finished_manual', 'ok'], failed: ['failed', 'danger'], cancel: ['cancel', ''],
};
export function wmsBadge(state) {
  if (!state) return '<span class="muted-2">—</span>';
  const [label, tone] = WMS_STATE[state] || [state, ''];
  return `<span class="badge mono ${tone}" title="V2.13 状态投影">${esc(label)}</span>`;
}

export function agvBadge(state) {
  const map = {
    idle: ['空闲', 'ok'], work: ['工作', 'info'], charging: ['充电', 'violet'],
    offline: ['离线', 'danger'], error: ['故障', 'danger'], manual: ['手动', 'warn'],
    transition: ['过渡', 'warn'],
  };
  const [label, tone] = map[state] || [state, ''];
  return `<span class="badge ${tone}">${esc(label)}</span>`;
}

export function severityBadge(sev) {
  const map = {
    critical: ['严重', 'danger'], major: ['重要', 'warn'], minor: ['次要', 'info'], info: ['提示', ''],
    // 契约 Issue.Severity 取值（common.proto）
    SEVERITY_BLOCKING: ['BLOCKING · 阻断', 'danger'],
    SEVERITY_WARNING: ['WARNING · 警告', 'warn'],
    SEVERITY_INFO: ['INFO · 提示', ''],
    SEVERITY_UNSPECIFIED: ['UNSPECIFIED', ''],
  };
  const [label, tone] = map[sev] || [sev, ''];
  return `<span class="badge ${tone}">${esc(label)}</span>`;
}

// 跨域交接五态（03 §4）
export function handoffBadge(state) {
  const map = {
    PREPARED: ['PREPARED', 'info'], TRANSFERRING: ['TRANSFERRING', 'violet'],
    COMMITTED: ['COMMITTED', 'ok'], ABORTED: ['ABORTED', ''],
    RECONCILING: ['RECONCILING', 'danger'],
  };
  const [label, tone] = map[state] || [state, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

// D18 门禁状态
export function gateBadge(state) {
  const map = { OPEN: ['OPEN', 'ok'], CLOSED: ['CLOSED', 'danger'], DEGRADED: ['DEGRADED', 'warn'] };
  const [label, tone] = map[state] || [state, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

export function releaseBadge(state) {
  const map = {
    PENDING: ['PENDING', 'info'], VALIDATING: ['VALIDATING', 'info'],
    WAITING_DRAIN: ['WAITING_DRAIN', 'warn'], ACTIVE: ['ACTIVE', 'ok'],
    REJECTED: ['REJECTED', 'danger'], SUPERSEDED: ['SUPERSEDED', ''],
    CLOSED: ['已关闭', ''], PREPARED: ['PREPARED', 'info'],
  };
  const [label, tone] = map[state] || [state, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

export function outcomeBadge(outcome) {
  const map = {
    CONFIRMED: ['CONFIRMED', 'ok'], FAILED: ['FAILED', 'danger'],
    NEEDS_RECONCILIATION: ['NEEDS_RECONCILIATION', 'warn'],
    DELIVERED: ['DELIVERED', 'ok'], RETRY_SCHEDULED: ['RETRY_SCHEDULED', 'warn'],
    NEEDS_REVIEW: ['NEEDS_REVIEW', 'danger'],
    ATTEMPTED: ['ATTEMPTED', 'info'], REJECTED_BEFORE_SEND: ['REJECTED_BEFORE_SEND', 'warn'],
    RESULT_UNKNOWN: ['RESULT_UNKNOWN', 'danger'],
  };
  const [label, tone] = map[outcome] || [outcome, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

export function resourceBadge(state) {
  const map = {
    RESERVED: ['RESERVED', 'info'], ENTER_GRANTED: ['ENTER_GRANTED', 'violet'],
    OCCUPIED: ['OCCUPIED', 'ok'], UNKNOWN: ['UNKNOWN', 'danger'], RELEASED: ['RELEASED', ''],
  };
  const [label, tone] = map[state] || [state, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

// ---------- 结构 ----------
export function card({ title, hint = '', right = '', body = '', flush = false, id = '', cls = '' }) {
  return `<section class="card ${cls}" ${id ? `id="${id}"` : ''}>
    ${title ? `<div class="card-head"><h2>${esc(title)}</h2>${hint ? `<span class="hint">${hint}</span>` : ''}${right ? `<div class="right">${right}</div>` : ''}</div>` : ''}
    <div class="card-body ${flush ? 'flush' : ''}">${body}</div>
  </section>`;
}

export function sectionTitle(text, extra = '') {
  return `<div class="section-title">${esc(text)}<span class="line"></span>${extra}</div>`;
}

export function kv(rows, twoCol = false) {
  return `<dl class="kv ${twoCol ? 'two-col' : ''}">${rows.map(([k, v]) =>
    `<dt>${esc(k)}</dt><dd>${v == null || v === '' ? '<span class="muted-2">—</span>' : v}</dd>`).join('')}</dl>`;
}

export function table({ columns, rows, empty = '暂无数据', emptyDesc = '', compact = false, rowAttr = null, id = '', bodyHtml = null, bodyId = '' }) {
  const head = columns.map((c) => `<th ${c.width ? `style="width:${c.width}"` : ''}>${esc(c.label)}</th>`).join('');
  const body = bodyHtml != null ? bodyHtml : rows.length
    ? rows.map((r, i) => {
      const attrs = rowAttr ? rowAttr(r, i) : '';
      return `<tr ${attrs}>${columns.map((c) => {
        const v = c.render ? c.render(r, i) : esc(r[c.key] ?? '');
        return `<td class="${c.cls || ''}">${v == null || v === '' ? '<span class="muted-2">—</span>' : v}</td>`;
      }).join('')}</tr>`;
    }).join('')
    : `<tr><td class="empty-row" colspan="${columns.length}">${esc(empty)}${emptyDesc ? `<div class="tiny muted-2 mt6">${esc(emptyDesc)}</div>` : ''}</td></tr>`;
  return `<div class="table-wrap"><table class="data ${compact ? 'compact' : ''}" ${id ? `id="${id}"` : ''}><thead><tr>${head}</tr></thead><tbody ${bodyId ? `id="${bodyId}"` : ''}>${body}</tbody></table></div>`;
}

export function notice(tone, title, html = '') {
  return `<div class="notice ${tone}">${title ? `<div class="n-title">${title}</div>` : ''}${html}</div>`;
}

export function emptyState(title, desc = '', action = '') {
  return `<div class="empty"><div class="title">${esc(title)}</div><div class="desc">${esc(desc)}</div>${action ? `<div class="mt10">${action}</div>` : ''}</div>`;
}

export function flow(steps) {
  return `<div class="flow">${steps.map((s, i) => `
    ${i ? '<div class="flow-arrow">→</div>' : ''}
    <div class="flow-step ${s.state || ''}">
      <div class="idx">${esc(s.idx || String(i + 1).padStart(2, '0'))}</div>
      <div class="name">${esc(s.name)}</div>
      ${s.meta ? `<div class="meta">${s.meta}</div>` : ''}
    </div>`).join('')}</div>`;
}

export function timeline(items) {
  return `<div class="timeline">${items.map((it) => `
    <div class="tl-item ${it.tone || ''}">
      <div class="tl-head"><span class="tl-title">${it.title}</span>${it.time ? `<span class="tl-time">${esc(it.time)}</span>` : ''}${it.badge || ''}</div>
      ${it.desc ? `<div class="tl-desc">${it.desc}</div>` : ''}
    </div>`).join('')}</div>`;
}

export function tabs(items, activeKey, name = 'tab') {
  return `<div class="tabs">${items.map((it) => `
    <button class="tab ${it.key === activeKey ? 'active' : ''}" data-${name}="${esc(it.key)}">
      ${esc(it.label)}${it.count != null ? `<span class="count">${it.count}</span>` : ''}
    </button>`).join('')}</div>`;
}

// ---------- JSON ----------
export function highlightJSON(value) {
  const text = typeof value === 'string' ? value : JSON.stringify(value, null, 2);
  return esc(text)
    .replace(/(&quot;(?:\\.|[^&])*?&quot;)(\s*:)/g, '<span class="k">$1</span>$2')
    .replace(/:\s*(&quot;(?:\\.|[^&])*?&quot;)/g, ': <span class="s">$1</span>')
    .replace(/:\s*(-?\d+(?:\.\d+)?)/g, ': <span class="n">$1</span>')
    .replace(/:\s*(true|false|null)/g, ': <span class="b">$1</span>');
}

export function jsonBlock(value, { label = '', method = '', note = '' } = {}) {
  return `<div class="code-label">${method ? `<span class="method">${esc(method)}</span>` : ''}${esc(label)}${note ? `<span class="muted-2">· ${esc(note)}</span>` : ''}</div>
    <pre class="code">${highlightJSON(value)}</pre>`;
}

// ---------- 接口映射面板 ----------
const API_STATUS = {
  existing: ['tag-exist', '现有 HTTP 路由'],
  doc: ['tag-doc', '契约已定义 · 未实现'],
  grpc: ['tag-grpc', '仅内部 gRPC'],
  wms: ['tag-doc', '仅 WMS 入口 · 控制台不得调用'],
  none: ['tag-none', '无后端支撑'],
};

export function apiPanel(entries, { title = '接口映射与数据来源', note = '' } = {}) {
  const rows = entries.map((e) => `<tr>
    <td class="mono">${esc(e.path)}</td>
    <td class="status-cell"><span class="${API_STATUS[e.status][0]}">${esc(API_STATUS[e.status][1])}</span></td>
    <td class="small">${e.note || ''}</td>
  </tr>`).join('');
  return `<details class="api-panel">
    <summary>${esc(title)}<span class="muted-2"> · 本页业务数据均为前端模拟，评审时请对照下表</span></summary>
    ${note ? `<div class="tiny muted mt6">${note}</div>` : ''}
    <table class="data compact"><thead><tr><th>路径 / 方法</th><th>现状</th><th>说明</th></tr></thead><tbody>${rows}</tbody></table>
  </details>`;
}

// ---------- 弹窗 / 抽屉 ----------
let overlayEl = null;

export function closeModal() {
  if (overlayEl) { overlayEl.remove(); overlayEl = null; }
}

export function openModal({ title, body, footer = '', wide = false, onMount = null }) {
  closeModal();
  const wrap = document.createElement('div');
  wrap.className = 'overlay';
  wrap.innerHTML = `<div class="modal ${wide ? 'wide' : ''}" role="dialog" aria-modal="true" aria-label="${esc(title)}">
    <div class="modal-head"><h3>${esc(title)}</h3><button class="x" data-close aria-label="关闭">×</button></div>
    <div class="modal-body">${body}</div>
    ${footer ? `<div class="modal-foot">${footer}</div>` : ''}
  </div>`;
  wrap.addEventListener('click', (e) => {
    if (e.target === wrap || e.target.closest('[data-close]')) closeModal();
  });
  document.body.appendChild(wrap);
  overlayEl = wrap;
  if (onMount) onMount(wrap);
  return wrap;
}

export function confirmDialog({ title, message, confirmText = '确认', tone = 'primary', detail = '', needPerm = null, session = null }) {
  return new Promise((resolve) => {
    openModal({
      title,
      body: `${message ? `<div class="small" style="color:var(--text-2)">${message}</div>` : ''}
        ${detail ? `<div class="mt10">${detail}</div>` : ''}
        ${needPerm ? `<div class="mt10">${notice('', '权限要求', `<span class="mono">${esc(needPerm)}</span>${session && !session.can(needPerm) ? ' · 当前角色无此权限（演示将提示 403）' : ''}`)}</div>` : ''}`,
      footer: `<button class="btn ghost" data-close>取消</button><button class="btn ${tone}" data-confirm>${esc(confirmText)}</button>`,
      onMount: (wrap) => {
        wrap.querySelector('[data-confirm]').addEventListener('click', () => { closeModal(); resolve(true); });
        wrap.querySelector('[data-close]').addEventListener('click', () => resolve(false));
        wrap.addEventListener('click', (e) => { if (e.target === wrap) resolve(false); });
      },
    });
  });
}

let drawerEl = null;
export function closeDrawer() {
  if (drawerEl) { drawerEl.remove(); drawerEl = null; }
}
export function openDrawer({ title, body, onMount = null }) {
  closeDrawer();
  const wrap = document.createElement('div');
  wrap.className = 'drawer-wrap';
  wrap.innerHTML = `<div class="drawer-mask"></div>
    <aside class="drawer" role="dialog" aria-label="${esc(title)}">
      <div class="drawer-head"><h3>${esc(title)}</h3><button class="x" data-close aria-label="关闭">×</button></div>
      <div class="drawer-body">${body}</div>
    </aside>`;
  wrap.addEventListener('click', (e) => {
    if (e.target.classList.contains('drawer-mask') || e.target.closest('[data-close]')) closeDrawer();
  });
  document.body.appendChild(wrap);
  drawerEl = wrap;
  if (onMount) onMount(wrap);
  return wrap;
}

// ---------- Toast ----------
export function toast(title, msg = '', tone = '') {
  let box = document.querySelector('.toasts');
  if (!box) {
    box = document.createElement('div');
    box.className = 'toasts';
    document.body.appendChild(box);
  }
  const el = document.createElement('div');
  el.className = `toast ${tone}`;
  el.innerHTML = `<div class="t-title">${esc(title)}</div>${msg ? `<div>${msg}</div>` : ''}`;
  box.appendChild(el);
  while (box.children.length > 3) box.firstElementChild.remove();
  setTimeout(() => { el.style.opacity = '0'; el.style.transition = 'opacity .25s'; }, 3600);
  setTimeout(() => el.remove(), 4000);
}

export { fmtTime };
