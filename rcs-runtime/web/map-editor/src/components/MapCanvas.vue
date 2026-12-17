<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch, watchEffect } from 'vue'
import type { MapEdge, MapNode } from '../api/contracts'
import {
  currentDocument,
  state,
  selectNode,
  selectEdge,
  selectInRect,
  clearSelection,
  createNodeAt,
  connectNodes,
  moveSelectedNodes,
  setStationPoint,
  addRegion,
  deleteSelection,
  focusObject,
  undo,
  redo
} from '../store/editor'
import {
  buildEdgeGeometry,
  edgePolyline,
  nodeIndex,
  nodePoint,
  regionLabelPoint,
  segmentKey,
  segmentRepresentatives
} from '../model/doc'
import {
  distanceToPolyline,
  fitViewport,
  pointInPolygon,
  sampleGeometry,
  screenToWorld,
  snapPoint,
  snapValue,
  worldToScreen,
  zoomAt,
  type Vec2
} from '../model/geometry'
import type { Tool } from '../store/editor'

interface PendingConnect {
  tool: 'line' | 'curve'
  phase: 'start' | 'end' | 'bulge'
  fromId: string
  toId?: string
}

const canvasEl = ref<HTMLCanvasElement | null>(null)
const wrapEl = ref<HTMLDivElement | null>(null)
const size = reactive({ w: 0, h: 0 })

/** 画布交互临时状态（不进入撤销栈，提交时才生成命令）。 */
const local = reactive({
  cursor: null as Vec2 | null,
  world: null as Vec2 | null,
  hoverNodeId: '',
  snap: null as Vec2 | null,
  pending: null as PendingConnect | null,
  region: [] as Vec2[],
  rubber: null as { start: Vec2; end: Vec2 } | null,
  drag: null as { start: Vec2; offset: Vec2 } | null,
  pan: null as { start: Vec2; offsetX: number; offsetY: number } | null,
  space: false
})

const NODE_COLORS: Record<string, string> = {
  TRANSIT: '#64748b',
  STATION: '#15803d',
  PARKING: '#2563eb',
  CHARGING: '#b45309',
  DOCK: '#7e22ce',
  ON_RAMP: '#0f766e',
  WAIT: '#475569'
}

const REGION_COLORS: Record<string, { fill: string; stroke: string }> = {
  STORAGE: { fill: 'rgba(37, 99, 235, 0.07)', stroke: '#2563eb' },
  SPEED_LIMIT: { fill: 'rgba(217, 119, 6, 0.08)', stroke: '#d97706' },
  NO_ENTRY: { fill: 'rgba(220, 38, 38, 0.08)', stroke: '#dc2626' },
  ON_RAMP_ACCESS: { fill: 'rgba(15, 118, 110, 0.08)', stroke: '#0f766e' },
  DISPLAY: { fill: 'rgba(100, 116, 139, 0.06)', stroke: '#64748b' }
}

const cursorStyle = computed(() => {
  if (local.pan) return 'grabbing'
  if (state.tool === 'pan' || local.space) return 'grab'
  if (state.tool === 'select') return local.hoverNodeId ? 'move' : 'default'
  return 'crosshair'
})

const hint = computed(() => {
  if (state.readonly) return '只读模式：可查看、校验与预览，不能修改地图。'
  switch (state.tool) {
    case 'select':
      return '单击选择，Shift 多选；拖动节点移动；空白处拖动框选；滚轮缩放，中键/空格平移；双击节点设为工位点。'
    case 'pan':
      return '拖动平移画布，滚轮缩放。'
    case 'point':
      return '单击空白处新增节点（开启吸附时按网格/邻近节点对齐）。'
    case 'line':
      return '点击起点与终点生成有向边，可连续绘制；点击空白自动补点；Esc 结束。'
    case 'curve':
      return '依次点击起点、终点，再点击弯度点生成三次贝塞尔曲线；Esc 取消。'
    case 'region':
      return '单击添加区域顶点，双击或 Enter 完成（至少 3 点）；Esc 取消。'
    default:
      return ''
  }
})

function ensureCanvas(): CanvasRenderingContext2D | null {
  const canvas = canvasEl.value
  if (!canvas) return null
  const dpr = window.devicePixelRatio || 1
  const pw = Math.max(1, Math.round(size.w * dpr))
  const ph = Math.max(1, Math.round(size.h * dpr))
  if (canvas.width !== pw || canvas.height !== ph) {
    canvas.width = pw
    canvas.height = ph
  }
  const ctx = canvas.getContext('2d')
  if (!ctx) return null
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
  return ctx
}

