// 任务详情：对接 D22 只读接口 GET /console/tasks/{taskId}。
//
// 契约见 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §4：
// - 概要/步骤/VersionSet/载荷/交接来自详情响应；子块失败时 HTTP 仍 200，
//   通过 blockErrors[] / unavailableBlocks[] 标注，页面按子块降级，不整页报错；
// - includePayload=false 时省略 payload，页面不显示载荷块；
// - 64 位整数为字符串、零值字段省略、时间为 RFC3339。
//
// 处置入口（V1.2 · PR #70）：取消/暂停/恢复/改派/发起接管走 actions.js 的真实写路由；
// 阶段判定是**前端推导**（只读契约没有 phase 字段），一律标注推导依据，最终以服务端
// 稳定拒绝码为准（C4 交接中无法提前判定，交给服务端返回 *_IN_TRANSFER）。
// 第二段「现场确认」的工单列表来自 PR #73 只读查询 GET /console/tasks/{taskId}/takeovers，
// 不再读本机 localStorage（刷新页面或换人进入都看到同一份服务端事实）。
// 派发门禁申请与证据导出仍属 V1.1 只读版，继续置灰。

import { consoleReadApi, consoleApi, REASON_HINTS } from '../api.js';
import { openTaskAction, openTakeoverConfirm } from '../actions.js';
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

// ---------- D23/D24 处置区：阶段判定、动作使能、原因与下一步 ----------
//
// 判定来源声明：只读契约（TaskDetailView）没有 phase / holdState / handoffState 字段，
// 所以 C0–C5 只能由「state + 步骤 command_id/result_state + summary.reasonCode」推导，
// 界面上必须写明「前端推导」，并保留服务端稳定拒绝码作为最终判定（D23 §2.1 唯一判定表）。
const TERMINAL_STATES = ['TASK_SUCCEEDED', 'TASK_FAILED', 'TASK_CANCELED'];
const LOCKED_STATES = ['TASK_CANCELING', 'TASK_RECONCILING'];

// cargoEvidence 判断界面能否看到载货事实（只用于提前提示「可能要双人」，不作为判定）。
// 依据：交接记录带 loadId、计划动作含 LOAD/UNLOAD、步骤动作含 load/unload、取消待落货原因码。
function cargoEvidence(d) {
  const s = d.summary || {};
  const steps = d.steps || [];
  const planned = ((d.payload || {}).plannedActions) || [];
  const byHandover = (d.handovers || []).some((h) => h.loadId);
  const byPlan = planned.some((a) => /LOAD|UNLOAD/.test(String(a.actionType || '').toUpperCase()));
  const byStep = steps.some((st) => /load|unload|pick|drop/i.test(String(st.actionType || '')));
  const byReason = s.reasonCode === 'CANCEL_CARGO_PENDING_DROP';
  return byHandover || byPlan || byStep || byReason;
}

