package gateway

// D11-1 配置测试：三套协议主题/QoS、站点与车型隔离、serialNum 别名门禁、
// 四车型能力与 Factsheet 缺口标注。

import (
	"strings"
	"testing"
)

func TestProtocolProfiles(t *testing.T) {
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("默认协议配置非法: %v", err)
	}
	versions := make(map[WireVersion]bool)
	for _, id := range catalog.ProtocolNames() {
		p, err := catalog.Protocol(id)
		if err != nil {
			t.Fatalf("取配置 %s 失败: %v", id, err)
		}
		versions[p.WireVersion] = true
	}
	if len(versions) != 3 {
		t.Fatalf("应存在三套线协议版本，实际 %v", versions)
	}
	for _, v := range []WireVersion{WireVDA210, WireVDA301, WireXMoverEP200} {
		if !versions[v] {
			t.Errorf("缺少线协议版本 %s", v)
		}
	}

	v210 := mustProtocol(t, profileVDA210)
	v301 := mustProtocol(t, profileVDA301)
	ep := mustProtocol(t, profileEP)

	// 标准主题：2.1.0 无 /v3，3.0.1 有 /v3；即时动作均为复数。
	d210 := testDevice(t, "LAB", "AGV-210", "LAB-VDA210", "LAB", "LAB",
		v210, standardVehicle("LAB-VDA210", WireVDA210))
	assertTopic(t, d210, ChannelOrder, "uagv/v2/LAB/LAB-VDA210/order")
	assertTopic(t, d210, ChannelInstantAction, "uagv/v2/LAB/LAB-VDA210/instantActions")
	d301 := testDevice(t, "LAB", "AGV-301", "LAB-VDA301", "LAB", "LAB",
		v301, standardVehicle("LAB-VDA301", WireVDA301))
	assertTopic(t, d301, ChannelState, "uagv/v3/LAB/LAB-VDA301/state")

	// EP 主题：车型族命名空间 + 单数 instantAction。
	epDev := epDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	assertTopic(t, epDev, ChannelOrder, "XQE/v2/EP/LAB-XQE201-01/order")
	assertTopic(t, epDev, ChannelInstantAction, "XQE/v2/EP/LAB-XQE201-01/instantAction")
	assertTopic(t, epDev, ChannelState, "XQE/v2/EP/LAB-XQE201-01/state")

	// QoS 与 retain：标准订单 0，连接 1；EP 订单/即时动作 1；全部不 retain。
	assertPolicy(t, d210, ChannelOrder, 0, false)
	assertPolicy(t, d210, ChannelConnection, 1, false)
	assertPolicy(t, epDev, ChannelOrder, 1, false)
	assertPolicy(t, epDev, ChannelInstantAction, 1, false)

	// 未知版本拒绝。
	bad := &ProtocolProfile{ID: "bad", WireVersion: "9.9.9"}
	if err := bad.Validate(); err == nil {
		t.Errorf("未知线协议版本应拒绝")
	}
	// 3.0.1 不得携带边端点。
	bad301 := *v301
	bad301.ID = "bad-301"
	bad301.Topic.InstantAction = "uagv/v3/{manufacturer}/{serialNumber}/instantActions"
	bad301.EdgeEndpoints = true
	if err := bad301.Validate(); err == nil {
		t.Errorf("3.0.1 边端点配置应拒绝")
	}
	// EP 即时动作主题必须是单数。
	badEP := *ep
	badEP.ID = "bad-ep"
	badEP.Topic.InstantAction = "XQE/v2/EP/{serialNumber}/instantActions"
	if err := badEP.Validate(); err == nil {
		t.Errorf("EP 复数即时动作主题应拒绝")
	}
}

func assertTopic(t *testing.T, d *DeviceBinding, ch TopicChannel, want string) {
	t.Helper()
	got, err := d.Topic(ch)
	if err != nil {
		t.Fatalf("渲染 %s 主题失败: %v", ch, err)
	}
	if got != want {
		t.Errorf("%s 主题 = %q，期望 %q", ch, got, want)
	}
	if err := d.ValidateTopic(got, ch); err != nil {
		t.Errorf("主题自校验失败: %v", err)
	}
	if err := d.ValidateTopic(got+"-wrong", ch); err == nil {
		t.Errorf("错误主题应拒绝")
	}
}

