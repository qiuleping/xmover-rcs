import type {
  ConflictGroup,
  ExternalStationBinding,
  MapConnection,
  MapDocument,
  MapEdge,
  MapNode,
  MapRegion,
  MapScene,
  Point2D
} from '../api/contracts'
import { cloneJson, edgeControlPoints, nodeIndex } from './doc'
import type { Vec2 } from './geometry'
import { polylineLengthM, sampleGeometry } from './geometry'

/**
 * 编辑命令模型：一次用户确认对应一条命令，命令由若干原子变更组成，
 * 每条变更自带逆操作，撤销/重做时按相反顺序执行，保证引用整体还原。
 */
export interface DocChange {
  label: string
  apply: (doc: MapDocument) => void
  revert: (doc: MapDocument) => void
}

export interface EditCommand {
  id: string
  label: string
  changes: DocChange[]
}

/** 每个文档一份撤销/重做栈（切图后仍可回到原图恢复）。 */
export interface HistoryState {
  undo: EditCommand[]
  redo: EditCommand[]
}

let commandSeq = 1

/** 新建空历史。 */
export function newHistory(): HistoryState {
  return { undo: [], redo: [] }
}

/**
 * 通用集合变更：before/after 均保存快照，避免撤销后对象被后续编辑污染。
 * 单条命令内的多次变更按数组顺序应用、逆序回退。
 */
function listChange<T>(
  listOf: (doc: MapDocument) => T[],
  keyOf: (item: T) => string,
  before: T | null,
  after: T | null,
  label: string
): DocChange {
  const seed = (after ?? before) as T
  const key = keyOf(seed)
  const beforeSnapshot = before ? cloneJson(before) : null
  const afterSnapshot = after ? cloneJson(after) : null
  return {
    label,
    apply(doc) {
      const list = listOf(doc)
      const idx = list.findIndex((item) => keyOf(item) === key)
      if (afterSnapshot) {
        if (idx >= 0) list[idx] = cloneJson(afterSnapshot)
        else list.push(cloneJson(afterSnapshot))
      } else if (idx >= 0) {
        list.splice(idx, 1)
      }
    },
    revert(doc) {
      const list = listOf(doc)
      const idx = list.findIndex((item) => keyOf(item) === key)
      if (beforeSnapshot) {
        if (idx >= 0) list[idx] = cloneJson(beforeSnapshot)
        else list.push(cloneJson(beforeSnapshot))
      } else if (idx >= 0) {
        list.splice(idx, 1)
      }
    }
  }
}

function makeCommand(label: string, changes: DocChange[]): EditCommand {
  return { id: `cmd-${commandSeq++}`, label, changes }
}

/** 执行命令并压入撤销栈（新命令清空重做栈，最多保留 200 条）。 */
export function executeCommand(doc: MapDocument, history: HistoryState, command: EditCommand): void {
  for (const change of command.changes) change.apply(doc)
  history.undo.push(command)
  if (history.undo.length > 200) history.undo.shift()
  history.redo.length = 0
}

/** 撤销最近一条命令；返回被撤销的命令用于状态提示。 */
export function undoCommand(doc: MapDocument, history: HistoryState): EditCommand | null {
  const command = history.undo.pop()
  if (!command) return null
  for (let i = command.changes.length - 1; i >= 0; i--) command.changes[i].revert(doc)
  history.redo.push(command)
  return command
}

/** 重做最近撤销的命令。 */
export function redoCommand(doc: MapDocument, history: HistoryState): EditCommand | null {
  const command = history.redo.pop()
  if (!command) return null
  for (const change of command.changes) change.apply(doc)
  history.undo.push(command)
  return command
}

/** 新增节点命令。 */
export function addNodeCommand(node: MapNode): EditCommand {
  return makeCommand(`新增节点 ${node.nodeId}`, [
    listChange(
      (doc) => doc.nodes,
      (n) => n.nodeId,
      null,
      node,
      `新增节点 ${node.nodeId}`
    )
  ])
}

/** 修改节点属性命令（整对象替换，表单一次确认一条命令）。 */
export function updateNodeCommand(before: MapNode, after: MapNode): EditCommand {
  return makeCommand(`修改节点 ${after.nodeId}`, [
    listChange(
      (doc) => doc.nodes,
      (n) => n.nodeId,
      before,
      after,
      `修改节点 ${after.nodeId}`
    )
  ])
}

/** 删除节点：同时删除关联边，避免留下无端点边（画布与属性面板共用）。 */
export function removeNodesCommand(doc: MapDocument, nodeIds: string[]): EditCommand {
  const ids = new Set(nodeIds)
  const removedNodes = doc.nodes.filter((n) => ids.has(n.nodeId))
  const removedEdges = doc.edges.filter((e) => ids.has(e.fromNodeId) || ids.has(e.toNodeId))
  const changes: DocChange[] = []
  for (const edge of removedEdges) {
    changes.push(
      listChange(
        (d) => d.edges,
        (e) => e.edgeId,
        edge,
        null,
        `删除关联边 ${edge.edgeId}`
      )
    )
  }
  for (const node of removedNodes) {
    changes.push(
      listChange(
        (d) => d.nodes,
        (n) => n.nodeId,
        node,
        null,
        `删除节点 ${node.nodeId}`
      )
    )
  }
  return makeCommand(`删除 ${removedNodes.length} 个节点与 ${removedEdges.length} 条边`, changes)
}

