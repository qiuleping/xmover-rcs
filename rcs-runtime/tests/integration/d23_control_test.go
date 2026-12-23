package integration

// D23/D24 前一半集成回归（真 PostgreSQL）：迁移 0033 结构、取消 C0–C5 与分段中止、
// 载货取消三条件、段边界暂停与恢复六项校验、腿级改派、腿映射与派生投影、确认令牌
// 维度泛化。开关关闭时既有行为零差异（P-46–P-49）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// d23Harness 是 D23/D24 用例的存储与数据库句柄。
type d23Harness struct {
	st   *core.Store
	conn *pgx.Conn
	site string
}

// newD23Harness 建临时库、跑全量迁移并返回指定开关模式的存储。
func newD23Harness(t *testing.T, siteID string, mode core.ControlMode,
	allowCargoReassign bool) *d23Harness {
	t.Helper()
	url := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, url)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	st, err := core.NewStore(ctx, url)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(st.Close)
	st.SetControlMode(mode)
	st.SetAllowReassignWithCargo(allowCargoReassign)
	return &d23Harness{st: st, conn: conn, site: siteID}
}

// exec 执行种子 SQL，失败即终止用例。
func (h *d23Harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("种子 SQL 失败: %v\nSQL: %s", err, sql)
	}
}

// scalar 读取单值（断言用）。
func (h *d23Harness) scalar(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var v string
	if err := h.conn.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("查询失败: %v\nSQL: %s", err, sql)
	}
	return v
}

// count 读取计数。
func (h *d23Harness) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var v int
	if err := h.conn.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("计数查询失败: %v\nSQL: %s", err, sql)
	}
	return v
}

// seedGrants 授予任务在途控制六细码（开关打开后控制入口按动作码判定授权）。
func (h *d23Harness) seedGrants(t *testing.T, principal string, actions ...string) {
	t.Helper()
	if len(actions) == 0 {
		actions = core.TaskActionCodes()
	}
	for _, action := range actions {
		h.exec(t, `INSERT INTO rcs_core.console_grants
		 (grant_id, site_id, principal_id, action, granted_by)
		 VALUES ($1,$2,$3,$4,'test')
		 ON CONFLICT DO NOTHING`,
			"g-"+principal+"-"+action, h.site, principal, action)
	}
}

// seedTask 插入任务行（state 为 rcsv1.TaskState 数值）。
func (h *d23Harness) seedTask(t *testing.T, taskID, externalID string, state int32,
	program string) {
	t.Helper()
	if program == "" {
		program = `{"actions":[{"type":2,"externalStationCode":"P-01","layer":1}]}`
	}
	h.exec(t, `INSERT INTO rcs_core.tasks
	 (task_id, site_id, source_id, external_task_id, state, priority_class,
	  request_digest, program, wms_state, wms_station, wms_layer, wms_op_time)
	 VALUES ($1,$2,'wms',$3,$4,2,'digest',$5::jsonb,'dispatch','P-01',1,now())`,
		taskID, h.site, externalID, state, program)
}

// seedVehicle 绑定车辆到任务并设置控制版本。
func (h *d23Harness) seedVehicle(t *testing.T, vehicleID, taskID string, controlVersion int64) {
	t.Helper()
	h.exec(t, `INSERT INTO rcs_core.vehicles
	 (vehicle_id, site_id, current_domain_id, device_control_version, assigned_task_id)
	 VALUES ($1,$2,'D1',$3,$4)
	 ON CONFLICT (vehicle_id) DO UPDATE SET assigned_task_id=EXCLUDED.assigned_task_id,
	   device_control_version=EXCLUDED.device_control_version`,
		vehicleID, h.site, controlVersion, taskID)
}

// seedReservation 写预约与授权父行（state: RESERVED/ENTER_GRANTED/OCCUPIED/UNKNOWN）。
func (h *d23Harness) seedReservation(t *testing.T, reservationID, taskID, vehicleID,
	resourceID, state string, authVersion int64, holdState string) {
	t.Helper()
	var hold any
	if holdState != "" {
		hold = holdState
	}
	h.exec(t, `INSERT INTO rcs_core.resource_authorizations
	 (site_id, physical_resource_id, authorization_version, state, reserved_by)
	 VALUES ($1,$2,$3,$4,$5)
	 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
	 SET authorization_version=EXCLUDED.authorization_version, state=EXCLUDED.state,
	     reserved_by=EXCLUDED.reserved_by, updated_at=now()`,
		h.site, resourceID, authVersion, state, taskID)
	h.exec(t, `INSERT INTO rcs_core.resource_reservations
	 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
	  task_id, vehicle_id, window_start, window_end, wait_point_id, state,
	  authorization_version, hold_state, cargo_transfer_id)
	 VALUES ($1,$2,'D1',$3,'cg:'||$3,$4,$5,now()-interval '1 minute',
	         now()+interval '10 minutes','WP-1',$6,$7,COALESCE($8,''),
	         CASE WHEN $8='CARGO_HELD' THEN 'CT-'||$1 ELSE NULL END)`,
		reservationID, h.site, resourceID, taskID, vehicleID, state, authVersion, hold)
}

// seedIntent 写命令意图与发送尝试（disposition 为空则不写尝试）。
func (h *d23Harness) seedIntent(t *testing.T, intentID, taskID, vehicleID, commandID,
	resultState, actionType, disposition string, iteration int) {
	t.Helper()
	var cmd any
	if commandID != "" {
		cmd = commandID
	}
	h.exec(t, `INSERT INTO rcs_core.command_intents
	 (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
	  parameters, committed_at, command_id, device_id, result_state, state)
	 VALUES ($1,$2,$3,'step-1',$4,$5,'RES-1','{}'::jsonb,now(),$6,$7,$8,COALESCE($8,'committed'))`,
		intentID, h.site, taskID, iteration, actionType, cmd, vehicleID, nullableArg(resultState))
	if disposition != "" {
		h.exec(t, `INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, protocol_ref, disposition, sent_at)
		 VALUES ($1,$2,$3,1,$4,1,$5,'{}'::jsonb,$6,now())`,
			"at-"+intentID, h.site, vehicleID, commandID, taskID, disposition)
	}
}

