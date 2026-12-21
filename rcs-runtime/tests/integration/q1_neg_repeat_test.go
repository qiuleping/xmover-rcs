package integration

// ACC-R02-02 负例（重复状态帧/重复回执只提交一次终态）。本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-02、23Q0 §2.2（事件幂等）与不变量 I01/I02。
// 口径：
//   - 同一条完成状态帧重复到达、以及迟到旧帧到达，都不得改变已成功的执行证据，
//     也不得让适配器把订单再发一遍（订单主题只允许一条报文）；
//   - 同一 eventId 的可靠控制事件重复上报必须幂等（Duplicate=true），且不新增
//     control_events 行、不推进任务版本、不重复写 WMS finished 回传。

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0202RestartAdapter 模拟“适配器重启后不再认识已下发命令”的假适配器：
// 其它行为（能力、会话、下发）沿用集成夹具，便于复用订单编译链路。
type r0202RestartAdapter struct {
	*fakeRobotAdapter
	restartMu sync.Mutex
	restarted bool
}

// restart 标记适配器已重启：此后查询执行结果一律返回未找到。
func (a *r0202RestartAdapter) restart() {
	a.restartMu.Lock()
	a.restarted = true
	a.restartMu.Unlock()
}

// recover 模拟适配器恢复后重新认识该命令（查询回到“运行中”），用于停止重发窗口。
func (a *r0202RestartAdapter) recover() {
	a.restartMu.Lock()
	a.restarted = false
	a.restartMu.Unlock()
}

// QueryExecution 重启后对旧命令返回 NotFound（结果未知，交由核心按 R05 处理）。
func (a *r0202RestartAdapter) QueryExecution(ctx context.Context,
	in *rcsv1.QueryExecutionRequest, opts ...grpc.CallOption) (*rcsv1.QueryExecutionReply, error) {
	a.restartMu.Lock()
	restarted := a.restarted
	a.restartMu.Unlock()
	if restarted {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 模拟适配器重启")
	}
	return a.fakeRobotAdapter.QueryExecution(ctx, in, opts...)
}

// r0202Report 以指定会话代次与序号上报执行成功证据，返回控制事件回复（重复判定依据）。
func r0202Report(t *testing.T, store *core.Store, siteID, deviceID string, gen, seq uint64,
	eventID, commandID, orderKey string) *rcsv1.ReportControlEventReply {
	t.Helper()
	rep, err := store.ReportControlEvent(context.Background(), siteID,
		&rcsv1.ReportControlEventRequest{
			Context: devCtx(siteID),
			Session: &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
			EventId: eventID, ControlSeq: seq, ObservedAt: timestamppb.Now(),
			Evidence: &rcsv1.ReportControlEventRequest_Execution{
				Execution: &rcsv1.ExecutionEvidence{
					CommandId: commandID,
					ProtocolRef: &rcsv1.ProtocolCommandRef{
						ProtocolVersion: "fake", OrderId: orderKey, OrderUpdateId: uint32Ptr(0),
					},
					State:      rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
					ObservedAt: timestamppb.Now(), EvidenceSource: "test",
				},
			},
		})
	if err != nil {
		t.Fatalf("上报执行证据失败(eventId=%s): %v", eventID, err)
	}
	return rep
}

