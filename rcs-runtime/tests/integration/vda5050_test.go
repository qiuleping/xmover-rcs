package integration

// D11 机器人适配集成测试（嵌入式 MQTT broker + 仿真车辆 + bufconn）：
// 2.1.0/3.0.1 状态与能力归一化、订单更新稳定映射、即时动作、地图准备、
// 执行查询、重连、旧状态/非预期版本拒绝与越权拒绝。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/simulator"
	"rcs.local/runtime/internal/vda5050"
)

// startVdaServer 启动 rcs-vda5050 服务（bufconn gRPC + 嵌入式 broker），
// 返回 RobotAdapter 客户端。
func startVdaServer(t *testing.T, broker, siteID string, vehicles []string) rcsv1.RobotAdapterClient {
	t.Helper()
	cfg := vda5050.Config{SiteID: siteID, MQTTAddr: broker, Namespace: "rcs/sim", StaleAfter: 30}
	for _, v := range vehicles {
		parts := strings.Split(v, ":")
		cfg.Vehicles = append(cfg.Vehicles, vda5050.VehicleConfig{
			ID: parts[0], Protocol: parts[1], Model: "sim-agv",
			MapRevisions: []string{"map-sim"},
		})
	}
	svc := vda5050.NewService(cfg, slog.New(slog.NewTextHandler(nopWriter{}, nil)))
	if err := svc.Start(context.Background(), broker); err != nil {
		t.Fatalf("适配器连接 broker 失败: %v", err)
	}
	t.Cleanup(svc.Stop)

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

// vdaPublish 用独立客户端向指定主题发布 JSON 报文（模拟车辆/测试注入）。
func vdaPublish(t *testing.T, broker, clientID, topic string, v any) {
	t.Helper()
	opts := mqtt.NewClientOptions().AddBroker(broker).SetClientID(clientID).SetConnectTimeout(5 * time.Second)
	cl := mqtt.NewClient(opts)
	if tok := cl.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("发布客户端连接失败: %v", tok.Error())
	}
	defer cl.Disconnect(50)
	raw, _ := json.Marshal(v)
	tok := cl.Publish(topic, 1, false, raw)
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("发布 %s 失败: %v", topic, tok.Error())
	}
}

// vdaConn 发布连接报文。
func vdaConn(t *testing.T, broker, ns, deviceID, version, state string) {
	t.Helper()
	topic := ns
	if version == "3.0.1" {
		topic += "/v3"
	}
	topic += "/connection/" + deviceID
	vdaPublish(t, broker, "test-conn-"+deviceID, topic, map[string]any{
		"headerId": 1, "timestamp": "2026-12-16T00:00:00.000Z", "version": version,
		"connectionState": state,
	})
}

// vdaState 发布状态报文（测试注入，模拟车辆现场反馈）。
func vdaState(t *testing.T, broker, ns, deviceID, version string, st map[string]any) {
	t.Helper()
	topic := ns
	if version == "3.0.1" {
		topic += "/v3"
	}
	topic += "/state/" + deviceID
	base := map[string]any{
		"timestamp": "2026-12-16T00:00:00.000Z", "version": version,
		"driving": false, "load": map[string]any{"loads": []any{}, "loadState": "EMPTY"},
		"operatingMode": "AUTOMATIC", "errors": []any{}, "paused": false,
		"newBaseRequest": false,
	}
	for k, v := range st {
		base[k] = v
	}
	vdaPublish(t, broker, "test-state-"+deviceID, topic, base)
}

// vdaDeviceCtx 构造设备请求上下文。
func vdaDeviceCtx(siteID string) *rcsv1.RequestContext {
	return &rcsv1.RequestContext{SiteId: siteID, RequestId: "R-vda"}
}

