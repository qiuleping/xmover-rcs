package integration

// ACC-R05-03（跨协议部分）：结果未知的重发必须同时满足两条“证据边界”——
// ① 旧代次（旧 epoch）一律零发布，拒绝码落在 STALE_EPOCH 一类；
// ② 线协议切换（2.1.0 → 3.0.1）后，同一台车/同一动作的去重结论不得复用：
//    必须按“结果未知”重新取证，取不到就冻结对账（DEDUP_UNPROVEN），不得照旧重发。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R05-03、20 §3.4（代次栅栏）、23Q0 §2.2（结果未知
// 分流）与不变量 I05/I06。HA 侧“切主后旧主重发被代次栅栏拒绝”的库级证据见
// tests/ha/neg_r0503_ha_test.go；本文件补协议层零发布与跨协议去重不复用的用例。

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1ACCR0503StaleEpochResendZeroPublish 验证旧代次重发在协议层零发布：
// 许可复核以 STALE_EPOCH 拒绝时，处置必须是 REJECTED_BEFORE_SEND 且报文数为 0。
func TestQ1ACCR0503StaleEpochResendZeroPublish(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	permit := &fakePermit{}
	permit.set(nil, status.Error(codes.FailedPrecondition,
		"STALE_EPOCH: 本进程代次 1 落后于站点当前代次 2，拒绝外发"))
	client := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"AGV-21:2.1.0"}, permit, true)
	collector := vdaCollect(t, broker, "collect-r0503-epoch", "rcs/sim/#")

	order := vgTypedOrder(t, "RK-R0503-EPOCH")
	// 只验代次栅栏：不声明地图版本，避免被 ACC-R02-03 的能力门禁先行拒绝。
	order.MapRevision = ""
	// 旧代次重发：同一 commandId 的第二次尝试。
	rep, err := client.SendCommand(ctx,
		gatewayOrderReq("site-a", "AGV-21", "CMD-R0503-EPOCH", order))
	if err != nil {
		t.Fatalf("证据缺失：代次拒绝应返回拒绝回复而不是 RPC 错误，实际 %v", err)
	}
	if got := rep.GetDisposition(); got != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
		t.Errorf("行为错：旧代次重发必须 REJECTED_BEFORE_SEND，实际 %v", got)
	}
	if code := rep.GetReason().GetCode(); code != "STALE_EPOCH" {
		t.Errorf("证据缺失：旧代次的拒绝码应为 STALE_EPOCH，实际 %q（message=%q）",
			code, rep.GetReason().GetMessage())
	}
	permit.mu.Lock()
	calls := permit.calls
	permit.mu.Unlock()
	if calls != 1 {
		t.Errorf("证据缺失：发令许可必须被复核一次（零发布来自代次栅栏而不是没走许可），实际 %d 次", calls)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(collector.messages()); n != 0 {
		t.Errorf("行为错：旧代次重发必须零 MQTT 发布，实际 %d 条报文", n)
	}
}

// r0503ProtocolSwitchAdapter 在假适配器外面包一层“当前线协议档”的可去重能力：
// 用来模拟同一台车从 2.1.0（已签收车型，可查询可去重）切换到 3.0.1（未登记车型，
// 两项能力都不成立），并统计核心是否重新取过能力。
type r0503ProtocolSwitchAdapter struct {
	*fakeRobotAdapter
	mu     sync.Mutex
	dedup  bool
	probes int
}

// GetCapabilities 按当前协议档返回能力矩阵，并记录取证次数。
func (a *r0503ProtocolSwitchAdapter) GetCapabilities(context.Context,
	*rcsv1.DeviceRequest, ...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	a.mu.Lock()
	a.probes++
	dedup := a.dedup
	a.mu.Unlock()
	return &rcsv1.DeviceCapabilities{
		SupportsTypedOrder: true,
		Actions: []*rcsv1.SupportedAction{
			{ActionType: "pick", CanQueryResult: dedup, CanDeduplicate: dedup},
			{ActionType: "drop", CanQueryResult: dedup, CanDeduplicate: dedup},
		},
	}, nil
}

// setDedup 切换当前协议档的去重能力（true=2.1.0 已签收，false=3.0.1 未登记）。
func (a *r0503ProtocolSwitchAdapter) setDedup(dedup bool) {
	a.mu.Lock()
	a.dedup = dedup
	a.mu.Unlock()
}

// probesCount 返回累计能力取证次数。
func (a *r0503ProtocolSwitchAdapter) probesCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.probes
}

