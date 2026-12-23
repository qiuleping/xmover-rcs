package integration

// N04 人工接管第二批（强制恢复）集成用例：真库 + 真迁移 + 真调度器。
//
// 覆盖 04机器人与设施接入.md §4.2／§4.4／§4.5／§4.6：
//   - 完整链路：FORCED 建单冻结 → 现场确认 → 第二操作者签发令牌 → 强制恢复，
//     工单 PENDING→ACKNOWLEDGED→SETTLED，任务回 READY，车辆绑定清除；
//   - 第四类双人确认：缺令牌/同人提交/过期令牌/错目标各返回稳定拒绝码且零写；
//   - 六项触发条件：ASSIST 不适用、PENDING 未确认、备注过短、站点开关关闭、
//     在途未决命令、权限缺失；
//   - 八项校验：1–6 任一失败稳定拒绝并保持原状，7/8 降级并记 degradedChecks；
//   - 残留清理：未进入预约与父授权段、waiter 等待边、非实占占用观测被清，
//     实占占用、blocker 等待边与已授出预约保留（§4.5、P-46 ③）；
//   - 恢复落点：优先级/队列时间/wms_state 不变、不写 Outbox、不回原车。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// recoverAction 是强制恢复的动作码（与 core 内部细码一致）。
const recoverAction = "takeover.recover"

// recoverHarness 在冻结门禁夹具上追加强制恢复所需的授权与辅助方法。
type recoverHarness struct {
	*freezeHarness
}

// newRecoverHarness 建库并授予 alice/bob 的 takeover.recover 权限。
func newRecoverHarness(t *testing.T) *recoverHarness {
	t.Helper()
	h := &recoverHarness{freezeHarness: newFreezeHarness(t)}
	h.grant("alice", recoverAction)
	h.grant("bob", recoverAction)
	return h
}

// sql 执行种子/断言前置 SQL，失败即终止用例。
func (h *recoverHarness) sql(query string, args ...any) {
	h.t.Helper()
	if _, err := pgxMustConn(h.t, h.url).Exec(context.Background(), query, args...); err != nil {
		h.t.Fatalf("SQL 执行失败: %v\nSQL: %s", err, query)
	}
}

// prepareForcedAcknowledged 构造“已派车 + FORCED 工单已现场确认”的前置，
// 返回任务与工单 ID。
func (h *recoverHarness) prepareForcedAcknowledged(taskExtID string) (string, string) {
	h.t.Helper()
	taskID := submitTaskAt(h.t, h.store, freezeSite, taskExtID, "STA")
	if dec := h.schedule("D1", taskID); dec.Status != "granted" {
		h.t.Fatalf("前置派发失败: %s %s", dec.Status, dec.Reason)
	}
	if err := h.store.AssignTaskFromGrant(context.Background(), freezeSite, taskID, "V-A"); err != nil {
		h.t.Fatalf("推进任务分配失败: %v", err)
	}
	view := h.createTakeover(taskID, true, "op-recover-create-"+taskExtID)
	h.confirm(view.GetTakeoverId(), "op-recover-confirm-"+taskExtID)
	return taskID, view.GetTakeoverId()
}

// issueRecoverToken 由指定主体签发 `takeover.recover` + `TASK:taskId` 令牌。
func (h *recoverHarness) issueRecoverToken(taskID, issuer string) string {
	h.t.Helper()
	token, err := h.store.IssueActionConfirmationToken(context.Background(), freezeSite,
		recoverAction, "TASK", taskID, issuer)
	if err != nil {
		h.t.Fatalf("签发强制恢复令牌失败: %v", err)
	}
	return token
}

// recover 调用强制恢复并返回工单视图与错误。
func (h *recoverHarness) recover(taskID, takeoverID, token, note string,
	refs []string) (*rcsv1.TakeoverView, error) {
	h.t.Helper()
	return h.store.RecoverTakeover(context.Background(), core.TakeoverRecoverInput{
		SiteID: freezeSite, TakeoverID: takeoverID, PrincipalID: "alice",
		RequestID: "req-recover-" + takeoverID, OperationID: "op-recover-" + takeoverID,
		ForceNote: note, EvidenceRefs: refs, ConfirmationToken: token,
	})
}

