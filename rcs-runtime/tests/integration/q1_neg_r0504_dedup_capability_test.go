package integration

// ACC-R05-04 的**独立**复验（不使用实现方单测，也不只看假适配器）：未登记车型不得
// 默认“可查询 + 可去重”。
//
// 断言依据：23P0验收断言清单 §5.3 ACC-R05-04（未登记车型不得默认可去重）、
// 23Q0 §2.2（结果未知按车型能力分流）与不变量 I07（能力只能来自已签收 Factsheet）。
//
// 两个层次各验一次：
//  1. 契约层：真实 rcs-vda5050 适配器对未登记车型（`V-1:2.0.0` → fallback profile，
//     FactsheetStatus=missing）`GetCapabilities` 必须给出 `pick`/`drop` 的
//     `CanDeduplicate=false` 与 `CanQueryResult=false`；已签收车型（`V-2:2.1.0`，
//     即 SIM-01 档）必须为 true，证明断言不是恒假。
//  2. 集成层：同一“已下发、结果未知”场景下，核心按真实适配器取能力后必须冻结对账
//     （零 SendCommand、零新增发送尝试、零 MQTT 发布、台账 DEDUP_UNPROVEN），
//     不得按原 commandId 重发；已签收车型对照必须真的走到重发分支。
//
// 失败信息区分两类，便于归因（禁止用放宽断言的方式“修绿”）：
//   - 「行为错」：真的发生了重发/新增发送尝试/发布，安全不变量被违反；
//   - 「证据缺失」：用例没走到判断点（能力未被查询、台账/审计没有落库），
//     此时“零重发”属于空转通过，同样判失败。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0504CountingRobot 在真实 VDA 适配器客户端外面包一层观测：
//   - SendCommand 计数 = 行为证据（是否按原命令重发）；
//   - GetCapabilities 计数与最近一次能力结果 = 证据证据（核心是否真的取过能力）。
type r0504CountingRobot struct {
	rcsv1.RobotAdapterClient
	sends, caps int32
	mu          sync.Mutex
	seen        map[string]*rcsv1.DeviceCapabilities
}

// newR0504CountingRobot 构造观测包装。
func newR0504CountingRobot(inner rcsv1.RobotAdapterClient) *r0504CountingRobot {
	return &r0504CountingRobot{RobotAdapterClient: inner,
		seen: make(map[string]*rcsv1.DeviceCapabilities)}
}

// SendCommand 计数后透传给真实适配器。
func (c *r0504CountingRobot) SendCommand(ctx context.Context,
	in *rcsv1.SendCommandRequest, opts ...grpc.CallOption) (*rcsv1.SendCommandReply, error) {
	c.mu.Lock()
	c.sends++
	c.mu.Unlock()
	return c.RobotAdapterClient.SendCommand(ctx, in, opts...)
}

// GetCapabilities 记录核心实际取到的能力矩阵后透传。
func (c *r0504CountingRobot) GetCapabilities(ctx context.Context,
	in *rcsv1.DeviceRequest, opts ...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	c.mu.Lock()
	c.caps++
	c.mu.Unlock()
	caps, err := c.RobotAdapterClient.GetCapabilities(ctx, in, opts...)
	if err == nil {
		c.mu.Lock()
		c.seen[in.GetDeviceId()] = caps
		c.mu.Unlock()
	}
	return caps, err
}

// counts 返回（发送次数，能力查询次数）。
func (c *r0504CountingRobot) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int(c.sends), int(c.caps)
}

// actionCap 返回核心最近一次取到的设备能力中指定动作的两位能力。
func (c *r0504CountingRobot) actionCap(deviceID, actionType string) (query, dedup, found bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	caps := c.seen[deviceID]
	if caps == nil {
		return false, false, false
	}
	for _, a := range caps.GetActions() {
		if a.GetActionType() == actionType {
			return a.GetCanQueryResult(), a.GetCanDeduplicate(), true
		}
	}
	return false, false, false
}

// r0504Caps 取设备能力；未配置设备或 RPC 失败按「证据缺失」直接失败。
func r0504Caps(t *testing.T, client rcsv1.RobotAdapterClient, deviceID string) *rcsv1.DeviceCapabilities {
	t.Helper()
	caps, err := client.GetCapabilities(context.Background(), &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: deviceID,
	})
	if err != nil {
		t.Fatalf("证据缺失：读取设备 %s 能力失败（夹具未登记该设备？）: %v", deviceID, err)
	}
	return caps
}

