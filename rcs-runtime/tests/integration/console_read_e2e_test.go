package integration

// D22 运营态势只读端到端验证（真 PostgreSQL + 真实 HTTP 入口 + gRPC 核心）。
//
// 覆盖用户验收要求的四类情况：分页、筛选、部分失败（子块降级）、空数据；
// 并逐条验证 8 个只读路由的字段可用性与"无写入口"（全部为 GET）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// readJSON 解析只读响应并断言成功状态码。
func readJSON(t *testing.T, status int, raw []byte) map[string]any {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", status, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, string(raw))
	}
	return out
}

// jsonList 返回数组字段（缺省为空数组）。
func jsonList(value map[string]any, key string) []any {
	raw, ok := value[key].([]any)
	if !ok {
		return nil
	}
	return raw
}

// jsonMap 返回对象字段。
func jsonMap(value map[string]any, key string) map[string]any {
	raw, _ := value[key].(map[string]any)
	return raw
}

// jsonStr 返回字符串字段（protojson 的 64 位整数也是字符串）。
func jsonStr(value map[string]any, key string) string {
	raw, _ := value[key].(string)
	return raw
}

// jsonBool 返回布尔字段。
func jsonBool(value map[string]any, key string) bool {
	raw, _ := value[key].(bool)
	return raw
}

// jsonNumber 返回数值字段。
func jsonNumber(value map[string]any, key string) float64 {
	raw, _ := value[key].(float64)
	return raw
}

// seedConsoleTaskFull 写入一条带创建时间、程序与状态的任务。
func seedConsoleTaskFull(t *testing.T, url, taskID string, state int32, createdAt time.Time,
	program string) {
	t.Helper()
	conn := pgxMustConn(t, url)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class, task_version,
		  request_digest, program, created_at, updated_at)
		 VALUES ($1,$2,'wms','EXT-'||$1,$3,1,1,'digest',$4::jsonb,$5,$5)
		 ON CONFLICT (task_id) DO UPDATE
		 SET state=EXCLUDED.state, program=EXCLUDED.program,
		     created_at=EXCLUDED.created_at, updated_at=EXCLUDED.updated_at`,
		taskID, consoleSite, state, program, createdAt); err != nil {
		t.Fatalf("写任务 %s 失败: %v", taskID, err)
	}
}

// TestConsoleReadTasksPaginationAndFilters 覆盖任务列表分页、筛选与总数。
func TestConsoleReadTasksPaginationAndFilters(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "task.read")
	base := time.Now().UTC().Add(-time.Hour)
	states := []int32{5, 5, 5, 9, 9}
	for i := 0; i < 5; i++ {
		program := `{}`
		switch i {
		case 0:
			program = `{"requestedVehicleId":"V-1"}`
		case 1:
			program = `{"requestedVehicleId":"V-1"}`
		}
		seedConsoleTaskFull(t, h.url, fmt.Sprintf("task-page-%d", i), states[i],
			base.Add(time.Duration(i)*time.Second), program)
	}
	// WMS 投影车辆与车辆表分配车辆各覆盖一条筛选分支。
	if _, err := h.conn.Exec(context.Background(),
		`UPDATE rcs_core.tasks SET wms_vehicle_id='V-2' WHERE task_id='task-page-2'`); err != nil {
		t.Fatalf("更新 WMS 车辆失败: %v", err)
	}
	if _, err := h.conn.Exec(context.Background(),
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, assigned_task_id)
		 VALUES ('V-3',$1,'dom-read','task-page-3')`, consoleSite); err != nil {
		t.Fatalf("写车辆失败: %v", err)
	}

	// 分页：3 页取完 5 条，ID 不重复。
	seen := map[string]bool{}
	token := ""
	pages := 0
	for {
		path := "/api/v1/sites/" + consoleSite + "/console/tasks?pageSize=2"
		if token != "" {
			path += "&pageToken=" + token
		}
		status, _, raw := h.request(http.MethodGet, path, "console-ok", "", nil)
		body := readJSON(t, status, raw)
		page := jsonMap(body, "page")
		if total := jsonStr(page, "totalCount"); total != "5" {
			t.Fatalf("totalCount 期望 5，实际 %q", total)
		}
		for _, item := range jsonList(body, "items") {
			taskID := jsonStr(item.(map[string]any), "taskId")
			if seen[taskID] {
				t.Fatalf("分页出现重复任务 %s", taskID)
			}
			seen[taskID] = true
		}
		pages++
		token = jsonStr(page, "nextPageToken")
		if token == "" {
			if jsonBool(page, "hasMore") {
				t.Fatal("没有下一页时 hasMore 必须为 false")
			}
			break
		}
		if pages > 5 {
			t.Fatal("分页未终止")
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("期望 3 页 5 条，实际 %d 页 %d 条", pages, len(seen))
	}

	// 筛选：状态、车辆（请求/投影/分配）、时间窗。
	cases := []struct {
		name  string
		path  string
		total string
	}{
		{"状态", "/console/tasks?state=TASK_RUNNING", "3"},
		{"请求车辆", "/console/tasks?vehicleId=V-1", "2"},
		{"投影车辆", "/console/tasks?vehicleId=V-2", "1"},
		{"分配车辆", "/console/tasks?vehicleId=V-3", "1"},
		{"时间窗", "/console/tasks?from=" + base.Add(2*time.Second).Format(time.RFC3339Nano) +
			"&to=" + base.Add(3*time.Second).Format(time.RFC3339Nano), "2"},
		{"关键字前缀", "/console/tasks?q=task-page", "5"},
		{"关键字非前缀不命中", "/console/tasks?q=page-", "0"},
	}
	for _, tc := range cases {
		status, _, raw := h.request(http.MethodGet,
			"/api/v1/sites/"+consoleSite+tc.path, "console-ok", "", nil)
		body := readJSON(t, status, raw)
		got := jsonStr(jsonMap(body, "page"), "totalCount")
		if got == "" {
			// protojson 省略零值：0 不出现。
			got = "0"
		}
		if got != tc.total {
			t.Fatalf("%s 筛选 totalCount 期望 %s，实际 %s", tc.name, tc.total, got)
		}
	}
	// 非法状态必须 400 且稳定 reason。
	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks?state=TASK_NOPE", "console-ok", "", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("非法 state 期望 400，实际 %d: %s", status, string(raw))
	}
}

