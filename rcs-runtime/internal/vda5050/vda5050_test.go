package vda5050

// VDA 5050 适配器单测（无需数据库/MQTT）：协议解析与版本校验、主题构建、
// 状态与能力归一化、旧报文拒绝、连接代次与执行状态推断。

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050/gateway"
)

func testDevice(version string) *deviceState {
	return &deviceState{
		cfg:          &VehicleConfig{ID: "AGV-1", Protocol: version, Model: "sim-agv"},
		actionStates: make(map[string]string),
		// 夹具车型声明支持地图版本（LOAD_CONFIRM 事件型，TTL=0）：与生产路径
		// 从 profile 注入的能力位一致，避免把“未注入”误当能力 N/A。
		mapRevisionSupported: true,
		mapRevisionSource:    gateway.MapRevisionSourceLoadConfirm,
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
	// R02 纠正：订单匹配、无活动动作且已停车，只说明“当前没有在跑的动作”，
	// 不代表已到终点。缺少 nodeStates/edgeStates/lastNodeSequenceId 与终点位置等
	// 完成证据时必须保持 UNKNOWN，禁止把“停车即成功”固化为期望。
	if !applyState(d, statePayload("2.1.0", "ORD-1", 2, 1), time.Now()) {
		t.Fatalf("状态应接受")
	}
	if st := inferOrderState(d, &rcsv1.ProtocolCommandRef{OrderId: "ORD-1", OrderUpdateId: protoUint32(2)}); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("缺少终点/边/动作证据时应 UNKNOWN，got %v", st)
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

// TestOrderMapRevisionEvidence（ACC-R02-03）：订单声明 mapRevision 时，车端同 mapId
// 旧版本或未上报都不得判成功；只有版本一致且其它完成证据齐备才 SUCCEEDED。
func TestOrderMapRevisionEvidence(t *testing.T) {
	order := &rcsv1.RobotOrder{
		RobotOrderKey: "ORD-MAP", UpdateIndex: 0, MapRevision: "a1b2c3d4e5f60718",
		Nodes: []*rcsv1.RouteNode{
			{NodeId: "A", Pose: &rcsv1.Pose{MapId: "map-lab", FrameId: "A", XM: 1, YM: 1}},
			{NodeId: "C", Pose: &rcsv1.Pose{MapId: "map-lab", FrameId: "C", XM: 5, YM: 1}},
		},
		Edges: []*rcsv1.RouteEdge{{EdgeId: "E-AC", StartNodeId: "A", EndNodeId: "C"}},
	}
	// deviceMapVersion 为空表示车端未上报 maps（地图版本不可证明）。
	build := func(deviceMapVersion string) *deviceState {
		d := testDevice(VersionVDA301)
		d.staleAfter = time.Hour
		trueVal := true
		seq := 2
		s := statePayload("3.0.1", "ORD-MAP", 0, 1)
		s.Timestamp = "2026-12-21T10:00:00.000Z"
		s.AgvPosition = pos{X: 5, Y: 1, MapId: "map-lab", PositionInitialized: &trueVal}
		s.LastNodeId = "C"
		s.LastNodeSequenceId = &seq
		s.NodeStates = []nodeState{{NodeId: "A", Released: true},
			{NodeId: "C", SequenceId: 2, Released: true}}
		s.EdgeStates = []edgeState{{EdgeId: "E-AC", SequenceId: 1, Released: true}}
		if deviceMapVersion != "" {
			s.Maps = []mapRef{{MapId: "map-lab", MapVersion: deviceMapVersion}}
		}
		if !applyState(d, s, time.Now()) {
			t.Fatalf("状态应接受（车辆地图版本 %q）", deviceMapVersion)
		}
		d.mu.Lock()
		d.orderEvidence = orderEvidenceOf(order)
		d.mu.Unlock()
		return d
	}
	ref := &rcsv1.ProtocolCommandRef{OrderId: "ORD-MAP", OrderUpdateId: protoUint32(0)}
	// 同 mapId 旧版本（16 位内容哈希）：完成证据齐备也不得判成功。
	if st := inferOrderState(build("0f1e2d3c4b5a6978"), ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("同 mapId 旧 revision 不得判成功，got %v", st)
	}
	// 车端未上报地图版本：不可证明，回退 UNKNOWN。
	if st := inferOrderState(build(""), ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("缺地图版本证据应 UNKNOWN，got %v", st)
	}
	// 版本一致：正例判成功。
	if st := inferOrderState(build("a1b2c3d4e5f60718"), ref); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("版本一致且证据齐备应 SUCCEEDED，got %v", st)
	}
	// 快照须把车端地图版本上报核心（可核对证据）。
	if maps := buildSnapshot(build("a1b2c3d4e5f60718")).GetMaps(); len(maps) != 1 ||
		maps[0].GetMapId() != "map-lab" || maps[0].GetMapVersion() != "a1b2c3d4e5f60718" {
		t.Errorf("快照应携带车端地图版本，got %+v", maps)
	}
}

// TestMapRevisionCapabilityGate 覆盖能力位在运行时的两个消费点：
//   - 下发门禁：订单要求 revision 时按 profile 能力码拒绝；
//   - normalize 判定：能力 N/A 以 profile 为依据，而非只看 maps[] 是否为空。
func TestMapRevisionCapabilityGate(t *testing.T) {
	start := uint32(0)
	order := &rcsv1.RobotOrder{RobotOrderKey: "O-1", StartSequence: &start, MapRevision: "a1b2c3d4e5f60718"}
	if !orderRequiresMapRevision(order) {
		t.Errorf("带起始序号且声明 revision 的订单应进入能力门禁")
	}
	if orderRequiresMapRevision(&rcsv1.RobotOrder{MapRevision: "a1b2c3d4e5f60718"}) {
		t.Errorf("legacy 订单（无起始序号）不应进入 revision 门禁")
	}

	cases := []struct {
		name     string
		support  bool
		source   gateway.MapRevisionSource
		ttl      time.Duration
		wantCode string
	}{
		{"不支持", false, gateway.MapRevisionSourceNone, 0, "MAP_REVISION_CAPABILITY_MISSING"},
		{"装载确认", true, gateway.MapRevisionSourceLoadConfirm, 0, ""},
		{"事件型带TTL", true, gateway.MapRevisionSourceLoadConfirm, 5 * time.Second, "MAP_REVISION_TTL_INVALID"},
		{"factsheet未启用", true, gateway.MapRevisionSourceFactsheet, time.Hour, "MAP_REVISION_SOURCE_NOT_EFFECTIVE"},
		{"来源NONE", true, gateway.MapRevisionSourceNone, 0, "MAP_REVISION_CAPABILITY_MISSING"},
	}
	for _, c := range cases {
		d := testDevice(VersionVDA210)
		d.mapRevisionSupported = c.support
		d.mapRevisionSource = c.source
		d.mapRevisionTTL = c.ttl
		if code, _ := d.mapRevisionGate(); code != c.wantCode {
			t.Errorf("%s：能力码应为 %q，实际 %q", c.name, c.wantCode, code)
		}
	}

	// 能力 N/A 由 profile 决定：即使车端声明了 maps[]，不支持 revision 的车型
	// 仍判能力 N/A；支持车型未声明 maps[] 则是证据缺失（not declared）。
	d := testDevice(VersionVDA210)
	d.mapVersions = map[string]string{"map-lab": "a1b2c3d4e5f60718"}
	d.mapRevisionSupported = false
	if got := d.mapRevisionVerdictOf("map-lab", "a1b2c3d4e5f60718"); got != mapRevisionCapabilityNA {
		t.Errorf("profile 不支持时应判能力 N/A，实际 %v", got)
	}
	d.mapRevisionSupported = true
	d.mapVersions = nil
	if got := d.mapRevisionVerdictOf("map-lab", "a1b2c3d4e5f60718"); got != mapRevisionNotDeclared {
		t.Errorf("支持车型未声明 maps[] 应判证据缺失，实际 %v", got)
	}
}

// TestExpectedLastNodeSequenceIdAbsentIsUnknown（R02-01）：终到序号未声明时完成
// 判定必须保持 UNKNOWN，不得用“已停车/无活动动作”推断段成功。
func TestExpectedLastNodeSequenceIdAbsentIsUnknown(t *testing.T) {
	d := testDevice(VersionVDA210)
	d.driving = false
	seq := 2
	d.lastNodeSequenceID = &seq
	d.lastOrderUpdateID = 2
	d.orderEvidence = orderEvidenceRecord{
		has: true, orderID: "ORD-1", update: 2,
		terminalSeqDeclared: false, // 未声明终到序号
	}
	st := inferOrderState(d, &rcsv1.ProtocolCommandRef{
		OrderId: "ORD-1", OrderUpdateId: protoUint32(2),
	})
	if st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("expectedLastNodeSequenceId 缺省时必须 UNKNOWN，实际 %v", st)
	}
}

