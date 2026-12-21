package gateway

// XMover EP 订单与即时动作编译（D11-2）：
//   - base/horizon 由 releasedThroughSequence 与 released 标志共同表达；
//   - 首单 orderUpdateId 按配置规则，续单必须同 orderId 且更新号连续；
//   - 续段拼接以已释放尾节点为锚点，沿用原序号并拒绝锚点动作篡改；
//   - 未释放尾段按配置裁剪（EP），避免把 horizon 当作可行驶范围；
//   - 取消固定 STOP_AT_NEXT_NODE；结束握手见 handshake.go。
//
// 编译输出只构造 MQTT 载荷，不发布；SendCommand 接线由后续任务完成。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	// actionCancelOrder 是取消即时动作类型。
	actionCancelOrder = "cancelOrder"
	// cancelModeStopAtNextNode 是已确认的取消模式。
	cancelModeStopAtNextNode = "STOP_AT_NEXT_NODE"
)

// Parameter 是动作参数；Value 保留 JSON 类型，禁止二次字符串化。
type Parameter struct {
	Key   string
	Value any
}

// Action 是订单节点/边动作或即时动作。
type Action struct {
	ActionID     string
	ActionType   string
	BlockingType string
	Parameters   []Parameter
}

// OrderNode 是订单编译输入节点；Released 仅在未给释放边界时使用。
type OrderNode struct {
	NodeID   string
	Released bool
	X        float64
	Y        float64
	Theta    float64
	MapID    string
	Actions  []Action
}

// OrderEdge 是订单编译输入边。
type OrderEdge struct {
	EdgeID      string
	Released    bool
	StartNodeID string
	EndNodeID   string
	MaxSpeed    *float64
	Actions     []Action
}

// OrderSegment 是订单授权段的编译输入（R04/ACC-R02-00）：段键、段内序号区间与
// 授权版本必须随每段订单下发，车端据此证明“只执行已授权边”。
type OrderSegment struct {
	SegmentID    string
	FromSequence int
	ToSequence   int
	EntryNodeID  string
	ExitNodeID   string
	GrantVersion uint64
	ResourceIDs  []string
}

// OrderTargetPose 是订单目标位姿的编译输入：mapId/frameId/xM/yM 与 16 位内容哈希
// mapRevision 同源，禁止全零占位。
type OrderTargetPose struct {
	MapID       string
	FrameID     string
	XM          float64
	YM          float64
	MapRevision string
}

// OrderInput 是订单编译输入。StartSequence 非空时作为起始序号；
// ReleasedThroughSequence 只接受节点序号（偶数偏移），边界外元素不释放。
type OrderInput struct {
	OrderID                 string
	OrderUpdateID           int
	TaskID                  string
	TaskNodeID              string
	OrderType               string
	RobotTypeID             string
	StartSequence           *int
	ReleasedThroughSequence *int
	Nodes                   []OrderNode
	Edges                   []OrderEdge
	AuthorizedSegments      []OrderSegment
	TargetPose              *OrderTargetPose
}

// wireParameter 是线协议参数项 [{key,value}]。
type wireParameter struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

// wireAction 是线协议动作。
type wireAction struct {
	ActionType       string          `json:"actionType"`
	ActionID         string          `json:"actionId"`
	BlockingType     string          `json:"blockingType,omitempty"`
	ActionParameters []wireParameter `json:"actionParameters"`
}

// WirePosition 是订单/状态位姿。
type WirePosition struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Theta float64 `json:"theta"`
	MapID string  `json:"mapId"`
}

// WireNode 是线协议订单节点。
type WireNode struct {
	NodeID       string       `json:"nodeId"`
	SequenceID   int          `json:"sequenceId"`
	Released     bool         `json:"released"`
	NodePosition WirePosition `json:"nodePosition"`
	Actions      []wireAction `json:"actions"`
}