// stageOf 推导取消阶段（C0–C5 + DONE/CANCELING）。basis 逐条列出依据，避免黑箱结论。
function stageOf(d) {
  const s = d.summary || {};
  const state = s.state || '';
  const steps = d.steps || [];
  const unknownStep = steps.some((st) => String(st.state || '').toUpperCase() === 'UNKNOWN');
  const hasCommand = steps.some((st) => st.commandId);
  const inFlight = steps.some((st) => ['COMMITTED', 'ATTEMPTED'].includes(String(st.state || '').toUpperCase()));
  const basis = [];
  const out = { code: 'C0', label: '等待态（未下发）', ambiguous: false, basis, inFlight, hasCommand, unknownStep };
  if (TERMINAL_STATES.includes(state)) {
    return { ...out, code: 'DONE', label: '终态（幂等返回）', basis: [`state=${state}`] };
  }
  if (state === 'TASK_CANCELING') {
    return { ...out, code: 'CANCELING', label: '取消处理中（等停稳证据收尾）', basis: ['state=TASK_CANCELING'] };
  }
  if (state === 'TASK_RECONCILING' || unknownStep || s.reasonCode === 'RESULT_UNKNOWN') {
    if (state === 'TASK_RECONCILING') basis.push('state=TASK_RECONCILING');
    if (unknownStep) basis.push('存在 result_state=UNKNOWN 的命令意图');
    if (s.reasonCode === 'RESULT_UNKNOWN') basis.push('summary.reasonCode=RESULT_UNKNOWN');
    return { ...out, code: 'C5', label: '待对账 / 结果未知（只登记意图，零物理写）' };
  }
  if (['TASK_ACCEPTED', 'TASK_WAITING_DEPENDENCY', 'TASK_READY'].includes(state)) {
    return { ...out, code: 'C0', label: '等待态（未下发）', basis: [`state=${state}`] };
  }
  if (state === 'TASK_ASSIGNED') {
    basis.push('state=TASK_ASSIGNED', hasCommand ? '步骤已有 commandId' : '步骤均无 commandId');
    return { ...out, code: hasCommand ? 'C2' : 'C1', label: hasCommand ? '已下发未启动' : '已分配未下发' };
  }
  if (state === 'TASK_RUNNING') {
    basis.push('state=TASK_RUNNING');
    if (inFlight) basis.push('存在在途动作（COMMITTED/ATTEMPTED）');
    return { ...out, code: 'C3', label: '执行中（在途、未进交接）' };
  }
  if (state === 'TASK_PAUSED') {
    basis.push('state=TASK_PAUSED', 'C0/C3 分界取决于授出预约与持货，前端不可见');
    return { ...out, code: 'C0/C3', label: '暂停中（由服务端按授出预约与持货判定）', ambiguous: true };
  }
  basis.push(`state=${state}`);
  return { ...out, code: 'C5', label: '未识别阶段（按对账态保守处理）' };
}

// stageBlock 渲染「阶段判定」块（弹窗内复用，保证判定只算一次、只写一处）。
function stageBlock(d) {
  const st = stageOf(d);
  return notice('', `阶段判定：${st.code} · ${st.label}（前端推导，服务端为准）`,
    `<div class="tiny">依据：${esc(st.basis.join(' · ') || '无')}</div>
     <div class="tiny mt6">C4（货物交接中）无法由只读契约提前判定（未暴露 handoffState）；若交接仍在进行，
       服务端会返回 <span class="mono">CANCEL_IN_TRANSFER</span> / <span class="mono">PAUSE_IN_TRANSFER</span> /
       <span class="mono">REASSIGN_IN_TRANSFER</span>。取消范围固定为 <span class="mono">CURRENT_SEGMENT_END</span>：
       只截断未来，已授出/已占用不撤销。</div>`);
}

