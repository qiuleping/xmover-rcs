package hatest

// Q0 T0-05（R06+R08）代次与栅栏组合用例：HA enforce 开启后，当前代次的正常
// 发令必须放行一次（不能因丢代次被拒）；切主推进代次后，旧主的终态提交必须被
// 事务栅栏拒绝且零外发、零 WMS 回写。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md（docs/p0-acceptance）
// ACC-R08-00、ACC-R08-03；安全不变量 I06、I08。修复前应稳定失败（红色）。

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/lua"
)

// startHALua 启动进程内 Lua 运行器（工作者构造必需依赖）。
func startHALua(t *testing.T, siteID string) rcsv1.LuaRuntimeClient {
	t.Helper()
	rt := lua.NewRuntime(lua.Options{})
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterLuaRuntimeServer(gs, lua.NewService(rt, []string{siteID}))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接测试 Lua 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewLuaRuntimeClient(conn)
}

// seedHATopology 预置站点调度域与车辆登记（命令许可读取控制版本与域状态）。
func seedHATopology(t *testing.T, h *harness) {
	t.Helper()
	h.exec(t, `INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state)
	           VALUES ('dom-q0',$1,'active') ON CONFLICT (domain_id) DO NOTHING`, h.siteID)
	h.exec(t, `INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, machine_type)
	           VALUES ('V-1',$1,'dom-q0','AGV') ON CONFLICT (vehicle_id) DO NOTHING`, h.siteID)
	// R04 生效后订单只能来自已授权有向路径：为本次发令补齐 A→P-01 一条授权边，
	// 使 R06 用例可以走到真实发令许可环节（本用例只断言代次放行，不校验路线语义）。
	h.exec(t, `INSERT INTO rcs_core.scheduling_graph
	           (site_id, graph_version, edge_id, start_node, end_node, cost_seconds,
	            resource_id, conflict_group_id, wait_point_id, wait_capacity)
	           VALUES ($1,'g-q0','E-A-P01','A','P-01',1.0,'R-P01','cg-p01','P-01',1)
	           ON CONFLICT (site_id, graph_version, edge_id) DO NOTHING`, h.siteID)
	// R04 生效后订单只能来自已授权有向路径：为本次发令补齐 A→P-01 一条授权边，
	// 使 R06 用例可以走到真实发令许可环节（本用例只断言代次放行，不校验路线语义）。
	h.exec(t, `INSERT INTO rcs_core.scheduling_graph
	           (site_id, graph_version, edge_id, start_node, end_node, cost_seconds,
	            resource_id, conflict_group_id, wait_point_id, wait_capacity)
	           VALUES ($1,'g-q0','E-A-P01','A','P-01',1.0,'R-P01','cg-p01','P-01',1)
	           ON CONFLICT (site_id, graph_version, edge_id) DO NOTHING`, h.siteID)
}

// reportPositionedState 上报带可信位姿的完整快照：R04 起订单编译要求起点位姿
// 带地图与真实坐标，缺位姿的车辆不会进入下发（这是产品语义，不是用例放宽）。
func reportPositionedState(t *testing.T, h *harness, deviceID string, gen, seq uint64,
	node, mapID string, x, y float64) {
	t.Helper()
	if _, err := h.device.ReportDeviceState(context.Background(),
		&rcsv1.ReportDeviceStateRequest{
			Context:      h.reqCtx("req-state-pose", epoch(1)),
			FullSnapshot: true,
			Snapshot: &rcsv1.DeviceSnapshot{
				Session:     &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: gen},
				SnapshotSeq: seq,
				ObservedAt:  timestamppb.Now(),
				Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
				Pose:        &rcsv1.Pose{FrameId: node, MapId: mapID, XM: x, YM: y},
			},
		}); err != nil {
		t.Fatalf("上报车辆可信位姿失败: %v", err)
	}
}

