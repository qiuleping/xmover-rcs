package periph

// 设施动作 Schema（08服务间接口契约.md §4、24 §2.3）：外设动作按已发布能力
// 矩阵校验类型及参数 Schema，未注册动作或参数缺失由适配器明确拒绝。
// Schema ID 统一为 `rcs.` + 动作名 + `.v1`，与动作类型命名同源。

import (
	"fmt"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/conveyor"
	"rcs.local/runtime/internal/periph/elevator"
	"rcs.local/runtime/internal/periph/gate"
)

// actionSchema 描述一个设施动作：参数 Schema ID 与必填业务参数。
type actionSchema struct {
	actionType      string
	parameterSchema string
	required        []string        // 必填业务参数（Struct 字符串字段）
	enumKey         string          // 需要枚举校验的参数名（如 direction、doorSide）
	enum            map[string]bool // 枚举校验取值
}

// schemas 是已登记的动作 Schema（现场新增动作由项目联调冻结后登记）。
// cargoLift.* 是货物提升机动作，与机器人电梯的 lift.request_floor 语义独立
// （24 §1：禁止用 lift 表达货物提升，也禁止 cargoLift 接受 lift.request_floor）。
var schemas = []actionSchema{
	{actionType: gate.ActionRequestPassage, parameterSchema: gate.SchemaID(gate.ActionRequestPassage),
		required: []string{"vehicleId", "passageResourceId"}},
	{actionType: gate.ActionOpen, parameterSchema: gate.SchemaID(gate.ActionOpen),
		required: []string{"passageResourceId"}},
	{actionType: gate.ActionClose, parameterSchema: gate.SchemaID(gate.ActionClose),
		required: []string{"passageResourceId"}},
	{actionType: gate.ActionHoldOpen, parameterSchema: gate.SchemaID(gate.ActionHoldOpen),
		required: []string{"passageResourceId"}},
	{actionType: gate.ActionHoldClose, parameterSchema: gate.SchemaID(gate.ActionHoldClose),
		required: []string{"passageResourceId"}},
	{actionType: gate.ActionReset, parameterSchema: gate.SchemaID(gate.ActionReset),
		required: []string{"maintenanceAuthorizationId"}},
	{actionType: elevator.ActionCall, parameterSchema: elevator.SchemaID(elevator.ActionCall),
		required: []string{"vehicleId", "handoffId", "sourceFloorId", "doorSide"},
		enumKey:  "doorSide", enum: map[string]bool{"FRONT": true, "REAR": true}},
	{actionType: elevator.ActionBoarded, parameterSchema: elevator.SchemaID(elevator.ActionBoarded),
		required: []string{"vehicleId", "handoffId"}},
	{actionType: elevator.ActionClose, parameterSchema: elevator.SchemaID(elevator.ActionClose),
		required: []string{"handoffId", "doorSide"},
		enumKey:  "doorSide", enum: map[string]bool{"FRONT": true, "REAR": true}},
	{actionType: elevator.ActionMove, parameterSchema: elevator.SchemaID(elevator.ActionMove),
		required: []string{"vehicleId", "handoffId", "targetFloorId", "doorSide"},
		enumKey:  "doorSide", enum: map[string]bool{"FRONT": true, "REAR": true}},
	{actionType: elevator.ActionOpen, parameterSchema: elevator.SchemaID(elevator.ActionOpen),
		required: []string{"handoffId", "doorSide"},
		enumKey:  "doorSide", enum: map[string]bool{"FRONT": true, "REAR": true}},
	{actionType: elevator.ActionExited, parameterSchema: elevator.SchemaID(elevator.ActionExited),
		required: []string{"vehicleId", "handoffId"}},
	{actionType: elevator.ActionClear, parameterSchema: elevator.SchemaID(elevator.ActionClear),
		required: []string{"handoffId"}},
	{actionType: elevator.ActionRelease, parameterSchema: elevator.SchemaID(elevator.ActionRelease),
		required: []string{"vehicleId", "handoffId"}},
	{actionType: elevator.ActionReset, parameterSchema: elevator.SchemaID(elevator.ActionReset),
		required: []string{"maintenanceAuthorizationId"}},
	// lift.request_floor 是 elevator.call 的兼容别名（D12-Δ1：lift 仅为 elevator 旧名）。
	{actionType: elevator.ActionRequestFloor, parameterSchema: elevator.SchemaID(elevator.ActionRequestFloor),
		required: []string{"targetFloorId", "handoffId"}},
	// 输送线（24 §7.1/§7.2 与 D12-P6）：申请按方向写 1/8，驶入写 2，退出写 4，
	// 释放按 profile 清零；vehicleId 用于工位占用归属，tailClear/transferSucceeded
	// 由驱动在写入前强制校验（布尔参数不进必填字符串表）。
	{actionType: conveyor.ActionRequestTransfer, parameterSchema: conveyor.SchemaID(conveyor.ActionRequestTransfer),
		required: []string{"handoverId", "loadId", "stationPointId", "direction", "vehicleId"},
		enumKey:  "direction", enum: map[string]bool{"LOAD": true, "UNLOAD": true}},
	{actionType: conveyor.ActionEnter, parameterSchema: conveyor.SchemaID(conveyor.ActionEnter),
		required: []string{"handoverId", "stationPointId", "vehicleId"}},
	{actionType: conveyor.ActionLeave, parameterSchema: conveyor.SchemaID(conveyor.ActionLeave),
		required: []string{"handoverId", "stationPointId", "vehicleId", "loadId"}},
	{actionType: conveyor.ActionRelease, parameterSchema: conveyor.SchemaID(conveyor.ActionRelease),
		required: []string{"handoverId", "stationPointId", "vehicleId"}},
	{actionType: conveyor.ActionStop, parameterSchema: conveyor.SchemaID(conveyor.ActionStop),
		required: []string{"stationPointId", "vehicleId"}},
	{actionType: conveyor.ActionReset, parameterSchema: conveyor.SchemaID(conveyor.ActionReset),
		required: []string{"maintenanceAuthorizationId"}},
	{actionType: "charger.start", parameterSchema: "rcs.charger.start.v1",
		required: []string{"vehicleId", "sessionId"}},
	{actionType: "charger.stop", parameterSchema: "rcs.charger.stop.v1",
		required: []string{"vehicleId", "sessionId"}},
	// 拆分停充与桩位释放：停充成功后才允许释放，释放由核心按证据授权。
	{actionType: "charger.stop_only", parameterSchema: "rcs.charger.stop_only.v1",
		required: []string{"vehicleId", "sessionId"}},
	{actionType: "charger.release", parameterSchema: "rcs.charger.release.v1",
		required: []string{"vehicleId", "sessionId"}},
	// 货物提升机（24 §2.3/§8）：源放/目标取用不同 handoverId 跟踪，同属一个
	// cargoTransferId；两端可由不同车辆执行，故进入/退出也要求层与交接单。
	{actionType: "cargoLift.request_pickup", parameterSchema: "rcs.cargoLift.request_pickup.v1",
		required: []string{"cargoTransferId", "handoverId", "loadId", "vehicleId",
			"sourceFloorId", "targetFloorId"}},
	{actionType: "cargoLift.request_dropoff", parameterSchema: "rcs.cargoLift.request_dropoff.v1",
		required: []string{"cargoTransferId", "handoverId", "loadId", "vehicleId",
			"sourceFloorId", "targetFloorId"}},
	{actionType: "cargoLift.entering", parameterSchema: "rcs.cargoLift.entering.v1",
		required: []string{"cargoTransferId", "handoverId", "loadId", "vehicleId",
			"sourceFloorId", "targetFloorId"}},
	{actionType: "cargoLift.leaving", parameterSchema: "rcs.cargoLift.leaving.v1",
		required: []string{"cargoTransferId", "handoverId", "loadId", "vehicleId",
			"sourceFloorId", "targetFloorId"}},
	// cargoLift.move 是无随货车辆的平台移动：vehicleId 允许省略（24 §2.3）。
	{actionType: "cargoLift.move", parameterSchema: "rcs.cargoLift.move.v1",
		required: []string{"cargoTransferId", "loadId", "sourceFloorId", "targetFloorId"}},
}