// TestConsoleReadTaskDetailPartialFailure 覆盖详情聚合与子块部分失败。
func TestConsoleReadTaskDetailPartialFailure(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "task.read")
	ctx := context.Background()
	taskID := "task-detail-1"
	seedConsoleTaskFull(t, h.url, taskID, 5, time.Now().UTC().Add(-time.Minute),
		`{"requestedVehicleId":"V-9","carrierNos":["AB123456CD","X"],`+
			`"actions":[{"type":3,"externalStationCode":"ST-1","layer":2}]}`)
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.task_actions (task_id, seq, action_type, external_station_code, layer)
		 VALUES ($1,1,3,'ST-1',2)`, taskID); err != nil {
		t.Fatalf("写有序动作失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
		  parameters, state, command_id, device_id, session_generation, result_state, committed_at)
		 VALUES ('intent-1',$1,$2,'STEP-01',1,'load','RACK-1','{}','succeeded','CMD-1','V-9',3,'succeeded',now())`,
		consoleSite, taskID); err != nil {
		t.Fatalf("写命令意图失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.handovers
		 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
		  outcome, occurred_at)
		 VALUES ('ho-detail-1',$1,$2,'STEP-01','L-1','P-1','P-1',1,now())`,
		consoleSite, taskID); err != nil {
		t.Fatalf("写交接失败: %v", err)
	}
	// 激活清单损坏：versions 子块失败，其余子块必须照常返回。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.activations
		 (activation_id, site_id, release_id, manifest, state, requested_by)
		 VALUES ('act-broken',$1,'REL-1','{"versions":"broken"}'::jsonb,'active','test')`,
		consoleSite); err != nil {
		t.Fatalf("写激活失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET activation_id='act-broken', policy_revision=7
		 WHERE task_id=$1`, taskID); err != nil {
		t.Fatalf("绑定激活失败: %v", err)
	}

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks/"+taskID, "console-ok", "", nil)
	body := readJSON(t, status, raw)
	if got := jsonStr(jsonMap(body, "summary"), "taskId"); got != taskID {
		t.Fatalf("summary.taskId 期望 %s，实际 %q", taskID, got)
	}
	if len(jsonList(body, "steps")) != 1 {
		t.Fatalf("steps 应有 1 条: %s", string(raw))
	}
	if len(jsonList(body, "handovers")) != 1 {
		t.Fatalf("handovers 应有 1 条: %s", string(raw))
	}
	payload := jsonMap(body, "payload")
	if len(jsonList(payload, "plannedActions")) != 1 {
		t.Fatalf("payload.plannedActions 应有 1 条")
	}
	carriers := jsonList(payload, "carrierNosMasked")
	if len(carriers) != 2 || carriers[0] != "AB****CD" || carriers[1] != "****" {
		t.Fatalf("载具号脱敏不符合 Q11 口径: %v", carriers)
	}
	blocks := jsonList(body, "blockErrors")
	if len(blocks) != 1 || jsonStr(blocks[0].(map[string]any), "block") != "versions" {
		t.Fatalf("期望 versions 子块失败，实际 %s", string(raw))
	}
	if jsonMap(body, "versions") != nil {
		t.Fatalf("versions 子块失败时不应返回版本组合")
	}

	// 不存在任务返回 404 + 稳定 reason。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks/task-missing", "console-ok", "", nil)
	if status != http.StatusNotFound {
		t.Fatalf("不存在任务期望 404，实际 %d: %s", status, string(raw))
	}
}

// TestConsoleReadEmptyData 覆盖全部只读路由的空数据语义。
func TestConsoleReadEmptyData(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "task.read", "fleet.read", "alarm.read", "system.read")
	paths := []string{
		"/console/tasks", "/console/devices", "/console/facilities",
		"/console/resources", "/console/waiting-graph", "/console/alarms",
	}
	for _, path := range paths {
		status, _, raw := h.request(http.MethodGet,
			"/api/v1/sites/"+consoleSite+path, "console-ok", "", nil)
		body := readJSON(t, status, raw)
		if len(jsonList(body, "items")) != 0 && len(jsonList(body, "edges")) != 0 {
			t.Fatalf("%s 空库应返回空列表: %s", path, string(raw))
		}
		page := jsonMap(body, "page")
		if got := jsonStr(page, "totalCount"); got != "" && got != "0" {
			t.Fatalf("%s 空库 totalCount 期望 0，实际 %q", path, got)
		}
		if jsonBool(page, "hasMore") {
			t.Fatalf("%s 空库 hasMore 必须为 false", path)
		}
	}
	// 生产控制面无状态行：200 且 mode.exists=false，不是 404/500。
	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/production-state", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	if jsonBool(jsonMap(body, "mode"), "exists") {
		t.Fatalf("空库不应存在生产状态行: %s", string(raw))
	}
	if jsonBool(body, "haEnabled") {
		t.Fatalf("未启用 HA 时 haEnabled 应为 false")
	}
	if gates := jsonList(body, "gates"); len(gates) != 0 {
		t.Fatalf("未启用 HA 时 gates 必须为空，实际 %d 条: %s", len(gates), string(raw))
	}
	// 租约不存在：leaseTokenPresent 必须为 false（省略即 false），且不出现 leaseToken 原文。
	if jsonBool(jsonMap(body, "mode"), "leaseTokenPresent") {
		t.Fatalf("无租约时 leaseTokenPresent 应为 false: %s", string(raw))
	}
	if strings.Contains(string(raw), `"leaseToken"`) {
		t.Fatalf("响应不得出现 leaseToken 字段: %s", string(raw))
	}
}

// TestConsoleReadDevicesGateAndPose 覆盖车辆清单、位姿与派发门禁只读值。
func TestConsoleReadDevicesGateAndPose(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "fleet.read")
	ctx := context.Background()
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, machine_type)
		 VALUES ('V-OK',$1,'dom-1','XQE201'), ('V-MANUAL',$1,'dom-1','XQE201')`,
		consoleSite); err != nil {
		t.Fatalf("写车辆失败: %v", err)
	}
	for _, device := range []string{"V-OK", "V-MANUAL"} {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.device_sessions
			 (device_id, site_id, session_generation, connection_id)
			 VALUES ($1,$2,1,'conn')`, device, consoleSite); err != nil {
			t.Fatalf("写会话失败: %v", err)
		}
	}
	snapshotOK := `{"session":{"deviceId":"V-OK","sessionGeneration":"1"},"snapshotSeq":"1",` +
		`"mode":"AUTOMATIC","pose":{"mapId":"m1","xM":1.5,"yM":2.5},"socPercent":63}`
	snapshotManual := `{"session":{"deviceId":"V-MANUAL","sessionGeneration":"1"},` +
		`"snapshotSeq":"1","mode":"MANUAL","pose":{"mapId":"m1","xM":0,"yM":0},"socPercent":40}`
	for device, snapshot := range map[string]string{"V-OK": snapshotOK, "V-MANUAL": snapshotManual} {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.device_states
			 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
			 VALUES ($1,$2,1,1,$3::jsonb,now())`, device, consoleSite, snapshot); err != nil {
			t.Fatalf("写快照失败: %v", err)
		}
	}

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/devices", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	items := jsonList(body, "items")
	if len(items) != 2 {
		t.Fatalf("期望 2 台车辆，实际 %d: %s", len(items), string(raw))
	}
	byID := map[string]map[string]any{}
	for _, item := range items {
		device := item.(map[string]any)
		byID[jsonStr(device, "deviceId")] = device
	}
	ok := byID["V-OK"]
	if ok == nil || !jsonBool(ok, "online") {
		t.Fatalf("V-OK 应在线: %s", string(raw))
	}
	if pose := jsonMap(ok, "pose"); jsonNumber(pose, "xM") != 1.5 {
		t.Fatalf("V-OK 位姿未返回: %s", string(raw))
	}
	if gate := jsonMap(ok, "gate"); !jsonBool(gate, "dispatchable") {
		t.Fatalf("V-OK 应可派发: %s", string(raw))
	}
	manualGate := jsonMap(byID["V-MANUAL"], "gate")
	if jsonBool(manualGate, "dispatchable") {
		t.Fatalf("人工接管车辆不应可派发")
	}
	reasons := jsonList(manualGate, "blockReasons")
	if len(reasons) != 1 || reasons[0] != "MANUAL_TAKEOVER" {
		t.Fatalf("期望 MANUAL_TAKEOVER，实际 %v", reasons)
	}
	// 按派发门禁筛选：只返回被阻断车辆。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/devices?dispatchable=false", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 1 {
		t.Fatalf("dispatchable=false 应只返回 1 台: %s", string(raw))
	}
}

