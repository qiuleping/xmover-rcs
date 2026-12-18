import type {
  ApplyDraftChangesRequest,
  ApplyImportRequest,
  DraftDiff,
  DraftDocument,
  DraftView,
  ExportDocument,
  ExportPackage,
  ImportCandidate,
  ImportMapping,
  ImportPreview,
  ImportPreviewRequest,
  Issue,
  MapDocument,
  MapEdge,
  MapNode,
  ReleaseHistory,
  ReleaseState,
  ReleaseView,
  RequestReleaseBody,
  RoutePreviewRequest,
  RoutePreviewResult,
  RouteSegment,
  ValidationReport
} from './contracts'
import { ApiError } from './client'
import type { MapApi } from './api'
import { cloneJson, normalizeDocument } from '../model/doc'
import { computeAffectedResources, computeDiffObjects, contentDigest } from '../model/diff'
import { validateDocuments } from '../model/validate'

interface MockDraft {
  draftId: string
  revision: number
  baseReleaseId: string
  docs: Map<string, MapDocument>
  baseDocs: Map<string, MapDocument>
}

interface MockRelease {
  activationId: string
  releaseId: string
  state: ReleaseState
  requestedAt: number
  requestedBy: string
  note: string
  issues: Issue[]
}

/** 演示地图：F1-A 含主干/支线/曲线/工位/区域/场景，F2-B 用于跨层连接验收。 */
function demoDocuments(): Map<string, MapDocument> {
  const f1 = normalizeDocument({
    mapId: 'F1-A',
    floorId: 'F1',
    areaId: 'A',
    domainId: 'DOM-F1',
    frameId: 'F1-LOCAL',
    nodes: [
      node('N1', 0, 0),
      node('N2', 6, 0),
      node('N3', 12, 0),
      node('N4', 18, 0),
      node('N5', 0, 5),
      node('N6', 6, 5, { purpose: 'STATION', stationPointId: 'P-01' }),
      node('N7', 12, 5),
      node('N8', 18, 5),
      node('N9', 0, 10),
      node('N10', 6, 10, { purpose: 'CHARGING', stationPointId: 'CH-01' }),
      node('N11', 12, 10, { purpose: 'WAIT', waitingCapacity: 2 }),
      node('N12', 18, 10, { purpose: 'DOCK' })
    ],
    edges: [
      edge('E1', 'S1', 'N1', 'N2', 'MAIN'),
      edge('E2', 'S2', 'N2', 'N3', 'MAIN'),
      edge('E3', 'S3', 'N3', 'N4', 'MAIN'),
      edge('E1R', 'S1', 'N2', 'N1', 'MAIN', 'BACKWARD'),
      edge('E4', 'S4', 'N5', 'N6', 'BRANCH'),
      edge('E5', 'S5', 'N6', 'N7', 'BRANCH'),
      edge('E6', 'S6', 'N9', 'N10', 'BRANCH'),
      edge('E7', 'S7', 'N10', 'N11', 'MAIN'),
      edge('E8', 'S8', 'N1', 'N5', 'MAIN'),
      edge('E9', 'S9', 'N5', 'N9', 'MAIN'),
      edge('E10', 'S10', 'N2', 'N6', 'BRANCH'),
      edge('E11', 'S11', 'N6', 'N10', 'BRANCH'),
      edge('E12', 'S12', 'N3', 'N7', 'MAIN', 'FORWARD', [
        { xM: 12, yM: 0 },
        { xM: 13.5, yM: 1.8 },
        { xM: 13.5, yM: 3.2 },
        { xM: 12, yM: 5 }
      ]),
      edge('E13', 'S13', 'N7', 'N11', 'MAIN'),
      edge('E14', 'S14', 'N4', 'N8', 'MAIN'),
      edge('E15', 'S15', 'N8', 'N12', 'MAIN'),
      edge('E16', 'S16', 'N11', 'N12', 'BRANCH')
    ],
    conflictGroups: [
      { conflictGroupId: 'CG-NARROW-01', physicalResourceId: 'NARROW-01', ownerDomainId: 'DOM-F1', capacity: 1 }
    ],
    connections: [],
    externalStations: [
      { sourceId: 'WMS', externalStationCode: 'P-01', layer: 2, stationPointId: 'P-01' },
      { sourceId: 'WMS', externalStationCode: 'CH-01', layer: 1, stationPointId: 'CH-01', externalResourceId: 'CHARGER-01' }
    ],
    regions: [
      {
        regionId: 'R-STORAGE-1',
        regionType: 'STORAGE',
        polygon: [
          { xM: 3, yM: 3 },
          { xM: 10, yM: 3 },
          { xM: 10, yM: 8 },
          { xM: 3, yM: 8 }
        ],
        note: '库区支线，要求尾叉倒车'
      },
      {
        regionId: 'R-SPEED-1',
        regionType: 'SPEED_LIMIT',
        speedLimitMps: 0.6,
        polygon: [
          { xM: 11, yM: 8 },
          { xM: 17, yM: 8 },
          { xM: 17, yM: 12 },
          { xM: 11, yM: 12 }
        ]
      }
    ],
    scenes: [
      {
        sceneId: 'INBOUND',
        name: '入库',
        allowedVehicleTypes: ['FRONT-FORK-A'],
        mapIds: ['F1-A', 'F2-B'],
        entryPoints: [{ mapId: 'F1-A', nodeId: 'N1' }]
      }
    ]
  })
  const f2 = normalizeDocument({
    mapId: 'F2-B',
    floorId: 'F2',
    areaId: 'B',
    domainId: 'DOM-F2',
    frameId: 'F2-LOCAL',
    nodes: [
      node('M1', 0, 0),
      node('M2', 6, 0, { purpose: 'WAIT', waitingCapacity: 1 }),
      node('M3', 6, 5, { purpose: 'STATION', stationPointId: 'CONVEYOR-1' }),
      node('M4', 0, 5)
    ],
    edges: [
      edge('ME1', 'MS1', 'M1', 'M2', 'MAIN'),
      edge('ME2', 'MS2', 'M2', 'M3', 'MAIN'),
      edge('ME3', 'MS3', 'M1', 'M4', 'BRANCH')
    ],
    conflictGroups: [],
    connections: [],
    externalStations: [
      { sourceId: 'WMS', externalStationCode: 'CONVEYOR-1', layer: 2, stationPointId: 'CONVEYOR-1' }
    ],
    regions: [],
    scenes: []
  })
  // 跨层连接登记在源图文档上：F1 的 N12 经电梯到 F2 的 M1。
  f1.connections.push({
    connectionId: 'C-LIFT-1',
    fromMapId: 'F1-A',
    fromNodeId: 'N12',
    toMapId: 'F2-B',
    toNodeId: 'M1',
    fromDomainId: 'DOM-F1',
    toDomainId: 'DOM-F2',
    physicalResourceIds: ['LIFT-01'],
    allowedVehicleTypes: ['FRONT-FORK-A'],
    connectionType: 'LIFT',
    fromWaitNodeId: 'N11',
    toWaitNodeId: 'M2',
    facilityId: 'LIFT-01',
    direction: 'UP'
  })
  return new Map([
    ['F1-A', f1],
    ['F2-B', f2]
  ])
}

