package integration

// 订单授权证据不可变（R04-03）：切换窗口内用新版本重编译在途段时，不得覆盖已经
// 产生发送尝试的段行证据（target_pose / 授权段集合），否则审计证据与车端实际执行
// 的订单不一致。同内容重放按幂等放行，内容不同必须拒绝。

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestOrderAuthorizationEvidenceImmutable 断言已下发段行的授权证据不可被重编译覆盖。
func TestOrderAuthorizationEvidenceImmutable(t *testing.T) {
	const siteID = "site-immutable"
	testURL := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, testURL)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	orderAt := func(x float64) *rcsv1.RobotOrder {
		return &rcsv1.RobotOrder{
			RobotOrderKey: "RO-T-1-step-s1",
			Nodes: []*rcsv1.RouteNode{
				{NodeId: "A", Pose: &rcsv1.Pose{MapId: "map-1", FrameId: "A", XM: 1, YM: 1}},
				{NodeId: "B", Pose: &rcsv1.Pose{MapId: "map-1", FrameId: "B", XM: x, YM: 1}},
			},
			TargetPose: &rcsv1.Pose{MapId: "map-1", FrameId: "B", XM: x, YM: 1},
			AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
				SegmentId: "SEG-E1", FromSequence: 0, ToSequence: 2,
				EntryNodeId: "A", ExitNodeId: "B", GrantVersion: 3,
			}},
		}
	}
	const orderKey = "RO-T-1-step-s1"
	if err := store.RecordOrderAuthorization(ctx, siteID, orderKey, "T-1", "cmd-1",
		1, orderAt(5), "map"); err != nil {
		t.Fatalf("首次登记授权证据失败: %v", err)
	}
	// 模拟已下发：存在一次发送尝试。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  protocol_ref, disposition)
		 VALUES ('att-1',$1,'AGV-1',1,'cmd-1',1,'{}'::jsonb,'committed')`,
		siteID); err != nil {
		t.Fatalf("插入发送尝试失败: %v", err)
	}

	// 内容不同（位姿被重编译改写）：必须拒绝，且库内证据保持首次下发值。
	err = store.RecordOrderAuthorization(ctx, siteID, orderKey, "T-1", "cmd-1",
		2, orderAt(9), "map")
	if err == nil {
		t.Fatalf("已下发段行的证据被静默覆盖")
	}
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "SEGMENT_AUTHORIZATION_IMMUTABLE") {
		t.Fatalf("应以 SEGMENT_AUTHORIZATION_IMMUTABLE 拒绝，got %v", err)
	}
	var xM float64
	if err := conn.QueryRow(ctx,
		`SELECT (target_pose->>'xM')::float8 FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).Scan(&xM); err != nil {
		t.Fatalf("读取授权证据失败: %v", err)
	}
	if xM != 5 {
		t.Errorf("已下发证据被改写：target_pose.xM=%v，期望 5", xM)
	}

	// 同内容重放：幂等放行，不报错、不改写。
	if err := store.RecordOrderAuthorization(ctx, siteID, orderKey, "T-1", "cmd-1",
		2, orderAt(5), "map"); err != nil {
		t.Fatalf("同内容重放应幂等放行，got %v", err)
	}
}