// TestOrderContractZeroPoseAndEmptySegments（R02-S4）：显式全零 targetPose 与空
// authorizedSegments 必须在下发前被识别为契约违规，禁止用 0 坐标或空授权补齐。
func TestOrderContractZeroPoseAndEmptySegments(t *testing.T) {
	released := uint32(2)
	bad := &rcsv1.RobotOrder{
		RobotOrderKey: "RO-T-ZERO", ReleasedThroughSequence: &released,
		Nodes: []*rcsv1.RouteNode{
			{NodeId: "N1", Pose: &rcsv1.Pose{MapId: "map-lab"}},
			{NodeId: "N2", Pose: &rcsv1.Pose{MapId: "map-lab"}},
		},
		TargetPose: &rcsv1.Pose{MapId: "map-lab"}, // mapId 有值但 xM/yM 全零
	}
	got := orderContractViolations(bad)
	var hasSeg, hasPose bool
	for _, v := range got {
		switch v {
		case "AUTHORIZED_SEGMENTS_MISSING":
			hasSeg = true
		case "TARGET_POSE_UNUSABLE":
			hasPose = true
		}
	}
	if !hasSeg || !hasPose {
		t.Errorf("全零位姿/空授权段必须判违例，实际 %v", got)
	}
}

// TestOrderMapRevisionEmptyVerdict 覆盖空 revision 的两条分支（23Q0 §11.6 / Q-10）：
//   - v2 段订单（StartSequence 声明）空版本：完成判定必须 UNKNOWN，并留下
//     MAP_REVISION_MISSING 证据，绝不能判成功；
//   - legacy 直接订单（无 StartSequence）空版本：按其余证据判定成功，
//     证据记 LEGACY_NO_REVISION（R02 记 N/A，不构成版本匹配）。
func TestOrderMapRevisionEmptyVerdict(t *testing.T) {
	start := uint32(0)
	build := func(withStart bool) *deviceState {
		order := &rcsv1.RobotOrder{
			RobotOrderKey: "ORD-EMPTY", UpdateIndex: 0,
			Nodes: []*rcsv1.RouteNode{
				{NodeId: "A", Pose: &rcsv1.Pose{MapId: "map-lab", FrameId: "A", XM: 1, YM: 1}},
				{NodeId: "C", Pose: &rcsv1.Pose{MapId: "map-lab", FrameId: "C", XM: 5, YM: 1}},
			},
			Edges: []*rcsv1.RouteEdge{{EdgeId: "E-AC", StartNodeId: "A", EndNodeId: "C"}},
		}
		if withStart {
			order.StartSequence = &start
		}
		d := testDevice(VersionVDA301)
		d.staleAfter = time.Hour
		trueVal := true
		seq := 2
		s := statePayload("3.0.1", "ORD-EMPTY", 0, 1)
		s.Timestamp = "2026-12-21T10:00:00.000Z"
		s.AgvPosition = pos{X: 5, Y: 1, MapId: "map-lab", PositionInitialized: &trueVal}
		s.LastNodeId = "C"
		s.LastNodeSequenceId = &seq
		s.NodeStates = []nodeState{{NodeId: "A", Released: true},
			{NodeId: "C", SequenceId: 2, Released: true}}
		s.EdgeStates = []edgeState{{EdgeId: "E-AC", SequenceId: 1, Released: true}}
		if !applyState(d, s, time.Now()) {
			t.Fatalf("状态应接受（withStart=%v）", withStart)
		}
		d.mu.Lock()
		d.orderEvidence = orderEvidenceOf(order)
		d.mu.Unlock()
		return d
	}
	ref := &rcsv1.ProtocolCommandRef{OrderId: "ORD-EMPTY", OrderUpdateId: protoUint32(0)}

	// v2 段订单：空版本 → UNKNOWN + MAP_REVISION_MISSING。
	v2 := build(true)
	if st := inferOrderState(v2, ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("v2 单空 revision 必须 UNKNOWN，got %v", st)
	}
	if !hasFaultCode(buildSnapshot(v2).GetFaults(), "MAP_REVISION_MISSING") {
		t.Errorf("v2 单空 revision 应留 MAP_REVISION_MISSING 证据: %+v",
			buildSnapshot(v2).GetFaults())
	}

	// legacy 直接订单：空版本 → 其余证据齐备判成功，证据记 LEGACY_NO_REVISION。
	legacy := build(false)
	if st := inferOrderState(legacy, ref); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("legacy 单空 revision 应按其余证据判成功，got %v", st)
	}
	if !hasFaultCode(buildSnapshot(legacy).GetFaults(), "LEGACY_NO_REVISION") {
		t.Errorf("legacy 单应留 LEGACY_NO_REVISION 证据: %+v",
			buildSnapshot(legacy).GetFaults())
	}
}

