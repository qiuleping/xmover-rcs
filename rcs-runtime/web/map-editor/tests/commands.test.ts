import { describe, expect, it } from 'vitest'
import type { MapDocument, MapEdge, MapNode } from '../src/api/contracts'
import { emptyMapDocument } from '../src/model/doc'
import {
  addNodeCommand,
  executeCommand,
  moveNodesCommand,
  newHistory,
  redoCommand,
  removeNodesCommand,
  setStationPointCommand,
  undoCommand,
  upsertEdgeCommand
} from '../src/model/commands'
import { validateDocuments } from '../src/model/validate'

function node(nodeId: string, x: number, y: number): MapNode {
  return {
    nodeId,
    pose: { xM: x, yM: y, headingRad: 0, frameId: 'local' },
    waitingCapacity: 1,
    allowedActions: []
  }
}

function edge(edgeId: string, from: string, to: string): MapEdge {
  return {
    edgeId,
    segmentId: edgeId,
    fromNodeId: from,
    toNodeId: to,
    roadClass: 'MAIN',
    lengthM: 0,
    nominalTravelMs: 0,
    allowedVehicleTypes: [],
    conflictGroupIds: [],
    leftWidthM: 1,
    rightWidthM: 1,
    speedLimitMps: 1,
    travelDirection: 'FORWARD'
  }
}

function baseDoc(): MapDocument {
  return emptyMapDocument('M1', 'F1')
}

/** ME-02：编辑命令成组撤销/重做，删除节点级联删边。 */
describe('编辑命令与撤销重做', () => {
  it('新增节点后可撤销与重做', () => {
    const doc = baseDoc()
    const history = newHistory()
    executeCommand(doc, history, addNodeCommand(node('N1', 1, 2)))
    expect(doc.nodes).toHaveLength(1)
    undoCommand(doc, history)
    expect(doc.nodes).toHaveLength(0)
    redoCommand(doc, history)
    expect(doc.nodes[0].pose.xM).toBe(1)
  })

  it('删除节点同时删除关联边，撤销后全部还原', () => {
    const doc = baseDoc()
    const history = newHistory()
    executeCommand(doc, history, addNodeCommand(node('N1', 0, 0)))
    executeCommand(doc, history, addNodeCommand(node('N2', 5, 0)))
    executeCommand(doc, history, upsertEdgeCommand(null, edge('E1', 'N1', 'N2')))
    executeCommand(doc, history, removeNodesCommand(doc, ['N1']))
    expect(doc.nodes.map((n) => n.nodeId)).toEqual(['N2'])
    expect(doc.edges).toHaveLength(0)
    undoCommand(doc, history)
    expect(doc.nodes).toHaveLength(2)
    expect(doc.edges).toHaveLength(1)
  })

  it('移动节点同步平移边端点并重算长度', () => {
    const doc = baseDoc()
    const history = newHistory()
    executeCommand(doc, history, addNodeCommand(node('N1', 0, 0)))
    executeCommand(doc, history, addNodeCommand(node('N2', 4, 0)))
    const straight = edge('E1', 'N1', 'N2')
    straight.geometryPoints = [
      { xM: 0, yM: 0 },
      { xM: 4, yM: 0 }
    ]
    executeCommand(doc, history, upsertEdgeCommand(null, straight))
    executeCommand(doc, history, moveNodesCommand(doc, ['N2'], 2, 3))
    expect(doc.nodes.find((n) => n.nodeId === 'N2')?.pose).toMatchObject({ xM: 6, yM: 3 })
    const moved = doc.edges[0]
    expect(moved.geometryPoints?.[1]).toEqual({ xM: 6, yM: 3 })
    expect(moved.lengthM).toBeGreaterThan(6)
  })

  it('双击设工位点补节点引用与外部工位映射', () => {
    const doc = baseDoc()
    const history = newHistory()
    executeCommand(doc, history, addNodeCommand(node('N1', 0, 0)))
    executeCommand(doc, history, setStationPointCommand(doc, doc.nodes[0], 'P-01'))
    expect(doc.nodes[0].stationPointId).toBe('P-01')
    expect(doc.nodes[0].purpose).toBe('STATION')
    expect(doc.externalStations[0].externalStationCode).toBe('P-01')
    undoCommand(doc, history)
    expect(doc.nodes[0].stationPointId).toBeUndefined()
    expect(doc.externalStations).toHaveLength(0)
  })
})

/** ME-03：本地结构校验定位到对象与字段。 */
describe('本地结构校验', () => {
  it('识别缺端点、零长边与工位键重复', () => {
    const doc = baseDoc()
    doc.nodes = [node('N1', 0, 0), node('N2', 0, 0)]
    doc.edges = [edge('E1', 'N1', 'MISSING'), edge('E2', 'N1', 'N2')]
    doc.externalStations = [
      { sourceId: 'WMS', externalStationCode: 'P-01', layer: 1, stationPointId: 'N1' },
      { sourceId: 'WMS', externalStationCode: 'P-01', layer: 1, stationPointId: 'N2' }
    ]
    const issues = validateDocuments([doc])
    const codes = issues.map((i) => i.code)
    expect(codes).toContain('EDGE_ENDPOINT_MISSING')
    expect(codes).toContain('EDGE_ZERO_LENGTH')
    expect(codes).toContain('STATION_KEY_DUPLICATED')
    const missing = issues.find((i) => i.code === 'EDGE_ENDPOINT_MISSING')
    expect(missing?.documentId).toBe('M1')
    expect(missing?.objectId).toBe('E1')
    expect(missing?.fieldPath).toBe('fromNodeId/toNodeId')
    expect(missing?.severity).toBe('ERROR')
  })
})
