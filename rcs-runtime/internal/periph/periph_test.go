package periph

// rcs-periph 单测（无需数据库/网络）：动作 Schema 校验、四类模拟驱动握手、
// 遥测有界存储与诊断查询（分页/窗口完整性）。

import (
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

func mustParams(t *testing.T, m map[string]any) *structpb.Struct {
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatalf("构造参数失败: %v", err)
	}
	return s
}

func TestSchemaValidation(t *testing.T) {
	cases := []struct {
		name   string
		action *rcsv1.DeviceAction
		ok     bool
	}{
		{"gate 合法", &rcsv1.DeviceAction{ActionType: "gate.request_passage",
			ParameterSchemaId: "rcs.gate.request_passage.v1",
			Parameters:        mustParams(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})}, true},
		{"gate 缺参数", &rcsv1.DeviceAction{ActionType: "gate.request_passage",
			Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1"})}, false},
		{"lift 合法", &rcsv1.DeviceAction{ActionType: "lift.request_floor",
			Parameters: mustParams(t, map[string]any{"targetFloorId": "F2", "handoffId": "H1"})}, true},
		{"conveyor direction 非法", &rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustParams(t, map[string]any{"handoverId": "HV1", "loadId": "L1", "stationPointId": "P1", "direction": "UP"})}, false},
		{"conveyor 合法", &rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustParams(t, map[string]any{"handoverId": "HV1", "loadId": "L1", "stationPointId": "P1", "direction": "LOAD"})}, true},
		{"charger.start 合法", &rcsv1.DeviceAction{ActionType: "charger.start",
			Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})}, true},
		{"未登记动作", &rcsv1.DeviceAction{ActionType: "robot.unknown",
			Parameters: mustParams(t, map[string]any{})}, false},
		{"Schema 不匹配", &rcsv1.DeviceAction{ActionType: "gate.request_passage",
			ParameterSchemaId: "rcs.other.v1",
			Parameters:        mustParams(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateAction(c.action)
			if c.ok && err != nil {
				t.Fatalf("应通过: %v", err)
			}
			if !c.ok && (err == nil || status.Code(err) != codes.InvalidArgument) {
				t.Fatalf("应拒绝: %v", err)
			}
		})
	}
}

func TestSimDriverHandshake(t *testing.T) {
	// 门：请求通行 → 执行中 → 自动完成。
	door := newDriver(&DeviceConfig{ID: "door-01", Kind: KindGate})
	if !hasActionType(door.Capabilities(), "gate.request_passage") {
		t.Errorf("门能力矩阵应包含 gate.request_passage: %+v", door.Capabilities())
	}
	if err := door.Send("CMD-1", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err != nil {
		t.Fatalf("门动作失败: %v", err)
	}
	if st := door.Query("CMD-1"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("刚下发应 RUNNING: %v", st)
	}
	// 同命令重发幂等：不重复执行。
	if err := door.Send("CMD-1", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err != nil {
		t.Fatalf("重发失败: %v", err)
	}
	waitDone(t, door, "CMD-1")

	// 充电：start 保持 RUNNING（等待 stop）。
	charger := newDriver(&DeviceConfig{ID: "charge-01", Kind: KindCharger})
	if err := charger.Send("CMD-C1", &rcsv1.DeviceAction{ActionType: "charger.start"}); err != nil {
		t.Fatalf("充电启动失败: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if st := charger.Query("CMD-C1"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("charger.start 应保持 RUNNING: %v", st)
	}
	if err := charger.Send("CMD-C2", &rcsv1.DeviceAction{ActionType: "charger.stop"}); err != nil {
		t.Fatalf("充电停止失败: %v", err)
	}
	waitDone(t, charger, "CMD-C2")

	// stuck 故障：新动作拒绝（状态失联）。
	door.SetFault("stuck")
	if err := door.Send("CMD-9", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err == nil {
		t.Errorf("stuck 故障应拒绝新动作")
	}
	if obs := door.Observe(); obs.State != "FAULTED" || obs.Fault != "stuck" {
		t.Errorf("stuck 观测应 FAULTED: %+v", obs)
	}
	door.SetFault("")
	if err := door.Send("CMD-10", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err != nil {
		t.Errorf("清除故障后应可用: %v", err)
	}
}

// waitDone 等待命令完成。
func waitDone(t *testing.T, d Driver, commandID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if d.Query(commandID) == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("命令 %s 未完成", commandID)
}

func TestTelemetryStoreQuery(t *testing.T) {
	st := NewTelemetryStore(10)
	base := time.Now().Add(-time.Minute)
	// 写入 12 条（容量 10）：最旧 2 条被覆盖丢弃。
	for i := 0; i < 12; i++ {
		st.Add([]sample{{
			subjectID: "AGV-1", metricName: "soc",
			at: base.Add(time.Duration(i) * time.Second), value: float64(100 - i),
		}})
	}
	accepted, dropped := st.Add([]sample{{
		subjectID: "AGV-1", metricName: "soc",
		at: base.Add(20 * time.Second), value: 80,
	}})
	if accepted != 1 || dropped != 0 {
		t.Errorf("写入结果错误: accepted=%d dropped=%d", accepted, dropped)
	}
	// 查询时间范围：from 早于窗口起点 → incomplete；容量 10 保留最新 10 条。
	items, incomplete, lastAt, _ := st.Query("AGV-1", "soc",
		base.Add(-time.Hour), time.Now(), 100, time.Time{})
	if incomplete != true {
		t.Errorf("早于窗口起点应 incomplete")
	}
	if len(items) != 10 || items[len(items)-1].value != 80 {
		t.Errorf("查询结果错误: len=%d last=%v", len(items), items[len(items)-1].value)
	}
	if lastAt == nil {
		t.Errorf("应返回最新样本时间")
	}
	// 分页：limit 1 返回游标。
	items2, _, _, next := st.Query("AGV-1", "soc", time.Time{}, time.Now(), 1, time.Time{})
	if len(items2) != 1 || next.IsZero() {
		t.Errorf("分页错误: len=%d next=%v", len(items2), next)
	}
	// 指标隔离：未写入指标无结果。
	items3, _, _, _ := st.Query("AGV-1", "soc2", time.Time{}, time.Now(), 100, time.Time{})
	if len(items3) != 0 {
		t.Errorf("指标隔离失败: %d", len(items3))
	}
}

func TestCapabilitiesByKind(t *testing.T) {
	for kind, want := range map[string][]string{
		KindGate: {"gate.request_passage", "gate.open", "gate.close",
			"gate.hold_open", "gate.hold_close", "gate.reset"},
		KindLift:     {"lift.request_floor"},
		KindConveyor: {"conveyor.request_transfer"},
		KindCharger:  {"charger.start", "charger.stop"},
	} {
		got := capabilitiesFor(kind)
		if len(got) != len(want) {
			t.Errorf("%s 能力数量 %d，期望 %d", kind, len(got), len(want))
			continue
		}
		for i := range got {
			if got[i].GetActionType() != want[i] {
				t.Errorf("%s 能力 %s，期望 %s", kind, got[i].GetActionType(), want[i])
			}
		}
	}
}

// hasActionType 判断能力矩阵是否包含指定动作。
func hasActionType(actions []*rcsv1.SupportedAction, want string) bool {
	for _, action := range actions {
		if action.GetActionType() == want {
			return true
		}
	}
	return false
}
