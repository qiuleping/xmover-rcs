// Package gateway 是 rcs-vda5050 的协议层（D11-1/D11-2）：三套线协议
// （VDA 5050 2.1.0、3.0.1、XMover EP 2.0.0）的站点/车型隔离配置、主题渲染、
// XMover EP 订单编译、即时动作与状态归一化。
//
// 本包不依赖 internal/gen/rcsv1 生成物；主链路接线在 internal/vda5050
// 的 gateway_wire.go（SendCommand 选 profile、编译并发布）。
package gateway

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// WireVersion 是线协议版本。接入配置的 YAML 版本与线协议版本分开管理
// （19VDA5050网关适配方案.md §1）。
type WireVersion string

const (
	// WireVDA210 是标准 VDA 5050 2.1.0。
	WireVDA210 WireVersion = "2.1.0"
	// WireVDA301 是标准 VDA 5050 3.0.1。
	WireVDA301 WireVersion = "3.0.1"
	// WireXMoverEP200 是 XMover EP 2.0.0（存量车端网关实测版本）。
	WireXMoverEP200 WireVersion = "2.0.0"
)

// Supported 报告线协议版本是否在受控白名单内；未知版本必须在配置加载时拒绝。
func (v WireVersion) Supported() bool {
	switch v {
	case WireVDA210, WireVDA301, WireXMoverEP200:
		return true
	default:
		return false
	}
}

// TopicChannel 是 MQTT 主题类型。
type TopicChannel string

const (
	// ChannelOrder 是订单主题。
	ChannelOrder TopicChannel = "order"
	// ChannelState 是状态主题。
	ChannelState TopicChannel = "state"
	// ChannelInstantAction 是即时动作主题（EP 为单数 instantAction）。
	ChannelInstantAction TopicChannel = "instantAction"
	// ChannelConnection 是连接主题。
	ChannelConnection TopicChannel = "connection"
)

// ChannelPolicy 是单个主题的投递策略。
type ChannelPolicy struct {
	QoS    byte
	Retain bool
}

// DeliveryPolicy 按主题保存 QoS 与 retain；订单、即时动作、状态默认 retain=false，
// 连接 LWT 按客户配置（19VDA5050网关适配方案.md §2）。
type DeliveryPolicy struct {
	Order         ChannelPolicy
	State         ChannelPolicy
	InstantAction ChannelPolicy
	Connection    ChannelPolicy
}

// For 返回指定主题的投递策略。
func (d DeliveryPolicy) For(ch TopicChannel) (ChannelPolicy, error) {
	var p ChannelPolicy
	switch ch {
	case ChannelOrder:
		p = d.Order
	case ChannelState:
		p = d.State
	case ChannelInstantAction:
		p = d.InstantAction
	case ChannelConnection:
		p = d.Connection
	default:
		return ChannelPolicy{}, fmt.Errorf("未知主题类型 %q", ch)
	}
	if p.QoS > 2 {
		return ChannelPolicy{}, fmt.Errorf("主题 %q QoS %d 非法（0-2）", ch, p.QoS)
	}
	return p, nil
}

// TopicTemplate 是主题模板，占位符形如 {manufacturer}/{serialNumber}。
type TopicTemplate struct {
	Order         string
	State         string
	InstantAction string
	Connection    string
}

// For 返回指定主题的模板。
func (t TopicTemplate) For(ch TopicChannel) (string, error) {
	switch ch {
	case ChannelOrder:
		return t.Order, nil
	case ChannelState:
		return t.State, nil
	case ChannelInstantAction:
		return t.InstantAction, nil
	case ChannelConnection:
		return t.Connection, nil
	default:
		return "", fmt.Errorf("未知主题类型 %q", ch)
	}
}

// TopicVars 是主题模板占位符取值。标准版本用 Manufacturer，EP 版本用
// VehicleFamily；两套车型命名空间独立，避免同站混投。
type TopicVars struct {
	SiteID        string
	Manufacturer  string
	VehicleFamily string
	SerialNumber  string
}

func (v TopicVars) lookup(name string) (string, bool) {
	switch name {
	case "siteId":
		return v.SiteID, true
	case "manufacturer":
		return v.Manufacturer, true
	case "vehicleFamily":
		return v.VehicleFamily, true
	case "serialNumber":
		return v.SerialNumber, true
	default:
		return "", false
	}
}

