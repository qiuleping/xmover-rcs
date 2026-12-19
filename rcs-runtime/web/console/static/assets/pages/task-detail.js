// 任务详情：任务全生命周期单一事实页（只读骨架）。
//
// 数据现状（设计说明 §6）：TaskView/步骤/命令/证据/交接/回传均无 HTTP 聚合出口，
// 只有内部 gRPC（GetTask、QueryExecution、ListTaskHandovers、ClaimEvents）。
// 本页用原型样本兜底，并按 Q11 落实「证据与交接只读、按站点鉴权、Token/载具号脱敏、
// 导出记审计」的展示口径；导出按钮留桩（审计接口未落地）。

import { TASKS, FIXTURE_SOURCE } from '../fixtures.js';
import { openTaskControl } from '../actions.js';
import { role, state } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, kv, table, tabs, notice, apiPanel, sourceBanner, emptyState, esc,
  taskStateBadge, outcomeBadge, handoffBadge, jsonBlock, stubWrite, toast,
} from '../ui.js';
import { maskLoadId, maskObject, maskedFieldsOf } from '../masking.js';

export const meta = {
  group: '运营',
  title: '任务详情',
  subtitle: '任务全生命周期单一事实页；证据与交接明细只读并按 Q11 脱敏。',
  perm: 'task.read',
  mock: true,
};

function fmtTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

const TABS = [
  { key: 'summary', label: '概要' },
  { key: 'steps', label: '步骤与命令' },
  { key: 'evidence', label: '交接与证据' },
  { key: 'callback', label: '回传事件' },
];

function summaryTab(t) {
  const reason = t.reason
    ? notice('danger', `异常原因 ${esc(t.reason.code)}`, esc(t.reason.message))
    : notice('ok', '无阻塞原因', '任务当前未记录 reason / blockedByTaskIds。');
  return `<div class="grid two">
    ${card({
      title: '任务标识',
      body: kv([
        ['taskId', `<span class="mono">${esc(t.taskId)}</span>`],
        ['externalTaskId', `<span class="mono">${esc(t.externalTaskId)}</span>`],
        ['来源 / 批次', `${esc(t.sourceId)}${t.batchId ? ` · ${esc(t.batchId)}` : ''}`],
        ['内部状态', taskStateBadge(t.state)],
        ['V2.13 投影', `<span class="badge mono">${esc(t.wmsStatus.state)}</span> · ${esc(t.wmsStatus.externalStationCode)} / 层 ${esc(t.wmsStatus.layer)}`],
        ['优先级', `<span class="mono">${esc(t.priorityClass)}</span>`],
        ['taskVersion', `<span class="mono">v${esc(t.taskVersion)}</span>`],
        ['当前步骤', `<span class="mono">${esc(t.currentStepId)}</span>`],
        ['车辆 / 车型', `${esc(t.vehicleId || '—')} · ${esc(t.machineType || '—')}`],
        ['截止 / 更新', `${esc(fmtTime(t.dueAt))} / ${esc(fmtTime(t.updatedAt))}`],
      ]),
    })}
    ${card({
      title: '版本组合（VersionSet）',
      hint: '字段对齐 proto VersionSet',
      body: kv([
        ['releaseId', `<span class="mono">${esc(t.versions.releaseId)}</span>`],
        ['mapRevision', `<span class="mono">${esc(t.versions.mapRevision)}</span>`],
        ['domainRevision', `<span class="mono">${esc(t.versions.domainRevision)}</span>`],
        ['deviceProfileRevision', `<span class="mono">${esc(t.versions.deviceProfileRevision)}</span>`],
        ['workflowRevision', `<span class="mono">${esc(t.versions.workflowRevision)}</span>`],
        ['policyRevision', `<span class="mono">${esc(t.versions.policyRevision)}</span>`],
      ]),
    })}
  </div>
  <div class="mt14">${reason}</div>
  <div class="grid two mt14">
    ${card({
      title: '载荷（展示层脱敏）',
      body: kv([
        ['loadId', `<span class="mono">${esc(maskLoadId(t.load.loadId))}</span>`],
        ['loadType', esc(t.load.loadType)],
        ['massKg', esc(t.load.massKg)],
      ]) + '<div class="tiny muted-2 mt10">载具号按 Q11 在展示层脱敏（保留制式前缀）；服务端返回值未变。</div>',
    })}
    ${card({
      title: '调度域与交接（只读）',
      body: kv([
        ['handoffId', `<span class="mono">${esc(t.handoff.handoffId)}</span>`],
        ['交接状态', handoffBadge(t.handoff.state)],
        ['域', `${esc(t.handoff.fromDomainId)} → ${esc(t.handoff.toDomainId)}`],
        ['controlVersion', `<span class="mono">${esc(t.handoff.controlVersion)}</span>`],
        ['preparedAt', `<span class="mono">${esc(fmtTime(t.handoff.preparedAt))}</span>`],
        ['committedAt', `<span class="mono">${esc(fmtTime(t.handoff.committedAt))}</span>`],
      ]),
    })}
  </div>`;
}