function node(
  nodeId: string,
  x: number,
  y: number,
  extra: Partial<MapNode> = {}
): MapNode {
  return {
    nodeId,
    pose: { xM: x, yM: y, headingRad: 0, frameId: 'map-local' },
    waitingCapacity: 1,
    allowedActions: [],
    purpose: 'TRANSIT',
    turnConstraint: 'FREE',
    ...extra
  }
}

function edge(
  edgeId: string,
  segmentId: string,
  fromNodeId: string,
  toNodeId: string,
  roadClass: 'MAIN' | 'BRANCH',
  travelDirection: 'FORWARD' | 'BACKWARD' | 'BIDIRECTIONAL' = 'FORWARD',
  geometryPoints?: MapEdge['geometryPoints']
): MapEdge {
  return {
    edgeId,
    segmentId,
    fromNodeId,
    toNodeId,
    roadClass,
    travelDirection,
    lengthM: 0,
    nominalTravelMs: 0,
    allowedVehicleTypes: ['FRONT-FORK-A', 'SIDE-FORK-B'],
    conflictGroupIds: segmentId === 'S12' || segmentId === 'S13' ? ['CG-NARROW-01'] : [],
    leftWidthM: roadClass === 'MAIN' ? 1.2 : 0.9,
    rightWidthM: roadClass === 'MAIN' ? 1.2 : 0.9,
    speedLimitMps: roadClass === 'MAIN' ? 1.5 : 0.8,
    geometryPoints
  }
}

