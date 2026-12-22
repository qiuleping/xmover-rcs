package periph

// 货物提升机模拟驱动单测（D12-P7 前置）：地址块 0x6D–0x80、通道 1–4、
// 9 个设备阶段、B+1 只读、moveTrigger 两种语义、出口预授权零写与
// 拒绝类请求零寄存器写。对应 24 §8 / §11 P-31–P-34 与 §8-6/§8-7 候选锚点。

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// newTestCargoLift 构造指定通道与 moveTrigger 的提升机模拟驱动。
func newTestCargoLift(t *testing.T, channel int, moveTrigger string) *cargoLiftDriver {
	t.Helper()
	return newCargoLiftDriver(&DeviceConfig{
		ID: "clift-01", Kind: KindCargoLift, Channel: channel, MoveTrigger: moveTrigger,
	})
}

// cargoParamsOf 构造动作参数字典。
func cargoParamsOf(t *testing.T, kv map[string]any) *structpb.Struct {
	t.Helper()
	params, err := structpb.NewStruct(kv)
	if err != nil {
		t.Fatalf("构造参数失败: %v", err)
	}
	return params
}

// sendCargo 下发提升机动作并等待完成（同通道串行，必须先完成再下一步）。
func sendCargo(t *testing.T, d *cargoLiftDriver, commandID, actionType string, kv map[string]any) {
	t.Helper()
	err := d.Send(commandID, &rcsv1.DeviceAction{ActionType: actionType, Parameters: cargoParamsOf(t, kv)})
	if err != nil {
		t.Fatalf("动作 %s 失败: %v", actionType, err)
	}
	waitDone(t, d, commandID)
}

// TestCargoLiftProfileAddressing 校验通道 1–4 地址块、复位字与非法 profile 拒绝。
func TestCargoLiftProfileAddressing(t *testing.T) {
	wantBase := map[int]int{1: 0x6D, 2: 0x72, 3: 0x77, 4: 0x7C}
	for channel, base := range wantBase {
		profile := CargoLiftProfile{Channel: channel, MoveTrigger: MoveTriggerOnExit}
		if err := validateCargoLiftProfile(profile); err != nil {
			t.Fatalf("通道 %d 应合法: %v", channel, err)
		}
		if got := profile.BaseAddress(); got != base {
			t.Errorf("通道 %d 块起点 0x%02X，期望 0x%02X", channel, got, base)
		}
		if got, want := profile.ResetRegister(), 0x0600+channel; got != want {
			t.Errorf("通道 %d 复位字 0x%04X，期望 0x%04X", channel, got, want)
		}
		// B+1 当前层地址必须是块起点+1（只读语义由写入侧保证）。
		if got, want := profile.address(cargoRegCurrentFloor), base+1; got != want {
			t.Errorf("通道 %d 当前层地址 0x%02X，期望 0x%02X", channel, got, want)
		}
	}
	// 非法通道与非法 moveTrigger 必须在启用阶段拒绝（零网络写）。
	for _, bad := range []CargoLiftProfile{
		{Channel: 0, MoveTrigger: MoveTriggerOnExit},
		{Channel: 5, MoveTrigger: MoveTriggerOnExit},
		{Channel: 1, MoveTrigger: "AUTO"},
		{Channel: 1, MoveTrigger: ""},
	} {
		if err := validateCargoLiftProfile(bad); err == nil {
			t.Errorf("profile %+v 应被拒绝", bad)
		}
	}
}

