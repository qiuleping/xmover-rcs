// 车辆 / 设施 / 资源与交通：只读骨架。
//
// 现有可用的只有设施诊断代理 GET /ops/diagnostics（rcs-periph QueryDiagnostics）；
// 车辆列表、派发开关、补电状态、资源授权账本、等待图均无 HTTP 出口（§7.1 第 4、5 条），
// 对应页签用原型样本兜底并标注，冻结/开关类写操作全部留桩。

import { api } from '../api.js';
import { RESOURCES, VEHICLES } from '../fixtures.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, agvBadge, emptyState, toast,
} from '../ui.js';

export const meta = {
  group: '资产',
  title: '资产监控',
  subtitle: '车辆能否派发、设施实占与资源授权五态；仅设施诊断有真实接口。',
  perm: 'fleet.read',
  mock: true,
};

const SUBS = {
  vehicles: { title: '车辆监控', sub: '判断车辆能否派发、为何不能派发（含补电状态）；列表与订阅接口待建。' },
  facilities: { title: '设施监控', sub: '设施实占与未决动作；诊断样本来自 rcs-periph（真实接口）。' },
  resources: { title: '资源与交通', sub: '资源授权五态、容量、等待图与域排空；资源账本无 HTTP 出口。' },
};

const AUTH_TONE = {
  RESERVED: 'info', ENTER_GRANTED: 'violet', OCCUPIED: 'ok', UNKNOWN: 'danger', RELEASED: '',
};

function navTabs(sub) {
  return `<a class="btn sm ${sub === 'vehicles' ? 'primary' : ''}" href="#/fleet/vehicles">车辆监控</a>
    <a class="btn sm ${sub === 'facilities' ? 'primary' : ''}" href="#/fleet/facilities">设施监控</a>
    <a class="btn sm ${sub === 'resources' ? 'primary' : ''}" href="#/fleet/resources">资源与交通</a>`;
}

function vehiclesBody() {
  const rows = VEHICLES.map((v) => `<tr>
    <td class="mono">${esc(v.vehicleId)}</td>
    <td class="tiny">${esc(v.machineType)}</td>
    <td class="mono tiny">${esc(v.domainId)}</td>
    <td>${agvBadge(v.state)}</td>
    <td class="tiny">${esc(v.mode)}</td>
    <td class="num">${esc(v.socPercent)}%</td>
    <td class="mono tiny">${esc(v.taskId || '—')}</td>
    <td class="tiny mono">${v.stale ? '<span style="color:var(--warn)">过期</span>' : new Date(v.observedAt).toLocaleTimeString('zh-CN', { hour12: false })}</td>
    <td><button class="btn sm" disabled title="派发开关接口待建">开关<span class="stub">待接入</span></button></td>
  </tr>`).join('');
  return `<div class="table-wrap"><table class="data"><thead><tr>
      <th>车辆</th><th>车型</th><th>调度域</th><th>状态</th><th>模式</th><th>电量</th><th>任务</th><th>观测时间</th><th>派发</th>
    </tr></thead><tbody>${rows}</tbody></table></div>`;
}

function resourcesBody() {
  const rows = RESOURCES.map((r) => `<tr>
    <td class="mono">${esc(r.resourceId)}</td>
    <td class="tiny">${esc(r.kind)}</td>
    <td class="mono tiny">${esc(r.domainId)}</td>
    <td class="num">${esc(r.capacity)}</td>
    <td><span class="badge mono ${AUTH_TONE[r.authState] || ''}">${esc(r.authState)}</span></td>
    <td class="num mono">${esc(r.authVersion)}</td>
    <td class="mono tiny">${esc(r.holderTaskId || '—')}</td>
    <td class="tiny mono">${r.waitingTaskIds.map((id) => `<a href="#/tasks/${esc(id)}">${esc(id)}</a>`).join('、') || '—'}</td>
    <td>${r.frozen ? badge('冻结', 'warn') : badge('正常', '')}</td>
    <td><button class="btn sm" disabled title="冻结/解冻接口待建（须携带 Q10 scope）">冻结<span class="stub">待接入</span></button></td>
  </tr>`).join('');
  return `<div class="table-wrap"><table class="data"><thead><tr>
      <th>资源</th><th>类型</th><th>域</th><th>容量</th><th>授权状态</th><th>authVersion</th><th>持有任务</th><th>等待任务</th><th>保护</th><th>动作</th>
    </tr></thead><tbody>${rows}</tbody></table></div>`;
}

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

