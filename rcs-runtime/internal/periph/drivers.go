package periph

// 设施驱动接入点：Driver 是现场/模拟驱动共同实现的边界，适配器只依赖该接口
// （24 §2.3、D12-P1-a）。模拟驱动（simDriver）只是注册表中的一种 profile，
// 现场驱动按同一接口接入；驱动内部状态经 Observation 统一投影。
// 故障注入是模拟驱动的可选能力（FaultInjector），不进入生产驱动契约。

import (
	"fmt"
	"sync"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// driveDelay 是模拟驱动执行短动作的时延（测试与联调节奏）。
const driveDelay = 30 * time.Millisecond

// Driver 是设施驱动接入点接口（现场驱动按同一接口实现）。
type Driver interface {
	// Kind 返回规范化设施类型（gate/elevator/conveyor/charger/cargoLift）。
	Kind() string
	// Capabilities 返回该设施支持的动作矩阵。
	Capabilities() []*rcsv1.SupportedAction
	// Send 发起动作请求；同 commandId 重发幂等（不重复执行）。
	Send(commandID string, action *rcsv1.DeviceAction) error
	// Query 返回命令当前执行状态（按现场证据推断）。
	Query(commandID string) rcsv1.ExecutionState
	// CommandStates 返回全部命令的当前执行状态（适配器上报执行证据用）。
	CommandStates() map[string]rcsv1.ExecutionState
	// Observe 返回统一的现场观测投影。
	Observe() Observation
}

// FaultInjector 是可选故障注入能力（模拟驱动实现，联调与单测用）。
type FaultInjector interface {
	// SetFault 注入故障（stuck 模拟状态失联）；空字符串清除。
	SetFault(fault string)
}

// ChargingEvidence 是可选充电证据输入能力（虚拟桩等由车端/联调方提供证据的驱动）。
// 返回 false 表示该驱动不接受外部证据（例如实体桩只认现场状态帧）。
type ChargingEvidence interface {
	// ReportVehicleCharge 记录车端充电证据。
	ReportVehicleCharge(vehicleID string, charging bool, at time.Time) bool
}

// simDriver 是模拟驱动：pending 命令状态机 + 异步推进 + 故障注入 + 持有投影。
type simDriver struct {
	mu           sync.Mutex
	id           string
	kind         string
	pending      map[string]*pendingCmd
	fault        string
	completed    int64
	lastActivity time.Time
	// phase 是当前设备阶段（模拟近似，真实阶段机由现场驱动提供）。
	phase string
	// holds 是当前持有者（键为车辆/运输单标识），含无车持有（cargoTransfer）。
	holds map[string]Holder
}

// pendingCmd 是待执行动作。
type pendingCmd struct {
	actionType string
	state      rcsv1.ExecutionState
	// releaseKey 是动作完成后需要释放的持有键（空表示动作不改变持有）。
	releaseKey string
}

// newSimDriver 构造模拟驱动（阶段与持有近似现场握手）；货物提升机交给
// cargolift.go 的 9 阶段模拟驱动（寄存器写入证据），不走通用模拟状态机。
func newSimDriver(cfg *DeviceConfig) Driver {
	if cfg.Kind == KindCargoLift {
		return newCargoLiftDriver(cfg)
	}
	return &simDriver{
		id: cfg.ID, kind: cfg.Kind,
		pending: make(map[string]*pendingCmd),
		holds:   make(map[string]Holder),
		phase:   "IDLE",
	}
}

// Kind 返回设施类型。
func (d *simDriver) Kind() string { return d.kind }

// Capabilities 返回该设施支持的动作矩阵。
func (d *simDriver) Capabilities() []*rcsv1.SupportedAction {
	return capabilitiesFor(d.kind)
}

// Send 发起动作请求：同 commandId 幂等；charger.start 保持 RUNNING（充电业务
// 仍在运行，物理启充动作的完成证据由现场驱动提供）；其余动作短时执行后自动完成。
// stuck 故障拒绝新请求。动作参数里的持有身份（vehicleId/cargoTransferId）投影为
// 观测持有，保证无车持有（cargoTransfer）在交通层可见。
func (d *simDriver) Send(commandID string, action *rcsv1.DeviceAction) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fault != "" {
		return fmt.Errorf("设施 %s 故障(%s)，动作 %s 被拒绝", d.id, d.fault, action.GetActionType())
	}
	if _, ok := d.pending[commandID]; ok {
		return nil // 重发同命令：不重复执行
	}
	actionType := action.GetActionType()
	cmd := &pendingCmd{actionType: actionType, state: rcsv1.ExecutionState_EXECUTION_RUNNING}
	d.applyHoldLocked(actionType, action, cmd)
	d.pending[commandID] = cmd
	d.lastActivity = time.Now()
	d.refreshPhaseLocked()
	// 充电开始保持执行中（等待 charger.stop）：充电是长业务，不能当短动作完成。
	if actionType == "charger.start" {
		return nil
	}
	go d.completeAfter(commandID)
	return nil
}

