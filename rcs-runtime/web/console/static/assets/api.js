// rcs-api HTTP 客户端：只读运维路由 + 22 契约控制台处置路由。
//
// 鉴权：控制台令牌（RCS_API_CONSOLE_TOKENS，principal 可读名）。
// 错误信封：{code, msg, reason?, requestId, retryAfterMs?}，同时返回 X-Request-Id 头；
// 联调时页面需展示 requestId 便于按 08/22 追查。

import { state } from './state.js';

// ApiError 统一承载 HTTP 状态、稳定 reason、请求流水与重试提示。
export class ApiError extends Error {
  constructor({ status, code, msg, reason, issues, path, requestId, retryAfterMs }) {
    super(msg || `请求失败（HTTP ${status}）`);
    this.name = 'ApiError';
    this.status = status;
    this.code = code || '';
    this.reason = reason || '';
    this.issues = issues || [];
    this.path = path || '';
    this.requestId = requestId || '';
    this.retryAfterMs = retryAfterMs || 0;
  }
}

// codeOf 从「稳定码: 说明」形式的 msg 里取出稳定码。
//
// PR #70 的写路由里，业务拒绝由核心用 status.Errorf(codes.X, "CODE: 说明") 返回，
// 只有一部分错误附带 ErrorDetail（reason 字段）。所以稳定码既可能出现在信封的
// reason 上，也可能是 msg 的首段——两者都要能取到，界面才能显示码而不是只显示中文。
export function codeOf(text) {
  const m = /^\s*([A-Z][A-Z0-9_]{3,})\s*:/.exec(String(text || ''));
  return m ? m[1] : '';
}

