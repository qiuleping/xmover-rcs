package integration

// Q0 T0-01（R04+R02）订单真实性组合用例：先验证“实际外发订单只能来自已授权
// 路径与真实坐标”，再验证“车辆停车但缺少终点/边/动作证据时不得判定订单成功”。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md（docs/p0-acceptance）
// ACC-R04-00、ACC-R02-00/01；安全不变量 I01、I02、I04。本文件只写测试，不改业务
// 实现；修复前用例应稳定失败（红色），修复后不得放宽断言。

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// registeredGraphEdges 返回站点调度图已登记的边 ID 集合（伪边判定基准）。
func registeredGraphEdges(t *testing.T, testURL, siteID string) map[string]bool {
	t.Helper()
	rows, err := pgxMustConn(t, testURL).Query(context.Background(),
		`SELECT edge_id FROM rcs_core.scheduling_graph WHERE site_id=$1`, siteID)
	if err != nil {
		t.Fatalf("查询调度图边失败: %v", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("读取调度图边失败: %v", err)
		}
		out[id] = true
	}
	return out
}

// seedAssignedTask 预置“已派车但尚未下发命令”的任务状态，直接复用工作者真实
// 订单编译与发令入口；调度分配本身由 TestWorkerClosesLoadWaitUnloadLoop 覆盖。
func seedAssignedTask(t *testing.T, store *core.Store, testURL, siteID, extID, station, vehicleID string) string {
	t.Helper()
	rep, err := store.SubmitTask(context.Background(), siteID, "test", "",
		taskSpec(extID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, station)))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	conn := pgxMustConn(t, testURL)
	if _, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.tasks SET state=$3, wms_state='dispatch' WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID, int32(rcsv1.TaskState_TASK_ASSIGNED)); err != nil {
		t.Fatalf("置任务 ASSIGNED 失败: %v", err)
	}
	if _, err := conn.Exec(context.Background(),
		`UPDATE rcs_core.vehicles SET assigned_task_id=$3
		 WHERE site_id=$1 AND vehicle_id=$2`, siteID, vehicleID, taskID); err != nil {
		t.Fatalf("绑定车辆失败: %v", err)
	}
	return taskID
}