// TestQ1ACCR0202DuplicateFramesCommitTerminalOnce 覆盖适配器侧重复帧与核心侧重复事件。
func TestQ1ACCR0202DuplicateFramesCommitTerminalOnce(t *testing.T) {
	t.Run("重复状态帧不改变已成功证据且不重发订单", func(t *testing.T) {
		ctx := context.Background()
		broker := startBroker(t)
		client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})
		orders := vdaCollect(t, broker, "acc-r0202-order", "rcs/sim/order/AGV-21")

		// 车辆上线后下发类型化订单（订单声明地图版本，完成判定需车端 maps[] 一致）。
		vdaConn(t, broker, "rcs/sim", "AGV-21", "2.1.0", "ONLINE")
		rep, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21", "CMD-R0202", 1,
			vgTypedOrder(t, "RK-R0202")))
		if err != nil || rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
			t.Fatalf("订单下发失败: rep=%+v err=%v", rep, err)
		}
		waitFor(t, 5*time.Second, func() bool { return len(orders.messages()) >= 1 })

		// 完成状态帧：停在终点 N2、序号 2、边 E1 已释放、动作 FINISHED、地图版本一致。
		completion := func(headerID int, ts string) map[string]any {
			return map[string]any{
				"headerId": headerID, "timestamp": ts, "version": "2.1.0",
				"orderId": "RK-R0202", "orderUpdateId": 0, "driving": false,
				"agvPosition": map[string]any{
					"x": 5.0, "y": 1.0, "theta": 0.0, "mapId": "map-sim",
					"positionInitialized": true,
				},
				"lastNodeId": "N2", "lastNodeSequenceId": 2,
				"nodeStates": []any{
					map[string]any{"nodeId": "N1", "sequenceId": 0, "released": true},
					map[string]any{"nodeId": "N2", "sequenceId": 2, "released": true},
				},
				"edgeStates": []any{
					map[string]any{"edgeId": "E1", "sequenceId": 1, "released": true},
				},
				"actionStates": []any{map[string]any{
					"actionId": "A-PICK-1", "actionType": "pick", "actionStatus": "FINISHED",
				}},
				"maps": []any{map[string]any{
					"mapId": "map-sim", "mapVersion": "a1b2c3d4e5f60718",
				}},
			}
		}
		const ts = "2026-12-21T10:00:00.000Z"
		vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", completion(10, ts))
		waitFor(t, 10*time.Second, func() bool {
			q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
				Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
				CommandId: "CMD-R0202",
			})
			return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
		})
		before, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-R0202",
		})
		if err != nil {
			t.Fatalf("读取执行证据失败: %v", err)
		}

		// 同一条完成帧重复 3 次 + 迟到旧帧（时间更早、动作 RUNNING）1 次。
		for _, header := range []int{11, 12, 13} {
			vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", completion(header, ts))
		}
		old := completion(20, "2025-01-01T00:00:00.000Z")
		old["actionStates"] = []any{map[string]any{
			"actionId": "A-PICK-1", "actionType": "pick", "actionStatus": "RUNNING",
		}}
		vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", old)
		time.Sleep(300 * time.Millisecond)

		after, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-R0202",
		})
		if err != nil {
			t.Fatalf("重复帧后读取执行证据失败: %v", err)
		}
		if after.GetEvidence().GetState() != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			t.Errorf("重复/旧帧改写了执行证据：%v，期望保持 SUCCEEDED",
				after.GetEvidence().GetState())
		}
		if got, want := after.GetEvidence().GetProtocolRef().GetOrderId(),
			before.GetEvidence().GetProtocolRef().GetOrderId(); got != want {
			t.Errorf("重复帧改写了协议关联：%q，期望 %q", got, want)
		}
		// 适配器不得因重复完成帧重发订单（重复帧不是外发依据）。
		if n := len(orders.messages()); n != 1 {
			t.Errorf("重复状态帧导致订单重发：订单主题报文数 %d，期望 1", n)
		}
	})

	t.Run("重复控制事件只提交一次终态", func(t *testing.T) {
		const siteID = "site-a"
		store, sched, testURL := startScheduler(t, siteID)
		seedDomain(t, testURL, siteID, "dom-1")
		seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
		seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
		seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
		seedActiveActivation(t, testURL, siteID, "act-r0202")
		seedMapNodePose(t, testURL, siteID, "act-r0202", "map-lab", "P-01", 30, 40)

		ledger := newActionLedger()
		base := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
		reportVehiclePose(t, store, siteID, "V-1", base.generation, "N1", "map-lab", 11, 22)
		taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-R0202", "P-01", "V-1")
		seedRobotIntent(t, testURL, siteID, taskID, "intent-r0202", "load-1",
			"robot.load", "", `{"station":"P-01"}`)
		luaClient := startLuaServer(t, []string{siteID})
		cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
			SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
			Lua: luaClient, Robot: base,
		})
		orderKey := "RO-" + taskID + "-load-1-s1"
		q1mWaitOrderKey(t, base, orderKey, 5*time.Second)
		attempt := q1mLatestAttempt(t, testURL, siteID, "V-1")

		// 首次上报成功证据（eventId 与序号均为首条）。
		const eventID = "EV-R0202-1"
		first := r0202Report(t, store, siteID, "V-1", base.generation, 1,
			eventID, attempt.CommandID, attempt.OrderKey)
		if first.GetDuplicate() {
			t.Fatalf("首次控制事件不应被判重复")
		}
		// 等终态收敛（若有）落库后停掉工作者：此后只有重复事件可能写库，
		// 前后快照的差异才能唯一归因到“重复事件”。
		time.Sleep(400 * time.Millisecond)
		cancel()
		time.Sleep(100 * time.Millisecond)
		beforeState, beforeWms := q1mTaskState(t, testURL, siteID, taskID)
		var beforeVersion int
		if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
			`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
			taskID, siteID).Scan(&beforeVersion); err != nil {
			t.Fatalf("读取 task_version 失败: %v", err)
		}
		beforeOutbox := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`, siteID, taskID)
		beforeAuth := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization WHERE site_id=$1 AND task_id=$2`,
			siteID, taskID)

		// 同一 eventId 重复 3 次：必须幂等返回 Duplicate=true。
		for i := 0; i < 3; i++ {
			dup := r0202Report(t, store, siteID, "V-1", base.generation, 1,
				eventID, attempt.CommandID, attempt.OrderKey)
			if !dup.GetDuplicate() {
				t.Errorf("重复控制事件第 %d 次未标记 Duplicate（幂等缺失）", i+1)
			}
		}
		time.Sleep(300 * time.Millisecond)

		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.control_events WHERE event_id=$1`, eventID); n != 1 {
			t.Errorf("重复控制事件写入了多条 control_events：%d，期望 1", n)
		}
		state, wms := q1mTaskState(t, testURL, siteID, taskID)
		if state != beforeState || wms != beforeWms {
			t.Errorf("重复控制事件推进了任务终态：state %d→%d wms %q→%q",
				beforeState, state, beforeWms, wms)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2 AND task_version=$3`,
			taskID, siteID, beforeVersion); n != 1 {
			t.Errorf("重复控制事件推进了 task_version（原 %d）", beforeVersion)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != beforeOutbox {
			t.Errorf("重复控制事件新增了 WMS 回传事件：%d，期望 %d", n, beforeOutbox)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND device_id='V-1'`,
			siteID); n != 1 {
			t.Errorf("重复控制事件触发了重发：send_attempts %d 条，期望 1", n)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization WHERE site_id=$1 AND task_id=$2`,
			siteID, taskID); n != beforeAuth {
			t.Errorf("重复控制事件新增了订单授权：%d 行，期望 %d", n, beforeAuth)
		}
		// 同一（步骤, 段序号）不得出现两个订单键：重复事件不得产生第二条边/段。
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM (
			   SELECT step_key, segment_seq FROM rcs_core.order_authorization
			   WHERE site_id=$1 AND task_id=$2
			   GROUP BY step_key, segment_seq HAVING count(*) > 1) dup`,
			siteID, taskID); n != 0 {
			t.Errorf("同一段出现多个订单键：%d 组（重复事件产生了第二条边）", n)
		}
	})
}
