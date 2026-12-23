// 人工接管（N04 三段式）：按任务查工单 + 创建 / 现场确认 / 强制恢复。
//
// 所有字段、路由与拒绝码以仓库现有实现为准，不另造接口：
//   GET  /api/v1/sites/{siteId}/console/tasks/{taskId}                  （task.read，任务存在性/状态/版本）
//   GET  /api/v1/sites/{siteId}/console/tasks/{taskId}/takeovers        （task.read，只读工单列表）
//   POST /api/v1/sites/{siteId}/console/takeovers                       （takeover.create）
//   POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/confirm  （takeover.confirm）
//   POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/recover  （takeover.recover）
//   POST /api/v1/sites/{siteId}/console/task-action-tokens              （第二操作者签发一次性令牌）
//
// 口径来源：internal/api/takeover_read.go、internal/api/console_write.go、
// internal/core/console_write.go、internal/core/takeover_freeze.go、
// internal/core/takeover_recover.go、proto rcs/v1/console.proto（TaskActionReply / TakeoverView）。
// 页面判定只做「提前置灰 + 说明预计拒绝码」，最终一律以服务端稳定 reason 为准。

import { consoleReadApi, consoleActionApi, codeOf } from '../api.js';
import { role, state } from '../state.js';
import { can } from '../roles.js';
import { isSampleTaskId, SAMPLE_WRITE_BLOCKED } from '../fixtures.js';
import {
  pageHead, card, table, kv, notice, sourceBanner, apiPanel, loadingState, emptyState,
  esc, badge, taskStateBadge, fmtAt, strNum,
  openModal, closeModal, openDrawer, closeDrawer, toast,
} from '../ui.js';

export const meta = {
  group: '运营',
  title: '人工接管',
  subtitle: '按任务查接管工单；创建 / 现场确认 / 强制恢复走 D23/D24 真实写路由，双人确认由第二操作者签发一次性令牌。',
  perm: 'takeover.request',
  needsCreds: true,
};

// ---------- 路由契约与错误码口径 ----------

const ACTION_LABEL = {
  'takeover.create': '发起接管',
  'takeover.confirm': '现场确认',
  'takeover.recover': '强制恢复',
  query: '按任务查工单',
};

const ACTION_PERM = {
  'takeover.create': 'takeover.create',
  'takeover.confirm': 'takeover.confirm',
  'takeover.recover': 'takeover.recover',
  query: 'task.read',
};

