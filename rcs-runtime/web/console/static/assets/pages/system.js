// 系统与权限：服务健康、D18 生产控制面、RBAC、审计、留存。
//
// 真实只读接口：GET /ops/status、GET /ops/audit、GET /console/production-state（D22）。
// 生产控制面六视图（生产模式/三重门禁/站点代次/隔离证据/降级授权/在途对账，生产租约单列为附加视图）
// 契约见 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §9（子块失败按 blockErrors / unavailableBlocks 降级）；
// Q12 复核申请仍属写操作，本版不提供。

import { api, consoleReadApi } from '../api.js';
import { ROLES, PERMISSIONS, can } from '../roles.js';
import { role } from '../state.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, emptyState, jsonBlock, fmtAt, strNum, intNum, boolOf, lockedValue,
} from '../ui.js';

export const meta = {
  group: '治理',
  title: '系统与权限',
  subtitle: '服务健康、D18 控制面、权限服务端映射、审计与留存。',
  perm: 'system.read',
};

const SUBS = {
  services: { label: '服务健康', perm: 'ops.read' },
  takeover: { label: '站点接管', perm: 'ops.read' },
  rbac: { label: '权限与角色', perm: 'system.read' },
  audit: { label: '审计日志', perm: 'audit.read' },
  retention: { label: '数据留存', perm: 'system.read' },
};

// permFor 返回该页签参与本地收敛的动作码；空串表示不做本地闸，只看服务端结果。
// D18 六视图（takeover）按 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §9.1 由服务端判定：持 system.read 返回 200（敏感字段
// 在 redactedFields 打码），缺 system.read 才 403 ACTION_ACCESS_DENIED。
// 本地角色预设仅用于按钮收敛，不能把调度员等角色挡在页面外（B1a F1）。
export function permFor(ctx) {
  const sub = (ctx && ctx.sub) || 'services';
  if (sub === 'takeover') return '';
  return (SUBS[sub] || SUBS.services).perm;
}

function subNav(active) {
  return Object.entries(SUBS).map(([k, v]) =>
    `<a class="btn sm ${k === active ? 'primary' : ''}" href="#/system/${k}">${esc(v.label)}</a>`).join('');
}

// ---------- 服务健康 ----------
function servicesBody() {
  return `<div data-health-slot>${loadingState('正在读取 /ops/status…')}</div>
    <div class="mt14">${card({
      title: '按实例探针聚合',
      hint: '无接口',
      body: emptyState('实例级健康不可读',
        '服务健康明细（按实例的探针/版本/重启次数）无查询出口（§7.1 第 15 条）；本页只展示依赖可达性与核心业务健康投影。'),
    })}</div>`;
}

function renderHealth(status) {
  const deps = status.dependencies || [];
  const health = status.health || {};
  return `${sourceBanner('live', '依赖探测与业务健康来自 GET /ops/status。')}
    <div class="mt14">${card({
      title: '依赖链路',
      body: table({
        compact: true,
        columns: [
          { label: '依赖', key: 'name', render: (d) => `<span class="mono">${esc(d.name)}</span>` },
          { label: '可达', render: (d) => (d.reachable ? badge('可达', 'ok') : badge('不可达', 'danger')) },
          { label: '往返时延', cls: 'num', render: (d) => `${esc(d.latencyMs ?? '—')} ms` },
        ],
        rows: deps,
        empty: '未返回依赖列表',
        emptyDesc: 'rcs-api 未配置 rcs-map / rcs-periph 时可能只探测 core。',
      }),
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '业务健康投影（GetBusinessHealth）',
      body: kv([
        ['activeTasks', esc(health.activeTasks ?? '—')],
        ['waitingTasks', esc(health.waitingTasks ?? '—')],
        ['runningTasks', esc(health.runningTasks ?? '—')],
        ['failedTasks', esc(health.failedTasks ?? '—')],
        ['frozenResources', esc(health.frozenResources ?? '—')],
        ['outboxPending', esc(health.outboxPending ?? '—')],
        ['activationId / state', `<span class="mono">${esc(health.activationId || '—')}</span> · ${esc(health.activationState || '—')}`],
      ]),
    })}</div>`;
}

// ---------- 站点接管：D22 生产控制面只读视图 ----------
// 卡片 id（PV_IDS）是截图与 e2e 的稳定锚点：页面改文案不影响定位，
// 也可用 #/system/takeover?view=gates 直接聚焦某张视图（G-02）。
const PV_IDS = {
  mode: 'pv-mode', gates: 'pv-gates', epoch: 'pv-epoch', isolationEvidence: 'pv-isolation',
  degradedGrant: 'pv-grant', reconciliation: 'pv-reconciliation', lease: 'pv-lease',
};

const PROD_BLOCKS = {
  mode: '生产模式', epoch: '站点代次', epochDetail: '代次明细', gates: '三重门禁', lease: '租约',
  degradedGrant: '降级授权', isolationEvidence: '隔离证据', reconciliation: '在途对账',
};

// 三态口径（rcs-runtime/doc/22-1D22运营态势只读接口契约.md §9.1）：
//   灰锁 = 字段/子块在 redactedFields/redactedBlocks（无 system.read.sensitive，HTTP 200）；
//   黄   = 子块读失败（blockErrors/unavailableBlocks，可重试，其余子块照常）；
//   红   = 整页不可用（401/403/404/500/503，页面级错误）。
const LOCK_TIP = '无权限读取：服务端按 redactedFields 打码（需要动作码 system.read.sensitive），不是空数据';

function isRedacted(d, path) {
  return (d.redactedFields || []).includes(path);
}

function isBlockRedacted(d, block) {
  return (d.redactedBlocks || []).includes(block);
}

// val 按响应字段路径渲染值：命中打码登记显示灰锁，否则渲染调用方给的 HTML。
function val(d, path, html) {
  return isRedacted(d, path) ? lockedValue(path, LOCK_TIP) : html;
}

// redactedBadge 汇总卡片内被打码的字段数（title 逐项列明稳定路径），无打码不显示。
function redactedBadge(d, paths) {
  const hit = paths.filter((p) => isRedacted(d, p));
  if (!hit.length) return '';
  return badge(`已打码 ${hit.length}`, 'lock', `redactedFields：${hit.join('、')}（需要 system.read.sensitive）`);
}

// redactedFootnote 在卡片底部列出本卡被打码的字段路径，便于截图与审计逐项核对。
function redactedFootnote(d, paths) {
  const hit = paths.filter((p) => isRedacted(d, p));
  if (!hit.length) return '';
  return `<div class="tiny muted-2 mt6">打码字段（<span class="mono">redactedFields</span>，需 <span class="mono">system.read.sensitive</span>）：<span class="mono">${hit.map(esc).join('、')}</span></div>`;
}