// hasFaultCode 判断快照故障列表中是否存在指定业务码。
func hasFaultCode(faults []*rcsv1.Issue, code string) bool {
	for _, f := range faults {
		if f.GetCode() == code {
			return true
		}
	}
	return false
}

// TestBuildOrderStrictEncoding 订单严格编码：节点/边交错序号、续单衔接与非法订单拒绝（Q03）。
func TestBuildOrderStrictEncoding(t *testing.T) {
	node := func(id string) *rcsv1.RouteNode {
		return &rcsv1.RouteNode{NodeId: id, Pose: &rcsv1.Pose{MapId: "map-sim", XM: 1, YM: 2}}
	}
	edge := func(id, start, end string) *rcsv1.RouteEdge {
		return &rcsv1.RouteEdge{EdgeId: id, StartNodeId: start, EndNodeId: end}
	}
	// 基础订单：node 0 → edge 1 → node 2 → edge 3 → node 4，全部已释放。
	base := &rcsv1.RobotOrder{
		RobotOrderKey: "RK-1", UpdateIndex: 0,
		Nodes: []*rcsv1.RouteNode{node("N1"), node("N2"), node("N3")},
		Edges: []*rcsv1.RouteEdge{edge("E1", "N1", "N2"), edge("E2", "N2", "N3")},
	}
	om, track, err := buildOrderMessage(base, orderTrack{}, 1, "2026-12-17T00:00:00.000Z", VersionVDA301)
	if err != nil {
		t.Fatalf("基础订单应通过: %v", err)
	}
	if len(om.Nodes) != 3 || len(om.Edges) != 2 {
		t.Fatalf("节点/边数量错误: %+v", om)
	}
	for i, n := range om.Nodes {
		if n.SequenceId != 2*i || !n.Released {
			t.Errorf("节点 %d 序号/释放错误: %+v（期望序号 %d、已释放）", i, n, 2*i)
		}
	}
	for i, e := range om.Edges {
		if e.SequenceId != 2*i+1 || !e.Released {
			t.Errorf("边 %d 序号/释放错误: %+v（期望序号 %d、已释放）", i, e, 2*i+1)
		}
	}
	if !track.has || track.orderID != "RK-1" || track.update != 0 || track.tailSeq != 4 || track.lastNodeID != "N3" {
		t.Errorf("尾段跟踪错误: %+v", track)
	}

	// 续单：首节点锚定上一末节点 N3，新增 N4 与边 E3，序号自尾段连续递增。
	cont := &rcsv1.RobotOrder{
		RobotOrderKey: "RK-1", UpdateIndex: 1,
		Nodes: []*rcsv1.RouteNode{node("N3"), node("N4")},
		Edges: []*rcsv1.RouteEdge{edge("E3", "N3", "N4")},
	}
	om2, track2, err := buildOrderMessage(cont, track, 2, "2026-12-17T00:00:01.000Z", VersionVDA301)
	if err != nil {
		t.Fatalf("续单应通过: %v", err)
	}
	if om2.Nodes[0].SequenceId != 4 || om2.Nodes[0].Released {
		t.Errorf("续单锚点应为原序号 4 且未释放: %+v", om2.Nodes[0])
	}
	if om2.Edges[0].SequenceId != 5 || !om2.Edges[0].Released {
		t.Errorf("续单新增边序号应为 5 且已释放: %+v", om2.Edges[0])
	}
	if om2.Nodes[1].SequenceId != 6 || !om2.Nodes[1].Released {
		t.Errorf("续单新增节点序号应为 6 且已释放: %+v", om2.Nodes[1])
	}
	if track2.update != 1 || track2.tailSeq != 6 || track2.lastNodeID != "N4" {
		t.Errorf("续单尾段跟踪错误: %+v", track2)
	}

	// 非法订单：无节点、边数不符、跨节点边、重复节点、无前序续单、更新号跳跃、锚点不符。
	bad := []*rcsv1.RobotOrder{
		{RobotOrderKey: "B1"},
		{RobotOrderKey: "B2", Nodes: []*rcsv1.RouteNode{node("N1"), node("N2")}},
		{RobotOrderKey: "B3", Nodes: []*rcsv1.RouteNode{node("N1"), node("N2")},
			Edges: []*rcsv1.RouteEdge{edge("E1", "N1", "N2"), edge("E2", "N2", "N1")}},
		{RobotOrderKey: "B4", Nodes: []*rcsv1.RouteNode{node("N1"), node("N1")},
			Edges: []*rcsv1.RouteEdge{edge("E1", "N1", "N1")}},
		{RobotOrderKey: "B5", Nodes: []*rcsv1.RouteNode{node("N1"), node("N2")},
			Edges: []*rcsv1.RouteEdge{edge("E1", "N1", "N3")}},
		{RobotOrderKey: "RK-1", UpdateIndex: 1,
			Nodes: []*rcsv1.RouteNode{node("N3"), node("N4")},
			Edges: []*rcsv1.RouteEdge{edge("E3", "N3", "N4")}},
		{RobotOrderKey: "RK-1", UpdateIndex: 3,
			Nodes: []*rcsv1.RouteNode{node("N4"), node("N5")},
			Edges: []*rcsv1.RouteEdge{edge("E4", "N4", "N5")}},
		{RobotOrderKey: "RK-1", UpdateIndex: 2,
			Nodes: []*rcsv1.RouteNode{node("N9"), node("N10")},
			Edges: []*rcsv1.RouteEdge{edge("E9", "N9", "N10")}},
	}
	for i, order := range bad {
		if _, _, err := buildOrderMessage(order, track2, 3, "2026-12-17T00:00:02.000Z", VersionVDA301); err == nil {
			t.Errorf("非法订单 %d 应被拒绝: %+v", i, order)
		}
	}
}

