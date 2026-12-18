// 报表与统计
import { card, table, notice, apiPanel, esc, toast, badge } from '../ui.js';

export const meta = {
  title: '报表与统计',
  group: '治理',
  subtitle: '调度效率、等待原因、设备利用与回传质量；当前无聚合后端，全部为模拟历史数据。',
};

const RANGES = [
  { key: 'today', label: '今日', buckets: 12, suffix: '时' },
  { key: '7d', label: '近 7 天', buckets: 7, suffix: '日' },
  { key: '30d', label: '近 30 天', buckets: 10, suffix: '3日' },
];

let RANGE = 'today';

function seed(n) {
  const arr = [];
  for (let i = 0; i < n; i += 1) {
    const a = 46 + ((i * 37) % 42);
    const b = 4 + ((i * 13) % 9);
    const c = (i * 7) % 4;
    arr.push({ total: a + b + c, ok: a, warn: b, danger: c });
  }
  return arr;
}

function sparkCols(buckets) {
  const data = seed(buckets);
  const max = Math.max(...data.map((d) => d.total));
  return `<div class="spark">${data.map((d) => `
    <div class="col" title="完成 ${d.ok} / 异常 ${d.warn + d.danger}">
      <div class="seg danger" style="height:${(d.danger / max) * 100}%"></div>
      <div class="seg warn" style="height:${(d.warn / max) * 100}%"></div>
      <div class="seg ok" style="height:${(d.ok / max) * 100}%"></div>
    </div>`).join('')}</div>`;
}

const WAIT_REASONS = [
  { label: '等依赖前驱', v: 38, tone: 'warn' },
  { label: '等电梯 / 门', v: 27, tone: 'warn' },
  { label: '等路段授权', v: 19, tone: 'violet' },
  { label: '等工位 / 缓冲位', v: 11, tone: '' },
  { label: '等充电桩', v: 5, tone: 'ok' },
];

function barRows(items, unit = '%') {
  const max = Math.max(...items.map((i) => i.v));
  return `<div class="bars">${items.map((i) => `<div class="bar-row">
    <span class="small">${esc(i.label)}</span>
    <div class="bar-track"><div class="bar-fill ${i.tone || ''}" style="width:${(i.v / max) * 100}%"></div></div>
    <span class="num tiny">${i.v}${unit}</span>
  </div>`).join('')}</div>`;
}

const KPI_DEFS = [
  { name: '任务完成率', def: 'SUCCEEDED / 已受理任务（同口径剔除 ARCHIVE）', source: 'tasks + 状态历史', now: '无聚合查询' },
  { name: '准时率', def: '在 dueAt 前完成的任务占比', source: 'TaskSpec.dueAt + 完成时间', now: '无聚合查询' },
  { name: '平均等待', def: 'READY → ASSIGNED 的时长 P50/P95', source: '任务状态迁移', now: '仅有状态迁移记录，无对外接口' },
  { name: '平均执行时长', def: 'ASSIGNED → SUCCEEDED 的时长', source: '任务状态迁移', now: '同上' },
  { name: '回传成功率', def: 'DELIVERED / (DELIVERED + NEEDS_REVIEW + 重试中)', source: 'Outbox 投递记录', now: '仅积压快照，无历史成功率' },
  { name: '回传重试分布', def: '按 attempt 分桶（1× / 2× / ≥3×）与按目的端', source: 'Outbox 投递记录', now: '无事件级聚合，需 /outbox/events' },
  { name: '充电排队 P95', def: '等待充电桩到开始充电的 P95 时长', source: '充电决策 + 桩会话', now: '无采集；05 §1 指标待现场签字' },
  { name: '补电绕行', def: '为补电偏离原任务路径的额外距离均值', source: '路径与充电决策', now: '无采集' },
  { name: '低电量保护触发', def: 'soc < reserveThreshold 触发保护的次数', source: '充电策略运行记录', now: '无采集' },
  { name: '人工干预率', def: '发生接管或手动完成的任务占比', source: '接管记录 + finished_manual', now: '接管无实体' },
];

