// 车辆 / 设施 / 资源与交通：对接 D22 只读接口。
//
// 契约见 rcs-runtime/doc/22-1D22运营态势只读接口契约.md §5–§8：
// - GET /console/devices：车辆清单、在线/位姿/门禁 blockReasons/快照龄期；
// - GET /console/facilities：设施清单与未决动作（含 inventoryBasis / gaps）；
// - GET /console/resources：资源账本、预约、冻结/未知计数；
// - GET /console/waiting-graph：等待边与 2 环风险（更长环不由本接口推断）。
// 设施诊断仍走既有 GET /ops/diagnostics（真实只读）。

import { consoleReadApi, api } from '../api.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, emptyState, fmtAt, strNum, intNum, boolOf, kpi,
  ageText, newPager, currentPageToken, pagerHtml, bindPager, PAGE_SIZE, openDrawer,
} from '../ui.js';

export const meta = {
  group: '资产',
  title: '资产监控',
  subtitle: '车辆能否派发、设施实占与资源授权五态；D22 只读接口 + 既有设施诊断。',
  perm: 'fleet.read',
};

const SUBS = {
  vehicles: { title: '车辆监控', sub: '车辆在线、位姿、派发门禁与快照新鲜度；门禁只是只读投影，不构成发令授权。' },
  facilities: { title: '设施监控', sub: '设施清单由资源/充电桩/动作推导（非主数据），并展示近 24h 未决动作。' },
  resources: { title: '资源与交通', sub: '资源授权五态、预约、冻结/未知计数与等待图。' },
};

// 门禁稳定码 → 人话（契约 §5）；未知码保留原码并标注「未映射」。
const BLOCK_REASONS = {
  NO_SESSION: '无设备会话',
  DEVICE_FROZEN: '设备已冻结',
  DOMAIN_FROZEN: '调度域已冻结',
  NO_SNAPSHOT: '无设备快照',
  SNAPSHOT_INVALID: '快照不可解析',
  SNAPSHOT_STALE: '快照过期',
  MANUAL_TAKEOVER: '人工接管中',
  DEVICE_FAULTED: '设备故障',
  DEVICE_OFFLINE: '设备离线',
  SITE_NOT_ACTIVE: '站点非生产',
  SITE_MODE_UNAVAILABLE: '站点模式不可读（门禁投影不可信）',
};

// 设施缺口码 → 人话（契约 §6 / §11）。
const FACILITY_GAPS = {
  FACILITY_MASTER_MISSING: '设施主数据缺失：清单由资源授权/充电桩/占用/近 24h 动作推导，不是主数据',
  FACILITY_KIND_DERIVED: 'kind 由充电桩表或设施动作推导，可能与现场实际类型不一致',
};

const kindLabel = (code) => (FACILITY_GAPS[code] ? FACILITY_GAPS[code] : code);

function navTabs(sub) {
  return `<a class="btn sm ${sub === 'vehicles' ? 'primary' : ''}" href="#/fleet/vehicles">车辆监控</a>
    <a class="btn sm ${sub === 'facilities' ? 'primary' : ''}" href="#/fleet/facilities">设施监控</a>
    <a class="btn sm ${sub === 'resources' ? 'primary' : ''}" href="#/fleet/resources">资源与交通</a>`;
}

// filterBar 渲染统一的筛选行（字段与契约参数同名）。
function filterBar(fields, extra = '') {
  return `<div class="row" style="flex-wrap:wrap;gap:8px;align-items:flex-end">
    ${fields.map((f) => `<div class="field" style="margin:0"><label for="${esc(f.id)}">${esc(f.label)}</label>
      ${f.options
        ? `<select class="select" id="${esc(f.id)}">${f.options.map(([v, l]) => `<option value="${esc(v)}">${esc(l)}</option>`).join('')}</select>`
        : `<input class="input" id="${esc(f.id)}" placeholder="${esc(f.placeholder || '')}" style="width:${f.width || 140}px">`}</div>`).join('')}
    ${extra}
    <button class="btn sm primary" data-apply>查询</button>
    <button class="btn sm ghost" data-reset>重置</button>
  </div>`;
}

// ---------- 车辆 ----------
function blockReasonChips(reasons) {
  return (reasons || []).map((code) => {
    const label = BLOCK_REASONS[code];
    return `<span class="badge ${label ? 'warn' : ''}" title="${esc(label ? code : `${code}（未映射稳定码）`)}">${esc(label || code)}</span>`;
  }).join(' ');
}

function deviceRows(items) {
  return items.map((d) => {
    const gate = d.gate || {};
    // 契约 §5：生产模式读取失败时逐项 gate 带 SITE_MODE_UNAVAILABLE 且 dispatchable=false，
    // 前端不得把它显示成可派发（即使字段被错误置 true 也按不可派发渲染）。
    const modeUnavailable = (gate.blockReasons || []).includes('SITE_MODE_UNAVAILABLE');
    const dispatchable = boolOf(gate.dispatchable) && !modeUnavailable;
    // 契约：没有 observedAt 表示从未收到快照；此时不能把 stale=false 解读为「新鲜」。
    const hasSnapshot = Boolean(d.observedAt);
    const pose = d.pose;
    const load = d.load || {};
    const faults = d.faults || [];
    return `<tr class="clickable" data-device="${esc(d.deviceId)}">
      <td><span class="mono">${esc(d.deviceId)}</span><div class="tiny muted-2">${esc(d.machineType || '车型未知')}</div></td>
      <td><span class="mono tiny">${esc(d.domainId || '—')}</span><div class="tiny muted-2">${esc(d.domainState || '')}</div></td>
      <td>${boolOf(d.online) ? badge('在线', 'ok') : badge('离线', 'danger')}
        ${boolOf(d.sessionFrozen) ? badge('会话冻结', 'warn') : ''}
        <div class="tiny muted-2">gen ${esc(strNum(d.sessionGeneration, '—'))}</div></td>
      <td>${d.mode ? badge(d.mode, d.mode === 'AUTOMATIC' ? 'ok' : d.mode === 'MANUAL' ? 'warn' : 'danger') : '<span class="muted-2">无快照</span>'}</td>
      <td class="num">${d.socPercent === undefined ? '<span class="muted-2">未上报</span>' : `${esc(d.socPercent)}%`}</td>
      <td class="tiny mono">${pose ? `${esc(pose.xM ?? 0)}, ${esc(pose.yM ?? 0)}${pose.headingRad !== undefined ? ` @${esc(pose.headingRad)}` : ''}<div class="muted-2">${esc(pose.mapId || '')}</div>` : '—'}</td>
      <td class="tiny">${load.state ? badge(load.state, load.state === 'PRESENT' ? 'info' : '') : '<span class="muted-2">—</span>'}
        ${load.load && load.load.loadId ? `<div class="mono tiny">${esc(load.load.loadId)}</div>` : ''}</td>
      <td class="mono tiny">${esc(d.assignedTaskId || '—')}</td>
      <td class="tiny">${hasSnapshot
        ? (boolOf(d.stale) ? badge('过期', 'warn') : badge('新鲜', 'ok'))
        : badge('无快照', '')}
        <div class="mono muted-2">${esc(hasSnapshot ? ageText(d.snapshotAgeMs) : '—')}</div></td>
      <td>${gate.dispatchable === undefined ? '<span class="muted-2">—</span>' : badge(dispatchable ? '可派发' : '不可派发', dispatchable ? 'ok' : 'danger')}
        <div class="tiny" style="white-space:normal">${blockReasonChips(gate.blockReasons)}</div></td>
      <td class="tiny">${faults.length ? faults.map((f) => `<span class="badge danger" title="${esc(f.message || '')}">${esc(f.code || 'FAULT')}</span>`).join(' ') : '<span class="muted-2">—</span>'}</td>
    </tr>`;
  }).join('');
}

