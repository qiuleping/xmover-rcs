import { describe, expect, it } from 'vitest'
import type { MapDocument } from '../src/api/contracts'
import {
  diffFromWire,
  documentFromWire,
  documentToWire,
  draftDocumentFromWire,
  importPreviewFromWire,
  issueFromWire,
  parseExportNdjson,
  releaseHistoryFromWire,
  routeRequestToWire,
  routeResultFromWire,
  validationReportFromWire
} from '../src/api/wire'

/** UI 模型与 protojson 的请求/响应转换（真实接口联调的关键边界）。 */
describe('protojson 传输适配', () => {
  const doc: MapDocument = {
    mapId: 'F1-A',
    floorId: 'F1',
    areaId: 'A',
    domainId: 'DOM-F1',
    frameId: 'map-local',
    nodes: [
      {
        nodeId: 'N1',
        pose: { xM: 0, yM: 0, headingRad: 0, frameId: 'map-local' },
        waitingCapacity: 1,
        allowedActions: [],
        purpose: 'STATION',
        allowedHeadingRad: 1.57,
        turnConstraint: 'NO_SPIN'
      }
    ],
    edges: [
      {
        edgeId: 'E1',
        segmentId: 'S1',
        fromNodeId: 'N1',
        toNodeId: 'N2',
        roadClass: 'MAIN',
        lengthM: 5,
        nominalTravelMs: 5000,
        allowedVehicleTypes: ['V1'],
        conflictGroupIds: [],
        geometryPoints: [
          { xM: 0, yM: 0 },
          { xM: 5, yM: 0 }
        ],
        leftWidthM: 1,
        rightWidthM: 1,
        speedLimitMps: 1,
        travelDirection: 'BACKWARD'
      }
    ],
    conflictGroups: [],
    connections: [
      {
        connectionId: 'C1',
        fromMapId: 'F1-A',
        fromNodeId: 'N1',
        toMapId: 'F2-B',
        toNodeId: 'M1',
        fromDomainId: 'DOM-F1',
        toDomainId: 'DOM-F2',
        physicalResourceIds: ['LIFT-01'],
        allowedVehicleTypes: ['V1'],
        connectionType: 'LIFT',
        fromWaitNodeId: 'N9',
        toWaitNodeId: 'M2',
        facilityId: 'LIFT-01',
        direction: 'UP'
      }
    ],
    externalStations: [],
    regions: [
      {
        regionId: 'R1',
        regionType: 'SPEED_LIMIT',
        polygon: [
          { xM: 0, yM: 0 },
          { xM: 2, yM: 0 },
          { xM: 2, yM: 2 }
        ],
        speedLimitMps: 0.6,
        note: '库区限速'
      }
    ],
    scenes: [
      {
        sceneId: 'INBOUND',
        name: '入库',
        allowedVehicleTypes: ['V1'],
        mapIds: ['F1-A'],
        entryPoints: [{ mapId: 'F1-A', nodeId: 'N1' }]
      }
    ]
  }

  it('请求把 UI 枚举还原为 proto 枚举，并省略非法两点几何', () => {
    const wire = documentToWire(doc)
    expect(wire.schemaVersion).toBe('v2')
    const nodes = wire.nodes as Array<Record<string, unknown>>
    expect(nodes[0].purpose).toBe('NODE_PURPOSE_STATION')
    expect(nodes[0].turnConstraint).toBe('TURN_CONSTRAINT_NO_IN_PLACE_TURN')
    expect(nodes[0].allowedHeadingRad).toEqual([1.57])
    const edges = wire.edges as Array<Record<string, unknown>>
    expect(edges[0].travelDirection).toBe('TRAVEL_DIRECTION_REVERSE_ONLY')
    expect(edges[0].geometryPoints).toBeUndefined()
    const connections = wire.connections as Array<Record<string, unknown>>
    expect(connections[0].connectionType).toBe('CONNECTION_TYPE_CROSS_FLOOR')
    expect(connections[0].fromDockNodeId).toBe('N9')
    expect(connections[0].toDockNodeId).toBe('M2')
    expect((connections[0].facility as Record<string, unknown>).direction).toBe('DIRECTION_INBOUND')
    const regions = wire.regions as Array<Record<string, unknown>>
    expect(regions[0].kind).toBe('REGION_KIND_SPEED_LIMIT')
    expect(regions[0].displayLabel).toBe('库区限速')
    const scenes = wire.scenes as Array<Record<string, unknown>>
    expect(scenes[0].displayName).toBe('入库')
  })

  it('响应补齐 protojson 省略的零值并还原短枚举', () => {
    const parsed = documentFromWire({
      mapId: 'F1-A',
      floorId: 'F1',
      nodes: [
        { nodeId: 'N1', pose: { headingRad: 0 }, purpose: 'NODE_PURPOSE_WAYPOINT' },
        { nodeId: 'N2', pose: { xM: 5, headingRad: 0 }, purpose: 'NODE_PURPOSE_WAITING' }
      ],
      edges: [
        {
          edgeId: 'E1',
          fromNodeId: 'N1',
          toNodeId: 'N2',
          roadClass: 'MAIN',
          geometryPoints: [{}, { xM: 5 }],
          travelDirection: 'TRAVEL_DIRECTION_FORWARD_ONLY'
        }
      ],
      regions: [{ regionId: 'R1', kind: 'REGION_KIND_STORAGE', polygon: [{}, { xM: 2 }] }],
      scenes: [{ sceneId: 'S1', displayName: '入库' }]
    })
    expect(parsed.nodes[0].pose).toMatchObject({ xM: 0, yM: 0, headingRad: 0 })
    expect(parsed.nodes[0].purpose).toBe('TRANSIT')
    expect(parsed.nodes[1].purpose).toBe('WAIT')
    expect(parsed.edges[0].geometryPoints).toEqual([
      { xM: 0, yM: 0 },
      { xM: 5, yM: 0 }
    ])
    expect(parsed.edges[0].travelDirection).toBe('FORWARD')
    expect(parsed.regions?.[0].regionType).toBe('STORAGE')
    expect(parsed.regions?.[0].polygon[0]).toEqual({ xM: 0, yM: 0 })
    expect(parsed.scenes?.[0].name).toBe('入库')
  })

  it('读取文档保留 READ_ONLY 兼容标记，供新区块重建入口判断', () => {
    const parsed = draftDocumentFromWire({
      documentId: 'F1-A',
      compatibility: 'COMPATIBILITY_READ_ONLY',
      mapDocument: { mapId: 'F1-A', floorId: 'F1' }
    })
    expect(parsed.compatibility).toBe('COMPATIBILITY_READ_ONLY')
    expect(parsed.mapDocument?.mapId).toBe('F1-A')
  })

  it('校验问题把 SEVERITY_BLOCKING 映射为前端 ERROR', () => {
    const issue = issueFromWire({
      code: 'GEOMETRY_POINT_COUNT',
      message: '曲线控制点必须为 4 个',
      severity: 'SEVERITY_BLOCKING',
      documentId: 'F1-A',
      objectId: 'E1'
    })
    expect(issue.severity).toBe('ERROR')
    const report = validationReportFromWire({
      draftId: 'd1',
      draftRevision: '2',
      issues: [{ code: 'X', message: 'bad', severity: 'SEVERITY_BLOCKING' }]
    })
    expect(report.passed).toBe(false)
    expect(report.draftRevision).toBe(2)
    expect(report.issues[0].severity).toBe('ERROR')
  })

  it('路线预览请求与响应使用 proto 枚举', () => {
    const request = routeRequestToWire({
      draftRevision: 2,
      mode: 'TRAVERSABLE',
      from: { mapId: 'F1-A', nodeId: 'N1' },
      to: { mapId: 'F1-A', nodeId: 'N2' }
    })
    expect(request.mode).toBe('ROUTE_PREVIEW_MODE_TRAVERSABLE')
    const result = routeResultFromWire({
      draftRevision: '2',
      reachable: true,
      segments: [{ kind: 'KIND_EDGE', mapId: 'F1-A', objectId: 'E1', estimatedTravelMs: '5000' }],
      distanceM: 5,
      estimatedTravelMs: '5000'
    })
    expect(result.segments[0].kind).toBe('EDGE')
    expect(result.segments[0].estimatedTravelMs).toBe(5000)
  })

  it('导入预览把 documents/idMappings/pendingItems 汇总为候选', () => {
    const preview = importPreviewFromWire(
      {
        importId: 'imp-1',
        draftRevision: '2',
        format: 'IMPORT_FORMAT_MAP_EDITOR_EXPORT',
        expiresAt: '2026-12-18T02:00:00Z',
        documents: [{ documentId: 'F3-A', sourceMapId: 'F3-A', nodeCount: 2, edgeCount: 1 }],
        idMappings: [
          { sourceId: 'A', targetId: 'A', targetMapId: 'F3-A', kind: 'MAP_OBJECT_KIND_NODE' },
          {
            sourceId: 'P-01',
            targetId: 'N2',
            targetMapId: 'F3-A',
            kind: 'MAP_OBJECT_KIND_EXTERNAL_STATION'
          }
        ],
        pendingItems: [{ code: 'IMPORT_VEHICLE_MISSING', message: '缺少车型映射' }]
      },
      'auto',
      'IMPORT_FORMAT_MAP_EDITOR_EXPORT',
      JSON.stringify({
        mapId: 'F3-A',
        nodes: [{ nodeId: 'A' }, { nodeId: 'B' }],
        edges: [{ edgeId: 'AE1' }]
      })
    )
    expect(preview.importId).toBe('imp-1')
    expect(preview.expiresAt).toBe('2026-12-18T02:00:00Z')
    expect(preview.candidates[0]).toMatchObject({ mapId: 'F3-A', nodeCount: 2, stationCount: 1 })
    expect(preview.candidates[0].mappings).toHaveLength(2)
    expect(preview.issues.some((item) => item.code === 'IMPORT_VEHICLE_MISSING')).toBe(true)
    expect(preview.sourceFormat).toBe('RCS 编辑器导出')
  })

  it('差异响应把 DIFF_CHANGE_* 与 fieldPaths 还原为界面结构', () => {
    const diff = diffFromWire({
      draftId: 'd1',
      draftRevision: '2',
      baseReleaseId: 'rel-1',
      objects: [
        {
          documentId: 'F1-A',
          objectId: 'E1',
          change: 'DIFF_CHANGE_MODIFIED',
          fieldPaths: ['edges[0].speedLimitMps', 'edges[0].leftWidthM']
        }
      ],
      physicalResourceIds: ['NARROW-01']
    })
    expect(diff.objects[0].changeType).toBe('MODIFIED')
    expect(diff.objects[0].fieldPath).toBe('edges[0].speedLimitMps, edges[0].leftWidthM')
    expect(diff.affectedResources[0].physicalResourceId).toBe('NARROW-01')
  })

  it('发布历史把 createdAt 归一为 requestedAt 并回填生效激活 ID', () => {
    const history = releaseHistoryFromWire({
      releases: [
        {
          activationId: 'act-1',
          releaseId: 'rel-1',
          state: 'ACTIVE',
          createdAt: '2026-12-18T01:00:00Z',
          issues: [{ code: 'X', message: '提示', severity: 'SEVERITY_WARNING' }]
        }
      ]
    })
    expect(history.activeActivationId).toBe('act-1')
    expect(history.releases[0].requestedAt).toBe('2026-12-18T01:00:00Z')
    expect(history.releases[0].issues?.[0].severity).toBe('WARNING')
  })

  it('导出 NDJSON 按 manifest 切分制品并还原地图文档', () => {
    const content = JSON.stringify({
      documentId: 'F1-A',
      mapDocument: { mapId: 'F1-A', floorId: 'F1', nodes: [], edges: [] }
    })
    const text = [
      JSON.stringify({
        manifest: {
          draftId: 'd1',
          draftRevision: '2',
          formatVersion: 'v2',
          artifacts: [
            {
              artifactId: 'F1-A',
              sizeBytes: String(content.length),
              sha256: '',
              contentType: 'application/json'
            }
          ]
        }
      }),
      JSON.stringify({ offset: 0, data: btoa(content.slice(0, 20)) }),
      JSON.stringify({ offset: 20, data: btoa(content.slice(20)) })
    ].join('\n')
    const pkg = parseExportNdjson(text)
    expect(pkg.draftId).toBe('d1')
    expect(pkg.formatVersion).toBe('v2')
    expect(pkg.documents[0].documentId).toBe('F1-A')
    expect(pkg.documents[0].mapDocument?.mapId).toBe('F1-A')
  })
})
