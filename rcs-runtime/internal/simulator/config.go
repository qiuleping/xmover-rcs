package simulator

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 仿真器身份默认值：凭据与连接均指向测试环境，生产不可复用。
const (
	defaultSiteID      = "sim-site"
	defaultWMSClientID = "sim-wms-01"
	defaultAPIAddr     = "http://127.0.0.1:8080"
	defaultCBAddr      = "127.0.0.1:19090"
	defaultCtrlAddr    = "127.0.0.1:19091"
	defaultMQTTAddr    = "tcp://127.0.0.1:11883"
	defaultNamespace   = "rcs/sim"
	defaultSeed        = int64(20261216)
	defaultVehicles    = "sim-agv-21:2.1.0,sim-agv-30:3.0.1"
	defaultFacilities  = "door-01:door,elev-01:elevator,roll-01:roller,charge-01:charger," +
		"clift-01:cargoLift:1:ON_EXIT,clift-02:cargoLift:2:TARGET_WRITE"
)

// 支持的 VDA 5050 协议版本（2.0.0 为 XMover 车端网关 EP 线协议）。
const (
	VersionVDA210   = "2.1.0"
	VersionVDA301   = "3.0.1"
	VersionVDAEP200 = "2.0.0"
)

// 支持的设施类型。
const (
	KindDoor      = "door"
	KindElevator  = "elevator"
	KindRoller    = "roller"
	KindCharger   = "charger"
	KindCargoLift = "cargoLift" // 货物提升机（24 §8），与电梯 elevator 独立
)

// VehicleSpec 描述一台仿真车辆：设备 ID、VDA 5050 协议版本，以及 EP 车型
// 家族/序列号、状态 QoS 与已装载地图版本（state.maps[].mapVersion）。
// Family 为空时按设备 ID 推导，StateQoS<0 表示使用 profile 默认投递策略。
type VehicleSpec struct {
	ID           string
	Version      string
	Family       string
	SerialNumber string
	StateQoS     int
	MapVersion   string // 车端声明已装载地图版本（空=不上报 maps，R02 判定回退 UNKNOWN）
	// StateIntervalMs 是周期状态心跳间隔（毫秒）：真实车辆按固定频率上报状态，
	// 核心的定位新鲜度与订单证据依赖持续状态；0 表示不上报。
	StateIntervalMs int
}

// SimConfig 是独立仿真器配置：站点与 WMS 身份、各监听地址、MQTT 与固定种子。
type SimConfig struct {
	SiteID       string
	WMSClientID  string
	APIAddr      string
	CallbackAddr string
	ControlAddr  string
	MQTTAddr     string
	Namespace    string
	Seed         int64
	Vehicles     []VehicleSpec
	Facilities   []string // 元素为 "id:kind"
	CBFailFirst  int      // 回调接收端：前 N 次业务失败
	CBDedup      bool     // 回调接收端：同任务同状态去重入账
}

// LoadConfig 从环境变量加载仿真配置，缺失必填项时报告字段名。
func LoadConfig(getenv func(string) string) (SimConfig, error) {
	cfg := SimConfig{
		SiteID:       envOr(getenv, "RCS_SIM_SITE_ID", defaultSiteID),
		WMSClientID:  envOr(getenv, "RCS_SIM_WMS_CLIENT_ID", defaultWMSClientID),
		APIAddr:      envOr(getenv, "RCS_SIM_API_ADDR", defaultAPIAddr),
		CallbackAddr: envOr(getenv, "RCS_SIM_CB_ADDR", defaultCBAddr),
		ControlAddr:  envOr(getenv, "RCS_SIM_HTTP_ADDR", defaultCtrlAddr),
		MQTTAddr:     envOr(getenv, "RCS_SIM_MQTT_ADDR", defaultMQTTAddr),
		Namespace:    envOr(getenv, "RCS_SIM_NS", defaultNamespace),
	}
	if s := strings.TrimSpace(getenv("RCS_SIM_SEED")); s != "" {
		seed, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return SimConfig{}, fmt.Errorf("配置 RCS_SIM_SEED 非法数值 %q", s)
		}
		cfg.Seed = seed
	} else {
		cfg.Seed = defaultSeed
	}
	var problems []error
	if strings.TrimSpace(cfg.SiteID) == "" {
		problems = append(problems, errors.New("RCS_SIM_SITE_ID is required"))
	}
	if strings.TrimSpace(cfg.ControlAddr) == "" {
		problems = append(problems, errors.New("RCS_SIM_HTTP_ADDR is required"))
	}
	if cfg.MQTTAddr != "" {
		if !strings.HasPrefix(cfg.MQTTAddr, "tcp://") {
			problems = append(problems, errors.New("RCS_SIM_MQTT_ADDR must start with tcp://"))
		}
	}
	vehicles, err := parseVehicles(envOr(getenv, "RCS_SIM_VEHICLES", defaultVehicles))
	if err != nil {
		problems = append(problems, err)
	}
	cfg.Vehicles = vehicles
	// R02：仿真车声明已装载地图版本（与激活清单 mapRevision 一致时订单才可判成功）。
	if mv := strings.TrimSpace(getenv("RCS_SIM_MAP_VERSION")); mv != "" {
		for i := range cfg.Vehicles {
			cfg.Vehicles[i].MapVersion = mv
		}
	}
	// 周期状态心跳间隔（毫秒，默认 2000；0 关闭）。
	interval := envInt(getenv, "RCS_SIM_STATE_INTERVAL_MS", 2000)
	if interval < 0 {
		problems = append(problems, errors.New("RCS_SIM_STATE_INTERVAL_MS must be >= 0"))
	}
	for i := range cfg.Vehicles {
		cfg.Vehicles[i].StateIntervalMs = interval
	}
	facilities, err := parseFacilities(envOr(getenv, "RCS_SIM_FACILITIES", defaultFacilities))
	if err != nil {
		problems = append(problems, err)
	}
	cfg.Facilities = facilities
	cfg.CBFailFirst = envInt(getenv, "RCS_SIM_CB_FAIL_FIRST", 0)
	if cfg.CBFailFirst < 0 {
		problems = append(problems, errors.New("RCS_SIM_CB_FAIL_FIRST must be >= 0"))
	}
	cfg.CBDedup = envBool(getenv, "RCS_SIM_CB_DEDUP", true)
	if len(problems) > 0 {
		return SimConfig{}, errors.Join(problems...)
	}
	return cfg, nil
}

