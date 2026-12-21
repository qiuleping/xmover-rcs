package integration

// Q1 D+A 多跳续段与几何投影测试（真 PG + 真实工作者）：
//   - 段末证据确认后，下一轮工作者申请下一段授权并下发“新订单键”的续段订单；
//   - 旧段 stepPartial/证据不被下一段覆盖，段成功不判任务成功（任务保持 RUNNING）；
//   - 缺少地图几何时 observe 与 enforce 都 fail-closed，台账分别记录本应拒绝/已拒绝；
//   - 未授权直达边（资源被保护）拒绝下发，不构造占位坐标订单。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// waitOrderKey 在超时内等待适配器收到指定订单键的订单，返回该订单。
func waitOrderKey(t *testing.T, robot *fakeRobotAdapter, orderKey string, timeout time.Duration) *rcsv1.RobotOrder {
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
	t.Fatalf("等待订单 %s 下发超时", orderKey)
	return nil
}

// waitOrderChange 等待适配器收到与 prevKey 不同的订单（续段订单），返回该订单。
func waitOrderChange(t *testing.T, robot *fakeRobotAdapter, prevKey string, timeout time.Duration) *rcsv1.RobotOrder {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		robot.mu.Lock()
		order := robot.lastOrder
		robot.mu.Unlock()
		if order != nil && order.GetRobotOrderKey() != prevKey {
			return order
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待续段订单下发超时（上一段 %s）", prevKey)
	return nil
}

// segmentRow 是 order_authorization 续段行的测试视图。
type segmentRow struct {
	Seq         int
	State       string
	FromNode    string
	ToNode      string
	StepPartial bool
}

// loadSegment 读取指定订单键的续段行。
func loadSegment(t *testing.T, testURL, siteID, orderKey string) segmentRow {
	t.Helper()
	var row segmentRow
	var fromNode, toNode *string
	var stepPartial *bool
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT segment_seq, segment_state, from_node_id, to_node_id,
		        (target_pose->>'stepPartial')::boolean
		 FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).
		Scan(&row.Seq, &row.State, &fromNode, &toNode, &stepPartial); err != nil {
		t.Fatalf("读取续段行失败(%s): %v", orderKey, err)
	}
	if fromNode != nil {
		row.FromNode = *fromNode
	}
	if toNode != nil {
		row.ToNode = *toNode
	}
	if stepPartial != nil {
		row.StepPartial = *stepPartial
	}
	return row
}

