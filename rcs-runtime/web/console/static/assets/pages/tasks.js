// 任务管理（列表）：只读骨架。
//
// 现状：rcs-api 没有任务列表/分页/筛选的 HTTP 出口（设计说明 §7.1 第 1 条），
// 单任务查询 TaskControl.GetTask 仅内部 gRPC；V2.13 五条路由属 WMS 专用入口，控制台不得调用。
// 因此本页用原型数据兜底并显式标注，行内写操作按 Q11 走「接口待接入」交互。

import { FIXTURE_SOURCE, TASKS } from '../fixtures.js';
import { openTaskControl } from '../actions.js';
import { role } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, taskStateBadge, apiPanel, sourceBanner, esc,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '任务管理',
  subtitle: '按内部 TaskView 与 V2.13 投影双视角找任务；列表接口未落地，当前为原型兜底数据。',
  perm: 'task.read',
  mock: true,
};

const FILTER = { q: '', state: 'all', priority: 'all', source: 'all' };

const STATE_OPTIONS = [
  ['all', '全部状态'], ['TASK_ACCEPTED', '已受理'], ['TASK_READY', '待调度'],
  ['TASK_RUNNING', '执行中'], ['TASK_PAUSED', '已暂停'], ['TASK_RECONCILING', '待对账'],
  ['TASK_SUCCEEDED', '已完成'], ['TASK_FAILED', '失败'],
];

function fmtTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

function filtered() {
  return TASKS.filter((t) => {
    if (FILTER.state !== 'all' && t.state !== FILTER.state) return false;
    if (FILTER.priority !== 'all' && t.priorityClass !== FILTER.priority) return false;
    if (FILTER.source !== 'all' && t.sourceId !== FILTER.source) return false;
    if (FILTER.q) {
      const hay = `${t.taskId} ${t.externalTaskId} ${t.vehicleId || ''} ${t.currentStepId || ''}`.toLowerCase();
      if (!hay.includes(FILTER.q.toLowerCase())) return false;
    }
    return true;
  });
}

// actionButtons 生成行内写操作：Q11 任务控制走留桩交互，接管不在本版范围。
function actionButtons(t) {
  const r = role();
  const controlOk = can(r, 'task.control');
  const btn = (act, label, cls = '') =>
    `<button class="btn sm ${cls}" data-act="${act}" data-id="${t.taskId}"
      ${controlOk ? '' : `disabled title="需要权限码 task.control"`}>${label}</button>`;
  const items = [];
  if (['TASK_RUNNING', 'TASK_ASSIGNED'].includes(t.state)) items.push(btn('PAUSE', '暂停'));
  if (t.state === 'TASK_PAUSED') items.push(btn('RESUME', '恢复'));
  if (['TASK_ACCEPTED', 'TASK_READY', 'TASK_WAITING_DEPENDENCY'].includes(t.state)) {
    items.push(btn('CHANGE_PRIORITY', '改优先级'));
    items.push(btn('CANCEL', '取消'));
  }
  if (['TASK_RECONCILING', 'TASK_FAILED'].includes(t.state)) {
    items.push(`<button class="btn sm danger" disabled title="人工接管接口待接入（Q3/Q11 接管单契约未落地）">接管<span class="stub">待接入</span></button>`);
  }
  return items.join(' ') || '<span class="muted-2 tiny">—</span>';
}

function rowsHtml() {
  const rows = filtered();
  if (!rows.length) {
    return `<tr><td class="empty-row" colspan="11">没有符合筛选条件的任务
      <div class="tiny muted-2 mt6">清空搜索或切换状态/来源筛选；列表接口落地后可支持服务端分页与域筛选</div></td></tr>`;
  }
  return rows.map((t) => {
    const terminal = ['TASK_SUCCEEDED', 'TASK_FAILED', 'TASK_CANCELED'].includes(t.state);
    const overdue = t.dueAt && !terminal && new Date(t.dueAt).getTime() < Date.now();
    const step = (t.steps.find((s) => s.stepId === t.currentStepId) || {}).title || '—';
    return `<tr class="clickable" data-task="${esc(t.taskId)}">
      <td><div class="mono">${esc(t.externalTaskId)}</div>
        <div class="tiny muted-2 mono">${esc(t.taskId)}</div></td>
      <td>${taskStateBadge(t.state)}</td>
      <td><span class="badge mono">${esc(t.wmsStatus.state)}</span></td>
      <td class="tiny">${esc((t.priorityClass || '').replace('TASK_PRIORITY_', '').toLowerCase())}</td>
      <td class="mono tiny">${esc(t.vehicleId || '—')}</td>
      <td class="tiny">${overdue ? `<span style="color:var(--danger)">${esc(fmtTime(t.dueAt))}</span><div class="tiny">已逾期</div>` : esc(fmtTime(t.dueAt))}</td>
      <td class="tiny">${t.blockedByTaskIds.length ? t.blockedByTaskIds.map((id) => `<span class="mono">${esc(id)}</span>`).join('、')
        : (t.reason ? `<span class="mono tiny" title="${esc(t.reason.message)}">${esc(t.reason.code)}</span>` : '—')}</td>
      <td class="tiny">${esc(step)}</td>
      <td class="num mono">v${esc(t.taskVersion)}</td>
      <td class="tiny mono">${esc(fmtTime(t.updatedAt))}</td>
      <td class="nowrap">${actionButtons(t)}</td>
    </tr>`;
  }).join('');
}

