package periph

// rcs-periph 单测（无需数据库/网络）：设施配置解析（id:kind[:channel[:moveTrigger]]）、
// profile 选驱动与拒绝回落、动作 Schema 校验、模拟/现场驱动观测投影、
// 充电启停语义（启充证据到命令成功、充电业务仍运行）、遥测有界存储与诊断查询。

import (
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

func mustParams(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatalf("构造参数失败: %v", err)
	}
	return s
}

func TestSchemaValidation(t *testing.T) {
	cases := []struct {
		name   string
		action *rcsv1.DeviceAction
		ok     bool
	}{
		{"gate 合法", &rcsv1.DeviceAction{ActionType: "gate.request_passage",
			ParameterSchemaId: "rcs.gate.request_passage.v1",
			Parameters:        mustParams(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})}, true},
		{"gate 缺参数", &rcsv1.DeviceAction{ActionType: "gate.request_passage",
			Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1"})}, false},
		{"lift 合法", &rcsv1.DeviceAction{ActionType: "lift.request_floor",
			Parameters: mustParams(t, map[string]any{"targetFloorId": "F2", "handoffId": "H1"})}, true},
		{"conveyor direction 非法", &rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustParams(t, map[string]any{"handoverId": "HV1", "loadId": "L1", "stationPointId": "P1", "direction": "UP", "vehicleId": "AGV-1"})}, false},
		{"conveyor 合法", &rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustParams(t, map[string]any{"handoverId": "HV1", "loadId": "L1", "stationPointId": "P1", "direction": "LOAD", "vehicleId": "AGV-1"})}, true},
		{"conveyor 缺车辆归属", &rcsv1.DeviceAction{ActionType: "conveyor.request_transfer",
			Parameters: mustParams(t, map[string]any{"handoverId": "HV1", "loadId": "L1", "stationPointId": "P1", "direction": "LOAD"})}, false},
		{"charger.start 合法", &rcsv1.DeviceAction{ActionType: "charger.start",
			Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})}, true},
		{"charger.stop_only 合法", &rcsv1.DeviceAction{ActionType: "charger.stop_only",
			ParameterSchemaId: "rcs.charger.stop_only.v1",
			Parameters:        mustParams(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})}, true},
		{"charger.release 缺会话", &rcsv1.DeviceAction{ActionType: "charger.release",
			Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1"})}, false},
		{"cargoLift.request_dropoff 合法", &rcsv1.DeviceAction{ActionType: "cargoLift.request_dropoff",
			ParameterSchemaId: "rcs.cargoLift.request_dropoff.v1",
			Parameters: mustParams(t, map[string]any{"cargoTransferId": "CT-1", "handoverId": "HO-1",
				"loadId": "L1", "vehicleId": "AGV-1", "sourceFloorId": "F1", "targetFloorId": "F3"})}, true},
		{"cargoLift.request_pickup 缺运输单", &rcsv1.DeviceAction{ActionType: "cargoLift.request_pickup",
			Parameters: mustParams(t, map[string]any{"handoverId": "HO-2", "loadId": "L1",
				"vehicleId": "AGV-2", "sourceFloorId": "F1", "targetFloorId": "F3"})}, false},
		{"cargoLift.move 允许无车", &rcsv1.DeviceAction{ActionType: "cargoLift.move",
			Parameters: mustParams(t, map[string]any{"cargoTransferId": "CT-1", "loadId": "L1",
				"sourceFloorId": "F1", "targetFloorId": "F3"})}, true},
		{"cargoLift.entering 缺目标层", &rcsv1.DeviceAction{ActionType: "cargoLift.entering",
			Parameters: mustParams(t, map[string]any{"cargoTransferId": "CT-1", "handoverId": "HO-3",
				"loadId": "L1", "vehicleId": "AGV-1", "sourceFloorId": "F1"})}, false},
		{"未登记动作", &rcsv1.DeviceAction{ActionType: "robot.unknown",
			Parameters: mustParams(t, map[string]any{})}, false},
		{"Schema 不匹配", &rcsv1.DeviceAction{ActionType: "gate.request_passage",
			ParameterSchemaId: "rcs.other.v1",
			Parameters:        mustParams(t, map[string]any{"vehicleId": "AGV-1", "passageResourceId": "gate-1"})}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateAction(c.action)
			if c.ok && err != nil {
				t.Fatalf("应通过: %v", err)
			}
			if !c.ok && (err == nil || status.Code(err) != codes.InvalidArgument) {
				t.Fatalf("应拒绝: %v", err)
			}
		})
	}
}

