package vda5050

// RobotAdapter gRPC 服务与 MQTT 协议适配（D11）：订阅车辆 state/connection
// 主题维护归一化快照，发布 order/instantActions 报文下发命令，按协议证据
// 提供执行查询。会话登记与核心对账（StartDeviceSession/ReportDeviceState）
// 在 D13 接通；站点隔离与调用身份由 D17 强化。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
)

// orderTrack 记录适配器最近一次成功下发的订单图尾段，用于续单校验
// （VDA 5050 3.0.1 订单规则：续单首节点衔接前一已释放段末节点、序号连续）。
type orderTrack struct {
	has        bool
	orderID    string
	update     int
	tailSeq    int
	lastNodeID string
}

// deviceState 是适配器维护的车辆现场状态（按报文顺序合并，旧报文不推进）。
type deviceState struct {
	mu                sync.Mutex
	cfg               *VehicleConfig
	staleAfter        time.Duration // 位姿与状态新鲜度阈值（Service 配置）
	online            bool
	generation        uint64    // 连接代次：每次 ONLINE 递增（重连恢复基线）
	lastHeaderID      int       // 状态报文序号（单调递增校验）
	lastStateMsgAt    time.Time // 最近接受状态报文声明的可信时间（单调校验）
	lastOrderID       string
	lastOrderUpdateID int
	actionStates      map[string]string // actionId → VDA actionStatus
	driving           bool
	mode              rcsv1.DeviceSnapshot_OperatingMode
	soc               *float64
	load              *rcsv1.ObservedLoad
	pose              *rcsv1.Pose
	poseAt            time.Time // 最近一次有效定位更新的接收时间（心跳不刷新）
	faults            []*rcsv1.Issue
	currentMapID      string                 // 车辆最新状态声明的地图
	pendingMap        *rcsv1.PrepareRobotMap // 待装载地图（D11 简化：状态核对）
	snapshotSeq       uint64
	lastStateAt       time.Time
	sentOrder         orderTrack // 最近成功发布的订单图尾段（续单依据）
}

// commandRef 是已发送命令的协议关联（稳定命令 ID → 协议引用）。
type commandRef struct {
	commandID string
	deviceID  string // 命令归属设备（执行证据上报按设备分流）
	attemptNo uint32
	kind      string // order / action / map
	protocol  *rcsv1.ProtocolCommandRef
	sentAt    time.Time
	expiresAt *time.Time
}

// Service 是 rcs-vda5050 的 RobotAdapter gRPC 实现。
type Service struct {
	rcsv1.UnimplementedRobotAdapterServer
	siteID     string
	ns         string
	staleAfter time.Duration
	devices    map[string]*deviceState
	commands   sync.Map // commandId → *commandRef
	client     mqtt.Client
	logger     *slog.Logger
	mu         sync.Mutex // 出站报文序号
	header     int
}

// NewService 构造适配器服务；MQTT 连接由 Start 建立。
func NewService(cfg Config, logger *slog.Logger) *Service {
	s := &Service{
		siteID:     cfg.SiteID,
		ns:         cfg.Namespace,
		staleAfter: time.Duration(cfg.StaleAfter) * time.Second,
		devices:    make(map[string]*deviceState, len(cfg.Vehicles)),
		logger:     logger,
	}
	for i := range cfg.Vehicles {
		v := cfg.Vehicles[i]
		if len(v.Actions) == 0 {
			v.Actions = defaultActions(v.Protocol)
		}
		s.devices[v.ID] = &deviceState{
			cfg:          &v,
			staleAfter:   time.Duration(cfg.StaleAfter) * time.Second,
			actionStates: make(map[string]string),
			mode:         rcsv1.DeviceSnapshot_OPERATING_MODE_UNSPECIFIED,
		}
	}
	return s
}

