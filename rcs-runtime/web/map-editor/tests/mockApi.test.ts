import { describe, expect, it } from 'vitest'
import { MockMapApi } from '../src/api/mockApi'
import { ApiError } from '../src/api/client'
import { validateDocuments } from '../src/model/validate'

/** 演示接口：草稿修订冲突、校验、路线预览与发布闭环（后端未就绪时的联调替身）。 */
describe('本地模拟接口', () => {
  it('创建草稿包含两张图和跨层连接，且校验无阻断问题', async () => {
    const api = new MockMapApi()
    const view = await api.createDraft('op-1')
    expect(view.documentIds).toEqual(['F1-A', 'F2-B'])
    const doc = await api.getDocument(view.draftId, 'F1-A', 1)
    expect(doc.mapDocument?.connections[0].connectionType).toBe('LIFT')

    const report = await api.validate(view.draftId, 1)
    const errors = report.issues.filter((i) => i.severity === 'ERROR')
    expect(errors).toEqual([])
    expect(report.passed).toBe(true)
  })

  it('修订不匹配返回 409 与 currentDraftRevision', async () => {
    const api = new MockMapApi()
    const view = await api.createDraft('op-1')
    const doc = await api.getDocument(view.draftId, 'F1-A', 1)
    try {
      await api.saveDocument(view.draftId, 'F1-A', doc.mapDocument!, 99, 'save-x')
      throw new Error('应当抛出冲突')
    } catch (err) {
      expect(err).toBeInstanceOf(ApiError)
      const conflict = err as ApiError
      expect(conflict.status).toBe(409)
      expect(conflict.currentDraftRevision).toBe(1)
    }
  })

  it('路线预览可跨层，未知节点返回 422', async () => {
    const api = new MockMapApi()
    const view = await api.createDraft('op-1')
    const result = await api.previewRoute(view.draftId, {
      draftRevision: 1,
      mode: 'TRAVERSABLE',
      from: { mapId: 'F1-A', nodeId: 'N1' },
      to: { mapId: 'F2-B', nodeId: 'M3' },
      vehicleTypeId: 'FRONT-FORK-A'
    })
    expect(result.reachable).toBe(true)
    expect(result.segments.some((s) => s.kind === 'CONNECTION')).toBe(true)
    await expect(
      api.previewRoute(view.draftId, {
        draftRevision: 1,
        mode: 'TOPOLOGY',
        from: { mapId: 'F1-A', nodeId: 'NOPE' },
        to: { mapId: 'F2-B', nodeId: 'M3' }
      })
    ).rejects.toMatchObject({ status: 422 })
  })

  it('只读模式拒绝写操作（READ_ONLY）', async () => {
    const api = new MockMapApi(true)
    await expect(api.createDraft('op-ro')).rejects.toMatchObject({ code: 'READ_ONLY', readonly: true })
  })

  it('导入预览生成候选，确认后写入新地图并递增修订', async () => {
    const api = new MockMapApi()
    const view = await api.createDraft('op-import')
    const preview = await api.previewImport(view.draftId, {
      draftRevision: 1,
      format: 'auto',
      sourceText: JSON.stringify({
        mapId: 'F3-A',
        nodes: [
          { nodeId: 'A', x: 0, y: 0 },
          { nodeId: 'B', x: 3, y: 0 }
        ],
        edges: [{ edgeId: 'AE1', fromNodeId: 'A', toNodeId: 'B' }]
      })
    })
    expect(preview.candidates[0].nodeCount).toBe(2)
    expect(preview.candidates[0].mappings).toHaveLength(2)
    const applied = await api.applyImport(view.draftId, {
      importId: preview.importId,
      expectedDraftRevision: 1,
      operationId: 'import-1'
    })
    expect(applied.documentIds).toContain('F3-A')
    expect(applied.draftRevision).toBe(2)
  })

  it('本地校验可发现电梯连接缺等待点', () => {
    const report = validateDocuments([
      {
        mapId: 'M1',
        floorId: 'F1',
        areaId: '',
        domainId: '',
        frameId: 'local',
        nodes: [
          { nodeId: 'N1', pose: { xM: 0, yM: 0, headingRad: 0 }, waitingCapacity: 1 },
          { nodeId: 'N2', pose: { xM: 4, yM: 0, headingRad: 0 }, waitingCapacity: 1 }
        ],
        edges: [
          {
            edgeId: 'E1',
            fromNodeId: 'N1',
            toNodeId: 'N2',
            roadClass: 'MAIN',
            lengthM: 4,
            nominalTravelMs: 0,
            allowedVehicleTypes: [],
            conflictGroupIds: [],
            geometryPoints: [
              { xM: 0, yM: 0 },
              { xM: 4, yM: 0 }
            ]
          }
        ],
        conflictGroups: [],
        externalStations: [],
        connections: [
          {
            connectionId: 'C1',
            fromMapId: 'M1',
            fromNodeId: 'N1',
            toMapId: 'M1',
            toNodeId: 'N2',
            fromDomainId: '',
            toDomainId: '',
            physicalResourceIds: ['LIFT-01'],
            allowedVehicleTypes: ['A'],
            connectionType: 'LIFT'
          }
        ]
      }
    ])
    expect(report.some((i) => i.code === 'LIFT_WAIT_MISSING')).toBe(true)
  })
})
