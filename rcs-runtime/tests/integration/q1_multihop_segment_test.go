package integration

// Q1 多跳续段（D+A）独立验收用例（真 PG + 真实工作者；只写测试，不改业务实现）。
//
// 覆盖用户清单 ①–⑤：
//   ① 车辆到达 B 并回证后，下一轮工作者必须申请续段并下发 B→C（新订单）；
//   ② 每段使用新订单键 RO-<task>-<step>-s<seq>，段序号随段递增；
//   ③ 旧段证据（order_authorization / order_sequence_state / send_attempts）不被下一段覆盖；
//   ④ 段成功只确认本段：任务保持 RUNNING、WMS 不得投影 finished；
//   ⑤ 续段不可得（下一段资源被现场保护）时保持 RUNNING、不重发旧段。
//
// 基线：c417014（仅 D-01 首段，无续段）上应失败；5000781（D+A 实现）上应通过。
// 断言口径来自 rcs-architecture/23Q0契约扩展与迁移计划.md §11.1 与 23P0 ACC-R04-00。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// q1mTableExists 判断执行域表是否存在：红基线未应用迁移 0026 时 map_node_poses
// 不存在，用例按“几何缺失”的真实行为判定，而不是直接抛 SQL 错误。
func q1mTableExists(t *testing.T, testURL, table string) bool {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='rcs_core' AND table_name=$1`, table).Scan(&n); err != nil {
		t.Fatalf("查询表 %s 是否存在失败: %v", table, err)
	}
	return n > 0
}

// q1mHasColumn 判断执行域表是否已含某列（续段列只在 0026 之后存在）。
func q1mHasColumn(t *testing.T, testURL, table, column string) bool {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema='rcs_core' AND table_name=$1 AND column_name=$2`,
		table, column).Scan(&n); err != nil {
		t.Fatalf("查询列 %s.%s 是否存在失败: %v", table, column, err)
	}
	return n > 0
}

// q1mSeedActivation 登记站点生效激活指针（订单几何只从当前激活版本读取）。
func q1mSeedActivation(t *testing.T, testURL, siteID, activationID string) {
	t.Helper()
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
		 VALUES ($1,$2,'rel-q1m')
		 ON CONFLICT (site_id) DO UPDATE
		 SET activation_id=$2, release_id='rel-q1m', updated_at=now()`,
		siteID, activationID); err != nil {
		t.Fatalf("登记生效激活指针失败: %v", err)
	}
}

// q1mSeedNodePose 投影节点真实几何与当前激活版本的地图内容哈希（默认 R5 夹具）。
func q1mSeedNodePose(t *testing.T, testURL, siteID, activationID, mapID, nodeID string,
	x, y float64) {
	t.Helper()
	q1mSeedNodePoseRev(t, testURL, siteID, activationID, mapID, nodeID, q1mMapHashR5, x, y)
}

// q1mSeedNodePoseRev 投影节点几何并写入指定地图内容哈希（16 位十六进制，23Q0 §11.5）。
// 红基线无 0026 表时静默跳过，由行为断言判定。
func q1mSeedNodePoseRev(t *testing.T, testURL, siteID, activationID, mapID, nodeID,
	revision string, x, y float64) {
	t.Helper()
	if !q1mTableExists(t, testURL, "map_node_poses") {
		t.Logf("基线无 map_node_poses（0026 未应用）：节点 %s 无地图几何", nodeID)
		return
	}
	if q1mHasColumn(t, testURL, "map_node_poses", "map_revision") {
		if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
			`INSERT INTO rcs_core.map_node_poses
			 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, heading_rad, map_revision)
			 VALUES ($1,$2,$3,$4,$4,$5,$6,0,$7)
			 ON CONFLICT (site_id, activation_id, map_id, node_id) DO UPDATE
			 SET map_id=$3, x_m=$5, y_m=$6, map_revision=$7`,
			siteID, activationID, mapID, nodeID, x, y, revision); err != nil {
			t.Fatalf("投影节点位姿失败(%s): %v", nodeID, err)
		}
		return
	}
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.map_node_poses
		 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, heading_rad)
		 VALUES ($1,$2,$3,$4,$4,$5,$6,0)
		 ON CONFLICT (site_id, activation_id, map_id, node_id) DO UPDATE
		 SET map_id=$3, x_m=$5, y_m=$6`,
		siteID, activationID, mapID, nodeID, x, y); err != nil {
		t.Fatalf("投影节点位姿失败(%s): %v", nodeID, err)
	}
}

