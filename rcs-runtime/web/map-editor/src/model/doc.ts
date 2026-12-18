import type {
  ConnectionType,
  MapDocument,
  MapEdge,
  MapNode,
  MapRegion,
  MapScene,
  NodePurpose,
  Point2D,
  RegionType,
  RoadClass,
  TravelDirection,
  TurnConstraint
} from '../api/contracts'
import type { Vec2 } from './geometry'
import {
  normalizeZero,
  polylineLengthM,
  sampleGeometry
} from './geometry'

/** 结构化克隆（文档无函数与循环引用，JSON 往返足够且兼容旧浏览器）。 */
export function cloneJson<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T
}

/** 新建空地图文档：五个坐标/归属字段必填，其余集合为空。 */
export function emptyMapDocument(mapId: string, floorId = 'F1', areaId = '', domainId = ''): MapDocument {
  return {
    mapId,
    floorId,
    areaId,
    domainId,
    frameId: 'map-local',
    nodes: [],
    edges: [],
    conflictGroups: [],
    connections: [],
    externalStations: [],
    regions: [],
    scenes: []
  }
}

/** 补齐 D16 扩展集合，避免旧地图文档缺少 regions/scenes 时界面报错。 */
export function normalizeDocument(doc: MapDocument): MapDocument {
  return {
    ...doc,
    nodes: (doc.nodes ?? []).map((n) => ({
      ...n,
      // protojson 会省略 xM=0/yM=0，绘制与命中测试需要明确数值。
      pose: {
        xM: Number.isFinite(n.pose?.xM) ? n.pose.xM : 0,
        yM: Number.isFinite(n.pose?.yM) ? n.pose.yM : 0,
        headingRad: Number.isFinite(n.pose?.headingRad) ? n.pose.headingRad : 0,
        ...(n.pose?.frameId ? { frameId: n.pose.frameId } : {})
      },
      allowedActions: n.allowedActions ?? []
    })),
    edges: (doc.edges ?? []).map((e) => ({
      ...e,
      allowedVehicleTypes: e.allowedVehicleTypes ?? [],
      conflictGroupIds: e.conflictGroupIds ?? []
    })),
    conflictGroups: doc.conflictGroups ?? [],
    connections: (doc.connections ?? []).map((c) => ({
      ...c,
      physicalResourceIds: c.physicalResourceIds ?? [],
      allowedVehicleTypes: c.allowedVehicleTypes ?? []
    })),
    externalStations: doc.externalStations ?? [],
    regions: doc.regions ?? [],
    scenes: doc.scenes ?? []
  }
}

/** 节点 ID 索引，渲染、命中测试与几何计算共用。 */
export function nodeIndex(doc: MapDocument): Map<string, MapNode> {
  const map = new Map<string, MapNode>()
  for (const n of doc.nodes) map.set(n.nodeId, n)
  return map
}

/** 节点世界坐标。 */
export function nodePoint(node: MapNode): Vec2 {
  return { x: node.pose.xM, y: node.pose.yM }
}

/**
 * 边的控制点（2 点直线 / 4 点三次贝塞尔）。
 * 优先使用 edge.geometryPoints；旧数据只有端点时用节点位置补全。
 */
export function edgeControlPoints(edge: MapEdge, nodes: Map<string, MapNode>): Vec2[] | null {
  const from = nodes.get(edge.fromNodeId)
  const to = nodes.get(edge.toNodeId)
  if (!from || !to) return null
  const points = edge.geometryPoints
  if (points && points.length === 4) {
    return points.map((p) => ({ x: p.xM, y: p.yM }))
  }
  if (points && points.length >= 2) {
    const first = { x: points[0].xM, y: points[0].yM }
    const last = { x: points[points.length - 1].xM, y: points[points.length - 1].yM }
    // 端点与节点不一致时以节点为准（节点拖动后必须先同步几何）。
    return [first, last]
  }
  return [nodePoint(from), nodePoint(to)]
}

/** 边的离散折线（曲线按固定采样，长度用于界面展示，提交后由服务端重算）。 */
export function edgePolyline(edge: MapEdge, nodes: Map<string, MapNode>, samples = 32): Vec2[] {
  const control = edgeControlPoints(edge, nodes)
  if (!control) return []
  return sampleGeometry(control, samples)
}

/** 路段长度（米），曲线按折线近似。 */
export function edgeLengthM(edge: MapEdge, nodes: Map<string, MapNode>): number {
  return normalizeZero(polylineLengthM(edgePolyline(edge, nodes, 48)))
}

/** 稳定路段键：优先 segmentId，旧数据退化为 edgeId。 */
export function segmentKey(edge: MapEdge): string {
  return edge.segmentId || edge.edgeId
}

/**
 * 每个路段只取一条代表边用于绘制，避免正反向边重复叠线。
 * 优先 FORWARD 方向的边，其次按 edgeId 排序取第一条，保证渲染稳定。
 */
export function segmentRepresentatives(doc: MapDocument): Array<{ segmentId: string; edge: MapEdge }> {
  const groups = new Map<string, MapEdge[]>()
  for (const e of doc.edges) {
    const key = segmentKey(e)
    const list = groups.get(key) ?? []
    list.push(e)
    groups.set(key, list)
  }
  const out: Array<{ segmentId: string; edge: MapEdge }> = []
  for (const [segmentId, edges] of groups) {
    const preferred =
      edges.find((e) => e.travelDirection === 'FORWARD') ??
      edges.find((e) => e.travelDirection === 'BIDIRECTIONAL') ??
      edges.slice().sort((a, b) => a.edgeId.localeCompare(b.edgeId))[0]
    out.push({ segmentId, edge: preferred })
  }
  return out.sort((a, b) => a.segmentId.localeCompare(b.segmentId))
}