// submitHAAssignedTask 以当前代次受理任务并预置到指定状态，返回 taskID。
func submitHAAssignedTask(t *testing.T, h *harness, extID string, state rcsv1.TaskState) string {
	t.Helper()
	ctx := context.Background()
	rep, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: h.reqCtx("req-"+extID, epoch(1)), Task: taskSpec(extID),
	})
	if err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	taskID := rep.GetTask().GetTaskId()
	h.exec(t, `UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1`, taskID, int32(state))
	h.exec(t, `UPDATE rcs_core.vehicles SET assigned_task_id=$2 WHERE vehicle_id='V-1' AND site_id=$1`,
		h.siteID, taskID)
	h.exec(t, `INSERT INTO rcs_core.command_intents
	           (intent_id, site_id, task_id, step_key, iteration, action_type,
	            target_resource_id, parameters, state)
	           VALUES ('intent-q0-t005',$1,$2,'load-1',1,'robot.load','',
	                   '{"station":"P-01"}'::jsonb,'committed')`, h.siteID, taskID)
	return taskID
}

// epochCheckingAdapter 复刻 rcs-vda5050 的关键门禁：收到 SendCommand 后，用报文
// 自带的 RequestContext 回核心复核 CheckCommandPermit；缺代次时 enforce 必拒绝。
type epochCheckingAdapter struct {
	store      *core.Store
	siteID     string
	deviceID   string
	generation uint64
	mu         sync.Mutex
	permits    int
	rejects    int
}