// mustRecover 调用强制恢复，失败即终止用例。
func (h *recoverHarness) mustRecover(taskID, takeoverID, token, note string,
	refs []string) *rcsv1.TakeoverView {
	h.t.Helper()
	view, err := h.recover(taskID, takeoverID, token, note, refs)
	if err != nil {
		h.t.Fatalf("强制恢复失败: %v", err)
	}
	return view
}

// refuseCode 取核心稳定拒绝码（"CODE: 说明" 的首段）。
func refuseCode(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := status.FromError(err); ok {
		msg := st.Message()
		if i := strings.Index(msg, ":"); i > 0 {
			return strings.TrimSpace(msg[:i])
		}
		return strings.TrimSpace(msg)
	}
	return err.Error()
}

// auditRow 读取指定动作最近一条审计的结果、对象键与 detail。
func (h *recoverHarness) auditRow(action string) (string, string, map[string]any) {
	h.t.Helper()
	var result, objectKey, raw string
	if err := pgxMustConn(h.t, h.url).QueryRow(context.Background(),
		`SELECT result, object_key, detail::text FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action=$2 ORDER BY audit_id DESC LIMIT 1`,
		freezeSite, action).Scan(&result, &objectKey, &raw); err != nil {
		h.t.Fatalf("读取审计失败（action=%s）: %v", action, err)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		h.t.Fatalf("审计 detail 解析失败: %v\n%s", err, raw)
	}
	return result, objectKey, detail
}

// recoverState 是“零写”断言用的业务快照。
type recoverState struct {
	taskState, taskVersion, takeoverState, vehicle, wmsState, dispose string
	reservations, outbox, okAudits                                    int
}

// snapshot 读取业务快照（不含令牌与审计签发行，签发本身属预期写入）。
func (h *recoverHarness) snapshot(taskID, takeoverID string) recoverState {
	h.t.Helper()
	return recoverState{
		taskState: h.scalar(`SELECT state::text FROM rcs_core.tasks WHERE task_id=$1`, taskID),
		taskVersion: h.scalar(`SELECT task_version::text FROM rcs_core.tasks WHERE task_id=$1`,
			taskID),
		takeoverState: h.scalar(
			`SELECT state FROM rcs_core.manual_takeovers WHERE takeover_id=$1`, takeoverID),
		vehicle: h.scalar(`SELECT COALESCE(assigned_task_id,'') FROM rcs_core.vehicles
			WHERE vehicle_id='V-A'`),
		wmsState: h.scalar(`SELECT COALESCE(wms_state,'') FROM rcs_core.tasks WHERE task_id=$1`,
			taskID),
		dispose: h.scalar(`SELECT COALESCE(resume_disposition,'') FROM rcs_core.tasks
			WHERE task_id=$1`, taskID),
		reservations: h.count(`SELECT count(*) FROM rcs_core.resource_reservations
			WHERE site_id=$1 AND task_id=$2 AND state='RESERVED'`, freezeSite, taskID),
		outbox: h.count(`SELECT count(*) FROM rcs_core.outbox
			WHERE site_id=$1 AND payload->>'taskId'=$2`, freezeSite, taskID),
		okAudits: h.count(`SELECT count(*) FROM rcs_core.audit_log
			WHERE site_id=$1 AND action=$2 AND result='ok'`, freezeSite, recoverAction),
	}
}

// assertUnchanged 断言失败提交后业务状态零写。
func (h *recoverHarness) assertUnchanged(before recoverState, taskID, takeoverID string) {
	h.t.Helper()
	after := h.snapshot(taskID, takeoverID)
	if after.taskState != before.taskState || after.taskVersion != before.taskVersion ||
		after.takeoverState != before.takeoverState ||
		after.vehicle != before.vehicle || after.wmsState != before.wmsState ||
		after.dispose != before.dispose || after.reservations != before.reservations ||
		after.outbox != before.outbox || after.okAudits != before.okAudits {
		h.t.Fatalf("拒绝提交必须零写：before=%+v after=%+v", before, after)
	}
}

