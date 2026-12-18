import type { Issue, MapDocument, Severity } from '../api/contracts'
import { edgeLengthM, nodeIndex, segmentKey } from './doc'

const SEVERITY_ORDER: Record<string, number> = { ERROR: 0, WARNING: 1, INFO: 2 }

function issue(
  severity: Severity,
  code: string,
  documentId: string,
  objectId: string,
  fieldPath: string,
  message: string
): Issue {
  return { severity, code, documentId, objectId, fieldPath, message, subject: objectId }
}

/**
 * 本地结构校验（与 rcs-map 编译校验同口径的轻量版本，供离线编辑与模拟接口使用）。
 * 服务端校验是发布前的权威结论；这里只覆盖 18 设计 §4.2 的结构/引用/工位类别，
 * 车型扫掠、真实物理容量与坐标标定误差必须由服务端校验给出。
 */
export function validateDocuments(documents: MapDocument[]): Issue[] {
  const issues: Issue[] = []
  const allNodeKeys = new Set<string>()
  for (const doc of documents) {
    for (const n of doc.nodes) allNodeKeys.add(`${doc.mapId}/${n.nodeId}`)
  }

  for (const doc of documents) {
    const docId = doc.mapId
    const nodes = nodeIndex(doc)

    // 节点：重复 ID、工位引用闭环、孤立点提示。
    const seenNodes = new Set<string>()
    for (const node of doc.nodes) {
      if (seenNodes.has(node.nodeId)) {
        issues.push(issue('ERROR', 'NODE_ID_DUPLICATED', docId, node.nodeId, 'nodeId', `节点 ID 重复：${node.nodeId}`))
      }
      seenNodes.add(node.nodeId)
      if (node.stationPointId && !doc.externalStations.some((s) => s.stationPointId === node.stationPointId)) {
        issues.push(
          issue('WARNING', 'STATION_NOT_REGISTERED', docId, node.nodeId, 'stationPointId',
            `节点 ${node.nodeId} 引用工位点 ${node.stationPointId}，但未登记外部工位映射`)
        )
      }
      if (node.purpose === 'STATION' && node.waitingCapacity === 0) {
        issues.push(
          issue('WARNING', 'STATION_NO_CAPACITY', docId, node.nodeId, 'waitingCapacity',
            `工位节点 ${node.nodeId} 的等待容量为 0，车辆无法排队`)
        )
      }
      if (!doc.edges.some((e) => e.fromNodeId === node.nodeId || e.toNodeId === node.nodeId)) {
        issues.push(issue('INFO', 'NODE_ISOLATED', docId, node.nodeId, 'nodeId', `节点 ${node.nodeId} 未连接任何边`))
      }
      if (
        node.allowedHeadingRad !== undefined &&
        node.allowedHeadingRad !== null &&
        (!Number.isFinite(node.allowedHeadingRad) || Math.abs(node.allowedHeadingRad) > Math.PI * 2)
      ) {
        issues.push(
          issue('WARNING', 'HEADING_OUT_OF_RANGE', docId, node.nodeId, 'allowedHeadingRad',
            `节点 ${node.nodeId} 的允许车头方向超出 ±2π`)
        )
      }
    }

    // 边：端点、零长、曲线参数、宽度、限速、冲突组引用与方向。
    const seenEdges = new Set<string>()
    const segments = new Map<string, string[]>()
    for (const edge of doc.edges) {
      if (seenEdges.has(edge.edgeId)) {
        issues.push(issue('ERROR', 'EDGE_ID_DUPLICATED', docId, edge.edgeId, 'edgeId', `边 ID 重复：${edge.edgeId}`))
      }
      seenEdges.add(edge.edgeId)
      if (!nodes.has(edge.fromNodeId) || !nodes.has(edge.toNodeId)) {
        issues.push(
          issue('ERROR', 'EDGE_ENDPOINT_MISSING', docId, edge.edgeId, 'fromNodeId/toNodeId',
            `边 ${edge.edgeId} 的端点不存在（${edge.fromNodeId} → ${edge.toNodeId}）`)
        )
        continue
      }
      if (edge.fromNodeId === edge.toNodeId) {
        issues.push(issue('ERROR', 'EDGE_SELF_LOOP', docId, edge.edgeId, 'toNodeId', `边 ${edge.edgeId} 首末节点相同`))
      }
      const length = edgeLengthM(edge, nodes)
      if (length <= 0.01) {
        issues.push(issue('ERROR', 'EDGE_ZERO_LENGTH', docId, edge.edgeId, 'lengthM', `边 ${edge.edgeId} 长度为 0`))
      }
      if (edge.geometryPoints && edge.geometryPoints.length !== 2 && edge.geometryPoints.length !== 4) {
        issues.push(
          issue('ERROR', 'EDGE_GEOMETRY_INVALID', docId, edge.edgeId, 'geometryPoints',
            `边 ${edge.edgeId} 的控制点数量应为 2（直线）或 4（三次贝塞尔）`)
        )
      }
      if ((edge.leftWidthM ?? 0) < 0 || (edge.rightWidthM ?? 0) < 0) {
        issues.push(issue('ERROR', 'EDGE_WIDTH_NEGATIVE', docId, edge.edgeId, 'leftWidthM/rightWidthM', `边 ${edge.edgeId} 的可行宽度为负`))
      }
      if (edge.speedLimitMps !== undefined && edge.speedLimitMps <= 0) {
        issues.push(issue('ERROR', 'EDGE_SPEED_INVALID', docId, edge.edgeId, 'speedLimitMps', `边 ${edge.edgeId} 的限速必须大于 0`))
      }
      for (const groupId of edge.conflictGroupIds) {
        if (!doc.conflictGroups.some((g) => g.conflictGroupId === groupId)) {
          issues.push(
            issue('ERROR', 'EDGE_CONFLICT_GROUP_MISSING', docId, edge.edgeId, 'conflictGroupIds',
              `边 ${edge.edgeId} 引用不存在的冲突组 ${groupId}`)
          )
        }
      }
      const key = segmentKey(edge)
      segments.set(key, [...(segments.get(key) ?? []), edge.edgeId])
    }
    for (const [segmentId, edgeIds] of segments) {
      if (edgeIds.length > 2) {
        issues.push(
          issue('WARNING', 'SEGMENT_TOO_MANY_EDGES', docId, segmentId, 'segmentId',
            `路段 ${segmentId} 关联了 ${edgeIds.length} 条有向边，正常应为 1 或 2 条`)
        )
      }
    }

    // 冲突组：容量与物理资源。
    const seenGroups = new Set<string>()
    for (const group of doc.conflictGroups) {
      if (seenGroups.has(group.conflictGroupId)) {
        issues.push(
          issue('ERROR', 'CONFLICT_GROUP_DUPLICATED', docId, group.conflictGroupId, 'conflictGroupId',
            `冲突组 ID 重复：${group.conflictGroupId}`)
        )
      }
      seenGroups.add(group.conflictGroupId)
      if (!group.physicalResourceId) {
        issues.push(
          issue('ERROR', 'CONFLICT_RESOURCE_MISSING', docId, group.conflictGroupId, 'physicalResourceId',
            `冲突组 ${group.conflictGroupId} 未绑定物理资源`)
        )
      }
      if (group.capacity === 0) {
        issues.push(
          issue('ERROR', 'CONFLICT_CAPACITY_ZERO', docId, group.conflictGroupId, 'capacity',
            `冲突组 ${group.conflictGroupId} 容量为 0`)
        )
      }
    }

    // 外部工位：唯一键、层语义、节点引用。
    const seenStations = new Set<string>()
    for (const station of doc.externalStations) {
      const key = `${station.sourceId}|${station.externalStationCode}|${station.layer}`
      if (seenStations.has(key)) {
        issues.push(
          issue('ERROR', 'STATION_KEY_DUPLICATED', docId, station.externalStationCode, 'sourceId/externalStationCode/layer',
            `工位键重复：${key}`)
        )
      }
      seenStations.add(key)
      if (station.layer < 1) {
        issues.push(
          issue('WARNING', 'STATION_LAYER_INVALID', docId, station.externalStationCode, 'layer',
            `工位 ${station.externalStationCode} 的业务层应 ≥ 1（物理楼层用 floorId）`)
        )
      }
      if (station.stationPointId && !doc.nodes.some((n) => n.stationPointId === station.stationPointId)) {
        issues.push(
          issue('ERROR', 'STATION_POINT_MISSING', docId, station.externalStationCode, 'stationPointId',
            `工位 ${station.externalStationCode} 指向的工位点 ${station.stationPointId} 没有对应节点`)
        )
      }
    }

    // 跨层／跨图连接：两侧节点、等待点、物理资源与设施。
    const seenConnections = new Set<string>()
    for (const conn of doc.connections) {
      if (seenConnections.has(conn.connectionId)) {
        issues.push(
          issue('ERROR', 'CONNECTION_DUPLICATED', docId, conn.connectionId, 'connectionId', `连接 ID 重复：${conn.connectionId}`)
        )
      }
      seenConnections.add(conn.connectionId)
      if (!allNodeKeys.has(`${conn.fromMapId}/${conn.fromNodeId}`)) {
        issues.push(
          issue('ERROR', 'CONNECTION_FROM_MISSING', docId, conn.connectionId, 'fromMapId/fromNodeId',
            `连接 ${conn.connectionId} 的源节点不存在：${conn.fromMapId}/${conn.fromNodeId}`)
        )
      }
      if (!allNodeKeys.has(`${conn.toMapId}/${conn.toNodeId}`)) {
        issues.push(
          issue('ERROR', 'CONNECTION_TO_MISSING', docId, conn.connectionId, 'toMapId/toNodeId',
            `连接 ${conn.connectionId} 的目标节点不存在：${conn.toMapId}/${conn.toNodeId}`)
        )
      }
      if (conn.connectionType === 'LIFT') {
        if (!conn.fromWaitNodeId) {
          issues.push(
            issue('ERROR', 'LIFT_WAIT_MISSING', docId, conn.connectionId, 'fromWaitNodeId',
              `电梯连接 ${conn.connectionId} 缺少进梯等待点`)
          )
        }
        if (!conn.toWaitNodeId) {
          issues.push(
            issue('ERROR', 'LIFT_WAIT_MISSING', docId, conn.connectionId, 'toWaitNodeId',
              `电梯连接 ${conn.connectionId} 缺少出梯目标等待点`)
          )
        }
      }
      if (conn.physicalResourceIds.length === 0) {
        issues.push(
          issue('WARNING', 'CONNECTION_RESOURCE_MISSING', docId, conn.connectionId, 'physicalResourceIds',
            `连接 ${conn.connectionId} 未登记物理资源，跨域容量无法统一记账`)
        )
      }
    }

    // 区域与场景。
    const seenRegions = new Set<string>()
    for (const region of doc.regions ?? []) {
      if (seenRegions.has(region.regionId)) {
        issues.push(issue('ERROR', 'REGION_DUPLICATED', docId, region.regionId, 'regionId', `区域 ID 重复：${region.regionId}`))
      }
      seenRegions.add(region.regionId)
      if (region.polygon.length < 3) {
        issues.push(
          issue('ERROR', 'REGION_POLYGON_INVALID', docId, region.regionId, 'polygon', `区域 ${region.regionId} 至少需要 3 个顶点`)
        )
      }
      if (region.regionType === 'SPEED_LIMIT' && !region.speedLimitMps) {
        issues.push(
          issue('WARNING', 'REGION_SPEED_MISSING', docId, region.regionId, 'speedLimitMps',
            `限速区 ${region.regionId} 未填写限速值`)
        )
      }
    }
    for (const scene of doc.scenes ?? []) {
      if (scene.allowedVehicleTypes.length === 0) {
        issues.push(
          issue('WARNING', 'SCENE_VEHICLE_MISSING', docId, scene.sceneId, 'allowedVehicleTypes',
            `场景 ${scene.sceneId} 未配置允许车型`)
        )
      }
      for (let i = 0; i < scene.entryPoints.length; i++) {
        const entry = scene.entryPoints[i]
        if (!allNodeKeys.has(`${entry.mapId}/${entry.nodeId}`)) {
          issues.push(
            issue('ERROR', 'SCENE_ENTRY_MISSING', docId, scene.sceneId, `entryPoints[${i}]`,
              `场景 ${scene.sceneId} 的入口 ${entry.mapId}/${entry.nodeId} 不存在`)
          )
        }
      }
      if (scene.entryPoints.length === 0) {
        issues.push(
          issue('ERROR', 'SCENE_ENTRY_EMPTY', docId, scene.sceneId, 'entryPoints',
            `场景 ${scene.sceneId} 未配置入口，无法检查必需工位可达性`)
        )
      }
    }
  }

  return issues.sort((a, b) => {
    const sa = SEVERITY_ORDER[a.severity ?? 'INFO'] ?? 3
    const sb = SEVERITY_ORDER[b.severity ?? 'INFO'] ?? 3
    if (sa !== sb) return sa - sb
    return `${a.documentId}/${a.objectId}`.localeCompare(`${b.documentId}/${b.objectId}`)
  })
}
