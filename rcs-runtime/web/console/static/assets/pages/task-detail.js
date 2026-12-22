// 任务详情：对接 D22 只读接口 GET /console/tasks/{taskId}。
//
// 契约见 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §4：
// - 概要/步骤/VersionSet/载荷/交接来自详情响应；子块失败时 HTTP 仍 200，
//   通过 blockErrors[] / unavailableBlocks[] 标注，页面按子块降级，不整页报错；
// - includePayload=false 时省略 payload，页面不显示载荷块；
// - 64 位整数为字符串、零值字段省略、时间为 RFC3339。
// 派发门禁申请与证据导出属写操作，V1.1 只读版继续置灰。

import { consoleReadApi, consoleApi } from '../api.js';
import {
  pageHead, card, kv, table, tabs, notice, apiPanel, sourceBanner, gapState, emptyState,
  esc, badge, outcomeBadge, loadingState, errorState, bindRetry, openDrawer, wmsStateBadge,
  fmtAt, strNum, boolOf, taskStateBadge,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '任务详情',
  subtitle: 'D22 只读接口：概要/步骤/VersionSet/载荷/交接；子块失败按契约降级展示，写入口保持不可用。',
  perm: 'task.read',
};

const TABS = [
  { key: 'summary', label: '概要' },
  { key: 'steps', label: '步骤' },
  { key: 'payload', label: '载荷' },
  { key: 'handover', label: '交接' },
  { key: 'evidence', label: '命令证据' },
  { key: 'gate', label: '派发门禁' },
];

const BLOCK_LABEL = {
  summary: '任务概要', versions: 'VersionSet', steps: '步骤',
  payload: '载荷', handovers: '交接', mode: '生产模式', epoch: '站点代次',
  lease: '租约', degradedGrant: '降级授权', reconciliation: '在途对账',
};

// blockNotice 渲染子块降级提示：契约 §2.4，只有概要失败才整页报错。
function blockNotice(block, data) {
  const errs = data.blockErrors || [];
  const err = errs.find((e) => e.block === block);
  const missing = (data.unavailableBlocks || []).includes(block);
  if (!err && !missing) return '';
  const detail = err
    ? `${err.code || 'BLOCK_UNAVAILABLE'}：${err.message || '子块读取失败'}`
    : '本次未取到该子块（unavailableBlocks）';
  return notice('warn', `${BLOCK_LABEL[block] || block}暂不可用`,
    `${detail}；其余子块正常展示，页面不因该子块失败整页报错。`);
}

// wmsProjection 统一渲染 V2.13 投影（空对象=无 WMS 投影）。
function wmsProjection(wms) {
  if (!wms || (!wms.state && !wms.rawState)) return '<span class="muted-2">—</span>';
  return `${wmsStateBadge(wms.state, wms.rawState)}`
    + `${wms.externalStationCode ? ` · <span class="mono tiny">${esc(wms.externalStationCode)}</span>` : ''}`
    + `${wms.layer !== undefined ? ` · 层 ${esc(wms.layer)}` : ''}`
    + `${wms.vehicleId ? `<div class="tiny muted-2 mono">${esc(wms.vehicleId)}</div>` : ''}`;
}

