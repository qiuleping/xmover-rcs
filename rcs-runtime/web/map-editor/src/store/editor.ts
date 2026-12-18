import { reactive } from 'vue'
import type {
  ApplyDraftChangesRequest,
  ConflictGroup,
  DocumentCompatibility,
  DraftDiff,
  ExternalStationBinding,
  ImportPreview,
  Issue,
  MapConnection,
  MapDocument,
  MapEdge,
  MapNode,
  MapRegion,
  MapScene,
  PreviewMode,
  ReleaseHistoryItem,
  ReleaseState,
  ReleaseView,
  RoutePreviewResult,
  Severity,
  ValidationReport
} from '../api/contracts'
import type { MapApi } from '../api/api'
import { ApiError, newOperationId, toRevision } from '../api/client'
import { createMapApi, resolveApiMode, type ApiMode } from '../api'
import {
  buildEdgeGeometry,
  cloneJson,
  edgeLengthM,
  emptyMapDocument,
  nextId,
  nodeIndex,
  normalizeDocument,
  stationFocusId,
  toPoint
} from '../model/doc'
import type { Vec2 } from '../model/geometry'
import {
  addNodeCommand,
  executeCommand,
  moveNodesCommand,
  newHistory,
  redoCommand,
  removeConnectionCommand,
  removeEdgesCommand,
  removeGroupCommand,
  removeNodesCommand,
  removeRegionCommand,
  removeSceneCommand,
  removeStationCommand,
  setStationPointCommand,
  undoCommand,
  updateNodeCommand,
  upsertConnectionCommand,
  upsertEdgeCommand,
  upsertGroupCommand,
  upsertRegionCommand,
  upsertSceneCommand,
  upsertStationCommand,
  type EditCommand,
  type HistoryState
} from '../model/commands'
import { downloadJson } from '../model/download'

export type Tool = 'select' | 'pan' | 'point' | 'line' | 'curve' | 'region'

export type FocusKind =
  | 'node'
  | 'edge'
  | 'region'
  | 'group'
  | 'station'
  | 'connection'
  | 'scene'

export interface FocusRef {
  kind: FocusKind
  id: string
}

export interface SelectionState {
  nodeIds: string[]
  edgeIds: string[]
  focus: FocusRef | null
}

export interface StatusState {
  text: string
  kind: 'info' | 'ok' | 'warn' | 'err'
}

export interface ConflictState {
  currentDraftRevision: number
  message: string
}

export interface RouteFormState {
  sceneId: string
  mode: PreviewMode
  fromMapId: string
  fromNodeId: string
  toMapId: string
  toNodeId: string
  vehicleTypeId: string
  headingRad: number
  useLoad: boolean
  massKg: number
  lengthM: number
  widthM: number
  heightM: number
}

interface ViewportState {
  scale: number
  offsetX: number
  offsetY: number
}

/** 全局编辑器状态：草稿、文档、选择、工具、校验、预览与发布（单例，无额外状态库依赖）。 */
export const state = reactive({
  siteId: window.localStorage.getItem('rcs.mapEditor.siteId') ?? '',
  token: '',
  apiMode: resolveApiMode() as ApiMode,

  draftId: window.localStorage.getItem('rcs.mapEditor.draftId') ?? '',
  draftRevision: 0,
  baseReleaseId: '',
  activeActivationId: '',
  documentIds: [] as string[],
  mapDocumentIds: {} as Record<string, string>,
  documents: {} as Record<string, MapDocument>,
  currentMapId: '',
  skippedDocuments: [] as string[],

  loading: false,
  saving: false,
  /** 账号级只读（403 READ_ONLY）：禁用全部写操作。 */
  readonly: false,
  /** 文档级只读（DraftDocument.compatibility=READ_ONLY）：仅禁用该文档回写。 */
  readonlyDocuments: {} as Record<string, boolean>,
  documentCompatibility: {} as Record<string, DocumentCompatibility>,
  dirtyDocs: [] as string[],
  status: { text: '就绪', kind: 'info' } as StatusState,
  history: {} as Record<string, HistoryState>,

  tool: 'select' as Tool,
  selection: { nodeIds: [], edgeIds: [], focus: null } as SelectionState,
  view: { scale: 40, offsetX: 0, offsetY: 0 } as ViewportState,
  layers: { grid: true, labels: true, regions: true, stations: true },
  snapEnabled: true,
  gridSize: 1,
  canvasWidth: 0,
  canvasHeight: 0,

  validation: null as ValidationReport | null,
  issues: [] as Issue[],
  issueSeverity: 'ALL' as 'ALL' | Severity,
  issueDocumentId: '',

  route: null as RoutePreviewResult | null,
  routeBusy: false,
  routeForm: {
    sceneId: '',
    mode: 'TOPOLOGY',
    fromMapId: '',
    fromNodeId: '',
    toMapId: '',
    toNodeId: '',
    vehicleTypeId: '',
    headingRad: 0,
    useLoad: false,
    massKg: 0,
    lengthM: 0,
    widthM: 0,
    heightM: 0
  } as RouteFormState,

  diff: null as DraftDiff | null,
  diffBusy: false,

  importPreview: null as ImportPreview | null,
  importBusy: false,
  importText: '',
  importFormat: 'auto',
  /** 候选过期或被服务端判定过期/修订变化时的原因，界面据此提示重新预览。 */
  importStaleReason: '',

  releases: [] as ReleaseHistoryItem[],
  releasesBusy: false,
  publishBusy: false,
  releaseState: '' as ReleaseState | '',
  releaseIssues: [] as Issue[],
  releasePolling: false,
  lastActivationId: '',

  conflict: null as ConflictState | null,
  missingRpcs: [] as string[]
})

let cachedApi: { key: string; api: MapApi } | null = null
let routeSeq = 0
let releaseSeq = 0
let releasePollController: AbortController | null = null

/** 当前地图文档（未加载返回 null）。 */
export function currentDocument(): MapDocument | null {
  return state.documents[state.currentMapId] ?? null
}

/** 当前地图对应的服务端文档 ID（本地新建图先按 mapId 处理）。 */
export function currentDocumentId(): string {
  return state.mapDocumentIds[state.currentMapId] ?? state.currentMapId
}

/** 当前文档是否被服务端标记 READ_ONLY（含未知字段或被高版本写入）。 */
export function currentDocumentReadOnly(): boolean {
  const documentId = currentDocumentId()
  return Boolean(documentId) && Boolean(state.readonlyDocuments[documentId])
}

/** 文档级只读信息（界面展示原因与重建入口）。 */
export function currentDocumentCompatibility(): DocumentCompatibility | '' {
  return state.documentCompatibility[currentDocumentId()] ?? ''
}

