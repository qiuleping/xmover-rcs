package gateway

// 入站报文解码与固定夹具校验（D11-1/D11-2）：
//   - 订单按线版本解码，校验序号、释放边界与边关联；
//   - 即时动作校验单数/复数主题之外的根 actions 形状与 blockingType；
//   - actionParameters 必须是 [{key,value}] 数组且禁止二次字符串化（VG-12）；
//   - 续段关系按 VG-07/VG-08 夹具校验：锚点、原序号与连续序号。

import (
	"encoding/json"
	"fmt"
)

// DecodedNode 是解码后的订单节点。
type DecodedNode struct {
	NodeID     string
	SequenceID int
	Released   bool
	Position   WirePosition
	Actions    []Action
}

// DecodedEdge 是解码后的订单边。
type DecodedEdge struct {
	EdgeID      string
	SequenceID  int
	Released    bool
	StartNodeID string
	EndNodeID   string
	MaxSpeed    *float64
	Actions     []Action
}

// DecodedOrder 是解码后的订单。
type DecodedOrder struct {
	HeaderID      int
	Timestamp     string
	Version       string
	Manufacturer  string
	SerialNumber  string
	SerialNum     string
	OrderID       string
	OrderUpdateID int
	MsgType       string
	OrderType     string
	TaskID        string
	TaskNodeID    string
	RobotTypeID   string
	EndnodeKey    string
	Nodes         []DecodedNode
	Edges         []DecodedEdge
	Endnode       *DecodedNode
}

// DecodedInstantActions 是解码后的即时动作报文。
type DecodedInstantActions struct {
	HeaderID     int
	Timestamp    string
	Version      string
	Manufacturer string
	SerialNumber string
	SerialNum    string
	Actions      []Action
}

type rawAction struct {
	ActionType       string          `json:"actionType"`
	ActionID         string          `json:"actionId"`
	BlockingType     string          `json:"blockingType"`
	ActionParameters json.RawMessage `json:"actionParameters"`
}

type rawNode struct {
	NodeID       string       `json:"nodeId"`
	SequenceID   int          `json:"sequenceId"`
	Released     bool         `json:"released"`
	NodePosition WirePosition `json:"nodePosition"`
	Actions      []rawAction  `json:"actions"`
}

type rawEdge struct {
	EdgeID      string      `json:"edgeId"`
	SequenceID  int         `json:"sequenceId"`
	Released    bool        `json:"released"`
	StartNodeID string      `json:"startNodeId"`
	EndNodeID   string      `json:"endNodeId"`
	MaxSpeed    *float64    `json:"maxSpeed"`
	Actions     []rawAction `json:"actions"`
}

type rawOrder struct {
	HeaderID      int             `json:"headerId"`
	Timestamp     string          `json:"timestamp"`
	Version       string          `json:"version"`
	Manufacturer  string          `json:"manufacturer"`
	SerialNumber  string          `json:"serialNumber"`
	SerialNum     string          `json:"serialNum"`
	OrderID       string          `json:"orderId"`
	OrderUpdateID int             `json:"orderUpdateId"`
	MsgType       string          `json:"msgType"`
	OrderType     string          `json:"orderType"`
	TaskID        string          `json:"taskId"`
	TaskNodeID    string          `json:"taskNodeId"`
	RobotTypeID   string          `json:"robotTypeId"`
	Nodes         []rawNode       `json:"nodes"`
	Edges         []rawEdge       `json:"edges"`
	Endnode       json.RawMessage `json:"endnode"`
	EndNode       json.RawMessage `json:"endNode"`
}

type rawInstantActions struct {
	HeaderID     int         `json:"headerId"`
	Timestamp    string      `json:"timestamp"`
	Version      string      `json:"version"`
	Manufacturer string      `json:"manufacturer"`
	SerialNumber string      `json:"serialNumber"`
	SerialNum    string      `json:"serialNum"`
	Actions      []rawAction `json:"actions"`
}

