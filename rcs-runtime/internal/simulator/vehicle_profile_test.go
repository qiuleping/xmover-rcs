package simulator

// D13-1-08/09/12 仿真器协议回归（无 broker）：EP 家族主题与单数即时动作、
// state QoS 按 profile、即时动作参数对象/数组兼容与版本兼容、旧订单统计语义。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// newTestVehicle 构造不连 broker 的仿真车辆（发布为空操作，记录器仍生效）。
func newTestVehicle(spec VehicleSpec) (*VehicleSim, *Recorder) {
	rec := NewRecorder(20261218)
	return NewVehicleWithSpec(spec, "rcs/sim", "tcp://127.0.0.1:1", rec, nil), rec
}

// TestVehicleEPTopicsAndStateQoS 覆盖 D13-1-08：EP 2.0.0 车型家族主题、单数
// instantAction，以及 state QoS 取 profile 而非固定 QoS 1。
func TestVehicleEPTopicsAndStateQoS(t *testing.T) {
	ep, _ := newTestVehicle(VehicleSpec{
		ID: "LAB-XQE201-01", Version: "2.0.0", Family: "XQE",
		SerialNumber: "SN-EP-1", StateQoS: -1,
	})
	topics := ep.Topics()
	if topics["order"] != "XQE/v2/EP/SN-EP-1/order" ||
		topics["state"] != "XQE/v2/EP/SN-EP-1/state" ||
		topics["connection"] != "XQE/v2/EP/SN-EP-1/connection" {
		t.Errorf("EP 家族主题错误: %+v", topics)
	}
	if topics["instantActions"] != "XQE/v2/EP/SN-EP-1/instantAction" {
		t.Errorf("EP 即时动作主题必须为单数: %q", topics["instantActions"])
	}
	if topics["instantAction"] != topics["instantActions"] {
		t.Errorf("EP 单数/复数主题键不一致: %+v", topics)
	}
	if ep.stateQoS != 0 {
		t.Errorf("EP state QoS=%d，期望 profile 值 0", ep.stateQoS)
	}

	// 标准版本沿用仿真命名空间（3.0.1 增加 /v3），state QoS 仍按 profile。
	std, _ := newTestVehicle(VehicleSpec{ID: "AGV-30", Version: "3.0.1", StateQoS: -1})
	if got := std.Topics()["order"]; got != "rcs/sim/v3/order/AGV-30" {
		t.Errorf("3.0.1 主题=%q", got)
	}
	if std.stateQoS != 0 {
		t.Errorf("3.0.1 state QoS=%d，期望 profile 值 0（不得固定 QoS 1）", std.stateQoS)
	}
	// 显式覆盖用于构造 QoS1 场景（验证可配置而非固定值）。
	overridden, _ := newTestVehicle(VehicleSpec{ID: "AGV-21", Version: "2.1.0", StateQoS: 1})
	if overridden.stateQoS != 1 {
		t.Errorf("state QoS 覆盖失效: %d", overridden.stateQoS)
	}

	// 设备 ID 推导车型族：LAB-XNA151-01 → XNA；EP 不再强制手写 family。
	derived, _ := newTestVehicle(VehicleSpec{ID: "LAB-XNA151-01", Version: "2.0.0", StateQoS: -1})
	if got := derived.Topics()["order"]; got != "XNA/v2/EP/LAB-XNA151-01/order" {
		t.Errorf("车型族推导错误: %q", got)
	}
}

// TestParseVehiclesEP 覆盖配置解析：接受 2.0.0 与可选 family/serial/QoS。
func TestParseVehiclesEP(t *testing.T) {
	specs, err := parseVehicles("LAB-XQE201-01:2.0.0:XQE:SN-1:0,AGV-21:2.1.0")
	if err != nil {
		t.Fatalf("解析车辆配置失败: %v", err)
	}
	if len(specs) != 2 || specs[0].Version != "2.0.0" || specs[0].Family != "XQE" ||
		specs[0].SerialNumber != "SN-1" || specs[0].StateQoS != 0 {
		t.Errorf("EP 车辆配置解析错误: %+v", specs)
	}
	if specs[1].StateQoS != -1 {
		t.Errorf("缺省 state QoS 应为 profile 默认(-1): %+v", specs[1])
	}
	if _, err := parseVehicles("AGV-1:9.9.9"); err == nil {
		t.Errorf("不支持的协议版本应拒绝")
	}
	if _, err := parseVehicles("AGV-1:2.0.0:XQE:SN:5"); err == nil {
		t.Errorf("非法 state QoS 应拒绝")
	}
}