// summaryPanel 概要：任务标识 + 阻塞 + 时间；summary 必有（404 已在加载层处理）。
function summaryPanel(d) {
  const s = d.summary || {};
  return `<div class="grid two">
    ${card({
      title: '任务标识',
      hint: 'summary',
      body: kv([
        ['taskId', `<span class="mono">${esc(s.taskId || '—')}</span>`],
        ['externalTaskId', `<span class="mono">${esc(s.externalTaskId || '—')}</span>`],
        ['来源 / 批次', `${esc(s.sourceId || '—')}${s.batchId ? ` · ${esc(s.batchId)}` : ''}`],
        ['内部状态', taskStateBadge(s.state || '')],
        ['V2.13 投影', wmsProjection(s.wmsStatus)],
        ['优先级', `<span class="mono">${esc(s.priorityClass || '—')}</span>`],
        ['taskVersion', `<span class="mono">v${esc(strNum(s.taskVersion))}</span>`],
        ['当前步骤', `<span class="mono">${esc(s.currentStepId || '—')}</span>`],
        ['车辆 / 车型', `${esc(s.vehicleId || '—')} · ${esc(s.machineType || '—')}`],
        ['激活版本', `<span class="mono">${esc(s.activationId || '—')}</span>`],
        ['创建 / 更新', `${esc(fmtAt(s.createdAt, true))} / ${esc(fmtAt(s.updatedAt, true))}`],
        ['归档', boolOf(s.archived) ? badge('已归档', '') : '<span class="muted-2">否</span>'],
      ]),
    })}
    ${card({
      title: '阻塞与版本绑定',
      hint: 'blockedByTaskIds / activationId',
      body: `${
        (s.blockedByTaskIds || []).length
          ? `<div class="row" style="flex-wrap:wrap;gap:6px">${(s.blockedByTaskIds || []).map((id) => `<a class="mono tiny" href="#/tasks/${esc(id)}">${esc(id)}</a>`).join('、')}</div>`
          : '<div class="tiny muted-2">未记录未终态前驱任务（blockedByTaskIds 为空）。</div>'
      }
      <div class="mt10 tiny muted-2">激活版本为空表示受理时未绑定激活版本；契约不提供 dueAt / 失败 reason（V1.2 补列）。</div>`,
    })}
  </div>
  <div class="mt14">${versionsCard(d)}</div>`;
}

// versionsCard VersionSet：清单损坏时字段省略并进 blockErrors。
function versionsCard(d) {
  const degraded = blockNotice('versions', d);
  if (degraded) return card({ title: '版本组合（VersionSet）', body: degraded });
  const v = d.versions;
  if (!v) return card({ title: '版本组合（VersionSet）', body: gapState('服务端未返回 versions 子块，且未声明失败原因。') });
  return card({
    title: '版本组合（VersionSet）',
    hint: '字段对齐 proto VersionSet',
    body: kv([
      ['releaseId', `<span class="mono">${esc(v.releaseId || '—')}</span>`],
      ['mapRevision', `<span class="mono">${esc(v.mapRevision || '—')}</span>`],
      ['domainRevision', `<span class="mono">${esc(v.domainRevision || '—')}</span>`],
      ['deviceProfileRevision', `<span class="mono">${esc(v.deviceProfileRevision || '—')}</span>`],
      ['workflowRevision', `<span class="mono">${esc(v.workflowRevision || '—')}</span>`],
      ['policyRevision', `<span class="mono">${esc(v.policyRevision || '—')}</span>`],
    ]) + '<div class="tiny muted-2 mt10">空值表示该维度未记录（契约 §4），页面不补造。</div>',
  });
}

