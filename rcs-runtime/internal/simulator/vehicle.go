package simulator

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"rcs.local/runtime/internal/vda5050/gateway"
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

// nodeStateMsg / edgeStateMsg 是状态报文中的节点与边证据（R02 完成判定输入）。
type nodeStateMsg struct {
	NodeId     string `json:"nodeId"`
	SequenceId int    `json:"sequenceId"`
	Released   bool   `json:"released"`
}

type edgeStateMsg struct {
	EdgeId     string `json:"edgeId"`
	SequenceId int    `json:"sequenceId"`
	Released   bool   `json:"released"`
}

// mapStateMsg 是状态报文 maps[] 的已装载地图声明（R02 订单地图版本校验输入）。
type mapStateMsg struct {
	MapId      string `json:"mapId"`
	MapVersion string `json:"mapVersion"`
}

// stateMsg 是 VDA 5050 状态报文。
type stateMsg struct {
	HeaderId      int              `json:"headerId"`
	Timestamp     string           `json:"timestamp"`
	Version       string           `json:"version"`
	OrderId       string           `json:"orderId"`
	OrderUpdateId int              `json:"orderUpdateId"`
	Driving       bool             `json:"driving"`
	ActionStates  []actionStateMsg `json:"actionStates"`
	AgvPosition   posMessage       `json:"agvPosition"`
	LastNodeId    string           `json:"lastNodeId,omitempty"` // 车辆最后已知图节点（调度位置基线）
	// R02 地图版本证据：车端声明已装载地图与版本（VDA 5050 state.maps）。
	Maps []mapStateMsg `json:"maps,omitempty"`
	// R02：节点/边释放状态与最后到达节点序号——核心据此判定订单是否真的到达终点，
	// 缺省的停车帧只能判 UNKNOWN（这是 23Q0 §2.1 的契约，模拟车必须如实上报）。
	NodeStates         []nodeStateMsg     `json:"nodeStates,omitempty"`
	EdgeStates         []edgeStateMsg     `json:"edgeStates,omitempty"`
	LastNodeSequenceId *int               `json:"lastNodeSequenceId,omitempty"`
	Velocity           map[string]float64 `json:"velocity"`
	Load               map[string]any     `json:"load"`
	OperatingMode      string             `json:"operatingMode"`
	Errors             []any              `json:"errors"`
	Paused             bool               `json:"paused"`
	NewBaseRequest     bool               `json:"newBaseRequest"`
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
// 2.1.0/3.0.1 使用仿真命名空间（3.0.1 加 /v3）；XMover EP 2.0.0 使用车型家族
// 主题 {family}/v2/EP/{serial}/...，即时动作主题为单数 instantAction。
type VehicleSim struct {
	id       string
	version  string
	ns       string
	family   string
	serial   string
	stateQoS byte
	broker   string
	rec      *Recorder
	logger   *slog.Logger

	mu        sync.Mutex
	client    mqtt.Client
	connected bool
	// manualDisconnect 标记主动断开：主动断开不再自动重连，意外掉线才自愈。
	manualDisconnect bool
	// heartbeatStarted 保证心跳协程只启动一次（重连不应叠加心跳）。
	heartbeatStarted bool
	// reconnecting 防止多次掉线并发重连。
	reconnecting bool
	lastOrderID  string
	lastUpdate   int
	headerID     int
	fault        string
	lastPos      posMessage
	lastNodeID   string          // 车辆最后已知图节点（初始为仿真图起点，行驶时更新）
	mapVersion   string          // 车端声明已装载地图版本（空=不上报 maps）
	seenActions  map[string]bool // 已处理即时动作 ID（重复下发不重复执行）
	// 周期状态心跳（真实车辆按固定频率上报状态）与最近一帧快照。
	stateIntervalMs int
	hasHeartbeat    bool
	hbOrderID       string
	hbUpdateID      int
	hbLastSeq       *int
	hbNodeStates    []nodeStateMsg
	hbEdgeStates    []edgeStateMsg
	hbActions       []actionStateMsg
	hbPos           posMessage
	hbNode          string
}

// NewVehicle 构造仿真车辆；初始位置与图节点与仿真器内置默认图一致（N1 起点）。
// 该入口保留 2.1.0/3.0.1 既有签名，EP 车型请使用 NewVehicleWithSpec。
func NewVehicle(id, version, ns, broker string, rec *Recorder, logger *slog.Logger) *VehicleSim {
	return NewVehicleWithSpec(VehicleSpec{ID: id, Version: version, StateQoS: -1},
		ns, broker, rec, logger)
}

// NewVehicleWithSpec 按完整车型规格构造仿真车辆（EP 家族主题、序列号与状态 QoS）。
func NewVehicleWithSpec(spec VehicleSpec, ns, broker string, rec *Recorder, logger *slog.Logger) *VehicleSim {
	family := spec.Family
	if family == "" {
		family = familyFromDeviceID(spec.ID)
	}
	serial := spec.SerialNumber
	if serial == "" {
		serial = spec.ID
	}
	stateQoS := spec.StateQoS
	if stateQoS < 0 {
		stateQoS = int(defaultStateQoS(spec.Version))
	}
	return &VehicleSim{
		id: spec.ID, version: spec.Version, ns: ns, broker: broker,
		family: family, serial: serial, stateQoS: byte(stateQoS),
		rec: rec, logger: logger,
		lastPos:         posMessage{X: 1, Y: 1, Theta: 0, MapId: "map-sim"},
		lastNodeID:      "N1",
		mapVersion:      spec.MapVersion,
		stateIntervalMs: spec.StateIntervalMs,
		seenActions:     make(map[string]bool),
	}
}

// familyFromDeviceID 从设备 ID 推导 EP 车型族：取第二段（LAB-XQE201-01 → XQE，
// LAB-XS1-01 → XS1），即以字母开头、至多带一个更短的型号尾数；无法推导回退 LAB。
func familyFromDeviceID(id string) string {
	segments := strings.Split(id, "-")
	target := id
	if len(segments) >= 2 {
		target = segments[1]
	}
	// 前导字母。
	letters := 0
	for letters < len(target) && target[letters] >= 'A' && target[letters] <= 'Z' {
		letters++
	}
	if letters == 0 {
		return "LAB"
	}
	// XS1 这类“字母+单个型号数字”即为车族；XQE201/XNA151 的长数字是型号，不并入。
	if letters < len(target) && letters+1 == len(target) &&
		target[letters] >= '0' && target[letters] <= '9' {
		return target
	}
	return target[:letters]
}

// defaultStateQoS 返回协议 profile 的 state 投递 QoS：仿真器按 profile 发布，
// 不再固定 QoS 1。未知版本回退 0（标准 profile）。
func defaultStateQoS(version string) byte {
	profileID := ""
	switch version {
	case VersionVDA210:
		profileID = "vda-2.1.0"
	case VersionVDA301:
		profileID = "vda-3.0.1"
	case VersionVDAEP200:
		profileID = "xmover-ep20-candidate"
	}
	catalog, err := gateway.DefaultCatalog()
	if err != nil {
		return 0
	}
	profile, err := catalog.Protocol(profileID)
	if err != nil {
		return 0
	}
	return profile.Delivery.State.QoS
}

// prefix 返回标准版本主题命名空间：3.0.1 增加 /v3。
func (v *VehicleSim) prefix() string {
	if v.version == VersionVDA301 {
		return v.ns + "/v3"
	}
	return v.ns
}

// Topics 返回车辆使用的主题；EP 使用车型家族主题与单数即时动作主题。
func (v *VehicleSim) Topics() map[string]string {
	order, state, connection, instant := v.topicOrder(), v.topicState(),
		v.topicConnection(), v.topicInstantActions()
	return map[string]string{
		"order": order, "state": state, "connection": connection,
		"instantActions": instant, "instantAction": instant,
	}
}

// Connect 连接 MQTT broker（测试环境）；连接后由 onConnect 订阅主题并发布 ONLINE。
//
// 心跳只启动一次：重连会重复调用 Connect，若每次都起一个心跳协程，状态报文会成倍
// 重复，破坏“重复状态”这类按报文条数断言的用例。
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
	v.manualDisconnect = false
	startHeartbeat := !v.heartbeatStarted
	v.heartbeatStarted = true
	interval := time.Duration(v.stateIntervalMs) * time.Millisecond
	v.mu.Unlock()
	tok := cl.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("车辆 %s 连接 MQTT 超时: %s", v.id, v.broker)
	}
	if err := tok.Error(); err != nil {
		return fmt.Errorf("车辆 %s 连接 MQTT 失败: %w", v.id, err)
	}
	// 周期状态心跳：真实车辆按固定频率上报状态，核心的定位新鲜度与订单证据
	// 都依赖持续状态；间隔 0 表示关闭（由 RCS_SIM_STATE_INTERVAL_MS 控制）。
	if startHeartbeat {
		go v.heartbeat(interval)
	}
	return nil
}