// prodBlockFailed 判断子块是否读失败：blockErrors 与 unavailableBlocks 任一命中即算失败。
function prodBlockFailed(d, block) {
  return (d.blockErrors || []).some((e) => e.block === block)
    || (d.unavailableBlocks || []).includes(block);
}

// prodBlockNotice 子块降级提示（rcs-runtime/doc/22-1D22运营态势只读接口契约.md §9：单块失败不影响其余视图）。
function prodBlockNotice(block, d) {
  const err = (d.blockErrors || []).find((e) => e.block === block);
  const missing = (d.unavailableBlocks || []).includes(block);
  if (!err && !missing) return '';
  const detail = err
    ? `${err.code || 'BLOCK_UNAVAILABLE'}：${err.message || '子块读取失败'}`
    : '本次未取到该子块（unavailableBlocks）';
  return notice('warn', `${PROD_BLOCKS[block] || block}暂不可用（可重试）`,
    `${detail}；其余子块正常展示，不整页报错，也不计入打码字段。`);
}

function modeCard(d) {
  // 子块读失败必须先判：mode 读失败时 mode 整体缺省，若直接落到 exists=false 分支，
  // 会把「读失败」显示成「无生产状态行」，误导为 mode.exists=false（G-03）。
  const degraded = prodBlockNotice('mode', d);
  if (degraded) {
    return card({
      id: PV_IDS.mode,
      title: '生产模式',
      hint: 'mode 读取失败',
      body: `${degraded}<div class="tiny muted-2 mt6">读失败不等于 <span class="mono">mode.exists=false</span>：本次未取到生产状态行，不能据此判断站点是否启用生产或是否可写。</div>`,
    });
  }
  const m = d.mode;
  if (!m || !m.exists) {
    return card({
      id: PV_IDS.mode,
      title: '生产模式',
      hint: 'mode.exists=false',
      body: emptyState('无生产状态行', 'mode.exists=false：未启用生产状态或部署未接入；不能据此推断可写。'),
    });
  }
  const tone = m.mode === 'ACTIVE_SYNC' ? 'ok' : m.mode === 'WRITE_PAUSED' ? 'warn' : 'info';
  return card({
    id: PV_IDS.mode,
    title: '生产模式',
    hint: 'ProductionModeView',
    right: `${redactedBadge(d, ['mode.updatedBy'])}${badge(m.mode || '—', tone)}`,
    body: `${kv([
      ['mode / protectionLevel', `${esc(m.mode || '—')} / ${esc(m.protectionLevel || '—')}`],
      ['reconcilePhase', esc(m.reconcilePhase || '—（非 RECONCILING）')],
      ['siteEpoch', `<span class="mono">${esc(strNum(m.siteEpoch))}</span>`],
      ['degradedGrantId', `<span class="mono">${esc(m.degradedGrantId || '—')}</span>`],
      ['leaseTokenPresent', boolOf(m.leaseTokenPresent) ? '是（不返回令牌原文）' : '否'],
      ['reason', esc(m.reason || '—')],
      ['updatedBy / updatedAt', `${val(d, 'mode.updatedBy', esc(m.updatedBy || '—'))} / ${esc(fmtAt(m.updatedAt, true))}`],
    ])}${redactedFootnote(d, ['mode.updatedBy'])}`,
  });
}

// gateMissingHtml 渲染 gates 子块降级时「字段未下发」的占位：
// rcs-runtime/doc/22-1D22运营态势只读接口契约.md 把 gates 列入 blockErrors[].block / unavailableBlocks[]，此时门禁表仍按
// 已下发内容渲染，缺失字段用本占位标注，既不读成空值（—），也不读成打码灰锁（无权限）。
function gateMissingHtml() {
  return '<span class="locked" title="gates 子块降级（blockErrors / unavailableBlocks 含 gates），该字段本次未下发，不是空值，也不是无权限">未下发</span>';
}

// gateActorCell 渲染操作者与工单：两个字段逐一按 redactedFields 打码，不再整格吞掉（G-05）。
// missing 为 true 表示 gates 子块降级、该字段本次未下发。
function gateActorCell(d, g, missing) {
  const actor = val(d, 'gates[].actor', g.actor ? esc(g.actor) : (missing ? gateMissingHtml() : esc('—')));
  const ticket = val(d, 'gates[].ticket', g.ticket ? esc(g.ticket) : (missing ? gateMissingHtml() : esc('—')));
  return `${actor}<div class="muted-2 mono tiny">${ticket}</div>`;
}

// gateApprovalCell 给审批人/范围/bootId 留固定展示位（G-05）：运维看到原值，
// 调度员逐项落到灰锁；gates 子块降级时未下发的字段落到「未下发」占位。
function gateApprovalCell(d, g, missing) {
  const approvers = (g.approvers || []).map((v) => esc(v)).join('、');
  return `<div class="tiny">审批人 ${val(d, 'gates[].approvers', approvers || (missing ? gateMissingHtml() : esc('—')))}</div>
    <div class="tiny">范围 ${val(d, 'gates[].scope', g.scope ? esc(g.scope) : (missing ? gateMissingHtml() : esc('—')))}</div>
    <div class="tiny mono">bootId ${val(d, 'gates[].bootId', g.bootId ? esc(g.bootId) : (missing ? gateMissingHtml() : esc('—')))}</div>`;
}

// FILE_GATES 是契约固定的两条文件门禁及其顺序：write 是派生态，不是第三个门禁文件。
const FILE_GATES = ['ingress', 'dispatch'];

// orderedGates 按 ingress → dispatch 固定顺序展示；未知门禁名保持服务端顺序排在后面。
function orderedGates(d) {
  const rank = (g) => {
    const i = FILE_GATES.indexOf(g.gate);
    return i < 0 ? FILE_GATES.length : i;
  };
  return [...(d.gates || [])].sort((a, b) => rank(a) - rank(b));
}

// scopeActions 读取降级授权 scopeJson 的 allowedActions：
// 返回数组表示可见且已解析；null 表示对该角色不可见或不可解析（不能据此判可写）。
function scopeActions(d) {
  if (isRedacted(d, 'degradedGrant.scopeJson')) return null;
  const g = d.degradedGrant || {};
  if (!boolOf(g.found) || !g.scopeJson) return null;
  const parsed = safeJSON(g.scopeJson);
  if (!parsed || typeof parsed !== 'object') return null;
  return Array.isArray(parsed.allowedActions) ? parsed.allowedActions.map(String) : [];
}

