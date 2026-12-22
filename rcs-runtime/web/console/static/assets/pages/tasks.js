// 任务管理（列表）：对接 D22 只读接口 GET /console/tasks。
//
// 契约见 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §3：服务端分页（不透明 pageToken）、
// 状态/车辆/来源/关键字/创建时间窗筛选；64 位整数字段为字符串，零值字段会省略。
// 本版仍为只读：列表不提供任何处置入口。

import { consoleReadApi } from '../api.js';
import {
  pageHead, card, table, apiPanel, sourceBanner, loadingState, errorState, bindRetry,
  esc, badge, taskStateBadge, wmsStateBadge, fmtAt, strNum, boolOf, newPager, currentPageToken,
  pagerHtml, bindPager, PAGE_SIZE,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '任务管理',
  subtitle: '按内部 TaskView 与 V2.13 投影双视角找任务；数据来自 D22 只读接口，翻页使用服务端 pageToken。',
  perm: 'task.read',
};

const STATE_OPTIONS = [
  ['', '全部状态'], ['TASK_ACCEPTED', '已受理'], ['TASK_WAITING_DEPENDENCY', '等依赖'],
  ['TASK_READY', '待调度'], ['TASK_ASSIGNED', '已分配'], ['TASK_RUNNING', '执行中'],
  ['TASK_PAUSED', '已暂停'], ['TASK_CANCELING', '取消处理中'], ['TASK_RECONCILING', '待对账'],
  ['TASK_SUCCEEDED', '已完成'], ['TASK_FAILED', '失败'], ['TASK_CANCELED', '已取消'],
];

const COLUMNS = [
  { label: '任务 / 外部单号' }, { label: '内部状态' }, { label: 'V2.13 投影' },
  { label: '优先级' }, { label: '车辆 / 车型' }, { label: '来源 / 批次' },
  { label: '版本' }, { label: '当前步骤' }, { label: '创建 / 更新' }, { label: '归档' }, { label: '操作' },
];

// taskRows 把列表项渲染成表格行；所有可空字段按契约缺省语义兜底。
function taskRows(items) {
  return items.map((t) => {
    const wms = t.wmsStatus || {};
    const projection = (wms.state || wms.rawState)
      ? `${wmsStateBadge(wms.state, wms.rawState)}${wms.externalStationCode ? ` <span class="mono tiny">${esc(wms.externalStationCode)}</span>` : ''}`
      + `${wms.layer !== undefined ? `<div class="tiny muted-2">层 ${esc(wms.layer)}</div>` : ''}`
      : '<span class="muted-2">—</span>';
    return `<tr class="clickable" data-task="${esc(t.taskId)}">
      <td><div class="mono">${esc(t.taskId)}</div>
        <div class="tiny muted-2 mono">${esc(t.externalTaskId || '（无外部单号）')}</div></td>
      <td>${taskStateBadge(t.state)}</td>
      <td>${projection}</td>
      <td class="tiny">${esc((t.priorityClass || '—').replace('TASK_PRIORITY_', '').toLowerCase())}</td>
      <td><span class="mono tiny">${esc(t.vehicleId || '—')}</span><div class="tiny muted-2">${esc(t.machineType || '')}</div></td>
      <td class="tiny">${esc(t.sourceId || '—')}${t.batchId ? `<div class="tiny muted-2 mono">${esc(t.batchId)}</div>` : ''}</td>
      <td class="num mono">v${esc(strNum(t.taskVersion))}</td>
      <td class="tiny mono">${esc(t.currentStepId || '—')}</td>
      <td class="tiny mono">${esc(fmtAt(t.createdAt, true))}<div class="muted-2">${esc(fmtAt(t.updatedAt, true))}</div></td>
      <td>${boolOf(t.archived) ? badge('已归档', '') : '<span class="muted-2">—</span>'}</td>
      <td class="nowrap">${boolOf(t.archived) ? '' : '<a class="btn sm ghost" href="#" data-open-task>详情</a>'}</td>
    </tr>`;
  }).join('');
}

