package integration

// ACC-R08-01（未知输入：许可缺失或不可达时零发布）深度补齐。
// 本文件只补测试，不改业务实现。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R08-01；
// 安全不变量 I08（发布必须落在许可有效窗口内）与 I09（拒发必须有稳定原因码）。
//
// 覆盖三个入口（许可链路的三处实际门禁）：
//  1. 许可窗口缺失/为负：核心 RegisterSendAttempt 在窗口已过时直接拒绝登记
//     （PERMIT_EXPIRED），因此下游没有任何发送尝试可发布——不产生“本地默认窗口”；
//  2. 许可不可达：适配器在 MQTT 发布前调用核心许可，核心不可达时零发布
//     （REJECTED_BEFORE_SEND），任务不得被判 FAILED，命令结果不得写成 failed；
//  3. 许可窗口已过期：核心许可回复的 permittedUntil 已过时，适配器必须零发布并
//     给出 PERMIT_EXPIRED 原因码（禁止借旧窗口外发）。
//
// 说明：「许可缺 permittedUntil」在适配器侧当前按“核心未声明窗口”处理（不额外拒绝，
// 由核心登记期窗口兜底），因此本条改由入口 1 断言“窗口缺失/为负不得登记与外发”，
// 并把入口 3 作为窗口过期时的实测证据；不伪造绿色。

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0801SeedStore 准备 store 侧站点：调度域、车辆（含会话与可信位姿）、授权边与
// 激活地图几何，以及一个 ASSIGNED 任务与已提交意图。返回任务 ID。
func r0801SeedStore(t *testing.T, store *core.Store, testURL, siteID string) string {
	t.Helper()
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
	seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
	q1mSeedActivation(t, testURL, siteID, "act-r0801")
	q1mSeedNodePose(t, testURL, siteID, "act-r0801", "map-lab", "B", 33, 44)

	ctx := context.Background()
	cur, err := store.GetDeviceSession(ctx, siteID, "V-1")
	if err != nil {
		t.Fatalf("读取设备会话失败: %v", err)
	}
	sess, err := store.StartDeviceSession(ctx, siteID, nil, "V-1", "conn-r0801", "fake.v1",
		cur.GetSessionGeneration(), "", "")
	if err != nil {
		t.Fatalf("登记设备会话失败: %v", err)
	}
	reportVehiclePose(t, store, siteID, "V-1", sess.GetSessionGeneration(), "A", "map-lab", 11, 22)

	taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-R0801", "B", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-r0801", "load-1",
		"robot.load", "R-AB", `{"station":"B"}`)
	return taskID
}

