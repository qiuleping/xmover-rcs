package elevator

// 电梯阶段机单测：呼梯→入梯→选层→运行→到层→开门→离开→关门→释放全序列、
// 门位/楼层/相位守卫零写、超时、失联、矛盾隔离、排队过期与会话归属。
// 验收锚点 P-22–P-26 的适配器级闭环在 tests/integration/periph_elevator_test.go。

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/modbus"
)

// elevatorAction 构造电梯动作及参数。
func elevatorAction(actionType string, params map[string]any) *rcsv1.DeviceAction {
	action := &rcsv1.DeviceAction{ActionType: actionType, ParameterSchemaId: SchemaID(actionType)}
	if params != nil {
		if st, err := structpb.NewStruct(params); err == nil {
			action.Parameters = st
		}
	}
	return action
}

// newTestDriver 构造通道 1 电梯驱动与回环 PLC，初始停在 F2 且前后门关闭。
func newTestDriver(t *testing.T, clock *time.Time, mutate func(*Options)) (*Driver, *SimulatedPLC) {
	t.Helper()
	plc := NewSimulatedPLC()
	// 通道 1 块 B=0x01：状态 0x28（前关+后关）、当前层 2、保留 0、门命令 0、目标 0。
	plc.SetRegisters(0x01, StatusBitFrontClose|StatusBitRearClose, 2, 0, 0, 0)
	opts := DefaultOptions(1)
	opts.Clock = func() time.Time { return *clock }
	if mutate != nil {
		mutate(&opts)
	}
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造电梯驱动失败: %v", err)
	}
	return driver, plc
}

// TestFullElevatorSequence 覆盖 P-23 的寄存器级全序列：F2 → 源 F1 前门 →
// 目标 F3 后门 → 释放，全程持有轿厢且 B+1 从不被写。
func TestFullElevatorSequence(t *testing.T) {
	clock := time.Unix(1000, 0)
	driver, plc := newTestDriver(t, &clock, nil)

	send := func(id, actionType string, params map[string]any) {
		t.Helper()
		if err := driver.Send(id, elevatorAction(actionType, params)); err != nil {
			t.Fatalf("%s 下发失败: %v", actionType, err)
		}
	}
	pollUntil := func(id string, want rcsv1.ExecutionState) {
		t.Helper()
		for i := 0; i < 8; i++ {
			driver.Poll(clock)
			if driver.Query(id) == want {
				return
			}
		}
		t.Fatalf("%s 未到达 %v（当前 %v，阶段 %s）", id, want, driver.Query(id), driver.Phase())
	}

	// 呼梯：F2 → 源 F1 前门。
	send("C1", ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
		"sourceFloorId": "F1", "doorSide": "FRONT",
	})
	if driver.Holder() != "AGV-1" {
		t.Fatalf("呼梯应持有轿厢: %s", driver.Holder())
	}
	pollUntil("C1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if driver.Phase() != PhaseBoarding {
		t.Fatalf("呼梯完成应进入 BOARDING: %s", driver.Phase())
	}
	if plc.Register(0x02) != 1 {
		t.Errorf("呼梯后当前层应为 1: %d", plc.Register(0x02))
	}

	// 车进入：只登记证据，不产生物理写。
	writes := plc.WriteCount()
	send("B1", ActionBoarded, map[string]any{"vehicleId": "AGV-1", "handoffId": "H1"})
	if plc.WriteCount() != writes {
		t.Errorf("入梯确认不应写: %d -> %d", writes, plc.WriteCount())
	}
	if driver.Query("B1") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("入梯确认应成功: %v", driver.Query("B1"))
	}

	// 关门：源侧前门，带门区清空证据；关到位后清门命令。
	send("X1", ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	pollUntil("X1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if driver.Phase() != PhaseSelecting {
		t.Fatalf("源侧关门后应进入 SELECTING: %s", driver.Phase())
	}

	// 选层运行：写目标层 F3（后门出梯）。
	send("M1", ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
		"targetFloorId": "F3", "doorSide": "REAR",
	})
	pollUntil("M1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if driver.Phase() != PhaseArrived {
		t.Fatalf("到层应进入 ARRIVED: %s", driver.Phase())
	}
	if plc.Register(0x05) != 3 || plc.Register(0x02) != 3 {
		t.Errorf("目标层/当前层应为 3: target=%d current=%d",
			plc.Register(0x05), plc.Register(0x02))
	}

	// 到层开门：出口与目标地图证据齐全，后门开到位后才生成可出梯证据。
	send("O1", ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR",
		"exitClear": true, "targetMapReady": true,
	})
	pollUntil("O1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if driver.Phase() != PhaseExiting {
		t.Fatalf("目标侧开门后应进入 EXITING: %s", driver.Phase())
	}

	// 车离开：车尾清空后进入关门阶段。
	send("E1", ActionExited, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "tailClear": true,
	})
	if driver.Phase() != PhaseClosing {
		t.Fatalf("离梯后应进入 CLOSING: %s", driver.Phase())
	}

	// 关后门并清零门命令。
	send("X2", ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "doorClear": true,
	})
	pollUntil("X2", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)

	// 清零目标层并读回。
	send("Z1", ActionClear, map[string]any{"handoffId": "H1", "doorClear": true})
	pollUntil("Z1", rcsv1.ExecutionState_EXECUTION_SUCCEEDED)
	if driver.Phase() != PhaseReleased {
		t.Fatalf("清零后应进入 RELEASED: %s", driver.Phase())
	}
	if plc.Register(0x04) != 0 || plc.Register(0x05) != 0 {
		t.Errorf("清零后门命令/目标层应为 0: cmd=%d target=%d",
			plc.Register(0x04), plc.Register(0x05))
	}

	// 释放轿厢：清空持有且回到 AVAILABLE。
	send("R1", ActionRelease, map[string]any{"vehicleId": "AGV-1", "handoffId": "H1"})
	if driver.Holder() != "" || driver.Phase() != PhaseAvailable {
		t.Fatalf("释放后应回到 AVAILABLE: holder=%s phase=%s", driver.Holder(), driver.Phase())
	}

	// 全程 B+1（当前层）从不被写：只有 PLC 自身推进楼层。
	for _, write := range plc.Writes() {
		if write.Address == 0x02 {
			t.Errorf("B+1 当前层字不得被生产动作写: %+v", write)
		}
		if write.Address == 0x01 || write.Address == 0x03 {
			t.Errorf("状态字/保留字不得被写: %+v", write)
		}
	}
}

