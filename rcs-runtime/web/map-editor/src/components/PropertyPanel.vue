<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type {
  ExternalStationBinding,
  MapDocument,
  MapNode
} from '../api/contracts'
import {
  addConflictGroup,
  addConnection,
  addRegion,
  addScene,
  addStation,
  currentDocument,
  currentDocumentReadOnly,
  deleteSelection,
  focusObject,
  saveConflictGroup,
  saveConnection,
  saveEdge,
  saveNode,
  saveRegion,
  saveScene,
  saveStation,
  setStationPoint,
  state
} from '../store/editor'
import {
  CONNECTION_TYPE_OPTIONS,
  NODE_PURPOSE_OPTIONS,
  REGION_TYPE_OPTIONS,
  ROAD_CLASS_OPTIONS,
  TRAVEL_DIRECTION_OPTIONS,
  TURN_CONSTRAINT_OPTIONS,
  buildEdgeGeometry,
  cloneJson,
  edgeLengthM,
  nodeIndex,
  stationBindingFor,
  stationFocusId
} from '../model/doc'
import { degToRad, radToDeg } from '../model/geometry'

const doc = computed<MapDocument | null>(() => currentDocument())
const focus = computed(() => state.selection.focus)
/** 账号级只读或当前文档 READ_ONLY 时禁用对象写操作。 */
const readOnly = computed(() => state.readonly || currentDocumentReadOnly())

/**
 * 关注对象表单：以服务器/文档对象为基准复制一份编辑副本，
 * 每次字段确认（change）生成一条可撤销命令，避免逐键输入刷撤销栈。
 */
function useFocusForm<T>(finder: (document: MapDocument) => T | null) {
  const form = ref<T | null>(null)
  const original = ref<T | null>(null)
  watch(
    [doc, focus],
    () => {
      const found = doc.value ? finder(doc.value) : null
      form.value = found ? cloneJson(found) : null
      original.value = found ? cloneJson(found) : null
    },
    { immediate: true, deep: true }
  )
  return { form, original }
}

const nodeForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'node') return null
  return document.nodes.find((n) => n.nodeId === state.selection.focus!.id) ?? null
})

const edgeForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'edge') return null
  return document.edges.find((e) => e.edgeId === state.selection.focus!.id) ?? null
})

const groupForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'group') return null
  return document.conflictGroups.find((g) => g.conflictGroupId === state.selection.focus!.id) ?? null
})

const stationForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'station') return null
  return document.externalStations.find((s) => stationFocusId(document.mapId, s) === state.selection.focus!.id) ?? null
})

const regionForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'region') return null
  return (document.regions ?? []).find((r) => r.regionId === state.selection.focus!.id) ?? null
})

const sceneForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'scene') return null
  return (document.scenes ?? []).find((s) => s.sceneId === state.selection.focus!.id) ?? null
})

const connectionForm = useFocusForm((document) => {
  if (state.selection.focus?.kind !== 'connection') return null
  return document.connections.find((c) => c.connectionId === state.selection.focus!.id) ?? null
})

const node = computed<MapNode | null>(() => nodeForm.form.value)

/** 允许车头方向用角度编辑，内部换算弧度（正 X 为零、逆时针为正）。 */
const headingDeg = ref<number | ''>('')
watch(
  node,
  (value) => {
    headingDeg.value =
      value?.allowedHeadingRad === null || value?.allowedHeadingRad === undefined
        ? ''
        : Number(radToDeg(value.allowedHeadingRad).toFixed(1))
  },
  { immediate: true }
)

const headingHint = computed(() => {
  if (headingDeg.value === '') return '不限制车头方向（留空表示不限）'
  return `弧度 ${degToRad(Number(headingDeg.value)).toFixed(3)} rad`
})

const edgeLength = computed(() => {
  const form = edgeForm.form.value
  const document = doc.value
  if (!form || !document) return 0
  return edgeLengthM(form, nodeIndex(document))
})

const stationBinding = computed(() => {
  const value = nodeForm.form.value
  return value && doc.value ? stationBindingFor(doc.value, value.nodeId) : undefined
})

const mapOptions = computed(() => Object.keys(state.documents).sort())

const focusedStationKey = computed(() =>
  doc.value && stationForm.form.value ? stationFocusId(doc.value.mapId, stationForm.form.value) : ''
)

