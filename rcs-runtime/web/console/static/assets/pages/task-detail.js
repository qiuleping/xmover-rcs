// 任务详情：任务全生命周期单一事实页（只读骨架）。
//
// 任务/步骤字段仍无 HTTP 聚合出口（设计说明 §7.1），用原型样本兜底并标注；
// Q11 证据与交接、Q12 派发门禁复核按 22 契约的字段与状态机展示：
//   - 交接：handoverId/taskId/stepId/loadId/fromPointId/toPointId/outcome/occurredAt/
//     confirmedLoadPointId/reason/carrierNosMasked；
//   - 命令：commandId/taskId/stepId/deviceId/attemptNo/state/sessionGeneration/
//     orderId/orderUpdateId/actionId/sentAt/lastEvidenceAt/reason；
//   - 脱敏：carrierNos 保留前 2 后 2，loadId 等业务键不脱敏，凭据不返回。

import { TASKS, FIXTURE_SOURCE, HANDOVER_EVIDENCE, COMMAND_EVIDENCE, DISPATCH_REEVALUATIONS } from '../fixtures.js';
import { openEvidenceExport, openDispatchReevaluation, notInContract } from '../actions.js';
import { role } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, kv, table, tabs, notice, apiPanel, sourceBanner, emptyState, esc,
  taskStateBadge, outcomeBadge, handoffBadge, jsonBlock, badge,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '任务详情',
  subtitle: '任务全生命周期单一事实页；证据与交接只读并按 Q11 脱敏，派发门禁按 Q12 申请复核。',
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
  { key: 'gate', label: '派发门禁' },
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
      title: '载荷',
      body: kv([
        ['loadId', `<span class="mono">${esc(t.load.loadId)}</span>`],
        ['loadType', esc(t.load.loadType)],
        ['massKg', esc(t.load.massKg)],
      ]) + '<div class="tiny muted-2 mt10">按 Q11 §5.3，loadId 属业务键<strong>不脱敏</strong>，载具号（carrierNos）才脱敏。</div>',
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
      { label: '状态', render: (s) => badge(s.state, s.state === 'SUCCEEDED' ? 'ok' : s.state === 'RUNNING' ? 'info' : s.state === 'UNKNOWN' ? 'danger' : '') },
      { label: '开始', render: (s) => `<span class="tiny mono">${esc(fmtTime(s.startedAt))}</span>` },
      { label: '结束', render: (s) => `<span class="tiny mono">${esc(fmtTime(s.endedAt))}</span>` },
      { label: '命令 / 交接', render: (s) => `<span class="tiny mono">${esc(s.commandId || '—')}</span><div class="tiny muted-2">${esc(s.handoverId || '')}</div>` },
    ],
    rows: t.steps,
  });
  const cmds = COMMAND_EVIDENCE.filter((c) => c.taskId === t.taskId);
  const cmdRows = table({
    compact: true,
    columns: [
      { label: 'commandId', key: 'commandId', cls: 'mono tiny' },
      { label: '尝试', cls: 'num', render: (c) => `#${esc(c.attemptNo)}` },
      { label: '设备', cls: 'mono tiny', key: 'deviceId' },
      { label: 'state', render: (c) => badge(c.state, c.state === 'RESULT_UNKNOWN' ? 'danger' : c.state === 'ATTEMPTED' ? 'info' : 'warn') },
      { label: 'sessionGeneration', cls: 'mono tiny', key: 'sessionGeneration' },
      { label: 'order / action', render: (c) => `<span class="mono tiny">${esc(c.orderId)}#${esc(c.orderUpdateId)}</span><div class="tiny muted-2">${esc(c.actionId || '—')}</div>` },
      { label: 'sentAt / lastEvidenceAt', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.sentAt))}</span><div class="tiny muted-2 mono">${esc(fmtTime(c.lastEvidenceAt))}</div>` },
      { label: 'reason', cls: 'tiny', render: (c) => esc(c.reason ? `${c.reason.code}: ${c.reason.message}` : '—') },
    ],
    rows: cmds,
    empty: '该任务暂无命令证据',
    emptyDesc: '命令证据走 Q11 evidence/commands；接口未上线前展示契约桩样本。',
  });
  return `<div class="grid" style="grid-template-columns:1fr">
    ${card({ title: '步骤', hint: '步骤表无查询出口，字段来自原型样本', body: stepRows, flush: true })}
    <div></div>
    ${card({ title: '命令执行证据（契约桩）', hint: 'GET .../evidence/commands', body: cmdRows, flush: true })}
  </div>`;
}

// evidenceTab：Q11 交接与命令证据只读 + 服务端 maskedFields 提示 + 异步导出。
function evidenceTab(t) {
  const handovers = HANDOVER_EVIDENCE.filter((h) => h.taskId === t.taskId);
  const maskedFields = [...new Set(handovers.flatMap((h) => (h.carrierNosMasked.length ? ['carrierNos'] : [])))];
  const handoverRows = table({
    compact: true,
    columns: [
      { label: 'handoverId', key: 'handoverId', cls: 'mono tiny' },
      { label: 'stepId', key: 'stepId', cls: 'mono tiny' },
      { label: 'loadId（不脱敏）', render: (h) => `<span class="mono tiny">${esc(h.loadId)}</span>` },
      { label: '起止点', render: (h) => `<span class="mono tiny">${esc(h.fromPointId)} → ${esc(h.toPointId)}</span>` },
      { label: 'outcome', render: (h) => outcomeBadge(h.outcome) },
      { label: 'occurredAt', render: (h) => `<span class="tiny mono">${esc(fmtTime(h.occurredAt))}</span>` },
      { label: '确认点', cls: 'mono tiny', render: (h) => esc(h.confirmedLoadPointId || '—') },
      { label: 'reason', cls: 'tiny', render: (h) => esc(h.reason ? `${h.reason.code}: ${h.reason.message}` : '—') },
      { label: '载具号（已脱敏）', cls: 'mono tiny', render: (h) => esc(h.carrierNosMasked.join('、') || '—') },
    ],
    rows: handovers,
    empty: '该任务暂无交接记录',
  });
  const cmds = COMMAND_EVIDENCE.filter((c) => c.taskId === t.taskId);
  const cmdRows = table({
    compact: true,
    columns: [
      { label: 'commandId', key: 'commandId', cls: 'mono tiny' },
      { label: 'stepId', key: 'stepId', cls: 'mono tiny' },
      { label: 'deviceId', key: 'deviceId', cls: 'mono tiny' },
      { label: 'attemptNo', cls: 'num', render: (c) => `#${esc(c.attemptNo)}` },
      { label: 'state', render: (c) => badge(c.state, c.state === 'RESULT_UNKNOWN' ? 'danger' : c.state === 'ATTEMPTED' ? 'info' : 'warn') },
      { label: 'sessionGeneration', cls: 'mono tiny', key: 'sessionGeneration' },
      { label: 'sentAt', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.sentAt))}</span>` },
      { label: 'lastEvidenceAt', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.lastEvidenceAt))}</span>` },
      { label: 'reason', cls: 'tiny', render: (c) => esc(c.reason ? `${c.reason.code}: ${c.reason.message}` : '—') },
    ],
    rows: cmds,
  });
  return `
    ${notice('', 'Q11 只读与脱敏口径',
      '证据与交接明细只读；按站点鉴权（令牌站点 = 路径 siteId）；凭据永不返回，令牌引用只回末 4 位，'
      + `载具号保留前 2 后 2。服务端以 maskedFields 标注已脱敏字段（契约桩：${maskedFields.join('、') || '无'}）。`
      + '列表按服务端分页，前端不跨站点合并数据。')}
    <div class="mt14">${card({
      title: '交接明细（HandoverEvidence）',
      hint: 'GET /evidence/handovers?taskId=',
      right: `<button class="btn sm" data-export-handover>导出交接<span class="stub">记审计</span></button>`,
      body: handoverRows,
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '命令执行证据（CommandEvidence）',
      hint: 'GET /evidence/commands?taskId=',
      right: '<button class="btn sm" data-export-command>导出命令证据<span class="stub">记审计</span></button>',
      body: cmdRows,
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '导出状态（契约桩示例）',
      hint: 'POST .../evidence-exports → 202 QUEUED',
      body: `<div class="row" style="flex-wrap:wrap;gap:10px">
          ${badge('QUEUED', 'info')}<span class="tiny muted-2">每 2 s 轮询状态；READY 后才显示下载（下载校验 X-Content-Sha256）。</span>
        </div>
        <div class="mt10">${jsonBlock({
          exportId: 'exp-01J8Z5C9', operationId: 'export-20261219-01', disposition: 'created',
          state: 'QUEUED', kind: 'HANDOVER', format: 'JSONL',
          filtersDigest: 'sha256:9be1...77c0', createdAt: '2026-12-19T18:40:00Z', expiresAt: '2026-12-20T18:40:00Z',
        }, { method: 'POST', label: 'POST /api/v1/sites/{siteId}/evidence-exports' })}</div>`,
    })}</div>`;
}

