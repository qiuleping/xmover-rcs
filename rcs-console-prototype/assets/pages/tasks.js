// 任务管理（列表）
import {
  card, table, badge, taskStateBadge, wmsBadge, apiPanel, esc, toast, openModal,
  confirmDialog, emptyState, notice,
} from '../ui.js';
import { WMS_SAMPLES } from '../mock.js';

export const meta = {
  title: '任务管理',
  group: '运营',
  subtitle: '按内部 TaskView 与 V2.13 投影双视角管理任务；取消/改优先级受 WAIT_ONLY 条件约束。',
};

const FILTER = { q: '', state: 'all', priority: 'all', source: 'all', domain: 'all' };

const STATE_LABEL = {
  TASK_ACCEPTED: '已受理', TASK_WAITING_DEPENDENCY: '等依赖', TASK_READY: '待调度',
  TASK_ASSIGNED: '已分配', TASK_RUNNING: '执行中', TASK_PAUSED: '已暂停',
  TASK_CANCELING: '取消中', TASK_RECONCILING: '待对账', TASK_SUCCEEDED: '已完成',
  TASK_FAILED: '失败', TASK_CANCELED: '已取消',
};

function ts(d) {
  if (!d) return '—';
  const date = d instanceof Date ? d : new Date(d);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(date.getMonth() + 1)}-${p(date.getDate())} ${p(date.getHours())}:${p(date.getMinutes())}:${p(date.getSeconds())}`;
}

function filtered(store) {
  return store.tasks.filter((t) => {
    if (FILTER.state !== 'all' && t.state !== FILTER.state) return false;
    if (FILTER.priority !== 'all' && t.priorityClass !== FILTER.priority) return false;
    if (FILTER.source !== 'all' && t.sourceId !== FILTER.source) return false;
    if (FILTER.domain !== 'all') {
      const v = t.vehicleId ? store.vehicle(t.vehicleId) : null;
      if (!v || v.domainId !== FILTER.domain) return false;
    }
    if (FILTER.q) {
      const q = FILTER.q.toLowerCase();
      const hay = `${t.taskId} ${t.externalTaskId} ${t.vehicleId || ''} ${t.currentStepId || ''} ${t.batchId || ''}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });
}

function dueCell(t) {
  if (!t.dueAt) return '<span class="muted-2">—</span>';
  const due = new Date(t.dueAt);
  const terminal = ['TASK_SUCCEEDED', 'TASK_FAILED', 'TASK_CANCELED'].includes(t.state);
  const overdue = !terminal && due.getTime() < Date.now();
  return `<span class="tiny mono" style="${overdue ? 'color:#fca5a5' : ''}">${ts(due)}</span>${overdue ? '<div class="sub tiny" style="color:#fca5a5">已逾期</div>' : ''}`;
}

function rowsHtml(store) {
  const rows = filtered(store);
  if (!rows.length) {
    return `<tr><td class="empty-row" colspan="12">没有符合筛选条件的任务<div class="tiny muted-2 mt6">清空搜索或切换状态/域筛选；也可用右上角「模拟 WMS 提交」新建一条演示任务</div></td></tr>`;
  }
  return rows.map((t) => {
    const abn = t.state === 'TASK_RECONCILING' || t.state === 'TASK_FAILED';
    const v = t.vehicleId ? store.vehicle(t.vehicleId) : null;
    return `<tr class="clickable ${abn ? '' : ''}" data-task="${esc(t.taskId)}">
      <td>
        <div class="mono">${esc(t.externalTaskId)}</div>
        <div class="tiny muted-2 mono">${esc(t.taskId)}${t.batchId ? ` · ${esc(t.batchId)}` : ''}</div>
      </td>
      <td>${taskStateBadge(t.state)}</td>
      <td>${wmsBadge(t.wmsStatus.state)}</td>
      <td class="tiny">${esc((t.priorityClass || '').replace('TASK_PRIORITY_', '').toLowerCase() || '—')}</td>
      <td class="mono tiny">${esc(t.vehicleId || '—')}</td>
      <td class="mono tiny">${esc(v ? v.domainId : '—')}</td>
      <td>${dueCell(t)}</td>
      <td class="tiny">${t.blockedByTaskIds.length ? t.blockedByTaskIds.map((id) => `<a class="mono" data-go="#/tasks/${esc(id)}">${esc(id)}</a>`).join('、') : (t.reason ? `<span class="mono tiny" title="${esc(t.reason.message)}">${esc(t.reason.code)}</span>` : '—')}</td>
      <td class="tiny">${esc((t.steps.find((s) => s.stepId === t.currentStepId) || {}).title || '—')}</td>
      <td class="num mono">v${t.taskVersion}</td>
      <td class="tiny mono">${ts(t.updatedAt)}</td>
      <td class="nowrap">
        ${abn ? `<button class="btn sm danger" data-act="takeover" data-id="${esc(t.taskId)}">接管</button>` : ''}
        ${['TASK_ACCEPTED', 'TASK_READY', 'TASK_WAITING_DEPENDENCY'].includes(t.state) ? `<button class="btn sm" data-act="priority" data-id="${esc(t.taskId)}">改优先级</button>` : ''}
        ${['TASK_RUNNING'].includes(t.state) ? `<button class="btn sm" data-act="pause" data-id="${esc(t.taskId)}">暂停</button>` : ''}
        ${['TASK_PAUSED'].includes(t.state) ? `<button class="btn sm" data-act="resume" data-id="${esc(t.taskId)}">恢复</button>` : ''}
      </td>
    </tr>`;
  }).join('');
}

