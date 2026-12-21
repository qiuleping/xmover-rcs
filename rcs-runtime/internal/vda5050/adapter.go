package vda5050

// RobotAdapter gRPC 服务与 MQTT 协议适配（D11）：订阅车辆 state/connection
// 主题维护归一化快照，发布 order/instantActions 报文下发命令，按协议证据
// 提供执行查询。会话登记与核心对账（StartDeviceSession/ReportDeviceState）
// 在 D13 接通；站点隔离与调用身份由 D17 强化。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
	"rcs.local/runtime/internal/vda5050/gateway"
)

// PermitClient 是适配器面向核心 CheckCommandPermit 的最小客户端（R15）：
// 发令前复核命令身份、会话与计划协议引用；核心不可达时不得发布（fail-closed）。
type PermitClient interface {
	CheckCommandPermit(ctx context.Context, in *rcsv1.CheckCommandPermitRequest,
		opts ...grpc.CallOption) (*rcsv1.CheckCommandPermitReply, error)
}

// orderTrack 记录适配器最近一次成功下发的订单图尾段，用于续单校验
// （VDA 5050 3.0.1 订单规则：续单首节点衔接前一已释放段末节点、序号连续）。
type orderTrack struct {
	has        bool
	orderID    string
	update     int
	tailSeq    int
	lastNodeID string
}

// orderEvidenceRecord 是最近一次下发订单的完成判定基准（R02）：
// 期望终点序号、已释放边集合、订单动作、终点节点与地图版本。缺任一项都不得判定成功。
type orderEvidenceRecord struct {
	orderID     string
	update      int
	terminalSeq int
	// terminalSeqDeclared 区分“声明为 0”（单节点订单的合法期望终点）与“未声明”。
	terminalSeqDeclared bool
	terminalNodeID      string
	mapID               string
	// mapRevision 是订单声明的执行地图版本：车端同 mapId 版本不一致或未上报时
	// 不得判成功（ACC-R02-03）。
	mapRevision string
	// revisionRequired 标记“本单必须声明地图版本”：新核心订单一定带 StartSequence，
	// legacy 直接订单不带（union 标记，不新增线协议字段、不读 DB）。为空版本时
	// required 判 UNKNOWN（MAP_REVISION_MISSING），非 required 才允许按 legacy 处理。
	revisionRequired bool
	releasedEdges    []string
	actionIDs        []string
	has              bool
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
	currentMapID      string            // 车辆最新状态声明的地图
	mapVersions       map[string]string // 车端声明已装载地图的版本（mapId→mapVersion）
	// 地图版本能力（ACC-R02-03，来自车型 profile）：下发前门禁与状态判定共用。
	mapRevisionSupported bool
	mapRevisionSource    gateway.MapRevisionSource
	mapRevisionTTL       time.Duration
	pendingMap           *rcsv1.PrepareRobotMap // 待装载地图（D11 简化：状态核对）
	snapshotSeq          uint64
	lastStateAt          time.Time
	sentOrder            orderTrack // 最近成功发布的订单图尾段（续单依据）

	// R02 完成证据（车端上报，缺省即不可证明）。
	lastNodeID         string
	lastNodeSequenceID *int
	// contractNotes 是订单契约判定台账（observe 的“本应拒绝”/enforce 的实际拒绝），
	// 随快照上报到核心并落 device_states，可按设备与环境定位（I09）。
	contractNotes []*rcsv1.Issue
	// revisionNotes 是地图版本能力 N/A 证据（R02）：车型不提供 maps[] 或订单未声明
	// 版本时登记，用于验收区分“能力 N/A”与“通过”，不得把 N/A 当 pass。
	revisionNotes   []*rcsv1.Issue
	revisionNANoted string
	nodeStates      []*rcsv1.ProtocolNodeState
	edgeStates      []*rcsv1.ProtocolEdgeState
	orderEvidence   orderEvidenceRecord
}

// inboundRoute 是入站主题到设备与通道的绑定（R01）。设备身份由配置渲染出的
// 完整主题唯一确定，禁止再从主题尾段猜测设备 ID（现场主题尾段是 state/connection）。
type inboundRoute struct {
	deviceID string
	channel  gateway.TopicChannel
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
	permit     PermitClient // 核心发令许可客户端；nil=未配置（拒绝发布，R15）
	logger     *slog.Logger
	mu         sync.Mutex // 出站报文序号
	header     int
	// orderContractMode 是订单契约兼容窗口站点开关（observe/enforce）：
	// 只影响证据不足时的业务处置记录，不放宽协议层成功判定（23Q0 §3）。
	orderContractMode OrderContractMode

	// 协议层（D11-2）：每车绑定 profile 与编译器；订单续单跟踪按
	// 设备+订单键保存最近一次成功编译结果，供续段锚点与更新号校验。
	gateways   map[string]*gatewayRuntime
	orderState map[string]*gateway.CompiledOrder
	gatewayMu  sync.Mutex

	// inbound 是入站主题索引（R01）：由各设备按 profile/仿真布局渲染出的
	// state/connection 主题精确映射到设备与通道，构造后只读。
	inbound map[string]inboundRoute
}

// NewService 构造适配器服务；未注入核心许可客户端时发令一律失败（fail-closed）。
func NewService(cfg Config, logger *slog.Logger) *Service {
	return NewServiceWithPermit(cfg, logger, nil)
}

