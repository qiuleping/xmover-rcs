package core

// 类型化机器人订单构造（D11/R1，R04 修复）：工作者把 WMS 动作步骤编译为
// RobotOrder，订单级序号、释放边界与业务阶段按冻结契约下发，适配器据此生成
// VDA 5050 2.1.0、3.0.1 或 XMover EP 2.0.0 报文。
//
// R04 安全不变量（23P0验收断言清单 I04）：订单只来自已授权路径。
//   - 边只取调度图的有向边，禁止「E-起终点」伪边，禁止无向反向取边；
//   - 起点必须来自车辆最新可信位姿，定位未知/过期一律拒绝，不得退化为站点；
//   - 节点位姿必须来自激活发布投影到执行域的地图几何（迁移 0026 的
//     map_node_poses，pose_source=map），禁止 0 坐标与车辆位姿占位；
//     几何缺失时 observe/enforce 两种模式一律 fail-closed（POSE_GEOMETRY_UNAVAILABLE）；
//   - 订单只覆盖本次授权段（D-01：普通路段按订单执行），释放边界 = 授权段末端序号，
//     未授权节点不进入订单；多跳时每段到达段末后申请下一段授权（D+A，23Q0 §10），
//     每段使用独立 order_key，段成功只确认本段、不判任务成功；
//   - 授权段与目标位姿随订单键持久化（迁移 0024/0026），供事后核对与对账。

import (
	"context"
	"encoding/json"
	"errors"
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
	// orderErrPoseGeometry 表示节点位姿缺少地图几何（未投影或激活版本不含该节点）：
	// observe 与 enforce 都 fail-closed，不再用车辆可信位姿占位下发。
	orderErrPoseGeometry = "POSE_GEOMETRY_UNAVAILABLE"
	// orderErrSegmentHold 表示下一段授权当前不可得（容量/保护/状态不满足）：
	// 任务保持 RUNNING、限频告警、不重发，等条件恢复后再申请。
	orderErrSegmentHold = "SEGMENT_UNAVAILABLE"
	// orderErrSegmentEnd 表示已规划段的终点不是合法续段点（无法安全停车并重新授权）。
	orderErrSegmentEnd = "SEGMENT_END_NOT_CONTINUABLE"
	// orderErrGrantRenewed 是已下发段授权证据原地续期的台账原因码（授权窗口过期重建）。
	orderErrGrantRenewed = "GRANT_WINDOW_RENEWED"
)

// segmentPoseSourceMap 是订单位姿来源：激活发布投影到执行域的地图几何。
const segmentPoseSourceMap = "map"

// segmentPoseSourceLegacy 是历史占位位姿来源（V1.2 前的多余跳订单）：
// 在途订单命中该来源时冻结对账，不重发、不放大无几何外发风险。
const segmentPoseSourceLegacy = "placeholder"

// segmentPlan 是一次订单编译对应的续段计划（D+A）：每段独立 order_key，
// 段序号与段状态随订单键落库，旧段证据不被下一段覆盖。
type segmentPlan struct {
	Seq          int
	OrderKey     string
	StepKey      string
	Partial      bool
	FromNode     string
	ToNode       string
	ResourceID   string
	GrantVersion uint64
}

// robotOrderPlan 是订单编译结果：订单、计划尾序号与续段计划。
type robotOrderPlan struct {
	Order      *rcsv1.RobotOrder
	Planned    int
	Segment    segmentPlan
	PoseSource string
}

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

// robotOrderKey 生成任务步骤第 seq 段的稳定机器人订单键（同一段重试保持不变）。
// D+A：每段使用新 order_key，避免下一段覆盖上一段的步骤证据与序号状态。
func robotOrderKey(taskID, stepKey string, seq int) string {
	if seq <= 1 {
		return "RO-" + taskID + "-" + stepKey + "-s1"
	}
	return "RO-" + taskID + "-" + stepKey + "-s" + strconv.Itoa(seq)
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
	EdgeID       string
	StartNode    string
	EndNode      string
	Cost         float64
	ResourceID   string
	WaitPointID  string
	WaitCapacity int32
}