// TestN04ForcedRecoveryFullChain 强制恢复完整链路 + 残留清理 + 审计字段。
func TestN04ForcedRecoveryFullChain(t *testing.T) {
	h := newRecoverHarness(t)
	taskID, takeoverID := h.prepareForcedAcknowledged("T-RECOVER")
	// 工单位置与货物快照故意与现场不符：强制路径应降级而不是拒绝。
	h.sql(`UPDATE rcs_core.manual_takeovers SET position_node='N-NOT-IN-GRAPH', cargo_id='C-9'
		WHERE takeover_id=$1`, takeoverID)
	// 残留：waiter 边（清）、blocker 边（留）、非实占占用观测（清）、实占占用（留）。
	h.sql(`INSERT INTO rcs_core.wait_edges
		(edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_task_id)
		VALUES ('we-waiter',$1,'D1',$2,'road-1','T-OTHER')`, freezeSite, taskID)
	h.sql(`INSERT INTO rcs_core.wait_edges
		(edge_id, site_id, domain_id, waiter_task_id, resource_id, blocker_task_id)
		VALUES ('we-blocker',$1,'D1','T-OTHER','road-1',$2)`, freezeSite, taskID)
	h.sql(`INSERT INTO rcs_core.device_occupancy
		(site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
		VALUES ($1,'road-1','door-1','clear',1,now())`, freezeSite)
	// door-1：已授出预约 + 已确认实占，恢复必须保留（不得判空闲）。
	h.sql(`INSERT INTO rcs_core.resource_authorizations
		(site_id, physical_resource_id, authorization_version, state, reserved_by,
		 capacity_unit, conflict_group_id)
		VALUES ($1,'door-1',1,'RELEASED',$2,1,'cg-door')
		ON CONFLICT (site_id, physical_resource_id) DO UPDATE
		SET state='RELEASED', reserved_by=EXCLUDED.reserved_by`, freezeSite, taskID)
	h.sql(`INSERT INTO rcs_core.resource_reservations
		(reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		 task_id, vehicle_id, window_start, window_end, wait_point_id, state,
		 authorization_version)
		VALUES ('res-door',$1,'D1','door-1','cg-door',$2,'V-A',
		        now()-interval '1 minute',now()+interval '10 minutes','WP-1','ENTER_GRANTED',1)`,
		freezeSite, taskID)
	h.sql(`INSERT INTO rcs_core.device_occupancy
		(site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
		VALUES ($1,'door-1','door-2','occupied',1,now())`, freezeSite)

	priorityBefore := h.scalar(
		`SELECT priority_class::text || '|' || created_at::text FROM rcs_core.tasks WHERE task_id=$1`,
		taskID)
	wmsBefore := h.scalar(`SELECT COALESCE(wms_state,'') FROM rcs_core.tasks WHERE task_id=$1`,
		taskID)
	versionBefore := h.scalar(`SELECT task_version::text FROM rcs_core.tasks WHERE task_id=$1`,
		taskID)
	curReservations := activeReservationsOn(t, h.url, "road-1")
	curDoor := activeReservationsOn(t, h.url, "door-1")
	outboxBefore := h.count(`SELECT count(*) FROM rcs_core.outbox
		WHERE site_id=$1 AND payload->>'taskId'=$2`, freezeSite, taskID)
	releasable := h.count(`SELECT count(*) FROM rcs_core.resource_reservations
		WHERE site_id=$1 AND task_id=$2 AND state='RESERVED' AND entered_at IS NULL
		  AND hold_state <> 'CARGO_HELD' AND cargo_transfer_id IS NULL`, freezeSite, taskID)

	token := h.issueRecoverToken(taskID, "bob")
	view := h.mustRecover(taskID, takeoverID, token,
		"现场已清障并人工确认车辆可安全移动", []string{"photo-7781"})

	// 1. 工单收尾与任务落点：SETTLED、READY、清车辆绑定、优先级与队列时间不变。
	if view.GetState() != "SETTLED" || view.GetKind() != "FORCED" {
		t.Fatalf("强制恢复后工单应为 FORCED/SETTLED: %+v", view)
	}
	if got := h.scalar(`SELECT state::text FROM rcs_core.tasks WHERE task_id=$1`, taskID); got != "3" {
		t.Fatalf("恢复后任务应回 READY(3)，实际 %s", got)
	}
	if got := h.scalar(`SELECT COALESCE(resume_disposition,'') FROM rcs_core.tasks WHERE task_id=$1`,
		taskID); got != "REDISPATCH" {
		t.Fatalf("恢复落点应为 REDISPATCH，实际 %q", got)
	}
	if got := h.scalar(`SELECT COALESCE(assigned_task_id,'') FROM rcs_core.vehicles
		WHERE vehicle_id='V-A'`); got != "" {
		t.Fatalf("恢复后不得保留车辆绑定，实际 %q", got)
	}
	if got := h.scalar(`SELECT priority_class::text || '|' || created_at::text
		FROM rcs_core.tasks WHERE task_id=$1`, taskID); got != priorityBefore {
		t.Fatalf("恢复不得改优先级或队列时间：before=%s after=%s", priorityBefore, got)
	}
	if got := h.scalar(`SELECT COALESCE(wms_state,'') FROM rcs_core.tasks WHERE task_id=$1`,
		taskID); got != wmsBefore {
		t.Fatalf("恢复不回传 WMS，wms_state 必须不变：before=%s after=%s", wmsBefore, got)
	}
	if got := h.scalar(`SELECT task_version::text FROM rcs_core.tasks WHERE task_id=$1`,
		taskID); got == versionBefore {
		t.Fatalf("恢复应推进任务版本（%s → %s）", versionBefore, got)
	}
	if n := h.count(`SELECT count(*) FROM rcs_core.outbox
		WHERE site_id=$1 AND payload->>'taskId'=$2`, freezeSite, taskID); n != outboxBefore {
		t.Fatalf("恢复不得写 Outbox（任务事件 %d → %d）", outboxBefore, n)
	}
	if h.frozenInSnapshot(taskID) {
		t.Fatal("SETTLED 后不应再处于冻结中")
	}
	// 2. 残留清理：未进入预约释放、waiter 边删除、非实占观测删除；实占保留。
	if got := activeReservationsOn(t, h.url, "road-1"); got != curReservations-1 {
		t.Fatalf("未进入预约应释放（%d → %d），实际 %d", curReservations, curReservations-1, got)
	}
	if got := activeReservationsOn(t, h.url, "door-1"); got != curDoor {
		t.Fatalf("已授出预约必须保留：before=%d after=%d", curDoor, got)
	}
	if n := h.count(`SELECT count(*) FROM rcs_core.wait_edges
		WHERE site_id=$1 AND waiter_task_id=$2`, freezeSite, taskID); n != 0 {
		t.Fatalf("以该任务为 waiter 的等待边应清空，实际 %d", n)
	}
	if n := h.count(`SELECT count(*) FROM rcs_core.wait_edges
		WHERE site_id=$1 AND blocker_task_id=$2`, freezeSite, taskID); n != 1 {
		t.Fatalf("以该任务为 blocker 的等待边必须保留，实际 %d", n)
	}
	if n := h.count(`SELECT count(*) FROM rcs_core.device_occupancy
		WHERE site_id=$1 AND physical_resource_id='road-1'`, freezeSite); n != 0 {
		t.Fatalf("非实占占用观测应清理，实际 %d", n)
	}
	if n := h.count(`SELECT count(*) FROM rcs_core.device_occupancy
		WHERE site_id=$1 AND physical_resource_id='door-1' AND occupancy='occupied'`,
		freezeSite); n != 1 {
		t.Fatalf("已确认实占占用必须保留，实际 %d", n)
	}
	// 3. 审计：裸 ID 对象键 + objectType、令牌事实、冻结区间与残留计数。
	result, objectKey, detail := h.auditRow(recoverAction)
	if result != "ok" || objectKey != takeoverID {
		t.Fatalf("恢复审计应 ok 且对象键为裸工单 ID：result=%s objectKey=%s", result, objectKey)
	}
	if detail["objectType"] != "TAKEOVER" {
		t.Fatalf("审计应以 objectType 区分对象类型: %+v", detail)
	}
	if detail["stateBefore"] != "ACKNOWLEDGED" || detail["stateAfter"] != "SETTLED" {
		t.Fatalf("工单状态迁移不符: %+v", detail)
	}
	if detail["taskStateAfter"] != "TASK_READY" {
		t.Fatalf("任务落点应为 TASK_READY: %+v", detail)
	}
	if detail["dualConfirmIssuer"] != "bob" {
		t.Fatalf("应记录令牌签发人 bob: %+v", detail)
	}
	for _, key := range []string{"dualConfirmIssuedAt", "dualConfirmExpiresAt",
		"dualConfirmAttempts", "freezeFrom", "freezeTo"} {
		if detail[key] == nil {
			t.Fatalf("审计缺少 %s: %+v", key, detail)
		}
	}
	if detail["freezeEndReason"] != "SETTLED" {
		t.Fatalf("窗口内恢复应记 freezeEndReason=SETTLED: %+v", detail)
	}
	if detail["forceNote"] != "现场已清障并人工确认车辆可安全移动" {
		t.Fatalf("审计应记录 forceNote: %+v", detail["forceNote"])
	}
	refs, ok := detail["evidenceRefs"].([]any)
	if !ok || len(refs) != 1 || refs[0] != "photo-7781" {
		t.Fatalf("审计应记录 evidenceRefs: %+v", detail["evidenceRefs"])
	}
	degraded, ok := detail["degradedChecks"].([]any)
	if !ok || len(degraded) != 2 {
		t.Fatalf("位置与载货不一致应降级两项: %+v", detail["degradedChecks"])
	}
	residue, ok := detail["clearedResidue"].(map[string]any)
	if !ok {
		t.Fatalf("审计应记录 clearedResidue: %+v", detail["clearedResidue"])
	}
	if residue["reservations"] != float64(releasable) || residue["waitEdges"] != float64(1) ||
		residue["occupancy"] != float64(1) {
		t.Fatalf("残留清理计数不符（可释放预约 %d）: %+v", releasable, residue)
	}
	if auth, ok := residue["authorizations"].(float64); !ok || auth < 1 {
		t.Fatalf("应记录被收敛的父授权段数: %+v", residue)
	}
	// 4. 幂等：同 operationId 重放返回同一工单，不重复清理与审计。
	again, err := h.store.RecoverTakeover(context.Background(), core.TakeoverRecoverInput{
		SiteID: freezeSite, TakeoverID: takeoverID, PrincipalID: "alice",
		RequestID: "req-replay", OperationID: "op-recover-" + takeoverID,
		ForceNote: "重复提交", ConfirmationToken: "cfm-replay",
	})
	if err != nil {
		t.Fatalf("同 operationId 重放应返回既有结果: %v", err)
	}
	if again.GetState() != "SETTLED" {
		t.Fatalf("重放应返回 SETTLED 工单: %+v", again)
	}
	if n := h.count(`SELECT count(*) FROM rcs_core.audit_log
		WHERE site_id=$1 AND action=$2 AND result='ok'`, freezeSite, recoverAction); n != 1 {
		t.Fatalf("重放不得重复写恢复审计，实际 %d 条", n)
	}
}