// Start 连接 MQTT broker 并订阅全部设备的 state/connection 主题。
func (s *Service) Start(ctx context.Context, broker string) error {
	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID("rcs-vda5050-" + s.siteID).
		SetConnectTimeout(5 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetAutoReconnect(true)
	opts.SetDefaultPublishHandler(s.handleMessage)
	opts.SetOnConnectHandler(func(cl mqtt.Client) {
		subs := make(map[string]byte)
		for _, d := range s.devices {
			topics := topics(s.ns, d.cfg.Protocol, d.cfg.ID)
			subs[topics["state"]] = 1
			subs[topics["connection"]] = 1
		}
		if tok := cl.SubscribeMultiple(subs, nil); !tok.WaitTimeout(5 * time.Second) {
			s.logger.Warn("subscribe failed", "error", tok.Error())
			return
		}
		s.logger.Info("vda5050 subscribed", "broker", broker, "vehicles", len(s.devices))
	})
	cl := mqtt.NewClient(opts)
	s.client = cl
	tok := cl.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("连接 MQTT %s 超时", broker)
	}
	if err := tok.Error(); err != nil {
		return fmt.Errorf("连接 MQTT %s 失败: %w", broker, err)
	}
	return nil
}

// Stop 断开 MQTT 连接。
func (s *Service) Stop() {
	if s.client != nil && s.client.IsConnected() {
		s.client.Disconnect(50)
	}
}

// handleMessage 按主题路由状态与连接报文。
func (s *Service) handleMessage(_ mqtt.Client, msg mqtt.Message) {
	deviceID := deviceFromTopic(msg.Topic())
	d := s.devices[deviceID]
	if d == nil {
		return
	}
	switch {
	case strings.HasSuffix(msg.Topic(), topicState+deviceID):
		s.handleState(d, msg.Payload())
	case strings.HasSuffix(msg.Topic(), topicConnection+deviceID):
		s.handleConnection(d, msg.Payload())
	}
}

// handleState 解析状态报文并应用（非预期版本与旧报文被拒绝）。
func (s *Service) handleState(d *deviceState, payload []byte) {
	st, err := parseState(payload)
	if err != nil {
		s.logger.Warn("state parse", "device", d.cfg.ID, "error", err)
		return
	}
	now := time.Now()
	accepted := applyState(d, st, now)
	if !accepted {
		s.logger.Warn("state rejected", "device", d.cfg.ID,
			"version", st.Version, "headerId", st.HeaderId, "orderUpdateId", st.OrderUpdateId)
	}
	// 地图装载核验：车辆状态声明的地图与待装载地图一致视为装载完成。
	d.mu.Lock()
	if d.pendingMap != nil && st.AgvPosition.MapId == d.pendingMap.GetMapId() {
		d.pendingMap = nil // 装载确认，后续 QueryExecution 按命令表返回 SUCCEEDED
	}
	d.mu.Unlock()
}

// handleConnection 应用连接报文（ONLINE 递增代次，OFFLINE 置离线模式）。
func (s *Service) handleConnection(d *deviceState, payload []byte) {
	c, err := parseConnection(payload)
	if err != nil {
		s.logger.Warn("connection parse", "device", d.cfg.ID, "error", err)
		return
	}
	applyConnection(d, c, time.Now())
}

