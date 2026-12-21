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
	"reflect"
	"strconv"
	"strings"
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
	// orderErrSegmentEnd 表示已授权前缀的终点不是合法续段点（无法安全停车与重新授权）。
	orderErrSegmentEnd = "SEGMENT_END_NOT_CONTINUABLE"
	// orderErrGrantExpired 表示段资源的授权时窗已过期，不得按旧窗口下发。
	orderErrGrantExpired = "SEGMENT_AUTHORIZATION_EXPIRED"
	// orderErrPoseGeometry 表示节点只有占位位姿（地图几何未投影），现场模式拒发。
	orderErrPoseGeometry = "POSE_GEOMETRY_PLACEHOLDER"
)

// orderSegmentMaxDepth 限制首段追踪的最大跳数，避免环路与超长查询。
const orderSegmentMaxDepth = 32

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

// robotSegmentOrderKey 生成一步内第 seq 段的订单键：order_key 即段键
// （RO-<task>-<step>-s<N>，23Q0 §11）。同一段重试复用同一键，续段必须换新键，
// 不得用同一键覆盖已下发段的授权证据。
func robotSegmentOrderKey(taskID, stepKey string, seq int) string {
	if seq < 1 {
		seq = 1
	}
	return robotOrderKey(taskID, stepKey) + "-s" + strconv.Itoa(seq)
}

// orderSegmentSeq 从订单键解析段序号（-s<N> 后缀）；无后缀按首段 1 处理。
func orderSegmentSeq(orderKey string) int {
	idx := strings.LastIndex(orderKey, "-s")
	if idx < 0 {
		return 1
	}
	n, err := strconv.Atoi(orderKey[idx+2:])
	if err != nil || n < 1 {
		return 1
	}
	return n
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
	// WaitPointID 是该边段末的合法等待点（09 §1：wait_point_id）；只有段末为合法
	// 续段点时才允许把首段截止在该节点。
	WaitPointID string
}

