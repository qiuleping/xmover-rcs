package simulator

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// 车辆可注入的故障模式（通过控制 API 或场景设置）。
const (
	faultDuplicateState = "duplicate_state" // 每个状态报文重复发布
	faultOutOfOrder     = "out_of_order"    // 终态后补发旧更新号迟到状态
	faultDropReceipt    = "drop_receipt"    // 执行动作但不回执终态（执行后丢回执）
	faultDisconnect     = "disconnect"      // 执行后断网再重连
)

// orderMessage 是 VDA 5050 订单报文（2.1.0 与 3.0.1 共用结构）。
type orderMessage struct {
	HeaderId      int64           `json:"headerId"`
	Timestamp     string          `json:"timestamp"`
	Version       string          `json:"version"`
	OrderId       string          `json:"orderId"`
	OrderUpdateId int             `json:"orderUpdateId"`
	Nodes         []nodeMessage   `json:"nodes"`
	Edges         []edgeMessage   `json:"edges"`
	Actions       []actionMessage `json:"actions"`
}

// nodeMessage 是路径节点；兼容标准 nodePosition 与旧仿真 position 两种键。
type nodeMessage struct {
	NodeId       string          `json:"nodeId"`
	SequenceId   int             `json:"sequenceId"`
	Released     bool            `json:"released"`
	NodePosition *posMessage     `json:"nodePosition,omitempty"`
	Position     *posMessage     `json:"position,omitempty"`
	Actions      []actionMessage `json:"actions"`
}

// position 返回节点位姿（优先标准 nodePosition，旧报文回退 position）。
func (n nodeMessage) position() posMessage {
	if n.NodePosition != nil {
		return *n.NodePosition
	}
	if n.Position != nil {
		return *n.Position
	}
	return posMessage{}
}

// posMessage 是车辆位姿。
type posMessage struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Theta float64 `json:"theta"`
	MapId string  `json:"mapId"`
}

// actionMessage 是订单动作；参数保留原始 JSON 形状（数组型 [{key,value}]）。
type actionMessage struct {
	ActionId         string `json:"actionId"`
	ActionType       string `json:"actionType"`
	BlockingType     string `json:"blockingType"`
	ActionParameters any    `json:"actionParameters"`
}

// edgeMessage 是订单边（解析校验与构造报文共用）。
type edgeMessage struct {
	EdgeId      string          `json:"edgeId"`
	SequenceId  int             `json:"sequenceId"`
	Released    bool            `json:"released"`
	StartNodeId string          `json:"startNodeId"`
	EndNodeId   string          `json:"endNodeId"`
	Actions     []actionMessage `json:"actions"`
}

// actionStateMsg 是状态报文中的动作进度。
type actionStateMsg struct {
	ActionId     string `json:"actionId"`
	ActionType   string `json:"actionType"`
	ActionStatus string `json:"actionStatus"`
}

// stateMsg 是 VDA 5050 状态报文。
type stateMsg struct {
	HeaderId       int                `json:"headerId"`
	Timestamp      string             `json:"timestamp"`
	Version        string             `json:"version"`
	OrderId        string             `json:"orderId"`
	OrderUpdateId  int                `json:"orderUpdateId"`
	Driving        bool               `json:"driving"`
	ActionStates   []actionStateMsg   `json:"actionStates"`
	AgvPosition    posMessage         `json:"agvPosition"`
	LastNodeId     string             `json:"lastNodeId,omitempty"` // 车辆最后已知图节点（调度位置基线）
	Velocity       map[string]float64 `json:"velocity"`
	Load           map[string]any     `json:"load"`
	OperatingMode  string             `json:"operatingMode"`
	Errors         []any              `json:"errors"`
	Paused         bool               `json:"paused"`
	NewBaseRequest bool               `json:"newBaseRequest"`
}

// connectionMsg 是连接状态报文。
type connectionMsg struct {
	HeaderId        int    `json:"headerId"`
	Timestamp       string `json:"timestamp"`
	Version         string `json:"version"`
	ConnectionState string `json:"connectionState"`
}

