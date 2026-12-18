package gateway

// 固定夹具重放（VG-01 至 VG-11）：按 manifest 的 profile/topic/qos/retain
// 校验主题渲染、报文解码与版本差异；VG-12 负例单独验证零副作用拒绝。
// 夹具来自 rcs-architecture/testdata/vda5050-gateway，与架构文档同源。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type manifestCase struct {
	CaseID  string `json:"caseId"`
	File    string `json:"file"`
	Profile string `json:"profile"`
	Topic   string `json:"topic"`
	QoS     byte   `json:"qos"`
	Retain  bool   `json:"retain"`
	Expect  string `json:"expect"`
}

type manifest struct {
	Environment string         `json:"environment"`
	Cases       []manifestCase `json:"cases"`
}

func loadManifest(t *testing.T) (string, manifest) {
	t.Helper()
	dir := fixtureDir(t)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("读取 manifest 失败: %v", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("解析 manifest 失败: %v", err)
	}
	if len(m.Cases) != 11 {
		t.Fatalf("夹具数量应为 11，实际 %d", len(m.Cases))
	}
	return dir, m
}

// deviceForCase 按 manifest 主题推导身份并绑定车型配置。
func deviceForCase(t *testing.T, c manifestCase, profile *ProtocolProfile) *DeviceBinding {
	t.Helper()
	parts := strings.Split(c.Topic, "/")
	if len(parts) < 5 {
		t.Fatalf("主题 %q 层级不足", c.Topic)
	}
	serial := parts[len(parts)-2]
	family, manufacturer := "LAB", "LAB"
	if profile.WireVersion == WireXMoverEP200 {
		family, manufacturer = parts[0], "EP"
	} else {
		manufacturer = parts[2]
	}
	vehicle := fixtureVehicle(t, c.CaseID, profile.WireVersion)
	return testDevice(t, "LAB", "DEV-"+c.CaseID, serial, family, manufacturer, profile, vehicle)
}

// fixtureVehicle 按用例映射四车型；标准用例使用 LAB 假车。
func fixtureVehicle(t *testing.T, caseID string, version WireVersion) *VehicleProfile {
	t.Helper()
	if version != WireXMoverEP200 {
		switch version {
		case WireVDA210:
			return standardVehicle("LAB-VDA210", version)
		case WireVDA301:
			return standardVehicle("LAB-VDA301", version)
		}
	}
	switch caseID {
	case "VG-01":
		return defaultVehicle(t, "XQE201")
	case "VG-02", "VG-06":
		return defaultVehicle(t, "XQE201CE")
	case "VG-03", "VG-05":
		return defaultVehicle(t, "XNA151-16")
	case "VG-04":
		return defaultVehicle(t, "XS1")
	default:
		t.Fatalf("用例 %s 无 EP 车型映射", caseID)
		return nil
	}
}

// channelOf 按报文是否含 orderId 判断主题类型。
func channelOf(t *testing.T, payload []byte) TopicChannel {
	t.Helper()
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(payload, &probe); err != nil {
		t.Fatalf("报文不是 JSON 对象: %v", err)
	}
	if v, ok := probe["orderId"]; ok && string(v) != `""` {
		return ChannelOrder
	}
	return ChannelInstantAction
}

func TestFixtureReplay(t *testing.T) {
	dir, m := loadManifest(t)
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("默认协议配置非法: %v", err)
	}
	var decodedOrders = make(map[string]*DecodedOrder)
	for _, c := range m.Cases {
		c := c
		t.Run(c.CaseID, func(t *testing.T) {
			payload, err := os.ReadFile(filepath.Join(dir, c.File))
			if err != nil {
				t.Fatalf("读取夹具失败: %v", err)
			}
			profile, err := catalog.Protocol(c.Profile)
			if err != nil {
				t.Fatalf("未知夹具配置 %q: %v", c.Profile, err)
			}
			device := deviceForCase(t, c, profile)
			ch := channelOf(t, payload)
			// 主题、QoS、retain 必须与 manifest 完全一致。
			gotTopic, err := device.Topic(ch)
			if err != nil {
				t.Fatalf("渲染主题失败: %v", err)
			}
			if gotTopic != c.Topic {
				t.Errorf("主题 = %q，期望 %q", gotTopic, c.Topic)
			}
			if err := device.ValidateTopic(c.Topic, ch); err != nil {
				t.Errorf("主题校验失败: %v", err)
			}
			policy, err := device.Policy(ch)
			if err != nil {
				t.Fatalf("取投递策略失败: %v", err)
			}
			if policy.QoS != c.QoS || policy.Retain != c.Retain {
				t.Errorf("投递策略 = %+v，期望 qos=%d retain=%v", policy, c.QoS, c.Retain)
			}

			if ch == ChannelOrder {
				order, err := DecodeOrder(payload, profile)
				if err != nil {
					t.Fatalf("订单解码失败: %v", err)
				}
				decodedOrders[c.CaseID] = order
				assertOrderShape(t, c, profile, order)
				return
			}
			actions, err := DecodeInstantActions(payload, profile)
			if err != nil {
				t.Fatalf("即时动作解码失败: %v", err)
			}
			assertInstantShape(t, c, device, payload, actions)
		})
	}
	// VG-07 → VG-08 续段关系。
	base, ok := decodedOrders["VG-07"]
	if !ok {
		t.Fatalf("缺少 VG-07 解码结果")
	}
	update, ok := decodedOrders["VG-08"]
	if !ok {
		t.Fatalf("缺少 VG-08 解码结果")
	}
	if err := update.ValidateContinuation(base); err != nil {
		t.Errorf("VG-08 续段校验失败: %v", err)
	}
}