// orderSegmentPlan 是订单首段计划：连续已授权前缀的节点链与边链。
type orderSegmentPlan struct {
	Nodes        []string
	Hops         []graphHop
	EndsAtTarget bool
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
	// D+A 分段授权（23Q0 §11）：order_key 即段键，先按“已授权的连续前缀”切出首段。
	// 只有空集（完全无已授权边）才拒绝；授权不覆盖全程是分段执行的正常入口。
	plan, reason, err := w.firstAuthorizedSegment(ctx, startNode, station)
	if err != nil {
		return nil, 0, err
	}
	if reason != "" {
		code := orderErrSegmentEnd
		if reason == "empty" {
			code = orderErrNoSegment
		}
		w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
			w.cfg.OrderContractMode, "rejected", code)
		return nil, 0, status.Errorf(codes.FailedPrecondition,
			"ROUTE_UNAVAILABLE: %s 节点 %s 到目标 %s 的已授权段不可用（%s），拒绝下发",
			code, startNode, station, reason)
	}
	nodes = append(nodes, &rcsv1.RouteNode{NodeId: startNode, Pose: startPose})
	posePlaceholder := false
	for _, hop := range plan.Hops {
		nextPose, perr := w.nodePose(ctx, startPose, hop.EndNode)
		if perr != nil {
			return nil, 0, perr
		}
		nodes = append(nodes, &rcsv1.RouteNode{NodeId: hop.EndNode, Pose: nextPose})
		edges = append(edges, &rcsv1.RouteEdge{
			EdgeId: hop.EdgeID, StartNodeId: hop.StartNode, EndNodeId: hop.EndNode,
			TravelDirection: rcsv1.RouteEdge_TRAVEL_DIRECTION_FORWARD,
		})
		posePlaceholder = true
	}
	// 授权段 = 本次已授权的连续前缀；资源授权版本取段内最大值，资源 ID 去重。
	grantVersion := uint64(0)
	resourceIDs := make([]string, 0, len(plan.Hops))
	seenResource := make(map[string]bool, len(plan.Hops))
	for _, hop := range plan.Hops {
		if hop.ResourceID == "" || seenResource[hop.ResourceID] {
			continue
		}
		seenResource[hop.ResourceID] = true
		expired, eerr := w.segmentGrantExpired(ctx, hop.ResourceID, vehicleID)
		if eerr != nil {
			return nil, 0, eerr
		}
		if expired {
			w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
				w.cfg.OrderContractMode, "rejected", orderErrGrantExpired)
			return nil, 0, status.Errorf(codes.FailedPrecondition,
				"SEGMENT_AUTHORIZATION_EXPIRED: 节点 %s→%s 的资源 %s 授权时窗已过期，拒绝下发",
				hop.StartNode, hop.EndNode, hop.ResourceID)
		}
		v, verr := w.resourceGrantVersion(ctx, hop.ResourceID)
		if verr != nil {
			return nil, 0, verr
		}
		if v > grantVersion {
			grantVersion = v
		}
		resourceIDs = append(resourceIDs, hop.ResourceID)
	}
	// 释放边界 = 首段末端序号（2×跳数）；单节点订单恒为 0。
	tail := uint32(2 * len(plan.Hops))
	segmentID := "SEG-" + startNode
	if len(plan.Hops) > 0 {
		segmentID = "SEG-" + plan.Hops[0].EdgeID
	}
	segments = append(segments, &rcsv1.AuthorizedSegment{
		SegmentId: segmentID, FromSequence: 0, ToSequence: tail,
		EntryNodeId: startNode, ExitNodeId: nodes[len(nodes)-1].GetNodeId(),
		GrantVersion: grantVersion, ResourceIds: resourceIDs,
	})

	// R04：非起点节点位姿目前来自车辆可信位姿占位（地图几何未投影到核心）。
	// 现场模式（enforce）必须 fail-closed：没有真实地图几何不得下发；observe 记录
	// “本应拒绝”台账后继续（兼容窗口，契约层成功判定不收窄）。
	if posePlaceholder {
		if w.enforceOrderContract() {
			w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
				w.cfg.OrderContractMode, "rejected", orderErrPoseGeometry)
			return nil, 0, status.Errorf(codes.FailedPrecondition,
				"POSE_GEOMETRY_UNAVAILABLE: %s 节点 %s 只有占位位姿（pose_source=placeholder），"+
					"现场模式拒绝下发订单；需先投影地图几何",
				orderErrPoseGeometry, nodes[len(nodes)-1].GetNodeId())
		}
		w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
			w.cfg.OrderContractMode, "would_reject", orderErrPoseGeometry)
	}

	targetPose := nodes[len(nodes)-1].GetPose()
	if !nodePoseUsable(targetPose) {
		// R04：目标位姿缺失/全零视为未标定，拒绝下发（禁止 0 坐标兜底）。
		return nil, 0, status.Errorf(codes.FailedPrecondition,
			"POSITION_UNKNOWN: %s 目标节点 %s 缺少可信位姿", orderErrTargetPose,
			nodes[len(nodes)-1].GetNodeId())
	}
	// 动作只挂在首段终点且首段已到目标站点时：部分授权段只执行移动，不提前执行
	// 取放动作（B-04：动作绝不挂到非目标节点）。
	if plan.EndsAtTarget {
		actionParams := vehicleActionParams(deviceAction, params)
		actionStruct, err := structpb.NewStruct(actionParams)
		if err != nil {
			return nil, 0, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: 机器人动作参数非法: %v", err)
		}
		last := nodes[len(nodes)-1]
		last.Actions = []*rcsv1.DeviceAction{{
			ActionId:     "cmd-" + it.intentID,
			ActionType:   nodeActionTypeFor(deviceAction),
			BlockingType: rcsv1.DeviceAction_BLOCKING_TYPE_HARD,
			Parameters:   actionStruct,
		}}
	}

	segSeq, err := w.nextSegmentSeq(ctx, taskID, it.stepKey, startNode)
	if err != nil {
		return nil, 0, err
	}
	phase := rcsv1.BusinessPhase_BUSINESS_PHASE_TRAVEL
	if plan.EndsAtTarget {
		phase = businessPhaseFor(deviceAction)
	}
	start := uint32(0)
	order := &rcsv1.RobotOrder{
		RobotOrderKey:           robotSegmentOrderKey(taskID, it.stepKey, segSeq),
		UpdateIndex:             0,
		Nodes:                   nodes,
		Edges:                   edges,
		StartSequence:           &start,
		ReleasedThroughSequence: &tail,
		BusinessPhase:           phase,
		AuthorizedSegments:      segments,
		TargetPose:              targetPose,
	}
	return order, int(tail), nil
}

