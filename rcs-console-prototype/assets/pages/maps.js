// 地图与版本发布：草稿 → 校验 → 发布 → 排空 → 激活 → 回退
import {
  card, table, badge, kv, notice, apiPanel, releaseBadge, severityBadge, esc, toast,
  openModal, confirmDialog, emptyState, flow, outcomeBadge,
} from '../ui.js';
import { renderMapFocus } from '../map.js';

export const meta = {
  title: '地图与版本发布',
  group: '配置',
  subtitle: '草稿 CAS 保存、组合校验、发布受理（202）、排空后原子激活、按历史版本回退。',
};

const p2 = (n) => String(n).padStart(2, '0');
function ts(d) {
  if (!d) return '—';
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getMonth() + 1)}-${p2(x.getDate())} ${p2(x.getHours())}:${p2(x.getMinutes())}`;
}

const STATION_BINDINGS = [
  { sourceId: 'WMS-01', externalStationCode: 'PICK-01', layer: 1, stationPointId: 'F1-A/PICK-01', externalResourceId: 'WH2F-001-01' },
  { sourceId: 'WMS-01', externalStationCode: 'CONV-02', layer: 2, stationPointId: 'F2-B/CONV-2', externalResourceId: 'WH2F-014-02' },
  { sourceId: 'WMS-01', externalStationCode: 'DROP-01', layer: 1, stationPointId: 'F1-B/DROP-01', externalResourceId: 'WH2F-008-01' },
  { sourceId: 'WMS-02', externalStationCode: 'PICK-02', layer: 1, stationPointId: 'F1-A/PICK-02', externalResourceId: null },
];

const DOC_TYPE = {
  map: ['地图', 'info'], deviceProfile: ['设备配置', 'violet'], workflow: ['Lua 流程', 'warn'], strategy: ['策略', 'ok'],
};

function draftItem(store, d, selected) {
  const blockers = d.issues.filter((i) => i.severity === 'BLOCKER' || i.severity === 'ERROR').length;
  return `<div class="pointer" data-draft="${esc(d.draftId)}" style="padding:10px 11px;border:1px solid ${selected ? 'rgba(58,182,232,0.45)' : 'var(--line)'};border-radius:9px;margin-bottom:8px;background:${selected ? 'rgba(58,182,232,0.08)' : 'rgba(255,255,255,0.012)'}">
    <div class="hstack" style="justify-content:space-between">
      <span class="small strong">${esc(d.title)}</span>
      ${validationBadge(d)}
    </div>
    <div class="tiny muted mono mt6">${esc(d.draftId)}@${d.draftRevision} · base ${esc(d.baseReleaseId)}</div>
    <div class="tiny muted-2 mt6">${esc(d.author)} · ${ts(d.updatedAt)} · 问题 ${d.issues.length}（阻断 ${blockers}）</div>
  </div>`;
}

function validationBadge(d) {
  if (d.validationState === 'released') return badge('已发布', 'ok');
  if (d.validationState === 'passed') return badge('校验通过', 'ok');
  if (d.validationState === 'failed') return badge('校验未通过', 'danger');
  if (d.validationState === 'stale') return badge('待重新校验', 'warn');
  return badge('未校验', '');
}

function validationFlow(d) {
  const validated = d.validationState === 'passed';
  const failed = d.validationState === 'failed';
  const released = d.validationState === 'released';
  return flow([
    { name: '编辑草稿', meta: `${esc(d.draftId)}@${d.draftRevision}`, state: 'done' },
    { name: '组合校验', meta: 'ValidateDraft', state: failed ? 'blocked' : validated || released ? 'done' : 'active' },
    { name: '提交发布', meta: 'RequestRelease → 202', state: released ? 'done' : 'active' },
    { name: '排空与激活', meta: 'WAITING_DRAIN → ACTIVE', state: released ? 'done' : '' },
    { name: '回退可用', meta: 'rollbackReleaseId', state: '' },
  ]);
}

function draftTab(store) {
  const d = store.draft(store.selectedDraftId) || store.drafts[0];
  if (!d) return emptyState('暂无草稿', '从已发布版本创建草稿后再编辑；首次建站可创建空草稿。');
  const blockers = d.issues.filter((i) => i.severity === 'BLOCKER' || i.severity === 'ERROR');
  const canEdit = store.can('map.edit');
  const canPublish = store.can('map.publish');

  return `
  <div style="display:grid;grid-template-columns:300px minmax(0,1fr);gap:12px" class="map-draft-grid">
    <div>
      ${card({
    title: '草稿',
    hint: `${store.drafts.length} 个`,
    right: canEdit ? '<button class="btn sm ghost" id="newDraft">新建</button>' : '',
    body: store.drafts.map((x) => draftItem(store, x, x.draftId === d.draftId)).join(''),
  })}
      ${card({
    title: '发布说明',
    hint: '08 §5 / 18 §6',
    body: `<ul class="tiny" style="margin:0;padding-left:16px;color:var(--muted);line-height:1.9">
      <li>草稿以 expectedDraftRevision 比较更新，冲突返回 409</li>
      <li>发布引用准确草稿版本，受理返回 202 + activationId</li>
      <li>涉及占用与车端地图互斥的变更需排空后激活</li>
      <li>回退是对历史 releaseId 发起新的激活，走同一检查</li></ul>`,
  })}
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
    title: `${d.title}`,
    hint: `${d.draftId}@${d.draftRevision}`,
    right: `<button class="btn sm" id="validateBtn">校验</button>
      <button class="btn sm primary ${canPublish ? '' : 'disabled'}" id="publishBtn" ${canPublish ? '' : 'title="需要 map.publish"'}>提交发布</button>`,
    body: `${validationFlow(d)}
      <div class="divider"></div>
      ${kv([
      ['baseReleaseId', `<span class="mono">${esc(d.baseReleaseId)}</span>`],
      ['draftRevision', `<span class="mono">${d.draftRevision}</span>`],
      ['最近校验', d.lastValidation ? `${ts(d.lastValidation.at)} · 阻断 ${d.lastValidation.blockers}` : '尚未校验'],
      ['编辑人', esc(d.author)],
    ], true)}`,
  })}

      ${card({
    title: '文档清单（DraftDocument）',
    hint: '地图 / 设备配置 / 流程 / 策略同一发布组合',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: 'documentId', render: (x) => `<span class="mono">${esc(x.documentId)}</span>` },
        { label: '类型', render: (x) => badge(DOC_TYPE[x.type][0], DOC_TYPE[x.type][1]) },
        { label: '标题', render: (x) => esc(x.title) },
        { label: '说明', render: (x) => `<span class="tiny muted">${esc(x.meta)}</span>` },
        { label: '', render: () => `<button class="btn sm ghost" data-doc>查看</button>` },
      ],
      rows: d.documents,
    }),
  })}

      ${blockers.length ? notice('danger', `校验未通过：${blockers.length} 个阻断问题`, '发布被拒绝；修复后草稿修订递增，必须重新校验再发布。') : ''}

      ${card({
    title: '校验问题（ValidationReport.issues）',
    hint: 'Issue{code, subject, message}',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '界面分级', render: (i) => severityBadge(i.severity) },
        { label: 'code', render: (i) => `<span class="mono tiny">${esc(i.code)}</span>` },
        { label: 'subject', render: (i) => `<span class="mono tiny">${esc(i.subject)}</span>` },
        { label: 'message', render: (i) => `<span class="small">${esc(i.message)}</span>` },
        { label: '', render: (i) => `<div class="hstack"><button class="btn sm ghost" data-locate="${esc(i.code)}">定位</button>${i.fixable ? `<button class="btn sm" data-fix="${esc(i.code)}">修复</button>` : '<span class="tiny muted-2">需现场确认</span>'}</div>` },
      ],
      rows: d.issues,
      empty: '无问题',
      emptyDesc: '当前修订通过结构与通行校验',
    }),
  })}

      ${card({
    title: '地图预览与问题定位',
    hint: '示意：F2-B 滚筒线区域',
    body: `${renderMapFocus({ draft: d, issues: d.issues })}
      <div class="tiny muted mt6">预览基于静态配置，不计入实时队列、临时禁行或资源预约（18 §4.2）。</div>`,
  })}

      ${card({
    title: '库位映射（ExternalStationBinding）',
    hint: 'sourceId + externalStationCode + layer → stationPointId',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: 'sourceId', render: (b) => `<span class="mono tiny">${esc(b.sourceId)}</span>` },
        { label: 'Station', render: (b) => `<span class="mono tiny">${esc(b.externalStationCode)}</span>` },
        { label: 'layer', cls: 'num', render: (b) => b.layer },
        { label: 'stationPointId', render: (b) => `<span class="mono tiny">${esc(b.stationPointId)}</span>` },
        { label: 'externalResourceId', render: (b) => `<span class="mono tiny">${esc(b.externalResourceId || '—')}</span>` },
      ],
      rows: STATION_BINDINGS,
    }),
  })}
    </div>
  </div>`;
}

function releasesTab(store) {
  const actId = store.selectedActivationId || store.releases[0].activationId;
  const r = store.release(actId) || store.releases[0];
  const blockers = store.drainBlockers;

  const stateFlow = flow([
    { name: 'PENDING', meta: '已受理', state: ['PENDING'].includes(r.state) ? 'active' : 'done' },
    { name: 'VALIDATING', meta: '校验制品与策略', state: r.state === 'VALIDATING' ? 'active' : ['WAITING_DRAIN', 'ACTIVE', 'REJECTED', 'SUPERSEDED'].includes(r.state) ? 'done' : '' },
    { name: 'WAITING_DRAIN', meta: '排空受影响区域', state: r.state === 'WAITING_DRAIN' ? 'blocked' : r.state === 'ACTIVE' ? 'done' : '' },
    { name: 'ACTIVE', meta: '原子切换激活指针', state: r.state === 'ACTIVE' ? 'done' : '' },
  ]);

  const canRollback = store.can('map.rollback');
  return `
  <div class="grid side">
    <div class="vstack" style="gap:12px">
      ${card({
    title: `激活 ${r.activationId}`,
    hint: `releaseId=${r.releaseId}`,
    right: `${releaseBadge(r.state)}
      <button class="btn sm ghost" id="pollBtn">刷新状态</button>
      ${r.state === 'WAITING_DRAIN' ? '<button class="btn sm primary" id="drainBtn">确认排空并激活</button>' : ''}`,
    body: `${stateFlow}
      <div class="divider"></div>
      <div class="kv-wide">${kv([
      ['操作人', esc(r.operator)],
      ['提交时间', `<span class="mono">${ts(r.requestedAt)}</span>`],
      ['目标', r.draftId ? `草稿 ${esc(r.draftId)}@${r.draftRevision}` : `回退至 ${esc(r.releaseId)}`],
      ['expectedActiveActivationId', `<span class="mono">${esc(r.activeActivationId || 'null')}</span>`],
      ['说明', esc(r.note)],
    ])}</div>`,
  })}

      ${blockers.length && r.state === 'WAITING_DRAIN' ? card({
    title: '排空阻断项',
    hint: '核心以当前状态判定，不由前端决定',
    body: `${notice('warn', '需先清空受影响区域', '涉及占用、车端地图互斥或冲突范围变化的变更，必须在现场证据确认后激活；期间原授权与新任务冻结保持。')}
      <table class="data compact mt10"><thead><tr><th>类型</th><th>对象</th><th>原因</th></tr></thead><tbody>
      ${blockers.map((b) => `<tr><td>${badge(b.type, b.type === 'task' ? 'info' : 'violet', 'mono')}</td><td class="mono">${esc(b.id)}</td><td class="small">${esc(b.reason)}</td></tr>`).join('')}
      </tbody></table>`,
  }) : ''}

      ${card({
    title: '制品清单（ReleaseManifest）',
    hint: 'artifactId / sha256 / sizeBytes',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: 'artifactId', render: (a) => `<span class="mono tiny">${esc(a.artifactId)}</span>` },
        { label: '类型', render: (a) => `<span class="tiny mono">${esc(a.contentType)}</span>` },
        { label: '大小', cls: 'num', render: (a) => `${(a.sizeBytes / 1024).toFixed(1)} KiB` },
        { label: 'SHA-256', render: (a) => `<span class="mono tiny">${esc(a.sha256)}</span>` },
      ],
      rows: r.artifacts || [],
      empty: '无制品明细',
      emptyDesc: '回退引用已冻结制品，不重新生成',
    }),
  })}
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
    title: '激活历史',
    hint: 'GET /releases/{activationId} · 列表为扩展',
    flush: true,
    body: table({
      compact: true,
      columns: [
        { label: '激活', render: (x) => `<a class="mono tiny" data-act="${esc(x.activationId)}">${esc(x.activationId)}</a><div class="sub">${esc(x.releaseId)}</div>` },
        { label: '状态', render: (x) => releaseBadge(x.state) },
        { label: '时间', render: (x) => `<span class="tiny mono">${ts(x.requestedAt)}</span>` },
        { label: '', render: (x) => (canRollback && x.state === 'SUPERSEDED' ? `<button class="btn sm ghost" data-rollback="${esc(x.releaseId)}">回退</button>` : '') },
      ],
      rows: store.releases,
      rowAttr: (x) => `class="clickable" data-select="${esc(x.activationId)}"`,
    }),
  })}
      ${card({
    title: '回退说明',
    hint: '18 §6 / 08 §5',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
      <li>回退引用历史 <span class="mono">releaseId</span>，发起新的激活记录，不删除当前版本</li>
      <li>必须携带界面读到的 <span class="mono">expectedActiveActivationId</span>；已被他人切换时返回冲突</li>
      <li>回退前后都执行同样的受影响分析：在途任务、车端地图、物理冲突组</li>
      <li>历史版本在活跃引用结束后才归档</li></ul>
      <div class="mt10">${notice('', '当前激活', `<span class="mono">${esc(store.site.activeActivationId)}</span> · ${esc(store.health.activationState)}`)}</div>`,
  })}
    </div>
  </div>`;
}

export function render(store) {
  const tab = store.view.mapTab || 'drafts';
  return `
  <div class="page-head">
    <div>
      <h1>地图与版本发布</h1>
      <div class="sub">${esc(meta.subtitle)}</div>
    </div>
    <div class="head-actions">
      <button class="btn ghost" data-go="#/policy">策略与参数</button>
      <button class="btn" id="openEditor2">打开地图编辑器</button>
    </div>
  </div>

  <div class="tabs">
    <button class="tab ${tab === 'drafts' ? 'active' : ''}" data-maptab="drafts">草稿与校验</button>
    <button class="tab ${tab === 'releases' ? 'active' : ''}" data-maptab="releases">发布与激活（${store.releases.length}）</button>
  </div>

  <div id="mapTabBox">${tab === 'drafts' ? draftTab(store) : releasesTab(store)}</div>

  <div class="section mt14">${apiPanel([
    { path: 'POST /api/v1/sites/{siteId}/map-drafts', status: 'existing', note: '现有：CreateDraft（operationId + baseReleaseId）' },
    { path: 'GET /map-drafts/{draftId}/documents/{documentId}?revision=', status: 'existing', note: '现有：按草稿修订取单文档' },
    { path: 'PUT / DELETE .../documents/{documentId}', status: 'existing', note: '现有：CAS 保存，expectedDraftRevision 不符返回 409' },
    { path: 'POST /map-drafts/{draftId}/validate', status: 'existing', note: '现有：校验未通过返回 422 + 报告' },
    { path: 'POST /releases · GET /releases/{activationId}', status: 'existing', note: '现有：发布/回退 202 受理，按 activationId 轮询' },
    { path: 'GET /releases（历史列表）· PATCH 多文档批量保存 · route-preview · imports', status: 'doc', note: '18 §5 标注为扩展契约，尚未实现' },
    { path: 'GET /ui/（D16 内嵌地图编辑器）', status: 'existing', note: '现有：internal/api/ui_html.go 单页，非本原型范围' },
  ])}</div>`;
}

function bindTab(root, store) {
  root.querySelectorAll('[data-maptab]').forEach((el) => {
    el.addEventListener('click', () => {
      store.view.mapTab = el.getAttribute('data-maptab');
      store.emit();
    });
  });
}

function openEditor(store) {
  openModal({
    title: '地图编辑器（现有 D16 单页）',
    body: `${notice('', '与工作台的分工', '地图编辑器负责几何编辑、导入与画布级校验；本工作台负责版本、发布、排空与回退，以及运行态监控。原型不内嵌真实编辑器。')}
      <div class="divider"></div>
      ${kv([
    ['现有入口', '<span class="mono">GET /ui/</span>（rcs-api 内嵌单页，源码 internal/api/ui_html.go）'],
    ['所需鉴权', '<span class="mono">Authorization: Bearer &lt;token&gt;</span>，令牌与 path siteId 必须同站点'],
    ['依赖服务', '<span class="mono">rcs-map</span>（MapRelease gRPC）与 PostgreSQL'],
    ['本原型位置', '独立目录 rcs-console-prototype/，不修改 web/ 或 /ui/next/'],
  ])}
      <div class="mt10">${notice('warn', '为什么这里没有直接嵌入', '启动真实 /ui/ 需要 rcs-api + rcs-map + PostgreSQL；原型站点是纯静态页面，避免伪造已能连通的编辑器。')}</div>`,
    footer: '<button class="btn ghost" data-close>关闭</button>',
  });
}

export function mount(root, store) {
  bindTab(root, store);

  const bindAll = () => {
    root.querySelectorAll('[data-draft]').forEach((el) => {
      el.addEventListener('click', () => {
        store.selectedDraftId = el.getAttribute('data-draft');
        store.emit();
      });
    });

    root.querySelector('#validateBtn')?.addEventListener('click', () => {
      const d = store.draft(store.selectedDraftId);
      const r = store.validateDraft(d.draftId);
      if (r.passed) toast('校验通过', `${d.draftId}@${d.draftRevision} 可提交发布`, 'ok');
      else toast('校验未通过', `阻断问题 ${r.blockers.length} 项；修复后需重新校验`, 'danger');
    });

    root.querySelector('#publishBtn')?.addEventListener('click', async () => {
      if (!store.can('map.publish')) { toast('403', '当前角色无 map.publish 权限', 'danger'); return; }
      const d = store.draft(store.selectedDraftId);
      if (d.validationState !== 'passed') {
        toast('无法发布', d.validationState === 'failed' ? '当前修订存在阻断问题' : '请先校验当前修订', 'danger');
        return;
      }
      const ok = await confirmDialog({
        title: '提交发布？',
        message: `将冻结 ${d.draftId}@${d.draftRevision} 的制品，并以 expectedActiveActivationId=${store.site.activeActivationId} 请求激活。`,
        detail: `${notice('', '发布语义', `<ul>
          <li>受理返回 <span class="mono">202</span>，之后按 activationId 轮询</li>
          <li>涉及占用/车端地图的变更进入 <span class="mono">WAITING_DRAIN</span></li>
          <li>新任务绑定激活版本，在途任务继续使用原版本</li></ul>`)}`,
        confirmText: '提交发布',
        needPerm: 'map.publish',
        session: store,
      });
      if (!ok) return;
      const r = store.publishDraft(d.draftId);
      if (!r.ok) { toast('发布被拒', r.msg, 'danger'); return; }
      store.selectedActivationId = r.activationId;
      store.view.mapTab = 'releases';
      toast('发布已受理（202）', `activationId=${r.activationId}`, 'ok');
      store.emit();
    });

    root.querySelectorAll('[data-fix]').forEach((el) => {
      el.addEventListener('click', () => {
        if (!store.can('map.edit')) { toast('403', '当前角色无 map.edit 权限', 'danger'); return; }
        store.fixDraftIssue(store.selectedDraftId, el.getAttribute('data-fix'));
        toast('已修复并递增草稿修订', '需重新校验后才可发布', 'ok');
      });
    });
    root.querySelectorAll('[data-locate]').forEach((el) => {
      el.addEventListener('click', () => {
        const d = store.draft(store.selectedDraftId);
        const issue = d.issues.find((i) => i.code === el.getAttribute('data-locate'));
        openModal({
          title: `定位问题 ${issue.code}`,
          wide: true,
          body: `${kv([
            ['界面分级', `${severityBadge(issue.severity)} <span class="tiny muted-2">（原型界面用，非契约字段）</span>`],
            ['code', `<span class="mono">${esc(issue.code)}</span>`],
            ['subject', `<span class="mono">${esc(issue.subject)}</span>`],
            ['message', esc(issue.message)],
          ])}
          <div class="mt10">${renderMapFocus({ draft: d, issues: [issue] })}</div>
          <div class="tiny muted mt6">真实产品在此处跳转到地图编辑器并选中对应要素（18 §4.2）。</div>`,
          footer: '<button class="btn ghost" data-close>关闭</button>',
        });
      });
    });

    root.querySelectorAll('[data-select]').forEach((el) => {
      el.addEventListener('click', () => {
        store.selectedActivationId = el.getAttribute('data-select');
        store.emit();
      });
    });

    root.querySelector('#pollBtn')?.addEventListener('click', () => {
      const r = store.release(store.selectedActivationId || store.releases[0].activationId);
      store.pollRelease(r.activationId);
      toast('已刷新激活状态', `当前 ${r.state}`, r.state === 'ACTIVE' ? 'ok' : '');
    });

    root.querySelector('#drainBtn')?.addEventListener('click', async () => {
      const r = store.release(store.selectedActivationId || store.releases[0].activationId);
      const ok = await confirmDialog({
        title: '确认排空并激活？',
        message: '需确认受影响区域已清空、现场证据与旧版授权已处理。激活在同一事务内比较 expectedActiveActivationId 后切换指针。',
        confirmText: '确认激活',
        needPerm: 'map.publish',
        session: store,
      });
      if (!ok) return;
      store.confirmDrain(r.activationId);
      toast('已激活', `${r.activationId} · 新任务将绑定该版本`, 'ok');
    });

    root.querySelectorAll('[data-rollback]').forEach((el) => {
      el.addEventListener('click', async (e) => {
        e.stopPropagation();
        if (!store.can('map.rollback')) { toast('403', '当前角色无 map.rollback 权限', 'danger'); return; }
        const releaseId = el.getAttribute('data-rollback');
        const target = store.releases.find((x) => x.releaseId === releaseId);
        const ok = await confirmDialog({
          title: `回退至 ${releaseId}？`,
          message: `将新建一条激活记录，目标为 ${releaseId}（${target ? target.note : ''}），expectedActiveActivationId=${store.site.activeActivationId}。`,
          detail: `${notice('warn', '回退同样执行受影响分析', '在途任务、车端地图版本与物理冲突组需核对；必要时先排空再激活。')}`,
          confirmText: '发起回退',
          tone: 'danger',
          needPerm: 'map.rollback',
          session: store,
        });
        if (!ok) return;
        const r = store.rollbackRelease(releaseId);
        if (!r.ok) { toast('回退被拒', r.msg, 'danger'); return; }
        store.selectedActivationId = r.activationId;
        toast('回退已受理（202）', `activationId=${r.activationId}`, 'warn');
        store.emit();
      });
    });

    root.querySelector('#openEditor')?.addEventListener('click', () => openEditor(store));
    root.querySelector('#newDraft')?.addEventListener('click', () => {
      toast('原型未实现新建', 'CreateDraft 需 operationId；原型聚焦既有草稿的校验与发布', 'warn');
    });
    root.querySelectorAll('[data-doc]').forEach((el) => el.addEventListener('click', () => {
      toast('文档查看需后端', 'GET /map-drafts/{id}/documents/{documentId} 为现有路由，但原型不含真实草稿内容', '');
    }));
  };

  bindAll();
  root.querySelector('#openEditor2')?.addEventListener('click', () => openEditor(store));
}

export { };
