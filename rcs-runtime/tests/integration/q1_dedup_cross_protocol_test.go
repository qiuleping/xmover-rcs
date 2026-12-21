package integration

// Q1 跨协议去重结论不可复用（R05）：未知结果重发前必须重新探测能力；探测到的
// 协议版本与上次尝试记录的协议版本不一致时判 DEDUP_UNPROVEN 并冻结对账，禁止
// 复用旧协议下“可去重”的结论重发（避免重复物理动作）。同协议仍允许按原命令重发。

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// protocolRobotAdapter 在假适配器能力结果上声明协议版本，用于跨协议重发判定。
type protocolRobotAdapter struct {
	*fakeRobotAdapter
	protocol string
}

func (p protocolRobotAdapter) GetCapabilities(ctx context.Context, in *rcsv1.DeviceRequest,
	opts ...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	caps, err := p.fakeRobotAdapter.GetCapabilities(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	caps.ProtocolVersion = p.protocol
	return caps, nil
}

// TestQ1DedupCrossProtocolFrozen（R05/跨协议）——上次尝试记录在 2.1.0（"fake"），
// 设备切到 3.0.1 后：旧协议下的“可去重”结论不得复用，必须重新探测并判不可证明，
// 冻结对账（零重发、发送尝试不增加）；同协议时仍允许按原命令 ID 重发。
func TestQ1DedupCrossProtocolFrozen(t *testing.T) {
	run := func(t *testing.T, protocol string) (calls, attempts int, taskID string, testURL string) {
		store, sched, url, tid, base := seedUnknownResultScenario(t, "EXT-Q1-XPROTO-"+protocol)
		luaClient := startLuaServer(t, []string{"site-a"})
		runWorker(t, store, sched, core.WorkerConfig{
			SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
			Lua: luaClient, Robot: protocolRobotAdapter{fakeRobotAdapter: base, protocol: protocol},
			OrderContractMode: core.OrderContractEnforce,
		})
		time.Sleep(600 * time.Millisecond)
		base.mu.Lock()
		calls = base.sendCalls
		base.mu.Unlock()
		attempts = queryCount(t, url,
			`SELECT count(*) FROM rcs_core.send_attempts WHERE command_id='cmd-q1-mode'`)
		return calls, attempts, tid, url
	}

	// 跨协议：2.1.0（尝试记录 "fake"）→ 3.0.1。
	calls, attempts, taskID, testURL := run(t, "vda3.0.1")
	if calls != 0 {
		t.Errorf("跨协议未知结果不得复用旧去重结论重发，实际 SendCommand=%d", calls)
	}
	if attempts != 1 {
		t.Errorf("跨协议不得登记第二次发送尝试，实际 %d 次", attempts)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='unknown'`, taskID); n != 1 {
		t.Errorf("跨协议必须冻结为 unknown，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n < 1 {
		t.Errorf("跨协议必须记 DEDUP_UNPROVEN 已冻结台账，实际 %d 条", n)
	}

	// 同协议对照：仍证明可去重，允许按原命令 ID 重发（排除“一律冻结”的假修复）。
	calls, attempts, _, _ = run(t, "fake")
	if calls == 0 || attempts != 2 {
		t.Errorf("同协议可去重时应按原命令重发一次，实际 SendCommand=%d 尝试=%d",
			calls, attempts)
	}
}
