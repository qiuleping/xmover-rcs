package core

// 类型化机器人订单构造（D11/R1，R04 修复）：工作者把 WMS 动作步骤编译为
// RobotOrder，订单级序号、释放边界与业务阶段按冻结契约下发，适配器据此生成
// VDA 5050 2.1.0、3.0.1 或 XMover EP 2.0.0 报文。
//
// R04 安全不变量（23P0验收断言清单 I04）：订单只来自已授权路径。
//   - 边只取调度图的有向边，禁止「E-起终点」伪边，禁止无向反向取边；
//   - 起点必须来自车辆最新可信位姿，定位未知/过期一律拒绝，不得退化为站点；
//   - 节点位姿禁止默认 0 坐标：起点用可信快位姿，后续节点按地图几何解析，
//     几何未投影时以可信位姿占位并告警，绝不写 0；
//   - 订单只覆盖首段已授权路线（D-01：普通路段按订单执行，续段重新授权），
//     释放边界 = 授权段末端序号，未授权节点不进入订单；
//   - 授权段与目标位姿随订单键持久化（迁移 0024），供事后核对与对账。

import (
	"context"
	"encoding/json"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 订单编译的稳定原因码（拒发可定位，I09）。
const (
	orderErrStationMissing = "TARGET_STATION_UNKNOWN"
	orderErrStartUnknown   = "START_POSITION_UNKNOWN"
	orderErrNoSegment      = "NO_AUTHORIZED_SEGMENT"
	orderErrTargetPose     = "TARGET_POSE_UNKNOWN"
	// orderErrPoseGeometry 表示节点只有占位位姿（地图几何未投影），现场模式拒发。
	orderErrPoseGeometry = "POSE_GEOMETRY_PLACEHOLDER"
)

// intentStation 读取命令意图参数中的站点与层；缺失时返回空。
func intentStation(params map[string]any) (string, int32) {
	station, _ := params["station"].(string)
	layer := int32(0)
	switch v := params["layer"].(type) {
	case float64:
		layer = int32(v)
	case int32:
		layer = v
	case int64:
		layer = int32(v)
	}
	return station, layer
}

// robotOrderKey 生成任务步骤的稳定机器人订单键（同一命令重试保持不变）。
func robotOrderKey(taskID, stepKey string) string {
	return "RO-" + taskID + "-" + stepKey
}

// businessPhaseFor 把设备动作映射为订单业务阶段（订单级取放拆单）。
func businessPhaseFor(deviceAction string) rcsv1.BusinessPhase {
	switch deviceAction {
	case "load", "pick":
		return rcsv1.BusinessPhase_BUSINESS_PHASE_PICK
	case "unload", "drop":
		return rcsv1.BusinessPhase_BUSINESS_PHASE_DROP
	case "charge", "startCharging":
		return rcsv1.BusinessPhase_BUSINESS_PHASE_CHARGE
	case "park":
		return rcsv1.BusinessPhase_BUSINESS_PHASE_PARK
	default:
		return rcsv1.BusinessPhase_BUSINESS_PHASE_TRAVEL
	}
}

// nodeActionTypeFor 把核心业务动作映射为车型能力表登记的车辆动作。
func nodeActionTypeFor(deviceAction string) string {
	switch deviceAction {
	case "load":
		return "pick"
	case "unload":
		return "drop"
	case "charge":
		return "startCharging"
	default:
		return deviceAction
	}
}

// vehicleActionParams 只保留车型动作白名单内的参数：车辆移动参数（layer/vehicle）
// 不进入动作参数，避免被适配器按车型 ParameterKeys 拒绝。
func vehicleActionParams(deviceAction string, params map[string]any) map[string]any {
	allowed := map[string]struct{}{"station": {}, "container": {}}
	out := make(map[string]any, len(allowed))
	switch deviceAction {
	case "load", "unload":
		for key := range allowed {
			if value, ok := params[key]; ok {
				out[key] = value
			}
		}
	default:
		for key, value := range params {
			if key == "layer" || key == "vehicle" {
				continue
			}
			out[key] = value
		}
	}
	return out
}

// graphHop 是调度图中的一条有向边（订单编译的最小授权单位）。
type graphHop struct {
	EdgeID     string
	StartNode  string
	EndNode    string
	Cost       float64
	ResourceID string
}

// robotOrderForIntent 为机器人命令意图构造类型化订单：起点来自车辆可信位姿，
// 目的地取首个已授权有向段（D-01：普通路段按订单执行），动作挂在终点节点。
// 返回订单与本尝试计划尾序号；任何一项授权/定位证据缺失都拒绝下发。
func (w *Worker) robotOrderForIntent(ctx context.Context, taskID, vehicleID string,
	it *workerIntent, deviceAction string, params map[string]any) (*rcsv1.RobotOrder, int, error) {
	station, _ := intentStation(params)
	if station == "" {
		return nil, 0, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: %s 机器人动作缺少目标站点", orderErrStationMissing)
	}
	startNode, startPose, err := w.vehiclePosition(ctx, vehicleID)
	if err != nil {
		return nil, 0, err
	}
	if startNode == "" || !poseUsable(startPose) {
		// R04：起点定位未知不得退化为站点，否则订单会把车辆“凭空”放到目标站点。
		return nil, 0, status.Errorf(codes.FailedPrecondition,
			"POSITION_UNKNOWN: %s 车辆 %s 缺少可信位姿，拒绝下发订单", orderErrStartUnknown, vehicleID)
	}
	nodes := make([]*rcsv1.RouteNode, 0, 2)
	edges := make([]*rcsv1.RouteEdge, 0, 1)
	segments := make([]*rcsv1.AuthorizedSegment, 0, 1)
	// 动作只能落在授权目标节点（任务站点）。起点即目标时退化为单节点订单；
	// 否则必须存在 startNode→station 的已授权有向边，取不到即拒绝——
	// 不允许“取任意首段出边”把动作挂到非目标节点（R04、ACC-R04-01）。
	posePlaceholder := false
	// partial 表示“首段订单”：目标不在单跳可达范围内，但整条路径都已授权，
	// 只下发首段、不挂业务动作，到段末等待续段重新授权（ACC-R04-00）。
	partial := false
	if startNode == station {
		nodes = append(nodes, &rcsv1.RouteNode{NodeId: startNode, Pose: startPose})
		segments = append(segments, &rcsv1.AuthorizedSegment{
			SegmentId: "SEG-" + startNode, FromSequence: 0, ToSequence: 0,
			EntryNodeId: startNode, ExitNodeId: startNode,
		})
	} else {
		hop, ok, err := w.directAuthorizedHop(ctx, startNode, station)
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			// 目标不可单跳直达：只有“整条路径都在已授权边集合内”才允许下发首段；
			// 取不到就拒绝，绝不回退任意出边（R04、ACC-R04-00/01）。
			hop, ok, err = w.authorizedFirstHop(ctx, startNode, station)
			if err != nil {
				return nil, 0, err
			}
			if !ok {
				return nil, 0, status.Errorf(codes.FailedPrecondition,
					"ROUTE_UNAVAILABLE: %s 节点 %s 到目标 %s 没有已授权路径，拒绝构造伪边或越权订单",
					orderErrNoSegment, startNode, station)
			}
			partial = true
		}
		nextPose, err := w.nodePose(ctx, startPose, hop.EndNode)
		if err != nil {
			return nil, 0, err
		}
		posePlaceholder = true
		grantVersion, err := w.resourceGrantVersion(ctx, hop.ResourceID)
		if err != nil {
			return nil, 0, err
		}
		nodes = append(nodes,
			&rcsv1.RouteNode{NodeId: startNode, Pose: startPose},
			&rcsv1.RouteNode{NodeId: hop.EndNode, Pose: nextPose})
		edges = append(edges, &rcsv1.RouteEdge{
			EdgeId: hop.EdgeID, StartNodeId: hop.StartNode, EndNodeId: hop.EndNode,
			TravelDirection: rcsv1.RouteEdge_TRAVEL_DIRECTION_FORWARD,
		})
		segment := &rcsv1.AuthorizedSegment{
			SegmentId: "SEG-" + hop.EdgeID, FromSequence: 0, ToSequence: 2,
			EntryNodeId: hop.StartNode, ExitNodeId: hop.EndNode,
			GrantVersion: grantVersion,
		}
		if hop.ResourceID != "" {
			segment.ResourceIds = []string{hop.ResourceID}
		}
		segments = append(segments, segment)
	}

	// R04：非起点节点位姿目前来自车辆可信位姿占位（地图几何未投影到核心）。
	// 现场模式（enforce）对“新下发”必须 fail-closed：没有真实地图几何不得下发；
	// 已在途命令的续发由 reconcile 按 R05 冻结（不再构造新订单，不放大风险）。
	// observe 只记“本应拒绝”台账后继续（兼容窗口，契约层成功判定不收窄）。
	if posePlaceholder {
		ledger := "would_reject"
		if w.enforceOrderContract() {
			ledger = "rejected"
		}
		w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
			w.cfg.OrderContractMode, ledger, orderErrPoseGeometry)
		if w.enforceOrderContract() && it.commandID == "" {
			return nil, 0, status.Errorf(codes.FailedPrecondition,
				"POSE_GEOMETRY_UNAVAILABLE: %s 节点 %s 只有占位位姿（pose_source=placeholder），"+
					"现场模式拒绝下发订单；需先投影地图几何",
				orderErrPoseGeometry, nodes[len(nodes)-1].GetNodeId())
		}
	}

	targetPose := nodes[len(nodes)-1].GetPose()
	if !nodePoseUsable(targetPose) {
		// R04：目标位姿缺失/全零视为未标定，拒绝下发（禁止 0 坐标兜底）。
		return nil, 0, status.Errorf(codes.FailedPrecondition,
			"POSITION_UNKNOWN: %s 目标节点 %s 缺少可信位姿", orderErrTargetPose,
			nodes[len(nodes)-1].GetNodeId())
	}
	// 首段订单不挂业务动作：目标工位尚未到达，取货/放货必须等续段授权后
	// 挂到真正的目标节点（ACC-R04-00“任务在 B 等待续段”）。
	if !partial {
		actionParams := vehicleActionParams(deviceAction, params)
		actionStruct, err := structpb.NewStruct(actionParams)
		if err != nil {
			return nil, 0, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: 机器人动作参数非法: %v", err)
		}
		action := &rcsv1.DeviceAction{
			ActionId:     "cmd-" + it.intentID,
			ActionType:   nodeActionTypeFor(deviceAction),
			BlockingType: rcsv1.DeviceAction_BLOCKING_TYPE_HARD,
			Parameters:   actionStruct,
		}
		last := nodes[len(nodes)-1]
		last.Actions = []*rcsv1.DeviceAction{action}
	}

	start := uint32(0)
	// 释放边界只覆盖已授权段末端：未授权续段必须在到达后重新授权。
	tail := maxSegmentToSequence(segments)
	if len(edges) > 0 {
		tail = uint32(2 * (len(nodes) - 1))
	}
	order := &rcsv1.RobotOrder{
		RobotOrderKey:           robotOrderKey(taskID, it.stepKey),
		UpdateIndex:             0,
		Nodes:                   nodes,
		Edges:                   edges,
		StartSequence:           &start,
		ReleasedThroughSequence: &tail,
		BusinessPhase:           businessPhaseFor(deviceAction),
		AuthorizedSegments:      segments,
		TargetPose:              targetPose,
	}
	return order, int(tail), nil
}