// TestN04ForcedRecoveryDualConfirmFourthClass 第四类双人确认：缺令牌/同人/过期/错目标
// 全部零写，第二操作者令牌才放行。
func TestN04ForcedRecoveryDualConfirmFourthClass(t *testing.T) {
	h := newRecoverHarness(t)
	taskID, takeoverID := h.prepareForcedAcknowledged("T-DUAL")
	note := "现场清障完成可安全恢复"
	before := h.snapshot(taskID, takeoverID)

	// 缺令牌。
	if _, err := h.recover(taskID, takeoverID, "", note, nil); refuseCode(err) !=
		"DUAL_CONFIRMATION_REQUIRED" {
		t.Fatalf("缺令牌应 DUAL_CONFIRMATION_REQUIRED，实际 %v", err)
	}
	h.assertUnchanged(before, taskID, takeoverID)

	// 同人提交：签发人 = 提交人。
	self := h.issueRecoverToken(taskID, "alice")
	if _, err := h.recover(taskID, takeoverID, self, note, nil); refuseCode(err) !=
		"DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("同人提交应 DUAL_CONFIRMATION_INVALID，实际 %v", err)
	}
	h.assertUnchanged(before, taskID, takeoverID)
	// 失败提交不得消费令牌（事务回滚后仍可用）。
	if used := h.count(`SELECT count(*) FROM rcs_core.console_confirmation_tokens
		WHERE site_id=$1 AND action=$2 AND target_id=$3 AND used_at IS NOT NULL`,
		freezeSite, recoverAction, taskID); used != 0 {
		t.Fatalf("失败提交不得消费令牌，实际已用 %d 条", used)
	}

	// 过期令牌：直接写入一条已过期的「动作 + 目标」令牌。
	h.sql(`INSERT INTO rcs_core.console_confirmation_tokens
		(token_id, site_id, principal_id, jti, expires_at, action, target_kind, target_id)
		VALUES (encode(sha256($1::bytea),'hex'),$2,'bob','jti-recover-exp',
		        now()-interval '1 minute',$3,'TASK',$4)`,
		"cfm-recover-expired", freezeSite, recoverAction, taskID)
	if _, err := h.recover(taskID, takeoverID, "cfm-recover-expired", note, nil); refuseCode(err) !=
		"DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("过期令牌应 DUAL_CONFIRMATION_INVALID，实际 %v", err)
	}
	h.assertUnchanged(before, taskID, takeoverID)

	// 错目标：令牌绑定的是另一任务。
	otherTask := submitTaskAt(t, h.store, freezeSite, "T-DUAL-OTHER", "STA")
	otherToken := h.issueRecoverToken(otherTask, "bob")
	if _, err := h.recover(taskID, takeoverID, otherToken, note, nil); refuseCode(err) !=
		"DUAL_CONFIRMATION_INVALID" {
		t.Fatalf("错目标令牌应 DUAL_CONFIRMATION_INVALID，实际 %v", err)
	}
	h.assertUnchanged(before, taskID, takeoverID)

	// 正常双人：bob 签发、alice 提交。
	token := h.issueRecoverToken(taskID, "bob")
	view := h.mustRecover(taskID, takeoverID, token, note, nil)
	if view.GetState() != "SETTLED" {
		t.Fatalf("合法双人确认后应 SETTLED: %+v", view)
	}
}