// NewServiceWithPermit 构造适配器服务并注入核心 CheckCommandPermit 客户端
// （R15：适配器→核心的新依赖，配置错误表现为车辆停止接单）。
func NewServiceWithPermit(cfg Config, logger *slog.Logger, permit PermitClient) *Service {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Service{
		siteID:     cfg.SiteID,
		ns:         cfg.Namespace,
		staleAfter: time.Duration(cfg.StaleAfter) * time.Second,
		devices:    make(map[string]*deviceState, len(cfg.Vehicles)),
		permit:     permit,
		logger:     logger,
		gateways:   make(map[string]*gatewayRuntime, len(cfg.Vehicles)),
		orderState: make(map[string]*gateway.CompiledOrder),
	}
	if cfg.OrderContractMode == "" {
		cfg.OrderContractMode = OrderContractObserve
	}
	s.orderContractMode = cfg.OrderContractMode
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
		runtime, err := buildGatewayRuntime(cfg, v)
		if err != nil {
			// 协议配置错误不阻断进程启动：该车退回既有报文路径并持续告警，
			// 但许可、类型化门禁与零发布语义保持不变。
			logger.Warn("gateway profile disabled", "deviceId", v.ID,
				"protocol", v.Protocol, "error", err)
			continue
		}
		s.gateways[v.ID] = runtime
		// 能力位进入设备状态：下发门禁与 normalize 判定都以 profile 为依据，
		// 不能只看车端 maps[] 是否为空。
		if d := s.devices[v.ID]; d != nil && runtime.binding.Vehicle != nil {
			d.mapRevisionSupported = runtime.binding.Vehicle.SupportsMapRevision
			d.mapRevisionSource = runtime.binding.Vehicle.MapRevisionSource
			d.mapRevisionTTL = runtime.binding.Vehicle.MapRevisionTTL
		}
		if runtime.binding.Vehicle.FactsheetStatus != gateway.FactsheetConfirmed {
			logger.Warn("vehicle profile not signed off", "deviceId", v.ID,
				"vehicleType", runtime.binding.VehicleTypeID,
				"profile", runtime.binding.Protocol.ID,
				"factsheetStatus", runtime.binding.Vehicle.FactsheetStatus,
				"gaps", runtime.binding.Vehicle.Gaps)
		}
	}
	s.indexInboundTopics()
	return s
}

