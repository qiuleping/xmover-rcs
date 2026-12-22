package conveyor

// 输送线阶段机单测：1→2→4→清零的取放字序、许可新鲜度、车端交接与货物身份
// 守卫、第三方与停止零写、超时/堵塞/失联隔离、维护复位与 profile 清零时机。
// 验收锚点 P-27–P-30 的适配器级闭环在 tests/integration/periph_conveyor_test.go。

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// rig 是输送线单测装配：注入时钟 + 回环 PLC + 驱动。
type rig struct {
	clock  time.Time
	plc    *SimulatedPLC
	driver *Driver
}

// newRig 构造通道 1 的驱动；mutate 可覆盖 profile 与超时。
func newRig(t *testing.T, mutate func(*Options)) *rig {
	t.Helper()
	clock := time.Unix(10000, 0)
	opts := DefaultOptions(1)
	opts.Clock = func() time.Time { return clock }
	if mutate != nil {
		mutate(&opts)
	}
	plc := NewSimulatedPLC()
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造输送线驱动失败: %v", err)
	}
	return &rig{clock: clock, plc: plc, driver: driver}
}

// send 下发一个动作。
func (r *rig) send(t *testing.T, commandID, actionType string, params map[string]any) error {
	t.Helper()
	action := &rcsv1.DeviceAction{ActionType: actionType, ParameterSchemaId: SchemaID(actionType)}
	if params != nil {
		st, err := structpb.NewStruct(params)
		if err != nil {
			t.Fatalf("构造参数失败: %v", err)
		}
		action.Parameters = st
	}
	return r.driver.Send(commandID, action)
}

// mustSend 下发并要求成功。
func (r *rig) mustSend(t *testing.T, commandID, actionType string, params map[string]any) {
	t.Helper()
	if err := r.send(t, commandID, actionType, params); err != nil {
		t.Fatalf("动作 %s 应成功: %v", actionType, err)
	}
}

// poll 推进阶段机。
func (r *rig) poll() { r.driver.Poll(r.clock) }

// advance 推进测试时钟。
func (r *rig) advance(d time.Duration) { r.clock = r.clock.Add(d) }

// writes 返回 0x3C（通道 1 握手命令字）上的写入值序列。
func (r *rig) handshakeWrites() []uint16 {
	var out []uint16
	for _, w := range r.plc.Writes() {
		if w.Address == 0x3C && len(w.Values) == 1 {
			out = append(out, w.Values[0])
		}
	}
	return out
}

// requestParams 构造申请交接参数。
func requestParams(direction string) map[string]any {
	return map[string]any{
		"handoverId": "H1", "loadId": "L1", "stationPointId": "SP-1",
		"direction": direction, "vehicleId": "AGV-1",
	}
}

// sessionParams 构造驶入/退出/释放的会话参数。
func sessionParams(vehicle string) map[string]any {
	return map[string]any{
		"handoverId": "H1", "stationPointId": "SP-1", "vehicleId": vehicle,
	}
}

// leaveParams 构造退出参数（含交接证据与车尾清空）。
func leaveParams(vehicle string, transferOK, tailClear bool) map[string]any {
	return map[string]any{
		"handoverId": "H1", "stationPointId": "SP-1", "vehicleId": vehicle,
		"loadId": "L1", "transferSucceeded": transferOK, "tailClear": tailClear,
	}
}

// releaseParams 构造释放参数。
func releaseParams(vehicle string) map[string]any {
	return map[string]any{
		"handoverId": "H1", "stationPointId": "SP-1", "vehicleId": vehicle, "tailClear": true,
	}
}

// runToRunning 推进到运行阶段（申请→驶入）。
func (r *rig) runToRunning(t *testing.T, direction string) {
	t.Helper()
	r.mustSend(t, "CMD-REQ", ActionRequestTransfer, requestParams(direction))
	r.poll()
	if r.driver.Query("CMD-REQ") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("许可返回后申请应成功: %v", r.driver.Query("CMD-REQ"))
	}
	r.mustSend(t, "CMD-ENTER", ActionEnter, sessionParams("AGV-1"))
	r.poll()
	if r.driver.Phase() != PhaseRunning {
		t.Fatalf("进入回显确认后应 RUNNING: %s", r.driver.Phase())
	}
}

