// D07 独立仿真器集成测试：真 PG 与嵌入式 MQTT broker 验证
// WMS 驱动/回调接收端、VDA 5050 车辆、设施模拟与故障注入的可重放行为。
package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	mochiserver "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/simulator"
)

// startBroker 启动嵌入式 MQTT broker（允许全部连接），返回 broker 地址。
func startBroker(t *testing.T) string {
	t.Helper()
	svr := mochiserver.New(&mochiserver.Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := svr.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatalf("注册 AllowHook 失败: %v", err)
	}
	l := listeners.NewTCP(listeners.Config{ID: "test", Address: "127.0.0.1:0"})
	if err := svr.AddListener(l); err != nil {
		t.Fatalf("添加监听失败: %v", err)
	}
	go func() { _ = svr.Serve() }()
	t.Cleanup(func() { _ = svr.Close() })
	return "tcp://" + l.Address()
}

// msgCapture 收集订阅到的 MQTT 消息。
type msgCapture struct {
	mu   sync.Mutex
	msgs []mqtt.Message
}

func (c *msgCapture) handler(_ mqtt.Client, m mqtt.Message) {
	c.mu.Lock()
	c.msgs = append(c.msgs, m)
	c.mu.Unlock()
}

func (c *msgCapture) all() []mqtt.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]mqtt.Message, len(c.msgs))
	copy(out, c.msgs)
	return out
}

// subscribe 连接 broker 并订阅主题。
func subscribe(t *testing.T, broker, clientID string, topics ...string) (*msgCapture, mqtt.Client) {
	t.Helper()
	c := &msgCapture{}
	opts := mqtt.NewClientOptions().
		AddBroker(broker).SetClientID(clientID).SetConnectTimeout(5 * time.Second)
	cl := mqtt.NewClient(opts)
	tok := cl.Connect()
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("订阅客户端连接失败: %v", tok.Error())
	}
	t.Cleanup(func() { cl.Disconnect(50) })
	for _, topic := range topics {
		tok := cl.Subscribe(topic, 1, c.handler)
		if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("订阅 %s 失败: %v", topic, tok.Error())
		}
	}
	return c, cl
}

// newSim 构造仿真器：嵌入式 broker + 随机端口监听，返回仿真器与 broker 地址。
func newSim(t *testing.T, vehicles []simulator.VehicleSpec, failFirst int, dedup bool) (*simulator.Simulator, string) {
	return newSimAt(t, vehicles, failFirst, dedup, "http://127.0.0.1:9")
}

// newSimAt 构造仿真器并指定 WMS 驱动目标地址（闭环测试指向真实网关）。
func newSimAt(t *testing.T, vehicles []simulator.VehicleSpec, failFirst int, dedup bool, apiAddr string) (*simulator.Simulator, string) {
	t.Helper()
	broker := startBroker(t)
	cfg := simulator.SimConfig{
		SiteID:       "sim-site",
		WMSClientID:  "sim-wms-01",
		APIAddr:      apiAddr,
		CallbackAddr: "127.0.0.1:0",
		ControlAddr:  "127.0.0.1:0",
		MQTTAddr:     broker,
		Namespace:    "rcs/sim",
		Seed:         20261216,
		Vehicles:     vehicles,
		Facilities: []string{
			"door-01:door", "elev-01:elevator", "roll-01:roller", "charge-01:charger",
		},
		CBFailFirst: failFirst,
		CBDedup:     dedup,
	}
	sim := simulator.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := sim.Start(context.Background()); err != nil {
		t.Fatalf("仿真器启动失败: %v", err)
	}
	t.Cleanup(func() { sim.Stop(context.Background()) })
	return sim, broker
}

// waitOnline 等待车辆发布连接 ONLINE。
func waitOnline(t *testing.T, sim *simulator.Simulator, vehicleID string) {
	t.Helper()
	if !waitFor(t, 5*time.Second, func() bool { return hasConnRecord(sim, vehicleID, "ONLINE") }) {
		t.Fatalf("车辆 %s 未上线", vehicleID)
	}
}

// waitFor 轮询条件。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// vehicleActions 返回车辆物理动作计数。
func vehicleActions(sim *simulator.Simulator, id string) int64 {
	v, ok := sim.Vehicle(id)
	if !ok {
		return -1
	}
	return v.Status()["actions"].(int64)
}