/** 删除当前节点（节点级联删除关联边，可撤销）。 */
function deleteNode(): void {
  const form = nodeForm.form.value
  if (!form) return
  focusObject('node', form.nodeId)
  deleteSelection()
}

function commitNode(): void {
  if (nodeForm.form.value) saveNode(cloneJson(nodeForm.form.value))
}

function commitHeading(): void {
  const form = nodeForm.form.value
  if (!form) return
  form.allowedHeadingRad = headingDeg.value === '' ? null : degToRad(Number(headingDeg.value))
  commitNode()
}

function commitEdge(): void {
  const form = edgeForm.form.value
  if (!form) return
  saveEdge(cloneJson(form))
}

/** 直线转三次贝塞尔：控制点落在 1/3、2/3 处，用户再拖动控制点弯折。 */
function makeCurve(): void {
  const form = edgeForm.form.value
  const document = doc.value
  if (!form || !document) return
  const nodes = nodeIndex(document)
  const from = nodes.get(form.fromNodeId)
  const to = nodes.get(form.toNodeId)
  if (!from || !to) return
  form.geometryPoints = buildEdgeGeometry(
    { x: from.pose.xM, y: from.pose.yM },
    { x: to.pose.xM, y: to.pose.yM },
    { x: (from.pose.xM + to.pose.xM) / 2, y: (from.pose.yM + to.pose.yM) / 2 }
  )
  commitEdge()
}

/** 拉直：恢复为两端点几何（控制点丢弃）。 */
function makeStraight(): void {
  const form = edgeForm.form.value
  const document = doc.value
  if (!form || !document) return
  const nodes = nodeIndex(document)
  const from = nodes.get(form.fromNodeId)
  const to = nodes.get(form.toNodeId)
  if (!from || !to) return
  form.geometryPoints = [
    { xM: from.pose.xM, yM: from.pose.yM },
    { xM: to.pose.xM, yM: to.pose.yM }
  ]
  commitEdge()
}

/** CSV 字段转换为数组（空串表示为空数组）。 */
function csvToList(value: string): string[] {
  return value
    .split(/[,，\s]+/)
    .map((v) => v.trim())
    .filter(Boolean)
}

function listToCsv(values: string[] | undefined): string {
  return (values ?? []).join(', ')
}

/** 从输入事件取字符串值（模板内避免 TS 断言）。 */
function inputValue(ev: Event): string {
  return (ev.target as HTMLInputElement).value
}

function setNodeActions(ev: Event): void {
  const form = nodeForm.form.value
  if (!form) return
  form.allowedActions = csvToList(inputValue(ev))
  commitNode()
}

function setEdgeMaxLoad(ev: Event): void {
  const form = edgeForm.form.value
  if (!form) return
  const raw = inputValue(ev)
  form.maxLoadKg = raw === '' ? null : Number(raw)
  commitEdge()
}

function setEdgeCsv(field: 'allowedVehicleTypes' | 'conflictGroupIds', ev: Event): void {
  const form = edgeForm.form.value
  if (!form) return
  form[field] = csvToList(inputValue(ev))
  commitEdge()
}

function setSceneCsv(field: 'allowedVehicleTypes' | 'mapIds', ev: Event): void {
  const form = sceneForm.form.value
  if (!form) return
  form[field] = csvToList(inputValue(ev))
  commitScene()
}

function setConnectionCsv(field: 'physicalResourceIds' | 'allowedVehicleTypes', ev: Event): void {
  const form = connectionForm.form.value
  if (!form) return
  form[field] = csvToList(inputValue(ev))
  commitConnection()
}

function commitGroup(): void {
  if (groupForm.form.value) saveConflictGroup(cloneJson(groupForm.form.value))
}

function commitStation(): void {
  if (stationForm.form.value) {
    saveStation(stationForm.original.value, cloneJson(stationForm.form.value))
  }
}

function commitRegion(): void {
  if (regionForm.form.value) saveRegion(cloneJson(regionForm.form.value))
}

function commitScene(): void {
  if (sceneForm.form.value) saveScene(cloneJson(sceneForm.form.value))
}

function commitConnection(): void {
  if (connectionForm.form.value) saveConnection(cloneJson(connectionForm.form.value))
}