// firstAuthorizedSegment 追踪从 startNode 出发的已授权连续前缀：
//   - 能到达目标站点时返回全程（首段即到站，动作可挂终点）；
//   - 否则返回最靠近起点、段末为合法等待点（wait_point_id == end_node）的前缀，
//     供 D+A 按段执行并在段末重新授权；
//   - 完全没有出边返回 reason="empty"；有出边但无合法段末返回
//     reason="end_not_continuable"。
func (w *Worker) firstAuthorizedSegment(ctx context.Context, startNode, station string) (orderSegmentPlan, string, error) {
	if startNode == station {
		return orderSegmentPlan{Nodes: []string{startNode}, EndsAtTarget: true}, "", nil
	}
	type walk struct {
		node  string
		nodes []string
		hops  []graphHop
	}
	visited := map[string]bool{startNode: true}
	frontier := []walk{{node: startNode, nodes: []string{startNode}}}
	var fallback *orderSegmentPlan
	hasEdge := false
	for depth := 0; depth < orderSegmentMaxDepth && len(frontier) > 0; depth++ {
		next := make([]walk, 0, len(frontier))
		for _, cur := range frontier {
			hops, err := w.outgoingHops(ctx, cur.node)
			if err != nil {
				return orderSegmentPlan{}, "", err
			}
			for _, hop := range hops {
				hasEdge = true
				if visited[hop.EndNode] {
					continue
				}
				nodes := append(append([]string(nil), cur.nodes...), hop.EndNode)
				path := append(append([]graphHop(nil), cur.hops...), hop)
				if hop.EndNode == station {
					return orderSegmentPlan{Nodes: nodes, Hops: path, EndsAtTarget: true}, "", nil
				}
				if fallback == nil && hop.WaitPointID == hop.EndNode {
					fallback = &orderSegmentPlan{Nodes: nodes, Hops: path}
				}
				visited[hop.EndNode] = true
				next = append(next, walk{node: hop.EndNode, nodes: nodes, hops: path})
			}
		}
		frontier = next
	}
	if fallback != nil {
		return *fallback, "", nil
	}
	if !hasEdge {
		return orderSegmentPlan{}, "empty", nil
	}
	return orderSegmentPlan{}, "end_not_continuable", nil
}

// outgoingHops 读取节点的全部已授权出边（按代价与边 ID 稳定排序）。
func (w *Worker) outgoingHops(ctx context.Context, node string) ([]graphHop, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT edge_id, start_node, end_node, cost_seconds, resource_id, wait_point_id
		 FROM rcs_core.scheduling_graph
		 WHERE site_id=$1 AND start_node=$2
		 ORDER BY cost_seconds, edge_id`, w.cfg.SiteID, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []graphHop
	for rows.Next() {
		var hop graphHop
		if err := rows.Scan(&hop.EdgeID, &hop.StartNode, &hop.EndNode, &hop.Cost,
			&hop.ResourceID, &hop.WaitPointID); err != nil {
			return nil, err
		}
		out = append(out, hop)
	}
	return out, rows.Err()
}

// segmentGrantExpired 判断段资源是否存在已过期但仍处活动态的预约时窗。
func (w *Worker) segmentGrantExpired(ctx context.Context, resourceID, vehicleID string) (bool, error) {
	if resourceID == "" {
		return false, nil
	}
	var expired bool
	err := w.st.db.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM rcs_core.resource_reservations
		   WHERE site_id=$1 AND physical_resource_id=$2 AND vehicle_id=$3
		     AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED')
		     AND window_end <= now())`,
		w.cfg.SiteID, resourceID, vehicleID).Scan(&expired)
	if err != nil {
		return false, err
	}
	return expired, nil
}