/**
 * 本地模拟接口（仅开发演示，构建默认仍走 http）。
 * 用途：后端 7 个 RPC 未就绪时验证交互、冲突与发布流程；数据保存在页面内存。
 */
export class MockMapApi implements MapApi {
  readonly mode = 'mock' as const
  private drafts = new Map<string, MockDraft>()
  private imports = new Map<string, { revision: number; documents: MapDocument[] }>()
  private releases: MockRelease[] = [
    {
      activationId: 'act-100',
      releaseId: 'rel-100',
      state: 'ACTIVE',
      requestedAt: Date.now() - 86400000,
      requestedBy: 'admin:demo',
      note: '演示基线版本',
      issues: []
    },
    {
      activationId: 'act-99',
      releaseId: 'rel-99',
      state: 'SUPERSEDED',
      requestedAt: Date.now() - 172800000,
      requestedBy: 'admin:demo',
      note: '上一版本',
      issues: []
    }
  ]
  private activeActivationId = 'act-100'

  constructor(private readonly readonlyMode = false) {}

  private assertWritable(): void {
    if (this.readonlyMode) {
      throw new ApiError('当前账号仅有 map.read 权限（READ_ONLY）', {
        status: 403,
        code: 'READ_ONLY',
        readonly: true
      })
    }
  }

  private draft(draftId: string): MockDraft {
    const draft = this.drafts.get(draftId)
    if (!draft) throw new ApiError(`草稿不存在：${draftId}`, { status: 404, code: 'NOT_FOUND' })
    return draft
  }

  private view(draft: MockDraft): DraftView {
    return {
      draftId: draft.draftId,
      draftRevision: draft.revision,
      baseReleaseId: draft.baseReleaseId,
      documentIds: [...draft.docs.keys()]
    }
  }

  private checkRevision(draft: MockDraft, expected: number): void {
    if (draft.revision !== expected) {
      throw new ApiError('草稿已被他人更新，请比较三方差异后重新提交', {
        status: 409,
        code: 'VERSION_CONFLICT',
        currentDraftRevision: draft.revision
      })
    }
  }

  async createDraft(_operationId: string, baseReleaseId?: string): Promise<DraftView> {
    this.assertWritable()
    const docs = demoDocuments()
    const baseline = new Map([...docs.entries()].map(([mapId, doc]) => [mapId, cloneJson(doc)]))
    const draft: MockDraft = {
      draftId: `draft-${Date.now().toString(36)}`,
      revision: 1,
      baseReleaseId: baseReleaseId || 'rel-100',
      docs,
      baseDocs: baseline
    }
    this.drafts.set(draft.draftId, draft)
    return this.view(draft)
  }

  async getDraft(draftId: string): Promise<DraftView> {
    return this.view(this.draft(draftId))
  }

  async getDocument(draftId: string, documentId: string, revision: number): Promise<DraftDocument> {
    const draft = this.draft(draftId)
    if (revision > draft.revision) {
      throw new ApiError('请求的草稿修订不存在', { status: 404, code: 'REVISION_NOT_FOUND' })
    }
    const mapDocument = draft.docs.get(documentId)
    if (!mapDocument) throw new ApiError(`文档不存在：${documentId}`, { status: 404, code: 'NOT_FOUND' })
    return { documentId, mapDocument: cloneJson(mapDocument) }
  }

