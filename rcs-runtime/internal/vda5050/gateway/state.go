package gateway

// 状态归一化（D11-3 协议层）：兼容标准 2.1.0/3.0.1 的扁平状态与 XMover EP
// 的 `state` 字段（字符串或嵌套对象）。保留未知语义：空数组/字段缺省不解释为
// 空载或完成；充电完成只作为候选证据，业务推进仍需任务与现场反证。
//
// `serialNum` 别名沿用设备绑定门禁；冲突、未启用或与绑定身份不一致时拒绝。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// StateCategory 是归一化后的业务状态类别。
type StateCategory string

const (
	StateUnknown  StateCategory = "UNKNOWN"
	StateIdle     StateCategory = "IDLE"
	StateMoving   StateCategory = "MOVING"
	StateWorking  StateCategory = "WORKING"
	StateCharging StateCategory = "CHARGING"
	StatePaused   StateCategory = "PAUSED"
	StateError    StateCategory = "ERROR"
	StateOffline  StateCategory = "OFFLINE"
)

// MapStateCategory 把 EP `state` 字符串映射为业务类别；未知值保留 UNKNOWN
// 并记录原始值，禁止猜测。
func MapStateCategory(raw string) StateCategory {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "IDLE", "READY", "STANDBY", "FREE":
		return StateIdle
	case "MOVING", "DRIVING", "RUNNING", "NAVIGATING", "EXECUTING", "BUSY":
		return StateMoving
	case "WORKING", "OPERATING", "ACTING", "PICKING", "DROPPING", "LIFTING":
		return StateWorking
	case "CHARGING", "CHARGE":
		return StateCharging
	case "PAUSED", "PAUSE", "HOLD":
		return StatePaused
	case "ERROR", "FAULT", "FAULTED", "EMERGENCY_STOP":
		return StateError
	case "OFFLINE", "DISCONNECTED", "LOST":
		return StateOffline
	default:
		return StateUnknown
	}
}

// NormalizedPosition 是归一化位姿。
type NormalizedPosition struct {
	X           float64
	Y           float64
	Theta       float64
	MapID       string
	Initialized bool
}

// NormalizedBattery 是归一化电池信息。
type NormalizedBattery struct {
	SocPercent *float64
	Charging   *bool
}

// NormalizedLoad 是归一化载荷信息；State 为空表示未知。
type NormalizedLoad struct {
	State    string
	LoadID   string
	LoadType string
	WeightKg *float64
	Count    int
}

// StateError 是归一化错误项。
type StateIssue struct {
	Type  string
	Level string
	Text  string
}

// ChargingEvidence 是充电证据。CompletionCandidate 仅表示电池状态显示已停止
// 充电，必须结合任务阶段与现场证据确认，不能单独释放资源。
type ChargingEvidence struct {
	Reported             bool
	Charging             *bool
	SocPercent           *float64
	Active               bool
	CompletionCandidate  bool
	Basis                string
	RequiresTaskEvidence bool
}

// NormalizedMapState 是车端声明已装载的地图与版本（VDA 5050 state.maps[]）。
// 空集合表示车型/车端未提供地图版本能力（能力 N/A），不得当作版本匹配证据。
type NormalizedMapState struct {
	MapID   string
	Version string
}

// NormalizedState 是协议层状态快照，不依赖生成的 proto。
type NormalizedState struct {
	WireVersion  string
	DeviceID     string
	SerialNumber string
	// HeaderID/Timestamp 保留原始报文头，供状态机做单调与乱序拒绝。
	HeaderID      int
	Timestamp     string
	OperatingMode string
	Category      StateCategory
	RawState      string
	Online        bool
	Dispatchable  bool
	Driving       bool
	Paused        bool
	OrderID       string
	OrderUpdateID int
	LastNodeID    string
	// R02 完成证据：节点/边释放状态与最后到达节点序号。
	// 空集合或缺省表示车端未上报，判定层必须回退 UNKNOWN。
	NodeStates         []NodeStateEvidence
	EdgeStates         []EdgeStateEvidence
	LastNodeSequenceID *int
	// R02 地图版本证据：车端声明的已装载地图与版本；空集合=未提供（能力 N/A）。
	Maps         []NormalizedMapState
	Position     *NormalizedPosition
	Battery      *NormalizedBattery
	Load         *NormalizedLoad
	ActionStates map[string]string
	Errors       []StateIssue
	Charging     ChargingEvidence
	Warnings     []string
}

