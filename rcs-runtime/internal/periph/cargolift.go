package periph

// 货物提升机（cargoLift）模拟驱动（D12-P7 前置，24 §8 / 25 §2.1 N15-7）。
//
// 与机器人电梯（lift）完全独立的设备类型与地址段：通道 1–4，块起始
// 0x6D+5*(n-1)（0x6D/0x72/0x77/0x7C），5 字/通道，B+2 握手、B+3 目标层、
// B+4 入口层，B+1 当前层只读，单通道复位 0x0600+n。动作前缀统一
// cargoLift.*，既有 lift.request_floor 仍只表示电梯，作为兼容别名保留。
//
// 模拟驱动按 24 §8.3 的 9 个设备阶段推进，并把每次寄存器写入登记为可核对
// 证据（地址/值/功能码），供 P-31–P-34 与 §8-6/§8-7 候选锚点复用；任何
// 阶段不符、货物位冲突或运输单不匹配的请求都在写入前拒绝（零寄存器写）。

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 货物提升机动作类型（24 §2.3）。lift.* 不承载该设备语义。
const (
	actionCargoLiftDropoff = "cargoLift.request_dropoff"
	actionCargoLiftPickup  = "cargoLift.request_pickup"
	actionCargoLiftEnter   = "cargoLift.entering"
	actionCargoLiftLeave   = "cargoLift.leaving"
	actionCargoLiftMove    = "cargoLift.move"
)

// profileCargoLift 是本站点冻结的提升机协议 profile（25 V12-D1）。
const profileCargoLift = "cargoLift.legacyPlc.v1"

// moveTrigger 取值（24 §8.3 / V12-R3）：放货退出后自动移动，或仅在独立
// move 写入目标层时移动。两种语义必须由 profile 冻结，禁止同时触发。
const (
	MoveTriggerOnExit      = "ON_EXIT"
	MoveTriggerTargetWrite = "TARGET_WRITE"
)

// 9 个设备阶段（24 §8.3）。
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

// cargoStages 返回阶段顺序，便于按 24 §8.3 核对跨层链路是否缺阶段。
func cargoStages() []string {
	return []string{
		CargoStageReserved, CargoStagePutRequested, CargoStagePutAllowed,
		CargoStageCargoLoaded, CargoStageCargoMoving, CargoStageAtTarget,
		CargoStageGetRequested, CargoStageCargoUnloaded, CargoStageReleased,
	}
}

// 提升机地址块与寄存器偏移（24 §3.1 与 §8.1）。
const (
	cargoLiftBaseAddress  = 0x6D
	cargoLiftBlockSize    = 5
	cargoLiftChannelMax   = 4
	cargoLiftResetBase    = 0x0600
	cargoRegStatus        = 0 // B：故障/允许进入/货物在位，只读
	cargoRegCurrentFloor  = 1 // B+1：当前层，只读（生产动作禁止写入）
	cargoRegHandshake     = 2 // B+2：握手命令字
	cargoRegTargetFloor   = 3 // B+3：目标层
	cargoRegEntryFloor    = 4 // B+4：入口/作业层
	modbusWriteSingleWord = 6 // FC06
)

// B+2 握手字（24 §8.1/§8.2）。
const (
	cargoHandshakeGet      = 0x01
	cargoHandshakeEntering = 0x02
	cargoHandshakeLeaving  = 0x04
	cargoHandshakePut      = 0x08
)

// faultPartialWrite 模拟复合写入中途失败：只落第一步写入，命令结果对核心
// 未知（P-33），保留原运输单等待对账，不自动推进阶段。
const faultPartialWrite = "partial_write"

// CargoLiftProfile 是货物提升机设备 profile 参数。
type CargoLiftProfile struct {
	Channel     int
	MoveTrigger string
}

// BaseAddress 返回该通道地址块起点 B。
func (p CargoLiftProfile) BaseAddress() int {
	return cargoLiftBaseAddress + cargoLiftBlockSize*(p.Channel-1)
}

