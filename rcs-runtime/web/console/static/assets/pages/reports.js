// 报表与统计：V1.1 运营只读版。
//
// 本版只保留有真实数据源的「回传积压」（GET /ops/outbox-backlog）。
// 完成率、准时率、等待 P95、回传成功率、充电排队/绕行等指标没有数据源，
// 样本值已删除，统一标注「V1.2 提供」，界面不出现任何编造数字。

import { api } from '../api.js';
import {
  pageHead, card, table, kpi, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, gapState, badge,
} from '../ui.js';

export const meta = {
  group: '治理',
  title: '报表与统计',
  subtitle: '只展示有数据源的实时回传积压；历史区间聚合指标无接口，V1.2 提供。',
  perm: 'report.read',
};

// PENDING_METRICS 列出被删除的编造指标：只给名称与缺口说明，不给任何数值。
const PENDING_METRICS = [
  ['任务完成率', '需按班次/区间聚合任务终态', 'V1.2 提供'],
  ['任务准时率', '需任务 dueAt 与完成时刻的区间聚合', 'V1.2 提供'],
  ['任务等待 P95', '需等待时长分布，现无历史采样', 'V1.2 提供'],
  ['回传成功率', '需回传投递历史聚合（现仅实时积压）', 'V1.2 提供'],
  ['充电排队 P95', '需充电桩排队与占用历史', 'V1.2 提供'],
  ['补电绕行/日', '需补电路径与任务路径的区间对比', 'V1.2 提供'],
];

function fmtAge(ms) {
  if (ms == null) return '—';
  const s = Math.round(Number(ms) / 1000);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  return `${Math.floor(s / 3600)}h`;
}

export function render() {
  return `
    ${pageHead(meta.title, meta.subtitle, '<button class="btn sm" disabled title="V1.1 只读版不提供报表导出（导出需记审计，V1.2 提供）">导出<span class="stub">V1.2 提供</span></button>')}
    <div data-page-slot>${loadingState('正在读取回传积压…')}</div>
    ${sourceBanner('live', '回传积压来自 GET /ops/outbox-backlog（真实）；其余统计指标无数据源，V1.1 只读版不展示。')}
    <div class="mt14">${card({
      title: '指标缺口（V1.2 提供）',
      hint: '无历史聚合接口',
      body: table({
        compact: true,
        columns: [
          { label: '指标', render: (r) => r[0] },
          { label: '缺口原因', cls: 'tiny', render: (r) => r[1] },
          { label: '提供版本', render: (r) => badge(r[2], 'warn') },
        ],
        rows: PENDING_METRICS,
      }),
    })}</div>
    <div class="mt14">${card({
      title: '历史区间聚合',
      hint: 'V1.2 提供',
      body: gapState('GET /reports/{tasks,outbox,charging}?from=&to=&groupBy= 均未实现（§7.1 第 10 条）；'
        + '投产前需按 Q4 签字确认指标口径与留存期限，V1.2 提供。'),
    })}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压现时值（本页唯一真实数据源）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/audit', note: '审计查询可用于投递/操作追溯' },
      { status: 'grpc', path: 'OpsStatus.GetBusinessHealth', note: '仅当前时点计数，无区间聚合' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/reports/tasks|outbox|charging', note: '历史区间聚合待建，V1.2 提供；V1.1 不展示样本值' },
    ], { note: 'Q4：报表口径与留存期限未定版；V1.1 只读版删除全部样本指标，仅保留有数据源的实时积压。' })}`;
}

export async function mount(root) {
  const slot = root.querySelector('[data-page-slot]');
  const load = async () => {
    slot.innerHTML = loadingState('正在读取 /ops/outbox-backlog…');
    try {
      const backlog = await api.outboxBacklog();
      slot.innerHTML = card({
        title: '回传积压现时值（真实）',
        hint: 'GET /ops/outbox-backlog',
        body: `<div class="grid kpi">
          ${kpi({ label: '未确认事件', value: backlog.totalPending ?? 0, meta: '全站' })}
          ${kpi({ label: '待修复事件', value: backlog.totalReview ?? 0, meta: '超过重试上限', tone: (backlog.totalReview || 0) > 0 ? 'warn' : '' })}
          ${kpi({ label: '最老积压', value: fmtAge(backlog.oldestAgeMs), meta: '未确认事件' })}
          ${kpi({ label: '目的端', value: (backlog.destinations || []).length, meta: '有积压的目的端数' })}
        </div>`,
      });
    } catch (err) {
      slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '回传积压读取失败')}</div></div>`;
      bindRetry(slot, load);
    }
  };
  await load();
}