// runToSettled 推进到停稳阶段。
func (r *rig) runToSettled(t *testing.T, direction string) {
	t.Helper()
	r.runToRunning(t, direction)
	r.mustSend(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", true, true))
	r.poll()
	r.poll()
	if r.driver.Phase() != PhaseSettled {
		t.Fatalf("退出回显稳定后应 SETTLED: %s", r.driver.Phase())
	}
}

// TestLoadCycleHandshakeOrder 验证 P-27 取货链路字序 1→2→4→清零与阶段推进。
func TestLoadCycleHandshakeOrder(t *testing.T) {
	r := newRig(t, nil)
	r.runToRunning(t, DirectionLoad)

	r.mustSend(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", true, true))
	if r.driver.Phase() != PhaseArrived {
		t.Fatalf("写入退出后应 ARRIVED: %s", r.driver.Phase())
	}
	r.poll()
	if r.driver.Phase() != PhaseArrived {
		t.Errorf("单次回显不得直接停稳: %s", r.driver.Phase())
	}
	r.poll()
	if r.driver.Phase() != PhaseSettled {
		t.Fatalf("回显连续稳定后应 SETTLED: %s", r.driver.Phase())
	}

	r.mustSend(t, "CMD-REL", ActionRelease, releaseParams("AGV-1"))
	if r.driver.Phase() != PhaseSettled {
		t.Errorf("清零未读回前应保持 SETTLED: %s", r.driver.Phase())
	}
	r.poll()
	if r.driver.Phase() != PhaseReleased || r.driver.Holder() != "" {
		t.Errorf("清零读回后应 RELEASED 并释放工位: phase=%s holder=%s",
			r.driver.Phase(), r.driver.Holder())
	}
	if st := r.driver.Query("CMD-REL"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("释放应成功: %v", st)
	}
	want := []uint16{CommandRequestPickup, CommandEntering, CommandLeaved, CommandClear}
	got := r.handshakeWrites()
	if len(got) != len(want) {
		t.Fatalf("握手写入序列应为 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("握手写入序列应为 %v，实际 %v", want, got)
		}
	}
	if r.plc.Register(0x3C) != CommandClear {
		t.Errorf("释放后握手命令字应为 0: 0x%02X", r.plc.Register(0x3C))
	}
}

// TestUnloadCycleHandshakeOrder 验证 P-27 放货链路字序 8→2→4。
func TestUnloadCycleHandshakeOrder(t *testing.T) {
	r := newRig(t, nil)
	r.runToSettled(t, DirectionUnload)
	r.mustSend(t, "CMD-REL", ActionRelease, releaseParams("AGV-1"))
	r.poll()
	if r.driver.Phase() != PhaseReleased {
		t.Fatalf("放货链路应释放: %s", r.driver.Phase())
	}
	want := []uint16{CommandRequestDropoff, CommandEntering, CommandLeaved, CommandClear}
	got := r.handshakeWrites()
	if len(got) != len(want) {
		t.Fatalf("握手写入序列应为 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("握手写入序列应为 %v，实际 %v", want, got)
		}
	}
}

// TestStalePermissionBlocksEntry 验证 P-28：旧许可仍高时不驶入，重复请求不发新申请。
func TestStalePermissionBlocksEntry(t *testing.T) {
	r := newRig(t, func(opts *Options) { opts.PermissionTimeout = 5 * time.Second })
	r.plc.SetAutoArrive(false)
	// 上一周期遗留的允许进入仍为高电平。
	r.plc.SetRegisters(0x3B, StatusBitAllowedEnter)
	r.mustSend(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionLoad))
	r.poll()
	if st := r.driver.Query("CMD-REQ"); st == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("旧许可高电平不得视为本次许可: %v", st)
	}
	writes := r.plc.WriteCount()
	err := r.send(t, "CMD-ENTER", ActionEnter, sessionParams("AGV-1"))
	if err == nil || !strings.Contains(err.Error(), ErrPermissionPending) {
		t.Errorf("旧许可仍高应拒绝驶入: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("拒绝驶入应零写: %d -> %d", writes, r.plc.WriteCount())
	}
	// 重复申请：不重写握手、不发新申请。
	if err := r.send(t, "CMD-REQ2", ActionRequestTransfer, requestParams(DirectionLoad)); err == nil ||
		!strings.Contains(err.Error(), ErrBusy) {
		t.Errorf("申请已受理时重复请求应拒绝: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("重复请求应零写: %d -> %d", writes, r.plc.WriteCount())
	}
	// 观察到许可为低后再高，才算新鲜许可。
	r.plc.SetRegisterBits(0x3B, StatusBitAllowedEnter, false)
	r.poll()
	r.plc.SetRegisterBits(0x3B, StatusBitAllowedEnter, true)
	r.poll()
	if st := r.driver.Query("CMD-REQ"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("新鲜许可返回后申请应成功: %v", st)
	}
	r.mustSend(t, "CMD-ENTER", ActionEnter, sessionParams("AGV-1"))
}

// TestTransferEvidenceGuards 验证 P-29：车端未成功或货物身份矛盾不提交交接。
func TestTransferEvidenceGuards(t *testing.T) {
	r := newRig(t, nil)
	r.runToRunning(t, DirectionLoad)

	writes := r.plc.WriteCount()
	if err := r.send(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", false, true)); err == nil ||
		!strings.Contains(err.Error(), ErrTransferUnconfirmed) {
		t.Errorf("车端未成功应拒绝提交交接: %v", err)
	}
	if r.plc.WriteCount() != writes || r.driver.Holder() != "AGV-1" || r.driver.Phase() != PhaseRunning {
		t.Errorf("拒绝后应零写且工位仍保护: writes=%d holder=%s phase=%s",
			r.plc.WriteCount(), r.driver.Holder(), r.driver.Phase())
	}
	// 货物身份矛盾：隔离且不提交交接。
	bad := leaveParams("AGV-1", true, true)
	bad["loadId"] = "L-OTHER"
	if err := r.send(t, "CMD-LEAVE2", ActionLeave, bad); err == nil ||
		!strings.Contains(err.Error(), ErrLoadMismatch) {
		t.Errorf("货物身份矛盾应拒绝: %v", err)
	}
	if r.driver.Phase() != PhaseUnknown || r.driver.Holder() != "AGV-1" {
		t.Errorf("矛盾应隔离且工位仍保护: phase=%s holder=%s",
			r.driver.Phase(), r.driver.Holder())
	}

	// 未下发退出却回显 4：回显矛盾隔离，不提交交接。
	r2 := newRig(t, nil)
	r2.runToRunning(t, DirectionLoad)
	writes = r2.plc.WriteCount()
	r2.plc.SetRegisters(0x3C, CommandLeaved)
	r2.poll()
	if r2.driver.Phase() != PhaseUnknown || r2.driver.Holder() != "AGV-1" {
		t.Errorf("越权回显应隔离且工位仍保护: phase=%s holder=%s",
			r2.driver.Phase(), r2.driver.Holder())
	}
	if r2.plc.WriteCount() != writes {
		t.Errorf("回显矛盾不得产生写入: %d -> %d", writes, r2.plc.WriteCount())
	}
	obs := r2.driver.Observe()
	if !containsCode(obs.Faults, FaultEchoContradiction) {
		t.Errorf("应告警回显矛盾: %+v", obs.Faults)
	}
}

// TestThirdPartyAndStopGuards 验证 P-30：第三方与已驶入的停止/退出全部零写。
func TestThirdPartyAndStopGuards(t *testing.T) {
	r := newRig(t, nil)
	r.runToRunning(t, DirectionLoad)
	writes := r.plc.WriteCount()

	// 第三方停止与退出：拒绝且零写，原会话保持。
	if err := r.send(t, "CMD-STOP-X", ActionStop, sessionParams("AGV-2")); err == nil ||
		!strings.Contains(err.Error(), ErrStationHeld) {
		t.Errorf("第三方停止应拒绝: %v", err)
	}
	if err := r.send(t, "CMD-LEAVE-X", ActionLeave, leaveParams("AGV-2", true, true)); err == nil ||
		!strings.Contains(err.Error(), ErrStationHeld) {
		t.Errorf("第三方退出应拒绝: %v", err)
	}
	if r.plc.WriteCount() != writes || r.driver.Holder() != "AGV-1" {
		t.Errorf("第三方动作应零写且会话保持: writes=%d holder=%s",
			r.plc.WriteCount(), r.driver.Holder())
	}
	// 车尾未清空：不允许写 4。
	if err := r.send(t, "CMD-LEAVE-N", ActionLeave, leaveParams("AGV-1", true, false)); err == nil ||
		!strings.Contains(err.Error(), ErrTailNotClear) {
		t.Errorf("车尾未清空应拒绝退出: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("车尾未清空应零写: %d -> %d", writes, r.plc.WriteCount())
	}
	// 已驶入后直接停止：拒绝且零写，必须走退出/释放。
	if err := r.send(t, "CMD-STOP", ActionStop, sessionParams("AGV-1")); err == nil ||
		!strings.Contains(err.Error(), ErrStopNotAllowed) {
		t.Errorf("已驶入后应拒绝直接停止: %v", err)
	}
	if r.plc.WriteCount() != writes || r.driver.Phase() != PhaseRunning {
		t.Errorf("拒绝停止应零写: writes=%d phase=%s", r.plc.WriteCount(), r.driver.Phase())
	}

	// 驶入前的中止：持有者可写 0 结束申请。
	r2 := newRig(t, nil)
	r2.mustSend(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionLoad))
	r2.poll()
	r2.mustSend(t, "CMD-STOP", ActionStop, sessionParams("AGV-1"))
	if r2.driver.Phase() != PhaseReleased || r2.driver.Holder() != "" {
		t.Errorf("中止后应释放工位: phase=%s holder=%s", r2.driver.Phase(), r2.driver.Holder())
	}
	if got := r2.handshakeWrites(); len(got) != 2 || got[1] != CommandClear {
		t.Errorf("中止应写 0 清握手: %v", got)
	}
}

// TestTimeoutIsolation 验证超时进入隔离且工位仍保护。
func TestTimeoutIsolation(t *testing.T) {
	// 许可超时。
	permission := newRig(t, func(opts *Options) { opts.PermissionTimeout = 5 * time.Second })
	permission.plc.SetAutoArrive(false)
	permission.mustSend(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionLoad))
	permission.advance(6 * time.Second)
	permission.poll()
	if permission.driver.Phase() != PhaseUnknown || permission.driver.Holder() != "AGV-1" {
		t.Errorf("许可超时应隔离并保留工位: %s", permission.driver.Phase())
	}
	if !containsCode(permission.driver.Observe().Faults, FaultPermissionTimeout) {
		t.Errorf("应告警许可超时: %+v", permission.driver.Observe().Faults)
	}

	// 驶入回显超时。
	enter := newRig(t, func(opts *Options) { opts.EnterTimeout = 5 * time.Second })
	enter.mustSend(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionLoad))
	enter.poll()
	enter.mustSend(t, "CMD-ENTER", ActionEnter, sessionParams("AGV-1"))
	enter.plc.SetRegisters(0x3C, CommandClear) // PLC 未回显进入
	enter.advance(6 * time.Second)
	enter.poll()
	if enter.driver.Phase() != PhaseUnknown ||
		!containsCode(enter.driver.Observe().Faults, FaultEnterTimeout) {
		t.Errorf("驶入超时应隔离: phase=%s faults=%+v",
			enter.driver.Phase(), enter.driver.Observe().Faults)
	}

	// 到位回显超时。
	arrive := newRig(t, func(opts *Options) { opts.ArriveTimeout = 5 * time.Second })
	arrive.runToRunning(t, DirectionLoad)
	arrive.mustSend(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", true, true))
	arrive.plc.SetRegisters(0x3C, CommandEntering) // 回显停留在上一阶段
	arrive.advance(6 * time.Second)
	arrive.poll()
	if arrive.driver.Phase() != PhaseUnknown ||
		!containsCode(arrive.driver.Observe().Faults, FaultArriveTimeout) {
		t.Errorf("到位回显超时应隔离: phase=%s", arrive.driver.Phase())
	}

	// 释放清零超时。
	clear := newRig(t, func(opts *Options) { opts.ClearTimeout = 5 * time.Second })
	clear.runToSettled(t, DirectionLoad)
	clear.mustSend(t, "CMD-REL", ActionRelease, releaseParams("AGV-1"))
	clear.plc.SetRegisters(0x3C, CommandLeaved) // 清零未回读
	clear.advance(6 * time.Second)
	clear.poll()
	if clear.driver.Phase() != PhaseUnknown ||
		!containsCode(clear.driver.Observe().Faults, FaultClearTimeout) {
		t.Errorf("清零超时应隔离: phase=%s", clear.driver.Phase())
	}
}

// TestJamAndStaleFeedbackIsolation 验证堵塞与失联隔离且不自动释放工位。
func TestJamAndStaleFeedbackIsolation(t *testing.T) {
	r := newRig(t, func(opts *Options) { opts.Profile = ExtendedProfile() })
	r.plc.SetRegisters(0x3B, StatusBitCargoPresent) // 取货要求货位有货
	r.runToRunning(t, DirectionLoad)
	r.plc.SetRegisterBits(0x3B, StatusBitJam, true)
	r.poll()
	if r.driver.Phase() != PhaseUnknown || r.driver.Holder() != "AGV-1" {
		t.Errorf("堵塞应隔离并保留工位: phase=%s holder=%s", r.driver.Phase(), r.driver.Holder())
	}
	if !containsCode(r.driver.Observe().Faults, FaultJam) {
		t.Errorf("应告警堵塞: %+v", r.driver.Observe().Faults)
	}

	// 失联：读取失败时拒绝新动作且不改写工位。
	r2 := newRig(t, nil)
	r2.runToRunning(t, DirectionLoad)
	writes := r2.plc.WriteCount()
	r2.plc.SetReadError(errFail)
	if err := r2.send(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", true, true)); err == nil ||
		!strings.Contains(err.Error(), ErrFeedbackInvalid) {
		t.Errorf("失联应拒绝动作: %v", err)
	}
	if r2.plc.WriteCount() != writes || r2.driver.Holder() != "AGV-1" {
		t.Errorf("失联时应零写并保持会话: writes=%d holder=%s",
			r2.plc.WriteCount(), r2.driver.Holder())
	}
	r2.advance(10 * time.Second)
	r2.poll()
	if r2.driver.Phase() != PhaseUnknown {
		t.Errorf("反馈超期应转 UNKNOWN: %s", r2.driver.Phase())
	}
	if !containsCode(r2.driver.Observe().Faults, FaultFeedbackStale) {
		t.Errorf("应告警反馈超期: %+v", r2.driver.Observe().Faults)
	}
	r2.plc.SetReadError(nil)
}

// TestMaintenanceResetGuards 验证 P-27 复位值 0x0401/0x040F 与占用/授权守卫。
func TestMaintenanceResetGuards(t *testing.T) {
	r := newRig(t, nil)
	r.mustSend(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionLoad))
	writes := r.plc.WriteCount()

	// 缺维护授权：拒绝且零写。
	if err := r.send(t, "CMD-RST0", ActionReset, map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), ErrMaintenanceRequired) {
		t.Errorf("缺维护授权应拒绝: %v", err)
	}
	// 工位占用未清：拒绝且零写。
	if err := r.send(t, "CMD-RST1", ActionReset,
		map[string]any{"maintenanceAuthorizationId": "MA-1"}); err == nil ||
		!strings.Contains(err.Error(), ErrStationOccupied) {
		t.Errorf("占用未清应拒绝复位: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("复位拒绝应零写: %d -> %d", writes, r.plc.WriteCount())
	}

	// 合法中止清空工位后复位：写 0x0000=0x0401 并清握手。
	r.mustSend(t, "CMD-STOP", ActionStop, sessionParams("AGV-1"))
	r.mustSend(t, "CMD-RST2", ActionReset, map[string]any{"maintenanceAuthorizationId": "MA-1"})
	all := r.plc.Writes()
	if len(all) < 2 {
		t.Fatalf("复位应至少两次写入: %+v", all)
	}
	resetWrite, clearWrite := all[len(all)-2], all[len(all)-1]
	if resetWrite.Address != 0x0000 || len(resetWrite.Values) != 1 || resetWrite.Values[0] != 0x0401 {
		t.Errorf("通道 1 复位应写 0x0000=0x0401: %+v", resetWrite)
	}
	if clearWrite.Address != 0x3C || clearWrite.Values[0] != CommandClear {
		t.Errorf("复位后应清握手: %+v", clearWrite)
	}
	if r.driver.Phase() != PhaseAvailable {
		t.Errorf("复位后应回到 AVAILABLE: %s", r.driver.Phase())
	}
	if st := r.driver.Query("CMD-RST2"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("复位应成功: %v", st)
	}

	// 通道 15 复位值为 0x040F。
	if reset, err := ResetWrite(15); err != nil || reset.Values[0] != 0x040F {
		t.Errorf("通道 15 复位应为 0x040F: %+v %v", reset, err)
	}
}

// TestExtendedProfileCargoAndPosition 验证货位有货与到位位的 profile 守卫。
func TestExtendedProfileCargoAndPosition(t *testing.T) {
	// 货位有货拒绝放货。
	occupied := newRig(t, func(opts *Options) { opts.Profile = ExtendedProfile() })
	occupied.plc.SetRegisters(0x3B, StatusBitCargoPresent)
	writes := occupied.plc.WriteCount()
	if err := occupied.send(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionUnload)); err == nil ||
		!strings.Contains(err.Error(), ErrSlotOccupied) {
		t.Errorf("货位有货应拒绝放货: %v", err)
	}
	if occupied.plc.WriteCount() != writes {
		t.Errorf("货位矛盾应零写: %d -> %d", writes, occupied.plc.WriteCount())
	}

	// 货位无货拒绝取货。
	empty := newRig(t, func(opts *Options) { opts.Profile = ExtendedProfile() })
	if err := empty.send(t, "CMD-REQ", ActionRequestTransfer, requestParams(DirectionLoad)); err == nil ||
		!strings.Contains(err.Error(), ErrSlotEmpty) {
		t.Errorf("货位无货应拒绝取货: %v", err)
	}

	// 到位位未置位不得退出。
	notArrived := newRig(t, func(opts *Options) { opts.Profile = ExtendedProfile() })
	notArrived.plc.SetRegisters(0x3B, StatusBitCargoPresent)
	notArrived.runToRunning(t, DirectionLoad)
	writes = notArrived.plc.WriteCount()
	if err := notArrived.send(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", true, true)); err == nil ||
		!strings.Contains(err.Error(), ErrPhaseNotReady) {
		t.Errorf("到位未确认应拒绝退出: %v", err)
	}
	if notArrived.plc.WriteCount() != writes {
		t.Errorf("到位未确认应零写: %d -> %d", writes, notArrived.plc.WriteCount())
	}
	// 置位到位位后进入 ARRIVED，但货位仍有货（取货后应无货）→ 不提交交接。
	notArrived.plc.SetRegisterBits(0x3B, StatusBitInPosition, true)
	notArrived.poll()
	if notArrived.driver.Phase() != PhaseArrived {
		t.Fatalf("到位位置位后应 ARRIVED: %s", notArrived.driver.Phase())
	}
	if err := notArrived.send(t, "CMD-LEAVE", ActionLeave, leaveParams("AGV-1", true, true)); err == nil ||
		!strings.Contains(err.Error(), ErrCargoContradiction) {
		t.Errorf("取货后货位仍有货应拒绝提交: %v", err)
	}
	if notArrived.driver.Phase() != PhaseUnknown || notArrived.plc.WriteCount() != writes {
		t.Errorf("货位矛盾应隔离且零写: phase=%s", notArrived.driver.Phase())
	}
}

// TestClearTimingByProfile 验证清零时机按 profile：关掉清零时只读回不写。
func TestClearTimingByProfile(t *testing.T) {
	r := newRig(t, func(opts *Options) {
		opts.Profile = Profile{ID: "site.no-clear", ClearOnRelease: false}
	})
	r.runToSettled(t, DirectionLoad)
	writes := r.plc.WriteCount()
	if err := r.send(t, "CMD-REL", ActionRelease, releaseParams("AGV-1")); err == nil ||
		!strings.Contains(err.Error(), ErrHandshakeNotCleared) {
		t.Errorf("握手未清零应拒绝释放: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("无清零 profile 释放不得写寄存器: %d -> %d", writes, r.plc.WriteCount())
	}
	// 设备自身握手周期清零后，释放只读回并成功，仍不写寄存器。
	r.plc.SetRegisters(0x3C, CommandClear)
	r.mustSend(t, "CMD-REL2", ActionRelease, releaseParams("AGV-1"))
	if r.plc.WriteCount() != writes {
		t.Errorf("无清零 profile 释放应零写: %d -> %d", writes, r.plc.WriteCount())
	}
	if r.driver.Phase() != PhaseReleased {
		t.Errorf("读回清零后应 RELEASED: %s", r.driver.Phase())
	}
}

// TestDuplicateCommandIDAndIdempotency 验证同 commandId 幂等、改参拒绝。
func TestDuplicateCommandIDAndIdempotency(t *testing.T) {
	r := newRig(t, nil)
	r.mustSend(t, "CMD-1", ActionRequestTransfer, requestParams(DirectionLoad))
	writes := r.plc.WriteCount()
	if err := r.send(t, "CMD-1", ActionRequestTransfer, requestParams(DirectionLoad)); err != nil {
		t.Errorf("同 ID 同参重发应幂等: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("幂等重发不得重复写: %d -> %d", writes, r.plc.WriteCount())
	}
	if err := r.send(t, "CMD-1", ActionRequestTransfer, requestParams(DirectionUnload)); err == nil ||
		!strings.Contains(err.Error(), ErrDuplicateCommand) {
		t.Errorf("同 ID 改参应拒绝: %v", err)
	}
	if r.plc.WriteCount() != writes {
		t.Errorf("改参拒绝应零写: %d -> %d", writes, r.plc.WriteCount())
	}
	// 未知动作与缺 commandId 明确拒绝。
	if err := r.send(t, "CMD-X", "conveyor.unknown", nil); err == nil ||
		!strings.Contains(err.Error(), ErrUnknownAction) {
		t.Errorf("未登记动作应拒绝: %v", err)
	}
	if err := r.driver.Send("", &rcsv1.DeviceAction{ActionType: ActionEnter}); err == nil ||
		!strings.Contains(err.Error(), ErrInvalidRequest) {
		t.Errorf("缺 commandId 应拒绝: %v", err)
	}
}

// errFail 是模拟 PLC 失联的错误。
var errFail = errors.New("plc timeout")
