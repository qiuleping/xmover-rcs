package integration

// N04 接管冻结门禁（第一批）集成用例：真库 + 真迁移 + 真调度器。
//
// 覆盖 04机器人与设施接入.md §4.1／§4.3／§4.4／§4.6：
//   - `FORCED` 建单即冻结整任务派发：调度快照跳过该任务、不再派新段；
//   - 在途不取消：工单创建不改任务状态、不释放已授出占用、不写 pending_control；
//   - 现场确认即解冻并恢复派发（§4.3 解冻表第一行，审计 freezeEndReason=CONFIRMED）；
//   - 超时兜底自动解冻（工单仍 PENDING，审计 freezeEndReason=TIMEOUT，只记一次）；
//   - `ASSIST` 不冻结；
//   - 冻结与解冻不改优先级、不改任务 created_at（§4.4 第 4 条：不插队不降级）；
//   - 审计补 dualConfirmIssuedAt／dualConfirmExpiresAt／dualConfirmAttempts 等字段。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

const freezeSite = "site-freeze"

// takeoverCreateAction 是接管建单的动作码（与 core 内部细码一致）。
const takeoverCreateAction = "takeover.create"

// freezeHarness 是冻结门禁用例夹具：真库存储 + 调度器 + 单域单车单路段。
type freezeHarness struct {
	t     *testing.T
	store *core.Store
	sched *core.Scheduler
	url   string
}

// newFreezeHarness 建库、开在途控制开关，并准备 D1 域、V-A 车辆与 N-A→STA 路段。
func newFreezeHarness(t *testing.T) *freezeHarness {
	t.Helper()
	store, sched, url := startScheduler(t, freezeSite)
	h := &freezeHarness{t: t, store: store, sched: sched, url: url}
	store.SetControlMode(core.ControlModeEnforce)
	seedDomain(t, url, freezeSite, "D1")
	seedVehicle(t, url, freezeSite, "V-A", "D1", "agv")
	seedGraphEdge(t, url, freezeSite, "E-1", "N-A", "STA", 30, "road-1", "cg-1", "WP-1", 1)
	seedResourceAuth(t, url, freezeSite, "road-1", 1, "cg-1")
	reportAutoVehicle(t, store, freezeSite, "V-A", "N-A")
	h.grant("alice", "takeover.create", "takeover.confirm")
	h.grant("bob", "takeover.create")
	return h
}

// grant 登记站点级控制台动作授权（CreateTakeover/ConfirmTakeover 的权限前置）。
func (h *freezeHarness) grant(principal string, actions ...string) {
	h.t.Helper()
	conn := pgxMustConn(h.t, h.url)
	for _, action := range actions {
		if _, err := conn.Exec(context.Background(),
			`INSERT INTO rcs_core.console_grants
			 (grant_id, site_id, principal_id, action, granted_by)
			 VALUES ($1,$2,$3,$4,'test') ON CONFLICT DO NOTHING`,
			fmt.Sprintf("g-%s-%s", principal, action), freezeSite, principal, action); err != nil {
			h.t.Fatalf("登记控制台授权失败: %v", err)
		}
	}
}

// scalar 读取单值字符串（断言用）。
func (h *freezeHarness) scalar(query string, args ...any) string {
	h.t.Helper()
	var v string
	if err := pgxMustConn(h.t, h.url).QueryRow(context.Background(), query, args...).Scan(&v); err != nil {
		h.t.Fatalf("查询失败: %v\nSQL: %s", err, query)
	}
	return v
}

// count 读取计数。
func (h *freezeHarness) count(query string, args ...any) int {
	h.t.Helper()
	var v int
	if err := pgxMustConn(h.t, h.url).QueryRow(context.Background(), query, args...).Scan(&v); err != nil {
		h.t.Fatalf("计数查询失败: %v\nSQL: %s", err, query)
	}
	return v
}

// createTakeover 建接管工单；FORCED 形态由第二操作者 bob 签发令牌。
func (h *freezeHarness) createTakeover(taskID string, forced bool, operationID string) *rcsv1.TakeoverView {
	h.t.Helper()
	token := ""
	if forced {
		issued, err := h.store.IssueActionConfirmationToken(context.Background(), freezeSite,
			takeoverCreateAction, "TASK", taskID, "bob")
		if err != nil {
			h.t.Fatalf("签发确认令牌失败: %v", err)
		}
		token = issued
	}
	view, err := h.store.CreateTakeover(context.Background(), core.TakeoverCreateInput{
		SiteID: freezeSite, TaskID: taskID, PrincipalID: "alice",
		RequestID: "req-" + operationID, OperationID: operationID,
		Reason: "现场人工接管", Forced: forced, ConfirmationToken: token,
	})
	if err != nil {
		h.t.Fatalf("创建接管工单失败（forced=%v）: %v", forced, err)
	}
	return view
}

