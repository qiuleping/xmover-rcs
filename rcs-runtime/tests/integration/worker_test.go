package integration

// Q01 核心工作者集成测试（真 PG + bufconn Lua）：验证 WMS 任务 load → wait → unload
// 经调度分配、Lua 求值、许可复核、设备命令下发、执行证据回传、终态与资源释放
// 的完整链路，以及工作者停止后重启从命令意图恢复且不重复物理动作。

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// actionLedger 记录现场已执行过的物理动作（按命令 ID 去重，模拟车端幂等）。
type actionLedger struct {
	mu      sync.Mutex
	actions map[string]string // commandId -> actionType
	counts  map[string]int
}

// newActionLedger 构造物理动作台账。
func newActionLedger() *actionLedger {
	return &actionLedger{actions: make(map[string]string), counts: make(map[string]int)}
}

// run 记录一次命令执行；同一命令 ID 重发不重复计数（现场幂等）。
func (l *actionLedger) run(commandID, actionType string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.actions[commandID]; ok {
		return
	}
	l.actions[commandID] = actionType
	l.counts[actionType]++
}

// total 返回物理动作总数。
func (l *actionLedger) total() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, c := range l.counts {
		n += c
	}
	return n
}

// count 返回指定动作类型次数。
func (l *actionLedger) count(actionType string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[actionType]
}

// fakeRobotAdapter 是测试用机器人适配器：实现会话登记、快照刷新、命令下发与
// 执行证据上报（autoReport 关闭时模拟设备长时间未回执，用于重启恢复用例）。
type fakeRobotAdapter struct {
	store      *core.Store
	siteID     string
	deviceID   string
	generation uint64
	seq        uint64
	autoReport bool
	ledger     *actionLedger
	commands   map[string]string // commandId -> actionType
	lastOrder  *rcsv1.RobotOrder // 最近一次收到的类型化订单（协议字段断言）
	// D+A 续段用例：记录最近一次命令与协议引用，供测试在“车辆到达段末”后手工回证。
	lastCommandID   string
	lastProtocolRef *rcsv1.ProtocolCommandRef
	mu              sync.Mutex
	sendCalls       int
}

// newFakeRobotAdapter 登记设备会话并上报自动模式快照（位置节点 N1）。
func newFakeRobotAdapter(t *testing.T, store *core.Store, siteID, deviceID,
	connectionID string, autoReport bool, ledger *actionLedger) *fakeRobotAdapter {
	t.Helper()
	ctx := context.Background()
	f := &fakeRobotAdapter{
		store: store, siteID: siteID, deviceID: deviceID,
		autoReport: autoReport, ledger: ledger, commands: make(map[string]string),
	}
	cur, err := store.GetDeviceSession(ctx, siteID, deviceID)
	if err != nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	rep, err := store.StartDeviceSession(ctx, siteID, nil, deviceID, connectionID, "fake.v1",
		cur.GetSessionGeneration(), "", "")
	if err != nil {
		t.Fatalf("登记会话失败: %v", err)
	}
	f.generation = rep.GetSessionGeneration()
	if _, err := store.ReportDeviceState(ctx, siteID, &rcsv1.ReportDeviceStateRequest{
		Context: devCtx(siteID),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: f.generation},
			SnapshotSeq: uint64(time.Now().UnixNano()),
			ObservedAt:  timestamppb.Now(),
			Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
			// R04 起订单编译要求起点带地图与真实坐标（禁止 0 坐标兜底）。
			Pose: &rcsv1.Pose{FrameId: "N1", MapId: "map-lab", XM: 11, YM: 22},
		},
		FullSnapshot: true,
	}); err != nil {
		t.Fatalf("上报设备状态失败: %v", err)
	}
	return f
}

