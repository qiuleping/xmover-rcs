// 应用外壳：侧边导航、路由、角色切换、时钟与全局状态联动。
import { store } from './store.js';
import { esc, toast } from './ui.js';
import * as overview from './pages/overview.js';
import * as tasks from './pages/tasks.js';
import * as taskDetail from './pages/task-detail.js';
import * as wms from './pages/wms.js';
import * as fleet from './pages/fleet.js';
import * as maps from './pages/maps.js';
import * as policy from './pages/policy.js';
import * as alarms from './pages/alarms.js';
import * as takeover from './pages/takeover.js';
import * as reports from './pages/reports.js';
import * as system from './pages/system.js';

const NAV = [
  {
    group: '态势',
    items: [{ key: 'overview', label: '总览 · 实时态势', hash: '#/overview' }],
  },
  {
    group: '运营',
    items: [
      { key: 'tasks', label: '任务管理', hash: '#/tasks', badge: 'task' },
      { key: 'wms', label: 'WMS 接入与回传', hash: '#/wms', badge: 'outbox' },
      { key: 'alarms', label: '告警与事件', hash: '#/alarms', badge: 'alarm' },
      { key: 'takeover', label: '人工接管', hash: '#/takeover', badge: 'takeover' },
    ],
  },
  {
    group: '资产',
    items: [
      { key: 'fleet/vehicles', label: '车辆监控', hash: '#/fleet/vehicles' },
      { key: 'fleet/facilities', label: '设施监控', hash: '#/fleet/facilities' },
      { key: 'fleet/resources', label: '资源与交通', hash: '#/fleet/resources' },
    ],
  },
  {
    group: '配置',
    items: [
      { key: 'maps', label: '地图与版本发布', hash: '#/maps' },
      { key: 'policy', label: '调度策略与参数', hash: '#/policy' },
    ],
  },
  {
    group: '治理',
    items: [
      { key: 'reports', label: '报表与统计', hash: '#/reports' },
      { key: 'system', label: '系统与权限', hash: '#/system' },
    ],
  },
];

