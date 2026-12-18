// D13-1 四车型仿真回归：车型 profile 定义与 VDA 5050 网关联调夹具一致性校验。
//
// 夹具来源为 rcs-architecture/testdata/vda5050-gateway（VG-01 至 VG-11），
// 本文件只做离线解码与结构校验，不修改被测服务；执行级回归见
// four_vehicle_sim_e2e_test.go。
package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fourVehicleSeed 是四车型场景的固定随机种子，保证同种子下步骤时序可重放。
const fourVehicleSeed int64 = 20261218

// fixtureTimestamp 与夹具声明时间一致，测试侧不使用当前时间以便重复执行。
const fixtureTimestamp = "2026-12-17T08:00:00.000Z"

// 场景标识（覆盖矩阵列）。
const (
	scenarioPick           = "取货"
	scenarioDrop           = "卸货"
	scenarioCharge         = "充电"
	scenarioCancel         = "取消"
	scenarioFinish         = "结束握手"
	scenarioReconnect      = "断线重连"
	scenarioDropReceipt    = "丢回执"
	scenarioDuplicateState = "重复状态"
	scenarioOutOfOrder     = "乱序旧帧"
)

// modelProfile 描述一个车型的独立接入 profile：线协议身份、主题模板、
// 序列号别名、参数形态与夹具。四车型各用一份，互不继承能力。
type modelProfile struct {
	Model              string // 车型标识（XQE201/XQE201CE/XNA151-16/XS1）
	DeviceID           string // 夹具中的 serialNumber（RCS 设备 ID）
	Family             string // MQTT 主题族（XQE/XNA/XS1）
	WireVersion        string // 线协议版本（XMover EP 2.0.0）
	SimVersion         string // rcs-simulator 支持的仿真协议版本（2.1.0/3.0.1）
	SimNamespace       string // 仿真器主题命名空间（每车型独立）
	SerialKey          string // 出站序列号字段名
	SerialAlias        string // 已签收的旧序列号别名（空表示不启用）
	OrderFixture       string // 业务订单夹具
	CancelFixture      string // 取消即时动作夹具
	FinishFixture      string // 结束握手即时动作夹具
	ActionParamStyle   string // 动作参数形态：array（EP）/object（标准）
	EdgesHaveEndpoints bool   // 边是否携带 startNodeId/endNodeId
	InstantSegment     string // 即时动作主题段（EP 为单数 instantAction）
	BusinessAction     string // 车型主业务动作
	BusinessScenario   string // 主业务场景名
}

// fourVehicleProfiles 是 D13-1 四车型回归矩阵的车型定义。
// 线协议与仿真协议均走 XMover EP 2.0.0：仿真器支持车型家族主题与单数
// instantAction，可直接回放夹具原始版本（D13-1-08/09）。
var fourVehicleProfiles = []modelProfile{
	{
		Model: "XQE201", DeviceID: "LAB-XQE201-01", Family: "XQE",
		WireVersion: "2.0.0", SimVersion: "2.0.0", SimNamespace: "rcs/sim/d13/xqe201",
		SerialKey: "serialNumber", OrderFixture: "xqe201-order.json",
		ActionParamStyle: "array", EdgesHaveEndpoints: true, InstantSegment: "instantAction",
		BusinessAction: "pick", BusinessScenario: scenarioPick,
	},
	{
		Model: "XQE201CE", DeviceID: "LAB-XQE201CE-01", Family: "XQE",
		WireVersion: "2.0.0", SimVersion: "2.0.0", SimNamespace: "rcs/sim/d13/xqe201ce",
		SerialKey: "serialNumber", SerialAlias: "serialNum",
		OrderFixture: "xqe201ce-order.json", FinishFixture: "xmover-xqe201ce-finish-response.json",
		ActionParamStyle: "array", EdgesHaveEndpoints: true, InstantSegment: "instantAction",
		BusinessAction: "startCharging", BusinessScenario: scenarioCharge,
	},
	{
		Model: "XNA151-16", DeviceID: "LAB-XNA151-01", Family: "XNA",
		WireVersion: "2.0.0", SimVersion: "2.0.0", SimNamespace: "rcs/sim/d13/xna151",
		SerialKey: "serialNumber", OrderFixture: "xna151-order.json",
		CancelFixture:    "xmover-xna151-cancel.json",
		ActionParamStyle: "array", EdgesHaveEndpoints: true, InstantSegment: "instantAction",
		BusinessAction: "drop", BusinessScenario: scenarioDrop,
	},
	{
		Model: "XS1", DeviceID: "LAB-XS1-01", Family: "XS1",
		WireVersion: "2.0.0", SimVersion: "2.0.0", SimNamespace: "rcs/sim/d13/xs1",
		SerialKey: "serialNumber", OrderFixture: "xs1-order.json",
		ActionParamStyle: "array", EdgesHaveEndpoints: true, InstantSegment: "instantAction",
		BusinessAction: "startCharging", BusinessScenario: scenarioCharge,
	},
}