/** 当前文档的撤销/重做栈（按文档隔离，切图不丢历史）。 */
export function currentHistory(): HistoryState {
  const docId = state.currentMapId
  if (!state.history[docId]) state.history[docId] = newHistory()
  return state.history[docId]
}

/** 是否存在未提交改动。 */
export function isDirty(): boolean {
  return state.dirtyDocs.length > 0
}

/** 统一状态提示。 */
export function setStatus(text: string, kind: StatusState['kind'] = 'info'): void {
  state.status = { text, kind }
}

/** 记录未就绪的 RPC（后端尚未部署），界面据此展示“接口未就绪”。 */
function markUnavailable(rpc: string): void {
  if (!state.missingRpcs.includes(rpc)) state.missingRpcs.push(rpc)
}

/** 读取或创建接口实现；站点/令牌变化时重建客户端。 */
function api(): MapApi {
  if (state.apiMode === 'http' && (!state.siteId || !state.token)) {
    throw new Error('请先填写站点 siteId 与管理令牌')
  }
  const key = `${state.apiMode}|${state.siteId}|${state.token}`
  if (!cachedApi || cachedApi.key !== key) {
    cachedApi = {
      key,
      api: createMapApi(state.apiMode, state.siteId || 'demo-site', state.token)
    }
  }
  return cachedApi.api
}

/** 切换接口模式（仅显式操作；刷新后默认回到真实接口，mock 用 ?apiMode=mock）。 */
export function setApiMode(mode: ApiMode): void {
  state.apiMode = mode
  cachedApi = null
}

/** 统一错误处理：只读、接口未就绪、超时与业务错误分流，避免吞掉可恢复信息。 */
function handleError(err: unknown, rpc: string): ApiError | null {
  if (err instanceof ApiError) {
    if (err.readonly) {
      state.readonly = true
      setStatus(`当前账号只读（${err.code}），编辑与发布已禁用`, 'warn')
      return err
    }
    if (err.unavailable) {
      markUnavailable(rpc)
      setStatus(`${rpc} 接口未就绪，已保留本地编辑（可稍后重试）`, 'warn')
      return err
    }
    if (err.code === 'TIMEOUT') {
      setStatus(`${rpc} 请求超时，请按同一操作 ID 重试或比较服务器版本`, 'err')
      return err
    }
    if (err.code === 'ABORTED') {
      setStatus(`${rpc} 请求已取消`, 'info')
      return err
    }
    if (err.throttled) {
      setStatus(
        `${rpc} 触发服务端限流（429），请在 ${err.retryAfterSeconds ?? 1} 秒后按同一操作重试`,
        'warn'
      )
      return err
    }
    if (err.invalid) {
      setStatus(`${rpc} 请求被拒绝（400）：${err.message}`, 'err')
      return err
    }
    setStatus(`${rpc} 失败：${err.message}`, 'err')
    return err
  }
  setStatus(`${rpc} 失败：${err instanceof Error ? err.message : String(err)}`, 'err')
  return null
}

/** 只读或未载入草稿时阻止编辑，避免本地改动与服务端语义不一致。 */
function guardEdit(): boolean {
  if (state.readonly) {
    setStatus('当前为只读模式（READ_ONLY），无法修改地图', 'warn')
    return false
  }
  if (currentDocumentReadOnly()) {
    setStatus('当前文档为只读（含未知字段或被高版本写入），请使用“在新区块重建”后再编辑', 'warn')
    return false
  }
  if (!state.draftId) {
    setStatus('请先新建或加载草稿', 'warn')
    return false
  }
  return true
}

/** 记录文档级只读标记（GET 响应或 409 DOCUMENT_READ_ONLY 都会触发）。 */
function markDocumentReadOnly(documentId: string, reason?: string): void {
  if (!documentId) return
  state.readonlyDocuments[documentId] = true
  state.documentCompatibility[documentId] = 'COMPATIBILITY_READ_ONLY'
  if (reason) setStatus(reason, 'warn')
}

/**
 * 409 后回读草稿头获取最新修订（rcs-api 的 409 信封不带 currentDraftRevision）。
 * 只更新草稿元数据，不覆盖本地未保存编辑；失败时退回旧修订。
 */
async function refreshLatestRevision(fallback?: number): Promise<number> {
  if (fallback !== undefined) {
    state.draftRevision = fallback
    return fallback
  }
  try {
    const view = await api().getDraft(state.draftId)
    state.draftRevision = toRevision(view.draftRevision)
    if (view.documentIds) state.documentIds = [...view.documentIds]
    if (view.baseReleaseId) state.baseReleaseId = view.baseReleaseId
    return state.draftRevision
  } catch {
    return state.draftRevision
  }
}

function markDirty(docId: string): void {
  if (!state.dirtyDocs.includes(docId)) state.dirtyDocs.push(docId)
}

/** 修订变化后清理依赖修订的结论（校验、路线、差异），避免展示过期结果。 */
function invalidateDerived(): void {
  state.validation = null
  state.issues = []
  state.route = null
  state.diff = null
}

function applyView(view: {
  draftRevision: number | string
  documentIds?: string[]
  baseReleaseId?: string
}): void {
  state.draftRevision = toRevision(view.draftRevision)
  if (view.documentIds) state.documentIds = [...view.documentIds]
  if (view.baseReleaseId !== undefined) state.baseReleaseId = view.baseReleaseId
  invalidateDerived()
}

/** 新建草稿：可从发布版本创建（初始文档为发布快照），随后加载全部地图文档。 */
export async function createDraft(baseReleaseId = ''): Promise<void> {
  state.loading = true
  try {
    const view = await api().createDraft(newOperationId('draft'), baseReleaseId || undefined)
    state.draftId = view.draftId
    window.localStorage.setItem('rcs.mapEditor.draftId', view.draftId)
    state.readonly = false
    state.readonlyDocuments = {}
    state.documentCompatibility = {}
    state.dirtyDocs = []
    state.history = {}
    state.documents = {}
    state.mapDocumentIds = {}
    state.documentIds = []
    state.currentMapId = ''
    state.skippedDocuments = []
    state.activeActivationId = ''
    state.conflict = null
    applyView(view)
    await loadAllDocuments()
    await loadReleases()
    setStatus(`已创建草稿 ${view.draftId}（修订 ${state.draftRevision}）`, 'ok')
  } catch (err) {
    handleError(err, 'CreateDraft')
  } finally {
    state.loading = false
  }
}

