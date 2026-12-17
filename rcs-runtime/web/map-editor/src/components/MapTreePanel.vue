<script setup lang="ts">
import { computed, ref } from 'vue'
import {
  currentDocument,
  ensureLocalMap,
  focusObject,
  setCurrentMap,
  state
} from '../store/editor'
import { sceneEntrySummary, stationFocusId } from '../model/doc'

const query = ref('')

interface MapRow {
  mapId: string
  floorId: string
  areaId: string
  nodes: number
  edges: number
  dirty: boolean
}

/** 地图树按物理楼层分组，同层再按区域排序（MAP-001）。 */
const mapsByFloor = computed(() => {
  const groups = new Map<string, MapRow[]>()
  for (const doc of Object.values(state.documents)) {
    const row: MapRow = {
      mapId: doc.mapId,
      floorId: doc.floorId,
      areaId: doc.areaId,
      nodes: doc.nodes.length,
      edges: doc.edges.length,
      dirty: state.dirtyDocs.includes(doc.mapId)
    }
    const list = groups.get(doc.floorId) ?? []
    list.push(row)
    groups.set(doc.floorId, list)
  }
  for (const list of groups.values()) list.sort((a, b) => a.areaId.localeCompare(b.areaId) || a.mapId.localeCompare(b.mapId))
  return [...groups.entries()].sort((a, b) => a[0].localeCompare(b[0]))
})

/** 场景汇总：同一草稿内所有地图文档里的场景，支持跨图入口展示。 */
const scenes = computed(() =>
  Object.values(state.documents).flatMap((doc) =>
    (doc.scenes ?? []).map((scene) => ({
      sceneId: scene.sceneId,
      name: scene.name,
      mapId: doc.mapId,
      entry: sceneEntrySummary(scene),
      vehicles: scene.allowedVehicleTypes.join('、') || '未配置车型'
    }))
  )
)

interface SearchHit {
  label: string
  detail: string
  run: () => void
}

/** 要素检索：按对象 ID 查节点/边/工位/区域/场景，命中后定位到所属地图。 */
const hits = computed<SearchHit[]>(() => {
  const keyword = query.value.trim().toLowerCase()
  if (!keyword) return []
  const out: SearchHit[] = []
  for (const doc of Object.values(state.documents)) {
    for (const node of doc.nodes) {
      if (!node.nodeId.toLowerCase().includes(keyword)) continue
      out.push({
        label: `节点 ${node.nodeId}`,
        detail: `${doc.mapId} · ${node.purpose ?? 'TRANSIT'}`,
        run: () => {
          setCurrentMap(doc.mapId)
          focusObject('node', node.nodeId)
        }
      })
    }
    for (const edge of doc.edges) {
      if (!edge.edgeId.toLowerCase().includes(keyword) && !(edge.segmentId ?? '').toLowerCase().includes(keyword)) continue
      out.push({
        label: `边 ${edge.edgeId}`,
        detail: `${doc.mapId} · ${edge.segmentId ?? edge.edgeId}`,
        run: () => {
          setCurrentMap(doc.mapId)
          focusObject('edge', edge.edgeId)
        }
      })
    }
    for (const station of doc.externalStations) {
      if (!station.externalStationCode.toLowerCase().includes(keyword)) continue
      out.push({
        label: `工位 ${station.externalStationCode}`,
        detail: `${doc.mapId} · 层 ${station.layer}`,
        run: () => {
          setCurrentMap(doc.mapId)
          focusObject('station', stationFocusId(doc.mapId, station))
        }
      })
    }
    for (const region of doc.regions ?? []) {
      if (!region.regionId.toLowerCase().includes(keyword)) continue
      out.push({
        label: `区域 ${region.regionId}`,
        detail: `${doc.mapId} · ${region.regionType}`,
        run: () => {
          setCurrentMap(doc.mapId)
          focusObject('region', region.regionId)
        }
      })
    }
    for (const scene of doc.scenes ?? []) {
      if (!scene.sceneId.toLowerCase().includes(keyword)) continue
      out.push({
        label: `场景 ${scene.sceneId}`,
        detail: `${doc.mapId} · ${scene.name}`,
        run: () => {
          setCurrentMap(doc.mapId)
          focusObject('scene', scene.sceneId)
        }
      })
    }
  }
  return out.slice(0, 60)
})