// q1mAttempt 是发送尝试行的测试视图（订单键来自协议引用）。
type q1mAttempt struct {
	CommandID   string
	OrderKey    string
	AttemptNo   int
	Disposition string
}

// q1mAttempts 按发送时间读取车辆全部发送尝试。
func q1mAttempts(t *testing.T, testURL, siteID, deviceID string) []q1mAttempt {
	t.Helper()
	rows, err := pgxMustConn(t, testURL).Query(context.Background(),
		`SELECT command_id, COALESCE(protocol_ref->>'orderId',''), attempt_no, disposition
		 FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2
		 ORDER BY sent_at, attempt_no`, siteID, deviceID)
	if err != nil {
		t.Fatalf("读取发送尝试失败: %v", err)
	}
	defer rows.Close()
	out := make([]q1mAttempt, 0, 4)
	for rows.Next() {
		var a q1mAttempt
		if err := rows.Scan(&a.CommandID, &a.OrderKey, &a.AttemptNo, &a.Disposition); err != nil {
			t.Fatalf("读取发送尝试行失败: %v", err)
		}
		out = append(out, a)
	}
	return out
}

// q1mLatestAttempt 返回最近一次发送尝试（续段回证需要“已下发命令”的命令 ID）。
func q1mLatestAttempt(t *testing.T, testURL, siteID, deviceID string) q1mAttempt {
	t.Helper()
	all := q1mAttempts(t, testURL, siteID, deviceID)
	if len(all) == 0 {
		t.Fatalf("车辆 %s 尚无发送尝试", deviceID)
	}
	return all[len(all)-1]
}

// q1mReportSucceeded 以控制事件回证“该命令已执行”（段末证据）。
func q1mReportSucceeded(t *testing.T, robot *fakeRobotAdapter, deviceID string, a q1mAttempt) {
	t.Helper()
	if err := robot.report(context.Background(), a.CommandID, &rcsv1.ProtocolCommandRef{
		ProtocolVersion: "fake", OrderId: a.OrderKey, OrderUpdateId: uint32Ptr(0),
	}); err != nil {
		t.Fatalf("回证命令 %s（订单 %s）执行成功失败: %v", a.CommandID, a.OrderKey, err)
	}
}

// q1mWaitOrderKey 等待适配器收到指定订单键的订单。
func q1mWaitOrderKey(t *testing.T, robot *fakeRobotAdapter, orderKey string,
	timeout time.Duration) *rcsv1.RobotOrder {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		robot.mu.Lock()
		order := robot.lastOrder
		robot.mu.Unlock()
		if order != nil && order.GetRobotOrderKey() == orderKey {
			return order
		}
		time.Sleep(10 * time.Millisecond)
	}
	robot.mu.Lock()
	last := robot.lastOrder
	calls := robot.sendCalls
	robot.mu.Unlock()
	got := "<nil>"
	if last != nil {
		got = last.GetRobotOrderKey()
	}
	t.Fatalf("等待订单 %s 下发超时（最近订单 %s，发送次数 %d）", orderKey, got, calls)
	return nil
}

