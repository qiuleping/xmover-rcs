// 任务详情：V1.1 运营只读版。
//
// 任务详情聚合接口未提供（设计说明 §7.1 第 1 条），页面不渲染任何示例任务字段：
// 概要 / 步骤 / 回传事件改为显式缺口空态。交接与命令证据是真实只读接口（Q11），
// 但不再按 URL 里的 taskId 自动查询：来源未确认时须人工点击后才发出只读 GET，
// 原型样本 taskId 一律不查询、不导出。派发门禁申请复核属写操作，V1.1 全部置灰。

import { TASK_SOURCE, SAMPLE_SOURCE, SAMPLE_WRITE_BLOCKED, taskSourceOf } from '../fixtures.js';
import { consoleApi } from '../api.js';
import {
  pageHead, card, kv, table, tabs, notice, apiPanel, sourceBanner, gapState, emptyState, esc,
  outcomeBadge, badge, loadingState, errorState, bindRetry, openDrawer,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '任务详情',
  subtitle: 'V1.1 只读版：任务主体接口未提供，只展示真实只读证据入口，不提供任何写操作。',
  perm: 'task.read',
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

// summaryTab：任务标识/版本组合/载荷/交接字段均无聚合出口，只给缺口空态。
function summaryTab() {
  return card({
    title: '任务概要',
    hint: '无任务详情聚合接口',
    body: gapState('任务标识、VersionSet、载荷与域交接字段没有 HTTP 聚合出口（§7.1 第 1 条）；'
      + 'V1.1 不渲染任何示例任务字段，缺失字段不补造。'),
  });
}

// stepsTab：步骤表无查询出口，保持表格布局但不留示例行。
function stepsTab() {
  return card({
    title: '步骤',
    hint: '步骤表无查询出口',
    body: gapState('步骤状态依赖任务详情接口；命令级证据可在「交接与证据」页签按 taskId 只读查询（Q11）。'),
  });
}

// exportButton 生成禁用态导出入口：V1.1 只读版不创建导出（写），
// 样本 taskId 额外标注「样本数据不可提交」。
function exportButton(attr, label, sample) {
  const tag = sample ? SAMPLE_WRITE_BLOCKED : '只读版';
  const title = sample
    ? `${SAMPLE_WRITE_BLOCKED}：原型样本 taskId 不创建导出`
    : 'V1.1 只读版不创建证据导出（写操作待后续批次）';
  return `<button class="btn sm" ${attr} disabled title="${esc(title)}">${label}<span class="stub">${esc(tag)}</span></button>`;
}

// evidenceTab：Q11 只读容器。真实接口存在，但只有非样本 taskId 才提供查询入口，
// 且必须人工点击后才发出 GET，避免 URL 里的任意 taskId 直接触发查询。
function evidenceTab(task) {
  const sample = task.sample;
  const guard = sample
    ? notice('warn', SAMPLE_WRITE_BLOCKED,
      '该 taskId 来自原型样本，不是真实任务；交接与命令证据查询、导出入口全部禁用，不会发出任何请求。')
    : notice('warn', 'taskId 来源未确认',
      '任务详情聚合接口未提供，页面无法确认该 taskId 是否真实存在；下方查询是只读 GET（Q11），'
      + '点击按钮后才会发出，不写任何数据。');
  const handoverBody = sample
    ? gapState('样本 taskId 不查询证据接口。')
    : `<div class="mb10"><button class="btn sm" data-evidence-load>按该 taskId 查询只读证据</button></div>
       <div data-handover-slot>${emptyState('尚未查询', '点击上方按钮后读取交接明细（GET /evidence/handovers）。')}</div>
       <div data-handover-pager></div>`;
  const commandBody = sample
    ? gapState('样本 taskId 不查询证据接口。')
    : `<div data-command-slot>${emptyState('尚未查询', '点击上方按钮后读取命令执行证据（GET /evidence/commands）。')}</div>
       <div data-command-pager></div>`;
  return `
    ${notice('', 'Q11 只读与脱敏口径',
      '证据与交接明细只读；按站点鉴权（令牌站点 = 路径 siteId）；凭据永不返回，令牌引用只回末 4 位，'
      + '载具号保留前 2 后 2。列是否展示以响应 maskedFields 为准，页面不硬编码脱敏列、不二次加工原始值。')}
    <div class="mt14">${guard}</div>
    <div class="mt14">${card({
      title: '交接明细（HandoverEvidence）',
      hint: `GET /evidence/handovers?taskId=${esc(task.taskId)}&pageSize=20&pageToken=…`,
      right: exportButton('data-export-handover', '导出交接', sample),
      body: handoverBody,
    })}</div>
    <div class="mt14">${card({
      title: '命令执行证据（CommandEvidence）',
      hint: `GET /evidence/commands?taskId=${esc(task.taskId)}&pageSize=20&pageToken=…`,
      right: exportButton('data-export-command', '导出命令证据', sample),
      body: commandBody,
    })}</div>`;
}

// gateTab：V1.1 不提供申请入口；样本 taskId 明确标注不可提交。
function gateTab(task) {
  const right = task.sample
    ? `<button class="btn sm" disabled title="${esc(SAMPLE_WRITE_BLOCKED)}：原型样本 taskId 不能提交复核">申请重新评估<span class="stub">${esc(SAMPLE_WRITE_BLOCKED)}</span></button>`
    : `<button class="btn sm" disabled title="任务状态不可确认（任务详情聚合接口未提供），不发起复核申请">申请重新评估<span class="stub">状态不可确认</span></button>`;
  const gateNotice = task.sample
    ? notice('warn', SAMPLE_WRITE_BLOCKED,
      '该 taskId 来自原型样本，也没有真实 taskVersion；提交复核会以假 taskId 写入真实审计，因此入口禁用且不会发出请求。')
    : notice('warn', '不能对任意 taskId 提交复核',
      '任务状态未知（无任务详情聚合接口），无法确认该 taskId 是否处于门禁阻塞状态；为避免误提交，入口置灰。');
  return `
    ${notice('warn', 'Q12：人工只能申请重新评估，不能绕过证据校验',
      '核心只读执行固定检查项（含 RESOURCE_OWNERSHIP / HANDOVER_SEQUENCE），检查码与结果以响应 checks 为准，前端只展示、不复算门禁结论；'
      + 'evidenceRefs 仅作审计引用，不作为放行依据；SATISFIED 只表示门禁通过，不代表已派发。')}
    <div class="mt14">${card({
      title: '派发门禁复核',
      hint: 'POST /dispatch-reevaluations · 写操作 · V1.1 只读版不调用',
      right,
      body: `${gateNotice}
        <div class="mt14">${gapState('门禁摘要与复核结果只提供按 reevaluationId 查询，没有按 taskId 读取当前门禁的接口；V1.1 不提供申请入口。')}</div>
        <div class="mt10">${kv([
          ['target', `<span class="mono">TASK · ${esc(task.taskId)}</span>`],
          ['expectedTaskVersion', '<span class="tiny muted-2">—（无任务接口，不伪造版本）</span>'],
          ['证据新鲜度/隔离证据', '<span class="tiny muted-2">由核心在复核时读取，前端不伪造</span>'],
        ])}</div>`,
    })}</div>
    <div class="mt14">${notice('', '状态机（契约 §6.5）',
      '<span class="mono">PENDING → RUNNING → SATISFIED / STILL_BLOCKED / REJECTED / FAILED</span>；'
      + 'PENDING 超 5 min 转 EXPIRED；STILL_BLOCKED 后按 nextEligibleAt 冷却（默认 30 s）才可再申请。')}</div>`;
}

// callbackTab：任务级回传事件聚合无出口，跳转真实回传事件列表（只读）。
function callbackTab() {
  return card({
    title: '回传事件与投递',
    hint: '任务级回传聚合无出口',
    right: '<a class="btn sm ghost" href="#/wms/outbox">查看回传事件（只读）</a>',
    body: gapState('任务级回传事件列表没有聚合出口；控制台只提供全站回传事件只读列表（GET /callback-events）。'),
  });
}

export function render(ctx) {
  const taskId = ctx.taskId || '';
  const source = taskSourceOf(taskId);
  const task = { taskId: taskId || '（缺失 taskId）', source, sample: source === TASK_SOURCE.SAMPLE };

  const actions = [
    '<button class="btn sm" disabled title="V1.1 只读版不提供任务控制（暂停/恢复接口待接入）">暂停/恢复<span class="stub">只读版</span></button>',
    '<button class="btn sm danger" disabled title="V1.1 只读版不提供人工接管入口（接口待接入）">发起接管<span class="stub">只读版</span></button>',
    '<a class="btn sm ghost" href="#/tasks">返回列表</a>',
  ].join('');

  return `
    ${pageHead(`${task.taskId} · 任务详情`, 'V1.1 运营只读版 · 任务详情聚合接口未提供 · 状态/版本/更新时间不可读', actions)}
    ${task.sample
      ? sourceBanner('sample', SAMPLE_SOURCE.note)
      : sourceBanner('gap', '任务详情聚合接口未提供（§7.1 第 1 条），本页不展示示例任务字段；'
        + '交接与命令证据是真实只读接口（Q11），样本 taskId 不查询。')}
    <div class="mt14">
      ${tabs(TABS, 'summary')}
      <div data-tab-body="summary">${summaryTab()}</div>
      <div data-tab-body="steps" hidden>${stepsTab()}</div>
      <div data-tab-body="evidence" hidden>${evidenceTab(task)}</div>
      <div data-tab-body="gate" hidden>${gateTab(task)}</div>
      <div data-tab-body="callback" hidden>${callbackTab()}</div>
    </div>
    ${apiPanel([
      { status: 'grpc', path: 'TaskControl.GetTask', note: '任务视图仅内部 gRPC；详情聚合接口待建，V1.1 不渲染示例字段' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/evidence/handovers', note: 'Q11 交接明细（真实只读，evidence.read；非样本 taskId 需人工点击查询）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/evidence/commands', note: 'Q11 命令证据（真实只读，evidence.read；非样本 taskId 需人工点击查询）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/evidence-exports', note: 'Q11 异步导出（写；V1.1 只读版不调用）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations', note: 'Q12 申请复核（写；V1.1 只读版不调用，样本 taskId 明确不可提交）' },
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
  const taskId = ctx.taskId || '';
  const sample = taskSourceOf(taskId) === TASK_SOURCE.SAMPLE;
  let evidenceLoaded = false;

  root.querySelectorAll('[data-tab]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const key = btn.getAttribute('data-tab');
      root.querySelectorAll('[data-tab]').forEach((b) => b.classList.toggle('active', b === btn));
      root.querySelectorAll('[data-tab-body]').forEach((body) => {
        body.hidden = body.getAttribute('data-tab-body') !== key;
      });
    });
  });

  const loadBtn = root.querySelector('[data-evidence-load]');
  if (loadBtn) {
    loadBtn.addEventListener('click', () => {
      if (evidenceLoaded || sample) return;
      evidenceLoaded = true;
      loadBtn.disabled = true;
      loadEvidence(root, taskId);
    });
  }
}