function strokePolyline(ctx: CanvasRenderingContext2D, points: Vec2[]): void {
  if (points.length < 2) return
  ctx.beginPath()
  ctx.moveTo(points[0].x, points[0].y)
  for (let i = 1; i < points.length; i++) ctx.lineTo(points[i].x, points[i].y)
  ctx.stroke()
}

/** 像素宽度按比例尺换算，限制在可读范围内，避免大图粗成一片。 */
function widthPx(meters: number): number {
  return Math.min(26, Math.max(3, meters * state.view.scale * 0.5))
}

/** 箭头：按屏幕折线在指定比例位置绘制方向三角。 */
function drawArrow(ctx: CanvasRenderingContext2D, points: Vec2[], at: number, color: string): void {
  if (points.length < 2) return
  const index = Math.min(points.length - 2, Math.max(0, Math.floor((points.length - 1) * at)))
  const a = points[index]
  const b = points[index + 1]
  const angle = Math.atan2(b.y - a.y, b.x - a.x)
  const cx = (a.x + b.x) / 2
  const cy = (a.y + b.y) / 2
  const sizePx = 6
  ctx.fillStyle = color
  ctx.beginPath()
  ctx.moveTo(cx + Math.cos(angle) * sizePx, cy + Math.sin(angle) * sizePx)
  ctx.lineTo(cx + Math.cos(angle + 2.6) * sizePx, cy + Math.sin(angle + 2.6) * sizePx)
  ctx.lineTo(cx + Math.cos(angle - 2.6) * sizePx, cy + Math.sin(angle - 2.6) * sizePx)
  ctx.closePath()
  ctx.fill()
}

