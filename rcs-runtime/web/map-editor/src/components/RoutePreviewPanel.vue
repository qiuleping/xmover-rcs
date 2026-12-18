<script setup lang="ts">
import { computed, watch } from 'vue'
import { previewRoute, state } from '../store/editor'
import type { MapScene } from '../api/contracts'
import { radToDeg, degToRad } from '../model/geometry'

const scenes = computed(() => {
  const out: Array<MapScene & { sourceMapId: string }> = []
  for (const doc of Object.values(state.documents)) {
    for (const scene of doc.scenes ?? []) out.push({ ...scene, sourceMapId: doc.mapId })
  }
  return out
})

const fromNodes = computed(() => state.documents[state.routeForm.fromMapId]?.nodes ?? [])
const toNodes = computed(() => state.documents[state.routeForm.toMapId]?.nodes ?? [])
const mapOptions = computed(() => Object.keys(state.documents).sort())

const headingDeg = computed({
  get: () => Number(radToDeg(state.routeForm.headingRad).toFixed(1)),
  set: (value: number) => {
    state.routeForm.headingRad = degToRad(value)
  }
})

/** 场景切换时同步车型候选，减少手工输入。 */
watch(
  () => state.routeForm.sceneId,
  (sceneId) => {
    const scene = scenes.value.find((s) => s.sceneId === sceneId)
    if (scene && scene.allowedVehicleTypes.length > 0) {
      state.routeForm.vehicleTypeId = scene.allowedVehicleTypes[0]
    }
  }
)

/** 地图切换后校正节点选择，避免把不存在节点提交给服务端。 */
function onMapChange(which: 'from' | 'to'): void {
  const form = state.routeForm
  if (which === 'from') {
    const nodes = state.documents[form.fromMapId]?.nodes ?? []
    if (!nodes.some((n) => n.nodeId === form.fromNodeId)) form.fromNodeId = nodes[0]?.nodeId ?? ''
  } else {
    const nodes = state.documents[form.toMapId]?.nodes ?? []
    if (!nodes.some((n) => n.nodeId === form.toNodeId)) form.toNodeId = nodes[0]?.nodeId ?? ''
  }
}

/** 使用画布当前选中节点作为起点或终点。 */
function useSelectedNode(target: 'from' | 'to'): void {
  const focus = state.selection.focus
  if (!focus || focus.kind !== 'node') {
    state.status = { text: '请先在画布选中一个节点', kind: 'warn' }
    return
  }
  const form = state.routeForm
  if (target === 'from') {
    form.fromMapId = state.currentMapId
    form.fromNodeId = focus.id
    onMapChange('from')
  } else {
    form.toMapId = state.currentMapId
    form.toNodeId = focus.id
    onMapChange('to')
  }
}

function swapEnds(): void {
  const form = state.routeForm
  const from = { mapId: form.fromMapId, nodeId: form.fromNodeId }
  form.fromMapId = form.toMapId
  form.fromNodeId = form.toNodeId
  form.toMapId = from.mapId
  form.toNodeId = from.nodeId
}

function formatMs(ms: number | undefined): string {
  if (!ms) return '—'
  return ms >= 1000 ? `${(ms / 1000).toFixed(1)} s` : `${ms} ms`
}
</script>