// NodeStateEvidence 是车端上报的节点到达/释放证据。
type NodeStateEvidence struct {
	NodeID     string
	SequenceID int
	Released   bool
}

// EdgeStateEvidence 是车端上报的边完成/释放证据。
type EdgeStateEvidence struct {
	EdgeID     string
	SequenceID int
	Released   bool
}

// rawStatePosition 是状态位姿原始结构。
type rawStatePosition struct {
	X                   float64 `json:"x"`
	Y                   float64 `json:"y"`
	Theta               float64 `json:"theta"`
	MapID               string  `json:"mapId"`
	PositionInitialized *bool   `json:"positionInitialized"`
}

type rawStateAction struct {
	ActionID     string `json:"actionId"`
	ActionStatus string `json:"actionStatus"`
}

// rawNodeState / rawEdgeState 是 R02 完成证据的原始结构。
type rawNodeState struct {
	NodeID     string `json:"nodeId"`
	SequenceID int    `json:"sequenceId"`
	Released   bool   `json:"released"`
}

type rawEdgeState struct {
	EdgeID     string `json:"edgeId"`
	SequenceID int    `json:"sequenceId"`
	Released   bool   `json:"released"`
}

type rawStateLoad struct {
	LoadID   string  `json:"loadId"`
	LoadType string  `json:"loadType"`
	Weight   float64 `json:"weight"`
}

type rawStateError struct {
	ErrorType  string `json:"errorType"`
	ErrorLevel string `json:"errorLevel"`
	ErrorText  string `json:"errorText"`
}

// rawState 兼容 2.1.0/3.0.1 扁平字段与 EP `state` 包裹对象。
type rawState struct {
	HeaderID            int               `json:"headerId"`
	Timestamp           string            `json:"timestamp"`
	Version             string            `json:"version"`
	Manufacturer        string            `json:"manufacturer"`
	SerialNumber        string            `json:"serialNumber"`
	SerialNum           string            `json:"serialNum"`
	OrderID             string            `json:"orderId"`
	OrderUpdateID       int               `json:"orderUpdateId"`
	State               json.RawMessage   `json:"state"`
	Driving             *bool             `json:"driving"`
	Paused              *bool             `json:"paused"`
	Online              *bool             `json:"online"`
	ConnectionState     string            `json:"connectionState"`
	OperatingMode       string            `json:"operatingMode"`
	AgvPosition         *rawStatePosition `json:"agvPosition"`
	MobileRobotPosition *rawStatePosition `json:"mobileRobotPosition"`
	NodePosition        *rawStatePosition `json:"nodePosition"`
	BatteryState        json.RawMessage   `json:"batteryState"`
	ActionStates        []rawStateAction  `json:"actionStates"`
	InstantActionStates []rawStateAction  `json:"instantActionStates"`
	Load                json.RawMessage   `json:"load"`
	Loads               []rawStateLoad    `json:"loads"`
	Errors              []rawStateError   `json:"errors"`
	NewBaseRequest      bool              `json:"newBaseRequest"`
	LastNodeID          string            `json:"lastNodeId"`
	NodeStates          []rawNodeState    `json:"nodeStates"`
	EdgeStates          []rawEdgeState    `json:"edgeStates"`
	LastNodeSequenceID  *int              `json:"lastNodeSequenceId"`
	Maps                []rawMapState     `json:"maps"`
}

// rawMapState 是状态报文 maps[] 中的一项（R02 地图版本证据）。
type rawMapState struct {
	MapID      string `json:"mapId"`
	MapVersion string `json:"mapVersion"`
}

type rawStateBody struct {
	State               string            `json:"state"`
	Driving             *bool             `json:"driving"`
	Paused              *bool             `json:"paused"`
	Online              *bool             `json:"online"`
	OrderID             string            `json:"orderId"`
	OrderUpdateID       *int              `json:"orderUpdateId"`
	AgvPosition         *rawStatePosition `json:"agvPosition"`
	MobileRobotPosition *rawStatePosition `json:"mobileRobotPosition"`
	NodePosition        *rawStatePosition `json:"nodePosition"`
	BatteryState        json.RawMessage   `json:"batteryState"`
	ActionStates        []rawStateAction  `json:"actionStates"`
	InstantActionStates []rawStateAction  `json:"instantActionStates"`
	Load                json.RawMessage   `json:"load"`
	Loads               []rawStateLoad    `json:"loads"`
	Errors              []rawStateError   `json:"errors"`
	LastNodeID          string            `json:"lastNodeId"`
	NodeStates          []rawNodeState    `json:"nodeStates"`
	EdgeStates          []rawEdgeState    `json:"edgeStates"`
	LastNodeSequenceID  *int              `json:"lastNodeSequenceId"`
	Maps                []rawMapState     `json:"maps"`
}