// q1mWaitOtherOrder 等待适配器收到与 prevKey 不同的订单（续段订单）。
func q1mWaitOtherOrder(t *testing.T, robot *fakeRobotAdapter, prevKey string,
	timeout time.Duration) *rcsv1.RobotOrder {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		robot.mu.Lock()
		order := robot.lastOrder
		robot.mu.Unlock()
		if order != nil && order.GetRobotOrderKey() != "" &&
			order.GetRobotOrderKey() != prevKey {
			return order
		}
		time.Sleep(10 * time.Millisecond)
	}
	robot.mu.Lock()
	last := robot.lastOrder
	calls := robot.sendCalls
	robot.mu.Unlock()
	got := "<nil>"
	if last != nil {
		got = last.GetRobotOrderKey()
	}
	t.Fatalf("等待续段订单超时：上一段 %s 之后没有新订单键（最近订单 %s，发送次数 %d）",
		prevKey, got, calls)
	return nil
}

// q1mTaskState 读取任务状态与 WMS 投影。
func q1mTaskState(t *testing.T, testURL, siteID, taskID string) (int32, string) {
	t.Helper()
	var state int32
	var wms string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state, wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID).Scan(&state, &wms); err != nil {
		t.Fatalf("查询任务状态失败: %v", err)
	}
	return state, wms
}

// q1mOrderKeys 返回任务已登记的全部订单键（按订单键排序）。
func q1mOrderKeys(t *testing.T, testURL, siteID, taskID string) []string {
	t.Helper()
	rows, err := pgxMustConn(t, testURL).Query(context.Background(),
		`SELECT order_key FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 ORDER BY order_key`, siteID, taskID)
	if err != nil {
		t.Fatalf("读取订单键失败: %v", err)
	}
	defer rows.Close()
	out := make([]string, 0, 4)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatalf("读取订单键失败: %v", err)
		}
		out = append(out, key)
	}
	return out
}

// q1mSegmentRow 是续段行的测试视图。
type q1mSegmentRow struct {
	Seq      int
	State    string
	From     string
	To       string
	Partial  bool
	PoseSrc  string
	ExitNode string
}

// q1mSegment 读取订单键对应的续段行；缺列时点名“0026 未应用”。
func q1mSegment(t *testing.T, testURL, siteID, orderKey string) q1mSegmentRow {
	t.Helper()
	if !q1mHasColumn(t, testURL, "order_authorization", "segment_seq") {
		t.Fatalf("红基线缺少 order_authorization.segment_seq（迁移 0026 未应用，续段证据不可核对）")
	}
	var row q1mSegmentRow
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT segment_seq, segment_state, from_node_id, to_node_id,
		        COALESCE((target_pose->>'stepPartial')::boolean,false),
		        COALESCE(target_pose->>'poseSource',''),
		        COALESCE(target_pose->>'exitNodeId','')
		 FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).
		Scan(&row.Seq, &row.State, &row.From, &row.To, &row.Partial,
			&row.PoseSrc, &row.ExitNode); err != nil {
		t.Fatalf("读取续段行失败(%s): %v", orderKey, err)
	}
	return row
}

