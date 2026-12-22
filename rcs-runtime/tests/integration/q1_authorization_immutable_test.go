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

// TestOrderAuthorizationRejectInflightKeySwitch 写库护栏（Q1 幽灵段回归）：
// 命令已有发送尝试时不得为新订单键插入授权行。原缺陷里“意图快照落后于执行证据”
// 会把已确认的段再编出下一段（段序号 +1）并沿用同一 command_id 落库，该行永远不会
// 被外发（reconcile 见 disposition 已终态直接返回），成为停在 planned 的幽灵段。
func TestOrderAuthorizationRejectInflightKeySwitch(t *testing.T) {
	const siteID = "site-orphan"
	testURL := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, testURL)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	orderFor := func(key string, x float64) *rcsv1.RobotOrder {
		return &rcsv1.RobotOrder{
			RobotOrderKey: key,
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
	const cmdID = "cmd-T-2"
	firstKey := "RO-T-2-step-s1"
	if err := store.RecordOrderAuthorization(ctx, siteID, firstKey, "T-2", cmdID,
		1, orderFor(firstKey, 5), "map"); err != nil {
		t.Fatalf("首段登记授权证据失败: %v", err)
	}
	// 模拟首段已下发：同一 command_id 有发送尝试。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  protocol_ref, disposition)
		 VALUES ('att-orphan',$1,'AGV-1',1,$2,1,'{}'::jsonb,'committed')`,
		siteID, cmdID); err != nil {
		t.Fatalf("插入发送尝试失败: %v", err)
	}

	// 同一 command_id 编出下一段键（幽灵段现场）：必须拒绝，且不得新增行。
	ghostKey := "RO-T-2-step-s2"
	err = store.RecordOrderAuthorization(ctx, siteID, ghostKey, "T-2", cmdID,
		2, orderFor(ghostKey, 9), "map")
	if err == nil {
		t.Fatalf("同一命令换键的授权行被静默插入（幽灵段）")
	}
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "SEGMENT_AUTHORIZATION_ORPHAN") {
		t.Fatalf("应以 SEGMENT_AUTHORIZATION_ORPHAN 拒绝，got %v", err)
	}
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, ghostKey).Scan(&n); err != nil {
		t.Fatalf("统计幽灵段行失败: %v", err)
	}
	if n != 0 {
		t.Errorf("被拒绝的换键授权仍落了 %d 行（幽灵段）", n)
	}

	// 新命令（续段意图）创建新键时不受护栏影响：首次登记照常放行。
	newKey := "RO-T-2-step-s2"
	if err := store.RecordOrderAuthorization(ctx, siteID, newKey, "T-2", "cmd-T-3",
		2, orderFor(newKey, 9), "map"); err != nil {
		t.Fatalf("新命令登记新段键应放行，got %v", err)
	}
}

// TestOrderAuthorizationLegacySegmentSeqExempt 段序号一致性对 legacy 键豁免：
// 升级瞬间在途旧单（无 -sN、segment_seq=0）仍可重放同一证据；只有同一
// order_key 行内出现“非零段序号与键后缀冲突”才拒绝。同内容重放不改写证据行，
// 但 ConfirmOrderSegment 的段推进/confirmed_at 仍必须落库。
func TestOrderAuthorizationLegacySegmentSeqExempt(t *testing.T) {
	const siteID = "site-legacy"
	testURL := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, testURL)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	order := func(key string) *rcsv1.RobotOrder {
		return &rcsv1.RobotOrder{
			RobotOrderKey: key,
			Nodes: []*rcsv1.RouteNode{
				{NodeId: "A", Pose: &rcsv1.Pose{MapId: "map-1", FrameId: "A", XM: 1, YM: 1}},
				{NodeId: "B", Pose: &rcsv1.Pose{MapId: "map-1", FrameId: "B", XM: 5, YM: 1}},
			},
			TargetPose: &rcsv1.Pose{MapId: "map-1", FrameId: "B", XM: 5, YM: 1},
			AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
				SegmentId: "SEG-E1", FromSequence: 0, ToSequence: 2,
				EntryNodeId: "A", ExitNodeId: "B", GrantVersion: 3,
			}},
		}
	}

	// legacy 键（无 -sN）：升级瞬间在途旧单，段序号 0，同内容重放不得被自己挡住。
	legacyKey := "RO-T-9-step"
	if err := store.RecordOrderAuthorization(ctx, siteID, legacyKey, "T-9", "cmd-9",
		1, order(legacyKey), "map"); err != nil {
		t.Fatalf("legacy 键首次登记失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.order_authorization SET segment_seq=0 WHERE site_id=$1 AND order_key=$2`,
		siteID, legacyKey); err != nil {
		t.Fatalf("模拟 legacy 段序号失败: %v", err)
	}
	if err := store.RecordOrderAuthorization(ctx, siteID, legacyKey, "T-9", "cmd-9",
		1, order(legacyKey), "map"); err != nil {
		t.Fatalf("legacy 键同内容重放应豁免段序号校验，got %v", err)
	}

	// 同一 order_key 行内的段序号冲突仍必须拒绝。
	key := "RO-T-10-step-s1"
	if err := store.RecordOrderAuthorization(ctx, siteID, key, "T-10", "cmd-10",
		1, order(key), "map"); err != nil {
		t.Fatalf("首次登记失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.order_authorization SET segment_seq=2 WHERE site_id=$1 AND order_key=$2`,
		siteID, key); err != nil {
		t.Fatalf("构造段序号冲突失败: %v", err)
	}
	err = store.RecordOrderAuthorization(ctx, siteID, key, "T-10", "cmd-10",
		2, order(key), "map")
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		!strings.Contains(st.Message(), "SEGMENT_STATE_CONFLICT") {
		t.Fatalf("键后缀与行内段序号冲突应拒绝，got %v", err)
	}

	// 已确认段同内容重放：不得把 confirmed 回退为 planned、不得改写授权证据；
	// 段推进（confirmed_at）由独立写入负责，重放不受影响。
	if err := store.ConfirmOrderSegment(ctx, siteID, legacyKey); err != nil {
		t.Fatalf("段确认失败: %v", err)
	}
	var beforeState, beforeConfirmed, beforePose string
	if err := conn.QueryRow(ctx,
		`SELECT segment_state, confirmed_at::text, target_pose->>'xM'
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		siteID, legacyKey).Scan(&beforeState, &beforeConfirmed, &beforePose); err != nil {
		t.Fatalf("读取已确认段失败: %v", err)
	}
	if err := store.RecordOrderAuthorization(ctx, siteID, legacyKey, "T-9", "cmd-9",
		1, order(legacyKey), "map"); err != nil {
		t.Fatalf("同内容重放应幂等，got %v", err)
	}
	var state string
	var confirmedAt, poseX string
	if err := conn.QueryRow(ctx,
		`SELECT segment_state, confirmed_at::text, target_pose->>'xM'
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		siteID, legacyKey).Scan(&state, &confirmedAt, &poseX); err != nil {
		t.Fatalf("复查已确认段失败: %v", err)
	}
	// 再确认一次必须幂等（confirmed_at 不推进、状态不回退）。
	if err := store.ConfirmOrderSegment(ctx, siteID, legacyKey); err != nil {
		t.Fatalf("重复确认应幂等，got %v", err)
	}
	var againConfirmed string
	if err := conn.QueryRow(ctx,
		`SELECT confirmed_at::text FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, legacyKey).Scan(&againConfirmed); err != nil {
		t.Fatalf("复查确认时间失败: %v", err)
	}
	var stateAgain string
	if err := conn.QueryRow(ctx,
		`SELECT segment_state FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, legacyKey).Scan(&stateAgain); err != nil {
		t.Fatalf("复查段状态失败: %v", err)
	}
	if state != beforeState || state != "confirmed" || confirmedAt != beforeConfirmed ||
		againConfirmed != beforeConfirmed || stateAgain != "confirmed" || poseX != beforePose {
		t.Errorf("同内容重放/重复确认不得改写证据或回退段状态：before=%s/%s/%s after=%s/%s/%s",
			beforeState, beforeConfirmed, beforePose, state, confirmedAt, poseX)
	}
	if confirmedAt == "" {
		t.Errorf("段推进必须落库 confirmed_at，实际为空")
	}
}
