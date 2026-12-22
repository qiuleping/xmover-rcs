package integration

// 对应行为（Q1 段停摆恢复，worker.SegmentStallTimeout 默认 max(5×ResendAfter, 10s)）：
// 车辆已到段末、适配器长期没有终态证据时，只允许对 **partial 段**（段末不是任务站点、
// 不挂业务动作）做停摆恢复——“确认本段 + 新键重派续段”；**末段**（段末即任务站点、
// 业务动作已挂在段末节点）必须保持等待，不得被误判重派，否则同一站点会被重复执行
// 取放货。同时要求车辆到段末后**不再用同一订单键重编译**（同键重编译改变内容会撞
// SEGMENT_AUTHORIZATION_IMMUTABLE 不可变护栏，只能不重发、等证据或恢复）。
//
// 正例（partial 段恢复并新键重派）见 TestQ1StalledSegmentRecoveredAndRedispatched；
// 本文件补它没有覆盖的最后一环：末段不误判重派、末段不重编译同键（含位姿更新
// 跨在“段末判定”与“订单编译”之间的交错窗口，见 PoseJitter 用例）。

import (
	"strings"
	"testing"
	"time"

	"log/slog"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// q1negSeedLastSegment 预置“目标站点即单跳段末”的末段场景：车辆在 A、目标 B，
// 首段订单就是末段（stepPartial=false，load 动作挂在 B）。
// 返回存储/库地址/适配器/任务 ID/订单键/日志捕获（stallTimeout 为停摆阈值）。
func q1negSeedLastSegment(t *testing.T, extTaskID, activationID string,
	stallTimeout time.Duration) (*core.Store, string, *fakeRobotAdapter, string, string, *q1mLogCapture) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	seedActiveActivation(t, testURL, siteID, activationID)
	seedMapNodePose(t, testURL, siteID, activationID, "map-lab", "B", 33, 44)

	// autoReport=false：适配器只收命令、不回执行证据（模拟末段停摆）。
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, newActionLedger())
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, extTaskID, "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extTaskID, "load-1",
		"robot.load", "", `{"station":"B"}`)

	logs := &q1mLogCapture{}
	luaClient := startLuaServer(t, []string{siteID})
	runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		SegmentStallTimeout: stallTimeout,
		Lua:                 luaClient, Robot: robot, Logger: slog.New(logs),
	})
	segKey := "RO-" + taskID + "-load-1-s1"
	waitOrderKey(t, robot, segKey, 5*time.Second)
	// 车辆到达段末 B，但始终没有终态证据。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	return store, testURL, robot, taskID, segKey, logs
}