// stepsPanel 步骤：空数组与子块失败都表现为字段省略，用 unavailableBlocks 区分。
function stepsPanel(d) {
  const degraded = blockNotice('steps', d);
  if (degraded) return degraded;
  const steps = d.steps || [];
  if (!steps.length) return emptyState('该任务暂无命令意图步骤', '契约：steps 省略表示没有步骤；若为子块失败，unavailableBlocks 会列出 steps。');
  return `${notice('warn', '步骤最多 500 条（不是全量）',
    '契约 §4：steps 单次最多返回 500 条，超出部分不返回且无截断标记；steps.length 不能当作任务真实步骤总数，需要全量请用 Q11 证据查询或 V1.2 明细接口。'
    + '<span class="mono"> actionType </span>为原始动作文本（如 lift.request_floor），与载荷 plannedActions 的枚举名不是同一口径。')}
  ${table({
    compact: true,
    columns: [
      { label: '步骤', render: (s) => `<span class="mono">${esc(s.stepId)}</span><div class="tiny muted-2">iteration ${esc(s.iteration ?? 1)}</div>` },
      { label: '动作（原始文本）', render: (s) => `<span class="mono tiny">${esc(s.actionType || '—')}</span>` },
      { label: '目标资源', cls: 'mono tiny', render: (s) => esc(s.targetResourceId || '—') },
      { label: '状态', render: (s) => badge(s.state || '—', s.state === 'SUCCEEDED' ? 'ok' : s.state === 'FAILED' || s.state === 'REJECTED' ? 'danger' : s.state === 'UNKNOWN' ? 'warn' : 'info') },
      { label: '命令', cls: 'mono tiny', render: (s) => esc(s.commandId || '—') },
      { label: '设备 / 会话', render: (s) => `<span class="mono tiny">${esc(s.deviceId || '—')}</span><div class="tiny muted-2">gen ${esc(strNum(s.sessionGeneration))}</div>` },
      { label: '提交时间', render: (s) => `<span class="tiny mono">${esc(fmtAt(s.committedAt, true))}</span>` },
      { label: '交接', cls: 'mono tiny', render: (s) => esc(s.handoverId || '—') },
    ],
    rows: steps,
  })}`;
}

// payloadPanel 载荷：includePayload=false 时不显示；子块失败时降级提示。
function payloadPanel(d, includePayload) {
  if (!includePayload) {
    return notice('', '本次未读取载荷子块', '请求使用 includePayload=false，契约规定省略 payload 且不计入 unavailableBlocks；勾选「包含载荷」可重新读取。');
  }
  const degraded = blockNotice('payload', d);
  if (degraded) return degraded;
  const p = d.payload;
  if (!p) return emptyState('没有载荷子块', '服务端未返回 payload（可能任务没有受理请求快照，或子块失败已列入 unavailableBlocks）。');
  const actions = p.plannedActions || [];
  return `<div class="grid two">
    ${card({
      title: '受理请求快照',
      hint: 'TaskPayloadView（脱敏）',
      body: kv([
        ['requestedVehicleId', `<span class="mono">${esc(p.requestedVehicleId || '—')}</span>`],
        ['requiredMachineType', `<span class="mono">${esc(p.requiredMachineType || '—')}</span>`],
        ['vehicleSelectorRef', `<span class="mono">${esc(p.vehicleSelectorRef || '—')}</span>`],
        ['requestDigest', `<span class="mono tiny">${esc(p.requestDigest || '—')}</span>`],
        ['maskedFields', (p.maskedFields || []).map((f) => `<span class="mono tiny">${esc(f)}</span>`).join('、') || '<span class="muted-2">无</span>'],
        ['carrierNosMasked', (p.carrierNosMasked || []).map((v) => `<span class="mono tiny">${esc(v)}</span>`).join('、') || '<span class="muted-2">—</span>'],
      ]) + '<div class="tiny muted-2 mt10">requestDigest 是幂等摘要，不是明文请求体；载具号由服务端脱敏（前 2 后 2）。</div>',
    })}
    ${card({
      title: '有序动作（plannedActions）',
      hint: '受理固化的动作序列 · actionType 为枚举名',
      body: `${table({
        compact: true,
        columns: [
          { label: 'seq', cls: 'num', render: (a) => esc(a.seq ?? '—') },
          { label: 'actionType（枚举）', cls: 'mono tiny', render: (a) => esc(a.actionType || '—') },
          { label: '外部工位', cls: 'mono tiny', render: (a) => esc(a.externalStationCode || '—') },
          { label: '层', cls: 'num', render: (a) => esc(a.layer ?? '—') },
        ],
        rows: actions,
        empty: '没有计划动作',
        emptyDesc: 'payload 中未返回 plannedActions（零值字段省略）。',
      })}
      <div class="tiny muted-2 mt10">口径差异：此处 actionType 是 <span class="mono">TaskAction.Type</span> 枚举名（如 TASK_ACTION_LOAD），步骤列表的 actionType 是原始动作文本，两者不可直接字符串比较。</div>`,
    })}
  </div>`;
}