// wireTopic 按 XMover EP 2.0.0 主题模板生成主题：
// {vehicleFamily}/v2/EP/{serialNumber}/{channel}。
func (p modelProfile) wireTopic(channel string) string {
	return fmt.Sprintf("%s/v2/EP/%s/%s", p.Family, p.DeviceID, channel)
}

// simTopic 返回 rcs-simulator 实际使用的主题：EP 2.0.0 使用车型家族模板与
// 单数 instantAction；标准版本仍使用 {namespace}[/v3]/{channel}/{deviceId}。
func (p modelProfile) simTopic(channel string) string {
	if p.SimVersion == "2.0.0" {
		if channel == "instantActions" {
			channel = "instantAction"
		}
		return p.Family + "/v2/EP/" + p.DeviceID + "/" + channel
	}
	prefix := p.SimNamespace
	if p.SimVersion == "3.0.1" {
		prefix += "/v3"
	}
	return prefix + "/" + channel + "/" + p.DeviceID
}

// fixtureCase 是 manifest.json 中的一条用例。
type fixtureCase struct {
	CaseID  string `json:"caseId"`
	File    string `json:"file"`
	Profile string `json:"profile"`
	Topic   string `json:"topic"`
	QoS     int    `json:"qos"`
	Retain  bool   `json:"retain"`
	Expect  string `json:"expect"`
}

// fixtureManifest 是夹具清单。
type fixtureManifest struct {
	Environment string        `json:"environment"`
	Cases       []fixtureCase `json:"cases"`
}

// fixturePos 是夹具位姿（标准版本用 position，XMover 用 nodePosition）。
type fixturePos struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Theta float64 `json:"theta"`
	MapID string  `json:"mapId"`
}

// fixtureAction 是夹具动作；actionParameters 保留原始 JSON 以校验数组/对象形态。
type fixtureAction struct {
	ActionID         string          `json:"actionId"`
	ActionType       string          `json:"actionType"`
	BlockingType     string          `json:"blockingType"`
	ActionParameters json.RawMessage `json:"actionParameters"`
}

// fixtureNode 是夹具节点；同时兼容 position 与 nodePosition。
type fixtureNode struct {
	NodeID       string          `json:"nodeId"`
	SequenceID   int             `json:"sequenceId"`
	Released     bool            `json:"released"`
	NodePosition fixturePos      `json:"nodePosition"`
	Position     fixturePos      `json:"position"`
	Actions      []fixtureAction `json:"actions"`
}

// position 返回节点位姿（优先 nodePosition）。
func (n fixtureNode) position() fixturePos {
	if n.NodePosition != (fixturePos{}) {
		return n.NodePosition
	}
	return n.Position
}

// fixtureEdge 是夹具边；端点使用指针以判定 3.0.1 是否省略端点字段。
type fixtureEdge struct {
	EdgeID      string          `json:"edgeId"`
	SequenceID  int             `json:"sequenceId"`
	Released    bool            `json:"released"`
	StartNodeID *string         `json:"startNodeId"`
	EndNodeID   *string         `json:"endNodeId"`
	MaxSpeed    float64         `json:"maxSpeed"`
	Actions     []fixtureAction `json:"actions"`
}