// gateTab：Q12 派发门禁只读展示 + 申请复核（仅在门禁阻塞状态展示申请入口）。
function gateTab(t) {
  const reeval = DISPATCH_REEVALUATIONS['rve-01J8Z6D3'];
  const blocked = ['TASK_RECONCILING', 'TASK_FAILED', 'TASK_WAITING_DEPENDENCY'].includes(t.state);
  const canApply = can(role(), 'dispatch.reevaluate');
  const checks = table({
    compact: true,
    columns: [
      { label: '检查码', key: 'check', cls: 'mono tiny' },
      { label: '结果', render: (c) => badge(c.result, c.result === 'PASS' ? 'ok' : c.result === 'FAIL' ? 'danger' : 'warn') },
      { label: 'evidenceAt', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.evidenceAt))}</span>` },
      { label: '说明', cls: 'tiny', render: (c) => esc(c.detail || '—') },
    ],
    rows: reeval.checks,
  });
  return `
    ${notice('warn', 'Q12：人工只能申请重新评估，不能绕过证据校验',
      '复核由核心只读执行 6 项检查（EPOCH_LEASE / TASK_STATE / DEVICE_STATE / RESOURCE_EVIDENCE / COMMAND_RESULT / HANDOVER_EVIDENCE）；'
      + 'evidenceRefs 仅作审计引用，不作为放行依据；SATISFIED 只表示门禁通过，不代表已派发。')}
    <div class="mt14">${card({
      title: '当前门禁摘要（契约桩）',
      hint: 'GET .../dispatch-reevaluations/{reevaluationId}',
      right: blocked
        ? `<button class="btn sm primary" data-reeval ${canApply ? '' : 'disabled title="需要动作码 dispatch.reevaluate"'}>申请重新评估<span class="stub">接口待接入</span></button>`
        : '<span class="tiny muted-2">任务非门禁阻塞状态</span>',
      body: kv([
        ['reevaluationId', `<span class="mono">${esc(reeval.reevaluationId)}</span>`],
        ['state', badge(reeval.state, 'danger')],
        ['target', `<span class="mono">${esc(reeval.target.type)} · ${esc(reeval.target.taskId)}</span>`],
        ['taskVersion', `<span class="mono">${esc(reeval.taskVersion)}</span>`],
        ['gate.code', `<span class="mono">${esc(reeval.gate.code)}</span>`],
        ['gate.detail', esc(reeval.gate.detail)],
        ['requestedAt / decidedAt', `${esc(fmtTime(reeval.requestedAt))} / ${esc(fmtTime(reeval.decidedAt))}`],
        ['nextEligibleAt', `<span class="mono">${esc(fmtTime(reeval.nextEligibleAt))}</span>`],
      ]),
    })}</div>
    <div class="mt14">${card({ title: '逐项检查结果（checks）', body: checks, flush: true })}</div>
    <div class="mt14">${notice('', '状态机（契约 §6.5）',
      '<span class="mono">PENDING → RUNNING → SATISFIED / STILL_BLOCKED / REJECTED / FAILED</span>；'
      + 'PENDING 超 5 min 转 EXPIRED；STILL_BLOCKED 后按 nextEligibleAt 冷却（默认 30 s）才可再申请。')}</div>`;
}

function callbackTab(t) {
  const rows = table({
    compact: true,
    columns: [
      { label: 'eventId', key: 'eventId', cls: 'mono tiny' },
      { label: 'taskVersion', cls: 'num', render: (c) => `v${esc(c.taskVersion)}` },
      { label: '类型', cls: 'tiny', key: 'type' },
      { label: '投递状态', render: (c) => outcomeBadge(c.delivery.state) },
      { label: 'ReqId', render: (c) => `<span class="mono tiny">${esc(c.delivery.reqId)}</span>` },
      { label: '尝试', cls: 'num', render: (c) => esc(c.delivery.attempt) },
      { label: '发生时间', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.occurredAt))}</span>` },
    ],
    rows: t.callbacks,
    empty: '该任务暂无回传事件',
    emptyDesc: '回传事件明细走 Q9 callback-events 接口（契约已定义，后端实现中）。',
  });
  return `${card({
    title: '回传事件与投递',
    hint: 'GET .../callback-events?taskId=',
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
          '任务详情聚合接口尚无 HTTP 出口，本版只内置两条原型兜底样本（T-20261218-0007 / T-20261218-0008）。',
          '<a class="btn sm" href="#/tasks">返回任务列表</a>')}
      </div></div>`;
  }

  const actions = [
    `<button class="btn sm" disabled title="控制台任务控制路由不在 22 契约范围">暂停/恢复<span class="stub">待接入</span></button>`,
    `<button class="btn sm danger" disabled title="人工接管流程接口待落地">发起接管<span class="stub">待接入</span></button>`,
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
      <div data-tab-body="gate" hidden>${gateTab(task)}</div>
      <div data-tab-body="callback" hidden>${callbackTab(task)}</div>
    </div>
    ${apiPanel([
      { status: 'grpc', path: 'TaskControl.GetTask', note: '任务视图仅内部 gRPC；详情聚合接口待建' },
      { status: 'doc', path: 'GET /api/v1/sites/{siteId}/evidence/handovers', note: 'Q11 契约已定（evidence.read），后端实现中' },
      { status: 'doc', path: 'GET /api/v1/sites/{siteId}/evidence/commands', note: 'Q11 契约已定（evidence.read），后端实现中' },
      { status: 'doc', path: 'POST /api/v1/sites/{siteId}/evidence-exports', note: 'Q11 异步导出（evidence.export），创建/状态/下载' },
      { status: 'doc', path: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations', note: 'Q12 申请复核（dispatch.reevaluate），受理 202' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '控制台任务控制路由不在 22 契约范围，待后端排期' },
    ], { note: 'Q11 脱敏规则：凭据不返回、令牌引用只回末 4 位、载具号保留前 2 后 2；loadId 等业务键不脱敏。' })}`;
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

  const handoverExport = root.querySelector('[data-export-handover]');
  if (handoverExport) {
    handoverExport.addEventListener('click', () => {
      if (!task) return;
      openEvidenceExport({ kind: 'HANDOVER', taskId: task.taskId, filters: { outcome: 'NEEDS_RECONCILIATION' } });
    });
  }
  const commandExport = root.querySelector('[data-export-command]');
  if (commandExport) {
    commandExport.addEventListener('click', () => {
      if (!task) return;
      openEvidenceExport({ kind: 'COMMAND', taskId: task.taskId, filters: {} });
    });
  }
  const reevalBtn = root.querySelector('[data-reeval]');
  if (reevalBtn) {
    reevalBtn.addEventListener('click', () => {
      if (task) openDispatchReevaluation(task);
    });
  }

  root.addEventListener('click', (e) => {
    const btn = e.target.closest('button[disabled]');
    if (!btn) return;
    if (btn.hasAttribute('data-reeval')) return;
    notInContract(btn.textContent.replace('待接入', '').trim());
  });
}