// WireEdge 是线协议订单边；3.0.1 不携带 start/endNodeId。
type WireEdge struct {
	EdgeID      string       `json:"edgeId"`
	SequenceID  int          `json:"sequenceId"`
	Released    bool         `json:"released"`
	StartNodeID string       `json:"startNodeId,omitempty"`
	EndNodeID   string       `json:"endNodeId,omitempty"`
	MaxSpeed    *float64     `json:"maxSpeed,omitempty"`
	Actions     []wireAction `json:"actions,omitempty"`
}

// WireAuthorizedSegment 是订单报文的授权段扩展（R04）：车端据此只执行已授权边。
type WireAuthorizedSegment struct {
	SegmentID    string   `json:"segmentId"`
	FromSequence int      `json:"fromSequence"`
	ToSequence   int      `json:"toSequence"`
	EntryNodeID  string   `json:"entryNodeId"`
	ExitNodeID   string   `json:"exitNodeId"`
	GrantVersion uint64   `json:"grantVersion"`
	ResourceIDs  []string `json:"resourceIds,omitempty"`
}

// WireTargetPose 是订单报文的目标位姿扩展（R02）：几何与地图版本同源，禁止全零。
type WireTargetPose struct {
	MapID       string  `json:"mapId"`
	FrameID     string  `json:"frameId"`
	XM          float64 `json:"xM"`
	YM          float64 `json:"yM"`
	MapRevision string  `json:"mapRevision,omitempty"`
}

// WireOrder 是订单线报文。Endnode 仅 EP 版本使用，键名由配置决定。
type WireOrder struct {
	HeaderID      int          `json:"headerId"`
	Timestamp     string       `json:"timestamp"`
	Version       string       `json:"version"`
	Manufacturer  string       `json:"manufacturer,omitempty"`
	SerialNumber  string       `json:"serialNumber"`
	OrderID       string       `json:"orderId"`
	OrderUpdateID int          `json:"orderUpdateId"`
	MsgType       string       `json:"msgType,omitempty"`
	OrderType     string       `json:"orderType,omitempty"`
	TaskID        string       `json:"taskId,omitempty"`
	TaskNodeID    string       `json:"taskNodeId,omitempty"`
	RobotTypeID   string       `json:"robotTypeId,omitempty"`
	Nodes         []WireNode   `json:"nodes"`
	Edges         []WireEdge   `json:"edges"`
	Endnode       *WireNode    `json:"endnode,omitempty"`
	Actions       []wireAction `json:"actions,omitempty"`
	// R04/R02：每段订单必须携带授权段与目标位姿（含地图版本），空/全零禁止下发。
	AuthorizedSegments []WireAuthorizedSegment `json:"authorizedSegments,omitempty"`
	TargetPose         *WireTargetPose         `json:"targetPose,omitempty"`
	// ReleasedThroughSequence 是段释放上限（= max(authorizedSegments.toSequence)），
	// 作为 Go 侧扩展与授权段同发，便于报文级核对段边界；缺省不写。
	ReleasedThroughSequence *int `json:"releasedThroughSequence,omitempty"`
}

// WireInstantAction 是即时动作线报文。
type WireInstantAction struct {
	HeaderID       int          `json:"headerId"`
	Timestamp      string       `json:"timestamp"`
	Version        string       `json:"version"`
	Manufacturer   string       `json:"manufacturer,omitempty"`
	SerialNumber   string       `json:"serialNumber"`
	RelatedOrderID string       `json:"relatedOrderId,omitempty"`
	Actions        []wireAction `json:"actions"`
}

// CompiledOrder 是编译结果及续单跟踪信息。
type CompiledOrder struct {
	Topic   string
	Payload []byte
	Message *WireOrder

	OrderID                 string
	OrderUpdateID           int
	StartSequence           int
	ReleasedThroughSequence int
	// TailSequence/TailNodeID 是最后已释放节点，是下一次续段的锚点。
	TailSequence  int
	TailNodeID    string
	TailReleased  bool
	TailActionIDs []string
	TailDigest    string
	// TrimmedNodeIDs/TrimmedEdgeIDs 记录未发送的未释放尾段。
	TrimmedNodeIDs []string
	TrimmedEdgeIDs []string
}

