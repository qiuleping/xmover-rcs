import type { MapApi } from './api'
import { HttpClient } from './client'
import { HttpMapApi } from './httpApi'
import { MockMapApi } from './mockApi'

export type ApiMode = 'http' | 'mock'

/**
 * 解析接口模式：URL ?apiMode=mock 优先，其次本地记忆，默认 http。
 * 生产构建默认走真实 rcs-api；mock 仅用于后端 7 个 RPC 未就绪时的交互演示。
 */
export function resolveApiMode(): ApiMode {
  const params = new URLSearchParams(window.location.search)
  const fromQuery = params.get('apiMode')
  if (fromQuery === 'mock' || fromQuery === 'http') {
    window.localStorage.setItem('rcs.mapEditor.apiMode', fromQuery)
    return fromQuery
  }
  return window.localStorage.getItem('rcs.mapEditor.apiMode') === 'mock' ? 'mock' : 'http'
}

/** 按模式创建接口实现：上层只依赖 MapApi，切换实现不影响组件。 */
export function createMapApi(mode: ApiMode, siteId: string, token: string): MapApi {
  if (mode === 'mock') {
    const readonly = new URLSearchParams(window.location.search).get('readonly') === '1'
    return new MockMapApi(readonly)
  }
  return new HttpMapApi(new HttpClient({ siteId, token }))
}
