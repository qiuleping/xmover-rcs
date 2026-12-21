// 告警与事件：V1.1 运营只读版。
//
// 现状：无告警实体/规则/去重/静默/责任人接口（设计说明 §7.1 第 7 条，Q2 未定稿）。
// 本版不再用原型样本兜底：保留页签与表头，行位置给显式缺口空态，处置入口保持不可用。

import {
  pageHead, card, notice, apiPanel, sourceBanner, gapState, esc, GAP_TITLE,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '告警与事件',
  subtitle: '从现象定位对象与影响范围；告警实体与处置接口未提供，V1.1 只读版不展示示例告警。',
  perm: 'alarm.read',
};

const TABS = [
  { key: 'all', label: '全部' },
  { key: 'active', label: '活动' },
  { key: 'acked', label: '已确认' },
];

// gapRow 渲染统一缺口空行：页签切换只改变提示语，不出现任何示例告警。
function gapRow(tab) {
  const scope = tab === 'active' ? '活动告警' : tab === 'acked' ? '已确认告警' : '告警';
  return `<tr><td class="empty-row" colspan="7">${esc(GAP_TITLE)}
    <div class="tiny muted-2 mt6">${esc(scope)}查询接口未提供；本页不展示示例告警行，也不提供确认/静默等处置。</div></td></tr>`;
}

export function render() {
  return `
    ${pageHead(meta.title, meta.subtitle, '<button class="btn sm" disabled title="V1.1 只读版不提供告警订阅（接口待接入）">订阅<span class="stub">只读版</span></button>')}
    ${sourceBanner('gap', '告警实体无后端支撑（§7.1 第 7 条）；V1.1 只读版保留布局与空态，不展示原型样本。')}
    <div class="mt14">
      ${card({
        title: '活动告警',
        hint: '无告警实体 · 无订阅',
        right: '<span class="badge">V1.1 只读版</span>',
        body: `<div class="tabs">${TABS.map((t, i) => `
            <button class="tab ${i === 0 ? 'active' : ''}" data-alarm-tab="${esc(t.key)}">${esc(t.label)}</button>`).join('')}
          </div>
          <div class="table-wrap"><table class="data"><thead><tr>
            <th>告警号</th><th>等级</th><th>分类</th><th>对象</th><th>描述</th><th>开始时间</th><th>状态与处置</th>
          </tr></thead><tbody id="alarmRows">${gapRow('all')}</tbody></table></div>`,
      })}
    </div>
    <div class="mt14">${notice('', '可用的告警数据源（只读）',
      '现有能力只有健康快照与积压聚合：<a href="#/overview">总览</a> 展示依赖可达性与回传积压，'
      + '<a href="#/system/services">系统 · 服务健康</a> 展示依赖探测；告警规则、去重、静默、值班归属均待 Q2 定稿。')}</div>
    <div class="mt14">${card({
      title: '处置入口',
      body: gapState('冻结资源、发起接管依赖资源与接管单接口，当前均无 HTTP 出口；V1.1 只读版不提供可点击的处置入口。'),
    })}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/status', note: '链路与健康快照（可作为告警的弱数据源）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压（回传类告警依据）' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/console/alarms', note: '属 V1.2 预留（22-1 契约明确本批不含 /console/alarms），V1.1 不展示示例数据' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/alarms/{alarmId}/ack', note: '告警确认/静默待建（Q2 未定稿）；V1.1 只读版不提供' },
    ])}`;
}

export async function mount(root) {
  const tbody = root.querySelector('#alarmRows');
  root.querySelectorAll('[data-alarm-tab]').forEach((btn) => {
    btn.addEventListener('click', () => {
      root.querySelectorAll('[data-alarm-tab]').forEach((b) => b.classList.toggle('active', b === btn));
      tbody.innerHTML = gapRow(btn.getAttribute('data-alarm-tab'));
    });
  });
}