/** 全量重绘：网格 → 区域 → 边 → 路线 → 工位 → 节点 → 标注 → 交互提示。 */
function draw(): void {
  const ctx = ensureCanvas()
  if (!ctx) return
  const view = state.view
  const doc = currentDocument()
  ctx.clearRect(0, 0, size.w, size.h)
  ctx.fillStyle = '#f8fafc'
  ctx.fillRect(0, 0, size.w, size.h)

  if (!doc) {
    ctx.fillStyle = '#94a3b8'
    ctx.font = '13px system-ui, sans-serif'
    ctx.textAlign = 'center'
    ctx.fillText('新建或加载草稿后开始编辑地图', size.w / 2, size.h / 2)
    return
  }

  const nodes = nodeIndex(doc)
  ctx.textAlign = 'left'
  ctx.textBaseline = 'middle'

  // 网格：步长随缩放翻倍，保证屏幕密度稳定。
  if (state.layers.grid) {
    let step = Math.max(0.001, state.gridSize)
    while (step * view.scale < 8) step *= 2
    const left = (0 - view.offsetX) / view.scale
    const right = (size.w - view.offsetX) / view.scale
    const top = (0 - view.offsetY) / view.scale
    const bottom = (size.h - view.offsetY) / view.scale
    const major = step * 5
    ctx.lineWidth = 1
    for (let x = Math.ceil(left / step) * step; x <= right; x += step) {
      const sx = Math.round(worldToScreen({ x, y: 0 }, view).x) + 0.5
      const isMajor = Math.abs(x / major - Math.round(x / major)) < 1e-6
      ctx.strokeStyle = isMajor ? '#dbe3ee' : '#eef2f8'
      ctx.beginPath()
      ctx.moveTo(sx, 0)
      ctx.lineTo(sx, size.h)
      ctx.stroke()
      if (isMajor && step * view.scale > 42) {
        ctx.fillStyle = '#94a3b8'
        ctx.font = '10px system-ui, sans-serif'
        ctx.fillText(`${x.toFixed(0)}m`, sx + 3, 12)
      }
    }
    for (let y = Math.ceil(top / step) * step; y <= bottom; y += step) {
      const sy = Math.round(worldToScreen({ x: 0, y }, view).y) + 0.5
      const isMajor = Math.abs(y / major - Math.round(y / major)) < 1e-6
      ctx.strokeStyle = isMajor ? '#dbe3ee' : '#eef2f8'
      ctx.beginPath()
      ctx.moveTo(0, sy)
      ctx.lineTo(size.w, sy)
      ctx.stroke()
      if (isMajor && step * view.scale > 42) {
        ctx.fillStyle = '#94a3b8'
        ctx.font = '10px system-ui, sans-serif'
        ctx.fillText(`${y.toFixed(0)}m`, 3, sy - 6)
      }
    }
  }

  // 区域（在边下层）。
  if (state.layers.regions) {
    for (const region of doc.regions ?? []) {
      if (region.polygon.length < 2) continue
      const points = region.polygon.map((p) => worldToScreen({ x: p.xM, y: p.yM }, view))
      const style = REGION_COLORS[region.regionType] ?? REGION_COLORS.DISPLAY
      const selected = state.selection.focus?.kind === 'region' && state.selection.focus.id === region.regionId
      ctx.beginPath()
      ctx.moveTo(points[0].x, points[0].y)
      for (let i = 1; i < points.length; i++) ctx.lineTo(points[i].x, points[i].y)
      ctx.closePath()
      ctx.fillStyle = style.fill
      ctx.fill()
      ctx.strokeStyle = selected ? '#f59e0b' : style.stroke
      ctx.lineWidth = selected ? 2.4 : 1.2
      ctx.setLineDash(region.regionType === 'NO_ENTRY' ? [6, 4] : [])
      ctx.stroke()
      ctx.setLineDash([])
      const label = worldToScreen(regionLabelPoint(region), view)
      ctx.fillStyle = style.stroke
      ctx.font = '11px system-ui, sans-serif'
      ctx.fillText(`${region.regionId}${region.speedLimitMps ? ` ${region.speedLimitMps}m/s` : ''}`, label.x + 4, label.y - 8)
    }
  }

  // 道路：同一 segmentId 只画一条代表线，宽度表示左右可行宽度。
  const selectedEdgeIds = new Set(state.selection.edgeIds)
  for (const rep of segmentRepresentatives(doc)) {
    const edge = rep.edge
    const polyline = edgePolyline(edge, nodes)
    if (polyline.length < 2) continue
    const screen = polyline.map((p) => worldToScreen(p, view))
    const selected = doc.edges.some((e) => selectedEdgeIds.has(e.edgeId) && segmentKey(e) === rep.segmentId)
    const totalWidth = (edge.leftWidthM ?? 0) + (edge.rightWidthM ?? 0)
    if (totalWidth > 0 && view.scale > 3) {
      ctx.strokeStyle = selected ? 'rgba(245, 158, 11, 0.25)' : 'rgba(148, 163, 184, 0.25)'
      ctx.lineWidth = widthPx(totalWidth)
      ctx.lineCap = 'round'
      strokePolyline(ctx, screen)
    }
    const color = selected ? '#f59e0b' : edge.roadClass === 'MAIN' ? '#1d4ed8' : '#64748b'
    ctx.strokeStyle = color
    ctx.lineWidth = edge.roadClass === 'MAIN' ? 2.4 : 1.7
    ctx.lineCap = 'round'
    strokePolyline(ctx, screen)
    if (edge.travelDirection === 'BACKWARD') {
      drawArrow(ctx, screen, 0.5, color)
    } else if (edge.travelDirection === 'BIDIRECTIONAL') {
      drawArrow(ctx, screen, 0.65, color)
      const reversed = screen.slice().reverse()
      drawArrow(ctx, reversed, 0.65, color)
    } else {
      drawArrow(ctx, screen, 0.55, color)
    }
    if (state.layers.labels && view.scale > 12) {
      const mid = screen[Math.floor(screen.length / 2)]
      ctx.fillStyle = '#475569'
      ctx.font = '10px system-ui, sans-serif'
      ctx.fillText(rep.segmentId, mid.x + 4, mid.y - 8)
    }
  }

  // 路线预览高亮（仅当前地图的图内边；跨图连接在预览面板列出）。
  if (state.route) {
    for (const segment of state.route.segments) {
      if (segment.kind !== 'EDGE' || segment.mapId !== doc.mapId) continue
      const edge = doc.edges.find((e) => e.edgeId === segment.objectId)
      if (!edge) continue
      const screen = edgePolyline(edge, nodes).map((p) => worldToScreen(p, view))
      ctx.strokeStyle = 'rgba(22, 163, 74, 0.35)'
      ctx.lineWidth = 9
      ctx.lineCap = 'round'
      strokePolyline(ctx, screen)
      ctx.strokeStyle = '#16a34a'
      ctx.lineWidth = 2.2
      ctx.setLineDash([7, 4])
      strokePolyline(ctx, screen)
      ctx.setLineDash([])
    }
  }

  // 工位标记：菱形 + 外部站码与业务层。
  if (state.layers.stations) {
    for (const station of doc.externalStations) {
      const node = doc.nodes.find((n) => n.stationPointId === station.stationPointId)
      if (!node) continue
      const p = worldToScreen(nodePoint(node), view)
      ctx.save()
      ctx.translate(p.x, p.y)
      ctx.rotate(Math.PI / 4)
      ctx.fillStyle = '#15803d'
      ctx.fillRect(-4, -4, 8, 8)
      ctx.restore()
      ctx.fillStyle = '#166534'
      ctx.font = '10px system-ui, sans-serif'
      ctx.fillText(`${station.externalStationCode}·L${station.layer}`, p.x + 7, p.y + 11)
    }
  }

  // 节点与标签。
  for (const node of doc.nodes) {
    const p = worldToScreen(nodePoint(node), view)
    const selected =
      state.selection.nodeIds.includes(node.nodeId) ||
      (state.selection.focus?.kind === 'node' && state.selection.focus.id === node.nodeId)
    const hovered = local.hoverNodeId === node.nodeId
    const color = NODE_COLORS[node.purpose ?? 'TRANSIT'] ?? '#64748b'
    ctx.beginPath()
    ctx.arc(p.x, p.y, selected ? 6 : 4.2, 0, Math.PI * 2)
    ctx.fillStyle = color
    ctx.fill()
    if (selected) {
      ctx.strokeStyle = '#f59e0b'
      ctx.lineWidth = 2.4
      ctx.stroke()
    } else if (hovered) {
      ctx.strokeStyle = '#0ea5e9'
      ctx.lineWidth = 1.6
      ctx.stroke()
    }
    if (node.allowedHeadingRad !== undefined && node.allowedHeadingRad !== null) {
      const rad = node.allowedHeadingRad
      ctx.strokeStyle = '#0f766e'
      ctx.lineWidth = 1.4
      ctx.beginPath()
      ctx.moveTo(p.x, p.y)
      ctx.lineTo(p.x + Math.cos(rad) * 12, p.y - Math.sin(rad) * 12)
      ctx.stroke()
    }
    if (state.layers.labels && view.scale > 8) {
      ctx.fillStyle = '#334155'
      ctx.font = '10px system-ui, sans-serif'
      ctx.fillText(node.nodeId, p.x + 7, p.y - 7)
    }
  }

  // 拖动预览：选中节点与关联边按位移画虚线。
  if (local.drag && (local.drag.offset.x !== 0 || local.drag.offset.y !== 0)) {
    const ids = new Set(state.selection.nodeIds)
    ctx.strokeStyle = 'rgba(37, 99, 235, 0.75)'
    ctx.setLineDash([5, 4])
    ctx.lineWidth = 1.6
    for (const edge of doc.edges) {
      if (!ids.has(edge.fromNodeId) && !ids.has(edge.toNodeId)) continue
      const screen = edgePolyline(edge, nodes).map((p) =>
        worldToScreen({ x: p.x + local.drag!.offset.x, y: p.y + local.drag!.offset.y }, view)
      )
      strokePolyline(ctx, screen)
    }
    for (const id of ids) {
      const node = nodes.get(id)
      if (!node) continue
      const p = worldToScreen(
        { x: node.pose.xM + local.drag.offset.x, y: node.pose.yM + local.drag.offset.y },
        view
      )
      ctx.beginPath()
      ctx.arc(p.x, p.y, 5, 0, Math.PI * 2)
      ctx.stroke()
    }
    ctx.setLineDash([])
  }

  // 连线／曲线预览。
  if (local.pending) {
    const from = nodes.get(local.pending.fromId)
    const targetScreen = local.snap ? worldToScreen(local.snap, view) : local.cursor
    if (from && targetScreen) {
      const fromScreen = worldToScreen(nodePoint(from), view)
      ctx.strokeStyle = '#2563eb'
      ctx.setLineDash([6, 4])
      ctx.lineWidth = 1.6
      if (local.pending.tool === 'curve' && local.pending.phase === 'bulge' && local.pending.toId) {
        const to = nodes.get(local.pending.toId)
        if (to && local.snap) {
          const geometry = buildEdgeGeometry(nodePoint(from), nodePoint(to), local.snap)
          const screen = sampleGeometry(geometry.map((p) => ({ x: p.xM, y: p.yM })), 32).map((p) =>
            worldToScreen(p, view)
          )
          strokePolyline(ctx, screen)
        }
      } else {
        ctx.beginPath()
        ctx.moveTo(fromScreen.x, fromScreen.y)
        ctx.lineTo(targetScreen.x, targetScreen.y)
        ctx.stroke()
      }
      ctx.setLineDash([])
    }
  }

  // 区域绘制预览。
  if (local.region.length > 0) {
    const screen = local.region.map((p) => worldToScreen(p, view))
    ctx.strokeStyle = '#0f766e'
    ctx.fillStyle = 'rgba(15, 118, 110, 0.08)'
    ctx.lineWidth = 1.6
    ctx.beginPath()
    ctx.moveTo(screen[0].x, screen[0].y)
    for (let i = 1; i < screen.length; i++) ctx.lineTo(screen[i].x, screen[i].y)
    if (local.snap) {
      const cursor = worldToScreen(local.snap, view)
      ctx.lineTo(cursor.x, cursor.y)
    }
    ctx.stroke()
    for (const p of screen) {
      ctx.beginPath()
      ctx.arc(p.x, p.y, 3, 0, Math.PI * 2)
      ctx.fillStyle = '#0f766e'
      ctx.fill()
    }
  }

  // 框选矩形。
  if (local.rubber) {
    const x = Math.min(local.rubber.start.x, local.rubber.end.x)
    const y = Math.min(local.rubber.start.y, local.rubber.end.y)
    const w = Math.abs(local.rubber.end.x - local.rubber.start.x)
    const h = Math.abs(local.rubber.end.y - local.rubber.start.y)
    ctx.fillStyle = 'rgba(37, 99, 235, 0.08)'
    ctx.fillRect(x, y, w, h)
    ctx.strokeStyle = '#2563eb'
    ctx.setLineDash([4, 3])
    ctx.lineWidth = 1
    ctx.strokeRect(x, y, w, h)
    ctx.setLineDash([])
  }

  // 吸附提示。
  if (local.snap) {
    const p = worldToScreen(local.snap, view)
    ctx.strokeStyle = '#0ea5e9'
    ctx.lineWidth = 1.2
    ctx.beginPath()
    ctx.moveTo(p.x - 6, p.y)
    ctx.lineTo(p.x + 6, p.y)
    ctx.moveTo(p.x, p.y - 6)
    ctx.lineTo(p.x, p.y + 6)
    ctx.stroke()
    ctx.fillStyle = '#0369a1'
    ctx.font = '10px system-ui, sans-serif'
    ctx.fillText(`${local.snap.x.toFixed(2)}, ${local.snap.y.toFixed(2)} m`, p.x + 8, p.y + 16)
  }

  // 比例尺。
  if (view.scale > 0) {
    const meters = 1
    const px = meters * view.scale
    const bx = size.w - 24 - px
    const by = size.h - 20
    if (px <= size.w - 48) {
      ctx.strokeStyle = '#475569'
      ctx.lineWidth = 1.4
      ctx.beginPath()
      ctx.moveTo(bx, by)
      ctx.lineTo(bx + px, by)
      ctx.moveTo(bx, by - 4)
      ctx.lineTo(bx, by + 4)
      ctx.moveTo(bx + px, by - 4)
      ctx.lineTo(bx + px, by + 4)
      ctx.stroke()
      ctx.fillStyle = '#475569'
      ctx.font = '10px system-ui, sans-serif'
      ctx.fillText('1 m', bx + px / 2 - 8, by - 8)
    }
  }
}