// REASON_HINTS 是任务处置与任务状态的稳定原因码字典（只做「人话 + 下一步」解释，
// 不改变任何判定）。口径来源：PR #70 的 core 拒绝码常量（internal/core/control.go、
// reassign.go、console_write.go）与详情投影 controlReasonHints。
// 未收录的码一律原样展示并标注「未映射」，与 fleet.js 的 BLOCK_REASONS 约定一致。
export const REASON_HINTS = {
  // ---- 双人确认（载货取消 / 已载货腿改派 / 强制接管）----
  DUAL_CONFIRMATION_REQUIRED: ['该动作需第二操作者确认', '由另一名操作者签发确认令牌后，携带令牌重新提交；本次未产生任何物理动作'],
  DUAL_CONFIRMATION_INVALID: ['确认令牌不可用', '令牌可能过期、已被使用、动作/目标不匹配，或由同一主体签发并提交；请重新签发（一次性，10 分钟）'],
  DUAL_CONFIRMATION_NOT_REQUIRED: ['该动作不需要双人确认', '单人实名执行即可，令牌不参与判定'],
  // ---- 取消 ----
  CANCEL_IN_TRANSFER: ['货物交接中不允许普通取消', '等交接收尾后重试，或转人工接管（takeover.create）；本次零物理写'],
  NO_SAFE_STOP_POINT: ['执行中取消缺少合法停靠点', '改查站点冻结停靠点配置，或转人工接管'],
  // ---- 暂停 ----
  PAUSE_IN_TRANSFER: ['交接中或持货时不允许暂停', '等交接完成（货物落位）后再暂停'],
  // 对照稿提议的边界超时告警码，服务端本期未落地；仅用于「万一上游加了这个码」时不显示原码裸奔。
  PAUSE_BOUNDARY_TIMEOUT: ['暂停到段边界超时（对照稿提议码，本期服务端未落地）', '继续等待段末并核对告警；本版没有撤销暂停意图的接口'],
  // ---- 恢复六项校验 ----
  TASK_VERSION_CONFLICT: ['任务版本已推进', '重新读取任务详情，用最新 taskVersion 再试'],
  VEHICLE_REBOUND: ['车辆绑定已变化', '改走腿级改派，不要期望原地恢复'],
  AUTHORIZATION_EXPIRED: ['授权已过期或版本已变', '原段失效：服务端按 REDISPATCH 回待调度重新派车'],
  SITE_NOT_READY: ['站点非生产态', '等站点恢复生产态与租约后再恢复'],
  BINDING_VERSION_CHANGED: ['地图/流程/激活版本已变化', '走 D09 在途兼容流程，不要强制恢复'],
  RESOURCE_PROTECTED: ['目标段资源被他人占用/冻结', '等资源释放，或改派到其它车'],
  // ---- 状态与改派 ----
  TASK_STATE_CONFLICT: ['当前任务状态不接受该动作', '按详情页阶段判定重选动作（已暂停才能恢复、终态不可再控制）'],
  CANCEL_STALLED: ['取消停在处理中（对照稿提议码，服务端暂未返回）', '按停稳证据等待收尾，或转人工接管'],
  REASSIGN_REQUIRES_BOUNDARY: ['存在在途动作，不能立刻改派', '先暂停到段边界（或等到段末）再改派'],
  REASSIGN_WITH_CARGO_FORBIDDEN: ['已载货腿默认禁止改派', '站点未开启「落货后改派」；先落货，或转人工接管'],
  REASSIGN_WITH_CARGO_PENDING_DROP: ['货物尚未落位', '先完成落货，再改派'],
  REASSIGN_IN_TRANSFER: ['车辆交接中不可改派', '等交接完成后重试'],
  REASSIGN_DISABLED: ['站点未启用在途控制', '该站点 RCS_D23_CONTROL_MODE=off，腿级改派不可用'],
  NO_VEHICLE_ASSIGNED: ['任务当前没有绑定车辆', '无需改派：任务已在等待调度'],
  TASK_IN_RECONCILIATION: ['取消处理中或对账中不可改派', '等对账/取消收尾后再决定'],
  // ---- 接管 ----
  TAKEOVER_DISABLED: ['站点未启用在途控制', '接管工单不可用，需运维确认 RCS_D23_CONTROL_MODE'],
  TAKEOVER_NOT_FOUND: ['接管工单不存在', '可能已过保留期或 takeoverId 有误'],
  TAKEOVER_STATE_CONFLICT: ['接管工单状态不允许该操作', '只有 PENDING 可现场确认；已确认的工单不再重复确认'],
  TAKEOVER_ALREADY_OPEN: ['该任务已有未收尾接管工单', '先处理已有工单（现场确认或收尾），不要重复开单'],
  // ---- 任务详情的解释性原因码（详情投影 controlReasonHints）----
  CANCEL_SCOPE_MISSING: ['取消范围未固定', '补齐取消范围后等待停稳证据'],
  CANCEL_AWAITING_STOP_EVIDENCE: ['取消处理中：等待车辆停稳证据', '等车辆在合法停靠点停稳后自动收尾；无需重复发起取消'],
  CANCEL_CARGO_PENDING_DROP: ['载货取消待落货', '处理待落货接管工单（现场落货并确认）后收尾'],
  PAUSED: ['已暂停', '恢复需通过六项校验；车辆绑定变化时走改派'],
  PAUSED_REDISPATCHED: ['已回待调度重新派车', '等待调度重新选车；无需再点恢复'],
  PAUSE_PENDING_BOUNDARY: ['暂停排队中：到段边界才生效', '任务仍是执行中，在途动作不中断；到段末自动落「已暂停」'],
  RESULT_UNKNOWN: ['命令结果未知', '先对账确认现场结果，再做取消/恢复/改派'],
  RESOURCE_PROTECTED_HINT: ['目标资源被保护', '等释放或改派'],
  ACTION_ACCESS_DENIED: ['缺少该动作码授权', '需要服务端 console_grants 授予对应动作码；不提示授权表内部细节'],
};

