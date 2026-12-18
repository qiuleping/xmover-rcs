package gateway

// D11-3 状态归一化测试：EP `state` 字段映射、嵌套 state 对象、serialNum
// 别名、batteryState.charging 充电证据与未知语义保留。

import (
	"testing"
)

func TestNormalizeEPState(t *testing.T) {
	device := epDevice(t, "XQE201CE", profileEPSerialNum, "LAB-XQE201CE-01")
	payload := []byte(`{
	  "headerId": 7,
	  "timestamp": "2026-12-17T08:00:10.000Z",
	  "version": "2.0.0",
	  "manufacturer": "EP",
	  "serialNum": "LAB-XQE201CE-01",
	  "orderId": "XQE201CE-ORDER-1",
	  "orderUpdateId": 1,
	  "state": "CHARGING",
	  "driving": false,
	  "agvPosition": {"x": 2, "y": 0, "theta": 0, "mapId": "LAB-F1", "positionInitialized": true},
	  "batteryState": {"batteryCharge": 55.5, "charging": true},
	  "load": {"loadState": "EMPTY", "loads": []},
	  "actionStates": [{"actionId": "CE-CHARGE-1", "actionStatus": "RUNNING"}]
	}`)
	got, err := NormalizeState(payload, device, nil)
	if err != nil {
		t.Fatalf("状态归一化失败: %v", err)
	}
	if got.Category != StateCharging || got.RawState != "CHARGING" {
		t.Errorf("state 映射错误: %s/%s", got.Category, got.RawState)
	}
	if got.SerialNumber != "LAB-XQE201CE-01" {
		t.Errorf("serialNum 别名解析错误: %s", got.SerialNumber)
	}
	if got.Driving {
		t.Errorf("行驶状态错误: %v", got.Driving)
	}
	if got.Position == nil || !got.Position.Initialized || got.Position.MapID != "LAB-F1" {
		t.Errorf("位姿归一化错误: %+v", got.Position)
	}
	if got.Battery == nil || got.Battery.SocPercent == nil || *got.Battery.SocPercent != 55.5 {
		t.Errorf("电池归一化错误: %+v", got.Battery)
	}
	if got.Charging.Charging == nil || !*got.Charging.Charging ||
		!got.Charging.Active || got.Charging.CompletionCandidate {
		t.Errorf("充电中证据错误: %+v", got.Charging)
	}
	if got.Dispatchable {
		t.Errorf("充电中不应可派发")
	}
	if got.ActionStates["CE-CHARGE-1"] != "RUNNING" {
		t.Errorf("动作进度丢失: %+v", got.ActionStates)
	}
	if got.Load == nil || got.Load.State != "EMPTY" {
		t.Errorf("载荷归一化错误: %+v", got.Load)
	}

	// 充电停止：batteryState.charging=false 作为完成候选，但仍需任务反证。
	stopped := []byte(`{
	  "headerId": 8, "version": "2.0.0", "serialNum": "LAB-XQE201CE-01",
	  "state": "IDLE", "batteryState": {"batteryCharge": 92, "charging": false}
	}`)
	next, err := NormalizeState(stopped, device, got)
	if err != nil {
		t.Fatalf("状态归一化失败: %v", err)
	}
	if !next.Charging.CompletionCandidate || next.Charging.Basis != "CHARGING_STOPPED" {
		t.Errorf("充电停止应生成完成候选: %+v", next.Charging)
	}
	if !next.Charging.RequiresTaskEvidence {
		t.Errorf("充电完成候选仍必须要求任务证据")
	}
	if !next.Dispatchable {
		t.Errorf("空闲且无故障时应可派发: %+v", next)
	}
}

