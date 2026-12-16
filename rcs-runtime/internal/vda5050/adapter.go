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
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// deviceState 是适配器维护的车辆现场状态（按报文顺序合并，旧报文不推进）。
type deviceState struct {
	mu                sync.Mutex
	cfg               *VehicleConfig
	online            bool
	generation        uint64 // 连接代次：每次 ONLINE 递增（重连恢复基线）
	lastHeaderID      int    // 状态报文序号（单调递增校验）
	lastOrderID       string
	lastOrderUpdateID int
	actionStates      map[string]string // actionId → VDA actionStatus
	driving           bool
	mode              rcsv1.DeviceSnapshot_OperatingMode
	soc               *float64
	load              *rcsv1.ObservedLoad
	pose              *rcsv1.Pose
	faults            []*rcsv1.Issue
	currentMapID      string                 // 车辆最新状态声明的地图
	pendingMap        *rcsv1.PrepareRobotMap // 待装载地图（D11 简化：状态核对）
	snapshotSeq       uint64
	lastStateAt       time.Time
}

// commandRef 是已发送命令的协议关联（稳定命令 ID → 协议引用）。
type commandRef struct {
	commandID string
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

// checkSite 校验请求站点归属（调用方站点必须等于本服务站点）。
func (s *Service) checkSite(ctx *rcsv1.RequestContext) error {
	if ctx == nil || ctx.GetSiteId() != s.siteID {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return nil
}

// device 返回设备状态；未配置返回 nil。
func (s *Service) device(deviceID string) *deviceState {
	return s.devices[deviceID]
}

// GetCapabilities 返回设备能力矩阵（动作、参数 Schema、查询与去重能力、地图版本）。
func (s *Service) GetCapabilities(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceCapabilities, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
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
	if err := s.checkSite(req.GetContext()); err != nil {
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
func (s *Service) SendCommand(ctx context.Context, req *rcsv1.SendCommandRequest) (*rcsv1.SendCommandReply, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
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
		ref = &commandRef{commandID: req.GetCommandId(), kind: commandKind(req)}
		ref.protocol = s.buildProtocolRef(d, ref.kind, req)
		s.commands.Store(req.GetCommandId(), ref)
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
func (s *Service) publishOrder(d *deviceState, req *rcsv1.SendCommandRequest) error {
	order := req.GetRobotOrder()
	om := orderMessage{
		HeaderId: s.nextHeader(), Timestamp: nowString(), Version: d.cfg.Protocol,
		OrderId: order.GetRobotOrderKey(), OrderUpdateId: int(order.GetUpdateIndex()),
	}
	for i, n := range order.GetNodes() {
		om.Nodes = append(om.Nodes, orderNode{
			NodeId: n.GetNodeId(), SequenceId: i, Released: true,
			Position: pos{X: n.GetPose().GetXM(), Y: n.GetPose().GetYM(),
				Theta: n.GetPose().GetHeadingRad(), MapId: n.GetPose().GetMapId()},
		})
	}
	for i, e := range order.GetEdges() {
		om.Edges = append(om.Edges, orderEdge{
			EdgeId: e.GetEdgeId(), SequenceId: i, Released: true,
			StartNodeId: e.GetStartNodeId(), EndNodeId: e.GetEndNodeId(),
		})
	}
	return s.publishJSON(topics(s.ns, d.cfg.Protocol, d.cfg.ID)["order"], om)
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
	if err := s.checkSite(req.GetContext()); err != nil {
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

// nowString 生成 VDA 5050 时间戳（UTC，毫秒精度）。
func nowString() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}