// TestNormalizePositionTimeAndOrder 状态归一化：定位有效性、可信时间、活动订单与位姿新鲜度（Q03）。
func TestNormalizePositionTimeAndOrder(t *testing.T) {
	d := testDevice(VersionVDA301)
	d.staleAfter = time.Hour
	falseVal, trueVal := false, true

	// 定位未初始化：坐标不采信，快照无位姿（位置未知）。
	s1 := statePayload("3.0.1", "ORD-1", 0, 1)
	s1.Timestamp = "2026-12-17T10:00:00.000Z"
	s1.AgvPosition = pos{X: 9, Y: 9, MapId: "map-sim", PositionInitialized: &falseVal}
	if !applyState(d, s1, time.Now().Add(-time.Second)) {
		t.Fatalf("状态应接受")
	}
	if snap := buildSnapshot(d); snap.GetPose() != nil {
		t.Errorf("定位未初始化不应输出位姿: %+v", snap.GetPose())
	}

	// 定位有效：采信坐标并记录位姿时间。
	s2 := statePayload("3.0.1", "ORD-1", 0, 2)
	s2.Timestamp = "2026-12-17T10:00:01.000Z"
	s2.AgvPosition = pos{X: 3, Y: 4, Theta: 1, MapId: "map-sim", PositionInitialized: &trueVal}
	if !applyState(d, s2, time.Now().Add(-time.Second)) {
		t.Fatalf("状态应接受")
	}
	if snap := buildSnapshot(d); snap.GetPose() == nil || snap.GetPose().GetXM() != 3 {
		t.Fatalf("定位有效应输出位姿: %+v", snap.GetPose())
	}

	// 仅心跳刷新（无定位）：位姿时间不更新，超过新鲜度阈值后不再输出位姿。
	d.mu.Lock()
	d.staleAfter = 50 * time.Millisecond
	d.poseAt = time.Now().Add(-time.Second) // 模拟数秒前采集的位姿
	d.mu.Unlock()
	heartbeat := statePayload("3.0.1", "ORD-1", 0, 3)
	heartbeat.Timestamp = "2026-12-17T10:00:02.000Z"
	if !applyState(d, heartbeat, time.Now()) {
		t.Fatalf("心跳状态应接受")
	}
	if snap := buildSnapshot(d); snap.GetPose() != nil {
		t.Errorf("心跳刷新不应让旧位姿保持新鲜: %+v", snap.GetPose())
	}

	// 可信时间回退：声明时间早于已接受状态 → 拒绝。
	oldTime := statePayload("3.0.1", "ORD-OLD", 0, 4)
	oldTime.Timestamp = "2026-12-17T09:59:59.000Z"
	if applyState(d, oldTime, time.Now()) {
		t.Errorf("可信时间回退应拒绝")
	}
	// 订单未知：车辆状态声明 orderId 为空 → 清除旧活动订单证据。
	noOrder := statePayload("3.0.1", "", 0, 5)
	noOrder.Timestamp = "2026-12-17T10:00:03.000Z"
	if !applyState(d, noOrder, time.Now()) {
		t.Fatalf("无订单状态应接受")
	}
	snap := buildSnapshot(d)
	if len(snap.GetActiveProtocolCommands()) != 0 {
		t.Errorf("订单为空应清除活动订单: %+v", snap.GetActiveProtocolCommands())
	}
	if st := inferOrderState(d, &rcsv1.ProtocolCommandRef{OrderId: "ORD-1", OrderUpdateId: protoUint32(0)}); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("订单未知应推断 UNKNOWN，got %v", st)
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

// orderTestNodes 构造基础订单节点/边（节点数与边数满足 n / n-1）。
func orderTestNodes(ids ...string) ([]*rcsv1.RouteNode, []*rcsv1.RouteEdge) {
	nodes := make([]*rcsv1.RouteNode, 0, len(ids))
	for _, id := range ids {
		nodes = append(nodes, &rcsv1.RouteNode{NodeId: id,
			Pose: &rcsv1.Pose{MapId: "map-sim", XM: 1, YM: 2}})
	}
	edges := make([]*rcsv1.RouteEdge, 0, len(ids)-1)
	for i := 0; i+1 < len(ids); i++ {
		edges = append(edges, &rcsv1.RouteEdge{
			EdgeId: "E" + ids[i] + ids[i+1], StartNodeId: ids[i], EndNodeId: ids[i+1],
		})
	}
	return nodes, edges
}

// assertRelease 断言节点/边释放位与序号。
func assertRelease(t *testing.T, om *orderMessage, nodeSeq, nodeReleased, edgeSeq, edgeReleased []int) {
	t.Helper()
	for i, want := range nodeSeq {
		if om.Nodes[i].SequenceId != want {
			t.Errorf("节点 %d 序号 %d，期望 %d", i, om.Nodes[i].SequenceId, want)
		}
		if got := boolToInt(om.Nodes[i].Released); got != nodeReleased[i] {
			t.Errorf("节点 %d 释放 %d，期望 %d", i, got, nodeReleased[i])
		}
	}
	for i, want := range edgeSeq {
		if om.Edges[i].SequenceId != want {
			t.Errorf("边 %d 序号 %d，期望 %d", i, om.Edges[i].SequenceId, want)
		}
		if got := boolToInt(om.Edges[i].Released); got != edgeReleased[i] {
			t.Errorf("边 %d 释放 %d，期望 %d", i, got, edgeReleased[i])
		}
	}
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// fakeMessage 是 mqtt.Message 的最小测试替身（只覆盖主题与载荷）。
type fakeMessage struct {
	topic   string
	payload []byte
}

// 编译期确认替身满足 mqtt.Message，保证能直接喂给 handleMessage。
var _ mqtt.Message = fakeMessage{}

func (fakeMessage) Duplicate() bool   { return false }
func (fakeMessage) Qos() byte         { return 1 }
func (fakeMessage) Retained() bool    { return false }
func (m fakeMessage) Topic() string   { return m.topic }
func (fakeMessage) MessageID() uint16 { return 1 }
func (m fakeMessage) Payload() []byte { return m.payload }
func (fakeMessage) Ack()              {}

// profileRoutingService 构造 profile 主题布局的四车型服务：
// 四台车的设备 ID 与 serialNumber 全部不同，复现现场主题与设备身份分离。
func profileRoutingService() *Service {
	return NewService(Config{
		SiteID: "site-a", Namespace: "rcs/sim", StaleAfter: 30, TopicLayout: topicLayoutProfile,
		Vehicles: []VehicleConfig{
			{ID: "EP-1", Protocol: VersionVDAEP200, Model: "XQE201", VehicleType: "XQE201",
				VehicleFamily: "XQE", SerialNumber: "SN-EP-1"},
			{ID: "EP-2", Protocol: VersionVDAEP200, Model: "XQE201", VehicleType: "XQE201",
				VehicleFamily: "XQE", SerialNumber: "SN-EP-2"},
			{ID: "AGV-21", Protocol: VersionVDA210, Model: "sim-agv", SerialNumber: "SN-21"},
			{ID: "AGV-30", Protocol: VersionVDA301, Model: "sim-agv", SerialNumber: "SN-30"},
		},
	}, nil)
}

// stateBytes 序列化状态报文。
func stateBytes(t *testing.T, st *stateMessage) []byte {
	t.Helper()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("状态报文序列化失败: %v", err)
	}
	return raw
}

// TestInboundProfileTopicRouting 覆盖 R01：现场 profile 主题按完整主题索引
// 绑定设备与通道，主题尾段是 state/connection，设备 ID 与序列号均不在尾段。
func TestInboundProfileTopicRouting(t *testing.T) {
	s := profileRoutingService()
	cases := []struct{ topic, deviceID, version string }{
		{"XQE/v2/EP/SN-EP-1/state", "EP-1", VersionVDAEP200},
		{"XQE/v2/EP/SN-EP-2/state", "EP-2", VersionVDAEP200},
		{"uagv/v2/LAB/SN-21/state", "AGV-21", VersionVDA210},
		{"uagv/v3/LAB/SN-30/state", "AGV-30", VersionVDA301},
	}
	for _, c := range cases {
		route, ok := s.inbound[c.topic]
		if !ok || route.deviceID != c.deviceID || route.channel != gateway.ChannelState {
			t.Fatalf("主题 %q 应绑定 %s/state，实际 %+v（存在=%v）", c.topic, c.deviceID, route, ok)
		}
		st := statePayload(c.version, "ORD-"+c.deviceID, 0, 1)
		s.handleMessage(nil, fakeMessage{topic: c.topic, payload: stateBytes(t, st)})
		if d := s.device(c.deviceID); d == nil || d.lastOrderID != "ORD-"+c.deviceID {
			t.Errorf("主题 %q 未更新设备 %s 状态", c.topic, c.deviceID)
		}
	}
	// 连接主题同索引：只推进目标设备的连接代次。
	conn, err := json.Marshal(&connectionMessage{
		HeaderId: 1, Version: VersionVDAEP200, ConnectionState: connOnline,
	})
	if err != nil {
		t.Fatalf("连接报文序列化失败: %v", err)
	}
	s.handleMessage(nil, fakeMessage{topic: "XQE/v2/EP/SN-EP-2/connection", payload: conn})
	if s.device("EP-2").generation != 1 {
		t.Errorf("连接主题应推进 EP-2 代次，实际 %d", s.device("EP-2").generation)
	}
	if s.device("EP-1").generation != 0 {
		t.Errorf("连接主题误推进 EP-1 代次: %d", s.device("EP-1").generation)
	}
}

// TestInboundTopicIdentityAndUnknown 覆盖 R01 负例：未登记主题与跨车错投
// 一律不推进设备状态（不静默当成某台车）。
func TestInboundTopicIdentityAndUnknown(t *testing.T) {
	s := profileRoutingService()
	// 未登记主题（序列号不属于任何配置车辆）：不路由。
	ghost := statePayload(VersionVDAEP200, "ORD-GHOST", 0, 1)
	s.handleMessage(nil, fakeMessage{topic: "XQE/v2/EP/SN-EP-9/state",
		payload: stateBytes(t, ghost)})
	for _, id := range s.DeviceIDs() {
		if s.device(id).lastOrderID != "" {
			t.Errorf("未登记主题推进了设备 %s 状态: %s", id, s.device(id).lastOrderID)
		}
	}
	// 跨车错投：EP-1 主题携带 EP-2 序列号 → 身份核对拒绝。
	wrong := statePayload(VersionVDAEP200, "ORD-WRONG", 0, 1)
	wrong.SerialNumber = "SN-EP-2"
	s.handleMessage(nil, fakeMessage{topic: "XQE/v2/EP/SN-EP-1/state",
		payload: stateBytes(t, wrong)})
	if got := s.device("EP-1").lastOrderID; got != "" {
		t.Errorf("跨车错投推进了 EP-1 状态: %s", got)
	}
	if got := s.device("EP-2").lastOrderID; got != "" {
		t.Errorf("跨车错投推进了 EP-2 状态: %s", got)
	}
	// 身份一致则接受（同一报文的其他字段不受影响）。
	right := statePayload(VersionVDAEP200, "ORD-EP-1", 0, 2)
	right.SerialNumber = "SN-EP-1"
	s.handleMessage(nil, fakeMessage{topic: "XQE/v2/EP/SN-EP-1/state",
		payload: stateBytes(t, right)})
	if got := s.device("EP-1").lastOrderID; got != "ORD-EP-1" {
		t.Errorf("身份一致的状态应接受，实际订单 %q", got)
	}
	// serialNumber/serialNum 冲突：拒绝。
	conflict := statePayload(VersionVDAEP200, "ORD-CONFLICT", 0, 3)
	conflict.SerialNumber, conflict.SerialNum = "SN-EP-1", "SN-EP-2"
	s.handleMessage(nil, fakeMessage{topic: "XQE/v2/EP/SN-EP-1/state",
		payload: stateBytes(t, conflict)})
	if got := s.device("EP-1").lastOrderID; got != "ORD-EP-1" {
		t.Errorf("身份冲突报文不应推进状态，实际 %q", got)
	}
}

// TestInboundSimTopicRouting 回归仿真布局：设备 ID 在主题尾段时仍按索引路由。
func TestInboundSimTopicRouting(t *testing.T) {
	s := NewService(Config{
		SiteID: "site-a", Namespace: "rcs/sim", StaleAfter: 30,
		Vehicles: []VehicleConfig{
			{ID: "AGV-21", Protocol: VersionVDA210, Model: "sim-agv"},
			{ID: "AGV-30", Protocol: VersionVDA301, Model: "sim-agv"},
			{ID: "EP-1", Protocol: VersionVDAEP200, Model: "XQE201",
				VehicleType: "XQE201", VehicleFamily: "XQE", SerialNumber: "SN-EP-1"},
		},
	}, nil)
	cases := []struct{ topic, deviceID, version string }{
		{"rcs/sim/state/AGV-21", "AGV-21", VersionVDA210},
		{"rcs/sim/v3/state/AGV-30", "AGV-30", VersionVDA301},
		{"rcs/sim/state/SN-EP-1", "EP-1", VersionVDAEP200}, // EP 仿真主题序列号在尾段
	}
	for _, c := range cases {
		st := statePayload(c.version, "ORD-"+c.deviceID, 0, 1)
		s.handleMessage(nil, fakeMessage{topic: c.topic, payload: stateBytes(t, st)})
		if got := s.device(c.deviceID).lastOrderID; got != "ORD-"+c.deviceID {
			t.Errorf("仿真主题 %q 未路由到 %s，实际订单 %q", c.topic, c.deviceID, got)
		}
	}
}

// TestInboundTopicConflictFailClosed 主题冲突（两车渲染同一主题）时不路由，
// 避免把报文错记到任一台车。
func TestInboundTopicConflictFailClosed(t *testing.T) {
	s := NewService(Config{
		SiteID: "site-a", Namespace: "rcs/sim", StaleAfter: 30, TopicLayout: topicLayoutProfile,
		Vehicles: []VehicleConfig{
			{ID: "EP-1", Protocol: VersionVDAEP200, Model: "XQE201", VehicleType: "XQE201",
				VehicleFamily: "XQE", SerialNumber: "SN-DUP"},
			{ID: "EP-2", Protocol: VersionVDAEP200, Model: "XQE201", VehicleType: "XQE201",
				VehicleFamily: "XQE", SerialNumber: "SN-DUP"},
		},
	}, nil)
	topic := "XQE/v2/EP/SN-DUP/state"
	if _, ok := s.inbound[topic]; ok {
		t.Fatalf("冲突主题不应进入索引: %q", topic)
	}
	st := statePayload(VersionVDAEP200, "ORD-DUP", 0, 1)
	s.handleMessage(nil, fakeMessage{topic: topic, payload: stateBytes(t, st)})
	for _, id := range s.DeviceIDs() {
		if s.device(id).lastOrderID != "" {
			t.Errorf("冲突主题推进了设备 %s 状态", id)
		}
	}
}

// TestBuildOrderReleaseBoundary 冻结边界矩阵（R2/N4）：基础单与续单的
// {start-1,start,start+1,start+2,max,max+2}、奇数拒绝、越界拒绝与锚点不释放。
func TestBuildOrderReleaseBoundary(t *testing.T) {
	nodes, edges := orderTestNodes("A", "B", "C")
	base := func(r uint32) *rcsv1.RobotOrder {
		return &rcsv1.RobotOrder{
			RobotOrderKey: "RK", UpdateIndex: 0, Nodes: nodes, Edges: edges,
			StartSequence: protoUint32(0), ReleasedThroughSequence: protoUint32(r),
		}
	}
	// 基础单 start=0，max=4：R=0 仅 nodes[0]；R=2 释放节点 0..1 与边 0；
	// R=4 全部释放；R=1（边序号）、R=6（超上界）拒绝。
	om, _, err := buildOrderMessage(base(0), orderTrack{}, 1, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("R=start 基础单应通过: %v", err)
	}
	assertRelease(t, om, []int{0, 2, 4}, []int{1, 0, 0}, []int{1, 3}, []int{0, 0})
	om, _, err = buildOrderMessage(base(2), orderTrack{}, 1, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("R=start+2 基础单应通过: %v", err)
	}
	assertRelease(t, om, []int{0, 2, 4}, []int{1, 1, 0}, []int{1, 3}, []int{1, 0})
	om, _, err = buildOrderMessage(base(4), orderTrack{}, 1, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("R=max 基础单应通过: %v", err)
	}
	assertRelease(t, om, []int{0, 2, 4}, []int{1, 1, 1}, []int{1, 3}, []int{1, 1})
	for _, r := range []uint32{1, 6} {
		if _, _, err := buildOrderMessage(base(r), orderTrack{}, 1, "t", VersionVDA301); err == nil {
			t.Errorf("基础单 R=%d 应拒绝", r)
		}
	}

	// 续单 start=4（上一单尾序号），max=8，锚点恒不释放。
	contNodes, contEdges := orderTestNodes("A", "B", "C")
	prev := orderTrack{has: true, orderID: "RK", update: 0, tailSeq: 4, lastNodeID: "A"}
	cont := func(r uint32) *rcsv1.RobotOrder {
		return &rcsv1.RobotOrder{
			RobotOrderKey: "RK", UpdateIndex: 1, Nodes: contNodes, Edges: contEdges,
			StartSequence: protoUint32(4), ReleasedThroughSequence: protoUint32(r),
		}
	}
	om, _, err = buildOrderMessage(cont(4), prev, 2, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("续单 R=start 应通过: %v", err)
	}
	assertRelease(t, om, []int{4, 6, 8}, []int{0, 0, 0}, []int{5, 7}, []int{0, 0})
	om, _, err = buildOrderMessage(cont(6), prev, 2, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("续单 R=start+2 应通过: %v", err)
	}
	assertRelease(t, om, []int{4, 6, 8}, []int{0, 1, 0}, []int{5, 7}, []int{1, 0})
	om, _, err = buildOrderMessage(cont(8), prev, 2, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("续单 R=max 应通过: %v", err)
	}
	assertRelease(t, om, []int{4, 6, 8}, []int{0, 1, 1}, []int{5, 7}, []int{1, 1})
	for _, r := range []uint32{2, 3, 5, 10} { // start-2/start-1 低于起点、奇数、超上界
		if _, _, err := buildOrderMessage(cont(r), prev, 2, "t", VersionVDA301); err == nil {
			t.Errorf("续单 R=%d 应拒绝", r)
		}
	}

	// 设置 R 未设置 start：拒绝 RELEASE_BOUNDARY_REQUIRES_START（不得回退旧推导）。
	missingStart := cont(6)
	missingStart.StartSequence = nil
	if _, _, err := buildOrderMessage(missingStart, prev, 2, "t", VersionVDA301); err == nil ||
		!strings.Contains(err.Error(), "RELEASE_BOUNDARY_REQUIRES_START") {
		t.Errorf("设 R 未设 start 应返回 RELEASE_BOUNDARY_REQUIRES_START，got %v", err)
	}

	// n=2 退化用例（N4）：max=start+2，R=max 全部释放。
	n2Nodes, n2Edges := orderTestNodes("A", "B")
	n2 := &rcsv1.RobotOrder{RobotOrderKey: "RK2", Nodes: n2Nodes, Edges: n2Edges,
		StartSequence: protoUint32(0), ReleasedThroughSequence: protoUint32(2)}
	om, _, err = buildOrderMessage(n2, orderTrack{}, 3, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("n=2 R=max 应通过: %v", err)
	}
	assertRelease(t, om, []int{0, 2}, []int{1, 1}, []int{1}, []int{1})
}

// TestBuildOrderActions 点边动作编码：actionId 必填且全单唯一，参数保持 JSON 类型。
func TestBuildOrderActions(t *testing.T) {
	nodes, edges := orderTestNodes("A", "B")
	params, _ := structpb.NewStruct(map[string]any{"container": "C1"})
	nodes[0].Actions = []*rcsv1.DeviceAction{{
		ActionId: "ACT-1", ActionType: "pick", Parameters: params,
		BlockingType: rcsv1.DeviceAction_BLOCKING_TYPE_SOFT,
	}}
	edges[0].Actions = []*rcsv1.DeviceAction{{ActionId: "ACT-2", ActionType: "lift"}}
	order := &rcsv1.RobotOrder{RobotOrderKey: "RK", Nodes: nodes, Edges: edges,
		StartSequence: protoUint32(0), ReleasedThroughSequence: protoUint32(2)}
	om, _, err := buildOrderMessage(order, orderTrack{}, 1, "t", VersionVDA301)
	if err != nil {
		t.Fatalf("点边动作订单应通过: %v", err)
	}
	if len(om.Nodes[0].Actions) != 1 || om.Nodes[0].Actions[0].ActionId != "ACT-1" ||
		om.Nodes[0].Actions[0].BlockingType != "SOFT" ||
		om.Nodes[0].Actions[0].ActionParameters["container"] != "C1" {
		t.Errorf("节点动作编码错误: %+v", om.Nodes[0].Actions)
	}
	if len(om.Edges[0].Actions) != 1 || om.Edges[0].Actions[0].ActionId != "ACT-2" {
		t.Errorf("边动作编码错误: %+v", om.Edges[0].Actions)
	}

	// 缺失 actionId 与全单重复 actionId 均拒绝（fail-closed，禁止丢动作）。
	nodes[1].Actions = []*rcsv1.DeviceAction{{ActionType: "drop"}}
	if _, _, err := buildOrderMessage(order, orderTrack{}, 2, "t", VersionVDA301); err == nil {
		t.Errorf("缺失 actionId 应拒绝")
	}
	nodes[1].Actions = []*rcsv1.DeviceAction{{ActionId: "ACT-1", ActionType: "drop"}}
	if _, _, err := buildOrderMessage(order, orderTrack{}, 3, "t", VersionVDA301); err == nil {
		t.Errorf("重复 actionId 应拒绝")
	}
}

// TestOrderTrackTakeover 续单三值核对与核心值接管（R1/M5）：
// 本地无状态时采用 lastConfirmedSequence，不一致返回 SEQUENCE_STATE_CONFLICT。
func TestOrderTrackTakeover(t *testing.T) {
	cfg := Config{SiteID: "site-a", Vehicles: []VehicleConfig{
		{ID: "AGV-1", Protocol: VersionVDA210, SupportsTypedOrder: true},
	}}
	s := NewService(cfg, nil)
	d := s.device("AGV-1")
	nodes, edges := orderTestNodes("A", "B")
	cont := &rcsv1.RobotOrder{RobotOrderKey: "RK", UpdateIndex: 1, Nodes: nodes, Edges: edges,
		StartSequence: protoUint32(4)}

	// 本地无状态（重启/换实例）：采用核心已确认尾序号。
	prev, err := s.orderTrackForPublish(d, cont, protoUint32(4))
	if err != nil {
		t.Fatalf("本地无状态应按核心值接管: %v", err)
	}
	if !prev.has || prev.tailSeq != 4 || prev.update != 0 || prev.lastNodeID != "A" {
		t.Errorf("接管跟踪错误: %+v", prev)
	}
	// 订单 start 与核心值不一致：拒绝。
	if _, err := s.orderTrackForPublish(d, cont, protoUint32(6)); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "SEQUENCE_STATE_CONFLICT") {
		t.Errorf("start 与核心值不一致应 SEQUENCE_STATE_CONFLICT，got %v", err)
	}
	// 本地与核心不一致：拒绝。
	d.sentOrder = orderTrack{has: true, orderID: "RK", update: 0, tailSeq: 6, lastNodeID: "A"}
	if _, err := s.orderTrackForPublish(d, cont, protoUint32(4)); err == nil ||
		!strings.Contains(err.Error(), "SEQUENCE_STATE_CONFLICT") {
		t.Errorf("本地与核心不一致应拒绝，got %v", err)
	}
	// 核心已确认但订单未声明 startSequence：拒绝（不得回退旧推导）。
	d.sentOrder = orderTrack{}
	noStart := &rcsv1.RobotOrder{RobotOrderKey: "RK", UpdateIndex: 1, Nodes: nodes, Edges: edges}
	if _, err := s.orderTrackForPublish(d, noStart, protoUint32(4)); err == nil {
		t.Errorf("核心已确认但未设 start 应拒绝")
	}
	// 基础单 startSequence 非 0：拒绝。
	base := &rcsv1.RobotOrder{RobotOrderKey: "RK", UpdateIndex: 0, Nodes: nodes, Edges: edges,
		StartSequence: protoUint32(2)}
	if _, err := s.orderTrackForPublish(d, base, nil); err == nil {
		t.Errorf("基础单 startSequence 非 0 应拒绝")
	}
}