// ResetRegister 返回单通道复位地址 0x0600+n。
func (p CargoLiftProfile) ResetRegister() int {
	return cargoLiftResetBase + p.Channel
}

// address 返回块内偏移对应的 PLC 地址。
func (p CargoLiftProfile) address(offset int) int {
	return p.BaseAddress() + offset
}

// validateCargoLiftProfile 校验通道与 moveTrigger：非法配置在启用阶段拒绝，
// 保证不会产生任何网络写（P-31 非法编号/写入零计数）。
func validateCargoLiftProfile(p CargoLiftProfile) error {
	if p.Channel < 1 || p.Channel > cargoLiftChannelMax {
		return fmt.Errorf("货物提升机通道 %d 非法（1–%d）", p.Channel, cargoLiftChannelMax)
	}
	switch p.MoveTrigger {
	case MoveTriggerOnExit, MoveTriggerTargetWrite:
		return nil
	default:
		return fmt.Errorf("moveTrigger %q 非法（%s/%s）", p.MoveTrigger, MoveTriggerOnExit, MoveTriggerTargetWrite)
	}
}

// cargoLiftProfileOf 从设备配置取 profile，缺省通道 1、ON_EXIT。
func cargoLiftProfileOf(cfg *DeviceConfig) CargoLiftProfile {
	p := CargoLiftProfile{Channel: 1, MoveTrigger: MoveTriggerOnExit}
	if cfg == nil {
		return p
	}
	if cfg.Channel > 0 {
		p.Channel = cfg.Channel
	}
	if cfg.MoveTrigger != "" {
		p.MoveTrigger = cfg.MoveTrigger
	}
	return p
}

// RegisterWrite 是一次寄存器写入证据（24 §2.4 要求逐步记录 address/function/value）。
type RegisterWrite struct {
	Function int `json:"function"`
	Offset   int `json:"offset"`
	Address  int `json:"address"`
	Value    int `json:"value"`
}

// CargoTransferRecord 是一条已完成货物运输单（同一 loadId 跨层交接只允许一次）。
type CargoTransferRecord struct {
	CargoTransferID string `json:"cargoTransferId"`
	LoadID          string `json:"loadId"`
	SourceFloorID   string `json:"sourceFloorId"`
	TargetFloorID   string `json:"targetFloorId"`
	SourceVehicleID string `json:"sourceVehicleId"`
	TargetVehicleID string `json:"targetVehicleId"`
}

// CargoLiftState 是提升机模拟驱动的现场观测快照（阶段、货物位、楼层与写入证据）。
type CargoLiftState struct {
	DeviceID          string                `json:"deviceId"`
	ProfileRevision   string                `json:"profileRevision"`
	Channel           int                   `json:"channel"`
	BaseAddress       int                   `json:"baseAddress"`
	MoveTrigger       string                `json:"moveTrigger"`
	Stage             string                `json:"stage"`
	CargoPresent      bool                  `json:"cargoPresent"`
	AllowedEnter      bool                  `json:"allowedEnter"`
	CargoTransferID   string                `json:"cargoTransferId"`
	LoadID            string                `json:"loadId"`
	SourceFloorID     string                `json:"sourceFloorId"`
	TargetFloorID     string                `json:"targetFloorId"`
	CurrentFloorID    string                `json:"currentFloorId"`
	Handshake         int                   `json:"handshake"`
	SourceVehicleID   string                `json:"sourceVehicleId"`
	TargetVehicleID   string                `json:"targetVehicleId"`
	VehicleInside     string                `json:"vehicleInside"`
	ExitPreauthorized bool                  `json:"exitPreauthorized"`
	PartialWrite      bool                  `json:"partialWrite"`
	Transitions       []string              `json:"transitions"`
	Writes            []RegisterWrite       `json:"writes"`
	Completed         []CargoTransferRecord `json:"completedTransfers"`
}