async function loadDevices(root) {
  const slot = root.querySelector('[data-device-slot]');
  const els = {
    domainId: root.querySelector('#dvDomain'),
    dispatchable: root.querySelector('#dvDispatchable'),
    q: root.querySelector('#dvQ'),
  };
  const pager = newPager();
  const load = async () => {
    slot.innerHTML = loadingState('正在读取车辆清单…');
    try {
      const reply = await consoleReadApi.devices({
        domainId: els.domainId.value.trim(),
        dispatchable: els.dispatchable.value,
        q: els.q.value.trim(),
        pageSize: PAGE_SIZE,
        pageToken: currentPageToken(pager),
      });
      const items = reply.items || [];
      const page = reply.page || {};
      const blockErrors = reply.blockErrors || [];
      const siteModeErr = blockErrors.find((b) => b.block === 'siteMode');
      rememberDevices(items);
      slot.innerHTML = `${siteModeErr ? notice('warn', '生产模式读取失败 · 门禁投影不可信',
        `<span class="mono">${esc(siteModeErr.code || 'SITE_MODE_UNAVAILABLE')}</span>：${esc(siteModeErr.message || '生产模式/站点代次不可读')}。`
        + '契约 §2.4/§5 规定此时逐项 <span class="mono">gate.dispatchable=false</span> 且带 <span class="mono">SITE_MODE_UNAVAILABLE</span>，本页按不可派发渲染，不能当作可派发。'
        + '该响应没有 <span class="mono">unavailableBlocks</span>，降级原因只来自 <span class="mono">blockErrors[block=siteMode]</span>。') : ''}
        ${notice('', '门禁投影口径',
        `站点模式 <span class="mono">${esc(reply.siteMode || (siteModeErr ? '未知（读取失败）' : '无生产状态行'))}</span> · `
        + `快照过期阈值 <span class="mono">${esc(ageText(reply.staleAfterMs))}</span>（契约 §5：gate 只是只读展示投影，不构成发令授权）。`)}
        <div class="mt10">${table({
          columns: [
            { label: '车辆' }, { label: '调度域' }, { label: '在线/会话' }, { label: '模式' },
            { label: '电量' }, { label: '位姿' }, { label: '载荷' }, { label: '任务' },
            { label: '快照' }, { label: '派发门禁' }, { label: '故障' },
          ],
          rows: items,
          empty: '没有符合条件的车辆',
          emptyDesc: '可放宽域/关键字或切换派发过滤；空列表表示当前筛选无匹配。',
          bodyHtml: items.length ? deviceRows(items) : null,
        })}</div>
        ${pagerHtml(pager, page, items.length, '台')}`;
      bindPager(slot, pager, page, load);
      bindRetry(slot, load);
    } catch (err) {
      slot.innerHTML = errorState(err, '车辆清单读取失败（fleet.read）');
      bindRetry(slot, load);
    }
  };
  const apply = () => { pager.idx = 0; pager.tokens = ['']; load(); };
  root.querySelector('[data-apply]').addEventListener('click', apply);
  root.querySelector('[data-reset]').addEventListener('click', () => {
    els.domainId.value = ''; els.dispatchable.value = ''; els.q.value = '';
    apply();
  });
  els.q.addEventListener('keydown', (e) => { if (e.key === 'Enter') apply(); });
  els.dispatchable.addEventListener('change', apply);
  slot.addEventListener('click', (e) => {
    const row = e.target.closest('[data-device]');
    if (!row) return;
    openDeviceDetail(row.getAttribute('data-device'));
  });
  await load();
  return load;
}

// deviceCache 保存当前页车辆，详情抽屉直接复用响应，不额外编造字段。
const deviceCache = new Map();

function rememberDevices(items) {
  items.forEach((d) => deviceCache.set(d.deviceId, d));
}