// handoverPanel 交接：详情响应已带脱敏后的 HandoverEvidence。
function handoverPanel(d) {
  const degraded = blockNotice('handovers', d);
  if (degraded) return degraded;
  const items = d.handovers || [];
  return `${notice('warn', '交接最多 100 条（不是全量）',
    '契约 §4：handovers 单次最多返回 100 条，超出部分不返回且无截断标记；不能把表内条数当作任务交接总数。')}
  ${table({
    compact: true,
    columns: [
      { label: 'handoverId', cls: 'mono tiny', render: (h) => esc(h.handoverId) },
      { label: 'stepId', cls: 'mono tiny', render: (h) => esc(h.stepId || '—') },
      { label: 'loadId', cls: 'mono tiny', render: (h) => esc(h.loadId || '—') },
      { label: '起止点', render: (h) => `<span class="mono tiny">${esc(h.fromPointId || '—')} → ${esc(h.toPointId || '—')}</span>` },
      { label: 'outcome', render: (h) => outcomeBadge(h.outcome) },
      { label: '发生时间', render: (h) => `<span class="tiny mono">${esc(fmtAt(h.occurredAt, true))}</span>` },
      { label: '确认工位', cls: 'mono tiny', render: (h) => esc(h.confirmedLoadPointId || '—') },
      { label: '载具号（脱敏）', cls: 'mono tiny', render: (h) => (h.carrierNosMasked || []).join('、') || '—' },
      { label: '原因', cls: 'tiny', render: (h) => esc(h.reason ? [h.reason.code, h.reason.message].filter(Boolean).join(': ') : '—') },
    ],
    rows: items,
    empty: '该任务暂无交接记录',
    emptyDesc: '契约：handovers 省略表示没有交接；子块失败会列入 unavailableBlocks。',
  })}`;
}

// exportButton 只读版禁用导出（写操作）。
function exportButton(attr, label) {
  return `<button class="btn sm" ${attr} disabled title="V1.1 只读版不创建证据导出（写操作待后续批次）">${label}<span class="stub">只读版</span></button>`;
}

// gatePanel 派发门禁：V1.1 不提供申请入口，仅展示当前 taskVersion 与契约说明。
function gatePanel(taskId, summary) {
  const version = summary ? strNum(summary.taskVersion) : '';
  return `
    ${notice('warn', 'Q12：人工只能申请重新评估，不能绕过证据校验',
      '核心只读执行固定检查项（含 RESOURCE_OWNERSHIP / HANDOVER_SEQUENCE）；V1.1 只读版不提供申请入口，'
      + '页面不复算门禁结论、不伪造门禁状态。')}
    <div class="mt14">${card({
      title: '派发门禁复核',
      hint: 'POST /dispatch-reevaluations · 写操作 · V1.1 只读版不调用',
      right: `<button class="btn sm" disabled title="V1.1 只读版不提供复核申请">申请重新评估<span class="stub">只读版</span></button>`,
      body: `${gapState('契约只提供按 reevaluationId 查询复核结果，没有按 taskId 读取当前门禁的接口；V1.1 不提供申请入口。')}
        <div class="mt10">${kv([
          ['target', `<span class="mono">TASK · ${esc(taskId)}</span>`],
          ['expectedTaskVersion', `<span class="mono">${version ? `v${esc(version)}` : '—'}</span>`],
          ['证据新鲜度/隔离证据', '<span class="tiny muted-2">由核心在复核时读取，前端不伪造</span>'],
        ])}</div>`,
    })}</div>`;
}