// REASON_COPY 是接管相关稳定 reason 的独立文案（按 reason 判定，不读 msg 正文）。
// 未收录的 reason 保留原码并提示按 requestId 追查，不做模糊翻译。
const REASON_COPY = {
  ACTION_ACCESS_DENIED: {
    title: (c) => `无权限：缺少动作码 ${ACTION_PERM[c.action] || 'takeover.*'}`,
    desc: (c) => `服务端在 console_grants 中未找到当前主体对本站点的 ${ACTION_PERM[c.action] || '对应动作码'} 授权行。`,
    next: '联系站点管理员补齐动作码后重试；本次请求在授权校验阶段被拒，未写工单、未改任务状态。',
  },
  SITE_ACCESS_DENIED: {
    title: '令牌站点与路径站点不一致',
    desc: () => '控制台令牌登记站点必须等于站点 ID（SITE_ACCESS_DENIED）。',
    next: '在「连接设置」中改用当前站点的控制台令牌；本次未发出任何业务写。',
  },
  UNAUTHORIZED: {
    title: '控制台令牌缺失或未登记',
    desc: () => '请求缺少 Bearer 令牌，或令牌未登记在 RCS_API_CONSOLE_TOKENS。',
    next: '在「连接设置」中填写控制台令牌后重试。',
  },
  CONSOLE_DISABLED: {
    title: '控制台能力未启用（503）',
    desc: () => '服务端未配置 RCS_API_CONSOLE_TOKENS，控制台路由整体关闭。',
    next: '联系运维完成控制台令牌配置后再试。',
  },
  AUTH_STORE_UNAVAILABLE: {
    title: '授权表暂不可读（503）',
    desc: () => '服务端读取 console_grants 失败，按 fail-closed 不放行。',
    next: '这是瞬时依赖故障：稍后重试即可，不是权限配置问题。',
  },
  DEPENDENCY_UNAVAILABLE: {
    title: '核心 ConsoleOps 不可达（503）',
    desc: () => 'rcs-api 到 rcs-core 的 gRPC 依赖不可用。',
    next: '稍后重试；持续失败时按 requestId 查 rcs-api 日志。',
  },
  NOT_PRODUCER: {
    title: '当前节点不是生产节点（503）',
    desc: () => '只有持有生产租约的实例才提供控制台处置。',
    next: '切换到生产实例或稍后重试。',
  },
  SITE_NOT_READY: {
    title: '站点非生产态（503）',
    desc: () => '站点处于对账/停写/非生产模式，控制台处置暂不可用。',
    next: '等站点恢复生产态与租约后重试。',
  },
  TASK_NOT_FOUND: {
    title: '任务不存在（404）',
    desc: () => '服务端按 TASK_NOT_FOUND 判定 taskId 不存在，可能已过保留期或输入有误。',
    next: '回到任务列表重新确认任务号；页面不会伪造空工单列表。',
  },
  TAKEOVER_NOT_FOUND: {
    title: '接管工单不存在（404）',
    desc: () => '服务端在 manual_takeovers 中找不到该 takeoverId。',
    next: '重新查询该任务的工单列表后再操作；不要复用旧页面里的工单号。',
  },
  TAKEOVER_DISABLED: {
    title: '站点未启用在途控制',
    desc: () => '站点 RCS_D23_CONTROL_MODE=off，接管工单（创建/确认/恢复）整体不可用。',
    next: '联系运维确认站点在途控制开关；本页仍可只读查询工单。',
  },
  TAKEOVER_STATE_CONFLICT: {
    title: '工单状态不允许该动作',
    desc: (c) => (c.action === 'takeover.confirm'
      ? '只有 PENDING 工单可现场确认；已确认或已收尾的工单不再重复确认。'
      : '强制恢复只接受 ACKNOWLEDGED 工单；PENDING/SETTLED/CANCELED 都会被拒绝。'),
    next: '先重新查询工单列表，按最新状态重新选择动作。',
  },
  TAKEOVER_ALREADY_OPEN: {
    title: '该任务已有未收尾工单',
    desc: () => '同一任务同时只允许一张 PENDING/ACKNOWLEDGED 工单（0034 部分唯一索引）。',
    next: '先处理已有工单（现场确认或强制恢复），不要重复开单。',
  },
  TAKEOVER_NOT_ACKNOWLEDGED: {
    title: '工单尚未现场确认',
    desc: () => '强制恢复要求工单已现场实名确认（ACKNOWLEDGED），PENDING 不能直接恢复。',
    next: '先做「现场确认」（takeover.confirm），再用「强制恢复」（takeover.recover）。',
  },
  FORCED_RECOVERY_NOT_APPLICABLE: {
    title: '该工单不是 FORCED 形态',
    desc: () => '强制恢复只适用于强制接管工单；ASSIST / CARGO_DROP 工单不适用。',
    next: '常规协助接管请走任务恢复（task.resume，六项系统校验）；需要强制恢复须另开 FORCED 工单。',
  },
  FORCE_NOTE_REQUIRED: {
    title: '强制恢复理由不足 8 个字符',
    desc: () => 'forceNote 去空白后必须不少于 8 个字符，并写入审计 detail.forceNote。',
    next: '补充现场处置事实后重新提交。',
  },
  FORCED_RECOVERY_DISABLED: {
    title: '站点已关闭强制恢复',
    desc: () => '站点参数 RCS_N04_FORCED_RECOVERY=off，takeover.recover 被整体关闭。',
    next: '改走任务恢复（task.resume 六项校验），或联系运维开启站点开关。',
  },
  FREEZE_INFLIGHT_PENDING: {
    title: '仍有在途未决命令',
    desc: () => '任务存在在途命令，或 send_attempts 仍处于 committed/attempted/unknown。',
    next: '等命令自然结束并定性后，再重新查询工单并强制恢复。',
  },
  DUAL_CONFIRMATION_REQUIRED: {
    title: '该动作需要第二操作者确认',
    desc: () => '服务端判定本次动作需要双人确认，首次提交未携带确认令牌。',
    next: '按 A 发起 → B 签发令牌 → A 带令牌提交 完成；本次未产生物理动作。',
  },
  DUAL_CONFIRMATION_INVALID: {
    title: '确认令牌不可用',
    desc: () => '令牌可能已过期、已被使用、动作/目标不匹配，或签发人与提交人相同。',
    next: '由另一名操作者重新签发；旧令牌不可复用，本页不会缓存令牌原文。',
  },
  DUAL_CONFIRMATION_NOT_REQUIRED: {
    title: '该动作不需要双人确认',
    desc: () => '单人实名执行即可，确认令牌不参与判定。',
    next: '直接提交原动作，不要为该动作签发令牌。',
  },
  TASK_VERSION_CONFLICT: {
    title: '任务版本已变化',
    desc: () => 'expectedTaskVersion 与服务端当前 taskVersion 不一致，服务端不自动覆盖。',
    next: '重新查询任务详情，用最新 taskVersion 重试。',
  },
  TASK_STATE_CONFLICT: {
    title: '任务状态不接受该动作',
    desc: (c) => (c.action === 'takeover.create'
      ? '终态任务（已完成/失败/已取消）不可创建接管工单。'
      : '终态或取消处理中的任务不可强制恢复。'),
    next: '先确认任务当前状态；终态任务的接管工单不应再创建或恢复。',
  },
  TASK_IN_RECONCILIATION: {
    title: '任务对账中不可强制恢复',
    desc: () => '对账中的任务状态不确定，服务端拒绝强制恢复。',
    next: '等对账收敛后再重新查询并处置。',
  },
  VEHICLE_REBOUND: {
    title: '车辆绑定已变化',
    desc: () => '任务已不再绑定原车辆，或车辆控制版本与暂停快照不一致。',
    next: '改走腿级改派（task.reassign），不要强制恢复回原车。',
  },
  AUTHORIZATION_EXPIRED: {
    title: '资源预约已超窗',
    desc: () => '存在超窗且非持货/非交接的资源预约，授权失效。',
    next: '等重新授权后恢复；强制恢复不会绕过该项校验。',
  },
  BINDING_VERSION_CHANGED: {
    title: '地图/流程/激活版本已变化',
    desc: () => '暂停快照绑定的激活版本或工作流版本与当前不一致。',
    next: '按 D09 在途兼容流程处理，不要强制恢复。',
  },
  RESOURCE_PROTECTED: {
    title: '目标资源被他人实占/未知保护',
    desc: () => '目标段资源处于他人 OCCUPIED/UNKNOWN/FROZEN。',
    next: '等资源释放或先对账后再恢复。',
  },
  CONSOLE_TAKEOVER_READ_DISABLED: {
    title: '本环境未开启接管查询（503）',
    desc: () => '服务端未配置 RCS_CONSOLE_TAKEOVER_DSN，接管工单只读查询单独关闭。',
    next: '任务其它只读子块不受影响；请运维配置只读数据库 DSN 后再查询。',
  },
  CONSOLE_TAKEOVER_READ_FAILED: {
    title: '接管工单查询失败（500）',
    desc: () => '接管工单只读查询执行失败，服务端未返回工单事实。',
    next: '按 requestId 追查 rcs-api 日志；页面不展示推测数据。',
  },
  INVALID_REQUEST: {
    title: '请求参数非法（400）',
    desc: () => '枚举/布尔/数值/时间参数非法，或报文包含契约外字段。',
    next: '按页面表单提示修正；不要手工拼接请求体。',
  },
  PAYLOAD_OVERRIDE_FORBIDDEN: {
    title: '请求包含禁止字段（400）',
    desc: () => '控制台不允许声明“强制/跳过证据/改报文”等字段。',
    next: '移除禁止字段后重试；现场事实只认服务端库内证据。',
  },
  IDEMPOTENCY_CONFLICT: {
    title: '幂等键冲突（409）',
    desc: () => '同一 operationId 对应了不同业务参数。',
    next: '重新查询后用新的 operationId 重试，不要复用其他操作的流水号。',
  },
  UNKNOWN_TASK_ACTION: {
    title: '未知动作码（400）',
    desc: () => '服务端不识别该动作码，只接受七个 D23/D24 细码。',
    next: '使用页面提供的创建/确认/恢复入口。',
  },
  INTERNAL: {
    title: '服务内部错误（500）',
    desc: () => '服务端内部错误，响应不暴露底层细节。',
    next: '把 requestId 提供给运维追查，不要在前端重复盲试。',
  },
  INTERNAL_ERROR: {
    title: '服务内部错误（500）',
    desc: () => '服务端内部错误，响应不暴露底层细节。',
    next: '把 requestId 提供给运维追查，不要在前端重复盲试。',
  },
  STORE_UNAVAILABLE: {
    title: '存储依赖暂不可用（503）',
    desc: () => '核心存储读取/写入失败，服务端未放行。',
    next: '稍后重试；持续失败时按 requestId 追查 rcs-core 存储日志。',
  },
  STORE_RESULT_UNKNOWN: {
    title: '存储结果不明（500）',
    desc: () => '写入结果未定性，服务端不自动重试。',
    next: '先重新查询工单与任务状态，确认是否已生效后再决定是否重试。',
  },
  STORE_ERROR: {
    title: '存储操作失败（500）',
    desc: () => '核心存储执行失败，业务未完成。',
    next: '按 requestId 追查 rcs-core 日志；不要在前端重复盲试。',
  },
  VERSION_CONFLICT: {
    title: '版本竞争（409）',
    desc: () => '并发写入导致版本冲突，服务端未覆盖。',
    next: '重新查询任务与工单，用最新状态重试。',
  },
  NOT_FOUND: {
    title: '对象不存在（404）',
    desc: () => '服务端未找到请求涉及的任务或工单。',
    next: '重新查询后确认对象 ID；不要复用旧页面数据。',
  },
  RESOURCE_EXHAUSTED: {
    title: '限频或队列已满（429）',
    desc: () => '服务端要求退避后重试。',
    next: '按响应 retryAfterMs 退避，再重新查询工单状态。',
  },
  UNIMPLEMENTED: {
    title: '核心版本过旧（501）',
    desc: () => '当前 rcs-core 未实现该控制台方法。',
    next: '联系运维对齐 rcs-api 与 rcs-core 版本。',
  },
  BAD_BODY: {
    title: '响应不是合法 JSON',
    desc: () => '服务端响应无法解析，页面未把半截数据当成工单。',
    next: '按 requestId 追查网关/代理是否改写了响应。',
  },
  NETWORK: {
    title: '网络不可达',
    desc: () => '请求未到达 rcs-api（浏览器网络错误）。',
    next: '检查控制台地址与网络后重试；本次结果未知。',
  },
  NOT_CONFIGURED: {
    title: '未配置站点或访问令牌',
    desc: () => '控制台缺少 siteId 或 Bearer 令牌，请求未发出。',
    next: '在「连接设置」中补齐站点与控制台令牌。',
  },
};

const TERMINAL_TASK_STATES = ['TASK_SUCCEEDED', 'TASK_FAILED', 'TASK_CANCELED'];
const OPEN_TAKEOVER_STATES = ['PENDING', 'ACKNOWLEDGED'];

const KIND_META = {
  FORCED: ['强制接管', 'danger'],
  ASSIST: ['常规协助', 'info'],
  CARGO_DROP: ['载货取消开单', 'warn'],
};

const TAKEOVER_STATE_META = {
  PENDING: ['待现场确认', 'warn'],
  ACKNOWLEDGED: ['已现场确认', 'ok'],
  SETTLED: ['已收尾', ''],
  CANCELED: ['已作废', ''],
};

// ---------- 通用小工具 ----------

const up = (v) => String(v || '').toUpperCase();

// codeOf 与 api.js 同口径：稳定码优先取 envelopes.reason，其次取「CODE: 说明」的 msg 首段。
function reasonOf(err) {
  return String((err && err.reason) || codeOf(err && err.msg) || (err && err.code) || '').trim();
}

function opID(prefix) {
  const rand = Math.random().toString(16).slice(2, 10);
  return `${prefix}-${Date.now().toString(36)}-${rand}`;
}

// countdownText 计算双人确认令牌的剩余有效期（不是工单有效期）。
function countdownText(expiresAt, nowMs = Date.now()) {
  const ts = Date.parse(String(expiresAt || ''));
  if (!Number.isFinite(ts)) return { text: '—', expired: false };
  const left = ts - nowMs;
  if (left <= 0) return { text: '已过期', expired: true };
  const sec = Math.floor(left / 1000);
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  const pad = (n) => String(n).padStart(2, '0');
  return { text: h ? `${h}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`, expired: false };
}

