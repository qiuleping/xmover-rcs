package integration

// D12 外设、遥测与诊断集成测试（bufconn gRPC + 内存模拟驱动）：
// 四类设施握手、动作 Schema 校验、旧会话拒绝、状态失联标记、
// 遥测批次上限与诊断查询（样本新鲜度/窗口完整性/组隔离）。

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph"
)

// startPeriphServer 启动 rcs-periph 服务（bufconn），返回 PeripheralAdapter 客户端。
func startPeriphServer(t *testing.T, siteID string, devices []string) rcsv1.PeripheralAdapterClient {
	t.Helper()
	cfg := periph.Config{SiteID: siteID, TelemetryCapacity: 8192, StaleAfter: 1}
	for _, d := range devices {
		parts := strings.Split(d, ":")
		cfg.Devices = append(cfg.Devices, periph.DeviceConfig{ID: parts[0], Kind: parts[1]})
	}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	svc, err := periph.NewService(cfg)
	if err != nil {
		t.Fatalf("构造外设服务失败: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	rcsv1.RegisterPeripheralAdapterServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接外设服务失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewPeripheralAdapterClient(conn)
}

// periphCtx 构造站点上下文。
func periphCtx(siteID string) *rcsv1.RequestContext {
	return &rcsv1.RequestContext{SiteId: siteID, RequestId: "R-periph"}
}

// periphActionReq 构造外设动作命令请求。
func periphActionReq(siteID, deviceID, commandID string, action *rcsv1.DeviceAction) *rcsv1.SendCommandRequest {
	return &rcsv1.SendCommandRequest{
		Context:   periphCtx(siteID),
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: 1},
		CommandId: commandID,
		AttemptNo: 1,
		Payload: &rcsv1.SendCommandRequest_PeripheralAction{
			PeripheralAction: action,
		},
	}
}

// waitPeriphDone 等待设施动作完成。
func waitPeriphDone(t *testing.T, client rcsv1.PeripheralAdapterClient, deviceID, commandID string) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		q, err := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   periphCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: 1},
			CommandId: commandID,
		})
		if err == nil && q.GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("设施 %s 动作 %s 未完成", deviceID, commandID)
}

// TestPeriphFourFacilitiesHandshake 四类设施模拟握手与能力矩阵。
func TestPeriphFourFacilitiesHandshake(t *testing.T) {
	ctx := context.Background()
	client := startPeriphServer(t, "site-a", []string{
		"door-01:gate", "elev-01:lift", "roll-01:conveyor", "charge-01:charger",
	})

	// 能力矩阵按设施类型：门已扩展到开门/关门/常开/常闭/维护复位。
	caps, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: "door-01",
	})
	if err != nil || len(caps.GetActions()) != 6 ||
		caps.GetActions()[0].GetActionType() != "gate.request_passage" {
		t.Fatalf("门能力错误: %v %+v", err, caps)
	}

	// 门：请求通行握手完成。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "door-01", "CMD-G1",
		&rcsv1.DeviceAction{ActionType: "gate.request_passage", ParameterSchemaId: "rcs.gate.request_passage.v1",
			Parameters: mustStruct(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})})); err != nil {
		t.Fatalf("门动作下发失败: %v", err)
	}
	waitPeriphDone(t, client, "door-01", "CMD-G1")

	// 电梯：预约楼层握手。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "elev-01", "CMD-L1",
		&rcsv1.DeviceAction{ActionType: "lift.request_floor",
			Parameters: mustStruct(t, map[string]any{"targetFloorId": "F2", "handoffId": "H1"})})); err != nil {
		t.Fatalf("电梯动作下发失败: %v", err)
	}
	waitPeriphDone(t, client, "elev-01", "CMD-L1")

	// 滚筒线：装卸交接握手（P6 起申请需带工位占用归属 vehicleId）。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "roll-01", "CMD-R1",
		&rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustStruct(t, map[string]any{"handoverId": "HV1", "loadId": "L1",
				"stationPointId": "P-01", "direction": "LOAD", "vehicleId": "AGV-1"})})); err != nil {
		t.Fatalf("滚筒线动作下发失败: %v", err)
	}
	waitPeriphDone(t, client, "roll-01", "CMD-R1")

	// 充电桩：start 保持执行中（充电中），stop 后完成。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "charge-01", "CMD-C1",
		&rcsv1.DeviceAction{ActionType: "charger.start",
			Parameters: mustStruct(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})})); err != nil {
		t.Fatalf("充电启动失败: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	q, _ := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
		Context:   periphCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "charge-01", SessionGeneration: 1},
		CommandId: "CMD-C1",
	})
	if q.GetEvidence().GetState() != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("charger.start 应保持 RUNNING, got %v", q.GetEvidence().GetState())
	}
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "charge-01", "CMD-C2",
		&rcsv1.DeviceAction{ActionType: "charger.stop",
			Parameters: mustStruct(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})})); err != nil {
		t.Fatalf("充电停止失败: %v", err)
	}
	waitPeriphDone(t, client, "charge-01", "CMD-C2")

	// 未配置设备与越权站点拒绝。
	if _, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: "nope",
	}); status.Code(err) != codes.NotFound {
		t.Errorf("未配置设备应 NotFound, got %v", err)
	}
	if _, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-other", RequestId: "R"}, DeviceId: "door-01",
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("越权站点应 PermissionDenied, got %v", err)
	}
}

