package hatest

// Q0 T0-05 补充用例（R05+R08）：未知结果在 observe/enforce 两种订单契约模式下的
// 处置必须一致地“不重发”，且 enforce 必须真正落库冻结并转对账（只打日志不落库
// 视为未冻结）。
//
// 本文件依赖 Q1 引入的 core.OrderContractMode（站点契约开关），与代次栅栏用例
// 分文件存放：栅栏用例需要在 master 基线上单独复跑，避免被新增开关类型牵连。
//
// 断言依据：23P0 清单 §5.1（不可证明去重必须冻结并转对账）、ACC-R05-01、
// 不变量 I05/I06。

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// runHAWorkerMode 以指定订单契约模式启动真实工作者（空值取 observe 默认）。
func runHAWorkerMode(t *testing.T, h *harness, robot rcsv1.RobotAdapterClient,
	mode core.OrderContractMode) context.CancelFunc {
	t.Helper()
	worker, err := core.NewWorker(h.store, core.NewScheduler(h.store, 2), core.WorkerConfig{
		SiteID: h.siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: startHALua(t, h.siteID), Robot: robot,
		Logger:            slog.Default(),
		OrderContractMode: mode,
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

// TestQ0T005UnknownResultFrozenByContractMode（R05+R08）——适配器重启后不识别
// 已下发命令、车型未签收去重能力时，observe 与 enforce 两种模式都不重发；
// enforce 额外把命令结果冻结为 unknown 并转入对账，observe 只记录判定。
func TestQ0T005UnknownResultFrozenByContractMode(t *testing.T) {
	cases := []struct {
		name      string
		mode      core.OrderContractMode
		wantState string
	}{
		// observe：只记录判定，命令意图保持“已下发待证据”（state=committed/result=attempted）。
		{name: "observe模式仅记录判定", mode: core.OrderContractObserve, wantState: "committed/attempted"},
		// enforce：必须真正落库冻结（state/result 均为 unknown）并转对账；只打日志不算冻结。
		{name: "enforce模式冻结转对账", mode: core.OrderContractEnforce, wantState: "unknown/unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "site-q0-t005-freeze", "boot-q0-freeze")
			h.store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)
			// 走真实接管入口确认本进程代次：后续关键写若被代次栅栏覆盖，这里仍应
			// 以当前代次放行，不能靠“代次未确认”的 fail-closed 掩盖冻结判定。
			activateWithGuard(t, h)
			seedHATopology(t, h)

			ctx := context.Background()
			session, err := h.startSession(ctx, "V-1", "conn-q0-freeze", 0, epoch(1))
			if err != nil {
				t.Fatalf("登记设备会话失败: %v", err)
			}
			gen := session.GetSessionGeneration()
			if err := h.reportState(ctx, "V-1", gen, 1, true, epoch(1)); err != nil {
				t.Fatalf("上报设备状态失败: %v", err)
			}
			reportPositionedState(t, h, "V-1", gen, 2, "A", "map-lab", 11, 22)
			rep, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
				Context: h.reqCtx("req-EXT-Q0-T005-FREEZE", epoch(1)),
				Task:    taskSpec("EXT-Q0-T005-FREEZE"),
			})
			if err != nil {
				t.Fatalf("受理任务失败: %v", err)
			}
			taskID := rep.GetTask().GetTaskId()
			h.exec(t, `UPDATE rcs_core.tasks SET state=$2 WHERE task_id=$1`,
				taskID, int32(rcsv1.TaskState_TASK_RUNNING))
			h.exec(t, `UPDATE rcs_core.vehicles SET assigned_task_id=$2
			           WHERE vehicle_id='V-1' AND site_id=$1`, h.siteID, taskID)
			// 登记一条已下发、结果未知的意图：生产入口 RegisterSendAttempt 落
			// state=committed / result_state=attempted（device.go:919-923）。
			h.exec(t, `INSERT INTO rcs_core.command_intents
			           (intent_id, site_id, task_id, step_key, iteration, action_type,
			            target_resource_id, parameters, state, command_id, device_id,
			            session_generation, result_state)
			           VALUES ('intent-q0-freeze',$1,$2,'load-1',1,'robot.load','',
			                   '{"station":"P-01"}'::jsonb,'committed','cmd-q0-freeze','V-1',$3,'attempted')`,
				h.siteID, taskID, int64(gen))
			h.exec(t, `INSERT INTO rcs_core.send_attempts
			           (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
			            task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
			           VALUES ('att-q0-freeze',$1,'V-1',$2,'cmd-q0-freeze',1,$3,'load-1',
			                   '{"protocolVersion":"fake","actionId":"cmd-q0-freeze"}'::jsonb,
			                   'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
				h.siteID, int64(gen), taskID)

			adapter := &epochCheckingAdapter{
				store: h.store, siteID: h.siteID, deviceID: "V-1", generation: gen,
			}
			cancel := runHAWorkerMode(t, h, adapter, tc.mode)
			// 观察两个以上宽限期：若发生重发，适配器会收到第二次 SendCommand。
			time.Sleep(700 * time.Millisecond)
			cancel()

			adapter.mu.Lock()
			permits, rejects := adapter.permits, adapter.rejects
			adapter.mu.Unlock()
			if permits != 0 || rejects != 0 {
				t.Errorf("R05：未知结果且去重不可证明时禁止重发，实际发令许可 放行=%d 拒绝=%d",
					permits, rejects)
			}
			if n := h.scalarInt(t,
				`SELECT count(*) FROM rcs_core.send_attempts
				 WHERE site_id=$1 AND command_id='cmd-q0-freeze'`, h.siteID); n != 1 {
				t.Errorf("R05：未知结果不得登记第二次发送尝试，实际 %d 次", n)
			}
			got := h.scalarString(t,
				`SELECT coalesce(state,'')||'/'||coalesce(result_state,'')
				 FROM rcs_core.command_intents
				 WHERE intent_id='intent-q0-freeze' AND site_id=$1`, h.siteID)
			if got != tc.wantState {
				t.Errorf("%s：命令意图（state/result_state）应为 %q，实际 %q",
					tc.name, tc.wantState, got)
			}
		})
	}
}