// cargoLiftDriver 是货物提升机模拟驱动：9 阶段状态机 + 寄存器写入证据。
// 同一通道只允许一条未决物理动作（24 §2.4.3）；拒绝类请求零寄存器写。
type cargoLiftDriver struct {
	mu      sync.Mutex
	id      string
	profile CargoLiftProfile

	fault        string
	pending      map[string]*pendingCmd
	inflight     string
	completed    int64
	lastActivity time.Time

	stage         string
	cargoPresent  bool
	allowedEnter  bool
	transferID    string
	loadID        string
	sourceFloor   string
	targetFloor   string
	currentFloor  string
	handshake     int
	sourceVehicle string
	targetVehicle string
	vehicleInside string
	preauth       bool
	partial       bool
	transitions   []string
	writes        []RegisterWrite
	doneTransfers []CargoTransferRecord
}

// newCargoLiftDriver 构造提升机模拟驱动：阶段从 RESERVED 开始，无货物、无授权。
func newCargoLiftDriver(cfg *DeviceConfig) *cargoLiftDriver {
	return &cargoLiftDriver{
		id:      cfg.ID,
		profile: cargoLiftProfileOf(cfg),
		pending: make(map[string]*pendingCmd),
		stage:   CargoStageReserved,
	}
}

// Kind 返回设施类型。
func (d *cargoLiftDriver) Kind() string { return KindCargoLift }

// Capabilities 返回提升机动作能力矩阵（五个 cargoLift.* 动作）。
func (d *cargoLiftDriver) Capabilities() []*rcsv1.SupportedAction {
	return capabilitiesFor(KindCargoLift)
}

// Send 下发提升机动作：幂等（同 commandId 不重复执行）、同通道串行、
// 阶段与货物位校验先于写入；拒绝时零寄存器写。
func (d *cargoLiftDriver) Send(commandID string, action *rcsv1.DeviceAction) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	actionType := action.GetActionType()
	if d.fault != "" && d.fault != faultPartialWrite {
		return fmt.Errorf("设施 %s 故障(%s)，动作 %s 被拒绝", d.id, d.fault, actionType)
	}
	if _, ok := d.pending[commandID]; ok {
		return nil // 重发同命令：不重复执行
	}
	if d.inflight != "" {
		return fmt.Errorf("设施 %s 通道已有未决动作 %s，动作 %s 被拒绝", d.id, d.inflight, actionType)
	}
	// 部分写入故障：只落第一步寄存器写，阶段不提交，命令结果未知（P-33）。
	if d.fault == faultPartialWrite && actionType == actionCargoLiftDropoff {
		if err := d.applyDropoff(action.GetParameters(), true); err != nil {
			return err
		}
		d.partial = true
		d.pending[commandID] = &pendingCmd{actionType: actionType, state: rcsv1.ExecutionState_EXECUTION_UNKNOWN}
		d.lastActivity = time.Now()
		return nil
	}
	if err := d.apply(actionType, action); err != nil {
		return err
	}
	d.pending[commandID] = &pendingCmd{actionType: actionType, state: rcsv1.ExecutionState_EXECUTION_RUNNING}
	d.inflight = commandID
	d.lastActivity = time.Now()
	go d.completeAfter(commandID)
	return nil
}

// apply 按动作类型推进 9 阶段状态机；错误表示拒绝，调用方不再写入。
func (d *cargoLiftDriver) apply(actionType string, action *rcsv1.DeviceAction) error {
	params := action.GetParameters()
	switch actionType {
	case actionCargoLiftDropoff:
		return d.applyDropoff(params, false)
	case actionCargoLiftPickup:
		return d.applyPickup(params)
	case actionCargoLiftEnter:
		return d.applyEntering(params)
	case actionCargoLiftLeave:
		return d.applyLeaving(params)
	case actionCargoLiftMove:
		return d.applyMove(params)
	default:
		return fmt.Errorf("设施 %s 不支持动作 %s", d.id, actionType)
	}
}

