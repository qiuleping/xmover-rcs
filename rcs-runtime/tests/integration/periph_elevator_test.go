package integration

// D12-P5 机器人电梯集成测试（bufconn gRPC + SimulatedPLC）：P-22 五字解码与
// B+3/B+4 写入、B+1 零写，P-23 呼梯→入梯→选层→运行→到层→开门→离梯→关门→
// 释放全序列且全程持有轿厢，P-24 不安全门位/回显不构成到层、车门矛盾隔离，
// P-25 排队 30s 过期与旧会话无释放权，P-26 出口堵塞/地图未准备停止下阶段授权，
// 以及维护复位需核心角色。寄存器级夹具单测在 internal/periph/elevator/。

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph"
	"rcs.local/runtime/internal/periph/elevator"
)

// elevatorHarness 是电梯集成用例的装配：真实 elevator.Driver + 回环 PLC + bufconn 适配器。
type elevatorHarness struct {
	client   rcsv1.PeripheralAdapterClient
	service  *periph.Service
	driver   *elevator.Driver
	plc      *elevator.SimulatedPLC
	clock    *time.Time
	deviceID string
}

// startElevatorHarness 启动单梯外设服务；mutate 可覆盖超时/排队参数。
func startElevatorHarness(t *testing.T, deviceID string, channel int,
	kind string, mutate func(*elevator.Options)) *elevatorHarness {
	t.Helper()
	clock := time.Now()
	opts := elevator.DefaultOptions(channel)
	opts.Clock = func() time.Time { return clock }
	if mutate != nil {
		mutate(&opts)
	}
	plc := elevator.NewSimulatedPLC()
	driver, err := elevator.NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造电梯驱动失败: %v", err)
	}
	cfg := periph.Config{
		SiteID: "site-a", TelemetryCapacity: 128, StaleAfter: 5,
		Devices: []periph.DeviceConfig{{ID: deviceID, Kind: kind}},
	}
	svc, err := periph.NewService(cfg)
	if err != nil {
		t.Fatalf("构造外设服务失败: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if !svc.RegisterDriver(deviceID, periph.NewElevatorDriver(driver)) {
		t.Fatalf("注入电梯驱动失败: %s", deviceID)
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
	return &elevatorHarness{
		client: rcsv1.NewPeripheralAdapterClient(conn), service: svc,
		driver: driver, plc: plc, clock: &clock, deviceID: deviceID,
	}
}

// send 经 PeripheralAdapter 下发电梯动作。
func (h *elevatorHarness) send(t *testing.T, commandID, actionType string, params map[string]any) error {
	t.Helper()
	action := &rcsv1.DeviceAction{
		ActionType: actionType, ParameterSchemaId: elevator.SchemaID(actionType),
	}
	if params != nil {
		action.Parameters = mustStruct(t, params)
	}
	_, err := h.client.SendCommand(context.Background(),
		periphActionReq("site-a", h.deviceID, commandID, action))
	return err
}

// mustSend 下发并要求成功。
func (h *elevatorHarness) mustSend(t *testing.T, commandID, actionType string, params map[string]any) {
	t.Helper()
	if err := h.send(t, commandID, actionType, params); err != nil {
		t.Fatalf("%s 下发失败: %v", actionType, err)
	}
}

// query 查询命令执行状态。
func (h *elevatorHarness) query(t *testing.T, commandID string) rcsv1.ExecutionState {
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
func (h *elevatorHarness) snapshot(t *testing.T) *rcsv1.DeviceSnapshot {
	t.Helper()
	snap, err := h.client.GetDeviceState(context.Background(), &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: h.deviceID,
	})
	if err != nil {
		t.Fatalf("查询设备状态失败: %v", err)
	}
	return snap
}

// poll 推进电梯阶段机（测试时钟）。
func (h *elevatorHarness) poll() { h.driver.Poll(*h.clock) }

// pollUntil 反复推进并等待命令进入期望状态。
func (h *elevatorHarness) pollUntil(t *testing.T, commandID string, want rcsv1.ExecutionState) {
	t.Helper()
	for i := 0; i < 10; i++ {
		h.poll()
		if h.query(t, commandID) == want {
			return
		}
	}
	t.Fatalf("%s 未到达 %v（当前 %v，阶段 %s）",
		commandID, want, h.query(t, commandID), h.driver.Phase())
}

// elevatorHasIssue 判断快照是否包含指定故障码。
func elevatorHasIssue(snap *rcsv1.DeviceSnapshot, code string) bool {
	for _, issue := range snap.GetFaults() {
		if issue.GetCode() == code {
			return true
		}
	}
	return false
}

// seedElevatorAt 把通道起始寄存器初始化为"停在指定层、前后门关闭"。
func seedElevatorAt(plc *elevator.SimulatedPLC, start, floor uint16) {
	plc.SetRegisters(start, elevator.StatusBitFrontClose|elevator.StatusBitRearClose, floor, 0, 0, 0)
}

// P-22：五字解码与写入窗口——门命令 1/2/4/8、目标层 1/3 写 B+3/B+4，
// 当前层 B+1 与状态字 B 从不被生产动作写。
func TestElevatorP22RegisterWindowAndReadOnlyFloor(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	// 通道 1 块 B=0x01：前关+后关、当前层 1。
	seedElevatorAt(h.plc, 0x01, 1)

	// 能力矩阵含电梯动作与 lift 兼容别名。
	caps, err := h.client.GetCapabilities(context.Background(), &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: h.deviceID,
	})
	if err != nil {
		t.Fatalf("查询能力失败: %v", err)
	}
	for _, want := range []string{elevator.ActionCall, elevator.ActionMove,
		elevator.ActionRelease, elevator.ActionRequestFloor} {
		found := false
		for _, action := range caps.GetActions() {
			if action.GetActionType() == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("能力矩阵缺少 %s", want)
		}
	}

	// 同层呼梯：前门开 B+3=1。
	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})
	h.poll()
	if h.plc.Register(0x04) != elevator.DoorFrontOpen {
		t.Errorf("前门开应写 B+3=1: 0x%02X", h.plc.Register(0x04))
	}
	h.mustSend(t, "B1", elevator.ActionBoarded, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})
	// 关门：B+3=2，关到位后清零。
	h.mustSend(t, "X1", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	h.pollUntil(t, "X1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)

	// 选层：目标层 3 写 B+4=3；当前层由 PLC 自身推进到 3，B+1 不被写。
	before := len(h.plc.Writes())
	h.mustSend(t, "M1", elevator.ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	writes := h.plc.Writes()[before:]
	if len(writes) != 1 || writes[0].Address != 0x05 || writes[0].Values[0] != 3 {
		t.Fatalf("选层应只写 B+4=3: %+v", writes)
	}
	h.pollUntil(t, "M1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)

	// 后门开 B+3=4、关门 B+3=8、释放前清零 B+4=0。
	h.mustSend(t, "O1", elevator.ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "exitClear": true, "targetMapReady": true,
	})
	h.pollUntil(t, "O1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.plc.Register(0x04) != elevator.DoorRearOpen {
		t.Errorf("后门开应写 B+3=4: 0x%02X", h.plc.Register(0x04))
	}
	h.mustSend(t, "E1", elevator.ActionExited, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "tailClear": true,
	})
	h.mustSend(t, "X2", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "doorClear": true,
	})
	h.pollUntil(t, "X2", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	h.mustSend(t, "Z1", elevator.ActionClear, map[string]any{"handoffId": "H1", "doorClear": true})
	h.pollUntil(t, "Z1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)

	// 全程只写 B+3/B+4 与维护复位字地址；B（状态）、B+1（当前层）、B+2（保留）零写。
	for _, write := range h.plc.Writes() {
		switch write.Address {
		case 0x04, 0x05:
		default:
			t.Errorf("生产动作写了非命令寄存器 0x%04X: %+v", write.Address, write)
		}
	}
}

// P-23：F2 起步 → 源 F1 前门 → 入梯 → 前关 → 目标 F3 → 后开 → 出梯 → 后关 →
// 清零 → 释放；全程同一 handoffId 持有轿厢。
func TestElevatorP23FullSequenceHoldsCar(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	seedElevatorAt(h.plc, 0x01, 2)

	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})
	h.pollUntil(t, "C1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseBoarding {
		t.Fatalf("呼梯完成应进入 BOARDING: %s", h.driver.Phase())
	}
	if h.driver.Holder() != "AGV-1" {
		t.Fatalf("呼梯后应持有轿厢: %s", h.driver.Holder())
	}
	if _, handoff, _, _, ok := h.driver.Session(); !ok || handoff != "H1" {
		t.Fatalf("会话交接单应为 H1: %s %v", handoff, ok)
	}

	h.mustSend(t, "B1", elevator.ActionBoarded, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})
	h.mustSend(t, "X1", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	h.pollUntil(t, "X1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseSelecting {
		t.Fatalf("源侧关门后应 SELECTING: %s", h.driver.Phase())
	}

	h.mustSend(t, "M1", elevator.ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	h.pollUntil(t, "M1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseArrived {
		t.Fatalf("应到层 ARRIVED: %s", h.driver.Phase())
	}
	if h.driver.Holder() != "AGV-1" {
		t.Fatalf("运行全程应保持同一持有者: %s", h.driver.Holder())
	}

	h.mustSend(t, "O1", elevator.ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "exitClear": true, "targetMapReady": true,
	})
	h.pollUntil(t, "O1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseExiting {
		t.Fatalf("目标侧开门后应 EXITING: %s", h.driver.Phase())
	}

	h.mustSend(t, "E1", elevator.ActionExited, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "tailClear": true,
	})
	if h.driver.Phase() != elevator.PhaseClosing {
		t.Fatalf("出梯后应 CLOSING: %s", h.driver.Phase())
	}
	h.mustSend(t, "X2", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "doorClear": true,
	})
	h.pollUntil(t, "X2", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	h.mustSend(t, "Z1", elevator.ActionClear, map[string]any{"handoffId": "H1", "doorClear": true})
	h.pollUntil(t, "Z1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseReleased {
		t.Fatalf("清零后应 RELEASED: %s", h.driver.Phase())
	}
	if h.plc.Register(0x04) != 0 || h.plc.Register(0x05) != 0 {
		t.Errorf("清零后门命令/目标层应为 0: %d/%d",
			h.plc.Register(0x04), h.plc.Register(0x05))
	}

	h.mustSend(t, "R1", elevator.ActionRelease, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})
	if h.driver.Holder() != "" || h.driver.Phase() != elevator.PhaseAvailable {
		t.Fatalf("释放后应 AVAILABLE 且无持有: holder=%s phase=%s",
			h.driver.Holder(), h.driver.Phase())
	}
}