// confirm 现场确认（第二段）。
func (h *freezeHarness) confirm(takeoverID, operationID string) *rcsv1.TakeoverView {
	h.t.Helper()
	view, err := h.store.ConfirmTakeover(context.Background(), core.TakeoverConfirmInput{
		SiteID: freezeSite, TakeoverID: takeoverID, PrincipalID: "alice",
		RequestID: "req-" + operationID, OperationID: operationID,
		Note: "现场已确认",
	})
	if err != nil {
		h.t.Fatalf("现场确认失败: %v", err)
	}
	return view
}

// schedule 对单任务跑一轮域调度并返回该任务决策。
func (h *freezeHarness) schedule(domainID, taskID string) *core.TaskDecision {
	h.t.Helper()
	res, err := h.sched.ScheduleDomain(context.Background(), freezeSite, domainID, []string{taskID})
	if err != nil {
		h.t.Fatalf("调度失败: %v", err)
	}
	return decisionOf(h.t, res, taskID)
}

// frozenInSnapshot 返回调度快照是否把该任务标记为冻结。
func (h *freezeHarness) frozenInSnapshot(taskID string) bool {
	h.t.Helper()
	snap, err := h.store.BuildSnapshot(context.Background(), freezeSite, []string{taskID})
	if err != nil {
		h.t.Fatalf("构建调度快照失败: %v", err)
	}
	return snap.FrozenTasks[taskID]
}

// auditDetail 读取指定动作最近一条审计的 detail。
func (h *freezeHarness) auditDetail(action string) map[string]any {
	h.t.Helper()
	var raw string
	if err := pgxMustConn(h.t, h.url).QueryRow(context.Background(),
		`SELECT detail::text FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action=$2 ORDER BY audit_id DESC LIMIT 1`,
		freezeSite, action).Scan(&raw); err != nil {
		h.t.Fatalf("读取审计失败（action=%s）: %v", action, err)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		h.t.Fatalf("审计 detail 解析失败: %v\n%s", err, raw)
	}
	return detail
}