// AdoptedOrder 由核心已确认尾序号重建续单锚点：适配器重启/换实例后本地无编译
// 状态时，以共享订单键、已确认序号与锚点节点接管，动作身份取本次续单首节点，
// 后续 CompileOrder 仍按锚点一致性校验（ADOPTED_FROM_CORE）。
func AdoptedOrder(orderID string, updateID, tailSequence int, tailNodeID string,
	tailActions []Action) (*CompiledOrder, error) {
	ids, digest, err := actionIdentity(tailActions)
	if err != nil {
		return nil, err
	}
	return &CompiledOrder{
		OrderID: orderID, OrderUpdateID: updateID,
		StartSequence: tailSequence, ReleasedThroughSequence: tailSequence,
		TailSequence: tailSequence, TailNodeID: tailNodeID, TailReleased: true,
		TailActionIDs: ids, TailDigest: digest,
	}, nil
}

// PhysicalActionCount 返回去重后的动作数：同一 actionId 在节点和 endnode
// 中重复引用只算一次物理执行（19VDA5050网关适配方案.md §3）。
func (c *CompiledOrder) PhysicalActionCount() int {
	if c == nil || c.Message == nil {
		return 0
	}
	seen := make(map[string]struct{})
	count := 0
	add := func(actions []wireAction) {
		for _, a := range actions {
			if a.ActionID == "" {
				continue
			}
			if _, ok := seen[a.ActionID]; ok {
				continue
			}
			seen[a.ActionID] = struct{}{}
			count++
		}
	}
	for i := range c.Message.Nodes {
		add(c.Message.Nodes[i].Actions)
	}
	if c.Message.Endnode != nil {
		add(c.Message.Endnode.Actions)
	}
	for i := range c.Message.Edges {
		add(c.Message.Edges[i].Actions)
	}
	return count
}

// Compiler 按设备绑定编译订单与即时动作。每个 Compiler 只服务一台设备，
// 内部串行维护 headerId，避免并发编译造成序号交叉。
type Compiler struct {
	mu     sync.Mutex
	device *DeviceBinding
	header int
	now    func() time.Time
}

// NewCompiler 构造编译器并校验绑定。
func NewCompiler(device *DeviceBinding) (*Compiler, error) {
	if err := device.Validate(); err != nil {
		return nil, err
	}
	return &Compiler{device: device, now: time.Now}, nil
}

// SetClock 注入时钟（夹具重放与新鲜度测试使用）。
func (c *Compiler) SetClock(now func() time.Time) {
	if now != nil {
		c.now = now
	}
}

// Device 返回编译器绑定的设备。
func (c *Compiler) Device() *DeviceBinding { return c.device }

// firstOrderUpdateID 返回首单更新号规则：车型显式值优先，否则取协议默认。
func (c *Compiler) firstOrderUpdateID() int {
	if c.device.Vehicle != nil && c.device.Vehicle.FirstOrderUpdateID != nil {
		return *c.device.Vehicle.FirstOrderUpdateID
	}
	return c.device.Protocol.FirstOrderUpdateID
}

