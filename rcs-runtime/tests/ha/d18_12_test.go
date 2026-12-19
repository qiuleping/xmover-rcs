package hatest

// D18-12（A15）关键事务提交后、响应前杀进程：任务与回执恰好一次。
//
// 复现方式：首次受理提交成功后丢弃响应（等价「提交完成、响应未达」），调用方按原
// 业务键重试；随后模拟新主接管把共享库时间线推进一代，旧主（门禁运行时仍持旧代次）
// 的再次提交必须被事务内站点代次栅栏拒绝，且新主按原键重试仍是同一条任务与回执。
// 判定依据：20 §3.4（提交事务栅栏）、§8.4（响应丢失/重复提交）。
//
// 说明：进程级 kill 需要真实多进程与启动恢复，属 tests/e2e 与现场演练；本用例在
// 单进程内用「丢弃响应 + 原键重试 + 晋升代次」复现同一判定证据，不伪造业务结果。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// activateWithEpochFence 在常规接管之后让门禁运行时确认权威代次（与生产入口
// Bootstrap 一致），再把生产状态推进到 ACTIVE_SYNC 供受理使用。
func activateWithEpochFence(t *testing.T, h *harness) {
	t.Helper()
	h.activate(t)
	ctx := context.Background()
	if _, err := h.guard.Bootstrap(ctx, ""); err != nil {
		t.Fatalf("门禁运行时启动接管失败: %v", err)
	}
	epoch, ok := h.guard.CurrentEpoch()
	if !ok || epoch != 1 {
		t.Fatalf("门禁运行时权威代次应为 1，实际 %d ok=%v", epoch, ok)
	}
	lease, found, err := h.store.GetProductionLease(ctx, h.siteID)
	if err != nil || !found {
		t.Fatalf("读取生产租约失败: found=%v err=%v", found, err)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: h.siteID, Mode: ha.ModeActiveSync, ProtectionLevel: ha.ProtectionAsyncWAL,
		Reason: "栅栏用例恢复生产", Actor: "test", LeaseToken: lease.LeaseToken,
	}); err != nil {
		t.Fatalf("恢复 ACTIVE_SYNC 失败: %v", err)
	}
}