function addRegionVertex(): void {
  const form = regionForm.form.value
  if (!form) return
  form.polygon.push({ xM: 0, yM: 0 })
  commitRegion()
}

function removeRegionVertex(index: number): void {
  const form = regionForm.form.value
  if (!form || form.polygon.length <= 3) return
  form.polygon.splice(index, 1)
  commitRegion()
}

function addSceneEntry(): void {
  const form = sceneForm.form.value
  const document = doc.value
  if (!form || !document) return
  form.entryPoints.push({ mapId: document.mapId, nodeId: document.nodes[0]?.nodeId ?? '' })
  commitScene()
}

function removeSceneEntry(index: number): void {
  const form = sceneForm.form.value
  if (!form) return
  form.entryPoints.splice(index, 1)
  commitScene()
}

/** 表格/列表删除：先定位再走统一删除逻辑（保留引用级联与撤销）。 */
function deleteFocused(kind: 'group' | 'station' | 'region' | 'scene' | 'connection', id: string): void {
  focusObject(kind, id)
  deleteSelection()
}

function focusStation(station: ExternalStationBinding): void {
  if (doc.value) focusObject('station', stationFocusId(doc.value.mapId, station))
}
</script>

<template>
  <div v-if="!doc" class="empty">加载草稿后编辑节点、边与配置。</div>
  <div v-else>
    <div class="status-line" :class="state.status.kind">{{ state.status.text }}</div>

    <!-- 节点属性 -->
    <section v-if="nodeForm.form.value" class="section">
      <h3>节点 {{ nodeForm.form.value.nodeId }}</h3>
      <div class="field">
        <label>节点 ID</label>
        <input :value="nodeForm.form.value.nodeId" readonly />
      </div>
      <div class="field">
        <label>坐标（米）</label>
        <input
          :value="`${nodeForm.form.value.pose.xM.toFixed(2)}, ${nodeForm.form.value.pose.yM.toFixed(2)}`"
          readonly
        />
        <span class="hint">在画布拖动节点调整位置（边端点随动）。</span>
      </div>
      <div class="field">
        <label>用途 purpose</label>
        <select v-model="nodeForm.form.value.purpose" @change="commitNode">
          <option v-for="option in NODE_PURPOSE_OPTIONS" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>等待容量</label>
        <input v-model.number="nodeForm.form.value.waitingCapacity" type="number" min="0" step="1" @change="commitNode" />
        <span class="hint">0 表示仅可通过，不可排队等待。</span>
      </div>
      <div class="field">
        <label>允许车头方向</label>
        <input v-model.number="headingDeg" type="number" step="5" placeholder="留空=不限" @change="commitHeading" />
        <span class="hint">{{ headingHint }}</span>
      </div>
      <div class="field">
        <label>转向约束</label>
        <select v-model="nodeForm.form.value.turnConstraint" @change="commitNode">
          <option v-for="option in TURN_CONSTRAINT_OPTIONS" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>工位点 ID</label>
        <input v-model="nodeForm.form.value.stationPointId" @change="commitNode" />
      </div>
      <div class="field">
        <label>允许动作</label>
        <input
          :value="listToCsv(nodeForm.form.value.allowedActions)"
          placeholder="如 lift,drop"
          @change="setNodeActions"
        />
      </div>
      <div v-if="stationBinding" class="field">
        <label>外部工位</label>
        <input
          :value="`${stationBinding.externalStationCode} · 层 ${stationBinding.layer}`"
          readonly
        />
      </div>
      <div class="btn-row">
        <button class="btn" @click="setStationPoint(nodeForm.form.value.nodeId)">设为工位点</button>
        <button class="btn danger" @click="deleteNode">删除节点</button>
      </div>
      <span v-if="stationBinding" class="hint">双击画布节点也可设为工位点。</span>
    </section>

    <!-- 边属性 -->
    <section v-else-if="edgeForm.form.value" class="section">
      <h3>边 {{ edgeForm.form.value.edgeId }}</h3>
      <div class="field">
        <label>边 ID</label>
        <input :value="edgeForm.form.value.edgeId" readonly />
      </div>
      <div class="field">
        <label>端点</label>
        <input :value="`${edgeForm.form.value.fromNodeId} → ${edgeForm.form.value.toNodeId}`" readonly />
      </div>
      <div class="field">
        <label>路段 segmentId</label>
        <input v-model="edgeForm.form.value.segmentId" @change="commitEdge" />
        <span class="hint">同一物理路段的两个方向共用 segmentId。</span>
      </div>
      <div class="field">
        <label>道路等级</label>
        <select v-model="edgeForm.form.value.roadClass" @change="commitEdge">
          <option v-for="option in ROAD_CLASS_OPTIONS" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>通行方向</label>
        <select v-model="edgeForm.form.value.travelDirection" @change="commitEdge">
          <option v-for="option in TRAVEL_DIRECTION_OPTIONS" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>限速 m/s</label>
        <input v-model.number="edgeForm.form.value.speedLimitMps" type="number" min="0.1" step="0.1" @change="commitEdge" />
      </div>
      <div class="field">
        <label>左宽度 m</label>
        <input v-model.number="edgeForm.form.value.leftWidthM" type="number" min="0" step="0.1" @change="commitEdge" />
      </div>
      <div class="field">
        <label>右宽度 m</label>
        <input v-model.number="edgeForm.form.value.rightWidthM" type="number" min="0" step="0.1" @change="commitEdge" />
      </div>
      <div class="field">
        <label>最大载荷 kg</label>
        <input
          :value="edgeForm.form.value.maxLoadKg ?? ''"
          type="number"
          min="0"
          @change="setEdgeMaxLoad"
        />
      </div>
      <div class="field">
        <label>允许车型</label>
        <input
          :value="listToCsv(edgeForm.form.value.allowedVehicleTypes)"
          @change="setEdgeCsv('allowedVehicleTypes', $event)"
        />
      </div>
      <div class="field">
        <label>冲突组</label>
        <input
          :value="listToCsv(edgeForm.form.value.conflictGroupIds)"
          @change="setEdgeCsv('conflictGroupIds', $event)"
        />
      </div>
      <div class="field">
        <label>展示长度</label>
        <input :value="`${edgeLength.toFixed(2)} m（服务端重算）`" readonly />
      </div>
      <h3>几何 geometryPoints</h3>
      <p class="small muted">
        当前 {{ edgeForm.form.value.geometryPoints?.length === 4 ? '三次贝塞尔（4 点）' : '直线（2 点）' }}；
        端点由节点位置决定，曲线仅编辑中间控制点。
      </p>
      <div v-if="edgeForm.form.value.geometryPoints?.length === 4" class="geometry">
        <div
          v-for="(point, index) in edgeForm.form.value.geometryPoints"
          :key="index"
          class="point-row"
        >
          <span class="small muted">P{{ index }}</span>
          <input
            v-model.number="point.xM"
            type="number"
            step="0.1"
            :readonly="index === 0 || index === 3"
            @change="commitEdge"
          />
          <input
            v-model.number="point.yM"
            type="number"
            step="0.1"
            :readonly="index === 0 || index === 3"
            @change="commitEdge"
          />
          <span class="small muted">{{ index === 0 || index === 3 ? '端点' : '控制' }}</span>
        </div>
      </div>
      <div class="btn-row">
        <button class="btn" :disabled="edgeForm.form.value.geometryPoints?.length === 4" @click="makeCurve">
          转为曲线
        </button>
        <button class="btn ghost" :disabled="edgeForm.form.value.geometryPoints?.length !== 4" @click="makeStraight">
          拉直
        </button>
        <button class="btn danger" @click="focusObject('edge', edgeForm.form.value!.edgeId); deleteSelection()">删除边</button>
      </div>
    </section>

    <!-- 冲突组 -->
    <section v-else-if="groupForm.form.value" class="section">
      <h3>冲突组 {{ groupForm.form.value.conflictGroupId }}</h3>
      <div class="field">
        <label>ID</label>
        <input :value="groupForm.form.value.conflictGroupId" readonly />
      </div>
      <div class="field">
        <label>物理资源</label>
        <input v-model="groupForm.form.value.physicalResourceId" @change="commitGroup" />
      </div>
      <div class="field">
        <label>所属域</label>
        <input v-model="groupForm.form.value.ownerDomainId" @change="commitGroup" />
      </div>
      <div class="field">
        <label>容量</label>
        <input v-model.number="groupForm.form.value.capacity" type="number" min="0" step="1" @change="commitGroup" />
        <span class="hint">同一窄道正反向边应引用同一物理资源，容量按全站记账。</span>
      </div>
      <button class="btn danger" @click="deleteFocused('group', groupForm.form.value.conflictGroupId)">删除冲突组</button>
    </section>

    <!-- 工位 -->
    <section v-else-if="stationForm.form.value" class="section">
      <h3>工位 {{ stationForm.form.value.externalStationCode }}</h3>
      <div class="field">
        <label>sourceId</label>
        <input v-model="stationForm.form.value.sourceId" @change="commitStation" />
      </div>
      <div class="field">
        <label>外部站码</label>
        <input v-model="stationForm.form.value.externalStationCode" @change="commitStation" />
      </div>
      <div class="field">
        <label>业务层 layer</label>
        <input v-model.number="stationForm.form.value.layer" type="number" min="1" step="1" @change="commitStation" />
        <span class="hint">业务层与物理楼层（ground floorId）相互独立。</span>
      </div>
      <div class="field">
        <label>工位点 ID</label>
        <input v-model="stationForm.form.value.stationPointId" @change="commitStation" />
        <span class="hint">须与某个节点的 stationPointId 一致；节点的工位点 ID 在同一表单内维护。</span>
      </div>
      <div class="field">
        <label>外部资源 ID</label>
        <input v-model="stationForm.form.value.externalResourceId" @change="commitStation" />
      </div>
      <button class="btn danger" @click="deleteFocused('station', focusedStationKey)">
        删除工位
      </button>
    </section>

    <!-- 区域 -->
    <section v-else-if="regionForm.form.value" class="section">
      <h3>区域 {{ regionForm.form.value.regionId }}</h3>
      <div class="field">
        <label>ID</label>
        <input :value="regionForm.form.value.regionId" readonly />
      </div>
      <div class="field">
        <label>类型</label>
        <select v-model="regionForm.form.value.regionType" @change="commitRegion">
          <option v-for="option in REGION_TYPE_OPTIONS" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>限速 m/s</label>
        <input v-model.number="regionForm.form.value.speedLimitMps" type="number" min="0" step="0.1" @change="commitRegion" />
      </div>
      <div class="field">
        <label>备注</label>
        <input v-model="regionForm.form.value.note" @change="commitRegion" />
      </div>
      <h3>多边形顶点</h3>
      <div v-for="(point, index) in regionForm.form.value.polygon" :key="index" class="point-row">
        <span class="small muted">V{{ index }}</span>
        <input v-model.number="point.xM" type="number" step="0.1" @change="commitRegion" />
        <input v-model.number="point.yM" type="number" step="0.1" @change="commitRegion" />
        <button class="btn small" :disabled="regionForm.form.value.polygon.length <= 3" @click="removeRegionVertex(index)">×</button>
      </div>
      <div class="btn-row">
        <button class="btn" @click="addRegionVertex">增加顶点</button>
        <button class="btn danger" @click="deleteFocused('region', regionForm.form.value.regionId)">删除区域</button>
      </div>
    </section>

    <!-- 场景 -->
    <section v-else-if="sceneForm.form.value" class="section">
      <h3>场景 {{ sceneForm.form.value.sceneId }}</h3>
      <div class="field">
        <label>ID</label>
        <input :value="sceneForm.form.value.sceneId" readonly />
      </div>
      <div class="field">
        <label>名称</label>
        <input v-model="sceneForm.form.value.name" @change="commitScene" />
      </div>
      <div class="field">
        <label>允许车型</label>
        <input
          :value="listToCsv(sceneForm.form.value.allowedVehicleTypes)"
          @change="setSceneCsv('allowedVehicleTypes', $event)"
        />
      </div>
      <div class="field">
        <label>引用地图</label>
        <input
          :value="listToCsv(sceneForm.form.value.mapIds)"
          @change="setSceneCsv('mapIds', $event)"
        />
      </div>
      <h3>场景入口</h3>
      <div v-for="(entry, index) in sceneForm.form.value.entryPoints" :key="index" class="point-row scene-entry">
        <span class="small muted">E{{ index }}</span>
        <select v-model="entry.mapId" @change="commitScene">
          <option v-for="mapId in mapOptions" :key="mapId" :value="mapId">{{ mapId }}</option>
        </select>
        <input v-model="entry.nodeId" placeholder="nodeId" @change="commitScene" />
        <button class="btn small" @click="removeSceneEntry(index)">×</button>
      </div>
      <div class="btn-row">
        <button class="btn" @click="addSceneEntry">增加入口</button>
        <button class="btn danger" @click="deleteFocused('scene', sceneForm.form.value.sceneId)">删除场景</button>
      </div>
    </section>

    <!-- 跨图／跨层连接 -->
    <section v-else-if="connectionForm.form.value" class="section">
      <h3>连接 {{ connectionForm.form.value.connectionId }}</h3>
      <div class="field">
        <label>ID</label>
        <input :value="connectionForm.form.value.connectionId" readonly />
      </div>
      <div class="field">
        <label>类型</label>
        <select v-model="connectionForm.form.value.connectionType" @change="commitConnection">
          <option v-for="option in CONNECTION_TYPE_OPTIONS" :key="option.value" :value="option.value">
            {{ option.label }}
          </option>
        </select>
      </div>
      <div class="field">
        <label>源地图/节点</label>
        <div class="pair">
          <select v-model="connectionForm.form.value.fromMapId" @change="commitConnection">
            <option v-for="mapId in mapOptions" :key="mapId" :value="mapId">{{ mapId }}</option>
          </select>
          <input v-model="connectionForm.form.value.fromNodeId" @change="commitConnection" />
        </div>
      </div>
      <div class="field">
        <label>目标地图/节点</label>
        <div class="pair">
          <select v-model="connectionForm.form.value.toMapId" @change="commitConnection">
            <option v-for="mapId in mapOptions" :key="mapId" :value="mapId">{{ mapId }}</option>
          </select>
          <input v-model="connectionForm.form.value.toNodeId" @change="commitConnection" />
        </div>
      </div>
      <div class="field">
        <label>源/目标域</label>
        <div class="pair">
          <input v-model="connectionForm.form.value.fromDomainId" @change="commitConnection" />
          <input v-model="connectionForm.form.value.toDomainId" @change="commitConnection" />
        </div>
      </div>
      <div class="field">
        <label>进梯等待点</label>
        <input v-model="connectionForm.form.value.fromWaitNodeId" @change="commitConnection" />
      </div>
      <div class="field">
        <label>出梯等待点</label>
        <input v-model="connectionForm.form.value.toWaitNodeId" @change="commitConnection" />
      </div>
      <div class="field">
        <label>设施/方向</label>
        <div class="pair">
          <input v-model="connectionForm.form.value.facilityId" @change="commitConnection" />
          <input v-model="connectionForm.form.value.direction" placeholder="UP/DOWN" @change="commitConnection" />
        </div>
      </div>
      <div class="field">
        <label>物理资源</label>
        <input
          :value="listToCsv(connectionForm.form.value.physicalResourceIds)"
          @change="setConnectionCsv('physicalResourceIds', $event)"
        />
      </div>
      <div class="field">
        <label>允许车型</label>
        <input
          :value="listToCsv(connectionForm.form.value.allowedVehicleTypes)"
          @change="setConnectionCsv('allowedVehicleTypes', $event)"
        />
      </div>
      <button
        class="btn danger"
        @click="deleteFocused('connection', connectionForm.form.value.connectionId)"
      >
        删除连接
      </button>    </section>

    <section v-else class="section">
      <div class="empty">在画布或下方清单中选择节点、边、区域、工位、场景或连接。</div>
    </section>

    <div class="status-line" v-if="readOnly">
      只读：当前账号或文档被服务端限制写操作；文档级只读可使用“在新区块重建”。
    </div>

    <!-- 对象清单：无论是否选中都可用于浏览与新增 -->
    <details class="section" open>
      <summary>冲突组（{{ doc.conflictGroups.length }}）</summary>
      <div class="btn-row">
        <button class="btn small" :disabled="readOnly" @click="addConflictGroup">新增冲突组</button>
      </div>
      <table class="grid">
        <thead><tr><th>ID</th><th>物理资源</th><th>容量</th><th></th></tr></thead>
        <tbody>
          <tr v-for="group in doc.conflictGroups" :key="group.conflictGroupId">
            <td class="mono" @click="focusObject('group', group.conflictGroupId)">{{ group.conflictGroupId }}</td>
            <td>{{ group.physicalResourceId }}</td>
            <td>{{ group.capacity }}</td>
            <td><button class="btn small danger" :disabled="readOnly" @click="deleteFocused('group', group.conflictGroupId)">删</button></td>
          </tr>
        </tbody>
      </table>
    </details>

    <details class="section">
      <summary>工位映射（{{ doc.externalStations.length }}）</summary>
      <div class="btn-row">
        <button class="btn small" :disabled="readOnly" @click="addStation">新增工位</button>
      </div>
      <table class="grid">
        <thead><tr><th>站码</th><th>层</th><th>节点</th><th></th></tr></thead>
        <tbody>
          <tr v-for="station in doc.externalStations" :key="stationFocusId(doc.mapId, station)">
            <td class="mono" @click="focusStation(station)">{{ station.externalStationCode }}</td>
            <td>{{ station.layer }}</td>
            <td>{{ station.stationPointId || '—' }}</td>
            <td>
              <button class="btn small danger" :disabled="readOnly" @click="deleteFocused('station', stationFocusId(doc.mapId, station))">删</button>
            </td>
          </tr>
        </tbody>
      </table>
    </details>

    <details class="section">
      <summary>区域（{{ (doc.regions ?? []).length }}）</summary>
      <div class="btn-row">
        <button class="btn small" :disabled="readOnly" @click="addRegion()">新增区域</button>
        <span class="small muted">画布区域工具可绘制多边形。</span>
      </div>
      <table class="grid">
        <thead><tr><th>ID</th><th>类型</th><th>顶点</th><th></th></tr></thead>
        <tbody>
          <tr v-for="region in doc.regions ?? []" :key="region.regionId">
            <td class="mono" @click="focusObject('region', region.regionId)">{{ region.regionId }}</td>
            <td>{{ region.regionType }}</td>
            <td>{{ region.polygon.length }}</td>
            <td><button class="btn small danger" :disabled="readOnly" @click="deleteFocused('region', region.regionId)">删</button></td>
          </tr>
        </tbody>
      </table>
    </details>

    <details class="section">
      <summary>场景（{{ (doc.scenes ?? []).length }}）</summary>
      <div class="btn-row">
        <button class="btn small" :disabled="readOnly" @click="addScene">新增场景</button>
      </div>
      <table class="grid">
        <thead><tr><th>ID</th><th>名称</th><th>入口</th><th></th></tr></thead>
        <tbody>
          <tr v-for="scene in doc.scenes ?? []" :key="scene.sceneId">
            <td class="mono" @click="focusObject('scene', scene.sceneId)">{{ scene.sceneId }}</td>
            <td>{{ scene.name }}</td>
            <td>{{ scene.entryPoints.length }}</td>
            <td><button class="btn small danger" :disabled="readOnly" @click="deleteFocused('scene', scene.sceneId)">删</button></td>
          </tr>
        </tbody>
      </table>
    </details>

    <details class="section">
      <summary>跨图／跨层连接（{{ doc.connections.length }}）</summary>
      <div class="btn-row">
        <button class="btn small" :disabled="readOnly" @click="addConnection">新增连接</button>
      </div>
      <table class="grid">
        <thead><tr><th>ID</th><th>路径</th><th>类型</th><th></th></tr></thead>
        <tbody>
          <tr v-for="conn in doc.connections" :key="conn.connectionId">
            <td class="mono" @click="focusObject('connection', conn.connectionId)">{{ conn.connectionId }}</td>
            <td>{{ conn.fromMapId }}/{{ conn.fromNodeId }} → {{ conn.toMapId }}/{{ conn.toNodeId }}</td>
            <td>{{ conn.connectionType ?? '—' }}</td>
            <td>
              <button class="btn small danger" :disabled="readOnly" @click="deleteFocused('connection', conn.connectionId)">删</button>
            </td>
          </tr>
        </tbody>
      </table>
    </details>
  </div>
</template>

<style scoped>
.pair {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 4px;
}

.scene-entry {
  grid-template-columns: 18px 1fr 1fr 22px;
}

details.section {
  border-top: 1px solid var(--line);
  padding-top: 6px;
}

details.section > summary {
  cursor: pointer;
  font-size: 12px;
  font-weight: 600;
  color: #334155;
  margin-bottom: 4px;
}

details.section table.grid {
  margin-top: 4px;
}

.geometry {
  margin-bottom: 4px;
}
</style>