function counts(store) {
  const c = {};
  store.tasks.forEach((t) => { c[t.state] = (c[t.state] || 0) + 1; });
  return c;
}

function openWmsSubmit(store) {
  const sample = JSON.stringify(WMS_SAMPLES.publish.body, null, 2);
  openModal({
    title: '模拟 WMS 接入 · POST /ep/rcs/v2.0/task',
    wide: true,
    body: `
      ${notice('warn', '这是原型模拟提交', '不会发送任何网络请求；受理后按 02 §2 的任务生命周期逐步推进，用于评审状态与回传展示。')}
      <div class="mt10 field">
        <label for="wmsBody">V2.13 请求报文（PascalCase，可编辑）</label>
        <textarea id="wmsBody" rows="14" spellcheck="false">${esc(sample)}</textarea>
        <div class="help">必填：ReqId / ClientId / ReqTime / Data.Id / Data.Tasks[].Type、Station、Layer</div>
      </div>
      <div class="grid two">
        <div class="tiny muted">
          <div class="strong small mb6">受理后的映射</div>
          Data.Id → externalTaskId；Data.Tasks 按原序 → program.actions；<br>
          Priority → priorityClass；Station+Layer → 发布版本中的 stationPointId。
        </div>
        <div class="tiny muted">
          <div class="strong small mb6">预期结果</div>
          HTTP 200 + <span class="mono">IsSuccess: true</span>，TaskView.state=ACCEPTED，wmsStatus=wait。
        </div>
      </div>
      <div class="mt14" id="wmsError"></div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" id="wmsSubmit">提交并受理</button>',
    onMount: (wrap) => {
      wrap.querySelector('#wmsSubmit').addEventListener('click', () => {
        const raw = wrap.querySelector('#wmsBody').value;
        let payload;
        try {
          payload = JSON.parse(raw);
          if (!payload.ReqId || !payload.ClientId || !payload.Data || !Array.isArray(payload.Data.Tasks)) {
            throw new Error('缺少 ReqId / ClientId / Data.Tasks');
          }
          payload.Data.Tasks.forEach((t) => {
            if (!t.Type || !t.Station || t.Layer == null) throw new Error('Tasks 元素缺少 Type / Station / Layer');
          });
        } catch (e) {
          wrap.querySelector('#wmsError').innerHTML = notice('danger', '报文校验失败', esc(e.message));
          return;
        }
        const task = store.submitWmsTask(payload);
        wrap.remove();
        toast('任务已受理', `externalTaskId=${task.externalTaskId} · SubmitTask 返回 CREATED`, 'ok');
        store.navigate(`#/tasks/${task.taskId}`);
      });
    },
  });
}