// robotOrderForIntent 为机器人命令意图构造类型化订单：起点取调用方传入的车辆可信
// 位姿快照（与段末判定同一快照），目的地取下一段可执行有向段（D+A：到段末再申请
// 下一段），动作只在最后一段真正到达任务站点时挂到终点节点。
// 返回订单、计划尾序号与续段计划；授权/几何/定位证据缺失一律拒绝下发。
func (w *Worker) robotOrderForIntent(ctx context.Context, taskID, vehicleID string,
	it *workerIntent, deviceAction string, params map[string]any,
	startNode string, startPose *rcsv1.Pose) (*robotOrderPlan, error) {
	station, _ := intentStation(params)
	if station == "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: %s 机器人动作缺少目标站点", orderErrStationMissing)
	}
	if startNode == "" || !poseUsable(startPose) {
		// R04：起点定位未知不得退化为站点，否则订单会把车辆“凭空”放到目标站点。
		w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
			w.cfg.OrderContractMode, "rejected", orderErrStartUnknown)
		return nil, status.Errorf(codes.FailedPrecondition,
			"POSITION_UNKNOWN: %s 车辆 %s 缺少可信位姿，拒绝下发订单", orderErrStartUnknown, vehicleID)
	}
	plan, err := w.nextSegmentPlan(ctx, taskID, it, startNode)
	if err != nil {
		return nil, err
	}
	nodes := make([]*rcsv1.RouteNode, 0, 2)
	edges := make([]*rcsv1.RouteEdge, 0, 1)
	segments := make([]*rcsv1.AuthorizedSegment, 0, 1)
	if startNode == station {
		// 起点即目标：单节点订单。R02/R04：节点位姿同样只取地图几何，不得直接用
		// 车辆可信位姿（车辆位姿可能来自旧地图或未标定，不能作为执行几何）。
		pose, perr := w.mapNodePose(ctx, startNode)
		if perr != nil {
			return nil, w.rejectPoseGeometry(ctx, taskID, it, startNode, perr)
		}
		plan.FromNode, plan.ToNode = startNode, startNode
		plan.Partial = false
		nodes = append(nodes, &rcsv1.RouteNode{NodeId: startNode, Pose: pose})
		segments = append(segments, &rcsv1.AuthorizedSegment{
			SegmentId: "SEG-" + startNode, FromSequence: 0, ToSequence: 0,
			EntryNodeId: startNode, ExitNodeId: startNode,
		})
	} else {
		// D+A：下一段按“已授权前缀”编译：只要存在可执行前缀就编首段，走到第一个
		// 合法续段点（等待点）或目标站点为止；整条路线不可达不再等同于空集。
		path, perr := w.nextSegmentPath(ctx, taskID, vehicleID, it, startNode, station)
		if perr != nil {
			return nil, perr
		}
		// 段末未达任务站点时只移动；这里先按路径逐跳校验授权时窗与资源授权，
		// 再统一落节点、边与授权段（多跳前缀在同一段内连续执行）。
		resources := make([]string, 0, len(path))
		seenResource := make(map[string]bool, len(path))
		var grantVersion uint64
		for i, hop := range path {
			// 段末等待位只由最后一跳占用：中间走廊节点不得重复申请同一等待点容量，
			// 否则多跳前缀会在自己的段末等待点上撞容量。
			grantHop := hop
			if i != len(path)-1 {
				grantHop.WaitPointID, grantHop.WaitCapacity = "", 0
			}
			ver, gerr := w.ensureSegmentAuthorization(ctx, taskID, vehicleID, it, grantHop)
			if gerr != nil {
				return nil, gerr
			}
			if ver > grantVersion {
				grantVersion = ver
			}
			nextPose, nperr := w.mapNodePose(ctx, hop.EndNode)
			if nperr != nil {
				// D+A：几何缺失在 observe/enforce 两种模式都 fail-closed。
				return nil, w.rejectPoseGeometry(ctx, taskID, it, hop.EndNode, nperr)
			}
			if i == 0 {
				// 起点位姿按 23Q0 §11.3 取车辆可信快照，但携带本单同一地图版本。
				startPose.MapRevision = nextPose.GetMapRevision()
				nodes = append(nodes, &rcsv1.RouteNode{NodeId: startNode, Pose: startPose})
			}
			nodes = append(nodes, &rcsv1.RouteNode{NodeId: hop.EndNode, Pose: nextPose})
			edges = append(edges, &rcsv1.RouteEdge{
				EdgeId: hop.EdgeID, StartNodeId: hop.StartNode, EndNodeId: hop.EndNode,
				TravelDirection: rcsv1.RouteEdge_TRAVEL_DIRECTION_FORWARD,
			})
			if hop.ResourceID != "" && !seenResource[hop.ResourceID] {
				seenResource[hop.ResourceID] = true
				resources = append(resources, hop.ResourceID)
			}
		}
		lastHop := path[len(path)-1]
		plan.FromNode, plan.ToNode = path[0].StartNode, lastHop.EndNode
		plan.ResourceID = lastHop.ResourceID
		plan.GrantVersion = grantVersion
		plan.Partial = lastHop.EndNode != station
		tailSeq := uint32(2 * len(path))
		segment := &rcsv1.AuthorizedSegment{
			SegmentId: "SEG-" + path[0].EdgeID, FromSequence: 0, ToSequence: tailSeq,
			EntryNodeId: path[0].StartNode, ExitNodeId: lastHop.EndNode,
			GrantVersion: grantVersion,
		}
		if len(resources) > 0 {
			segment.ResourceIds = resources
		}
		segments = append(segments, segment)
	}

	targetPose := nodes[len(nodes)-1].GetPose()
	if !nodePoseUsable(targetPose) {
		// R04：目标位姿缺失/全零视为未标定，拒绝下发（禁止 0 坐标兜底）。
		return nil, status.Errorf(codes.FailedPrecondition,
			"POSITION_UNKNOWN: %s 目标节点 %s 缺少可信位姿", orderErrTargetPose,
			nodes[len(nodes)-1].GetNodeId())
	}
	// 段末未达任务站点（partial）：不挂业务动作，到达段末后申请下一段授权；
	// 只有真正到达任务站点的最后一段才把取货/放货动作挂到终点节点。
	if !plan.Partial {
		actionParams := vehicleActionParams(deviceAction, params)
		actionStruct, err := structpb.NewStruct(actionParams)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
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
	// 释放边界只覆盖本段：未授权续段必须在到达后重新授权。
	tail := maxSegmentToSequence(segments)
	if len(edges) > 0 {
		tail = uint32(2 * (len(nodes) - 1))
	}
	// R02：订单声明目标节点的地图版本（与 targetPose 同源，来自 map_node_poses 的
	// 激活清单版本）。车端须在状态 maps[] 中声明同 mapId 的同版本，否则完成判定
	// 回退 UNKNOWN（ACC-R02-03）；地图未声明版本时为空=能力 N/A，不构成匹配证据。
	// R02/Q-10：收紧窗口内（本任务已登记段订单且激活清单声明版本）订单必须声明
	// mapRevision，否则车端无法核对“这一单用哪版地图编的”。拒绝发生在
	// RecordOrderAuthorization 之前：不写授权、不写发送尝试、不调适配器。
	if required, rerr := w.orderRevisionRequired(ctx, taskID); rerr != nil {
		return nil, rerr
	} else if required && targetPose.GetMapRevision() == "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"MAP_REVISION_MISSING: 任务 %s 已登记段订单但激活清单未声明地图版本，"+
				"拒绝下发无法核对地图版本的订单", taskID)
	}
	order := &rcsv1.RobotOrder{
		RobotOrderKey:           plan.OrderKey,
		UpdateIndex:             0,
		Nodes:                   nodes,
		Edges:                   edges,
		StartSequence:           &start,
		ReleasedThroughSequence: &tail,
		BusinessPhase:           businessPhaseFor(deviceAction),
		AuthorizedSegments:      segments,
		TargetPose:              targetPose,
		MapRevision:             targetPose.GetMapRevision(),
	}
	return &robotOrderPlan{
		Order: order, Planned: int(tail), Segment: plan,
		PoseSource: orderPoseSource(order, plan),
	}, nil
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