// maxSegmentToSequence 返回授权段末端序号的最大值（releasedThroughSequence 上界）。
func maxSegmentToSequence(segments []*rcsv1.AuthorizedSegment) uint32 {
	var out uint32
	for _, s := range segments {
		if s.GetToSequence() > out {
			out = s.GetToSequence()
		}
	}
	return out
}

// poseUsable 判断位姿是否可用于订单节点：必须带地图与真实坐标。
// 全零坐标视为未标定（04 §2、23Q0 §2.2），不得作为默认值下发。
func poseUsable(p *rcsv1.Pose) bool {
	if p == nil || p.GetMapId() == "" {
		return false
	}
	return p.GetXM() != 0 || p.GetYM() != 0
}

// nodePoseUsable 在 poseUsable 之上要求坐标系（frameId）存在：订单节点位姿必须
// 能落到具体坐标系，否则无法用于线协议节点描述。
func nodePoseUsable(p *rcsv1.Pose) bool {
	return poseUsable(p) && p.GetFrameId() != ""
}

// vehiclePosition 读取车辆最新可信快照的图节点与位姿。
//
// R04：图节点优先取 lastNodeId（VDA 5050 调度位置基线），缺省回退位姿 frameId；
// 无快照、定位未初始化、缺少地图或坐标全零、或超出新鲜度阈值时返回空节点，
// 调用方必须拒绝下发（不得退化为站点或 0 坐标）。
func (w *Worker) vehiclePosition(ctx context.Context, vehicleID string) (string, *rcsv1.Pose, error) {
	var raw []byte
	err := w.st.db.QueryRow(ctx,
		`SELECT snapshot FROM rcs_core.device_states
		 WHERE site_id=$1 AND device_id=$2`, w.cfg.SiteID, vehicleID).Scan(&raw)
	if err == store.ErrNoRows {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var snap rcsv1.DeviceSnapshot
	if uerr := protojson.Unmarshal(raw, &snap); uerr != nil {
		return "", nil, status.Errorf(codes.Internal,
			"INTERNAL_ERROR: 设备快照解码失败: %v", uerr)
	}
	if fresh := snap.GetObservedAt(); fresh != nil && w.cfg.PositionMaxAge > 0 {
		if time.Since(fresh.AsTime()) > w.cfg.PositionMaxAge {
			return "", nil, nil // 定位过期：按未知处理，不允许用旧位姿编单
		}
	}
	pose := snap.GetPose()
	if !poseUsable(pose) {
		return "", nil, nil
	}
	node := snap.GetLastNodeId()
	if node == "" {
		node = pose.GetFrameId()
	}
	if node == "" {
		return "", nil, nil // 既无图节点也无坐标系：起点未知
	}
	if pose.FrameId == "" {
		// 兼容只上报 lastNodeId 的车型：用图节点补齐坐标系。
		pose = &rcsv1.Pose{
			MapId: pose.GetMapId(), FrameId: node,
			XM: pose.GetXM(), YM: pose.GetYM(), HeadingRad: pose.HeadingRad,
		}
	}
	return node, pose, nil
}

// nodePose 解析订单节点位姿：起点之外的地图几何尚未投影到核心时，以车辆可信
// 位姿占位（19 §4 记录的过渡态），只替换坐标系为节点 ID，绝不写 0 坐标。
func (w *Worker) nodePose(ctx context.Context, fallback *rcsv1.Pose, nodeID string) (*rcsv1.Pose, error) {
	if nodeID == "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"INVALID_REQUEST: %s 订单节点缺少节点 ID", orderErrTargetPose)
	}
	pose := &rcsv1.Pose{
		MapId:      fallback.GetMapId(),
		FrameId:    nodeID,
		XM:         fallback.GetXM(),
		YM:         fallback.GetYM(),
		HeadingRad: fallback.HeadingRad,
	}
	w.cfg.Logger.Warn("node geometry placeholder", "siteId", w.cfg.SiteID,
		"nodeId", nodeID, "basis", "vehicle-trusted-pose")
	return pose, nil
}

