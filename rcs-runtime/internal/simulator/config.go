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
	defaultFacilities  = "door-01:door,elev-01:elevator,roll-01:roller,charge-01:charger"
)

// 支持的 VDA 5050 协议版本。
const (
	VersionVDA210 = "2.1.0"
	VersionVDA301 = "3.0.1"
)

// 支持的设施类型。
const (
	KindDoor     = "door"
	KindElevator = "elevator"
	KindRoller   = "roller"
	KindCharger  = "charger"
)

// VehicleSpec 描述一台仿真车辆：设备 ID 与 VDA 5050 协议版本。
type VehicleSpec struct {
	ID      string
	Version string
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

// parseVehicles 解析 "id:version,id:version" 车辆清单。
func parseVehicles(s string) ([]VehicleSpec, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []VehicleSpec
	for _, item := range strings.Split(s, ",") {
		parts := strings.SplitN(strings.TrimSpace(item), ":", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("车辆配置 %q 应为 id:version", item)
		}
		version := strings.TrimSpace(parts[1])
		if version != VersionVDA210 && version != VersionVDA301 {
			return nil, fmt.Errorf("车辆 %s 协议版本 %q 不支持（仅 2.1.0/3.0.1）", parts[0], version)
		}
		out = append(out, VehicleSpec{ID: strings.TrimSpace(parts[0]), Version: version})
	}
	return out, nil
}

// parseFacilities 解析 "id:kind,id:kind" 设施清单。
func parseFacilities(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	for _, item := range strings.Split(s, ",") {
		parts := strings.SplitN(strings.TrimSpace(item), ":", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("设施配置 %q 应为 id:kind", item)
		}
		kind := strings.TrimSpace(parts[1])
		switch kind {
		case KindDoor, KindElevator, KindRoller, KindCharger:
			out = append(out, strings.TrimSpace(parts[0])+":"+kind)
		default:
			return nil, fmt.Errorf("设施 %s 类型 %q 不支持（door/elevator/roller/charger）", parts[0], kind)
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
