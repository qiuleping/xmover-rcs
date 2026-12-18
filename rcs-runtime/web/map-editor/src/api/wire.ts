/**
 * rcs-api ↔ 前端编辑模型的传输适配层（D16-2 真实路由联调）。
 *
 * 前端保留便于编辑的短枚举（TRANSIT/FORWARD/LIFT 等），rcs-api 使用 protojson
 * （NODE_PURPOSE_WAYPOINT/TRAVEL_DIRECTION_FORWARD_ONLY/CONNECTION_TYPE_CROSS_FLOOR 等）。
 * 所有请求与响应都在这里集中转换，组件与 store 不感知 protojson 细节：
 *   - 请求：UI 模型 → protojson 对象（写入 schemaVersion=v2，过滤允许车头方向的标量/数组差异）；
 *   - 响应：protojson 对象 → UI 模型（补齐 protojson 省略的零值、映射问题级别与路由段类型）；
 *   - 导入预览/导出/差异等形状差异也在本文件收敛。
 */

import type {
  AffectedResource,
  DiffObject,
  DraftDiff,
  DraftDocument,
  ExportDocument,
  ExportPackage,
  ImportCandidate,
  ImportMapping,
  ImportPreview,
  Issue,
  MapConnection,
  MapDocument,
  MapEdge,
  MapNode,
  MapRegion,
  MapScene,
  ReleaseHistory,
  ReleaseHistoryItem,
  ReleaseView,
  RoutePreviewRequest,
  RoutePreviewResult,
  RouteSegment,
  Severity,
  ValidationReport
} from './contracts'

type WireObject = Record<string, unknown>

/** 安全读取对象；protojson 省略空消息时返回 null。 */
function asObject(value: unknown): WireObject | null {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
    ? (value as WireObject)
    : null
}

/** 安全读取数组；缺省字段按空数组处理。 */
function asArray(value: unknown): unknown[] {
  return Array.isArray(value) ? value : []
}

/** 数值兜底：protojson 会省略 0，编辑器需要明确的 0 才能绘制。 */
function num(value: unknown, fallback = 0): number {
  const parsed = typeof value === 'number' ? value : Number(value)
  return Number.isFinite(parsed) ? parsed : fallback
}