// seedOrderAuth 写授权段（停靠点来源）。
func (h *d23Harness) seedOrderAuth(t *testing.T, orderKey, taskID, resourceID, exitNode string) {
	t.Helper()
	segments := `[{"resourceIds":["` + resourceID + `"],"exitNodeId":"` + exitNode + `"}]`
	h.exec(t, `INSERT INTO rcs_core.order_authorization
	 (site_id, order_key, task_id, authorized_segments, segment_seq)
	 VALUES ($1,$2,$3,$4::jsonb,1)`, h.site, orderKey, taskID, segments)
}

// seedPosition 写车辆可信位姿快照（停稳证据来源）。
func (h *d23Harness) seedPosition(t *testing.T, vehicleID, node string) {
	t.Helper()
	snapshot := `{"observedAt":"` + time.Now().UTC().Format(time.RFC3339Nano) +
		`","lastNodeId":"` + node + `"}`
	h.exec(t, `INSERT INTO rcs_core.device_states
	 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
	 VALUES ($1,$2,1,1,$3::jsonb,now())
	 ON CONFLICT (device_id) DO UPDATE SET snapshot=EXCLUDED.snapshot, updated_at=now()`,
		vehicleID, h.site, snapshot)
}

// nullableArg 把空串转 nil（可空列写入）。
func nullableArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// controlReq 构造控制请求。
func controlReq(operationID, taskID string, action rcsv1.ControlTaskRequest_Action) *rcsv1.ControlTaskRequest {
	return &rcsv1.ControlTaskRequest{
		Context:     &rcsv1.RequestContext{SiteId: "site-d23", RequestId: "req-" + operationID},
		OperationId: operationID,
		TaskId:      taskID,
		Action:      action,
	}
}

// msgOf 返回业务错误消息（不含状态前缀）。
func msgOf(err error) string {
	if err == nil {
		return ""
	}
	return status.Convert(err).Message()
}

// TestD23Migration0033Schema 结构断言：两张 WMS 表、任务控制列、待落货工单与令牌维度。
func TestD23Migration0033Schema(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeOff, false)
	// 表存在。
	for _, table := range []string{"wms_task_leg", "wms_task_projection", "cargo_drop_takeovers"} {
		got := h.scalar(t, `SELECT to_regclass($1)::text`, "rcs_core."+table)
		if got == "" {
			t.Fatalf("缺少表 rcs_core.%s", table)
		}
	}
	// 任务控制列（D23）。
	for _, col := range []string{"pending_control", "cancel_scope", "cancel_stop_point_id",
		"cancel_requested_at", "cancel_stop_evidence", "cargo_id", "cargo_position_node",
		"cargo_snapshot_at", "reassign_count", "resume_disposition", "pause_activation_id",
		"pause_workflow_revision", "pause_auth_version", "pause_control_version"} {
		if n := h.count(t, `SELECT count(*) FROM information_schema.columns
		 WHERE table_schema='rcs_core' AND table_name='tasks' AND column_name=$1`, col); n != 1 {
			t.Fatalf("tasks 缺少列 %s", col)
		}
	}
	// 约束与索引。
	for _, con := range []string{"wms_task_leg_role_chk", "wms_task_leg_seq_chk",
		"wms_task_leg_task_uq", "wms_task_projection_status_chk",
		"tasks_pending_control_chk", "tasks_cancel_scope_chk",
		"tasks_resume_disposition_chk", "cargo_drop_takeovers_state_chk",
		"console_confirmation_tokens_dimension_chk"} {
		if n := h.count(t, `SELECT count(*) FROM pg_constraint WHERE conname=$1`, con); n != 1 {
			t.Fatalf("缺少约束 %s", con)
		}
	}
	for _, idx := range []string{"tasks_site_canceling_idx", "tasks_site_pause_pending_idx",
		"console_confirmation_tokens_action_idx", "cargo_drop_takeovers_state_idx"} {
		if n := h.count(t, `SELECT count(*) FROM pg_indexes
		 WHERE schemaname='rcs_core' AND indexname=$1`, idx); n != 1 {
			t.Fatalf("缺少索引 %s", idx)
		}
	}
	// tasks 侧唯一约束保持不动（三步上线的第一步不改约束）。
	if n := h.count(t, `SELECT count(*) FROM pg_constraint
	 WHERE conrelid='rcs_core.tasks'::regclass AND contype='u'`); n != 1 {
		t.Fatalf("tasks 唯一约束应保持 1 个（外部单键），实际 %d", n)
	}
	// 令牌两维度可共存：事件维度旧行与动作维度新行都能写入。
	h.exec(t, `INSERT INTO rcs_core.console_confirmation_tokens
	 (token_id, site_id, event_id, destination_id, payload_digest, delivery_attempt,
	  principal_id, jti, expires_at)
	 VALUES ('evt-token', $1, 'evt-1', 'dest-1', 'digest', 1, 'op-a', 'jti-1', now()+interval '5 minutes')`, h.site)
	h.exec(t, `INSERT INTO rcs_core.console_confirmation_tokens
	 (token_id, site_id, principal_id, jti, expires_at, action, target_kind, target_id)
	 VALUES ('act-token', $1, 'op-a', 'jti-2', now()+interval '5 minutes',
	  'task.cancel', 'TASK', 'task-1')`, h.site)
	if n := h.count(t, `SELECT count(*) FROM rcs_core.console_confirmation_tokens
	 WHERE site_id=$1`, h.site); n != 2 {
		t.Fatalf("事件维度与动作维度令牌应各一行，实际 %d", n)
	}
	// 两维度都不完整的行必须被拒绝。
	if _, err := h.conn.Exec(context.Background(), `INSERT INTO rcs_core.console_confirmation_tokens
	 (token_id, site_id, principal_id, jti, expires_at) VALUES ('bad-token',$1,'op-a','jti-3',now())`, h.site); err == nil {
		t.Fatal("两个维度都为空的行应被 CHECK 拒绝")
	}
}