// renderTemplate 渲染主题模板：未知占位符、空取值、未闭合占位符、空段和
// MQTT 通配符一律拒绝（VG-12 主题尾段/身份错误负例）。
func renderTemplate(tpl string, vars TopicVars) (string, error) {
	if tpl == "" {
		return "", fmt.Errorf("主题模板为空")
	}
	out := tpl
	for {
		start := strings.IndexByte(out, '{')
		if start < 0 {
			break
		}
		end := strings.IndexByte(out[start:], '}')
		if end < 0 {
			return "", fmt.Errorf("主题模板 %q 占位符未闭合", tpl)
		}
		end += start
		name := out[start+1 : end]
		val, ok := vars.lookup(name)
		if !ok {
			return "", fmt.Errorf("主题模板 %q 含未知占位符 {%s}", tpl, name)
		}
		if val == "" {
			return "", fmt.Errorf("主题模板 %q 的 {%s} 取值为空", tpl, name)
		}
		if strings.ContainsAny(val, "+#/") {
			return "", fmt.Errorf("主题占位符 {%s} 取值 %q 含非法字符", name, val)
		}
		out = out[:start] + val + out[end+1:]
	}
	if strings.ContainsAny(out, "+#") {
		return "", fmt.Errorf("主题 %q 不得包含 MQTT 通配符", out)
	}
	if strings.HasPrefix(out, "/") || strings.HasSuffix(out, "/") || strings.Contains(out, "//") {
		return "", fmt.Errorf("主题 %q 含空层级", out)
	}
	return out, nil
}

// ParameterEncoding 是 actionParameters 的线编码方式。
type ParameterEncoding string

const (
	// ParameterArray 是 [{key,value}] 数组，VDA 5050 与 XMover EP 的线形状。
	ParameterArray ParameterEncoding = "array"
	// ParameterObject 是旧仿真主题的对象形状，仅供显式测试配置。
	ParameterObject ParameterEncoding = "object"
)

// ProtocolProfile 是一套线协议配置。同一线协议版本可存在多个配置变体
// （例如 EP 的 serialNum 别名变体），但 wireVersion 相同、DTO 相同。
type ProtocolProfile struct {
	// ID 是配置稳定名（manifest.json 的 profile 字段）。
	ID string
	// WireVersion 是线协议版本。
	WireVersion WireVersion
	// Manufacturer 是标准主题与报文头使用的厂商标识。
	Manufacturer string
	// Topic 是主题模板。
	Topic TopicTemplate
	// Delivery 是各主题 QoS 与 retain。
	Delivery DeliveryPolicy
	// SerialNumberField 是出站身份字段名（serialNumber 或 serialNum）。
	SerialNumberField string
	// SerialNumberAliases 是允许的入站身份别名；未启用的别名出现即拒绝。
	SerialNumberAliases []string
	// ActionParameterEncoding 是 actionParameters 编码。
	ActionParameterEncoding ParameterEncoding
	// EndnodeKey 是订单目的地扩展键（endnode/endNode），空串表示不发送。
	EndnodeKey string
	// EdgeEndpoints 控制边是否携带 startNodeId/endNodeId；3.0.1 必须为 false。
	EdgeEndpoints bool
	// TrimUnreleasedTail 控制是否裁掉未释放尾段（XMover 工作区语义）。
	TrimUnreleasedTail bool
	// EmitOrderExtensions 控制 EP 订单扩展（msgType/orderType/taskId 等）。
	EmitOrderExtensions bool
	// EmitRelatedOrderID 控制即时动作是否映射 relatedOrderId 扩展字段。
	EmitRelatedOrderID bool
	// FirstOrderUpdateID 是首单 orderUpdateId 规则（标准 0，EP 样本 1）。
	FirstOrderUpdateID int
	// StrictInstantBlockingTypes 非空时即时动作 blockingType 必须命中白名单；
	// 3.0.1 固定 NONE（19VDA5050网关适配方案.md §2）。
	StrictInstantBlockingTypes []string
}

