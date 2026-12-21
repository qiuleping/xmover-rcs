// 系统与权限：服务健康、D18 生产控制面、RBAC、审计、留存。
//
// 真实只读接口：GET /ops/status、GET /ops/audit、GET /console/production-state（D22）。
// 生产控制面六视图（模式/三重门禁/代次/租约/隔离证据/降级授权/对账）来自 D22 只读契约，
// 子块失败按 blockErrors / unavailableBlocks 降级；Q12 复核申请仍属写操作，本版不提供。

import { api, consoleReadApi } from '../api.js';
import { ROLES, PERMISSIONS, can } from '../roles.js';
import { role } from '../state.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, emptyState, jsonBlock, fmtAt, strNum, intNum, boolOf,
} from '../ui.js';

export const meta = {
  group: '治理',
  title: '系统与权限',
  subtitle: '服务健康、D18 控制面、权限服务端映射、审计与留存。',
  perm: 'system.read',
};

const SUBS = {
  services: { label: '服务健康', perm: 'ops.read' },
  takeover: { label: '站点接管（D18）', perm: 'ops.read' },
  rbac: { label: '权限与角色', perm: 'system.read' },
  audit: { label: '审计日志', perm: 'audit.read' },
  retention: { label: '数据留存', perm: 'system.read' },
};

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

// ---------- D18 站点接管：D22 生产控制面只读视图 ----------
const PROD_BLOCKS = {
  mode: '生产模式', epoch: '派发代次', epochDetail: '代次明细', gates: '三重门禁', lease: '租约',
  degradedGrant: '降级授权', isolationEvidence: '隔离证据', reconciliation: '对账',
};

// prodBlockNotice 子块降级提示（契约 §9：单块失败不影响其余视图）。
function prodBlockNotice(block, d) {
  const err = (d.blockErrors || []).find((e) => e.block === block);
  const missing = (d.unavailableBlocks || []).includes(block);
  if (!err && !missing) return '';
  const detail = err
    ? `${err.code || 'BLOCK_UNAVAILABLE'}：${err.message || '子块读取失败'}`
    : '本次未取到该子块（unavailableBlocks）';
  return notice('warn', `${PROD_BLOCKS[block] || block}暂不可用`, `${detail}；其余子块正常展示，不整页报错。`);
}

function modeCard(d) {
  const m = d.mode;
  if (!m || !m.exists) {
    return card({
      title: '生产模式',
      hint: 'mode.exists=false',
      body: emptyState('无生产状态行', 'mode.exists=false：未启用生产状态或部署未接入；不能据此推断可写。'),
    });
  }
  const tone = m.mode === 'ACTIVE_SYNC' ? 'ok' : m.mode === 'WRITE_PAUSED' ? 'warn' : 'info';
  return card({
    title: '生产模式',
    hint: 'ProductionModeView',
    right: badge(m.mode || '—', tone),
    body: kv([
      ['mode / protectionLevel', `${esc(m.mode || '—')} / ${esc(m.protectionLevel || '—')}`],
      ['reconcilePhase', esc(m.reconcilePhase || '—（非 RECONCILING）')],
      ['siteEpoch', `<span class="mono">${esc(strNum(m.siteEpoch))}</span>`],
      ['degradedGrantId', `<span class="mono">${esc(m.degradedGrantId || '—')}</span>`],
      ['leaseTokenPresent', boolOf(m.leaseTokenPresent) ? '是（不返回令牌原文）' : '否'],
      ['reason', esc(m.reason || '—')],
      ['updatedBy / updatedAt', `${esc(m.updatedBy || '—')} / ${esc(fmtAt(m.updatedAt, true))}`],
    ]),
  });
}

function gatesCard(d) {
  const degraded = prodBlockNotice('gates', d);
  if (degraded) return card({ title: '三重门禁', hint: 'gates', body: degraded });
  if (!boolOf(d.haEnabled)) {
    return card({
      title: '三重门禁',
      hint: 'haEnabled=false',
      body: emptyState('HA 未启用，门禁为空', 'haEnabled=false 时契约不返回门禁；空门禁不代表 ingress/write/dispatch 已放行。'),
    });
  }
  return card({
    title: '三重门禁',
    hint: 'ingress / write / dispatch',
    body: table({
      compact: true,
      columns: [
        { label: 'gate', cls: 'mono', render: (g) => esc(g.gate || '—') },
        { label: 'approved', render: (g) => (boolOf(g.approved) ? badge('已放行', 'ok') : badge('未放行', 'danger')) },
        { label: 'epoch', cls: 'num mono', render: (g) => (g.epoch === undefined ? '—' : esc(g.epoch)) },
        { label: 'actor / ticket', cls: 'tiny', render: (g) => `${esc(g.actor || '—')}<div class="muted-2 mono">${esc(g.ticket || '')}</div>` },
        { label: 'approvedAt / expiresAt', cls: 'tiny mono', render: (g) => `${esc(fmtAt(g.approvedAt, true))}<div class="muted-2">${esc(fmtAt(g.expiresAt, true))}</div>` },
        { label: 'reason / error', cls: 'tiny', render: (g) => `${esc(g.reason || '—')}${g.error ? `<div style="color:var(--danger)">${esc(g.error)}</div>` : ''}` },
      ],
      rows: d.gates || [],
      empty: '门禁列表为空',
      emptyDesc: 'HA 启用时门禁应逐项返回；空列表表示服务端未返回，不代表已放行。',
    }),
  });
}