// vehicleOrder 返回车辆最近执行订单。
func vehicleOrder(sim *simulator.Simulator, id string) string {
	v, ok := sim.Vehicle(id)
	if !ok {
		return ""
	}
	return v.Status()["orderId"].(string)
}

// hasConnRecord 检查车辆连接记录存在指定状态。
func hasConnRecord(sim *simulator.Simulator, vehicleID, state string) bool {
	for _, r := range sim.Records() {
		if r.Kind == "connection" && r.Subject == vehicleID && r.Detail == state {
			return true
		}
	}
	return false
}

// publishOrderRaw 用独立客户端向订单主题发布订单报文。
func publishOrderRaw(t *testing.T, broker, topic string, payload any) {
	t.Helper()
	opts := mqtt.NewClientOptions().AddBroker(broker).SetClientID("test-pub").
		SetConnectTimeout(5 * time.Second)
	cl := mqtt.NewClient(opts)
	tok := cl.Connect()
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("发布客户端连接失败: %v", tok.Error())
	}
	defer cl.Disconnect(50)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化订单失败: %v", err)
	}
	pub := cl.Publish(topic, 1, false, raw)
	if !pub.WaitTimeout(5*time.Second) || pub.Error() != nil {
		t.Fatalf("发布订单失败: %v", pub.Error())
	}
}

// stateMsgs 从订阅消息中解析状态报文。
func stateMsgs(t *testing.T, msgs []mqtt.Message) []simulator.StatePayload {
	t.Helper()
	var out []simulator.StatePayload
	for _, m := range msgs {
		var st simulator.StatePayload
		if err := json.Unmarshal(m.Payload(), &st); err != nil {
			t.Fatalf("解析状态报文失败: %v", err)
		}
		out = append(out, st)
	}
	return out
}