// applyDropoff 源层放货请求：B+2=8、B+4=源层、B+3=目标层（24 §8.3 PUT_REQUESTED）。
// partial=true 时只落第一步（B+2=8）并保留阶段不变，模拟复合写入中途失败。
func (d *cargoLiftDriver) applyDropoff(params *structpb.Struct, partial bool) error {
	transferID := paramsString(params, "cargoTransferId")
	loadID := paramsString(params, "loadId")
	vehicleID := paramsString(params, "vehicleId")
	sourceFloor := paramsString(params, "sourceFloorId")
	targetFloor := paramsString(params, "targetFloorId")
	if d.stage != CargoStageReserved && d.stage != CargoStageReleased {
		return fmt.Errorf("阶段 %s 不允许放货请求（仅 %s/%s）", d.stage, CargoStageReserved, CargoStageReleased)
	}
	if d.cargoPresent {
		return fmt.Errorf("平台货物在位，禁止新放货（同一平台只持有一张运输单）")
	}
	if d.vehicleInside != "" {
		return fmt.Errorf("平台仍有车辆 %s，禁止新放货", d.vehicleInside)
	}
	if sourceFloor == targetFloor {
		return fmt.Errorf("源层 %s 与目标层相同，非跨层运输", sourceFloor)
	}
	sourceCode, err := plcFloorCode(sourceFloor)
	if err != nil {
		return err
	}
	targetCode, err := plcFloorCode(targetFloor)
	if err != nil {
		return err
	}
	d.writeRegister(cargoRegHandshake, cargoHandshakePut)
	if partial {
		return nil
	}
	d.writeRegister(cargoRegEntryFloor, sourceCode)
	d.writeRegister(cargoRegTargetFloor, targetCode)
	d.transferID, d.loadID = transferID, loadID
	d.sourceFloor, d.targetFloor = sourceFloor, targetFloor
	d.currentFloor = sourceFloor // 模拟：提升机已在源层待命
	d.handshake = cargoHandshakePut
	d.allowedEnter = true // 模拟：源层就绪且允许进入
	d.sourceVehicle = vehicleID
	d.setStage(CargoStagePutRequested)
	return nil
}

// applyEntering 车辆进入：写入 B+2=2；源侧进入后进入 PUT_ALLOWED（24 §8.3）。
func (d *cargoLiftDriver) applyEntering(params *structpb.Struct) error {
	transferID := paramsString(params, "cargoTransferId")
	vehicleID := paramsString(params, "vehicleId")
	if transferID != "" && transferID != d.transferID {
		return fmt.Errorf("运输单 %s 与平台持有 %s 不一致", transferID, d.transferID)
	}
	if d.vehicleInside != "" {
		return fmt.Errorf("平台已有车辆 %s", d.vehicleInside)
	}
	switch d.stage {
	case CargoStagePutRequested:
		if !d.allowedEnter {
			return fmt.Errorf("允许进入位未置位，禁止源车进入")
		}
		if vehicleID != d.sourceVehicle {
			return fmt.Errorf("车辆 %s 不是运输单源车 %s", vehicleID, d.sourceVehicle)
		}
		d.writeRegister(cargoRegHandshake, cargoHandshakeEntering)
		d.handshake = cargoHandshakeEntering
		d.vehicleInside = vehicleID
		d.setStage(CargoStagePutAllowed)
		return nil
	case CargoStageGetRequested:
		if !d.allowedEnter {
			return fmt.Errorf("允许进入位未置位，禁止目标车取货")
		}
		if vehicleID != d.targetVehicle {
			return fmt.Errorf("车辆 %s 不是运输单目标车 %s", vehicleID, d.targetVehicle)
		}
		d.writeRegister(cargoRegHandshake, cargoHandshakeEntering)
		d.handshake = cargoHandshakeEntering
		d.vehicleInside = vehicleID
		return nil
	default:
		return fmt.Errorf("阶段 %s 不允许进入", d.stage)
	}
}