// actionRows 计算四个任务动作 + 接管创建的使能结论；why 写清「置灰原因 + 预计拒绝码」。
function actionRows(d) {
  const s = d.summary || {};
  const state = s.state || '';
  const st = stageOf(d);
  const terminal = TERMINAL_STATES.includes(state);
  const locked = LOCKED_STATES.includes(state);
  const noVehicle = !s.vehicleId;
  const cargo = cargoEvidence(d);
  const rows = [];

  let cancelWhy = '';
  if (terminal) cancelWhy = '任务已终态：取消为幂等返回，不会改变状态';
  else if (state === 'TASK_CANCELING') cancelWhy = `已在取消处理中（${s.reasonCode || 'CANCELING'}）：重复取消只会再登记一次意图，不会推进停稳证据`;
  rows.push({
    action: 'task.cancel',
    label: state === 'TASK_CANCELING' ? '取消处理中' : '取消任务',
    code: 'task.cancel',
    dual: cargo ? '载货时需双人' : '',
    enabled: !terminal && state !== 'TASK_CANCELING',
    why: cancelWhy,
    note: state === 'TASK_RECONCILING' ? 'C5：只登记取消意图（APPLYING），零物理写' : '',
    danger: true,
  });

  let pauseWhy = '';
  if (terminal) pauseWhy = '任务已终态（预计 TASK_STATE_CONFLICT）';
  else if (locked) pauseWhy = `取消处理中/对账中不可暂停（预计 TASK_STATE_CONFLICT）`;
  else if (state === 'TASK_PAUSED') pauseWhy = '任务已暂停：重复请求为幂等返回，无需再点';
  rows.push({
    action: 'task.pause',
    label: state === 'TASK_PAUSED' ? '已暂停' : '暂停',
    code: 'task.pause',
    dual: '',
    enabled: !terminal && !locked && state !== 'TASK_PAUSED',
    why: pauseWhy,
    note: st.inFlight ? '有在途动作：提交后记 PAUSE_REQUESTED，到段边界才落「已暂停」' : '无在途动作：提交即生效',
  });

  rows.push({
    action: 'task.resume',
    label: '恢复',
    code: 'task.resume',
    dual: '',
    enabled: state === 'TASK_PAUSED',
    why: state === 'TASK_PAUSED' ? '' : '只有已暂停的任务能恢复（预计 TASK_STATE_CONFLICT）',
    note: state === 'TASK_PAUSED' ? '六项校验逐项由服务端判定，不提供强制恢复' : '',
  });

  let reassignWhy = '';
  if (terminal) reassignWhy = '终态不可改派（预计 TASK_STATE_CONFLICT）';
  else if (locked) reassignWhy = '取消处理中或对账中不可改派（预计 TASK_IN_RECONCILIATION）';
  else if (noVehicle) reassignWhy = '任务当前没有绑定车辆，无可改派对象（预计 NO_VEHICLE_ASSIGNED）';
  else if (st.inFlight) reassignWhy = '存在在途动作（预计 REASSIGN_REQUIRES_BOUNDARY）：先暂停到段边界或等段末';
  rows.push({
    action: 'task.reassign',
    label: '改派',
    code: 'task.reassign',
    dual: cargo ? '载货时需双人' : '',
    enabled: !terminal && !locked && !noVehicle && !st.inFlight,
    why: reassignWhy,
    note: cargo ? '已载货腿默认禁止（REASSIGN_WITH_CARGO_FORBIDDEN）；落货后改派受站点开关控制' : '',
  });

  rows.push({
    action: 'takeover.create',
    label: '发起接管',
    code: 'takeover.create',
    dual: '强制需双人',
    enabled: !terminal,
    why: terminal ? '终态任务不可创建接管工单（预计 TASK_STATE_CONFLICT）' : '',
    note: '只登记工单，不改任务状态、不发物理动作',
  });
  return rows;
}

// actionButton 渲染动作按钮；disabled 的 title 带上置灰原因与预计拒绝码。
function actionButton(row) {
  const mark = row.dual ? `<span class="stub">${esc(row.dual)}</span>` : '';
  const title = row.enabled
    ? `${row.code}${row.note ? ` · ${row.note}` : ''}`
    : `${row.why}${row.note ? ` · ${row.note}` : ''}`;
  return `<button class="btn sm ${row.danger ? 'danger' : ''}" data-task-action="${esc(row.action)}"
    ${row.enabled ? '' : 'disabled'} title="${esc(title)}">${esc(row.label)}${mark}</button>`;
}

// riskStrip 是三段式风险条：状态徽标 → 原因码（可展开人话）→ 下一步（可点击）。
// 只在 CANCELING / PAUSED / RECONCILING / 有原因码 / 有待决控制时出现。
function riskStrip(d, taskId) {
  const s = d.summary || {};
  const state = s.state || '';
  const code = s.reasonCode || '';
  const pending = s.pendingControl || '';
  const notable = code || pending || ['TASK_CANCELING', 'TASK_PAUSED', 'TASK_RECONCILING'].includes(state);
  if (!notable) return '';
  const tone = state === 'TASK_RECONCILING' ? 'danger' : 'warn';
  const hint = code ? REASON_HINTS[code] : null;
  const steps = d.steps || [];
  const last = steps.length ? steps[steps.length - 1] : null;
  const rows = actionRows(d).filter((r) => r.enabled);
  const buttons = rows.slice(0, 3).map((r) => actionButton(r)).join('');
  return notice(tone, `${state}${code ? ` · ${code}` : ''}`,
    `<div class="small">${hint ? esc(hint[0]) : (code ? '未映射原因码：按原码处理，不做模糊翻译' : '服务端未返回原因码')}</div>
     <div class="tiny mt6">停在哪：当前步骤 <span class="mono">${esc(s.currentStepId || '—')}</span>
       ${last ? `· 最近一步 <span class="mono">${esc(last.stepId)}</span>（${esc(last.actionType || '—')} → ${esc(last.targetResourceId || '—')}，结果 ${esc(last.state || '—')}）` : ''}
       · 取消范围/停靠点：契约暂无字段（不补造）</div>
     ${pending ? `<div class="tiny mt6">待决控制 <span class="mono">${esc(pending)}</span>：${
    pending === 'PAUSE_REQUESTED' ? '暂停排队中，任务仍为执行中；到段边界（无在途动作）才落「已暂停」。本版没有「撤销暂停意图」接口，也没有边界超时告警码（对照稿提议的 PAUSE_BOUNDARY_TIMEOUT 未落地），只能等到段末或转人工接管'
      : '服务端登记了待决控制标记，按原因码与下一步处置'}</div>` : ''}
     <div class="tiny mt6">下一步：${esc(s.nextAction || (hint ? hint[1] : '按阶段判定选择可用动作'))}</div>
     ${buttons ? `<div class="row mt6" style="flex-wrap:wrap;gap:6px">${buttons}</div>` : ''}`);
}