func TestNormalizeNestedStateObject(t *testing.T) {
	device := epDevice(t, "XNA151-16", profileEP, "LAB-XNA151-01")
	payload := []byte(`{
	  "headerId": 9,
	  "version": "2.0.0",
	  "serialNumber": "LAB-XNA151-01",
	  "state": {
	    "state": "MOVING",
	    "driving": true,
	    "orderId": "XNA151-ORDER-1",
	    "orderUpdateId": 1,
	    "nodePosition": {"x": 1.5, "y": 0, "theta": 0.1, "mapId": "LAB-F1"}
	  }
	}`)
	got, err := NormalizeState(payload, device, nil)
	if err != nil {
		t.Fatalf("嵌套 state 归一化失败: %v", err)
	}
	if got.Category != StateMoving || !got.Driving {
		t.Errorf("嵌套 state 映射错误: %s/%v", got.Category, got.Driving)
	}
	if got.OrderID != "XNA151-ORDER-1" || got.OrderUpdateID != 1 {
		t.Errorf("嵌套订单字段丢失: %+v", got)
	}
	if got.Position == nil || got.Position.X != 1.5 {
		t.Errorf("嵌套位姿丢失: %+v", got.Position)
	}
	if got.Load != nil {
		t.Errorf("缺省载荷不应解释为空载: %+v", got.Load)
	}
	if !containsWarning(got.Warnings, "LOAD_UNKNOWN_EMPTY_ARRAY") {
		t.Errorf("缺省载荷应保留未知告警: %+v", got.Warnings)
	}
	if got.Dispatchable {
		t.Errorf("行驶中不应可派发")
	}
}

func TestNormalizeStandardState(t *testing.T) {
	device := testDevice(t, "LAB", "AGV-210", "LAB-VDA210", "LAB", "LAB",
		mustProtocol(t, profileVDA210), standardVehicle("LAB-VDA210", WireVDA210))
	payload := []byte(`{
	  "headerId": 3, "version": "2.1.0", "orderId": "LAB-210-O1", "orderUpdateId": 1,
	  "driving": false, "operatingMode": "AUTOMATIC",
	  "agvPosition": {"x": 2, "y": 0, "theta": 0, "mapId": "LAB-F1"},
	  "batteryState": 87.5,
	  "actionStates": [{"actionId": "A1", "actionStatus": "FINISHED"}],
	  "load": {"loadState": "PRESENT", "loads": [{"loadId": "L1", "loadType": "PALLET", "weight": 100}]}
	}`)
	got, err := NormalizeState(payload, device, nil)
	if err != nil {
		t.Fatalf("标准状态归一化失败: %v", err)
	}
	if got.Category != StateIdle {
		t.Errorf("标准状态应按显式字段推导 IDLE: %s", got.Category)
	}
	if got.Battery == nil || got.Battery.SocPercent == nil || *got.Battery.SocPercent != 87.5 {
		t.Errorf("数字型 batteryState 解析错误: %+v", got.Battery)
	}
	if got.Charging.Reported || got.Charging.CompletionCandidate {
		t.Errorf("标准电池字段不含 charging，不应生成充电证据: %+v", got.Charging)
	}
	if got.Load == nil || got.Load.LoadID != "L1" || got.Load.WeightKg == nil {
		t.Errorf("载荷归一化错误: %+v", got.Load)
	}
	if got.Position == nil || got.Position.X != 2 {
		t.Errorf("位姿归一化错误: %+v", got.Position)
	}
	if !got.Dispatchable {
		t.Errorf("空闲标准车应可派发: %+v", got)
	}

	// 版本不符拒绝。
	bad := []byte(`{"headerId":4,"version":"3.0.1","serialNumber":"LAB-VDA210"}`)
	if _, err := NormalizeState(bad, device, nil); err == nil {
		t.Errorf("版本不符应拒绝")
	}
	// 身份不符/别名未启用拒绝。
	alias := epDevice(t, "XQE201", profileEP, "LAB-XQE201-01")
	if _, err := NormalizeState([]byte(`{"headerId":1,"version":"2.0.0","serialNum":"LAB-XQE201-01","state":"IDLE"}`), alias, nil); err == nil {
		t.Errorf("未启用 serialNum 别名应拒绝")
	}
}

func containsWarning(warnings []string, want string) bool {
	for _, w := range warnings {
		if w == want {
			return true
		}
	}
	return false
}