func assertOrderShape(t *testing.T, c manifestCase, profile *ProtocolProfile, o *DecodedOrder) {
	t.Helper()
	if o.Version != string(profile.WireVersion) {
		t.Errorf("版本 = %q，期望 %q", o.Version, profile.WireVersion)
	}
	switch c.CaseID {
	case "VG-01":
		assertEPOrderExtensions(t, o, "PICK")
		if o.Endnode == nil || o.Endnode.NodeID != "102" {
			t.Fatalf("VG-01 目的地错误: %+v", o.Endnode)
		}
		act := findAction(t, o.Nodes[1].Actions, "pick")
		station, ok := act.ParameterValue("station")
		if !ok {
			t.Fatalf("pick 缺少 station 参数")
		}
		stationMap, ok := station.(map[string]any)
		if !ok || stationMap["serialNumber"] != "LAB-STATION-1" {
			t.Errorf("station 参数应保留对象类型: %#v", station)
		}
		if _, ok := act.ParameterValue("container"); !ok {
			t.Errorf("pick 缺少 container 参数")
		}
	case "VG-02":
		assertEPOrderExtensions(t, o, "CHARGE")
		findAction(t, o.Nodes[1].Actions, "startCharging")
	case "VG-03":
		assertEPOrderExtensions(t, o, "DROP")
		act := findAction(t, o.Nodes[1].Actions, "drop")
		station, _ := act.ParameterValue("station")
		stationMap, ok := station.(map[string]any)
		if !ok {
			t.Fatalf("station 参数应为对象: %#v", station)
		}
		detect, ok := stationMap["detectParameter"].(map[string]any)
		if !ok || detect["switchHeight"] != float64(1) {
			t.Errorf("station.detectParameter 嵌套对象错误: %#v", stationMap["detectParameter"])
		}
	case "VG-04":
		assertEPOrderExtensions(t, o, "CHARGE")
		findAction(t, o.Nodes[1].Actions, "startCharging")
	case "VG-07", "VG-09":
		if o.OrderUpdateID != 0 {
			t.Errorf("初始订单 orderUpdateId = %d，期望 0", o.OrderUpdateID)
		}
		if len(o.Nodes) != 3 || len(o.Edges) != 2 {
			t.Fatalf("初始订单节点/边数量错误: %d/%d", len(o.Nodes), len(o.Edges))
		}
		if o.Nodes[2].NodeID != "C" || o.Nodes[2].Released {
			t.Errorf("VG-07/VG-09 应停在 B，C 未释放: %+v", o.Nodes[2])
		}
		if o.Edges[1].Released {
			t.Errorf("未释放节点 C 的前一条边不得释放")
		}
		if c.CaseID == "VG-09" {
			if o.Edges[0].StartNodeID != "" || o.Edges[0].EndNodeID != "" {
				t.Errorf("3.0.1 边不得携带 start/endNodeId: %+v", o.Edges[0])
			}
		} else if o.Edges[0].StartNodeID != "A" || o.Edges[0].EndNodeID != "B" {
			t.Errorf("2.1.0 边端点错误: %+v", o.Edges[0])
		}
	case "VG-08":
		if o.OrderUpdateID != 1 {
			t.Errorf("续段 orderUpdateId = %d，期望 1", o.OrderUpdateID)
		}
		if o.Nodes[0].NodeID != "B" || o.Nodes[0].SequenceID != 2 {
			t.Errorf("续段锚点错误: %+v", o.Nodes[0])
		}
	}
}

func assertEPOrderExtensions(t *testing.T, o *DecodedOrder, orderType string) {
	t.Helper()
	if o.MsgType != "order" || o.OrderType != orderType {
		t.Errorf("EP 订单扩展错误 msgType=%q orderType=%q", o.MsgType, o.OrderType)
	}
	if o.TaskID == "" || o.TaskNodeID == "" || o.RobotTypeID == "" {
		t.Errorf("EP 订单缺少 taskId/taskNodeId/robotTypeId: %+v", o)
	}
	if o.Endnode == nil {
		t.Errorf("EP 订单缺少 endnode")
	}
}