// Disconnect 主动断开（断网故障与关闭场景使用）；主动断开不触发自动重连。
func (v *VehicleSim) Disconnect() {
	v.mu.Lock()
	cl := v.client
	v.connected = false
	v.manualDisconnect = true
	v.mu.Unlock()
	if cl != nil && cl.IsConnected() {
		cl.Disconnect(50)
	}
}

// onConnect 连接建立后异步完成订阅与上线宣告。
func (v *VehicleSim) onConnect(cl mqtt.Client) {
	go v.subscribeAndAnnounce(cl)
}

// subscribeAndAnnounce 订阅订单与即时动作主题，成功后才宣告 ONLINE 并发布初始状态。
//
// 订阅失败必须显式记录并重试：SUBSCRIBE 令牌超时或报错时把车辆标记为“已连接但未
// 订阅”，后续订单永远收不到，用例只剩空证据（#32 之后 TestFourVehicleConcurrentScenarios
// /XQE201CE 的丢回执/重复状态/乱序三个子场景就是这样全部超时的）。
func (v *VehicleSim) subscribeAndAnnounce(cl mqtt.Client) {
	topics := map[string]byte{
		v.topicOrder():          1,
		v.topicInstantActions(): 1,
	}
	var lastErr error
	for attempt := 0; attempt < 10 && cl.IsConnected(); attempt++ {
		tok := cl.SubscribeMultiple(topics, nil)
		if tok.WaitTimeout(5*time.Second) && tok.Error() == nil {
			lastErr = nil
			break
		}
		if err := tok.Error(); err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("订阅超时")
		}
		v.logger.Warn("vehicle subscribe failed", "vehicle", v.id, "attempt", attempt+1,
			"reason", lastErr.Error())
		time.Sleep(200 * time.Millisecond)
	}
	if lastErr != nil {
		v.rec.Record("connection", v.id, "SUBSCRIBE_FAILED:"+lastErr.Error())
		v.logger.Error("vehicle subscribe failed，车辆视为未上线", "vehicle", v.id,
			"reason", lastErr.Error())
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

// onConnectionLost 记录连接丢失；非主动断开时自动重连，避免车辆永久失联。
func (v *VehicleSim) onConnectionLost(_ mqtt.Client, err error) {
	v.mu.Lock()
	v.connected = false
	reconnect := !v.manualDisconnect
	v.mu.Unlock()
	v.rec.Record("connection", v.id, "OFFLINE:"+err.Error())
	if reconnect {
		v.logger.Warn("vehicle connection lost, reconnecting", "vehicle", v.id,
			"reason", err.Error())
		go v.reconnect()
	}
}

// reconnect 以退避重试重连（订阅在 onConnect 内完成）；上限 5 次后记录失败证据。
func (v *VehicleSim) reconnect() {
	v.mu.Lock()
	if v.reconnecting {
		v.mu.Unlock()
		return
	}
	v.reconnecting = true
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		v.reconnecting = false
		v.mu.Unlock()
	}()
	for attempt := 0; attempt < 5; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := v.Connect(ctx)
		cancel()
		if err == nil {
			return
		}
		v.logger.Warn("vehicle reconnect failed", "vehicle", v.id, "attempt", attempt+1,
			"reason", err.Error())
		time.Sleep(time.Duration(200*(attempt+1)) * time.Millisecond)
	}
	v.rec.Record("connection", v.id, "RECONNECT_FAILED")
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
	case om.OrderId == v.lastOrderID && om.OrderUpdateId < v.lastUpdate:
		// 旧更新号先于等值判断：乱序旧帧只记 stale_order，不得计为 duplicate。
		v.mu.Unlock()
		v.rec.Record("stale_order", v.id, fmt.Sprintf("%s@%d", om.OrderId, om.OrderUpdateId))
		return
	case om.OrderId == v.lastOrderID && om.OrderUpdateId == v.lastUpdate:
		// 重复消息：同订单同更新号，不重复执行。
		v.mu.Unlock()
		v.rec.Bump("duplicate", v.id)
		v.rec.Record("duplicate", v.id, fmt.Sprintf("%s@%d", om.OrderId, om.OrderUpdateId))
		return
	}
	v.lastOrderID = om.OrderId
	v.lastUpdate = om.OrderUpdateId
	fault := v.fault
	v.mu.Unlock()
	go v.execute(om, fault)
}