// errPoseGeometryMissing 表示节点在当前激活发布里没有可用的地图几何。
var errPoseGeometryMissing = errors.New("map node pose missing")

// orderRevisionRequired 判定本任务是否“要求订单声明地图版本”（R02/Q-10 收紧口径）：
// 只要本次激活清单声明了 versions.mapRevision 就要求（首单同样生效），清单为空才
// 走 legacy 不要求。段订单登记（segment_seq）只作辅助证据，绝不能作为首单前置：
// 新任务第一单还没有 order_authorization 行，用它当条件会放过首单空 revision。
func (w *Worker) orderRevisionRequired(ctx context.Context, taskID string) (bool, error) {
	var revision string
	err := w.st.db.QueryRow(ctx,
		`SELECT COALESCE(a.manifest->'versions'->>'mapRevision','')
		 FROM rcs_core.active_activation aa
		 LEFT JOIN rcs_core.activations a
		   ON a.site_id=aa.site_id AND a.activation_id=aa.activation_id
		 WHERE aa.site_id=$1`, w.cfg.SiteID).Scan(&revision)
	if err != nil && err != store.ErrNoRows {
		return false, err
	}
	return revision != "", nil
}

// mapNodePose 读取节点在当前激活发布中的真实几何（迁移 0026 的 map_node_poses）。
//
// D+A：位姿只来自地图投影，不再以车辆可信位姿占位（单节点订单同样如此）；当前
// 激活版本不含该节点、坐标为 0 或缺少地图/坐标系时一律返回 errPoseGeometryMissing，
// 由调用方 fail-closed（observe 与 enforce 都拒绝下发）。地图版本随位姿一起返回，
// 订单声明它，车端 maps[] 声明的版本必须与之一致（R02 ACC-R02-03）。
func (w *Worker) mapNodePose(ctx context.Context, nodeID string) (*rcsv1.Pose, error) {
	if nodeID == "" {
		return nil, errPoseGeometryMissing
	}
	// 1) 按当前激活解析节点所属地图：单图站点唯一；多地图站点同节点多图时拒绝，
	//    必须由订单/路由显式携带 mapId（23Q0 §11.10：core 不猜节点→地图）。
	var activationID string
	if err := w.st.db.QueryRow(ctx,
		`SELECT activation_id FROM rcs_core.active_activation WHERE site_id=$1`,
		w.cfg.SiteID).Scan(&activationID); err == store.ErrNoRows {
		return nil, errPoseGeometryMissing
	} else if err != nil {
		return nil, err
	}
	rows, err := w.st.db.Query(ctx,
		`SELECT DISTINCT map_id FROM rcs_core.map_node_poses
		 WHERE site_id=$1 AND activation_id=$2 AND node_id=$3
		 ORDER BY map_id`, w.cfg.SiteID, activationID, nodeID)
	if err != nil {
		return nil, err
	}
	var mapIDs []string
	for rows.Next() {
		var mapID string
		if err := rows.Scan(&mapID); err != nil {
			rows.Close()
			return nil, err
		}
		mapIDs = append(mapIDs, mapID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(mapIDs) == 0 {
		return nil, errPoseGeometryMissing
	}
	if len(mapIDs) > 1 {
		return nil, status.Errorf(codes.FailedPrecondition,
			"POSE_MAP_AMBIGUOUS: 节点 %s 在当前激活中属于多张地图 %v，订单必须显式指定 mapId",
			nodeID, mapIDs)
	}
	mapID := mapIDs[0]

	var frameID string
	var mapRevision *string
	var x, y, heading float64
	// 2) 四列精确查（站点+激活+地图+节点），不做“取最新一行”。
	//    地图版本回退链：投影列 → 激活清单 versions.mapRevision → 不可变 releaseId。
	err = w.st.db.QueryRow(ctx,
		`SELECT p.frame_id, p.x_m, p.y_m, p.heading_rad,
		        COALESCE(NULLIF(p.map_revision,''),
		                 NULLIF(a.manifest->'versions'->>'mapRevision',''))
		 FROM rcs_core.map_node_poses p
		 JOIN rcs_core.active_activation aa
		   ON aa.site_id=p.site_id AND aa.activation_id=p.activation_id
		 LEFT JOIN rcs_core.activations a
		   ON a.site_id=p.site_id AND a.activation_id=p.activation_id
		 WHERE p.site_id=$1 AND p.activation_id=$2 AND p.map_id=$3 AND p.node_id=$4`,
		w.cfg.SiteID, activationID, mapID, nodeID).
		Scan(&frameID, &x, &y, &heading, &mapRevision)
	if err == store.ErrNoRows {
		return nil, errPoseGeometryMissing
	}
	if err != nil {
		return nil, err
	}
	if frameID == "" {
		frameID = nodeID
	}
	// 地图版本只取“真实版本证据”：投影列 → 激活清单 versions.mapRevision。
	// 不再用不可变 releaseId 冒充 revision（releaseId 是发布身份，不是地图内容版本）；
	// 两者都缺失时保持空，订单不声明版本，车端无法核对时判定按能力 N/A/UNKNOWN 处理。
	revision := ""
	if mapRevision != nil {
		revision = *mapRevision
	}
	pose := &rcsv1.Pose{MapId: mapID, MapRevision: revision, FrameId: frameID,
		XM: x, YM: y, HeadingRad: &heading}
	if !nodePoseUsable(pose) {
		return nil, errPoseGeometryMissing
	}
	return pose, nil
}

// rejectPoseGeometry 记录几何缺失台账并返回 fail-closed 错误（D+A）：observe 记
// “本应拒绝”，enforce 记“已拒绝”，两种模式都不外发订单。
func (w *Worker) rejectPoseGeometry(ctx context.Context, taskID string, it *workerIntent,
	nodeID string, cause error) error {
	ledger := "would_reject"
	if w.enforceOrderContract() {
		ledger = "rejected"
	}
	w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
		w.cfg.OrderContractMode, ledger, orderErrPoseGeometry)
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	return status.Errorf(codes.FailedPrecondition,
		"POSE_GEOMETRY_UNAVAILABLE: %s 节点 %s 缺少地图几何（map_node_poses 未投影），"+
			"两种契约模式都拒绝下发订单；请先激活含该节点位姿的地图发布（%s）",
		orderErrPoseGeometry, nodeID, msg)
}

// nextSegmentPath 返回从 startNode 出发、到第一个合法续段点（等待点）或目标站点
// 为止的已授权前缀路径（一跳或多跳）。
//
// 触发条件是“存在已授权前缀”，不是“整条路线不可达”：路径先由调度器的路径策略
// 给出（域冻结、机型限制、封路、等待点与冲突组容量同口径），规划器给不出路线时
// 退回沿已授权出边贪心跳，直到第一个合法等待点。完全没有可执行出边才按空集拒绝
// （NO_AUTHORIZED_SEGMENT）；走廊走尽仍无合法等待点按段末不可续拒绝。
func (w *Worker) nextSegmentPath(ctx context.Context, taskID, vehicleID string,
	it *workerIntent, startNode, station string) ([]graphHop, error) {
	const maxHops = 32
	if w.sched == nil {
		return nil, status.Error(codes.FailedPrecondition,
			"ROUTE_PLANNER_UNAVAILABLE: 未配置调度器，无法按调度口径规划续段")
	}
	machineType, err := w.vehicleMachineType(ctx, vehicleID)
	if err != nil {
		return nil, err
	}
	path := make([]graphHop, 0, 2)
	visited := map[string]bool{startNode: true}
	node := startNode
	for len(path) < maxHops {
		hop, found, herr := w.plannedHop(ctx, taskID, vehicleID, node, station)
		if herr != nil {
			return nil, herr
		}
		if !found {
			// 规划器不可达：按已授权前缀贪心继续，不许用“整条路线不可达”当作空集。
			greedy, ok, gerr := w.greedyPrefixHop(ctx, node, machineType, station)
			if gerr != nil {
				return nil, gerr
			}
			if !ok {
				return nil, w.rejectNoContinuation(ctx, taskID, it, node, machineType,
					len(path) == 0)
			}
			hop = greedy
		}
		path = append(path, hop)
		// 段末：目标站点或合法等待点（wait_point_id == end_node）都可安全收尾。
		if hop.EndNode == station || hop.WaitPointID == hop.EndNode {
			return path, nil
		}
		if visited[hop.EndNode] {
			return nil, w.rejectNoContinuation(ctx, taskID, it, hop.EndNode, machineType, false)
		}
		visited[hop.EndNode] = true
		node = hop.EndNode
	}
	return nil, w.rejectNoContinuation(ctx, taskID, it, node, machineType, false)
}

// plannedHop 用调度器路径策略取 node→station 的下一跳；Found=false 且 NoRoute
// 表示规划器认为不可达（由调用方退回授权前缀贪心），其余不可得按续段保持处理。
func (w *Worker) plannedHop(ctx context.Context, taskID, vehicleID, node,
	station string) (graphHop, bool, error) {
	segment, err := w.sched.PlanContinuationSegment(ctx, w.cfg.SiteID, taskID,
		vehicleID, node, station)
	if err != nil {
		return graphHop{}, false, err
	}
	if !segment.Found {
		if segment.NoRoute && !segment.Blocked {
			// 真正图上不可达：由调用方回退“已授权前缀”，不当作空集。
			return graphHop{}, false, nil
		}
		// 规划不可得（域冻结/机型不符/封路/容量不足）：按续段不可得保持 RUNNING，
		// 限频告警、不重发，等条件恢复后重新申请（不是任务失败）。
		return graphHop{}, false, status.Errorf(codes.FailedPrecondition,
			"SEGMENT_UNAVAILABLE: %s 节点 %s 到目标 %s 的下一段规划不可得（%s）",
			orderErrSegmentHold, node, station, segment.Reason)
	}
	if segment.Arrived {
		return graphHop{}, false, nil
	}
	hop := segment.Hop
	hop.WaitPointID, hop.WaitCapacity = segment.WaitPointID, segment.WaitCapacity
	return hop, true, nil
}

// rejectNoContinuation 按“空集 / 走廊无合法等待点”给出明确业务码并记拒绝台账。
func (w *Worker) rejectNoContinuation(ctx context.Context, taskID string, it *workerIntent,
	node, machineType string, firstNode bool) error {
	if firstNode {
		hasEdge, err := w.hasOutgoingEdges(ctx, node, machineType)
		if err != nil {
			return err
		}
		if !hasEdge {
			w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
				w.cfg.OrderContractMode, "rejected", orderErrNoSegment)
			return status.Errorf(codes.FailedPrecondition,
				"ROUTE_UNAVAILABLE: %s 节点 %s 没有本车型可执行的已授权出边（空集），"+
					"拒绝构造伪边或跨段订单", orderErrNoSegment, node)
		}
	}
	w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
		w.cfg.OrderContractMode, "rejected", orderErrSegmentEnd)
	return status.Errorf(codes.FailedPrecondition,
		"ROUTE_UNAVAILABLE: %s 节点 %s 的已授权前缀走尽仍无合法续段点（等待点），拒绝下发",
		orderErrSegmentEnd, node)
}