/** 由节点位置与可选的弯度点构造边几何（直线 2 点；曲线 4 点）。 */
export function buildEdgeGeometry(from: Vec2, to: Vec2, bulge?: Vec2 | null): Point2D[] {
  if (!bulge) return [toPoint(from), toPoint(to)]
  const c1 = {
    x: from.x + (2 / 3) * (bulge.x - from.x),
    y: from.y + (2 / 3) * (bulge.y - from.y)
  }
  const c2 = {
    x: to.x + (2 / 3) * (bulge.x - to.x),
    y: to.y + (2 / 3) * (bulge.y - to.y)
  }
  return [toPoint(from), toPoint(c1), toPoint(c2), toPoint(to)]
}

/** 世界坐标转契约坐标点。 */
export function toPoint(p: Vec2): Point2D {
  return { xM: Number(p.x.toFixed(3)), yM: Number(p.y.toFixed(3)) }
}

/** 契约坐标点转世界坐标。 */
export function fromPoint(p: Point2D): Vec2 {
  return { x: p.xM, y: p.yM }
}

/** 生成未被占用的稳定 ID（删除后不重用由服务端保证，本地只保证当前文档唯一）。 */
export function nextId(prefix: string, existing: Iterable<string>): string {
  const used = new Set(existing)
  let n = 1
  while (used.has(`${prefix}${n}`)) n++
  return `${prefix}${n}`
}

/** 节点已绑定工位时，找到外部工位映射（属性面板与画布标签展示）。 */
export function stationBindingFor(doc: MapDocument, nodeId: string) {
  return doc.externalStations.find((s) => s.stationPointId === nodeId)
}

/** 工位选择键：同一外部站码可按业务层分别登记，键必须包含层。 */
export function stationFocusId(mapId: string, station: { sourceId: string; externalStationCode: string; layer: number }): string {
  return `${mapId}|${station.sourceId}|${station.externalStationCode}|${station.layer}`
}

export interface SelectOption<T extends string> {
  value: T
  label: string
}

export const NODE_PURPOSE_OPTIONS: Array<SelectOption<NodePurpose>> = [
  { value: 'TRANSIT', label: '通过点' },
  { value: 'STATION', label: '工位点' },
  { value: 'PARKING', label: '候车位' },
  { value: 'CHARGING', label: '充电点' },
  { value: 'DOCK', label: '对接点' },
  { value: 'ON_RAMP', label: '上轨点' },
  { value: 'WAIT', label: '等待点' },
  { value: 'NODE_PURPOSE_UNSPECIFIED', label: '未指定' }
]

export const TURN_CONSTRAINT_OPTIONS: Array<SelectOption<TurnConstraint>> = [
  { value: 'FREE', label: '自由转向' },
  { value: 'NO_SPIN', label: '禁止原地旋转' },
  { value: 'NO_U_TURN', label: '禁止掉头' },
  { value: 'TURN_CONSTRAINT_UNSPECIFIED', label: '未指定' }
]

export const ROAD_CLASS_OPTIONS: Array<SelectOption<RoadClass>> = [
  { value: 'MAIN', label: '主干 MAIN' },
  { value: 'BRANCH', label: '支线 BRANCH' },
  { value: 'ROAD_CLASS_UNSPECIFIED', label: '未指定' }
]

export const TRAVEL_DIRECTION_OPTIONS: Array<SelectOption<TravelDirection>> = [
  { value: 'FORWARD', label: '前进' },
  { value: 'BACKWARD', label: '倒车' },
  { value: 'BIDIRECTIONAL', label: '双向' },
  { value: 'TRAVEL_DIRECTION_UNSPECIFIED', label: '未指定' }
]

export const REGION_TYPE_OPTIONS: Array<SelectOption<RegionType>> = [
  { value: 'STORAGE', label: '库区' },
  { value: 'SPEED_LIMIT', label: '限速区' },
  { value: 'NO_ENTRY', label: '禁行区' },
  { value: 'ON_RAMP_ACCESS', label: '上轨接入区' },
  { value: 'DISPLAY', label: '展示区' },
  { value: 'REGION_TYPE_UNSPECIFIED', label: '未指定' }
]

export const CONNECTION_TYPE_OPTIONS: Array<SelectOption<ConnectionType>> = [
  { value: 'LIFT', label: '电梯（跨层）' },
  { value: 'FLAT', label: '平层（跨图）' },
  { value: 'SHARED_CORRIDOR', label: '共享通道' },
  { value: 'CONNECTION_TYPE_UNSPECIFIED', label: '未指定' }
]

/** 区域多边形的中心点，用于区域标签与选中提示。 */
export function regionLabelPoint(region: MapRegion): Vec2 {
  if (region.polygon.length === 0) return { x: 0, y: 0 }
  let sx = 0
  let sy = 0
  for (const p of region.polygon) {
    sx += p.xM
    sy += p.yM
  }
  return { x: sx / region.polygon.length, y: sy / region.polygon.length }
}

/** 场景入口节点的角色描述（校验面板与场景属性展示）。 */
export function sceneEntrySummary(scene: MapScene): string {
  if (scene.entryPoints.length === 0) return '未配置入口'
  return scene.entryPoints.map((e) => `${e.mapId}/${e.nodeId}`).join('、')
}