// TestD18_12CommitResponseLost 验证响应丢失重试与接管晋升后的恰好一次语义。
func TestD18_12CommitResponseLost(t *testing.T) {
	// 站点名按次唯一：栅栏拒绝台账有 30 秒进程内去重，重复运行（-count>1）
	// 复用站点名会让第二次的台账断言被去重吞掉。
	siteID := fmt.Sprintf("site-d18-12-%d", time.Now().UnixNano())
	h := newHarness(t, siteID, "boot-a")
	activateWithEpochFence(t, h)
	ctx := context.Background()
	ep := epoch(1)
	const externalID = "T-D18-12"

	// 注入 1：首次受理提交成功；模拟响应在返回途中丢失（测试直接丢弃回复）。
	first, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: h.reqCtx("req-d18-12-a", ep), Task: taskSpec(externalID),
	})
	if err != nil {
		t.Fatalf("首次受理应成功: %v", err)
	}
	if first.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("首次受理处置应为 CREATED，实际 %s", first.GetDisposition())
	}
	taskID := first.GetTask().GetTaskId()
	version := first.GetTask().GetTaskVersion()

	// 调用方凭原业务键与请求重试：REPLAYED，任务版本与回执不新增。
	replay, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: h.reqCtx("req-d18-12-a", ep), Task: taskSpec(externalID),
	})
	if err != nil {
		t.Fatalf("响应丢失后重试应成功: %v", err)
	}
	if replay.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED {
		t.Fatalf("同键重试应 REPLAYED，实际 %s", replay.GetDisposition())
	}
	if replay.GetTask().GetTaskId() != taskID || replay.GetTask().GetTaskVersion() != version {
		t.Fatalf("重试必须返回同一任务与版本：id=%s/%s version=%d/%d",
			taskID, replay.GetTask().GetTaskId(), version, replay.GetTask().GetTaskVersion())
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.tasks WHERE site_id=$1 AND external_task_id=$2`,
		h.siteID, externalID); n != 1 {
		t.Fatalf("外部任务键应只有 1 行，实际 %d", n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1`, taskID); n != 1 {
		t.Fatalf("任务应只有 1 行，实际 %d", n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE task_id=$1`, taskID); n != 1 {
		t.Fatalf("回执 Outbox 应只有 1 条，实际 %d", n)
	}

	// 注入 2：新主接管，在共享库按新时间线分配下一代次；旧主 guard 仍持代次 1。
	ev, err := h.store.ReadPGEpochEvidence(ctx, "")
	if err != nil {
		t.Fatalf("读取 PG 代次证据失败: %v", err)
	}
	promoted, err := h.store.EnsureSiteEpoch(ctx, h.siteID, core.EpochEvidence{
		SystemIdentifier: ev.SystemIdentifier, TimelineID: ev.TimelineID + 1,
	})
	if err != nil {
		t.Fatalf("新主分配代次失败: %v", err)
	}
	if promoted.Epoch != 2 {
		t.Fatalf("晋升后代次应为 2，实际 %d", promoted.Epoch)
	}
	if got, ok := h.guard.CurrentEpoch(); !ok || got != 1 {
		t.Fatalf("旧主权威代次应保持 1，实际 %d ok=%v", got, ok)
	}

	// 期望 1：旧主提交在事务内被栅栏拒绝，零业务写入，拒绝台账留痕。
	now := time.Now().UTC()
	_, err = h.store.CommitFirstSegment(ctx, &core.CommitIntent{
		SiteID: h.siteID, DomainID: "dom-d18-12", TaskID: taskID,
		VehicleID: "AGV-D18-12",
		Grants: []core.SegmentGrant{{
			ResourceID: "R-D18-12", ConflictGroupID: "cg-d18-12",
			WaitPointID: "WP-D18-12", WaitPointCapacity: 1, CapacityUnit: 1,
			WindowStart: now, WindowEnd: now.Add(30 * time.Second), ExpectedCapacity: 1,
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("旧主提交应被事务内栅栏拒绝 STALE_EPOCH，实际 %v", err)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.resource_reservations WHERE task_id=$1`, taskID); n != 0 {
		t.Fatalf("栅栏拒绝不得写预约，实际 %d", n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events
		 WHERE site_id=$1 AND operation='dispatch.commit' AND decision='deny'`,
		h.siteID); n == 0 {
		t.Fatal("栅栏拒绝应补写 dispatch.commit 拒绝台账")
	}

	// 期望 2：旧主入口重试（代次 1）STALE_EPOCH，且不新增任何业务行。
	if err := h.submit(t, externalID, ep); err == nil ||
		!strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("旧主入口重试应 STALE_EPOCH，实际 %v", err)
	}
	// 期望 3：新主入口按原业务键重试（代次 2）返回 REPLAYED，仍是同一条任务与回执。
	// 新主接管后由运维按代次 2 重新批准双门禁（旧代次门禁不得复用）。
	h.writeGates(t, 2)
	newEpoch := epoch(2)
	cross, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: h.reqCtx("req-d18-12-new-master", newEpoch), Task: taskSpec(externalID),
	})
	if err != nil {
		t.Fatalf("新主按原键重试应成功: %v", err)
	}
	if cross.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED {
		t.Fatalf("新主重试应 REPLAYED，实际 %s", cross.GetDisposition())
	}
	if cross.GetTask().GetTaskId() != taskID ||
		cross.GetTask().GetTaskVersion() != version {
		t.Fatalf("新主重试必须返回同一任务与版本：id=%s version=%d",
			cross.GetTask().GetTaskId(), cross.GetTask().GetTaskVersion())
	}
	// 恰好一次：接管与重试后任务、外部键、回执仍各 1 条。
	for _, q := range []struct {
		name string
		sql  string
		args []any
	}{
		{"外部任务键", `SELECT count(*) FROM rcs_core.tasks
			WHERE site_id=$1 AND external_task_id=$2`, []any{h.siteID, externalID}},
		{"任务", `SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1`, []any{taskID}},
		{"回执", `SELECT count(*) FROM rcs_core.outbox WHERE task_id=$1`, []any{taskID}},
	} {
		if n := h.scalarInt(t, q.sql, q.args...); n != 1 {
			t.Fatalf("%s应只有 1 条，实际 %d", q.name, n)
		}
	}
	if got := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1`, taskID); uint64(got) != version {
		t.Fatalf("任务版本不得因重试推进：got=%d want=%d", got, version)
	}
	// 代次不因重启/重放推进：当前仍为 2，仅两条 timeline 记录。
	if cur, has, err := h.store.CurrentSiteEpoch(ctx, h.siteID); err != nil || !has || cur != 2 {
		t.Fatalf("当前代次应保持 2，实际 %d has=%v err=%v", cur, has, err)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.site_epoch WHERE site_id=$1`, h.siteID); n != 2 {
		t.Fatalf("代次记录应只有两条 timeline，实际 %d", n)
	}
}