// hasOutgoingEdges 判断节点是否还有本车型可通行的已授权出边
// （用于区分“空集”与“走廊走尽仍无等待点”）。
func (w *Worker) hasOutgoingEdges(ctx context.Context, node, machineType string) (bool, error) {
	var exists bool
	err := w.st.db.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM rcs_core.scheduling_graph
		   WHERE site_id=$1 AND start_node=$2
		     AND ($3='' OR machine_type IS NULL OR machine_type='' OR machine_type=$3))`,
		w.cfg.SiteID, node, machineType).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}

// greedyPrefixHop 在“目标整体不可达”时沿已授权出边贪心取下一跳：优先取段末
// 即合法等待点的边，其次按代价最小；只允许本车型通行，并要求该边终点仍可到达
// 目标站点（反向可达性、忽略封路），避免把车送到反方向等待点。目标节点完全
// 不在图上时不做方向约束（此时只能按等待点拓扑前进）。
func (w *Worker) greedyPrefixHop(ctx context.Context, node, machineType,
	station string) (graphHop, bool, error) {
	var hop graphHop
	err := w.st.db.QueryRow(ctx,
		`WITH RECURSIVE reach(node) AS (
		     SELECT $3::text
		   UNION
		     SELECT sg.start_node FROM rcs_core.scheduling_graph sg
		       JOIN reach r ON sg.end_node = r.node
		      WHERE sg.site_id=$1
		        AND ($2='' OR sg.machine_type IS NULL OR sg.machine_type='' OR sg.machine_type=$2)
		 )
		 SELECT edge_id, start_node, end_node, cost_seconds, resource_id,
		        wait_point_id, wait_capacity
		 FROM rcs_core.scheduling_graph sg
		 WHERE sg.site_id=$1 AND sg.start_node=$4
		   AND ($2='' OR sg.machine_type IS NULL OR sg.machine_type='' OR sg.machine_type=$2)
		   AND ((SELECT count(*) FROM reach) <= 1 OR sg.end_node IN (SELECT node FROM reach))
		 ORDER BY (sg.wait_point_id = sg.end_node) DESC, sg.cost_seconds, sg.edge_id
		 LIMIT 1`, w.cfg.SiteID, machineType, station, node).
		Scan(&hop.EdgeID, &hop.StartNode, &hop.EndNode, &hop.Cost, &hop.ResourceID,
			&hop.WaitPointID, &hop.WaitCapacity)
	if err == store.ErrNoRows {
		return graphHop{}, false, nil
	}
	if err != nil {
		return graphHop{}, false, err
	}
	return hop, true, nil
}

// vehicleMachineType 读取车辆车型（用于前缀段的通行走廊过滤）；无登记返回空。
func (w *Worker) vehicleMachineType(ctx context.Context, vehicleID string) (string, error) {
	var machineType string
	err := w.st.db.QueryRow(ctx,
		`SELECT COALESCE(machine_type,'') FROM rcs_core.vehicles
		 WHERE site_id=$1 AND vehicle_id=$2`, w.cfg.SiteID, vehicleID).Scan(&machineType)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return machineType, nil
}

// currentAuthorizedResources 返回本任务当前有效的授权资源集合（资源 → 授权版本）。
//
// R04：只认“本次任务（且属于本车或未绑定车辆）的在窗预约 + 父行当前授权”，
// 不再 JOIN 任意 resource_authorizations 行；过期预约（window_end 已过）不得
// 复用为续段授权，预约版本落后于父行（令牌已推进）、父行被现场未知保护
// （UNKNOWN/FROZEN）或容量不足时都不算当前授权。
func (w *Worker) currentAuthorizedResources(ctx context.Context, taskID, vehicleID string) (map[string]uint64, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT r.physical_resource_id, r.authorization_version, r.state, r.capacity_unit,
		        a.authorization_version, a.state, a.capacity_unit
		 FROM rcs_core.resource_reservations r
		 JOIN rcs_core.resource_authorizations a
		   ON a.site_id=r.site_id AND a.physical_resource_id=r.physical_resource_id
		 WHERE r.site_id=$1 AND r.task_id=$2
		   AND r.state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND r.window_end >= now()
		   AND ($3='' OR r.vehicle_id IS NULL OR r.vehicle_id=$3)`,
		w.cfg.SiteID, taskID, vehicleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]uint64, 8)
	for rows.Next() {
		var resourceID, resState, authState string
		var resVer, resCap, authVer, authCap int64
		if err := rows.Scan(&resourceID, &resVer, &resState, &resCap,
			&authVer, &authState, &authCap); err != nil {
			return nil, err
		}
		// 授权令牌已推进（预约版本落后）或来源未知：不构成当前授权。
		if resVer <= 0 || resVer > authVer {
			continue
		}
		if authState == "UNKNOWN" || authState == "FROZEN" {
			continue
		}
		if resCap > authCap {
			continue
		}
		if resVer > 0 {
			if prev, ok := out[resourceID]; !ok || uint64(resVer) > prev {
				out[resourceID] = uint64(resVer)
			}
		}
	}
	return out, rows.Err()
}