// fixtureEnvelope 同时承载订单与即时动作夹具的公共字段。
type fixtureEnvelope struct {
	HeaderID      int64           `json:"headerId"`
	Timestamp     string          `json:"timestamp"`
	Version       string          `json:"version"`
	Manufacturer  string          `json:"manufacturer"`
	SerialNumber  string          `json:"serialNumber"`
	SerialNum     string          `json:"serialNum"`
	OrderID       string          `json:"orderId"`
	OrderUpdateID int             `json:"orderUpdateId"`
	MsgType       string          `json:"msgType"`
	OrderType     string          `json:"orderType"`
	TaskID        string          `json:"taskId"`
	TaskNodeID    string          `json:"taskNodeId"`
	RobotTypeID   string          `json:"robotTypeId"`
	Nodes         []fixtureNode   `json:"nodes"`
	Edges         []fixtureEdge   `json:"edges"`
	Endnode       *fixtureNode    `json:"endnode"`
	Actions       []fixtureAction `json:"actions"`
}

// fixtureParam 是 EP 数组型动作参数项。
type fixtureParam struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

// fixturesDir 返回 vda5050-gateway 夹具目录。
func fixturesDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(moduleRoot(t), "..", "rcs-architecture", "testdata", "vda5050-gateway")
}

// loadManifest 读取夹具清单。
func loadManifest(t *testing.T) fixtureManifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixturesDir(t), "manifest.json"))
	if err != nil {
		t.Fatalf("读取夹具清单失败: %v", err)
	}
	var m fixtureManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("解析夹具清单失败: %v", err)
	}
	return m
}

// findCase 按文件查找清单用例。
func findCase(t *testing.T, m fixtureManifest, file string) fixtureCase {
	t.Helper()
	for _, c := range m.Cases {
		if c.File == file {
			return c
		}
	}
	t.Fatalf("夹具清单缺少文件 %s", file)
	return fixtureCase{}
}

// loadFixture 读取并解析单份夹具。
func loadFixture(t *testing.T, file string) fixtureEnvelope {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixturesDir(t), file))
	if err != nil {
		t.Fatalf("读取夹具 %s 失败: %v", file, err)
	}
	var env fixtureEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("解析夹具 %s 失败: %v", file, err)
	}
	return env
}

// paramList 解析数组型 actionParameters；非数组直接失败（EP 形态校验）。
func paramList(t *testing.T, a fixtureAction) []fixtureParam {
	t.Helper()
	if len(a.ActionParameters) == 0 {
		return nil
	}
	var list []fixtureParam
	if err := json.Unmarshal(a.ActionParameters, &list); err != nil {
		t.Fatalf("动作 %s 的 actionParameters 不是数组 [{key,value}]: %v", a.ActionID, err)
	}
	return list
}

// paramsToMap 把 EP 数组参数转换为仿真器接受的对象形态，保留值的 JSON 类型
// （对象仍是对象、数组仍是数组，禁止二次 JSON 字符串化）。
func paramsToMap(t *testing.T, a fixtureAction) map[string]any {
	t.Helper()
	list := paramList(t, a)
	out := make(map[string]any, len(list))
	for _, kv := range list {
		if kv.Key == "" {
			t.Fatalf("动作 %s 存在空参数键", a.ActionID)
		}
		out[kv.Key] = kv.Value
	}
	return out
}

// findAction 在订单所有节点与 endnode 中按动作类型查找首个动作。
func findAction(t *testing.T, env fixtureEnvelope, actionType string) fixtureAction {
	t.Helper()
	for _, n := range env.Nodes {
		for _, a := range n.Actions {
			if a.ActionType == actionType {
				return a
			}
		}
	}
	if env.Endnode != nil {
		for _, a := range env.Endnode.Actions {
			if a.ActionType == actionType {
				return a
			}
		}
	}
	t.Fatalf("夹具中未找到动作 %s", actionType)
	return fixtureAction{}
}