// r0504Action 在能力结果里定位动作；缺少动作登记按「证据缺失」失败。
func r0504Action(t *testing.T, caps *rcsv1.DeviceCapabilities, deviceID, actionType string) *rcsv1.SupportedAction {
	t.Helper()
	for _, a := range caps.GetActions() {
		if a.GetActionType() == actionType {
			return a
		}
	}
	t.Fatalf("证据缺失：设备 %s 能力矩阵里没有 %s 动作，实际动作 %v",
		deviceID, actionType, caps.GetActions())
	return nil
}

// TestQ1ACCR0504UnregisteredVehicleNotDeduplicatable 契约层：未登记车型的取放货动作
// 不得声明“结果可查 + 可去重”，已签收车型必须声明。
func TestQ1ACCR0504UnregisteredVehicleNotDeduplicatable(t *testing.T) {
	broker := startBroker(t)
	// V-1 走 2.0.0 且不指定车型 → 未登记车型（fallback profile，FactsheetStatus=missing）；
	// V-2 走 2.1.0 → SIM-01 档（FactsheetConfirmed）作为对照。
	client := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"V-1:2.0.0", "V-2:2.1.0"}, &fakePermit{}, true)

	capsUnreg := r0504Caps(t, client, "V-1")
	if rev := capsUnreg.GetProfileRevision(); !strings.Contains(rev, "factsheet=MISSING") {
		t.Errorf("证据缺失：V-1 未落到未登记车型的降级 profile，ProfileRevision=%q", rev)
	}
	for _, actionType := range []string{"pick", "drop"} {
		a := r0504Action(t, capsUnreg, "V-1", actionType)
		if a.GetCanQueryResult() || a.GetCanDeduplicate() {
			t.Errorf("行为错：未登记车型 V-1 的 %s 不得声明可查询/可去重，实际 query=%v dedup=%v",
				actionType, a.GetCanQueryResult(), a.GetCanDeduplicate())
		}
	}

	// 对照：已签收车型同两项能力必须为 true，证明上面的断言不是恒假。
	capsSigned := r0504Caps(t, client, "V-2")
	if rev := capsSigned.GetProfileRevision(); !strings.Contains(rev, "factsheet=CONFIRMED") {
		t.Errorf("证据缺失：V-2 未落到已签收 Factsheet 的车型 profile，ProfileRevision=%q", rev)
	}
	for _, actionType := range []string{"pick", "drop"} {
		a := r0504Action(t, capsSigned, "V-2", actionType)
		if !a.GetCanQueryResult() || !a.GetCanDeduplicate() {
			t.Errorf("对照失败：已签收车型 V-2 的 %s 应可查询且可去重，实际 query=%v dedup=%v",
				actionType, a.GetCanQueryResult(), a.GetCanDeduplicate())
		}
	}
}

