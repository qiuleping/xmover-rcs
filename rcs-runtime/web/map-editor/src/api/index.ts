import type { MapApi } from './api'
import { HttpClient } from './client'
import { HttpMapApi } from './httpApi'
import { MockMapApi } from './mockApi'

export type ApiMode = 'http' | 'mock'

/**
 * 解析接口模式：只有显式 ?apiMode=mock 才启用本地模拟，其余一律走真实 rcs-api。
 * 不再读取 localStorage，避免历史演示选择把生产入口静默切到 mock。
 */
export function resolveApiMode(): ApiMode {
  return new URLSearchParams(window.location.search).get('apiMode') === 'mock' ? 'mock' : 'http'
}

/** 按模式创建接口实现：上层只依赖 MapApi，切换实现不影响组件。 */
export function createMapApi(mode: ApiMode, siteId: string, token: string): MapApi {
  if (mode === 'mock') {
    const readonly = new URLSearchParams(window.location.search).get('readonly') === '1'
    return new MockMapApi(readonly)
  }
  return new HttpMapApi(new HttpClient({ siteId, token }))
}