// SendCommand 受理动作或类型化订单：按现场幂等记录物理动作；autoReport 时同步上报成功证据。
func (f *fakeRobotAdapter) SendCommand(ctx context.Context, in *rcsv1.SendCommandRequest,
	_ ...grpc.CallOption) (*rcsv1.SendCommandReply, error) {
	f.mu.Lock()
	f.sendCalls++
	cmdType := in.GetRobotAction().GetActionType()
	protocolRef := &rcsv1.ProtocolCommandRef{ProtocolVersion: "fake", ActionId: in.GetCommandId()}
	if order := in.GetRobotOrder(); order != nil {
		f.lastOrder = order
		protocolRef = &rcsv1.ProtocolCommandRef{
			ProtocolVersion: "fake", OrderId: order.GetRobotOrderKey(),
			OrderUpdateId: uint32Ptr(order.GetUpdateIndex()),
		}
		for _, n := range order.GetNodes() {
			for _, a := range n.GetActions() {
				if a.GetActionType() != "" {
					cmdType = a.GetActionType()
				}
			}
		}
	}
	f.commands[in.GetCommandId()] = cmdType
	f.lastCommandID = in.GetCommandId()
	f.lastProtocolRef = protocolRef
	f.mu.Unlock()
	f.ledger.run(in.GetCommandId(), cmdType)
	if f.autoReport {
		time.Sleep(10 * time.Millisecond)
		if err := f.report(ctx, in.GetCommandId(), protocolRef); err != nil {
			return nil, status.Errorf(codes.Internal, "fake report failed: %v", err)
		}
	}
	return &rcsv1.SendCommandReply{
		Disposition: rcsv1.SendCommandReply_ATTEMPTED,
		ProtocolRef: protocolRef,
	}, nil
}

// report 按会话代次与递增 controlSeq 上报执行成功证据。
func (f *fakeRobotAdapter) report(ctx context.Context, commandID string,
	protocolRef *rcsv1.ProtocolCommandRef) error {
	f.seq++
	_, err := f.store.ReportControlEvent(ctx, f.siteID, &rcsv1.ReportControlEventRequest{
		Context:    devCtx(f.siteID),
		Session:    &rcsv1.DeviceSession{DeviceId: f.deviceID, SessionGeneration: f.generation},
		EventId:    "fake-" + commandID + "-succeeded",
		ControlSeq: f.seq,
		ObservedAt: timestamppb.Now(),
		Evidence: &rcsv1.ReportControlEventRequest_Execution{
			Execution: &rcsv1.ExecutionEvidence{
				CommandId: commandID, ProtocolRef: protocolRef,
				State:      rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
				ObservedAt: timestamppb.Now(), EvidenceSource: "fake",
			},
		},
	})
	return err
}

// QueryExecution 返回命令当前证据：已知命令视为运行中，未知命令返回未找到。
func (f *fakeRobotAdapter) QueryExecution(ctx context.Context, in *rcsv1.QueryExecutionRequest,
	_ ...grpc.CallOption) (*rcsv1.QueryExecutionReply, error) {
	f.mu.Lock()
	_, ok := f.commands[in.GetCommandId()]
	f.mu.Unlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 设备未受理该命令")
	}
	return &rcsv1.QueryExecutionReply{Evidence: &rcsv1.ExecutionEvidence{
		CommandId:  in.GetCommandId(),
		State:      rcsv1.ExecutionState_EXECUTION_RUNNING,
		ObservedAt: timestamppb.Now(), EvidenceSource: "fake",
	}}, nil
}

// GetCapabilities 返回类型化订单能力（R1 订单链路断言）：现场按命令 ID 幂等去重
// 且能回答 QueryExecution，因此如实声明 CanDeduplicate/CanQueryResult（R05 依据）。
func (f *fakeRobotAdapter) GetCapabilities(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	return &rcsv1.DeviceCapabilities{
		SupportsTypedOrder: true,
		Actions: []*rcsv1.SupportedAction{
			{ActionType: "pick", CanQueryResult: true, CanDeduplicate: true},
			{ActionType: "drop", CanQueryResult: true, CanDeduplicate: true},
		},
	}, nil
}

// GetDeviceState 返回当前自动模式快照。
func (f *fakeRobotAdapter) GetDeviceState(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceSnapshot, error) {
	return &rcsv1.DeviceSnapshot{
		Session:     &rcsv1.DeviceSession{DeviceId: f.deviceID, SessionGeneration: f.generation},
		SnapshotSeq: uint64(time.Now().UnixNano()),
		ObservedAt:  timestamppb.Now(),
		Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
		Pose:        &rcsv1.Pose{FrameId: "N1", MapId: "map-lab", XM: 11, YM: 22},
	}, nil
}

