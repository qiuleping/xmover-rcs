/**
 * D16-1 地图编辑器接口契约（前端单一事实来源）。
 *
 * 字段依据《18 地图编辑器设计》§2/§3/§4/§5 与已冻结的 release.proto 扩展契约。
 * 后端 7 个 RPC（ApplyDraftChanges／PreviewRoute／PreviewImport／ApplyImport／
 * ExportDraft／GetDraftDiff／ListReleases）尚未全部就绪，本文件按契约字段先行定义，
 * 其余代码只依赖这里的类型；proto 定稿后仅需同步本文件与 api/httpApi.ts。
 *
 * 序列化约定：rcs-api 使用 protojson，uint64 以字符串返回（如 draftRevision: "12"），
 * 枚举以字符串返回（如 "ERROR"）。因此读取时统一用 toRevision() 归一为 number。
 */

/** protojson uint64：既可能是字符串也可能是数字（兼容 HTTP 适配实现）。 */
export type Int64 = string | number

/** 校验问题级别（release.proto ValidationIssue.severity 扩展）。 */
export type Severity = 'SEVERITY_UNSPECIFIED' | 'INFO' | 'WARNING' | 'ERROR'

/** 校验问题定位：severity/documentId/objectId/fieldPath 为 D16 扩展字段。 */
export interface Issue {
  severity?: Severity
  code: string
  /** 旧契约字段，等价于对象定位摘要；新契约优先使用 objectId。 */
  subject?: string
  message: string
  documentId?: string
  objectId?: string
  fieldPath?: string
}

export interface Pose {
  xM: number
  yM: number
  headingRad: number
  frameId?: string
}

/** 节点用途（MAP-003）。 */
export type NodePurpose =
  | 'NODE_PURPOSE_UNSPECIFIED'
  | 'TRANSIT'
  | 'STATION'
  | 'PARKING'
  | 'CHARGING'
  | 'DOCK'
  | 'ON_RAMP'
  | 'WAIT'

/** 转向约束（MAP-002，禁止原地旋转／禁止掉头等）。 */
export type TurnConstraint =
  | 'TURN_CONSTRAINT_UNSPECIFIED'
  | 'FREE'
  | 'NO_SPIN'
  | 'NO_U_TURN'

export interface MapNode {
  nodeId: string
  pose: Pose
  /** 0 表示仅可通过（不可排队等待）。 */
  waitingCapacity: number
  stationPointId?: string
  allowedActions?: string[]
  /** 以下三项为 D16 新增字段。 */
  purpose?: NodePurpose
  /** 允许车头方向（弧度，正 X 为零、逆时针为正）；null/缺省表示不限制。 */
  allowedHeadingRad?: number | null
  turnConstraint?: TurnConstraint
}

export type RoadClass = 'ROAD_CLASS_UNSPECIFIED' | 'MAIN' | 'BRANCH'

/** 通行方向约束（D16 新增）。 */
export type TravelDirection =
  | 'TRAVEL_DIRECTION_UNSPECIFIED'
  | 'FORWARD'
  | 'BACKWARD'
  | 'BIDIRECTIONAL'

export interface Point2D {
  xM: number
  yM: number
}

export interface MapEdge {
  edgeId: string
  fromNodeId: string
  toNodeId: string
  roadClass: RoadClass
  lengthM: number
  nominalTravelMs: number
  allowedVehicleTypes: string[]
  conflictGroupIds: string[]
  maxLoadKg?: number | null
  /** 以下为 D16 新增字段：稳定路段、几何、宽度、限速与方向。 */
  segmentId?: string
  /** 直线为 [起点, 终点]，三次贝塞尔为 [p0, c1, c2, p3]（米制）。 */
  geometryPoints?: Point2D[]
  leftWidthM?: number
  rightWidthM?: number
  speedLimitMps?: number
  travelDirection?: TravelDirection
}

export interface ConflictGroup {
  conflictGroupId: string
  physicalResourceId: string
  ownerDomainId: string
  capacity: number
}