// TestQ1NegStallRecoverySkipsLastSegment 末段停摆不得触发恢复重派（不得换键、不得
// 新增发送尝试、不得改写段行证据、任务保持 RUNNING）。
func TestQ1NegStallRecoverySkipsLastSegment(t *testing.T) {
	const siteID = "site-a"
	_, testURL, robot, taskID, segKey, _ := q1negSeedLastSegment(t,
		"EXT-Q1-NEG-STALL-LAST", "act-stall-last", 300*time.Millisecond)

	rowBefore := loadSegment(t, testURL, siteID, segKey)
	if rowBefore.StepPartial {
		t.Fatalf("目标站点即段末，末段 stepPartial 应为 false，实际 %+v（用例前提不成立）", rowBefore)
	}
	robot.mu.Lock()
	baseSends := robot.sendCalls
	robot.mu.Unlock()
	baseAttempts := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID)
	if baseSends == 0 || baseAttempts == 0 {
		t.Fatalf("前提不成立：首单未外发（sends=%d attempts=%d）", baseSends, baseAttempts)
	}

	// 观察窗远超 SegmentStallTimeout（300ms）。
	time.Sleep(1500 * time.Millisecond)

	robot.mu.Lock()
	lastKey := ""
	if robot.lastOrder != nil {
		lastKey = robot.lastOrder.GetRobotOrderKey()
	}
	sends := robot.sendCalls
	robot.mu.Unlock()
	if sends != baseSends {
		t.Errorf("末段停摆不得重派：到段末后外发次数应保持 %d，实际 %d（最近订单 %s）",
			baseSends, sends, lastKey)
	}
	if lastKey != segKey {
		t.Errorf("末段停摆不得换键重派：最近订单应为 %s，实际 %s", segKey, lastKey)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, siteID); n != baseAttempts {
		t.Errorf("末段停摆不得新增发送尝试：应保持 %d 条，实际 %d 条", baseAttempts, n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND step_key='load-1' AND iteration>1`, taskID); n != 0 {
		t.Errorf("末段停摆不得创建续段意图（iteration>1），实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization WHERE site_id=$1 AND task_id=$2`,
		siteID, taskID); n != 1 {
		t.Errorf("末段停摆只有一条段行，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='order_contract' AND result='recovered'
		   AND detail->>'reason'='SEGMENT_STALL_RECOVERED'`, siteID); n != 0 {
		t.Errorf("末段不得记 SEGMENT_STALL_RECOVERED 恢复台账，实际 %d 条", n)
	}
	// 段行证据（段序号/状态/端点/partial 标记）必须保持首次下发值。
	if rowAfter := loadSegment(t, testURL, siteID, segKey); rowAfter != rowBefore {
		t.Errorf("末段停摆不得改写段行证据：before=%+v after=%+v", rowBefore, rowAfter)
	}
	// 任务保持 RUNNING（末段无终态证据时既不得判成功，也不得被判失败）。
	if state, wms := q1mTaskState(t, testURL, siteID, taskID); rcsv1.TaskState(state) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("末段等待证据期间任务必须保持 RUNNING(5)，实际 %d（wms=%s）", state, wms)
	}
}

// TestQ1NegStallNoRecompileAtSegmentEnd 车辆到段末后不得再用同一订单键重编译：
// 段末已无“移动”可做，重编译只会撞 SEGMENT_AUTHORIZATION_IMMUTABLE 不可变护栏，
// 每个调度周期刷一条 drive task failed 告警（订单内容与车端执行证据不一致的风险
// 由护栏兜住，但“不再重编译同键”的要求必须由闸门自己保证）。
//
// 根因与现状（本地真 PG 复现结论）：
//   - worker 的段末闸门 segmentEndReached 按段行 to_node 判定，**不区分** partial 与
//     末段，末段（目标站点即段末、stepPartial=false）同样命中，闸门本身没有漏末段；
//   - 真正漏的是“判定与编单各自读一次车辆位置”：闸门读到起点 A、随后编单读到段末 B
//     时，同键订单被编译成不同内容，被 order_authorization 的不可变护栏拒绝一次。
//     该交错窗口亚毫秒级，CI 全量套件负载下会自然命中，单跑几乎命中不到；
//   - 修复后 driveIntent 每轮只取一次位置快照并同时供闸门与编单使用，
//     TestQ1NegStallNoRecompileUnderPoseJitter 用高频位姿更新把该窗口放大成确定性
//     用例（修复前稳定红，拒绝 1~3 次）。
//
// 最小复现：
//
//	RCS_TEST_PG_URL='postgres://postgres@127.0.0.1:55437/postgres?sslmode=disable' \
//	  go test -count=1 -run TestQ1NegStallNoRecompileAtSegmentEnd ./tests/integration/
func TestQ1NegStallNoRecompileAtSegmentEnd(t *testing.T) {
	const siteID = "site-a"
	_, testURL, robot, _, segKey, logs := q1negSeedLastSegment(t,
		"EXT-Q1-NEG-STALL-RECOMPILE", "act-stall-recompile", 300*time.Millisecond)
	rowBefore := loadSegment(t, testURL, siteID, segKey)
	if rowBefore.StepPartial {
		t.Fatalf("目标站点即段末，末段 stepPartial 应为 false，实际 %+v（用例前提不成立）", rowBefore)
	}
	robot.mu.Lock()
	baseSends := robot.sendCalls
	robot.mu.Unlock()

	time.Sleep(1500 * time.Millisecond)

	// 到段末后不再重编译同键：日志里不应再出现不可变护栏拒绝。
	if n := strings.Count(logs.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); n != 0 {
		t.Errorf("车辆到段末后仍在重编译同一订单键 %s：不可变护栏拒绝 %d 次"+
			"（每个调度周期一条 drive task failed 告警）；"+
			"段末判定与订单编译必须共用同一位置快照（见 internal/core/worker.go 的 "+
			"driveIntent / segmentEndReached）", segKey, n)
	}
	// 安全底线仍必须成立：零新增外发。
	robot.mu.Lock()
	sends := robot.sendCalls
	robot.mu.Unlock()
	if sends != baseSends {
		t.Errorf("到段末后不得外发新订单：外发次数应保持 %d，实际 %d", baseSends, sends)
	}
}

// TestQ1NegStallNoRecompileUnderPoseJitter 锁定“段末判定与订单编译必须使用同一位置
// 快照”：车辆在非段末 A 与段末 B 之间连续上报位姿（5ms 一次抖动）时，同一订单键的
// 已下发授权不得被重编译覆盖。
//
// 真实缺陷形态不是“段末判定漏了末段”，而是判定与编单**各自读一次**车辆位置：
// worker 先读位置判段末、再读位置编单，两次读之间落一次位姿更新（车辆正好走到
// 段末）时，判定读到 A（非段末）而编单读到 B（起点变 B），同键订单内容改变，被
// SEGMENT_AUTHORIZATION_IMMUTABLE 拒绝一次。CI 全量套件负载下这个亚毫秒窗口会
// 自然命中，单跑则几乎命中不到；本用例用高频位姿更新把窗口放大成确定性回归：
// 修复前稳定红（拒绝 1~3 次），修复后必须为 0。
func TestQ1NegStallNoRecompileUnderPoseJitter(t *testing.T) {
	const siteID = "site-a"
	store, testURL, robot, taskID, segKey, logs := q1negSeedLastSegment(t,
		"EXT-Q1-NEG-STALL-JITTER", "act-stall-jitter", 300*time.Millisecond)
	if row := loadSegment(t, testURL, siteID, segKey); row.StepPartial {
		t.Fatalf("目标站点即段末，末段 stepPartial 应为 false，实际 %+v（用例前提不成立）", row)
	}
	robot.mu.Lock()
	baseSends := robot.sendCalls
	robot.mu.Unlock()

	deadline := time.Now().Add(1200 * time.Millisecond)
	for i := 0; time.Now().Before(deadline); i++ {
		if i%2 == 0 {
			reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
		} else {
			reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 收尾停在段末，并给跨在最后一次位姿更新上的 tick 一个排空窗口再断言。
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "B", "map-lab", 33, 44)
	time.Sleep(300 * time.Millisecond)

	if n := strings.Count(logs.String(), "SEGMENT_AUTHORIZATION_IMMUTABLE"); n != 0 {
		t.Errorf("位姿更新期间仍在重编译同一订单键 %s：不可变护栏拒绝 %d 次"+
			"（段末判定与订单编译各读一次车辆位置，两次读之间位姿更新即撞护栏）；"+
			"根因见 internal/core/worker.go 的 segmentEndReached 与 "+
			"internal/core/order.go 的 robotOrderForIntent", segKey, n)
	}
	robot.mu.Lock()
	sends := robot.sendCalls
	robot.mu.Unlock()
	if sends != baseSends {
		t.Errorf("位姿更新期间不得外发新订单：外发次数应保持 %d，实际 %d", baseSends, sends)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.order_authorization WHERE site_id=$1 AND task_id=$2`,
		siteID, taskID); n != 1 {
		t.Errorf("同一段只应有一条授权行，实际 %d 条", n)
	}
}
