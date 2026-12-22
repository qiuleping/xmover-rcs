package integration

// AL21-02 路径规划补证（真 PostgreSQL + 真实工作者 + 替身机器人）。
//
// 验收口径（doc/01RCS版本需求规划.md §21.3）：
//   - A→B→C 中 AB 边封闭、A→D→C 可通行时合法绕行，最终订单覆盖已释放边并运行到 C；
//   - 无备用边时任务明确等待、零订单；
//   - 备用边车型不兼容时同样等待，不得借绕行绕过车型限制。
//
// 实现为 D+A 分段订单：首段 A→D、续段 D→C 各用独立订单键；把两段节点按顺序拼接
// 即得到验收要求的 [A D C]，且每段 authorizedSegments 必须覆盖该段实际放行的边。
// 等待态在库内仍为可调度状态（TASK_ACCEPTED + wms wait），调度决策为 wait；仓库
// 没有独立 TASK_WAITING 枚举，原因文本由路径策略给出（无解时含“不可达/封路”）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// al21AuthSegment 是订单 authorized_segments 的测试视图。
type al21AuthSegment struct {
	SegmentID  string   `json:"segmentId"`
	EntryNode  string   `json:"entryNodeId"`
	ExitNode   string   `json:"exitNodeId"`
	ResourceID []string `json:"resourceIds"`
}

// al21OrderAuthSegments 读取指定订单键落库的授权段。
func al21OrderAuthSegments(t *testing.T, testURL, siteID, orderKey string) []al21AuthSegment {
	t.Helper()
	var raw string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT authorized_segments::text FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).Scan(&raw); err != nil {
		t.Fatalf("读取订单 %s 授权段失败: %v", orderKey, err)
	}
	var segs []al21AuthSegment
	if err := json.Unmarshal([]byte(raw), &segs); err != nil {
		t.Fatalf("解析订单 %s 授权段失败: %v", orderKey, err)
	}
	return segs
}

// al21SeedRouteSite 建 A→B→C 主路与可选 A→D→C 绕行边、资源授权与地图几何。
func al21SeedRouteSite(t *testing.T, withDetour bool) (*core.Store, *core.Scheduler, string) {
	t.Helper()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-1", "dom-a", "AGV")
	seedGraphEdge(t, testURL, "site-a", "E-A-B", "A", "B", 1, "R-AB", "cg-ab", "B", 1)
	seedGraphEdge(t, testURL, "site-a", "E-B-C", "B", "C", 1, "R-BC", "cg-bc", "C", 1)
	seedResourceAuth(t, testURL, "site-a", "R-AB", 1, "cg-ab")
	seedResourceAuth(t, testURL, "site-a", "R-BC", 1, "cg-bc")
	if withDetour {
		seedGraphEdge(t, testURL, "site-a", "E-A-D", "A", "D", 2, "R-AD", "cg-ad", "D", 1)
		seedGraphEdge(t, testURL, "site-a", "E-D-C", "D", "C", 2, "R-DC", "cg-dc", "C", 1)
		seedResourceAuth(t, testURL, "site-a", "R-AD", 1, "cg-ad")
		seedResourceAuth(t, testURL, "site-a", "R-DC", 1, "cg-dc")
	}
	seedActiveActivation(t, testURL, "site-a", "act-al21-02")
	for node, xy := range map[string][2]float64{
		"A": {11, 22}, "B": {33, 44}, "C": {55, 66}, "D": {77, 88},
	} {
		seedMapNodePose(t, testURL, "site-a", "act-al21-02", "map-lab", node, xy[0], xy[1])
	}
	return store, sched, testURL
}