// q1mEvidenceSnapshot 汇总某订单键的**不可变证据**（授权段、目标位姿、段区间、
// 订单键、创建时间与发送尝试的协议引用）：续段推进只能新增本段行，不能改写旧段
// 这些字段。段状态从 planned 变 confirmed、尝试 disposition 从 attempted 变
// succeeded 属于正常推进，不纳入快照。
func q1mEvidenceSnapshot(t *testing.T, testURL, siteID, deviceID, orderKey string) string {
	t.Helper()
	var out string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT COALESCE(json_agg(x ORDER BY x::text)::text,'[]') FROM (
		   SELECT 'auth' AS src, jsonb_build_object(
		     'orderKey', o.order_key, 'segments', o.authorized_segments,
		     'targetPose', o.target_pose, 'seq', o.segment_seq,
		     'from', o.from_node_id, 'to', o.to_node_id,
		     'createdAt', o.created_at)::text AS body
		   FROM rcs_core.order_authorization o
		   WHERE o.site_id=$1 AND o.order_key=$2
		   UNION ALL
		   SELECT 'sequence', jsonb_build_object(
		     'planned', s.last_planned_seq, 'createdAt', s.created_at)::text
		   FROM rcs_core.order_sequence_state s
		   WHERE s.site_id=$1 AND s.robot_order_key=$2
		   UNION ALL
		   SELECT 'attempt', jsonb_build_object(
		     'commandId', a.command_id, 'attemptNo', a.attempt_no,
		     'protocolRef', a.protocol_ref)::text
		   FROM rcs_core.send_attempts a
		   WHERE a.site_id=$1 AND a.device_id=$3 AND a.protocol_ref->>'orderId'=$2
		 ) x`, siteID, orderKey, deviceID).Scan(&out); err != nil {
		t.Fatalf("快照订单证据失败(%s): %v", orderKey, err)
	}
	return out
}

// q1mOrderTail 返回订单释放上界。
func q1mOrderTail(order *rcsv1.RobotOrder) uint32 {
	return order.GetReleasedThroughSequence()
}

// q1mNodeActions 统计订单各节点挂载的业务动作数量。
func q1mNodeActions(order *rcsv1.RobotOrder) map[string]int {
	out := make(map[string]int, len(order.GetNodes()))
	for _, n := range order.GetNodes() {
		out[n.GetNodeId()] = len(n.GetActions())
	}
	return out
}

// TestQ1MultiHopSegmentContinuation（①②③④）——A→B→C→D 三跳、目标 D：
// 段末回证后逐段推进，每段新订单键、动作只在最后一段、旧段证据逐字不变、
// 任务全程保持 RUNNING 且从未投影 finished。
func TestQ1MultiHopSegmentContinuation(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedGraphEdge(t, testURL, siteID, "E-C-D", "C", "D", 1.0, "R-CD", "cg-cd", "D", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	seedResourceAuth(t, testURL, siteID, "R-CD", 1, "cg-cd")
	q1mSeedActivation(t, testURL, siteID, "act-q1m")
	q1mSeedNodePose(t, testURL, siteID, "act-q1m", "map-lab", "B", 33, 44)
	q1mSeedNodePose(t, testURL, siteID, "act-q1m", "map-lab", "C", 55, 66)
	q1mSeedNodePose(t, testURL, siteID, "act-q1m", "map-lab", "D", 77, 88)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1M-MULTI", "D", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1m-multi", "load-1",
		"robot.load", "", `{"station":"D"}`)

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	// ---- 第一段：A→B，不带业务动作，释放边界只到本段末端 ----
	seg1Key := fmt.Sprintf("RO-%s-load-1-s1", taskID)
	first := q1mWaitOrderKey(t, robot, seg1Key, 5*time.Second)
	if got := orderNodeIDs(first); len(got) != 2 || got[0] != "A" || got[1] != "B" {
		t.Fatalf("①：第一段订单节点应为 [A B]，实际 %v", got)
	}
	if n := q1mNodeActions(first)["B"]; n != 0 {
		t.Errorf("①：第一段只到 B（未到目标 D），不得挂业务动作，实际 B 上 %d 个", n)
	}
	if tail := q1mOrderTail(first); tail != 2 {
		t.Errorf("①：第一段释放边界只覆盖 A→B（2），实际 %d", tail)
	}
	if p := first.GetTargetPose(); p.GetXM() != 33 || p.GetYM() != 44 {
		t.Errorf("①：第一段目标位姿必须取自地图几何（33,44），实际 (%v,%v)",
			p.GetXM(), p.GetYM())
	}
	row1 := q1mSegment(t, testURL, siteID, seg1Key)
	if row1.Seq != 1 || row1.State != "planned" || !row1.Partial {
		t.Errorf("①：第一段应登记 seq=1/planned/stepPartial=true，实际 %+v", row1)
	}
	if row1.From != "A" || row1.To != "B" {
		t.Errorf("①：第一段进出口应为 A→B，实际 %s→%s", row1.From, row1.To)
	}

	attempt1 := q1mLatestAttempt(t, testURL, siteID, "V-1")
	if attempt1.OrderKey != seg1Key {
		t.Fatalf("①：最近发送尝试的订单键应为 %s，实际 %s", seg1Key, attempt1.OrderKey)
	}
	// ③ 旧段证据基线快照（授权行 + 序号状态 + 发送尝试）。
	evidence1 := q1mEvidenceSnapshot(t, testURL, siteID, "V-1", seg1Key)

	// 车辆到达 B 并回证“本段已执行”：下一轮工作者必须续段。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	q1mReportSucceeded(t, robot, "V-1", attempt1)

	// ---- 第二段：B→C，新订单键，仍不带业务动作 ----
	second := q1mWaitOtherOrder(t, robot, seg1Key, 6*time.Second)
	seg2Key := second.GetRobotOrderKey()
	if !strings.HasSuffix(seg2Key, "-s2") {
		t.Errorf("②：续段订单键必须按段递增（...-s2），实际 %s", seg2Key)
	}
	if got := orderNodeIDs(second); len(got) != 2 || got[0] != "B" || got[1] != "C" {
		t.Fatalf("①：续段订单节点应为 [B C]，实际 %v", got)
	}
	if n := q1mNodeActions(second)["C"]; n != 0 {
		t.Errorf("①：第二段只到 C（未到目标 D），不得挂业务动作，实际 C 上 %d 个", n)
	}
	row2 := q1mSegment(t, testURL, siteID, seg2Key)
	if row2.Seq != 2 || row2.From != "B" || row2.To != "C" || !row2.Partial {
		t.Errorf("②：第二段应登记 seq=2/B→C/stepPartial=true，实际 %+v", row2)
	}
	// ③ 旧段不得被续段覆盖：第一段仍为 confirmed 且证据逐字不变。
	if row1After := q1mSegment(t, testURL, siteID, seg1Key); row1After.State != "confirmed" ||
		row1After.Seq != 1 || !row1After.Partial || row1After.To != "B" {
		t.Errorf("③：第一段续段后被覆盖，实际 %+v", row1After)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND command_id=$2`, siteID, attempt1.CommandID); n != 1 {
		t.Errorf("③：第一段不得因续段重发，发送尝试应为 1，实际 %d", n)
	}

	attempt2 := q1mLatestAttempt(t, testURL, siteID, "V-1")
	if attempt2.OrderKey != seg2Key {
		t.Fatalf("②：续段最近发送尝试应为 %s，实际 %s", seg2Key, attempt2.OrderKey)
	}
	if attempt2.CommandID == attempt1.CommandID {
		t.Errorf("②：续段必须是新命令（新命令 ID），实际复用 %s", attempt1.CommandID)
	}
	evidence2 := q1mEvidenceSnapshot(t, testURL, siteID, "V-1", seg2Key)

	// 车辆到达 C 并回证第二段：最后一段才挂取货动作。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "C", "map-lab", 55, 66)
	q1mReportSucceeded(t, robot, "V-1", attempt2)

	third := q1mWaitOtherOrder(t, robot, seg2Key, 6*time.Second)
	seg3Key := third.GetRobotOrderKey()
	if !strings.HasSuffix(seg3Key, "-s3") {
		t.Errorf("②：第三段订单键应递增到 -s3，实际 %s", seg3Key)
	}
	if got := orderNodeIDs(third); len(got) != 2 || got[0] != "C" || got[1] != "D" {
		t.Fatalf("①：第三段订单节点应为 [C D]，实际 %v", got)
	}
	if n := q1mNodeActions(third)["D"]; n != 1 {
		t.Errorf("①：到达目标 D 的最后一段必须挂一个业务动作，实际 %d 个", n)
	}
	if n := q1mNodeActions(third)["C"]; n != 0 {
		t.Errorf("①：业务动作不得挂在中间节点 C，实际 %d 个", n)
	}
	if act := third.GetNodes()[1].GetActions()[0]; act.GetActionType() != "pick" {
		t.Errorf("①：load 的车型动作应为 pick，实际 %q", act.GetActionType())
	}
	if tail := q1mOrderTail(third); tail != 2 {
		t.Errorf("①：每段释放边界都只覆盖本段（2），实际 %d", tail)
	}
	row3 := q1mSegment(t, testURL, siteID, seg3Key)
	if row3.Seq != 3 || row3.Partial || row3.To != "D" {
		t.Errorf("②：第三段应登记 seq=3/C→D/stepPartial=false，实际 %+v", row3)
	}

	// ③ 旧段证据逐字不变（授权行、序号状态、发送尝试都不被后续段改写）。
	if after := q1mEvidenceSnapshot(t, testURL, siteID, "V-1", seg1Key); after != evidence1 {
		t.Errorf("③：第一段证据被后续段覆盖\n前: %s\n后: %s", evidence1, after)
	}
	if after := q1mEvidenceSnapshot(t, testURL, siteID, "V-1", seg2Key); after != evidence2 {
		t.Errorf("③：第二段证据被第三段覆盖\n前: %s\n后: %s", evidence2, after)
	}

	// ② 每段新订单键：三行不同键、段序号 1/2/3。
	keys := q1mOrderKeys(t, testURL, siteID, taskID)
	if len(keys) != 3 {
		t.Fatalf("②：三跳任务应登记 3 个订单键，实际 %d 个 %v", len(keys), keys)
	}
	if keys[0] == keys[1] || keys[1] == keys[2] || keys[0] == keys[2] {
		t.Errorf("②：每段必须使用新订单键，实际 %v", keys)
	}
	// 段级序号状态独立落库（每段一行）。
	for _, key := range []string{seg1Key, seg2Key} {
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_sequence_state
			 WHERE site_id=$1 AND robot_order_key=$2 AND last_confirmed_seq > 0`,
			siteID, key); n != 1 {
			t.Errorf("②：段 %s 应独立记录 confirmed 序号，实际 %d 条", key, n)
		}
	}
	// 同一 WMS 步骤三次迭代、三个不同命令 ID（续段意图独立）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1'`, taskID); n != 3 {
		t.Errorf("②：同一 WMS 步骤应有 3 条意图（首段+两次续段），实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(DISTINCT command_id) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND command_id <> ''`, taskID); n != 3 {
		t.Errorf("②：每段必须使用新命令 ID，实际不同命令 %d 个", n)
	}

	// ④ 段成功不判任务成功：第三段尚未执行，任务必须仍 RUNNING 且从未 finished。
	state, wms := q1mTaskState(t, testURL, siteID, taskID)
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("④：段成功不得判任务成功，任务应为 RUNNING(5)，实际 %d", state)
	}
	if wms == "finished" {
		t.Errorf("④：任务未到目标工位并完成最后一段，不得投影 WMS finished")
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND payload->>'taskId'=$2 AND payload->>'wmsState'='finished'`,
		siteID, taskID); n != 0 {
		t.Errorf("④：前两段确认后不得产生 WMS finished 回传，实际 %d 条", n)
	}
}

// TestQ1NoNextSegmentKeepsRunning（⑤）——A→B→C 目标 C：首段到 B 后下一段资源被
// 现场未知保护（续段授权不可得），任务必须保持 RUNNING、不重发旧段、不产生新订单。
func TestQ1NoNextSegmentKeepsRunning(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	q1mSeedActivation(t, testURL, siteID, "act-q1m-wait")
	q1mSeedNodePose(t, testURL, siteID, "act-q1m-wait", "map-lab", "B", 33, 44)
	q1mSeedNodePose(t, testURL, siteID, "act-q1m-wait", "map-lab", "C", 55, 66)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1M-WAIT", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1m-wait", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	seg1Key := fmt.Sprintf("RO-%s-load-1-s1", taskID)
	_ = q1mWaitOrderKey(t, robot, seg1Key, 5*time.Second)
	attempt1 := q1mLatestAttempt(t, testURL, siteID, "V-1")
	if attempt1.OrderKey != seg1Key {
		t.Fatalf("⑤：首段发送尝试订单键应为 %s，实际 %s", seg1Key, attempt1.OrderKey)
	}
	// 下一段资源被现场未知保护：续段授权必须申请失败。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='UNKNOWN'
		 WHERE site_id=$1 AND physical_resource_id='R-BC'`, siteID); err != nil {
		t.Fatalf("置续段资源保护失败: %v", err)
	}
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	q1mReportSucceeded(t, robot, "V-1", attempt1)
	// 等续段意图出现（本段段末证据已处理），再留静默窗口确认没有续段外发。
	waitFor(t, 1500*time.Millisecond, func() bool {
		return queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.command_intents
			 WHERE task_id=$1 AND step_key='load-1'`, taskID) >= 2
	})
	time.Sleep(900 * time.Millisecond)

	// 不重发旧段：首段命令仍只有一次发送尝试。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND command_id=$2`, siteID, attempt1.CommandID); n != 1 {
		t.Errorf("⑤：续段不可得时不得重发旧段，发送尝试应为 1，实际 %d", n)
	}
	robot.mu.Lock()
	last := robot.lastOrder
	calls := robot.sendCalls
	robot.mu.Unlock()
	if last == nil || last.GetRobotOrderKey() != seg1Key {
		got := "<nil>"
		if last != nil {
			got = last.GetRobotOrderKey()
		}
		t.Errorf("⑤：续段不可得时不得下发新订单，最近订单应为 %s，实际 %s", seg1Key, got)
	}
	if calls != 1 {
		t.Errorf("⑤：首段+续段总计只应外发 1 次（续段被拒），实际 %d 次", calls)
	}
	// 不产生续段行：任务只有首段一条订单授权。
	if keys := q1mOrderKeys(t, testURL, siteID, taskID); len(keys) != 1 || keys[0] != seg1Key {
		t.Errorf("⑤：续段不可得时不得登记新订单键，实际 %v", keys)
	}
	// 任务保持 RUNNING（等待条件恢复后重新申请），不得失败/成功。
	state, wms := q1mTaskState(t, testURL, siteID, taskID)
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("⑤：续段不可得时任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
	}
	if wms == "finished" {
		t.Errorf("⑤：续段不可得不得投影 WMS finished")
	}
	// 段级证据：本段只能停留在本段（不得出现续段行），确认时机不影响“不重发”结论。
	if row1 := q1mSegment(t, testURL, siteID, seg1Key); row1.State != "confirmed" {
		t.Logf("⑤：首段仍为 %s（续段授权不可得时本段确认可晚于续段申请），不影响不重发结论",
			row1.State)
	}
}