// Validate 校验配置自身一致性；错误在注册时暴露，不进入运行时。
func (p *ProtocolProfile) Validate() error {
	if p == nil {
		return fmt.Errorf("协议配置为空")
	}
	if p.ID == "" {
		return fmt.Errorf("协议配置缺少 ID")
	}
	if !p.WireVersion.Supported() {
		return fmt.Errorf("协议配置 %s 线版本 %q 不支持", p.ID, p.WireVersion)
	}
	if p.SerialNumberField == "" {
		return fmt.Errorf("协议配置 %s 缺少出站身份字段", p.ID)
	}
	if p.ActionParameterEncoding != ParameterArray && p.ActionParameterEncoding != ParameterObject {
		return fmt.Errorf("协议配置 %s actionParameters 编码 %q 非法", p.ID, p.ActionParameterEncoding)
	}
	if p.WireVersion == WireVDA301 && p.EdgeEndpoints {
		return fmt.Errorf("协议配置 %s 为 3.0.1，边不得携带 start/endNodeId", p.ID)
	}
	if p.WireVersion != WireXMoverEP200 && p.EndnodeKey != "" {
		return fmt.Errorf("协议配置 %s 非 EP 版本，不支持 endnode 扩展", p.ID)
	}
	if p.WireVersion != WireXMoverEP200 && p.EmitOrderExtensions {
		return fmt.Errorf("协议配置 %s 非 EP 版本，不支持订单扩展字段", p.ID)
	}
	for _, ch := range []TopicChannel{ChannelOrder, ChannelState, ChannelInstantAction, ChannelConnection} {
		tpl, err := p.Topic.For(ch)
		if err != nil {
			return err
		}
		if tpl == "" {
			return fmt.Errorf("协议配置 %s 缺少 %s 主题模板", p.ID, ch)
		}
		if _, err := p.Delivery.For(ch); err != nil {
			return err
		}
	}
	if p.WireVersion == WireXMoverEP200 && !strings.HasSuffix(p.Topic.InstantAction, "/instantAction") {
		return fmt.Errorf("协议配置 %s 的 EP 即时动作主题必须是单数 instantAction", p.ID)
	}
	if p.WireVersion == WireXMoverEP200 && p.Topic.InstantAction == p.Topic.Order {
		return fmt.Errorf("协议配置 %s 订单与即时动作主题不得相同", p.ID)
	}
	return nil
}

// FactsheetStatus 是车型 Factsheet 证据状态。
type FactsheetStatus string

const (
	// FactsheetConfirmed 表示已归档并签收。
	FactsheetConfirmed FactsheetStatus = "CONFIRMED"
	// FactsheetCandidate 表示仓库/源码中存在候选文件，尚未逐台签收。
	FactsheetCandidate FactsheetStatus = "CANDIDATE"
	// FactsheetMissing 表示未找到专用 Factsheet，能力不得从同族继承。
	FactsheetMissing FactsheetStatus = "MISSING"
	// FactsheetSubmodelUnconfirmed 表示存在多个子车型，具体子型号未定。
	FactsheetSubmodelUnconfirmed FactsheetStatus = "SUBMODEL_UNCONFIRMED"
)

// ActionScope 是动作作用域。
type ActionScope string

const (
	// ScopeNode 是订单节点动作。
	ScopeNode ActionScope = "NODE"
	// ScopeEdge 是订单边动作。
	ScopeEdge ActionScope = "EDGE"
	// ScopeInstant 是即时动作。
	ScopeInstant ActionScope = "INSTANT"
)

// VehicleAction 是车型能力表中的一条动作。
type VehicleAction struct {
	ActionType    string
	Scope         ActionScope
	BlockingType  string
	ParameterKeys []string
	// CanQueryResult 表示 Factsheet 明确声明该动作结果可查询（I07/R05-04）；
	// 未签收车型或未声明的动作必须为 false，核心不得据此按原 ID 重发。
	CanQueryResult bool
	// CanDeduplicate 表示 Factsheet 明确声明该动作可按命令 ID 幂等去重。
	CanDeduplicate bool
}

// ChargeEvidenceRule 是充电完成证据规则。
type ChargeEvidenceRule struct {
	// RequiresBatteryCharging 表示充电完成必须有 batteryState.charging 或等价证据。
	RequiresBatteryCharging bool
	// ActionTypes 是充电相关动作（例如 startCharging）。
	ActionTypes []string
	// SemanticsConfirmed 表示现场签收语义；未签收不得单独推进业务完成。
	SemanticsConfirmed bool
}

