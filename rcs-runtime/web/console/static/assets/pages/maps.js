// 地图与版本发布：只读查看（真实接口）。
//
// 现有 HTTP：草稿 CRUD、校验、发布/回退（写）、GET /releases 列表、GET /releases/{id}、
// /ui/ 与 /ui/next/ 编辑器入口。本版只接「列表 + 详情」两条只读路由；
// 发布/回退/排空复核属写操作，本期不实现，按钮置灰并标注。

import { api } from '../api.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, loadingState, errorState,
  bindRetry, esc, releaseBadge, severityBadge, openDrawer, toast, badge,
} from '../ui.js';

export const meta = {
  group: '配置',
  title: '地图与版本发布',
  subtitle: '草稿→校验→发布→核心判定排空→激活/拒绝→回退；本版只读查看发布列表与激活状态。',
  perm: 'map.read',
  needsCreds: true,
};

const STATES = [
  { value: '', label: '全部状态' },
  { value: 'PENDING', label: 'PENDING' },
  { value: 'VALIDATING', label: 'VALIDATING' },
  { value: 'WAITING_DRAIN', label: 'WAITING_DRAIN' },
  { value: 'ACTIVE', label: 'ACTIVE' },
  { value: 'REJECTED', label: 'REJECTED' },
  { value: 'SUPERSEDED', label: 'SUPERSEDED' },
];

function fmtTime(v) {
  if (!v) return '—';
  return new Date(v).toLocaleString('zh-CN', { hour12: false });
}

function rowsHtml(list) {
  if (!list.length) {
    return `<tr><td class="empty-row" colspan="8">当前筛选条件下没有发布记录
      <div class="tiny muted-2 mt6">发布受理后状态为 PENDING，按 activationId 轮询；排空阻断来自 ReleaseView.issues，不由前端清空</div></td></tr>`;
  }
  return list.map((r) => `<tr class="clickable" data-activation="${esc(r.activationId)}">
    <td class="mono">${esc(r.activationId)}</td>
    <td class="mono tiny">${esc(r.releaseId)}</td>
    <td>${releaseBadge(r.state)}</td>
    <td class="tiny mono">${esc(fmtTime(r.createdAt))}</td>
    <td class="mono tiny">${esc(r.requestedBy || '—')}</td>
    <td class="mono tiny">${esc(r.draftId ? `${r.draftId}@${r.draftRevision}` : '—')}</td>
    <td class="num">${(r.issues || []).length || '—'}</td>
    <td class="nowrap">${(r.issues || []).some((i) => i.severity === 'SEVERITY_BLOCKING') ? badge('含阻断', 'danger') : ''}
      <button class="btn sm ghost" data-activation="${esc(r.activationId)}">详情</button></td>
  </tr>`).join('');
}

export function render() {
  return `
    ${pageHead(meta.title, meta.subtitle, `
      <button class="btn sm" data-reload>刷新</button>
      <a class="btn sm ghost" href="/ui/next/" target="_blank" rel="noopener">打开地图编辑器 /ui/next/</a>
      <a class="btn sm ghost" href="/ui/" target="_blank" rel="noopener">旧版 /ui/</a>
      <button class="btn sm" disabled title="发布/回退属写操作，V1.1 只读版不提供">提交发布<span class="stub">只读版</span></button>
      <button class="btn sm" disabled title="回退属写操作，V1.1 只读版不提供">回退<span class="stub">只读版</span></button>`)}
    <div data-page-slot>${loadingState('正在读取发布列表…')}</div>
    <div class="mt14">${notice('', 'Q8 入口关系',
      '地图编辑器（<span class="mono">/ui/</span> 与 <span class="mono">/ui/next/</span>）与本工作台为跳转关系，共享同一 Bearer 会话；'
      + '三态由 rcs-api 的 <span class="mono">RCS_MAP_UI</span> 配置决定（legacy / new / both），控制台无法从接口读取当前模式，故两个入口都保留。')}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/releases', note: '发布/激活历史列表（本页真实读取，支持 state/pageSize/pageToken）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/releases/{activationId}', note: '激活状态与 ReleaseView.issues（详情抽屉）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/releases', note: '发布与回退（写，本版不实现；需 expectedActiveActivationId）' },
      { status: 'existing', path: 'POST .../map-drafts/{draftId}/validate · PATCH documents', note: '校验与保存（写，本版不实现）' },
      { status: 'existing', path: 'GET /ui/ · GET /ui/next/', note: '地图编辑器入口，RCS_MAP_UI 三态注册' },
      { status: 'none', path: 'POST /domains/{id}/release-drain-review', note: '「请求核心复核排空」无独立路由；排空由核心判定并回写 ReleaseView.issues' },
    ], { note: '写操作（发布/回退/校验/保存）V1.1 只读版一律不接入，按钮置灰并标注「只读版」。' })}`;
}

