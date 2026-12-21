package core

// 执行域投影的拓扑不变量：段末等待点必须是段末节点。发布方填错等待点时，激活
// 必须整体拒绝（EDGE_WAIT_POINT_INVALID），不能产出会让订单在段末不可续的图。

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidateProjectionWaitPoints(t *testing.T) {
	good := &releaseProjection{edges: map[string]projectionEdge{
		"E-A-B": {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "B"},
		// 空等待点表示按段末节点补齐，允许通过。
		"E-B-C": {EdgeID: "E-B-C", StartNode: "B", EndNode: "C"},
	}}
	if err := validateProjectionWaitPoints(good); err != nil {
		t.Fatalf("合规图不应被拒绝: %v", err)
	}

	bad := &releaseProjection{edges: map[string]projectionEdge{
		// 入口侧等待点：A→B 的等待点填成 A，段末无法停车续段。
		"E-A-B": {EdgeID: "E-A-B", StartNode: "A", EndNode: "B", WaitPointID: "A"},
	}}
	err := validateProjectionWaitPoints(bad)
	if err == nil {
		t.Fatalf("等待点不是段末节点时必须拒绝激活")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "EDGE_WAIT_POINT_INVALID") ||
		!strings.Contains(st.Message(), "E-A-B") {
		t.Fatalf("应以 EDGE_WAIT_POINT_INVALID 拒绝并点名边，got %v", err)
	}
}
