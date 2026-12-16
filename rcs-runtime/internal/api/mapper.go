package api

import (
	"fmt"
	"strings"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// v213TaskType 定义 V2.13 任务类型到内部动作类型的映射，未知类型拒绝。
var v213TaskType = map[string]rcsv1.TaskAction_Type{
	"wait":            rcsv1.TaskAction_WAIT,
	"standby":         rcsv1.TaskAction_STANDBY,
	"load":            rcsv1.TaskAction_LOAD,
	"unload":          rcsv1.TaskAction_UNLOAD,
	"charge":          rcsv1.TaskAction_CHARGE,
	"scan":            rcsv1.TaskAction_SCAN,
	"weight":          rcsv1.TaskAction_WEIGHT,
	"modify_token":    rcsv1.TaskAction_MODIFY_VEHICLE_TOKEN,
	"wait_count_down": rcsv1.TaskAction_WAIT_COUNT_DOWN,
}

// v213Priority 定义 V2.13 优先级到内部优先级类的映射，未知值拒绝。
var v213Priority = map[string]rcsv1.TaskPriorityClass{
	"high":   rcsv1.TaskPriorityClass_TASK_PRIORITY_HIGH,
	"normal": rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
	"low":    rcsv1.TaskPriorityClass_TASK_PRIORITY_LOW,
	"none":   rcsv1.TaskPriorityClass_TASK_PRIORITY_NONE,
}

// mapPublish 把 V2.13 发布请求 Data 映射为一次 SubmitTaskRequest：
// Data.Id 为外部任务键，Data.Tasks 按原顺序生成 program.actions。
func mapPublish(siteID string, data PublishData) (*rcsv1.SubmitTaskRequest, error) {
	program := &rcsv1.TaskProgram{}
	for i, t := range data.Tasks {
		actionType, ok := v213TaskType[strings.ToLower(t.Type)]
		if !ok {
			return nil, fmt.Errorf("任务动作 %d 类型 %q 未登记", i, t.Type)
		}
		// 层数按协议 UInt8 采用 1–255 有效编码。
		if t.Layer == 0 || t.Layer > 255 {
			return nil, fmt.Errorf("任务动作 %d 层数 %d 超出 1–255", i, t.Layer)
		}
		if t.Station == "" {
			return nil, fmt.Errorf("任务动作 %d 缺少目标库位 Station", i)
		}
		// 车端扩展字段（Token/IsSave/StationInfos/CarrierInfos）在 D04 按白名单
		// 拦截未知参数，D20 联调时按已发布 actionProfileId 校验后进入 validatedOptions。
		if t.StationInfos != nil || t.CarrierInfos != nil || t.IsSave != nil || t.Token != "" {
			return nil, fmt.Errorf("任务动作 %d 携带未发布的车端扩展参数", i)
		}
		program.Actions = append(program.Actions, &rcsv1.TaskAction{
			Type:                actionType,
			ExternalStationCode: t.Station,
			Layer:               t.Layer,
		})
	}
	if len(program.Actions) == 0 {
		return nil, fmt.Errorf("发布任务缺少有序动作 Tasks")
	}

	priorityClass, ok := v213Priority[strings.ToLower(data.Priority)]
	if !ok {
		return nil, fmt.Errorf("优先级 %q 未登记", data.Priority)
	}

	req := &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: siteID},
		Task: &rcsv1.TaskSpec{
			ExternalTaskId: data.Id,
			PriorityClass:  priorityClass,
			Program:        program,
		},
	}
	if data.VehicleId != "" {
		program.RequestedVehicleId = data.VehicleId
	}
	if data.MachineType != "" {
		program.RequiredMachineType = data.MachineType
	}
	if data.CarrierNo != "" {
		// 多载具按协议逗号分隔，保留原顺序。
		program.CarrierNos = splitCarrierNos(data.CarrierNo)
	}
	return req, nil
}

// splitCarrierNos 按逗号拆分载具标识，去除空白。
func splitCarrierNos(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// mapPriority 把 V2.13 优先级值映射为内部优先级类。
func mapPriority(p string) (rcsv1.TaskPriorityClass, error) {
	cls, ok := v213Priority[strings.ToLower(p)]
	if !ok {
		return 0, fmt.Errorf("优先级 %q 未登记", p)
	}
	return cls, nil
}

// wmsStateToString 把内部 WMS 投影状态映射为 V2.13 状态字符串（协议 4.2.1）。
func wmsStateToString(s rcsv1.WmsTaskStatus_State) string {
	switch s {
	case rcsv1.WmsTaskStatus_WAIT:
		return "wait"
	case rcsv1.WmsTaskStatus_DISPATCH:
		return "dispatch"
	case rcsv1.WmsTaskStatus_LOAD:
		return "load"
	case rcsv1.WmsTaskStatus_UNLOAD:
		return "unload"
	case rcsv1.WmsTaskStatus_FINISHED:
		return "finished"
	case rcsv1.WmsTaskStatus_FINISHED_MANUAL:
		return "finished_manual"
	case rcsv1.WmsTaskStatus_FAILED:
		return "failed"
	case rcsv1.WmsTaskStatus_CANCEL:
		return "cancel"
	default:
		return ""
	}
}

// taskStatusData 由核心返回的任务视图生成 V2.13 状态查询响应 Data。
func taskStatusData(taskID string, v *rcsv1.TaskView) *StatusData {
	if v == nil || v.WmsStatus == nil {
		return &StatusData{Id: taskID}
	}
	ws := v.WmsStatus
	data := &StatusData{
		Id:     v.ExternalTaskId,
		Status: wmsStateToString(ws.State),
	}
	if ws.VehicleId != nil {
		data.VehicleId = *ws.VehicleId
	}
	if ws.ExternalStationCode != nil {
		data.Station = *ws.ExternalStationCode
	}
	if ws.Layer != nil {
		layer := *ws.Layer
		data.Layer = &layer
	}
	if ws.OperationAt != nil {
		data.OpTime = ws.OperationAt.AsTime().UTC().Format("2006-01-02T15:04:05.9999999")
	}
	return data
}
