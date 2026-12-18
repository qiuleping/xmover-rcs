// 地图与版本发布：草稿 → 校验 → 发布 → 排空 → 激活 → 回退
import {
  card, table, badge, kv, notice, apiPanel, releaseBadge, severityBadge, esc, toast,
  openModal, confirmDialog, emptyState, flow, outcomeBadge, jsonBlock,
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
  const blockers = d.issues.filter((i) => i.severity === 'SEVERITY_BLOCKING').length;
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
  const blockers = d.issues.filter((i) => i.severity === 'SEVERITY_BLOCKING');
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
        { label: 'severity', render: (i) => severityBadge(i.severity) },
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

const DRAFT_DIFF = {
  objects: [
    { documentId: 'map/F2-B', objectId: 'CONN-F2B-01', change: 'MODIFIED', detail: '新增落点等待位 F2-B/WAIT-CONV-2，连接目标改为该等待位' },
    { documentId: 'map/F2-B', objectId: 'STATION-DUP', change: 'DELETED', detail: '删除重复工位绑定（sourceId=WMS-01 / CONV-02 / layer=2）' },
    { documentId: 'strategy/POL-2026.12', objectId: 'charging.rolling', change: 'MODIFIED', detail: 'reserveThreshold 15% → 18%' },
  ],
  referenceImpacts: [
    { refType: 'task', refId: 'T-20261218-0007', impact: '在途任务绑定旧版本，需到交接边界' },
    { refType: 'device', refId: 'XNA151-16-01', impact: '车端地图 F2-B@11，需在激活前更新' },
  ],
  affectedDomains: ['D-F1A', 'D-F2B'],
  physicalResourceIds: ['F2-B/CONV-2', 'F2-B/WAIT-CONV-2', 'NARROW-01'],
};

function diffCard(store, r) {
  if (!r || !r.draftId) return '';
  return card({
    title: '变更影响（GetDraftDiff）',
    hint: 'objects / referenceImpacts / affectedDomains / physicalResourceIds',
    body: `${table({
      compact: true,
      columns: [
        { label: '对象', render: (o) => `<span class="mono tiny">${esc(o.objectId)}</span><div class="sub mono">${esc(o.documentId)}</div>` },
        { label: '变更', render: (o) => badge(o.change, o.change === 'DELETED' ? 'danger' : o.change === 'ADDED' ? 'ok' : 'warn', 'mono') },
        { label: '说明', render: (o) => `<span class="tiny">${esc(o.detail)}</span>` },
      ],
      rows: DRAFT_DIFF.objects,
    })}
    <div class="divider"></div>
    <div class="grid two">
      ${kv([
      ['受影响调度域', `<span class="mono">${DRAFT_DIFF.affectedDomains.join(', ')}</span>`],
      ['受影响物理资源', `<span class="mono tiny">${DRAFT_DIFF.physicalResourceIds.join(', ')}</span>`],
    ])}
      ${table({
      compact: true,
      columns: [
        { label: '引用', render: (x) => `<span class="mono tiny">${esc(x.refId)}</span>` },
        { label: '影响', render: (x) => `<span class="tiny">${esc(x.impact)}</span>` },
      ],
      rows: DRAFT_DIFF.referenceImpacts,
    })}
    </div>
    <div class="tiny muted mt6">数据源为已实现的 <span class="mono">GET /map-drafts/{draftId}/diff</span>；工作台只读展示，不在此编辑几何。</div>`,
  });
}

function releasesTab(store) {
  const actId = store.selectedActivationId || store.releases[0].activationId;
  const r = store.release(actId) || store.releases[0];
  const issues = r.issues || [];
  const blockers = issues.filter((i) => i.severity === 'SEVERITY_BLOCKING');
  const drainIssues = blockers.filter((i) => i.code === 'DRAIN_TASK_ACTIVE');

  const stateFlow = flow([
    { name: 'PENDING', meta: '已受理', state: ['PENDING'].includes(r.state) ? 'active' : 'done' },
    { name: 'VALIDATING', meta: '校验制品与策略', state: r.state === 'VALIDATING' ? 'active' : ['WAITING_DRAIN', 'ACTIVE', 'REJECTED', 'SUPERSEDED'].includes(r.state) ? 'done' : '' },
    { name: 'WAITING_DRAIN', meta: '核心判定排空', state: r.state === 'WAITING_DRAIN' ? 'blocked' : r.state === 'ACTIVE' ? 'done' : '' },
    { name: 'ACTIVE / REJECTED', meta: '激活或被拒绝', state: r.state === 'ACTIVE' ? 'done' : r.state === 'REJECTED' ? 'blocked' : '' },
  ]);

  const canRollback = store.can('map.rollback');
  const canPublish = store.can('map.publish');
  return `
  <div class="grid side">
    <div class="vstack" style="gap:12px">
      ${card({
    title: `激活 ${r.activationId}`,
    hint: `releaseId=${r.releaseId}`,
    right: `${releaseBadge(r.state)}
      <button class="btn sm ghost" id="pollBtn">刷新状态（GET /releases/{id}）</button>
      ${r.state === 'WAITING_DRAIN' ? `<button class="btn sm primary ${canPublish ? '' : 'disabled'}" id="drainReviewBtn">请求核心复核排空</button>` : ''}`,
    body: `${stateFlow}
      <div class="divider"></div>
      <div class="kv-wide">${kv([
      ['操作人', esc(r.operator)],
      ['提交时间', `<span class="mono">${ts(r.requestedAt)}</span>`],
      ['目标', r.draftId ? `草稿 ${esc(r.draftId)}@${r.draftRevision}` : `回退至 ${esc(r.releaseId)}`],
      ['expectedActiveActivationId', `<span class="mono">${esc(r.activeActivationId || 'null')}</span>`],
      ['说明', esc(r.note)],
    ])}</div>
      ${r.state === 'WAITING_DRAIN' ? `<div class="mt10">${notice('warn', '排空由 rcs-core 判定', '本页只轮询 <span class="mono">GET /releases/{activationId}</span> 并展示核心返回的 <span class="mono">ReleaseView.issues</span>；前端不清空阻断、不直接置 ACTIVE。')}</div>` : ''}`,
  })}

      ${issues.length ? card({
    title: r.state === 'REJECTED' ? '拒绝原因（ReleaseView.issues）' : '排空阻断（ReleaseView.issues）',
    hint: '契约字段 severity / code / documentId / objectId',
    body: `${r.state === 'REJECTED' ? notice('danger', '发布被核心拒绝', '需修复文档或布局格式后重新提交；REJECTED 不可回退，只能发起新的发布。') : ''}
      <table class="data compact mt10"><thead><tr><th>severity</th><th>code</th><th>对象</th><th>说明</th><th>处置</th></tr></thead><tbody>
      ${issues.map((i) => `<tr>
        <td>${severityBadge(i.severity)}</td>
        <td class="mono tiny">${esc(i.code)}</td>
        <td class="mono tiny">${esc(i.objectId || i.subject)}</td>
        <td class="small">${esc(i.message)}</td>
        <td>${i.code === 'DRAIN_TASK_ACTIVE' ? `<button class="btn sm ghost" data-pause-task="${esc(i.objectId)}">暂停该任务（安全点）</button>` : '<span class="tiny muted-2">需修复文档</span>'}</td>
      </tr>`).join('')}
      </tbody></table>
      ${drainIssues.length > 1 ? `<div class="hstack mt10"><button class="btn sm" id="pauseAllBtn">将全部阻断任务暂停在安全点</button>
        <span class="tiny muted-2">逐个调用 POST /tasks/{id}/control（PAUSE），不会清空 issues</span></div>` : ''}
      ${drainIssues.length ? `<div class="tiny muted mt8">阻断数为核心当前判定结果；暂停任务后点「刷新状态」或「请求核心复核排空」由核心重新计算。</div>` : ''}`,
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
      emptyDesc: 'REJECTED 或回退引用已冻结制品时不重新生成',
    }),
  })}

      ${diffCard(store, r)}
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
    title: '激活历史',
    hint: 'GET /releases（现有，支持分页与 state）',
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
    title: '回退与冲突',
    hint: '18 §6 / 08 §5',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.9">
      <li>回退引用历史 <span class="mono">releaseId</span>，发起新的激活记录，不删除当前版本</li>
      <li>必须携带界面读到的 <span class="mono">expectedActiveActivationId</span>；已被他人切换时返回 <span class="mono">409</span></li>
      <li>回退前后都执行同样的受影响分析：在途任务、车端地图、物理冲突组</li>
      <li>历史版本在活跃引用结束后才归档</li></ul>
      <div class="mt10">${notice('', '当前激活', `<span class="mono">${esc(store.site.activeActivationId)}</span> · ${esc(store.health.activationState)}`)}</div>
      <div class="hstack mt10">
        <button class="btn sm ghost" id="conflictDemo">模拟他人抢先激活（演示 409）</button>
        <button class="btn sm ghost" id="rollbackDemo">回退到上一版本</button>
      </div>`,
  })}
    </div>
  </div>`;
}

// ---------------- 导入与布局接收 ----------------
function ioTab(store) {
  return `
  ${notice('', '导入与布局', '导入是「预览 → 确认提交」两段式（imports/preview → imports/{id}/apply），预览过期返回 409；布局结果由 rcs-map 的 POST /api/v1/warehouse/layouts/generate 接收并落草稿，工作台只做可观测与失败重试提示。')}
  <div class="grid two section mt14">
    ${card({
    title: '导入预览与提交',
    hint: '18 §5.1 导入映射',
    body: `<div class="steps">
      <div class="step-row done"><div class="step-idx">1</div><div><div class="s-title">选择外部布局文件</div><div class="s-desc">支持 map / deviceProfile / workflow / strategy 四类文档</div></div><div>${badge('已选', 'ok', 'mono')}</div></div>
      <div class="step-row active"><div class="step-idx">2</div><div><div class="s-title">预览导入结果</div><div class="s-desc">返回 importId、摘要、issue[] 与过期时间（TTL 10 分钟）</div></div><div><button class="btn sm" id="importPreview">预览</button></div></div>
      <div class="step-row"><div class="step-idx">3</div><div><div class="s-title">确认提交</div><div class="s-desc">按 importId 应用；过期或已被他人应用返回 409</div></div><div><button class="btn sm primary" id="importApply">确认提交</button></div></div>
    </div>
    <div class="tiny muted mt10">原型以固定摘要演示；真实导入需上传 plan 文件并校验 externalStations 映射。</div>`,
  })}
    ${card({
    title: '导出 / 差异 / 路线预览',
    hint: '现有路由',
    body: `${kv([
      ['导出草稿', '<span class="mono tiny">GET /map-drafts/{draftId}/export</span> · 返回归档包（map + 配置）'],
      ['版本差异', '<span class="mono tiny">GET /map-drafts/{draftId}/diff</span> · objects / referenceImpacts / affectedDomains / physicalResourceIds'],
      ['路线预览', '<span class="mono tiny">POST /map-drafts/{draftId}/route-preview</span> · 200 不可达 / 400 无效引用 / 429 预算耗尽'],
    ])}
      <div class="hstack mt10">
        <button class="btn sm" id="diffBtn">查看差异</button>
        <button class="btn sm ghost" id="exportBtn">导出草稿</button>
        <button class="btn sm ghost" id="routeBtn">路线预览</button>
      </div>`,
  })}
  </div>

  ${card({
    title: '布局结果接收记录',
    hint: 'POST /api/v1/warehouse/layouts/generate（rcs-map）',
    flush: true,
    body: table({
      columns: [
        { label: 'requestId', render: (x) => `<span class="mono tiny">${esc(x.requestId)}</span>` },
        { label: 'mapGroupId', render: (x) => `<span class="mono tiny">${esc(x.mapGroupId)}</span>` },
        { label: 'hash', render: (x) => `<span class="mono tiny">${esc(x.hash)}</span>` },
        { label: 'formatVersion', render: (x) => `<span class="mono tiny">${esc(x.formatVersion)}</span>` },
        { label: '结果', render: (x) => badge(x.result, x.result === 'ACCEPTED' ? 'ok' : x.result === 'REJECTED' ? 'danger' : 'warn', 'mono') },
        { label: '草稿', render: (x) => (x.draftId ? `<span class="mono tiny">${esc(x.draftId)}@${x.draftRevision}</span>` : '<span class="muted-2">—</span>') },
        { label: '失败原因', render: (x) => `<span class="tiny">${esc(x.error || '—')}</span>` },
        { label: '接收时间', render: (x) => `<span class="tiny mono">${ts(x.receivedAt)}</span>` },
      ],
      rows: store.layoutReceipts,
      empty: '暂无布局接收记录',
      emptyDesc: '外部布局服务推送后会在此显示 requestId、hash 与落草稿结果',
    }),
  })}`;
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
    <button class="tab ${tab === 'io' ? 'active' : ''}" data-maptab="io">导入与布局</button>
  </div>

  <div id="mapTabBox">${tab === 'drafts' ? draftTab(store) : tab === 'io' ? ioTab(store) : releasesTab(store)}</div>

  <div class="section mt14">${apiPanel([
    { path: 'POST /api/v1/sites/{siteId}/map-drafts', status: 'existing', note: '现有：CreateDraft（operationId + baseReleaseId）' },
    { path: 'GET /map-drafts/{draftId}/documents/{documentId}?revision=', status: 'existing', note: '现有：按草稿修订取单文档' },
    { path: 'PUT / DELETE .../documents/{documentId}', status: 'existing', note: '现有：CAS 保存，expectedDraftRevision 不符返回 409' },
    { path: 'PATCH /map-drafts/{draftId}/documents', status: 'existing', note: '现有：applyDraftChanges 多文档原子保存（admin.go:61）' },
    { path: 'POST /map-drafts/{draftId}/validate', status: 'existing', note: '现有：校验未通过返回 422 + ReleaseView.issues（severity=SEVERITY_BLOCKING）' },
    { path: 'POST /releases · GET /releases/{activationId}', status: 'existing', note: '现有：发布/回退 202 受理，按 activationId 轮询；REJECTED 与 issues 均由核心回填' },
    { path: 'GET /releases（历史列表）', status: 'existing', note: '现有：listReleases，支持 pageSize/pageToken/state（admin_mapeditor.go）' },
    { path: 'GET /map-drafts/{draftId}/diff · /export', status: 'existing', note: '现有：版本差异（objects/referenceImpacts/affectedDomains/physicalResourceIds）与导出' },
    { path: 'POST /map-drafts/{draftId}/route-preview', status: 'existing', note: '现有：previewRoute（200 不可达 / 400 无效引用 / 429 预算）' },
    { path: 'POST /map-drafts/{draftId}/imports/preview · /imports/{id}/apply', status: 'existing', note: '现有：两段式导入，预览过期返回 409' },
    { path: 'POST /api/v1/warehouse/layouts/generate', status: 'existing', note: '现有：rcs-map 布局结果接收（maps/http.go:30），非 rcs-api 路由' },
    { path: 'GET /ui/ · GET /ui/next/（RCS_MAP_UI=legacy/new/both）', status: 'existing', note: '现有：admin.go:76-87 按三态注册；编辑器负责几何编辑，本工作台负责版本与发布' },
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
    ['现有入口', '<span class="mono">GET /ui/</span> 与 <span class="mono">GET /ui/next/</span>（<span class="mono">RCS_MAP_UI=legacy/new/both</span> 三态注册，admin.go:76-87）'],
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
        message: `将冻结 ${d.draftId}@${d.draftRevision} 的制品，并以 expectedActiveActivationId=${store.expectedActiveBaseline} 请求激活（若他人已抢先切换，返回 409）。`,
        detail: `${notice('', '发布语义', `<ul>
          <li>受理返回 <span class="mono">202</span>，之后按 activationId 轮询</li>
          <li>涉及占用/车端地图的变更进入 <span class="mono">WAITING_DRAIN</span>，由核心判定</li>
          <li>核心可返回 <span class="mono">REJECTED</span> 并回填 <span class="mono">issues</span></li>
          <li>新任务绑定激活版本，在途任务继续使用原版本</li></ul>`)}`,
        confirmText: '提交发布',
        needPerm: 'map.publish',
        session: store,
      });
      if (!ok) return;
      const r = store.publishDraft(d.draftId);
      if (!r.ok) { toast(r.conflict ? '409 EXPECTED_ACTIVE_MISMATCH' : '发布被拒', r.msg, 'danger'); return; }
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
            ['severity', `${severityBadge(issue.severity)} <span class="tiny muted-2">（Issue.Severity：INFO / WARNING / BLOCKING）</span>`],
            ['code', `<span class="mono">${esc(issue.code)}</span>`],
            ['documentId', `<span class="mono">${esc(issue.documentId || '—')}</span>`],
            ['objectId / fieldPath', `<span class="mono">${esc(issue.objectId || '—')} · ${esc(issue.fieldPath || '—')}</span>`],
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

    root.querySelector('#drainReviewBtn')?.addEventListener('click', async () => {
      if (!store.can('map.publish')) { toast('403', '当前角色无 map.publish 权限', 'danger'); return; }
      const r = store.release(store.selectedActivationId || store.releases[0].activationId);
      const ok = await confirmDialog({
        title: '请求核心复核排空？',
        message: '本操作只提交复核请求；rcs-core 以当前任务与资源状态判定，前端继续轮询 GET /releases/{id}，不会清空阻断或直接置 ACTIVE。',
        detail: `${notice('', '当前阻断', `核心返回 ${(r.issues || []).filter((i) => i.code === 'DRAIN_TASK_ACTIVE').length} 项 DRAIN_TASK_ACTIVE；需任务到达安全交接点或已暂停。`)}`,
        confirmText: '请求复核',
        needPerm: 'map.publish',
        session: store,
      });
      if (!ok) return;
      store.requestDrainReview(r.activationId);
      toast('已请求核心复核', '请点「刷新状态」拉取核心判定结果', 'info');
    });

    root.querySelectorAll('[data-pause-task]').forEach((el) => {
      el.addEventListener('click', async () => {
        const taskId = el.getAttribute('data-pause-task');
        if (!store.can('task.control')) { toast('403', '当前角色无 task.control 权限', 'danger'); return; }
        const ok = await confirmDialog({
          title: `暂停 ${taskId}？`,
          message: '经管理路由 POST /tasks/{id}/control 暂停；核心在安全等待点确认后才生效，随后排空阻断由核心重新计算。',
          confirmText: '暂停并复核', needPerm: 'task.control', session: store,
        });
        if (!ok) return;
        const res = store.pauseTask(taskId);
        toast(res.ok ? '已暂停' : '拒绝', res.msg, res.ok ? 'ok' : 'danger');
      });
    });

    root.querySelector('#pauseAllBtn')?.addEventListener('click', async () => {
      if (!store.can('task.control')) { toast('403', '当前角色无 task.control 权限', 'danger'); return; }
      const ids = (store.release(store.selectedActivationId || store.releases[0].activationId).issues || [])
        .filter((i) => i.code === 'DRAIN_TASK_ACTIVE').map((i) => i.objectId);
      const ok = await confirmDialog({
        title: '暂停全部阻断任务？',
        message: `将对 ${ids.join('、')} 逐个提交 PAUSE（安全等待点生效），随后由核心重新计算排空。`,
        confirmText: '暂停并请求复核', tone: 'danger', needPerm: 'task.control', session: store,
      });
      if (!ok) return;
      ids.forEach((id) => store.pauseTask(id));
      store.requestDrainReview(store.selectedActivationId || store.releases[0].activationId);
      toast('已暂停阻断任务并请求复核', '点「刷新状态」拉取核心判定', 'warn');
    });

    root.querySelector('#conflictDemo')?.addEventListener('click', () => {
      const id = store.simulateConcurrentActivation();
      toast('已模拟并发激活', `当前激活变为 ${id}；下一次发布/回退将返回 409`, 'warn');
    });

    root.querySelector('#rollbackDemo')?.addEventListener('click', async () => {
      if (!store.can('map.rollback')) { toast('403', '当前角色无 map.rollback 权限', 'danger'); return; }
      const target = store.releases.find((x) => x.state === 'SUPERSEDED');
      if (!target) { toast('无可回退版本', '历史中无 SUPERSEDED 激活', 'warn'); return; }
      const r = store.rollbackRelease(target.releaseId);
      if (!r.ok) { toast(r.conflict ? '409 EXPECTED_ACTIVE_MISMATCH' : '回退被拒', r.msg, 'danger'); return; }
      store.selectedActivationId = r.activationId;
      toast('回退已受理（202）', `activationId=${r.activationId}`, 'warn');
      store.emit();
    });

    root.querySelector('#importPreview')?.addEventListener('click', () => {
      openModal({
        title: '导入预览 · imports/preview',
        wide: true,
        body: `${notice('', 'ImportPreviewReply（模拟）', '预览只计算差异与映射，不写草稿；返回 importId 与过期时间。')}
          ${jsonBlock({
          importId: 'IMP-20261218-0003',
          expiresAt: '2026-12-18T15:10:00+08:00',
          summary: { added: 3, modified: 4, deleted: 1 },
          issues: [
            { severity: 'SEVERITY_WARNING', code: 'IMPORT_STATION_UNMAPPED', subject: 'CONV-09', message: '外部工位未在 externalStations 中登记，导入后不可调度' },
          ],
        }, { label: 'POST /map-drafts/D-0042/imports/preview', method: 'HTTP' })}`,
        footer: '<button class="btn ghost" data-close>关闭</button>',
      });
    });

    root.querySelector('#importApply')?.addEventListener('click', async () => {
      if (!store.can('map.edit')) { toast('403', '当前角色无 map.edit 权限', 'danger'); return; }
      const ok = await confirmDialog({
        title: '确认提交导入？',
        message: '按 importId 应用导入；预览过期或已被他人应用时返回 409。',
        confirmText: '提交导入', needPerm: 'map.edit', session: store,
      });
      if (!ok) return;
      store.layoutReceipts.unshift({
        requestId: `IMP-${Date.now() % 100000}`, mapGroupId: 'F2-B', hash: 'sha256:manual-import',
        receivedAt: new Date(), result: 'ACCEPTED', draftId: store.selectedDraftId, draftRevision: 13,
        formatVersion: 'v1', error: null,
      });
      const d = store.draft(store.selectedDraftId);
      if (d) { d.draftRevision += 1; d.validationState = 'stale'; }
      store.addAudit('map.import', store.selectedDraftId, 'ok', 'imports/{id}/apply');
      store.addEvent('map', '导入已应用到草稿', '草稿修订递增，需重新校验后发布', 'ok');
      toast('导入已提交', '草稿修订递增，请重新校验', 'ok');
      store.emit();
    });

    root.querySelector('#diffBtn')?.addEventListener('click', () => {
      openModal({
        title: '版本差异 · GET /map-drafts/{draftId}/diff',
        wide: true,
        body: jsonBlock(DRAFT_DIFF, { label: 'GetDraftDiff Reply（模拟）', method: 'HTTP' }),
        footer: '<button class="btn ghost" data-close>关闭</button>',
      });
    });
    root.querySelector('#exportBtn')?.addEventListener('click', () => {
      toast('导出为归档包（模拟）', 'GET /map-drafts/{draftId}/export；真实导出应登记导出审计', 'ok');
      store.addAudit('map.export', store.selectedDraftId, 'ok', '导出草稿归档包');
    });
    root.querySelector('#routeBtn')?.addEventListener('click', () => {
      openModal({
        title: '路线预览 · route-preview',
        wide: true,
        body: `${notice('', '返回语义', '200 = 可达并返回参考路线；400 = 引用了不存在的点位/连接；429 = 预览预算耗尽（Retry-After）。')}
          ${jsonBlock({ reachable: true, nodes: ['F1-A/PICK-01', 'F1-A/AISLE-3', 'F2-B/WAIT-CONV-2', 'F2-B/CONV-2'], costMs: 41_200, snapshotRevision: 'F2-B@12' }, { label: 'PreviewRoute Reply（模拟）' })}`,
        footer: '<button class="btn ghost" data-close>关闭</button>',
      });
    });

    root.querySelectorAll('[data-rollback]').forEach((el) => {
      el.addEventListener('click', async (e) => {
        e.stopPropagation();
        if (!store.can('map.rollback')) { toast('403', '当前角色无 map.rollback 权限', 'danger'); return; }
        const releaseId = el.getAttribute('data-rollback');
        const target = store.releases.find((x) => x.releaseId === releaseId);
        const ok = await confirmDialog({
          title: `回退至 ${releaseId}？`,
          message: `将新建一条激活记录，目标为 ${releaseId}（${target ? target.note : ''}），expectedActiveActivationId=${store.expectedActiveBaseline}。`,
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