// gateReadErr 判断单条门禁是否读失败：gates[].error 非空即视为该条读取失败。
// 契约 §9.1/§9.2 要求任一门禁 error 非空时 write 判 UNKNOWN（fail-closed），
// 不能只看 blockErrors：逐项 error 不一定同时登记整块失败。
function gateReadErr(g) {
  return !!g && String(g.error || '').trim() !== '';
}

// writeState 派生写入态（rcs-runtime/doc/22-1D22运营态势只读接口契约.md §9.2 / D18 处置方案）：
//   停写以 dispatch 失效为准——OPEN 必须 ingress 与 dispatch 同时批准，不再「只看 ingress」。
//   UNKNOWN：mode/lease/degradedGrant 读失败，或门禁读失败（blockErrors 含 gates，
//            或任一条 gates[].error 非空）；或降级态下 scopeJson 对当前角色不可见。
//   OPEN：mode.exists 且 mode ∈ {ACTIVE_SYNC, ACTIVE_DEGRADED}、租约 found+active、
//         ingress.approved=true 且 dispatch.approved=true；
//         降级态另需 degradedGrant.validNow=true 且 allowedActions 含 ingress.accept。
//   CLOSED：其余可读情况。
// 注：unavailableBlocks 含 gates 不算整块降级（后端确认该块完整下发，逐项错误见 gates[].error）。
function writeState(d) {
  const mode = d.mode || {};
  const lease = d.lease || {};
  const grant = d.degradedGrant || {};
  const modeName = String(mode.mode || '');
  const degraded = modeName === 'ACTIVE_DEGRADED';
  const ingress = (d.gates || []).find((g) => g.gate === 'ingress') || null;
  const dispatchGate = (d.gates || []).find((g) => g.gate === 'dispatch') || null;
  // 门禁读失败有两种来源：整块 blockErrors 含 gates，或该条 gates[].error 非空；
  // 任一成立即让写入态 fail-closed 为 UNKNOWN。仅出现在 unavailableBlocks 时按完整下发处理。
  const gatesBlockErr = (d.blockErrors || []).some((e) => e.block === 'gates');
  const ingressErr = gatesBlockErr || gateReadErr(ingress);
  const dispatchErr = gatesBlockErr || gateReadErr(dispatchGate);
  const gatesErr = ingressErr || dispatchErr;
  const failed = ['mode', 'lease', 'degradedGrant'].filter((b) => prodBlockFailed(d, b));
  const actions = scopeActions(d);
  const scopeHidden = isRedacted(d, 'degradedGrant.scopeJson');

  const modeOK = boolOf(mode.exists) && (modeName === 'ACTIVE_SYNC' || degraded);
  const leaseOK = boolOf(lease.found) && boolOf(lease.active);
  const ingressOK = boolOf(ingress && ingress.approved);
  const dispatchOK = boolOf(dispatchGate && dispatchGate.approved);
  const grantOK = boolOf(grant.validNow);
  const scopeOK = !!actions && actions.includes('ingress.accept');

  // 读失败的块在判定依据里显示「读取失败」，不复用 exists=false / 未发现 等空态措辞。
  const modeVal = prodBlockFailed(d, 'mode') ? '读取失败'
    : (boolOf(mode.exists) ? (modeName || '—') : 'mode.exists=false');
  const leaseVal = prodBlockFailed(d, 'lease') ? '读取失败'
    : (boolOf(lease.found) ? (boolOf(lease.active) ? '持有中' : '未激活') : '未发现');
  const ingressVal = ingressErr
    ? (ingress ? `${boolOf(ingress.approved) ? '已放行' : '未放行'}（读取失败，不计入判定）` : '读取失败')
    : (ingress ? (boolOf(ingress.approved) ? '已放行' : '未放行') : '未返回');
  const dispatchVal = dispatchErr
    ? (dispatchGate ? `${boolOf(dispatchGate.approved) ? '已批准' : '未批准'}（读取失败，不计入判定）` : '读取失败')
    : (dispatchGate ? (boolOf(dispatchGate.approved) ? '已批准' : '未批准') : '未返回');
  const grantVal = prodBlockFailed(d, 'degradedGrant') ? '读取失败'
    : (boolOf(grant.found) ? (grantOK ? '当前有效' : (grant.invalidReason || '不可用')) : '未发现');

  const items = [
    { k: '生产模式', v: modeVal, ok: modeOK },
    { k: '生产租约', v: leaseVal, ok: leaseOK },
    { k: 'ingress 门禁', v: ingressVal, ok: ingressOK && !ingressErr },
    { k: 'dispatch 门禁', v: dispatchVal, ok: dispatchOK && !dispatchErr },
  ];
  if (degraded) {
    items.push({ k: '降级授权', v: grantVal, ok: grantOK });
    items.push({
      k: '写入范围',
      v: scopeHidden ? '无权限' : (actions ? (scopeOK ? '含 ingress.accept' : `不含 ingress.accept（${actions.join('、') || '空'}）`) : 'scopeJson 不可解析'),
      ok: scopeOK,
    });
  }

  if (gatesErr || failed.length) {
    const reason = [...(gatesErr ? ['三重门禁'] : []), ...failed.map((b) => PROD_BLOCKS[b] || b)].join('、');
    return { state: 'UNKNOWN', tone: 'warn', items, reason: `${reason}读取失败` };
  }
  if (degraded && scopeHidden) {
    // 打码时不给 OPEN/CLOSED：写入范围对当前角色不可见，结论无法成立。
    return { state: 'UNKNOWN', tone: 'lock', items, reason: '降级授权生效、写入范围待运维确认' };
  }
  if (modeOK && leaseOK && ingressOK && dispatchOK && (!degraded || (grantOK && scopeOK))) {
    return { state: 'OPEN', tone: 'ok', items, reason: '模式/租约/两条门禁同时成立' };
  }
  return { state: 'CLOSED', tone: '', items, reason: '存在未满足的写入条件（停写以 dispatch 失效为准）' };
}

const WRITE_LABEL = { OPEN: '写入放行（OPEN）', CLOSED: '写入受限（CLOSED）', UNKNOWN: '写入态未知（UNKNOWN）' };

// writeStateBlock 渲染派生写入态：状态徽标 + 判定依据逐项打勾，便于截图逐条核对。
function writeStateBlock(d) {
  const w = writeState(d);
  const detail = w.items.map((it) => `<span class="badge ${it.ok ? 'ok' : 'warn'}">${it.ok ? '✓' : '✗'}</span>`
    + `<span class="mono">${esc(it.k)}</span> ${esc(it.v)}`).join(' · ');
  return `<div class="row" style="gap:8px;flex-wrap:wrap;align-items:center">
      <span class="tiny muted-2">派生写入态 write</span>
      ${badge(WRITE_LABEL[w.state], w.tone, `判定依据：${w.reason}；需 ingress 与 dispatch 同时批准，停写以 dispatch 失效为准`)}
      <span class="tiny muted-2">${esc(w.reason)}</span>
    </div>
    <div class="tiny mt6" style="line-height:1.9">${detail}</div>`;
}

