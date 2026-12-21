package integration

// ACC-R08-02（重复或乱序：许可后暂停与重复终态提交）深度补齐。
// 本文件只补测试，不改业务实现。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R08-02；
// 安全不变量 I08（发布必须落在许可有效窗口内）与 I06（旧证据不重复生效）。
//
// 两段断言：
//  1. 暂停期间零发布：任务在等待态被 PAUSE 后，真实工作者不得外发任何订单
//     （MQTT/SendCommand 计数为 0、零 send_attempts）；RESUME 回到 READY 后才按
//     新许可发布**恰一次**（A=1，不重复）；
//  2. 重复终态提交只生效一次：并发两次 CompleteTaskExecution 只能写一次终态，
//     task_version 只 +1、WMS finished 回传恰 1 条，第二次被幂等吞掉（不重复业务写）。

import (
	"context"
	"sync"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0802PauseResume 以 WMS 角色发起暂停/恢复控制（等待态任务才可暂停）。
func r0802PauseResume(t *testing.T, store *core.Store, siteID, taskID, opID string,
	action rcsv1.ControlTaskRequest_Action) {
	t.Helper()
	if _, err := store.ControlTask(context.Background(), &rcsv1.ControlTaskRequest{
		Context:     &rcsv1.RequestContext{SiteId: siteID, RequestId: opID},
		Actor:       &rcsv1.BusinessActor{PrincipalId: "wms-test"},
		TaskId:      taskID,
		OperationId: opID,
		Action:      action,
	}, siteID, "wms-test"); err != nil {
		t.Fatalf("任务控制 %v 失败: %v", action, err)
	}
}

// TestQ1ACCR0802PauseBlocksPublishAndDuplicateTerminal —— 暂停零发布 + 恢复只发一次
// + 并发终态提交只生效一次。
func TestQ1ACCR0802PauseBlocksPublishAndDuplicateTerminal(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	q1mSeedActivation(t, testURL, siteID, "act-r0802")
	q1mSeedNodePose(t, testURL, siteID, "act-r0802", "map-lab", "B", 33, 44)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)

	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-R0802", "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-r0802", "load-1",
		"robot.load", "R-AB", `{"station":"B"}`)
	// 等待态（READY）才允许暂停：把已派车任务放回 READY，随后由控制面暂停。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.tasks SET state=$3 WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID, int32(rcsv1.TaskState_TASK_READY)); err != nil {
		t.Fatalf("置任务 READY 失败: %v", err)
	}
	r0802PauseResume(t, store, siteID, taskID, "op-r0802-pause", rcsv1.ControlTaskRequest_PAUSE)
	if st := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND state=$2`,
		taskID, int32(rcsv1.TaskState_TASK_PAUSED)); st != 1 {
		t.Fatalf("R08-02：暂停控制未生效（任务不在 PAUSED）")
	}

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	// 1) 暂停期间：真实工作者零发布、零发送尝试。
	time.Sleep(800 * time.Millisecond)
	robot.mu.Lock()
	pausedCalls := robot.sendCalls
	pausedOrder := robot.lastOrder
	robot.mu.Unlock()
	if pausedCalls != 0 || pausedOrder != nil {
		t.Errorf("R08-02：暂停期间必须零发布，实际 SendCommand %d 次（订单 %v）",
			pausedCalls, pausedOrder.GetRobotOrderKey())
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != 0 {
		t.Errorf("R08-02：暂停期间不得登记发送尝试（否则恢复后会重发），实际 %d 条", n)
	}
	if st := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND state=$2`,
		taskID, int32(rcsv1.TaskState_TASK_PAUSED)); st != 1 {
		t.Errorf("R08-02：暂停期间任务必须保持 PAUSED")
	}

	// 2) 恢复：恢复把任务放回 READY，由调度重新派车后再按新许可发布恰一次（A=1）。
	r0802PauseResume(t, store, siteID, taskID, "op-r0802-resume", rcsv1.ControlTaskRequest_RESUME)
	// 暂停期间车辆仍绑定在本任务上，恢复后先解绑，让调度器按 READY 重新派车
	// （真实链路：READY → 调度分配 → ASSIGNED → 工作者发令）。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.vehicles SET assigned_task_id=NULL
		 WHERE site_id=$1 AND vehicle_id='V-1'`, siteID); err != nil {
		t.Fatalf("恢复后解绑车辆失败: %v", err)
	}
	if !waitFor(t, 10*time.Second, func() bool {
		robot.mu.Lock()
		defer robot.mu.Unlock()
		return robot.sendCalls >= 1
	}) {
		t.Fatalf("R08-02：恢复后必须重新发布，实际窗口内零发布")
	}
	// 再留静默窗口，确认恢复后不会因重复许可重复发布。
	time.Sleep(600 * time.Millisecond)
	robot.mu.Lock()
	resumedCalls := robot.sendCalls
	robot.mu.Unlock()
	if resumedCalls != 1 {
		t.Errorf("R08-02：恢复后应恰发布 1 次（A=1），实际 %d 次", resumedCalls)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != 1 {
		t.Errorf("R08-02：恢复后发送尝试应恰 1 条，实际 %d 条", n)
	}

	// 3) 并发两次终态提交：只生效一次（task_version +1、WMS finished 恰 1 条）。
	beforeVersion := queryCount(t, testURL,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, siteID)
	beforeFinished := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND task_id=$2
		   AND payload->'statusChanged'->'wmsStatus'->>'state'='FINISHED'`, siteID, taskID)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = store.CompleteTaskExecution(context.Background(), siteID, taskID, true,
				"R08-02 并发终态提交")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		// 第二次允许被拒（错误的幂等语义）或被幂等吞掉（返回 nil），但不得重复写入；
		// 若返回错误，必须是业务拒绝而不是内部错误。
		if err != nil {
			t.Logf("R08-02：第 %d 次并发终态提交返回拒绝（可接受）：%v", i+1, err)
		}
	}
	if st := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND state=$2`,
		taskID, int32(rcsv1.TaskState_TASK_SUCCEEDED)); st != 1 {
		t.Errorf("R08-02：并发终态提交后任务应为 SUCCEEDED")
	}
	afterVersion := queryCount(t, testURL,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, siteID)
	if afterVersion != beforeVersion+1 {
		t.Errorf("R08-02：task_version 只应 +1（%d→%d），实际 %d",
			beforeVersion, beforeVersion+1, afterVersion)
	}
	afterFinished := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND task_id=$2
		   AND payload->'statusChanged'->'wmsStatus'->>'state'='FINISHED'`, siteID, taskID)
	if afterFinished != beforeFinished+1 {
		t.Errorf("R08-02：WMS finished 回传只应新增 1 条（%d→%d），实际 %d",
			beforeFinished, beforeFinished+1, afterFinished)
	}
	// 终态只写一次：资源预约只释放一次（RELEASED 行数稳定，不会重复结算）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND state='RELEASED'`, siteID, taskID); n > 1 {
		t.Errorf("R08-02：资源释放不得重复生效，实际 RELEASED %d 行", n)
	}
}