// applyHoldLocked 把动作参数投影成持有者：充电会话持有桩位，货物运输持有平台。
// 无车持有（cargoTransferId 有值、vehicleId 为空）同样登记，不做"必须有车"过滤。
func (d *simDriver) applyHoldLocked(actionType string, action *rcsv1.DeviceAction, cmd *pendingCmd) {
	params := action.GetParameters()
	vehicleID := paramsString(params, "vehicleId")
	cargoTransferID := paramsString(params, "cargoTransferId")
	sessionID := paramsString(params, "sessionId")
	if vehicleID == "" && cargoTransferID == "" && sessionID == "" {
		return
	}
	// 持有键优先用运输单：同一次交接的源放/移动/目标取共用一条持有，
	// 只按车辆记账会把无车的 cargoLift.move 记成第二个持有者。
	key := cargoTransferID
	if key == "" {
		key = vehicleID
	}
	switch actionType {
	case "charger.start", "cargoLift.request_dropoff", "cargoLift.request_pickup",
		"cargoLift.move", "cargoLift.entering":
		// 起租类动作建立持有：动作完成不等于业务结束（充电仍继续、货物仍跨层）。
		d.holds[key] = Holder{
			ResourceID: d.id, VehicleID: vehicleID, CargoTransferID: cargoTransferID,
			SessionID: sessionID, Source: d.id,
		}
	case "charger.stop", "charger.stop_only", "charger.release", "cargoLift.leaving":
		// 停充/释放/目标侧退出完成后释放持有（模拟近似：真实阶段机由现场驱动负责）。
		cmd.releaseKey = key
	}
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
	if p.releaseKey != "" {
		delete(d.holds, p.releaseKey)
	}
	d.completed++
	d.lastActivity = time.Now()
	d.refreshPhaseLocked()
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

// Observe 返回统一观测投影：健康/阶段/故障/持有/资源占用。
func (d *simDriver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	obs := Observation{
		Health: HealthOnline,
		Phase:  d.phase,
		// 模拟驱动没有现场状态帧，充电证据保持未知（不得伪造 charging=true）。
		Charging:     nil,
		Completed:    d.completed,
		LastActivity: d.lastActivity,
	}
	if !d.lastActivity.IsZero() {
		obs.ObservedAt = d.lastActivity
		obs.LastSuccessAt = d.lastActivity
	}
	if d.fault != "" {
		obs.Health = HealthFaulted
		obs.Phase = "FAULTED"
		obs.Faults = []string{d.fault}
	}
	for _, h := range d.holds {
		obs.Holds = append(obs.Holds, h)
	}
	// 桩位占用由"当前是否持有桩位"投影，未知不当作空闲。
	if len(d.holds) > 0 {
		obs.Resources = append(obs.Resources, ResourceObservation{
			ResourceID: d.id, Occupancy: OccupancyOccupied, SourceID: d.id, ObservedAt: d.lastActivity,
		})
	}
	return obs
}

// refreshPhaseLocked 按 pending 状态刷新模拟阶段（IDLE/BUSY/CHARGING）。
func (d *simDriver) refreshPhaseLocked() {
	if d.fault != "" {
		d.phase = "FAULTED"
		return
	}
	d.phase = "IDLE"
	for _, p := range d.pending {
		if p.state != rcsv1.ExecutionState_EXECUTION_RUNNING {
			continue
		}
		if p.actionType == "charger.start" {
			d.phase = "CHARGING"
			return
		}
		d.phase = "BUSY"
	}
}

// SetFault 注入故障；stuck 使后续动作拒绝并保持执行中（状态失联）。
func (d *simDriver) SetFault(fault string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fault = fault
	d.refreshPhaseLocked()
}
