// Package vda5050 实现 rcs-vda5050 的 VDA 5050 机器人接入（D11）：
// 2.1.0 与 3.0.1 两套协议适配（主题、Schema、状态与能力归一化），
// 订单更新、即时动作、地图准备与执行查询（04机器人与设施接入.md §1）。
// 版本差异在适配器收口，站点允许多版本并存。
package vda5050

import (
	"encoding/json"
	"fmt"
)

// 支持的 VDA 5050 协议版本（按各自发布版锁定主题、QoS、Schema 与动作语义）。
const (
	VersionVDA210 = "2.1.0"
	VersionVDA301 = "3.0.1"
	// VersionVDAEP200 是存量 XMover 车端网关实测线协议版本（D11-1）。
	VersionVDAEP200 = "2.0.0"
)

// 协议主题后缀；3.0.1 在命名空间下增加 /v3 前缀（与 D07 仿真器约定一致）。
const (
	topicOrder          = "/order/"
	topicState          = "/state/"
	topicConnection     = "/connection/"
	topicInstantActions = "/instantActions/"
)

// pos 是 VDA 5050 位姿；PositionInitialized 仅状态报文的 agvPosition 使用，
// 表示 x/y/theta 是否有效（缺省按旧报文启发式判定）。
type pos struct {
	X                   float64 `json:"x"`
	Y                   float64 `json:"y"`
	Theta               float64 `json:"theta"`
	MapId               string  `json:"mapId"`
	PositionInitialized *bool   `json:"positionInitialized,omitempty"`
}

// orderNode 是订单节点。
type orderNode struct {
	NodeId     string      `json:"nodeId"`
	SequenceId int         `json:"sequenceId"`
	Released   bool        `json:"released"`
	Position   pos         `json:"position"`
	Actions    []actionMsg `json:"actions,omitempty"`
}

// orderEdge 是订单边。
type orderEdge struct {
	EdgeId      string      `json:"edgeId"`
	SequenceId  int         `json:"sequenceId"`
	Released    bool        `json:"released"`
	StartNodeId string      `json:"startNodeId"`
	EndNodeId   string      `json:"endNodeId"`
	Actions     []actionMsg `json:"actions,omitempty"`
}

// actionMsg 是 VDA 5050 动作（订单内与即时动作共用）。
type actionMsg struct {
	ActionId         string         `json:"actionId"`
	ActionType       string         `json:"actionType"`
	BlockingType     string         `json:"blockingType"`
	ActionParameters map[string]any `json:"actionParameters,omitempty"`
}

// orderMessage 是 VDA 5050 订单报文（2.1.0 与 3.0.1 共用结构）。
type orderMessage struct {
	HeaderId      int         `json:"headerId"`
	Timestamp     string      `json:"timestamp"`
	Version       string      `json:"version"`
	OrderId       string      `json:"orderId"`
	OrderUpdateId int         `json:"orderUpdateId"`
	Nodes         []orderNode `json:"nodes"`
	Edges         []orderEdge `json:"edges"`
	Actions       []actionMsg `json:"actions"`
}

// actionState 是状态报文中的动作进度。
type actionState struct {
	ActionId     string `json:"actionId"`
	ActionType   string `json:"actionType"`
	ActionStatus string `json:"actionStatus"`
}

// nodeState 是状态报文中的节点到达/释放证据（R02 完成判定输入）。
type nodeState struct {
	NodeId     string `json:"nodeId"`
	SequenceId int    `json:"sequenceId"`
	Released   bool   `json:"released"`
}

// edgeState 是状态报文中的边走完/释放证据（R02 完成判定输入）。
type edgeState struct {
	EdgeId     string `json:"edgeId"`
	SequenceId int    `json:"sequenceId"`
	Released   bool   `json:"released"`
}

// mapRef 是状态报文 maps[] 中的已装载地图与版本（R02 订单版本校验输入）。
type mapRef struct {
	MapId      string `json:"mapId"`
	MapVersion string `json:"mapVersion"`
}

// loadItem 是载荷项。
type loadItem struct {
	LoadId   string  `json:"loadId"`
	LoadType string  `json:"loadType"`
	Weight   float64 `json:"weight"`
}