// indexInboundTopics 建立入站主题索引（R01）：按设备配置渲染完整主题并
// 绑定设备与通道，订阅与报文路由共用同一份索引。两台设备渲染出同一主题时
// 身份不可判定，该主题不路由（fail-closed），并显式告警而非静默丢弃。
func (s *Service) indexInboundTopics() {
	s.inbound = make(map[string]inboundRoute, 2*len(s.devices))
	owners := make(map[string]string, 2*len(s.devices))
	for _, id := range s.DeviceIDs() {
		d := s.devices[id]
		for _, ch := range [...]gateway.TopicChannel{gateway.ChannelState, gateway.ChannelConnection} {
			topic, ok := s.deviceTopic(d, ch)
			if !ok {
				continue
			}
			if other, dup := owners[topic]; dup {
				s.logger.Error("inbound topic conflict", "topic", topic,
					"deviceId", id, "conflictWith", other)
				delete(s.inbound, topic)
				continue
			}
			owners[topic] = id
			s.inbound[topic] = inboundRoute{deviceID: id, channel: ch}
		}
	}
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
		subs := make(map[string]byte, len(s.inbound))
		for topic := range s.inbound {
			subs[topic] = 1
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

// deviceTopic 返回设备在指定通道使用的主题：配置了网关 profile 时按 profile
// （或仿真布局覆盖）渲染，未配置时回退既有仿真主题拼接。
func (s *Service) deviceTopic(d *deviceState, ch gateway.TopicChannel) (string, bool) {
	if runtime := s.gateways[d.cfg.ID]; runtime != nil {
		topic, err := runtime.binding.Topic(ch)
		if err != nil {
			s.logger.Warn("gateway topic render failed", "deviceId", d.cfg.ID, "error", err)
			return "", false
		}
		return topic, true
	}
	legacy := topics(s.ns, d.cfg.Protocol, d.cfg.ID)
	switch ch {
	case gateway.ChannelState:
		return legacy["state"], true
	case gateway.ChannelConnection:
		return legacy["connection"], true
	case gateway.ChannelOrder:
		return legacy["order"], true
	case gateway.ChannelInstantAction:
		return legacy["instantActions"], true
	}
	return "", false
}

// handleMessage 按主题索引把状态与连接报文路由到对应设备（R01）：
// 主题必须精确命中配置渲染结果，未登记主题丢弃并告警，不做尾段猜测。
func (s *Service) handleMessage(_ mqtt.Client, msg mqtt.Message) {
	topic := msg.Topic()
	route, ok := s.inbound[topic]
	if !ok {
		s.logger.Warn("unrouted inbound topic", "topic", topic)
		return
	}
	d := s.devices[route.deviceID]
	if d == nil {
		s.logger.Warn("unrouted inbound topic", "topic", topic, "deviceId", route.deviceID)
		return
	}
	switch route.channel {
	case gateway.ChannelState:
		s.handleState(d, msg.Payload())
	case gateway.ChannelConnection:
		s.handleConnection(d, msg.Payload())
	}
}

// handleState 解析状态报文并应用（非预期版本与旧报文被拒绝）。
//
// R02：入站归一化入口切到 gateway.NormalizeState——版本、身份与完成证据
// （nodeStates/edgeStates/lastNodeSequenceId）都在协议层收口，随后再由
// stateMessage 转换进入状态机做单调与乱序校验，避免出现两套证据解析。
func (s *Service) handleState(d *deviceState, payload []byte) {
	normalized, err := gateway.NormalizeState(payload, s.stateBinding(d), nil)
	if err != nil {
		s.logger.Warn("state parse", "device", d.cfg.ID, "error", err)
		return
	}
	st := stateMessageFromNormalized(normalized)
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

// stateBinding 返回入站状态归一化使用的设备绑定：已配置协议 profile 的设备用
// 真实绑定；未配置的降级设备按既有车辆配置合成最小绑定（版本与序列号口径
// 与 R01 身份核对一致），保证入口只有一条归一化路径。
func (s *Service) stateBinding(d *deviceState) *gateway.DeviceBinding {
	if runtime := s.gateways[d.cfg.ID]; runtime != nil {
		return runtime.binding
	}
	serial := d.cfg.SerialNumber
	if serial == "" {
		serial = d.cfg.ID
	}
	wire := gateway.WireVersion(d.cfg.Protocol)
	return &gateway.DeviceBinding{
		SiteID: s.siteID, DeviceID: d.cfg.ID, VehicleTypeID: d.cfg.Model,
		SerialNumber: serial, VehicleFamily: d.cfg.VehicleFamily,
		Protocol: &gateway.ProtocolProfile{
			ID: "legacy-" + d.cfg.Protocol, WireVersion: wire, Manufacturer: "legacy",
		},
		Vehicle: &gateway.VehicleProfile{
			VehicleTypeID: d.cfg.Model, WireVersion: wire,
			AllowsSerialNumAlias: wire == gateway.WireXMoverEP200,
		},
	}
}

// stateMessageFromNormalized 把协议层归一化结果转换为状态机输入：只做字段搬运，
// 不再重新解释语义（未知/缺省保持缺省，避免二次推断）。
func stateMessageFromNormalized(n *gateway.NormalizedState) *stateMessage {
	if n == nil {
		return &stateMessage{}
	}
	st := &stateMessage{
		HeaderId:           n.HeaderID,
		Timestamp:          n.Timestamp,
		Version:            n.WireVersion,
		SerialNumber:       n.SerialNumber,
		OrderId:            n.OrderID,
		OrderUpdateId:      n.OrderUpdateID,
		Driving:            n.Driving,
		Paused:             n.Paused,
		OperatingMode:      n.OperatingMode,
		LastNodeId:         n.LastNodeID,
		ActionStates:       make([]actionState, 0, len(n.ActionStates)),
		LastNodeSequenceId: n.LastNodeSequenceID,
	}
	// R02：车端声明的地图版本随状态进入状态机（订单声明 mapRevision 时用于比较）。
	for _, m := range n.Maps {
		st.Maps = append(st.Maps, mapRef{MapId: m.MapID, MapVersion: m.Version})
	}
	for id, status := range n.ActionStates {
		st.ActionStates = append(st.ActionStates, actionState{
			ActionId: id, ActionStatus: status,
		})
	}
	if p := n.Position; p != nil {
		initialized := p.Initialized
		st.AgvPosition = pos{
			X: p.X, Y: p.Y, Theta: p.Theta, MapId: p.MapID,
			PositionInitialized: &initialized,
		}
	}
	for _, e := range n.Errors {
		st.Errors = append(st.Errors, errorMsg{
			ErrorType: e.Type, ErrorLevel: e.Level, ErrorText: e.Text,
		})
	}
	if b := n.Battery; b != nil && b.SocPercent != nil {
		soc := *b.SocPercent
		st.BatteryState = &soc
	}
	if l := n.Load; l != nil {
		st.Load = loadInfo{LoadState: l.State}
		if l.LoadID != "" || l.LoadType != "" {
			item := loadItem{LoadId: l.LoadID, LoadType: l.LoadType}
			if l.WeightKg != nil {
				item.Weight = *l.WeightKg
			}
			st.Load.Loads = []loadItem{item}
		}
	}
	for _, ns := range n.NodeStates {
		st.NodeStates = append(st.NodeStates, nodeState{
			NodeId: ns.NodeID, SequenceId: ns.SequenceID, Released: ns.Released,
		})
	}
	for _, es := range n.EdgeStates {
		st.EdgeStates = append(st.EdgeStates, edgeState{
			EdgeId: es.EdgeID, SequenceId: es.SequenceID, Released: es.Released,
		})
	}
	return st
}

// handleConnection 应用连接报文（ONLINE 递增代次，OFFLINE 置离线模式）。
func (s *Service) handleConnection(d *deviceState, payload []byte) {
	c, err := parseConnection(payload)
	if err != nil {
		s.logger.Warn("connection parse", "device", d.cfg.ID, "error", err)
		return
	}
	if err := s.checkInboundIdentity(d, c.SerialNumber, c.SerialNum); err != nil {
		s.logger.Warn("connection identity rejected", "device", d.cfg.ID, "error", err)
		return
	}
	applyConnection(d, c, time.Now())
}

// checkInboundIdentity 核对入站报文声明的设备身份（R01）：标准 2.1.0/3.0.1
// 状态报文可省略序列号，设备身份由主题绑定确定；一旦显式携带序列号，
// 就必须命中该设备的协议绑定（别名策略与绑定序列号由 gateway 统一裁决），
// 防止跨车错投把其他车辆的报文当成自身状态推进。未配置协议绑定的降级设备
// 退化为与设备 ID/显式序列号比对。
func (s *Service) checkInboundIdentity(d *deviceState, serialNumber, serialNum string) error {
	if serialNumber == "" && serialNum == "" {
		return nil
	}
	if serialNumber != "" && serialNum != "" && serialNumber != serialNum {
		return fmt.Errorf("serialNumber=%q 与 serialNum=%q 冲突", serialNumber, serialNum)
	}
	if runtime := s.gateways[d.cfg.ID]; runtime != nil {
		if _, err := runtime.binding.ResolveSerial(serialNumber, serialNum); err != nil {
			return err
		}
		return nil
	}
	serial := serialNumber
	if serial == "" {
		serial = serialNum
	}
	expected := d.cfg.SerialNumber
	if expected == "" {
		expected = d.cfg.ID
	}
	if serial != expected {
		return fmt.Errorf("报文序列号 %q 与设备 %s（%q）不一致", serial, d.cfg.ID, expected)
	}
	return nil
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
	seen := make(map[string]struct{}, len(cfg.Actions))
	for _, a := range cfg.Actions {
		seen[a.ActionType] = struct{}{}
		actions = append(actions, &rcsv1.SupportedAction{
			ActionType: a.ActionType, ParameterSchemaId: a.ParameterSchema,
			CanQueryResult: a.CanQueryResult, CanDeduplicate: a.CanDeduplicate,
		})
	}
	// 车型能力矩阵（pick/drop/startCharging/cancelOrder/finishResponse）必须
	// 进入能力结果，核心据此编排业务动作，而不只看到 robotOrder 等通道能力。
	if runtime := s.gateways[cfg.ID]; runtime != nil {
		// R05-04/I07：结果可查询与按命令 ID 去重只能来自已签收 Factsheet 的显式声明；
		// 未签收车型（含 fallback）一律 false，核心据此冻结对账而不是按原 ID 重发。
		confirmed := runtime.binding.Vehicle.FactsheetStatus == gateway.FactsheetConfirmed
		for _, a := range runtime.binding.Vehicle.Actions {
			if _, ok := seen[a.ActionType]; ok {
				continue
			}
			seen[a.ActionType] = struct{}{}
			schema := "vda5050." + a.ActionType + ".v1"
			actions = append(actions, &rcsv1.SupportedAction{
				ActionType: a.ActionType, ParameterSchemaId: schema,
				CanQueryResult: a.CanQueryResult && confirmed,
				CanDeduplicate: a.CanDeduplicate && confirmed,
			})
		}
	}
	features := cfg.TypedOrderFeatures
	if !cfg.SupportsTypedOrder {
		features = nil // 能力关断时不声明类型化特性，避免调用方误判
	}
	// 能力结果标注所选 profile 与 Factsheet 状态：缺 Factsheet 的降级配置
	// 在此显式可见，不把仿真可用等同现场签收（D20）。
	profileRevision := cfg.Model
	if runtime := s.gateways[cfg.ID]; runtime != nil {
		m := runtime.binding.Vehicle
		profileRevision = cfg.Model + "|" + runtime.binding.Protocol.ID +
			"|factsheet=" + string(m.FactsheetStatus) +
			"|vehicleType=" + m.VehicleTypeID +
			"|mapRevision=" + string(m.MapRevisionSource) +
			"|mapRevisionTTL=" + m.MapRevisionTTL.String()
	}
	return &rcsv1.DeviceCapabilities{
		DeviceId: cfg.ID, ProfileRevision: profileRevision, ProtocolVersion: cfg.Protocol,
		Actions: actions, MapRevisions: cfg.MapRevisions,
		SupportsTypedOrder: cfg.SupportsTypedOrder,
		TypedOrderFeatures: features,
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

	// 能力门禁（S4）：supportsTypedOrder=false 时只接受基础订单；含点边动作、
	// 起始序号、释放边界或业务阶段的订单必须拒绝，禁止丢动作后误释放 horizon。
	if order := req.GetRobotOrder(); order != nil && !d.cfg.SupportsTypedOrder && orderHasTypedFields(order) {
		return rejectedReply(req, ref, "TYPED_ORDER_UNSUPPORTED",
			"设备能力 supportsTypedOrder=false，拒绝类型化订单与点边动作"), nil
	}

	// 地图版本能力门禁（ACC-R02-03）：订单要求 revision（带起始序号且声明版本）时，
	// 车型 profile 必须声明支持且来源在本期生效（仅 LOAD_CONFIRM 事件型，TTL=0）。
	// 能力缺失不得放行下发，必须带明确能力码拒绝。
	if orderRequiresMapRevision(req.GetRobotOrder()) {
		if code, reason := d.mapRevisionGate(); code != "" {
			s.logger.Warn("map revision order rejected", "device", d.cfg.ID,
				"commandId", req.GetCommandId(), "code", code)
			return rejectedReply(req, ref, code, reason), nil
		}
	}

	// 发令许可（R15）：MQTT 发布前调用核心复核命令身份、会话与计划协议引用；
	// 核心不可达或许可被拒时零发布（fail-closed），返回 REJECTED_BEFORE_SEND。
	if s.permit == nil {
		return rejectedReply(req, ref, "CORE_UNREACHABLE",
			"未配置核心 CheckCommandPermit 客户端，拒绝发布"), nil
	}
	permit, err := s.permit.CheckCommandPermit(ctx, &rcsv1.CheckCommandPermitRequest{
		Context:              req.GetContext(),
		Target:               req.GetTarget(),
		CommandId:            req.GetCommandId(),
		AttemptNo:            req.GetAttemptNo(),
		DeviceControlVersion: req.GetDeviceControlVersion(),
		ProtocolRef:          ref.protocol,
	})
	if err != nil {
		s.logger.Warn("command permit denied", "device", d.cfg.ID,
			"commandId", req.GetCommandId(), "error", err)
		return rejectedReply(req, ref, permitRejectCode(err), err.Error()), nil
	}
	// R08：发布必须落在许可有效窗口内（PermittedUntil）；窗口已过即零发布，
	// 交由核心重新许可（旧代次/旧尝试号不得借旧窗口外发）。
	//
	// 缺字段按 fail-closed 处理：核心在 RegisterSendAttempt 登记期写 expires_at，
	// 但历史行可空、CommandTTL 非正时核心会返回空 until——nil 不代表“无限窗口”，
	// 而代表“许可无效”。适配器不得补默认窗口，也不在此重复解释窗口语义（23Q0 §11）。
	until := permit.GetPermittedUntil()
	if until == nil {
		s.noteContractViolation(d, req.GetCommandId(), []string{"PERMIT_WINDOW_MISSING"}, "rejected")
		s.logger.Warn("command permit window missing", "device", d.cfg.ID,
			"commandId", req.GetCommandId())
		return rejectedReply(req, ref, "PERMIT_WINDOW_MISSING",
			"许可缺少 permittedUntil（PERMIT_WINDOW_MISSING），拒绝发布"), nil
	}
	if now := time.Now(); !now.Before(until.AsTime()) {
		s.logger.Warn("command permit window expired", "device", d.cfg.ID,
			"commandId", req.GetCommandId(), "permittedUntil", until.AsTime())
		return rejectedReply(req, ref, "PERMIT_EXPIRED",
			"许可有效期已过（PERMIT_EXPIRED），拒绝发布"), nil
	}

	switch ref.kind {
	case "order":
		// 订单契约校验（23Q0 §3、§11.2）：缺授权段/目标位姿不可用属安全前置
		// （订单本身不具备可执行授权或可解析目标），observe 与 enforce 都不得外发，
		// 必须在发送前拒绝（REJECTED_BEFORE_SEND）；只有兼容性收紧类（如旧核心
		// 未带释放边界）才在 observe 下记“本应拒绝”台账并继续。
		if violations := orderContractViolations(req.GetRobotOrder()); len(violations) > 0 {
			fatal := false
			for _, v := range violations {
				if orderContractFatal(v) {
					fatal = true
				}
			}
			if s.orderContractMode == OrderContractEnforce || fatal {
				s.noteContractViolation(d, req.GetCommandId(), violations, "rejected")
				return rejectedReply(req, ref, "ORDER_CONTRACT_VIOLATION",
					strings.Join(violations, ",")), nil
			}
			s.noteContractViolation(d, req.GetCommandId(), violations, "would_reject")
		}
		// 车辆状态已确认同一订单版本（重启后按原命令恢复）：跳过三值核对，
		// 由发布路径按现场幂等跳过重复发布，不重复执行物理动作。
		prev := orderTrack{}
		if !s.orderAlreadyDelivered(d, req.GetRobotOrder()) {
			var err error
			prev, err = s.orderTrackForPublish(d, req.GetRobotOrder(), permit.LastConfirmedSequence)
			if err != nil {
				return nil, err
			}
		}
		track, err := s.publishGatewayOrder(d, req, prev)
		if err != nil {
			if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown {
				return nil, err
			}
			return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 订单下发失败: %v", err)
		}
		d.mu.Lock()
		d.sentOrder = track
		d.orderEvidence = orderEvidenceOf(req.GetRobotOrder())
		d.mu.Unlock()
	case "action":
		if err := s.publishGatewayAction(d, req); err != nil {
			if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown {
				return nil, err
			}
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

// rejectedReply 构造未外发的拒绝回复：disposition=REJECTED_BEFORE_SEND，
// 表示适配器可证明本次零 MQTT 发布（08契约 §4）。
func rejectedReply(req *rcsv1.SendCommandRequest, ref *commandRef, code, message string) *rcsv1.SendCommandReply {
	return &rcsv1.SendCommandReply{
		CommandId:   req.GetCommandId(),
		AttemptNo:   req.GetAttemptNo(),
		Disposition: rcsv1.SendCommandReply_REJECTED_BEFORE_SEND,
		ProtocolRef: ref.protocol,
		Reason: &rcsv1.Issue{
			Code: code, Message: message, Severity: rcsv1.Issue_SEVERITY_BLOCKING,
		},
	}
}

// permitRejectCode 从核心许可错误提取业务码（形如 "STALE_SESSION: ..."）。
func permitRejectCode(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return "COMMAND_PERMIT_DENIED"
	}
	if idx := strings.Index(st.Message(), ":"); idx > 0 {
		if code := strings.TrimSpace(st.Message()[:idx]); code != "" {
			return code
		}
	}
	return "COMMAND_PERMIT_DENIED"
}

// orderHasTypedFields 判断订单是否携带类型化字段（起始序号、释放边界、
// 业务阶段、点边动作或边通行方向）；supportsTypedOrder=false 时必须整体拒绝。
func orderHasTypedFields(order *rcsv1.RobotOrder) bool {
	if order == nil {
		return false
	}
	if order.StartSequence != nil || order.ReleasedThroughSequence != nil ||
		order.GetBusinessPhase() != rcsv1.BusinessPhase_BUSINESS_PHASE_UNSPECIFIED {
		return true
	}
	for _, n := range order.GetNodes() {
		if len(n.GetActions()) > 0 {
			return true
		}
	}
	for _, e := range order.GetEdges() {
		if len(e.GetActions()) > 0 ||
			e.GetTravelDirection() != rcsv1.RouteEdge_TRAVEL_DIRECTION_UNSPECIFIED {
			return true
		}
	}
	return false
}

// orderRequiresMapRevision 判断订单是否要求车端地图版本证据：新核心订单带起始序号
// 且声明了 mapRevision（legacy 直接订单不带起始序号，不在门禁范围）。
func orderRequiresMapRevision(order *rcsv1.RobotOrder) bool {
	return order != nil && order.StartSequence != nil && order.GetMapRevision() != ""
}

// mapRevisionGate 返回下发前地图版本能力门禁结果（空码表示放行）。
//
// ACC-R02-03：能力位来自车型 profile；本期只有 LOAD_CONFIRM 事件型生效，
// 且 TTL 必须为 0（会话/重启/地图切换即失效）。FACTSHEET 本期顺延，不生效。
func (d *deviceState) mapRevisionGate() (code, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.mapRevisionSupported {
		return "MAP_REVISION_CAPABILITY_MISSING",
			"车型 profile 不支持地图版本证据（SupportsMapRevision=false），拒绝下发带 revision 的订单"
	}
	switch d.mapRevisionSource {
	case gateway.MapRevisionSourceLoadConfirm:
		if d.mapRevisionTTL != 0 {
			return "MAP_REVISION_TTL_INVALID",
				"LOAD_CONFIRM 为事件型证据，TTL 必须为 0，拒绝下发带 revision 的订单"
		}
		return "", ""
	case gateway.MapRevisionSourceFactsheet:
		return "MAP_REVISION_SOURCE_NOT_EFFECTIVE",
			"FACTSHEET 地图版本来源本期未启用，拒绝下发带 revision 的订单"
	default:
		return "MAP_REVISION_CAPABILITY_MISSING",
			"车型 profile 未声明有效地图版本来源，拒绝下发带 revision 的订单"
	}
}

// orderTrackForPublish 复核续单序号三值一致（R1/M5）：订单 startSequence、
// 核心 lastConfirmedSequence 与本地跟踪尾序号。本地无状态（重启/换实例）时以核心
// 值为权威一次性接管；任一不一致返回 SEQUENCE_STATE_CONFLICT，零发布。
func (s *Service) orderTrackForPublish(d *deviceState, order *rcsv1.RobotOrder,
	lastConfirmed *uint32) (orderTrack, error) {
	d.mu.Lock()
	prev := d.sentOrder
	d.mu.Unlock()
	update := int(order.GetUpdateIndex())
	startSet := order.StartSequence != nil
	var start int
	if startSet {
		start = int(*order.StartSequence)
	}
	var confirmed *int
	if lastConfirmed != nil {
		v := int(*lastConfirmed)
		confirmed = &v
	}
	if update == 0 {
		// 基础单序号从 0 开始（R1）；核心已确认值非 0 说明订单键被复用，拒绝。
		if startSet && start != 0 {
			return prev, status.Errorf(codes.InvalidArgument,
				"SEQUENCE_STATE_CONFLICT: 基础单 startSequence 必须为 0，实际 %d", start)
		}
		if confirmed != nil && *confirmed != 0 {
			return prev, status.Errorf(codes.InvalidArgument,
				"SEQUENCE_STATE_CONFLICT: 基础单核心已确认尾序号为 %d", *confirmed)
		}
		return prev, nil
	}
	var localTail *int
	if prev.has {
		v := prev.tailSeq
		localTail = &v
	}
	switch {
	case startSet && confirmed != nil && start != *confirmed:
		return prev, status.Errorf(codes.InvalidArgument,
			"SEQUENCE_STATE_CONFLICT: 续单 startSequence %d 与核心已确认尾序号 %d 不一致", start, *confirmed)
	case startSet && localTail != nil && start != *localTail:
		return prev, status.Errorf(codes.InvalidArgument,
			"SEQUENCE_STATE_CONFLICT: 续单 startSequence %d 与本地尾序号 %d 不一致", start, *localTail)
	case !startSet && confirmed != nil && localTail != nil && *confirmed != *localTail:
		return prev, status.Errorf(codes.InvalidArgument,
			"SEQUENCE_STATE_CONFLICT: 本地尾序号 %d 与核心已确认 %d 不一致", *localTail, *confirmed)
	case !startSet && confirmed != nil && localTail == nil:
		return prev, status.Error(codes.InvalidArgument,
			"SEQUENCE_STATE_CONFLICT: 核心已确认尾序号但订单未声明 startSequence")
	}
	if !prev.has && confirmed != nil {
		// 本地无尾序号：以核心值为权威一次性接管（审计事件 ADOPTED_FROM_CORE）。
		anchor := ""
		if len(order.GetNodes()) > 0 {
			anchor = order.GetNodes()[0].GetNodeId()
		}
		s.logger.Info("ADOPTED_FROM_CORE", "device", d.cfg.ID,
			"order", order.GetRobotOrderKey(), "lastConfirmedSequence", *confirmed)
		prev = orderTrack{
			has: true, orderID: order.GetRobotOrderKey(), update: update - 1,
			tailSeq: *confirmed, lastNodeID: anchor,
		}
	}
	if prev.has && confirmed != nil && prev.tailSeq != *confirmed {
		return prev, status.Errorf(codes.InvalidArgument,
			"SEQUENCE_STATE_CONFLICT: 本地尾序号 %d 与核心已确认 %d 不一致", prev.tailSeq, *confirmed)
	}
	return prev, nil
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
		order := req.GetRobotOrder()
		ref.OrderId = order.GetRobotOrderKey()
		ref.OrderUpdateId = protoUint32(order.GetUpdateIndex())
		// 计划尾序号（ProtocolCommandRef.lastSequenceId=6）：start+2(n-1)，
		// 仅记录本尝试计划值，不参与核心 permit 比对（R1/S3）。
		// R02：同一尾序号同时作为 expectedLastNodeSequenceId——车端
		// lastNodeSequenceId 未达该值时判定层不得判成功。
		if order.StartSequence != nil && len(order.GetNodes()) > 0 {
			planned := int(*order.StartSequence) + 2*(len(order.GetNodes())-1)
			if planned >= 0 {
				seq := uint32(planned)
				ref.LastSequenceId = &seq
				expected := uint32(planned)
				ref.ExpectedLastNodeSequenceId = &expected
			}
		} else if len(order.GetNodes()) > 0 {
			// 基础单未声明起始序号时按 0 起始推导终点序号。
			expected := uint32(2 * (len(order.GetNodes()) - 1))
			ref.ExpectedLastNodeSequenceId = &expected
		}
	case "action":
		ref.ActionId = req.GetCommandId() // 即时动作以命令 ID 为稳定 actionId
	case "map":
		ref.ActionId = req.GetPrepareRobotMap().GetMapId()
	}
	return ref
}

// orderContractViolations 检查外发订单是否满足 Q0 契约字段（R04）：授权段、
// 目标位姿与释放边界缺一不可。空订单（基础动作）不参与校验。
func orderContractViolations(order *rcsv1.RobotOrder) []string {
	if order == nil || len(order.GetNodes()) == 0 {
		return nil
	}
	var out []string
	if len(order.GetAuthorizedSegments()) == 0 {
		out = append(out, "AUTHORIZED_SEGMENTS_MISSING")
	}
	pose := order.GetTargetPose()
	if pose == nil || pose.GetMapId() == "" || (pose.GetXM() == 0 && pose.GetYM() == 0) {
		out = append(out, "TARGET_POSE_UNUSABLE")
	}
	if order.ReleasedThroughSequence == nil {
		out = append(out, "RELEASE_BOUNDARY_MISSING")
	}
	return out
}

// orderContractFatal 判断契约违规项是否属安全前置（两种模式都必须拒绝）：
// 空授权段、目标位姿不可用（缺地图/全零坐标）。释放边界缺失属兼容性收紧，
// observe 下只记 would_reject 并继续，enforce 下随模式拒绝。
func orderContractFatal(violation string) bool {
	switch violation {
	case "AUTHORIZED_SEGMENTS_MISSING", "TARGET_POSE_UNUSABLE":
		return true
	default:
		return false
	}
}

// noteContractViolation 记录订单契约判定台账（保留最近 10 条，随快照上报核心）。
func (s *Service) noteContractViolation(d *deviceState, commandID string,
	violations []string, result string) {
	issue := &rcsv1.Issue{
		Code:    "ORDER_CONTRACT_" + strings.ToUpper(result),
		Subject: commandID,
		Message: strings.Join(violations, ","),
	}
	d.mu.Lock()
	d.contractNotes = append(d.contractNotes, issue)
	if len(d.contractNotes) > 10 {
		d.contractNotes = d.contractNotes[len(d.contractNotes)-10:]
	}
	d.mu.Unlock()
	s.logger.Warn("order contract violation", "device", d.cfg.ID, "commandId", commandID,
		"violations", strings.Join(violations, ","), "result", result,
		"orderContractMode", string(s.orderContractMode))
}

// orderEvidenceOf 从即将下发的订单提取完成判定基准（R02）：期望终点序号、
// 已释放边集合、订单动作与终点节点/地图。空订单返回 has=false（不可判定）。
func orderEvidenceOf(order *rcsv1.RobotOrder) orderEvidenceRecord {
	if order == nil || order.GetRobotOrderKey() == "" || len(order.GetNodes()) == 0 {
		return orderEvidenceRecord{}
	}
	start := 0
	if order.StartSequence != nil {
		start = int(*order.StartSequence)
	}
	releasedTo := start + 2*(len(order.GetNodes())-1)
	if order.ReleasedThroughSequence != nil {
		releasedTo = int(*order.ReleasedThroughSequence)
	}
	ev := orderEvidenceRecord{
		has:                 true,
		orderID:             order.GetRobotOrderKey(),
		update:              int(order.GetUpdateIndex()),
		terminalSeq:         releasedTo,
		terminalSeqDeclared: true,
		terminalNodeID:      order.GetNodes()[len(order.GetNodes())-1].GetNodeId(),
		mapID:               order.GetNodes()[len(order.GetNodes())-1].GetPose().GetMapId(),
		mapRevision:         order.GetMapRevision(),
		// 新核心订单必带 StartSequence 指针（v2 段订单标记）；legacy 直接订单没有。
		revisionRequired: order.StartSequence != nil,
	}
	for i, e := range order.GetEdges() {
		// 边序号 = start+2i+1：释放边界之内才算已释放（未释放的 horizon 不要求回证）。
		if start+2*i+1 <= releasedTo {
			ev.releasedEdges = append(ev.releasedEdges, e.GetEdgeId())
		}
	}
	for _, n := range order.GetNodes() {
		for _, a := range n.GetActions() {
			if a.GetActionId() != "" {
				ev.actionIDs = append(ev.actionIDs, a.GetActionId())
			}
		}
	}
	return ev
}

// publishOrder 构造并发布 VDA 订单报文（2.1.0/3.0.1 共用结构）。
// 发布前严格校验订单图、序号与释放边界：节点/边序号交错连续（node 0 → edge 1 → node 2）；
// 续单（updateIndex > 0）必须衔接前一已发布订单的末节点且序号连续。
// prev 由核心许可接管结果决定（本地有状态时为核心与本地一致后的跟踪）。
func (s *Service) publishOrder(d *deviceState, req *rcsv1.SendCommandRequest, prev orderTrack) error {
	d.mu.Lock()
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
	d.orderEvidence = orderEvidenceOf(req.GetRobotOrder())
	d.mu.Unlock()
	return nil
}

// buildOrderMessage 按 VDA 5050 订单规则生成报文并返回新的尾段跟踪。
//
// 订单图校验：至少一个节点、节点/边标识唯一非空、边数 = 节点数 - 1 且
// 边 i 连接节点 i 与节点 i+1（未授权/跨节点边拒绝）；点边动作 actionId 必填且
// 全单唯一。序号按 R1 编码（nodes[i]=start+2i、edges[i]=start+2i+1）；释放边界
// 按 R2 编码（只接受节点序号，奇数/越界/低于起点一律拒绝；续单锚点恒不释放，
// edges[i].released=(i+1<=k)）。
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

	// 点边动作：actionId 必填且全单唯一，参数保持 JSON 类型（禁止二次字符串化）。
	seenActions := make(map[string]bool)
	nodeActions := make([][]actionMsg, len(nodes))
	for i, n := range nodes {
		actions, err := orderActionMessages(n.GetActions(), seenActions)
		if err != nil {
			return nil, orderTrack{}, err
		}
		nodeActions[i] = actions
	}
	edgeActions := make([][]actionMsg, len(edges))
	for i, e := range edges {
		actions, err := orderActionMessages(e.GetActions(), seenActions)
		if err != nil {
			return nil, orderTrack{}, err
		}
		edgeActions[i] = actions
	}

	update := int(order.GetUpdateIndex())
	start := 0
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
		// startSequence 是续单序号起点，必须与已确认尾序号一致（R1）。
		start = prev.tailSeq
		if order.StartSequence != nil {
			start = int(*order.StartSequence)
			if start != prev.tailSeq {
				return nil, orderTrack{}, fmt.Errorf(
					"SEQUENCE_STATE_CONFLICT: 续单 startSequence %d 与已确认尾序号 %d 不一致",
					start, prev.tailSeq)
			}
		}
	} else if order.StartSequence != nil && *order.StartSequence != 0 {
		return nil, orderTrack{}, fmt.Errorf(
			"SEQUENCE_STATE_CONFLICT: 基础单 startSequence 必须为 0，实际 %d", *order.StartSequence)
	}

	// 释放边界（R2）：字段设置时必须与 startSequence 成对出现。
	maxSeq := start + 2*(len(nodes)-1)
	k := maxSeq // 未设置边界时按旧行为全部释放（续单锚点除外）
	releaseAll := order.ReleasedThroughSequence == nil
	if !releaseAll {
		if order.StartSequence == nil {
			return nil, orderTrack{}, fmt.Errorf(
				"RELEASE_BOUNDARY_REQUIRES_START: 设置 releasedThroughSequence 时必须同时设置 startSequence")
		}
		released := int(*order.ReleasedThroughSequence)
		switch {
		case released < start:
			return nil, orderTrack{}, fmt.Errorf(
				"RELEASE_BOUNDARY_BELOW_START: 释放边界 %d 低于起始序号 %d", released, start)
		case (released-start)%2 != 0:
			return nil, orderTrack{}, fmt.Errorf(
				"RELEASE_BOUNDARY_NOT_NODE: 释放边界 %d 不是节点序号（落在边序号）", released)
		case released > maxSeq:
			return nil, orderTrack{}, fmt.Errorf(
				"RELEASE_BOUNDARY_ABOVE_MAX: 释放边界 %d 超过订单最大序号 %d", released, maxSeq)
		}
		k = (released - start) / 2
	}
	nodeReleased := func(i int) bool {
		if !releaseAll {
			// 续单锚点恒不释放；基础单释放 nodes[0..k]，续单释放 nodes[1..k]。
			if update > 0 {
				return i >= 1 && i <= k
			}
			return i <= k
		}
		return update == 0 || i >= 1
	}
	edgeReleased := func(i int) bool {
		if releaseAll {
			return true // 缺省语义=旧行为（边恒释放）
		}
		// edges[i].released=(i+1<=k)：已释放边的终点必须是已释放节点或锚点。
		return i+1 <= k
	}

	om := &orderMessage{
		HeaderId: header, Timestamp: ts, Version: version,
		OrderId: key, OrderUpdateId: update,
		Actions: []actionMsg{},
	}
	for i, n := range nodes {
		om.Nodes = append(om.Nodes, orderNode{
			NodeId: n.GetNodeId(), SequenceId: start + 2*i, Released: nodeReleased(i),
			Position: pos{X: n.GetPose().GetXM(), Y: n.GetPose().GetYM(),
				Theta: n.GetPose().GetHeadingRad(), MapId: n.GetPose().GetMapId()},
			Actions: nodeActions[i],
		})
	}
	for i, e := range edges {
		om.Edges = append(om.Edges, orderEdge{
			EdgeId: e.GetEdgeId(), SequenceId: start + 1 + 2*i, Released: edgeReleased(i),
			StartNodeId: e.GetStartNodeId(), EndNodeId: e.GetEndNodeId(),
			Actions: edgeActions[i],
		})
	}
	return om, orderTrack{
		has: true, orderID: key, update: update,
		tailSeq: maxSeq, lastNodeID: nodes[len(nodes)-1].GetNodeId(),
	}, nil
}

// orderActionMessages 把契约点边动作编码为 VDA 动作：actionId 必填且全单唯一，
// blockingType 未声明按 HARD；对象/数组参数保持 JSON 类型直传。
func orderActionMessages(actions []*rcsv1.DeviceAction, seen map[string]bool) ([]actionMsg, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	out := make([]actionMsg, 0, len(actions))
	for _, a := range actions {
		id := a.GetActionId()
		if id == "" {
			return nil, fmt.Errorf("点边动作缺少 actionId（actionType=%s）", a.GetActionType())
		}
		if seen[id] {
			return nil, fmt.Errorf("点边动作 actionId %q 在全单内重复", id)
		}
		if a.GetActionType() == "" {
			return nil, fmt.Errorf("点边动作 %q 缺少 actionType", id)
		}
		seen[id] = true
		blocking := "HARD"
		switch a.GetBlockingType() {
		case rcsv1.DeviceAction_BLOCKING_TYPE_NONE:
			blocking = "NONE"
		case rcsv1.DeviceAction_BLOCKING_TYPE_SOFT:
			blocking = "SOFT"
		}
		msg := actionMsg{ActionId: id, ActionType: a.GetActionType(), BlockingType: blocking}
		if a.GetParameters() != nil {
			msg.ActionParameters = a.GetParameters().AsMap()
		}
		out = append(out, msg)
	}
	return out, nil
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
