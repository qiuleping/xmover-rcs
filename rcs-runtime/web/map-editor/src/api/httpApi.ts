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
import {
  diffFromWire,
  documentToWire,
  draftDocumentFromWire,
  importFormatToWire,
  importPreviewFromWire,
  parseExportNdjson,
  releaseHistoryFromWire,
  releaseViewFromWire,
  routeRequestToWire,
  routeResultFromWire,
  validationReportFromWire
} from './wire'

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

  async getDocument(draftId: string, documentId: string, revision: number): Promise<DraftDocument> {
    const raw = await this.http.request<unknown>(
      'GET',
      `/map-drafts/${encodeURIComponent(draftId)}/documents/${encodeURIComponent(documentId)}`,
      { query: { revision } }
    )
    return draftDocumentFromWire(raw)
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
        {
          body: {
            operationId,
            expectedDraftRevision,
            writerSchemaVersion: 'v2',
            document: documentToWire(document)
          }
        }
      )
    )
  }

  applyChanges(draftId: string, req: ApplyDraftChangesRequest): Promise<DraftView> {
    return retryOnTimeout(() =>
      this.http.request<DraftView>('PATCH', `/map-drafts/${encodeURIComponent(draftId)}/documents`, {
        body: {
          operationId: req.operationId,
          expectedDraftRevision: req.expectedDraftRevision,
          writerSchemaVersion: 'v2',
          changes: req.changes.map((change) => ({
            documentId: change.documentId,
            ...(change.putDocument
              ? {
                  putDocument: {
                    documentId: change.putDocument.documentId,
                    ...(change.putDocument.mapDocument
                      ? { mapDocument: documentToWire(change.putDocument.mapDocument) }
                      : {})
                  }
                }
              : {}),
            ...(change.remove ? { remove: {} } : {})
          }))
        }
      })
    )
  }

  async validate(draftId: string, draftRevision: number): Promise<ValidationReport> {
    const raw = await this.http.request<unknown>(
      'POST',
      `/map-drafts/${encodeURIComponent(draftId)}/validate`,
      // 422 携带未通过的完整报告，前端按报告展示而不是抛错。
      { body: { draftRevision }, allowStatuses: [422] }
    )
    return validationReportFromWire(raw)
  }

  async previewRoute(draftId: string, req: RoutePreviewRequest): Promise<RoutePreviewResult> {
    const raw = await this.http.request<unknown>(
      'POST',
      `/map-drafts/${encodeURIComponent(draftId)}/route-preview`,
      { body: routeRequestToWire(req) }
    )
    return routeResultFromWire(raw)
  }

  async previewImport(draftId: string, req: ImportPreviewRequest): Promise<ImportPreview> {
    // rcs-api 的导入预览接受 multipart 或原始字节；这里用 multipart 传源文件与元数据。
    const format = importFormatToWire(req.format, req.sourceText)
    const form = new FormData()
    form.append('format', format)
    form.append('draftRevision', String(req.draftRevision))
    form.append('sourceRef', req.fileName ?? '')
    form.append('file', new Blob([req.sourceText], { type: 'application/json' }), req.fileName ?? 'import.json')
    const raw = await this.http.request<unknown>(
      'POST',
      `/map-drafts/${encodeURIComponent(draftId)}/imports/preview`,
      { form }
    )
    return importPreviewFromWire(raw, req.format, format, req.sourceText)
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

  async exportDraft(draftId: string, draftRevision: number): Promise<ExportPackage> {
    // rcs-api 返回 application/x-ndjson（manifest 首帧 + base64 数据块）。
    const text = await this.http.request<string>(
      'GET',
      `/map-drafts/${encodeURIComponent(draftId)}/export`,
      { query: { draftRevision }, responseType: 'text' }
    )
    try {
      return parseExportNdjson(text)
    } catch (err) {
      throw new ApiError(err instanceof Error ? err.message : '导出流解析失败', {
        code: 'EXPORT_FORMAT_ERROR'
      })
    }
  }

  async getDiff(draftId: string, draftRevision: number, baseReleaseId: string): Promise<DraftDiff> {
    const raw = await this.http.request<unknown>(
      'GET',
      `/map-drafts/${encodeURIComponent(draftId)}/diff`,
      { query: { draftRevision, baseReleaseId } }
    )
    return diffFromWire(raw)
  }

  async listReleases(): Promise<ReleaseHistory> {
    const raw = await this.http.request<unknown>('GET', '/releases')
    return releaseHistoryFromWire(raw)
  }

  async requestRelease(req: RequestReleaseBody): Promise<ReleaseView> {
    const raw = await retryOnTimeout(() =>
      this.http.request<unknown>('POST', '/releases', { body: req })
    )
    return releaseViewFromWire(raw)
  }

  async getRelease(activationId: string, signal?: AbortSignal): Promise<ReleaseView> {
    const raw = await this.http.request<unknown>(
      'GET',
      `/releases/${encodeURIComponent(activationId)}`,
      { signal }
    )
    return releaseViewFromWire(raw)
  }
}