func assertInstantShape(t *testing.T, c manifestCase, device *DeviceBinding,
	payload []byte, actions *DecodedInstantActions) {
	t.Helper()
	switch c.CaseID {
	case "VG-05":
		if len(actions.Actions) != 1 {
			t.Fatalf("VG-05 动作数量错误")
		}
		act := actions.Actions[0]
		if act.ActionType != actionCancelOrder || act.BlockingType != "HARD" {
			t.Errorf("取消动作错误: %+v", act)
		}
		mode, ok := act.ParameterValue("cancelMode")
		if !ok || mode != cancelModeStopAtNextNode {
			t.Errorf("cancelMode = %#v，期望 %s", mode, cancelModeStopAtNextNode)
		}
		if !strings.HasSuffix(c.Topic, "/instantAction") {
			t.Errorf("EP 取消必须使用单数 instantAction 主题")
		}
	case "VG-06":
		// 身份别名 + 结束握手形状。
		if actions.SerialNum == "" || actions.SerialNumber != "" {
			t.Fatalf("VG-06 应仅使用 serialNum 别名: %+v", actions)
		}
		if _, err := device.ResolveSerial(actions.SerialNumber, actions.SerialNum); err != nil {
			t.Errorf("serialNum 别名解析失败: %v", err)
		}
		finish, err := ParseFinishResponse(payload, device)
		if err != nil {
			t.Fatalf("finishResponse 解析失败: %v", err)
		}
		if finish.OrderID != "XQE201CE-ORDER-1" || finish.TaskID != "XQE201CE-TASK-1" {
			t.Errorf("finishResponse target 映射错误: %+v", finish)
		}
		if finish.SemanticsConfirmed {
			t.Errorf("VG-06 target 语义尚未签收，不得标记已确认")
		}
		ev := finish.Evidence(device.Vehicle)
		if !ev.Handshake || ev.UsableAsSoleEvidence {
			t.Errorf("结束握手只能作为辅助证据: %+v", ev)
		}
	case "VG-10", "VG-11":
		if len(actions.Actions) != 1 || actions.Actions[0].ActionType != "stateRequest" {
			t.Errorf("状态请求动作错误: %+v", actions.Actions)
		}
		if actions.Actions[0].BlockingType != "NONE" {
			t.Errorf("状态请求 blockingType 应为 NONE: %+v", actions.Actions[0])
		}
	}
}

func findAction(t *testing.T, actions []Action, actionType string) Action {
	t.Helper()
	for _, a := range actions {
		if a.ActionType == actionType {
			return a
		}
	}
	t.Fatalf("未找到动作 %q", actionType)
	return Action{}
}

// TestProtocolNegativeCases 覆盖 VG-12：错误主题、身份、参数类型与版本规则。
func TestProtocolNegativeCases(t *testing.T) {
	dir, m := loadManifest(t)
	device := deviceForCase(t, m.Cases[0], mustProtocol(t, profileEP))
	// 主题尾段篡改。
	if err := device.ValidateTopic("XQE/v2/EP/LAB-XQE201-01/orderx", ChannelOrder); err == nil {
		t.Errorf("错误主题尾段应拒绝")
	}
	// 身份不一致。
	if _, err := device.ResolveSerial("LAB-OTHER", ""); err == nil {
		t.Errorf("身份不一致应拒绝")
	}
	// actionParameters 对象形状。
	objectParams := []byte(`{"headerId":1,"version":"2.0.0","serialNumber":"LAB-XQE201-01","actions":[{"actionType":"pick","actionId":"A1","blockingType":"HARD","actionParameters":{"station":"x"}}]}`)
	ep := mustProtocol(t, profileEP)
	if _, err := DecodeInstantActions(objectParams, ep); err == nil {
		t.Errorf("对象型 actionParameters 应拒绝")
	}
	// 重复参数键与二次字符串化。
	dup := []byte(`{"headerId":1,"version":"2.0.0","serialNumber":"LAB-XQE201-01","actions":[{"actionType":"pick","actionId":"A1","actionParameters":[{"key":"station","value":1},{"key":"station","value":2}]}]}`)
	if _, err := DecodeInstantActions(dup, ep); err == nil {
		t.Errorf("重复参数键应拒绝")
	}
	double := []byte(`{"headerId":1,"version":"2.0.0","serialNumber":"LAB-XQE201-01","actions":[{"actionType":"pick","actionId":"A1","actionParameters":[{"key":"station","value":"{\"serialNumber\":\"S1\"}"}]}]}`)
	if _, err := DecodeInstantActions(double, ep); err == nil {
		t.Errorf("二次字符串化参数应拒绝")
	}
	// 3.0.1 即时动作改为 HARD。
	v301 := mustProtocol(t, profileVDA301)
	stateReq, err := os.ReadFile(filepath.Join(dir, "vda301-instant-state-request.json"))
	if err != nil {
		t.Fatalf("读取 3.0.1 夹具失败: %v", err)
	}
	hard := strings.Replace(string(stateReq), `"NONE"`, `"HARD"`, 1)
	if _, err := DecodeInstantActions([]byte(hard), v301); err == nil {
		t.Errorf("3.0.1 即时动作 HARD 应拒绝")
	}
}