/** 加载草稿并读取文档；非地图文档（外设/流程/策略）跳过并记录。 */
export async function loadDraft(draftId = state.draftId): Promise<void> {
  if (!draftId) {
    setStatus('请填写或新建草稿 ID', 'warn')
    return
  }
  state.loading = true
  try {
    const view = await api().getDraft(draftId)
    state.draftId = view.draftId
    window.localStorage.setItem('rcs.mapEditor.draftId', view.draftId)
    state.readonly = false
    state.readonlyDocuments = {}
    state.documentCompatibility = {}
    state.dirtyDocs = []
    state.history = {}
    state.documents = {}
    state.mapDocumentIds = {}
    state.currentMapId = ''
    state.skippedDocuments = []
    state.activeActivationId = ''
    state.conflict = null
    applyView(view)
    await loadAllDocuments()
    await loadReleases()
    setStatus(`已加载草稿 ${view.draftId}，修订 ${state.draftRevision}`, 'ok')
  } catch (err) {
    handleError(err, 'GetDraft')
  } finally {
    state.loading = false
  }
}

/** 按清单加载全部地图文档（按修订读取，保证切图看到同一版本）。 */
export async function loadAllDocuments(): Promise<void> {
  const ids = [...state.documentIds]
  for (const documentId of ids) {
    try {
      const doc = await api().getDocument(state.draftId, documentId, state.draftRevision)
      const compatibility = doc.compatibility ?? 'COMPATIBILITY_CURRENT'
      state.documentCompatibility[documentId] = compatibility
      if (compatibility === 'COMPATIBILITY_READ_ONLY') {
        state.readonlyDocuments[documentId] = true
      }
      if (doc.mapDocument) {
        state.documents[doc.mapDocument.mapId] = normalizeDocument(doc.mapDocument)
        state.mapDocumentIds[doc.mapDocument.mapId] = documentId
      } else if (!state.skippedDocuments.includes(documentId)) {
        state.skippedDocuments.push(documentId)
      }
    } catch (err) {
      if (err instanceof ApiError && err.unavailable) markUnavailable('GetDraftDocument')
      else if (!(err instanceof ApiError && err.status === 404)) {
        handleError(err, `GetDraftDocument(${documentId})`)
      }
    }
  }
  if (!state.currentMapId || !state.documents[state.currentMapId]) {
    state.currentMapId = Object.keys(state.documents)[0] ?? ''
  }
  syncRouteFormToDocument()
}

/** 切换当前地图。 */
export function setCurrentMap(mapId: string): void {
  if (!state.documents[mapId]) {
    setStatus(`地图 ${mapId} 未加载`, 'warn')
    return
  }
  if (isDirty() && state.currentMapId && state.currentMapId !== mapId) {
    setStatus('未提交改动已保留，完成发布前请先保存', 'warn')
  }
  state.currentMapId = mapId
  clearSelection()
  state.route = null
  syncRouteFormToDocument()
}

/** 为尚未有文档的草稿本地新建一张地图（保存时走 PUT 文档接口）。 */
export function ensureLocalMap(): void {
  if (!guardEdit()) return
  const doc = emptyMapDocument(nextId('MAP-', Object.keys(state.documents)))
  state.documents[doc.mapId] = doc
  state.documentIds = [...state.documentIds, doc.mapId]
  state.mapDocumentIds[doc.mapId] = doc.mapId
  state.currentMapId = doc.mapId
  markDirty(doc.mapId)
  setStatus(`已新建本地地图 ${doc.mapId}，保存后写入草稿`, 'info')
}

/** 当前选择是否包含可删除对象。 */
export function hasDeletableSelection(): boolean {
  return state.selection.nodeIds.length > 0 || state.selection.edgeIds.length > 0 || Boolean(state.selection.focus)
}

/** 清空选择。 */
export function clearSelection(): void {
  state.selection.nodeIds = []
  state.selection.edgeIds = []
  state.selection.focus = null
}

/** 选中节点；additive 支持 Shift 多选。 */
export function selectNode(nodeId: string, additive = false): void {
  const selection = state.selection
  if (additive) {
    selection.nodeIds = selection.nodeIds.includes(nodeId)
      ? selection.nodeIds.filter((id) => id !== nodeId)
      : [...selection.nodeIds, nodeId]
  } else {
    selection.nodeIds = [nodeId]
    selection.edgeIds = []
  }
  selection.focus = { kind: 'node', id: nodeId }
}

/** 选中边；additive 支持 Shift 多选。 */
export function selectEdge(edgeId: string, additive = false): void {
  const selection = state.selection
  if (additive) {
    selection.edgeIds = selection.edgeIds.includes(edgeId)
      ? selection.edgeIds.filter((id) => id !== edgeId)
      : [...selection.edgeIds, edgeId]
  } else {
    selection.edgeIds = [edgeId]
    selection.nodeIds = []
  }
  selection.focus = { kind: 'edge', id: edgeId }
}

/** 定位任意对象（属性面板、校验问题、地图树共用）。 */
export function focusObject(kind: FocusKind, id: string, documentId?: string): void {
  if (documentId && state.documents[documentId] && documentId !== state.currentMapId) {
    state.currentMapId = documentId
  }
  state.selection.nodeIds = kind === 'node' ? [id] : []
  state.selection.edgeIds = kind === 'edge' ? [id] : []
  state.selection.focus = { kind, id }
}

/** 框选：批量选择框内节点与边。 */
export function selectInRect(nodeIds: string[], edgeIds: string[], additive = false): void {
  if (additive) {
    const nodes = new Set([...state.selection.nodeIds, ...nodeIds])
    const edges = new Set([...state.selection.edgeIds, ...edgeIds])
    state.selection.nodeIds = [...nodes]
    state.selection.edgeIds = [...edges]
  } else {
    state.selection.nodeIds = nodeIds
    state.selection.edgeIds = edgeIds
  }
  state.selection.focus = nodeIds.length > 0 ? { kind: 'node', id: nodeIds[0] } : state.selection.focus
}

/** 执行命令（所有属性与画布编辑的唯一入口，保证可撤销）。 */
function applyCommand(command: EditCommand, doc: MapDocument): void {
  executeCommand(doc, currentHistory(), command)
  markDirty(doc.mapId)
  invalidateDerived()
  state.conflict = null
  setStatus(`${command.label}（未保存）`, 'info')
}

/** 世界坐标新增节点（点工具与连线工具共用），返回新节点 ID。 */
export function createNodeAt(x: number, y: number, extra: Partial<MapNode> = {}): string | null {
  if (!guardEdit()) return null
  const doc = currentDocument()
  if (!doc) return null
  const nodeId = nextId('N', doc.nodes.map((n) => n.nodeId))
  const node: MapNode = {
    nodeId,
    pose: { xM: Number(x.toFixed(3)), yM: Number(y.toFixed(3)), headingRad: 0, frameId: doc.frameId },
    waitingCapacity: 1,
    allowedActions: [],
    purpose: 'TRANSIT',
    turnConstraint: 'FREE',
    ...extra
  }
  applyCommand(addNodeCommand(node), doc)
  selectNode(nodeId)
  return nodeId
}