// loadInfo 是载荷信息。
type loadInfo struct {
	Loads     []loadItem `json:"loads"`
	LoadState string     `json:"loadState"`
}

// errorMsg 是状态报文错误项。
type errorMsg struct {
	ErrorType        string `json:"errorType"`
	ErrorLevel       string `json:"errorLevel"`
	ErrorText        string `json:"errorText"`
	ErrorDescription string `json:"errorDescription"`
}

// stateMessage 是 VDA 5050 状态报文（解析 2.1.0/3.0.1 共用字段）。
// 身份字段可省略：标准状态报文通常不含身份，设备身份由主题绑定确定；
// 显式携带时用于与绑定核对（R01），serialNum 是 EP 旧车型别名。
type stateMessage struct {
	HeaderId      int           `json:"headerId"`
	Timestamp     string        `json:"timestamp"`
	Version       string        `json:"version"`
	SerialNumber  string        `json:"serialNumber,omitempty"`
	SerialNum     string        `json:"serialNum,omitempty"`
	OrderId       string        `json:"orderId"`
	OrderUpdateId int           `json:"orderUpdateId"`
	Driving       bool          `json:"driving"`
	ActionStates  []actionState `json:"actionStates"`
	AgvPosition   pos           `json:"agvPosition"`
	LastNodeId    string        `json:"lastNodeId,omitempty"` // 车辆最后已知图节点（调度位置基线）
	// R02 完成证据：节点/边释放状态与最后到达节点序号。缺省或空集合表示车端
	// 未上报，判定层必须回退 UNKNOWN（禁止用 driving=false 推断成功）。
	NodeStates         []nodeState `json:"nodeStates,omitempty"`
	EdgeStates         []edgeState `json:"edgeStates,omitempty"`
	LastNodeSequenceId *int        `json:"lastNodeSequenceId,omitempty"`
	// R02 地图版本证据：车端声明已装载的地图与版本（VDA 5050 state.maps）。
	// 缺省或空集合表示车端未上报，订单声明 mapRevision 时不得判成功。
	Maps           []mapRef           `json:"maps,omitempty"`
	Velocity       map[string]float64 `json:"velocity"`
	Load           loadInfo           `json:"load"`
	OperatingMode  string             `json:"operatingMode"`
	Errors         []errorMsg         `json:"errors"`
	Paused         bool               `json:"paused"`
	NewBaseRequest bool               `json:"newBaseRequest"`
	BatteryState   *float64           `json:"batteryState"`
	Information    []json.RawMessage  `json:"information"` // 3.0.1 信息字段，归一化忽略
}

// connectionMessage 是连接状态报文（身份字段同状态报文，可省略）。
type connectionMessage struct {
	HeaderId        int    `json:"headerId"`
	Timestamp       string `json:"timestamp"`
	Version         string `json:"version"`
	SerialNumber    string `json:"serialNumber,omitempty"`
	SerialNum       string `json:"serialNum,omitempty"`
	ConnectionState string `json:"connectionState"`
}

// instantActionMessage 是即时动作报文（robotAction 下发）。
type instantActionMessage struct {
	HeaderId         int            `json:"headerId"`
	Timestamp        string         `json:"timestamp"`
	Version          string         `json:"version"`
	ActionId         string         `json:"actionId"`
	ActionType       string         `json:"actionType"`
	BlockingType     string         `json:"blockingType"`
	ActionParameters map[string]any `json:"actionParameters,omitempty"`
}

// topics 返回设备在指定版本下的主题集合。
func topics(ns, version, deviceID string) map[string]string {
	p := ns
	if version == VersionVDA301 {
		p = p + "/v3"
	}
	return map[string]string{
		"state":          p + topicState + deviceID,
		"connection":     p + topicConnection + deviceID,
		"order":          p + topicOrder + deviceID,
		"instantActions": p + topicInstantActions + deviceID,
	}
}

// parseConnection 解析连接报文。
func parseConnection(payload []byte) (*connectionMessage, error) {
	var c connectionMessage
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("连接报文解析失败: %w", err)
	}
	return &c, nil
}