function epochCard(d) {
  const degraded = prodBlockNotice('epoch', d);
  if (degraded) return card({ title: '派发代次', hint: 'epoch', body: degraded });
  const e = d.epoch || {};
  if (!boolOf(e.hasEpoch)) {
    return card({
      title: '派发代次',
      hint: 'hasEpoch=false',
      body: emptyState('无代次记录', '核心未产生派发代次（hasEpoch=false）；写动作需携带代次，由核心校验。'),
    });
  }
  // epochDetail（晋升人/时间/原因）失败时基础代次仍返回，只在卡片内降级。
  const detailNote = prodBlockNotice('epochDetail', d);
  return card({
    title: '派发代次',
    hint: 'EpochView',
    right: badge(e.enforcement || '—', e.enforcement === 'enforce' ? 'ok' : 'warn'),
    body: `${detailNote}${kv([
      ['epoch / timelineId', `<span class="mono">${esc(strNum(e.epoch))} / ${esc(strNum(e.timelineId))}</span>`],
      ['enforcement', esc(e.enforcement || '—')],
      ['promotedAt', `<span class="mono tiny">${esc(fmtAt(e.promotedAt, true))}</span>`],
      ['promotedBy', esc(e.promotedBy || '—')],
      ['reason', esc(e.reason || '—')],
    ])}`,
  });
}

function leaseCard(d) {
  const degraded = prodBlockNotice('lease', d);
  if (degraded) return card({ title: '生产租约', hint: 'lease', body: degraded });
  const l = d.lease || {};
  if (!boolOf(l.found)) {
    return card({ title: '生产租约', hint: 'lease.found=false', body: emptyState('未发现租约', '本实例未读到生产租约（found=false）；待激活实例属常态。') });
  }
  return card({
    title: '生产租约',
    hint: 'LeaseView（不返回令牌原文）',
    right: boolOf(l.active) ? badge('持有中', 'ok') : badge('未激活', 'warn'),
    body: kv([
      ['holderNode / instance', `<span class="mono">${esc(l.holderNode || '—')}</span> / <span class="mono">${esc(l.holderInstance || '—')}</span>`],
      ['mode / protectionTier', `${esc(l.mode || '—')} / ${esc(l.protectionTier || '—')}`],
      ['epoch / grantId', `<span class="mono">${esc(strNum(l.epoch))} / ${esc(l.grantId || '—')}</span>`],
      ['heartbeatAt / expiresAt', `<span class="mono tiny">${esc(fmtAt(l.heartbeatAt, true))} / ${esc(fmtAt(l.expiresAt, true))}</span>`],
    ]),
  });
}

function grantCard(d) {
  const degraded = prodBlockNotice('degradedGrant', d);
  if (degraded) return card({ title: '降级授权', hint: 'degradedGrant', body: degraded });
  const g = d.degradedGrant || {};
  if (!boolOf(g.found)) {
    return card({ title: '降级授权', hint: 'found=false', body: emptyState('无降级授权', '当前没有降级授权记录（found=false）。') });
  }
  return card({
    title: '降级授权',
    hint: 'DegradedGrantView',
    right: boolOf(g.validNow) ? badge('当前有效', 'ok') : badge('不可用', 'warn'),
    body: `${kv([
      ['grantId / state', `<span class="mono">${esc(g.grantId || '—')}</span> / ${esc(g.state || '—')}`],
      ['protectionLevel', esc(g.protectionLevel || '—')],
      ['requestedBy / approvedBy', `${esc(g.requestedBy || '—')} / ${(g.approvedBy || []).map((v) => esc(v)).join('、') || '—'}`],
      ['ticket', `<span class="mono tiny">${esc(g.ticket || '—')}</span>`],
      ['grantedAt / expiresAt', `<span class="mono tiny">${esc(fmtAt(g.grantedAt, true))} / ${esc(fmtAt(g.expiresAt, true))}</span>`],
      ['revokedAt', `<span class="mono tiny">${esc(fmtAt(g.revokedAt, true))}</span>`],
      ['invalidReason', esc(g.invalidReason || '—')],
    ])}
    <div class="mt10">${g.scopeJson ? jsonBlock(safeJSON(g.scopeJson), { label: '授权范围（scopeJson，不含凭据）' }) : '<div class="tiny muted-2">scopeJson 为空。</div>'}</div>`,
  });
}

