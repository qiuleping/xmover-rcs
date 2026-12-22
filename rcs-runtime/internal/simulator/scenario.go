package simulator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// 可重放场景清单（对应 D07 完成条件：重复消息/乱序/执行后丢回执/断网/电梯卡住/桩故障，
// 以及业务回调失败与去重）。
var scenarios = map[string]string{
	"repeat_order":               "重复消息：同订单报文发布两次，车辆去重后只执行一次",
	"out_of_order":               "乱序：终态后补发旧更新号迟到状态",
	"drop_receipt":               "执行后丢回执：动作执行但不回执终态",
	"disconnect":                 "断网：执行后主动断开再重连",
	"elevator_stuck":             "电梯卡住：故障注入后动作被拒，解除后恢复",
	"charger_fault":              "桩故障：故障注入后充电被拒，解除后恢复",
	"callback_fail":              "业务回调失败：前 N 次拒绝后成功（配合 rcs-api 重试）",
	"callback_dedup":             "业务回调去重（Q11）：同流水（ClientId+ReqId）重投一次入账，同状态不同流水分别入账",
	"wms_loop":                   "WMS 正常闭环：驱动发布任务，回调接收端收到状态回传",
	"cargo_lift_cross_floor":     "货物提升机跨层（P-32）：源车放货 8→2→4、平台 F1→F3 持货、目标车取货 1→2→4",
	"cargo_lift_exit_preauth":    "货物提升机出口预授权（P-44 候选）：未到位只登记授权、零寄存器写，到位后才写 1",
	"cargo_lift_hold_no_vehicle": "货物提升机无车持有（P-45 候选）：平台持货等待目标车，第二张运输单零写拒绝",
}

// RunScenario 按固定种子重放指定场景，返回本次产生的全部事件记录。
// 同一种子下重放产生结构相同的记录序列（时序抖动不影响 kind/subject 序列）。
func (s *Simulator) RunScenario(ctx context.Context, name string) ([]Record, error) {
	fn, ok := scenarioFuncs[name]
	if !ok {
		return nil, fmt.Errorf("未知场景 %q（可用: %v）", name, scenarioNames())
	}
	s.rec.Record("scenario", name, fmt.Sprintf("seed=%d", s.cfg.Seed))
	if err := fn(ctx, s); err != nil {
		s.rec.Record("scenario", name, "failed:"+err.Error())
		return s.rec.Records(), err
	}
	s.rec.Record("scenario", name, "ok")
	return s.rec.Records(), nil
}

// scenarioFuncs 场景实现映射。
var scenarioFuncs = map[string]func(context.Context, *Simulator) error{
	"repeat_order":               scenarioRepeatOrder,
	"out_of_order":               scenarioOutOfOrder,
	"drop_receipt":               scenarioDropReceipt,
	"disconnect":                 scenarioDisconnect,
	"elevator_stuck":             scenarioElevatorStuck,
	"charger_fault":              scenarioChargerFault,
	"callback_fail":              scenarioCallbackFail,
	"callback_dedup":             scenarioCallbackDedup,
	"wms_loop":                   scenarioWMSLoop,
	"cargo_lift_cross_floor":     scenarioCargoLiftCrossFloor,
	"cargo_lift_exit_preauth":    scenarioCargoLiftExitPreauth,
	"cargo_lift_hold_no_vehicle": scenarioCargoLiftHoldNoVehicle,
}

// scenarioNames 返回场景名排序列表。
func scenarioNames() []string {
	names := make([]string, 0, len(scenarios))
	for n := range scenarios {
		names = append(names, n)
	}
	return names
}

// scenarioVehicle 取第一台配置车辆（场景驱动目标）。
func scenarioVehicle(s *Simulator) (*VehicleSim, error) {
	if len(s.vehicles) == 0 {
		return nil, fmt.Errorf("未配置仿真车辆")
	}
	for _, v := range s.vehicles {
		return v, nil
	}
	return nil, fmt.Errorf("无可用车辆")
}