// StatePayload 是状态报文的导出视图（与 stateMsg 同结构，供测试解析）。
type StatePayload = stateMsg

// Finished 判断是否为全部动作 FINISHED 且停止行驶的终态报文。
func (s stateMsg) Finished() bool {
	if len(s.ActionStates) == 0 || s.Driving {
		return false
	}
	for _, a := range s.ActionStates {
		if a.ActionStatus != "FINISHED" {
			return false
		}
	}
	return true
}

// VehicleSim 模拟一台 VDA 5050 车辆：订阅订单/即时动作主题，发布状态/连接报文。
// 2.1.0 与 3.0.1 的差异在于主题命名空间（3.0.1 增加 /v3 前缀）与版本号字段。
type VehicleSim struct {
	id      string
	version string
	ns      string
	broker  string
	rec     *Recorder
	logger  *slog.Logger

	mu          sync.Mutex
	client      mqtt.Client
	connected   bool
	lastOrderID string
	lastUpdate  int
	headerID    int
	fault       string
	lastPos     posMessage
	lastNodeID  string          // 车辆最后已知图节点（初始为仿真图起点，行驶时更新）
	seenActions map[string]bool // 已处理即时动作 ID（重复下发不重复执行）
}

// NewVehicle 构造仿真车辆；初始位置与图节点与仿真器内置默认图一致（N1 起点）。
func NewVehicle(id, version, ns, broker string, rec *Recorder, logger *slog.Logger) *VehicleSim {
	return &VehicleSim{
		id: id, version: version, ns: ns, broker: broker, rec: rec, logger: logger,
		lastPos:     posMessage{X: 1, Y: 1, Theta: 0, MapId: "map-sim"},
		lastNodeID:  "N1",
		seenActions: make(map[string]bool),
	}
}

// prefix 返回主题命名空间：3.0.1 增加 /v3。
func (v *VehicleSim) prefix() string {
	if v.version == VersionVDA301 {
		return v.ns + "/v3"
	}
	return v.ns
}

// Topics 返回车辆使用的主题。
func (v *VehicleSim) Topics() map[string]string {
	p := v.prefix()
	return map[string]string{
		"order":          p + "/order/" + v.id,
		"state":          p + "/state/" + v.id,
		"connection":     p + "/connection/" + v.id,
		"instantActions": p + "/instantActions/" + v.id,
	}
}

// Connect 连接 MQTT broker（测试环境）；onConnect 时订阅主题并发布 ONLINE。
func (v *VehicleSim) Connect(ctx context.Context) error {
	opts := mqtt.NewClientOptions().
		AddBroker(v.broker).
		SetClientID(v.id).
		SetConnectTimeout(5 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetAutoReconnect(false)
	opts.SetDefaultPublishHandler(v.handleMessage)
	opts.SetOnConnectHandler(v.onConnect)
	opts.SetConnectionLostHandler(v.onConnectionLost)
	cl := mqtt.NewClient(opts)
	v.mu.Lock()
	v.client = cl
	v.mu.Unlock()
	tok := cl.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("车辆 %s 连接 MQTT 超时: %s", v.id, v.broker)
	}
	if err := tok.Error(); err != nil {
		return fmt.Errorf("车辆 %s 连接 MQTT 失败: %w", v.id, err)
	}
	return nil
}

// Disconnect 主动断开（断网故障与关闭场景使用）。
func (v *VehicleSim) Disconnect() {
	v.mu.Lock()
	cl := v.client
	v.connected = false
	v.mu.Unlock()
	if cl != nil && cl.IsConnected() {
		cl.Disconnect(50)
	}
}