function gatesCard(d) {
  const gatePaths = ['gates[].actor', 'gates[].ticket', 'gates[].approvers', 'gates[].scope', 'gates[].bootId'];
  // 契约 rcs-runtime/doc/22-1D22运营态势只读接口契约.md：gates 可能出现在 blockErrors[].block 与 unavailableBlocks[]。
  //   - blockErrors 含 gates：确实读失败 → 降级提示 + 派生写入态 UNKNOWN，表格仍渲染已下发条目。
  //   - 仅 unavailableBlocks 含 gates：后端确认该块完整下发、只是逐项带 error →
  //     不做整块降级（不弹降级提示、不强制 UNKNOWN），门禁行照常渲染，逐项错误见 error 列。
  const gatesErr = (d.blockErrors || []).some((e) => e.block === 'gates');
  const gatesListed = gatesErr || (d.unavailableBlocks || []).includes('gates');
  const rows = orderedGates(d);
  const write = writeStateBlock(d);
  const degraded = gatesErr
    ? `${prodBlockNotice('gates', d)}<div class="tiny muted-2 mt6">门禁表按本次已下发的 <b>${rows.length}</b> 条照常渲染，缺失字段显示「未下发」占位（不是空值，也不是无权限）；派生写入态因门禁子块读失败<strong>一律为 UNKNOWN</strong>。</div>`
    : (gatesListed
      ? '<div class="tiny muted-2 mt6">服务端把 <span class="mono">gates</span> 列入 <span class="mono">unavailableBlocks</span>，但该块已完整下发：门禁行照常展示、逐项错误见 <span class="mono">error</span> 列，不按整块降级处理。</div>'
      : '');
  const note = `<div class="tiny muted-2 mt6">本卡是<strong>两条文件门禁</strong>（<span class="mono">ingress</span>、<span class="mono">dispatch</span>）加<strong>一个派生写入态</strong>，不是三个门禁文件。
    派生 <span class="mono">write</span> 要求 <span class="mono">ingress</span> 与 <span class="mono">dispatch</span> <strong>同时批准</strong>：D18 处置方案规定<strong>停写以 dispatch 失效为准</strong>，任一未批准即不判 OPEN。
    降级态（<span class="mono">ACTIVE_DEGRADED</span>）还需降级授权当前有效且 <span class="mono">scopeJson.allowedActions</span> 含 <span class="mono">ingress.accept</span>。</div>`;

  // 既无门禁也无降级（HA 未启用）：保留空态，不渲染空表。
  if (!gatesListed && !boolOf(d.haEnabled) && !rows.length) {
    return card({
      id: PV_IDS.gates,
      cls: 'span-2',
      title: '三重门禁',
      hint: 'haEnabled=false',
      body: `${emptyState('HA 未启用，门禁文件为空', 'haEnabled=false 时契约不返回门禁文件；两条文件门禁缺失不等于写入放行，派生写入态按下表条件判定。')}
        <div class="mt10">${write}</div>`,
    });
  }
  return card({
    id: PV_IDS.gates,
    cls: 'span-2',
    title: '三重门禁',
    hint: gatesErr ? '门禁子块读失败（可重试）' : 'ingress / dispatch（write 由租约+代次+门禁派生）',
    right: redactedBadge(d, gatePaths),
    body: `${degraded}<div class="mb10">${write}</div>${table({
      compact: true,
      columns: [
        { label: 'gate', cls: 'mono', render: (g) => esc(g.gate || '—') },
        // siteId 按 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §9.1 对调度员同样可见，单独成列便于与门禁文件逐项比对（G-04）。
        { label: 'siteId', cls: 'mono tiny', render: (g) => (g.siteId ? esc(g.siteId) : (gatesListed ? gateMissingHtml() : '—')) },
        { label: 'approved', render: (g) => (boolOf(g.approved) ? badge('已放行', 'ok') : badge('未放行', 'danger')) },
        { label: 'epoch', cls: 'num mono', render: (g) => (g.epoch === undefined ? '—' : esc(g.epoch)) },
        { label: 'actor / ticket', cls: 'tiny', render: (g) => gateActorCell(d, g, gatesListed) },
        { label: '审批人 / 范围 / bootId', cls: 'tiny', render: (g) => gateApprovalCell(d, g, gatesListed) },
        { label: 'approvedAt / expiresAt', cls: 'tiny mono', render: (g) => `${esc(fmtAt(g.approvedAt, true))}<div class="muted-2">${esc(fmtAt(g.expiresAt, true))}</div>` },
        // gates[].error 与门禁块读失败同源时不再重复一遍错误文本，只指向同一条降级提示。
        { label: 'reason / error', cls: 'tiny', render: (g) => `${esc(g.reason || '—')}${g.error
          ? (gatesErr
            ? '<div class="tiny muted-2">门禁自身错误：见上方降级提示（同一原因，不重复展开）</div>'
            : `<div style="color:var(--danger)">${esc(g.error)}</div>`)
          : ''}` },
      ],
      rows,
      empty: gatesListed ? '本次未下发门禁条目' : '门禁列表为空',
      emptyDesc: gatesListed
        ? '门禁子块本次未下发条目；空表不代表已放行。'
        : 'HA 启用时两条文件门禁应逐项返回；空列表表示服务端未返回，不代表已放行。',
    })}${redactedFootnote(d, gatePaths)}${note}`,
  });
}

function epochCard(d) {
  const degraded = prodBlockNotice('epoch', d);
  if (degraded) return card({ id: PV_IDS.epoch, title: '站点代次', hint: 'epoch', body: degraded });
  const e = d.epoch || {};
  if (!boolOf(e.hasEpoch)) {
    return card({
      id: PV_IDS.epoch,
      title: '站点代次',
      hint: 'hasEpoch=false',
      body: emptyState('无代次记录', '核心未产生站点代次（hasEpoch=false）；写动作需携带代次，由核心校验。'),
    });
  }
  // epochDetail（晋升人/时间/原因）失败时基础代次仍返回，只在卡片内降级。
  const detailNote = prodBlockNotice('epochDetail', d);
  return card({
    id: PV_IDS.epoch,
    title: '站点代次',
    hint: 'EpochView',
    right: `${redactedBadge(d, ['epoch.timelineId', 'epoch.promotedBy', 'epoch.reason'])}${badge(e.enforcement || '—', e.enforcement === 'enforce' ? 'ok' : 'warn')}`,
    body: `${detailNote}${kv([
      ['epoch / timelineId', `<span class="mono">${esc(strNum(e.epoch))} / ${val(d, 'epoch.timelineId', esc(strNum(e.timelineId)))}</span>`],
      ['enforcement', esc(e.enforcement || '—')],
      ['promotedAt', `<span class="mono tiny">${esc(fmtAt(e.promotedAt, true))}</span>`],
      ['promotedBy', val(d, 'epoch.promotedBy', esc(e.promotedBy || '—'))],
      ['reason', val(d, 'epoch.reason', esc(e.reason || '—'))],
    ])}${redactedFootnote(d, ['epoch.timelineId', 'epoch.promotedBy', 'epoch.reason'])}`,
  });
}

