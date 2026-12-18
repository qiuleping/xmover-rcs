import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { ApiError, HttpClient } from '../src/api/client'
import { resolveApiMode } from '../src/api'

interface FetchCall {
  url: string
  init: RequestInit
}

interface FetchReply {
  status: number
  body: string
  headers?: Record<string, string>
}

const originalFetch = globalThis.fetch
let calls: FetchCall[] = []
let reply: FetchReply = { status: 200, body: '{}' }

/** 提供 HttpClient 所需的 window 子集（Node 测试环境无浏览器）。 */
function installWindow(search = ''): void {
  ;(globalThis as unknown as { window: unknown }).window = {
    location: { origin: 'http://example.test', search },
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis)
  }
}

beforeEach(() => {
  calls = []
  installWindow()
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    calls.push({ url: String(input), init: init ?? {} })
    return new Response(reply.body, {
      status: reply.status,
      headers: { 'Content-Type': 'application/json', ...(reply.headers ?? {}) }
    })
  }) as typeof fetch
})

afterEach(() => {
  globalThis.fetch = originalFetch
})

function client(): HttpClient {
  return new HttpClient({ siteId: 'dev-site', token: 'dev-token', timeoutMs: 5000 })
}

describe('管理接口客户端', () => {
  it('使用 /api/v1/sites/{siteId} 基路径并携带 Bearer 与请求 ID', async () => {
    reply = { status: 200, body: '{"ok":true}' }
    await client().request('GET', '/map-drafts/d1', { query: { revision: 2 } })
    expect(calls[0].url).toBe('http://example.test/api/v1/sites/dev-site/map-drafts/d1?revision=2')
    const headers = calls[0].init.headers as Record<string, string>
    expect(headers.Authorization).toBe('Bearer dev-token')
    expect(headers['X-Request-Id']).toMatch(/^req-/)
  })

  it('400 映射为 invalid，提示请求非法', async () => {
    reply = {
      status: 400,
      body: '{"code":"InvalidArgument","msg":"INVALID_REQUEST: 缺少 operationId"}'
    }
    await expect(client().request('POST', '/map-drafts', { body: {} })).rejects.toMatchObject({
      status: 400,
      invalid: true,
      code: 'InvalidArgument'
    })
  })

  it('409 映射为 conflict 并读取 currentDraftRevision（若有）', async () => {
    reply = {
      status: 409,
      body: '{"code":"FailedPrecondition","msg":"REVISION_CONFLICT","currentDraftRevision":"7"}'
    }
    try {
      await client().request('PUT', '/map-drafts/d1/documents/F1-A', { body: {} })
      throw new Error('应当抛出冲突')
    } catch (err) {
      expect(err).toBeInstanceOf(ApiError)
      const conflict = err as ApiError
      expect(conflict.conflict).toBe(true)
      expect(conflict.currentDraftRevision).toBe(7)
    }
  })

  it('429 映射为 throttled 并读取 Retry-After', async () => {
    reply = {
      status: 429,
      body: '{"code":"ResourceExhausted","msg":"试算预算耗尽"}',
      headers: { 'Retry-After': '2' }
    }
    await expect(client().request('POST', '/route-preview')).rejects.toMatchObject({
      status: 429,
      throttled: true,
      retryAfterSeconds: 2
    })
  })

  it('区分业务 404 与未挂载路由 404', async () => {
    reply = { status: 404, body: '{"code":"NotFound","msg":"RELEASE_NOT_FOUND"}' }
    await expect(client().request('GET', '/releases/act-x')).rejects.toMatchObject({
      status: 404,
      unavailable: false
    })
    reply = { status: 404, body: '404 page not found' }
    await expect(client().request('GET', '/not-mounted')).rejects.toMatchObject({
      status: 404,
      unavailable: true
    })
  })

  it('501 映射为接口未就绪（unavailable）', async () => {
    reply = { status: 501, body: '{"code":"Unimplemented","msg":"method not implemented"}' }
    await expect(client().request('POST', '/map-drafts')).rejects.toMatchObject({
      status: 501,
      unavailable: true
    })
  })

  it('422 校验报告按 allowStatuses 直接返回而不是抛错', async () => {
    reply = {
      status: 422,
      body: '{"draftId":"d1","draftRevision":"2","issues":[{"code":"X","message":"bad"}]}'
    }
    const report = await client().request<{ issues: unknown[] }>(
      'POST',
      '/map-drafts/d1/validate',
      { allowStatuses: [422] }
    )
    expect(report.issues).toHaveLength(1)
  })

  it('导出请求按 text 返回 NDJSON 原文', async () => {
    reply = { status: 200, body: '{"manifest":{}}\n{"offset":0,"data":""}' }
    const text = await client().request<string>('GET', '/map-drafts/d1/export', {
      responseType: 'text'
    })
    expect(text).toContain('"manifest"')
  })
})

describe('接口模式解析', () => {
  it('默认走真实接口，仅显式 ?apiMode=mock 启用本地模拟', () => {
    installWindow('')
    expect(resolveApiMode()).toBe('http')
    installWindow('?apiMode=http')
    expect(resolveApiMode()).toBe('http')
    installWindow('?apiMode=mock')
    expect(resolveApiMode()).toBe('mock')
  })
})