// collectOrderActions 汇总节点与 endnode 动作，按 actionId 去重：同一动作在
// 终点元数据与节点重复引用时只保留一次（模拟物理执行一次）。
func collectOrderActions(env fixtureEnvelope) []fixtureAction {
	seen := make(map[string]bool)
	out := make([]fixtureAction, 0, len(env.Actions))
	add := func(list []fixtureAction) {
		for _, a := range list {
			if a.ActionID != "" && seen[a.ActionID] {
				continue
			}
			if a.ActionID != "" {
				seen[a.ActionID] = true
			}
			out = append(out, a)
		}
	}
	for _, n := range env.Nodes {
		add(n.Actions)
	}
	if env.Endnode != nil {
		add(env.Endnode.Actions)
	}
	return out
}

// TestFourVehicleProfileFixtures 逐车型校验 profile 与夹具一致：主题模板、
// 序列号与别名、endnode、数组参数、边端点和单数即时动作主题。
func TestFourVehicleProfileFixtures(t *testing.T) {
	manifest := loadManifest(t)
	for _, p := range fourVehicleProfiles {
		p := p
		t.Run(p.Model, func(t *testing.T) {
			orderCase := findCase(t, manifest, p.OrderFixture)
			// 主题模板：{family}/v2/EP/{serial}/order 与清单一致。
			if got := p.wireTopic("order"); got != orderCase.Topic {
				t.Errorf("订单主题模板 %q，清单 %q", got, orderCase.Topic)
			}
			// 即时动作主题为单数 instantAction（EP 2.0.0）。
			instantTopic := p.wireTopic(p.InstantSegment)
			if !strings.HasSuffix(instantTopic, "/instantAction") {
				t.Errorf("EP 即时动作主题应为单数，实际 %q", instantTopic)
			}
			if p.CancelFixture != "" {
				if c := findCase(t, manifest, p.CancelFixture); c.Topic != instantTopic {
					t.Errorf("取消夹具主题 %q，期望 %q", c.Topic, instantTopic)
				}
			}
			if p.FinishFixture != "" {
				if c := findCase(t, manifest, p.FinishFixture); c.Topic != instantTopic {
					t.Errorf("结束握手夹具主题 %q，期望 %q", c.Topic, instantTopic)
				}
			}

			order := loadFixture(t, p.OrderFixture)
			if order.Version != p.WireVersion {
				t.Errorf("订单线协议版本 %q，profile 声明 %q", order.Version, p.WireVersion)
			}
			if order.Manufacturer != "EP" {
				t.Errorf("订单 manufacturer %q，期望 EP", order.Manufacturer)
			}
			// 主序列号字段与 profile 声明一致。
			if p.SerialKey != "serialNumber" || order.SerialNumber != p.DeviceID {
				t.Errorf("serialNumber %q，期望设备 %q", order.SerialNumber, p.DeviceID)
			}
			if order.SerialNum != "" {
				t.Errorf("订单不应使用别名 serialNum：%q", order.SerialNum)
			}
			if order.RobotTypeID == "" || order.TaskID == "" || order.TaskNodeID == "" {
				t.Errorf("订单缺少车型扩展字段 robotTypeId/taskId/taskNodeId: %+v", order)
			}

			// 节点序号连续、全部已释放。
			if len(order.Nodes) < 2 {
				t.Fatalf("订单节点数 %d，至少需要 2 个", len(order.Nodes))
			}
			for i, n := range order.Nodes {
				if n.SequenceID != 2*i || !n.Released {
					t.Errorf("节点 %s 序号=%d released=%v，期望序号 %d 且已释放", n.NodeID, n.SequenceID, n.Released, 2*i)
				}
			}
			// endnode 必须指向末节点并重复引用同一动作（同一 actionId）。
			if order.Endnode == nil {
				t.Fatal("EP 订单缺少 endnode 目的地节点")
			}
			last := order.Nodes[len(order.Nodes)-1]
			if order.Endnode.NodeID != last.NodeID || order.Endnode.SequenceID != last.SequenceID {
				t.Errorf("endnode %s@%d 与末节点 %s@%d 不一致",
					order.Endnode.NodeID, order.Endnode.SequenceID, last.NodeID, last.SequenceID)
			}
			if len(order.Endnode.Actions) != len(last.Actions) {
				t.Errorf("endnode 动作数 %d 与末节点动作数 %d 不一致", len(order.Endnode.Actions), len(last.Actions))
			}
			for i := range order.Endnode.Actions {
				if i < len(last.Actions) && order.Endnode.Actions[i].ActionID != last.Actions[i].ActionID {
					t.Errorf("endnode 动作 %d 引用 %q，节点动作 %q（应复用同一 actionId）",
						i, order.Endnode.Actions[i].ActionID, last.Actions[i].ActionID)
				}
			}

			// 边端点为 EP 2.0.0 形态；边连接相邻节点且序号交错。
			if len(order.Edges) != len(order.Nodes)-1 {
				t.Fatalf("边数 %d 与节点数 %d 不匹配", len(order.Edges), len(order.Nodes))
			}
			for i, e := range order.Edges {
				if p.EdgesHaveEndpoints {
					if e.StartNodeID == nil || e.EndNodeID == nil {
						t.Errorf("EP 边 %s 缺少 startNodeId/endNodeId", e.EdgeID)
						continue
					}
					if *e.StartNodeID != order.Nodes[i].NodeID || *e.EndNodeID != order.Nodes[i+1].NodeID {
						t.Errorf("边 %s 未连接相邻节点 %s→%s", e.EdgeID, order.Nodes[i].NodeID, order.Nodes[i+1].NodeID)
					}
				} else if e.StartNodeID != nil || e.EndNodeID != nil {
					t.Errorf("该 profile 的边 %s 不应携带端点", e.EdgeID)
				}
				if e.SequenceID != 2*i+1 {
					t.Errorf("边 %s 序号 %d，期望 %d", e.EdgeID, e.SequenceID, 2*i+1)
				}
			}

			// 主业务动作存在且参数为数组形态。
			biz := findAction(t, order, p.BusinessAction)
			if biz.BlockingType != "HARD" {
				t.Errorf("业务动作 %s blockingType=%q，期望 HARD", biz.ActionType, biz.BlockingType)
			}
			params := paramList(t, biz)
			if biz.ActionType == "pick" || biz.ActionType == "drop" {
				values := paramsToMap(t, biz)
				station, ok := values["station"].(map[string]any)
				if !ok {
					t.Errorf("%s 动作缺少对象型 station 参数: %+v", biz.ActionType, values)
				} else if station["serialNumber"] != "LAB-STATION-1" {
					t.Errorf("station.serialNumber=%v，期望 LAB-STATION-1", station["serialNumber"])
				}
				if _, ok := values["container"].(map[string]any); !ok {
					t.Errorf("%s 动作缺少对象型 container 参数: %+v", biz.ActionType, values)
				}
			}
			if p.BusinessAction == "startCharging" && len(params) != 0 {
				t.Errorf("startCharging 参数应为空数组，实际 %+v", params)
			}

			// 旧序列号别名只对声明启用的车型生效（VG-06）。
			if p.FinishFixture != "" {
				finish := loadFixture(t, p.FinishFixture)
				if p.SerialAlias == "" {
					t.Fatalf("profile 未声明 serialNum 别名，但存在结束握手夹具")
				}
				if finish.SerialNum != p.DeviceID || finish.SerialNumber != "" {
					t.Errorf("结束握手序列号别名 serialNum=%q serialNumber=%q，期望仅别名 %q",
						finish.SerialNum, finish.SerialNumber, p.DeviceID)
				}
				act := finish.Actions[0]
				if act.ActionType != "finishResponse" || act.BlockingType != "HARD" {
					t.Errorf("结束握手动作 %s/%s，期望 finishResponse/HARD", act.ActionType, act.BlockingType)
				}
				values := paramsToMap(t, act)
				target, ok := values["target"].([]any)
				if !ok || len(target) != 2 {
					t.Errorf("结束握手 target 应为 2 元素字符串数组，实际 %#v", values["target"])
				}
			}
			if p.CancelFixture != "" {
				cancel := loadFixture(t, p.CancelFixture)
				act := cancel.Actions[0]
				if act.ActionType != "cancelOrder" || act.BlockingType != "HARD" {
					t.Errorf("取消动作 %s/%s，期望 cancelOrder/HARD", act.ActionType, act.BlockingType)
				}
				values := paramsToMap(t, act)
				if values["cancelMode"] != "STOP_AT_NEXT_NODE" {
					t.Errorf("cancelMode=%v，期望 STOP_AT_NEXT_NODE", values["cancelMode"])
				}
			}
		})
	}
}

