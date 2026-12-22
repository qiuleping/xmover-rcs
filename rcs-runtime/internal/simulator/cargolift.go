package simulator

// 货物提升机（cargoLift）模拟设施（D12-P7 前置，24 §8）。
//
// 与既有门/电梯/滚筒线/充电桩的通用 FacilitySim 分开建模：提升机要求
// 通道 1–4、地址块 0x6D–0x80、9 个设备阶段、货物在位与跨层持有的持续语义，
// 用单一字符串状态机表达不了。本文件实现：
//   - 通道地址块 B=0x6D+5*(n-1)，B+1 当前层只读、B+2 握手、B+3 目标层、
//     B+4 入口层，单通道复位 0x0600+n（24 §3.1/§8.1）；
//   - 9 阶段状态机 RESERVED…RELEASED（24 §8.3）；
//   - moveTrigger=ON_EXIT / TARGET_WRITE 两种移动触发语义（V12-R3）；
//   - 出口预授权（到位前零寄存器写）与无车持有等待图，供 P-44/P-45 候选锚点
//     产出可重复证据；
//   - 全部事件经固定种子 Recorder 记录，同种子可重放。

import (
	"fmt"
	"sync"
)

// 提升机通道与地址块参数（24 §3.1）。
const (
	CargoLiftChannelMax    = 4
	CargoLiftBaseAddress   = 0x6D
	CargoLiftBlockSize     = 5
	CargoLiftResetBase     = 0x0600
	cargoRegStatus         = 0
	cargoRegCurrentFloor   = 1
	cargoRegHandshake      = 2
	cargoRegTargetFloor    = 3
	cargoRegEntryFloor     = 4
	cargoWriteSingleWord   = 6
	cargoHandshakeGet      = 0x01
	cargoHandshakeEnter    = 0x02
	cargoHandshakeLeave    = 0x04
	cargoHandshakePut      = 0x08
	cargoPartialWriteFault = "partial_write"
)

// moveTrigger 两种触发语义（24 §8.3 / V12-R3）：ON_EXIT 在放货退出后按预设
// 目标自动移动；TARGET_WRITE 只在独立 cargoLift.move 写 B+3 时移动。
const (
	MoveTriggerOnExit      = "ON_EXIT"
	MoveTriggerTargetWrite = "TARGET_WRITE"
)

// 提升机 9 个设备阶段（与 periph.CargoStage* 同名，跨包一致性由单测锁定）。
const (
	CargoStageReserved      = "RESERVED"
	CargoStagePutRequested  = "PUT_REQUESTED"
	CargoStagePutAllowed    = "PUT_ALLOWED"
	CargoStageCargoLoaded   = "CARGO_LOADED"
	CargoStageCargoMoving   = "CARGO_MOVING"
	CargoStageAtTarget      = "AT_TARGET"
	CargoStageGetRequested  = "GET_REQUESTED"
	CargoStageCargoUnloaded = "CARGO_UNLOADED"
	CargoStageReleased      = "RELEASED"
)

// 提升机动作前缀：统一 cargoLift.*（lift.* 仍只表示机器人电梯）。
const (
	CargoLiftActionDropoff = "cargoLift.request_dropoff"
	CargoLiftActionPickup  = "cargoLift.request_pickup"
	CargoLiftActionEnter   = "cargoLift.entering"
	CargoLiftActionLeave   = "cargoLift.leaving"
	CargoLiftActionMove    = "cargoLift.move"
)

// 候车等待原因（无车持有等待图，P-45 候选锚点）。
const (
	cargoWaitSourceEnter = "sourceVehicleEnter"
	cargoWaitArrival     = "targetFloorArrival"
	cargoWaitTargetEnter = "targetVehicleEnter"
	cargoWaitReasonNoCar = "NO_VEHICLE"
)

// CargoLiftWrite 是一次寄存器写入证据（地址+字值，功能码固定 FC06）。
type CargoLiftWrite struct {
	Function int `json:"function"`
	Offset   int `json:"offset"`
	Address  int `json:"address"`
	Value    int `json:"value"`
}

// CargoLiftTransfer 是一条已完成的跨层货物运输单。
type CargoLiftTransfer struct {
	CargoTransferID string `json:"cargoTransferId"`
	LoadID          string `json:"loadId"`
	SourceFloorID   string `json:"sourceFloorId"`
	TargetFloorID   string `json:"targetFloorId"`
	SourceVehicleID string `json:"sourceVehicleId"`
	TargetVehicleID string `json:"targetVehicleId"`
}