// TestDoorGuardsZeroWrite 覆盖门位/楼层/相位守卫的零写拒绝。
func TestDoorGuardsZeroWrite(t *testing.T) {
	clock := time.Unix(2000, 0)
	driver, plc := newTestDriver(t, &clock, nil)

	// 目标层非法：未在 profile 标定表内的楼层标识必须拒绝且零写。
	if err := driver.Send("C1", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F9",
	})); !strings.Contains(err.Error(), ErrFloorInvalid) {
		t.Fatalf("非法楼层应拒绝: %v", err)
	}
	if plc.WriteCount() != 0 {
		t.Errorf("非法楼层应零写: %d", plc.WriteCount())
	}

	// 前门未关到位：跨层呼梯禁止写目标层运行（门未在安全位）。
	plc.SetRegisters(0x01, StatusBitFrontOpen|StatusBitRearClose, 2, 0, 0, 0)
	if err := driver.Send("C2", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1",
	})); !strings.Contains(err.Error(), ErrDoorsNotSafe) {
		t.Errorf("门未关到位应拒绝运行: %v", err)
	}
	if plc.WriteCount() != 0 {
		t.Errorf("门不安全应零写: %d", plc.WriteCount())
	}

	// 恢复关门安全位后正常呼梯。
	plc.SetRegisters(0x01, StatusBitFrontClose|StatusBitRearClose, 2, 0, 0, 0)
	if err := driver.Send("C3", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})); err != nil {
		t.Fatalf("呼梯失败: %v", err)
	}
	driver.Poll(clock)
	driver.Poll(clock)
	if driver.Phase() != PhaseBoarding {
		t.Fatalf("呼梯应进入 BOARDING: %s", driver.Phase())
	}

	// 车辆未确认入梯就关门：拒绝且零写。
	writes := plc.WriteCount()
	if err := driver.Send("X1", elevatorAction(ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})); !strings.Contains(err.Error(), ErrVehicleNotBoarded) {
		t.Errorf("未入梯应拒绝关门: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("未入梯关门应零写: %d -> %d", writes, plc.WriteCount())
	}

	// 缺门区清空证据：拒绝且零写。
	if err := driver.Send("B1", elevatorAction(ActionBoarded, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1",
	})); err != nil {
		t.Fatalf("入梯确认失败: %v", err)
	}
	if err := driver.Send("X2", elevatorAction(ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT",
	})); !strings.Contains(err.Error(), ErrDoorNotClear) {
		t.Errorf("缺清空证据应拒绝关门: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("缺清空证据应零写: %d -> %d", writes, plc.WriteCount())
	}

	// 相位守卫：未到 ARRIVED 就开门，拒绝且零写。
	if err := driver.Send("O1", elevatorAction(ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "exitClear": true, "targetMapReady": true,
	})); !strings.Contains(err.Error(), ErrPhaseInvalid) {
		t.Errorf("非到层阶段应拒绝开门: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("相位不符应零写: %d -> %d", writes, plc.WriteCount())
	}

	// 写入守卫：B+1 只读与全局复位在驱动层被拒且零写。
	if err := driver.applyLocked(modbus.RegisterWrite{Address: 0x02, Values: []uint16{3}}, clock); !errors.Is(err, modbus.ErrWriteNotAllowed) {
		t.Errorf("B+1 写入应拒绝: %v", err)
	}
	if err := driver.applyLocked(modbus.RegisterWrite{Address: 0x0000, Values: []uint16{0xFFFF}}, clock); !errors.Is(err, modbus.ErrGlobalReset) {
		t.Errorf("全局复位应拒绝: %v", err)
	}
	if plc.WriteCount() != writes || driver.RejectedWrites() == 0 {
		t.Errorf("守卫拒绝应零写并计数: writes=%d rejected=%d", plc.WriteCount(), driver.RejectedWrites())
	}
}