// TestSendCommandFailsClosedWithoutPermit 未配置核心许可客户端时拒绝发布（R15）。
func TestSendCommandFailsClosedWithoutPermit(t *testing.T) {
	cfg := Config{SiteID: "site-a", Namespace: "ns", Vehicles: []VehicleConfig{
		{ID: "AGV-1", Protocol: VersionVDA210, SupportsTypedOrder: true},
	}}
	s := NewService(cfg, nil)
	nodes, edges := orderTestNodes("A", "B")
	rep, err := s.SendCommand(context.Background(), &rcsv1.SendCommandRequest{
		Context:   &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"},
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1"},
		CommandId: "CMD-1",
		Payload: &rcsv1.SendCommandRequest_RobotOrder{
			RobotOrder: &rcsv1.RobotOrder{RobotOrderKey: "RK", Nodes: nodes, Edges: edges},
		},
	})
	if err != nil {
		t.Fatalf("未配置许可客户端应返回拒绝回复: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND ||
		rep.GetReason().GetCode() != "CORE_UNREACHABLE" {
		t.Errorf("未配置许可客户端应 fail-closed: %+v", rep)
	}
}

// TestOrderHasTypedFields 类型化字段识别（能力位 false 时整体拒绝的依据）。
func TestOrderHasTypedFields(t *testing.T) {
	nodes, edges := orderTestNodes("A", "B")
	if orderHasTypedFields(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}) {
		t.Errorf("基础订单不应判定为类型化")
	}
	nodes[0].Actions = []*rcsv1.DeviceAction{{ActionId: "A1", ActionType: "pick"}}
	if !orderHasTypedFields(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}) {
		t.Errorf("含点动作应判定为类型化")
	}
	nodes[0].Actions = nil
	edges[0].Actions = []*rcsv1.DeviceAction{{ActionId: "A2", ActionType: "lift"}}
	if !orderHasTypedFields(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}) {
		t.Errorf("含边动作应判定为类型化")
	}
	if !orderHasTypedFields(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges,
		ReleasedThroughSequence: protoUint32(0)}) {
		t.Errorf("含释放边界应判定为类型化")
	}
}

