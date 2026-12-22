package periph

// 设施动作 Schema（08服务间接口契约.md §4）：外设动作按已发布能力矩阵校验
// 类型及参数 Schema，未注册动作或参数缺失由适配器明确拒绝。

import (
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/gate"
)

// actionSchema 描述一个设施动作：参数 Schema ID 与必填业务参数。
type actionSchema struct {
	actionType      string
	parameterSchema string
	required        []string        // 必填业务参数（Struct 字符串字段）
	enum            map[string]bool // 枚举校验（如 direction）
}

// schemas 是已登记的动作 Schema（现场新增动作由项目联调冻结后登记）。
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
	{actionType: "lift.request_floor", parameterSchema: "rcs.lift.request_floor.v1",
		required: []string{"targetFloorId", "handoffId"}},
	{actionType: "conveyor.request_transfer", parameterSchema: "rcs.conveyor.request_transfer.v1",
		required: []string{"handoverId", "loadId", "stationPointId", "direction"},
		enum:     map[string]bool{"LOAD": true, "UNLOAD": true}},
	{actionType: "charger.start", parameterSchema: "rcs.charger.start.v1",
		required: []string{"vehicleId", "sessionId"}},
	{actionType: "charger.stop", parameterSchema: "rcs.charger.stop.v1",
		required: []string{"vehicleId", "sessionId"}},
	// 货物提升机（24 §2.3/§8）：两端可由不同车辆执行，统一归属同一 cargoTransferId；
	// move 允许省略 vehicleId（无随货机器人时按运输单授权）。
	{actionType: "cargoLift.request_dropoff", parameterSchema: "rcs.cargoLift.request_dropoff.v1",
		required: []string{"cargoTransferId", "handoverId", "loadId", "vehicleId", "sourceFloorId", "targetFloorId"}},
	{actionType: "cargoLift.request_pickup", parameterSchema: "rcs.cargoLift.request_pickup.v1",
		required: []string{"cargoTransferId", "handoverId", "loadId", "vehicleId", "sourceFloorId", "targetFloorId"}},
	{actionType: "cargoLift.entering", parameterSchema: "rcs.cargoLift.entering.v1",
		required: []string{"cargoTransferId", "loadId", "vehicleId"}},
	{actionType: "cargoLift.leaving", parameterSchema: "rcs.cargoLift.leaving.v1",
		required: []string{"cargoTransferId", "loadId", "vehicleId"}},
	{actionType: "cargoLift.move", parameterSchema: "rcs.cargoLift.move.v1",
		required: []string{"cargoTransferId", "loadId", "sourceFloorId", "targetFloorId"}},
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
		if params == nil || params.GetFields()[key] == nil ||
			params.GetFields()[key].GetStringValue() == "" {
			return status.Error(codes.InvalidArgument,
				fmt.Sprintf("INVALID_REQUEST: 动作 %s 缺少必填参数 %s", action.GetActionType(), key))
		}
	}
	if sc.enum != nil {
		dir := params.GetFields()["direction"].GetStringValue()
		if !sc.enum[dir] {
			return status.Error(codes.InvalidArgument,
				fmt.Sprintf("INVALID_REQUEST: 动作 %s 参数 direction=%s 非法（LOAD/UNLOAD）",
					action.GetActionType(), dir))
		}
	}
	return nil
}

// capabilitiesFor 返回设施类型支持的动作能力矩阵。
func capabilitiesFor(kind string) []*rcsv1.SupportedAction {
	actionTypes := map[string][]string{
		KindGate:     gate.ActionTypes(),
		KindLift:     {"lift.request_floor"},
		KindConveyor: {"conveyor.request_transfer"},
		KindCharger:  {"charger.start", "charger.stop"},
		KindCargoLift: {
			"cargoLift.request_dropoff", "cargoLift.request_pickup",
			"cargoLift.entering", "cargoLift.leaving", "cargoLift.move",
		},
	}
	var out []*rcsv1.SupportedAction
	for _, t := range actionTypes[kind] {
		sc := schemaByType(t)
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