// scenarioFacility 按类型取设施。
func scenarioFacility(s *Simulator, kind string) (*FacilitySim, error) {
	for _, f := range s.facilities {
		if f.kind == kind {
			return f, nil
		}
	}
	return nil, fmt.Errorf("未配置 %s 设施", kind)
}

// publishOrder 通过场景 MQTT 客户端向车辆订单主题发布订单。
func publishOrder(s *Simulator, v *VehicleSim, order orderMessage, times int) error {
	cl, err := s.scenarioMQTTClient()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(order)
	if err != nil {
		return err
	}
	for i := 0; i < times; i++ {
		if tok := cl.Publish(v.topicOrder(), 1, false, raw); !tok.WaitTimeout(5 * time.Second) {
			return fmt.Errorf("发布订单 %s 超时", order.OrderId)
		}
		s.rec.Record("scenario", "order_pub", fmt.Sprintf("%s@%d x%d", order.OrderId, order.OrderUpdateId, i+1))
	}
	return nil
}

// postCallback 通过场景 HTTP 客户端向回调接收端发送状态回传。
func postCallback(s *Simulator, reqID, taskID, status string) error {
	body := map[string]any{
		"ReqId": reqID, "ClientId": s.cfg.WMSClientID,
		"ReqTime": time.Now().UTC().Format("2006-01-02T15:04:05.9999999"),
		"Data":    map[string]any{"Id": taskID, "Status": status, "VehicleId": "sim-agv", "Station": "P-01"},
	}
	raw, _ := json.Marshal(body)
	resp, err := http.Post(s.CallbackURL()+"/external/v2.0/task/status", "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	s.rec.Record("scenario", "callback_pub", fmt.Sprintf("%s@%s", taskID, status))
	return nil
}

// scenarioRepeatOrder 重复消息场景：同订单报文发布两次，车辆只执行一次。
func scenarioRepeatOrder(ctx context.Context, s *Simulator) error {
	v, err := scenarioVehicle(s)
	if err != nil {
		return err
	}
	before := s.rec.Count("action", v.id)
	order := buildOrder("SIM-ORD-REPEAT", 1, v.version, actionMessage{ActionId: "a1", ActionType: "load", BlockingType: "HARD"})
	if err := publishOrder(s, v, order, 2); err != nil {
		return err
	}
	// 等待执行一次且重复消息被识别。
	ok := poll(func() bool {
		return s.rec.Count("action", v.id) >= before+1 && s.rec.Count("duplicate", v.id) >= 1
	}, 5*time.Second)
	if !ok {
		return fmt.Errorf("重复消息场景未按预期执行（动作=%d 重复=%d）",
			s.rec.Count("action", v.id), s.rec.Count("duplicate", v.id))
	}
	// 短暂等待后核对动作次数仍为 before+1（去重生效）。
	time.Sleep(300 * time.Millisecond)
	if n := s.rec.Count("action", v.id); n != before+1 {
		return fmt.Errorf("重复消息导致动作执行 %d 次，期望 %d 次", n, before+1)
	}
	return nil
}

// scenarioOutOfOrder 乱序场景：执行完成后补发旧更新号迟到状态。
func scenarioOutOfOrder(_ context.Context, s *Simulator) error {
	v, err := scenarioVehicle(s)
	if err != nil {
		return err
	}
	v.SetFault(faultOutOfOrder)
	defer v.SetFault("")
	order := buildOrder("SIM-ORD-OOO", 2, v.version, actionMessage{ActionId: "a1", ActionType: "load", BlockingType: "HARD"})
	if err := publishOrder(s, v, order, 1); err != nil {
		return err
	}
	if !poll(func() bool { return s.rec.Count("out_of_order", v.id) >= 1 }, 5*time.Second) {
		return fmt.Errorf("乱序场景未产生迟到状态")
	}
	return nil
}

// scenarioDropReceipt 执行后丢回执场景：动作执行但不回执终态。
func scenarioDropReceipt(_ context.Context, s *Simulator) error {
	v, err := scenarioVehicle(s)
	if err != nil {
		return err
	}
	v.SetFault(faultDropReceipt)
	defer v.SetFault("")
	before := s.rec.Count("action", v.id)
	order := buildOrder("SIM-ORD-DROP", 1, v.version,
		actionMessage{ActionId: "a1", ActionType: "load", BlockingType: "HARD"},
		actionMessage{ActionId: "a2", ActionType: "unload", BlockingType: "HARD"})
	if err := publishOrder(s, v, order, 1); err != nil {
		return err
	}
	if !poll(func() bool { return s.rec.Count("action", v.id) >= before+2 }, 5*time.Second) {
		return fmt.Errorf("丢回执场景动作未执行")
	}
	// 终态（两动作均 FINISHED）不应发布：检查状态报文无全量终态。
	time.Sleep(500 * time.Millisecond)
	for _, r := range s.rec.Records() {
		if r.Kind == "msg_pub" && r.Subject == v.topicState() {
			var st stateMsg
			if json.Unmarshal([]byte(r.Detail), &st) == nil &&
				len(st.ActionStates) == 2 && !st.Driving &&
				st.ActionStates[0].ActionStatus == "FINISHED" && st.ActionStates[1].ActionStatus == "FINISHED" {
				return fmt.Errorf("丢回执场景仍发布了终态报文")
			}
		}
	}
	return nil
}

// scenarioDisconnect 断网场景：执行后发布 OFFLINE、主动断开再重连。
func scenarioDisconnect(_ context.Context, s *Simulator) error {
	v, err := scenarioVehicle(s)
	if err != nil {
		return err
	}
	v.SetFault(faultDisconnect)
	defer v.SetFault("")
	order := buildOrder("SIM-ORD-DISC", 1, v.version, actionMessage{ActionId: "a1", ActionType: "load", BlockingType: "HARD"})
	if err := publishOrder(s, v, order, 1); err != nil {
		return err
	}
	if !poll(func() bool { return s.rec.Count("action", v.id) >= 1 }, 5*time.Second) {
		return fmt.Errorf("断网场景动作未执行")
	}
	// 依次等待 OFFLINE 与重连后的 ONLINE。
	if !poll(func() bool { return hasRecord(s, "connection", v.id, "OFFLINE") }, 5*time.Second) {
		return fmt.Errorf("断网场景未发布 OFFLINE")
	}
	if !poll(func() bool {
		return hasRecord(s, "connection", v.id, "ONLINE") && s.rec.Count("connection", v.id) >= 2
	}, 5*time.Second) {
		return fmt.Errorf("断网场景重连后未发布 ONLINE")
	}
	return nil
}

// scenarioElevatorStuck 电梯卡住场景：故障注入后动作被拒，解除后恢复。
func scenarioElevatorStuck(_ context.Context, s *Simulator) error {
	f, err := scenarioFacility(s, KindElevator)
	if err != nil {
		return err
	}
	before := f.TotalActions()
	f.SetFault("stuck")
	if err := f.Command("call"); err == nil {
		return fmt.Errorf("电梯卡住后命令应被拒绝")
	}
	if f.TotalActions() != before {
		return fmt.Errorf("电梯卡住后动作计数不应变化")
	}
	f.SetFault("")
	if err := f.Command("call"); err != nil {
		return fmt.Errorf("电梯解除故障后命令失败: %v", err)
	}
	return nil
}

// scenarioChargerFault 桩故障场景：故障注入后充电被拒，解除后恢复。
func scenarioChargerFault(_ context.Context, s *Simulator) error {
	f, err := scenarioFacility(s, KindCharger)
	if err != nil {
		return err
	}
	before := f.TotalActions()
	f.SetFault("fault")
	if err := f.Command("charge"); err == nil {
		return fmt.Errorf("桩故障后充电应被拒绝")
	}
	if f.TotalActions() != before {
		return fmt.Errorf("桩故障后动作计数不应变化")
	}
	f.SetFault("")
	if err := f.Command("dock"); err != nil {
		return fmt.Errorf("桩解除故障后命令失败: %v", err)
	}
	return nil
}

// scenarioCallbackFail 业务回调失败场景：前 failFirst 次拒绝后成功。
func scenarioCallbackFail(_ context.Context, s *Simulator) error {
	s.receiver.SetPolicy(2, true)
	defer s.receiver.SetPolicy(0, true)
	for i := 0; i < 3; i++ {
		if err := postCallback(s, fmt.Sprintf("CB-F-%d", i), "T-CB-F", "wait"); err != nil {
			return err
		}
	}
	if !poll(func() bool { return s.receiver.Stats()["received"] >= 3 }, 5*time.Second) {
		return fmt.Errorf("回调失败场景未收到 3 次报文")
	}
	stats := s.receiver.Stats()
	if stats["rejected"] != 2 {
		return fmt.Errorf("回调失败场景拒绝次数 %d，期望 2", stats["rejected"])
	}
	return nil
}

// scenarioCallbackDedup 业务回调去重场景（Q11 修正）：去重以回调流水
// （ClientId+ReqId）为键——同流水重投只入账一次；同状态不同流水分别入账。
func scenarioCallbackDedup(_ context.Context, s *Simulator) error {
	// 同流水（CB-D-1）重投：只入账一次。
	if err := postCallback(s, "CB-D-1", "T-CB-D", "wait"); err != nil {
		return err
	}
	if err := postCallback(s, "CB-D-1", "T-CB-D", "wait"); err != nil {
		return err
	}
	// 同状态不同流水（CB-D-2）：分别入账。
	if err := postCallback(s, "CB-D-2", "T-CB-D", "wait"); err != nil {
		return err
	}
	if !poll(func() bool { return s.receiver.Stats()["received"] >= 3 }, 5*time.Second) {
		return fmt.Errorf("回调去重场景未收到 3 次报文")
	}
	stats := s.receiver.Stats()
	if stats["bookings"] != 2 || stats["deduped"] != 1 {
		return fmt.Errorf("回调去重入账 %d 去重 %d，期望 2/1", stats["bookings"], stats["deduped"])
	}
	return nil
}

// scenarioWMSLoop WMS 正常闭环场景：驱动发布任务，回调接收端收到状态回传。
func scenarioWMSLoop(ctx context.Context, s *Simulator) error {
	if s.cfg.APIAddr == "" {
		return fmt.Errorf("未配置 RCS_SIM_API_ADDR，无法执行 WMS 闭环场景")
	}
	result, err := s.driver.Publish(ctx, "SIM-TASK-LOOP", "normal", []V213Task{{Type: "load", Station: "P-01", Layer: 1}})
	if err != nil {
		return err
	}
	if !result.Envelope.IsSuccess {
		return fmt.Errorf("WMS 发布被拒: code=%d msg=%s", result.Envelope.ErrorCode, result.Envelope.Message)
	}
	if !poll(func() bool { return s.rec.Count("booking", "status:SIM-TASK-LOOP") >= 1 }, 8*time.Second) {
		return fmt.Errorf("WMS 闭环未收到状态回传入账")
	}
	return nil
}

// scenarioMQTTClient 提供场景 MQTT 客户端（惰性创建）。
func (s *Simulator) scenarioMQTTClient() (mqtt.Client, error) {
	if s.cfg.MQTTAddr == "" {
		return nil, fmt.Errorf("未配置 RCS_SIM_MQTT_ADDR")
	}
	s.scenarioMu.Lock()
	defer s.scenarioMu.Unlock()
	if s.scenarioClient != nil && s.scenarioClient.IsConnected() {
		return s.scenarioClient, nil
	}
	opts := mqtt.NewClientOptions().
		AddBroker(s.cfg.MQTTAddr).
		SetClientID("sim-scenario").
		SetConnectTimeout(5 * time.Second)
	cl := mqtt.NewClient(opts)
	if tok := cl.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		return nil, fmt.Errorf("场景 MQTT 客户端连接失败: %v", tok.Error())
	}
	s.scenarioClient = cl
	return cl, nil
}