func TestParseDevice(t *testing.T) {
	cases := []struct {
		raw     string
		id      string
		kind    string
		channel int
		trigger string
		ok      bool
	}{
		{raw: "door-01:gate", id: "door-01", kind: KindGate, channel: 1, ok: true},
		{raw: "door-01:gate:0", id: "door-01", kind: KindGate, channel: 0, ok: true},
		{raw: "door-01:gate:11", ok: false},
		{raw: "elev-01:lift", id: "elev-01", kind: KindElevator, channel: 1, ok: true},
		{raw: "elev-01:elevator:5", id: "elev-01", kind: KindElevator, channel: 5, ok: true},
		{raw: "elev-01:lift:6", ok: false},
		{raw: "roll-01:conveyor:15", id: "roll-01", kind: KindConveyor, channel: 15, ok: true},
		{raw: "clift-01:cargoLift:3:TARGET_WRITE", id: "clift-01", kind: KindCargoLift,
			channel: 3, trigger: MoveTriggerTargetWrite, ok: true},
		{raw: "clift-01:cargoLift", id: "clift-01", kind: KindCargoLift,
			channel: 1, trigger: MoveTriggerOnExit, ok: true},
		{raw: "clift-01:cargoLift:5", ok: false},
		{raw: "clift-01:cargoLift:1:BOGUS", ok: false},
		{raw: "door-01:gate:1:ON_EXIT", ok: false},
		{raw: "charge-01:charger:1", ok: false},
		{raw: "charge-01:charger", id: "charge-01", kind: KindCharger, ok: true},
		{raw: "x1:unknown", ok: false},
		{raw: "door-01", ok: false},
		{raw: "a:b:c:d:e", ok: false},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			device, err := parseDevice(c.raw)
			if !c.ok {
				if err == nil {
					t.Fatalf("应拒绝: %+v", device)
				}
				return
			}
			if err != nil {
				t.Fatalf("应通过: %v", err)
			}
			if device.ID != c.id || device.Kind != c.kind || device.Channel != c.channel ||
				device.MoveTrigger != c.trigger || device.ProfileID != ProfileSim {
				t.Fatalf("解析结果错误: %+v", device)
			}
		})
	}
}

// TestFacilityKindFromAction 校验运营台设施 kind 由动作前缀按 canonicalKind 推导：
// lift/elevator 同为 ELEVATOR，cargoLift 为 CARGO_LIFT，未知前缀不误判。
func TestFacilityKindFromAction(t *testing.T) {
	cases := []struct {
		action string
		kind   string
		ok     bool
	}{
		{action: "gate.open", kind: "GATE", ok: true},
		{action: "lift.request_floor", kind: "ELEVATOR", ok: true},
		{action: "elevator.request_floor", kind: "ELEVATOR", ok: true},
		{action: "cargoLift.request_dropoff", kind: "CARGO_LIFT", ok: true},
		{action: "conveyor.forward", kind: "CONVEYOR", ok: true},
		{action: "charger.start", kind: "CHARGER", ok: true},
		{action: "unknown.open", ok: false},
		{action: "cargo_lift.move", ok: false},
		{action: "noPrefix", ok: false},
		{action: "", ok: false},
	}
	for _, c := range cases {
		kind, ok := FacilityKindFromAction(c.action)
		if ok != c.ok || kind != c.kind {
			t.Fatalf("FacilityKindFromAction(%q)=%q,%v，期望 %q,%v", c.action, kind, ok, c.kind, c.ok)
		}
	}
}

