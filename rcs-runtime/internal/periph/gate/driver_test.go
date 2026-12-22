package gate

// 门阶段机单测：开门超时、故障/矛盾隔离、常开常闭、通行持有与写入守卫。
// 验收锚点 P-18–P-21 的适配器级闭环在 tests/integration/periph_gate_test.go。

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/modbus"
)

// gateAction 构造门动作及参数。
func gateAction(actionType string, params map[string]any) *rcsv1.DeviceAction {
	action := &rcsv1.DeviceAction{ActionType: actionType, ParameterSchemaId: SchemaID(actionType)}
	if params != nil {
		if st, err := structpb.NewStruct(params); err == nil {
			action.Parameters = st
		}
	}
	return action
}

func TestOpenTimeoutAndFaultIsolation(t *testing.T) {
	clock := time.Unix(1000, 0)
	plc := NewSimulatedPLC()
	plc.SetAutoArrive(false)
	opts := DefaultOptions(1)
	opts.OpenTimeout = 5 * time.Second
	opts.Clock = func() time.Time { return clock }
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}

	// 开回执成功但限位未到：保持 RUNNING，不放行。
	if err := driver.Send("C1", gateAction(ActionOpen, nil)); err != nil {
		t.Fatalf("开门下发失败: %v", err)
	}
	if st := driver.Query("C1"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("开门后应 RUNNING: %v", st)
	}
	driver.Poll(clock)
	if driver.Phase() != PhaseOpening || driver.Query("C1") != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("限位未到不应放行: phase=%s state=%v", driver.Phase(), driver.Query("C1"))
	}
	if obs := driver.Observe(); obs.State != "BUSY" {
		t.Errorf("执行中应为 BUSY: %+v", obs)
	}

	// 超时：命令转 UNKNOWN，阶段 Unknown 并告警，不产生"可通行"。
	clock = clock.Add(opts.OpenTimeout + time.Second)
	driver.Poll(clock)
	if st := driver.Query("C1"); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("开门超时应 UNKNOWN: %v", st)
	}
	if driver.Phase() != PhaseUnknown {
		t.Errorf("开门超时应 Unknown: %s", driver.Phase())
	}
	if obs := driver.Observe(); obs.State != "FAULTED" || !containsCode(obs.Faults, FaultOpenTimeout) {
		t.Errorf("开门超时应告警: %+v", obs)
	}

	// 限位矛盾：新鲜反馈隔离，不放行且告警。
	plc.SetRegisters(0x1A, 0x000C, 0x0001)
	driver.Poll(clock)
	fb, _ := driver.LastFeedback()
	if driver.Phase() != PhaseUnknown || fb.Passable() {
		t.Errorf("矛盾反馈应隔离: phase=%s", driver.Phase())
	}
	if !containsCode(fb.FaultCodes(), FaultLimitContradiction) {
		t.Errorf("应产生矛盾故障码: %+v", fb)
	}

	// 故障位优先于开到位：同样不得放行。
	plc.SetRegisters(0x1A, 0x0005, 0x0001)
	driver.Poll(clock)
	fb, _ = driver.LastFeedback()
	if !fb.Fault || !containsCode(fb.FaultCodes(), FaultBit) {
		t.Errorf("故障位应优先: %+v", fb)
	}
}

func TestHoldOpenAndHoldCloseModes(t *testing.T) {
	clock := time.Unix(2000, 0)
	plc := NewSimulatedPLC()
	opts := DefaultOptions(1)
	opts.Clock = func() time.Time { return clock }
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}

	if err := driver.Send("H1", gateAction(ActionHoldOpen, nil)); err != nil {
		t.Fatalf("常开下发失败: %v", err)
	}
	driver.Poll(clock)
	if driver.Phase() != PhasePassable || driver.Mode() != ModeHoldOpen {
		t.Errorf("常开应进入 Passable/HOLD_OPEN: phase=%s mode=%s", driver.Phase(), driver.Mode())
	}
	if st := driver.Query("H1"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("常开应成功: %v", st)
	}

	// 常闭：关门并清零，进入 HOLD_CLOSE。
	if err := driver.Send("H2", gateAction(ActionHoldClose, map[string]any{"channelClear": true})); err != nil {
		t.Fatalf("常闭下发失败: %v", err)
	}
	driver.Poll(clock) // 关到位 → 清零
	driver.Poll(clock) // 读回清零 → 成功
	if driver.Mode() != ModeHoldClose || driver.Phase() != PhaseAvailable {
		t.Errorf("常闭应进入 HOLD_CLOSE/AVAILABLE: phase=%s mode=%s", driver.Phase(), driver.Mode())
	}
	if st := driver.Query("H2"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("常闭应成功: %v", st)
	}

	// 常闭期间拒绝开门且零写。
	writes := plc.WriteCount()
	if err := driver.Send("H3", gateAction(ActionOpen, nil)); !strings.Contains(err.Error(), ErrHoldClosed) {
		t.Errorf("常闭应拒绝开门: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("常闭拒绝开门应零写: %d -> %d", writes, plc.WriteCount())
	}

	// 显式关门解除常闭，随后允许开门。
	if err := driver.Send("H4", gateAction(ActionClose, map[string]any{"channelClear": true})); err != nil {
		t.Fatalf("解除常闭失败: %v", err)
	}
	if driver.Mode() != ModeAutomatic {
		t.Errorf("关门应解除常闭: %s", driver.Mode())
	}
	if err := driver.Send("H5", gateAction(ActionOpen, nil)); err != nil {
		t.Errorf("解除常闭后应允许开门: %v", err)
	}
}

