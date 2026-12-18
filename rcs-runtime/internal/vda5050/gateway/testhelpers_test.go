package gateway

// 协议层测试公共构造：站点设备、标准/EP 车型与夹具目录定位。
// 夹具直接读取 rcs-architecture/testdata/vda5050-gateway，保证配置与文档同源。

import (
	"os"
	"path/filepath"
	"testing"
)

// fixtureDir 向上查找仓库内的固定报文目录。
func fixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("取工作目录失败: %v", err)
	}
	for i := 0; i < 8; i++ {
		candidate := filepath.Join(dir, "rcs-architecture", "testdata", "vda5050-gateway")
		if _, err := os.Stat(filepath.Join(candidate, "manifest.json")); err == nil {
			return candidate
		}
		dir = filepath.Dir(dir)
	}
	t.Fatalf("未找到 rcs-architecture/testdata/vda5050-gateway")
	return ""
}

// mustProtocol 按配置名取协议配置。
func mustProtocol(t *testing.T, id string) *ProtocolProfile {
	t.Helper()
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("构造默认协议配置失败: %v", err)
	}
	p, err := catalog.Protocol(id)
	if err != nil {
		t.Fatalf("取协议配置 %s 失败: %v", id, err)
	}
	return p
}

// defaultVehicle 取内置四车型配置。
func defaultVehicle(t *testing.T, vehicleTypeID string) *VehicleProfile {
	t.Helper()
	v, ok := DefaultVehicleProfiles()[vehicleTypeID]
	if !ok {
		t.Fatalf("未找到车型 %s", vehicleTypeID)
	}
	return v
}

// standardVehicle 为固定夹具构造标准版本车型（LAB 假车）。
func standardVehicle(vehicleTypeID string, version WireVersion) *VehicleProfile {
	return &VehicleProfile{
		VehicleTypeID: vehicleTypeID, TopicFamily: "LAB", Manufacturer: "LAB",
		WireVersion: version, FactsheetStatus: FactsheetCandidate,
		Actions: []VehicleAction{
			{ActionType: "stateRequest", Scope: ScopeInstant, BlockingType: "NONE"},
		},
	}
}

// testDevice 构造并校验设备绑定。
func testDevice(t *testing.T, siteID, deviceID, serial, family, manufacturer string,
	protocol *ProtocolProfile, vehicle *VehicleProfile) *DeviceBinding {
	t.Helper()
	d := &DeviceBinding{
		SiteID: siteID, DeviceID: deviceID, VehicleTypeID: vehicle.VehicleTypeID,
		Manufacturer: manufacturer, VehicleFamily: family, SerialNumber: serial,
		FirmwareVersion: "fixture", ProfileRevision: "fixture",
		Protocol: protocol, Vehicle: vehicle,
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("设备绑定校验失败: %v", err)
	}
	return d
}

// epDevice 构造 EP 车型设备。
func epDevice(t *testing.T, vehicleTypeID, profileID, serial string) *DeviceBinding {
	t.Helper()
	v := defaultVehicle(t, vehicleTypeID)
	return testDevice(t, "LAB", "LAB-"+vehicleTypeID, serial, v.TopicFamily, "EP",
		mustProtocol(t, profileID), v)
}