/** 字符串兜底。 */
function str(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

// ---------- 枚举映射（UI 短值 ↔ proto 枚举名） ----------

const NODE_PURPOSE_TO_WIRE: Record<string, string> = {
  NODE_PURPOSE_UNSPECIFIED: 'NODE_PURPOSE_UNSPECIFIED',
  TRANSIT: 'NODE_PURPOSE_WAYPOINT',
  STATION: 'NODE_PURPOSE_STATION',
  PARKING: 'NODE_PURPOSE_STORAGE',
  CHARGING: 'NODE_PURPOSE_CHARGING',
  DOCK: 'NODE_PURPOSE_DOCKING',
  ON_RAMP: 'NODE_PURPOSE_RAIL_ENTRY',
  WAIT: 'NODE_PURPOSE_WAITING'
}

const NODE_PURPOSE_FROM_WIRE: Record<string, string> = {
  NODE_PURPOSE_UNSPECIFIED: 'TRANSIT',
  NODE_PURPOSE_WAYPOINT: 'TRANSIT',
  NODE_PURPOSE_PASS_THROUGH: 'TRANSIT',
  NODE_PURPOSE_WAITING: 'WAIT',
  NODE_PURPOSE_STATION: 'STATION',
  NODE_PURPOSE_STORAGE: 'PARKING',
  NODE_PURPOSE_CHARGING: 'CHARGING',
  NODE_PURPOSE_DOCKING: 'DOCK',
  NODE_PURPOSE_RAIL_ENTRY: 'ON_RAMP'
}

const TURN_TO_WIRE: Record<string, string> = {
  TURN_CONSTRAINT_UNSPECIFIED: 'TURN_CONSTRAINT_UNSPECIFIED',
  FREE: 'TURN_CONSTRAINT_FREE',
  NO_SPIN: 'TURN_CONSTRAINT_NO_IN_PLACE_TURN',
  NO_U_TURN: 'TURN_CONSTRAINT_EXIT_HEADING_ONLY'
}

const TURN_FROM_WIRE: Record<string, string> = {
  TURN_CONSTRAINT_UNSPECIFIED: 'FREE',
  TURN_CONSTRAINT_FREE: 'FREE',
  TURN_CONSTRAINT_NO_IN_PLACE_TURN: 'NO_SPIN',
  TURN_CONSTRAINT_EXIT_HEADING_ONLY: 'NO_U_TURN',
  TURN_CONSTRAINT_REVERSE_ENTRY_REQUIRED: 'NO_U_TURN'
}

const TRAVEL_TO_WIRE: Record<string, string> = {
  TRAVEL_DIRECTION_UNSPECIFIED: 'TRAVEL_DIRECTION_UNSPECIFIED',
  FORWARD: 'TRAVEL_DIRECTION_FORWARD_ONLY',
  BACKWARD: 'TRAVEL_DIRECTION_REVERSE_ONLY',
  BIDIRECTIONAL: 'TRAVEL_DIRECTION_BOTH'
}

const TRAVEL_FROM_WIRE: Record<string, string> = {
  TRAVEL_DIRECTION_UNSPECIFIED: 'FORWARD',
  TRAVEL_DIRECTION_FORWARD_ONLY: 'FORWARD',
  TRAVEL_DIRECTION_REVERSE_ONLY: 'BACKWARD',
  TRAVEL_DIRECTION_BOTH: 'BIDIRECTIONAL'
}

const CONNECTION_TO_WIRE: Record<string, string> = {
  CONNECTION_TYPE_UNSPECIFIED: 'CONNECTION_TYPE_UNSPECIFIED',
  FLAT: 'CONNECTION_TYPE_SAME_FLOOR',
  LIFT: 'CONNECTION_TYPE_CROSS_FLOOR',
  SHARED_CORRIDOR: 'CONNECTION_TYPE_CROSS_DOMAIN'
}

const CONNECTION_FROM_WIRE: Record<string, string> = {
  CONNECTION_TYPE_UNSPECIFIED: 'FLAT',
  CONNECTION_TYPE_SAME_FLOOR: 'FLAT',
  CONNECTION_TYPE_CROSS_FLOOR: 'LIFT',
  CONNECTION_TYPE_CROSS_DOMAIN: 'SHARED_CORRIDOR',
  CONNECTION_TYPE_FACILITY_PASSAGE: 'SHARED_CORRIDOR'
}

const REGION_TO_WIRE: Record<string, string> = {
  REGION_TYPE_UNSPECIFIED: 'REGION_KIND_UNSPECIFIED',
  DISPLAY: 'REGION_KIND_DISPLAY',
  SPEED_LIMIT: 'REGION_KIND_SPEED_LIMIT',
  NO_ENTRY: 'REGION_KIND_NO_ENTRY',
  STORAGE: 'REGION_KIND_STORAGE',
  ON_RAMP_ACCESS: 'REGION_KIND_RAIL_ENTRY'
}

const REGION_FROM_WIRE: Record<string, string> = {
  REGION_KIND_UNSPECIFIED: 'DISPLAY',
  REGION_KIND_DISPLAY: 'DISPLAY',
  REGION_KIND_SPEED_LIMIT: 'SPEED_LIMIT',
  REGION_KIND_NO_ENTRY: 'NO_ENTRY',
  REGION_KIND_STORAGE: 'STORAGE',
  REGION_KIND_RAIL_ENTRY: 'ON_RAMP_ACCESS'
}

const DIRECTION_TO_WIRE: Record<string, string> = {
  UP: 'DIRECTION_INBOUND',
  INBOUND: 'DIRECTION_INBOUND',
  DOWN: 'DIRECTION_OUTBOUND',
  OUTBOUND: 'DIRECTION_OUTBOUND',
  THROUGH: 'DIRECTION_THROUGH'
}

const DIRECTION_FROM_WIRE: Record<string, string> = {
  DIRECTION_UNSPECIFIED: '',
  DIRECTION_INBOUND: 'UP',
  DIRECTION_OUTBOUND: 'DOWN',
  DIRECTION_THROUGH: 'THROUGH'
}

const IMPORT_KIND_FROM_WIRE: Record<string, ImportMapping['kind']> = {
  MAP_OBJECT_KIND_NODE: 'NODE',
  MAP_OBJECT_KIND_EDGE: 'EDGE',
  MAP_OBJECT_KIND_REGION: 'REGION',
  MAP_OBJECT_KIND_CONNECTION: 'CONNECTION',
  MAP_OBJECT_KIND_EXTERNAL_STATION: 'STATION',
  MAP_OBJECT_KIND_CONFLICT_GROUP: 'CONFLICT_GROUP',
  MAP_OBJECT_KIND_DOCUMENT: 'DOCUMENT'
}

// ---------- 地图文档 ----------

/** 点对象转换：protojson 会省略 xM=0/yM=0。 */
function pointFromWire(value: unknown): { xM: number; yM: number } {
  const point = asObject(value)
  return { xM: num(point?.xM), yM: num(point?.yM) }
}

function pointToWire(value: { xM: number; yM: number }): WireObject {
  return { xM: num(value?.xM), yM: num(value?.yM) }
}

function nodeToWire(node: MapNode): WireObject {
  const out: WireObject = {
    nodeId: node.nodeId,
    pose: {
      xM: num(node.pose?.xM),
      yM: num(node.pose?.yM),
      headingRad: num(node.pose?.headingRad),
      ...(node.pose?.frameId ? { frameId: node.pose.frameId } : {})
    },
    waitingCapacity: Math.max(0, Math.round(num(node.waitingCapacity, 1))),
    allowedActions: node.allowedActions ?? [],
    purpose: NODE_PURPOSE_TO_WIRE[node.purpose ?? 'TRANSIT'] ?? 'NODE_PURPOSE_WAYPOINT',
    turnConstraint: TURN_TO_WIRE[node.turnConstraint ?? 'FREE'] ?? 'TURN_CONSTRAINT_FREE'
  }
  if (node.stationPointId) out.stationPointId = node.stationPointId
  // proto 为 repeated double；UI 是单个可选角度，空表示不限。
  if (node.allowedHeadingRad !== null && node.allowedHeadingRad !== undefined) {
    const rad = Number(node.allowedHeadingRad)
    if (Number.isFinite(rad)) out.allowedHeadingRad = [rad]
  }
  return out
}

function nodeFromWire(value: unknown): MapNode {
  const raw = asObject(value) ?? {}
  const pose = asObject(raw.pose) ?? {}
  const headings = asArray(raw.allowedHeadingRad)
    .map((item) => Number(item))
    .filter((item) => Number.isFinite(item))
  return {
    nodeId: str(raw.nodeId),
    pose: {
      xM: num(pose.xM),
      yM: num(pose.yM),
      headingRad: num(pose.headingRad),
      ...(str(pose.frameId) ? { frameId: str(pose.frameId) } : {})
    },
    waitingCapacity: Math.round(num(raw.waitingCapacity, 1)),
    ...(str(raw.stationPointId) ? { stationPointId: str(raw.stationPointId) } : {}),
    allowedActions: asArray(raw.allowedActions).map((item) => String(item)),
    purpose: (NODE_PURPOSE_FROM_WIRE[str(raw.purpose)] ?? 'TRANSIT') as MapNode['purpose'],
    allowedHeadingRad: headings.length > 0 ? headings[0] : null,
    turnConstraint: (TURN_FROM_WIRE[str(raw.turnConstraint)] ?? 'FREE') as MapNode['turnConstraint']
  }
}

function edgeToWire(edge: MapEdge): WireObject {
  const geometry = (edge.geometryPoints ?? []).map(pointToWire)
  const out: WireObject = {
    edgeId: edge.edgeId,
    fromNodeId: edge.fromNodeId,
    toNodeId: edge.toNodeId,
    roadClass: edge.roadClass || 'ROAD_CLASS_UNSPECIFIED',
    lengthM: num(edge.lengthM),
    nominalTravelMs: Math.max(0, Math.round(num(edge.nominalTravelMs))),
    allowedVehicleTypes: edge.allowedVehicleTypes ?? [],
    conflictGroupIds: edge.conflictGroupIds ?? [],
    travelDirection:
      TRAVEL_TO_WIRE[edge.travelDirection ?? 'FORWARD'] ?? 'TRAVEL_DIRECTION_FORWARD_ONLY'
  }
  if (edge.segmentId) out.segmentId = edge.segmentId
  // 直线用空 geometryPoints 表达；后端只接受空或 4 点三次贝塞尔。
  if (geometry.length === 4) out.geometryPoints = geometry
  if (edge.maxLoadKg !== null && edge.maxLoadKg !== undefined && Number.isFinite(edge.maxLoadKg)) {
    out.maxLoadKg = edge.maxLoadKg
  }
  if (edge.leftWidthM !== undefined && Number.isFinite(edge.leftWidthM)) out.leftWidthM = edge.leftWidthM
  if (edge.rightWidthM !== undefined && Number.isFinite(edge.rightWidthM)) out.rightWidthM = edge.rightWidthM
  if (edge.speedLimitMps !== undefined && Number.isFinite(edge.speedLimitMps)) {
    out.speedLimitMps = edge.speedLimitMps
  }
  return out
}

function edgeFromWire(value: unknown): MapEdge {
  const raw = asObject(value) ?? {}
  const points = asArray(raw.geometryPoints).map(pointFromWire)
  return {
    edgeId: str(raw.edgeId),
    fromNodeId: str(raw.fromNodeId),
    toNodeId: str(raw.toNodeId),
    roadClass: (str(raw.roadClass) || 'ROAD_CLASS_UNSPECIFIED') as MapEdge['roadClass'],
    lengthM: num(raw.lengthM),
    nominalTravelMs: Math.round(num(raw.nominalTravelMs)),
    allowedVehicleTypes: asArray(raw.allowedVehicleTypes).map((item) => String(item)),
    conflictGroupIds: asArray(raw.conflictGroupIds).map((item) => String(item)),
    ...(raw.maxLoadKg === undefined || raw.maxLoadKg === null ? {} : { maxLoadKg: num(raw.maxLoadKg) }),
    ...(str(raw.segmentId) ? { segmentId: str(raw.segmentId) } : {}),
    // 两点几何用于界面绘制；保存时按“直线”省略。
    ...(points.length === 4 || points.length === 2 ? { geometryPoints: points } : {}),
    leftWidthM: num(raw.leftWidthM),
    rightWidthM: num(raw.rightWidthM),
    speedLimitMps: num(raw.speedLimitMps, 1),
    travelDirection: (TRAVEL_FROM_WIRE[str(raw.travelDirection)] ?? 'FORWARD') as MapEdge['travelDirection']
  }
}

function connectionToWire(connection: MapConnection): WireObject {
  const out: WireObject = {
    connectionId: connection.connectionId,
    fromMapId: connection.fromMapId,
    fromNodeId: connection.fromNodeId,
    toMapId: connection.toMapId,
    toNodeId: connection.toNodeId,
    fromDomainId: connection.fromDomainId,
    toDomainId: connection.toDomainId,
    physicalResourceIds: connection.physicalResourceIds ?? [],
    allowedVehicleTypes: connection.allowedVehicleTypes ?? [],
    connectionType:
      CONNECTION_TO_WIRE[connection.connectionType ?? 'FLAT'] ?? 'CONNECTION_TYPE_SAME_FLOOR'
  }
  if (connection.fromWaitNodeId) out.fromDockNodeId = connection.fromWaitNodeId
  if (connection.toWaitNodeId) out.toDockNodeId = connection.toWaitNodeId
  if (connection.facilityId) {
    out.facility = {
      facilityId: connection.facilityId,
      type:
        connection.connectionType === 'LIFT' ? 'FACILITY_TYPE_ELEVATOR' : 'FACILITY_TYPE_OTHER',
      direction: DIRECTION_TO_WIRE[connection.direction ?? ''] ?? 'DIRECTION_UNSPECIFIED'
    }
  }
  return out
}

function connectionFromWire(value: unknown): MapConnection {
  const raw = asObject(value) ?? {}
  const facility = asObject(raw.facility)
  return {
    connectionId: str(raw.connectionId),
    fromMapId: str(raw.fromMapId),
    fromNodeId: str(raw.fromNodeId),
    toMapId: str(raw.toMapId),
    toNodeId: str(raw.toNodeId),
    fromDomainId: str(raw.fromDomainId),
    toDomainId: str(raw.toDomainId),
    physicalResourceIds: asArray(raw.physicalResourceIds).map((item) => String(item)),
    allowedVehicleTypes: asArray(raw.allowedVehicleTypes).map((item) => String(item)),
    connectionType: (CONNECTION_FROM_WIRE[str(raw.connectionType)] ?? 'FLAT') as MapConnection['connectionType'],
    ...(str(raw.fromDockNodeId) ? { fromWaitNodeId: str(raw.fromDockNodeId) } : {}),
    ...(str(raw.toDockNodeId) ? { toWaitNodeId: str(raw.toDockNodeId) } : {}),
    ...(facility && str(facility.facilityId) ? { facilityId: str(facility.facilityId) } : {}),
    ...(facility && DIRECTION_FROM_WIRE[str(facility.direction)]
      ? { direction: DIRECTION_FROM_WIRE[str(facility.direction)] }
      : {})
  }
}

function regionToWire(region: MapRegion): WireObject {
  const out: WireObject = {
    regionId: region.regionId,
    kind: REGION_TO_WIRE[region.regionType ?? 'DISPLAY'] ?? 'REGION_KIND_DISPLAY',
    polygon: (region.polygon ?? []).map(pointToWire),
    allowedVehicleTypes: []
  }
  if (region.speedLimitMps !== undefined && Number.isFinite(region.speedLimitMps)) {
    out.speedLimitMps = region.speedLimitMps
  }
  if (region.note) out.displayLabel = region.note
  return out
}

function regionFromWire(value: unknown): MapRegion {
  const raw = asObject(value) ?? {}
  return {
    regionId: str(raw.regionId),
    regionType: (REGION_FROM_WIRE[str(raw.kind)] ?? 'DISPLAY') as MapRegion['regionType'],
    polygon: asArray(raw.polygon).map(pointFromWire),
    ...(raw.speedLimitMps === undefined || raw.speedLimitMps === null
      ? {}
      : { speedLimitMps: num(raw.speedLimitMps) }),
    ...(str(raw.displayLabel) ? { note: str(raw.displayLabel) } : {})
  }
}

function sceneToWire(scene: MapScene): WireObject {
  return {
    sceneId: scene.sceneId,
    displayName: scene.name,
    mapIds: scene.mapIds ?? [],
    entryPoints: (scene.entryPoints ?? []).map((entry) => ({
      mapId: entry.mapId,
      nodeId: entry.nodeId
    })),
    allowedVehicleTypes: scene.allowedVehicleTypes ?? []
  }
}

function sceneFromWire(value: unknown): MapScene {
  const raw = asObject(value) ?? {}
  return {
    sceneId: str(raw.sceneId),
    name: str(raw.displayName) || str(raw.sceneId),
    allowedVehicleTypes: asArray(raw.allowedVehicleTypes).map((item) => String(item)),
    mapIds: asArray(raw.mapIds).map((item) => String(item)),
    entryPoints: asArray(raw.entryPoints)
      .map(asObject)
      .filter((item): item is WireObject => Boolean(item))
      .map((item) => ({ mapId: str(item.mapId), nodeId: str(item.nodeId) }))
  }
}

/** UI 地图文档 → protojson 对象（统一写 v2，避免服务端按 v1 降级判定）。 */
export function documentToWire(doc: MapDocument): WireObject {
  return {
    mapId: doc.mapId,
    floorId: doc.floorId,
    areaId: doc.areaId,
    domainId: doc.domainId,
    frameId: doc.frameId,
    schemaVersion: 'v2',
    nodes: (doc.nodes ?? []).map(nodeToWire),
    edges: (doc.edges ?? []).map(edgeToWire),
    conflictGroups: (doc.conflictGroups ?? []).map((group) => ({
      conflictGroupId: group.conflictGroupId,
      physicalResourceId: group.physicalResourceId,
      ownerDomainId: group.ownerDomainId,
      capacity: Math.max(0, Math.round(num(group.capacity, 1)))
    })),
    connections: (doc.connections ?? []).map(connectionToWire),
    externalStations: (doc.externalStations ?? []).map((station) => ({
      sourceId: station.sourceId,
      externalStationCode: station.externalStationCode,
      layer: Math.max(1, Math.round(num(station.layer, 1))),
      stationPointId: station.stationPointId,
      ...(station.externalResourceId ? { externalResourceId: station.externalResourceId } : {})
    })),
    regions: (doc.regions ?? []).map(regionToWire),
    scenes: (doc.scenes ?? []).map(sceneToWire)
  }
}

/** protojson MapDocument → UI 地图文档（补齐零值并还原短枚举）。 */
export function documentFromWire(value: unknown): MapDocument {
  const raw = asObject(value) ?? {}
  return {
    mapId: str(raw.mapId),
    floorId: str(raw.floorId),
    areaId: str(raw.areaId),
    domainId: str(raw.domainId),
    frameId: str(raw.frameId) || 'map-local',
    nodes: asArray(raw.nodes).map(nodeFromWire),
    edges: asArray(raw.edges).map(edgeFromWire),
    conflictGroups: asArray(raw.conflictGroups)
      .map(asObject)
      .filter((item): item is WireObject => Boolean(item))
      .map((item) => ({
        conflictGroupId: str(item.conflictGroupId),
        physicalResourceId: str(item.physicalResourceId),
        ownerDomainId: str(item.ownerDomainId),
        capacity: Math.round(num(item.capacity, 1))
      })),
    connections: asArray(raw.connections).map(connectionFromWire),
    externalStations: asArray(raw.externalStations)
      .map(asObject)
      .filter((item): item is WireObject => Boolean(item))
      .map((item) => ({
        sourceId: str(item.sourceId),
        externalStationCode: str(item.externalStationCode),
        layer: Math.round(num(item.layer, 1)),
        stationPointId: str(item.stationPointId),
        externalResourceId: str(item.externalResourceId) || null
      })),
    regions: asArray(raw.regions).map(regionFromWire),
    scenes: asArray(raw.scenes).map(sceneFromWire)
  }
}

/** 草稿文档响应 → UI 草稿文档（保留 compatibility 供 READ_ONLY 门禁使用）。 */
export function draftDocumentFromWire(value: unknown): DraftDocument {
  const raw = asObject(value) ?? {}
  const mapDocument = asObject(raw.mapDocument)
  const compatibility = str(raw.compatibility)
  return {
    documentId: str(raw.documentId),
    ...(mapDocument ? { mapDocument: documentFromWire(mapDocument) } : {}),
    ...(raw.deviceProfile === undefined ? {} : { deviceProfile: raw.deviceProfile }),
    ...(raw.workflow === undefined ? {} : { workflow: raw.workflow }),
    ...(raw.strategy === undefined ? {} : { strategy: raw.strategy }),
    ...(compatibility
      ? { compatibility: compatibility as DraftDocument['compatibility'] }
      : {})
  }
}

// ---------- 校验问题 ----------

/** 问题级别：proto 用 SEVERITY_BLOCKING，前端展示沿用 ERROR/WARNING/INFO。 */
export function issueFromWire(value: unknown): Issue {
  const raw = asObject(value) ?? {}
  const severity = str(raw.severity)
  const mapped: Severity | undefined =
    severity === 'SEVERITY_BLOCKING' || severity === 'ERROR'
      ? 'ERROR'
      : severity === 'SEVERITY_WARNING' || severity === 'WARNING'
        ? 'WARNING'
        : severity === 'SEVERITY_INFO' || severity === 'INFO'
          ? 'INFO'
          : undefined
  return {
    code: str(raw.code),
    message: str(raw.message),
    ...(mapped ? { severity: mapped } : {}),
    ...(str(raw.subject) ? { subject: str(raw.subject) } : {}),
    ...(str(raw.documentId) ? { documentId: str(raw.documentId) } : {}),
    ...(str(raw.objectId) ? { objectId: str(raw.objectId) } : {}),
    ...(str(raw.fieldPath) ? { fieldPath: str(raw.fieldPath) } : {})
  }
}

/** 校验报告：protojson 省略 passed=false 与 draftRevision=0。 */
export function validationReportFromWire(value: unknown): ValidationReport {
  const raw = asObject(value) ?? {}
  return {
    draftId: str(raw.draftId),
    draftRevision: num(raw.draftRevision),
    passed: raw.passed === true,
    issues: asArray(raw.issues).map(issueFromWire)
  }
}

// ---------- 路线预览 ----------

/** 预览模式：UI 短值 → proto 枚举。 */
export function routeModeToWire(mode: RoutePreviewRequest['mode']): string {
  return mode === 'TRAVERSABLE'
    ? 'ROUTE_PREVIEW_MODE_TRAVERSABLE'
    : 'ROUTE_PREVIEW_MODE_TOPOLOGY'
}

/** 路线预览请求：仅发送服务端声明的字段。 */
export function routeRequestToWire(req: RoutePreviewRequest): WireObject {
  return {
    draftRevision: req.draftRevision,
    mode: routeModeToWire(req.mode),
    from: { mapId: req.from.mapId, nodeId: req.from.nodeId },
    to: { mapId: req.to.mapId, nodeId: req.to.nodeId },
    ...(req.sceneId ? { sceneId: req.sceneId } : {}),
    ...(req.vehicleTypeId ? { vehicleTypeId: req.vehicleTypeId } : {}),
    ...(req.headingRad === undefined || !Number.isFinite(req.headingRad)
      ? {}
      : { headingRad: req.headingRad }),
    ...(req.load
      ? {
          load: {
            massKg: req.load.massKg,
            lengthM: req.load.lengthM,
            widthM: req.load.widthM,
            heightM: req.load.heightM
          }
        }
      : {})
  }
}

function segmentFromWire(value: unknown): RouteSegment {
  const raw = asObject(value) ?? {}
  const kind = str(raw.kind)
  return {
    kind: kind === 'KIND_CONNECTION' || kind === 'CONNECTION' ? 'CONNECTION' : 'EDGE',
    mapId: str(raw.mapId),
    objectId: str(raw.objectId),
    ...(str(raw.fromMapId) ? { fromMapId: str(raw.fromMapId) } : {}),
    ...(str(raw.fromNodeId) ? { fromNodeId: str(raw.fromNodeId) } : {}),
    ...(str(raw.toMapId) ? { toMapId: str(raw.toMapId) } : {}),
    ...(str(raw.toNodeId) ? { toNodeId: str(raw.toNodeId) } : {}),
    estimatedTravelMs: Math.round(num(raw.estimatedTravelMs)),
    physicalResourceIds: asArray(raw.physicalResourceIds).map((item) => String(item))
  }
}

/** 路线预览响应：proto 的 KIND_EDGE/KIND_CONNECTION 还原为 EDGE/CONNECTION。 */
export function routeResultFromWire(value: unknown): RoutePreviewResult {
  const raw = asObject(value) ?? {}
  return {
    draftRevision: num(raw.draftRevision),
    reachable: raw.reachable === true,
    segments: asArray(raw.segments).map(segmentFromWire),
    distanceM: num(raw.distanceM),
    estimatedTravelMs: Math.round(num(raw.estimatedTravelMs)),
    issues: asArray(raw.issues).map(issueFromWire)
  }
}

// ---------- 导入预览 ----------

/** 导入格式：auto 按源报文特征判定，其余映射为 proto 枚举。 */
export function importFormatToWire(format: string, sourceText: string): string {
  if (format === 'rcs-edit-json') return 'IMPORT_FORMAT_MAP_EDITOR_EXPORT'
  if (format === 'xmover-geometry') return 'IMPORT_FORMAT_SIMULATOR_GEOMETRY'
  try {
    const raw = JSON.parse(sourceText) as Record<string, unknown>
    return raw.map_id !== undefined
      ? 'IMPORT_FORMAT_SIMULATOR_GEOMETRY'
      : 'IMPORT_FORMAT_MAP_EDITOR_EXPORT'
  } catch {
    return 'IMPORT_FORMAT_MAP_EDITOR_EXPORT'
  }
}

/** 导入格式标签（界面展示）。 */
export function importFormatLabel(format: string): string {
  switch (format) {
    case 'IMPORT_FORMAT_SIMULATOR_GEOMETRY':
      return '仿真器几何'
    case 'IMPORT_FORMAT_MAP_EDITOR_EXPORT':
      return 'RCS 编辑器导出'
    case 'IMPORT_FORMAT_RCS_MAP_PACKAGE':
      return 'RCS 地图包'
    case 'IMPORT_FORMAT_WAREHOUSE_LAYOUT_RESULT':
      return '布局结果'
    default:
      return format || '未知格式'
  }
}

/**
 * 导入预览响应 → UI 候选模型。
 * proto 返回 documents + idMappings + pendingItems；界面按候选文档汇总映射与待补项。
 */
export function importPreviewFromWire(
  value: unknown,
  sourceFormat: string,
  requestedFormat: string,
  sourceText = ''
): ImportPreview {
  const raw = asObject(value) ?? {}
  // 当前 rcs-map 的候选文档未回填 nodeCount/edgeCount；按源报文做一次保守兜底，
  // 避免界面把“未统计”显示成 0。ID 映射仍以服务端回传为准。
  let sourceNodes = 0
  let sourceEdges = 0
  try {
    const source = asObject(JSON.parse(sourceText)) as WireObject | null
    sourceNodes = asArray(source?.nodes ?? source?.points).length
    sourceEdges = asArray(source?.edges ?? source?.lines).length
  } catch {
    sourceNodes = 0
    sourceEdges = 0
  }
  const mappings = asArray(raw.idMappings)
    .map(asObject)
    .filter((item): item is WireObject => Boolean(item))
  const pendingItems = asArray(raw.pendingItems)
    .map(asObject)
    .filter((item): item is WireObject => Boolean(item))
  const pendingIssues: Issue[] = pendingItems.map((item) => ({
    severity: 'WARNING',
    code: str(item.code) || 'IMPORT_PENDING_ITEM',
    message: str(item.message),
    ...(str(item.objectId) ? { objectId: str(item.objectId) } : {}),
    ...(str(item.fieldPath) ? { fieldPath: str(item.fieldPath) } : {})
  }))
  const candidates: ImportCandidate[] = asArray(raw.documents)
    .map(asObject)
    .filter((item): item is WireObject => Boolean(item))
    .map((item) => {
      const documentId = str(item.documentId)
      const mapId = str(item.suggestedTargetMapId) || str(item.sourceMapId) || documentId
      const ownMappings = mappings.filter(
        (mapping) => str(mapping.targetMapId) === mapId || !str(mapping.targetMapId)
      )
      const mapped: ImportMapping[] = ownMappings.map((mapping) => ({
        sourceId: str(mapping.sourceId),
        targetId: str(mapping.targetId),
        kind: IMPORT_KIND_FROM_WIRE[str(mapping.kind)] ?? 'NODE'
      }))
      return {
        documentId,
        mapId,
        nodeCount: Math.round(num(item.nodeCount)) || sourceNodes,
        edgeCount: Math.round(num(item.edgeCount)) || sourceEdges,
        regionCount: Math.round(num(item.regionCount)),
        stationCount: mapped.filter((mapping) => mapping.kind === 'STATION').length,
        mappings: mapped,
        issues: []
      }
    })
  const allMappings = mappings.map((mapping) => ({
    sourceId: str(mapping.sourceId),
    targetId: str(mapping.targetId),
    kind: IMPORT_KIND_FROM_WIRE[str(mapping.kind)] ?? 'NODE'
  }))
  return {
    importId: str(raw.importId),
    draftRevision: num(raw.draftRevision),
    sourceFormat: importFormatLabel(str(raw.format) || requestedFormat) || sourceFormat,
    summary: `${candidates.length} 个文档，${allMappings.length} 条 ID 映射，${pendingItems.length} 项待补`,
    candidates,
    issues: [...asArray(raw.issues).map(issueFromWire), ...pendingIssues],
    ...(str(raw.expiresAt) ? { expiresAt: str(raw.expiresAt) } : {})
  }
}

// ---------- 差异 ----------

function changeTypeFromWire(value: unknown): DiffObject['changeType'] {
  switch (str(value)) {
    case 'DIFF_CHANGE_ADDED':
    case 'ADDED':
      return 'ADDED'
    case 'DIFF_CHANGE_REMOVED':
    case 'REMOVED':
      return 'REMOVED'
    default:
      return 'MODIFIED'
  }
}

/** 差异响应：ObjectDiff 的 fieldPaths 合并为界面展示用的 fieldPath。 */
export function diffFromWire(value: unknown): DraftDiff {
  const raw = asObject(value) ?? {}
  const objects: DiffObject[] = asArray(raw.objects)
    .map(asObject)
    .filter((item): item is WireObject => Boolean(item))
    .map((item) => ({
      changeType: changeTypeFromWire(item.change),
      documentId: str(item.documentId),
      objectId: str(item.objectId),
      ...(asArray(item.fieldPaths).length > 0
        ? { fieldPath: asArray(item.fieldPaths).map((field) => String(field)).join(', ') }
        : {})
    }))
  const affectedResources: AffectedResource[] = asArray(raw.physicalResourceIds).map((item) => ({
    physicalResourceId: String(item),
    documentIds: [],
    reason: '变更引用的物理资源，需现场核对'
  }))
  return {
    draftId: str(raw.draftId),
    draftRevision: num(raw.draftRevision),
    baseReleaseId: str(raw.baseReleaseId),
    objects,
    affectedResources
  }
}

// ---------- 发布 ----------

/** 发布视图：状态枚举与前端一致，问题级别需要映射。 */
export function releaseViewFromWire(value: unknown): ReleaseView {
  const raw = asObject(value) ?? {}
  return {
    activationId: str(raw.activationId),
    releaseId: str(raw.releaseId),
    state: (str(raw.state) || 'STATE_UNSPECIFIED') as ReleaseView['state'],
    issues: asArray(raw.issues).map(issueFromWire),
    ...(str(raw.activeActivationId) ? { activeActivationId: str(raw.activeActivationId) } : {})
  }
}

/** 发布历史：proto 用 createdAt，界面沿用 requestedAt。 */
export function releaseHistoryFromWire(value: unknown): ReleaseHistory {
  const raw = asObject(value) ?? {}
  const releases: ReleaseHistoryItem[] = asArray(raw.releases)
    .map(asObject)
    .filter((item): item is WireObject => Boolean(item))
    .map((item) => ({
      activationId: str(item.activationId),
      releaseId: str(item.releaseId),
      state: (str(item.state) || 'STATE_UNSPECIFIED') as ReleaseHistoryItem['state'],
      requestedAt: str(item.createdAt) || str(item.requestedAt),
      requestedBy: str(item.requestedBy),
      ...(str(item.baseReleaseId) ? { baseReleaseId: str(item.baseReleaseId) } : {}),
      ...(str(item.draftId) ? { draftId: str(item.draftId) } : {}),
      ...(item.draftRevision === undefined ? {} : { draftRevision: num(item.draftRevision) }),
      issues: asArray(item.issues).map(issueFromWire)
    }))
  const active = releases.find((release) => release.state === 'ACTIVE')
  return {
    releases,
    ...(active ? { activeActivationId: active.activationId } : {})
  }
}

// ---------- 导出（NDJSON） ----------

/** base64 → 字节数组（浏览器与 Node 22 均提供 atob）。 */
function base64ToBytes(value: string): Uint8Array {
  const binary = atob(value)
  const bytes = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i)
  return bytes
}