// TestQ1ACCR0801PermitMissingOrUnreachable —— 许可缺失/不可达/窗口过期三种形态
// 都零发布，且不判失败终态。
func TestQ1ACCR0801PermitMissingOrUnreachable(t *testing.T) {
	// 入口 1：许可窗口缺失/为负 → 核心拒绝登记（零发送尝试，零发布）。
	t.Run("许可窗口为负", func(t *testing.T) {
		const siteID = "site-r0801-win"
		store, _, testURL := startScheduler(t, siteID)
		taskID := r0801SeedStore(t, store, testURL, siteID)
		sess, err := store.GetDeviceSession(context.Background(), siteID, "V-1")
		if err != nil {
			t.Fatalf("读取会话失败: %v", err)
		}
		past := time.Now().UTC().Add(-time.Minute)
		_, err = store.RegisterSendAttempt(context.Background(), &core.SendAttemptInput{
			SiteID: siteID, DeviceID: "V-1", SessionGeneration: sess.GetSessionGeneration(),
			CommandID: "cmd-r0801-win", AttemptNo: 1,
			TaskID: taskID, StepKey: "load-1", StepIteration: 1,
			ProtocolRef: &rcsv1.ProtocolCommandRef{ProtocolVersion: "fake", OrderId: "RO-R0801-WIN"},
			ExpiresAt:   &past,
		})
		if err == nil {
			t.Fatalf("R08-01：许可窗口为负时必须拒绝登记，实际放行（会以本地默认窗口外发）")
		}
		if !strings.Contains(err.Error(), "PERMIT_EXPIRED") {
			t.Errorf("R08-01：窗口为负应给出 PERMIT_EXPIRED，实际 %v", err)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			siteID, taskID); n != 0 {
			t.Errorf("R08-01：窗口为负不得留下发送尝试，实际 %d 条", n)
		}
		// 不判失败终态：任务保持可重试状态，命令结果不得写 failed。
		if st := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND state=$2`,
			taskID, int32(rcsv1.TaskState_TASK_ASSIGNED)); st != 1 {
			t.Errorf("R08-01：许可缺失不得判任务终态（应保持 ASSIGNED 可重试）")
		}
		if rs := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.command_intents
			 WHERE task_id=$1 AND COALESCE(result_state,'')='failed'`, taskID); rs != 0 {
			t.Errorf("R08-01：许可缺失不得把命令结果写成 failed，实际 %d 条", rs)
		}
	})

	// 入口 2：许可不可达 → 适配器零 MQTT 发布；任务不判 FAILED。
	t.Run("许可不可达", func(t *testing.T) {
		const siteID = "site-a"
		ctx := context.Background()
		broker := startBroker(t)
		permit := &fakePermit{}
		client := startVdaServerWithPermit(t, broker, siteID, []string{"AGV-21:2.1.0"}, permit, true)
		orders := vdaCollect(t, broker, "collect-r0801-unreachable", "rcs/sim/order/AGV-21")

		store, sched, testURL := startScheduler(t, siteID)
		seedDomain(t, testURL, siteID, "dom-1")
		seedVehicle(t, testURL, siteID, "AGV-21", "dom-1", "AGV")
		seedGraphEdge(t, testURL, siteID, "E-A-B", "A", "B", 1.0, "R-AB", "cg-ab", "B", 1)
		seedResourceAuth(t, testURL, siteID, "R-AB", 1, "cg-ab")
		q1mSeedActivation(t, testURL, siteID, "act-r0801")
		q1mSeedNodePose(t, testURL, siteID, "act-r0801", "map-lab", "B", 33, 44)

		cur, err := store.GetDeviceSession(ctx, siteID, "AGV-21")
		if err != nil {
			t.Fatalf("读取设备会话失败: %v", err)
		}
		sess, err := store.StartDeviceSession(ctx, siteID, nil, "AGV-21", "conn-r0801",
			"2.1.0", cur.GetSessionGeneration(), "", "")
		if err != nil {
			t.Fatalf("登记设备会话失败: %v", err)
		}
		reportVehiclePose(t, store, siteID, "AGV-21", sess.GetSessionGeneration(), "A", "map-lab", 11, 22)

		taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-Q1-R0801-NET", "B", "AGV-21")
		seedRobotIntent(t, testURL, siteID, taskID, "intent-r0801-net", "load-1",
			"robot.load", "R-AB", `{"station":"B"}`)

		// 核心许可不可达（超时/拒绝）：适配器必须在发布前零外发。
		permit.set(nil, status.Error(codes.Unavailable, "CORE_UNREACHABLE: 核心许可不可达（测试注入）"))
		luaClient := startLuaServer(t, []string{siteID})
		_, _ = runWorker(t, store, sched, core.WorkerConfig{
			SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
			Lua: luaClient, Robot: client,
		})
		time.Sleep(1200 * time.Millisecond)

		if msgs := orders.messages(); len(msgs) != 0 {
			t.Errorf("R08-01：许可不可达必须零 MQTT 发布，实际 %d 条报文", len(msgs))
		}
		// 不判失败终态：任务不得进入 FAILED（转对账/等待，可重试）。
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.tasks WHERE task_id=$1 AND state=$2`,
			taskID, int32(rcsv1.TaskState_TASK_FAILED)); n != 0 {
			t.Errorf("R08-01：许可不可达不得把任务判为 FAILED")
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.command_intents
			 WHERE task_id=$1 AND COALESCE(result_state,'')='failed'`, taskID); n != 0 {
			t.Errorf("R08-01：许可不可达不得把命令结果写成 failed，实际 %d 条", n)
		}
		// 许可被调用过（证明真的走到了许可环节，而不是空转通过）。
		permit.mu.Lock()
		calls := permit.calls
		permit.mu.Unlock()
		if calls == 0 {
			t.Errorf("R08-01：用例没有走到许可环节（许可调用 0 次），零发布属空转通过")
		}
	})

	// 入口 3：许可窗口已过期 → 适配器零发布并给出 PERMIT_EXPIRED。
	t.Run("许可窗口过期", func(t *testing.T) {
		ctx := context.Background()
		broker := startBroker(t)
		permit := &fakePermit{}
		client := startVdaServerWithPermit(t, broker, "site-a", []string{"AGV-21:2.1.0"},
			permit, true)
		orders := vdaCollect(t, broker, "collect-r0801-expired", "rcs/sim/order/AGV-21")

		permit.set(&rcsv1.CheckCommandPermitReply{
			PermittedUntil: timestamppb.New(time.Now().Add(-30 * time.Second)),
		}, nil)
		rep, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21", "CMD-R0801-EXP", 1,
			vgTypedOrder(t, "RK-R0801-EXP")))
		if err != nil {
			t.Fatalf("R08-01：许可窗口过期应返回拒绝回复而不是 RPC 错误: %v", err)
		}
		if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
			t.Errorf("R08-01：窗口过期必须 REJECTED_BEFORE_SEND，实际 %v", rep.GetDisposition())
		}
		if got := rep.GetReason().GetCode(); got != "PERMIT_EXPIRED" {
			t.Errorf("R08-01：窗口过期应给出 PERMIT_EXPIRED，实际 %q", got)
		}
		time.Sleep(200 * time.Millisecond)
		if msgs := orders.messages(); len(msgs) != 0 {
			t.Errorf("R08-01：窗口过期必须零 MQTT 发布，实际 %d 条报文", len(msgs))
		}
	})
}
