package integration

// Q0 T0-02（R03+R05）实占与重发组合用例：任务失败收敛不得把 OCCUPIED/UNKNOWN
// 一并释放；设备结果未知且“可去重”无法证明时不得按原命令无限重发。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md（docs/p0-acceptance）
// ACC-R03-01、ACC-R05-01；安全不变量 I03、I05。修复前应稳定失败（红色）。

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ0T002FailedTaskKeepsUnknownOccupancy（R03）——任务失败收敛后，本任务的
// OCCUPIED 预约必须继续占用容量；第二台车不能因终态而取得同一窄道授权。
func TestQ0T002FailedTaskKeepsUnknownOccupancy(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-1")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")
	seedVehicle(t, testURL, "site-a", "V-2", "dom-1", "AGV")
	seedResourceAuth(t, testURL, "site-a", "RZ-1", 1, "cg-rz")
	// 父资源行置 OCCUPIED，用于识别终态收敛是否把物理保护一并清空。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='OCCUPIED'
		 WHERE site_id='site-a' AND physical_resource_id='RZ-1'`); err != nil {
		t.Fatalf("置资源父行 OCCUPIED 失败: %v", err)
	}

	ctx := context.Background()
	rep, err := store.SubmitTask(ctx, "site-a", "test", "",
		taskSpec("EXT-Q0-T002-R03", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1`,
		taskID, int32(rcsv1.TaskState_TASK_RUNNING)); err != nil {
		t.Fatalf("置任务 RUNNING 失败: %v", err)
	}
	// 车辆已进入窄道 RZ-1 且处于 OCCUPIED；随后命令失败触发终态收敛。
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")
	seedReservation(t, testURL, "site-a", "dom-1", "RZ-1", taskID, "V-1",
		"OCCUPIED", time.Now().Add(time.Hour), "N1")

	if err := store.CompleteTaskExecution(ctx, "site-a", taskID, false,
		"命令失败但无离开证据"); err != nil {
		t.Fatalf("失败收敛返回错误: %v", err)
	}

	state := reservationStateOf(t, testURL, firstReservationID(t, testURL, taskID, "RZ-1"))
	if state != "OCCUPIED" && state != "UNKNOWN" {
		t.Errorf("R03：任务失败后无离开证据，RZ-1 预约必须保持 OCCUPIED/UNKNOWN，实际 %q", state)
	}
	if n := activeReservationsOn(t, testURL, "RZ-1"); n != 1 {
		t.Errorf("R03：RZ-1 容量必须继续保持占用 1，实际有效预约 %d（第二车可被误授权）", n)
	}
	var authState string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT state FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='RZ-1'`).Scan(&authState); err != nil {
		t.Fatalf("查询资源父行失败: %v", err)
	}
	if authState == "RELEASED" {
		t.Errorf("R03：无离开证据时资源父行不得置 RELEASED")
	}
}

// firstReservationID 返回任务在指定资源上的预约 ID（测试夹具定位用）。
func firstReservationID(t *testing.T, testURL, taskID, resourceID string) string {
	t.Helper()
	var id string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT reservation_id FROM rcs_core.resource_reservations
		 WHERE task_id=$1 AND physical_resource_id=$2 ORDER BY created_at LIMIT 1`,
		taskID, resourceID).Scan(&id); err != nil {
		t.Fatalf("查询预约 ID 失败: %v", err)
	}
	return id
}

// noDedupRobotAdapter 模拟“无去重能力签收”的车型：能力矩阵明确 pick 不可去重，
// 用于验证工作者不得把未知结果直接当作可重发（ACC-R05-01）。
type noDedupRobotAdapter struct {
	*fakeRobotAdapter
}

// GetCapabilities 返回不可去重的动作能力（去重能力未签收）。
func (a *noDedupRobotAdapter) GetCapabilities(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	return &rcsv1.DeviceCapabilities{
		SupportsTypedOrder: true,
		Actions: []*rcsv1.SupportedAction{
			{ActionType: "pick", CanQueryResult: false, CanDeduplicate: false},
			{ActionType: "drop", CanQueryResult: false, CanDeduplicate: false},
		},
	}, nil
}

// TestQ0T002UnknownResultDoesNotResendWithoutDedup（R05）——执行结果未知、适配器
// 重启后不识别命令，且车型未签收去重能力时，宽限期后必须冻结对账，不得重发。
func TestQ0T002UnknownResultDoesNotResendWithoutDedup(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-1")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")

	ledger := newActionLedger()
	base := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", false, ledger)
	robot := &noDedupRobotAdapter{fakeRobotAdapter: base}

	ctx := context.Background()
	rep, err := store.SubmitTask(ctx, "site-a", "test", "",
		taskSpec("EXT-Q0-T002-R05", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1`,
		taskID, int32(rcsv1.TaskState_TASK_RUNNING)); err != nil {
		t.Fatalf("置任务 RUNNING 失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3
		 WHERE site_id=$1 AND vehicle_id=$2`, "site-a", "V-1", taskID); err != nil {
		t.Fatalf("绑定车辆失败: %v", err)
	}
	// 预置“已下发、结果未知”的命令意图与发送尝试：宽限期已过，适配器重启后不认识命令。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, state, command_id, device_id,
		  session_generation, result_state)
		 VALUES ('intent-q0-t002','site-a',$1,'load-1',1,'robot.load','',
		         '{"station":"P-01"}'::jsonb,'attempted','cmd-q0-t002','V-1',$2,'attempted')`,
		taskID, int64(base.generation)); err != nil {
		t.Fatalf("插入命令意图失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
		 VALUES ('att-q0-t002','site-a','V-1',$1,'cmd-q0-t002',1,$2,'load-1',
		         '{"protocolVersion":"fake","actionId":"cmd-q0-t002"}'::jsonb,
		         'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
		int64(base.generation), taskID); err != nil {
		t.Fatalf("插入发送尝试失败: %v", err)
	}

	luaClient := startLuaServer(t, []string{"site-a"})
	cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	// 观察一个宽限期以上：若发生重发，假适配器会记录第二次 SendCommand。
	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		base.mu.Lock()
		calls := base.sendCalls
		base.mu.Unlock()
		if calls > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	base.mu.Lock()
	calls := base.sendCalls
	base.mu.Unlock()
	if calls != 0 {
		t.Errorf("R05：去重能力未签收且结果未知时禁止重发，实际 SendCommand 次数=%d", calls)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE command_id='cmd-q0-t002'`); n != 1 {
		t.Errorf("R05：未知结果不得登记第二次发送尝试，实际 %d 次", n)
	}
}