// fakePublishToken 是 mqtt.Token 的同步成功替身（发布在测试内即时完成）。
type fakePublishToken struct{}

func (fakePublishToken) Wait() bool                     { return true }
func (fakePublishToken) WaitTimeout(time.Duration) bool { return true }
func (fakePublishToken) Error() error                   { return nil }
func (fakePublishToken) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// fakeMQTTClient 是 mqtt.Client 的零外发替身：只统计 Publish 次数，
// 用于断言拒绝前置路径上没有任何出站报文（SendCommand 外发为 0）。
type fakeMQTTClient struct {
	mu        sync.Mutex
	published int
}

func (f *fakeMQTTClient) IsConnected() bool      { return true }
func (f *fakeMQTTClient) IsConnectionOpen() bool { return true }
func (f *fakeMQTTClient) Connect() mqtt.Token    { return fakePublishToken{} }
func (f *fakeMQTTClient) Disconnect(uint)        {}
func (f *fakeMQTTClient) Publish(string, byte, bool, interface{}) mqtt.Token {
	f.mu.Lock()
	f.published++
	f.mu.Unlock()
	return fakePublishToken{}
}
func (f *fakeMQTTClient) Subscribe(string, byte, mqtt.MessageHandler) mqtt.Token {
	return fakePublishToken{}
}
func (f *fakeMQTTClient) SubscribeMultiple(map[string]byte, mqtt.MessageHandler) mqtt.Token {
	return fakePublishToken{}
}
func (f *fakeMQTTClient) Unsubscribe(...string) mqtt.Token        { return fakePublishToken{} }
func (f *fakeMQTTClient) AddRoute(string, mqtt.MessageHandler)    {}
func (f *fakeMQTTClient) DeleteRoute(string)                      {}
func (f *fakeMQTTClient) OptionsReader() mqtt.ClientOptionsReader { return mqtt.ClientOptionsReader{} }