/**
 * 连接两个节点：直线或曲线。
 * 曲线用单一弯度点换算两个三次控制点，反向边由服务端按同一 segmentId 生成。
 */
export function connectNodes(fromNodeId: string, toNodeId: string, bulge?: Vec2 | null): string | null {
  if (!guardEdit()) return null
  const doc = currentDocument()
  if (!doc) return null
  if (fromNodeId === toNodeId) {
    setStatus('不能连接节点自身', 'warn')
    return null
  }
  if (doc.edges.some((e) => e.fromNodeId === fromNodeId && e.toNodeId === toNodeId)) {
    setStatus('同向边已存在', 'warn')
    return null
  }
  const nodes = nodeIndex(doc)
  const from = nodes.get(fromNodeId)
  const to = nodes.get(toNodeId)
  if (!from || !to) return null
  const edgeId = nextId('E', doc.edges.map((e) => e.edgeId))
  const segmentId = nextId('S', doc.edges.map((e) => e.segmentId ?? e.edgeId))
  const geometryPoints = buildEdgeGeometry(
    { x: from.pose.xM, y: from.pose.yM },
    { x: to.pose.xM, y: to.pose.yM },
    bulge ?? null
  )
  const edge: MapEdge = {
    edgeId,
    segmentId,
    fromNodeId,
    toNodeId,
    roadClass: 'BRANCH',
    lengthM: 0,
    nominalTravelMs: 0,
    allowedVehicleTypes: [],
    conflictGroupIds: [],
    geometryPoints,
    leftWidthM: 0.9,
    rightWidthM: 0.9,
    speedLimitMps: 1,
    travelDirection: 'FORWARD'
  }
  edge.lengthM = Number(edgeLengthM(edge, nodes).toFixed(3))
  applyCommand(upsertEdgeCommand(null, edge), doc)
  selectEdge(edgeId)
  return edgeId
}

/** 双击节点设为工位点（MAP-003）。 */
export function setStationPoint(nodeId: string): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const node = doc.nodes.find((n) => n.nodeId === nodeId)
  if (!node) return
  const stationPointId = node.stationPointId || `P-${nodeId}`
  applyCommand(setStationPointCommand(doc, node, stationPointId), doc)
  const binding = doc.externalStations.find((s) => s.stationPointId === stationPointId)
  focusObject('station', binding ? stationFocusId(doc.mapId, binding) : stationPointId, doc.mapId)
}

/** 拖动结束后批量移动选中节点（一次拖动一条命令）。 */
export function moveSelectedNodes(dx: number, dy: number): void {
  if (!guardEdit()) return
  if (dx === 0 && dy === 0) return
  const doc = currentDocument()
  const ids = state.selection.nodeIds
  if (!doc || ids.length === 0) return
  applyCommand(moveNodesCommand(doc, ids, dx, dy), doc)
}

/** 删除选中对象：节点级联删边，其余按焦点类型删除。 */
export function deleteSelection(): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const focus = state.selection.focus
  if (state.selection.nodeIds.length > 0) {
    applyCommand(removeNodesCommand(doc, state.selection.nodeIds), doc)
    clearSelection()
    return
  }
  if (state.selection.edgeIds.length > 0) {
    applyCommand(removeEdgesCommand(doc, state.selection.edgeIds), doc)
    clearSelection()
    return
  }
  if (!focus) return
  switch (focus.kind) {
    case 'group':
      applyCommand(removeGroupCommand(doc, focus.id), doc)
      break
    case 'region':
      applyCommand(removeRegionCommand(doc, focus.id), doc)
      break
    case 'connection':
      applyCommand(removeConnectionCommand(doc, focus.id), doc)
      break
    case 'scene':
      applyCommand(removeSceneCommand(doc, focus.id), doc)
      break
    case 'station': {
      const station = doc.externalStations.find((s) => stationFocusId(doc.mapId, s) === focus.id)
      if (station) applyCommand(removeStationCommand(doc, station), doc)
      break
    }
    case 'node':
      applyCommand(removeNodesCommand(doc, [focus.id]), doc)
      break
    case 'edge':
      applyCommand(removeEdgesCommand(doc, [focus.id]), doc)
      break
  }
  clearSelection()
}

/** 撤销当前文档最近一次编辑。 */
export function undo(): void {
  const doc = currentDocument()
  if (!doc || state.readonly) return
  const command = undoCommand(doc, currentHistory())
  if (!command) {
    setStatus('没有可撤销的操作', 'info')
    return
  }
  markDirty(doc.mapId)
  invalidateDerived()
  setStatus(`已撤销：${command.label}`, 'info')
}

/** 重做当前文档最近一次撤销。 */
export function redo(): void {
  const doc = currentDocument()
  if (!doc || state.readonly) return
  const command = redoCommand(doc, currentHistory())
  if (!command) {
    setStatus('没有可重做的操作', 'info')
    return
  }
  markDirty(doc.mapId)
  invalidateDerived()
  setStatus(`已重做：${command.label}`, 'info')
}

/** 保存当前文档（单文档 PUT，带期望修订与稳定 operationId）。 */
export async function saveCurrentDocument(): Promise<void> {
  const doc = currentDocument()
  if (!doc) return
  if (!guardEdit()) return
  const documentId = state.mapDocumentIds[doc.mapId] ?? doc.mapId
  state.saving = true
  try {
    const view = await api().saveDocument(
      state.draftId,
      documentId,
      doc,
      state.draftRevision,
      newOperationId('save')
    )
    state.mapDocumentIds[doc.mapId] = documentId
    applyView(view)
    state.dirtyDocs = state.dirtyDocs.filter((id) => id !== doc.mapId)
    setStatus(`已保存 ${doc.mapId}，草稿修订 ${state.draftRevision}`, 'ok')
  } catch (err) {
    if (err instanceof ApiError && err.status === 409 && /DOCUMENT_READ_ONLY/.test(err.code + err.message)) {
      markDocumentReadOnly(documentId, '文档含未知字段，服务端拒绝回写；可在新区块重建后继续编辑')
    } else if (err instanceof ApiError && err.status === 409) {
      // 409 信封未带修订时自动回读草稿头，确保冲突面板展示真实最新修订。
      const latest = await refreshLatestRevision(err.currentDraftRevision)
      state.conflict = { currentDraftRevision: latest, message: err.message }
      setStatus(`保存冲突：草稿已被他人更新（当前修订 ${latest}）`, 'err')
    } else {
      handleError(err, 'UpdateDraftDocument')
    }
  } finally {
    state.saving = false
  }
}

