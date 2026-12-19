// 告警与事件：只读骨架。
//
// 现状：无告警实体/规则/去重/静默/责任人接口（设计说明 §7.1 第 7 条，Q2 未定稿）。
// 本页用原型样本兜底，并把「处置」按钮标注为接口待接入，不实现任何写行为。

import { ALARMS } from '../fixtures.js';
import {
  pageHead, card, table, notice, apiPanel, sourceBanner, esc, severityBadge, badge,
  emptyState, tabs, toast,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '告警与事件',
  subtitle: '从现象定位对象与影响范围；告警实体与处置接口尚未落地，本页为只读骨架。',
  perm: 'alarm.read',
  mock: true,
};

const TABS = [
  { key: 'all', label: '全部' },
  { key: 'active', label: '活动' },
  { key: 'acked', label: '已确认' },
];

function rows(state) {
  const list = state === 'all' ? ALARMS : ALARMS.filter((a) => a.status === state);
  if (!list.length) {
    return `<tr><td class="empty-row" colspan="7">当前没有${state === 'active' ? '活动' : ''}告警
      <div class="tiny muted-2 mt6">告警实体与订阅接口待建，本页不推断真实告警状态</div></td></tr>`;
  }
  return list.map((a) => `<tr>
    <td class="mono tiny">${esc(a.alarmId)}</td>
    <td>${severityBadge(a.severity)}</td>
    <td class="tiny">${esc(a.category)}</td>
    <td><span class="mono tiny">${esc(a.object)}</span><div class="tiny muted-2">${esc(a.source)}</div></td>
    <td class="tiny">${esc(a.title)}</td>
    <td class="tiny mono">${esc(new Date(a.startedAt).toLocaleString('zh-CN', { hour12: false }))}</td>
    <td class="nowrap">
      ${a.status === 'active' ? badge('活动', 'danger') : badge('已确认', '')}
      <button class="btn sm" disabled title="告警确认/静默接口待接入（Q2 未定稿）">确认<span class="stub">待接入</span></button>
    </td>
  </tr>`).join('');
}

export function render() {
  return `
    ${pageHead(meta.title, meta.subtitle, '<button class="btn sm" disabled title="告警订阅接口待建">订阅<span class="stub">待接入</span></button>')}
    ${sourceBanner('mock', '告警实体无后端支撑（§7.1 第 7 条）；本页样本来自原型，仅用于评审布局与字段。')}
    <div class="mt14">
      ${card({
        title: '活动告警',
        hint: '无告警实体 · 无订阅',
        right: '<span class="tiny muted-2">对象可直达冻结/接管（接口待接入）</span>',
        body: `${tabs(TABS, 'all', 'alarm-tab')}
          <div class="table-wrap"><table class="data"><thead><tr>
            <th>告警号</th><th>等级</th><th>分类</th><th>对象</th><th>描述</th><th>开始时间</th><th>状态与处置</th>
          </tr></thead><tbody id="alarmRows">${rows('all')}</tbody></table></div>`,
      })}
    </div>
    <div class="mt14">${notice('', '可用的告警数据源（只读）',
      '现有能力只有健康快照与积压聚合：<a href="#/overview">总览</a> 展示依赖可达性与回传积压，'
      + '<a href="#/system/services">系统 · 服务健康</a> 展示依赖探测；告警规则、去重、静默、值班归属均待 Q2 定稿。')}</div>
    <div class="mt14">${card({
      title: '处置入口（均未接入）',
      body: emptyState('冻结/接管暂不可用',
        '冻结资源、发起接管依赖资源与接管单接口，当前均无 HTTP 出口；为避免误导，本页不提供可点击的处置入口。',
        '<a class="btn sm" href="#/takeover">查看人工接管骨架</a>'),
    })}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/status', note: '链路与健康快照（可作为告警的弱数据源）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/ops/outbox-backlog', note: '回传积压（回传类告警依据）' },
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/alarms', note: '告警查询待建，本页为原型兜底' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/alarms/{alarmId}/ack', note: '告警确认/静默待建（Q2 未定稿）' },
    ])}`;
}

export async function mount(root) {
  const tbody = root.querySelector('#alarmRows');
  root.querySelectorAll('[data-alarm-tab]').forEach((btn) => {
    btn.addEventListener('click', () => {
      root.querySelectorAll('[data-alarm-tab]').forEach((b) => b.classList.toggle('active', b === btn));
      tbody.innerHTML = rows(btn.getAttribute('data-alarm-tab'));
    });
  });
  tbody.addEventListener('click', (e) => {
    if (e.target.closest('button')) toast('接口待接入', '告警确认/静默尚无 HTTP 路由', 'warn');
  });
}
