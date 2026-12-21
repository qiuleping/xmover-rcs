package core

// 执行域投影的等待点校验：不要求 wait_point_id == end_node（走廊边的等待点可以
// 指向更远的等待位），只要求等待点节点存在、且从段末节点沿已发布边在 32 跳内可达。

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidateProjectionWaitPoints(t *testing.T) {
	// 合规：A→B 是走廊边（等待点 B2），B→B2 的等待点才是自身；订单会 A→B→B2 收段。
	good := &releaseProjection{
		nodes: map[string]projectionNodePose{"A": {}, "B": {}, "B2": {}, "C": {}},
		edges: map[string]projectionEdge{
			"E-A-B":  {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "B2"},
			"E-B-B2": {EdgeID: "E-B-B2", StartNode: "B", EndNode: "B2", WaitPointID: "B2"},
			"E-B2-C": {EdgeID: "E-B2-C", StartNode: "B2", EndNode: "C"},
		},
	}
	if err := validateProjectionWaitPoints(good); err != nil {
		t.Fatalf("走廊等待点指向更远等待位不应被拒绝: %v", err)
	}

	// 拒绝 1：等待点节点不存在（漏发布/拼写错误）。
	bad := &releaseProjection{
		nodes: map[string]projectionNodePose{"A": {}, "B": {}},
		edges: map[string]projectionEdge{
			"E-A-B": {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "B9"},
		},
	}
	err := validateProjectionWaitPoints(bad)
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "EDGE_WAIT_POINT_INVALID") ||
		!strings.Contains(st.Message(), "不在本次发布的节点集合中") {
		t.Fatalf("等待点节点缺失应被拒绝并点名，got %v", err)
	}

	// 拒绝 2：等待点存在但方向不可达（B→B2 的边方向是 B2→B）。
	unreachable := &releaseProjection{
		nodes: map[string]projectionNodePose{"A": {}, "B": {}, "B2": {}},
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