// poll 轮询等待条件满足。
func poll(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// hasRecord 检查记录器中存在指定 kind/subject/detail 前缀。
func hasRecord(s *Simulator, kind, subject, detailPrefix string) bool {
	for _, r := range s.rec.Records() {
		if r.Kind == kind && r.Subject == subject && (detailPrefix == "" || len(r.Detail) >= len(detailPrefix) && r.Detail[:len(detailPrefix)] == detailPrefix) {
			return true
		}
	}
	return false
}

// scenarioCargoLift 按 moveTrigger 选取已配置的提升机设施。场景不新建设施，
// 避免控制面并发写入设施清单；未配置时明确报错并给出配置写法。
func scenarioCargoLift(s *Simulator, moveTrigger string) (*CargoLiftSim, error) {
	for _, c := range s.cargoLifts {
		if c.moveTrigger == moveTrigger {
			return c, nil
		}
	}
	return nil, fmt.Errorf("未配置 moveTrigger=%s 的货物提升机（RCS_SIM_FACILITIES 增加 id:cargoLift:<1-4>:%s）",
		moveTrigger, moveTrigger)
}

// cargoCommand 驱动提升机动作，失败时带出当前阶段便于定位。
func cargoCommand(lift *CargoLiftSim, action string, params map[string]any) error {
	if err := lift.Command(action, params); err != nil {
		return fmt.Errorf("提升机动作 %s 失败（阶段 %s）: %w", action, lift.Stage(), err)
	}
	return nil
}

// cargoParams 构造放货/取货动作参数（两端可由不同车辆执行，同一运输单关联）。
func cargoParams(transferID, loadID, vehicleID, sourceFloor, targetFloor string) map[string]any {
	return map[string]any{
		"cargoTransferId": transferID, "handoverId": "HO-" + transferID,
		"loadId": loadID, "vehicleId": vehicleID,
		"sourceFloorId": sourceFloor, "targetFloorId": targetFloor,
	}
}

// cargoMoveParams 构造独立移动参数（无随货机器人时省略 vehicleId）。
func cargoMoveParams(transferID, loadID, sourceFloor, targetFloor string) map[string]any {
	return map[string]any{
		"cargoTransferId": transferID, "loadId": loadID,
		"sourceFloorId": sourceFloor, "targetFloorId": targetFloor,
	}
}

// assertCargoLift 记录并校验一条提升机断言：通过记 pass，失败记 fail 并中止场景。
func assertCargoLift(s *Simulator, name string, ok bool, detail string) error {
	result := "pass"
	if !ok {
		result = "fail"
	}
	s.rec.Record("assert", name, result+":"+detail)
	if !ok {
		return fmt.Errorf("断言失败 %s: %s", name, detail)
	}
	return nil
}

// cargoWrites 返回提升机寄存器写入证据副本。
func cargoWrites(lift *CargoLiftSim) []CargoLiftWrite {
	writes, _ := lift.Status()["writes"].([]CargoLiftWrite)
	return writes
}

// cargoHandshakes 提取 B+2 握手字写入序列（P-32 要求 8→2→4 与 1→2→4）。
func cargoHandshakes(lift *CargoLiftSim) []int {
	var seq []int
	for _, w := range cargoWrites(lift) {
		if w.Offset == cargoRegHandshake {
			seq = append(seq, w.Value)
		}
	}
	return seq
}

// cargoWaitEdges 返回当前等待图边。
func cargoWaitEdges(lift *CargoLiftSim) []CargoWaitEdge {
	edges, _ := lift.Status()["waitGraph"].([]CargoWaitEdge)
	return edges
}

// cargoTransfers 返回已完成运输单。
func cargoTransfers(lift *CargoLiftSim) []CargoLiftTransfer {
	done, _ := lift.Status()["completedTransfers"].([]CargoLiftTransfer)
	return done
}

// scenarioCargoLiftCrossFloor P-32：源车 A 在 F1 放货、平台持货跨层到 F3、
// 目标车 B 在 F3 取货；货物位 0→1→0，握手 8→2→4 与 1→2→4，同一 loadId 只交接一次。
func scenarioCargoLiftCrossFloor(_ context.Context, s *Simulator) error {
	lift, err := scenarioCargoLift(s, MoveTriggerOnExit)
	if err != nil {
		return err
	}
	const (
		transfer = "CT-P32"
		load     = "L-P32-1"
		srcCar   = "AGV-A"
		dstCar   = "AGV-B"
	)
	if lift.CargoPresent() || !cargoLiftIdle(lift) {
		return fmt.Errorf("P-32 前置不满足：阶段 %s 货物在位=%v", lift.Stage(), lift.CargoPresent())
	}
	if err := assertCargoLift(s, "P32-CARGO-EMPTY", !lift.CargoPresent(), "初始货物位 0"); err != nil {
		return err
	}
	// 源层放货：B+2=8、B+4=F1、B+3=F3。
	if err := cargoCommand(lift, CargoLiftActionDropoff, cargoParams(transfer, load, srcCar, "F1", "F3")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-STAGE-PUT-REQUESTED", lift.Stage() == CargoStagePutRequested, "阶段="+lift.Stage()); err != nil {
		return err
	}
	// 源车进入并放货退出：握手 2→4，货物位转 1，ON_EXIT 自动移动到 F3。
	if err := cargoCommand(lift, CargoLiftActionEnter, cargoParams(transfer, load, srcCar, "F1", "F3")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionLeave, cargoParams(transfer, load, srcCar, "F1", "F3")); err != nil {
		return err
	}
	status := lift.Status()
	if err := assertCargoLift(s, "P32-CARGO-LOADED", lift.CargoPresent(), "源车退出后货物位 1"); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-AT-TARGET", lift.Stage() == CargoStageAtTarget,
		fmt.Sprintf("阶段=%s 当前层=%v", lift.Stage(), status["currentFloorId"])); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-FLOOR-F1-TO-F3", status["currentFloorId"] == "F3",
		fmt.Sprintf("当前层=%v", status["currentFloorId"])); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-HOLD-NO-VEHICLE", status["vehicleInside"] == "",
		fmt.Sprintf("平台无车持有 vehicleInside=%v", status["vehicleInside"])); err != nil {
		return err
	}
	// 目标层取货：B+2=1、B+4=F3；进入 2；退出 4 后释放。
	if err := cargoCommand(lift, CargoLiftActionPickup, cargoParams(transfer, load, dstCar, "F1", "F3")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-STAGE-GET-REQUESTED", lift.Stage() == CargoStageGetRequested, "阶段="+lift.Stage()); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionEnter, cargoParams(transfer, load, dstCar, "F1", "F3")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionLeave, cargoParams(transfer, load, dstCar, "F1", "F3")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-CARGO-EMPTY-AFTER-GET", !lift.CargoPresent(), "目标车退出后货物位 0"); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-RELEASED", lift.Stage() == CargoStageReleased, "阶段="+lift.Stage()); err != nil {
		return err
	}
	// 握手序列必须是放货 8→2→4、取货 1→2→4。
	wantHandshakes := []int{8, 2, 4, 1, 2, 4}
	gotHandshakes := cargoHandshakes(lift)
	if err := assertCargoLift(s, "P32-HANDSHAKE-SEQUENCE",
		len(gotHandshakes) == len(wantHandshakes) && equalInts(gotHandshakes, wantHandshakes),
		fmt.Sprintf("实际=%v 期望=%v", gotHandshakes, wantHandshakes)); err != nil {
		return err
	}
	// B+1 当前层只读，生产动作不得写入；地址必须落在本通道块内。
	base := lift.BaseAddress()
	readOnlyOK, inBlockOK := true, true
	for _, w := range cargoWrites(lift) {
		if w.Offset == cargoRegCurrentFloor || w.Offset == cargoRegStatus {
			readOnlyOK = false
		}
		if w.Address < base || w.Address > base+CargoLiftBlockSize-1 {
			inBlockOK = false
		}
	}
	if err := assertCargoLift(s, "P32-B1-READ-ONLY", readOnlyOK, fmt.Sprintf("写入=%v", cargoWrites(lift))); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-ADDRESS-IN-BLOCK", inBlockOK,
		fmt.Sprintf("块起点=0x%04X", base)); err != nil {
		return err
	}
	// 同一 loadId 跨层只交接一次。
	done := cargoTransfers(lift)
	if err := assertCargoLift(s, "P32-SINGLE-TRANSFER",
		len(done) == 1 && done[0].LoadID == load && done[0].CargoTransferID == transfer &&
			done[0].SourceVehicleID == srcCar && done[0].TargetVehicleID == dstCar,
		fmt.Sprintf("完成=%v", done)); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P32-WAITGRAPH-CLEAR", len(cargoWaitEdges(lift)) == 0,
		fmt.Sprintf("等待边=%v", cargoWaitEdges(lift))); err != nil {
		return err
	}
	return nil
}