// CompileOrder 编译一版订单。prev 为空表示首单；否则为同一订单上一版已成功
// 编译的结果，用于校验更新号、锚点衔接与动作身份。
func (c *Compiler) CompileOrder(in OrderInput, prev *CompiledOrder) (*CompiledOrder, error) {
	if c == nil || c.device == nil {
		return nil, fmt.Errorf("编译器未绑定设备")
	}
	if in.OrderID == "" {
		return nil, fmt.Errorf("缺少 orderId")
	}
	nodes, edges := in.Nodes, in.Edges
	if len(nodes) == 0 {
		return nil, fmt.Errorf("订单缺少节点")
	}
	if len(edges) != len(nodes)-1 {
		return nil, fmt.Errorf("订单边数 %d 与节点数 %d 不匹配", len(edges), len(nodes))
	}
	if err := validateGraph(nodes, edges); err != nil {
		return nil, err
	}
	// 车型能力门禁：点/边动作必须已登记且参数键在白名单，非法动作整体拒绝。
	for _, node := range nodes {
		if err := c.device.Vehicle.ValidateActions(node.Actions, ScopeNode); err != nil {
			return nil, fmt.Errorf("节点 %q 动作校验失败: %w", node.NodeID, err)
		}
	}
	for _, edge := range edges {
		if err := c.device.Vehicle.ValidateActions(edge.Actions, ScopeEdge); err != nil {
			return nil, fmt.Errorf("边 %q 动作校验失败: %w", edge.EdgeID, err)
		}
	}

	// 首单/续单更新号规则。
	if prev == nil {
		want := c.firstOrderUpdateID()
		if in.OrderUpdateID != want {
			return nil, fmt.Errorf("首单 orderUpdateId=%d 与配置 %d 不一致", in.OrderUpdateID, want)
		}
	} else {
		if in.OrderID != prev.OrderID {
			return nil, fmt.Errorf("续单 orderId=%q 与上一版 %q 不一致", in.OrderID, prev.OrderID)
		}
		if in.OrderUpdateID != prev.OrderUpdateID+1 {
			return nil, fmt.Errorf("续单 orderUpdateId=%d 必须为 %d", in.OrderUpdateID, prev.OrderUpdateID+1)
		}
	}

	// 起始序号：续单必须沿用上一版已释放尾序号。
	start := 0
	if prev != nil {
		start = prev.TailSequence
		if in.StartSequence != nil && *in.StartSequence != start {
			return nil, fmt.Errorf("续单 startSequence=%d 必须等于已确认尾序号 %d",
				*in.StartSequence, start)
		}
	} else if in.StartSequence != nil {
		start = *in.StartSequence
	}
	if start < 0 {
		return nil, fmt.Errorf("startSequence=%d 非法", start)
	}
	maxSeq := start + 2*(len(nodes)-1)

	// 释放边界：只接受节点序号；边界前必须有明确 startSequence。
	releaseTo := -1
	if in.ReleasedThroughSequence != nil {
		r := *in.ReleasedThroughSequence
		if prev == nil && in.StartSequence == nil {
			return nil, fmt.Errorf("设置释放边界时必须同时设置 startSequence")
		}
		if r < start {
			return nil, fmt.Errorf("释放边界 %d 早于 startSequence %d", r, start)
		}
		if r > maxSeq {
			return nil, fmt.Errorf("释放边界 %d 超过订单尾序号 %d", r, maxSeq)
		}
		if (r-start)%2 != 0 {
			return nil, fmt.Errorf("释放边界 %d 落在边序号上，只接受节点序号", r)
		}
		releaseTo = r
	} else {
		// 未给边界时按节点 released 标志推断，且必须单调：一旦未释放，后续不得释放。
		unreleased := -1
		for i, n := range nodes {
			if !n.Released {
				if unreleased < 0 {
					unreleased = i
				}
				continue
			}
			if unreleased >= 0 {
				return nil, fmt.Errorf("节点 %q 在未释放节点之后仍标记释放，释放段必须连续",
					n.NodeID)
			}
		}
		if unreleased < 0 {
			releaseTo = maxSeq
		} else if unreleased == 0 {
			return nil, fmt.Errorf("订单没有已释放节点")
		} else {
			releaseTo = start + 2*(unreleased-1)
		}
	}

	// 续单锚点：首节点必须是上一版已释放尾节点，动作身份不得篡改。
	if prev != nil {
		if nodes[0].NodeID != prev.TailNodeID {
			return nil, fmt.Errorf("续单首节点 %q 必须衔接上一尾节点 %q",
				nodes[0].NodeID, prev.TailNodeID)
		}
		if !prev.TailReleased {
			return nil, fmt.Errorf("续单锚点 %q 在上一版未释放", prev.TailNodeID)
		}
		ids, digest, err := actionIdentity(nodes[0].Actions)
		if err != nil {
			return nil, err
		}
		if digest != prev.TailDigest || !equalStringSlices(ids, prev.TailActionIDs) {
			return nil, fmt.Errorf("续单锚点 %q 的动作与上一版不一致，禁止篡改已释放动作",
				nodes[0].NodeID)
		}
	}

	// 组装节点与边，按边界标记释放。
	lastReleased := (releaseTo - start) / 2
	wire := &WireOrder{
		Timestamp:     c.timestamp(),
		Version:       string(c.device.Protocol.WireVersion),
		Manufacturer:  c.device.Manufacturer,
		SerialNumber:  c.device.SerialNumber,
		OrderID:       in.OrderID,
		OrderUpdateID: in.OrderUpdateID,
		Nodes:         make([]WireNode, 0, len(nodes)),
		Edges:         make([]WireEdge, 0, len(edges)),
	}
	if c.device.Protocol.EmitOrderExtensions {
		wire.MsgType = "order"
		wire.OrderType = in.OrderType
		wire.TaskID = in.TaskID
		wire.TaskNodeID = in.TaskNodeID
		wire.RobotTypeID = in.RobotTypeID
	}
	wire.HeaderID = c.nextHeader()
	if in.ReleasedThroughSequence != nil {
		release := *in.ReleasedThroughSequence
		wire.ReleasedThroughSequence = &release
	}
	// R04/R02：授权段与目标位姿随每段订单下发；缺失由调用方在编译前拒绝，
	// 这里只做原样映射，绝不补 0 坐标或空授权。
	for _, seg := range in.AuthorizedSegments {
		wire.AuthorizedSegments = append(wire.AuthorizedSegments, WireAuthorizedSegment{
			SegmentID: seg.SegmentID, FromSequence: seg.FromSequence, ToSequence: seg.ToSequence,
			EntryNodeID: seg.EntryNodeID, ExitNodeID: seg.ExitNodeID,
			GrantVersion: seg.GrantVersion, ResourceIDs: seg.ResourceIDs,
		})
	}
	if in.TargetPose != nil {
		wire.TargetPose = &WireTargetPose{
			MapID: in.TargetPose.MapID, FrameID: in.TargetPose.FrameID,
			XM: in.TargetPose.XM, YM: in.TargetPose.YM,
			MapRevision: in.TargetPose.MapRevision,
		}
	}

	keepNodes := len(nodes)
	keepEdges := len(edges)
	if c.device.Protocol.TrimUnreleasedTail {
		// 从首条未释放边处裁掉尾段：只发送到最后一个已释放节点。
		keepNodes = lastReleased + 1
		keepEdges = lastReleased
	}
	for i := 0; i < keepNodes; i++ {
		n := nodes[i]
		seq := start + 2*i
		released := seq <= releaseTo
		if prev != nil && i == 0 {
			// 续单锚点沿用原序号，但本版不重新释放（冻结契约：锚点恒不释放）。
			seq = prev.TailSequence
			released = false
		}
		actions, err := encodeActions(n.Actions)
		if err != nil {
			return nil, fmt.Errorf("节点 %q 动作编码失败: %w", n.NodeID, err)
		}
		wire.Nodes = append(wire.Nodes, WireNode{
			NodeID: n.NodeID, SequenceID: seq, Released: released,
			NodePosition: WirePosition{X: n.X, Y: n.Y, Theta: n.Theta, MapID: n.MapID},
			Actions:      actions,
		})
	}
	for i := 0; i < keepEdges; i++ {
		e := edges[i]
		seq := start + 2*i + 1
		released := seq <= releaseTo
		actions, err := encodeActions(e.Actions)
		if err != nil {
			return nil, fmt.Errorf("边 %q 动作编码失败: %w", e.EdgeID, err)
		}
		we := WireEdge{
			EdgeID: e.EdgeID, SequenceID: seq, Released: released,
			MaxSpeed: e.MaxSpeed, Actions: actions,
		}
		if c.device.Protocol.EdgeEndpoints {
			we.StartNodeID = e.StartNodeID
			we.EndNodeID = e.EndNodeID
		}
		wire.Edges = append(wire.Edges, we)
	}

	// 目的地扩展：取最后一个已释放节点，动作与节点同 actionId，物理只执行一次。
	if c.device.Protocol.EndnodeKey != "" {
		if lastReleased >= 0 && lastReleased < len(nodes) {
			end := wire.Nodes[lastReleased]
			copyNode := end
			copyNode.Actions = append([]wireAction(nil), end.Actions...)
			wire.Endnode = &copyNode
		}
	}

	payload, err := c.encodeOrder(wire)
	if err != nil {
		return nil, err
	}
	topic, err := c.device.Topic(ChannelOrder)
	if err != nil {
		return nil, fmt.Errorf("订单主题渲染失败: %w", err)
	}
	tailActions, tailDigest, err := actionIdentity(nodes[lastReleased].Actions)
	if err != nil {
		return nil, err
	}
	out := &CompiledOrder{
		Topic:                   topic,
		Payload:                 payload,
		Message:                 wire,
		OrderID:                 in.OrderID,
		OrderUpdateID:           in.OrderUpdateID,
		StartSequence:           start,
		ReleasedThroughSequence: releaseTo,
		TailSequence:            start + 2*lastReleased,
		TailNodeID:              nodes[lastReleased].NodeID,
		TailReleased:            true,
		TailActionIDs:           tailActions,
		TailDigest:              tailDigest,
	}
	for i := keepNodes; i < len(nodes); i++ {
		out.TrimmedNodeIDs = append(out.TrimmedNodeIDs, nodes[i].NodeID)
	}
	for i := keepEdges; i < len(edges); i++ {
		out.TrimmedEdgeIDs = append(out.TrimmedEdgeIDs, edges[i].EdgeID)
	}
	return out, nil
}

