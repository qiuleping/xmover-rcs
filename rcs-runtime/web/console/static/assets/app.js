// 工作台外壳：hash 路由、整体布局、角色导航、顶栏与连接设置。
//
// 页面模块约定：
//   export const meta = { group, title, subtitle, perm }
//   export function render(ctx) -> HTML（含页面骨架）
//   export async function mount(root, ctx)（可选：拉取数据并填充骨架）
// ctx = { rest, query, taskId, sub, role }

import { NAV, ROLES, can, permLabel } from './roles.js';
import { state, role, savePrefs, applyTheme, subscribe, setHealth, hasCredentials } from './state.js';
import { api } from './api.js';
import { esc, toast, openDrawer, closeDrawer, needsCredentialsState, notice } from './ui.js';

import * as overview from './pages/overview.js';
import * as tasks from './pages/tasks.js';
import * as taskDetail from './pages/task-detail.js';
import * as wms from './pages/wms.js';
import * as alarms from './pages/alarms.js';
import * as takeover from './pages/takeover.js';
import * as fleet from './pages/fleet.js';
import * as maps from './pages/maps.js';
import * as policy from './pages/policy.js';
import * as reports from './pages/reports.js';
import * as system from './pages/system.js';

// parseHash 解析 #/a/b?x=1 为 head/rest/query。
function parseHash() {
  const raw = (location.hash || '#/overview').replace(/^#\/?/, '');
  const [pathPart, queryPart = ''] = raw.split('?');
  const [head, ...rest] = pathPart.split('/');
  const query = {};
  new URLSearchParams(queryPart).forEach((v, k) => { query[k] = v; });
  return { head: head || 'overview', rest: rest.filter(Boolean), query };
}

// resolve 把路由映射到页面模块与上下文（任务详情是多带一段 taskId 的子路由）。
function resolve({ head, rest, query }) {
  const ctx = { rest, query, sub: '', taskId: '' };
  switch (head) {
    case 'overview':
      return { mod: overview, ctx };
    case 'tasks':
      if (rest.length) {
        ctx.taskId = decodeURIComponent(rest[0]);
        return { mod: taskDetail, ctx };
      }
      return { mod: tasks, ctx };
    case 'wms':
      ctx.sub = rest[0] || 'inbound';
      return { mod: wms, ctx };
    case 'alarms':
      return { mod: alarms, ctx };
    case 'takeover':
      ctx.sub = rest[0] || '';
      return { mod: takeover, ctx };
    case 'fleet':
      ctx.sub = ['vehicles', 'facilities', 'resources'].includes(rest[0]) ? rest[0] : 'vehicles';
      return { mod: fleet, ctx };
    case 'maps':
      return { mod: maps, ctx };
    case 'policy':
      return { mod: policy, ctx };
    case 'reports':
      return { mod: reports, ctx };
    case 'system':
      ctx.sub = ['services', 'takeover', 'rbac', 'audit', 'retention'].includes(rest[0]) ? rest[0] : 'services';
      return { mod: system, ctx };
    default:
      return { mod: overview, ctx };
  }
}

// activeKey 计算侧栏高亮键（子路由归并到父级）。
function activeKey(head, ctx) {
  if (head === 'fleet') return `fleet/${ctx.sub}`;
  return head;
}

// navBadge 用真实运行态摘要显示待处理计数（无数据时不显示）。
function navBadge(kind) {
  if (!hasCredentials()) return '';
  if (kind === 'outbox' && state.outbox) {
    const n = (state.outbox.totalPending || 0) + (state.outbox.totalReview || 0);
    return n ? `<span class="nav-badge neutral">${n}</span>` : '';
  }
  if (kind === 'task' && state.health) {
    const n = (state.health.failedTasks || 0);
    return n ? `<span class="nav-badge">${n}</span>` : '';
  }
  // 告警与接管无实体接口，不给数字，避免暗示已接入。
  return '';
}

function sidebar(key) {
  const r = role();
  return `<aside class="sidebar">
    <div class="brand">
      <div class="brand-mark">RCS</div>
      <div>
        <div class="brand-title">调度运营工作台</div>
        <div class="brand-sub">xmover-rcs 2.0 · V1.1 运营只读版</div>
      </div>
    </div>
    ${NAV.map((g) => `<div class="nav-group">
      <div class="nav-group-title">${esc(g.group)}</div>
      ${g.items.map((it) => {
        const allowed = can(r, it.perm);
        const isActive = key === it.key;
        return `<div class="nav-item ${isActive ? 'active' : ''} ${allowed ? '' : 'denied'}"
          data-go="${it.hash}" title="${allowed ? esc(it.label) : `需要权限码 ${esc(it.perm)}`}">
          <span class="dot"></span><span>${esc(it.label)}</span>
          ${allowed ? navBadge(it.badge) : `<span class="perm-denied">无权限</span>`}
        </div>`;
      }).join('')}
    </div>`).join('')}
    <div class="sidebar-foot">
      <div class="row"><span>站点</span><b class="mono">${esc(state.siteId || '未配置')}</b></div>
      <div class="row"><span>激活版本</span><b class="mono">${esc((state.health && state.health.activationId) || '—')}</b></div>
      <div class="row"><span>角色范围</span><b>${esc(r.scopeType)}${r.scopeId ? ` · ${esc(r.scopeId)}` : ''}</b></div>
      <div class="row"><span>权限收敛</span><b>前端演示 · 服务端按 console_grants</b></div>
      <div class="row mt6"><a href="#" data-settings>连接设置</a></div>
    </div>
  </aside>`;
}

// depsLed 用最近一次 /ops/status 的依赖可达性显示绿/黄指示。
function depsLed() {
  if (!hasCredentials()) return '<span class="muted-2 tiny">未连接</span>';
  if (!state.deps.length) return '<span class="muted-2 tiny">依赖未读取</span>';
  const bad = state.deps.filter((d) => !d.reachable);
  return `<span class="tiny ${bad.length ? 'muted' : 'muted-2'}">依赖 ${bad.length ? `${bad.length} 不可达` : '全部可达'} · ${esc(state.depsAt)}</span>`;
}

function topbar(crumb) {
  const r = role();
  return `<header class="topbar">
    <div class="crumb">${crumb}</div>
    <div class="spacer"></div>
    <span class="sim-flag"><span class="pulse"></span>V1.1 运营只读版（不发送写请求）</span>
    ${depsLed()}
    <span class="clock" id="clock">--:--:--</span>
    <button class="btn sm ghost" data-theme-toggle title="切换深色/浅色主题">${state.theme === 'dark' ? '浅色' : '深色'}</button>
    <button class="btn sm ghost" data-settings title="站点与令牌">连接</button>
    <div class="role-switch">
      <label for="roleSel">角色</label>
      <select id="roleSel" title="${esc(r.desc)}">
        ${ROLES.map((x) => `<option value="${x.roleId}" ${x.roleId === state.roleId ? 'selected' : ''}>${esc(x.name)}</option>`).join('')}
      </select>
    </div>
  </header>`;
}

function tickClock() {
  const el = document.getElementById('clock');
  if (!el) return;
  el.textContent = new Date().toLocaleTimeString('zh-CN', { hour12: false });
}
setInterval(tickClock, 1000);

// ---------- 连接设置抽屉 ----------
function openSettings() {
  openDrawer({
    title: '连接设置（站点与访问令牌）',
    body: `
      ${notice('', '凭据说明', '只读与处置接口使用 <span class="mono">Authorization: Bearer &lt;token&gt;</span>，令牌须在 rcs-api 的 RCS_API_CONSOLE_TOKENS 中登记（22 契约 §3.1），登记站点必须等于下方站点 ID；管理令牌（RCS_API_ADMIN_TOKENS）与策略令牌会被控制台路由拒绝。令牌只保存在 sessionStorage，关闭标签页即清除。')}
      <div class="mt14 field">
        <label for="setSite">站点 ID（siteId）</label>
        <input class="input" id="setSite" value="${esc(state.siteId)}" placeholder="例如 site-a">
      </div>
      <div class="field">
        <label for="setToken">控制台令牌（RCS_API_CONSOLE_TOKENS）</label>
        <input class="input" id="setToken" type="password" value="${esc(state.token)}" placeholder="devtoken（登记格式 token:siteId:principal）">
      </div>
      <div class="field">
        <label for="setOpsToken">运维只读令牌（RCS_API_ADMIN_TOKENS，可选）</label>
        <input class="input" id="setOpsToken" type="password" value="${esc(state.opsToken)}" placeholder="用于 /ops、/releases、/policy-config">
        <div class="help">控制台处置路由与既有运维只读路由使用不同令牌；只填控制台令牌时，运维只读页会返回 401。</div>
      </div>
      <div class="row mt10">
        <button class="btn primary" data-save>保存并重新读取</button>
        <button class="btn ghost" data-test>仅测试连通</button>
        <span class="spacer"></span>
        <button class="btn ghost" data-close>关闭</button>
      </div>
      <div class="tiny muted-2 mt10">测试连通会请求 <span class="mono">GET /api/v1/sites/{siteId}/ops/status</span>，不写任何数据。</div>`,
    onMount: (wrap) => {
      const siteEl = wrap.querySelector('#setSite');
      const tokenEl = wrap.querySelector('#setToken');
      const opsEl = wrap.querySelector('#setOpsToken');
      wrap.querySelector('[data-save]').addEventListener('click', () => {
        savePrefs({ siteId: siteEl.value.trim(), token: tokenEl.value.trim(), opsToken: opsEl.value.trim() });
        closeDrawer();
        toast('已保存连接设置', '正在用新凭据重新读取运行状态…', 'ok');
        refreshRuntime();
        render();
      });
      wrap.querySelector('[data-test]').addEventListener('click', async () => {
        savePrefs({ siteId: siteEl.value.trim(), token: tokenEl.value.trim(), opsToken: opsEl.value.trim() });
        try {
          const status = await api.opsStatus();
          setHealth({ health: status.health, deps: status.dependencies || [] });
          toast('连通正常', `依赖 ${status.dependencies ? status.dependencies.length : 0} 项已探测`, 'ok');
        } catch (err) {
          toast('连通失败', esc(err.message), 'danger');
        }
      });
    },
  });
}

// refreshRuntime 读取 /ops/status 与 /ops/outbox-backlog（顶栏与徽标共用）。
export async function refreshRuntime() {
  if (!hasCredentials()) return;
  try {
    const status = await api.opsStatus();
    setHealth({ health: status.health || null, deps: status.dependencies || [] });
  } catch {
    setHealth({ deps: [] });
  }
  try {
    setHealth({ outbox: await api.outboxBacklog() });
  } catch {
    // 回传积压读取失败不影响页面主体，页面内会单独展示错误。
  }
}

// ---------- 渲染 ----------
let lastPath = '';

function bindShell(app) {
  app.querySelectorAll('[data-go]').forEach((el) => {
    el.addEventListener('click', (e) => {
      e.preventDefault();
      location.hash = el.getAttribute('data-go');
    });
  });
  app.querySelectorAll('[data-settings]').forEach((el) => {
    el.addEventListener('click', (e) => { e.preventDefault(); openSettings(); });
  });
  const sel = app.querySelector('#roleSel');
  if (sel) {
    sel.addEventListener('change', () => {
      savePrefs({ roleId: sel.value });
      toast('已切换角色', `当前角色：${role().name} · 按钮按动作码收敛（最终以服务端 console_grants 为准）`, 'ok');
      render();
    });
  }
  const themeBtn = app.querySelector('[data-theme-toggle]');
  if (themeBtn) {
    themeBtn.addEventListener('click', () => {
      const next = state.theme === 'dark' ? 'light' : 'dark';
      savePrefs({ theme: next });
      applyTheme(next);
      render();
    });
  }
  tickClock();
}

function render() {
  const parsed = parseHash();
  const { mod, ctx } = resolve(parsed);
  const r = role();
  const meta = mod.meta || { group: 'RCS', title: '工作台', subtitle: '', perm: '' };
  const key = activeKey(parsed.head, ctx);
  const path = location.hash;
  const keepY = window.scrollY;

  const crumb = `<span class="muted">${esc(meta.group)}</span> / <b>${esc(meta.title)}</b>${ctx.taskId ? ` <span class="mono muted">${esc(ctx.taskId)}</span>` : ''}`;
  const app = document.getElementById('app');
  app.className = '';
  app.innerHTML = `<div class="app-shell">
    ${sidebar(key)}
    <div class="main">
      ${topbar(crumb)}
      <main id="page-root" class="page"></main>
    </div>
  </div>`;

  const root = app.querySelector('#page-root');
  if (!can(r, meta.perm)) {
    // D18 六视图（system/takeover）页面本身不改权限，但要让用户看懂缺什么：
    // 默认「调度员」没有 system.read，需要切到运营只读角色。
    const permHint = (parsed.head === 'system' && ctx.sub === 'takeover')
      ? '六视图需要动作码 system.read（运营只读角色：只读访客 / 运维）；默认「调度员」不含该动作码，可在左侧「角色」切换后重试。'
      : '';
    root.innerHTML = `<div class="card"><div class="card-body">
      ${notice('warn', `权限不足：需要动作码 ${esc(meta.perm)}（${esc(permLabel(meta.perm))}）`,
        `${permHint ? `${permHint}<br>` : ''}控制台按钮按 22 契约 §3.2 的动作码收敛，服务端会在 rcs-core 的 console_grants 中校验 SITE 级授权行，`
        + '缺失时返回 403 ACTION_ACCESS_DENIED；区域级（DOMAIN/AREA）授权行本期不参与鉴权。')}
      <div class="mt10"><button class="btn sm" data-go="#/overview">返回总览</button></div>
    </div></div>`;
  } else if (meta.needsCreds && !hasCredentials()) {
    root.innerHTML = `<div class="card"><div class="card-body">${needsCredentialsState()}</div></div>`;
  } else {
    root.innerHTML = mod.render(ctx);
    if (mod.mount) mod.mount(root, ctx).catch((err) => {
      const slot = root.querySelector('[data-page-slot]');
      if (slot) slot.innerHTML = `<div class="state error"><div class="title">页面渲染失败</div><div class="desc">${esc(err.message)}</div></div>`;
    });
  }
  bindShell(app);
  window.scrollTo({ top: path === lastPath ? keepY : 0, behavior: 'instant' });
  lastPath = path;
}

// 让页面模块复用路由跳转与小工具。
export { render };

window.addEventListener('hashchange', render);

// renderShell 只重建侧栏与顶栏（导航徽标/依赖灯/角色），不重新 mount 页面：
// 避免 refreshRuntime 之后整页重绘导致首屏同一 GET 发两遍。
function renderShell() {
  const parsed = parseHash();
  const { mod, ctx } = resolve(parsed);
  const meta = mod.meta || { group: 'RCS', title: '工作台', subtitle: '', perm: '' };
  const key = activeKey(parsed.head, ctx);
  const crumb = `<span class="muted">${esc(meta.group)}</span> / <b>${esc(meta.title)}</b>${ctx.taskId ? ` <span class="mono muted">${esc(ctx.taskId)}</span>` : ''}`;
  const app = document.getElementById('app');
  const shell = app && app.querySelector('.app-shell');
  if (!shell) return;
  const side = shell.querySelector('.sidebar');
  const top = shell.querySelector('.topbar');
  if (side) side.outerHTML = sidebar(key);
  if (top) top.outerHTML = topbar(crumb);
  bindShell(app);
}

// 角色/主题/健康摘要变化时只刷新侧栏与顶栏，避免整页重绘打断输入或重复拉取数据。
subscribe(renderShell);

applyTheme(state.theme);
// 首屏：无 hash 时用 replaceState 补齐默认路由，避免赋值 location.hash 触发 hashchange 造成二次渲染。
if (!location.hash) history.replaceState(null, '', '#/overview');
render();
if (hasCredentials()) refreshRuntime();
