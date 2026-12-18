// 系统与权限
import {
  card, table, badge, kv, notice, apiPanel, esc, toast, openModal,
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
    hint: '06 §2',
    body: `<div class="grid two">
      ${kv([
      ['生产模式', badge(store.site.productionMode, 'ok', 'mono')],
      ['站点派发代次', `<span class="mono">${store.site.dispatchEpoch}</span>`],
      ['激活版本', `<span class="mono">${esc(store.site.activeActivationId)}</span>`],
    ])}
      ${kv([
      ['PG 主库', badge('PRIMARY · 同步复制正常', 'ok')],
      ['备库延迟', '<span class="mono">0.4 s</span>'],
      ['VIP 持有', '<span class="mono">node-a</span>'],
      ['隔离证据', badge('已确认', 'ok')],
    ])}
      </div>
      <div class="divider"></div>
      <div class="hstack tiny muted">其他模式：${badge('STANDBY', '', 'mono')} ${badge('RECONCILING', 'warn', 'mono')} ${badge('ACTIVE_SYNC', 'ok', 'mono')} ${badge('WRITE_PAUSED', 'danger', 'mono')} ${badge('ACTIVE_DEGRADED', 'warn', 'mono')}
        <span class="muted-2">· 降级主用需值班人员授权并绑定时间与范围</span></div>`,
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
      <div class="wrap-gap">${r.perms.slice(0, 8).map((p) => `<span class="chip mono" style="font-size:10px">${esc(p)}</span>`).join('')}${r.perms.length > 8 ? `<span class="chip tiny">+${r.perms.length - 8}</span>` : ''}</div>`,
  })).join('')}
  </div>

  <div class="section">${apiPanel([
    { path: 'Bearer 令牌（admin token → siteId）', status: 'existing', note: '现有：rcs-api 管理/运维路由；令牌站点与路径站点必须一致，越权落审计' },
    { path: 'gRPC 调用方角色（证书 Subject.OU）', status: 'grpc', note: '现有：wms / map / robot / periph 四类服务角色' },
    { path: 'GET /users · /roles · /permissions', status: 'none', note: '无人员账号体系、无角色与权限接口' },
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
  <div id="sysBox">${tab === 'rbac' ? rbacTab(store) : tab === 'audit' ? auditTab(store) : tab === 'retention' ? retentionTab(store) : servicesTab(store)}</div>`;
}

export function mount(root, store, params) {
  if ((params.sub || 'services') !== 'audit') return;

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
