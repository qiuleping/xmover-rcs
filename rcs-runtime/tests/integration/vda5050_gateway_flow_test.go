package integration

// VG-13/VG-14 网关接线集成测试（嵌入式 MQTT + 仿真车 + 可编程许可桩）：
// 类型化订单经 gateway 编译器发布、会话重复/乱序/丢回执、许可撤销零发布、
// 独立设备不受影响，以及 XMover EP 2.0.0 profile 的报文/主题/参数形状。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/simulator"
	"rcs.local/runtime/internal/vda5050"
)

// bufconnRobotClient 用 bufconn 暴露已构造的适配器服务并返回客户端。
func bufconnRobotClient(t *testing.T, svc *vda5050.Service) rcsv1.RobotAdapterClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterRobotAdapterServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接适配器失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewRobotAdapterClient(conn)
}

// gatewayOrderReq 构造类型化订单命令（start/R 与节点动作由用例指定）。
func gatewayOrderReq(siteID, deviceID, commandID string, order *rcsv1.RobotOrder) *rcsv1.SendCommandRequest {
	return &rcsv1.SendCommandRequest{
		Context:   vdaDeviceCtx(siteID),
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID},
		CommandId: commandID,
		AttemptNo: 1,
		TaskId:    "TASK-VG",
		StepId:    "load-1",
		Payload:   &rcsv1.SendCommandRequest_RobotOrder{RobotOrder: order},
	}
}

// vgTypedOrder 构造两节点类型化订单：目标节点带 pick 动作与数组型参数。
func vgTypedOrder(t *testing.T, key string) *rcsv1.RobotOrder {
	t.Helper()
	params, err := structpb.NewStruct(map[string]any{"station": "P-01", "container": "C-1"})
	if err != nil {
		t.Fatalf("构造动作参数失败: %v", err)
	}
	return &rcsv1.RobotOrder{
		RobotOrderKey: key, UpdateIndex: 0,
		StartSequence:           uint32Ptr(0),
		ReleasedThroughSequence: uint32Ptr(2),
		// R02：v2 段订单必须声明地图版本，车端 maps[] 需一致（23Q0 §11.5）。
		MapRevision:   "a1b2c3d4e5f60718",
		BusinessPhase: rcsv1.BusinessPhase_BUSINESS_PHASE_PICK,
		Nodes: []*rcsv1.RouteNode{
			{NodeId: "N1", Pose: &rcsv1.Pose{MapId: "map-sim", XM: 1, YM: 1}},
			{NodeId: "N2", Pose: &rcsv1.Pose{MapId: "map-sim", XM: 5, YM: 1},
				Actions: []*rcsv1.DeviceAction{{
					ActionId: "A-PICK-1", ActionType: "pick",
					BlockingType: rcsv1.DeviceAction_BLOCKING_TYPE_HARD, Parameters: params,
				}}},
		},
		Edges: []*rcsv1.RouteEdge{{EdgeId: "E1", StartNodeId: "N1", EndNodeId: "N2"}},
		// 授权证据随订单下发（R02-S4）：缺授权段的订单属安全前置不满足，
		// 两种契约模式下都会被适配器拒绝，夹具必须给出完整授权段与目标位姿。
		AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
			SegmentId: "SEG-E1", FromSequence: 0, ToSequence: 2,
			EntryNodeId: "N1", ExitNodeId: "N2",
		}},
		TargetPose: &rcsv1.Pose{MapId: "map-sim", FrameId: "N2", XM: 5, YM: 1},
	}
}

