// 人工接管：V1.1 运营只读版。
//
// 现状：04 §4 只有流程描述，无接管单、状态机与接口（设计说明 §7.1 第 8 条，Q3 未定稿）。
// 本版保留四步流程说明，接管单列表/详情给显式缺口空态；发起、确认、恢复一律不可用。

import {
  pageHead, card, notice, apiPanel, sourceBanner, gapState, table, GAP_TITLE, esc,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '人工接管',
  subtitle: '把 04 §4 四步流程产品化，避免「一键接管」误导；接管单接口未提供，V1.1 只读版不展示示例接管单。',
  perm: 'takeover.request',
};

const STEPS = [
  { idx: '01', name: '发起接管', desc: '冻结任务与资源授权，接管单 PREPARED' },
  { idx: '02', name: '现场确认', desc: '模式/位姿/载荷/在途命令四项核对，ACTIVE' },
  { idx: '03', name: '人工处置', desc: '现场操作并在系统内留证（命令/照片/备注）' },
  { idx: '04', name: '恢复核对', desc: '勾选核对项 + 结论，关闭接管单并重新授权' },
];

// listCard 渲染接管单列表位置：保留列结构，只给缺口空态。
function listCard() {
  return card({
    title: '接管单列表',
    hint: '无接管单接口',
    right: '<span class="badge">V1.1 只读版</span>',
    body: table({
      columns: [
        { label: '接管单' }, { label: '状态' }, { label: '范围' },
        { label: '关联任务' }, { label: '原因' }, { label: '发起人' },
      ],
      rows: [],
      empty: GAP_TITLE,
      emptyDesc: '接管单创建/确认/恢复接口待建；本版不展示示例接管单，也不提供任何处置入口。',
    }),
    flush: true,
  });
}

// detailCard 渲染接管单详情位置（#/takeover/{id}）：不按 id 编造状态与检查项。
function detailCard(takeoverId) {
  return card({
    title: `接管单 · ${takeoverId}`,
    hint: '无接管单查询接口',
    body: gapState('接管单详情、现场确认检查项与恢复核对状态均无查询出口；V1.1 只读版不按 takeoverId 编造字段。'),
  });
}

export function render(ctx) {
  const takeoverId = ctx.sub || '';
  const actions = '<button class="btn sm primary" disabled title="V1.1 只读版不提供接管单创建（Q3 接口待接入）">发起接管<span class="stub">只读版</span></button>';
  return `
    ${pageHead(meta.title, meta.subtitle, actions)}
    ${sourceBanner('gap', '接管单无后端支撑（§7.1 第 8 条）；V1.1 只读版保留流程布局与空态，不展示原型样本。')}
    <div class="mt14">${card({
      title: '四步流程（04 §4）',
      body: `<div class="flow">${STEPS.map((s, i) => `${i ? '<div class="flow-arrow">→</div>' : ''}
        <div class="flow-step"><div class="idx">${esc(s.idx)}</div><div class="name">${esc(s.name)}</div>
        <div class="meta tiny muted-2">${esc(s.desc)}</div></div>`).join('')}</div>`,
    })}</div>
    <div class="mt14">${takeoverId ? detailCard(esc(takeoverId)) : listCard()}</div>
    <div class="mt14">${notice('warn', '接管动作全部不可用',
      '接管单创建、现场确认、恢复关闭三段均无 HTTP 出口；V1.1 只读版只展示状态机与检查项口径，'
      + '不提供可点击的处置按钮，也不会修改任务状态或写审计。')}</div>
    ${apiPanel([
      { status: 'grpc', path: 'TaskControl.ControlTask(PAUSE/RESUME)', note: '接管前置的任务暂停/恢复仅内部 gRPC' },
      { status: 'grpc', path: 'DeviceEvents.ReportControlEvent', note: '模式与故障证据上报仅内部 gRPC' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/takeovers', note: '接管单创建/确认/恢复待建；V1.1 只读版不提供' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '契约未覆盖（Q11 仅证据与导出，不含任务控制）；接管流程本版不接写操作' },
    ], { note: '职责分离：调度员发起（takeover.request）与现场负责人确认（takeover.confirm）在界面上分离，服务端尚未强制。' })}`;
}
