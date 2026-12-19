// 任务详情：任务全生命周期单一事实页。
//
// 任务/步骤字段仍无 HTTP 聚合出口（设计说明 §7.1），用原型样本兜底并标注；
// Q11 交接/命令证据与 Q12 派发门禁复核对接 ConsoleOps 真实接口（22 契约），
// 列表返回的 maskedFields 与页面展示一致，凭据不返回、载具号保留前 2 后 2。

import { TASKS, FIXTURE_SOURCE } from '../fixtures.js';
import { consoleApi } from '../api.js';
import { openEvidenceExport, openDispatchReevaluation, notInContract } from '../actions.js';
import { role } from '../state.js';
import { can } from '../roles.js';
import {
  pageHead, card, kv, table, tabs, notice, apiPanel, sourceBanner, emptyState, esc,
  taskStateBadge, outcomeBadge, handoffBadge, badge, loadingState, errorState, bindRetry,
  openDrawer, toast,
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
  { key: 'steps', label: '步骤' },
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
      ]) + '<div class="tiny muted-2 mt10">按 Q11 §5.3，loadId 属业务键不脱敏；载具号（carrierNos）才脱敏。</div>',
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
  return card({ title: '步骤', hint: '步骤表无查询出口，字段来自原型样本；命令证据见「交接与证据」', body: stepRows, flush: true });
}

// 导出按钮按 evidence.export 动作码收敛：无授权时置灰并说明缺哪个动作码。
function exportButton(attr, label) {
  const allowed = can(role(), 'evidence.export');
  return `<button class="btn sm" ${attr} ${allowed ? '' : 'disabled title="需要动作码 evidence.export（服务端 console_grants）"'}>${label}${allowed ? '' : '<span class="stub">无权限</span>'}</button>`;
}

// evidenceTab：Q11 只读容器；数据由 mount 调用 /evidence/handovers 与 /evidence/commands 填充。
function evidenceTab(t) {
  return `
    ${notice('', 'Q11 只读与脱敏口径',
      '证据与交接明细只读；按站点鉴权（令牌站点 = 路径 siteId）；凭据永不返回，令牌引用只回末 4 位，'
      + '载具号保留前 2 后 2。列是否展示以响应 maskedFields 为准，页面不硬编码脱敏列、不二次加工原始值。')}
    <div class="mt14">${card({
      title: '交接明细（HandoverEvidence）',
      hint: `GET /evidence/handovers?taskId=${esc(t.taskId)}&pageSize=20&pageToken=…`,
      right: exportButton('data-export-handover', '导出交接（记审计）'),
      body: `<div data-handover-slot>${loadingState('切换到此页签后加载…')}</div><div data-handover-pager></div>`,
    })}</div>
    <div class="mt14">${card({
      title: '命令执行证据（CommandEvidence）',
      hint: `GET /evidence/commands?taskId=${esc(t.taskId)}&pageSize=20&pageToken=…`,
      right: exportButton('data-export-command', '导出命令证据（记审计）'),
      body: `<div data-command-slot>${loadingState('切换到此页签后加载…')}</div><div data-command-pager></div>`,
    })}</div>`;
}

// gateBlockingStates 是允许申请重新评估的门禁阻塞状态（契约 §6.2）。
const GATE_BLOCKING_STATES = ['TASK_RECONCILING', 'TASK_FAILED', 'TASK_WAITING_DEPENDENCY'];

// gateAvailability 判定按钮可用性：状态未知或非门禁阻塞一律不可申请。
function gateAvailability(t) {
  const stateKnown = !t.fallback && Boolean(t.state) && t.state !== 'TASK_STATE_UNSPECIFIED';
  const blocked = stateKnown && GATE_BLOCKING_STATES.includes(t.state);
  const allowed = can(role(), 'dispatch.reevaluate');
  if (!stateKnown) {
    return {
      enabled: false, blocked, reason: 'unknown',
      hint: '任务状态未知（无任务详情聚合接口），无法确认该 taskId 是否处于门禁阻塞状态',
    };
  }
  if (!blocked) {
    return {
      enabled: false, blocked, reason: 'state',
      hint: `当前状态 ${t.state} 非门禁阻塞（仅 TASK_RECONCILING / TASK_FAILED / TASK_WAITING_DEPENDENCY 可申请）`,
    };
  }
  if (!allowed) {
    return { enabled: false, blocked, reason: 'perm', hint: '缺少动作码 dispatch.reevaluate' };
  }
  return { enabled: true, blocked, reason: '', hint: '' };
}