function openPriority(store, taskId) {
  const t = store.task(taskId);
  openModal({
    title: `调整优先级 · ${t.externalTaskId}`,
    body: `
      ${notice('', 'V2.13 WAIT_ONLY', '仅 wait 状态且无生效授权的任务可调整；进入分配或授权阶段后返回业务拒绝（ErrorCode=4）。')}
      <div class="field mt10">
        <label>目标优先级（TaskPriorityClass）</label>
        <select id="prioSel">
          <option value="TASK_PRIORITY_HIGH">high（高）</option>
          <option value="TASK_PRIORITY_NORMAL" ${t.priorityClass === 'TASK_PRIORITY_NORMAL' ? 'selected' : ''}>normal（普通）</option>
          <option value="TASK_PRIORITY_LOW">low（低）</option>
          <option value="TASK_PRIORITY_NONE">none（暂不执行）</option>
        </select>
        <div class="help">none 会保持 wait 且不进入可分配队列；改回可执行优先级后需满足依赖才重新参与调度。</div>
      </div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" id="prioOk">提交</button>',
    onMount: (wrap) => {
      wrap.querySelector('#prioOk').addEventListener('click', () => {
        const cls = wrap.querySelector('#prioSel').value;
        const r = store.changePriority(taskId, cls);
        wrap.remove();
        toast(r.ok ? '优先级已提交' : '业务拒绝', r.msg, r.ok ? 'ok' : 'danger');
      });
    },
  });
}

async function openTakeover(store, taskId) {
  const t = store.task(taskId);
  const ok = await confirmDialog({
    title: `发起人工接管 · ${t.externalTaskId}`,
    message: `将关闭该车辆的新分配并冻结相关授权，等待现场确认进入约定模式。任务当前状态：${t.state}。`,
    detail: `${notice('warn', '接管影响', `<ul>
      <li>车辆 ${esc(t.vehicleId || '—')} 派发门禁关闭</li>
      <li>相关资源保留容量保护，不自动释放</li>
      <li>接管期间任务不可取消或改优先级</li></ul>`)}`,
    confirmText: '发起接管并冻结',
    tone: 'danger',
    needPerm: 'takeover.request',
    session: store,
  });
  if (!ok) return;
  if (!store.can('takeover.request')) { toast('403 SITE_ACCESS_DENIED', '当前角色无 takeover.request 权限', 'danger'); return; }
  const tk = store.startTakeover({ scopeType: 'vehicle', scopeId: t.vehicleId || t.taskId, reason: t.reason ? t.reason.message : '调度员发起人工接管', taskId });
  toast('接管已发起', `${tk.takeoverId} · 状态 PREPARED，等待现场确认`, 'warn');
  store.navigate(`#/takeover/${tk.takeoverId}`);
}

export function render(store) {
  const c = counts(store);
  const chips = [
    { key: 'all', label: '全部', n: store.tasks.length },
    { key: 'TASK_RUNNING', label: '执行中', n: c.TASK_RUNNING || 0 },
    { key: 'TASK_WAITING_DEPENDENCY', label: '等依赖', n: c.TASK_WAITING_DEPENDENCY || 0 },
    { key: 'TASK_READY', label: '待调度', n: c.TASK_READY || 0 },
    { key: 'TASK_RECONCILING', label: '待对账', n: c.TASK_RECONCILING || 0 },
    { key: 'TASK_SUCCEEDED', label: '已完成', n: c.TASK_SUCCEEDED || 0 },
    { key: 'TASK_CANCELED', label: '已取消', n: c.TASK_CANCELED || 0 },
  ];

  const sources = [...new Set(store.tasks.map((t) => t.sourceId))];

  return `
  <div class="page-head">
    <div>
      <h1>任务管理</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <button class="btn" id="openWms">模拟 WMS 提交</button>
      <button class="btn ghost" data-go="#/wms">接口与报文</button>
    </div>
  </div>

  <div class="wrap-gap section">
    ${chips.map((ch) => `<button class="chip clickable ${FILTER.state === ch.key ? 'active' : ''}" data-state="${ch.key}">${esc(ch.label)}<span class="mono tiny muted">${ch.n}</span></button>`).join('')}
  </div>

  ${card({
    title: '任务列表',
    hint: '内部状态 + V2.13 投影',
    right: '<span class="tiny muted-2">按更新时间倒序 · 模拟数据</span>',
    flush: true,
    body: `<div class="toolbar">
      <div class="search grow"><input id="q" type="search" placeholder="搜索 taskId / externalTaskId / 车辆" value="${esc(FILTER.q)}"></div>
      <select id="prio" style="width:150px">
        <option value="all">全部优先级</option>
        ${['HIGH', 'NORMAL', 'LOW', 'NONE'].map((p) => `<option value="TASK_PRIORITY_${p}" ${FILTER.priority === `TASK_PRIORITY_${p}` ? 'selected' : ''}>${p.toLowerCase()}</option>`).join('')}
      </select>
      <select id="src" style="width:150px">
        <option value="all">全部来源</option>
        ${sources.map((s) => `<option value="${esc(s)}" ${FILTER.source === s ? 'selected' : ''}>${esc(s)}</option>`).join('')}
      </select>
      <select id="domain" style="width:150px">
        <option value="all">全部调度域</option>
        ${store.domains.map((d) => `<option value="${esc(d.domainId)}" ${FILTER.domain === d.domainId ? 'selected' : ''}>${esc(d.domainId)}</option>`).join('')}
      </select>
      <button class="btn sm ghost" id="reset">重置</button>
      <span class="tiny muted-2" id="count">${filtered(store).length} 条</span>
    </div>
    ${table({
      columns: [
        { label: '任务', width: '190px' },
        { label: '内部状态', width: '98px' },
        { label: 'WMS 投影', width: '96px' },
        { label: '优先级', width: '70px' },
        { label: '车辆', width: '120px' },
        { label: '调度域', width: '82px' },
        { label: '截止 dueAt', width: '116px' },
        { label: '阻塞来源', width: '150px' },
        { label: '当前步骤', width: '200px' },
        { label: '版本', cls: 'num', width: '50px' },
        { label: '更新时间', width: '112px' },
        { label: '操作', width: '170px' },
      ],
      rows: [],
      bodyHtml: rowsHtml(store),
      bodyId: 'taskBody',
    })}
  `})}

  <div class="mt14">${apiPanel([
    { path: 'gRPC TaskControl.GetTask', status: 'grpc', note: '按 taskId 或 externalTaskId 查单条 TaskView；无列表/分页' },
    { path: 'gRPC TaskControl.ControlTask', status: 'grpc', note: 'CANCEL / PAUSE / RESUME / CHANGE_PRIORITY / ARCHIVE（operationId 去重、expectedTaskVersion）' },
    { path: 'POST /ep/rcs/v2.0/task/cancel · /priority · /clear', status: 'wms', note: '仅 WMS 入口：PrincipalId=ClientId、固定 WAIT_ONLY/ARCHIVE，控制台不得调用' },
    { path: 'POST /ep/rcs/v2.0/task/status', status: 'wms', note: '仅 WMS 按外部 ID 查询投影；控制台不走此入口' },
    { path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', status: 'none', note: '待建管理路由：body {action, expectedTaskVersion, reason, operationId}，返回 OperationView；权限 task.control / task.archive' },
    { path: 'GET /tasks?state=&domainId=&pageToken=', status: 'none', note: '列表、分页、按域/批次筛选无 HTTP 或 gRPC 出口' },
    { path: '任务实时推送', status: 'none', note: '无 WebSocket/SSE；原型以本地状态模拟' },
  ])}</div>`;
}

export function mount(root, store) {
  root.querySelector('#openWms')?.addEventListener('click', () => openWmsSubmit(store));

  root.querySelectorAll('[data-state]').forEach((el) => {
    el.addEventListener('click', () => {
      FILTER.state = el.getAttribute('data-state');
      root.querySelectorAll('[data-state]').forEach((x) => x.classList.toggle('active', x === el));
      refresh();
    });
  });

  const q = root.querySelector('#q');
  q?.addEventListener('input', () => { FILTER.q = q.value.trim(); refresh(); });
  root.querySelector('#prio')?.addEventListener('change', (e) => { FILTER.priority = e.target.value; refresh(); });
  root.querySelector('#src')?.addEventListener('change', (e) => { FILTER.source = e.target.value; refresh(); });
  root.querySelector('#domain')?.addEventListener('change', (e) => { FILTER.domain = e.target.value; refresh(); });
  root.querySelector('#reset')?.addEventListener('click', () => {
    FILTER.q = ''; FILTER.state = 'all'; FILTER.priority = 'all'; FILTER.source = 'all'; FILTER.domain = 'all';
    q.value = '';
    root.querySelector('#prio').value = 'all';
    root.querySelector('#src').value = 'all';
    root.querySelector('#domain').value = 'all';
    root.querySelectorAll('[data-state]').forEach((x) => x.classList.toggle('active', x.getAttribute('data-state') === 'all'));
    refresh();
  });

  function refresh() {
    const body = root.querySelector('#taskBody');
    if (body) body.innerHTML = rowsHtml(store);
    const count = root.querySelector('#count');
    if (count) count.textContent = `${filtered(store).length} 条`;
  }

  const body = root.querySelector('#taskBody');
  body?.addEventListener('click', async (e) => {
    const actBtn = e.target.closest('[data-act]');
    if (actBtn) {
      e.stopPropagation();
      const id = actBtn.getAttribute('data-id');
      const act = actBtn.getAttribute('data-act');
      if (act === 'priority') openPriority(store, id);
      if (act === 'takeover') openTakeover(store, id);
      if (act === 'pause') {
        const r = store.pauseTask(id);
        toast(r.ok ? '已提交暂停' : '拒绝', r.msg, r.ok ? 'ok' : 'danger');
      }
      if (act === 'resume') {
        const r = store.resumeTask(id);
        toast(r.ok ? '已提交恢复' : '拒绝', r.msg, r.ok ? 'ok' : 'danger');
      }
      return;
    }
    const tr = e.target.closest('[data-task]');
    if (tr) store.navigate(`#/tasks/${tr.getAttribute('data-task')}`);
  });
}