// count 返回已发生的 Publish 次数。
func (f *fakeMQTTClient) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.published
}

// fakePermitClient 是核心发令许可的最小成功替身（默认无限期有效）。
type fakePermitClient struct{}

func (fakePermitClient) CheckCommandPermit(_ context.Context, _ *rcsv1.CheckCommandPermitRequest,
	_ ...grpc.CallOption) (*rcsv1.CheckCommandPermitReply, error) {
	// 许可必须携带有效期（核心在登记发送尝试时写 expires_at）；缺窗口按 fail-closed 拒绝，
	// 本桩用于验证后续门禁，因此给出有效窗口。
	return &rcsv1.CheckCommandPermitReply{
		PermittedUntil: timestamppb.New(time.Now().Add(time.Minute)),
	}, nil
}

// TestOrderContractEmptySegmentsRejectedInObserve 负例（R02-S4）：空授权段属安全前置，
// observe 模式同样不得外发——拒绝回复、零 MQTT 发布，并按 rejected（而非 would_reject）
// 记入契约台账。
func TestOrderContractEmptySegmentsRejectedInObserve(t *testing.T) {
	cfg := Config{
		SiteID: "site-a", Namespace: "ns", OrderContractMode: OrderContractObserve,
		Vehicles: []VehicleConfig{
			{ID: "AGV-1", Protocol: VersionVDA210, SupportsTypedOrder: true},
		},
	}
	client := &fakeMQTTClient{}
	s := NewServiceWithPermit(cfg, nil, fakePermitClient{})
	s.client = client
	nodes, edges := orderTestNodes("A", "B")
	rep, err := s.SendCommand(context.Background(), &rcsv1.SendCommandRequest{
		Context:   &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"},
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1"},
		CommandId: "CMD-EMPTY-SEG",
		Payload: &rcsv1.SendCommandRequest_RobotOrder{
			RobotOrder: &rcsv1.RobotOrder{
				RobotOrderKey: "RK-EMPTY", Nodes: nodes, Edges: edges,
				StartSequence:           protoUint32(0),
				TargetPose:              &rcsv1.Pose{MapId: "map-sim", FrameId: "B", XM: 1, YM: 2},
				ReleasedThroughSequence: protoUint32(2),
			},
		},
	})
	if err != nil {
		t.Fatalf("空授权段应返回拒绝回复而非错误: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND ||
		rep.GetReason().GetCode() != "ORDER_CONTRACT_VIOLATION" {
		t.Fatalf("observe 模式空授权段必须拒绝外发: %+v", rep)
	}
	if !strings.Contains(rep.GetReason().GetMessage(), "AUTHORIZED_SEGMENTS_MISSING") {
		t.Errorf("拒绝原因应含 AUTHORIZED_SEGMENTS_MISSING: %q", rep.GetReason().GetMessage())
	}
	if got := client.count(); got != 0 {
		t.Errorf("空授权段订单不得外发，实际发布 %d 条", got)
	}
	// 台账记为 rejected：安全前置不是兼容性收紧，不得记 would_reject。
	d := s.device("AGV-1")
	d.mu.Lock()
	notes := append([]*rcsv1.Issue(nil), d.contractNotes...)
	d.mu.Unlock()
	rejected := false
	for _, note := range notes {
		if note.GetCode() == "ORDER_CONTRACT_REJECTED" && note.GetSubject() == "CMD-EMPTY-SEG" {
			rejected = true
		}
		if note.GetCode() == "ORDER_CONTRACT_WOULD_REJECT" {
			t.Errorf("空授权段不应只记 would_reject: %+v", note)
		}
	}
	if !rejected {
		t.Errorf("空授权段应记 ORDER_CONTRACT_REJECTED 台账: %+v", notes)
	}
}
