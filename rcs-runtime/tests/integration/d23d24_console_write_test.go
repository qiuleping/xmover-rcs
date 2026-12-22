package integration

// D23/D24 后一半：控制台处置写路由与确认令牌透出的真库用例。
//
// 覆盖（25 号 §8-8、P-46–P-49、A25）：
//   - 写路由三态：403（无动作码授权 / 站点越权）、409（状态冲突 / 双人确认失败）、200；
//   - 双人确认三类：载货取消、已载货腿改派、强制接管；缺令牌、错目标、过期、同人提交、
//     令牌复用各自返回稳定错误码且零写；
//   - 载货取消被拒（缺令牌）与带令牌进入 CANCELING（分段中止）；
//   - 已载货腿改派：站点开关关闭直接拒绝，开启后需第二操作者令牌；
//   - 恢复六项校验：逐项构造失败，1/2/4/5 稳定拒绝码并保持 PAUSED，3/6 转 REDISPATCH；
//   - 接管工单第一、二段（创建 → 现场确认）与只读解释字段从 HTTP 详情接口可见。

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// cwHarness 是控制台写路由用例的夹具：真库存储 + ConsoleOps 客户端 + HTTP 处理器。
type cwHarness struct {
	*consoleHarness
	handler http.Handler
}

// cwTokens 是写路由用例登记的控制台令牌（可读主体名用于授权与审计断言）。
func cwTokens() map[string]api.ConsoleCredential {
	return map[string]api.ConsoleCredential{
		"alice-token": {SiteID: consoleSite, PrincipalID: "alice"},
		"bob-token":   {SiteID: consoleSite, PrincipalID: "bob"},
		"carol-token": {SiteID: consoleSite, PrincipalID: "carol"},
		"other-site":  {SiteID: "site-other", PrincipalID: "alice"},
	}
}

// newCWHarness 建库、开在途控制开关并挂载控制台写路由。
func newCWHarness(t *testing.T, allowCargoReassign bool) *cwHarness {
	t.Helper()
	h := newConsoleHarness(t)
	h.store.SetControlMode(core.ControlModeEnforce)
	h.store.SetAllowReassignWithCargo(allowCargoReassign)
	handler := api.NewAdminHandlerWithConsole(api.Config{
		SiteID: consoleSite, ConsoleTokens: cwTokens(),
	}, nil, h.ops, nil, nil, h.console,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &cwHarness{consoleHarness: h, handler: handler}
}

// sql 执行种子 SQL，失败即终止用例。
func (h *cwHarness) sql(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("种子 SQL 失败: %v\nSQL: %s", err, query)
	}
}

// scalar 读取单值（断言用）。
func (h *cwHarness) scalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var v string
	if err := h.conn.QueryRow(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("查询失败: %v\nSQL: %s", err, query)
	}
	return v
}

// count 读取计数。
func (h *cwHarness) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var v int
	if err := h.conn.QueryRow(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("计数查询失败: %v\nSQL: %s", err, query)
	}
	return v
}