// al21BlockEdge 以资源保护（实占）封住指定边经过的资源（路由见 protectedResources）。
func al21BlockEdge(t *testing.T, testURL, resourceID string) {
	t.Helper()
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.resource_authorizations SET state='OCCUPIED'
		 WHERE site_id='site-a' AND physical_resource_id=$1`, resourceID); err != nil {
		t.Fatalf("封路 %s 失败: %v", resourceID, err)
	}
}

// TestAL2102DetourCoversReleasedEdges 主场景：AB 封闭后绕行 A→D→C 并运行到 C。
func TestAL2102DetourCoversReleasedEdges(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := al21SeedRouteSite(t, true)
	al21BlockEdge(t, testURL, "R-AB")

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := al21SubmitTask(t, store, siteID, "EXT-AL21-02-DETOUR", "C", "",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)

	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})

	seg1Key := "RO-" + taskID + "-load-1-s1"
	first := waitOrderKey(t, robot, seg1Key, 5*time.Second)
	nodes1 := orderNodeIDs(first)
	if len(nodes1) != 2 || nodes1[0] != "A" || nodes1[1] != "D" {
		t.Fatalf("AB 封闭时首段应为 A→D，实际 %v", nodes1)
	}
	segs1 := al21OrderAuthSegments(t, testURL, siteID, seg1Key)
	if len(segs1) == 0 || !al21SegmentHasResource(segs1, "R-AD") || !al21SegmentExitsAt(segs1, "D") {
		t.Fatalf("首段授权段必须覆盖 R-AD 且出口为 D，实际 %+v", segs1)
	}
	if al21SegmentHasResource(segs1, "R-AB") {
		t.Fatalf("首段不得授权已封闭的 R-AB，实际 %+v", segs1)
	}

	// 到达 D 并回证首段成功，触发 D→C 续段。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "D", "map-lab", 77, 88)
	robot.mu.Lock()
	cmd1, ref1 := robot.lastCommandID, robot.lastProtocolRef
	robot.mu.Unlock()
	if err := robot.report(context.Background(), cmd1, ref1); err != nil {
		t.Fatalf("回证首段成功失败: %v", err)
	}

	second := waitOrderChange(t, robot, seg1Key, 5*time.Second)
	seg2Key := second.GetRobotOrderKey()
	nodes2 := orderNodeIDs(second)
	if len(nodes2) != 2 || nodes2[0] != "D" || nodes2[1] != "C" {
		t.Fatalf("续段应为 D→C，实际 %v", nodes2)
	}
	segs2 := al21OrderAuthSegments(t, testURL, siteID, seg2Key)
	if len(segs2) == 0 || !al21SegmentHasResource(segs2, "R-DC") || !al21SegmentExitsAt(segs2, "C") {
		t.Fatalf("续段授权段必须覆盖 R-DC 且出口为 C，实际 %+v", segs2)
	}

	// 两段节点拼接即验收要求的 [A D C]，且没有虚构的直达边。
	combined := append(append([]string{}, nodes1...), nodes2[1:]...)
	if strings.Join(combined, ",") != "A,D,C" {
		t.Fatalf("绕行路径节点应为 [A D C]，实际 %v", combined)
	}

	// 到达 C 并回证续段成功：任务必须收敛为 SUCCEEDED（运行到 C）。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "C", "map-lab", 55, 66)
	robot.mu.Lock()
	cmd2, ref2 := robot.lastCommandID, robot.lastProtocolRef
	robot.mu.Unlock()
	if err := robot.report(context.Background(), cmd2, ref2); err != nil {
		t.Fatalf("回证续段成功失败: %v", err)
	}
	waitTaskState(t, testURL, siteID, taskID, rcsv1.TaskState_TASK_SUCCEEDED, 5*time.Second)
}

// TestAL2102NoDetourWaitsWithNoOrder 无备用边：任务等待、零订单、零发送尝试。
func TestAL2102NoDetourWaitsWithNoOrder(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := al21SeedRouteSite(t, false)
	al21BlockEdge(t, testURL, "R-AB")

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := al21SubmitTask(t, store, siteID, "EXT-AL21-02-NODETOUR", "C", "",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)

	// 先取调度决策：必须明确等待并给出无路原因。
	r, err := sched.ScheduleDomain(context.Background(), siteID, "dom-a", []string{taskID})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d := decisionOf(t, r, taskID)
	if d.Status != "wait" {
		t.Fatalf("无备用边时应等待，实际 status=%s reason=%s", d.Status, d.Reason)
	}
	if !al21NoRouteReason(d.Reason) {
		t.Fatalf("等待原因必须明确指向无路/封路，实际 %q", d.Reason)
	}

	// 真实工作者运行一段时间：不得编单、不得外发。
	order, attempts := runOrderWorker(t, store, sched, robot, testURL, siteID, 900*time.Millisecond)
	if order != nil {
		t.Fatalf("无备用边时不得下发订单，实际 %s nodes=%v",
			order.GetRobotOrderKey(), orderNodeIDs(order))
	}
	if attempts != 0 {
		t.Fatalf("无备用边时不得登记发送尝试，实际 %d", attempts)
	}
	robot.mu.Lock()
	sends := robot.sendCalls
	robot.mu.Unlock()
	if sends != 0 {
		t.Fatalf("无备用边时适配器外发次数必须为 0，实际 %d", sends)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.vehicles WHERE site_id=$1 AND assigned_task_id=$2`,
		siteID, taskID); n != 0 {
		t.Fatalf("无路任务不得绑定车辆，实际 %d", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2`, siteID, taskID); n != 0 {
		t.Fatalf("无路任务不得占用资源，实际 %d", n)
	}
	var state int32
	var wms string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT state, wms_state FROM rcs_core.tasks WHERE task_id=$1`, taskID).
		Scan(&state, &wms); err != nil {
		t.Fatalf("读取任务状态失败: %v", err)
	}
	if rcsv1.TaskState(state) != rcsv1.TaskState_TASK_ACCEPTED || wms != "wait" {
		t.Fatalf("无路任务应停在等待（ACCEPTED/wait），实际 state=%d wms=%s", state, wms)
	}
}

