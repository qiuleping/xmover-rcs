import { describe, expect, it } from 'vitest'
import type { MapDocument } from '../src/api/contracts'
import { ApiError, HttpClient } from '../src/api/client'
import { HttpMapApi } from '../src/api/httpApi'

/**
 * 真实后端联调（默认跳过）：需要 PostgreSQL + rcs-core + rcs-map + rcs-api，
 * 以 RCS_MAP_UI_E2E=1 RCS_E2E_ORIGIN=http://127.0.0.1:28080 运行。
 * 覆盖：新建草稿 → 保存 → 读取 → 校验 → 路线预览 → 发布 → 历史 → 差异 → 导出 → 导入 → 409。
 */
const env = (globalThis as unknown as { process?: { env: Record<string, string | undefined> } })
  .process?.env
const enabled = env?.RCS_MAP_UI_E2E === '1'
const origin = env?.RCS_E2E_ORIGIN ?? 'http://127.0.0.1:28080'
const siteId = env?.RCS_E2E_SITE ?? 'dev-site'
const token = env?.RCS_E2E_TOKEN ?? 'dev-token'

;(globalThis as unknown as { window: unknown }).window = {
  location: { origin, search: '' },
  setTimeout: globalThis.setTimeout.bind(globalThis),
  clearTimeout: globalThis.clearTimeout.bind(globalThis),
  localStorage: { getItem: () => null, setItem: () => undefined }
}

function sampleDocument(mapId: string): MapDocument {
  return {
    mapId,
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
        purpose: 'TRANSIT',
        turnConstraint: 'FREE'
      },
      {
        nodeId: 'N2',
        pose: { xM: 5, yM: 0, headingRad: 0, frameId: 'map-local' },
        waitingCapacity: 1,
        allowedActions: [],
        stationPointId: 'P-01',
        purpose: 'STATION',
        turnConstraint: 'FREE'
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
        travelDirection: 'FORWARD'
      }
    ],
    conflictGroups: [],
    connections: [],
    externalStations: [
      { sourceId: 'WMS', externalStationCode: 'P-01', layer: 1, stationPointId: 'N2' }
    ],
    regions: [
      {
        regionId: 'R1',
        regionType: 'STORAGE',
        polygon: [
          { xM: 0, yM: 0 },
          { xM: 2, yM: 0 },
          { xM: 2, yM: 2 }
        ]
      }
    ],
    scenes: [
      {
        sceneId: 'INBOUND',
        name: '入库',
        allowedVehicleTypes: ['V1'],
        mapIds: [mapId],
        entryPoints: [{ mapId, nodeId: 'N1' }]
      }
    ]
  }
}