// TestConsoleReadDevicesSiteModeUnavailable 覆盖生产模式读取失败时的门禁降级：
// 逐项 dispatchable=false、带 SITE_MODE_UNAVAILABLE，并进 blockErrors。
func TestConsoleReadDevicesSiteModeUnavailable(t *testing.T) {
	h := newConsoleE2E(t, true)
	h.seedGrant(t, consoleE2EPrincipal, "fleet.read")
	ctx := context.Background()
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, machine_type)
		 VALUES ('V-GATE',$1,'dom-1','XQE201')`, consoleSite); err != nil {
		t.Fatalf("写车辆失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_sessions
		 (device_id, site_id, session_generation, connection_id)
		 VALUES ('V-GATE',$1,1,'conn')`, consoleSite); err != nil {
		t.Fatalf("写会话失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
		 VALUES ('V-GATE',$1,1,1,'{"mode":"AUTOMATIC","pose":{"mapId":"m1"}}'::jsonb,now())`,
		consoleSite); err != nil {
		t.Fatalf("写快照失败: %v", err)
	}
	// 注入 store 错误：临时改掉生产状态表名，让 GetProductionState 真实失败。
	if _, err := h.conn.Exec(ctx,
		`ALTER TABLE rcs_core.site_production_states RENAME TO site_production_states_offline`); err != nil {
		t.Fatalf("注入 store 错误失败: %v", err)
	}
	t.Cleanup(func() {
		if _, err := h.conn.Exec(context.Background(),
			`ALTER TABLE rcs_core.site_production_states_offline RENAME TO site_production_states`); err != nil {
			t.Errorf("恢复生产状态表失败: %v", err)
		}
	})

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/devices", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	blocks := jsonList(body, "blockErrors")
	if len(blocks) == 0 || jsonStr(blocks[0].(map[string]any), "block") != "siteMode" {
		t.Fatalf("生产模式读取失败必须进 blockErrors[siteMode]: %s", string(raw))
	}
	items := jsonList(body, "items")
	if len(items) != 1 {
		t.Fatalf("期望 1 台车辆，实际 %d: %s", len(items), string(raw))
	}
	gate := jsonMap(items[0].(map[string]any), "gate")
	if jsonBool(gate, "dispatchable") {
		t.Fatalf("生产模式不可读时不得出现 dispatchable=true: %s", string(raw))
	}
	found := false
	for _, reason := range jsonList(gate, "blockReasons") {
		if reason == "SITE_MODE_UNAVAILABLE" {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺少 SITE_MODE_UNAVAILABLE: %s", string(raw))
	}
	// 按可派发筛选时不应返回任何车辆（不能把未知当可派发）。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/devices?dispatchable=true", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 0 {
		t.Fatalf("生产模式不可读时 dispatchable=true 必须为空: %s", string(raw))
	}
}

// TestConsoleReadAuthStoreUnavailable 覆盖授权表读取失败：503 而不是 403。
func TestConsoleReadAuthStoreUnavailable(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "task.read")
	ctx := context.Background()
	if _, err := h.conn.Exec(ctx,
		`ALTER TABLE rcs_core.console_grants RENAME TO console_grants_offline`); err != nil {
		t.Fatalf("注入 store 错误失败: %v", err)
	}
	t.Cleanup(func() {
		if _, err := h.conn.Exec(context.Background(),
			`ALTER TABLE rcs_core.console_grants_offline RENAME TO console_grants`); err != nil {
			t.Errorf("恢复授权表失败: %v", err)
		}
	})

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks", "console-ok", "", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("授权表不可读期望 503，实际 %d: %s", status, string(raw))
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("错误信封不是 JSON: %v (%s)", err, string(raw))
	}
	if got := jsonStr(envelope, "reason"); got != "AUTH_STORE_UNAVAILABLE" {
		t.Fatalf("reason 期望 AUTH_STORE_UNAVAILABLE，实际 %q: %s", got, string(raw))
	}
}

// TestConsoleReadFacilitiesResourcesWaitingGraph 覆盖设施/资源/等待图派生。
func TestConsoleReadFacilitiesResourcesWaitingGraph(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "fleet.read")
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := h.conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("SQL 失败: %v\n%s", err, sql)
		}
	}
	exec(`INSERT INTO rcs_core.chargers (charger_id, site_id, resource_id, machine_types)
	      VALUES ('CH-1',$1,'RES-CH-1','{XQE201}')`, consoleSite)
	// command_intents 对 tasks 有外键：先补齐设施动作涉及的四个任务。
	for _, taskID := range []string{"task-lift", "task-a", "task-b"} {
		seedConsoleTaskFull(t, h.url, taskID, 5, time.Now().UTC().Add(-time.Minute), `{}`)
	}
	exec(`INSERT INTO rcs_core.resource_authorizations
	      (site_id, physical_resource_id, authorization_version, state, capacity_unit)
	      VALUES ($1,'RES-CH-1',3,'RESERVED',1), ($1,'RES-LIFT-1',9,'UNKNOWN',1)`, consoleSite)
	exec(`INSERT INTO rcs_core.device_occupancy
	      (site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
	      VALUES ($1,'RES-LIFT-1','LIFT-1','unknown',9,now())`, consoleSite)
	exec(`INSERT INTO rcs_core.command_intents
	      (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
	       parameters, state, command_id, device_id, session_generation, result_state, committed_at)
	      VALUES ('intent-lift',$1,'task-lift','STEP-02',1,'lift.request_floor','RES-LIFT-1',
	              '{}','committed','CMD-LIFT','LIFT-1',1,NULL,now())`, consoleSite)
	exec(`INSERT INTO rcs_core.resource_reservations
	      (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
	       task_id, vehicle_id, capacity_unit, window_start, window_end, state, authorization_version)
	      VALUES ('resv-1',$1,'dom-1','RES-LIFT-1','cg-1','task-lift','V-9',1,
	              now()-interval '1 minute', now()+interval '5 minutes','RESERVED',9)`, consoleSite)
	exec(`INSERT INTO rcs_core.wait_edges
	      (edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_task_id, reason)
	      VALUES ('edge-a',$1,'dom-1','task-a','RES-LIFT-1','task-b','等待电梯'),
	             ('edge-b',$1,'dom-1','task-b','RES-LIFT-1','task-a','等待对方释放')`, consoleSite)

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/facilities", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	items := jsonList(body, "items")
	if len(items) != 2 {
		t.Fatalf("设施清单期望 2 条（充电桩 + 电梯资源），实际 %d: %s", len(items), string(raw))
	}
	var lift map[string]any
	for _, item := range items {
		facility := item.(map[string]any)
		if jsonStr(facility, "resourceId") == "RES-LIFT-1" {
			lift = facility
		}
	}
	// V1.2：设施种类统一大写，电梯对外为 ELEVATOR（LIFT 仅作入参别名）。
	if lift == nil || jsonStr(lift, "kind") != "ELEVATOR" {
		t.Fatalf("RES-LIFT-1 类型应由设施动作推导为 ELEVATOR: %s", string(raw))
	}
	if len(jsonList(lift, "pendingActions")) != 1 {
		t.Fatalf("电梯应有 1 条未决动作: %s", string(raw))
	}
	if !jsonBool(lift, "frozen") {
		t.Fatalf("未知占用应标记冻结: %s", string(raw))
	}
	if gaps := jsonList(body, "gaps"); len(gaps) == 0 {
		t.Fatalf("设施清单必须显式标注数据缺口")
	}

	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/resources", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 2 {
		t.Fatalf("资源账本期望 2 条: %s", string(raw))
	}
	if jsonNumber(body, "frozenCount") != 1 || jsonNumber(body, "unknownCount") != 1 {
		t.Fatalf("冻结/未知计数不符: %s", string(raw))
	}
	for _, item := range jsonList(body, "items") {
		resource := item.(map[string]any)
		if jsonStr(resource, "resourceId") == "RES-LIFT-1" &&
			len(jsonList(resource, "reservations")) != 1 {
			t.Fatalf("RES-LIFT-1 应有 1 条有效预约: %s", string(raw))
		}
	}
	// 授权状态筛选（大写枚举，避免大小写不一致导致空结果）。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/resources?state=UNKNOWN", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 1 {
		t.Fatalf("state=UNKNOWN 应只返回 1 条: %s", string(raw))
	}

	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/waiting-graph", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "edges")) != 2 {
		t.Fatalf("等待图期望 2 条边: %s", string(raw))
	}
	if len(jsonList(body, "cycleRiskEdgeIds")) != 2 {
		t.Fatalf("双向等待应标记 2 条 2 环风险边: %s", string(raw))
	}
}

// TestConsoleReadFacilityKindsAndCargoHold 覆盖设施 kind 的新前缀口径与平台持货：
// lift./elevator. 都归 ELEVATOR，cargoLift. 归 CARGO_LIFT，未知前缀回落 RESOURCE；
// CARGO_HELD 且无车持有必须在设施视图带出，不能显示为空闲。
func TestConsoleReadFacilityKindsAndCargoHold(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "fleet.read")
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := h.conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("SQL 失败: %v\n%s", err, sql)
		}
	}
	for _, taskID := range []string{"task-lift", "task-elev", "task-cargo", "task-unk"} {
		seedConsoleTaskFull(t, h.url, taskID, 5, time.Now().UTC().Add(-time.Minute), `{}`)
	}
	exec(`INSERT INTO rcs_core.resource_authorizations
	      (site_id, physical_resource_id, authorization_version, state, capacity_unit)
	      VALUES ($1,'RES-LIFT',1,'RESERVED',1), ($1,'RES-ELEV',1,'RESERVED',1),
	             ($1,'RES-CARGO',1,'OCCUPIED',1), ($1,'RES-UNK',1,'RESERVED',1)`, consoleSite)
	// RES-UNK 通过实际占用进入清单，其唯一动作是未知前缀，kind 必须回落 RESOURCE。
	exec(`INSERT INTO rcs_core.device_occupancy
	      (site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
	      VALUES ($1,'RES-UNK','PLC-1','clear',1,now())`, consoleSite)
	exec(`INSERT INTO rcs_core.command_intents
	      (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
	       parameters, state, command_id, device_id, session_generation, result_state, committed_at)
	      VALUES ('intent-lift',$1,'task-lift','STEP-01',1,'lift.request_floor','RES-LIFT',
	              '{}','committed','CMD-LIFT','LIFT-1',1,NULL,now()),
	             ('intent-elev',$1,'task-elev','STEP-01',1,'elevator.request_floor','RES-ELEV',
	              '{}','committed','CMD-ELEV','ELEV-1',1,NULL,now()),
	             ('intent-cargo',$1,'task-cargo','STEP-01',1,'cargoLift.request_dropoff','RES-CARGO',
	              '{}','committed','CMD-CARGO','CLIFT-1',1,NULL,now()),
	             ('intent-unk',$1,'task-unk','STEP-01',1,'vendor.custom','RES-UNK',
	              '{}','committed','CMD-UNK','PLC-1',1,NULL,now())`, consoleSite)
	// P-32：源车退出后平台持货，vehicle_id 为空但 hold_state/cargo_transfer_id 非空。
	exec(`INSERT INTO rcs_core.resource_reservations
	      (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
	       task_id, vehicle_id, handoff_id, cargo_transfer_id, hold_state, capacity_unit,
	       window_start, window_end, state, authorization_version)
	      VALUES ('resv-cargo',$1,'dom-1','RES-CARGO','cg-cargo','task-cargo',NULL,NULL,'CT-1',
	              'CARGO_HELD',1,now()-interval '1 minute',now()+interval '5 minutes',
	              'OCCUPIED',1)`, consoleSite)

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/facilities", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	byID := map[string]map[string]any{}
	for _, item := range jsonList(body, "items") {
		facility := item.(map[string]any)
		byID[jsonStr(facility, "resourceId")] = facility
	}
	wantKind := map[string]string{
		"RES-LIFT": "ELEVATOR", "RES-ELEV": "ELEVATOR",
		"RES-CARGO": "CARGO_LIFT", "RES-UNK": "RESOURCE",
	}
	for resourceID, want := range wantKind {
		facility := byID[resourceID]
		if facility == nil {
			t.Fatalf("%s 应出现在设施清单: %s", resourceID, string(raw))
		}
		if got := jsonStr(facility, "kind"); got != want {
			t.Fatalf("%s kind=%q，期望 %q: %s", resourceID, got, want, string(raw))
		}
	}
	cargo := byID["RES-CARGO"]
	if jsonStr(cargo, "holdState") != "CARGO_HELD" ||
		jsonStr(cargo, "holdVehicleId") != "" ||
		jsonStr(cargo, "holdCargoTransferId") != "CT-1" {
		t.Fatalf("平台持货应带出 CARGO_HELD/无车/运输单: %s", string(raw))
	}
	// 旧筛选别名 LIFT 归一为 ELEVATOR，不产生第二个电梯类。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/facilities?kind=LIFT", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 2 {
		t.Fatalf("kind=LIFT 应等价 ELEVATOR 返回 2 条: %s", string(raw))
	}
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/facilities?kind=CARGO_LIFT", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 1 ||
		jsonStr(jsonList(body, "items")[0].(map[string]any), "resourceId") != "RES-CARGO" {
		t.Fatalf("kind=CARGO_LIFT 应只返回 RES-CARGO: %s", string(raw))
	}
}

// TestConsoleReadFacilityKindFiltersDisjoint 覆盖 kind 筛选与 kind 展示同口径：
// RESOURCE 不得把门/电梯/提升机/输送线卷进「未归类」，且 RESOURCE、ELEVATOR、
// CARGO_LIFT 三个筛选结果两两不重叠，并集等于全量中这三个类别的全部记录。
func TestConsoleReadFacilityKindFiltersDisjoint(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "fleet.read")
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := h.conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("SQL 失败: %v\n%s", err, sql)
		}
	}
	for _, taskID := range []string{"task-gate", "task-lift", "task-elev",
		"task-cargo", "task-conv", "task-unk"} {
		seedConsoleTaskFull(t, h.url, taskID, 5, time.Now().UTC().Add(-time.Minute), `{}`)
	}
	// 充电桩靠主数据进入清单；其余靠设施动作前缀或实际占用进入清单。
	exec(`INSERT INTO rcs_core.chargers (charger_id, site_id, resource_id, machine_types)
	      VALUES ('CH-1',$1,'RES-CHARGER','{XQE201}')`, consoleSite)
	exec(`INSERT INTO rcs_core.resource_authorizations
	      (site_id, physical_resource_id, authorization_version, state, capacity_unit)
	      VALUES ($1,'RES-CHARGER',1,'RESERVED',1), ($1,'RES-GATE',1,'RESERVED',1),
	             ($1,'RES-LIFT',1,'RESERVED',1), ($1,'RES-ELEV',1,'RESERVED',1),
	             ($1,'RES-CARGO',1,'RESERVED',1), ($1,'RES-CONV',1,'RESERVED',1),
	             ($1,'RES-UNK',1,'RESERVED',1), ($1,'RES-PLAIN',1,'RESERVED',1)`, consoleSite)
	// RES-UNK 只有未知前缀动作，RES-PLAIN 只有实际占用，二者都必须回落 RESOURCE。
	exec(`INSERT INTO rcs_core.device_occupancy
	      (site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
	      VALUES ($1,'RES-UNK','PLC-1','clear',1,now()),
	             ($1,'RES-PLAIN','PLC-2','clear',1,now())`, consoleSite)
	exec(`INSERT INTO rcs_core.command_intents
	      (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
	       parameters, state, command_id, device_id, session_generation, result_state, committed_at)
	      VALUES ('intent-gate',$1,'task-gate','STEP-01',1,'gate.open','RES-GATE',
	              '{}','committed','CMD-GATE','GATE-1',1,NULL,now()),
	             ('intent-lift',$1,'task-lift','STEP-01',1,'lift.request_floor','RES-LIFT',
	              '{}','committed','CMD-LIFT','LIFT-1',1,NULL,now()),
	             ('intent-elev',$1,'task-elev','STEP-01',1,'elevator.request_floor','RES-ELEV',
	              '{}','committed','CMD-ELEV','ELEV-1',1,NULL,now()),
	             ('intent-cargo',$1,'task-cargo','STEP-01',1,'cargoLift.request_dropoff','RES-CARGO',
	              '{}','committed','CMD-CARGO','CLIFT-1',1,NULL,now()),
	             ('intent-conv',$1,'task-conv','STEP-01',1,'conveyor.start','RES-CONV',
	              '{}','committed','CMD-CONV','CONV-1',1,NULL,now()),
	             ('intent-unk',$1,'task-unk','STEP-01',1,'vendor.custom','RES-UNK',
	              '{}','committed','CMD-UNK','PLC-1',1,NULL,now())`, consoleSite)

	// list 取一次设施清单，返回资源 ID 顺序集合与 ID→kind 映射。
	list := func(filter string) ([]string, map[string]string) {
		t.Helper()
		path := "/api/v1/sites/" + consoleSite + "/console/facilities"
		if filter != "" {
			path += "?kind=" + filter
		}
		status, _, raw := h.request(http.MethodGet, path, "console-ok", "", nil)
		body := readJSON(t, status, raw)
		ids := make([]string, 0, len(jsonList(body, "items")))
		kinds := map[string]string{}
		for _, item := range jsonList(body, "items") {
			facility := item.(map[string]any)
			id := jsonStr(facility, "resourceId")
			ids = append(ids, id)
			kinds[id] = jsonStr(facility, "kind")
		}
		if total := jsonStr(jsonMap(body, "page"), "totalCount"); total != fmt.Sprint(len(ids)) {
			t.Fatalf("%q 清单 totalCount=%s 与返回条数 %d 不一致: %s",
				filter, total, len(ids), string(raw))
		}
		return ids, kinds
	}

	allIDs, allKinds := list("")
	wantAll := map[string]string{
		"RES-CHARGER": "CHARGER", "RES-GATE": "GATE",
		"RES-LIFT": "ELEVATOR", "RES-ELEV": "ELEVATOR",
		"RES-CARGO": "CARGO_LIFT", "RES-CONV": "CONVEYOR",
		"RES-UNK": "RESOURCE", "RES-PLAIN": "RESOURCE",
	}
	if len(allIDs) != len(wantAll) {
		t.Fatalf("全量设施清单期望 %d 条，实际 %d: %v", len(wantAll), len(allIDs), allIDs)
	}
	for id, want := range wantAll {
		if got := allKinds[id]; got != want {
			t.Fatalf("%s 全量 kind=%q，期望 %q", id, got, want)
		}
	}

	// 三个筛选的期望集合：按 kind 展示口径，RESOURCE 只保留无法归类的记录。
	wantByFilter := map[string]map[string]bool{
		"RESOURCE":   {"RES-UNK": true, "RES-PLAIN": true},
		"ELEVATOR":   {"RES-LIFT": true, "RES-ELEV": true},
		"CARGO_LIFT": {"RES-CARGO": true},
	}
	union := map[string]bool{}
	for _, filter := range []string{"RESOURCE", "ELEVATOR", "CARGO_LIFT"} {
		ids, kinds := list(filter)
		want := wantByFilter[filter]
		if len(ids) != len(want) {
			t.Fatalf("kind=%s 期望 %d 条，实际 %d: %v", filter, len(want), len(ids), ids)
		}
		for _, id := range ids {
			if !want[id] {
				t.Fatalf("kind=%s 不应返回 %s（全量 kind=%q）", filter, id, allKinds[id])
			}
			if got := kinds[id]; got != filter {
				t.Fatalf("kind=%s 返回项 %s 的 kind=%q，筛选与展示不一致", filter, id, got)
			}
			if union[id] {
				t.Fatalf("kind=%s 与其他类别筛选结果重叠：%s", filter, id)
			}
			union[id] = true
		}
		// 旧别名 LIFT 与 ELEVATOR 等价，不得产生第二个电梯类。
		if filter == "ELEVATOR" {
			aliasIDs, _ := list("LIFT")
			if len(aliasIDs) != len(ids) {
				t.Fatalf("kind=LIFT 应与 kind=ELEVATOR 等价，实际 %v vs %v", aliasIDs, ids)
			}
		}
	}
	// 并集语义：三个筛选的并集等于全量中这三类的全部记录。
	wantUnion := 0
	for _, kind := range allKinds {
		switch kind {
		case "RESOURCE", "ELEVATOR", "CARGO_LIFT":
			wantUnion++
		}
	}
	if len(union) != wantUnion {
		t.Fatalf("三个筛选并集 %d 条与全量口径 %d 条不一致: %v", len(union), wantUnion, union)
	}
	for _, id := range allIDs {
		switch allKinds[id] {
		case "RESOURCE", "ELEVATOR", "CARGO_LIFT":
			if !union[id] {
				t.Fatalf("%s（kind=%s）应出现在对应筛选结果中", id, allKinds[id])
			}
		}
	}
}

// TestConsoleReadAlarmsDerived 覆盖四类告警派生、三态与责任人缺口。
func TestConsoleReadAlarmsDerived(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "alarm.read")
	ctx := context.Background()
	// 设备离线：有会话、快照超过判定窗。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id)
		 VALUES ('V-OFFLINE',$1,'dom-1'), ('V-LOW',$1,'dom-1')`, consoleSite); err != nil {
		t.Fatalf("写车辆失败: %v", err)
	}
	for _, device := range []string{"V-OFFLINE", "V-LOW"} {
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.device_sessions
			 (device_id, site_id, session_generation, connection_id)
			 VALUES ($1,$2,1,'conn')`, device, consoleSite); err != nil {
			t.Fatalf("写会话失败: %v", err)
		}
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
		 VALUES ('V-OFFLINE',$1,1,1,'{"mode":"AUTOMATIC"}'::jsonb,now()-interval '10 minutes')`,
		consoleSite); err != nil {
		t.Fatalf("写离线快照失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
		 VALUES ('V-LOW',$1,1,1,'{"mode":"AUTOMATIC","socPercent":8}'::jsonb,now())`,
		consoleSite); err != nil {
		t.Fatalf("写低电量快照失败: %v", err)
	}
	// 任务等待超时：未终态且长时间未推进。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class, task_version,
		  request_digest, program, updated_at)
		 VALUES ('task-stuck',$1,'wms','EXT-STUCK',3,1,1,'digest','{}'::jsonb,
		         now()-interval '30 minutes')`, consoleSite); err != nil {
		t.Fatalf("写卡滞任务失败: %v", err)
	}
	// 回传积压：待修复事件存在即告警（阈值 1）。
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-backlog", destination: "wms-1", status: "review", attempt: 9,
		payload: []byte(`{"eventId":"evt-backlog"}`),
	})

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/alarms?backlogThreshold=1", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	categories := map[string]bool{}
	for _, item := range jsonList(body, "items") {
		alarm := item.(map[string]any)
		categories[jsonStr(alarm, "category")] = true
		if jsonStr(alarm, "state") != "PRODUCED" {
			t.Fatalf("当前只应派生 PRODUCED: %s", string(raw))
		}
		if jsonStr(alarm, "owner") != "" {
			t.Fatalf("现有模型无告警责任人，owner 必须为空: %s", string(raw))
		}
		if jsonStr(alarm, "alarmId") == "" {
			t.Fatalf("告警 ID 不能为空: %s", string(raw))
		}
	}
	for _, want := range []string{"DEVICE_OFFLINE", "TASK_WAIT_TIMEOUT", "OUTBOX_BACKLOG", "BATTERY_CHARGER"} {
		if !categories[want] {
			t.Fatalf("缺少 %s 告警: %s", want, string(raw))
		}
	}
	if len(jsonList(body, "gaps")) == 0 {
		t.Fatalf("告警必须标注实体/确认/桩故障缺口")
	}
	// 告警分页：pageSize=2 取两页，游标不重复且末页不再签游标。
	seenAlarms := map[string]bool{}
	token := ""
	for page := 0; page < 4; page++ {
		path := "/api/v1/sites/" + consoleSite + "/console/alarms?pageSize=2&backlogThreshold=1"
		if token != "" {
			path += "&pageToken=" + token
		}
		status, _, raw = h.request(http.MethodGet, path, "console-ok", "", nil)
		body = readJSON(t, status, raw)
		for _, item := range jsonList(body, "items") {
			id := jsonStr(item.(map[string]any), "alarmId")
			if seenAlarms[id] {
				t.Fatalf("告警分页重复 %s", id)
			}
			seenAlarms[id] = true
		}
		token = jsonStr(jsonMap(body, "page"), "nextPageToken")
		if token == "" {
			break
		}
	}
	if len(seenAlarms) != 4 {
		t.Fatalf("告警分页应覆盖 4 条，实际 %d", len(seenAlarms))
	}
	// 确认/恢复态无持久化来源：返回空结果而不是伪造。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/alarms?state=ACKNOWLEDGED", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if len(jsonList(body, "items")) != 0 {
		t.Fatalf("无告警实体时 ACKNOWLEDGED 必须为空: %s", string(raw))
	}
}

// TestConsoleReadProductionStateAndPermissions 覆盖 D18 六视图与只读鉴权。
func TestConsoleReadProductionStateAndPermissions(t *testing.T) {
	h := newConsoleE2E(t, true)
	h.seedGrant(t, consoleE2EPrincipal, "system.read", "system.read.sensitive")
	// 隔离证据文件存在时应返回内容。
	evidence := []byte(`{"method":"BMC","target":"node-a","approvedBy":["ops-a","ops-b"]}`)
	if err := os.WriteFile(filepath.Join(h.gateDir, "fence-evidence.json"), evidence, 0o600); err != nil {
		t.Fatalf("写隔离证据失败: %v", err)
	}

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/production-state", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	if !jsonBool(body, "haEnabled") {
		t.Fatalf("启用 HA 时 haEnabled 应为 true: %s", string(raw))
	}
	mode := jsonMap(body, "mode")
	if !jsonBool(mode, "exists") || jsonStr(mode, "mode") != "ACTIVE_SYNC" {
		t.Fatalf("生产模式期望 ACTIVE_SYNC: %s", string(raw))
	}
	// 租约令牌只暴露"是否存在"：不得出现 leaseToken 字段/原文，存在租约时 present 为 true。
	if _, ok := mode["leaseToken"]; ok || strings.Contains(string(raw), `"leaseToken"`) {
		t.Fatalf("响应不得出现 leaseToken 字段: %s", string(raw))
	}
	if !jsonBool(mode, "leaseTokenPresent") {
		t.Fatalf("存在生产租约时 leaseTokenPresent 必须为 true: %s", string(raw))
	}
	epoch := jsonMap(body, "epoch")
	if !jsonBool(epoch, "hasEpoch") || jsonStr(epoch, "epoch") == "" {
		t.Fatalf("站点代次视图缺失: %s", string(raw))
	}
	gates := jsonList(body, "gates")
	if len(gates) != 2 {
		t.Fatalf("三重门禁应返回 ingress/dispatch 两条: %s", string(raw))
	}
	for _, item := range gates {
		if !jsonBool(item.(map[string]any), "approved") {
			t.Fatalf("门禁应已批准: %s", string(raw))
		}
	}
	if lease := jsonMap(body, "lease"); !jsonBool(lease, "found") || !jsonBool(lease, "active") {
		t.Fatalf("生产租约视图缺失: %s", string(raw))
	}
	if evidenceView := jsonMap(body, "isolationEvidence"); !jsonBool(evidenceView, "present") ||
		jsonStr(evidenceView, "contentJson") == "" {
		t.Fatalf("隔离证据未返回: %s", string(raw))
	}
	if jsonMap(body, "reconciliation") == nil {
		t.Fatalf("在途对账视图缺失: %s", string(raw))
	}

	// 鉴权：无令牌 401、令牌无授权 403（fail-closed），处置路由不因只读扩展而放开。
	if status, _, _ := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks", "", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("无令牌期望 401，实际 %d", status)
	}
	if status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks", "console-nogrant", "", nil); status != http.StatusForbidden {
		t.Fatalf("无授权期望 403，实际 %d: %s", status, string(raw))
	}
	// 站点不匹配：403。
	if status, _, _ := h.request(http.MethodGet,
		"/api/v1/sites/other-site/console/tasks", "console-ok", "", nil); status != http.StatusForbidden {
		t.Fatalf("站点不符期望 403，实际 %d", status)
	}
}