// MapRevisionSource 是车端地图版本证据来源（ACC-R02-03）。
//
// 取值只做 Go 内部结构，不进入 proto：本期统一 LOAD_CONFIRM（事件型），
// FACTSHEET 仅预留，NONE 表示车端不提供版本证据。
type MapRevisionSource string

const (
	// MapRevisionSourceLoadConfirm 是装载确认事件（会话/重启/地图切换即失效，TTL=0）。
	MapRevisionSourceLoadConfirm MapRevisionSource = "LOAD_CONFIRM"
	// MapRevisionSourceFactsheet 是新鲜 Factsheet 的 maps[].mapVersion（本期预留）。
	MapRevisionSourceFactsheet MapRevisionSource = "FACTSHEET"
	// MapRevisionSourceNone 表示车型不提供地图版本证据。
	MapRevisionSourceNone MapRevisionSource = "NONE"
)

// VehicleProfile 是车型能力配置。Factsheet 缺失或子车型未定时 Gaps 记录
// 风险与待补项，禁止从同族车型自动继承能力。
type VehicleProfile struct {
	VehicleTypeID           string
	TopicFamily             string
	Manufacturer            string
	WireVersion             WireVersion
	Factsheet               string
	FactsheetStatus         FactsheetStatus
	SubModels               []string
	Actions                 []VehicleAction
	SupportsCancel          bool
	CancelMode              string
	SupportsFinishHandshake bool
	// FinishTargetSemanticsConfirmed 表示 finishResponse.target 元素含义已签收。
	FinishTargetSemanticsConfirmed bool
	AllowsSerialNumAlias           bool
	Charge                         ChargeEvidenceRule
	// FirstOrderUpdateID 非空时覆盖协议默认首单更新号（EP 样本为 1，待抓包确认）。
	FirstOrderUpdateID *int
	// SupportsMapRevision 表示车端能提供地图版本证据（ACC-R02-03）。
	SupportsMapRevision bool
	// MapRevisionSource 是版本证据来源：LOAD_CONFIRM / FACTSHEET / NONE。
	MapRevisionSource MapRevisionSource
	// MapRevisionTTL 是版本证据有效期；LOAD_CONFIRM 事件型必须为 0，
	// 只有 FACTSHEET 允许大于 0。
	MapRevisionTTL time.Duration
	Gaps           []string
}

// SupportsAction 判断车型能力表是否登记了该动作及作用域。
func (v *VehicleProfile) SupportsAction(actionType string, scope ActionScope) bool {
	if v == nil {
		return false
	}
	for _, a := range v.Actions {
		if a.ActionType == actionType && a.Scope == scope {
			return true
		}
	}
	return false
}

// ValidateActions 按车型能力表校验点/边动作：动作必须登记且参数键落在
// ParameterKeys 白名单内（空白名单表示不限制参数）。任何非法动作整体拒绝，
// 避免未签收动作被编译下发。
func (v *VehicleProfile) ValidateActions(actions []Action, scope ActionScope) error {
	if v == nil || len(actions) == 0 {
		return nil
	}
	for _, action := range actions {
		var spec *VehicleAction
		for i := range v.Actions {
			if v.Actions[i].ActionType == action.ActionType && v.Actions[i].Scope == scope {
				spec = &v.Actions[i]
				break
			}
		}
		if spec == nil {
			return fmt.Errorf("车型 %s 未登记动作 %q（作用域 %s）",
				v.VehicleTypeID, action.ActionType, scope)
		}
		if len(spec.ParameterKeys) == 0 {
			continue
		}
		allowed := make(map[string]struct{}, len(spec.ParameterKeys))
		for _, key := range spec.ParameterKeys {
			allowed[key] = struct{}{}
		}
		for _, param := range action.Parameters {
			if _, ok := allowed[param.Key]; !ok {
				return fmt.Errorf("车型 %s 动作 %q 参数 %q 未在白名单（允许 %s）",
					v.VehicleTypeID, action.ActionType, param.Key,
					strings.Join(spec.ParameterKeys, ","))
			}
		}
	}
	return nil
}