// applyLeaving 车辆退出：写入 B+2=4 并推进货物阶段。
// 源侧退出=放货完成（货物在位、平台持续持有）；目标侧退出=取货完成并释放。
func (d *cargoLiftDriver) applyLeaving(params *structpb.Struct) error {
	vehicleID := paramsString(params, "vehicleId")
	if d.vehicleInside == "" || d.vehicleInside != vehicleID {
		return fmt.Errorf("车辆 %s 未在平台内，禁止退出握手", vehicleID)
	}
	switch d.stage {
	case CargoStagePutAllowed:
		d.writeRegister(cargoRegHandshake, cargoHandshakeLeaving)
		d.handshake = cargoHandshakeLeaving
		d.cargoPresent = true
		d.vehicleInside = ""
		d.setStage(CargoStageCargoLoaded)
		// 放货退出后按 profile 决定是否自动跨层（V12-R3，禁止重复触发）。
		d.setStage(CargoStageCargoMoving)
		if d.profile.MoveTrigger == MoveTriggerOnExit {
			d.moveToTarget()
		}
		return nil
	case CargoStageGetRequested:
		if !d.cargoPresent {
			return fmt.Errorf("平台无货，禁止空载退出握手")
		}
		d.writeRegister(cargoRegHandshake, cargoHandshakeLeaving)
		d.handshake = cargoHandshakeLeaving
		d.cargoPresent = false
		d.vehicleInside = ""
		d.setStage(CargoStageCargoUnloaded)
		// 平台无货、进入通道清空、无未决移动/请求 → 释放整体授权（RELEASED）。
		d.doneTransfers = append(d.doneTransfers, CargoTransferRecord{
			CargoTransferID: d.transferID, LoadID: d.loadID,
			SourceFloorID: d.sourceFloor, TargetFloorID: d.targetFloor,
			SourceVehicleID: d.sourceVehicle, TargetVehicleID: vehicleID,
		})
		d.transferID, d.loadID = "", ""
		d.sourceFloor, d.targetFloor = "", ""
		d.sourceVehicle, d.targetVehicle, d.preauth = "", "", false
		d.allowedEnter = false
		d.setStage(CargoStageReleased)
		return nil
	default:
		return fmt.Errorf("阶段 %s 不允许退出握手", d.stage)
	}
}

// applyMove 独立跨层移动：仅 TARGET_WRITE profile 可用（ON_EXIT 已自动移动，
// 重复触发会造成平台误动作，V12-R3）。
func (d *cargoLiftDriver) applyMove(params *structpb.Struct) error {
	transferID := paramsString(params, "cargoTransferId")
	loadID := paramsString(params, "loadId")
	targetFloor := paramsString(params, "targetFloorId")
	if d.profile.MoveTrigger != MoveTriggerTargetWrite {
		return fmt.Errorf("moveTrigger=%s 已在放货退出后自动移动，禁止重复触发", d.profile.MoveTrigger)
	}
	if d.stage != CargoStageCargoMoving {
		return fmt.Errorf("阶段 %s 不允许独立移动（仅 %s）", d.stage, CargoStageCargoMoving)
	}
	if !d.cargoPresent {
		return fmt.Errorf("平台无货，禁止移动")
	}
	if transferID != d.transferID || loadID != d.loadID {
		return fmt.Errorf("运输单/货物与平台持有不一致，禁止移动")
	}
	if targetFloor != d.targetFloor {
		return fmt.Errorf("目标层 %s 与运输单目标层 %s 不一致", targetFloor, d.targetFloor)
	}
	d.moveToTarget()
	return nil
}