// actionPanel 是处置区卡片：阶段判定 + 动作矩阵 + 双人确认范围 + 未收尾工单（服务端查询）。
function actionPanel(d, taskId) {
  const st = stageOf(d);
  const rows = actionRows(d);
  const btns = rows.map((r) => actionButton(r)).join('');
  const matrix = table({
    compact: true,
    columns: [
      { label: '动作', render: (r) => `<span class="strong">${esc(r.label)}</span>${r.dual ? `<div class="tiny muted-2">${esc(r.dual)}</div>` : ''}` },
      { label: '动作码', cls: 'mono tiny', render: (r) => esc(r.code) },
      { label: '判定', render: (r) => (r.enabled
        ? badge('可用', 'ok')
        : `${badge('置灰', '')}<div class="tiny muted-2">${esc(r.why)}</div>`) },
      { label: '说明', cls: 'tiny', render: (r) => `${esc(r.note || '—')}` },
      { label: '操作', cls: 'nowrap', render: (r) => actionButton(r) },
    ],
    rows,
  });
  return card({
    title: '处置区（D23/D24）',
    hint: 'POST /console/tasks/{taskId}/{cancel|pause|resume|reassign} · /console/takeovers',
    body: `${notice(st.ambiguous ? 'warn' : '', `阶段判定：${st.code} · ${st.label}`,
    `<div class="tiny">前端推导依据：${esc(st.basis.join(' · ') || '无')}；最终以服务端稳定拒绝码为准。</div>
       <div class="tiny mt6">C4（货物交接中）无法提前判定：契约未暴露 handoffState，交接中提交会被服务端拒绝
         （<span class="mono">CANCEL_IN_TRANSFER</span> / <span class="mono">PAUSE_IN_TRANSFER</span> / <span class="mono">REASSIGN_IN_TRANSFER</span>）。</div>`)}
      <div class="mt14">${matrix}</div>
      <div class="mt10">${notice('', '双人确认只限三类', '载货取消、已载货腿改派、强制接管：由第二操作者签发一次性令牌（绑定动作+目标、10 分钟、一次性），签发人必须与提交人不同。其余动作为 L1 单人实名 + 逐条审计；界面按动作码提示，级别最终由服务端现场事实判定。')}</div>
      <div class="mt10" data-takeover-block>${takeoverShell()}</div>`,
  });
}

// ---------- 第二段（现场确认）：按 taskId 查服务端工单 ----------
//
// 数据来源：PR #73 只读路由 GET /console/tasks/{taskId}/takeovers（task.read）。
// 只列未收尾工单（PENDING / ACKNOWLEDGED）：SETTLED / CANCELED 已收尾，不再给第二段入口。
// 本卡只读：查询失败只降级本卡，不影响任务概要/步骤等其它子块，也不写任何数据。
const OPEN_TAKEOVER_STATES = ['PENDING', 'ACKNOWLEDGED'];

// TAKEOVER_KIND 是工单种类的展示口径（迁移 0034 的 CHECK 约束：FORCED/ASSIST/CARGO_DROP）。
const TAKEOVER_KIND = {
  FORCED: ['强制接管', 'danger'],
  ASSIST: ['常规协助', 'info'],
  CARGO_DROP: ['载货取消开单', 'warn'],
};

// takeoverShell 先给加载态：工单查询是独立请求，不阻塞任务详情其它子块。
function takeoverShell() {
  return card({
    title: '未收尾接管工单',
    hint: 'GET /console/tasks/{taskId}/takeovers · task.read',
    body: loadingState('正在读取该任务的接管工单…'),
  });
}