func TestPassageHoldCloseGuardAndWriteWhitelist(t *testing.T) {
	clock := time.Unix(3000, 0)
	plc := NewSimulatedPLC()
	opts := DefaultOptions(1)
	opts.Clock = func() time.Time { return clock }
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}

	// 第一辆车通行并持有通道。
	if err := driver.Send("P1", gateAction(ActionRequestPassage, map[string]any{"vehicleId": "AGV-1"})); err != nil {
		t.Fatalf("通行下发失败: %v", err)
	}
	driver.Poll(clock)
	if driver.Phase() != PhaseOccupied || driver.Holder() != "AGV-1" {
		t.Errorf("通行应占住通道: phase=%s holder=%s", driver.Phase(), driver.Holder())
	}

	// 第二辆车争门：拒绝且零写，原会话保持。
	writes := plc.WriteCount()
	if err := driver.Send("P2", gateAction(ActionRequestPassage, map[string]any{"vehicleId": "AGV-2"})); !strings.Contains(err.Error(), ErrHeldBySession) {
		t.Errorf("第二辆车应拒绝: %v", err)
	}
	if driver.Holder() != "AGV-1" || plc.WriteCount() != writes {
		t.Errorf("原会话应持有且零写: holder=%s writes=%d/%d", driver.Holder(), plc.WriteCount(), writes)
	}

	// 车尾未清空：关门拒绝且零写。
	if err := driver.Send("C1", gateAction(ActionClose, nil)); !strings.Contains(err.Error(), ErrChannelNotClear) {
		t.Errorf("无清空证据应拒绝关门: %v", err)
	}
	if plc.WriteCount() != writes {
		t.Errorf("车尾未清空应零写: %d -> %d", writes, plc.WriteCount())
	}

	// 写入守卫：普通动作不能写全局复位字，拒绝且零写。
	if err := driver.applyLocked(modbus.RegisterWrite{Address: 0x0000, Values: []uint16{0xFFFF}}, clock); !errors.Is(err, modbus.ErrGlobalReset) {
		t.Errorf("全局复位写入应拒绝: %v", err)
	}
	if plc.WriteCount() != writes || driver.RejectedWrites() == 0 {
		t.Errorf("守卫拒绝应零写并计数: writes=%d rejected=%d", plc.WriteCount(), driver.RejectedWrites())
	}
}

func TestRemoteIODriverUsesFC16AndResetShape(t *testing.T) {
	clock := time.Unix(4000, 0)
	plc := NewSimulatedPLC()
	opts := DefaultOptions(RemoteIOChannel)
	opts.Clock = func() time.Time { return clock }
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造 RemoteIO 驱动失败: %v", err)
	}
	if err := driver.Send("R1", gateAction(ActionOpen, nil)); err != nil {
		t.Fatalf("RemoteIO 开门失败: %v", err)
	}
	driver.Poll(clock)
	if driver.Phase() != PhasePassable {
		t.Fatalf("RemoteIO 开门应可通行: %s", driver.Phase())
	}
	writes := plc.Writes()
	if len(writes) != 1 || writes[0].Address != modbus.RemoteIOOutputStart ||
		writes[0].Function != modbus.FCWriteMultipleRegisters ||
		len(writes[0].Values) != 2 || writes[0].Values[0] != 1 || writes[0].Values[1] != 0 {
		t.Errorf("RemoteIO 开门应 FC16 [1,0]: %+v", writes)
	}
	if fb, ok := driver.LastFeedback(); !ok || fb.FaultObservable {
		t.Errorf("RemoteIO 故障能力应不可观测: %+v", fb)
	}

	// 维护复位：清输出 [0,0]，写后读回成功。
	if err := driver.Send("R2", gateAction(ActionReset, map[string]any{"maintenanceAuthorizationId": "MA-1"})); err != nil {
		t.Fatalf("RemoteIO 复位失败: %v", err)
	}
	writes = plc.Writes()
	last := writes[len(writes)-1]
	if last.Address != modbus.RemoteIOOutputStart || last.Values[0] != 0 || last.Values[1] != 0 {
		t.Errorf("RemoteIO 复位应写 0x3008=[0,0]: %+v", last)
	}
	if driver.Query("R2") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("RemoteIO 复位应成功")
	}
}

func TestDuplicateCommandIDRejected(t *testing.T) {
	clock := time.Unix(5000, 0)
	plc := NewSimulatedPLC()
	opts := DefaultOptions(1)
	opts.Clock = func() time.Time { return clock }
	driver, err := NewDriver(opts, plc)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	if err := driver.Send("D1", gateAction(ActionOpen, nil)); err != nil {
		t.Fatalf("开门失败: %v", err)
	}
	if err := driver.Send("D1", gateAction(ActionClose, map[string]any{"channelClear": true})); !strings.Contains(err.Error(), ErrDuplicateCommand) {
		t.Errorf("同 ID 改参应拒绝: %v", err)
	}
}