// NormalizeState 解码状态并归一化。prev 用于识别充电停止的转变；无需历史时传 nil。
func NormalizeState(payload []byte, device *DeviceBinding, prev *NormalizedState) (*NormalizedState, error) {
	if device == nil || device.Protocol == nil {
		return nil, fmt.Errorf("设备绑定为空")
	}
	var raw rawState
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("状态解析失败: %w", err)
	}
	if raw.Version != string(device.Protocol.WireVersion) {
		return nil, fmt.Errorf("状态版本 %q 与配置 %q 不一致", raw.Version, device.Protocol.WireVersion)
	}
	// 标准 2.1.0/3.0.1 状态报文不含身份字段，设备身份由主题与订阅绑定确定；
	// 仅当报文显式携带 serialNumber/serialNum 时执行别名与身份核对。
	serial := ""
	if raw.SerialNumber != "" || raw.SerialNum != "" {
		var resolveErr error
		serial, resolveErr = device.ResolveSerial(raw.SerialNumber, raw.SerialNum)
		if resolveErr != nil {
			return nil, resolveErr
		}
	}

	out := &NormalizedState{
		WireVersion: raw.Version, DeviceID: device.DeviceID, SerialNumber: serial,
		HeaderID: raw.HeaderID, Timestamp: raw.Timestamp, OperatingMode: raw.OperatingMode,
		OrderID: raw.OrderID, OrderUpdateID: raw.OrderUpdateID,
		LastNodeID: raw.LastNodeID, ActionStates: make(map[string]string),
	}
	// EP `state`：字符串直接映射；对象时读取嵌套字段并让顶层字段优先。
	if len(raw.State) > 0 && string(raw.State) != "null" {
		var name string
		if err := json.Unmarshal(raw.State, &name); err == nil {
			out.RawState = name
		} else {
			var body rawStateBody
			if err := json.Unmarshal(raw.State, &body); err != nil {
				return nil, fmt.Errorf("state 字段既不是字符串也不是对象: %w", err)
			}
			out.RawState = body.State
			mergeStateBody(&raw, body, out)
		}
	} else {
		out.Warnings = append(out.Warnings, "STATE_FIELD_MISSING")
	}
	out.Category = MapStateCategory(out.RawState)
	if out.RawState != "" && out.Category == StateUnknown {
		out.Warnings = append(out.Warnings, "STATE_VALUE_UNKNOWN:"+out.RawState)
	}

	// 行驶/暂停/在线。
	if raw.Driving != nil {
		out.Driving = *raw.Driving
	}
	if raw.Paused != nil {
		out.Paused = *raw.Paused
	}
	out.Online = true
	if raw.Online != nil {
		out.Online = *raw.Online
	}
	if strings.EqualFold(raw.ConnectionState, "OFFLINE") {
		out.Online = false
		out.Category = StateOffline
	}

	// 位姿：优先 agvPosition，其次 3.0.1 mobileRobotPosition，再次 nodePosition。
	if p := firstPosition(raw.AgvPosition, raw.MobileRobotPosition, raw.NodePosition); p != nil {
		valid := p.PositionInitialized == nil && (p.MapID != "" || p.X != 0 || p.Y != 0)
		if p.PositionInitialized != nil {
			valid = *p.PositionInitialized
		}
		out.Position = &NormalizedPosition{
			X: p.X, Y: p.Y, Theta: p.Theta, MapID: p.MapID, Initialized: valid,
		}
		if !valid {
			out.Warnings = append(out.Warnings, "POSITION_UNINITIALIZED")
		}
	}

	// 动作进度：合并订单动作与 3.0.1 即时动作状态。
	for _, a := range raw.ActionStates {
		if a.ActionID != "" {
			out.ActionStates[a.ActionID] = a.ActionStatus
		}
	}
	for _, a := range raw.InstantActionStates {
		if a.ActionID != "" {
			out.ActionStates[a.ActionID] = a.ActionStatus
		}
	}

	// R02 完成证据：只原样保留车端上报内容；空集合保持为空（不可证明）。
	for _, n := range raw.NodeStates {
		out.NodeStates = append(out.NodeStates, NodeStateEvidence{
			NodeID: n.NodeID, SequenceID: n.SequenceID, Released: n.Released,
		})
	}
	for _, e := range raw.EdgeStates {
		out.EdgeStates = append(out.EdgeStates, EdgeStateEvidence{
			EdgeID: e.EdgeID, SequenceID: e.SequenceID, Released: e.Released,
		})
	}
	out.LastNodeSequenceID = raw.LastNodeSequenceID
	// R02 地图版本证据：原样保留车端声明的已装载地图；空集合表示未提供（能力 N/A），
	// 不加告警避免无此能力的车型刷屏，由判定层区分 N/A 与不一致。
	for _, m := range raw.Maps {
		if m.MapID == "" {
			continue
		}
		out.Maps = append(out.Maps, NormalizedMapState{MapID: m.MapID, Version: m.MapVersion})
	}
	if len(out.NodeStates) == 0 {
		out.Warnings = append(out.Warnings, "NODE_STATES_MISSING")
	}
	if len(out.EdgeStates) == 0 {
		out.Warnings = append(out.Warnings, "EDGE_STATES_MISSING")
	}
	if out.LastNodeSequenceID == nil {
		out.Warnings = append(out.Warnings, "LAST_NODE_SEQUENCE_MISSING")
	}

	// 错误与模式。
	for _, e := range raw.Errors {
		out.Errors = append(out.Errors, StateIssue{Type: e.ErrorType, Level: e.ErrorLevel, Text: e.ErrorText})
	}
	if len(out.Errors) > 0 {
		out.Category = StateError
	}
	// 标准 2.1.0/3.0.1 没有 EP 的 state 字段：仅在显式字段存在时按行驶/动作
	// 推导类别；全缺省保留 UNKNOWN，不猜测为 IDLE。
	if out.RawState == "" && out.Category == StateUnknown {
		switch {
		case out.Driving:
			out.Category = StateMoving
		case anyActionActive(out.ActionStates):
			out.Category = StateWorking
		case raw.Driving != nil || len(raw.ActionStates) > 0 || len(raw.InstantActionStates) > 0:
			out.Category = StateIdle
		}
	}

	// 载荷：空数组/缺省保留未知，不解释为空载。
	if load := parseLoad(raw.Load, raw.Loads); load != nil {
		out.Load = load
	} else if len(raw.Loads) == 0 {
		out.Warnings = append(out.Warnings, "LOAD_UNKNOWN_EMPTY_ARRAY")
	}

	// 电池与充电证据。
	battery, err := parseBatteryState(raw.BatteryState)
	if err != nil {
		return nil, err
	}
	out.Battery = battery
	out.Charging = assessCharging(out.Category, battery, prev)

	// 可派发：在线、空闲、未暂停且无故障；行驶/作业/充电均不可派发。
	out.Dispatchable = out.Online && !out.Paused && out.Category == StateIdle &&
		len(out.Errors) == 0
	return out, nil
}

