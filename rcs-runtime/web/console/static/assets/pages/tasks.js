// 任务管理（列表）：V1.1 运营只读版。
//
// rcs-api 没有任务列表/分页/筛选的 HTTP 出口（设计说明 §7.1 第 1 条），
// 单任务查询 TaskControl.GetTask 仅内部 gRPC；V2.13 五条路由属 WMS 专用入口，控制台不得调用。
// 本版不再用原型数据兜底：保留页面布局与表头，列表位置给显式缺口空态，不留示例行。

import { pageHead, card, table, apiPanel, sourceBanner, GAP_TITLE } from '../ui.js';

export const meta = {
  group: '运营',
  title: '任务管理',
  subtitle: '按内部 TaskView 与 V2.13 投影双视角找任务；列表接口未提供，V1.1 只读版不展示示例数据。',
  perm: 'task.read',
};

export function render() {
  const columns = [
    { label: '任务 / 外部单号' }, { label: '内部状态' }, { label: 'V2.13 投影' },
    { label: '优先级' }, { label: '车辆' }, { label: '截止' }, { label: '阻塞/原因' },
    { label: '当前步骤' }, { label: '版本' }, { label: '更新时间' }, { label: '操作' },
  ];
  return `
    ${pageHead(meta.title, meta.subtitle, '<a class="btn sm ghost" href="#/wms/outbox">查看回传事件（只读）</a>')}
    ${sourceBanner('gap', '任务列表 / 分页 / 筛选接口未提供（§7.1 第 1 条）；V1.1 只读版不渲染任何示例任务行，也不提供行内处置。')}
    <div class="mt14">
      ${card({
        title: '任务列表',
        hint: '无 HTTP 列表接口',
        right: '<span class="badge">V1.1 只读版</span>',
        body: table({
          columns,
          rows: [],
          empty: GAP_TITLE,
          emptyDesc: '任务列表接口待建；本版不展示示例任务、不提供派发/暂停/取消/接管等写入口。',
        }),
      })}
    </div>
    ${apiPanel([
      { status: 'none', path: 'GET /api/v1/sites/{siteId}/tasks', note: '列表/分页/筛选接口待建（§7.1 第 1 条），V1.1 不展示示例数据' },
      { status: 'grpc', path: 'TaskControl.GetTask', note: '仅按 ID 查询，且只有内部 gRPC，浏览器不可直连' },
      { status: 'none', path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', note: '契约未覆盖（Q11 仅证据与导出，不含任务控制）；V1.1 只读版不提供' },
      { status: 'wms', path: 'POST /ep/rcs/v2.0/task/{cancel,priority,clear}', note: 'WMS 专用入口（PrincipalId=ClientId、固定 WAIT_ONLY/ARCHIVE），控制台不得调用' },
    ])}`;
}