// parseVehicles 解析车辆清单：id:version[:family[:serial[:stateQoS]]]。
// family/serial 为空时按设备 ID 推导，stateQoS 缺省按 profile 投递策略。
func parseVehicles(s string) ([]VehicleSpec, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []VehicleSpec
	for _, item := range strings.Split(s, ",") {
		parts := strings.SplitN(strings.TrimSpace(item), ":", 5)
		if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("车辆配置 %q 应为 id:version[:family[:serial[:stateQoS]]]", item)
		}
		id := strings.TrimSpace(parts[0])
		version := strings.TrimSpace(parts[1])
		if version != VersionVDA210 && version != VersionVDA301 && version != VersionVDAEP200 {
			return nil, fmt.Errorf("车辆 %s 协议版本 %q 不支持（仅 2.1.0/3.0.1/2.0.0）", id, version)
		}
		spec := VehicleSpec{ID: id, Version: version, StateQoS: -1}
		if len(parts) >= 3 {
			spec.Family = strings.TrimSpace(parts[2])
		}
		if len(parts) >= 4 {
			spec.SerialNumber = strings.TrimSpace(parts[3])
		}
		if len(parts) >= 5 && strings.TrimSpace(parts[4]) != "" {
			qos, err := strconv.Atoi(strings.TrimSpace(parts[4]))
			if err != nil || qos < 0 || qos > 2 {
				return nil, fmt.Errorf("车辆 %s stateQoS %q 非法（0/1/2）", id, parts[4])
			}
			spec.StateQoS = qos
		}
		out = append(out, spec)
	}
	return out, nil
}

// parseFacilities 解析 "id:kind[:channel[:moveTrigger]]" 设施清单。
// channel/moveTrigger 仅 cargoLift 可用（24 §8.1/§8.3），非法值直接拒绝启动。
func parseFacilities(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	for _, item := range strings.Split(s, ",") {
		parts := strings.Split(strings.TrimSpace(item), ":")
		if len(parts) < 2 || len(parts) > 4 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("设施配置 %q 应为 id:kind[:channel[:moveTrigger]]", item)
		}
		id := strings.TrimSpace(parts[0])
		kind := strings.TrimSpace(parts[1])
		switch kind {
		case KindDoor, KindElevator, KindRoller, KindCharger:
			if len(parts) > 2 {
				return nil, fmt.Errorf("设施 %s 类型 %s 不支持 channel/moveTrigger", id, kind)
			}
			out = append(out, id+":"+kind)
		case KindCargoLift:
			channel, moveTrigger := 1, MoveTriggerOnExit
			if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
				n, err := strconv.Atoi(strings.TrimSpace(parts[2]))
				if err != nil || n < 1 || n > CargoLiftChannelMax {
					return nil, fmt.Errorf("设施 %s 提升机通道 %q 非法（1–%d）", id, parts[2], CargoLiftChannelMax)
				}
				channel = n
			}
			if len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
				moveTrigger = strings.TrimSpace(parts[3])
			}
			if moveTrigger != MoveTriggerOnExit && moveTrigger != MoveTriggerTargetWrite {
				return nil, fmt.Errorf("设施 %s moveTrigger %q 非法（%s/%s）",
					id, moveTrigger, MoveTriggerOnExit, MoveTriggerTargetWrite)
			}
			out = append(out, fmt.Sprintf("%s:%s:%d:%s", id, kind, channel, moveTrigger))
		default:
			return nil, fmt.Errorf("设施 %s 类型 %q 不支持（door/elevator/roller/charger/cargoLift）", id, kind)
		}
	}
	return out, nil
}

// envOr 返回环境变量值或默认值。
func envOr(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

// envInt 解析整型环境变量，非法返回 0。
func envInt(getenv func(string) string, key string, def int) int {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// envBool 解析布尔环境变量，非法返回默认值。
func envBool(getenv func(string) string, key string, def bool) bool {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}