// scenarioCargoLiftExitPreauth P-44 候选：目标侧出口预授权。货物未到目标层时
// 只登记授权、零寄存器写；到位后才写 B+2=1 与 B+4，取货退出后释放。
func scenarioCargoLiftExitPreauth(_ context.Context, s *Simulator) error {
	lift, err := scenarioCargoLift(s, MoveTriggerTargetWrite)
	if err != nil {
		return err
	}
	const (
		transfer = "CT-P44"
		load     = "L-P44-1"
		srcCar   = "AGV-A"
		dstCar   = "AGV-B"
	)
	if !cargoLiftIdle(lift) {
		return fmt.Errorf("P-44 前置不满足：阶段 %s", lift.Stage())
	}
	if err := cargoCommand(lift, CargoLiftActionDropoff, cargoParams(transfer, load, srcCar, "F1", "F3")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionEnter, cargoParams(transfer, load, srcCar, "F1", "F3")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionLeave, cargoParams(transfer, load, srcCar, "F1", "F3")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P44-AWAITING-MOVE", lift.Stage() == CargoStageCargoMoving,
		"阶段="+lift.Stage()); err != nil {
		return err
	}
	// 出口预授权：未到位，只登记目标车，不得产生寄存器写。
	before := len(cargoWrites(lift))
	if err := cargoCommand(lift, CargoLiftActionPickup, cargoParams(transfer, load, dstCar, "F1", "F3")); err != nil {
		return err
	}
	after := cargoWrites(lift)
	if err := assertCargoLift(s, "P44-PREAUTH-ZERO-WRITE", len(after) == before,
		fmt.Sprintf("预授权前=%d 预授权后=%d", before, len(after))); err != nil {
		return err
	}
	status := lift.Status()
	if err := assertCargoLift(s, "P44-PREAUTH-FLAG", status["exitPreauthorized"] == true,
		fmt.Sprintf("exitPreauthorized=%v 阶段=%v", status["exitPreauthorized"], status["stage"])); err != nil {
		return err
	}
	edges := cargoWaitEdges(lift)
	if err := assertCargoLift(s, "P44-WAIT-ARRIVAL",
		len(edges) == 1 && edges[0].WaitingFor == cargoWaitArrival && edges[0].ExitPreauthorized,
		fmt.Sprintf("等待边=%v", edges)); err != nil {
		return err
	}
	// 到位后预授权才落 PLC：move 写 B+3，授权再写 B+2=1 与 B+4=F3。
	beforeMove := len(cargoWrites(lift))
	if err := cargoCommand(lift, CargoLiftActionMove, cargoMoveParams(transfer, load, "F1", "F3")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P44-GET-REQUESTED", lift.Stage() == CargoStageGetRequested,
		"阶段="+lift.Stage()); err != nil {
		return err
	}
	writes := cargoWrites(lift)
	last := writes[len(writes)-2:]
	if err := assertCargoLift(s, "P44-WRITE-AFTER-ARRIVAL",
		len(writes) == beforeMove+3 && last[0].Offset == cargoRegHandshake && last[0].Value == 1 &&
			last[1].Offset == cargoRegEntryFloor && last[1].Value == 3,
		fmt.Sprintf("到位后写入=%v", last)); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionEnter, cargoParams(transfer, load, dstCar, "F1", "F3")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionLeave, cargoParams(transfer, load, dstCar, "F1", "F3")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P44-RELEASED", lift.Stage() == CargoStageReleased && !lift.CargoPresent(),
		fmt.Sprintf("阶段=%s 货物在位=%v", lift.Stage(), lift.CargoPresent())); err != nil {
		return err
	}
	return nil
}