// expiryState 计算令牌有效期剩余（只用于展示签发窗口）：剩余 ≤0 视为已过期。
// 注意：过期只说明「当时那张双人确认令牌」的窗口结束，工单本身不因此失效。
function expiryState(expiresAt, nowMs = Date.now()) {
  const ts = Date.parse(String(expiresAt || ''));
  if (!Number.isFinite(ts)) return { text: '—', expired: false };
  const left = ts - nowMs;
  if (left <= 0) return { text: '已过期', expired: true };
  const sec = Math.floor(left / 1000);
  const mm = String(Math.floor(sec / 60)).padStart(2, '0');
  const ss = String(sec % 60).padStart(2, '0');
  return { text: `剩 ${mm}:${ss}`, expired: false };
}

// takeoverStateCell 渲染工单状态：PENDING 待现场确认，ACKNOWLEDGED 已确认。
function takeoverStateCell(state) {
  const s = String(state || '').toUpperCase();
  const tone = s === 'PENDING' ? 'warn' : s === 'ACKNOWLEDGED' ? 'ok' : '';
  return badge(s || '—', tone);
}

// takeoverKindCell 渲染工单种类（强制形态另给 forced 标记与货物/位置快照）。
function takeoverKindCell(t) {
  const [label, tone] = TAKEOVER_KIND[t.kind] || [t.kind || '—', ''];
  const cargo = t.cargoId || t.positionNode
    ? `<div class="tiny muted-2 mono">${esc(t.cargoId || '—')} @ ${esc(t.positionNode || '—')}</div>`
    : '';
  return `${badge(label, tone)}${t.forced ? '<div class="tiny muted-2">forced=true</div>' : ''}${cargo}`;
}

// takeoverBlock 渲染未收尾工单表：签发人、有效期倒计时、确认人与确认时间均来自服务端。
function takeoverBlock(items) {
  const list = Array.isArray(items) ? items : [];
  const open = list.filter((t) => OPEN_TAKEOVER_STATES.includes(String(t.state || '').toUpperCase()));
  const closed = list.length - open.length;
  const closedNote = closed
    ? `<div class="tiny muted-2 mt6">另有 ${closed} 张已收尾工单（SETTLED / CANCELED）不在本列表；已收尾工单不再提供第二段入口。</div>`
    : '';
  const body = open.length
    ? `${table({
      compact: true,
      columns: [
        {
          label: '工单号',
          render: (t) => `<span class="mono tiny">${esc(t.takeoverId)}</span><div class="tiny muted-2">${esc(t.createdBy || '—')} 创建</div>`,
        },
        { label: '类型', render: (t) => takeoverKindCell(t) },
        { label: '状态', render: (t) => takeoverStateCell(t.state) },
        {
          label: '签发人',
          render: (t) => (t.issuedBy
            ? `<span class="mono tiny">${esc(t.issuedBy)}</span>`
            : '<span class="tiny muted-2">无令牌（常规协助）</span>'),
        },
        {
          label: '有效期（倒计时）',
          render: (t) => (t.expiresAt
            ? `<span class="mono tiny">${esc(fmtAt(t.expiresAt, true))}</span>
               <div class="tiny" data-takeover-expires="${esc(t.expiresAt)}">${esc(expiryState(t.expiresAt).text)}</div>`
            : '<span class="tiny muted-2">—</span>'),
        },
        {
          label: '确认人 / 确认时间',
          render: (t) => (t.confirmedBy || t.confirmedAt
            ? `<span class="mono tiny">${esc(t.confirmedBy || '—')}</span><div class="tiny muted-2">${esc(fmtAt(t.confirmedAt, true))}</div>`
            : '<span class="tiny muted-2">未确认</span>'),
        },
        { label: '创建时间', render: (t) => `<span class="tiny mono">${esc(fmtAt(t.createdAt, true))}</span>` },
        {
          label: '操作',
          cls: 'nowrap',
          render: (t) => (String(t.state || '').toUpperCase() === 'PENDING'
            ? `<button class="btn sm primary" data-takeover-confirm="${esc(t.takeoverId)}">现场确认</button>`
            : '<span class="tiny muted-2">已确认 · 第三段走任务恢复</span>'),
        },
      ],
      rows: open,
    })}
    ${closedNote}
    <div class="tiny muted-2 mt6">数据来自服务端只读查询（非本机记录）：刷新页面或换人进入看到同一份工单事实。有效期是创建时消耗的双人确认令牌窗口，仅供追溯，工单本身不因该时间失效。「现场确认」只登记确认人与确认时间（单人实名 + 审计），不改任务状态、不发物理动作。</div>`
    : `${emptyState('该任务没有未收尾接管工单',
      '服务端只读查询返回 0 张 PENDING / ACKNOWLEDGED 工单；若刚发起接管，点「重新查询」刷新。',
      '<button class="btn sm" data-takeover-retry>重新查询</button>')}${closedNote}`;
  return card({
    title: '未收尾接管工单',
    hint: 'GET /console/tasks/{taskId}/takeovers · task.read',
    right: `<span class="badge">${open.length} 张未收尾</span>`,
    body,
  });
}

