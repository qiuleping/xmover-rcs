package gateway

// D11-2 订单编译测试：base/horizon、首单更新号、续段拼接与锚点保护、
// 未释放尾段裁剪、取消 STOP_AT_NEXT_NODE 与 3.0.1 边编码差异。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func compileDevice(t *testing.T, vehicleTypeID, profileID, serial string) *Compiler {
	t.Helper()
	c, err := NewCompiler(epDevice(t, vehicleTypeID, profileID, serial))
	if err != nil {
		t.Fatalf("构造编译器失败: %v", err)
	}
	c.SetClock(func() time.Time {
		return time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	})
	return c
}

func intPtr(v int) *int { return &v }

func intPtrZero() *int { return intPtr(0) }

func pickAction() Action {
	return Action{
		ActionID: "XQE-PICK-1", ActionType: "pick", BlockingType: "HARD",
		Parameters: []Parameter{
			{Key: "station", Value: map[string]any{"serialNumber": "LAB-STATION-1", "type": "RACK"}},
			{Key: "container", Value: map[string]any{"typeId": "LAB-PALLET", "weight": 100}},
		},
	}
}

func routeNode(id string, x float64, actions ...Action) OrderNode {
	return OrderNode{NodeID: id, Released: true, X: x, MapID: "LAB-F1", Actions: actions}
}

func routeEdge(id, from, to string) OrderEdge {
	speed := 0.25
	return OrderEdge{EdgeID: id, Released: true, StartNodeID: from, EndNodeID: to, MaxSpeed: &speed}
}

func TestCompileBaseOrder(t *testing.T) {
	c := compileDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	in := OrderInput{
		OrderID: "XQE201-ORDER-1", OrderUpdateID: 1,
		TaskID: "XQE201-TASK-1", TaskNodeID: "102", OrderType: "PICK", RobotTypeID: "XQE201",
		StartSequence: intPtrZero(), ReleasedThroughSequence: intPtr(2),
		Nodes: []OrderNode{routeNode("101", 0), routeNode("102", 2, pickAction())},
		Edges: []OrderEdge{routeEdge("10102", "101", "102")},
	}
	compiled, err := c.CompileOrder(in, nil)
	if err != nil {
		t.Fatalf("首单编译失败: %v", err)
	}
	if compiled.Topic != "XQE/v2/EP/LAB-XQE201-01/order" {
		t.Errorf("订单主题错误: %s", compiled.Topic)
	}
	if compiled.Message.Version != "2.0.0" || compiled.Message.MsgType != "order" {
		t.Errorf("EP 报文头错误: %+v", compiled.Message)
	}
	if compiled.Message.SerialNumber != "LAB-XQE201-01" {
		t.Errorf("出站身份字段错误: %+v", compiled.Message)
	}
	if len(compiled.Message.Nodes) != 2 || len(compiled.Message.Edges) != 1 {
		t.Fatalf("节点/边数量错误")
	}
	if compiled.Message.Nodes[0].SequenceID != 0 || compiled.Message.Nodes[1].SequenceID != 2 {
		t.Errorf("节点序号错误: %+v", compiled.Message.Nodes)
	}
	if compiled.Message.Edges[0].SequenceID != 1 ||
		compiled.Message.Edges[0].StartNodeID != "101" ||
		compiled.Message.Edges[0].EndNodeID != "102" {
		t.Errorf("边编码错误: %+v", compiled.Message.Edges[0])
	}
	if compiled.Message.Endnode == nil || compiled.Message.Endnode.NodeID != "102" {
		t.Fatalf("EP 目的地扩展缺失: %+v", compiled.Message.Endnode)
	}
	if compiled.PhysicalActionCount() != 1 {
		t.Errorf("节点与目的地重复引用同一 actionId 只应算一次物理执行，got %d",
			compiled.PhysicalActionCount())
	}
	if compiled.TailSequence != 2 || compiled.TailNodeID != "102" || !compiled.TailReleased {
		t.Errorf("尾段跟踪错误: %+v", compiled)
	}
	if compiled.ReleasedThroughSequence != 2 {
		t.Errorf("释放边界错误: %d", compiled.ReleasedThroughSequence)
	}

	// 参数必须是数组且对象值保持 JSON 类型，不允许二次字符串化。
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(compiled.Payload, &obj); err != nil {
		t.Fatalf("载荷不是合法 JSON: %v", err)
	}
	if _, ok := obj["endnode"]; !ok {
		t.Errorf("载荷缺少 endnode 键")
	}
	if !strings.Contains(string(compiled.Payload), `"actionParameters":[{"key":"station","value":{"serialNumber":"LAB-STATION-1"`) {
		t.Errorf("actionParameters 应按数组编码且保留对象值: %s", compiled.Payload)
	}

	// 首单更新号规则：EP 样本为 1，0 拒绝。
	bad := in
	bad.OrderUpdateID = 0
	if _, err := c.CompileOrder(bad, nil); err == nil {
		t.Errorf("首单 orderUpdateId=0 应按配置拒绝")
	}
}