// applyPickup 目标层取货请求：到位后写 B+2=1 与 B+4=目标层；未到位时只登记
// 出口预授权（零寄存器写，§8-6/P-44 候选锚点）。
func (d *cargoLiftDriver) applyPickup(params *structpb.Struct) error {
	transferID := paramsString(params, "cargoTransferId")
	loadID := paramsString(params, "loadId")
	targetFloor := paramsString(params, "targetFloorId")
	vehicleID := paramsString(params, "vehicleId")
	if !d.cargoPresent {
		return fmt.Errorf("平台无货，禁止取货请求")
	}
	if transferID != d.transferID || loadID != d.loadID {
		return fmt.Errorf("运输单/货物与平台持有不一致，平台货物继续持有")
	}
	if targetFloor != "" && targetFloor != d.targetFloor {
		return fmt.Errorf("取货层 %s 与运输单目标层 %s 不一致", targetFloor, d.targetFloor)
	}
	switch d.stage {
	case CargoStageAtTarget:
		return d.authorizePickup(vehicleID)
	case CargoStageGetRequested:
		if d.targetVehicle == vehicleID {
			return nil // 已授权：幂等
		}
		return fmt.Errorf("取货授权已属于车辆 %s", d.targetVehicle)
	case CargoStageCargoLoaded, CargoStageCargoMoving:
		// 出口预授权：登记取货车辆，物理写留到 AT_TARGET 后再落 PLC。
		d.preauth = true
		d.targetVehicle = vehicleID
		return nil
	default:
		return fmt.Errorf("阶段 %s 不允许取货请求", d.stage)
	}
}

// authorizePickup 在 AT_TARGET 写入 B+2=1 与 B+4=入口层，进入 GET_REQUESTED。
func (d *cargoLiftDriver) authorizePickup(vehicleID string) error {
	targetCode, err := plcFloorCode(d.targetFloor)
	if err != nil {
		return err
	}
	d.writeRegister(cargoRegHandshake, cargoHandshakeGet)
	d.writeRegister(cargoRegEntryFloor, targetCode)
	d.handshake = cargoHandshakeGet
	d.targetVehicle = vehicleID
	d.allowedEnter = true
	d.preauth = false
	d.setStage(CargoStageGetRequested)
	return nil
}

// moveToTarget 写 B+3=目标层并把当前层推进到目标层，进入 AT_TARGET；
// 若已登记出口预授权，到位后立即落地取货授权（B+2=1 + B+4）。
func (d *cargoLiftDriver) moveToTarget() {
	if code, err := plcFloorCode(d.targetFloor); err == nil {
		d.writeRegister(cargoRegTargetFloor, code)
	}
	d.currentFloor = d.targetFloor
	d.setStage(CargoStageAtTarget)
	if d.preauth {
		_ = d.authorizePickup(d.targetVehicle)
	}
}

// writeRegister 登记一次 FC06 写入；B+1（当前层）与 B（状态位）永不写入。
func (d *cargoLiftDriver) writeRegister(offset, value int) {
	d.writes = append(d.writes, RegisterWrite{
		Function: modbusWriteSingleWord,
		Offset:   offset,
		Address:  d.profile.address(offset),
		Value:    value,
	})
}

// setStage 推进阶段并记录迁移序列，便于核对 9 阶段链路。
func (d *cargoLiftDriver) setStage(stage string) {
	if d.stage == stage {
		return
	}
	d.transitions = append(d.transitions, d.stage+"->"+stage)
	d.stage = stage
}

// completeAfter 握手时延后置成功（模拟现场 PLC 执行完成）。
func (d *cargoLiftDriver) completeAfter(commandID string) {
	time.Sleep(driveDelay)
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.pending[commandID]
	if !ok || p.state != rcsv1.ExecutionState_EXECUTION_RUNNING {
		return
	}
	p.state = rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	d.completed++
	if d.inflight == commandID {
		d.inflight = ""
	}
	d.lastActivity = time.Now()
}

// Query 返回命令执行状态；无记录返回 UNKNOWN。
func (d *cargoLiftDriver) Query(commandID string) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.pending[commandID]
	if !ok {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	return p.state
}

