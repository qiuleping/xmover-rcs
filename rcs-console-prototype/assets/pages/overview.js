// 总览 · 实时态势
import {
  card, table, badge, notice, flow, timeline, apiPanel, openDrawer, esc, emptyState,
} from '../ui.js';
import { renderSiteMap } from '../map.js';

export const meta = {
  title: '总览 · 实时态势',
  group: '态势',
  subtitle: '站点调度域、车辆与设施、任务与告警的一屏态势；数值口径对齐 OpsStatus.GetBusinessHealth。',
};

export function render(store) {
  const online = store.vehicles.filter((v) => v.agvState !== 'offline').length;
  const reconciling = store.tasks.filter((t) => t.state === 'TASK_RECONCILING').length;
  const activeAlarms = store.alarms.filter((a) => a.status === 'active');
  const activeTakeover = store.activeTakeover();

  const frozenResources = store.resources.filter((r) => r.frozen).length;
  const stuck = store.stuckHandoffs();
  const kpi = [
    { label: '活动任务', value: store.health.activeTasks, foot: '非终态任务数（activeTasks）', tone: '', go: '#/tasks' },
    { label: '等待中', value: store.health.waitingTasks, foot: '依赖 / 待调度 / none 暂缓', tone: 'warn', go: '#/tasks' },
    { label: '执行中', value: store.health.runningTasks, foot: '含等待资源的步骤', tone: 'ok', go: '#/tasks' },
    { label: '待对账 / 失败', value: `${reconciling + store.health.failedTasks}`, foot: `对账 ${reconciling} · 失败 ${store.health.failedTasks}`, tone: 'danger', go: '#/tasks' },
    { label: '冻结资源', value: frozenResources, foot: `授权五态见资源与交通 · 容量保留`, tone: 'warn', go: '#/fleet/resources' },
    { label: '卡住交接', value: stuck.length, foot: 'PREPARED / TRANSFERRING / RECONCILING', tone: 'danger', go: '#/fleet/resources?focus=handoff' },
    { label: '在线车辆', value: `${online}/${store.vehicles.length}`, foot: `手动 ${store.vehicles.filter((v) => v.mode === 'MANUAL').length} · 过期状态 ${store.vehicles.filter((v) => v.stale).length}`, tone: '', go: '#/fleet/vehicles' },
    { label: '回传未确认', value: store.outbox.totalPending, foot: `待修复 ${store.outbox.totalReview} · 最老 ${Math.round(store.outbox.oldestAgeMs / 1000)}s`, tone: 'warn', go: '#/wms/outbox' },
    { label: '激活版本', value: `<span class="mono" style="font-size:13px" title="${esc(store.site.activeActivationId)}">ACT-…${esc(store.site.activeActivationId.slice(-4))}</span>`, foot: `state=${store.health.activationState}`, tone: 'ok', go: '#/maps' },
  ];

  const domains = table({
    compact: true,
    columns: [
      { label: '调度域', render: (d) => `<span class="mono">${esc(d.domainId)}</span> <span class="tiny muted">${esc(d.name)}</span>` },
      { label: '状态', render: (d) => (d.state === 'active' ? badge('active', 'ok') : badge('frozen', 'danger')) },
      { label: '排空', render: (d) => badge(d.drainState, d.drainState === 'OPEN' ? 'ok' : d.drainState === 'DRAINING' ? 'warn' : 'danger', 'mono') },
      { label: '车辆', cls: 'num', render: (d) => d.vehicles },
      { label: '等待任务', cls: 'num', render: (d) => d.waitingTasks },
    ],
    rows: store.domains,
    rowAttr: (d) => `class="clickable" data-go="#/fleet/resources?domain=${esc(d.domainId)}"`,
  });

  const deps = table({
    compact: true,
    columns: [
      { label: '依赖', render: (d) => `<span class="mono">${esc(d.name)}</span>` },
      { label: '链路', render: (d) => (d.reachable ? badge('可达', 'ok') : badge('失联', 'danger')) },
      { label: '时延', cls: 'num', render: (d) => `${d.latencyMs} ms` },
    ],
    rows: store.dependencies,
  });

  const outbox = table({
    compact: true,
    columns: [
      { label: '目的端', render: (d) => `<span class="mono">${esc(d.destinationId)}</span>` },
      { label: '未确认', cls: 'num', render: (d) => d.pending },
      { label: '待修复', cls: 'num', render: (d) => (d.review ? `<span style="color:var(--danger)">${d.review}</span>` : '0') },
      { label: '最老', cls: 'num', render: (d) => `${Math.round(d.oldestAgeMs / 1000)}s` },
    ],
    rows: store.outbox.destinations,
  });

  const alarmRows = activeAlarms.slice(0, 4).map((a) => `
    <div class="vstack" style="gap:5px;border-bottom:1px solid var(--line-soft);padding:8px 0">
      <div class="hstack" style="gap:6px">
        ${badge(a.severity === 'critical' ? '严重' : a.severity === 'major' ? '重要' : '次要', a.severity === 'critical' ? 'danger' : a.severity === 'major' ? 'warn' : 'info')}
        <span class="small strong">${esc(a.title)}</span>
      </div>
      <div class="tiny muted">${esc(a.detail)}</div>
      <div class="hstack tiny">
        <span class="mono muted-2">${esc(a.objectId)}</span>
        <span class="muted-2">·</span>
        <a data-go="${esc(a.link)}">查看处置</a>
      </div>
    </div>`).join('') || emptyState('无活动告警', '所有链路与设备均有近期可信状态');

  const eventList = timeline(store.events.slice(0, 6).map((e) => ({
    title: esc(e.title),
    time: `${String(e.at.getHours()).padStart(2, '0')}:${String(e.at.getMinutes()).padStart(2, '0')}:${String(e.at.getSeconds()).padStart(2, '0')}`,
    desc: esc(e.desc),
    tone: e.tone === 'danger' ? 'danger' : e.tone === 'warn' ? 'warn' : e.tone === 'ok' ? 'ok' : 'info',
  })));

  // 演示导览进度
  const demoTask = store.demo.taskId ? store.task(store.demo.taskId) : null;
  const draft = store.draft('D-0042');
  const tk = store.takeovers[0];

  const demoCards = [
    {
      title: '流程 A · WMS 接入 → 调度 → 执行 → 回传',
      done: demoTask ? demoTask.state === 'TASK_SUCCEEDED' : false,
      progress: demoTask ? Math.round(((demoTask._demoIndex || 0) / 6) * 100) : 0,
      desc: demoTask
        ? `任务 ${demoTask.externalTaskId} 当前 ${demoTask.state} / wmsStatus=${demoTask.wmsStatus.state}`
        : '从 V2.13 报文提交一条任务，逐步推进受理、分配、执行与回传',
      cta: demoTask ? '继续演示' : '进入演示',
      go: demoTask ? `#/tasks/${demoTask.taskId}` : '#/wms',
    },
    {
      title: '流程 B · 异常 → 人工接管 → 恢复',
      done: tk && tk.state === 'CLOSED',
      progress: tk ? (tk.state === 'CLOSED' ? 100 : tk.state === 'ACTIVE' ? 66 : 33) : 0,
      desc: tk ? `${tk.takeoverId} · ${tk.scopeType}:${tk.scopeId} · ${tk.state}` : '从待对账任务发起接管，现场确认后给出继续/补偿/结束结论',
      cta: '进入接管工作台',
      go: '#/takeover',
    },
    {
      title: '流程 C · 草稿 → 校验 → 发布 → 回退',
      done: draft && draft.validationState === 'released',
      progress: draft ? (draft.validationState === 'passed' ? 66 : draft.validationState === 'failed' ? 33 : draft.validationState === 'released' ? 100 : 0) : 0,
      desc: draft ? `草稿 ${draft.draftId}@${draft.draftRevision} · ${draft.validationState} · 阻断问题 ${draft.issues.filter((i) => i.severity === 'SEVERITY_BLOCKING').length}` : '',
      cta: '进入地图与版本',
      go: '#/maps',
    },
  ];

  return `
  <div class="page-head">
    <div>
      <h1>实时态势</h1>
      <div class="sub">${esc(meta.subtitle)} <span class="muted-2">站点 ${esc(store.site.siteId)} · ${esc(store.site.name)} · 生产模式 ${esc(store.production.mode)} · 派发代次 ${store.production.dispatchEpoch}</span></div>
    </div>
    <div class="head-actions">
      <button class="btn ghost" data-go="#/wms">WMS 接入演示</button>
      <button class="btn" data-go="#/alarms">告警 ${activeAlarms.length}</button>
      <button class="btn primary" data-go="#/takeover">发起人工接管</button>
    </div>
  </div>

  ${activeTakeover ? notice('warn', `人工接管进行中：${esc(activeTakeover.takeoverId)}`,
    `范围 ${esc(activeTakeover.scopeType)}:${esc(activeTakeover.scopeId)} · 新分配已关闭，相关授权冻结。 <a data-go="#/takeover/${esc(activeTakeover.takeoverId)}">进入接管工作台 →</a>`) : ''}

  <div class="grid kpi section">
    ${kpi.map((k) => `<div class="card kpi-card ${k.go ? 'clickable' : ''}" ${k.go ? `data-go="${esc(k.go)}"` : ''}>
      <div class="label">${esc(k.label)}</div>
      <div class="value" style="${k.tone === 'danger' ? 'color:#fca5a5' : k.tone === 'warn' ? 'color:#fcd34d' : k.tone === 'ok' ? 'color:#86efac' : ''}">${k.value}</div>
      <div class="foot">${esc(k.foot)}</div>
    </div>`).join('')}
  </div>

  <div class="grid side section">
    <div class="vstack" style="gap:12px">
      ${card({
        title: '站点态势',
        hint: `frameId=${esc(store.site.siteId)} · 示意地图`,
        right: '<button class="btn sm ghost" data-go="#/maps">地图与版本</button><button class="btn sm" data-go="#/fleet/vehicles">车辆列表</button>',
        flush: true,
        body: `<div style="padding:10px">${renderSiteMap({ vehicles: store.vehicles, facilityStates: store.facilities })}</div>
          <div class="hstack tiny muted" style="padding:0 12px 10px">点击车辆查看设备快照；红色虚线区域为冻结/保护中的资源。</div>`,
      })}
      <div class="grid two">
        ${card({ title: '调度域', hint: '域可单独排空或冻结', flush: true, body: domains })}
        ${card({ title: '链路与回传', hint: 'ops/status · ops/outbox-backlog', flush: true, body: `<div style="padding:6px 10px 0">${deps}</div><div class="divider"></div>${outbox}` })}
      </div>
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
        title: '活动告警',
        hint: `${activeAlarms.length} 条`,
        right: '<button class="btn sm ghost" data-go="#/alarms">全部</button>',
        body: alarmRows,
      })}
      ${card({
        title: '演示导览',
        hint: '三条核心流程可点击走通',
        body: demoCards.map((d) => `
          <div style="padding:8px 0;border-bottom:1px solid var(--line-soft)">
            <div class="hstack" style="justify-content:space-between">
              <span class="small strong">${esc(d.title)}</span>
              ${d.done ? badge('已完成', 'ok') : badge(`${d.progress}%`, '')}
            </div>
            <div class="tiny muted mt6">${esc(d.desc)}</div>
            <div class="bar-track mt6"><div class="bar-fill ${d.done ? 'ok' : ''}" style="width:${Math.max(3, d.progress)}%"></div></div>
            <div class="mt6"><button class="btn sm" data-go="${esc(d.go)}">${esc(d.cta)}</button></div>
          </div>`).join(''),
      })}
      ${card({ title: '最近事件', hint: '原型内操作产生的模拟事件', body: eventList })}
    </div>
  </div>

  <div class="section">
    ${apiPanel([
      { path: 'gRPC OpsStatus.GetBusinessHealth', status: 'grpc', note: '仅向管理路由提供当前时点计数；任务/车辆/告警列表无查询接口' },
      { path: 'GET /api/v1/sites/{siteId}/ops/status', status: 'existing', note: '现有：依赖可达性 + 业务健康投影（internal/api/ops.go）' },
      { path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', status: 'existing', note: '现有：回传积压与待修复数（聚合，无事件明细）' },
      { path: 'GET /api/v1/sites/{siteId}/ops/diagnostics', status: 'existing', note: '现有：诊断样本查询（代理 rcs-periph）' },
      { path: '资源授权 / 等待图 / 域排空', status: 'none', note: '无只读聚合；本页「冻结资源」「卡住交接」KPI 为模拟数据，下钻到资源与交通页' },
      { path: '跨域交接（domain_handoff）', status: 'none', note: '无查询接口；卡住交接计数与任务详情交接页签为模拟' },
      { path: '车辆实时位姿 / 设施状态订阅', status: 'none', note: '无 HTTP/WS 推送出口；当前仅核心持久快照与适配器查询' },
      { path: '统计聚合（任务趋势、等待原因）', status: 'none', note: '无聚合查询；详见报表页说明' },
    ])}
  </div>`;
}

