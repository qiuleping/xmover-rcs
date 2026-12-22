package integration

// D12-P4 电动门集成测试（bufconn gRPC + SimulatedPLC）：P-18 开到位/矛盾/故障
// 不放行、P-19 两车争门与车尾/失联零违规关门、P-20 waitClosed 异步受理不提前
// 成功、P-21 维护复位角色与占用守卫。寄存器级锚点 P-16/P-17 在
// internal/periph/gate/regs_test.go。

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph"
	"rcs.local/runtime/internal/periph/gate"
)

// gateHarness 是门集成用例的装配：真实 gate.Driver + 回环 PLC + bufconn 适配器。
type gateHarness struct {
	client   rcsv1.PeripheralAdapterClient
	service  *periph.Service
	driver   *gate.Driver
	plc      *gate.SimulatedPLC
	clock    *time.Time
	deviceID string
}

// startGateHarness 启动单门外设服务；mutate 可覆盖超时/清零等参数。
func startGateHarness(t *testing.T, deviceID string, channel int, mutate func(*gate.Options)) *gateHarness {
	t.Helper()
	clock := time.Now()
	opts := gate.DefaultOptions(channel)
	opts.Clock = func() time.Time { return clock }
	if mutate != nil {
		mutate(&opts)
	}
	plc := gate.NewSimulatedPLC()
	driver, err := gate.NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造门驱动失败: %v", err)
	}
	cfg := periph.Config{
		SiteID: "site-a", TelemetryCapacity: 128, StaleAfter: 5,
		Devices: []periph.DeviceConfig{{ID: deviceID, Kind: periph.KindGate}},
	}
	svc, err := periph.NewService(cfg)
	if err != nil {
		t.Fatalf("构造外设服务失败: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if !svc.RegisterDriver(deviceID, periph.NewGateDriver(driver)) {
		t.Fatalf("注入门驱动失败: %s", deviceID)
	}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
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
	return &gateHarness{
		client: rcsv1.NewPeripheralAdapterClient(conn), service: svc,
		driver: driver, plc: plc, clock: &clock, deviceID: deviceID,
	}
}

// send 经 PeripheralAdapter 下发门动作。
func (h *gateHarness) send(t *testing.T, commandID, actionType string, params map[string]any) error {
	t.Helper()
	action := &rcsv1.DeviceAction{
		ActionType: actionType, ParameterSchemaId: gate.SchemaID(actionType),
	}
	if params != nil {
		action.Parameters = mustStruct(t, params)
	}
	_, err := h.client.SendCommand(context.Background(),
		periphActionReq("site-a", h.deviceID, commandID, action))
	return err
}

// query 查询命令执行状态。
func (h *gateHarness) query(t *testing.T, commandID string) rcsv1.ExecutionState {
	t.Helper()
	reply, err := h.client.QueryExecution(context.Background(), &rcsv1.QueryExecutionRequest{
		Context:   periphCtx("site-a"),
		Target:    &rcsv1.DeviceSession{DeviceId: h.deviceID, SessionGeneration: 1},
		CommandId: commandID,
	})
	if err != nil {
		t.Fatalf("查询命令失败: %v", err)
	}
	return reply.GetEvidence().GetState()
}

// snapshot 查询设备快照。
func (h *gateHarness) snapshot(t *testing.T) *rcsv1.DeviceSnapshot {
	t.Helper()
	snap, err := h.client.GetDeviceState(context.Background(), &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: h.deviceID,
	})
	if err != nil {
		t.Fatalf("查询设备状态失败: %v", err)
	}
	return snap
}

// poll 推进门阶段机（测试时钟）。
func (h *gateHarness) poll() { h.driver.Poll(*h.clock) }

// gateHasIssue 判断快照是否包含指定故障码。
func gateHasIssue(snap *rcsv1.DeviceSnapshot, code string) bool {
	for _, issue := range snap.GetFaults() {
		if issue.GetCode() == code {
			return true
		}
	}
	return false
}

// roleContext 构造带 mTLS 角色身份的直接调用上下文（不经网络）。
func roleContext(role string) context.Context {
	cert := &x509.Certificate{
		Subject: pkix.Name{CommonName: "rcs-api", OrganizationalUnit: []string{role}},
	}
	return peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}},
		},
	})
}