const currentMapId = computed(() => state.currentMapId)
</script>

<template>
  <aside class="tree-panel">
    <div class="panel-head">
      <span>地图树</span>
      <span class="spacer"></span>
      <button class="btn small" :disabled="state.readonly || !state.draftId" @click="ensureLocalMap">新建地图</button>
    </div>
    <div class="panel-body">
      <div v-if="mapsByFloor.length === 0" class="empty">尚未加载地图文档。新建或加载草稿后显示。</div>
      <div v-for="[floorId, rows] in mapsByFloor" :key="floorId" class="floor">
        <h4>楼层 {{ floorId }}</h4>
        <ul class="object-list">
          <li
            v-for="row in rows"
            :key="row.mapId"
            :class="{ active: row.mapId === currentMapId }"
            @click="setCurrentMap(row.mapId)"
          >
            <span class="mono">{{ row.mapId }}</span>
            <span class="muted">{{ row.areaId || '—' }} · {{ row.nodes }}N/{{ row.edges }}E</span>
            <span v-if="row.dirty" class="dirty-dot" title="未保存"></span>
          </li>
        </ul>
      </div>

      <h4 class="tree-title">场景</h4>
      <ul v-if="scenes.length > 0" class="object-list">
        <li
          v-for="scene in scenes"
          :key="`${scene.mapId}-${scene.sceneId}`"
          @click="focusObject('scene', scene.sceneId, scene.mapId)"
        >
          <span class="mono">{{ scene.sceneId }}</span>
          <span class="muted">{{ scene.name }} · {{ scene.vehicles }}</span>
        </li>
      </ul>
      <div v-else class="empty small">暂无场景配置</div>

      <h4 class="tree-title">图层</h4>
      <div class="layer-list">
        <label><input v-model="state.layers.grid" type="checkbox" /> 网格与坐标</label>
        <label><input v-model="state.layers.labels" type="checkbox" /> 节点/路段标注</label>
        <label><input v-model="state.layers.regions" type="checkbox" /> 区域</label>
        <label><input v-model="state.layers.stations" type="checkbox" /> 工位标记</label>
      </div>

      <h4 class="tree-title">要素检索</h4>
      <input v-model="query" class="search" placeholder="按对象 ID 搜索（可跨图）" />
      <ul v-if="hits.length > 0" class="object-list search-hits">
        <li v-for="(hit, index) in hits" :key="index" @click="hit.run()">
          <span class="mono">{{ hit.label }}</span>
          <span class="muted">{{ hit.detail }}</span>
        </li>
      </ul>
      <div v-else-if="query" class="empty small">没有匹配的对象</div>

      <div v-if="currentDocument()" class="map-meta small muted">
        <div>当前：{{ currentDocument()?.mapId }}</div>
        <div>节点 {{ currentDocument()?.nodes.length }} · 边 {{ currentDocument()?.edges.length }}</div>
        <div>domain {{ currentDocument()?.domainId || '未填写' }}</div>
      </div>
    </div>
  </aside>
</template>

<style scoped>
.tree-panel {
  display: flex;
  flex-direction: column;
  min-height: 0;
}

h4 {
  font-size: 12px;
  color: #334155;
  margin: 10px 0 4px;
}

.floor h4 {
  margin-top: 4px;
}

.tree-title {
  border-top: 1px solid var(--line);
  padding-top: 8px;
}

.dirty-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #f59e0b;
  margin-left: auto;
}

.layer-list {
  display: grid;
  gap: 3px;
  font-size: 12px;
  color: #475569;
}

.layer-list label {
  display: flex;
  gap: 5px;
  align-items: center;
}

.search {
  width: 100%;
  padding: 4px 6px;
  border: 1px solid var(--line-strong);
  border-radius: 5px;
  font-size: 12px;
}

.search-hits {
  margin-top: 4px;
}

.search-hits .muted {
  max-width: 120px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.map-meta {
  margin-top: 12px;
  border-top: 1px solid var(--line);
  padding-top: 6px;
}
</style>