// robotOrderReq 构造订单命令请求。
func robotOrderReq(siteID, deviceID, commandID string, attempt uint32,
	order *rcsv1.RobotOrder) *rcsv1.SendCommandRequest {
	return &rcsv1.SendCommandRequest{
		Context:   vdaDeviceCtx(siteID),
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID},
		CommandId: commandID,
		AttemptNo: attempt,
		Payload:   &rcsv1.SendCommandRequest_RobotOrder{RobotOrder: order},
	}
}

// TestVDA5050OrderAndRecovery 订单下发稳定映射、执行查询与重连/旧状态恢复。
func TestVDA5050OrderAndRecovery(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0", "AGV-30:3.0.1"})

	// 能力归一化：两个版本各自返回协议版本与能力矩阵。
	caps21, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
	})
	if err != nil {
		t.Fatalf("GetCapabilities 2.1.0 失败: %v", err)
	}
	if caps21.GetProtocolVersion() != "2.1.0" || len(caps21.GetActions()) == 0 {
		t.Errorf("2.1.0 能力归一化错误: %+v", caps21)
	}
	caps30, _ := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-30",
	})
	if caps30.GetProtocolVersion() != "3.0.1" {
		t.Errorf("3.0.1 能力归一化错误: %+v", caps30)
	}
	// 未配置设备拒绝。
	if _, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "nope",
	}); status.Code(err) != codes.NotFound {
		t.Errorf("未配置设备应 NotFound, got %v", err)
	}

	// 仿真车辆上线（真实 MQTT 车辆，验证重连/状态/订单全链路）。
	rec := simulator.NewRecorder(20261216)
	veh := simulator.NewVehicle("AGV-21", "2.1.0", "rcs/sim", broker, rec,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)))
	if err := veh.Connect(ctx); err != nil {
		t.Fatalf("仿真车辆连接失败: %v", err)
	}
	t.Cleanup(veh.Disconnect)
	// 等待车辆上线被适配器感知。
	waitFor(t, 5*time.Second, func() bool {
		snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
		})
		return err == nil && snap.GetSession().GetSessionGeneration() >= 1
	})

	// 订单下发：orderId=robotOrderKey、orderUpdateId=updateIndex 稳定。
	order := &rcsv1.RobotOrder{
		RobotOrderKey: "RO-AGV21-1", UpdateIndex: 0,
		Nodes: []*rcsv1.RouteNode{
			{NodeId: "N1", Pose: &rcsv1.Pose{MapId: "map-sim", FrameId: "map-sim", XM: 1, YM: 1}},
			{NodeId: "N2", Pose: &rcsv1.Pose{MapId: "map-sim", FrameId: "map-sim", XM: 5, YM: 1}},
		},
		Edges: []*rcsv1.RouteEdge{{EdgeId: "E1", StartNodeId: "N1", EndNodeId: "N2"}},
	}
	rep, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21", "CMD-O1", 1, order))
	if err != nil {
		t.Fatalf("订单下发失败: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED ||
		rep.GetProtocolRef().GetOrderId() != "RO-AGV21-1" ||
		rep.GetProtocolRef().OrderUpdateId == nil ||
		*rep.GetProtocolRef().OrderUpdateId != 0 {
		t.Fatalf("订单稳定映射错误: %+v", rep)
	}
	// 同 commandId 重试：协议引用不变（attemptNo 递增）。
	rep2, _ := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21", "CMD-O1", 2, order))
	if rep2.GetProtocolRef().GetOrderId() != "RO-AGV21-1" ||
		rep2.GetProtocolRef().OrderUpdateId == nil ||
		*rep2.GetProtocolRef().OrderUpdateId != 0 {
		t.Errorf("重试应保持稳定协议引用: %+v", rep2)
	}

	// 等待车辆执行完成 → QueryExecution SUCCEEDED（订单证据）。
	waitFor(t, 10*time.Second, func() bool {
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   vdaDeviceCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-O1",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})
	q, _ := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
		Context:   vdaDeviceCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-21"},
		CommandId: "CMD-O1",
	})
	if q.GetEvidence().GetProtocolRef().GetOrderId() != "RO-AGV21-1" {
		t.Errorf("订单证据缺失: %+v", q.GetEvidence())
	}
	// 快照订单证据：activeProtocolCommands 含当前订单。
	snap, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
	})
	foundOrder := false
	for _, ref := range snap.GetActiveProtocolCommands() {
		if ref.GetOrderId() == "RO-AGV21-1" {
			foundOrder = true
		}
	}
	if !foundOrder {
		t.Errorf("快照缺少订单证据: %+v", snap.GetActiveProtocolCommands())
	}

	// 重连：OFFLINE → 快照离线；ONLINE → 代次递增恢复。
	vdaConn(t, broker, "rcs/sim", "AGV-21", "2.1.0", "OFFLINE")
	waitFor(t, 5*time.Second, func() bool {
		s, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
		})
		return s.GetMode() == rcsv1.DeviceSnapshot_OFFLINE
	})
	genBefore := func() uint64 {
		s, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
		})
		return s.GetSession().GetSessionGeneration()
	}
	before := genBefore()
	vdaConn(t, broker, "rcs/sim", "AGV-21", "2.1.0", "ONLINE")
	waitFor(t, 5*time.Second, func() bool { return genBefore() > before })

	// 旧状态拒绝：旧 headerId 与旧订单更新号不回退快照。
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", map[string]any{
		"headerId": 1, "orderId": "OLD-ORD", "orderUpdateId": 9,
	})
	time.Sleep(50 * time.Millisecond)
	snap2, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
	})
	for _, ref := range snap2.GetActiveProtocolCommands() {
		if ref.GetOrderId() == "OLD-ORD" {
			t.Errorf("旧状态不应推进快照")
		}
	}
	// 非预期版本：2.1.0 设备收到 3.0.1 报文 → 拒绝。
	vdaState(t, broker, "rcs/sim", "AGV-21", "3.0.1", map[string]any{
		"headerId": 50, "orderId": "X-ORD", "orderUpdateId": 1,
	})
	time.Sleep(50 * time.Millisecond)
	snap3, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
	})
	for _, ref := range snap3.GetActiveProtocolCommands() {
		if ref.GetOrderId() == "X-ORD" {
			t.Errorf("非预期版本报文不应推进快照")
		}
	}
}

