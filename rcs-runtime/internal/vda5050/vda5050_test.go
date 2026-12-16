package vda5050

// VDA 5050 适配器单测（无需数据库/MQTT）：协议解析与版本校验、主题构建、
// 状态与能力归一化、旧报文拒绝、连接代次与执行状态推断。

import (
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

func testDevice(version string) *deviceState {
	return &deviceState{
		cfg:          &VehicleConfig{ID: "AGV-1", Protocol: version, Model: "sim-agv"},
		actionStates: make(map[string]string),
	}
}

// state 构造状态报文。
func statePayload(version, orderID string, updateID, headerID int) *stateMessage {
	return &stateMessage{
		HeaderId: headerID, Version: version, OrderId: orderID, OrderUpdateId: updateID,
		OperatingMode: "AUTOMATIC",
		Load:          loadInfo{Loads: []loadItem{}, LoadState: "EMPTY"},
	}
}

func TestTopicBuilding(t *testing.T) {
	t21 := topics("rcs/sim", VersionVDA210, "AGV-1")
	if t21["state"] != "rcs/sim/state/AGV-1" || t21["order"] != "rcs/sim/order/AGV-1" {
		t.Errorf("2.1.0 主题错误: %v", t21)
	}
	t30 := topics("rcs/sim", VersionVDA301, "AGV-2")
	if t30["state"] != "rcs/sim/v3/state/AGV-2" || t30["instantActions"] != "rcs/sim/v3/instantActions/AGV-2" {
		t.Errorf("3.0.1 主题错误: %v", t30)
	}
}

func TestApplyStateNormalization(t *testing.T) {
	d := testDevice(VersionVDA210)
	s := statePayload("2.1.0", "ORD-1", 3, 1)
	s.Driving = true
	s.AgvPosition = pos{X: 5, Y: 2, Theta: 1.5, MapId: "map-sim"}
	soc := 87.5
	s.BatteryState = &soc
	s.Load = loadInfo{Loads: []loadItem{{LoadId: "L1", LoadType: "cart"}}, LoadState: "PRESENT"}
	s.Errors = []errorMsg{{ErrorType: "B", ErrorLevel: "WARNING", ErrorText: "低电量"}}
	s.ActionStates = []actionState{{ActionId: "a1", ActionType: "lift", ActionStatus: "RUNNING"}}

	if !applyState(d, s, time.Now()) {
		t.Fatalf("状态应被接受")
	}
	snap := buildSnapshot(d)
	if snap.GetMode() != rcsv1.DeviceSnapshot_FAULTED {
		t.Errorf("故障模式归一化错误: %v", snap.GetMode())
	}
	if snap.GetLoad().GetState() != rcsv1.ObservedLoad_PRESENT ||
		snap.GetLoad().GetLoad().GetLoadId() != "L1" {
		t.Errorf("载荷归一化错误: %+v", snap.GetLoad())
	}
	if snap.SocPercent == nil || *snap.SocPercent != 87.5 {
		t.Errorf("电量归一化错误: %v", snap.SocPercent)
	}
	if snap.GetPose().GetXM() != 5 || snap.GetPose().GetMapId() != "map-sim" {
		t.Errorf("位姿归一化错误: %+v", snap.GetPose())
	}
	if len(snap.GetActiveProtocolCommands()) != 2 {
		t.Errorf("活动协议命令应为订单+动作共 2 条，got %d", len(snap.GetActiveProtocolCommands()))
	}
	// 终态：动作 FINISHED、停止行驶 → 无活动动作。
	d2 := testDevice(VersionVDA210)
	final := statePayload("2.1.0", "ORD-1", 3, 2)
	final.Driving = false
	final.ActionStates = []actionState{{ActionId: "a1", ActionStatus: "FINISHED"}}
	if !applyState(d2, final, time.Now()) {
		t.Fatalf("终态应被接受")
	}
	if len(buildSnapshot(d2).GetActiveProtocolCommands()) != 1 {
		t.Errorf("终态后仅保留订单引用，got %d", len(buildSnapshot(d2).GetActiveProtocolCommands()))
	}
}

func TestApplyStateRejectsOldAndUnexpected(t *testing.T) {
	d := testDevice(VersionVDA301)
	// 正常状态。
	if !applyState(d, statePayload("3.0.1", "ORD-1", 5, 10), time.Now()) {
		t.Fatalf("首条状态应接受")
	}
	// 非预期版本：报文版本与设备配置不符 → 拒绝，状态不推进。
	if applyState(d, statePayload("2.1.0", "ORD-X", 9, 20), time.Now()) {
		t.Errorf("非预期版本应拒绝")
	}
	if d.lastOrderID != "ORD-1" || d.lastOrderUpdateID != 5 {
		t.Errorf("非预期版本不应推进状态: %s@%d", d.lastOrderID, d.lastOrderUpdateID)
	}
	// 旧 headerId：序号回退 → 拒绝。
	if applyState(d, statePayload("3.0.1", "ORD-2", 6, 9), time.Now()) {
		t.Errorf("旧 headerId 应拒绝")
	}
	if d.lastOrderID != "ORD-1" {
		t.Errorf("旧 headerId 不应推进订单: %s", d.lastOrderID)
	}
	// 旧订单更新号：同订单更新号回退（乱序迟到状态）→ 拒绝。
	if applyState(d, statePayload("3.0.1", "ORD-1", 3, 11), time.Now()) {
		t.Errorf("旧订单更新号应拒绝")
	}
	// 同更新号重放：允许（重复消息不推进但可接受）。
	if !applyState(d, statePayload("3.0.1", "ORD-1", 5, 12), time.Now()) {
		t.Errorf("同更新号重放应接受")
	}
}

func TestApplyConnectionGeneration(t *testing.T) {
	d := testDevice(VersionVDA210)
	now := time.Now()
	applyConnection(d, &connectionMessage{Version: "2.1.0", ConnectionState: "ONLINE"}, now)
	if !d.online || d.generation != 1 {
		t.Errorf("首次上线代次应为 1: %+v", d)
	}
	if buildSnapshot(d).GetSession().GetSessionGeneration() != 1 {
		t.Errorf("快照会话代次错误")
	}
	applyConnection(d, &connectionMessage{Version: "2.1.0", ConnectionState: "OFFLINE"}, now)
	if d.online || buildSnapshot(d).GetMode() != rcsv1.DeviceSnapshot_OFFLINE {
		t.Errorf("离线应置 OFFLINE 模式")
	}
	// 重连：代次递增，恢复自动模式基线。
	applyConnection(d, &connectionMessage{Version: "2.1.0", ConnectionState: "ONLINE"}, now)
	if d.generation != 2 {
		t.Errorf("重连代次应递增到 2，got %d", d.generation)
	}
	if buildSnapshot(d).GetMode() != rcsv1.DeviceSnapshot_AUTOMATIC {
		t.Errorf("重连后应恢复 AUTOMATIC 基线")
	}
}

func TestInferExecutionState(t *testing.T) {
	d := testDevice(VersionVDA210)
	// 订单：车辆当前订单匹配、无活动动作、停止 → SUCCEEDED。
	if !applyState(d, statePayload("2.1.0", "ORD-1", 2, 1), time.Now()) {
		t.Fatalf("状态应接受")
	}
	if st := inferOrderState(d, &rcsv1.ProtocolCommandRef{OrderId: "ORD-1", OrderUpdateId: protoUint32(2)}); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("终态订单应 SUCCEEDED，got %v", st)
	}
	// 车辆当前订单不同 → UNKNOWN。
	if st := inferOrderState(d, &rcsv1.ProtocolCommandRef{OrderId: "ORD-9", OrderUpdateId: protoUint32(2)}); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("订单不匹配应 UNKNOWN，got %v", st)
	}
	// 动作 RUNNING → RUNNING；FAILED → FAILED。
	if !applyState(d, statePayload("2.1.0", "ORD-1", 3, 2), time.Now()) {
		t.Fatalf("状态应接受")
	}
	if !applyState(d, statePayload("2.1.0", "ORD-1", 3, 3), time.Now()) {
		t.Fatalf("状态应接受")
	}
	// 覆盖动作进度。
	d.actionStates["act-1"] = "RUNNING"
	if st := inferActionState(d, "act-1"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("RUNNING 动作应推断 RUNNING，got %v", st)
	}
	d.actionStates["act-1"] = "FINISHED"
	if st := inferActionState(d, "act-1"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("FINISHED 动作应推断 SUCCEEDED，got %v", st)
	}
	if st := inferActionState(d, "act-missing"); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("缺失动作应 UNKNOWN，got %v", st)
	}
}

