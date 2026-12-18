// WMS 接入与回传：对接自检、回传处置、接入配置
import {
  card, table, badge, notice, apiPanel, jsonBlock, esc, outcomeBadge, toast,
  openDrawer, openModal, confirmDialog, emptyState,
} from '../ui.js';
import { WMS_SAMPLES, WMS_ERRORS } from '../mock.js';

export const meta = {
  title: 'WMS 接入与回传',
  group: '运营',
  subtitle: 'V2.13 五条入站路由、两条回传通道、回传处置与接入配置；报文按现有 rcs-api 实现展示。',
};

const ROUTES = [
  { path: '/ep/rcs/v2.0/task', name: '发布任务', must: '必须', internal: 'SubmitTask（Data.Tasks → program.actions）', sample: 'publish' },
  { path: '/ep/rcs/v2.0/task/cancel', name: '取消任务', must: '必须', internal: 'ControlTask(CANCEL, WAIT_ONLY)', sample: 'cancel' },
  { path: '/ep/rcs/v2.0/task/status', name: '状态查询', must: '联调基线', internal: 'GetTask → wmsStatus 投影', sample: 'status' },
  { path: '/ep/rcs/v2.0/task/priority', name: '调整优先级', must: '可选', internal: 'ControlTask(CHANGE_PRIORITY, WAIT_ONLY)', sample: 'priority' },
  { path: '/ep/rcs/v2.0/task/clear', name: '强制清除', must: '可选·慎用', internal: 'ControlTask(ARCHIVE)，仅终态', sample: 'clear' },
];

const OUTBOUND = [
  { path: '/external/v2.0/task/status', name: '任务状态反馈', must: '必须', internal: 'CallbackOutbox statusChanged → ClaimEvents → RecordDelivery', sample: 'callback' },
  { path: '/external/v2.0/resource/ctrl', name: '资源控制', must: '可选', internal: 'resourceControl 事件（库位 free/occupied/lock/release）', sample: 'resource' },
];