/** 批量保存全部脏文档（ApplyDraftChanges：跨图变更全成或全败）。 */
export async function saveAllDocuments(): Promise<void> {
  if (!guardEdit()) return
  if (state.dirtyDocs.length === 0) {
    setStatus('没有待保存的文档', 'info')
    return
  }
  const changes = state.dirtyDocs
    .map((mapId) => state.documents[mapId])
    .filter((doc): doc is MapDocument => Boolean(doc))
    .map((doc) => ({
      documentId: state.mapDocumentIds[doc.mapId] ?? doc.mapId,
      putDocument: { documentId: state.mapDocumentIds[doc.mapId] ?? doc.mapId, mapDocument: doc }
    }))
  const req: ApplyDraftChangesRequest = {
    expectedDraftRevision: state.draftRevision,
    operationId: newOperationId('apply'),
    changes
  }
  state.saving = true
  try {
    const view = await api().applyChanges(state.draftId, req)
    applyView(view)
    state.dirtyDocs = []
    setStatus(`批量保存 ${changes.length} 个文档，草稿修订 ${state.draftRevision}`, 'ok')
  } catch (err) {
    if (err instanceof ApiError && err.status === 409 && /DOCUMENT_READ_ONLY/.test(err.code + err.message)) {
      const match = /文档\s+([^\s：]+)/.exec(err.message)
      markDocumentReadOnly(match?.[1] ?? '', '批量变更包含只读文档，服务端拒绝写入')
    } else if (err instanceof ApiError && err.status === 409) {
      const latest = await refreshLatestRevision(err.currentDraftRevision)
      state.conflict = { currentDraftRevision: latest, message: err.message }
      setStatus(`批量保存冲突：服务端修订已更新至 ${latest}，请比较后重新提交`, 'err')
    } else {
      handleError(err, 'ApplyDraftChanges')
    }
  } finally {
    state.saving = false
  }
}

/** 冲突处理：放弃本地更改，按服务器修订重新载入。 */
export async function reloadAfterConflict(): Promise<void> {
  state.conflict = null
  state.dirtyDocs = []
  state.history = {}
  await loadDraft(state.draftId)
  setStatus('已载入服务器版本，本地未提交更改已丢弃', 'warn')
}

/** 冲突处理：以服务器当前修订为新基线重试保存（引用冲突会再次 409）。 */
export async function retrySaveOnServerRevision(): Promise<void> {
  if (!state.conflict) return
  state.draftRevision = state.conflict.currentDraftRevision
  state.conflict = null
  await saveAllDocuments()
}

/** 校验当前修订；422 报告同样展示（服务端为权威结论）。 */
export async function validateDraft(): Promise<void> {
  if (!state.draftId) {
    setStatus('请先加载草稿', 'warn')
    return
  }
  state.loading = true
  try {
    const report = await api().validate(state.draftId, state.draftRevision)
    state.validation = report
    state.issues = report.issues ?? []
    const errors = state.issues.filter((i) => i.severity === 'ERROR').length
    setStatus(
      report.passed
        ? `校验通过（修订 ${state.draftRevision}）`
        : `校验未通过：${errors} 个阻断问题，共 ${state.issues.length} 项`,
      report.passed ? 'ok' : 'err'
    )
  } catch (err) {
    handleError(err, 'ValidateDraft')
  } finally {
    state.loading = false
  }
}

/** 点击校验问题时定位到文档与对象。 */
export function focusIssue(issue: Issue): void {
  if (issue.documentId && state.documents[issue.documentId]) {
    state.currentMapId = issue.documentId
  }
  const objectId = issue.objectId || issue.subject || ''
  const doc = currentDocument()
  if (!doc || !objectId) return
  if (doc.nodes.some((n) => n.nodeId === objectId)) focusObject('node', objectId)
  else if (doc.edges.some((e) => e.edgeId === objectId)) focusObject('edge', objectId)
  else if ((doc.regions ?? []).some((r) => r.regionId === objectId)) focusObject('region', objectId)
  else if (doc.conflictGroups.some((g) => g.conflictGroupId === objectId)) focusObject('group', objectId)
  else if (doc.scenes?.some((s) => s.sceneId === objectId)) focusObject('scene', objectId)
  else if (doc.connections.some((c) => c.connectionId === objectId)) focusObject('connection', objectId)
  else {
    const station = doc.externalStations.find(
      (s) => s.externalStationCode === objectId || stationFocusId(doc.mapId, s) === objectId
    )
    if (station) focusObject('station', stationFocusId(doc.mapId, station))
  }
}

/** 新编辑后丢失的旁路结果（路线预览随修订失效，避免展示旧结论）。 */
export function syncRouteFormToDocument(): void {
  const doc = currentDocument()
  if (!doc) return
  const form = state.routeForm
  if (!form.fromMapId || !state.documents[form.fromMapId]) form.fromMapId = doc.mapId
  if (!form.toMapId || !state.documents[form.toMapId]) form.toMapId = doc.mapId
  if (!form.fromNodeId && doc.nodes[0]) form.fromNodeId = doc.nodes[0].nodeId
  if (!form.toNodeId && doc.nodes[1]) form.toNodeId = doc.nodes[1].nodeId
  if (!form.sceneId) {
    const scene = (doc.scenes ?? [])[0]
    if (scene) form.sceneId = scene.sceneId
  }
  if (!form.vehicleTypeId) {
    const scene = (doc.scenes ?? []).find((s) => s.sceneId === form.sceneId)
    form.vehicleTypeId = scene?.allowedVehicleTypes[0] ?? ''
  }
}

/** 路线预览：绑定当前修订；过期响应（切换修订后返回）直接丢弃（ME-15）。 */
export async function previewRoute(): Promise<void> {
  if (!state.draftId) {
    setStatus('请先加载草稿', 'warn')
    return
  }
  const form = state.routeForm
  if (!form.fromMapId || !form.fromNodeId || !form.toMapId || !form.toNodeId) {
    setStatus('请选择起止地图与节点', 'warn')
    return
  }
  const seq = ++routeSeq
  const revision = state.draftRevision
  state.routeBusy = true
  try {
    const result = await api().previewRoute(state.draftId, {
      draftRevision: revision,
      sceneId: form.sceneId || undefined,
      mode: form.mode,
      from: { mapId: form.fromMapId, nodeId: form.fromNodeId },
      to: { mapId: form.toMapId, nodeId: form.toNodeId },
      vehicleTypeId: form.vehicleTypeId || undefined,
      headingRad: Number.isFinite(form.headingRad) ? form.headingRad : undefined,
      load: form.useLoad
        ? {
            massKg: form.massKg,
            lengthM: form.lengthM,
            widthM: form.widthM,
            heightM: form.heightM
          }
        : undefined
    })
    if (seq !== routeSeq || revision !== state.draftRevision) {
      setStatus('已丢弃过期路线预览结果（修订已变化）', 'warn')
      return
    }
    state.route = result
    setStatus(
      result.reachable ? `路线可达：${result.segments.length} 段` : '路线不可达，请查看阻断原因',
      result.reachable ? 'ok' : 'err'
    )
  } catch (err) {
    if (seq !== routeSeq) return
    handleError(err, 'PreviewRoute')
  } finally {
    if (seq === routeSeq) state.routeBusy = false
  }
}