// TestQ1ACCR0503ProtocolSwitchDedupNotReused 覆盖跨协议去重结论不复用：
// 2.1.0 下取到的“可去重”结论在切到 3.0.1 后必须重新取证（零重发 + DEDUP_UNPROVEN 冻结）。
func TestQ1ACCR0503ProtocolSwitchDedupNotReused(t *testing.T) {
	store, sched, testURL, taskID, base := seedUnknownResultScenario(t, "EXT-R0503-PROTO")
	robot := &r0503ProtocolSwitchAdapter{fakeRobotAdapter: base, dedup: true}

	luaClient := startLuaServer(t, []string{"site-a"})
	workerCfg := core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot, OrderContractMode: core.OrderContractEnforce,
	}
	cancel, done := runWorker(t, store, sched, workerCfg)
	defer cancel()

	// 阶段一（2.1.0）：结果未知 + 已签收回去重 → 必须真的按原命令重发一次。
	if !waitFor(t, 5*time.Second, func() bool {
		base.mu.Lock()
		defer base.mu.Unlock()
		return base.sendCalls >= 1
	}) {
		t.Fatalf("证据缺失：2.1.0 档下核心没有走到按原命令重发（能力取证 %d 次），"+
			"跨协议对照不成立", robot.probesCount())
	}
	if robot.probesCount() == 0 {
		t.Fatalf("证据缺失：阶段一未调用 GetCapabilities，去重结论无从产生")
	}
	// 静默切换：先停 worker 并等它真正退出。切换瞬间在飞的工作周期可能已经读到
	// 2.1.0 档的“可去重”结论，切换后落地的这次重发不属于“复用结论”，若计入会
	// 在慢机器上稳定误报（本机 master 基线 10/10 复现）。停下来再切，才测得到
	// “切换后的行为”。
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("证据缺失：worker 未在 5s 内退出，协议切换无法静默进行")
	}

	// 协议切换（2.1.0 → 3.0.1）：新协议适配器不认识旧命令（结果未知），
	// 且该协议档的车型未登记 pick 能力（不可查询、不可去重）。
	base.mu.Lock()
	delete(base.commands, "cmd-q1-mode")
	base.mu.Unlock()
	ctx := context.Background()
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.send_attempts
		 SET disposition='attempted',
		     protocol_ref=jsonb_set(coalesce(protocol_ref,'{}'::jsonb),
		                            '{protocolVersion}','"3.0.1"'::jsonb)
		 WHERE site_id='site-a' AND device_id='V-1'`); err != nil {
		t.Fatalf("模拟协议切换失败: %v", err)
	}
	robot.setDedup(false)

	// 行为基线：worker 已停、协议档已切，此后任何重发都只能来自复用旧结论。
	base.mu.Lock()
	sendsBefore := base.sendCalls
	base.mu.Unlock()
	probesBefore := robot.probesCount()
	attemptsBefore := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`)

	// 重启 worker（配置不变，去重能力已随协议档变为不可去重）。
	cancelWorker, _ := runWorker(t, store, sched, workerCfg)
	defer cancelWorker()

	// 观察窗口：轮询到“切换后重新取证”或“出现复用旧结论的重发”或到上限（5s）。
	// 原实现固定 sleep 600ms，重载机器上调度周期不足会漏掉取证，误判为“未重新取证”。
	const switchObserveMax = 5 * time.Second
	deadline := time.Now().Add(switchObserveMax)
	for {
		base.mu.Lock()
		sendsNow := base.sendCalls
		base.mu.Unlock()
		if sendsNow != sendsBefore || robot.probesCount() > probesBefore || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 再留 ≥10 个调度周期（Interval 20ms）：条件一成立就跳出时，也要给“复用旧结论”
	// 的重发留出发生窗口，保证原断言语义（不得重发）不被提前退出削弱。
	time.Sleep(250 * time.Millisecond)

	// 行为：切换后不得再按原命令重发。
	base.mu.Lock()
	sendsAfter := base.sendCalls
	base.mu.Unlock()
	if sendsAfter != sendsBefore {
		t.Errorf("行为错：3.0.1 档下仍按原命令重发 %d 次（2.1.0 的去重结论被跨协议复用）",
			sendsAfter-sendsBefore)
	}
	// 行为：不得登记新的发送尝试。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`); n != attemptsBefore {
		t.Errorf("行为错：切换后新增了发送尝试，实际 %d 条，期望 %d 条", n, attemptsBefore)
	}
	// 证据：切换后必须重新取证（协议档变了，旧结论不再有效）。
	if robot.probesCount() <= probesBefore {
		t.Errorf("证据缺失：协议切换后未重新调用 GetCapabilities（%d → %d），"+
			"去重结论被跨协议沿用", probesBefore, robot.probesCount())
	}
	// 证据：冻结必须落库，且命令结果按未知处理。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n < 1 {
		t.Errorf("证据缺失：缺少 frozen/DEDUP_UNPROVEN 冻结台账，无法证明按未知处理")
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='unknown'`, taskID); n != 1 {
		t.Errorf("证据缺失：enforce 下切换后的命令结果必须冻结为 unknown，实际 %d 条", n)
	}
}