export function render() {
  const filters = `<div class="row" style="flex-wrap:wrap;gap:8px;align-items:flex-end">
    <div class="field" style="margin:0"><label for="tfState">内部状态</label>
      <select class="select" id="tfState">${STATE_OPTIONS.map(([v, l]) => `<option value="${v}">${esc(l)}</option>`).join('')}</select></div>
    <div class="field" style="margin:0"><label for="tfVehicle">车辆</label>
      <input class="input" id="tfVehicle" placeholder="vehicleId" style="width:150px"></div>
    <div class="field" style="margin:0"><label for="tfSource">来源</label>
      <input class="input" id="tfSource" placeholder="sourceId" style="width:130px"></div>
    <div class="field" style="margin:0"><label for="tfQ">关键字</label>
      <input class="input" id="tfQ" placeholder="任务号 / 外部单号前缀" style="width:210px"></div>
    <div class="field" style="margin:0"><label for="tfFrom">创建时间起</label>
      <input class="input" id="tfFrom" type="datetime-local" style="width:190px"></div>
    <div class="field" style="margin:0"><label for="tfTo">创建时间止</label>
      <input class="input" id="tfTo" type="datetime-local" style="width:190px"></div>
    <button class="btn sm primary" data-apply>查询</button>
    <button class="btn sm ghost" data-reset>重置</button>
  </div>
  <div class="tiny muted-2 mt6">时间窗按 createdAt 闭区间；关键字 ≤64 字符；翻页时其余筛选参数原样带上。</div>`;

  return `
    ${pageHead(meta.title, meta.subtitle, '<button class="btn sm" data-reload>刷新</button>')}
    ${sourceBanner('live', '任务列表来自 GET /console/tasks（D22 只读）；分页使用服务端不透明 pageToken，不做前端缓存分页。')}
    <div class="mt14">${card({ title: '筛选', body: filters })}</div>
    <div class="mt14">${card({
      title: '任务列表',
      hint: 'GET /console/tasks',
      right: '<span class="badge">V1.1 只读版</span>',
      body: `<div data-task-slot>${loadingState('正在读取任务列表…')}</div>`,
    })}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/tasks', note: 'D22 任务列表（真实只读，task.read；服务端分页与筛选）' },
      { status: 'grpc', path: 'TaskControl.GetTask', note: '单任务查询仅内部 gRPC；控制台走 /console/tasks/{taskId}' },
      { status: 'wms', path: 'POST /ep/rcs/v2.0/task/{cancel,priority,clear}', note: 'WMS 专用入口（PrincipalId=ClientId、固定 WAIT_ONLY/ARCHIVE），控制台不得调用' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '契约未覆盖（Q11 仅证据与导出，不含任务控制）；V1.1 只读版不提供' },
    ])}`;
}

export async function mount(root) {
  const slot = root.querySelector('[data-task-slot]');
  const els = {
    state: root.querySelector('#tfState'),
    vehicleId: root.querySelector('#tfVehicle'),
    sourceId: root.querySelector('#tfSource'),
    q: root.querySelector('#tfQ'),
    from: root.querySelector('#tfFrom'),
    to: root.querySelector('#tfTo'),
  };
  const pager = newPager();

  // datetime-local 是本地时间，转 RFC3339（UTC）后再发；空值不带该参数。
  const toRFC3339 = (v) => {
    if (!v) return '';
    const d = new Date(v);
    return Number.isNaN(d.getTime()) ? '' : d.toISOString();
  };

  const filters = () => ({
    state: els.state.value,
    vehicleId: els.vehicleId.value.trim(),
    sourceId: els.sourceId.value.trim(),
    q: els.q.value.trim(),
    from: toRFC3339(els.from.value),
    to: toRFC3339(els.to.value),
  });

  const load = async () => {
    slot.innerHTML = loadingState('正在读取任务列表…');
    try {
      const reply = await consoleReadApi.tasks({
        ...filters(), pageSize: PAGE_SIZE, pageToken: currentPageToken(pager),
      });
      const items = reply.items || [];
      const page = reply.page || {};
      slot.innerHTML = `${table({
        columns: COLUMNS,
        rows: items,
        empty: '没有符合条件的任务',
        emptyDesc: '可放宽状态/车辆/来源/关键字或时间窗后重试；接口返回空列表表示当前筛选无匹配。',
        bodyHtml: items.length ? taskRows(items) : null,
      })}
      <div data-task-pager>${pagerHtml(pager, page, items.length)}</div>`;
      bindPager(slot, pager, page, load);
      bindRetry(slot, load);
    } catch (err) {
      // 400 多为筛选参数非法；401/403/503 由 errorState 给出「未登录/无权限/未启用」标题。
      slot.innerHTML = errorState(err, '任务列表读取失败（task.read）');
      bindRetry(slot, load);
    }
  };

  const apply = () => {
    pager.idx = 0;
    pager.tokens = [''];
    load();
  };

  root.querySelector('[data-apply]').addEventListener('click', apply);
  root.querySelector('[data-reload]').addEventListener('click', load);
  root.querySelector('[data-reset]').addEventListener('click', () => {
    Object.values(els).forEach((el) => { el.value = ''; });
    apply();
  });
  [els.vehicleId, els.sourceId, els.q].forEach((el) => {
    el.addEventListener('keydown', (e) => { if (e.key === 'Enter') apply(); });
  });
  els.state.addEventListener('change', apply);

  // 行点击进详情；「详情」链接同样走 hash 路由。
  slot.addEventListener('click', (e) => {
    const row = e.target.closest('[data-task]');
    if (!row) return;
    e.preventDefault();
    const taskId = row.getAttribute('data-task');
    if (taskId) location.hash = `#/tasks/${encodeURIComponent(taskId)}`;
  });

  await load();
}
