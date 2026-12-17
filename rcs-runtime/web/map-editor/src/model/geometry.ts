/** 世界坐标点（米）或屏幕坐标点（CSS 像素）。 */
export interface Vec2 {
  x: number
  y: number
}

/** 视口变换：屏幕坐标 = 世界坐标(米) × scale + offset（CSS 像素）。 */
export interface Viewport {
  scale: number
  offsetX: number
  offsetY: number
}

export interface Rect {
  x: number
  y: number
  width: number
  height: number
}

/** 世界坐标（米）转屏幕坐标（CSS 像素）。 */
export function worldToScreen(p: Vec2, view: Viewport): Vec2 {
  return { x: p.x * view.scale + view.offsetX, y: p.y * view.scale + view.offsetY }
}

/** 屏幕坐标转世界坐标；与 worldToScreen 互为逆变换。 */
export function screenToWorld(p: Vec2, view: Viewport): Vec2 {
  return { x: (p.x - view.offsetX) / view.scale, y: (p.y - view.offsetY) / view.scale }
}

/** 以屏幕某点为锚缩放，保证锚点下的世界坐标不动。 */
export function zoomAt(view: Viewport, factor: number, anchor: Vec2): Viewport {
  const before = screenToWorld(anchor, view)
  const scale = Math.min(16, Math.max(0.02, view.scale * factor))
  return {
    scale,
    offsetX: anchor.x - before.x * scale,
    offsetY: anchor.y - before.y * scale
  }
}

/** 按网格步长吸附单个坐标值。 */
export function snapValue(value: number, step: number): number {
  if (step <= 0) return value
  return Math.round(value / step) * step
}

/** 按网格吸附世界坐标点。 */
export function snapPoint(p: Vec2, step: number): Vec2 {
  return { x: snapValue(p.x, step), y: snapValue(p.y, step) }
}

/** 避免 -0 在界面显示为 "-0.00"。 */
export function normalizeZero(value: number): number {
  return Object.is(value, -0) ? 0 : value
}

/** 三次贝塞尔曲线在参数 t 处的点。 */
export function cubicAt(p0: Vec2, c1: Vec2, c2: Vec2, p3: Vec2, t: number): Vec2 {
  const u = 1 - t
  const a = u * u * u
  const b = 3 * u * u * t
  const c = 3 * u * t * t
  const d = t * t * t
  return {
    x: a * p0.x + b * c1.x + c * c2.x + d * p3.x,
    y: a * p0.y + b * c1.y + c * c2.y + d * p3.y
  }
}

/**
 * 把控制点序列离散成折线：
 * 2 点为直线；4 点为三次贝塞尔（按视口误差取固定采样，提交长度由服务端重算）。
 */
export function sampleGeometry(points: Vec2[], samples = 32): Vec2[] {
  if (points.length < 2) return points.slice()
  if (points.length === 2) return points.slice()
  if (points.length === 4) {
    const [p0, c1, c2, p3] = points
    const out: Vec2[] = []
    for (let i = 0; i <= samples; i++) out.push(cubicAt(p0, c1, c2, p3, i / samples))
    return out
  }
  return points.slice()
}

/** 折线总长度（米）。 */
export function polylineLengthM(points: Vec2[]): number {
  let total = 0
  for (let i = 1; i < points.length; i++) {
    total += Math.hypot(points[i].x - points[i - 1].x, points[i].y - points[i - 1].y)
  }
  return total
}

/** 点到线段距离（屏幕像素命中测试与测距共用）。 */
export function distancePointToSegment(p: Vec2, a: Vec2, b: Vec2): number {
  const dx = b.x - a.x
  const dy = b.y - a.y
  const lenSq = dx * dx + dy * dy
  if (lenSq === 0) return Math.hypot(p.x - a.x, p.y - a.y)
  let t = ((p.x - a.x) * dx + (p.y - a.y) * dy) / lenSq
  t = Math.max(0, Math.min(1, t))
  return Math.hypot(p.x - (a.x + t * dx), p.y - (a.y + t * dy))
}