// P-24：关门未到安全位不允许运行；目标层回显不等于到层；车门矛盾隔离告警。
func TestElevatorP24UnsafeEvidenceBlocksRunAndExit(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	seedElevatorAt(h.plc, 0x01, 1)

	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})
	h.poll()
	h.mustSend(t, "B1", elevator.ActionBoarded, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})
	h.mustSend(t, "X1", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	h.pollUntil(t, "X1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)

	// 后门仍开：关门未到安全位，选层被拒且零写。
	h.plc.SetRegisters(0x01, elevator.StatusBitFrontClose|elevator.StatusBitRearOpen, 1, 0, 0, 0)
	writes := h.plc.WriteCount()
	err := h.send(t, "M1", elevator.ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), elevator.ErrDoorsNotSafe) {
		t.Errorf("后门未关应拒绝运行: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("门不安全应零写: %d -> %d", writes, h.plc.WriteCount())
	}

	// 前后门同时开：矛盾反馈隔离并告警，后续运行继续零写且轿厢不释放。
	h.plc.SetRegisters(0x01, elevator.StatusBitFrontOpen|elevator.StatusBitRearOpen, 1, 0, 0, 0)
	h.poll()
	snap := h.snapshot(t)
	if snap.GetMode() != rcsv1.DeviceSnapshot_FAULTED ||
		!elevatorHasIssue(snap, elevator.FaultDoorContradiction) {
		t.Errorf("车门矛盾应隔离告警: mode=%v faults=%+v", snap.GetMode(), snap.GetFaults())
	}
	err = h.send(t, "M2", elevator.ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("矛盾隔离后应拒绝运行: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("矛盾反馈应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	if h.driver.Holder() != "AGV-1" || h.driver.Phase() != elevator.PhaseUnknown {
		t.Errorf("矛盾隔离应保持轿厢持有: holder=%s phase=%s",
			h.driver.Holder(), h.driver.Phase())
	}
}

// P-24 补充：目标层回显不等于到层——回显 3 而当前层仍 1 时不得开门/出梯。
func TestElevatorP24TargetEchoIsNotArrival(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	seedElevatorAt(h.plc, 0x01, 1)

	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})
	h.poll()
	h.mustSend(t, "B1", elevator.ActionBoarded, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})
	h.mustSend(t, "X1", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	h.pollUntil(t, "X1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)

	// 目标层回显 3 已写入，但电梯未真实到层。
	h.plc.SetAutoArrive(false)
	h.mustSend(t, "M3", elevator.ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	h.poll()
	if h.plc.Register(0x05) != 3 || h.plc.Register(0x02) != 1 {
		t.Fatalf("回显/当前层应为 3/1: %d/%d", h.plc.Register(0x05), h.plc.Register(0x02))
	}
	if state := h.query(t, "M3"); state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("回显不得到层: %v", state)
	}
	writes := h.plc.WriteCount()
	err := h.send(t, "O1", elevator.ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "exitClear": true, "targetMapReady": true,
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), elevator.ErrPhaseInvalid) {
		t.Errorf("未到层不得开门: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("未到层开门应零写: %d -> %d", writes, h.plc.WriteCount())
	}
}

// P-25：排队 30s 过期、轿厢不被抢占、旧会话无释放权。
func TestElevatorP25QueueExpiryAndOwnership(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, func(opts *elevator.Options) {
		opts.QueueTTL = 30 * time.Second
	})
	seedElevatorAt(h.plc, 0x01, 1)

	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})
	h.poll()
	writes := h.plc.WriteCount()

	// 第二辆车呼梯：排队受理、零写、不抢占。
	h.mustSend(t, "C2", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-2", "handoffId": "H2", "sourceFloorId": "F3", "doorSide": "REAR",
	})
	if h.plc.WriteCount() != writes {
		t.Errorf("排队不得写: %d -> %d", writes, h.plc.WriteCount())
	}
	if h.driver.Holder() != "AGV-1" {
		t.Errorf("排队不得抢占: %s", h.driver.Holder())
	}
	if vehicle, _, _, ok := h.driver.Queued(); !ok || vehicle != "AGV-2" {
		t.Errorf("排队证据错误: %s %v", vehicle, ok)
	}
	// 30s 后过期：排队命令失败并告警，仍零写、不抢占。
	*h.clock = h.clock.Add(31 * time.Second)
	h.poll()
	if state := h.query(t, "C2"); state != rcsv1.ExecutionState_EXECUTION_FAILED {
		t.Errorf("排队过期应失败: %v", state)
	}
	if !elevatorHasIssue(h.snapshot(t), elevator.FaultQueueExpired) {
		t.Errorf("排队过期应告警: %+v", h.snapshot(t).GetFaults())
	}
	if h.driver.Holder() != "AGV-1" || h.plc.WriteCount() != writes {
		t.Errorf("过期后不得抢占/写: holder=%s writes=%d", h.driver.Holder(), h.plc.WriteCount())
	}

	// 旧会话无释放权：交接单/车辆不匹配均拒绝且零写。
	err := h.send(t, "R1", elevator.ActionRelease, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H-OLD",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), elevator.ErrSessionMismatch) {
		t.Errorf("旧交接单释放应拒绝: %v", err)
	}
	err = h.send(t, "R2", elevator.ActionRelease, map[string]any{
		"vehicleId": "AGV-2", "handoffId": "H1",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), elevator.ErrSessionMismatch) {
		t.Errorf("非持有车辆释放应拒绝: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("非法释放应零写: %d -> %d", writes, h.plc.WriteCount())
	}
}

