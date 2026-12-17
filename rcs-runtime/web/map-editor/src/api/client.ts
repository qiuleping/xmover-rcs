import type { Int64, Issue } from './contracts'

/**
 * 管理接口错误：统一承载 HTTP 状态、业务 code 与 D16 冲突/只读信息。
 * - currentDraftRevision：409 时服务端返回的当前修订（可能缺失，调用方需回读草稿）。
 * - unavailable：新 RPC 尚未部署（404/405/501 或 UNIMPLEMENTED），UI 提示“接口未就绪”。
 * - readonly：403 且属于只读限制（有读权限、无编辑/发布动作权限）。
 */
export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly currentDraftRevision?: number
  readonly issues?: Issue[]
  readonly unavailable: boolean
  readonly readonly: boolean

  constructor(
    message: string,
    opts: {
      status?: number
      code?: string
      currentDraftRevision?: number
      issues?: Issue[]
      unavailable?: boolean
      readonly?: boolean
    } = {}
  ) {
    super(message)
    this.name = 'ApiError'
    this.status = opts.status ?? 0
    this.code = opts.code ?? 'ERROR'
    this.currentDraftRevision = opts.currentDraftRevision
    this.issues = opts.issues
    this.unavailable = opts.unavailable ?? false
    this.readonly = opts.readonly ?? false
  }
}

/** protojson 的 uint64 以字符串返回，这里统一归一为 number 供界面比较与递增。 */
export function toRevision(value: Int64 | null | undefined): number {
  if (value === null || value === undefined) return 0
  const n = typeof value === 'number' ? value : Number.parseInt(value, 10)
  return Number.isFinite(n) ? n : 0
}

/** 生成稳定操作 ID：重试时沿用同一 ID 才能命中服务端幂等回执。 */
export function newOperationId(prefix: string): string {
  const rand =
    typeof crypto !== 'undefined' && 'randomUUID' in crypto
      ? crypto.randomUUID().replace(/-/g, '').slice(0, 16)
      : Math.random().toString(16).slice(2, 18)
  return `${prefix}-${Date.now().toString(36)}-${rand}`
}

/** 管理接口客户端配置：令牌只保存在内存与浏览器本地，不写入日志。 */
export interface HttpClientOptions {
  siteId: string
  token: string
  baseUrl?: string
  timeoutMs?: number
}

interface RequestOptions {
  body?: unknown
  query?: Record<string, string | number | undefined>
  /** 允许直接返回的 HTTP 状态（如校验 422 携带报告）。 */
  allowStatuses?: number[]
  timeoutMs?: number
}

interface ErrorBody {
  code?: string
  msg?: string
  message?: string
  currentDraftRevision?: Int64
  issues?: Issue[]
}

/**
 * 管理接口 HTTP 客户端：同源 /api/v1/sites/{siteId}，Bearer 令牌，统一错误映射。
 * 所有请求带 X-Request-Id，便于按请求 ID 审计（D17）。
 */
export class HttpClient {
  private readonly baseUrl: string
  private readonly timeoutMs: number

  constructor(private readonly opts: HttpClientOptions) {
    const prefix = (opts.baseUrl ?? '').replace(/\/+$/, '')
    this.baseUrl = `${prefix}/api/v1/sites/${encodeURIComponent(opts.siteId)}`
    this.timeoutMs = opts.timeoutMs ?? 20000
  }

  async request<T>(method: string, path: string, options: RequestOptions = {}): Promise<T> {
    const url = new URL(this.baseUrl + path, window.location.origin)
    for (const [key, value] of Object.entries(options.query ?? {})) {
      if (value !== undefined && value !== '') url.searchParams.set(key, String(value))
    }
    const controller = new AbortController()
    const timer = window.setTimeout(() => controller.abort(), options.timeoutMs ?? this.timeoutMs)
    let resp: Response
    try {
      resp = await fetch(url.toString(), {
        method,
        headers: {
          Authorization: `Bearer ${this.opts.token}`,
          'Content-Type': 'application/json',
          'X-Request-Id': newOperationId('req')
        },
        body: options.body === undefined ? undefined : JSON.stringify(options.body),
        signal: controller.signal
      })
    } catch (err) {
      window.clearTimeout(timer)
      const aborted = err instanceof DOMException && err.name === 'AbortError'
      throw new ApiError(aborted ? '请求超时，请按同一操作 ID 重试' : '网络异常，无法连接管理服务', {
        code: aborted ? 'TIMEOUT' : 'NETWORK'
      })
    } finally {
      window.clearTimeout(timer)
    }
    const text = await resp.text()
    let data: unknown = undefined
    if (text) {
      try {
        data = JSON.parse(text)
      } catch {
        data = text
      }
    }
    if (resp.ok || (options.allowStatuses ?? []).includes(resp.status)) {
      return data as T
    }
    throw this.toApiError(resp.status, data)
  }

  /** 把 rcs-api 的 {code,msg}（或异常信封）映射为带语义的 ApiError。 */
  private toApiError(status: number, data: unknown): ApiError {
    const body: ErrorBody = typeof data === 'object' && data !== null ? (data as ErrorBody) : {}
    const code = body.code || `HTTP_${status}`
    const msg = body.msg || body.message || (typeof data === 'string' ? data : '')
    const unavailable =
      status === 404 || status === 405 || status === 501 || /UNIMPLEMENTED|NOT_IMPLEMENTED/.test(code)
    const readonly =
      status === 403 &&
      /READ_ONLY|READONLY|read-only|只读/i.test(`${code} ${msg}`)
    return new ApiError(msg || `请求失败（HTTP ${status}）`, {
      status,
      code,
      currentDraftRevision:
        body.currentDraftRevision === undefined ? undefined : toRevision(body.currentDraftRevision),
      issues: body.issues,
      unavailable,
      readonly
    })
  }
}
