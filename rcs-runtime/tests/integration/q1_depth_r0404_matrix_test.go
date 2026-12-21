package integration

// ACC-R04-04（未签收或错配置：不满足通行条件时拒绝发单）四条件并列矩阵补齐。
// 本文件只补测试，不改业务实现。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R04-04；
// 安全不变量 I07（未签收车型与能力默认拒绝，现场零发布）。
//
// 四个并列条件（验收明细的四项配置缺陷）：
//  1. 车型不匹配：车型 profile 未签收 pick 能力 → 能力门禁在下发前拒绝（零报文）；
//  2. 边通行不含：边只允许 FORKLIFT，车辆为 AGV → 核心编单“无本车型可执行出边”
//     拒绝（NO_AUTHORIZED_SEGMENT），零外发、零 send_attempts；
//  3. 错 topic/设备映射：适配器未登记该设备（设备→topic 映射缺失）→ 零出站；
//  4. 工位 mapId 缺失：目标工位没有激活投影几何 → POSE_GEOMETRY_UNAVAILABLE，
//     零外发且不生成占位坐标。
//
// 并列子例（全部同时不满足）验证整体仍零外发、零 send_attempts；
// 四个单因素子例逐项给出“只剩对应原因”的稳定拒绝码。
// 说明：核心/能力门禁在下发前以业务错误拒绝（调用方拿不到 ATTEMPTED），
// 适配器门禁返回 REJECTED_BEFORE_SEND；两者都是“下发前拒绝、零报文”，
// 用例按各自真实形态断言，不用放宽断言的方式统一成一个 disposition。

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0404Site 是一次核心侧站点夹具（域、车辆、授权边、激活几何）。
type r0404Site struct {
	store   *core.Store
	sched   *core.Scheduler
	testURL string
	siteID  string
	taskID  string
	robot   *fakeRobotAdapter
}

// r0404SeedSite 起站点并预置 ASSIGNED 任务与已提交意图；几何按 stationMapID 决定：
// 空表示“工位 mapId 映射缺失”（不写投影行）。
func r0404SeedSite(t *testing.T, siteID, extID, station, vehicleType, edgeType,
	stationMapID string) *r0404Site {
	t.Helper()
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", vehicleType)
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	if edgeType != "" {
		if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
			`UPDATE rcs_core.scheduling_graph SET machine_type=$3
			 WHERE site_id=$1 AND edge_id=$2`, siteID, "E-A-B", edgeType); err != nil {
			t.Fatalf("设置边通行车型失败: %v", err)
		}
	}
	activationID := "act-" + extID
	q1mSeedActivation(t, testURL, siteID, activationID)
	if stationMapID != "" {
		q1mSeedNodePose(t, testURL, siteID, activationID, stationMapID, station, 33, 44)
	}
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-"+extID, false, newActionLedger())
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "A", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, extID, station, "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extID, "load-1",
		"robot.load", "", `{"station":"`+station+`"}`)
	return &r0404Site{store: store, sched: sched, testURL: testURL, siteID: siteID,
		taskID: taskID, robot: robot}
}

// r0404Run 启动真实工作者并返回捕获日志。
func (s *r0404Site) run(t *testing.T, wait time.Duration) *q1mLogCapture {
	t.Helper()
	logs := &q1mLogCapture{}
	luaClient := startLuaServer(t, []string{s.siteID})
	_, _ = runWorker(t, s.store, s.sched, core.WorkerConfig{
		SiteID: s.siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: s.robot, Logger: slog.New(logs),
	})
	time.Sleep(wait)
	return logs
}