// P-18：开回执成功但限位未到不放行；限位同 1 或故障位 1 隔离告警。
func TestGateP18OpenEvidenceAndFaultIsolation(t *testing.T) {
	h := startGateHarness(t, "door-01", 1, func(opts *gate.Options) {
		opts.OpenTimeout = 5 * time.Second
	})
	h.plc.SetAutoArrive(false) // 写入开门命令，但 PLC 不推进开到位

	if err := h.send(t, "CMD-OPEN", gate.ActionOpen,
		map[string]any{"passageResourceId": "gate-1"}); err != nil {
		t.Fatalf("开门下发失败: %v", err)
	}
	if state := h.query(t, "CMD-OPEN"); state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("开回执成功但限位未到应 RUNNING: %v", state)
	}
	h.poll()
	if state := h.query(t, "CMD-OPEN"); state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("限位未到不得放行: %v", state)
	}

	// 超时：命令结果未知，快照告警，且不得出现可通行证据。
	*h.clock = h.clock.Add(6 * time.Second)
	h.poll()
	if state := h.query(t, "CMD-OPEN"); state != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("开门超时应 UNKNOWN: %v", state)
	}
	snap := h.snapshot(t)
	if snap.GetMode() != rcsv1.DeviceSnapshot_FAULTED || !gateHasIssue(snap, gate.FaultOpenTimeout) {
		t.Errorf("开门超时应 FAULTED 并告警: mode=%v faults=%+v", snap.GetMode(), snap.GetFaults())
	}

	// 开/关限位同时为 1：矛盾反馈隔离，不放行。
	h.plc.SetRegisters(0x1A, 0x000C, 0x0001)
	h.poll()
	snap = h.snapshot(t)
	if snap.GetMode() != rcsv1.DeviceSnapshot_FAULTED || !gateHasIssue(snap, gate.FaultLimitContradiction) {
		t.Errorf("限位矛盾应隔离告警: mode=%v faults=%+v", snap.GetMode(), snap.GetFaults())
	}

	// 故障位优先于开到位：同样不得放行。
	h.plc.SetRegisters(0x1A, 0x0005, 0x0001)
	h.poll()
	snap = h.snapshot(t)
	if !gateHasIssue(snap, gate.FaultBit) {
		t.Errorf("故障位应告警: %+v", snap.GetFaults())
	}
}

// P-19：两车争门、车尾未清空、门区失联 → 原会话持有且零违规关门。
func TestGateP19SessionHoldAndZeroIllegalClose(t *testing.T) {
	h := startGateHarness(t, "door-01", 1, nil)
	if err := h.send(t, "CMD-P1", gate.ActionRequestPassage,
		map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"}); err != nil {
		t.Fatalf("首车通行失败: %v", err)
	}
	h.poll()
	if h.driver.Holder() != "AGV-1" || h.driver.Phase() != gate.PhaseOccupied {
		t.Fatalf("首车应持有通道: holder=%s phase=%s", h.driver.Holder(), h.driver.Phase())
	}

	// 第二辆车争门：拒绝且零写，原会话保持。
	writes := h.plc.WriteCount()
	err := h.send(t, "CMD-P2", gate.ActionRequestPassage,
		map[string]any{"vehicleId": "AGV-2", "passageResourceId": "gate-1"})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), gate.ErrHeldBySession) {
		t.Errorf("第二辆车应被拒绝: %v", err)
	}
	if h.driver.Holder() != "AGV-1" || h.plc.WriteCount() != writes {
		t.Errorf("原会话应持有且零写: holder=%s writes=%d/%d",
			h.driver.Holder(), h.plc.WriteCount(), writes)
	}

	// 车尾未清空：没有通道清空证据时拒绝关门且零写。
	err = h.send(t, "CMD-C1", gate.ActionClose,
		map[string]any{"passageResourceId": "gate-1", "channelClear": false})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), gate.ErrChannelNotClear) {
		t.Errorf("车尾未清空应拒绝关门: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("车尾未清空应零写: %d -> %d", writes, h.plc.WriteCount())
	}

	// 门区失联：读取失败时拒绝关门，原会话保持且零写。
	h.plc.SetReadError(errors.New("plc timeout"))
	err = h.send(t, "CMD-C2", gate.ActionClose,
		map[string]any{"passageResourceId": "gate-1", "channelClear": true})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), gate.ErrFeedbackInvalid) {
		t.Errorf("门区失联应拒绝关门: %v", err)
	}
	if h.plc.WriteCount() != writes || h.driver.Holder() != "AGV-1" {
		t.Errorf("失联时应保持原会话且零写: writes=%d holder=%s", h.plc.WriteCount(), h.driver.Holder())
	}
	h.plc.SetReadError(nil)
	h.poll()
	if h.driver.Holder() != "AGV-1" {
		t.Errorf("失联恢复后仍应保持原会话: %s", h.driver.Holder())
	}
}

// P-20：waitClosed=false 异步受理，但阶段不得提前成功。
func TestGateP20WaitClosedAsyncDoesNotSucceedEarly(t *testing.T) {
	h := startGateHarness(t, "door-01", 1, nil)
	if err := h.send(t, "CMD-P1", gate.ActionRequestPassage,
		map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"}); err != nil {
		t.Fatalf("通行失败: %v", err)
	}
	h.poll()

	h.plc.SetAutoArrive(false) // 关门命令已受理，物理限位尚未到位
	if err := h.send(t, "CMD-C1", gate.ActionClose, map[string]any{
		"passageResourceId": "gate-1", "channelClear": true, "waitClosed": false,
	}); err != nil {
		t.Fatalf("异步关门受理失败: %v", err)
	}
	if state := h.query(t, "CMD-C1"); state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("异步受理应保持 RUNNING: %v", state)
	}
	h.poll()
	if state := h.query(t, "CMD-C1"); state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("限位未到不得提前成功: %v", state)
	}

	// 关到位后仍需清零读回：第一次读回只进入 CLEARING。
	h.plc.SetRegisters(0x1A, 0x0008, 0x0002)
	h.poll()
	if state := h.query(t, "CMD-C1"); state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("关到位但清零未读回应保持 RUNNING: %v", state)
	}
	h.poll()
	if state := h.query(t, "CMD-C1"); state != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("清零读回后才应成功: %v", state)
	}
	if h.plc.Register(0x1B) != gate.CommandClear {
		t.Errorf("关门完成后命令字应清零: 0x%04X", h.plc.Register(0x1B))
	}
}