function screenPoint(ev: PointerEvent | WheelEvent | MouseEvent): Vec2 {
  const rect = canvasEl.value?.getBoundingClientRect()
  return { x: ev.clientX - (rect?.left ?? 0), y: ev.clientY - (rect?.top ?? 0) }
}

function findNodeAt(screen: Vec2): MapNode | null {
  const doc = currentDocument()
  if (!doc) return null
  let best: MapNode | null = null
  let bestDist = 10
  for (const node of doc.nodes) {
    const p = worldToScreen(nodePoint(node), state.view)
    const dist = Math.hypot(p.x - screen.x, p.y - screen.y)
    if (dist < bestDist) {
      best = node
      bestDist = dist
    }
  }
  return best
}

function findEdgeAt(screen: Vec2): MapEdge | null {
  const doc = currentDocument()
  if (!doc) return null
  const nodes = nodeIndex(doc)
  let best: MapEdge | null = null
  let bestDist = 7
  for (const edge of doc.edges) {
    const polyline = edgePolyline(edge, nodes, 20).map((p) => worldToScreen(p, state.view))
    const dist = distanceToPolyline(screen, polyline)
    if (dist < bestDist) {
      best = edge
      bestDist = dist
    }
  }
  return best
}

/** 吸附顺序：邻近节点 → 网格（设计 §4.1）。 */
function snapWorld(world: Vec2, screen: Vec2, excludeNodeId?: string): Vec2 {
  if (!state.snapEnabled) return world
  const doc = currentDocument()
  if (doc) {
    const threshold = 11 / state.view.scale
    let nearest: MapNode | null = null
    let distance = threshold
    for (const node of doc.nodes) {
      if (node.nodeId === excludeNodeId) continue
      const d = Math.hypot(node.pose.xM - world.x, node.pose.yM - world.y)
      if (d < distance) {
        nearest = node
        distance = d
      }
    }
    if (nearest) return nodePoint(nearest)
  }
  void screen
  return snapPoint(world, state.gridSize)
}