export function render(ctx) {
  const sub = ctx.sub || 'vehicles';
  const head = SUBS[sub] || SUBS.vehicles;
  let body = '';
  if (sub === 'vehicles') {
    body = `${sourceBanner('mock', '车辆列表/位姿订阅无 HTTP 出口（§7.1 第 4 条）；本页为原型兜底。')}
      <div class="mt14">${card({ title: '车辆列表', hint: '原型兜底', body: vehiclesBody(), flush: true })}</div>
      <div class="mt14">${notice('', '补电与派发判断（无接口）',
        '补电状态、保护阈值、派发开关均无后端支撑；派发门禁状态由 Q12 生产控制面提供，接口未落地，本页不展示模拟门禁值。')}</div>`;
  } else if (sub === 'facilities') {
    body = `${sourceBanner('live', '诊断样本来自 GET /ops/diagnostics（真实）；设施列表与冻结动作无接口。')}
      <div class="mt14">${card({ title: '诊断查询', hint: '真实接口', body: diagnosticsShell() })}</div>
      <div class="mt14">${card({
        title: '设施列表与未决动作',
        hint: '无列表接口',
        body: emptyState('设施列表暂不可用',
          '设施实体列表、未决动作与冻结/解冻接口均未落地（§7.1 第 12 条同类的设施缺口）；'
          + '可用上方的诊断查询按 subjectId 查看设施上报的指标样本。'),
        })}</div>`;
  } else {
    body = `${sourceBanner('mock', '资源账本与等待图无 HTTP 出口（§7.1 第 5 条）；本页为原型兜底。')}
      <div class="mt14">${card({ title: '资源授权账本', hint: '五态：RESERVED / ENTER_GRANTED / OCCUPIED / UNKNOWN / RELEASED', body: resourcesBody(), flush: true })}</div>
      <div class="grid two mt14">
        ${card({
          title: '等待图',
          hint: '无查询出口',
          body: emptyState('等待关系不可读', '等待图（谁在等谁）无查询接口；资源行内已列出等待任务 ID 供人工核对。'),
        })}
        ${card({
          title: '域排空',
          hint: '无动作接口',
          body: kv([
            ['D-F1A', badge('状态未知', '')],
            ['D-F1B', badge('状态未知', '')],
            ['说明', '<span class="tiny muted-2">域排空/冻结需 Q10 scope 且由核心复核，接口待建</span>'],
          ]),
        })}
      </div>`;
  }

  return `
    ${pageHead(head.title, head.sub, navTabs(sub))}
    ${body}
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/diagnostics', note: '设施诊断样本（QueryDiagnostics 代理，真实可用）' },
      { status: 'grpc', path: 'PeripheralAdapter.GetDeviceState / GetCapabilities', note: '设施状态与能力仅内部 gRPC' },
      { status: 'grpc', path: 'RobotAdapter.GetDeviceState / GetCapabilities', note: '车辆快照与能力仅内部 gRPC' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/devices?type=robot|peripheral', note: '车辆/设施列表与订阅待建，本页为原型兜底' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/resources · /traffic/waits', note: '资源账本与等待图待建' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/resources/{id}/freeze', note: '冻结/解冻待建（Q10：写动作必须携带 scope）' },
    ])}`;
}

export async function mount(root, ctx) {
  const sub = ctx.sub || 'vehicles';
  if (sub !== 'facilities') return;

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
      const last = reply.lastSampleAt ? new Date(reply.lastSampleAt).toLocaleString('zh-CN', { hour12: false }) : '—';
      slot.innerHTML = `${reply.incomplete ? notice('warn', '诊断样本不完整', '服务端标记 incomplete=true：存在缺样区间，请结合设施上报排查，不能据此判定设施正常。') + '<div class="mt10"></div>' : ''}
        ${card({
          title: '诊断样本',
          hint: `最新可信样本 ${last} · ${samples.length} 条`,
          body: table({
            compact: true,
            columns: [
              { label: 'subjectId', key: 'subjectId', cls: 'mono tiny' },
              { label: 'metricName', key: 'metricName', cls: 'mono tiny' },
              { label: '采样时间', render: (s) => `<span class="tiny mono">${esc(s.sampledAt ? new Date(s.sampledAt).toLocaleString('zh-CN', { hour12: false }) : '—')}</span>` },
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

  root.addEventListener('click', (e) => {
    const btn = e.target.closest('button[disabled]');
    if (btn) toast('接口待接入', '该设施动作尚无 HTTP 路由', 'warn');
  });
}