// TestN04ForcedRecoveryGuards 六项触发条件与 1–6 项校验的稳定拒绝码。
func TestN04ForcedRecoveryGuards(t *testing.T) {
	note := "现场清障完成可安全恢复"
	cases := []struct {
		name   string
		build  func(h *recoverHarness) (string, string)
		mutate func(h *recoverHarness, taskID, takeoverID string)
		token  func(h *recoverHarness, taskID string) string
		want   string
	}{
		{
			name: "ASSIST 不适用强制恢复",
			build: func(h *recoverHarness) (string, string) {
				taskID := submitTaskAt(t, h.store, freezeSite, "T-G-ASSIST", "STA")
				view := h.createTakeover(taskID, false, "op-g-assist")
				h.confirm(view.GetTakeoverId(), "op-g-assist-confirm")
				return taskID, view.GetTakeoverId()
			},
			want: "FORCED_RECOVERY_NOT_APPLICABLE",
		},
		{
			name: "工单未现场确认",
			build: func(h *recoverHarness) (string, string) {
				taskID := submitTaskAt(t, h.store, freezeSite, "T-G-PENDING", "STA")
				view := h.createTakeover(taskID, true, "op-g-pending")
				return taskID, view.GetTakeoverId()
			},
			want: "TAKEOVER_NOT_ACKNOWLEDGED",
		},
		{
			name: "在途未决命令",
			build: func(h *recoverHarness) (string, string) {
				return h.prepareForcedAcknowledged("T-G-INFLIGHT")
			},
			mutate: func(h *recoverHarness, taskID, takeoverID string) {
				h.sql(`INSERT INTO rcs_core.send_attempts
					(attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
					 task_id, protocol_ref, disposition, sent_at)
					VALUES ('at-g-inflight',$1,'V-A',1,'CMD-G',1,$2,'{}'::jsonb,'attempted',now())`,
					freezeSite, taskID)
			},
			want: "FREEZE_INFLIGHT_PENDING",
		},
		{
			name: "预约超窗需重新授权",
			build: func(h *recoverHarness) (string, string) {
				return h.prepareForcedAcknowledged("T-G-EXPIRED")
			},
			mutate: func(h *recoverHarness, taskID, takeoverID string) {
				h.sql(`UPDATE rcs_core.resource_reservations
					SET window_end=now()-interval '1 minute'
					WHERE site_id=$1 AND task_id=$2 AND state='RESERVED'`, freezeSite, taskID)
			},
			want: "AUTHORIZATION_EXPIRED",
		},
		{
			name: "目标资源被他人实占",
			build: func(h *recoverHarness) (string, string) {
				return h.prepareForcedAcknowledged("T-G-PROTECTED")
			},
			mutate: func(h *recoverHarness, taskID, takeoverID string) {
				h.sql(`UPDATE rcs_core.resource_authorizations
					SET state='OCCUPIED', reserved_by='other-task'
					WHERE site_id=$1 AND physical_resource_id='road-1'`, freezeSite)
			},
			want: "RESOURCE_PROTECTED",
		},
		{
			name: "任务版本冲突",
			build: func(h *recoverHarness) (string, string) {
				return h.prepareForcedAcknowledged("T-G-VERSION")
			},
			mutate: func(h *recoverHarness, taskID, takeoverID string) {
				// 版本冲突由下面单独传 expectedTaskVersion 覆盖，这里只保留前置。
			},
			want: "TASK_VERSION_CONFLICT",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newRecoverHarness(t)
			taskID, takeoverID := c.build(h)
			if c.mutate != nil {
				c.mutate(h, taskID, takeoverID)
			}
			before := h.snapshot(taskID, takeoverID)
			token := c.token
			if token == nil {
				token = func(h *recoverHarness, taskID string) string {
					return h.issueRecoverToken(taskID, "bob")
				}
			}
			in := core.TakeoverRecoverInput{
				SiteID: freezeSite, TakeoverID: takeoverID, PrincipalID: "alice",
				RequestID: "req-guard", OperationID: "op-guard-" + c.name,
				ForceNote: note, ConfirmationToken: token(h, taskID),
			}
			if c.want == "TASK_VERSION_CONFLICT" {
				wrong := uint64(99)
				in.ExpectedTaskVersion = &wrong
			}
			if _, err := h.store.RecoverTakeover(context.Background(), in); refuseCode(err) != c.want {
				t.Fatalf("期望拒绝码 %s，实际 %v", c.want, err)
			}
			h.assertUnchanged(before, taskID, takeoverID)
		})
	}

	t.Run("备注过短", func(t *testing.T) {
		h := newRecoverHarness(t)
		taskID, takeoverID := h.prepareForcedAcknowledged("T-G-NOTE")
		before := h.snapshot(taskID, takeoverID)
		if _, err := h.recover(taskID, takeoverID, h.issueRecoverToken(taskID, "bob"),
			"太短", nil); refuseCode(err) != "FORCE_NOTE_REQUIRED" {
			t.Fatalf("备注过短应 FORCE_NOTE_REQUIRED，实际 %v", err)
		}
		h.assertUnchanged(before, taskID, takeoverID)
	})

	t.Run("站点开关关闭", func(t *testing.T) {
		h := newRecoverHarness(t)
		taskID, takeoverID := h.prepareForcedAcknowledged("T-G-OFF")
		h.store.SetForcedRecoveryEnabled(false)
		if _, err := h.recover(taskID, takeoverID, h.issueRecoverToken(taskID, "bob"),
			note, nil); refuseCode(err) != "FORCED_RECOVERY_DISABLED" {
			t.Fatalf("开关关闭应 FORCED_RECOVERY_DISABLED，实际 %v", err)
		}
	})

	t.Run("站点未就绪", func(t *testing.T) {
		h := newRecoverHarness(t)
		taskID, takeoverID := h.prepareForcedAcknowledged("T-G-SITE")
		h.sql(`INSERT INTO rcs_core.site_production_states
			(site_id, mode, protection_level, reason) VALUES ($1,'WRITE_PAUSED','PAUSED','test')`,
			freezeSite)
		before := h.snapshot(taskID, takeoverID)
		if _, err := h.recover(taskID, takeoverID, h.issueRecoverToken(taskID, "bob"),
			note, nil); refuseCode(err) != "SITE_NOT_READY" {
			t.Fatalf("站点未就绪应 SITE_NOT_READY，实际 %v", err)
		}
		h.assertUnchanged(before, taskID, takeoverID)
	})

	t.Run("缺少动作授权", func(t *testing.T) {
		h := newRecoverHarness(t)
		taskID, takeoverID := h.prepareForcedAcknowledged("T-G-GRANT")
		h.sql(`DELETE FROM rcs_core.console_grants
			WHERE site_id=$1 AND principal_id='alice' AND action=$2`, freezeSite, recoverAction)
		before := h.snapshot(taskID, takeoverID)
		_, err := h.recover(taskID, takeoverID, h.issueRecoverToken(taskID, "bob"), note, nil)
		if err == nil || status.Code(err).String() != "PermissionDenied" {
			t.Fatalf("缺少动作授权应 PermissionDenied，实际 %v", err)
		}
		h.assertUnchanged(before, taskID, takeoverID)
	})
}