// SendCommand 模拟适配器在 MQTT 发布前调用核心许可（真实入口的关键一步）。
func (a *epochCheckingAdapter) SendCommand(ctx context.Context, in *rcsv1.SendCommandRequest,
	_ ...grpc.CallOption) (*rcsv1.SendCommandReply, error) {
	_, err := a.store.CheckCommandPermit(ctx, a.siteID, &rcsv1.CheckCommandPermitRequest{
		Context:              in.GetContext(),
		Target:               in.GetTarget(),
		CommandId:            in.GetCommandId(),
		AttemptNo:            in.GetAttemptNo(),
		DeviceControlVersion: in.GetDeviceControlVersion(),
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.rejects++
		return nil, err
	}
	a.permits++
	ref := &rcsv1.ProtocolCommandRef{ProtocolVersion: "fake", ActionId: in.GetCommandId()}
	if order := in.GetRobotOrder(); order != nil {
		update := uint32(order.GetUpdateIndex())
		ref = &rcsv1.ProtocolCommandRef{
			ProtocolVersion: "fake", OrderId: order.GetRobotOrderKey(), OrderUpdateId: &update,
		}
	}
	return &rcsv1.SendCommandReply{
		CommandId: in.GetCommandId(), AttemptNo: in.GetAttemptNo(),
		Disposition: rcsv1.SendCommandReply_ATTEMPTED, ProtocolRef: ref,
	}, nil
}

// GetCapabilities 返回类型化订单能力（与既有集成夹具一致）。
func (a *epochCheckingAdapter) GetCapabilities(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	return &rcsv1.DeviceCapabilities{SupportsTypedOrder: true}, nil
}

// GetDeviceState 返回当前自动模式快照。
func (a *epochCheckingAdapter) GetDeviceState(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceSnapshot, error) {
	return &rcsv1.DeviceSnapshot{
		Session:     &rcsv1.DeviceSession{DeviceId: a.deviceID, SessionGeneration: a.generation},
		SnapshotSeq: uint64(time.Now().UnixNano()),
		Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
		Pose:        &rcsv1.Pose{FrameId: "A"},
	}, nil
}

// QueryExecution 返回未找到，模拟适配器重启后不认识旧命令（结果未知）。
func (a *epochCheckingAdapter) QueryExecution(context.Context, *rcsv1.QueryExecutionRequest,
	...grpc.CallOption) (*rcsv1.QueryExecutionReply, error) {
	return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 模拟适配器重启")
}

// runHAWorker 启动真实工作者（调度 + 许可 + 适配器）并在测试结束停止。
func runHAWorker(t *testing.T, h *harness, robot rcsv1.RobotAdapterClient) context.CancelFunc {
	t.Helper()
	worker, err := core.NewWorker(h.store, core.NewScheduler(h.store, 2), core.WorkerConfig{
		SiteID: h.siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: startHALua(t, h.siteID), Robot: robot,
		Logger: slog.Default(),
	})
	if err != nil {
		t.Fatalf("构造工作者失败: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	return cancel
}

// TestQ0T005CurrentEpochPublishAllowedOnce（R06）——enforce 下当前代次必须放行
// 一次正常发令；发令报文不得缺 dispatchEpoch 而被拒后反复重试。
func TestQ0T005CurrentEpochPublishAllowedOnce(t *testing.T) {
	h := newHarness(t, "site-q0-t005-r06", "boot-q0-r06")
	// enforce：缺失代次的发令一律拒绝（这是产品要求的 fail-closed 基线）。
	h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
	h.activate(t)
	seedHATopology(t, h)

	ctx := context.Background()
	session, err := h.startSession(ctx, "V-1", "conn-q0", 0, epoch(1))
	if err != nil {
		t.Fatalf("登记设备会话失败: %v", err)
	}
	gen := session.GetSessionGeneration()
	if err := h.reportState(ctx, "V-1", gen, 1, true, epoch(1)); err != nil {
		t.Fatalf("上报设备状态失败: %v", err)
	}
	reportPositionedState(t, h, "V-1", gen, 2, "A", "map-lab", 11, 22)
	submitHAAssignedTask(t, h, "EXT-Q0-T005-R06", rcsv1.TaskState_TASK_ASSIGNED)

	adapter := &epochCheckingAdapter{
		store: h.store, siteID: h.siteID, deviceID: "V-1", generation: gen,
	}
	cancel := runHAWorker(t, h, adapter)

	if !waitForCondition(5*time.Second, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return adapter.permits+adapter.rejects > 0
	}) {
		t.Fatalf("R06：工作者未推进到发令许可阶段")
	}
	cancel()
	adapter.mu.Lock()
	permits, rejects := adapter.permits, adapter.rejects
	adapter.mu.Unlock()
	if rejects != 0 {
		t.Errorf("R06：enforce 下当前代次发令被拒 %d 次，期望 0 次", rejects)
	}
	if permits != 1 {
		t.Errorf("R06：当前代次应放行且仅放行一次，实际 %d 次", permits)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events
		 WHERE site_id=$1 AND operation='dispatch' AND reason LIKE '%缺少 dispatchEpoch%'`,
		h.siteID); n != 0 {
		t.Errorf("R06：不得产生缺代次拒绝台账，实际 %d 条", n)
	}
}

// TestQ0T005OldEpochTerminalCommitRejected（R08）——切主推进代次后，旧主即使
// 仍能连接，也不得提交任务终态或写 WMS finished。
func TestQ0T005OldEpochTerminalCommitRejected(t *testing.T) {
	h := newHarness(t, "site-q0-t005-r08", "boot-q0-r08")
	h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
	h.activate(t)
	seedHATopology(t, h)

	ctx := context.Background()
	taskID := submitHAAssignedTask(t, h, "EXT-Q0-T005-R08", rcsv1.TaskState_TASK_RUNNING)

	// 切主：timeline 2 在既有代次上 +1，旧主上下文仍携带 g=1。
	alloc, err := h.store.EnsureSiteEpoch(ctx, h.siteID,
		core.EpochEvidence{SystemIdentifier: "sys-q0", TimelineID: 2})
	if err != nil {
		t.Fatalf("推进站点代次失败: %v", err)
	}
	if alloc.Epoch != 2 || !alloc.Allocated {
		t.Fatalf("期望代次推进到 2，实际 %+v", alloc)
	}

	oldCtx := core.WithRequestEpoch(context.Background(), epoch(1))
	err = h.store.CompleteTaskExecution(oldCtx, h.siteID, taskID, true, "旧主终态提交")
	if err == nil {
		t.Errorf("R08：代次已推进到 2，旧主提交终态必须被栅栏拒绝，实际成功")
	}
	state := h.scalarInt(t,
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	if state == int(rcsv1.TaskState_TASK_SUCCEEDED) {
		t.Errorf("R08：旧主不得把任务推进到 SUCCEEDED")
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND task_id=$2 AND lower(payload::text) LIKE '%finished%'`,
		h.siteID, taskID); n != 0 {
		t.Errorf("R08：旧主不得写 WMS finished 回传，实际 %d 条", n)
	}
}

// waitForCondition 轮询条件直至超时（HA 用例不使用集成包的同名夹具）。
func waitForCondition(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}