// ensureSegmentAuthorization 校验本段资源是否已属于本任务的当前授权；未授权时
// 现场申请下一段授权（D+A，复用首段提交事务的容量/版本/栅栏校验）。
//
// 申请不到（容量不足、资源被保护、任务版本变化等）返回 SEGMENT_UNAVAILABLE：
// 调用方保持 RUNNING、限频告警、不重发。
func (w *Worker) ensureSegmentAuthorization(ctx context.Context, taskID, vehicleID string,
	it *workerIntent, hop graphHop) (uint64, error) {
	if hop.ResourceID == "" {
		// 边未绑定资源（纯拓扑边）：无容量对象，无需授权。
		return 0, nil
	}
	// 先回收本任务超窗预约，再按当前容量重建窗口：过期行不得让续段永久卡住。
	if err := w.releaseExpiredGrants(ctx, taskID, vehicleID); err != nil {
		return 0, err
	}
	authorized, err := w.currentAuthorizedResources(ctx, taskID, vehicleID)
	if err != nil {
		return 0, err
	}
	if ver, ok := authorized[hop.ResourceID]; ok {
		return ver, nil
	}
	version, err := w.st.CommitContinuationSegment(ctx, &ContinuationGrantInput{
		SiteID: w.cfg.SiteID, TaskID: taskID, VehicleID: vehicleID,
		EdgeID: hop.EdgeID, ResourceID: hop.ResourceID,
		WaitPointID: hop.WaitPointID, WaitCapacity: hop.WaitCapacity,
		CapacityUnit: 1, TTL: w.cfg.CommandTTL,
	})
	if err != nil {
		return 0, status.Errorf(codes.FailedPrecondition,
			"SEGMENT_UNAVAILABLE: %s 资源 %s 的续段授权申请失败: %v",
			orderErrSegmentHold, hop.ResourceID, err)
	}
	w.cfg.Logger.Info("continuation segment authorized", "taskId", taskID,
		"vehicleId", vehicleID, "edgeId", hop.EdgeID, "resourceId", hop.ResourceID,
		"grantVersion", version, "commandId", it.commandID)
	return version, nil
}