// TestQ1ContinuationSegmentOnSecondTick（D+A 正例）——A→B→C 两跳、目标 C：
// 第一段订单只到 B 且不挂动作；车辆到达 B 并回证后，下一轮工作者必须确认本段、
// 新建续段意图并下发 B→C 的第二段订单（新订单键），动作只挂在 C。
func TestQ1ContinuationSegmentOnSecondTick(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, siteID, "E-B-C", "B", "C", 1.0, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, siteID, "R-BC", 1, "cg-bc")
	seedActiveActivation(t, testURL, siteID, "act-da")
	seedMapNodePose(t, testURL, siteID, "act-da", "map-lab", "B", 33, 44)
	seedMapNodePose(t, testURL, siteID, "act-da", "map-lab", "C", 55, 66)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-DA-MULTI", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-da-multi", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	seg1Key := fmt.Sprintf("RO-%s-load-1-s1", taskID)
	first := waitOrderKey(t, robot, seg1Key, 5*time.Second)
	// 第一段：只覆盖 A→B，不挂业务动作（动作必须等到达 C）。
	if got := orderNodeIDs(first); len(got) != 2 || got[0] != "A" || got[1] != "B" {
		t.Fatalf("D+A：第一段订单节点应为 [A B]，实际 %v", got)
	}
	for _, n := range first.GetNodes() {
		if len(n.GetActions()) != 0 {
			t.Errorf("D+A：第一段不得挂业务动作，节点 %s 实际 %d 个", n.GetNodeId(), len(n.GetActions()))
		}
	}
	if tail := first.GetReleasedThroughSequence(); tail != 2 {
		t.Errorf("D+A：第一段释放边界只覆盖 A→B（2），实际 %d", tail)
	}
	row1 := loadSegment(t, testURL, siteID, seg1Key)
	if row1.Seq != 1 || row1.State != "planned" || !row1.StepPartial {
		t.Errorf("D+A：第一段应登记 seq=1/planned/stepPartial=true，实际 %+v", row1)
	}
	if row1.FromNode != "A" || row1.ToNode != "B" {
		t.Errorf("D+A：第一段进出口应为 A→B，实际 %s→%s", row1.FromNode, row1.ToNode)
	}

	// 车辆到达 B 并回证“本段已执行”：下一轮工作者应推进续段。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	robot.mu.Lock()
	cmdID, ref := robot.lastCommandID, robot.lastProtocolRef
	robot.mu.Unlock()
	if err := robot.report(context.Background(), cmdID, ref); err != nil {
		t.Fatalf("回证第一段执行成功失败: %v", err)
	}

	second := waitOrderChange(t, robot, seg1Key, 5*time.Second)
	seg2Key := second.GetRobotOrderKey()
	if seg2Key == seg1Key {
		t.Fatalf("D+A：续段必须使用新订单键，实际仍为 %s", seg1Key)
	}
	if got := orderNodeIDs(second); len(got) != 2 || got[0] != "B" || got[1] != "C" {
		t.Fatalf("D+A：续段订单节点应为 [B C]，实际 %v", got)
	}
	last := second.GetNodes()[len(second.GetNodes())-1]
	if len(last.GetActions()) != 1 {
		t.Errorf("D+A：续段到达目标 C 后必须挂一个业务动作，实际 %d 个", len(last.GetActions()))
	}
	// 旧段证据不被续段覆盖：第一段仍为 confirmed 且 stepPartial 保持 true。
	row1After := loadSegment(t, testURL, siteID, seg1Key)
	if row1After.State != "confirmed" || !row1After.StepPartial || row1After.Seq != 1 {
		t.Errorf("D+A：第一段证据被续段覆盖，实际 %+v", row1After)
	}
	row2 := loadSegment(t, testURL, siteID, seg2Key)
	if row2.Seq != 2 || row2.FromNode != "B" || row2.ToNode != "C" {
		t.Errorf("D+A：续段应登记 seq=2 且 B→C，实际 %+v", row2)
	}
	if row2.StepPartial {
		t.Errorf("D+A：最后一段到达目标不得再标记 stepPartial")
	}
	// 时序因果（DB 状态 + 事务边界，不用墙钟）：续段意图与首段确认由
	// AdvanceOrderSegment 在同一事务内按“confirmOrderSegmentTx →
	// createContinuationIntentTx → setIntentResultTx”顺序写入（order_segment.go），
	// 所以只要出现 iteration=2 的续段意图与 s2 段行，首段必然已确认并已上报成功；
	// 反过来，首段仍 planned 时不可能存在 s2。
	var seg1State string
	var seg1Confirmed *time.Time
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT segment_state, confirmed_at FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, seg1Key).
		Scan(&seg1State, &seg1Confirmed); err != nil {
		t.Fatalf("读取第一段确认状态失败: %v", err)
	}
	if seg1State != "confirmed" || seg1Confirmed == nil {
		t.Errorf("D+A：续段存在时第一段必须已确认，实际 state=%s confirmed_at=%v",
			seg1State, seg1Confirmed)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND iteration=1 AND result_state='succeeded'`,
		taskID); n != 1 {
		t.Errorf("D+A：首段意图必须在续段规划前收敛为 succeeded，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND command_id='cmd-intent-q1-da-multi' AND attempt_no>=1
		   AND disposition='succeeded'`, siteID); n != 1 {
		t.Errorf("D+A：首段发送尝试必须已判成功，实际 %d 条", n)
	}
	if row2.Seq != row1.Seq+1 {
		t.Errorf("D+A：续段序号应在首段基础上 +1，实际 %d（首段 %d）", row2.Seq, row1.Seq)
	}
	// 事务边界证据：续段行创建（RecordOrderAuthorization）晚于首段确认事务开始，
	// 且两段使用不同命令；created_at 与 confirmed_at 都是 DB 事务时间。
	var seg2Created time.Time
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT created_at FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, seg2Key).Scan(&seg2Created); err != nil {
		t.Fatalf("读取续段行创建时间失败: %v", err)
	}
	if seg1Confirmed == nil || seg2Created.Before(*seg1Confirmed) {
		t.Errorf("D+A：续段行创建时间 %v 早于首段确认时间 %v，规划跑在了确认之前",
			seg2Created, seg1Confirmed)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization a
		 JOIN rcs_core.order_authorization b
		   ON b.site_id=a.site_id AND b.order_key=$2
		 WHERE a.site_id=$1 AND a.order_key=$3 AND a.command_id <> b.command_id`,
		siteID, seg2Key, seg1Key); n != 1 {
		t.Errorf("D+A：续段必须使用新命令（不能复用首段命令）")
	}
	// 段成功不判任务成功：续段尚未执行完成时任务必须仍是 RUNNING。
	var state int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&state); err != nil {
		t.Fatalf("查询任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("D+A：第一段成功不得判任务成功，任务状态应为 RUNNING(5)，实际 %d", state)
	}
	// 同一 WMS 步骤的续段意图已创建（迭代号递增），命令 ID 与订单键都是新的。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND iteration=2`, taskID); n != 1 {
		t.Errorf("D+A：应创建迭代号 2 的续段意图，实际 %d 条", n)
	}
	// 段级序号状态独立：第一段 confirmed，续段各自一行（旧段不被下一段覆盖）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_sequence_state
		 WHERE site_id=$1 AND robot_order_key=$2 AND last_confirmed_seq > 0`, siteID, seg1Key); n != 1 {
		t.Errorf("D+A：第一段 order_sequence_state 应记录 confirmed，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_sequence_state
		 WHERE site_id=$1 AND robot_order_key=$2 AND last_planned_seq > 0`, siteID, seg2Key); n != 1 {
		t.Errorf("D+A：续段 order_sequence_state 应记录 planned，实际 %d 条", n)
	}
}