/** 折线命中测试：返回点到折线的最短距离。 */
export function distanceToPolyline(p: Vec2, polyline: Vec2[]): number {
  let best = Infinity
  for (let i = 1; i < polyline.length; i++) {
    best = Math.min(best, distancePointToSegment(p, polyline[i - 1], polyline[i]))
  }
  if (polyline.length === 1) best = Math.hypot(p.x - polyline[0].x, p.y - polyline[0].y)
  return best
}

/** 射线法判断点是否在多边形内（区域命中与区域自相交提示）。 */
export function pointInPolygon(p: Vec2, polygon: Vec2[]): boolean {
  let inside = false
  for (let i = 0, j = polygon.length - 1; i < polygon.length; j = i++) {
    const a = polygon[i]
    const b = polygon[j]
    const intersect =
      a.y > p.y !== b.y > p.y && p.x < ((b.x - a.x) * (p.y - a.y)) / (b.y - a.y || Number.EPSILON) + a.x
    if (intersect) inside = !inside
  }
  return inside
}

/** 多边形是否包含某点（区域选中与区域绘制校验）。 */
export function polygonContains(polygon: Vec2[], p: Vec2): boolean {
  return pointInPolygon(p, polygon)
}

/** 折线或多边形的包围盒。 */
export function boundsOf(points: Vec2[]): Rect {
  if (points.length === 0) return { x: 0, y: 0, width: 0, height: 0 }
  let minX = Infinity
  let minY = Infinity
  let maxX = -Infinity
  let maxY = -Infinity
  for (const p of points) {
    minX = Math.min(minX, p.x)
    minY = Math.min(minY, p.y)
    maxX = Math.max(maxX, p.x)
    maxY = Math.max(maxY, p.y)
  }
  return { x: minX, y: minY, width: maxX - minX, height: maxY - minY }
}

/** 让全部要素铺满视口（留边距），用于切图后的初始视图与“适配”按钮。 */
export function fitViewport(
  points: Vec2[],
  width: number,
  height: number,
  padding = 48
): Viewport {
  if (points.length === 0 || width <= 0 || height <= 0) {
    return { scale: 40, offsetX: width / 2, offsetY: height / 2 }
  }
  const b = boundsOf(points)
  const usableW = Math.max(1, width - padding * 2)
  const usableH = Math.max(1, height - padding * 2)
  const scale = Math.min(usableW / Math.max(b.width, 0.001), usableH / Math.max(b.height, 0.001), 120)
  const clamped = Math.max(0.05, scale)
  return {
    scale: clamped,
    offsetX: width / 2 - (b.x + b.width / 2) * clamped,
    offsetY: height / 2 - (b.y + b.height / 2) * clamped
  }
}

/**
 * 二次贝塞尔转三次控制点：B(0.5) 精确等于 Q。
 * 曲线工具仅让用户拖动一个“弯度点”，内部换算成两个三次控制点。
 */
export function quadraticToCubic(p0: Vec2, q: Vec2, p3: Vec2): { c1: Vec2; c2: Vec2 } {
  return {
    c1: { x: p0.x + (2 / 3) * (q.x - p0.x), y: p0.y + (2 / 3) * (q.y - p0.y) },
    c2: { x: p3.x + (2 / 3) * (q.x - p3.x), y: p3.y + (2 / 3) * (q.y - p3.y) }
  }
}

export function normalizeRad(rad: number): number {
  const twoPi = Math.PI * 2
  let r = rad % twoPi
  if (r < 0) r += twoPi
  return r
}

export function radToDeg(rad: number): number {
  return (normalizeRad(rad) * 180) / Math.PI
}

export function degToRad(deg: number): number {
  return (deg * Math.PI) / 180
}