// CargoWaitEdge 是等待图的一条边：运输单持有平台货物、当前等待的对象。
// 无车持有时 Reason 固定为 NO_VEHICLE，WaitingFor 指明还缺哪一端动作。
type CargoWaitEdge struct {
	CargoTransferID   string `json:"cargoTransferId"`
	LoadID            string `json:"loadId"`
	Stage             string `json:"stage"`
	WaitingFor        string `json:"waitingFor"`
	Reason            string `json:"reason"`
	TargetFloorID     string `json:"targetFloorId"`
	ExitPreauthorized bool   `json:"exitPreauthorized"`
}

// CargoLiftSim 是货物提升机模拟设施：9 阶段状态机 + 寄存器写入 + 等待图。
type CargoLiftSim struct {
	id          string
	channel     int
	moveTrigger string
	rec         *Recorder

	mu          sync.Mutex
	stage       string
	cargo       bool
	allowed     bool
	transfer    string
	load        string
	source      string
	target      string
	current     string
	handshake   int
	srcCar      string
	dstCar      string
	inside      string
	preauth     bool
	fault       string
	transitions []string
	writes      []CargoLiftWrite
	done        []CargoLiftTransfer
	actions     map[string]int64
}

// NewCargoLiftSim 构造提升机模拟设施：校验通道（1–4）与 moveTrigger，
// 非法配置直接返回错误，调用方不会登记该设施（零网络写）。
func NewCargoLiftSim(id string, channel int, moveTrigger string, rec *Recorder) (*CargoLiftSim, error) {
	if channel < 1 || channel > CargoLiftChannelMax {
		return nil, fmt.Errorf("货物提升机 %s 通道 %d 非法（1–%d）", id, channel, CargoLiftChannelMax)
	}
	switch moveTrigger {
	case MoveTriggerOnExit, MoveTriggerTargetWrite:
	default:
		return nil, fmt.Errorf("货物提升机 %s moveTrigger %q 非法（%s/%s）",
			id, moveTrigger, MoveTriggerOnExit, MoveTriggerTargetWrite)
	}
	return &CargoLiftSim{
		id: id, channel: channel, moveTrigger: moveTrigger, rec: rec,
		stage: CargoStageReserved, actions: make(map[string]int64),
	}, nil
}

// ID 返回设施 ID。
func (c *CargoLiftSim) ID() string { return c.id }

// Kind 返回设施类型。
func (c *CargoLiftSim) Kind() string { return KindCargoLift }

// MoveTrigger 返回 profile 冻结的移动触发语义。
func (c *CargoLiftSim) MoveTrigger() string { return c.moveTrigger }

// BaseAddress 返回该通道地址块起点。
func (c *CargoLiftSim) BaseAddress() int {
	return CargoLiftBaseAddress + CargoLiftBlockSize*(c.channel-1)
}

// ResetRegister 返回单通道复位地址 0x0600+n。
func (c *CargoLiftSim) ResetRegister() int { return CargoLiftResetBase + c.channel }

// Stage 返回当前设备阶段。
func (c *CargoLiftSim) Stage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stage
}

// CargoPresent 返回平台货物在位。
func (c *CargoLiftSim) CargoPresent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cargo
}

// Command 执行 cargoLift.* 动作；参数非法、阶段不符或货物位冲突时拒绝且
// 不写任何寄存器（拒绝类请求零写，P-31/P-34）。
func (c *CargoLiftSim) Command(action string, params map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fault != "" && c.fault != cargoPartialWriteFault {
		c.rec.Record("fault_blocked", c.id, action)
		return fmt.Errorf("提升机 %s 故障(%s)，动作 %s 被拒绝", c.id, c.fault, action)
	}
	switch action {
	case CargoLiftActionDropoff:
		return c.applyDropoff(params, c.fault == cargoPartialWriteFault)
	case CargoLiftActionPickup:
		return c.applyPickup(params)
	case CargoLiftActionEnter:
		return c.applyEntering(params)
	case CargoLiftActionLeave:
		return c.applyLeaving(params)
	case CargoLiftActionMove:
		return c.applyMove(params)
	default:
		return fmt.Errorf("提升机 %s 不支持动作 %s（允许 %s/%s/%s/%s/%s）", c.id,
			action, CargoLiftActionDropoff, CargoLiftActionPickup,
			CargoLiftActionEnter, CargoLiftActionLeave, CargoLiftActionMove)
	}
}