// DecodeOrder 解码订单并按线版本校验结构。未知版本、空订单、序号不连续、
// 边关联错误、释放顺序回退和参数类型错误均拒绝。
func DecodeOrder(payload []byte, profile *ProtocolProfile) (*DecodedOrder, error) {
	if profile == nil {
		return nil, fmt.Errorf("协议配置为空")
	}
	var raw rawOrder
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("订单解析失败: %w", err)
	}
	if raw.Version != string(profile.WireVersion) {
		return nil, fmt.Errorf("订单版本 %q 与配置 %q 不一致", raw.Version, profile.WireVersion)
	}
	if raw.OrderID == "" {
		return nil, fmt.Errorf("订单缺少 orderId")
	}
	if len(raw.Nodes) == 0 {
		return nil, fmt.Errorf("订单缺少节点")
	}
	if len(raw.Edges) != len(raw.Nodes)-1 {
		return nil, fmt.Errorf("订单边数 %d 与节点数 %d 不匹配", len(raw.Edges), len(raw.Nodes))
	}
	out := &DecodedOrder{
		HeaderID: raw.HeaderID, Timestamp: raw.Timestamp, Version: raw.Version,
		Manufacturer: raw.Manufacturer, SerialNumber: raw.SerialNumber, SerialNum: raw.SerialNum,
		OrderID: raw.OrderID, OrderUpdateID: raw.OrderUpdateID,
		MsgType: raw.MsgType, OrderType: raw.OrderType, TaskID: raw.TaskID,
		TaskNodeID: raw.TaskNodeID, RobotTypeID: raw.RobotTypeID,
		Nodes: make([]DecodedNode, 0, len(raw.Nodes)),
		Edges: make([]DecodedEdge, 0, len(raw.Edges)),
	}
	for i, n := range raw.Nodes {
		if n.NodeID == "" {
			return nil, fmt.Errorf("节点 %d 缺少 nodeId", i)
		}
		actions, err := decodeActions(n.Actions)
		if err != nil {
			return nil, fmt.Errorf("节点 %q 动作非法: %w", n.NodeID, err)
		}
		out.Nodes = append(out.Nodes, DecodedNode{
			NodeID: n.NodeID, SequenceID: n.SequenceID, Released: n.Released,
			Position: n.NodePosition, Actions: actions,
		})
	}
	for i, e := range raw.Edges {
		if e.EdgeID == "" {
			return nil, fmt.Errorf("边 %d 缺少 edgeId", i)
		}
		actions, err := decodeActions(e.Actions)
		if err != nil {
			return nil, fmt.Errorf("边 %q 动作非法: %w", e.EdgeID, err)
		}
		out.Edges = append(out.Edges, DecodedEdge{
			EdgeID: e.EdgeID, SequenceID: e.SequenceID, Released: e.Released,
			StartNodeID: e.StartNodeID, EndNodeID: e.EndNodeID,
			MaxSpeed: e.MaxSpeed, Actions: actions,
		})
	}
	// 目的地键：工作区解析器优先 endNode，两者同时存在时节点必须一致。
	endRaw, endKey := raw.Endnode, "endnode"
	if len(raw.EndNode) > 0 {
		if len(raw.Endnode) > 0 {
			var a, b rawNode
			if err := json.Unmarshal(raw.Endnode, &a); err == nil {
				if err := json.Unmarshal(raw.EndNode, &b); err == nil &&
					a.NodeID != "" && b.NodeID != "" && a.NodeID != b.NodeID {
					return nil, fmt.Errorf("endnode=%q 与 endNode=%q 冲突", a.NodeID, b.NodeID)
				}
			}
		}
		endRaw, endKey = raw.EndNode, "endNode"
	}
	out.EndnodeKey = endKey
	if len(endRaw) > 0 && string(endRaw) != "null" {
		var rn rawNode
		if err := json.Unmarshal(endRaw, &rn); err != nil {
			return nil, fmt.Errorf("目的地 %s 解析失败: %w", endKey, err)
		}
		actions, err := decodeActions(rn.Actions)
		if err != nil {
			return nil, fmt.Errorf("目的地动作非法: %w", err)
		}
		out.Endnode = &DecodedNode{
			NodeID: rn.NodeID, SequenceID: rn.SequenceID, Released: rn.Released,
			Position: rn.NodePosition, Actions: actions,
		}
	}
	if err := validateDecodedOrder(out, profile); err != nil {
		return nil, err
	}
	return out, nil
}