// TestVDA5050GatewaySessionDuplicateDropAndOutOfOrder 覆盖 VG-13：
// 类型化订单按 profile 编码发布、重复状态不重复执行、丢回执按原号查询、
// 迟到旧帧无法推进证据，最终动作计数为一次。
func TestVDA5050GatewaySessionDuplicateDropAndOutOfOrder(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})
	collector := vdaCollect(t, broker, "collect-gw-order", "rcs/sim/order/AGV-21")

	rec := simulator.NewRecorder(20261218)
	veh := simulator.NewVehicleWithSpec(simulator.VehicleSpec{ID: "AGV-21", Version: "2.1.0", StateQoS: -1, MapVersion: "a1b2c3d4e5f60718"}, "rcs/sim", broker, rec,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)))
	if err := veh.Connect(ctx); err != nil {
		t.Fatalf("仿真车辆连接失败: %v", err)
	}
	t.Cleanup(veh.Disconnect)
	waitFor(t, 5*time.Second, func() bool {
		s, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
		})
		return err == nil && s.GetMode() == rcsv1.DeviceSnapshot_AUTOMATIC
	})

	rep, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-GW-1",
		vgTypedOrder(t, "RK-GW-1")))
	if err != nil {
		t.Fatalf("类型化订单下发失败: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED ||
		rep.GetProtocolRef().GetOrderId() != "RK-GW-1" {
		t.Fatalf("订单处置/协议引用错误: %+v", rep)
	}
	waitFor(t, 5*time.Second, func() bool { return len(collector.messages()) >= 1 })
	var payload struct {
		Version       string `json:"version"`
		OrderID       string `json:"orderId"`
		OrderUpdateID int    `json:"orderUpdateId"`
		Nodes         []struct {
			NodeID       string `json:"nodeId"`
			SequenceID   int    `json:"sequenceId"`
			Released     bool   `json:"released"`
			NodePosition struct {
				MapID string `json:"mapId"`
			} `json:"nodePosition"`
			Actions []struct {
				ActionID         string `json:"actionId"`
				ActionType       string `json:"actionType"`
				ActionParameters []struct {
					Key   string `json:"key"`
					Value any    `json:"value"`
				} `json:"actionParameters"`
			} `json:"actions"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(collector.messages()[0], &payload); err != nil {
		t.Fatalf("订单报文解析失败: %v", err)
	}
	if payload.Version != "2.1.0" || payload.OrderID != "RK-GW-1" || payload.OrderUpdateID != 0 {
		t.Errorf("订单线协议版本/更新号错误: %+v", payload)
	}
	if len(payload.Nodes) != 2 || payload.Nodes[1].SequenceID != 2 || !payload.Nodes[1].Released ||
		payload.Nodes[1].NodePosition.MapID != "map-sim" {
		t.Errorf("节点序号/释放/nodePosition 错误: %+v", payload.Nodes)
	}
	if len(payload.Nodes[1].Actions) != 1 ||
		payload.Nodes[1].Actions[0].ActionID != "A-PICK-1" ||
		len(payload.Nodes[1].Actions[0].ActionParameters) != 2 {
		t.Errorf("节点动作编码错误: %+v", payload.Nodes[1].Actions)
	}
	// 动作参数保持 JSON 原类型，不得二次字符串化。
	for _, p := range payload.Nodes[1].Actions[0].ActionParameters {
		if s, ok := p.Value.(string); ok && strings.HasPrefix(strings.TrimSpace(s), "{") {
			t.Errorf("参数 %s 被二次字符串化: %v", p.Key, p.Value)
		}
	}

	// 仿真执行完成：物理动作计数为 1（重复状态帧不重复执行）。
	waitFor(t, 10*time.Second, func() bool {
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-GW-1",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})
	veh.SetFault("duplicate_state")
	time.Sleep(150 * time.Millisecond)
	veh.SetFault("")
	if got := rec.Count("action", "AGV-21"); got != 1 {
		t.Errorf("重复状态导致动作计数 %d，期望 1", got)
	}

	// 迟到旧帧（可信时间回退）不能把已成功证据推进回运行中。
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", map[string]any{
		"headerId": 999, "timestamp": "2020-01-01T00:00:00.000Z",
		"orderId": "RK-GW-1", "orderUpdateId": 0,
		"actionStates": []any{map[string]any{
			"actionId": "A-PICK-1", "actionType": "pick", "actionStatus": "RUNNING",
		}},
	})
	time.Sleep(100 * time.Millisecond)
	q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
		Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
		CommandId: "CMD-GW-1",
	})
	if err != nil || q.GetEvidence().GetState() != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("旧帧推进了执行证据: state=%s err=%v", q.GetEvidence().GetState(), err)
	}

	// 丢回执：车辆执行但终态未上报，查询保持原关联（非终态），补发终态后成功。
	veh.SetFault("drop_receipt")
	if _, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-GW-2",
		vgTypedOrder(t, "RK-GW-2"))); err != nil {
		t.Fatalf("丢回执订单下发失败: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	q2, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
		Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
		CommandId: "CMD-GW-2",
	})
	if err != nil {
		t.Fatalf("丢回执查询失败: %v", err)
	}
	if q2.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("丢回执时不应判定成功: %+v", q2.GetEvidence())
	}
	if q2.GetEvidence().GetProtocolRef().GetOrderId() != "RK-GW-2" {
		t.Errorf("丢回执时协议关联丢失: %+v", q2.GetEvidence())
	}
	// 可信补发终态：按原 actionId/orderId 上报，证据转为成功且动作仍只执行一次。
	veh.SetFault("")
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", map[string]any{
		"headerId": 1200, "orderId": "RK-GW-2", "orderUpdateId": 0,
		"actionStates": []any{map[string]any{
			"actionId": "A-PICK-1", "actionType": "pick", "actionStatus": "FINISHED",
		}},
	})
	waitFor(t, 5*time.Second, func() bool {
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-GW-2",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})
	if got := rec.Count("action", "AGV-21"); got != 2 {
		t.Errorf("两单动作计数 %d，期望 2（每单一次）", got)
	}
}

// TestVDA5050GatewayPermitRevocationZeroPublish 覆盖 VG-14：
// 许可在排队/发送前被撤销时零 MQTT 发布，恢复后独立设备可继续下发。
func TestVDA5050GatewayPermitRevocationZeroPublish(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	permit := &fakePermit{}
	client := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"AGV-21:2.1.0", "AGV-30:3.0.1"}, permit, true)
	collect21 := vdaCollect(t, broker, "collect-permit-21", "rcs/sim/order/AGV-21")
	collect30 := vdaCollect(t, broker, "collect-permit-30", "rcs/sim/v3/order/AGV-30")

	// 正常许可：AGV-21 可下发。
	rep, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-P1",
		vgTypedOrder(t, "RK-P1")))
	if err != nil || rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("许可通过时订单应下发: rep=%+v err=%v", rep, err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(collect21.messages()) >= 1 })

	// 许可撤销：AGV-30 零发布，处置 REJECTED_BEFORE_SEND。
	// AGV-30 是 3.0.1 未登记车型（地图版本能力 NONE）：本用例只验许可，
	// 不声明 revision，避免被能力门禁先行拒绝而掩盖许可码。
	permit.set(nil, status.Error(codes.FailedPrecondition, "DEVICE_FROZEN: 设备冻结等待对账"))
	order30 := vgTypedOrder(t, "RK-P2")
	order30.MapRevision = ""
	denied, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-30", "CMD-P2",
		order30))
	if err != nil {
		t.Fatalf("许可被拒应返回拒绝回复: %v", err)
	}
	if denied.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND ||
		denied.GetReason().GetCode() != "DEVICE_FROZEN" {
		t.Errorf("许可撤销处置/业务码错误: %+v", denied)
	}
	time.Sleep(150 * time.Millisecond)
	if got := len(collect30.messages()); got != 0 {
		t.Errorf("许可撤销后 AGV-30 发布 %d 条，期望 0", got)
	}

	// 恢复许可：AGV-30 可下发；AGV-21 不受影响（独立设备并行）。
	permit.set(nil, nil)
	again, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-30", "CMD-P2",
		order30))
	if err != nil || again.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("许可恢复后订单应下发: rep=%+v err=%v", again, err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(collect30.messages()) >= 1 })
	if got := len(collect21.messages()); got != 1 {
		t.Errorf("AGV-21 报文数 %d，期望 1（不受其他设备许可影响）", got)
	}
}

// TestVDA5050GatewayRestartNewSession 覆盖 VG-13 网关重启与新会话：
// 适配器重启后旧命令引用丢失（结果未知保持保护），新会话以车辆状态可信基线
// 恢复原订单关联，物理动作计数仍为 1（不重复执行）。
func TestVDA5050GatewayRestartNewSession(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	cfg := vda5050.Config{
		SiteID: "site-a", MQTTAddr: broker, Namespace: "rcs/sim", StaleAfter: 30,
		Vehicles: []vda5050.VehicleConfig{{
			ID: "AGV-21", Protocol: "2.1.0", Model: "sim-agv",
			VehicleType: "SIM-01", SupportsTypedOrder: true,
		}},
	}
	logger := slog.New(slog.NewTextHandler(nopWriter{}, nil))
	svc1 := vda5050.NewServiceWithPermit(cfg, logger, &fakePermit{})
	if err := svc1.Start(ctx, broker); err != nil {
		t.Fatalf("首实例连接失败: %v", err)
	}
	client1 := bufconnRobotClient(t, svc1)
	orders := vdaCollect(t, broker, "collect-restart-order", "rcs/sim/order/AGV-21")

	rec := simulator.NewRecorder(20261219)
	veh := simulator.NewVehicleWithSpec(simulator.VehicleSpec{ID: "AGV-21", Version: "2.1.0", StateQoS: -1, MapVersion: "a1b2c3d4e5f60718"}, "rcs/sim", broker, rec, logger)
	if err := veh.Connect(ctx); err != nil {
		t.Fatalf("仿真车辆连接失败: %v", err)
	}
	t.Cleanup(veh.Disconnect)
	waitFor(t, 5*time.Second, func() bool {
		s, err := client1.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
		})
		return err == nil && s.GetMode() == rcsv1.DeviceSnapshot_AUTOMATIC
	})
	if _, err := client1.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-RS-1",
		vgTypedOrder(t, "RK-RS-1"))); err != nil {
		t.Fatalf("订单下发失败: %v", err)
	}
	waitFor(t, 10*time.Second, func() bool {
		q, err := client1.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-RS-1",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})

	// 网关重启：停止首实例，启动新实例（新会话代次），旧命令引用不在内存。
	svc1.Stop()
	svc2 := vda5050.NewServiceWithPermit(cfg, logger, &fakePermit{})
	if err := svc2.Start(ctx, broker); err != nil {
		t.Fatalf("新实例连接失败: %v", err)
	}
	t.Cleanup(svc2.Stop)
	client2 := bufconnRobotClient(t, svc2)
	if _, err := client2.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
		Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
		CommandId: "CMD-RS-1",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("重启后旧命令应未知（保持保护），实际 err=%v", err)
	}
	if got := rec.Count("action", "AGV-21"); got != 1 {
		t.Fatalf("重启前物理动作计数=%d，期望 1", got)
	}

	// 车辆周期状态形成可信基线后，核心按原命令重试：适配器只恢复关联不重发，
	// 物理动作计数保持 1。
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", map[string]any{
		"headerId": 500, "orderId": "RK-RS-1", "orderUpdateId": 0,
		"actionStates": []any{map[string]any{
			"actionId": "A-PICK-1", "actionType": "pick", "actionStatus": "FINISHED",
		}},
	})
	time.Sleep(100 * time.Millisecond)
	resend, err := client2.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-RS-1",
		vgTypedOrder(t, "RK-RS-1")))
	if err != nil || resend.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("重启后按原命令恢复失败: rep=%+v err=%v", resend, err)
	}
	if got := len(orders.messages()); got != 1 {
		t.Errorf("重启后按原命令恢复重复发布 %d 条，期望仍为 1", got)
	}
	waitFor(t, 5*time.Second, func() bool {
		q, err := client2.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-RS-1",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED &&
			q.GetEvidence().GetProtocolRef().GetOrderId() == "RK-RS-1"
	})
	if got := rec.Count("action", "AGV-21"); got != 1 {
		t.Errorf("新会话后物理动作计数=%d，期望仍为 1", got)
	}
}

// TestVDA5050GatewayActionCapabilityGate 覆盖 D13-1-10：点/边动作按车型
// SupportsAction/ParameterKeys 校验，非法动作或参数拒绝且零发布；能力结果
// 返回完整车型动作矩阵（不只 robot*）。
func TestVDA5050GatewayActionCapabilityGate(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})
	orders := vdaCollect(t, broker, "collect-cap-order", "rcs/sim/order/AGV-21")

	caps, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
	})
	if err != nil {
		t.Fatalf("读取能力失败: %v", err)
	}
	got := make(map[string]bool)
	for _, action := range caps.GetActions() {
		got[action.GetActionType()] = true
	}
	for _, want := range []string{"robotOrder", "robotAction", "prepareRobotMap",
		"pick", "drop", "startCharging", "cancelOrder", "finishResponse"} {
		if !got[want] {
			t.Errorf("GetCapabilities 缺少动作 %q: %+v", want, caps.GetActions())
		}
	}

	orderWithAction := func(key, actionType string, params map[string]any) *rcsv1.RobotOrder {
		order := vgTypedOrder(t, key)
		action := order.Nodes[1].Actions[0]
		action.ActionType = actionType
		if params == nil {
			action.Parameters = nil
		} else {
			action.Parameters = mustStruct(t, params)
		}
		return order
	}
	// 1) 未登记动作。
	if _, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-CAP-1",
		orderWithAction("RK-CAP-1", "teleport", nil))); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("未登记动作应拒绝，实际 err=%v", err)
	}
	// 2) 已登记动作携带白名单外参数。
	if _, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-CAP-2",
		orderWithAction("RK-CAP-2", "pick",
			map[string]any{"station": "P-01", "foo": "bar"}))); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("白名单外参数应拒绝，实际 err=%v", err)
	}
	// 3) 边动作作用域不匹配（pick 只登记 node）。
	edgeOrder := vgTypedOrder(t, "RK-CAP-3")
	edgeOrder.Edges[0].Actions = []*rcsv1.DeviceAction{{
		ActionId: "E-PICK-1", ActionType: "pick",
		BlockingType: rcsv1.DeviceAction_BLOCKING_TYPE_HARD,
		Parameters:   mustStruct(t, map[string]any{"station": "P-01"}),
	}}
	if _, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-CAP-3",
		edgeOrder)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("边动作作用域不匹配应拒绝，实际 err=%v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(orders.messages()); n != 0 {
		t.Errorf("非法动作发布 %d 条，期望 0", n)
	}

	// 4) 合法动作按白名单参数下发成功。
	rep, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "AGV-21", "CMD-CAP-4",
		orderWithAction("RK-CAP-4", "pick",
			map[string]any{"station": "P-01", "container": "C-1"})))
	if err != nil || rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("合法动作应下发: rep=%+v err=%v", rep, err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(orders.messages()) >= 1 })
}

// TestVDA5050ProfileInboundStateRouting 覆盖 R01：现场 profile 主题入站时
// 设备 ID 与 serialNumber 不同（主题尾段是 state/connection），状态必须按
// 完整主题归位到正确设备；未知主题与跨车错投不推进任何设备状态。
func TestVDA5050ProfileInboundStateRouting(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	cfg := vda5050.Config{
		SiteID: "site-a", MQTTAddr: broker, Namespace: "rcs/sim",
		StaleAfter: 30, TopicLayout: "profile",
		Vehicles: []vda5050.VehicleConfig{
			{ID: "EP-1", Protocol: "2.0.0", Model: "XQE201", VehicleType: "XQE201",
				VehicleFamily: "XQE", SerialNumber: "SN-EP-1", SupportsTypedOrder: true},
			{ID: "EP-2", Protocol: "2.0.0", Model: "XQE201", VehicleType: "XQE201",
				VehicleFamily: "XQE", SerialNumber: "SN-EP-2", SupportsTypedOrder: true},
			{ID: "AGV-21", Protocol: "2.1.0", Model: "sim-agv",
				SerialNumber: "SN-21", SupportsTypedOrder: true},
			{ID: "AGV-30", Protocol: "3.0.1", Model: "sim-agv",
				SerialNumber: "SN-30", SupportsTypedOrder: true},
		},
	}
	svc := vda5050.NewServiceWithPermit(cfg,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)), &fakePermit{})
	if err := svc.Start(ctx, broker); err != nil {
		t.Fatalf("适配器连接 broker 失败: %v", err)
	}
	t.Cleanup(svc.Stop)
	client := bufconnRobotClient(t, svc)

	deviceOrder := func(deviceID string) string {
		snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: deviceID,
		})
		if err != nil {
			return ""
		}
		for _, c := range snap.GetActiveProtocolCommands() {
			if c.GetOrderId() != "" {
				return c.GetOrderId()
			}
		}
		return ""
	}
	// publish 按现场 profile 主题发布状态（serial 为空表示报文不带身份字段）。
	publish := func(clientID, topic, version, orderID, serial string, header int) {
		st := map[string]any{
			"headerId": header, "timestamp": "2026-12-20T00:00:00.000Z", "version": version,
			"orderId": orderID, "orderUpdateId": 0, "driving": false,
			"agvPosition":   map[string]any{"x": 1.5, "y": 2.5, "theta": 0.0, "mapId": "map-sim"},
			"load":          map[string]any{"loads": []any{}, "loadState": "EMPTY"},
			"operatingMode": "AUTOMATIC", "errors": []any{}, "paused": false,
		}
		if serial != "" {
			st["serialNumber"] = serial
		}
		vdaPublish(t, broker, clientID, topic, st)
	}

	// 四车型各自发布 state：设备 ID 与序列号不同，主题尾段均为 state。
	routes := []struct{ topic, deviceID, version string }{
		{"XQE/v2/EP/SN-EP-1/state", "EP-1", "2.0.0"},
		{"XQE/v2/EP/SN-EP-2/state", "EP-2", "2.0.0"},
		{"uagv/v2/LAB/SN-21/state", "AGV-21", "2.1.0"},
		{"uagv/v3/LAB/SN-30/state", "AGV-30", "3.0.1"},
	}
	for i, r := range routes {
		publish("r01-state-"+r.deviceID, r.topic, r.version, "ORD-"+r.deviceID, "", 10+i)
	}
	for _, r := range routes {
		want := "ORD-" + r.deviceID
		waitFor(t, 5*time.Second, func() bool { return deviceOrder(r.deviceID) == want })
		if got := deviceOrder(r.deviceID); got != want {
			t.Fatalf("主题 %q 未归位到设备 %s（订单 %q）", r.topic, r.deviceID, got)
		}
		snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: r.deviceID,
		})
		if err != nil {
			t.Fatalf("读取设备 %s 状态失败: %v", r.deviceID, err)
		}
		if snap.GetMode() != rcsv1.DeviceSnapshot_AUTOMATIC || snap.GetPose().GetXM() != 1.5 {
			t.Errorf("设备 %s 状态/位姿错误: mode=%v pose=%+v",
				r.deviceID, snap.GetMode(), snap.GetPose())
		}
	}

	// 跨车错投：EP-1 主题携带 EP-2 序列号 → 身份核对拒绝，两车状态均不推进。
	publish("r01-cross", "XQE/v2/EP/SN-EP-1/state", "2.0.0", "ORD-CROSS", "SN-EP-2", 90)
	// 未登记主题：任何设备都不接收。
	publish("r01-ghost", "XQE/v2/EP/SN-GHOST/state", "2.0.0", "ORD-GHOST", "", 91)
	time.Sleep(300 * time.Millisecond)
	if got := deviceOrder("EP-1"); got != "ORD-EP-1" {
		t.Errorf("跨车错投推进了 EP-1 状态: %q", got)
	}
	if got := deviceOrder("EP-2"); got != "ORD-EP-2" {
		t.Errorf("跨车错投推进了 EP-2 状态: %q", got)
	}
	for _, r := range routes {
		if got := deviceOrder(r.deviceID); got == "ORD-GHOST" {
			t.Errorf("未登记主题被记入设备 %s", r.deviceID)
		}
	}
}

// TestR0504UnregisteredProfileNoQueryNoDedup（I07/R05-04）——未登记 Factsheet 的
// 车型不得默认“可查询 + 可去重”：核心的 !query||!dedup 门禁据此冻结对账、禁止
// 按原命令 ID 重发；只有已签收车型（SIM-01）才显式声明两项能力。
func TestR0504UnregisteredProfileNoQueryNoDedup(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	cfg := vda5050.Config{
		SiteID: "site-a", MQTTAddr: broker, Namespace: "rcs/sim", StaleAfter: 30,
		Vehicles: []vda5050.VehicleConfig{{
			ID: "UNREG-1", Protocol: "2.1.0", Model: "unregistered-sim",
			SupportsTypedOrder: true,
		}},
	}
	svc := vda5050.NewServiceWithPermit(cfg,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)), &fakePermit{})
	if err := svc.Start(ctx, broker); err != nil {
		t.Fatalf("适配器连接 broker 失败: %v", err)
	}
	t.Cleanup(svc.Stop)
	client := bufconnRobotClient(t, svc)
	caps, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "UNREG-1",
	})
	if err != nil {
		t.Fatalf("读取能力失败: %v", err)
	}
	if !strings.Contains(caps.GetProfileRevision(), "factsheet=MISSING") {
		t.Errorf("未登记车型应标注 factsheet=MISSING，实际 %q", caps.GetProfileRevision())
	}
	action := func(t *testing.T, caps *rcsv1.DeviceCapabilities, name string) *rcsv1.SupportedAction {
		t.Helper()
		for _, a := range caps.GetActions() {
			if a.GetActionType() == name {
				return a
			}
		}
		t.Fatalf("能力表缺少动作 %s", name)
		return nil
	}
	for _, name := range []string{"pick", "drop", "startCharging", "finishResponse"} {
		a := action(t, caps, name)
		if a.GetCanQueryResult() || a.GetCanDeduplicate() {
			t.Errorf("未登记车型动作 %s 不得默认可查询/可去重（query=%v dedup=%v）",
				name, a.GetCanQueryResult(), a.GetCanDeduplicate())
		}
	}
	if a := action(t, caps, "robotOrder"); !a.GetCanQueryResult() || !a.GetCanDeduplicate() {
		t.Errorf("网关通道 robotOrder 的协议级查询/去重能力不应被车型降级")
	}

	// 对照：已签收 SIM-01 才显式声明两项能力。
	confirmed := startVdaServer(t, broker, "site-a", []string{"UNREG-1:2.1.0"})
	caps2, err := confirmed.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "UNREG-1",
	})
	if err != nil {
		t.Fatalf("读取已签收车型能力失败: %v", err)
	}
	pick := action(t, caps2, "pick")
	if !pick.GetCanQueryResult() || !pick.GetCanDeduplicate() {
		t.Errorf("已签收 SIM-01 的 pick 应声明可查询/可去重（query=%v dedup=%v）",
			pick.GetCanQueryResult(), pick.GetCanDeduplicate())
	}
}

// TestVDA5050GatewayEPProfile 校验 XMover EP 2.0.0：
// profile 主题、首单更新号映射、未释放尾段裁剪、endnode 与数组型参数、
// 单数 instantAction 主题。
func TestVDA5050GatewayEPProfile(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	cfg := vda5050.Config{
		SiteID: "site-a", MQTTAddr: broker, Namespace: "rcs/sim",
		StaleAfter: 30, TopicLayout: "profile",
		Vehicles: []vda5050.VehicleConfig{{
			ID: "EP-1", Protocol: "2.0.0", Model: "XQE201",
			VehicleType: "XQE201", VehicleFamily: "XQE", SerialNumber: "SN-EP-1",
			SupportsTypedOrder: true,
		}},
	}
	svc := vda5050.NewServiceWithPermit(cfg,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)), &fakePermit{})
	if err := svc.Start(ctx, broker); err != nil {
		t.Fatalf("适配器连接 broker 失败: %v", err)
	}
	t.Cleanup(svc.Stop)
	client := bufconnRobotClient(t, svc)
	caps, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "EP-1",
	})
	if err != nil {
		t.Fatalf("读取能力失败: %v", err)
	}
	if !strings.Contains(caps.GetProfileRevision(), "xmover-ep20-candidate") ||
		!strings.Contains(caps.GetProfileRevision(), "factsheet=") {
		t.Errorf("能力结果未标注 profile/Factsheet 状态: %q", caps.GetProfileRevision())
	}
	orderCollector := vdaCollect(t, broker, "collect-ep-order",
		"XQE/v2/EP/SN-EP-1/order")
	actionCollector := vdaCollect(t, broker, "collect-ep-action",
		"XQE/v2/EP/SN-EP-1/instantAction")

	order := vgTypedOrder(t, "RK-EP-1")
	// EP 2.0.0 车型未签收地图版本能力（NONE）：本用例只校验机型协议编码，
	// 不声明 revision，避免触发能力门禁；R02 由 2.1.0 主车型用例覆盖。
	order.MapRevision = ""
	// 三节点两段：base 释放到序号 2，未释放尾节点被 EP 裁剪。
	order.Nodes = append(order.Nodes, &rcsv1.RouteNode{
		NodeId: "N3", Pose: &rcsv1.Pose{MapId: "map-sim", XM: 9, YM: 1}})
	order.Edges = append(order.Edges, &rcsv1.RouteEdge{
		EdgeId: "E2", StartNodeId: "N2", EndNodeId: "N3"})
	rep, err := client.SendCommand(ctx, gatewayOrderReq("site-a", "EP-1", "CMD-EP-1", order))
	if err != nil || rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("EP 订单下发失败: rep=%+v err=%v", rep, err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(orderCollector.messages()) >= 1 })
	var payload map[string]any
	if err := json.Unmarshal(orderCollector.messages()[0], &payload); err != nil {
		t.Fatalf("EP 订单解析失败: %v", err)
	}
	if payload["version"] != "2.0.0" || payload["orderUpdateId"].(float64) != 1 {
		t.Errorf("EP 版本/首单更新号错误: %+v", payload)
	}
	if payload["msgType"] != "order" || payload["orderType"] != "PICK" {
		t.Errorf("EP 订单扩展缺失: %+v", payload)
	}
	nodes, _ := payload["nodes"].([]any)
	if len(nodes) != 2 {
		t.Errorf("EP 未释放尾段未裁剪，节点数=%d 期望 2", len(nodes))
	}
	if _, ok := payload["endnode"]; !ok {
		t.Errorf("EP 缺少 endnode 目的地扩展: %+v", payload)
	}
	if _, ok := payload["endNode"]; ok {
		t.Errorf("EP 同时输出了 endnode 与 endNode")
	}

	actReq := &rcsv1.SendCommandRequest{
		Context: vdaDeviceCtx("site-a"), Target: &rcsv1.DeviceSession{DeviceId: "EP-1"},
		CommandId: "CMD-EP-ACT", AttemptNo: 1,
		Payload: &rcsv1.SendCommandRequest_RobotAction{RobotAction: &rcsv1.DeviceAction{
			ActionType: "cancelOrder",
			Parameters: mustStruct(t, map[string]any{"cancelMode": "STOP_AT_NEXT_NODE"}),
		}},
	}
	if _, err := client.SendCommand(ctx, actReq); err != nil {
		t.Fatalf("EP 即时动作下发失败: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(actionCollector.messages()) >= 1 })
	var instant struct {
		Version string `json:"version"`
		Actions []struct {
			ActionID         string `json:"actionId"`
			ActionParameters []struct {
				Key   string `json:"key"`
				Value any    `json:"value"`
			} `json:"actionParameters"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(actionCollector.messages()[0], &instant); err != nil {
		t.Fatalf("EP 即时动作解析失败: %v", err)
	}
	if instant.Version != "2.0.0" || len(instant.Actions) != 1 ||
		instant.Actions[0].ActionID != "CMD-EP-ACT" ||
		len(instant.Actions[0].ActionParameters) != 1 {
		t.Errorf("EP 即时动作形状错误: %+v", instant)
	}
}