/** 连线落点：已有节点复用，空白处按吸附补点。 */
function resolveNode(world: Vec2, screen: Vec2): string | null {
  const existing = findNodeAt(screen)
  if (existing) return existing.nodeId
  const p = snapWorld(world, screen)
  return createNodeAt(p.x, p.y)
}

function cancelPending(): void {
  local.pending = null
  local.region = []
}

/** 完成区域绘制（至少 3 点），一次点击确认生成一条命令。 */
function finishRegion(): void {
  if (local.region.length >= 3) {
    addRegion(local.region)
  } else if (local.region.length > 0) {
    state.status = { text: '区域至少需要 3 个顶点', kind: 'warn' }
  }
  local.region = []
}

function handleLineClick(world: Vec2, screen: Vec2): void {
  if (state.readonly) return
  if (!local.pending) {
    const nodeId = resolveNode(world, screen)
    if (!nodeId) return
    local.pending = { tool: 'line', phase: 'start', fromId: nodeId }
    selectNode(nodeId)
    return
  }
  const fromId = local.pending.fromId
  const nodeId = resolveNode(world, screen)
  if (!nodeId) return
  if (nodeId === fromId) {
    local.pending = null
    return
  }
  connectNodes(fromId, nodeId)
  // 连续绘制：下一段从当前终点继续。
  local.pending = { tool: 'line', phase: 'start', fromId: nodeId }
}

