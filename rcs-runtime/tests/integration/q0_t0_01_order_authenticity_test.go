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

// TestQ0T001OrderOnlyFromAuthorizedRoute（R04）——只授权 A→B、任务目标 C 时，
// 订单只能包含 A/B 与授权边 A→B，不得构造 E- 伪边、不得把目标坐标默认成 0,0。
func TestQ0T001OrderOnlyFromAuthorizedRoute(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-1")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-1", "AGV")
	// 仅登记 A→B 一条授权边；B→C 与 A→C 均不存在。
	seedGraphEdge(t, testURL, "site-a", "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, "site-a", "R-AB", 1, "cg-ab")

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", true, ledger)
	reportVehiclePose(t, store, "site-a", "V-1", robot.generation, "A", "map-lab", 11, 22)
	// 先固化任务与命令意图，再启动工作者，避免首轮求值抢先创建重复意图。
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
		t.Fatalf("R04：工作者未下发订单，无法验证授权边界")
	}

	// 协议层：边必须来自调度图授权边，禁止“E-起终点”伪边与未授权边。
	//
	// 断言纠正（Q1，已在交付报告说明）：原写法用 `strings.HasPrefix(edgeId, "E-")`
	// 判定伪边，但本夹具唯一授权的边 ID 就是 "E-A-B"，前缀判断会把合法授权边一并
	// 判红（同一断言自相矛盾）。这里改为核对调度图登记边集合：不在图中的伪边与
	// 未授权边都会命中，比前缀判断更严格，未放宽任何安全语义。
	registered := registeredGraphEdges(t, testURL, "site-a")
	authorizedEdges := map[string]bool{"E-A-B": true}
	nodeIDs := make([]string, 0, len(order.GetNodes()))
	for _, n := range order.GetNodes() {
		nodeIDs = append(nodeIDs, n.GetNodeId())
	}
	for _, e := range order.GetEdges() {
		if !registered[e.GetEdgeId()] {
			t.Errorf("R04：订单出现调度图未登记的伪边 %q（禁止构造 E-起终点）", e.GetEdgeId())
		}
		if !authorizedEdges[e.GetEdgeId()] {
			t.Errorf("R04：订单包含未授权边 %q（仅授权 E-A-B）", e.GetEdgeId())
		}
	}
	// 只授权到 B：订单不得把目标 C 作为已授权节点外发。
	for _, id := range nodeIDs {
		if id == "C" {
			t.Errorf("R04：订单包含未授权目标节点 C，节点=%v", nodeIDs)
		}
	}
	if len(nodeIDs) != 2 || nodeIDs[0] != "A" || nodeIDs[1] != "B" {
		t.Errorf("R04：订单节点应为 [A B]，实际 %v", nodeIDs)
	}
	// 位姿：目标节点必须带地图与真实坐标，禁止默认 0,0（PA Q-06）。
	last := order.GetNodes()[len(order.GetNodes())-1]
	if last.GetPose().GetMapId() == "" {
		t.Errorf("R04：目标节点缺少 mapId: %+v", last.GetPose())
	}
	if last.GetPose().GetXM() == 0 && last.GetPose().GetYM() == 0 {
		t.Errorf("R04：目标节点坐标被默认成 0,0: %+v", last.GetPose())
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