// directAuthorizedHop 返回 startNode→station 的已授权有向边；不存在即返回 false。
// 只认调度图登记的方向（禁止伪造 E- 边、禁止反向取边、禁止回退任意出边）。
func (w *Worker) directAuthorizedHop(ctx context.Context, startNode, station string) (graphHop, bool, error) {
	var hop graphHop
	err := w.st.db.QueryRow(ctx,
		`SELECT edge_id, start_node, end_node, cost_seconds, resource_id
		 FROM rcs_core.scheduling_graph
		 WHERE site_id=$1 AND start_node=$2 AND end_node=$3
		 ORDER BY cost_seconds, edge_id
		 LIMIT 1`, w.cfg.SiteID, startNode, station).
		Scan(&hop.EdgeID, &hop.StartNode, &hop.EndNode, &hop.Cost, &hop.ResourceID)
	if err == store.ErrNoRows {
		return graphHop{}, false, nil
	}
	if err != nil {
		return graphHop{}, false, err
	}
	return hop, true, nil
}

// authorizedFirstHop 返回 startNode→station 已授权路径上的首段（多跳时只取首段）。
//
// R04：路径只在“调度图登记边 + 该边资源已登记授权”的集合内搜索，找不到即视为
// 不可达；取首段而不是任意出边，保证续段授权归属仍由到达后重新授权决定
// （ACC-R04-00 多跳、Q-01）。
func (w *Worker) authorizedFirstHop(ctx context.Context, startNode, station string) (graphHop, bool, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT g.edge_id, g.start_node, g.end_node, g.cost_seconds, g.resource_id
		 FROM rcs_core.scheduling_graph g
		 JOIN rcs_core.resource_authorizations a
		   ON a.site_id=g.site_id AND a.physical_resource_id=g.resource_id
		 WHERE g.site_id=$1`, w.cfg.SiteID)
	if err != nil {
		return graphHop{}, false, err
	}
	defer rows.Close()
	out := make(map[string][]graphHop, 8)
	for rows.Next() {
		var hop graphHop
		if err := rows.Scan(&hop.EdgeID, &hop.StartNode, &hop.EndNode,
			&hop.Cost, &hop.ResourceID); err != nil {
			return graphHop{}, false, err
		}
		out[hop.StartNode] = append(out[hop.StartNode], hop)
	}
	if err := rows.Err(); err != nil {
		return graphHop{}, false, err
	}
	// 逐层广度优先：只用于判定“是否存在全授权路径”，并记住离开起点的首段。
	type step struct {
		node  string
		first graphHop
		has   bool
	}
	queue := []step{{node: startNode}}
	visited := map[string]bool{startNode: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, hop := range out[cur.node] {
			if visited[hop.EndNode] {
				continue
			}
			next := step{node: hop.EndNode, first: cur.first, has: cur.has}
			if !next.has {
				next.first, next.has = hop, true
			}
			if hop.EndNode == station {
				return next.first, true, nil
			}
			visited[hop.EndNode] = true
			queue = append(queue, next)
		}
	}
	return graphHop{}, false, nil
}

// resourceGrantVersion 读取边所经资源的当前授权版本（无父行按 0，仍可下发首段）。
func (w *Worker) resourceGrantVersion(ctx context.Context, resourceID string) (uint64, error) {
	if resourceID == "" {
		return 0, nil
	}
	var ver int64
	err := w.st.db.QueryRow(ctx,
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2`, w.cfg.SiteID, resourceID).Scan(&ver)
	if err == store.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return uint64(ver), nil
}

