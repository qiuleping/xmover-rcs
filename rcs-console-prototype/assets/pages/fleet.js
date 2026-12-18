// 车辆与设施监控
import {
  card, table, badge, agvBadge, kv, notice, apiPanel, openDrawer, confirmDialog, toast,
  esc, emptyState, outcomeBadge,
} from '../ui.js';

export const meta = {
  title: '车辆与设施监控',
  group: '资产',
  subtitle: '车辆以 DeviceSnapshot / DeviceCapabilities 为口径，设施以外设动作 Schema 与实占证据为口径。',
};

const FACILITY_KIND = {
  gate: ['自动门', 'gate.request_passage', 'rcs.gate.request_passage.v1'],
  lift: ['电梯', 'lift.request_floor', 'rcs.lift.request_floor.v1'],
  conveyor: ['滚筒线', 'conveyor.request_transfer', 'rcs.conveyor.request_transfer.v1'],
  charger: ['充电桩', 'charger.start / stop', 'rcs.charger.start.v1 / stop.v1'],
};

function p2(n) { return String(n).padStart(2, '0'); }
function ts(d) {
  if (!d) return '—';
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getHours())}:${p2(x.getMinutes())}:${p2(x.getSeconds())}`;
}

function statusTone(f) {
  if (f.stale || f.status === 'unknown' || f.status === 'fault') return 'danger';
  if (f.status === 'busy' || f.status === 'charging') return 'warn';
  return 'ok';
}

function vehicleDrawer(store, v) {
  const cmds = store.tasks.flatMap((t) => (t.vehicleId === v.vehicleId ? t.commands : []));
  openDrawer({
    title: `车辆 ${v.vehicleId} · ${v.name}`,
    body: `
      <div class="hstack mb10">${agvBadge(v.agvState)}${badge(v.mode, '')}
        ${v.stale ? badge('状态过期', 'warn') : badge('状态新鲜', 'ok')}
        ${v.dispatchEnabled ? badge('允许派发', 'ok') : badge('派发关闭', 'danger')}</div>
      ${notice('', '数据口径', '字段对应 DeviceSnapshot：session / snapshotSeq / observedAt / mode / pose / socPercent / load / faults；能力对应 DeviceCapabilities。')}
      <div class="divider"></div>
      ${kv([
        ['车型 machineType', esc(v.machineType)],
        ['所属域', `<span class="mono">${esc(v.domainId)}</span>`],
        ['电量', `${v.socPercent}%`],
        ['位姿', `<span class="mono">${esc(v.pose.mapId)} @ (${v.pose.xM}, ${v.pose.yM}) yaw=${v.pose.headingRad}</span>`],
        ['地图版本', `<span class="mono">${esc(v.pose.mapRevision)}</span>`],
        ['会话代号', `<span class="mono">${v.sessionGeneration}</span>`],
        ['最后可信观测', `<span class="mono">${ts(v.observedAt)} ${v.stale ? '（已超过新鲜度窗口）' : ''}</span>`],
        ['载荷观测', `${esc(v.load.state)}${v.load.loadId ? ` · ${esc(v.load.loadId)}` : ''}`],
        ['活动订单', v.activeOrder ? `<span class="mono">${esc(v.activeOrder.orderId)} updateId=${v.activeOrder.orderUpdateId}</span>` : '—'],
        ['当前任务', v.taskId ? `<a data-go="#/tasks/${esc(v.taskId)}">${esc(v.taskId)}</a>` : '—'],
      ])}
      <div class="divider"></div>
      <div class="section-title">能力（DeviceCapabilities）</div>
      ${kv([
        ['协议版本', esc(v.capabilities.protocolVersion)],
        ['能力版本', `<span class="mono">${esc(v.capabilities.profileRevision)}</span>`],
        ['可用地图', `<span class="mono tiny">${esc(v.capabilities.mapRevisions.join(', '))}</span>`],
        ['动作白名单', `<span class="mono tiny">${esc(v.capabilities.actions.join(', '))}</span>`],
      ])}
      ${v.faults.length ? `<div class="mt10">${notice('danger', '当前故障', v.faults.map((f) => `<div class="tiny"><span class="mono">${esc(f.code)}</span> · ${esc(f.message)}</div>`).join(''))}</div>` : ''}
      <div class="divider"></div>
      <div class="section-title">最近命令</div>
      ${cmds.length ? `<div class="vstack">${cmds.slice(0, 4).map((c) => `<div class="hstack tiny" style="justify-content:space-between">
        <span class="mono">${esc(c.commandId)} · ${esc(c.actionType)}</span>
        <span class="hstack" style="gap:4px">${outcomeBadge(c.disposition)}${badge(c.execState.replace('EXECUTION_', ''), 'info', 'mono')}</span>
      </div>`).join('')}</div>` : '<div class="tiny muted">无命令记录</div>'}
      <div class="hstack mt14">
        <button class="btn sm" data-go="#/takeover">发起人工接管</button>
        <button class="btn sm ghost" data-go="#/tasks">查看相关任务</button>
      </div>`,
    onMount: (wrap) => {
      wrap.querySelectorAll('[data-go]').forEach((b) => b.addEventListener('click', () => {
        store.navigate(b.getAttribute('data-go'));
        wrap.remove();
      }));
    },
  });
}

function facilityDrawer(store, f) {
  const [kindLabel, actionType, schemaId] = FACILITY_KIND[f.kind];
  openDrawer({
    title: `${kindLabel} ${f.facilityId}`,
    body: `
      <div class="hstack mb10">${badge(f.statusLabel, statusTone(f))}
        ${f.stale ? badge('状态过期', 'warn') : badge('状态新鲜', 'ok')}
        ${badge(`实占 ${f.occupancy}`, f.occupancy === 'OCCUPIED' ? 'warn' : f.occupancy === 'UNKNOWN' ? 'danger' : '')}</div>
      ${kv([
        ['名称', esc(f.name)],
        ['控制通道', `<span class="mono">${esc(f.channelId)}</span>`],
        ['动作类型', `<span class="mono">${esc(actionType)}</span>`],
        ['参数 Schema', `<span class="mono tiny">${esc(schemaId)}</span>`],
        ['最近回执', `<span class="mono">${ts(f.lastAckAt)}</span>`],
        ['关联任务', f.linkedTaskId ? `<a data-go="#/tasks/${esc(f.linkedTaskId)}">${esc(f.linkedTaskId)}</a>` : '—'],
        ['现场证据', esc(f.evidence)],
      ])}
      <div class="divider"></div>
      <div class="section-title">未决动作</div>
      ${f.pendingAction ? `${kv([
        ['动作', `<span class="mono">${esc(f.pendingAction.actionType)}</span>`],
        ['发起时间', `<span class="mono">${ts(f.pendingAction.requestedAt)}</span>`],
        ['业务参数', `<span class="mono tiny">${esc(JSON.stringify(f.pendingAction.params))}</span>`],
      ])}
      ${notice('warn', '单一未决动作', '无原生命令 ID 或查询能力的设施，同一互斥业务通道只维持一项未决动作；超时且现场结果不明时先查传感器，保留资源保护。')}`
        : '<div class="tiny muted">无未决动作</div>'}
      <div class="hstack mt14">
        ${store.can('fleet.control') ? '<button class="btn sm danger" data-freeze>标记待核对并冻结通道</button>' : '<button class="btn sm disabled" title="需要 fleet.control">标记待核对</button>'}
      </div>`,
    onMount: (wrap) => {
      wrap.querySelectorAll('[data-go]').forEach((b) => b.addEventListener('click', () => {
        store.navigate(b.getAttribute('data-go')); wrap.remove();
      }));
      wrap.querySelector('[data-freeze]')?.addEventListener('click', async () => {
        const ok = await confirmDialog({
          title: `冻结 ${f.facilityId}？`,
          message: '该通道的未决动作与实占将转为 UNKNOWN，相关新授权暂停，等待现场证据复核。',
          confirmText: '确认冻结',
          tone: 'danger',
          needPerm: 'fleet.control',
          session: store,
        });
        if (!ok) return;
        if (!store.can('fleet.control')) { toast('403', '当前角色无 fleet.control 权限', 'danger'); return; }
        f.occupancy = 'UNKNOWN';
        f.stale = true;
        f.status = 'unknown';
        f.statusLabel = '待核对（人工冻结）';
        store.addAudit('device.freeze', f.facilityId, 'ok', '人工标记待核对');
        store.addEvent('device', `${f.facilityId} 已标记待核对`, '相关资源保留保护，新任务等待现场确认', 'danger');
        wrap.remove();
        toast('已冻结', '通道转 UNKNOWN，等待现场证据', 'warn');
        store.emit();
      });
    },
  });
}

function vehiclesView(store) {
  const online = store.vehicles.filter((v) => v.agvState !== 'offline').length;
  const disabled = store.vehicles.filter((v) => !v.dispatchEnabled).length;
  const stale = store.vehicles.filter((v) => v.stale).length;
  return `
    <div class="grid kpi section">
      <div class="card kpi-card"><div class="label">在线车辆</div><div class="value">${online}<small>/ ${store.vehicles.length}</small></div><div class="foot">AGV 状态 ≠ offline</div></div>
      <div class="card kpi-card"><div class="label">派发关闭</div><div class="value" style="color:#fca5a5">${disabled}</div><div class="foot">手动 / 故障 / 未对账</div></div>
      <div class="card kpi-card"><div class="label">状态过期</div><div class="value" style="color:#fcd34d">${stale}</div><div class="foot">超过新鲜度窗口</div></div>
      <div class="card kpi-card"><div class="label">车型数</div><div class="value">${new Set(store.vehicles.map((v) => v.machineType)).size}</div><div class="foot">协议版本并存</div></div>
    </div>

    ${card({
      title: '车辆列表',
      hint: '点击行查看设备快照',
      right: '<span class="tiny muted-2">模拟数据 · 无实时推送</span>',
      flush: true,
      body: table({
        columns: [
          { label: '车辆', width: '150px', render: (v) => `<div class="mono">${esc(v.vehicleId)}</div><div class="sub">${esc(v.name)}</div>` },
          { label: '车型', width: '110px', render: (v) => `<span class="mono tiny">${esc(v.machineType)}</span>` },
          { label: '域', width: '80px', render: (v) => `<span class="mono tiny">${esc(v.domainId)}</span>` },
          { label: '状态', width: '86px', render: (v) => agvBadge(v.agvState) },
          { label: '模式', width: '96px', render: (v) => badge(v.mode, v.mode === 'AUTOMATIC' ? 'ok' : v.mode === 'MANUAL' ? 'warn' : 'danger') },
          { label: '电量', width: '120px', render: (v) => `<div class="hstack" style="gap:6px;flex-wrap:nowrap"><div class="bar-track" style="width:52px;height:6px"><div class="bar-fill ${v.socPercent < 20 ? 'danger' : v.socPercent < 40 ? 'warn' : 'ok'}" style="width:${v.socPercent}%"></div></div><span class="tiny mono">${v.socPercent}%</span></div>` },
          { label: '位姿', width: '170px', render: (v) => `<span class="tiny mono">${esc(v.pose.mapId)} (${v.pose.xM}, ${v.pose.yM})</span>` },
          { label: '会话', width: '66px', render: (v) => `<span class="mono tiny">#${v.sessionGeneration}</span>` },
          { label: '新鲜度', width: '92px', render: (v) => (v.stale ? badge('过期', 'warn') : badge('正常', 'ok')) },
          { label: '任务', width: '160px', render: (v) => (v.taskId ? `<a class="mono tiny nowrap" data-go="#/tasks/${esc(v.taskId)}">${esc(v.taskId)}</a>` : '<span class="muted-2">—</span>') },
          { label: '', width: '78px', render: (v) => `<button class="btn sm ghost" data-veh="${esc(v.vehicleId)}">快照</button>` },
        ],
        rows: store.vehicles,
        rowAttr: (v) => `data-vehrow="${esc(v.vehicleId)}" class="clickable"`,
        empty: '暂无登记车辆',
        emptyDesc: '车辆需完成身份登记、协议校验与首次全量状态对账后才会出现在此表',
      }),
    })}`;
}

function facilitiesView(store) {
  const pending = store.facilities.filter((f) => f.pendingAction);
  return `
    ${notice('', '设施接入口径', '门 / 电梯 / 滚筒线 / 充电桩按 04 §3 统一能力、状态与回执模型；同一互斥通道只维持一项未决动作，超时不明先查传感器并保留资源保护。')}
    <div class="grid three section mt14">
      ${store.facilities.map((f) => {
    const [kindLabel] = FACILITY_KIND[f.kind];
    return `<div class="card">
          <div class="card-head"><h2>${esc(f.name)}</h2><span class="hint mono">${esc(f.facilityId)}</span></div>
          <div class="card-body">
            <div class="hstack mb10">${badge(f.statusLabel, statusTone(f))}${badge(kindLabel, '')}${f.stale ? badge('过期', 'warn') : ''}</div>
            ${kv([
      ['通道', `<span class="mono tiny">${esc(f.channelId)}</span>`],
      ['实占', badge(f.occupancy, f.occupancy === 'OCCUPIED' ? 'warn' : f.occupancy === 'UNKNOWN' ? 'danger' : 'ok', 'mono')],
      ['最近回执', `<span class="mono tiny">${ts(f.lastAckAt)}</span>`],
      ['未决动作', f.pendingAction ? `<span class="mono tiny">${esc(f.pendingAction.actionType)}</span>` : '—'],
      ['关联任务', f.linkedTaskId ? `<a class="mono tiny" data-go="#/tasks/${esc(f.linkedTaskId)}">${esc(f.linkedTaskId)}</a>` : '—'],
    ])}
            <div class="tiny muted mt10">${esc(f.evidence)}</div>
            <div class="hstack mt10"><button class="btn sm ghost" data-fac="${esc(f.facilityId)}">证据与处置</button></div>
          </div>
        </div>`;
  }).join('')}
    </div>

    <div class="grid two mt14">
      ${card({
    title: '未决外设动作',
    hint: 'Schema 见 08 §4',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '设施', width: '150px', render: (f) => `<span class="mono tiny nowrap">${esc(f.facilityId)}</span>` },
        { label: '动作', width: '180px', render: (f) => `<span class="mono tiny nowrap">${esc(f.pendingAction.actionType)}</span>` },
        { label: 'Schema', width: '196px', render: (f) => `<span class="mono tiny nowrap">${esc(f.pendingAction.schemaId)}</span>` },
        { label: '关键参数', render: (f) => `<span class="tiny mono">${esc(JSON.stringify(f.pendingAction.params))}</span>` },
        { label: '发起', width: '74px', render: (f) => `<span class="tiny mono">${ts(f.pendingAction.requestedAt)}</span>` },
      ],
      rows: pending,
      empty: '无未决动作',
      emptyDesc: '所有设施均已完成最近一次握手',
    }),
  })}
      ${card({
    title: '充电桩与配额',
    hint: 'chargers 表',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '桩号', render: (f) => `<span class="mono tiny">${esc(f.facilityId)}</span>` },
        { label: '状态', render: (f) => badge(f.statusLabel, statusTone(f)) },
        { label: '车辆 / 会话', render: (f) => `<span class="tiny mono">${esc(f.detail?.vehicleId || '—')} ${esc(f.detail?.sessionId || '')}</span>` },
        { label: '功率 / 配额', render: (f) => `<span class="tiny mono">${f.detail?.powerKw ?? 0} / ${f.detail?.quotaKw ?? 0} kW</span>` },
        { label: '排队', render: () => '<span class="tiny muted">0</span>' },
      ],
      rows: store.facilities.filter((f) => f.kind === 'charger'),
    }),
  })}
    </div>`;
}

export function render(store, params) {
  const sub = params.sub || 'vehicles';
  return `
  <div class="page-head">
    <div>
      <h1>${sub === 'vehicles' ? '车辆监控' : '设施监控'}</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <button class="btn ghost" data-go="#/alarms">设备告警</button>
      <button class="btn" data-go="#/takeover">人工接管</button>
    </div>
  </div>
  <div class="tabs">
    <button class="tab ${sub === 'vehicles' ? 'active' : ''}" data-go="#/fleet/vehicles">车辆（${store.vehicles.length}）</button>
    <button class="tab ${sub === 'facilities' ? 'active' : ''}" data-go="#/fleet/facilities">设施（${store.facilities.length}）</button>
  </div>
  ${sub === 'vehicles' ? vehiclesView(store) : facilitiesView(store)}
  <div class="section mt14">${sub === 'vehicles' ? apiPanel([
    { path: 'gRPC RobotAdapter.GetDeviceState', status: 'grpc', note: '按 deviceId 返回 DeviceSnapshot；适配器内部接口，浏览器不可直连' },
    { path: 'gRPC RobotAdapter.GetCapabilities', status: 'grpc', note: '协议版本、profileRevision、动作白名单、可用地图' },
    { path: '设备列表 / 位姿订阅', status: 'none', note: '无车辆列表查询、无实时推送；本页为模拟数据，地图位姿为示意坐标' },
    { path: '派发门禁开关', status: 'none', note: '仅核心内部按会话/代次/证据判定，无人工开关接口' },
  ]) : apiPanel([
    { path: 'gRPC PeripheralAdapter.GetDeviceState / GetCapabilities', status: 'grpc', note: '适配器内部接口，含能力 Schema 与现场快照' },
    { path: 'gRPC PeripheralAdapter.QueryDiagnostics', status: 'grpc', note: '经 rcs-api /ops/diagnostics 只读代理（现有）' },
    { path: 'GET /api/v1/sites/{siteId}/ops/diagnostics', status: 'existing', note: '现有：按对象/指标/时间范围查询，带 incomplete 标记' },
    { path: '设施列表 / 未决动作查询 / 人工冻结', status: 'none', note: '无列表与冻结接口；冻结为原型模拟' },
  ])}</div>`;
}

export function mount(root, store) {
  root.querySelectorAll('[data-veh]').forEach((el) => {
    el.addEventListener('click', (e) => {
      e.stopPropagation();
      const v = store.vehicle(el.getAttribute('data-veh'));
      if (v) vehicleDrawer(store, v);
    });
  });
  root.querySelectorAll('[data-vehrow]').forEach((tr) => {
    tr.addEventListener('click', () => {
      const v = store.vehicle(tr.getAttribute('data-vehrow'));
      if (v) vehicleDrawer(store, v);
    });
  });
  root.querySelectorAll('[data-fac]').forEach((el) => {
    el.addEventListener('click', () => {
      const f = store.facility(el.getAttribute('data-fac'));
      if (f) facilityDrawer(store, f);
    });
  });
}