// TestConsoleReadProductionStateFrozenIntentCount 覆盖许可冻结意图的只读计数：
// 用真实解冻/冻结存储入口造出 result_state='frozen' 后
// GET /console/production-state 的 reconciliation.frozenIntents 为 1，解冻后归零。
// 计数只读，不改变任务状态与调度/解冻逻辑。
func TestConsoleReadProductionStateFrozenIntentCount(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "system.read")
	ctx := context.Background()
	taskID, intentID := "task-frozen-count", "intent-frozen-count"
	seedConsoleTaskFull(t, h.url, taskID, 5, time.Now().UTC().Add(-time.Minute), `{}`)
	// 命令意图初始为未决（result_state=NULL），与许可失败前的正常派发态一致。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
		  parameters, state, command_id, device_id, session_generation, result_state, committed_at)
		 VALUES ($1,$2,$3,'STEP-01',1,'load','RACK-1','{}','committed','CMD-FROZEN-1',
		         'V-9',1,NULL,now())`, intentID, consoleSite, taskID); err != nil {
		t.Fatalf("写命令意图失败: %v", err)
	}
	path := "/api/v1/sites/" + consoleSite + "/console/production-state"
	frozenIntents := func() float64 {
		t.Helper()
		status, _, raw := h.request(http.MethodGet, path, "console-ok", "", nil)
		body := readJSON(t, status, raw)
		return jsonNumber(jsonMap(body, "reconciliation"), "frozenIntents")
	}

	// 冻结前：没有 frozen 意图，计数为 0（protojson 零值省略，读取按 0 处理）。
	if got := frozenIntents(); got != 0 {
		t.Fatalf("冻结前 frozenIntents 期望 0，实际 %v", got)
	}
	// 走真实冻结入口（工作者预算用尽时调用的同一方法）造出 frozen 意图。
	if changed, err := h.store.FreezePermitIntent(ctx, consoleSite, taskID, intentID); err != nil {
		t.Fatalf("冻结命令意图失败: %v", err)
	} else if !changed {
		t.Fatalf("前置不成立：命令意图未由未决迁移为 frozen")
	}
	if got := frozenIntents(); got != 1 {
		t.Fatalf("存在 frozen 意图时 frozenIntents 期望 1，实际 %v", got)
	}
	// 解冻（工作者复核时点调用的同一方法）后计数必须归零。
	if changed, err := h.store.UnfreezeIntentResult(ctx, consoleSite, taskID, intentID); err != nil {
		t.Fatalf("解冻命令意图失败: %v", err)
	} else if !changed {
		t.Fatalf("前置不成立：命令意图未由 frozen 解冻")
	}
	if got := frozenIntents(); got != 0 {
		t.Fatalf("解冻后 frozenIntents 期望 0，实际 %v", got)
	}
}

// jsonStrings 把数组字段转为字符串切片（缺省为空）。
func jsonStrings(value map[string]any, key string) []string {
	var out []string
	for _, item := range jsonList(value, key) {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// seedProductionDegradedGrant 写入一条当前代次有效的降级授权，供 D-06 打码断言使用。
func seedProductionDegradedGrant(t *testing.T, h *consoleE2E) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(),
		`INSERT INTO rcs_core.degradation_grants
		 (grant_id, site_id, epoch, timeline_id, scope, reason, requested_by,
		  approved_by, ticket, granted_at, expires_at, state, protection_level)
		 VALUES ('grant-d06',$1,
		         (SELECT MAX(epoch) FROM rcs_core.site_epoch WHERE site_id=$1),1,
		         '{"allowedActions":["dispatch"],"domains":["dom-1"]}'::jsonb,
		         'D-06 打码用例','ops-requester',ARRAY['ops-a','ops-b'],'CHG-D06',
		         now(),now()+interval '10 minutes','active','DEGRADED')`, consoleSite); err != nil {
		t.Fatalf("写入降级授权失败: %v", err)
	}
}

// d06RedactedFieldPaths 是调度员视角必须登记的打码字段稳定路径。
var d06RedactedFieldPaths = []string{
	"mode.updatedBy",
	"epoch.timelineId", "epoch.promotedBy", "epoch.reason",
	"gates[].approvers", "gates[].scope", "gates[].ticket", "gates[].actor", "gates[].bootId",
	"lease.holderNode", "lease.holderInstance", "lease.grantId",
	"degradedGrant.scopeJson", "degradedGrant.approvedBy", "degradedGrant.ticket",
}

// TestConsoleReadProductionStateFieldVisibilityByRole 覆盖 D-06 字段级可见性：
// 运维（system.read + system.read.sensitive）拿全量；调度员（仅 system.read）
// 返回 200 + 零值 + redactedFields/redactedBlocks，隔离证据整块不可见。
func TestConsoleReadProductionStateFieldVisibilityByRole(t *testing.T) {
	h := newConsoleE2E(t, true)
	h.seedGrant(t, consoleE2EPrincipal, "system.read", "system.read.sensitive")
	h.seedGrant(t, "bob", "system.read")
	if err := os.WriteFile(filepath.Join(h.gateDir, "fence-evidence.json"),
		[]byte(`{"method":"BMC","target":"node-a","approvedBy":["ops-a","ops-b"]}`), 0o600); err != nil {
		t.Fatalf("写隔离证据失败: %v", err)
	}
	seedProductionDegradedGrant(t, h)
	path := "/api/v1/sites/" + consoleSite + "/console/production-state"

	// 运维：全量可见，无打码登记。
	status, _, raw := h.request(http.MethodGet, path, "console-ok", "", nil)
	opsBody := readJSON(t, status, raw)
	if got := jsonStr(jsonMap(opsBody, "mode"), "updatedBy"); got != "test" {
		t.Fatalf("运维应看到 mode.updatedBy=test，实际 %q: %s", got, string(raw))
	}
	epoch := jsonMap(opsBody, "epoch")
	if jsonStr(epoch, "timelineId") != "1" || jsonStr(epoch, "promotedBy") != "rcs-core" ||
		jsonStr(epoch, "reason") != "promote" {
		t.Fatalf("运维应看到代次明细: %s", string(raw))
	}
	gates := jsonList(opsBody, "gates")
	if len(gates) != 2 {
		t.Fatalf("门禁应返回两条: %s", string(raw))
	}
	firstGate := gates[0].(map[string]any)
	if len(jsonStrings(firstGate, "approvers")) != 2 || jsonStr(firstGate, "scope") != "site" ||
		jsonStr(firstGate, "ticket") != "CHG-CONSOLE" || jsonStr(firstGate, "actor") != "ops" ||
		jsonStr(firstGate, "bootId") == "" {
		t.Fatalf("运维应看到门禁审批人/范围/工单/操作者/bootId: %s", string(raw))
	}
	lease := jsonMap(opsBody, "lease")
	if jsonStr(lease, "holderNode") == "" || jsonStr(lease, "holderInstance") == "" {
		t.Fatalf("运维应看到租约持有者: %s", string(raw))
	}
	grant := jsonMap(opsBody, "degradedGrant")
	if !jsonBool(grant, "found") || jsonStr(grant, "scopeJson") == "" ||
		len(jsonStrings(grant, "approvedBy")) != 2 || jsonStr(grant, "ticket") != "CHG-D06" {
		t.Fatalf("运维应看到降级授权敏感字段: %s", string(raw))
	}
	if jsonMap(opsBody, "isolationEvidence") == nil {
		t.Fatalf("运维应看到隔离证据: %s", string(raw))
	}
	if fields := jsonStrings(opsBody, "redactedFields"); len(fields) != 0 {
		t.Fatalf("运维请求不应登记打码字段: %v", fields)
	}
	if blocks := jsonStrings(opsBody, "redactedBlocks"); len(blocks) != 0 {
		t.Fatalf("运维请求不应登记打码块: %v", blocks)
	}

	// 调度员：200（不是 403），业务字段可见、敏感字段打码。
	status, _, raw = h.request(http.MethodGet, path, "console-nogrant", "", nil)
	dispatchBody := readJSON(t, status, raw)
	if !jsonBool(dispatchBody, "haEnabled") {
		t.Fatalf("调度员应看到 haEnabled: %s", string(raw))
	}
	dispatchMode := jsonMap(dispatchBody, "mode")
	if jsonStr(dispatchMode, "mode") != "ACTIVE_SYNC" {
		t.Fatalf("调度员应看到生产模式: %s", string(raw))
	}
	if _, ok := dispatchMode["updatedBy"]; ok {
		t.Fatalf("调度员不得看到 mode.updatedBy: %s", string(raw))
	}
	dispatchEpoch := jsonMap(dispatchBody, "epoch")
	if dispatchEpoch["hasEpoch"] != true || jsonStr(dispatchEpoch, "epoch") != "1" {
		t.Fatalf("调度员应看到代次状态: %s", string(raw))
	}
	for _, key := range []string{"timelineId", "promotedBy", "reason"} {
		if _, ok := dispatchEpoch[key]; ok {
			t.Fatalf("调度员不得看到 epoch.%s: %s", key, string(raw))
		}
	}
	dispatchGates := jsonList(dispatchBody, "gates")
	if len(dispatchGates) != 2 {
		t.Fatalf("调度员应看到两条门禁状态: %s", string(raw))
	}
	for _, item := range dispatchGates {
		gate := item.(map[string]any)
		if jsonStr(gate, "gate") == "" || !jsonBool(gate, "approved") || jsonStr(gate, "expiresAt") == "" {
			t.Fatalf("调度员应看到门禁号/批准/到期: %s", string(raw))
		}
		for _, key := range []string{"approvers", "scope", "ticket", "actor", "bootId"} {
			if _, ok := gate[key]; ok {
				t.Fatalf("调度员不得看到 gates[].%s: %s", key, string(raw))
			}
		}
	}
	dispatchLease := jsonMap(dispatchBody, "lease")
	if !jsonBool(dispatchLease, "found") || !jsonBool(dispatchLease, "active") ||
		jsonStr(dispatchLease, "mode") == "" || jsonStr(dispatchLease, "protectionTier") == "" {
		t.Fatalf("调度员应看到租约健康度: %s", string(raw))
	}
	for _, key := range []string{"holderNode", "holderInstance", "grantId"} {
		if _, ok := dispatchLease[key]; ok {
			t.Fatalf("调度员不得看到 lease.%s: %s", key, string(raw))
		}
	}
	dispatchGrant := jsonMap(dispatchBody, "degradedGrant")
	if !jsonBool(dispatchGrant, "found") || jsonStr(dispatchGrant, "state") != "active" ||
		!jsonBool(dispatchGrant, "validNow") {
		t.Fatalf("调度员应看到降级授权状态: %s", string(raw))
	}
	for _, key := range []string{"scopeJson", "approvedBy", "ticket"} {
		if _, ok := dispatchGrant[key]; ok {
			t.Fatalf("调度员不得看到 degradedGrant.%s: %s", key, string(raw))
		}
	}
	if jsonMap(dispatchBody, "reconciliation") == nil {
		t.Fatalf("调度员应看到在途对账计数: %s", string(raw))
	}
	if _, ok := dispatchBody["isolationEvidence"]; ok {
		t.Fatalf("调度员不得看到隔离证据整块: %s", string(raw))
	}
	if blocks := jsonStrings(dispatchBody, "redactedBlocks"); len(blocks) != 1 || blocks[0] != "isolationEvidence" {
		t.Fatalf("调度员应只登记 isolationEvidence 打码块，实际 %v: %s", blocks, string(raw))
	}
	fields := jsonStrings(dispatchBody, "redactedFields")
	for _, path := range d06RedactedFieldPaths {
		if !containsString(fields, path) {
			t.Fatalf("调度员打码字段缺少 %s，实际 %v: %s", path, fields, string(raw))
		}
	}
	if len(fields) != len(d06RedactedFieldPaths) {
		t.Fatalf("打码字段应恰好 %d 项，实际 %v: %s",
			len(d06RedactedFieldPaths), fields, string(raw))
	}
	if len(jsonList(dispatchBody, "blockErrors")) != 0 {
		t.Fatalf("无读失败时不应出现 blockErrors: %s", string(raw))
	}
}

// TestConsoleReadProductionStateBlockErrorNotRedacted 覆盖"读失败优先"：
// mode 子块读取失败只进 blockErrors/unavailableBlocks，不计入 redactedFields。
func TestConsoleReadProductionStateBlockErrorNotRedacted(t *testing.T) {
	h := newConsoleE2E(t, true)
	h.seedGrant(t, "bob", "system.read")
	if _, err := h.conn.Exec(context.Background(),
		`ALTER TABLE rcs_core.site_production_states RENAME TO site_production_states_d06_offline`); err != nil {
		t.Fatalf("注入 store 错误失败: %v", err)
	}
	t.Cleanup(func() {
		if _, err := h.conn.Exec(context.Background(),
			`ALTER TABLE rcs_core.site_production_states_d06_offline RENAME TO site_production_states`); err != nil {
			t.Errorf("恢复生产状态表失败: %v", err)
		}
	})

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/production-state", "console-nogrant", "", nil)
	body := readJSON(t, status, raw)
	blocks := jsonList(body, "blockErrors")
	if len(blocks) != 1 || jsonStr(blocks[0].(map[string]any), "block") != "mode" {
		t.Fatalf("生产模式读取失败必须只进 blockErrors[mode]: %s", string(raw))
	}
	if !containsString(jsonStrings(body, "unavailableBlocks"), "mode") {
		t.Fatalf("unavailableBlocks 应包含 mode: %s", string(raw))
	}
	if _, ok := body["mode"]; ok {
		t.Fatalf("读失败的子块不应下发零值结构: %s", string(raw))
	}
	fields := jsonStrings(body, "redactedFields")
	for _, path := range fields {
		if strings.HasPrefix(path, "mode.") {
			t.Fatalf("读失败的子块不得计入打码字段: %v: %s", fields, string(raw))
		}
	}
	// 其余读取成功的子块仍按角色打码。
	for _, path := range []string{"epoch.timelineId", "lease.holderNode"} {
		if !containsString(fields, path) {
			t.Fatalf("读取成功的子块仍应打码 %s，实际 %v: %s", path, fields, string(raw))
		}
	}
}

// TestConsoleReadProductionStateGateBlockError 覆盖门禁读失败的双表现（契约 22-1 §9.2）：
// gates[].error 保留逐项细节，blockErrors[block=gates] 供写入态派生判 UNKNOWN；
// 门禁仍完整下发、不列入 unavailableBlocks；读失败优先，不登记 gates[] 打码字段。
func TestConsoleReadProductionStateGateBlockError(t *testing.T) {
	h := newConsoleE2E(t, true)
	h.seedGrant(t, consoleE2EPrincipal, "system.read")
	// 门禁文件换成目录：ReadFile 返回 EISDIR，Checker 记为读取失败（Err 非空）。
	for _, name := range []string{"ingress", "dispatch"} {
		path := filepath.Join(h.gateDir, name+".approved")
		if err := os.Remove(path); err != nil {
			t.Fatalf("移除门禁文件 %s 失败: %v", name, err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("构造不可读门禁 %s 失败: %v", name, err)
		}
	}

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/production-state", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	gates := jsonList(body, "gates")
	if len(gates) != 2 {
		t.Fatalf("门禁读取失败仍应返回 ingress/dispatch 两条: %s", string(raw))
	}
	for _, item := range gates {
		gate := item.(map[string]any)
		if jsonStr(gate, "error") == "" {
			t.Fatalf("读取失败的门禁应带 error 细节: %s", string(raw))
		}
		if jsonBool(gate, "approved") {
			t.Fatalf("不可读门禁不得判为已批准: %s", string(raw))
		}
	}
	blocks := jsonList(body, "blockErrors")
	if len(blocks) != 1 {
		t.Fatalf("两条门禁同时失败只登记一个 gates 子块: %s", string(raw))
	}
	block := blocks[0].(map[string]any)
	if jsonStr(block, "block") != "gates" || jsonStr(block, "code") != "BLOCK_UNAVAILABLE" {
		t.Fatalf("门禁读失败应登记 blockErrors[gates/BLOCK_UNAVAILABLE]，实际 %v: %s", block, string(raw))
	}
	if msg := jsonStr(block, "message"); !strings.Contains(msg, "ingress") {
		t.Fatalf("块级错误应带门禁名便于定位，实际 %q: %s", msg, string(raw))
	}
	// 门禁仍完整下发，不得列入 unavailableBlocks，否则前端会隐藏两条门禁行。
	if containsString(jsonStrings(body, "unavailableBlocks"), "gates") {
		t.Fatalf("门禁读失败不得列入 unavailableBlocks: %s", string(raw))
	}
	// 读失败优先：门禁读失败时不得登记 gates[] 打码字段。
	fields := jsonStrings(body, "redactedFields")
	for _, path := range fields {
		if strings.HasPrefix(path, "gates[].") {
			t.Fatalf("门禁读失败时不得登记 gates 打码字段，实际 %v: %s", fields, string(raw))
		}
	}
}

// TestConsoleReadProductionStateHAEnabledFalseOmitsGates 覆盖门禁下发收口（契约 22-1 §9）：
// HA 守卫存在但未启用时 haEnabled=false 且 gates 为空，即使门禁目录里有已批准文件。
func TestConsoleReadProductionStateHAEnabledFalseOmitsGates(t *testing.T) {
	url := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, url)
	applyRealMigrations(t, conn)
	store, err := core.NewStore(context.Background(), consoleStoreURL(url))
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	gateDir := t.TempDir()
	writeConsoleGates(t, gateDir, 1, "boot-ha-off")
	guard := core.NewHAGuard(store, core.HAConfig{
		Enabled: false, SiteID: consoleSite, GateDir: gateDir,
		BootID: "boot-ha-off", NodeID: "node-ha-off", LeaseTTL: time.Minute,
		Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
	}, nil)
	svc := core.NewServiceWithHA(store, consoleSite, nil, guard)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.console_grants
		 (grant_id, site_id, principal_id, action, granted_by)
		 VALUES ('grant-ha-off', $1, $2, 'system.read', 'test')`,
		consoleSite, consoleE2EPrincipal); err != nil {
		t.Fatalf("授权失败: %v", err)
	}

	view, err := svc.GetProductionState(context.Background(), &rcsv1.GetProductionStateRequest{
		Context: consoleContext(1), Actor: consoleActor(consoleE2EPrincipal),
	})
	if err != nil {
		t.Fatalf("未启用 HA 时生产控制面应成功返回: %v", err)
	}
	if view.GetHaEnabled() {
		t.Fatal("未启用 HA 时 haEnabled 应为 false")
	}
	if got := view.GetGates(); len(got) != 0 {
		t.Fatalf("未启用 HA 时 gates 必须为空，实际 %d 条", len(got))
	}
	// 隔离证据是 HA 专属视图：未启用时不下发路径，也不报“未配置门禁目录”。
	if evidence := view.GetIsolationEvidence(); evidence.GetPath() != "" || evidence.GetError() != "" {
		t.Fatalf("未启用 HA 时隔离证据不应下发路径或错误: %+v", evidence)
	}
	// 空子视图不登记打码路径（契约 22-1 §9.1）：无门禁行、无租约、无降级授权。
	for _, path := range view.GetRedactedFields() {
		for _, prefix := range []string{"gates[].", "lease.", "degradedGrant."} {
			if strings.HasPrefix(path, prefix) {
				t.Fatalf("空子视图不得登记打码路径 %s，实际 %v", path, view.GetRedactedFields())
			}
		}
	}
}

