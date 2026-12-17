import { describe, expect, it } from 'vitest'
import {
  cubicAt,
  distanceToPolyline,
  fitViewport,
  pointInPolygon,
  quadraticToCubic,
  sampleGeometry,
  screenToWorld,
  snapPoint,
  worldToScreen,
  zoomAt
} from '../src/model/geometry'
import { buildEdgeGeometry, edgeLengthM, nodeIndex } from '../src/model/doc'
import type { MapDocument, MapEdge } from '../src/api/contracts'

/** ME-02：画布旋转/缩放后世界坐标与屏幕坐标必须互逆，测距与吸附稳定。 */
describe('几何与视口', () => {
  it('屏幕/世界坐标互逆，缩放锚点不动', () => {
    const view = { scale: 37.5, offsetX: 120, offsetY: -40 }
    const world = { x: 3.25, y: -1.5 }
    const screen = worldToScreen(world, view)
    const back = screenToWorld(screen, view)
    expect(back.x).toBeCloseTo(world.x, 6)
    expect(back.y).toBeCloseTo(world.y, 6)

    const anchor = { x: 200, y: 150 }
    const before = screenToWorld(anchor, view)
    const zoomed = zoomAt(view, 1.8, anchor)
    const after = screenToWorld(anchor, zoomed)
    expect(after.x).toBeCloseTo(before.x, 6)
    expect(after.y).toBeCloseTo(before.y, 6)
  })

  it('网格吸附按步长取整', () => {
    expect(snapPoint({ x: 1.26, y: -0.74 }, 0.5)).toEqual({ x: 1.5, y: -0.5 })
    expect(snapPoint({ x: 1.26, y: -0.74 }, 0)).toEqual({ x: 1.26, y: -0.74 })
  })

  it('适配视口让要素居中且不越界', () => {
    const view = fitViewport(
      [
        { x: 0, y: 0 },
        { x: 10, y: 0 },
        { x: 10, y: 4 }
      ],
      800,
      400,
      40
    )
    const center = worldToScreen({ x: 5, y: 2 }, view)
    expect(center.x).toBeCloseTo(400, 0)
    expect(center.y).toBeCloseTo(200, 0)
    expect(view.scale).toBeGreaterThan(0)
  })

  it('三次曲线端点与二次转三次中点一致', () => {
    const p0 = { x: 0, y: 0 }
    const p3 = { x: 12, y: 0 }
    const q = { x: 6, y: 4 }
    const { c1, c2 } = quadraticToCubic(p0, q, p3)
    const mid = cubicAt(p0, c1, c2, p3, 0.5)
    expect(mid.x).toBeCloseTo(6, 6)
    expect(mid.y).toBeCloseTo(2, 6)
    expect(sampleGeometry([p0, c1, c2, p3], 16)).toHaveLength(17)
  })

  it('折线命中距离与多边形包含', () => {
    const polyline = [
      { x: 0, y: 0 },
      { x: 10, y: 0 }
    ]
    expect(distanceToPolyline({ x: 5, y: 3 }, polyline)).toBeCloseTo(3, 6)
    const polygon = [
      { x: 0, y: 0 },
      { x: 4, y: 0 },
      { x: 4, y: 4 },
      { x: 0, y: 4 }
    ]
    expect(pointInPolygon({ x: 2, y: 2 }, polygon)).toBe(true)
    expect(pointInPolygon({ x: 5, y: 2 }, polygon)).toBe(false)
  })

  it('曲线边长度大于直线弦长，且几何端点为节点位置', () => {
    const doc: MapDocument = {
      mapId: 'M',
      floorId: 'F1',
      areaId: '',
      domainId: '',
      frameId: 'local',
      nodes: [
        { nodeId: 'N1', pose: { xM: 0, yM: 0, headingRad: 0 }, waitingCapacity: 1 },
        { nodeId: 'N2', pose: { xM: 10, yM: 0, headingRad: 0 }, waitingCapacity: 1 }
      ],
      edges: [],
      conflictGroups: [],
      connections: [],
      externalStations: []
    }
    const geometry = buildEdgeGeometry({ x: 0, y: 0 }, { x: 10, y: 0 }, { x: 5, y: 4 })
    const edge: MapEdge = {
      edgeId: 'E1',
      fromNodeId: 'N1',
      toNodeId: 'N2',
      roadClass: 'MAIN',
      lengthM: 0,
      nominalTravelMs: 0,
      allowedVehicleTypes: [],
      conflictGroupIds: [],
      geometryPoints: geometry
    }
    expect(geometry[0]).toEqual({ xM: 0, yM: 0 })
    expect(geometry[3]).toEqual({ xM: 10, yM: 0 })
    expect(edgeLengthM(edge, nodeIndex(doc))).toBeGreaterThan(10)
  })
})