// capabilityActions 是设施类型支持的动作矩阵（顺序即能力查询返回顺序）。
// 键为规范化后的设施类型（lift→elevator）；门/电梯/输送线动作矩阵分别取自
// gate/elevator/conveyor 包常量，避免与 P4/P5/P6 驱动的能力列表漂移。
var capabilityActions = map[string][]string{
	KindGate:     gate.ActionTypes(),
	KindElevator: elevator.ActionTypes(),
	KindConveyor: conveyor.ActionTypes(),
	KindCharger:  {"charger.start", "charger.stop", "charger.stop_only", "charger.release"},
	KindCargoLift: {"cargoLift.request_dropoff", "cargoLift.request_pickup",
		"cargoLift.entering", "cargoLift.leaving", "cargoLift.move"},
}

// schemaByType 按动作类型查找 Schema。
func schemaByType(actionType string) *actionSchema {
	for i := range schemas {
		if schemas[i].actionType == actionType {
			return &schemas[i]
		}
	}
	return nil
}

// validateAction 校验动作类型与参数 Schema；非法返回业务错误。
func validateAction(action *rcsv1.DeviceAction) error {
	if action == nil || action.GetActionType() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少动作类型")
	}
	sc := schemaByType(action.GetActionType())
	if sc == nil {
		return status.Error(codes.InvalidArgument,
			fmt.Sprintf("INVALID_REQUEST: 动作类型 %s 未登记", action.GetActionType()))
	}
	// 参数 Schema ID 必须匹配已登记 Schema。
	if action.GetParameterSchemaId() != "" && action.GetParameterSchemaId() != sc.parameterSchema {
		return status.Error(codes.InvalidArgument,
			fmt.Sprintf("INVALID_REQUEST: 参数 Schema %s 与动作 %s 不匹配",
				action.GetParameterSchemaId(), action.GetActionType()))
	}
	params := action.GetParameters()
	for _, key := range sc.required {
		if paramsString(params, key) == "" {
			return status.Error(codes.InvalidArgument,
				fmt.Sprintf("INVALID_REQUEST: 动作 %s 缺少必填参数 %s", action.GetActionType(), key))
		}
	}
	if sc.enum != nil {
		value := params.GetFields()[sc.enumKey].GetStringValue()
		if !sc.enum[value] {
			return status.Error(codes.InvalidArgument,
				fmt.Sprintf("INVALID_REQUEST: 动作 %s 参数 %s=%s 非法（%s）",
					action.GetActionType(), sc.enumKey, value, enumValues(sc.enum)))
		}
	}
	return nil
}