// TestStandardVDAProfileFixtures 校验标准 2.1.0/3.0.1 夹具有关版本差异：
// 3.0.1 边不带端点、base/horizon 释放边界、复数 instantActions 与 NONE 阻塞。
func TestStandardVDAProfileFixtures(t *testing.T) {
	manifest := loadManifest(t)
	t.Run("2.1.0-base-horizon", func(t *testing.T) {
		base := loadFixture(t, "vda210-order.json")
		if base.OrderUpdateID != 0 || len(base.Nodes) != 3 || len(base.Edges) != 2 {
			t.Fatalf("2.1.0 基础订单形态异常: update=%d nodes=%d edges=%d",
				base.OrderUpdateID, len(base.Nodes), len(base.Edges))
		}
		if base.Nodes[2].Released {
			t.Error("horizon 节点 C 不应在首版释放")
		}
		for i, e := range base.Edges {
			if e.StartNodeID == nil || e.EndNodeID == nil {
				t.Errorf("2.1.0 边 %s 必须携带端点", e.EdgeID)
				continue
			}
			if *e.StartNodeID != base.Nodes[i].NodeID || *e.EndNodeID != base.Nodes[i+1].NodeID {
				t.Errorf("2.1.0 边 %s 未连接相邻节点", e.EdgeID)
			}
		}
		// 续段：从 B 的原序号拼接，只追加 C 与 BC。
		cont := loadFixture(t, "vda210-order-update.json")
		if cont.OrderID != base.OrderID || cont.OrderUpdateID != 1 {
			t.Errorf("续段订单 %s@%d 与基础订单 %s@0 不连续", cont.OrderID, cont.OrderUpdateID, base.OrderID)
		}
		if cont.Nodes[0].NodeID != "B" || cont.Nodes[0].SequenceID != 2 || !cont.Nodes[0].Released {
			t.Errorf("续段首节点应为已释放的 B@2，实际 %s@%d released=%v",
				cont.Nodes[0].NodeID, cont.Nodes[0].SequenceID, cont.Nodes[0].Released)
		}
		if len(cont.Edges) != 1 || cont.Edges[0].SequenceID != 3 || !cont.Edges[0].Released {
			t.Errorf("续段应仅新增已释放边 BC@3: %+v", cont.Edges)
		}
	})
	t.Run("3.0.1-edges-without-endpoints", func(t *testing.T) {
		order := loadFixture(t, "vda301-order.json")
		if len(order.Edges) != 2 {
			t.Fatalf("3.0.1 订单边数 %d，期望 2", len(order.Edges))
		}
		for _, e := range order.Edges {
			if e.StartNodeID != nil || e.EndNodeID != nil {
				t.Errorf("3.0.1 边 %s 不应携带 startNodeId/endNodeId（按序号关联相邻节点）", e.EdgeID)
			}
		}
		if order.Nodes[2].Released || order.Edges[1].Released {
			t.Error("3.0.1 未释放尾段 C/BC 不应携带 released=true")
		}
		if order.Endnode != nil {
			t.Error("标准 3.0.1 订单不应出现 XMover endnode 字段")
		}
	})
	t.Run("instantActions-plural-and-NONE", func(t *testing.T) {
		for _, file := range []string{"vda210-instant-state-request.json", "vda301-instant-state-request.json"} {
			env := loadFixture(t, file)
			c := findCase(t, manifest, file)
			if !strings.HasSuffix(c.Topic, "/instantActions") {
				t.Errorf("%s 主题 %q 应为复数 instantActions", file, c.Topic)
			}
			if len(env.Actions) != 1 {
				t.Fatalf("%s 根 actions 数 %d，期望 1", file, len(env.Actions))
			}
			if env.Actions[0].ActionType != "stateRequest" || env.Actions[0].BlockingType != "NONE" {
				t.Errorf("%s 动作 %s/%s，期望 stateRequest/NONE",
					file, env.Actions[0].ActionType, env.Actions[0].BlockingType)
			}
			if list := paramList(t, env.Actions[0]); len(list) != 0 {
				t.Errorf("%s actionParameters 应为空数组，实际 %+v", file, list)
			}
		}
	})
	t.Run("manifest-qos-and-retain", func(t *testing.T) {
		for _, c := range manifest.Cases {
			if c.Retain {
				t.Errorf("%s 不允许 retain=true", c.CaseID)
			}
			switch {
			case strings.HasPrefix(c.CaseID, "VG-0") && c.Topic != "" && strings.Contains(c.Topic, "/v2/EP/"):
				if c.QoS != 1 {
					t.Errorf("%s XMover EP 主题 QoS=%d，联调候选为 1", c.CaseID, c.QoS)
				}
			case c.CaseID == "VG-07" || c.CaseID == "VG-08" || c.CaseID == "VG-09" ||
				c.CaseID == "VG-10" || c.CaseID == "VG-11":
				if c.QoS != 0 {
					t.Errorf("%s 标准版本主题 QoS=%d，期望 0", c.CaseID, c.QoS)
				}
			}
		}
	})
}