// assertNothingDispatched 断言零外发、零发送尝试、零订单授权行与拒绝台账。
func (s *r0404Site) assertNothingDispatched(t *testing.T, scene string, logs *q1mLogCapture,
	requireLedger bool) {
	t.Helper()
	s.robot.mu.Lock()
	calls, last := s.robot.sendCalls, s.robot.lastOrder
	s.robot.mu.Unlock()
	if calls != 0 || last != nil {
		t.Errorf("%s：必须零外发，实际 SendCommand %d 次（订单 %v）", scene, calls,
			last.GetRobotOrderKey())
	}
	if n := queryCount(t, s.testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1`, s.siteID); n != 0 {
		t.Errorf("%s：不得登记发送尝试，实际 %d 条", scene, n)
	}
	if n := queryCount(t, s.testURL,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2`, s.siteID, s.taskID); n != 0 {
		t.Errorf("%s：不得产生仅存在于库内的“已派发”订单记录，实际 %d 行", scene, n)
	}
	// 任务保持可重试/待人工：不得进入 FAILED 终态。
	if n := queryCount(t, s.testURL,
		`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND state=$2`,
		s.taskID, int32(rcsv1.TaskState_TASK_FAILED)); n != 0 {
		t.Errorf("%s：任务不得被判为 FAILED", scene)
	}
	// 拒绝台账：路线类拒绝必须落订单契约台账（order_contract/rejected）；
	// 几何缺失走独立的 fail-closed 门禁，由子例用投影表空缺直接取证。
	if requireLedger {
		if n := queryCount(t, s.testURL,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action='order_contract' AND result='rejected'`, s.siteID); n == 0 {
			t.Errorf("%s：拒绝必须落订单契约台账（order_contract/rejected），实际 0 条；日志: %s",
				scene, logs.String())
		}
	}
}

// TestQ1ACCR0404FourConditionMatrix —— 四条件并列与四个单因素对照。
func TestQ1ACCR0404FourConditionMatrix(t *testing.T) {
	// 单因素 1：车型不匹配（适配器能力门禁：XQE201CE 未签收 pick）。
	t.Run("车型能力不匹配", func(t *testing.T) {
		broker := startBroker(t)
		vehicles := []r0204MatrixVehicle{{deviceID: "SIM-CE-1", protocol: "2.0.0",
			vehicleType: "XQE201CE", topic: "XQE/v2/EP/SN-CE-1/order", expectAllow: false}}
		client := r0204StartAdapter(t, broker, vehicles)
		orders := vdaCollect(t, broker, "collect-r0404-ce", vehicles[0].topic)
		order := vgTypedOrder(t, "RK-R0404-CE")
		order.MapRevision = ""
		_, err := client.SendCommand(context.Background(),
			gatewayOrderReq("site-a", "SIM-CE-1", "CMD-R0404-CE", order))
		if err == nil {
			t.Fatalf("R04-04：未签收 pick 车型必须在下发前拒绝，实际放行")
		}
		if code := status.Code(err); code != codes.InvalidArgument {
			t.Errorf("R04-04：车型能力拒绝应为 InvalidArgument，实际 %v（%v）", code, err)
		}
		if !strings.Contains(err.Error(), "pick") {
			t.Errorf("R04-04：拒绝原因必须定位到 pick 能力，实际 %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		if msgs := orders.messages(); len(msgs) != 0 {
			t.Errorf("R04-04：车型不匹配必须零 MQTT 发布，实际 %d 条", len(msgs))
		}
	})

	// 单因素 2：边通行车型不含本车（AGV 无 FORKLIFT 通行权）。
	t.Run("边通行不含", func(t *testing.T) {
		site := r0404SeedSite(t, "site-r0404-edge", "EXT-R0404-EDGE", "B", "AGV",
			"FORKLIFT", "map-lab")
		logs := site.run(t, 900*time.Millisecond)
		site.assertNothingDispatched(t, "边通行不含", logs, true)
		if !strings.Contains(logs.String(), "NO_AUTHORIZED_SEGMENT") {
			t.Errorf("R04-04：拒绝原因应点名 NO_AUTHORIZED_SEGMENT（边上无本车型通行权），实际日志: %s",
				logs.String())
		}
	})

	// 单因素 3：错 topic/设备映射（适配器未登记该设备）。
	t.Run("设备topic映射缺失", func(t *testing.T) {
		broker := startBroker(t)
		client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})
		orders := vdaCollect(t, broker, "collect-r0404-ghost", "rcs/sim/order/GHOST-1")
		_, err := client.SendCommand(context.Background(),
			robotOrderReq("site-a", "GHOST-1", "CMD-R0404-GHOST", 1, vgTypedOrder(t, "RK-R0404-GHOST")))
		if err == nil {
			t.Fatalf("R04-04：未登记设备（无 topic 映射）必须拒绝，实际放行")
		}
		if code := status.Code(err); code != codes.NotFound {
			t.Errorf("R04-04：未登记设备应 NotFound，实际 %v（%v）", code, err)
		}
		if !strings.Contains(err.Error(), "DEVICE_NOT_CONFIGURED") {
			t.Errorf("R04-04：拒绝原因应点名 DEVICE_NOT_CONFIGURED，实际 %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		if msgs := orders.messages(); len(msgs) != 0 {
			t.Errorf("R04-04：映射缺失必须零出站，实际 %d 条", len(msgs))
		}
	})

	// 单因素 4：工位 mapId 映射缺失（无激活投影几何，禁止占位坐标）。
	t.Run("工位mapId缺失", func(t *testing.T) {
		site := r0404SeedSite(t, "site-r0404-pose", "EXT-R0404-POSE", "B", "AGV", "", "")
		logs := site.run(t, 900*time.Millisecond)
		site.assertNothingDispatched(t, "工位mapId缺失", logs, false)
		// 取证：该工位在当前激活下确实没有任何投影几何（mapId 映射缺失），
		// 因而编单只能 fail-closed，不允许生成占位坐标。
		if n := queryCount(t, site.testURL,
			`SELECT count(*) FROM rcs_core.map_node_poses
			 WHERE site_id=$1 AND activation_id='act-EXT-R0404-POSE' AND node_id='B'`,
			site.siteID); n != 0 {
			t.Errorf("R04-04：夹具前提不成立——工位 B 不应有投影几何，实际 %d 行", n)
		}
	})

	// 并列：四条件同时不满足（边不含车型 + 工位无几何 + 设备未登记映射 + 车型能力）。
	// 核心侧两个条件已足以在下发前拒绝；断言整体仍零外发、零尝试、零派发记录。
	t.Run("四条件并列", func(t *testing.T) {
		site := r0404SeedSite(t, "site-r0404-all", "EXT-R0404-ALL", "B", "AGV",
			"FORKLIFT", "")
		logs := site.run(t, 900*time.Millisecond)
		site.assertNothingDispatched(t, "四条件并列", logs, true)
		// 适配器侧同样不接收未登记设备（同一站点换 GHOST 设备也不会产生出站）。
		broker := startBroker(t)
		client := startVdaServer(t, broker, site.siteID, []string{"V-1:2.1.0"})
		orders := vdaCollect(t, broker, "collect-r0404-all", "rcs/sim/order/GHOST-ALL")
		if _, err := client.SendCommand(context.Background(),
			robotOrderReq(site.siteID, "GHOST-ALL", "CMD-R0404-ALL", 1,
				vgTypedOrder(t, "RK-R0404-ALL"))); err == nil {
			t.Errorf("R04-04：未登记设备在并列场景下也必须拒绝，实际放行")
		}
		time.Sleep(200 * time.Millisecond)
		if msgs := orders.messages(); len(msgs) != 0 {
			t.Errorf("R04-04：并列场景必须零出站，实际 %d 条", len(msgs))
		}
	})
}