// TestPeriphSchemaSessionAndStale Schema 校验、旧会话与状态失联。
func TestPeriphSchemaSessionAndStale(t *testing.T) {
	ctx := context.Background()
	client := startPeriphServer(t, "site-a", []string{"door-01:gate"})

	// Schema 校验：缺参数与非法方向拒绝。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "door-01", "CMD-G1",
		&rcsv1.DeviceAction{ActionType: "gate.request_passage",
			Parameters: mustStruct(t, map[string]any{"vehicleId": "AGV-1"})})); status.Code(err) != codes.InvalidArgument {
		t.Errorf("缺参数应拒绝, got %v", err)
	}
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "door-01", "CMD-G2",
		&rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustStruct(t, map[string]any{"handoverId": "HV1", "loadId": "L1",
				"stationPointId": "P1", "direction": "UP"})})); status.Code(err) != codes.InvalidArgument {
		t.Errorf("非法 direction 应拒绝, got %v", err)
	}
	// 未登记动作拒绝。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "door-01", "CMD-G3",
		&rcsv1.DeviceAction{ActionType: "robot.unknown", Parameters: mustStruct(t, map[string]any{})})); status.Code(err) != codes.InvalidArgument {
		t.Errorf("未登记动作应拒绝, got %v", err)
	}
	// 非外设载荷（RobotOrder）拒绝。
	if _, err := client.SendCommand(ctx, &rcsv1.SendCommandRequest{
		Context:   periphCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: "door-01", SessionGeneration: 1},
		CommandId: "CMD-G4",
		Payload: &rcsv1.SendCommandRequest_RobotOrder{
			RobotOrder: &rcsv1.RobotOrder{RobotOrderKey: "RO-1"},
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("机器人载荷应拒绝, got %v", err)
	}

	// 旧会话：sessionGeneration 不匹配 → STALE_SESSION。
	req := periphActionReq("site-a", "door-01", "CMD-G5",
		&rcsv1.DeviceAction{ActionType: "gate.request_passage",
			Parameters: mustStruct(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})})
	req.Target.SessionGeneration = 0
	if _, err := client.SendCommand(ctx, req); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(status.Convert(err).Message(), "STALE_SESSION") {
		t.Errorf("旧会话应拒绝, got %v", err)
	}

	// 状态失联：动作完成后再无活动，超过阈值标记 OFFLINE。
	if _, err := client.SendCommand(ctx, periphActionReq("site-a", "door-01", "CMD-G6",
		&rcsv1.DeviceAction{ActionType: "gate.request_passage",
			Parameters: mustStruct(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})})); err != nil {
		t.Fatalf("动作下发失败: %v", err)
	}
	waitPeriphDone(t, client, "door-01", "CMD-G6")
	time.Sleep(1100 * time.Millisecond) // StaleAfter=1s
	snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: "door-01",
	})
	if err != nil {
		t.Fatalf("查询状态失败: %v", err)
	}
	if snap.GetMode() != rcsv1.DeviceSnapshot_OFFLINE {
		t.Errorf("状态失联应标记 OFFLINE, got %v", snap.GetMode())
	}
}

