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
	Protocol     string // 2.1.0 / 3.0.1
	Model        string // 品牌/车型/固件组合标识
	Actions      []ActionCapability
	MapRevisions []string // 已核验的地图版本
}

// Config 是 rcs-vda5050 进程配置。
type Config struct {
	SiteID     string
	GRPCAddr   string
	MQTTAddr   string
	Namespace  string
	StaleAfter int // 秒：超过无状态反馈视为离线
	Vehicles   []VehicleConfig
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
		if ver != VersionVDA210 && ver != VersionVDA301 {
			return Config{}, fmt.Errorf("车辆 %s 协议版本 %s 不支持", id, ver)
		}
		model := ""
		if len(parts) >= 3 {
			model = strings.TrimSpace(parts[2])
		}
		cfg.Vehicles = append(cfg.Vehicles, VehicleConfig{
			ID:           id,
			Protocol:     ver,
			Model:        model,
			Actions:      defaultActions(ver),
			MapRevisions: []string{"map-sim"},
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