func TestLoadConfigProfiles(t *testing.T) {
	base := map[string]string{
		"RCS_PERIPH_SITE_ID":   "site-a",
		"RCS_PERIPH_GRPC_ADDR": "127.0.0.1:0",
		"RCS_PERIPH_DEVICES":   "door-01:gate,charge-01:charger",
	}
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	// 合法：充电桩虚拟桩 profile 绑定到充电桩设施。
	withProfile := map[string]string{
		"RCS_PERIPH_PROFILES": `[{"deviceId":"charge-01","profileId":"charger.virtual.v1",` +
			`"transport":"udp","chargingType":"VIRTUAL","enabled":true,"resourceId":"charger-pos-01"}]`,
	}
	env := map[string]string{}
	for k, v := range base {
		env[k] = v
	}
	for k, v := range withProfile {
		env[k] = v
	}
	cfg, err := LoadConfig(getenv(env))
	if err != nil {
		t.Fatalf("合法 profile 加载失败: %v", err)
	}
	if len(cfg.Devices) != 2 || cfg.Devices[1].ProfileID != ProfileChargerVirtual ||
		cfg.Devices[1].Profile == nil || cfg.Devices[1].Profile.ResourceID != "charger-pos-01" {
		t.Fatalf("profile 未绑定: %+v", cfg.Devices)
	}
	if cfg.Devices[0].ProfileID != ProfileSim || cfg.Devices[0].Profile != nil {
		t.Fatalf("无 profile 设备应为模拟驱动: %+v", cfg.Devices[0])
	}

	cases := []struct {
		name     string
		profiles string
	}{
		{"非法 JSON", "{charge-01"},
		{"未登记 profile", `[{"deviceId":"charge-01","profileId":"charger.unknown.v1"}]`},
		{"profile 与类型不匹配", `[{"deviceId":"door-01","profileId":"charger.legacyUdp.v1"}]`},
		{"现场驱动未交付", `[{"deviceId":"door-01","profileId":"gate.legacyPlc.v1"}]`},
		{"设备不存在", `[{"deviceId":"nope","profileId":"charger.virtual.v1"}]`},
		{"重复登记", `[{"deviceId":"charge-01","profileId":"charger.virtual.v1"},` +
			`{"deviceId":"charge-01","profileId":"charger.virtual.v1"}]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			env["RCS_PERIPH_PROFILES"] = c.profiles
			if _, err := LoadConfig(getenv(env)); err == nil {
				t.Fatalf("应拒绝启用: %s", c.profiles)
			}
		})
	}
}

func TestNewDriverSelection(t *testing.T) {
	// 模拟驱动是注册表里的一种：无 profile 的设施走模拟驱动，类型已规范化。
	sim, err := NewDriver("site-a", &DeviceConfig{ID: "elev-01", Kind: KindLift})
	if err != nil {
		t.Fatalf("模拟驱动构造失败: %v", err)
	}
	if sim.Kind() != KindElevator {
		t.Fatalf("lift 应规范化为 elevator，实际 %s", sim.Kind())
	}
	// 未知 kind 拒绝启用而不是回落模拟。
	if _, err := NewDriver("site-a", &DeviceConfig{ID: "x1", Kind: "robot"}); err == nil {
		t.Fatalf("未知 kind 应拒绝")
	}
	// 充电桩现场 profile：虚拟桩不建 socket，可直接构造并给出四个动作能力。
	chargerCfg := &DeviceConfig{
		ID: "charge-01", Kind: KindCharger, ProfileID: ProfileChargerVirtual,
		Profile: &DeviceProfile{DeviceID: "charge-01", ProfileID: ProfileChargerVirtual,
			Transport: "udp", ChargingType: "VIRTUAL", ResourceID: "charger-pos-01"},
	}
	real, err := NewDriver("site-a", chargerCfg)
	if err != nil {
		t.Fatalf("充电桩现场驱动构造失败: %v", err)
	}
	caps := real.Capabilities()
	if len(caps) != 4 || caps[3].GetActionType() != "charger.release" {
		t.Fatalf("充电桩能力矩阵错误: %+v", caps)
	}
	// 缺 profile 参数或 profile 类型不符时拒绝启用。
	if _, err := NewDriver("site-a", &DeviceConfig{ID: "charge-02", Kind: KindCharger,
		ProfileID: ProfileChargerUDP}); err == nil {
		t.Fatalf("缺少 profile 参数应拒绝")
	}
	if _, err := NewDriver("site-a", &DeviceConfig{ID: "door-02", Kind: KindGate,
		ProfileID: ProfileChargerUDP}); err == nil {
		t.Fatalf("profile 与类型不匹配应拒绝")
	}
}

func TestSimDriverHandshake(t *testing.T) {
	// 门：请求通行 → 执行中 → 自动完成。
	door, err := NewDriver("site-a", &DeviceConfig{ID: "door-01", Kind: KindGate})
	if err != nil {
		t.Fatalf("门驱动构造失败: %v", err)
	}
	// 门动作矩阵来自 P4 门驱动（通行为首项，另含开关/常开常闭/维护复位）。
	if !hasActionType(door.Capabilities(), "gate.request_passage") {
		t.Errorf("门能力矩阵应包含 gate.request_passage: %+v", door.Capabilities())
	}
	if err := door.Send("CMD-1", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err != nil {
		t.Fatalf("门动作失败: %v", err)
	}
	if st := door.Query("CMD-1"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("刚下发应 RUNNING: %v", st)
	}
	// 同命令重发幂等：不重复执行。
	if err := door.Send("CMD-1", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err != nil {
		t.Fatalf("重发失败: %v", err)
	}
	waitDone(t, door, "CMD-1")

	// 充电：start 保持 RUNNING（充电业务仍在运行），stop 后完成。
	chargerDriver, err := NewDriver("site-a", &DeviceConfig{ID: "charge-01", Kind: KindCharger})
	if err != nil {
		t.Fatalf("充电桩模拟驱动构造失败: %v", err)
	}
	if err := chargerDriver.Send("CMD-C1", &rcsv1.DeviceAction{ActionType: "charger.start",
		Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})}); err != nil {
		t.Fatalf("充电启动失败: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if st := chargerDriver.Query("CMD-C1"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("charger.start 应保持 RUNNING（充电业务未结束）: %v", st)
	}
	obs := chargerDriver.Observe()
	if obs.Phase != "CHARGING" {
		t.Errorf("充电中阶段应为 CHARGING: %+v", obs)
	}
	if obs.Charging != nil {
		t.Errorf("模拟驱动没有现场状态帧，充电证据必须为未知: %v", *obs.Charging)
	}
	if len(obs.Holds) != 1 || obs.Holds[0].VehicleID != "AGV-1" || obs.Holds[0].SessionID != "S1" {
		t.Errorf("充电会话应持有桩位: %+v", obs.Holds)
	}
	if err := chargerDriver.Send("CMD-C2", &rcsv1.DeviceAction{ActionType: "charger.stop",
		Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S1"})}); err != nil {
		t.Fatalf("充电停止失败: %v", err)
	}
	waitDone(t, chargerDriver, "CMD-C2")
	if holds := chargerDriver.Observe().Holds; len(holds) != 0 {
		t.Errorf("停充完成后应释放桩位持有: %+v", holds)
	}

	// stuck 故障：新动作拒绝（状态失联）。
	door.(FaultInjector).SetFault("stuck")
	if err := door.Send("CMD-9", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err == nil {
		t.Errorf("stuck 故障应拒绝新动作")
	}
	if obs := door.Observe(); obs.Health != HealthFaulted || len(obs.Faults) != 1 || obs.Faults[0] != "stuck" {
		t.Errorf("stuck 观测应 FAULTED: %+v", obs)
	}
	door.(FaultInjector).SetFault("")
	if err := door.Send("CMD-10", &rcsv1.DeviceAction{ActionType: "gate.request_passage"}); err != nil {
		t.Errorf("清除故障后应可用: %v", err)
	}
}

// waitDone 等待命令完成。
func waitDone(t *testing.T, d Driver, commandID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if d.Query(commandID) == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("命令 %s 未完成", commandID)
}

// TestObservationCargoLiftVehicleLessHold 观测投影：货物提升机的平台由
// cargoTransfer 持续持有，源车退出后（无车）持有身份不得丢失。
func TestObservationCargoLiftVehicleLessHold(t *testing.T) {
	device := "clift-01"
	drv, err := NewDriver("site-a", &DeviceConfig{ID: device, Kind: KindCargoLift,
		Channel: 1, MoveTrigger: MoveTriggerOnExit})
	if err != nil {
		t.Fatalf("提升机模拟驱动构造失败: %v", err)
	}
	put := map[string]any{"cargoTransferId": "CT-1", "handoverId": "HO-1",
		"loadId": "L1", "vehicleId": "AGV-1", "sourceFloorId": "F1", "targetFloorId": "F3"}
	pick := map[string]any{"cargoTransferId": "CT-1", "handoverId": "HO-2",
		"loadId": "L1", "vehicleId": "AGV-2", "sourceFloorId": "F1", "targetFloorId": "F3"}
	send := func(commandID, actionType string, params map[string]any) {
		t.Helper()
		if err := drv.Send(commandID, &rcsv1.DeviceAction{ActionType: actionType,
			Parameters: mustParams(t, params)}); err != nil {
			t.Fatalf("%s 失败: %v", actionType, err)
		}
		waitDone(t, drv, commandID)
	}
	// 源车放货 → 进入 → 退出：退出后货物在位、车已离开，持有只剩运输单。
	send("CMD-1", "cargoLift.request_dropoff", put)
	send("CMD-2", "cargoLift.entering", put)
	send("CMD-3", "cargoLift.leaving", put)
	obs := drv.Observe()
	holds := obs.HeldBy(device)
	if len(holds) != 1 {
		t.Fatalf("源车退出后应保留唯一无车持有: %+v", holds)
	}
	if !holds[0].VehicleLess() || holds[0].CargoTransferID != "CT-1" {
		t.Fatalf("无车持有身份错误: %+v", holds[0])
	}
	if len(obs.Resources) != 1 || obs.Resources[0].Occupancy != OccupancyOccupied {
		t.Fatalf("平台占用投影错误: %+v", obs.Resources)
	}
	// 目标侧取货 → 进入 → 退出后释放持有。
	send("CMD-4", "cargoLift.request_pickup", pick)
	send("CMD-5", "cargoLift.entering", pick)
	send("CMD-6", "cargoLift.leaving", pick)
	if holds := drv.Observe().HeldBy(device); len(holds) != 0 {
		t.Fatalf("交接完成后应释放平台持有: %+v", holds)
	}
	// 源车在位期间（尚未退出）持有者带车，便于交通层区分占用方。
	second, err := NewDriver("site-a", &DeviceConfig{ID: device, Kind: KindCargoLift,
		Channel: 1, MoveTrigger: MoveTriggerOnExit})
	if err != nil {
		t.Fatalf("提升机模拟驱动构造失败: %v", err)
	}
	if err := second.Send("CMD-1", &rcsv1.DeviceAction{ActionType: "cargoLift.request_dropoff",
		Parameters: mustParams(t, map[string]any{"cargoTransferId": "CT-2", "handoverId": "HO-3",
			"loadId": "L2", "vehicleId": "AGV-3", "sourceFloorId": "F1", "targetFloorId": "F2"})}); err != nil {
		t.Fatalf("放货请求失败: %v", err)
	}
	waitDone(t, second, "CMD-1")
	if err := second.Send("CMD-2", &rcsv1.DeviceAction{ActionType: "cargoLift.entering",
		Parameters: mustParams(t, map[string]any{"cargoTransferId": "CT-2", "handoverId": "HO-3",
			"loadId": "L2", "vehicleId": "AGV-3", "sourceFloorId": "F1", "targetFloorId": "F2"})}); err != nil {
		t.Fatalf("源车进入失败: %v", err)
	}
	waitDone(t, second, "CMD-2")
	if holds := second.Observe().HeldBy(device); len(holds) != 0 {
		t.Fatalf("货物未在位（车在平台内）时不登记保留持有: %+v", holds)
	}
}

// TestServiceSnapshotProjection 统一观测到快照的投影：故障多码、占用与来源。
func TestServiceSnapshotProjection(t *testing.T) {
	svc, err := NewService(Config{SiteID: "site-a", StaleAfter: 30, Devices: []DeviceConfig{
		{ID: "clift-01", Kind: KindCargoLift, Channel: 1, MoveTrigger: MoveTriggerOnExit},
	}})
	if err != nil {
		t.Fatalf("服务构造失败: %v", err)
	}
	defer func() { _ = svc.Close() }()
	snap, err := svc.GetDeviceState(t.Context(), &rcsv1.DeviceRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a"}, DeviceId: "clift-01",
	})
	if err != nil {
		t.Fatalf("查询状态失败: %v", err)
	}
	if snap.GetMode() != rcsv1.DeviceSnapshot_AUTOMATIC || len(snap.GetResourceObservations()) != 0 {
		t.Fatalf("空闲设施快照错误: %+v", snap)
	}
}

// TestChargerStartEvidenceSemantics 充电语义：启充证据到达后 charger.start 置
// SUCCEEDED（物理启充动作完成），但充电业务仍在运行（阶段 CHARGING），
// 且停充不被"启动命令已成功"阻塞。
func TestChargerStartEvidenceSemantics(t *testing.T) {
	profile := &DeviceProfile{DeviceID: "charge-01", ProfileID: ProfileChargerVirtual,
		Transport: "udp", ChargingType: "VIRTUAL", ResourceID: "charger-pos-01"}
	svc, err := NewService(Config{SiteID: "site-a", StaleAfter: 30, Devices: []DeviceConfig{
		{ID: "charge-01", Kind: KindCharger, ProfileID: ProfileChargerVirtual, Profile: profile},
	}})
	if err != nil {
		t.Fatalf("服务构造失败: %v", err)
	}
	defer func() { _ = svc.Close() }()
	ctx := t.Context()
	session := &rcsv1.DeviceSession{DeviceId: "charge-01", SessionGeneration: 1}
	send := func(commandID, actionType string) rcsv1.ExecutionState {
		t.Helper()
		_, err := svc.SendCommand(ctx, &rcsv1.SendCommandRequest{
			Context: &rcsv1.RequestContext{SiteId: "site-a"}, Target: session,
			CommandId: commandID, AttemptNo: 1,
			Payload: &rcsv1.SendCommandRequest_PeripheralAction{
				PeripheralAction: &rcsv1.DeviceAction{ActionType: actionType,
					Parameters: mustParams(t, map[string]any{"vehicleId": "AGV-1", "sessionId": "S-1"})},
			},
		})
		if err != nil {
			t.Fatalf("下发 %s 失败: %v", actionType, err)
		}
		reply, err := svc.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context: &rcsv1.RequestContext{SiteId: "site-a"}, Target: session, CommandId: commandID,
		})
		if err != nil {
			t.Fatalf("查询 %s 失败: %v", actionType, err)
		}
		return reply.GetEvidence().GetState()
	}
	if st := send("CMD-C1", "charger.start"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("无启充证据前应 RUNNING: %v", st)
	}
	// 启充证据到达（虚拟桩由车端证据确认）。
	evidence, ok := svc.devices["charge-01"].driver.(ChargingEvidence)
	if !ok || !evidence.ReportVehicleCharge("AGV-1", true, time.Now()) {
		t.Fatalf("虚拟桩应接受车端充电证据")
	}
	if st := send("CMD-C1", "charger.start"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("启充证据到达后 start 应 SUCCEEDED: %v", st)
	}
	obs, ok := svc.DeviceObservation("charge-01")
	if !ok || obs.Phase != "CHARGING" {
		t.Fatalf("启动命令成功后充电业务仍在运行（阶段 CHARGING）: %+v", obs)
	}
	if obs.Charging == nil || !*obs.Charging {
		t.Fatalf("充电证据应投影为 true: %+v", obs.Charging)
	}
	// 停充不被阻塞：长充电不是短动作，也不因 start 已成功而拒绝 STOP。
	if st := send("CMD-C2", "charger.stop"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("停充应被受理并等待停充证据: %v", st)
	}
	if !evidence.ReportVehicleCharge("AGV-1", false, time.Now()) {
		t.Fatalf("虚拟桩应接受车端停充证据")
	}
	if st := send("CMD-C2", "charger.stop"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("停充证据到达后 stop 应 SUCCEEDED: %v", st)
	}
	if obs, _ := svc.DeviceObservation("charge-01"); obs.Phase != "STOPPED" {
		t.Fatalf("停充后阶段应为 STOPPED: %+v", obs)
	}
}

func TestTelemetryStoreQuery(t *testing.T) {
	st := NewTelemetryStore(10)
	base := time.Now().Add(-time.Minute)
	// 写入 12 条（容量 10）：最旧 2 条被覆盖丢弃。
	for i := 0; i < 12; i++ {
		st.Add([]sample{{
			subjectID: "AGV-1", metricName: "soc",
			at: base.Add(time.Duration(i) * time.Second), value: float64(100 - i),
		}})
	}
	accepted, dropped := st.Add([]sample{{
		subjectID: "AGV-1", metricName: "soc",
		at: base.Add(20 * time.Second), value: 80,
	}})
	if accepted != 1 || dropped != 0 {
		t.Errorf("写入结果错误: accepted=%d dropped=%d", accepted, dropped)
	}
	// 查询时间范围：from 早于窗口起点 → incomplete；容量 10 保留最新 10 条。
	items, incomplete, lastAt, _ := st.Query("AGV-1", "soc",
		base.Add(-time.Hour), time.Now(), 100, time.Time{})
	if incomplete != true {
		t.Errorf("早于窗口起点应 incomplete")
	}
	if len(items) != 10 || items[len(items)-1].value != 80 {
		t.Errorf("查询结果错误: len=%d last=%v", len(items), items[len(items)-1].value)
	}
	if lastAt == nil {
		t.Errorf("应返回最新样本时间")
	}
	// 分页：limit 1 返回游标。
	items2, _, _, next := st.Query("AGV-1", "soc", time.Time{}, time.Now(), 1, time.Time{})
	if len(items2) != 1 || next.IsZero() {
		t.Errorf("分页错误: len=%d next=%v", len(items2), next)
	}
	// 指标隔离：未写入指标无结果。
	items3, _, _, _ := st.Query("AGV-1", "soc2", time.Time{}, time.Now(), 100, time.Time{})
	if len(items3) != 0 {
		t.Errorf("指标隔离失败: %d", len(items3))
	}
}

func TestCapabilitiesByKind(t *testing.T) {
	// elevator 为正式 kind；lift 是同一套电梯动作的兼容别名。
	elevatorActions := []string{"elevator.call", "elevator.boarded", "elevator.close",
		"elevator.move", "elevator.open", "elevator.exited", "elevator.clear",
		"elevator.release", "elevator.reset", "lift.request_floor"}
	for kind, want := range map[string][]string{
		KindGate: {"gate.request_passage", "gate.open", "gate.close",
			"gate.hold_open", "gate.hold_close", "gate.reset"},
		KindElevator: elevatorActions,
		KindLift:     elevatorActions,
		KindConveyor: {"conveyor.request_transfer", "conveyor.enter", "conveyor.leave",
			"conveyor.release", "conveyor.stop", "conveyor.reset"},
		KindCharger: {"charger.start", "charger.stop", "charger.stop_only", "charger.release"},
		KindCargoLift: {"cargoLift.request_dropoff", "cargoLift.request_pickup",
			"cargoLift.entering", "cargoLift.leaving", "cargoLift.move"},
	} {
		got := capabilitiesFor(kind)
		if len(got) != len(want) {
			t.Errorf("%s 能力数量 %d，期望 %d", kind, len(got), len(want))
			continue
		}
		for i := range got {
			if got[i].GetActionType() != want[i] {
				t.Errorf("%s 能力 %s，期望 %s", kind, got[i].GetActionType(), want[i])
			}
		}
	}
}

// hasActionType 判断能力矩阵是否包含指定动作。
func hasActionType(actions []*rcsv1.SupportedAction, want string) bool {
	for _, action := range actions {
		if action.GetActionType() == want {
			return true
		}
	}
	return false
}