// TestMoveEvidenceAndTimeout 覆盖 P-24：目标层回显不等于到层、关门未到安全位
// 不允许运行、运行中门位丢失与运行超时都隔离且保持轿厢持有。
func TestMoveEvidenceAndTimeout(t *testing.T) {
	clock := time.Unix(3000, 0)
	driver, plc := newTestDriver(t, &clock, func(opts *Options) {
		opts.MoveTimeout = 5 * time.Second
	})
	mustSend := func(id, actionType string, params map[string]any) {
		t.Helper()
		if err := driver.Send(id, elevatorAction(actionType, params)); err != nil {
			t.Fatalf("%s 失败: %v", actionType, err)
		}
	}
	mustPoll := func(times int) {
		for i := 0; i < times; i++ {
			driver.Poll(clock)
		}
	}

	// 呼梯到 F2（当前层）：直接开门，入梯后关门到 SELECTING。
	mustSend("C1", ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F2", "doorSide": "FRONT",
	})
	mustPoll(1)
	mustSend("B1", ActionBoarded, map[string]any{"vehicleId": "AGV-1", "handoffId": "H1"})
	mustSend("X1", ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	})
	mustPoll(2)
	if driver.Phase() != PhaseSelecting {
		t.Fatalf("应进入 SELECTING: %s", driver.Phase())
	}

	// 关门未到安全位（后门仍开）：选层拒绝且零写。
	plc.SetRegisters(0x01, StatusBitFrontClose|StatusBitRearOpen, 2, 0, 0, 0)
	writes := plc.WriteCount()
	if err := driver.Send("M0", elevatorAction(ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})); !strings.Contains(err.Error(), ErrDoorsNotSafe) {
		t.Errorf("门未关到位应拒绝运行: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("门未关到位应零写: %d -> %d", writes, plc.WriteCount())
	}
	plc.SetRegisters(0x01, StatusBitFrontClose|StatusBitRearClose, 2, 0, 0, 0)

	// 目标层非法：拒绝且零写。
	if err := driver.Send("M1", elevatorAction(ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "B1", "doorSide": "REAR",
	})); !strings.Contains(err.Error(), ErrFloorInvalid) {
		t.Errorf("地下层未标定应拒绝: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("非法目标层应零写: %d -> %d", writes, plc.WriteCount())
	}

	// 目标层回显 3 但当前层仍为 2：不得判到层。
	plc.SetAutoArrive(false)
	mustSend("M2", ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})
	mustPoll(1)
	if driver.Phase() != PhaseMoving || driver.Query("M2") != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("回显目标层不等于到层: phase=%s state=%v", driver.Phase(), driver.Query("M2"))
	}
	if plc.Register(0x05) != 3 || plc.Register(0x02) != 2 {
		t.Errorf("回显/当前层应分别为 3/2: %d/%d", plc.Register(0x05), plc.Register(0x02))
	}

	// 运行超时：命令转 UNKNOWN、阶段隔离，但轿厢仍由原会话持有。
	clock = clock.Add(6 * time.Second)
	mustPoll(1)
	if driver.Query("M2") != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("运行超时应 UNKNOWN: %v", driver.Query("M2"))
	}
	if driver.Phase() != PhaseUnknown || driver.Holder() != "AGV-1" {
		t.Errorf("超时应隔离但保持持有: phase=%s holder=%s", driver.Phase(), driver.Holder())
	}
	if obs := driver.Observe(); !containsCode(obs.Faults, FaultMoveTimeout) {
		t.Errorf("运行超时应告警: %+v", obs.Faults)
	}
}

