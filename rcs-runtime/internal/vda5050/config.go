package vda5050

// rcs-vda5050 配置（D11）：站点、gRPC 监听、MQTT broker、主题命名空间与
// 车辆清单。每台车绑定品牌/车型/固件与协议版本，能力矩阵按型号配置，
// 现场型号数据由 D20 联调冻结（04机器人与设施接入.md §1）。

import (
	"fmt"
	"strconv"
	"strings"
)

// 默认值：broker 指向开发编排（deploy/compose.dev.yaml），命名空间与仿真器一致。
const (
	defaultMQTTAddr   = "tcp://127.0.0.1:11883"
	defaultNamespace  = "rcs/sim"
	defaultVehicles   = "AGV-21:2.1.0:sim-agv,AGV-30:3.0.1:sim-agv"
	defaultStaleAfter = 30 // 秒：超过无状态反馈视为离线
	// 类型化订单能力默认开启：新适配器签发点边动作与序号字段；旧车型在
	// RCS_VDA_TYPED_ORDER=0 时降级为只接受基础订单（fail-closed）。
	defaultTypedOrder         = true
	defaultTypedOrderFeatures = "edge_actions,reverse_travel,order_actions"
)

// ActionCapability 是设备支持的动作能力（动作类型 → 参数 Schema）。
type ActionCapability struct {
	ActionType      string
	ParameterSchema string
	CanQueryResult  bool
	CanDeduplicate  bool
}

// VehicleConfig 描述一台接入车辆。
type VehicleConfig struct {
	ID           string // 内部设备 ID（RCS 侧稳定标识）
	Protocol     string // 2.1.0 / 3.0.1 / 2.0.0（XMover EP）
	Model        string // 品牌/车型/固件组合标识
	Actions      []ActionCapability
	MapRevisions []string // 已核验的地图版本
	// SupportsTypedOrder 是类型化订单能力位（S4）：false 时只接受基础订单，
	// 含点边动作/起始序号/释放边界/业务阶段的订单必须拒绝（fail-closed）。
	SupportsTypedOrder bool
	// TypedOrderFeatures 声明已签收的类型化能力（edge_actions/reverse_travel/order_actions）。
	TypedOrderFeatures []string
	// VehicleType 是网关车型配置键（空时回退 Model）；对应 Factsheet 能力配置。
	VehicleType string
	// SerialNumber 是车端序列号（空时回退设备 ID）。
	SerialNumber string
	// Manufacturer 是标准主题与报文头厂商标识（空时取 profile 默认）。
	Manufacturer string
	// VehicleFamily 是 EP 主题车型族（空时取车型配置 TopicFamily）。
	VehicleFamily string
}

// OrderContractMode 是订单契约兼容窗口的站点开关（23Q0 §3）。
//
//	observe（默认）：记录“本应拒绝/本应转对账”的证据不足判定，业务处置保持旧行为；
//	enforce：证据不足即冻结对账（由核心按站点开关执行，见 core.WorkerConfig）。
//
// 注意：协议层的订单成功判定不随该开关放宽——证据不足一律 EXECUTION_UNKNOWN
// 是契约层的无条件收紧（23Q0 §2.1），开关只影响业务处置语义。
type OrderContractMode string

const (
	// OrderContractObserve 是默认模式。
	OrderContractObserve OrderContractMode = "observe"
	// OrderContractEnforce 是按新语义拒绝/冻结的模式。
	OrderContractEnforce OrderContractMode = "enforce"
)

// ParseOrderContractMode 解析站点开关；空值取默认 observe，非法取值报错。
func ParseOrderContractMode(raw string) (OrderContractMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(OrderContractObserve):
		return OrderContractObserve, nil
	case string(OrderContractEnforce):
		return OrderContractEnforce, nil
	default:
		return "", fmt.Errorf("RCS_ORDER_CONTRACT_MODE=%q 非法，取值 observe 或 enforce", raw)
	}
}

// Config 是 rcs-vda5050 进程配置。
type Config struct {
	SiteID     string
	GRPCAddr   string
	MQTTAddr   string
	Namespace  string
	StaleAfter int // 秒：超过无状态反馈视为离线
	Vehicles   []VehicleConfig
	// TopicLayout 是主题布局：sim（开发/仿真命名空间）或 profile（现场模板）。
	TopicLayout string
	// OrderContractMode 是订单契约站点开关（observe / enforce，缺省 observe）。
	OrderContractMode OrderContractMode
}