// RecordOrderAuthorization 持久化订单授权绑定（迁移 0024）：同一订单键重发时
// 覆盖为最新授权版本与位姿，任务与命令维度可查（R04 核对与对账证据）。
func (s *Store) RecordOrderAuthorization(ctx context.Context, siteID, orderKey, taskID,
	commandID string, taskVersion int64, order *rcsv1.RobotOrder, poseSource string) error {
	if orderKey == "" || order == nil {
		return nil
	}
	segments := make([]map[string]any, 0, len(order.GetAuthorizedSegments()))
	for _, seg := range order.GetAuthorizedSegments() {
		item := map[string]any{
			"segmentId":    seg.GetSegmentId(),
			"fromSequence": seg.GetFromSequence(),
			"toSequence":   seg.GetToSequence(),
			"entryNodeId":  seg.GetEntryNodeId(),
			"exitNodeId":   seg.GetExitNodeId(),
			"grantVersion": seg.GetGrantVersion(),
			"resourceIds":  seg.GetResourceIds(),
		}
		if seg.GetExpiresAt() != nil {
			item["expiresAt"] = seg.GetExpiresAt().AsTime().UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
		}
		segments = append(segments, item)
	}
	segmentsJSON, err := orderAuthJSON(segments)
	if err != nil {
		return err
	}
	pose := order.GetTargetPose()
	// R04：非起点节点位姿来自车辆可信位姿占位时必须可辨识，供现场排查与
	// enforce 模式 fail-closed（V1.2 地图几何投影后改为 map-geometry）。
	poseJSON, err := orderAuthJSON(map[string]any{
		"mapId": pose.GetMapId(), "frameId": pose.GetFrameId(),
		"xM": pose.GetXM(), "yM": pose.GetYM(), "headingRad": pose.GetHeadingRad(),
		"poseSource": poseSource, "stepPartial": orderStepPartial(order),
	})
	if err != nil {
		return err
	}
	grantVersion := uint64(0)
	for _, seg := range order.GetAuthorizedSegments() {
		if seg.GetGrantVersion() > grantVersion {
			grantVersion = seg.GetGrantVersion()
		}
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO rcs_core.order_authorization
		 (site_id, order_key, task_id, command_id, task_version,
		  authorized_segments, target_pose, authorization_version, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7::jsonb,$8,now())
		 ON CONFLICT (site_id, order_key) DO UPDATE
		 SET task_id=EXCLUDED.task_id, command_id=EXCLUDED.command_id,
		     task_version=EXCLUDED.task_version,
		     authorized_segments=EXCLUDED.authorized_segments,
		     target_pose=EXCLUDED.target_pose,
		     authorization_version=EXCLUDED.authorization_version,
		     updated_at=now()`,
		siteID, orderKey, taskID, commandID, taskVersion, segmentsJSON,
		poseJSON, int64(grantVersion))
	return err
}

// orderPoseSource 标注订单节点位姿来源：单节点订单直接使用车辆可信位姿；
// 多节点订单的后续节点当前为占位（地图几何尚未投影到核心，V1.2 改为 map-geometry）。
func orderPoseSource(order *rcsv1.RobotOrder) string {
	if order == nil {
		return ""
	}
	if len(order.GetNodes()) <= 1 {
		return "vehicle-trusted-pose"
	}
	return "placeholder"
}

// orderStepPartial 判断订单是否为“首段订单”（不含业务动作，到达段末等续段授权）。
func orderStepPartial(order *rcsv1.RobotOrder) bool {
	nodes := order.GetNodes()
	return len(nodes) > 0 && len(nodes[len(nodes)-1].GetActions()) == 0
}

// OrderAuthorizationPartial 返回订单键最近一次授权绑定是否为“首段订单”。
// 无授权绑定记录时按“非首段”处理（保守：不改变既有完成判定）。
func (s *Store) OrderAuthorizationPartial(ctx context.Context, siteID, orderKey string) (bool, error) {
	if orderKey == "" {
		return false, nil
	}
	var raw []byte
	err := s.db.QueryRow(ctx,
		`SELECT target_pose FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).Scan(&raw)
	if err == store.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var pose struct {
		StepPartial bool `json:"stepPartial"`
	}
	if uerr := json.Unmarshal(raw, &pose); uerr != nil {
		return false, nil
	}
	return pose.StepPartial, nil
}

// orderAuthJSON 序列化订单授权绑定（存储用 JSON，不参与线协议）。
func orderAuthJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