function openDeviceDetail(deviceId) {
  const d = deviceCache.get(deviceId);
  if (!d) return;
  const gate = d.gate || {};
  const pose = d.pose;
  openDrawer({
    title: `车辆详情 · ${deviceId}`,
    body: `${kv([
      ['deviceId / machineType', `<span class="mono">${esc(d.deviceId)}</span> · ${esc(d.machineType || '—')}`],
      ['域 / 域态', `<span class="mono">${esc(d.domainId || '—')}</span> / ${esc(d.domainState || '—')}`],
      ['ownershipVersion', `<span class="mono">${esc(strNum(d.ownershipVersion))}</span>`],
      ['deviceControlVersion', `<span class="mono">${esc(strNum(d.deviceControlVersion))}</span>`],
      ['在线 / 会话冻结', `${boolOf(d.online) ? '在线' : '离线'} / ${boolOf(d.sessionFrozen) ? `冻结（${esc(d.sessionFrozenReason || '无原因')} @ ${esc(fmtAt(d.sessionFrozenAt))}）` : '未冻结'}`],
      ['sessionGeneration', `<span class="mono">${esc(strNum(d.sessionGeneration))}</span>`],
      ['模式', esc(d.mode || '—')],
      ['电量', d.socPercent === undefined ? '<span class="muted-2">未上报</span>' : `${esc(d.socPercent)}%`],
      ['位姿', pose ? `<span class="mono tiny">${esc(pose.mapId || '')}@${esc(pose.mapRevision || '')} ${esc(pose.xM ?? 0)},${esc(pose.yM ?? 0)}</span>` : '—'],
      ['载荷', d.load && d.load.state ? `${esc(d.load.state)}${d.load.load && d.load.load.loadId ? ` · ${esc(d.load.load.loadId)}` : ''}` : '—'],
      ['快照', d.observedAt
        ? `${esc(fmtAt(d.observedAt, true))} · ${esc(ageText(d.snapshotAgeMs))} · seq ${esc(strNum(d.snapshotSeq))}${boolOf(d.stale) ? ' · 已过期' : ''}`
        : '<span class="muted-2">无快照（从未收到 observedAt，不能视为新鲜）</span>'],
      ['快照错误', esc(d.snapshotError || '—')],
      ['派发门禁', `${gate.dispatchable === undefined ? '—' : (boolOf(gate.dispatchable) && !(gate.blockReasons || []).includes('SITE_MODE_UNAVAILABLE') ? '可派发' : '不可派发')} · ${esc((gate.blockReasons || []).join('、') || '无阻塞码')}`],
      ['门禁检查时间', `<span class="mono tiny">${esc(fmtAt(gate.checkedAt, true))}</span>`],
    ])}
    <div class="mt14">${notice('', '稳定码人话', (gate.blockReasons || []).map((c) => `<span class="mono">${esc(c)}</span> → ${esc(BLOCK_REASONS[c] || '未映射')}`).join('；') || '无')}</div>
    <div class="mt14">${table({
      compact: true,
      columns: [
        { label: 'code', cls: 'mono tiny', render: (f) => esc(f.code || '—') },
        { label: '对象', cls: 'mono tiny', render: (f) => esc(f.objectId || f.subject || '—') },
        { label: '说明', cls: 'tiny', render: (f) => esc(f.message || '—') },
      ],
      rows: d.faults || [],
      empty: '无故障记录',
      emptyDesc: 'faults 省略表示快照未带故障。',
    })}</div>`,
  });
}

// ---------- 设施 ----------

// FACILITY_KINDS 是设施 kind 的展示元数据：图标一律用文字符号（控制台无构建、
// 不引图标库与字体文件），label 是中文名，tone 决定徽标配色，param 是过滤入参写法。
// 口径（25 号 V12-D1）：LIFT 只作机器人电梯的**入参别名**，永不指向货物提升机；
// 货物提升机是独立 kind CARGO_LIFT。后端 q.kind 目前只派生
// CHARGER/GATE/LIFT/CONVEYOR/RESOURCE，因此机器人电梯仍以 LIFT 入参，
// 待上游把 kind 派生补齐为 ELEVATOR 后只改 param 一处。
const FACILITY_KINDS = [
  { key: 'ELEVATOR', label: '机器人电梯', icon: '▲', tone: 'info', param: 'LIFT' },
  { key: 'CARGO_LIFT', label: '货物提升机', icon: '■', tone: 'info', param: 'CARGO_LIFT' },
  { key: 'CONVEYOR', label: '输送线', icon: '→', tone: 'info', param: 'CONVEYOR' },
  { key: 'GATE', label: '门', icon: '◫', tone: 'info', param: 'GATE' },
  { key: 'CHARGER', label: '充电桩', icon: '⚡', tone: 'violet', param: 'CHARGER' },
];

// 未归类/未分类是后端已知取值（RESOURCE 由「无设施动作证据」兜底派生），
// 与「未映射」区分：已知取值只给中文名，不挂「未映射」角标。
const FACILITY_OTHER_KINDS = {
  RESOURCE: { label: '未归类资源', icon: '▢' },
  UNKNOWN: { label: '未分类', icon: '▢' },
};

// KIND_ALIASES 是 kind 双向映射表的归一化入口：大写 + 去分隔符后落到规范键。
// 兼容外设侧 camelCase（elevator/cargoLift）与控制台大写（ELEVATOR/CARGO_LIFT），
// 避免两套拼写导致「筛不到、认不出」。
const KIND_ALIASES = {
  GATE: 'GATE',
  ELEVATOR: 'ELEVATOR',
  LIFT: 'ELEVATOR',
  CARGO_LIFT: 'CARGO_LIFT',
  CARGOLIFT: 'CARGO_LIFT',
  CONVEYOR: 'CONVEYOR',
  CHARGER: 'CHARGER',
  RESOURCE: 'RESOURCE',
  UNKNOWN: 'UNKNOWN',
};

// normalizeKind 归一化 kind；未识别时保留原码（不静默丢弃、不改写）。
function normalizeKind(raw) {
  const code = String(raw || '').trim();
  if (!code) return '';
  return KIND_ALIASES[code.toUpperCase().replace(/[\s-]+/g, '_')] || code;
}

// kindView 把一行 kind 归到分组键与展示元数据；五类固定 kind 之外的
// （RESOURCE/UNKNOWN/未识别）统一归到 OTHER 组，组内仍按原码展示。
function kindView(raw) {
  const key = normalizeKind(raw);
  const known = FACILITY_KINDS.find((k) => k.key === key);
  if (known) return { key: known.key, label: known.label, icon: known.icon, tone: known.tone, mapped: true, code: key };
  const other = FACILITY_OTHER_KINDS[key];
  const code = String(raw || '').trim();
  if (other) return { key: 'OTHER', label: other.label, icon: other.icon, tone: '', mapped: true, code: key };
  return { key: 'OTHER', label: code || '未提供', icon: '▢', tone: '', mapped: false, code };
}

// kindBadge 渲染 kind 徽标：已知类型给「图标 + 中文名」；未识别保留原码并标注
// 「未映射」（沿用 BLOCK_REASONS 的约定），不能静默丢弃或猜测类型。
function kindBadge(raw) {
  const k = kindView(raw);
  if (!k.code) return '<span class="muted-2">未提供</span>';
  const label = badge(`${k.icon} ${k.label}`, k.tone);
  if (k.mapped) return label;
  return `${label} <span class="badge warn" title="${esc(k.code)}：控制台尚未映射该 kind，保留原码便于对齐后端">未映射</span>`;
}

// SEVERITY_RANK 用于组头「最严重」角标跨行取级别（danger > warn > info）。
const SEVERITY_RANK = { danger: 3, warn: 2, info: 1, '': 0 };

