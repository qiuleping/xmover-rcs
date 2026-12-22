package integration

// D12-P6 输送线集成测试（bufconn gRPC + 回环 PLC）：P-27 1→2→4 与 8→2→4 字序、
// 复位 0x0401/0x040F 与 profile 清零时机；P-28 许可未返回/旧许可仍高时不驶入、
// 重复请求不发新申请；P-29 车端未成功或货物身份矛盾不提交交接、越权回显隔离；
// P-30 第三方与已驶入停止零写、车尾清空才允许 4。寄存器级锚点在
// internal/periph/conveyor/regs_test.go。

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

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph"
	"rcs.local/runtime/internal/periph/conveyor"
)

// conveyorHarness 是输送线集成用例的装配：真实 conveyor.Driver + 回环 PLC + bufconn 适配器。
type conveyorHarness struct {
	client   rcsv1.PeripheralAdapterClient
	service  *periph.Service
	driver   *conveyor.Driver
	plc      *conveyor.SimulatedPLC
	clock    *time.Time
	deviceID string
}

// startConveyorHarness 启动单条输送线外设服务；mutate 可覆盖 profile 与超时。
func startConveyorHarness(t *testing.T, deviceID string, channel int,
	mutate func(*conveyor.Options)) *conveyorHarness {
	t.Helper()
	clock := time.Now()
	opts := conveyor.DefaultOptions(channel)
	opts.Clock = func() time.Time { return clock }
	if mutate != nil {
		mutate(&opts)
	}
	plc := conveyor.NewSimulatedPLC()
	driver, err := conveyor.NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造输送线驱动失败: %v", err)
	}
	cfg := periph.Config{
		SiteID: "site-a", TelemetryCapacity: 128, StaleAfter: 5,
		Devices: []periph.DeviceConfig{{ID: deviceID, Kind: periph.KindConveyor}},
	}
	svc, err := periph.NewService(cfg)
	if err != nil {
		t.Fatalf("构造外设服务失败: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if !svc.RegisterDriver(deviceID, periph.NewConveyorDriver(driver)) {
		t.Fatalf("注入输送线驱动失败: %s", deviceID)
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
	return &conveyorHarness{
		client: rcsv1.NewPeripheralAdapterClient(conn), service: svc,
		driver: driver, plc: plc, clock: &clock, deviceID: deviceID,
	}
}

// send 经 PeripheralAdapter 下发输送线动作。
func (h *conveyorHarness) send(t *testing.T, commandID, actionType string, params map[string]any) error {
	t.Helper()
	action := &rcsv1.DeviceAction{
		ActionType: actionType, ParameterSchemaId: conveyor.SchemaID(actionType),
	}
	if params != nil {
		action.Parameters = mustStruct(t, params)
	}
	_, err := h.client.SendCommand(context.Background(),
		periphActionReq("site-a", h.deviceID, commandID, action))
	return err
}

// mustSend 下发并要求成功。
func (h *conveyorHarness) mustSend(t *testing.T, commandID, actionType string, params map[string]any) {
	t.Helper()
	if err := h.send(t, commandID, actionType, params); err != nil {
		t.Fatalf("动作 %s 应成功: %v", actionType, err)
	}
}

// query 查询命令执行状态。
func (h *conveyorHarness) query(t *testing.T, commandID string) rcsv1.ExecutionState {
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
func (h *conveyorHarness) snapshot(t *testing.T) *rcsv1.DeviceSnapshot {
	t.Helper()
	snap, err := h.client.GetDeviceState(context.Background(), &rcsv1.DeviceRequest{
		Context: periphCtx("site-a"), DeviceId: h.deviceID,
	})
	if err != nil {
		t.Fatalf("查询设备状态失败: %v", err)
	}
	return snap
}

// poll 推进输送线阶段机（测试时钟）。
func (h *conveyorHarness) poll() { h.driver.Poll(*h.clock) }

// handshakeWrites 返回通道握手命令字的写入值序列。
func (h *conveyorHarness) handshakeWrites() []uint16 {
	address := h.driver.Session().BlockStart + 1
	var out []uint16
	for _, w := range h.plc.Writes() {
		if w.Address == address && len(w.Values) == 1 {
			out = append(out, w.Values[0])
		}
	}
	return out
}

// conveyorHasIssue 判断快照是否包含指定故障码。
func conveyorHasIssue(snap *rcsv1.DeviceSnapshot, code string) bool {
	for _, issue := range snap.GetFaults() {
		if issue.GetCode() == code {
			return true
		}
	}
	return false
}

// conveyorRequestParams 构造申请交接参数。
func conveyorRequestParams(direction string) map[string]any {
	return map[string]any{
		"handoverId": "HV-1", "loadId": "L-1", "stationPointId": "SP-1",
		"direction": direction, "vehicleId": "AGV-1",
	}
}

// conveyorSessionParams 构造驶入/释放参数。
func conveyorSessionParams(vehicle string) map[string]any {
	return map[string]any{
		"handoverId": "HV-1", "stationPointId": "SP-1", "vehicleId": vehicle,
	}
}

// conveyorReleaseParams 构造释放参数（带车尾清空证据）。
func conveyorReleaseParams(vehicle string) map[string]any {
	return map[string]any{
		"handoverId": "HV-1", "stationPointId": "SP-1", "vehicleId": vehicle, "tailClear": true,
	}
}

// conveyorLeaveParams 构造退出参数。
func conveyorLeaveParams(vehicle string, transferOK, tailClear bool) map[string]any {
	return map[string]any{
		"handoverId": "HV-1", "stationPointId": "SP-1", "vehicleId": vehicle,
		"loadId": "L-1", "transferSucceeded": transferOK, "tailClear": tailClear,
	}
}

// runToRunning 推进到运行阶段。
func (h *conveyorHarness) runToRunning(t *testing.T, direction string) {
	t.Helper()
	h.mustSend(t, "CMD-REQ", conveyor.ActionRequestTransfer, conveyorRequestParams(direction))
	h.poll()
	if st := h.query(t, "CMD-REQ"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("许可返回后申请应成功: %v", st)
	}
	h.mustSend(t, "CMD-ENTER", conveyor.ActionEnter, conveyorSessionParams("AGV-1"))
	h.poll()
	if h.driver.Phase() != conveyor.PhaseRunning {
		t.Fatalf("进入回显确认后应 RUNNING: %s", h.driver.Phase())
	}
}

// P-27：取货 1→2→4 与放货 8→2→4 字序、复位 0x0401/0x040F、清零按 profile。
func TestConveyorP27HandshakeOrderAndReset(t *testing.T) {
	h := startConveyorHarness(t, "roll-01", 1, nil)
	h.runToRunning(t, conveyor.DirectionLoad)
	h.mustSend(t, "CMD-LEAVE", conveyor.ActionLeave, conveyorLeaveParams("AGV-1", true, true))
	h.poll()
	h.poll()
	if h.driver.Phase() != conveyor.PhaseSettled {
		t.Fatalf("回显稳定后应 SETTLED: %s", h.driver.Phase())
	}
	h.mustSend(t, "CMD-REL", conveyor.ActionRelease, conveyorReleaseParams("AGV-1"))
	h.poll()
	if h.driver.Phase() != conveyor.PhaseReleased || h.driver.Holder() != "" {
		t.Fatalf("清零读回后应 RELEASED 并释放工位: phase=%s holder=%s",
			h.driver.Phase(), h.driver.Holder())
	}
	want := []uint16{conveyor.CommandRequestPickup, conveyor.CommandEntering,
		conveyor.CommandLeaved, conveyor.CommandClear}
	got := h.handshakeWrites()
	if len(got) != len(want) {
		t.Fatalf("取货握手序列应为 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("取货握手序列应为 %v，实际 %v", want, got)
		}
	}

	// 放货方向：申请写 8。
	h2 := startConveyorHarness(t, "roll-15", 15, nil)
	h2.runToRunning(t, conveyor.DirectionUnload)
	wantUnload := []uint16{conveyor.CommandRequestDropoff, conveyor.CommandEntering}
	gotUnload := h2.handshakeWrites()
	if len(gotUnload) != len(wantUnload) || gotUnload[0] != wantUnload[0] || gotUnload[1] != wantUnload[1] {
		t.Fatalf("放货握手序列应为 %v，实际 %v", wantUnload, gotUnload)
	}

	// 维护复位：通道 15 写 0x0000=0x040F，随后清握手。
	h2.mustSend(t, "CMD-LEAVE", conveyor.ActionLeave, conveyorLeaveParams("AGV-1", true, true))
	h2.poll()
	h2.poll()
	h2.mustSend(t, "CMD-REL", conveyor.ActionRelease, conveyorReleaseParams("AGV-1"))
	h2.poll()
	if h2.driver.Holder() != "" {
		t.Fatalf("放货链路应释放工位: %s", h2.driver.Holder())
	}
	resetReq := periphActionReq("site-a", h2.deviceID, "CMD-RST", &rcsv1.DeviceAction{
		ActionType: conveyor.ActionReset, ParameterSchemaId: conveyor.SchemaID(conveyor.ActionReset),
		Parameters: mustStruct(t, map[string]any{"maintenanceAuthorizationId": "MA-1"}),
	})
	if _, err := h2.service.SendCommand(roleContext("core"), resetReq); err != nil {
		t.Fatalf("维护复位失败: %v", err)
	}
	writes := h2.plc.Writes()
	resetWrite := writes[len(writes)-2]
	clearWrite := writes[len(writes)-1]
	if resetWrite.Address != 0x0000 || len(resetWrite.Values) != 1 || resetWrite.Values[0] != 0x040F {
		t.Errorf("通道 15 复位应写 0x0000=0x040F: %+v", resetWrite)
	}
	if clearWrite.Address != 0x58 || clearWrite.Values[0] != conveyor.CommandClear {
		t.Errorf("复位后应清通道 15 握手 0x58=0: %+v", clearWrite)
	}
	if h2.driver.Phase() != conveyor.PhaseAvailable {
		t.Errorf("复位后应回到 AVAILABLE: %s", h2.driver.Phase())
	}

	// 清零时机按 profile：关掉清零时只读回、不写寄存器。
	noClear := startConveyorHarness(t, "roll-02", 2, func(opts *conveyor.Options) {
		opts.Profile = conveyor.Profile{ID: "site.no-clear", ClearOnRelease: false}
	})
	noClear.runToRunning(t, conveyor.DirectionLoad)
	noClear.mustSend(t, "CMD-LEAVE", conveyor.ActionLeave, conveyorLeaveParams("AGV-1", true, true))
	noClear.poll()
	noClear.poll()
	before := noClear.plc.WriteCount()
	err := noClear.send(t, "CMD-REL", conveyor.ActionRelease, conveyorReleaseParams("AGV-1"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrHandshakeNotCleared) {
		t.Errorf("握手未清零应拒绝释放: %v", err)
	}
	if noClear.plc.WriteCount() != before {
		t.Errorf("无清零 profile 释放应零写: %d -> %d", before, noClear.plc.WriteCount())
	}
}

// P-28：许可未返回或旧许可仍高时重复请求 → 不发新申请、不驶入。
func TestConveyorP28PermissionFreshness(t *testing.T) {
	h := startConveyorHarness(t, "roll-01", 1, func(opts *conveyor.Options) {
		opts.PermissionTimeout = 5 * time.Second
	})
	h.plc.SetAutoArrive(false)
	h.plc.SetRegisters(0x3B, conveyor.StatusBitAllowedEnter) // 上一周期遗留高电平
	h.mustSend(t, "CMD-REQ", conveyor.ActionRequestTransfer, conveyorRequestParams(conveyor.DirectionLoad))
	h.poll()
	if st := h.query(t, "CMD-REQ"); st == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("旧许可高电平不得视为本次许可: %v", st)
	}
	writes := h.plc.WriteCount()
	err := h.send(t, "CMD-ENTER", conveyor.ActionEnter, conveyorSessionParams("AGV-1"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrPermissionPending) {
		t.Errorf("旧许可仍高应拒绝驶入: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("拒绝驶入应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	// 重复请求：不发新申请、不重写握手。
	err = h.send(t, "CMD-REQ2", conveyor.ActionRequestTransfer, conveyorRequestParams(conveyor.DirectionLoad))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrBusy) {
		t.Errorf("申请已受理时重复请求应拒绝: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("重复请求应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	// 许可重新下发的低→高才可驶入。
	h.plc.SetRegisterBits(0x3B, conveyor.StatusBitAllowedEnter, false)
	h.poll()
	h.plc.SetRegisterBits(0x3B, conveyor.StatusBitAllowedEnter, true)
	h.poll()
	if st := h.query(t, "CMD-REQ"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("新鲜许可返回后申请应成功: %v", st)
	}
	h.mustSend(t, "CMD-ENTER", conveyor.ActionEnter, conveyorSessionParams("AGV-1"))
	if st := h.query(t, "CMD-ENTER"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("驶入已写出应 RUNNING: %v", st)
	}
}

// P-29：车端未成功或货物身份矛盾不提交交接；越权回显 2/4 隔离且工位仍保护。
func TestConveyorP29TransferEvidence(t *testing.T) {
	h := startConveyorHarness(t, "roll-01", 1, nil)
	h.runToRunning(t, conveyor.DirectionLoad)
	writes := h.plc.WriteCount()

	err := h.send(t, "CMD-LEAVE", conveyor.ActionLeave, conveyorLeaveParams("AGV-1", false, true))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrTransferUnconfirmed) {
		t.Errorf("车端未成功应拒绝提交交接: %v", err)
	}
	if h.plc.WriteCount() != writes || h.driver.Holder() != "AGV-1" {
		t.Errorf("拒绝后应零写且工位仍保护: writes=%d holder=%s",
			h.plc.WriteCount(), h.driver.Holder())
	}
	bad := conveyorLeaveParams("AGV-1", true, true)
	bad["loadId"] = "L-OTHER"
	err = h.send(t, "CMD-LEAVE2", conveyor.ActionLeave, bad)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrLoadMismatch) {
		t.Errorf("货物身份矛盾应拒绝: %v", err)
	}
	if h.driver.Phase() != conveyor.PhaseUnknown || h.driver.Holder() != "AGV-1" {
		t.Errorf("矛盾应隔离且工位仍保护: phase=%s holder=%s",
			h.driver.Phase(), h.driver.Holder())
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("矛盾不得产生写入: %d -> %d", writes, h.plc.WriteCount())
	}

	// 未下发退出却回显 4：隔离告警，不提交交接。
	h2 := startConveyorHarness(t, "roll-01", 1, nil)
	h2.runToRunning(t, conveyor.DirectionLoad)
	writes = h2.plc.WriteCount()
	h2.plc.SetRegisters(0x3C, conveyor.CommandLeaved)
	h2.poll()
	snap := h2.snapshot(t)
	if snap.GetMode() != rcsv1.DeviceSnapshot_FAULTED || !conveyorHasIssue(snap, conveyor.FaultEchoContradiction) {
		t.Errorf("越权回显应 FAULTED 并告警: mode=%v faults=%+v", snap.GetMode(), snap.GetFaults())
	}
	if h2.driver.Holder() != "AGV-1" || h2.plc.WriteCount() != writes {
		t.Errorf("回显矛盾应保持工位且零写: holder=%s writes=%d",
			h2.driver.Holder(), h2.plc.WriteCount())
	}
}

// P-30：第三方离开/停止零写；车尾清空才允许 4；已驶入停止零写。
func TestConveyorP30ThirdPartyAndTailClear(t *testing.T) {
	h := startConveyorHarness(t, "roll-01", 1, nil)
	h.runToRunning(t, conveyor.DirectionLoad)
	writes := h.plc.WriteCount()

	err := h.send(t, "CMD-STOP-X", conveyor.ActionStop, conveyorSessionParams("AGV-2"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrStationHeld) {
		t.Errorf("第三方停止应拒绝: %v", err)
	}
	err = h.send(t, "CMD-LEAVE-X", conveyor.ActionLeave, conveyorLeaveParams("AGV-2", true, true))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrStationHeld) {
		t.Errorf("第三方退出应拒绝: %v", err)
	}
	if h.plc.WriteCount() != writes || h.driver.Holder() != "AGV-1" {
		t.Errorf("第三方动作应零写且会话保持: writes=%d holder=%s",
			h.plc.WriteCount(), h.driver.Holder())
	}
	// 车尾未清空：不允许写 4。
	err = h.send(t, "CMD-LEAVE-N", conveyor.ActionLeave, conveyorLeaveParams("AGV-1", true, false))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrTailNotClear) {
		t.Errorf("车尾未清空应拒绝退出: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("车尾未清空应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	// 已驶入后直接停止：拒绝且零写。
	err = h.send(t, "CMD-STOP", conveyor.ActionStop, conveyorSessionParams("AGV-1"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrStopNotAllowed) {
		t.Errorf("已驶入后应拒绝直接停止: %v", err)
	}
	if h.plc.WriteCount() != writes || h.driver.Phase() != conveyor.PhaseRunning {
		t.Errorf("拒绝停止应零写: writes=%d phase=%s", h.plc.WriteCount(), h.driver.Phase())
	}

	// 驶入前中止：持有者可清零释放；复位仍要求核心角色。
	err = h.send(t, "CMD-REL-N", conveyor.ActionRelease, conveyorReleaseParams("AGV-1"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), conveyor.ErrPhaseNotReady) {
		t.Errorf("未停稳不得释放: %v", err)
	}
	resetReq := periphActionReq("site-a", h.deviceID, "CMD-RST", &rcsv1.DeviceAction{
		ActionType: conveyor.ActionReset, ParameterSchemaId: conveyor.SchemaID(conveyor.ActionReset),
		Parameters: mustStruct(t, map[string]any{"maintenanceAuthorizationId": "MA-1"}),
	})
	writes = h.plc.WriteCount()
	if _, err := h.service.SendCommand(roleContext("wms"), resetReq); status.Code(err) != codes.PermissionDenied {
		t.Errorf("非核心角色应拒绝复位: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("非核心角色应零写: %d -> %d", writes, h.plc.WriteCount())
	}
	if _, err := h.service.SendCommand(roleContext("core"), resetReq); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), conveyor.ErrStationOccupied) {
		t.Errorf("占用未清应拒绝复位: %v", err)
	}
	if h.plc.WriteCount() != writes {
		t.Errorf("占用未清应零写: %d -> %d", writes, h.plc.WriteCount())
	}
}