/** 跨图／跨层连接类型（D16 新增）。 */
export type ConnectionType =
  | 'CONNECTION_TYPE_UNSPECIFIED'
  | 'FLAT'
  | 'LIFT'
  | 'SHARED_CORRIDOR'

export interface MapConnection {
  connectionId: string
  fromMapId: string
  fromNodeId: string
  toMapId: string
  toNodeId: string
  fromDomainId: string
  toDomainId: string
  physicalResourceIds: string[]
  allowedVehicleTypes: string[]
  /** 以下为 D16 新增字段。 */
  connectionType?: ConnectionType
  fromWaitNodeId?: string
  toWaitNodeId?: string
  facilityId?: string
  /** 进出梯方向各自声明，例如 "UP"/"DOWN"，为空表示不限。 */
  direction?: string
  allowedPayloads?: string[]
}

export interface ExternalStationBinding {
  sourceId: string
  externalStationCode: string
  /** 业务层（不是物理楼层，物理楼层用 floorId）。 */
  layer: number
  stationPointId: string
  externalResourceId?: string | null
}

/** 区域类型（MAP-003）。 */
export type RegionType =
  | 'REGION_TYPE_UNSPECIFIED'
  | 'DISPLAY'
  | 'SPEED_LIMIT'
  | 'NO_ENTRY'
  | 'STORAGE'
  | 'ON_RAMP_ACCESS'

export interface MapRegion {
  regionId: string
  regionType: RegionType
  /** 多边形顶点（米制，至少 3 点）。 */
  polygon: Point2D[]
  speedLimitMps?: number
  note?: string
}

/** 场景（站点级配置，随地图文档一起保存与发布）。 */
export interface MapScene {
  sceneId: string
  name: string
  allowedVehicleTypes: string[]
  mapIds: string[]
  /** 场景入口：用于校验必需工位可达性。 */
  entryPoints: Array<{ mapId: string; nodeId: string }>
}

export interface MapDocument {
  mapId: string
  floorId: string
  areaId: string
  domainId: string
  frameId: string
  nodes: MapNode[]
  edges: MapEdge[]
  conflictGroups: ConflictGroup[]
  connections: MapConnection[]
  externalStations: ExternalStationBinding[]
  /** D16 扩展：区域与场景，随地图文档同版本保存。 */
  regions?: MapRegion[]
  scenes?: MapScene[]
}

/** 读取侧兼容标记：READ_ONLY 表示含未知字段或被高版本写入，禁止回写。 */
export type DocumentCompatibility =
  | 'COMPATIBILITY_UNSPECIFIED'
  | 'COMPATIBILITY_CURRENT'
  | 'COMPATIBILITY_READ_ONLY'

export interface DraftDocument {
  documentId: string
  mapDocument?: MapDocument
  deviceProfile?: unknown
  workflow?: unknown
  strategy?: unknown
  /** 真实接口返回的兼容标记；READ_ONLY 文档只能查看或在新区块重建。 */
  compatibility?: DocumentCompatibility
}

export interface DraftView {
  draftId: string
  draftRevision: Int64
  baseReleaseId?: string
  documentIds: string[]
}

export interface ValidationReport {
  draftId: string
  draftRevision: Int64
  passed: boolean
  issues: Issue[]
}

export type PreviewMode = 'TOPOLOGY' | 'TRAVERSABLE'

export interface RouteLoad {
  massKg: number
  lengthM: number
  widthM: number
  heightM: number
}

export interface RoutePreviewRequest {
  draftRevision: number
  sceneId?: string
  mode: PreviewMode
  from: { mapId: string; nodeId: string }
  to: { mapId: string; nodeId: string }
  vehicleTypeId?: string
  headingRad?: number
  load?: RouteLoad
}

export interface RouteSegment {
  kind: 'EDGE' | 'CONNECTION'
  mapId: string
  objectId: string
  fromMapId?: string
  fromNodeId?: string
  toMapId?: string
  toNodeId?: string
  estimatedTravelMs?: number
  physicalResourceIds?: string[]
}