// TestFeedbackFaultAndContradictionIsolation 覆盖故障位与门位矛盾隔离。
func TestFeedbackFaultAndContradictionIsolation(t *testing.T) {
	clock := time.Unix(4000, 0)
	driver, plc := newTestDriver(t, &clock, nil)

	// 前门开关同时到位：矛盾反馈拒绝呼梯且零写。
	plc.SetRegisters(0x01, StatusBitFrontOpen|StatusBitFrontClose|StatusBitRearClose, 2, 0, 0, 0)
	if err := driver.Send("C1", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1",
	})); !strings.Contains(err.Error(), ErrFeedbackFault) {
		t.Errorf("矛盾反馈应拒绝: %v", err)
	}
	if plc.WriteCount() != 0 {
		t.Errorf("矛盾反馈应零写: %d", plc.WriteCount())
	}

	// 故障位优先：同样拒绝且零写。
	plc.SetRegisters(0x01, StatusBitFault|StatusBitFrontClose|StatusBitRearClose, 2, 0, 0, 0)
	if err := driver.Send("C2", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1",
	})); !strings.Contains(err.Error(), ErrFeedbackFault) {
		t.Errorf("故障位应拒绝: %v", err)
	}
	if plc.WriteCount() != 0 {
		t.Errorf("故障位应零写: %d", plc.WriteCount())
	}

	// 失联：读取失败拒绝且零写；恢复后可继续。
	plc.SetRegisters(0x01, StatusBitFrontClose|StatusBitRearClose, 2, 0, 0, 0)
	plc.SetReadError(errors.New("plc timeout"))
	if err := driver.Send("C3", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1",
	})); !strings.Contains(err.Error(), ErrFeedbackInvalid) {
		t.Errorf("失联应拒绝: %v", err)
	}
	if plc.WriteCount() != 0 {
		t.Errorf("失联应零写: %d", plc.WriteCount())
	}
	plc.SetReadError(nil)
	if err := driver.Send("C4", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})); err != nil {
		t.Errorf("恢复后应可呼梯: %v", err)
	}
}