// TestCargoLiftConfigParsing 校验设施清单解析：cargoLift 支持通道/moveTrigger，
// 通道按设施类型校验（P4 门 0–10），非法值直接拒绝启用。
func TestCargoLiftConfigParsing(t *testing.T) {
	cases := []struct {
		raw         string
		ok          bool
		channel     int
		moveTrigger string
	}{
		{"clift-01:cargoLift", true, 1, MoveTriggerOnExit},
		{"clift-04:cargoLift:4:TARGET_WRITE", true, 4, MoveTriggerTargetWrite},
		{"clift-01:cargoLift:5:ON_EXIT", false, 0, ""},
		{"clift-01:cargoLift:1:AUTO", false, 0, ""},
		{"clift-01:cargoLift:x:ON_EXIT", false, 0, ""},
		{"door-01:gate:1", true, 1, ""},
		{"door-01:gate:11", false, 0, ""},
		{"door-01:gate:1:ON_EXIT", false, 0, ""},
		{"door-01:unknown", false, 0, ""},
	}
	for _, c := range cases {
		device, err := parseDevice(c.raw)
		if c.ok && err != nil {
			t.Errorf("%s 应通过: %v", c.raw, err)
			continue
		}
		if !c.ok {
			if err == nil {
				t.Errorf("%s 应被拒绝", c.raw)
			}
			continue
		}
		if device.Channel != c.channel || device.MoveTrigger != c.moveTrigger {
			t.Errorf("%s 解析为 channel=%d moveTrigger=%s，期望 %d/%s",
				c.raw, device.Channel, device.MoveTrigger, c.channel, c.moveTrigger)
		}
	}
}

// TestCargoLiftCapabilitiesAndSchema 校验五个 cargoLift.* 动作的能力矩阵与
// 参数 Schema；lift.request_floor 兼容别名仍只属于电梯。
func TestCargoLiftCapabilitiesAndSchema(t *testing.T) {
	got := capabilitiesFor(KindCargoLift)
	want := []string{
		actionCargoLiftDropoff, actionCargoLiftPickup,
		actionCargoLiftEnter, actionCargoLiftLeave, actionCargoLiftMove,
	}
	if len(got) != len(want) {
		t.Fatalf("提升机能力数量 %d，期望 %d", len(got), len(want))
	}
	for i := range got {
		if got[i].GetActionType() != want[i] {
			t.Errorf("能力 %s，期望 %s", got[i].GetActionType(), want[i])
		}
	}
	// 缺必填参数拒绝；非法 Schema ID 拒绝。
	missing := &rcsv1.DeviceAction{
		ActionType: actionCargoLiftDropoff,
		Parameters: cargoParamsOf(t, map[string]any{"cargoTransferId": "CT-1", "loadId": "L1"}),
	}
	if err := validateAction(missing); err == nil {
		t.Error("缺 handoverId/vehicleId/楼层的放货请求应被拒绝")
	}
	badSchema := &rcsv1.DeviceAction{
		ActionType:        actionCargoLiftMove,
		ParameterSchemaId: "rcs.lift.request_floor.v1",
		Parameters:        cargoParamsOf(t, map[string]any{"cargoTransferId": "CT-1", "loadId": "L1", "sourceFloorId": "F1", "targetFloorId": "F3"}),
	}
	if err := validateAction(badSchema); err == nil {
		t.Error("Schema 与动作不匹配应被拒绝")
	}
	// 兼容别名：lift.request_floor 仍合法；电梯能力矩阵（elevator/lift 共用）
	// 里不得混入任何 cargoLift.* 动作。
	legacy := &rcsv1.DeviceAction{
		ActionType: "lift.request_floor",
		Parameters: cargoParamsOf(t, map[string]any{"targetFloorId": "F2", "handoffId": "H1"}),
	}
	if err := validateAction(legacy); err != nil {
		t.Errorf("lift.request_floor 兼容别名应通过: %v", err)
	}
	for _, cap := range capabilitiesFor(KindLift) {
		if strings.HasPrefix(cap.GetActionType(), "cargoLift.") {
			t.Errorf("电梯能力被提升机动作污染: %s", cap.GetActionType())
		}
	}
}

