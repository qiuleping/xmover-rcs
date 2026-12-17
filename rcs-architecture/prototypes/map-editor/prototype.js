(() => {
  const scenarioId = "reference";
  const mapId = "REFERENCE-F1";
  const storageKey = "rcs-map-editor-reference-e22f5d7";
  const scenarioPath = "/api/scenarios/" + scenarioId;
  const geometryPath = scenarioPath + "/maps/" + mapId + "/geometry";
  const sampleDate = "2026-12-17T00:00:00Z";
  const sample = {
    map_id: mapId,
    description: "原型演示路网",
    file: mapId + ".json",
    nodes: [
      { id: "N01", x: -12, y: -2, theta: 0, role: "node" },
      { id: "N02", x: 0, y: -2, theta: 0, role: "node", spin: true },
      { id: "N03", x: 12, y: -2, theta: 0, role: "node" },
      { id: "N04", x: 0, y: 5, theta: -Math.PI / 2, role: "node" },
      { id: "N05", x: 0, y: 10, theta: -Math.PI / 2, role: "storage", slot_kind: "pallet" },
      { id: "N06", x: -8, y: -8, theta: 0, role: "charge" },
    ],
    lines: [
      { id: "L01", start_id: "N01", end_id: "N02", direction: "both", left: 0.8, right: 0.8, max_speed: 1.2 },
      { id: "L02", start_id: "N02", end_id: "N03", direction: "forward", left: 0.8, right: 0.8, max_speed: 1.2 },
      { id: "L03", start_id: "N02", end_id: "N04", direction: "both", left: 0.65, right: 0.65, max_speed: 0.8 },
      { id: "L04", start_id: "N04", end_id: "N05", direction: "both", storage: true, left: 0.65, right: 0.65, max_speed: 0.4 },
      { id: "L05", start_id: "N06", end_id: "N02", direction: "both", curved: true, cx1: -3, cy1: -8, cx2: 0, cy2: -6, left: 0.7, right: 0.7, max_speed: 0.6 },
    ],
    slots: [
      { x: 0, y: 10, name: "P-01", length: 1.2, width: 0.9, theta: -Math.PI / 2, kind: "pallet", level: 1, params: "{}", control: "{}" },
    ],
    regions: [{ id: "R01", name: "备货区", x: -3, y: 4, w: 6, h: 8 }],
    labels: [{ id: "T01", text: "单向主通道", x: 6, y: 0, size: 14 }],
    robots: [],
  };

  // 独立入口只恢复当前浏览器为原型保存的地图，存储不可用时仍可打开示例。
  function restoreGeometry() {
    try {
      const saved = JSON.parse(localStorage.getItem(storageKey));
      if (saved && Array.isArray(saved.nodes) && Array.isArray(saved.lines)) {
        return saved;
      }
    } catch (error) {
      console.info("原型继续使用示例地图。", error);
    }
    return sample;
  }

  let geometry = restoreGeometry();

  // 原版场景树会在地图提交后刷新，这里按当前本地地图构造清单。
  function scenarioView() {
    return {
      id: scenarioId,
      name: "地图编辑参考",
      map_count: 1,
      robot_count: 0,
      slot_count: geometry.slots.length,
      created_at: sampleDate,
      updated_at: sampleDate,
      maps: [{
        map_id: mapId,
        file: geometry.file,
        nodes: geometry.nodes.length,
        lines: geometry.lines.length,
        curves: geometry.lines.filter((line) => line.curved).length,
        storages: geometry.slots.length,
        created_at: sampleDate,
        updated_at: sampleDate,
      }],
    };
  }

  // 先持久化再确认保存，避免浏览器拒绝写入时界面误报成功。
  function saveGeometry(body) {
    const change = JSON.parse(body);
    if (!Array.isArray(change?.nodes) || !Array.isArray(change.lines)) {
      return reply({ error: "地图无效，缺少点线数组。" }, 400);
    }
    const updated = { ...geometry, ...change, map_id: mapId };
    try {
      localStorage.setItem(storageKey, JSON.stringify(updated));
    } catch (error) {
      return reply({ error: "当前浏览器无法保存到本地存储，请导出地图 JSON。" }, 507);
    }
    geometry = updated;
    return reply({ map_id: mapId });
  }

  // 模拟原版接口的 JSON 响应，供未修改的编辑器脚本解析。
  function reply(payload, status = 200) {
    return new Response(JSON.stringify(payload), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  }

  const emptyReads = new Map([
    ["/api/kinds", { slot_types: [], carrier_types: [] }],
    ["/api/robots", { robots: [] }],
    ["/api/alarms", { items: [] }],
    ["/api/task-templates", { templates: [] }],
    ["/api/tasks", { tasks: [] }],
    ["/api/monitor", { vehicles: [], traffic_edges: [] }],
  ]);

  // 仅处理明确列出的本地接口。原版整机功能和现场地图组转换止于原型边界。
  window.fetch = async function prototypeFetch(resource, options = {}) {
    const pathname = new URL(resource, "http://prototype.invalid/").pathname;
    const method = options.method || "GET";
    if (method === "GET") {
      if (pathname === geometryPath) return reply(geometry);
      if (pathname === scenarioPath) return reply(scenarioView());
      if (pathname === "/api/scenarios") return reply({ scenarios: [scenarioView()], sources: [] });
      if (emptyReads.has(pathname)) return reply(emptyReads.get(pathname));
    }
    if (method === "PUT" && pathname === geometryPath) return saveGeometry(options.body);
    return reply({ error: "参考原型支持编辑器 JSON。此操作需要仿真服务。" }, 501);
  };
})();