// onConnect 订阅订单与即时动作主题，并发布连接上线。
func (v *VehicleSim) onConnect(cl mqtt.Client) {
	topics := map[string]byte{
		v.topicOrder():          1,
		v.topicInstantActions(): 1,
	}
	if tok := cl.SubscribeMultiple(topics, nil); !tok.WaitTimeout(5 * time.Second) {
		v.logger.Warn("vehicle subscribe failed", "vehicle", v.id)
		return
	}
	v.mu.Lock()
	v.connected = true
	v.mu.Unlock()
	v.publishConnection("ONLINE")
	// 上线后发布初始状态样本：核心调度需要车辆最新可信位姿、图节点与自动模式，
	// 否则车辆上线后仍无法被分配任务（Q01 生产闭环）。
	v.mu.Lock()
	pos := v.lastPos
	node := v.lastNodeID
	v.mu.Unlock()
	v.publishState(stateMsg{
		Driving: false, AgvPosition: pos, LastNodeId: node, OperatingMode: "AUTOMATIC",
		ActionStates: []actionStateMsg{}, Load: map[string]any{"loads": []any{}, "loadState": "EMPTY"},
	})
	v.logger.Info("vehicle online", "vehicle", v.id, "version", v.version)
}

// onConnectionLost 记录连接丢失。
func (v *VehicleSim) onConnectionLost(_ mqtt.Client, err error) {
	v.mu.Lock()
	v.connected = false
	v.mu.Unlock()
	v.rec.Record("connection", v.id, "OFFLINE:"+err.Error())
}

// SetFault 注入车辆故障；空字符串清除。
func (v *VehicleSim) SetFault(fault string) {
	v.mu.Lock()
	v.fault = fault
	v.mu.Unlock()
	if fault != "" {
		v.rec.Bump("fault", v.id)
		v.rec.Record("fault", v.id, fault)
	}
}

// Fault 返回当前故障。
func (v *VehicleSim) Fault() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.fault
}

// Status 返回车辆状态快照。
func (v *VehicleSim) Status() map[string]any {
	v.mu.Lock()
	defer v.mu.Unlock()
	return map[string]any{
		"id": v.id, "version": v.version, "connected": v.connected,
		"orderId": v.lastOrderID, "orderUpdateId": v.lastUpdate, "fault": v.fault,
		"actions": v.rec.Count("action", v.id), "states": v.rec.Count("state", v.id),
	}
}

// handleMessage 按主题路由收到的报文。
func (v *VehicleSim) handleMessage(_ mqtt.Client, msg mqtt.Message) {
	switch msg.Topic() {
	case v.topicOrder():
		v.handleOrder(msg.Payload())
	case v.topicInstantActions():
		v.rec.Bump("msg_recv", "instant:"+v.id)
		v.rec.Record("instant", v.id, string(msg.Payload()))
		v.handleInstantAction(msg.Payload())
	default:
		v.rec.Bump("msg_recv", msg.Topic())
	}
}

// handleOrder 校验订单：严格校验节点/边交错序号与连通性，同订单低更新号去重或忽略，新订单异步执行。
func (v *VehicleSim) handleOrder(payload []byte) {
	var om orderMessage
	if err := json.Unmarshal(payload, &om); err != nil {
		v.rec.Record("order_bad", v.id, err.Error())
		return
	}
	if err := validateOrderShapes(om); err != nil {
		v.rec.Record("order_bad", v.id, err.Error())
		return
	}
	v.rec.Bump("msg_recv", "order:"+v.id)
	v.rec.Record("order", v.id, fmt.Sprintf("%s@%d", om.OrderId, om.OrderUpdateId))
	v.mu.Lock()
	switch {
	case om.OrderId == v.lastOrderID && om.OrderUpdateId <= v.lastUpdate:
		// 重复消息：同订单同更新号，不重复执行。
		v.mu.Unlock()
		v.rec.Bump("duplicate", v.id)
		v.rec.Record("duplicate", v.id, fmt.Sprintf("%s@%d", om.OrderId, om.OrderUpdateId))
		return
	case om.OrderId == v.lastOrderID && om.OrderUpdateId < v.lastUpdate:
		v.mu.Unlock()
		v.rec.Record("stale_order", v.id, fmt.Sprintf("%s@%d", om.OrderId, om.OrderUpdateId))
		return
	}
	v.lastOrderID = om.OrderId
	v.lastUpdate = om.OrderUpdateId
	fault := v.fault
	v.mu.Unlock()
	go v.execute(om, fault)
}