// anyActionActive 判断是否存在未终态动作。
func anyActionActive(states map[string]string) bool {
	for _, status := range states {
		switch strings.ToUpper(status) {
		case "RUNNING", "WAITING", "PAUSED", "PENDING":
			return true
		}
	}
	return false
}

// mergeStateBody 把嵌套 state 对象的字段补到顶层缺省处（顶层优先）。
func mergeStateBody(raw *rawState, body rawStateBody, out *NormalizedState) {
	if out.OrderID == "" {
		out.OrderID = body.OrderID
	}
	if out.OrderUpdateID == 0 && body.OrderUpdateID != nil {
		out.OrderUpdateID = *body.OrderUpdateID
	}
	if out.LastNodeID == "" {
		out.LastNodeID = body.LastNodeID
	}
	if raw.Driving == nil {
		raw.Driving = body.Driving
	}
	if raw.Paused == nil {
		raw.Paused = body.Paused
	}
	if raw.Online == nil {
		raw.Online = body.Online
	}
	if raw.AgvPosition == nil {
		raw.AgvPosition = body.AgvPosition
	}
	if raw.MobileRobotPosition == nil {
		raw.MobileRobotPosition = body.MobileRobotPosition
	}
	if raw.NodePosition == nil {
		raw.NodePosition = body.NodePosition
	}
	if len(raw.BatteryState) == 0 {
		raw.BatteryState = body.BatteryState
	}
	if len(raw.ActionStates) == 0 {
		raw.ActionStates = body.ActionStates
	}
	if len(raw.InstantActionStates) == 0 {
		raw.InstantActionStates = body.InstantActionStates
	}
	if len(raw.Load) == 0 {
		raw.Load = body.Load
	}
	if len(raw.Loads) == 0 {
		raw.Loads = body.Loads
	}
	if len(raw.Errors) == 0 {
		raw.Errors = body.Errors
	}
	if len(raw.NodeStates) == 0 {
		raw.NodeStates = body.NodeStates
	}
	if len(raw.EdgeStates) == 0 {
		raw.EdgeStates = body.EdgeStates
	}
	if raw.LastNodeSequenceID == nil {
		raw.LastNodeSequenceID = body.LastNodeSequenceID
	}
	if len(raw.Maps) == 0 {
		raw.Maps = body.Maps
	}
}

