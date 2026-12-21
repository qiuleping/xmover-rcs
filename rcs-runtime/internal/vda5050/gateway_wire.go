package vda5050

// 网关协议层接线（D11-2/D11-3）：把 internal/vda5050/gateway 的三套线协议
// 编译器接到 SendCommand。按站点与车型选择 profile（VDA 5050 2.1.0、3.0.1、
// XMover EP 2.0.0），由编译器生成订单/即时动作报文与主题，适配器只负责
// 许可前置校验和 MQTT 发布，不再自行拼接报文字符串。
//
// 主题布局：默认沿用开发/仿真命名空间（rcs/sim...）保持既有联调兼容；
// 配置 RCS_VDA_TOPIC_LAYOUT=profile 时改用 profile 的现场模板。报文头、
// 动作参数编码、单数 instantAction、endnode 与裁剪策略均由 profile 决定。

import (
	"fmt"
	"sort"
	"strings"

	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050/gateway"
)

// 主题布局取值。
const (
	topicLayoutSim     = "sim"
	topicLayoutProfile = "profile"
)

// gatewayRuntime 是一台车的协议编译器与绑定。
type gatewayRuntime struct {
	binding  *gateway.DeviceBinding
	compiler *gateway.Compiler
}

// profileIDForVersion 按线协议版本选择默认 profile 配置名。
func profileIDForVersion(version string) (string, bool) {
	switch version {
	case VersionVDA210:
		return "vda-2.1.0", true
	case VersionVDA301:
		return "vda-3.0.1", true
	case VersionVDAEP200:
		return "xmover-ep20-candidate", true
	default:
		return "", false
	}
}

// simTopicTemplate 构造开发/仿真主题布局（与既有适配器和模拟车一致）。
func simTopicTemplate(ns, version string) gateway.TopicTemplate {
	base := ns
	if version == VersionVDA301 {
		base += "/v3"
	}
	if version == VersionVDAEP200 {
		// EP 即时动作是单数主题且序列号在路径中段，与标准版本布局不同。
		return gateway.TopicTemplate{
			Order:         base + "/order/{serialNumber}",
			State:         base + "/state/{serialNumber}",
			InstantAction: base + "/instantAction",
			Connection:    base + "/connection/{serialNumber}",
		}
	}
	return gateway.TopicTemplate{
		Order:         base + "/order/{serialNumber}",
		State:         base + "/state/{serialNumber}",
		InstantAction: base + "/instantActions/{serialNumber}",
		Connection:    base + "/connection/{serialNumber}",
	}
}

// buildGatewayRuntime 为单台车构造协议绑定与编译器：
// 按协议版本选 profile、按车型选能力配置；车型缺少 Factsheet 时沿用同线版本
// 的内置 profile 并在 Gaps/日志标注（D20 逐车型签收前不得视为已确认能力）。
func buildGatewayRuntime(cfg Config, v VehicleConfig) (*gatewayRuntime, error) {
	profileID, ok := profileIDForVersion(v.Protocol)
	if !ok {
		return nil, fmt.Errorf("设备 %s 协议版本 %q 无对应 profile", v.ID, v.Protocol)
	}
	catalog, err := gateway.DefaultCatalog()
	if err != nil {
		return nil, err
	}
	profile, err := catalog.Protocol(profileID)
	if err != nil {
		return nil, err
	}
	// 复制 profile 并覆盖主题布局，避免修改内置配置。
	effective := *profile
	effective.ID = profile.ID + "/" + cfg.SiteID + "/" + v.ID
	if cfg.TopicLayout == topicLayoutProfile {
		if profile.WireVersion == gateway.WireXMoverEP200 && !strings.HasSuffix(profile.Topic.InstantAction, "/instantAction") {
			return nil, fmt.Errorf("EP profile %s 即时动作主题必须单数", profile.ID)
		}
	} else {
		effective.Topic = simTopicTemplate(cfg.Namespace, v.Protocol)
	}

	vehicleType := v.VehicleType
	if vehicleType == "" && v.Model != "" {
		vehicleType = v.Model
	}
	vehicles := gateway.DefaultVehicleProfiles()
	vehicle, ok := vehicles[vehicleType]
	if !ok || vehicle.WireVersion != effective.WireVersion {
		vehicle = fallbackVehicleProfile(v, effective.WireVersion)
	} else {
		// 已知车型仍按 Factsheet 状态标注风险，不视为逐台签收。
		copied := *vehicle
		copied.Gaps = append([]string(nil), vehicle.Gaps...)
		vehicle = &copied
	}
	serial := v.SerialNumber
	if serial == "" {
		serial = v.ID
	}
	manufacturer := v.Manufacturer
	if manufacturer == "" {
		manufacturer = effective.Manufacturer
	}
	family := v.VehicleFamily
	if family == "" {
		family = vehicle.TopicFamily
	}
	binding := &gateway.DeviceBinding{
		SiteID: cfg.SiteID, DeviceID: v.ID,
		VehicleTypeID: vehicle.VehicleTypeID, Manufacturer: manufacturer,
		VehicleFamily: family, SerialNumber: serial,
		Protocol: &effective, Vehicle: vehicle,
	}
	if err := binding.Validate(); err != nil {
		return nil, err
	}
	compiler, err := gateway.NewCompiler(binding)
	if err != nil {
		return nil, err
	}
	return &gatewayRuntime{binding: binding, compiler: compiler}, nil
}