export function render(ctx) {
  const taskId = ctx.taskId || '';
  const actions = [
    '<label class="tiny muted" style="display:inline-flex;gap:6px;align-items:center"><input type="checkbox" id="tdPayload" checked> 包含载荷</label>',
    '<button class="btn sm" disabled title="V1.1 只读版不提供任务控制（暂停/恢复接口待接入）">暂停/恢复<span class="stub">只读版</span></button>',
    '<button class="btn sm danger" disabled title="V1.1 只读版不提供人工接管入口（接口待接入）">发起接管<span class="stub">只读版</span></button>',
    '<a class="btn sm ghost" href="#/tasks">返回列表</a>',
  ].join('');
  return `
    ${pageHead(`${taskId || '（缺失 taskId）'} · 任务详情`, 'GET /console/tasks/{taskId} · D22 只读接口；子块失败按契约降级展示', actions)}
    ${sourceBanner('live', '任务概要/步骤/VersionSet/载荷/交接来自 D22 只读接口；命令证据仍走 Q11 只读接口。')}
    <div class="mt14">
      ${tabs(TABS, 'summary')}
      <div data-tab-body="summary">${loadingState('正在读取任务详情…')}</div>
      <div data-tab-body="steps" hidden>${loadingState('正在读取任务详情…')}</div>
      <div data-tab-body="payload" hidden>${loadingState('正在读取任务详情…')}</div>
      <div data-tab-body="handover" hidden>${loadingState('正在读取任务详情…')}</div>
      <div data-tab-body="evidence" hidden>${evidenceShell()}</div>
      <div data-tab-body="gate" hidden></div>
    </div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/tasks/{taskId}', note: 'D22 任务详情（真实只读，task.read；支持 includePayload）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/evidence/commands', note: 'Q11 命令证据（真实只读，evidence.read；需人工点击查询）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/evidence-exports', note: 'Q11 异步导出（写；V1.1 只读版不调用）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations', note: 'Q12 申请复核（写；V1.1 只读版不调用）' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '契约未覆盖（Q11 仅证据与导出，不含任务控制），待后端排期' },
    ], { note: '子块失败语义（契约 §2.4）：versions/steps/payload/handovers 失败时 HTTP 仍 200，页面按 blockErrors / unavailableBlocks 降级。' })}`;
}

// evidenceShell 命令证据：Q11 只读，需人工点击才查询（避免 URL taskId 自动触发）。
function evidenceShell() {
  return `${notice('', 'Q11 只读与脱敏口径',
    '命令证据只读；按站点鉴权；列是否展示以响应 maskedFields 为准，页面不硬编码脱敏列。'
    + '<strong>本版不自动查询</strong>：点击下方按钮后才发出只读 GET。')}
    <div class="mt14">${card({
    title: '命令执行证据（CommandEvidence）',
    hint: 'GET /evidence/commands · evidence.read',
    right: exportButton('data-export-command', '导出命令证据'),
    body: `<div class="mb10"><button class="btn sm" data-evidence-load>按该 taskId 查询只读证据</button></div>
      <div data-command-slot>${emptyState('尚未查询', '点击上方按钮后读取命令执行证据。')}</div>
      <div data-command-pager></div>`,
  })}</div>`;
}