// seedWorkerSite 初始化工作者测试站点：调度域、车辆、单边调度图与资源容量。
func seedWorkerSite(t *testing.T, testURL, siteID, vehicleID string) {
	t.Helper()
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, vehicleID, "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
	seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
	// D+A：订单 targetPose 只取激活版本的地图几何（缺少时核心 fail-closed）。
	seedActiveActivation(t, testURL, siteID, "act-worker")
	seedMapNodePose(t, testURL, siteID, "act-worker", "map-lab", "P-01", 30, 40)
}

// submitLoadWaitUnload 提交 WMS 有序动作 load → wait → unload 任务并返回 taskID。
func submitLoadWaitUnload(t *testing.T, store *core.Store, siteID, extID string) string {
	t.Helper()
	rep, err := store.SubmitTask(context.Background(), siteID, "test", "",
		taskSpec(extID, rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01"),
			actionSpec(rcsv1.TaskAction_WAIT, "P-01"),
			actionSpec(rcsv1.TaskAction_UNLOAD, "P-01")))
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	return rep.GetTask().GetTaskId()
}

// waitTaskState 轮询任务状态直至满足期望或超时，返回最终状态与 WMS 投影。
func waitTaskState(t *testing.T, testURL, siteID, taskID string,
	want rcsv1.TaskState, timeout time.Duration) (rcsv1.TaskState, string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var state int32
		var wmsState string
		err := conn.QueryRow(context.Background(),
			`SELECT state, wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
			taskID, siteID).Scan(&state, &wmsState)
		if err != nil {
			t.Fatalf("查询任务状态失败: %v", err)
		}
		if rcsv1.TaskState(state) == want {
			return rcsv1.TaskState(state), wmsState
		}
		time.Sleep(20 * time.Millisecond)
	}
	var state int32
	var wmsState string
	_ = conn.QueryRow(context.Background(),
		`SELECT state, wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID).Scan(&state, &wmsState)
	t.Fatalf("任务 %s 超时未达到状态 %s，当前 state=%d wms=%s", taskID, want, state, wmsState)
	return 0, ""
}

// queryCount 执行计数查询并返回整数结果。
func queryCount(t *testing.T, testURL, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("计数查询失败: %v", err)
	}
	return n
}

// runWorker 启动工作者并在测试结束时取消等待退出。
func runWorker(t *testing.T, store *core.Store, sched *core.Scheduler,
	cfg core.WorkerConfig) (cancel context.CancelFunc, done chan struct{}) {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	worker, err := core.NewWorker(store, sched, cfg)
	if err != nil {
		t.Fatalf("构造工作者失败: %v", err)
	}
	ctx, cancelFn := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		worker.Run(ctx)
	}()
	t.Cleanup(func() {
		cancelFn()
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
		}
	})
	return cancelFn, doneCh
}