func TestBuildOrderMapping(t *testing.T) {
	// 稳定映射：orderId=robotOrderKey、orderUpdateId=updateIndex；actionId=commandId。
	cfg := Config{SiteID: "site-a", Namespace: "ns", Vehicles: []VehicleConfig{
		{ID: "AGV-1", Protocol: VersionVDA210},
	}}
	s := NewService(cfg, nil)
	d := s.device("AGV-1")
	ref := s.buildProtocolRef(d, "order", &rcsv1.SendCommandRequest{
		Payload: &rcsv1.SendCommandRequest_RobotOrder{
			RobotOrder: &rcsv1.RobotOrder{RobotOrderKey: "RK-1", UpdateIndex: 4},
		},
	})
	if ref.GetOrderId() != "RK-1" || ref.OrderUpdateId == nil || *ref.OrderUpdateId != 4 {
		t.Errorf("订单稳定映射错误: %+v", ref)
	}
	refA := s.buildProtocolRef(d, "action", &rcsv1.SendCommandRequest{
		CommandId: "CMD-A1", Payload: &rcsv1.SendCommandRequest_RobotAction{
			RobotAction: &rcsv1.DeviceAction{ActionType: "lift"},
		},
	})
	if refA.GetActionId() != "CMD-A1" {
		t.Errorf("即时动作稳定映射错误: %+v", refA)
	}
}