function isolationCard(d) {
  const degraded = prodBlockNotice('isolationEvidence', d);
  if (degraded) return card({ title: '隔离证据', hint: 'isolationEvidence', body: degraded });
  const e = d.isolationEvidence || {};
  if (!boolOf(e.present)) {
    return card({ title: '隔离证据', hint: 'present=false', body: emptyState('未提供隔离证据', '核心未返回隔离证据文件（present=false）；不能据此认为隔离已完成。') });
  }
  return card({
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
  if (degraded) return card({ title: '对账', hint: 'reconciliation', body: degraded });
  const r = d.reconciliation || {};
  const has = Object.keys(r).length > 0;
  if (!has) {
    return card({ title: '对账', hint: '未返回', body: emptyState('无对账视图', '核心未返回 reconciliation 子块；不代表对账通过。') });
  }
  return card({
    title: '对账',
    hint: 'ReconciliationView',
    body: kv([
      ['activeTasks', esc(intNum(r.activeTasks))],
      ['unknownCommandResults', esc(intNum(r.unknownCommandResults))],
      ['unknownOccupancy', esc(intNum(r.unknownOccupancy))],
      ['inFlightHandoffs', esc(intNum(r.inFlightHandoffs))],
      ['outboxPending / outboxReview', `${esc(intNum(r.outboxPending))} / ${esc(intNum(r.outboxReview))}`],
      ['frozenResources', esc(intNum(r.frozenResources))],
      ['checkedAt', `<span class="mono tiny">${esc(fmtAt(r.checkedAt, true))}</span>`],
    ]),
  });
}

// safeJSON 解析服务端透传 JSON 字符串；损坏时原样展示，不吞错。
function safeJSON(text) {
  try { return JSON.parse(text); } catch { return text; }
}

// renderProduction 组装 D18 六视图；子块失败逐块降级。
function renderProduction(d) {
  const blocks = (d.blockErrors || []).map((e) => `${PROD_BLOCKS[e.block] || e.block}(${e.code || 'BLOCK_UNAVAILABLE'})`)
    .concat((d.unavailableBlocks || []).map((b) => `${PROD_BLOCKS[b] || b}(未取到)`));
  return `
    ${boolOf(d.haEnabled) ? '' : notice('warn', 'HA 未启用', 'haEnabled=false：门禁/租约等视图可能为空，不代表控制面已就绪。')}
    ${blocks.length ? notice('warn', '部分子块降级展示', `本次异常子块：<span class="mono">${esc([...new Set(blocks)].join('、'))}</span>；各卡片内已标注原因。`) : ''}
    <div class="grid two mt14">
      ${modeCard(d)}
      ${epochCard(d)}
      ${gatesCard(d)}
      ${leaseCard(d)}
      ${grantCard(d)}
      ${isolationCard(d)}
    </div>
    <div class="mt14">${reconcileCard(d)}</div>
    <div class="mt14">${notice('', 'Q12 入口位置（契约 §6.10）',
      '「申请重新评估」只在<strong>任务详情 · 派发门禁</strong>页签展示；V1.1 只读版不开放该写入口。'
      + '本页不提供站点级门禁开关，避免让人以为可以绕过证据校验。')}</div>`;
}

function productionBody() {
  return `${sourceBanner('live', '生产控制面来自 GET /console/production-state（D22 只读）；子块失败按 blockErrors / unavailableBlocks 降级。')}
    <div class="mt14" data-prod-slot>${loadingState('正在读取生产控制面…')}</div>`;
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
  const perm = conf.perm;
  const r = role();

  if (!can(r, perm)) {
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
    const load = async () => {
      slot.innerHTML = loadingState('正在读取生产控制面…');
      try {
        slot.innerHTML = renderProduction(await consoleReadApi.productionState());
      } catch (err) {
        // 默认角色「调度员」没有 system.read：403 时明确说明所需动作码与可切换的角色，
        // 不把权限问题伪装成接口故障（服务端仍是最终判定）。
        // role() 返回角色对象（不是 id 字符串），这里直接取 name，避免 [object Object]。
        const current = role();
        const currentName = current && current.name ? current.name : '未知角色';
        const permHint = err.status === 403
          ? notice('warn', '当前角色无 system.read',
            '六视图需要动作码 <span class="mono">system.read</span>（运营只读角色：只读访客 / 运维）。'
            + `当前角色 <span class="mono">${esc(currentName)}</span> 未授权。`
            + '可在左侧「角色」切换后重试；服务端返回 '
            + `<span class="mono">${esc(err.code || 'PermissionDenied')}</span>${err.reason ? ` / <span class="mono">${esc(err.reason)}</span>` : ''}。`)
          : '';
        slot.innerHTML = `${permHint}${errorState(err, '生产控制面读取失败（system.read）')}`;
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