func TestCompileHorizonTrim(t *testing.T) {
	c := compileDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	in := OrderInput{
		OrderID: "TRIM-1", OrderUpdateID: 1,
		StartSequence: intPtrZero(), ReleasedThroughSequence: intPtr(2),
		Nodes: []OrderNode{routeNode("A", 0), routeNode("B", 2), routeNode("C", 4)},
		Edges: []OrderEdge{routeEdge("AB", "A", "B"), routeEdge("BC", "B", "C")},
	}
	compiled, err := c.CompileOrder(in, nil)
	if err != nil {
		t.Fatalf("编译失败: %v", err)
	}
	if len(compiled.Message.Nodes) != 2 || len(compiled.Message.Edges) != 1 {
		t.Fatalf("未释放尾段应裁剪，实际节点/边 %d/%d",
			len(compiled.Message.Nodes), len(compiled.Message.Edges))
	}
	if len(compiled.TrimmedNodeIDs) != 1 || compiled.TrimmedNodeIDs[0] != "C" {
		t.Errorf("裁剪节点记录错误: %+v", compiled.TrimmedNodeIDs)
	}
	if len(compiled.TrimmedEdgeIDs) != 1 || compiled.TrimmedEdgeIDs[0] != "BC" {
		t.Errorf("裁剪边记录错误: %+v", compiled.TrimmedEdgeIDs)
	}
	// 边界落在边序号、越界、缺 startSequence 均拒绝。
	for _, bad := range []OrderInput{
		{OrderID: "BAD-1", OrderUpdateID: 1, StartSequence: intPtrZero(), ReleasedThroughSequence: intPtr(1),
			Nodes: in.Nodes, Edges: in.Edges},
		{OrderID: "BAD-2", OrderUpdateID: 1, StartSequence: intPtrZero(), ReleasedThroughSequence: intPtr(9),
			Nodes: in.Nodes, Edges: in.Edges},
		{OrderID: "BAD-3", OrderUpdateID: 1, ReleasedThroughSequence: intPtr(2),
			Nodes: in.Nodes, Edges: in.Edges},
	} {
		if _, err := c.CompileOrder(bad, nil); err == nil {
			t.Errorf("非法释放边界应拒绝: %+v", bad)
		}
	}
}

func TestCompileContinuation(t *testing.T) {
	c := compileDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	base := OrderInput{
		OrderID: "CONT-1", OrderUpdateID: 1,
		StartSequence: intPtrZero(), ReleasedThroughSequence: intPtr(2),
		Nodes: []OrderNode{routeNode("A", 0), routeNode("B", 2), routeNode("C", 4)},
		Edges: []OrderEdge{routeEdge("AB", "A", "B"), routeEdge("BC", "B", "C")},
	}
	first, err := c.CompileOrder(base, nil)
	if err != nil {
		t.Fatalf("基础订单编译失败: %v", err)
	}
	update := OrderInput{
		OrderID: "CONT-1", OrderUpdateID: 2,
		ReleasedThroughSequence: intPtr(4),
		Nodes:                   []OrderNode{routeNode("B", 2), routeNode("C", 4)},
		Edges:                   []OrderEdge{routeEdge("BC", "B", "C")},
	}
	second, err := c.CompileOrder(update, first)
	if err != nil {
		t.Fatalf("续段编译失败: %v", err)
	}
	if second.Message.Nodes[0].NodeID != "B" || second.Message.Nodes[0].SequenceID != 2 ||
		second.Message.Nodes[0].Released {
		t.Errorf("续段锚点错误（锚点不得重新释放）: %+v", second.Message.Nodes[0])
	}
	if second.Message.Nodes[1].NodeID != "C" || second.Message.Nodes[1].SequenceID != 4 ||
		!second.Message.Nodes[1].Released {
		t.Errorf("续段新增节点错误: %+v", second.Message.Nodes[1])
	}
	if second.Message.Edges[0].SequenceID != 3 || !second.Message.Edges[0].Released {
		t.Errorf("续段边错误: %+v", second.Message.Edges[0])
	}
	if second.TailSequence != 4 || second.TailNodeID != "C" {
		t.Errorf("续段尾段错误: %+v", second)
	}

	// 错误 orderId、跳号、锚点不符、锚点动作篡改均拒绝。
	badOrder := update
	badOrder.OrderID = "CONT-2"
	if _, err := c.CompileOrder(badOrder, first); err == nil {
		t.Errorf("续段 orderId 变化应拒绝")
	}
	badUpdate := update
	badUpdate.OrderUpdateID = 3
	if _, err := c.CompileOrder(badUpdate, first); err == nil {
		t.Errorf("续段更新号跳跃应拒绝")
	}
	badAnchor := update
	badAnchor.Nodes = []OrderNode{routeNode("A", 0), routeNode("C", 4)}
	if _, err := c.CompileOrder(badAnchor, first); err == nil {
		t.Errorf("续段锚点不符应拒绝")
	}
	tampered := update
	tampered.Nodes = []OrderNode{routeNode("B", 2, pickAction()), routeNode("C", 4)}
	if _, err := c.CompileOrder(tampered, first); err == nil {
		t.Errorf("续段锚点动作篡改应拒绝")
	}
	badStart := update
	badStart.StartSequence = intPtr(0)
	if _, err := c.CompileOrder(badStart, first); err == nil {
		t.Errorf("续段 startSequence 与尾序号不一致应拒绝")
	}
}