// deviceFromTopic 从订阅主题提取设备 ID（主题最后一段）。
func deviceFromTopic(topic string) string {
	parts := strings.Split(topic, "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

// checkSite 校验请求站点归属与调用方角色（Q04 方法级角色矩阵：
// RobotAdapter 命令/查询仅允许 core 角色调用；明文无证书放行兼容）。
func (s *Service) checkSite(ctx context.Context, reqCtx *rcsv1.RequestContext,
	allowedRoles ...string) error {
	if reqCtx == nil || reqCtx.GetSiteId() != s.siteID {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return platform.CheckPeerRole(ctx, allowedRoles...)
}

// device 返回设备状态；未配置返回 nil。
func (s *Service) device(deviceID string) *deviceState {
	return s.devices[deviceID]
}

// GetCapabilities 返回设备能力矩阵（动作、参数 Schema、查询与去重能力、地图版本）。
func (s *Service) GetCapabilities(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceCapabilities, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core"); err != nil {
		return nil, err
	}
	d := s.device(req.GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	d.mu.Lock()
	cfg := d.cfg
	d.mu.Unlock()
	actions := make([]*rcsv1.SupportedAction, 0, len(cfg.Actions))
	for _, a := range cfg.Actions {
		actions = append(actions, &rcsv1.SupportedAction{
			ActionType: a.ActionType, ParameterSchemaId: a.ParameterSchema,
			CanQueryResult: a.CanQueryResult, CanDeduplicate: a.CanDeduplicate,
		})
	}
	return &rcsv1.DeviceCapabilities{
		DeviceId: cfg.ID, ProfileRevision: cfg.Model, ProtocolVersion: cfg.Protocol,
		Actions: actions, MapRevisions: cfg.MapRevisions,
	}, nil
}

// GetDeviceState 返回最新归一化快照；长期无反馈标记离线。
func (s *Service) GetDeviceState(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceSnapshot, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core"); err != nil {
		return nil, err
	}
	d := s.device(req.GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	snap := buildSnapshot(d)
	// 无近期可信反馈（超过阈值）标记离线；从未上报保持初始状态。
	d.mu.Lock()
	stale := !d.lastStateAt.IsZero() && time.Since(d.lastStateAt) > s.staleAfter
	d.mu.Unlock()
	if stale {
		snap.Mode = rcsv1.DeviceSnapshot_OFFLINE
	}
	return snap, nil
}

// SendCommand 下发命令：订单、即时动作或地图准备。
// 只接受机器人载荷；校验能力、发送期限；同 commandId 重试复用稳定协议引用。
//
// D11-2 协议层接入点（尚未接线，避免与执行闭环任务冲突）：
// internal/vda5050/gateway 已提供按站点/车型隔离的三套协议配置、XMover EP
// 订单编译（base/horizon、续段、未释放尾段裁剪）、取消与状态归一化。
// 后续接入时应在 CheckCommandPermit 通过后调用 gateway.Compiler 编码并发布，
// 本函数现有的 buildOrderMessage/publishAction 仍是当前可运行路径，
// 禁止在适配器层再拼接原始报文字符串。
func (s *Service) SendCommand(ctx context.Context, req *rcsv1.SendCommandRequest) (*rcsv1.SendCommandReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core"); err != nil {
		return nil, err
	}
	d := s.device(req.GetTarget().GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	if req.GetCommandId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 commandId")
	}
	// 只接受机器人载荷（RobotAdapter 仅 robot payload）。
	if req.GetPeripheralAction() != nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: RobotAdapter 只接受机器人载荷")
	}
	// 发送期限：已过期拒绝外发（08契约 §2 SendCommand）。
	if req.GetExpiresAt() != nil && req.GetExpiresAt().AsTime().Before(time.Now()) {
		return nil, status.Error(codes.FailedPrecondition,
			"COMMAND_EXPIRED: 命令已超过 expiresAt，拒绝外发")
	}

	// 稳定命令 ID：同 commandId 重发复用既有协议引用，仅递增尝试号。
	var ref *commandRef
	if v, ok := s.commands.Load(req.GetCommandId()); ok {
		ref = v.(*commandRef)
	} else {
		ref = &commandRef{commandID: req.GetCommandId(), deviceID: d.cfg.ID, kind: commandKind(req)}
		ref.protocol = s.buildProtocolRef(d, ref.kind, req)
		s.commands.Store(req.GetCommandId(), ref)
	}
	if ref.deviceID == "" {
		ref.deviceID = d.cfg.ID
	}
	ref.attemptNo = req.GetAttemptNo()
	ref.sentAt = time.Now()
	if req.GetExpiresAt() != nil {
		t := req.GetExpiresAt().AsTime()
		ref.expiresAt = &t
	}

	switch ref.kind {
	case "order":
		if err := s.publishOrder(d, req); err != nil {
			if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown {
				return nil, err
			}
			return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 订单下发失败: %v", err)
		}
	case "action":
		if err := s.publishAction(d, req); err != nil {
			return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 即时动作下发失败: %v", err)
		}
	case "map":
		// 地图准备：登记待装载地图，装载状态经车辆状态核验（D11 简化协议）。
		d.mu.Lock()
		d.pendingMap = req.GetPrepareRobotMap()
		d.mu.Unlock()
	}
	return &rcsv1.SendCommandReply{
		CommandId:   req.GetCommandId(),
		AttemptNo:   req.GetAttemptNo(),
		Disposition: rcsv1.SendCommandReply_ATTEMPTED,
		ProtocolRef: ref.protocol,
	}, nil
}

// commandKind 识别命令载荷类型。
func commandKind(req *rcsv1.SendCommandRequest) string {
	switch {
	case req.GetRobotOrder() != nil:
		return "order"
	case req.GetRobotAction() != nil:
		return "action"
	case req.GetPrepareRobotMap() != nil:
		return "map"
	default:
		return "order"
	}
}

// buildProtocolRef 建立命令的协议关联（稳定映射：orderId=robotOrderKey，
// actionId=commandId，map 用地图版本标识）。
func (s *Service) buildProtocolRef(d *deviceState, kind string, req *rcsv1.SendCommandRequest) *rcsv1.ProtocolCommandRef {
	ref := &rcsv1.ProtocolCommandRef{ProtocolVersion: d.cfg.Protocol}
	switch kind {
	case "order":
		ref.OrderId = req.GetRobotOrder().GetRobotOrderKey()
		ref.OrderUpdateId = protoUint32(req.GetRobotOrder().GetUpdateIndex())
	case "action":
		ref.ActionId = req.GetCommandId() // 即时动作以命令 ID 为稳定 actionId
	case "map":
		ref.ActionId = req.GetPrepareRobotMap().GetMapId()
	}
	return ref
}

// publishOrder 构造并发布 VDA 订单报文（2.1.0/3.0.1 共用结构）。
// 发布前严格校验订单图与序号：节点/边序号交错连续（node 0 → edge 1 → node 2）；
// 续单（updateIndex > 0）必须衔接前一已发布订单的末节点且序号连续。
func (s *Service) publishOrder(d *deviceState, req *rcsv1.SendCommandRequest) error {
	d.mu.Lock()
	prev := d.sentOrder
	protocol := d.cfg.Protocol
	d.mu.Unlock()
	om, track, err := buildOrderMessage(req.GetRobotOrder(), prev, s.nextHeader(), nowString(), protocol)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: %v", err)
	}
	if err := s.publishJSON(topics(s.ns, protocol, d.cfg.ID)["order"], om); err != nil {
		return status.Errorf(codes.Internal, "INTERNAL_ERROR: 订单下发失败: %v", err)
	}
	d.mu.Lock()
	d.sentOrder = track
	d.mu.Unlock()
	return nil
}