// TestConsoleReadDeniedWritesAuditRow 覆盖 G-03：控制台只读路由越权 403 必须落
// 拒绝审计行，且读取成功不落审计（22-1 §9.1「读路径不写库…403 拒绝另由控制台
// 接入层写审计事件 result=denied:<reason>」）。
func TestConsoleReadDeniedWritesAuditRow(t *testing.T) {
	h := newConsoleE2E(t, false)
	path := "/api/v1/sites/" + consoleSite + "/console/production-state"

	// 403：主体 bob 未授予 system.read，服务端按 fail-closed 拒绝并登记审计。
	const denyRequestID = "REQ-G03-DENY-1"
	status, header, raw := h.request(http.MethodGet, path, "console-nogrant", denyRequestID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("缺 system.read 期望 403，实际 %d: %s", status, string(raw))
	}
	if got := header.Get("X-Request-Id"); got != denyRequestID {
		t.Fatalf("403 响应应回显请求流水 %s，实际 %q", denyRequestID, got)
	}
	var principalID, action, result, objectKey string
	var detail []byte
	if err := h.conn.QueryRow(context.Background(),
		`SELECT principal_id, action, result, object_key, detail
		   FROM rcs_core.audit_log
		  WHERE site_id=$1 AND request_id=$2
		  ORDER BY audit_id DESC LIMIT 1`,
		consoleSite, denyRequestID).Scan(&principalID, &action, &result, &objectKey, &detail); err != nil {
		t.Fatalf("403 未落拒绝审计行（requestId=%s）: %v", denyRequestID, err)
	}
	if principalID != "bob" {
		t.Fatalf("拒绝审计主体应为 bob，实际 %q（detail=%s）", principalID, string(detail))
	}
	if action != "system.read" {
		t.Fatalf("拒绝审计动作码应为 system.read，实际 %q", action)
	}
	if result != "denied:ACTION_ACCESS_DENIED" {
		t.Fatalf("拒绝审计结果应为 denied:ACTION_ACCESS_DENIED，实际 %q", result)
	}
	if strings.TrimSpace(objectKey) == "" {
		t.Fatalf("拒绝审计缺少 objectKey，detail=%s", string(detail))
	}

	// 成功读取：同一路径同一主体补授权后必须 200，且不写任何审计行。
	h.seedGrant(t, consoleE2EPrincipal, "system.read")
	const okRequestID = "REQ-G03-OK-1"
	if status, _, raw := h.request(http.MethodGet, path, "console-ok", okRequestID, nil); status != http.StatusOK {
		t.Fatalf("补授权后期望 200，实际 %d: %s", status, string(raw))
	}
	var count int
	if err := h.conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.audit_log WHERE site_id=$1 AND request_id=$2`,
		consoleSite, okRequestID).Scan(&count); err != nil {
		t.Fatalf("查询成功读取审计行失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("只读成功路径不应落审计，实际 %d 行（requestId=%s）", count, okRequestID)
	}
}

// TestConsoleWmsRawState 覆盖 WMS 状态原值透传与大小写不敏感解析：
// 未知值不再静默降级为 STATE_UNSPECIFIED 且能拿到原串；空值不下发 rawState。
func TestConsoleWmsRawState(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "task.read")
	ctx := context.Background()
	seed := func(taskID string, wmsState any) {
		t.Helper()
		if _, err := h.conn.Exec(ctx,
			`INSERT INTO rcs_core.tasks
			 (task_id, site_id, source_id, external_task_id, state, priority_class,
			  task_version, request_digest, program, wms_state, created_at, updated_at)
			 VALUES ($1,$2,'wms','EXT-'||$1,5,1,1,'digest','{}'::jsonb,$3,now(),now())`,
			taskID, consoleSite, wmsState); err != nil {
			t.Fatalf("写任务 %s 失败: %v", taskID, err)
		}
	}
	seed("task-wms-unknown", "WMS_UNKNOWN_X")
	seed("task-wms-upper", "LOAD")
	seed("task-wms-lower", "load")
	seed("task-wms-null", "")

	status, _, raw := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks?q=task-wms-", "console-ok", "", nil)
	body := readJSON(t, status, raw)
	items := jsonList(body, "items")
	if len(items) != 4 {
		t.Fatalf("期望 4 条 WMS 任务，实际 %d: %s", len(items), string(raw))
	}
	byID := map[string]map[string]any{}
	for _, it := range items {
		m := it.(map[string]any)
		byID[jsonStr(m, "taskId")] = m
	}
	wms := func(id string) map[string]any { return jsonMap(byID[id], "wmsStatus") }

	// 未知值：state 省略（STATE_UNSPECIFIED 零值），rawState 原样透传。
	unknown := wms("task-wms-unknown")
	if got := jsonStr(unknown, "rawState"); got != "WMS_UNKNOWN_X" {
		t.Fatalf("未知枚举 rawState 期望原值，实际 %q", got)
	}
	if got := jsonStr(unknown, "state"); got != "" && got != "STATE_UNSPECIFIED" {
		t.Fatalf("未知枚举 state 期望未指定，实际 %q", got)
	}
	// 大写与小写都应识别为 LOAD，rawState 保留各自原串。
	if got := jsonStr(wms("task-wms-upper"), "state"); got != "LOAD" {
		t.Fatalf("大写 LOAD 应识别为 LOAD，实际 %q", got)
	}
	if got := jsonStr(wms("task-wms-lower"), "state"); got != "LOAD" {
		t.Fatalf("小写 load 应识别为 LOAD，实际 %q", got)
	}
	if got := jsonStr(wms("task-wms-lower"), "rawState"); got != "load" {
		t.Fatalf("rawState 应保留库中原串，实际 %q", got)
	}
	// 空值：不下发 rawState（字段省略）。
	if v, ok := wms("task-wms-null")["rawState"]; ok {
		t.Fatalf("空 WMS 状态不得下发 rawState，实际 %v", v)
	}

	// 详情路径同样透传原值。
	status, _, raw = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/console/tasks/task-wms-unknown", "console-ok", "", nil)
	body = readJSON(t, status, raw)
	if got := jsonStr(jsonMap(jsonMap(body, "summary"), "wmsStatus"), "rawState"); got != "WMS_UNKNOWN_X" {
		t.Fatalf("详情 rawState 期望原值，实际 %q: %s", got, string(raw))
	}
}
