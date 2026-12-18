package core

// 类型化机器人订单构造（D11/R1）：工作者把 WMS 动作步骤编译为 RobotOrder，
// 订单级序号、释放边界与业务阶段按冻结契约下发，适配器据此生成 VDA 5050
// 2.1.0、3.0.1 或 XMover EP 2.0.0 报文。
//
// 订单键按任务与步骤稳定生成，同一命令重试复用同一机器人订单键与更新号；
// 起始点优先取核心侧车辆最新可信位姿的图节点，目的地取动作参数中的站点，
// 两者相同时退化为单节点订单（车辆已在目标站点直接执行动作）。
// 释放边界表达本任务已授权的 base 段：当前调度提交覆盖到目标节点，因此 base
// 包含整单节点，horizon 为空；续单由已确认尾序号与锚点节点延续。

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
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

// robotOrderForIntent 为机器人命令意图构造类型化订单：单节点或起点到目标点两
// 节点，动作挂在目标节点；startSequence 从 0 开始（基础单），释放边界为订单
// 最大节点序号，业务阶段由动作推导。返回订单与本尝试计划尾序号。
func (w *Worker) robotOrderForIntent(ctx context.Context, taskID, vehicleID string,
	it *workerIntent, deviceAction string, params map[string]any) (*rcsv1.RobotOrder, int, error) {
	station, _ := intentStation(params)
	if station == "" {
		return nil, 0, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 机器人动作缺少目标站点")
	}
	startNode, startPose, err := w.vehiclePosition(ctx, vehicleID)
	if err != nil {
		return nil, 0, err
	}
	if startNode == "" {
		startNode = station
	}
	nodes := make([]*rcsv1.RouteNode, 0, 2)
	edges := make([]*rcsv1.RouteEdge, 0, 1)
	// 起点与目标相同时退化为单节点订单，避免零长度边与重复节点。
	if startNode != station {
		nodes = append(nodes, &rcsv1.RouteNode{NodeId: startNode, Pose: startPose})
		edge := &rcsv1.RouteEdge{
			EdgeId:      "E-" + startNode + "-" + station,
			StartNodeId: startNode, EndNodeId: station,
		}
		if graphEdge, ok := w.graphEdgeBetween(ctx, startNode, station); ok {
			edge.EdgeId = graphEdge
		}
		edges = append(edges, edge)
	}
	targetPose := &rcsv1.Pose{MapId: startPose.GetMapId()}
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
	nodes = append(nodes, &rcsv1.RouteNode{
		NodeId: station, Pose: targetPose, Actions: []*rcsv1.DeviceAction{action},
	})

	start := uint32(0)
	tail := uint32(2 * (len(nodes) - 1))
	return &rcsv1.RobotOrder{
		RobotOrderKey:           robotOrderKey(taskID, it.stepKey),
		UpdateIndex:             0,
		Nodes:                   nodes,
		Edges:                   edges,
		StartSequence:           &start,
		ReleasedThroughSequence: &tail,
		BusinessPhase:           businessPhaseFor(deviceAction),
	}, int(tail), nil
}

// vehiclePosition 读取车辆最新可信快照的图节点与位姿；无快照时返回空节点。
func (w *Worker) vehiclePosition(ctx context.Context, vehicleID string) (string, *rcsv1.Pose, error) {
	var raw []byte
	err := w.st.db.QueryRow(ctx,
		`SELECT snapshot FROM rcs_core.device_states
		 WHERE site_id=$1 AND device_id=$2`, w.cfg.SiteID, vehicleID).Scan(&raw)
	if err == store.ErrNoRows {
		return "", &rcsv1.Pose{}, nil
	}
	if err != nil {
		return "", nil, err
	}
	var snap rcsv1.DeviceSnapshot
	if uerr := protojson.Unmarshal(raw, &snap); uerr != nil {
		return "", nil, status.Errorf(codes.Internal,
			"INTERNAL_ERROR: 设备快照解码失败: %v", uerr)
	}
	pose := snap.GetPose()
	if pose == nil {
		return "", &rcsv1.Pose{}, nil
	}
	return pose.GetFrameId(), pose, nil
}

// graphEdgeBetween 查询调度图中起点到终点的边标识（无向匹配，用于稳定边 ID）。
func (w *Worker) graphEdgeBetween(ctx context.Context, startNode, targetNode string) (string, bool) {
	var edgeID string
	err := w.st.db.QueryRow(ctx,
		`SELECT edge_id FROM rcs_core.scheduling_graph
		 WHERE site_id=$1 AND ((start_node=$2 AND end_node=$3) OR (start_node=$3 AND end_node=$2))
		 ORDER BY cost_seconds, edge_id LIMIT 1`,
		w.cfg.SiteID, startNode, targetNode).Scan(&edgeID)
	if err != nil {
		return "", false
	}
	return edgeID, true
}