function stepsTab(t) {
  const stepRows = table({
    compact: true,
    columns: [
      { label: '步骤', render: (s) => `<span class="mono">${esc(s.stepId)}</span><div class="tiny muted-2">${esc(s.kind)}</div>` },
      { label: '说明', key: 'title' },
      { label: '状态', render: (s) => outcomeBadge(s.state === 'SUCCEEDED' ? 'EXECUTION_SUCCEEDED' : s.state === 'RUNNING' ? 'EXECUTION_RUNNING' : s.state === 'UNKNOWN' ? 'EXECUTION_UNKNOWN' : s.state) },
      { label: '开始', render: (s) => `<span class="tiny mono">${esc(fmtTime(s.startedAt))}</span>` },
      { label: '结束', render: (s) => `<span class="tiny mono">${esc(fmtTime(s.endedAt))}</span>` },
      { label: '命令 / 交接', render: (s) => `<span class="tiny mono">${esc(s.commandId || '—')}</span><div class="tiny muted-2">${esc(s.handoverId || '')}</div>` },
    ],
    rows: t.steps,
  });
  const cmdRows = table({
    compact: true,
    columns: [
      { label: 'commandId', key: 'commandId', cls: 'mono tiny' },
      { label: '尝试', cls: 'num', render: (c) => `#${esc(c.attemptNo)}` },
      { label: '设备', cls: 'mono tiny', key: 'deviceId' },
      { label: '类型', cls: 'tiny', key: 'actionType' },
      { label: '结果', render: (c) => `${outcomeBadge(c.disposition)}<div class="tiny">${outcomeBadge(c.execState)}</div>` },
      { label: '发送时间', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.sentAt))}</span>` },
      { label: '证据摘要', cls: 'tiny', key: 'evidence' },
    ],
    rows: t.commands,
  });
  return `<div class="grid" style="grid-template-columns:1fr">
    ${card({ title: '步骤', hint: '步骤表无查询出口，字段来自原型样本', body: stepRows, flush: true })}
    <div></div>
    ${card({ title: '命令意图与尝试', hint: 'QueryExecution 仅内部 gRPC', body: cmdRows, flush: true })}
  </div>`;
}

// evidenceTab 落实 Q11：只读 + 脱敏 + 导出记审计（导出接口未落地，按钮留桩）。
function evidenceTab(t) {
  const evidence = t.evidence;
  const masked = maskObject(evidence);
  const maskedKeys = maskedFieldsOf(evidence);
  const handoverRows = table({
    compact: true,
    columns: [
      { label: 'handoverId', key: 'handoverId', cls: 'mono tiny' },
      { label: 'stepId', key: 'stepId', cls: 'mono tiny' },
      { label: '载具号（脱敏）', render: (h) => `<span class="mono tiny">${esc(maskLoadId(h.loadId))}</span>` },
      { label: '起止点', render: (h) => `<span class="mono tiny">${esc(h.fromPointId)} → ${esc(h.toPointId)}</span>` },
      { label: '结果', render: (h) => outcomeBadge(h.outcome) },
      { label: '发生时间', render: (h) => `<span class="tiny mono">${esc(fmtTime(h.occurredAt))}</span>` },
      { label: '原因', cls: 'tiny', render: (h) => esc(h.reason ? `${h.reason.code}: ${h.reason.message}` : '—') },
    ],
    rows: t.handovers,
  });
  return `
    ${notice('', 'Q11 只读与脱敏口径',
      '证据与交接明细仅只读；按站点（Bearer 令牌站点 = 路径 siteId）鉴权；Token 与载具号在展示层脱敏；导出动作需写审计（接口待接入）。'
      + '本页<strong>不提供任何修改证据的入口</strong>，也不缓存原始值到 localStorage。')}
    <div class="mt14">${card({
      title: '交接记录（HandoverResult）',
      hint: 'ListTaskHandovers 仅内部 gRPC',
      body: handoverRows,
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: `执行证据 · ${esc(evidence.commandId)}`,
      hint: 'QueryExecution 仅内部 gRPC',
      right: `<button class="btn sm" data-export>导出（脱敏 JSON）<span class="stub">记审计待接入</span></button>`,
      body: `${kv([
        ['commandId', `<span class="mono">${esc(evidence.commandId)}</span>`],
        ['executionState', outcomeBadge(evidence.executionState)],
        ['observedAt', `<span class="mono">${esc(fmtTime(evidence.observedAt))}</span>`],
        ['faults', evidence.faults.length ? evidence.faults.map((f) => `<div class="mono tiny">${esc(f.code)} · ${esc(f.message)}</div>`).join('') : '<span class="muted-2">无</span>'],
      ])}
      <div class="mt14">${jsonBlock(masked, { label: '证据快照（已脱敏）', note: `脱敏字段 ${maskedKeys.length} 个：${maskedKeys.join('、') || '无'}` })}</div>`,
    })}</div>
    <div class="mt14">${card({
      title: '域与交接五态（跨域）',
      hint: 'domain_handoff 无查询出口',
      body: `${kv([
        ['handoffId', `<span class="mono">${esc(t.handoff.handoffId)}</span>`],
        ['state', handoffBadge(t.handoff.state)],
        ['from → to', `${esc(t.handoff.fromDomainId)} → ${esc(t.handoff.toDomainId)}`],
        ['controlVersion', `<span class="mono">${esc(t.handoff.controlVersion)}</span>`],
        ['preparedAt / committedAt', `${esc(fmtTime(t.handoff.preparedAt))} / ${esc(fmtTime(t.handoff.committedAt))}`],
      ])}${t.handoff.reason ? `<div class="tiny muted mt10">${esc(t.handoff.reason)}</div>` : ''}`,
    })}</div>`;
}

function callbackTab(t) {
  const rows = table({
    compact: true,
    columns: [
      { label: 'eventId', key: 'eventId', cls: 'mono tiny' },
      { label: 'taskVersion', cls: 'num', render: (c) => `v${esc(c.taskVersion)}` },
      { label: '类型', cls: 'tiny', key: 'type' },
      { label: '投递状态', render: (c) => outcomeBadge(c.delivery.state) },
      { label: 'ReqId', cls: 'mono tiny', key: 'delivery', render: (c) => `<span class="mono tiny">${esc(c.delivery.reqId)}</span>` },
      { label: '尝试', cls: 'num', render: (c) => esc(c.delivery.attempt) },
      { label: '发生时间', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.occurredAt))}</span>` },
    ],
    rows: t.callbacks,
    empty: '该任务暂无回传事件',
    emptyDesc: '回传明细无查询出口（CallbackOutbox 仅内部 gRPC）；仅能看积压聚合。',
  });
  return `${card({
    title: '回传事件与投递',
    hint: 'ClaimEvents / RecordDelivery 仅内部 gRPC',
    right: '<a class="btn sm" href="#/wms/outbox">去回传处置</a>',
    body: rows,
    flush: true,
  })}`;
}

