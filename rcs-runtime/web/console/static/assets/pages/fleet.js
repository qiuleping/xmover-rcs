// 车辆 / 设施 / 资源与交通：V1.1 运营只读版。
//
// 现有可用的只有设施诊断代理 GET /ops/diagnostics（rcs-periph QueryDiagnostics）；
// 车辆列表、派发开关、补电状态、资源授权账本、等待图均无 HTTP 出口（§7.1 第 4、5 条）。
// 本版不再用原型样本兜底：保留布局与表头，数据位置给显式缺口空态，动作类入口一律不可用。

import { api } from '../api.js';
import {
  pageHead, card, table, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, emptyState, gapState, GAP_TITLE,
} from '../ui.js';

export const meta = {
  group: '资产',
  title: '资产监控',
  subtitle: '车辆能否派发、设施实占与资源授权五态；仅设施诊断有真实接口，其余为接口缺口。',
  perm: 'fleet.read',
};

const SUBS = {
  vehicles: { title: '车辆监控', sub: '判断车辆能否派发、为何不能派发（含补电状态）；列表与订阅接口未提供。' },
  facilities: { title: '设施监控', sub: '设施实占与未决动作；诊断样本来自 rcs-periph（真实接口）。' },
  resources: { title: '资源与交通', sub: '资源授权五态、容量、等待图与域排空；资源账本无 HTTP 出口。' },
};

function navTabs(sub) {
  return `<a class="btn sm ${sub === 'vehicles' ? 'primary' : ''}" href="#/fleet/vehicles">车辆监控</a>
    <a class="btn sm ${sub === 'facilities' ? 'primary' : ''}" href="#/fleet/facilities">设施监控</a>
    <a class="btn sm ${sub === 'resources' ? 'primary' : ''}" href="#/fleet/resources">资源与交通</a>`;
}

// vehiclesBody 保留车辆表头，行位置给缺口空态（不展示示例车辆）。
function vehiclesBody() {
  return table({
    columns: [
      { label: '车辆' }, { label: '车型' }, { label: '调度域' }, { label: '状态' },
      { label: '模式' }, { label: '电量' }, { label: '任务' }, { label: '观测时间' }, { label: '派发' },
    ],
    rows: [],
    empty: GAP_TITLE,
    emptyDesc: '车辆列表/位姿订阅接口未提供（§7.1 第 4 条）；V1.1 只读版不展示示例车辆，也不提供派发开关。',
  });
}

// resourcesBody 保留资源表头，行位置给缺口空态（不展示示例资源与等待任务）。
function resourcesBody() {
  return table({
    columns: [
      { label: '资源' }, { label: '类型' }, { label: '域' }, { label: '容量' }, { label: '授权状态' },
      { label: 'authVersion' }, { label: '持有任务' }, { label: '等待任务' }, { label: '保护' }, { label: '动作' },
    ],
    rows: [],
    empty: GAP_TITLE,
    emptyDesc: '资源授权账本与等待关系接口未提供（§7.1 第 5 条）；V1.1 不展示示例资源行，也不提供冻结/解冻。',
  });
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
    body = `${sourceBanner('gap', '车辆列表/位姿订阅无 HTTP 出口（§7.1 第 4 条）；V1.1 只读版不展示示例车辆。')}
      <div class="mt14">${card({ title: '车辆列表', hint: '无列表接口', body: vehiclesBody(), flush: true })}</div>
      <div class="mt14">${notice('', '补电与派发判断（无接口）',
        '补电状态、保护阈值、派发开关均无后端支撑；派发门禁状态由 Q12 生产控制面提供，接口未落地，本页不展示模拟门禁值。')}</div>`;
  } else if (sub === 'facilities') {
    body = `${sourceBanner('live', '诊断样本来自 GET /ops/diagnostics（真实）；设施列表与冻结动作无接口。')}
      <div class="mt14">${card({ title: '诊断查询', hint: '真实接口', body: diagnosticsShell() })}</div>
      <div class="mt14">${card({
        title: '设施列表与未决动作',
        hint: '无列表接口',
        body: gapState('设施实体列表、未决动作与冻结/解冻接口均未提供（§7.1 第 12 条同类的设施缺口）；'
          + '可用上方的诊断查询按 subjectId 查看设施上报的指标样本。'),
        })}</div>`;
  } else {
    body = `${sourceBanner('gap', '资源账本与等待图无 HTTP 出口（§7.1 第 5 条）；V1.1 只读版不展示示例资源。')}
      <div class="mt14">${card({ title: '资源授权账本', hint: '五态：RESERVED / ENTER_GRANTED / OCCUPIED / UNKNOWN / RELEASED', body: resourcesBody(), flush: true })}</div>
      <div class="grid two mt14">
        ${card({
          title: '等待图',
          hint: '无查询出口',
          body: gapState('等待关系（谁在等谁）没有查询接口；V1.1 只读版不展示示例等待任务。'),
        })}
        ${card({
          title: '域排空',
          hint: '无动作接口',
          body: gapState('域排空/冻结状态与动作接口未提供，需 Q10 scope 且由核心复核；本页不展示推测状态。'),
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
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/devices?type=robot|peripheral', note: '车辆/设施列表与订阅待建，V1.1 不展示示例数据' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/resources · /traffic/waits', note: '资源账本与等待图待建' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/resources/{id}/freeze', note: '冻结/解冻待建（Q10：写动作必须携带 scope）；V1.1 只读版不提供' },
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
}