function handleCurveClick(world: Vec2, screen: Vec2): void {
  if (state.readonly) return
  const pending = local.pending
  if (!pending) {
    const nodeId = resolveNode(world, screen)
    if (!nodeId) return
    local.pending = { tool: 'curve', phase: 'end', fromId: nodeId }
    selectNode(nodeId)
    return
  }
  if (pending.phase === 'end') {
    const nodeId = resolveNode(world, screen)
    if (!nodeId || nodeId === pending.fromId) return
    local.pending = { ...pending, phase: 'bulge', toId: nodeId }
    return
  }
  if (pending.phase === 'bulge' && pending.toId) {
    connectNodes(pending.fromId, pending.toId, snapWorld(world, screen))
    local.pending = null
  }
}

function onPointerDown(ev: PointerEvent): void {
  if (ev.button === 2) {
    cancelPending()
    return
  }
  const screen = screenPoint(ev)
  const world = screenToWorld(screen, state.view)
  if (ev.button === 1 || state.tool === 'pan' || local.space) {
    local.pan = { start: screen, offsetX: state.view.offsetX, offsetY: state.view.offsetY }
    canvasEl.value?.setPointerCapture(ev.pointerId)
    ev.preventDefault()
    return
  }
  if (ev.button !== 0) return
  canvasEl.value?.setPointerCapture(ev.pointerId)

  if (state.tool === 'select') {
    const node = findNodeAt(screen)
    if (node) {
      if (!state.selection.nodeIds.includes(node.nodeId) || ev.shiftKey) {
        selectNode(node.nodeId, ev.shiftKey)
      }
      if (!state.readonly) local.drag = { start: world, offset: { x: 0, y: 0 } }
      return
    }
    const edge = findEdgeAt(screen)
    if (edge) {
      selectEdge(edge.edgeId, ev.shiftKey)
      return
    }
    const doc = currentDocument()
    if (doc) {
      for (let i = (doc.regions ?? []).length - 1; i >= 0; i--) {
        const region = doc.regions![i]
        if (pointInPolygon(world, region.polygon.map((p) => ({ x: p.xM, y: p.yM })))) {
          focusObject('region', region.regionId)
          return
        }
      }
    }
    local.rubber = { start: screen, end: screen }
    return
  }

  if (state.tool === 'point') {
    const p = snapWorld(world, screen)
    createNodeAt(p.x, p.y)
    return
  }
  if (state.tool === 'line') {
    handleLineClick(world, screen)
    return
  }
  if (state.tool === 'curve') {
    handleCurveClick(world, screen)
    return
  }
  if (state.tool === 'region') {
    if (ev.detail > 1) {
      finishRegion()
      return
    }
    local.region.push(snapWorld(world, screen))
  }
}

function onPointerMove(ev: PointerEvent): void {
  const screen = screenPoint(ev)
  const world = screenToWorld(screen, state.view)
  local.cursor = screen
  local.world = world

  if (local.pan) {
    state.view = {
      ...state.view,
      offsetX: local.pan.offsetX + (screen.x - local.pan.start.x),
      offsetY: local.pan.offsetY + (screen.y - local.pan.start.y)
    }
    return
  }
  if (local.drag) {
    const dx = world.x - local.drag.start.x
    const dy = world.y - local.drag.start.y
    const step = state.snapEnabled ? state.gridSize : 0
    local.drag.offset = {
      x: step > 0 ? snapValue(dx, step) : dx,
      y: step > 0 ? snapValue(dy, step) : dy
    }
    return
  }
  const hoverNode = findNodeAt(screen)
  local.hoverNodeId = hoverNode?.nodeId ?? ''
  if (state.tool === 'line' || state.tool === 'curve' || state.tool === 'point' || state.tool === 'region') {
    local.snap = snapWorld(world, screen, local.pending?.fromId)
  } else {
    local.snap = null
  }
  if (local.rubber) local.rubber.end = screen
}

