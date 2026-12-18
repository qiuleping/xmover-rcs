import type {
  AffectedResource,
  DiffObject,
  MapDocument
} from '../api/contracts'

interface FlatObject {
  kind: string
  value: unknown
}

/** 文档对象拍平：以“类型:ID”为键，供差异比较与历史对比复用。 */
function flatten(doc: MapDocument): Map<string, FlatObject> {
  const out = new Map<string, FlatObject>()
  for (const n of doc.nodes) out.set(`node:${n.nodeId}`, { kind: 'nodes', value: n })
  for (const e of doc.edges) out.set(`edge:${e.edgeId}`, { kind: 'edges', value: e })
  for (const g of doc.conflictGroups) out.set(`conflictGroup:${g.conflictGroupId}`, { kind: 'conflictGroups', value: g })
  for (const c of doc.connections) out.set(`connection:${c.connectionId}`, { kind: 'connections', value: c })
  for (const s of doc.externalStations) {
    out.set(`station:${s.sourceId}|${s.externalStationCode}|${s.layer}`, { kind: 'externalStations', value: s })
  }
  for (const r of doc.regions ?? []) out.set(`region:${r.regionId}`, { kind: 'regions', value: r })
  for (const s of doc.scenes ?? []) out.set(`scene:${s.sceneId}`, { kind: 'scenes', value: s })
  return out
}

function stable(value: unknown): string {
  return JSON.stringify(value)
}

/** 按对象列出增删改（与 GetDraftDiff 的 objects[] 同结构）。 */
export function computeDiffObjects(
  baseDocuments: MapDocument[],
  currentDocuments: MapDocument[]
): DiffObject[] {
  const base = new Map<string, FlatObject>()
  const current = new Map<string, FlatObject>()
  for (const doc of baseDocuments) {
    for (const [key, value] of flatten(doc)) base.set(`${doc.mapId}|${key}`, value)
  }
  for (const doc of currentDocuments) {
    for (const [key, value] of flatten(doc)) current.set(`${doc.mapId}|${key}`, value)
  }
  const keys = new Set([...base.keys(), ...current.keys()])
  const out: DiffObject[] = []
  for (const key of [...keys].sort()) {
    const [documentId, typeId] = splitKey(key)
    const before = base.get(key)
    const after = current.get(key)
    if (!before && after) {
      out.push({
        changeType: 'ADDED',
        documentId,
        objectId: typeId,
        fieldPath: after.kind,
        after: stable(after.value)
      })
    } else if (before && !after) {
      out.push({
        changeType: 'REMOVED',
        documentId,
        objectId: typeId,
        fieldPath: before.kind,
        before: stable(before.value)
      })
    } else if (before && after && stable(before.value) !== stable(after.value)) {
      out.push({
        changeType: 'MODIFIED',
        documentId,
        objectId: typeId,
        fieldPath: after.kind,
        before: stable(before.value),
        after: stable(after.value)
      })
    }
  }
  return out
}

function splitKey(key: string): [string, string] {
  const idx = key.indexOf('|')
  return idx < 0 ? ['', key] : [key.slice(0, idx), key.slice(idx + 1)]
}

/** 受影响物理资源：冲突组容量/归属变化与连接资源变化，需现场确认（设计 §6）。 */
export function computeAffectedResources(
  baseDocuments: MapDocument[],
  currentDocuments: MapDocument[]
): AffectedResource[] {
  const collect = (docs: MapDocument[]) => {
    const map = new Map<string, { capacity: number; documents: Set<string>; reason: string }>()
    for (const doc of docs) {
      for (const group of doc.conflictGroups) {
        if (!group.physicalResourceId) continue
        const prev = map.get(group.physicalResourceId)
        map.set(group.physicalResourceId, {
          capacity: group.capacity,
          documents: new Set([...(prev?.documents ?? []), doc.mapId]),
          reason: prev?.reason ?? '冲突组容量与归属'
        })
      }
      for (const conn of doc.connections) {
        for (const resourceId of conn.physicalResourceIds) {
          const prev = map.get(resourceId)
          map.set(resourceId, {
            capacity: prev?.capacity ?? 0,
            documents: new Set([...(prev?.documents ?? []), doc.mapId]),
            reason: '跨图连接占用的物理资源'
          })
        }
      }
    }
    return map
  }
  const before = collect(baseDocuments)
  const after = collect(currentDocuments)
  const out: AffectedResource[] = []
  for (const [resourceId, value] of after) {
    const prev = before.get(resourceId)
    if (!prev) {
      out.push({
        physicalResourceId: resourceId,
        documentIds: [...value.documents],
        reason: '新增物理资源引用，需核对现场占用',
        requiresConfirmation: true
      })
      continue
    }
    if (prev.capacity !== value.capacity) {
      out.push({
        physicalResourceId: resourceId,
        documentIds: [...value.documents],
        reason: `容量由 ${prev.capacity} 变为 ${value.capacity}`,
        requiresConfirmation: true
      })
    }
  }
  return out.sort((a, b) => a.physicalResourceId.localeCompare(b.physicalResourceId))
}

/** 计算摘要（模拟接口与本地导出使用；服务端以原始字节 SHA-256 为准）。 */
export async function contentDigest(text: string): Promise<string> {
  if (typeof crypto !== 'undefined' && crypto.subtle) {
    const data = new TextEncoder().encode(text)
    const digest = await crypto.subtle.digest('SHA-256', data)
    return Array.from(new Uint8Array(digest))
      .map((b) => b.toString(16).padStart(2, '0'))
      .join('')
  }
  // 非安全上下文（如 file://）退化为 FNV-1a，仅用于本地预览，不冒充摘要。
  let hash = 0x811c9dc5
  for (let i = 0; i < text.length; i++) {
    hash ^= text.charCodeAt(i)
    hash = Math.imul(hash, 0x01000193) >>> 0
  }
  return `local-${hash.toString(16)}`
}
