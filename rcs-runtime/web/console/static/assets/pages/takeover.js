// 人工接管：只读骨架。
//
// 现状：04 §4 只有流程描述，无接管单、状态机与接口（设计说明 §7.1 第 8 条，Q3 未定稿）。
// 本页把四步流程产品化展示，但发起/确认/恢复按钮一律标注「接口待接入」，不实现写行为。

import { TAKEOVERS } from '../fixtures.js';
import {
  pageHead, card, table, kv, notice, apiPanel, sourceBanner, esc, badge, toast,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '人工接管',
  subtitle: '把 04 §4 四步流程产品化，避免「一键接管」误导；接管单接口尚未落地。',
  perm: 'takeover.request',
  mock: true,
};

const STEPS = [
  { idx: '01', name: '发起接管', desc: '冻结任务与资源授权，接管单 PREPARED' },
  { idx: '02', name: '现场确认', desc: '模式/位姿/载荷/在途命令四项核对，ACTIVE' },
  { idx: '03', name: '人工处置', desc: '现场操作并在系统内留证（命令/照片/备注）' },
  { idx: '04', name: '恢复核对', desc: '勾选核对项 + 结论，关闭接管单并重新授权' },
];

function takeoverDetail(t) {
  return `<div class="grid two">
    ${card({
      title: '接管单',
      right: '<button class="btn sm" disabled title="接管恢复接口待接入（Q3 未定稿）">恢复<span class="stub">待接入</span></button>',
      body: kv([
        ['takeoverId', `<span class="mono">${esc(t.takeoverId)}</span>`],
        ['状态', badge(t.state, 'info')],
        ['范围（Q10 scope）', `<span class="mono">${esc(t.scopeType)} / ${esc(t.scopeId)}</span>`],
        ['发起人', `<span class="mono tiny">${esc(t.requestedBy)}</span>`],
        ['发起时间', `<span class="mono tiny">${esc(new Date(t.requestedAt).toLocaleString('zh-CN', { hour12: false }))}</span>`],
        ['关联任务', t.taskIds.map((id) => `<a class="mono tiny" href="#/tasks/${esc(id)}">${esc(id)}</a>`).join('、')],
      ]),
    })}
    ${card({
      title: '现场确认检查单',
      hint: 'Q3：先按工控机登录，移动端二期',
      body: `${t.checks.map((c) => `<label class="checkline"><input type="checkbox" disabled>
        <span>${esc(c.label)}<div class="help">现场确认接口待接入，勾选不会提交</div></span></label>`).join('')}
        <button class="btn sm" disabled title="现场确认接口待接入">提交现场确认<span class="stub">待接入</span></button>`,
    })}
  </div>
  <div class="mt14">${notice('warn', '接管动作全部不可用',
    '接管单创建、现场确认、恢复关闭三段均无 HTTP 出口；本页只展示状态机与检查项，'
    + '按钮置灰并标注「待接入」，不会修改任务状态或写审计。')}</div>`;
}

export function render(ctx) {
  const detail = TAKEOVERS.find((t) => t.takeoverId === ctx.sub);
  const actions = '<button class="btn sm primary" disabled title="接管单创建接口待接入（Q3 未定稿）">发起接管<span class="stub">待接入</span></button>';
  const list = table({
    compact: false,
    columns: [
      { label: '接管单', render: (t) => `<a class="mono" href="#/takeover/${esc(t.takeoverId)}">${esc(t.takeoverId)}</a>` },
      { label: '状态', render: (t) => badge(t.state, 'info') },
      { label: '范围', render: (t) => `<span class="mono tiny">${esc(t.scopeType)} / ${esc(t.scopeId)}</span>` },
      { label: '关联任务', render: (t) => t.taskIds.map((id) => `<a class="mono tiny" href="#/tasks/${esc(id)}">${esc(id)}</a>`).join('、') },
      { label: '原因', cls: 'tiny', render: (t) => esc(t.reason) },
      { label: '发起人', cls: 'mono tiny', key: 'requestedBy' },
    ],
    rows: TAKEOVERS,
    empty: '当前没有进行中的接管',
    emptyDesc: '接管单接口尚未落地；接口接入后此处显示 PREPARED/ACTIVE 等状态。',
  });

  return `
    ${pageHead(meta.title, meta.subtitle, actions)}
    ${sourceBanner('mock', '接管单无后端支撑（§7.1 第 8 条）；样本来自原型，写操作全部留桩。')}
    <div class="mt14">${card({
      title: '四步流程（04 §4）',
      body: `<div class="flow">${STEPS.map((s, i) => `${i ? '<div class="flow-arrow">→</div>' : ''}
        <div class="flow-step"><div class="idx">${esc(s.idx)}</div><div class="name">${esc(s.name)}</div>
        <div class="meta tiny muted-2">${esc(s.desc)}</div></div>`).join('')}</div>`,
    })}</div>
    <div class="mt14">${detail ? takeoverDetail(detail) : card({ title: '接管单列表', body: list, flush: true })}</div>
    ${apiPanel([
      { status: 'grpc', path: 'TaskControl.ControlTask(PAUSE/RESUME)', note: '接管前置的任务暂停/恢复仅内部 gRPC' },
      { status: 'grpc', path: 'DeviceEvents.ReportControlEvent', note: '模式与故障证据上报仅内部 gRPC' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/takeovers', note: '接管单创建/确认/恢复待建，本页为原型兜底' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '契约未覆盖（Q11 仅证据与导出，不含任务控制）；接管流程本版不接写操作' },
    ], { note: '职责分离：调度员发起（takeover.request）与现场负责人确认（takeover.confirm）在界面上分离，服务端尚未强制。' })}`;
}

export async function mount(root) {
  root.addEventListener('click', (e) => {
    const btn = e.target.closest('button[disabled]');
    if (btn) toast('接口待接入', '接管单创建/确认/恢复尚无 HTTP 路由，本版不发送请求', 'warn');
  });
}
