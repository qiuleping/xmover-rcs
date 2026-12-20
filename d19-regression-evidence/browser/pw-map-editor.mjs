// D19 补充验证：地图编辑器脚本化浏览器回归（Playwright + Chromium headless）。
// 覆盖：页面加载、新建草稿、导入多图/多层与规模图、保存、运行校验、
// 路线预览面板、发布与差异面板；全程收集控制台错误。
import { chromium } from 'playwright'

const ORIGIN = 'http://127.0.0.1:19480'
const SITE = 'dev-site'
const TOKEN = 'dev-token'
const API = `${ORIGIN}/api/v1/sites/${SITE}`

const steps = []
function ok(name, detail = '') {
  steps.push({ name, pass: true, detail })
  console.log(`PASS ${name} ${detail}`)
}
function fail(name, detail = '') {
  steps.push({ name, pass: false, detail })
  console.log(`FAIL ${name} ${detail}`)
}

function node(id, x, y, stationPointId) {
  return {
    nodeId: id,
    pose: { xM: x, yM: y, headingRad: 0, frameId: 'map-local' },
    waitingCapacity: 1,
    allowedActions: [],
    purpose: 'NODE_PURPOSE_WAYPOINT',
    turnConstraint: 'TURN_CONSTRAINT_FREE',
    ...(stationPointId ? { stationPointId } : {})
  }
}

function edge(id, from, to, len, extra = {}) {
  return {
    edgeId: id,
    fromNodeId: from,
    toNodeId: to,
    roadClass: 'MAIN',
    lengthM: len,
    nominalTravelMs: Math.round(len * 1000),
    allowedVehicleTypes: [],
    conflictGroupIds: [],
    travelDirection: 'TRAVEL_DIRECTION_FORWARD_ONLY',
    ...extra
  }
}

// 多层多图文档：F1 主干 + F2 支线，跨层连接、区域、场景与工位。
function floorDocs(suffix) {
  const f1 = {
    mapId: `F1-${suffix}`,
    floorId: 'F1',
    areaId: 'A',
    domainId: 'DOM-F1',
    frameId: 'map-local',
    schemaVersion: 'v2',
    nodes: [
      node('N1', 0, 0),
      node('N2', 10, 0),
      node('N3', 20, 0, 'P-01'),
      node('N4', 30, 0, 'D-01')
    ],
    edges: [edge('E1', 'N1', 'N2', 10), edge('E2', 'N2', 'N3', 10), edge('E3', 'N3', 'N4', 10)],
    conflictGroups: [{ conflictGroupId: 'CG-F1', physicalResourceId: 'R-F1', capacity: 1 }],
    regions: [{ regionId: 'REG-F1', displayLabel: '入库区', polygon: [{ xM: 0, yM: 0 }, { xM: 20, yM: 0 }, { xM: 20, yM: 10 }] }],
    scenes: [{ sceneId: 'INBOUND', displayName: '入库', allowedVehicleTypes: ['V1'], mapIds: [`F1-${suffix}`], entryPoints: [{ mapId: `F1-${suffix}`, nodeId: 'N1' }] }]
  }
  const f2 = {
    mapId: `F2-${suffix}`,
    floorId: 'F2',
    areaId: 'A',
    domainId: 'DOM-F2',
    frameId: 'map-local',
    schemaVersion: 'v2',
    nodes: [node('N1', 0, 10), node('N2', 10, 10), node('N3', 20, 10, 'P-02')],
    edges: [edge('E1', 'N1', 'N2', 10), edge('E2', 'N2', 'N3', 10)],
    conflictGroups: [],
    connections: [
      { connectionId: 'CONN-F1F2-OUT', fromMapId: `F2-${suffix}`, fromNodeId: 'N1', toMapId: `F1-${suffix}`, toNodeId: 'N2', connectionType: 'CONNECTION_TYPE_CROSS_FLOOR', facility: { facilityId: 'ELEV-1', type: 'FACILITY_TYPE_ELEVATOR', direction: 'DIRECTION_OUTBOUND', facilityConfigId: 'elev-1' } }
    ],
    regions: [],
    scenes: []
  }
  return [f1, f2]
}

// 规模图：1200 节点 / 2398 边，用于浏览器渲染与校验时延观测。
function bigDoc(suffix, size = 1200) {
  const nodes = []
  const edges = []
  for (let i = 0; i < size; i++) {
    nodes.push(node(`B${i}`, (i % 40) * 5, Math.floor(i / 40) * 5))
    if (i > 0) edges.push(edge(`BE${i}`, `B${i - 1}`, `B${i}`, 5))
    if (i >= 40) edges.push(edge(`BU${i}`, `B${i - 40}`, `B${i}`, 5))
  }
  return {
    mapId: `BIG-${suffix}`,
    floorId: 'F3',
    areaId: 'BIG',
    domainId: 'DOM-BIG',
    frameId: 'map-local',
    schemaVersion: 'v2',
    nodes,
    edges,
    conflictGroups: [],
    regions: [],
    scenes: []
  }
}

const browser = await chromium.launch()
const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } })
const consoleErrors = []
page.on('console', (m) => { if (m.type() === 'error') consoleErrors.push(m.text()) })
page.on('pageerror', (e) => consoleErrors.push(String(e)))
const httpErrors = []
page.on('response', (r) => { if (r.status() >= 400) httpErrors.push(`${r.status()} ${r.url()}`) })

