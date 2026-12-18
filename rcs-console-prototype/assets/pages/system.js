// 系统与权限
import {
  card, table, badge, kv, notice, apiPanel, esc, toast, openModal, gateBadge,
} from '../ui.js';

export const meta = {
  title: '系统与权限',
  group: '治理',
  subtitle: '站点与服务健康、生产模式与派发代次、角色权限矩阵、审计日志与数据留存。',
};

const SERVICES = [
  { id: 'rcs-api', duty: 'WMS V2.13 入口、报文映射、回调工作者、管理/运维路由', health: 'ok', role: 'ACTIVE', scope: '无状态实例；重启后任务由核心继续推进' },
  { id: 'rcs-core', duty: '任务与流程状态机、选车/路径/交通/充电、资源授权、Outbox', health: 'ok', role: 'PRIMARY', scope: '每站点一个生产实例；异常时暂停新授权与派发' },
  { id: 'rcs-map', duty: '地图编辑、校验、制品与发布/回退', health: 'ok', role: 'PRIMARY', scope: '停机影响编辑与发布，核心继续使用已加载激活版本' },
  { id: 'rcs-periph', duty: '门/电梯/滚筒线/充电桩接入、遥测聚合与诊断', health: 'degraded', role: 'PRIMARY', scope: 'LIFT-F1F2-02 通道无心跳；其他设施独立运行' },
  { id: 'rcs-vda5050', duty: '机器人订单与动作下发、状态归一化、重连与对账', health: 'ok', role: 'PRIMARY', scope: '进程异常冻结该组设备新指令' },
  { id: 'rcs-lua', duty: '流程脚本加载与下一步意图评估', health: 'ok', role: 'PRIMARY', scope: '故障时相关步骤保持等待与资源保护' },
  { id: 'rcs-simulator', duty: '模拟 WMS / 车辆 / 设施与故障注入', health: 'ok', role: 'TEST', scope: '隔离测试环境，不参与生产派发' },
  { id: 'PostgreSQL 17.12', duty: '执行域 rcs_core + 制品域 rcs_map，流复制 + WAL 归档', health: 'ok', role: 'PRIMARY', scope: '主备切换目标 RPO ≤ 5min / RTO ≤ 10min' },
  { id: 'Mosquitto 2.1.4', duty: '机器人与适配层 MQTT 传输', health: 'ok', role: 'PRIMARY', scope: '随生产角色接管，备机待命' },
];

const RETENTION = [
  { cls: '任务 / 步骤 / 命令 / 交接', keep: '站点业务要求（待定版）', archive: '按站点归档', note: '需保留去重键与活跃任务引用的版本' },
  { cls: '资源授权 / 对账记录', keep: '≥ 2 个审计周期', archive: '归档库', note: '接管与冻结证据必须保留' },
  { cls: 'Outbox 事件与投递', keep: '送达到期 + 30 天（建议）', archive: '归档库', note: '待修复事件不得清理' },
  { cls: '审计日志', keep: '≥ 1 年（待定版）', archive: '独立故障域', note: '含操作人、对象、前后状态、结果' },
  { cls: '原始高频遥测', keep: '压测与故障回放窗口', archive: '降采样后归档', note: '降采样与清理需在投产前定版' },
  { cls: '地图制品与激活记录', keep: '活跃引用结束 + 站点期限', archive: '制品库', note: '回退依赖历史制品完整性' },
];

const AUDIT_FILTER = { q: '', result: 'all', action: 'all' };