// TestQueueExpiryAndSessionOwnership 覆盖 P-25：排队 30s 过期、轿厢不被抢占、
// 旧会话无释放权。
func TestQueueExpiryAndSessionOwnership(t *testing.T) {
	clock := time.Unix(5000, 0)
	driver, plc := newTestDriver(t, &clock, func(opts *Options) {
		opts.QueueTTL = 30 * time.Second
	})
	if err := driver.Send("C1", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})); err != nil {
		t.Fatalf("首车呼梯失败: %v", err)
	}
	driver.Poll(clock)
	driver.Poll(clock)
	if driver.Phase() != PhaseBoarding || driver.Holder() != "AGV-1" {
		t.Fatalf("首车应持有轿厢: phase=%s holder=%s", driver.Phase(), driver.Holder())
	}

	// 第二辆车呼梯：排队受理、零写、不抢占当前持有者。
	writes := plc.WriteCount()
	if err := driver.Send("C2", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-2", "handoffId": "H2", "sourceFloorId": "F3", "doorSide": "REAR",
	})); err != nil {
		t.Fatalf("排队受理应成功: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("排队不得产生物理写: %d -> %d", writes, plc.WriteCount())
	}
	if driver.Holder() != "AGV-1" {
		t.Errorf("排队不得抢占当前持有者: %s", driver.Holder())
	}
	vehicle, _, expires, ok := driver.Queued()
	if !ok || vehicle != "AGV-2" || !expires.Equal(clock.Add(30*time.Second)) {
		t.Errorf("排队证据错误: %s %v %v", vehicle, expires, ok)
	}
	if driver.Query("C2") != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("排队命令应先保持 RUNNING: %v", driver.Query("C2"))
	}

	// 30s 过期：排队命令失败并告警，仍然零写、仍然不抢占。
	clock = clock.Add(31 * time.Second)
	driver.Poll(clock)
	if driver.Query("C2") != rcsv1.ExecutionState_EXECUTION_FAILED {
		t.Errorf("排队过期应失败: %v", driver.Query("C2"))
	}
	if _, _, _, ok := driver.Queued(); ok {
		t.Errorf("过期后应清除排队证据")
	}
	if driver.Holder() != "AGV-1" || plc.WriteCount() != writes {
		t.Errorf("过期后不得抢占/写: holder=%s writes=%d", driver.Holder(), plc.WriteCount())
	}
	if obs := driver.Observe(); !containsCode(obs.Faults, FaultQueueExpired) {
		t.Errorf("排队过期应告警: %+v", obs.Faults)
	}

	// 旧会话无释放权：交接单或车辆不匹配一律拒绝且零写。
	if err := driver.Send("R1", elevatorAction(ActionRelease, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H-OLD",
	})); !strings.Contains(err.Error(), ErrSessionMismatch) {
		t.Errorf("旧交接单释放应拒绝: %v", err)
	}
	if err := driver.Send("R2", elevatorAction(ActionRelease, map[string]any{
		"vehicleId": "AGV-2", "handoffId": "H1",
	})); !strings.Contains(err.Error(), ErrSessionMismatch) {
		t.Errorf("非持有车辆释放应拒绝: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("非法释放应零写: %d -> %d", writes, plc.WriteCount())
	}
}

// TestTargetExitEvidence 覆盖 P-26：出口堵塞或目标地图未准备时停止下阶段授权。
func TestTargetExitEvidence(t *testing.T) {
	clock := time.Unix(6000, 0)
	driver, plc := newTestDriver(t, &clock, nil)
	mustSend := func(id, actionType string, params map[string]any) error {
		return driver.Send(id, elevatorAction(actionType, params))
	}
	for i := 0; i < 4; i++ {
		driver.Poll(clock)
	}
	if err := mustSend("C1", ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F2", "doorSide": "FRONT",
	}); err != nil {
		t.Fatalf("呼梯失败: %v", err)
	}
	driver.Poll(clock)
	driver.Poll(clock)
	if err := mustSend("B1", ActionBoarded, map[string]any{"vehicleId": "AGV-1", "handoffId": "H1"}); err != nil {
		t.Fatalf("入梯失败: %v", err)
	}
	if err := mustSend("X1", ActionClose, map[string]any{
		"handoffId": "H1", "doorSide": "FRONT", "doorClear": true,
	}); err != nil {
		t.Fatalf("关门失败: %v", err)
	}
	driver.Poll(clock)
	driver.Poll(clock)
	if err := mustSend("M1", ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	}); err != nil {
		t.Fatalf("选层失败: %v", err)
	}
	driver.Poll(clock)
	if driver.Phase() != PhaseArrived {
		t.Fatalf("应到层: %s", driver.Phase())
	}

	// 出口未清空：拒绝开门且零写，保持 ARRIVED 与轿厢持有。
	writes := plc.WriteCount()
	if err := mustSend("O1", ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "exitClear": false, "targetMapReady": true,
	}); !strings.Contains(err.Error(), ErrExitBlocked) {
		t.Errorf("出口堵塞应停止授权: %v", err)
	}
	if plc.WriteCount() != writes || driver.Holder() != "AGV-1" || driver.Phase() != PhaseArrived {
		t.Errorf("出口堵塞应零写并保持持有: writes=%d holder=%s phase=%s",
			plc.WriteCount(), driver.Holder(), driver.Phase())
	}
	// 目标地图未准备：同样拒绝且零写。
	if err := mustSend("O2", ActionOpen, map[string]any{
		"handoffId": "H1", "doorSide": "REAR", "exitClear": true, "targetMapReady": false,
	}); !strings.Contains(err.Error(), ErrExitBlocked) {
		t.Errorf("地图未准备应停止授权: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("地图未准备应零写: %d -> %d", writes, plc.WriteCount())
	}
	if obs := driver.Observe(); !containsCode(obs.Faults, FaultExitBlocked) {
		t.Errorf("出口堵塞应告警: %+v", obs.Faults)
	}
}