// applyDropoff 源层放货：B+2=8、B+4=源层、B+3=目标层（24 §8.3 PUT_REQUESTED）。
func (c *CargoLiftSim) applyDropoff(params map[string]any, partial bool) error {
	transferID := paramString(params, "cargoTransferId")
	loadID := paramString(params, "loadId")
	vehicleID := paramString(params, "vehicleId")
	sourceFloor := paramString(params, "sourceFloorId")
	targetFloor := paramString(params, "targetFloorId")
	if c.stage != CargoStageReserved && c.stage != CargoStageReleased {
		return fmt.Errorf("阶段 %s 不允许放货请求（仅 %s/%s）", c.stage, CargoStageReserved, CargoStageReleased)
	}
	if c.cargo {
		return fmt.Errorf("平台货物在位，禁止新放货")
	}
	if c.inside != "" {
		return fmt.Errorf("平台仍有车辆 %s，禁止新放货", c.inside)
	}
	if transferID == "" || loadID == "" || sourceFloor == "" || targetFloor == "" {
		return fmt.Errorf("放货请求缺少 cargoTransferId/loadId/sourceFloorId/targetFloorId")
	}
	if sourceFloor == targetFloor {
		return fmt.Errorf("源层 %s 与目标层相同，非跨层运输", sourceFloor)
	}
	sourceCode, err := cargoFloorCode(sourceFloor)
	if err != nil {
		return err
	}
	targetCode, err := cargoFloorCode(targetFloor)
	if err != nil {
		return err
	}
	c.write(cargoRegHandshake, cargoHandshakePut)
	if partial {
		c.record("cargo_lift_partial", transferID, "B+2=8 后写入中断，结果未知")
		return nil
	}
	c.write(cargoRegEntryFloor, sourceCode)
	c.write(cargoRegTargetFloor, targetCode)
	c.transfer, c.load = transferID, loadID
	c.source, c.target = sourceFloor, targetFloor
	c.current = sourceFloor
	c.handshake = cargoHandshakePut
	c.allowed = true
	c.srcCar = vehicleID
	c.setStage(CargoStagePutRequested)
	c.bump(actionDropoffKey)
	c.record("cargo_lift_transfer", transferID,
		fmt.Sprintf("dropoff load=%s %s->%s vehicle=%s", loadID, sourceFloor, targetFloor, vehicleID))
	return nil
}

// actionDropoffKey 是动作计数键。
const actionDropoffKey = "cargoLift.request_dropoff"

// applyEntering 车辆进入：B+2=2；源侧进入后进入 PUT_ALLOWED。
func (c *CargoLiftSim) applyEntering(params map[string]any) error {
	vehicleID := paramString(params, "vehicleId")
	transferID := paramString(params, "cargoTransferId")
	if transferID != "" && transferID != c.transfer {
		return fmt.Errorf("运输单 %s 与平台持有 %s 不一致", transferID, c.transfer)
	}
	if c.inside != "" {
		return fmt.Errorf("平台已有车辆 %s", c.inside)
	}
	switch c.stage {
	case CargoStagePutRequested:
		if !c.allowed {
			return fmt.Errorf("允许进入位未置位，禁止源车进入")
		}
		if vehicleID != c.srcCar {
			return fmt.Errorf("车辆 %s 不是运输单源车 %s", vehicleID, c.srcCar)
		}
		c.write(cargoRegHandshake, cargoHandshakeEnter)
		c.handshake = cargoHandshakeEnter
		c.inside = vehicleID
		c.setStage(CargoStagePutAllowed)
	case CargoStageGetRequested:
		if !c.allowed {
			return fmt.Errorf("允许进入位未置位，禁止目标车取货")
		}
		if vehicleID != c.dstCar {
			return fmt.Errorf("车辆 %s 不是运输单目标车 %s", vehicleID, c.dstCar)
		}
		c.write(cargoRegHandshake, cargoHandshakeEnter)
		c.handshake = cargoHandshakeEnter
		c.inside = vehicleID
	default:
		return fmt.Errorf("阶段 %s 不允许进入", c.stage)
	}
	c.bump(CargoLiftActionEnter)
	c.record("cargo_lift_enter", c.transfer, "vehicle="+vehicleID)
	return nil
}