function p2(n) { return String(n).padStart(2, '0'); }
function ts(d) {
  if (!d) return '—';
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getHours())}:${p2(x.getMinutes())}:${p2(x.getSeconds())}`;
}

function sampleCard(key) {
  const s = WMS_SAMPLES[key];
  return `<div class="hstack mb10">
      ${badge(s.status, s.status.startsWith('现有') ? 'ok' : 'warn')}
      <span class="small muted">${esc(s.path)}</span>
    </div>
    ${jsonBlock(s.body, { label: '报文示例（字段与现有实现一致）', method: s.method })}
    <div class="tiny muted-2 mt6">示例中的点位别名 PICK-01 / CONV-02 需在发布版本的 externalStations 中登记；未登记时任务返回业务拒绝。</div>`;
}

// ---------------- 概览 ----------------
function overviewTab(store, wmsTab) {
  const ok = store.wmsClients.reduce((n, c) => n + c.routes.publish.ok + c.routes.status.ok, 0);
  const fail = store.wmsClients.reduce((n, c) => n + c.routes.publish.fail + c.routes.status.fail, 0);
  const successRate = ((ok / (ok + fail)) * 100).toFixed(1);
  const sampleTabs = [
    ...ROUTES.map((r) => ({ key: r.sample, label: r.name })),
    { key: 'callback', label: '状态反馈' },
    { key: 'resource', label: '资源控制' },
  ];

  return `
  ${store.outbox.totalReview > 0 ? notice('warn', '存在待修复回传事件', '按 09 §4：失败早期事件未处置时不越过其发送后续状态；到「回传处置」页查看原始报文、单条重投或标记已处理。') : ''}
  <div class="grid side section mt14">
    <div class="vstack" style="gap:12px">
      ${card({
    title: '入站路由（WMS → RCS）',
    hint: '全部 POST · PascalCase',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '路径', render: (r) => `<span class="mono">${esc(r.path)}</span>` },
        { label: '能力', render: (r) => esc(r.name) },
        { label: '等级', render: (r) => badge(r.must, r.must === '必须' ? 'ok' : '') },
        { label: '内部调用', render: (r) => `<span class="small muted">${esc(r.internal)}</span>` },
        { label: '', render: (r) => `<button class="btn sm ghost" data-sample="${r.sample}">报文</button>` },
      ],
      rows: ROUTES,
    }),
  })}
      ${card({
    title: '回传通道（RCS → WMS）',
    hint: 'Outbox 租约 + 业务确认',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '路径', render: (r) => `<span class="mono">${esc(r.path)}</span>` },
        { label: '能力', render: (r) => esc(r.name) },
        { label: '等级', render: (r) => badge(r.must, r.must === '必须' ? 'ok' : '') },
        { label: '', render: (r) => `<button class="btn sm ghost" data-sample="${r.sample}">报文</button>` },
      ],
      rows: OUTBOUND,
    }),
  })}

      ${card({
    title: '报文样例',
    hint: '点击路由或页签切换',
    right: `<span class="tiny muted-2">${esc(WMS_SAMPLES[wmsTab].path)}</span>`,
    body: `<div class="tabs">${sampleTabs.map((t) => `<button class="tab ${t.key === wmsTab ? 'active' : ''}" data-sample="${t.key}">${esc(t.label)}</button>`).join('')}</div>
          <div id="sampleBox">${sampleCard(wmsTab)}</div>`,
  })}
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
    title: '回传积压（OutboxBacklogReply）',
    hint: '按目的端分别限额',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: 'destinationId', render: (d) => `<span class="mono">${esc(d.destinationId)}</span>` },
        { label: '未确认', cls: 'num', render: (d) => d.pending },
        { label: '待修复', cls: 'num', render: (d) => (d.review ? `<span style="color:var(--danger)">${d.review}</span>` : '0') },
        { label: '最老', cls: 'num', render: (d) => `${Math.round(d.oldestAgeMs / 1000)}s` },
      ],
      rows: store.outbox.destinations,
    }),
  })}
      ${card({
    title: '回调事件流',
    hint: '同一 ReqId 续投',
    flush: true,
    right: '<button class="btn sm ghost" data-go="#/wms/outbox">回传处置</button>',
    body: table({
      compact: true,
      columns: [
        { label: '事件', render: (c) => `<span class="mono tiny">${esc(c.eventId)}</span><div class="sub">${esc(c.type)}</div>` },
        { label: '任务', render: (c) => `<a class="mono tiny nowrap" data-go="#/tasks/${esc(c.taskId)}">${esc(c.externalTaskId)}</a>` },
        { label: '投递', render: (c) => outcomeBadge(c.state) },
        { label: '回执', render: (c) => `<span class="tiny">${esc(c.sandbox)}</span>` },
        { label: '时间', render: (c) => `<span class="tiny mono">${ts(c.at)}</span>` },
      ],
      rows: store.callbackFeed.slice(0, 8),
    }),
  })}
      ${card({
    title: '客户端登记',
    hint: 'ClientId → sourceId / 回传目的端',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: 'ClientId', render: (c) => `<span class="mono">${esc(c.clientId)}</span>` },
        { label: '来源', render: (c) => `<span class="mono tiny">${esc(c.sourceId)}</span>` },
        { label: '发布成功/失败', cls: 'num', render: (c) => `${c.routes.publish.ok} / ${c.routes.publish.fail}` },
        { label: '最近', render: (c) => `<span class="tiny mono">${ts(c.routes.publish.lastAt)}</span>` },
      ],
      rows: store.wmsClients,
    }),
  })}
    </div>
  </div>

  <div class="grid two section">
    ${card({
    title: '错误码与 HTTP 映射',
    hint: 'rcs-api handler.go 现有实现',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: 'ErrorCode', cls: 'num', render: (e) => `<span class="mono">${e.code}</span>` },
        { label: '常量', render: (e) => `<span class="mono tiny">${esc(e.name)}</span>` },
        { label: '含义', render: (e) => esc(e.desc) },
        { label: 'HTTP / 信封', render: (e) => `<span class="tiny">${esc(e.http)}</span>` },
      ],
      rows: WMS_ERRORS,
    }),
  })}
    ${card({
    title: '幂等与验收要点',
    hint: '09 §2 / §5',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
        <li>发布以 <span class="mono">siteId + sourceId + Data.Id</span> 幂等；同键同参返回原任务，异参返回 <span class="mono">IDEMPOTENCY_CONFLICT</span></li>
        <li>取消 / 清除 / 改优先级以 <span class="mono">siteId + sourceId + 路由 + ReqId</span> 派生 operationId</li>
        <li>回调 HTTP 成功且 <span class="mono">IsSuccess:true</span> 才登记送达；否则按站点错误映射重试或转待修复</li>
        <li>Data.Tasks 只受理一条任务，按原顺序执行；跨站点与其他来源查询被拒</li>
        <li>none 优先级保持 wait；改回可执行优先级后重新参与调度</li>
      </ul>`,
  })}
  </div>`;
}

// ---------------- 回传处置 ----------------
function outboxTab(store) {
  const canRetry = store.can('outbox.retry');
  return `
  ${notice('warn', '处置口径（Q9）', '重投必须填写原因、二次确认并写审计；沿用原 <span class="mono">ReqId</span> 与业务快照（ReqTime 不变），WMS 以 ClientId+ReqId 去重。标记已处理不等于补发，仅关闭人工对账项。')}
  ${card({
    title: '回传事件与原始报文',
    hint: `${store.outboxEvents.length} 条 · 字段对齐 CallbackOutbox`,
    flush: true,
    right: '<span class="tiny muted-2">状态：DELIVERED / RETRY_SCHEDULED / NEEDS_REVIEW / HANDLED</span>',
    body: table({
      columns: [
        { label: 'eventId / 类型', width: '160px', render: (e) => `<span class="mono tiny">${esc(e.eventId)}</span><div class="sub">${esc(e.type)}</div>` },
        { label: '目的端 / 任务', width: '180px', render: (e) => `<span class="mono tiny">${esc(e.destinationId)}</span><div class="sub mono">${esc(e.externalTaskId)}</div>` },
        { label: '状态', width: '136px', render: (e) => outcomeBadge(e.state) },
        { label: 'attempt', cls: 'num', width: '62px', render: (e) => e.attempt },
        { label: '下次重试', width: '96px', render: (e) => (e.nextRetryAt ? `<span class="tiny mono">${ts(e.nextRetryAt)}</span>` : '<span class="muted-2">—</span>') },
        { label: '最后一次回执', render: (e) => `<span class="tiny">${e.httpStatus ? `HTTP ${e.httpStatus}` : '—'}${e.error ? ` · ${esc(e.error)}` : ''}</span>` },
        { label: '操作', width: '230px', render: (e) => `<div class="hstack">
          <button class="btn sm ghost" data-raw="${esc(e.eventId)}">原始报文</button>
          ${e.state !== 'DELIVERED' && e.state !== 'HANDLED' && canRetry ? `<button class="btn sm" data-retry="${esc(e.eventId)}">重投</button>` : ''}
          ${e.state !== 'DELIVERED' && e.state !== 'HANDLED' && canRetry ? `<button class="btn sm ghost" data-handled="${esc(e.eventId)}">标记已处理</button>` : ''}
        </div>` },
      ],
      rows: store.outboxEvents,
      empty: '暂无回传事件',
      emptyDesc: '任务状态变化后由 Outbox 工作者产生事件',
    }),
  })}`;
}

function openRaw(store, e) {
  openModal({
    title: `原始报文 · ${e.eventId}`,
    wide: true,
    body: `${notice('', '原始报文不可编辑', '重投复用同一报文与 ReqId；如业务需要变更内容，应产生新事件而不是改历史报文。')}
      ${jsonBlock(e.payload, { label: `POST ${e.destinationId} /external/v2.0/task/status`, method: 'RCS → WMS' })}
      <div class="grid two mt10">
        ${jsonBlock({ eventId: e.eventId, state: e.state, attempt: e.attempt, httpStatus: e.httpStatus, error: e.error, reqId: e.reqId, reqTime: e.reqTime }, { label: '投递元数据（Outbox）' })}
        ${jsonBlock({ message: '重投沿用原 ReqId；WMS 以 ClientId+ReqId 去重', reqId: e.reqId, reqTimeUnchanged: true }, { label: '重投约束' })}
      </div>`,
    footer: '<button class="btn ghost" data-close>关闭</button>',
  });
}

function openRetry(store, e) {
  openModal({
    title: `重投回传 · ${e.eventId}`,
    body: `${notice('warn', '重投影响', `沿用原 ReqId <span class="mono">${esc(e.reqId)}</span> 与 ReqTime；WMS 侧按幂等键去重。原因将写入审计。`)}
      <div class="field mt10"><label>重投原因（必填，写审计）</label>
        <textarea id="retryReason" rows="3">WMS 网关已恢复；核对业务时间窗后人工重投</textarea></div>
      <div class="field"><label>权限</label><input value="outbox.retry（运维 / 管理员）" disabled></div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" id="retryOk">确认重投</button>',
    onMount: (wrap) => {
      wrap.querySelector('#retryOk').addEventListener('click', () => {
        const reason = wrap.querySelector('#retryReason').value.trim();
        if (!reason) { toast('原因必填', '重投必须填写原因', 'danger'); return; }
        if (!store.can('outbox.retry')) { toast('403', '当前角色无 outbox.retry 权限', 'danger'); return; }
        store.retryOutbox(e.eventId, reason);
        wrap.remove();
        toast('已重投', `${e.eventId} · attempt=${e.attempt} · 原 ReqId 不变`, 'ok');
      });
    },
  });
}

function openHandled(store, e) {
  openModal({
    title: `标记已处理 · ${e.eventId}`,
    body: `${notice('', '标记已处理的含义', '仅关闭人工对账项并保留原始报文与投递记录；不会向 WMS 补发。若需补发请使用「重投」。')}
      <div class="field mt10"><label>处理说明（必填）</label>
        <textarea id="handledNote" rows="3">WMS 侧确认该状态已被后续事件覆盖，无需补发</textarea></div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" id="handledOk">确认已处理</button>',
    onMount: (wrap) => {
      wrap.querySelector('#handledOk').addEventListener('click', () => {
        const note = wrap.querySelector('#handledNote').value.trim();
        if (!note) { toast('说明必填', '请填写处理说明', 'danger'); return; }
        if (!store.can('outbox.retry')) { toast('403', '当前角色无 outbox.retry 权限', 'danger'); return; }
        store.markOutboxHandled(e.eventId, note);
        wrap.remove();
        toast('已标记处理', '保留原始报文供对账', 'ok');
      });
    },
  });
}

// ---------------- 接入配置 ----------------
function configTab(store) {
  return `
  ${notice('', '只读配置', '来源绑定、时区、错误码映射、回调端点、去重保留期与可选功能开关（09 §2/§5）。变更需走配置发布并写审计；编辑接口本期不做。')}
  <div class="section mt14" style="display:grid;grid-template-columns:repeat(auto-fit,minmax(420px,1fr));gap:12px">
    ${store.wmsConfig.map((c) => card({
    title: c.name,
    hint: `<span class="mono">${esc(c.clientId)}</span> → ${esc(c.sourceId)}`,
    body: `${kvRows([
      ['来源地址绑定', `<span class="mono">${esc(c.sourceAddress)}</span>`],
      ['时区', esc(c.timezone)],
      ['回调端点', `<span class="mono tiny">${esc(c.callbackEndpoint)}</span>`],
      ['去重保留期', `${c.dedupeRetentionDays} 天`],
      ['错误码映射', `<span class="tiny">${esc(c.errorCodeMapping)}</span>`],
    ])}
      <div class="divider"></div>
      <div class="section-title">可选功能开关</div>
      <div class="wrap-gap">
        ${[['priority', '/task/priority'], ['clear', '/task/clear'], ['resourceControl', '资源控制'], ['subscribeStatus', '状态订阅'], ['subscribeHeartbeat', '心跳订阅']]
    .map(([k, label]) => badge(`${label}：${c.features[k] ? '启用' : '未启用'}`, c.features[k] ? 'ok' : '', 'mono')).join('')}
      </div>
      <div class="tiny muted mt10">ErrorCode=6（功能未启用）时，可在此自查对应开关；关闭的开关不产生入站处理。</div>`,
  })).join('')}
  </div>`;
}

function kvRows(rows) {
  return `<dl class="kv">${rows.map(([k, v]) => `<dt>${esc(k)}</dt><dd>${v == null || v === '' ? '<span class="muted-2">—</span>' : v}</dd>`).join('')}</dl>`;
}

export function render(store, params) {
  const tab = (params && params.sub) || store.view.wmsTab || 'overview';
  store.view.wmsTab = tab;
  const wmsTab = store.view.wmsSample || 'publish';
  const ok = store.wmsClients.reduce((n, c) => n + c.routes.publish.ok + c.routes.status.ok, 0);
  const fail = store.wmsClients.reduce((n, c) => n + c.routes.publish.fail + c.routes.status.fail, 0);
  const successRate = ((ok / (ok + fail)) * 100).toFixed(1);

  const body = tab === 'outbox' ? outboxTab(store) : tab === 'config' ? configTab(store) : overviewTab(store, wmsTab);

  return `
  <div class="page-head">
    <div>
      <h1>WMS 接入与回传</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <button class="btn" data-go="#/tasks">任务列表</button>
      <button class="btn primary" id="openSubmit">模拟发布任务</button>
    </div>
  </div>

  <div class="grid kpi section">
    <div class="card kpi-card"><div class="label">入站成功率</div><div class="value" style="color:#86efac">${successRate}<small>%</small></div><div class="foot">publish + status 两类路由</div></div>
    <div class="card kpi-card clickable" data-go="#/wms/outbox"><div class="label">回传未确认</div><div class="value" style="color:#fcd34d">${store.outbox.totalPending}</div><div class="foot">最老 ${Math.round(store.outbox.oldestAgeMs / 1000)}s</div></div>
    <div class="card kpi-card clickable" data-go="#/wms/outbox"><div class="label">待修复</div><div class="value" style="color:#fca5a5">${store.outbox.totalReview}</div><div class="foot">超重试上限，任务仍可查</div></div>
    <div class="card kpi-card"><div class="label">登记客户端</div><div class="value">${store.wmsClients.length}</div><div class="foot">ClientId 与 sourceId 绑定</div></div>
  </div>

  <div class="tabs">
    <button class="tab ${tab === 'overview' ? 'active' : ''}" data-go="#/wms">对接概览</button>
    <button class="tab ${tab === 'outbox' ? 'active' : ''}" data-go="#/wms/outbox">回传处置（${store.outboxEvents.filter((e) => e.state !== 'DELIVERED').length}）</button>
    <button class="tab ${tab === 'config' ? 'active' : ''}" data-go="#/wms/config">接入配置</button>
  </div>

  <div id="wmsBox">${body}</div>

  <div class="section mt14">${apiPanel([
    { path: 'POST /ep/rcs/v2.0/task · /cancel · /status · /priority · /clear', status: 'existing', note: '现有：internal/api/handler.go 五条路由（严格 PascalCase 信封校验）' },
    { path: 'WMS /external/v2.0/task/status · /resource/ctrl', status: 'existing', note: '现有：Outbox 工作者投递；模拟接收端见 simulator/wmsserver.go' },
    { path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', status: 'existing', note: '现有：回传积压与待修复统计（聚合值，无事件明细）' },
    { path: '入站路由调用明细 / 成功率', status: 'none', note: '无按路由与来源的调用统计接口；本页为模拟数据' },
    { path: 'GET /outbox/events?destinationId=&state=', status: 'none', note: '无事件级查询；核心只有 ClaimEvents/RecordDelivery 给工作者' },
    { path: 'POST /outbox/{eventId}/retry · /review', status: 'none', note: '无人工重投/标记处理接口；建议核心新增并保持原 ReqId，写审计' },
    { path: 'WMS 接入配置（来源绑定 / 可选开关）', status: 'none', note: '配置目前只有 RCS_WMS_CLIENT_ID；来源地址、回调端点、可选开关无读取接口' },
  ])}</div>`;
}

export function mount(root, store) {
  root.querySelectorAll('[data-sample]').forEach((el) => {
    el.addEventListener('click', () => {
      const key = el.getAttribute('data-sample');
      store.view.wmsSample = key;
      root.querySelectorAll('[data-sample]').forEach((x) => x.classList.toggle('active', x === el));
      const box = root.querySelector('#sampleBox');
      if (box) box.innerHTML = sampleCard(key);
    });
  });
  root.querySelector('#openSubmit')?.addEventListener('click', () => store.navigate('#/tasks'));

  root.querySelectorAll('[data-raw]').forEach((el) => {
    el.addEventListener('click', () => {
      const e = store.outboxEvent(el.getAttribute('data-raw'));
      if (e) openRaw(store, e);
    });
  });
  root.querySelectorAll('[data-retry]').forEach((el) => {
    el.addEventListener('click', () => {
      const e = store.outboxEvent(el.getAttribute('data-retry'));
      if (e) openRetry(store, e);
    });
  });
  root.querySelectorAll('[data-handled]').forEach((el) => {
    el.addEventListener('click', () => {
      const e = store.outboxEvent(el.getAttribute('data-handled'));
      if (e) openHandled(store, e);
    });
  });
}