// explain 在服务端未给 msg 时给出稳定原因码解释（22 / 22-1 契约）。
function explain(status, code, reason) {
  if (reason && REASON_HINTS[reason]) return `${reason}：${REASON_HINTS[reason][0]}`;
  const byReason = {
    UNAUTHORIZED: 'UNAUTHORIZED：控制台令牌缺失或未登记（RCS_API_CONSOLE_TOKENS）',
    SITE_ACCESS_DENIED: 'SITE_ACCESS_DENIED：令牌站点、路径站点或服务端站点不一致',
    ROLE_ACCESS_DENIED: 'ROLE_ACCESS_DENIED：该令牌角色不得调用控制台处置方法',
    ACTION_ACCESS_DENIED: 'ACTION_ACCESS_DENIED：授权表可读但缺少对应动作授权行（console_grants）',
    CONSOLE_DISABLED: 'CONSOLE_DISABLED：未配置 RCS_API_CONSOLE_TOKENS，控制台路由关闭',
    AUTH_STORE_UNAVAILABLE: 'AUTH_STORE_UNAVAILABLE：授权表读取失败（瞬时故障，可重试；服务端不放行）',
    TASK_NOT_FOUND: 'TASK_NOT_FOUND：任务不存在（可能已过保留期或 taskId 有误）',
    INVALID_REQUEST: 'INVALID_REQUEST：枚举/布尔/数值/时间参数非法，或 pageToken 损坏',
    SITE_NOT_READY: 'SITE_NOT_READY：站点非生产/对账中/停写，控制台处置暂不可用',
    NOT_PRODUCER: 'NOT_PRODUCER：本实例不持有生产租约，不提供控制台处置',
    BACKPRESSURE: 'BACKPRESSURE：队列已满，请按 retryAfterMs 退避',
    IDEMPOTENCY_CONFLICT: 'IDEMPOTENCY_CONFLICT：同 operationId 不同业务参数',
    DEPENDENCY_UNAVAILABLE: 'DEPENDENCY_UNAVAILABLE：核心 ConsoleOps 不可达（gRPC 未就绪/连接失败）',
    // 接管工单只读查询（PR #73）：未配 RCS_CONSOLE_TAKEOVER_DSN 时该路由单独 503，不影响其它控制台路由。
    CONSOLE_TAKEOVER_READ_DISABLED: 'CONSOLE_TAKEOVER_READ_DISABLED：未配置 RCS_CONSOLE_TAKEOVER_DSN，接管工单只读查询未开启',
    CONSOLE_TAKEOVER_READ_FAILED: 'CONSOLE_TAKEOVER_READ_FAILED：接管工单查询执行失败（按 requestId 追查）',
    PAYLOAD_OVERRIDE_FORBIDDEN: 'PAYLOAD_OVERRIDE_FORBIDDEN：请求包含禁止字段（禁止改报文/批量）',
    INTERNAL: 'INTERNAL：后端内部错误，请按 requestId 追查',
  };
  if (reason && byReason[reason]) return byReason[reason];
  switch (status) {
    case 400: return 'INVALID_REQUEST：参数或报文校验未通过';
    case 401: return '未登录：控制台令牌缺失或未登记（RCS_API_CONSOLE_TOKENS）';
    case 403: return '无权限：站点不一致或缺少动作授权（SITE_ACCESS_DENIED / ACTION_ACCESS_DENIED）';
    case 404: return 'TASK_NOT_FOUND：任务不存在（仅任务详情）';
    case 409: return 'CONFLICT：状态/版本/幂等冲突';
    case 429: return 'RESOURCE_EXHAUSTED：限频或队列满，请退避后重试';
    case 501: return 'UNIMPLEMENTED：核心版本过旧，未实现 ConsoleOps';
    case 503: return '控制台未启用或依赖不可用（CONSOLE_DISABLED / DEPENDENCY_UNAVAILABLE / AUTH_STORE_UNAVAILABLE）';
    default: return code ? `服务端返回 ${code}` : `请求失败（HTTP ${status}）`;
  }
}

function buildQuery(params = {}) {
  const usp = new URLSearchParams();
  Object.entries(params).forEach(([k, v]) => {
    if (v !== undefined && v !== null && v !== '' && v !== 'all') usp.set(k, String(v));
  });
  const s = usp.toString();
  return s ? `?${s}` : '';
}

// sanitizeMsg 去掉依赖不可达时暴露的内部地址/端口与传输细节。
// 服务端未给稳定 reason 时，503 统一展示通用说明，避免把 gRPC 拨号目标泄露到界面。
function sanitizeMsg(status, msg, reason) {
  const raw = String(msg || '');
  if (/dial tcp|transport:|connection error|127\.0\.0\.1:\d+|:\d{4,5}\b/.test(raw)) {
    return reason ? explain(status, '', reason) : explain(status, '', 'DEPENDENCY_UNAVAILABLE');
  }
  return raw;
}