// instantActionMessage 是 VDA 5050 即时动作报文（适配器出站结构与协议字段）。
type instantActionMessage struct {
	HeaderId         int64          `json:"headerId"`
	Timestamp        string         `json:"timestamp"`
	Version          string         `json:"version"`
	ActionId         string         `json:"actionId"`
	ActionType       string         `json:"actionType"`
	BlockingType     string         `json:"blockingType"`
	ActionParameters map[string]any `json:"actionParameters"`
}

// handleInstantAction 执行即时动作：同 actionId 去重（重复下发不重复计数），
// 动作进入 RUNNING 后完成并回执 FINISHED（物理动作计数一次）。
func (v *VehicleSim) handleInstantAction(payload []byte) {
	var im instantActionMessage
	if err := json.Unmarshal(payload, &im); err != nil {
		v.rec.Record("instant_bad", v.id, err.Error())
		return
	}
	if im.Version != "" && im.Version != v.version {
		v.rec.Record("instant_bad", v.id, "protocol version mismatch: "+im.Version)
		return
	}
	if im.ActionId == "" || im.ActionType == "" {
		v.rec.Record("instant_bad", v.id, "缺少 actionId 或 actionType")
		return
	}
	v.mu.Lock()
	if v.seenActions[im.ActionId] {
		v.mu.Unlock()
		v.rec.Bump("duplicate", v.id)
		v.rec.Record("duplicate", v.id, "action:"+im.ActionId)
		return
	}
	v.seenActions[im.ActionId] = true
	pos := v.lastPos
	fault := v.fault
	v.mu.Unlock()
	go v.executeInstantAction(im, pos, fault)
}

// executeInstantAction 执行即时动作并回执状态；drop_receipt 故障不回执终态。
func (v *VehicleSim) executeInstantAction(im instantActionMessage, pos posMessage, fault string) {
	v.delayStep()
	v.publishState(stateMsg{
		Driving: false, OrderId: "", OrderUpdateId: 0, AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: []actionStateMsg{
			{ActionId: im.ActionId, ActionType: im.ActionType, ActionStatus: "RUNNING"},
		},
	})
	v.delayStep()
	v.rec.Bump("action", v.id)
	v.rec.Record("action", v.id, im.ActionType)
	finalStatus := "FINISHED"
	if fault == faultDropReceipt {
		finalStatus = "RUNNING"
	}
	v.publishState(stateMsg{
		Driving: false, OrderId: "", OrderUpdateId: 0, AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: []actionStateMsg{
			{ActionId: im.ActionId, ActionType: im.ActionType, ActionStatus: finalStatus},
		},
	})
}

// currentNode 返回车辆当前图节点（线程安全读取）。
func (v *VehicleSim) currentNode() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lastNodeID
}

// execute 执行订单：逐节点行驶、逐动作完成并计数，最后回执终态。
// 动作集合 = 节点动作 + 边动作 + 根动作，节点/边动作按报文顺序执行（同一
// actionId 在终点描述与节点重复引用时由上层保证只出现一次）。
func (v *VehicleSim) execute(om orderMessage, fault string) {
	pos := posMessage{X: 1, Y: 1, Theta: 0, MapId: "map-sim"}
	if len(om.Nodes) > 0 {
		pos = om.Nodes[0].position()
	}
	for i, n := range om.Nodes {
		v.delayStep()
		pos = n.position()
		v.mu.Lock()
		v.lastPos = pos
		v.lastNodeID = n.NodeId
		v.mu.Unlock()
		v.publishState(stateMsg{
			OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: true,
			AgvPosition: pos, LastNodeId: n.NodeId, ActionStates: runningStates(n.Actions),
			Velocity: map[string]float64{"vx": 1, "vy": 0, "omega": 0},
			Load:     map[string]any{"loads": []any{}, "loadState": "EMPTY"},
		})
		for _, a := range n.Actions {
			v.executeOrderAction(om, a, pos, fault)
		}
		if i < len(om.Edges) {
			for _, a := range om.Edges[i].Actions {
				v.executeOrderAction(om, a, pos, fault)
			}
		}
	}
	for _, a := range om.Actions {
		v.executeOrderAction(om, a, pos, fault)
	}
	// 终态：全部动作完成、停止行驶；drop_receipt 故障不回执终态。
	if fault != faultDropReceipt {
		v.publishState(stateMsg{
			OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: false,
			AgvPosition: pos, LastNodeId: v.currentNode(), ActionStates: finishedStates(om.Actions),
		})
	}
	switch fault {
	case faultOutOfOrder:
		// 乱序：终态后补发一条旧更新号的迟到状态。
		v.publishState(stateMsg{
			OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId - 1, Driving: false,
			AgvPosition: pos, LastNodeId: v.currentNode(), ActionStates: finishedStates(om.Actions),
		})
		v.rec.Bump("out_of_order", v.id)
	case faultDisconnect:
		// 断网：发布 OFFLINE，短暂后主动断开并重连。
		v.publishConnection("OFFLINE")
		delay := time.Duration(v.rec.RandIntn(50)+20) * time.Millisecond
		time.AfterFunc(delay, func() {
			v.Disconnect()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := v.Connect(ctx); err != nil {
				v.logger.Warn("vehicle reconnect failed", "vehicle", v.id, "reason", err.Error())
			}
		})
	}
}