  async saveDocument(
    draftId: string,
    documentId: string,
    document: MapDocument,
    expectedDraftRevision: number,
    _operationId: string
  ): Promise<DraftView> {
    this.assertWritable()
    const draft = this.draft(draftId)
    this.checkRevision(draft, expectedDraftRevision)
    draft.docs.set(documentId, normalizeDocument(cloneJson(document)))
    draft.revision += 1
    return this.view(draft)
  }

  async applyChanges(draftId: string, req: ApplyDraftChangesRequest): Promise<DraftView> {
    this.assertWritable()
    const draft = this.draft(draftId)
    this.checkRevision(draft, req.expectedDraftRevision)
    for (const change of req.changes) {
      if (change.remove) draft.docs.delete(change.documentId)
      else if (change.putDocument?.mapDocument) {
        draft.docs.set(change.documentId, normalizeDocument(cloneJson(change.putDocument.mapDocument)))
      }
    }
    draft.revision += 1
    return this.view(draft)
  }

  async validate(draftId: string, draftRevision: number): Promise<ValidationReport> {
    const draft = this.draft(draftId)
    const issues = validateDocuments([...draft.docs.values()])
    return {
      draftId,
      draftRevision,
      passed: !issues.some((i) => i.severity === 'ERROR'),
      issues
    }
  }

  /** 按有向边 + 跨图连接做 BFS；TRAVERSABLE 额外按车型/载荷过滤。 */
  async previewRoute(_draftId: string, req: RoutePreviewRequest): Promise<RoutePreviewResult> {
    const draft = this.draft(_draftId)
    const docs = [...draft.docs.values()]
    const nodes = new Map<string, MapNode>()
    for (const doc of docs) for (const n of doc.nodes) nodes.set(`${doc.mapId}/${n.nodeId}`, n)
    const start = `${req.from.mapId}/${req.from.nodeId}`
    const goal = `${req.to.mapId}/${req.to.nodeId}`
    if (!nodes.has(start) || !nodes.has(goal)) {
      throw new ApiError('起止节点不存在，请检查 mapId/nodeId', {
        status: 422,
        code: 'ROUTE_REFERENCE_INVALID',
        issues: [{ severity: 'ERROR', code: 'ROUTE_REFERENCE_INVALID', message: '起止节点不存在' }]
      })
    }
    interface Step {
      key: string
      segments: RouteSegment[]
      distance: number
      time: number
    }
    const queue: Step[] = [{ key: start, segments: [], distance: 0, time: 0 }]
    const visited = new Set<string>([start])
    let found: Step | null = null
    while (queue.length > 0) {
      const current = queue.shift() as Step
      if (current.key === goal) {
        found = current
        break
      }
      const [mapId, nodeId] = current.key.split('/')
      const doc = docs.find((d) => d.mapId === mapId)
      if (!doc) continue
      for (const edge of doc.edges) {
        if (edge.fromNodeId !== nodeId) continue
        if (!this.edgeAllows(edge, req)) continue
        const next = `${mapId}/${edge.toNodeId}`
        if (visited.has(next)) continue
        visited.add(next)
        const distance = edge.lengthM || this.edgeLength(doc, edge)
        const travelMs = Math.round((distance / Math.max(edge.speedLimitMps ?? 1, 0.1)) * 1000)
        queue.push({
          key: next,
          segments: [
            ...current.segments,
            {
              kind: 'EDGE',
              mapId,
              objectId: edge.edgeId,
              fromNodeId: edge.fromNodeId,
              toMapId: mapId,
              toNodeId: edge.toNodeId,
              estimatedTravelMs: travelMs,
              physicalResourceIds: doc.conflictGroups
                .filter((g) => edge.conflictGroupIds.includes(g.conflictGroupId))
                .map((g) => g.physicalResourceId)
            }
          ],
          distance: current.distance + distance,
          time: current.time + travelMs
        })
      }
      // 跨图连接按源节点出发。
      for (const conn of doc.connections) {
        if (conn.fromNodeId !== nodeId) continue
        if (req.mode === 'TRAVERSABLE' && req.vehicleTypeId && !conn.allowedVehicleTypes.includes(req.vehicleTypeId)) {
          continue
        }
        const next = `${conn.toMapId}/${conn.toNodeId}`
        if (visited.has(next)) continue
        visited.add(next)
        const travelMs = conn.connectionType === 'LIFT' ? 45000 : 8000
        queue.push({
          key: next,
          segments: [
            ...current.segments,
            {
              kind: 'CONNECTION',
              mapId: conn.fromMapId,
              objectId: conn.connectionId,
              fromMapId: conn.fromMapId,
              fromNodeId: conn.fromNodeId,
              toMapId: conn.toMapId,
              toNodeId: conn.toNodeId,
              estimatedTravelMs: travelMs,
              physicalResourceIds: conn.physicalResourceIds
            }
          ],
          distance: current.distance,
          time: current.time + travelMs
        })
      }
    }
    const issues: Issue[] = []
    if (req.mode === 'TRAVERSABLE' && !req.vehicleTypeId) {
      issues.push({
        severity: 'WARNING',
        code: 'PREVIEW_VEHICLE_MISSING',
        message: '未指定车型，通行预览仅按拓扑计算'
      })
    }
    return {
      draftRevision: req.draftRevision,
      reachable: Boolean(found),
      segments: found?.segments ?? [],
      distanceM: found ? Number(found.distance.toFixed(3)) : 0,
      estimatedTravelMs: found?.time ?? 0,
      issues: found
        ? issues
        : [
            ...issues,
            {
              severity: 'ERROR',
              code: 'ROUTE_UNREACHABLE',
              message: `在 ${req.mode} 模式下从 ${start} 不可达 ${goal}`,
              objectId: req.to.nodeId
            }
          ]
    }
  }