// TestPeriphTelemetryAndDiagnostics 遥测批次上限、诊断查询与组隔离。
func TestPeriphTelemetryAndDiagnostics(t *testing.T) {
	ctx := context.Background()
	client := startPeriphServer(t, "site-a", []string{"door-01:gate"})

	// 遥测过载：单批 300 样本 → 仅接受 256，其余丢弃。
	big := make([]*rcsv1.TelemetrySample, 300)
	for i := range big {
		big[i] = &rcsv1.TelemetrySample{
			SubjectId: "AGV-1", MetricName: "soc",
			SampledAt: timestamppb.New(time.Now().Add(-time.Duration(300-i) * time.Second)),
			Value:     float64(i), Labels: map[string]string{"site": "site-a"},
		}
	}
	rep, err := client.ReportTelemetry(ctx, &rcsv1.ReportTelemetryRequest{
		Context: periphCtx("site-a"), BatchId: "B1", Samples: big,
	})
	if err != nil {
		t.Fatalf("遥测上报失败: %v", err)
	}
	if rep.GetAcceptedCount() != 256 || rep.GetDroppedCount() != 44 {
		t.Errorf("遥测过载处理错误: accepted=%d dropped=%d", rep.GetAcceptedCount(), rep.GetDroppedCount())
	}

	// 诊断查询：按对象/指标返回样本与最新样本时间（样本新鲜度）。
	q, err := client.QueryDiagnostics(ctx, &rcsv1.QueryDiagnosticsRequest{
		Context: periphCtx("site-a"), SubjectId: "AGV-1", MetricName: "soc",
		PageSize: 1000,
	})
	if err != nil {
		t.Fatalf("诊断查询失败: %v", err)
	}
	if len(q.GetSamples()) != 256 {
		t.Errorf("诊断样本数 %d，期望 256", len(q.GetSamples()))
	}
	if q.GetLastSampleAt() == nil {
		t.Errorf("应返回最新可信样本时间")
	}
	// 窗口完整性：from 早于存储窗口起点 → incomplete。
	q2, _ := client.QueryDiagnostics(ctx, &rcsv1.QueryDiagnosticsRequest{
		Context: periphCtx("site-a"), SubjectId: "AGV-1", MetricName: "soc",
		FromTime: timestamppb.New(time.Now().Add(-48 * time.Hour)), PageSize: 1000,
	})
	if !q2.GetIncomplete() {
		t.Errorf("早于窗口起点应 incomplete")
	}
	// 指标隔离：未上报指标无结果。
	q3, _ := client.QueryDiagnostics(ctx, &rcsv1.QueryDiagnosticsRequest{
		Context: periphCtx("site-a"), SubjectId: "AGV-1", MetricName: "temperature",
	})
	if len(q3.GetSamples()) != 0 {
		t.Errorf("指标隔离失败: %d", len(q3.GetSamples()))
	}
	// 组隔离：跨站点上报与查询拒绝。
	if _, err := client.ReportTelemetry(ctx, &rcsv1.ReportTelemetryRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-other", RequestId: "R"}, BatchId: "B2",
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("跨站点遥测应拒绝, got %v", err)
	}
}