// TestQ1DirectEdgeWithoutAuthorizationRejected（⑦）——直达边 A→C 存在但资源处于
// 现场未知保护（不得新放行）时，订单编译必须拒绝：零外发、零发送尝试、任务保持 RUNNING。
func TestQ1DirectEdgeWithoutAuthorizationRejected(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-C", "A", "C", 1.0, "R-AC", "cg-ac", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AC", 1, "cg-ac")
	q1mSeedActivation(t, testURL, siteID, "act-q1m-deny")
	q1mSeedNodePose(t, testURL, siteID, "act-q1m-deny", "map-lab", "C", 55, 66)
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='UNKNOWN'
		 WHERE site_id=$1 AND physical_resource_id='R-AC'`, siteID); err != nil {
		t.Fatalf("置资源保护状态失败: %v", err)
	}

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1M-DENY", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1m-deny", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	time.Sleep(900 * time.Millisecond)

	robot.mu.Lock()
	last, calls := robot.lastOrder, robot.sendCalls
	robot.mu.Unlock()
	if last != nil || calls != 0 {
		got := "<nil>"
		if last != nil {
			got = fmt.Sprintf("%s(nodes=%v)", last.GetRobotOrderKey(), orderNodeIDs(last))
		}
		t.Errorf("⑦：资源未授权（现场未知保护）必须拒绝下发，实际发送 %d 次、订单 %s",
			calls, got)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != 0 {
		t.Errorf("⑦：未授权直达边不得登记发送尝试，实际 %d 条", n)
	}
	state, wms := q1mTaskState(t, testURL, siteID, taskID)
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("⑦：授权不可得时任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
	}
}