// buildOrderMessage 按 VDA 5050 订单规则生成报文并返回新的尾段跟踪。
//
// 订单图校验：至少一个节点、节点/边标识唯一非空、边数 = 节点数 - 1 且
// 边 i 连接节点 i 与节点 i+1（未授权/跨节点边拒绝）；基础订单（updateIndex=0）
// 序号 node 0 → edge 1 → node 2 ... 全部已释放；续单（updateIndex>0）必须与
// 上一订单同 ID、更新号连续、首节点为上一末节点（锚点未释放），新增节点/边
// 序号从原尾段连续递增并标记已释放。
func buildOrderMessage(order *rcsv1.RobotOrder, prev orderTrack, header int, ts, version string) (*orderMessage, orderTrack, error) {
	key := order.GetRobotOrderKey()
	if key == "" {
		return nil, orderTrack{}, fmt.Errorf("缺少 robotOrderKey")
	}
	nodes := order.GetNodes()
	edges := order.GetEdges()
	if len(nodes) == 0 {
		return nil, orderTrack{}, fmt.Errorf("订单缺少节点")
	}
	if len(edges) != len(nodes)-1 {
		return nil, orderTrack{}, fmt.Errorf("订单边数 %d 与节点数 %d 不匹配", len(edges), len(nodes))
	}
	seenNodes := make(map[string]bool, len(nodes))
	for i, n := range nodes {
		id := n.GetNodeId()
		if id == "" {
			return nil, orderTrack{}, fmt.Errorf("节点 %d 缺少 nodeId", i)
		}
		if seenNodes[id] {
			return nil, orderTrack{}, fmt.Errorf("节点 %q 重复", id)
		}
		seenNodes[id] = true
	}
	seenEdges := make(map[string]bool, len(edges))
	for i, e := range edges {
		id := e.GetEdgeId()
		if id == "" {
			return nil, orderTrack{}, fmt.Errorf("边 %d 缺少 edgeId", i)
		}
		if seenEdges[id] {
			return nil, orderTrack{}, fmt.Errorf("边 %q 重复", id)
		}
		seenEdges[id] = true
		// 边必须连接相邻节点（订单图连续且边属于订单内节点）。
		if e.GetStartNodeId() != nodes[i].GetNodeId() || e.GetEndNodeId() != nodes[i+1].GetNodeId() {
			return nil, orderTrack{}, fmt.Errorf("边 %q 必须连接节点 %q 与 %q",
				id, nodes[i].GetNodeId(), nodes[i+1].GetNodeId())
		}
	}

	update := int(order.GetUpdateIndex())
	baseSeq := 0
	releaseFrom := 0
	if update > 0 {
		// 续单：必须同订单 ID、更新号连续，首节点衔接上一已释放段末节点。
		if !prev.has || prev.orderID != key {
			return nil, orderTrack{}, fmt.Errorf("续单 %q 缺少同订单前序报文", key)
		}
		if update != prev.update+1 {
			return nil, orderTrack{}, fmt.Errorf("续单更新号 %d 必须为 %d", update, prev.update+1)
		}
		if nodes[0].GetNodeId() != prev.lastNodeID {
			return nil, orderTrack{}, fmt.Errorf("续单首节点 %q 必须衔接上一末节点 %q",
				nodes[0].GetNodeId(), prev.lastNodeID)
		}
		// 锚点沿用原序号且不重复标记释放，后续新增边/节点序号连续递增。
		baseSeq = prev.tailSeq
		releaseFrom = 1
	}

	om := &orderMessage{
		HeaderId: header, Timestamp: ts, Version: version,
		OrderId: key, OrderUpdateId: update,
		Actions: []actionMsg{},
	}
	nextSeq := baseSeq
	for i, n := range nodes {
		seq := nextSeq
		if i == 0 && update > 0 {
			seq = prev.tailSeq // 锚点：沿用上一末节点序号
		} else if i > 0 {
			nextSeq += 2 // 节点前有一条边（占 +1），故节点间步进 2
			seq = nextSeq
		}
		released := i >= releaseFrom
		om.Nodes = append(om.Nodes, orderNode{
			NodeId: n.GetNodeId(), SequenceId: seq, Released: released,
			Position: pos{X: n.GetPose().GetXM(), Y: n.GetPose().GetYM(),
				Theta: n.GetPose().GetHeadingRad(), MapId: n.GetPose().GetMapId()},
		})
	}
	edgeSeq := baseSeq
	for i, e := range edges {
		if update > 0 {
			edgeSeq = prev.tailSeq + 1 + 2*i
		} else {
			edgeSeq = 1 + 2*i
		}
		om.Edges = append(om.Edges, orderEdge{
			EdgeId: e.GetEdgeId(), SequenceId: edgeSeq, Released: true,
			StartNodeId: e.GetStartNodeId(), EndNodeId: e.GetEndNodeId(),
		})
	}
	// 尾段序号：基础订单为 2(n-1)；续单自原尾段连续递增 2(n-1)（锚点不计新元素）。
	tailSeq := nextSeq
	return om, orderTrack{
		has: true, orderID: key, update: update,
		tailSeq: tailSeq, lastNodeID: nodes[len(nodes)-1].GetNodeId(),
	}, nil
}