// seedRobotIntent 预置机器人命令意图；targetResource 为空表示本用例不校验资源
// 授权，只聚焦订单编译（资源授权由 T0-02 覆盖）。
func seedRobotIntent(t *testing.T, testURL, siteID, taskID, intentID, stepKey, actionType,
	targetResource, paramsJSON string) {
	t.Helper()
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameters, state)
		 VALUES ($1,$2,$3,$4,1,$5,$6,$7::jsonb,'committed')`,
		intentID, siteID, taskID, stepKey, actionType, targetResource, paramsJSON); err != nil {
		t.Fatalf("插入命令意图失败: %v", err)
	}
}

// reportVehiclePose 覆盖车辆最新可信位姿（订单编译读取的核心侧权威快照）。
func reportVehiclePose(t *testing.T, store *core.Store, siteID, vehicleID string,
	generation uint64, node, mapID string, x, y float64) {
	t.Helper()
	if _, err := store.ReportDeviceState(context.Background(), siteID,
		&rcsv1.ReportDeviceStateRequest{
			Context: devCtx(siteID),
			Snapshot: &rcsv1.DeviceSnapshot{
				Session:     &rcsv1.DeviceSession{DeviceId: vehicleID, SessionGeneration: generation},
				SnapshotSeq: uint64(time.Now().UnixNano()),
				ObservedAt:  timestamppb.Now(),
				Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
				Pose:        &rcsv1.Pose{FrameId: node, MapId: mapID, XM: x, YM: y},
			},
			FullSnapshot: true,
		}); err != nil {
		t.Fatalf("覆盖车辆位姿失败: %v", err)
	}
}

// TestQ0T001FirstSegmentFromPartialAuthorization（R04，架构裁定 a）——只授权 A→B、
// 任务目标 C 时，按“已授权的连续前缀”编出首段（order_key 即段键）：
// 键后缀 -s1、segment_seq=1、authorizedSegments 恰为 [A→B]、releasedThroughSequence=B.seq、
// targetPose=B、首段节点 [A,B]、动作不挂首段，任务与步骤保持 RUNNING 且不回传 finished；
// 下一 tick 不得用同一键覆盖该段证据。
func TestQ0T001FirstSegmentFromPartialAuthorization(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, "site-a", "dom-1")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")
	// 仅登记 A→B 一条授权边（段末合法等待点 B）；B→C 与 A→C 均不存在。
	seedGraphEdge(t, testURL, "site-a", "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, "site-a", "R-AB", 1, "cg-ab")

	ledger := newActionLedger()
	// autoReport=false：首段只有移动、没有动作，不能提前产生执行完成证据。
	robot := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, "site-a", "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, "site-a", "EXT-Q0-T001-R04", "C", "V-1")
	seedRobotIntent(t, testURL, "site-a", taskID, "intent-q0-t001", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{"site-a"})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	waitFor(t, 3*time.Second, func() bool {
		robot.mu.Lock()
		defer robot.mu.Unlock()
		return robot.lastOrder != nil
	})
	robot.mu.Lock()
	order := robot.lastOrder
	robot.mu.Unlock()
	if order == nil {
		t.Fatalf("R04：部分授权时应编出首段订单，实际未下发")
	}

	// 键即段键：RO-<task>-<step>-s1。
	wantKey := "RO-" + taskID + "-load-1-s1"
	if order.GetRobotOrderKey() != wantKey {
		t.Errorf("首段订单键应为 %q，实际 %q", wantKey, order.GetRobotOrderKey())
	}
	// 节点：仅已授权前缀 [A,B]；不得包含未授权目标 C。
	nodeIDs := make([]string, 0, len(order.GetNodes()))
	for _, n := range order.GetNodes() {
		nodeIDs = append(nodeIDs, n.GetNodeId())
		if len(n.GetActions()) > 0 {
			t.Errorf("首段不得挂动作（动作只能在到达目标站点的段）：node=%s actions=%v",
				n.GetNodeId(), n.GetActions())
		}
	}
	if len(nodeIDs) != 2 || nodeIDs[0] != "A" || nodeIDs[1] != "B" {
		t.Fatalf("首段节点应为 [A B]，实际 %v", nodeIDs)
	}
	if len(order.GetEdges()) != 1 || order.GetEdges()[0].GetEdgeId() != "E-A-B" {
		t.Errorf("首段边应恰为 E-A-B，实际 %+v", order.GetEdges())
	}
	// 授权段恰为 [A→B]，释放边界到 B 的序号。
	segments := order.GetAuthorizedSegments()
	if len(segments) != 1 {
		t.Fatalf("首段授权段应恰为 1 条，实际 %d: %+v", len(segments), segments)
	}
	if segments[0].GetEntryNodeId() != "A" || segments[0].GetExitNodeId() != "B" ||
		segments[0].GetFromSequence() != 0 || segments[0].GetToSequence() != 2 {
		t.Errorf("授权段应为 A→B [0,2]，实际 %+v", segments[0])
	}
	if got := order.GetReleasedThroughSequence(); got != 2 {
		t.Errorf("releasedThroughSequence 应等于 B.seq=2，实际 %d", got)
	}
	// 目标位姿 = 首段终点 B（带地图与真实坐标，禁止 0 坐标兜底）。
	if pose := order.GetTargetPose(); pose.GetFrameId() != "B" || pose.GetMapId() != "map-lab" {
		t.Errorf("targetPose 应为首段终点 B，实际 %+v", pose)
	}

	// 落库：订单键与段状态一致（segment_seq=1），授权段与目标位姿可核对。
	var segSeq int
	var exitNode string
	var segmentCount int
	if err := conn.QueryRow(context.Background(),
		`SELECT segment_seq, authorized_segments->0->>'exitNodeId',
		        jsonb_array_length(authorized_segments)
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		"site-a", wantKey).Scan(&segSeq, &exitNode, &segmentCount); err != nil {
		t.Fatalf("读取段行失败: %v", err)
	}
	if segSeq != 1 || exitNode != "B" || segmentCount != 1 {
		t.Errorf("段行应为 segment_seq=1/exit=B/1 段，实际 seq=%d exit=%s count=%d",
			segSeq, exitNode, segmentCount)
	}

	// 任务与步骤仍 RUNNING，且未回传 finished（动作尚未执行）。
	var state int32
	var wmsState string
	if err := conn.QueryRow(context.Background(),
		`SELECT state, wms_state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		"site-a", taskID).Scan(&state, &wmsState); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("首段下发后任务应保持 RUNNING，实际 %v", rcsv1.TaskState(state))
	}
	if wmsState == "finished" {
		t.Errorf("首段未到目标站点，不得写 WMS finished（wms_state=%s）", wmsState)
	}
	var finishedEvents int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND payload::text LIKE '%FINISHED%'`, "site-a").Scan(&finishedEvents); err != nil {
		t.Fatalf("读取回传事件失败: %v", err)
	}
	if finishedEvents != 0 {
		t.Errorf("不得回传 WMS finished，实际 %d 条", finishedEvents)
	}

	// 下一 tick：同一段重编译内容不变，不得覆盖段行（时间戳/证据/段序号保持）。
	var updatedBefore string
	if err := conn.QueryRow(context.Background(),
		`SELECT updated_at::text FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, "site-a", wantKey).Scan(&updatedBefore); err != nil {
		t.Fatalf("读取段行时间戳失败: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	var updatedAfter string
	var rows int
	if err := conn.QueryRow(context.Background(),
		`SELECT updated_at::text, count(*) OVER () FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, "site-a", wantKey).Scan(&updatedAfter, &rows); err != nil {
		t.Fatalf("复查段行失败: %v", err)
	}
	if rows != 1 || updatedAfter != updatedBefore {
		t.Errorf("下一 tick 不得用同一键覆盖段行：rows=%d before=%s after=%s",
			rows, updatedBefore, updatedAfter)
	}
	var secondSegmentRows int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 AND order_key LIKE $3`,
		"site-a", taskID, "RO-"+taskID+"-load-1-s%").Scan(&secondSegmentRows); err != nil {
		t.Fatalf("统计段键失败: %v", err)
	}
	if secondSegmentRows != 1 {
		t.Errorf("未到段末前不得推进新段键，实际段行 %d", secondSegmentRows)
	}
}

// TestQ0T001EmptyAuthorizedSegmentsNoDispatch（R04 负例）——完全无已授权边（空集）时
// 首段不可编：零外发、零发送尝试，并按 rejected 记契约台账（不记 would_reject）。
func TestQ0T001EmptyAuthorizedSegmentsNoDispatch(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	conn := pgxMustConn(t, testURL)
	seedDomain(t, testURL, "site-a", "dom-1")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")
	// 不登记任何 A 出发的边：已授权段为空集。

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, "site-a", "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, "site-a", "EXT-Q0-T001-EMPTY", "C", "V-1")
	seedRobotIntent(t, testURL, "site-a", taskID, "intent-q0-empty", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{"site-a"})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	if !waitFor(t, 3*time.Second, func() bool {
		var n int
		if err := conn.QueryRow(context.Background(),
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action='order_contract' AND result='rejected'
			   AND detail->>'reason'='NO_AUTHORIZED_SEGMENT'`, "site-a").Scan(&n); err != nil {
			return false
		}
		return n > 0
	}) {
		t.Fatalf("空授权段应在契约台账记 rejected/NO_AUTHORIZED_SEGMENT")
	}

	// 零外发：适配器未收到任何命令（等价 MQTT 发布 0）。
	robot.mu.Lock()
	sendCalls := robot.sendCalls
	lastOrder := robot.lastOrder
	robot.mu.Unlock()
	if sendCalls != 0 || lastOrder != nil {
		t.Errorf("空授权段不得外发订单：sendCalls=%d lastOrder=%+v", sendCalls, lastOrder)
	}
	// 零发送尝试、零段行：拒绝发生在发令之前。
	var attempts, segments int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND command_id='cmd-intent-q0-empty'`, "site-a").Scan(&attempts); err != nil {
		t.Fatalf("统计发送尝试失败: %v", err)
	}
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2`, "site-a", taskID).Scan(&segments); err != nil {
		t.Fatalf("统计段行失败: %v", err)
	}
	if attempts != 0 || segments != 0 {
		t.Errorf("空授权段不得留下发送尝试/段行：attempts=%d segments=%d", attempts, segments)
	}
	var rejected, wouldReject int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FILTER (WHERE result='rejected'),
		        count(*) FILTER (WHERE result='would_reject')
		 FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='order_contract'`, "site-a").Scan(&rejected, &wouldReject); err != nil {
		t.Fatalf("读取契约台账失败: %v", err)
	}
	if rejected == 0 || wouldReject != 0 {
		t.Errorf("空授权段属安全前置应记 rejected（不记 would_reject）：rejected=%d would=%d",
			rejected, wouldReject)
	}
}

// TestQ0T001StoppedWithoutTerminalEvidenceIsUnknown（R02）——真实 MQTT 入站：
// 订单匹配、车辆已停、无活动动作，但缺少终点序号/节点边状态时只能 UNKNOWN；
// 只有终点、边释放、动作与位置证据齐备才允许 SUCCEEDED。
func TestQ0T001StoppedWithoutTerminalEvidenceIsUnknown(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"AGV-NEG:2.1.0", "AGV-POS:2.1.0"}, &fakePermit{}, true)

	send := func(deviceID, commandID, orderKey string) {
		t.Helper()
		rep, err := client.SendCommand(ctx, robotOrderReq("site-a", deviceID, commandID, 1,
			&rcsv1.RobotOrder{
				RobotOrderKey: orderKey, UpdateIndex: 0,
				Nodes: []*rcsv1.RouteNode{
					{NodeId: "N1", Pose: &rcsv1.Pose{MapId: "map-lab", XM: 1, YM: 1}},
					{NodeId: "N2", Pose: &rcsv1.Pose{MapId: "map-lab", XM: 5, YM: 1}},
				},
				Edges: []*rcsv1.RouteEdge{{EdgeId: "E1", StartNodeId: "N1", EndNodeId: "N2"}},
				// 授权证据（R02-S4）：空授权段是安全前置，两种模式都不得外发。
				AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
					SegmentId: "SEG-E1", FromSequence: 0, ToSequence: 2,
					EntryNodeId: "N1", ExitNodeId: "N2",
				}},
				TargetPose: &rcsv1.Pose{MapId: "map-lab", FrameId: "N2", XM: 5, YM: 1},
			}))
		if err != nil {
			t.Fatalf("下发订单 %s 失败: %v", commandID, err)
		}
		if rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
			t.Fatalf("订单 %s 未受理: %+v", commandID, rep)
		}
	}
	state := func(deviceID, orderKey string, extra map[string]any) {
		t.Helper()
		body := map[string]any{
			"headerId": 1, "timestamp": "2026-12-20T00:00:00.000Z",
			"orderId": orderKey, "orderUpdateId": 0, "driving": false,
			"lastNodeId": "N1",
			"agvPosition": map[string]any{
				"x": 1, "y": 1, "theta": 0, "mapId": "map-lab", "positionInitialized": true,
			},
		}
		for k, v := range extra {
			body[k] = v
		}
		vdaState(t, broker, "rcs/sim", deviceID, "2.1.0", body)
	}
	waitOrder := func(deviceID, orderKey string) {
		t.Helper()
		if !waitFor(t, 5*time.Second, func() bool {
			snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
				Context: vdaDeviceCtx("site-a"), DeviceId: deviceID,
			})
			if err != nil {
				return false
			}
			for _, ref := range snap.GetActiveProtocolCommands() {
				if ref.GetOrderId() == orderKey {
					return true
				}
			}
			return false
		}) {
			t.Fatalf("%s 未吸收订单 %s 状态", deviceID, orderKey)
		}
	}
	query := func(deviceID, commandID string) rcsv1.ExecutionState {
		t.Helper()
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   vdaDeviceCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: deviceID},
			CommandId: commandID,
		})
		if err != nil {
			t.Fatalf("查询 %s 执行证据失败: %v", commandID, err)
		}
		return q.GetEvidence().GetState()
	}

	// 负例：订单匹配且已停车，但没有 nodeStates/edgeStates/lastNodeSequenceId，
	// 也没有可核对的完成动作 —— 不能据此宣布成功（ACC-R02-01）。
	send("AGV-NEG", "CMD-Q0-R02-NEG", "RO-Q0-R02-NEG")
	state("AGV-NEG", "RO-Q0-R02-NEG", map[string]any{"actionStates": []any{}})
	waitOrder("AGV-NEG", "RO-Q0-R02-NEG")
	if st := query("AGV-NEG", "CMD-Q0-R02-NEG"); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("R02：缺少终点/边/动作证据时不得判成功，期望 UNKNOWN，实际 %v", st)
	}

	// 正例：终点序号、已释放边、动作 FINISHED 与终点位置齐备后才允许 SUCCEEDED。
	send("AGV-POS", "CMD-Q0-R02-POS", "RO-Q0-R02-POS")
	state("AGV-POS", "RO-Q0-R02-POS", map[string]any{
		"lastNodeId":         "N2",
		"lastNodeSequenceId": 2,
		"driving":            false,
		"nodeStates": []any{
			map[string]any{"nodeId": "N1", "sequenceId": 0, "released": true},
			map[string]any{"nodeId": "N2", "sequenceId": 2, "released": true},
		},
		"edgeStates": []any{
			map[string]any{"edgeId": "E1", "sequenceId": 1, "released": true},
		},
		"agvPosition": map[string]any{
			"x": 5, "y": 1, "theta": 0, "mapId": "map-lab", "positionInitialized": true,
		},
	})
	waitOrder("AGV-POS", "RO-Q0-R02-POS")
	if st := query("AGV-POS", "CMD-Q0-R02-POS"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("R02：终点证据齐备时应 SUCCEEDED，实际 %v", st)
	}
}