  private edgeAllows(edge: MapEdge, req: RoutePreviewRequest): boolean {
    if (req.mode !== 'TRAVERSABLE') return true
    if (req.vehicleTypeId && !edge.allowedVehicleTypes.includes(req.vehicleTypeId)) return false
    if (req.load && edge.maxLoadKg !== undefined && edge.maxLoadKg !== null && req.load.massKg > edge.maxLoadKg) {
      return false
    }
    return true
  }

  private edgeLength(doc: MapDocument, edge: MapEdge): number {
    const from = doc.nodes.find((n) => n.nodeId === edge.fromNodeId)
    const to = doc.nodes.find((n) => n.nodeId === edge.toNodeId)
    if (!from || !to) return 0
    return Math.hypot(to.pose.xM - from.pose.xM, to.pose.yM - from.pose.yM)
  }

  async previewImport(_draftId: string, req: ImportPreviewRequest): Promise<ImportPreview> {
    const draft = this.draft(_draftId)
    const parsed = this.parseImport(req.sourceText)
    const importId = `import-${Date.now().toString(36)}`
    this.imports.set(importId, { revision: draft.revision, documents: parsed.documents })
    return {
      importId,
      draftRevision: draft.revision,
      sourceFormat: req.format || parsed.format,
      summary: `解析 ${parsed.documents.length} 张地图、${parsed.documents.reduce((n, d) => n + d.nodes.length, 0)} 个节点`,
      candidates: parsed.candidates,
      issues: parsed.issues
    }
  }

  async applyImport(draftId: string, req: ApplyImportRequest): Promise<DraftView> {
    this.assertWritable()
    const draft = this.draft(draftId)
    this.checkRevision(draft, req.expectedDraftRevision)
    const pending = this.imports.get(req.importId)
    if (!pending || pending.revision !== draft.revision) {
      throw new ApiError('导入候选已过期，请重新预览', {
        status: 409,
        code: 'IMPORT_EXPIRED',
        currentDraftRevision: draft.revision
      })
    }
    for (const doc of pending.documents) draft.docs.set(doc.mapId, normalizeDocument(cloneJson(doc)))
    draft.revision += 1
    this.imports.delete(req.importId)
    return this.view(draft)
  }