function leaseCard(d) {
  const degraded = prodBlockNotice('lease', d);
  if (degraded) return card({ id: PV_IDS.lease, title: '生产租约', hint: 'lease', body: degraded });
  const l = d.lease || {};
  if (!boolOf(l.found)) {
    return card({ id: PV_IDS.lease, title: '生产租约', hint: 'lease.found=false', body: emptyState('未发现租约', '本实例未读到生产租约（found=false）；待激活实例属常态。') });
  }
  return card({
    id: PV_IDS.lease,
    title: '生产租约',
    hint: 'LeaseView（不返回令牌原文）',
    right: `${redactedBadge(d, ['lease.holderNode', 'lease.holderInstance', 'lease.grantId'])}${boolOf(l.active) ? badge('持有中', 'ok') : badge('未激活', 'warn')}`,
    body: `${kv([
      ['holderNode / instance', `${val(d, 'lease.holderNode', `<span class="mono">${esc(l.holderNode || '—')}</span>`)} / ${val(d, 'lease.holderInstance', `<span class="mono">${esc(l.holderInstance || '—')}</span>`)}`],
      ['mode / protectionTier', `${esc(l.mode || '—')} / ${esc(l.protectionTier || '—')}`],
      ['epoch / grantId', `<span class="mono">${esc(strNum(l.epoch))}</span> / ${val(d, 'lease.grantId', `<span class="mono">${esc(l.grantId || '—')}</span>`)}`],
      ['heartbeatAt / expiresAt', `<span class="mono tiny">${esc(fmtAt(l.heartbeatAt, true))} / ${esc(fmtAt(l.expiresAt, true))}</span>`],
    ])}${redactedFootnote(d, ['lease.holderNode', 'lease.holderInstance', 'lease.grantId'])}`,
  });
}

function grantCard(d) {
  const degraded = prodBlockNotice('degradedGrant', d);
  if (degraded) return card({ id: PV_IDS.degradedGrant, title: '降级授权', hint: 'degradedGrant', body: degraded });
  const g = d.degradedGrant || {};
  if (!boolOf(g.found)) {
    return card({ id: PV_IDS.degradedGrant, title: '降级授权', hint: 'found=false', body: emptyState('无降级授权', '当前没有降级授权记录（found=false）。') });
  }
  const scopeHtml = isRedacted(d, 'degradedGrant.scopeJson')
    ? `${lockedValue('degradedGrant.scopeJson', LOCK_TIP)}<div class="tiny muted-2 mt6">授权范围被服务端打码（不是「未配置」）；需要动作码 system.read.sensitive。</div>`
    : g.scopeJson
      ? jsonBlock(safeJSON(g.scopeJson), { label: '授权范围（scopeJson，不含凭据）' })
      : '<div class="tiny muted-2">scopeJson 为空。</div>';
  return card({
    id: PV_IDS.degradedGrant,
    title: '降级授权',
    hint: 'DegradedGrantView',
    right: `${redactedBadge(d, ['degradedGrant.scopeJson', 'degradedGrant.approvedBy', 'degradedGrant.ticket'])}${boolOf(g.validNow) ? badge('当前有效', 'ok') : badge('不可用', 'warn')}`,
    body: `${kv([
      ['grantId / state', `<span class="mono">${esc(g.grantId || '—')}</span> / ${esc(g.state || '—')}`],
      ['protectionLevel', esc(g.protectionLevel || '—')],
      ['requestedBy / approvedBy', `${esc(g.requestedBy || '—')} / ${val(d, 'degradedGrant.approvedBy', (g.approvedBy || []).map((v) => esc(v)).join('、') || '—')}`],
      ['ticket', val(d, 'degradedGrant.ticket', `<span class="mono tiny">${esc(g.ticket || '—')}</span>`)],
      ['grantedAt / expiresAt', `<span class="mono tiny">${esc(fmtAt(g.grantedAt, true))} / ${esc(fmtAt(g.expiresAt, true))}</span>`],
      ['revokedAt', `<span class="mono tiny">${esc(fmtAt(g.revokedAt, true))}</span>`],
      ['invalidReason', esc(g.invalidReason || '—')],
    ])}
    <div class="mt10">${scopeHtml}</div>${redactedFootnote(d, ['degradedGrant.scopeJson', 'degradedGrant.approvedBy', 'degradedGrant.ticket'])}`,
  });
}

function isolationCard(d) {
  // 整块打码必须先判：redactedBlocks 表示「无权限」（服务端整块不下发），
  // 与 present=false 的「未提供隔离证据」语义完全不同，混用会误导为未隔离。
  if (isBlockRedacted(d, 'isolationEvidence')) {
    return card({
      id: PV_IDS.isolationEvidence,
      title: '隔离证据',
      hint: 'redactedBlocks: isolationEvidence',
      right: badge('无权限', 'lock'),
      body: `${notice('', '无权限查看隔离证据',
        '服务端按 <span class="mono">redactedBlocks</span> 整块隐藏该视图（契约 §9.1），与 <span class="mono">present=false</span> 的「无证据」语义不同：'
        + '该块未下发，不能据此判断隔离是否完成。查看需要动作码 <span class="mono">system.read.sensitive</span>。')}
        <div class="tiny muted-2 mt6">若需核对隔离结论，请用具备敏感授权的运维主体重新读取本页。</div>`,
    });
  }
  const degraded = prodBlockNotice('isolationEvidence', d);
  if (degraded) return card({ id: PV_IDS.isolationEvidence, title: '隔离证据', hint: 'isolationEvidence', body: degraded });
  const e = d.isolationEvidence || {};
  // present=false 且 error 非空是「读取失败」（目录未配置/文件读不出），
  // 必须与「未提供证据」分开显示，否则会把读失败吞成「没有隔离证据」（G-06）。
  if (!boolOf(e.present) && e.error) {
    return card({
      id: PV_IDS.isolationEvidence,
      title: '隔离证据',
      hint: '读取失败',
      right: badge('读取失败', 'danger'),
      body: `${notice('danger', '隔离证据读取失败（不是「未提供证据」）',
        `服务端返回 <span class="mono">present=false</span> 并带 <span class="mono">error</span>：${esc(e.error)}。`
        + '该状态表示证据文件读取失败或门禁目录未配置，<strong>不能</strong>据此认为隔离未完成，也不能当作「无证据」。')}
      ${kv([
        ['path', `<span class="mono tiny">${esc(e.path || '—')}</span>`],
        ['readAt', `<span class="mono tiny">${esc(fmtAt(e.readAt, true))}</span>`],
        ['error', `<span style="color:var(--danger)">${esc(e.error)}</span>`],
      ])}`,
    });
  }
  if (!boolOf(e.present)) {
    return card({
      id: PV_IDS.isolationEvidence,
      title: '隔离证据',
      hint: 'present=false',
      body: emptyState('未提供隔离证据', '核心未返回隔离证据文件（present=false，且无读取错误）；不能据此认为隔离已完成。'),
    });
  }
  return card({
    id: PV_IDS.isolationEvidence,
    title: '隔离证据',
    hint: 'IsolationEvidenceView',
    right: e.error ? badge('读取异常', 'danger') : badge('已读取', 'ok'),
    body: `${kv([
      ['path', `<span class="mono tiny">${esc(e.path || '—')}</span>`],
      ['readAt', `<span class="mono tiny">${esc(fmtAt(e.readAt, true))}</span>`],
      ['error', esc(e.error || '—')],
    ])}
    <div class="mt10">${e.contentJson ? jsonBlock(safeJSON(e.contentJson), { label: '证据内容（contentJson）' }) : '<div class="tiny muted-2">contentJson 为空。</div>'}</div>`,
  });
}