// r0504RunWorker 在“已下发、结果未知”场景下用真实适配器跑一轮工作者，返回观测包装。
// protocol 决定 V-1 的车型档：2.0.0 → 未登记（fallback）；2.1.0 → SIM-01（已签收）。
func r0504RunWorker(t *testing.T, extID, protocol string) (*r0504CountingRobot, string, string) {
	t.Helper()
	store, sched, testURL, taskID, _ := seedUnknownResultScenario(t, extID)
	broker := startBroker(t)
	real := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"V-1:" + protocol}, &fakePermit{}, true)
	robot := newR0504CountingRobot(real)
	// 夹具适配（e4629de 起）：核心把“上次尝试记录的协议版本 ≠ 当前协议档”直接判为
	// 去重不可证明（跨协议不复用），而 seedUnknownResultScenario 固定写
	// protocolVersion="fake"。若不对齐，本用例的同协议对照会退化成跨协议场景（正确
	// 行为是冻结），断言随之失效。这里把上次尝试的协议版本对齐到本次协议档，
	// 使本用例只考察“去重能力位”一个变量；跨协议维度由 q1_neg_r0503 覆盖。
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.send_attempts
		 SET protocol_ref = jsonb_build_object(
		         'protocolVersion', $1::text,
		         'actionId', COALESCE(protocol_ref->>'actionId',''))
		 WHERE site_id='site-a' AND device_id='V-1'`, protocol); err != nil {
		t.Fatalf("对齐发送尝试的协议版本(%s)失败: %v", protocol, err)
	}

	luaClient := startLuaServer(t, []string{"site-a"})
	cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: "site-a", Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
		OrderContractMode: core.OrderContractEnforce,
	})
	time.Sleep(600 * time.Millisecond)
	cancel()
	return robot, testURL, taskID
}

// TestQ1ACCR0504UnregisteredVehicleFreezesNoResend 集成层：取不到去重能力的车型必须
// 冻结对账，不得按原 commandId 重发。
func TestQ1ACCR0504UnregisteredVehicleFreezesNoResend(t *testing.T) {
	robot, testURL, taskID := r0504RunWorker(t, "EXT-R0504-UNREG", "2.0.0")
	sends, probes := robot.counts()
	// 证据：核心必须真的向适配器取过能力，否则“零重发”是空转通过。
	if probes == 0 {
		t.Fatalf("证据缺失：核心未调用 GetCapabilities，用例没有走到去重能力判断点")
	}
	query, dedup, found := robot.actionCap("V-1", "pick")
	if !found {
		t.Fatalf("证据缺失：核心取到的 V-1 能力里没有 pick 动作（编排动作类型映射断裂）")
	}
	if query || dedup {
		t.Fatalf("行为错：未登记车型 V-1 的 pick 被当成可查询/可去重（query=%v dedup=%v），"+
			"核心据此会按原命令重发", query, dedup)
	}
	// 行为：不得重发。
	if sends != 0 {
		t.Errorf("行为错：未登记车型不得按原命令重发，实际 SendCommand %d 次", sends)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND command_id='cmd-q1-mode'`); n != 1 {
		t.Errorf("行为错：不得登记第二次发送尝试，实际 %d 条，期望 1", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1' AND attempt_no>1`); n != 0 {
		t.Errorf("行为错：不得出现新的发送尝试号，实际 attempt_no>1 共 %d 条", n)
	}
	// 证据：冻结必须落库（enforce 下改判命令结果 + 写 DEDUP_UNPROVEN 台账）。
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract' AND result='frozen'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n < 1 {
		t.Errorf("证据缺失：缺少 frozen/DEDUP_UNPROVEN 冻结台账，无法证明核心判定为“去重不可证明”")
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.command_intents
		 WHERE task_id=$1 AND result_state='unknown'`, taskID); n != 1 {
		t.Errorf("证据缺失：enforce 下命令结果必须冻结为 unknown，实际 %d 条", n)
	}
}

// TestQ1ACCR0504SignedVehicleResendReusesCommand 对照：已签收去重能力的车型在同一
// 场景下必须真的走到“按原 commandId 重发”，证明上面的冻结来自能力位而非场景本身。
func TestQ1ACCR0504SignedVehicleResendReusesCommand(t *testing.T) {
	robot, testURL, _ := r0504RunWorker(t, "EXT-R0504-SIGNED", "2.1.0")
	sends, probes := robot.counts()
	if probes == 0 {
		t.Fatalf("证据缺失：核心未调用 GetCapabilities，对照没有走到去重能力判断点")
	}
	query, dedup, found := robot.actionCap("V-1", "pick")
	if !found || !query || !dedup {
		t.Fatalf("证据缺失：已签收车型的能力未按预期返回（found=%v query=%v dedup=%v）",
			found, query, dedup)
	}
	if sends < 1 {
		t.Fatalf("对照失败：已签收车型应走到按原命令重发，实际 SendCommand %d 次", sends)
	}
	if n := queryCount(t, testURL,
		`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1'`); n != 1 {
		t.Errorf("行为错：重发必须复用原 commandId，实际 %d 个不同命令", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts
		 WHERE site_id='site-a' AND device_id='V-1' AND attempt_no=2`); n != 1 {
		t.Errorf("行为错：重发必须登记 attempt_no=2 一条，实际 %d 条", n)
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='order_contract'
		   AND detail->>'reason'='DEDUP_UNPROVEN'`); n != 0 {
		t.Errorf("行为错：已签收车型不得落 DEDUP_UNPROVEN 冻结台账，实际 %d 条", n)
	}
}