// TestFixtureParameterTypePreservation 校验夹具与仿真转换均保留参数 JSON 类型，
// 不把对象/数组二次序列化为字符串。
func TestFixtureParameterTypePreservation(t *testing.T) {
	order := loadFixture(t, "xqe201-order.json")
	pick := findAction(t, order, "pick")
	values := paramsToMap(t, pick)
	station, ok := values["station"].(map[string]any)
	if !ok {
		t.Fatalf("station 未保留对象类型: %T", values["station"])
	}
	if station["serialNumber"] != "LAB-STATION-1" {
		t.Errorf("station.serialNumber=%v", station["serialNumber"])
	}
	if _, ok := station["pose"].(map[string]any); !ok {
		t.Errorf("station.pose 未保留对象类型: %T", station["pose"])
	}
	container, ok := values["container"].(map[string]any)
	if !ok || container["typeId"] != "LAB-PALLET" {
		t.Errorf("container 未保留对象类型或内容: %#v", values["container"])
	}

	finish := loadFixture(t, "xmover-xqe201ce-finish-response.json")
	target, ok := paramsToMap(t, finish.Actions[0])["target"].([]any)
	if !ok || len(target) != 2 {
		t.Fatalf("target 未保留字符串数组类型: %#v", paramsToMap(t, finish.Actions[0])["target"])
	}
	// 数组元素必须是字符串，而不是被整体编码的 JSON 文本。
	if _, isString := target[0].(string); !isString {
		t.Errorf("target 元素类型 %T，期望 string", target[0])
	}
}