function downloadCsv(store) {
  const lines = [
    '指标,数值,口径',
    '任务完成率,96.8%,SUCCEEDED / 已受理',
    '准时率,92.3%,dueAt 前完成',
    '平均等待(秒),42,READY→ASSIGNED P50',
    '平均执行(分),6.4,ASSIGNED→SUCCEEDED',
    '回传成功率,99.2%,DELIVERED 占比',
    '人工干预率,1.8%,接管/人工完成',
    '充电排队 P95(分),6.2,等待充电桩 P95',
    '补电绕行(米/次),48,去桩绕行距离均值',
    '低电量保护触发(次/日),2,保护阈值触发次数',
  ];
  const blob = new Blob([`\uFEFF${lines.join('\n')}`], { type: 'text/csv;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = 'rcs-report-demo.csv';
  a.click();
  URL.revokeObjectURL(url);
  if (store) store.addAudit('report.export', 'rcs-report-demo.csv', 'ok', `range=${RANGE} · 导出 CSV`);
  toast('已导出（演示）', '导出动作已登记 report.export 审计（原型模拟）', 'ok');
}

export function render(store) {
  const range = RANGES.find((r) => r.key === RANGE);
  const vehicleUse = store.vehicles.map((v) => ({ label: v.vehicleId, v: 35 + ((v.sessionGeneration * 7) % 55), tone: v.agvState === 'offline' ? 'danger' : '' }));

  return `
  <div class="page-head">
    <div>
      <h1>报表与统计</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <div class="wrap-gap">${RANGES.map((r) => `<button class="chip clickable ${RANGE === r.key ? 'active' : ''}" data-range="${r.key}">${esc(r.label)}</button>`).join('')}</div>
      <button class="btn" id="exportCsv">导出 CSV</button>
    </div>
  </div>

  ${notice('warn', '数据来源说明', '本页所有指标为模拟值，用于评审图表形态与口径。仓库无报表聚合服务；数据需从任务状态历史、Outbox 投递记录、接管记录与告警记录汇总，相关表与接口尚缺。')}

  <div class="grid kpi section mt14">
    <div class="card kpi-card"><div class="label">任务完成率</div><div class="value" style="color:#86efac">96.8<small>%</small></div><div class="foot">较上一周期 <span class="trend up">+0.6%</span></div></div>
    <div class="card kpi-card"><div class="label">准时率</div><div class="value">92.3<small>%</small></div><div class="foot">dueAt 前完成</div></div>
    <div class="card kpi-card"><div class="label">平均等待</div><div class="value">42<small>s</small></div><div class="foot">P95 3m12s</div></div>
    <div class="card kpi-card"><div class="label">平均执行</div><div class="value">6.4<small>min</small></div><div class="foot">含跨层与交接</div></div>
    <div class="card kpi-card"><div class="label">回传成功率</div><div class="value" style="color:#86efac">99.2<small>%</small></div><div class="foot">待修复 ${store.outbox.totalReview}</div></div>
    <div class="card kpi-card"><div class="label">人工干预率</div><div class="value" style="color:#fcd34d">1.8<small>%</small></div><div class="foot">接管 / 人工完成</div></div>
  </div>

  <div class="grid side section">
    ${card({
    title: '任务趋势',
    hint: `${range.label} · 每${range.suffix}`,
    right: '<div class="legend"><span><i style="background:#34d399"></i>完成</span><span><i style="background:#fbbf24"></i>异常重试</span><span><i style="background:#f87171"></i>失败</span></div>',
    body: `${sparkCols(range.buckets)}
      <div class="spark-labels"><span>${range.label}起点</span><span>中点</span><span>当前</span></div>
      <div class="tiny muted-2 mt6">柱高为受理任务数；颜色段为完成 / 异常 / 失败。原型为固定伪随机序列。</div>`,
  })}
    <div class="vstack" style="gap:12px">
      ${card({ title: '等待原因分布', hint: '按等待时长占比', body: barRows(WAIT_REASONS) })}
      ${card({ title: '告警类别分布', hint: '活动 + 已恢复', body: barRows([
    { label: '设备', v: 9, tone: 'danger' },
    { label: '回传', v: 6, tone: 'warn' },
    { label: '调度', v: 4, tone: 'violet' },
    { label: '资源', v: 3, tone: 'warn' },
    { label: '链路', v: 2, tone: '' },
  ], ' 条') })}
    </div>
  </div>

  <div class="grid two section">
    ${card({
    title: '回传投递',
    hint: '09 §4 · A22',
    body: `<div class="grid three">
      <div><div class="tiny muted">成功率</div><div class="value" style="font-size:20px;color:#86efac">99.2%</div></div>
      <div><div class="tiny muted">待修复</div><div class="value" style="font-size:20px;color:#fca5a5">${store.outbox.totalReview}</div></div>
      <div><div class="tiny muted">重试分布</div><div class="tiny mono">1× 12 · 2× 4 · ≥3× 2</div></div>
    </div>
    <div class="mt10">${barRows([
    { label: 'WMS-01 送达', v: 412, tone: 'ok' },
    { label: 'WMS-01 待修复', v: 1, tone: 'danger' },
    { label: 'WMS-02 送达', v: 137, tone: 'ok' },
    { label: 'WMS-02 待修复', v: 1, tone: 'danger' },
  ], ' 条')}</div>
    <div class="tiny muted mt6">数据源：Outbox 投递记录；当前无历史聚合接口，指标为占位值。</div>`,
  })}
    ${card({
    title: '充电与补能',
    hint: '05 §1 对照指标 · A07',
    body: `<div class="grid three">
      <div><div class="tiny muted">充电排队 P95</div><div class="value" style="font-size:20px">6.2<small>min</small></div></div>
      <div><div class="tiny muted">补电绕行</div><div class="value" style="font-size:20px">48<small>m/次</small></div></div>
      <div><div class="tiny muted">低电量保护触发</div><div class="value" style="font-size:20px;color:#fcd34d">2<small>次/日</small></div></div>
    </div>
    <div class="mt10">${barRows([
    { label: '桩 A-01 可用', v: 92, tone: 'ok' },
    { label: '桩 A-02 故障', v: 8, tone: 'danger' },
    { label: '补电排队占比', v: 14, tone: 'warn' },
  ])}</div>
    <div class="tiny muted mt6">口径待现场签字（Q4）；桩故障与保护触发需联动 05 §1 决策记录。</div>`,
  })}
  </div>

  <div class="grid two section">
    ${card({
    title: '车辆利用率',
    hint: '工作时长 / 在线时长',
    body: barRows(vehicleUse.map((v) => ({ label: v.label, v: v.v, tone: v.tone }))),
  })}
    ${card({
    title: '指标口径',
    hint: '与 06 §2 / §4 验收口径对齐',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '指标', render: (k) => `<span class="small strong">${esc(k.name)}</span>` },
        { label: '定义', render: (k) => `<span class="tiny">${esc(k.def)}</span>` },
        { label: '数据来源', render: (k) => `<span class="tiny mono">${esc(k.source)}</span>` },
        { label: '现状', render: (k) => badge(k.now, 'warn') },
      ],
      rows: KPI_DEFS,
    }),
  })}
  </div>

  <div class="section">${apiPanel([
    { path: 'GET /reports/tasks?from=&to=&groupBy=', status: 'none', note: '无报表接口；需新增聚合查询或离线汇总表' },
    { path: 'GET /reports/outbox?from=&to=', status: 'none', note: '无回传历史聚合；只能读当前积压快照' },
    { path: 'GET /reports/charging?from=&to=', status: 'none', note: '无充电对照指标（排队 P95 / 绕行 / 保护触发）采集与聚合' },
    { path: 'gRPC OpsStatus.GetBusinessHealth', status: 'grpc', note: '仅当前时点计数（活动/等待/执行/失败），无历史区间' },
    { path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', status: 'existing', note: '现有：回传积压快照，可推导当前质量但无历史成功率' },
    { path: 'GET /api/v1/sites/{siteId}/ops/audit', status: 'existing', note: '现有：审计可分页查询，可作为人工干预与导出审计的原始数据' },
    { path: 'RPO / RTO 演练报表', status: 'none', note: '验收记录目前为文档交付物，无系统化存储与查询' },
  ])}</div>`;
}

export function mount(root, store) {
  root.querySelectorAll('[data-range]').forEach((el) => {
    el.addEventListener('click', () => { RANGE = el.getAttribute('data-range'); store.emit(); });
  });
  root.querySelector('#exportCsv')?.addEventListener('click', () => downloadCsv(store));
}