// CompileInstantAction 编译通用即时动作（暂停、恢复、取消、充电等）：
// actionId 稳定复用命令 ID，blockingType 按 profile 白名单校验（3.0.1 只允许
// NONE），参数保持数组型 [{key,value}]。编译只生成载荷，不发布。
func (c *Compiler) CompileInstantAction(actionID, actionType, blockingType string,
	params []Parameter, relatedOrderID string) (*WireInstantAction, []byte, string, error) {
	if actionID == "" || actionType == "" {
		return nil, nil, "", fmt.Errorf("即时动作缺少 actionId 或 actionType")
	}
	if blockingType == "" {
		blockingType = "HARD"
	}
	action := Action{ActionID: actionID, ActionType: actionType,
		BlockingType: blockingType, Parameters: params}
	encoded, err := encodeActions([]Action{action})
	if err != nil {
		return nil, nil, "", err
	}
	msg := &WireInstantAction{
		HeaderID: c.nextHeader(), Timestamp: c.timestamp(),
		Version:      string(c.device.Protocol.WireVersion),
		Manufacturer: c.device.Manufacturer, SerialNumber: c.device.SerialNumber,
		Actions: encoded,
	}
	if c.device.Protocol.EmitRelatedOrderID && relatedOrderID != "" {
		msg.RelatedOrderID = relatedOrderID
	}
	payload, err := c.encodeInstantAction(msg)
	if err != nil {
		return nil, nil, "", err
	}
	topic, err := c.device.Topic(ChannelInstantAction)
	if err != nil {
		return nil, nil, "", fmt.Errorf("即时动作主题渲染失败: %w", err)
	}
	return msg, payload, topic, nil
}