// Validate 校验车型配置。
func (v *VehicleProfile) Validate() error {
	if v == nil {
		return fmt.Errorf("车型配置为空")
	}
	if v.VehicleTypeID == "" {
		return fmt.Errorf("车型配置缺少 vehicleTypeId")
	}
	if !v.WireVersion.Supported() {
		return fmt.Errorf("车型 %s 线版本 %q 不支持", v.VehicleTypeID, v.WireVersion)
	}
	if v.AllowsSerialNumAlias && v.WireVersion != WireXMoverEP200 {
		return fmt.Errorf("车型 %s 非 EP 版本不得启用 serialNum 别名", v.VehicleTypeID)
	}
	if v.SupportsCancel && v.CancelMode == "" {
		return fmt.Errorf("车型 %s 支持取消但缺少 cancelMode", v.VehicleTypeID)
	}
	if v.SupportsFinishHandshake && !v.SupportsAction("finishResponse", ScopeInstant) {
		return fmt.Errorf("车型 %s 声明结束握手但未登记 finishResponse 能力", v.VehicleTypeID)
	}
	// 地图版本能力（ACC-R02-03）：零值来源按 NONE 处理，兼容未显式声明的旧构造点；
	// 一旦显式声明就必须自洽，避免“支持但无来源”或事件型带 TTL 的假证据。
	if v.MapRevisionTTL < 0 {
		return fmt.Errorf("车型 %s 地图版本 TTL 不能为负", v.VehicleTypeID)
	}
	source := v.MapRevisionSource
	if source == "" {
		source = MapRevisionSourceNone
	}
	if !v.SupportsMapRevision {
		if source != MapRevisionSourceNone {
			return fmt.Errorf("车型 %s 不支持地图版本时来源必须为 NONE，实际 %q",
				v.VehicleTypeID, source)
		}
		if v.MapRevisionTTL != 0 {
			return fmt.Errorf("车型 %s 不支持地图版本时 TTL 必须为 0，实际 %s",
				v.VehicleTypeID, v.MapRevisionTTL)
		}
		return nil
	}
	switch source {
	case MapRevisionSourceLoadConfirm:
		// 事件型证据：有效期到会话/重启/地图切换，不允许时间 TTL。
		if v.MapRevisionTTL != 0 {
			return fmt.Errorf("车型 %s LOAD_CONFIRM 事件型证据 TTL 必须为 0，实际 %s",
				v.VehicleTypeID, v.MapRevisionTTL)
		}
	case MapRevisionSourceFactsheet:
		// 新鲜 Factsheet 是唯一允许时间 TTL 的来源。
	case MapRevisionSourceNone:
		return fmt.Errorf("车型 %s 声明支持地图版本但来源为 NONE", v.VehicleTypeID)
	default:
		return fmt.Errorf("车型 %s 地图版本来源 %q 非法", v.VehicleTypeID, v.MapRevisionSource)
	}
	return nil
}

// DeviceBinding 是一台车在站点内的协议绑定。站点隔离以 SiteID 为第一键，
// 同名设备在不同站点互不可见。
type DeviceBinding struct {
	SiteID          string
	DeviceID        string
	VehicleTypeID   string
	Manufacturer    string
	VehicleFamily   string
	SerialNumber    string
	FirmwareVersion string
	ProfileRevision string
	Protocol        *ProtocolProfile
	Vehicle         *VehicleProfile
}

