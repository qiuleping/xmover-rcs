package gateway

// 三套线协议配置与四车型候选能力配置（D11-1）。主题、QoS、身份字段与
// 扩展键以 19VDA5050网关适配方案.md 和 rcs-architecture/testdata/vda5050-gateway
// 夹具为准；现场未签收项记录在 VehicleProfile.Gaps，禁止从同族车型自动继承。

const (
	// profileVDA210 是标准 VDA 5050 2.1.0 配置。
	profileVDA210 = "vda-2.1.0"
	// profileVDA301 是标准 VDA 5050 3.0.1 配置。
	profileVDA301 = "vda-3.0.1"
	// profileEP 是 XMover EP 2.0.0 基础配置（仅 serialNumber）。
	profileEP = "xmover-ep20-candidate"
	// profileEPSerialNum 与基础 EP 配置同线版本，仅额外启用 serialNum 别名。
	profileEPSerialNum = "xmover-ep20-serialnum-candidate"
)

// 主题模板。标准版本沿用 uagv/{version} 命名空间；EP 使用车型族命名空间，
// 即时动作为单数 instantAction。
const (
	tplVDA210Order         = "uagv/v2/{manufacturer}/{serialNumber}/order"
	tplVDA210State         = "uagv/v2/{manufacturer}/{serialNumber}/state"
	tplVDA210InstantAction = "uagv/v2/{manufacturer}/{serialNumber}/instantActions"
	tplVDA210Connection    = "uagv/v2/{manufacturer}/{serialNumber}/connection"

	tplVDA301Order         = "uagv/v3/{manufacturer}/{serialNumber}/order"
	tplVDA301State         = "uagv/v3/{manufacturer}/{serialNumber}/state"
	tplVDA301InstantAction = "uagv/v3/{manufacturer}/{serialNumber}/instantActions"
	tplVDA301Connection    = "uagv/v3/{manufacturer}/{serialNumber}/connection"

	tplEPOrder         = "{vehicleFamily}/v2/EP/{serialNumber}/order"
	tplEPState         = "{vehicleFamily}/v2/EP/{serialNumber}/state"
	tplEPInstantAction = "{vehicleFamily}/v2/EP/{serialNumber}/instantAction"
	tplEPConnection    = "{vehicleFamily}/v2/EP/{serialNumber}/connection"
)

// DefaultProtocolProfiles 返回三套线协议配置；EP 另含一个仅启用 serialNum
// 别名的同版本变体，对应 VG-06 旧车型夹具。
func DefaultProtocolProfiles() []*ProtocolProfile {
	standard := DeliveryPolicy{
		Order:         ChannelPolicy{QoS: 0, Retain: false},
		State:         ChannelPolicy{QoS: 0, Retain: false},
		InstantAction: ChannelPolicy{QoS: 0, Retain: false},
		Connection:    ChannelPolicy{QoS: 1, Retain: false},
	}
	ep := DeliveryPolicy{
		Order:         ChannelPolicy{QoS: 1, Retain: false},
		State:         ChannelPolicy{QoS: 0, Retain: false},
		InstantAction: ChannelPolicy{QoS: 1, Retain: false},
		Connection:    ChannelPolicy{QoS: 1, Retain: false},
	}
	return []*ProtocolProfile{
		{
			ID: profileVDA210, WireVersion: WireVDA210, Manufacturer: "LAB",
			Topic: TopicTemplate{
				Order: tplVDA210Order, State: tplVDA210State,
				InstantAction: tplVDA210InstantAction, Connection: tplVDA210Connection,
			},
			Delivery:                standard,
			SerialNumberField:       "serialNumber",
			ActionParameterEncoding: ParameterArray,
			EdgeEndpoints:           true,
			TrimUnreleasedTail:      false,
			FirstOrderUpdateID:      0,
		},
		{
			ID: profileVDA301, WireVersion: WireVDA301, Manufacturer: "LAB",
			Topic: TopicTemplate{
				Order: tplVDA301Order, State: tplVDA301State,
				InstantAction: tplVDA301InstantAction, Connection: tplVDA301Connection,
			},
			Delivery:                   standard,
			SerialNumberField:          "serialNumber",
			ActionParameterEncoding:    ParameterArray,
			EdgeEndpoints:              false, // 3.0.1 边按序号关联，不带 start/endNodeId
			TrimUnreleasedTail:         false,
			FirstOrderUpdateID:         0,
			StrictInstantBlockingTypes: []string{"NONE"},
		},
		{
			ID: profileEP, WireVersion: WireXMoverEP200, Manufacturer: "EP",
			Topic: TopicTemplate{
				Order: tplEPOrder, State: tplEPState,
				InstantAction: tplEPInstantAction, Connection: tplEPConnection,
			},
			Delivery:                ep,
			SerialNumberField:       "serialNumber",
			ActionParameterEncoding: ParameterArray,
			EndnodeKey:              "endnode",
			EdgeEndpoints:           true,
			TrimUnreleasedTail:      true,
			EmitOrderExtensions:     true,
			EmitRelatedOrderID:      false,
			FirstOrderUpdateID:      1, // 夹具样本为 1；首单 0/1 需按车型抓包确认
		},
		{
			ID: profileEPSerialNum, WireVersion: WireXMoverEP200, Manufacturer: "EP",
			Topic: TopicTemplate{
				Order: tplEPOrder, State: tplEPState,
				InstantAction: tplEPInstantAction, Connection: tplEPConnection,
			},
			Delivery:                ep,
			SerialNumberField:       "serialNumber",
			SerialNumberAliases:     []string{"serialNum"},
			ActionParameterEncoding: ParameterArray,
			EndnodeKey:              "endnode",
			EdgeEndpoints:           true,
			TrimUnreleasedTail:      true,
			EmitOrderExtensions:     true,
			EmitRelatedOrderID:      false,
			FirstOrderUpdateID:      1,
		},
	}
}