// simOrder 是测试侧构造的仿真器订单报文，字段与 internal/simulator 的私有
// 结构同形；仅用于把夹具转换成仿真器可消费的 2.1.0/3.0.1 形态。
type simOrder struct {
	HeaderID      int64       `json:"headerId"`
	Timestamp     string      `json:"timestamp"`
	Version       string      `json:"version"`
	OrderID       string      `json:"orderId"`
	OrderUpdateID int         `json:"orderUpdateId"`
	Nodes         []simNode   `json:"nodes"`
	Edges         []simEdge   `json:"edges"`
	Actions       []simAction `json:"actions"`
}

// simNode 是仿真器订单节点（position 而非 nodePosition）。
type simNode struct {
	NodeID     string `json:"nodeId"`
	SequenceID int    `json:"sequenceId"`
	Released   bool   `json:"released"`
	Position   simPos `json:"position"`
}

// simPos 是仿真器位姿。
type simPos struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Theta float64 `json:"theta"`
	MapID string  `json:"mapId"`
}

// simEdge 是仿真器订单边。
type simEdge struct {
	EdgeID      string `json:"edgeId"`
	SequenceID  int    `json:"sequenceId"`
	Released    bool   `json:"released"`
	StartNodeID string `json:"startNodeId"`
	EndNodeID   string `json:"endNodeId"`
}

