// 报表与统计：只读骨架。
//
// 现状：只有 /ops/outbox-backlog 与 /ops/audit 的现时数据；历史区间聚合（任务/回传/充电）
// 与汇总表无接口（§7.1 第 10 条），口径与留存待 Q4 定稿。本页真实读取积压聚合，
// 其余指标用原型样本兜底并标注「口径待定」。

import { api } from '../api.js';
import { REPORTS } from '../fixtures.js';
import {
  pageHead, card, kpi, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, emptyState,
} from '../ui.js';

export const meta = {
  group: '治理',
  title: '报表与统计',
  subtitle: '指标口径、回传投递与充电补能对照；历史聚合接口未落地，口径待 Q4。',
  perm: 'report.read',
  mock: true,
};

function fmtAge(ms) {
  if (ms == null) return '—';
  const s = Math.round(Number(ms) / 1000);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  return `${Math.floor(s / 3600)}h`;
}

export function render() {
  return `
    ${pageHead(meta.title, meta.subtitle, '<button class="btn sm" disabled title="报表导出接口待建（导出需记审计）">导出<span class="stub">待接入</span></button>')}
    <div data-page-slot>${loadingState('正在读取回传积压…')}</div>
    ${sourceBanner('mock', '回传积压为真实读取；任务/回传/充电历史聚合为原型样本，口径待 Q4 定稿。')}
    <div class="mt14">${card({
      title: '任务与回传指标（原型样本 · 口径待定）',
      hint: '无历史聚合接口',
      body: `<div class="grid kpi">
        ${kpi({ label: '任务完成率', value: `${Math.round(REPORTS.tasks.succeeded / REPORTS.tasks.total * 100)}%`, meta: `${REPORTS.tasks.succeeded}/${REPORTS.tasks.total}（样本）` })}
        ${kpi({ label: '准时率', value: `${Math.round(REPORTS.tasks.onTimeRate * 100)}%`, meta: '样本值' })}
        ${kpi({ label: '等待 P95', value: `${REPORTS.tasks.waitP95Sec}s`, meta: '样本值' })}
        ${kpi({ label: '回传成功率', value: `${Math.round(REPORTS.outbox.successRate * 100)}%`, meta: '样本值' })}
        ${kpi({ label: '充电排队 P95', value: `${REPORTS.charging.queueP95Min}m`, meta: '样本值' })}
        ${kpi({ label: '补电绕行/日', value: REPORTS.charging.detourPerDay, meta: '样本值' })}
      </div>`,
    })}</div>
    <div class="mt14">${card({
      title: '历史区间聚合',
      hint: '待建',
      body: emptyState('区间报表不可用',
        'GET /reports/{tasks,outbox,charging}?from=&to=&groupBy= 均未实现（§7.1 第 10 条）；'
        + '投产前需按 Q4 签字确认指标口径与留存期限。'),
    })}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压现时值（本页真实读取）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/audit', note: '审计查询可用于投递/操作追溯' },
      { status: 'grpc', path: 'OpsStatus.GetBusinessHealth', note: '仅当前时点计数，无区间聚合' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/reports/tasks|outbox|charging', note: '历史区间聚合待建，本页其余指标为原型样本' },
    ], { note: 'Q4：报表口径与留存期限未定版；本页不把样本值标为真实统计。' })}`;
}

export async function mount(root, ctx) {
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
