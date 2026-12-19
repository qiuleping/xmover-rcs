// 全局轻量状态：站点/令牌/角色/主题 与最近一次成功读取的运行态摘要。
// 只用 sessionStorage 保存令牌与站点，关闭标签页即失效（不落 localStorage）。

import { roleById } from './roles.js';

const KEY = 'rcs-console-prefs';

function readPrefs() {
  try {
    return JSON.parse(sessionStorage.getItem(KEY) || '{}') || {};
  } catch {
    return {};
  }
}

const prefs = readPrefs();

export const state = {
  siteId: prefs.siteId || '',
  token: prefs.token || '',
  // 既有运维只读路由（/ops、/releases、/policy-config）只接受 RCS_API_ADMIN_TOKENS；
  // 控制台处置路由只接受 RCS_API_CONSOLE_TOKENS，两者分离。
  opsToken: prefs.opsToken || '',
  roleId: prefs.roleId || 'dispatcher',
  theme: prefs.theme || 'dark',
  // 最近一次读取的运行态摘要（顶栏与侧栏徽标用；失败时保留旧值并标注 stale）。
  health: null,
  outbox: null,
  deps: [],
  depsAt: '',
};

const listeners = new Set();

// subscribe 注册状态变更回调（外壳据此重绘顶栏与徽标）。
export function subscribe(fn) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

// emit 通知订阅者；局部刷新不整页重绘。
export function emit() {
  listeners.forEach((fn) => fn());
}

// savePrefs 持久化会话级偏好（令牌只在 sessionStorage）。
export function savePrefs(patch = {}) {
  Object.assign(state, patch);
  const out = { siteId: state.siteId, token: state.token, opsToken: state.opsToken, roleId: state.roleId, theme: state.theme };
  try {
    sessionStorage.setItem(KEY, JSON.stringify(out));
  } catch {
    // 隐私模式禁用存储时忽略：仅影响刷新后的记忆。
  }
  emit();
}

// role 返回当前角色对象。
export function role() {
  return roleById(state.roleId);
}

// hasCredentials 判断是否具备调用只读管理接口的最小条件。
export function hasCredentials() {
  return Boolean(state.siteId && state.token);
}

// setHealth 记录运行态摘要（/ops/status 与 /ops/outbox-backlog 的最近结果）。
export function setHealth({ health, outbox, deps }) {
  if (health !== undefined) state.health = health;
  if (outbox !== undefined) state.outbox = outbox;
  if (deps !== undefined) state.deps = deps;
  state.depsAt = new Date().toLocaleTimeString('zh-CN', { hour12: false });
  emit();
}

// applyTheme 把主题写到 <html data-theme>（CSS 变量切换）。
export function applyTheme(theme) {
  document.documentElement.setAttribute('data-theme', theme);
}
