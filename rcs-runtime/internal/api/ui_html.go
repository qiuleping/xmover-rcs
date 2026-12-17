package api

// mapEditorHTML 是 D16 地图编辑器前端单页（原生 HTML/CSS/JS + SVG，无外部依赖）。
// 由 internal/api/ui/map_editor.html 生成（raw string 内联，编译进 rcs-api 二进制）。
const mapEditorHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>RCS 地图编辑器</title>
<style>
  :root { --line:#cbd5e1; --accent:#2563eb; --danger:#dc2626; --ok:#16a34a; }
  * { box-sizing: border-box; }
  body { margin:0; font-family: system-ui, "Microsoft YaHei", sans-serif; background:#f8fafc; color:#1e293b; }
  header { background:#0f172a; color:#fff; padding:10px 16px; display:flex; align-items:center; gap:16px; flex-wrap:wrap; }
  header h1 { font-size:16px; margin:0; }
  header input { padding:6px 8px; border:1px solid #334155; border-radius:6px; background:#1e293b; color:#fff; }
  header button { padding:6px 12px; border:0; border-radius:6px; background:#2563eb; color:#fff; cursor:pointer; }
  header button.ghost { background:#334155; }
  #status { margin-left:auto; font-size:13px; max-width:40%; }
  .status-ok { color:#4ade80; } .status-err { color:#f87171; } .status-info { color:#93c5fd; }
  main { display:flex; gap:12px; padding:12px; flex-wrap:wrap; }
  section { background:#fff; border:1px solid var(--line); border-radius:10px; padding:12px; }
  #canvas-sec { flex:1 1 560px; min-width:560px; }
  #props-sec { flex:1 1 300px; min-width:300px; max-width:520px; }
  #props-sec h2, #canvas-sec h2 { font-size:14px; margin:0 0 10px; color:#334155; }
  svg#map { width:100%; height:480px; border:1px dashed #94a3b8; border-radius:8px; background:#f1f5f9; cursor:crosshair; touch-action:none; }
  .toolbar { display:flex; gap:8px; margin-bottom:8px; flex-wrap:wrap; align-items:center; }
  .toolbar label { font-size:13px; color:#475569; }
  .toolbar select, .toolbar input, .toolbar button { padding:4px 8px; font-size:13px; }
  table { border-collapse:collapse; width:100%; font-size:13px; }
  th, td { border:1px solid #e2e8f0; padding:4px 6px; text-align:left; }
  th { background:#f1f5f9; }
  td input, td select { width:100%; padding:2px 4px; font-size:12px; }
  .grid { display:grid; grid-template-columns:1fr 1fr; gap:6px; margin-bottom:10px; }
  .grid label { font-size:12px; color:#475569; }
  .grid input { padding:4px 6px; border:1px solid #cbd5e1; border-radius:6px; }
  .btn { padding:6px 12px; border:0; border-radius:6px; background:#2563eb; color:#fff; cursor:pointer; font-size:13px; }
  .btn.danger { background:#dc2626; } .btn.ghost { background:#64748b; }
  .issue { color:#b91c1c; font-size:12px; }
  ul#issues { padding-left:18px; margin:6px 0; }
  .node { fill:#2563eb; stroke:#fff; stroke-width:2; cursor:pointer; }
  .node.selected { fill:#f59e0b; }
  .edge { stroke:#64748b; stroke-width:2; }
  .edge.main { stroke:#2563eb; stroke-width:3; }
  .edge.selected { stroke:#f59e0b; }
  .edge-label { font-size:10px; fill:#475569; }
  .node-label { font-size:11px; fill:#334155; pointer-events:none; }
  .hint { font-size:12px; color:#64748b; margin-top:6px; }
  .table-actions { margin:6px 0; display:flex; gap:6px; }
</style>
</head>
<body>
<header>
  <h1>RCS 地图编辑器</h1>
  <input id="siteId" placeholder="站点 siteId" value="" size="10">
  <input id="token" placeholder="管理令牌" type="password" size="16">
  <input id="draftId" placeholder="草稿 ID（新建后自动填入）" size="16">
  <button id="newDraft" class="ghost">新建草稿</button>
  <button id="loadDraft">加载草稿</button>
  <button id="saveDoc" class="ghost">保存文档</button>
  <button id="validate" class="ghost">校验定位</button>
  <button id="publish" class="ghost">发布</button>
  <span id="status" class="status-info">就绪</span>
</header>
<main>
  <section id="canvas-sec">
    <h2>路网画布（点击加点 · 选中节点再点另一节点连线 · 点击边选中）</h2>
    <div class="toolbar">
      <label>新边类型
        <select id="edgeClass">
          <option value="MAIN">主干 MAIN</option>
          <option value="BRANCH" selected>支线 BRANCH</option>
        </select>
      </label>
      <button id="deleteSel" class="btn danger">删除选中（点/边）</button>
      <button id="clearCanvas" class="btn ghost">清空画布</button>
      <span class="hint">按住画布拖动可平移查看（简单实现）</span>
    </div>
    <svg id="map" viewBox="0 0 800 480"></svg>
  </section>
  <section id="props-sec">
    <h2>地图与资源配置</h2>
    <div class="grid">
      <label>mapId <input id="f-mapId"></label>
      <label>floorId <input id="f-floorId"></label>
      <label>areaId <input id="f-areaId"></label>
      <label>domainId <input id="f-domainId"></label>
      <label>frameId <input id="f-frameId"></label>
      <label>当前版本
        <input id="f-revision" readonly value="0">
      </label>
    </div>
    <h2>冲突组 / 资源配置</h2>
    <div class="table-actions">
      <button id="addGroup" class="btn ghost">添加冲突组</button>
    </div>
    <table id="groupsTbl">
      <thead><tr><th>冲突组 ID</th><th>物理资源</th><th>所属域</th><th>容量</th><th></th></tr></thead>
      <tbody></tbody>
    </table>
    <h2>跨层连接（楼层及连接）</h2>
    <div class="table-actions"><button id="addConn" class="btn ghost">添加连接</button></div>
    <table id="connsTbl">
      <thead><tr><th>ID</th><th>源图</th><th>源节点</th><th>目标图</th><th>目标节点</th><th>源域</th><th>目标域</th><th></th></tr></thead>
      <tbody></tbody>
    </table>
    <h2>工位映射（库位）</h2>
    <div class="table-actions"><button id="addStation" class="btn ghost">添加工位</button></div>
    <table id="stationsTbl">
      <thead><tr><th>sourceId</th><th>外部站码</th><th>层</th><th>路网点</th><th></th></tr></thead>
      <tbody></tbody>
    </table>
    <h2>校验与发布</h2>
    <div class="table-actions">
      <label>回退 releaseId <input id="rollbackId" size="14" placeholder="rel-…"></label>
    </div>
    <ul id="issues" hidden></ul>
  </section>
</main>
<script>
"use strict";
/* D16 地图编辑器单页：原生 JS + SVG，无外部依赖。
   通过 rcs-api 管理路由操作 rcs-map：草稿创建/加载、文档保存（版本比较冲突 409）、
   校验定位、发布受理 202 与轮询、回退；刷新后从持久化文档重渲染。 */

const $ = (id) => document.getElementById(id);
const svg = $("map");
const NS = "http://www.w3.org/2000/svg";

// ---------- 画布状态 ----------
let nodes = {}; // nodeId -> {x,y,waitingCapacity,stationPointId}
let edges = {}; // edgeId -> {from,to,roadClass,conflictGroupIds:[]}
let selectedNode = null, selectedEdge = null;
let nodeSeq = 1, edgeSeq = 1;

// ---------- 通用请求 ----------
async function admin(path, method, body) {
  const siteId = $("siteId").value.trim();
  const token = $("token").value.trim();
  if (!siteId || !token) throw new Error("请先填写站点与管理令牌");
  const resp = await fetch("/api/v1/sites/" + encodeURIComponent(siteId) + path, {
    method, headers: {
      "Content-Type": "application/json",
      "Authorization": "Bearer " + token,
    },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (resp.status === 401 || resp.status === 403) {
    throw new Error("越权访问被拒（HTTP " + resp.status + "）");
  }
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) {
    throw new Error("HTTP " + resp.status + "：" + (data.msg || data.code || "请求失败"));
  }
  return data;
}

function setStatus(text, kind) {
  const el = $("status");
  el.className = kind === "err" ? "status-err" : kind === "ok" ? "status-ok" : "status-info";
  el.textContent = text;
}

// ---------- 画布渲染 ----------
function render() {
  while (svg.lastChild) svg.removeChild(svg.lastChild);
  for (const id of Object.keys(edges)) {
    const e = edges[id];
    const a = nodes[e.from], b = nodes[e.to];
    if (!a || !b) continue;
    const line = document.createElementNS(NS, "line");
    line.setAttribute("x1", a.x); line.setAttribute("y1", a.y);
    line.setAttribute("x2", b.x); line.setAttribute("y2", b.y);
    line.setAttribute("class", "edge" + (e.roadClass === "MAIN" ? " main" : "") + (id === selectedEdge ? " selected" : ""));
    line.dataset.id = id;
    line.addEventListener("click", (ev) => { ev.stopPropagation(); selectEdge(id); });
    svg.appendChild(line);
    const mid = [(+a.x + +b.x) / 2, (+a.y + +b.y) / 2];
    const label = document.createElementNS(NS, "text");
    label.setAttribute("x", mid[0]); label.setAttribute("y", mid[1] - 6);
    label.setAttribute("class", "edge-label");
    label.textContent = id + (e.roadClass === "MAIN" ? "(主)" : "");
    svg.appendChild(label);
  }
  for (const id of Object.keys(nodes)) {
    const n = nodes[id];
    const circle = document.createElementNS(NS, "circle");
    circle.setAttribute("cx", n.x); circle.setAttribute("cy", n.y); circle.setAttribute("r", 7);
    circle.setAttribute("class", "node" + (id === selectedNode ? " selected" : ""));
    circle.dataset.id = id;
    circle.addEventListener("click", (ev) => { ev.stopPropagation(); selectNode(id); });
    svg.appendChild(circle);
    const label = document.createElementNS(NS, "text");
    label.setAttribute("x", +n.x + 10); label.setAttribute("y", +n.y + 4);
    label.setAttribute("class", "node-label");
    label.textContent = id;
    svg.appendChild(label);
  }
  refreshTableState();
}

function selectNode(id) {
  if (selectedNode && selectedNode !== id) {
    // 已有选中节点：以当前边类型连线。
    const edgeId = "E" + (edgeSeq++);
    edges[edgeId] = { from: selectedNode, to: id, roadClass: $("edgeClass").value, conflictGroupIds: [] };
    selectedNode = null; selectedEdge = null;
  } else {
    selectedNode = id; selectedEdge = null;
    if (selectedNode && nodes[selectedNode] && nodes[selectedNode].stationPointId) {
      $("f-stationHint") && ($("f-stationHint").textContent = "节点 " + selectedNode + " 已映射工位 " + nodes[selectedNode].stationPointId);
    }
  }
  render();
}

function selectEdge(id) { selectedEdge = id; selectedNode = null; render(); }

svg.addEventListener("click", (ev) => {
  if (ev.target !== svg) return;
  const rect = svg.getBoundingClientRect();
  const x = ((ev.clientX - rect.left) / rect.width) * 800;
  const y = ((ev.clientY - rect.top) / rect.height) * 480;
  const id = "N" + (nodeSeq++);
  nodes[id] = { x: Math.round(x), y: Math.round(y), waitingCapacity: 1, stationPointId: "" };
  selectedNode = id; selectedEdge = null;
  render();
});

$("deleteSel").addEventListener("click", () => {
  if (selectedNode) {
    for (const id of Object.keys(edges)) {
      if (edges[id].from === selectedNode || edges[id].to === selectedNode) delete edges[id];
    }
    delete nodes[selectedNode];
    selectedNode = null;
  } else if (selectedEdge) {
    delete edges[selectedEdge];
    selectedEdge = null;
  }
  render();
});

$("clearCanvas").addEventListener("click", () => {
  if (!confirm("清空当前画布节点与边？")) return;
  nodes = {}; edges = {}; selectedNode = null; selectedEdge = null; render();
});

// 双击节点设为工位映射目标（简单交互）。
svg.addEventListener("dblclick", (ev) => {
  const t = ev.target;
  if (t.tagName !== "circle") return;
  const id = t.dataset.id;
  nodes[id].stationPointId = nodes[id].stationPointId || "P-" + id;
  render();
  setStatus("节点 " + id + " 已设为工位点", "info");
});

// ---------- 资源配置表格 ----------
let groups = [], conns = [], stations = [];

function refreshTableState() {
  // 工位表格行同步可用路网点下拉。
  const tbody = $("stationsTbl").querySelector("tbody");
  const rows = tbody.querySelectorAll("tr");
  rows.forEach((row) => {
    const sel = row.querySelector("select.pointSel");
    if (!sel) return;
    const current = sel.value;
    sel.innerHTML = Object.keys(nodes).map((n) => "<option>" + txt(n) + "</option>").join("");
    if (nodes[current]) sel.value = current;
  });
  renderEdgeGroupOptions();
}

function renderEdgeGroupOptions() {
  const tbody = $("groupsTbl").querySelector("tbody");
  const rows = tbody.querySelectorAll("tr");
  rows.forEach((row) => {
    const sel = row.querySelector("select.groupSel");
    if (!sel) return;
    const current = sel.value;
    sel.innerHTML = groups.map((g) => "<option>" + txt(g.conflictGroupId) + "</option>").join("");
    if (groups.some((g) => g.conflictGroupId === current)) sel.value = current;
  });
}

function renderGroups() {
  const tbody = $("groupsTbl").querySelector("tbody");
  tbody.innerHTML = "";
  groups.forEach((g, i) => {
    const tr = document.createElement("tr");
    tr.innerHTML =
      "<td><input value='" + esc(g.conflictGroupId) + "' data-k='conflictGroupId'></td>" +
      "<td><input value='" + esc(g.physicalResourceId || "") + "' data-k='physicalResourceId'></td>" +
      "<td><input value='" + esc(g.ownerDomainId || "") + "' data-k='ownerDomainId'></td>" +
      "<td><input type='number' min='0' value='" + numOr(g.capacity, 1) + "' data-k='capacity'></td>" +
      "<td><button class='btn danger' data-i='" + i + "' data-act='delGroup'>删</button></td>";
    tbody.appendChild(tr);
  });
}
$("addGroup").addEventListener("click", () => {
  groups.push({ conflictGroupId: "CG" + (groups.length + 1), physicalResourceId: "", ownerDomainId: "", capacity: 1 });
  renderGroups();
});

function renderConns() {
  const tbody = $("connsTbl").querySelector("tbody");
  tbody.innerHTML = "";
  conns.forEach((c, i) => {
    const tr = document.createElement("tr");
    const keys = ["connectionId", "fromMapId", "fromNodeId", "toMapId", "toNodeId", "fromDomainId", "toDomainId"];
    tr.innerHTML = keys.map((k) => "<td><input value='" + esc(c[k] || "") + "' data-k='" + k + "'></td>").join("") +
      "<td><button class='btn danger' data-i='" + i + "' data-act='delConn'>删</button></td>";
    tbody.appendChild(tr);
  });
}
$("addConn").addEventListener("click", () => {
  conns.push({ connectionId: "C" + (conns.length + 1), fromMapId: $("f-mapId").value || "map-1",
    fromNodeId: "", toMapId: $("f-mapId").value || "map-1", toNodeId: "", fromDomainId: $("f-domainId").value || "", toDomainId: "" });
  renderConns();
});

function renderStations() {
  const tbody = $("stationsTbl").querySelector("tbody");
  tbody.innerHTML = "";
  stations.forEach((s, i) => {
    const tr = document.createElement("tr");
    tr.innerHTML =
      "<td><input value='" + esc(s.sourceId || "") + "' data-k='sourceId'></td>" +
      "<td><input value='" + esc(s.externalStationCode || "") + "' data-k='externalStationCode'></td>" +
      "<td><input type='number' min='0' value='" + (s.layer || 0) + "' data-k='layer'></td>" +
      "<td><select class='pointSel'></select></td>" +
      "<td><button class='btn danger' data-i='" + i + "' data-act='delStation'>删</button></td>";
    const sel = tr.querySelector("select.pointSel");
    sel.innerHTML = Object.keys(nodes).map((n) => "<option>" + txt(n) + "</option>").join("");
    if (nodes[s.stationPointId]) sel.value = s.stationPointId;
    tbody.appendChild(tr);
  });
}
$("addStation").addEventListener("click", () => {
  stations.push({ sourceId: "wms", externalStationCode: "S" + (stations.length + 1), layer: 0, stationPointId: "" });
  renderStations();
});

// 表格委托事件：编辑字段与删除行。
document.addEventListener("click", (ev) => {
  const t = ev.target;
  if (!t.dataset || !t.dataset.act) return;
  const i = +t.dataset.i;
  if (t.dataset.act === "delGroup") { groups.splice(i, 1); renderGroups(); }
  if (t.dataset.act === "delConn") { conns.splice(i, 1); renderConns(); }
  if (t.dataset.act === "delStation") { stations.splice(i, 1); renderStations(); }
});
document.addEventListener("input", (ev) => {
  const t = ev.target;
  if (!t.dataset || !t.dataset.k) return;
  const row = t.closest("tr");
  const i = Array.prototype.indexOf.call(row.parentNode.children, row);
  const kind = row.parentNode.id;
  if (kind === "groupsTbl") { groups[i][t.dataset.k] = t.dataset.k === "capacity" ? numOr(t.value, 1) : t.value; }
  if (kind === "connsTbl") { conns[i][t.dataset.k] = t.value; }
  if (kind === "stationsTbl") { stations[i][t.dataset.k] = t.dataset.k === "layer" ? +t.value : t.value; }
});
document.addEventListener("change", (ev) => {
  const t = ev.target;
  if (t.classList && t.classList.contains("pointSel")) {
    const row = t.closest("tr");
    const i = Array.prototype.indexOf.call(row.parentNode.children, row);
    stations[i].stationPointId = t.value;
  }
});

// ---------- 收集与渲染 MapDocument ----------
function collectDocument() {
  return {
    mapId: $("f-mapId").value || "map-1",
    floorId: $("f-floorId").value,
    areaId: $("f-areaId").value,
    domainId: $("f-domainId").value,
    frameId: $("f-frameId").value,
    nodes: Object.keys(nodes).map((id) => ({
      nodeId: id,
      pose: { xM: nodes[id].x, yM: nodes[id].y },
      waitingCapacity: numOr(nodes[id].waitingCapacity, 1),
      stationPointId: nodes[id].stationPointId || undefined,
      allowedActions: nodes[id].allowedActions || [],
    })),
    edges: Object.keys(edges).map((id) => ({
      edgeId: id,
      fromNodeId: edges[id].from,
      toNodeId: edges[id].to,
      roadClass: edges[id].roadClass,
      conflictGroupIds: edges[id].conflictGroupIds || [],
    })),
    conflictGroups: groups.map((g) => ({ conflictGroupId: g.conflictGroupId, physicalResourceId: g.physicalResourceId, ownerDomainId: g.ownerDomainId, capacity: numOr(g.capacity, 1) })),
    connections: conns.map((c) => ({ connectionId: c.connectionId, fromMapId: c.fromMapId, fromNodeId: c.fromNodeId, toMapId: c.toMapId, toNodeId: c.toNodeId, fromDomainId: c.fromDomainId, toDomainId: c.toDomainId })),
    externalStations: stations.map((s) => ({ sourceId: s.sourceId, externalStationCode: s.externalStationCode, layer: s.layer, stationPointId: s.stationPointId })),
  };
}

function applyDocument(doc) {
  nodes = {}; edges = {}; groups = []; conns = []; stations = [];
  $("f-mapId").value = doc.mapId || "";
  $("f-floorId").value = doc.floorId || "";
  $("f-areaId").value = doc.areaId || "";
  $("f-domainId").value = doc.domainId || "";
  $("f-frameId").value = doc.frameId || "";
  (doc.nodes || []).forEach((n) => {
    const x = n.pose && n.pose.xM !== undefined ? n.pose.xM : 0;
    const y = n.pose && n.pose.yM !== undefined ? n.pose.yM : 0;
    nodes[n.nodeId] = { x, y, waitingCapacity: numOr(n.waitingCapacity, 1), stationPointId: n.stationPointId || "" };
  });
  (doc.edges || []).forEach((e) => {
    edges[e.edgeId] = { from: e.fromNodeId, to: e.toNodeId, roadClass: e.roadClass || "BRANCH", conflictGroupIds: e.conflictGroupIds || [] };
  });
  groups = (doc.conflictGroups || []).map((g) => ({ conflictGroupId: g.conflictGroupId, physicalResourceId: g.physicalResourceId || "", ownerDomainId: g.ownerDomainId || "", capacity: numOr(g.capacity, 1) }));
  conns = (doc.connections || []).map((c) => ({ connectionId: c.connectionId, fromMapId: c.fromMapId || "", fromNodeId: c.fromNodeId || "", toMapId: c.toMapId || "", toNodeId: c.toNodeId || "", fromDomainId: c.fromDomainId || "", toDomainId: c.toDomainId || "" }));
  stations = (doc.externalStations || []).map((s) => ({ sourceId: s.sourceId || "", externalStationCode: s.externalStationCode || "", layer: s.layer || 0, stationPointId: s.stationPointId || "" }));
  renderGroups(); renderConns(); renderStations(); render();
}

function esc(s) { return String(s).replace(/"/g, "&quot;"); }
function txt(s) {
  // Q12 安全 DOM 文本：统一转义，防止节点/组 ID 等拼接 innerHTML 时注入。
  return String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;").replace(/'/g, "&#39;");
}
function numOr(v, def) {
  // Q12 保留显式 0：仅 undefined/null 用缺省值（不再用 || 把 0 改成 1）。
  return v === undefined || v === null || v === "" ? def : v;
}

// ---------- 操作 ----------
$("newDraft").addEventListener("click", async () => {
  try {
    const op = "draft-" + Date.now();
    const view = await admin("/map-drafts", "POST", { operationId: op });
    $("draftId").value = view.draftId;
    $("f-revision").value = view.draftRevision || 0;
    setStatus("已创建草稿 " + view.draftId + "，可开始建图", "ok");
  } catch (e) { setStatus(e.message, "err"); }
});

$("loadDraft").addEventListener("click", async () => {
  const draftId = $("draftId").value.trim();
  if (!draftId) { setStatus("请先填写草稿 ID", "err"); return; }
  try {
    const view = await admin("/map-drafts/" + encodeURIComponent(draftId), "GET");
    $("f-revision").value = view.draftRevision || 0;
    setStatus("草稿 " + draftId + " 版本 " + view.draftRevision + "，加载文档…", "info");
    const ids = view.documentIds || [];
    if (ids.length === 0) { setStatus("草稿无文档，可在画布建图后保存", "info"); return; }
    // 加载地图文档（首个 map 文档；其余类型文档暂仅提示）。
    let loaded = false;
    for (const id of ids) {
      const doc = await admin("/map-drafts/" + encodeURIComponent(draftId) + "/documents/" + encodeURIComponent(id) +
        "?revision=" + (view.draftRevision || 0), "GET");
      if (doc.mapDocument) { applyDocument(doc.mapDocument); loaded = true; }
    }
    setStatus(loaded ? "已加载持久化文档并重绘（刷新后仍显示）" : "草稿已加载（无地图文档）", "ok");
  } catch (e) { setStatus(e.message, "err"); }
});

$("saveDoc").addEventListener("click", async () => {
  const draftId = $("draftId").value.trim();
  const docId = "map-" + ($("f-mapId").value || "1");
  if (!draftId) { setStatus("请先创建或填写草稿 ID", "err"); return; }
  try {
    const view = await admin("/map-drafts/" + encodeURIComponent(draftId) + "/documents/" + encodeURIComponent(docId), "PUT", {
      operationId: "put-" + Date.now(),
      expectedDraftRevision: +($("f-revision").value || 0),
      document: collectDocument(),
    });
    $("f-revision").value = view.draftRevision;
    setStatus("已保存文档 " + docId + "（版本 " + view.draftRevision + "）", "ok");
  } catch (e) {
    setStatus(e.message + "（请重新加载草稿以获取最新版本）", "err");
  }
});

$("validate").addEventListener("click", async () => {
  const draftId = $("draftId").value.trim();
  if (!draftId) { setStatus("请先填写草稿 ID", "err"); return; }
  try {
    const rev = +($("f-revision").value || 0);
    const report = await admin("/map-drafts/" + encodeURIComponent(draftId) + "/validate", "POST", { draftRevision: rev });
    const ul = $("issues");
    ul.hidden = false;
    ul.innerHTML = "";
    if (report.passed) {
      ul.innerHTML = "<li class='ok'>校验通过：引用、连通性与资源配置无问题</li>";
      setStatus("校验通过（版本 " + rev + "）", "ok");
    } else {
      (report.issues || []).forEach((i) => {
        const li = document.createElement("li");
        li.className = "issue";
        li.textContent = "[" + i.code + "] " + (i.message || i.subject || "");
        ul.appendChild(li);
      });
      setStatus("校验未通过：共 " + (report.issues || []).length + " 个问题", "err");
    }
  } catch (e) { setStatus(e.message, "err"); }
});

$("publish").addEventListener("click", async () => {
  const draftId = $("draftId").value.trim();
  const rollback = $("rollbackId").value.trim();
  if (!draftId && !rollback) { setStatus("发布需要草稿 ID 或回退 releaseId", "err"); return; }
  try {
    const body = { operationId: "rel-" + Date.now() };
    if (rollback) { body.rollbackReleaseId = rollback; }
    else { body.draftId = draftId; body.draftRevision = +($("f-revision").value || 0); }
    const view = await admin("/releases", "POST", body);
    setStatus("发布已受理 " + view.activationId + "，查询最终状态…", "info");
    pollRelease(view.activationId);
  } catch (e) { setStatus(e.message, "err"); }
});

async function pollRelease(activationId) {
  // 轮询激活状态直至进入终态（ACTIVE/REJECTED/SUPERSEDED/WAITING_DRAIN 等待现场）。
  for (let i = 0; i < 20; i++) {
    await new Promise((r) => setTimeout(r, 500));
    try {
      const view = await admin("/releases/" + encodeURIComponent(activationId), "GET");
      const st = view.state;
      if (st === "ACTIVE") { setStatus("发布生效 releaseId=" + view.releaseId + "，激活 " + activationId, "ok"); return; }
      if (st === "REJECTED" || st === "SUPERSEDED") { setStatus("发布未生效：" + st, "err"); return; }
      setStatus("发布处理中：" + st, "info");
    } catch (e) { setStatus(e.message, "err"); return; }
  }
  setStatus("发布处理超时，请按 activationId 查询 " + activationId, "err");
}

// 初始渲染一个空画布。
render();
</script>
</body>
</html>
`