export async function mount(root, ctx) {
  const taskId = ctx.taskId || '';
  const payloadToggle = root.querySelector('#tdPayload');
  let summary = null;
  let includePayload = true;

  const setPanel = (name, html) => {
    const el = root.querySelector(`[data-tab-body="${name}"]`);
    if (el) el.innerHTML = html;
  };
  const setAllLoading = () => {
    ['summary', 'steps', 'payload', 'handover'].forEach((k) => setPanel(k, loadingState('正在读取任务详情…')));
    setPanel('gate', loadingState('正在读取任务详情…'));
  };

  const loadDetail = async () => {
    setAllLoading();
    try {
      const query = includePayload ? {} : { includePayload: 'false' };
      const d = await consoleReadApi.taskDetail(taskId, query);
      summary = d.summary || null;
      setPanel('summary', summaryPanel(d));
      setPanel('steps', stepsPanel(d));
      setPanel('payload', payloadPanel(d, includePayload));
      setPanel('handover', handoverPanel(d));
      setPanel('gate', summary ? gatePanel(taskId, summary) : gapState('任务概要未返回，无法展示 taskVersion。'));
      // 顶层降级：列出本次未取到的子块，避免用户误以为数据完整。
      if ((d.blockErrors || []).length || (d.unavailableBlocks || []).length) {
        const blocks = (d.blockErrors || []).map((e) => `${e.block}(${e.code || 'BLOCK_UNAVAILABLE'})`)
          .concat((d.unavailableBlocks || []).map((b) => `${b}(未取到)`));
        const slot = root.querySelector('[data-tab-body="summary"]');
        if (slot) slot.insertAdjacentHTML('afterbegin', `<div class="mb10">${notice('warn', '部分子块降级展示', `本次异常子块：<span class="mono">${esc([...new Set(blocks)].join('、'))}</span>；各页签内已按子块标注，不影响其余字段。`)}</div>`);
      }
    } catch (err) {
      const hint = err.status === 404
        ? emptyState('任务不存在', '契约返回 TASK_NOT_FOUND：taskId 可能已过保留期或输入有误；请回到任务列表重新选择。', '<a class="btn sm" href="#/tasks">返回任务列表</a>')
        : errorState(err, '任务详情读取失败（task.read）');
      setPanel('summary', hint);
      ['steps', 'payload', 'handover', 'gate'].forEach((k) => setPanel(k, gapState('任务概要读取失败，子块未加载。')));
      bindRetry(root.querySelector('[data-tab-body="summary"]'), loadDetail);
    }
  };

  root.querySelectorAll('[data-tab]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const key = btn.getAttribute('data-tab');
      root.querySelectorAll('[data-tab]').forEach((b) => b.classList.toggle('active', b === btn));
      root.querySelectorAll('[data-tab-body]').forEach((body) => {
        body.hidden = body.getAttribute('data-tab-body') !== key;
      });
    });
  });

  if (payloadToggle) {
    payloadToggle.addEventListener('change', () => {
      includePayload = payloadToggle.checked;
      loadDetail();
    });
  }

  // 命令证据：点击后才查询，带游标分页。
  let evidencePage = { tokens: [''], idx: 0 };
  let commandRows = [];
  const commandSlot = root.querySelector('[data-command-slot]');
  const commandPager = root.querySelector('[data-command-pager]');

  const loadCommands = async () => {
    if (!commandSlot) return;
    commandSlot.innerHTML = loadingState('正在读取命令证据…');
    commandPager.innerHTML = '';
    try {
      const reply = await consoleApi.commands({
        taskId,
        pageSize: 20,
        pageToken: evidencePage.tokens[evidencePage.idx] || undefined,
      });
      commandRows = reply.items || [];
      const masked = reply.maskedFields || [];
      commandSlot.innerHTML = `${table({
        compact: true,
        columns: [
          { label: 'commandId', cls: 'mono tiny', render: (c) => esc(c.commandId) },
          { label: 'stepId', cls: 'mono tiny', render: (c) => esc(c.stepId || '—') },
          { label: 'deviceId', cls: 'mono tiny', render: (c) => esc(c.deviceId || '—') },
          { label: 'attemptNo', cls: 'num', render: (c) => `#${esc(c.attemptNo ?? 1)}` },
          { label: 'state', render: (c) => badge(c.state || '—', c.state === 'RESULT_UNKNOWN' ? 'danger' : c.state === 'ATTEMPTED' ? 'info' : 'warn') },
          { label: 'sessionGeneration', cls: 'mono tiny', render: (c) => esc(strNum(c.sessionGeneration)) },
          { label: 'order / action', render: (c) => `<span class="mono tiny">${esc(c.orderId || '—')}#${esc(c.orderUpdateId ?? '')}</span><div class="tiny muted-2">${esc(c.actionId || '')}</div>` },
          { label: 'sentAt', render: (c) => `<span class="tiny mono">${esc(fmtAt(c.sentAt, true))}</span>` },
          { label: 'lastEvidenceAt', render: (c) => `<span class="tiny mono">${esc(fmtAt(c.lastEvidenceAt, true))}</span>` },
          { label: 'reason', cls: 'tiny', render: (c) => esc(c.reason ? [c.reason.code, c.reason.message].filter(Boolean).join(': ') : '—') },
          { label: '操作', render: (c, i) => `<button class="btn sm ghost" data-command-detail="${esc(c.commandId)}" data-command-index="${i}">详情</button>` },
        ],
        rows: commandRows,
        empty: '该任务暂无命令证据',
        emptyDesc: '命令意图与执行证据由核心落库；无记录时检查 taskId/deviceId。',
      })}
      <div class="tiny muted-2" style="padding:6px 4px">maskedFields：${masked.map((f) => `<span class="mono">${esc(f)}</span>`).join('、') || '无'}</div>`;
      if (commandPager) {
        commandPager.innerHTML = `<div class="row" style="gap:10px;padding:6px 4px">
          <button class="btn sm ghost" data-cmd-prev ${evidencePage.idx > 0 ? '' : 'disabled'}>上一页</button>
          <span class="tiny muted-2">第 ${evidencePage.idx + 1} 页 · 本页 ${commandRows.length} 条${reply.hasMore ? ' · 还有下一页' : ' · 已到末页'}</span>
          <button class="btn sm ghost" data-cmd-next ${reply.hasMore && reply.nextPageToken ? '' : 'disabled'}>下一页</button>
        </div>`;
        const prev = commandPager.querySelector('[data-cmd-prev]');
        const next = commandPager.querySelector('[data-cmd-next]');
        if (prev) prev.addEventListener('click', () => { if (evidencePage.idx === 0) return; evidencePage.idx -= 1; loadCommands(); });
        if (next) next.addEventListener('click', () => {
          if (!reply.hasMore || !reply.nextPageToken) return;
          evidencePage.tokens = evidencePage.tokens.slice(0, evidencePage.idx + 1);
          evidencePage.tokens.push(reply.nextPageToken);
          evidencePage.idx += 1;
          loadCommands();
        });
      }
    } catch (err) {
      commandSlot.innerHTML = errorState(err, '命令证据读取失败（evidence.read）');
      bindRetry(commandSlot, loadCommands);
    }
  };

  const loadBtn = root.querySelector('[data-evidence-load]');
  if (loadBtn) {
    loadBtn.addEventListener('click', () => {
      loadBtn.disabled = true;
      evidencePage = { tokens: [''], idx: 0 };
      loadCommands();
    });
  }

  root.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-command-detail]');
    if (!btn) return;
    const index = Number(btn.getAttribute('data-command-index'));
    const row = Number.isInteger(index) && commandRows[index] ? commandRows[index] : { commandId: btn.getAttribute('data-command-detail') };
    openDrawer({ title: `命令详情 · ${row.commandId}`, body: kv([
      ['commandId', `<span class="mono">${esc(row.commandId)}</span>`],
      ['taskId / stepId', `<span class="mono">${esc(row.taskId || '—')}</span> / ${esc(row.stepId || '—')}`],
      ['deviceId', `<span class="mono">${esc(row.deviceId || '—')}</span>`],
      ['attemptNo', `#${esc(row.attemptNo ?? 1)}`],
      ['state', badge(row.state || '—', row.state === 'RESULT_UNKNOWN' ? 'danger' : 'warn')],
      ['sessionGeneration', `<span class="mono">${esc(strNum(row.sessionGeneration))}</span>`],
      ['sentAt', `<span class="mono tiny">${esc(fmtAt(row.sentAt, true))}</span>`],
      ['lastEvidenceAt', `<span class="mono tiny">${esc(fmtAt(row.lastEvidenceAt, true))}</span>`],
      ['reason', esc(row.reason ? [row.reason.code, row.reason.message].filter(Boolean).join(': ') : '—')],
    ]) });
  });

  await loadDetail();
}
