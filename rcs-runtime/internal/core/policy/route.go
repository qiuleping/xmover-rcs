package policy

// 路径规划（13 §3.2）：基线用非负代价 Dijkstra，主策略用 A*（静态可达代价下界
// 保证可采纳）生成有界备选。输出路线、预计经过顺序、合法等待点与物理资源需求；
// 封路优先重算依赖该边的未放行片段。

import (
	"context"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// DijkstraRoute 是路径规划基线（policyId "baseline.dijkstra"）。
type DijkstraRoute struct{}

// NewDijkstraRoute 构造路径基线。
func NewDijkstraRoute() *DijkstraRoute { return &DijkstraRoute{} }

// Plan 返回至多 K 条有界备选：主路径 + 排除首段资源后的重算备选。
// 起点即目标时返回 0 代价空路线（可完成，不进入交通资源预约）。
func (d *DijkstraRoute) Plan(ctx context.Context, in contract.RouteInput) (contract.RouteResult, error) {
	res := contract.RouteResult{}
	blocked := in.Blocked
	if blocked == nil && in.Snapshot != nil {
		blocked = blockedEdges(in.Snapshot)
	}
	k := in.K
	if k < 1 {
		k = 1
	}
	path := dijkstra(in.Snapshot, in.Vehicle.PositionNode, in.GoalNode, in.MachineType, blocked)
	if path == nil {
		res.Reason = "无可行路径（封路或目标不可达）"
		res.Blocked = len(blocked) > 0 &&
			dijkstra(in.Snapshot, in.Vehicle.PositionNode, in.GoalNode, in.MachineType, nil) != nil
		if res.Blocked {
			res.Reason = "封路导致目标暂不可达"
		}
		return res, nil
	}
	res.Routes = append(res.Routes, routeOf(path))
	// 空路线表示车辆已在目标站点，无需再生成绕行备选。
	if len(path) == 0 || k < 2 {
		return res, nil
	}
	altBlocked := make(map[string]bool, len(blocked)+1)
	for rid := range blocked {
		altBlocked[rid] = true
	}
	altBlocked[path[0].ResourceID] = true
	if alt := dijkstra(in.Snapshot, in.Vehicle.PositionNode, in.GoalNode, in.MachineType, altBlocked); alt != nil {
		res.Routes = append(res.Routes, routeOf(alt))
	}
	return res, nil
}

// AStarRoute 是路径规划主策略（policyId "route.astar"）：A* 生成有界备选，
// 静态下界启发式可采纳，搜索步数有界（13 §3.2 主策略用 A* 生成有界备选）。
type AStarRoute struct{}

// NewAStarRoute 构造分层 A* 路径主策略。
func NewAStarRoute() *AStarRoute { return &AStarRoute{} }

// Plan 用 A* 返回至多 K 条有界备选（主路径 + 排除首段资源后的重算备选）。
// 起点即目标时返回 0 代价空路线（可完成，不进入交通资源预约）。
func (a *AStarRoute) Plan(ctx context.Context, in contract.RouteInput) (contract.RouteResult, error) {
	res := contract.RouteResult{}
	blocked := in.Blocked
	if blocked == nil && in.Snapshot != nil {
		blocked = blockedEdges(in.Snapshot)
	}
	k := in.K
	if k < 1 {
		k = 1
	}
	path := aStar(in.Snapshot, in.Vehicle.PositionNode, in.GoalNode, in.MachineType, blocked)
	if path == nil {
		res.Reason = "无可行路径（封路或目标不可达）"
		res.Blocked = len(blocked) > 0 &&
			aStar(in.Snapshot, in.Vehicle.PositionNode, in.GoalNode, in.MachineType, nil) != nil
		if res.Blocked {
			res.Reason = "封路导致目标暂不可达"
		}
		return res, nil
	}
	res.Routes = append(res.Routes, routeOf(path))
	// 空路线表示车辆已在目标站点，无需再生成绕行备选。
	if len(path) == 0 || k < 2 {
		return res, nil
	}
	altBlocked := make(map[string]bool, len(blocked)+1)
	for rid := range blocked {
		altBlocked[rid] = true
	}
	altBlocked[path[0].ResourceID] = true
	if alt := aStar(in.Snapshot, in.Vehicle.PositionNode, in.GoalNode, in.MachineType, altBlocked); alt != nil {
		res.Routes = append(res.Routes, routeOf(alt))
	}
	return res, nil
}

// routeOf 由边序列构造路线视图（物理资源需求按出现顺序去重）。
func routeOf(edges []*contract.GraphEdge) *contract.Route {
	r := &contract.Route{Edges: edges}
	var total time.Duration
	seen := make(map[string]bool)
	for _, e := range edges {
		total += e.Cost
		r.WaitPoints = append(r.WaitPoints, e.WaitPointID)
		if !seen[e.ResourceID] {
			seen[e.ResourceID] = true
			r.ResourceIDs = append(r.ResourceIDs, e.ResourceID)
		}
	}
	r.Cost = total
	return r
}