// CompileCancel 编译取消即时动作，固定 STOP_AT_NEXT_NODE。
func (c *Compiler) CompileCancel(actionID, orderID, mode string) (*WireInstantAction, []byte, string, error) {
	if mode == "" {
		mode = c.device.Vehicle.CancelMode
	}
	if mode != cancelModeStopAtNextNode {
		return nil, nil, "", fmt.Errorf("取消模式 %q 未签收，只支持 %s", mode, cancelModeStopAtNextNode)
	}
	if !c.device.Vehicle.SupportsCancel ||
		!c.device.Vehicle.SupportsAction(actionCancelOrder, ScopeInstant) {
		return nil, nil, "", fmt.Errorf("车型 %s 未登记 cancelOrder 能力",
			c.device.VehicleTypeID)
	}
	msg := &WireInstantAction{
		HeaderID: c.nextHeader(), Timestamp: c.timestamp(),
		Version:      string(c.device.Protocol.WireVersion),
		Manufacturer: c.device.Manufacturer, SerialNumber: c.device.SerialNumber,
		Actions: []wireAction{{
			ActionType: actionCancelOrder, ActionID: actionID, BlockingType: "HARD",
			ActionParameters: []wireParameter{{Key: "cancelMode", Value: cancelModeStopAtNextNode}},
		}},
	}
	if c.device.Protocol.EmitRelatedOrderID && orderID != "" {
		msg.RelatedOrderID = orderID
	}
	payload, err := c.encodeInstantAction(msg)
	if err != nil {
		return nil, nil, "", err
	}
	topic, err := c.device.Topic(ChannelInstantAction)
	if err != nil {
		return nil, nil, "", fmt.Errorf("即时动作主题渲染失败: %w", err)
	}
	return msg, payload, topic, nil
}