// facilitySeverity 取单行最严重的可观察事实：冻结 > 未知授权/未知占用 > 有未决动作。
// 组头据此给角标，值班不必逐行扫；判据只来自响应里已有字段。
function facilitySeverity(f) {
  const authState = String(f.authState || '').toUpperCase();
  if (boolOf(f.frozen) || authState === 'FROZEN') return { label: '冻结', tone: 'warn' };
  if (authState === 'UNKNOWN' || String(f.occupancy || '').toLowerCase() === 'unknown') return { label: '未知授权/占用', tone: 'danger' };
  if ((f.pendingActions || []).length) return { label: '有未决动作', tone: 'info' };
  return null;
}

// groupFacilities 按 kind 归组：五类固定顺序 + 末尾「其他」（未归类资源 /
// 未分类 / 未识别 kind），组内保持接口返回顺序（服务端按 resourceId 排序）。
function groupFacilities(items) {
  const buckets = new Map(FACILITY_KINDS.map((k) => [k.key, []]));
  const other = [];
  items.forEach((f) => {
    const k = kindView(f.kind);
    if (buckets.has(k.key)) buckets.get(k.key).push(f);
    else other.push(f);
  });
  return [
    ...FACILITY_KINDS.map((k) => ({ key: k.key, label: k.label, icon: k.icon, items: buckets.get(k.key) })),
    { key: 'OTHER', label: '其他（未归类/未映射）', icon: '▢', items: other },
  ];
}

// 持有态（授权持有）与物理占用观测是两件事，必须分列：提升机平台持货的典型形态
// 就是「无车持有 + occupied」，合并会得出「车走了就该释放」的错误结论。
// 数据位等后端投影：FacilityView 需新增 holdState/holdVehicleId/holdCargoTransferId
// （对照稿 Q-F2）。字段缺失时只显示「接口未提供」，绝不按 occupancy 反推持有人。
const HOLD_STATES = {
  NONE: ['无持有', ''],
  VEHICLE: ['车持有', 'info'],
  CARGO_TRANSFER: ['平台持有', 'violet'],
};

function holdStateOf(f) {
  const state = String(f.holdState || '').trim().toUpperCase();
  if (!state || state === 'HOLD_STATE_UNSPECIFIED') return { provided: false, state: '' };
  return {
    provided: true,
    state,
    vehicleId: String(f.holdVehicleId || '').trim(),
    cargoTransferId: String(f.holdCargoTransferId || '').trim(),
  };
}

// holdStateCell 是行内持有态渲染分支：无车持有（CARGO_TRANSFER 且无车）时直接给
// 「下一步」出口，避免只报现象。字段未提供时显示占位说明，不伪造持有者。
function holdStateCell(f) {
  const hold = holdStateOf(f);
  if (!hold.provided) {
    return `<span class="muted-2" title="FacilityView 未提供 holdState/holdVehicleId/holdCargoTransferId（待后端投影补齐）；本页不按占用观测推测持有人">接口未提供</span>`;
  }
  if (hold.state === 'CARGO_TRANSFER') {
    const vehicleHeld = Boolean(hold.vehicleId);
    return `${badge(vehicleHeld ? '平台持有' : '无车持有', vehicleHeld ? 'violet' : 'warn')}
      <div class="tiny muted-2 mono">${esc(hold.cargoTransferId || '—')}${vehicleHeld ? ` · ${esc(hold.vehicleId)}` : ''}</div>
      ${vehicleHeld ? '' : '<div class="tiny"><a href="#/takeover">↳ 去接管页</a></div>'}`;
  }
  const known = HOLD_STATES[hold.state];
  if (!known) {
    return `${badge(hold.state, 'warn')} <span class="tiny muted-2">未映射</span>`;
  }
  return `${badge(known[0], known[1])}${hold.vehicleId ? `<div class="tiny muted-2 mono">${esc(hold.vehicleId)}</div>` : ''}`;
}

// FACILITY_COLUMNS 是设施表的列定义（分组表与空表共用，保证列宽一致）。
const FACILITY_COLUMNS = [
  { label: '设施 / 资源' }, { label: '类型' }, { label: '调度域' }, { label: '授权态' },
  { label: '容量' }, { label: '持有态' }, { label: '占用观测' }, { label: '冻结' },
  { label: '充电桩' }, { label: '未决动作' }, { label: '观测时间' },
];

function facilityRows(items) {
  return items.map((f) => `<tr class="clickable" data-facility="${esc(f.facilityId)}">
    <td><span class="mono">${esc(f.facilityId)}</span><div class="tiny muted-2 mono">${esc(f.resourceId || '')}</div></td>
    <td>${kindBadge(f.kind)}</td>
    <td><span class="mono tiny">${esc(f.domainId || '—')}</span></td>
    <td class="tiny">${esc(f.authState || '—')}</td>
    <td class="num mono">${esc(strNum(f.capacity))}</td>
    <td class="tiny">${holdStateCell(f)}</td>
    <td class="tiny">${esc(f.occupancy || '无观测')}${f.occupancyDeviceId ? `<div class="tiny muted-2 mono">${esc(f.occupancyDeviceId)}</div>` : ''}</td>
    <td>${boolOf(f.frozen) ? badge('冻结', 'warn') : '<span class="muted-2">—</span>'}</td>
    <td class="tiny">${(f.machineTypes || []).join('、') || '—'}${f.powerQuotaId ? `<div class="tiny muted-2 mono">${esc(f.powerQuotaId)}</div>` : ''}</td>
    <td class="num">${(f.pendingActions || []).length}</td>
    <td class="tiny mono">${esc(fmtAt(f.observedAt, true))}</td>
  </tr>`).join('');
}