// TestVDA5050InstantActionAndMap 即时动作稳定 actionId 与地图准备状态核验。
func TestVDA5050InstantActionAndMap(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-30:3.0.1"})
	caps, _ := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-30",
	})
	if caps.GetProtocolVersion() != "3.0.1" {
		t.Fatalf("3.0.1 能力错误")
	}

	// 即时动作：actionId=commandId 稳定，参数经 actionParameters 下发。
	actReq := &rcsv1.SendCommandRequest{
		Context:   vdaDeviceCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-30"},
		CommandId: "CMD-ACT1",
		AttemptNo: 1,
		Payload: &rcsv1.SendCommandRequest_RobotAction{
			RobotAction: &rcsv1.DeviceAction{
				ActionType:        "lift.raise",
				ParameterSchemaId: "rcs.robot.action.v1",
				Parameters:        mustStruct(t, map[string]any{"targetFloorId": "F2"}),
			},
		},
	}
	rep, err := client.SendCommand(ctx, actReq)
	if err != nil {
		t.Fatalf("即时动作下发失败: %v", err)
	}
	if rep.GetProtocolRef().GetActionId() != "CMD-ACT1" {
		t.Fatalf("即时动作稳定 actionId 错误: %+v", rep.GetProtocolRef())
	}
	// 车辆回执：状态报文带该动作 FINISHED → SUCCEEDED。
	vdaState(t, broker, "rcs/sim", "AGV-30", "3.0.1", map[string]any{
		"headerId": 1, "orderId": "", "orderUpdateId": 0,
		"actionStates": []any{map[string]any{"actionId": "CMD-ACT1", "actionType": "lift.raise", "actionStatus": "FINISHED"}},
	})
	waitFor(t, 5*time.Second, func() bool {
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   vdaDeviceCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: "AGV-30"},
			CommandId: "CMD-ACT1",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})

	// 地图准备：登记待装载地图，车辆状态声明一致 → SUCCEEDED。
	mapReq := &rcsv1.SendCommandRequest{
		Context:   vdaDeviceCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-30"},
		CommandId: "CMD-MAP1",
		Payload: &rcsv1.SendCommandRequest_PrepareRobotMap{
			PrepareRobotMap: &rcsv1.PrepareRobotMap{
				ReleaseId: "rel-1", MapId: "map-sim", MapRevision: "r1", ArtifactId: "art-1",
			},
		},
	}
	mrep, err := client.SendCommand(ctx, mapReq)
	if err != nil {
		t.Fatalf("地图准备下发失败: %v", err)
	}
	if mrep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("地图准备应 ATTEMPTED: %+v", mrep)
	}
	// 车辆状态声明 map-sim → 装载核验完成。
	vdaState(t, broker, "rcs/sim", "AGV-30", "3.0.1", map[string]any{
		"headerId": 2, "orderId": "", "orderUpdateId": 0,
		"agvPosition": map[string]any{"x": 0, "y": 0, "theta": 0, "mapId": "map-sim"},
	})
	waitFor(t, 5*time.Second, func() bool {
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   vdaDeviceCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: "AGV-30"},
			CommandId: "CMD-MAP1",
		})
		return err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})

	// 载荷归一化：PRESENT + loadId。
	vdaState(t, broker, "rcs/sim", "AGV-30", "3.0.1", map[string]any{
		"headerId": 3, "orderId": "", "orderUpdateId": 0,
		"load": map[string]any{
			"loads":     []any{map[string]any{"loadId": "L-CART-1", "loadType": "cart", "weight": 120}},
			"loadState": "PRESENT",
		},
	})
	waitFor(t, 5*time.Second, func() bool {
		s, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-30",
		})
		return s.GetLoad().GetState() == rcsv1.ObservedLoad_PRESENT
	})
	snap, _ := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-30",
	})
	if snap.GetLoad().GetLoad().GetLoadId() != "L-CART-1" {
		t.Errorf("载荷引用归一化错误: %+v", snap.GetLoad())
	}
}