// publishAction 构造并发布即时动作报文（actionId=commandId 稳定）。
func (s *Service) publishAction(d *deviceState, req *rcsv1.SendCommandRequest) error {
	act := req.GetRobotAction()
	im := instantActionMessage{
		HeaderId: s.nextHeader(), Timestamp: nowString(), Version: d.cfg.Protocol,
		ActionId: req.GetCommandId(), ActionType: act.GetActionType(),
		BlockingType: "HARD",
	}
	if act.GetParameters() != nil {
		im.ActionParameters = act.GetParameters().AsMap()
	}
	return s.publishJSON(topics(s.ns, d.cfg.Protocol, d.cfg.ID)["instantActions"], im)
}

// publishJSON 发布 MQTT 消息（QoS 1）。
func (s *Service) publishJSON(topic string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.client == nil || !s.client.IsConnected() {
		return fmt.Errorf("MQTT 未连接")
	}
	tok := s.client.Publish(topic, 1, false, raw)
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		return fmt.Errorf("发布 %s 失败: %v", topic, tok.Error())
	}
	return nil
}

// nextHeader 生成适配器出站报文序号。
func (s *Service) nextHeader() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.header++
	return s.header
}

// QueryExecution 按命令的协议关联与最新现场状态推断执行结果（订单证据）。
func (s *Service) QueryExecution(ctx context.Context, req *rcsv1.QueryExecutionRequest) (*rcsv1.QueryExecutionReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core"); err != nil {
		return nil, err
	}
	d := s.device(req.GetTarget().GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	ref, ok := s.commands.Load(req.GetCommandId())
	if !ok {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND")
	}
	cr := ref.(*commandRef)
	state := rcsv1.ExecutionState_EXECUTION_UNKNOWN
	switch cr.kind {
	case "order":
		state = inferOrderState(d, cr.protocol)
	case "action":
		state = inferActionState(d, cr.protocol.GetActionId())
	case "map":
		state = s.inferMapState(d, cr.protocol.GetActionId())
	}
	evidence := &rcsv1.ExecutionEvidence{
		CommandId:      req.GetCommandId(),
		ProtocolRef:    cr.protocol,
		State:          state,
		EvidenceSource: "vda5050:" + d.cfg.Protocol,
	}
	if !cr.sentAt.IsZero() {
		evidence.ObservedAt = timestamppb.New(cr.sentAt)
	}
	return &rcsv1.QueryExecutionReply{
		Evidence: evidence,
		Snapshot: buildSnapshot(d),
	}, nil
}