// facilityGroupsHtml 渲染按 kind 分组的分组表（原生 details 折叠，无额外 JS）：
// 组头给「图标 + 中文名 + 计数 + 最严重状态」，空组保留组头与计数 0 且默认折叠，
// 隐藏空组会被误读成「没有这类设备」。
function facilityGroupsHtml(items, activeKind) {
  return groupFacilities(items)
    .filter((g) => !activeKind || g.key === activeKind)
    .map((g) => {
      const worst = g.items.reduce((acc, f) => {
        const s = facilitySeverity(f);
        return s && (!acc || SEVERITY_RANK[s.tone] > SEVERITY_RANK[acc.tone]) ? s : acc;
      }, null);
      return `<details class="facility-group" ${g.items.length ? 'open' : ''}>
        <summary>
          <span class="fg-icon" aria-hidden="true">${esc(g.icon)}</span>
          <span class="fg-name">${esc(g.label)}</span>
          <span class="fg-count mono" title="当前页内该 kind 的设施数（分页后计数，不是全站总数）">${g.items.length}</span>
          ${worst ? `<span class="fg-sev">最严重：${badge(worst.label, worst.tone)}</span>` : ''}
        </summary>
        ${table({
          columns: FACILITY_COLUMNS,
          rows: g.items,
          empty: '本组没有设施',
          emptyDesc: '当前筛选/分页内该 kind 无设施；清单由资源授权 ∩ 充电桩 ∪ 实际占用 ∪ 近 24h 设施动作推导，空组不等于现场没有此类设备。',
          bodyHtml: g.items.length ? facilityRows(g.items) : null,
        })}
      </details>`;
    }).join('');
}

// facilityKindParam 把界面 kind 映射成过滤入参：机器人电梯用 LIFT 别名
// （后端 q.kind 当前只派生 LIFT），其余原样传；未识别值交给服务端判定，前端不吞参数。
function facilityKindParam(key) {
  const k = FACILITY_KINDS.find((x) => x.key === key);
  return k ? k.param : key;
}

async function loadFacilities(root) {
  const slot = root.querySelector('[data-facility-slot]');
  const els = {
    kind: root.querySelector('#fcKind'),
    state: root.querySelector('#fcState'),
    domainId: root.querySelector('#fcDomain'),
    q: root.querySelector('#fcQ'),
  };
  const pager = newPager();
  const load = async () => {
    slot.innerHTML = loadingState('正在读取设施清单…');
    try {
      const reply = await consoleReadApi.facilities({
        kind: facilityKindParam(els.kind.value),
        state: els.state.value.trim(),
        domainId: els.domainId.value.trim(),
        q: els.q.value.trim(),
        pageSize: PAGE_SIZE,
        pageToken: currentPageToken(pager),
      });
      const items = reply.items || [];
      const page = reply.page || {};
      const gaps = reply.gaps || [];
      // 选中某个 kind 时只渲染该组（含 OTHER）；否则六组全给（空组保留组头）。
      const activeKind = els.kind.value ? kindView(els.kind.value).key : '';
      rememberFacilities(items);
      slot.innerHTML = `${notice('warn', '清单口径：推导清单 ≠ 主数据',
        `<span class="mono">inventoryBasis</span>：${esc(reply.inventoryBasis || '服务端未返回')}；缺口：${gaps.map((g) => `<span class="mono">${esc(g)}</span>（${esc(kindLabel(g))}）`).join('；') || '无'}`)}
        <div class="mt10">${items.length
        ? facilityGroupsHtml(items, activeKind)
        : table({
          columns: FACILITY_COLUMNS,
          rows: items,
          empty: '没有符合条件的设施',
          emptyDesc: '清单由资源授权 ∩ 充电桩 ∪ 实际占用 ∪ 近 24h 设施动作推导，空列表不代表现场没有设施。',
        })}</div>
        ${pagerHtml(pager, page, items.length, '个')}`;
      bindPager(slot, pager, page, load);
      bindRetry(slot, load);
    } catch (err) {
      slot.innerHTML = errorState(err, '设施清单读取失败（fleet.read）');
      bindRetry(slot, load);
    }
  };
  const apply = () => { pager.idx = 0; pager.tokens = ['']; load(); };
  root.querySelector('[data-apply]').addEventListener('click', apply);
  root.querySelector('[data-reset]').addEventListener('click', () => {
    els.kind.value = ''; els.state.value = ''; els.domainId.value = ''; els.q.value = '';
    apply();
  });
  els.q.addEventListener('keydown', (e) => { if (e.key === 'Enter') apply(); });
  els.kind.addEventListener('change', apply);
  slot.addEventListener('click', (e) => {
    const row = e.target.closest('[data-facility]');
    if (row) openFacilityDetail(row.getAttribute('data-facility'));
  });
  await load();
}

const facilityCache = new Map();

function rememberFacilities(items) {
  items.forEach((f) => facilityCache.set(f.facilityId, f));
}

function openFacilityDetail(facilityId) {
  const f = facilityCache.get(facilityId);
  if (!f) return;
  const hold = holdStateOf(f);
  openDrawer({
    title: `设施详情 · ${facilityId}`,
    body: `${kv([
      ['facilityId / resourceId', `<span class="mono">${esc(f.facilityId)}</span> / ${esc(f.resourceId || '—')}`],
      ['kind（推导）', kindBadge(f.kind)],
      ['域 / 授权态', `<span class="mono">${esc(f.domainId || '—')}</span> / ${esc(f.authState || '未登记授权')}`],
      ['capacity / authVersion', `${esc(strNum(f.capacity))} / ${esc(strNum(f.authorizationVersion))}`],
      ['持有态（授权持有）', holdStateCell(f)],
      ...(hold.provided
        ? [
          ['holdState / holdVehicleId', `<span class="mono">${esc(hold.state)}</span> / <span class="mono">${esc(hold.vehicleId || '—')}</span>`],
          ['holdCargoTransferId', `<span class="mono">${esc(hold.cargoTransferId || '—')}</span>`],
        ]
        : []),
      ['占用 / 传感器', `${esc(f.occupancy || '无观测')} · ${esc(f.occupancyDeviceId || '—')} / ${esc(f.occupancySensorId || '—')}`],
      ['冻结', boolOf(f.frozen) ? '是（未知占用/授权导致）' : '否'],
      ['充电桩车型', (f.machineTypes || []).join('、') || '—'],
      ['powerQuotaId', `<span class="mono">${esc(f.powerQuotaId || '—')}</span>`],
      ['观测时间', `<span class="mono tiny">${esc(fmtAt(f.observedAt, true))}</span>`],
    ])}
    <div class="mt10">${notice('', '持有态与占用观测口径',
      '持有态是<strong>授权持有</strong>（谁被许可动这台设施），占用观测是<strong>物理观测</strong>（传感器看到什么），两者可以同时是「无车持有 + occupied」。'
      + ' <span class="mono">CARGO_TRANSFER</span> 且无 <span class="mono">holdVehicleId</span> 即「无车持有」，此时由 <span class="mono">cargoTransferId</span> 持有货，不能据占用观测判定已释放。'
      + (hold.provided ? '' : '<br>本次响应未带 <span class="mono">holdState/holdVehicleId/holdCargoTransferId</span>（后端投影待补），故不显示持有者，也不按占用反推。'))}</div>
    <div class="mt14">${table({
      compact: true,
      columns: [
        { label: 'commandId', cls: 'mono tiny', render: (a) => esc(a.commandId || '—') },
        { label: 'taskId', cls: 'mono tiny', render: (a) => esc(a.taskId || '—') },
        { label: 'actionType', cls: 'mono tiny', render: (a) => esc(a.actionType || '—') },
        { label: 'state', render: (a) => badge(a.state || '—', 'info') },
        { label: 'resultState', cls: 'tiny', render: (a) => esc(a.resultState || '—') },
        { label: 'deviceId', cls: 'mono tiny', render: (a) => esc(a.deviceId || '—') },
        { label: 'committedAt', render: (a) => `<span class="tiny mono">${esc(fmtAt(a.committedAt, true))}</span>` },
      ],
      rows: f.pendingActions || [],
      empty: '无未决动作',
      emptyDesc: '近 24h 内 gate./lift./conveyor./charger. 且结果为空/committed/attempted/unknown 的动作会列在这里；每页最多 500 条且无截断标记，空表不代表一定没有更多动作。',
    })}</div>
    <div class="tiny muted-2 mt10">截断说明：未决动作单次最多返回 500 条（按提交时间排序后截断，无截断标记），表内条数不是全量。</div>`,
  });
}