// TestWorkerClosesLoadWaitUnloadLoop 验证正常链路：WMS 提交 load → wait → unload，
// 真实调度/许可/命令/证据推进到终态，物理动作恰为 load+unload 各一次，资源占用
// 释放、车辆解绑且 WMS 回传事件包含 finished。
func TestWorkerClosesLoadWaitUnloadLoop(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	seedWorkerSite(t, testURL, "site-a", "V-1")
	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1", true, ledger)
	luaClient := startLuaServer(t, []string{"site-a"})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	taskID := submitLoadWaitUnload(t, store, "site-a", "EXT-Q01-1")
	_, wmsState := waitTaskState(t, testURL, "site-a", taskID,
		rcsv1.TaskState_TASK_SUCCEEDED, 5*time.Second)
	if wmsState != "finished" {
		t.Errorf("终态 WMS 投影=%q，期望 finished", wmsState)
	}
	if got := ledger.total(); got != 2 {
		t.Errorf("物理动作总数=%d，期望 2（load + unload）", got)
	}
	if ledger.count("pick") != 1 || ledger.count("drop") != 1 {
		t.Errorf("物理动作计数 pick=%d drop=%d，期望各 1", ledger.count("pick"), ledger.count("drop"))
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents WHERE task_id=$1 AND result_state='succeeded'`,
		taskID); n != 3 {
		t.Errorf("命令意图成功数=%d，期望 3（含本地等待步骤）", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE task_id=$1`, taskID); n != 2 {
		t.Errorf("设备发送尝试数=%d，期望 2（WAIT 不产生设备动作）", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.workflow_steps WHERE task_id=$1`, taskID); n != 4 {
		t.Errorf("工作流步骤数=%d，期望 4（load/wait/unload/complete）", n)
	}
	if n := activeReservationsOn(t, testURL, "R1"); n != 0 {
		t.Errorf("任务结束后资源 R1 仍有 %d 个有效预约", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id='R1' AND state='RELEASED'`, "site-a"); n != 1 {
		t.Errorf("资源授权未置 RELEASED")
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.vehicles
		 WHERE site_id=$1 AND vehicle_id='V-1' AND assigned_task_id IS NULL`, "site-a"); n != 1 {
		t.Errorf("任务结束后车辆仍绑定任务")
	}
	var outboxCount int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.outbox WHERE task_id=$1 AND lower(payload::text) LIKE '%finished%'`,
		taskID).Scan(&outboxCount); err != nil {
		t.Fatalf("查询 Outbox 失败: %v", err)
	}
	if outboxCount == 0 {
		t.Errorf("缺少 finished WMS 回传事件")
	}
}

// TestWorkerResumesAfterRestart 验证工作者停止重启：首个设备命令未回执时停止，
// 重启后同一命令 ID 重发由现场幂等去重（物理动作不重复），任务最终收敛且资源释放。
func TestWorkerResumesAfterRestart(t *testing.T) {
	store, sched, testURL := startScheduler(t, "site-a")
	seedWorkerSite(t, testURL, "site-a", "V-1")
	ledger := newActionLedger()
	robot1 := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1-a", false, ledger)
	luaClient := startLuaServer(t, []string{"site-a"})
	cancel1, done1 := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 80 * time.Millisecond,
		Lua: luaClient, Robot: robot1,
	})
	taskID := submitLoadWaitUnload(t, store, "site-a", "EXT-Q01-2")
	waitTaskState(t, testURL, "site-a", taskID, rcsv1.TaskState_TASK_RUNNING, 3*time.Second)
	// 等待适配器实际收到下发（而非仅登记 attempted），避免许可复核耗时导致的竞态；
	// autoReport 关闭时设备不回执，命令停在未确认状态，正好用于重启恢复场景。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ledger.total() < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	if ledger.total() != 1 {
		t.Fatalf("停止前物理动作数=%d，期望 1（load）", ledger.total())
	}
	cancel1()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatalf("工作者未在限时内停止")
	}

	// 重启：新适配器连接产生新会话代次，同步上报证据；旧命令未回执应重发同一 ID。
	robot2 := newFakeRobotAdapter(t, store, "site-a", "V-1", "conn-v1-b", true, ledger)
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 60 * time.Millisecond,
		Lua: luaClient, Robot: robot2,
	})
	waitTaskState(t, testURL, "site-a", taskID,
		rcsv1.TaskState_TASK_SUCCEEDED, 5*time.Second)
	if ledger.total() != 2 {
		t.Errorf("恢复后物理动作总数=%d，期望 2（重发不重复 load）", ledger.total())
	}
	if ledger.count("pick") != 1 || ledger.count("drop") != 1 {
		t.Errorf("恢复后物理动作计数 pick=%d drop=%d，期望各 1", ledger.count("pick"), ledger.count("drop"))
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE task_id=$1 AND command_id LIKE 'cmd-%' AND attempt_no > 1`, taskID); n < 1 {
		rows, _ := pgxMustConn(t, testURL).Query(context.Background(),
			`SELECT command_id, attempt_no, disposition, session_generation FROM rcs_core.send_attempts WHERE task_id=$1 ORDER BY sent_at`, taskID)
		var detail string
		for rows.Next() {
			var cid, disp string
			var an int32
			var gen int64
			_ = rows.Scan(&cid, &an, &disp, &gen)
			detail += fmt.Sprintf("[%s #%d %s gen%d]", cid, an, disp, gen)
		}
		rows.Close()
		t.Errorf("缺少重启后的重发发送尝试: %s", detail)
	}
	if n := activeReservationsOn(t, testURL, "R1"); n != 0 {
		t.Errorf("恢复完成后资源 R1 仍有 %d 个有效预约", n)
	}
}