function reconcileCard(d) {
  const degraded = prodBlockNotice('reconciliation', d);
  if (degraded) return card({ id: PV_IDS.reconciliation, title: '在途对账', hint: 'reconciliation', body: degraded });
  const r = d.reconciliation || {};
  const has = Object.keys(r).length > 0;
  if (!has) {
    return card({ id: PV_IDS.reconciliation, title: '在途对账', hint: '未返回', body: emptyState('无在途对账视图', '核心未返回 reconciliation 子块；不代表在途对账通过。') });
  }
  return card({
    id: PV_IDS.reconciliation,
    title: '在途对账',
    hint: 'ReconciliationView',
    body: `${kv([
      ['activeTasks', esc(intNum(r.activeTasks))],
      ['unknownCommandResults', esc(intNum(r.unknownCommandResults))],
      ['unknownOccupancy', esc(intNum(r.unknownOccupancy))],
      ['inFlightHandoffs', esc(intNum(r.inFlightHandoffs))],
      ['outboxPending / outboxReview', `${esc(intNum(r.outboxPending))} / ${esc(intNum(r.outboxReview))}`],
      ['frozenResources', esc(intNum(r.frozenResources))],
      ['frozenIntents', esc(intNum(r.frozenIntents))],
      ['checkedAt', `<span class="mono tiny">${esc(fmtAt(r.checkedAt, true))}</span>`],
    ])}
    <div class="tiny muted-2 mt6">frozenIntents 口径：许可失败预算用尽、<span class="mono">result_state=frozen</span> 的命令意图数。
      冻结是受控对账态而非任务终态：任务保持 <span class="mono">RUNNING</span>，由工作者在复核时点解冻重派；该计数只说明「存在长期冻结」，不代表调度已停。</div>`,
  });
}

// safeJSON 解析服务端透传 JSON 字符串；损坏时原样展示，不吞错。
function safeJSON(text) {
  try { return JSON.parse(text); } catch { return text; }
}

// prodReadMeta 显示本次读取的本地时点与 requestId（G-07）：取证时截图与库内快照、
// 访问日志靠同一 requestId 对齐，才能证明「页面值与库内状态同一刻」。
function prodReadMeta(meta = {}) {
  const at = meta.receivedAt ? fmtAt(meta.receivedAt, true) : '—';
  const rid = meta.requestId || '';
  return `<div class="row tiny muted-2" id="pv-read-meta" style="gap:14px;flex-wrap:wrap;padding:2px 2px 0">
    <span>读取时间（本地）：<span class="mono">${esc(at)}</span></span>
    <span>requestId：<span class="mono">${rid ? esc(rid) : '—（响应未带 X-Request-Id）'}</span></span>
  </div>`;
}

// renderProduction 组装六视图（生产租约单列为附加视图）；子块失败逐块降级。
function renderProduction(d, meta = {}) {
  // 同一子块可能同时出现在 blockErrors 与 unavailableBlocks：按子块名去重后只提示一次。
  // gates 只出现在 unavailableBlocks 时不算降级（后端确认该块完整下发、逐项带 error），
  // 因此不进页面级「异常子块」汇总；真读失败（blockErrors）仍照常列出。
  const gateBlockErr = (d.blockErrors || []).some((e) => e.block === 'gates');
  const badBlocks = [...new Set([
    ...(d.blockErrors || []).map((e) => e.block),
    ...(d.unavailableBlocks || []).filter((b) => b !== 'gates' || gateBlockErr),
  ])];
  const blocks = badBlocks.map((b) => {
    const err = (d.blockErrors || []).find((e) => e.block === b);
    return `${PROD_BLOCKS[b] || b}(${err ? err.code || 'BLOCK_UNAVAILABLE' : '未取到'})`;
  });
  const redFields = d.redactedFields || [];
  const redBlocks = d.redactedBlocks || [];
  // 打码摘要：把「无权限」与「读失败」「未提供」在页面顶部就区分开。
  const redSummary = (redFields.length || redBlocks.length)
    ? notice('', '字段级打码：无敏感授权（HTTP 200）',
      `本次响应有 <b>${redFields.length}</b> 项字段按 <span class="mono">redactedFields</span> 打码`
      + `${redBlocks.length
        ? `，<b>${redBlocks.length}</b> 个子块整块隐藏（<span class="mono">redactedBlocks：${esc(redBlocks.join('、'))}</span>）`
        : '，无整块隐藏'}。`
      + '灰锁位置表示<strong>无权限读取</strong>（需要 <span class="mono">system.read.sensitive</span>），'
      + '与「—」（未发生/未知）和「暂不可用」（读失败可重试）语义不同；字段清单见各卡片右上角与悬停提示。')
    : '';
  return `
    ${prodReadMeta(meta)}
    ${boolOf(d.haEnabled) ? '' : notice('warn', 'HA 未启用', 'haEnabled=false：门禁/租约等视图可能为空，不代表控制面已就绪。')}
    ${redSummary}
    ${blocks.length ? notice('warn', '部分子块降级展示（可重试）',
      `本次异常子块：<span class="mono">${esc([...new Set(blocks)].join('、'))}</span>；各卡片内已标注原因。`
      + '<div class="mt10"><button class="btn sm" data-prod-retry>重试读取</button></div>') : ''}
    <div class="grid two mt14">
      ${modeCard(d)}
      ${epochCard(d)}
      ${gatesCard(d)}
      ${leaseCard(d)}
      ${grantCard(d)}
      ${isolationCard(d)}
    </div>
    <div class="mt14">${reconcileCard(d)}</div>
    <div class="mt14">${notice('', 'Q12 入口位置（契约见 rcs-architecture/08服务间接口契约.md §5「控制台处置与证据入口」）',
      '「申请重新评估」只在<strong>任务详情 · 派发门禁</strong>页签展示；V1.1 只读版不开放该写入口。'
      + '本页不提供站点级门禁开关，避免让人以为可以绕过证据校验。')}</div>`;
}