// fallbackVehicleProfile 为未登记 Factsheet 的车型构造显式降级配置：
// 沿用同线版本标准动作集，FactsheetStatus=MISSING 且 Gaps 标注待签收。
func fallbackVehicleProfile(v VehicleConfig, wire gateway.WireVersion) *gateway.VehicleProfile {
	vehicleType := v.VehicleType
	if vehicleType == "" && v.Model != "" {
		vehicleType = v.Model
	}
	if vehicleType == "" {
		vehicleType = "unregistered-" + string(wire)
	}
	family := v.VehicleFamily
	if family == "" {
		family = "LAB"
	}
	// R05-04/I07：未登记 Factsheet 的车型不得默认“可查询 + 可去重”，否则核心
	// 会按原命令 ID 重发，可能造成重复物理动作。两项能力一律 false，等签收后
	// 由 profile_data 显式声明。
	actions := []gateway.VehicleAction{
		{ActionType: "pick", Scope: gateway.ScopeNode, BlockingType: "HARD",
			ParameterKeys: []string{"station", "container"}},
		{ActionType: "drop", Scope: gateway.ScopeNode, BlockingType: "HARD",
			ParameterKeys: []string{"station", "container"}},
		{ActionType: "startCharging", Scope: gateway.ScopeNode, BlockingType: "HARD"},
		{ActionType: "cancelOrder", Scope: gateway.ScopeInstant, BlockingType: "HARD",
			ParameterKeys: []string{"cancelMode"}},
		{ActionType: "finishResponse", Scope: gateway.ScopeInstant, BlockingType: "HARD",
			ParameterKeys: []string{"target"}},
	}
	return &gateway.VehicleProfile{
		VehicleTypeID: vehicleType, TopicFamily: family,
		WireVersion: wire, Factsheet: "", FactsheetStatus: gateway.FactsheetMissing,
		Actions: actions, SupportsCancel: true,
		CancelMode: "STOP_AT_NEXT_NODE", SupportsFinishHandshake: true,
		SupportsMapRevision: false,
		MapRevisionSource:   gateway.MapRevisionSourceNone,
		Gaps: []string{
			"车型未登记专用 Factsheet，沿用同线版本标准能力配置，不得视为现场签收",
			"动作参数、取消停车与结束握手语义待 D20 按车型与固件确认",
			"未签收车型不声明结果可查询与按命令 ID 去重（I07/R05-04），核心据此类能力冻结对账、禁止重发",
			"车端不提供地图版本装载确认，mapRevision 只能记 N/A，订单声明版本时需在下发前拒绝",
		},
	}
}