export function render() {
  const filters = `<div class="row mb10" style="flex-wrap:wrap">
    <input class="input" id="taskQ" placeholder="搜索 taskId / 外部单号 / 车辆 / 步骤" style="min-width:260px">
    <select class="select" id="taskState">${STATE_OPTIONS.map(([v, l]) => `<option value="${v}">${l}</option>`).join('')}</select>
    <select class="select" id="taskPriority">
      <option value="all">全部优先级</option>
      <option value="TASK_PRIORITY_HIGH">HIGH</option>
      <option value="TASK_PRIORITY_NORMAL">NORMAL</option>
    </select>
    <select class="select" id="taskSource">
      <option value="all">全部来源</option>
      <option value="WMS-01">WMS-01</option>
      <option value="WMS-02">WMS-02</option>
    </select>
    <span class="spacer"></span>
    <button class="btn sm" disabled title="V2.13 五条路由属 WMS 专用入口，控制台不得调用">模拟 WMS 提交<span class="stub">仅 WMS</span></button>
  </div>`;

  const columns = [
    { label: '任务 / 外部单号' }, { label: '内部状态' }, { label: 'V2.13 投影' },
    { label: '优先级' }, { label: '车辆' }, { label: '截止' }, { label: '阻塞/原因' },
    { label: '当前步骤' }, { label: '版本' }, { label: '更新时间' }, { label: '操作' },
  ];
  // 表头 11 列，与行内单元格数量保持一致（空态 colspan 用 11）。
  const header = `<div class="table-wrap"><table class="data"><thead><tr>
    ${columns.map((c) => `<th>${esc(c.label)}</th>`).join('')}
  </tr></thead><tbody id="taskRows">${rowsHtml()}</tbody></table></div>`;

  return `
    ${pageHead(meta.title, meta.subtitle, '<a class="btn sm" href="#/wms/outbox">回传处置</a>')}
    ${sourceBanner('mock', FIXTURE_SOURCE.note)}
    <div class="mt14">
      ${card({
        title: '任务列表',
        hint: '来源：原型兜底（无 HTTP 列表接口）',
        right: '<span class="badge info">点击行进入详情</span>',
        body: `${filters}${header}`,
        flush: false,
      })}
    </div>
    ${apiPanel([
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/tasks', note: '列表/分页/筛选接口待建（§7.1 第 1 条），本页为原型兜底' },
      { status: 'grpc', path: 'TaskControl.GetTask', note: '仅按 ID 查询，且只有内部 gRPC，浏览器不可直连' },
      { status: 'doc', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: 'Q11 已定稿契约，后端未实现；行内控制按钮仅做交互留桩' },
      { status: 'wms', path: 'POST /ep/rcs/v2.0/task/{cancel,priority,clear}', note: 'WMS 专用入口（PrincipalId=ClientId、固定 WAIT_ONLY/ARCHIVE），控制台不得调用' },
    ])}`;
}

export async function mount(root) {
  const tbody = root.querySelector('#taskRows');
  const q = root.querySelector('#taskQ');
  const st = root.querySelector('#taskState');
  const pr = root.querySelector('#taskPriority');
  const so = root.querySelector('#taskSource');

  const update = () => {
    FILTER.q = q.value.trim();
    FILTER.state = st.value;
    FILTER.priority = pr.value;
    FILTER.source = so.value;
    tbody.innerHTML = rowsHtml();
  };
  q.addEventListener('input', update);
  [st, pr, so].forEach((el) => el.addEventListener('change', update));

  // 行点击进详情；操作按钮阻止冒泡后打开控制弹窗。
  tbody.addEventListener('click', (e) => {
    const actBtn = e.target.closest('[data-act]');
    if (actBtn) {
      e.stopPropagation();
      const task = TASKS.find((t) => t.taskId === actBtn.getAttribute('data-id'));
      if (task) openTaskControl(task, actBtn.getAttribute('data-act'));
      return;
    }
    const row = e.target.closest('[data-task]');
    if (row) location.hash = `#/tasks/${encodeURIComponent(row.getAttribute('data-task'))}`;
  });
}