function productionBody() {
  return `${sourceBanner('live', '生产控制面来自 GET /console/production-state（D22 只读）；子块失败按 blockErrors / unavailableBlocks 降级。')}
    <div class="mt14" data-prod-slot>${loadingState('正在读取生产控制面…')}</div>`;
}

// bindProdRetry 绑定子块降级提示里的「重试读取」（黄态可重试，不自动轮询）。
function bindProdRetry(scope, reload) {
  const btn = scope.querySelector('[data-prod-retry]');
  if (btn) btn.addEventListener('click', () => reload());
}

// focusProdView 支持 #/system/takeover?view=gates 深链到某张视图（G-02 锚点的可分享形式）。
// view 取子块名（mode/gates/epoch/lease/degradedGrant/isolationEvidence/reconciliation）。
// 用瞬时定位而不是平滑滚动：深链/截图取证需要一次到位，避免动画未结束就截屏。
function focusProdView(scope, view) {
  if (!view) return;
  const id = PV_IDS[view] || `pv-${String(view).replace(/[^A-Za-z0-9_-]/g, '')}`;
  const el = scope.querySelector(`#${id}`);
  if (el && el.scrollIntoView) el.scrollIntoView({ block: 'start' });
}

// ---------- RBAC ----------
function rbacBody() {
  const current = role();
  const roleRows = ROLES.map((r) => ({
    ...r,
    count: r.perms.length,
  }));
  const matrix = table({
    compact: true,
    columns: [
      { label: '权限码', render: (p) => `<span class="mono tiny">${esc(p.code)}</span>` },
      { label: '说明', cls: 'tiny', key: 'label' },
      ...ROLES.map((r) => ({
        label: r.name,
        render: (p) => (can(r, p.code)
          ? '<span style="color:var(--ok)">✓</span>'
          : '<span class="muted-2">—</span>'),
      })),
    ],
    rows: PERMISSIONS,
  });
  return `
    ${notice('warn', 'Q10 权限模型：站点级 + 动作级（22 §3）',
      '令牌只区分 <span class="mono">RCS_API_CONSOLE_TOKENS</span>（控制台读+写，principal 前缀 console:）、'
      + '<span class="mono">RCS_API_ADMIN_TOKENS</span>（地图/运维只读）与 <span class="mono">RCS_API_POLICY_ADMIN_TOKENS</span>（策略写）；'
      + '控制台路由拒绝后两者。动作码授权行由迁移或运维脚本预置，本期<strong>不提供在线授权管理</strong>；'
      + '<span class="mono">scope_type=SITE + scope_id=\'\'</span> 是唯一参与鉴权的组合，'
      + '<span class="mono">DOMAIN/AREA</span> 行允许建但不会放宽权限，区域级数据过滤本版不做。'
      + '本页角色矩阵仅用于前端演示按钮收敛，最终以服务端 403 ACTION_ACCESS_DENIED 为准。'
      + 'V1.1 运营只读版只使用读动作码（*.read），写动作码仅用于后续批次规划，界面不提供对应入口。')}
    <div class="mt14">${card({
      title: '角色与数据范围（Q10）',
      right: `<span class="badge info">当前角色：${esc(current.name)}</span>`,
      body: table({
        compact: false,
        columns: [
          { label: '角色', render: (r) => `<b>${esc(r.name)}</b><div class="tiny muted-2 mono">${esc(r.roleId)}</div>` },
          { label: '定位', cls: 'tiny', key: 'desc' },
          { label: 'scopeType', cls: 'mono tiny', key: 'scopeType' },
          { label: 'scopeId', render: (r) => `<span class="mono tiny">${esc(r.scopeId || '（站点）')}</span>` },
          { label: '权限数', cls: 'num', key: 'count' },
        ],
        rows: roleRows,
      }),
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '权限码矩阵（前端演示）',
      hint: '✓ = 该角色在控制台可用',
      body: matrix,
      flush: true,
    })}</div>
    <div class="mt14">${card({
      title: '账号管理',
      hint: '无接口',
      body: emptyState('人员账号不可管理',
        '无人员账号/角色/权限/审批流接口（§7.1 第 11 条）；本期不做 SSO 与账号落库，只补权限码与服务端映射口径。'),
    })}</div>`;
}

// ---------- 审计 ----------
function auditBody() {
  return `<div class="row mb10" style="flex-wrap:wrap">
      <input class="input" id="auReq" placeholder="requestId（精确）" style="min-width:180px">
      <input class="input" id="auPrincipal" placeholder="principalId" style="min-width:160px">
      <input class="input" id="auAction" placeholder="action（如 admin.access）" style="min-width:180px">
      <select class="select" id="auResult">
        <option value="">全部结果</option>
        <option value="ok">ok</option>
        <option value="denied">denied（含 denied:*）</option>
        <option value="error">error（含 error:*）</option>
      </select>
      <button class="btn sm primary" id="auQuery">查询审计</button>
      <span class="spacer"></span>
      <button class="btn sm" disabled title="审计导出接口待建（导出记审计）">导出<span class="stub">待接入</span></button>
    </div>
    <div data-audit-slot>${emptyState('尚未查询', '按 requestId / principalId / action / result 过滤；越权调用也可按 requestId 追查。')}</div>`;
}

