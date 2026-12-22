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

// explain 在服务端未给 msg 时给出稳定原因码解释（22 / 22-1 契约）。
function explain(status, code, reason) {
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
    throw new ApiError({
      status: resp.status,
      code: bodyCode,
      msg: sanitizeMsg(resp.status, rawMsg, bodyReason),
      reason: bodyReason,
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
  devices: (query) => request('/console/devices', { query }),
  facilities: (query) => request('/console/facilities', { query }),
  resources: (query) => request('/console/resources', { query }),
  waitingGraph: (query) => request('/console/waiting-graph', { query }),
  productionState: (meta) => request('/console/production-state', { meta }),
};

// downloadExport 以 Bearer 拉取已就绪制品并触发浏览器保存。
// 返回 { sizeBytes, sha256 }（十六进制），供页面与服务端 sha256 比对。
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