function onPointerUp(ev: PointerEvent): void {  if (local.pan) {
    local.pan = null
    return
  }
  if (local.drag) {
    const offset = local.drag.offset
    local.drag = null
    if (offset.x !== 0 || offset.y !== 0) moveSelectedNodes(offset.x, offset.y)
    return
  }
  if (local.rubber) {
    const x1 = Math.min(local.rubber.start.x, local.rubber.end.x)
    const y1 = Math.min(local.rubber.start.y, local.rubber.end.y)
    const x2 = Math.max(local.rubber.start.x, local.rubber.end.x)
    const y2 = Math.max(local.rubber.start.y, local.rubber.end.y)
    local.rubber = null
    if (x2 - x1 < 3 && y2 - y1 < 3) {
      clearSelection()
      return
    }
    const doc = currentDocument()
    if (!doc) return
    const nodes = nodeIndex(doc)
    const nodeIds = doc.nodes
      .filter((n) => {
        const p = worldToScreen(nodePoint(n), state.view)
        return p.x >= x1 && p.x <= x2 && p.y >= y1 && p.y <= y2
      })
      .map((n) => n.nodeId)
    const edgeIds = doc.edges
      .filter((e) => {
        const polyline = edgePolyline(e, nodes, 12).map((p) => worldToScreen(p, state.view))
        return polyline.every((p) => p.x >= x1 && p.x <= x2 && p.y >= y1 && p.y <= y2)
      })
      .map((e) => e.edgeId)
    selectInRect(nodeIds, edgeIds, ev.shiftKey)
  }
}

/** 指针取消（触控中断/窗口失焦）时放弃拖动与框选，不产生编辑命令。 */
function onPointerCancel(): void {
  local.pan = null
  local.drag = null
  local.rubber = null
}

function onDblClick(ev: MouseEvent): void {
  if (state.tool === 'region') {
    finishRegion()
    return
  }
  if (state.tool !== 'select') return
  const screen = screenPoint(ev)
  const node = findNodeAt(screen)
  if (node) setStationPoint(node.nodeId)
}

function onWheel(ev: WheelEvent): void {
  ev.preventDefault()
  const screen = screenPoint(ev)
  const factor = Math.exp(-ev.deltaY * 0.0015)
  state.view = zoomAt(state.view, factor, screen)
}

function onContextMenu(ev: MouseEvent): void {
  ev.preventDefault()
  cancelPending()
}

function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el) return false
  return (
    el.tagName === 'INPUT' ||
    el.tagName === 'TEXTAREA' ||
    el.tagName === 'SELECT' ||
    el.isContentEditable
  )
}

function onKeyDown(ev: KeyboardEvent): void {
  if (ev.code === 'Space' && !isTypingTarget(ev.target)) {
    local.space = true
    ev.preventDefault()
    return
  }
  if (isTypingTarget(ev.target)) return
  const ctrl = ev.ctrlKey || ev.metaKey
  if (ctrl && ev.key.toLowerCase() === 'z') {
    ev.preventDefault()
    if (ev.shiftKey) redo()
    else undo()
    return
  }
  if (ctrl && ev.key.toLowerCase() === 'y') {
    ev.preventDefault()
    redo()
    return
  }
  if (ev.key === 'Delete' || ev.key === 'Backspace') {
    ev.preventDefault()
    deleteSelection()
    return
  }
  if (ev.key === 'Escape') {
    cancelPending()
    return
  }
  if (ev.key === 'Enter') {
    if (local.region.length >= 3) finishRegion()
    return
  }
  const shortcuts: Record<string, Tool> = {
    v: 'select',
    h: 'pan',
    p: 'point',
    l: 'line',
    c: 'curve',
    r: 'region'
  }
  const tool = shortcuts[ev.key.toLowerCase()]
  if (tool) {
    state.tool = tool
    cancelPending()
  }
  if (ev.key.toLowerCase() === 'f') fitView()
}

function onKeyUp(ev: KeyboardEvent): void {
  if (ev.code === 'Space') local.space = false
}