// TestSimVehicleVDA210Execution 验证 2.1.0 车辆：订单执行、状态推进与动作计数。
func TestSimVehicleVDA210Execution(t *testing.T) {
	sim, broker := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")
	cap, _ := subscribe(t, broker, "sub-21", "rcs/sim/state/+", "rcs/sim/connection/+")

	order := simulator.OrderMessageFor(simulator.VersionVDA210, "SIM-T-1", 1, "load")
	publishOrderRaw(t, broker, "rcs/sim/order/sim-agv-21", order)

	if !waitFor(t, 5*time.Second, func() bool { return vehicleActions(sim, "sim-agv-21") >= 1 }) {
		t.Fatalf("车辆未执行动作")
	}
	// 状态报文在 state 主题且版本正确；动作计数为 1。
	if !waitFor(t, 5*time.Second, func() bool {
		for _, st := range stateMsgs(t, cap.all()) {
			if st.OrderId == "SIM-T-1" && st.Version == "2.1.0" && st.Finished() {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("未收到 2.1.0 终态报文: %+v", stateMsgs(t, cap.all()))
	}
	if n := vehicleActions(sim, "sim-agv-21"); n != 1 {
		t.Errorf("物理动作计数 %d，期望 1", n)
	}
	// 连接报文 ON。
	if !hasConnRecord(sim, "sim-agv-21", "ONLINE") {
		t.Error("车辆未发布连接 ONLINE")
	}
}

// TestSimVehicleVDA301Execution 验证 3.0.1 车辆：/v3 主题与版本字段。
func TestSimVehicleVDA301Execution(t *testing.T) {
	sim, broker := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-30", Version: "3.0.1"}}, 0, true)
	waitOnline(t, sim, "sim-agv-30")
	cap, _ := subscribe(t, broker, "sub-30", "rcs/sim/v3/state/+", "rcs/sim/v3/connection/+")

	order := simulator.OrderMessageFor(simulator.VersionVDA301, "SIM-T-2", 1, "load")
	publishOrderRaw(t, broker, "rcs/sim/v3/order/sim-agv-30", order)

	if !waitFor(t, 5*time.Second, func() bool {
		for _, st := range stateMsgs(t, cap.all()) {
			if st.OrderId == "SIM-T-2" && st.Version == "3.0.1" && st.Finished() {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("未收到 3.0.1 终态报文: %+v", stateMsgs(t, cap.all()))
	}
	if n := vehicleActions(sim, "sim-agv-30"); n != 1 {
		t.Errorf("物理动作计数 %d，期望 1", n)
	}
}

// keyCounts 按 kind|subject 汇总记录条数（并发交错不影响该不变量）。
func keyCounts(records []simulator.Record) map[string]int {
	out := map[string]int{}
	for _, r := range records {
		out[r.Kind+"|"+r.Subject]++
	}
	return out
}

// TestSimScenarioRepeatOrderDeterministic 验证重复消息去重与固定种子重放一致。
func TestSimScenarioRepeatOrderDeterministic(t *testing.T) {
	run := func() map[string]int {
		sim, _ := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
		waitOnline(t, sim, "sim-agv-21")
		records, err := sim.RunScenario(context.Background(), "repeat_order")
		if err != nil {
			t.Fatalf("场景失败: %v", err)
		}
		return keyCounts(records)
	}
	first, second := run(), run()
	if len(first) != len(second) {
		t.Fatalf("重放记录键数不一致: %d != %d", len(first), len(second))
	}
	for k, n := range first {
		if second[k] != n {
			t.Fatalf("重放记录计数不一致: %s=%d != %d", k, n, second[k])
		}
	}
	// 重复消息去重：动作计数为 1。
	sim, _ := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")
	if _, err := sim.RunScenario(context.Background(), "repeat_order"); err != nil {
		t.Fatalf("场景失败: %v", err)
	}
	if n := vehicleActions(sim, "sim-agv-21"); n != 1 {
		t.Errorf("重复消息后动作计数 %d，期望 1（车辆去重）", n)
	}
	if vehicleOrder(sim, "sim-agv-21") != "SIM-ORD-REPEAT" {
		t.Errorf("重复消息未记录订单: %s", vehicleOrder(sim, "sim-agv-21"))
	}
}

// TestSimScenarioOutOfOrder 验证乱序场景：终态后补发旧更新号迟到状态。
func TestSimScenarioOutOfOrder(t *testing.T) {
	sim, _ := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")
	if _, err := sim.RunScenario(context.Background(), "out_of_order"); err != nil {
		t.Fatalf("乱序场景失败: %v", err)
	}
	stale := false
	for _, r := range sim.Records() {
		if r.Kind == "msg_pub" && r.Subject == "rcs/sim/state/sim-agv-21" {
			var st simulator.StatePayload
			if json.Unmarshal([]byte(r.Detail), &st) == nil && st.OrderId == "SIM-ORD-OOO" && st.OrderUpdateId == 1 {
				stale = true
			}
		}
	}
	if !stale {
		t.Error("乱序场景未产生旧更新号(1)迟到状态")
	}
}

// TestSimScenarioDropReceipt 验证执行后丢回执：动作执行但无终态回执。
func TestSimScenarioDropReceipt(t *testing.T) {
	sim, _ := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")
	if _, err := sim.RunScenario(context.Background(), "drop_receipt"); err != nil {
		t.Fatalf("丢回执场景失败: %v", err)
	}
	if n := vehicleActions(sim, "sim-agv-21"); n != 2 {
		t.Errorf("丢回执场景动作计数 %d，期望 2（执行但未回执）", n)
	}
	// 不应出现两动作均 FINISHED 的终态报文。
	for _, r := range sim.Records() {
		if r.Kind == "msg_pub" && r.Subject == "rcs/sim/state/sim-agv-21" {
			var st simulator.StatePayload
			if json.Unmarshal([]byte(r.Detail), &st) == nil && st.Finished() && len(st.ActionStates) == 2 {
				t.Errorf("丢回执场景仍发布了终态报文: %s", r.Detail)
			}
		}
	}
}

// TestSimScenarioDisconnect 验证断网：执行后 OFFLINE 并重连回 ONLINE。
func TestSimScenarioDisconnect(t *testing.T) {
	sim, _ := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")
	if _, err := sim.RunScenario(context.Background(), "disconnect"); err != nil {
		t.Fatalf("断网场景失败: %v", err)
	}
	if !hasConnRecord(sim, "sim-agv-21", "OFFLINE") {
		t.Error("断网场景未发布 OFFLINE")
	}
	if !waitFor(t, 5*time.Second, func() bool {
		count := 0
		for _, r := range sim.Records() {
			if r.Kind == "connection" && r.Subject == "sim-agv-21" && r.Detail == "ONLINE" {
				count++
			}
		}
		return count >= 2
	}) {
		t.Error("断网场景重连后未再次发布 ONLINE")
	}
}

// TestSimFacilityDoorRollerNormal 验证门与滚筒线正常动作推进并计数。
func TestSimFacilityDoorRollerNormal(t *testing.T) {
	sim, _ := newSim(t, nil, 0, true)
	door, _ := sim.Facility("door-01")
	roll, _ := sim.Facility("roll-01")
	for _, action := range []string{"open", "pass", "close"} {
		if err := door.Command(action); err != nil {
			t.Fatalf("门动作 %s 失败: %v", action, err)
		}
	}
	for _, action := range []string{"prepare", "load", "transfer", "unload"} {
		if err := roll.Command(action); err != nil {
			t.Fatalf("滚筒线动作 %s 失败: %v", action, err)
		}
	}
	if door.TotalActions() != 3 {
		t.Errorf("门动作计数 %d，期望 3", door.TotalActions())
	}
	if roll.TotalActions() != 4 {
		t.Errorf("滚筒线动作计数 %d，期望 4", roll.TotalActions())
	}
	if st := door.Status()["state"]; st != "closing" {
		t.Errorf("门最终状态 %v，期望 closing（最后动作 close）", st)
	}
}

// TestSimFacilityElevatorStuckAndChargerFault 验证电梯卡住与桩故障。
func TestSimFacilityElevatorStuckAndChargerFault(t *testing.T) {
	sim, _ := newSim(t, nil, 0, true)
	if _, err := sim.RunScenario(context.Background(), "elevator_stuck"); err != nil {
		t.Fatalf("电梯卡住场景失败: %v", err)
	}
	if _, err := sim.RunScenario(context.Background(), "charger_fault"); err != nil {
		t.Fatalf("桩故障场景失败: %v", err)
	}
	elev, _ := sim.Facility("elev-01")
	charge, _ := sim.Facility("charge-01")
	if elev.TotalActions() != 1 || charge.TotalActions() != 1 {
		t.Errorf("故障解除后动作计数异常: 电梯=%d 桩=%d", elev.TotalActions(), charge.TotalActions())
	}
}

// TestSimCallbackFailThenOK 验证回调接收端前 N 次业务失败后成功。
func TestSimCallbackFailThenOK(t *testing.T) {
	sim, _ := newSim(t, nil, 2, true)
	if _, err := sim.RunScenario(context.Background(), "callback_fail"); err != nil {
		t.Fatalf("回调失败场景失败: %v", err)
	}
	stats := sim.Stats()["receiver"].(map[string]int64)
	if stats["received"] != 3 || stats["rejected"] != 2 || stats["bookings"] != 1 {
		t.Errorf("回调失败场景统计异常: %+v", stats)
	}
}

// TestSimCallbackDedup 验证回调去重（Q11）：同流水（ClientId+ReqId）重投一次
// 入账，同状态不同流水分别入账。
func TestSimCallbackDedup(t *testing.T) {
	sim, _ := newSim(t, nil, 0, true)
	if _, err := sim.RunScenario(context.Background(), "callback_dedup"); err != nil {
		t.Fatalf("回调去重场景失败: %v", err)
	}
	stats := sim.Stats()["receiver"].(map[string]int64)
	if stats["bookings"] != 2 || stats["deduped"] != 1 || stats["received"] != 3 {
		t.Errorf("回调去重统计异常: %+v", stats)
	}
}

// TestSimWMSCallbackClosedLoop 验证 WMS 驱动→rcs-api→真核心→Outbox→回调接收端闭环。
// 需要真实 PostgreSQL（RCS_TEST_PG_URL）。
func TestSimWMSCallbackClosedLoop(t *testing.T) {
	ctx := context.Background()
	taskClient, callbackClient, _ := startCore(t, "sim-site")

	// 网关（真核心 + V2.13 handler）。
	apiServer := httptest.NewServer(api.NewHandler(api.Config{
		SiteID: "sim-site", WMSClientID: "sim-wms-01", HTTPAddr: "127.0.0.1:0",
	}, taskClient, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(apiServer.Close)

	// 仿真器：回调接收端 + WMS 驱动指向网关。
	sim, _ := newSimAt(t, nil, 0, true, apiServer.URL)

	// 回传工作者：从核心领取 Outbox 并投递到仿真回调接收端。
	workerCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	worker := api.NewOutboxWorker(callbackClient, api.CallbackConfig{
		SiteID:             "sim-site",
		StatusURL:          sim.CallbackURL() + "/external/v2.0/task/status",
		ResourceURL:        sim.CallbackURL() + "/external/v2.0/resource/ctrl",
		ClientID:           "RCS-01",
		EnableResourceCtrl: false,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go worker.Run(workerCtx)

	// 仿真 WMS 驱动向网关发布任务（凭据指向测试环境）。
	result, err := sim.Driver().Publish(ctx, "SIM-T-CLOSE", "normal",
		[]simulator.V213Task{{Type: "load", Station: "P-01", Layer: 1}})
	if err != nil {
		t.Fatalf("WMS 驱动发布失败: %v", err)
	}
	if !result.Envelope.IsSuccess {
		t.Fatalf("WMS 发布被拒: code=%d msg=%s", result.Envelope.ErrorCode, result.Envelope.Message)
	}
	// 等待回调接收端收到 wait 状态并入账。
	if !waitFor(t, 8*time.Second, func() bool {
		return sim.Stats()["bookings"].(map[string]int64)["status:SIM-T-CLOSE"] >= 1
	}) {
		stats := sim.Stats()
		t.Fatalf("未收到状态回传入账: %+v", stats)
	}
	// 入账一次且回调接收端无重复。
	if sim.Stats()["receiver"].(map[string]int64)["deduped"] != 0 {
		t.Error("闭环回调出现了重复报文")
	}
}

// TestSimVehicleDuplicateStateFault 验证 duplicate_state 故障：状态报文重复发布。
func TestSimVehicleDuplicateStateFault(t *testing.T) {
	sim, broker := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")
	cap, _ := subscribe(t, broker, "sub-dup", "rcs/sim/state/+")

	v, ok := sim.Vehicle("sim-agv-21")
	if !ok {
		t.Fatal("车辆不存在")
	}
	v.SetFault("duplicate_state")
	order := simulator.OrderMessageFor(simulator.VersionVDA210, "SIM-T-DUP", 1, "load")
	publishOrderRaw(t, broker, "rcs/sim/order/sim-agv-21", order)
	if !waitFor(t, 5*time.Second, func() bool { return len(cap.all()) >= 10 }) {
		t.Fatalf("重复状态未发布: 收到 %d 条", len(cap.all()))
	}
	// 状态主题消息数翻倍：2 节点 + 动作 RUNNING/FINISHED + 终态 = 5 条，重复后 10 条。
	states := stateMsgs(t, cap.all())
	if len(states) != 10 {
		t.Errorf("重复状态报文数 %d，期望 10", len(states))
	}
}

// TestSimVehicleStaleOrderIgnored 验证旧订单低更新号被忽略（乱序防御）。
func TestSimVehicleStaleOrderIgnored(t *testing.T) {
	sim, broker := newSim(t, []simulator.VehicleSpec{{ID: "sim-agv-21", Version: "2.1.0"}}, 0, true)
	waitOnline(t, sim, "sim-agv-21")

	// 先发布更新号 2，再发布旧更新号 1：旧订单应被忽略且不重复执行。
	orderNew := simulator.OrderMessageFor(simulator.VersionVDA210, "SIM-T-STALE", 2, "load")
	orderOld := simulator.OrderMessageFor(simulator.VersionVDA210, "SIM-T-STALE", 1, "load")
	publishOrderRaw(t, broker, "rcs/sim/order/sim-agv-21", orderNew)
	publishOrderRaw(t, broker, "rcs/sim/order/sim-agv-21", orderOld)

	if !waitFor(t, 5*time.Second, func() bool { return vehicleActions(sim, "sim-agv-21") >= 1 }) {
		t.Fatalf("新订单未执行")
	}
	time.Sleep(500 * time.Millisecond)
	if n := vehicleActions(sim, "sim-agv-21"); n != 1 {
		t.Errorf("旧订单低更新号被重复执行: 动作计数 %d，期望 1", n)
	}
}