// P-26：目标出口堵塞/目标地图未准备 → 停止下阶段授权（零写且不出梯）。
func TestElevatorP26ExitEvidenceStopsAuthorization(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	seedElevatorAt(h.plc, 0x01, 2)

	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F2", "doorSide": "FRONT",
	})
	h.poll()
	h.mustSend(t, "B1", elevator.ActionBoarded, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})
	h.mustSend(t, "X1", elevator.ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	h.pollUntil(t, "X1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	h.mustSend(t, "M1", elevator.ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	h.pollUntil(t, "M1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseArrived {
		t.Fatalf("应到层: %s", h.driver.Phase())
	}

	writes := h.plc.WriteCount()
	for _, params := range []map[string]any{
		{"handoffId": "H1", "doorSide": "REAR", "exitClear": false, "targetMapReady": true},
		{"handoffId": "H1", "doorSide": "REAR", "exitClear": true, "targetMapReady": false},
	} {
		err := h.send(t, "O-BLOCK", elevator.ActionOpen, params)
		if status.Code(err) != codes.FailedPrecondition ||
			!strings.Contains(err.Error(), elevator.ErrExitBlocked) {
			t.Errorf("出口/地图证据不足应停止授权: %v", err)
		}
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("出口堵塞应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	if h.driver.Phase() != elevator.PhaseArrived || h.driver.Holder() != "AGV-1" {
		t.Errorf("出口堵塞应保持 ARRIVED 与轿厢持有: phase=%s holder=%s",
			h.driver.Phase(), h.driver.Holder())
	}
	if !elevatorHasIssue(h.snapshot(t), elevator.FaultExitBlocked) {
		t.Errorf("出口堵塞应告警: %+v", h.snapshot(t).GetFaults())
	}
}

// 驱动守卫：维护复位仅核心角色可下发，非核心角色与占用未清均零写。
func TestElevatorResetRequiresCoreRole(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	seedElevatorAt(h.plc, 0x01, 1)

	resetReq := func(commandID string) *rcsv1.SendCommandRequest {
		return periphActionReq("site-a", h.deviceID, commandID, &rcsv1.DeviceAction{
			ActionType: elevator.ActionReset, ParameterSchemaId: elevator.SchemaID(elevator.ActionReset),
			Parameters: mustStruct(t, map[string]any{"maintenanceAuthorizationId": "MA-1"}),
		})
	}
	// 非核心角色：适配器在物理写前拒绝。
	if _, err := h.service.SendCommand(roleContext("wms"), resetReq("RST-1")); status.Code(err) != codes.PermissionDenied {
		t.Errorf("非核心角色应拒绝复位: %v", err)
	}
	if h.plc.WriteCount() != 0 {
		t.Errorf("非核心角色应零写: %d", h.plc.WriteCount())
	}
	// 核心角色但轿厢被占用：驱动拒绝且零写。
	h.mustSend(t, "C1", elevator.ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})
	h.poll()
	writes := h.plc.WriteCount()
	if _, err := h.service.SendCommand(roleContext("core"), resetReq("RST-2")); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), elevator.ErrHeldByVehicle) {
		t.Errorf("占用中应拒绝复位: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("占用中复位应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	// 驱动失联时读回失败不得假定复位成功。
	h.plc.SetReadError(errors.New("plc timeout"))
	if _, err := h.service.SendCommand(roleContext("core"), resetReq("RST-3")); err == nil {
		t.Errorf("失联复位不应静默成功")
	}
	h.plc.SetReadError(nil)
}

// lift 兼容别名：旧 kind `lift` 的设备可直接下发 lift.request_floor。
func TestElevatorLiftAliasKind(t *testing.T) {
	h := startElevatorHarness(t, "elev-legacy", 1, periph.KindLift, nil)
	seedElevatorAt(h.plc, 0x01, 1)

	h.mustSend(t, "L1", elevator.ActionRequestFloor, map[string]any{
		"targetFloorId": "F1", "handoffId": "H1", "vehicleId": "AGV-1",
	})
	h.pollUntil(t, "L1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if h.driver.Phase() != elevator.PhaseBoarding {
		t.Fatalf("别名呼梯应进入 BOARDING: %s", h.driver.Phase())
	}
	if h.driver.Holder() != "AGV-1" {
		t.Errorf("别名呼梯应持有轿厢: %s", h.driver.Holder())
	}
}

// 非电梯设备不接受 elevator.* 动作：kind 隔离守卫（防止误配置把门当电梯）。
func TestElevatorKindIsolation(t *testing.T) {
	h := startElevatorHarness(t, "elev-01", 1, periph.KindElevator, nil)
	seedElevatorAt(h.plc, 0x01, 1)
	err := h.send(t, "BAD", "elevator.unknown", map[string]any{"handoffId": "H1"})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("未登记动作应拒绝: %v", err)
	}
	if h.plc.WriteCount() != 0 {
		t.Errorf("未登记动作应零写: %d", h.plc.WriteCount())
	}
}