// TestD23SwitchOffKeepsLegacy 开关关闭：ControlTask 保持 V1.1 语义且不写新表。
func TestD23SwitchOffKeepsLegacy(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeOff, false)
	ctx := context.Background()
	h.seedTask(t, "t-ready", "EXT-1", int32(rcsv1.TaskState_TASK_READY), "")
	h.seedTask(t, "t-assigned", "EXT-2", int32(rcsv1.TaskState_TASK_ASSIGNED), "")

	// 等待态取消：既有语义直接 CANCELED。
	if _, err := h.st.ControlTask(ctx, controlReq("op-1", "t-ready", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a"); err != nil {
		t.Fatalf("等待态取消应成功: %v", err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='t-ready'`); got != "11" {
		t.Fatalf("等待态取消后应为 CANCELED(11)，实际 %s", got)
	}
	// 已分配取消：V1.1 一律 TASK_STATE_CONFLICT（开关未开不扩可达集）。
	_, err := h.st.ControlTask(ctx, controlReq("op-2", "t-assigned", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a")
	if err == nil || !strings.Contains(msgOf(err), "TASK_STATE_CONFLICT") {
		t.Fatalf("开关关闭时已分配取消应拒绝 TASK_STATE_CONFLICT，实际 %v", err)
	}
	// 新表零写入。
	if n := h.count(t, `SELECT count(*) FROM rcs_core.wms_task_leg`); n != 0 {
		t.Fatalf("开关关闭不应写腿映射，实际 %d 行", n)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.wms_task_projection`); n != 0 {
		t.Fatalf("开关关闭不应写派生投影，实际 %d 行", n)
	}
	// 未启用时改派不可用（不改变既有行为）。
	_, err = h.st.ReassignTask(ctx, h.site, "t-assigned", "operator-a", "req-3", "op-3", "")
	if err == nil || !strings.Contains(msgOf(err), "REASSIGN_DISABLED") {
		t.Fatalf("开关关闭时改派应拒绝 REASSIGN_DISABLED，实际 %v", err)
	}
}

// TestD23CancelPhases 取消阶段矩阵：C0/C3 允许，C4 拒绝，C5 只登记意图。
func TestD23CancelPhases(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")

	// C0：等待态 → CANCELED，并写 WMS cancel 与派生投影。
	h.seedTask(t, "c0-task", "EXT-C0", int32(rcsv1.TaskState_TASK_READY), "")
	view, err := h.st.ControlTask(ctx, controlReq("op-c0", "c0-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a")
	if err != nil {
		t.Fatalf("C0 取消应成功: %v", err)
	}
	if view.GetState() != rcsv1.OperationView_SUCCEEDED {
		t.Fatalf("C0 取消操作应为 SUCCEEDED，实际 %s", view.GetState())
	}
	if got := h.scalar(t, `SELECT wms_state FROM rcs_core.tasks WHERE task_id='c0-task'`); got != "cancel" {
		t.Fatalf("C0 取消后 wms_state 应为 cancel，实际 %s", got)
	}

	// C3：执行中 → CANCELING（分段中止），保留 OCCUPIED、释放未授出预约。
	h.seedTask(t, "c3-task", "EXT-C3", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-1", "c3-task", 3)
	h.seedReservation(t, "r-reserved", "c3-task", "v-1", "RES-1", "RESERVED", 4, "")
	h.seedReservation(t, "r-occupied", "c3-task", "v-1", "RES-2", "OCCUPIED", 4, "")
	h.seedIntent(t, "i-1", "c3-task", "v-1", "CMD-1", "attempted", "robot.load", "attempted", 1)
	h.seedOrderAuth(t, "RO-c3-s1", "c3-task", "RES-1", "WP-1")
	view, err = h.st.ControlTask(ctx, controlReq("op-c3", "c3-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a")
	if err != nil {
		t.Fatalf("C3 取消应成功: %v", err)
	}
	if view.GetState() != rcsv1.OperationView_APPLYING {
		t.Fatalf("C3 取消操作应为 APPLYING，实际 %s", view.GetState())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='c3-task'`); got != "7" {
		t.Fatalf("C3 取消后应为 CANCELING(7)，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT cancel_scope FROM rcs_core.tasks WHERE task_id='c3-task'`); got != "CURRENT_SEGMENT_END" {
		t.Fatalf("取消范围应为 CURRENT_SEGMENT_END，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT cancel_stop_point_id FROM rcs_core.tasks WHERE task_id='c3-task'`); got != "WP-1" {
		t.Fatalf("取消停靠点应取授权段出口，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT state FROM rcs_core.resource_reservations WHERE reservation_id='r-reserved'`); got != "RELEASED" {
		t.Fatalf("未授出预约应释放，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT state FROM rcs_core.resource_reservations WHERE reservation_id='r-occupied'`); got != "OCCUPIED" {
		t.Fatalf("已实占预约不得因取消释放，实际 %s", got)
	}
	// 重复 operationId 幂等：不重复推进版本。
	v1 := h.scalar(t, `SELECT task_version::text FROM rcs_core.tasks WHERE task_id='c3-task'`)
	if _, err := h.st.ControlTask(ctx, controlReq("op-c3", "c3-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a"); err != nil {
		t.Fatalf("重复取消应幂等返回: %v", err)
	}
	if v2 := h.scalar(t, `SELECT task_version::text FROM rcs_core.tasks WHERE task_id='c3-task'`); v1 != v2 {
		t.Fatalf("重复取消不应推进任务版本（%s → %s）", v1, v2)
	}

	// C4：交接中拒绝，零写。
	h.seedTask(t, "c4-task", "EXT-C4", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-4", "c4-task", 1)
	h.exec(t, `INSERT INTO rcs_core.cross_domain_handoffs
	 (handoff_id, site_id, source_domain_id, target_domain_id, task_id, vehicle_id,
	  connection_resource_id, state)
	 VALUES ('ho-1',$1,'D1','D2','c4-task','v-4','RES-CONN','TRANSFERRING')`, h.site)
	_, err = h.st.ControlTask(ctx, controlReq("op-c4", "c4-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a")
	if err == nil || !strings.Contains(msgOf(err), "CANCEL_IN_TRANSFER") {
		t.Fatalf("交接中取消应拒绝 CANCEL_IN_TRANSFER，实际 %v", err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='c4-task'`); got != "5" {
		t.Fatalf("交接中拒绝后状态不应变化，实际 %s", got)
	}

	// C5：结果未知 → 只登记 APPLYING，零物理写。
	h.seedTask(t, "c5-task", "EXT-C5", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-5", "c5-task", 1)
	h.seedIntent(t, "i-5", "c5-task", "v-5", "CMD-5", "unknown", "robot.load", "unknown", 1)
	view, err = h.st.ControlTask(ctx, controlReq("op-c5", "c5-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a")
	if err != nil {
		t.Fatalf("C5 取消应只登记意图: %v", err)
	}
	if view.GetState() != rcsv1.OperationView_APPLYING {
		t.Fatalf("C5 应为 APPLYING，实际 %s", view.GetState())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='c5-task'`); got != "5" {
		t.Fatalf("C5 不得改状态，实际 %s", got)
	}
}

// TestD23CancelSettlement 停稳证据成立后收敛 CANCELED：位置证据 + 实占保持。
func TestD23CancelSettlement(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")
	h.seedTask(t, "s-task", "EXT-S", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-s", "s-task", 2)
	h.seedReservation(t, "s-occ", "s-task", "v-s", "RES-OCC", "OCCUPIED", 2, "")
	h.seedIntent(t, "s-i", "s-task", "v-s", "CMD-S", "attempted", "robot.move", "attempted", 1)
	h.seedOrderAuth(t, "RO-s-s1", "s-task", "RES-OCC", "WP-9")
	if _, err := h.st.ControlTask(ctx, controlReq("op-s", "s-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a"); err != nil {
		t.Fatalf("C3 取消应成功: %v", err)
	}
	// 无位置证据：保持 CANCELING。（停稳证据要求无在途动作）
	h.exec(t, `UPDATE rcs_core.command_intents SET result_state='succeeded', state='succeeded'
	 WHERE intent_id='s-i'`)
	if n, err := h.st.AdvanceCancelingTasks(ctx, h.site); err != nil || n != 0 {
		t.Fatalf("无停稳证据不应收敛（n=%d, err=%v）", n, err)
	}
	// 位置停在取消停靠点 → 收敛 CANCELED。
	h.seedPosition(t, "v-s", "WP-9")
	n, err := h.st.AdvanceCancelingTasks(ctx, h.site)
	if err != nil || n != 1 {
		t.Fatalf("停稳证据成立应收敛 1 个任务（n=%d, err=%v）", n, err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='s-task'`); got != "11" {
		t.Fatalf("应收敛 CANCELED(11)，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT cancel_stop_evidence FROM rcs_core.tasks WHERE task_id='s-task'`); got != "position-stopped:WP-9" {
		t.Fatalf("停稳证据应落库，实际 %s", got)
	}
	// 授权段包含该资源且位姿在出口节点 → 属于离开证据，实占可释放；此处段出口为
	// WP-9，故 RES-OCC 具备位置离开证据。
	if got := h.scalar(t, `SELECT state FROM rcs_core.resource_reservations WHERE reservation_id='s-occ'`); got != "RELEASED" {
		t.Fatalf("具备离开证据的实占应释放，实际 %s", got)
	}
	// 派生投影前进到 cancel。
	if got := h.scalar(t, `SELECT wms_status FROM rcs_core.wms_task_projection
	 WHERE site_id=$1 AND external_task_id='EXT-S'`, h.site); got != "cancel" {
		t.Fatalf("派生投影应为 cancel，实际 %s", got)
	}
}

// TestD23CargoCancelThreeConditions 载货取消三条件：缺货物标识停在 CANCELING 并告警，
// 补齐后收敛 CANCELED 并自动开待落货工单。
func TestD23CargoCancelThreeConditions(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")
	// 无 carrierNos：缺 CARGO_ID。
	h.seedTask(t, "g-task", "EXT-G", int32(rcsv1.TaskState_TASK_RUNNING), `{"actions":[]}`)
	h.seedVehicle(t, "v-g", "g-task", 2)
	h.seedReservation(t, "g-hold", "g-task", "v-g", "RES-G", "OCCUPIED", 2, "CARGO_HELD")
	h.seedIntent(t, "g-i", "g-task", "v-g", "CMD-G", "succeeded", "robot.load", "succeeded", 1)
	h.seedOrderAuth(t, "RO-g-s1", "g-task", "RES-G", "WP-7")
	h.seedPosition(t, "v-g", "WP-7")
	// 载货取消需要双人确认：先由 operator-b 发放令牌，operator-a 提交。
	token, err := h.st.IssueActionConfirmationToken(ctx, h.site, "task.cancel",
		"TASK", "g-task", "operator-b")
	if err != nil {
		t.Fatalf("发放确认令牌失败: %v", err)
	}
	if _, err := h.st.ControlTaskWithConfirmation(ctx,
		controlReq("op-g", "g-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a", token); err != nil {
		t.Fatalf("载货取消（带确认令牌）应进入 CANCELING: %v", err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='g-task'`); got != "7" {
		t.Fatalf("载货取消应停在 CANCELING(7)，实际 %s", got)
	}
	// 缺货物标识：保持 CANCELING 并告警。
	if n, err := h.st.AdvanceCancelingTasks(ctx, h.site); err != nil || n != 0 {
		t.Fatalf("三条件不齐不应收敛（n=%d, err=%v）", n, err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='g-task'`); got != "7" {
		t.Fatalf("三条件不齐应保持 CANCELING，实际 %s", got)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.audit_log
	 WHERE site_id=$1 AND action='alarm.raise' AND object_key='g-task'
	   AND detail->>'code'='CANCEL_CARGO_UNRESOLVED'`, h.site); n != 1 {
		t.Fatalf("应登记 1 条载货取消未落位告警，实际 %d", n)
	}
	// 补齐货物标识后收敛：写位置快照 + 开待落货工单。
	h.exec(t, `UPDATE rcs_core.tasks SET program='{"carrierNos":["C-77"]}'::jsonb WHERE task_id='g-task'`)
	if n, err := h.st.AdvanceCancelingTasks(ctx, h.site); err != nil || n != 1 {
		t.Fatalf("三条件齐备应收敛（n=%d, err=%v）", n, err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='g-task'`); got != "11" {
		t.Fatalf("载货取消应收敛 CANCELED(11)，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT cargo_id||'@'||cargo_position_node FROM rcs_core.tasks WHERE task_id='g-task'`); got != "C-77@WP-7" {
		t.Fatalf("货物位置快照不符，实际 %s", got)
	}
	// 0035 起待落货工单并入 manual_takeovers(kind=CARGO_DROP)，旧表不再写入。
	if n := h.count(t, `SELECT count(*) FROM rcs_core.manual_takeovers
	 WHERE site_id=$1 AND task_id='g-task' AND kind='CARGO_DROP'
	   AND cargo_id='C-77' AND state='PENDING'
	   AND stop_point_id='WP-7' AND created_by='core:cargo-cancel'
	   AND operation_id='cargo-drop:g-task'`, h.site); n != 1 {
		t.Fatalf("应自动开 1 张待落货工单，实际 %d", n)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.cargo_drop_takeovers
	 WHERE site_id=$1 AND task_id='g-task'`, h.site); n != 0 {
		t.Fatalf("旧表自 0035 起只读，不应写入新行，实际 %d", n)
	}
	// 持货标记不得被取消路径清除。
	if got := h.scalar(t, `SELECT hold_state FROM rcs_core.resource_reservations WHERE reservation_id='g-hold'`); got != "CARGO_HELD" {
		t.Fatalf("取消不得清 hold_state，实际 %s", got)
	}
}

// TestD23PauseBoundaryAndResume 段边界暂停与恢复：在途不中断、边界落 PAUSED、恢复六项。
func TestD23PauseBoundaryAndResume(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")
	h.seedTask(t, "p-task", "EXT-P", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-p", "p-task", 5)
	h.seedReservation(t, "p-res", "p-task", "v-p", "RES-P", "RESERVED", 5, "")
	h.seedIntent(t, "p-i", "p-task", "v-p", "CMD-P", "attempted", "robot.load", "attempted", 1)

	view, err := h.st.ControlTask(ctx, controlReq("op-p", "p-task", rcsv1.ControlTaskRequest_PAUSE),
		h.site, "operator-a")
	if err != nil {
		t.Fatalf("暂停请求应被受理: %v", err)
	}
	if view.GetState() != rcsv1.OperationView_APPLYING {
		t.Fatalf("在途暂停应为排队中 APPLYING，实际 %s", view.GetState())
	}
	// 任务仍 RUNNING，待决标记落到 pending_control（不新增状态值）。
	if got := h.scalar(t, `SELECT state::text||'/'||pending_control FROM rcs_core.tasks WHERE task_id='p-task'`); got != "5/PAUSE_REQUESTED" {
		t.Fatalf("在途暂停应为 RUNNING/PAUSE_REQUESTED，实际 %s", got)
	}
	// 有在途动作：边界未到，不得落 PAUSED。
	if paused, err := h.st.ApplyPauseBoundaryIfPending(ctx, h.site, "p-task"); err != nil || paused {
		t.Fatalf("在途动作未结束不应暂停（paused=%v, err=%v）", paused, err)
	}
	// 在途动作结束（段末证据）→ 边界落 PAUSED。
	h.exec(t, `UPDATE rcs_core.command_intents SET result_state='succeeded', state='succeeded'
	 WHERE intent_id='p-i'`)
	if paused, err := h.st.ApplyPauseBoundaryIfPending(ctx, h.site, "p-task"); err != nil || !paused {
		t.Fatalf("段边界应落 PAUSED（paused=%v, err=%v）", paused, err)
	}
	if got := h.scalar(t, `SELECT state::text||'/'||pending_control FROM rcs_core.tasks WHERE task_id='p-task'`); got != "6/" {
		t.Fatalf("边界暂停后应为 PAUSED(6) 且清标记，实际 %s", got)
	}
	// 恢复：版本不符 → TASK_VERSION_CONFLICT 且保持 PAUSED。
	req := controlReq("op-r-bad", "p-task", rcsv1.ControlTaskRequest_RESUME)
	bad := uint64(99)
	req.ExpectedTaskVersion = &bad
	if _, err := h.st.ControlTask(ctx, req, h.site, "operator-a"); err == nil ||
		!strings.Contains(msgOf(err), "TASK_VERSION_CONFLICT") {
		t.Fatalf("旧版本恢复应拒绝 TASK_VERSION_CONFLICT，实际 %v", err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='p-task'`); got != "6" {
		t.Fatalf("拒绝后应保持 PAUSED，实际 %s", got)
	}
	// 版本一致且其余项不变 → 原地恢复 RUNNING。
	version := h.scalar(t, `SELECT task_version::text FROM rcs_core.tasks WHERE task_id='p-task'`)
	var expected uint64
	for _, ch := range version {
		expected = expected*10 + uint64(ch-'0')
	}
	okReq := controlReq("op-r-ok", "p-task", rcsv1.ControlTaskRequest_RESUME)
	okReq.ExpectedTaskVersion = &expected
	if _, err := h.st.ControlTask(ctx, okReq, h.site, "operator-a"); err != nil {
		t.Fatalf("六项校验通过应恢复: %v", err)
	}
	if got := h.scalar(t, `SELECT state::text||'/'||resume_disposition FROM rcs_core.tasks WHERE task_id='p-task'`); got != "5/RESUME_IN_PLACE" {
		t.Fatalf("应原地恢复 RUNNING/RESUME_IN_PLACE，实际 %s", got)
	}
	// 空载已发令 → 恢复不得重发已成功动作（意图结果保持 succeeded）。
	if got := h.scalar(t, `SELECT result_state FROM rcs_core.command_intents WHERE intent_id='p-i'`); got != "succeeded" {
		t.Fatalf("恢复后已完成动作结果不应被改写，实际 %s", got)
	}
}

// TestD23ResumeSixChecks 恢复六项：各项失败返回稳定码；第 3/6 项失败转 REDISPATCH。
func TestD23ResumeSixChecks(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(h *d23Harness)
		wantCode string
		wantEnd  string
	}{
		{"车辆控制版本变化", func(h *d23Harness) {
			h.exec(t, `UPDATE rcs_core.vehicles SET device_control_version=9 WHERE vehicle_id='rv'`)
		}, "VEHICLE_REBOUND", "6"},
		{"站点未就绪", func(h *d23Harness) {
			h.exec(t, `INSERT INTO rcs_core.site_production_states
			 (site_id, mode, protection_level, reason) VALUES ($1,'WRITE_PAUSED','PAUSED','test')`, h.site)
		}, "SITE_NOT_READY", "6"},
		{"绑定版本变化", func(h *d23Harness) {
			h.exec(t, `UPDATE rcs_core.active_activation SET activation_id='act-2'
			 WHERE site_id=$1`, h.site)
		}, "BINDING_VERSION_CHANGED", "6"},
		{"授权版本变化回待调度", func(h *d23Harness) {
			h.exec(t, `UPDATE rcs_core.resource_reservations
			 SET authorization_version=99 WHERE reservation_id='rv-res'`)
		}, "", "3"},
		{"资源被他人保护回待调度", func(h *d23Harness) {
			h.exec(t, `UPDATE rcs_core.resource_authorizations
			 SET state='OCCUPIED', reserved_by='other-task'
			 WHERE site_id=$1 AND physical_resource_id='RES-RV'`, h.site)
		}, "", "3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
			ctx := context.Background()
			h.seedGrants(t, "operator-a")
			h.seedTask(t, "rv-task", "EXT-RV", int32(rcsv1.TaskState_TASK_PAUSED), "")
			h.seedVehicle(t, "rv", "rv-task", 7)
			h.seedReservation(t, "rv-res", "rv-task", "rv", "RES-RV", "RESERVED", 5, "")
			h.exec(t, `INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
			 VALUES ($1,'act-1','rel-1')
			 ON CONFLICT (site_id) DO UPDATE SET activation_id='act-1'`, h.site)
			h.exec(t, `UPDATE rcs_core.tasks
			 SET pause_control_version=7, pause_auth_version=5, pause_activation_id='act-1'
			 WHERE task_id='rv-task'`)
			c.mutate(h)
			req := controlReq("op-rv", "rv-task", rcsv1.ControlTaskRequest_RESUME)
			_, err := h.st.ControlTask(ctx, req, h.site, "operator-a")
			if c.wantCode != "" {
				if err == nil || !strings.Contains(msgOf(err), c.wantCode) {
					t.Fatalf("期望拒绝 %s，实际 %v", c.wantCode, err)
				}
			} else if err != nil {
				t.Fatalf("期望转待调度而非失败，实际 %v", err)
			}
			if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='rv-task'`); got != c.wantEnd {
				t.Fatalf("期望终态 %s，实际 %s", c.wantEnd, got)
			}
		})
	}
}

// TestD23Reassign 腿级改派：原子释放回 READY、边界/载货/交接拒绝、不回传 WMS。
func TestD23Reassign(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")

	// 允许：ASSIGNED 未发令 → 释放车辆、回 READY、释放未授出预约、wms 不变。
	h.seedTask(t, "ra-task", "EXT-RA", int32(rcsv1.TaskState_TASK_ASSIGNED), "")
	h.seedVehicle(t, "v-ra", "ra-task", 2)
	h.seedReservation(t, "ra-res", "ra-task", "v-ra", "RES-RA", "RESERVED", 2, "")
	wmsBefore := h.scalar(t, `SELECT wms_state FROM rcs_core.tasks WHERE task_id='ra-task'`)
	outboxBefore := h.count(t, `SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1`, h.site)
	if _, err := h.st.ReassignTask(ctx, h.site, "ra-task", "operator-a", "req-ra", "op-ra", ""); err != nil {
		t.Fatalf("空载边界改派应成功: %v", err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='ra-task'`); got != "3" {
		t.Fatalf("改派后应回 READY(3)，实际 %s", got)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.vehicles WHERE vehicle_id='v-ra' AND assigned_task_id IS NOT NULL`); n != 0 {
		t.Fatal("改派后车辆唯一分配应清除")
	}
	if got := h.scalar(t, `SELECT state FROM rcs_core.resource_reservations WHERE reservation_id='ra-res'`); got != "RELEASED" {
		t.Fatalf("未授出预约应释放，实际 %s", got)
	}
	if got := h.scalar(t, `SELECT wms_state FROM rcs_core.tasks WHERE task_id='ra-task'`); got != wmsBefore {
		t.Fatalf("改派不得改变 wms_state（%s → %s）", wmsBefore, got)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1`, h.site); n != outboxBefore {
		t.Fatal("改派不得产生 WMS 回调事件")
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.operations WHERE operation_id='op-ra' AND action=6`); n != 1 {
		t.Fatal("改派应写 operations 台账（action=6）")
	}

	// 有在途动作 → REASSIGN_REQUIRES_BOUNDARY。
	h.seedTask(t, "rb-task", "EXT-RB", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-rb", "rb-task", 2)
	h.seedIntent(t, "rb-i", "rb-task", "v-rb", "CMD-RB", "attempted", "robot.load", "attempted", 1)
	if _, err := h.st.ReassignTask(ctx, h.site, "rb-task", "operator-a", "req-rb", "op-rb", ""); err == nil ||
		!strings.Contains(msgOf(err), "REASSIGN_REQUIRES_BOUNDARY") {
		t.Fatalf("在途动作应拒绝 REASSIGN_REQUIRES_BOUNDARY，实际 %v", err)
	}

	// 无车 → NO_VEHICLE_ASSIGNED。
	h.seedTask(t, "rc-task", "EXT-RC", int32(rcsv1.TaskState_TASK_READY), "")
	if _, err := h.st.ReassignTask(ctx, h.site, "rc-task", "operator-a", "req-rc", "op-rc", ""); err == nil ||
		!strings.Contains(msgOf(err), "NO_VEHICLE_ASSIGNED") {
		t.Fatalf("无车应拒绝 NO_VEHICLE_ASSIGNED，实际 %v", err)
	}

	// 已载货且站点开关关闭 → REASSIGN_WITH_CARGO_FORBIDDEN。
	h.seedTask(t, "rd-task", "EXT-RD", int32(rcsv1.TaskState_TASK_RUNNING),
		`{"carrierNos":["C-9"]}`)
	h.seedVehicle(t, "v-rd", "rd-task", 2)
	h.seedIntent(t, "rd-i", "rd-task", "v-rd", "CMD-RD", "succeeded", "robot.load", "succeeded", 1)
	if _, err := h.st.ReassignTask(ctx, h.site, "rd-task", "operator-a", "req-rd", "op-rd", ""); err == nil ||
		!strings.Contains(msgOf(err), "REASSIGN_WITH_CARGO_FORBIDDEN") {
		t.Fatalf("载货改派应拒绝 REASSIGN_WITH_CARGO_FORBIDDEN，实际 %v", err)
	}
}

// TestD23ReassignCargoAfterDrop 落货后改派：站点开关 + 双人确认；同人提交被拒。
func TestD23ReassignCargoAfterDrop(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, true)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")
	h.seedGrants(t, "operator-b")
	// 已落货：cargo_id 有值（历史载货证据），当前不在货。
	h.seedTask(t, "ca-task", "EXT-CA", int32(rcsv1.TaskState_TASK_RUNNING), `{"carrierNos":["C-1"]}`)
	h.seedVehicle(t, "v-ca", "ca-task", 2)
	h.seedIntent(t, "ca-i", "ca-task", "v-ca", "CMD-CA", "succeeded", "robot.unload", "succeeded", 1)
	h.exec(t, `UPDATE rcs_core.tasks SET cargo_id='C-1', cargo_position_node='P-02'
	 WHERE task_id='ca-task'`)
	// 缺令牌 → 双人确认必填。
	if _, err := h.st.ReassignTask(ctx, h.site, "ca-task", "operator-a", "req-ca", "op-ca", ""); err == nil ||
		!strings.Contains(msgOf(err), "DUAL_CONFIRMATION_REQUIRED") {
		t.Fatalf("落货后改派缺令牌应拒绝 DUAL_CONFIRMATION_REQUIRED，实际 %v", err)
	}
	// 自己发放自己提交 → 拒绝（双人语义）。
	selfToken, err := h.st.IssueActionConfirmationToken(ctx, h.site, "task.reassign",
		"TASK", "ca-task", "operator-a")
	if err != nil {
		t.Fatalf("发放令牌失败: %v", err)
	}
	if _, err := h.st.ReassignTask(ctx, h.site, "ca-task", "operator-a", "req-ca2", "op-ca2", selfToken); err == nil ||
		!strings.Contains(msgOf(err), "DUAL_CONFIRMATION_INVALID") {
		t.Fatalf("同人提交应拒绝 DUAL_CONFIRMATION_INVALID，实际 %v", err)
	}
	// 他人发放、自己提交 → 成功且令牌一次性。
	token, err := h.st.IssueActionConfirmationToken(ctx, h.site, "task.reassign",
		"TASK", "ca-task", "operator-b")
	if err != nil {
		t.Fatalf("发放令牌失败: %v", err)
	}
	if _, err := h.st.ReassignTask(ctx, h.site, "ca-task", "operator-a", "req-ca3", "op-ca3", token); err != nil {
		t.Fatalf("带他人确认令牌应改派成功: %v", err)
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='ca-task'`); got != "3" {
		t.Fatalf("落货后改派应回 READY，实际 %s", got)
	}
	// 落货后改派：令牌不可复用。
	h.seedVehicle(t, "v-ca", "ca-task", 2)
	if _, err := h.st.ReassignTask(ctx, h.site, "ca-task", "operator-a", "req-ca4", "op-ca4", token); err == nil {
		t.Fatal("已使用的确认令牌不得复用")
	}
	// 仍载货（含站内开关打开）→ 先落货再改派。
	h.seedTask(t, "cb-task", "EXT-CB", int32(rcsv1.TaskState_TASK_RUNNING), `{"carrierNos":["C-2"]}`)
	h.seedVehicle(t, "v-cb", "cb-task", 2)
	h.seedIntent(t, "cb-i", "cb-task", "v-cb", "CMD-CB", "succeeded", "robot.load", "succeeded", 1)
	if _, err := h.st.ReassignTask(ctx, h.site, "cb-task", "operator-a", "req-cb", "op-cb", ""); err == nil ||
		!strings.Contains(msgOf(err), "REASSIGN_WITH_CARGO_PENDING_DROP") {
		t.Fatalf("仍载货应拒绝 REASSIGN_WITH_CARGO_PENDING_DROP，实际 %v", err)
	}
}

// TestD24ProjectionAndTokens 单腿投影与 V1.1 一致（P-49）、腿映射幂等登记。
func TestD24ProjectionAndTokens(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a")
	h.seedTask(t, "pj-task", "EXT-PJ", int32(rcsv1.TaskState_TASK_READY), "")
	if _, err := h.st.ControlTask(ctx, controlReq("op-pj", "pj-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a"); err != nil {
		t.Fatalf("C0 取消应成功: %v", err)
	}
	// 单腿映射只登记一行（幂等）。
	if n := h.count(t, `SELECT count(*) FROM rcs_core.wms_task_leg
	 WHERE site_id=$1 AND external_task_id='EXT-PJ' AND leg_role='SINGLE'`, h.site); n != 1 {
		t.Fatalf("单腿映射应恰好 1 行，实际 %d", n)
	}
	// 派生投影与该腿 tasks.wms_state 逐字一致（V1.1 无差异）。
	got := h.scalar(t, `SELECT p.wms_status||'/'||t.wms_state FROM rcs_core.wms_task_projection p
	 JOIN rcs_core.wms_task_leg l ON l.site_id=p.site_id AND l.source_id=p.source_id
	   AND l.external_task_id=p.external_task_id
	 JOIN rcs_core.tasks t ON t.task_id=l.task_id
	 WHERE p.site_id=$1 AND p.external_task_id='EXT-PJ'`, h.site)
	if got != "cancel/cancel" {
		t.Fatalf("单腿派生投影应与腿状态一致，实际 %s", got)
	}
	// 投影版本从前序前进（≥1）且活跃腿为空（终态）。
	if got := h.scalar(t, `SELECT projection_version::text||'/'||COALESCE(active_leg_seq::text,'-')
	 FROM rcs_core.wms_task_projection WHERE site_id=$1 AND external_task_id='EXT-PJ'`, h.site); got != "1/-" {
		t.Fatalf("投影版本/活跃腿不符，实际 %s", got)
	}
}

// TestD24TaskExplainFields 对外字段：任务详情原因码与下一步、等待图类型化持有者维度。
func TestD24TaskExplainFields(t *testing.T) {
	h := newD23Harness(t, "site-d23", core.ControlModeEnforce, false)
	ctx := context.Background()
	h.seedGrants(t, "operator-a", "task.read", "fleet.read", "system.read", "alarm.read")
	h.seedGrants(t, "operator-a")
	h.seedTask(t, "ex-task", "EXT-EX", int32(rcsv1.TaskState_TASK_RUNNING), "")
	h.seedVehicle(t, "v-ex", "ex-task", 2)
	h.seedIntent(t, "ex-i", "ex-task", "v-ex", "CMD-EX", "attempted", "robot.load", "attempted", 1)
	h.seedOrderAuth(t, "RO-ex-s1", "ex-task", "RES-1", "WP-1")
	if _, err := h.st.ControlTask(ctx, controlReq("op-ex", "ex-task", rcsv1.ControlTaskRequest_CANCEL),
		h.site, "operator-a"); err != nil {
		t.Fatalf("C3 取消应成功: %v", err)
	}
	svc := core.NewService(h.st, h.site)
	detail, err := svc.GetTaskDetail(ctx, &rcsv1.GetTaskDetailRequest{
		Context: &rcsv1.RequestContext{SiteId: h.site, RequestId: "req-ex"},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "operator-a"},
		TaskId:  "ex-task",
	})
	if err != nil {
		t.Fatalf("读取任务详情失败: %v", err)
	}
	if detail.GetSummary().GetReasonCode() != "CANCEL_AWAITING_STOP_EVIDENCE" {
		t.Fatalf("CANCELING 应给出等待停稳原因码，实际 %q", detail.GetSummary().GetReasonCode())
	}
	if detail.GetSummary().GetNextAction() == "" {
		t.Fatal("CANCELING 应给出下一步动作说明")
	}
	// 等待图：类型化持有者维度对外可见（0032 已落库）。
	h.exec(t, `INSERT INTO rcs_core.wait_edges
	 (edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_kind, blocker_ref_id,
	  waiter_kind, waiter_ref_id)
	 VALUES ('we-1',$1,'D1','ex-task','RES-W','CARGO_TRANSFER','CT-1','TASK','ex-task')`, h.site)
	graph, err := svc.GetWaitingGraph(ctx, &rcsv1.GetWaitingGraphRequest{
		Context: &rcsv1.RequestContext{SiteId: h.site, RequestId: "req-wg"},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "operator-a"}})
	if err != nil {
		t.Fatalf("读取等待图失败: %v", err)
	}
	if len(graph.GetEdges()) != 1 {
		t.Fatalf("等待边应为 1 条，实际 %d", len(graph.GetEdges()))
	}
	edge := graph.GetEdges()[0]
	if edge.GetWaiterKind() != "TASK" || edge.GetBlockerKind() != "CARGO_TRANSFER" ||
		edge.GetBlockerRefId() != "CT-1" {
		t.Fatalf("等待边类型化维度不符: %+v", edge)
	}
	// 设施种类统一大写：LIFT 入参归一为 ELEVATOR，CARGO_LIFT 独立。
	if _, err := svc.ListFacilities(ctx, &rcsv1.ListFacilitiesRequest{
		Context: &rcsv1.RequestContext{SiteId: h.site},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "operator-a"}, Kind: "LIFT"}); err != nil {
		t.Fatalf("LIFT 应作为入参别名接受: %v", err)
	}
	if _, err := svc.ListFacilities(ctx, &rcsv1.ListFacilitiesRequest{
		Context: &rcsv1.RequestContext{SiteId: h.site},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "operator-a"}, Kind: "ELEVATOR"}); err != nil {
		t.Fatalf("ELEVATOR 应被接受: %v", err)
	}
	if _, err := svc.ListFacilities(ctx, &rcsv1.ListFacilitiesRequest{
		Context: &rcsv1.RequestContext{SiteId: h.site},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "operator-a"}, Kind: "CARGO_LIFT"}); err != nil {
		t.Fatalf("CARGO_LIFT 应被接受: %v", err)
	}
	if _, err := svc.ListFacilities(ctx, &rcsv1.ListFacilitiesRequest{
		Context: &rcsv1.RequestContext{SiteId: h.site},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "operator-a"}, Kind: "BOGUS"}); err == nil {
		t.Fatal("非法 kind 应被拒绝")
	}
}