// P-21：门复位通道 10 / RemoteIO reset；非维护角色与占用未清 → 零写。
func TestGateP21MaintenanceResetGuards(t *testing.T) {
	h := startGateHarness(t, "door-10", 10, nil)
	if err := h.send(t, "CMD-P1", gate.ActionRequestPassage,
		map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-10"}); err != nil {
		t.Fatalf("通行失败: %v", err)
	}
	h.poll()

	resetReq := func() *rcsv1.SendCommandRequest {
		return periphActionReq("site-a", h.deviceID, "CMD-RST", &rcsv1.DeviceAction{
			ActionType: gate.ActionReset, ParameterSchemaId: gate.SchemaID(gate.ActionReset),
			Parameters: mustStruct(t, map[string]any{"maintenanceAuthorizationId": "MA-1"}),
		})
	}
	writes := h.plc.WriteCount()
	// 非维护角色：适配器在物理写前拒绝。
	if _, err := h.service.SendCommand(roleContext("wms"), resetReq()); status.Code(err) != codes.PermissionDenied {
		t.Errorf("非维护角色应拒绝: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("非维护角色应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	// 维护角色但通道未清空：门驱动拒绝且零写。
	if _, err := h.service.SendCommand(roleContext("core"), resetReq()); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), gate.ErrChannelNotClear) {
		t.Errorf("占用未清应拒绝复位: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("占用未清应零写: %d -> %d", writes, h.plc.WriteCount())
	}

	// 合法关门清空后，核心维护复位写 0x0000=0x020A。
	if err := h.send(t, "CMD-C1", gate.ActionClose,
		map[string]any{"passageResourceId": "gate-10", "channelClear": true}); err != nil {
		t.Fatalf("关门失败: %v", err)
	}
	h.poll()
	h.poll()
	if h.driver.Holder() != "" {
		t.Fatalf("关门后通道应清空: %s", h.driver.Holder())
	}
	if _, err := h.service.SendCommand(roleContext("core"), resetReq()); err != nil {
		t.Fatalf("维护复位失败: %v", err)
	}
	last := h.plc.Writes()[len(h.plc.Writes())-1]
	if last.Address != 0x0000 || len(last.Values) != 1 || last.Values[0] != 0x020A {
		t.Errorf("通道 10 复位应写 0x0000=0x020A: %+v", last)
	}
	if h.driver.Phase() != gate.PhaseAvailable {
		t.Errorf("复位后应回到 AVAILABLE: %s", h.driver.Phase())
	}
}

// P-21 补充：RemoteIO 复位清输出 [0,0] 且无虚构故障位。
func TestGateP21RemoteIOReset(t *testing.T) {
	h := startGateHarness(t, "door-io", gate.RemoteIOChannel, nil)
	if err := h.send(t, "CMD-OPEN", gate.ActionOpen,
		map[string]any{"passageResourceId": "gate-io"}); err != nil {
		t.Fatalf("RemoteIO 开门失败: %v", err)
	}
	h.poll()
	if h.driver.Phase() != gate.PhasePassable {
		t.Fatalf("RemoteIO 开门应可通行: %s", h.driver.Phase())
	}
	if _, ok := h.driver.LastFeedback(); !ok {
		t.Fatalf("RemoteIO 应有反馈")
	}
	fb, _ := h.driver.LastFeedback()
	if fb.FaultObservable {
		t.Errorf("RemoteIO 不应虚构故障位: %+v", fb)
	}
	resetReq := periphActionReq("site-a", h.deviceID, "CMD-RST", &rcsv1.DeviceAction{
		ActionType: gate.ActionReset, ParameterSchemaId: gate.SchemaID(gate.ActionReset),
		Parameters: mustStruct(t, map[string]any{"maintenanceAuthorizationId": "MA-1"}),
	})
	if _, err := h.service.SendCommand(roleContext("core"), resetReq); err != nil {
		t.Fatalf("RemoteIO 复位失败: %v", err)
	}
	writes := h.plc.Writes()
	last := writes[len(writes)-1]
	if last.Address != 0x3008 || len(last.Values) != 2 ||
		last.Values[0] != 0 || last.Values[1] != 0 ||
		last.Function != 0x10 {
		t.Errorf("RemoteIO 复位应 FC16 写 0x3008=[0,0]: %+v", last)
	}
}