// request 以指定令牌发起 HTTP 请求并返回响应记录器。
func (h *cwHarness) request(t *testing.T, method, token, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "/api/v1/sites/"+consoleSite+path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// seedVehicle 绑定车辆到任务（控制版本用于恢复第 2 项）。
func (h *cwHarness) seedVehicle(t *testing.T, vehicleID, taskID string, controlVersion int64) {
	t.Helper()
	h.sql(t, `INSERT INTO rcs_core.vehicles
	 (vehicle_id, site_id, current_domain_id, device_control_version, assigned_task_id)
	 VALUES ($1,$2,'D1',$3,$4)
	 ON CONFLICT (vehicle_id) DO UPDATE SET assigned_task_id=EXCLUDED.assigned_task_id,
	   device_control_version=EXCLUDED.device_control_version`,
		vehicleID, consoleSite, controlVersion, taskID)
}

// seedReservation 写预约与授权父行（holdState=CARGO_HELD 时挂 cargoTransfer）。
func (h *cwHarness) seedReservation(t *testing.T, reservationID, taskID, vehicleID,
	resourceID, state string, authVersion int64, holdState string) {
	t.Helper()
	var hold any
	if holdState != "" {
		hold = holdState
	}
	h.sql(t, `INSERT INTO rcs_core.resource_authorizations
	 (site_id, physical_resource_id, authorization_version, state, reserved_by)
	 VALUES ($1,$2,$3,$4,$5)
	 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
	 SET authorization_version=EXCLUDED.authorization_version, state=EXCLUDED.state,
	     reserved_by=EXCLUDED.reserved_by, updated_at=now()`,
		consoleSite, resourceID, authVersion, state, taskID)
	h.sql(t, `INSERT INTO rcs_core.resource_reservations
	 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
	  task_id, vehicle_id, window_start, window_end, wait_point_id, state,
	  authorization_version, hold_state, cargo_transfer_id)
	 VALUES ($1,$2,'D1',$3,'cg:'||$3,$4,$5,now()-interval '1 minute',
	         now()+interval '10 minutes','WP-1',$6,$7,COALESCE($8,''),
	         CASE WHEN $8='CARGO_HELD' THEN 'CT-'||$1 ELSE NULL END)`,
		reservationID, consoleSite, resourceID, taskID, vehicleID, state, authVersion, hold)
}

// seedIntent 写命令意图与发送尝试（disposition 为空则不写尝试）。
func (h *cwHarness) seedIntent(t *testing.T, intentID, taskID, vehicleID, commandID,
	resultState, actionType, disposition string, iteration int) {
	t.Helper()
	var cmd any
	if commandID != "" {
		cmd = commandID
	}
	h.sql(t, `INSERT INTO rcs_core.command_intents
	 (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
	  parameters, committed_at, command_id, device_id, result_state, state)
	 VALUES ($1,$2,$3,'step-1',$4,$5,'RES-1','{}'::jsonb,now(),$6,$7,$8,COALESCE($8,'committed'))`,
		intentID, consoleSite, taskID, iteration, actionType, cmd, vehicleID, nullableArg(resultState))
	if disposition != "" {
		h.sql(t, `INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, protocol_ref, disposition, sent_at)
		 VALUES ($1,$2,$3,1,$4,1,$5,'{}'::jsonb,$6,now())`,
			"at-"+intentID, consoleSite, vehicleID, commandID, taskID, disposition)
	}
}

// seedOrderAuth 写授权段（取消停靠点来源）。
func (h *cwHarness) seedOrderAuth(t *testing.T, orderKey, taskID, resourceID, exitNode string) {
	t.Helper()
	segments := `[{"resourceIds":["` + resourceID + `"],"exitNodeId":"` + exitNode + `"}]`
	h.sql(t, `INSERT INTO rcs_core.order_authorization
	 (site_id, order_key, task_id, authorized_segments, segment_seq)
	 VALUES ($1,$2,$3,$4::jsonb,1)`, consoleSite, orderKey, taskID, segments)
}

// seedPosition 写车辆可信位姿快照（停稳证据来源）。
func (h *cwHarness) seedPosition(t *testing.T, vehicleID, node string) {
	t.Helper()
	snapshot := `{"observedAt":"` + time.Now().UTC().Format(time.RFC3339Nano) +
		`","lastNodeId":"` + node + `"}`
	h.sql(t, `INSERT INTO rcs_core.device_states
	 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
	 VALUES ($1,$2,1,1,$3::jsonb,now())
	 ON CONFLICT (device_id) DO UPDATE SET snapshot=EXCLUDED.snapshot, updated_at=now()`,
		vehicleID, consoleSite, snapshot)
}

// seedCargoRunningTask 写“执行中 + 已载货 + 可停靠”的任务（载货取消用例基座）。
func (h *cwHarness) seedCargoRunningTask(t *testing.T, taskID, vehicleID string) {
	t.Helper()
	h.seedTask(t, taskID, int32(rcsv1.TaskState_TASK_RUNNING))
	h.sql(t, `UPDATE rcs_core.tasks SET program='{"carrierNos":["C-77"]}'::jsonb
	 WHERE task_id=$1`, taskID)
	h.seedVehicle(t, vehicleID, taskID, 2)
	h.seedReservation(t, taskID+"-hold", taskID, vehicleID, "RES-"+taskID, "OCCUPIED", 2, "CARGO_HELD")
	h.seedIntent(t, taskID+"-i", taskID, vehicleID, "CMD-"+taskID, "succeeded", "robot.load", "succeeded", 1)
	h.seedOrderAuth(t, "RO-"+taskID+"-s1", taskID, "RES-"+taskID, "WP-7")
	h.seedPosition(t, vehicleID, "WP-7")
}

// grant 授予控制台动作码（站点级，主体用令牌配置的可读名）。
func (h *cwHarness) grant(t *testing.T, principal string, actions ...string) {
	t.Helper()
	h.seedGrant(t, principal, actions...)
}

// taskActionBody 拼装任务动作请求体。
func taskActionBody(operationID string) string {
	return `{"operationId":"` + operationID + `","reason":"集成用例现场处置"}`
}

// errorReason 从错误信封里取稳定原因码：优先取 detail.reason，其次取 msg 的首段
// （核心用 "CODE: 说明" 的稳定格式返回业务拒绝）。
func errorReason(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope struct {
		Reason string `json:"reason"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		return ""
	}
	if envelope.Reason != "" {
		return envelope.Reason
	}
	if i := strings.Index(envelope.Msg, ":"); i > 0 {
		return strings.TrimSpace(envelope.Msg[:i])
	}
	return ""
}

// TestD24ConsoleWriteRouteStates 写路由三态：403（无授权/站点越权）、409（终态冲突）、200。
func TestD24ConsoleWriteRouteStates(t *testing.T) {
	h := newCWHarness(t, false)
	// carol 无任何动作码授权；alice 有取消与读授权。
	h.grant(t, "alice", "task.cancel", "task.read")
	h.seedTask(t, "T-403", int32(rcsv1.TaskState_TASK_READY))
	h.seedTask(t, "T-409", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedTask(t, "T-200", int32(rcsv1.TaskState_TASK_READY))
	// 409 基座：货物交接中（C4）不允许普通取消。
	h.seedVehicle(t, "V-409", "T-409", 1)
	h.sql(t, `INSERT INTO rcs_core.cross_domain_handoffs
	 (handoff_id, site_id, source_domain_id, target_domain_id, task_id, vehicle_id,
	  connection_resource_id, state)
	 VALUES ('ho-409',$1,'D1','D2','T-409','V-409','RES-CONN','TRANSFERRING')`, consoleSite)

	// 403：令牌站点与路径站点不符（接入层拒绝，最优先于动作码授权）。
	rec := h.request(t, http.MethodPost, "other-site",
		"/console/tasks/T-200/cancel", taskActionBody("op-site"))
	if rec.Code != http.StatusForbidden || errorReason(t, rec) != "SITE_ACCESS_DENIED" {
		t.Fatalf("站点越权应 403/SITE_ACCESS_DENIED，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 403：已登记令牌但无 task.cancel 授权（核心 fail-closed）。
	rec = h.request(t, http.MethodPost, "carol-token",
		"/console/tasks/T-403/cancel", taskActionBody("op-denied"))
	if rec.Code != http.StatusForbidden || errorReason(t, rec) != "ACTION_ACCESS_DENIED" {
		t.Fatalf("无动作码授权应 403/ACTION_ACCESS_DENIED，实际 %d %s", rec.Code, rec.Body.String())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='T-403'`); got != "3" {
		t.Fatalf("403 后任务状态不得变化，实际 %s", got)
	}
	// 409：货物交接中不允许普通取消。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/T-409/cancel", taskActionBody("op-conflict"))
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "CANCEL_IN_TRANSFER" {
		t.Fatalf("交接中取消应 409/CANCEL_IN_TRANSFER，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 200：等待态取消同步落 CANCELED。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/T-200/cancel", taskActionBody("op-ok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("等待态取消应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var reply rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if reply.GetAction() != "task.cancel" || reply.GetOperation().GetState().String() != "SUCCEEDED" {
		t.Fatalf("200 响应应返回动作与操作状态: %+v", &reply)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='T-200'`); got != "11" {
		t.Fatalf("取消后应为 CANCELED(11)，实际 %s", got)
	}
	// 幂等：同 operationId 重放 200 且不推进版本。
	v1 := h.scalar(t, `SELECT task_version::text FROM rcs_core.tasks WHERE task_id='T-200'`)
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/T-200/cancel", taskActionBody("op-ok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("同 operationId 重放应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	if v2 := h.scalar(t, `SELECT task_version::text FROM rcs_core.tasks WHERE task_id='T-200'`); v1 != v2 {
		t.Fatalf("重放不得推进任务版本（%s → %s）", v1, v2)
	}
	// 禁止字段：客户端不得声明“不载货”等现场事实。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/T-403/cancel",
		`{"operationId":"op-forbidden","cargoOnBoard":false}`)
	if rec.Code != http.StatusBadRequest ||
		errorReason(t, rec) != "PAYLOAD_OVERRIDE_FORBIDDEN" {
		t.Fatalf("禁止字段应 400/PAYLOAD_OVERRIDE_FORBIDDEN，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// issueToken 由第二操作者经 HTTP 签发确认令牌。
func (h *cwHarness) issueToken(t *testing.T, token, action, targetKind, targetID string) string {
	t.Helper()
	body := `{"operationId":"tok-` + targetID + `-` + action + `","action":"` + action +
		`","targetKind":"` + targetKind + `","targetId":"` + targetID + `"}`
	rec := h.request(t, http.MethodPost, token, "/console/task-action-tokens", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("签发令牌应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var view rcsv1.TaskActionTokenView
	if err := protojson.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("令牌响应解析失败: %v", err)
	}
	if view.GetConfirmationToken() == "" || view.GetExpiresAt() == nil ||
		view.GetIssuerPrincipalId() == "" {
		t.Fatalf("令牌响应应含令牌原文、失效时刻与签发人: %+v", &view)
	}
	return view.GetConfirmationToken()
}

// TestD24DualConfirmTokens 载货取消的双人确认：缺令牌、错目标、过期、同人、复用。
func TestD24DualConfirmTokens(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "alice", "task.cancel", "task.read", "task.pause")
	h.grant(t, "bob", "task.cancel")
	h.seedCargoRunningTask(t, "G-1", "V-1")
	h.seedTask(t, "G-2", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedVehicle(t, "V-2", "G-2", 2)

	// 缺令牌：载货取消必须由第二操作者确认，零写。
	rec := h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/G-1/cancel", taskActionBody("op-g1"))
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_REQUIRED" {
		t.Fatalf("载货取消缺令牌应 409/DUAL_CONFIRMATION_REQUIRED，实际 %d %s", rec.Code, rec.Body.String())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='G-1'`); got != "5" {
		t.Fatalf("缺令牌拒绝后任务应保持 RUNNING，实际 %s", got)
	}
	// 拒绝逐条落审计（A25-2）：可按主体/动作/对象检索到稳定原因码。
	if n := h.count(t, `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id=$1 AND principal_id='alice' AND action='task.cancel'
	   AND object_key='G-1' AND result LIKE 'denied:DUAL_CONFIRMATION%'`, consoleSite); n == 0 {
		t.Fatal("双人确认拒绝应写审计（denied:DUAL_CONFIRMATION_*）")
	}
	// 错目标：令牌绑定的是另一任务。
	wrong := h.issueToken(t, "bob-token", "task.cancel", "TASK", "G-2")
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/G-1/cancel",
		`{"operationId":"op-g1-wrong","confirmationToken":"`+wrong+`"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("错目标应 409/DUAL_CONFIRMATION_INVALID，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 过期：直接写入一条已过期令牌（签发接口只发有效令牌）。
	expired := "cfm-expired-token"
	h.sql(t, `INSERT INTO rcs_core.console_confirmation_tokens
	 (token_id, site_id, principal_id, jti, expires_at, action, target_kind, target_id)
	 VALUES (encode(sha256($1::bytea),'hex'),$2,'bob','jti-exp',now()-interval '1 minute',
	         'task.cancel','TASK','G-1')`, expired, consoleSite)
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/G-1/cancel",
		`{"operationId":"op-g1-expired","confirmationToken":"`+expired+`"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("过期令牌应 409/DUAL_CONFIRMATION_INVALID，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 同人提交：自己签发自己提交不算双人。
	self := h.issueToken(t, "alice-token", "task.cancel", "TASK", "G-1")
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/G-1/cancel",
		`{"operationId":"op-g1-self","confirmationToken":"`+self+`"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("同人提交应 409/DUAL_CONFIRMATION_INVALID，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 正常双人：bob 签发、alice 提交 → 进入 CANCELING（载货分段中止）。
	token := h.issueToken(t, "bob-token", "task.cancel", "TASK", "G-1")
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/G-1/cancel",
		`{"operationId":"op-g1-ok","reason":"货物需现场落货","confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("带第二人令牌应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='G-1'`); got != "7" {
		t.Fatalf("载货取消应停在 CANCELING(7)，实际 %s", got)
	}
	// 令牌一次性：换 operationId 复用同一令牌必须失败。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/G-1/cancel",
		`{"operationId":"op-g1-reuse","confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("令牌复用应 409/DUAL_CONFIRMATION_INVALID，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 单人动作为令牌签发请求：稳定拒绝，避免前端以为“带令牌可越过校验”。
	rec = h.request(t, http.MethodPost, "alice-token", "/console/task-action-tokens",
		`{"operationId":"tok-pause","action":"task.pause","targetKind":"TASK","targetId":"G-2"}`)
	if rec.Code != http.StatusBadRequest ||
		errorReason(t, rec) != "DUAL_CONFIRMATION_NOT_REQUIRED" {
		t.Fatalf("暂停签发令牌应 400/DUAL_CONFIRMATION_NOT_REQUIRED，实际 %d %s",
			rec.Code, rec.Body.String())
	}
}

// TestD24ReassignCargoNeedsDualConfirm 已载货腿改派：站点开关 + 第二操作者令牌。
func TestD24ReassignCargoNeedsDualConfirm(t *testing.T) {
	// 站点开关关闭：直接拒绝，不进入双人确认流程。
	off := newCWHarness(t, false)
	off.grant(t, "alice", "task.reassign")
	off.seedTask(t, "R-off", int32(rcsv1.TaskState_TASK_RUNNING))
	off.sql(t, `UPDATE rcs_core.tasks SET cargo_id='C-9', program='{"carrierNos":["C-9"]}'::jsonb
	 WHERE task_id='R-off'`)
	off.seedVehicle(t, "V-off", "R-off", 2)
	off.seedIntent(t, "R-off-i", "R-off", "V-off", "CMD-off", "succeeded", "robot.unload", "succeeded", 1)
	rec := off.request(t, http.MethodPost, "alice-token",
		"/console/tasks/R-off/reassign", taskActionBody("op-r-off"))
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "REASSIGN_WITH_CARGO_FORBIDDEN" {
		t.Fatalf("开关关闭应 409/REASSIGN_WITH_CARGO_FORBIDDEN，实际 %d %s",
			rec.Code, rec.Body.String())
	}

	h := newCWHarness(t, true)
	h.grant(t, "alice", "task.reassign", "task.read")
	h.grant(t, "bob", "task.reassign")
	h.seedTask(t, "R-1", int32(rcsv1.TaskState_TASK_RUNNING))
	h.sql(t, `UPDATE rcs_core.tasks SET cargo_id='C-1', cargo_position_node='P-02',
	 program='{"carrierNos":["C-1"]}'::jsonb WHERE task_id='R-1'`)
	h.seedVehicle(t, "V-r1", "R-1", 2)
	h.seedIntent(t, "R-1-i", "R-1", "V-r1", "CMD-r1", "succeeded", "robot.unload", "succeeded", 1)
	// 缺令牌：落货后改派仍需双人确认。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/R-1/reassign", taskActionBody("op-r1"))
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_REQUIRED" {
		t.Fatalf("已载货腿改派缺令牌应 409/DUAL_CONFIRMATION_REQUIRED，实际 %d %s",
			rec.Code, rec.Body.String())
	}
	// 第二操作者令牌：改派成功，任务回 READY 且车辆绑定清除。
	token := h.issueToken(t, "bob-token", "task.reassign", "TASK", "R-1")
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/R-1/reassign",
		`{"operationId":"op-r1-ok","confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("带令牌改派应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='R-1'`); got != "3" {
		t.Fatalf("改派后应回 READY(3)，实际 %s", got)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.vehicles
	 WHERE vehicle_id='V-r1' AND assigned_task_id IS NOT NULL`); n != 0 {
		t.Fatal("改派后车辆唯一分配应清除")
	}
}

// resumeCase 是恢复六项校验的单条用例。
type resumeCase struct {
	name        string
	mutate      func(h *cwHarness)
	body        string
	wantStatus  int
	wantReason  string
	wantState   string
	wantDispose string
}

// TestD24ResumeSixChecksHTTP 恢复六项校验：每项一条 HTTP 用例（1/2/4/5 拒绝，
// 3/6 转 REDISPATCH 回 READY）。
func TestD24ResumeSixChecksHTTP(t *testing.T) {
	cases := []resumeCase{
		{
			name: "1-任务版本", body: `{"operationId":"op-r1","expectedTaskVersion":99}`,
			wantStatus: http.StatusConflict, wantReason: "TASK_VERSION_CONFLICT", wantState: "6",
		},
		{
			name: "2-车辆控制版本", mutate: func(h *cwHarness) {
				h.sql(t, `UPDATE rcs_core.vehicles SET device_control_version=9 WHERE vehicle_id='V-x'`)
			},
			wantStatus: http.StatusConflict, wantReason: "VEHICLE_REBOUND", wantState: "6",
		},
		{
			name: "3-授权版本失效转派", mutate: func(h *cwHarness) {
				h.sql(t, `UPDATE rcs_core.resource_reservations
				 SET authorization_version=99 WHERE reservation_id='X-res'`)
			},
			wantStatus: http.StatusOK, wantState: "3", wantDispose: "REDISPATCH",
		},
		{
			name: "4-站点未就绪", mutate: func(h *cwHarness) {
				h.sql(t, `INSERT INTO rcs_core.site_production_states
				 (site_id, mode, protection_level, reason) VALUES ($1,'WRITE_PAUSED','PAUSED','test')`,
					consoleSite)
			},
			wantStatus: http.StatusConflict, wantReason: "SITE_NOT_READY", wantState: "6",
		},
		{
			name: "5-绑定版本变化", mutate: func(h *cwHarness) {
				h.sql(t, `UPDATE rcs_core.active_activation SET activation_id='act-2'
				 WHERE site_id=$1`, consoleSite)
			},
			wantStatus: http.StatusConflict, wantReason: "BINDING_VERSION_CHANGED", wantState: "6",
		},
		{
			name: "6-资源被他人保护转派", mutate: func(h *cwHarness) {
				h.sql(t, `UPDATE rcs_core.resource_authorizations
				 SET state='OCCUPIED', reserved_by='other-task'
				 WHERE site_id=$1 AND physical_resource_id='RES-X'`, consoleSite)
			},
			wantStatus: http.StatusOK, wantState: "3", wantDispose: "REDISPATCH",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newCWHarness(t, false)
			h.grant(t, "alice", "task.resume")
			h.seedTask(t, "P-x", int32(rcsv1.TaskState_TASK_PAUSED))
			h.seedVehicle(t, "V-x", "P-x", 7)
			h.seedReservation(t, "X-res", "P-x", "V-x", "RES-X", "RESERVED", 5, "")
			h.sql(t, `INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
			 VALUES ($1,'act-1','rel-1')
			 ON CONFLICT (site_id) DO UPDATE SET activation_id='act-1'`, consoleSite)
			h.sql(t, `UPDATE rcs_core.tasks
			 SET pause_control_version=7, pause_auth_version=5, pause_activation_id='act-1'
			 WHERE task_id='P-x'`)
			if c.mutate != nil {
				c.mutate(h)
			}
			body := c.body
			if body == "" {
				body = taskActionBody("op-resume")
			}
			rec := h.request(t, http.MethodPost, "alice-token",
				"/console/tasks/P-x/resume", body)
			if rec.Code != c.wantStatus {
				t.Fatalf("期望 HTTP %d，实际 %d %s", c.wantStatus, rec.Code, rec.Body.String())
			}
			if c.wantReason != "" && errorReason(t, rec) != c.wantReason {
				t.Fatalf("期望拒绝码 %s，实际 %s（%s）", c.wantReason,
					errorReason(t, rec), rec.Body.String())
			}
			if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='P-x'`); got != c.wantState {
				t.Fatalf("期望任务状态 %s，实际 %s", c.wantState, got)
			}
			if c.wantDispose != "" {
				if got := h.scalar(t, `SELECT resume_disposition FROM rcs_core.tasks
				 WHERE task_id='P-x'`); got != c.wantDispose {
					t.Fatalf("期望恢复落点 %s，实际 %s", c.wantDispose, got)
				}
			}
		})
	}
}

// TestD24TakeoverWorkOrder 接管三段式第一、二段：创建、现场确认、强制形态双人确认。
func TestD24TakeoverWorkOrder(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "alice", "takeover.create", "takeover.confirm")
	h.grant(t, "bob", "takeover.create")
	h.seedTask(t, "K-1", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedTask(t, "K-2", int32(rcsv1.TaskState_TASK_RUNNING))

	// 常规协助接管：单人实名即可。
	rec := h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-k1","taskId":"K-1","reason":"现场需人工核对货物"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("常规接管创建应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var created rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	takeoverID := created.GetTakeover().GetTakeoverId()
	if takeoverID == "" || created.GetTakeover().GetState() != "PENDING" ||
		created.GetTakeover().GetKind() != "ASSIST" || created.GetTakeover().GetForced() {
		t.Fatalf("常规接管应为 PENDING/ASSIST/非强制: %+v", created.GetTakeover())
	}
	// 工单只登记不动作：任务状态不变、不写 Outbox、不写预约。
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='K-1'`); got != "5" {
		t.Fatalf("接管创建不得改任务状态，实际 %s", got)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1`, consoleSite); n != 0 {
		t.Fatalf("接管创建不得产生 WMS 回传，实际 %d 条", n)
	}
	// 幂等：同 operationId 重放返回同一工单。
	rec = h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-k1","taskId":"K-1","reason":"现场需人工核对货物"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("同 operationId 重放应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var replayed rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &replayed); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if replayed.GetTakeover().GetTakeoverId() != takeoverID {
		t.Fatalf("重放应返回同一工单（%s != %s）", replayed.GetTakeover().GetTakeoverId(), takeoverID)
	}
	// 现场确认（第二段）：实名 + 审计。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/takeovers/"+takeoverID+"/confirm",
		`{"operationId":"op-k1-confirm","confirmNote":"现场已核对货物在位"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("现场确认应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var confirmed rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &confirmed); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if confirmed.GetTakeover().GetState() != "ACKNOWLEDGED" ||
		confirmed.GetTakeover().GetConfirmedBy() != "alice" {
		t.Fatalf("确认后应为 ACKNOWLEDGED 且记录确认人: %+v", confirmed.GetTakeover())
	}
	// 重复确认（新 operationId）→ 409 状态冲突。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/takeovers/"+takeoverID+"/confirm", `{"operationId":"op-k1-confirm-2"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "TAKEOVER_STATE_CONFLICT" {
		t.Fatalf("重复确认应 409/TAKEOVER_STATE_CONFLICT，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 强制接管：必须由第二操作者确认。
	rec = h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-k2","taskId":"K-2","forced":true,"reason":"需越过自动流程"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_REQUIRED" {
		t.Fatalf("强制接管缺令牌应 409/DUAL_CONFIRMATION_REQUIRED，实际 %d %s",
			rec.Code, rec.Body.String())
	}
	token := h.issueToken(t, "bob-token", "takeover.create", "TASK", "K-2")
	rec = h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-k2-ok","taskId":"K-2","forced":true,"reason":"需越过自动流程",
		  "confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("强制接管带令牌应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var forced rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &forced); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if !forced.GetTakeover().GetForced() || forced.GetTakeover().GetKind() != "FORCED" {
		t.Fatalf("强制接管应为 FORCED 且 forced=true: %+v", forced.GetTakeover())
	}
	// 同一任务已有未收尾工单：换 operationId 再开单 → 409。
	rec = h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-k1-again","taskId":"K-2","reason":"重复开单"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("同一任务重复开单应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// TestD24ReadFieldsOverHTTP 只读字段补全：详情原因码/下一步/待决控制与等待图类型化维度。
func TestD24ReadFieldsOverHTTP(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "alice", "task.cancel", "task.read", "fleet.read")
	h.seedTask(t, "D-1", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedVehicle(t, "V-d1", "D-1", 2)
	h.seedIntent(t, "D-1-i", "D-1", "V-d1", "CMD-d1", "attempted", "robot.move", "attempted", 1)
	h.seedOrderAuth(t, "RO-D-1-s1", "D-1", "RES-D", "WP-3")
	rec := h.request(t, http.MethodPost, "alice-token",
		"/console/tasks/D-1/cancel", taskActionBody("op-d1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("执行中取消应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 详情接口直接返回原因码、下一步与待决控制字段。
	rec = h.request(t, http.MethodGet, "alice-token", "/console/tasks/D-1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("任务详情应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Summary struct {
			ReasonCode     string `json:"reasonCode"`
			NextAction     string `json:"nextAction"`
			PendingControl string `json:"pendingControl"`
			State          string `json:"state"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("详情响应解析失败: %v", err)
	}
	if detail.Summary.State != "TASK_CANCELING" ||
		detail.Summary.ReasonCode != "CANCEL_AWAITING_STOP_EVIDENCE" ||
		detail.Summary.NextAction == "" {
		t.Fatalf("详情应解释取消处理中并给出下一步: %+v", detail.Summary)
	}
	// 等待图类型化维度：CARGO_TRANSFER 持有者对外可见。
	h.sql(t, `INSERT INTO rcs_core.wait_edges
	 (edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_kind, blocker_ref_id,
	  waiter_kind, waiter_ref_id)
	 VALUES ('we-d1',$1,'D1','D-1','RES-W','CARGO_TRANSFER','CT-9','TASK','D-1')`, consoleSite)
	rec = h.request(t, http.MethodGet, "alice-token", "/console/waiting-graph", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("等待图应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var graph struct {
		Edges []struct {
			WaiterKind   string `json:"waiterKind"`
			BlockerKind  string `json:"blockerKind"`
			BlockerRefId string `json:"blockerRefId"`
		} `json:"edges"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &graph); err != nil {
		t.Fatalf("等待图响应解析失败: %v", err)
	}
	if len(graph.Edges) != 1 || graph.Edges[0].WaiterKind != "TASK" ||
		graph.Edges[0].BlockerKind != "CARGO_TRANSFER" || graph.Edges[0].BlockerRefId != "CT-9" {
		t.Fatalf("等待边类型化维度不符: %+v", graph.Edges)
	}
}
