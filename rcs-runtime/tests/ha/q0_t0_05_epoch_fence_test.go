package hatest

// Q0 T0-05（R06+R08）代次与栅栏组合用例：HA enforce 开启后，当前代次的正常
// 发令必须放行一次（不能因丢代次被拒）；切主推进代次后，旧主的终态提交必须被
// 事务栅栏拒绝且零外发、零 WMS 回写。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md（docs/p0-acceptance）
// ACC-R08-00、ACC-R08-03；安全不变量 I06、I08。修复前应稳定失败（红色）。
//
// Q1 断言补强（test/q1-p0-assertions）：
//   - 旧代次用例走真实接管入口（HAGuard.Bootstrap）确认本进程代次，使栅栏判定落到
//     STALE_EPOCH，而不是被“本进程代次未确认”的 fail-closed 掩盖；并核对状态/版本/
//     WMS 投影/outbox 零写入；
//   - 补旧代次下真实工作者写路径（MarkTaskRunning、ApplyQueryEvidence）必须零业务写；
//     未知结果冻结用的 setIntentResultLocal 无导出入口，其冻结行为见
//     q0_t0_05b_contract_mode_test.go。

import (
	"context"
	"log/slog"
	"net"
	"strings"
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
	"rcs.local/runtime/internal/ha"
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
	// D+A：订单编译要求“资源父行 + 当前激活的地图节点几何”，否则续段授权无法
	// 复核容量、targetPose 也无法落到真实几何（产品语义，不是用例放宽）。
	h.exec(t, `INSERT INTO rcs_core.resource_authorizations
	           (site_id, physical_resource_id, authorization_version, state, capacity_unit, conflict_group_id)
	           VALUES ($1,'R-P01',1,'RELEASED',1,'cg-p01')
	           ON CONFLICT (site_id, physical_resource_id) DO NOTHING`, h.siteID)
	h.exec(t, `INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
	           VALUES ($1,'act-q0-t005','rel-q0')
	           ON CONFLICT (site_id) DO NOTHING`, h.siteID)
	h.exec(t, `INSERT INTO rcs_core.map_node_poses
	           (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, heading_rad)
	           VALUES ($1,'act-q0-t005','map-q0','P-01','P-01',10,20,0)
	           ON CONFLICT (site_id, activation_id, map_id, node_id) DO NOTHING`, h.siteID)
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

// activateWithGuard 走真实接管入口完成代次确认：HAGuard 记录本进程权威代次后才
// 能区分“旧代次被栅栏拒绝（STALE_EPOCH）”与“本进程代次未确认（fail-closed）”。
func activateWithGuard(t *testing.T, h *harness) uint64 {
	t.Helper()
	ctx := context.Background()
	result, err := h.guard.Bootstrap(ctx, "")
	if err != nil || result.LeaseToken == "" {
		t.Fatalf("启动接管失败: %+v err=%v", result, err)
	}
	h.writeGates(t, result.Epoch)
	if err := h.guard.ActivateProduction(ctx, "ops", ha.ProtectionAsyncWAL); err != nil {
		t.Fatalf("开放生产失败: %v", err)
	}
	return result.Epoch
}

// advanceEpoch 模拟切主：在同一 timeline 之后推进站点代次，旧主上下文仍携带旧代次。
func advanceEpoch(t *testing.T, h *harness, timeline uint64) uint64 {
	t.Helper()
	alloc, err := h.store.EnsureSiteEpoch(context.Background(), h.siteID,
		core.EpochEvidence{SystemIdentifier: "sys-q0", TimelineID: timeline})
	if err != nil {
		t.Fatalf("推进站点代次失败: %v", err)
	}
	if !alloc.Allocated {
		t.Fatalf("期望本次分配推进代次，实际 %+v", alloc)
	}
	return alloc.Epoch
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
	// 走真实接管入口：本进程代次已确认，才能验证“当前代次放行”而不是“代次未确认”。
	activateWithGuard(t, h)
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
	baseEpoch := activateWithGuard(t, h)
	seedHATopology(t, h)

	ctx := context.Background()
	taskID := submitHAAssignedTask(t, h, "EXT-Q0-T005-R08", rcsv1.TaskState_TASK_RUNNING)
	beforeVersion := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	beforeWms := h.scalarString(t,
		`SELECT wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	beforeOutbox := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`, h.siteID, taskID)

	// 切主：timeline 2 在既有代次上 +1，旧主上下文仍携带旧代次。
	if got := advanceEpoch(t, h, 2); got != baseEpoch+1 {
		t.Fatalf("期望代次推进到 %d，实际 %d", baseEpoch+1, got)
	}

	oldCtx := core.WithRequestEpoch(ctx, epoch(baseEpoch))
	err := h.store.CompleteTaskExecution(oldCtx, h.siteID, taskID, true, "旧主终态提交")
	if err == nil {
		t.Errorf("R08：代次已推进到 %d，旧主提交终态必须被栅栏拒绝，实际成功", baseEpoch+1)
	} else if !strings.Contains(err.Error(), "STALE_EPOCH") {
		// 若只返回 EPOCH_STATE_UNAVAILABLE，说明本进程代次未确认，用例没有真正
		// 验证“旧代次”栅栏，必须判红而不是放过。
		t.Errorf("R08：旧主终态提交应以 STALE_EPOCH 拒绝，实际 %v", err)
	}
	// 零业务写：状态、版本、WMS 投影与 outbox 都不得变化。
	state := h.scalarInt(t,
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	if state != int(rcsv1.TaskState_TASK_RUNNING) {
		t.Errorf("R08：旧主不得改写任务状态，期望 RUNNING(%d)，实际 %d",
			int(rcsv1.TaskState_TASK_RUNNING), state)
	}
	if v := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); v != beforeVersion {
		t.Errorf("R08：旧主不得推进 task_version，期望 %d，实际 %d", beforeVersion, v)
	}
	if w := h.scalarString(t,
		`SELECT wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); w != beforeWms {
		t.Errorf("R08：旧主不得改写 WMS 投影，期望 %q，实际 %q", beforeWms, w)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID); n != beforeOutbox {
		t.Errorf("R08：旧主不得新增 outbox 事件，期望 %d 条，实际 %d 条", beforeOutbox, n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox
		 WHERE site_id=$1 AND task_id=$2 AND lower(payload::text) LIKE '%finished%'`,
		h.siteID, taskID); n != 0 {
		t.Errorf("R08：旧主不得写 WMS finished 回传，实际 %d 条", n)
	}
}

// TestQ0T005OldEpochWorkerWritesFenced（R08 补强）——旧主的真实工作者写路径
// （MarkTaskRunning、ApplyQueryEvidence）必须被代次栅栏拒绝且零业务写；
// setIntentResultLocal 无导出入口，其旧代次行为由工作者门禁与冻结用例覆盖。
func TestQ0T005OldEpochWorkerWritesFenced(t *testing.T) {
	h := newHarness(t, "site-q0-t005-r08-write", "boot-q0-r08-write")
	h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
	baseEpoch := activateWithGuard(t, h)
	seedHATopology(t, h)

	ctx := context.Background()
	taskID := submitHAAssignedTask(t, h, "EXT-Q0-T005-R08-WRITE", rcsv1.TaskState_TASK_ASSIGNED)
	// 预置“已下发、结果未知”的命令意图与发送尝试：它们是旧主写路径的真实对象
	// （ApplyQueryEvidence 会推进命令结果、发送尝试处置与订单序号）。
	h.exec(t, `UPDATE rcs_core.command_intents
	           SET command_id='cmd-q0-t005', device_id='V-1', session_generation=1,
	               state='attempted', result_state='attempted'
	           WHERE intent_id='intent-q0-t005' AND site_id=$1`, h.siteID)
	h.exec(t, `INSERT INTO rcs_core.send_attempts
	           (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
	            task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
	           VALUES ('att-q0-t005',$1,'V-1',1,'cmd-q0-t005',1,$2,'load-1',
	                   '{"protocolVersion":"fake","orderId":"RO-Q0-T005","orderUpdateId":0}'::jsonb,
	                   'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
		h.siteID, taskID)

	beforeVersion := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	beforeWms := h.scalarString(t,
		`SELECT wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	beforeOutbox := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`, h.siteID, taskID)

	advanceEpoch(t, h, 2)
	oldCtx := core.WithRequestEpoch(ctx, epoch(baseEpoch))

	// 1) MarkTaskRunning：旧代次不得推进任务状态与 WMS 投影。
	if err := h.store.MarkTaskRunning(oldCtx, h.siteID, taskID, "load"); err == nil {
		t.Errorf("R08：旧代次 MarkTaskRunning 必须被栅栏拒绝（当前静默写入业务表）")
	} else if !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Errorf("R08：旧代次 MarkTaskRunning 应以 STALE_EPOCH 拒绝，实际 %v", err)
	}
	if state := h.scalarInt(t,
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); state != int(rcsv1.TaskState_TASK_ASSIGNED) {
		t.Errorf("R08：旧代次 MarkTaskRunning 改写了任务状态，期望 ASSIGNED(%d)，实际 %d",
			int(rcsv1.TaskState_TASK_ASSIGNED), state)
	}
	if v := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); v != beforeVersion {
		t.Errorf("R08：旧代次 MarkTaskRunning 推进了 task_version，期望 %d，实际 %d",
			beforeVersion, v)
	}
	if w := h.scalarString(t,
		`SELECT wms_state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); w != beforeWms {
		t.Errorf("R08：旧代次 MarkTaskRunning 改写了 WMS 投影，期望 %q，实际 %q", beforeWms, w)
	}

	// 2) ApplyQueryEvidence：旧代次不得推进命令结果、发送处置与订单序号。
	ev := &rcsv1.ExecutionEvidence{
		CommandId: "cmd-q0-t005", State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
		ObservedAt: timestamppb.Now(),
		ProtocolRef: &rcsv1.ProtocolCommandRef{
			ProtocolVersion: "fake", OrderId: "RO-Q0-T005",
		},
	}
	if err := h.store.ApplyQueryEvidence(oldCtx, h.siteID, "V-1", ev); err == nil {
		t.Errorf("R08：旧代次 ApplyQueryEvidence 必须被栅栏拒绝（当前静默推进订单序号）")
	} else if !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Errorf("R08：旧代次 ApplyQueryEvidence 应以 STALE_EPOCH 拒绝，实际 %v", err)
	}
	if rs := h.scalarString(t,
		`SELECT coalesce(result_state,'') FROM rcs_core.command_intents
		 WHERE intent_id='intent-q0-t005' AND site_id=$1`, h.siteID); rs != "attempted" {
		t.Errorf("R08：旧代次证据不得推进命令结果，期望 attempted，实际 %q", rs)
	}
	if d := h.scalarString(t,
		`SELECT disposition FROM rcs_core.send_attempts
		 WHERE attempt_id='att-q0-t005' AND site_id=$1`, h.siteID); d != "attempted" {
		t.Errorf("R08：旧代次证据不得推进发送尝试处置，期望 attempted，实际 %q", d)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.order_sequence_state WHERE site_id=$1`, h.siteID); n != 0 {
		t.Errorf("R08：旧代次证据不得写订单序号状态，实际 %d 行", n)
	}
	// 零外发：旧代次路径不得新增发送尝试或 outbox 事件。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID); n != 1 {
		t.Errorf("R08：旧代次不得新增发送尝试，期望 1 条，实际 %d 条", n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID); n != beforeOutbox {
		t.Errorf("R08：旧代次不得新增 outbox 事件，期望 %d 条，实际 %d 条", beforeOutbox, n)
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