/** 将边的首/末控制点跟随节点位移，控制点本身不动。 */
function shiftedGeometry(edge: MapEdge, delta: Map<string, Vec2>): Point2D[] | undefined {
  if (!edge.geometryPoints || edge.geometryPoints.length < 2) return undefined
  const points = edge.geometryPoints.map((p) => ({ ...p }))
  const fromDelta = delta.get(edge.fromNodeId)
  const toDelta = delta.get(edge.toNodeId)
  if (fromDelta) {
    points[0].xM = Number((points[0].xM + fromDelta.x).toFixed(3))
    points[0].yM = Number((points[0].yM + fromDelta.y).toFixed(3))
  }
  if (toDelta) {
    const last = points.length - 1
    points[last].xM = Number((points[last].xM + toDelta.x).toFixed(3))
    points[last].yM = Number((points[last].yM + toDelta.y).toFixed(3))
  }
  return points
}

/** 批量移动节点：同时平移边端点并重算展示长度（提交后由服务端重算）。 */
export function moveNodesCommand(
  doc: MapDocument,
  nodeIds: string[],
  deltaX: number,
  deltaY: number
): EditCommand {
  const ids = new Set(nodeIds)
  const delta = new Map<string, Vec2>()
  const changes: DocChange[] = []
  for (const node of doc.nodes) {
    if (!ids.has(node.nodeId)) continue
    const before = cloneJson(node)
    const after = cloneJson(node)
    after.pose.xM = Number((after.pose.xM + deltaX).toFixed(3))
    after.pose.yM = Number((after.pose.yM + deltaY).toFixed(3))
    delta.set(node.nodeId, { x: deltaX, y: deltaY })
    changes.push(
      listChange(
        (d) => d.nodes,
        (n) => n.nodeId,
        before,
        after,
        `移动节点 ${node.nodeId}`
      )
    )
  }
  // 关联边的几何与长度同步更新（仅处理当前文档内的边）。
  for (const edge of doc.edges) {
    if (!delta.has(edge.fromNodeId) && !delta.has(edge.toNodeId)) continue
    const before = cloneJson(edge)
    const after = cloneJson(edge)
    const geometry = shiftedGeometry(edge, delta)
    if (geometry) after.geometryPoints = geometry
    const control = edgeControlPoints(after, nodeIndexAfterMove(doc, delta))
    if (control) after.lengthM = Number(polylineLengthM(sampleGeometry(control, 48)).toFixed(3))
    changes.push(
      listChange(
        (d) => d.edges,
        (e) => e.edgeId,
        before,
        after,
        `同步边 ${edge.edgeId}`
      )
    )
  }
  return makeCommand(`移动 ${ids.size} 个节点`, changes)
}

/** 构造移动后的节点索引，仅用于重算边长（不写入文档）。 */
function nodeIndexAfterMove(doc: MapDocument, delta: Map<string, Vec2>) {
  const index = nodeIndex(doc)
  for (const [nodeId, d] of delta) {
    const node = index.get(nodeId)
    if (!node) continue
    index.set(nodeId, {
      ...node,
      pose: { ...node.pose, xM: node.pose.xM + d.x, yM: node.pose.yM + d.y }
    })
  }
  return index
}

/** 新增或修改边（同一 helper，便于拉直、改控制点复用）。 */
export function upsertEdgeCommand(before: MapEdge | null, after: MapEdge): EditCommand {
  return makeCommand(`${before ? '修改' : '新增'}边 ${after.edgeId}`, [
    listChange(
      (doc) => doc.edges,
      (e) => e.edgeId,
      before,
      after,
      `保存边 ${after.edgeId}`
    )
  ])
}

/** 删除边。 */
export function removeEdgesCommand(doc: MapDocument, edgeIds: string[]): EditCommand {
  const ids = new Set(edgeIds)
  const changes = doc.edges
    .filter((e) => ids.has(e.edgeId))
    .map((edge) =>
      listChange(
        (d) => d.edges,
        (e) => e.edgeId,
        edge,
        null,
        `删除边 ${edge.edgeId}`
      )
    )
  return makeCommand(`删除 ${ids.size} 条边`, changes)
}

/** 冲突组新增/修改。 */
export function upsertGroupCommand(before: ConflictGroup | null, after: ConflictGroup): EditCommand {
  return makeCommand(`${before ? '修改' : '新增'}冲突组 ${after.conflictGroupId}`, [
    listChange(
      (doc) => doc.conflictGroups,
      (g) => g.conflictGroupId,
      before,
      after,
      `保存冲突组 ${after.conflictGroupId}`
    )
  ])
}

