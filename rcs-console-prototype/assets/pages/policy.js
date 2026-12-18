// 调度策略与参数
import {
  card, table, badge, kv, notice, apiPanel, esc, toast, confirmDialog,
} from '../ui.js';

export const meta = {
  title: '调度策略与参数',
  group: '配置',
  subtitle: '任务分配 / 路径 / 交通 / 充电四类策略的实现版本、回退基线与参数；参数键取自核心 policy 包。',
};

const KIND_LABEL = {
  assignment: ['任务分配', 'assignment'],
  route: ['路径规划', 'route'],
  traffic: ['交通管制', 'traffic'],
  charging: ['智能充电', 'charging'],
};

function paramForm(store, p) {
  const disabled = store.can('policy.publish') ? '' : 'disabled';
  if (!p.defs.length) {
    return `<div class="tiny muted">${esc(p.note || '当前实现无可调参数。')}</div>`;
  }
  return `<div class="form-grid">
    ${p.defs.map((d) => {
    const v = p.params[d.key] ?? '';
    return `<div class="field mb0">
        <label>${esc(d.label)} <span class="mono tiny muted-2">${esc(d.key)}</span></label>
        <input type="number" data-param="${esc(d.key)}" value="${esc(v)}" step="${d.step || 1}"
          ${d.min != null ? `min="${d.min}"` : ''} ${d.max != null ? `max="${d.max}"` : ''} ${disabled}>
        <div class="help">${d.unit ? `单位 ${esc(d.unit)} · ` : ''}范围 ${d.min ?? '—'} ~ ${d.max ?? '—'}${d.help ? ` · ${esc(d.help)}` : ''}</div>
      </div>`;
  }).join('')}
  </div>`;
}