export interface RoutePreviewResult {
  draftRevision: Int64
  reachable: boolean
  segments: RouteSegment[]
  /** 只汇总已建模的平面行驶距离，跨层设施耗时单独计入 estimatedTravelMs。 */
  distanceM: number
  estimatedTravelMs: number
  issues: Issue[]
}

/** 导入候选与映射（MAP-005）。 */
export interface ImportMapping {
  sourceId: string
  targetId: string
  kind: 'NODE' | 'EDGE' | 'STATION' | 'REGION' | 'CONNECTION' | 'CONFLICT_GROUP' | 'DOCUMENT'
}

export interface ImportCandidate {
  documentId: string
  mapId: string
  nodeCount: number
  edgeCount: number
  regionCount: number
  stationCount: number
  mappings: ImportMapping[]
  issues: Issue[]
}

export interface ImportPreview {
  importId: string
  draftRevision: Int64
  sourceFormat: string
  summary: string
  candidates: ImportCandidate[]
  issues: Issue[]
  /** 服务端签发的候选有效期；过期后必须重新预览。 */
  expiresAt?: string
}

export interface ImportPreviewRequest {
  draftRevision: number
  format: string
  fileName?: string
  sourceText: string
}

export interface ApplyImportRequest {
  importId: string
  expectedDraftRevision: number
  operationId: string
  mappings?: ImportMapping[]
}

/** 批量保存（ApplyDraftChanges）：一次保存跨图连接、节点及引用修订，全成或全败。 */
export interface DraftChange {
  documentId: string
  putDocument?: DraftDocument
  remove?: boolean
}

export interface ApplyDraftChangesRequest {
  expectedDraftRevision: number
  operationId: string
  changes: DraftChange[]
}

export interface ExportDocument {
  documentId: string
  formatVersion: string
  sha256: string
  mapDocument?: MapDocument
}

export interface ExportPackage {
  draftId: string
  draftRevision: Int64
  formatVersion: string
  documents: ExportDocument[]
  summary: string
}

export type ChangeType = 'ADDED' | 'REMOVED' | 'MODIFIED'

export interface DiffObject {
  changeType: ChangeType
  documentId: string
  objectId: string
  fieldPath?: string
  before?: string
  after?: string
}

export interface AffectedResource {
  physicalResourceId: string
  documentIds: string[]
  reason: string
  requiresConfirmation?: boolean
}

export interface DraftDiff {
  draftId: string
  draftRevision: Int64
  baseReleaseId: string
  objects: DiffObject[]
  affectedResources: AffectedResource[]
}

export type ReleaseState =
  | 'STATE_UNSPECIFIED'
  | 'PENDING'
  | 'VALIDATING'
  | 'WAITING_DRAIN'
  | 'ACTIVE'
  | 'REJECTED'
  | 'SUPERSEDED'

export interface ReleaseView {
  activationId: string
  releaseId: string
  state: ReleaseState
  issues: Issue[]
  activeActivationId?: string
}

export interface ReleaseHistoryItem {
  activationId: string
  releaseId: string
  state: ReleaseState
  requestedAt?: string
  requestedBy?: string
  note?: string
  baseReleaseId?: string
  draftId?: string
  draftRevision?: number
  /** 发布被拒绝或等待排空时的原因（服务端问题明细）。 */
  issues?: Issue[]
}

export interface ReleaseHistory {
  activeActivationId?: string
  releases: ReleaseHistoryItem[]
}

/** 发布请求（新发布引用草稿修订；回退引用历史 releaseId）。 */
export interface RequestReleaseBody {
  operationId: string
  draftId?: string
  draftRevision?: number
  rollbackReleaseId?: string
  /**
   * 必传语义：首次激活显式传空字符串，已有版本传界面读到的确切激活 ID。
   * 与 proto optional 字段对应，前端不做缺省省略，避免“空值/缺省”歧义。
   */
  expectedActiveActivationId: string
}
