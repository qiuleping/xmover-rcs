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

/**
 * 地图编辑器接口层（集中封装）。
 *
 * 既有 RPC：CreateDraft／GetDraft／GetDraftDocument／UpdateDraftDocument／
 * ValidateDraft／RequestRelease／GetRelease。
 * D16 新增 7 个 RPC：ApplyDraftChanges、PreviewRoute、PreviewImport、ApplyImport、
 * ExportDraft、GetDraftDiff、ListReleases。后端未就绪时返回 ApiError.unavailable，
 * 上层只提示“接口未就绪”，不改变本地编辑数据。
 */
export interface MapApi {
  readonly mode: 'http' | 'mock'
  createDraft(operationId: string, baseReleaseId?: string): Promise<DraftView>
  getDraft(draftId: string): Promise<DraftView>
  getDocument(draftId: string, documentId: string, revision: number): Promise<DraftDocument>
  saveDocument(
    draftId: string,
    documentId: string,
    document: MapDocument,
    expectedDraftRevision: number,
    operationId: string
  ): Promise<DraftView>
  applyChanges(draftId: string, req: ApplyDraftChangesRequest): Promise<DraftView>
  validate(draftId: string, draftRevision: number): Promise<ValidationReport>
  previewRoute(draftId: string, req: RoutePreviewRequest): Promise<RoutePreviewResult>
  previewImport(draftId: string, req: ImportPreviewRequest): Promise<ImportPreview>
  applyImport(draftId: string, req: ApplyImportRequest): Promise<DraftView>
  exportDraft(draftId: string, draftRevision: number): Promise<ExportPackage>
  getDiff(draftId: string, draftRevision: number, baseReleaseId: string): Promise<DraftDiff>
  listReleases(): Promise<ReleaseHistory>
  requestRelease(req: RequestReleaseBody): Promise<ReleaseView>
  /** signal 用于取消发布状态轮询（取消后服务端激活仍继续，可手动刷新历史）。 */
  getRelease(activationId: string, signal?: AbortSignal): Promise<ReleaseView>
}