function parseHash() {
  const raw = (location.hash || '#/overview').replace(/^#\/?/, '');
  const [pathPart, query = ''] = raw.split('?');
  const [head, ...rest] = pathPart.split('/');
  const q = {};
  new URLSearchParams(query).forEach((v, k) => { q[k] = v; });
  return { head: head || 'overview', rest: rest.filter(Boolean), q };
}

function resolve(head) {
  switch (head) {
    case 'overview': return { module: overview, key: 'overview' };
    case 'task': case 'tasks': return { module: tasks, key: 'tasks' };
    case 'wms': return { module: wms, key: 'wms' };
    case 'fleet': return { module: fleet, key: 'fleet' };
    case 'maps': return { module: maps, key: 'maps' };
    case 'policy': return { module: policy, key: 'policy' };
    case 'alarms': return { module: alarms, key: 'alarms' };
    case 'takeover': return { module: takeover, key: 'takeover' };
    case 'reports': return { module: reports, key: 'reports' };
    case 'system': return { module: system, key: 'system' };
    default: return { module: overview, key: 'overview' };
  }
}

function navBadge(kind) {
  if (kind === 'alarm') {
    const n = store.alarms.filter((a) => a.status === 'active').length;
    return n ? `<span class="nav-badge">${n}</span>` : '';
  }
  if (kind === 'task') {
    const n = store.tasks.filter((t) => ['TASK_RECONCILING', 'TASK_FAILED'].includes(t.state)).length;
    return n ? `<span class="nav-badge">${n}</span>` : '';
  }
  if (kind === 'outbox') {
    const n = store.outbox.totalPending + store.outbox.totalReview;
    return n ? `<span class="nav-badge neutral">${n}</span>` : '';
  }
  if (kind === 'takeover') {
    const n = store.takeovers.filter((t) => t.state !== 'CLOSED').length;
    return n ? `<span class="nav-badge neutral">${n}</span>` : '';
  }
  return '';
}

function sidebar(activeKey) {
  return `<aside class="sidebar">
    <div class="brand">
      <div class="brand-mark">RCS</div>
      <div>
        <div class="brand-title">调度运营工作台</div>
        <div class="brand-sub">xmover-rcs 2.0 · 原型</div>
      </div>
    </div>
    ${NAV.map((g) => `<div class="nav-group">
      <div class="nav-group-title">${esc(g.group)}</div>
      ${g.items.map((it) => {
        const current = (location.hash || '').split('?')[0];
        const isActive = activeKey === 'fleet' ? current === it.hash : it.key === activeKey;
        return `<div class="nav-item ${isActive ? 'active' : ''}" data-go="${it.hash}">
          <span class="dot"></span><span>${esc(it.label)}</span>${navBadge(it.badge)}
        </div>`;
      }).join('')}
    </div>`).join('')}
    <div class="sidebar-foot">
      <div class="row"><span>站点</span><b>${esc(store.site.siteId)}</b></div>
      <div class="row"><span>激活版本</span><b class="mono">${esc(store.site.activeActivationId)}</b></div>
      <div class="row"><span>生产模式</span><b>${esc(store.production.mode)}</b></div>
      <div class="row"><span>派发代次</span><b class="mono">${store.production.dispatchEpoch}</b></div>
      <div class="row mt6"><a href="./设计说明.md" target="_blank" class="tiny">设计说明（Markdown）</a></div>
      <div class="row"><span class="tiny">原型数据均为模拟</span></div>
    </div>
  </aside>`;
}

function topbar(meta, crumb) {
  const role = store.role();
  const alarmCount = store.alarms.filter((a) => a.status === 'active').length;
  return `<header class="topbar">
    <div class="crumb">${crumb}</div>
    <div class="topbar-spacer"></div>
    <span class="sim-flag"><span class="pulse"></span>交互原型 · 模拟数据</span>
    <span class="conn"><span class="led ${store.dependencies.some((d) => !d.reachable) ? 'warn' : ''}"></span><span class="conn-text">core / map / periph 可达</span></span>
    <span class="clock" id="clock">--:--:--</span>
    <button class="alert-bell" data-go="#/alarms" title="活动告警">告警${alarmCount ? `<span class="count">${alarmCount}</span>` : ''}</button>
    <div class="role-switch">
      <label for="roleSel">角色</label>
      <select id="roleSel" title="${esc(role.desc)}">
        ${store.roles.map((r) => `<option value="${r.roleId}" ${r.roleId === store.roleId ? 'selected' : ''}>${esc(r.name)}</option>`).join('')}
      </select>
    </div>
  </header>`;
}

function bindShell(root) {
  root.querySelectorAll('[data-go]').forEach((el) => {
    el.addEventListener('click', (e) => {
      e.preventDefault();
      store.navigate(el.getAttribute('data-go'));
    });
  });
  const sel = root.querySelector('#roleSel');
  if (sel) {
    sel.addEventListener('change', () => {
      store.setRole(sel.value);
      toast('已切换角色', `当前角色：${store.role().name} · 按钮按权限收敛`, 'ok');
    });
  }
  tickClock();
}

function tickClock() {
  const el = document.getElementById('clock');
  if (!el) return;
  const d = new Date();
  const p = (n) => String(n).padStart(2, '0');
  el.textContent = `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}
setInterval(tickClock, 1000);

let lastPath = '';

function render() {
  const { head, rest, q } = parseHash();
  const path = location.hash;
  const sameRoute = path === lastPath;
  const keepY = window.scrollY;
  const { module, key } = resolve(head);
  const app = document.getElementById('app');
  app.classList.remove('app-loading');

  let pageModule = module;
  let params = { rest, q };
  // 任务详情：/tasks/{taskId}
  if (key === 'tasks' && rest.length && rest[0] !== 'new') {
    pageModule = taskDetail;
    params = { taskId: decodeURIComponent(rest[0]) };
  }
  if (key === 'fleet') {
    params = {
      sub: rest[0] === 'facilities' ? 'facilities' : rest[0] === 'resources' ? 'resources' : 'vehicles',
      domain: q.domain || '',
      focus: q.focus || '',
    };
  }
  if (key === 'wms') params = { sub: rest[0] || '' };
  if (key === 'system') params = { sub: rest[0] || 'services' };

  const meta = pageModule.meta || { title: 'RCS 调度运营工作台', subtitle: '' };
  const crumb = `<span class="muted">${esc(meta.group || 'RCS')}</span> / <b>${esc(meta.title)}</b>${params.taskId ? ` <span class="mono muted">${esc(params.taskId)}</span>` : ''}`;

  const closedGates = Object.entries(store.production.gates).filter(([, g]) => g.state !== 'OPEN');
  const gateBanner = closedGates.length ? `<div class="notice danger" style="margin:12px 20px 0">
      <div class="n-title">门禁未就绪：${closedGates.map(([k, g]) => `${k}=${g.state}`).join(' · ')}</div>
      写入 / 派发关闭期间，业务请求返回 <span class="mono">503 SITE_NOT_READY</span>；请到
      <a data-go="#/system/takeover">系统 · 站点接管（D18）</a> 查看降级授权与对账进度。
    </div>` : '';

  app.innerHTML = `<div class="app-shell">
    ${sidebar(key)}
    <div class="main">
      ${topbar(meta, crumb)}
      ${gateBanner}
      <main id="page-root" class="page">${pageModule.render(store, params)}</main>
    </div>
  </div>`;

  bindShell(app);
  if (pageModule.mount) pageModule.mount(app.querySelector('#page-root'), store, params);
  if (sameRoute) window.scrollTo({ top: keepY, behavior: 'instant' });
  else window.scrollTo({ top: 0, behavior: 'instant' });
  lastPath = path;
}

store.subscribe(render);
window.addEventListener('hashchange', () => render());

if (!location.hash) location.hash = '#/overview';
render();