// executeOrderAction 执行一个订单动作：RUNNING → 物理动作计数 → FINISHED。
func (v *VehicleSim) executeOrderAction(om orderMessage, a actionMessage, pos posMessage, fault string) {
	v.delayStep()
	v.publishState(stateMsg{
		OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: false,
		AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: []actionStateMsg{{ActionId: a.ActionId, ActionType: a.ActionType, ActionStatus: "RUNNING"}},
	})
	v.delayStep()
	v.rec.Bump("action", v.id)
	v.rec.Record("action", v.id, a.ActionType)
	finalStatus := "FINISHED"
	if fault == faultDropReceipt {
		finalStatus = "RUNNING"
	}
	v.publishState(stateMsg{
		OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: false,
		AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: []actionStateMsg{{ActionId: a.ActionId, ActionType: a.ActionType, ActionStatus: finalStatus}},
	})
}

// delayStep 用固定种子产生短时延，保证同种子下步骤节奏可重放。
func (v *VehicleSim) delayStep() {
	time.Sleep(time.Duration(v.rec.RandIntn(15)+5) * time.Millisecond)
}

// runningStates 返回全部动作 RUNNING 进度。
func runningStates(actions []actionMessage) []actionStateMsg {
	out := make([]actionStateMsg, 0, len(actions))
	for _, a := range actions {
		out = append(out, actionStateMsg{ActionId: a.ActionId, ActionType: a.ActionType, ActionStatus: "RUNNING"})
	}
	return out
}

// finishedStates 返回全部动作 FINISHED 进度。
func finishedStates(actions []actionMessage) []actionStateMsg {
	out := make([]actionStateMsg, 0, len(actions))
	for _, a := range actions {
		out = append(out, actionStateMsg{ActionId: a.ActionId, ActionType: a.ActionType, ActionStatus: "FINISHED"})
	}
	return out
}

// publishState 发布状态报文并计数、记录。
func (v *VehicleSim) publishState(s stateMsg) {
	v.mu.Lock()
	v.headerID++
	s.HeaderId = v.headerID
	v.mu.Unlock()
	s.Timestamp = nowString()
	s.Version = v.version
	raw, _ := json.Marshal(s)
	v.publishRaw(v.topicState(), raw)
	v.rec.Bump("state", v.id)
}

// publishConnection 发布连接状态报文。
func (v *VehicleSim) publishConnection(state string) {
	v.mu.Lock()
	v.headerID++
	header := v.headerID
	v.mu.Unlock()
	raw, _ := json.Marshal(connectionMsg{
		HeaderId: header, Timestamp: nowString(), Version: v.version, ConnectionState: state,
	})
	v.publishRaw(v.topicConnection(), raw)
	v.rec.Bump("connection", v.id)
	v.rec.Record("connection", v.id, state)
}