// simAction 是仿真器订单动作（参数为对象形态）。
type simAction struct {
	ActionID         string         `json:"actionId"`
	ActionType       string         `json:"actionType"`
	BlockingType     string         `json:"blockingType"`
	ActionParameters map[string]any `json:"actionParameters"`
}

// simInstant 是仿真器即时动作报文。
type simInstant struct {
	HeaderID         int64          `json:"headerId"`
	Timestamp        string         `json:"timestamp"`
	Version          string         `json:"version"`
	ActionID         string         `json:"actionId"`
	ActionType       string         `json:"actionType"`
	BlockingType     string         `json:"blockingType"`
	ActionParameters map[string]any `json:"actionParameters"`
}

// toSimOrder 把 XMover EP 2.0.0 夹具订单转换为仿真器订单：
// nodePosition→position、节点/endnode 动作提升到订单级并按 actionId 去重、
// 数组 actionParameters→对象。该转换是离线仿真垫片，不替代网关编码实现。
func toSimOrder(t *testing.T, p modelProfile, base fixtureEnvelope, orderID string, updateID int,
	actions []fixtureAction) simOrder {
	t.Helper()
	if len(actions) == 0 {
		actions = collectOrderActions(base)
	}
	order := simOrder{
		HeaderID: base.HeaderID, Timestamp: fixtureTimestamp, Version: p.SimVersion,
		OrderID: orderID, OrderUpdateID: updateID,
		Actions: make([]simAction, 0, len(actions)),
	}
	for i, n := range base.Nodes {
		pos := n.position()
		order.Nodes = append(order.Nodes, simNode{
			NodeID: n.NodeID, SequenceID: 2 * i, Released: true,
			Position: simPos{X: pos.X, Y: pos.Y, Theta: pos.Theta, MapID: pos.MapID},
		})
	}
	for i := range base.Edges {
		start, end := base.Nodes[i].NodeID, base.Nodes[i+1].NodeID
		order.Edges = append(order.Edges, simEdge{
			EdgeID: base.Edges[i].EdgeID, SequenceID: 2*i + 1, Released: true,
			StartNodeID: start, EndNodeID: end,
		})
	}
	for _, a := range actions {
		order.Actions = append(order.Actions, simAction{
			ActionID: a.ActionID, ActionType: a.ActionType, BlockingType: a.BlockingType,
			ActionParameters: paramsToMap(t, a),
		})
	}
	return order
}

// toSimInstant 把夹具即时动作转换为仿真器报文（版本替换为仿真版本）。
func toSimInstant(t *testing.T, p modelProfile, a fixtureAction) simInstant {
	t.Helper()
	return simInstant{
		HeaderID: 1, Timestamp: fixtureTimestamp, Version: p.SimVersion,
		ActionID: a.ActionID, ActionType: a.ActionType, BlockingType: a.BlockingType,
		ActionParameters: paramsToMap(t, a),
	}
}

// TestFourVehicleTopicIsolation 校验四车型主题集合两两不重叠，且 profile
// 线协议主题与仿真主题分离（仿真器当前不支持 EP 模板，见回归报告）。
func TestFourVehicleTopicIsolation(t *testing.T) {
	wire := map[string]string{}
	sim := map[string]string{}
	for _, p := range fourVehicleProfiles {
		for _, channel := range []string{"order", "state", "connection", p.InstantSegment} {
			key := p.wireTopic(channel)
			if prev, ok := wire[key]; ok {
				t.Errorf("线协议主题 %q 被 %s 与 %s 重复使用", key, prev, p.Model)
			}
			wire[key] = p.Model
		}
		for _, channel := range []string{"order", "state", "connection", "instantActions"} {
			key := p.simTopic(channel)
			if prev, ok := sim[key]; ok {
				t.Errorf("仿真主题 %q 被 %s 与 %s 重复使用", key, prev, p.Model)
			}
			sim[key] = p.Model
			if !strings.Contains(key, p.DeviceID) {
				t.Errorf("仿真主题 %q 未包含设备 ID %q", key, p.DeviceID)
			}
		}
		if got := p.wireTopic(p.InstantSegment); got == p.wireTopic("instantActions") {
			t.Errorf("EP 即时动作主题不得与复数主题相同: %q", got)
		}
	}
}
