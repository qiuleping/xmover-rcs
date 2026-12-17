const rows = document.querySelector("#rows");
const notice = document.querySelector("#notice");
const summary = document.querySelector("#summary");
const addType = document.querySelector("#addType");
const editType = document.querySelector("#editType");
const editDialog = document.querySelector("#editDialog");
const logDialog = document.querySelector("#logDialog");
const logPickDialog = document.querySelector("#logPickDialog");
const poseDialog = document.querySelector("#poseDialog");
const poseMap = document.querySelector("#poseMap");
const posePicker = document.querySelector("#posePicker");
let supportedTypes = [];
let vehicleProfiles = {};
let editingName = "";
let poseRobot = "";
let poseMapList = [];
let posePointList = [];
let topicRobot = "";
let detailName = "";
let detailTopic = "";
let detailTimer = 0;
let detailLimit = 10;
let detailSignature = "";
let detailRecord = "";
let robotsByName = {};
let robotGroups = [];
let busy = false;
let lastRobotKey = "";
let mqttEditing = false;

function esc(value) {
  return String(value).replace(/[&<>"']/g, (ch) => ({
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;",
  }[ch]));
}

function showNotice(message, ok) {
  if (!message) {
    notice.hidden = true;
    notice.textContent = "";
    notice.classList.remove("ok");
    return;
  }
  notice.hidden = false;
  notice.textContent = message;
  notice.classList.toggle("ok", Boolean(ok));
}

async function api(method, url, body) {
  const options = { method, headers: {} };
  if (body !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }
  const response = await fetch(url, options);
  const text = await response.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
  }
  if (!response.ok) {
    throw new Error((data && data.error) || text || response.statusText);
  }
  return data;
}

function fillTypes(select, current) {
  const types = supportedTypes.slice();
  if (current && !types.includes(current)) {
    types.unshift(current);
  }
  select.replaceChildren();
  for (const type of types) {
    const option = document.createElement("option");
    option.value = type;
    const profile = vehicleProfiles[type];
    option.textContent = profile && profile.note ? `${type}（${profile.note}）` : type;
    option.selected = type === current;
    select.appendChild(option);
  }
}

function blank(value, emptyText) {
  const text = value == null ? "" : String(value);
  return text === "" ? emptyText : text;
}

function renderMQTT(data, online) {
  const status = document.querySelector("#mqttStatus");
  const connected = Boolean(data.mqtt_connected);
  status.textContent = connected ? "已连接" : "未连接";
  status.classList.toggle("on", connected);
  const edit = document.querySelector("#mqttEdit");
  edit.disabled = online > 0;
  document.querySelector("#mqttLock").hidden = online === 0;
  if (online > 0 && mqttEditing) {
    mqttEditing = false;
  }
  document.querySelector("#mqttView").hidden = mqttEditing;
  document.querySelector("#settings").hidden = !mqttEditing;
  if (!mqttEditing) {
    document.querySelector("#viewIP").textContent = blank(data.mqtt_ip, "未设置");
    document.querySelector("#viewPort").textContent = blank(data.mqtt_port, "未设置");
    document.querySelector("#viewUser").textContent = blank(data.mqtt_username, "未设置");
    document.querySelector("#viewPassword").textContent = data.mqtt_password ? "已填写" : "未设置";
    document.querySelector("#mqttIP").value = data.mqtt_ip || "";
    document.querySelector("#mqttPort").value = data.mqtt_port || "";
    document.querySelector("#mqttUser").value = data.mqtt_username || "";
    document.querySelector("#mqttPassword").value = data.mqtt_password || "";
  }
  document.querySelector('[data-fleet="start"]').disabled = !connected;
  document.querySelector('[data-fleet="restart"]').disabled = !connected;
  return connected;
}

let logModules = [];
let logRobot = "";
let logPickRoot = "";
let logPickDir = "";
const logPickSelected = new Map();

function render(data) {
  if (!logDialog.open) {
    logModules = (data.log_modules || []).map((item) => ({ name: item.name || "", path: item.path || "" }));
  }
  supportedTypes = data.supported_types || [];
  vehicleProfiles = data.vehicle_profiles || {};
  if (!document.querySelector("#addForm").contains(document.activeElement)) {
    fillTypes(addType, addType.value || supportedTypes[0]);
  }
  const robots = data.robots || [];
  robotGroups = data.robot_groups || [];
  robotsByName = {};
  robots.forEach((robot) => {
    robotsByName[robot.name] = robot;
  });
  const running = robots.filter((robot) => robot.running).length;
  const online = robots.filter((robot) => robot.online).length;
  const connected = renderMQTT(data, online);
  if (poseDialog.open) {
    syncPoseAction();
  }
  const groupHint = robotGroups.length ? `，机器人组 ${robotGroups.length} 个` : "";
  summary.textContent = `共 ${robots.length} 台，运行中 ${running} 台，在线 ${online} 台${groupHint}`;
  const robotKey = JSON.stringify({ robots, connected, groups: robotGroups });
  if (robotKey === lastRobotKey) {
    return;
  }
  lastRobotKey = robotKey;
  if (!robots.length) {
    rows.innerHTML = `<tr><td colspan="5">还没有车辆。在下方选择车型和编号后添加。</td></tr>`;
    return;
  }
  rows.innerHTML = robots.map((robot) => {
    const status = robot.issue
      ? `<span class="pill bad">参数缺失</span>`
      : !robot.running
        ? `<span class="pill">已停止</span>`
        : robot.online
          ? `<span class="pill on">在线</span>`
          : `<span class="pill bad" title="${esc(robot.offline_reason || "无 state 心跳")}">离线</span>`;
    const issue = robot.issue ? `<span class="issue">${esc(robot.issue)}</span>` : "";
    const offlineHint = robot.running && !robot.online && robot.offline_reason
      ? `<span class="issue" title="${esc(robot.offline_reason)}">${esc(robot.offline_reason)}</span>`
      : "";
    const poseHint = robot.pose_unset ? `<span class="issue">请设置初始位置</span>` : "";
    const blocked = robot.issue || !connected || robot.pose_unset;
    const startBlocked = robot.running || robot.issue || !connected;
    const runningOnly = robot.running ? "" : "disabled";
    const loadAct = robot.loaded ? "set-empty" : "set-loaded";
    const loadLabel = robot.loaded ? "设空载" : "设有货";
    const loadTitle = robot.loaded ? "清仿真撞板与假定载货" : "仿真置撞板并假定载货，供卸货联调";
    const startTitle = robot.pose_unset && !startBlocked ? ` title="先设置初始位置，保存后启动"` : "";
    return `<tr data-name="${esc(robot.name)}" data-type="${esc(robot.type)}" data-index="${robot.index}">
      <td>${esc(robot.name)}${issue}${offlineHint}${poseHint}<span class="alarm-mark" data-alarm-for="${esc(robot.name)}"></span></td>
      <td>${esc(robot.type)}</td>
      <td>${robot.index}</td>
      <td>${status}</td>
      <td class="ops">
        <button type="button" data-ops-group="run" aria-expanded="false">运行</button>
        <button type="button" data-ops-group="job" aria-expanded="false">作业</button>
        <button type="button" data-act="topics">订阅话题</button>
        <button type="button" data-ops-group="view" aria-expanded="false">查看</button>
        <button type="button" data-ops-group="vehicle" aria-expanded="false">车辆</button>
        <div class="ops-menu" data-ops-menu="run" hidden>
          <button type="button" data-act="start" ${startBlocked ? "disabled" : ""}${startTitle}>启动</button>
          <button type="button" data-act="stop" ${runningOnly}>停止</button>
          <button type="button" data-act="restart" ${blocked ? "disabled" : ""}>重启</button>
          <button type="button" data-act="recover" ${runningOnly} title="挪走过大 state 快照并重启网关（无心跳时用）">恢复网关</button>
          <button type="button" data-act="restore-config" ${robot.issue || !connected ? "disabled" : ""} title="重新安装运动控制、网关和车体包，并按车型刷新车辆配置服务">恢复配置</button>
        </div>
        <div class="ops-menu" data-ops-menu="job" hidden>
          <button type="button" data-act="reset" ${runningOnly}>复位订单</button>
          <button type="button" data-act="clear-errors" ${runningOnly}>清错</button>
          <button type="button" data-act="pose">重定位</button>
          <button type="button" data-act="${loadAct}" ${runningOnly} title="${esc(loadTitle)}">${loadLabel}</button>
        </div>
        <div class="ops-menu" data-ops-menu="view" hidden>
          <button type="button" data-act="vcs" ${robot.vcs_port ? "" : "disabled"} title="${esc(robot.ip || "")}:8888 经本机端口 ${robot.vcs_port || ""}">车辆配置服务</button>
          <button type="button" data-act="logs">导出日志</button>
        </div>
        <div class="ops-menu" data-ops-menu="vehicle" hidden>
          <button type="button" data-act="edit">编辑</button>
          <div class="ops-menu-gap"></div>
          <button type="button" data-act="delete" class="danger">删除</button>
        </div>
      </td>
    </tr>`;
  }).join("");
  restoreRobotOpsMenu();
}

async function load() {
  // 车辆 / 告警 / 任务并行拉取，避免串行等 /api/robots（docker/MQTT）拖住整页。
  const results = await Promise.allSettled([
    api("GET", "/api/robots").then((data) => {
      render(data);
      return data;
    }),
    loadAlarms(),
    loadTasks(),
  ]);
  results.forEach((result) => {
    if (result.status === "rejected") {
      showNotice(result.reason && result.reason.message ? result.reason.message : String(result.reason), false);
    }
  });
}

let alarmView = "current";
let alarmShown = [];
let alarmCurrent = [];

function alarmLevelLabel(level) {
  if (level === "FATAL") {
    return "严重";
  }
  if (level === "WARNING") {
    return "警告";
  }
  return level || "—";
}

function fillAlarmRobots() {
  const select = document.querySelector("#alarmRobot");
  const names = Object.keys(robotsByName).sort();
  const key = names.join("\n");
  if (select.dataset.names === key) {
    return;
  }
  const prev = select.value;
  select.innerHTML = `<option value="">全部车辆</option>${names.map((name) => `<option value="${esc(name)}">${esc(name)}</option>`).join("")}`;
  select.value = names.includes(prev) ? prev : "";
  select.dataset.names = key;
}

function paintAlarmMarks() {
  const grouped = {};
  alarmCurrent.forEach((item) => {
    if (!grouped[item.robot]) {
      grouped[item.robot] = [];
    }
    grouped[item.robot].push(item);
  });
  document.querySelectorAll("[data-alarm-for]").forEach((node) => {
    const list = grouped[node.dataset.alarmFor] || [];
    if (!list.length) {
      node.innerHTML = "";
      return;
    }
    const fatal = list.some((item) => item.error_level === "FATAL");
    const text = list.length === 1
      ? `${alarmLevelLabel(list[0].error_level)} ${list[0].error_code}`
      : `${fatal ? "严重" : "警告"} ${list.length}`;
    node.innerHTML = `<span class="pill ${fatal ? "fatal" : "bad"}">${esc(text)}</span>`;
  });
}

function renderAlarms() {
  const summary = document.querySelector("#alarmSummary");
  const rows = document.querySelector("#alarmRows");
  summary.textContent = alarmView === "history" ? `历史 ${alarmShown.length} 条` : `当前 ${alarmShown.length} 条`;
  rows.innerHTML = alarmShown.map((item) => {
    const robot = robotsByName[item.robot];
    const canClear = alarmView === "current" && robot && robot.running;
    const clearBtn = alarmView === "current"
      ? `<button type="button" data-alarm-clear="${esc(item.robot)}" ${canClear ? "" : "disabled"}>清错</button>`
      : "";
    return `<tr>
    <td>${esc(item.robot)}</td>
    <td><span class="pill ${item.error_level === "FATAL" ? "fatal" : "bad"}">${esc(alarmLevelLabel(item.error_level))}</span></td>
    <td>${esc(item.error_code || "—")}</td>
    <td>${esc(item.description || "—")}</td>
    <td>${esc(item.error_type || "—")}</td>
    <td>${esc(item.order_id || "—")}</td>
    <td class="when">${esc(formatTime(item.opened_at))}</td>
    <td class="when">${esc(formatTime(item.cleared_at))}</td>
    <td class="ops">
      <button type="button" data-alarm-detail="${item.id}">说明</button>
      ${clearBtn}
    </td>
  </tr>`;
  }).join("") || `<tr><td colspan="9">${alarmView === "history" ? "没有匹配的历史异常。" : "当前没有异常。"}</td></tr>`;
}

async function loadAlarms() {
  fillAlarmRobots();
  const current = await api("GET", "/api/alarms?view=current");
  alarmCurrent = current.items || [];
  paintAlarmMarks();
  if (monitorView) {
    drawMonitor();
  }
  if (alarmView === "history") {
    const params = new URLSearchParams({ view: "history" });
    const robot = document.querySelector("#alarmRobot").value;
    const code = document.querySelector("#alarmCode").value.trim();
    const level = document.querySelector("#alarmLevel").value;
    if (robot) {
      params.set("robot", robot);
    }
    if (code) {
      params.set("code", code);
    }
    if (level) {
      params.set("level", level);
    }
    const history = await api("GET", "/api/alarms?" + params.toString());
    alarmShown = history.items || [];
  } else {
    alarmShown = alarmCurrent;
  }
  renderAlarms();
}

function setAlarmView(view) {
  alarmView = view;
  document.querySelector("#alarmViewCurrent").classList.toggle("on", view === "current");
  document.querySelector("#alarmViewHistory").classList.toggle("on", view === "history");
  document.querySelector("#alarmRobot").hidden = view !== "history";
  document.querySelector("#alarmCode").hidden = view !== "history";
  document.querySelector("#alarmLevel").hidden = view !== "history";
  loadAlarms().catch((error) => showNotice(error.message, false));
}

function showAlarmDetail(id) {
  const item = alarmShown.find((row) => String(row.id) === String(id)) || alarmCurrent.find((row) => String(row.id) === String(id));
  if (!item) {
    return;
  }
  document.querySelector("#alarmDetailMeta").textContent = `${item.robot} · ${alarmLevelLabel(item.error_level)} ${item.error_code} · ${item.description || "无说明"}`;
  let refs = "没有附加引用。";
  if (item.refs) {
    try {
      refs = JSON.stringify(JSON.parse(item.refs), null, 2);
    } catch (error) {
      refs = item.refs;
    }
  }
  document.querySelector("#alarmDetail").textContent = refs;
  document.querySelector("#alarmDialog").showModal();
}

let opWatch = 0;

function watchOp() {
  const id = ++opWatch;
  const timer = setInterval(async () => {
    if (id !== opWatch) {
      return;
    }
    try {
      const data = await api("GET", "/api/op");
      if (id !== opWatch || !data || !data.text) {
        return;
      }
      showNotice(data.text, true);
    } catch (error) {
      if (id === opWatch) {
        showNotice(error.message, false);
      }
    }
  }, 500);
  return () => {
    if (opWatch === id) {
      opWatch += 1;
    }
    clearInterval(timer);
  };
}

async function run(work) {
  if (busy) {
    showNotice("正在处理其他操作，请稍后再试", false);
    return;
  }
  busy = true;
  document.body.setAttribute("aria-busy", "true");
  try {
    await work();
  } catch (error) {
    showNotice(error.message, false);
  } finally {
    busy = false;
    document.body.removeAttribute("aria-busy");
  }
}

function readLogRows() {
  return [...document.querySelectorAll("#logModuleRows tr")].map((row) => ({
    name: row.querySelector("[data-log-name]").value.trim(),
    path: row.querySelector("[data-log-path]").value.trim(),
  }));
}

function paintLogModules(items) {
  document.querySelector("#logModuleRows").innerHTML = items.map((item) => `<tr>
    <td><input data-log-name value="${esc(item.name || "")}" placeholder="模块"></td>
    <td><input data-log-path value="${esc(item.path || "")}" title="${esc(item.path || "")}" placeholder="log/..." spellcheck="false"></td>
    <td class="log-ops">
      <button type="button" class="ghost" data-log-export>导出日志</button>
      <button type="button" class="ghost" data-log-remove>删除</button>
    </td>
  </tr>`).join("");
}

function openLogDialog(name) {
  logRobot = name;
  document.querySelector("#logRobot").textContent = name;
  const note = document.querySelector("#logDialogNote");
  note.hidden = true;
  note.textContent = "";
  paintLogModules(logModules);
  logDialog.showModal();
}

async function saveLogModules(rows) {
  const data = await api("PUT", "/api/log-paths", {
    modules: rows.map((item) => ({ name: item.name, path: item.path })),
  });
  logModules = (data.log_modules || []).map((item) => ({ name: item.name || "", path: item.path || "" }));
  paintLogModules(logModules);
  const note = document.querySelector("#logDialogNote");
  note.hidden = false;
  note.textContent = "已保存 " + logModules.length + " 个模块";
  return logModules;
}

function logModuleDir(path) {
  return String(path || "").replace(/\/\*$/, "").replace(/\/+$/, "");
}

function formatLogSize(size) {
  const n = Number(size) || 0;
  if (n < 1024) {
    return n + " B";
  }
  if (n < 1024 * 1024) {
    return (n / 1024).toFixed(n < 10 * 1024 ? 1 : 0) + " KB";
  }
  return (n / 1024 / 1024).toFixed(1) + " MB";
}

function syncLogPickMode() {
  const pick = document.querySelector('input[name="logPickMode"]:checked').value === "pick";
  document.querySelector("#logPickBrowser").hidden = !pick;
  syncLogPickCompress();
}

function syncLogPickCompress() {
  const pick = document.querySelector('input[name="logPickMode"]:checked').value === "pick";
  const wrap = document.querySelector("#logPickCompressWrap");
  const box = document.querySelector("#logPickCompress");
  const note = document.querySelector("#logPickCompressNote");
  if (!pick) {
    wrap.hidden = true;
    note.hidden = true;
    return;
  }
  wrap.hidden = false;
  note.hidden = false;
  const hasDir = [...logPickSelected.values()].some((item) => item.dir);
  if (hasDir) {
    box.checked = true;
    box.disabled = true;
    note.textContent = "包含文件夹时默认压缩导出。";
    return;
  }
  box.disabled = false;
  note.textContent = box.checked ? "文件打成压缩包。" : (logPickSelected.size > 1 ? "多个文件打成一个未压缩的包。" : "直接下载原文件。");
}

async function loadLogPickDir() {
  const data = await api("GET", "/api/robots/" + encodeURIComponent(logRobot) + "/logs?dir=" + encodeURIComponent(logPickDir));
  document.querySelector("#logPickWhere").textContent = data.path || logPickDir;
  document.querySelector("#logPickUp").hidden = logPickDir === logPickRoot;
  const status = document.querySelector("#logPickStatus");
  const list = document.querySelector("#logPickList");
  const exportButton = document.querySelector("#logPickExport");
  if (data.missing) {
    list.innerHTML = "";
    status.textContent = "目录不存在";
    exportButton.disabled = true;
    return;
  }
  exportButton.disabled = false;
  const entries = data.entries || [];
  status.textContent = data.truncated ? "只列出前 " + entries.length + " 项。" : (data.file ? "这个路径是一个文件。" : (entries.length ? "" : "这个目录是空的。"));
  list.innerHTML = entries.map((item) => `<div class="log-entry">
    <input type="checkbox" data-log-pick="${esc(item.path)}" data-log-dir="${item.dir ? "1" : "0"}" data-log-file="${esc(item.name)}" ${logPickSelected.has(item.path) ? "checked" : ""}>
    ${item.dir ? `<button type="button" data-log-enter="${esc(item.path)}">${esc(item.name)}</button>` : `<span class="name">${esc(item.name)}</span>`}
    <span class="muted">${item.dir ? "文件夹" : formatLogSize(item.size)}</span>
  </div>`).join("");
}

function openLogPick(name, path) {
  logPickRoot = logModuleDir(path);
  logPickDir = logPickRoot;
  logPickSelected.clear();
  document.querySelector("#logPickTitle").textContent = "导出" + (name || "日志");
  document.querySelector("#logPickPath").textContent = path;
  document.querySelector('input[name="logPickMode"][value="all"]').checked = true;
  const box = document.querySelector("#logPickCompress");
  box.checked = true;
  box.disabled = false;
  document.querySelector("#logPickList").innerHTML = "";
  document.querySelector("#logPickStatus").textContent = "";
  document.querySelector("#logPickExport").disabled = false;
  syncLogPickMode();
  logPickDialog.showModal();
  run(async () => {
    await loadLogPickDir();
  });
}

async function downloadLogExport(body) {
  const response = await fetch("/api/robots/" + encodeURIComponent(logRobot) + "/logs", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    const text = await response.text();
    let message = text;
    try {
      message = JSON.parse(text).error || text;
    } catch (error) {
      message = text || response.statusText;
    }
    throw new Error(message || "导出失败");
  }
  const blob = await response.blob();
  const match = /filename="([^"]+)"/.exec(response.headers.get("Content-Disposition") || "");
  const file = match ? match[1] : logRobot + "-logs.zip";
  const link = document.createElement("a");
  const url = URL.createObjectURL(blob);
  link.href = url;
  link.download = file;
  document.body.appendChild(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1500);
  showNotice("已导出 " + file, true);
}

document.querySelector("#logModuleRows").addEventListener("click", (event) => {
  const row = event.target.closest("tr");
  if (!row) {
    return;
  }
  if (event.target.closest("[data-log-remove]")) {
    const rows = readLogRows().filter((_, index) => index !== [...document.querySelectorAll("#logModuleRows tr")].indexOf(row));
    paintLogModules(rows);
    return;
  }
  if (event.target.closest("[data-log-export]")) {
    const name = row.querySelector("[data-log-name]").value.trim();
    const path = row.querySelector("[data-log-path]").value.trim();
    if (!path) {
      showNotice("请先填写路径", false);
      return;
    }
    openLogPick(name, path);
  }
});
document.querySelector("#logAdd").addEventListener("click", () => {
  paintLogModules(readLogRows().concat([{ name: "", path: "" }]));
});
document.querySelector("#logSave").addEventListener("click", () => {
  run(async () => {
    await saveLogModules(readLogRows());
    showNotice("日志模块已保存", true);
  });
});
document.querySelector("#logClose").addEventListener("click", () => logDialog.close());
document.querySelectorAll('input[name="logPickMode"]').forEach((input) => {
  input.addEventListener("change", () => syncLogPickMode());
});
document.querySelector("#logPickCompress").addEventListener("change", () => syncLogPickCompress());
document.querySelector("#logPickUp").addEventListener("click", () => {
  if (logPickDir === logPickRoot) {
    return;
  }
  const slash = logPickDir.lastIndexOf("/");
  logPickDir = slash < 0 ? logPickRoot : logPickDir.slice(0, slash);
  if (!logPickDir.startsWith(logPickRoot)) {
    logPickDir = logPickRoot;
  }
  run(async () => {
    await loadLogPickDir();
  });
});
document.querySelector("#logPickList").addEventListener("click", (event) => {
  const enter = event.target.closest("[data-log-enter]");
  if (!enter) {
    return;
  }
  logPickDir = enter.dataset.logEnter;
  run(async () => {
    await loadLogPickDir();
  });
});
document.querySelector("#logPickList").addEventListener("change", (event) => {
  const box = event.target.closest("[data-log-pick]");
  if (!box) {
    return;
  }
  if (box.checked) {
    logPickSelected.set(box.dataset.logPick, { dir: box.dataset.logDir === "1", name: box.dataset.logFile });
  } else {
    logPickSelected.delete(box.dataset.logPick);
  }
  syncLogPickCompress();
});
document.querySelector("#logPickExport").addEventListener("click", () => {
  const mode = document.querySelector('input[name="logPickMode"]:checked').value;
  if (mode === "pick" && logPickSelected.size === 0) {
    showNotice("请至少选择一个文件或文件夹", false);
    return;
  }
  const hasDir = [...logPickSelected.values()].some((item) => item.dir);
  const body = mode === "all"
    ? { mode: "all", root: logPickRoot }
    : {
      mode: "pick",
      root: logPickRoot,
      paths: [...logPickSelected.keys()],
      compress: hasDir || document.querySelector("#logPickCompress").checked,
    };
  run(async () => {
    await downloadLogExport(body);
    logPickDialog.close();
  });
});
document.querySelector("#logPickClose").addEventListener("click", () => logPickDialog.close());

document.querySelector("#settings").addEventListener("submit", (event) => {
  event.preventDefault();
  run(async () => {
    await api("PUT", "/api/settings", {
      mqtt_ip: document.querySelector("#mqttIP").value.trim(),
      mqtt_port: document.querySelector("#mqttPort").value.trim(),
      mqtt_username: document.querySelector("#mqttUser").value.trim(),
      mqtt_password: document.querySelector("#mqttPassword").value,
    });
    mqttEditing = false;
    showNotice("MQTT 服务器已写入各车的 mqtt.yaml", true);
    await load();
  });
});

document.querySelector("#addForm").addEventListener("submit", (event) => {
  event.preventDefault();
  run(async () => {
    const body = {
      type: addType.value,
      index: Number(document.querySelector("#addIndex").value),
    };
    const customName = document.querySelector("#addName").value.trim();
    if (customName) {
      body.name = customName;
    }
    await api("POST", "/api/robots", body);
    document.querySelector("#addName").value = "";
    showNotice("已添加车辆，请设置初始位置", true);
    await load();
  });
});

document.querySelector("#fleet").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-fleet]");
  if (!button) {
    return;
  }
  const action = button.dataset.fleet;
  if (action === "clean" && !confirm("会停止容器，并删除全部车辆配置。继续？")) {
    return;
  }
  if (action === "down" && !confirm("会停止并移除容器，车辆配置仍保留。继续？")) {
    return;
  }
  run(async () => {
    const head = {
      start: "正在全部启动",
      stop: "正在全部停止",
      restart: "正在全部重启",
      up: "正在全部启动",
      down: "正在移除全部容器",
      remove: "正在移除全部容器",
    }[action] || "正在执行";
    showNotice(head, true);
    const stopWatch = action === "clean" ? () => {} : watchOp();
    try {
      await api("POST", "/api/fleet/" + action);
      showNotice(action === "clean" ? "车辆已清空" : "操作完成", true);
      await load();
    } finally {
      stopWatch();
    }
  });
});

let openRobotOps = null;

function closeRobotOpsMenus() {
  openRobotOps = null;
  document.querySelectorAll("#rows .ops-menu").forEach((menu) => {
    menu.hidden = true;
  });
  document.querySelectorAll("#rows button[data-ops-group]").forEach((button) => {
    button.setAttribute("aria-expanded", "false");
  });
}

function restoreRobotOpsMenu() {
  if (!openRobotOps) {
    return;
  }
  const row = [...document.querySelectorAll("#rows tr")].find((item) => item.dataset.name === openRobotOps.name);
  const button = row && row.querySelector(`button[data-ops-group="${openRobotOps.group}"]`);
  const menu = row && row.querySelector(`.ops-menu[data-ops-menu="${openRobotOps.group}"]`);
  if (!button || !menu) {
    openRobotOps = null;
    return;
  }
  menu.hidden = false;
  button.setAttribute("aria-expanded", "true");
  placeRobotOpsMenu(button, menu);
}

function placeRobotOpsMenu(button, menu) {
  const rect = button.getBoundingClientRect();
  menu.style.top = `${Math.round(rect.bottom + 4)}px`;
  menu.style.left = `${Math.round(rect.left)}px`;
  const menuRect = menu.getBoundingClientRect();
  if (menuRect.right > window.innerWidth - 8) {
    menu.style.left = `${Math.max(8, Math.round(window.innerWidth - menuRect.width - 8))}px`;
  }
  if (menuRect.bottom > window.innerHeight - 8) {
    menu.style.top = `${Math.max(8, Math.round(rect.top - menuRect.height - 4))}px`;
  }
}

function toggleRobotOpsMenu(button) {
  const row = button.closest("tr");
  const menu = row && row.querySelector(`.ops-menu[data-ops-menu="${button.dataset.opsGroup}"]`);
  const willOpen = menu && menu.hidden;
  const next = willOpen && row ? { name: row.dataset.name, group: button.dataset.opsGroup } : null;
  closeRobotOpsMenus();
  openRobotOps = next;
  if (!next || !menu) {
    return;
  }
  menu.hidden = false;
  button.setAttribute("aria-expanded", "true");
  placeRobotOpsMenu(button, menu);
}

document.addEventListener("click", (event) => {
  if (event.target.closest("#rows button[data-ops-group], #rows .ops-menu")) {
    return;
  }
  closeRobotOpsMenus();
});
document.addEventListener("keydown", (event) => {
  if (event.key === "Escape") {
    closeRobotOpsMenus();
  }
});
document.addEventListener("scroll", () => {
  if (!openRobotOps) {
    return;
  }
  const row = [...document.querySelectorAll("#rows tr")].find((item) => item.dataset.name === openRobotOps.name);
  const button = row && row.querySelector(`button[data-ops-group="${openRobotOps.group}"]`);
  const menu = row && row.querySelector(`.ops-menu[data-ops-menu="${openRobotOps.group}"]`);
  if (!button || !menu || menu.hidden) {
    return;
  }
  placeRobotOpsMenu(button, menu);
}, true);

rows.addEventListener("click", (event) => {
  const groupButton = event.target.closest("button[data-ops-group]");
  if (groupButton) {
    toggleRobotOpsMenu(groupButton);
    return;
  }
  const button = event.target.closest("button[data-act]");
  if (!button) {
    return;
  }
  closeRobotOpsMenus();
  const row = button.closest("tr");
  const name = row.dataset.name;
  const action = button.dataset.act;
  if (action === "vcs") {
    const robot = robotsByName[name];
    const port = robot && robot.vcs_port;
    if (!port) {
      showNotice(name + " 还没有 VCS 映射端口", false);
      return;
    }
    const host = location.hostname || (robot && robot.ip) || "127.0.0.1";
    window.open("http://" + host + ":" + port + "/", "_blank", "noopener");
    return;
  }
  if (action === "pose" || (action === "start" && robotsByName[name] && robotsByName[name].pose_unset)) {
    startAfterPose = action === "start" ? name : "";
    run(() => openPose(name));
    return;
  }
  if (action === "edit") {
    editingName = name;
    document.querySelector("#editAlias").value = name;
    fillTypes(editType, row.dataset.type);
    document.querySelector("#editIndex").value = row.dataset.index;
    editDialog.showModal();
    return;
  }
  if (action === "topics") {
    openTopics(name);
    return;
  }
  if (action === "logs") {
    openLogDialog(name);
    return;
  }
  if (action === "delete" && !confirm("删除 " + name + " ？对应挂载目录会一起去掉。")) {
    return;
  }
  if (action === "clear-errors" && !confirm("向 " + name + " 下发清错（epzl-clearErrors）？只清历史/过期错误，不取消订单。")) {
    return;
  }
  if (action === "reset" && !confirm("向 " + name + " 下发复位订单（epzl-resetOrder）？将关闭当前订单并清历史/过期错误。")) {
    return;
  }
  if (action === "recover" && !confirm("恢复 " + name + " 网关？将挪走过大的 state 快照、重启 ep-vda5050-gateway，并复位/取消该车任务。用于容器在跑但无心跳。")) {
    return;
  }
  if (action === "restore-config" && !confirm("恢复 " + name + " 的配置？将重新安装运动控制、网关和车体包，按车型刷新车辆配置服务，并重启容器。")) {
    return;
  }
  if (action === "set-loaded" || action === "set-empty") {
    const loaded = action === "set-loaded";
    const tip = loaded
      ? "将 " + name + " 设为有货（假定载货 + 仿真撞板）？"
      : "将 " + name + " 设为空载（清假定载货与仿真撞板）？";
    if (!confirm(tip)) {
      return;
    }
    run(async () => {
      await api("POST", "/api/robots/" + encodeURIComponent(name) + "/load", { loaded });
      showNotice(name + (loaded ? " 已设为有货" : " 已设为空载"), true);
      await load();
    });
    return;
  }
  const verb = { start: "启动", stop: "停止", restart: "重启", down: "移除容器", remove: "移除容器" }[action];
  run(async () => {
    if (action === "delete") {
      await api("DELETE", "/api/robots/" + encodeURIComponent(name));
      showNotice("已删除 " + name, true);
      await load();
      return;
    }
    const stopWatch = verb ? watchOp() : () => {};
    if (verb) {
      showNotice("正在" + verb + " " + name + "…", true);
    }
    if (action === "recover") {
      showNotice("正在恢复 " + name + " 网关…", true);
    }
    if (action === "restore-config") {
      showNotice("正在恢复 " + name + " 的配置…", true);
    }
    try {
      const resp = await api("POST", "/api/robots/" + encodeURIComponent(name) + "/" + action);
      const done = action === "reset"
        ? name + " 已下发复位订单"
        : action === "clear-errors"
          ? name + " 已下发清错"
          : action === "recover"
            ? name + " 网关已恢复" + (resp && resp.detail ? "（" + resp.detail + "）" : "")
            : action === "restore-config"
              ? name + " 已恢复配置"
              : name + " 已" + verb;
      showNotice(done, true);
      await load();
    } finally {
      stopWatch();
    }
  });
});

const poseRoles = { charge: "充电", rest: "休息", storage: "库位", door: "门" };
let startAfterPose = "";
let poseForFinish = null;
let holdContinueTask = 0;
let holdFinishTask = 0;

async function openPose(name) {
  poseRobot = name;
  document.querySelector("#poseName").textContent = name;
  posePicker.hidden = true;
  poseDialog.classList.remove("with-picker");
  document.querySelector("#poseFilter").value = "";
  document.querySelector("#posePoints").innerHTML = "";
  const [pose, listed] = await Promise.all([
    api("GET", "/api/robots/" + encodeURIComponent(name) + "/pose"),
    api("GET", "/api/pose-maps"),
  ]);
  poseMapList = listed.maps || [];
  poseMap.innerHTML = poseMapList.map((item, index) => {
    const label = item.map_id || item.scenario_name;
    return `<option value="${index}">${esc(label)}</option>`;
  }).join("");
  if (!poseMapList.length) {
    poseMap.innerHTML = `<option value="">还没有地图</option>`;
  }
  const current = poseMapList.findIndex((item) => item.map_id === pose.map_id);
  if (current >= 0) {
    poseMap.value = String(current);
  }
  document.querySelector("#poseX").value = pose.x;
  document.querySelector("#poseY").value = pose.y;
  document.querySelector("#poseTheta").value = pose.theta;
  syncPoseAction();
  poseDialog.showModal();
}

function syncPoseAction() {
  const robot = robotsByName[poseRobot];
  const running = !!(robot && robot.running);
  const offline = !!(robot && robot.running && !robot.online);
  document.querySelector("#poseSave").textContent = running ? "重定位" : "保存";
  if (offline) {
    document.querySelector("#poseHint").textContent = "这台车当前离线。保存后仍写入新位置，监视和交管马上按新位置计算；心跳恢复后会按这个位置重定位。";
    return;
  }
  document.querySelector("#poseHint").textContent = running
    ? "保存后写入位姿文件，并下发 initPosition 重定位即时动作，定位会马上更新。"
    : startAfterPose === poseRobot
      ? "保存后写入位姿文件并启动这台车。启动后会自动下发重定位。"
      : "保存后写入位姿文件。车辆启动后会自动下发重定位即时动作。";
}

function renderPosePoints() {
  const query = document.querySelector("#poseFilter").value.trim().toLowerCase();
  const box = document.querySelector("#posePoints");
  const groups = ["charge", "rest", "storage", "door"];
  box.innerHTML = groups.map((role) => {
    const points = posePointList.filter((point) => point.role === role && (!query || String(point.id).toLowerCase().includes(query)));
    if (!points.length) {
      return "";
    }
    const buttons = points.map((point) => `<button type="button" class="pose-point" data-pose-id="${esc(point.id)}" title="${esc(point.id)}">${esc(point.id)}</button>`).join("");
    return `<p class="pose-group">${poseRoles[role]}<span>${points.length}</span></p><div class="pose-chips">${buttons}</div>`;
  }).join("");
  if (!box.innerHTML) {
    box.innerHTML = `<p class="muted">这张地图没有充电点、休息点、库位或门。</p>`;
  }
}

async function loadPosePoints() {
  const item = poseMapList[Number(poseMap.value)];
  document.querySelector("#posePoints").innerHTML = `<p class="muted">正在读取点位</p>`;
  if (!item) {
    posePointList = [];
    renderPosePoints();
    return;
  }
  const data = await api("GET", "/api/scenarios/" + encodeURIComponent(item.scenario_id) + "/maps/" + encodeURIComponent(item.map_id) + "/pose-points");
  posePointList = data.points || [];
  renderPosePoints();
}

document.querySelector("#poseShortcut").addEventListener("click", () => {
  const show = posePicker.hidden;
  posePicker.hidden = !show;
  poseDialog.classList.toggle("with-picker", show);
  if (show) {
    run(loadPosePoints);
  }
});

poseMap.addEventListener("change", () => {
  if (!posePicker.hidden) {
    run(loadPosePoints);
  }
});

document.querySelector("#poseFilter").addEventListener("input", renderPosePoints);

document.querySelector("#posePoints").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-pose-id]");
  if (!button) {
    return;
  }
  const point = posePointList.find((item) => item.id === button.dataset.poseId);
  if (!point) {
    return;
  }
  document.querySelector("#poseX").value = point.x;
  document.querySelector("#poseY").value = point.y;
  document.querySelector("#poseTheta").value = point.theta;
});

function currentPoseBody() {
  const item = poseMapList[Number(poseMap.value)];
  if (!item) {
    return null;
  }
  return {
    scenario_id: item.scenario_id,
    map_id: item.map_id,
    x: Number(document.querySelector("#poseX").value),
    y: Number(document.querySelector("#poseY").value),
    theta: Number(document.querySelector("#poseTheta").value),
  };
}

document.querySelector("#poseCancel").addEventListener("click", () => {
  startAfterPose = "";
  poseDialog.close();
});
poseDialog.addEventListener("close", () => {
  startAfterPose = "";
  poseForFinish = null;
});

document.querySelector("#poseForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const body = currentPoseBody();
  if (!body) {
    showNotice("请选择地图", false);
    return;
  }
  if (poseForFinish) {
    const finish = poseForFinish;
    poseForFinish = null;
    run(async () => {
      await api("POST", "/api/tasks/" + finish.id + "/finish", {
        reset: finish.reset,
        clear: finish.clear,
        relocate: true,
        scenario_id: body.scenario_id,
        map_id: body.map_id,
        x: body.x,
        y: body.y,
        theta: body.theta,
      });
      poseDialog.close();
      showNotice("任务已强制完成", true);
      await loadTasks(true);
    });
    return;
  }
  const name = poseRobot;
  const pendingStart = startAfterPose === name;
  run(async () => {
    const saved = await api("PUT", "/api/robots/" + encodeURIComponent(name) + "/pose", body);
    poseDialog.close();
    await load();
    if (pendingStart) {
      showNotice("正在启动 " + name + "…", true);
      const stopWatch = watchOp();
      try {
        await api("POST", "/api/robots/" + encodeURIComponent(name) + "/start");
        showNotice(name + " 已按初始位置启动", true);
        await load();
      } finally {
        stopWatch();
      }
      return;
    }
    if (saved && saved.relocated) {
      showNotice(saved.offline ? name + " 当前离线，新位置已写入并下发重定位" : name + " 已下发重定位", true);
    } else if (saved && saved.offline) {
      showNotice(name + " 当前离线，新位置已写入。监视和交管按这个位置计算，上线后自动重定位", true);
    } else {
      showNotice(name + " 的初始位置已写入，启动后自动重定位", true);
    }
  });
});

document.querySelector("#editForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const name = editingName;
  run(async () => {
    const savedName = document.querySelector("#editAlias").value.trim();
    await api("PUT", "/api/robots/" + encodeURIComponent(name), {
      type: editType.value,
      index: Number(document.querySelector("#editIndex").value),
      name: savedName,
    });
    editDialog.close();
    showNotice("已更新 " + (savedName || editType.value + "-" + document.querySelector("#editIndex").value), true);
    await load();
  });
});

document.querySelector("#editCancel").addEventListener("click", () => editDialog.close());

function openTopics(name) {
  topicRobot = name;
  document.querySelector("#topicRobot").textContent = name;
  renderTopicSwitches(robotsByName[name] || {});
  document.querySelector("#topicDialog").showModal();
}

function renderTopicSwitches(robot) {
  const box = document.querySelector("#topicSwitches");
  const items = robot.subscriptions || [];
  box.innerHTML = items.map((item) => `
    <div class="topic-switch">
      <div>
        <strong>${esc(item.label)}</strong>
        <code>${esc(item.topic)}</code>
      </div>
      <div class="topic-actions">
        <button type="button" data-topic="${esc(item.topic)}" data-on="${item.subscribed ? "1" : "0"}" class="${item.subscribed ? "on" : ""}">${item.subscribed ? "已订阅" : "订阅"}</button>
        <button type="button" class="ghost" data-detail="${esc(item.topic)}" data-label="${esc(item.label)}">话题详情</button>
      </div>
    </div>`).join("");
}

document.querySelector("#topicSwitches").addEventListener("click", (event) => {
  const detail = event.target.closest("button[data-detail]");
  if (detail && topicRobot) {
    openDetail(topicRobot, detail.dataset.detail, detail.dataset.label);
    return;
  }
  const button = event.target.closest("button[data-topic]");
  if (!button || !topicRobot) {
    return;
  }
  const robot = robotsByName[topicRobot] || {};
  const topics = (robot.topics || []).filter((topic) => topic !== button.dataset.topic);
  if (button.dataset.on !== "1") {
    topics.push(button.dataset.topic);
  }
  const name = topicRobot;
  run(async () => {
    await api("PUT", "/api/robots/" + encodeURIComponent(name) + "/topics", { topics });
    await load();
    if (topicRobot === name && robotsByName[name]) {
      renderTopicSwitches(robotsByName[name]);
    }
    showNotice(name + (button.dataset.on === "1" ? " 已取消订阅" : " 已订阅"), true);
  });
});

document.querySelector("#topicCancel").addEventListener("click", () => {
  document.querySelector("#topicDialog").close();
});

document.querySelector("#detailClose").addEventListener("click", () => {
  document.querySelector("#detailDialog").close();
});

document.querySelector("#detailDialog").addEventListener("close", () => {
  window.clearInterval(detailTimer);
  detailTimer = 0;
  detailName = "";
  detailTopic = "";
  closePayload();
});

function openDetail(name, topic, label) {
  detailName = name;
  detailTopic = topic;
  detailLimit = 10;
  detailSignature = "";
  closePayload();
  document.querySelector("#detailTitle").textContent = (label || topic) + " 话题详情";
  document.querySelector("#detailMeta").textContent = "正在读取话题记录";
  document.querySelector("#detailMessages").replaceChildren();
  document.querySelector("#detailDialog").showModal();
  refreshDetail();
  window.clearInterval(detailTimer);
  detailTimer = window.setInterval(refreshDetail, 1000);
}

async function refreshDetail() {
  const dialog = document.querySelector("#detailDialog");
  if (!detailName || !detailTopic || !dialog.open) {
    return;
  }
  const name = detailName;
  const topic = detailTopic;
  try {
    const data = await api("GET", "/api/robots/" + encodeURIComponent(name) + "/records?limit=" + detailLimit + "&topic=" + encodeURIComponent(topic));
    if (detailName !== name || detailTopic !== topic) {
      return;
    }
    paintDetail(data);
  } catch (error) {
    if (detailName === name) {
      document.querySelector("#detailMeta").textContent = error.message;
    }
  }
}

function paintDetail(data) {
  const topic = (data.topics || [])[0] || { topic: detailTopic, total: 0, items: [] };
  const meta = document.querySelector("#detailMeta");
  const items = topic.items || [];
  meta.textContent = topic.total ? "共 " + topic.total + " 条，显示最近 " + items.length + " 条概要。" : "这个话题还没有报文。最多保留 1000 条。";
  const box = document.querySelector("#detailMessages");
  const signature = JSON.stringify(data);
  if (signature === detailSignature) {
    return;
  }
  detailSignature = signature;
  box.replaceChildren();
  const path = document.createElement("p");
  path.className = "count";
  path.textContent = topic.topic || detailTopic;
  box.append(path);
  if (!items.length) {
    const empty = document.createElement("p");
    empty.className = "muted";
    empty.textContent = "还没有报文";
    box.append(empty);
    return;
  }
  for (const item of items) {
    const row = document.createElement("div");
    row.className = "record-row";
    if (String(item.id) === detailRecord) {
      row.classList.add("selected");
    }
    const text = document.createElement("div");
    const when = document.createElement("span");
    when.className = "when";
    when.textContent = clock(item.at) || "—";
    const sum = document.createElement("span");
    sum.className = "sum";
    sum.textContent = item.summary || "";
    text.append(when, sum);
    const button = document.createElement("button");
    button.type = "button";
    button.textContent = "查看报文";
    button.dataset.record = String(item.id);
    row.append(text, button);
    box.append(row);
  }
  if (topic.total > items.length) {
    const more = document.createElement("button");
    more.type = "button";
    more.className = "ghost";
    more.textContent = "更多";
    more.dataset.more = "1";
    box.append(more);
  }
}

document.querySelector("#detailMessages").addEventListener("click", (event) => {
  const more = event.target.closest("button[data-more]");
  if (more) {
    detailLimit += 10;
    detailSignature = "";
    refreshDetail();
    return;
  }
  const button = event.target.closest("button[data-record]");
  if (!button || !detailName) {
    return;
  }
  const name = detailName;
  const id = button.dataset.record;
  api("GET", "/api/robots/" + encodeURIComponent(name) + "/records/" + encodeURIComponent(id)).then((record) => {
    if (detailName !== name) {
      return;
    }
    detailRecord = id;
    markRecord(id);
    document.querySelector("#payloadTitle").textContent = record.topic || "报文";
    document.querySelector("#payloadBody").textContent = pretty(record.payload || "");
    document.querySelector("#payloadPane").hidden = false;
    document.querySelector("#detailDialog").classList.add("with-payload");
  }).catch((error) => {
    showNotice(error.message, false);
  });
});

document.querySelector("#payloadClose").addEventListener("click", () => {
  closePayload();
});

function markRecord(id) {
  document.querySelectorAll("#detailMessages .record-row").forEach((row) => {
    const button = row.querySelector("button[data-record]");
    row.classList.toggle("selected", !!button && button.dataset.record === id);
  });
}

function closePayload() {
  detailRecord = "";
  const pane = document.querySelector("#payloadPane");
  if (pane) {
    pane.hidden = true;
  }
  const dialog = document.querySelector("#detailDialog");
  if (dialog) {
    dialog.classList.remove("with-payload");
  }
  markRecord("");
}

function clock(value) {
  const date = new Date(value);
  if (Number.isNaN(date.getTime()) || date.getFullYear() < 2000) {
    return "";
  }
  return date.toLocaleTimeString("zh-CN", { hour12: false });
}

function pretty(payload) {
  try {
    return JSON.stringify(JSON.parse(payload), null, 2);
  } catch {
    return payload;
  }
}

document.querySelector("#mqttConnect").addEventListener("click", () => {
  run(async () => {
    const result = await api("POST", "/api/mqtt/connect");
    showNotice(result.connected ? "已连接 MQTT 服务器" : "未连上 MQTT 服务器", result.connected);
    await load();
  });
});

document.querySelector("#mqttEdit").addEventListener("click", () => {
  if (document.querySelector("#mqttEdit").disabled) {
    return;
  }
  mqttEditing = true;
  document.querySelector("#mqttView").hidden = true;
  document.querySelector("#settings").hidden = false;
});

document.querySelector("#mqttCancel").addEventListener("click", () => {
  mqttEditing = false;
  lastRobotKey = "";
  load().catch((error) => showNotice(error.message, false));
});

const scenarioRows = document.querySelector("#scenarioRows");
const scenarioSummary = document.querySelector("#scenarioSummary");
const scenarioDialog = document.querySelector("#scenarioDialog");
const scenarioCreateDialog = document.querySelector("#scenarioCreateDialog");
const mapCreateDialog = document.querySelector("#mapCreateDialog");
const mapPreview = document.querySelector("#mapPreview");
const mapEditDialog = document.querySelector("#mapEditDialog");
const expandedScenarios = new Set();
const scenarioDetails = {};
let scenarioList = { scenarios: [], sources: [] };
let mapView = null;
let mapEdit = null;
let mapBrowse = null;
let layoutReviewQueue = null;
let mapSaveTimer = null;
let mapSaving = null;
const mapSelection = { nodes: new Set(), lines: new Set(), texts: new Set(), regions: new Set() };

function mapFold(id) {
  const detail = scenarioDetails[id];
  if (!detail) {
    return `<tr class="map-fold"><td colspan="9">正在读取地图</td></tr>`;
  }
  const maps = detail.maps || [];
  const body = maps.length ? maps.map((item) => `<tr>
      <td>${esc(item.map_id || "")}${item.issue ? `<span class="issue">${esc(item.issue)}</span>` : ""}<span class="sub">${esc(item.file || "")}</span></td>
      <td>${item.nodes}</td>
      <td>${item.lines}</td>
      <td>${item.curves || 0}</td>
      <td>${item.storages || 0}</td>
      <td>${item.charges || 0}</td>
      <td>${item.rests || 0}</td>
      <td>${item.doors || 0}</td>
      <td class="when">${esc(formatTime(item.created_at))}</td>
      <td class="when">${esc(formatTime(item.updated_at))}</td>
      <td class="ops">
        <button type="button" data-preview="${esc(item.map_id)}" data-owner="${esc(id)}">预览</button>
        <button type="button" data-edit-map="${esc(item.map_id)}" data-owner="${esc(id)}">编辑</button>
        <button type="button" data-map-meta="${esc(item.map_id)}" data-owner="${esc(id)}">属性</button>
        <button type="button" class="danger" data-delete-map="${esc(item.map_id)}" data-owner="${esc(id)}">删除</button>
      </td>
    </tr>`).join("") : `<tr><td colspan="11">还没有地图。可在操作栏新增或导入。</td></tr>`;
  return `<tr class="map-fold"><td colspan="9"><table class="map-table">
    <thead><tr><th>地图</th><th>节点</th><th>道路</th><th>曲线</th><th>库位</th><th>充电</th><th>休息</th><th>门</th><th class="when">创建时间</th><th class="when">修改时间</th><th class="ops">操作</th></tr></thead>
    <tbody>${body}</tbody></table></td></tr>`;
}

function renderScenarios(data) {
  scenarioList = data;
  const items = data.scenarios || [];
  scenarioSummary.textContent = `共 ${items.length} 场`;
  if (!items.length) {
    scenarioRows.innerHTML = `<tr><td colspan="9">还没有场景。可以新增一场，或把场景目录放到 scenarios/ 下后重新导入。</td></tr>`;
  } else {
    scenarioRows.innerHTML = items.map((item) => {
      const issue = item.issue ? `<span class="issue">${esc(item.issue)}</span>` : "";
      const open = expandedScenarios.has(item.id);
      const locked = item.map_count > 0;
      return `<tr>
        <td>${esc(item.name)}${issue}<span class="sub">${esc(item.warehouse_id || "")}</span></td>
        <td>${esc(item.site_id || "")}</td>
        <td>${item.map_count}</td>
        <td>${item.robot_count}</td>
        <td>${item.slot_count}</td>
        <td>${esc(item.order_id || "")}</td>
        <td class="when">${esc(formatTime(item.created_at))}</td>
        <td class="when">${esc(formatTime(item.updated_at))}</td>
        <td class="ops">
          <button type="button" class="ghost" data-fold="${esc(item.id)}">${open ? "收起" : "地图列表"}</button>
          <button type="button" data-add-map="${esc(item.id)}">新增地图</button>
          <button type="button" data-import-map="${esc(item.id)}">导入地图</button>
          <button type="button" data-scenario="${esc(item.id)}">统计数据</button>
          <button type="button" class="danger" data-delete-scenario="${esc(item.id)}" ${locked ? "disabled" : ""} title="${locked ? "有地图时不能删除" : ""}">删除</button>
        </td>
      </tr>${open ? mapFold(item.id) : ""}`;
    }).join("");
  }
  syncMonitorScenarios();
}

async function loadScenarios() {
  renderScenarios(await api("GET", "/api/scenarios"));
}

const markKindName = {
  "Pallet Rack": "托盘货架",
  "Recycle Rack": "回收架",
  "Stacking Rack": "堆垛架",
  Stack: "堆叠",
  "Roller Conveyor": "滚筒线",
  Truck: "卡车装卸",
  Ground: "接驳点",
  shelf: "托盘货架",
  flat: "接驳点",
  cage: "堆叠",
  stack: "堆叠",
};

function statSum(rows, key) {
  return rows.reduce((sum, item) => sum + (Number(item[key]) || 0), 0);
}

function paintScenario(data) {
  document.querySelector("#scenarioTitle").textContent = "地图统计";
  document.querySelector("#scenarioMeta").textContent = [data.name, data.site_id, data.warehouse_id].filter(Boolean).join(" · ");
  const box = document.querySelector("#scenarioStats");
  const rows = data.map_stats || [];
  if (!rows.length) {
    box.innerHTML = `<p>这个场景还没有地图。</p>`;
    return;
  }
  const cards = [
    ["地图", rows.length],
    ["节点", statSum(rows, "nodes")],
    ["道路", statSum(rows, "lines")],
    ["道路长度", `${statSum(rows, "length").toFixed(1)} m`],
    ["曲线", statSum(rows, "curves")],
    ["库区线", statSum(rows, "storage_lines")],
    ["可自旋", statSum(rows, "spins")],
    ["库位", statSum(rows, "marks")],
  ];
  const kinds = (data.mark_kinds || []).filter((item) => item.count).map((item) => `${markKindName[item.kind] || item.kind || "未分类"} ${item.count}`).join("、");
  const cell = (item, key) => key === "length" ? `${Number(item[key] || 0).toFixed(1)} m` : item[key];
  const total = {
    map_id: "合计",
    nodes: statSum(rows, "nodes"),
    path_nodes: statSum(rows, "path_nodes"),
    storage_nodes: statSum(rows, "storage_nodes"),
    charges: statSum(rows, "charges"),
    rests: statSum(rows, "rests"),
    doors: statSum(rows, "doors"),
    boundaries: statSum(rows, "boundaries"),
    lines: statSum(rows, "lines"),
    straights: statSum(rows, "straights"),
    curves: statSum(rows, "curves"),
    storage_lines: statSum(rows, "storage_lines"),
    both_way: statSum(rows, "both_way"),
    one_way: statSum(rows, "one_way"),
    spins: statSum(rows, "spins"),
    marks: statSum(rows, "marks"),
    areas: statSum(rows, "areas"),
    length: statSum(rows, "length"),
  };
  const line = (item, totalRow) => `<tr${totalRow ? ` class="total"` : ""}>
    <td>${esc(item.map_id)}</td>
    <td>${cell(item, "nodes")}</td><td>${cell(item, "path_nodes")}</td><td>${cell(item, "storage_nodes")}</td>
    <td>${cell(item, "charges")}</td><td>${cell(item, "rests")}</td><td>${cell(item, "doors")}</td><td>${cell(item, "boundaries")}</td>
    <td>${cell(item, "lines")}</td><td>${cell(item, "straights")}</td><td>${cell(item, "curves")}</td><td>${cell(item, "storage_lines")}</td>
    <td>${cell(item, "both_way")}</td><td>${cell(item, "one_way")}</td><td>${cell(item, "spins")}</td>
    <td>${cell(item, "marks")}</td><td>${cell(item, "areas")}</td><td>${cell(item, "length")}</td>
  </tr>`;
  box.innerHTML = `
    <div class="stat-grid">${cards.map(([label, value]) => `<div class="stat-card"><strong>${esc(String(value))}</strong><span>${esc(label)}</span></div>`).join("")}</div>
    <p class="muted">单向路只有一个行驶方向，其余算双向。库区线是倒车进入的支路。可自旋不含库位。</p>
    <div class="table-wrap"><table class="stat-table">
      <thead><tr>
        <th>地图</th><th>节点</th><th>路径点</th><th>库位节点</th><th>充电</th><th>休息</th><th>门</th><th>分区</th>
        <th>道路</th><th>直线</th><th>曲线</th><th>库区线</th><th>双向</th><th>单向</th><th>可自旋</th><th>库位</th><th>库区</th><th>长度</th>
      </tr></thead>
      <tbody>${rows.map((item) => line(item, false)).join("")}${line(total, true)}</tbody>
    </table></div>
    <p class="muted">${kinds ? `库位图形：${esc(kinds)}。` : "没有库位图形。"}</p>`;
}

async function openScenario(id) {
  scenarioDialog.showModal();
  document.querySelector("#scenarioTitle").textContent = "地图统计";
  document.querySelector("#scenarioMeta").textContent = "正在读取";
  document.querySelector("#scenarioStats").textContent = "";
  paintScenario(await api("GET", `/api/scenarios/${encodeURIComponent(id)}`));
}

async function toggleScenarioMaps(id) {
  if (expandedScenarios.has(id)) {
    expandedScenarios.delete(id);
    renderScenarios(scenarioList);
    return;
  }
  expandedScenarios.add(id);
  renderScenarios(scenarioList);
  if (!scenarioDetails[id]) {
    scenarioDetails[id] = await api("GET", `/api/scenarios/${encodeURIComponent(id)}`);
    renderScenarios(scenarioList);
  }
}

function mapPath(scenarioId, mapId) {
  return `/api/scenarios/${encodeURIComponent(scenarioId)}/maps/${encodeURIComponent(mapId)}`;
}

async function refreshScenarioMaps(scenarioId) {
  await loadScenarios();
  expandedScenarios.add(scenarioId);
  scenarioDetails[scenarioId] = await api("GET", `/api/scenarios/${encodeURIComponent(scenarioId)}`);
  renderScenarios(scenarioList);
}

function newMapBrowseState() {
  return { searchQuery: "", searchAt: -1, searchMark: null, shortestPath: null };
}

async function openMapEditor(scenarioId, mapId) {
  mapBrowse = null;
  mapEdit = {
    scenarioId, mapId, dirty: false, tool: "select", undo: [], redo: [],
    anchor: null, lineSnap: null, propsKey: "", autoNote: "", propFold: {}, openSlot: null,
    searchQuery: "", searchAt: -1, searchMark: null, shortestPath: null,
  };
  startMapAutosave();
  refreshMapEdit();
  if (!mapPreview.open) {
    mapPreview.showModal();
  }
  showMap(await api("GET", `${mapPath(scenarioId, mapId)}/geometry`));
  fillMapSlotDatalist();
}

function openMapCreateDialog(scenarioId, mode) {
  const importMode = mode === "import";
  mapCreateDialog.dataset.scenario = scenarioId;
  mapCreateDialog.dataset.mode = importMode ? "import" : "create";
  document.querySelector("#mapCreateTitle").textContent = importMode ? "导入地图" : "新增地图";
  document.querySelector("#mapCreateScenario").textContent = `场景：${scenarioId}`;
  document.querySelector("#mapCreateSubmit").textContent = importMode ? "导入" : "保存";
  document.querySelector("#mapCreateForm").reset();
  const wrap = document.querySelector("#mapNewImportWrap");
  const file = document.querySelector("#mapNewImportFile");
  wrap.hidden = !importMode;
  file.required = importMode;
  file.value = "";
  mapCreateDialog.showModal();
}

function isSiteMapHead(text) {
  return text.includes('"mapGroupName"') || (text.includes('"maps"') && text.includes('"storageLocations"'));
}

async function importSiteMapFile(file, scenarioId, mapId, fileName, description) {
  const query = new URLSearchParams({ map_id: mapId });
  if (fileName) {
    query.set("file", fileName);
  }
  if (description) {
    query.set("description", description);
  }
  const response = await fetch(`/api/scenarios/${encodeURIComponent(scenarioId)}/maps/import?${query}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: file,
  });
  const text = await response.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
  }
  if (!response.ok) {
    throw new Error((data && data.error) || text || response.statusText);
  }
  return data;
}

function importedMapID(stats, fallback) {
  const maps = stats && stats.maps;
  if (maps && maps.length > 1) {
    const found = maps.find((item) => item.map_id === fallback);
    return (found || maps[0]).map_id;
  }
  return (stats && stats.map_id) || fallback;
}

function siteMapNotice(stats) {
  const nodes = stats.nodes || 0;
  const lines = stats.lines || 0;
  const slots = stats.slots || 0;
  const areas = stats.areas || 0;
  const maps = (stats.maps && stats.maps.length) || 0;
  const head = maps > 1 ? `已导入 ${maps} 张现场地图` : "已导入现场地图";
  return `${head}：${nodes} 个点、${lines} 条线、${slots} 个库位、${areas} 个库区`;
}

function readMapImportFile(file) {
  return new Promise((resolve, reject) => {
    if (!file) {
      reject(new Error("请选择地图 JSON"));
      return;
    }
    const reader = new FileReader();
    reader.onload = () => {
      try {
        resolve(normalizeImportedGeometry(JSON.parse(String(reader.result || ""))));
      } catch (error) {
        reject(error instanceof Error ? error : new Error("导入失败"));
      }
    };
    reader.onerror = () => reject(new Error("无法读取文件"));
    reader.readAsText(file);
  });
}

const MAP_COLORS = {
  road: "#3d5166",
  node: "#6d8298",
  storage: "#3ecf8e",
  charge: "#f0b429",
  rest: "#5aa9ff",
  door: "#e06c9f",
  boundary: "#9aa5b1",
  curve: "#3d5166",
};
const MAP_LABELS = {
  storage: "库位", charge: "充电", rest: "休息", door: "门", node: "路径点", boundary: "边界",
};
const MAP_ROLES = ["node", "storage", "charge", "rest", "door", "boundary"];
const ACTION_TYPES = ["pick", "drop", "startCharging", "stopCharging", "epzl-scanCode", "epzl-weighing", "epzl-inplaceRotation", "epzl-forkControl", "epzl-pickByPerception"];
const defaultSlotKind = "Pallet Rack";
const SLOT_KIND_ALIAS = { shelf: "Pallet Rack", flat: "Ground", stack: "Stack", cage: "Stack" };
const SLOT_KINDS = [
  ["Pallet Rack", "托盘货架"],
  ["Recycle Rack", "回收架"],
  ["Stacking Rack", "堆垛架"],
  ["Stack", "堆叠"],
  ["Roller Conveyor", "滚筒线"],
  ["Truck", "卡车装卸"],
  ["Ground", "接驳点"],
];

function slotKindValue(kind) {
  const text = String(kind || "").trim();
  if (SLOT_KIND_ALIAS[text]) {
    return SLOT_KIND_ALIAS[text];
  }
  if (SLOT_KINDS.some(([value]) => value === text)) {
    return text;
  }
  return defaultSlotKind;
}

let typeCatalog = null;
const FALLBACK_SLOT_TYPES = SLOT_KINDS.map(([id, name]) => ({ id, protocol: id, name, width: 0, depth: 0, height: 0, note: "", builtin: true }));
const FALLBACK_CARRIER_TYPES = [
  ["Pallet", "托盘"],
  ["Cage", "料笼"],
  ["Stacking Rack", "堆垛架"],
  ["Wooden Box", "木箱"],
  ["Extra Wide Box", "超宽载具"],
].map(([id, name]) => ({ id, protocol: id, name, width: 0, depth: 0, height: 0, weight: 0, leg_width: 0, leg_height: 0, note: "", builtin: true }));

function slotProfiles() {
  return (typeCatalog && typeCatalog.slot_types && typeCatalog.slot_types.length) ? typeCatalog.slot_types : FALLBACK_SLOT_TYPES;
}

function carrierProfiles() {
  return (typeCatalog && typeCatalog.carrier_types && typeCatalog.carrier_types.length) ? typeCatalog.carrier_types : FALLBACK_CARRIER_TYPES;
}

function slotProfile(id) {
  const text = String(id || "").trim();
  return slotProfiles().find((item) => item.id === text) || slotProfiles().find((item) => item.builtin && item.protocol === text) || null;
}

function carrierProfile(id) {
  const text = String(id || "").trim();
  return carrierProfiles().find((item) => item.id === text) || null;
}

function slotTypeID(node) {
  const slots = node ? slotsAt(node) : [];
  const stored = slots[0] && slots[0].slot_type;
  const profile = slotProfile(stored) || slotProfile(node && node.slot_kind);
  return profile ? profile.id : defaultSlotKind;
}

function slotKindOptions(current) {
  const profile = slotProfile(current) || slotProfile(defaultSlotKind);
  const value = profile ? profile.id : defaultSlotKind;
  return slotProfiles().map((item) => `<option value="${esc(item.id)}" ${item.id === value ? "selected" : ""}>${esc(item.name)}</option>`).join("");
}

function allowedCarriers(node) {
  const seen = new Set();
  return (Array.isArray(node && node.carriers) ? node.carriers : []).filter((id) => {
    const profile = carrierProfile(id);
    if (!profile || seen.has(profile.id)) {
      return false;
    }
    seen.add(profile.id);
    return true;
  }).map((id) => carrierProfile(id).id);
}

function carrierOptions(node, current) {
  const profile = carrierProfile(current);
  const value = profile ? profile.id : "";
  const allowed = allowedCarriers(node);
  let profiles = carrierProfiles();
  if (allowed.length) {
    const keep = new Set(allowed);
    if (value) {
      keep.add(value);
    }
    profiles = profiles.filter((item) => keep.has(item.id));
  }
  const blank = `<option value="" ${value ? "" : "selected"}>未指定</option>`;
  return blank + profiles.map((item) => `<option value="${esc(item.id)}" ${item.id === value ? "selected" : ""}>${esc(item.name)}</option>`).join("");
}

function kindSizeNote(profile, fields) {
  if (!profile) {
    return "用来描述这一项。尺寸和说明在类型管理里改。";
  }
  const labels = { width: "宽", depth: "深", height: "高", weight: "重量", leg_width: "支腿宽", leg_height: "支腿高" };
  const parts = fields.filter((key) => Number(profile[key]) > 0).map((key) => `${labels[key]} ${profile[key]} ${key === "weight" ? "千克" : "米"}`);
  const size = parts.length ? `${parts.join("，")}。` : "尺寸还没填。";
  return [profile.note, size].filter(Boolean).join(" ");
}
const MAP_ICON_ROLES = ["door", "charge", "rest", "storage"];
const ROLE_MARKS = {
  node: `<svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="3" fill="#6d8298"/></svg>`,
  storage: `<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="2.2" y="2.2" width="11.6" height="11.6" fill="#e7f6ec" stroke="#2f9d5a"/><path d="M3.4 3.4 L12.6 12.6 M12.6 3.4 L3.4 12.6" stroke="#2f9d5a" fill="none"/></svg>`,
  charge: `<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="2.5" y="2.5" width="11" height="11" rx="1.5" fill="#f0b429"/><path d="M9 3.2 L6.2 8.4 H8.1 L6.8 12.8 L10.6 7.2 H8.5 Z" fill="#3a2a00"/></svg>`,
  rest: `<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="2" y="8" width="12" height="3" rx="1" fill="#5aa9ff"/><rect x="3" y="5" width="3" height="4" rx="1" fill="#5aa9ff"/></svg>`,
  door: `<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="3" y="2" width="10" height="12" rx="1" fill="#243140" stroke="#f4f7fb"/><path d="M6.2 13.2 V4.2 Q12 8.2 6.2 13.2" fill="none" stroke="#f4f7fb"/><circle cx="7.4" cy="8.2" r="0.8" fill="#f4f7fb"/></svg>`,
  boundary: `<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="2.5" y="2.5" width="11" height="11" fill="none" stroke="#9aa5b1" stroke-dasharray="2 2"/><circle cx="8" cy="8" r="2" fill="#9aa5b1"/></svg>`,
};

function mapIconBox() {
  return 18;
}

const MAP_NODE_PICK_PX = 22; // 选中/悬停：与线命中上限对齐，靠近路径点时优先选点

function mapNodeRadius(node) {
  if (node && MAP_ICON_ROLES.includes(node.role) && node.role !== "storage") {
    return mapIconBox() / 2;
  }
  const radius = Math.max(1.6, Math.min(4.5, (mapView.scale || 1) * 0.12));
  return !node || node.role === "node" ? radius * 0.55 : radius;
}

function drawRoleIcon(ctx, role) {
  const s = mapIconBox();
  ctx.lineWidth = 1.6;
  ctx.lineJoin = "round";
  ctx.lineCap = "round";
  if (role === "door") {
    ctx.fillStyle = "#243140";
    ctx.strokeStyle = "#f4f7fb";
    ctx.beginPath();
    ctx.roundRect(-s / 2, -s / 2, s, s, 2);
    ctx.fill();
    ctx.stroke();
    ctx.beginPath();
    ctx.moveTo(-s * 0.18, s * 0.36);
    ctx.quadraticCurveTo(s * 0.42, s * 0.02, -s * 0.18, -s * 0.32);
    ctx.stroke();
    ctx.fillStyle = "#f4f7fb";
    ctx.beginPath();
    ctx.arc(-s * 0.05, 0, 1.3, 0, Math.PI * 2);
    ctx.fill();
    return;
  }
  if (role === "charge") {
    ctx.fillStyle = "#f0b429";
    ctx.strokeStyle = "#fff4cc";
    ctx.beginPath();
    ctx.roundRect(-s / 2, -s / 2, s, s, 2);
    ctx.fill();
    ctx.stroke();
    ctx.fillStyle = "#3a2a00";
    ctx.beginPath();
    ctx.moveTo(s * 0.08, -s * 0.32);
    ctx.lineTo(-s * 0.16, 0.02);
    ctx.lineTo(0.02, 0.02);
    ctx.lineTo(-s * 0.08, s * 0.34);
    ctx.lineTo(s * 0.2, -0.04);
    ctx.lineTo(0.02, -0.04);
    ctx.closePath();
    ctx.fill();
    return;
  }
  if (role === "rest") {
    ctx.fillStyle = "#5aa9ff";
    ctx.beginPath();
    ctx.roundRect(-s * 0.42, -s * 0.02, s * 0.84, s * 0.28, 2);
    ctx.roundRect(-s * 0.36, -s * 0.34, s * 0.28, s * 0.36, 2);
    ctx.fill();
  }
}

function slotThetas(slot) {
  const list = Array.isArray(slot.thetas) ? slot.thetas.map(Number).filter((value) => Number.isFinite(value)) : [];
  return list.length ? list : [Number.isFinite(slot.theta) ? slot.theta : 0];
}

function pointThetas(node) {
  const list = Array.isArray(node.thetas) ? node.thetas.map(Number).filter((value) => Number.isFinite(value)) : [];
  if (list.length) {
    return list;
  }
  const slot = slotsAt(node)[0];
  return slot ? slotThetas(slot) : [Number.isFinite(node.theta) ? node.theta : 0];
}

function stationKind(slot) {
  const node = nodeNearSlot(slot);
  if (node && node.role === "storage") {
    return slotKindValue(node.slot_kind || slot.kind);
  }
  return slotKindValue(slot.kind);
}

function adoptStations() {
  if (!mapView) {
    return;
  }
  mapView.nodes.forEach((node) => {
    if (node.role !== "storage") {
      return;
    }
    const slot = slotsAt(node)[0];
    if (!Array.isArray(node.thetas) || !node.thetas.length) {
      node.thetas = slot ? slotThetas(slot).slice() : [node.theta || 0];
    }
    node.slot_kind = slotKindValue(node.slot_kind || (slot && slot.kind));
    node.carriers = allowedCarriers(node);
    node.theta = node.thetas[0] || 0;
  });
}

function slotScreenPoint(slot, ux, uy) {
  return [ux - mapSX(slot.x), uy - mapSY(slot.y)];
}

// 库位实体绘制角（弧度）。length 沿该角，width 垂直；无 geometryTheta 时保持编辑器旧约定（长沿 X）。
function slotGeometryAngle(slot) {
  if (!slot) {
    return 0;
  }
  try {
    const params = JSON.parse(slot.params || "{}");
    if (Number.isFinite(params.geometryTheta)) {
      return Number(params.geometryTheta);
    }
  } catch (err) {
    // ignore bad params
  }
  // 旧布局导入未写入 params：货架名带 -rack- 时用停靠角近似绘制角（本批布局二者相同）。
  if (/-rack-/i.test(String(slot.name || "")) && Number.isFinite(slot.theta)) {
    return Number(slot.theta);
  }
  return 0;
}

function slotLocalPoint(slot, ux, uy) {
  const [lx, ly] = slotScreenPoint(slot, ux, uy);
  const angle = slotGeometryAngle(slot);
  if (!angle) {
    return [lx, ly];
  }
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  return [lx * c - ly * s, lx * s + ly * c];
}

function nodeNearSlot(slot) {
  let storage = null;
  let any = null;
  mapView.nodes.forEach((node) => {
    if (Math.hypot(node.x - slot.x, node.y - slot.y) >= 0.05) {
      return;
    }
    if (!any) {
      any = node;
    }
    if (node.role === "storage") {
      storage = node;
    }
  });
  return storage || any;
}

function nodeHitAtCanvas(px, py) {
  if (!mapView) {
    return null;
  }
  const [ux, uy] = mapUnrotate(px, py);
  const iconLimit = mapIconBox() / 2 + 2;
  let best = null;
  let bestD = Infinity;
  mapView.nodes.forEach((node) => {
    if (node.role !== "door" && node.role !== "charge" && node.role !== "rest") {
      return;
    }
    const dx = mapSX(node.x) - ux;
    const dy = mapSY(node.y) - uy;
    if (Math.abs(dx) > iconLimit || Math.abs(dy) > iconLimit) {
      return;
    }
    const dist = Math.hypot(dx, dy);
    if (dist < bestD) {
      bestD = dist;
      best = node;
    }
  });
  if (best) {
    return { node: best, dist: bestD };
  }
  const scale = mapView.scale || 1;
  const pad = 2;
  (mapView.slots || []).forEach((slot) => {
    const len = (slot.length > 0 ? slot.length : 0.5) * scale;
    const wid = (slot.width > 0 ? slot.width : 0.5) * scale;
    const [lx, ly] = slotLocalPoint(slot, ux, uy);
    if (Math.abs(lx) > len / 2 + pad || Math.abs(ly) > wid / 2 + pad) {
      return;
    }
    const dist = Math.hypot(lx, ly);
    if (dist < bestD) {
      const node = nodeNearSlot(slot);
      if (node) {
        bestD = dist;
        best = node;
      }
    }
  });
  if (best) {
    return { node: best, dist: bestD };
  }
  mapView.nodes.forEach((node) => {
    if (node.role === "door" || node.role === "charge" || node.role === "rest") {
      return;
    }
    if (node.role === "storage" && slotsAt(node).length) {
      return;
    }
    const dx = mapSX(node.x) - ux;
    const dy = mapSY(node.y) - uy;
    if (node.role === "storage") {
      const shape = slotShapeFromType(node);
      const halfL = ((shape.length > 0 ? shape.length : 0.5) * scale) / 2 + pad;
      const halfW = ((shape.width > 0 ? shape.width : 0.5) * scale) / 2 + pad;
      if (Math.abs(dx) > halfL || Math.abs(dy) > halfW) {
        return;
      }
      const dist = Math.hypot(dx, dy);
      if (dist < bestD) {
        bestD = dist;
        best = node;
      }
      return;
    }
    const dist = Math.hypot(dx, dy);
    // 普通路径点绘制很小，但走廊/线命中带很宽；命中半径至少 MAP_NODE_PICK_PX，才能点到点。
    const limit = Math.max(MAP_NODE_PICK_PX, mapNodeRadius(node) + 4);
    if (dist <= limit && dist < bestD) {
      bestD = dist;
      best = node;
    }
  });
  return best ? { node: best, dist: bestD } : null;
}

function nodeAtCanvas(px, py) {
  const hit = nodeHitAtCanvas(px, py);
  return hit ? hit.node : null;
}

const MAP_LINE_SNAP_PX = 20;
const MAP_EDGE_SNAP_PX = 14;
const MAP_EDGE_END_MERGE = 0.08; // 世界坐标：投影点太靠近端点时改用端点节点

function nearestNodeAtCanvas(px, py, limitPx) {
  if (!mapView) {
    return null;
  }
  const limit = Number.isFinite(limitPx) ? limitPx : MAP_LINE_SNAP_PX;
  const [ux, uy] = mapUnrotate(px, py);
  let best = null;
  let bestD = limit;
  mapView.nodes.forEach((node) => {
    const dist = Math.hypot(mapSX(node.x) - ux, mapSY(node.y) - uy);
    if (dist <= bestD) {
      bestD = dist;
      best = node;
    }
  });
  return best ? { node: best, dist: bestD } : null;
}

function lineSnapAtCanvas(px, py) {
  return nearestNodeAtCanvas(px, py, MAP_LINE_SNAP_PX);
}

function lineSnapAtWorld(wx, wy) {
  if (!mapView || !Number.isFinite(wx) || !Number.isFinite(wy)) {
    return null;
  }
  const scale = mapView.scale || 1;
  const limit = MAP_LINE_SNAP_PX / scale;
  let best = null;
  let bestD = limit;
  mapView.nodes.forEach((node) => {
    const dist = Math.hypot(node.x - wx, node.y - wy);
    if (dist <= bestD) {
      bestD = dist;
      best = node;
    }
  });
  return best ? { node: best, dist: bestD * scale } : null;
}

// 点到折线最近点（世界坐标）。纯几何，便于单测。
function nearestPointOnPolyline(wx, wy, pts) {
  if (!pts || pts.length < 2) {
    return null;
  }
  let best = null;
  for (let i = 1; i < pts.length; i += 1) {
    const ax = pts[i - 1][0];
    const ay = pts[i - 1][1];
    const bx = pts[i][0];
    const by = pts[i][1];
    const dx = bx - ax;
    const dy = by - ay;
    const len2 = dx * dx + dy * dy || 1;
    let t = ((wx - ax) * dx + (wy - ay) * dy) / len2;
    t = Math.max(0, Math.min(1, t));
    const x = ax + t * dx;
    const y = ay + t * dy;
    const dist = Math.hypot(wx - x, wy - y);
    if (!best || dist < best.dist) {
      best = { x, y, dist, seg: i - 1, t };
    }
  }
  return best;
}

function edgeSnapAtWorld(wx, wy, limitPx) {
  if (!mapView || !Number.isFinite(wx) || !Number.isFinite(wy)) {
    return null;
  }
  const scale = mapView.scale || 1;
  const pixelLimit = Number.isFinite(limitPx) ? limitPx : MAP_EDGE_SNAP_PX;
  const limit = pixelLimit / scale;
  let best = null;
  mapView.lines.forEach((line) => {
    const pts = mapCenterline(line);
    const hit = nearestPointOnPolyline(wx, wy, pts);
    if (!hit || hit.dist > limit) {
      return;
    }
    if (best && hit.dist >= best.dist) {
      return;
    }
    const start = mapView.byId[line.start_id];
    const end = mapView.byId[line.end_id];
    if (start && Math.hypot(hit.x - start.x, hit.y - start.y) <= MAP_EDGE_END_MERGE) {
      best = { kind: "node", node: start, dist: hit.dist * scale, line };
      return;
    }
    if (end && Math.hypot(hit.x - end.x, hit.y - end.y) <= MAP_EDGE_END_MERGE) {
      best = { kind: "node", node: end, dist: hit.dist * scale, line };
      return;
    }
    best = {
      kind: "edge",
      x: hit.x,
      y: hit.y,
      dist: hit.dist * scale,
      line,
      node: { id: "", x: hit.x, y: hit.y },
    };
  });
  return best;
}

// 连线捕捉：优先已有节点，其次线上投影点。
function lineDrawSnapAtWorld(wx, wy) {
  const node = lineSnapAtWorld(wx, wy);
  if (node) {
    return { kind: "node", node: node.node, dist: node.dist };
  }
  return edgeSnapAtWorld(wx, wy);
}

function lineDrawSnapAtCanvas(px, py) {
  if (!mapView) {
    return null;
  }
  const node = lineSnapAtCanvas(px, py);
  if (node) {
    return { kind: "node", node: node.node, dist: node.dist };
  }
  const [wx, wy] = mapScreenToWorld(px, py);
  return edgeSnapAtWorld(wx, wy);
}

function isLineDrawTool(tool) {
  return tool === "line" || tool === "curve";
}

function clearLineDrawSession() {
  if (!mapEdit) {
    return;
  }
  mapEdit.anchor = null;
  mapEdit.lineSnap = null;
  clearMapSelection();
  const tip = document.querySelector("#mapTip");
  if (tip) {
    tip.style.display = "none";
  }
  finishMapEdit();
}

function copyLineAttrs(src) {
  return {
    left: src.left,
    right: src.right,
    direction: src.direction || "both",
    storage: !!src.storage,
    max_speed: src.max_speed || 0,
  };
}

// 在已有边上插入节点并拆成两段（属性继承；曲线拆成两段直线）。
function splitMapLineAt(line, x, y, keepUndo) {
  if (!line || !mapView) {
    return null;
  }
  const start = mapView.byId[line.start_id];
  const end = mapView.byId[line.end_id];
  if (!start || !end) {
    return null;
  }
  if (Math.hypot(x - start.x, y - start.y) <= MAP_EDGE_END_MERGE) {
    return start.id;
  }
  if (Math.hypot(x - end.x, y - end.y) <= MAP_EDGE_END_MERGE) {
    return end.id;
  }
  if (!keepUndo) {
    pushMapUndo();
  }
  const mid = addMapNode(x, y, true);
  const attrs = copyLineAttrs(line);
  mapView.lines = mapView.lines.filter((item) => item.id !== line.id);
  rebuildMapIndex();
  const a = {
    id: nextLineId(line.start_id, mid),
    start_id: line.start_id,
    end_id: mid,
    curved: false,
    cx1: 0,
    cy1: 0,
    cx2: 0,
    cy2: 0,
    ...attrs,
  };
  const b = {
    id: nextLineId(mid, line.end_id),
    start_id: mid,
    end_id: line.end_id,
    curved: false,
    cx1: 0,
    cy1: 0,
    cx2: 0,
    cy2: 0,
    ...attrs,
  };
  mapView.lines.push(a, b);
  mapEdit.dirty = true;
  clearMapFindings();
  rebuildMapIndex();
  return mid;
}

function lineHitAtCanvas(px, py) {
  if (!mapView) {
    return null;
  }
  const [ux, uy] = mapUnrotate(px, py);
  const scale = mapView.scale || 1;
  let best = null;
  let bestD = Infinity;
  mapView.lines.forEach((line) => {
    const pts = mapCenterline(line);
    if (!pts || pts.length < 2) {
      return;
    }
    const road = ((line.left || 0) + (line.right || 0)) / 2 || 0.9;
    const limit = Math.max(8, Math.min(22, road * scale));
    for (let i = 1; i < pts.length; i += 1) {
      const ax = mapSX(pts[i - 1][0]);
      const ay = mapSY(pts[i - 1][1]);
      const bx = mapSX(pts[i][0]);
      const by = mapSY(pts[i][1]);
      const dx = bx - ax;
      const dy = by - ay;
      const len2 = dx * dx + dy * dy || 1;
      let t = ((ux - ax) * dx + (uy - ay) * dy) / len2;
      t = Math.max(0, Math.min(1, t));
      const dist = Math.hypot(ux - (ax + t * dx), uy - (ay + t * dy));
      if (dist <= limit && dist < bestD) {
        bestD = dist;
        best = line.id;
      }
    }
  });
  return best ? { id: best, dist: bestD } : null;
}

function mapSX(x) {
  return x * mapView.scale + mapView.ox;
}

function mapSY(y) {
  return -y * mapView.scale + mapView.oy;
}

function mapCenterline(line) {
  const start = mapView.byId[line.start_id];
  const end = mapView.byId[line.end_id];
  if (!start || !end) {
    return null;
  }
  if (!line.curved) {
    return [[start.x, start.y], [end.x, end.y]];
  }
  const cx1 = line.cx1 ?? 0;
  const cy1 = line.cy1 ?? 0;
  const cx2 = line.cx2 ?? 0;
  const cy2 = line.cy2 ?? 0;
  const pts = [];
  for (let i = 0; i <= 16; i += 1) {
    const t = i / 16;
    const u = 1 - t;
    pts.push([
      u * u * u * start.x + 3 * u * u * t * cx1 + 3 * u * t * t * cx2 + t * t * t * end.x,
      u * u * u * start.y + 3 * u * u * t * cy1 + 3 * u * t * t * cy2 + t * t * t * end.y,
    ]);
  }
  return pts;
}

function mapDirectionArrow(ctx, line) {
  const direction = line.direction || "both";
  if (direction !== "forward" && direction !== "backward") {
    return;
  }
  const pts = mapCenterline(line);
  const start = mapView.byId[line.start_id];
  const end = mapView.byId[line.end_id];
  if (!pts || pts.length < 2 || !start || !end) {
    return;
  }
  const span = Math.hypot(mapSX(end.x) - mapSX(start.x), mapSY(end.y) - mapSY(start.y));
  const selected = mapSelection.lines.has(line.id);
  if (!selected && span < 36) {
    return;
  }
  ctx.fillStyle = selected ? "#ffcf70" : "rgba(215, 224, 234, 0.9)";
  if (direction === "forward") {
    mapArrowHead(ctx, pts, 0.72);
  } else {
    mapArrowHead(ctx, pts, 0.28, true);
  }
}

function mapArrowHead(ctx, pts, at, reverse) {
  const index = Math.max(1, Math.min(pts.length - 1, Math.round((pts.length - 1) * at)));
  const from = pts[index - 1];
  const to = pts[index];
  let dx = mapSX(to[0]) - mapSX(from[0]);
  let dy = mapSY(to[1]) - mapSY(from[1]);
  if (reverse) {
    dx = -dx;
    dy = -dy;
  }
  const len = Math.hypot(dx, dy) || 1;
  dx /= len;
  dy /= len;
  const x = mapSX(to[0]);
  const y = mapSY(to[1]);
  const size = 8;
  ctx.beginPath();
  ctx.moveTo(x, y);
  ctx.lineTo(x - dx * size - dy * size * 0.45, y - dy * size + dx * size * 0.45);
  ctx.lineTo(x - dx * size + dy * size * 0.45, y - dy * size - dx * size * 0.45);
  ctx.closePath();
  ctx.fill();
}

function mapRibbon(ctx, line) {
  const pts = mapCenterline(line);
  if (!pts) {
    return;
  }
  const sides = ribbonSides(pts, line.left || 0.9, line.right || 0.9);
  ctx.beginPath();
  ctx.moveTo(mapSX(sides.left[0][0]), mapSY(sides.left[0][1]));
  sides.left.forEach((point) => ctx.lineTo(mapSX(point[0]), mapSY(point[1])));
  for (let i = sides.right.length - 1; i >= 0; i -= 1) {
    ctx.lineTo(mapSX(sides.right[i][0]), mapSY(sides.right[i][1]));
  }
  ctx.closePath();
  ctx.fill();
}

function mapFit() {
  const pad = 48;
  const angle = mapView.rotation || 0;
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  const corners = [
    [mapView.minX, mapView.minY],
    [mapView.minX, mapView.maxY],
    [mapView.maxX, mapView.minY],
    [mapView.maxX, mapView.maxY],
  ];
  let minRX = Infinity;
  let maxRX = -Infinity;
  let minRY = Infinity;
  let maxRY = -Infinity;
  corners.forEach(([x, y]) => {
    const rx = x * c + y * s;
    const ry = x * s - y * c;
    minRX = Math.min(minRX, rx);
    maxRX = Math.max(maxRX, rx);
    minRY = Math.min(minRY, ry);
    maxRY = Math.max(maxRY, ry);
  });
  const spanX = Math.max(maxRX - minRX, 1);
  const spanY = Math.max(maxRY - minRY, 1);
  const midRX = (minRX + maxRX) / 2;
  const midRY = (minRY + maxRY) / 2;
  mapView.scale = Math.min((mapView.w - pad * 2) / spanX, (mapView.h - pad * 2) / spanY);
  mapView.ox = mapView.w / 2 - mapView.scale * (midRX * c + midRY * s);
  mapView.oy = mapView.h / 2 - mapView.scale * (-midRX * s + midRY * c);
}

function mapUnrotate(px, py) {
  const angle = -(mapView.rotation || 0);
  const cx = mapView.w / 2;
  const cy = mapView.h / 2;
  const dx = px - cx;
  const dy = py - cy;
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  return [cx + dx * c - dy * s, cy + dx * s + dy * c];
}

function mapResize(canvas) {
  canvas = canvas || document.querySelector("#mapCanvas");
  const dpr = window.devicePixelRatio || 1;
  mapView.w = canvas.clientWidth || 640;
  mapView.h = canvas.clientHeight || 480;
  canvas.width = Math.floor(mapView.w * dpr);
  canvas.height = Math.floor(mapView.h * dpr);
  canvas.getContext("2d").setTransform(dpr, 0, 0, dpr, 0, 0);
}

function mapLayers(prefix) {
  const on = (name, fallback) => {
    const box = document.querySelector(prefix + name);
    return box ? box.checked : fallback;
  };
  return {
    corridor: on("Corridor", false),
    junction: on("Junction", false),
    direction: on("Direction", false),
    grid: on("Grid", false),
    vehicle: on("Vehicle", false),
  };
}

function mapGridStep() {
  const raw = 110 / Math.max(mapView.scale, 1e-6);
  const pow = 10 ** Math.floor(Math.log10(raw));
  const n = raw / pow;
  const nice = n <= 1 ? 1 : n <= 2 ? 2 : n <= 5 ? 5 : 10;
  return nice * pow;
}

function mapVisibleWorld() {
  const corners = [[0, 0], [mapView.w, 0], [mapView.w, mapView.h], [0, mapView.h]];
  let minX = Infinity;
  let minY = Infinity;
  let maxX = -Infinity;
  let maxY = -Infinity;
  corners.forEach(([px, py]) => {
    const point = mapScreenToWorld(px, py);
    if (!point) {
      return;
    }
    minX = Math.min(minX, point[0]);
    maxX = Math.max(maxX, point[0]);
    minY = Math.min(minY, point[1]);
    maxY = Math.max(maxY, point[1]);
  });
  return { minX, maxX, minY, maxY };
}

function mapGridLabel(value, step) {
  if (step >= 1) {
    return String(Math.round(value));
  }
  return value.toFixed(step >= 0.1 ? 1 : 2);
}

function drawMapUpright(ctx, text, worldX, worldY, color, dx, dy) {
  ctx.save();
  ctx.translate(mapSX(worldX), mapSY(worldY));
  ctx.rotate(-(mapView.rotation || 0));
  ctx.fillStyle = color;
  ctx.font = "12px sans-serif";
  ctx.textAlign = "center";
  ctx.textBaseline = "middle";
  ctx.fillText(text, dx || 0, dy || 0);
  ctx.restore();
}

function drawMapGrid(ctx) {
  const view = mapVisibleWorld();
  const step = mapGridStep();
  if (!Number.isFinite(view.minX) || !(step > 0)) {
    return;
  }
  const x0 = Math.ceil(view.minX / step) * step;
  const y0 = Math.ceil(view.minY / step) * step;
  const xCount = Math.floor((view.maxX - x0) / step + 1e-6);
  const yCount = Math.floor((view.maxY - y0) / step + 1e-6);
  if (xCount > 240 || yCount > 240) {
    return;
  }
  ctx.save();
  ctx.strokeStyle = "rgba(215, 224, 234, 0.18)";
  ctx.lineWidth = 1;
  ctx.beginPath();
  for (let i = 0; i <= xCount; i += 1) {
    const x = x0 + i * step;
    ctx.moveTo(mapSX(x), mapSY(view.minY));
    ctx.lineTo(mapSX(x), mapSY(view.maxY));
  }
  for (let i = 0; i <= yCount; i += 1) {
    const y = y0 + i * step;
    ctx.moveTo(mapSX(view.minX), mapSY(y));
    ctx.lineTo(mapSX(view.maxX), mapSY(y));
  }
  ctx.stroke();
  ctx.restore();
}

function drawAxisArrow(ctx, x, y, dx, dy) {
  const tipX = mapSX(x);
  const tipY = mapSY(y);
  const sx = dx * mapView.scale;
  const sy = -dy * mapView.scale;
  const len = Math.hypot(sx, sy) || 1;
  const ux = sx / len;
  const uy = sy / len;
  ctx.beginPath();
  ctx.moveTo(tipX, tipY);
  ctx.lineTo(tipX - ux * 11 - uy * 4.5, tipY - uy * 11 + ux * 4.5);
  ctx.lineTo(tipX - ux * 11 + uy * 4.5, tipY - uy * 11 - ux * 4.5);
  ctx.closePath();
  ctx.fill();
}

function drawMapAxes(ctx) {
  const view = mapVisibleWorld();
  const step = mapGridStep();
  const inset = 22 / Math.max(mapView.scale, 1e-6);
  ctx.save();
  ctx.lineWidth = 1.5;
  const yOnAxis = view.minY <= 0 && view.maxY >= 0;
  const xOnAxis = view.minX <= 0 && view.maxX >= 0;
  if (yOnAxis) {
    ctx.strokeStyle = "#e07a5f";
    ctx.fillStyle = "#e07a5f";
    ctx.beginPath();
    ctx.moveTo(mapSX(view.minX), mapSY(0));
    ctx.lineTo(mapSX(view.maxX), mapSY(0));
    ctx.stroke();
    const tipX = view.maxX - inset;
    drawAxisArrow(ctx, tipX, 0, 1, 0);
    drawMapUpright(ctx, "X", tipX, 0, "#e07a5f", 0, -14);
  }
  if (xOnAxis) {
    ctx.strokeStyle = "#7dcea0";
    ctx.fillStyle = "#7dcea0";
    ctx.beginPath();
    ctx.moveTo(mapSX(0), mapSY(view.minY));
    ctx.lineTo(mapSX(0), mapSY(view.maxY));
    ctx.stroke();
    const tipY = view.maxY - inset;
    drawAxisArrow(ctx, 0, tipY, 0, 1);
    drawMapUpright(ctx, "Y", 0, tipY, "#7dcea0", 14, 0);
  }
  if (xOnAxis && yOnAxis) {
    ctx.fillStyle = "#f4fff8";
    ctx.beginPath();
    ctx.arc(mapSX(0), mapSY(0), 3.5, 0, Math.PI * 2);
    ctx.fill();
  }
  ctx.fillStyle = "rgba(244, 255, 248, 0.9)";
  ctx.font = "11px sans-serif";
  const x0 = Math.ceil(view.minX / step) * step;
  const y0 = Math.ceil(view.minY / step) * step;
  const xCount = Math.floor((view.maxX - x0) / step + 1e-6);
  const yCount = Math.floor((view.maxY - y0) / step + 1e-6);
  const pad = 22 / Math.max(mapView.scale, 1e-6);
  const labelY = yOnAxis ? 0 : view.minY + pad;
  const labelX = xOnAxis ? 0 : view.minX + pad;
  for (let i = 0; i <= xCount; i += 1) {
    const x = x0 + i * step;
    if (Math.abs(x) < step * 0.2) {
      continue;
    }
    drawMapUpright(ctx, mapGridLabel(x, step), x, labelY, "rgba(244, 255, 248, 0.88)", 0, 14);
  }
  for (let i = 0; i <= yCount; i += 1) {
    const y = y0 + i * step;
    if (Math.abs(y) < step * 0.2) {
      continue;
    }
    drawMapUpright(ctx, mapGridLabel(y, step), labelX, y, "rgba(244, 255, 248, 0.88)", -18, 0);
  }
  if (xOnAxis && yOnAxis) {
    drawMapUpright(ctx, "0", 0, 0, "#f4fff8", 14, 14);
  }
  ctx.restore();
}

function drawStorageSlot(ctx, slot, scale, levels, ground) {
  const len = (slot.length > 0 ? slot.length : 1.2) * scale;
  const wid = (slot.width > 0 ? slot.width : 1) * scale;
  const angle = slotGeometryAngle(slot);
  ctx.save();
  ctx.translate(mapSX(slot.x), mapSY(slot.y));
  // 地图 Y 向上、画布 Y 向下，旋转取反后 length 对齐 geometryTheta。
  if (angle) {
    ctx.rotate(-angle);
  }
  ctx.fillStyle = ground ? "rgba(231, 246, 236, 0.72)" : "rgba(231, 246, 236, 0.94)";
  ctx.strokeStyle = "#2f9d5a";
  ctx.lineWidth = Math.max(1, Math.min(1.8, Math.min(len, wid) * 0.06));
  if (ground) {
    ctx.setLineDash([5, 4]);
  }
  ctx.fillRect(-len / 2, -wid / 2, len, wid);
  ctx.strokeRect(-len / 2, -wid / 2, len, wid);
  ctx.setLineDash([]);
  const inset = Math.min(len, wid) * 0.12;
  ctx.beginPath();
  ctx.moveTo(-len / 2 + inset, -wid / 2 + inset);
  ctx.lineTo(len / 2 - inset, wid / 2 - inset);
  ctx.moveTo(len / 2 - inset, -wid / 2 + inset);
  ctx.lineTo(-len / 2 + inset, wid / 2 - inset);
  ctx.stroke();
  if (levels > 1) {
    ctx.fillStyle = "#1d4d32";
    ctx.font = `${Math.max(10, Math.min(13, wid * 0.45))}px sans-serif`;
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.fillText(String(levels), 0, 0);
  }
  ctx.restore();
}

function drawGroundStorage(ctx, node, scale) {
  const shape = slotShapeFromType(node);
  drawStorageSlot(ctx, {
    x: node.x,
    y: node.y,
    length: shape.length,
    width: shape.width,
  }, scale, 0, true);
}

function drawMapAxisWidget(ctx) {
  const angle = mapView.rotation || 0;
  const ox = mapView.w - 64;
  const oy = mapView.h - 118;
  const len = 32;
  const xdx = Math.cos(angle) * len;
  const xdy = Math.sin(angle) * len;
  const ydx = Math.sin(angle) * len;
  const ydy = -Math.cos(angle) * len;
  ctx.save();
  ctx.lineWidth = 1.6;
  ctx.font = "12px sans-serif";
  ctx.textAlign = "center";
  ctx.textBaseline = "middle";
  ctx.strokeStyle = "#e07a5f";
  ctx.fillStyle = "#e07a5f";
  ctx.beginPath();
  ctx.moveTo(ox, oy);
  ctx.lineTo(ox + xdx, oy + xdy);
  ctx.stroke();
  ctx.fillText("X", ox + xdx * 1.28, oy + xdy * 1.28);
  ctx.strokeStyle = "#7dcea0";
  ctx.fillStyle = "#7dcea0";
  ctx.beginPath();
  ctx.moveTo(ox, oy);
  ctx.lineTo(ox + ydx, oy + ydy);
  ctx.stroke();
  ctx.fillText("Y", ox + ydx * 1.28, oy + ydy * 1.28);
  ctx.fillStyle = "#f4fff8";
  ctx.beginPath();
  ctx.arc(ox, oy, 2.5, 0, Math.PI * 2);
  ctx.fill();
  ctx.restore();
}

function drawMap(canvas, options) {
  canvas = canvas || document.querySelector("#mapCanvas");
  const baseOnly = !!(options && options.baseOnly);
  const ctx = canvas.getContext("2d");
  if (!mapView) {
    ctx.setTransform(1, 0, 0, 1, 0, 0);
    ctx.fillStyle = "#0e141b";
    ctx.fillRect(0, 0, canvas.width, canvas.height);
    return;
  }
  const { scale } = mapView;
  const layers = (options && options.layers) || mapLayers("#mapShow");
  ctx.clearRect(0, 0, mapView.w, mapView.h);
  ctx.fillStyle = "#0e141b";
  ctx.fillRect(0, 0, mapView.w, mapView.h);
  ctx.save();
  ctx.translate(mapView.w / 2, mapView.h / 2);
  ctx.rotate(mapView.rotation || 0);
  ctx.translate(-mapView.w / 2, -mapView.h / 2);
  if (layers.grid) {
    drawMapGrid(ctx);
  }
  if (layers.corridor) {
    ctx.fillStyle = "rgba(90, 122, 150, 0.55)";
    mapView.lines.forEach((line) => mapRibbon(ctx, line));
  }
  ctx.lineWidth = Math.max(1, Math.min(2.2, scale * 0.08));
  ctx.strokeStyle = "#8fb4d4";
  ctx.beginPath();
  mapView.lines.forEach((line) => {
    if (line.storage) {
      return;
    }
    const pts = mapCenterline(line);
    if (!pts) {
      return;
    }
    ctx.moveTo(mapSX(pts[0][0]), mapSY(pts[0][1]));
    for (let i = 1; i < pts.length; i += 1) {
      ctx.lineTo(mapSX(pts[i][0]), mapSY(pts[i][1]));
    }
  });
  ctx.stroke();
  ctx.strokeStyle = "#f0b429";
  ctx.lineWidth = Math.max(1.4, Math.min(2.6, scale * 0.1));
  ctx.beginPath();
  mapView.lines.forEach((line) => {
    if (!line.storage) {
      return;
    }
    const pts = mapCenterline(line);
    if (!pts) {
      return;
    }
    ctx.moveTo(mapSX(pts[0][0]), mapSY(pts[0][1]));
    for (let i = 1; i < pts.length; i += 1) {
      ctx.lineTo(mapSX(pts[i][0]), mapSY(pts[i][1]));
    }
  });
  ctx.stroke();
  if (layers.direction) {
    mapView.lines.forEach((line) => mapDirectionArrow(ctx, line));
  }
  slotStacks().forEach((stack) => {
    const owner = nodeNearSlot(stack[0]);
    if (owner && owner.role !== "storage") {
      return;
    }
    drawStorageSlot(ctx, stack[0], scale, stack.length);
  });
  mapView.nodes.forEach((node) => {
    if (node.role === "storage") {
      if (!slotsAt(node).length) {
        drawGroundStorage(ctx, node, scale);
      }
      return;
    }
    const x = mapSX(node.x);
    const y = mapSY(node.y);
    if (node.role === "door" || node.role === "charge" || node.role === "rest") {
      ctx.save();
      ctx.translate(x, y);
      drawRoleIcon(ctx, node.role);
      ctx.restore();
      return;
    }
    const radius = mapNodeRadius(node);
    ctx.fillStyle = MAP_COLORS[node.role] || MAP_COLORS.node;
    ctx.beginPath();
    if (node.role === "boundary") {
      ctx.setLineDash([3, 3]);
      ctx.strokeStyle = MAP_COLORS.boundary;
      ctx.lineWidth = 1.4;
      ctx.strokeRect(x - radius - 1, y - radius - 1, (radius + 1) * 2, (radius + 1) * 2);
      ctx.setLineDash([]);
    }
    ctx.beginPath();
    ctx.arc(x, y, radius, 0, Math.PI * 2);
    ctx.fill();
    if (node.spin && node.role !== "storage") {
      ctx.strokeStyle = "#f0b429";
      ctx.lineWidth = 1.4;
      ctx.beginPath();
      ctx.arc(x, y, radius + 3.5, -Math.PI * 0.2, Math.PI * 1.15);
      ctx.stroke();
    }
  });
  if (layers.junction) {
    const jr = Math.max(3.2, Math.min(7, scale * 0.45));
    ctx.fillStyle = "#ff8a3d";
    ctx.strokeStyle = "#fff4e8";
    ctx.lineWidth = 1;
    mapView.junctions.forEach((node) => {
      const x = mapSX(node.x);
      const y = mapSY(node.y);
      ctx.beginPath();
      ctx.moveTo(x, y - jr);
      ctx.lineTo(x + jr, y);
      ctx.lineTo(x, y + jr);
      ctx.lineTo(x - jr, y);
      ctx.closePath();
      ctx.fill();
      ctx.stroke();
    });
  }
  (mapView.regions || []).forEach((region) => {
    ctx.save();
    ctx.strokeStyle = mapSelection.regions.has(region.id) ? "#ffcf70" : "#7dcea0";
    ctx.fillStyle = mapSelection.regions.has(region.id) ? "rgba(255, 207, 112, 0.16)" : "rgba(125, 206, 160, 0.12)";
    ctx.lineWidth = 1.5;
    ctx.fillRect(mapSX(region.x), mapSY(region.y + region.h), region.w * scale, region.h * scale);
    ctx.strokeRect(mapSX(region.x), mapSY(region.y + region.h), region.w * scale, region.h * scale);
    ctx.fillStyle = "#d7ffe8";
    ctx.font = "12px sans-serif";
    ctx.fillText(region.name || "区域", mapSX(region.x) + 4, mapSY(region.y + region.h) + 14);
    ctx.restore();
  });
  (mapView.texts || []).forEach((label) => {
    ctx.save();
    ctx.fillStyle = mapSelection.texts.has(label.id) ? "#ffcf70" : "#f4f7fb";
    ctx.font = `${Math.max(12, label.size || 14)}px sans-serif`;
    ctx.fillText(label.text || "", mapSX(label.x), mapSY(label.y));
    if (mapSelection.texts.has(label.id)) {
      ctx.strokeStyle = "#ffcf70";
      ctx.strokeRect(mapSX(label.x) - 3, mapSY(label.y) - 14, ctx.measureText(label.text || "").width + 6, 18);
    }
    ctx.restore();
  });
  if (!baseOnly && mapView.isolate && mapView.isolate.size) {
    ctx.strokeStyle = "#ff5d73";
    ctx.lineWidth = 2;
    mapView.nodes.forEach((node) => {
      if (!mapView.isolate.has(node.id)) {
        return;
      }
      ctx.beginPath();
      ctx.arc(mapSX(node.x), mapSY(node.y), 8, 0, Math.PI * 2);
      ctx.stroke();
    });
  }
  if (!baseOnly && mapView.poseIssue && mapView.poseIssue.size) {
    ctx.strokeStyle = "#f0b429";
    ctx.lineWidth = 2;
    mapView.nodes.forEach((node) => {
      if (!mapView.poseIssue.has(node.id)) {
        return;
      }
      ctx.beginPath();
      ctx.arc(mapSX(node.x), mapSY(node.y), 12, 0, Math.PI * 2);
      ctx.stroke();
    });
  }
  if (!baseOnly && mapView.storageIssue && mapView.storageIssue.size) {
    ctx.strokeStyle = "#ff5d73";
    ctx.lineWidth = Math.max(2.4, Math.min(3.6, scale * 0.14));
    ctx.beginPath();
    mapView.lines.forEach((line) => {
      if (!mapView.storageIssue.has(line.id)) {
        return;
      }
      const pts = mapCenterline(line);
      if (!pts) {
        return;
      }
      ctx.moveTo(mapSX(pts[0][0]), mapSY(pts[0][1]));
      for (let i = 1; i < pts.length; i += 1) {
        ctx.lineTo(mapSX(pts[i][0]), mapSY(pts[i][1]));
      }
    });
    ctx.stroke();
  }
  if (!baseOnly && mapView.storageSpin && mapView.storageSpin.size) {
    ctx.strokeStyle = "#ff8a3d";
    ctx.lineWidth = 2;
    mapView.nodes.forEach((node) => {
      if (!mapView.storageSpin.has(node.id)) {
        return;
      }
      ctx.beginPath();
      ctx.arc(mapSX(node.x), mapSY(node.y), 15, 0, Math.PI * 2);
      ctx.stroke();
    });
  }
  if (!baseOnly && mapEdit && (mapSelection.lines.size || mapSelection.nodes.size)) {
    ctx.lineWidth = Math.max(2, Math.min(3.4, scale * 0.12));
    ctx.strokeStyle = "#ffcf70";
    ctx.beginPath();
    mapView.lines.forEach((line) => {
      if (!mapSelection.lines.has(line.id)) {
        return;
      }
      const pts = mapCenterline(line);
      if (!pts) {
        return;
      }
      ctx.moveTo(mapSX(pts[0][0]), mapSY(pts[0][1]));
      for (let i = 1; i < pts.length; i += 1) {
        ctx.lineTo(mapSX(pts[i][0]), mapSY(pts[i][1]));
      }
    });
    ctx.stroke();
    ctx.lineWidth = 2;
    mapView.nodes.forEach((node) => {
      if (!mapSelection.nodes.has(node.id)) {
        return;
      }
      const owned = slotsAt(node);
      if (node.role === "storage") {
        const shape = owned.length ? owned[0] : slotShapeFromType(node);
        const len = ((shape.length > 0 ? shape.length : 0.5) * scale);
        const wid = ((shape.width > 0 ? shape.width : 0.5) * scale);
        const sx = owned.length ? owned[0].x : node.x;
        const sy = owned.length ? owned[0].y : node.y;
        ctx.strokeRect(mapSX(sx) - len / 2 - 2, mapSY(sy) - wid / 2 - 2, len + 4, wid + 4);
      } else if (node.role === "door" || node.role === "charge" || node.role === "rest") {
        const box = mapIconBox() + 4;
        ctx.strokeRect(mapSX(node.x) - box / 2, mapSY(node.y) - box / 2, box, box);
      }
      ctx.beginPath();
      ctx.arc(mapSX(node.x), mapSY(node.y), mapNodeRadius(node) + 4, 0, Math.PI * 2);
      ctx.stroke();
      const reach = 16;
      const headings = node.role === "storage" ? pointThetas(node) : [node.theta || 0];
      headings.forEach((theta) => {
        ctx.beginPath();
        ctx.moveTo(mapSX(node.x), mapSY(node.y));
        ctx.lineTo(mapSX(node.x) + Math.cos(theta) * reach, mapSY(node.y) - Math.sin(theta) * reach);
        ctx.stroke();
      });
    });
    drawCurveHandles(ctx);
  }
  if (!baseOnly && mapView.rubber) {
    const rubber = mapView.rubber;
    const x = Math.min(rubber.x0, rubber.x1);
    const y = Math.min(rubber.y0, rubber.y1);
    const w = Math.abs(rubber.x1 - rubber.x0);
    const h = Math.abs(rubber.y1 - rubber.y0);
    ctx.save();
    ctx.setLineDash([5, 4]);
    ctx.strokeStyle = rubber.kind === "region" ? "#7dcea0" : "#ffcf70";
    ctx.strokeRect(mapSX(x), mapSY(y + h), w * scale, h * scale);
    ctx.restore();
  }
  if (!baseOnly && mapView.measure && mapView.measure.a) {
    const a = mapView.measure.a;
    const b = mapView.measure.b || mapView.cursor;
    if (b) {
      ctx.save();
      ctx.strokeStyle = "#f4f7fb";
      ctx.setLineDash([4, 3]);
      ctx.beginPath();
      ctx.moveTo(mapSX(a.x), mapSY(a.y));
      ctx.lineTo(mapSX(b.x), mapSY(b.y));
      ctx.stroke();
      ctx.setLineDash([]);
      ctx.fillStyle = "#f4f7fb";
      ctx.font = "13px sans-serif";
      ctx.fillText(`${Math.hypot(b.x - a.x, b.y - a.y).toFixed(2)} m`, mapSX((a.x + b.x) / 2) + 6, mapSY((a.y + b.y) / 2) - 6);
      ctx.restore();
    }
  }
  if (!baseOnly && mapEdit && isLineDrawTool(mapTool()) && mapView.cursor) {
    const snap = mapEdit.lineSnap || lineDrawSnapAtWorld(mapView.cursor.x, mapView.cursor.y);
    if (snap) {
      const sx = snap.kind === "edge" ? snap.x : snap.node.x;
      const sy = snap.kind === "edge" ? snap.y : snap.node.y;
      ctx.save();
      ctx.strokeStyle = snap.kind === "edge" ? "#7dd3a8" : "#ffcf70";
      ctx.lineWidth = 2;
      ctx.beginPath();
      ctx.arc(mapSX(sx), mapSY(sy), snap.kind === "edge" ? MAP_EDGE_SNAP_PX : MAP_LINE_SNAP_PX, 0, Math.PI * 2);
      ctx.stroke();
      ctx.beginPath();
      ctx.arc(mapSX(sx), mapSY(sy), 5, 0, Math.PI * 2);
      ctx.fillStyle = snap.kind === "edge" ? "rgba(125, 211, 168, 0.85)" : "rgba(255, 207, 112, 0.55)";
      ctx.fill();
      if (snap.kind === "node" && snap.node && snap.node.id) {
        ctx.beginPath();
        ctx.arc(mapSX(sx), mapSY(sy), mapNodeRadius(snap.node) + 3, 0, Math.PI * 2);
        ctx.fillStyle = "rgba(255, 207, 112, 0.28)";
        ctx.fill();
      }
      ctx.restore();
    }
    if (mapEdit.anchor && mapView.byId[mapEdit.anchor]) {
      const start = mapView.byId[mapEdit.anchor];
      const end = snap
        ? (snap.kind === "edge" ? { x: snap.x, y: snap.y } : snap.node)
        : mapView.cursor;
      ctx.save();
      ctx.strokeStyle = snap ? (snap.kind === "edge" ? "#7dd3a8" : "#ffcf70") : "#9aa5b1";
      ctx.setLineDash([4, 3]);
      ctx.beginPath();
      ctx.moveTo(mapSX(start.x), mapSY(start.y));
      ctx.lineTo(mapSX(end.x), mapSY(end.y));
      ctx.stroke();
      ctx.restore();
    }
  }
  if (layers.grid) {
    drawMapAxes(ctx);
  }
  if (!baseOnly) {
    const path = (mapEdit && mapEdit.shortestPath) || (mapBrowse && mapBrowse.shortestPath);
    if (path && path.points && path.points.length > 1) {
      drawShortestPathOverlay(ctx, path, scale);
    }
    const mark = (mapEdit && mapEdit.searchMark) || (mapBrowse && mapBrowse.searchMark);
    if (mark && (!mapEdit || !mapEdit.searchMark || selectionBag(mark.kind).has(mark.id) || mark.kind === "vehicle")) {
      drawSearchMarkOverlay(ctx, mark);
    }
  }
  if (options && options.overlay) {
    options.overlay(ctx);
  }
  ctx.restore();
  if (layers.grid) {
    drawMapAxisWidget(ctx);
  }
}

function buildMapView(geom) {
  const nodes = geom.nodes || [];
  const lines = geom.lines || [];
  const seed = nodes[0] || { x: 0, y: 0 };
  let minX = nodes.length ? seed.x : -10;
  let maxX = nodes.length ? seed.x : 10;
  let minY = nodes.length ? seed.y : -10;
  let maxY = nodes.length ? seed.y : 10;
  const byId = {};
  const degree = {};
  nodes.forEach((node) => {
    byId[node.id] = node;
    minX = Math.min(minX, node.x);
    maxX = Math.max(maxX, node.x);
    minY = Math.min(minY, node.y);
    maxY = Math.max(maxY, node.y);
  });
  lines.forEach((line) => {
    degree[line.start_id] = (degree[line.start_id] || 0) + 1;
    degree[line.end_id] = (degree[line.end_id] || 0) + 1;
  });
  return {
    nodes,
    lines,
    slots: geom.slots || [],
    texts: geom.labels || [],
    regions: geom.regions || [],
    byId,
    junctions: nodes.filter((node) => (degree[node.id] || 0) >= 3),
    isolate: new Set(),
    poseIssue: new Set(),
    storageIssue: new Set(),
    storageSpin: new Set(),
    minX,
    maxX,
    minY,
    maxY,
    scale: 1,
    ox: 0,
    oy: 0,
    rotation: 0,
    w: 0,
    h: 0,
    drag: null,
    cursor: null,
    measure: null,
    rubber: null,
    user: false,
  };
}

function showMap(geom) {
  const nodes = geom.nodes || [];
  clearMapSelection();
  document.querySelector("#mapTip").style.display = "none";
  if (!nodes.length && !mapEdit) {
    mapView = null;
    drawMap();
    refreshMapEdit();
    return;
  }
  mapView = buildMapView(geom);
  adoptStations();
  mapResize();
  mapFit();
  if (mapEdit) {
    mapEdit.shortestPath = null;
    setMapPathNote("", false);
    fillMapSlotDatalist();
  }
  if (mapBrowse) {
    mapBrowse.shortestPath = null;
    mapBrowse.searchMark = null;
    setBrowseNote("#mapBrowsePathNote", "", false);
    setBrowseNote("#mapBrowseSearchNote", "", false);
    fillSlotDatalist("#mapBrowseSlotNames");
  }
  drawMap();
  refreshMapEdit();
}

function mapHit(px, py) {
  const node = nodeAtCanvas(px, py);
  if (!node) {
    return null;
  }
  return { kind: "node", id: node.id, role: node.role, x: node.x, y: node.y };
}

function mapTool() {
  return (mapEdit && mapEdit.tool) || "select";
}

function refreshMapBrowse() {
  const bar = document.querySelector(".map-browse");
  if (!bar) {
    return;
  }
  bar.hidden = !(mapPreview && mapPreview.open && !mapEdit && mapView && mapBrowse);
}

function refreshMapEdit() {
  const bar = document.querySelector(".map-edit");
  const props = document.querySelector(".map-props");
  const status = document.querySelector("#mapEditStatus");
  bar.hidden = !mapEdit;
  status.hidden = !mapEdit;
  refreshMapBrowse();
  const review = document.querySelector("#layoutReview");
  if (review) {
    review.hidden = !(mapEdit && mapEdit.review);
  }
  if (!mapEdit) {
    props.hidden = true;
    return;
  }
  if (mapEdit.review) {
    bar.hidden = true;
    props.hidden = true;
    status.hidden = false;
    document.querySelector("#mapEditStatus").textContent = mapView
      ? `复核地图 · ${mapView.nodes.length} 点 ${mapView.lines.length} 线`
      : "复核地图";
    document.querySelector("#mapCanvas").classList.remove("draw");
    renderLayoutReviewNote();
    return;
  }
  const curves = mapView ? mapView.lines.filter((line) => line.curved).length : 0;
  const distance = mapView && mapView.measure && mapView.measure.a && mapView.measure.b
    ? ` · 测距 ${Math.hypot(mapView.measure.b.x - mapView.measure.a.x, mapView.measure.b.y - mapView.measure.a.y).toFixed(2)} m`
    : "";
  if (mapEdit.dirty && mapEdit.autoNote === "已自动保存") {
    mapEdit.autoNote = "";
  }
  const saved = mapEdit.autoNote ? ` · ${mapEdit.autoNote}` : "";
  let drawHint = "";
  if (isLineDrawTool(mapTool())) {
    drawHint = mapEdit.anchor
      ? " · 连线中：靠近线自动捕捉，空白处落点；右键退出"
      : " · 直线/曲线：先选起点，再连线（可捕捉线上）";
  }
  document.querySelector("#mapEditStatus").textContent = mapView
    ? `编辑地图 · ${mapView.nodes.length} 点 ${mapView.lines.length} 线 ${curves} 曲线 ${(mapView.regions || []).length} 区域 ${(mapView.texts || []).length} 文字 · 已选 ${selectionCount()}${distance}${drawHint}${saved}`
    : "编辑地图";
  document.querySelector("#mapDelete").disabled = selectionCount() === 0;
  document.querySelector("#mapUndo").disabled = !mapEdit.undo.length;
  document.querySelector("#mapRedo").disabled = !mapEdit.redo.length;
  document.querySelector("#mapStraighten").disabled = mapSelection.nodes.size < 3;
  document.querySelector("#mapInterpolate").disabled = !(mapSelection.nodes.size === 2 || (mapSelection.lines.size === 1 && mapSelection.nodes.size === 0));
  document.querySelectorAll(".map-edit button[data-tool]").forEach((button) => {
    button.classList.toggle("on", button.dataset.tool === mapEdit.tool);
  });
  const canvas = document.querySelector("#mapCanvas");
  canvas.classList.toggle("draw", mapTool() !== "select");
  renderMapProps();
}

function rebuildMapIndex() {
  const byId = {};
  mapView.nodes.forEach((node, index) => {
    byId[node.id] = node;
    if (index === 0) {
      mapView.minX = node.x;
      mapView.maxX = node.x;
      mapView.minY = node.y;
      mapView.maxY = node.y;
      return;
    }
    mapView.minX = Math.min(mapView.minX, node.x);
    mapView.maxX = Math.max(mapView.maxX, node.x);
    mapView.minY = Math.min(mapView.minY, node.y);
    mapView.maxY = Math.max(mapView.maxY, node.y);
  });
  const degree = {};
  mapView.lines.forEach((line) => {
    degree[line.start_id] = (degree[line.start_id] || 0) + 1;
    degree[line.end_id] = (degree[line.end_id] || 0) + 1;
  });
  mapView.byId = byId;
  mapView.junctions = mapView.nodes.filter((node) => (degree[node.id] || 0) >= 3);
  (mapView.texts || []).forEach((label) => {
    mapView.minX = Math.min(mapView.minX, label.x);
    mapView.maxX = Math.max(mapView.maxX, label.x);
    mapView.minY = Math.min(mapView.minY, label.y);
    mapView.maxY = Math.max(mapView.maxY, label.y);
  });
  (mapView.regions || []).forEach((region) => {
    mapView.minX = Math.min(mapView.minX, region.x);
    mapView.maxX = Math.max(mapView.maxX, region.x + region.w);
    mapView.minY = Math.min(mapView.minY, region.y);
    mapView.maxY = Math.max(mapView.maxY, region.y + region.h);
  });
}

function pickMapHit(px, py) {
  if (mapEdit && isLineDrawTool(mapTool())) {
    const snap = lineDrawSnapAtCanvas(px, py);
    if (snap && snap.kind === "node" && snap.node && snap.node.id) {
      return { kind: "node", id: snap.node.id };
    }
    return null;
  }
  const [ux, uy] = mapUnrotate(px, py);
  const nodeHit = nodeHitAtCanvas(px, py);
  // 落在节点/库位命中范围内时一律优先选节点，避免走廊色带把「点节点」抢成选线。
  if (nodeHit) {
    return { kind: "node", id: nodeHit.node.id };
  }
  const nearNode = nearestNodeAtCanvas(px, py, MAP_NODE_PICK_PX);
  const lineHit = lineHitAtCanvas(px, py);
  // 点、线同时可命中时：只要光标更靠近点（或在点拾取半径内），选点不选线。
  if (nearNode && nearNode.node) {
    if (!lineHit || nearNode.dist <= (lineHit.dist || Infinity) + 1 || nearNode.dist <= MAP_NODE_PICK_PX) {
      return { kind: "node", id: nearNode.node.id };
    }
  }
  if (lineHit) {
    return { kind: "line", id: lineHit.id };
  }
  const [wx, wy] = mapScreenToWorld(px, py);
  let bestText = null;
  let bestTextD = 14;
  (mapView.texts || []).forEach((label) => {
    const dist = Math.hypot(mapSX(label.x) - ux, mapSY(label.y) - uy);
    if (dist < bestTextD) {
      bestTextD = dist;
      bestText = label.id;
    }
  });
  if (bestText) {
    return { kind: "text", id: bestText };
  }
  const region = (mapView.regions || []).find((item) => wx >= item.x && wx <= item.x + item.w && wy >= item.y && wy <= item.y + item.h);
  return region ? { kind: "region", id: region.id } : null;
}

function selectionBag(kind) {
  if (kind === "line") {
    return mapSelection.lines;
  }
  if (kind === "text") {
    return mapSelection.texts;
  }
  if (kind === "region") {
    return mapSelection.regions;
  }
  return mapSelection.nodes;
}

function clearMapSelection() {
  mapSelection.nodes.clear();
  mapSelection.lines.clear();
  mapSelection.texts.clear();
  mapSelection.regions.clear();
}

function selectionCount() {
  return mapSelection.nodes.size + mapSelection.lines.size + mapSelection.texts.size + mapSelection.regions.size;
}

function applyMapClick(hit, shift) {
  if (!hit) {
    if (!shift) {
      clearMapSelection();
    }
  } else if (shift) {
    const bag = selectionBag(hit.kind);
    if (bag.has(hit.id)) {
      bag.delete(hit.id);
    } else {
      bag.add(hit.id);
    }
  } else {
    clearMapSelection();
    selectionBag(hit.kind).add(hit.id);
  }
  refreshMapEdit();
  drawMap();
}

function deleteMapSelection() {
  closeMapMenus();
  if (!mapView || !mapEdit || !selectionCount()) {
    return;
  }
  pushMapUndo();
  const removed = mapView.nodes.filter((node) => mapSelection.nodes.has(node.id));
  mapView.lines = mapView.lines.filter((line) => !mapSelection.lines.has(line.id)
    && !mapSelection.nodes.has(line.start_id) && !mapSelection.nodes.has(line.end_id));
  mapView.nodes = mapView.nodes.filter((node) => !mapSelection.nodes.has(node.id));
  mapView.texts = (mapView.texts || []).filter((label) => !mapSelection.texts.has(label.id));
  mapView.regions = (mapView.regions || []).filter((region) => !mapSelection.regions.has(region.id));
  mapView.slots = (mapView.slots || []).filter((slot) => !removed.some((node) => Math.hypot(node.x - slot.x, node.y - slot.y) < 0.05));
  clearMapSelection();
  mapEdit.dirty = true;
  clearMapFindings();
  finishMapEdit();
}

function viewScreenToWorld(view, px, py) {
  if (!view || !(view.scale > 0)) {
    return null;
  }
  const angle = -(view.rotation || 0);
  const cx = view.w / 2;
  const cy = view.h / 2;
  const dx = px - cx;
  const dy = py - cy;
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  const ux = cx + dx * c - dy * s;
  const uy = cy + dx * s + dy * c;
  return [(ux - view.ox) / view.scale, -(uy - view.oy) / view.scale];
}

function mapScreenToWorld(px, py) {
  return viewScreenToWorld(mapView, px, py);
}

function formatCoord(value) {
  return Number(value).toFixed(2);
}

function showCoord(el, x, y, extra) {
  if (!el || !Number.isFinite(x) || !Number.isFinite(y)) {
    return;
  }
  el.hidden = false;
  const more = extra ? `<div class="coord-hit">${extra}</div>` : "";
  el.innerHTML = `<span class="axis-x">X</span> ${formatCoord(x)} m　<span class="axis-y">Y</span> ${formatCoord(y)} m${more}`;
}

function hideCoord(el) {
  if (el) {
    el.hidden = true;
  }
}

function describeMapHit(hit) {
  if (!hit || !mapView) {
    return "";
  }
  const id = hit.id != null ? String(hit.id) : "";
  if (hit.kind === "node") {
    const node = mapView.byId && mapView.byId[hit.id];
    const slots = node ? slotsAt(node) : [];
    if (slots.length) {
      const names = slots.map((slot) => slot.name || `层${slot.level || 1}`).join(" / ");
      return `<b>ID</b> ${esc(id)}　库位 ${esc(names)}`;
    }
    const role = node && node.role ? (MAP_LABELS[node.role] || node.role) : "点";
    return `<b>ID</b> ${esc(id)}　${esc(role)}`;
  }
  if (hit.kind === "line") {
    const line = (mapView.lines || []).find((item) => item.id === hit.id);
    const ends = line ? `${line.start_id}→${line.end_id}` : "";
    const name = line && line.name ? String(line.name) : "";
    const bits = [`<b>ID</b> ${esc(id)}`, "线"];
    if (name) {
      bits.push(esc(name));
    }
    if (ends) {
      bits.push(esc(ends));
    }
    return bits.join("　");
  }
  if (hit.kind === "text") {
    const label = (mapView.texts || []).find((item) => item.id === hit.id);
    const text = label && label.text ? String(label.text) : "";
    return text ? `<b>ID</b> ${esc(id)}　文字 ${esc(text)}` : `<b>ID</b> ${esc(id)}　文字`;
  }
  if (hit.kind === "region") {
    return `<b>ID</b> ${esc(id)}　区域`;
  }
  if (hit.kind === "vehicle") {
    return `<b>ID</b> ${esc(id)}　车辆`;
  }
  return id ? `<b>ID</b> ${esc(id)}` : "";
}

function pickMonitorHit(px, py) {
  if (!monitorView) {
    return null;
  }
  const saved = mapView;
  mapView = monitorView;
  try {
    const here = monitorVehicles.filter((item) => item.map_id === monitorView.mapId);
    let bestVehicle = null;
    let bestD = 28;
    here.forEach((vehicle) => {
      const dist = Math.hypot(mapSX(vehicle.x) - px, mapSY(vehicle.y) - py);
      const reach = Math.max((vehicle.width || 0.8), (vehicle.front || 1) * 0.6, (vehicle.back || 1) * 0.35) * mapView.scale + 14;
      if (dist <= reach && dist < bestD) {
        bestD = dist;
        bestVehicle = vehicle.name;
      }
    });
    if (bestVehicle) {
      return { kind: "vehicle", id: bestVehicle };
    }
    const hit = pickMapHit(px, py);
    if (hit) {
      return hit;
    }
    // 监控页放大命中：缩小时点/线难点中，用最近邻兜底并始终带回 Id。
    return pickMonitorNearest(px, py);
  } finally {
    mapView = saved;
  }
}

function pickMonitorNearest(px, py) {
  if (!mapView) {
    return null;
  }
  const [ux, uy] = mapUnrotate(px, py);
  const nodeLimit = 22;
  let bestNode = null;
  let bestNodeD = nodeLimit;
  (mapView.nodes || []).forEach((node) => {
    const dist = Math.hypot(mapSX(node.x) - ux, mapSY(node.y) - uy);
    if (dist < bestNodeD) {
      bestNodeD = dist;
      bestNode = node;
    }
  });
  (mapView.slots || []).forEach((slot) => {
    const dist = Math.hypot(mapSX(slot.x) - ux, mapSY(slot.y) - uy);
    if (dist < bestNodeD) {
      const node = nodeNearSlot(slot);
      if (node) {
        bestNodeD = dist;
        bestNode = node;
      }
    }
  });
  let bestLine = null;
  let bestLineD = 20;
  (mapView.lines || []).forEach((line) => {
    const pts = mapCenterline(line);
    if (!pts || pts.length < 2) {
      return;
    }
    for (let i = 1; i < pts.length; i += 1) {
      const ax = mapSX(pts[i - 1][0]);
      const ay = mapSY(pts[i - 1][1]);
      const bx = mapSX(pts[i][0]);
      const by = mapSY(pts[i][1]);
      const dx = bx - ax;
      const dy = by - ay;
      const len2 = dx * dx + dy * dy || 1;
      let t = ((ux - ax) * dx + (uy - ay) * dy) / len2;
      t = Math.max(0, Math.min(1, t));
      const dist = Math.hypot(ux - (ax + t * dx), uy - (ay + t * dy));
      if (dist < bestLineD) {
        bestLineD = dist;
        bestLine = line.id;
      }
    }
  });
  if (bestLine && (!bestNode || bestLineD + 2 < bestNodeD)) {
    return { kind: "line", id: bestLine };
  }
  if (bestNode) {
    return { kind: "node", id: bestNode.id };
  }
  if (bestLine) {
    return { kind: "line", id: bestLine };
  }
  return null;
}

function mapResolution() {
  const value = Number(document.querySelector("#mapResolution").value);
  return Number.isFinite(value) && value > 0 ? value : 0;
}

function snapPoint(x, y) {
  const step = mapResolution();
  if (!step) {
    return [x, y];
  }
  return [Math.round(x / step) * step, Math.round(y / step) * step];
}

function pushMapUndo() {
  mapEdit.undo.push(JSON.stringify({
    nodes: mapView.nodes,
    lines: mapView.lines,
    slots: mapView.slots,
    texts: mapView.texts || [],
    regions: mapView.regions || [],
  }));
  if (mapEdit.undo.length > 50) {
    mapEdit.undo.shift();
  }
  mapEdit.redo = [];
}

function restoreMapState(raw) {
  const state = JSON.parse(raw);
  mapView.nodes = state.nodes;
  mapView.lines = state.lines;
  mapView.slots = state.slots;
  mapView.texts = state.texts || [];
  mapView.regions = state.regions || [];
  clearMapFindings();
  mapEdit.anchor = null;
  mapEdit.lineSnap = null;
  mapEdit.dirty = true;
  clearMapSelection();
  finishMapEdit();
}

function undoMap() {
  closeMapMenus();
  if (!mapEdit || !mapEdit.undo.length) {
    return;
  }
  mapEdit.redo.push(JSON.stringify({
    nodes: mapView.nodes,
    lines: mapView.lines,
    slots: mapView.slots,
    texts: mapView.texts || [],
    regions: mapView.regions || [],
  }));
  restoreMapState(mapEdit.undo.pop());
  if (mapEdit && mapEdit.review) {
    runLayoutReviewChecks();
  }
}

function redoMap() {
  closeMapMenus();
  if (!mapEdit || !mapEdit.redo.length) {
    return;
  }
  mapEdit.undo.push(JSON.stringify({
    nodes: mapView.nodes,
    lines: mapView.lines,
    slots: mapView.slots,
    texts: mapView.texts || [],
    regions: mapView.regions || [],
  }));
  restoreMapState(mapEdit.redo.pop());
  if (mapEdit && mapEdit.review) {
    runLayoutReviewChecks();
  }
}

function finishMapEdit() {
  rebuildMapIndex();
  refreshMapEdit();
  drawMap();
}

function nextNodeId() {
  const used = new Set(mapView.nodes.map((node) => node.id));
  let n = mapView.nodes.reduce((max, node) => {
    const value = Number(node.id);
    return Number.isFinite(value) ? Math.max(max, value) : max;
  }, 100000);
  do {
    n += 1;
  } while (used.has(String(n)));
  return String(n);
}

function nextGeomId(prefix) {
  const used = new Set([
    ...(mapView.texts || []).map((item) => item.id),
    ...(mapView.regions || []).map((item) => item.id),
  ]);
  let n = 1;
  while (used.has(`${prefix}${n}`)) {
    n += 1;
  }
  return `${prefix}${n}`;
}

function nextLineId(start, end) {
  const used = new Set(mapView.lines.map((line) => line.id));
  let id = `${start}_${end}`;
  let n = 2;
  while (used.has(id)) {
    id = `${start}_${end}_${n}`;
    n += 1;
  }
  return id;
}

function moveMapNode(node, x, y) {
  const dx = x - node.x;
  const dy = y - node.y;
  (mapView.slots || []).forEach((slot) => {
    if (Math.hypot(slot.x - node.x, slot.y - node.y) < 0.05) {
      slot.x += dx;
      slot.y += dy;
    }
  });
  node.x = x;
  node.y = y;
}

function startSelectionDrag(pointer) {
  closeMapMenus();
  if (pointer.hit && !selectionBag(pointer.hit.kind).has(pointer.hit.id)) {
    clearMapSelection();
    selectionBag(pointer.hit.kind).add(pointer.hit.id);
  }
  pushMapUndo();
  const nodes = new Map();
  const takeNode = (node) => {
    if (!node || nodes.has(node.id)) {
      return;
    }
    nodes.set(node.id, { x: node.x, y: node.y });
  };
  selectedNodes().forEach(takeNode);
  const lines = [];
  const seenLines = new Set();
  const takeLine = (line) => {
    if (!line || seenLines.has(line.id)) {
      return;
    }
    seenLines.add(line.id);
    takeNode(mapView.byId[line.start_id]);
    takeNode(mapView.byId[line.end_id]);
    lines.push({
      line,
      cx1: line.cx1 || 0,
      cy1: line.cy1 || 0,
      cx2: line.cx2 || 0,
      cy2: line.cy2 || 0,
    });
  };
  selectedLines().forEach(takeLine);
  mapView.lines.forEach((line) => {
    if (nodes.has(line.start_id) && nodes.has(line.end_id)) {
      takeLine(line);
    }
  });
  mapView.moveDrag = {
    x: pointer.wx,
    y: pointer.wy,
    nodes,
    lines,
    texts: selectedTexts().map((label) => ({ label, x: label.x, y: label.y })),
    regions: selectedRegions().map((region) => ({ region, x: region.x, y: region.y })),
  };
}

function applySelectionDrag(x, y) {
  const drag = mapView.moveDrag;
  if (!drag) {
    return;
  }
  const dx = x - drag.x;
  const dy = y - drag.y;
  drag.nodes.forEach((origin, id) => {
    const node = mapView.byId[id];
    if (node) {
      moveMapNode(node, origin.x + dx, origin.y + dy);
    }
  });
  drag.lines.forEach((item) => {
    item.line.cx1 = item.cx1 + dx;
    item.line.cy1 = item.cy1 + dy;
    item.line.cx2 = item.cx2 + dx;
    item.line.cy2 = item.cy2 + dy;
  });
  drag.texts.forEach((item) => {
    item.label.x = item.x + dx;
    item.label.y = item.y + dy;
  });
  drag.regions.forEach((item) => {
    item.region.x = item.x + dx;
    item.region.y = item.y + dy;
  });
  mapEdit.dirty = true;
  drawMap();
}

function addMapNode(x, y, keepUndo) {
  if (!keepUndo) {
    pushMapUndo();
  }
  const id = nextNodeId();
  mapView.nodes.push({ id, x, y, theta: 0, role: "node" });
  mapEdit.dirty = true;
  clearMapFindings();
  rebuildMapIndex();
  clearMapSelection();
  mapSelection.nodes.add(id);
  return id;
}

function addMapLine(start, end, curved, keepUndo) {
  if (!start || !end || start === end) {
    return null;
  }
  if (mapView.lines.some((line) => line.start_id === start && line.end_id === end && !!line.curved === !!curved)) {
    return null;
  }
  if (!keepUndo) {
    pushMapUndo();
  }
  const a = mapView.byId[start];
  const b = mapView.byId[end];
  const line = {
    id: nextLineId(start, end),
    start_id: start,
    end_id: end,
    left: 0.9,
    right: 0.9,
    curved: !!curved,
    direction: "both",
    storage: false,
    max_speed: 0,
    cx1: 0,
    cy1: 0,
    cx2: 0,
    cy2: 0,
  };
  if (curved && a && b) {
    const dx = b.x - a.x;
    const dy = b.y - a.y;
    const len = Math.hypot(dx, dy) || 1;
    const bend = Math.max(len * 0.25, mapResolution() || 1);
    const ox = -dy / len * bend;
    const oy = dx / len * bend;
    line.cx1 = a.x + dx / 3 + ox;
    line.cy1 = a.y + dy / 3 + oy;
    line.cx2 = a.x + dx * 2 / 3 + ox;
    line.cy2 = a.y + dy * 2 / 3 + oy;
  }
  mapView.lines.push(line);
  mapEdit.dirty = true;
  clearMapFindings();
  clearMapSelection();
  mapSelection.lines.add(line.id);
  return line.id;
}

function addMapText(x, y) {
  pushMapUndo();
  const id = nextGeomId("t");
  const text = document.querySelector("#mapLabelText").value.trim() || "文字";
  mapView.texts.push({ id, x, y, text, size: 14 });
  mapEdit.dirty = true;
  clearMapSelection();
  mapSelection.texts.add(id);
  finishMapEdit();
}

function showMapDrawTip(message, pointer) {
  const tip = document.querySelector("#mapTip");
  if (!tip) {
    return;
  }
  const x = pointer && Number.isFinite(pointer.clientX) ? pointer.clientX : 0;
  const y = pointer && Number.isFinite(pointer.clientY) ? pointer.clientY : 0;
  tip.style.display = "block";
  tip.style.left = `${x + 14}px`;
  tip.style.top = `${y + 14}px`;
  tip.textContent = message;
}

function resolveLineDrawTarget(pointer) {
  if (!pointer) {
    return null;
  }
  let snap = null;
  if (Number.isFinite(pointer.px) && Number.isFinite(pointer.py)) {
    snap = lineDrawSnapAtCanvas(pointer.px, pointer.py);
  }
  if (!snap && Number.isFinite(pointer.wx) && Number.isFinite(pointer.wy)) {
    snap = lineDrawSnapAtWorld(pointer.wx, pointer.wy);
  }
  if (snap && snap.kind === "node" && snap.node && snap.node.id) {
    return { kind: "node", id: snap.node.id, x: snap.node.x, y: snap.node.y };
  }
  if (snap && snap.kind === "edge") {
    return { kind: "edge", x: snap.x, y: snap.y, line: snap.line };
  }
  if (pointer.hit && pointer.hit.kind === "node") {
    const node = mapView.byId[pointer.hit.id];
    if (node) {
      return { kind: "node", id: node.id, x: node.x, y: node.y };
    }
  }
  const [x, y] = snapPoint(pointer.wx, pointer.wy);
  return { kind: "free", x, y };
}

function ensureLineDrawNode(target, keepUndo) {
  if (!target) {
    return null;
  }
  if (target.kind === "node") {
    return target.id;
  }
  if (target.kind === "edge" && target.line) {
    return splitMapLineAt(target.line, target.x, target.y, keepUndo);
  }
  return addMapNode(target.x, target.y, keepUndo);
}

function handleDrawClick(pointer) {
  const tool = mapTool();
  const [x, y] = snapPoint(pointer.wx, pointer.wy);
  const pickNode = pointer.hit && pointer.hit.kind === "node" ? pointer.hit.id : null;
  if (tool === "point") {
    if (pickNode) {
      applyMapClick(pointer.hit, pointer.shift);
      return;
    }
    addMapNode(x, y);
    finishMapEdit();
    return;
  }
  if (tool === "text") {
    addMapText(x, y);
    return;
  }
  if (tool === "measure") {
    if (!mapView.measure || mapView.measure.b) {
      mapView.measure = { a: { x: pointer.wx, y: pointer.wy }, b: null };
    } else {
      mapView.measure.b = { x: pointer.wx, y: pointer.wy };
    }
    refreshMapEdit();
    drawMap();
    return;
  }
  if (!isLineDrawTool(tool)) {
    return;
  }
  const target = resolveLineDrawTarget(pointer);
  if (!target) {
    return;
  }
  if (!mapEdit.anchor) {
    if (target.kind !== "node") {
      pushMapUndo();
    }
    const startId = ensureLineDrawNode(target, true);
    if (!startId) {
      return;
    }
    mapEdit.anchor = startId;
    mapEdit.lineSnap = null;
    clearMapSelection();
    mapSelection.nodes.add(startId);
    finishMapEdit();
    return;
  }
  const start = mapEdit.anchor;
  pushMapUndo();
  const endId = ensureLineDrawNode(target, true);
  if (!endId || endId === start) {
    mapEdit.lineSnap = null;
    finishMapEdit();
    return;
  }
  addMapLine(start, endId, tool === "curve", true);
  // 连续连线：新点作为下一起点；右键可退出
  mapEdit.anchor = endId;
  mapEdit.lineSnap = null;
  clearMapSelection();
  mapSelection.nodes.add(endId);
  finishMapEdit();
}

function finishRubber(shift) {
  const rubber = mapView.rubber;
  if (!rubber) {
    return;
  }
  const x = Math.min(rubber.x0, rubber.x1);
  const y = Math.min(rubber.y0, rubber.y1);
  const w = Math.abs(rubber.x1 - rubber.x0);
  const h = Math.abs(rubber.y1 - rubber.y0);
  if (rubber.kind === "region") {
    if (w < 0.05 || h < 0.05) {
      return;
    }
    pushMapUndo();
    const id = nextGeomId("r");
    mapView.regions.push({ id, name: "区域", x, y, w, h });
    mapEdit.dirty = true;
    clearMapSelection();
    mapSelection.regions.add(id);
    return;
  }
  if (!shift) {
    clearMapSelection();
  }
  const inside = (px, py) => px >= x && px <= x + w && py >= y && py <= y + h;
  mapView.nodes.forEach((node) => {
    if (inside(node.x, node.y)) {
      mapSelection.nodes.add(node.id);
    }
  });
  mapView.lines.forEach((line) => {
    if (lineHitsRect(line, x, y, w, h)) {
      mapSelection.lines.add(line.id);
    }
  });
  (mapView.texts || []).forEach((label) => {
    if (inside(label.x, label.y)) {
      mapSelection.texts.add(label.id);
    }
  });
  (mapView.regions || []).forEach((region) => {
    const overlap = region.x < x + w && region.x + region.w > x && region.y < y + h && region.y + region.h > y;
    if (overlap) {
      mapSelection.regions.add(region.id);
    }
  });
}

function orient2d(ax, ay, bx, by, cx, cy) {
  return (bx - ax) * (cy - ay) - (by - ay) * (cx - ax);
}

function segmentsIntersect(ax, ay, bx, by, cx, cy, dx, dy) {
  const ab = orient2d(ax, ay, bx, by, cx, cy);
  const ad = orient2d(ax, ay, bx, by, dx, dy);
  const cd = orient2d(cx, cy, dx, dy, ax, ay);
  const cb = orient2d(cx, cy, dx, dy, bx, by);
  return ((ab > 0 && ad < 0) || (ab < 0 && ad > 0)) && ((cd > 0 && cb < 0) || (cd < 0 && cb > 0));
}

function segmentHitsRect(x1, y1, x2, y2, x, y, w, h) {
  const inside = (px, py) => px >= x && px <= x + w && py >= y && py <= y + h;
  if (inside(x1, y1) || inside(x2, y2)) {
    return true;
  }
  const corners = [[x, y], [x + w, y], [x + w, y + h], [x, y + h]];
  for (let i = 0; i < 4; i += 1) {
    const a = corners[i];
    const b = corners[(i + 1) % 4];
    if (segmentsIntersect(x1, y1, x2, y2, a[0], a[1], b[0], b[1])) {
      return true;
    }
  }
  return false;
}

function lineHitsRect(line, x, y, w, h) {
  const pts = mapCenterline(line);
  if (!pts || pts.length < 2) {
    return false;
  }
  for (let i = 1; i < pts.length; i += 1) {
    if (segmentHitsRect(pts[i - 1][0], pts[i - 1][1], pts[i][0], pts[i][1], x, y, w, h)) {
      return true;
    }
  }
  return false;
}

function defaultCurveControls(line) {
  const a = mapView.byId[line.start_id];
  const b = mapView.byId[line.end_id];
  if (!a || !b) {
    return;
  }
  const dx = b.x - a.x;
  const dy = b.y - a.y;
  const len = Math.hypot(dx, dy) || 1;
  const bend = Math.max(len * 0.25, mapResolution() || 1);
  const ox = -dy / len * bend;
  const oy = dx / len * bend;
  line.cx1 = a.x + dx / 3 + ox;
  line.cy1 = a.y + dy / 3 + oy;
  line.cx2 = a.x + dx * 2 / 3 + ox;
  line.cy2 = a.y + dy * 2 / 3 + oy;
}

function straightenSelection() {
  const nodes = selectedNodes();
  if (nodes.length < 3) {
    return;
  }
  let first = nodes[0];
  let last = nodes[1];
  let best = -1;
  for (let i = 0; i < nodes.length; i += 1) {
    for (let j = i + 1; j < nodes.length; j += 1) {
      const dist = Math.hypot(nodes[j].x - nodes[i].x, nodes[j].y - nodes[i].y);
      if (dist > best) {
        best = dist;
        first = nodes[i];
        last = nodes[j];
      }
    }
  }
  const dx = last.x - first.x;
  const dy = last.y - first.y;
  const len2 = dx * dx + dy * dy;
  if (len2 < 1e-9) {
    return;
  }
  pushMapUndo();
  nodes.forEach((node) => {
    const t = ((node.x - first.x) * dx + (node.y - first.y) * dy) / len2;
    moveMapNode(node, first.x + t * dx, first.y + t * dy);
  });
  mapEdit.dirty = true;
  clearMapFindings();
  finishMapEdit();
}

function interpolateSelection() {
  let start = null;
  let end = null;
  let removeId = null;
  if (mapSelection.nodes.size === 2) {
    const ids = [...mapSelection.nodes];
    start = mapView.byId[ids[0]];
    end = mapView.byId[ids[1]];
    const line = mapView.lines.find((item) => (item.start_id === start.id && item.end_id === end.id) || (item.start_id === end.id && item.end_id === start.id));
    removeId = line ? line.id : null;
  } else if (mapSelection.lines.size === 1) {
    const line = mapView.lines.find((item) => mapSelection.lines.has(item.id));
    start = mapView.byId[line.start_id];
    end = mapView.byId[line.end_id];
    removeId = line.id;
  }
  if (!start || !end) {
    return;
  }
  const dist = Math.hypot(end.x - start.x, end.y - start.y);
  const step = mapResolution() || 1;
  const splits = Math.floor(dist / step);
  if (splits < 2) {
    showNotice("分辨率太大，两点之间放不下一个点");
    return;
  }
  pushMapUndo();
  if (removeId) {
    mapView.lines = mapView.lines.filter((line) => line.id !== removeId);
  }
  rebuildMapIndex();
  let prev = start.id;
  for (let i = 1; i < splits; i += 1) {
    const t = i / splits;
    const id = addMapNode(start.x + (end.x - start.x) * t, start.y + (end.y - start.y) * t, true);
    addMapLine(prev, id, false, true);
    prev = id;
  }
  addMapLine(prev, end.id, false, true);
  mapEdit.dirty = true;
  finishMapEdit();
}

function directedComponents(nodes, lines) {
  const ids = nodes.map((node) => node.id);
  const at = new Map(ids.map((id, index) => [id, index]));
  const out = ids.map(() => []);
  const back = ids.map(() => []);
  lines.forEach((line) => {
    const direction = line.direction || "both";
    const hops = [];
    if (direction !== "backward") {
      hops.push([line.start_id, line.end_id]);
    }
    if (direction !== "forward") {
      hops.push([line.end_id, line.start_id]);
    }
    hops.forEach(([from, to]) => {
      if (!at.has(from) || !at.has(to) || from === to) {
        return;
      }
      out[at.get(from)].push(at.get(to));
      back[at.get(to)].push(at.get(from));
    });
  });
  const seen = new Array(ids.length).fill(false);
  const order = [];
  for (let start = 0; start < ids.length; start += 1) {
    if (seen[start]) {
      continue;
    }
    const stack = [start];
    const frame = [0];
    seen[start] = true;
    while (stack.length) {
      const i = stack[stack.length - 1];
      const k = frame[frame.length - 1];
      if (k < out[i].length) {
        frame[frame.length - 1] = k + 1;
        const next = out[i][k];
        if (!seen[next]) {
          seen[next] = true;
          stack.push(next);
          frame.push(0);
        }
      } else {
        stack.pop();
        frame.pop();
        order.push(i);
      }
    }
  }
  const comp = new Array(ids.length).fill(-1);
  let count = 0;
  for (let n = order.length - 1; n >= 0; n -= 1) {
    const start = order[n];
    if (comp[start] >= 0) {
      continue;
    }
    const walk = [start];
    comp[start] = count;
    while (walk.length) {
      const i = walk.pop();
      back[i].forEach((next) => {
        if (comp[next] < 0) {
          comp[next] = count;
          walk.push(next);
        }
      });
    }
    count += 1;
  }
  const groups = Array.from({ length: count }, () => []);
  comp.forEach((id, index) => groups[id].push(ids[index]));
  groups.sort((a, b) => b.length - a.length);
  return groups;
}

const POSE_TOL = 0.25;

function wrapAngle(angle) {
  let value = angle % (Math.PI * 2);
  if (value > Math.PI) {
    value -= Math.PI * 2;
  }
  if (value < -Math.PI) {
    value += Math.PI * 2;
  }
  return value;
}

function angleDelta(from, to) {
  return wrapAngle(to - from);
}

function roundAngle(angle) {
  return Math.round(wrapAngle(angle) * 1000) / 1000;
}

function emptyFixPlan() {
  return { links: [], directions: [], headings: [], storageOn: [], storageOff: [], spinOn: [], spinOff: [], branchDirections: [], storageLinks: [] };
}

function fixPlanCount(plan) {
  const item = plan || emptyFixPlan();
  return item.links.length + item.directions.length + item.headings.length
    + item.storageOn.length + item.storageOff.length + item.spinOn.length + item.spinOff.length
    + item.branchDirections.length + (item.storageLinks || []).length;
}

function clearMapFindings() {
  if (!mapView) {
    return;
  }
  mapView.isolate = new Set();
  mapView.poseIssue = new Set();
  mapView.storageIssue = new Set();
  mapView.storageSpin = new Set();
  if (mapEdit && mapEdit.applyingFix) {
    return;
  }
  if (mapEdit) {
    mapEdit.connectText = "";
    mapEdit.poseText = "";
    mapEdit.storageText = "";
    mapEdit.storageOpen = 0;
    mapEdit.fixPlan = emptyFixPlan();
  }
  renderCheckNote();
}

function renderCheckNote() {
  const note = document.querySelector("#mapCheckNote");
  const button = document.querySelector("#mapCheckFix");
  if (!note || !button) {
    return;
  }
  const parts = [mapEdit && mapEdit.connectText, mapEdit && mapEdit.poseText, mapEdit && mapEdit.storageText].filter(Boolean);
  const plan = (mapEdit && mapEdit.fixPlan) || emptyFixPlan();
  const count = fixPlanCount(plan);
  const open = mapEdit && mapEdit.storageOpen;
  if (count) {
    parts.push(`一键解决会改 ${count} 处。`);
  }
  if (!parts.length) {
    note.hidden = true;
    note.textContent = "";
    note.classList.remove("ok", "bad");
    button.disabled = true;
    return;
  }
  note.hidden = false;
  note.textContent = parts.join("\n");
  note.classList.toggle("ok", count === 0 && !open);
  note.classList.toggle("bad", count > 0 || open > 0);
  button.disabled = count === 0;
}

// 两条路不在同一直线上，航向差到 0.5 rad 时，经过这个点必须能原地自旋。对向直行不算。
function roadNeedsSpin(node) {
  if (!node || !node.role || node.role === "storage") {
    return false;
  }
  const heads = [];
  linesAt(node.id).forEach((line) => {
    const depart = departureHeading(line, node.id);
    if (depart === null || depart === undefined) {
      return;
    }
    heads.push(depart);
  });
  const limit = 0.5;
  for (let i = 0; i < heads.length; i += 1) {
    for (let j = i + 1; j < heads.length; j += 1) {
      const delta = Math.abs(angleDelta(heads[i], heads[j]));
      if (delta >= limit && delta <= Math.PI - limit) {
        return true;
      }
    }
  }
  return false;
}

function departureHeading(line, id) {
  const node = mapView.byId[id];
  const other = mapView.byId[line.start_id === id ? line.end_id : line.start_id];
  if (!node || !other) {
    return null;
  }
  let dx = other.x - node.x;
  let dy = other.y - node.y;
  if (line.curved && id === line.start_id) {
    dx = (line.cx1 || 0) - node.x;
    dy = (line.cy1 || 0) - node.y;
  } else if (line.curved) {
    dx = (line.cx2 || 0) - node.x;
    dy = (line.cy2 || 0) - node.y;
  }
  if (dx * dx + dy * dy < 1e-12) {
    return null;
  }
  return Math.atan2(dy, dx);
}

function lineAllows(line, id, leaving) {
  const direction = line.direction || "both";
  const fromStart = id === line.start_id;
  if (leaving) {
    return fromStart ? direction !== "backward" : direction !== "forward";
  }
  return fromStart ? direction !== "forward" : direction !== "backward";
}

function linesAt(id) {
  return mapView.lines.filter((line) => line.start_id === id || line.end_id === id);
}

function otherEnd(line, id) {
  return line.start_id === id ? line.end_id : line.start_id;
}

function slotChannelHeadings(node) {
  const direct = [];
  const inward = [];
  linesAt(node.id).forEach((line) => {
    const other = mapView.byId[otherEnd(line, node.id)];
    const depart = departureHeading(line, node.id);
    if (!other || depart == null) {
      return;
    }
    if (other.role === "storage") {
      inward.push({ id: other.id, heading: depart });
      return;
    }
    direct.push(depart);
  });
  if (direct.length) {
    return direct;
  }
  const heads = [];
  const first = new Map(inward.map((step) => [step.id, step.heading]));
  const queue = inward.map((step) => step.id);
  const seen = new Set([node.id]);
  while (queue.length) {
    const id = queue.shift();
    if (seen.has(id)) {
      continue;
    }
    seen.add(id);
    const heading = first.get(id);
    linesAt(id).forEach((line) => {
      const nextId = otherEnd(line, id);
      if (seen.has(nextId) || first.has(nextId)) {
        return;
      }
      const next = mapView.byId[nextId];
      if (!next) {
        return;
      }
      if (next.role !== "storage") {
        heads.push(heading);
        first.set(nextId, heading);
        return;
      }
      first.set(nextId, heading);
      queue.push(nextId);
    });
  }
  return heads;
}

function passHeadings(node) {
  if (node.role === "storage") {
    return slotChannelHeadings(node);
  }
  const heads = [];
  linesAt(node.id).forEach((line) => {
    const depart = departureHeading(line, node.id);
    if (depart == null) {
      return;
    }
    const motions = [];
    if (lineAllows(line, node.id, true)) {
      motions.push(depart);
    }
    if (lineAllows(line, node.id, false)) {
      motions.push(wrapAngle(depart + Math.PI));
    }
    motions.forEach((travel) => {
      heads.push(line.storage ? wrapAngle(travel + Math.PI) : travel);
    });
  });
  return heads;
}

function uniqueHeadings(heads) {
  return clusterHeadings(heads).map((group) => roundAngle(group.angle));
}

function storedHeadings(node) {
  if (node.role === "storage") {
    return pointThetas(node).map((value) => Number(value) || 0);
  }
  return [Number(node.theta) || 0];
}

function headingFits(theta, heads) {
  return heads.some((head) => Math.abs(angleDelta(theta, head)) <= POSE_TOL);
}

function clusterHeadings(heads) {
  const groups = [];
  heads.forEach((head) => {
    const found = groups.find((group) => Math.abs(angleDelta(group.angle, head)) <= POSE_TOL);
    if (found) {
      found.count += 1;
      return;
    }
    groups.push({ angle: wrapAngle(head), count: 1 });
  });
  return groups;
}

function choosePassHeading(node, groups) {
  const current = storedHeadings(node)[0] || 0;
  let picks = groups.slice();
  const most = Math.max(...picks.map((group) => group.count));
  picks = picks.filter((group) => group.count === most);
  if (picks.length > 1) {
    const nearest = Math.min(...picks.map((group) => Math.abs(angleDelta(current, group.angle))));
    picks = picks.filter((group) => Math.abs(Math.abs(angleDelta(current, group.angle)) - nearest) < 1e-6);
  }
  if (picks.length > 1) {
    const agreed = [];
    mapView.lines.forEach((line) => {
      if (line.start_id !== node.id && line.end_id !== node.id) {
        return;
      }
      const other = mapView.byId[line.start_id === node.id ? line.end_id : line.start_id];
      if (!other) {
        return;
      }
      storedHeadings(other).forEach((theta) => {
        picks.forEach((group) => {
          if (headingFits(theta, [group.angle]) && !agreed.includes(group)) {
            agreed.push(group);
          }
        });
      });
    });
    if (agreed.length) {
      picks = agreed;
    }
  }
  picks.sort((a, b) => Math.abs(a.angle) - Math.abs(b.angle) || b.angle - a.angle);
  return picks[0].angle;
}

function connectivityFixes(groups) {
  const links = [];
  const directions = [];
  let stuck = 0;
  if (groups.length <= 1) {
    return { links, directions, stuck };
  }
  const main = new Set(groups[0]);
  groups.slice(1).forEach((ids) => {
    const island = new Set(ids);
    const bridges = mapView.lines.filter((line) => {
      const startIn = island.has(line.start_id);
      const endIn = island.has(line.end_id);
      const startMain = main.has(line.start_id);
      const endMain = main.has(line.end_id);
      return (startIn && endMain) || (endIn && startMain);
    });
    const oneWay = bridges.filter((line) => (line.direction || "both") !== "both");
    if (oneWay.length) {
      oneWay.forEach((line) => {
        if (!directions.includes(line.id)) {
          directions.push(line.id);
        }
      });
    } else if (!bridges.length) {
      let best = null;
      let bestD = Infinity;
      island.forEach((id) => {
        const node = mapView.byId[id];
        main.forEach((mainId) => {
          const other = mapView.byId[mainId];
          if (!node || !other) {
            return;
          }
          const dist = (node.x - other.x) ** 2 + (node.y - other.y) ** 2;
          if (dist < bestD) {
            bestD = dist;
            best = [id, mainId];
          }
        });
      });
      if (best) {
        links.push({ a: best[0], b: best[1] });
      } else {
        stuck += ids.length;
      }
    } else {
      stuck += ids.length;
    }
    ids.forEach((id) => main.add(id));
  });
  return { links, directions, stuck };
}

function branchAdjacency() {
  const byNode = new Map();
  mapView.lines.forEach((line) => {
    if (line.start_id === line.end_id) {
      return;
    }
    if (!byNode.has(line.start_id)) {
      byNode.set(line.start_id, []);
    }
    if (!byNode.has(line.end_id)) {
      byNode.set(line.end_id, []);
    }
    byNode.get(line.start_id).push(line);
    byNode.get(line.end_id).push(line);
  });
  return byNode;
}

function walkStorageBranch(adj, startId, firstLine) {
  const lines = [firstLine];
  const inner = [];
  let prev = startId;
  let cur = otherEnd(firstLine, startId);
  const seen = new Set([startId]);
  for (let guard = 0; guard < 32; guard += 1) {
    if (!cur || seen.has(cur)) {
      return null;
    }
    seen.add(cur);
    const node = mapView.byId[cur];
    const outs = (adj.get(cur) || []).filter((line) => otherEnd(line, cur) !== prev);
    if (!node) {
      return null;
    }
    if (node.role !== "storage" && (adj.get(cur) || []).length !== 2) {
      return { entrance: cur, lines, inner };
    }
    if (outs.length !== 1) {
      return null;
    }
    inner.push(cur);
    lines.push(outs[0]);
    prev = cur;
    cur = otherEnd(outs[0], cur);
  }
  return null;
}

function neighborIds(adj, id) {
  const seen = new Set();
  const out = [];
  (adj.get(id) || []).forEach((line) => {
    const other = otherEnd(line, id);
    if (!other || other === id || seen.has(other)) {
      return;
    }
    seen.add(other);
    out.push(other);
  });
  return out;
}

// 从库位往外长。倒车进去之后，一个点只要还只剩一个出口，就还在「只能到库位」的这一侧。
// 已经标了自旋、并且正好两个邻居的点是通道上的库口，不再往里吞。
function growSlotPocket(adj) {
  const inPocket = new Set();
  mapView.nodes.forEach((node) => {
    if (node.role === "storage") {
      inPocket.add(node.id);
    }
  });
  for (let guard = 0; guard < mapView.nodes.length + 1; guard += 1) {
    let added = false;
    mapView.nodes.forEach((node) => {
      if (inPocket.has(node.id) || node.role === "storage" || node.role === "charge" || node.role === "rest") {
        return;
      }
      const neigh = neighborIds(adj, node.id);
      let inside = 0;
      let outside = 0;
      neigh.forEach((other) => {
        if (inPocket.has(other)) {
          inside += 1;
        } else {
          outside += 1;
        }
      });
      if (inside < 1 || outside > 1) {
        return;
      }
      if (node.spin && neigh.length === 2 && outside === 1) {
        return;
      }
      inPocket.add(node.id);
      added = true;
    });
    if (!added) {
      break;
    }
  }
  return inPocket;
}

function pocketComponents(adj, pocket) {
  const seen = new Set();
  const comps = [];
  pocket.forEach((id) => {
    if (seen.has(id)) {
      return;
    }
    const comp = new Set();
    const queue = [id];
    seen.add(id);
    while (queue.length) {
      const cur = queue.shift();
      comp.add(cur);
      neighborIds(adj, cur).forEach((other) => {
        if (!pocket.has(other) || seen.has(other)) {
          return;
        }
        seen.add(other);
        queue.push(other);
      });
    }
    comps.push(comp);
  });
  return comps;
}

function singlePocketExit(adj, comp) {
  let exit = "";
  const ids = Array.from(comp);
  for (let i = 0; i < ids.length; i += 1) {
    const neigh = neighborIds(adj, ids[i]);
    for (let j = 0; j < neigh.length; j += 1) {
      const other = neigh[j];
      if (comp.has(other)) {
        continue;
      }
      if (!exit) {
        exit = other;
        continue;
      }
      if (exit !== other) {
        return null;
      }
    }
  }
  return exit;
}

function pocketEntryCurves(adj, comp, exit) {
  if (!exit) {
    return [];
  }
  const curves = [];
  const seen = new Set();
  let extra = 0;
  (adj.get(exit) || []).forEach((line) => {
    const otherId = otherEnd(line, exit);
    if (comp.has(otherId)) {
      return;
    }
    const other = mapView.byId[otherId];
    if (!other || other.role === "storage" || !line.curved) {
      extra += 1;
      return;
    }
    if (seen.has(line.id)) {
      return;
    }
    seen.add(line.id);
    curves.push(line);
  });
  if (extra > 0 || curves.length !== 2) {
    return [];
  }
  return curves;
}

function mouthEntryLines(adj, entrance, branch) {
  const onBranch = new Set(branch.map((line) => line.id));
  const curves = [];
  let extra = 0;
  (adj.get(entrance) || []).forEach((line) => {
    if (onBranch.has(line.id)) {
      return;
    }
    const other = mapView.byId[otherEnd(line, entrance)];
    if (!other || other.role === "storage" || !line.curved) {
      extra += 1;
      return;
    }
    curves.push(line);
  });
  if (extra > 0 || curves.length !== 2) {
    return [];
  }
  return curves;
}

function applySlotPocket(adj, comp, found, claimed) {
  const exit = singlePocketExit(adj, comp);
  if (exit === null) {
    return false;
  }
  const lines = [];
  const seenLine = new Set();
  const add = (line) => {
    if (!line || !line.id || seenLine.has(line.id)) {
      return;
    }
    seenLine.add(line.id);
    lines.push(line);
  };
  comp.forEach((id) => {
    (adj.get(id) || []).forEach((line) => {
      const other = otherEnd(line, id);
      if (comp.has(other) || (exit && other === exit)) {
        add(line);
      }
    });
  });
  const curves = pocketEntryCurves(adj, comp, exit);
  curves.forEach(add);
  if (!lines.length) {
    return false;
  }
  lines.forEach((line) => {
    if (!found.lineIds.has(line.id)) {
      found.lineIds.add(line.id);
      found.lines.push(line);
    }
    found.covered.add(line.start_id);
    found.covered.add(line.end_id);
  });
  found.longest = Math.max(found.longest, lines.length);
  comp.forEach((id) => {
    const node = mapView.byId[id];
    if (node && node.role === "storage") {
      claimed.add(id);
    }
  });
  const curveMouth = curves.length === 2;
  if (curveMouth) {
    curves.forEach((line) => {
      const other = mapView.byId[otherEnd(line, exit)];
      if (other && other.role && other.role !== "storage") {
        found.entrances.add(other.id);
      }
    });
    const exitNode = mapView.byId[exit];
    if (exitNode && exitNode.role && exitNode.role !== "storage") {
      found.interiors.add(exit);
    }
  } else if (exit) {
    const exitNode = mapView.byId[exit];
    if (exitNode && exitNode.role && exitNode.role !== "storage") {
      found.entrances.add(exit);
    }
  } else {
    comp.forEach((id) => {
      const node = mapView.byId[id];
      if (!node || !node.role || node.role === "storage") {
        return;
      }
      if (neighborIds(adj, id).length <= 1) {
        found.entrances.add(id);
      }
    });
  }
  comp.forEach((id) => {
    const node = mapView.byId[id];
    if (!node || !node.role || node.role === "storage" || found.entrances.has(id)) {
      return;
    }
    found.interiors.add(id);
  });
  return true;
}

function collectStorageBranches() {
  const adj = branchAdjacency();
  const found = {
    lines: [],
    lineIds: new Set(),
    entrances: new Set(),
    interiors: new Set(),
    covered: new Set(),
    longest: 0,
  };
  const claimed = new Set();
  const pocket = growSlotPocket(adj);
  pocketComponents(adj, pocket).forEach((comp) => {
    applySlotPocket(adj, comp, found, claimed);
  });
  mapView.nodes.forEach((node) => {
    if (node.role !== "storage" || claimed.has(node.id)) {
      return;
    }
    (adj.get(node.id) || []).forEach((line) => {
      const walk = walkStorageBranch(adj, node.id, line);
      const end = walk && mapView.byId[walk.entrance];
      if (!walk || !end || end.role === "storage") {
        return;
      }
      found.longest = Math.max(found.longest, walk.lines.length);
      found.entrances.add(walk.entrance);
      walk.inner.forEach((id) => found.interiors.add(id));
      walk.lines.forEach((item) => {
        if (!found.lineIds.has(item.id)) {
          found.lineIds.add(item.id);
          found.lines.push(item);
        }
        found.covered.add(item.start_id);
        found.covered.add(item.end_id);
      });
      mouthEntryLines(adj, walk.entrance, walk.lines).forEach((item) => {
        if (!found.lineIds.has(item.id)) {
          found.lineIds.add(item.id);
          found.lines.push(item);
        }
        found.covered.add(item.start_id);
        found.covered.add(item.end_id);
      });
    });
  });
  found.entrances.forEach((id) => found.interiors.delete(id));
  const uncoveredIds = [];
  mapView.nodes.forEach((node) => {
    if (node.role === "storage" && !found.covered.has(node.id)) {
      uncoveredIds.push(node.id);
    }
  });
  return {
    lines: found.lines,
    lineIds: found.lineIds,
    entrances: found.entrances,
    interiors: found.interiors,
    longest: found.longest,
    uncovered: uncoveredIds.length,
    uncoveredIds,
  };
}

function storageAccessLinks(uncoveredIds) {
  const links = [];
  if (!mapView || !uncoveredIds || !uncoveredIds.length) {
    return links;
  }
  const onRoad = new Set();
  const linked = new Set();
  mapView.lines.forEach((line) => {
    if (line.start_id === line.end_id) {
      return;
    }
    onRoad.add(line.start_id);
    onRoad.add(line.end_id);
    linked.add(`${line.start_id}\0${line.end_id}`);
    linked.add(`${line.end_id}\0${line.start_id}`);
  });
  const maxM = 1;
  uncoveredIds.forEach((id) => {
    const node = mapView.byId[id];
    if (!node) {
      return;
    }
    let best = null;
    let bestD = maxM;
    let bestRank = 2;
    mapView.nodes.forEach((other) => {
      if (other.id === id || !onRoad.has(other.id) || linked.has(`${id}\0${other.id}`)) {
        return;
      }
      const dist = Math.hypot(node.x - other.x, node.y - other.y);
      if (dist > maxM) {
        return;
      }
      const rank = other.role === "storage" ? 1 : 0;
      if (best && (dist > bestD + 1e-9 || (Math.abs(dist - bestD) <= 1e-9 && rank >= bestRank))) {
        return;
      }
      best = other.id;
      bestD = dist;
      bestRank = rank;
    });
    if (!best) {
      return;
    }
    links.push({ a: id, b: best });
    linked.add(`${id}\0${best}`);
    linked.add(`${best}\0${id}`);
    onRoad.add(id);
  });
  return links;
}

function checkStorage() {
  if (!mapView || !mapEdit) {
    return;
  }
  const found = collectStorageBranches();
  const storageOn = [];
  const storageOff = [];
  const spinOn = [];
  const spinOff = [];
  const branchDirections = [];
  const issueLines = new Set();
  const spinNodes = new Set();
  let curved = 0;
  found.lines.forEach((line) => {
    if (line.curved) {
      curved += 1;
    }
    if (!line.storage) {
      storageOn.push(line.id);
      issueLines.add(line.id);
    }
    if ((line.direction || "both") !== "both") {
      branchDirections.push(line.id);
    }
  });
  mapView.lines.forEach((line) => {
    if (line.storage && !found.lineIds.has(line.id)) {
      storageOff.push(line.id);
      issueLines.add(line.id);
    }
  });
  found.entrances.forEach((id) => {
    const node = mapView.byId[id];
    if (node && node.role !== "storage" && !node.spin) {
      spinOn.push(id);
      spinNodes.add(id);
    }
  });
  found.interiors.forEach((id) => {
    const node = mapView.byId[id];
    if (node && node.role !== "storage" && node.spin) {
      spinOff.push(id);
      spinNodes.add(id);
    }
  });
  mapView.nodes.forEach((node) => {
    if (!node || !node.role || node.role === "storage" || node.spin || found.interiors.has(node.id) || found.entrances.has(node.id)) {
      return;
    }
    if (roadNeedsSpin(node)) {
      spinOn.push(node.id);
      spinNodes.add(node.id);
    }
  });
  mapView.storageIssue = issueLines;
  mapView.storageSpin = spinNodes;
  mapEdit.fixPlan = mapEdit.fixPlan || emptyFixPlan();
  mapEdit.fixPlan.storageOn = storageOn;
  mapEdit.fixPlan.storageOff = storageOff;
  mapEdit.fixPlan.spinOn = spinOn;
  mapEdit.fixPlan.spinOff = spinOff;
  mapEdit.fixPlan.branchDirections = branchDirections;
  const storageLinks = storageAccessLinks(found.uncoveredIds || []);
  mapEdit.fixPlan.storageLinks = storageLinks;
  mapEdit.storageOpen = found.uncovered;
  const longNote = `最长支路 ${found.longest} 条线。`;
  const curveNote = curved ? `其中 ${curved} 条是曲线，不改形状。` : "";
  let openNote = "";
  if (found.uncovered) {
    openNote = storageLinks.length
      ? `${found.uncovered} 个库位的支路没有接到通道，可补 ${storageLinks.length} 条短线。`
      : `${found.uncovered} 个库位的支路没有接到通道，附近 1 米内没有可接的通道点。`;
  }
  const bits = [];
  if (storageOn.length) {
    bits.push(`${storageOn.length} 条进叉线没标库区`);
  }
  if (storageOff.length) {
    bits.push(`${storageOff.length} 条普通路误标了库区`);
  }
  if (spinOn.length) {
    bits.push(`${spinOn.length} 个通道口或拐弯路口不能自旋`);
  }
  if (spinOff.length) {
    bits.push(`${spinOff.length} 个支路内点标了自旋`);
  }
  if (branchDirections.length) {
    bits.push(`${branchDirections.length} 条支路是单向`);
  }
  if (storageLinks.length) {
    bits.push(`${storageLinks.length} 个库位要补接到通道`);
  }
  mapEdit.storageText = bits.length
    ? `库区：${bits.join("，")}。${longNote}${curveNote}${openNote}解决：支路标成库区，误标的取消；自旋留在通道口和需要拐弯的路口；单向改成双向；未接通道的库位补短线。`
    : `库区：进叉支路都已标成库区，自旋在通道口和拐弯路口。${longNote}${curveNote}${openNote}`;
  renderCheckNote();
  refreshMapEdit();
  drawMap();
}

function checkConnectivity() {
  if (!mapView || !mapEdit) {
    return;
  }
  const groups = directedComponents(mapView.nodes, mapView.lines);
  const fixes = connectivityFixes(groups);
  mapView.isolate = new Set(groups.slice(1).flat());
  clearMapSelection();
  mapView.isolate.forEach((id) => mapSelection.nodes.add(id));
  mapEdit.fixPlan = mapEdit.fixPlan || emptyFixPlan();
  mapEdit.fixPlan.links = fixes.links;
  mapEdit.fixPlan.directions = fixes.directions;
  const rest = mapView.isolate.size;
  if (groups.length <= 1) {
    mapEdit.connectText = `连通：${mapView.nodes.length} 个点沿行驶方向都能互相开到。`;
  } else {
    const parts = [
      `连通：分成 ${groups.length} 段，互相开不到。主路 ${groups[0].length} 个点，其余 ${rest} 个点已用红圈标出。`,
    ];
    if (fixes.directions.length || fixes.links.length) {
      parts.push("解决：挡住的单向线改成双向；没有连线的，在最近的两点之间补一条双向直线。");
    }
    if (fixes.stuck) {
      parts.push(`${fixes.stuck} 个点没法自动接上。`);
    }
    mapEdit.connectText = parts.join("");
  }
  renderCheckNote();
  refreshMapEdit();
  drawMap();
}

function checkHeadings() {
  if (!mapView || !mapEdit) {
    return;
  }
  const bad = [];
  const headings = [];
  let alone = 0;
  mapView.nodes.forEach((node) => {
    const pass = passHeadings(node);
    if (!pass.length) {
      alone += 1;
      return;
    }
    const stored = storedHeadings(node);
    if (stored.every((theta) => headingFits(theta, pass))) {
      return;
    }
    bad.push(node.id);
    const kept = stored.filter((theta) => headingFits(theta, pass)).map(roundAngle);
    const next = kept.length
      ? kept
      : (node.role === "storage" ? uniqueHeadings(pass) : [roundAngle(choosePassHeading(node, clusterHeadings(pass)))]);
    headings.push({ id: node.id, theta: next[0], thetas: next });
  });
  mapView.poseIssue = new Set(bad);
  mapEdit.fixPlan = mapEdit.fixPlan || emptyFixPlan();
  mapEdit.fixPlan.headings = headings;
  if (!bad.length) {
    mapEdit.poseText = alone
      ? `朝向：有线路的点，车头方向都和经过方向一致。另有 ${alone} 个点没有线路。`
      : "朝向：各点朝向都是车辆经过时的车头方向。";
  } else {
    const extra = alone ? `另有 ${alone} 个点没有线路。` : "";
    mapEdit.poseText = `朝向：${bad.length} 个点的朝向和经过方向不一致，已用黄圈标出。解决：库位车头改成朝向通道，两侧都能进的两个朝向都保留；普通路改成经过时的车头方向。${extra}`;
  }
  renderCheckNote();
  refreshMapEdit();
  drawMap();
}

function applyMapCheckFix() {
  const plan = mapEdit && mapEdit.fixPlan;
  if (!mapView || !plan) {
    return;
  }
  const count = fixPlanCount(plan);
  if (!count) {
    return;
  }
  pushMapUndo();
  mapEdit.applyingFix = true;
  plan.directions.forEach((id) => {
    const line = mapView.lines.find((item) => item.id === id);
    if (line) {
      line.direction = "both";
    }
  });
  plan.links.forEach((item) => addMapLine(item.a, item.b, false, true));
  plan.headings.forEach((item) => {
    const node = mapView.byId[item.id];
    if (!node) {
      return;
    }
    node.theta = item.theta;
    if (node.role === "storage") {
      node.thetas = item.thetas.slice();
    }
  });
  plan.storageOn.forEach((id) => {
    const line = mapView.lines.find((item) => item.id === id);
    if (line) {
      line.storage = true;
    }
  });
  plan.storageOff.forEach((id) => {
    const line = mapView.lines.find((item) => item.id === id);
    if (line) {
      line.storage = false;
    }
  });
  plan.branchDirections.forEach((id) => {
    const line = mapView.lines.find((item) => item.id === id);
    if (line) {
      line.direction = "both";
    }
  });
  (plan.storageLinks || []).forEach((item) => {
    const lineId = addMapLine(item.a, item.b, false, true);
    const line = lineId && mapView.lines.find((row) => row.id === lineId);
    if (line) {
      line.storage = true;
      line.direction = "both";
      if (!line.max_speed) {
        line.max_speed = 0.5;
      }
    }
  });
  plan.spinOn.forEach((id) => {
    const node = mapView.byId[id];
    if (node && node.role !== "storage") {
      node.spin = true;
    }
  });
  plan.spinOff.forEach((id) => {
    const node = mapView.byId[id];
    if (node && node.role !== "storage") {
      node.spin = false;
    }
  });
  mapEdit.applyingFix = false;
  mapEdit.dirty = true;
  rebuildMapIndex();
  clearMapSelection();
  checkConnectivity();
  checkHeadings();
  checkStorage();
  finishMapEdit();
}

function layoutReviewSelection() {
  return {
    connect: !!document.querySelector("#layoutReviewConnect")?.checked,
    pose: !!document.querySelector("#layoutReviewPose")?.checked,
    storage: !!document.querySelector("#layoutReviewStorage")?.checked,
    fix: !!document.querySelector("#layoutReviewFix")?.checked,
  };
}

function selectedFixCount(plan, sel) {
  const item = plan || emptyFixPlan();
  let count = 0;
  if (sel.connect) {
    count += item.links.length + item.directions.length;
  }
  if (sel.pose) {
    count += item.headings.length;
  }
  if (sel.storage) {
    count += item.storageOn.length + item.storageOff.length + item.spinOn.length + item.spinOff.length
      + item.branchDirections.length + (item.storageLinks || []).length;
  }
  return count;
}

function renderLayoutReviewNote() {
  const note = document.querySelector("#layoutReviewNote");
  const apply = document.querySelector("#layoutReviewApply");
  if (!note || !apply || !mapEdit || !mapEdit.review) {
    return;
  }
  const sel = layoutReviewSelection();
  const parts = [];
  if (sel.connect && mapEdit.connectText) {
    parts.push(mapEdit.connectText);
  }
  if (sel.pose && mapEdit.poseText) {
    parts.push(mapEdit.poseText);
  }
  if (sel.storage && mapEdit.storageText) {
    parts.push(mapEdit.storageText);
  }
  if (!sel.connect && !sel.pose && !sel.storage) {
    parts.push("请勾选要检查的项目。");
  }
  const count = selectedFixCount(mapEdit.fixPlan, sel);
  if (count && sel.fix) {
    parts.push(`一键解决会改 ${count} 处。`);
  } else if (count) {
    parts.push(`勾选「尝试一键解决」后可改 ${count} 处。`);
  }
  note.textContent = parts.join("\n");
  note.hidden = !note.textContent;
  apply.disabled = !(sel.fix && count);
}

function runLayoutReviewChecks() {
  if (!mapEdit || !mapEdit.review || !mapView) {
    return;
  }
  clearMapFindings();
  const sel = layoutReviewSelection();
  if (sel.connect) {
    checkConnectivity();
  }
  if (sel.pose) {
    checkHeadings();
  }
  if (sel.storage) {
    checkStorage();
  }
  renderLayoutReviewNote();
  drawMap();
}

function applyLayoutReview() {
  if (!mapEdit || !mapEdit.review || !mapView) {
    return;
  }
  const sel = layoutReviewSelection();
  const plan = mapEdit.fixPlan || emptyFixPlan();
  if (!sel.fix || !selectedFixCount(plan, sel)) {
    return;
  }
  pushMapUndo();
  mapEdit.applyingFix = true;
  if (sel.connect) {
    plan.directions.forEach((id) => {
      const line = mapView.lines.find((item) => item.id === id);
      if (line) {
        line.direction = "both";
      }
    });
    plan.links.forEach((item) => addMapLine(item.a, item.b, false, true));
  }
  if (sel.pose) {
    plan.headings.forEach((item) => {
      const node = mapView.byId[item.id];
      if (!node) {
        return;
      }
      node.theta = item.theta;
      if (node.role === "storage") {
        node.thetas = item.thetas.slice();
      }
    });
  }
  if (sel.storage) {
    plan.storageOn.forEach((id) => {
      const line = mapView.lines.find((item) => item.id === id);
      if (line) {
        line.storage = true;
      }
    });
    plan.storageOff.forEach((id) => {
      const line = mapView.lines.find((item) => item.id === id);
      if (line) {
        line.storage = false;
      }
    });
    plan.branchDirections.forEach((id) => {
      const line = mapView.lines.find((item) => item.id === id);
      if (line) {
        line.direction = "both";
      }
    });
    (plan.storageLinks || []).forEach((item) => {
      const lineId = addMapLine(item.a, item.b, false, true);
      const line = lineId && mapView.lines.find((row) => row.id === lineId);
      if (line) {
        line.storage = true;
        line.direction = "both";
        if (!line.max_speed) {
          line.max_speed = 0.5;
        }
      }
    });
    plan.spinOn.forEach((id) => {
      const node = mapView.byId[id];
      if (node && node.role !== "storage") {
        node.spin = true;
      }
    });
    plan.spinOff.forEach((id) => {
      const node = mapView.byId[id];
      if (node && node.role !== "storage") {
        node.spin = false;
      }
    });
  }
  mapEdit.applyingFix = false;
  mapEdit.dirty = true;
  rebuildMapIndex();
  clearMapSelection();
  runLayoutReviewChecks();
}

function resetLayoutReviewChecks() {
  const connect = document.querySelector("#layoutReviewConnect");
  const pose = document.querySelector("#layoutReviewPose");
  const storage = document.querySelector("#layoutReviewStorage");
  const fix = document.querySelector("#layoutReviewFix");
  if (connect) {
    connect.checked = false;
  }
  if (pose) {
    pose.checked = true;
  }
  if (storage) {
    storage.checked = true;
  }
  if (fix) {
    fix.checked = false;
  }
}

async function startLayoutReview(scenarioId, maps) {
  const list = (maps || []).filter((item) => item && item.map_id);
  if (!scenarioId || !list.length) {
    return;
  }
  layoutReviewQueue = { scenarioId, maps: list, index: 0 };
  await showLayoutReviewMap();
}

async function showLayoutReviewMap() {
  const queue = layoutReviewQueue;
  if (!queue) {
    return;
  }
  const item = queue.maps[queue.index];
  await openMapEditor(queue.scenarioId, item.map_id);
  if (!mapEdit || mapEdit.mapId !== item.map_id) {
    return;
  }
  mapEdit.review = true;
  resetLayoutReviewChecks();
  const title = document.querySelector("#layoutReviewTitle");
  const label = item.name || item.map_id;
  if (title) {
    title.textContent = queue.maps.length > 1
      ? `复核 ${queue.index + 1}/${queue.maps.length} · ${label}`
      : `复核 · ${label}`;
  }
  const next = document.querySelector("#layoutReviewNext");
  if (next) {
    next.hidden = queue.index >= queue.maps.length - 1;
  }
  refreshMapEdit();
  runLayoutReviewChecks();
}

function enterLayoutEditor() {
  layoutReviewQueue = null;
  if (!mapEdit) {
    return;
  }
  mapEdit.review = false;
  refreshMapEdit();
  renderCheckNote();
}

async function finishLayoutReview(advance) {
  if (mapEdit && mapEdit.dirty) {
    const saved = await saveMapGeometry(true);
    if (!saved) {
      showNotice("地图没有保存，仍停在复核页", false);
      return;
    }
  }
  if (advance && layoutReviewQueue && layoutReviewQueue.index < layoutReviewQueue.maps.length - 1) {
    layoutReviewQueue.index += 1;
    await showLayoutReviewMap();
    return;
  }
  enterLayoutEditor();
}

function focusMap(x, y, meters) {
  const angle = mapView.rotation || 0;
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  if (meters > 0) {
    const span = Math.min(mapView.w, mapView.h) * 0.62;
    mapView.scale = span / meters;
  }
  const rx = x * c + y * s;
  const ry = x * s - y * c;
  mapView.ox = mapView.w / 2 - mapView.scale * (rx * c + ry * s);
  mapView.oy = mapView.h / 2 - mapView.scale * (-rx * s + ry * c);
}

function setBrowseNote(sel, text, ok) {
  const note = document.querySelector(sel);
  if (!note) {
    return;
  }
  note.hidden = !text;
  note.textContent = text || "";
  note.classList.toggle("ok", !!ok);
  note.classList.toggle("bad", !!text && !ok);
}

function setMapSearchNote(text, ok) {
  setBrowseNote("#mapSearchNote", text, ok);
}

function drawShortestPathOverlay(ctx, path, scale) {
  if (!path || !path.points || path.points.length < 2) {
    return;
  }
  ctx.save();
  ctx.strokeStyle = "#2f9e7a";
  ctx.lineWidth = Math.max(4, Math.min(7, (scale || mapView.scale) * 0.22));
  ctx.lineJoin = "round";
  ctx.lineCap = "round";
  ctx.globalAlpha = 0.85;
  ctx.beginPath();
  path.points.forEach((pt, i) => {
    const x = mapSX(pt.x);
    const y = mapSY(pt.y);
    if (i === 0) {
      ctx.moveTo(x, y);
    } else {
      ctx.lineTo(x, y);
    }
  });
  ctx.stroke();
  ctx.globalAlpha = 1;
  const ends = [path.points[0], path.points[path.points.length - 1]];
  ends.forEach((pt, i) => {
    ctx.beginPath();
    ctx.arc(mapSX(pt.x), mapSY(pt.y), 8, 0, Math.PI * 2);
    ctx.fillStyle = i === 0 ? "#0f6e56" : "#c45c26";
    ctx.fill();
  });
  ctx.font = "bold 13px sans-serif";
  ctx.fillStyle = "#0f6e56";
  const mid = path.points[Math.floor(path.points.length / 2)];
  ctx.fillText(path.label || "最短路径", mapSX(mid.x) + 12, mapSY(mid.y) - 10);
  ctx.restore();
}

function drawSearchMarkOverlay(ctx, mark) {
  if (!mark) {
    return;
  }
  ctx.save();
  ctx.strokeStyle = mark.kind === "vehicle" ? "#5aa9ff" : "#ffcf70";
  ctx.lineWidth = 3;
  ctx.beginPath();
  ctx.arc(mapSX(mark.x), mapSY(mark.y), 22, 0, Math.PI * 2);
  ctx.stroke();
  ctx.font = "bold 14px sans-serif";
  ctx.fillStyle = mark.kind === "vehicle" ? "#5aa9ff" : "#ffcf70";
  ctx.fillText(mark.label || "", mapSX(mark.x) + 28, mapSY(mark.y) - 12);
  ctx.restore();
}

function collectMapSearchHits(query, vehicles) {
  const hits = [];
  if (!mapView || !query) {
    return hits;
  }
  const seenSlotNodes = new Set();
  (mapView.slots || []).forEach((slot) => {
    const name = (slot.name || "").trim();
    if (!name || !name.toLowerCase().includes(query)) {
      return;
    }
    const node = nodeNearSlot(slot);
    const key = node ? node.id : `${slot.x},${slot.y}`;
    if (seenSlotNodes.has(key)) {
      return;
    }
    seenSlotNodes.add(key);
    hits.push({
      kind: "slot",
      id: name,
      nodeId: node ? node.id : "",
      x: slot.x,
      y: slot.y,
      label: name,
    });
  });
  (mapView.nodes || []).forEach((node) => {
    if (node.id.toLowerCase().includes(query)) {
      hits.push({ kind: "node", id: node.id, x: node.x, y: node.y });
    }
  });
  (mapView.lines || []).forEach((line) => {
    if (`${line.id} ${line.start_id} ${line.end_id}`.toLowerCase().includes(query)) {
      const a = mapView.byId[line.start_id];
      const b = mapView.byId[line.end_id];
      if (a && b) {
        hits.push({ kind: "line", id: line.id, x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 });
      }
    }
  });
  (mapView.regions || []).forEach((region) => {
    if (`${region.id} ${region.name || ""}`.toLowerCase().includes(query)) {
      hits.push({ kind: "region", id: region.id, x: region.x + region.w / 2, y: region.y + region.h / 2 });
    }
  });
  (mapView.texts || []).forEach((label) => {
    if (`${label.id} ${label.text || ""}`.toLowerCase().includes(query)) {
      hits.push({ kind: "text", id: label.id, x: label.x, y: label.y });
    }
  });
  (vehicles || []).forEach((vehicle) => {
    const name = (vehicle.name || "").trim();
    if (!name || !name.toLowerCase().includes(query)) {
      return;
    }
    hits.push({ kind: "vehicle", id: name, x: vehicle.x, y: vehicle.y, label: name });
  });
  return hits;
}

function runGeomSearch(opts) {
  const tools = opts.tools;
  const input = document.querySelector(opts.input);
  const setNote = opts.setNote;
  const query = (input ? input.value : "").trim().toLowerCase();
  if (!mapView || !tools) {
    return;
  }
  const emptyHint = opts.emptyHint || "请输入点、线、库位名、区域或文字";
  const missHint = opts.missHint || "没有匹配到点、线、库位、区域或文字";
  if (!query) {
    setNote(emptyHint, false);
    return;
  }
  if (tools.searchQuery !== query) {
    tools.searchQuery = query;
    tools.searchAt = -1;
  }
  const hits = collectMapSearchHits(query, opts.vehicles || []);
  if (!hits.length) {
    tools.searchMark = null;
    setNote(missHint, false);
    if (opts.redraw) {
      opts.redraw();
    }
    return;
  }
  tools.searchAt = (tools.searchAt + 1) % hits.length;
  const hit = hits[tools.searchAt];
  const kindName = { slot: "库位", node: "点", line: "线", region: "区域", text: "文字", vehicle: "车辆" }[hit.kind] || "元素";
  if (opts.select && mapEdit) {
    clearMapSelection();
    if (hit.kind === "slot") {
      if (hit.nodeId) {
        selectionBag("node").add(hit.nodeId);
      }
    } else if (hit.kind !== "vehicle" && selectionBag(hit.kind)) {
      selectionBag(hit.kind).add(hit.id);
    }
    mapEdit.tool = "select";
  }
  const markLabel = hit.kind === "slot"
    ? `库位 ${hit.label}${hit.nodeId ? `（${hit.nodeId}）` : ""}`
    : hit.kind === "vehicle"
      ? `车辆 ${hit.label}`
      : `${kindName} ${hit.id}`;
  tools.searchMark = {
    kind: hit.kind === "slot" ? "node" : hit.kind,
    id: hit.nodeId || hit.id,
    x: hit.x,
    y: hit.y,
    label: markLabel,
  };
  focusMap(hit.x, hit.y, hit.kind === "vehicle" ? 24 : 36);
  setNote(`${markLabel} · 第 ${tools.searchAt + 1}/${hits.length} 个，已定位${opts.select ? "并选中" : ""}`, true);
  if (opts.after) {
    opts.after();
  }
  if (opts.redraw) {
    opts.redraw();
  }
}

function searchMap() {
  if (!mapEdit) {
    return;
  }
  runGeomSearch({
    tools: mapEdit,
    input: "#mapSearch",
    setNote: setMapSearchNote,
    select: true,
    after: () => refreshMapEdit(),
    redraw: () => drawMap(),
  });
}

function searchMapBrowse() {
  if (!mapBrowse || !mapView) {
    return;
  }
  runGeomSearch({
    tools: mapBrowse,
    input: "#mapBrowseSearch",
    setNote: (text, ok) => setBrowseNote("#mapBrowseSearchNote", text, ok),
    select: false,
    redraw: () => drawMap(),
  });
}

function setMapTool(tool) {
  if (!mapEdit) {
    return;
  }
  mapEdit.tool = tool;
  mapEdit.anchor = null;
  mapEdit.lineSnap = null;
  if (mapView) {
    mapView.rubber = null;
    if (tool !== "measure") {
      mapView.measure = null;
    }
  }
  refreshMapEdit();
  drawMap();
}

function fillSlotDatalist(listSel, view) {
  const list = document.querySelector(listSel);
  const src = view || mapView;
  if (!list || !src) {
    return;
  }
  const names = [];
  const seen = new Set();
  (src.slots || []).forEach((slot) => {
    const name = (slot.name || "").trim();
    if (!name || seen.has(name)) {
      return;
    }
    seen.add(name);
    names.push(name);
  });
  names.sort((a, b) => a.localeCompare(b, "zh"));
  list.innerHTML = names.map((name) => `<option value="${esc(name)}"></option>`).join("");
}

function fillMapSlotDatalist() {
  fillSlotDatalist("#mapSlotNames");
}

function setMapPathNote(text, ok) {
  setBrowseNote("#mapPathNote", text, ok);
}

function nodeForSlotLabel(label) {
  const query = (label || "").trim();
  if (!query || !mapView) {
    return null;
  }
  const lower = query.toLowerCase();
  let exact = null;
  let partial = null;
  (mapView.slots || []).forEach((slot) => {
    const name = (slot.name || "").trim();
    if (!name) {
      return;
    }
    const node = nodeNearSlot(slot);
    if (!node) {
      return;
    }
    if (name === query || name.toLowerCase() === lower) {
      exact = node;
      return;
    }
    if (!partial && name.toLowerCase().includes(lower)) {
      partial = node;
    }
  });
  if (exact || partial) {
    return exact || partial;
  }
  if (mapView.byId[query]) {
    return mapView.byId[query];
  }
  const byId = mapView.nodes.find((node) => node.id.toLowerCase() === lower);
  return byId || null;
}

function linePathLength(line) {
  const pts = mapCenterline(line);
  if (!pts || pts.length < 2) {
    const a = mapView.byId[line.start_id];
    const b = mapView.byId[line.end_id];
    if (!a || !b) {
      return 1;
    }
    return Math.max(1e-3, Math.hypot(b.x - a.x, b.y - a.y));
  }
  let len = 0;
  for (let i = 1; i < pts.length; i += 1) {
    len += Math.hypot(pts[i][0] - pts[i - 1][0], pts[i][1] - pts[i - 1][1]);
  }
  return Math.max(1e-3, len);
}

function shortestMapPath(fromId, toId) {
  if (!mapView || !fromId || !toId) {
    return null;
  }
  if (fromId === toId) {
    const node = mapView.byId[fromId];
    return node ? { nodes: [fromId], lines: [], length: 0, points: [{ x: node.x, y: node.y }] } : null;
  }
  const adj = new Map();
  mapView.nodes.forEach((node) => adj.set(node.id, []));
  mapView.lines.forEach((line) => {
    const direction = line.direction || "both";
    const len = linePathLength(line);
    if (direction !== "backward" && adj.has(line.start_id) && adj.has(line.end_id)) {
      adj.get(line.start_id).push({ to: line.end_id, lineId: line.id, len });
    }
    if (direction !== "forward" && adj.has(line.start_id) && adj.has(line.end_id)) {
      adj.get(line.end_id).push({ to: line.start_id, lineId: line.id, len });
    }
  });
  if (!adj.has(fromId) || !adj.has(toId)) {
    return null;
  }
  const dist = new Map([[fromId, 0]]);
  const prev = new Map();
  const open = [{ id: fromId, cost: 0 }];
  while (open.length) {
    open.sort((a, b) => a.cost - b.cost);
    const cur = open.shift();
    if (cur.id === toId) {
      break;
    }
    if (cur.cost > (dist.get(cur.id) || Infinity)) {
      continue;
    }
    (adj.get(cur.id) || []).forEach((edge) => {
      const nextCost = cur.cost + edge.len;
      if (nextCost + 1e-9 >= (dist.get(edge.to) || Infinity)) {
        return;
      }
      dist.set(edge.to, nextCost);
      prev.set(edge.to, { from: cur.id, lineId: edge.lineId });
      open.push({ id: edge.to, cost: nextCost });
    });
  }
  if (!prev.has(toId) && fromId !== toId) {
    return null;
  }
  const nodes = [toId];
  const lines = [];
  let walk = toId;
  while (walk !== fromId) {
    const step = prev.get(walk);
    if (!step) {
      return null;
    }
    lines.push(step.lineId);
    nodes.push(step.from);
    walk = step.from;
  }
  nodes.reverse();
  lines.reverse();
  const points = nodes.map((id) => {
    const node = mapView.byId[id];
    return { x: node.x, y: node.y, id };
  });
  return { nodes, lines, length: dist.get(toId) || 0, points };
}

function runShortestPathOn(opts) {
  const tools = opts.tools;
  if (!tools || !mapView) {
    return;
  }
  const fromLabel = (document.querySelector(opts.from) || {}).value;
  const toLabel = (document.querySelector(opts.to) || {}).value;
  const fromText = (fromLabel || "").trim();
  const toText = (toLabel || "").trim();
  const setNote = opts.setNote;
  if (!fromText || !toText) {
    setNote("请填写起点库位和终点库位", false);
    return;
  }
  const fromNode = nodeForSlotLabel(fromText);
  const toNode = nodeForSlotLabel(toText);
  if (!fromNode) {
    setNote(`找不到起点库位「${fromText}」`, false);
    return;
  }
  if (!toNode) {
    setNote(`找不到终点库位「${toText}」`, false);
    return;
  }
  const path = shortestMapPath(fromNode.id, toNode.id);
  if (!path) {
    tools.shortestPath = null;
    setNote(`从「${fromText}」到「${toText}」沿行驶方向没有通路`, false);
    if (opts.redraw) {
      opts.redraw();
    }
    return;
  }
  tools.shortestPath = {
    ...path,
    from: fromText,
    to: toText,
    label: `${path.length.toFixed(2)} m · ${path.nodes.length} 点`,
  };
  if (opts.select) {
    clearMapSelection();
    path.nodes.forEach((id) => mapSelection.nodes.add(id));
    path.lines.forEach((id) => mapSelection.lines.add(id));
  }
  const mid = path.points[Math.floor(path.points.length / 2)];
  focusMap(mid.x, mid.y, Math.max(36, Math.min(120, path.length * 0.8 || 48)));
  setNote(`最短路径 ${path.length.toFixed(2)} m，经 ${path.nodes.length} 个点 / ${path.lines.length} 条线`, true);
  if (opts.after) {
    opts.after();
  }
  if (opts.redraw) {
    opts.redraw();
  }
}

function runMapShortestPath() {
  if (!mapEdit || !mapView) {
    return;
  }
  runShortestPathOn({
    tools: mapEdit,
    from: "#mapPathFrom",
    to: "#mapPathTo",
    setNote: setMapPathNote,
    select: true,
    after: () => refreshMapEdit(),
    redraw: () => drawMap(),
  });
}

function clearMapShortestPath() {
  if (!mapEdit) {
    return;
  }
  mapEdit.shortestPath = null;
  setMapPathNote("", false);
  drawMap();
}

function runMapBrowseShortestPath() {
  if (!mapBrowse || !mapView) {
    return;
  }
  runShortestPathOn({
    tools: mapBrowse,
    from: "#mapBrowsePathFrom",
    to: "#mapBrowsePathTo",
    setNote: (text, ok) => setBrowseNote("#mapBrowsePathNote", text, ok),
    select: false,
    redraw: () => drawMap(),
  });
}

function clearMapBrowseShortestPath() {
  if (!mapBrowse) {
    return;
  }
  mapBrowse.shortestPath = null;
  setBrowseNote("#mapBrowsePathNote", "", false);
  drawMap();
}

function selectedOne(kind) {
  const bags = [
    ["node", mapSelection.nodes],
    ["line", mapSelection.lines],
    ["text", mapSelection.texts],
    ["region", mapSelection.regions],
  ];
  const active = bags.filter((item) => item[1].size);
  if (active.length !== 1 || active[0][0] !== kind || active[0][1].size !== 1) {
    return null;
  }
  return [...active[0][1]][0];
}

function slotsAt(node) {
  return (mapView.slots || []).filter((slot) => Math.hypot(slot.x - node.x, slot.y - node.y) < 0.05).sort((a, b) => (a.level || 1) - (b.level || 1));
}

function slotStacks() {
  const groups = [];
  (mapView.slots || []).forEach((slot) => {
    const group = groups.find((item) => Math.hypot(item[0].x - slot.x, item[0].y - slot.y) < 0.05);
    if (group) {
      group.push(slot);
      return;
    }
    groups.push([slot]);
  });
  groups.forEach((group) => group.sort((a, b) => (a.level || 1) - (b.level || 1)));
  return groups;
}

function slotNear(node) {
  return slotsAt(node)[0] || null;
}

const defaultSlotNameFormat = "{节点}-{层}";

function storedSlotFormat() {
  try {
    const value = localStorage.getItem("xmover-slot-name-format");
    if (value == null || !value.trim()) {
      return defaultSlotNameFormat;
    }
    return value;
  } catch (error) {
    return defaultSlotNameFormat;
  }
}

function layerNumber(level) {
  const value = Math.floor(Number(level));
  return value >= 1 ? value : 1;
}

function layerLetters(level) {
  let n = layerNumber(level);
  let text = "";
  while (n > 0) {
    n -= 1;
    text = String.fromCharCode(65 + (n % 26)) + text;
    n = Math.floor(n / 26);
  }
  return text;
}

function suggestSlotName(node, level, format) {
  const pattern = String(format == null ? storedSlotFormat() : format).trim() || defaultSlotNameFormat;
  const source = String((node && node.id) || "");
  const layer = layerNumber(level);
  return pattern
    .replace(/\{节点\}/g, source)
    .replace(/\{层:(\d+)\}/g, (_, width) => String(layer).padStart(Math.min(Number(width) || 0, 8), "0"))
    .replace(/\{层\}/g, String(layer))
    .replace(/\{字母\}/g, layerLetters(layer))
    .trim();
}

function slotFormatNote(node, format) {
  const id = String((node && node.id) || "105800");
  const sample = suggestSlotName({ id }, 2, format);
  return `节点 ${id} 的第 2 层是 ${sample}。{层} 递增数字，{层:2} 补零，{字母} 从 A 递增。名称可以再改。`;
}

function saveSlotNameRule(input) {
  try {
    localStorage.setItem("xmover-slot-name-format", input.value);
  } catch (error) {
    return;
  }
  const note = document.querySelector("#slotRuleNote");
  if (note && mapEdit) {
    const node = mapView && mapView.byId[selectedOne("node")];
    note.textContent = slotFormatNote(node, input.value);
  }
}

const DEFAULT_SLOT_CONTROL = {
  detectionOffset: 0.15,
  intoOffset: 0,
  leaveOffset: 0.2,
  groundDetectionHeight: 0.4,
  groundIntoHeight: 0.01,
  groundLeaveHeight: 0.3,
  liftHeight: 0.5,
  resetHeight: 0.25,
  forwardLength: 0,
  centreOffset: 0,
  LRTolerance: 0.01,
  UDTolerance: 0.01,
  FBTolerance: 0.01,
  yawTolerance: 0.01,
  pickYaw: 0.01,
  detectYaw: 0.05,
  outSideRange: 0.05,
  checkUDTol: 0.01,
  emptyForkReset: false,
  switchHeight: 1,
  shiftOffset: 0,
  steerLimit: 0.1,
  stationAlignment: "centre",
  xOffset: 0,
  yOffset: 0,
  flag: 0,
};

function defaultSlotControl() {
  return JSON.stringify(DEFAULT_SLOT_CONTROL, null, 2);
}

function slotControlText(value) {
  const text = String(value || "").trim();
  if (!text || text === "{}") {
    return defaultSlotControl();
  }
  return value;
}

function slotShapeFromType(node) {
  const profile = slotProfile(slotTypeID(node));
  if (profile && [profile.width, profile.depth, profile.height].some((value) => Number(value) > 0)) {
    return { length: Number(profile.depth) || 0, width: Number(profile.width) || 0, height: Number(profile.height) || 0 };
  }
  return { length: 1.2, width: 1, height: 0 };
}

function ensureSlot(node) {
  const found = slotNear(node);
  if (found) {
    return found;
  }
  const protocol = slotKindValue(node.slot_kind);
  const shape = slotShapeFromType(node);
  const slot = { x: node.x, y: node.y, name: suggestSlotName(node, 1), length: shape.length, width: shape.width, params: "{}", control: defaultSlotControl(), level: 1, height: 0, kind: protocol, slot_type: protocol, carrier: "", stacking_alignment: "left" };
  mapView.slots.push(slot);
  return slot;
}

function dropSlots(node) {
  mapView.slots = (mapView.slots || []).filter((slot) => Math.hypot(slot.x - node.x, slot.y - node.y) >= 0.05);
}

function appendSlotLayer(node) {
  const slots = slotsAt(node);
  const last = slots[slots.length - 1];
  const shape = slotShapeFromType(node);
  const slot = {
    x: node.x,
    y: node.y,
    name: suggestSlotName(node, slots.length + 1),
    length: shape.length,
    width: shape.width,
    params: "{}",
    control: last ? slotControlText(last.control) : defaultSlotControl(),
    level: slots.length + 1,
    height: last ? (Number(last.height) || 0) + shape.height : 0,
    kind: (last && last.kind) || slotKindValue(node.slot_kind),
    slot_type: (last && last.slot_type) || slotTypeID(node),
    carrier: "",
    stacking_alignment: last ? stackingAlignmentValue(last.stacking_alignment) : "left",
  };
  mapView.slots.push(slot);
  return slot;
}

function editedSlot(node, input) {
  const slots = slotsAt(node);
  if (!slots.length) {
    return ensureSlot(node);
  }
  const index = Number(input.dataset.slot);
  if (!Number.isFinite(index) || index < 0 || index >= slots.length) {
    return slots[0];
  }
  return slots[index];
}

function carrierAllowLabel(node) {
  const names = allowedCarriers(node).map((id) => carrierProfile(id).name);
  return names.length ? names.join("、") : "不限制";
}

function carrierAllowField(node) {
  const chosen = new Set(allowedCarriers(node));
  const open = mapEdit && mapEdit.carrierMenuOpen;
  const options = carrierProfiles().map((item) => `<label class="prop-check"><input data-prop="slot_allow" data-carrier="${esc(item.id)}" type="checkbox" ${chosen.has(item.id) ? "checked" : ""}>${esc(item.name)}</label>`).join("");
  return `<div class="multi-select">
      <button type="button" class="multi-select-toggle" data-carrier-menu><span>${esc(carrierAllowLabel(node))}</span></button>
      <div class="multi-select-menu" ${open ? "" : "hidden"}>${options}</div>
    </div>
    ${propHint("不勾选表示不限制。勾选后，每一层的载具只能从这里选。")}`;
}

function stackingAlignmentValue(value) {
  return value === "right" ? "right" : "left";
}

function slotKindLabel(kind) {
  const profile = slotProfile(kind);
  if (profile) {
    return profile.name;
  }
  const value = slotKindValue(kind);
  const found = SLOT_KINDS.find(([id]) => id === value);
  return found ? found[1] : value;
}

function renderSlotStack(node) {
  const slots = slotsAt(node);
  if (!slots.length) {
    return `${propHint("地面库位。没有堆高层，不填写高度、对齐和控制参数。")}<button type="button" data-add-slot>添加一层</button>`;
  }
  const cards = slots.map((slot, index) => {
    const open = mapEdit.openSlot === index || (mapEdit.openSlot == null && index === 0);
    const title = slot.name ? esc(slot.name) : "未命名";
    return `<details class="slot-card" ${open ? "open" : ""}>
      <summary>第 ${slot.level || index + 1} 层 · ${title}</summary>
      <div class="slot-card-body">
        ${propField("名称", "", `<input data-prop="slot_name" data-slot="${index}" value="${esc(slot.name || "")}">`, "任务和监控上显示的库位名。")}
        <div class="prop-row">
          ${propField("长", "米", `<input data-prop="slot_length" data-slot="${index}" type="number" step="0.01" value="${slot.length || 0}">`)}
          ${propField("宽", "米", `<input data-prop="slot_width" data-slot="${index}" type="number" step="0.01" value="${slot.width || 0}">`)}
        </div>
        ${propHint(slotGeometryAngle(slot)
          ? "长=叉取纵深，宽=列向宽度；按 params.geometryTheta 旋转绘制。"
          : "长沿地图 X，宽沿地图 Y。无 geometryTheta 时朝向不改变外形。")}
        ${propField("高", "米", `<input data-prop="slot_height" data-slot="${index}" type="number" min="0" step="0.01" value="${slot.height || 0}">`, "从地面算起的进叉高度。第一层默认 0，再加一层时在上一层上加上类型的高。平面图不按这个值缩放。")}
        ${propField("载具类型", "", `<select data-prop="slot_carrier" data-slot="${index}">${carrierOptions(node, slot.carrier)}</select>`, esc(kindSizeNote(carrierProfile(slot.carrier), ["width", "depth", "height", "weight", "leg_width", "leg_height"])))}
        ${propField("堆叠对齐", "", `<select data-prop="slot_align" data-slot="${index}"><option value="left" ${stackingAlignmentValue(slot.stacking_alignment) === "left" ? "selected" : ""}>靠左</option><option value="right" ${stackingAlignmentValue(slot.stacking_alignment) === "right" ? "selected" : ""}>靠右</option></select>`, "从车取放货的方向看，这一层货物靠货架的哪一侧。")}
        ${propField("控制参数", "JSON", `<textarea data-prop="slot_control" data-slot="${index}" rows="8" spellcheck="false">${esc(slot.control || "{}")}</textarea>`)}
        ${propField("附加参数", "JSON", `<textarea data-prop="slot_params" data-slot="${index}" rows="4" spellcheck="false">${esc(slot.params || "{}")}</textarea>`, "留给业务的附加数据，须是 JSON。")}
        <button type="button" class="prop-quiet" data-remove-slot="${index}">删除这一层</button>
      </div>
    </details>`;
  }).join("");
  const format = storedSlotFormat();
  const ruleFields = `${propField("名称格式", "", `<input data-slot-rule="format" value="${esc(format)}" placeholder="{节点}-{层}" spellcheck="false" autocomplete="off">`, "增加一层时按这个格式填入名称。已有名称不改。")}
    <p class="prop-note" id="slotRuleNote">${esc(slotFormatNote(node, format))}</p>`;
  return `${propHint("同一点上可以叠多层。每一层有自己的名称和尺寸。增加时按格式填入名称，名称可以再改。")}${ruleFields}${cards}<button type="button" data-add-slot>添加一层</button>`;
}

function lineArcLength(line) {
  const pts = mapCenterline(line);
  if (!pts || pts.length < 2) {
    return 0;
  }
  let length = 0;
  for (let i = 1; i < pts.length; i += 1) {
    length += Math.hypot(pts[i][0] - pts[i - 1][0], pts[i][1] - pts[i - 1][1]);
  }
  return length;
}

function lineEdgeLabels(line) {
  const direction = line.direction || "both";
  const nominal = [];
  if (direction !== "backward") {
    nominal.push(`${line.start_id}_${line.end_id}`);
  }
  if (direction !== "forward") {
    nominal.push(`${line.end_id}_${line.start_id}`);
  }
  if (line.edge_ids && line.edge_ids.length === nominal.length) {
    return line.edge_ids.join("、");
  }
  return nominal.join("、");
}

function syncLineFields(line) {
  const box = document.querySelector("#mapProps");
  if (!box) {
    return;
  }
  const write = (prop, value) => {
    const input = box.querySelector(`[data-prop="${prop}"]`);
    if (input && document.activeElement !== input) {
      input.value = value;
    }
  };
  write("cx1", line.cx1 || 0);
  write("cy1", line.cy1 || 0);
  write("cx2", line.cx2 || 0);
  write("cy2", line.cy2 || 0);
  write("length", lineArcLength(line).toFixed(3));
  write("edges", lineEdgeLabels(line));
}

function drawCurveHandles(ctx) {
  if (!mapEdit || mapSelection.lines.size !== 1) {
    return;
  }
  const line = mapView.lines.find((item) => mapSelection.lines.has(item.id));
  if (!line || !line.curved) {
    return;
  }
  const start = mapView.byId[line.start_id];
  const end = mapView.byId[line.end_id];
  if (!start || !end) {
    return;
  }
  ctx.save();
  ctx.strokeStyle = "rgba(255, 207, 112, 0.8)";
  ctx.setLineDash([4, 4]);
  ctx.beginPath();
  ctx.moveTo(mapSX(start.x), mapSY(start.y));
  ctx.lineTo(mapSX(line.cx1 || 0), mapSY(line.cy1 || 0));
  ctx.lineTo(mapSX(line.cx2 || 0), mapSY(line.cy2 || 0));
  ctx.lineTo(mapSX(end.x), mapSY(end.y));
  ctx.stroke();
  ctx.setLineDash([]);
  ctx.fillStyle = "#ffcf70";
  [ [line.cx1 || 0, line.cy1 || 0], [line.cx2 || 0, line.cy2 || 0] ].forEach(([x, y]) => {
    ctx.beginPath();
    ctx.arc(mapSX(x), mapSY(y), 6, 0, Math.PI * 2);
    ctx.fill();
  });
  ctx.restore();
}

function curveHandleAt(px, py) {
  if (!mapEdit || mapTool() !== "select" || mapSelection.lines.size !== 1) {
    return null;
  }
  const line = mapView.lines.find((item) => mapSelection.lines.has(item.id));
  if (!line || !line.curved) {
    return null;
  }
  const [ux, uy] = mapUnrotate(px, py);
  const handles = [
    { key: "1", x: line.cx1 || 0, y: line.cy1 || 0 },
    { key: "2", x: line.cx2 || 0, y: line.cy2 || 0 },
  ];
  const hit = handles.find((handle) => Math.hypot(mapSX(handle.x) - ux, mapSY(handle.y) - uy) <= 8);
  return hit ? { line, key: hit.key } : null;
}

function renderActions(actions, when) {
  const cards = (actions || []).map((action, index) => {
    const params = (action.parameters || []).map((param, paramIndex) => `<div class="action-param">
        <input data-action="${index}" data-param="${paramIndex}" data-field="key" value="${esc(param.key || "")}" placeholder="参数名">
        <input data-action="${index}" data-param="${paramIndex}" data-field="value" value="${esc(param.value || "")}" placeholder="参数值">
        <button type="button" class="prop-quiet" data-remove-param="${index}" data-param="${paramIndex}">删除这项参数</button>
      </div>`).join("");
    const blocking = action.blocking_type || "HARD";
    return `<div class="action-card">
      <p class="prop-kicker">动作 ${index + 1}</p>
      ${propField("动作类型", "", `<input list="vdaActions" data-action="${index}" data-field="action_type" value="${esc(action.action_type || "")}">`, "VDA5050 动作名，例如 pick、drop。")}
      ${propField("阻塞", "", `<select data-action="${index}" data-field="blocking_type">
        <option value="NONE" ${blocking === "NONE" ? "selected" : ""}>不阻塞</option>
        <option value="SOFT" ${blocking === "SOFT" ? "selected" : ""}>软阻塞</option>
        <option value="HARD" ${blocking === "HARD" ? "selected" : ""}>硬阻塞</option>
      </select>`, "不阻塞：可以边走边做。软阻塞：可以走，下一个动作要等它结束。硬阻塞：结束前车停住。")}
      <p class="prop-kicker">参数</p>
      ${params || propHint("没有参数。")}
      <div class="action-ops">
        <button type="button" data-add-param="${index}">添加参数</button>
        <button type="button" class="prop-quiet" data-remove-action="${index}">删除动作</button>
      </div>
    </div>`;
  }).join("");
  return propFold("动作", "actions", `<div class="action-block">
    ${propHint(when)}
    <button type="button" data-add-action>添加动作</button>
    ${cards}
    <datalist id="vdaActions">${ACTION_TYPES.map((type) => `<option value="${esc(type)}"></option>`).join("")}</datalist>
  </div>`);
}

function propFold(title, id, body) {
  const open = !mapEdit.propFold || mapEdit.propFold[id] !== false;
  return `<details class="prop-fold" data-fold="${esc(id)}" ${open ? "open" : ""}><summary>${esc(title)}</summary><div class="prop-fold-body">${body}</div></details>`;
}

function propField(name, unit, control, note) {
  return `<label class="prop-field"><span class="prop-name">${name}${unit ? `<i>${unit}</i>` : ""}</span>${control}${note ? `<small>${note}</small>` : ""}</label>`;
}

function propHint(text) {
  return `<p class="prop-note">${text}</p>`;
}

function propTitle(text) {
  const title = document.querySelector(".map-props h4");
  if (title) {
    title.textContent = text;
  }
}

function actionOwner() {
  const nodeId = selectedOne("node");
  if (nodeId) {
    return mapView.byId[nodeId];
  }
  const lineId = selectedOne("line");
  if (lineId) {
    return mapView.lines.find((item) => item.id === lineId) || null;
  }
  return null;
}

function rerenderActions() {
  mapEdit.propsKey = "";
  mapEdit.dirty = true;
  refreshMapEdit();
}

let mapBatchId = "";
let mapPopupAt = { x: 0, y: 0 };

const BATCH_TITLES = {
  theta: "修改节点朝向",
  straighten: "拉直选中的点",
  move: "平移",
  role: "修改节点角色",
  spin: "设置节点自旋",
  spin_dir: "修改自旋方向",
  slot_kind: "修改库位类型",
  slot_size: "设置库位大小",
  slot_allow: "设置可存放载具",
  slot_carrier: "设置每层载具",
  slot_align: "设置堆叠对齐",
  slot_control: "设置控制参数",
  slot_add: "添加一层",
  slot_ground: "删除到地面",
  slot_names: "按格式重写名称",
  direction: "修改行驶方向",
  storage: "设置库区线路",
  max_speed: "修改线路限速",
  left: "修改左侧路宽",
  right: "修改右侧路宽",
  curved: "修改线形",
  nudge: "平移线路控制点",
  text: "修改文字内容",
  size: "修改文字字号",
  name: "修改区域名称",
  w: "修改区域宽度",
  h: "修改区域高度",
};

function closeMapMenus() {
  mapBatchId = "";
  const menu = document.querySelector("#mapContext");
  const batch = document.querySelector("#mapBatch");
  if (menu) {
    menu.hidden = true;
  }
  if (batch) {
    batch.hidden = true;
  }
}

function batchKind() {
  const groups = [
    ["node", mapSelection.nodes.size, "个点"],
    ["line", mapSelection.lines.size, "条线"],
    ["text", mapSelection.texts.size, "段文字"],
    ["region", mapSelection.regions.size, "个区域"],
  ].filter((item) => item[1] > 0);
  if (!groups.length) {
    return null;
  }
  return {
    mixed: groups.length > 1,
    kind: groups.length === 1 ? groups[0][0] : "",
    count: groups.length === 1 ? groups[0][1] : selectionCount(),
    unit: groups.length === 1 ? groups[0][2] : "项",
    phrase: groups.map((item) => `${item[1]} ${item[2]}`).join("、"),
  };
}

function nodesOnlyMove() {
  return selectedNodes().length > 0 && !selectedLines().length && !selectedTexts().length && !selectedRegions().length;
}

function batchMenuGroups() {
  const groups = [];
  const nodes = selectedNodes();
  const lines = selectedLines();
  const texts = selectedTexts();
  const regions = selectedRegions();
  if (nodes.length || lines.length || texts.length || regions.length) {
    groups.push(["move"]);
  }
  if (nodes.length) {
    const ids = ["theta"];
    if (nodes.length >= 3) {
      ids.push("straighten");
    }
    ids.push("role");
    if (nodes.some((node) => node.role !== "storage")) {
      ids.push("spin", "spin_dir");
    }
    groups.push(ids);
  }
  if (nodes.some((node) => node.role === "storage")) {
    groups.push(["slot_kind", "slot_allow", "slot_size", "slot_carrier", "slot_align", "slot_control"]);
    groups.push(["slot_add", "slot_ground", "slot_names"]);
  }
  if (lines.length) {
    groups.push(["direction", "storage", "max_speed", "left", "right", "curved", "nudge"]);
  }
  if (texts.length) {
    groups.push(["text", "size"]);
  }
  if (regions.length) {
    groups.push(["name", "w", "h"]);
  }
  return groups;
}

function batchTargetPhrase(id) {
  const kind = batchKind();
  if (!kind) {
    return "";
  }
  if (id === "move") {
    return kind.phrase;
  }
  if (["theta", "role"].includes(id)) {
    return `${selectedNodes().length} 个点`;
  }
  if (["spin", "spin_dir"].includes(id)) {
    return `${selectedNodes().filter((node) => node.role !== "storage").length} 个路径点`;
  }
  if (["slot_kind", "slot_size", "slot_allow", "slot_carrier", "slot_align", "slot_control", "slot_add", "slot_ground", "slot_names"].includes(id)) {
    return `${selectedNodes().filter((node) => node.role === "storage").length} 个库位`;
  }
  if (["direction", "storage", "max_speed", "left", "right", "curved", "nudge"].includes(id)) {
    return `${selectedLines().length} 条线`;
  }
  if (["text", "size"].includes(id)) {
    return `${selectedTexts().length} 段文字`;
  }
  if (["name", "w", "h"].includes(id)) {
    return `${selectedRegions().length} 个区域`;
  }
  return kind.phrase;
}

function moveNote() {
  const names = [];
  if (selectedNodes().length) {
    names.push("点");
  }
  if (selectedTexts().length) {
    names.push("文字");
  }
  if (selectedRegions().length) {
    names.push("区域");
  }
  const moved = names.length ? `${names.join("、")}按这段位移移动。` : "";
  const lines = selectedLines().length ? "选中的线会连同两端的点和控制点一起移动。" : "";
  return `${moved}${lines}`;
}

function selectedNodes() {
  return [...mapSelection.nodes].map((id) => mapView.byId[id]).filter(Boolean);
}

function selectedLines() {
  return mapView.lines.filter((line) => mapSelection.lines.has(line.id));
}

function selectedTexts() {
  return (mapView.texts || []).filter((label) => mapSelection.texts.has(label.id));
}

function selectedRegions() {
  return (mapView.regions || []).filter((region) => mapSelection.regions.has(region.id));
}

function sharedNumber(values) {
  const nums = values.map(Number);
  if (!nums.length || nums.some((value) => !Number.isFinite(value))) {
    return null;
  }
  const first = nums[0];
  return nums.every((value) => Math.abs(value - first) < 1e-6) ? String(Math.round(first * 1000) / 1000) : null;
}

function sharedString(values) {
  if (!values.length) {
    return undefined;
  }
  const first = values[0] ?? "";
  return values.every((value) => (value ?? "") === first) ? first : undefined;
}

function nodeHeading(node) {
  return node.role === "storage" ? (pointThetas(node)[0] || 0) : (node.theta || 0);
}

function batchIds() {
  return batchMenuGroups().flat();
}

function mapPopupFreeRect(stage) {
  const box = stage.getBoundingClientRect();
  const margin = 8;
  let left = margin;
  let top = margin;
  let right = box.width - margin;
  let bottom = box.height - margin;
  const limit = (selector, edge) => {
    const panel = stage.querySelector(selector);
    if (!panel || panel.hidden) {
      return;
    }
    const bounds = panel.getBoundingClientRect();
    if (edge === "left") {
      left = Math.max(left, bounds.right - box.left + margin);
    } else if (edge === "right") {
      right = Math.min(right, bounds.left - box.left - margin);
    } else if (edge === "top") {
      top = Math.max(top, bounds.bottom - box.top + margin);
    }
  };
  limit(".map-bar", "top");
  limit(".map-edit", "left");
  limit(".map-browse", "left");
  limit(".map-props", "right");
  if (right - left < 240) {
    left = margin;
    right = box.width - margin;
  }
  return { box, left, top, right, bottom };
}

function popupOverlap(a, b) {
  const width = Math.min(a.right, b.right) - Math.max(a.left, b.left);
  const height = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
  return width > 0 && height > 0 ? width * height : 0;
}

function popupKeepOut(stageBox, clientX, clientY) {
  const aroundCursor = {
    left: clientX - stageBox.left - 28,
    top: clientY - stageBox.top - 28,
    right: clientX - stageBox.left + 28,
    bottom: clientY - stageBox.top + 28,
  };
  const canvas = document.querySelector("#mapCanvas");
  if (!mapView || !canvas) {
    return aroundCursor;
  }
  const canvasBox = canvas.getBoundingClientRect();
  const toX = (x) => canvasBox.left - stageBox.left + mapSX(x) * canvasBox.width / mapView.w;
  const toY = (y) => canvasBox.top - stageBox.top + mapSY(y) * canvasBox.height / mapView.h;
  const points = [];
  selectedNodes().forEach((node) => points.push([node.x, node.y]));
  selectedTexts().forEach((label) => points.push([label.x, label.y]));
  selectedRegions().forEach((region) => {
    points.push([region.x, region.y], [region.x + (region.w || 0), region.y + (region.h || 0)]);
  });
  selectedLines().forEach((line) => {
    const start = mapView.byId[line.start_id];
    const end = mapView.byId[line.end_id];
    if (start) {
      points.push([start.x, start.y]);
    }
    if (end) {
      points.push([end.x, end.y]);
    }
  });
  if (!points.length) {
    return aroundCursor;
  }
  const xs = points.map((point) => toX(point[0]));
  const ys = points.map((point) => toY(point[1]));
  const bounds = {
    left: Math.min(...xs) - 16,
    top: Math.min(...ys) - 16,
    right: Math.max(...xs) + 16,
    bottom: Math.max(...ys) + 16,
  };
  const area = Math.max(0, bounds.right - bounds.left) * Math.max(0, bounds.bottom - bounds.top);
  if (area > stageBox.width * stageBox.height * 0.35) {
    return {
      left: bounds.left,
      right: bounds.right,
      top: clientY - stageBox.top - 40,
      bottom: clientY - stageBox.top + 40,
    };
  }
  return bounds;
}

function placeMapPopup(el, clientX, clientY) {
  const stage = document.querySelector(".map-stage");
  const free = mapPopupFreeRect(stage);
  const gap = 16;
  const freeW = Math.max(220, free.right - free.left);
  const freeH = Math.max(160, free.bottom - free.top);
  el.hidden = false;
  el.style.visibility = "hidden";
  el.style.left = "0px";
  el.style.top = "0px";
  el.style.maxWidth = `${freeW}px`;
  el.style.maxHeight = `${freeH}px`;
  const body = el.querySelector(".map-batch-body");
  if (body) {
    body.style.maxHeight = "";
  }
  const width = Math.min(el.offsetWidth, freeW);
  const height = Math.min(el.offsetHeight, freeH);
  const cx = clientX - free.box.left;
  const cy = clientY - free.box.top;
  const keep = popupKeepOut(free.box, clientX, clientY);
  const candidates = [
    { x: cx + gap, y: cy - height - gap },
    { x: cx - width - gap, y: cy - height - gap },
    { x: cx + gap, y: cy + gap },
    { x: cx - width - gap, y: cy + gap },
    { x: cx - width - gap, y: cy - 12 },
    { x: cx + gap, y: cy - 12 },
  ].map((item) => ({
    x: Math.max(free.left, Math.min(item.x, free.right - width)),
    y: Math.max(free.top, Math.min(item.y, free.bottom - height)),
  }));
  let chosen = candidates[0];
  let best = Infinity;
  candidates.forEach((item) => {
    const score = popupOverlap({ left: item.x, top: item.y, right: item.x + width, bottom: item.y + height }, keep);
    if (score < best) {
      best = score;
      chosen = item;
    }
  });
  const actions = el.querySelector(".map-batch-actions");
  const actionsHeight = actions ? actions.offsetHeight : 0;
  if (body) {
    body.style.maxHeight = `${Math.max(96, free.bottom - chosen.y - actionsHeight)}px`;
  } else {
    el.style.maxHeight = `${Math.max(160, free.bottom - chosen.y)}px`;
  }
  el.style.left = `${Math.round(chosen.x)}px`;
  el.style.top = `${Math.round(chosen.y)}px`;
  el.style.visibility = "";
}

function openMapMenu(clientX, clientY) {
  const kind = batchKind();
  if (!kind) {
    closeMapMenus();
    return;
  }
  mapPopupAt = { x: clientX, y: clientY };
  const menu = document.querySelector("#mapContext");
  const rows = batchMenuGroups().map((group) => group.map((id) => `<button type="button" data-batch="${id}">${esc(BATCH_TITLES[id] || id)}</button>`).join("")).join("<hr>");
  menu.innerHTML = `<p>已选 ${esc(kind.phrase)}</p>${rows}<hr><button type="button" class="danger" data-batch="delete">删除</button>`;
  document.querySelector("#mapBatch").hidden = true;
  placeMapPopup(menu, clientX, clientY);
}

function batchNumberField(name, label, unit, step, value) {
  const shown = value == null ? "" : value;
  return `<label class="map-batch-field"><span>${label}${unit ? `<i>${unit}</i>` : ""}</span><input name="${name}" type="number" step="${step}" value="${esc(shown)}" placeholder="${value == null ? "多个值" : ""}" autocomplete="off"></label>`;
}

function batchTextField(name, label, value) {
  const mixed = value === undefined;
  return `<label class="map-batch-field"><span>${label}</span><input name="${name}" type="text" maxlength="80" value="${mixed ? "" : esc(value)}" placeholder="${mixed ? "多个值" : ""}" autocomplete="off"></label>`;
}

function batchSelectField(name, label, options, current) {
  const placeholder = current == null ? `<option value="" selected>多个值</option>` : "";
  const opts = options.map(([value, text]) => `<option value="${esc(value)}" ${current === value ? "selected" : ""}>${esc(text)}</option>`).join("");
  return `<label class="map-batch-field"><span>${label}</span><select name="${name}">${placeholder}${opts}</select></label>`;
}

function batchModes(modes) {
  return `<div class="map-batch-modes">${modes.map(([value, label], index) => `<label><input type="radio" name="mode" value="${value}" ${index === 0 ? "checked" : ""}>${label}</label>`).join("")}</div>`;
}

function batchNow(text) {
  return text ? `<p class="map-batch-now">${esc(text)}</p>` : "";
}

function nowNumber(values, unit, forceMixed) {
  const shared = forceMixed ? null : sharedNumber(values);
  return shared == null ? "当前：多个值" : `当前：${shared}${unit ? ` ${unit}` : ""}`;
}

function nowText(value) {
  if (value === undefined) {
    return "当前：多个值";
  }
  return `当前：${value === "" ? "（空）" : value}`;
}

function slotSizeValues(key) {
  const values = [];
  selectedNodes().forEach((node) => {
    if (node.role !== "storage") {
      return;
    }
    slotsAt(node).forEach((slot) => values.push(Number(slot[key]) || 0));
  });
  return values;
}

function layeredSlots() {
  const slots = [];
  selectedNodes().forEach((node) => {
    if (node.role === "storage") {
      slots.push(...slotsAt(node));
    }
  });
  return slots;
}

function sharedLayerValue(pick) {
  const values = layeredSlots().map(pick);
  if (!values.length) {
    return undefined;
  }
  return sharedString(values);
}

function slotControlIsEmpty(value) {
  const text = String(value || "").trim();
  if (!text || text === "{}") {
    return true;
  }
  try {
    const parsed = JSON.parse(text);
    return Boolean(parsed) && !Array.isArray(parsed) && typeof parsed === "object" && !Object.keys(parsed).length;
  } catch (error) {
    return false;
  }
}

function sharedHeadingList(nodes) {
  const lists = nodes.map((node) => (node.role === "storage" ? pointThetas(node) : [Number(node.theta) || 0]));
  if (!lists.length) {
    return null;
  }
  const first = lists[0];
  const same = lists.every((list) => list.length === first.length && list.every((value, index) => Math.abs(value - first[index]) < 1e-6));
  if (!same) {
    return null;
  }
  return first.map((value) => String(Math.round(value * 1000) / 1000));
}

function batchThetaRow(value, index, total) {
  const blank = value === "";
  const title = total > 1 ? `朝向 ${index + 1}` : "朝向";
  const remove = total > 1 ? `<button type="button" data-batch-remove-theta>删除</button>` : "";
  return `<div class="batch-theta"><label class="map-batch-field"><span><b data-theta-name>${title}</b><i>弧度</i></span><input data-theta type="number" step="any" value="${blank ? "" : esc(value)}" placeholder="${blank ? "多个值" : ""}" autocomplete="off"></label>${remove}</div>`;
}

function batchThetaEditor(shared, storage) {
  const values = shared && shared.length ? shared : [""];
  const rows = values.map((value, index) => batchThetaRow(value, index, storage ? values.length : 1)).join("");
  const add = storage ? `<button type="button" data-batch-add-theta>添加朝向</button>` : "";
  return `<div id="batchThetas">${rows}</div>${add}`;
}

function syncBatchThetaRows() {
  const rows = [...document.querySelectorAll("#batchThetas .batch-theta")];
  rows.forEach((row, index) => {
    const name = row.querySelector("[data-theta-name]");
    if (name) {
      name.textContent = rows.length > 1 ? `朝向 ${index + 1}` : "朝向";
    }
    const button = row.querySelector("[data-batch-remove-theta]");
    if (rows.length < 2) {
      if (button) {
        button.remove();
      }
      return;
    }
    if (!button) {
      const created = document.createElement("button");
      created.type = "button";
      created.dataset.batchRemoveTheta = "";
      created.textContent = "删除";
      row.append(created);
    }
  });
}

function readBatchThetas() {
  const inputs = [...document.querySelectorAll("#mapBatch [data-theta]")];
  if (!inputs.length) {
    return { error: "请填写朝向" };
  }
  const values = [];
  for (let index = 0; index < inputs.length; index += 1) {
    const raw = inputs[index].value.trim();
    if (raw === "") {
      return { error: "请把每个朝向都填上" };
    }
    const value = Number(raw);
    if (!Number.isFinite(value)) {
      return { error: "朝向要是数字" };
    }
    values.push(value);
  }
  return { values };
}

function batchFormHTML(id) {
  const nodes = selectedNodes();
  const lines = selectedLines();
  const texts = selectedTexts();
  const regions = selectedRegions();
  let note = "";
  let now = "";
  let body = "";
  if (id === "theta") {
    const shared = sharedHeadingList(nodes);
    const storage = nodes.some((node) => node.role === "storage");
    note = storage
      ? "0 为正东，逆时针增大。库位可以有多个朝向，表示还能从另一侧进叉。会写到每个选中的库位。路径点只用第一个。"
      : "车头朝向。0 为正东，逆时针增大。货叉在车尾。路径点只有一个朝向。";
    now = shared ? `当前：${shared.join("、")} 弧度` : "当前：这些点的朝向不一致";
    body = batchThetaEditor(shared, storage);
  } else if (id === "move" && nodesOnlyMove()) {
    note = "在各自坐标上增加位移。设为同一坐标会把这些点叠到一处，应用前会再确认。";
    body = `${batchModes([["move", "平移"], ["place", "设为同一坐标"]])}
      <div data-mode-panel="move">${batchNumberField("dx", "ΔX", "米", "0.01", "0")}${batchNumberField("dy", "ΔY", "米", "0.01", "0")}</div>
      <div data-mode-panel="place" hidden>${batchNumberField("x", "X", "米", "0.01", sharedNumber(nodes.map((node) => node.x)))}${batchNumberField("y", "Y", "米", "0.01", sharedNumber(nodes.map((node) => node.y)))}</div>`;
  } else if (id === "move") {
    note = moveNote();
    body = `${batchNumberField("dx", "ΔX", "米", "0.01", "0")}${batchNumberField("dy", "ΔY", "米", "0.01", "0")}`;
  } else if (id === "nudge") {
    note = "两个控制点一起移动，端点不动。直线先记下控制点，改成曲线后才使用。";
    body = `${batchNumberField("dx", "ΔX", "米", "0.01", "0")}${batchNumberField("dy", "ΔY", "米", "0.01", "0")}`;
  } else if (id === "role") {
    note = "改成库位后是地面库位，不自动加层，并关掉自旋。离开库位会去掉库位外形。";
    const role = sharedString(nodes.map((node) => node.role || "node"));
    now = nowText(role === undefined ? undefined : (MAP_LABELS[role] || role));
    body = batchSelectField("role", "角色", MAP_ROLES.map((item) => [item, MAP_LABELS[item] || item]), role);
  } else if (id === "spin") {
    note = "只改路径点。库位不能原地自旋。只有允许的点才会在需要改朝向时原地转。";
    const flag = sharedString(nodes.map((node) => node.spin ? "1" : "0"));
    now = flag === undefined ? "当前：多个值" : `当前：${flag === "1" ? "允许" : "不允许"}`;
    body = batchSelectField("spin", "原地自旋", [["1", "允许"], ["0", "不允许"]], flag);
  } else if (id === "spin_dir") {
    note = "只改路径点。应用后这些路径点会同时允许原地自旋。";
    const dir = sharedString(nodes.map((node) => String(node.spin_dir === 1 || node.spin_dir === 2 ? node.spin_dir : 0)));
    now = dir === undefined ? "当前：多个值" : "";
    body = batchSelectField("spin_dir", "自旋方向", [["0", "自动，往转角小的一侧"], ["1", "顺时针"], ["2", "逆时针"]], dir);
  } else if (id === "slot_kind") {
    note = "只改库位点。已有层的类型一起改。地面库位只改类型，不加层。";
    const slotKind = sharedString(nodes.map((node) => slotTypeID(node)));
    now = slotKind === undefined ? "当前：多个值" : `当前：${slotKindLabel(slotKind)}`;
    body = batchSelectField("slot_kind", "类型", slotProfiles().map((item) => [item.id, item.name]), slotKind);
  } else if (id === "slot_size") {
    const length = sharedNumber(slotSizeValues("length"));
    const width = sharedNumber(slotSizeValues("width"));
    const ground = selectedNodes().filter((node) => node.role === "storage" && !slotsAt(node).length).length;
    note = `长和宽写到已有的每一层。有 geometryTheta 时为叉取纵深/列宽；否则长沿 X、宽沿 Y。${ground ? `${ground} 个地面库位没有层，不会写入。` : ""}高单独处理，避免把每一层写成同一个高度。`;
    now = !slotSizeValues("length").length
      ? "当前：没有层"
      : (length != null && width != null ? `当前长宽：${length} × ${width} 米` : "当前：长宽不完全相同");
    body = `${batchModes([["set", "设为"], ["delta", "增减"]])}<div class="map-batch-size pair">${batchNumberField("length", "长", "米", "0.01", length)}${batchNumberField("width", "宽", "米", "0.01", width)}</div>
      <div class="map-batch-modes wrap">
        <label><input type="radio" name="heightMode" value="none" checked>不改高</label>
        <label><input type="radio" name="heightMode" value="layer">只改一层</label>
        <label><input type="radio" name="heightMode" value="pitch">按层距重排</label>
      </div>
      <div data-mode-panel="layer" data-mode-group="heightMode" hidden>${batchNumberField("layer", "层", "", "1", "1")}${batchSelectField("heightWrite", "写法", [["set", "设为"], ["delta", "增减"]], "set")}${batchNumberField("height", "高", "米", "0.01", null)}</div>
      <div data-mode-panel="pitch" data-mode-group="heightMode" hidden>${batchNumberField("pitch", "层距", "米", "0.01", null)}<p class="map-batch-note">第一层高度不动，往上每一层在上一层高度上加上层距。</p></div>`;
  } else if (id === "slot_allow") {
    const lists = selectedNodes().filter((node) => node.role === "storage").map((node) => allowedCarriers(node).join("\n"));
    const shared = sharedString(lists);
    const chosen = new Set(shared ? shared.split("\n").filter(Boolean) : []);
    note = "替换每个库位的允许列表。都不勾选表示不限制。只改库位点。";
    now = shared === undefined ? "当前：多个值" : (chosen.size ? `当前：${[...chosen].map((item) => carrierProfile(item).name).join("、")}` : "当前：不限制");
    const label = shared === undefined ? "多个值" : (chosen.size ? [...chosen].map((item) => carrierProfile(item).name).join("、") : "不限制");
    const options = carrierProfiles().map((item) => `<label class="prop-check"><input name="slot_allow" value="${esc(item.id)}" type="checkbox" ${chosen.has(item.id) ? "checked" : ""}>${esc(item.name)}</label>`).join("");
    body = `<div class="multi-select"><button type="button" class="multi-select-toggle" data-batch-carrier-menu><span>${esc(label)}</span></button><div class="multi-select-menu" hidden>${options}</div></div>`;
  } else if (id === "slot_carrier") {
    const shared = sharedLayerValue((slot) => slot.carrier || "");
    note = "写到每个库位的每一层。地面库位没有层，不会写入。";
    now = !layeredSlots().length ? "当前：没有层" : (shared === undefined ? "当前：多个值" : `当前：${shared ? (carrierProfile(shared) || { name: shared }).name : "未指定"}`);
    const head = shared === undefined && layeredSlots().length ? `<option value="__mixed__" selected>多个值</option>` : "";
    const blank = `<option value="" ${shared === "" ? "selected" : ""}>未指定</option>`;
    const opts = carrierProfiles().map((item) => `<option value="${esc(item.id)}" ${shared === item.id ? "selected" : ""}>${esc(item.name)}</option>`).join("");
    body = `<label class="map-batch-field"><span>载具类型</span><select name="slot_carrier">${head}${blank}${opts}</select></label>`;
  } else if (id === "slot_align") {
    const shared = sharedLayerValue((slot) => stackingAlignmentValue(slot.stacking_alignment));
    note = "写到每个库位的每一层。地面库位没有层，不会写入。";
    now = !layeredSlots().length ? "当前：没有层" : (shared === undefined ? "当前：多个值" : `当前：${shared === "right" ? "靠右" : "靠左"}`);
    body = batchSelectField("slot_align", "堆叠对齐", [["left", "靠左"], ["right", "靠右"]], layeredSlots().length ? shared : null);
  } else if (id === "slot_control") {
    note = "已填入默认控制参数，可以直接改。只填空层时，已有内容不动。写到每一层会覆盖已有内容。地面库位没有层，不会写入。";
    body = `<div class="map-batch-modes wrap"><label><input type="radio" name="controlMode" value="empty" checked>只填空层</label><label><input type="radio" name="controlMode" value="all">写到每一层</label></div><label class="map-batch-field"><span>控制参数</span><textarea name="control" rows="8" spellcheck="false">${esc(defaultSlotControl())}</textarea></label>`;
  } else if (id === "slot_add") {
    note = "每个库位加一层。没有层时，第一层高度为 0，并填入默认控制参数。已有层则在上一层高度上累加类型的高，并沿用上一层的对齐和控制参数。";
  } else if (id === "slot_ground") {
    note = "去掉全部层。点仍是库位，不再填写高度、对齐和控制参数。";
  } else if (id === "slot_names") {
    const sample = selectedNodes().find((node) => node.role === "storage");
    note = `${slotFormatNote(sample, storedSlotFormat())} 会重写已有层的名称。`;
    body = batchTextField("format", "名称格式", storedSlotFormat());
  } else if (id === "direction") {
    note = "原样套到每条选中的线。";
    const direction = sharedString(lines.map((line) => line.direction || "both"));
    body = batchSelectField("direction", "方向", [["forward", "只能从起点到终点"], ["backward", "只能从终点到起点"], ["both", "双向"]], direction);
  } else if (id === "storage") {
    note = "库区线路上，车倒车进入，货叉朝前。原地自旋只发生在进线之前、并且允许自旋的点上。";
    const flag = sharedString(lines.map((line) => line.storage ? "1" : "0"));
    now = flag === undefined ? "当前：多个值" : `当前：${flag === "1" ? "是" : "否"}`;
    body = batchSelectField("storage", "库区线路", [["1", "是"], ["0", "否"]], flag);
  } else if (id === "max_speed") {
    note = "0 表示不限制。";
    now = nowNumber(lines.map((line) => line.max_speed || 0), "米/秒");
    body = batchNumberField("value", "限速", "米/秒", "0.1", sharedNumber(lines.map((line) => line.max_speed || 0)));
  } else if (id === "left" || id === "right") {
    const key = id === "left" ? "left" : "right";
    note = "从起点看向终点。增减是在现有宽度上加上这个数。";
    now = nowNumber(lines.map((line) => line[key] || 0), "米");
    body = `${batchModes([["set", "设为"], ["delta", "增减"]])}${batchNumberField("value", id === "left" ? "左侧" : "右侧", "米", "0.1", sharedNumber(lines.map((line) => line[key] || 0)))}`;
  } else if (id === "curved") {
    note = "改成直线后仍保留控制点，只是不使用。";
    const curved = sharedString(lines.map((line) => line.curved ? "1" : "0"));
    now = curved === undefined ? "当前：多个值" : `当前：${curved === "1" ? "曲线" : "直线"}`;
    body = batchSelectField("curved", "形状", [["0", "直线"], ["1", "曲线"]], curved);
  } else if (id === "text") {
    note = "多段文字改成同一句话时会再确认。";
    const text = sharedString(texts.map((label) => label.text || ""));
    now = nowText(text);
    body = batchTextField("text", "文字", text);
  } else if (id === "size") {
    note = "屏幕上的文字大小，不随地图比例变化。";
    now = nowNumber(texts.map((label) => label.size || 14), "像素");
    body = `${batchModes([["set", "设为"], ["delta", "增减"]])}${batchNumberField("value", "字号", "像素", "1", sharedNumber(texts.map((label) => label.size || 14)))}`;
  } else if (id === "name") {
    note = "多个区域改成同一个名称时会再确认。";
    const name = sharedString(regions.map((region) => region.name || ""));
    now = nowText(name);
    body = batchTextField("name", "名称", name);
  } else if (id === "w" || id === "h") {
    note = "宽朝 +X，高朝 +Y。增减是在现有尺寸上加上这个数。";
    now = nowNumber(regions.map((region) => region[id] || 0), "米");
    body = `${batchModes([["set", "设为"], ["delta", "增减"]])}${batchNumberField("value", id === "w" ? "宽" : "高", "米", "0.01", sharedNumber(regions.map((region) => region[id] || 0)))}`;
  }
  return `<div class="map-batch-body"><p class="map-batch-title">${esc(BATCH_TITLES[id] || "修改")}</p><p class="map-batch-note">${esc(note)}</p>${batchNow(now)}${body}<p id="mapBatchError" class="map-batch-error" hidden></p></div><div class="map-batch-actions"><button type="button" data-batch-cancel>取消</button><button type="submit">应用到 ${esc(batchTargetPhrase(id))}</button></div>`;
}

function openMapBatch(id) {
  const kind = batchKind();
  if (!kind || !batchIds().includes(id)) {
    return;
  }
  mapBatchId = id;
  const form = document.querySelector("#mapBatch");
  form.innerHTML = batchFormHTML(id);
  document.querySelector("#mapContext").hidden = true;
  placeMapPopup(form, mapPopupAt.x, mapPopupAt.y);
  const focus = form.querySelector("input, select");
  if (focus) {
    focus.focus();
    if (focus.select) {
      focus.select();
    }
  }
}

function setBatchError(text) {
  const el = document.querySelector("#mapBatchError");
  if (!el) {
    return;
  }
  el.hidden = !text;
  el.textContent = text || "";
}

function batchInput(name) {
  const form = document.querySelector("#mapBatch");
  const field = form && form.elements.namedItem(name);
  return field ? String(field.value).trim() : "";
}

function batchChoice() {
  const picked = document.querySelector("#mapBatch input[name='mode']:checked");
  return picked ? picked.value : "move";
}

function readBatchNumber(name) {
  const raw = batchInput(name);
  if (raw === "") {
    return { empty: true };
  }
  const value = Number(raw);
  if (!Number.isFinite(value)) {
    return { bad: true };
  }
  return { value };
}

function readPair(primary, secondary) {
  const a = readBatchNumber(primary);
  const b = readBatchNumber(secondary);
  if (a.bad || b.bad) {
    return { error: "请填写数字" };
  }
  return { x: a.empty ? 0 : a.value, y: b.empty ? 0 : b.value, xEmpty: a.empty, yEmpty: b.empty };
}

function validateBatch(id) {
  if (id === "theta") {
    return readBatchThetas().error || "";
  }
  if (id === "move" || id === "nudge") {
    if (id === "move" && nodesOnlyMove() && batchChoice() === "place") {
      const x = readBatchNumber("x");
      const y = readBatchNumber("y");
      if (x.empty || y.empty) {
        return "请填写 X 和 Y";
      }
      if (x.bad || y.bad) {
        return "坐标要是数字";
      }
      return "";
    }
    const pair = readPair("dx", "dy");
    if (pair.error) {
      return pair.error;
    }
    if (pair.xEmpty && pair.yEmpty) {
      return "请填写位移";
    }
    if (!pair.x && !pair.y) {
      return "位移是 0，位置不会变";
    }
    return "";
  }
  if (id === "text") {
    return "";
  }
  if (id === "name") {
    return "";
  }
  if (["role", "spin", "spin_dir", "slot_kind", "direction", "storage", "curved"].includes(id)) {
    return batchInput(id) ? "" : "请先选择一个值";
  }
  if (id === "slot_size") {
    const length = readBatchNumber("length");
    const width = readBatchNumber("width");
    const specs = [length, width].filter((item) => !item.empty);
    const heightMode = batchInput("heightMode") || "none";
    if (specs.some((item) => item.bad)) {
      return "尺寸要是数字";
    }
    if (batchChoice() === "set" && specs.some((item) => item.value < 0)) {
      return "尺寸不能为负";
    }
    if (heightMode === "layer") {
      const layer = readBatchNumber("layer");
      const height = readBatchNumber("height");
      if (layer.empty || layer.bad || layer.value < 1 || Math.floor(layer.value) !== layer.value) {
        return "层要从 1 开始，填整数";
      }
      if (height.empty || height.bad) {
        return "请填写这一层的高";
      }
      if ((batchInput("heightWrite") || "set") !== "delta" && height.value < 0) {
        return "高度不能为负";
      }
      if (!selectedNodes().some((node) => node.role === "storage" && slotsAt(node).length >= layer.value)) {
        return "没有这一层";
      }
    } else if (heightMode === "pitch") {
      const pitch = readBatchNumber("pitch");
      if (pitch.empty || pitch.bad) {
        return "请填写层距";
      }
      if (pitch.value < 0) {
        return "层距不能为负";
      }
      if (!layeredSlots().length) {
        return "这些库位没有层，层距不会写入";
      }
    } else if (!specs.length) {
      return "请填写长或宽，或选择怎么改高";
    } else if (!slotSizeValues("length").length) {
      return "这些库位没有层，长和宽不会写入";
    }
    return "";
  }
  if (id === "slot_align") {
    if (!layeredSlots().length) {
      return "这些库位没有层，对齐不会写入";
    }
    return batchInput("slot_align") === "left" || batchInput("slot_align") === "right" ? "" : "请先选择对齐";
  }
  if (id === "slot_carrier") {
    if (!layeredSlots().length) {
      return "这些库位没有层，载具类型不会写入";
    }
    return batchInput("slot_carrier") === "__mixed__" ? "请先选择载具" : "";
  }
  if (id === "slot_control") {
    if (!layeredSlots().length) {
      return "这些库位没有层，控制参数不会写入";
    }
    const raw = batchInput("control");
    if (!raw) {
      return "请贴 JSON 对象";
    }
    try {
      const parsed = JSON.parse(raw);
      if (!parsed || Array.isArray(parsed) || typeof parsed !== "object") {
        return "控制参数须是 JSON 对象";
      }
    } catch (error) {
      return "控制参数须是 JSON 对象";
    }
    return "";
  }
  if (id === "slot_add" || id === "slot_allow") {
    return "";
  }
  if (id === "slot_ground") {
    return selectedNodes().some((node) => node.role === "storage" && slotsAt(node).length) ? "" : "这些库位已经是地面库位";
  }
  if (id === "slot_names") {
    if (!batchInput("format")) {
      return "请填写名称格式";
    }
    return layeredSlots().length ? "" : "这些库位没有层，名称不会改";
  }
  const number = readBatchNumber("value");
  if (number.empty) {
    return "请填写数值";
  }
  if (number.bad) {
    return "请填写数字";
  }
  if (id === "max_speed" && number.value < 0) {
    return "限速不能为负。0 表示不限制";
  }
  if ((id === "left" || id === "right") && batchChoice() === "set" && number.value < 0) {
    return "路宽不能为负";
  }
  if (id === "size" && batchChoice() === "set" && number.value < 8) {
    return "字号至少为 8";
  }
  if ((id === "w" || id === "h") && batchChoice() === "set" && number.value <= 0) {
    return "宽和高要大于 0";
  }
  if ((id === "w" || id === "h") && batchChoice() === "delta") {
    const bad = selectedRegions().some((region) => (region[id] || 0) + number.value <= 0);
    if (bad) {
      return "有的区域尺寸会变成 0 或负数";
    }
  }
  if (id === "size" && batchChoice() === "delta") {
    const bad = selectedTexts().some((label) => (label.size || 14) + number.value < 8);
    if (bad) {
      return "有的字号会小于 8";
    }
  }
  return "";
}

function confirmBatch(id, kind) {
  if (id === "move" && nodesOnlyMove() && batchChoice() === "place" && kind.count > 1) {
    return `这 ${kind.count} 个点会移到同一个坐标，叠在一起。继续？`;
  }
  if (id === "role" && batchInput("role") !== "storage") {
    const leaving = selectedNodes().filter((node) => node.role === "storage").length;
    if (leaving) {
      return `其中 ${leaving} 个是库位，改角色会去掉库位外形。继续？`;
    }
  }
  if (id === "text" && kind.count > 1) {
    return `这 ${kind.count} 段文字会改成同一句话。继续？`;
  }
  if (id === "name" && kind.count > 1) {
    return `这 ${kind.count} 个区域会改成同一个名称。继续？`;
  }
  if (id === "slot_names") {
    const count = selectedNodes().filter((node) => node.role === "storage" && slotsAt(node).length).length;
    return `这 ${count} 个库位已有层的名称会按格式重写。继续？`;
  }
  if (id === "slot_ground") {
    const count = selectedNodes().filter((node) => node.role === "storage" && slotsAt(node).length).length;
    return `这 ${count} 个库位会去掉全部层，变成地面库位。继续？`;
  }
  if (id === "slot_control" && batchInput("controlMode") !== "empty") {
    return "会覆盖每一层已有的控制参数。继续？";
  }
  if (id === "slot_allow" && ![...document.querySelectorAll("#mapBatch input[name='slot_allow']:checked")].length) {
    const limited = selectedNodes().some((node) => node.role === "storage" && allowedCarriers(node).length);
    if (limited) {
      return "都不勾选会取消载具限制。继续？";
    }
  }
  return "";
}

function sameNumber(current, next) {
  return Math.abs((Number(current) || 0) - next) < 1e-9;
}

function commitBatch(id) {
  const choice = batchChoice();
  if (id === "move" || id === "nudge") {
    return commitBatchMove(id, choice);
  }
  if (id === "theta") {
    const values = readBatchThetas().values || [];
    if (!values.length) {
      return false;
    }
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role === "storage") {
        const list = pointThetas(node);
        const same = list.length === values.length && list.every((value, index) => sameNumber(value, values[index]));
        if (!same) {
          node.thetas = values.slice();
          node.theta = values[0];
          changed = true;
        }
        return;
      }
      if (!sameNumber(node.theta, values[0])) {
        node.theta = values[0];
        changed = true;
      }
    });
    return changed;
  }
  if (id === "role") {
    const role = batchInput("role");
    let changed = false;
    selectedNodes().forEach((node) => {
      if ((node.role || "node") === role) {
        return;
      }
      node.role = role;
      changed = true;
      if (role === "storage") {
        node.spin = false;
        node.spin_dir = 0;
        if (!Array.isArray(node.thetas) || !node.thetas.length) {
          node.thetas = [node.theta || 0];
        }
        node.slot_kind = slotKindValue(node.slot_kind);
        node.theta = node.thetas[0] || 0;
      } else {
        dropSlots(node);
        node.thetas = [];
        node.slot_kind = "";
        node.carriers = [];
      }
    });
    return changed;
  }
  if (id === "spin") {
    const on = batchInput("spin") === "1";
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role === "storage") {
        return;
      }
      if (Boolean(node.spin) !== on || (!on && node.spin_dir)) {
        node.spin = on;
        if (!on) {
          node.spin_dir = 0;
        }
        changed = true;
      }
    });
    return changed;
  }
  if (id === "spin_dir") {
    const raw = Number(batchInput("spin_dir"));
    const dir = raw === 1 || raw === 2 ? raw : 0;
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role === "storage") {
        return;
      }
      if (!node.spin || Number(node.spin_dir) !== dir) {
        node.spin = true;
        node.spin_dir = dir;
        changed = true;
      }
    });
    return changed;
  }
  if (id === "slot_kind") {
    const profile = slotProfile(batchInput("slot_kind"));
    if (!profile) {
      return false;
    }
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage" || slotTypeID(node) === profile.id) {
        return;
      }
      node.slot_kind = profile.protocol;
      slotsAt(node).forEach((slot) => {
        slot.slot_type = profile.id;
        slot.kind = profile.protocol;
      });
      changed = true;
    });
    return changed;
  }
  if (id === "slot_size") {
    const specs = ["length", "width"].map((name) => ({ name, ...readBatchNumber(name) })).filter((item) => !item.empty && !item.bad);
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      const slots = slotsAt(node);
      slots.forEach((slot) => {
        specs.forEach((spec) => {
          const next = choice === "delta" ? Math.abs((Number(slot[spec.name]) || 0) + spec.value) : Math.abs(spec.value);
          if (!sameNumber(slot[spec.name], next)) {
            slot[spec.name] = next;
            changed = true;
          }
        });
      });
      const heightMode = batchInput("heightMode") || "none";
      if (heightMode === "layer") {
        const index = Math.floor(readBatchNumber("layer").value) - 1;
        const slot = slots[index];
        const height = readBatchNumber("height");
        if (slot && !height.empty && !height.bad) {
          const next = (batchInput("heightWrite") || "set") === "delta" ? Math.max(0, (Number(slot.height) || 0) + height.value) : Math.abs(height.value);
          if (!sameNumber(slot.height, next)) {
            slot.height = next;
            changed = true;
          }
        }
      } else if (heightMode === "pitch" && slots.length) {
        const pitch = readBatchNumber("pitch").value;
        slots.forEach((slot, index) => {
          if (!index) {
            return;
          }
          const next = (Number(slots[0].height) || 0) + index * pitch;
          if (!sameNumber(slot.height, next)) {
            slot.height = next;
            changed = true;
          }
        });
      }
    });
    return changed;
  }
  if (id === "slot_allow") {
    const next = [...document.querySelectorAll("#mapBatch input[name='slot_allow']:checked")].map((box) => box.value).filter((item) => carrierProfile(item));
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      const current = allowedCarriers(node);
      if (current.join("\n") === next.join("\n")) {
        return;
      }
      node.carriers = next.slice();
      changed = true;
    });
    return changed;
  }
  if (id === "slot_carrier") {
    const value = batchInput("slot_carrier");
    const carrier = value && value !== "__mixed__" && carrierProfile(value) ? carrierProfile(value).id : "";
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      slotsAt(node).forEach((slot) => {
        if ((slot.carrier || "") === carrier) {
          return;
        }
        slot.carrier = carrier;
        changed = true;
      });
    });
    return changed;
  }
  if (id === "slot_align") {
    const align = stackingAlignmentValue(batchInput("slot_align"));
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      slotsAt(node).forEach((slot) => {
        if (stackingAlignmentValue(slot.stacking_alignment) === align) {
          return;
        }
        slot.stacking_alignment = align;
        changed = true;
      });
    });
    return changed;
  }
  if (id === "slot_control") {
    const pretty = JSON.stringify(JSON.parse(batchInput("control")), null, 2);
    const onlyEmpty = batchInput("controlMode") !== "all";
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      slotsAt(node).forEach((slot) => {
        if (onlyEmpty && !slotControlIsEmpty(slot.control)) {
          return;
        }
        if ((slot.control || "{}") === pretty) {
          return;
        }
        slot.control = pretty;
        changed = true;
      });
    });
    return changed;
  }
  if (id === "slot_add") {
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      appendSlotLayer(node);
      changed = true;
    });
    return changed;
  }
  if (id === "slot_ground") {
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage" || !slotsAt(node).length) {
        return;
      }
      dropSlots(node);
      changed = true;
    });
    return changed;
  }
  if (id === "slot_names") {
    const format = batchInput("format") || defaultSlotNameFormat;
    try {
      localStorage.setItem("xmover-slot-name-format", format);
    } catch (error) {
      // 名称格式仍用于这一次重写。
    }
    let changed = false;
    selectedNodes().forEach((node) => {
      if (node.role !== "storage") {
        return;
      }
      slotsAt(node).forEach((slot, index) => {
        const name = suggestSlotName(node, index + 1, format);
        if ((slot.name || "") === name) {
          return;
        }
        slot.name = name;
        slot.level = index + 1;
        changed = true;
      });
    });
    return changed;
  }
  if (id === "direction") {
    const direction = batchInput("direction");
    let changed = false;
    selectedLines().forEach((line) => {
      if ((line.direction || "both") === direction) {
        return;
      }
      line.direction = direction;
      line.edge_ids = null;
      changed = true;
    });
    return changed;
  }
  if (id === "storage") {
    const on = batchInput("storage") === "1";
    let changed = false;
    selectedLines().forEach((line) => {
      if (Boolean(line.storage) === on) {
        return;
      }
      line.storage = on;
      changed = true;
    });
    return changed;
  }
  if (id === "max_speed") {
    const speed = Math.max(0, readBatchNumber("value").value);
    let changed = false;
    selectedLines().forEach((line) => {
      if (sameNumber(line.max_speed, speed)) {
        return;
      }
      line.max_speed = speed;
      changed = true;
    });
    return changed;
  }
  if (id === "left" || id === "right") {
    const value = readBatchNumber("value").value;
    let changed = false;
    selectedLines().forEach((line) => {
      const next = choice === "delta" ? Math.max(0, (Number(line[id]) || 0) + value) : Math.max(0, value);
      if (sameNumber(line[id], next)) {
        return;
      }
      line[id] = next;
      changed = true;
    });
    return changed;
  }
  if (id === "curved") {
    const curved = batchInput("curved") === "1";
    let changed = false;
    selectedLines().forEach((line) => {
      if (Boolean(line.curved) === curved) {
        return;
      }
      if (curved && !line.curved) {
        defaultCurveControls(line);
      }
      line.curved = curved;
      changed = true;
    });
    return changed;
  }
  if (id === "text") {
    const text = batchInput("text");
    let changed = false;
    selectedTexts().forEach((label) => {
      if ((label.text || "") === text) {
        return;
      }
      label.text = text;
      changed = true;
    });
    return changed;
  }
  if (id === "size") {
    const value = readBatchNumber("value").value;
    let changed = false;
    selectedTexts().forEach((label) => {
      const next = choice === "delta" ? Math.max(8, (label.size || 14) + value) : Math.max(8, value);
      if (sameNumber(label.size || 14, next)) {
        return;
      }
      label.size = next;
      changed = true;
    });
    return changed;
  }
  if (id === "name") {
    const name = batchInput("name") || "区域";
    let changed = false;
    selectedRegions().forEach((region) => {
      if ((region.name || "") === name) {
        return;
      }
      region.name = name;
      changed = true;
    });
    return changed;
  }
  if (id === "w" || id === "h") {
    const value = readBatchNumber("value").value;
    let changed = false;
    selectedRegions().forEach((region) => {
      const next = choice === "delta" ? (region[id] || 0) + value : value;
      if (sameNumber(region[id], next)) {
        return;
      }
      region[id] = next;
      changed = true;
    });
    return changed;
  }
  return false;
}

function commitBatchMove(id, choice) {
  if (id === "nudge") {
    const pair = readPair("dx", "dy");
    let changed = false;
    selectedLines().forEach((line) => {
      line.cx1 = (line.cx1 || 0) + pair.x;
      line.cy1 = (line.cy1 || 0) + pair.y;
      line.cx2 = (line.cx2 || 0) + pair.x;
      line.cy2 = (line.cy2 || 0) + pair.y;
      changed = true;
    });
    return changed;
  }
  if (choice === "place" && nodesOnlyMove()) {
    const x = readBatchNumber("x").value;
    const y = readBatchNumber("y").value;
    let changed = false;
    selectedNodes().forEach((node) => {
      if (sameNumber(node.x, x) && sameNumber(node.y, y)) {
        return;
      }
      moveMapNode(node, x, y);
      changed = true;
    });
    return changed;
  }
  const pair = readPair("dx", "dy");
  let changed = false;
  const moved = new Set();
  const shiftNode = (node) => {
    if (!node || moved.has(node.id)) {
      return;
    }
    moved.add(node.id);
    moveMapNode(node, node.x + pair.x, node.y + pair.y);
    changed = true;
  };
  selectedNodes().forEach(shiftNode);
  selectedLines().forEach((line) => {
    shiftNode(mapView.byId[line.start_id]);
    shiftNode(mapView.byId[line.end_id]);
    line.cx1 = (line.cx1 || 0) + pair.x;
    line.cy1 = (line.cy1 || 0) + pair.y;
    line.cx2 = (line.cx2 || 0) + pair.x;
    line.cy2 = (line.cy2 || 0) + pair.y;
    changed = true;
  });
  selectedTexts().forEach((label) => {
    label.x += pair.x;
    label.y += pair.y;
    changed = true;
  });
  selectedRegions().forEach((region) => {
    region.x += pair.x;
    region.y += pair.y;
    changed = true;
  });
  return changed;
}

function submitMapBatch() {
  const id = mapBatchId;
  const kind = batchKind();
  if (!id || !kind || !mapView || !mapEdit) {
    return;
  }
  const error = validateBatch(id);
  if (error) {
    setBatchError(error);
    return;
  }
  const ask = confirmBatch(id, kind);
  if (ask && !window.confirm(ask)) {
    return;
  }
  pushMapUndo();
  if (!commitBatch(id)) {
    mapEdit.undo.pop();
    setBatchError("没有需要修改的内容");
    return;
  }
  mapEdit.dirty = true;
  mapEdit.propsKey = "";
  clearMapFindings();
  closeMapMenus();
  finishMapEdit();
}

function renderMapProps() {
  const panel = document.querySelector(".map-props");
  const box = document.querySelector("#mapProps");
  if (!mapEdit || !mapView) {
    panel.hidden = true;
    return;
  }
  const key = [mapSelection.nodes, mapSelection.lines, mapSelection.texts, mapSelection.regions].map((bag) => [...bag].join(",")).join("|");
  panel.hidden = selectionCount() === 0;
  if (selectionCount() === 0) {
    mapEdit.propsKey = "";
    box.innerHTML = "";
    propTitle("属性");
    return;
  }
  if (mapEdit.propsKey === key) {
    return;
  }
  mapEdit.propsKey = key;
  const nodeId = selectedOne("node");
  const lineId = selectedOne("line");
  const textId = selectedOne("text");
  const regionId = selectedOne("region");
  if (nodeId) {
    const node = mapView.byId[nodeId];
    propTitle(`${MAP_LABELS[node.role] || "点"} · ${node.id}`);
    const heading = node.role === "storage"
      ? `${pointThetas(node).map((theta, thetaIndex, list) => `${propField(list.length > 1 ? `朝向 ${thetaIndex + 1}` : "朝向", "弧度", `<input data-prop="point_theta" data-index="${thetaIndex}" type="number" step="any" value="${theta}">`)}${list.length > 1 ? `<button type="button" class="prop-quiet" data-remove-theta="${thetaIndex}">删除朝向 ${thetaIndex + 1}</button>` : ""}`).join("")}<button type="button" data-add-theta>添加朝向</button>${propHint("车头对准库位的方向。0 为正东，逆时针增大。要从另一侧进叉，再添加一个朝向。")}`
      : `${propField("朝向", "弧度", `<input data-prop="theta" type="number" step="any" value="${node.theta || 0}">`, "车头方向。0 为正东（+X），逆时针增大。货叉在车尾。")}`;
    const kind = node.role === "storage" ? propFold("库位类型", "node-kind", `${propField("类型", "", `<select data-prop="slot_kind">${slotKindOptions(slotTypeID(node))}</select>`, esc(kindSizeNote(slotProfile(slotTypeID(node)), ["width", "depth", "height"])))}
      ${propHint("新增时写入长和宽。第一层高度为 0，往上每加一层，在上一层高度上累加类型的高。写入后仍可改。")}`) : "";
    const allowed = node.role === "storage" ? propFold("可存放载具", "node-carriers", carrierAllowField(node)) : "";
    const slotFields = node.role === "storage" ? propFold("库位外形", "node-slot", renderSlotStack(node)) : "";
    box.innerHTML = `${propFold("位置", "node-place", `${propField("点号", "", `<input data-prop="id" value="${esc(node.id)}" readonly>`, "唯一编号，不能在这里修改。")}
      <div class="prop-row">
        ${propField("X", "米", `<input data-prop="x" type="number" step="0.01" value="${node.x}">`)}
        ${propField("Y", "米", `<input data-prop="y" type="number" step="0.01" value="${node.y}">`)}
      </div>
      ${heading}`)}
      ${propFold("角色", "node-role", `<div class="role-menu">${MAP_ROLES.map((role) => `<button type="button" class="role-option ${node.role === role ? "on" : ""}" data-role="${role}">${ROLE_MARKS[role] || ""}<span>${MAP_LABELS[role] || role}</span></button>`).join("")}</div>
      ${propHint("路径点只用于行驶。库位用于取卸。充电、休息和门是专用停靠点。边界点只作范围标记。改成其他角色会去掉库位外形。地面库位没有层时也会画出虚线库位框。")}`)}
      ${node.role === "charge" ? propFold("休息", "node-standby", `<label class="prop-check"><input data-prop="allow_standby" type="checkbox" ${node.allow_standby !== false ? "checked" : ""}>允许车辆在这个充电点休息</label>
      ${propHint("勾选后，空闲车辆和卸货结束后可以停在这里。不勾选则只用于充电，空闲车辆不会来这里休息。")}`) : ""}
      ${node.role === "storage" ? "" : propFold("原地自旋", "node-spin", `<label class="prop-check"><input data-prop="spin" type="checkbox" ${node.spin ? "checked" : ""}>允许在这个点原地自旋</label>
      ${propField("自旋方向", "", `<select data-prop="spin_dir" ${node.spin ? "" : "disabled"}>
        <option value="0" ${Number(node.spin_dir) === 1 || Number(node.spin_dir) === 2 ? "" : "selected"}>自动，往转角小的一侧</option>
        <option value="1" ${Number(node.spin_dir) === 1 ? "selected" : ""}>顺时针</option>
        <option value="2" ${Number(node.spin_dir) === 2 ? "selected" : ""}>逆时针</option>
      </select>`)}
      ${propHint("只有勾选的点才会在需要改朝向时原地转。线路中间不会转，库位也不能转。")}`)}
      ${kind}
      ${allowed}
      ${slotFields}
      ${renderActions(node.actions, "车到达这个点后执行。")}`;
    return;
  }
  if (lineId) {
    const line = mapView.lines.find((item) => item.id === lineId);
    propTitle(`线路 · ${line.id}`);
    box.innerHTML = `${propFold("端点", "line-ends", `${propField("线号", "", `<input data-prop="id" value="${esc(line.id)}" readonly>`, "由起点和终点编号组成，不能在这里修改。")}
      <div class="prop-row">
        ${propField("起点", "", `<input value="${esc(line.start_id)}" readonly>`)}
        ${propField("终点", "", `<input value="${esc(line.end_id)}" readonly>`)}
      </div>`)}
      ${propFold("行驶", "line-traffic", `${propField("方向", "", `<select data-prop="direction">
        <option value="forward" ${(line.direction || "both") === "forward" ? "selected" : ""}>只能从起点到终点</option>
        <option value="backward" ${line.direction === "backward" ? "selected" : ""}>只能从终点到起点</option>
        <option value="both" ${(line.direction || "both") === "both" ? "selected" : ""}>双向</option>
      </select>`)}
      <label class="prop-check"><input data-prop="storage" type="checkbox" ${line.storage ? "checked" : ""}>库区线路</label>
      ${propHint("库区线路用于进库取卸：车倒车进入，货叉朝前。原地自旋只发生在进线之前、并且允许自旋的点上。")}
      ${propField("边号", "", `<input data-prop="edges" value="${esc(lineEdgeLabels(line))}" readonly>`, "按行驶方向生成的有向边，下发订单时使用。")}
      <div class="prop-row">
        ${propField("限速", "米/秒", `<input data-prop="max_speed" type="number" min="0" step="0.1" value="${line.max_speed || 0}">`, "0 表示不限制。")}
        ${propField("长度", "米", `<input data-prop="length" value="${lineArcLength(line).toFixed(3)}" readonly>`, "按当前线形计算。")}
      </div>`)}
      ${propFold("路宽", "line-width", `<div class="prop-row">
        ${propField("左侧", "米", `<input data-prop="left" type="number" step="0.1" value="${line.left || 0}">`)}
        ${propField("右侧", "米", `<input data-prop="right" type="number" step="0.1" value="${line.right || 0}">`)}
      </div>
      ${propHint("从起点看向终点，中心线两侧可以走的宽度。")}`)}
      ${propFold("线形", "line-curve", `${propField("形状", "", `<select data-prop="curved"><option value="0" ${line.curved ? "" : "selected"}>直线</option><option value="1" ${line.curved ? "selected" : ""}>曲线</option></select>`)}
      ${propHint("曲线用下面两个控制点弯曲。直线不使用控制点。")}
      <div class="prop-row">
        ${propField("控制点 1 X", "米", `<input data-prop="cx1" type="number" step="0.01" value="${line.cx1 || 0}">`)}
        ${propField("控制点 1 Y", "米", `<input data-prop="cy1" type="number" step="0.01" value="${line.cy1 || 0}">`)}
      </div>
      <div class="prop-row">
        ${propField("控制点 2 X", "米", `<input data-prop="cx2" type="number" step="0.01" value="${line.cx2 || 0}">`)}
        ${propField("控制点 2 Y", "米", `<input data-prop="cy2" type="number" step="0.01" value="${line.cy2 || 0}">`)}
      </div>`)}
      ${renderActions(line.actions, "车走完这条线后执行。")}`;
    return;
  }
  if (textId) {
    const label = mapView.texts.find((item) => item.id === textId);
    propTitle("文字");
    box.innerHTML = `${propFold("内容", "text-body", `${propField("文字", "", `<input data-prop="text" value="${esc(label.text)}">`, "显示在地图上的标注。")}
      ${propField("字号", "像素", `<input data-prop="size" type="number" min="8" step="1" value="${label.size || 14}">`, "屏幕上的文字大小，不随地图比例变化。")}`)}
      ${propFold("位置", "text-place", `<div class="prop-row">
        ${propField("X", "米", `<input data-prop="x" type="number" step="0.01" value="${label.x}">`)}
        ${propField("Y", "米", `<input data-prop="y" type="number" step="0.01" value="${label.y}">`)}
      </div>
      ${propHint("文字从这里起笔，向右书写。")}`)}`;
    return;
  }
  if (regionId) {
    const region = mapView.regions.find((item) => item.id === regionId);
    propTitle(`区域${region.name ? ` · ${region.name}` : ""}`);
    box.innerHTML = `${propFold("名称", "region-name", propField("名称", "", `<input data-prop="name" value="${esc(region.name || "")}">`, "画在区域角上的名字。"))}
      ${propFold("范围", "region-box", `<div class="prop-row">
        ${propField("X", "米", `<input data-prop="x" type="number" step="0.01" value="${region.x}">`)}
        ${propField("Y", "米", `<input data-prop="y" type="number" step="0.01" value="${region.y}">`)}
      </div>
      <div class="prop-row">
        ${propField("宽", "米", `<input data-prop="w" type="number" step="0.01" value="${region.w}">`)}
        ${propField("高", "米", `<input data-prop="h" type="number" step="0.01" value="${region.h}">`)}
      </div>
      ${propHint("X、Y 是较小坐标的那个角。宽朝 +X，高朝 +Y。")}`)}`;
    return;
  }
  propTitle(`已选 ${selectionCount()} 项`);
  box.innerHTML = propHint("在地图上单击右键修改。多种元素可以一起选，相同的操作会一起改。");
}

function applyMapProp(input) {
  const prop = input.dataset.prop;
  if (!prop || prop === "id" || !mapView) {
    return;
  }
  const nodeId = selectedOne("node");
  const lineId = selectedOne("line");
  const textId = selectedOne("text");
  const regionId = selectedOne("region");
  pushMapUndo();
  if (nodeId) {
    const node = mapView.byId[nodeId];
    if (prop === "x" || prop === "y") {
      const x = prop === "x" ? Number(input.value) : node.x;
      const y = prop === "y" ? Number(input.value) : node.y;
      if (!Number.isFinite(x) || !Number.isFinite(y)) {
        mapEdit.undo.pop();
        return;
      }
      moveMapNode(node, x, y);
    } else if (prop === "theta") {
      const theta = Number(input.value);
      if (!Number.isFinite(theta)) {
        mapEdit.undo.pop();
        return;
      }
      node.theta = theta;
    } else if (prop === "allow_standby") {
      node.allow_standby = Boolean(input.checked);
      mapEdit.propsKey = "";
    } else if (prop === "spin") {
      node.spin = Boolean(input.checked);
      if (!node.spin) {
        node.spin_dir = 0;
      }
      mapEdit.propsKey = "";
    } else if (prop === "spin_dir") {
      const dir = Number(input.value);
      node.spin_dir = dir === 1 || dir === 2 ? dir : 0;
    } else if (prop === "slot_name") {
      editedSlot(node, input).name = input.value.trim();
      mapEdit.openSlot = Number(input.dataset.slot);
      mapEdit.propsKey = "";
    } else if (prop === "slot_length" || prop === "slot_width" || prop === "slot_height") {
      const slot = editedSlot(node, input);
      const value = Number(input.value);
      if (!Number.isFinite(value)) {
        mapEdit.undo.pop();
        return;
      }
      if (prop === "slot_length") {
        slot.length = Math.abs(value);
      } else if (prop === "slot_width") {
        slot.width = Math.abs(value);
      } else {
        slot.height = Math.abs(value);
      }
    } else if (prop === "point_theta") {
      const value = Number(input.value);
      const thetas = pointThetas(node).slice();
      const index = Number(input.dataset.index);
      if (!Number.isFinite(value) || index < 0 || index >= thetas.length) {
        mapEdit.undo.pop();
        return;
      }
      thetas[index] = value;
      node.thetas = thetas;
      node.theta = thetas[0];
    } else if (prop === "slot_kind") {
      const profile = slotProfile(input.value);
      if (!profile) {
        mapEdit.undo.pop();
        return;
      }
      node.slot_kind = profile.protocol;
      slotsAt(node).forEach((slot) => {
        slot.slot_type = profile.id;
        slot.kind = profile.protocol;
      });
      mapEdit.propsKey = "";
    } else if (prop === "slot_allow") {
      node.carriers = [...document.querySelectorAll("#mapProps [data-prop='slot_allow']:checked")].map((box) => box.dataset.carrier).filter((id) => carrierProfile(id));
      mapEdit.carrierMenuOpen = true;
      mapEdit.propsKey = "";
    } else if (prop === "slot_carrier") {
      const slot = editedSlot(node, input);
      const profile = carrierProfile(input.value);
      slot.carrier = profile ? profile.id : "";
      mapEdit.openSlot = Number(input.dataset.slot);
      mapEdit.propsKey = "";
    } else if (prop === "slot_align") {
      const slot = editedSlot(node, input);
      slot.stacking_alignment = stackingAlignmentValue(input.value);
      mapEdit.openSlot = Number(input.dataset.slot);
    } else if (prop === "slot_params" || prop === "slot_control") {
      const slot = editedSlot(node, input);
      const control = prop === "slot_control";
      let pretty = "{}";
      const raw = input.value.trim();
      if (raw) {
        try {
          const parsed = JSON.parse(raw);
          if (control && (!parsed || Array.isArray(parsed) || typeof parsed !== "object")) {
            throw new Error("object");
          }
          pretty = JSON.stringify(parsed, null, 2);
        } catch (error) {
          mapEdit.undo.pop();
          input.value = (control ? slot.control : slot.params) || "{}";
          showNotice(control ? "控制参数须是 JSON 对象" : "库位参数不是合法的 JSON", false);
          return;
        }
      }
      if (control) {
        slot.control = pretty;
      } else {
        slot.params = pretty;
      }
      input.value = pretty;
    } else if (prop === "role") {
      node.role = input.value;
      if (input.value === "charge" && node.allow_standby === undefined) {
        node.allow_standby = true;
      }
      if (input.value === "storage") {
        node.spin = false;
        node.spin_dir = 0;
        if (!Array.isArray(node.thetas) || !node.thetas.length) {
          node.thetas = [node.theta || 0];
        }
        node.slot_kind = slotKindValue(node.slot_kind);
        node.theta = node.thetas[0] || 0;
      } else {
        dropSlots(node);
        node.thetas = [];
        node.slot_kind = "";
        node.carriers = [];
      }
      mapEdit.propsKey = "";
    }
  } else if (lineId) {
    const line = mapView.lines.find((item) => item.id === lineId);
    if (prop === "direction") {
      line.direction = input.value;
      line.edge_ids = null;
    } else if (prop === "storage") {
      line.storage = Boolean(input.checked);
      mapEdit.propsKey = "";
    } else if (prop === "edges" || prop === "length") {
      mapEdit.undo.pop();
      return;
    } else if (prop === "curved") {
      const want = input.value === "1";
      if (want && !line.curved) {
        defaultCurveControls(line);
      }
      line.curved = want;
    } else {
      line[prop] = Number(input.value);
    }
  } else if (textId) {
    const label = mapView.texts.find((item) => item.id === textId);
    label[prop] = prop === "text" ? input.value : Number(input.value);
  } else if (regionId) {
    const region = mapView.regions.find((item) => item.id === regionId);
    if (prop === "name") {
      region.name = input.value || "区域";
    } else {
      region[prop] = Number(input.value);
      if ((prop === "w" || prop === "h") && region[prop] < 0) {
        region[prop] = Math.abs(region[prop]);
      }
    }
  }
  mapEdit.dirty = true;
  clearMapFindings();
  rebuildMapIndex();
  drawMap();
  refreshMapEdit();
  if (lineId) {
    const line = mapView.lines.find((item) => item.id === lineId);
    if (line) {
      syncLineFields(line);
    }
  }
}

function geometryNode(node) {
  return {
    id: node.id,
    x: node.x,
    y: node.y,
    theta: node.role === "storage" ? (pointThetas(node)[0] || 0) : (node.theta || 0),
    thetas: node.role === "storage" ? pointThetas(node) : [],
    slot_kind: node.role === "storage" ? slotKindValue(node.slot_kind) : "",
    carriers: node.role === "storage" ? allowedCarriers(node) : [],
    role: node.role || "node",
    spin: node.role !== "storage" && Boolean(node.spin),
    spin_dir: node.role !== "storage" && node.spin ? (Number(node.spin_dir) || 0) : 0,
    ...(node.role === "charge" ? { allow_standby: node.allow_standby !== false } : {}),
    actions: node.actions || [],
  };
}

function mapDocument() {
  return Object.assign({ mapId: mapEdit.mapId }, mapGeometryPayload());
}

function importedSlot(raw) {
  if (Array.isArray(raw)) {
    return {
      x: Number(raw[0]) || 0,
      y: Number(raw[1]) || 0,
      name: String(raw[2] || ""),
      length: Number(raw[3]) || 0,
      width: Number(raw[4]) || 0,
      height: Number(raw[5]) || 0,
      params: raw[6] || "{}",
      level: Number(raw[7]) || 1,
      stacking_alignment: stackingAlignmentValue(raw[8]),
      control: raw[9] || "{}",
    };
  }
  return {
    x: Number(raw.x) || 0,
    y: Number(raw.y) || 0,
    name: String(raw.name || ""),
    length: Number(raw.length) || 0,
    width: Number(raw.width) || 0,
    height: Number(raw.height) || 0,
    params: raw.params || "{}",
    level: Number(raw.level) || 1,
    kind: raw.kind || raw.slot_type || "",
    slot_type: raw.slot_type || raw.kind || "",
    carrier: raw.carrier || "",
    stacking_alignment: stackingAlignmentValue(raw.stacking_alignment),
    control: raw.control || "{}",
    theta: raw.theta,
    thetas: raw.thetas,
  };
}

function importedLine(raw, used) {
  const start = String(raw.start_id != null ? raw.start_id : raw.start || "").trim();
  const end = String(raw.end_id != null ? raw.end_id : raw.end || "").trim();
  if (!start || !end) {
    throw new Error("线路缺少起终点");
  }
  let id = String(raw.id || `${start}_${end}`).trim();
  let n = 2;
  while (used.has(id)) {
    id = `${start}_${end}_${n}`;
    n += 1;
  }
  used.add(id);
  const curve = Array.isArray(raw.curve) ? raw.curve : null;
  const curved = raw.curved != null ? Boolean(raw.curved) : !!(curve && curve.length >= 4);
  return {
    id,
    start_id: start,
    end_id: end,
    left: Number(raw.left != null ? raw.left : raw.leftWidth) || 0,
    right: Number(raw.right != null ? raw.right : raw.rightWidth) || 0,
    max_speed: Number(raw.max_speed != null ? raw.max_speed : raw.maxSpeed) || 0,
    curved,
    cx1: Number(curved ? (curve ? curve[0] : raw.cx1) : 0) || 0,
    cy1: Number(curved ? (curve ? curve[1] : raw.cy1) : 0) || 0,
    cx2: Number(curved ? (curve ? curve[2] : raw.cx2) : 0) || 0,
    cy2: Number(curved ? (curve ? curve[3] : raw.cy2) : 0) || 0,
    direction: raw.direction || "both",
    storage: Boolean(raw.storage),
    actions: Array.isArray(raw.actions) ? raw.actions : [],
  };
}

function normalizeImportedGeometry(raw) {
  if (!raw || typeof raw !== "object") {
    throw new Error("不是地图 JSON");
  }
  const nodes = Array.isArray(raw.nodes) ? raw.nodes : [];
  if (!nodes.length) {
    throw new Error("地图没有节点");
  }
  const seen = new Set();
  const mappedNodes = nodes.map((node) => {
    const id = String(node.id || "").trim();
    if (!id || seen.has(id)) {
      throw new Error("节点编号无效或重复");
    }
    seen.add(id);
    const role = MAP_ROLES.includes(node.role) ? node.role : (node.role === "charger" ? "charge" : "node");
    return {
      id,
      x: Number(node.x) || 0,
      y: Number(node.y) || 0,
      theta: Number(node.theta) || 0,
      thetas: Array.isArray(node.thetas) ? node.thetas.map(Number).filter(Number.isFinite) : [],
      slot_kind: node.slot_kind || "",
      carriers: Array.isArray(node.carriers) ? node.carriers : [],
      role,
      spin: Boolean(node.spin) && role !== "storage",
      spin_dir: role === "storage" ? 0 : (Number(node.spin_dir) || 0),
      ...(role === "charge" ? { allow_standby: node.allow_standby !== false } : {}),
      actions: Array.isArray(node.actions) ? node.actions : [],
    };
  });
  const usedLines = new Set();
  const lines = (Array.isArray(raw.lines) ? raw.lines : []).map((line) => importedLine(line, usedLines));
  lines.forEach((line) => {
    if (!seen.has(line.start_id) || !seen.has(line.end_id)) {
      throw new Error(`线路 ${line.id} 的端点不存在`);
    }
  });
  const labels = (Array.isArray(raw.labels) ? raw.labels : Array.isArray(raw.texts) ? raw.texts : []).map((label, index) => ({
    id: String(label.id || `t${index + 1}`),
    x: Number(label.x) || 0,
    y: Number(label.y) || 0,
    text: String(label.text || ""),
    size: Number(label.size) || 14,
  })).filter((label) => label.text);
  const regions = (Array.isArray(raw.regions) ? raw.regions : []).map((region, index) => ({
    id: String(region.id || `r${index + 1}`),
    name: String(region.name || "区域"),
    x: Number(region.x) || 0,
    y: Number(region.y) || 0,
    w: Math.abs(Number(region.w) || 0),
    h: Math.abs(Number(region.h) || 0),
  })).filter((region) => region.w > 0 && region.h > 0);
  return {
    nodes: mappedNodes,
    lines,
    slots: (Array.isArray(raw.slots) ? raw.slots : []).map(importedSlot),
    labels,
    regions,
  };
}

function applyImportedGeometry(geom) {
  pushMapUndo();
  mapView.nodes = geom.nodes;
  mapView.lines = geom.lines;
  mapView.slots = geom.slots;
  mapView.texts = geom.labels;
  mapView.regions = geom.regions;
  mapEdit.dirty = true;
  mapEdit.propsKey = "";
  mapEdit.anchor = null;
  clearMapFindings();
  clearMapSelection();
  adoptStations();
  finishMapEdit();
  mapFit();
}

function importMapFile(file) {
  if (!mapView || !mapEdit || !file) {
    setMapFileNote("没有可导入的地图", false);
    return;
  }
  file.slice(0, 8192).text().then((head) => {
    if (!isSiteMapHead(head)) {
      readEditorMapFile(file);
      return;
    }
    const scenarioId = mapEdit.scenarioId;
    const mapId = mapEdit.mapId;
    run(async () => {
      setMapFileNote("正在导入现场地图…", true);
      const stats = await importSiteMapFile(file, scenarioId, mapId, file.name, "");
      const openId = importedMapID(stats, mapId);
      if (!mapEdit || (openId === mapId && mapEdit.mapId !== mapId)) {
        return;
      }
      if (openId !== mapId) {
        await openMapEditor(scenarioId, openId);
        setMapFileNote(siteMapNotice(stats), true);
        return;
      }
      mapEdit.dirty = false;
      showMap(await api("GET", `${mapPath(scenarioId, mapId)}/geometry`));
      setMapFileNote(siteMapNotice(stats), true);
    });
  }).catch(() => setMapFileNote("导入失败：无法读取文件", false));
}

function readEditorMapFile(file) {
  const reader = new FileReader();
  reader.onload = () => {
    try {
      const raw = JSON.parse(String(reader.result || ""));
      const geom = normalizeImportedGeometry(raw);
      applyImportedGeometry(geom);
      setMapFileNote(`已导入 ${file.name}，${geom.nodes.length} 个点、${geom.lines.length} 条线（未保存）`, true);
    } catch (error) {
      setMapFileNote(`导入失败：${error.message || "未知错误"}`, false);
    }
  };
  reader.onerror = () => setMapFileNote("导入失败：无法读取文件", false);
  reader.readAsText(file);
}

function setMapFileNote(message, ok) {
  const note = document.querySelector("#mapFileNote");
  if (!message) {
    note.hidden = true;
    note.textContent = "";
    note.classList.remove("ok", "bad");
    return;
  }
  note.hidden = false;
  note.textContent = message;
  note.classList.toggle("ok", Boolean(ok));
  note.classList.toggle("bad", !ok);
  note.scrollIntoView({ block: "nearest" });
}

function exportMap() {
  if (!mapView || !mapEdit) {
    setMapFileNote("没有可导出的地图", false);
    return;
  }
  const name = `${mapEdit.mapId || "map"}-edit.json`;
  const text = JSON.stringify(mapDocument(), null, 2);
  try {
    const blob = new Blob([text], { type: "application/json" });
    const link = document.createElement("a");
    const url = URL.createObjectURL(blob);
    link.href = url;
    link.download = name;
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1500);
    const nodes = mapView.nodes.length;
    const lines = mapView.lines.length;
    setMapFileNote(`已导出 ${name}，${nodes} 个点、${lines} 条线`, true);
  } catch (error) {
    setMapFileNote(`导出失败：${error.message || "未知错误"}`, false);
  }
}

async function closeMapPreview() {
  if (mapEdit && mapEdit.dirty && !confirm("地图还没保存，关闭？")) {
    return;
  }
  if (mapSaving) {
    try {
      await mapSaving;
    } catch (error) {
      // keep closing even if the in-flight save failed
    }
  }
  mapPreview.close();
}

function openMapMeta(scenarioId, mapId) {
  const detail = scenarioDetails[scenarioId];
  const item = detail && (detail.maps || []).find((map) => map.map_id === mapId);
  if (!item) {
    showNotice("地图不存在", false);
    return;
  }
  mapEditDialog.dataset.scenario = scenarioId;
  mapEditDialog.dataset.map = mapId;
  document.querySelector("#mapEditName").textContent = `${scenarioId} / ${mapId}`;
  document.querySelector("#mapEditFile").value = item.file || "";
  document.querySelector("#mapEditDescription").value = item.description || "";
  mapEditDialog.showModal();
}

function stopMapAutosave() {
  if (mapSaveTimer) {
    clearInterval(mapSaveTimer);
    mapSaveTimer = null;
  }
}

function startMapAutosave() {
  stopMapAutosave();
  mapSaveTimer = setInterval(() => {
    if (busy || mapSaving || !mapPreview.open || !mapEdit || !mapEdit.dirty) {
      return;
    }
    saveMapGeometry(false).then((saved) => {
      if (saved && mapEdit) {
        mapEdit.autoNote = "已自动保存";
        refreshMapEdit();
        setMapFileNote("已自动保存", true);
      }
    }).catch((error) => {
      if (mapEdit) {
        mapEdit.autoNote = "自动保存失败";
        refreshMapEdit();
      }
      setMapFileNote(`自动保存失败：${error.message || "未知错误"}`, false);
    });
  }, 15000);
}

function mapGeometryPayload() {
  return {
    nodes: mapView.nodes.map(geometryNode),
    lines: mapView.lines.map((line) => ({
      id: line.id,
      start_id: line.start_id,
      end_id: line.end_id,
      left: line.left || 0,
      right: line.right || 0,
      max_speed: line.max_speed || 0,
      curved: !!line.curved,
      cx1: line.cx1 || 0,
      cy1: line.cy1 || 0,
      cx2: line.cx2 || 0,
      cy2: line.cy2 || 0,
      direction: line.direction || "both",
      storage: !!line.storage,
      actions: line.actions || [],
    })),
    slots: mapView.slots || [],
    labels: mapView.texts || [],
    regions: mapView.regions || [],
  };
}

async function saveMapGeometry(force) {
  if (mapSaving) {
    await mapSaving;
  }
  if (!mapView || !mapEdit || (!force && !mapEdit.dirty)) {
    return false;
  }
  const scenarioId = mapEdit.scenarioId;
  const mapId = mapEdit.mapId;
  const payload = mapGeometryPayload();
  const stamp = JSON.stringify(payload);
  let release = null;
  mapSaving = new Promise((resolve) => {
    release = resolve;
  });
  try {
    await api("PUT", `${mapPath(scenarioId, mapId)}/geometry`, payload);
    if (mapEdit && mapEdit.scenarioId === scenarioId && mapEdit.mapId === mapId && JSON.stringify(mapGeometryPayload()) === stamp) {
      mapEdit.dirty = false;
    }
    delete scenarioDetails[scenarioId];
    scenarioDetails[scenarioId] = await api("GET", `/api/scenarios/${encodeURIComponent(scenarioId)}`);
    renderScenarios(scenarioList);
    return true;
  } finally {
    const done = release;
    mapSaving = null;
    done();
  }
}

scenarioRows.addEventListener("click", (event) => {
  const fold = event.target.closest("button[data-fold]");
  if (fold) {
    run(() => toggleScenarioMaps(fold.dataset.fold));
    return;
  }
  const view = event.target.closest("button[data-scenario]");
  if (view) {
    run(() => openScenario(view.dataset.scenario));
    return;
  }
  const removeScenario = event.target.closest("button[data-delete-scenario]");
  if (removeScenario && !removeScenario.disabled) {
    const id = removeScenario.dataset.deleteScenario;
    if (!confirm(`删除场景 ${id} ？`)) {
      return;
    }
    run(async () => {
      await api("DELETE", `/api/scenarios/${encodeURIComponent(id)}`);
      expandedScenarios.delete(id);
      delete scenarioDetails[id];
      await loadScenarios();
      showNotice("场景已删除", true);
    });
    return;
  }
  const addMap = event.target.closest("button[data-add-map]");
  if (addMap) {
    openMapCreateDialog(addMap.dataset.addMap, "create");
    return;
  }
  const importMap = event.target.closest("button[data-import-map]");
  if (importMap) {
    openMapCreateDialog(importMap.dataset.importMap, "import");
    return;
  }
  const preview = event.target.closest("button[data-preview]");
  if (preview) {
    const scenarioId = preview.dataset.owner;
    const mapId = preview.dataset.preview;
    run(async () => {
      mapEdit = null;
      mapBrowse = newMapBrowseState();
      refreshMapEdit();
      mapPreview.showModal();
      showMap(await api("GET", `${mapPath(scenarioId, mapId)}/geometry`));
    });
    return;
  }
  const meta = event.target.closest("button[data-map-meta]");
  if (meta) {
    openMapMeta(meta.dataset.owner, meta.dataset.mapMeta);
    return;
  }
  const edit = event.target.closest("button[data-edit-map]");
  if (edit) {
    run(() => openMapEditor(edit.dataset.owner, edit.dataset.editMap));
    return;
  }
  const removeMap = event.target.closest("button[data-delete-map]");
  if (removeMap) {
    const scenarioId = removeMap.dataset.owner;
    const mapId = removeMap.dataset.deleteMap;
    if (!confirm(`删除地图 ${mapId} ？节点、线和这张图上的库位会一起去掉。`)) {
      return;
    }
    run(async () => {
      await api("DELETE", mapPath(scenarioId, mapId));
      delete scenarioDetails[scenarioId];
      await loadScenarios();
      if (expandedScenarios.has(scenarioId)) {
        scenarioDetails[scenarioId] = await api("GET", `/api/scenarios/${encodeURIComponent(scenarioId)}`);
        renderScenarios(scenarioList);
      }
      showNotice("地图已删除", true);
    });
  }
});

document.querySelector("#scenarioAdd").addEventListener("click", () => {
  document.querySelector("#scenarioCreateForm").reset();
  scenarioCreateDialog.showModal();
});

const layoutGenerateDialog = document.querySelector("#layoutGenerateDialog");

function syncLayoutMode() {
  const pull = document.querySelector("#layoutMode").value === "pull";
  document.querySelector("#layoutPullFields").hidden = !pull;
  document.querySelector("#layoutGenerateFields").hidden = pull;
  document.querySelector("#layoutId").required = pull;
  document.querySelector("#layoutGenerateSubmit").textContent = pull ? "拉取" : "生成";
}

document.querySelector("#scenarioGenerate").addEventListener("click", () => {
  document.querySelector("#layoutGenerateForm").reset();
  document.querySelector("#layoutWhsId").value = "EZ";
  document.querySelector("#layoutWhsArea").value = "WH-02";
  document.querySelector("#layoutRegionId").value = "RACK-A";
  document.querySelector("#layoutRegionType").value = "rack";
  document.querySelector("#layoutLength").value = "30";
  document.querySelector("#layoutWidth").value = "20";
  document.querySelector("#layoutHeight").value = "8";
  document.querySelector("#layoutSlots").value = "48";
  document.querySelector("#layoutCarrierCode").value = "PLT";
  document.querySelector("#layoutCarrierL").value = "1200";
  document.querySelector("#layoutCarrierW").value = "1000";
  document.querySelector("#layoutCarrierH").value = "1200";
  document.querySelector("#layoutCarrierKg").value = "800";
  syncLayoutMode();
  layoutGenerateDialog.showModal();
});

document.querySelector("#layoutMode").addEventListener("change", syncLayoutMode);
document.querySelector("#layoutGenerateCancel").addEventListener("click", () => {
  layoutGenerateDialog.close();
});

document.querySelector("#layoutGenerateForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const pull = document.querySelector("#layoutMode").value === "pull";
  const numberValue = (id) => Number(document.querySelector(id).value);
  const body = {
    scenario_id: document.querySelector("#layoutScenarioId").value.trim(),
    name: document.querySelector("#layoutName").value.trim(),
    base_url: document.querySelector("#layoutBaseURL").value.trim(),
  };
  if (pull) {
    body.layout_id = document.querySelector("#layoutId").value.trim();
  } else {
    body.whs_id = document.querySelector("#layoutWhsId").value.trim();
    body.whs_area_id = document.querySelector("#layoutWhsArea").value.trim();
    body.region_id = document.querySelector("#layoutRegionId").value.trim();
    body.region_type = document.querySelector("#layoutRegionType").value;
    body.length_m = numberValue("#layoutLength");
    body.width_m = numberValue("#layoutWidth");
    body.height_m = numberValue("#layoutHeight");
    body.target_slot_count = numberValue("#layoutSlots");
    body.carrier_code = document.querySelector("#layoutCarrierCode").value.trim();
    body.carrier_length_mm = numberValue("#layoutCarrierL");
    body.carrier_width_mm = numberValue("#layoutCarrierW");
    body.carrier_height_mm = numberValue("#layoutCarrierH");
    body.carrier_weight_kg = numberValue("#layoutCarrierKg");
    body.forklift_model = document.querySelector("#layoutForklift").value.trim();
  }
  const submit = document.querySelector("#layoutGenerateSubmit");
  run(async () => {
    submit.disabled = true;
    try {
      showNotice(pull ? "正在拉取布局…" : "正在生成布局…", true);
      const stats = await api("POST", "/api/scenarios/generate", body);
      layoutGenerateDialog.close();
      await loadScenarios();
      showNotice(`${stats.name || stats.id} ${siteMapNotice(stats)}`, true);
      const maps = stats.maps && stats.maps.length ? stats.maps : [{ map_id: stats.map_id, name: stats.name }];
      await startLayoutReview(stats.id, maps);
    } finally {
      submit.disabled = false;
    }
  });
});

document.querySelector("#scenarioCreateCancel").addEventListener("click", () => {
  scenarioCreateDialog.close();
});

document.querySelector("#scenarioCreateForm").addEventListener("submit", (event) => {
  event.preventDefault();
  run(async () => {
    await api("POST", "/api/scenarios", {
      id: document.querySelector("#scenarioNewId").value.trim(),
      name: document.querySelector("#scenarioNewName").value.trim(),
      site_id: document.querySelector("#scenarioNewSite").value.trim(),
      warehouse_id: document.querySelector("#scenarioNewWarehouse").value.trim(),
      summary: document.querySelector("#scenarioNewSummary").value.trim(),
    });
    scenarioCreateDialog.close();
    await loadScenarios();
    showNotice("场景已新增", true);
  });
});

document.querySelector("#mapCreateCancel").addEventListener("click", () => {
  mapCreateDialog.close();
});

document.querySelector("#mapCreateForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const scenarioId = mapCreateDialog.dataset.scenario;
  const importMode = mapCreateDialog.dataset.mode === "import";
  const mapId = document.querySelector("#mapNewId").value.trim();
  const fileName = document.querySelector("#mapNewFile").value.trim();
  const description = document.querySelector("#mapNewDescription").value.trim();
  const importFile = document.querySelector("#mapNewImportFile").files[0];
  run(async () => {
    let geom = null;
    if (importMode) {
      const head = await importFile.slice(0, 8192).text();
      if (isSiteMapHead(head)) {
        const stats = await importSiteMapFile(importFile, scenarioId, mapId, fileName || importFile.name, description);
        mapCreateDialog.close();
        await refreshScenarioMaps(scenarioId);
        showNotice(siteMapNotice(stats), true);
        await openMapEditor(scenarioId, importedMapID(stats, mapId));
        return;
      }
      geom = await readMapImportFile(importFile);
    }
    await api("POST", `/api/scenarios/${encodeURIComponent(scenarioId)}/maps`, {
      map_id: mapId,
      file: fileName || (importFile ? importFile.name : ""),
      description,
    });
    if (geom) {
      await api("PUT", `${mapPath(scenarioId, mapId)}/geometry`, geom);
    }
    mapCreateDialog.close();
    await refreshScenarioMaps(scenarioId);
    showNotice(importMode ? "地图已导入" : "地图已新增", true);
    await openMapEditor(scenarioId, mapId);
  });
});

document.querySelector("#mapPreviewClose").addEventListener("click", () => {
  closeMapPreview();
});

mapPreview.addEventListener("close", () => {
  closeMapMenus();
  stopMapAutosave();
  mapEdit = null;
  mapBrowse = null;
  mapView = null;
  clearMapSelection();
  document.querySelector(".map-edit").hidden = true;
  const browse = document.querySelector(".map-browse");
  if (browse) {
    browse.hidden = true;
  }
  document.querySelector("#mapEditStatus").hidden = true;
  document.querySelector(".map-props").hidden = true;
  layoutReviewQueue = null;
  const review = document.querySelector("#layoutReview");
  if (review) {
    review.hidden = true;
  }
  document.querySelector("#mapTip").style.display = "none";
  setMapFileNote("");
});

mapPreview.addEventListener("cancel", (event) => {
  const menu = document.querySelector("#mapContext");
  const batch = document.querySelector("#mapBatch");
  if ((menu && !menu.hidden) || (batch && !batch.hidden)) {
    event.preventDefault();
    closeMapMenus();
    return;
  }
  if (mapEdit && mapEdit.dirty && !confirm("地图还没保存，关闭？")) {
    event.preventDefault();
  }
});

["#layoutReviewConnect", "#layoutReviewPose", "#layoutReviewStorage"].forEach((sel) => {
  document.querySelector(sel).addEventListener("change", () => {
    if (mapEdit && mapEdit.review) {
      runLayoutReviewChecks();
    }
  });
});
document.querySelector("#layoutReviewFix").addEventListener("change", () => {
  if (mapEdit && mapEdit.review) {
    renderLayoutReviewNote();
  }
});
document.querySelector("#layoutReviewCheck").addEventListener("click", () => {
  runLayoutReviewChecks();
});
document.querySelector("#layoutReviewApply").addEventListener("click", () => {
  applyLayoutReview();
});
document.querySelector("#layoutReviewNext").addEventListener("click", () => {
  run(async () => {
    await finishLayoutReview(true);
  });
});
document.querySelector("#layoutReviewEnter").addEventListener("click", () => {
  run(async () => {
    await finishLayoutReview(false);
  });
});
document.querySelector("#layoutReviewSkip").addEventListener("click", () => {
  run(async () => {
    await finishLayoutReview(true);
  });
});

document.querySelector("#mapDelete").addEventListener("click", () => deleteMapSelection());
document.querySelector("#mapUndo").addEventListener("click", () => undoMap());
document.querySelector("#mapRedo").addEventListener("click", () => redoMap());
document.querySelector("#mapStraighten").addEventListener("click", () => straightenSelection());
document.querySelector("#mapInterpolate").addEventListener("click", () => interpolateSelection());
document.querySelector("#mapConnect").addEventListener("click", () => checkConnectivity());
document.querySelector("#mapPose").addEventListener("click", () => checkHeadings());
document.querySelector("#mapStorage").addEventListener("click", () => checkStorage());
document.querySelector("#mapCheckFix").addEventListener("click", () => applyMapCheckFix());
document.querySelector("#mapSearchGo").addEventListener("click", () => searchMap());
document.querySelector("#mapSearch").addEventListener("keydown", (event) => {
  if (event.key === "Enter") {
    event.preventDefault();
    searchMap();
  }
});
document.querySelector("#mapPathGo").addEventListener("click", () => runMapShortestPath());
document.querySelector("#mapPathClear").addEventListener("click", () => clearMapShortestPath());
["#mapPathFrom", "#mapPathTo"].forEach((sel) => {
  document.querySelector(sel).addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      runMapShortestPath();
    }
  });
});
document.querySelector("#mapBrowseSearchGo").addEventListener("click", () => searchMapBrowse());
document.querySelector("#mapBrowseSearch").addEventListener("keydown", (event) => {
  if (event.key === "Enter") {
    event.preventDefault();
    searchMapBrowse();
  }
});
document.querySelector("#mapBrowsePathGo").addEventListener("click", () => runMapBrowseShortestPath());
document.querySelector("#mapBrowsePathClear").addEventListener("click", () => clearMapBrowseShortestPath());
["#mapBrowsePathFrom", "#mapBrowsePathTo"].forEach((sel) => {
  document.querySelector(sel).addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      runMapBrowseShortestPath();
    }
  });
});
document.querySelector(".map-edit").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-tool]");
  if (button) {
    setMapTool(button.dataset.tool);
  }
});
document.querySelector("#mapProps").addEventListener("toggle", (event) => {
  const fold = event.target;
  if (!mapEdit || !fold.classList) {
    return;
  }
  if (fold.classList.contains("slot-card") && fold.open) {
    mapEdit.openSlot = [...fold.parentElement.querySelectorAll(".slot-card")].indexOf(fold);
    return;
  }
  if (!fold.classList.contains("prop-fold")) {
    return;
  }
  mapEdit.propFold[fold.dataset.fold] = fold.open;
}, true);
document.querySelector("#mapProps").addEventListener("input", (event) => {
  if (event.target.dataset && event.target.dataset.slotRule) {
    saveSlotNameRule(event.target);
  }
});
document.querySelector("#mapProps").addEventListener("change", (event) => {
  if (event.target.dataset && event.target.dataset.slotRule) {
    saveSlotNameRule(event.target);
    return;
  }
  const field = event.target.dataset && event.target.dataset.field;
  if (field) {
    const owner = actionOwner();
    const action = owner && owner.actions && owner.actions[Number(event.target.dataset.action)];
    if (!action) {
      return;
    }
    pushMapUndo();
    if (event.target.dataset.param != null && event.target.dataset.param !== "") {
      const param = action.parameters[Number(event.target.dataset.param)];
      if (param) {
        param[field] = event.target.value;
      }
    } else {
      action[field] = event.target.value;
    }
    mapEdit.dirty = true;
    return;
  }
  if (event.target.dataset && event.target.dataset.prop) {
    applyMapProp(event.target);
  }
});
document.querySelector("#mapProps").addEventListener("click", (event) => {
  const menuToggle = event.target.closest("[data-carrier-menu]");
  if (menuToggle && mapEdit) {
    mapEdit.carrierMenuOpen = !mapEdit.carrierMenuOpen;
    const menu = menuToggle.parentElement.querySelector(".multi-select-menu");
    if (menu) {
      menu.hidden = !mapEdit.carrierMenuOpen;
    }
    return;
  }
  if (mapEdit && mapEdit.carrierMenuOpen && !event.target.closest(".multi-select")) {
    mapEdit.carrierMenuOpen = false;
    const menu = document.querySelector("#mapProps .multi-select-menu");
    if (menu) {
      menu.hidden = true;
    }
  }
  const addSlot = event.target.closest("[data-add-slot]");
  const removeSlot = event.target.closest("[data-remove-slot]");
  const addTheta = event.target.closest("[data-add-theta]");
  const removeTheta = event.target.closest("[data-remove-theta]");
  if (addSlot || removeSlot || addTheta || removeTheta) {
    const nodeId = selectedOne("node");
    const node = nodeId && mapView.byId[nodeId];
    if (!node || node.role !== "storage") {
      return;
    }
    if (removeTheta && pointThetas(node).length < 2) {
      return;
    }
    pushMapUndo();
    if (addSlot) {
      const count = slotsAt(node).length;
      appendSlotLayer(node);
      mapEdit.openSlot = count;
    } else if (removeSlot) {
      const slots = slotsAt(node);
      const target = slots[Number(removeSlot.dataset.removeSlot)];
      mapView.slots = mapView.slots.filter((slot) => slot !== target);
      const left = slotsAt(node);
      left.forEach((slot, index) => {
        slot.level = index + 1;
      });
      mapEdit.openSlot = left.length ? Math.max(0, Number(removeSlot.dataset.removeSlot) - 1) : null;
    } else {
      const thetas = pointThetas(node).slice();
      if (addTheta) {
        thetas.push(thetas[thetas.length - 1] + Math.PI);
      } else {
        thetas.splice(Number(removeTheta.dataset.removeTheta), 1);
      }
      node.thetas = thetas;
      node.theta = thetas[0] || 0;
    }
    mapEdit.propsKey = "";
    mapEdit.dirty = true;
    drawMap();
    refreshMapEdit();
    return;
  }
  const addAction = event.target.closest("[data-add-action]");
  const removeAction = event.target.closest("[data-remove-action]");
  const addParam = event.target.closest("[data-add-param]");
  const removeParam = event.target.closest("[data-remove-param]");
  if (addAction || removeAction || addParam || removeParam) {
    const owner = actionOwner();
    if (!owner) {
      return;
    }
    pushMapUndo();
    owner.actions = owner.actions || [];
    if (addAction) {
      owner.actions.push({
        action_type: "pick",
        action_id: `${owner.id}~${owner.actions.length + 1}`,
        blocking_type: "HARD",
        parameters: [],
      });
    } else if (removeAction) {
      owner.actions.splice(Number(removeAction.dataset.removeAction), 1);
    } else if (addParam) {
      const action = owner.actions[Number(addParam.dataset.addParam)];
      if (!action) {
        mapEdit.undo.pop();
        return;
      }
      action.parameters = action.parameters || [];
      action.parameters.push({ key: "", value: "" });
    } else if (removeParam) {
      const action = owner.actions[Number(removeParam.dataset.removeParam)];
      if (action && action.parameters) {
        action.parameters.splice(Number(removeParam.dataset.param), 1);
      }
    }
    rerenderActions();
    return;
  }
  const option = event.target.closest("[data-role]");
  if (!option) {
    return;
  }
  applyMapProp({ dataset: { prop: "role" }, value: option.dataset.role });
  option.parentElement.querySelectorAll("[data-role]").forEach((button) => {
    button.classList.toggle("on", button === option);
  });
});
document.querySelector("#mapExport").addEventListener("click", () => exportMap());
document.querySelector("#mapImport").addEventListener("click", () => {
  if (!mapView || !mapEdit) {
    setMapFileNote("没有可导入的地图", false);
    return;
  }
  document.querySelector("#mapImportFile").click();
});
document.querySelector("#mapImportFile").addEventListener("change", (event) => {
  const file = event.target.files && event.target.files[0];
  event.target.value = "";
  if (file) {
    importMapFile(file);
  }
});
document.querySelector("#mapSave").addEventListener("click", () => {
  if (!mapView || !mapEdit) {
    setMapFileNote("没有可保存的地图", false);
    return;
  }
  if (busy) {
    setMapFileNote("正在处理，请稍后再保存", false);
    return;
  }
  const button = document.querySelector("#mapSave");
  run(async () => {
    button.disabled = true;
    setMapFileNote("正在保存…", true);
    try {
      const saved = await saveMapGeometry(true);
      if (!mapEdit) {
        return;
      }
      if (saved) {
        mapEdit.autoNote = "已保存";
        refreshMapEdit();
        setMapFileNote("保存成功", true);
      } else {
        setMapFileNote("没有需要保存的修改", true);
      }
    } catch (error) {
      if (mapEdit) {
        mapEdit.autoNote = "保存失败";
        refreshMapEdit();
      }
      setMapFileNote(`保存失败：${error.message || "未知错误"}`, false);
    } finally {
      button.disabled = false;
    }
  });
});

window.addEventListener("keydown", (event) => {
  if (!mapPreview.open || !mapEdit) {
    return;
  }
  const typing = event.target && (event.target.tagName === "INPUT" || event.target.tagName === "TEXTAREA" || event.target.tagName === "SELECT");
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "z" && !typing) {
    event.preventDefault();
    if (event.shiftKey) {
      redoMap();
    } else {
      undoMap();
    }
    return;
  }
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "y" && !typing) {
    event.preventDefault();
    redoMap();
    return;
  }
  if (event.key === "Escape" && (mapEdit.anchor || mapEdit.lineSnap || (mapView && mapView.rubber))) {
    event.preventDefault();
    if (mapEdit.anchor || mapEdit.lineSnap) {
      clearLineDrawSession();
    }
    if (mapView) {
      mapView.rubber = null;
    }
    drawMap();
    return;
  }
  if (mapEdit.review) {
    return;
  }
  if (event.key !== "Delete" && event.key !== "Backspace") {
    return;
  }
  if (typing) {
    return;
  }
  event.preventDefault();
  deleteMapSelection();
});

document.querySelector("#mapShowCorridor").addEventListener("change", () => drawMap());
document.querySelector("#mapShowJunction").addEventListener("change", () => drawMap());
document.querySelector("#mapShowDirection").addEventListener("change", () => drawMap());
document.querySelector("#mapShowGrid").addEventListener("change", () => {
  if (mapView) {
    drawMap();
  }
});

function rotateMap(delta) {
  if (!mapView) {
    return;
  }
  mapView.rotation = (mapView.rotation || 0) + delta;
  mapFit();
  drawMap();
}

document.querySelector("#mapRotateLeft").addEventListener("click", () => rotateMap(-Math.PI / 2));
document.querySelector("#mapRotateRight").addEventListener("click", () => rotateMap(Math.PI / 2));

document.querySelector("#mapCanvas").addEventListener("wheel", (event) => {
  closeMapMenus();
  if (!mapView) {
    return;
  }
  event.preventDefault();
  const rect = event.currentTarget.getBoundingClientRect();
  const [px, py] = mapUnrotate(event.clientX - rect.left, event.clientY - rect.top);
  const z = event.deltaY < 0 ? 1.12 : 1 / 1.12;
  mapView.ox = px - (px - mapView.ox) * z;
  mapView.oy = py - (py - mapView.oy) * z;
  mapView.scale *= z;
  drawMap();
}, { passive: false });

document.querySelector("#mapCanvas").addEventListener("contextmenu", (event) => {
  if (!mapEdit || !mapView) {
    return;
  }
  if (mapEdit.review) {
    event.preventDefault();
    return;
  }
  event.preventDefault();
  // 已选起点连线中：右键放弃捕捉预览并退出连线
  if (isLineDrawTool(mapTool()) && mapEdit.anchor) {
    clearLineDrawSession();
    showMapDrawTip("已退出连线", { clientX: event.clientX, clientY: event.clientY });
    setTimeout(() => {
      const tip = document.querySelector("#mapTip");
      if (tip) {
        tip.style.display = "none";
      }
    }, 900);
    return;
  }
  const rect = event.currentTarget.getBoundingClientRect();
  const px = event.clientX - rect.left;
  const py = event.clientY - rect.top;
  const hit = pickMapHit(px, py);
  if (hit) {
    const bag = selectionBag(hit.kind);
    if (!bag.has(hit.id)) {
      clearMapSelection();
      bag.add(hit.id);
      refreshMapEdit();
      drawMap();
    }
  }
  if (!selectionCount()) {
    closeMapMenus();
    return;
  }
  openMapMenu(event.clientX, event.clientY);
});

document.querySelector("#mapContext").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-batch]");
  if (!button) {
    return;
  }
  if (button.dataset.batch === "delete") {
    deleteMapSelection();
    return;
  }
  if (button.dataset.batch === "straighten") {
    closeMapMenus();
    straightenSelection();
    return;
  }
  openMapBatch(button.dataset.batch);
});

document.querySelector("#mapBatch").addEventListener("click", (event) => {
  const carrierToggle = event.target.closest("[data-batch-carrier-menu]");
  if (carrierToggle) {
    const menu = carrierToggle.parentElement.querySelector(".multi-select-menu");
    if (menu) {
      menu.hidden = !menu.hidden;
    }
    return;
  }
  if (!event.target.closest(".multi-select")) {
    const menu = document.querySelector("#mapBatch .multi-select-menu");
    if (menu) {
      menu.hidden = true;
    }
  }
  if (event.target.closest("[data-batch-cancel]")) {
    closeMapMenus();
    return;
  }
  if (event.target.closest("[data-batch-add-theta]")) {
    const box = document.querySelector("#batchThetas");
    const inputs = [...box.querySelectorAll("[data-theta]")];
    const lastRaw = inputs.length ? inputs[inputs.length - 1].value.trim() : "";
    const last = Number(lastRaw);
    const next = lastRaw !== "" && Number.isFinite(last) ? String(Math.round((last + Math.PI) * 1000) / 1000) : "";
    box.insertAdjacentHTML("beforeend", batchThetaRow(next, inputs.length, inputs.length + 1));
    syncBatchThetaRows();
    const added = box.querySelector(".batch-theta:last-child [data-theta]");
    if (added) {
      added.focus();
      added.select();
    }
    return;
  }
  const remove = event.target.closest("[data-batch-remove-theta]");
  if (remove && document.querySelectorAll("#batchThetas .batch-theta").length > 1) {
    remove.closest(".batch-theta").remove();
    syncBatchThetaRows();
  }
});

document.querySelector("#mapBatch").addEventListener("change", (event) => {
  if (event.target.name === "slot_allow") {
    const span = document.querySelector("#mapBatch [data-batch-carrier-menu] span");
    if (span) {
      const names = [...document.querySelectorAll("#mapBatch input[name='slot_allow']:checked")].map((box) => carrierProfile(box.value) && carrierProfile(box.value).name).filter(Boolean);
      span.textContent = names.length ? names.join("、") : "不限制";
    }
    return;
  }
  if (event.target.name !== "mode" && event.target.name !== "heightMode") {
    return;
  }
  const group = event.target.name;
  document.querySelectorAll("#mapBatch [data-mode-panel]").forEach((panel) => {
    if ((panel.dataset.modeGroup || "mode") !== group) {
      return;
    }
    panel.hidden = panel.dataset.modePanel !== event.target.value;
  });
});

document.querySelector("#mapBatch").addEventListener("submit", (event) => {
  event.preventDefault();
  submitMapBatch();
});

document.addEventListener("pointerdown", (event) => {
  const menu = document.querySelector("#mapContext");
  const batch = document.querySelector("#mapBatch");
  if ((!menu || menu.hidden) && (!batch || batch.hidden)) {
    return;
  }
  if ((menu && menu.contains(event.target)) || (batch && batch.contains(event.target))) {
    return;
  }
  closeMapMenus();
});

document.querySelector("#mapCanvas").addEventListener("pointerdown", (event) => {
  if (!mapView || (event.button !== 0 && event.button !== 1)) {
    return;
  }
  const rect = event.currentTarget.getBoundingClientRect();
  const px = event.clientX - rect.left;
  const py = event.clientY - rect.top;
  const [wx, wy] = mapScreenToWorld(px, py);
  const reviewing = !!(mapEdit && mapEdit.review);
  const tool = mapTool();
  const handle = !reviewing && mapEdit && event.button === 0 && !event.altKey ? curveHandleAt(px, py) : null;
  if (handle) {
    pushMapUndo();
  }
  const hit = !reviewing && mapEdit && !handle ? pickMapHit(px, py) : null;
  const dragHit = !reviewing && !!(mapEdit && event.button === 0 && !event.altKey && !handle && tool === "select" && !event.shiftKey && hit);
  const pan = reviewing || (!handle && (!mapEdit || event.button === 1 || event.altKey || (tool === "select" && !dragHit)));
  mapView.pointer = {
    x: event.clientX,
    y: event.clientY,
    clientX: event.clientX,
    clientY: event.clientY,
    px,
    py,
    ox: mapView.ox,
    oy: mapView.oy,
    moved: false,
    shift: event.shiftKey,
    hit,
    wx,
    wy,
    pan,
    dragHit,
    handle,
  };
  mapView.handleDrag = handle;
  if (pan && !mapEdit) {
    mapView.drag = mapView.pointer;
    event.currentTarget.classList.add("drag");
  }
  if (!reviewing && mapEdit && event.button === 0 && !event.altKey && (tool === "region" || tool === "box")) {
    mapView.rubber = { kind: tool, x0: wx, y0: wy, x1: wx, y1: wy };
  }
  event.currentTarget.setPointerCapture(event.pointerId);
  document.querySelector("#mapTip").style.display = "none";
});

document.querySelector("#mapCanvas").addEventListener("pointermove", (event) => {
  if (!mapView) {
    return;
  }
  const rect = event.currentTarget.getBoundingClientRect();
  const px = event.clientX - rect.left;
  const py = event.clientY - rect.top;
  const world = mapScreenToWorld(px, py);
  if (world) {
    const hoverHit = pickMapHit(px, py);
    showCoord(document.querySelector("#mapCoord"), world[0], world[1], describeMapHit(hoverHit));
    if (mapEdit) {
      mapView.cursor = { x: world[0], y: world[1] };
    }
  }
  if (mapView.moveDrag && mapView.cursor) {
    applySelectionDrag(mapView.cursor.x, mapView.cursor.y);
    return;
  }
  if (mapView.handleDrag && mapView.cursor) {
    const drag = mapView.handleDrag;
    if (drag.key === "1") {
      drag.line.cx1 = mapView.cursor.x;
      drag.line.cy1 = mapView.cursor.y;
    } else {
      drag.line.cx2 = mapView.cursor.x;
      drag.line.cy2 = mapView.cursor.y;
    }
    if (mapView.pointer) {
      mapView.pointer.moved = true;
    }
    mapEdit.dirty = true;
    syncLineFields(drag.line);
    drawMap();
    return;
  }
  if (mapView.pointer && !mapView.drag) {
    const dist = Math.hypot(event.clientX - mapView.pointer.x, event.clientY - mapView.pointer.y);
    if (dist > 4) {
      mapView.pointer.moved = true;
      if (mapView.pointer.pan && !mapView.rubber) {
        mapView.drag = mapView.pointer;
        event.currentTarget.classList.add("drag");
      } else if (mapView.pointer.dragHit && mapView.cursor) {
        startSelectionDrag(mapView.pointer);
        event.currentTarget.classList.add("move");
        applySelectionDrag(mapView.cursor.x, mapView.cursor.y);
        return;
      }
    }
  }
  if (mapView.rubber && mapView.cursor) {
    mapView.rubber.x1 = mapView.cursor.x;
    mapView.rubber.y1 = mapView.cursor.y;
    drawMap();
    return;
  }
  if (mapEdit && !mapView.drag && mapView.cursor && isLineDrawTool(mapTool())) {
    mapEdit.lineSnap = lineDrawSnapAtWorld(mapView.cursor.x, mapView.cursor.y);
    drawMap();
  } else if (mapEdit && !mapView.drag && mapView.cursor && (mapEdit.anchor || (mapView.measure && mapView.measure.a && !mapView.measure.b))) {
    drawMap();
  }
  if (mapView.drag) {
    const c = Math.cos(-(mapView.rotation || 0));
    const s = Math.sin(-(mapView.rotation || 0));
    const dx = event.clientX - mapView.drag.x;
    const dy = event.clientY - mapView.drag.y;
    mapView.ox = mapView.drag.ox + dx * c - dy * s;
    mapView.oy = mapView.drag.oy + dx * s + dy * c;
    drawMap();
    return;
  }
  const hit = pickMapHit(px, py) || mapHit(px, py);
  const tip = document.querySelector("#mapTip");
  if (!hit) {
    tip.style.display = "none";
    return;
  }
  tip.style.display = "block";
  tip.style.left = `${event.clientX + 14}px`;
  tip.style.top = `${event.clientY + 14}px`;
  const node = hit.kind === "node" && mapView.byId ? mapView.byId[hit.id] : null;
  const detail = describeMapHit(hit);
  tip.textContent = node
    ? `${detail}\n${formatCoord(node.x)}, ${formatCoord(node.y)}`
    : detail;
});

document.querySelector("#mapCanvas").addEventListener("pointerup", (event) => {
  if (mapView && mapView.rubber) {
    finishRubber(event.shiftKey || (mapView.pointer && mapView.pointer.shift));
    mapView.rubber = null;
    finishMapEdit();
  } else if (mapView && mapView.pointer && mapView.pointer.handle && !mapView.pointer.moved && mapEdit) {
    mapEdit.undo.pop();
  } else if (mapView && mapView.pointer && mapEdit && !mapEdit.review && !mapView.pointer.handle && !mapView.pointer.moved && event.button === 0) {
    if (mapTool() === "select") {
      applyMapClick(mapView.pointer.hit, event.shiftKey || mapView.pointer.shift);
    } else {
      handleDrawClick(mapView.pointer);
    }
  }
  const movedElements = mapView && mapView.moveDrag;
  if (mapView) {
    mapView.drag = null;
    mapView.handleDrag = null;
    mapView.moveDrag = null;
    mapView.pointer = null;
  }
  event.currentTarget.classList.remove("drag");
  event.currentTarget.classList.remove("move");
  if (movedElements && mapEdit) {
    mapEdit.propsKey = "";
    finishMapEdit();
  }
});

document.querySelector("#mapCanvas").addEventListener("pointerleave", () => {
  document.querySelector("#mapTip").style.display = "none";
  hideCoord(document.querySelector("#mapCoord"));
});

document.querySelector("#mapEditCancel").addEventListener("click", () => {
  mapEditDialog.close();
});

document.querySelector("#mapEditForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const scenarioId = mapEditDialog.dataset.scenario;
  const mapId = mapEditDialog.dataset.map;
  run(async () => {
    await api("PUT", mapPath(scenarioId, mapId), {
      file: document.querySelector("#mapEditFile").value.trim(),
      description: document.querySelector("#mapEditDescription").value.trim(),
    });
    mapEditDialog.close();
    delete scenarioDetails[scenarioId];
    scenarioDetails[scenarioId] = await api("GET", `/api/scenarios/${encodeURIComponent(scenarioId)}`);
    renderScenarios(scenarioList);
    showNotice("地图已保存", true);
  });
});

document.querySelector("#scenarioRefresh").addEventListener("click", () => {
  run(async () => {
    scenarioDetailsClear();
    await loadScenarios();
    for (const id of expandedScenarios) {
      scenarioDetails[id] = await api("GET", `/api/scenarios/${encodeURIComponent(id)}`);
    }
    renderScenarios(scenarioList);
    showNotice("场景已刷新", true);
  });
});

function scenarioDetailsClear() {
  Object.keys(scenarioDetails).forEach((id) => {
    delete scenarioDetails[id];
  });
}

document.querySelector("#scenarioClose").addEventListener("click", () => {
  scenarioDialog.close();
});

let kindEditing = { group: "slot", id: "" };

function builtinProfiles(group) {
  return (group === "carrier" ? carrierProfiles() : slotProfiles()).filter((item) => item.builtin);
}

function protocolLabel(group, protocol) {
  const found = builtinProfiles(group).find((item) => item.protocol === protocol);
  return found ? found.name : protocol;
}

function kindDescribe(item, group) {
  const fields = group === "carrier"
    ? ["width", "depth", "height", "weight", "leg_width", "leg_height"]
    : ["width", "depth", "height"];
  return kindSizeNote(item, fields);
}

function renderKindTable(list, group) {
  if (!list.length) {
    return `<tr><td colspan="4">还没有类型。</td></tr>`;
  }
  return list.map((item) => `<tr>
    <td>${esc(item.name)}</td>
    <td>${esc(protocolLabel(group, item.protocol))}</td>
    <td>${esc(kindDescribe(item, group))}</td>
    <td class="ops">
      <button type="button" data-kind-edit="${esc(group)}" data-kind-id="${esc(item.id)}">编辑</button>
      <button type="button" class="danger" data-kind-delete="${esc(group)}" data-kind-id="${esc(item.id)}" ${item.builtin ? "disabled" : ""}>删除</button>
    </td>
  </tr>`).join("");
}

function renderKinds() {
  const slots = slotProfiles();
  const carriers = carrierProfiles();
  document.querySelector("#slotTypeRows").innerHTML = renderKindTable(typeCatalog ? slots : [], "slot");
  document.querySelector("#carrierTypeRows").innerHTML = renderKindTable(typeCatalog ? carriers : [], "carrier");
  document.querySelector("#kindSummary").textContent = typeCatalog ? `${slots.length} 种库位类型，${carriers.length} 种载具类型` : "正在读取类型";
}

function kindNumber(id) {
  const value = Number(document.querySelector(id).value);
  return Number.isFinite(value) && value >= 0 ? value : 0;
}

function openKindDialog(group, id) {
  const list = group === "carrier" ? carrierProfiles() : slotProfiles();
  const item = id ? list.find((row) => row.id === id) : null;
  const builtins = builtinProfiles(group);
  const carrier = group === "carrier";
  const builtin = Boolean(item && item.builtin);
  kindEditing = { group, id: item ? item.id : "" };
  document.querySelector("#kindDialogTitle").textContent = item
    ? (carrier ? "编辑载具类型" : "编辑库位类型")
    : (carrier ? "新增载具类型" : "新增库位类型");
  document.querySelector("#kindName").value = item ? item.name : "";
  const protocol = document.querySelector("#kindProtocol");
  protocol.innerHTML = builtins.map((row) => `<option value="${esc(row.protocol)}">${esc(row.name)}</option>`).join("");
  protocol.value = item ? item.protocol : (builtins[0] ? builtins[0].protocol : "");
  protocol.disabled = builtin;
  protocol.required = !builtin;
  document.querySelector("#kindProtocolField").hidden = builtin;
  const fixed = document.querySelector("#kindProtocolFixed");
  fixed.hidden = !builtin;
  fixed.textContent = builtin ? `协议类型是${protocolLabel(group, item.protocol)}，不能修改。` : "";
  document.querySelector("#kindSizeHint").textContent = carrier
    ? "宽、深、高直接测量载具。支腿高是支腿底部到载具主体底部，支腿宽是支腿的水平尺寸。重量是载具自身重量。"
    : "宽、深按库位实测。高是货叉能进入并抽出载具的高度，不是货架总高。";
  document.querySelector("#kindWidth").value = item ? item.width : 0;
  document.querySelector("#kindDepth").value = item ? item.depth : 0;
  document.querySelector("#kindHeight").value = item ? item.height : 0;
  document.querySelector("#kindWeight").value = item ? (item.weight || 0) : 0;
  document.querySelector("#kindLegWidth").value = item ? (item.leg_width || 0) : 0;
  document.querySelector("#kindLegHeight").value = item ? (item.leg_height || 0) : 0;
  document.querySelector("#kindNote").value = item ? (item.note || "") : "";
  document.querySelector("#kindCarrierFields").hidden = !carrier;
  document.querySelector("#kindDialog").showModal();
}

async function loadKinds() {
  typeCatalog = await api("GET", "/api/kinds");
  renderKinds();
  if (mapEdit && document.querySelector("#mapPreview").open) {
    mapEdit.propsKey = "";
    refreshMapEdit();
  }
}

document.querySelector("#slotTypeAdd").addEventListener("click", () => openKindDialog("slot", ""));
document.querySelector("#carrierTypeAdd").addEventListener("click", () => openKindDialog("carrier", ""));
document.querySelector("#kindCancel").addEventListener("click", () => document.querySelector("#kindDialog").close());
document.querySelector("#kindPanel").addEventListener("click", (event) => {
  const edit = event.target.closest("[data-kind-edit]");
  const remove = event.target.closest("[data-kind-delete]");
  if (edit) {
    openKindDialog(edit.dataset.kindEdit, edit.dataset.kindId);
    return;
  }
  if (!remove || remove.disabled) {
    return;
  }
  const group = remove.dataset.kindDelete;
  const id = remove.dataset.kindId;
  if (!confirm("删除这个类型？地图上还选用它的库位，会改用对应的协议类型。")) {
    return;
  }
  run(async () => {
    const path = group === "carrier" ? "/api/carrier-types/" : "/api/slot-types/";
    await api("DELETE", path + encodeURIComponent(id));
    await loadKinds();
    showNotice("类型已删除", true);
  });
});
document.querySelector("#kindForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const group = kindEditing.group;
  const body = {
    id: kindEditing.id,
    name: document.querySelector("#kindName").value.trim(),
    protocol: document.querySelector("#kindProtocol").value,
    width: kindNumber("#kindWidth"),
    depth: kindNumber("#kindDepth"),
    height: kindNumber("#kindHeight"),
    note: document.querySelector("#kindNote").value.trim(),
  };
  if (group === "carrier") {
    body.weight = kindNumber("#kindWeight");
    body.leg_width = kindNumber("#kindLegWidth");
    body.leg_height = kindNumber("#kindLegHeight");
  }
  run(async () => {
    await api("PUT", group === "carrier" ? "/api/carrier-types" : "/api/slot-types", body);
    document.querySelector("#kindDialog").close();
    await loadKinds();
    showNotice("类型已保存", true);
  });
});

// 任务相关状态须在首次 load()/轮询前声明：loadTasks 会同步读弹窗与 taskTemplates，靠后会 TDZ。
const taskTemplateDialog = document.querySelector("#taskTemplateDialog");
const taskCreateDialog = document.querySelector("#taskCreateDialog");
const taskTemplateRows = document.querySelector("#taskTemplateRows");
const taskRows = document.querySelector("#taskRows");
const taskOrderDialog = document.querySelector("#taskOrderDialog");
const taskActions = document.querySelector("#taskActions");
const openTaskIDs = new Set();
const taskFoldTouched = new Set();
let taskView = "current";
let taskOrderItems = [];
let taskBoardTasks = [];
let taskTemplates = [];
let taskTemplatesFetchedAt = 0;
let taskActionTypes = [
  { id: "pick", label: "取货" },
  { id: "drop", label: "放货" },
  { id: "hook", label: "挂钩" },
  { id: "wait", label: "等待" },
];

loadScenarios().catch((error) => showNotice(error.message, false));
loadKinds().catch((error) => showNotice(error.message, false));
load().catch((error) => showNotice(error.message, false));
document.querySelector("#alarmViewCurrent").addEventListener("click", () => setAlarmView("current"));
document.querySelector("#alarmViewHistory").addEventListener("click", () => setAlarmView("history"));
document.querySelector("#alarmRobot").addEventListener("change", () => loadAlarms().catch((error) => showNotice(error.message, false)));
document.querySelector("#alarmLevel").addEventListener("change", () => loadAlarms().catch((error) => showNotice(error.message, false)));
document.querySelector("#alarmCode").addEventListener("input", () => loadAlarms().catch((error) => showNotice(error.message, false)));
document.querySelector("#alarmRows").addEventListener("click", (event) => {
  const detail = event.target.closest("[data-alarm-detail]");
  if (detail) {
    showAlarmDetail(detail.dataset.alarmDetail);
    return;
  }
  const clear = event.target.closest("[data-alarm-clear]");
  if (!clear) {
    return;
  }
  const name = clear.dataset.alarmClear;
  if (!confirm("向 " + name + " 下发清错（epzl-clearErrors）？只清历史/过期错误，不取消订单。")) {
    return;
  }
  run(async () => {
    await api("POST", "/api/robots/" + encodeURIComponent(name) + "/clear-errors");
    showNotice(name + " 已下发清错", true);
    await load();
  });
});
document.querySelector("#alarmClose").addEventListener("click", () => document.querySelector("#alarmDialog").close());
setInterval(() => {
  if (!busy && !editDialog.open && !logDialog.open && !logPickDialog.open && !taskTemplateDialog.open && !taskCreateDialog.open) {
    load().catch((error) => showNotice(error.message, false));
  }
}, 4000);
const capOptions = {
  pick: [
    ["fork.FBExtension", "需要前伸"],
    ["stacking.column", "列内取货"],
    ["stacking.blind", "盲取"],
    ["job.pickByPerception", "感知取货"],
    ["hook.lock", "挂钩锁定"],
  ],
  drop: [
    ["fork.FBExtension", "需要前伸"],
    ["stacking.rackGroundDrop", "地面货架放货"],
    ["stacking.rackDrop", "货架放货"],
    ["stacking.blind", "盲放"],
    ["job.container", "按载具改轮廓"],
  ],
  hook: [
    ["hook.lock", "锁定"],
    ["hook.unlock", "解锁"],
  ],
};
let editingTemplate = 0;
let creatingTemplate = 0;
let slotTarget = null;
let slotChoices = [];
let slotSectionOpen = { stack: false, ground: false };

function describeAction(action) {
  const label = actionLabel(action.type);
  if (action.type === "wait") {
    return label + " " + action.seconds + "秒";
  }
  return action.node_id ? label + " " + action.node_id : label;
}

function actionLabel(type) {
  const found = taskActionTypes.find((item) => item.id === type);
  return found ? found.label : type;
}

function taskStatusLabel(status) {
  return {
    queued: "等待执行",
    assigned: "已分配",
    running: "执行中",
    failed: "失败",
    cancelled: "取消",
    done: "完成",
    hold: "待人工",
  }[status] || status;
}

function atomicStatusLabel(status) {
  return {
    pending: "待执行",
    planning: "规划中",
    running: "执行中",
    failed: "执行失败",
    cancelled: "已取消",
    done: "完成",
    hold: "待人工",
  }[status] || status;
}

function taskAlive(status) {
  return status === "queued" || status === "assigned" || status === "running";
}

// 筛选项用界面上看到的状态。待人工、订单失败盖过整单状态。
const taskStatusFilters = [
  ["queued", "等待执行"],
  ["assigned", "已分配"],
  ["running", "执行中"],
  ["hold", "待人工"],
  ["order_failed", "订单失败"],
  ["done", "完成"],
  ["failed", "失败"],
  ["cancelled", "取消"],
];

function taskDisplayStatus(item) {
  const held = (item.atomics || []).some((action) => action.status === "hold");
  if (held) {
    return "hold";
  }
  const orderFailed = (item.atomics || []).some((action) => action.status === "failed");
  if (orderFailed && taskAlive(item.status)) {
    return "order_failed";
  }
  return item.status || "";
}

function taskDisplayStatusLabel(item) {
  const key = taskDisplayStatus(item);
  const found = taskStatusFilters.find((row) => row[0] === key);
  return found ? found[1] : (taskStatusLabel(key) || key || "—");
}

// 任务动作不记地图，按场景库位名称对应到地图。读过一次就留下。
const taskMapCatalog = {};
const taskMapLoads = new Set();

function ensureTaskMapCatalogs() {
  const ids = [...new Set(taskBoardTasks.map((item) => item.scenario_id).filter(Boolean))];
  ids.forEach((id) => {
    if (taskMapCatalog[id] || taskMapLoads.has(id)) {
      return;
    }
    taskMapLoads.add(id);
    api("GET", "/api/scenarios/" + encodeURIComponent(id) + "/slot-names").then((data) => {
      const bySlot = new Map();
      const add = (key, mapID) => {
        const name = String(key || "").trim();
        const map = String(mapID || "").trim();
        if (!name || !map) {
          return;
        }
        let set = bySlot.get(name);
        if (!set) {
          set = new Set();
          bySlot.set(name, set);
        }
        set.add(map);
      };
      (data.slots || []).forEach((slot) => {
        add(slot.name, slot.map_id);
        add(slot.id, slot.map_id);
        add(slot.station, slot.map_id);
      });
      taskMapCatalog[id] = { maps: data.maps || [], bySlot };
      renderTaskBoard(taskTemplates, taskBoardTasks);
    }).catch(() => {
      taskMapCatalog[id] = { maps: [], bySlot: new Map(), failed: true };
    }).finally(() => {
      taskMapLoads.delete(id);
    });
  });
}

function taskMapIDs(item) {
  const ids = new Set();
  const catalog = taskMapCatalog[item.scenario_id];
  (item.atomics || []).forEach((action) => {
    if (action.map_id) {
      ids.add(action.map_id);
    }
    if (!catalog || !action.node_id) {
      return;
    }
    const set = catalog.bySlot.get(action.node_id);
    if (set) {
      set.forEach((id) => ids.add(id));
    }
  });
  if (!ids.size && catalog && !catalog.failed && catalog.maps.length === 1) {
    ids.add(catalog.maps[0]);
  }
  return ids;
}

function taskOnMap(item, mapID) {
  if (!mapID) {
    return true;
  }
  if (!taskMapCatalog[item.scenario_id]) {
    return true;
  }
  return taskMapIDs(item).has(mapID);
}

function fillFilterSelect(select, options, placeholder) {
  const signature = placeholder + "\n" + options.map((item) => item.value + "\t" + item.label).join("\n");
  const prev = select.value;
  const keep = options.some((item) => item.value === prev) ? prev : "";
  if (select.dataset.signature === signature && select.value === keep) {
    return;
  }
  select.innerHTML = `<option value="">${esc(placeholder)}</option>` + options.map((item) => `<option value="${esc(item.value)}">${esc(item.label)}</option>`).join("");
  select.value = keep;
  select.dataset.signature = signature;
}

function taskFilterMapChoices(scenarioID) {
  const ids = [];
  const seen = new Set();
  const add = (id) => {
    const mapID = String(id || "").trim();
    if (!mapID || seen.has(mapID)) {
      return;
    }
    seen.add(mapID);
    ids.push(mapID);
  };
  const fromTasks = taskBoardTasks.filter((item) => !scenarioID || item.scenario_id === scenarioID);
  const scenarioIDs = scenarioID
    ? [scenarioID]
    : [...new Set(fromTasks.map((item) => item.scenario_id).filter(Boolean))];
  scenarioIDs.forEach((id) => {
    const catalog = taskMapCatalog[id];
    if (catalog) {
      (catalog.maps || []).forEach(add);
    }
  });
  fromTasks.forEach((item) => {
    (item.atomics || []).forEach((action) => add(action.map_id));
  });
  ids.sort();
  return ids;
}

function syncTaskFilterOptions() {
  const scenario = document.querySelector("#taskFilterScenario");
  const map = document.querySelector("#taskFilterMap");
  const options = [];
  const seen = new Set();
  (scenarioList.scenarios || []).forEach((item) => {
    if (!item.id || seen.has(item.id)) {
      return;
    }
    seen.add(item.id);
    options.push({ value: item.id, label: item.name || item.id });
  });
  taskBoardTasks.forEach((item) => {
    if (!item.scenario_id || seen.has(item.scenario_id)) {
      return;
    }
    seen.add(item.scenario_id);
    options.push({ value: item.scenario_id, label: scenarioName(item.scenario_id) || item.scenario_id });
  });
  fillFilterSelect(scenario, options, "全部");
  const maps = taskFilterMapChoices(scenario.value).map((id) => ({ value: id, label: id }));
  fillFilterSelect(map, maps, "全部");
}

function taskInView(item) {
  if (taskView === "history") {
    return true;
  }
  if (taskAlive(item.status)) {
    return true;
  }
  if (item.status !== "done" && item.status !== "failed" && item.status !== "cancelled") {
    return false;
  }
  const at = Date.parse(item.updated_at || "");
  return Number.isFinite(at) && Date.now() - at < 10 * 60 * 1000;
}

function taskMatchesFilters(item) {
  const status = document.querySelector("#taskFilterStatus").value;
  if (status && taskDisplayStatus(item) !== status) {
    return false;
  }
  const scenario = document.querySelector("#taskFilterScenario").value;
  if (scenario && item.scenario_id !== scenario) {
    return false;
  }
  if (!taskOnMap(item, document.querySelector("#taskFilterMap").value)) {
    return false;
  }
  if (taskView === "history") {
    const query = document.querySelector("#taskHistoryQuery").value.trim().toLowerCase();
    if (query) {
      const blob = [item.name, item.robot, taskStatusLabel(item.status), taskDisplayStatusLabel(item), scenarioName(item.scenario_id)].join(" ").toLowerCase();
      return blob.includes(query);
    }
  }
  return true;
}

function taskShown(item) {
  return taskInView(item) && taskMatchesFilters(item);
}

function robotOptions(selected, groupID) {
  let names = Object.keys(robotsByName);
  const gid = String(groupID || "").trim();
  if (gid) {
    const group = robotGroups.find((item) => item.id === gid);
    const allow = new Set((group && group.members) || []);
    names = names.filter((name) => allow.has(name));
  }
  names.sort();
  const blank = `<option value="">不指定</option>`;
  const selectedOk = !selected || names.includes(selected);
  const extra = selected && !selectedOk ? `<option value="${esc(selected)}" selected>${esc(selected)}（不在组内）</option>` : "";
  return blank + extra + names.map((name) => `<option value="${esc(name)}" ${name === selected ? "selected" : ""}>${esc(name)}</option>`).join("");
}

function robotGroupOptions(selected) {
  const blank = `<option value="">不限组</option>`;
  return blank + (robotGroups || []).map((item) => {
    const label = item.name ? `${item.name}（${(item.members || []).length} 台）` : item.id;
    return `<option value="${esc(item.id)}" ${item.id === selected ? "selected" : ""}>${esc(label)}</option>`;
  }).join("");
}

function robotGroupName(id) {
  if (!id) {
    return "不限组";
  }
  const group = (robotGroups || []).find((item) => item.id === id);
  return group ? (group.name || group.id) : id;
}

function scenarioOptions(selected) {
  const items = scenarioList.scenarios || [];
  let extra = "";
  if (selected && !items.some((item) => item.id === selected)) {
    extra = `<option value="${esc(selected)}">${esc(selected)}</option>`;
  }
  if (!items.length && !extra) {
    return `<option value="">还没有场景</option>`;
  }
  return extra + items.map((item) => `<option value="${esc(item.id)}" ${item.id === selected ? "selected" : ""}>${esc(item.name || item.id)}</option>`).join("");
}

function scenarioName(id) {
  const found = (scenarioList.scenarios || []).find((item) => item.id === id);
  return found ? (found.name || found.id) : (id || "");
}

function addActionRow(action) {
  const row = document.createElement("div");
  const known = taskActionTypes.some((item) => action && item.id === action.type);
  const typeValue = action && known ? action.type : "pick";
  row.className = "task-action" + (typeValue === "wait" ? " wait" : "");
  const options = taskActionTypes.map((item) => `<option value="${esc(item.id)}" ${typeValue === item.id ? "selected" : ""}>${esc(item.label)}</option>`).join("");
  row.innerHTML = `
    <label>类型
      <select class="act-type">${options}</select>
    </label>
    <label class="move-only">库位名称
      <span class="slot-line">
        <input class="act-node" maxlength="80" value="${esc(action && action.node_id || "")}" placeholder="库位名称">
        <button type="button" class="ghost act-slot">快捷输入</button>
      </span>
    </label>
    <label class="wait-only">等待时长（秒）
      <input class="act-seconds" type="number" min="1" max="86400" step="any" value="${action && action.seconds ? action.seconds : 5}">
    </label>
    <button type="button" class="ghost act-remove">删除</button>
    <div class="caps"></div>`;
  const type = row.querySelector(".act-type");
  const caps = row.querySelector(".caps");
  const selected = new Set((action && action.capabilities) || []);
  const renderCaps = () => {
    const options = capOptions[type.value] || [];
    caps.innerHTML = options.map(([id, label]) => {
      const on = selected.has(id) || (type.value === "hook" && id === "hook.lock" && !selected.has("hook.unlock") && !selected.has("hook.lock"));
      return `<label class="check"><input type="checkbox" value="${esc(id)}" ${on ? "checked" : ""}>${esc(label)}</label>`;
    }).join("");
    if (type.value === "hook") {
      caps.querySelectorAll("input").forEach((input) => {
        input.addEventListener("change", () => {
          if (!input.checked) {
            const other = [...caps.querySelectorAll("input")].find((item) => item !== input);
            if (other && ![...caps.querySelectorAll("input")].some((item) => item.checked)) {
              input.checked = true;
            }
            return;
          }
          caps.querySelectorAll("input").forEach((item) => {
            if (item !== input) {
              item.checked = false;
            }
          });
        });
      });
    }
  };
  const sync = () => {
    row.classList.toggle("wait", type.value === "wait");
    renderCaps();
  };
  type.addEventListener("change", sync);
  sync();
  row.querySelector(".act-remove").addEventListener("click", () => row.remove());
  row.querySelector(".act-slot").addEventListener("click", () => openSlotPicker(row.querySelector(".act-node")));
  taskActions.appendChild(row);
}

function closeSlotPicker() {
  document.querySelector("#slotPicker").hidden = true;
  taskTemplateDialog.classList.remove("with-picker");
  slotTarget = null;
}

function renderSlotNames() {
  const query = document.querySelector("#slotFilter").value.trim().toLowerCase();
  const mapID = document.querySelector("#slotMap").value;
  const stations = allowedStations();
  const names = slotChoices.filter((item) => (!mapID || item.map_id === mapID) && (!stations || !item.station || stations.has(item.station)) && (!query || item.name.toLowerCase().includes(query) || item.id.toLowerCase().includes(query) || String(item.station || "").toLowerCase().includes(query)));
  const box = document.querySelector("#slotNames");
  if (!names.length) {
    box.innerHTML = `<p class="muted">没有匹配的库位。</p>`;
    return;
  }
  const groups = [];
  names.forEach((item) => {
    const key = item.map_id + "\n" + (item.station || item.id);
    const last = groups[groups.length - 1];
    if (last && last.key === key) {
      last.items.push(item);
      last.layers = Math.max(last.layers, Number(item.layers) || 1);
    } else {
      groups.push({ key, items: [item], layers: Number(item.layers) || 1 });
    }
  });
  const button = (item, stacked) => {
    const level = stacked && item.level ? `<i>第${item.level}层</i>` : "";
    return `<button type="button" class="pose-point" data-slot-name="${esc(item.name)}" title="${esc(item.map_id + " " + item.name)}">${level}<span>${esc(item.name)}</span></button>`;
  };
  const stacks = groups.filter((group) => group.layers > 1);
  const ground = groups.filter((group) => group.layers <= 1);
  const searching = query !== "";
  const section = (id, title, count, body, klass) => {
    const open = searching || slotSectionOpen[id] ? "open" : "";
    return `<details data-slot-fold="${id}" ${open}><summary>${title}<i>${count}</i></summary><div class="${klass}">${body}</div></details>`;
  };
  const sections = [
    stacks.length ? section("stack", "堆高", stacks.reduce((sum, group) => sum + group.items.length, 0), stacks.map((group) => `<div class="slot-stack"><span class="slot-stack-tag">${group.layers}层</span>${group.items.map((item) => button(item, true)).join("")}</div>`).join(""), "slot-stacks") : "",
    ground.length ? section("ground", "地面", ground.reduce((sum, group) => sum + group.items.length, 0), ground.map((group) => group.items.map((item) => button(item, false)).join("")).join(""), "slot-ground") : "",
  ].join("");
  box.innerHTML = `<div class="slot-board">${sections}</div>`;
}

async function loadSlotNames() {
  const scenario = document.querySelector("#taskTemplateScenario").value;
  const box = document.querySelector("#slotNames");
  if (!scenario) {
    slotChoices = [];
    box.innerHTML = `<p class="muted">请先选择场景</p>`;
    return;
  }
  box.innerHTML = `<p class="muted">正在读取库位</p>`;
  const data = await api("GET", "/api/scenarios/" + encodeURIComponent(scenario) + "/slot-names");
  const maps = data.maps || [];
  slotChoices = data.slots || [];
  const mapSelect = document.querySelector("#slotMap");
  const current = mapSelect.value;
  mapSelect.innerHTML = `<option value="">全部地图</option>` + maps.map((id) => `<option value="${esc(id)}">${esc(id)}</option>`).join("");
  if ([...mapSelect.options].some((item) => item.value === current)) {
    mapSelect.value = current;
  }
  renderSlotNames();
}

function openSlotPicker(input) {
  const scenario = document.querySelector("#taskTemplateScenario").value;
  if (!scenario) {
    showNotice("请先选择场景", false);
    return;
  }
  const picker = document.querySelector("#slotPicker");
  if (!picker.hidden && slotTarget === input) {
    closeSlotPicker();
    return;
  }
  slotTarget = input;
  const show = picker.hidden;
  picker.hidden = false;
  taskTemplateDialog.classList.add("with-picker");
  if (show) {
    document.querySelector("#slotFilter").value = "";
    run(loadSlotNames);
  }
}

function allowedStations() {
  const robot = document.querySelector("#taskTemplateRobot");
  const info = robot && robotsByName[robot.value];
  const profile = info && vehicleProfiles[info.type];
  if (!profile || !profile.stations || !profile.stations.length) {
    return null;
  }
  return new Set(profile.stations);
}

function readActionRows() {
  return [...taskActions.querySelectorAll(".task-action")].map((row) => {
    const type = row.querySelector(".act-type").value;
    const capabilities = [...row.querySelectorAll(".caps input:checked")].map((input) => input.value);
    return {
      type,
      node_id: type === "wait" ? "" : row.querySelector(".act-node").value.trim(),
      seconds: type === "wait" ? Number(row.querySelector(".act-seconds").value) : 0,
      capabilities: type === "wait" ? [] : capabilities,
    };
  });
}

function compareTaskCreated(a, b) {
  const ta = a.created_at || "";
  const tb = b.created_at || "";
  if (ta !== tb) {
    return ta < tb ? 1 : -1;
  }
  return Number(b.id) - Number(a.id);
}

const forwardPlanAlerts = new Set();

function showPlanDialog(title, message) {
  const dialog = document.querySelector("#planMessageDialog");
  const titleEl = document.querySelector("#planMessageTitle");
  const bodyEl = document.querySelector("#planMessageBody");
  if (!dialog || typeof dialog.showModal !== "function" || !titleEl || !bodyEl) {
    showNotice(message, false);
    return;
  }
  titleEl.textContent = title || "提示";
  bodyEl.textContent = message || "";
  if (!dialog.open) {
    dialog.showModal();
  }
}

function noteForwardPlanFailure(taskID, message) {
  const text = String(message || "");
  if (!text.includes("前向规划")) {
    return false;
  }
  const key = String(taskID || "") + ":" + text;
  if (forwardPlanAlerts.has(key)) {
    return false;
  }
  forwardPlanAlerts.add(key);
  showPlanDialog("前向规划", text);
  return true;
}

function forwardPlanTexts(action) {
  const out = [];
  if (!action) {
    return out;
  }
  if (action.detail && String(action.detail).includes("前向规划")) {
    out.push(String(action.detail));
  }
  let body = action.progress;
  if (typeof body === "string" && body) {
    try {
      body = JSON.parse(body);
    } catch (err) {
      body = null;
    }
  }
  ((body && body.steps) || []).forEach((step) => {
    if (step && step.detail && String(step.detail).includes("前向规划")) {
      out.push(String(step.detail));
    }
  });
  return out;
}

function scanForwardPlanFailures(tasks) {
  (tasks || []).forEach((task) => {
    (task.atomics || []).forEach((action) => {
      forwardPlanTexts(action).forEach((text) => noteForwardPlanFailure(task.id, text));
    });
  });
}

function renderTaskBoard(templates, tasks) {
  taskTemplates = templates || [];
  taskBoardTasks = tasks || [];
  scanForwardPlanFailures(taskBoardTasks);
  ensureTaskMapCatalogs();
  syncTaskFilterOptions();
  const inView = taskBoardTasks.filter(taskInView);
  const shown = inView.filter(taskMatchesFilters);
  if (taskView === "history") {
    shown.sort(compareTaskCreated);
  }
  shown.forEach((item) => {
    const id = String(item.id);
    if (taskAlive(item.status) && !taskFoldTouched.has(id)) {
      openTaskIDs.add(id);
    }
  });
  const narrowed = shown.length === inView.length ? String(shown.length) : `${shown.length}/${inView.length}`;
  const viewText = taskView === "history"
    ? `历史 ${narrowed} 条，按创建时间从新到旧`
    : `当前 ${narrowed} 条，完成或失败后保留 10 分钟`;
  const foldAll = document.querySelector("#taskFoldAll");
  if (foldAll) {
    foldAll.disabled = !shown.some((item) => openTaskIDs.has(String(item.id)));
  }
  document.querySelector("#taskSummary").textContent = `模板 ${taskTemplates.length} 个，${viewText}`;
  taskTemplateRows.innerHTML = taskTemplates.map((item) => {
    const names = (item.actions || []).map(describeAction).join(" → ") || "没有动作";
    return `<tr>
      <td>${esc(item.name)}</td>
      <td>${esc(scenarioName(item.scenario_id))}</td>
      <td>${esc(robotGroupName(item.robot_group))}</td>
      <td>${esc(names)}</td>
      <td>${item.loop ? "循环" : "单次"}</td>
      <td>${item.priority}</td>
      <td class="ops">
        <button type="button" data-task-create="${item.id}">创建任务</button>
        <button type="button" data-task-edit="${item.id}">编辑</button>
        <button type="button" data-task-loop="${item.id}" data-loop="${item.loop ? "0" : "1"}">${item.loop ? "取消循环" : "设为循环"}</button>
        <button type="button" data-task-delete="${item.id}" class="danger">删除</button>
      </td>
    </tr>`;
  }).join("") || `<tr><td colspan="7">还没有任务模板。</td></tr>`;
  taskRows.innerHTML = shown.map((item) => {
    const done = (item.atomics || []).filter((action) => action.status === "done").length;
    const total = (item.atomics || []).length;
    const alive = taskAlive(item.status);
    const open = openTaskIDs.has(String(item.id));
    const priority = alive
      ? `<span class="priority-nudge">
          <button type="button" data-priority-up="${item.id}" data-priority="${item.priority}" ${item.priority >= 100 ? "disabled" : ""} title="提高优先级">▲</button>
          <span>${item.priority}</span>
          <button type="button" data-priority-down="${item.id}" data-priority="${item.priority}" ${item.priority <= 0 ? "disabled" : ""} title="降低优先级">▼</button>
        </span>`
      : esc(String(item.priority));
    const held = (item.atomics || []).some((action) => action.status === "hold");
    const canHold = held && !vehicleExecuting(item.robot);
    const ops = alive
      ? `${canHold ? `<button type="button" data-task-hold="${item.id}">继续执行</button><button type="button" data-task-finish="${item.id}">强制完成</button>` : ""}
        <button type="button" data-run-loop="${item.id}" data-loop="${item.loop ? "0" : "1"}">${item.loop ? "取消循环" : "设为循环"}</button>
        <button type="button" data-task-cancel="${item.id}" class="danger">取消任务</button>`
      : "";
    const fold = open ? renderAtomics(item) : "";
    return `<tr>
      <td><button type="button" class="ghost fold" data-task-fold="${item.id}">${open ? "收起" : "展开"}</button>${esc(item.name)}</td>
      <td>${esc(scenarioName(item.scenario_id))}</td>
      <td>${esc(item.robot || "待分配")}</td>
      <td>${done}/${total}${item.loop ? " · 循环" : " · 单次"}</td>
      <td>${priority}</td>
      <td>${esc(taskDisplayStatusLabel(item))}</td>
      <td class="when">${esc(formatTime(item.created_at))}</td>
      <td class="ops">${ops}</td>
    </tr>${fold}`;
  }).join("") || `<tr><td colspan="8">${inView.length ? "没有匹配的任务。" : (taskView === "history" ? "没有历史任务。" : "当前没有任务。完成后的任务会在这里再留 10 分钟，更早的到历史里查。")}</td></tr>`;
}

function vehicleExecuting(name) {
  const robot = robotsByName[name];
  if (!robot) {
    return false;
  }
  if (robot.agv_state === "Error" || robot.failed_action) {
    return false;
  }
  return !!(robot.driving || robot.agv_state === "Working");
}

function formatTime(value) {
  if (!value) {
    return "—";
  }
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return value;
  }
  const pad = (n) => String(n).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

function holdProgressHTML(raw) {
  if (!raw) {
    return "";
  }
  let body = raw;
  if (typeof raw === "string") {
    try {
      body = JSON.parse(raw);
    } catch (err) {
      return "";
    }
  }
  const steps = (body && body.steps) || [];
  if (!steps.length) {
    return "";
  }
  const text = { wait: "待执行", run: "进行中", done: "完成", fail: "失败", skip: "已跳过" };
  return `<div class="hold-progress">${steps.map((step) => `<span class="hold-step ${esc(step.state || "")}">${esc(step.name || "")} ${esc(text[step.state] || step.state || "")}</span>`).join("")}</div>`;
}

function actionOrderLines(action) {
  const lines = (action.orders || []).filter((item) => item && item.order_id);
  if (!lines.length && action.order_id) {
    lines.push({ order_id: action.order_id, sent_at: action.order_updated_at || "" });
  }
  return lines;
}

function renderAtomics(item) {
  const rows = [];
  (item.atomics || []).forEach((action, index) => {
    const lines = actionOrderLines(action);
    const param = action.type === "wait" ? action.seconds + " 秒" : (action.node_id || "");
    const detail = action.detail ? `<div class="muted">${esc(action.detail)}</div>` : "";
    const progress = holdProgressHTML(action.progress);
    const first = lines[0] || {};
    const firstNote = lines.length > 1 && first.result === "failed" ? `<div class="muted">执行失败</div>` : "";
    rows.push(`<tr>
      <td>${index + 1}</td>
      <td>${esc(actionLabel(action.type))}</td>
      <td>${esc(param)}</td>
      <td>${esc(atomicStatusLabel(action.status))}${detail}${progress}</td>
      <td>${esc(first.order_id || action.order_id || "—")}${firstNote}</td>
      <td class="when">${esc(formatTime(first.sent_at || action.order_updated_at))}</td>
      <td><button type="button" class="ghost" data-order-view="${item.id}" data-atomic="${action.id}">报文</button></td>
    </tr>`);
    lines.slice(1).forEach((line) => {
      rows.push(`<tr class="order-follow">
        <td>${index + 1}</td>
        <td>继续</td>
        <td></td>
        <td>${esc(orderStateLabel(line))}</td>
        <td>${esc(line.order_id)}</td>
        <td class="when">${esc(formatTime(line.sent_at))}</td>
        <td><button type="button" class="ghost" data-order-view="${item.id}" data-atomic="${action.id}">报文</button></td>
      </tr>`);
    });
  });
  const body = rows.join("") || `<tr><td colspan="7">没有原子任务。</td></tr>`;
  return `<tr class="atomic-fold"><td colspan="8">
    <table class="atomic-table">
      <thead><tr><th>序号</th><th>动作</th><th>参数</th><th>状态</th><th>订单</th><th>更新时间</th><th></th></tr></thead>
      <tbody>${body}</tbody>
    </table>
  </td></tr>`;
}

function taskPanelEditing() {
  const el = document.activeElement;
  return !!(el && document.querySelector("#taskPanel").contains(el) && el.matches("input, textarea, select"));
}

let taskOrderView = null; // { taskID, atomicID, selected }

async function loadTasks(force) {
  // 订单报文弹窗打开时仍刷新任务板；否则卸货已完成后界面会一直停在「执行中」。
  const taskSettingsDialog = document.querySelector("#taskSettingsDialog");
  if (!force && (taskTemplateDialog.open || taskCreateDialog.open || (taskSettingsDialog && taskSettingsDialog.open) || taskPanelEditing())) {
    return;
  }
  // 模板很少变：轮询只拉任务，模板最多 30s 刷一次，减轻 DB 锁排队。
  const needTemplates = force || !taskTemplates.length || (Date.now() - taskTemplatesFetchedAt > 30000);
  let templates = { templates: taskTemplates, action_types: taskActionTypes };
  let tasks;
  if (needTemplates) {
    [templates, tasks] = await Promise.all([
      api("GET", "/api/task-templates"),
      api("GET", "/api/tasks"),
    ]);
    taskTemplatesFetchedAt = Date.now();
  } else {
    tasks = await api("GET", "/api/tasks");
  }
  if (templates.action_types && templates.action_types.length) {
    taskActionTypes = templates.action_types;
  }
  renderTaskBoard(templates.templates, tasks.tasks);
  if (taskOrderDialog.open && taskOrderView) {
    await refreshOrderMessages(false);
  }
}

function syncTemplateRobotOptions(selectedRobot) {
  const groupID = document.querySelector("#taskTemplateGroup").value;
  const robotSelect = document.querySelector("#taskTemplateRobot");
  const keep = selectedRobot !== undefined ? selectedRobot : robotSelect.value;
  robotSelect.innerHTML = robotOptions(keep, groupID);
}

function openTemplateDialog(template) {
  editingTemplate = template ? template.id : 0;
  document.querySelector("#taskTemplateTitle").textContent = template ? "编辑任务模板" : "新增任务模板";
  document.querySelector("#taskTemplateName").value = template ? template.name : "";
  document.querySelector("#taskTemplateScenario").innerHTML = scenarioOptions(template ? template.scenario_id : "");
  document.querySelector("#taskTemplateGroup").innerHTML = robotGroupOptions(template ? template.robot_group : "");
  syncTemplateRobotOptions(template ? template.robot : "");
  const robotSelect = document.querySelector("#taskTemplateRobot");
  robotSelect.onchange = () => {
    if (!document.querySelector("#slotPicker").hidden) {
      renderSlotNames();
    }
  };
  closeSlotPicker();
  document.querySelector("#taskTemplatePriority").value = template ? template.priority : 0;
  document.querySelector("#taskTemplateLoop").checked = !!(template && template.loop);
  taskActions.innerHTML = "";
  (template && template.actions && template.actions.length ? template.actions : [{ type: "pick", x: 0, y: 0, theta: 0 }]).forEach(addActionRow);
  taskTemplateDialog.showModal();
}

document.querySelector("#taskTemplateGroup").addEventListener("change", () => {
  syncTemplateRobotOptions();
});
document.querySelector("#taskTemplateAdd").addEventListener("click", () => openTemplateDialog(null));

function emptyWmsClient() {
  return {
    client_id: "",
    allowed: true,
    callbacks: { task_status: "", heartbeat: "", resource_ctrl: "", exception: "", task_signal: "" },
    status_push: { on_change: true, timed: false, interval_sec: 5 },
    heartbeat: { enabled: false, interval_sec: 10 },
  };
}

function renderWmsClientEditor(clients) {
  const box = document.querySelector("#wmsClientRows");
  const items = (clients && clients.length) ? clients : [];
  box.innerHTML = items.map((c, index) => {
    const cb = c.callbacks || {};
    const sp = c.status_push || {};
    const hb = c.heartbeat || {};
    return `<div class="wms-client-card" data-wms-index="${index}">
      <div class="wms-client-top">
        <label class="wms-id">ClientId
          <input data-wms-id maxlength="64" value="${esc(c.client_id || "")}" required autocomplete="off" placeholder="如 wms-prod">
        </label>
        <label class="switch">
          <input type="checkbox" data-wms-allowed ${c.allowed ? "checked" : ""}>
          <span>允许创建任务</span>
        </label>
        <button type="button" class="danger ghost" data-wms-remove="${index}">删除</button>
      </div>
      <div class="wms-client-body">
        <p class="wms-sec-title">回调地址（完整 URL；留空不推送）</p>
        <div class="wms-callback-grid">
          <label>任务状态反馈
            <input data-wms-cb="task_status" value="${esc(cb.task_status || "")}" placeholder="http://ip:port/external/v2.0/task/status" autocomplete="off">
          </label>
          <label>设备心跳
            <input data-wms-cb="heartbeat" value="${esc(cb.heartbeat || "")}" placeholder="http://ip:port/..." autocomplete="off">
          </label>
          <label>资源控制
            <input data-wms-cb="resource_ctrl" value="${esc(cb.resource_ctrl || "")}" placeholder="http://ip:port/external/v2.0/resource/ctrl" autocomplete="off">
          </label>
          <label>异常事件
            <input data-wms-cb="exception" value="${esc(cb.exception || "")}" placeholder="http://ip:port/..." autocomplete="off">
          </label>
          <label>任务信号
            <input data-wms-cb="task_signal" value="${esc(cb.task_signal || "")}" placeholder="http://ip:port/..." autocomplete="off">
          </label>
        </div>
        <p class="wms-sec-title">推送策略</p>
        <div class="wms-push-grid">
          <div class="wms-push-item">
            <label class="switch">
              <input type="checkbox" data-wms-on-change ${sp.on_change !== false ? "checked" : ""}>
              <span>状态变化后推送</span>
            </label>
          </div>
          <div class="wms-push-item">
            <label class="switch">
              <input type="checkbox" data-wms-timed ${sp.timed ? "checked" : ""}>
              <span>定时推送状态</span>
            </label>
            <label class="freq">秒
              <input type="number" data-wms-status-iv min="1" step="1" value="${esc(String(sp.interval_sec || 5))}">
            </label>
          </div>
          <div class="wms-push-item">
            <label class="switch">
              <input type="checkbox" data-wms-hb ${hb.enabled ? "checked" : ""}>
              <span>推送心跳</span>
            </label>
            <label class="freq">秒
              <input type="number" data-wms-hb-iv min="1" step="1" value="${esc(String(hb.interval_sec || 10))}">
            </label>
          </div>
        </div>
      </div>
    </div>`;
  }).join("") || `<p class="wms-empty">还没有 Client。点右上角「新增 Client」添加；列表为空时不限制建单 ClientId。</p>`;
}

function readWmsClientEditor() {
  return Array.from(document.querySelectorAll("#wmsClientRows .wms-client-card")).map((card) => {
    const callbacks = {};
    card.querySelectorAll("[data-wms-cb]").forEach((el) => {
      callbacks[el.dataset.wmsCb] = el.value.trim();
    });
    return {
      client_id: card.querySelector("[data-wms-id]").value.trim(),
      allowed: card.querySelector("[data-wms-allowed]").checked,
      callbacks,
      status_push: {
        on_change: card.querySelector("[data-wms-on-change]").checked,
        timed: card.querySelector("[data-wms-timed]").checked,
        interval_sec: Number(card.querySelector("[data-wms-status-iv]").value) || 1,
      },
      heartbeat: {
        enabled: card.querySelector("[data-wms-hb]").checked,
        interval_sec: Number(card.querySelector("[data-wms-hb-iv]").value) || 1,
      },
    };
  }).filter((item) => item.client_id);
}

async function openTaskSettings() {
  const data = await api("GET", "/api/wms-settings");
  const wms = data.wms || {};
  document.querySelector("#wmsEnabled").checked = !!wms.enabled;
  document.querySelector("#wmsTimeout").value = wms.timeout_ms || 5000;
  const sel = document.querySelector("#wmsScenario");
  const scenarios = scenarioList.scenarios || [];
  sel.innerHTML = `<option value="">（请选择）</option>` + scenarios.map((item) => {
    const on = item.id === wms.default_scenario_id ? " selected" : "";
    return `<option value="${esc(item.id)}"${on}>${esc(item.name || item.id)}</option>`;
  }).join("");
  if (!scenarios.length) {
    try {
      const fresh = await api("GET", "/api/scenarios");
      scenarioList = fresh;
      const items = fresh.scenarios || [];
      sel.innerHTML = `<option value="">（请选择）</option>` + items.map((item) => {
        const on = item.id === wms.default_scenario_id ? " selected" : "";
        return `<option value="${esc(item.id)}"${on}>${esc(item.name || item.id)}</option>`;
      }).join("");
    } catch (_) {}
  }
  renderWmsClientEditor(wms.clients || []);
  document.querySelector("#taskSettingsDialog").showModal();
}

document.querySelector("#taskSettings").addEventListener("click", () => {
  run(openTaskSettings);
});
function closeTaskSettings() {
  document.querySelector("#taskSettingsDialog").close();
}
document.querySelector("#taskSettingsCancel").addEventListener("click", closeTaskSettings);
document.querySelector("#taskSettingsCancel2").addEventListener("click", closeTaskSettings);
document.querySelector("#wmsClientAdd").addEventListener("click", () => {
  const cur = readWmsClientEditor();
  cur.push(emptyWmsClient());
  renderWmsClientEditor(cur);
});
document.querySelector("#wmsClientRows").addEventListener("click", (event) => {
  const button = event.target.closest("[data-wms-remove]");
  if (!button) {
    return;
  }
  const cur = readWmsClientEditor();
  cur.splice(Number(button.dataset.wmsRemove), 1);
  renderWmsClientEditor(cur);
});
document.querySelector("#taskSettingsForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const clients = readWmsClientEditor();
  for (const c of clients) {
    if (c.status_push.timed && c.status_push.interval_sec < 1) {
      showNotice("状态定时推送频率最小 1 秒", false);
      return;
    }
    if (c.heartbeat.enabled && c.heartbeat.interval_sec < 1) {
      showNotice("心跳推送频率最小 1 秒", false);
      return;
    }
  }
  const body = {
    wms: {
      enabled: document.querySelector("#wmsEnabled").checked,
      default_scenario_id: document.querySelector("#wmsScenario").value.trim(),
      timeout_ms: Number(document.querySelector("#wmsTimeout").value) || 5000,
      clients,
    },
  };
  run(async () => {
    await api("PUT", "/api/wms-settings", body);
    document.querySelector("#taskSettingsDialog").close();
    showNotice("任务设置已保存", true);
  });
});

function renderRobotGroupEditor(groups) {
  const box = document.querySelector("#robotGroupRows");
  const names = Object.keys(robotsByName).sort();
  const items = (groups && groups.length) ? groups : [{ id: "", name: "", members: [] }];
  box.innerHTML = items.map((group, index) => {
    const checks = names.map((name) => {
      const on = (group.members || []).includes(name);
      return `<label class="check"><input type="checkbox" data-group-member="${esc(name)}" ${on ? "checked" : ""}> ${esc(name)}</label>`;
    }).join("") || `<p class="muted">还没有车辆可加入组。</p>`;
    return `<div class="robot-group-card" data-group-index="${index}">
      <div class="task-meta">
        <label>名称
          <input data-group-name maxlength="40" value="${esc(group.name || "")}" required autocomplete="off">
        </label>
        <label>标识
          <input data-group-id maxlength="64" value="${esc(group.id || "")}" placeholder="可留空自动生成" autocomplete="off">
        </label>
        <button type="button" class="danger ghost" data-group-remove="${index}">删除</button>
      </div>
      <div class="robot-group-members">${checks}</div>
    </div>`;
  }).join("");
}

function readRobotGroupEditor() {
  return Array.from(document.querySelectorAll("#robotGroupRows .robot-group-card")).map((card) => {
    const members = Array.from(card.querySelectorAll("input[data-group-member]:checked")).map((el) => el.dataset.groupMember);
    return {
      id: card.querySelector("[data-group-id]").value.trim(),
      name: card.querySelector("[data-group-name]").value.trim(),
      members,
    };
  }).filter((item) => item.name || item.id || (item.members && item.members.length));
}

document.querySelector("#robotGroupEdit").addEventListener("click", () => {
  renderRobotGroupEditor(robotGroups);
  document.querySelector("#robotGroupDialog").showModal();
});
document.querySelector("#robotGroupCancel").addEventListener("click", () => {
  document.querySelector("#robotGroupDialog").close();
});
document.querySelector("#robotGroupAdd").addEventListener("click", () => {
  const cur = readRobotGroupEditor();
  cur.push({ id: "", name: "", members: [] });
  renderRobotGroupEditor(cur);
});
document.querySelector("#robotGroupRows").addEventListener("click", (event) => {
  const button = event.target.closest("[data-group-remove]");
  if (!button) {
    return;
  }
  const cur = readRobotGroupEditor();
  cur.splice(Number(button.dataset.groupRemove), 1);
  renderRobotGroupEditor(cur);
});
document.querySelector("#robotGroupForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const groups = readRobotGroupEditor();
  run(async () => {
    const data = await api("PUT", "/api/robot-groups", { groups });
    robotGroups = data.groups || [];
    lastRobotKey = "";
    document.querySelector("#robotGroupDialog").close();
    showNotice("机器人组已保存", true);
    await load();
  });
});
document.querySelector("#taskActionAdd").addEventListener("click", () => {
  closeSlotPicker();
  addActionRow({ type: "pick", x: 0, y: 0, theta: 0 });
});
document.querySelector("#taskTemplateCancel").addEventListener("click", () => taskTemplateDialog.close());
document.querySelector("#taskTemplateScenario").addEventListener("change", () => {
  if (!document.querySelector("#slotPicker").hidden) {
    document.querySelector("#slotMap").value = "";
    run(loadSlotNames);
  }
});
document.querySelector("#slotMap").addEventListener("change", renderSlotNames);
document.querySelector("#slotFilter").addEventListener("input", renderSlotNames);
document.querySelector("#slotNames").addEventListener("toggle", (event) => {
  const fold = event.target;
  if (!fold.dataset || !fold.dataset.slotFold) {
    return;
  }
  slotSectionOpen[fold.dataset.slotFold] = fold.open;
}, true);
document.querySelector("#slotNames").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-slot-name]");
  if (!button || !slotTarget) {
    return;
  }
  slotTarget.value = button.dataset.slotName;
});
document.querySelector("#taskCreateCancel").addEventListener("click", () => taskCreateDialog.close());

document.querySelector("#taskTemplateForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const body = {
    name: document.querySelector("#taskTemplateName").value.trim(),
    scenario_id: document.querySelector("#taskTemplateScenario").value,
    robot_group: document.querySelector("#taskTemplateGroup").value,
    robot: document.querySelector("#taskTemplateRobot").value,
    priority: Number(document.querySelector("#taskTemplatePriority").value),
    loop: document.querySelector("#taskTemplateLoop").checked,
    actions: readActionRows(),
  };
  const id = editingTemplate;
  run(async () => {
    if (id) {
      await api("PUT", "/api/task-templates/" + id, body);
      showNotice("模板已更新", true);
    } else {
      await api("POST", "/api/task-templates", body);
      showNotice("模板已保存", true);
    }
    taskTemplateDialog.close();
    await loadTasks(true);
  });
});

taskTemplateRows.addEventListener("click", (event) => {
  const button = event.target.closest("button");
  if (!button) {
    return;
  }
  if (button.dataset.taskEdit) {
    const template = taskTemplates.find((item) => String(item.id) === button.dataset.taskEdit);
    if (template) {
      openTemplateDialog(template);
    }
    return;
  }
  if (button.dataset.taskCreate) {
    creatingTemplate = Number(button.dataset.taskCreate);
    const template = taskTemplates.find((item) => item.id === creatingTemplate);
    document.querySelector("#taskCreateName").textContent = template ? template.name : "";
    document.querySelector("#taskCreateScenario").textContent = template ? "场景：" + scenarioName(template.scenario_id) : "";
    document.querySelector("#taskCreateLoop").checked = !!(template && template.loop);
    const preferred = template && template.robot && robotsByName[template.robot] ? template.robot : "";
    const groupID = template ? template.robot_group : "";
    document.querySelector("#taskCreateGroup").textContent = groupID
      ? "机器人组：" + robotGroupName(groupID)
      : "机器人组：不限";
    document.querySelector("#taskCreateRobot").innerHTML = robotOptions(preferred, groupID);
    document.querySelector("#taskCreatePriority").value = template ? template.priority : 0;
    taskCreateDialog.showModal();
    return;
  }
  // 确认框必须在 run() 外：busy 时 run 会直接返回，原先把 confirm 放里面会导致点删除完全没反应。
  if (button.dataset.taskDelete) {
    if (!confirm("删除这个任务模板？已经创建的任务会保留。")) {
      return;
    }
    const id = button.dataset.taskDelete;
    run(async () => {
      await api("DELETE", "/api/task-templates/" + id);
      showNotice("模板已删除", true);
      await loadTasks(true);
    });
    return;
  }
  if (button.dataset.taskLoop) {
    run(async () => {
      await api("POST", "/api/task-templates/" + button.dataset.taskLoop + "/loop", { loop: button.dataset.loop === "1" });
      showNotice(button.dataset.loop === "1" ? "模板已设为循环，只影响之后创建的任务" : "模板已取消循环，只影响之后创建的任务", true);
      await loadTasks(true);
    });
  }
});

document.querySelector("#taskCreateForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const templateID = creatingTemplate;
  const submit = event.submitter || document.querySelector("#taskCreateForm button[type='submit']");
  run(async () => {
    if (submit) {
      submit.disabled = true;
      submit.textContent = "创建中…";
    }
    try {
      await api("POST", "/api/tasks", {
        template_id: templateID,
        robot: document.querySelector("#taskCreateRobot").value,
        priority: Number(document.querySelector("#taskCreatePriority").value),
        loop: document.querySelector("#taskCreateLoop").checked,
      });
      taskCreateDialog.close();
      showNotice("任务已创建", true);
      await loadTasks(true);
    } finally {
      if (submit) {
        submit.disabled = false;
        submit.textContent = "创建";
      }
    }
  });
});

taskRows.addEventListener("click", (event) => {
  const button = event.target.closest("button");
  if (!button) {
    return;
  }
  if (button.dataset.taskFold) {
    const id = button.dataset.taskFold;
    taskFoldTouched.add(id);
    if (openTaskIDs.has(id)) {
      openTaskIDs.delete(id);
    } else {
      openTaskIDs.add(id);
    }
    renderTaskBoard(taskTemplates, taskBoardTasks);
    return;
  }
  run(async () => {
    if (button.dataset.orderView) {
      await showOrderMessages(button.dataset.orderView, button.dataset.atomic);
      return;
    }
    if (button.dataset.priorityUp || button.dataset.priorityDown) {
      const current = Number(button.dataset.priority);
      const next = button.dataset.priorityUp ? current + 1 : current - 1;
      if (next < 0 || next > 100) {
        return;
      }
      const id = button.dataset.priorityUp || button.dataset.priorityDown;
      await api("PUT", "/api/tasks/" + id + "/priority", { priority: next });
      showNotice("优先级已调整", true);
    } else if (button.dataset.runLoop) {
      await api("POST", "/api/tasks/" + button.dataset.runLoop + "/loop", { loop: button.dataset.loop === "1" });
      showNotice(button.dataset.loop === "1" ? "这条任务已设为循环" : "这条任务已取消循环", true);
    } else if (button.dataset.taskHold) {
      holdContinueTask = button.dataset.taskHold;
      document.querySelector("#holdContinueTarget").value = "node";
      document.querySelector("#holdContinueDialog").showModal();
    } else if (button.dataset.taskFinish) {
      holdFinishTask = button.dataset.taskFinish;
      document.querySelector("#holdFinishReset").checked = false;
      document.querySelector("#holdFinishClear").checked = false;
      document.querySelector("#holdFinishRelocate").checked = false;
      document.querySelector("#holdFinishDialog").showModal();
    } else if (button.dataset.taskCancel) {
      if (!confirm("取消这条任务？正在执行的动作会停掉。")) {
        return;
      }
      await api("POST", "/api/tasks/" + button.dataset.taskCancel + "/cancel");
      showNotice("任务已取消", true);
    }
    await loadTasks(true);
  });
});

document.querySelector("#holdContinueCancel").addEventListener("click", () => {
  document.querySelector("#holdContinueDialog").close();
});
document.querySelector("#holdContinueForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const id = holdContinueTask;
  const target = document.querySelector("#holdContinueTarget").value || "node";
  document.querySelector("#holdContinueDialog").close();
  const started = target === "park" ? "已开始继续执行，车辆将先回到待命点" : target === "forward" ? "已开始继续执行，将沿车头正方向重新规划" : "已开始继续执行，车辆将先回到上一节点";
  run(async () => {
    try {
      await api("POST", "/api/tasks/" + id + "/continue", { target, forward: target === "forward" });
      showNotice(started, true);
      await loadTasks(true);
    } catch (error) {
      if (!noteForwardPlanFailure(id, error.message)) {
        throw error;
      }
      await loadTasks(true);
    }
  });
});
document.querySelector("#holdFinishCancel").addEventListener("click", () => {
  document.querySelector("#holdFinishDialog").close();
});
document.querySelector("#holdFinishForm").addEventListener("submit", (event) => {
  event.preventDefault();
  const id = holdFinishTask;
  const reset = document.querySelector("#holdFinishReset").checked;
  const clear = document.querySelector("#holdFinishClear").checked;
  const relocate = document.querySelector("#holdFinishRelocate").checked;
  const task = taskBoardTasks.find((item) => String(item.id) === String(id));
  document.querySelector("#holdFinishDialog").close();
  if (relocate) {
    if (!task || !task.robot) {
      showNotice("这条任务没有车辆，不能重定位", false);
      return;
    }
    poseForFinish = { id, reset, clear };
    run(async () => {
      await openPose(task.robot);
      document.querySelector("#poseSave").textContent = "确认并完成";
      document.querySelector("#poseHint").textContent = "确认这个位置后，会按勾选先复位、清错，再重定位，然后把任务标成完成。";
    });
    return;
  }
  run(async () => {
    await api("POST", "/api/tasks/" + id + "/finish", { reset, clear, relocate: false });
    showNotice("任务已强制完成", true);
    await loadTasks(true);
  });
});

function orderBrief(item) {
  let body = null;
  try {
    body = JSON.parse(item.payload || "");
  } catch (err) {
    body = null;
  }
  const nodes = (body && body.nodes) || [];
  const edges = (body && body.edges) || [];
  const released = edges.filter((edge) => edge && edge.released).length;
  const start = nodes[0] && nodes[0].nodeId ? nodes[0].nodeId : "—";
  const end = (body && body.endNode && body.endNode.nodeId) || (nodes.length ? nodes[nodes.length - 1].nodeId : "—");
  const when = item.sent_at ? formatTime(item.sent_at) : "未下发";
  return {
    title: `${item.order_id} · 第 ${Number(item.update_id) + 1} 次`,
    meta: `${orderStateLabel(item)} · ${when}`,
    path: `${start} → ${end} · ${nodes.length} 点 · 已放行 ${released}/${edges.length} 边`,
    failed: item.result === "failed",
  };
}

function orderStateLabel(item) {
  if (item.result === "failed") {
    return "执行失败";
  }
  if (item.result === "done") {
    return "执行完成";
  }
  if (item.status === "sent" || item.result === "running") {
    return "执行中";
  }
  return "待下发";
}

function paintOrderList(selected) {
  const box = document.querySelector("#taskOrderList");
  if (!taskOrderItems.length) {
    box.innerHTML = `<p class="muted">还没有发给网关的订单。</p>`;
    return;
  }
  box.innerHTML = taskOrderItems.map((item, index) => {
    const brief = orderBrief(item);
    const on = String(index) === String(selected) ? " on" : "";
    return `<button type="button" class="order-row${on}${brief.failed ? " fail" : ""}" data-order-pick="${index}">
      <strong>${esc(brief.title)}</strong>
      <span class="order-state">${esc(brief.meta)}</span>
      <span>${esc(brief.path)}</span>
    </button>`;
  }).join("");
}

function showOrderDetail(index) {
  const item = taskOrderItems[Number(index)];
  if (taskOrderView) {
    taskOrderView.selected = String(index);
  }
  paintOrderList(index);
  const detail = document.querySelector("#taskOrderDetail");
  if (!item) {
    detail.textContent = "选择一条订单查看完整报文。";
    return;
  }
  let text = item.payload || "";
  try {
    text = JSON.stringify(JSON.parse(text), null, 2);
  } catch (err) {
    text = item.payload || "";
  }
  detail.textContent = text || "这条订单没有报文。";
}

async function refreshOrderMessages(resetSelection) {
  if (!taskOrderView) {
    return;
  }
  const selected = resetSelection ? "" : (taskOrderView.selected || "");
  const data = await api("GET", "/api/tasks/" + taskOrderView.taskID + "/atomics/" + taskOrderView.atomicID + "/orders");
  taskOrderItems = data.orders || [];
  if (selected === "" || !taskOrderItems[Number(selected)]) {
    taskOrderView.selected = "";
    paintOrderList("");
    document.querySelector("#taskOrderDetail").textContent = taskOrderItems.length ? "选择一条订单查看完整报文。" : "还没有发给网关的订单。";
    return;
  }
  showOrderDetail(selected);
}

async function showOrderMessages(taskID, atomicID) {
  taskOrderView = { taskID, atomicID, selected: "" };
  await refreshOrderMessages(true);
  taskOrderDialog.showModal();
}

document.querySelector("#taskOrderList").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-order-pick]");
  if (!button) {
    return;
  }
  showOrderDetail(button.dataset.orderPick);
});
taskOrderDialog.addEventListener("close", () => {
  taskOrderView = null;
  taskOrderItems = [];
});

function setTaskView(mode) {
  taskView = mode === "history" ? "history" : "current";
  document.querySelector("#taskViewCurrent").classList.toggle("on", taskView === "current");
  document.querySelector("#taskViewHistory").classList.toggle("on", taskView === "history");
  document.querySelector("#taskHistoryQuery").hidden = taskView !== "history";
  renderTaskBoard(taskTemplates, taskBoardTasks);
}

document.querySelector("#taskFilterStatus").innerHTML = `<option value="">全部</option>` + taskStatusFilters.map(([id, label]) => `<option value="${esc(id)}">${esc(label)}</option>`).join("");
document.querySelector("#taskFoldAll").addEventListener("click", () => {
  taskBoardTasks.filter(taskShown).forEach((item) => {
    const id = String(item.id);
    if (!openTaskIDs.has(id)) {
      return;
    }
    openTaskIDs.delete(id);
    taskFoldTouched.add(id);
  });
  renderTaskBoard(taskTemplates, taskBoardTasks);
});
document.querySelector("#taskViewCurrent").addEventListener("click", () => setTaskView("current"));
document.querySelector("#taskViewHistory").addEventListener("click", () => setTaskView("history"));
document.querySelector("#taskHistoryQuery").addEventListener("input", () => renderTaskBoard(taskTemplates, taskBoardTasks));
["#taskFilterStatus", "#taskFilterScenario", "#taskFilterMap"].forEach((selector) => {
  document.querySelector(selector).addEventListener("change", () => renderTaskBoard(taskTemplates, taskBoardTasks));
});

const MONITOR_SCENARIO_KEY = "xmover-monitor-scenario";
const MONITOR_MAP_KEY = "xmover-monitor-map";

function readMonitorSelection() {
  try {
    return {
      scenario: localStorage.getItem(MONITOR_SCENARIO_KEY) || "",
      map: localStorage.getItem(MONITOR_MAP_KEY) || "",
    };
  } catch (error) {
    return { scenario: "", map: "" };
  }
}

function saveMonitorSelection() {
  try {
    if (monitorScenarioID) {
      localStorage.setItem(MONITOR_SCENARIO_KEY, monitorScenarioID);
    }
    if (monitorMapID) {
      localStorage.setItem(MONITOR_MAP_KEY, monitorMapID);
    }
  } catch (error) {
    // ignore quota / private mode
  }
}

const savedMonitorSel = readMonitorSelection();
let monitorScenarioID = savedMonitorSel.scenario;
let monitorMapID = savedMonitorSel.map;
let monitorView = null;
let monitorTrafficEdges = [];
let monitorVehicles = [];
let monitorDrag = null;
let monitorTools = newMapBrowseState();

function syncMonitorScenarios() {
  const select = document.querySelector("#monitorScenario");
  if (!select) {
    return;
  }
  const items = scenarioList.scenarios || [];
  select.innerHTML = items.map((item) => `<option value="${esc(item.id)}">${esc(item.name || item.id)}</option>`).join("") || `<option value="">还没有场景</option>`;
  const preferred = items.some((item) => item.id === monitorScenarioID)
    ? monitorScenarioID
    : (items.some((item) => item.id === "sf-inbound-pick") ? "sf-inbound-pick" : ((items[0] && items[0].id) || ""));
  select.value = preferred;
  if (preferred !== monitorScenarioID) {
    // 本地没有记下的场景（或已删除）才清空地图，否则保留刷新前选的地图
    monitorMapID = "";
    monitorScenarioID = preferred;
  } else {
    monitorScenarioID = preferred;
  }
  saveMonitorSelection();
  loadMonitorMaps().catch((error) => {
    document.querySelector("#monitorSummary").textContent = error.message;
  });
}

async function loadMonitorMaps() {
  const select = document.querySelector("#monitorMap");
  const scenario = monitorScenarioID;
  if (!scenario) {
    select.innerHTML = `<option value="">没有地图</option>`;
    monitorView = null;
    drawMonitor();
    return;
  }
  const detail = await api("GET", "/api/scenarios/" + encodeURIComponent(scenario));
  if (scenario !== monitorScenarioID) {
    return;
  }
  const maps = detail.maps || [];
  select.innerHTML = maps.map((item) => `<option value="${esc(item.map_id)}">${esc(item.map_id)}</option>`).join("") || `<option value="">没有地图</option>`;
  const keep = maps.some((item) => item.map_id === monitorMapID) ? monitorMapID : "";
  const fallback = maps.some((item) => item.map_id === "site-sim-f1") ? "site-sim-f1" : ((maps[0] && maps[0].map_id) || "");
  monitorMapID = keep || fallback;
  select.value = monitorMapID;
  saveMonitorSelection();
  await loadMonitorGeometry();
}

async function loadMonitorGeometry() {
  if (!monitorScenarioID || !monitorMapID) {
    monitorView = null;
    drawMonitor();
    return;
  }
  const data = await api("GET", "/api/scenarios/" + encodeURIComponent(monitorScenarioID) + "/maps/" + encodeURIComponent(monitorMapID) + "/geometry");
  const saved = mapView;
  monitorView = buildMapView(data);
  monitorView.mapId = monitorMapID;
  mapView = monitorView;
  try {
    adoptStations();
  } finally {
    mapView = saved;
  }
  monitorTools = newMapBrowseState();
  setBrowseNote("#monitorSearchNote", "", false);
  setBrowseNote("#monitorPathNote", "", false);
  fillSlotDatalist("#monitorSlotNames", monitorView);
  monitorFit(true);
  drawMonitor();
}

function withMonitorView(fn) {
  if (!monitorView) {
    return null;
  }
  const saved = mapView;
  mapView = monitorView;
  try {
    return fn();
  } finally {
    mapView = saved;
  }
}

function searchMonitor() {
  withMonitorView(() => {
    const here = monitorVehicles.filter((item) => item.map_id === monitorView.mapId);
    runGeomSearch({
      tools: monitorTools,
      input: "#monitorSearch",
      setNote: (text, ok) => setBrowseNote("#monitorSearchNote", text, ok),
      vehicles: here,
      select: false,
      emptyHint: "请输入点、线、元素名、车辆或库位",
      missHint: "没有匹配到点、线、库位、区域、文字或车辆",
      redraw: () => drawMonitor(),
    });
  });
}

function runMonitorShortestPath() {
  withMonitorView(() => {
    runShortestPathOn({
      tools: monitorTools,
      from: "#monitorPathFrom",
      to: "#monitorPathTo",
      setNote: (text, ok) => setBrowseNote("#monitorPathNote", text, ok),
      select: false,
      redraw: () => drawMonitor(),
    });
  });
}

function clearMonitorShortestPath() {
  monitorTools.shortestPath = null;
  setBrowseNote("#monitorPathNote", "", false);
  drawMonitor();
}

function drawMonitorBrowseOverlay(ctx) {
  drawMonitorVehicles(ctx);
  if (monitorTools.shortestPath) {
    drawShortestPathOverlay(ctx, monitorTools.shortestPath, mapView.scale);
  }
  if (monitorTools.searchMark) {
    drawSearchMarkOverlay(ctx, monitorTools.searchMark);
  }
}

function monitorFitVehicles() {
  const here = monitorVehicles.filter((item) => item.map_id === monitorMapID);
  const pts = [];
  here.forEach((vehicle) => {
    if (monitorCoordOk(vehicle.x, vehicle.y)) {
      pts.push([vehicle.x, vehicle.y]);
    }
    monitorLocate(vehicle.traveled).forEach((point) => pts.push(point));
    monitorLocate(vehicle.remaining).forEach((point) => pts.push(point));
  });
  if (!pts.length || !monitorView) {
    monitorFit(true);
    return;
  }
  let minX = Infinity;
  let minY = Infinity;
  let maxX = -Infinity;
  let maxY = -Infinity;
  pts.forEach((point) => {
    minX = Math.min(minX, point[0]);
    minY = Math.min(minY, point[1]);
    maxX = Math.max(maxX, point[0]);
    maxY = Math.max(maxY, point[1]);
  });
  const canvas = document.querySelector("#monitorCanvas");
  const saved = mapView;
  mapView = monitorView;
  mapResize(canvas);
  mapView = saved;
  const w = monitorView.w || canvas.clientWidth || 800;
  const h = monitorView.h || canvas.clientHeight || 560;
  const spanX = Math.max(maxX - minX, 16);
  const spanY = Math.max(maxY - minY, 16);
  const scale = Math.min((w - 96) / spanX, (h - 96) / spanY);
  monitorView.scale = scale;
  monitorView.ox = w / 2 - scale * (minX + maxX) / 2;
  monitorView.oy = h / 2 + scale * (minY + maxY) / 2;
  monitorView.user = true;
  drawMonitor();
}

function monitorFit(force) {
  const canvas = document.querySelector("#monitorCanvas");
  if (!monitorView || !canvas || !Number.isFinite(monitorView.minX)) {
    return;
  }
  if (monitorView.user && !force) {
    return;
  }
  const saved = mapView;
  mapView = monitorView;
  try {
    mapResize(canvas);
    mapFit();
  } finally {
    mapView = saved;
  }
  monitorView.user = false;
}

// 路径点必须有限，且落在当前地图外包框附近；否则会画出贯穿画布的脏线，并把「看车辆」视野拉飞。
function monitorCoordOk(x, y) {
  if (!Number.isFinite(x) || !Number.isFinite(y)) {
    return false;
  }
  if (!monitorView || !Number.isFinite(monitorView.minX) || !Number.isFinite(monitorView.maxY)) {
    return true;
  }
  const spanX = Math.max(monitorView.maxX - monitorView.minX, 1);
  const spanY = Math.max(monitorView.maxY - monitorView.minY, 1);
  const pad = Math.max(40, 0.35 * Math.max(spanX, spanY));
  return x >= monitorView.minX - pad && x <= monitorView.maxX + pad && y >= monitorView.minY - pad && y <= monitorView.maxY + pad;
}

function monitorPathJumpLimit() {
  if (!monitorView || !Number.isFinite(monitorView.minX)) {
    return 80;
  }
  const span = Math.hypot(monitorView.maxX - monitorView.minX, monitorView.maxY - monitorView.minY);
  return Math.max(60, span * 0.45);
}

function monitorLocate(points) {
  const out = [];
  let breakNext = false;
  const jump = monitorPathJumpLimit();
  (points || []).forEach((point) => {
    let x;
    let y;
    let nodeId = point.node_id || "";
    if (point.located) {
      x = point.x;
      y = point.y;
      if (!monitorCoordOk(x, y)) {
        breakNext = true;
        return;
      }
    } else {
      const node = monitorView && monitorView.byId[point.node_id];
      if (!node || !monitorCoordOk(node.x, node.y)) {
        breakNext = true;
        return;
      }
      x = node.x;
      y = node.y;
    }
    let broke = !!point.break || breakNext;
    if (out.length) {
      const prev = out[out.length - 1];
      if (Math.hypot(x - prev[0], y - prev[1]) > jump) {
        broke = true;
      }
    }
    out.push([x, y, !!point.released, broke, nodeId]);
    breakNext = false;
  });
  return out;
}

const monitorGraphs = new WeakMap();

function monitorActiveView() {
  return mapView || monitorView;
}

// 带子沿进入边和离开边的角平分线外扩。用前一点到后一点的弦会在拐角把带子切出斜边。
function ribbonSides(pts, leftWidth, rightWidth) {
  const left = [];
  const right = [];
  const direction = (from, to) => {
    const dx = to[0] - from[0];
    const dy = to[1] - from[1];
    const len = Math.hypot(dx, dy);
    if (len < 1e-6) {
      return null;
    }
    return [dx / len, dy / len];
  };
  pts.forEach((point, index) => {
    let prev = index - 1;
    while (prev >= 0 && !direction(pts[prev], point)) {
      prev -= 1;
    }
    let next = index + 1;
    while (next < pts.length && !direction(point, pts[next])) {
      next += 1;
    }
    const inDir = prev >= 0 ? direction(pts[prev], point) : null;
    const outDir = next < pts.length ? direction(point, pts[next]) : null;
    let ox = 0;
    let oy = 1;
    if (inDir && outDir) {
      const nIn = [-inDir[1], inDir[0]];
      const nOut = [-outDir[1], outDir[0]];
      const denom = 1 + nIn[0] * nOut[0] + nIn[1] * nOut[1];
      if (denom < 0.25) {
        ox = nIn[0];
        oy = nIn[1];
      } else {
        ox = (nIn[0] + nOut[0]) / denom;
        oy = (nIn[1] + nOut[1]) / denom;
        const span = Math.hypot(ox, oy);
        if (span > 3) {
          ox *= 3 / span;
          oy *= 3 / span;
        }
      }
    } else {
      const along = inDir || outDir || [1, 0];
      ox = -along[1];
      oy = along[0];
    }
    left.push([point[0] + ox * leftWidth, point[1] + oy * leftWidth]);
    right.push([point[0] - ox * rightWidth, point[1] - oy * rightWidth]);
  });
  return { left, right };
}

function monitorMapGraph() {
  const view = monitorActiveView();
  if (!view || !view.lines) {
    return null;
  }
  const cached = monitorGraphs.get(view);
  if (cached && cached.lines === view.lines) {
    return cached;
  }
  const direct = new Map();
  const adj = new Map();
  view.lines.forEach((line) => {
    const direction = line.direction || "both";
    const link = (from, to) => {
      if (!from || !to || from === to) {
        return;
      }
      direct.set(`${from}\0${to}`, line);
      if (line.storage) {
        return;
      }
      const list = adj.get(from) || [];
      list.push({ to, line });
      adj.set(from, list);
    };
    if (direction !== "backward") {
      link(line.start_id, line.end_id);
    }
    if (direction !== "forward") {
      link(line.end_id, line.start_id);
    }
  });
  const graph = { lines: view.lines, direct, adj, view };
  monitorGraphs.set(view, graph);
  return graph;
}

function monitorSegmentDistance(x, y, a, b) {
  const dx = b[0] - a[0];
  const dy = b[1] - a[1];
  const len2 = dx * dx + dy * dy;
  if (len2 < 1e-12) {
    return Math.hypot(x - a[0], y - a[1]);
  }
  const t = Math.max(0, Math.min(1, ((x - a[0]) * dx + (y - a[1]) * dy) / len2));
  return Math.hypot(x - (a[0] + t * dx), y - (a[1] + t * dy));
}

function monitorEdgeDistance(x, y) {
  const view = monitorActiveView();
  if (!view) {
    return Infinity;
  }
  let best = Infinity;
  (view.lines || []).forEach((line) => {
    const pts = mapCenterline(line);
    if (!pts) {
      return;
    }
    for (let i = 1; i < pts.length && best > 0.05; i += 1) {
      best = Math.min(best, monitorSegmentDistance(x, y, pts[i - 1], pts[i]));
    }
  });
  return best;
}

function monitorNearestNode(x, y, limit) {
  const view = monitorActiveView();
  if (!view || !view.nodes) {
    return "";
  }
  let best = "";
  let bestD = limit;
  view.nodes.forEach((node) => {
    const dist = Math.hypot(node.x - x, node.y - y);
    if (dist <= bestD) {
      bestD = dist;
      best = node.id;
    }
  });
  return best;
}

function monitorNearestEdge(x, y, limit) {
  const view = monitorActiveView();
  if (!view) {
    return null;
  }
  let best = null;
  let bestD = limit;
  (view.lines || []).forEach((line) => {
    if (line.storage) {
      return;
    }
    const pts = mapCenterline(line);
    if (!pts) {
      return;
    }
    for (let i = 1; i < pts.length; i += 1) {
      const dist = monitorSegmentDistance(x, y, pts[i - 1], pts[i]);
      if (dist <= bestD) {
        bestD = dist;
        best = line;
      }
    }
  });
  return best;
}

// 采样点没有节点号时，先认脚下的点，再认脚下那条边的端点。
function monitorSnapNode(x, y) {
  const onNode = monitorNearestNode(x, y, 0.4);
  if (onNode) {
    return onNode;
  }
  const edge = monitorNearestEdge(x, y, 1);
  const view = monitorActiveView();
  if (edge && view && view.byId) {
    const a = view.byId[edge.start_id];
    const b = view.byId[edge.end_id];
    if (a && b) {
      return Math.hypot(a.x - x, a.y - y) <= Math.hypot(b.x - x, b.y - y) ? a.id : b.id;
    }
  }
  return monitorNearestNode(x, y, 1.5);
}

function monitorLineLength(line) {
  const pts = mapCenterline(line);
  if (!pts || pts.length < 2) {
    return 1;
  }
  let len = 0;
  for (let i = 1; i < pts.length; i += 1) {
    len += Math.hypot(pts[i][0] - pts[i - 1][0], pts[i][1] - pts[i - 1][1]);
  }
  return Math.max(1e-3, len);
}

// 两点不是一条边的两端时，沿非库位边补路。补不出就返回空，调用方断开，禁止拉直线。
function monitorRoadSteps(fromId, toId) {
  const graph = monitorMapGraph();
  if (!graph || !fromId || !toId || fromId === toId) {
    return null;
  }
  const view = graph.view;
  const start = view.byId[fromId];
  const goal = view.byId[toId];
  if (!start || !goal) {
    return null;
  }
  const eucl = Math.hypot(goal.x - start.x, goal.y - start.y);
  const cap = Math.max(eucl * 4, eucl + 80);
  if (!graph.paths) {
    graph.paths = new Map();
  }
  const cacheKey = `${fromId}\0${toId}`;
  if (graph.paths.has(cacheKey)) {
    return graph.paths.get(cacheKey);
  }
  const dist = new Map([[fromId, 0]]);
  const prev = new Map();
  const open = [{ id: fromId, cost: 0 }];
  let found = false;
  while (open.length) {
    open.sort((a, b) => a.cost - b.cost);
    const cur = open.shift();
    if (cur.cost > (dist.get(cur.id) ?? Infinity)) {
      continue;
    }
    if (cur.id === toId) {
      found = true;
      break;
    }
    (graph.adj.get(cur.id) || []).forEach((edge) => {
      const nextCost = cur.cost + monitorLineLength(edge.line);
      if (nextCost > cap || nextCost >= (dist.get(edge.to) ?? Infinity)) {
        return;
      }
      dist.set(edge.to, nextCost);
      prev.set(edge.to, { from: cur.id, line: edge.line });
      open.push({ id: edge.to, cost: nextCost });
    });
  }
  const remember = (value) => {
    graph.paths.set(cacheKey, value);
    return value;
  };
  if (!found) {
    return remember(null);
  }
  const steps = [];
  let walk = toId;
  while (walk !== fromId) {
    const step = prev.get(walk);
    if (!step || steps.length > 48) {
      return remember(null);
    }
    steps.push({ line: step.line, from: step.from, to: walk });
    walk = step.from;
  }
  steps.reverse();
  return remember(steps);
}

function monitorStepsToPoints(prev, next, steps) {
  const view = monitorActiveView();
  const released = !!next[2];
  const start = view && view.byId[steps[0].from];
  const nearStart = start && Math.hypot(start.x - prev[0], start.y - prev[1]) <= 0.4;
  const points = [];
  if (nearStart) {
    points.push(prev);
  } else if (start) {
    points.push([start.x, start.y, released, true, steps[0].from]);
  } else {
    return null;
  }
  steps.forEach((step, index) => {
    let pts = mapCenterline(step.line);
    if (!pts || pts.length < 2) {
      return;
    }
    if (step.line.start_id !== step.from) {
      pts = pts.slice().reverse();
    }
    const lastStep = index === steps.length - 1;
    for (let i = 1; i < pts.length; i += 1) {
      const end = i === pts.length - 1;
      let nodeId = "";
      if (end) {
        nodeId = lastStep ? (next[4] || step.to) : step.to;
      }
      points.push([pts[i][0], pts[i][1], released, false, nodeId]);
    }
  });
  return points.length > 1 ? points : null;
}

function monitorSamplesOnRoad(prev, next) {
  const dx = next[0] - prev[0];
  const dy = next[1] - prev[1];
  const len = Math.hypot(dx, dy);
  if (len <= 2.5) {
    return true;
  }
  const steps = Math.min(8, Math.max(2, Math.ceil(len / 2)));
  for (let i = 1; i < steps; i += 1) {
    const t = i / steps;
    if (monitorEdgeDistance(prev[0] + dx * t, prev[1] + dy * t) > 0.4) {
      return false;
    }
  }
  return true;
}

function monitorKnownId(point) {
  const view = monitorActiveView();
  const id = point && point[4];
  if (!id || !view || !view.byId || !view.byId[id]) {
    return "";
  }
  return id;
}

// 返回 "keep" 表示沿用原来的直线；返回点列表示改走地图边；返回 null 表示断开。
function monitorBridge(prev, next) {
  if (next[3]) {
    return "keep";
  }
  const graph = monitorMapGraph();
  if (!graph) {
    return "keep";
  }
  let fromId = monitorKnownId(prev);
  let toId = monitorKnownId(next);
  if (fromId && toId) {
    if (fromId === toId) {
      return "keep";
    }
    const line = graph.direct.get(`${fromId}\0${toId}`);
    if (line && !line.curved) {
      return "keep";
    }
    const steps = line ? [{ line, from: fromId, to: toId }] : monitorRoadSteps(fromId, toId);
    return steps ? monitorStepsToPoints(prev, next, steps) : null;
  }
  if (monitorSamplesOnRoad(prev, next)) {
    return "keep";
  }
  fromId = fromId || monitorSnapNode(prev[0], prev[1]);
  toId = toId || monitorSnapNode(next[0], next[1]);
  if (!fromId || !toId || fromId === toId) {
    return null;
  }
  const line = graph.direct.get(`${fromId}\0${toId}`);
  const steps = line ? [{ line, from: fromId, to: toId }] : monitorRoadSteps(fromId, toId);
  return steps ? monitorStepsToPoints(prev, next, steps) : null;
}

function monitorFollowRoads(pts) {
  if (!pts || pts.length < 2) {
    return pts || [];
  }
  const out = [pts[0]];
  for (let i = 1; i < pts.length; i += 1) {
    const prev = out[out.length - 1];
    const next = pts[i];
    const bridged = monitorBridge(prev, next);
    if (bridged === "keep") {
      out.push(next);
      continue;
    }
    if (!bridged) {
      out.push([next[0], next[1], next[2], true, next[4] || ""]);
      continue;
    }
    if (bridged[0][3] && (bridged[0][0] !== prev[0] || bridged[0][1] !== prev[1])) {
      bridged.forEach((point) => out.push(point));
      continue;
    }
    bridged.slice(1).forEach((point) => out.push(point));
  }
  return out;
}

function monitorPaint(pts, draw) {
  monitorRuns(pts).forEach((run) => {
    monitorRuns(monitorFollowRoads(run)).forEach((part) => {
      if (part.length > 1) {
        draw(part);
      }
    });
  });
}

function monitorRuns(pts) {
  const runs = [];
  let run = [];
  (pts || []).forEach((point) => {
    if (point[3]) {
      if (run.length) {
        runs.push(run);
      }
      run = [point];
      return;
    }
    run.push(point);
  });
  if (run.length) {
    runs.push(run);
  }
  return runs;
}

function monitorSpinEnvelope(ctx, spin, front, back, half) {
  const from = Number(spin.from);
  const to = Number(spin.to);
  const sweep = to - from;
  if (!Number.isFinite(from) || !Number.isFinite(sweep) || Math.abs(sweep) < 0.15) {
    return;
  }
  const steps = Math.min(180, Math.max(12, Math.ceil(Math.abs(sweep) / (Math.PI / 90))));
  // theta 是车头方向。货叉在车尾，所以叉尖沿 -theta，车体沿 +theta。
  const corners = [
    [-front, half],
    [-front, -half],
    [back, -half],
    [back, half],
  ];
  ctx.beginPath();
  for (let i = 0; i <= steps; i += 1) {
    const theta = from + (sweep * i) / steps;
    const c = Math.cos(theta);
    const s = Math.sin(theta);
    corners.forEach((corner, index) => {
      const wx = spin.x + c * corner[0] - s * corner[1];
      const wy = spin.y + s * corner[0] + c * corner[1];
      const sx = mapSX(wx);
      const sy = mapSY(wy);
      if (index === 0) {
        ctx.moveTo(sx, sy);
      } else {
        ctx.lineTo(sx, sy);
      }
    });
    ctx.closePath();
  }
  ctx.fill();
}

function monitorRibbon(ctx, pts, half) {
  if (!pts || pts.length < 2 || !(half > 0)) {
    return;
  }
  const sides = ribbonSides(pts, half, half);
  ctx.beginPath();
  ctx.moveTo(mapSX(sides.left[0][0]), mapSY(sides.left[0][1]));
  sides.left.forEach((point) => ctx.lineTo(mapSX(point[0]), mapSY(point[1])));
  for (let i = sides.right.length - 1; i >= 0; i -= 1) {
    ctx.lineTo(mapSX(sides.right[i][0]), mapSY(sides.right[i][1]));
  }
  ctx.closePath();
  ctx.fill();
}

function monitorStroke(ctx, pts, color, dashed) {
  if (!pts || pts.length < 2) {
    return;
  }
  ctx.save();
  ctx.strokeStyle = color;
  ctx.lineWidth = 2;
  ctx.setLineDash(dashed ? [7, 5] : []);
  ctx.beginPath();
  ctx.moveTo(mapSX(pts[0][0]), mapSY(pts[0][1]));
  for (let i = 1; i < pts.length; i += 1) {
    ctx.lineTo(mapSX(pts[i][0]), mapSY(pts[i][1]));
  }
  ctx.stroke();
  ctx.restore();
}

function roundRectPath(ctx, x, y, w, h, r) {
  const radius = Math.max(0, Math.min(r, Math.abs(w) / 2, Math.abs(h) / 2));
  ctx.beginPath();
  ctx.moveTo(x + radius, y);
  ctx.arcTo(x + w, y, x + w, y + h, radius);
  ctx.arcTo(x + w, y + h, x, y + h, radius);
  ctx.arcTo(x, y + h, x, y, radius);
  ctx.arcTo(x, y, x + w, y, radius);
  ctx.closePath();
}

function metalBar(ctx, x, y, w, h, radius) {
  const shade = ctx.createLinearGradient(x, y, x, y + h);
  shade.addColorStop(0, "#f4f6f8");
  shade.addColorStop(0.42, "#c5ced6");
  shade.addColorStop(1, "#7f8b98");
  ctx.fillStyle = shade;
  ctx.strokeStyle = "#3e4852";
  ctx.lineWidth = Math.max(0.6, Math.min(1.4, h * 0.12));
  roundRectPath(ctx, x, y, w, h, radius);
  ctx.fill();
  ctx.stroke();
}

function drawCargoBlock(ctx, x, y, w, h) {
  const shade = ctx.createLinearGradient(x, y, x, y + h);
  shade.addColorStop(0, "#b7f0c8");
  shade.addColorStop(0.45, "#3dce7a");
  shade.addColorStop(1, "#1f8f4d");
  ctx.fillStyle = shade;
  ctx.strokeStyle = "#0f5c32";
  ctx.lineWidth = Math.max(0.7, Math.min(w, h) * 0.06);
  roundRectPath(ctx, x, y, w, h, Math.min(3, Math.min(w, h) * 0.12));
  ctx.fill();
  ctx.stroke();
  ctx.strokeStyle = "rgba(15, 92, 50, 0.55)";
  ctx.beginPath();
  ctx.moveTo(x + w * 0.18, y + h * 0.2);
  ctx.lineTo(x + w * 0.82, y + h * 0.8);
  ctx.moveTo(x + w * 0.82, y + h * 0.2);
  ctx.lineTo(x + w * 0.18, y + h * 0.8);
  ctx.stroke();
}

function drawHubDisk(ctx, hubX, hubR) {
  const glow = ctx.createRadialGradient(hubX - hubR * 0.32, -hubR * 0.34, hubR * 0.05, hubX, hubR * 0.08, hubR);
  glow.addColorStop(0, "#fff6b0");
  glow.addColorStop(0.38, "#ffe14a");
  glow.addColorStop(0.82, "#f0c21a");
  glow.addColorStop(1, "#d9a40c");
  ctx.beginPath();
  ctx.arc(hubX, 0, hubR, 0, Math.PI * 2);
  ctx.fillStyle = glow;
  ctx.fill();
  ctx.strokeStyle = "rgba(92, 68, 8, 0.35)";
  ctx.lineWidth = Math.max(0.8, hubR * 0.045);
  ctx.stroke();
}

function drawWheelPair(ctx, bodyW, atX) {
  [-1, 1].forEach((side) => {
    const wheel = Math.max(bodyW * 0.125, 1.8);
    const cy = side * (bodyW * 0.5 + wheel * 0.08);
    ctx.beginPath();
    ctx.arc(atX, cy, wheel, 0, Math.PI * 2);
    ctx.fillStyle = "#1c2228";
    ctx.fill();
    ctx.strokeStyle = "#0c0f12";
    ctx.lineWidth = Math.max(0.6, wheel * 0.08);
    ctx.stroke();
    ctx.beginPath();
    ctx.arc(atX, cy, wheel * 0.48, 0, Math.PI * 2);
    ctx.fillStyle = "#d5dde4";
    ctx.fill();
    ctx.beginPath();
    ctx.arc(atX, cy, wheel * 0.16, 0, Math.PI * 2);
    ctx.fillStyle = "#5c6772";
    ctx.fill();
  });
}

// 俯视前叉车。原点是两只货叉轮的中心，+x 为叉尖，车体在 -x。调用处再把车头转到车辆 theta。
function drawForkliftIcon(ctx, front, back, width, color, loaded) {
  const forkLen = Math.max(front, 1);
  const bodyLen = Math.max(back, 1);
  const bodyW = Math.max(width * 0.96, 1);
  const radius = Math.min(bodyW * 0.1, 6);
  ctx.save();
  ctx.fillStyle = "rgba(8, 12, 18, 0.28)";
  ctx.beginPath();
  ctx.ellipse(-bodyLen * 0.46, bodyW * 0.03, bodyLen * 0.42, bodyW * 0.42, 0, 0, Math.PI * 2);
  ctx.fill();
  ctx.restore();

  const shell = ctx.createLinearGradient(0, -bodyW / 2, 0, bodyW / 2);
  shell.addColorStop(0, "#f3f5f7");
  shell.addColorStop(0.48, "#d7dee5");
  shell.addColorStop(1, "#b4bdc7");
  ctx.fillStyle = shell;
  ctx.strokeStyle = "#4e5863";
  ctx.lineWidth = Math.max(1, bodyW * 0.028);
  roundRectPath(ctx, -bodyLen, -bodyW / 2, bodyLen * 0.78, bodyW, radius);
  ctx.fill();
  ctx.stroke();
  if (color) {
    ctx.fillStyle = color;
    const mark = Math.max(bodyW * 0.07, 2);
    roundRectPath(ctx, -bodyLen + mark * 0.35, -mark * 0.7, mark, mark * 1.4, mark * 0.3);
    ctx.fill();
  }

  const hubR = Math.min(bodyW * 0.38, bodyLen * 0.28);
  const hubX = -bodyLen * 0.55;
  drawHubDisk(ctx, hubX, hubR);

  const forkH = Math.max(bodyW * 0.072, 1.4);
  const forkGap = bodyW * 0.155;
  const mastH = bodyW * 0.64;
  const mastW = Math.max(bodyLen * 0.22, 3);
  const mastX = -bodyLen * 0.24;
  const forkX = mastX + mastW * 0.55;
  const forkReach = Math.max(forkLen - forkX, forkH);
  [-1, 1].forEach((side) => {
    metalBar(ctx, forkX, side * forkGap - forkH / 2, forkReach, forkH, forkH * 0.35);
  });
  if (loaded) {
    const boxW = Math.min(forkReach * 0.72, bodyW * 0.9);
    const boxH = Math.min(bodyW * 0.7, forkGap * 2 + forkH * 2);
    drawCargoBlock(ctx, forkX + forkReach * 0.12, -boxH / 2, boxW, boxH);
  }

  const plate = ctx.createLinearGradient(mastX, 0, mastX + mastW, 0);
  plate.addColorStop(0, "#9aa6b2");
  plate.addColorStop(0.45, "#e7edf2");
  plate.addColorStop(1, "#8e9aa6");
  ctx.fillStyle = plate;
  ctx.strokeStyle = "#3e4852";
  ctx.lineWidth = Math.max(0.7, bodyW * 0.018);
  roundRectPath(ctx, mastX, -mastH / 2, mastW, mastH, Math.min(2.5, mastH * 0.08));
  ctx.fill();
  ctx.stroke();
  ctx.fillStyle = "#4a5560";
  const post = Math.max(mastW * 0.14, 1);
  ctx.fillRect(mastX + mastW * 0.16, -mastH / 2, post, mastH);
  ctx.fillRect(mastX + mastW * 0.7, -mastH / 2, post, mastH);
  ctx.fillStyle = "#d5dee6";
  ctx.fillRect(mastX + mastW * 0.38, -mastH * 0.34, mastW * 0.24, mastH * 0.68);
  ctx.beginPath();
  ctx.arc(mastX + mastW * 0.5, 0, Math.max(1.2, bodyW * 0.042), 0, Math.PI * 2);
  ctx.fillStyle = "#2f92ea";
  ctx.fill();
  ctx.strokeStyle = "#e8f3ff";
  ctx.lineWidth = 0.7;
  ctx.stroke();

  drawWheelPair(ctx, bodyW, 0);
}

const monitorForkAnim = {};
let monitorForkAnimHandle = 0;

function monitorForkDesiredRatio() {
  // 侧移已经落在车宽内，不再按取卸把叉尖伸到库位。
  return 1;
}

// 库位俯视尺寸（与 drawStorageSlot 默认一致：长 1.2m × 宽 1.0m）
function monitorCargoSizePx(scale, targetX, targetY) {
  let lengthM = 1.2;
  let widthM = 1.0;
  const slots = (monitorView && monitorView.slots) || [];
  if (Number.isFinite(targetX) && Number.isFinite(targetY) && slots.length) {
    let best = null;
    let bestD = 1.2;
    slots.forEach((slot) => {
      const d = Math.hypot((slot.x || 0) - targetX, (slot.y || 0) - targetY);
      if (d < bestD) {
        bestD = d;
        best = slot;
      }
    });
    if (best) {
      if (best.length > 0) {
        lengthM = best.length;
      }
      if (best.width > 0) {
        widthM = best.width;
      }
    }
  }
  return { alongPx: lengthM * scale, latPx: widthM * scale, lengthM, widthM };
}

// 画布正值是车尾左侧，负值是车尾右侧。
// 朝右伸出：侧移从 0.04 米增加到 1.30 米，叉尖更往右。
// 朝左伸出：侧移从 1.30 米减少到 0.04 米，叉尖更往左。
const sideForkHomeRightM = 0.04;
const sideForkHomeLeftM = 1.3;

function sideForkExtension(vehicle) {
  let lr = Number(vehicle.fork_lr);
  if (!Number.isFinite(lr)) {
    lr = 0;
  }
  const span = sideForkHomeLeftM - sideForkHomeRightM;
  let side = vehicle.fork_side;
  if (side !== "left" && side !== "right") {
    side = lr >= (sideForkHomeRightM + sideForkHomeLeftM) / 2 ? "left" : "right";
  }
  // 左端坐实后，毫米级修正把侧移报成 0。这是收回，不是朝左伸出去。
  if (side === "left" && lr <= 0.02) {
    return { side: "left", progress: 0 };
  }
  const raw = side === "right"
    ? (lr - sideForkHomeRightM) / span
    : (sideForkHomeLeftM - lr) / span;
  let progress = raw;
  if (progress < 0) {
    progress = 0;
  } else if (progress > 1) {
    progress = 1;
  }
  return { side, progress };
}

// 收回时叉尖在车宽内。伸出时沿朝向那一侧往外，不换到另一侧。
function sideForkCanvasLat(vehicle, scale) {
  const ext = sideForkExtension(vehicle);
  const widthM = Math.max(Number(vehicle.width) || 1.54, 0.4);
  const retracted = widthM * 0.42;
  const full = widthM / 2 + 1.136;
  const reach = retracted + ext.progress * (full - retracted);
  const sign = ext.side === "right" ? -1 : 1;
  return sign * reach * scale;
}

// 侧叉机构：门架座固定在车尾。伸出方向跟朝向一致。
function monitorSideForkPose(vehicle, frontPx, backPx, widthPx, scale) {
  const mountM = Number(vehicle.fork_along);
  const seatAlong =
    Number.isFinite(mountM) && mountM > 0 ? -mountM * scale : -backPx;
  const half = Math.max(widthPx * 0.5, 1);
  const limit = half + 1.136 * scale;
  let tipLat = sideForkCanvasLat(vehicle, scale);
  if (tipLat > limit) {
    tipLat = limit;
  } else if (tipLat < -limit) {
    tipLat = -limit;
  }
  const sideSign = tipLat > 0 ? 1 : -1;
  const tipAlong = seatAlong;
  const cargo = monitorCargoSizePx(scale, vehicle.target_x, vehicle.target_y);
  return {
    seatAlong,
    tipAlong,
    tipLat,
    sideSign,
    ratio: 1,
    cargoAlongPx: cargo.alongPx,
    cargoLatPx: cargo.latPx,
  };
}

function smoothMonitorForkRatio(name, desired) {
  const now = performance.now();
  let state = monitorForkAnim[name];
  if (!state) {
    state = { ratio: desired, at: now };
    monitorForkAnim[name] = state;
    return desired;
  }
  const dt = Math.min(0.08, Math.max(0, (now - state.at) / 1000));
  state.at = now;
  // 约 0.9s 伸满 / 0.7s 收回
  const speed = desired >= state.ratio ? 1.15 : 1.45;
  if (Math.abs(desired - state.ratio) < 0.002) {
    state.ratio = desired;
  } else if (desired > state.ratio) {
    state.ratio = Math.min(desired, state.ratio + speed * dt);
  } else {
    state.ratio = Math.max(desired, state.ratio - speed * dt);
  }
  return state.ratio;
}

function monitorForkNeedsAnim() {
  return Object.keys(monitorForkAnim).some((name) => {
    const vehicle = monitorVehicles.find((item) => item.name === name);
    if (!vehicle || !isSideForkModel(vehicle)) {
      return false;
    }
    const desired = monitorForkDesiredRatio(vehicle);
    const state = monitorForkAnim[name];
    return state && Math.abs((state.ratio || 0) - desired) > 0.004;
  });
}

function kickMonitorForkAnim() {
  if (monitorForkAnimHandle || !monitorForkNeedsAnim()) {
    return;
  }
  const step = () => {
    monitorForkAnimHandle = 0;
    if (!monitorForkNeedsAnim()) {
      return;
    }
    drawMonitor();
    if (monitorForkNeedsAnim() && !monitorForkAnimHandle) {
      monitorForkAnimHandle = requestAnimationFrame(step);
    }
  };
  monitorForkAnimHandle = requestAnimationFrame(step);
}

function drawTriWheel(ctx, bodyW, atX, dual) {
  const wheel = Math.max(bodyW * 0.11, 1.6);
  if (dual) {
    [-1, 1].forEach((side) => {
      const cy = side * (bodyW * 0.38);
      ctx.beginPath();
      ctx.arc(atX, cy, wheel, 0, Math.PI * 2);
      ctx.fillStyle = "#1c2228";
      ctx.fill();
      ctx.strokeStyle = "#0c0f12";
      ctx.lineWidth = Math.max(0.6, wheel * 0.08);
      ctx.stroke();
      ctx.beginPath();
      ctx.arc(atX, cy, wheel * 0.45, 0, Math.PI * 2);
      ctx.fillStyle = "#d5dde4";
      ctx.fill();
    });
    return;
  }
  ctx.beginPath();
  ctx.arc(atX, 0, wheel * 1.05, 0, Math.PI * 2);
  ctx.fillStyle = "#1c2228";
  ctx.fill();
  ctx.strokeStyle = "#0c0f12";
  ctx.lineWidth = Math.max(0.6, wheel * 0.08);
  ctx.stroke();
  ctx.beginPath();
  ctx.arc(atX, 0, wheel * 0.42, 0, Math.PI * 2);
  ctx.fillStyle = "#c5ced6";
  ctx.fill();
}

// XNA 侧叉：车身 — 车尾门架座 — 双叉沿朝向伸出。朝右侧移增大往右，朝左侧移减小往左。
function drawSideForkliftIcon(ctx, front, back, width, color, opts) {
  const bodyLen = Math.max(front + back, 1);
  const bodyW = Math.max(width, 1);
  const loaded = !!(opts && opts.loaded);
  const pose = opts && opts.forkPose ? opts.forkPose : null;
  const sideSign = pose ? pose.sideSign : 1;
  const seatAlong = pose ? pose.seatAlong : -back - bodyLen * 0.1;
  const tipAlong = pose ? pose.tipAlong : seatAlong;
  const tipLat = pose ? pose.tipLat : sideSign * bodyW * 0.2;
  const cargoAlongPx = pose && pose.cargoAlongPx > 0 ? pose.cargoAlongPx : bodyW * 1.5;
  const cargoLatPx = pose && pose.cargoLatPx > 0 ? pose.cargoLatPx : bodyW * 1.25;

  const x0 = -back;
  const x1 = front;

  ctx.save();
  ctx.fillStyle = "rgba(8, 12, 18, 0.26)";
  ctx.beginPath();
  ctx.ellipse((x0 + x1) / 2, bodyW * 0.04, bodyLen * 0.4, bodyW * 0.4, 0, 0, Math.PI * 2);
  ctx.fill();
  ctx.restore();

  const half = bodyW / 2;
  const nose = Math.min(bodyLen * 0.16, half * 0.9);
  const shoulder = Math.max(x0 + nose * 1.35, x1 - nose);
  const shell = ctx.createLinearGradient(0, -half, 0, half);
  shell.addColorStop(0, "#f3f5f7");
  shell.addColorStop(0.48, "#d7dee5");
  shell.addColorStop(1, "#b4bdc7");
  ctx.fillStyle = shell;
  ctx.strokeStyle = "#24303a";
  ctx.lineWidth = Math.max(1, bodyW * 0.028);
  ctx.beginPath();
  ctx.moveTo(x0, -half);
  ctx.lineTo(shoulder, -half);
  ctx.bezierCurveTo(x1, -half, x1, half, shoulder, half);
  ctx.lineTo(x0, half);
  ctx.closePath();
  ctx.fill();
  ctx.stroke();

  if (color) {
    ctx.fillStyle = color;
    const mark = Math.max(bodyW * 0.07, 2);
    roundRectPath(ctx, shoulder + nose * 0.15, -mark * 0.55, mark * 0.7, mark * 1.1, mark * 0.25);
    ctx.fill();
  }

  const steerX = Math.min(shoulder + nose * 0.45, x1 - nose * 0.2);
  drawTriWheel(ctx, bodyW, steerX, false);
  drawTriWheel(ctx, bodyW, Math.min(Math.max(0, x0 + bodyLen * 0.22), shoulder - bodyLen * 0.08), true);

  const mastW = Math.max(bodyLen * 0.055, 2.2);
  let mastX = seatAlong - mastW * 0.35;
  mastX = Math.max(x0 + bodyLen * 0.02, Math.min(mastX, shoulder - mastW - 2));
  const mastPad = Math.max(half * 0.03, 0.5);
  ctx.fillStyle = "#8b97a3";
  ctx.strokeStyle = "#24303a";
  ctx.lineWidth = Math.max(0.7, bodyW * 0.016);
  roundRectPath(ctx, mastX, -half + mastPad, mastW, bodyW - mastPad * 2, 0.6);
  ctx.fill();
  ctx.stroke();

  const baseW = Math.max(mastW * 1.7, bodyLen * 0.09);
  const baseH = bodyW * 0.56;
  let baseX = mastX - baseW * 0.08;
  if (baseX < x0) {
    baseX = x0;
  }
  const baseGrad = ctx.createLinearGradient(baseX, 0, baseX + baseW, 0);
  baseGrad.addColorStop(0, "#9aa6b2");
  baseGrad.addColorStop(0.5, "#e7edf2");
  baseGrad.addColorStop(1, "#8e9aa6");
  ctx.fillStyle = baseGrad;
  ctx.strokeStyle = "#3e4852";
  roundRectPath(ctx, baseX, -baseH / 2, Math.min(baseW, shoulder - baseX), baseH, 1);
  ctx.fill();
  ctx.stroke();

  // 双叉：从座子纯侧伸（沿车宽），叉臂间距沿车长、中心锁在 tipAlong===seatAlong
  const forkW = Math.max(bodyLen * 0.03, 1.15);
  const gap = Math.min(Math.max(bodyLen * 0.2, forkW * 2.4), bodyW * 0.72);
  const reach = Math.max(Math.abs(tipLat), bodyW * 0.2);
  const forkRot = tipLat >= 0 ? Math.PI / 2 : -Math.PI / 2;
  const halfGap = gap * 0.5;
  let forkCenter = tipAlong;
  if (forkCenter - halfGap < x0 + forkW) {
    forkCenter = x0 + forkW + halfGap;
  }
  if (forkCenter + halfGap > shoulder - forkW) {
    forkCenter = shoulder - forkW - halfGap;
  }
  [-1, 1].forEach((lane) => {
    const ox = lane * halfGap;
    ctx.save();
    // 先到座子纵轴，再转 90° 只沿横向画叉，不出现纵向出叉
    ctx.translate(forkCenter + ox, 0);
    ctx.rotate(forkRot);
    metalBar(ctx, 0, -forkW / 2, reach, forkW, forkW * 0.35);
    ctx.restore();
  });
  if (loaded) {
    // 货物中心落在叉尖（横向对准库位中心），尺寸与库位俯视一致
    drawCargoBlock(
      ctx,
      tipAlong - cargoAlongPx / 2,
      tipLat - cargoLatPx / 2,
      cargoAlongPx,
      cargoLatPx
    );
  }
}

function isSideForkModel(modelOrVehicle) {
  // 优先用适配层下发的 side_fork / interface，避免前端写死车型前缀。
  if (modelOrVehicle && typeof modelOrVehicle === "object") {
    if (typeof modelOrVehicle.side_fork === "boolean") {
      return modelOrVehicle.side_fork;
    }
    const iface = String(modelOrVehicle.interface || "").toUpperCase();
    if (iface) {
      return iface === "XNA";
    }
    modelOrVehicle = modelOrVehicle.model || modelOrVehicle.name || "";
  }
  const name = String(modelOrVehicle || "").toUpperCase();
  return name.startsWith("XNA");
}

// 提示和未识别级别保持静止。告警黄呼吸，致命异常红呼吸；同时存在时用红色。
function monitorAlarmTone(name) {
  let tone = "";
  alarmCurrent.forEach((item) => {
    if (item.robot !== name) {
      return;
    }
    if (item.error_level === "FATAL") {
      tone = "fatal";
    } else if (item.error_level === "WARNING" && tone !== "fatal") {
      tone = "warn";
    }
  });
  return tone;
}

function drawVehicleOffline(ctx, radius) {
  const now = performance.now();
  const wave = 0.5 + 0.5 * Math.sin(now / 380);
  const spin = (now / 700) % (Math.PI * 2);
  const canvas = ctx.canvas;
  const cap = Math.max(36, Math.min(canvas?.clientWidth || 800, canvas?.clientHeight || 560) * 0.12);
  const reach = Math.min(Math.max(radius, 14) * (1.08 + 0.28 * wave), cap);
  ctx.save();
  ctx.rotate(spin);
  ctx.setLineDash([7, 5]);
  ctx.lineWidth = 2 + wave * 1.5;
  ctx.strokeStyle = `rgba(214, 224, 234, ${0.45 + 0.5 * wave})`;
  ctx.beginPath();
  ctx.arc(0, 0, reach, 0, Math.PI * 1.35);
  ctx.stroke();
  ctx.rotate(Math.PI);
  ctx.strokeStyle = `rgba(120, 144, 168, ${0.35 + 0.4 * wave})`;
  ctx.beginPath();
  ctx.arc(0, 0, reach * 0.72, 0, Math.PI * 1.2);
  ctx.stroke();
  ctx.restore();
}

function drawVehicleBreath(ctx, tone, radius) {
  const wave = 0.5 + 0.5 * Math.sin(performance.now() / 420);
  const alpha = 0.22 + 0.7 * wave;
  const rgb = tone === "fatal" ? "255, 72, 56" : "255, 196, 40";
  const canvas = ctx.canvas;
  const cap = Math.max(40, Math.min(canvas?.clientWidth || 800, canvas?.clientHeight || 560) * 0.14);
  const reach = Math.min(Math.max(radius, 14) * (1.05 + 0.34 * wave), cap);
  const glow = ctx.createRadialGradient(0, 0, reach * 0.12, 0, 0, reach);
  glow.addColorStop(0, `rgba(${rgb}, ${alpha})`);
  glow.addColorStop(0.42, `rgba(${rgb}, ${alpha * 0.5})`);
  glow.addColorStop(1, `rgba(${rgb}, 0)`);
  ctx.save();
  ctx.fillStyle = glow;
  ctx.beginPath();
  ctx.arc(0, 0, reach, 0, Math.PI * 2);
  ctx.fill();
  ctx.lineWidth = 2 + wave * 2;
  ctx.strokeStyle = `rgba(${rgb}, ${0.35 + 0.55 * wave})`;
  ctx.beginPath();
  ctx.arc(0, 0, reach * (0.62 + 0.08 * wave), 0, Math.PI * 2);
  ctx.stroke();
  ctx.restore();
}

let monitorBreathHandle = 0;
let monitorBreathAt = 0;
let monitorBreathDrawing = false;

function monitorNeedsBreath() {
  const panel = document.querySelector("#monitorPanel");
  if (!panel || panel.classList.contains("collapsed") || !monitorView) {
    return false;
  }
  return monitorVehicles.some((item) => item.map_id === monitorView.mapId && (item.online === false || monitorAlarmTone(item.name)));
}

function kickMonitorBreath() {
  if (monitorBreathHandle || monitorBreathDrawing || !monitorNeedsBreath()) {
    return;
  }
  const step = (now) => {
    monitorBreathHandle = 0;
    if (!monitorNeedsBreath()) {
      return;
    }
    if (now - monitorBreathAt >= 50) {
      monitorBreathAt = now;
      monitorBreathDrawing = true;
      try {
        drawMonitor();
      } finally {
        monitorBreathDrawing = false;
      }
    }
    if (monitorNeedsBreath() && !monitorBreathHandle) {
      monitorBreathHandle = requestAnimationFrame(step);
    }
  };
  monitorBreathHandle = requestAnimationFrame(step);
}

function drawMonitorTraffic(ctx) {
  if (!monitorView || !monitorTrafficEdges.length) {
    return;
  }
  const occupied = new Set(
    monitorTrafficEdges.filter((item) => item.map_id === monitorView.mapId).map((item) => item.edge_id)
  );
  if (!occupied.size) {
    return;
  }
  ctx.save();
  ctx.strokeStyle = "rgba(224, 122, 95, 0.92)";
  ctx.lineWidth = Math.max(2.4, Math.min(4, (mapView.scale || 1) * 0.14));
  ctx.lineCap = "round";
  ctx.lineJoin = "round";
  (monitorView.lines || []).forEach((line) => {
    const ids = line.edge_ids || [];
    if (!ids.some((id) => occupied.has(id))) {
      return;
    }
    const pts = mapCenterline(line);
    if (!pts || pts.length < 2) {
      return;
    }
    ctx.beginPath();
    ctx.moveTo(mapSX(pts[0][0]), mapSY(pts[0][1]));
    for (let i = 1; i < pts.length; i += 1) {
      ctx.lineTo(mapSX(pts[i][0]), mapSY(pts[i][1]));
    }
    ctx.stroke();
  });
  ctx.restore();
}

function drawMonitorVehicles(ctx) {
  drawMonitorTraffic(ctx);
  const here = monitorVehicles.filter((item) => item.map_id === monitorView.mapId && monitorCoordOk(item.x, item.y));
  const colors = ["#5aa9ff", "#e07a5f", "#c792ea", "#7dcea0", "#f0b429"];
  const traveledStroke = "#b7c0c8";
  const remainStroke = "#3dce7a";
  here.forEach((vehicle, index) => {
    const half = (vehicle.width || 0.8) / 2;
    const traveled = monitorLocate(vehicle.traveled);
    const remaining = monitorLocate(vehicle.remaining);
    let cut = remaining.findIndex((point) => !point[2]);
    if (cut < 0) {
      cut = remaining.length;
    }
    const released = remaining.slice(0, cut);
    const horizon = remaining.slice(Math.max(cut - 1, 0));
    ctx.fillStyle = "rgba(61, 206, 122, 0.22)";
    (vehicle.spins || []).forEach((spin) => monitorSpinEnvelope(ctx, spin, vehicle.front || 0.91, vehicle.back || 1.46, half));
    ctx.fillStyle = "rgba(183, 192, 200, 0.34)";
    monitorPaint(traveled, (part) => monitorRibbon(ctx, part, half));
    ctx.fillStyle = "rgba(61, 206, 122, 0.36)";
    monitorPaint(remaining, (part) => monitorRibbon(ctx, part, half));
    monitorPaint(traveled, (part) => monitorStroke(ctx, part, traveledStroke, false));
    monitorPaint(released, (part) => monitorStroke(ctx, part, remainStroke, false));
    if (cut < remaining.length) {
      monitorPaint(horizon, (part) => monitorStroke(ctx, part, remainStroke, true));
    }
    const offline = vehicle.online === false;
    const color = colors[index % colors.length];
    const tone = offline ? "" : monitorAlarmTone(vehicle.name);
    ctx.save();
    ctx.translate(mapSX(vehicle.x), mapSY(vehicle.y));
    const frontPx = (vehicle.front || 1.2) * mapView.scale;
    const backPx = (vehicle.back || 0.4) * mapView.scale;
    const bodyReach = Math.max(frontPx, backPx, (vehicle.width || 0.8) * mapView.scale) * 1.15;
    if (offline) {
      drawVehicleOffline(ctx, bodyReach);
    } else if (tone) {
      drawVehicleBreath(ctx, tone, bodyReach);
    }
    if (offline) {
      ctx.globalAlpha = 0.72;
    }
    const scale = mapView.scale;
    const front = (vehicle.front || 1.2) * scale;
    const back = (vehicle.back || 0.4) * scale;
    const width = (vehicle.width || 0.8) * scale;
    const sideFork = isSideForkModel(vehicle);
    if (sideFork) {
      // 侧叉：朝右伸出时侧移增大，叉尖更往右；朝左伸出时侧移减小，叉尖更往左。
      ctx.rotate(-(vehicle.theta || 0));
      const forkPose = monitorSideForkPose(vehicle, front, back, width, scale);
      drawSideForkliftIcon(ctx, front, back, width, color, {
        loaded: !!vehicle.loaded,
        forkPose,
      });
    } else {
      // 前叉：图标 +x 是叉尖。theta 是车头，货叉在尾部，所以再转 180°。
      ctx.rotate(-(vehicle.theta || 0) + Math.PI);
      drawForkliftIcon(ctx, front, back, width, color, !!vehicle.loaded);
    }
    ctx.restore();
    ctx.fillStyle = "#f4fff8";
    ctx.font = "12px sans-serif";
    const theta = vehicle.theta || 0;
    const label = (sideFork ? Math.max(front, back, width) * 0.55 : back) + 16;
    const lx = mapSX(vehicle.x) + Math.cos(theta) * label;
    const ly = mapSY(vehicle.y) - Math.sin(theta) * label;
    ctx.fillText(offline ? `${vehicle.name} · 离线` : vehicle.name, lx, ly);
  });
  renderMonitorVehicleData();
}

function monitorTargetLabel(vehicle) {
  if (!vehicle) {
    return "—";
  }
  const id = vehicle.target || "";
  if (monitorView && id) {
    const node = monitorView.byId && monitorView.byId[id];
    const slots = node ? slotsAt(node) : [];
    if (slots.length && slots[0].name) {
      return `${slots[0].name}（${id}）`;
    }
  }
  if (id) {
    return id;
  }
  if (Number.isFinite(vehicle.target_x) && Number.isFinite(vehicle.target_y) && (vehicle.target_x || vehicle.target_y)) {
    return `${formatCoord(vehicle.target_x)}, ${formatCoord(vehicle.target_y)}`;
  }
  return "—";
}

function monitorForkSideLabel(side) {
  if (side === "left") {
    return "左";
  }
  if (side === "right") {
    return "右";
  }
  return "—";
}

function renderMonitorVehicleData() {
  const panel = document.querySelector("#monitorVehicleData");
  const on = document.querySelector("#monitorShowVehicle");
  if (!panel) {
    return;
  }
  if (!on || !on.checked || !monitorView) {
    panel.hidden = true;
    panel.innerHTML = "";
    return;
  }
  const here = monitorVehicles.filter((item) => item.map_id === monitorView.mapId);
  if (!here.length) {
    panel.hidden = false;
    panel.innerHTML = `<div class="monitor-vehicle-empty">当前地图无车辆</div>`;
    return;
  }
  panel.hidden = false;
  panel.innerHTML = here.map((vehicle) => {
    const side = monitorForkSideLabel(vehicle.fork_side);
    const sideClass = vehicle.fork_side === "left" ? "is-left" : vehicle.fork_side === "right" ? "is-right" : "";
    const lr = formatCoord(vehicle.fork_lr || 0);
    const travel = formatCoord(vehicle.fork_travel || 0);
    const target = monitorTargetLabel(vehicle);
    const theta = Number(vehicle.theta);
    const thetaText = Number.isFinite(theta) ? formatCoord(theta) : "—";
    const offline = vehicle.online === false;
    const cargo = vehicle.loaded
      ? `<span class="cargo-badge is-loaded">有货</span>`
      : `<span class="cargo-badge">空载</span>`;
    const offlineBadge = offline ? `<span class="cargo-badge is-offline">离线</span>` : "";
    return `
    <article class="monitor-vehicle-card${vehicle.loaded ? " is-loaded" : ""}${offline ? " is-offline" : ""}" data-robot="${esc(vehicle.name)}">
      <header class="monitor-vehicle-head">
        <span class="monitor-vehicle-name">${esc(vehicle.name)}</span>
        <span class="monitor-vehicle-model">${esc(vehicle.model || "")} ${offlineBadge}${cargo}</span>
      </header>
      <dl class="monitor-vehicle-grid">
        <div><dt>位姿</dt><dd><span class="axis-x">X</span> ${formatCoord(vehicle.x)}　<span class="axis-y">Y</span> ${formatCoord(vehicle.y)}　<span class="axis-th">θ</span> ${thetaText}</dd></div>
        <div><dt>交管</dt><dd class="${vehicle.traffic === "waiting" ? "is-empty" : ""}">${esc(monitorTrafficLabel(vehicle))}</dd></div>
        <div><dt>货物</dt><dd>${vehicle.loaded ? "有货" : "空载"}
          <span class="monitor-cargo-acts">
            ${vehicle.loaded
              ? `<button type="button" data-cargo="0" title="清假定载货与仿真撞板">设空载</button>`
              : `<button type="button" data-cargo="1" title="假定载货并置仿真撞板">设有货</button>`}
          </span>
        </dd></div>
        <div><dt>目标</dt><dd class="${target === "—" ? "is-empty" : ""}">${esc(target)}</dd></div>
        <div><dt>叉高</dt><dd>${formatCoord(vehicle.fork_height || 0)} <i>m</i></dd></div>
        <div><dt>出叉</dt><dd><span class="fork-side ${sideClass}">${esc(side)}</span> ${lr}<i> / ${travel} m</i></dd></div>
      </dl>
    </article>`;
  }).join("");
}

function monitorTrafficLabel(vehicle) {
  const state = vehicle.traffic || "";
  if (state === "waiting") {
    const who = vehicle.traffic_blockers ? ` ← ${vehicle.traffic_blockers}` : "";
    const why = vehicle.traffic_why ? `（${vehicle.traffic_why}）` : "";
    return `等待${why}${who}`;
  }
  if (state === "reserved") return "通行";
  if (state === "clear") return "空闲";
  return "—";
}

function monitorShown() {
  try {
    return localStorage.getItem("xmover-monitor-open") !== "0";
  } catch (error) {
    return true;
  }
}

function applyMonitorShown(shown) {
  const panel = document.querySelector("#monitorPanel");
  const button = document.querySelector("#monitorToggle");
  if (panel) {
    panel.classList.toggle("collapsed", !shown);
  }
  if (button) {
    button.textContent = shown ? "隐藏" : "显示";
    button.setAttribute("aria-pressed", shown ? "true" : "false");
  }
  try {
    localStorage.setItem("xmover-monitor-open", shown ? "1" : "0");
  } catch (error) {
    /* 浏览器禁止本地存储时，本次刷新前仍然有效。 */
  }
  if (shown) {
    requestAnimationFrame(() => {
      if (!monitorView || !monitorView.user) {
        monitorFit(true);
      }
      drawMonitor();
    });
  }
}

function drawMonitor() {
  const panel = document.querySelector("#monitorPanel");
  if (panel && panel.classList.contains("collapsed")) {
    return;
  }
  const canvas = document.querySelector("#monitorCanvas");
  if (!canvas) {
    return;
  }
  if (!monitorView) {
    const ctx = canvas.getContext("2d");
    const dpr = window.devicePixelRatio || 1;
    const w = canvas.clientWidth || 800;
    const h = canvas.clientHeight || 560;
    canvas.width = Math.floor(w * dpr);
    canvas.height = Math.floor(h * dpr);
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.fillStyle = "#0e141b";
    ctx.fillRect(0, 0, w, h);
    ctx.fillStyle = "#d7e0ea";
    ctx.font = "14px sans-serif";
    ctx.fillText("选择场景和地图后显示车辆。", 24, 36);
    return;
  }
  const saved = mapView;
  mapView = monitorView;
  try {
    mapResize(canvas);
    drawMap(canvas, { baseOnly: true, overlay: drawMonitorBrowseOverlay, layers: mapLayers("#monitorShow") });
  } finally {
    mapView = saved;
  }
  kickMonitorBreath();
  kickMonitorForkAnim();
}

let monitorRefreshPending = false;

async function refreshMonitor() {
  if (monitorRefreshPending) {
    return;
  }
  monitorRefreshPending = true;
  let data;
  try {
    data = await api("GET", "/api/monitor");
  } finally {
    monitorRefreshPending = false;
  }
  monitorVehicles = data.vehicles || [];
  monitorTrafficEdges = data.traffic_edges || [];
  const count = monitorVehicles.filter((item) => item.map_id === monitorMapID).length;
  const offlineCount = monitorVehicles.filter((item) => item.map_id === monitorMapID && item.online === false).length;
  const summary = document.querySelector("#monitorSummary");
  if (summary) {
    const offlineText = offlineCount ? `，${offlineCount} 台离线` : "";
    summary.textContent = monitorMapID ? `${monitorMapID} 上 ${count} 台车${offlineText}` : "请选择地图";
  }
  drawMonitor();
}

document.querySelector("#monitorScenario").addEventListener("change", () => {
  monitorScenarioID = document.querySelector("#monitorScenario").value;
  monitorMapID = "";
  monitorView = null;
  saveMonitorSelection();
  loadMonitorMaps().catch((error) => {
    document.querySelector("#monitorSummary").textContent = error.message;
  });
});

document.querySelector("#monitorMap").addEventListener("change", () => {
  monitorMapID = document.querySelector("#monitorMap").value;
  monitorView = null;
  saveMonitorSelection();
  loadMonitorGeometry().catch((error) => {
    document.querySelector("#monitorSummary").textContent = error.message;
  });
});

document.querySelector("#monitorFit").addEventListener("click", () => {
  monitorFit(true);
  drawMonitor();
});

document.querySelector("#monitorSearchGo").addEventListener("click", () => searchMonitor());
document.querySelector("#monitorSearch").addEventListener("keydown", (event) => {
  if (event.key === "Enter") {
    event.preventDefault();
    searchMonitor();
  }
});
document.querySelector("#monitorPathGo").addEventListener("click", () => runMonitorShortestPath());
document.querySelector("#monitorPathClear").addEventListener("click", () => clearMonitorShortestPath());
["#monitorPathFrom", "#monitorPathTo"].forEach((sel) => {
  document.querySelector(sel).addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      runMonitorShortestPath();
    }
  });
});

document.querySelector("#monitorToggle").addEventListener("click", () => {
  const panel = document.querySelector("#monitorPanel");
  applyMonitorShown(panel.classList.contains("collapsed"));
});

document.querySelector("#monitorVehicleData").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-cargo]");
  if (!button) {
    return;
  }
  const card = button.closest("[data-robot]");
  const name = card && card.dataset.robot;
  if (!name) {
    return;
  }
  const loaded = button.dataset.cargo === "1";
  run(async () => {
    await api("POST", "/api/robots/" + encodeURIComponent(name) + "/load", { loaded });
    showNotice(name + (loaded ? " 已设为有货" : " 已设为空载"), true);
    const vehicle = monitorVehicles.find((item) => item.name === name);
    if (vehicle) {
      vehicle.loaded = loaded;
      renderMonitorVehicleData();
    }
  });
});
applyMonitorShown(monitorShown());

function monitorToolsShown() {
  try {
    return localStorage.getItem("xmover-monitor-tools") === "1";
  } catch (error) {
    return false;
  }
}

function applyMonitorToolsShown(shown) {
  const tools = document.querySelector("#monitorTools");
  const box = document.querySelector("#monitorShowTools");
  const frame = document.querySelector(".monitor-frame");
  if (tools) {
    tools.hidden = !shown;
  }
  if (box) {
    box.checked = !!shown;
  }
  if (frame) {
    frame.classList.toggle("tools-hidden", !shown);
  }
  try {
    localStorage.setItem("xmover-monitor-tools", shown ? "1" : "0");
  } catch (error) {
    /* ignore */
  }
}

applyMonitorToolsShown(monitorToolsShown());

(() => {
  const box = document.querySelector("#monitorShowTools");
  if (box) {
    box.addEventListener("change", (event) => {
      applyMonitorToolsShown(!!event.target.checked);
    });
  }
})();

["#monitorShowCorridor", "#monitorShowJunction", "#monitorShowDirection", "#monitorShowGrid", "#monitorShowVehicle"].forEach((id) => {
  const box = document.querySelector(id);
  if (box) {
    box.addEventListener("change", () => drawMonitor());
  }
});

function monitorIsFull() {
  const panel = document.querySelector("#monitorPanel");
  return document.fullscreenElement === panel || panel.classList.contains("monitor-fill");
}

function syncMonitorFullscreen() {
  const on = monitorIsFull();
  document.querySelector("#monitorFullscreen").disabled = on;
  document.querySelector("#monitorExitFullscreen").disabled = !on;
  requestAnimationFrame(() => {
    if (!monitorView || !monitorView.user) {
      monitorFit(true);
    }
    drawMonitor();
  });
}

function leaveMonitorFull() {
  const panel = document.querySelector("#monitorPanel");
  panel.classList.remove("monitor-fill");
  if (document.fullscreenElement) {
    document.exitFullscreen().finally(() => syncMonitorFullscreen());
    return;
  }
  syncMonitorFullscreen();
}

document.querySelector("#monitorFullscreen").addEventListener("click", () => {
  const panel = document.querySelector("#monitorPanel");
  if (!panel.requestFullscreen) {
    panel.classList.add("monitor-fill");
    syncMonitorFullscreen();
    return;
  }
  panel.requestFullscreen().then(() => syncMonitorFullscreen()).catch(() => {
    panel.classList.add("monitor-fill");
    syncMonitorFullscreen();
  });
});

document.querySelector("#monitorExitFullscreen").addEventListener("click", () => {
  leaveMonitorFull();
});

document.addEventListener("fullscreenchange", syncMonitorFullscreen);
document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape" || !document.querySelector("#monitorPanel").classList.contains("monitor-fill")) {
    return;
  }
  const preview = document.querySelector("#mapPreview");
  if (preview && preview.open) {
    return;
  }
  leaveMonitorFull();
});

document.querySelector("#monitorVehicles").addEventListener("click", () => {
  monitorFitVehicles();
});

const monitorCanvas = document.querySelector("#monitorCanvas");
monitorCanvas.addEventListener("pointerdown", (event) => {
  if (!monitorView) {
    return;
  }
  monitorDrag = { x: event.clientX, y: event.clientY, ox: monitorView.ox, oy: monitorView.oy };
  monitorCanvas.classList.add("dragging");
  monitorCanvas.setPointerCapture(event.pointerId);
});
monitorCanvas.addEventListener("pointermove", (event) => {
  if (monitorView) {
    const rect = monitorCanvas.getBoundingClientRect();
    const px = event.clientX - rect.left;
    const py = event.clientY - rect.top;
    const world = viewScreenToWorld(monitorView, px, py);
    if (world) {
      const hit = pickMonitorHit(px, py);
      const saved = mapView;
      mapView = monitorView;
      let extra = "";
      try {
        extra = describeMapHit(hit);
      } finally {
        mapView = saved;
      }
      showCoord(document.querySelector("#monitorCoord"), world[0], world[1], extra);
    }
  }
  if (!monitorDrag || !monitorView) {
    return;
  }
  monitorView.ox = monitorDrag.ox + event.clientX - monitorDrag.x;
  monitorView.oy = monitorDrag.oy + event.clientY - monitorDrag.y;
  monitorView.user = true;
  drawMonitor();
});
monitorCanvas.addEventListener("pointerup", () => {
  monitorDrag = null;
  monitorCanvas.classList.remove("dragging");
});
monitorCanvas.addEventListener("pointerleave", () => {
  hideCoord(document.querySelector("#monitorCoord"));
});
monitorCanvas.addEventListener("wheel", (event) => {
  if (!monitorView) {
    return;
  }
  event.preventDefault();
  const rect = monitorCanvas.getBoundingClientRect();
  const px = event.clientX - rect.left;
  const py = event.clientY - rect.top;
  const worldX = (px - monitorView.ox) / monitorView.scale;
  const worldY = (monitorView.oy - py) / monitorView.scale;
  const next = monitorView.scale * (event.deltaY < 0 ? 1.12 : 0.89);
  monitorView.scale = Math.max(0.05, Math.min(80, next));
  monitorView.ox = px - worldX * monitorView.scale;
  monitorView.oy = py + worldY * monitorView.scale;
  monitorView.user = true;
  drawMonitor();
}, { passive: false });

window.addEventListener("resize", () => {
  if (!monitorView || !monitorView.user) {
    monitorFit(true);
  }
  drawMonitor();
});

setInterval(() => {
  refreshMonitor().catch((error) => {
    const summary = document.querySelector("#monitorSummary");
    if (summary) {
      summary.textContent = error.message;
    }
  });
}, 1000);