// enumValues 返回枚举合法取值（稳定顺序，报错信息用）。
func enumValues(enum map[string]bool) string {
	values := make([]string, 0, len(enum))
	for value := range enum {
		values = append(values, value)
	}
	sort.Strings(values)
	return strings.Join(values, "/")
}

// capabilitiesFor 返回设施类型支持的动作能力矩阵（lift 按 elevator 兼容别名处理）。
func capabilitiesFor(kind string) []*rcsv1.SupportedAction {
	canonical, ok := canonicalKind(kind)
	if !ok {
		return nil
	}
	return supportedFromTypes(capabilityActions[canonical])
}

// supportedFromTypes 按动作类型列表构造能力矩阵（驱动自报动作时复用）。
func supportedFromTypes(actionTypes []string) []*rcsv1.SupportedAction {
	var out []*rcsv1.SupportedAction
	for _, t := range actionTypes {
		sc := schemaByType(t)
		if sc == nil {
			continue
		}
		out = append(out, &rcsv1.SupportedAction{
			ActionType: t, ParameterSchemaId: sc.parameterSchema,
			CanQueryResult: true, CanDeduplicate: true,
		})
	}
	return out
}

// paramsString 读取 Struct 参数的字符串字段。
func paramsString(params *structpb.Struct, key string) string {
	if params == nil {
		return ""
	}
	return params.GetFields()[key].GetStringValue()
}
