package core

// 执行域投影的等待点校验：不要求 wait_point_id == end_node（走廊边的等待点可以
// 指向更远的等待位），只要求等待点/边端点有发布位姿、且从段末节点沿已发布边在
// 32 跳内可达。

import (
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pnodes 按投影真实键（mapId\x00nodeId）构造节点位姿集合。
func pnodes(ids ...string) map[string]projectionNodePose {
	out := make(map[string]projectionNodePose, len(ids))
	for _, id := range ids {
		out["map-lab\x00"+id] = projectionNodePose{MapID: "map-lab", NodeID: id}
	}
	return out
}

func TestValidateProjectionWaitPoints(t *testing.T) {
	// 合规：A→B 是走廊边（等待点 B2），B→B2 的等待点才是自身；订单会 A→B→B2 收段。
	good := &releaseProjection{
		nodes: pnodes("A", "B", "B2", "C"),
		edges: map[string]projectionEdge{
			"E-A-B":  {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "B2"},
			"E-B-B2": {EdgeID: "E-B-B2", StartNode: "B", EndNode: "B2", WaitPointID: "B2"},
			"E-B2-C": {EdgeID: "E-B2-C", StartNode: "B2", EndNode: "C"},
		},
	}
	if err := validateProjectionWaitPoints(good); err != nil {
		t.Fatalf("走廊等待点指向更远等待位不应被拒绝: %v", err)
	}

	// 拒绝 1：等待点节点没有发布位姿（漏发布/拼写错误）。
	bad := &releaseProjection{
		nodes: pnodes("A", "B"),
		edges: map[string]projectionEdge{
			"E-A-B": {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "B9"},
		},
	}
	err := validateProjectionWaitPoints(bad)
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "EDGE_WAIT_POINT_INVALID") ||
		!strings.Contains(st.Message(), "没有节点位姿") {
		t.Fatalf("等待点缺少节点位姿应被拒绝并点名，got %v", err)
	}

	// 拒绝 2：等待点只作为另一条边的端点出现，但 p.nodes 里没有它的位姿。
	// 不能因为“边端点存在”就认为等待点可编单，否则编单取段末位姿才失败、任务卡死。
	// 注意：普通边端点允许不在 p.nodes（发布管线只要求等待点有位姿），所以这里
	// 被拒的是等待点 C，而不是端点本身。
	endpointOnly := &releaseProjection{
		nodes: pnodes("A", "B", "D"),
		edges: map[string]projectionEdge{
			"E-A-B": {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "C"},
			"E-C-D": {EdgeID: "E-C-D", StartNode: "C", EndNode: "D"},
		},
	}
	err = validateProjectionWaitPoints(endpointOnly)
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "EDGE_WAIT_POINT_INVALID") {
		t.Fatalf("等待点只有边端点、没有节点位姿时必须拒绝，got %v", err)
	}

	// 拒绝 3：等待点存在但方向不可达（B→B2 的边方向是 B2→B）。
	unreachable := &releaseProjection{
		nodes: pnodes("A", "B", "B2"),
		edges: map[string]projectionEdge{
			"E-A-B":  {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "B2"},
			"E-B2-B": {EdgeID: "E-B2-B", StartNode: "B2", EndNode: "B"},
		},
	}
	err = validateProjectionWaitPoints(unreachable)
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "不可达") {
		t.Fatalf("等待点方向不可达应被拒绝，got %v", err)
	}
}

// TestValidateProjectionWaitPointsLargeGraph 万级边校验：反向图只建一次、每个
// 等待点限深缓存，避免逐边 BFS 的 O(E·(V+E))。
func TestValidateProjectionWaitPointsLargeGraph(t *testing.T) {
	const n = 10000
	proj := &releaseProjection{
		nodes: make(map[string]projectionNodePose, n+1),
		edges: make(map[string]projectionEdge, n),
	}
	for i := 0; i <= n; i++ {
		id := "N" + strconv.Itoa(i)
		proj.nodes["map-lab\x00"+id] = projectionNodePose{MapID: "map-lab", NodeID: id}
	}
	for i := 0; i < n; i++ {
		start, end := "N"+strconv.Itoa(i), "N"+strconv.Itoa(i+1)
		proj.edges["E"+strconv.Itoa(i)] = projectionEdge{
			EdgeID: "E" + strconv.Itoa(i), StartNode: start, EndNode: end, WaitPointID: end,
		}
	}
	if err := validateProjectionWaitPoints(proj); err != nil {
		t.Fatalf("万级合规图不应被拒绝: %v", err)
	}
}
