package hatest

// ACC-R08-04（未签收或错配置：缺 epoch、时钟偏差与错配置）深度补齐。
// 本文件只补测试，不改业务实现。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R08-04；
// 安全不变量 I08（发布必须落在许可有效窗口内）与 I09（拒发必须有稳定原因码）。
//
// 核心口径：四种错配置都必须被**配置/权限类**拒绝（InvalidArgument /
// FailedPrecondition + 稳定码），不得归类为“结果未知”，因而不进入“查询后重发”
// 或 DEDUP_UNPROVEN 式冻结重派：断言 send_attempts 不增、命令意图 result_state
// 不出现 unknown、真实工作者零 SendCommand（零 MQTT）。
//
// 四子例：
//  1. 缺 epoch：enforce 站点上请求不带 dispatchEpoch → InvalidArgument（缺代次），
//     并落 ha_gate_events 拒绝台账；真实工作者在未确认代次时零发令、零尝试；
//  2. 时钟偏差为负：许可窗口（expires_at）已为负 → PERMIT_EXPIRED，拒绝登记；
//  3. 租约 0：站点生产租约到期（TTL 视为 0）→ LEASE_EXPIRED，拒绝登记；
//  4. 设备未登记：无会话设备申请许可 → STALE_SESSION，拒绝外发。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0804SilentRobot 是只计数不外发的机器人适配器：任何 SendCommand 都算违规
// （R08-04 要求 A=0），因此不返回 ATTEMPTED、也不上报执行证据。
type r0804SilentRobot struct {
	mu    sync.Mutex
	calls int
}

// SendCommand 记录调用次数（用例断言必须为 0）。
func (r *r0804SilentRobot) SendCommand(context.Context, *rcsv1.SendCommandRequest,
	...grpc.CallOption) (*rcsv1.SendCommandReply, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return &rcsv1.SendCommandReply{
		Disposition: rcsv1.SendCommandReply_REJECTED_BEFORE_SEND,
	}, nil
}

// count 返回已被调用的次数。
func (r *r0804SilentRobot) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// GetCapabilities 声明支持类型化订单（避免能力门禁先于许可环节拒绝）。
func (r *r0804SilentRobot) GetCapabilities(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	return &rcsv1.DeviceCapabilities{SupportsTypedOrder: true}, nil
}

// GetDeviceState 返回自动模式快照（位姿带地图与真实坐标）。
func (r *r0804SilentRobot) GetDeviceState(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceSnapshot, error) {
	return &rcsv1.DeviceSnapshot{
		Session: &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: 1},
		Mode:    rcsv1.DeviceSnapshot_AUTOMATIC,
		Pose:    &rcsv1.Pose{FrameId: "A", MapId: "map-lab", XM: 11, YM: 22},
	}, nil
}

// QueryExecution 返回未找到：本适配器从不发布，因此不存在执行证据。
func (r *r0804SilentRobot) QueryExecution(context.Context, *rcsv1.QueryExecutionRequest,
	...grpc.CallOption) (*rcsv1.QueryExecutionReply, error) {
	return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 未发布过该命令")
}

// seedR0804Site 准备“可派发但许可必被拒”的站点：调度域/车辆/授权边/几何齐全，
// 设备会话与自动模式快照已登记，任务处于 ASSIGNED 并带一条已提交意图。
func seedR0804Site(t *testing.T, h *harness, extID string) (string, uint64) {
	t.Helper()
	seedHATopology(t, h)
	ctx := context.Background()
	session, err := h.startSession(ctx, "V-1", "conn-r0804", 0, epoch(1))
	if err != nil {
		t.Fatalf("登记设备会话失败: %v", err)
	}
	gen := session.GetSessionGeneration()
	if err := h.reportState(ctx, "V-1", gen, 1, true, epoch(1)); err != nil {
		t.Fatalf("上报设备状态失败: %v", err)
	}
	reportPositionedState(t, h, "V-1", gen, 2, "A", "map-lab", 11, 22)
	taskID := submitHAAssignedTask(t, h, extID, rcsv1.TaskState_TASK_ASSIGNED)
	return taskID, gen
}

