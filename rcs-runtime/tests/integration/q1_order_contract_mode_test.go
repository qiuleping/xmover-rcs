package integration

// Q1 订单契约模式用例（R05 + orderContractMode）：未知结果在 observe/enforce
// 两种模式下都不得重发；enforce 把命令结果冻结为 unknown 并转对账，observe 只写
// “本应冻结”台账、不改业务结果（23Q0 §3，默认 observe）。
//
// 断言依据：23P0验收断言清单 ACC-R05-01（冻结对账、禁止无去重证据重发）、
// 23Q0契约扩展与迁移计划 §3（站点开关语义）。

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// seedUnknownResultScenario 预置“已下发、结果未知、去重能力未签收”的场景，
// 返回任务 ID 与假适配器基座（命令重发计数经其 sendCalls 观察）。
func seedUnknownResultScenario(t *testing.T, extID string) (*core.Store, *core.Scheduler,
	string, string, *fakeRobotAdapter) {
	t.Helper()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-1")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")
	ledger := newActionLedger()
	base := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", false, ledger)
	// R04 起订单只来自已授权有向路径：补 N1→P-01 授权边，确保工作者能真正走到
	// “订单编译 → 许可 → reconcile 未知结果”的判断点（否则用例会空转通过）。
	seedGraphEdge(t, testURL, "site-a", "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
	seedResourceAuth(t, testURL, "site-a", "R1", 1, "cg-1")
	// D+A：订单编译需要激活版本的地图节点几何（否则 fail-closed 到不了本用例判断点）。
	seedActiveActivation(t, testURL, "site-a", "act-q1-mode")
	seedMapNodePose(t, testURL, "site-a", "act-q1-mode", "map-lab", "P-01", 30, 40)

	ctx := context.Background()
	rep, err := store.SubmitTask(ctx, "site-a", "test", "",
		taskSpec(extID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(ctx, `UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1`,
		taskID, int32(rcsv1.TaskState_TASK_RUNNING)); err != nil {
		t.Fatalf("置任务 RUNNING 失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3 WHERE site_id=$1 AND vehicle_id=$2`,
		"site-a", "V-1", taskID); err != nil {
		t.Fatalf("绑定车辆失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, state, command_id, device_id,
		  session_generation, result_state)
		 VALUES ('intent-q1-mode','site-a',$1,'load-1',1,'robot.load','',
		         '{"station":"P-01"}'::jsonb,'attempted','cmd-q1-mode','V-1',$2,'attempted')`,
		taskID, int64(base.generation)); err != nil {
		t.Fatalf("插入命令意图失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
		 VALUES ('att-q1-mode','site-a','V-1',$1,'cmd-q1-mode',1,$2,'load-1',
		         '{"protocolVersion":"fake","actionId":"cmd-q1-mode"}'::jsonb,
		         'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
		int64(base.generation), taskID); err != nil {
		t.Fatalf("插入发送尝试失败: %v", err)
	}
	return store, sched, testURL, taskID, base
}

// runWorkerForMode 以指定契约模式启动工作者并观察一个宽限期，返回重发次数。
func runWorkerForMode(t *testing.T, store *core.Store, sched *core.Scheduler,
	taskURL, mode string, base *fakeRobotAdapter) int {
	t.Helper()
	luaClient := startLuaServer(t, []string{"site-a"})
	cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: &noDedupRobotAdapter{fakeRobotAdapter: base},
		OrderContractMode: core.OrderContractMode(mode),
	})
	// 覆盖多个调度周期：若发生重发，假适配器会累计第二次 SendCommand。
	time.Sleep(600 * time.Millisecond)
	cancel()
	base.mu.Lock()
	defer base.mu.Unlock()
	return base.sendCalls
}

// TestQ1EnforceFreezesUnknownResult（R05/enforce）——enforce 下未知结果必须冻结为
// unknown 并写“已冻结”台账，且不得重发、不得登记第二次发送尝试。
func TestQ1EnforceFreezesUnknownResult(t *testing.T) {
	store, sched, testURL, taskID, base := seedUnknownResultScenario(t, "EXT-Q1-MODE-ENFORCE")
	calls := runWorkerForMode(t, store, sched, testURL, string(core.OrderContractEnforce), base)
	if calls != 0 {
		t.Errorf("enforce：未知结果禁止重发，实际 SendCommand 次数=%d", calls)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE command_id='cmd-q1-mode'`); n != 1 {
		t.Errorf("enforce：不得登记第二次发送尝试，实际 %d 次", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='unknown'`, taskID); n != 1 {
		t.Errorf("enforce：命令结果必须冻结为 unknown，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n < 1 {
		t.Errorf("enforce：缺少“已冻结”契约台账，实际 %d 条", n)
	}
}

// legacyOnlyRobotAdapter 模拟“未声明类型化订单能力”的在途旧适配器：worker 不会
// 重新编单（order=nil），只能按最近发送尝试的订单键检查历史占位几何。
type legacyOnlyRobotAdapter struct{ *fakeRobotAdapter }

func (l legacyOnlyRobotAdapter) GetCapabilities(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	return &rcsv1.DeviceCapabilities{
		SupportsTypedOrder: false,
		Actions: []*rcsv1.SupportedAction{
			{ActionType: "pick", CanQueryResult: false, CanDeduplicate: false},
		},
	}, nil
}

// runPlaceholderWorker 以 legacy 适配器运行工作者并返回重发次数。
func runPlaceholderWorker(t *testing.T, store *core.Store, sched *core.Scheduler,
	taskURL, mode string, base *fakeRobotAdapter) int {
	t.Helper()
	luaClient := startLuaServer(t, []string{"site-a"})
	cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: legacyOnlyRobotAdapter{fakeRobotAdapter: base},
		OrderContractMode: core.OrderContractMode(mode),
	})
	time.Sleep(600 * time.Millisecond)
	cancel()
	base.mu.Lock()
	defer base.mu.Unlock()
	return base.sendCalls
}

// TestQ1InflightPlaceholderFrozenNoResend（R02-S4）——已下发但只有历史占位几何
// （pose_source=placeholder）的在途段订单，在 observe/enforce 两种模式下都必须
// 冻结对账且不重发：不按占位 0 坐标补齐，也不得据此续段。
func TestQ1InflightPlaceholderFrozenNoResend(t *testing.T) {
	for _, mode := range []string{string(core.OrderContractObserve), string(core.OrderContractEnforce)} {
		t.Run(mode, func(t *testing.T) {
			store, sched, testURL, taskID, base := seedUnknownResultScenario(
				t, "EXT-Q1-PLACEHOLDER-"+mode)
			orderKey := "RO-" + taskID + "-load-1-s1"
			conn := pgxMustConn(t, testURL)
			if _, err := conn.Exec(context.Background(),
				`INSERT INTO rcs_core.order_authorization
				 (site_id, order_key, task_id, command_id, task_version, step_key,
				  segment_seq, segment_state, from_node_id, to_node_id,
				  authorized_segments, target_pose, authorization_version)
				 VALUES ('site-a',$1,$2,'cmd-q1-mode',0,'load-1',1,'attempted','N1','P-01',
				         '[]'::jsonb,'{"poseSource":"placeholder","xM":0,"yM":0}'::jsonb,1)`,
				orderKey, taskID); err != nil {
				t.Fatalf("预置在途占位订单失败: %v", err)
			}
			if _, err := conn.Exec(context.Background(),
				`UPDATE rcs_core.send_attempts
				 SET protocol_ref = '{"protocolVersion":"fake","actionId":"cmd-q1-mode","orderId":"`+
					orderKey+`"}'::jsonb
				 WHERE site_id='site-a' AND command_id='cmd-q1-mode'`); err != nil {
				t.Fatalf("绑定在途订单键失败: %v", err)
			}
			calls := runPlaceholderWorker(t, store, sched, testURL, mode, base)
			if calls != 0 {
				t.Errorf("%s：在途占位订单禁止重发，实际 SendCommand 次数=%d", mode, calls)
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts WHERE command_id='cmd-q1-mode'`); n != 1 {
				t.Errorf("%s：在途占位订单不得登记第二次发送尝试，实际 %d 次", mode, n)
			}
			want := "would_freeze"
			if mode == string(core.OrderContractEnforce) {
				want = "frozen"
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id='site-a' AND action='order_contract' AND result=$1
				   AND detail->>'reason'='POSE_GEOMETRY_UNAVAILABLE'`, want); n < 1 {
				t.Errorf("%s：在途占位订单必须登记 %s/POSE_GEOMETRY_UNAVAILABLE 台账，实际 0 条",
					mode, want)
			}
		})
	}
}

// TestQ1ObserveRecordsWouldFreezeWithoutResend（R05/observe）——observe 只写
// “本应冻结”台账，不改写命令结果，同样不得重发。
func TestQ1ObserveRecordsWouldFreezeWithoutResend(t *testing.T) {
	store, sched, testURL, taskID, base := seedUnknownResultScenario(t, "EXT-Q1-MODE-OBSERVE")
	calls := runWorkerForMode(t, store, sched, testURL, string(core.OrderContractObserve), base)
	if calls != 0 {
		t.Errorf("observe：未知结果禁止重发，实际 SendCommand 次数=%d", calls)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE command_id='cmd-q1-mode'`); n != 1 {
		t.Errorf("observe：不得登记第二次发送尝试，实际 %d 次", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='unknown'`, taskID); n != 0 {
		t.Errorf("observe：不得改写命令结果，实际冻结 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='would_freeze'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n < 1 {
		t.Errorf("observe：缺少“本应冻结”契约台账，实际 %d 条", n)
	}
}

// TestQ1ParseOrderContractMode 覆盖站点开关解析：空值与 observe 等价、enforce 可识别、
// 非法取值报错（默认值保持 observe，不自改默认）。
func TestQ1ParseOrderContractMode(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    core.OrderContractMode
		wantErr bool
	}{
		{"", core.OrderContractObserve, false},
		{"OBSERVE", core.OrderContractObserve, false},
		{" enforce ", core.OrderContractEnforce, false},
		{"apply", "", true},
	} {
		got, err := core.ParseOrderContractMode(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q：期望报错，实际 %q", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q：期望 %q，实际 %q err=%v", tc.raw, tc.want, got, err)
		}
	}
}
