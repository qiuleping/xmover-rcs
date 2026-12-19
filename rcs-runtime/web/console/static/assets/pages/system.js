// 系统与权限：服务健康、D18 站点接管（Q12 门禁重新评估入口）、RBAC、审计、留存。
//
// 现有 HTTP：GET /ops/status（依赖 + 业务健康）、GET /ops/audit（审计查询）。
// D18 生产控制面（模式/三重门禁/隔离证据/降级授权/对账）与人员 RBAC 无接口：
// Q12 已定稿「rcs-api 代理核心与 PG 状态、核心复核后放行」，本版只做交互留桩；
// Q10 已定稿「站点级 + 动作级，RBAC 预留 scopeType/scopeId，区域过滤本版不做」。

import { api } from '../api.js';
import { ROLES, PERMISSIONS, can } from '../roles.js';
import { role } from '../state.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, gateBadge, emptyState, toast,
} from '../ui.js';

export const meta = {
  group: '治理',
  title: '系统与权限',
  subtitle: '服务健康、D18 控制面、权限服务端映射、审计与留存。',
  perm: 'system.read',
  mock: false,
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

// ---------- D18 站点接管 ----------
function takeoverBody() {
  return `
    ${notice('warn', '生产控制面只读状态仍无接口',
      '生产模式、三重门禁（ingress/write/dispatch）、站点代次、隔离证据、降级授权、对账进度均无查询出口；'
      + 'Q12「申请重新评估」已接入（仅任务详情 · 派发门禁页签），本页不显示模拟门禁值，状态一律标「未知」。')}
    <div class="mt14">${card({
      title: '生产模式与门禁（状态未知）',
      body: `<div class="grid three">
        <div class="card"><div class="card-body">
          <div class="tiny muted">生产模式</div>
          <div class="mt6">${badge('未知', '')}</div>
          <div class="tiny muted-2 mt6">STANDBY / RECONCILING / ACTIVE_SYNC / WRITE_PAUSED / ACTIVE_DEGRADED</div>
        </div></div>
        <div class="card"><div class="card-body">
          <div class="tiny muted">三重门禁</div>
          <div class="mt6 row">${['ingress', 'write', 'dispatch'].map((g) => `<span class="tiny">${g}</span>${gateBadge('')}`).join(' ')}</div>
          <div class="tiny muted-2 mt6">写入/派发关闭时应返回 503 SITE_NOT_READY</div>
        </div></div>
        <div class="card"><div class="card-body">
          <div class="tiny muted">派发代次 dispatchEpoch</div>
          <div class="mt6 mono muted-2">未知</div>
          <div class="tiny muted-2 mt6">写动作需携带代次，由核心校验（08 §2）</div>
        </div></div>
      </div>
      <div class="mt14">${notice('', 'Q12 入口位置（契约 §6.10）',
        '「申请重新评估」只在<strong>任务详情 · 派发门禁</strong>页签展示，且仅当任务处于门禁阻塞状态；'
        + '本页不提供站点级门禁开关，避免让人以为可以绕过证据校验。'
        + '<a href="#/tasks/T-20261218-0008">打开门禁阻塞任务 T-20261218-0008 →</a>')}</div>`,
    })}</div>
    <div class="grid two mt14">
      ${card({
        title: '隔离证据',
        hint: '无接口',
        body: emptyState('隔离证据不可读', '证据方式、证据引用、确认人、时间均无查询出口；提交重新评估时需手工填写证据引用。'),
      })}
      ${card({
        title: '降级授权与对账',
        hint: '无接口',
        body: emptyState('授权与对账不可读', '降级授权范围/到期、对账进度与 RPO/RTO 演练结果均无接口（§7.1 第 13 条）。'),
      })}
    </div>`;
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
      + '本页角色矩阵仅用于前端演示按钮收敛，最终以服务端 403 ACTION_ACCESS_DENIED 为准。')}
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
  else if (sub === 'takeover') body = takeoverBody();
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
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/production-state', note: 'D18 生产控制面待建（Q12：rcs-api 代理核心与 PG 状态）' },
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
    root.addEventListener('click', (e) => {
      if (e.target.closest('button[disabled]')) toast('接口待接入', '该入口需后端路由，本版不发送请求', 'warn');
    });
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