// TestN04ForcedRecoveryRouteHTTP 控制台写路由：第四类令牌签发 + 强制恢复 HTTP 入口。
func TestN04ForcedRecoveryRouteHTTP(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "alice", "takeover.create", "takeover.confirm", recoverAction)
	h.grant(t, "bob", "takeover.create", recoverAction)
	h.seedTask(t, "K-REC", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedVehicle(t, "V-rec", "K-REC", 2)

	createToken := h.issueToken(t, "bob-token", "takeover.create", "TASK", "K-REC")
	rec := h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-http-create","taskId":"K-REC","forced":true,
		  "confirmationToken":"`+createToken+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("强制接管创建应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var created rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	takeoverID := created.GetTakeover().GetTakeoverId()
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/takeovers/"+takeoverID+"/confirm", `{"operationId":"op-http-confirm"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("现场确认应 200，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 第四类动作码可签发令牌（此前只放行三类）。
	token := h.issueToken(t, "bob-token", recoverAction, "TASK", "K-REC")
	// 禁止字段（客户端不得声明现场事实或强制绕过）。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/takeovers/"+takeoverID+"/recover",
		`{"operationId":"op-http-forbidden","forceNote":"现场清障完成可安全恢复","override":true}`)
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "PAYLOAD_OVERRIDE_FORBIDDEN" {
		t.Fatalf("禁止字段应 400/PAYLOAD_OVERRIDE_FORBIDDEN，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 备注过短：稳定拒绝，工单保持 ACKNOWLEDGED。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/takeovers/"+takeoverID+"/recover",
		`{"operationId":"op-http-short","forceNote":"太短","confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "FORCE_NOTE_REQUIRED" {
		t.Fatalf("备注过短应 409/FORCE_NOTE_REQUIRED，实际 %d %s", rec.Code, rec.Body.String())
	}
	if got := h.scalar(t, `SELECT state FROM rcs_core.manual_takeovers WHERE takeover_id=$1`,
		takeoverID); got != "ACKNOWLEDGED" {
		t.Fatalf("拒绝后工单应保持 ACKNOWLEDGED，实际 %s", got)
	}
	// 正常提交：200、工单 SETTLED、任务回 READY。
	rec = h.request(t, http.MethodPost, "alice-token",
		"/console/takeovers/"+takeoverID+"/recover",
		`{"operationId":"op-http-recover","forceNote":"现场清障完成可安全恢复",
		  "evidenceRefs":["photo-1"],"confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("强制恢复应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var recovered rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &recovered); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if recovered.GetTakeover().GetState() != "SETTLED" || recovered.GetTaskId() != "K-REC" {
		t.Fatalf("恢复响应应为 SETTLED 且带任务: %+v", recovered.GetTakeover())
	}
	if got := h.scalar(t, `SELECT state::text FROM rcs_core.tasks WHERE task_id='K-REC'`); got != "3" {
		t.Fatalf("恢复后任务应回 READY(3)，实际 %s", got)
	}
	if n := h.count(t, `SELECT count(*) FROM rcs_core.vehicles
		WHERE vehicle_id='V-rec' AND assigned_task_id IS NOT NULL`); n != 0 {
		t.Fatal("恢复后车辆绑定应清除")
	}
}