/** protojson bytes（base64）→ 十六进制摘要。 */
function base64ToHex(value: string): string {
  return Array.from(base64ToBytes(value))
    .map((byte) => byte.toString(16).padStart(2, '0'))
    .join('')
}

/**
 * 解析导出 NDJSON：首行 manifest，后续为 base64 数据块。
 * 数据块按 manifest.artifacts 的声明长度切分（服务端逐制品发送且 offset 重置）。
 */
export function parseExportNdjson(text: string): ExportPackage {
  const lines = text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
  let manifest: WireObject | null = null
  const chunks: Uint8Array[] = []
  for (const line of lines) {
    let parsed: unknown
    try {
      parsed = JSON.parse(line)
    } catch {
      continue
    }
    const raw = asObject(parsed)
    if (!raw) continue
    if (!manifest && raw.manifest) {
      manifest = asObject(raw.manifest)
      continue
    }
    if (typeof raw.data === 'string') chunks.push(base64ToBytes(raw.data))
  }
  if (!manifest) throw new Error('导出流缺少 manifest 首帧')
  const decoded = new Uint8Array(chunks.reduce((sum, chunk) => sum + chunk.length, 0))
  let offset = 0
  for (const chunk of chunks) {
    decoded.set(chunk, offset)
    offset += chunk.length
  }
  const artifacts = asArray(manifest.artifacts)
    .map(asObject)
    .filter((item): item is WireObject => Boolean(item))
  const documents: ExportDocument[] = []
  let cursor = 0
  const decoder = new TextDecoder()
  for (const artifact of artifacts) {
    const size = Math.round(num(artifact.sizeBytes))
    const slice = decoded.subarray(cursor, cursor + size)
    cursor += size
    let mapDocument: MapDocument | undefined
    try {
      const raw = JSON.parse(decoder.decode(slice)) as unknown
      const holder = asObject(raw)
      const doc = holder?.mapDocument ? asObject(holder.mapDocument) : holder
      if (doc) mapDocument = documentFromWire(doc)
    } catch {
      mapDocument = undefined
    }
    documents.push({
      documentId: str(artifact.artifactId),
      formatVersion: str(manifest.formatVersion) || 'v1',
      sha256: str(artifact.sha256) ? base64ToHex(str(artifact.sha256)) : '',
      ...(mapDocument ? { mapDocument } : {})
    })
  }
  return {
    draftId: str(manifest.draftId),
    draftRevision: num(manifest.draftRevision),
    formatVersion: str(manifest.formatVersion) || 'v1',
    documents,
    summary: `${documents.length} 个文档`
  }
}