// DefaultVehicleProfiles 返回四车型候选能力配置。Factsheet 与现场证据缺口
// 写入 Gaps，D20-1 逐车型签收后改为 CONFIRMED。
func DefaultVehicleProfiles() map[string]*VehicleProfile {
	firstOrderEP := 1
	return map[string]*VehicleProfile{
		"XQE201": {
			VehicleTypeID: "XQE201", TopicFamily: "XQE", Manufacturer: "EP",
			WireVersion: WireXMoverEP200,
			Factsheet:   "XQE-201.yaml", FactsheetStatus: FactsheetCandidate,
			Actions: []VehicleAction{
				{ActionType: "pick", Scope: ScopeNode, BlockingType: "HARD", ParameterKeys: []string{"station", "container"}, CanDeduplicate: true},
				{ActionType: "finishResponse", Scope: ScopeInstant, BlockingType: "HARD", ParameterKeys: []string{"target"}, CanDeduplicate: true},
			},
			SupportsFinishHandshake: true,
			FirstOrderUpdateID:      &firstOrderEP,
			SupportsMapRevision:     false,
			MapRevisionSource:       MapRevisionSourceNone,
			Gaps: []string{
				"取货识别点、取货点与动作触发顺序未签收",
				"station.detectParameter 与 container 参数需按发布配置核验",
				"首单 orderUpdateId 0/1 与续段策略需按固件和现场抓包确认",
				"车端不提供地图版本装载确认，mapRevision 只能记 N/A，订单声明版本时需在下发前拒绝",
			},
		},
		"XQE201CE": {
			VehicleTypeID: "XQE201CE", TopicFamily: "XQE", Manufacturer: "EP",
			WireVersion: WireXMoverEP200,
			Factsheet:   "", FactsheetStatus: FactsheetMissing,
			Actions: []VehicleAction{
				{ActionType: "startCharging", Scope: ScopeNode, BlockingType: "HARD", CanDeduplicate: true},
				{ActionType: "finishResponse", Scope: ScopeInstant, BlockingType: "HARD", ParameterKeys: []string{"target"}, CanDeduplicate: true},
			},
			SupportsFinishHandshake: true,
			AllowsSerialNumAlias:    true,
			FirstOrderUpdateID:      &firstOrderEP,
			SupportsMapRevision:     false,
			MapRevisionSource:       MapRevisionSourceNone,
			Charge: ChargeEvidenceRule{
				RequiresBatteryCharging: true,
				ActionTypes:             []string{"startCharging"},
				SemanticsConfirmed:      false,
			},
			Gaps: []string{
				"缺 XQE201CE 专用 Factsheet，取放货能力不得从 XQE201 继承",
				"充电完成需 batteryState.charging 或经确认的等价证据，语义待签收",
				"finishResponse.target 仅为字符串数组形状，元素含义待抓包确认",
				"serialNum 别名仅限该固件版本，需按设备版本登记",
				"车端不提供地图版本装载确认，mapRevision 只能记 N/A，订单声明版本时需在下发前拒绝",
			},
		},
		"XNA151-16": {
			VehicleTypeID: "XNA151-16", TopicFamily: "XNA", Manufacturer: "EP",
			WireVersion: WireXMoverEP200,
			Factsheet:   "XNA-151.yaml", FactsheetStatus: FactsheetCandidate,
			Actions: []VehicleAction{
				{ActionType: "drop", Scope: ScopeNode, BlockingType: "HARD", ParameterKeys: []string{"station", "container"}, CanDeduplicate: true},
				{ActionType: "pick", Scope: ScopeNode, BlockingType: "HARD", ParameterKeys: []string{"station", "container"}, CanDeduplicate: true},
				{ActionType: "cancelOrder", Scope: ScopeInstant, BlockingType: "HARD", ParameterKeys: []string{"cancelMode"}, CanDeduplicate: true},
			},
			SupportsCancel:      true,
			CancelMode:          "STOP_AT_NEXT_NODE",
			FirstOrderUpdateID:  &firstOrderEP,
			SupportsMapRevision: true,
			// SIM-01 夹具即本车型（VDA 2.1.0，deviceId=sim-agv-21）：装载确认是
			// 事件型证据，会话/重启/地图切换即失效，TTL 必须为 0。
			MapRevisionSource: MapRevisionSourceLoadConfirm,
			MapRevisionTTL:    0,
			Gaps: []string{
				"侧移、货叉换向高度、目标朝向、货架及二维码能力未签收",
				"取消需核实下一节点停靠、原订单终态与实占证据",
			},
		},
		"XS1": {
			VehicleTypeID: "XS1", TopicFamily: "XS1", Manufacturer: "EP",
			WireVersion: WireXMoverEP200,
			Factsheet:   "XS1-153.yaml / XS1-61.yaml", FactsheetStatus: FactsheetSubmodelUnconfirmed,
			SubModels: []string{"XS1-153", "XS1-61"},
			Actions: []VehicleAction{
				{ActionType: "startCharging", Scope: ScopeNode, BlockingType: "HARD", CanDeduplicate: true},
				{ActionType: "cancelOrder", Scope: ScopeInstant, BlockingType: "HARD", ParameterKeys: []string{"cancelMode"}, CanDeduplicate: true},
			},
			SupportsCancel:      true,
			CancelMode:          "STOP_AT_NEXT_NODE",
			FirstOrderUpdateID:  &firstOrderEP,
			SupportsMapRevision: false,
			MapRevisionSource:   MapRevisionSourceNone,
			Charge: ChargeEvidenceRule{
				RequiresBatteryCharging: true,
				ActionTypes:             []string{"startCharging"},
				SemanticsConfirmed:      false,
			},
			Gaps: []string{
				"归档标签不足以确定 XS1-153 或 XS1-61 子车型，需读取设备 Factsheet 与固件",
				"充电完成与取消停车的现场证据未签收",
				"车端不提供地图版本装载确认，mapRevision 只能记 N/A，订单声明版本时需在下发前拒绝",
			},
		},
		// "SIM-01" 是 Q1 主闭环夹具/能力矩阵名（23P0 §0.6），不是生产车型键：
		// 实际 deviceId=sim-agv-21、线协议 VDA 5050 2.1.0。现场车型能力仍以
		// XNA151-16 的 EP 2.0.0 签收为准，本条目只用于仿真闭环与能力矩阵。
		"SIM-01": {
			VehicleTypeID: "SIM-01", TopicFamily: "SIM", Manufacturer: "LAB",
			WireVersion: WireVDA210,
			Factsheet:   "SIM-01.yaml", FactsheetStatus: FactsheetConfirmed,
			Actions: []VehicleAction{
				{ActionType: "pick", Scope: ScopeNode, BlockingType: "HARD", ParameterKeys: []string{"station", "container"}, CanQueryResult: true, CanDeduplicate: true},
				{ActionType: "drop", Scope: ScopeNode, BlockingType: "HARD", ParameterKeys: []string{"station", "container"}, CanQueryResult: true, CanDeduplicate: true},
				{ActionType: "startCharging", Scope: ScopeNode, BlockingType: "HARD", CanQueryResult: true, CanDeduplicate: true},
				{ActionType: "cancelOrder", Scope: ScopeInstant, BlockingType: "HARD", ParameterKeys: []string{"cancelMode"}, CanQueryResult: true, CanDeduplicate: true},
				{ActionType: "finishResponse", Scope: ScopeInstant, BlockingType: "HARD", ParameterKeys: []string{"target"}, CanQueryResult: true, CanDeduplicate: true},
			},
			SupportsCancel:          true,
			CancelMode:              "STOP_AT_NEXT_NODE",
			SupportsFinishHandshake: true,
			SupportsMapRevision:     true,
			MapRevisionSource:       MapRevisionSourceLoadConfirm,
			MapRevisionTTL:          0,
			Gaps: []string{
				"仿真夹具车型：仅用于 Q1 主闭环能力矩阵，不替代现场车型签收",
			},
		},
	}
}

// DefaultCatalog 构造三套协议配置的目录；站点绑定由部署配置注册。
func DefaultCatalog() (*Catalog, error) {
	return NewCatalog(DefaultProtocolProfiles())
}