// ---------- 资源与等待图 ----------
function resourceRows(items) {
  return items.map((r) => `<tr class="clickable" data-resource="${esc(r.resourceId)}">
    <td class="mono">${esc(r.resourceId)}</td>
    <td>${badge(r.state || '—', r.state === 'OCCUPIED' ? 'ok' : r.state === 'UNKNOWN' ? 'danger' : 'info')}</td>
    <td class="num mono">${esc(strNum(r.capacity))}</td>
    <td class="mono tiny">${esc(r.domainId || '—')}</td>
    <td class="tiny">${esc(r.occupancy || '无观测')}</td>
    <td>${boolOf(r.frozen) ? badge('冻结', 'warn') : '<span class="muted-2">—</span>'}</td>
    <td class="num">${(r.reservations || []).length}</td>
    <td class="num">${esc(intNum(r.waitingTaskCount))}</td>
    <td class="num mono">${esc(strNum(r.authorizationVersion))}</td>
    <td class="tiny mono">${esc(fmtAt(r.updatedAt, true))}</td>
  </tr>`).join('');
}

function waitingRows(edges, cycleIds) {
  return edges.map((e) => {
    const cycle = (cycleIds || []).includes(e.edgeId);
    return `<tr>
      <td class="mono tiny">${esc(e.edgeId)}</td>
      <td class="mono tiny">${esc(e.domainId || '—')}</td>
      <td class="mono tiny">${esc(e.waiterTaskId || '—')}<div class="muted-2">${esc(e.waiterVehicleId || '')}</div></td>
      <td class="mono tiny">${esc(e.resourceId || '—')}</td>
      <td class="mono tiny">${esc(e.blockerTaskId || '—')}<div class="muted-2">${esc(e.blockerVehicleId || '')}</div></td>
      <td class="tiny">${esc(e.reason || '—')}</td>
      <td class="tiny mono">${esc(fmtAt(e.createdAt, true))}</td>
      <td>${cycle ? badge('2 环风险', 'danger') : '<span class="muted-2">—</span>'}</td>
    </tr>`;
  }).join('');
}

async function loadResources(root) {
  const slot = root.querySelector('[data-resource-slot]');
  const els = {
    state: root.querySelector('#rsState'),
    domainId: root.querySelector('#rsDomain'),
    q: root.querySelector('#rsQ'),
    onlyFrozen: root.querySelector('#rsOnlyFrozen'),
  };
  const pager = newPager();
  const load = async () => {
    slot.innerHTML = loadingState('正在读取资源账本…');
    try {
      const reply = await consoleReadApi.resources({
        state: els.state.value.trim(),
        domainId: els.domainId.value.trim(),
        onlyFrozen: els.onlyFrozen.checked ? 'true' : '',
        q: els.q.value.trim(),
        pageSize: PAGE_SIZE,
        pageToken: currentPageToken(pager),
      });
      const items = reply.items || [];
      const page = reply.page || {};
      slot.innerHTML = `<div class="grid kpi mb10">
          ${kpi({ label: '冻结/保护资源（当前页）', value: intNum(reply.frozenCount), tone: 'warn' })}
          ${kpi({ label: '未知占用（当前页）', value: intNum(reply.unknownCount), tone: 'danger' })}
          ${kpi({ label: '满足筛选总数', value: strNum(page.totalCount, '0') })}
        </div>
        ${table({
          columns: [
            { label: '资源' }, { label: '授权态' }, { label: '容量' }, { label: '域' }, { label: '占用' },
            { label: '冻结' }, { label: '有效预约' }, { label: '等待任务' }, { label: 'authVersion' }, { label: '更新时间' },
          ],
          rows: items,
          empty: '没有符合条件的资源',
          emptyDesc: '可放宽授权态/域或取消「只看冻结」；空列表表示当前筛选无匹配。',
          bodyHtml: items.length ? resourceRows(items) : null,
        })}
        ${pagerHtml(pager, page, items.length, '个')}`;
      bindPager(slot, pager, page, load);
      bindRetry(slot, load);
      resourceCache.clear();
      items.forEach((r) => resourceCache.set(r.resourceId, r));
    } catch (err) {
      slot.innerHTML = errorState(err, '资源账本读取失败（fleet.read）');
      bindRetry(slot, load);
    }
  };
  const apply = () => { pager.idx = 0; pager.tokens = ['']; load(); };
  root.querySelector('[data-apply]').addEventListener('click', apply);
  root.querySelector('[data-reset]').addEventListener('click', () => {
    els.state.value = ''; els.domainId.value = ''; els.q.value = ''; els.onlyFrozen.checked = false;
    apply();
  });
  els.q.addEventListener('keydown', (e) => { if (e.key === 'Enter') apply(); });
  els.onlyFrozen.addEventListener('change', apply);
  slot.addEventListener('click', (e) => {
    const row = e.target.closest('[data-resource]');
    if (row) openResourceDetail(row.getAttribute('data-resource'));
  });
  await load();
  await loadWaiting(root);
}

