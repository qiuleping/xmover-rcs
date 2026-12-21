// 基础组件与状态视图（无框架、无第三方依赖）。
// 约定：所有动态文本经 esc() 转义；页面只拼 HTML 字符串，交互统一用 data-* 事件委托。

export function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[c]));
}

// ---------- 徽标 ----------
export function badge(text, tone = '', title = '') {
  return `<span class="badge ${tone}" ${title ? `title="${esc(title)}"` : ''}>${esc(text)}</span>`;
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

const RELEASE_STATE = {
  PENDING: ['PENDING', 'info'], VALIDATING: ['VALIDATING', 'info'],
  WAITING_DRAIN: ['WAITING_DRAIN', 'warn'], ACTIVE: ['ACTIVE', 'ok'],
  REJECTED: ['REJECTED', 'danger'], SUPERSEDED: ['SUPERSEDED', ''],
  STATE_UNSPECIFIED: ['UNSPECIFIED', ''],
};

export function releaseBadge(state) {
  const [label, tone] = RELEASE_STATE[state] || [state || '—', ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

const SEVERITY = {
  critical: ['严重', 'danger'], major: ['重要', 'warn'], minor: ['次要', 'info'], info: ['提示', ''],
  SEVERITY_BLOCKING: ['BLOCKING · 阻断', 'danger'], SEVERITY_WARNING: ['WARNING · 警告', 'warn'],
  SEVERITY_INFO: ['INFO · 提示', ''], SEVERITY_UNSPECIFIED: ['UNSPECIFIED', ''],
};

export function severityBadge(sev) {
  const [label, tone] = SEVERITY[sev] || [sev, ''];
  return `<span class="badge ${tone}">${esc(label)}</span>`;
}

const OUTCOME = {
  CONFIRMED: ['CONFIRMED', 'ok'], FAILED: ['FAILED', 'danger'],
  NEEDS_RECONCILIATION: ['NEEDS_RECONCILIATION', 'warn'],
  DELIVERED: ['DELIVERED', 'ok'], RETRY_SCHEDULED: ['RETRY_SCHEDULED', 'warn'],
  NEEDS_REVIEW: ['NEEDS_REVIEW', 'danger'], ATTEMPTED: ['ATTEMPTED', 'info'],
  REJECTED_BEFORE_SEND: ['REJECTED_BEFORE_SEND', 'warn'], RESULT_UNKNOWN: ['RESULT_UNKNOWN', 'danger'],
  EXECUTION_SUCCEEDED: ['EXECUTION_SUCCEEDED', 'ok'], EXECUTION_RUNNING: ['EXECUTION_RUNNING', 'info'],
  EXECUTION_UNKNOWN: ['EXECUTION_UNKNOWN', 'danger'],
};

export function outcomeBadge(state) {
  const [label, tone] = OUTCOME[state] || [state, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

const HANDOFF = {
  PREPARED: ['PREPARED', 'info'], TRANSFERRING: ['TRANSFERRING', 'violet'],
  COMMITTED: ['COMMITTED', 'ok'], ABORTED: ['ABORTED', ''], RECONCILING: ['RECONCILING', 'danger'],
};

export function handoffBadge(state) {
  const [label, tone] = HANDOFF[state] || [state, ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

const GATE = { OPEN: ['OPEN', 'ok'], CLOSED: ['CLOSED', 'danger'], DEGRADED: ['DEGRADED', 'warn'] };

export function gateBadge(state) {
  const [label, tone] = GATE[state] || [state || '—', ''];
  return `<span class="badge mono ${tone}">${esc(label)}</span>`;
}

const AGV = {
  idle: ['空闲', 'ok'], work: ['工作', 'info'], charging: ['充电', 'violet'],
  offline: ['离线', 'danger'], error: ['故障', 'danger'], manual: ['手动', 'warn'],
};

export function agvBadge(state) {
  const [label, tone] = AGV[state] || [state, ''];
  return `<span class="badge ${tone}">${esc(label)}</span>`;
}

// ---------- 结构 ----------
export function card({ title = '', hint = '', right = '', body = '', flush = false, id = '', cls = '' }) {
  return `<section class="card ${cls}" ${id ? `id="${esc(id)}"` : ''}>
    ${title ? `<div class="card-head"><h2>${esc(title)}</h2>${hint ? `<span class="hint">${hint}</span>` : ''}${right ? `<div class="right">${right}</div>` : ''}</div>` : ''}
    <div class="card-body ${flush ? 'flush' : ''}">${body}</div>
  </section>`;
}

export function kpi({ label, value, meta = '', tone = '', small = false }) {
  return `<div class="card kpi-card ${tone}">
    <div class="k">${esc(label)}</div>
    <div class="v ${small ? 'small' : ''}">${esc(value)}</div>
    ${meta ? `<div class="meta">${meta}</div>` : ''}
  </div>`;
}

export function table({ columns, rows = [], empty = '暂无数据', emptyDesc = '', compact = false, rowAttr = null, bodyHtml = null, id = '' }) {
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
  return `<div class="table-wrap"><table class="data ${compact ? 'compact' : ''}" ${id ? `id="${esc(id)}"` : ''}>
    <thead><tr>${head}</tr></thead><tbody>${body}</tbody></table></div>`;
}

export function kv(rows, twoCol = false) {
  return `<dl class="kv ${twoCol ? 'two-col' : ''}">${rows.map(([k, v]) =>
    `<dt>${esc(k)}</dt><dd>${v == null || v === '' ? '<span class="muted-2">—</span>' : v}</dd>`).join('')}</dl>`;
}

export function notice(tone, title, html = '') {
  return `<div class="notice ${tone}">${title ? `<div class="n-title">${esc(title)}</div>` : ''}${html}</div>`;
}

export function tabs(items, activeKey, name = 'tab') {
  return `<div class="tabs">${items.map((it) => `
    <button class="tab ${it.key === activeKey ? 'active' : ''}" data-${name}="${esc(it.key)}">
      ${esc(it.label)}${it.count != null ? `<span class="count">${it.count}</span>` : ''}
    </button>`).join('')}</div>`;
}

// ---------- 状态视图（加载 / 空 / 错误 / 缺凭据） ----------
export function loadingState(text = '正在读取…') {
  return `<div class="state loading"><div class="spinner"></div><div class="title">${esc(text)}</div></div>`;
}

export function emptyState(title, desc = '', action = '') {
  return `<div class="state empty"><div class="title">${esc(title)}</div>
    ${desc ? `<div class="desc">${esc(desc)}</div>` : ''}
    ${action ? `<div class="mt10">${action}</div>` : ''}</div>`;
}

// GAP_TITLE 是 V1.1 只读版统一的缺口空态标题：
// 凡是无 HTTP 出口的页面/页签都用同一句话，避免出现看起来像真实数据的示例行。
export const GAP_TITLE = '接口未提供，V1.1 只读版不展示示例数据';

// gapState 渲染统一缺口空态（desc 说明缺哪个接口，不补造字段值）。
export function gapState(desc = '') {
  return emptyState(GAP_TITLE, desc);
}

// errorState 渲染接口错误：状态码/错误码/requestId/路径 + 重试入口。
export function errorState(err, extra = '') {
  const status = err && err.status ? `HTTP ${err.status}` : '未发出请求';
  const code = err && err.code ? err.code : '';
  const reason = err && err.reason ? err.reason : '';
  const requestId = err && err.requestId ? err.requestId : '';
  const path = err && err.path ? err.path : '';
  const retry = err && err.retryAfterMs ? `建议 ${err.retryAfterMs} ms 后重试` : '';
  return `<div class="state error">
    <div class="title">读取失败 · ${esc(err && err.message ? err.message : '未知错误')}</div>
    <div class="desc">${esc(status)}${code ? ` · ${esc(code)}` : ''}${reason ? ` · ${esc(reason)}` : ''}${extra ? ` · ${esc(extra)}` : ''}</div>
    ${requestId ? `<div class="desc mono tiny">requestId: ${esc(requestId)}</div>` : ''}
    ${path ? `<div class="desc mono tiny">${esc(path)}</div>` : ''}
    ${retry ? `<div class="desc tiny" style="color:var(--warn)">${esc(retry)}</div>` : ''}
    <div class="mt10"><button class="btn sm" data-retry>重试</button></div>
  </div>`;
}

export function needsCredentialsState() {
  return emptyState(
    '未配置站点与访问令牌',
    '控制台路由使用 Bearer 令牌（RCS_API_CONSOLE_TOKENS 登记，22 契约 §3.1），令牌站点必须等于站点 ID；未配置时服务端返回 503 CONSOLE_DISABLED。',
    '<button class="btn primary" data-settings>打开连接设置</button>',
  );
}

// ---------- 接口映射面板 ----------
const API_STATUS = {
  existing: ['tag-exist', '现有 HTTP'],
  doc: ['tag-doc', '契约已定义 · 未实现'],
  grpc: ['tag-grpc', '仅内部 gRPC'],
  wms: ['tag-doc', '仅 WMS 入口 · 控制台不得调用'],
  none: ['tag-none', '无后端支撑'],
};

export function apiPanel(entries, { title = '接口映射与数据来源', note = '' } = {}) {
  const rows = entries.map((e) => `<tr>
    <td class="mono tiny">${esc(e.path)}</td>
    <td class="status-cell nowrap"><span class="${API_STATUS[e.status][0]}">${esc(API_STATUS[e.status][1])}</span></td>
    <td class="small">${e.note || ''}</td>
  </tr>`).join('');
  return `<details class="api-panel">
    <summary>${esc(title)}<span class="muted-2"> · 现状口径以 a69b590 代码为准</span></summary>
    ${note ? `<div class="tiny muted mt6" style="padding:0 13px 6px">${esc(note)}</div>` : ''}
    <table class="data compact"><thead><tr><th>路径 / 方法</th><th>现状</th><th>说明</th></tr></thead>
    <tbody>${rows}</tbody></table>
  </details>`;
}

// pageHead 渲染页面标题区（标题 + 说明 + 右侧动作区）。
export function pageHead(title, subtitle = '', actions = '') {
  return `<div class="page-head">
    <div>
      <h1>${esc(title)}</h1>
      ${subtitle ? `<div class="sub">${esc(subtitle)}</div>` : ''}
    </div>
    ${actions ? `<div class="actions">${actions}</div>` : ''}
  </div>`;
}

// bindRetry 给 errorState 的「重试」按钮绑定重新加载逻辑。
export function bindRetry(scope, reload) {
  const btn = scope.querySelector('[data-retry]');
  if (btn) btn.addEventListener('click', () => reload());
}

// sourceBanner 标注页面数据来源（真实接口 / 原型样本 / 接口缺口）。
// V1.1 只读版只有三类来源，统一在这里收敛口径，页面不再自写来源说明。
export function sourceBanner(kind, text = '') {
  if (kind === 'live') {
    return notice('ok', '数据来源：rcs-api 现有只读路由', text || '页面数据来自真实 HTTP 响应；字段缺失处以 — 显示。');
  }
  if (kind === 'sample') {
    return notice('warn', '数据来源：原型样本（非真实接口）', text || '该标识来自原型演示数据；样本数据不可提交，写入口已全部禁用。');
  }
  if (kind === 'gap') {
    return notice('warn', '数据来源：接口未提供（V1.1 只读版）', text || '该页所需接口尚无 HTTP 出口；本版只保留布局与空态，不展示示例数据。');
  }
  return '';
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
  return `<div class="code-label">${method ? `<span class="method">${esc(method)}</span>` : ''}${esc(label)}${note ? ` <span class="muted-2">· ${esc(note)}</span>` : ''}</div>
    <pre class="code">${highlightJSON(value)}</pre>`;
}

// ---------- 弹窗 / 抽屉 / Toast ----------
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

export function confirmDialog({ title, message = '', detail = '', confirmText = '确认', tone = 'primary' }) {
  return new Promise((resolve) => {
    openModal({
      title,
      body: `${message ? `<div class="small" style="color:var(--text-2)">${esc(message)}</div>` : ''}
        ${detail ? `<div class="mt10">${detail}</div>` : ''}`,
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

// ---------- 待接入写操作的统一弹窗（Q9/Q11/Q12 留桩） ----------
// stubWrite 展示契约草案、请求体预览与「接口待接入」结论，绝不发送网络请求。
export function stubWrite({ title, contract, payload, note = '', confirmed = false }) {
  const body = `
    ${notice('warn', '接口待接入：本版不发写请求', note || '契约已定稿（Q9/Q11/Q12），但后端尚未落地对应 HTTP 路由；交互到此为止，点击按钮不会改变任何业务状态，也不会写审计。')}
    <div class="mt10">${jsonBlock(payload, { method: 'POST', label: contract, note: '待接入契约草案（字段以最终接口为准）' })}</div>
    ${confirmed ? notice('ok', '二次确认已完成', '表单校验通过、原因已填写；接口接入后此处将直接提交并落审计。') : ''}`;
  openModal({
    title,
    wide: true,
    body,
    footer: '<button class="btn primary" data-close>知道了</button>',
  });
}