// nextSegmentSeq 计算当前起点对应的段序号：已登记段中“段末 == 当前起点”的条数 + 1。
// 同段重试仍落在同一序号（订单键稳定）；车辆到段末后自动推进为新段键。
func (w *Worker) nextSegmentSeq(ctx context.Context, taskID, stepKey, startNode string) (int, error) {
	prefix := robotOrderKey(taskID, stepKey) + "-s"
	rows, err := w.st.db.Query(ctx,
		`SELECT authorized_segments FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 AND order_key LIKE $3
		 ORDER BY created_at`, w.cfg.SiteID, taskID, prefix+"%")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	seq := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		var segments []struct {
			ExitNodeID string `json:"exitNodeId"`
		}
		if json.Unmarshal(raw, &segments) != nil {
			continue
		}
		for _, seg := range segments {
			if seg.ExitNodeID == startNode {
				seq++
				break
			}
		}
	}
	return seq + 1, rows.Err()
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
		// R02：与订单一致记录期望地图版本，供事后核对与不可变校验。
		"mapRevision": pose.GetMapRevision(),
		"poseSource":  poseSource,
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
	// R04-03：已产生发送尝试或终态结果的段行属于“已下发的执行证据”，重编译绝不
	// 能覆盖其 target_pose / 授权段集合，否则证据与车端实际执行的订单不一致。
	// 同内容重放按幂等放行（且不再写库，避免下一 tick 覆盖段行时间戳/段状态）；
	// 段序号与订单键后缀不一致、或内容不同，一律拒绝。
	segSeq := orderSegmentSeq(orderKey)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var (
		curPose, curSegments string
		curSeq               int
		attempts             int
		resultState          *string
	)
	err = tx.QueryRow(ctx,
		`SELECT oa.target_pose::text, oa.authorized_segments::text, oa.segment_seq,
		        (SELECT count(*) FROM rcs_core.send_attempts sa
		          WHERE sa.site_id=oa.site_id AND sa.command_id=oa.command_id),
		        (SELECT ci.result_state FROM rcs_core.command_intents ci
		          WHERE ci.site_id=oa.site_id AND ci.command_id=oa.command_id LIMIT 1)
		 FROM rcs_core.order_authorization oa
		 WHERE oa.site_id=$1 AND oa.order_key=$2 FOR UPDATE`,
		siteID, orderKey).Scan(&curPose, &curSegments, &curSeq, &attempts, &resultState)
	if err != nil && err != store.ErrNoRows {
		return err
	}
	if err == nil {
		if curSeq != segSeq {
			return status.Errorf(codes.FailedPrecondition,
				"SEGMENT_STATE_CONFLICT: 订单键 %s 的段序号 %d 与已登记段状态 %d 不一致",
				orderKey, segSeq, curSeq)
		}
		if orderAuthJSONEqual(curPose, poseJSON) && orderAuthJSONEqual(curSegments, segmentsJSON) {
			// 同一段重编译结果未变化：不覆盖段行（段证据与段状态保持不变）。
			return nil
		}
		if attempts > 0 || resultState != nil {
			return status.Errorf(codes.FailedPrecondition,
				"SEGMENT_AUTHORIZATION_IMMUTABLE: 订单 %s 已下发（尝试 %d 次），"+
					"授权段与目标位姿不可被重编译覆盖；请为新版本另起订单键",
				orderKey, attempts)
		}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.order_authorization
		 (site_id, order_key, task_id, command_id, task_version,
		  authorized_segments, target_pose, authorization_version, segment_seq, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7::jsonb,$8,$9,now())
		 ON CONFLICT (site_id, order_key) DO UPDATE
		 SET task_id=EXCLUDED.task_id, command_id=EXCLUDED.command_id,
		     task_version=EXCLUDED.task_version,
		     authorized_segments=EXCLUDED.authorized_segments,
		     target_pose=EXCLUDED.target_pose,
		     authorization_version=EXCLUDED.authorization_version,
		     segment_seq=EXCLUDED.segment_seq,
		     updated_at=now()`,
		siteID, orderKey, taskID, commandID, taskVersion, segmentsJSON,
		poseJSON, int64(grantVersion), segSeq); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// orderAuthJSONEqual 比较两段授权 JSON 的语义等价（jsonb 文本格式与键序不保证一致）。
func orderAuthJSONEqual(a, b string) bool {
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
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

// orderAuthJSON 序列化订单授权绑定（存储用 JSON，不参与线协议）。
func orderAuthJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