// 权限码 → 服务端现有可执行点。d56301b 只有「令牌→站点」与内部服务证书角色，
// 22 个权限码没有人员级映射；本表用于评审时逐条核对落地差距。
const PERM_SERVER = [
  { code: 'dashboard.read', route: 'GET /ops/status', enforced: '仅令牌→站点，无动作级', scope: '站点只读' },
  { code: 'task.read', route: 'gRPC GetTask', enforced: '内部服务身份', scope: '站点 / 域（只读）' },
  { code: 'task.control', route: 'POST /tasks/{id}/control（待建）', enforced: '无人员主体；V2.13 不是控制台入口', scope: '域（写）' },
  { code: 'task.archive', route: 'gRPC ControlTask(ARCHIVE)', enforced: '内部服务身份', scope: '域（写）' },
  { code: 'fleet.read', route: 'gRPC GetDeviceState', enforced: '内部服务身份', scope: '站点 / 设备组' },
  { code: 'fleet.control', route: 'POST /resources/{id}/freeze（待建）', enforced: '无接口、无人员校验', scope: '域 / 区域（写）' },
  { code: 'map.read', route: 'GET /map-drafts/{id}', enforced: '令牌→站点', scope: '站点' },
  { code: 'map.edit', route: 'PUT/PATCH/DELETE documents', enforced: '令牌→站点（任何登记令牌均可编辑）', scope: '站点' },
  { code: 'map.publish', route: 'POST /releases', enforced: '令牌→站点（无角色区分）', scope: '站点（高危）' },
  { code: 'map.rollback', route: 'POST /releases + rollbackReleaseId', enforced: '与发布共用令牌，未区分', scope: '站点（高危）' },
  { code: 'policy.read', route: '—', enforced: '无读取接口', scope: '站点' },
  { code: 'policy.publish', route: 'POST /releases（策略文档）', enforced: '令牌→站点', scope: '站点' },
  { code: 'alarm.read', route: '—', enforced: '无告警实体', scope: '站点 / 设备组' },
  { code: 'alarm.ack', route: '—', enforced: '无接口', scope: '区域' },
  { code: 'takeover.request', route: '—', enforced: '无接管实体', scope: '域 / 区域' },
  { code: 'takeover.confirm', route: '—', enforced: '无接口；职责分离无法强制', scope: '区域 / 设备' },
  { code: 'report.read', route: '—', enforced: '无聚合接口', scope: '站点' },
  { code: 'ops.read', route: 'GET /ops/status · outbox-backlog · diagnostics', enforced: '令牌→站点', scope: '站点' },
  { code: 'outbox.retry', route: 'POST /outbox/{eventId}/retry（待建）', enforced: '无接口', scope: '站点（写 + 审计）' },
  { code: 'ops.diagnostics', route: 'GET /ops/diagnostics', enforced: '令牌→站点', scope: '设备组' },
  { code: 'audit.read', route: 'GET /ops/audit', enforced: '令牌→站点', scope: '站点' },
  { code: 'system.read', route: 'GET /ops/status', enforced: '令牌→站点', scope: '站点' },
  { code: 'system.manage', route: '—', enforced: '无账号/角色接口；生产门禁无写入口', scope: '站点（高危）' },
];