const resourceCache = new Map();

function openResourceDetail(resourceId) {
  const r = resourceCache.get(resourceId);
  if (!r) return;
  openDrawer({
    title: `资源详情 · ${resourceId}`,
    body: `${kv([
      ['resourceId', `<span class="mono">${esc(r.resourceId)}</span>`],
      ['授权态 / authVersion', `${esc(r.state || '—')} / ${esc(strNum(r.authorizationVersion))}`],
      ['容量 / 域', `${esc(strNum(r.capacity))} / ${esc(r.domainId || '—')}`],
      ['conflictGroupId', `<span class="mono">${esc(r.conflictGroupId || '—')}</span>`],
      ['reservedBy', `<span class="mono">${esc(r.reservedBy || '—')}</span>`],
      ['占用 / 设备 / 传感器', `${esc(r.occupancy || '无观测')} · ${esc(r.occupancyDeviceId || '—')} / ${esc(r.occupancySensorId || '—')}`],
      ['占用观测时间', `<span class="mono tiny">${esc(fmtAt(r.occupancyObservedAt, true))}</span>`],
      ['冻结', boolOf(r.frozen) ? '是' : '否'],
      ['等待任务数', esc(intNum(r.waitingTaskCount))],
      ['更新时间', `<span class="mono tiny">${esc(fmtAt(r.updatedAt, true))}</span>`],
    ])}
    <div class="mt14">${table({
      compact: true,
      columns: [
        { label: 'reservationId', cls: 'mono tiny', render: (x) => esc(x.reservationId || '—') },
        { label: 'state', render: (x) => badge(x.state || '—', 'info') },
        { label: 'taskId', cls: 'mono tiny', render: (x) => esc(x.taskId || '—') },
        { label: 'vehicleId', cls: 'mono tiny', render: (x) => esc(x.vehicleId || '—') },
        { label: 'capacityUnit', cls: 'num', render: (x) => esc(x.capacityUnit ?? '—') },
        { label: '窗口', cls: 'tiny mono', render: (x) => `${esc(fmtAt(x.windowStart, true))} → ${esc(fmtAt(x.windowEnd, true))}` },
        { label: 'waitPointId', cls: 'mono tiny', render: (x) => esc(x.waitPointId || '—') },
        { label: 'authVersion', cls: 'mono tiny', render: (x) => esc(strNum(x.authorizationVersion)) },
      ],
      rows: r.reservations || [],
      empty: '无有效预约',
      emptyDesc: '仅返回未释放的有效窗口预约。',
    })}</div>`,
  });
}

async function loadWaiting(root) {
  const slot = root.querySelector('[data-wait-slot]');
  if (!slot) return;
  const domainEl = root.querySelector('#wgDomain');
  const resourceEl = root.querySelector('#wgResource');
  const pager = newPager();
  const load = async () => {
    slot.innerHTML = loadingState('正在读取等待图…');
    try {
      const reply = await consoleReadApi.waitingGraph({
        domainId: domainEl.value.trim(),
        resourceId: resourceEl.value.trim(),
        pageSize: PAGE_SIZE,
        pageToken: currentPageToken(pager),
      });
      const edges = reply.edges || [];
      const page = reply.page || {};
      const risks = reply.cycleRiskEdgeIds || [];
      slot.innerHTML = `${notice('', '等待图口径',
        `${esc(reply.note || '本接口只标记双向等待 2 环；更长环由调度器闭环检测负责，不由本接口推断。')}
         · 筛选集去重：等待者 ${esc(intNum(reply.distinctWaiters))} / 阻塞者 ${esc(intNum(reply.distinctBlockers))}（按 domainId/resourceId 统计，翻页不变）
         · 2 环风险边 ${risks.length ? risks.map((id) => `<span class="mono">${esc(id)}</span>`).join('、') : '无'}`)}
        <div class="mt10">${table({
          compact: true,
          columns: [
            { label: 'edgeId' }, { label: '域' }, { label: '等待者' }, { label: '资源' },
            { label: '阻塞者' }, { label: '原因' }, { label: '创建时间' }, { label: '风险' },
          ],
          rows: edges,
          empty: '没有等待边',
          emptyDesc: '当前筛选下无等待关系；空列表不等于没有交通冲突。',
          bodyHtml: edges.length ? waitingRows(edges, risks) : null,
        })}</div>
        ${pagerHtml(pager, page, edges.length, '条')}`;
      bindPager(slot, pager, page, load);
      bindRetry(slot, load);
    } catch (err) {
      slot.innerHTML = errorState(err, '等待图读取失败（fleet.read）');
      bindRetry(slot, load);
    }
  };
  const apply = () => { pager.idx = 0; pager.tokens = ['']; load(); };
  root.querySelector('[data-wg-apply]').addEventListener('click', apply);
  resourceEl.addEventListener('keydown', (e) => { if (e.key === 'Enter') apply(); });
  await load();
}

// ---------- 设施诊断（既有真实接口） ----------
function diagnosticsShell() {
  return `
    <div class="row mb10" style="flex-wrap:wrap">
      <input class="input" id="dgSubject" placeholder="subjectId（设备/设施 ID）" style="min-width:220px">
      <input class="input" id="dgMetric" placeholder="metricName（可选）" style="min-width:180px">
      <button class="btn sm primary" id="dgQuery">查询诊断</button>
      <span class="spacer"></span>
      <span class="tiny muted-2">GET /ops/diagnostics · 只读代理 rcs-periph</span>
    </div>
    <div data-dg-slot>${emptyState('尚未查询', '输入 subjectId 后查询；不填视为全站最近诊断样本（服务端决定默认范围）。')}</div>`;
}

