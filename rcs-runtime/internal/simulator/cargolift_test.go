package simulator

// 货物提升机模拟设施单测（D12-P7 前置）：地址块/通道校验、9 阶段链路、
// moveTrigger 两种语义、出口预授权零写、无车持有等待图与固定种子可重放。
// 对应 24 §8 与 §11 P-31–P-34；P-44/P-45 为待基线登记的候选锚点。

import (
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"rcs.local/runtime/internal/periph"
)

// cargoTestFacilities 是提升机场景所需的两种 profile 设施。
var cargoTestFacilities = []string{
	"clift-01:cargoLift:1:ON_EXIT",
	"clift-02:cargoLift:2:TARGET_WRITE",
}

// newCargoTestSim 构造不启动监听与 MQTT 的仿真器（提升机场景不依赖外部依赖）。
func newCargoTestSim(t *testing.T, seed int64, facilities []string) *Simulator {
	t.Helper()
	return New(SimConfig{
		SiteID: "sim-site", Seed: seed, Facilities: facilities,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// assertRecordsNoFail 校验场景记录中没有失败的断言。
func assertRecordsNoFail(t *testing.T, records []Record) {
	t.Helper()
	for _, r := range records {
		if r.Kind == "assert" && strings.HasPrefix(r.Detail, "fail:") {
			t.Fatalf("断言失败记录: %s/%s", r.Subject, r.Detail)
		}
	}
}

// TestCargoLiftSimAddressBlock 校验通道 1–4 地址块、复位字与非法 profile 拒绝。
func TestCargoLiftSimAddressBlock(t *testing.T) {
	rec := NewRecorder(20261216)
	wantBase := map[int]int{1: 0x6D, 2: 0x72, 3: 0x77, 4: 0x7C}
	for channel, base := range wantBase {
		lift, err := NewCargoLiftSim("clift-x", channel, MoveTriggerTargetWrite, rec)
		if err != nil {
			t.Fatalf("通道 %d 应合法: %v", channel, err)
		}
		if got := lift.BaseAddress(); got != base {
			t.Errorf("通道 %d 块起点 0x%02X，期望 0x%02X", channel, got, base)
		}
		if got, want := lift.ResetRegister(), 0x0600+channel; got != want {
			t.Errorf("通道 %d 复位字 0x%04X，期望 0x%04X", channel, got, want)
		}
	}
	for _, c := range []struct {
		channel     int
		moveTrigger string
	}{
		{0, MoveTriggerOnExit},
		{5, MoveTriggerOnExit},
		{1, "AUTO"},
		{1, ""},
	} {
		if _, err := NewCargoLiftSim("clift-x", c.channel, c.moveTrigger, rec); err == nil {
			t.Errorf("通道 %d / moveTrigger %q 应被拒绝", c.channel, c.moveTrigger)
		}
	}
}

// TestCargoLiftSimConfigParsing 校验设施清单的 id:kind[:channel[:moveTrigger]] 解析。
func TestCargoLiftSimConfigParsing(t *testing.T) {
	got, err := parseFacilities("clift-01:cargoLift,clift-04:cargoLift:4:TARGET_WRITE")
	if err != nil {
		t.Fatalf("合法配置解析失败: %v", err)
	}
	want := []string{"clift-01:cargoLift:1:ON_EXIT", "clift-04:cargoLift:4:TARGET_WRITE"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("解析结果 %v，期望 %v", got, want)
	}
	for _, bad := range []string{
		"clift-01:cargoLift:5:ON_EXIT",
		"clift-01:cargoLift:1:AUTO",
		"door-01:door:1",
		"clift-01:lift",
	} {
		if _, err := parseFacilities(bad); err == nil {
			t.Errorf("非法配置 %s 应被拒绝", bad)
		}
	}
}

// TestCargoLiftSimCrossFloorP32 运行 P-32 场景：跨层交接链路、握手序列、
// 货物位变化与等待图清空全部通过，并留下可核对事件。
func TestCargoLiftSimCrossFloorP32(t *testing.T) {
	sim := newCargoTestSim(t, 20261216, cargoTestFacilities)
	records, err := sim.RunScenario(t.Context(), "cargo_lift_cross_floor")
	if err != nil {
		t.Fatalf("P-32 场景失败: %v", err)
	}
	assertRecordsNoFail(t, records)
	// 事件证据：阶段链路、货物位 0→1→0、无车持有等待边、完成交接。
	stages := make([]string, 0, 9)
	var cargoStates []string
	for _, r := range records {
		switch r.Kind {
		case "cargo_lift_stage":
			stages = append(stages, r.Detail)
		case "cargo":
			cargoStates = append(cargoStates, r.Detail)
		}
	}
	wantStages := []string{
		CargoStagePutRequested, CargoStagePutAllowed, CargoStageCargoLoaded,
		CargoStageCargoMoving, CargoStageAtTarget, CargoStageGetRequested,
		CargoStageCargoUnloaded, CargoStageReleased,
	}
	if !reflect.DeepEqual(stages, wantStages) {
		t.Fatalf("阶段链路 %v，期望 %v", stages, wantStages)
	}
	if !reflect.DeepEqual(cargoStates, []string{"present", "absent"}) {
		t.Fatalf("货物位变化 %v，期望 present→absent", cargoStates)
	}
	if !hasRecord(sim, "cargo_lift_transfer", "CT-P32", "completed load=L-P32-1 F1->F3 AGV-A->AGV-B") {
		t.Errorf("缺少跨层交接完成记录: %v", records)
	}
	lift, ok := sim.CargoLift("clift-01")
	if !ok {
		t.Fatal("未登记 clift-01")
	}
	if !strings.Contains(joinStages(lift), CargoStageReleased) {
		t.Fatalf("设施阶段未释放: %v", lift.Status())
	}
}

// joinStages 返回设施阶段迁移序列拼接串（证据断言用）。
func joinStages(lift *CargoLiftSim) string {
	transitions, _ := lift.Status()["transitions"].([]string)
	return strings.Join(transitions, ",")
}

// TestCargoLiftSimPreauthP44 运行出口预授权场景：未到位零写、到位后落 PLC。
func TestCargoLiftSimPreauthP44(t *testing.T) {
	sim := newCargoTestSim(t, 20261216, cargoTestFacilities)
	records, err := sim.RunScenario(t.Context(), "cargo_lift_exit_preauth")
	if err != nil {
		t.Fatalf("P-44 候选场景失败: %v", err)
	}
	assertRecordsNoFail(t, records)
	if !hasRecord(sim, "cargo_lift_preauth", "CT-P44", "exitPreauthorized vehicle=AGV-B") {
		t.Errorf("缺少出口预授权记录: %v", records)
	}
}

// TestCargoLiftSimHoldNoVehicleP45 运行无车持有场景：等待边存在、跨层持货、
// 第二张运输单零写拒绝、取货后等待图清空。
func TestCargoLiftSimHoldNoVehicleP45(t *testing.T) {
	sim := newCargoTestSim(t, 20261216, cargoTestFacilities)
	// 先跑预授权场景让 TARGET_WRITE 提升机回到 RELEASED，再验证无车持有。
	if _, err := sim.RunScenario(t.Context(), "cargo_lift_exit_preauth"); err != nil {
		t.Fatalf("前置场景失败: %v", err)
	}
	records, err := sim.RunScenario(t.Context(), "cargo_lift_hold_no_vehicle")
	if err != nil {
		t.Fatalf("P-45 候选场景失败: %v", err)
	}
	assertRecordsNoFail(t, records)
	if !hasRecord(sim, "cargo_lift_hold_wait", "CT-P45", "targetFloorArrival@CARGO_MOVING reason=NO_VEHICLE") {
		t.Errorf("缺少无车持有等待边记录: %v", records)
	}
	if !hasRecord(sim, "cargo_lift_hold_wait", "CT-P45", "targetVehicleEnter@AT_TARGET reason=NO_VEHICLE") {
		t.Errorf("缺少到位后等待目标车记录: %v", records)
	}
}

// TestCargoLiftSimReplayDeterministic 校验同种子同配置下场景记录完全一致。
func TestCargoLiftSimReplayDeterministic(t *testing.T) {
	run := func() []Record {
		sim := newCargoTestSim(t, 20261216, cargoTestFacilities)
		records, err := sim.RunScenario(t.Context(), "cargo_lift_cross_floor")
		if err != nil {
			t.Fatalf("场景失败: %v", err)
		}
		return records
	}
	first, second := run(), run()
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("同种子重放记录不一致：len=%d/%d", len(first), len(second))
	}
}

// TestCargoLiftSimFault 校验故障注入：stuck 拒绝动作，partial_write 只落首步。
func TestCargoLiftSimFault(t *testing.T) {
	sim := newCargoTestSim(t, 20261216, cargoTestFacilities)
	lift, ok := sim.CargoLift("clift-01")
	if !ok {
		t.Fatal("未登记 clift-01")
	}
	lift.SetFault("stuck")
	if err := lift.Command(CargoLiftActionDropoff, map[string]any{
		"cargoTransferId": "CT-F1", "loadId": "L-F1", "vehicleId": "AGV-A",
		"sourceFloorId": "F1", "targetFloorId": "F2",
	}); err == nil {
		t.Fatal("stuck 故障应拒绝放货")
	}
	if stage := lift.Stage(); stage != CargoStageReserved {
		t.Fatalf("故障期间阶段不应推进，实际 %s", stage)
	}
	lift.SetFault(cargoPartialWriteFault)
	if err := lift.Command(CargoLiftActionDropoff, map[string]any{
		"cargoTransferId": "CT-F2", "loadId": "L-F2", "vehicleId": "AGV-A",
		"sourceFloorId": "F1", "targetFloorId": "F2",
	}); err != nil {
		t.Fatalf("部分写入不应在入口报错: %v", err)
	}
	status := lift.Status()
	writes, _ := status["writes"].([]CargoLiftWrite)
	if len(writes) != 1 || writes[0].Value != cargoHandshakePut {
		t.Fatalf("部分写入应只落 B+2=8，实际 %+v", writes)
	}
	if status["stage"] != CargoStageReserved {
		t.Fatalf("部分写入后阶段 %v，期望保持 RESERVED", status["stage"])
	}
}

// TestCargoLiftStageNamesMatchPeriph 锁定跨包阶段/触发语义一致性：模拟设施与
// 外设驱动必须使用同一套 9 阶段名与 moveTrigger 取值，动作前缀统一 cargoLift.*。
func TestCargoLiftStageNamesMatchPeriph(t *testing.T) {
	pairs := map[string]string{
		CargoStageReserved:      periph.CargoStageReserved,
		CargoStagePutRequested:  periph.CargoStagePutRequested,
		CargoStagePutAllowed:    periph.CargoStagePutAllowed,
		CargoStageCargoLoaded:   periph.CargoStageCargoLoaded,
		CargoStageCargoMoving:   periph.CargoStageCargoMoving,
		CargoStageAtTarget:      periph.CargoStageAtTarget,
		CargoStageGetRequested:  periph.CargoStageGetRequested,
		CargoStageCargoUnloaded: periph.CargoStageCargoUnloaded,
		CargoStageReleased:      periph.CargoStageReleased,
	}
	if len(pairs) != 9 {
		t.Fatalf("阶段数量 %d，期望 9", len(pairs))
	}
	for simStage, periphStage := range pairs {
		if simStage != periphStage {
			t.Errorf("阶段名不一致 sim=%s periph=%s", simStage, periphStage)
		}
	}
	if MoveTriggerOnExit != periph.MoveTriggerOnExit || MoveTriggerTargetWrite != periph.MoveTriggerTargetWrite {
		t.Errorf("moveTrigger 取值不一致: %s/%s vs %s/%s",
			MoveTriggerOnExit, MoveTriggerTargetWrite, periph.MoveTriggerOnExit, periph.MoveTriggerTargetWrite)
	}
	// 动作名前缀统一 cargoLift.*，lift 仅保留电梯语义（24 §2.3、25 V12-D1）。
	for _, action := range []string{
		CargoLiftActionDropoff, CargoLiftActionPickup, CargoLiftActionEnter,
		CargoLiftActionLeave, CargoLiftActionMove,
	} {
		if !strings.HasPrefix(action, "cargoLift.") {
			t.Errorf("动作 %s 未使用 cargoLift.* 前缀", action)
		}
	}
	if KindCargoLift != "cargoLift" || KindElevator != "elevator" {
		t.Errorf("设施类型命名不符合基线: %s/%s", KindCargoLift, KindElevator)
	}
}