// takeoverError 按 403/404/503 给明确文案：接管查询失败不得静默，也不能编造工单。
function takeoverError(err) {
  const status = Number(err && err.status) || 0;
  const reason = (err && err.reason) || '';
  const code = (err && err.code) || '';
  let title = '接管工单查询失败';
  let desc = '';
  if (status === 403) {
    title = '无权限查询接管工单（403）';
    desc = reason === 'SITE_ACCESS_DENIED'
      ? '令牌站点与路径站点不一致（SITE_ACCESS_DENIED）：控制台令牌必须登记为当前站点；本条查询在接入层被拒，未读取任何工单。'
      : `当前控制台令牌缺少 task.read 动作码（${reason || 'ACTION_ACCESS_DENIED'}）：请在 console_grants 补齐授权后重试；本条查询未读取、未写入任何工单。`;
  } else if (status === 404) {
    title = '任务不存在，无法查询工单（404）';
    desc = '服务端按 TASK_NOT_FOUND 判定该 taskId 不存在（可能已过保留期或输入有误），因此不返回工单列表；页面不伪造空列表，请回到任务列表重新选择。';
  } else if (status === 503 && reason === 'CONSOLE_TAKEOVER_READ_DISABLED') {
    title = '本环境未开启接管查询（503）';
    desc = '服务端未配置 RCS_CONSOLE_TAKEOVER_DSN，接管工单只读查询整体关闭（CONSOLE_TAKEOVER_READ_DISABLED）；'
      + '任务其它只读子块不受影响，接管写入口也仍按原样可用。需要运维为该 rcs-api 配置只读数据库 DSN 后再查询。';
  } else if (status === 503) {
    title = '接管查询依赖暂不可用（503）';
    desc = `${reason || code || 'DEPENDENCY_UNAVAILABLE'}：站点非生产态或核心不可达属临时故障，控制台没拿到工单事实；页面不展示推测数据，请稍后重试。`;
  } else if (!status) {
    title = '接管工单查询未发出';
    desc = (err && err.message) || '请求未能发出（缺少站点/令牌或网络不可达）。';
  } else {
    desc = `${code || 'ERROR'}：${(err && err.message) || '服务端未给出说明'}；本条查询未写任何数据。`;
  }
  return card({
    title: '未收尾接管工单',
    hint: 'GET /console/tasks/{taskId}/takeovers · task.read',
    body: `<div class="state error">
      <div class="title">${esc(title)}</div>
      <div class="desc">${esc(desc)}</div>
      <div class="desc mono tiny">HTTP ${esc(status || '—')} · reason ${esc(reason || '—')} · requestId ${esc((err && err.requestId) || '—')}</div>
      <div class="mt10"><button class="btn sm" data-takeover-retry>重试查询</button></div>
    </div>`,
  });
}