export function render(ctx) {
  const task = TASKS.find((t) => t.taskId === ctx.taskId);
  if (!task) {
    return `${pageHead('任务详情', `taskId = ${ctx.taskId || '（缺失）'}`)}
      <div class="card"><div class="card-body">
        ${emptyState('未找到该任务样本',
          '任务详情所需聚合接口尚无 HTTP 出口，本版只内置两条原型兜底样本（T-20261218-0007 / T-20261218-0008）。'
          + '接口落地后将按 taskId 直查 TaskView。',
          '<a class="btn sm" href="#/tasks">返回任务列表</a>')}
      </div></div>`;
  }
  const r = role();
  const controlOk = can(r, 'task.control');
  const actionBtn = (act, label, cls = '') =>
    `<button class="btn sm ${cls}" data-act="${act}" ${controlOk ? '' : 'disabled title="需要权限码 task.control"'}>${label}</button>`;
  const actions = [
    ['TASK_RUNNING', 'TASK_ASSIGNED'].includes(task.state) ? actionBtn('PAUSE', '暂停') : '',
    task.state === 'TASK_PAUSED' ? actionBtn('RESUME', '恢复') : '',
    ['TASK_RECONCILING', 'TASK_FAILED'].includes(task.state)
      ? '<button class="btn sm danger" disabled title="人工接管接口待接入（接管单契约未落地）">发起接管<span class="stub">待接入</span></button>' : '',
    '<a class="btn sm ghost" href="#/tasks">返回列表</a>',
  ].join('');

  return `
    ${pageHead(`${task.externalTaskId} · 任务详情`, `${task.taskId} · 版本 v${task.taskVersion} · 更新 ${fmtTime(task.updatedAt)}`, actions)}
    ${sourceBanner('mock', FIXTURE_SOURCE.note)}
    <div class="mt14">
      <div class="row mb10" style="flex-wrap:wrap;gap:10px">
        ${taskStateBadge(task.state)}
        <span class="badge mono">wms ${esc(task.wmsStatus.state)}</span>
        <span class="badge mono">${esc(task.vehicleId)}</span>
        ${task.reason ? `<span class="badge danger mono">${esc(task.reason.code)}</span>` : ''}
      </div>
      ${tabs(TABS, 'summary')}
      <div data-tab-body="summary">${summaryTab(task)}</div>
      <div data-tab-body="steps" hidden>${stepsTab(task)}</div>
      <div data-tab-body="evidence" hidden>${evidenceTab(task)}</div>
      <div data-tab-body="callback" hidden>${callbackTab(task)}</div>
    </div>
    ${apiPanel([
      { status: 'grpc', path: 'TaskControl.GetTask / QueryExecution / ListTaskHandovers', note: '浏览器不可直连；详情聚合接口待建' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/tasks/{taskId}/timeline', note: '只读聚合（步骤/命令/交接/回传）待建，本页为原型兜底' },
      { status: 'grpc', path: 'CallbackOutbox.ClaimEvents / RecordDelivery', note: '回传事件明细无 HTTP 出口' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: 'Q11 契约已定，后端未实现（行内控制按钮留桩）' },
    ], { note: 'Q11：证据与交接只读、按站点鉴权、Token/载具号展示层脱敏、导出记审计。' })}`;
}