// Validate 校验绑定的一致性。
func (b *DeviceBinding) Validate() error {
	if b == nil {
		return fmt.Errorf("设备绑定为空")
	}
	if b.SiteID == "" || b.DeviceID == "" {
		return fmt.Errorf("设备绑定缺少 siteId 或 deviceId")
	}
	if err := b.Protocol.Validate(); err != nil {
		return err
	}
	if err := b.Vehicle.Validate(); err != nil {
		return err
	}
	if b.VehicleTypeID != b.Vehicle.VehicleTypeID {
		return fmt.Errorf("设备 %s 车型 %q 与车型配置 %q 不一致",
			b.DeviceID, b.VehicleTypeID, b.Vehicle.VehicleTypeID)
	}
	if b.Protocol.WireVersion != b.Vehicle.WireVersion {
		return fmt.Errorf("设备 %s 协议版本 %q 与车型 %q 不一致",
			b.DeviceID, b.Protocol.WireVersion, b.Vehicle.WireVersion)
	}
	if b.SerialNumber == "" {
		return fmt.Errorf("设备 %s 缺少 serialNumber", b.DeviceID)
	}
	if b.VehicleFamily == "" {
		b.VehicleFamily = b.Vehicle.TopicFamily
	}
	if b.VehicleFamily == "" {
		return fmt.Errorf("设备 %s 缺少主题车型族", b.DeviceID)
	}
	if b.Manufacturer == "" {
		b.Manufacturer = b.Protocol.Manufacturer
	}
	return nil
}

// Topic 渲染指定主题并校验设备身份占位符。
func (b *DeviceBinding) Topic(ch TopicChannel) (string, error) {
	tpl, err := b.Protocol.Topic.For(ch)
	if err != nil {
		return "", err
	}
	return renderTemplate(tpl, TopicVars{
		SiteID: b.SiteID, Manufacturer: b.Manufacturer,
		VehicleFamily: b.VehicleFamily, SerialNumber: b.SerialNumber,
	})
}

// Policy 返回主题投递策略。
func (b *DeviceBinding) Policy(ch TopicChannel) (ChannelPolicy, error) {
	return b.Protocol.Delivery.For(ch)
}

// ValidateTopic 校验一条入站主题是否精确属于该设备的指定主题类型（VG-12）。
func (b *DeviceBinding) ValidateTopic(topic string, ch TopicChannel) error {
	want, err := b.Topic(ch)
	if err != nil {
		return err
	}
	if topic != want {
		return fmt.Errorf("主题 %q 与设备 %s 的 %s 主题 %q 不一致", topic, b.DeviceID, ch, want)
	}
	return nil
}

// ResolveSerial 解析入站身份字段并执行别名门禁：
//   - serialNumber 与 serialNum 同时存在且值冲突 → 拒绝；
//   - serialNum 仅在协议与车型同时启用别名时接受；
//   - 解析结果必须与设备绑定序列号一致（站点内身份核对）。
func (b *DeviceBinding) ResolveSerial(serialNumber, serialNum string) (string, error) {
	if serialNumber != "" && serialNum != "" && serialNumber != serialNum {
		return "", fmt.Errorf("serialNumber=%q 与 serialNum=%q 冲突",
			serialNumber, serialNum)
	}
	resolved := serialNumber
	if resolved == "" {
		resolved = serialNum
	}
	if serialNum != "" && serialNumber == "" {
		allowed := b.Vehicle.AllowsSerialNumAlias
		for _, alias := range b.Protocol.SerialNumberAliases {
			if alias == "serialNum" {
				allowed = true
			}
		}
		if !allowed {
			return "", fmt.Errorf("设备 %s 未启用 serialNum 别名", b.DeviceID)
		}
	}
	if resolved == "" {
		return "", fmt.Errorf("设备 %s 缺少序列号字段", b.DeviceID)
	}
	if b.SerialNumber != "" && resolved != b.SerialNumber {
		return "", fmt.Errorf("设备序列号 %q 与绑定 %q 不一致", resolved, b.SerialNumber)
	}
	return resolved, nil
}

// SiteConfig 是一个站点的设备与车型集合。同一站点只允许一套同设备绑定；
// 不同站点即使设备 ID 相同也互不影响。
type SiteConfig struct {
	SiteID   string
	Devices  []*DeviceBinding
	Vehicles map[string]*VehicleProfile
}

// Catalog 保存协议配置与站点绑定，是 D11-1 配置查询入口。
type Catalog struct {
	protocols map[string]*ProtocolProfile
	sites     map[string]*SiteConfig
}

// NewCatalog 注册协议配置并校验唯一性。
func NewCatalog(protocols []*ProtocolProfile) (*Catalog, error) {
	c := &Catalog{
		protocols: make(map[string]*ProtocolProfile, len(protocols)),
		sites:     make(map[string]*SiteConfig),
	}
	for _, p := range protocols {
		if err := p.Validate(); err != nil {
			return nil, err
		}
		if _, ok := c.protocols[p.ID]; ok {
			return nil, fmt.Errorf("协议配置 %q 重复", p.ID)
		}
		c.protocols[p.ID] = p
	}
	return c, nil
}