// countRecords 统计指定类型与对象的事件记录数（Record 不写计数表）。
func countRecords(rec *Recorder, kind, subject string) int {
	n := 0
	for _, r := range rec.Records() {
		if r.Kind == kind && r.Subject == subject {
			n++
		}
	}
	return n
}

// TestVehicleInstantActionShapesAndVersions 覆盖 D13-1-09：对象/数组参数、标准
// actions[] 与扁平帧、版本同主版本兼容；EP 2.0.0 帧不再记 instant_bad。
func TestVehicleInstantActionShapesAndVersions(t *testing.T) {
	veh, rec := newTestVehicle(VehicleSpec{ID: "LAB-XQE201-01", Version: "2.1.0"})
	cases := []struct {
		name    string
		payload string
	}{
		{"扁平-数组参数-2.0.0帧", `{"version":"2.0.0","actionId":"A1","actionType":"cancelOrder","blockingType":"HARD","actionParameters":[{"key":"cancelMode","value":"STOP_AT_NEXT_NODE"}]}`},
		{"扁平-对象参数", `{"version":"2.1.0","actionId":"A2","actionType":"pick","actionParameters":{"station":"P-01"}}`},
		{"标准-actions数组-数组参数", `{"version":"2.0.0","actions":[{"actionId":"A3","actionType":"finishResponse","actionParameters":[{"key":"target","value":["ORDER"]}]}]}`},
	}
	for _, c := range cases {
		veh.handleInstantAction([]byte(c.payload))
	}
	// malformed / 跨主版本必须拒绝并记 instant_bad。
	veh.handleInstantAction([]byte(`{"version":"2.1.0","actionId":"BAD1","actionType":"pick","actionParameters":"oops"}`))
	veh.handleInstantAction([]byte(`{"version":"3.0.1","actionId":"BAD2","actionType":"pick"}`))
	if got := countRecords(rec, "instant_bad", veh.id); got != 2 {
		t.Errorf("instant_bad=%d，期望 2（仅非法参数与跨主版本）", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && rec.Count("action", veh.id) < 3 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := rec.Count("action", veh.id); got != 3 {
		t.Errorf("有效即时动作计数=%d，期望 3", got)
	}

	// 重复 actionId 不重复执行，计 duplicate 而非再执行。
	veh.handleInstantAction([]byte(`{"version":"2.0.0","actionId":"A1","actionType":"cancelOrder"}`))
	if got := rec.Count("duplicate", veh.id); got != 1 {
		t.Errorf("重复即时动作 duplicate=%d，期望 1", got)
	}
}

// TestVehicleOrderUpdateClassification 覆盖 D13-1-12：旧更新号记 stale_order，
// 同更新号才记 duplicate，旧帧不得计为重复。
func TestVehicleOrderUpdateClassification(t *testing.T) {
	veh, rec := newTestVehicle(VehicleSpec{ID: "AGV-21", Version: "2.1.0"})
	payload := func(updateID int) []byte {
		raw, err := json.Marshal(buildOrder("ORDER-1", updateID, "2.1.0"))
		if err != nil {
			t.Fatalf("构造订单失败: %v", err)
		}
		return raw
	}
	veh.handleOrder(payload(1))
	veh.handleOrder(payload(1)) // 同更新号：duplicate
	veh.handleOrder(payload(0)) // 旧更新号：stale_order
	if got := rec.Count("duplicate", veh.id); got != 1 {
		t.Errorf("duplicate=%d，期望 1", got)
	}
	if got := countRecords(rec, "stale_order", veh.id); got != 1 {
		t.Errorf("stale_order=%d，期望 1（旧更新号不得计入 duplicate）", got)
	}
	if got := len(rec.Records()); got == 0 {
		t.Errorf("订单分类未产生记录")
	}
	for _, r := range rec.Records() {
		if r.Kind == "stale_order" && !strings.Contains(r.Detail, "ORDER-1@0") {
			t.Errorf("stale_order 记录内容错误: %+v", r)
		}
	}
}