<template>
  <div>
    <div class="status-line" :class="state.status.kind">{{ state.status.text }}</div>
    <section class="section">
      <h3>预览条件</h3>
      <div class="field">
        <label>模式 mode</label>
        <select v-model="state.routeForm.mode">
          <option value="TOPOLOGY">拓扑最短路 TOPOLOGY</option>
          <option value="TRAVERSABLE">通行预览 TRAVERSABLE</option>
        </select>
        <span class="hint">拓扑只看有向路网长度；通行预览叠加车型、载荷与连接条件。</span>
      </div>
      <div class="field">
        <label>场景</label>
        <select v-model="state.routeForm.sceneId">
          <option value="">（不限定场景）</option>
          <option v-for="scene in scenes" :key="`${scene.sourceMapId}-${scene.sceneId}`" :value="scene.sceneId">
            {{ scene.sceneId }} · {{ scene.name }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>车型</label>
        <input v-model="state.routeForm.vehicleTypeId" placeholder="如 FRONT-FORK-A" />
      </div>
      <div class="field">
        <label>初始车头</label>
        <input v-model.number="headingDeg" type="number" step="15" />
        <span class="hint">角度，正 X 为零、逆时针为正（{{ state.routeForm.headingRad.toFixed(3) }} rad）。</span>
      </div>
    </section>

    <section class="section">
      <h3>起止点</h3>
      <div class="field">
        <label>起点</label>
        <div class="pair">
          <select v-model="state.routeForm.fromMapId" @change="onMapChange('from')">
            <option v-for="mapId in mapOptions" :key="mapId" :value="mapId">{{ mapId }}</option>
          </select>
          <select v-model="state.routeForm.fromNodeId">
            <option v-for="item in fromNodes" :key="item.nodeId" :value="item.nodeId">{{ item.nodeId }}</option>
          </select>
        </div>
      </div>
      <div class="btn-row" style="margin-bottom: 6px">
        <button class="btn small" @click="useSelectedNode('from')">用选中节点作起点</button>
        <button class="btn small" @click="swapEnds">交换起止</button>
      </div>
      <div class="field">
        <label>终点</label>
        <div class="pair">
          <select v-model="state.routeForm.toMapId" @change="onMapChange('to')">
            <option v-for="mapId in mapOptions" :key="mapId" :value="mapId">{{ mapId }}</option>
          </select>
          <select v-model="state.routeForm.toNodeId">
            <option v-for="item in toNodes" :key="item.nodeId" :value="item.nodeId">{{ item.nodeId }}</option>
          </select>
        </div>
      </div>
      <div class="btn-row" style="margin-bottom: 6px">
        <button class="btn small" @click="useSelectedNode('to')">用选中节点作终点</button>
      </div>
    </section>

    <section class="section">
      <h3>载荷条件</h3>
      <label class="check"><input v-model="state.routeForm.useLoad" type="checkbox" /> 附加载荷（额定范围内）</label>
      <div v-if="state.routeForm.useLoad" class="load-grid">
        <label>质量 kg <input v-model.number="state.routeForm.massKg" type="number" min="0" /></label>
        <label>长 m <input v-model.number="state.routeForm.lengthM" type="number" min="0" step="0.1" /></label>
        <label>宽 m <input v-model.number="state.routeForm.widthM" type="number" min="0" step="0.1" /></label>
        <label>高 m <input v-model.number="state.routeForm.heightM" type="number" min="0" step="0.1" /></label>
      </div>
    </section>

    <button class="btn primary" :disabled="state.routeBusy || !state.draftId" @click="previewRoute">
      {{ state.routeBusy ? '试算中…' : `预览路线（修订 ${state.draftRevision}）` }}
    </button>

    <section v-if="state.route" class="section result">
      <h3>
        结果
        <span class="badge" :class="state.route.reachable ? 'ok' : 'err'">
          {{ state.route.reachable ? '可达' : '不可达' }}
        </span>
      </h3>
      <div class="small">
        修订 {{ state.route.draftRevision }} · 距离 {{ state.route.distanceM.toFixed(2) }} m ·
        预计 {{ formatMs(state.route.estimatedTravelMs) }} · {{ state.route.segments.length }} 段
      </div>
      <table v-if="state.route.segments.length > 0" class="grid" style="margin-top: 6px">
        <thead><tr><th>#</th><th>类型</th><th>对象</th><th>耗时</th><th>物理资源</th></tr></thead>
        <tbody>
          <tr v-for="(segment, index) in state.route.segments" :key="index">
            <td>{{ index + 1 }}</td>
            <td>{{ segment.kind }}</td>
            <td class="mono">{{ segment.mapId }}/{{ segment.objectId }}</td>
            <td>{{ formatMs(segment.estimatedTravelMs) }}</td>
            <td>{{ (segment.physicalResourceIds ?? []).join(', ') || '—' }}</td>
          </tr>
        </tbody>
      </table>
      <ul v-if="state.route.issues.length > 0" class="issue-list" style="margin-top: 6px">
        <li v-for="(issue, index) in state.route.issues" :key="index" class="sev-ERROR">
          <div class="code">{{ issue.code }}</div>
          <div class="msg">{{ issue.message }}</div>
          <div v-if="issue.objectId" class="loc">{{ issue.documentId }} · {{ issue.objectId }}</div>
        </li>
      </ul>
      <p class="small muted" style="margin-top: 6px">
        结果基于固定草稿修订的静态配置，不计实时队列、临时禁行与资源预约；生产通行以核心授权为准。
      </p>
    </section>
    <div v-else class="empty">尚未试算。选择起止节点后点击“预览路线”。</div>
  </div>
</template>

<style scoped>
.pair {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 4px;
}

.check {
  display: flex;
  gap: 5px;
  align-items: center;
  font-size: 12px;
  color: #475569;
  margin-bottom: 6px;
}

.load-grid {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 4px;
  font-size: 11px;
  color: var(--muted);
}

.load-grid input {
  width: 100%;
  margin-top: 2px;
  padding: 3px 5px;
  border: 1px solid var(--line-strong);
  border-radius: 4px;
}

.result {
  margin-top: 10px;
  border-top: 1px solid var(--line);
  padding-top: 8px;
}
</style>