export function mount(root, store) {
  root.querySelectorAll('[data-vehicle]').forEach((el) => {
    el.addEventListener('click', () => {
      const v = store.vehicle(el.getAttribute('data-vehicle'));
      if (!v) return;
      openDrawer({
        title: `车辆 ${v.vehicleId}`,
        body: `
          <div class="hstack mb10">${badge(v.agvState, v.agvState === 'error' ? 'danger' : v.agvState === 'idle' ? 'ok' : 'info')}
            ${badge(v.mode, '')}${v.stale ? badge('状态过期', 'warn') : badge('状态新鲜', 'ok')}
            ${v.dispatchEnabled ? badge('允许派发', 'ok') : badge('派发关闭', 'danger')}</div>
          <dl class="kv">
            <dt>车型 / 域</dt><dd>${esc(v.machineType)} · ${esc(v.domainId)}</dd>
            <dt>电量 socPercent</dt><dd>${v.socPercent}%</dd>
            <dt>位姿 pose</dt><dd class="mono">${esc(v.pose.mapId)} (${v.pose.xM}, ${v.pose.yM})</dd>
            <dt>会话代次</dt><dd class="mono">sessionGeneration=${v.sessionGeneration}</dd>
            <dt>当前任务</dt><dd>${v.taskId ? `<a data-go="#/tasks/${esc(v.taskId)}">${esc(v.taskId)}</a>` : '—'}</dd>
            <dt>载荷观测</dt><dd>${esc(v.load.state)}${v.load.loadId ? ` · ${esc(v.load.loadId)}` : ''}</dd>
            <dt>活动订单</dt><dd class="mono">${v.activeOrder ? `${esc(v.activeOrder.orderId)} updateId=${v.activeOrder.orderUpdateId}` : '—'}</dd>
          </dl>
          ${v.faults.length ? `<div class="mt10">${notice('danger', '设备故障', v.faults.map((f) => `<div class="mono tiny">${esc(f.code)} · ${esc(f.message)}</div>`).join(''))}</div>` : ''}
          <div class="hstack mt14"><button class="btn sm" data-drawer-go="#/fleet/vehicles">监控详情</button>
          <button class="btn sm ghost" data-drawer-go="#/takeover">发起接管</button></div>`,
        onMount: (wrap) => {
          wrap.querySelectorAll('[data-drawer-go]').forEach((b) => b.addEventListener('click', () => {
            store.navigate(b.getAttribute('data-drawer-go'));
            wrap.remove();
          }));
        },
      });
    });
  });
  root.querySelectorAll('[data-facility]').forEach((el) => {
    el.addEventListener('click', () => store.navigate('#/fleet/facilities'));
  });
}