// scenarioCargoLiftHoldNoVehicle P-45 候选：平台持货、无车持有期间的等待图。
// 断言等待边存在、跨层等待不释放、第二张运输单零写拒绝，目标车取货后边清空。
func scenarioCargoLiftHoldNoVehicle(_ context.Context, s *Simulator) error {
	lift, err := scenarioCargoLift(s, MoveTriggerTargetWrite)
	if err != nil {
		return err
	}
	if !cargoLiftIdle(lift) {
		return fmt.Errorf("P-45 前置不满足：阶段 %s", lift.Stage())
	}
	const (
		transfer = "CT-P45"
		load     = "L-P45-1"
		srcCar   = "AGV-A"
		dstCar   = "AGV-B"
	)
	if err := cargoCommand(lift, CargoLiftActionDropoff, cargoParams(transfer, load, srcCar, "F1", "F2")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionEnter, cargoParams(transfer, load, srcCar, "F1", "F2")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionLeave, cargoParams(transfer, load, srcCar, "F1", "F2")); err != nil {
		return err
	}
	edges := cargoWaitEdges(lift)
	if err := assertCargoLift(s, "P45-HOLD-NO-VEHICLE",
		len(edges) == 1 && edges[0].Reason == cargoWaitReasonNoCar &&
			edges[0].WaitingFor == cargoWaitArrival && edges[0].CargoTransferID == transfer,
		fmt.Sprintf("等待边=%v", edges)); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P45-CARGO-HELD-ACROSS-FLOOR",
		lift.CargoPresent() && lift.Stage() == CargoStageCargoMoving,
		fmt.Sprintf("阶段=%s 货物在位=%v", lift.Stage(), lift.CargoPresent())); err != nil {
		return err
	}
	// 平台持货期间，另一张运输单放货必须零写拒绝。
	before := len(cargoWrites(lift))
	err = lift.Command(CargoLiftActionDropoff, cargoParams("CT-P45-X", "L-P45-X", "AGV-C", "F1", "F3"))
	if err == nil {
		return fmt.Errorf("平台持货期间第二张运输单放货未被拒绝")
	}
	if err := assertCargoLift(s, "P45-SECOND-TRANSFER-REJECTED",
		len(cargoWrites(lift)) == before && lift.CargoPresent(),
		fmt.Sprintf("写入前=%d 写入后=%d 错误=%v", before, len(cargoWrites(lift)), err)); err != nil {
		return err
	}
	// 到位后等待边切换为目标车进入。
	if err := cargoCommand(lift, CargoLiftActionMove, cargoMoveParams(transfer, load, "F1", "F2")); err != nil {
		return err
	}
	edges = cargoWaitEdges(lift)
	if err := assertCargoLift(s, "P45-WAIT-TARGET-ENTER",
		len(edges) == 1 && edges[0].WaitingFor == cargoWaitTargetEnter,
		fmt.Sprintf("等待边=%v", edges)); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionPickup, cargoParams(transfer, load, dstCar, "F1", "F2")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionEnter, cargoParams(transfer, load, dstCar, "F1", "F2")); err != nil {
		return err
	}
	if err := cargoCommand(lift, CargoLiftActionLeave, cargoParams(transfer, load, dstCar, "F1", "F2")); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P45-WAITGRAPH-CLEAR", len(cargoWaitEdges(lift)) == 0,
		fmt.Sprintf("等待边=%v", cargoWaitEdges(lift))); err != nil {
		return err
	}
	if err := assertCargoLift(s, "P45-RELEASED", lift.Stage() == CargoStageReleased && !lift.CargoPresent(),
		fmt.Sprintf("阶段=%s 货物在位=%v", lift.Stage(), lift.CargoPresent())); err != nil {
		return err
	}
	return nil
}

// cargoLiftIdle 判断提升机是否可开始新运输单（RESERVED 或上一单已 RELEASED）。
func cargoLiftIdle(lift *CargoLiftSim) bool {
	stage := lift.Stage()
	return stage == CargoStageReserved || stage == CargoStageReleased
}

// equalInts 比较两个整型序列。
func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