// TestN04ForcedFreezeBlocksDispatchUntilConfirm 建单即冻结整任务停派、确认后恢复派发。
func TestN04ForcedFreezeBlocksDispatchUntilConfirm(t *testing.T) {
	h := newFreezeHarness(t)
	taskID := submitTaskAt(t, h.store, freezeSite, "T-FREEZE", "STA")
	priorityBefore := h.scalar(
		`SELECT priority_class::text || '|' || created_at::text FROM rcs_core.tasks WHERE task_id=$1`, taskID)
	stateBefore := h.scalar(`SELECT state::text FROM rcs_core.tasks WHERE task_id=$1`, taskID)

	view := h.createTakeover(taskID, true, "op-freeze-create")
	if view.GetState() != "PENDING" || view.GetKind() != "FORCED" {
		t.Fatalf("强制接管应为 FORCED/PENDING: %+v", view)
	}
	// 1. 调度快照与派发门禁都按派生判定式跳过该任务（整任务停派）。
	if !h.frozenInSnapshot(taskID) {
		t.Fatal("FORCED 建单后调度快照应标记该任务冻结")
	}
	dec := h.schedule("D1", taskID)
	if dec.Status == "granted" {
		t.Fatalf("冻结期间不得派发新段: %s %s", dec.Status, dec.Reason)
	}
	if !strings.Contains(dec.Reason, "冻结") {
		t.Fatalf("拒绝原因应说明接管冻结: %s", dec.Reason)
	}
	if n := activeReservationsOn(t, h.url, "road-1"); n != 0 {
		t.Fatalf("冻结期间不得产生新预约，实际 %d", n)
	}
	// 2. 只登记不动作：任务状态与优先级/创建时间不变，不写 pending_control。
	if got := h.scalar(`SELECT state::text FROM rcs_core.tasks WHERE task_id=$1`, taskID); got != stateBefore {
		t.Fatalf("冻结不得改任务状态：before=%s after=%s", stateBefore, got)
	}
	if got := h.scalar(
		`SELECT COALESCE(pending_control,'') FROM rcs_core.tasks WHERE task_id=$1`, taskID); got != "" {
		t.Fatalf("冻结不得写 pending_control（与 task.pause 两套机制），实际 %q", got)
	}
	if after := h.scalar(
		`SELECT priority_class::text || '|' || created_at::text FROM rcs_core.tasks WHERE task_id=$1`,
		taskID); after != priorityBefore {
		t.Fatalf("冻结不得改优先级或队列时间：before=%s after=%s", priorityBefore, after)
	}
	// 3. 审计：签发与消费各一条，消费带 §4.6 的令牌与冻结字段。
	if n := h.count(`SELECT count(*) FROM rcs_core.audit_log
		WHERE site_id=$1 AND action='takeover.create' AND result='issued'`, freezeSite); n != 1 {
		t.Fatalf("令牌签发应落一条审计，实际 %d", n)
	}
	created := h.auditDetail("takeover.create")
	if created["dualConfirmIssuer"] != "bob" {
		t.Fatalf("消费审计应记录令牌签发人 bob: %+v", created)
	}
	for _, key := range []string{"dualConfirmIssuedAt", "dualConfirmExpiresAt", "dualConfirmAttempts", "freezeFrom"} {
		if created[key] == nil {
			t.Fatalf("消费审计缺少 %s: %+v", key, created)
		}
	}
	if attempts, ok := created["dualConfirmAttempts"].(float64); !ok || attempts < 1 {
		t.Fatalf("dualConfirmAttempts 应为正整数: %+v", created["dualConfirmAttempts"])
	}
	if created["freezeEndReason"] != nil {
		t.Fatalf("建单时冻结尚未结束，freezeEndReason 应为空: %+v", created["freezeEndReason"])
	}

	// 4. 现场确认即解冻并恢复派发。
	h.confirm(view.GetTakeoverId(), "op-freeze-confirm")
	if h.frozenInSnapshot(taskID) {
		t.Fatal("确认后任务不应再处于冻结中")
	}
	dec = h.schedule("D1", taskID)
	if dec.Status != "granted" {
		t.Fatalf("确认后应恢复派发: %s %s", dec.Status, dec.Reason)
	}
	if n := activeReservationsOn(t, h.url, "road-1"); n != 1 {
		t.Fatalf("恢复派发应产生 1 条预约，实际 %d", n)
	}
	confirmed := h.auditDetail("takeover.confirm")
	if confirmed["freezeEndReason"] != "CONFIRMED" {
		t.Fatalf("确认解冻应记 freezeEndReason=CONFIRMED: %+v", confirmed)
	}
	if confirmed["freezeTo"] == nil || confirmed["freezeFrom"] == nil {
		t.Fatalf("确认审计应记录冻结起止: %+v", confirmed)
	}
	if confirmed["stateBefore"] != "PENDING" || confirmed["stateAfter"] != "ACKNOWLEDGED" {
		t.Fatalf("确认审计状态迁移不符: %+v", confirmed)
	}
	if after := h.scalar(
		`SELECT priority_class::text || '|' || created_at::text FROM rcs_core.tasks WHERE task_id=$1`,
		taskID); after != priorityBefore {
		t.Fatalf("解冻不得改优先级或队列时间：before=%s after=%s", priorityBefore, after)
	}
}

// TestN04FreezeKeepsInflightAndBlocksContinuation 在途不取消：冻结不改状态、不释放占用，
// 续段规划返回不可得（新段/续段意图为 0）。
func TestN04FreezeKeepsInflightAndBlocksContinuation(t *testing.T) {
	h := newFreezeHarness(t)
	taskID := submitTaskAt(t, h.store, freezeSite, "T-INFLIGHT", "STA")
	// 先正常放行并落车辆绑定，模拟执行中任务（在途命令不取消）。
	if dec := h.schedule("D1", taskID); dec.Status != "granted" {
		t.Fatalf("前置放行失败: %s %s", dec.Status, dec.Reason)
	}
	if err := h.store.AssignTaskFromGrant(context.Background(), freezeSite, taskID, "V-A"); err != nil {
		t.Fatalf("推进任务分配失败: %v", err)
	}
	stateBefore := h.scalar(`SELECT state::text FROM rcs_core.tasks WHERE task_id=$1`, taskID)
	reservationsBefore := activeReservationsOn(t, h.url, "road-1")

	h.createTakeover(taskID, true, "op-inflight-freeze")
	if got := h.scalar(`SELECT state::text FROM rcs_core.tasks WHERE task_id=$1`, taskID); got != stateBefore {
		t.Fatalf("冻结不得改任务状态：before=%s after=%s", stateBefore, got)
	}
	if got := activeReservationsOn(t, h.url, "road-1"); got != reservationsBefore {
		t.Fatalf("冻结不得释放已授出占用：before=%d after=%d", reservationsBefore, got)
	}
	if got := h.scalar(`SELECT COALESCE(assigned_task_id,'') FROM rcs_core.vehicles WHERE vehicle_id='V-A'`); got != taskID {
		t.Fatalf("冻结不得释放车辆绑定，实际 %q", got)
	}
	// 续段规划：冻结判定先于路径规划，返回不可得（调用方保持 RUNNING、不新建命令）。
	plan, err := h.sched.PlanContinuationSegment(context.Background(), freezeSite, taskID, "V-A", "N-A", "STA")
	if err != nil {
		t.Fatalf("续段规划失败: %v", err)
	}
	if plan.Found {
		t.Fatalf("冻结期间不得规划续段: %+v", plan)
	}
	if !strings.Contains(plan.Reason, "冻结") {
		t.Fatalf("续段不可得原因应说明接管冻结: %s", plan.Reason)
	}
}