/** 适配全部要素到视口。 */
function fitView(): void {
  const doc = currentDocument()
  if (!doc || size.w === 0 || size.h === 0) return
  const points: Vec2[] = []
  for (const node of doc.nodes) points.push(nodePoint(node))
  for (const region of doc.regions ?? []) points.push(...region.polygon.map((p) => ({ x: p.xM, y: p.yM })))
  const nodes = nodeIndex(doc)
  for (const edge of doc.edges) points.push(...edgePolyline(edge, nodes, 8))
  if (points.length === 0) {
    state.view = { scale: 40, offsetX: size.w / 2, offsetY: size.h / 2 }
    return
  }
  state.view = fitViewport(points, size.w, size.h)
}

function zoomBy(factor: number): void {
  state.view = zoomAt(state.view, factor, { x: size.w / 2, y: size.h / 2 })
}

let observer: ResizeObserver | null = null

onMounted(() => {
  const wrap = wrapEl.value
  if (wrap) {
    observer = new ResizeObserver((entries) => {
      const rect = entries[0].contentRect
      size.w = rect.width
      size.h = rect.height
    })
    observer.observe(wrap)
  }
  const canvas = canvasEl.value
  canvas?.addEventListener('wheel', onWheel, { passive: false })
  window.addEventListener('keydown', onKeyDown)
  window.addEventListener('keyup', onKeyUp)
  if (currentDocument()) fitView()
})

onBeforeUnmount(() => {
  observer?.disconnect()
  canvasEl.value?.removeEventListener('wheel', onWheel)
  window.removeEventListener('keydown', onKeyDown)
  window.removeEventListener('keyup', onKeyUp)
})

// 状态或交互变化即重绘（Canvas 2D 指令式绘制，依赖由 draw 内部读取自动收集）。
watchEffect(() => draw())

// 切换地图后自动适配视图。
watch(
  () => state.currentMapId,
  () => {
    local.pending = null
    local.region = []
    clearSelection()
    setTimeout(fitView, 0)
  }
)

// 切换工具时取消未完成的绘制。
watch(
  () => state.tool,
  () => {
    local.pending = null
    local.region = []
    local.snap = null
  }
)
</script>

<template>
  <section class="canvas-panel">
    <div class="canvas-toolbar">
      <button class="btn small" :class="{ active: state.tool === 'select' }" @click="state.tool = 'select'">选择 V</button>
      <button class="btn small" :class="{ active: state.tool === 'pan' }" @click="state.tool = 'pan'">平移 H</button>
      <button class="btn small" :class="{ active: state.tool === 'point' }" @click="state.tool = 'point'">点 P</button>
      <button class="btn small" :class="{ active: state.tool === 'line' }" @click="state.tool = 'line'">线 L</button>
      <button class="btn small" :class="{ active: state.tool === 'curve' }" @click="state.tool = 'curve'">曲线 C</button>
      <button class="btn small" :class="{ active: state.tool === 'region' }" @click="state.tool = 'region'">区域 R</button>
      <span class="sep"></span>
      <label><input v-model="state.snapEnabled" type="checkbox" /> 吸附</label>
      <label>网格 <input v-model.number="state.gridSize" type="number" min="0.1" step="0.5" /> m</label>
      <span class="sep"></span>
      <label><input v-model="state.layers.grid" type="checkbox" /> 网格层</label>
      <label><input v-model="state.layers.labels" type="checkbox" /> 标注</label>
      <label><input v-model="state.layers.regions" type="checkbox" /> 区域</label>
      <label><input v-model="state.layers.stations" type="checkbox" /> 工位</label>
      <span class="sep"></span>
      <button class="btn small" title="缩小" @click="zoomBy(1 / 1.25)">−</button>
      <span class="small muted">{{ Math.round(state.view.scale) }} px/m</span>
      <button class="btn small" title="放大" @click="zoomBy(1.25)">＋</button>
      <button class="btn small" title="适配要素（F）" @click="fitView">适配</button>
      <span class="sep"></span>
      <button class="btn small danger" :disabled="state.readonly" @click="deleteSelection">删除选中</button>
      <span class="spacer"></span>
      <span v-if="local.pending" class="badge warn">绘制中，Esc 结束</span>
      <span v-if="local.region.length > 0" class="badge warn">区域顶点 {{ local.region.length }}</span>
    </div>
    <div ref="wrapEl" class="canvas-wrap">
      <canvas
        ref="canvasEl"
        :style="{ cursor: cursorStyle }"
        @pointerdown="onPointerDown"
        @pointermove="onPointerMove"
        @pointerup="onPointerUp"
        @pointercancel="onPointerCancel"
        @dblclick="onDblClick"
        @contextmenu="onContextMenu"
      ></canvas>
      <div class="canvas-hint">{{ hint }}</div>
    </div>
  </section>
</template>

<style scoped>
.canvas-panel {
  display: flex;
  flex-direction: column;
  min-height: 0;
  height: 100%;
}

.canvas-toolbar .spacer {
  flex: 1;
}
</style>