// actionParameters 兼容标准对象参数与 EP 数组 [{key,value}] 参数。
type actionParameters map[string]any

// UnmarshalJSON 解析两种参数形态：对象直接展开，数组按 key/value 归并。
func (p *actionParameters) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*p = actionParameters{}
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err == nil {
		*p = actionParameters(obj)
		return nil
	}
	var items []struct {
		Key   string `json:"key"`
		Value any    `json:"value"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		return fmt.Errorf("动作参数必须是对象或 [{key,value}] 数组: %w", err)
	}
	out := make(actionParameters, len(items))
	for _, item := range items {
		if item.Key == "" {
			return fmt.Errorf("动作参数数组项缺少 key")
		}
		out[item.Key] = item.Value
	}
	*p = out
	return nil
}

// instantActionFrame 是即时动作报文中的单个动作（标准 actions[] 或旧扁平字段）。
type instantActionFrame struct {
	ActionId         string           `json:"actionId"`
	ActionType       string           `json:"actionType"`
	BlockingType     string           `json:"blockingType"`
	ActionParameters actionParameters `json:"actionParameters"`
}

// instantActionMessage 是 VDA 5050 即时动作报文：同时兼容网关标准 actions[]
// 与既有仿真器扁平字段（actionId/actionType 位于根）。
type instantActionMessage struct {
	HeaderId         int64                `json:"headerId"`
	Timestamp        string               `json:"timestamp"`
	Version          string               `json:"version"`
	RelatedOrderId   string               `json:"relatedOrderId"`
	Actions          []instantActionFrame `json:"actions"`
	ActionId         string               `json:"actionId"`
	ActionType       string               `json:"actionType"`
	BlockingType     string               `json:"blockingType"`
	ActionParameters actionParameters     `json:"actionParameters"`
}

// frames 返回待执行动作列表：优先标准 actions[]，缺失时回退扁平字段。
func (m instantActionMessage) frames() []instantActionFrame {
	if len(m.Actions) > 0 {
		return m.Actions
	}
	return []instantActionFrame{{
		ActionId: m.ActionId, ActionType: m.ActionType,
		BlockingType: m.BlockingType, ActionParameters: m.ActionParameters,
	}}
}

// instantVersionCompatible 判断入站版本是否可被本仿真版本接受：空版本放行，
// 同主版本兼容（2.0.0 帧可进 2.1.0 仿真），跨主版本拒绝，不做强等值。
func instantVersionCompatible(inbound, sim string) bool {
	if inbound == "" || sim == "" || inbound == sim {
		return true
	}
	return strings.SplitN(inbound, ".", 2)[0] == strings.SplitN(sim, ".", 2)[0]
}

// handleInstantAction 执行即时动作：同 actionId 去重（重复下发不重复计数），
// 动作进入 RUNNING 后完成并回执 FINISHED（物理动作计数一次）。
func (v *VehicleSim) handleInstantAction(payload []byte) {
	var im instantActionMessage
	if err := json.Unmarshal(payload, &im); err != nil {
		v.rec.Record("instant_bad", v.id, err.Error())
		return
	}
	if !instantVersionCompatible(im.Version, v.version) {
		v.rec.Record("instant_bad", v.id, "protocol version mismatch: "+im.Version)
		return
	}
	frames := im.frames()
	if len(frames) == 0 {
		v.rec.Record("instant_bad", v.id, "缺少动作")
		return
	}
	for _, frame := range frames {
		if frame.ActionId == "" || frame.ActionType == "" {
			v.rec.Record("instant_bad", v.id, "缺少 actionId 或 actionType")
			return
		}
	}
	v.mu.Lock()
	fresh := make([]instantActionFrame, 0, len(frames))
	for _, frame := range frames {
		if v.seenActions[frame.ActionId] {
			v.rec.Bump("duplicate", v.id)
			v.rec.Record("duplicate", v.id, "action:"+frame.ActionId)
			continue
		}
		v.seenActions[frame.ActionId] = true
		fresh = append(fresh, frame)
	}
	pos := v.lastPos
	fault := v.fault
	v.mu.Unlock()
	if len(fresh) == 0 {
		return
	}
	go v.executeInstantActions(fresh, pos, fault)
}

// executeInstantActions 执行一批即时动作并回执状态；drop_receipt 故障不回执终态。
func (v *VehicleSim) executeInstantActions(frames []instantActionFrame, pos posMessage, fault string) {
	v.delayStep()
	running := make([]actionStateMsg, 0, len(frames))
	for _, frame := range frames {
		running = append(running, actionStateMsg{
			ActionId: frame.ActionId, ActionType: frame.ActionType, ActionStatus: "RUNNING",
		})
	}
	v.publishState(stateMsg{
		Driving: false, OrderId: "", OrderUpdateId: 0, AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: running,
	})
	v.delayStep()
	finished := make([]actionStateMsg, 0, len(frames))
	finalStatus := "FINISHED"
	if fault == faultDropReceipt {
		finalStatus = "RUNNING"
	}
	for _, frame := range frames {
		v.rec.Bump("action", v.id)
		v.rec.Record("action", v.id, frame.ActionType)
		finished = append(finished, actionStateMsg{
			ActionId: frame.ActionId, ActionType: frame.ActionType, ActionStatus: finalStatus,
		})
	}
	v.publishState(stateMsg{
		Driving: false, OrderId: "", OrderUpdateId: 0, AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: finished,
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
		nodeStates, edgeStates, lastSeq := progressStates(om, i)
		v.publishState(stateMsg{
			OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: true,
			AgvPosition: pos, LastNodeId: n.NodeId, ActionStates: runningStates(n.Actions),
			NodeStates: nodeStates, EdgeStates: edgeStates, LastNodeSequenceId: lastSeq,
			Velocity: map[string]float64{"vx": 1, "vy": 0, "omega": 0},
			Load:     map[string]any{"loads": []any{}, "loadState": "EMPTY"},
		})
		for _, a := range n.Actions {
			v.executeOrderAction(om, a, pos, fault, i)
		}
		if i < len(om.Edges) {
			for _, a := range om.Edges[i].Actions {
				v.executeOrderAction(om, a, pos, fault, i)
			}
		}
	}
	for _, a := range om.Actions {
		v.executeOrderAction(om, a, pos, fault, len(om.Nodes)-1)
	}
	// 终态：全部动作完成、停止行驶；drop_receipt 故障不回执终态。
	if fault != faultDropReceipt {
		nodeStates, edgeStates, lastSeq := progressStates(om, len(om.Nodes)-1)
		v.publishState(stateMsg{
			OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: false,
			AgvPosition: pos, LastNodeId: v.currentNode(), ActionStates: finishedStates(om.Actions),
			NodeStates: nodeStates, EdgeStates: edgeStates, LastNodeSequenceId: lastSeq,
		})
	}
	switch fault {
	case faultOutOfOrder:
		// 乱序：终态后补发一条旧更新号的迟到状态。
		nodeStates, edgeStates, lastSeq := progressStates(om, len(om.Nodes)-1)
		v.publishState(stateMsg{
			OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId - 1, Driving: false,
			AgvPosition: pos, LastNodeId: v.currentNode(), ActionStates: finishedStates(om.Actions),
			NodeStates: nodeStates, EdgeStates: edgeStates, LastNodeSequenceId: lastSeq,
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
func (v *VehicleSim) executeOrderAction(om orderMessage, a actionMessage, pos posMessage,
	fault string, upTo int) {
	v.delayStep()
	nodeStates, edgeStates, lastSeq := progressStates(om, upTo)
	v.publishState(stateMsg{
		OrderId: om.OrderId, OrderUpdateId: om.OrderUpdateId, Driving: false,
		AgvPosition: pos, LastNodeId: v.currentNode(),
		ActionStates: []actionStateMsg{{ActionId: a.ActionId, ActionType: a.ActionType, ActionStatus: "RUNNING"}},
		NodeStates:   nodeStates, EdgeStates: edgeStates, LastNodeSequenceId: lastSeq,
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
		NodeStates:   nodeStates, EdgeStates: edgeStates, LastNodeSequenceId: lastSeq,
	})
}

// progressStates 按已到达节点构造节点/边释放证据与最后到达节点序号（R02）：
// 节点 0..upTo 视为已到达并释放，边 0..upTo-1 视为已走完并释放。
func progressStates(om orderMessage, upTo int) ([]nodeStateMsg, []edgeStateMsg, *int) {
	nodes := make([]nodeStateMsg, 0, upTo+1)
	for i := 0; i <= upTo && i < len(om.Nodes); i++ {
		nodes = append(nodes, nodeStateMsg{
			NodeId: om.Nodes[i].NodeId, SequenceId: om.Nodes[i].SequenceId, Released: true,
		})
	}
	edges := make([]edgeStateMsg, 0, upTo)
	for i := 0; i < upTo && i < len(om.Edges); i++ {
		edges = append(edges, edgeStateMsg{
			EdgeId: om.Edges[i].EdgeId, SequenceId: om.Edges[i].SequenceId, Released: true,
		})
	}
	if len(nodes) == 0 {
		return nil, nil, nil
	}
	seq := nodes[len(nodes)-1].SequenceId
	return nodes, edges, &seq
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
	// R02：声明已装载地图版本；帧内未带位姿时沿用最近位置的地图标识。
	if v.mapVersion != "" {
		mapID := s.AgvPosition.MapId
		if mapID == "" {
			mapID = v.lastPos.MapId
		}
		s.Maps = []mapStateMsg{{MapId: mapID, MapVersion: v.mapVersion}}
	}
	// 记住最近一帧，供周期心跳复用（真实车辆会按固定频率上报状态，核心定位
	// 新鲜度依赖它；心跳保留最近订单标识，不覆盖订单完成证据）。
	v.hbOrderID, v.hbUpdateID = s.OrderId, s.OrderUpdateId
	v.hbLastSeq = s.LastNodeSequenceId
	v.hbNodeStates = append([]nodeStateMsg(nil), s.NodeStates...)
	v.hbEdgeStates = append([]edgeStateMsg(nil), s.EdgeStates...)
	v.hbActions = append([]actionStateMsg(nil), s.ActionStates...)
	v.hbPos, v.hbNode = s.AgvPosition, s.LastNodeId
	v.hasHeartbeat = true
	v.mu.Unlock()
	s.Timestamp = nowString()
	s.Version = v.version
	raw, _ := json.Marshal(s)
	v.publishRaw(v.topicState(), raw)
	v.rec.Bump("state", v.id)
}

// heartbeat 周期发布最近一帧状态（位姿与订单标识保持上一帧），使核心的
// “车辆可信位姿”在空闲期也保持新鲜；未连接或尚无状态帧时跳过。
func (v *VehicleSim) heartbeat(interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		v.mu.Lock()
		if !v.connected || !v.hasHeartbeat {
			v.mu.Unlock()
			continue
		}
		frame := stateMsg{
			OrderId: v.hbOrderID, OrderUpdateId: v.hbUpdateID, Driving: false,
			AgvPosition: v.hbPos, LastNodeId: v.hbNode, ActionStates: v.hbActions,
			NodeStates: v.hbNodeStates, EdgeStates: v.hbEdgeStates,
			LastNodeSequenceId: v.hbLastSeq,
		}
		v.mu.Unlock()
		v.publishState(frame)
	}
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
	v.publishRawQoS(v.topicConnection(), raw, 1)
	v.rec.Bump("connection", v.id)
	v.rec.Record("connection", v.id, state)
}

// publishRaw 按 profile 状态 QoS 发布报文（duplicate_state 故障重复发布一次）。
func (v *VehicleSim) publishRaw(topic string, payload []byte) {
	v.publishRawQoS(topic, payload, v.stateQoS)
}

// publishRawQoS 按指定 QoS 发布报文并记录消息。
func (v *VehicleSim) publishRawQoS(topic string, payload []byte, qos byte) {
	v.mu.Lock()
	fault := v.fault
	cl := v.client
	v.mu.Unlock()
	if cl == nil || !cl.IsConnected() {
		return
	}
	cl.Publish(topic, qos, false, payload)
	v.rec.Bump("msg_pub", topic)
	v.rec.Record("msg_pub", topic, string(payload))
	if fault == faultDuplicateState {
		cl.Publish(topic, qos, false, payload)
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
// topicOrder/topicState/... 返回各通道主题：EP 使用车型家族主题与单数即时动作。
func (v *VehicleSim) topicOrder() string {
	if v.version == VersionVDAEP200 {
		return v.family + "/v2/EP/" + v.serial + "/order"
	}
	return v.prefix() + "/order/" + v.id
}

func (v *VehicleSim) topicState() string {
	if v.version == VersionVDAEP200 {
		return v.family + "/v2/EP/" + v.serial + "/state"
	}
	return v.prefix() + "/state/" + v.id
}

func (v *VehicleSim) topicConnection() string {
	if v.version == VersionVDAEP200 {
		return v.family + "/v2/EP/" + v.serial + "/connection"
	}
	return v.prefix() + "/connection/" + v.id
}

func (v *VehicleSim) topicInstantActions() string {
	if v.version == VersionVDAEP200 {
		return v.family + "/v2/EP/" + v.serial + "/instantAction"
	}
	return v.prefix() + "/instantActions/" + v.id
}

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
