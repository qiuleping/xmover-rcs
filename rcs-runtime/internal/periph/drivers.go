package periph

// 四类设施模拟驱动（D12）：以有限状态机模拟现场握手（请求 → 执行 → 完成），
// 供通用契约验证与联调。实物驱动按相同 Driver 接口接入，现场握手在 D20 验收。
// 故障注入 stuck 模拟状态失联（命令保持执行中、观测不再推进）。

import (
	"fmt"
	"sync"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// driveDelay 是模拟驱动的执行时延（测试与联调节奏）。
const driveDelay = 30 * time.Millisecond

// Observation 是驱动现场观测（归一化 DeviceSnapshot 的数据源）。
type Observation struct {
	State        string // IDLE / BUSY / FAULTED
	Fault        string
	Completed    int64
	LastActivity time.Time
}

// Driver 是设施驱动接入点接口（现场驱动按同一接口实现）。
type Driver interface {
	Kind() string
	Capabilities() []*rcsv1.SupportedAction
	// Send 发起动作请求；同 commandId 重发幂等（不重复执行）。
	Send(commandID string, action *rcsv1.DeviceAction) error
	// Query 返回命令当前执行状态（按现场证据推断）。
	Query(commandID string) rcsv1.ExecutionState
	// CommandStates 返回全部命令的当前执行状态（适配器上报执行证据用）。
	CommandStates() map[string]rcsv1.ExecutionState
	// Observe 返回驱动现场观测。
	Observe() Observation
	// SetFault 注入故障（stuck 模拟状态失联）；空字符串清除。
	SetFault(fault string)
}

// simDriver 是模拟驱动：pending 命令状态机 + 异步推进 + 故障注入。
type simDriver struct {
	mu           sync.Mutex
	id           string
	kind         string
	pending      map[string]*pendingCmd
	fault        string
	completed    int64
	lastActivity time.Time
}

// pendingCmd 是待执行动作。
type pendingCmd struct {
	actionType string
	state      rcsv1.ExecutionState
}

// newDriver 构造指定设施类型的模拟驱动；货物提升机走独立 9 阶段驱动。
func newDriver(cfg *DeviceConfig) Driver {
	if cfg.Kind == KindCargoLift {
		return newCargoLiftDriver(cfg)
	}
	return &simDriver{
		id: cfg.ID, kind: cfg.Kind,
		pending: make(map[string]*pendingCmd),
	}
}

// Kind 返回设施类型。
func (d *simDriver) Kind() string { return d.kind }

// Capabilities 返回该设施支持的动作矩阵。
func (d *simDriver) Capabilities() []*rcsv1.SupportedAction {
	return capabilitiesFor(d.kind)
}

// Send 发起动作请求：同 commandId 幂等；charger.start 保持 RUNNING（充电中），
// 其余动作短时执行后自动完成；stuck 故障拒绝新请求。
func (d *simDriver) Send(commandID string, action *rcsv1.DeviceAction) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fault != "" {
		return fmt.Errorf("设施 %s 故障(%s)，动作 %s 被拒绝", d.id, d.fault, action.GetActionType())
	}
	if _, ok := d.pending[commandID]; ok {
		return nil // 重发同命令：不重复执行
	}
	d.pending[commandID] = &pendingCmd{
		actionType: action.GetActionType(), state: rcsv1.ExecutionState_EXECUTION_RUNNING,
	}
	d.lastActivity = time.Now()
	// 充电开始保持执行中（等待 charger.stop）；其余动作自动完成。
	if action.GetActionType() == "charger.start" {
		return nil
	}
	go d.completeAfter(commandID)
	return nil
}

// completeAfter 时延后完成动作（模拟现场握手结果）。
func (d *simDriver) completeAfter(commandID string) {
	time.Sleep(driveDelay)
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.pending[commandID]
	if !ok {
		return
	}
	p.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	d.completed++
	d.lastActivity = time.Now()
}

// Query 返回命令执行状态；无记录返回 UNKNOWN。
func (d *simDriver) Query(commandID string) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.pending[commandID]
	if !ok {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	return p.state
}

// CommandStates 返回全部命令状态的副本（避免调用方持有驱动锁）。
func (d *simDriver) CommandStates() map[string]rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]rcsv1.ExecutionState, len(d.pending))
	for id, p := range d.pending {
		out[id] = p.state
	}
	return out
}

// Observe 返回现场观测（BUSY 表示有待完成动作）。
func (d *simDriver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	obs := Observation{State: "IDLE", Fault: d.fault, Completed: d.completed, LastActivity: d.lastActivity}
	for _, p := range d.pending {
		if p.state == rcsv1.ExecutionState_EXECUTION_RUNNING {
			obs.State = "BUSY"
			break
		}
	}
	if d.fault != "" {
		obs.State = "FAULTED"
	}
	return obs
}

// SetFault 注入故障；stuck 使后续动作拒绝并保持执行中（状态失联）。
func (d *simDriver) SetFault(fault string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fault = fault
}