// publishRaw 发布报文并记录消息（duplicate_state 故障重复发布一次）。
func (v *VehicleSim) publishRaw(topic string, payload []byte) {
	v.mu.Lock()
	fault := v.fault
	cl := v.client
	v.mu.Unlock()
	if cl == nil || !cl.IsConnected() {
		return
	}
	cl.Publish(topic, 1, false, payload)
	v.rec.Bump("msg_pub", topic)
	v.rec.Record("msg_pub", topic, string(payload))
	if fault == faultDuplicateState {
		cl.Publish(topic, 1, false, payload)
		v.rec.Bump("msg_pub", topic)
		v.rec.Record("msg_pub", topic, string(payload))
		v.rec.Bump("duplicate", v.id)
		v.rec.Record("duplicate", v.id, "state-repeat:"+topic)
	}
}

// nowString 生成 VDA 5050 时间戳（UTC，毫秒精度）。
func nowString() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// 主题便捷方法。
func (v *VehicleSim) topicOrder() string          { return v.prefix() + "/order/" + v.id }
func (v *VehicleSim) topicState() string          { return v.prefix() + "/state/" + v.id }
func (v *VehicleSim) topicConnection() string     { return v.prefix() + "/connection/" + v.id }
func (v *VehicleSim) topicInstantActions() string { return v.prefix() + "/instantActions/" + v.id }

// validateOrderShapes 按 VDA 5050 订单规则校验报文形状：节点序号从起始序号
// 每步 +2，边序号为其间隔 +1；边必须连接相邻节点（3.0.1 省略端点时按序号关联）。
// 起始序号允许非零（已授权续段/base 从已确认尾序号开始），未释放尾段可被裁剪。
func validateOrderShapes(om orderMessage) error {
	if len(om.Nodes) == 0 {
		return fmt.Errorf("订单 %s 缺少节点", om.OrderId)
	}
	if len(om.Edges) != len(om.Nodes)-1 {
		return fmt.Errorf("订单 %s 边数 %d 与节点数 %d 不匹配", om.OrderId, len(om.Edges), len(om.Nodes))
	}
	start := om.Nodes[0].SequenceId
	for i, n := range om.Nodes {
		if n.SequenceId != start+2*i {
			return fmt.Errorf("订单 %s 节点 %s 序号 %d 应为 %d", om.OrderId, n.NodeId, n.SequenceId, start+2*i)
		}
	}
	for i, e := range om.Edges {
		if e.SequenceId != start+2*i+1 {
			return fmt.Errorf("订单 %s 边 %s 序号 %d 应为 %d", om.OrderId, e.EdgeId, e.SequenceId, start+2*i+1)
		}
		if e.StartNodeId == "" && e.EndNodeId == "" {
			continue // 3.0.1 边按序号关联相邻节点
		}
		if e.StartNodeId != om.Nodes[i].NodeId || e.EndNodeId != om.Nodes[i+1].NodeId {
			return fmt.Errorf("订单 %s 边 %s 未连接相邻节点", om.OrderId, e.EdgeId)
		}
	}
	return nil
}

// buildOrder 构造可发布的订单报文（场景与测试复用）：节点/边序号交错连续。
func buildOrder(orderID string, updateID int, version string, actions ...actionMessage) orderMessage {
	return orderMessage{
		HeaderId: 1, Timestamp: nowString(), Version: version,
		OrderId: orderID, OrderUpdateId: updateID,
		Nodes: []nodeMessage{{
			NodeId: "N1", SequenceId: 0, Released: true,
			NodePosition: &posMessage{X: 1, Y: 1, Theta: 0, MapId: "map-sim"},
		}, {
			NodeId: "N2", SequenceId: 2, Released: true,
			NodePosition: &posMessage{X: 5, Y: 1, Theta: 0, MapId: "map-sim"},
		}},
		Edges: []edgeMessage{{
			EdgeId: "E1", SequenceId: 1, Released: true,
			StartNodeId: "N1", EndNodeId: "N2",
		}},
		Actions: actions,
	}
}

// OrderMessageFor 构造指定版本的单动作订单报文（供测试与场景发布）。
func OrderMessageFor(version, orderID string, updateID int, actionType string) orderMessage {
	return buildOrder(orderID, updateID, version,
		actionMessage{ActionId: "a1", ActionType: actionType, BlockingType: "HARD"})
}