async function mountDiagnostics(root) {
  const slot = root.querySelector('[data-dg-slot]');
  const subjectEl = root.querySelector('#dgSubject');
  const metricEl = root.querySelector('#dgMetric');
  const load = async () => {
    slot.innerHTML = loadingState('正在读取诊断样本…');
    try {
      const reply = await api.diagnostics({
        subjectId: subjectEl.value.trim(),
        metricName: metricEl.value.trim(),
        pageSize: 20,
      });
      const samples = reply.samples || [];
      const last = reply.lastSampleAt ? fmtAt(reply.lastSampleAt, true) : '—';
      slot.innerHTML = `${boolOf(reply.incomplete) ? notice('warn', '诊断样本不完整', '服务端标记 incomplete=true：存在缺样区间，不能据此判定设施正常。') + '<div class="mt10"></div>' : ''}
        ${card({
          title: '诊断样本',
          hint: `最新可信样本 ${last} · ${samples.length} 条`,
          body: table({
            compact: true,
            columns: [
              { label: 'subjectId', key: 'subjectId', cls: 'mono tiny' },
              { label: 'metricName', key: 'metricName', cls: 'mono tiny' },
              { label: '采样时间', render: (s) => `<span class="tiny mono">${esc(fmtAt(s.sampledAt, true))}</span>` },
              { label: '值', cls: 'num', render: (s) => esc(s.value ?? '—') },
              { label: '标签', cls: 'tiny', render: (s) => esc(Object.entries(s.labels || {}).map(([k, v]) => `${k}=${v}`).join(' ')) },
            ],
            rows: samples,
            empty: '该查询没有诊断样本',
            emptyDesc: '可能 subjectId 不匹配或设施未上报；诊断缺样会以 incomplete 标记。',
          }),
          flush: true,
        })}`;
    } catch (err) {
      slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '诊断查询失败（rcs-periph 未配置时返回 503）')}</div></div>`;
      bindRetry(slot, load);
    }
  };
  root.querySelector('#dgQuery').addEventListener('click', load);
  subjectEl.addEventListener('keydown', (e) => { if (e.key === 'Enter') load(); });
}

export function render(ctx) {
  const sub = ctx.sub || 'vehicles';
  const head = SUBS[sub] || SUBS.vehicles;
  let body = '';
  if (sub === 'vehicles') {
    body = `${sourceBanner('live', '车辆清单来自 GET /console/devices（D22 只读）；门禁为只读投影。')}
      <div class="mt14">${card({
        title: '车辆筛选',
        body: filterBar([
          { id: 'dvDomain', label: '调度域', placeholder: 'domainId', width: 150 },
          { id: 'dvDispatchable', label: '派发门禁', options: [['', '全部'], ['true', '仅可派发'], ['false', '仅不可派发']] },
          { id: 'dvQ', label: '设备号', placeholder: '前缀匹配，≤64', width: 190 },
        ]),
      })}</div>
      <div class="mt14">${card({ title: '车辆列表', hint: 'GET /console/devices', body: '<div data-device-slot>' + loadingState('正在读取车辆清单…') + '</div>' })}</div>`;
  } else if (sub === 'facilities') {
    body = `${sourceBanner('live', '设施清单来自 GET /console/facilities（推导清单）；诊断样本来自 GET /ops/diagnostics。')}
      <div class="mt14">${card({ title: '诊断查询', hint: '真实接口', body: diagnosticsShell() })}</div>
      <div class="mt14">${card({
        title: '设施筛选',
        body: `${filterBar([
          { id: 'fcKind', label: 'kind', options: [['', '全部'], ...FACILITY_KINDS.map((k) => [k.key, `${k.icon} ${k.label}`]), ['RESOURCE', '▢ 未归类资源'], ['UNKNOWN', '▢ 未分类']] },
          { id: 'fcState', label: '授权态', placeholder: 'RESERVED…', width: 130 },
          { id: 'fcDomain', label: '调度域', placeholder: 'domainId', width: 140 },
          { id: 'fcQ', label: '设施号', placeholder: '前缀匹配', width: 170 },
        ])}
        <div class="tiny muted-2 mt6">清单按 kind 分组（组头可折叠）：机器人电梯 ▲ / 货物提升机 ■ / 输送线 → / 门 ◫ / 充电桩 ⚡ / 其他。
          旧 <span class="mono">LIFT</span> 只作机器人电梯的入参别名，永不指向货物提升机（25 号 V12-D1）；未识别 kind 归入「其他」并保留原码，不静默丢弃。</div>`,
      })}</div>
      <div class="mt14">${card({ title: '设施清单与未决动作', hint: 'GET /console/facilities', body: '<div data-facility-slot>' + loadingState('正在读取设施清单…') + '</div>' })}</div>`;
  } else {
    body = `${sourceBanner('live', '资源账本与等待图来自 GET /console/resources 与 /console/waiting-graph（D22 只读）。')}
      <div class="mt14">${card({
        title: '资源筛选',
        body: filterBar([
          { id: 'rsState', label: '授权态', placeholder: 'RESERVED…', width: 130 },
          { id: 'rsDomain', label: '调度域', placeholder: 'domainId', width: 140 },
          { id: 'rsQ', label: '资源号', placeholder: '前缀匹配', width: 170 },
        ], `<label class="tiny muted" style="display:inline-flex;gap:6px;align-items:center;padding-bottom:6px"><input type="checkbox" id="rsOnlyFrozen"> 只看冻结/未知</label>`),
      })}</div>
      <div class="mt14">${card({ title: '资源授权账本', hint: 'GET /console/resources', body: '<div data-resource-slot>' + loadingState('正在读取资源账本…') + '</div>' })}</div>
      <div class="mt14">${card({
        title: '等待图',
        hint: 'GET /console/waiting-graph',
        right: `<div class="row" style="gap:6px">
          <input class="input" id="wgDomain" placeholder="domainId" style="width:130px">
          <input class="input" id="wgResource" placeholder="resourceId" style="width:150px">
          <button class="btn sm primary" data-wg-apply>查询等待图</button></div>`,
        body: '<div data-wait-slot>' + loadingState('正在读取等待图…') + '</div>',
      })}</div>`;
  }

  return `
    ${pageHead(head.title, head.sub, navTabs(sub))}
    ${body}
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/devices', note: 'D22 车辆清单与派发门禁只读投影（fleet.read）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/facilities', note: 'D22 设施清单（推导，含 inventoryBasis/gaps，fleet.read）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/resources', note: 'D22 资源账本、预约与冻结/未知计数（fleet.read）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/waiting-graph', note: 'D22 等待边与 2 环风险（更长环不推断，fleet.read）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/diagnostics', note: '设施诊断样本（既有真实只读代理）' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/resources/{id}/freeze', note: '冻结/解冻待建（Q10：写动作必须携带 scope）；V1.1 只读版不提供' },
    ])}`;
}

export async function mount(root, ctx) {
  const sub = ctx.sub || 'vehicles';
  if (sub === 'vehicles') {
    await loadDevices(root);
    return;
  }
  if (sub === 'facilities') {
    await mountDiagnostics(root);
    await loadFacilities(root);
    return;
  }
  await loadResources(root);
}