/** 导入预览：上传/粘贴源文件，返回候选文档、映射与待补项。 */
export async function previewImport(text: string, format = state.importFormat): Promise<void> {
  if (!state.draftId) {
    setStatus('请先加载草稿', 'warn')
    return
  }
  state.importBusy = true
  try {
    const preview = await api().previewImport(state.draftId, {
      draftRevision: state.draftRevision,
      format: format === 'auto' ? '' : format,
      sourceText: text
    })
    state.importPreview = preview
    state.importText = text
    state.importStaleReason = ''
    setStatus(`导入预览完成：${preview.summary}`, 'ok')
  } catch (err) {
    handleError(err, 'PreviewImport')
  } finally {
    state.importBusy = false
  }
}

/** 导入候选是否已过期（服务端 expiresAt 或本地修订变化）。 */
export function importCandidateStaleReason(): string {
  const preview = state.importPreview
  if (!preview) return ''
  if (preview.expiresAt) {
    const expires = Date.parse(preview.expiresAt)
    if (Number.isFinite(expires) && expires <= Date.now()) return '导入候选已过期，请重新预览'
  }
  const previewRevision = toRevision(preview.draftRevision)
  if (previewRevision !== state.draftRevision) {
    return `草稿修订已从 ${previewRevision} 变为 ${state.draftRevision}，请重新预览`
  }
  return state.importStaleReason
}

/** 手动清理导入候选（过期或不再需要时释放界面与内存）。 */
export function clearImportPreview(): void {
  state.importPreview = null
  state.importText = ''
  state.importStaleReason = ''
  setStatus('已清理导入候选', 'info')
}

/** 确认导入并写入草稿（复用批量事务语义）。 */
export async function applyImport(): Promise<void> {
  if (!guardEdit()) return
  const preview = state.importPreview
  if (!preview) return
  const stale = importCandidateStaleReason()
  if (stale) {
    state.importStaleReason = stale
    setStatus(stale, 'warn')
    return
  }
  state.importBusy = true
  try {
    const view = await api().applyImport(state.draftId, {
      importId: preview.importId,
      expectedDraftRevision: state.draftRevision,
      operationId: newOperationId('import')
    })
    applyView(view)
    state.importPreview = null
    state.dirtyDocs = []
    state.history = {}
    await loadAllDocuments()
    setStatus('导入已写入草稿，请复核校验报告', 'ok')
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) {
      const latest = await refreshLatestRevision(err.currentDraftRevision)
      state.conflict = { currentDraftRevision: latest, message: err.message }
      state.importStaleReason =
        /IMPORT_EXPIRED/.test(err.code + err.message)
          ? '导入候选已过期，请重新预览'
          : `草稿修订已变化（当前 ${latest}），请重新预览后再提交`
      setStatus(state.importStaleReason, 'err')
    } else {
      handleError(err, 'ApplyImport')
    }
  } finally {
    state.importBusy = false
  }
}

/** 导出草稿包（声明格式版本、修订与摘要），并触发下载。 */
export async function exportDraftPackage(): Promise<void> {
  if (!state.draftId) {
    setStatus('请先加载草稿', 'warn')
    return
  }
  state.loading = true
  try {
    const pkg = await api().exportDraft(state.draftId, state.draftRevision)
    downloadJson(`${state.draftId}-rev${state.draftRevision}.json`, pkg)
    setStatus(`已导出 ${pkg.documents.length} 个文档（${pkg.formatVersion}）`, 'ok')
  } catch (err) {
    handleError(err, 'ExportDraft')
  } finally {
    state.loading = false
  }
}

/** 本地导出当前地图（后端导出未就绪时的可用降级，不冒充服务端制品）。 */
export function exportCurrentMapLocal(): void {
  const doc = currentDocument()
  if (!doc) return
  downloadJson(`${doc.mapId}-edit.json`, doc)
  setStatus(`已本地导出 ${doc.mapId}`, 'ok')
}

/** 版本差异：按对象列出增删改与受影响物理资源。 */
export async function loadDiff(): Promise<void> {
  if (!state.draftId) {
    setStatus('请先加载草稿', 'warn')
    return
  }
  if (!state.baseReleaseId) {
    setStatus('草稿未基于发布版本，无法计算发布差异', 'warn')
    return
  }
  state.diffBusy = true
  try {
    state.diff = await api().getDiff(state.draftId, state.draftRevision, state.baseReleaseId)
    setStatus(`差异：${state.diff.objects.length} 个对象变更`, 'ok')
  } catch (err) {
    handleError(err, 'GetDraftDiff')
  } finally {
    state.diffBusy = false
  }
}

/** 读取发布历史（含当前激活版本）。 */
export async function loadReleases(): Promise<void> {
  if (!state.draftId) return
  state.releasesBusy = true
  try {
    const history = await api().listReleases()
    state.releases = history.releases ?? []
    // proto 的 ListReleasesReply 不带生效指针：回退为状态为 ACTIVE 的历史记录。
    const activeId =
      history.activeActivationId ??
      history.releases?.find((release) => release.state === 'ACTIVE')?.activationId
    if (activeId) state.activeActivationId = activeId
  } catch (err) {
    handleError(err, 'ListReleases')
  } finally {
    state.releasesBusy = false
  }
}

/** 发布当前草稿修订；显式携带预期激活 ID（首次激活为空字符串）。 */
export async function publishDraft(): Promise<void> {
  if (!guardEdit()) return
  state.publishBusy = true
  state.releaseState = ''
  state.releaseIssues = []
  try {
    const view = await api().requestRelease({
      operationId: newOperationId('release'),
      draftId: state.draftId,
      draftRevision: state.draftRevision,
      expectedActiveActivationId: state.activeActivationId
    })
    state.lastActivationId = view.activationId
    state.releaseState = view.state
    setStatus(`发布已受理 ${view.activationId}，等待激活结果`, 'info')
    await pollRelease(view.activationId)
  } catch (err) {
    handleError(err, 'RequestRelease')
  } finally {
    state.publishBusy = false
  }
}

/** 回退到历史 releaseId：与发布走同一检查，新建激活记录。 */
export async function rollbackToRelease(releaseId: string): Promise<void> {
  if (!guardEdit()) return
  state.publishBusy = true
  state.releaseState = ''
  state.releaseIssues = []
  try {
    const view = await api().requestRelease({
      operationId: newOperationId('rollback'),
      rollbackReleaseId: releaseId,
      expectedActiveActivationId: state.activeActivationId
    })
    state.lastActivationId = view.activationId
    setStatus(`回退已受理 ${view.activationId}（目标 ${releaseId}）`, 'info')
    await pollRelease(view.activationId)
  } catch (err) {
    handleError(err, 'RequestRelease')
  } finally {
    state.publishBusy = false
  }
}