func firstPosition(ps ...*rawStatePosition) *rawStatePosition {
	for _, p := range ps {
		if p != nil {
			return p
		}
	}
	return nil
}

// parseLoad 解析载荷：2.1.0/3.0.1 的 load 对象与顶层 loads 数组。
func parseLoad(raw json.RawMessage, loads []rawStateLoad) *NormalizedLoad {
	if len(raw) > 0 && string(raw) != "null" {
		var body struct {
			LoadState string         `json:"loadState"`
			Loads     []rawStateLoad `json:"loads"`
		}
		if err := json.Unmarshal(raw, &body); err == nil {
			if body.LoadState != "" || len(body.Loads) > 0 {
				out := &NormalizedLoad{State: body.LoadState, Count: len(body.Loads)}
				if len(body.Loads) > 0 {
					out.LoadID = body.Loads[0].LoadID
					out.LoadType = body.Loads[0].LoadType
					if body.Loads[0].Weight > 0 {
						w := body.Loads[0].Weight
						out.WeightKg = &w
					}
				}
				return out
			}
		}
	}
	if len(loads) > 0 {
		out := &NormalizedLoad{State: "PRESENT", Count: len(loads)}
		out.LoadID = loads[0].LoadID
		out.LoadType = loads[0].LoadType
		if loads[0].Weight > 0 {
			w := loads[0].Weight
			out.WeightKg = &w
		}
		return out
	}
	return nil
}

// parseBatteryState 解析电池：标准 2.1.0 为百分比数字，EP 为带 charging 的对象。
func parseBatteryState(raw json.RawMessage) (*NormalizedBattery, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	trimmed := trimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	if trimmed[0] == '{' {
		var body struct {
			BatteryCharge *float64 `json:"batteryCharge"`
			Soc           *float64 `json:"soc"`
			Charging      *bool    `json:"charging"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, fmt.Errorf("batteryState 对象解析失败: %w", err)
		}
		out := &NormalizedBattery{Charging: body.Charging}
		if body.BatteryCharge != nil {
			out.SocPercent = body.BatteryCharge
		} else if body.Soc != nil {
			out.SocPercent = body.Soc
		}
		return out, nil
	}
	var soc float64
	if err := json.Unmarshal(raw, &soc); err != nil {
		return nil, fmt.Errorf("batteryState 既不是数字也不是对象: %w", err)
	}
	return &NormalizedBattery{SocPercent: &soc}, nil
}

// assessCharging 生成充电证据：batteryState.charging 为主动证据；从充到停的
// 转变记为完成候选，但仍需任务阶段与现场证据（19VDA5050网关适配方案.md §3.4）。
func assessCharging(category StateCategory, battery *NormalizedBattery, prev *NormalizedState) ChargingEvidence {
	ev := ChargingEvidence{RequiresTaskEvidence: true}
	if battery != nil {
		ev.SocPercent = battery.SocPercent
		if battery.Charging != nil {
			ev.Reported = true
			ev.Charging = battery.Charging
		}
	}
	if category == StateCharging && !ev.Reported {
		ev.Active = true
		ev.Basis = "STATE_CATEGORY_CHARGING"
		return ev
	}
	if ev.Charging == nil {
		ev.Basis = "CHARGING_UNKNOWN"
		return ev
	}
	if *ev.Charging {
		ev.Active = true
		ev.Basis = "CHARGING_ACTIVE"
		return ev
	}
	ev.Basis = "NOT_CHARGING"
	if prev != nil && prev.Charging.Charging != nil && *prev.Charging.Charging {
		ev.CompletionCandidate = true
		ev.Basis = "CHARGING_STOPPED"
	}
	return ev
}