// applyLeaving 车辆退出：B+2=4。源侧退出=放货完成（货物在位、平台持续持有），
// 目标侧退出=取货完成并释放整体授权（24 §8.3 CARGO_LOADED/CARGO_UNLOADED/RELEASED）。
func (c *CargoLiftSim) applyLeaving(params map[string]any) error {
	vehicleID := paramString(params, "vehicleId")
	if c.inside == "" || c.inside != vehicleID {
		return fmt.Errorf("车辆 %s 未在平台内，禁止退出握手", vehicleID)
	}
	switch c.stage {
	case CargoStagePutAllowed:
		c.write(cargoRegHandshake, cargoHandshakeLeave)
		c.handshake = cargoHandshakeLeave
		c.cargo = true
		c.inside = ""
		c.record("cargo", c.id, "present")
		c.setStage(CargoStageCargoLoaded)
		c.setStage(CargoStageCargoMoving)
		if c.moveTrigger == MoveTriggerOnExit {
			c.moveToTarget("ON_EXIT")
		} else {
			c.recordHoldWait()
		}
	case CargoStageGetRequested:
		if !c.cargo {
			return fmt.Errorf("平台无货，禁止空载退出握手")
		}
		c.write(cargoRegHandshake, cargoHandshakeLeave)
		c.handshake = cargoHandshakeLeave
		c.cargo = false
		c.inside = ""
		c.record("cargo", c.id, "absent")
		c.setStage(CargoStageCargoUnloaded)
		c.done = append(c.done, CargoLiftTransfer{
			CargoTransferID: c.transfer, LoadID: c.load,
			SourceFloorID: c.source, TargetFloorID: c.target,
			SourceVehicleID: c.srcCar, TargetVehicleID: vehicleID,
		})
		c.record("cargo_lift_transfer", c.transfer,
			fmt.Sprintf("completed load=%s %s->%s %s->%s", c.load, c.source, c.target, c.srcCar, vehicleID))
		c.transfer, c.load, c.source, c.target = "", "", "", ""
		c.srcCar, c.dstCar, c.preauth, c.allowed = "", "", false, false
		c.setStage(CargoStageReleased)
	default:
		return fmt.Errorf("阶段 %s 不允许退出握手", c.stage)
	}
	c.bump(CargoLiftActionLeave)
	c.record("cargo_lift_leave", c.id, "vehicle="+vehicleID)
	return nil
}

// applyMove 独立跨层移动：仅 TARGET_WRITE 可用，ON_EXIT 重复触发必须拒绝
// （V12-R3：重复触发会造成平台误动作）。
func (c *CargoLiftSim) applyMove(params map[string]any) error {
	transferID := paramString(params, "cargoTransferId")
	loadID := paramString(params, "loadId")
	targetFloor := paramString(params, "targetFloorId")
	if c.moveTrigger != MoveTriggerTargetWrite {
		return fmt.Errorf("moveTrigger=%s 已在放货退出后自动移动，禁止重复触发", c.moveTrigger)
	}
	if c.stage != CargoStageCargoMoving {
		return fmt.Errorf("阶段 %s 不允许独立移动（仅 %s）", c.stage, CargoStageCargoMoving)
	}
	if !c.cargo {
		return fmt.Errorf("平台无货，禁止移动")
	}
	if transferID != c.transfer || loadID != c.load {
		return fmt.Errorf("运输单/货物与平台持有不一致，禁止移动")
	}
	if targetFloor != c.target {
		return fmt.Errorf("目标层 %s 与运输单目标层 %s 不一致", targetFloor, c.target)
	}
	c.moveToTarget("TARGET_WRITE")
	c.bump(CargoLiftActionMove)
	c.record("cargo_lift_move", c.transfer, fmt.Sprintf("target=%s trigger=TARGET_WRITE", c.target))
	return nil
}