// request 统一请求：GET/POST、Bearer、错误信封、requestId 透传。
// token 未显式传入时使用控制台令牌；既有运维只读路由改用运维只读令牌。
// meta 由调用方传入对象，成功时回填 { status, requestId, receivedAt }：
// 只读页需要把「读取时点 + requestId」显示在页面上，才能与库内快照/访问日志对齐（G-07）。
export async function request(path, { method = 'GET', query, body, token, meta } = {}) {
  const bearer = token || state.token;
  if (!state.siteId || !bearer) {
    throw new ApiError({ status: 0, code: 'NOT_CONFIGURED', msg: '未配置站点或访问令牌' });
  }
  const url = `/api/v1/sites/${encodeURIComponent(state.siteId)}${path}${buildQuery(query)}`;
  const headers = {
    Authorization: `Bearer ${bearer}`,
    Accept: 'application/json',
  };
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  let resp;
  try {
    resp = await fetch(url, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
  } catch (err) {
    throw new ApiError({ status: 0, code: 'NETWORK', msg: `网络不可达：${err.message}`, path: url });
  }
  const text = await resp.text();
  let payload = null;
  if (text) {
    try { payload = JSON.parse(text); } catch { payload = null; }
  }
  const requestId = (payload && payload.requestId) || resp.headers.get('X-Request-Id') || '';
  if (!resp.ok) {
    const bodyReason = payload && payload.reason;
    const bodyCode = payload && payload.code;
    const rawMsg = (payload && payload.msg) || explain(resp.status, bodyCode, bodyReason);
    // 稳定码优先取信封 reason；缺失时从「CODE: 说明」的 msg 首段提取（PR #70 写路由常见形态）。
    const stable = bodyReason || codeOf(rawMsg);
    throw new ApiError({
      status: resp.status,
      code: bodyCode,
      msg: sanitizeMsg(resp.status, rawMsg, bodyReason || stable),
      reason: stable,
      issues: payload && payload.issues,
      path: url,
      requestId,
      retryAfterMs: payload && payload.retryAfterMs,
    });
  }
  if (payload === null) {
    throw new ApiError({ status: resp.status, code: 'BAD_BODY', msg: '响应不是合法 JSON', path: url, requestId });
  }
  if (meta) {
    meta.status = resp.status;
    meta.requestId = requestId;
    meta.receivedAt = new Date().toISOString();
  }
  return payload;
}

// 只读运维端点（RCS_API_ADMIN_TOKENS；未配置运维令牌时退回控制台令牌，由服务端判定）。
const opsToken = () => state.opsToken || state.token;
export const api = {
  opsStatus: () => request('/ops/status', { token: opsToken() }),
  outboxBacklog: () => request('/ops/outbox-backlog', { token: opsToken() }),
  diagnostics: (query) => request('/ops/diagnostics', { query, token: opsToken() }),
  audit: (query) => request('/ops/audit', { query, token: opsToken() }),
  releases: (query) => request('/releases', { query, token: opsToken() }),
  release: (activationId) => request(`/releases/${encodeURIComponent(activationId)}`, { token: opsToken() }),
  policyConfig: (query) => request('/policy-config', { query, token: opsToken() }),
};

// 22 契约控制台处置端点（Q9/Q11/Q12）。
export const consoleApi = {
  callbackEvents: (query) => request('/callback-events', { query }),
  callbackEvent: (eventId) => request(`/callback-events/${encodeURIComponent(eventId)}`),
  previewResend: (eventId, body) => request(`/callback-events/${encodeURIComponent(eventId)}/resend-preview`, { method: 'POST', body }),
  resend: (eventId, body) => request(`/callback-events/${encodeURIComponent(eventId)}/resend`, { method: 'POST', body }),
  handovers: (query) => request('/evidence/handovers', { query }),
  handover: (handoverId) => request(`/evidence/handovers/${encodeURIComponent(handoverId)}`),
  commands: (query) => request('/evidence/commands', { query }),
  createExport: (body) => request('/evidence-exports', { method: 'POST', body }),
  exportView: (exportId) => request(`/evidence-exports/${encodeURIComponent(exportId)}`),
  requestReevaluation: (body) => request('/dispatch-reevaluations', { method: 'POST', body }),
  reevaluation: (reevaluationId) => request(`/dispatch-reevaluations/${encodeURIComponent(reevaluationId)}`),
};

// D22 运营态势只读端点（V1.1，契约见 rcs-runtime/doc/22-1D22运营态势只读接口契约.md）。
// 全部为 GET；路由清单不含 /console/alarms（V1.2 预留），本版不接入。
export const consoleReadApi = {
  tasks: (query) => request('/console/tasks', { query }),
  taskDetail: (taskId, query) => request(`/console/tasks/${encodeURIComponent(taskId)}`, { query }),
  // D23/D24 第二段（现场确认）：按任务查接管工单（PR #73 只读路由，task.read）。
  // 返回 { taskId, items[] }；未配置 RCS_CONSOLE_TAKEOVER_DSN 时 503 CONSOLE_TAKEOVER_READ_DISABLED。
  taskTakeovers: (taskId) => request(`/console/tasks/${encodeURIComponent(taskId)}/takeovers`),
  devices: (query) => request('/console/devices', { query }),
  facilities: (query) => request('/console/facilities', { query }),
  resources: (query) => request('/console/resources', { query }),
  waitingGraph: (query) => request('/console/waiting-graph', { query }),
  productionState: (meta) => request('/console/production-state', { meta }),
};

// D23/D24 处置写端点（PR #70 · feat/d23-d24-console-write）。
//
// 七个 POST：四个任务动作（cancel/pause/resume/reassign）、接管创建、接管现场确认、
// 以及第二操作者签发一次性确认令牌。请求体字段由 api/console_write.go 的
// DisallowUnknownFields 严格校验：多一个字段就 400 INVALID_REQUEST，所以这里只传
// 契约里存在的键（不要传 undefined 之外的“猜字段”）。
//
// 令牌语义（core.requireDualConfirmTx）：绑定「动作 + 目标」，一次性、10 分钟有效，
// 且**签发人不得等于提交人**；因此界面上的第二人只能「签发令牌」，提交仍由发起人完成。
export const consoleActionApi = {
  taskAction: (taskId, action, body, meta) => request(
    `/console/tasks/${encodeURIComponent(taskId)}/${action}`, { method: 'POST', body, meta },
  ),
  createTakeover: (body, meta) => request('/console/takeovers', { method: 'POST', body, meta }),
  confirmTakeover: (takeoverId, body, meta) => request(
    `/console/takeovers/${encodeURIComponent(takeoverId)}/confirm`, { method: 'POST', body, meta },
  ),
  // N04 第三段强制恢复：FORCED + ACKNOWLEDGED，双人确认 + 必填 forceNote（≥8 字符）。
  recoverTakeover: (takeoverId, body, meta) => request(
    `/console/takeovers/${encodeURIComponent(takeoverId)}/recover`, { method: 'POST', body, meta },
  ),
  // token 传入第二操作者自己的控制台令牌：本请求的 principal 就是签发人。
  issueActionToken: (body, token) => request('/console/task-action-tokens', {
    method: 'POST', body, token,
  }),
};

// downloadExport 以 Bearer 拉取已就绪制品并触发浏览器保存。// 返回 { sizeBytes, sha256 }（十六进制），供页面与服务端 sha256 比对。
export async function downloadExport(exportId, filename) {
  const url = `/api/v1/sites/${encodeURIComponent(state.siteId)}/evidence-exports/${encodeURIComponent(exportId)}/download`;
  const resp = await fetch(url, { headers: { Authorization: `Bearer ${state.token}` } });
  if (!resp.ok) {
    let payload = null;
    try { payload = await resp.json(); } catch { payload = null; }
    throw new ApiError({
      status: resp.status,
      code: payload && payload.code,
      // 下载失败也要带 reason（如 ARTIFACT_DIGEST_MISMATCH），错误态据此说明原因。
      reason: payload && payload.reason,
      msg: sanitizeMsg(resp.status, (payload && payload.msg) || explain(resp.status, payload && payload.code, payload && payload.reason), payload && payload.reason),
      requestId: (payload && payload.requestId) || resp.headers.get('X-Request-Id') || '',
      path: url,
    });
  }
  const blob = await resp.blob();
  const buffer = await blob.arrayBuffer();
  let sha256 = '';
  if (globalThis.crypto && crypto.subtle) {
    const digest = await crypto.subtle.digest('SHA-256', buffer);
    sha256 = [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, '0')).join('');
  }
  const href = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = href;
  a.download = filename || `${exportId}.ndjson`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(href), 5000);
  return { sizeBytes: buffer.byteLength, sha256 };
}