func assertPolicy(t *testing.T, d *DeviceBinding, ch TopicChannel, qos byte, retain bool) {
	t.Helper()
	p, err := d.Policy(ch)
	if err != nil {
		t.Fatalf("取 %s 投递策略失败: %v", ch, err)
	}
	if p.QoS != qos || p.Retain != retain {
		t.Errorf("%s 投递策略 = %+v，期望 qos=%d retain=%v", ch, p, qos, retain)
	}
}

func TestSiteAndVehicleIsolation(t *testing.T) {
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("默认协议配置非法: %v", err)
	}
	ep := mustProtocol(t, profileEP)
	xqe := defaultVehicle(t, "XQE201")
	xna := defaultVehicle(t, "XNA151-16")

	// 两个站点使用同一 deviceId，但序列号与车型不同。
	siteA := testDevice(t, "SITE-A", "AGV-1", "SN-A", "XQE", "EP", ep, xqe)
	siteB := testDevice(t, "SITE-B", "AGV-1", "SN-B", "XNA", "EP", ep, xna)
	if err := catalog.RegisterSite(SiteConfig{SiteID: "SITE-A", Devices: []*DeviceBinding{siteA}}); err != nil {
		t.Fatalf("注册站点 A 失败: %v", err)
	}
	if err := catalog.RegisterSite(SiteConfig{SiteID: "SITE-B", Devices: []*DeviceBinding{siteB}}); err != nil {
		t.Fatalf("注册站点 B 失败: %v", err)
	}
	gotA, err := catalog.Device("SITE-A", "AGV-1")
	if err != nil || gotA.SerialNumber != "SN-A" || gotA.VehicleTypeID != "XQE201" {
		t.Errorf("站点 A 查询错误: %+v, %v", gotA, err)
	}
	gotB, err := catalog.Device("SITE-B", "AGV-1")
	if err != nil || gotB.SerialNumber != "SN-B" || gotB.VehicleTypeID != "XNA151-16" {
		t.Errorf("站点 B 查询错误: %+v, %v", gotB, err)
	}
	if _, err := catalog.Device("SITE-C", "AGV-1"); err == nil {
		t.Errorf("未注册站点应拒绝")
	}
	if _, err := catalog.Vehicle("SITE-A", "XNA151-16"); err == nil {
		t.Errorf("站点 A 不应看到站点 B 的车型")
	}

	// 重复注册与设备重复拒绝。
	if err := catalog.RegisterSite(SiteConfig{SiteID: "SITE-A"}); err == nil {
		t.Errorf("重复站点应拒绝")
	}
	dup := testDevice(t, "SITE-A", "AGV-1", "SN-A2", "XQE", "EP", ep, xqe)
	if err := catalog.RegisterSite(SiteConfig{SiteID: "SITE-A", Devices: []*DeviceBinding{dup}}); err == nil {
		t.Errorf("重复站点应拒绝")
	}
}

// TestMixedProtocolSite 验证同站三套协议并存：主题命名空间与投递策略互不干扰。
func TestMixedProtocolSite(t *testing.T) {
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("默认协议配置非法: %v", err)
	}
	epDev := epDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	d210 := testDevice(t, "MIX", "AGV-210", "LAB-VDA210", "LAB", "LAB",
		mustProtocol(t, profileVDA210), standardVehicle("LAB-VDA210", WireVDA210))
	d210.SiteID = "MIX"
	d301 := testDevice(t, "MIX", "AGV-301", "LAB-VDA301", "LAB", "LAB",
		mustProtocol(t, profileVDA301), standardVehicle("LAB-VDA301", WireVDA301))
	d301.SiteID = "MIX"
	epDev.SiteID = "MIX"
	if err := catalog.RegisterSite(SiteConfig{SiteID: "MIX", Devices: []*DeviceBinding{epDev, d210, d301}}); err != nil {
		t.Fatalf("注册混合站点失败: %v", err)
	}
	if ids := catalog.DeviceIDs("MIX"); len(ids) != 3 {
		t.Errorf("混合站点设备数量错误: %v", ids)
	}
	topics := make(map[WireVersion]string)
	for _, d := range []*DeviceBinding{epDev, d210, d301} {
		topic, err := d.Topic(ChannelOrder)
		if err != nil {
			t.Fatalf("渲染主题失败: %v", err)
		}
		topics[d.Protocol.WireVersion] = topic
	}
	if topics[WireXMoverEP200] == topics[WireVDA210] || topics[WireVDA210] == topics[WireVDA301] {
		t.Errorf("三套协议主题命名空间冲突: %+v", topics)
	}
	if !strings.HasPrefix(topics[WireXMoverEP200], "XQE/v2/EP/") ||
		!strings.HasPrefix(topics[WireVDA210], "uagv/v2/") ||
		!strings.HasPrefix(topics[WireVDA301], "uagv/v3/") {
		t.Errorf("协议主题命名空间错误: %+v", topics)
	}
}