// TestCargoLiftCrossFloorP32 P-32：源车 A 放货、平台 F1→F3 持货、目标车 B 取货；
// 握手 8→2→4 与 1→2→4、货物位 0→1→0、B+1 从未写入、同一 loadId 只交接一次。
func TestCargoLiftCrossFloorP32(t *testing.T) {
	d := newTestCargoLift(t, 1, MoveTriggerOnExit)
	const (
		transfer = "CT-100"
		load     = "L100"
		srcCar   = "AGV-A"
		dstCar   = "AGV-B"
	)
	put := map[string]any{
		"cargoTransferId": transfer, "handoverId": "HO-SRC", "loadId": load, "vehicleId": srcCar,
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	sendCargo(t, d, "CMD-1", actionCargoLiftDropoff, put)
	if state := d.CargoState(); state.Stage != CargoStagePutRequested || state.CargoPresent {
		t.Fatalf("放货请求后阶段 %s 货物在位=%v", state.Stage, state.CargoPresent)
	}
	sendCargo(t, d, "CMD-2", actionCargoLiftEnter, put)
	if state := d.CargoState(); state.Stage != CargoStagePutAllowed {
		t.Fatalf("源车进入后阶段 %s，期望 %s", state.Stage, CargoStagePutAllowed)
	}
	sendCargo(t, d, "CMD-3", actionCargoLiftLeave, put)
	state := d.CargoState()
	// ON_EXIT：源车退出后自动跨层到 F3 并进入 AT_TARGET。
	if state.Stage != CargoStageAtTarget {
		t.Fatalf("源车退出后阶段 %s，期望 %s", state.Stage, CargoStageAtTarget)
	}
	if !state.CargoPresent || state.CurrentFloorID != "F3" {
		t.Fatalf("跨层后货物在位=%v 当前层=%s，期望 true/F3", state.CargoPresent, state.CurrentFloorID)
	}
	if state.VehicleInside != "" {
		t.Fatalf("跨层期间平台不应有车，实际 %s", state.VehicleInside)
	}
	pick := map[string]any{
		"cargoTransferId": transfer, "handoverId": "HO-DST", "loadId": load, "vehicleId": dstCar,
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	sendCargo(t, d, "CMD-4", actionCargoLiftPickup, pick)
	if state := d.CargoState(); state.Stage != CargoStageGetRequested {
		t.Fatalf("取货请求后阶段 %s，期望 %s", state.Stage, CargoStageGetRequested)
	}
	sendCargo(t, d, "CMD-5", actionCargoLiftEnter, pick)
	sendCargo(t, d, "CMD-6", actionCargoLiftLeave, pick)
	state = d.CargoState()
	if state.Stage != CargoStageReleased || state.CargoPresent {
		t.Fatalf("目标车退出后阶段 %s 货物在位=%v，期望 RELEASED/false", state.Stage, state.CargoPresent)
	}
	// 握手字序列：放货 8→2→4、取货 1→2→4。
	var handshakes []int
	for _, w := range state.Writes {
		if w.Offset == cargoRegHandshake {
			handshakes = append(handshakes, w.Value)
		}
	}
	want := []int{8, 2, 4, 1, 2, 4}
	if len(handshakes) != len(want) {
		t.Fatalf("握手序列 %v，期望 %v", handshakes, want)
	}
	for i := range want {
		if handshakes[i] != want[i] {
			t.Fatalf("握手序列 %v，期望 %v", handshakes, want)
		}
	}
	// B 状态位与 B+1 当前层只读；所有写入落在本通道块内。
	base := CargoLiftProfile{Channel: 1, MoveTrigger: MoveTriggerOnExit}.BaseAddress()
	for _, w := range state.Writes {
		if w.Offset == cargoRegCurrentFloor || w.Offset == cargoRegStatus {
			t.Fatalf("写入了只读寄存器 offset=%d（B/B+1 必须只读）", w.Offset)
		}
		if w.Address < base || w.Address > base+cargoLiftBlockSize-1 {
			t.Fatalf("写入地址 0x%02X 越出通道块 0x%02X–0x%02X", w.Address, base, base+cargoLiftBlockSize-1)
		}
		if w.Function != modbusWriteSingleWord {
			t.Fatalf("写入功能码 %d，期望 FC06", w.Function)
		}
	}
	// 9 阶段链路完整且同一 loadId 只交接一次。
	if len(state.Completed) != 1 {
		t.Fatalf("完成运输单 %d 条，期望 1", len(state.Completed))
	}
	done := state.Completed[0]
	if done.LoadID != load || done.SourceVehicleID != srcCar || done.TargetVehicleID != dstCar ||
		done.SourceFloorID != "F1" || done.TargetFloorID != "F3" {
		t.Fatalf("运输单记录不匹配: %+v", done)
	}
	for _, stage := range cargoStages() {
		if stage == CargoStageReserved {
			continue
		}
		found := false
		for _, tr := range state.Transitions {
			if strings.HasSuffix(tr, stage) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("阶段链路缺少 %s（transitions=%v）", stage, state.Transitions)
		}
	}
}

// TestCargoLiftMoveTriggerSemantics 校验 ON_EXIT 拒绝重复移动、TARGET_WRITE
// 必须由独立 move 触发（V12-R3：重复触发会造成平台误动作）。
func TestCargoLiftMoveTriggerSemantics(t *testing.T) {
	moveParams := map[string]any{
		"cargoTransferId": "CT-200", "loadId": "L200", "sourceFloorId": "F1", "targetFloorId": "F2",
	}
	// ON_EXIT：放货退出已自动移动，显式 move 必须拒绝且零写。
	onExit := newTestCargoLift(t, 1, MoveTriggerOnExit)
	put := map[string]any{
		"cargoTransferId": "CT-200", "handoverId": "HO-1", "loadId": "L200", "vehicleId": "AGV-A",
		"sourceFloorId": "F1", "targetFloorId": "F2",
	}
	sendCargo(t, onExit, "E1", actionCargoLiftDropoff, put)
	sendCargo(t, onExit, "E2", actionCargoLiftEnter, put)
	sendCargo(t, onExit, "E3", actionCargoLiftLeave, put)
	before := len(onExit.CargoState().Writes)
	if err := onExit.Send("E4", &rcsv1.DeviceAction{
		ActionType: actionCargoLiftMove, Parameters: cargoParamsOf(t, moveParams),
	}); err == nil {
		t.Fatal("ON_EXIT profile 下显式 move 应被拒绝")
	}
	if got := len(onExit.CargoState().Writes); got != before {
		t.Fatalf("拒绝的 move 产生 %d 次写入", got-before)
	}

	// TARGET_WRITE：放货退出后停在 CARGO_MOVING，move 后才到 AT_TARGET。
	targetWrite := newTestCargoLift(t, 2, MoveTriggerTargetWrite)
	sendCargo(t, targetWrite, "T1", actionCargoLiftDropoff, put)
	sendCargo(t, targetWrite, "T2", actionCargoLiftEnter, put)
	sendCargo(t, targetWrite, "T3", actionCargoLiftLeave, put)
	if state := targetWrite.CargoState(); state.Stage != CargoStageCargoMoving {
		t.Fatalf("TARGET_WRITE 放货退出后阶段 %s，期望 %s", state.Stage, CargoStageCargoMoving)
	}
	sendCargo(t, targetWrite, "T4", actionCargoLiftMove, moveParams)
	state := targetWrite.CargoState()
	if state.Stage != CargoStageAtTarget || state.CurrentFloorID != "F2" {
		t.Fatalf("move 后阶段 %s 当前层 %s，期望 AT_TARGET/F2", state.Stage, state.CurrentFloorID)
	}
}

// TestCargoLiftRejectionsZeroWrite 校验阶段/货物位冲突的拒绝路径零寄存器写（P-34）。
func TestCargoLiftRejectionsZeroWrite(t *testing.T) {
	d := newTestCargoLift(t, 1, MoveTriggerTargetWrite)
	put := map[string]any{
		"cargoTransferId": "CT-300", "handoverId": "HO-1", "loadId": "L300", "vehicleId": "AGV-A",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	// 无货时取货、未请求放货时进入、未进入时退出都必须拒绝。
	for _, c := range []struct {
		name   string
		action string
		params map[string]any
	}{
		{"无货取货", actionCargoLiftPickup, map[string]any{
			"cargoTransferId": "CT-300", "loadId": "L300", "vehicleId": "AGV-B",
			"sourceFloorId": "F1", "targetFloorId": "F3"}},
		{"未放货即进入", actionCargoLiftEnter, put},
		{"未进入即退出", actionCargoLiftLeave, put},
	} {
		before := len(d.CargoState().Writes)
		if err := d.Send("R-"+c.name, &rcsv1.DeviceAction{
			ActionType: c.action, Parameters: cargoParamsOf(t, c.params),
		}); err == nil {
			t.Fatalf("%s 应被拒绝", c.name)
		}
		if got := len(d.CargoState().Writes) - before; got != 0 {
			t.Fatalf("%s 产生 %d 次寄存器写，期望 0", c.name, got)
		}
	}
	// 平台持货时新运输单放货必须零写拒绝。
	sendCargo(t, d, "P1", actionCargoLiftDropoff, put)
	sendCargo(t, d, "P2", actionCargoLiftEnter, put)
	sendCargo(t, d, "P3", actionCargoLiftLeave, put)
	before := len(d.CargoState().Writes)
	second := map[string]any{
		"cargoTransferId": "CT-301", "handoverId": "HO-2", "loadId": "L301", "vehicleId": "AGV-C",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	if err := d.Send("P4", &rcsv1.DeviceAction{
		ActionType: actionCargoLiftDropoff, Parameters: cargoParamsOf(t, second),
	}); err == nil {
		t.Fatal("平台持货期间第二张运输单放货应被拒绝")
	}
	if got := len(d.CargoState().Writes) - before; got != 0 {
		t.Fatalf("平台持货期间放货产生 %d 次写入，期望 0", got)
	}
	// 取货运输单或楼层不匹配同样拒绝。
	mismatch := map[string]any{
		"cargoTransferId": "CT-999", "loadId": "L999", "vehicleId": "AGV-B",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	before = len(d.CargoState().Writes)
	if err := d.Send("P5", &rcsv1.DeviceAction{
		ActionType: actionCargoLiftPickup, Parameters: cargoParamsOf(t, mismatch),
	}); err == nil {
		t.Fatal("运输单不匹配的取货应被拒绝")
	}
	if got := len(d.CargoState().Writes) - before; got != 0 {
		t.Fatalf("不匹配取货产生 %d 次写入，期望 0", got)
	}
}

// TestCargoLiftExitPreauthZeroWrite 校验出口预授权：未到位零写，到位后才写
// B+2=1 与 B+4，用于 §8-6/P-44 候选锚点。
func TestCargoLiftExitPreauthZeroWrite(t *testing.T) {
	d := newTestCargoLift(t, 2, MoveTriggerTargetWrite)
	put := map[string]any{
		"cargoTransferId": "CT-400", "handoverId": "HO-1", "loadId": "L400", "vehicleId": "AGV-A",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	pick := map[string]any{
		"cargoTransferId": "CT-400", "handoverId": "HO-2", "loadId": "L400", "vehicleId": "AGV-B",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	sendCargo(t, d, "A1", actionCargoLiftDropoff, put)
	sendCargo(t, d, "A2", actionCargoLiftEnter, put)
	sendCargo(t, d, "A3", actionCargoLiftLeave, put)
	before := len(d.CargoState().Writes)
	sendCargo(t, d, "A4", actionCargoLiftPickup, pick)
	state := d.CargoState()
	if !state.ExitPreauthorized {
		t.Fatal("到位前取货应登记出口预授权")
	}
	if got := len(state.Writes) - before; got != 0 {
		t.Fatalf("预授权产生 %d 次寄存器写，期望 0", got)
	}
	if state.Stage != CargoStageCargoMoving {
		t.Fatalf("预授权后阶段 %s，期望 %s", state.Stage, CargoStageCargoMoving)
	}
	// 到位后自动落地取货授权：B+2=1、B+4=F3。
	sendCargo(t, d, "A5", actionCargoLiftMove, map[string]any{
		"cargoTransferId": "CT-400", "loadId": "L400",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	})
	state = d.CargoState()
	if state.Stage != CargoStageGetRequested {
		t.Fatalf("到位后阶段 %s，期望 %s", state.Stage, CargoStageGetRequested)
	}
	writes := state.Writes
	if len(writes) < before+2 {
		t.Fatalf("到位后写入 %d 次，期望至少 %d", len(writes), before+2)
	}
	last := writes[len(writes)-2:]
	if last[0].Offset != cargoRegHandshake || last[0].Value != cargoHandshakeGet ||
		last[1].Offset != cargoRegEntryFloor || last[1].Value != 3 {
		t.Fatalf("到位后写入 %+v，期望 B+2=1 与 B+4=3", last)
	}
	sendCargo(t, d, "A6", actionCargoLiftEnter, pick)
	sendCargo(t, d, "A7", actionCargoLiftLeave, pick)
	if state := d.CargoState(); state.Stage != CargoStageReleased || state.CargoPresent {
		t.Fatalf("取货完成后阶段 %s 货物在位=%v", state.Stage, state.CargoPresent)
	}
}

// TestCargoLiftPartialWriteUnknown 校验复合写入中途失败：只落第一步、阶段不提交、
// 命令结果 UNKNOWN（P-33 前置证据）。
func TestCargoLiftPartialWriteUnknown(t *testing.T) {
	d := newTestCargoLift(t, 3, MoveTriggerOnExit)
	d.SetFault(faultPartialWrite)
	put := map[string]any{
		"cargoTransferId": "CT-500", "handoverId": "HO-1", "loadId": "L500", "vehicleId": "AGV-A",
		"sourceFloorId": "F1", "targetFloorId": "F3",
	}
	if err := d.Send("W1", &rcsv1.DeviceAction{
		ActionType: actionCargoLiftDropoff, Parameters: cargoParamsOf(t, put),
	}); err != nil {
		t.Fatalf("部分写入动作不应在入口报错: %v", err)
	}
	if st := d.Query("W1"); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Fatalf("部分写入命令状态 %v，期望 UNKNOWN", st)
	}
	state := d.CargoState()
	if !state.PartialWrite {
		t.Fatal("应标记部分写入")
	}
	if state.Stage != CargoStageReserved {
		t.Fatalf("部分写入后阶段 %s，期望保持 %s", state.Stage, CargoStageReserved)
	}
	if len(state.Writes) != 1 {
		t.Fatalf("部分写入产生 %d 次写入，期望 1（仅 B+2=8）", len(state.Writes))
	}
	if state.Writes[0].Offset != cargoRegHandshake || state.Writes[0].Value != cargoHandshakePut {
		t.Fatalf("首步写入 %+v，期望 B+2=8", state.Writes[0])
	}
}

// TestCargoLiftFaultAndServiceState 校验 stuck 故障拒绝新动作，以及适配器
// Service 暴露提升机快照（非提升机设备返回 false）。
func TestCargoLiftFaultAndServiceState(t *testing.T) {
	svc, err := NewService(Config{
		SiteID: "site-1", StaleAfter: 30,
		Devices: []DeviceConfig{
			{ID: "clift-01", Kind: KindCargoLift, Channel: 1, MoveTrigger: MoveTriggerOnExit},
			{ID: "door-01", Kind: KindGate},
		},
	})
	if err != nil {
		t.Fatalf("构造适配器失败: %v", err)
	}
	state, ok := svc.CargoLiftState("clift-01")
	if !ok {
		t.Fatal("应返回提升机快照")
	}
	if state.ProfileRevision != profileCargoLift || state.Channel != 1 || state.Stage != CargoStageReserved {
		t.Fatalf("快照不匹配: %+v", state)
	}
	if _, ok := svc.CargoLiftState("door-01"); ok {
		t.Fatal("门设备不应返回提升机快照")
	}
	driver := svc.devices["clift-01"].driver.(*cargoLiftDriver)
	driver.SetFault("stuck")
	if err := driver.Send("S1", &rcsv1.DeviceAction{
		ActionType: actionCargoLiftDropoff,
		Parameters: cargoParamsOf(t, map[string]any{
			"cargoTransferId": "CT-600", "handoverId": "HO-1", "loadId": "L600",
			"vehicleId": "AGV-A", "sourceFloorId": "F1", "targetFloorId": "F2",
		}),
	}); err == nil {
		t.Fatal("stuck 故障应拒绝新动作")
	}
	// 清除故障后可恢复受理（配置与阶段未被故障污染）。
	driver.SetFault("")
	if obs := driver.Observe(); obs.Health != HealthOnline || len(obs.Faults) != 0 {
		t.Fatalf("清除故障后仍为故障态: %+v", obs)
	}
	if err := driver.Send("S2", &rcsv1.DeviceAction{
		ActionType: actionCargoLiftDropoff,
		Parameters: cargoParamsOf(t, map[string]any{
			"cargoTransferId": "CT-601", "handoverId": "HO-2", "loadId": "L601",
			"vehicleId": "AGV-A", "sourceFloorId": "F1", "targetFloorId": "F2",
		}),
	}); err != nil {
		t.Fatalf("清除故障后应可受理: %v", err)
	}
	waitDone(t, driver, "S2")
}
