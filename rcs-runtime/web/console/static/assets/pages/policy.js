// 调度策略与参数：只读读取（现有接口）。
//
// 现有 HTTP：GET /policy-config（读当前策略版本与四类算法配置，接受策略令牌或只读运维令牌）。
// 写入 PUT /policy-configs/{kind} 属写操作，本期不实现（Q5 策略审批流未定稿）。
// 决策记录/回放无出口，页面显式标注而不编造。

import { api } from '../api.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, badge, emptyState, jsonBlock, toast,
} from '../ui.js';

export const meta = {
  group: '配置',
  title: '调度策略与参数',
  subtitle: '参数变更可解释、可回退、可审计；本版只读当前策略配置，写入未开放。',
  perm: 'policy.read',
  needsCreds: true,
};

function configsTable(configs) {
  return table({
    compact: false,
    columns: [
      { label: 'kind', render: (c) => `<span class="mono">${esc(c.kind)}</span>` },
      { label: 'domainId', cls: 'mono tiny', key: 'domainId' },
      { label: 'policyId', cls: 'mono tiny', key: 'policyId' },
      { label: '实现版本', cls: 'mono tiny', key: 'implementationVersion' },
      { label: '接口版本', cls: 'mono tiny', key: 'interfaceVersion' },
      { label: '兜底策略', render: (c) => `<span class="mono tiny">${esc(c.fallbackPolicyId || '—')}</span>
        <div class="tiny muted-2">${esc(c.fallbackImplementationVersion || '')}</div>` },
      { label: '启用', render: (c) => (c.enabled ? badge('enabled', 'ok') : badge('disabled', 'warn')) },
      { label: '来源', render: (c) => (c.inherited ? badge('继承', '') : badge('本域', 'info')) },
      { label: '参数', render: (c) => Object.keys(c.parameters || {}).length
        ? `<details><summary class="tiny">${Object.keys(c.parameters).length} 项</summary>${jsonBlock(c.parameters)}</details>`
        : '<span class="muted-2">—</span>' },
    ],
    rows: configs,
    empty: '当前版本没有策略配置',
    emptyDesc: '可能尚未写入策略，或 domainId 过滤无匹配；写入接口本期未开放。',
  });
}

function renderLive(view) {
  return `${sourceBanner('live', '策略配置来自 GET /policy-config（只读）；参数键名对齐 internal/core/policy/config.go。')}
    <div class="mt14">${card({
      title: '当前策略版本',
      hint: '写入体系未开放',
      body: kv([
        ['policyRevision', `<span class="mono">${esc(view.policyRevision)}</span>`],
        ['latestRevision', `<span class="mono">${esc(view.latestRevision)}</span>`],
        ['配置数量', esc((view.configs || []).length)],
        ['读取范围', view.policyRevision === view.latestRevision ? '最新版本' : `历史版本（最新 ${esc(view.latestRevision)}）`],
      ]),
    })}</div>
    <div class="mt14">${card({ title: '四类算法配置', body: configsTable(view.configs || []), flush: true })}</div>
    <div class="mt14">${notice('', 'Q5：策略写入与审批',
      'Q5 尚未定稿（独立审批流 vs 随发布组合审批）；本版只读，<strong>不提供</strong>参数编辑、校验提交或发布按钮。'
      + '策略文档随地图发布组合的写入路径（ReleaseActivation + StrategyDocument）也属写操作，本期不接。')}</div>`;
}

export function render(ctx) {
  return `
    ${pageHead(meta.title, meta.subtitle, `
      <input class="input" id="polDomain" placeholder="domainId（可选）" style="min-width:160px">
      <input class="input" id="polRevision" placeholder="revision（可选）" style="min-width:120px">
      <button class="btn sm primary" data-pol-load>读取</button>
      <button class="btn sm" disabled title="策略写入属写操作，V1.1 只读版不提供">保存草稿<span class="stub">只读版</span></button>
      <button class="btn sm" disabled title="策略写入属写操作，V1.1 只读版不提供">发布<span class="stub">只读版</span></button>`)}
    <div data-page-slot>${loadingState('正在读取策略配置…')}</div>
    <div class="mt14">${card({
      title: '最近决策与回放',
      hint: '无查询出口',
      body: emptyState('决策记录不可读',
        '算法决策记录/回放摘要无后端接口（§7.1 第 9 条）；本版不展示推测的决策依据。'),
    })}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/policy-config', note: '读取当前/历史策略版本（本页真实读取，需策略令牌或只读运维令牌）' },
      { status: 'existing', path: 'PUT /api/v1/sites/{siteId}/policy-configs/{kind}', note: '写入/移除（写，本版不实现；Q5 未定稿）' },
      { status: 'doc', path: 'ReleaseActivation.ActivateRelease + StrategyDocument', note: '策略随发布组合提交，属写路径' },
      { status: 'none', path: 'GET /policies/{kind}/decisions', note: '决策记录与回放待建' },
    ], { note: '读取需要 RCS_API_POLICY_ADMIN_TOKENS 或 RCS_API_ADMIN_TOKENS 中登记的令牌；未配置时返回 503 POLICY_ADMIN_DISABLED。' })}`;
}

export async function mount(root, ctx) {
  const slot = root.querySelector('[data-page-slot]');
  const domainEl = root.querySelector('#polDomain');
  const revEl = root.querySelector('#polRevision');

  const load = async () => {
    slot.innerHTML = loadingState('正在读取 /policy-config…');
    try {
      const view = await api.policyConfig({
        domainId: domainEl.value.trim(),
        revision: revEl.value.trim(),
      });
      slot.innerHTML = renderLive(view);
    } catch (err) {
      slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '策略读取失败（可能是策略/运维令牌未配置）')}</div></div>`;
      bindRetry(slot, load);
    }
  };

  root.querySelector('[data-pol-load]').addEventListener('click', load);
  revEl.addEventListener('keydown', (e) => { if (e.key === 'Enter') load(); });
  root.addEventListener('click', (e) => {
    const btn = e.target.closest('button[disabled]');
    if (btn) toast('只读版', '策略写入 V1.1 只读版不提供', 'warn');
  });
  await load();
}