// TestAL2102MachineIncompatibleDetourWaits 备用边车型不兼容：不得借绕行绕过车型限制。
func TestAL2102MachineIncompatibleDetourWaits(t *testing.T) {
	const siteID = "site-a"
	store, sched, testURL := al21SeedRouteSite(t, true)
	al21BlockEdge(t, testURL, "R-AB")
	// 绕行边只对叉车开放，本车是 AGV：搜索必须过滤，等价于无备用边。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.scheduling_graph SET machine_type='FORKLIFT'
		 WHERE site_id=$1 AND edge_id IN ('E-A-D','E-D-C')`, siteID); err != nil {
		t.Fatalf("设置绕行边车型限制失败: %v", err)
	}

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := al21SubmitTask(t, store, siteID, "EXT-AL21-02-MACHINE", "C", "AGV",
		rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)

	r, err := sched.ScheduleDomain(context.Background(), siteID, "dom-a", []string{taskID})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d := decisionOf(t, r, taskID)
	if d.Status != "wait" || !al21NoRouteReason(d.Reason) {
		t.Fatalf("备用边车型不兼容时应无路等待，实际 status=%s reason=%s", d.Status, d.Reason)
	}

	order, attempts := runOrderWorker(t, store, sched, robot, testURL, siteID, 900*time.Millisecond)
	if order != nil {
		t.Fatalf("备用边车型不兼容时不得下发订单，实际 %s nodes=%v",
			order.GetRobotOrderKey(), orderNodeIDs(order))
	}
	if attempts != 0 {
		t.Fatalf("备用边车型不兼容时不得登记发送尝试，实际 %d", attempts)
	}
	if n := activeReservationsOn(t, testURL, "R-AD"); n != 0 {
		t.Fatalf("车型不兼容的绕行边不得占用 R-AD，实际 %d", n)
	}
	if n := activeReservationsOn(t, testURL, "R-DC"); n != 0 {
		t.Fatalf("车型不兼容的绕行边不得占用 R-DC，实际 %d", n)
	}
}

// al21SegmentHasResource 判断授权段是否包含指定物理资源。
func al21SegmentHasResource(segs []al21AuthSegment, resourceID string) bool {
	for _, s := range segs {
		for _, rid := range s.ResourceID {
			if rid == resourceID {
				return true
			}
		}
	}
	return false
}

// al21SegmentExitsAt 判断授权段出口节点是否为指定节点。
func al21SegmentExitsAt(segs []al21AuthSegment, node string) bool {
	for _, s := range segs {
		if s.ExitNode == node {
			return true
		}
	}
	return false
}

// al21NoRouteReason 判断调度原因是否明确为无路/封路（仓库当前输出中文原因，未提供
// 稳定 NO_ROUTE 码；HTTP/设备契约中的 NO_ROUTE 语义在此按等价文本核对）。
func al21NoRouteReason(reason string) bool {
	for _, token := range []string{"NO_ROUTE", "无可行路径", "封路", "不可达", "无可用"} {
		if strings.Contains(reason, token) {
			return true
		}
	}
	return false
}