// nextSegmentPlan 计算本步骤下一段的段序号与订单键（D+A）。
//
// 复用规则：上一段尚未 confirmed 时复用同一订单键（同段重试不换键，适配器按
// 命令幂等去重）；段末证据确认后段序号 +1、使用新订单键，避免下一段覆盖上一段
// 的 stepPartial 与执行证据。续段规划因此严格发生在确认事务提交之后。
func (w *Worker) nextSegmentPlan(ctx context.Context, taskID string,
	it *workerIntent, startNode string) (segmentPlan, error) {
	plan := segmentPlan{StepKey: it.stepKey}
	var lastKey, lastState string
	var lastSeq int
	err := w.st.db.QueryRow(ctx,
		`SELECT order_key, segment_seq, segment_state
		 FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 AND step_key=$3
		 ORDER BY segment_seq DESC, created_at DESC LIMIT 1`,
		w.cfg.SiteID, taskID, it.stepKey).Scan(&lastKey, &lastSeq, &lastState)
	// Q-08：段键就是 order_authorization.order_key，RO-<task>-<step>-sN 只是命名约定；
	// 旧键（无 -sN）按 legacy 段 1 处理，且绝不在途改写它（重试仍用原键）。
	if lastKey != "" && lastSeq < 1 && lastKey != robotOrderKey(taskID, it.stepKey, 1) {
		lastSeq = 1
	}
	switch {
	case err == store.ErrNoRows:
		plan.Seq = 1
	case err != nil:
		return plan, err
	case lastState != "confirmed":
		// D+A：上一段尚未确认时复用同一订单键。续段规划必须发生在段末证据确认
		// 之后，不能仅凭“车辆已到段末”就推进段号，否则续段会跑在确认事务之前。
		plan.Seq = lastSeq
		plan.OrderKey = lastKey
		return plan, nil
	default:
		plan.Seq = lastSeq + 1
	}
	plan.OrderKey = robotOrderKey(taskID, it.stepKey, plan.Seq)
	return plan, nil
}