export function render(ctx) {
  const sub = ctx.sub || 'services';
  const conf = SUBS[sub] || SUBS.services;
  // perm 为空表示该页签只看服务端结果（六视图），不做本地角色闸。
  const perm = permFor(ctx);
  const r = role();

  if (perm && !can(r, perm)) {
    return `${pageHead(`系统与权限 · ${conf.label}`, meta.subtitle, subNav(sub))}
      <div class="card"><div class="card-body">${notice('warn', `权限不足：需要 ${esc(perm)}`, '当前角色在控制台侧被收敛；服务端尚未执行人员权限码。')}</div></div>`;
  }

  let body = '';
  if (sub === 'services') body = servicesBody();
  else if (sub === 'takeover') body = productionBody();
  else if (sub === 'rbac') body = rbacBody();
  else if (sub === 'audit') body = auditBody();
  else body = card({
    title: '数据留存',
    hint: '无接口',
    body: emptyState('留存配置不可读',
      '保留期未定版，也无清理记录查询（§7.1 第 15 条 / Q4）；本页不展示推测的保留天数。'),
  });

  return `
    ${pageHead(`系统与权限 · ${conf.label}`, meta.subtitle, subNav(sub))}
    ${sub === 'audit' ? sourceBanner('live', '审计查询走 GET /ops/audit（真实接口）。') : ''}
    <div class="mt14">${body}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/status', note: '依赖与业务健康（真实）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/audit', note: '审计查询（真实；越权调用也可按 requestId 追查）' },
      { status: 'grpc', path: 'OpsStatus.QueryAuditLog / RecordAudit', note: '仅内部 gRPC，以上为代理' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/production-state', note: 'D22 生产控制面六视图（真实只读；子块失败按 blockErrors 降级）' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/rbac/roles · PUT /users/{id}/roles', note: '人员 RBAC 待建（Q10 预留 scopeType/scopeId）' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/retention', note: '留存配置与清理记录待建' },
    ])}`;
}

export async function mount(root, ctx) {
  const sub = ctx.sub || 'services';

  if (sub === 'services') {
    const slot = root.querySelector('[data-health-slot]');
    const load = async () => {
      slot.innerHTML = loadingState('正在读取 /ops/status…');
      try {
        slot.innerHTML = renderHealth(await api.opsStatus());
      } catch (err) {
        slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '依赖与健康读取失败')}</div></div>`;
        bindRetry(slot, load);
      }
    };
    await load();
    return;
  }

  if (sub === 'takeover') {
    const slot = root.querySelector('[data-prod-slot]');
    const view = ctx && ctx.query ? ctx.query.view : '';
    const load = async () => {
      slot.innerHTML = loadingState('正在读取生产控制面…');
      try {
        // 页面闸只认服务端结果：200（可能带打码）/401/403 都由这里分流。
        // meta 由 api.js 回填成功响应的 requestId 与本地接收时点，用于页面取证标注（G-07）。
        const meta = {};
        slot.innerHTML = renderProduction(await consoleReadApi.productionState(meta), meta);
        bindProdRetry(slot, load);
        focusProdView(slot, view);
      } catch (err) {
        // 红整页：401 未登录、403 无 system.read、其余为不可用；403 按契约回显动作码与拒绝原因。
        let head = '';
        if (err.status === 403) {
          head = notice('danger', `无权限：缺少动作码 system.read（HTTP 403 ${err.code || 'PermissionDenied'}）`,
            `服务端拒因 <span class="mono">${esc(err.reason || 'ACTION_ACCESS_DENIED')}</span>；`
            + '令牌主体需在 <span class="mono">rcs_core.console_grants</span> 获得 SITE 级 '
            + '<span class="mono">system.read</span> 授权行。前端角色预设不参与判定，切换页面角色不会放宽服务端授权。'
            + (err.requestId ? `请求 <span class="mono">${esc(err.requestId)}</span> 已落拒绝审计。` : ''));
        } else if (err.status === 401) {
          head = notice('danger', `未登录（HTTP 401 ${err.code || 'Unauthenticated'}）`,
            '控制台令牌缺失或未在 <span class="mono">RCS_API_CONSOLE_TOKENS</span> 登记；请在右上「连接」中填写站点与令牌后重试。');
        } else if (!err.status) {
          // status=0 表示客户端就没发出请求（未配置站点/令牌），不是服务端故障。
          head = notice('warn', '未配置站点或访问令牌（未发出请求）',
            '控制台只读接口使用 <span class="mono">Authorization: Bearer</span>；请在右上「连接」中填写站点与令牌后重试，页面不会展示推测值。');
        } else {
          head = notice('warn', '生产控制面暂不可用（可重试）',
            `本次未取到任何子块（${esc(err.status ? `HTTP ${err.status}` : '未发出请求')}）；页面不展示推测值，请按 requestId 追查后重试。`);
        }
        slot.innerHTML = `${head}<div class="card"><div class="card-body">${errorState(err, '生产控制面读取失败（system.read）')}</div></div>`;
        bindRetry(slot, load);
      }
    };
    await load();
    return;
  }

  if (sub === 'audit') {
    const slot = root.querySelector('[data-audit-slot]');
    const reqEl = root.querySelector('#auReq');
    const prEl = root.querySelector('#auPrincipal');
    const acEl = root.querySelector('#auAction');
    const rsEl = root.querySelector('#auResult');

    const load = async () => {
      slot.innerHTML = loadingState('正在读取审计记录…');
      try {
        const reply = await api.audit({
          requestId: reqEl.value.trim(),
          principalId: prEl.value.trim(),
          action: acEl.value.trim(),
          result: rsEl.value.trim(),
          pageSize: 50,
        });
        const records = reply.records || [];
        slot.innerHTML = `${card({
          title: '审计记录',
          hint: `共 ${records.length} 条${reply.nextPageToken ? ' · 还有下一页' : ''}`,
          body: table({
            compact: true,
            columns: [
              { label: '时间', render: (a) => `<span class="tiny mono">${esc(a.occurredAt ? new Date(a.occurredAt).toLocaleString('zh-CN', { hour12: false }) : '—')}</span>` },
              { label: 'requestId', cls: 'mono tiny', key: 'requestId' },
              { label: 'principalId', cls: 'mono tiny', key: 'principalId' },
              { label: 'action', cls: 'mono tiny', key: 'action' },
              { label: '对象', cls: 'mono tiny', key: 'objectKey' },
              { label: '结果', render: (a) => (a.result === 'ok' ? badge('ok', 'ok') : badge(a.result || '—', String(a.result).startsWith('denied') ? 'warn' : 'danger')) },
              { label: 'detail', cls: 'tiny', key: 'detail' },
            ],
            rows: records,
            empty: '没有匹配的审计记录',
            emptyDesc: '可清空过滤条件后重试；越权与错误均以 denied:*/error:* 结果落库。',
          }),
          flush: true,
        })}`;
      } catch (err) {
        slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '审计查询失败')}</div></div>`;
        bindRetry(slot, load);
      }
    };
    root.querySelector('#auQuery').addEventListener('click', load);
    [reqEl, prEl, acEl].forEach((el) => el.addEventListener('keydown', (e) => { if (e.key === 'Enter') load(); }));
    await load();
  }
}