func TestCompileCancel(t *testing.T) {
	c := compileDevice(t, "XNA151-16", profileEP, "LAB-XNA151-01")
	msg, payload, topic, err := c.CompileCancel("XNA-CANCEL-1", "XNA151-ORDER-1", "")
	if err != nil {
		t.Fatalf("取消编译失败: %v", err)
	}
	if topic != "XNA/v2/EP/LAB-XNA151-01/instantAction" {
		t.Errorf("取消主题应为单数 instantAction: %s", topic)
	}
	if len(msg.Actions) != 1 || msg.Actions[0].ActionType != actionCancelOrder {
		t.Fatalf("取消动作错误: %+v", msg.Actions)
	}
	if msg.Actions[0].BlockingType != "HARD" {
		t.Errorf("取消 blockingType 应为 HARD: %+v", msg.Actions[0])
	}
	var probe struct {
		Actions []struct {
			ActionParameters []struct {
				Key   string `json:"key"`
				Value any    `json:"value"`
			} `json:"actionParameters"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		t.Fatalf("取消载荷非法: %v", err)
	}
	params := probe.Actions[0].ActionParameters
	if len(params) != 1 || params[0].Key != "cancelMode" || params[0].Value != cancelModeStopAtNextNode {
		t.Errorf("cancelMode 参数错误: %+v", params)
	}
	if _, _, _, err := c.CompileCancel("X", "", "IMMEDIATE"); err == nil {
		t.Errorf("未签收取消模式应拒绝")
	}
	// 车型未登记取消能力。
	xqe := compileDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	if _, _, _, err := xqe.CompileCancel("X", "", ""); err == nil {
		t.Errorf("XQE201 未登记取消能力，应拒绝")
	}
}

func TestCompileStandardV301Edges(t *testing.T) {
	v := standardVehicle("LAB-VDA301", WireVDA301)
	d := testDevice(t, "LAB", "AGV-301", "LAB-VDA301", "LAB", "LAB", mustProtocol(t, profileVDA301), v)
	c, err := NewCompiler(d)
	if err != nil {
		t.Fatalf("构造编译器失败: %v", err)
	}
	in := OrderInput{
		OrderID: "LAB-301-O1", OrderUpdateID: 0,
		StartSequence: intPtrZero(), ReleasedThroughSequence: intPtr(2),
		Nodes: []OrderNode{routeNode("A", 0), routeNode("B", 2)},
		Edges: []OrderEdge{routeEdge("AB", "A", "B")},
	}
	compiled, err := c.CompileOrder(in, nil)
	if err != nil {
		t.Fatalf("3.0.1 订单编译失败: %v", err)
	}
	if compiled.Message.Edges[0].StartNodeID != "" || compiled.Message.Edges[0].EndNodeID != "" {
		t.Errorf("3.0.1 边不得携带端点: %+v", compiled.Message.Edges[0])
	}
	if strings.Contains(string(compiled.Payload), "startNodeId") {
		t.Errorf("3.0.1 载荷不应出现 startNodeId: %s", compiled.Payload)
	}
	if compiled.Message.Endnode != nil {
		t.Errorf("标准版本不应发送 endnode 扩展")
	}
}