// releaseExpiredGrants 回收本任务（本车或未绑定车辆）已超窗的活动预约：
// RESERVED 之外，ENTER_GRANTED/OCCUPIED/UNKNOWN 只能靠离开证据释放，若入场前
// 超窗且没有离开事件，不回收会让任务每个 tick 都被旧窗口挡住（活性死锁）。
// 回收后由 ensureSegmentAuthorization 在同一 tick 重建新窗口；物理占用仍由
// device_occupancy/资源保护拦（不会因回收预约而放行实占资源）。
func (w *Worker) releaseExpiredGrants(ctx context.Context, taskID, vehicleID string) error {
	tag, err := w.st.db.Exec(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET state='RELEASED', released_at=now(), updated_at=now()
		 WHERE site_id=$1 AND task_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND ($3='' OR vehicle_id IS NULL OR vehicle_id=$3)
		   AND window_end <= now()`, w.cfg.SiteID, taskID, vehicleID)
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n > 0 {
		w.cfg.Logger.Info("expired segment grants released; rebuilding window",
			"siteId", w.cfg.SiteID, "taskId", taskID, "vehicleId", vehicleID, "released", n)
	}
	return nil
}

// orderSegmentSeq 从订单键解析段序号（-s<N> 后缀，Q-08 命名约定）；
// 无该后缀的历史键返回 ok=false，表示无法据键核对段状态。
func orderSegmentSeq(orderKey string) (int, bool) {
	idx := strings.LastIndex(orderKey, "-s")
	if idx < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(orderKey[idx+2:])
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// RecordOrderAuthorization 持久化订单授权绑定（迁移 0024/0026）：订单键唯一，
// 续段各自一行；重发只更新本段（同键）的授权版本与位姿，不改其他段，也不把
// 已确认段回退为 planned（旧段 stepPartial 与证据不被下一段覆盖）。
//
// R08：本写入属于关键业务写，事务内复核生产租约与站点代次，旧主/旧代次零业务写。
func (s *Store) RecordOrderAuthorization(ctx context.Context, siteID, orderKey, taskID,
	commandID string, taskVersion int64, order *rcsv1.RobotOrder, poseSource string,
	planArgs ...segmentPlan) error {
	if orderKey == "" || order == nil {
		return nil
	}
	// plan 由核心编单路径传入；跨包测试只验证证据不可变，可省略（零值计划）。
	var plan segmentPlan
	if len(planArgs) > 0 {
		plan = planArgs[0]
	}
	// Q-08：订单键即段键。未显式传计划时，段序号由键后缀补齐，保证落库
	// segment_seq 与键一致（生产编单路径仍以显式计划为准）。
	if keySeq, ok := orderSegmentSeq(orderKey); ok && plan.Seq < 1 {
		plan.Seq = keySeq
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
	// 位姿来源与段语义随订单键落库：几何缺失时不会产生新订单，存量占位来源
	// （poseSource=placeholder）在途订单按“无几何”冻结对账。
	poseJSON, err := orderAuthJSON(map[string]any{
		"mapId": pose.GetMapId(), "frameId": pose.GetFrameId(),
		"xM": pose.GetXM(), "yM": pose.GetYM(), "headingRad": pose.GetHeadingRad(),
		// R02：持久化与订单一致的期望地图版本，供事后核对“这一单用哪版地图编的”。
		"mapRevision": pose.GetMapRevision(),
		"poseSource":  poseSource, "stepPartial": plan.Partial,
		"segmentSeq": plan.Seq, "exitNodeId": plan.ToNode,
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
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpDispatch); err != nil {
		return err
	}
	// R04-03：已产生发送尝试或终态结果的段行属于“已下发的执行证据”，重编译绝不
	// 能覆盖其 target_pose / 授权段集合，否则证据与车端实际执行的订单不一致。
	// 同内容重放按幂等放行；内容不同直接拒绝（SEGMENT_AUTHORIZATION_IMMUTABLE）。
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
		// Q-08：订单键即段键。键后缀段序号与已登记段状态不一致时拒绝，避免把
		// 另一段的证据写到本键上；legacy 旧键（无 -sN 后缀）与尚未写入段序号的
		// 行（segment_seq=0）豁免，保证升级瞬间在途旧单不被自己挡住。
		if keySeq, ok := orderSegmentSeq(orderKey); ok && curSeq >= 1 && curSeq != keySeq {
			return status.Errorf(codes.FailedPrecondition,
				"SEGMENT_STATE_CONFLICT: 订单键 %s 的段序号 %d 与已登记段状态 %d 不一致",
				orderKey, keySeq, curSeq)
		}
	}
	if err == nil && (attempts > 0 || resultState != nil) {
		// R04-03 的护栏对象是“执行语义”（几何、段区间、资源集合、段边界）：这些
		// 被重编译改写会让证据与车端实际执行的订单不一致。
		if !orderAuthJSONEqual(curPose, poseJSON) ||
			!orderAuthSegmentsExecutionEqual(curSegments, segmentsJSON) {
			return status.Errorf(codes.FailedPrecondition,
				"SEGMENT_AUTHORIZATION_IMMUTABLE: 订单 %s 已下发（尝试 %d 次），"+
					"授权段与目标位姿不可被重编译覆盖；请为新版本另起订单键",
				orderKey, attempts)
		}
		// 执行语义相同、只有授权版本/有效期不同：授权窗口过期后重建必然推进授权
		// 版本（CommitContinuationSegment），若把它算作内容变更，已下发证据会与每次
		// 重编译永远不等——编译在许可阶梯（permitRetryGate）之前失败，退避/冻结/复核
		// 整条链被绕过，任务永久 RUNNING。授权续期不是执行语义变更，原地刷新证据并
		// 留一条 renewed 台账（审计仍能看出“这一段被续过”）。
		if !orderAuthJSONEqual(curSegments, segmentsJSON) {
			if _, uerr := tx.Exec(ctx,
				`UPDATE rcs_core.order_authorization
				 SET authorized_segments=$3::jsonb, authorization_version=$4, updated_at=now()
				 WHERE site_id=$1 AND order_key=$2`,
				siteID, orderKey, segmentsJSON, int64(grantVersion)); uerr != nil {
				return uerr
			}
			if cerr := tx.Commit(ctx); cerr != nil {
				return cerr
			}
			s.recordOrderGrantRenewedEvent(ctx, siteID, taskID, orderKey,
				orderAuthGrantVersion(curSegments), grantVersion)
			return nil
		}
		return tx.Commit(ctx)
	}
	// 写库护栏：目标订单键不存在、但同一 command_id 已有发送尝试时拒绝插入。
	// 一个命令只对应一个订单键（同段重试复用原键），新键只能由新命令创建；出现这种
	// 组合说明“意图快照落后于执行证据”，插入即产生永不外发的幽灵段，挡在写库之前。
	if err == store.ErrNoRows && commandID != "" {
		var sent int
		if qerr := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND command_id=$2`, siteID, commandID).Scan(&sent); qerr != nil {
			return qerr
		}
		if sent > 0 {
			return status.Errorf(codes.FailedPrecondition,
				"SEGMENT_AUTHORIZATION_ORPHAN: 命令 %s 已有 %d 次发送尝试，"+
					"订单键 %s 却不存在；同一命令不得换键，新段须由新命令创建",
				commandID, sent, orderKey)
		}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.order_authorization
		 (site_id, order_key, task_id, command_id, task_version, step_key, segment_seq,
		  segment_state, from_node_id, to_node_id, authorized_segments, target_pose,
		  authorization_version, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,'planned',$8,$9,$10::jsonb,$11::jsonb,$12,now())
		 ON CONFLICT (site_id, order_key) DO UPDATE
		 SET task_id=EXCLUDED.task_id, command_id=EXCLUDED.command_id,
		     task_version=EXCLUDED.task_version, step_key=EXCLUDED.step_key,
		     segment_seq=EXCLUDED.segment_seq,
		     segment_state=CASE WHEN order_authorization.segment_state='confirmed'
		                        THEN 'confirmed' ELSE EXCLUDED.segment_state END,
		     from_node_id=EXCLUDED.from_node_id, to_node_id=EXCLUDED.to_node_id,
		     authorized_segments=EXCLUDED.authorized_segments,
		     target_pose=EXCLUDED.target_pose,
		     authorization_version=EXCLUDED.authorization_version,
		     updated_at=now()`,
		siteID, orderKey, taskID, commandID, taskVersion, plan.StepKey, plan.Seq,
		plan.FromNode, plan.ToNode, segmentsJSON, poseJSON, int64(grantVersion)); err != nil {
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

// orderAuthSegmentsExecutionEqual 比较两段授权 JSON 的“执行语义”是否等价：
// 授权版本（grantVersion）与有效期（expiresAt）是可续期的元数据，不参与比较；
// 段标识、序号区间、出入口节点、资源集合等其余字段一律参与（新增字段默认属于
// 执行语义，宁可拒绝也不静默改写已下发证据）。
func orderAuthSegmentsExecutionEqual(a, b string) bool {
	x, okX := orderAuthStripGrantMeta(a)
	y, okY := orderAuthStripGrantMeta(b)
	if !okX || !okY {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// orderAuthStripGrantMeta 解析段授权 JSON 并去掉可续期元数据；解析失败返回 ok=false
// （调用方按“不等价”处理，绝不因坏数据放行覆盖）。
func orderAuthStripGrantMeta(raw string) (any, bool) {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, false
	}
	segs, ok := v.([]any)
	if !ok {
		return v, true
	}
	for _, seg := range segs {
		if m, ok := seg.(map[string]any); ok {
			delete(m, "grantVersion")
			delete(m, "expiresAt")
		}
	}
	return v, true
}

// orderAuthGrantVersion 返回段授权 JSON 中最大的授权版本（无该字段返回 0）。
func orderAuthGrantVersion(raw string) uint64 {
	var segs []map[string]any
	if err := json.Unmarshal([]byte(raw), &segs); err != nil {
		return 0
	}
	var out uint64
	for _, seg := range segs {
		if v, ok := seg["grantVersion"].(float64); ok && v > 0 && uint64(v) > out {
			out = uint64(v)
		}
	}
	return out
}

// orderPoseSource 标注订单节点位姿来源：所有订单的终点位姿都来自地图几何
// （pose_source=map）；历史占位订单（placeholder）只存在于存量在途数据。
func orderPoseSource(order *rcsv1.RobotOrder, plan segmentPlan) string {
	if order == nil {
		return ""
	}
	return segmentPoseSourceMap
}

// ConfirmOrderSegment 把本段标记为 confirmed（段末证据已确认）：只改本段行，
// 幂等；同事务复核租约与代次（R08），旧主/旧代次零业务写。
func (s *Store) ConfirmOrderSegment(ctx context.Context, siteID, orderKey string) error {
	if orderKey == "" {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpDispatch); err != nil {
		return err
	}
	if err := confirmOrderSegmentTx(ctx, tx, siteID, orderKey); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// confirmOrderSegmentTx 在给定事务内把本段置 confirmed（已确认段不回退）。
func confirmOrderSegmentTx(ctx context.Context, q store.Querier, siteID, orderKey string) error {
	if orderKey == "" {
		return nil
	}
	_, err := q.Exec(ctx,
		`UPDATE rcs_core.order_authorization
		 SET segment_state='confirmed', confirmed_at=COALESCE(confirmed_at, now()), updated_at=now()
		 WHERE site_id=$1 AND order_key=$2`,
		siteID, orderKey)
	return err
}

// OrderAuthorizationPoseSource 返回订单键记录的位姿来源（无记录返回空）。
// 在途订单按此判断是否缺少地图几何：placeholder 的来源一律冻结对账、不再重发。
func (s *Store) OrderAuthorizationPoseSource(ctx context.Context, siteID, orderKey string) (string, error) {
	if orderKey == "" {
		return "", nil
	}
	var raw []byte
	err := s.db.QueryRow(ctx,
		`SELECT target_pose FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).Scan(&raw)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var pose struct {
		PoseSource string `json:"poseSource"`
	}
	if uerr := json.Unmarshal(raw, &pose); uerr != nil {
		return "", nil
	}
	return pose.PoseSource, nil
}

