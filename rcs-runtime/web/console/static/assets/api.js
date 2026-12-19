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

// explain 把 HTTP 状态映射为面向运维的中文说明（对齐 08 契约错误语义）。
function explain(status, code) {
  switch (status) {
    case 401:
      return 'UNAUTHORIZED：管理令牌缺失或未登记（RCS_API_ADMIN_TOKENS）';
    case 403:
      return 'SITE_ACCESS_DENIED：令牌站点与路径站点不符，或当前凭据无权访问该站点';
    case 404:
      return 'NOT_FOUND：接口或对象不存在';
    case 409:
      return 'CONFLICT：版本/激活冲突（如 EXPECTED_ACTIVE_MISMATCH）';
    case 422:
      return 'UNPROCESSABLE：契约校验未通过';
    case 429:
      return 'RESOURCE_EXHAUSTED：请求过于频繁，请稍后重试';
    case 501:
      return 'UNIMPLEMENTED：服务端未实现该方法（版本不一致）';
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
      msg: (body && (body.msg || body.message)) || explain(resp.status, body && body.code),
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

// 现有只读端点封装。
export const api = {
  opsStatus: () => request('/ops/status'),
  outboxBacklog: () => request('/ops/outbox-backlog'),
  diagnostics: (query) => request('/ops/diagnostics', { query }),
  audit: (query) => request('/ops/audit', { query }),
  releases: (query) => request('/releases', { query }),
  release: (activationId) => request(`/releases/${encodeURIComponent(activationId)}`),
  policyConfig: (query) => request('/policy-config', { query }),
};