func TestSerialAliasGate(t *testing.T) {
	strict := epDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	if _, err := strict.ResolveSerial("", "LAB-XQE201-01"); err == nil {
		t.Errorf("未启用 serialNum 别名时应拒绝")
	}
	if got, err := strict.ResolveSerial("LAB-XQE201-01", "LAB-XQE201-01"); err != nil || got != "LAB-XQE201-01" {
		t.Errorf("同值双字段应接受: %s, %v", got, err)
	}
	if _, err := strict.ResolveSerial("LAB-XQE201-01", "LAB-XQE201-02"); err == nil {
		t.Errorf("serialNumber 与 serialNum 冲突应拒绝")
	}

	alias := epDevice(t, "XQE201CE", profileEPSerialNum, "LAB-XQE201CE-01")
	if got, err := alias.ResolveSerial("", "LAB-XQE201CE-01"); err != nil || got != "LAB-XQE201CE-01" {
		t.Errorf("启用别名后应接受 serialNum: %s, %v", got, err)
	}
	if _, err := alias.ResolveSerial("", "OTHER"); err == nil {
		t.Errorf("别名值与绑定序列号不一致应拒绝")
	}
}

func TestVehicleProfiles(t *testing.T) {
	vehicles := DefaultVehicleProfiles()
	for _, id := range []string{"XQE201", "XQE201CE", "XNA151-16", "XS1"} {
		v, ok := vehicles[id]
		if !ok {
			t.Fatalf("缺少车型 %s", id)
		}
		if err := v.Validate(); err != nil {
			t.Errorf("车型 %s 配置非法: %v", id, err)
		}
		if len(v.Gaps) == 0 {
			t.Errorf("车型 %s 必须标注风险与待补项", id)
		}
	}
	ce := vehicles["XQE201CE"]
	if ce.Factsheet != "" || ce.FactsheetStatus != FactsheetMissing {
		t.Errorf("XQE201CE 应标注 Factsheet 缺失: %+v", ce)
	}
	if ce.SupportsAction("pick", ScopeNode) || ce.SupportsAction("drop", ScopeNode) {
		t.Errorf("XQE201CE 不得从 XQE201 继承取放货能力")
	}
	if !ce.Charge.RequiresBatteryCharging {
		t.Errorf("XQE201CE 充电完成必须要求 batteryState.charging 证据")
	}
	xs1 := vehicles["XS1"]
	if xs1.FactsheetStatus != FactsheetSubmodelUnconfirmed || len(xs1.SubModels) != 2 {
		t.Errorf("XS1 应标注子车型未定: %+v", xs1)
	}
	xna := vehicles["XNA151-16"]
	if !xna.SupportsCancel || xna.CancelMode != cancelModeStopAtNextNode {
		t.Errorf("XNA151-16 取消模式错误: %+v", xna)
	}
	if !xna.SupportsAction("cancelOrder", ScopeInstant) {
		t.Errorf("XNA151-16 应登记 cancelOrder 即时动作")
	}
	for _, id := range []string{"XQE201", "XQE201CE", "XNA151-16", "XS1"} {
		for _, gap := range vehicles[id].Gaps {
			if strings.TrimSpace(gap) == "" {
				t.Errorf("车型 %s 的空缺口描述", id)
			}
		}
	}
}