// orderInputFromContract 把核心 RobotOrder 转换为网关编译输入：
// 线协议更新号按 profile 首单规则受控映射，点边动作保持 JSON 参数类型。
func orderInputFromContract(order *rcsv1.RobotOrder, req *rcsv1.SendCommandRequest,
	binding *gateway.DeviceBinding) gateway.OrderInput {
	firstUpdate := binding.Protocol.FirstOrderUpdateID
	if binding.Vehicle.FirstOrderUpdateID != nil {
		firstUpdate = *binding.Vehicle.FirstOrderUpdateID
	}
	in := gateway.OrderInput{
		OrderID:       order.GetRobotOrderKey(),
		OrderUpdateID: int(order.GetUpdateIndex()) + firstUpdate,
		TaskID:        req.GetTaskId(),
		OrderType:     businessPhaseName(order.GetBusinessPhase()),
		RobotTypeID:   binding.VehicleTypeID,
	}
	if order.StartSequence != nil {
		start := int(*order.StartSequence)
		in.StartSequence = &start
	}
	if order.ReleasedThroughSequence != nil {
		released := int(*order.ReleasedThroughSequence)
		in.ReleasedThroughSequence = &released
	}
	for i, n := range order.GetNodes() {
		node := gateway.OrderNode{
			NodeID: n.GetNodeId(), Released: true,
			X: n.GetPose().GetXM(), Y: n.GetPose().GetYM(),
			Theta: n.GetPose().GetHeadingRad(), MapID: n.GetPose().GetMapId(),
		}
		node.Actions = gatewayActions(n.GetActions())
		in.Nodes = append(in.Nodes, node)
		if i == len(order.GetNodes())-1 {
			in.TaskNodeID = node.NodeID
		}
	}
	for _, e := range order.GetEdges() {
		in.Edges = append(in.Edges, gateway.OrderEdge{
			EdgeID: e.GetEdgeId(), Released: true,
			StartNodeID: e.GetStartNodeId(), EndNodeID: e.GetEndNodeId(),
			Actions: gatewayActions(e.GetActions()),
		})
	}
	// R04/R02：授权段与目标位姿随段订单下发，报文级可核对“只执行授权边 + 真实几何”。
	for _, seg := range order.GetAuthorizedSegments() {
		in.AuthorizedSegments = append(in.AuthorizedSegments, gateway.OrderSegment{
			SegmentID:    seg.GetSegmentId(),
			FromSequence: int(seg.GetFromSequence()), ToSequence: int(seg.GetToSequence()),
			EntryNodeID: seg.GetEntryNodeId(), ExitNodeID: seg.GetExitNodeId(),
			GrantVersion: seg.GetGrantVersion(), ResourceIDs: seg.GetResourceIds(),
		})
	}
	if pose := order.GetTargetPose(); pose != nil {
		in.TargetPose = &gateway.OrderTargetPose{
			MapID: pose.GetMapId(), FrameID: pose.GetFrameId(),
			XM: pose.GetXM(), YM: pose.GetYM(), MapRevision: pose.GetMapRevision(),
		}
	}
	return in
}

// gatewayActions 把契约动作转换为网关动作：参数按键排序保持编码稳定。
func gatewayActions(actions []*rcsv1.DeviceAction) []gateway.Action {
	if len(actions) == 0 {
		return nil
	}
	out := make([]gateway.Action, 0, len(actions))
	for _, a := range actions {
		blocking := "HARD"
		switch a.GetBlockingType() {
		case rcsv1.DeviceAction_BLOCKING_TYPE_NONE:
			blocking = "NONE"
		case rcsv1.DeviceAction_BLOCKING_TYPE_SOFT:
			blocking = "SOFT"
		}
		out = append(out, gateway.Action{
			ActionID: a.GetActionId(), ActionType: a.GetActionType(),
			BlockingType: blocking, Parameters: gatewayParameters(a.GetParameters()),
		})
	}
	return out
}

// gatewayParameters 把 Struct 参数展开为按键排序的数组项，保留 JSON 类型。
func gatewayParameters(params *structpb.Struct) []gateway.Parameter {
	if params == nil || len(params.GetFields()) == 0 {
		return nil
	}
	values := params.AsMap()
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]gateway.Parameter, 0, len(keys))
	for _, k := range keys {
		out = append(out, gateway.Parameter{Key: k, Value: values[k]})
	}
	return out
}