// LoadConfig 从环境变量加载：RCS_VDA_SITE_ID 与 RCS_VDA_GRPC_ADDR 必填。
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		SiteID:     getenv("RCS_VDA_SITE_ID"),
		GRPCAddr:   getenv("RCS_VDA_GRPC_ADDR"),
		MQTTAddr:   envOr(getenv, "RCS_VDA_MQTT_ADDR", defaultMQTTAddr),
		StaleAfter: envInt(getenv, "RCS_VDA_STALE_AFTER", defaultStaleAfter),
	}
	if cfg.SiteID == "" {
		return Config{}, fmt.Errorf("缺少必填配置 RCS_VDA_SITE_ID")
	}
	if cfg.GRPCAddr == "" {
		return Config{}, fmt.Errorf("缺少必填配置 RCS_VDA_GRPC_ADDR")
	}
	cfg.Namespace = envOr(getenv, "RCS_VDA_NS", defaultNamespace)
	cfg.TopicLayout = strings.ToLower(envOr(getenv, "RCS_VDA_TOPIC_LAYOUT", topicLayoutSim))
	if cfg.TopicLayout != topicLayoutSim && cfg.TopicLayout != topicLayoutProfile {
		return Config{}, fmt.Errorf("RCS_VDA_TOPIC_LAYOUT=%q 非法，取值 sim 或 profile", cfg.TopicLayout)
	}
	mode, err := ParseOrderContractMode(getenv("RCS_ORDER_CONTRACT_MODE"))
	if err != nil {
		return Config{}, err
	}
	cfg.OrderContractMode = mode
	typedOrder := envBool(getenv, "RCS_VDA_TYPED_ORDER", defaultTypedOrder)
	typedFeatures := splitFeatures(envOr(getenv, "RCS_VDA_TYPED_FEATURES", defaultTypedOrderFeatures))
	vehicleTypes := envMap(getenv, "RCS_VDA_VEHICLE_TYPES")
	serials := envMap(getenv, "RCS_VDA_VEHICLE_SERIALS")
	families := envMap(getenv, "RCS_VDA_VEHICLE_FAMILIES")

	vehicles := envOr(getenv, "RCS_VDA_VEHICLES", defaultVehicles)
	for _, v := range strings.Split(vehicles, ",") {
		parts := strings.Split(v, ":")
		if len(parts) < 2 {
			return Config{}, fmt.Errorf("车辆配置 %q 非法，需要 id:version[:model]", v)
		}
		id, ver := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if id == "" {
			return Config{}, fmt.Errorf("车辆配置缺少设备 ID")
		}
		if ver != VersionVDA210 && ver != VersionVDA301 && ver != VersionVDAEP200 {
			return Config{}, fmt.Errorf("车辆 %s 协议版本 %s 不支持", id, ver)
		}
		model := ""
		if len(parts) >= 3 {
			model = strings.TrimSpace(parts[2])
		}
		cfg.Vehicles = append(cfg.Vehicles, VehicleConfig{
			ID:                 id,
			Protocol:           ver,
			Model:              model,
			VehicleType:        vehicleTypes[id],
			SerialNumber:       serials[id],
			VehicleFamily:      families[id],
			Actions:            defaultActions(ver),
			MapRevisions:       []string{"map-sim"},
			SupportsTypedOrder: typedOrder,
			TypedOrderFeatures: typedFeatures,
		})
	}
	return cfg, nil
}

// defaultActions 返回该协议版本的默认能力矩阵（D20 按现场车型逐项确认）。
func defaultActions(version string) []ActionCapability {
	return []ActionCapability{
		{ActionType: "robotOrder", ParameterSchema: "rcs.robot.order.v1", CanQueryResult: true, CanDeduplicate: true},
		{ActionType: "robotAction", ParameterSchema: "rcs.robot.action.v1", CanQueryResult: true, CanDeduplicate: true},
		{ActionType: "prepareRobotMap", ParameterSchema: "rcs.robot.prepare_map.v1", CanQueryResult: true, CanDeduplicate: false},
	}
}

// envOr 读取环境变量；空值时返回默认。
func envOr(getenv func(string) string, key, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return def
}

// envInt 读取整数环境变量；非法或缺省返回默认。
func envInt(getenv func(string) string, key string, def int) int {
	if v, err := strconv.Atoi(getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

// envBool 读取布尔能力开关；未配置返回默认，显式 "0"/"false"/"off" 关闭。
func envBool(getenv func(string) string, key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(key))) {
	case "":
		return def
	case "0", "false", "off", "no":
		return false
	case "1", "true", "on", "yes":
		return true
	default:
		return def
	}
}

// splitFeatures 解析逗号分隔的类型化能力清单（空项忽略）。
func splitFeatures(raw string) []string {
	var out []string
	for _, f := range strings.Split(raw, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// envMap 解析 id=value,... 形式的设备属性映射（空项忽略）。
func envMap(getenv func(string) string, key string) map[string]string {
	raw := strings.TrimSpace(getenv(key))
	out := make(map[string]string)
	if raw == "" {
		return out
	}
	for _, item := range strings.Split(raw, ",") {
		parts := strings.SplitN(item, "=", 2)
		if len(parts) != 2 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if id != "" && value != "" {
			out[id] = value
		}
	}
	return out
}