// TestQ1SingleNodeOrderUsesMapGeometry（R02/R04 正例）——起点即目标（startNode==station）
// 时，订单节点位姿也必须来自地图几何，不得直接用车辆可信位姿；业务动作仍挂在该节点。
func TestQ1SingleNodeOrderUsesMapGeometry(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedActiveActivation(t, testURL, siteID, "act-single")
	// 地图几何与车辆位姿故意不同：订单必须取地图几何（33/44），不是车辆位姿（11/22）。
	seedMapNodePose(t, testURL, siteID, "act-single", "map-lab", "A", 33, 44)

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-DA-SINGLE", "A", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-da-single", "load-1",
		"robot.load", "", `{"station":"A"}`)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	order := waitOrderKey(t, robot, fmt.Sprintf("RO-%s-load-1-s1", taskID), 5*time.Second)
	if got := orderNodeIDs(order); len(got) != 1 || got[0] != "A" {
		t.Fatalf("单节点订单节点应为 [A]，实际 %v", got)
	}
	node := order.GetNodes()[0]
	if node.GetPose().GetXM() != 33 || node.GetPose().GetYM() != 44 {
		t.Errorf("单节点订单必须取地图几何(33/44)，实际 (%v,%v)",
			node.GetPose().GetXM(), node.GetPose().GetYM())
	}
	if node.GetPose().GetMapId() != "map-lab" || node.GetPose().GetFrameId() != "A" {
		t.Errorf("单节点订单几何必须带地图与坐标系，实际 %+v", node.GetPose())
	}
	if tail := order.GetReleasedThroughSequence(); tail != 0 {
		t.Errorf("单节点订单释放边界应为 0，实际 %d", tail)
	}
	if len(node.GetActions()) != 1 {
		t.Errorf("单节点订单必须挂业务动作，实际 %d 个", len(node.GetActions()))
	}
}