/** 取消发布状态轮询：中止在途查询并丢弃后续结果（服务端激活不受影响）。 */
export function cancelReleasePolling(): void {
  if (!state.releasePolling) return
  releaseSeq++
  releasePollController?.abort()
  releasePollController = null
  state.releasePolling = false
  setStatus('已取消发布状态轮询；激活仍在服务端继续，可手动刷新发布历史', 'warn')
}

/** 把问题列表压缩为一行原因，供状态栏与发布面板展示。 */
function issueReason(issues: Issue[]): string {
  const blocking = issues.filter((item) => item.severity === 'ERROR')
  const list = blocking.length > 0 ? blocking : issues
  return list.map((item) => item.message).filter(Boolean).slice(0, 3).join('；')
}

/** 轮询激活状态直至终态；可取消，旧轮询（用户发起新操作）结果丢弃。 */
export async function pollRelease(activationId: string): Promise<void> {
  const seq = ++releaseSeq
  const controller = new AbortController()
  releasePollController = controller
  state.releasePolling = true
  const terminal = new Set<ReleaseState>(['ACTIVE', 'REJECTED', 'SUPERSEDED'])
  try {
    for (let i = 0; i < 30; i++) {
      if (seq !== releaseSeq) return
      let view: ReleaseView
      try {
        view = await api().getRelease(activationId, controller.signal)
      } catch (err) {
        if (err instanceof ApiError && err.code === 'ABORTED') return
        handleError(err, 'GetRelease')
        return
      }
      if (seq !== releaseSeq) return
      state.releaseState = view.state
      state.releaseIssues = view.issues ?? []
      if (view.state === 'ACTIVE') {
        state.activeActivationId = view.activationId
        state.releaseIssues = []
        setStatus(`发布生效：activationId=${view.activationId}`, 'ok')
        await loadReleases()
        return
      }
      if (terminal.has(view.state)) {
        const reason = issueReason(view.issues ?? [])
        setStatus(
          view.state === 'REJECTED'
            ? `发布被拒绝：${reason || '校验或兼容性不满足'}`
            : `发布状态 ${view.state}${reason ? `：${reason}` : ''}`,
          view.state === 'REJECTED' ? 'err' : 'warn'
        )
        await loadReleases()
        return
      }
      if (view.state === 'WAITING_DRAIN') {
        const reason = issueReason(view.issues ?? [])
        setStatus(
          `等待排空：仍有活跃任务占用旧版本，保留原授权${reason ? `（${reason}）` : ''}`,
          'warn'
        )
      } else {
        const reason = issueReason(view.issues ?? [])
        setStatus(`激活处理中：${view.state}${reason ? `（${reason}）` : ''}`, 'info')
      }
      await new Promise((resolve) => window.setTimeout(resolve, 700))
    }
    setStatus(`发布处理超时，请按 activationId ${activationId} 继续查询`, 'warn')
  } finally {
    if (seq === releaseSeq) {
      state.releasePolling = false
      releasePollController = null
    }
  }
}

/** 表单数值兜底：避免空串/NaN 直接提交到服务端。 */
function finiteNumber(value: unknown, fallback: number): number {
  const parsed = typeof value === 'number' ? value : Number(value)
  return Number.isFinite(parsed) ? parsed : fallback
}

/** 保存节点属性（表单一次确认一条命令，ID 不允许在此改名）。 */
export function saveNode(next: MapNode): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const before = doc.nodes.find((n) => n.nodeId === next.nodeId)
  if (!before) return
  const after = cloneJson(next)
  after.waitingCapacity = Math.max(0, Math.round(finiteNumber(after.waitingCapacity, 1)))
  if (after.allowedHeadingRad !== undefined && after.allowedHeadingRad !== null) {
    after.allowedHeadingRad = Number.isFinite(after.allowedHeadingRad) ? after.allowedHeadingRad : null
  }
  applyCommand(updateNodeCommand(before, after), doc)
}

/** 保存边属性：几何控制点、宽度、限速与方向；长度按几何重算供界面展示。 */
export function saveEdge(next: MapEdge): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const before = doc.edges.find((e) => e.edgeId === next.edgeId)
  if (!before) return
  const after = cloneJson(next)
  after.speedLimitMps = Math.max(0.1, finiteNumber(after.speedLimitMps, 1))
  after.leftWidthM = Math.max(0, finiteNumber(after.leftWidthM, 0.9))
  after.rightWidthM = Math.max(0, finiteNumber(after.rightWidthM, 0.9))
  if (after.maxLoadKg !== undefined && after.maxLoadKg !== null) {
    after.maxLoadKg = Number.isFinite(after.maxLoadKg) ? Math.max(0, after.maxLoadKg) : null
  }
  after.geometryPoints = (after.geometryPoints ?? []).filter(
    (point) => Number.isFinite(point.xM) && Number.isFinite(point.yM)
  )
  if (after.geometryPoints.length !== 2 && after.geometryPoints.length !== 4) {
    after.geometryPoints = before.geometryPoints
  }
  const nodes = nodeIndex(doc)
  after.lengthM = Number(edgeLengthM(after, nodes).toFixed(3))
  applyCommand(upsertEdgeCommand(before, after), doc)
}

/** 新增冲突组（默认绑定当前域，容量 1）。 */
export function addConflictGroup(): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const groupId = nextId('CG-', doc.conflictGroups.map((g) => g.conflictGroupId))
  const group: ConflictGroup = {
    conflictGroupId: groupId,
    physicalResourceId: `RES-${groupId}`,
    ownerDomainId: doc.domainId,
    capacity: 1
  }
  applyCommand(upsertGroupCommand(null, group), doc)
  focusObject('group', groupId)
}

/** 保存冲突组属性。 */
export function saveConflictGroup(next: ConflictGroup): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const before = doc.conflictGroups.find((g) => g.conflictGroupId === next.conflictGroupId)
  const after = cloneJson(next)
  after.capacity = Math.max(0, Math.round(finiteNumber(after.capacity, 1)))
  applyCommand(upsertGroupCommand(before ?? null, after), doc)
}

/** 新增外部工位映射（默认绑定当前图第一个节点，便于继续补齐）。 */
export function addStation(): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const code = nextId('P-', doc.externalStations.map((s) => s.externalStationCode))
  const station: ExternalStationBinding = {
    sourceId: 'WMS',
    externalStationCode: code,
    layer: 1,
    stationPointId: doc.nodes[0]?.nodeId ?? ''
  }
  applyCommand(upsertStationCommand(null, station), doc)
  focusObject('station', stationFocusId(doc.mapId, station))
}