/** 冲突组删除。 */
export function removeGroupCommand(doc: MapDocument, groupId: string): EditCommand {
  const group = doc.conflictGroups.find((g) => g.conflictGroupId === groupId)
  if (!group) return makeCommand('删除冲突组', [])
  return makeCommand(`删除冲突组 ${groupId}`, [
    listChange(
      (d) => d.conflictGroups,
      (g) => g.conflictGroupId,
      group,
      null,
      `删除冲突组 ${groupId}`
    )
  ])
}

/** 工位映射新增/修改（外部工位按 sourceId + externalStationCode + layer 唯一）。 */
export function upsertStationCommand(
  before: ExternalStationBinding | null,
  after: ExternalStationBinding
): EditCommand {
  return makeCommand(`${before ? '修改' : '新增'}工位 ${after.externalStationCode}`, [
    listChange(
      (doc) => doc.externalStations,
      (s) => `${s.sourceId}|${s.externalStationCode}|${s.layer}`,
      before,
      after,
      `保存工位 ${after.externalStationCode}`
    )
  ])
}

/** 工位映射删除。 */
export function removeStationCommand(_doc: MapDocument, station: ExternalStationBinding): EditCommand {
  return makeCommand(`删除工位 ${station.externalStationCode}`, [
    listChange(
      (d) => d.externalStations,
      (s) => `${s.sourceId}|${s.externalStationCode}|${s.layer}`,
      station,
      null,
      `删除工位 ${station.externalStationCode}`
    )
  ])
}

/** 区域新增/修改。 */
export function upsertRegionCommand(before: MapRegion | null, after: MapRegion): EditCommand {
  return makeCommand(`${before ? '修改' : '新增'}区域 ${after.regionId}`, [
    listChange(
      (doc) => doc.regions ?? [],
      (r) => r.regionId,
      before,
      after,
      `保存区域 ${after.regionId}`
    )
  ])
}

/** 区域删除。 */
export function removeRegionCommand(doc: MapDocument, regionId: string): EditCommand {
  const region = (doc.regions ?? []).find((r) => r.regionId === regionId)
  if (!region) return makeCommand('删除区域', [])
  return makeCommand(`删除区域 ${regionId}`, [
    listChange(
      (d) => d.regions ?? [],
      (r) => r.regionId,
      region,
      null,
      `删除区域 ${regionId}`
    )
  ])
}

/** 跨图／跨层连接新增/修改。 */
export function upsertConnectionCommand(
  before: MapConnection | null,
  after: MapConnection
): EditCommand {
  return makeCommand(`${before ? '修改' : '新增'}连接 ${after.connectionId}`, [
    listChange(
      (doc) => doc.connections,
      (c) => c.connectionId,
      before,
      after,
      `保存连接 ${after.connectionId}`
    )
  ])
}

/** 连接删除。 */
export function removeConnectionCommand(doc: MapDocument, connectionId: string): EditCommand {
  const conn = doc.connections.find((c) => c.connectionId === connectionId)
  if (!conn) return makeCommand('删除连接', [])
  return makeCommand(`删除连接 ${connectionId}`, [
    listChange(
      (d) => d.connections,
      (c) => c.connectionId,
      conn,
      null,
      `删除连接 ${connectionId}`
    )
  ])
}

/** 场景新增/修改。 */
export function upsertSceneCommand(before: MapScene | null, after: MapScene): EditCommand {
  return makeCommand(`${before ? '修改' : '新增'}场景 ${after.sceneId}`, [
    listChange(
      (doc) => doc.scenes ?? [],
      (s) => s.sceneId,
      before,
      after,
      `保存场景 ${after.sceneId}`
    )
  ])
}

/** 场景删除。 */
export function removeSceneCommand(doc: MapDocument, sceneId: string): EditCommand {
  const scene = (doc.scenes ?? []).find((s) => s.sceneId === sceneId)
  if (!scene) return makeCommand('删除场景', [])
  return makeCommand(`删除场景 ${sceneId}`, [
    listChange(
      (d) => d.scenes ?? [],
      (s) => s.sceneId,
      scene,
      null,
      `删除场景 ${sceneId}`
    )
  ])
}

/**
 * 双击节点设工位点：节点补 stationPointId，同时补一条外部工位映射。
 * 已有映射时不重复添加，只更新节点引用。
 */
export function setStationPointCommand(
  doc: MapDocument,
  node: MapNode,
  stationPointId: string
): EditCommand {
  const afterNode = cloneJson(node)
  afterNode.stationPointId = stationPointId
  afterNode.purpose = 'STATION'
  const changes: DocChange[] = [
    listChange(
      (d) => d.nodes,
      (n) => n.nodeId,
      node,
      afterNode,
      `设工位点 ${node.nodeId}`
    )
  ]
  const existing = doc.externalStations.find((s) => s.stationPointId === stationPointId)
  if (!existing) {
    const binding: ExternalStationBinding = {
      sourceId: doc.mapId,
      externalStationCode: stationPointId,
      layer: 1,
      stationPointId
    }
    changes.push(
      listChange(
        (d) => d.externalStations,
        (s) => `${s.sourceId}|${s.externalStationCode}|${s.layer}`,
        null,
        binding,
        `补工位映射 ${stationPointId}`
      )
    )
  }
  return makeCommand(`设工位点 ${stationPointId}`, changes)
}
