// 数据来源判定与只读版策略（V1.1 运营只读版）。
//
// 本文件不再承载任何展示用示例数据：历史原型样本（任务、回传事件、证据、派发门禁复核、
// 告警、接管单、车辆、资源、报表指标）已全部删除，对应页面改为「接口未提供」显式空态，
// 避免示例行被误读为真实数据。保留下来的只有两件事：
//   1) 来源判定：识别原型样本 taskId，供页面禁用写入口并标注「样本数据不可提交」；
//   2) 只读策略：V1.1 控制台只读取，不发送任何写请求（actions.js 据此兜底拦截）。

export const TASK_SOURCE = {
  // 原型样本 taskId：不是真实接口响应，禁止作为任何写操作的输入。
  SAMPLE: 'sample',
  // 任务详情聚合接口未提供（设计说明 §7.1 第 1 条），来源无法确认。
  UNCONFIRMED: 'unconfirmed',
};

// SAMPLE_TASK_IDS 是原型演示用过的 taskId，仅用于来源判定，不携带任何字段值。
export const SAMPLE_TASK_IDS = ['T-20261218-0007', 'T-20261218-0008'];

// SAMPLE_SOURCE 是样本来源的展示口径（横幅与空态文案复用）。
export const SAMPLE_SOURCE = {
  label: '原型样本',
  note: '该 taskId 来自原型演示数据，不是真实接口响应；样本数据不可提交，证据查询与全部写入口均已禁用。',
};

// SAMPLE_WRITE_BLOCKED 是样本数据写入口的统一禁用标注。
export const SAMPLE_WRITE_BLOCKED = '样本数据不可提交';

// CONSOLE_READ_ONLY 是 V1.1 只读版策略：Q9 回传重投 / Q11 证据导出 / Q12 派发门禁复核
// 三个入口在界面上置灰，actions.js 在入口再做一次兜底判定。
export const CONSOLE_READ_ONLY = true;

// CONSOLE_ACTION_WRITE 是 D23/D24 任务处置写入口开关（PR #70 已落地七条 POST）。
// 与 CONSOLE_READ_ONLY 分开表达：只读版限制的是 Q9/Q11/Q12，不覆盖取消/暂停/恢复/
// 改派/接管；任务处置能否真正生效仍由服务端按动作码（console_grants）判定。
export const CONSOLE_ACTION_WRITE = true;

// taskSourceOf 判定 taskId 的数据来源；缺省视为「来源不可确认」。
export function taskSourceOf(taskId) {
  return SAMPLE_TASK_IDS.includes(String(taskId || '')) ? TASK_SOURCE.SAMPLE : TASK_SOURCE.UNCONFIRMED;
}

// isSampleTaskId 判断是否为原型样本 taskId（写入口与证据查询拦截用）。
export function isSampleTaskId(taskId) {
  return taskSourceOf(taskId) === TASK_SOURCE.SAMPLE;
}