// TestVDA5050CommandGuard 越权、非机器人载荷与过期命令拒绝。
func TestVDA5050CommandGuard(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})

	// 越权站点。
	if _, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-other", RequestId: "R"}, DeviceId: "AGV-21",
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("越权应 PermissionDenied, got %v", err)
	}
	// 非机器人载荷（PeripheralAction）拒绝。
	if _, err := client.SendCommand(ctx, &rcsv1.SendCommandRequest{
		Context:   vdaDeviceCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-21"},
		CommandId: "CMD-X",
		Payload: &rcsv1.SendCommandRequest_PeripheralAction{
			PeripheralAction: &rcsv1.DeviceAction{ActionType: "gate.request_passage"},
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("外设载荷应拒绝, got %v", err)
	}
	// 过期命令拒绝外发。
	expired := robotOrderReq("site-a", "AGV-21", "CMD-EXP", 1,
		&rcsv1.RobotOrder{RobotOrderKey: "RO-EXP", UpdateIndex: 0,
			Nodes: []*rcsv1.RouteNode{{NodeId: "N1", Pose: &rcsv1.Pose{MapId: "map-sim", XM: 1, YM: 1}}}})
	expired.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
	if _, err := client.SendCommand(ctx, expired); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("过期命令应拒绝, got %v", err)
	}
}

// mustStruct 把 map 转为 protobuf Struct（构造失败即测试失败）。
func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatalf("构造 Struct 失败: %v", err)
	}
	return s
}

// nopWriter 丢弃日志输出（测试静默）。
type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