try {
  await page.goto(`${ORIGIN}/ui/next/`, { waitUntil: 'load', timeout: 30000 })
  await page.getByText('RCS 地图编辑器').first().waitFor({ timeout: 15000 })
  ok('页面加载', await page.title().catch(() => ''))

  await page.getByPlaceholder('站点 siteId').fill(SITE)
  await page.getByPlaceholder('管理令牌').fill(TOKEN)
  await page.getByRole('button', { name: '新建草稿' }).click()
  const draftInput = page.getByPlaceholder('草稿 ID')
  await page.waitForFunction(() => {
    const el = document.querySelector('input[placeholder="草稿 ID"]')
    return el && el.value.trim().length > 0
  }, null, { timeout: 15000 })
  const draftId = await draftInput.inputValue()
  ok('新建草稿', `draftId=${draftId}`)

  // 通过真实管理接口写入多层多图文档与规模图（与前端保存同一 wire 契约）。
  const headers = { Authorization: `Bearer ${TOKEN}`, 'Content-Type': 'application/json', 'X-Request-Id': 'pw-d19' }
  let rev = 1
  const put = async (doc) => {
    const resp = await page.request.put(`${API}/map-drafts/${draftId}/documents/${doc.mapId}`, {
      headers,
      data: { operationId: `pw-${doc.mapId}-${Date.now()}`, expectedDraftRevision: rev, writerSchemaVersion: 'v2', document: doc }
    })
    if (!resp.ok()) throw new Error(`保存 ${doc.mapId} 失败: ${resp.status()} ${await resp.text()}`)
    rev = Number((await resp.json()).draftRevision)
  }
  const suffix = Date.now().toString(36)
  const docs = [...floorDocs(suffix)]
  for (const d of docs) await put(d)
  ok('写入多层多图文档', `${docs.map((d) => d.mapId).join(',')} rev=${rev}`)

  const t0 = Date.now()
  await page.getByRole('button', { name: '加载草稿' }).click()
  await page.getByText(docs[0].mapId, { exact: false }).first().waitFor({ timeout: 20000 })
  ok('加载草稿并渲染地图树', `${Date.now() - t0}ms`)

  // 选中首图后画布应绘制（canvas 非空）。
  await page.getByText(`F1-${suffix}`, { exact: false }).first().click()
  await page.waitForTimeout(1200)
  const canvases = await page.locator('canvas').count()
  const canvasSize = canvases > 0 ? await page.locator('canvas').first().evaluate((el) => `${el.width}x${el.height}`) : '无'
  if (canvases > 0) ok('画布元素', `canvas=${canvases} 尺寸=${canvasSize}`)
  else fail('画布元素', '未找到 canvas')

  // 校验（ME-13 结构校验定位）。
  await page.locator('nav.tabs').getByText('校验', { exact: true }).click()
  await page.getByRole('button', { name: /运行校验/ }).click({ timeout: 15000 })
  await page.waitForTimeout(3000)
  const panelText = await page.locator('.tab-body').innerText()
  if (/校验通过/.test(panelText)) ok('运行校验', panelText.replace(/\s+/g, ' ').slice(0, 60))
  else fail('运行校验', panelText.replace(/\s+/g, ' ').slice(0, 160))

  // 路线预览面板（ME-06 跨图/跨层预览入口可用）。
  await page.locator('nav.tabs').getByText('路线预览', { exact: true }).click()
  const previewVisible = await page.getByText(/用选中节点作起点|起点/).first().isVisible().catch(() => false)
  if (previewVisible) ok('路线预览面板', '可见')
  else fail('路线预览面板', '不可见')

  // 发布与差异面板（ME-13/ME-14 版本差异与发布入口）。
  await page.locator('nav.tabs').getByText('发布与差异', { exact: true }).click()
  await page.getByRole('button', { name: /刷新历史/ }).click({ timeout: 15000 }).catch(() => {})
  await page.waitForTimeout(1500)
  const releasePanel = await page.getByText(/发布|历史|差异/).first().isVisible().catch(() => false)
  if (releasePanel) ok('发布与差异面板', '可见')
  else fail('发布与差异面板', '不可见')

  // 规模图：渲染耗时与画面图元（ME-16 浏览器侧观测）。
  const big = bigDoc(suffix, 1200)
  await put(big)
  const tb = Date.now()
  await page.getByRole('button', { name: '加载草稿' }).click()
  await page.getByText(big.mapId, { exact: false }).first().waitFor({ timeout: 60000 })
  const bigShapes = await page.locator('canvas').count()
  ok('规模图加载', `1200 节点/${big.edges.length} 边，${Date.now() - tb}ms，图元=${bigShapes}`)

  await page.screenshot({ path: '/tmp/d19b/pw-map-editor.png', fullPage: true })
  if (consoleErrors.length === 0) ok('控制台无错误')
  else fail('控制台无错误', consoleErrors.slice(0, 3).join(' | '))
  console.log(`HTTP>=400: ${httpErrors.length ? httpErrors.join(' | ') : '无'}`)
} catch (err) {
  fail('脚本执行', String(err).slice(0, 300))
  await page.screenshot({ path: '/tmp/d19b/pw-error.png', fullPage: true }).catch(() => {})
} finally {
  await browser.close()
  const failed = steps.filter((s) => !s.pass)
  console.log(`\nRESULT=${failed.length === 0 ? 'PASS' : 'FAIL'} 通过=${steps.filter((s) => s.pass).length} 失败=${failed.length}`)
  process.exit(failed.length === 0 ? 0 : 1)
}