// blockingTypeFor 按 profile 约束选择即时动作 blockingType：3.0.1 只允许 NONE，
// 其余版本沿用契约声明（未声明按 HARD）。
func blockingTypeFor(profile *gateway.ProtocolProfile, declared rcsv1.DeviceAction_BlockingType) string {
	if profile != nil && len(profile.StrictInstantBlockingTypes) == 1 {
		return profile.StrictInstantBlockingTypes[0]
	}
	switch declared {
	case rcsv1.DeviceAction_BLOCKING_TYPE_NONE:
		return "NONE"
	case rcsv1.DeviceAction_BLOCKING_TYPE_SOFT:
		return "SOFT"
	default:
		return "HARD"
	}
}

// businessPhaseName 把业务阶段枚举转换为订单扩展字段取值。
func businessPhaseName(phase rcsv1.BusinessPhase) string {
	if phase == rcsv1.BusinessPhase_BUSINESS_PHASE_UNSPECIFIED {
		return ""
	}
	return strings.TrimPrefix(phase.String(), "BUSINESS_PHASE_")
}

// orderAlreadyDelivered 判断车辆状态是否已确认同一订单版本（含 EP 首单偏移）。
func (s *Service) orderAlreadyDelivered(d *deviceState, order *rcsv1.RobotOrder) bool {
	runtime := s.gateways[d.cfg.ID]
	if runtime == nil || order == nil {
		return false
	}
	firstUpdate := runtime.binding.Protocol.FirstOrderUpdateID
	if runtime.binding.Vehicle.FirstOrderUpdateID != nil {
		firstUpdate = *runtime.binding.Vehicle.FirstOrderUpdateID
	}
	wireUpdate := int(order.GetUpdateIndex()) + firstUpdate
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastOrderID == order.GetRobotOrderKey() && d.lastOrderUpdateID >= wireUpdate
}

// orderStateKey 返回设备+订单键的续单跟踪键。
func orderStateKey(deviceID, orderID string) string {
	return deviceID + "\x00" + orderID
}

// publishGatewayOrder 用网关编译器生成订单报文并发布：同一更新号重试复用已
// 编译载荷（稳定线字节），续单按上一版锚点与序号拼接；未配置 profile 的车型
// 回退既有标准报文路径（保持联调兼容），许可仍已在调用方前置完成。
func (s *Service) publishGatewayOrder(d *deviceState, req *rcsv1.SendCommandRequest,
	prev orderTrack) (orderTrack, error) {
	runtime := s.gateways[d.cfg.ID]
	if runtime == nil {
		return prev, s.publishOrder(d, req, prev)
	}
	order := req.GetRobotOrder()
	input := orderInputFromContract(order, req, runtime.binding)
	key := orderStateKey(d.cfg.ID, input.OrderID)

	// 现场幂等：车辆状态已确认同一订单版本（重启后按原命令恢复）时只登记
	// 关联、不重复发布，保证物理动作只执行一次。
	d.mu.Lock()
	deliveredOrderID, deliveredUpdate := d.lastOrderID, d.lastOrderUpdateID
	d.mu.Unlock()
	if deliveredOrderID == input.OrderID && deliveredUpdate >= input.OrderUpdateID {
		s.logger.Info("order already delivered; publish skipped", "deviceId", d.cfg.ID,
			"orderId", input.OrderID, "orderUpdateId", input.OrderUpdateID,
			"vehicleOrderUpdateId", deliveredUpdate)
		track := prev
		track.has = true
		track.orderID = input.OrderID
		track.update = deliveredUpdate
		if input.ReleasedThroughSequence != nil {
			track.tailSeq = *input.ReleasedThroughSequence
		}
		if len(input.Nodes) > 0 {
			track.lastNodeID = input.Nodes[len(input.Nodes)-1].NodeID
		}
		return track, nil
	}

	s.gatewayMu.Lock()
	previous := s.orderState[key]
	s.gatewayMu.Unlock()
	// 本地无编译状态但核心已确认续单尾序号：按核心值重建锚点一次性接管。
	if previous == nil && prev.has && order.GetUpdateIndex() > 0 &&
		order.StartSequence != nil && int(*order.StartSequence) == prev.tailSeq {
		var anchorActions []gateway.Action
		if len(order.GetNodes()) > 0 {
			anchorActions = gatewayActions(order.GetNodes()[0].GetActions())
		}
		adopted, err := gateway.AdoptedOrder(input.OrderID, input.OrderUpdateID-1,
			prev.tailSeq, prev.lastNodeID, anchorActions)
		if err != nil {
			return prev, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: %v", err)
		}
		previous = adopted
		s.logger.Info("ADOPTED_FROM_CORE", "deviceId", d.cfg.ID,
			"orderId", input.OrderID, "lastConfirmedSequence", prev.tailSeq)
	}
	if previous != nil && previous.OrderUpdateID == input.OrderUpdateID {
		// 同一更新号重试：复用已编译报文，避免重复拼接与序号漂移。
		policy, err := runtime.binding.Policy(gateway.ChannelOrder)
		if err != nil {
			return prev, err
		}
		if err := s.publishWire(previous.Topic, previous.Payload, policy); err != nil {
			return prev, status.Errorf(codes.Internal, "INTERNAL_ERROR: 订单下发失败: %v", err)
		}
		return trackFromCompiled(previous), nil
	}
	compiled, err := runtime.compiler.CompileOrder(input, previous)
	if err != nil {
		return prev, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: %v", err)
	}
	policy, err := runtime.binding.Policy(gateway.ChannelOrder)
	if err != nil {
		return prev, err
	}
	if err := s.publishWire(compiled.Topic, compiled.Payload, policy); err != nil {
		return prev, status.Errorf(codes.Internal, "INTERNAL_ERROR: 订单下发失败: %v", err)
	}
	s.rememberCompiledOrder(key, compiled)
	s.logger.Info("gateway order published", "deviceId", d.cfg.ID,
		"profile", runtime.binding.Protocol.ID, "orderId", compiled.OrderID,
		"orderUpdateId", compiled.OrderUpdateID, "startSequence", compiled.StartSequence,
		"releasedThroughSequence", compiled.ReleasedThroughSequence,
		"trimmedNodes", len(compiled.TrimmedNodeIDs))
	return trackFromCompiled(compiled), nil
}