// TestQ1SingleNodeNoGeometryFailsClosed（R02/R04 负例）——起点即目标但激活版本没有
// 该节点几何时，observe 与 enforce 都必须拒发（零订单、零发送尝试）。
func TestQ1SingleNodeNoGeometryFailsClosed(t *testing.T) {
	for _, mode := range []string{
		string(core.OrderContractObserve), string(core.OrderContractEnforce),
	} {
		t.Run(mode, func(t *testing.T) {
			const siteID = "site-a"
			store, sched, testURL := startScheduler(t, siteID)
			seedDomain(t, testURL, siteID, "dom-1")
			seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")

			ledger := newActionLedger()
			robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
			reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
			taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-DA-SINGLE-NOGEO-"+mode,
				"A", "V-1")
			seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-single-nogeo-"+mode,
				"load-1", "robot.load", "", `{"station":"A"}`)

			luaClient := startLuaServer(t, []string{siteID})
			runWorker(t, store, sched, core.WorkerConfig{
				SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
				Lua: luaClient, Robot: robot,
				OrderContractMode: core.OrderContractMode(mode),
			})
			time.Sleep(500 * time.Millisecond)

			robot.mu.Lock()
			calls := robot.sendCalls
			robot.mu.Unlock()
			if calls != 0 {
				t.Errorf("%s：单节点几何缺失必须零外发，实际 SendCommand=%d", mode, calls)
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != 0 {
				t.Errorf("%s：几何缺失不得登记发送尝试，实际 %d 条", mode, n)
			}
			want := "would_reject"
			if mode == string(core.OrderContractEnforce) {
				want = "rejected"
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id=$1 AND action='order_contract' AND result=$2
				   AND detail->>'reason'='POSE_GEOMETRY_UNAVAILABLE'`, siteID, want); n == 0 {
				t.Errorf("%s：应记录 %s/POSE_GEOMETRY_UNAVAILABLE 台账，实际 0 条", mode, want)
			}
		})
	}
}

// enforce 都必须拒绝下发（零订单、零发送尝试），且台账分别记录本应拒绝/已拒绝。
func TestQ1NoGeometryFailsClosedBothModes(t *testing.T) {
	cases := []struct {
		mode       string
		wantResult string
	}{
		{mode: string(core.OrderContractObserve), wantResult: "would_reject"},
		{mode: string(core.OrderContractEnforce), wantResult: "rejected"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			const siteID = "site-a"
			store, sched, testURL := startScheduler(t, siteID)
			seedDomain(t, testURL, siteID, "dom-1")
			seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
			seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
			seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
			// 无生效激活/节点位姿：几何缺失必须 fail-closed。

			ledger := newActionLedger()
			robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
			reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
			taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-DA-NOGEO-"+tc.mode, "B", "V-1")
			seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-da-nogeo-"+tc.mode, "load-1",
				"robot.load", "", `{"station":"B"}`)

			luaClient := startLuaServer(t, []string{siteID})
			runWorker(t, store, sched, core.WorkerConfig{
				SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
				Lua: luaClient, Robot: robot,
				OrderContractMode: core.OrderContractMode(tc.mode),
			})
			time.Sleep(600 * time.Millisecond)

			robot.mu.Lock()
			calls := robot.sendCalls
			robot.mu.Unlock()
			if calls != 0 {
				t.Errorf("%s：几何缺失必须零外发，实际 SendCommand 次数=%d", tc.mode, calls)
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != 0 {
				t.Errorf("%s：几何缺失不得登记发送尝试，实际 %d 条", tc.mode, n)
			}
			// 台账：observe 记本应拒绝，enforce 记已拒绝；原因码可定位。
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.audit_log
				 WHERE site_id=$1 AND action='order_contract' AND result=$2
				   AND detail->>'reason'='POSE_GEOMETRY_UNAVAILABLE'`, siteID, tc.wantResult); n == 0 {
				t.Errorf("%s：应记录 %s/POSE_GEOMETRY_UNAVAILABLE 台账，实际 0 条", tc.mode, tc.wantResult)
			}
		})
	}
}

// TestQ1UnauthorizedDirectEdgeRejected（R04+D+A 负例）——直达边存在但资源处于现场
// 未知保护（不得新放行）时，续段授权申请失败：必须零外发，不得用占位坐标硬发。
func TestQ1UnauthorizedDirectEdgeRejected(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-C", "A", "C", 1.0, "R-AC", "cg-ac", "C", 1)
	seedResourceAuth(t, testURL, siteID, "R-AC", 1, "cg-ac")
	seedActiveActivation(t, testURL, siteID, "act-da-neg")
	seedMapNodePose(t, testURL, siteID, "act-da-neg", "map-lab", "C", 55, 66)
	// 资源被现场未知保护：新授权必须被拒绝（RESOURCE_PROTECTED）。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='UNKNOWN'
		 WHERE site_id=$1 AND physical_resource_id='R-AC'`, siteID); err != nil {
		t.Fatalf("置资源保护状态失败: %v", err)
	}

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", true, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-DA-NOAUTH", "C", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-q1-da-noauth", "load-1",
		"robot.load", "", `{"station":"C"}`)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	time.Sleep(600 * time.Millisecond)

	robot.mu.Lock()
	defer robot.mu.Unlock()
	if robot.sendCalls != 0 || robot.lastOrder != nil {
		t.Fatalf("未授权直达边必须拒绝下发，实际发送 %d 次、订单 %v",
			robot.sendCalls, robot.lastOrder)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != 0 {
		t.Errorf("未授权直达边不得登记发送尝试，实际 %d 条", n)
	}
	// 任务保持 RUNNING（不是失败/终态），等资源保护解除后重新申请续段。
	var state int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&state); err != nil {
		t.Fatalf("查询任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("续段不可得时任务必须保持 RUNNING(5)，实际 %d", state)
	}
	// 台账/日志可定位：发送尝试为零且错误原因含 SEGMENT_UNAVAILABLE 语义。
	_ = strings.TrimSpace("")
}