export function render(store) {
  const canPublish = store.can('policy.publish');

  return `
  <div class="page-head">
    <div>
      <h1>调度策略与参数</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <button class="btn ghost" data-go="#/maps">发布与回退</button>
      <button class="btn" data-go="#/reports">效果对照</button>
    </div>
  </div>

  ${notice('', '发布方式：策略是发布组合中的一个文档', 'StrategyDocument 与地图、设备配置、Lua 流程同属发布包；参数变更需随 <span class="mono">RequestRelease</span> 激活后生效，任务受理时固定 <span class="mono">policyRevision</span>。停用主实现时核心自动启用已声明的回退基线（13 §5.1）。')}

  <div class="section mt14" style="display:grid;grid-template-columns:repeat(auto-fit,minmax(468px,1fr));gap:12px">
    ${store.policies.map((p) => card({
    title: `${KIND_LABEL[p.kind][0]}策略`,
    hint: `<span class="mono">${esc(p.policyId)}@${esc(p.implementationVersion)}</span>`,
    right: `${p.enabled ? badge('主实现启用', 'ok') : badge('已停用', 'warn')}${p.dirty ? badge('待发布', 'warn') : ''}`,
    body: `
        <div class="hstack mb10 tiny muted">
          <span>类别 <span class="mono">${esc(KIND_LABEL[p.kind][1])}</span></span>
          <span>· 接口版本 <span class="mono">${esc(p.interfaceVersion)}</span></span>
          <span>· 回退 <span class="mono">${esc(p.fallbackPolicyId)}@${esc(p.fallbackImplementationVersion)}</span></span>
        </div>
        ${paramForm(store, p)}
        ${p.note ? `<div class="tiny muted mt10">${esc(p.note)}</div>` : ''}
        <div class="hstack mt14">
          <button class="btn sm" data-save="${esc(p.kind)}" ${canPublish ? '' : 'title="需要 policy.publish"'}>校验并暂存</button>
          <button class="btn sm primary ${canPublish ? '' : 'disabled'}" data-pub="${esc(p.kind)}">提交发布</button>
          ${p.publishedAt ? `<span class="tiny muted-2">上次发布 ${p.publishedAt.toLocaleTimeString('zh-CN')}</span>` : ''}
        </div>`,
  })).join('')}
  </div>

  <div class="grid two section">
    ${card({
    title: '调度域覆盖',
    hint: '域覆盖优先、站点默认补齐',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '域', render: (d) => `<span class="mono">${esc(d.domainId)}</span> <span class="tiny muted">${esc(d.name)}</span>` },
        { label: '状态', render: (d) => (d.state === 'active' ? badge('active', 'ok') : badge('frozen', 'danger')) },
        { label: '派发代次', render: (d) => `<span class="mono tiny">${d.dispatchEpoch}</span>` },
        { label: '分配策略', render: () => '<span class="mono tiny">继承站点</span>' },
        { label: '充电策略', render: (d) => (d.domainId === 'D-F2B' ? '<span class="mono tiny">baseline.fixed@1.0（覆盖）</span>' : '<span class="mono tiny">继承站点</span>') },
      ],
      rows: store.domains,
    }),
  })}
    ${card({
    title: '参数与生效口径',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.95">
      <li>分配参数：<span class="mono">maxCandidatesPerTask</span> ≥ 1；四个权重 ≥ 0，超出返回 <span class="mono">INVALID_PARAMS</span></li>
      <li>充电参数：三个电量为 0–100，且 <span class="mono">reserveThreshold ≤ idleThreshold</span>；<span class="mono">energyPerTask ≥ 0</span></li>
      <li>路径与交通当前实现无参数；切换实现版本即切换算法，回退由核心在停用时接管</li>
      <li>策略计算受工作池与预算约束，超预算时使用基线策略并记录（A14）</li>
      <li>参数发布的审批与审计：发布人、站点、动作、前后值均需落审计；原型仅模拟</li>
    </ul>`,
  })}
  </div>

  <div class="section mt14">${card({
    title: '最近决策（只读）',
    hint: '13 §5.3 · 策略版本 / 快照摘要 / 落选原因',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '时间', render: (d) => `<span class="tiny mono">${new Date(d.at).toLocaleTimeString('zh-CN')}</span>` },
        { label: '类别', render: (d) => badge(KIND_LABEL[d.kind][0], 'info', 'mono') },
        { label: '策略版本', render: (d) => `<span class="mono tiny">${esc(d.policyRevision)}</span>` },
        { label: '快照摘要', render: (d) => `<span class="mono tiny">${esc(d.snapshotDigest)}</span>` },
        { label: '候选 / 命中', render: (d) => `<span class="tiny">${d.candidates} → <span class="mono">${esc(d.chosen)}</span></span>` },
        { label: '耗时', render: (d) => `<span class="mono tiny">${d.elapsedMs}ms</span>${d.fallback ? ` ${badge('降级基线', 'warn', 'mono')}` : ''}` },
        { label: '原因 / 落选', render: (d) => `<span class="tiny">${esc(d.reason)}</span>` },
      ],
      rows: store.decisions,
      empty: '暂无决策记录',
      emptyDesc: '任务分配、路径、交通与充电决策会在此留痕（原型模拟）',
    }),
  })}</div>

  <div class="section mt14">${apiPanel([
    { path: 'gRPC ReleaseActivation / MapRelease（StrategyDocument）', status: 'doc', note: '策略参数以 DraftDocument.strategy 随发布组合提交（release.proto 已定义）' },
    { path: 'POST /api/v1/sites/{siteId}/releases', status: 'existing', note: '现有：发布/回退入口，但原型未实现策略文档内容提交' },
    { path: 'GET /policies（读取当前策略与参数）', status: 'none', note: '无读取接口；policy_runtime_configs 表由核心内部使用' },
    { path: 'POST /policies/{kind}/validate · publish', status: 'none', note: '参数校验存在于 core/policy/config.go，但无 HTTP 出口' },
  ])}</div>`;
}

export function mount(root, store) {
  root.querySelectorAll('[data-save]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (!store.can('policy.publish')) { toast('403', '当前角色无 policy.publish 权限', 'danger'); return; }
      const kind = btn.getAttribute('data-save');
      const cardEl = btn.closest('.card');
      const params = {};
      cardEl.querySelectorAll('[data-param]').forEach((inp) => {
        const v = inp.value === '' ? '' : Number(inp.value);
        params[inp.getAttribute('data-param')] = v;
      });
      const r = store.savePolicy(kind, params);
      toast(r.ok ? '校验通过，已暂存' : '参数校验失败', r.msg, r.ok ? 'ok' : 'danger');
    });
  });

  root.querySelectorAll('[data-pub]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      if (!store.can('policy.publish')) { toast('403', '当前角色无 policy.publish 权限', 'danger'); return; }
      const kind = btn.getAttribute('data-pub');
      const p = store.policy(kind);
      const ok = await confirmDialog({
        title: `提交发布 ${KIND_LABEL[kind][0]}策略？`,
        message: '策略参数将作为 StrategyDocument 进入发布组合，经核心激活后对新任务生效；在途任务继续使用受理时固定的 policyRevision。',
        detail: `${notice('warn', '原型限制', '真实发布需 rcs-map 草稿与 rcs-core 激活；原型只模拟提交结果，不产生制品。')}`,
        confirmText: '提交发布',
        needPerm: 'policy.publish',
        session: store,
      });
      if (!ok) return;
      store.publishPolicy(kind);
      toast('已提交（模拟）', `${p.policyId}@${p.implementationVersion} 参数已标记发布`, 'warn');
    });
  });
}
