// rcs-api 只读 HTTP 客户端：统一 Bearer 鉴权、站点路径与错误信封解析。
//
// 现有路由（基线 a69b590，见设计说明 §2.2）：
//   GET /api/v1/sites/{siteId}/ops/status
//   GET /api/v1/sites/{siteId}/ops/outbox-backlog
//   GET /api/v1/sites/{siteId}/ops/diagnostics
//   GET /api/v1/sites/{siteId}/ops/audit
//   GET /api/v1/sites/{siteId}/releases
//   GET /api/v1/sites/{siteId}/releases/{activationId}
//   GET /api/v1/sites/{siteId}/policy-config
// 写路由（任务控制/回传重投/派发门禁复核/发布/策略写入）本版一律不发请求，
// 页面只展示交互与「接口待接入」标注，见各页面 stub 说明。

import { state } from './state.js';

// ApiError 统一承载 HTTP 状态、服务端 code/msg 与契约错误明细。
export class ApiError extends Error {
  constructor({ status, code, msg, reason, issues, path }) {
    super(msg || `请求失败（HTTP ${status}）`);
    this.name = 'ApiError';
    this.status = status;
    this.code = code || '';
    this.reason = reason || '';
    this.issues = issues || [];
    this.path = path || '';
  }
}

// explain 把 HTTP 状态与稳定业务码映射为中文说明（22 契约 §2.3/§3.5/§4.8/§5.6/§6.9）。
function explain(status, code, reason) {
  const byReason = {
    UNAUTHORIZED: 'UNAUTHORIZED：控制台令牌缺失或未登记（RCS_API_CONSOLE_TOKENS）',
    SITE_ACCESS_DENIED: 'SITE_ACCESS_DENIED：令牌站点、路径站点或服务端站点不一致',
    ROLE_ACCESS_DENIED: 'ROLE_ACCESS_DENIED：只读运维/策略角色不得调用控制台写方法',
    ACTION_ACCESS_DENIED: 'ACTION_ACCESS_DENIED：缺少对应动作授权行（console_grants）',
    CONSOLE_DISABLED: 'CONSOLE_DISABLED：未配置 RCS_API_CONSOLE_TOKENS，控制台路由整体关闭',
    SITE_NOT_READY: 'SITE_NOT_READY：站点非生产/对账中/停写，控制台处置暂不可用',
    NOT_PRODUCER: 'NOT_PRODUCER：本实例不持有生产租约，不提供控制台处置',
    BACKPRESSURE: 'BACKPRESSURE：队列已满，请按 retryAfterMs 退避',
    IDEMPOTENCY_CONFLICT: 'IDEMPOTENCY_CONFLICT：同 operationId 不同业务参数',
    DEPENDENCY_UNAVAILABLE: 'DEPENDENCY_UNAVAILABLE：依赖服务不可用',
  };
  if (reason && byReason[reason]) return byReason[reason];
  switch (status) {
    case 401:
      return 'UNAUTHORIZED：控制台令牌缺失或未登记';
    case 403:
      return 'SITE_ACCESS_DENIED / ACTION_ACCESS_DENIED：站点或动作授权不通过';
    case 404:
      return 'NOT_FOUND：对象不存在、跨站点或已过保留期';
    case 409:
      return 'CONFLICT：状态/版本/幂等冲突';
    case 422:
      return 'UNPROCESSABLE：契约校验未通过';
    case 429:
      return 'RESOURCE_EXHAUSTED：限频或队列满，请退避后重试';
    case 501:
      return 'UNIMPLEMENTED：核心版本过旧，未实现 ConsoleOps';
    case 503:
      return 'DEPENDENCY_UNAVAILABLE：依赖服务不可用（rcs-core / rcs-map / rcs-periph）';
    default:
      return code ? `服务端返回 ${code}` : `请求失败（HTTP ${status}）`;
  }
}

// buildQuery 拼接非空查询参数。
function buildQuery(params = {}) {
  const usp = new URLSearchParams();
  Object.entries(params).forEach(([k, v]) => {
    if (v !== undefined && v !== null && v !== '') usp.set(k, String(v));
  });
  const s = usp.toString();
  return s ? `?${s}` : '';
}

// request 发起只读 GET 请求并解析 JSON；错误统一抛 ApiError。
export async function request(path, { query } = {}) {
  if (!state.siteId || !state.token) {
    throw new ApiError({ status: 0, code: 'NOT_CONFIGURED', msg: '未配置站点或管理令牌' });
  }
  const url = `/api/v1/sites/${encodeURIComponent(state.siteId)}${path}${buildQuery(query)}`;
  let resp;
  try {
    resp = await fetch(url, {
      method: 'GET',
      headers: {
        Authorization: `Bearer ${state.token}`,
        Accept: 'application/json',
      },
    });
  } catch (err) {
    throw new ApiError({ status: 0, code: 'NETWORK', msg: `网络不可达：${err.message}`, path: url });
  }
  const text = await resp.text();
  let body = null;
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = null;
    }
  }
  if (!resp.ok) {
    throw new ApiError({
      status: resp.status,
      code: body && body.code,
      msg: (body && (body.msg || body.message)) || explain(resp.status, body && body.code, body && body.reason),
      reason: body && body.reason,
      issues: body && body.issues,
      path: url,
    });
  }
  if (body === null) {
    throw new ApiError({ status: resp.status, code: 'BAD_BODY', msg: '响应不是合法 JSON', path: url });
  }
  return body;
}

// 现有只读端点封装（控制台令牌：RCS_API_CONSOLE_TOKENS）。
export const api = {
  opsStatus: () => request('/ops/status'),
  outboxBacklog: () => request('/ops/outbox-backlog'),
  diagnostics: (query) => request('/ops/diagnostics', { query }),
  audit: (query) => request('/ops/audit', { query }),
  releases: (query) => request('/releases', { query }),
  release: (activationId) => request(`/releases/${encodeURIComponent(activationId)}`),
  policyConfig: (query) => request('/policy-config', { query }),
};

// 22 契约路由（后端实现中）：这里只声明路径与动作码，页面调用前会先判断是否已上线。
// 上线后把对应方法改为 request(...) 即可，页面交互与字段无需改动。
export const consoleApiPaths = {
  callbackEvents: () => '/callback-events',
  callbackEvent: (eventId) => `/callback-events/${encodeURIComponent(eventId)}`,
  callbackResendPreview: (eventId) => `/callback-events/${encodeURIComponent(eventId)}/resend-preview`,
  callbackResend: (eventId) => `/callback-events/${encodeURIComponent(eventId)}/resend`,
  evidenceHandovers: () => '/evidence/handovers',
  evidenceCommands: () => '/evidence/commands',
  evidenceExports: () => '/evidence-exports',
  dispatchReevaluations: () => '/dispatch-reevaluations',
  dispatchReevaluation: (id) => `/dispatch-reevaluations/${encodeURIComponent(id)}`,
};