// TestDuplicateAndResetGuards 覆盖同 commandId 幂等/改参拒绝、维护复位守卫。
func TestDuplicateAndResetGuards(t *testing.T) {
	clock := time.Unix(7000, 0)
	driver, plc := newTestDriver(t, &clock, nil)

	if err := driver.Send("D1", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})); err != nil {
		t.Fatalf("呼梯失败: %v", err)
	}
	writes := plc.WriteCount()
	// 同 ID 同动作重发：幂等，不重复写。
	if err := driver.Send("D1", elevatorAction(ActionCall, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "sourceFloorId": "F1", "doorSide": "FRONT",
	})); err != nil {
		t.Errorf("同命令重发应幂等: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("同命令重发不应再写: %d -> %d", writes, plc.WriteCount())
	}
	// 同 ID 改参：拒绝。
	if err := driver.Send("D1", elevatorAction(ActionMove, map[string]any{
		"vehicleId": "AGV-1", "handoffId": "H1", "targetFloorId": "F3", "doorSide": "REAR",
	})); !strings.Contains(err.Error(), ErrDuplicateCommand) {
		t.Errorf("同 ID 改参应拒绝: %v", err)
	}

	// 缺维护授权：拒绝且零写。
	if err := driver.Send("RST1", elevatorAction(ActionReset, nil)); !strings.Contains(err.Error(), ErrMaintenanceRequired) {
		t.Errorf("缺维护授权应拒绝复位: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("缺授权应零写: %d -> %d", writes, plc.WriteCount())
	}
	// 轿厢仍被占用：即使有维护授权也拒绝复位且零写。
	driver.Poll(clock)
	driver.Poll(clock)
	if driver.Phase() != PhaseBoarding {
		t.Fatalf("呼梯应完成并进入 BOARDING: %s", driver.Phase())
	}
	writes = plc.WriteCount()
	if err := driver.Send("RST2", elevatorAction(ActionReset, map[string]any{
		"maintenanceAuthorizationId": "MA-1",
	})); !strings.Contains(err.Error(), ErrHeldByVehicle) {
		t.Errorf("占用中应拒绝复位: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("占用中复位应零写: %d -> %d", writes, plc.WriteCount())
	}
}

// TestAliasActionUsesSameSemantics 校验 `lift.request_floor` 作为 `elevator.call`
// 兼容别名的语义与写入：旧客户端无需改动作名即可呼梯。
func TestAliasActionUsesSameSemantics(t *testing.T) {
	clock := time.Unix(8000, 0)
	driver, plc := newTestDriver(t, &clock, nil)
	if err := driver.Send("L1", elevatorAction(ActionRequestFloor, map[string]any{
		"targetFloorId": "F1", "handoffId": "H1", "vehicleId": "AGV-1",
	})); err != nil {
		t.Fatalf("别名呼梯失败: %v", err)
	}
	// 别名缺 vehicleId 时不允许持有轿厢，必须在写前拒绝。
	driver2, plc2 := newTestDriver(t, &clock, nil)
	if err := driver2.Send("L2", elevatorAction(ActionRequestFloor, map[string]any{
		"targetFloorId": "F1", "handoffId": "H1",
	})); !strings.Contains(err.Error(), ErrInvalidRequest) {
		t.Errorf("别名缺 vehicleId 应拒绝: %v", err)
	}
	if plc2.WriteCount() != 0 {
		t.Errorf("别名缺参数应零写: %d", plc2.WriteCount())
	}
	if driver.Query("L1") == rcsv1.ExecutionState_EXECUTION_REJECTED {
		t.Errorf("别名呼梯不应被拒: %v", driver.Query("L1"))
	}
	if plc.Register(0x04) != 0 {
		t.Errorf("别名呼梯到达前不应写门命令: %d", plc.Register(0x04))
	}
}