// applyPickup 目标层取货：到位后写 B+2=1 与 B+4；未到位只登记出口预授权，
// 零寄存器写，等 AT_TARGET 再落 PLC（§8-6/P-44 候选锚点）。
func (c *CargoLiftSim) applyPickup(params map[string]any) error {
	transferID := paramString(params, "cargoTransferId")
	loadID := paramString(params, "loadId")
	targetFloor := paramString(params, "targetFloorId")
	vehicleID := paramString(params, "vehicleId")
	if !c.cargo {
		return fmt.Errorf("平台无货，禁止取货请求")
	}
	if transferID != c.transfer || loadID != c.load {
		return fmt.Errorf("运输单/货物与平台持有不一致，平台货物继续持有")
	}
	if targetFloor != "" && targetFloor != c.target {
		return fmt.Errorf("取货层 %s 与运输单目标层 %s 不一致", targetFloor, c.target)
	}
	switch c.stage {
	case CargoStageAtTarget:
		c.authorizePickup(vehicleID)
	case CargoStageGetRequested:
		if c.dstCar != vehicleID {
			return fmt.Errorf("取货授权已属于车辆 %s", c.dstCar)
		}
	case CargoStageCargoLoaded, CargoStageCargoMoving:
		c.preauth = true
		c.dstCar = vehicleID
		c.record("cargo_lift_preauth", c.transfer,
			fmt.Sprintf("exitPreauthorized vehicle=%s stage=%s", vehicleID, c.stage))
		c.recordHoldWait()
	default:
		return fmt.Errorf("阶段 %s 不允许取货请求", c.stage)
	}
	c.bump(CargoLiftActionPickup)
	return nil
}

// authorizePickup 在 AT_TARGET 写 B+2=1 与 B+4=入口层，进入 GET_REQUESTED。
func (c *CargoLiftSim) authorizePickup(vehicleID string) {
	code, err := cargoFloorCode(c.target)
	if err != nil {
		return
	}
	c.write(cargoRegHandshake, cargoHandshakeGet)
	c.write(cargoRegEntryFloor, code)
	c.handshake = cargoHandshakeGet
	c.dstCar = vehicleID
	c.allowed = true
	c.preauth = false
	c.setStage(CargoStageGetRequested)
	c.record("cargo_lift_pickup", c.transfer, fmt.Sprintf("authorized vehicle=%s", vehicleID))
}

// moveToTarget 写 B+3=目标层、当前层推进到目标层并进入 AT_TARGET；
// 已登记出口预授权时，到位后立即落地取货授权（零提前写）。
func (c *CargoLiftSim) moveToTarget(trigger string) {
	if code, err := cargoFloorCode(c.target); err == nil {
		c.write(cargoRegTargetFloor, code)
	}
	from := c.current
	c.current = c.target
	c.setStage(CargoStageAtTarget)
	c.record("cargo_lift_move", c.transfer,
		fmt.Sprintf("%s->%s trigger=%s", from, c.current, trigger))
	if c.preauth {
		c.authorizePickup(c.dstCar)
	}
	c.recordHoldWait()
}

// recordHoldWait 在无车持有时登记等待图边（同一阶段只登记一次）。
func (c *CargoLiftSim) recordHoldWait() {
	if c.transfer == "" {
		return
	}
	edge, ok := c.waitEdge()
	if !ok {
		return
	}
	c.record("cargo_lift_hold_wait", c.transfer,
		fmt.Sprintf("%s@%s reason=%s", edge.WaitingFor, edge.Stage, edge.Reason))
}

// waitEdge 计算当前无车持有的等待图边；有车在平台或无持有货物时无等待边。
func (c *CargoLiftSim) waitEdge() (CargoWaitEdge, bool) {
	if c.inside != "" || c.transfer == "" {
		return CargoWaitEdge{}, false
	}
	switch c.stage {
	case CargoStagePutRequested:
		return CargoWaitEdge{
			CargoTransferID: c.transfer, LoadID: c.load, Stage: c.stage,
			WaitingFor: cargoWaitSourceEnter, Reason: cargoWaitReasonNoCar,
			TargetFloorID: c.target,
		}, true
	case CargoStageCargoLoaded, CargoStageCargoMoving, CargoStageAtTarget, CargoStageGetRequested:
		waitingFor := cargoWaitArrival
		if c.stage == CargoStageAtTarget || c.stage == CargoStageGetRequested {
			waitingFor = cargoWaitTargetEnter
		}
		return CargoWaitEdge{
			CargoTransferID: c.transfer, LoadID: c.load, Stage: c.stage,
			WaitingFor: waitingFor, Reason: cargoWaitReasonNoCar,
			TargetFloorID: c.target, ExitPreauthorized: c.preauth,
		}, true
	default:
		return CargoWaitEdge{}, false
	}
}