// LatestAttemptOrderKey 返回命令最近一次发送尝试登记的订单键（无订单语义返回空）。
func (s *Store) LatestAttemptOrderKey(ctx context.Context, siteID, deviceID, commandID string) (string, error) {
	return latestAttemptOrderKeyTx(ctx, s.db, siteID, deviceID, commandID)
}

// LatestAttemptProtocolVersion 读取最近一次发送尝试记录的协议版本（无尝试返回空）：
// 未知结果重发时用它核对“去重结论是否来自同一协议”，跨协议不得复用旧结论。
func (s *Store) LatestAttemptProtocolVersion(ctx context.Context, siteID, deviceID,
	commandID string) (string, error) {
	if commandID == "" {
		return "", nil
	}
	var raw []byte
	err := s.db.QueryRow(ctx,
		`SELECT protocol_ref FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
		 ORDER BY attempt_no DESC LIMIT 1`,
		siteID, deviceID, commandID).Scan(&raw)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var ref struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(raw) > 0 {
		if uerr := json.Unmarshal(raw, &ref); uerr != nil {
			return "", nil
		}
	}
	return ref.ProtocolVersion, nil
}

// latestAttemptOrderKeyTx 是 LatestAttemptOrderKey 的任意查询器版本（供同一事务内
// 段末推进读取已下发订单键）。
func latestAttemptOrderKeyTx(ctx context.Context, q store.Querier, siteID, deviceID,
	commandID string) (string, error) {
	if commandID == "" {
		return "", nil
	}
	var raw []byte
	err := q.QueryRow(ctx,
		`SELECT protocol_ref FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
		 ORDER BY attempt_no DESC LIMIT 1`,
		siteID, deviceID, commandID).Scan(&raw)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var ref rcsv1.ProtocolCommandRef
	if uerr := protojson.Unmarshal(raw, &ref); uerr != nil {
		return "", nil
	}
	return ref.GetOrderId(), nil
}

// OrderAuthorizationPartial 返回订单键最近一次授权绑定是否为“段订单”。
// 无授权绑定记录时按“非段订单”处理（保守：不改变既有完成判定）。
func (s *Store) OrderAuthorizationPartial(ctx context.Context, siteID, orderKey string) (bool, error) {
	return orderAuthorizationPartialTx(ctx, s.db, siteID, orderKey)
}

// orderAuthorizationPartialTx 是 OrderAuthorizationPartial 的事务内版本：供执行
// 证据落库在同一事务内判断“这是段订单，成功只代表本段已执行”。
func orderAuthorizationPartialTx(ctx context.Context, q store.Querier, siteID, orderKey string) (bool, error) {
	if orderKey == "" {
		return false, nil
	}
	var raw []byte
	err := q.QueryRow(ctx,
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

// markSegmentReservationsEntered 记录本段订单覆盖资源的“进入时间”（R03）：
// 订单已送达车端（ATTEMPTED）即视为授权进入生效，entered_at 只写一次；
// 终态结算的离开证据比较只认 entered_at，不再用预约创建时间。
func markSegmentReservationsEntered(ctx context.Context, q store.Querier, siteID,
	orderKey string) error {
	if orderKey == "" {
		return nil
	}
	var raw []byte
	err := q.QueryRow(ctx,
		`SELECT authorized_segments FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).Scan(&raw)
	if err == store.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var segments []struct {
		ResourceIDs []string `json:"resourceIds"`
	}
	if uerr := json.Unmarshal(raw, &segments); uerr != nil {
		return nil
	}
	ids := make([]string, 0, len(segments))
	for _, seg := range segments {
		for _, id := range seg.ResourceIDs {
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err = q.Exec(ctx,
		`UPDATE rcs_core.resource_reservations r
		 SET entered_at=COALESCE(r.entered_at, now()), updated_at=now()
		 FROM rcs_core.order_authorization oa
		 WHERE oa.site_id=$1 AND oa.order_key=$3
		   AND r.site_id=$1 AND r.task_id=oa.task_id
		   AND r.physical_resource_id = ANY($2)
		   AND r.state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		siteID, ids, orderKey)
	return err
}