describe.skipIf(!enabled)('真实 rcs-api 联调', () => {
  it('跑通草稿到发布、差异、导出、导入与冲突', async () => {
    const suffix = Date.now().toString(36)
    const api = new HttpMapApi(new HttpClient({ siteId, token, timeoutMs: 10000 }))
    const mapId = `F1-${suffix}`

    const created = await api.createDraft(`e2e-draft-${suffix}`)
    expect(created.draftId).toBeTruthy()
    expect(Number(created.draftRevision)).toBe(1)

    const saved = await api.saveDocument(
      created.draftId,
      mapId,
      sampleDocument(mapId),
      1,
      `e2e-save-${suffix}`
    )
    expect(Number(saved.draftRevision)).toBe(2)

    const loaded = await api.getDocument(created.draftId, mapId, 2)
    expect(loaded.documentId).toBe(mapId)
    expect(String(loaded.compatibility)).toMatch(/COMPATIBILITY_/)
    // protojson 省略的 xM/yM 必须补齐，否则画布无法绘制。
    expect(loaded.mapDocument?.nodes[0].pose).toMatchObject({ xM: 0, yM: 0, headingRad: 0 })
    expect(loaded.mapDocument?.nodes[1].purpose).toBe('STATION')
    expect(loaded.mapDocument?.edges[0].travelDirection).toBe('FORWARD')
    expect(loaded.mapDocument?.scenes?.[0].name).toBe('入库')

    const report = await api.validate(created.draftId, 2)
    expect(report.passed).toBe(true)
    expect(report.issues.filter((item) => item.severity === 'ERROR')).toHaveLength(0)

    const route = await api.previewRoute(created.draftId, {
      draftRevision: 2,
      mode: 'TOPOLOGY',
      from: { mapId, nodeId: 'N1' },
      to: { mapId, nodeId: 'N2' }
    })
    expect(route.reachable).toBe(true)
    expect(route.segments[0].kind).toBe('EDGE')

    const importPreview = await api.previewImport(created.draftId, {
      draftRevision: 2,
      format: 'auto',
      sourceText: JSON.stringify({
        mapId: `F3-${suffix}`,
        nodes: [
          { nodeId: 'A', x: 0, y: 0 },
          { nodeId: 'B', x: 3, y: 0 }
        ],
        edges: [{ edgeId: 'AE1', fromNodeId: 'A', toNodeId: 'B' }]
      })
    })
    expect(importPreview.importId).toBeTruthy()
    expect(importPreview.candidates[0].nodeCount).toBe(2)
    expect(importPreview.expiresAt).toBeTruthy()

    const release = await api.requestRelease({
      operationId: `e2e-release-${suffix}`,
      draftId: created.draftId,
      draftRevision: 2,
      expectedActiveActivationId: ''
    })
    let state = release.state
    for (let i = 0; i < 20 && state !== 'ACTIVE' && state !== 'REJECTED'; i++) {
      await new Promise((resolve) => setTimeout(resolve, 150))
      state = (await api.getRelease(release.activationId)).state
    }
    expect(state).toBe('ACTIVE')

    const history = await api.listReleases()
    expect(history.releases.some((item) => item.activationId === release.activationId)).toBe(true)
    expect(history.releases[0].requestedAt).toBeTruthy()
    expect(history.activeActivationId).toBe(release.activationId)

    const edited = sampleDocument(mapId)
    edited.edges[0].speedLimitMps = 0.8
    const savedAgain = await api.saveDocument(
      created.draftId,
      mapId,
      edited,
      2,
      `e2e-save2-${suffix}`
    )
    expect(Number(savedAgain.draftRevision)).toBe(3)

    const diff = await api.getDiff(created.draftId, 3, '')
    expect(diff.objects.some((item) => item.objectId === 'E1')).toBe(true)

    const pkg = await api.exportDraft(created.draftId, 3)
    expect(pkg.documents.some((doc) => doc.documentId === mapId)).toBe(true)
    expect(pkg.formatVersion).toBeTruthy()

    // 导入候选绑定创建时的修订；编辑后必须重新预览（对应 UI 的“候选过期”提示）。
    const readyImport = await api.previewImport(created.draftId, {
      draftRevision: 3,
      format: 'auto',
      sourceText: JSON.stringify({
        mapId: `F3-${suffix}`,
        nodes: [
          { nodeId: 'A', x: 0, y: 0 },
          { nodeId: 'B', x: 3, y: 0 }
        ],
        edges: [{ edgeId: 'AE1', fromNodeId: 'A', toNodeId: 'B' }]
      })
    })
    const applied = await api.applyImport(created.draftId, {
      importId: readyImport.importId,
      expectedDraftRevision: 3,
      operationId: `e2e-import-${suffix}`
    })
    expect(Number(applied.draftRevision)).toBe(4)
    expect(applied.documentIds.some((id) => id.startsWith('F3-'))).toBe(true)

    await expect(
      api.saveDocument(created.draftId, mapId, edited, 1, `e2e-stale-${suffix}`)
    ).rejects.toMatchObject({ status: 409, conflict: true })

    const latest = await api.getDraft(created.draftId)
    expect(Number(latest.draftRevision)).toBeGreaterThan(1)

    const client = new HttpClient({ siteId, token })
    try {
      await client.request('POST', '/map-drafts', { body: {} })
      throw new Error('应当抛出 400')
    } catch (err) {
      expect(err).toBeInstanceOf(ApiError)
      expect((err as ApiError).status).toBe(400)
      expect((err as ApiError).invalid).toBe(true)
    }
  })
})