// Protocol 按配置稳定名返回协议配置。
func (c *Catalog) Protocol(id string) (*ProtocolProfile, error) {
	p, ok := c.protocols[id]
	if !ok {
		return nil, fmt.Errorf("未知协议配置 %q", id)
	}
	return p, nil
}

// ProtocolNames 返回全部协议配置名（稳定排序）。
func (c *Catalog) ProtocolNames() []string {
	names := make([]string, 0, len(c.protocols))
	for id := range c.protocols {
		names = append(names, id)
	}
	sort.Strings(names)
	return names
}

// RegisterSite 注册站点设备与车型；重复站点或重复设备 ID 拒绝。
func (c *Catalog) RegisterSite(site SiteConfig) error {
	if site.SiteID == "" {
		return fmt.Errorf("站点配置缺少 siteId")
	}
	if _, ok := c.sites[site.SiteID]; ok {
		return fmt.Errorf("站点 %q 重复注册", site.SiteID)
	}
	registered := make(map[string]*VehicleProfile, len(site.Vehicles))
	for id, v := range site.Vehicles {
		if err := v.Validate(); err != nil {
			return err
		}
		if id != v.VehicleTypeID {
			return fmt.Errorf("站点 %s 车型键 %q 与车型配置 %q 不一致", site.SiteID, id, v.VehicleTypeID)
		}
		registered[id] = v
	}
	devices := make(map[string]*DeviceBinding, len(site.Devices))
	for _, d := range site.Devices {
		if d.SiteID != site.SiteID {
			return fmt.Errorf("设备 %s 站点 %q 与注册站点 %q 不一致", d.DeviceID, d.SiteID, site.SiteID)
		}
		if err := d.Validate(); err != nil {
			return err
		}
		if _, ok := devices[d.DeviceID]; ok {
			return fmt.Errorf("站点 %s 设备 %q 重复", site.SiteID, d.DeviceID)
		}
		if _, ok := c.protocols[d.Protocol.ID]; !ok {
			return fmt.Errorf("设备 %s 协议配置 %q 未注册", d.DeviceID, d.Protocol.ID)
		}
		if existing, ok := registered[d.VehicleTypeID]; ok {
			if existing != d.Vehicle {
				return fmt.Errorf("站点 %s 车型 %q 存在冲突配置", site.SiteID, d.VehicleTypeID)
			}
		} else {
			registered[d.VehicleTypeID] = d.Vehicle
		}
		devices[d.DeviceID] = d
	}
	c.sites[site.SiteID] = &SiteConfig{SiteID: site.SiteID, Devices: site.Devices, Vehicles: registered}
	return nil
}

// Device 按站点与设备 ID 返回绑定；跨站点查询返回未找到，不泄漏其他站点配置。
func (c *Catalog) Device(siteID, deviceID string) (*DeviceBinding, error) {
	site, ok := c.sites[siteID]
	if !ok {
		return nil, fmt.Errorf("站点 %q 未注册", siteID)
	}
	for _, d := range site.Devices {
		if d.DeviceID == deviceID {
			return d, nil
		}
	}
	return nil, fmt.Errorf("站点 %s 未配置设备 %q", siteID, deviceID)
}

// Vehicle 按站点与车型返回配置。
func (c *Catalog) Vehicle(siteID, vehicleTypeID string) (*VehicleProfile, error) {
	site, ok := c.sites[siteID]
	if !ok {
		return nil, fmt.Errorf("站点 %q 未注册", siteID)
	}
	v, ok := site.Vehicles[vehicleTypeID]
	if !ok {
		return nil, fmt.Errorf("站点 %s 未配置车型 %q", siteID, vehicleTypeID)
	}
	return v, nil
}

// DeviceIDs 返回站点内设备 ID（稳定排序）。
func (c *Catalog) DeviceIDs(siteID string) []string {
	site, ok := c.sites[siteID]
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(site.Devices))
	for _, d := range site.Devices {
		ids = append(ids, d.DeviceID)
	}
	sort.Strings(ids)
	return ids
}