// validateDecodedOrder 校验序号交错、边关联与释放单调。
func validateDecodedOrder(o *DecodedOrder, profile *ProtocolProfile) error {
	start := o.Nodes[0].SequenceID
	for i := range o.Nodes {
		if o.Nodes[i].SequenceID != start+2*i {
			return fmt.Errorf("节点 %q 序号 %d 应为 %d", o.Nodes[i].NodeID,
				o.Nodes[i].SequenceID, start+2*i)
		}
	}
	for i := range o.Edges {
		if o.Edges[i].SequenceID != start+2*i+1 {
			return fmt.Errorf("边 %q 序号 %d 应为 %d", o.Edges[i].EdgeID,
				o.Edges[i].SequenceID, start+2*i+1)
		}
		if profile.EdgeEndpoints {
			if o.Edges[i].StartNodeID != o.Nodes[i].NodeID || o.Edges[i].EndNodeID != o.Nodes[i+1].NodeID {
				return fmt.Errorf("边 %q 连接 %q→%q 与相邻节点 %q→%q 不一致",
					o.Edges[i].EdgeID, o.Edges[i].StartNodeID, o.Edges[i].EndNodeID,
					o.Nodes[i].NodeID, o.Nodes[i+1].NodeID)
			}
		} else if o.Edges[i].StartNodeID != "" || o.Edges[i].EndNodeID != "" {
			return fmt.Errorf("边 %q 在版本 %s 不得携带 start/endNodeId",
				o.Edges[i].EdgeID, profile.WireVersion)
		}
	}
	// 释放单调：一旦出现未释放节点，后续不得再释放；未释放边不得指向未释放节点。
	seenUnreleased := false
	for i := range o.Nodes {
		if !o.Nodes[i].Released {
			seenUnreleased = true
		} else if seenUnreleased {
			return fmt.Errorf("节点 %q 在未释放段之后仍标记 released", o.Nodes[i].NodeID)
		}
	}
	for i := range o.Edges {
		if o.Edges[i].Released && (!o.Nodes[i].Released || !o.Nodes[i+1].Released) {
			return fmt.Errorf("边 %q 已释放但端点未释放", o.Edges[i].EdgeID)
		}
	}
	return nil
}

// LastReleasedNode 返回最后一个已释放节点。
func (o *DecodedOrder) LastReleasedNode() (*DecodedNode, bool) {
	if o == nil {
		return nil, false
	}
	for i := len(o.Nodes) - 1; i >= 0; i-- {
		if o.Nodes[i].Released {
			return &o.Nodes[i], true
		}
	}
	return nil, false
}

// ValidateContinuation 校验续段关系：同订单、更新号连续、首节点为上一版
// 已释放尾节点并沿用原序号，新增节点/边序号连续。
func (o *DecodedOrder) ValidateContinuation(prev *DecodedOrder) error {
	if prev == nil {
		return fmt.Errorf("续段缺少前序订单")
	}
	if o.OrderID != prev.OrderID {
		return fmt.Errorf("续段 orderId=%q 与上一版 %q 不一致", o.OrderID, prev.OrderID)
	}
	if o.OrderUpdateID != prev.OrderUpdateID+1 {
		return fmt.Errorf("续段 orderUpdateId=%d 必须为 %d", o.OrderUpdateID, prev.OrderUpdateID+1)
	}
	tail, ok := prev.LastReleasedNode()
	if !ok {
		return fmt.Errorf("上一版没有已释放尾节点")
	}
	if o.Nodes[0].NodeID != tail.NodeID {
		return fmt.Errorf("续段首节点 %q 必须衔接上一尾节点 %q", o.Nodes[0].NodeID, tail.NodeID)
	}
	if o.Nodes[0].SequenceID != tail.SequenceID {
		return fmt.Errorf("续段锚点序号 %d 必须沿用 %d", o.Nodes[0].SequenceID, tail.SequenceID)
	}
	if !o.Nodes[0].Released {
		return fmt.Errorf("续段锚点 %q 必须保持已释放", o.Nodes[0].NodeID)
	}
	for i := 1; i < len(o.Nodes); i++ {
		want := o.Nodes[0].SequenceID + 2*i
		if o.Nodes[i].SequenceID != want {
			return fmt.Errorf("续段节点 %q 序号 %d 应为 %d", o.Nodes[i].NodeID, o.Nodes[i].SequenceID, want)
		}
	}
	for i := range o.Edges {
		want := o.Nodes[0].SequenceID + 2*i + 1
		if o.Edges[i].SequenceID != want {
			return fmt.Errorf("续段边 %q 序号 %d 应为 %d", o.Edges[i].EdgeID, o.Edges[i].SequenceID, want)
		}
	}
	return nil
}

