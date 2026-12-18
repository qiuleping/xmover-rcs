// 告警与事件
import {
  card, table, badge, severityBadge, notice, apiPanel, openDrawer, toast, esc, emptyState, timeline,
} from '../ui.js';

export const meta = {
  title: '告警与事件',
  group: '运营',
  subtitle: '按链路 / 设备 / 调度 / 资源 / 回传分类的告警中心与事件流；处置动作需相应权限并落审计。',
};

export const FILTER = { severity: 'all', status: 'active', category: 'all', q: '' };

const CATEGORY = {
  link: '链路', device: '设备', dispatch: '调度', resource: '资源', callback: '回传',
};
const SEV_LABEL = { critical: '严重', major: '重要', minor: '次要', info: '提示' };

function p2(n) { return String(n).padStart(2, '0'); }
function ts(d) {
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getHours())}:${p2(x.getMinutes())}`;
}
function duration(a) {
  const end = a.resolvedAt ? new Date(a.resolvedAt) : new Date();
  const m = Math.max(0, Math.round((end - new Date(a.startedAt)) / 60000));
  return m >= 60 ? `${Math.floor(m / 60)}h${m % 60}m` : `${m}m`;
}

function filtered(store) {
  return store.alarms.filter((a) => {
    if (FILTER.status !== 'all' && a.status !== FILTER.status) return false;
    if (FILTER.severity !== 'all' && a.severity !== FILTER.severity) return false;
    if (FILTER.category !== 'all' && a.category !== FILTER.category) return false;
    if (FILTER.q) {
      const hay = `${a.title} ${a.objectId} ${a.detail}`.toLowerCase();
      if (!hay.includes(FILTER.q.toLowerCase())) return false;
    }
    return true;
  });
}

function alarmDrawer(store, a) {
  const canAck = store.can('alarm.ack');
  openDrawer({
    title: a.title,
    body: `
      <div class="hstack mb10">${severityBadge(a.severity)}${badge(CATEGORY[a.category], '')}
        ${badge(a.status === 'active' ? '活动' : a.status === 'acked' ? '已确认' : a.status === 'silenced' ? '已静默' : '已恢复', a.status === 'active' ? 'danger' : a.status === 'resolved' ? 'ok' : 'warn')}
        ${badge(a.objectType, 'mono')}</div>
      ${notice(a.severity === 'critical' ? 'danger' : 'warn', '告警说明', esc(a.detail))}
      <div class="divider"></div>
      ${`<dl class="kv">
        <dt>对象</dt><dd class="mono">${esc(a.objectId)}</dd>
        <dt>开始时间</dt><dd class="mono">${ts(a.startedAt)} · 持续 ${duration(a)}</dd>
        <dt>责任人</dt><dd>${esc(a.owner || '—')}${a.ackBy ? ` · 已由 ${esc(a.ackBy)} 确认` : ''}</dd>
        <dt>影响任务</dt><dd>${a.impact.tasks.length ? a.impact.tasks.map((t) => `<a class="mono" data-go="#/tasks/${esc(t)}">${esc(t)}</a>`).join('、') : '—'}</dd>
        <dt>冻结资源</dt><dd class="mono">${esc(a.impact.resources.join(', ') || '—')}</dd>
        <dt>影响范围</dt><dd>${esc(a.impact.zones || '—')}</dd>
        <dt>建议处置</dt><dd>${esc(a.suggestion)}</dd>
      </dl>`}
      <div class="divider"></div>
      <div class="hstack" style="flex-wrap:wrap">
        <button class="btn sm ${canAck ? '' : 'disabled'}" data-ack>确认</button>
        <button class="btn sm ghost ${canAck ? '' : 'disabled'}" data-silence>静默 30 分钟</button>
        <button class="btn sm ok ${canAck ? '' : 'disabled'}" data-resolve>标记已恢复</button>
        ${a.impact.resources.length ? `<button class="btn sm danger" data-freeze-res>冻结受影响通道</button>` : ''}
        ${a.objectType === 'vehicle' ? '<button class="btn sm" data-takeover>发起人工接管</button>' : ''}
        <button class="btn sm ghost" data-go="${esc(a.link)}">前往处置</button>
      </div>
      <div class="tiny muted-2 mt10">确认/静默/恢复、冻结与接管均需写审计（人员、时间、对象、结果）；原型不落库。</div>`,
    onMount: (wrap) => {
      wrap.querySelectorAll('[data-go]').forEach((b) => b.addEventListener('click', () => {
        store.navigate(b.getAttribute('data-go')); wrap.remove();
      }));
      const guard = () => {
        if (!store.can('alarm.ack')) { toast('403', '当前角色无 alarm.ack 权限', 'danger'); return false; }
        return true;
      };
      wrap.querySelector('[data-ack]')?.addEventListener('click', () => {
        if (!guard()) return;
        store.ackAlarm(a.alarmId); wrap.remove(); toast('已确认', a.alarmId, 'ok');
      });
      wrap.querySelector('[data-silence]')?.addEventListener('click', () => {
        if (!guard()) return;
        store.silenceAlarm(a.alarmId, 30); wrap.remove(); toast('已静默 30 分钟', '到期后重新提醒', 'warn');
      });
      wrap.querySelector('[data-resolve]')?.addEventListener('click', () => {
        if (!guard()) return;
        store.resolveAlarm(a.alarmId); wrap.remove(); toast('已标记恢复', '需连续有效观测才解除资源冻结', 'ok');
      });
      wrap.querySelector('[data-freeze-res]')?.addEventListener('click', () => {
        if (!store.can('fleet.control')) { toast('403', '当前角色无 fleet.control 权限', 'danger'); return; }
        const resId = a.impact.resources[0];
        store.freezeResource(resId, `由告警 ${a.alarmId} 发起冻结`);
        wrap.remove();
        toast('已冻结受影响通道', `${resId} · 容量保留，等待现场证据`, 'warn');
      });
      wrap.querySelector('[data-takeover]')?.addEventListener('click', () => {
        if (!store.can('takeover.request')) { toast('403', '当前角色无 takeover.request 权限', 'danger'); return; }
        const tk = store.startTakeover({
          scopeType: 'vehicle', scopeId: a.objectId, reason: a.title,
          taskId: a.impact.tasks[0] || null,
        });
        wrap.remove();
        toast('接管已发起', `${tk.takeoverId} · PREPARED`, 'warn');
        store.navigate(`#/takeover/${tk.takeoverId}`);
      });
    },
  });
}