// CommandStates 返回全部命令状态副本（适配器上报执行证据用）。
func (d *cargoLiftDriver) CommandStates() map[string]rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]rcsv1.ExecutionState, len(d.pending))
	for id, p := range d.pending {
		out[id] = p.state
	}
	return out
}

// Observe 返回统一观测投影：9 阶段状态进 Phase（诊断/业务判据用，不写
// BusinessPhase），故障位进 Faults 并置 FAULTED，完成计数与最近活动时间照旧。
// 平台货物在位期间由运输单持有：源车退出后 VehicleID 为空即无车持有，
// 持有身份由 CargoTransferID 表达，交通层不得因"没有车"丢弃该持有者。
func (d *cargoLiftDriver) Observe() Observation {
	d.mu.Lock()
	defer d.mu.Unlock()
	obs := Observation{
		Health:       HealthOnline,
		Phase:        d.stage,
		Completed:    d.completed,
		LastActivity: d.lastActivity,
	}
	if d.fault != "" {
		obs.Health = HealthFaulted
		obs.Faults = []string{d.fault}
	}
	if d.cargoPresent && d.transferID != "" {
		obs.Holds = []Holder{{
			ResourceID: d.id, VehicleID: d.vehicleInside,
			CargoTransferID: d.transferID, Source: d.id,
		}}
		obs.Resources = []ResourceObservation{{
			ResourceID: d.id, Occupancy: OccupancyOccupied,
			SourceID: d.id, ObservedAt: d.lastActivity,
		}}
	}
	return obs
}

// SetFault 注入故障；stuck 拒绝新动作，partial_write 模拟复合写入中途失败。
func (d *cargoLiftDriver) SetFault(fault string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fault = fault
}

// CargoState 返回提升机现场观测快照（阶段、货物位、楼层与写入证据）。
func (d *cargoLiftDriver) CargoState() CargoLiftState {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := CargoLiftState{
		DeviceID:          d.id,
		ProfileRevision:   profileCargoLift,
		Channel:           d.profile.Channel,
		BaseAddress:       d.profile.BaseAddress(),
		MoveTrigger:       d.profile.MoveTrigger,
		Stage:             d.stage,
		CargoPresent:      d.cargoPresent,
		AllowedEnter:      d.allowedEnter,
		CargoTransferID:   d.transferID,
		LoadID:            d.loadID,
		SourceFloorID:     d.sourceFloor,
		TargetFloorID:     d.targetFloor,
		CurrentFloorID:    d.currentFloor,
		Handshake:         d.handshake,
		SourceVehicleID:   d.sourceVehicle,
		TargetVehicleID:   d.targetVehicle,
		VehicleInside:     d.vehicleInside,
		ExitPreauthorized: d.preauth,
		PartialWrite:      d.partial,
	}
	state.Transitions = append([]string(nil), d.transitions...)
	state.Writes = append([]RegisterWrite(nil), d.writes...)
	state.Completed = append([]CargoTransferRecord(nil), d.doneTransfers...)
	return state
}

// plcFloorCode 把楼层 ID（如 F1/F3）换算为 PLC 楼层数值字。
// 站点楼层映射由 profile 冻结；模拟器只接受带数值编码的楼层 ID，避免
// 隐式猜测把升降指令发到错误楼层。
func plcFloorCode(floorID string) (int, error) {
	trimmed := strings.TrimSpace(floorID)
	end := len(trimmed)
	start := end
	for start > 0 && trimmed[start-1] >= '0' && trimmed[start-1] <= '9' {
		start--
	}
	if start == end {
		return 0, fmt.Errorf("楼层 ID %q 缺少数值编码（形如 F1）", floorID)
	}
	code, err := strconv.Atoi(trimmed[start:end])
	if err != nil || code <= 0 || code > 0xFFFF {
		return 0, fmt.Errorf("楼层 ID %q 的数值编码非法", floorID)
	}
	return code, nil
}