  async exportDraft(draftId: string, draftRevision: number): Promise<ExportPackage> {
    const draft = this.draft(draftId)
    const documents: ExportDocument[] = []
    for (const [documentId, mapDocument] of draft.docs) {
      const text = JSON.stringify(mapDocument)
      documents.push({
        documentId,
        formatVersion: 'rcs.map.draft.v1',
        sha256: await contentDigest(text),
        mapDocument: cloneJson(mapDocument)
      })
    }
    return {
      draftId: draft.draftId,
      draftRevision,
      formatVersion: 'rcs.map.package.v1',
      documents,
      summary: `${documents.length} 个文档，修订 ${draft.revision}`
    }
  }

  async getDiff(draftId: string, draftRevision: number, baseReleaseId: string): Promise<DraftDiff> {
    const draft = this.draft(draftId)
    const base = [...draft.baseDocs.values()]
    const current = [...draft.docs.values()]
    return {
      draftId,
      draftRevision,
      baseReleaseId,
      objects: computeDiffObjects(base, current),
      affectedResources: computeAffectedResources(base, current)
    }
  }

  async listReleases(): Promise<ReleaseHistory> {
    return {
      activeActivationId: this.activeActivationId,
      releases: [...this.releases]
        .sort((a, b) => b.requestedAt - a.requestedAt)
        .map((r) => ({
          activationId: r.activationId,
          releaseId: r.releaseId,
          state: this.progress(r),
          requestedAt: new Date(r.requestedAt).toISOString(),
          requestedBy: r.requestedBy,
          note: r.note
        }))
    }
  }

  async requestRelease(req: RequestReleaseBody): Promise<ReleaseView> {
    this.assertWritable()
    const now = Date.now()
    const activationId = `act-${now.toString(36)}`
    let issues: Issue[] = []
    let note = ''
    if (req.rollbackReleaseId) {
      const target = this.releases.find((r) => r.releaseId === req.rollbackReleaseId)
      if (!target) throw new ApiError('回退目标不存在', { status: 404, code: 'RELEASE_NOT_FOUND' })
      note = `回退到 ${req.rollbackReleaseId}`
    } else if (req.draftId) {
      const draft = this.draft(req.draftId)
      issues = validateDocuments([...draft.docs.values()]).filter((i) => i.severity === 'ERROR')
      note = `发布草稿修订 ${req.draftRevision}`
    }
    const release: MockRelease = {
      activationId,
      releaseId: `rel-${now.toString(36)}`,
      state: issues.length > 0 ? 'REJECTED' : 'PENDING',
      requestedAt: now,
      requestedBy: 'admin:demo',
      note,
      issues
    }
    this.releases.push(release)
    return this.releaseView(release)
  }

  async getRelease(activationId: string): Promise<ReleaseView> {
    const release = this.releases.find((r) => r.activationId === activationId)
    if (!release) throw new ApiError('激活记录不存在', { status: 404, code: 'ACTIVATION_NOT_FOUND' })
    const state = this.progress(release)
    if (state === 'ACTIVE' && this.activeActivationId !== release.activationId) {
      this.activeActivationId = release.activationId
      for (const other of this.releases) {
        if (other.activationId !== release.activationId && other.state === 'ACTIVE') other.state = 'SUPERSEDED'
      }
      release.state = 'ACTIVE'
    }
    return this.releaseView(release)
  }

  /** 模拟激活过程：0.6s 内 VALIDATING，随后 ACTIVE（REJECTED 保持终态）。 */
  private progress(release: MockRelease): ReleaseState {
    if (release.state === 'REJECTED' || release.state === 'SUPERSEDED' || release.state === 'STATE_UNSPECIFIED') {
      return release.state
    }
    const elapsed = Date.now() - release.requestedAt
    if (elapsed < 600) return release.state === 'PENDING' ? 'VALIDATING' : release.state
    return 'ACTIVE'
  }

  private releaseView(release: MockRelease): ReleaseView {
    return {
      activationId: release.activationId,
      releaseId: release.releaseId,
      state: this.progress(release),
      issues: release.issues,
      activeActivationId: this.activeActivationId
    }
  }