// WaitGraph 返回当前等待图全部边（P-45 无车持有候选锚点证据）。
func (c *CargoLiftSim) WaitGraph() []CargoWaitEdge {
	c.mu.Lock()
	defer c.mu.Unlock()
	edge, ok := c.waitEdge()
	if !ok {
		return nil
	}
	return []CargoWaitEdge{edge}
}

// SetFault 注入故障：stuck 拒绝新动作；partial_write 让放货只落第一步写入。
func (c *CargoLiftSim) SetFault(fault string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fault = fault
	c.rec.Record("fault", c.id, fault)
}

// Status 返回设施状态快照（阶段、货物位、楼层、握手、写入证据与等待图）。
func (c *CargoLiftSim) Status() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	actions := make(map[string]int64, len(c.actions))
	for k, v := range c.actions {
		actions[k] = v
	}
	writes := append([]CargoLiftWrite(nil), c.writes...)
	done := append([]CargoLiftTransfer(nil), c.done...)
	transitions := append([]string(nil), c.transitions...)
	graph := []CargoWaitEdge{}
	if edge, ok := c.waitEdge(); ok {
		graph = append(graph, edge)
	}
	return map[string]any{
		"id": c.id, "kind": KindCargoLift, "state": c.stage, "stage": c.stage,
		"channel": c.channel, "baseAddress": c.BaseAddress(), "resetRegister": c.ResetRegister(),
		"moveTrigger": c.moveTrigger, "cargoPresent": c.cargo, "allowedEnter": c.allowed,
		"cargoTransferId": c.transfer, "loadId": c.load,
		"sourceFloorId": c.source, "targetFloorId": c.target, "currentFloorId": c.current,
		"handshake": c.handshake, "sourceVehicleId": c.srcCar, "targetVehicleId": c.dstCar,
		"vehicleInside": c.inside, "exitPreauthorized": c.preauth,
		"fault": c.fault, "actions": actions, "writes": writes,
		"transitions": transitions, "completedTransfers": done, "waitGraph": graph,
	}
}

// write 登记一次 FC06 写入；B（状态位）与 B+1（当前层）永不写入。
func (c *CargoLiftSim) write(offset, value int) {
	c.writes = append(c.writes, CargoLiftWrite{
		Function: cargoWriteSingleWord, Offset: offset,
		Address: c.BaseAddress() + offset, Value: value,
	})
	c.rec.Record("plc_write", c.id, fmt.Sprintf("%04X=%04X", c.BaseAddress()+offset, value))
}

// setStage 推进阶段并记录迁移序列。
func (c *CargoLiftSim) setStage(stage string) {
	if c.stage == stage {
		return
	}
	c.transitions = append(c.transitions, c.stage+"->"+stage)
	c.stage = stage
	c.rec.Record("cargo_lift_stage", c.id, stage)
}

// bump 递增动作计数。
func (c *CargoLiftSim) bump(action string) {
	c.actions[action]++
	c.rec.Bump("action", c.id)
	c.rec.Record("action", c.id, action)
}

// record 记录一条提升机事件（固定种子可重放）。
func (c *CargoLiftSim) record(kind, subject, detail string) {
	c.rec.Record(kind, subject, detail)
}

// paramString 读取动作参数中的字符串值。
func paramString(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := params[key].(string); ok {
		return v
	}
	return ""
}

// cargoFloorCode 把楼层 ID（如 F1）换算为 PLC 楼层数值字；缺数值编码直接拒绝，
// 避免隐式猜测把平台送到错误楼层。
func cargoFloorCode(floorID string) (int, error) {
	digits := 0
	for i := len(floorID); i > 0; i-- {
		if floorID[i-1] < '0' || floorID[i-1] > '9' {
			break
		}
		digits++
	}
	if digits == 0 {
		return 0, fmt.Errorf("楼层 ID %q 缺少数值编码（形如 F1）", floorID)
	}
	code := 0
	for _, ch := range floorID[len(floorID)-digits:] {
		code = code*10 + int(ch-'0')
	}
	if code <= 0 || code > 0xFFFF {
		return 0, fmt.Errorf("楼层 ID %q 的数值编码非法", floorID)
	}
	return code, nil
}