function expiryHtml(expiresAt) {
  if (!expiresAt) return '<span class="muted-2">—</span>';
  const c = countdownText(expiresAt);
  return `<span class="mono tiny">${esc(fmtAt(expiresAt, true))}</span>
    <div class="tiny ${c.expired ? 'muted-2' : ''}" data-takeover-expires="${esc(expiresAt)}">${esc(c.expired ? '已过期' : `剩 ${c.text}`)}</div>`;
}

function kindBadge(t) {
  const [label, tone] = KIND_META[t.kind] || [t.kind || '—', ''];
  const unknown = t.kind && !KIND_META[t.kind] ? ' <span class="muted-2">未识别枚举</span>' : '';
  return `${badge(label, tone, t.kind || '')}${unknown}${t.forced ? '<div class="tiny muted-2">forced=true</div>' : ''}`;
}

function takeoverStateBadge(value) {
  const key = up(value);
  const [label, tone] = TAKEOVER_STATE_META[key] || [value || '—', ''];
  const unknown = value && !TAKEOVER_STATE_META[key] ? ' <span class="muted-2">未识别枚举</span>' : '';
  return badge(label, tone, value || '') + (unknown ? `<div class="tiny muted-2">${esc(value)}</div>` : '');
}

function reasonCopy(code, ctx) {
  const entry = REASON_COPY[code];
  if (!entry) {
    return {
      title: `请求失败${ctx.status ? `（HTTP ${ctx.status}）` : ''}`,
      desc: ctx.err && ctx.err.message
        ? ctx.err.message
        : `服务端未给出已映射的稳定 reason（code=${(ctx.err && ctx.err.code) || '—'}）`,
      next: '请把 requestId 提供给后端，按控制台审计与 rcs-api 日志追查；不要在前端重复盲试。',
    };
  }
  return {
    title: typeof entry.title === 'function' ? entry.title(ctx) : entry.title,
    desc: typeof entry.desc === 'function' ? entry.desc(ctx) : entry.desc,
    next: typeof entry.next === 'function' ? entry.next(ctx) : entry.next,
  };
}

function takeoverKvRows(t) {
  const rows = [
    ['takeoverId', `<span class="mono">${esc(t.takeoverId || '—')}</span>`],
    ['taskId', `<span class="mono">${esc(t.taskId || '—')}</span>`],
    ['类型 / 状态', `${kindBadge(t)} · ${takeoverStateBadge(t.state)}`],
    ['发起人 / 创建时间', `<span class="mono tiny">${esc(t.createdBy || '—')}</span><div class="tiny muted-2">${esc(fmtAt(t.createdAt, true))}</div>`],
    ['签发人 / 签发时间', t.issuedBy
      ? `<span class="mono tiny">${esc(t.issuedBy)}</span><div class="tiny muted-2">${esc(fmtAt(t.issuedAt, true))}</div>`
      : '<span class="tiny muted-2">无令牌（常规协助，单人实名）</span>'],
    ['有效期（双人确认令牌）', `${expiryHtml(t.expiresAt)}${t.expiresAt
      ? '<div class="tiny muted-2">仅指创建时消费的令牌窗口，不是工单有效期</div>'
      : ''}`],
    ['确认人 / 确认时间', t.confirmedBy || t.confirmedAt
      ? `<span class="mono tiny">${esc(t.confirmedBy || '—')}</span><div class="tiny muted-2">${esc(fmtAt(t.confirmedAt, true))}</div>`
      : '<span class="tiny muted-2">未确认</span>'],
    ['确认备注', esc(t.confirmNote || '—')],
    ['货物 / 位置快照', t.cargoId || t.positionNode
      ? `<span class="mono tiny">${esc(t.cargoId || '—')}</span> @ <span class="mono tiny">${esc(t.positionNode || '—')}</span>`
      : '<span class="muted-2">—</span>'],
    ['发起原因', esc(t.reason || '—')],
    ['更新时间', `<span class="mono tiny">${esc(fmtAt(t.updatedAt, true))}</span>`],
  ];
  return rows;
}

// ---------- 使能矩阵 ----------

function createGate(task, items) {
  if (!task) return { enabled: false, why: '先按任务号查询工单' };
  if (TERMINAL_TASK_STATES.includes(up(task.state))) {
    return { enabled: false, why: '终态任务不可创建接管工单（预计 TASK_STATE_CONFLICT）' };
  }
  const open = (items || []).find((t) => OPEN_TAKEOVER_STATES.includes(up(t.state)));
  if (open) {
    return {
      enabled: false,
      why: `该任务已有未收尾工单 ${open.takeoverId}（预计 TAKEOVER_ALREADY_OPEN）`,
    };
  }
  return { enabled: true, why: '' };
}

function confirmGate(t) {
  if (up(t.state) === 'PENDING') return { enabled: true, why: '' };
  if (up(t.state) === 'ACKNOWLEDGED') {
    return { enabled: false, why: '工单已确认；只有 PENDING 可现场确认（预计 TAKEOVER_STATE_CONFLICT）' };
  }
  return {
    enabled: false,
    why: `只有 PENDING 可现场确认，当前 ${up(t.state) || '未知'}（预计 TAKEOVER_STATE_CONFLICT）`,
  };
}

function recoverGate(t, task) {
  if (up(t.kind) !== 'FORCED') {
    return { enabled: false, why: '强制恢复只适用于 FORCED 工单（预计 FORCED_RECOVERY_NOT_APPLICABLE）' };
  }
  const ts = up(t.state);
  if (ts === 'PENDING') {
    return { enabled: false, why: '工单仍为 PENDING，须先现场确认（预计 TAKEOVER_NOT_ACKNOWLEDGED）' };
  }
  if (ts !== 'ACKNOWLEDGED') {
    return { enabled: false, why: `只有 ACKNOWLEDGED 可强制恢复，当前 ${ts || '未知'}（预计 TAKEOVER_STATE_CONFLICT）` };
  }
  const taskState = up(task && task.state);
  if (TERMINAL_TASK_STATES.includes(taskState)) {
    return { enabled: false, why: `终态任务不可强制恢复（预计 TASK_STATE_CONFLICT）` };
  }
  if (taskState === 'TASK_RECONCILING') {
    return { enabled: false, why: '对账中的任务不可强制恢复（预计 TASK_IN_RECONCILIATION）' };
  }
  if (taskState === 'TASK_CANCELING') {
    return { enabled: false, why: '取消处理中的任务不可强制恢复（预计 TASK_STATE_CONFLICT）' };
  }
  return { enabled: true, why: '' };
}

// actionButtons 渲染单张工单的动作入口：详情（列表用）/ 现场确认 / 强制恢复。
function actionButtons(t, task, withDetail = true) {
  const cg = confirmGate(t);
  const rg = recoverGate(t, task);
  return `<div class="row" style="gap:4px;flex-wrap:wrap">
    ${withDetail ? `<button class="btn sm ghost" data-act="detail" data-id="${esc(t.takeoverId)}" title="查看签发人、有效期、确认人与确认时间">详情</button>` : ''}
    <button class="btn sm primary" data-act="confirm" data-id="${esc(t.takeoverId)}"
      ${cg.enabled ? '' : 'disabled'} title="${esc(cg.enabled ? 'takeover.confirm：PENDING 可现场确认（单人实名）' : cg.why)}">现场确认</button>
    <button class="btn sm" data-act="recover" data-id="${esc(t.takeoverId)}"
      ${rg.enabled ? '' : 'disabled'} title="${esc(rg.enabled ? 'takeover.recover：FORCED + ACKNOWLEDGED（双人确认 + forceNote ≥ 8）' : rg.why)}">强制恢复</button>
  </div>`;
}

// ---------- 页面骨架 ----------