// inferMapState 地图装载状态：车辆声明地图与待装载一致视为完成。
func (s *Service) inferMapState(d *deviceState, mapID string) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pendingMap != nil {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN // 尚未核验装载
	}
	if d.currentMapID == mapID {
		return rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	}
	return rcsv1.ExecutionState_EXECUTION_UNKNOWN
}

// DeviceIDs 返回配置的设备 ID（稳定排序），供核心上报循环遍历。
func (s *Service) DeviceIDs() []string {
	ids := make([]string, 0, len(s.devices))
	for id := range s.devices {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// TerminalExecutions 返回已完成终态的命令执行证据（按设备分组）：供适配器
// 进程经 DeviceEvents 上报核心，推进命令意图结果（Q01 设备闭环）。
func (s *Service) TerminalExecutions() map[string][]*rcsv1.ExecutionEvidence {
	out := make(map[string][]*rcsv1.ExecutionEvidence)
	now := timestamppb.Now()
	s.commands.Range(func(_, value any) bool {
		cr, ok := value.(*commandRef)
		if !ok || cr.protocol == nil || cr.deviceID == "" {
			return true
		}
		d := s.devices[cr.deviceID]
		if d == nil {
			return true
		}
		state := rcsv1.ExecutionState_EXECUTION_UNKNOWN
		switch cr.kind {
		case "order":
			state = inferOrderState(d, cr.protocol)
		case "action":
			state = inferActionState(d, cr.protocol.GetActionId())
		case "map":
			state = s.inferMapState(d, cr.protocol.GetActionId())
		}
		if !terminalExecutionState(state) {
			return true
		}
		out[cr.deviceID] = append(out[cr.deviceID], &rcsv1.ExecutionEvidence{
			CommandId:      cr.commandID,
			ProtocolRef:    cr.protocol,
			State:          state,
			ObservedAt:     now,
			EvidenceSource: "vda5050:" + d.cfg.Protocol,
		})
		return true
	})
	return out
}

// terminalExecutionState 判断执行状态是否为终态（需要上报核心推进命令结果）。
func terminalExecutionState(state rcsv1.ExecutionState) bool {
	switch state {
	case rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
		rcsv1.ExecutionState_EXECUTION_FAILED,
		rcsv1.ExecutionState_EXECUTION_CANCELED,
		rcsv1.ExecutionState_EXECUTION_REJECTED,
		rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED:
		return true
	}
	return false
}

// nowString 生成 VDA 5050 时间戳（UTC，毫秒精度）。
func nowString() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}