// assertNotUnknownClassification 断言拒绝原因不是“结果未知”类：
// 稳定码必须是配置/权限类；命令意图不得被冻结为 unknown。
func assertNotUnknownClassification(t *testing.T, h *harness, taskID, scene, reason string) {
	t.Helper()
	upper := strings.ToUpper(reason)
	if strings.Contains(upper, "RESULT_UNKNOWN") || strings.Contains(upper, "DEDUP_UNPROVEN") {
		t.Errorf("%s：错配置不得归类为结果未知（%s），实际 %q", scene,
			"RESULT_UNKNOWN/DEDUP_UNPROVEN", reason)
	}
	if rs := h.scalarString(t,
		`SELECT COALESCE(result_state,'') FROM rcs_core.command_intents
		 WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID); strings.EqualFold(rs, "unknown") {
		t.Errorf("%s：命令意图不得被冻结为 unknown，实际 result_state=%q", scene, rs)
	}
	if st := h.scalarInt(t,
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); st == int(rcsv1.TaskState_TASK_FAILED) {
		t.Errorf("%s：错配置不得把任务判为 FAILED 终态", scene)
	}
}

// TestQ1ACCR0804ConfigRejectsWithoutResend —— 四子例逐条验证“错配置=配置拒绝，
// 不是结果未知”，因此零发令、零重发。
func TestQ1ACCR0804ConfigRejectsWithoutResend(t *testing.T) {
	t.Run("缺epoch", func(t *testing.T) {
		h := newHarness(t, "site-q1-r0804-epoch", "boot-q1-r0804-epoch")
		// enforce：缺代次的发令必须按配置错误拒绝（fail-closed 基线）。
		h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
		// 站点必须已开放生产（否则先被 STANDBY 门禁拦下，测不到“缺代次”）。
		activateWithGuard(t, h)
		taskID, _ := seedR0804Site(t, h, "EXT-Q1-R0804-EPOCH")

		// 直接复核门禁：请求上下文不带 dispatchEpoch → 配置类 InvalidArgument。
		_, err := h.store.CheckCommandPermit(context.Background(), h.siteID,
			&rcsv1.CheckCommandPermitRequest{
				Context:   &rcsv1.RequestContext{SiteId: h.siteID, RequestId: "r0804-epoch"},
				Target:    &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: 1},
				CommandId: "cmd-r0804-epoch", AttemptNo: 1,
			})
		if err == nil {
			t.Fatalf("R08-04：enforce 下缺 dispatchEpoch 的许可必须被拒，实际放行")
		}
		if code := status.Code(err); code != codes.InvalidArgument {
			t.Errorf("R08-04：缺 epoch 应判配置类 InvalidArgument，实际 %v（%v）", code, err)
		}
		if !strings.Contains(err.Error(), "dispatchEpoch") {
			t.Errorf("R08-04：缺 epoch 的原因必须点名 dispatchEpoch，实际 %v", err)
		}
		// 重复申请两次也不得留下发送尝试（否则后续会退化成重发队列）。
		_, _ = h.store.CheckCommandPermit(context.Background(), h.siteID,
			&rcsv1.CheckCommandPermitRequest{
				Context:   &rcsv1.RequestContext{SiteId: h.siteID, RequestId: "r0804-epoch-2"},
				Target:    &rcsv1.DeviceSession{DeviceId: "V-1", SessionGeneration: 1},
				CommandId: "cmd-r0804-epoch", AttemptNo: 1,
			})
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			h.siteID, taskID); n != 0 {
			t.Errorf("R08-04：缺 epoch 不得登记发送尝试（否则会触发重发），实际 %d 条", n)
		}
		// 台账证据：代次门禁必须留下 deny 记录且原因点名缺代次。
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.ha_gate_events
			 WHERE site_id=$1 AND decision='deny' AND reason LIKE '%dispatchEpoch%'`,
			h.siteID); n == 0 {
			t.Errorf("R08-04：缺 epoch 应落代次拒绝台账（含 dispatchEpoch），实际 0 条")
		}
		assertNotUnknownClassification(t, h, taskID, "缺epoch", err.Error())
	})

	t.Run("时钟偏差为负", func(t *testing.T) {
		h := newHarness(t, "site-q1-r0804-skew", "boot-q1-r0804-skew")
		h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
		baseEpoch := activateWithGuard(t, h)
		taskID, gen := seedR0804Site(t, h, "EXT-Q1-R0804-SKEW")

		// 许可窗口已为负（时钟偏差/窗口过期）：expires_at 早于当前时间。
		past := time.Now().UTC().Add(-time.Minute)
		_, err := h.store.RegisterSendAttempt(context.Background(), &core.SendAttemptInput{
			SiteID: h.siteID, DeviceID: "V-1", SessionGeneration: gen,
			CommandID: "cmd-r0804-skew", AttemptNo: 1,
			TaskID: taskID, StepKey: "load-1", StepIteration: 1,
			ProtocolRef:   &rcsv1.ProtocolCommandRef{ProtocolVersion: "fake", OrderId: "RO-R0804-SKEW"},
			ExpiresAt:     &past,
			DispatchEpoch: epoch(baseEpoch),
		})
		if err == nil {
			t.Fatalf("R08-04：许可窗口为负时必须拒绝登记与发布，实际放行")
		}
		if !strings.Contains(err.Error(), "PERMIT_EXPIRED") {
			t.Errorf("R08-04：窗口为负应给出 PERMIT_EXPIRED，实际 %v", err)
		}
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			h.siteID, taskID); n != 0 {
			t.Errorf("R08-04：窗口为负不得登记发送尝试，实际 %d 条", n)
		}
		// 重复申请两次也不会“长大”成重发队列（幂等拒绝）。
		_, _ = h.store.RegisterSendAttempt(context.Background(), &core.SendAttemptInput{
			SiteID: h.siteID, DeviceID: "V-1", SessionGeneration: gen,
			CommandID: "cmd-r0804-skew", AttemptNo: 1,
			TaskID: taskID, StepKey: "load-1", StepIteration: 1,
			ProtocolRef:   &rcsv1.ProtocolCommandRef{ProtocolVersion: "fake", OrderId: "RO-R0804-SKEW"},
			ExpiresAt:     &past,
			DispatchEpoch: epoch(baseEpoch),
		})
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			h.siteID, taskID); n != 0 {
			t.Errorf("R08-04：窗口为负重复申请不得累加发送尝试，实际 %d 条", n)
		}
		assertNotUnknownClassification(t, h, taskID, "时钟偏差为负", err.Error())
	})

	t.Run("租约为零", func(t *testing.T) {
		h := newHarness(t, "site-q1-r0804-lease", "boot-q1-r0804-lease")
		h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
		baseEpoch := activateWithGuard(t, h)
		taskID, gen := seedR0804Site(t, h, "EXT-Q1-R0804-LEASE")

		// 前置状态：把站点生产租约的到期时间压到 0（等价 TTL=0，租约不可用）。
		h.exec(t, `UPDATE rcs_core.site_production_lease
		           SET expires_at=now()-interval '1 second'
		           WHERE site_id=$1`, h.siteID)

		future := time.Now().UTC().Add(time.Minute)
		robot := &r0804SilentRobot{}
		runHAWorker(t, h, robot)
		time.Sleep(700 * time.Millisecond)
		// 真实工作者在租约不可用时必须零发令（零 MQTT），也不得累加发送尝试。
		if calls := robot.count(); calls != 0 {
			t.Fatalf("R08-04：租约为零时工作者必须零发令，实际 SendCommand %d 次", calls)
		}
		_, err := h.store.RegisterSendAttempt(context.Background(), &core.SendAttemptInput{
			SiteID: h.siteID, DeviceID: "V-1", SessionGeneration: gen,
			CommandID: "cmd-r0804-lease", AttemptNo: 1,
			TaskID: taskID, StepKey: "load-1", StepIteration: 1,
			ProtocolRef:   &rcsv1.ProtocolCommandRef{ProtocolVersion: "fake", OrderId: "RO-R0804-LEASE"},
			ExpiresAt:     &future,
			DispatchEpoch: epoch(baseEpoch),
		})
		if err == nil {
			t.Fatalf("R08-04：租约为零时必须拒绝关键写入，实际放行")
		}
		if !strings.Contains(err.Error(), "LEASE_EXPIRED") &&
			!strings.Contains(err.Error(), "HA_GATE_DENIED") {
			t.Errorf("R08-04：租约为零应以 LEASE_EXPIRED/HA_GATE_DENIED 拒绝，实际 %v", err)
		}
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			h.siteID, taskID); n != 0 {
			t.Errorf("R08-04：租约为零不得登记发送尝试，实际 %d 条", n)
		}
		assertNotUnknownClassification(t, h, taskID, "租约为零", err.Error())
	})

	t.Run("设备未登记", func(t *testing.T) {
		h := newHarness(t, "site-q1-r0804-dev", "boot-q1-r0804-dev")
		h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
		baseEpoch := activateWithGuard(t, h)
		taskID, _ := seedR0804Site(t, h, "EXT-Q1-R0804-DEV")

		// 未登记设备：无 device_sessions 行（站点不认识该设备）。
		_, err := h.store.CheckCommandPermit(context.Background(), h.siteID,
			&rcsv1.CheckCommandPermitRequest{
				Context:   h.reqCtx("r0804-dev", epoch(baseEpoch)),
				Target:    &rcsv1.DeviceSession{DeviceId: "V-UNREG", SessionGeneration: 1},
				CommandId: "cmd-r0804-dev", AttemptNo: 1,
			})
		if err == nil {
			t.Fatalf("R08-04：未登记设备必须拒绝发令许可，实际放行")
		}
		if code := status.Code(err); code != codes.FailedPrecondition {
			t.Errorf("R08-04：未登记设备应判 FailedPrecondition，实际 %v（%v）", code, err)
		}
		if !strings.Contains(err.Error(), "STALE_SESSION") {
			t.Errorf("R08-04：未登记设备应给出 STALE_SESSION（无会话登记），实际 %v", err)
		}
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2`,
			h.siteID, taskID); n != 0 {
			t.Errorf("R08-04：未登记设备不得登记发送尝试，实际 %d 条", n)
		}
		assertNotUnknownClassification(t, h, taskID, "设备未登记", err.Error())
	})
}