// rememberCompiledOrder 有界保存最近编译结果：超过上限时淘汰一条，防止长期
// 运行按任务步骤无限增长（续单只需最近版本，淘汰后按核心尾序号重新接管）。
func (s *Service) rememberCompiledOrder(key string, compiled *gateway.CompiledOrder) {
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	if len(s.orderState) >= 1024 {
		for old := range s.orderState {
			delete(s.orderState, old)
			break
		}
	}
	s.orderState[key] = compiled
}

// trackFromCompiled 把编译结果转换为适配器续单跟踪（尾序号与锚点节点）。
func trackFromCompiled(compiled *gateway.CompiledOrder) orderTrack {
	return orderTrack{
		has: true, orderID: compiled.OrderID, update: compiled.OrderUpdateID,
		tailSeq: compiled.TailSequence, lastNodeID: compiled.TailNodeID,
	}
}

// publishGatewayAction 用网关编译器生成即时动作报文并发布；blockingType 按
// profile 约束选择（3.0.1 固定 NONE）。未配置 profile 时回退既有报文路径。
func (s *Service) publishGatewayAction(d *deviceState, req *rcsv1.SendCommandRequest) error {
	runtime := s.gateways[d.cfg.ID]
	if runtime == nil {
		return s.publishAction(d, req)
	}
	act := req.GetRobotAction()
	blocking := blockingTypeFor(runtime.binding.Protocol, act.GetBlockingType())
	_, payload, topic, err := runtime.compiler.CompileInstantAction(
		req.GetCommandId(), act.GetActionType(), blocking,
		gatewayParameters(act.GetParameters()), act.GetRelatedCommandId())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: %v", err)
	}
	policy, err := runtime.binding.Policy(gateway.ChannelInstantAction)
	if err != nil {
		return err
	}
	if err := s.publishWire(topic, payload, policy); err != nil {
		return status.Errorf(codes.Internal, "INTERNAL_ERROR: 即时动作下发失败: %v", err)
	}
	return nil
}

// publishWire 按 profile 投递策略发布原始报文（QoS 与 retain 由配置决定）。
func (s *Service) publishWire(topic string, payload []byte, policy gateway.ChannelPolicy) error {
	if s.client == nil || !s.client.IsConnected() {
		return fmt.Errorf("MQTT 未连接")
	}
	tok := s.client.Publish(topic, policy.QoS, policy.Retain, payload)
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		return fmt.Errorf("发布 %s 失败: %v", topic, tok.Error())
	}
	return nil
}