/** 保存工位映射；键（sourceId/站码/层）变化时按旧对象定位并整体替换。 */
export function saveStation(before: ExternalStationBinding | null, next: ExternalStationBinding): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const after = cloneJson(next)
  after.layer = Math.max(1, Math.round(finiteNumber(after.layer, 1)))
  applyCommand(upsertStationCommand(before, after), doc)
  focusObject('station', stationFocusId(doc.mapId, after))
}

/** 新增区域；画布工具传入多边形，表单新增时给一个 2m 见方的默认区域。 */
export function addRegion(polygon?: Vec2[]): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const regionId = nextId('R-', (doc.regions ?? []).map((r) => r.regionId))
  const points: Vec2[] =
    polygon && polygon.length >= 3
      ? polygon
      : [
          { x: 0, y: 0 },
          { x: 2, y: 0 },
          { x: 2, y: 2 },
          { x: 0, y: 2 }
        ]
  const region: MapRegion = {
    regionId,
    regionType: 'STORAGE',
    polygon: points.map(toPoint)
  }
  applyCommand(upsertRegionCommand(null, region), doc)
  focusObject('region', regionId)
}

/** 保存区域属性（类型、限速、顶点）。 */
export function saveRegion(next: MapRegion): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const before = (doc.regions ?? []).find((r) => r.regionId === next.regionId) ?? null
  const after = cloneJson(next)
  after.polygon = after.polygon.filter((p) => Number.isFinite(p.xM) && Number.isFinite(p.yM))
  if (after.speedLimitMps !== undefined && !Number.isFinite(after.speedLimitMps)) after.speedLimitMps = undefined
  applyCommand(upsertRegionCommand(before, after), doc)
}

/** 新增跨图／跨层连接（默认放在当前图前两个节点之间，待属性面板补齐）。 */
export function addConnection(): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const connectionId = nextId('CONN-', doc.connections.map((c) => c.connectionId))
  const connection: MapConnection = {
    connectionId,
    fromMapId: doc.mapId,
    fromNodeId: doc.nodes[0]?.nodeId ?? '',
    toMapId: doc.mapId,
    toNodeId: doc.nodes[1]?.nodeId ?? doc.nodes[0]?.nodeId ?? '',
    fromDomainId: doc.domainId,
    toDomainId: doc.domainId,
    physicalResourceIds: [],
    allowedVehicleTypes: [],
    connectionType: 'FLAT'
  }
  applyCommand(upsertConnectionCommand(null, connection), doc)
  focusObject('connection', connectionId)
}

/** 保存跨图／跨层连接属性。 */
export function saveConnection(next: MapConnection): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const before = doc.connections.find((c) => c.connectionId === next.connectionId) ?? null
  applyCommand(upsertConnectionCommand(before, cloneJson(next)), doc)
}

/** 新增场景（默认引用当前图与第一个节点入口）。 */
export function addScene(): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const sceneId = nextId('SCENE-', (doc.scenes ?? []).map((s) => s.sceneId))
  const scene: MapScene = {
    sceneId,
    name: '新场景',
    allowedVehicleTypes: [],
    mapIds: [doc.mapId],
    entryPoints: doc.nodes[0] ? [{ mapId: doc.mapId, nodeId: doc.nodes[0].nodeId }] : []
  }
  applyCommand(upsertSceneCommand(null, scene), doc)
  focusObject('scene', sceneId)
}

/** 保存场景属性。 */
export function saveScene(next: MapScene): void {
  if (!guardEdit()) return
  const doc = currentDocument()
  if (!doc) return
  const before = (doc.scenes ?? []).find((s) => s.sceneId === next.sceneId) ?? null
  applyCommand(upsertSceneCommand(before, cloneJson(next)), doc)
}

/** 只读提示（403 READ_ONLY 后由界面展示）。 */
export function markReadonly(reason: string): void {
  state.readonly = true
  setStatus(reason, 'warn')
}

/**
 * READ_ONLY 文档的“新区块重建”入口：
 * 旧文档含未知字段或被高版本写入，服务端禁止回写；这里以当前可识别字段
 * 新建草稿并写入 v2 新文档，原只读文档不被修改、也不进入新草稿。
 */
export async function rebuildReadOnlyDocument(): Promise<void> {
  const doc = currentDocument()
  if (!doc) return
  if (!currentDocumentReadOnly()) {
    setStatus('当前文档不是只读，无需重建', 'info')
    return
  }
  const mapId = doc.mapId
  const snapshot = normalizeDocument(cloneJson(doc))
  const confirmed = window.confirm(
    `当前文档 ${mapId} 为 READ_ONLY（含未知字段），服务端禁止回写。\n` +
      '将新建一个草稿，仅用可识别字段重建该地图；原草稿与只读文档保持不变。\n是否继续？'
  )
  if (!confirmed) return
  state.loading = true
  try {
    const view = await api().createDraft(newOperationId('rebuild'))
    state.draftId = view.draftId
    window.localStorage.setItem('rcs.mapEditor.draftId', view.draftId)
    state.readonly = false
    state.readonlyDocuments = {}
    state.documentCompatibility = {}
    state.dirtyDocs = []
    state.history = {}
    state.documents = { [mapId]: snapshot }
    state.mapDocumentIds = { [mapId]: mapId }
    state.documentIds = [mapId]
    state.currentMapId = mapId
    state.skippedDocuments = []
    state.activeActivationId = ''
    state.conflict = null
    state.importPreview = null
    state.importStaleReason = ''
    state.draftRevision = toRevision(view.draftRevision)
    state.baseReleaseId = view.baseReleaseId ?? ''
    markDirty(mapId)
    await saveCurrentDocument()
    await loadReleases()
    setStatus(`已在新区块重建 ${mapId}（新草稿 ${view.draftId}，修订 ${state.draftRevision}）`, 'ok')
  } catch (err) {
    handleError(err, 'RebuildReadOnlyDocument')
  } finally {
    state.loading = false
  }
}

/** 仅用于测试与场景切换：清空编辑器内存状态（不清理本地站点/草稿记忆）。 */
export function resetEditorState(): void {
  state.documents = {}
  state.documentIds = []
  state.mapDocumentIds = {}
  state.currentMapId = ''
  state.draftRevision = 0
  state.dirtyDocs = []
  state.history = {}
  state.selection = { nodeIds: [], edgeIds: [], focus: null }
  state.validation = null
  state.issues = []
  state.route = null
  state.diff = null
  state.conflict = null
  state.missingRpcs = []
  state.releases = []
  state.activeActivationId = ''
  state.readonly = false
  state.readonlyDocuments = {}
  state.documentCompatibility = {}
  state.releaseState = ''
  state.releaseIssues = []
  state.releasePolling = false
  state.importPreview = null
  state.importText = ''
  state.importStaleReason = ''
}