function flowCard() {
  return card({
    title: '接管三段式与双人确认（N04）',
    hint: '04 §4.2 / §4.4 / §4.6',
    body: `<div class="flow">
      <div class="flow-step"><div class="idx">01</div><div class="name">A 发起</div>
        <div class="tiny muted-2">takeover.create：FORCED 首次提交不带令牌，服务端返回 409 DUAL_CONFIRMATION_REQUIRED（零物理写）</div></div>
      <div class="flow-arrow">→</div>
      <div class="flow-step"><div class="idx">02</div><div class="name">B 签发令牌</div>
        <div class="tiny muted-2">第二操作者用自己的控制台令牌 POST /console/task-action-tokens；令牌绑定动作+目标、10 分钟、一次性</div></div>
      <div class="flow-arrow">→</div>
      <div class="flow-step"><div class="idx">03</div><div class="name">A 带令牌提交</div>
        <div class="tiny muted-2">发起人携带 confirmationToken 重新提交；签发人必须 ≠ 提交人，否则 DUAL_CONFIRMATION_INVALID</div></div>
    </div>
    <div class="mt10">${notice('warn', '强制恢复恒需双人确认',
      'takeover.recover 与现场事实无关，始终需要令牌 + forceNote（去空白 ≥ 8 字符）；成功后工单 SETTLED、任务回 READY 并由调度重选车辆。')}</div>
    <div class="mt10">${notice('', '单人与自动开单口径',
      'ASSIST 创建与 takeover.confirm 现场确认为单人实名 + 审计；现场确认只把工单 PENDING → ACKNOWLEDGED，不改任务状态、不发物理动作。CARGO_DROP 由载货取消自动开单，控制台不手工创建。')}</div>`,
  });
}

function matrixCard() {
  const rows = [
    {
      act: '发起接管', code: 'takeover.create',
      cond: '任务非终态；该任务无 PENDING/ACKNOWLEDGED 工单；站点开启在途控制',
      dual: 'FORCED 需要双人确认；ASSIST 单人实名',
      deny: 'ACTION_ACCESS_DENIED / TASK_NOT_FOUND / TASK_STATE_CONFLICT / TAKEOVER_ALREADY_OPEN / TAKEOVER_DISABLED / DUAL_CONFIRMATION_*',
    },
    {
      act: '现场确认', code: 'takeover.confirm',
      cond: '工单 state=PENDING',
      dual: '不需要（单人实名 + 审计）',
      deny: 'ACTION_ACCESS_DENIED / TAKEOVER_NOT_FOUND / TAKEOVER_STATE_CONFLICT / TAKEOVER_DISABLED',
    },
    {
      act: '强制恢复', code: 'takeover.recover',
      cond: 'kind=FORCED ∧ state=ACKNOWLEDGED ∧ 任务非终态/非对账/非取消处理中 ∧ forceNote ≥ 8',
      dual: '恒需双人确认（令牌 + 第二操作者）',
      deny: 'TAKEOVER_NOT_ACKNOWLEDGED / FORCED_RECOVERY_NOT_APPLICABLE / FORCED_RECOVERY_DISABLED / FORCE_NOTE_REQUIRED / FREEZE_INFLIGHT_PENDING / TASK_VERSION_CONFLICT / TASK_STATE_CONFLICT / TASK_IN_RECONCILIATION',
    },
  ];
  return card({
    title: '动作使能矩阵（对齐服务端拒绝码）',
    hint: '三个动作码与 403/409 稳定 reason',
    body: `${table({
      compact: true,
      columns: [
        { label: '动作', render: (r) => `<span class="strong">${esc(r.act)}</span>` },
        { label: '动作码', cls: 'mono tiny', render: (r) => esc(r.code) },
        { label: '可用条件', cls: 'tiny', render: (r) => esc(r.cond) },
        { label: '双人确认', cls: 'tiny', render: (r) => esc(r.dual) },
        { label: '主要拒绝码', cls: 'mono tiny', render: (r) => esc(r.deny) },
      ],
      rows,
    })}
    <div class="tiny muted-2 mt6">权限码由 rcs-core 的 console_grants 判定；前端角色预设只影响按钮提示，不改变服务端结果。</div>`,
  });
}

function listCard() {
  return card({
    title: '工单列表',
    hint: 'GET /console/tasks/{taskId}/takeovers · task.read',
    right: '<span class="badge">按任务查询</span>',
    body: `<div class="row" style="flex-wrap:wrap;gap:8px;align-items:flex-end">
      <div class="field" style="margin:0"><label for="tkState">工单状态</label>
        <select class="select" id="tkState">
          <option value="">全部状态</option>
          <option value="PENDING">PENDING · 待现场确认</option>
          <option value="ACKNOWLEDGED">ACKNOWLEDGED · 已现场确认</option>
          <option value="SETTLED">SETTLED · 已收尾</option>
          <option value="CANCELED">CANCELED · 已作废</option>
        </select></div>
      <div class="field" style="margin:0"><label for="tkKind">工单类型</label>
        <select class="select" id="tkKind">
          <option value="">全部类型</option>
          <option value="FORCED">FORCED · 强制接管</option>
          <option value="ASSIST">ASSIST · 常规协助</option>
          <option value="CARGO_DROP">CARGO_DROP · 载货取消开单</option>
        </select></div>
      <button class="btn sm ghost" data-list-refresh>重新查询</button>
      <span class="spacer"></span>
      <span class="tiny muted-2" data-list-count></span>
    </div>
    <div class="tiny muted-2 mt6">服务端只提供按任务查询，没有站点级工单列表；状态/类型筛选为本页客户端过滤。</div>
    <div class="mt10" data-list-slot>${emptyState('先按任务号查询', '输入任务号后读取该任务的接管工单；接口不会返回站点级全量工单。')}</div>`,
  });
}

export function render(ctx) {
  const initial = String((ctx.query && ctx.query.taskId) || ctx.sub || '').trim();
  return `
    ${pageHead(meta.title, meta.subtitle, `
      <button class="btn sm ghost" data-reload title="重新读取任务与工单">刷新</button>
      <button class="btn sm primary" data-create disabled title="先按任务号查询工单">发起接管</button>`)}
    ${sourceBanner('live', '任务与工单来自 GET /console/tasks/{taskId} 与 /console/tasks/{taskId}/takeovers；创建/确认/恢复是 D23/D24 真实写路由，成功后会重新查询工单。')}
    <div class="mt14">${card({
      title: '按任务查工单',
      hint: 'task.read',
      body: `<div class="row" style="flex-wrap:wrap;gap:8px;align-items:flex-end">
        <div class="field" style="margin:0;min-width:300px;flex:1">
          <label for="tkTaskId">任务号（taskId）</label>
          <input class="input" id="tkTaskId" value="${esc(initial)}" placeholder="例如 T-20261223-0001" autocomplete="off">
          <div class="help">输入任务号后查询该任务的工单；任务不存在时服务端返回 404 TASK_NOT_FOUND。</div>
        </div>
        <button class="btn sm primary" data-query>按任务查工单</button>
      </div>`,
    })}</div>
    <div class="mt14" data-task-block>${initial
      ? loadingState('正在读取任务概要…')
      : emptyState('等待输入任务号', '服务端按任务查询工单；请先输入 taskId 再查询。')}</div>
    <div class="mt14">${listCard()}</div>
    <div class="mt14">${flowCard()}</div>
    <div class="mt14">${matrixCard()}</div>
    ${apiPanel([
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/tasks/{taskId}', note: '任务存在性、状态与 taskVersion（task.read）' },
      { status: 'existing', path: 'GET /api/v1/sites/{siteId}/console/tasks/{taskId}/takeovers', note: '按任务返回工单，含签发人/有效期/确认人/确认时间（task.read；未配置 RCS_CONSOLE_TAKEOVER_DSN 时 503）' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/takeovers', note: '创建工单（takeover.create）；forced=true 需双人确认令牌' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/confirm', note: '现场确认（takeover.confirm）；PENDING → ACKNOWLEDGED，单人实名' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/recover', note: '强制恢复（takeover.recover）；FORCED + ACKNOWLEDGED，双人确认 + forceNote ≥ 8' },
      { status: 'existing', path: 'POST /api/v1/sites/{siteId}/console/task-action-tokens', note: '第二操作者签发一次性令牌（绑定动作+目标、10 分钟）' },
    ], { note: '没有站点级工单列表与单工单 GET；详情只能来自按任务查询结果，页面不按 takeoverId 编造字段。' })}`;
}

// ---------- 交互 ----------

