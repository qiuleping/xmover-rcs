package simulator

import (
	"fmt"
	"sync"
)

// facilityModels 定义各设施的状态序列与允许动作（04机器人与设施接入.md §3）。
var facilityModels = map[string]facilityModel{
	KindDoor: {
		actions: []string{"open", "pass", "close"},
		targets: map[string]string{"open": "open", "pass": "idle", "close": "closing"},
		initial: "idle",
	},
	KindElevator: {
		actions: []string{"call", "board", "exit"},
		targets: map[string]string{"call": "moving", "board": "boarding", "exit": "idle"},
		initial: "idle",
	},
	KindRoller: {
		actions: []string{"prepare", "load", "transfer", "unload"},
		targets: map[string]string{"prepare": "ready", "load": "loading", "transfer": "carrying", "unload": "idle"},
		initial: "idle",
	},
	KindCharger: {
		actions: []string{"dock", "charge", "undock"},
		targets: map[string]string{"dock": "docking", "charge": "charging", "undock": "idle"},
		initial: "idle",
	},
}

// facilityModel 是设施状态机定义。
type facilityModel struct {
	actions []string
	targets map[string]string
	initial string
}

// FacilitySim 模拟一种设施：有限状态机 + 物理动作计数 + 故障注入。
// 电梯卡住（stuck）与桩故障（fault）等故障注入后，命令被拒绝且不计数。
type FacilitySim struct {
	id   string
	kind string
	rec  *Recorder

	mu      sync.Mutex
	state   string
	fault   string
	actions map[string]int64
}

// NewFacility 构造设施模拟。
func NewFacility(id, kind string, rec *Recorder) *FacilitySim {
	model := facilityModels[kind]
	return &FacilitySim{
		id: id, kind: kind, rec: rec,
		state: model.initial, actions: make(map[string]int64),
	}
}

// Command 执行动作：正常时推进状态并计数物理动作；故障时拒绝且不计数。
func (f *FacilitySim) Command(action string) error {
	model := facilityModels[f.kind]
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fault != "" {
		f.rec.Record("fault_blocked", f.id, action)
		return fmt.Errorf("设施 %s 故障(%s)，动作 %s 被拒绝", f.id, f.fault, action)
	}
	target, ok := model.targets[action]
	if !ok {
		return fmt.Errorf("设施 %s 不支持动作 %s（允许 %v）", f.id, action, model.actions)
	}
	f.state = target
	f.actions[action]++
	f.rec.Bump("action", f.id)
	f.rec.Record("action", f.id, action)
	f.rec.Record("state", f.id, target)
	return nil
}

// SetFault 注入故障（stuck/fault 等）；空字符串清除并复位到初始状态。
func (f *FacilitySim) SetFault(fault string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fault = fault
	if fault == "" {
		f.state = facilityModels[f.kind].initial
	}
	f.rec.Record("fault", f.id, fault)
}

// Status 返回设施状态快照。
func (f *FacilitySim) Status() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	actions := make(map[string]int64, len(f.actions))
	for k, v := range f.actions {
		actions[k] = v
	}
	return map[string]any{"id": f.id, "kind": f.kind, "state": f.state, "fault": f.fault, "actions": actions}
}

// TotalActions 返回物理动作总次数。
func (f *FacilitySim) TotalActions() int64 {
	var sum int64
	for _, n := range f.Status()["actions"].(map[string]int64) {
		sum += n
	}
	return sum
}