export async function mount(root, ctx) {
  const tabEls = root.querySelectorAll('[data-tab]');
  tabEls.forEach((btn) => {
    btn.addEventListener('click', () => {
      const key = btn.getAttribute('data-tab');
      root.querySelectorAll('[data-tab]').forEach((b) => b.classList.toggle('active', b === btn));
      root.querySelectorAll('[data-tab-body]').forEach((body) => {
        body.hidden = body.getAttribute('data-tab-body') !== key;
      });
    });
  });

  const task = TASKS.find((t) => t.taskId === ctx.taskId);
  root.querySelectorAll('[data-act]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (task) openTaskControl(task, btn.getAttribute('data-act'));
    });
  });

  const exportBtn = root.querySelector('[data-export]');
  if (exportBtn) {
    exportBtn.addEventListener('click', () => {
      if (!task) return;
      const masked = maskObject({ handovers: task.handovers, evidence: task.evidence });
      stubWrite({
        title: '接口待接入 · 证据导出',
        contract: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/evidence/export（Q11：导出记审计）',
        payload: {
          taskId: task.taskId,
          commandId: task.evidence.commandId,
          maskPolicy: 'token+loadId',
          audit: { action: 'evidence.export', principalId: `operator:${role().roleId}`, siteId: state.siteId },
        },
        note: '按 Q11，导出必须写审计后才允许下发文件；当前无导出接口，本版仅在页面内展示脱敏 JSON，不生成下载、不发请求。',
        confirmed: true,
      });
      toast('已脱敏展示', `证据字段 ${maskedFieldsOf(task.evidence).length} 个已脱敏；导出接口待接入`, 'ok');
    });
  }
}