  /** 解析编辑器导出 JSON 与仿真器几何 JSON 两种来源（字段映射按设计 §5.1）。 */
  private parseImport(sourceText: string): {
    format: string
    documents: MapDocument[]
    candidates: ImportCandidate[]
    issues: Issue[]
  } {
    let raw: Record<string, unknown>
    try {
      raw = JSON.parse(sourceText) as Record<string, unknown>
    } catch {
      throw new ApiError('导入文件不是合法 JSON', { status: 400, code: 'IMPORT_PARSE_FAILED' })
    }
    const mapId = String(raw.mapId ?? raw.map_id ?? 'IMPORTED-1')
    const nodesRaw = (raw.nodes ?? raw.points ?? []) as Array<Record<string, unknown>>
    const edgesRaw = (raw.edges ?? raw.lines ?? []) as Array<Record<string, unknown>>
    const issues: Issue[] = []
    const mappings: ImportMapping[] = []
    const nodes: MapNode[] = []
    for (let i = 0; i < nodesRaw.length; i++) {
      const item = nodesRaw[i]
      const sourceId = String(item.nodeId ?? item.id ?? `N${i + 1}`)
      const x = Number(item.xM ?? item.x ?? (item.pose as Record<string, unknown> | undefined)?.xM ?? 0)
      const y = Number(item.yM ?? item.y ?? (item.pose as Record<string, unknown> | undefined)?.yM ?? 0)
      nodes.push({
        nodeId: sourceId,
        pose: { xM: x, yM: y, headingRad: Number(item.headingRad ?? 0), frameId: String(raw.frameId ?? 'map-local') },
        waitingCapacity: Number(item.waitingCapacity ?? 1),
        allowedActions: [],
        purpose: 'TRANSIT'
      })
      mappings.push({ sourceId, targetId: sourceId, kind: 'NODE' })
    }
    const edges: MapEdge[] = []
    for (let i = 0; i < edgesRaw.length; i++) {
      const item = edgesRaw[i]
      const sourceId = String(item.edgeId ?? item.id ?? `E${i + 1}`)
      const from = String(item.fromNodeId ?? item.start_id ?? item.from ?? '')
      const to = String(item.toNodeId ?? item.end_id ?? item.to ?? '')
      if (!from || !to) {
        issues.push({
          severity: 'ERROR',
          code: 'IMPORT_EDGE_ENDPOINT_MISSING',
          documentId: mapId,
          objectId: sourceId,
          fieldPath: 'start_id/end_id',
          message: `导入边 ${sourceId} 缺少端点，需在确认页补齐`
        })
        continue
      }
      edges.push({
        edgeId: sourceId,
        segmentId: String(item.segmentId ?? sourceId),
        fromNodeId: from,
        toNodeId: to,
        roadClass: item.roadClass === 'MAIN' ? 'MAIN' : 'BRANCH',
        lengthM: 0,
        nominalTravelMs: 0,
        allowedVehicleTypes: [],
        conflictGroupIds: [],
        travelDirection: 'FORWARD',
        leftWidthM: 0.8,
        rightWidthM: 0.8,
        speedLimitMps: Number(item.speedLimitMps ?? 1)
      })
    }
    if (nodes.length === 0) {
      throw new ApiError('导入文件未包含可识别节点', { status: 400, code: 'IMPORT_NO_NODES' })
    }
    const doc: MapDocument = normalizeDocument({
      mapId,
      floorId: String(raw.floorId ?? 'F1'),
      areaId: String(raw.areaId ?? ''),
      domainId: String(raw.domainId ?? ''),
      frameId: String(raw.frameId ?? 'map-local'),
      nodes,
      edges,
      conflictGroups: [],
      connections: [],
      externalStations: [],
      regions: [],
      scenes: []
    })
    return {
      format: raw.map_id !== undefined ? 'xmover-geometry' : 'rcs-edit-json',
      documents: [doc],
      candidates: [
        {
          documentId: mapId,
          mapId,
          nodeCount: nodes.length,
          edgeCount: edges.length,
          regionCount: 0,
          stationCount: 0,
          mappings,
          issues
        }
      ],
      issues
    }
  }
}