function renderList(reply) {
  return `${sourceBanner('live', '发布列表与激活状态来自 rcs-api 现有地图发布路由（只读）。')}
    <div class="mt14">${card({
      title: '发布与激活记录',
      hint: `共 ${reply.totalCount || (reply.releases || []).length} 条`,
      right: `<select class="select" id="relState">${STATES.map((s) => `<option value="${s.value}">${esc(s.label)}</option>`).join('')}</select>
        <select class="select" id="relSize">
          <option value="20">20 条/页</option><option value="50">50 条/页</option><option value="100">100 条/页</option>
        </select>`,
      body: `<div class="table-wrap"><table class="data"><thead><tr>
          <th>activationId</th><th>releaseId</th><th>状态</th><th>创建时间</th><th>发起人</th><th>草稿@修订</th><th>问题数</th><th>操作</th>
        </tr></thead><tbody id="relRows">${rowsHtml(reply.releases || [])}</tbody></table></div>
        ${reply.nextPageToken ? notice('', '还有更多记录', '列表使用 pageToken 游标分页；本页只取首页，翻页留待列表组件完善。') : ''}`,
    })}</div>`;
}

export async function mount(root, ctx) {
  const slot = root.querySelector('[data-page-slot]');
  const reload = () => mount(root, ctx);
  const reloadBtn = root.querySelector('[data-reload]');
  if (reloadBtn) reloadBtn.addEventListener('click', reload);

  const load = async (params = {}) => {
    slot.innerHTML = loadingState('正在读取 /releases…');
    try {
      const reply = await api.releases({ pageSize: 20, ...params });
      slot.innerHTML = renderList(reply);
    } catch (err) {
      slot.innerHTML = `<div class="card"><div class="card-body">${errorState(err, '发布列表读取失败（rcs-map 未配置时返回 503）')}</div></div>`;
      bindRetry(slot, reload);
      return;
    }
    const stateSel = slot.querySelector('#relState');
    const sizeSel = slot.querySelector('#relSize');
    if (stateSel) {
      stateSel.value = params.state || '';
      stateSel.addEventListener('change', () => load({ state: stateSel.value, pageSize: Number(sizeSel.value) }));
    }
    if (sizeSel) sizeSel.addEventListener('change', () => load({ state: stateSel.value, pageSize: Number(sizeSel.value) }));
  };

  bindDetail(root);
  await load();

  root.addEventListener('click', (e) => {
    const btn = e.target.closest('button[disabled]');
    if (btn) toast('只读版', '发布/回退属写操作，V1.1 只读版不提供', 'warn');
  });
}

// bindDetail 绑定发布详情的行点击（事件委托，仅绑定一次）。
function bindDetail(root) {
  root.addEventListener('click', async (e) => {
    const row = e.target.closest('[data-activation]');
    if (!row) return;
    const activationId = row.getAttribute('data-activation');
    openDrawer({ title: `发布详情 · ${activationId}`, body: loadingState('正在读取激活状态…') });
    try {
      const view = await api.release(activationId);
      const issues = view.issues || [];
      const drawerBody = document.querySelector('.drawer-body');
      if (!drawerBody) return;
      drawerBody.innerHTML = `
        ${kv([
          ['activationId', `<span class="mono">${esc(view.activationId)}</span>`],
          ['releaseId', `<span class="mono">${esc(view.releaseId)}</span>`],
          ['state', releaseBadge(view.state)],
          ['activeActivationId', `<span class="mono">${esc(view.activeActivationId || '—')}</span>`],
        ])}
        <div class="mt14">${card({
          title: 'ReleaseView.issues',
          hint: '阻断只能由核心释放，前端不得清空',
          body: table({
            compact: true,
            columns: [
              { label: '级别', render: (i) => severityBadge(i.severity) },
              { label: 'code', cls: 'mono tiny', key: 'code' },
              { label: '对象', cls: 'mono tiny', render: (i) => esc(i.objectId || i.subject || '—') },
              { label: '字段', cls: 'mono tiny', key: 'fieldPath' },
              { label: '说明', cls: 'tiny', key: 'message' },
            ],
            rows: issues,
            empty: '无校验问题',
            emptyDesc: 'issues 为空不代表已激活；仍需核心判定排空。',
          }),
          flush: true,
        })}</div>
        <div class="mt14">${notice('warn', '排空复核无独立接口',
          'WAITING_DRAIN 由核心根据在途任务判定；页面只轮询 ReleaseView。'
          + '「请求核心复核排空」没有独立 HTTP 路由，本版不提供该按钮，避免误导为可绕过核心。')}</div>`;
    } catch (err) {
      const drawerBody = document.querySelector('.drawer-body');
      if (drawerBody) drawerBody.innerHTML = errorState(err);
    }
  });
}