export async function mount(root, ctx) {
  const taskInput = root.querySelector('#tkTaskId');
  const taskSlot = root.querySelector('[data-task-block]');
  const listSlot = root.querySelector('[data-list-slot]');
  const stateSel = root.querySelector('#tkState');
  const kindSel = root.querySelector('#tkKind');
  const countEl = root.querySelector('[data-list-count]');
  const createBtn = root.querySelector('[data-create]');

  let taskId = String((ctx.query && ctx.query.taskId) || ctx.sub || '').trim();
  let task = null;
  let items = [];
  let timer = null;
  let seq = 0;

  const findItem = (id) => items.find((t) => String(t.takeoverId) === String(id)) || null;

  const stopTicker = () => {
    if (timer) {
      clearInterval(timer);
      timer = null;
    }
  };

  // 每秒刷新列表与抽屉里的有效期倒计时；页面被替换（root 脱离文档）或没有节点时自动停止。
  const startTicker = () => {
    stopTicker();
    const tick = () => {
      if (!root.isConnected) {
        stopTicker();
        return;
      }
      const nodes = document.querySelectorAll('[data-takeover-expires]');
      if (!nodes.length) {
        stopTicker();
        return;
      }
      nodes.forEach((node) => {
        const c = countdownText(node.getAttribute('data-takeover-expires'));
        const text = c.expired ? '已过期' : `剩 ${c.text}`;
        if (node.textContent !== text) node.textContent = text;
        node.classList.toggle('muted-2', c.expired);
      });
    };
    tick();
    timer = setInterval(tick, 1000);
  };

  const refresh = () => (taskId ? load(taskId) : Promise.resolve());

  const updateCreateButton = () => {
    const gate = createGate(task, items);
    createBtn.disabled = !gate.enabled;
    createBtn.title = gate.enabled
      ? 'takeover.create：创建接管工单（FORCED 需双人确认）'
      : gate.why;
  };

  const renderTaskBlock = () => {
    const s = task || {};
    const gate = createGate(task, items);
    updateCreateButton();
    const body = `${kv([
      ['taskId', `<span class="mono">${esc(s.taskId || taskId || '—')}</span>`],
      ['externalTaskId', `<span class="mono">${esc(s.externalTaskId || '—')}</span>`],
      ['内部状态', taskStateBadge(s.state || '')],
      ['taskVersion', `<span class="mono">v${esc(strNum(s.taskVersion))}</span>`],
      ['车辆 / 车型', `<span class="mono tiny">${esc(s.vehicleId || '—')}</span><div class="tiny muted-2">${esc(s.machineType || '—')}</div>`],
      ['当前步骤', `<span class="mono tiny">${esc(s.currentStepId || '—')}</span>`],
      ['来源 / 批次', `${esc(s.sourceId || '—')}${s.batchId ? ` · <span class="mono tiny">${esc(s.batchId)}</span>` : ''}`],
      ['原因码 / 下一步', s.reasonCode
        ? `<span class="mono">${esc(s.reasonCode)}</span>${s.nextAction ? `<div class="tiny muted-2">${esc(s.nextAction)}</div>` : ''}`
        : '<span class="muted-2">—</span>'],
      ['创建 / 更新', `${esc(fmtAt(s.createdAt, true))} / ${esc(fmtAt(s.updatedAt, true))}`],
    ])}
    ${gate.enabled
      ? notice('ok', '创建入口可用', '任务非终态且没有未收尾工单；常规协助接管单人实名，强制接管会进入双人确认流程。')
      : notice('warn', '创建入口置灰', esc(gate.why))}`;
    taskSlot.innerHTML = card({
      title: '任务概要',
      hint: 'GET /console/tasks/{taskId} · includePayload=false',
      right: `<span class="mono tiny">${esc(taskId)}</span>`,
      body,
    });
  };

  const renderQueryError = (err) => {
    const code = reasonOf(err);
    const c = reasonCopy(code, { action: 'query', err, status: err.status });
    taskSlot.innerHTML = card({
      title: '任务与工单查询失败',
      hint: 'GET /console/tasks/{taskId} · task.read',
      body: `<div class="state error">
        <div class="title">${esc(c.title)}</div>
        <div class="desc">${esc(c.desc)}</div>
        <div class="desc">下一步：${esc(c.next)}</div>
        <div class="desc mono tiny">HTTP ${esc(err.status || '—')} · reason ${esc(code || '—')} · code ${esc(err.code || '—')} · requestId ${esc(err.requestId || '—')}</div>
        <div class="mt10"><button class="btn sm primary" data-query-retry>重新查询</button></div>
      </div>`,
    });
    listSlot.innerHTML = emptyState('未查询工单', '任务概要读取失败，未继续请求接管工单列表；修复任务查询后再试。');
    updateCreateButton();
  };

  const renderListError = (err) => {
    const code = reasonOf(err);
    const c = reasonCopy(code, { action: 'query', err, status: err.status });
    listSlot.innerHTML = `<div class="state error">
      <div class="title">${esc(c.title)}</div>
      <div class="desc">${esc(c.desc)}</div>
      <div class="desc">下一步：${esc(c.next)}</div>
      <div class="desc mono tiny">HTTP ${esc(err.status || '—')} · reason ${esc(code || '—')} · code ${esc(err.code || '—')} · requestId ${esc(err.requestId || '—')}</div>
      <div class="mt10"><button class="btn sm" data-list-refresh>重新查询</button></div>
    </div>`;
    if (countEl) countEl.textContent = '';
  };

  const renderList = () => {
    // 工单列表决定「是否已有未收尾工单」，必须回写任务卡的创建使能说明，
    // 否则任务卡会停留在刚读完概要时的误判。
    renderTaskBlock();
    const st = stateSel ? stateSel.value : '';
    const kd = kindSel ? kindSel.value : '';
    const filtered = items.filter((t) => (!st || up(t.state) === st) && (!kd || up(t.kind) === kd));
    if (countEl) {
      countEl.textContent = items.length
        ? `全部 ${items.length} 张 · 当前筛选 ${filtered.length} 张`
        : '';
    }
    if (!items.length) {
      listSlot.innerHTML = `${emptyState('该任务没有接管工单',
        '服务端按任务返回 0 张工单（含已收尾）；发起接管后会在这里出现。',
        createGate(task, items).enabled ? '<button class="btn sm primary" data-create-again>发起接管</button>' : '')}
        <div class="tiny muted-2 mt6">排序：服务端按 created_at 倒序（新工单在前）。</div>`;
      return;
    }
    if (!filtered.length) {
      listSlot.innerHTML = `${emptyState('当前筛选没有工单',
        '工单存在，但状态/类型筛选无匹配；放宽筛选即可看到全部工单。')}
        <div class="tiny muted-2 mt6">筛选仅作用于本页已查询到的工单，不会请求服务端做二次过滤。</div>`;
      return;
    }
    listSlot.innerHTML = `${table({
      columns: [
        {
          label: '工单 / 创建人',
          render: (t) => `<span class="mono">${esc(t.takeoverId)}</span>
            <div class="tiny muted-2">${esc(t.createdBy || '—')} · ${esc(fmtAt(t.createdAt, true))}</div>`,
        },
        { label: '类型', render: (t) => kindBadge(t) },
        { label: '状态', render: (t) => takeoverStateBadge(t.state) },
        { label: '发起原因', cls: 'small', render: (t) => esc(t.reason || '—') },
        {
          label: '签发人 / 签发时间',
          render: (t) => (t.issuedBy
            ? `<span class="mono tiny">${esc(t.issuedBy)}</span><div class="tiny muted-2">${esc(fmtAt(t.issuedAt, true))}</div>`
            : '<span class="tiny muted-2">无令牌（常规协助）</span>'),
        },
        { label: '有效期倒计时', render: (t) => expiryHtml(t.expiresAt) },
        {
          label: '确认人 / 确认时间',
          render: (t) => (t.confirmedBy || t.confirmedAt
            ? `<span class="mono tiny">${esc(t.confirmedBy || '—')}</span><div class="tiny muted-2">${esc(fmtAt(t.confirmedAt, true))}</div>`
            : '<span class="tiny muted-2">未确认</span>'),
        },
        { label: '操作', cls: 'nowrap', render: (t) => actionButtons(t, task) },
      ],
      rows: filtered,
      rowAttr: (t) => `class="clickable" data-takeover-id="${esc(t.takeoverId)}"`,
    })}
    <div class="tiny muted-2 mt6">有效期是创建时消费的双人确认令牌窗口（仅 FORCED 有），不是工单有效期；工单不因该时间失效。点击行或「详情」查看完整字段。</div>`;
    startTicker();
  };

  const load = async (id) => {
    const current = ++seq;
    taskId = id;
    if (taskInput && taskInput.value !== id) taskInput.value = id;
    task = null;
    items = [];
    updateCreateButton();
    taskSlot.innerHTML = loadingState('正在读取任务概要…');
    listSlot.innerHTML = loadingState('正在读取接管工单…');
    if (countEl) countEl.textContent = '';
    try {
      const detail = await consoleReadApi.taskDetail(id, { includePayload: 'false' });
      if (current !== seq) return;
      task = detail.summary || null;
      renderTaskBlock();
    } catch (err) {
      if (current !== seq) return;
      task = null;
      renderQueryError(err);
      return;
    }
    try {
      const reply = await consoleReadApi.taskTakeovers(id);
      if (current !== seq) return;
      items = Array.isArray(reply.items) ? reply.items : [];
      renderList();
    } catch (err) {
      if (current !== seq) return;
      items = [];
      updateCreateButton();
      renderListError(err);
    }
  };

  // ---------- 双人确认（B 段） ----------

  const openDualModal = ({ action, label, targetId, summaryRows = [], send }) => {
    openModal({
      title: `双人确认 · ${label}`,
      wide: true,
      body: `${notice('warn', 'A 发起 → B 签发令牌 → A 带令牌提交',
    '第一次提交已被服务端拒绝（409 DUAL_CONFIRMATION_REQUIRED），本次未产生任何物理动作，并落一条 denied:DUAL_CONFIRMATION_REQUIRED 审计。'
    + '第二操作者签发令牌后，才由发起人带令牌重新提交。')}
      <div class="flow mt14">
        <div class="flow-step"><div class="idx">01</div><div class="name">A 发起</div><div class="tiny muted-2">当前会话已提交，未带令牌</div></div>
        <div class="flow-arrow">→</div>
        <div class="flow-step current"><div class="idx">02</div><div class="name">B 签发令牌</div><div class="tiny muted-2">第二操作者用自己的控制台令牌签发</div></div>
        <div class="flow-arrow">→</div>
        <div class="flow-step"><div class="idx">03</div><div class="name">A 提交</div><div class="tiny muted-2">发起人带一次性令牌重新提交</div></div>
      </div>
      <div class="mt14">${kv([
        ...summaryRows,
        ['动作码', `<span class="mono strong">${esc(action)}</span>`],
        ['目标', `<span class="mono">TASK · ${esc(targetId)}</span>`],
        ['令牌语义', '绑定「动作 + 目标」；一次性；10 分钟有效；签发人必须与提交人不同'],
      ])}</div>
      <div class="field mt14">
        <label for="tkIssuerToken">第二操作者的控制台令牌（RCS_API_CONSOLE_TOKENS）</label>
        <input class="input" id="tkIssuerToken" type="password" autocomplete="off" placeholder="必须是另一名操作者的令牌">
        <div class="help">与当前会话令牌相同会被服务端拒绝：双人确认要求两名不同操作者。令牌只在本弹窗内存中使用，不写 sessionStorage、不进 URL。</div>
      </div>
      <div class="form-error" data-dual-error></div>`,
      footer: '<button class="btn ghost" data-close>取消（不提交）</button><button class="btn primary" data-issue>由第二人签发令牌并提交</button>',
      onMount: (wrap) => {
        const input = wrap.querySelector('#tkIssuerToken');
        const errBox = wrap.querySelector('[data-dual-error]');
        const btn = wrap.querySelector('[data-issue]');
        btn.addEventListener('click', async () => {
          const issuerToken = (input.value || '').trim();
          errBox.textContent = '';
          if (!issuerToken) {
            errBox.textContent = '请填写第二操作者的控制台令牌';
            return;
          }
          if (issuerToken === state.token) {
            errBox.textContent = 'DUAL_CONFIRMATION_INVALID：与当前会话令牌相同，双人确认要求另一名操作者。';
            return;
          }
          btn.disabled = true;
          try {
            const tokenView = await consoleActionApi.issueActionToken({
              operationId: opID('token'),
              action,
              targetKind: 'TASK',
              targetId,
            }, issuerToken);
            const { reply, meta } = await send(tokenView.confirmationToken);
            closeModal();
            closeDrawer();
            showReceipt({
              title: ACTION_LABEL[action] || label,
              action,
              reply,
              meta: {
                ...meta,
                requestId: `${meta.requestId || '—'}｜令牌签发人 ${tokenView.issuerPrincipalId || '—'} · 有效至 ${fmtAt(tokenView.expiresAt, true)}`,
              },
            });
            await refresh();
          } catch (err) {
            btn.disabled = false;
            const code = reasonOf(err);
            const c = reasonCopy(code, { action, err, status: err.status });
            errBox.innerHTML = `<div class="mono tiny">${esc(code || 'REQUEST_FAILED')}</div>
              <div>${esc(c.title)}</div>
              <div class="tiny">${esc(c.desc)}</div>
              <div class="tiny">下一步：${esc(c.next)}</div>
              <div class="tiny mono">HTTP ${esc(err.status || '—')} · requestId ${esc(err.requestId || '—')}</div>`;
          }
        });
      },
    });
  };

  // ---------- 回执与拒绝 ----------

  const showReceipt = ({ title, action, reply, meta }) => {
    const tv = reply.takeover || null;
    const rows = [
      ['动作码', `<span class="mono">${esc(reply.action || action)}</span>`],
      ['taskId', `<span class="mono">${esc(reply.taskId || (tv && tv.taskId) || '—')}</span>`],
    ];
    if (tv) {
      rows.push(
        ['takeoverId', `<span class="mono">${esc(tv.takeoverId || '—')}</span>`],
        ['kind / state', `${kindBadge(tv)} · ${takeoverStateBadge(tv.state)}`],
        ['createdBy / confirmedBy', `<span class="mono tiny">${esc(tv.createdBy || '—')}</span> / <span class="mono tiny">${esc(tv.confirmedBy || '未确认')}</span>`],
        ['createdAt / updatedAt', `${esc(fmtAt(tv.createdAt, true))} / ${esc(fmtAt(tv.updatedAt, true))}`],
      );
      if (tv.reason) rows.push(['发起原因', esc(tv.reason)]);
    }
    rows.push(
      ['requestId', `<span class="mono tiny">${esc(meta.requestId || '—')}</span>`],
      ['收到时间', `<span class="mono tiny">${esc(meta.receivedAt || '—')}</span>`],
    );
    const state = tv ? up(tv.state) : '';
    let next = '写请求已受理：以服务端回执为准，页面会重新查询任务与工单。';
    if (state === 'PENDING') {
      next = '工单 PENDING：下一步由现场负责人做「现场确认」（takeover.confirm，单人实名）；强制接管恢复需 ACKNOWLEDGED 后再走 takeover.recover。';
    } else if (state === 'ACKNOWLEDGED') {
      next = '工单 ACKNOWLEDGED：FORCED 工单可继续「强制恢复」（双人确认 + forceNote ≥ 8）；常规协助接管走 task.resume 六项校验。';
    } else if (state === 'SETTLED') {
      next = '工单 SETTLED：任务已回 READY 并由调度重选车辆；车辆绑定已清空，残留清理计数在服务端审计 detail.clearedResidue。';
    }
    openModal({
      title: `${title}已受理${tv ? ` · ${tv.takeoverId || ''}` : ''}`,
      wide: true,
      body: `${kv(rows)}${notice('', '下一步', esc(next))}`,
      footer: '<button class="btn ghost" data-close>关闭</button><button class="btn primary" data-recheck>重新查询工单</button>',
      onMount: (wrap) => {
        const btn = wrap.querySelector('[data-recheck]');
        if (btn) {
          btn.addEventListener('click', () => {
            closeModal();
            refresh();
          });
        }
      },
    });
  };

  const openRejection = (action, err) => {
    const code = reasonOf(err);
    const c = reasonCopy(code, { action, err, status: err.status });
    let zeroWrite = '<div class="desc tiny">非业务拒绝（5xx/网络）：结果不确定，请按 requestId 追查后再决定是否重试。</div>';
    if (err.status === 409) {
      zeroWrite = `<div class="desc tiny">本次为业务拒绝：服务端未执行物理动作，并按 A25-2 落一条 <span class="mono">denied:${esc(code || 'UNKNOWN')}</span> 审计。</div>`;
    } else if (err.status === 403) {
      zeroWrite = '<div class="desc tiny">本次未执行任何物理动作：越权在授权校验阶段被拒，审计结果码为 <span class="mono">denied</span>。</div>';
    } else if (err.status >= 400 && err.status < 500) {
      zeroWrite = '<div class="desc tiny">本次未执行任何物理动作（请求在进入状态机前被拒）。</div>';
    }
    openModal({
      title: `${ACTION_LABEL[action] || action}被拒绝`,
      wide: true,
      body: `<div class="state error">
        <div class="title">拒绝码 ${esc(code || '（服务端未给稳定码）')}</div>
        <div class="desc">${esc(c.title)}</div>
        <div class="desc">${esc(c.desc)}</div>
        <div class="desc">下一步：${esc(c.next)}</div>
        <div class="desc mono tiny">HTTP ${esc(err.status || '—')} · code ${esc(err.code || '—')} · requestId ${esc(err.requestId || '—')}</div>
        ${zeroWrite}
      </div>`,
      footer: '<button class="btn ghost" data-close>关闭</button><button class="btn primary" data-recheck>重新查询工单</button>',
      onMount: (wrap) => {
        const btn = wrap.querySelector('[data-recheck]');
        if (btn) {
          btn.addEventListener('click', () => {
            closeModal();
            refresh();
          });
        }
      },
    });
  };

  // ---------- 创建接管 ----------

  const openCreateModal = () => {
    const gate = createGate(task, items);
    if (!gate.enabled) {
      openModal({
        title: '不能发起接管',
        body: notice('warn', '当前使能矩阵不满足', esc(gate.why)),
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    if (isSampleTaskId(taskId)) {
      openModal({
        title: SAMPLE_WRITE_BLOCKED,
        body: notice('warn', SAMPLE_WRITE_BLOCKED,
          `${esc(taskId)} 来自原型样本，不是真实接口数据；本页不发出任何写入请求。`),
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    const permMissing = !can(role(), 'takeover.create');
    openModal({
      title: `发起接管 · ${taskId}`,
      wide: true,
      body: `${permMissing
        ? notice('warn', '当前角色预设缺少动作码 takeover.create',
          '按 A25-1，服务端会返回 <span class="mono">403 ACTION_ACCESS_DENIED</span> 并落 <span class="mono">denied:ACTION_ACCESS_DENIED</span> 审计；本页仍允许提交，便于取证（判定以 console_grants 为准）。')
        : ''}
      ${notice('', 'takeover.create（只登记工单）',
    '工单只落 manual_takeovers 与审计：不改任务状态、不写预约、不发物理动作。常规协助接管（ASSIST）单人实名；强制接管（FORCED）必须双人确认。')}
      <div class="mt14">${kv([
        ['taskId', `<span class="mono">${esc(taskId)}</span>`],
        ['内部状态 / 版本', `${taskStateBadge((task && task.state) || '')} · <span class="mono">v${esc(strNum(task && task.taskVersion))}</span>`],
        ['已有未收尾工单', (items || []).filter((t) => OPEN_TAKEOVER_STATES.includes(up(t.state))).length
          ? `<span class="mono tiny">${esc((items || []).filter((t) => OPEN_TAKEOVER_STATES.includes(up(t.state))).map((t) => t.takeoverId).join('、'))}</span>`
          : '<span class="muted-2">无</span>'],
      ])}</div>
      <label class="checkline mt14"><input type="checkbox" id="tkForced">
        <span>强制接管（FORCED，需双人确认）
          <div class="help">常规协助接管（ASSIST）单人实名；勾选后首次提交会收到 409 DUAL_CONFIRMATION_REQUIRED，随后由第二操作者签发令牌再提交。</div>
        </span></label>
      <div class="field"><label for="tkReason">接管原因（必填，4..512 字符，写入审计）</label>
        <textarea class="textarea" id="tkReason" rows="3" placeholder="例如：WMS 撤单 WMS-88231-REV2，现场确认 3 号口可停"></textarea>
        <div class="help">禁止写入令牌、密码或完整报文；原因随请求上报，服务端按动作/主体/对象落审计。</div>
      </div>
      <div class="form-error" data-form-error></div>`,
      footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>提交</button>',
      onMount: (wrap) => {
        const forcedEl = wrap.querySelector('#tkForced');
        const reasonEl = wrap.querySelector('#tkReason');
        const errBox = wrap.querySelector('[data-form-error]');
        const btn = wrap.querySelector('[data-submit]');
        btn.addEventListener('click', async () => {
          const reason = (reasonEl.value || '').trim();
          const forced = Boolean(forcedEl && forcedEl.checked);
          errBox.textContent = '';
          if (Array.from(reason).length < 4) {
            errBox.textContent = '请填写不少于 4 个字符的接管原因';
            return;
          }
          if (Array.from(reason).length > 512) {
            errBox.textContent = '原因不得超过 512 字符';
            return;
          }
          const body = { operationId: opID('takeover'), taskId, reason, forced };
          btn.disabled = true;
          try {
            const meta = {};
            const reply = await consoleActionApi.createTakeover(body, meta);
            closeModal();
            closeDrawer();
            showReceipt({ title: '发起接管', action: 'takeover.create', reply, meta });
            await refresh();
          } catch (err) {
            btn.disabled = false;
            if (reasonOf(err) === 'DUAL_CONFIRMATION_REQUIRED') {
              openDualModal({
                action: 'takeover.create',
                label: '强制接管',
                targetId: taskId,
                summaryRows: [
                  ['接管形态', forced ? badge('强制接管 FORCED', 'danger') : badge('常规协助 ASSIST', 'info')],
                  ['发起原因', esc(reason)],
                ],
                send: (token) => {
                  const meta = {};
                  return consoleActionApi.createTakeover({ ...body, confirmationToken: token }, meta)
                    .then((reply) => ({ reply, meta }));
                },
              });
              return;
            }
            openRejection('takeover.create', err);
          }
        });
      },
    });
  };

  // ---------- 现场确认 ----------

  const openConfirmModal = (t) => {
    const gate = confirmGate(t);
    if (!gate.enabled) {
      openModal({
        title: '不能现场确认',
        body: notice('warn', '当前使能矩阵不满足', esc(gate.why)),
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    if (isSampleTaskId(taskId)) {
      openModal({
        title: SAMPLE_WRITE_BLOCKED,
        body: notice('warn', SAMPLE_WRITE_BLOCKED,
          `${esc(taskId)} 来自原型样本，不是真实接口数据；本页不发出任何写入请求。`),
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    const permMissing = !can(role(), 'takeover.confirm');
    openModal({
      title: `现场确认 · ${t.takeoverId}`,
      wide: true,
      body: `${permMissing
        ? notice('warn', '当前角色预设缺少动作码 takeover.confirm',
          '服务端仍会按 console_grants 判定；缺少授权时返回 <span class="mono">403 ACTION_ACCESS_DENIED</span>。')
        : ''}
      ${notice('', 'takeover.confirm（单人实名 + 审计）',
    '只把工单从 PENDING 改为 ACKNOWLEDGED，并记录确认人与确认时间；不改任务状态、不发物理动作。')}
      <div class="mt14">${kv(takeoverKvRows(t))}</div>
      <div class="field mt14"><label for="tkConfirmNote">现场确认备注（选填）</label>
        <textarea class="textarea" id="tkConfirmNote" rows="3" placeholder="例如：已核对模式/位姿/载荷/在途命令四项，货物在位"></textarea>
        <div class="help">备注写入工单 confirm_note 与审计；禁止写入令牌、密码。</div>
      </div>
      <div class="form-error" data-form-error></div>`,
      footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>确认（实名）</button>',
      onMount: (wrap) => {
        const noteEl = wrap.querySelector('#tkConfirmNote');
        const errBox = wrap.querySelector('[data-form-error]');
        const btn = wrap.querySelector('[data-submit]');
        btn.addEventListener('click', async () => {
          const note = (noteEl.value || '').trim();
          errBox.textContent = '';
          if (Array.from(note).length > 512) {
            errBox.textContent = '备注不得超过 512 字符';
            return;
          }
          const meta = {};
          btn.disabled = true;
          try {
            const reply = await consoleActionApi.confirmTakeover(t.takeoverId, {
              operationId: opID('takeover-confirm'),
              confirmNote: note,
            }, meta);
            closeModal();
            closeDrawer();
            showReceipt({ title: '现场确认', action: 'takeover.confirm', reply, meta });
            // 确认后必须重查：确认人与确认时间、ACKNOWLEDGED 状态以只读查询为准。
            await refresh();
          } catch (err) {
            btn.disabled = false;
            openRejection('takeover.confirm', err);
          }
        });
      },
    });
  };

  // ---------- 强制恢复 ----------

  const openRecoverModal = (t) => {
    const gate = recoverGate(t, task);
    if (!gate.enabled) {
      openModal({
        title: '不能强制恢复',
        body: notice('warn', '当前使能矩阵不满足', esc(gate.why)),
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    if (isSampleTaskId(taskId)) {
      openModal({
        title: SAMPLE_WRITE_BLOCKED,
        body: notice('warn', SAMPLE_WRITE_BLOCKED,
          `${esc(taskId)} 来自原型样本，不是真实接口数据；本页不发出任何写入请求。`),
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    const permMissing = !can(role(), 'takeover.recover');
    openModal({
      title: `强制恢复 · ${t.takeoverId}`,
      wide: true,
      body: `${permMissing
        ? notice('warn', '当前角色预设缺少动作码 takeover.recover',
          '服务端仍会按 console_grants 判定；缺少授权时返回 <span class="mono">403 ACTION_ACCESS_DENIED</span>。')
        : ''}
      ${notice('danger', 'takeover.recover（强制恢复）',
    '六项硬校验必须通过；位置一致性与载货一致性可降级并记入审计 degradedChecks。成功后工单 SETTLED、任务回 READY、车辆绑定清空，由调度重选车辆。')}
      <div class="mt14">${kv(takeoverKvRows(t))}</div>
      <div class="field mt14"><label for="tkForceNote">现场理由 forceNote（必填，去空白 ≥ 8 字符）</label>
        <textarea class="textarea" id="tkForceNote" rows="3" placeholder="例如：现场已人工将货物移至 3 号口，车辆复位完成"></textarea>
        <div class="help">写入审计 detail.forceNote；不足 8 个字符服务端返回 FORCE_NOTE_REQUIRED。</div>
      </div>
      <div class="field"><label for="tkEvidenceRefs">现场证据 evidenceRefs（选填，逗号分隔）</label>
        <input class="input" id="tkEvidenceRefs" placeholder="photo://inc-20261223-01/1, workorder://INC-20261223-01">
        <div class="help">只记录审计引用，不校验可达性，也不作为放行依据。</div>
      </div>
      <div class="field"><label for="tkExpected">expectedTaskVersion（可选，CAS）</label>
        <input class="input" id="tkExpected" value="${esc(strNum(task && task.taskVersion, ''))}" inputmode="numeric">
        <div class="help">留空表示不做版本 CAS；填写后与服务端不一致返回 TASK_VERSION_CONFLICT（不自动覆盖）。</div>
      </div>
      <div class="form-error" data-form-error></div>`,
      footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>提交强制恢复</button>',
      onMount: (wrap) => {
        const noteEl = wrap.querySelector('#tkForceNote');
        const refsEl = wrap.querySelector('#tkEvidenceRefs');
        const expectedEl = wrap.querySelector('#tkExpected');
        const errBox = wrap.querySelector('[data-form-error]');
        const btn = wrap.querySelector('[data-submit]');
        btn.addEventListener('click', async () => {
          const note = (noteEl.value || '').trim();
          const refs = (refsEl.value || '').split(',').map((x) => x.trim()).filter(Boolean);
          const expectedRaw = (expectedEl.value || '').trim();
          errBox.textContent = '';
          if (Array.from(note).length < 8) {
            errBox.textContent = 'forceNote 去空白后不得少于 8 个字符（服务端会返回 FORCE_NOTE_REQUIRED）';
            return;
          }
          if (expectedRaw && !/^\d+$/.test(expectedRaw)) {
            errBox.textContent = 'expectedTaskVersion 只接受十进制整数，或留空';
            return;
          }
          const body = { operationId: opID('takeover-recover'), forceNote: note };
          if (refs.length) body.evidenceRefs = refs;
          if (expectedRaw) body.expectedTaskVersion = Number(expectedRaw);
          const meta = {};
          btn.disabled = true;
          try {
            const reply = await consoleActionApi.recoverTakeover(t.takeoverId, body, meta);
            closeModal();
            closeDrawer();
            showReceipt({ title: '强制恢复', action: 'takeover.recover', reply, meta });
            await refresh();
          } catch (err) {
            btn.disabled = false;
            if (reasonOf(err) === 'DUAL_CONFIRMATION_REQUIRED') {
              openDualModal({
                action: 'takeover.recover',
                label: '强制恢复',
                targetId: taskId,
                summaryRows: [
                  ['工单', `<span class="mono">${esc(t.takeoverId)}</span> · ${takeoverStateBadge(t.state)}`],
                  ['forceNote', esc(note)],
                  ['evidenceRefs', refs.length ? refs.map((r) => `<span class="mono tiny">${esc(r)}</span>`).join('<br>') : '<span class="muted-2">—</span>'],
                  ['expectedTaskVersion', expectedRaw ? `<span class="mono">${esc(expectedRaw)}</span>` : '<span class="muted-2">未锁定</span>'],
                ],
                send: (token) => {
                  const m = {};
                  return consoleActionApi.recoverTakeover(t.takeoverId, { ...body, confirmationToken: token }, m)
                    .then((reply) => ({ reply, meta: m }));
                },
              });
              return;
            }
            openRejection('takeover.recover', err);
          }
        });
      },
    });
  };

  // ---------- 详情抽屉 ----------

  const openDetailDrawer = (t) => {
    const cg = confirmGate(t);
    const rg = recoverGate(t, task);
    openDrawer({
      title: `接管工单 · ${t.takeoverId}`,
      body: `${kv(takeoverKvRows(t))}
        <div class="mt14">${notice('', '动作使能判定', `
          <div class="tiny">现场确认：${cg.enabled ? '可用（PENDING）' : esc(cg.why)}</div>
          <div class="tiny mt6">强制恢复：${rg.enabled ? '可用（FORCED + ACKNOWLEDGED）' : esc(rg.why)}</div>
          <div class="tiny mt6">权限码：<span class="mono">takeover.confirm</span> / <span class="mono">takeover.recover</span>；最终以服务端 console_grants 与稳定拒绝码为准。</div>`)}</div>
        <div class="mt14">${actionButtons(t, task, false)}</div>`,
      onMount: (wrap) => {
        startTicker();
        wrap.addEventListener('click', (e) => {
          const btn = e.target.closest('[data-act]');
          if (!btn || btn.disabled) return;
          e.preventDefault();
          if (btn.getAttribute('data-act') === 'confirm') openConfirmModal(t);
          if (btn.getAttribute('data-act') === 'recover') openRecoverModal(t);
        });
      },
    });
  };

  // ---------- 事件绑定 ----------

  const go = () => {
    const id = (taskInput.value || '').trim();
    if (!id) {
      toast('请输入任务号', '服务端只提供按任务查询工单，没有站点级工单列表。', 'warn');
      taskInput.focus();
      return;
    }
    const next = `#/takeover?taskId=${encodeURIComponent(id)}`;
    if (location.hash === next) {
      load(id);
      return;
    }
    location.hash = next;
  };

  root.addEventListener('click', (e) => {
    if (e.target.closest('[data-query]')) {
      go();
      return;
    }
    if (e.target.closest('[data-create], [data-create-again]')) {
      openCreateModal();
      return;
    }
    if (e.target.closest('[data-reload], [data-list-refresh]')) {
      if (!taskId) {
        toast('尚未查询任务', '先输入任务号再刷新。', 'warn');
        return;
      }
      load(taskId);
      return;
    }
    if (e.target.closest('[data-query-retry]')) {
      if (taskId) load(taskId);
      else go();
      return;
    }
    const act = e.target.closest('[data-act]');
    if (act) {
      if (act.disabled) return;
      e.preventDefault();
      e.stopPropagation();
      const t = findItem(act.getAttribute('data-id'));
      if (!t) {
        toast('工单已变化', '请重新查询工单列表后再操作。', 'warn');
        return;
      }
      const kind = act.getAttribute('data-act');
      if (kind === 'detail') openDetailDrawer(t);
      if (kind === 'confirm') openConfirmModal(t);
      if (kind === 'recover') openRecoverModal(t);
      return;
    }
    const row = e.target.closest('[data-takeover-id]');
    if (row) {
      const t = findItem(row.getAttribute('data-takeover-id'));
      if (t) openDetailDrawer(t);
    }
  });

  root.addEventListener('change', (e) => {
    if (!taskId) return;
    if (e.target === stateSel || e.target === kindSel) renderList();
  });

  if (taskInput) {
    taskInput.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') go();
    });
  }

  if (taskId) {
    await load(taskId);
  } else {
    updateCreateButton();
  }
}