// DecodeInstantActions 解码即时动作并校验版本与 blockingType 白名单。
func DecodeInstantActions(payload []byte, profile *ProtocolProfile) (*DecodedInstantActions, error) {
	if profile == nil {
		return nil, fmt.Errorf("协议配置为空")
	}
	var raw rawInstantActions
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("即时动作解析失败: %w", err)
	}
	if raw.Version != string(profile.WireVersion) {
		return nil, fmt.Errorf("即时动作版本 %q 与配置 %q 不一致", raw.Version, profile.WireVersion)
	}
	if len(raw.Actions) == 0 {
		return nil, fmt.Errorf("即时动作缺少 actions")
	}
	actions, err := decodeActions(raw.Actions)
	if err != nil {
		return nil, err
	}
	if err := validateDecodedInstantBlocking(profile, actions); err != nil {
		return nil, err
	}
	return &DecodedInstantActions{
		HeaderID: raw.HeaderID, Timestamp: raw.Timestamp, Version: raw.Version,
		Manufacturer: raw.Manufacturer, SerialNumber: raw.SerialNumber, SerialNum: raw.SerialNum,
		Actions: actions,
	}, nil
}

// validateDecodedInstantBlocking 校验解码后的 blockingType 白名单。
func validateDecodedInstantBlocking(profile *ProtocolProfile, actions []Action) error {
	if len(profile.StrictInstantBlockingTypes) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(profile.StrictInstantBlockingTypes))
	for _, t := range profile.StrictInstantBlockingTypes {
		allowed[t] = struct{}{}
	}
	for _, a := range actions {
		if _, ok := allowed[a.BlockingType]; !ok {
			return fmt.Errorf("动作 %q blockingType=%q 非法，版本 %s 只允许 %v",
				a.ActionID, a.BlockingType, profile.WireVersion, profile.StrictInstantBlockingTypes)
		}
	}
	return nil
}

// decodeActions 解码动作列表；actionParameters 必须是数组。
func decodeActions(raws []rawAction) ([]Action, error) {
	out := make([]Action, 0, len(raws))
	for _, r := range raws {
		if r.ActionID == "" {
			return nil, fmt.Errorf("动作 %q 缺少 actionId", r.ActionType)
		}
		if r.ActionType == "" {
			return nil, fmt.Errorf("动作 %q 缺少 actionType", r.ActionID)
		}
		params, err := decodeActionParameters(r.ActionID, r.ActionParameters)
		if err != nil {
			return nil, err
		}
		out = append(out, Action{
			ActionID: r.ActionID, ActionType: r.ActionType,
			BlockingType: r.BlockingType, Parameters: params,
		})
	}
	return out, nil
}

// decodeActionParameters 解码数组型 actionParameters：必须是 [{key,value}]，
// 键唯一，值保留 JSON 类型。
func decodeActionParameters(actionID string, raw json.RawMessage) ([]Parameter, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	trimmed := trimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	if trimmed[0] != '[' {
		return nil, fmt.Errorf("动作 %q 的 actionParameters 必须是数组，实际以 %q 开头",
			actionID, trimmed[0])
	}
	var items []struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("动作 %q 的 actionParameters 解析失败: %w", actionID, err)
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]Parameter, 0, len(items))
	for _, item := range items {
		if item.Key == "" {
			return nil, fmt.Errorf("动作 %q 的参数缺少 key", actionID)
		}
		if _, ok := seen[item.Key]; ok {
			return nil, fmt.Errorf("动作 %q 的参数 %q 重复", actionID, item.Key)
		}
		seen[item.Key] = struct{}{}
		var value any
		if len(item.Value) > 0 {
			if err := json.Unmarshal(item.Value, &value); err != nil {
				return nil, fmt.Errorf("动作 %q 参数 %q 值解析失败: %w", actionID, item.Key, err)
			}
		}
		if err := checkParameterValue(item.Key, value); err != nil {
			return nil, fmt.Errorf("动作 %q 参数 %q 非法: %w", actionID, item.Key, err)
		}
		out = append(out, Parameter{Key: item.Key, Value: value})
	}
	return out, nil
}

// ParameterValue 返回参数值；缺失返回 nil。
func (a Action) ParameterValue(key string) (any, bool) {
	for _, p := range a.Parameters {
		if p.Key == key {
			return p.Value, true
		}
	}
	return nil, false
}