// gateTab：Q12 说明与申请入口；复核结果由 actions 弹窗轮询展示。
function gateTab(t) {
  const gate = gateAvailability(t);
  let right;
  if (gate.enabled) {
    right = '<button class="btn sm primary" data-reeval>申请重新评估</button>';
  } else {
    right = `<button class="btn sm" disabled title="${esc(gate.hint)}">申请重新评估<span class="stub">${gate.reason === 'perm' ? '无权限' : gate.reason === 'unknown' ? '状态未知' : '不适用'}</span></button>`;
  }
  const gateNotice = gate.reason === 'unknown'
    ? notice('warn', '不能对任意 taskId 提交复核', `${gate.hint}；为避免误提交，入口置灰。补齐任务状态查询接口后才按状态放行。`)
    : gate.reason === 'state'
      ? notice('', '当前状态不适用重新评估', `${gate.hint}。`)
      : gate.reason === 'perm'
        ? notice('warn', '缺少动作码 dispatch.reevaluate', '切换具备该动作码的角色，或由管理员在 console_grants 授权后重试。')
        : '';
  return `
    ${notice('warn', 'Q12：人工只能申请重新评估，不能绕过证据校验',
      '核心只读执行固定检查项（含 RESOURCE_OWNERSHIP / HANDOVER_SEQUENCE），检查码与结果以响应 checks 为准，前端只展示、不复算门禁结论；'
      + 'evidenceRefs 仅作审计引用，不作为放行依据；SATISFIED 只表示门禁通过，不代表已派发。')}
    <div class="mt14">${card({
      title: '派发门禁复核',
      hint: 'POST /dispatch-reevaluations · dispatch.reevaluate',
      right,
      body: `${gateNotice ? `<div class="mb10">${gateNotice}</div>` : ''}
        ${emptyState('当前门禁摘要不可直接查询',
        '契约只提供按 reevaluationId 查询复核结果，没有按 taskId 读取当前门禁的接口；提交后响应返回 gate/checks，'
        + '页面按 2 s 轮询该 reevaluationId 直到 SATISFIED / STILL_BLOCKED / REJECTED。',
        '')}
        <div class="mt10">${kv([
          ['target', `<span class="mono">TASK · ${esc(t.taskId)}</span>`],
          ['expectedTaskVersion', `<span class="mono">${esc(t.taskVersion)}</span>`],
          ['证据新鲜度/隔离证据', '<span class="tiny muted-2">由核心在复核时读取，前端不伪造</span>'],
        ])}</div>`,
    })}</div>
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
    emptyDesc: '回传事件按任务查询走 GET /callback-events?taskId=（Q9，真实接口）。',
  });
  return `${card({
    title: '回传事件与投递',
    hint: '原型样本；Q9 列表见「WMS 接入与回传」',
    right: `<a class="btn sm" href="#/wms/outbox">去回传处置</a>`,
    body: rows,
    flush: true,
  })}`;
}

// fallbackTask 为无任务查询接口时的最小外壳：仅承载 taskId，证据/门禁页签走真实接口。
function fallbackTask(taskId) {
  return {
    taskId,
    externalTaskId: taskId,
    sourceId: '—',
    batchId: '',
    priorityClass: '—',
    taskVersion: 0,
    state: 'TASK_STATE_UNSPECIFIED',
    currentStepId: '—',
    wmsStatus: { state: '—', externalStationCode: '—', layer: '—' },
    reason: null,
    blockedByTaskIds: [],
    createdAt: null,
    updatedAt: null,
    dueAt: null,
    vehicleId: '',
    machineType: '',
    versions: {
      releaseId: '—', mapRevision: '—', domainRevision: '—',
      deviceProfileRevision: '—', workflowRevision: '—', policyRevision: '—',
    },
    load: { loadId: '—', loadType: '—', massKg: '' },
    steps: [],
    callbacks: [],
    handoff: {
      handoffId: '—', state: 'STATE_UNSPECIFIED', fromDomainId: '—', toDomainId: '—',
      controlVersion: '—', preparedAt: null, committedAt: null,
    },
    fallback: true,
  };
}

export function render(ctx) {
  const task = TASKS.find((t) => t.taskId === ctx.taskId) || fallbackTask(ctx.taskId || '（缺失）');
  const isFallback = Boolean(task.fallback);

  const actions = [
    '<button class="btn sm" disabled title="契约未覆盖：22 契约 Q11 仅证据与导出，不含任务控制">暂停/恢复<span class="stub">待接入</span></button>',
    '<button class="btn sm danger" disabled title="契约未覆盖：人工接管流程接口待落地">发起接管<span class="stub">待接入</span></button>',
    '<a class="btn sm ghost" href="#/tasks">返回列表</a>',
  ].join('');

  return `
    ${pageHead(`${task.externalTaskId} · 任务详情`, `${task.taskId} · 版本 ${task.taskVersion ? `v${task.taskVersion}` : '未知'} · 更新 ${fmtTime(task.updatedAt)}`, actions)}
    ${isFallback
      ? sourceBanner('mock', '任务基础字段无 HTTP 聚合接口（沿用 §7.1 缺口），本页只按 taskId 加载真实证据与门禁；缺失字段显示 —。')
      : sourceBanner('mock', `${FIXTURE_SOURCE.note} 交接、命令证据与门禁复核来自真实接口。`)}
    <div class="mt14">
      <div class="row mb10" style="flex-wrap:wrap;gap:10px">
        ${taskStateBadge(task.state)}
        <span class="badge mono">wms ${esc(task.wmsStatus.state)}</span>
        <span class="badge mono">${esc(task.vehicleId || '—')}</span>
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
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/evidence/handovers', note: 'Q11 交接明细（真实，evidence.read）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/evidence/commands', note: 'Q11 命令证据（真实，evidence.read）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/evidence-exports', note: 'Q11 异步导出（真实，evidence.export）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations', note: 'Q12 申请复核（真实，dispatch.reevaluate）' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '契约未覆盖（Q11 仅证据与导出，不含任务控制），待后端排期' },
    ], { note: 'Q11 脱敏规则：凭据不返回、令牌引用只回末 4 位、载具号保留前 2 后 2；loadId 等业务键不脱敏；脱敏列按响应 maskedFields 渲染。' })}`;
}

// 证据列表分页：契约用不透明 pageToken 游标，页面缓存已用令牌以支持「上一页」。
const EVIDENCE_PAGE_SIZE = 20;

function newPageState() {
  return { tokens: [''], idx: 0 };
}

// pagerHtml 渲染游标分页控件；下一页以服务端 hasMore 为准（缺省回退 nextPageToken）。
function pagerHtml({ state, count, nextPageToken, hasMore, pageSize, totalCount }) {
  const cur = state.tokens[state.idx] || '';
  const canNext = hasMore !== undefined ? Boolean(hasMore) : Boolean(nextPageToken);
  return `<div class="row" style="gap:10px;flex-wrap:wrap;padding:8px 4px;align-items:center">
    <button class="btn sm ghost" data-page-prev ${state.idx > 0 ? '' : 'disabled'}>上一页</button>
    <span class="tiny muted-2">第 ${state.idx + 1} 页 · 本页 ${count} 条${totalCount ? ` · totalCount ${totalCount}` : ''}${canNext ? ' · 还有下一页' : ' · 已到末页'}</span>
    <button class="btn sm ghost" data-page-next ${canNext ? '' : 'disabled'}>下一页</button>
    <span class="mono tiny muted-2">pageSize=${esc(pageSize || EVIDENCE_PAGE_SIZE)}${cur ? ` · pageToken=${esc(cur)}` : ''}</span>
  </div>`;
}

// bindPager 绑定上一页/下一页：下一页把新游标压栈，上一页回退索引。
function bindPager(pager, { state, nextPageToken, hasMore, reload }) {
  if (!pager) return;
  const canNext = hasMore !== undefined ? Boolean(hasMore) : Boolean(nextPageToken);
  const prev = pager.querySelector('[data-page-prev]');
  const next = pager.querySelector('[data-page-next]');
  if (prev) {
    prev.addEventListener('click', () => {
      if (state.idx === 0) return;
      state.idx -= 1;
      reload();
    });
  }
  if (next) {
    next.addEventListener('click', () => {
      if (!canNext || !nextPageToken) return;
      state.tokens = state.tokens.slice(0, state.idx + 1);
      state.tokens.push(nextPageToken);
      state.idx += 1;
      reload();
    });
  }
}

// hasCarrierMask 判断服务端 maskedFields 是否声明载具号脱敏（契约值为 carrierNos，
// 兼容历史的 carrierNo）；页面据此决定是否渲染载具号列，不在前端写死。
function hasCarrierMask(maskedFields) {
  return (maskedFields || []).some((f) => /^carriernos?$/i.test(String(f)));
}

// maskedNote 展示服务端声明的脱敏字段；页面据此决定脱敏列，不在前端硬编码。
function maskedNote(maskedFields) {
  const list = (maskedFields || []).map((f) => `<span class="mono">${esc(f)}</span>`).join('、');
  return `<div class="tiny muted-2" style="padding:6px 4px">maskedFields（服务端声明）：${list || '无'}</div>`;
}

// openHandoverDetail 读取单条交接详情（GET /evidence/handovers/{handoverId}）。
async function openHandoverDetail(handoverId) {
  openDrawer({ title: `交接详情 · ${handoverId}`, body: loadingState('正在读取交接详情…') });
  try {
    const h = await consoleApi.handover(handoverId);
    const body = document.querySelector('.drawer-body');
    if (!body) return;
    body.innerHTML = `${kv([
      ['handoverId', `<span class="mono">${esc(h.handoverId)}</span>`],
      ['taskId / stepId', `<span class="mono">${esc(h.taskId)}</span> / ${esc(h.stepId)}`],
      ['loadId（不脱敏）', `<span class="mono">${esc(h.loadId || '—')}</span>`],
      ['fromPointId → toPointId', `<span class="mono">${esc(h.fromPointId)} → ${esc(h.toPointId)}</span>`],
      ['confirmedLoadPointId', h.confirmedLoadPointId
        ? `<span class="mono">${esc(h.confirmedLoadPointId)}</span>`
        : '<span class="muted-2">—（仅 CONFIRMED 交接回填）</span>'],
      ['outcome', outcomeBadge(h.outcome)],
      ['occurredAt', `<span class="mono tiny">${esc(fmtTime(h.occurredAt))}</span>`],
      ['reason', esc(h.reason ? [h.reason.code, h.reason.message].filter(Boolean).join(': ') : '—')],
      ['carrierNosMasked', (h.carrierNosMasked || []).length
        ? (h.carrierNosMasked || []).map((v) => `<span class="mono tiny">${esc(v)}</span>`).join('、')
        : '<span class="muted-2">—（任务程序无 carrierNos 时不脱敏）</span>'],
      ['relatedCommandIds', (h.relatedCommandIds || []).map((v) => `<span class="mono tiny">${esc(v)}</span>`).join('、') || '—'],
      ['relatedEventIds', (h.relatedEventIds || []).map((v) => `<span class="mono tiny">${esc(v)}</span>`).join('、') || '—'],
    ])}
    <div class="mt14">${notice('', '字段口径', '值直接取服务端响应：confirmedLoadPointId 由 CONFIRMED 交接回填，carrierNosMasked 按任务程序 carrierNos 由服务端脱敏；空值表示该交接无此类证据，页面不补造、不还原原始值。')}</div>`;
  } catch (err) {
    const body = document.querySelector('.drawer-body');
    if (body) body.innerHTML = errorState(err, '交接详情读取失败（evidence.read）');
  }
}

// openCommandDetail 展示列表行数据；契约无 GET /evidence/commands/{id} 单条接口，不伪造明细。
function openCommandDetail(row) {
  openDrawer({
    title: `命令详情 · ${row.commandId}`,
    body: `${notice('warn', '单条命令证据接口未提供',
      '22 契约只定义 GET /evidence/commands 列表；本抽屉展示该列表行返回的字段，不另行拼装或编造明细。')}
      <div class="mt14">${kv([
        ['commandId', `<span class="mono">${esc(row.commandId)}</span>`],
        ['taskId / stepId', `<span class="mono">${esc(row.taskId)}</span> / ${esc(row.stepId)}`],
        ['deviceId', `<span class="mono">${esc(row.deviceId)}</span>`],
        ['attemptNo', `#${esc(row.attemptNo)}`],
        ['state', badge(row.state, row.state === 'RESULT_UNKNOWN' ? 'danger' : row.state === 'ATTEMPTED' ? 'info' : 'warn')],
        ['sessionGeneration', `<span class="mono">${esc(row.sessionGeneration)}</span>`],
        ['orderId / orderUpdateId', `<span class="mono">${esc(row.orderId || '—')} #${esc(row.orderUpdateId ?? '')}</span>`],
        ['actionId', `<span class="mono">${esc(row.actionId || '—')}</span>`],
        ['sentAt', `<span class="mono tiny">${esc(fmtTime(row.sentAt))}</span>`],
        ['lastEvidenceAt', `<span class="mono tiny">${esc(fmtTime(row.lastEvidenceAt))}</span>`],
        ['reason', esc(row.reason ? [row.reason.code, row.reason.message].filter(Boolean).join(': ') : '—')],
      ])}</div>`,
  });
}

// loadEvidence 并行读取交接与命令证据并填充页签容器（带 pageToken 分页与行内详情）。
async function loadEvidence(root, taskId) {
  const hSlot = root.querySelector('[data-handover-slot]');
  const cSlot = root.querySelector('[data-command-slot]');
  const hPager = root.querySelector('[data-handover-pager]');
  const cPager = root.querySelector('[data-command-pager]');
  const hPage = newPageState();
  const cPage = newPageState();
  // 命令详情没有单条接口，用当前页行数据兜底展示。
  let commandRows = [];

  const loadHandovers = async () => {
    if (!hSlot) return;
    hSlot.innerHTML = loadingState('正在读取交接明细…');
    if (hPager) hPager.innerHTML = '';
    try {
      const reply = await consoleApi.handovers({
        taskId, pageSize: EVIDENCE_PAGE_SIZE, pageToken: hPage.tokens[hPage.idx] || undefined,
      });
      const items = reply.items || [];
      const masked = reply.maskedFields || [];
      const columns = [
        { label: 'handoverId', key: 'handoverId', cls: 'mono tiny' },
        { label: 'stepId', key: 'stepId', cls: 'mono tiny' },
        { label: 'loadId（不脱敏）', render: (h) => `<span class="mono tiny">${esc(h.loadId)}</span>` },
        { label: '起止点', render: (h) => `<span class="mono tiny">${esc(h.fromPointId)} → ${esc(h.toPointId)}</span>` },
        { label: 'outcome', render: (h) => outcomeBadge(h.outcome) },
        { label: 'occurredAt', render: (h) => `<span class="tiny mono">${esc(fmtTime(h.occurredAt))}</span>` },
        {
          label: 'confirmedLoadPointId',
          cls: 'mono tiny',
          render: (h) => (h.confirmedLoadPointId
            ? esc(h.confirmedLoadPointId)
            : '<span class="muted-2" title="仅 CONFIRMED 交接由服务端回填；空值表示未确认或未返回">—</span>'),
        },
        { label: 'reason', cls: 'tiny', render: (h) => esc(h.reason ? [h.reason.code, h.reason.message].filter(Boolean).join(': ') : '—') },
      ];
      // 脱敏列只在服务端 maskedFields 声明载具号脱敏（carrierNos）时展示。
      if (hasCarrierMask(masked)) {
        columns.push({
          label: 'carrierNosMasked',
          cls: 'mono tiny',
          render: (h) => ((h.carrierNosMasked || []).length
            ? esc((h.carrierNosMasked || []).join('、'))
            : '<span class="muted-2" title="任务程序无 carrierNos 时服务端不脱敏，返回空数组">—</span>'),
        });
      }
      columns.push({
        label: '操作',
        render: (h) => `<button class="btn sm ghost" data-handover-detail="${esc(h.handoverId)}">详情</button>`,
      });
      hSlot.innerHTML = `${table({
        compact: true,
        columns,
        rows: items,
        empty: '该任务暂无交接记录',
        emptyDesc: '可能尚未发生交接，或任务 ID 与执行域不一致。',
      })}${maskedNote(masked)}`;
      if (hPager) {
        hPager.innerHTML = pagerHtml({
          state: hPage, count: items.length, nextPageToken: reply.nextPageToken,
          hasMore: reply.hasMore, pageSize: reply.pageSize, totalCount: reply.totalCount,
        });
        bindPager(hPager, {
          state: hPage, nextPageToken: reply.nextPageToken, hasMore: reply.hasMore, reload: loadHandovers,
        });
      }
    } catch (err) {
      hSlot.innerHTML = errorState(err, '交接明细读取失败（evidence.read）');
      bindRetry(hSlot, loadHandovers);
    }
  };

  const loadCommands = async () => {
    if (!cSlot) return;
    cSlot.innerHTML = loadingState('正在读取命令证据…');
    if (cPager) cPager.innerHTML = '';
    try {
      const reply = await consoleApi.commands({
        taskId, pageSize: EVIDENCE_PAGE_SIZE, pageToken: cPage.tokens[cPage.idx] || undefined,
      });
      commandRows = reply.items || [];
      const masked = reply.maskedFields || [];
      const columns = [
        { label: 'commandId', key: 'commandId', cls: 'mono tiny' },
        { label: 'stepId', key: 'stepId', cls: 'mono tiny' },
        { label: 'deviceId', key: 'deviceId', cls: 'mono tiny' },
        { label: 'attemptNo', cls: 'num', render: (c) => `#${esc(c.attemptNo)}` },
        { label: 'state', render: (c) => badge(c.state, c.state === 'RESULT_UNKNOWN' ? 'danger' : c.state === 'ATTEMPTED' ? 'info' : 'warn') },
        { label: 'sessionGeneration', cls: 'mono tiny', key: 'sessionGeneration' },
        { label: 'order / action', render: (c) => `<span class="mono tiny">${esc(c.orderId || '—')}#${esc(c.orderUpdateId ?? '')}</span><div class="tiny muted-2">${esc(c.actionId || '')}</div>` },
        { label: 'sentAt', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.sentAt))}</span>` },
        { label: 'lastEvidenceAt', render: (c) => `<span class="tiny mono">${esc(fmtTime(c.lastEvidenceAt))}</span>` },
        { label: 'reason', cls: 'tiny', render: (c) => esc(c.reason ? [c.reason.code, c.reason.message].filter(Boolean).join(': ') : '—') },
        {
          label: '操作',
          // 同 commandId 可能多次尝试，用行号定位，避免取错证据行。
          render: (c, i) => `<button class="btn sm ghost" data-command-detail="${esc(c.commandId)}" data-command-index="${i}">详情</button>`,
        },
      ];
      cSlot.innerHTML = `${table({
        compact: true,
        columns,
        rows: commandRows,
        empty: '该任务暂无命令证据',
        emptyDesc: '命令意图与执行证据由核心 D13 落库；无记录时检查 taskId/deviceId。',
      })}${maskedNote(masked)}`;
      if (cPager) {
        cPager.innerHTML = pagerHtml({
          state: cPage, count: commandRows.length, nextPageToken: reply.nextPageToken,
          hasMore: reply.hasMore, pageSize: reply.pageSize, totalCount: reply.totalCount,
        });
        bindPager(cPager, {
          state: cPage, nextPageToken: reply.nextPageToken, hasMore: reply.hasMore, reload: loadCommands,
        });
      }
    } catch (err) {
      cSlot.innerHTML = errorState(err, '命令证据读取失败（evidence.read）');
      bindRetry(cSlot, loadCommands);
    }
  };

  // 行内详情入口：交接读单条接口，命令用当前页行数据。
  root.addEventListener('click', (e) => {
    const hBtn = e.target.closest('[data-handover-detail]');
    if (hBtn) {
      openHandoverDetail(hBtn.getAttribute('data-handover-detail'));
      return;
    }
    const cBtn = e.target.closest('[data-command-detail]');
    if (cBtn) {
      const commandId = cBtn.getAttribute('data-command-detail');
      const index = Number(cBtn.getAttribute('data-command-index'));
      const row = Number.isInteger(index) && commandRows[index] ? commandRows[index] : { commandId };
      openCommandDetail(row);
    }
  });

  await Promise.all([loadHandovers(), loadCommands()]);
}

export async function mount(root, ctx) {
  let evidenceLoaded = false;
  // 无任务查询接口时用最小外壳承载 taskId，保证证据/门禁页签可查。
  const task = TASKS.find((t) => t.taskId === ctx.taskId) || fallbackTask(ctx.taskId);

  root.querySelectorAll('[data-tab]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const key = btn.getAttribute('data-tab');
      root.querySelectorAll('[data-tab]').forEach((b) => b.classList.toggle('active', b === btn));
      root.querySelectorAll('[data-tab-body]').forEach((body) => {
        body.hidden = body.getAttribute('data-tab-body') !== key;
      });
      if (key === 'evidence' && !evidenceLoaded && task) {
        evidenceLoaded = true;
        loadEvidence(root, task.taskId);
      }
    });
  });

  const handoverExport = root.querySelector('[data-export-handover]');
  if (handoverExport && !handoverExport.disabled) {
    handoverExport.addEventListener('click', () => {
      if (!task) return;
      openEvidenceExport({ kind: 'HANDOVER', taskId: task.taskId, filters: {} });
    });
  }
  const commandExport = root.querySelector('[data-export-command]');
  if (commandExport && !commandExport.disabled) {
    commandExport.addEventListener('click', () => {
      if (!task) return;
      openEvidenceExport({ kind: 'COMMAND', taskId: task.taskId, filters: {} });
    });
  }
  const reevalBtn = root.querySelector('[data-reeval]');
  if (reevalBtn) {
    reevalBtn.addEventListener('click', () => {
      // 入口只在对角状态可用；actions 里再做一次防御，避免外部直接调用。
      if (task) openDispatchReevaluation(task);
    });
  }

  root.addEventListener('click', (e) => {
    const btn = e.target.closest('button[disabled]');
    if (!btn) return;
    // 禁用原因不同：导出按钮是动作码缺失，其余是契约未覆盖。
    if (btn.hasAttribute('data-export-handover') || btn.hasAttribute('data-export-command')) {
      toast('权限不足', '证据导出需要动作码 <span class="mono">evidence.export</span>；服务端将返回 403 ACTION_ACCESS_DENIED', 'danger');
      return;
    }
    if (btn.hasAttribute('data-reeval')) {
      toast('不能申请重新评估', esc(btn.getAttribute('title') || ''), 'warn');
      return;
    }
    notInContract(btn.textContent.replace('待接入', '').replace('无权限', '').trim());
  });
}
