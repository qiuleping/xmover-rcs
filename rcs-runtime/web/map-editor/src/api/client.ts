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
  /** 400：请求参数或报文格式非法，不应原样重试。 */
  readonly invalid: boolean
  /** 409：修订/幂等/导入候选冲突，调用方需回读最新状态。 */
  readonly conflict: boolean
  /** 429：试算预算或并发耗尽，按 Retry-After 退避后重试同一业务键。 */
  readonly throttled: boolean
  readonly retryAfterSeconds?: number

  constructor(
    message: string,
    opts: {
      status?: number
      code?: string
      currentDraftRevision?: number
      issues?: Issue[]
      unavailable?: boolean
      readonly?: boolean
      invalid?: boolean
      conflict?: boolean
      throttled?: boolean
      retryAfterSeconds?: number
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
    this.invalid = opts.invalid ?? false
    this.conflict = opts.conflict ?? false
    this.throttled = opts.throttled ?? false
    this.retryAfterSeconds = opts.retryAfterSeconds
  }
}

/** rcs-api 错误信封的字段子集（08契约 §8）。 */
interface ErrorBody {
  code?: string
  msg?: string
  message?: string
  currentDraftRevision?: Int64
  issues?: Issue[]
}

/**
 * 把 HTTP 状态与错误信封映射为 ApiError（纯函数，便于单测覆盖 400/409/429/501）。
 * rcs-api 的 code 为 gRPC code 字符串（InvalidArgument/FailedPrecondition/...）。
 */
export function apiErrorFromResponse(
  status: number,
  data: unknown,
  retryAfterSeconds?: number
): ApiError {
  const body: ErrorBody = typeof data === 'object' && data !== null ? (data as ErrorBody) : {}
  const code = body.code || `HTTP_${status}`
  const msg = body.msg || body.message || (typeof data === 'string' ? data : '')
  // 404 需要区分：未挂载路由（无 code）视为接口未就绪；业务 NotFound（有 code）按普通错误展示。
  const unavailable =
    status === 405 ||
    status === 501 ||
    /UNIMPLEMENTED|NOT_IMPLEMENTED/.test(code) ||
    (status === 404 && !body.code)
  const readonly =
    status === 403 && /READ_ONLY|READONLY|read-only|只读/i.test(`${code} ${msg}`)
  return new ApiError(msg || `请求失败（HTTP ${status}）`, {
    status,
    code,
    currentDraftRevision:
      body.currentDraftRevision === undefined ? undefined : toRevision(body.currentDraftRevision),
    issues: body.issues,
    unavailable,
    readonly,
    invalid: status === 400,
    conflict: status === 409,
    throttled: status === 429,
    retryAfterSeconds
  })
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
  /** multipart 上传（导入预览）：由浏览器设置 boundary，不能手动加 Content-Type。 */
  form?: FormData
  query?: Record<string, string | number | undefined>
  /** 允许直接返回的 HTTP 状态（如校验 422 携带报告）。 */
  allowStatuses?: number[]
  timeoutMs?: number
  /** 外部取消信号（发布状态轮询可取消）。 */
  signal?: AbortSignal
  /** text 用于导出 NDJSON 等非 JSON 响应。 */
  responseType?: 'json' | 'text'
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
    const externalSignal = options.signal
    const onExternalAbort = (): void => controller.abort()
    if (externalSignal) {
      if (externalSignal.aborted) controller.abort()
      else externalSignal.addEventListener('abort', onExternalAbort, { once: true })
    }
    const timer = window.setTimeout(() => controller.abort(), options.timeoutMs ?? this.timeoutMs)
    let resp: Response
    try {
      resp = await fetch(url.toString(), {
        method,
        headers: {
          Authorization: `Bearer ${this.opts.token}`,
          ...(options.form ? {} : { 'Content-Type': 'application/json' }),
          'X-Request-Id': newOperationId('req')
        },
        body: options.form ?? (options.body === undefined ? undefined : JSON.stringify(options.body)),
        signal: controller.signal
      })
    } catch (err) {
      const aborted = err instanceof DOMException && err.name === 'AbortError'
      // 外部取消与超时区分开：取消不提示重试，避免轮询取消后误报。
      const cancelled = aborted && Boolean(externalSignal?.aborted)
      throw new ApiError(
        cancelled
          ? '请求已取消'
          : aborted
            ? '请求超时，请按同一操作 ID 重试'
            : '网络异常，无法连接管理服务',
        { code: cancelled ? 'ABORTED' : aborted ? 'TIMEOUT' : 'NETWORK' }
      )
    } finally {
      window.clearTimeout(timer)
      externalSignal?.removeEventListener('abort', onExternalAbort)
    }
    const text = await resp.text()
    if (resp.ok || (options.allowStatuses ?? []).includes(resp.status)) {
      if (options.responseType === 'text') return text as T
      if (!text) return undefined as T
      try {
        return JSON.parse(text) as T
      } catch {
        return text as T
      }
    }
    let data: unknown = text
    try {
      data = text ? JSON.parse(text) : undefined
    } catch {
      data = text
    }
    const retryAfter = Number.parseInt(resp.headers.get('Retry-After') ?? '', 10)
    throw apiErrorFromResponse(
      resp.status,
      data,
      Number.isFinite(retryAfter) && retryAfter > 0 ? retryAfter : undefined
    )
  }
}