// summaryPanel 概要：任务标识 + 阻塞 + 时间；summary 必有（404 已在加载层处理）。
function summaryPanel(d, taskId) {
  const s = d.summary || {};
  const pending = s.pendingControl || '';
  const reasonCode = s.reasonCode || '';
  return `${riskStrip(d, taskId)}
  <div class="mt14">${actionPanel(d, taskId)}</div>
  <div class="grid two mt14">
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
        ['待决控制', pending
          ? `${badge(pending, 'warn')}<div class="tiny muted-2">${esc(pending === 'PAUSE_REQUESTED'
            ? '暂停排队中：任务仍为执行中，到段边界才落「已暂停」'
            : '服务端登记的待决控制标记')}</div>`
          : '<span class="muted-2">无（pendingControl 为空）</span>'],
        ['原因码 / 下一步', reasonCode
          ? `<span class="mono">${esc(reasonCode)}</span>${REASON_HINTS[reasonCode] ? ` · ${esc(REASON_HINTS[reasonCode][0])}` : ' · <span class="muted-2">未映射原因码（保留原码）</span>'}
             <div class="tiny muted-2">下一步：${esc(s.nextAction || (REASON_HINTS[reasonCode] || [])[1] || '—')}</div>`
          : '<span class="muted-2">无（reasonCode 为空 = 无需说明）</span>'],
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
  // 处置按钮要在读到任务状态/版本后才能算使能，先占位、加载完成后填充（见 mount）。
  const actions = [
    '<label class="tiny muted" style="display:inline-flex;gap:6px;align-items:center"><input type="checkbox" id="tdPayload" checked> 包含载荷</label>',
    '<span class="row" style="gap:6px;flex-wrap:wrap" data-action-slot><span class="tiny muted-2">读取任务状态后给出处置判定…</span></span>',
    '<a class="btn sm ghost" href="#/tasks">返回列表</a>',
  ].join('');
  return `
    ${pageHead(`${taskId || '（缺失 taskId）'} · 任务详情`, 'GET /console/tasks/{taskId} · D22 只读接口；处置区按 D23/D24 阶段判定启用按钮', actions)}
    ${sourceBanner('live', '任务概要/步骤/VersionSet/载荷/交接来自 D22 只读接口；接管工单来自按任务只读查询；命令证据仍走 Q11 只读接口。')}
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
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/tasks/{taskId}/takeovers', note: 'D23/D24 接管工单只读查询（task.read；未配置 RCS_CONSOLE_TAKEOVER_DSN 时 503）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/tasks/{taskId}/cancel', note: 'D23 取消（写；载货取消需双人确认令牌）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/tasks/{taskId}/pause', note: 'D23 暂停（写；执行中只接段边界，记 PAUSE_REQUESTED）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/tasks/{taskId}/resume', note: 'D23 恢复（写；六项校验，不提供强制恢复）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/tasks/{taskId}/reassign', note: 'D24 腿级改派（写；已载货腿需双人确认）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/takeovers', note: 'N04 第一段：接管工单（写；forced=true 需双人确认）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/confirm', note: 'N04 第二段：现场确认（写；单人实名）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/task-action-tokens', note: '双人确认令牌签发（写；第二操作者签发，一次性 10 分钟）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/evidence/commands', note: 'Q11 命令证据（真实只读，evidence.read；需人工点击查询）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/evidence-exports', note: 'Q11 异步导出（写；V1.1 只读版不调用）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations', note: 'Q12 申请复核（写；V1.1 只读版不调用）' },
    ], { note: '子块失败语义（契约 §2.4）：versions/steps/payload/handovers 失败时 HTTP 仍 200，页面按 blockErrors / unavailableBlocks 降级；处置写入失败按服务端稳定拒绝码展示（不翻译成模糊文案）。' })}`;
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
  const actionSlot = root.querySelector('[data-action-slot]');
  let summary = null;
  let detail = null;
  let includePayload = true;

  // setActions 在读到任务状态后填充页头处置按钮（阶段判定与处置区卡片同源）。
  const setActions = (d) => {
    if (!actionSlot) return;
    if (!d) {
      actionSlot.innerHTML = '<span class="tiny muted-2">任务状态未读到，处置入口不可用</span>';
      return;
    }
    actionSlot.innerHTML = actionRows(d).map((r) => actionButton(r)).join('');
  };

  const setPanel = (name, html) => {
    const el = root.querySelector(`[data-tab-body="${name}"]`);
    if (el) el.innerHTML = html;
  };
  const setAllLoading = () => {
    ['summary', 'steps', 'payload', 'handover'].forEach((k) => setPanel(k, loadingState('正在读取任务详情…')));
    setPanel('gate', loadingState('正在读取任务详情…'));
  };

  // ---- 第二段（现场确认）：按 taskId 查服务端工单，替代原先的本机 localStorage ----
  let takeoverById = new Map();
  let expiryTimer = null;
  const stopExpiryTicker = () => {
    if (expiryTimer) {
      clearInterval(expiryTimer);
      expiryTimer = null;
    }
  };
  // tick 每秒刷新有效期倒计时；页面被替换（root 脱离文档）或换页后自动停止，避免残留定时器。
  const startExpiryTicker = () => {
    stopExpiryTicker();
    const tick = () => {
      if (!root.isConnected) {
        stopExpiryTicker();
        return;
      }
      const nodes = root.querySelectorAll('[data-takeover-expires]');
      if (!nodes.length) {
        stopExpiryTicker();
        return;
      }
      nodes.forEach((node) => {
        const st = expiryState(node.getAttribute('data-takeover-expires'));
        if (node.textContent !== st.text) node.textContent = st.text;
        node.classList.toggle('muted-2', st.expired);
      });
    };
    tick();
    expiryTimer = setInterval(tick, 1000);
  };

  // loadTakeovers 渲染「未收尾接管工单」卡：查询只影响本卡，失败按 403/404/503 给明确文案。
  const loadTakeovers = async () => {
    const slot = root.querySelector('[data-takeover-block]');
    if (!slot) {
      stopExpiryTicker();
      return;
    }
    slot.innerHTML = takeoverShell();
    try {
      const reply = await consoleReadApi.taskTakeovers(taskId);
      // 等待期间页面可能已重绘：只写回仍然是当前的那个插槽。
      if (!slot.isConnected || root.querySelector('[data-takeover-block]') !== slot) return;
      const items = Array.isArray(reply.items) ? reply.items : [];
      takeoverById = new Map(items.map((t) => [t.takeoverId, t]));
      slot.innerHTML = takeoverBlock(items);
      startExpiryTicker();
    } catch (err) {
      if (!slot.isConnected || root.querySelector('[data-takeover-block]') !== slot) return;
      takeoverById = new Map();
      slot.innerHTML = takeoverError(err);
      const retry = slot.querySelector('[data-takeover-retry]');
      if (retry) retry.addEventListener('click', () => { loadTakeovers(); });
    }
  };

  const loadDetail = async () => {
    setAllLoading();
    try {
      const query = includePayload ? {} : { includePayload: 'false' };
      const d = await consoleReadApi.taskDetail(taskId, query);
      summary = d.summary || null;
      detail = d;
      setActions(d);
      setPanel('summary', summaryPanel(d, taskId));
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
      // 工单列表单独查询：与任务详情解耦，后者成功/失败都不影响本卡的错误文案。
      await loadTakeovers();
    } catch (err) {
      stopExpiryTicker();
      takeoverById = new Map();
      const hint = err.status === 404
        ? emptyState('任务不存在', '契约返回 TASK_NOT_FOUND：taskId 可能已过保留期或输入有误；请回到任务列表重新选择。', '<a class="btn sm" href="#/tasks">返回任务列表</a>')
        : errorState(err, '任务详情读取失败（task.read）');
      setPanel('summary', hint);
      setActions(null);
      ['steps', 'payload', 'handover', 'gate'].forEach((k) => setPanel(k, gapState('任务概要读取失败，子块未加载。')));
      bindRetry(root.querySelector('[data-tab-body="summary"]'), loadDetail);
    }
  };

  // 处置区动作：按钮在页头与卡片内各有一份，统一用事件委托（data-task-action）。
  root.addEventListener('click', (e) => {
    const actionBtn = e.target.closest('[data-task-action]');
    if (actionBtn && detail) {
      const action = actionBtn.getAttribute('data-task-action');
      openTaskAction({
        action,
        taskId,
        task: detail.summary || {},
        stageHtml: stageBlock(detail),
        dualSuspected: cargoEvidence(detail),
        onChanged: loadDetail,
      });
      return;
    }
    const confirmBtn = e.target.closest('[data-takeover-confirm]');
    if (confirmBtn) {
      const takeoverId = confirmBtn.getAttribute('data-takeover-confirm');
      openTakeoverConfirm({
        takeoverId,
        taskId,
        // 传服务端查到的工单行，确认弹窗展示签发人/有效期/货物位置（不再猜字段）。
        takeover: takeoverById.get(takeoverId) || null,
        onChanged: loadDetail,
      });
    }
  });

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