// encodeOrder 编码订单；EP 的目的地键按配置重命名（endnode/endNode 只用一个）。
func (c *Compiler) encodeOrder(o *WireOrder) ([]byte, error) {
	if c.device.Protocol.EndnodeKey == "" || c.device.Protocol.EndnodeKey == "endnode" || o.Endnode == nil {
		return json.Marshal(o)
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	end, ok := obj["endnode"]
	if !ok {
		return raw, nil
	}
	delete(obj, "endnode")
	obj[c.device.Protocol.EndnodeKey] = end
	return json.Marshal(obj)
}

// encodeInstantAction 编码即时动作并校验 blockingType 白名单。
func (c *Compiler) encodeInstantAction(msg *WireInstantAction) ([]byte, error) {
	if err := validateInstantBlocking(c.device.Protocol, msg.Actions); err != nil {
		return nil, err
	}
	return json.Marshal(msg)
}

// timestamp 生成 VDA 5050 时间戳（UTC 毫秒）。
func (c *Compiler) timestamp() string {
	return c.now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// nextHeader 返回下一个出站报文序号。
func (c *Compiler) nextHeader() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.header++
	return c.header
}

// validateGraph 校验订单图：节点/边唯一非空，边连接相邻节点。
func validateGraph(nodes []OrderNode, edges []OrderEdge) error {
	seenNodes := make(map[string]struct{}, len(nodes))
	for i, n := range nodes {
		if n.NodeID == "" {
			return fmt.Errorf("节点 %d 缺少 nodeId", i)
		}
		if _, ok := seenNodes[n.NodeID]; ok {
			return fmt.Errorf("节点 %q 重复", n.NodeID)
		}
		seenNodes[n.NodeID] = struct{}{}
	}
	seenEdges := make(map[string]struct{}, len(edges))
	for i, e := range edges {
		if e.EdgeID == "" {
			return fmt.Errorf("边 %d 缺少 edgeId", i)
		}
		if _, ok := seenEdges[e.EdgeID]; ok {
			return fmt.Errorf("边 %q 重复", e.EdgeID)
		}
		seenEdges[e.EdgeID] = struct{}{}
		if e.StartNodeID != nodes[i].NodeID || e.EndNodeID != nodes[i+1].NodeID {
			return fmt.Errorf("边 %q 必须连接节点 %q 与 %q",
				e.EdgeID, nodes[i].NodeID, nodes[i+1].NodeID)
		}
	}
	return nil
}

// encodeActions 把动作编译为数组型 actionParameters，并拒绝重复参数键。
func encodeActions(actions []Action) ([]wireAction, error) {
	out := make([]wireAction, 0, len(actions))
	for _, a := range actions {
		if a.ActionID == "" {
			return nil, fmt.Errorf("动作 %q 缺少 actionId", a.ActionType)
		}
		if a.ActionType == "" {
			return nil, fmt.Errorf("动作 %q 缺少 actionType", a.ActionID)
		}
		seen := make(map[string]struct{}, len(a.Parameters))
		params := make([]wireParameter, 0, len(a.Parameters))
		for _, p := range a.Parameters {
			if p.Key == "" {
				return nil, fmt.Errorf("动作 %q 参数缺少 key", a.ActionID)
			}
			if _, ok := seen[p.Key]; ok {
				return nil, fmt.Errorf("动作 %q 参数 %q 重复", a.ActionID, p.Key)
			}
			seen[p.Key] = struct{}{}
			if err := checkParameterValue(p.Key, p.Value); err != nil {
				return nil, fmt.Errorf("动作 %q 参数 %q 非法: %w", a.ActionID, p.Key, err)
			}
			params = append(params, wireParameter{Key: p.Key, Value: p.Value})
		}
		out = append(out, wireAction{
			ActionType: a.ActionType, ActionID: a.ActionID,
			BlockingType: a.BlockingType, ActionParameters: params,
		})
	}
	return out, nil
}

// checkParameterValue 拒绝把对象/数组二次 JSON 字符串化（19 §2）。
func checkParameterValue(key string, value any) error {
	s, ok := value.(string)
	if !ok {
		return nil
	}
	trimmed := trimSpace(s)
	if trimmed == "" {
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		var probe any
		if json.Unmarshal([]byte(trimmed), &probe) == nil {
			return fmt.Errorf("参数值已是 JSON 文本，禁止二次字符串化")
		}
	}
	return nil
}

// validateInstantBlocking 校验即时动作 blockingType 白名单。
func validateInstantBlocking(profile *ProtocolProfile, actions []wireAction) error {
	if profile == nil || len(profile.StrictInstantBlockingTypes) == 0 {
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

// actionIdentity 返回动作 ID 列表与稳定摘要，用于续段锚点比对。
func actionIdentity(actions []Action) ([]string, string, error) {
	ids := make([]string, 0, len(actions))
	canon := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		if a.ActionID == "" {
			return nil, "", fmt.Errorf("动作 %q 缺少 actionId", a.ActionType)
		}
		ids = append(ids, a.ActionID)
		params := make([]map[string]any, 0, len(a.Parameters))
		for _, p := range a.Parameters {
			params = append(params, map[string]any{"key": p.Key, "value": p.Value})
		}
		sort.Slice(params, func(i, j int) bool {
			return params[i]["key"].(string) < params[j]["key"].(string)
		})
		canon = append(canon, map[string]any{
			"actionId": a.ActionID, "actionType": a.ActionType,
			"blockingType": a.BlockingType, "parameters": params,
		})
	}
	sort.Strings(ids)
	raw, err := json.Marshal(canon)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return ids, hex.EncodeToString(sum[:]), nil
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// trimSpace 去除首尾空白，避免为单个判定引入额外依赖。
func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}
