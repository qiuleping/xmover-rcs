import type {
  ApplyDraftChangesRequest,
  ApplyImportRequest,
  DraftDiff,
  DraftDocument,
  DraftView,
  ExportPackage,
  ImportPreview,
  ImportPreviewRequest,
  MapDocument,
  ReleaseHistory,
  ReleaseView,
  RequestReleaseBody,
  RoutePreviewRequest,
  RoutePreviewResult,
  ValidationReport
} from './contracts'
import { ApiError, HttpClient } from './client'
import type { MapApi } from './api'

/** 同一操作 ID 的重试：仅在传输超时/结果未知时重发，命中服务端幂等回执。 */
async function retryOnTimeout<T>(fn: () => Promise<T>): Promise<T> {
  try {
    return await fn()
  } catch (err) {
    if (err instanceof ApiError && (err.code === 'TIMEOUT' || err.code === 'UNKNOWN_RESULT')) {
      return await fn()
    }
    throw err
  }
}

/**
 * 通过 rcs-api 站点授权路由访问 rcs-map 的实现。
 * 路径与字段沿用《18 地图编辑器设计》§5 的 HTTP→RPC 映射。
 */
export class HttpMapApi implements MapApi {
  readonly mode = 'http' as const

  constructor(private readonly http: HttpClient) {}

  createDraft(operationId: string, baseReleaseId?: string): Promise<DraftView> {
    const body: Record<string, string> = { operationId }
    if (baseReleaseId) body.baseReleaseId = baseReleaseId
    return this.http.request<DraftView>('POST', '/map-drafts', { body })
  }

  getDraft(draftId: string): Promise<DraftView> {
    return this.http.request<DraftView>('GET', `/map-drafts/${encodeURIComponent(draftId)}`)
  }

  getDocument(draftId: string, documentId: string, revision: number): Promise<DraftDocument> {
    return this.http.request<DraftDocument>(
      'GET',
      `/map-drafts/${encodeURIComponent(draftId)}/documents/${encodeURIComponent(documentId)}`,
      { query: { revision } }
    )
  }

  saveDocument(
    draftId: string,
    documentId: string,
    document: MapDocument,
    expectedDraftRevision: number,
    operationId: string
  ): Promise<DraftView> {
    return retryOnTimeout(() =>
      this.http.request<DraftView>(
        'PUT',
        `/map-drafts/${encodeURIComponent(draftId)}/documents/${encodeURIComponent(documentId)}`,
        { body: { operationId, expectedDraftRevision, document } }
      )
    )
  }

  applyChanges(draftId: string, req: ApplyDraftChangesRequest): Promise<DraftView> {
    return retryOnTimeout(() =>
      this.http.request<DraftView>('PATCH', `/map-drafts/${encodeURIComponent(draftId)}/documents`, {
        body: req
      })
    )
  }

  validate(draftId: string, draftRevision: number): Promise<ValidationReport> {
    return this.http.request<ValidationReport>(
      'POST',
      `/map-drafts/${encodeURIComponent(draftId)}/validate`,
      // 422 携带未通过的完整报告，前端按报告展示而不是抛错。
      { body: { draftRevision }, allowStatuses: [422] }
    )
  }

  previewRoute(draftId: string, req: RoutePreviewRequest): Promise<RoutePreviewResult> {
    return this.http.request<RoutePreviewResult>(
      'POST',
      `/map-drafts/${encodeURIComponent(draftId)}/route-preview`,
      { body: req }
    )
  }

  previewImport(draftId: string, req: ImportPreviewRequest): Promise<ImportPreview> {
    return this.http.request<ImportPreview>(
      'POST',
      `/map-drafts/${encodeURIComponent(draftId)}/imports/preview`,
      { body: req }
    )
  }

  applyImport(draftId: string, req: ApplyImportRequest): Promise<DraftView> {
    return retryOnTimeout(() =>
      this.http.request<DraftView>(
        'POST',
        `/map-drafts/${encodeURIComponent(draftId)}/imports/${encodeURIComponent(req.importId)}/apply`,
        { body: req }
      )
    )
  }

  exportDraft(draftId: string, draftRevision: number): Promise<ExportPackage> {
    return this.http.request<ExportPackage>(
      'GET',
      `/map-drafts/${encodeURIComponent(draftId)}/export`,
      { query: { draftRevision } }
    )
  }

  getDiff(draftId: string, draftRevision: number, baseReleaseId: string): Promise<DraftDiff> {
    return this.http.request<DraftDiff>('GET', `/map-drafts/${encodeURIComponent(draftId)}/diff`, {
      query: { draftRevision, baseReleaseId }
    })
  }

  async listReleases(): Promise<ReleaseHistory> {
    const raw = await this.http.request<ReleaseHistory | ReleaseHistory['releases']>('GET', '/releases')
    // 契约返回对象；兼容直接返回数组的适配实现。
    if (Array.isArray(raw)) return { releases: raw }
    return { releases: raw.releases ?? [], activeActivationId: raw.activeActivationId }
  }

  requestRelease(req: RequestReleaseBody): Promise<ReleaseView> {
    return retryOnTimeout(() => this.http.request<ReleaseView>('POST', '/releases', { body: req }))
  }

  getRelease(activationId: string): Promise<ReleaseView> {
    return this.http.request<ReleaseView>('GET', `/releases/${encodeURIComponent(activationId)}`)
  }
}