export function render(store) {
  const rows = filtered(store);
  const active = store.alarms.filter((a) => a.status === 'active');
  const count = (sev) => active.filter((a) => a.severity === sev).length;

  const chips = [
    { key: 'all', label: '全部级别' },
    { key: 'critical', label: '严重' },
    { key: 'major', label: '重要' },
    { key: 'minor', label: '次要' },
  ];

  return `
  <div class="page-head">
    <div>
      <h1>告警与事件</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <button class="btn ghost" data-go="#/fleet/facilities">设施状态</button>
      <button class="btn" data-go="#/wms">回传积压</button>
    </div>
  </div>

  <div class="grid kpi section">
    <div class="card kpi-card"><div class="label">活动告警</div><div class="value" style="color:#fca5a5">${active.length}</div><div class="foot">未确认 / 未恢复</div></div>
    <div class="card kpi-card"><div class="label">严重</div><div class="value">${count('critical')}</div><div class="foot">需立即处置</div></div>
    <div class="card kpi-card"><div class="label">重要</div><div class="value">${count('major')}</div><div class="foot">影响单域或单设备组</div></div>
    <div class="card kpi-card"><div class="label">已确认</div><div class="value">${store.alarms.filter((a) => a.status === 'acked').length}</div><div class="foot">仍可能需要恢复动作</div></div>
  </div>

  ${card({
    title: '告警列表',
    hint: '按严重度与时间排序',
    flush: true,
    body: `<div class="toolbar">
      ${chips.map((ch) => `<button class="chip clickable ${FILTER.severity === ch.key ? 'active' : ''}" data-sev="${ch.key}">${esc(ch.label)}</button>`).join('')}
      <select id="alarmStatus" style="width:130px">
        ${[['active', '活动'], ['acked', '已确认'], ['silenced', '已静默'], ['resolved', '已恢复'], ['all', '全部状态']].map(([v, l]) => `<option value="${v}" ${FILTER.status === v ? 'selected' : ''}>${l}</option>`).join('')}
      </select>
      <select id="alarmCat" style="width:130px">
        <option value="all">全部类别</option>
        ${Object.entries(CATEGORY).map(([k, v]) => `<option value="${k}" ${FILTER.category === k ? 'selected' : ''}>${v}</option>`).join('')}
      </select>
      <div class="search grow"><input id="alarmQ" type="search" placeholder="搜索对象 / 标题" value="${esc(FILTER.q)}"></div>
      <span class="tiny muted-2">${rows.length} 条</span>
    </div>
    ${table({
      columns: [
        { label: '级别', width: '76px', render: (a) => severityBadge(a.severity) },
        { label: '告警', width: 'auto', render: (a) => `<div class="small strong">${esc(a.title)}</div><div class="sub">${esc(a.detail)}</div>` },
        { label: '对象', width: '150px', render: (a) => `<span class="mono tiny">${esc(a.objectId)}</span><div class="sub">${esc(CATEGORY[a.category])}</div>` },
        { label: '开始', width: '96px', render: (a) => `<span class="tiny mono">${ts(a.startedAt)}</span>` },
        { label: '持续', width: '70px', cls: 'num', render: (a) => `<span class="mono tiny">${duration(a)}</span>` },
        { label: '状态', width: '86px', render: (a) => badge(a.status === 'active' ? '活动' : a.status === 'acked' ? '已确认' : a.status === 'silenced' ? '已静默' : '已恢复', a.status === 'active' ? 'danger' : a.status === 'resolved' ? 'ok' : 'warn') },
        { label: '责任人', width: '92px', render: (a) => `<span class="tiny">${esc(a.owner || '—')}</span>` },
        { label: '', width: '66px', render: (a) => `<button class="btn sm ghost" data-alarm="${esc(a.alarmId)}">处置</button>` },
      ],
      rows,
      empty: '没有符合条件的告警',
      emptyDesc: '切换状态或级别筛选；空态时应显示最近一次链路健康检查时间',
    })}
  `})}

  <div class="grid side section mt14">
    ${card({
    title: '事件流',
    hint: '原型内操作与模拟系统事件',
    body: store.events.length ? timeline(store.events.slice(0, 12).map((e) => ({
      title: esc(e.title),
      time: ts(e.at),
      desc: `${esc(e.desc)} <span class="tag-${e.tone === 'danger' ? 'none' : e.tone === 'warn' ? 'doc' : 'exist'}">· ${esc(e.kind)}</span>`,
      tone: e.tone === 'danger' ? 'danger' : e.tone === 'warn' ? 'warn' : e.tone === 'ok' ? 'ok' : 'info',
    }))) : emptyState('暂无事件', '操作任务、发布或接管后会产生事件'),
  })}
    <div class="vstack" style="gap:12px">
      ${card({
    title: '告警分级与观测窗',
    hint: '06 §3',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
      <li>失联预警默认取约定上报周期的 3 倍作为观测窗，站点可配置</li>
      <li>硬门禁使用与供应商联调通过的状态有效期，过期即冻结派发</li>
      <li>解除资源冻结除告警恢复外还需确认物理状态</li>
      <li>指标使用有限标签（站点/设备类型/区域/原因）；具体 ID 落结构化日志</li>
    </ul>`,
  })}
      ${card({
    title: '规则与观测窗（只读）',
    hint: '06 §3 · 规则引擎不在本期',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '规则', render: (r) => `<span class="mono tiny">${esc(r.code)}</span>` },
        { label: '阈值 / 观测窗', render: (r) => `<span class="tiny">${esc(r.rule)}</span>` },
        { label: '动作', render: (r) => `<span class="tiny">${esc(r.action)}</span>` },
      ],
      rows: [
        { code: 'LINK_DOWN', rule: '网关连续 3×上报周期无样本（默认 90s）', action: '链路告警；受影响设备派发门禁关闭' },
        { code: 'STATE_STALE', rule: '快照超过有效期（车型配置）', action: '冻结派发；恢复需连续有效观测 + 物理确认' },
        { code: 'OUTBOX_BACKLOG', rule: '单目的端 pending>5 或 oldest>60s', action: '回传告警；可跳回传处置' },
        { code: 'RESOURCE_UNKNOWN', rule: '授权 UNKNOWN 持续 >2min', action: '资源告警；容量保留不释放' },
      ],
    }),
  })}
      ${card({
    title: '当前能力边界',
    body: notice('warn', '无告警服务', '仓库内无告警聚合与订阅服务；运维只读接口仅有链路健康、回传积压、诊断样本与审计。规则阈值、去重、静默到期、责任人轮值与升级路径均属待建。'),
  })}
    </div>
  </div>

  <div class="section mt14">${apiPanel([
    { path: 'GET /api/v1/sites/{siteId}/ops/status', status: 'existing', note: '现有：依赖可达性与业务健康，可作为链路类告警的数据源' },
    { path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', status: 'existing', note: '现有：回传积压可作为回传类告警的数据源' },
    { path: 'GET /api/v1/sites/{siteId}/ops/diagnostics', status: 'existing', note: '现有：诊断样本，带 incomplete 标记' },
    { path: 'gRPC OpsStatus.QueryAuditLog', status: 'existing', note: '经 /ops/audit 查询；确认/静默动作的审计可复用 RecordAudit' },
    { path: 'GET /alarms · POST /alarms/{id}/ack', status: 'none', note: '无告警实体、规则、订阅与处置接口' },
  ])}</div>`;
}

export function mount(root, store) {
  root.querySelectorAll('[data-sev]').forEach((el) => {
    el.addEventListener('click', () => { FILTER.severity = el.getAttribute('data-sev'); store.emit(); });
  });
  root.querySelector('#alarmStatus')?.addEventListener('change', (e) => { FILTER.status = e.target.value; store.emit(); });
  root.querySelector('#alarmCat')?.addEventListener('change', (e) => { FILTER.category = e.target.value; store.emit(); });
  root.querySelector('#alarmQ')?.addEventListener('change', (e) => { FILTER.q = e.target.value.trim(); store.emit(); });

  root.querySelectorAll('[data-alarm]').forEach((el) => {
    el.addEventListener('click', () => {
      const a = store.alarm(el.getAttribute('data-alarm'));
      if (a) alarmDrawer(store, a);
    });
  });
}
