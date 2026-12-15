// Package contract 提供 D01 契约基线的可执行验证。
//
// 覆盖内部 Proto 的 JSON 映射（lowerCamelCase）、关键字段编号与服务方法名，
// 用于在契约改动后定位字段编号冲突或 JSON 键不兼容。
package contract

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestJSONMappingLowerCamelCase 验证内部消息按 lowerCamelCase 输出 JSON 键，
// 与 08 服务间接口契约的字段命名约定保持一致。
func TestJSONMappingLowerCamelCase(t *testing.T) {
	req := &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a", RequestId: "REQ-1"},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "wms-01"},
		Task: &rcsv1.TaskSpec{
			ExternalTaskId: "TASK-017",
			TaskType:       "transport",
		},
	}
	data, err := protojson.Marshal(req)
	if err != nil {
		t.Fatalf("protojson.Marshal 失败: %v", err)
	}
	text := string(data)
	for _, key := range []string{`"siteId"`, `"requestId"`, `"principalId"`, `"externalTaskId"`, `"taskType"`} {
		if !strings.Contains(text, key) {
			t.Errorf("JSON 缺少 lowerCamelCase 键 %s，实际输出: %s", key, text)
		}
	}
	for _, key := range []string{`"site_id"`, `"task_id"`, `"external_task_id"`} {
		if strings.Contains(text, key) {
			t.Errorf("JSON 出现 snake_case 键 %s，与 lowerCamelCase 约定冲突: %s", key, text)
		}
	}
}

// TestFieldNumbers 用反射读取关键消息字段编号，与 rcs-architecture/proto/rcs/v1 原始定义比对。
// 字段编号冲突会在 protoc 生成时拒绝，这里确认生成结果与契约定义一致。
func TestFieldNumbers(t *testing.T) {
	cases := []struct {
		msg     proto.Message
		field   string
		wantNum protoreflect.FieldNumber
	}{
		{&rcsv1.SubmitTaskRequest{}, "context", 1},
		{&rcsv1.SubmitTaskRequest{}, "actor", 2},
		{&rcsv1.SubmitTaskRequest{}, "task", 3},
		{&rcsv1.TaskSpec{}, "externalTaskId", 1},
		{&rcsv1.TaskSpec{}, "origin", 4},
		{&rcsv1.TaskSpec{}, "destination", 5},
		{&rcsv1.TaskSpec{}, "program", 10},
		{&rcsv1.TaskSpec{}, "priorityClass", 11},
		{&rcsv1.CallbackEvent{}, "statusChanged", 7},
		{&rcsv1.CallbackEvent{}, "handover", 8},
		{&rcsv1.CallbackEvent{}, "resourceControl", 9},
		{&rcsv1.SendCommandRequest{}, "robotOrder", 11},
		{&rcsv1.SendCommandRequest{}, "robotAction", 12},
		{&rcsv1.SendCommandRequest{}, "peripheralAction", 13},
		{&rcsv1.SendCommandRequest{}, "prepareRobotMap", 14},
	}
	for _, c := range cases {
		field := c.msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(c.field))
		if field == nil {
			t.Errorf("消息 %T 缺少字段 %s", c.msg, c.field)
			continue
		}
		if field.Number() != c.wantNum {
			t.Errorf("字段 %s 编号 %d，契约定义应为 %d", c.field, field.Number(), c.wantNum)
		}
	}
}

// TestServiceMethodNames 验证旧客户端按 /rcs.v1.<Service>/<Method> 的方法名可读，
// 服务名与 proto 包名 rcs.v1 一致。
func TestServiceMethodNames(t *testing.T) {
	cases := []struct{ got, want string }{
		{rcsv1.TaskControl_SubmitTask_FullMethodName, "/rcs.v1.TaskControl/SubmitTask"},
		{rcsv1.TaskControl_GetTask_FullMethodName, "/rcs.v1.TaskControl/GetTask"},
		{rcsv1.DeviceEvents_ReportControlEvent_FullMethodName, "/rcs.v1.DeviceEvents/ReportControlEvent"},
		{rcsv1.CallbackOutbox_ClaimEvents_FullMethodName, "/rcs.v1.CallbackOutbox/ClaimEvents"},
		{rcsv1.ReleaseActivation_ActivateRelease_FullMethodName, "/rcs.v1.ReleaseActivation/ActivateRelease"},
		{rcsv1.RobotAdapter_SendCommand_FullMethodName, "/rcs.v1.RobotAdapter/SendCommand"},
		{rcsv1.PeripheralAdapter_QueryDiagnostics_FullMethodName, "/rcs.v1.PeripheralAdapter/QueryDiagnostics"},
		{rcsv1.MapRelease_FetchReleaseArtifact_FullMethodName, "/rcs.v1.MapRelease/FetchReleaseArtifact"},
		{rcsv1.LuaRuntime_EvaluateNextStep_FullMethodName, "/rcs.v1.LuaRuntime/EvaluateNextStep"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("方法名 %q，期望 %q", c.got, c.want)
		}
	}
}
