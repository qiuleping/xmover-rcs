package gateway

// finishResponse 结束握手（D11-2）：旧车型在 Finishing/Waiting 路径上报的
// 结束动作。这里只做形状解析与证据生成，禁止把它作为任务完成、货物交接或
// 资源释放的唯一依据（19VDA5050网关适配方案.md §3.5）。
//
// VG-06 夹具的 target 是字符串数组，元素含义待现场抓包确认；未签收前
// UsableAsSoleEvidence 恒为 false。

import (
	"encoding/json"
	"fmt"
)

const actionTypeFinishResponse = "finishResponse"

// FinishResponse 是结束握手的解析结果。
type FinishResponse struct {
	HeaderID           int
	SerialNumber       string
	ActionID           string
	Targets            []string
	OrderID            string
	TaskID             string
	SemanticsConfirmed bool
	Warnings           []string
}

// EndHandshakeEvidence 是结束握手可用的证据结论。
type EndHandshakeEvidence struct {
	Handshake            bool
	OrderID              string
	TaskID               string
	UsableAsSoleEvidence bool
	Reason               string
}

// ParseFinishResponse 解析 finishResponse 即时动作并按设备身份与版本校验。
// target 必须是字符串数组，其他形状一律拒绝（VG-06/VG-12）。
func ParseFinishResponse(payload []byte, device *DeviceBinding) (*FinishResponse, error) {
	if device == nil || device.Protocol == nil {
		return nil, fmt.Errorf("设备绑定为空")
	}
	var raw rawInstantActions
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("finishResponse 解析失败: %w", err)
	}
	if raw.Version != string(device.Protocol.WireVersion) {
		return nil, fmt.Errorf("finishResponse 版本 %q 与配置 %q 不一致",
			raw.Version, device.Protocol.WireVersion)
	}
	serial, err := device.ResolveSerial(raw.SerialNumber, raw.SerialNum)
	if err != nil {
		return nil, err
	}
	var found *Action
	for i := range raw.Actions {
		if raw.Actions[i].ActionType == actionTypeFinishResponse {
			action, err := decodeActions(raw.Actions[i : i+1])
			if err != nil {
				return nil, err
			}
			found = &action[0]
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("报文不含 finishResponse 动作")
	}
	value, ok := found.ParameterValue("target")
	if !ok {
		return nil, fmt.Errorf("finishResponse 缺少 target 参数")
	}
	targets, err := toStringArray(value)
	if err != nil {
		return nil, fmt.Errorf("finishResponse.target 形状非法: %w", err)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("finishResponse.target 为空数组")
	}
	out := &FinishResponse{
		HeaderID: raw.HeaderID, SerialNumber: serial, ActionID: found.ActionID,
		Targets: targets, SemanticsConfirmed: device.Vehicle.FinishTargetSemanticsConfirmed,
	}
	// VG-06 样本按 [orderId, taskId] 排列；元素含义未签收，仅作形状映射。
	if len(targets) > 0 {
		out.OrderID = targets[0]
	}
	if len(targets) > 1 {
		out.TaskID = targets[1]
	}
	if !out.SemanticsConfirmed {
		out.Warnings = append(out.Warnings, "FINISH_RESPONSE_TARGET_SEMANTICS_UNCONFIRMED")
	}
	if len(targets) > 2 {
		out.Warnings = append(out.Warnings, "FINISH_RESPONSE_TARGET_EXTRA_ELEMENTS")
	}
	return out, nil
}

// Evidence 生成结束握手证据。即使形状合法，也不允许单独推进业务或释放资源。
func (f *FinishResponse) Evidence(vehicle *VehicleProfile) EndHandshakeEvidence {
	ev := EndHandshakeEvidence{OrderID: f.OrderID, TaskID: f.TaskID}
	if vehicle == nil || !vehicle.SupportsFinishHandshake {
		ev.Reason = "FINISH_HANDSHAKE_DISABLED"
		return ev
	}
	ev.Handshake = true
	if !f.SemanticsConfirmed {
		ev.Reason = "FINISH_RESPONSE_TARGET_SEMANTICS_UNCONFIRMED"
		return ev
	}
	ev.Reason = "FINISH_RESPONSE_HANDSHAKE_ONLY"
	return ev
}

// toStringArray 把 JSON 数组转换为字符串数组；非数组或非字符串元素拒绝。
func toStringArray(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("期望数组，实际 %T", value)
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("元素 %d 期望字符串，实际 %T", i, item)
		}
		out = append(out, s)
	}
	return out, nil
}