// TestN04FreezeTimeoutAutoUnfreezes 超时兜底：窗口到期自动解冻，工单仍 PENDING，
// 只落一次 TIMEOUT 审计，且不代操作者确认。
func TestN04FreezeTimeoutAutoUnfreezes(t *testing.T) {
	h := newFreezeHarness(t)
	taskID := submitTaskAt(t, h.store, freezeSite, "T-TIMEOUT", "STA")
	view := h.createTakeover(taskID, true, "op-timeout-create")
	// 把起算点回拨到窗口外，模拟 10 分钟冻结窗口到期（默认 600 s）。
	conn := pgxMustConn(t, h.url)
	if _, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.manual_takeovers
		 SET created_at = now() - interval '15 minutes', updated_at = now() - interval '15 minutes'
		 WHERE takeover_id=$1`, view.GetTakeoverId()); err != nil {
		t.Fatalf("回拨工单创建时间失败: %v", err)
	}
	if h.frozenInSnapshot(taskID) {
		t.Fatal("超过冻结窗口后不应再标记冻结")
	}
	if dec := h.schedule("D1", taskID); dec.Status != "granted" {
		t.Fatalf("超时解冻后应恢复派发: %s %s", dec.Status, dec.Reason)
	}
	// 超时只解除冻结：工单状态保持 PENDING（不代操作者确认），审计记 TIMEOUT。
	if got := h.scalar(
		`SELECT state FROM rcs_core.manual_takeovers WHERE takeover_id=$1`,
		view.GetTakeoverId()); got != "PENDING" {
		t.Fatalf("超时兜底不得自动确认工单，实际 %s", got)
	}
	n, err := h.store.MarkFreezeExpired(context.Background(), freezeSite, "core:console-worker:"+freezeSite)
	if err != nil {
		t.Fatalf("超时兜底审计失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("应处理 1 张到期工单，实际 %d", n)
	}
	timeout := h.auditDetail("takeover.freeze_timeout")
	if timeout["freezeEndReason"] != "TIMEOUT" {
		t.Fatalf("超时审计应记 freezeEndReason=TIMEOUT: %+v", timeout)
	}
	if timeout["stateBefore"] != "PENDING" || timeout["stateAfter"] != "PENDING" {
		t.Fatalf("超时兜底不改工单状态: %+v", timeout)
	}
	if timeout["freezeFrom"] == nil || timeout["freezeTo"] == nil {
		t.Fatalf("超时审计应记录冻结起止: %+v", timeout)
	}
	// 同一工单只记一次（周期清扫不产生审计噪声）。
	if again, err := h.store.MarkFreezeExpired(context.Background(), freezeSite,
		"core:console-worker:"+freezeSite); err != nil || again != 0 {
		t.Fatalf("到期审计应幂等去重: n=%d err=%v", again, err)
	}
}

// TestN04AssistTakeoverDoesNotFreeze 常规协助接管不冻结派发（§4.1 形态表）。
func TestN04AssistTakeoverDoesNotFreeze(t *testing.T) {
	h := newFreezeHarness(t)
	taskID := submitTaskAt(t, h.store, freezeSite, "T-ASSIST", "STA")
	view := h.createTakeover(taskID, false, "op-assist-create")
	if view.GetKind() != "ASSIST" || view.GetForced() {
		t.Fatalf("常规接管应为 ASSIST/非强制: %+v", view)
	}
	if h.frozenInSnapshot(taskID) {
		t.Fatal("ASSIST 不应冻结任务派发")
	}
	if dec := h.schedule("D1", taskID); dec.Status != "granted" {
		t.Fatalf("ASSIST 期间应照常派发: %s %s", dec.Status, dec.Reason)
	}
	// ASSIST 无双人确认，审计不落令牌与冻结字段。
	created := h.auditDetail("takeover.create")
	if created["dualConfirmIssuer"] != nil || created["freezeFrom"] != nil {
		t.Fatalf("ASSIST 审计不应有令牌与冻结字段: %+v", created)
	}
}