function p2(n) { return String(n).padStart(2, '0'); }
function ts(d) {
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getMonth() + 1)}-${p2(x.getDate())} ${p2(x.getHours())}:${p2(x.getMinutes())}`;
}

function servicesTab(store) {
  return `
  <div class="grid side">
    <div class="vstack" style="gap:12px">
      ${card({
    title: '服务与基础设施',
    hint: '部署单元与故障范围（07 §2）',
    flush: true,
    body: table({
      columns: [
        { label: '服务', width: '132px', render: (s) => `<span class="mono">${esc(s.id)}</span>` },
        { label: '职责', render: (s) => `<span class="tiny">${esc(s.duty)}</span>` },
        { label: '健康', width: '86px', render: (s) => (s.health === 'ok' ? badge('正常', 'ok') : badge('降级', 'warn')) },
        { label: '角色', width: '92px', render: (s) => badge(s.role, s.role === 'ACTIVE' || s.role === 'PRIMARY' ? 'info' : '', 'mono') },
        { label: '故障范围', render: (s) => `<span class="tiny muted">${esc(s.scope)}</span>` },
      ],
      rows: SERVICES,
    }),
  })}
      ${card({
    title: '生产模式与派发门禁',
    hint: '06 §2 · 详细控制面见「站点接管（D18）」',
    right: '<button class="btn sm ghost" data-go="#/system/takeover">D18 控制面</button>',
    body: `<div class="grid two">
      ${kv([
      ['生产模式', badge(store.production.mode, store.production.mode === 'ACTIVE_SYNC' ? 'ok' : 'warn', 'mono')],
      ['站点派发代次', `<span class="mono">${store.production.dispatchEpoch}</span>`],
      ['激活版本', `<span class="mono">${esc(store.site.activeActivationId)}</span>`],
      ['入口 / 写入 / 派发', `<span class="hstack" style="gap:4px">${gateBadge(store.production.gates.ingress.state)}${gateBadge(store.production.gates.write.state)}${gateBadge(store.production.gates.dispatch.state)}</span>`],
    ])}
      ${kv([
      ['PG 主库 / 时间线', `<span class="mono tiny">${esc(store.production.pg.role)} · ${esc(store.production.pg.timeline)}</span>`],
      ['备库延迟', `<span class="mono">${store.production.pg.replayLagMs} ms</span>`],
      ['隔离证据', badge(store.production.isolation.confirmed ? '已确认' : '未确认', store.production.isolation.confirmed ? 'ok' : 'danger')],
      ['降级授权', store.production.degradationGrant ? badge(store.production.degradationGrant.state, 'warn', 'mono') : badge('无', '')],
    ])}
      </div>
      <div class="divider"></div>
      <div class="hstack tiny muted">角色分离：门禁 / 隔离证据 / 降级授权 / 对账进度在 D18 页分栏呈现；门禁关闭时全站横幅提示 503 SITE_NOT_READY。</div>`,
  })}
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
    title: '站点信息',
    body: kv([
      ['siteId', `<span class="mono">${esc(store.site.siteId)}</span>`],
      ['名称', esc(store.site.name)],
      ['时区', esc(store.site.timezone)],
      ['调度域', `${store.domains.length} 个（frozen ${store.domains.filter((d) => d.state === 'frozen').length}）`],
      ['当前角色（原型）', badge(store.role().name, 'info')],
    ]),
  })}
      ${card({
    title: '可用性与验收口径',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
      <li>常规目标 RPO ≤ 5 分钟、RTO ≤ 10 分钟</li>
      <li>RTO 从故障注入到提交、执行、交接与回传连续通过为止</li>
      <li>隔离未确认时备机保持待命并告警</li>
      <li>全部验收 A01–A22 通过后放行上线（06 §5）</li>
    </ul>`,
  })}
      ${card({
    title: '权限边界',
    body: notice('warn', '现有实现', 'rcs-api 管理路由使用 Bearer 令牌（token→siteId 登记）并校验路径站点；内部角色由调用方证书 Subject.OU 声明（wms/map/robot/periph）。工作台的人员级 RBAC 尚不存在，本页角色矩阵为原型设计。'),
  })}
    </div>
  </div>`;
}

function takeoverTab(store) {
  const p = store.production;
  const g = p.gates;
  const grant = p.degradationGrant;
  const canManage = store.can('system.manage');
  return `
  ${notice(p.gates.dispatch.state !== 'OPEN' || p.gates.write.state !== 'OPEN' ? 'danger' : '', 'D18 双机接管控制面', '入口 / 写入 / 派发三重门禁独立呈现（06 §2）；隔离证据、降级授权与对账进度分别可核对。门禁未就绪时全局横幅提示 503 SITE_NOT_READY。')}

  <div class="section mt14" style="display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:12px">
    ${['ingress', 'write', 'dispatch'].map((k) => card({
    title: { ingress: '入口门禁', write: '写入门禁', dispatch: '派发门禁' }[k],
    hint: k === 'dispatch' ? `dispatchEpoch=${p.dispatchEpoch}` : '',
    body: `<div class="hstack mb10">${gateBadge(g[k].state)}${badge(k, '', 'mono')}</div>
        <div class="small" style="color:var(--text-2)">${esc(g[k].reason)}</div>
        <div class="hstack mt10">
          ${canManage ? `<button class="btn sm ghost" data-gate="${k}" data-state="${g[k].state === 'OPEN' ? 'CLOSED' : 'OPEN'}">演练：${g[k].state === 'OPEN' ? '关闭' : '打开'}</button>` : '<span class="tiny muted-2">需要 system.manage</span>'}
        </div>`,
  })).join('')}
  </div>

  <div class="grid two section">
    ${card({
    title: '主备与隔离证据',
    hint: 'GET /production-state（待建）',
    body: `${kv([
      ['生产模式', badge(p.mode, p.mode === 'ACTIVE_SYNC' ? 'ok' : 'warn', 'mono')],
      ['PG 角色 / 时间线', `<span class="mono">${esc(p.pg.role)} · ${esc(p.pg.timeline)}</span>`],
      ['复制延迟', `<span class="mono">${p.pg.replayLagMs} ms</span>`],
      ['隔离方式', esc(p.isolation.method)],
      ['隔离证据', `<span class="tiny">${esc(p.isolation.evidence)}</span>`],
      ['确认人 / 时间', `<span class="mono tiny">${esc(p.isolation.confirmedBy)} · ${ts(p.isolation.at)}</span>`],
    ])}
      <div class="tiny muted mt8">隔离确认是独立字段，不再用一个绿色徽标代替；未确认时备机保持 STANDBY 并告警。</div>`,
  })}
    ${card({
    title: '降级授权（degradation grant）',
    hint: '绑定站点 / 时间线 / 代次 / 业务范围 / 过期时间',
    body: grant ? `${kv([
      ['授权单', `<span class="mono">${esc(grant.grantId)}</span>`],
      ['状态', badge(grant.state, grant.state === 'ACTIVE' ? 'ok' : '', 'mono')],
      ['批准人', `<span class="mono">${esc(grant.grantedBy)}</span>`],
      ['覆盖业务', `<span class="mono tiny">${grant.scope.join(', ')}</span>`],
      ['绑定时间线 / 代次', `<span class="mono tiny">${esc(grant.timeline)} · epoch=${grant.dispatchEpoch}</span>`],
      ['到期', `<span class="mono">${ts(grant.expiresAt)}</span>`],
    ])}
      <div class="hstack mt10">${canManage && grant.state === 'ACTIVE' ? '<button class="btn sm danger" id="revokeGrant">撤销授权</button>' : '<span class="tiny muted-2">到期自动回到 WRITE_PAUSED</span>'}</div>`
      : `${notice('', '无降级授权', '正常主用模式下不需要降级授权；备机转主用时必须由值班管理员批准并绑定时间线与代次。')}`,
  })}
  </div>

  <div class="grid two section">
    ${card({
    title: '对账进度（RECONCILING）',
    hint: `${p.reconcile.progress}/${p.reconcile.total}`,
    body: `<div class="bar-track"><div class="bar-fill ${p.reconcile.state === 'DONE' ? 'ok' : 'warn'}" style="width:${(p.reconcile.progress / p.reconcile.total) * 100}%"></div></div>
      <div class="mt10">${table({
      compact: true,
      columns: [
        { label: '汇集项', render: (x) => esc(x.item) },
        { label: '进度', render: (x) => badge(x.done ? '完成' : '进行中', x.done ? 'ok' : 'warn', 'mono') },
      ],
      rows: p.reconcile.items,
    })}</div>
      <div class="tiny muted mt8">未知目标：${p.reconcile.unknownTargets.length ? esc(p.reconcile.unknownTargets.join(', ')) : '无'}；未核对目标继续隔离，不自动释放。</div>`,
  })}
    ${card({
    title: '接管四步检查单',
    hint: '06 §2 第 1–4 步',
    flush: true,
    body: `${table({
      compact: true,
      columns: [
        { label: '步骤', render: (s) => `<span class="small">${esc(s.label)}</span>` },
        { label: '状态', render: (s) => (s.done ? badge('完成', 'ok') : badge('待执行', 'warn')) },
        { label: '执行人 / 时间', render: (s) => `<span class="mono tiny">${esc(s.by || '—')} · ${s.at ? ts(s.at) : '—'}</span>` },
        { label: '', render: (s) => (!s.done && canManage ? `<button class="btn sm" data-step="${esc(s.key)}">执行</button>` : '') },
      ],
      rows: p.steps,
    })}`,
  })}
  </div>

  <div class="section mt14">${apiPanel([
    { path: 'GET /api/v1/sites/{siteId}/ops/status', status: 'existing', note: '现有：只返回 dependencies 与 health，不含生产模式 / 门禁 / 代次 / 降级授权' },
    { path: 'GET /production-state', status: 'none', note: '待建：mode、gates{ingress,write,dispatch}、dispatchEpoch、pg{role,replayLagMs,timeline}、isolation、degradationGrant、reconcile' },
    { path: 'POST /degradation-grants · /takeover-steps', status: 'none', note: '待建：批准/延长/撤销降级授权；四步推进 + 检查单，均落审计并绑定 dispatchEpoch' },
    { path: 'gRPC OpsStatus.GetBusinessHealth', status: 'grpc', note: '仅业务健康计数，不含 D18 控制面' },
  ])}</div>`;
}

function rbacTab(store) {
  const roles = store.roles;
  const groups = [
    { name: '态势与任务', codes: ['dashboard.read', 'task.read', 'task.control', 'task.archive'] },
    { name: '资产', codes: ['fleet.read', 'fleet.control'] },
    { name: '地图与策略', codes: ['map.read', 'map.edit', 'map.publish', 'map.rollback', 'policy.read', 'policy.publish'] },
    { name: '告警与接管', codes: ['alarm.read', 'alarm.ack', 'takeover.request', 'takeover.confirm'] },
    { name: '运维与治理', codes: ['ops.read', 'ops.diagnostics', 'audit.read', 'report.read', 'system.read', 'system.manage'] },
  ];

  return `
  ${notice('', '角色口径', '角色按 06 §3 的授权动作维度与 18 §2 的 map.* 权限集合设计；同一用户可多角色，权限取并集。写操作由服务端校验并记录审计。')}
  <div class="mt14">
  ${card({
    title: '角色权限矩阵',
    hint: '✓ = 授予',
    flush: true,
    body: `<div class="table-wrap rbac"><table class="data compact">
      <thead><tr><th style="min-width:150px">权限</th>${roles.map((r) => `<th>${esc(r.name)}</th>`).join('')}</tr></thead>
      <tbody>
        ${groups.map((g) => `<tr><td colspan="${roles.length + 1}" style="background:#101a2c;color:var(--muted);font-size:11px;letter-spacing:.08em">${esc(g.name)}</td></tr>
          ${g.codes.map((code) => `<tr>
            <td><span class="mono tiny">${esc(code)}</span><div class="sub">${esc(store.permLabel(code))}</div></td>
            ${roles.map((r) => `<td>${r.perms.includes(code) ? '<span style="color:#34d399">✓</span>' : '<span class="muted-2">—</span>'}</td>`).join('')}
          </tr>`).join('')}`).join('')}
      </tbody></table></div>`,
  })}
  </div>

  <div class="grid three section mt14">
    ${roles.map((r) => card({
    title: r.name,
    hint: `${r.perms.length} 项权限`,
    body: `<div class="tiny muted mb6">${esc(r.desc)}</div>
      <div class="tiny mb6">数据范围：${badge(store.dataScope(r.roleId).type, 'info', 'mono')} <span class="muted">${esc(store.dataScope(r.roleId).label)}</span></div>
      <div class="wrap-gap">${r.perms.slice(0, 8).map((p) => `<span class="chip mono" style="font-size:10px">${esc(p)}</span>`).join('')}${r.perms.length > 8 ? `<span class="chip tiny">+${r.perms.length - 8}</span>` : ''}</div>`,
  })).join('')}
  </div>

  <div class="section mt14">${card({
    title: '权限码 → 服务端映射与数据范围',
    hint: 'd56301b 现状：22+1 个权限码在服务端 0 映射',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '权限码', width: '170px', render: (x) => `<span class="mono tiny">${esc(x.code)}</span>` },
        { label: '现有可执行点（d56301b）', render: (x) => `<span class="mono tiny">${esc(x.route)}</span>` },
        { label: '服务端校验现状', render: (x) => `<span class="small">${esc(x.enforced)}</span>` },
        { label: '数据范围要求', render: (x) => `<span class="tiny">${esc(x.scope)}</span>` },
      ],
      rows: PERM_SERVER,
    }),
  })}
  <div class="tiny muted mt6">结论：现在只有「令牌 → 站点」与内部服务证书角色（wms/map/robot/periph），没有任何人员权限码可在服务端执行；发起接管与现场确认无法强制职责分离。需要先补 operator / role / permission / dataScope 契约，再接管理路由中间件。</div>
  </div>

  <div class="section">${apiPanel([
    { path: 'Bearer 令牌（admin token → siteId）', status: 'existing', note: '现有：rcs-api 管理/运维路由；令牌站点与路径站点必须一致，越权落审计' },
    { path: 'gRPC 调用方角色（证书 Subject.OU）', status: 'grpc', note: '现有：wms / map / robot / periph 四类服务角色，与 22 个权限码无映射' },
    { path: '(method, path) → permission 中间件', status: 'none', note: '待建：运营/管理路由按权限码校验，越权返回 403 PERMISSION_DENIED 并写 denied 审计' },
    { path: 'GET /users · /roles · /permissions · /data-scopes', status: 'none', note: '无人员账号体系、无角色与权限接口、无区域级数据范围' },
    { path: 'POST /users/{id}/roles', status: 'none', note: '权限变更与复核流程待建' },
  ])}</div>`;
}

function auditRows(store) {
  return store.audit.filter((a) => {
    if (AUDIT_FILTER.result !== 'all' && !a.result.startsWith(AUDIT_FILTER.result)) return false;
    if (AUDIT_FILTER.action !== 'all' && a.action !== AUDIT_FILTER.action) return false;
    if (AUDIT_FILTER.q) {
      const hay = `${a.requestId} ${a.principalId} ${a.objectKey} ${a.detail || ''}`.toLowerCase();
      if (!hay.includes(AUDIT_FILTER.q.toLowerCase())) return false;
    }
    return true;
  });
}

function auditTab(store) {
  const actions = [...new Set(store.audit.map((a) => a.action))];
  const rows = auditRows(store);
  return `
  ${notice('', '唯一有真实接口的数据页', '审计查询对应现有 <span class="mono">GET /api/v1/sites/{siteId}/ops/audit</span>（代理 OpsStatus.QueryAuditLog），字段与 audit_log 对齐；原型仍使用本地模拟记录。')}
  ${card({
    title: '审计日志',
    hint: `${rows.length} 条`,
    right: '<span class="tiny muted-2">按时间倒序</span>',
    flush: true,
    body: `<div class="toolbar">
      <div class="search grow"><input id="auditQ" type="search" placeholder="搜索 requestId / principalId / 对象" value="${esc(AUDIT_FILTER.q)}"></div>
      <select id="auditResult" style="width:150px">
        ${[['all', '全部结果'], ['ok', 'ok'], ['denied', 'denied'], ['error', 'error']].map(([v, l]) => `<option value="${v}" ${AUDIT_FILTER.result === v ? 'selected' : ''}>${l}</option>`).join('')}
      </select>
      <select id="auditAction" style="width:170px">
        <option value="all">全部动作</option>
        ${actions.map((a) => `<option value="${esc(a)}" ${AUDIT_FILTER.action === a ? 'selected' : ''}>${esc(a)}</option>`).join('')}
      </select>
      <span class="tiny muted-2">${rows.length} 条</span>
    </div>
    ${table({
      compact: true,
      columns: [
        { label: '时间', width: '104px', render: (a) => `<span class="tiny mono">${ts(a.occurredAt)}</span>` },
        { label: 'requestId', width: '112px', render: (a) => `<span class="mono tiny">${esc(a.requestId)}</span>` },
        { label: '操作者', width: '150px', render: (a) => `<span class="mono tiny">${esc(a.principalId)}</span>` },
        { label: '动作', width: '130px', render: (a) => `<span class="mono tiny">${esc(a.action)}</span>` },
        { label: '对象', render: (a) => `<span class="mono tiny">${esc(a.objectKey)}</span>` },
        { label: '结果', width: '160px', render: (a) => badge(a.result, a.result === 'ok' ? 'ok' : a.result.startsWith('denied') ? 'danger' : 'warn', 'mono') },
        { label: '', width: '60px', render: (a) => `<button class="btn sm ghost" data-audit="${esc(a.auditId)}">详情</button>` },
      ],
      rows,
      empty: '无匹配审计记录',
      emptyDesc: '审计查询需至少一个过滤条件；越权调用也会落 denied 记录',
    })}`,
  })}`;
}

function retentionTab(store) {
  return `
  ${notice('warn', '留存期限尚未定版', '06 §3 明确留存天数、归档位置及清理恢复验收在投产前定版；下表为建议值，需站点负责人签字确认。')}
  <div class="mt14">${card({
    title: '数据留存与归档',
    hint: '按数据类别',
    flush: true,
    body: table({
      columns: [
        { label: '数据类别', width: '230px', render: (r) => `<span class="small strong">${esc(r.cls)}</span>` },
        { label: '保留期', render: (r) => badge(r.keep, r.keep.includes('待定版') ? 'warn' : 'info') },
        { label: '归档位置', render: (r) => `<span class="small">${esc(r.archive)}</span>` },
        { label: '说明', render: (r) => `<span class="tiny muted">${esc(r.note)}</span>` },
      ],
      rows: RETENTION,
    }),
  })}</div>
  <div class="grid two section">
    ${card({
    title: '清理与恢复',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
      <li>清理保留去重键与活跃任务所引用的版本</li>
      <li>待修复 Outbox 与未结接管记录不得清理</li>
      <li>清理任务需记录批次、范围、数量、执行人，并支持抽样恢复验证</li>
      <li>原始高频遥测按压测与故障回放窗口保留，随后降采样</li>
    </ul>`,
  })}
    ${card({
    title: '凭据与脱敏',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
      <li>日志排除密钥、令牌与载具敏感字段</li>
      <li>设备凭据按站点与设备身份限制发布/订阅范围</li>
      <li>管理令牌仅以哈希前缀派生操作者标识落审计（现有实现）</li>
      <li>导出诊断或证据需登记导出审计</li>
    </ul>`,
  })}
  </div>`;
}

export function render(store, params) {
  const tab = params.sub || 'services';
  const tabs = [
    ['services', '服务与站点'],
    ['takeover', '站点接管（D18）'],
    ['rbac', '角色与权限'],
    ['audit', '审计日志'],
    ['retention', '数据留存'],
  ];
  return `
  <div class="page-head">
    <div>
      <h1>系统与权限</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <span class="tiny muted-2">当前角色：${esc(store.role().name)}</span>
    </div>
  </div>
  <div class="tabs">${tabs.map(([k, l]) => `<button class="tab ${tab === k ? 'active' : ''}" data-go="#/system/${k}">${esc(l)}</button>`).join('')}</div>
  <div id="sysBox">${tab === 'rbac' ? rbacTab(store) : tab === 'audit' ? auditTab(store) : tab === 'retention' ? retentionTab(store) : tab === 'takeover' ? takeoverTab(store) : servicesTab(store)}</div>`;
}

export function mount(root, store, params) {
  const sub = params.sub || 'services';
  if (sub === 'takeover') {
    root.querySelectorAll('[data-gate]').forEach((el) => {
      el.addEventListener('click', () => {
        if (!store.can('system.manage')) { toast('403', '当前角色无 system.manage 权限', 'danger'); return; }
        const gate = el.getAttribute('data-gate');
        const state = el.getAttribute('data-state');
        store.setGate(gate, state, state === 'OPEN' ? '演练后恢复放行' : '演练：模拟门禁关闭');
        toast(`门禁 ${gate} → ${state}`, state === 'OPEN' ? '业务恢复' : '全站横幅提示 503 SITE_NOT_READY', state === 'OPEN' ? 'ok' : 'danger');
      });
    });
    root.querySelectorAll('[data-step]').forEach((el) => {
      el.addEventListener('click', () => {
        if (!store.can('system.manage')) { toast('403', '当前角色无 system.manage 权限', 'danger'); return; }
        store.completeProductionStep(el.getAttribute('data-step'));
        toast('步骤已完成', '已写入审计并绑定 dispatchEpoch', 'ok');
      });
    });
    root.querySelector('#revokeGrant')?.addEventListener('click', () => {
      if (!store.can('system.manage')) { toast('403', '当前角色无 system.manage 权限', 'danger'); return; }
      store.revokeGrant();
      toast('降级授权已撤销', '写入门禁回到正常判定', 'warn');
    });
    return;
  }
  if (sub !== 'audit') return;

  root.querySelector('#auditQ')?.addEventListener('change', (e) => { AUDIT_FILTER.q = e.target.value.trim(); store.emit(); });
  root.querySelector('#auditResult')?.addEventListener('change', (e) => { AUDIT_FILTER.result = e.target.value; store.emit(); });
  root.querySelector('#auditAction')?.addEventListener('change', (e) => { AUDIT_FILTER.action = e.target.value; store.emit(); });

  root.querySelectorAll('[data-audit]').forEach((el) => {
    el.addEventListener('click', () => {
      const a = store.audit.find((x) => x.auditId === el.getAttribute('data-audit'));
      if (!a) return;
      openModal({
        title: `审计 ${a.auditId}`,
        body: `<dl class="kv">
          <dt>occurredAt</dt><dd class="mono">${ts(a.occurredAt)}</dd>
          <dt>requestId</dt><dd class="mono">${esc(a.requestId)}</dd>
          <dt>principalId</dt><dd class="mono">${esc(a.principalId)}</dd>
          <dt>action</dt><dd class="mono">${esc(a.action)}</dd>
          <dt>objectKey</dt><dd class="mono">${esc(a.objectKey)}</dd>
          <dt>result</dt><dd>${badge(a.result, a.result === 'ok' ? 'ok' : 'warn', 'mono')}</dd>
          <dt>detail</dt><dd>${esc(a.detail || '—')}</dd>
        </dl>
        <div class="tiny muted mt10">按 06 §3：写操作需记录人员、设备或服务身份、时间、对象、前后状态、证据与结果。</div>`,
        footer: '<button class="btn ghost" data-close>关闭</button>',
      });
    });
  });
}
