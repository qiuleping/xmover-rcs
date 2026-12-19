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

// TestMapEditorJSONMapping 验证地图编辑器新增字段的 JSON 键为 lowerCamelCase，
// 且可选字段（未声明 ≠ 零值）保持可选语义（08契约 §2 字段命名）。
func TestMapEditorJSONMapping(t *testing.T) {
	req := &rcsv1.ApplyDraftChangesRequest{
		DraftId: "draft-1", ExpectedDraftRevision: 3, WriterSchemaVersion: "v2",
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-1",
			Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: &rcsv1.DraftDocument{
				DocumentId: "map-1",
				Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
					MapId: "map-1", SchemaVersion: "v2",
					Edges: []*rcsv1.MapEdge{{
						EdgeId: "E1", LeftWidthM: proto.Float64(0.5),
						TravelDirection: rcsv1.MapEdge_TRAVEL_DIRECTION_BOTH,
					}},
				}},
			}},
		}},
	}
	text := mustJSON(t, req)
	for _, key := range []string{`"writerSchemaVersion"`, `"expectedDraftRevision"`, `"schemaVersion"`,
		`"leftWidthM"`, `"travelDirection"`} {
		if !strings.Contains(text, key) {
			t.Errorf("JSON 缺少 lowerCamelCase 键 %s，实际输出: %s", key, text)
		}
	}
	// 未设置的 optional 字段不得出现（未声明 ≠ 0）。
	edge := &rcsv1.MapEdge{EdgeId: "E1"}
	edgeText := mustJSON(t, edge)
	for _, key := range []string{`"rightWidthM"`, `"speedLimitMps"`, `"maxLoadKg"`} {
		if strings.Contains(edgeText, key) {
			t.Errorf("未声明的 optional 字段 %s 不应出现在 JSON: %s", key, edgeText)
		}
	}
}

// TestNodeReservedTurnField 验证 MapNode 9 号保留位未被占用（S11）：
// 最大字段号必须为 8，避免后续启用 minTurnRadiusM 时复用历史编号。
func TestNodeReservedTurnField(t *testing.T) {
	fields := (&rcsv1.MapNode{}).ProtoReflect().Descriptor().Fields()
	if got := fields.ByNumber(9); got != nil {
		t.Errorf("MapNode 9 号为保留位，不应被字段 %s 占用", got.Name())
	}
	max := protoreflect.FieldNumber(0)
	for i := 0; i < fields.Len(); i++ {
		if n := fields.Get(i).Number(); n > max {
			max = n
		}
	}
	if max != 8 {
		t.Errorf("MapNode 最大字段号 %d，期望 8（9 号保留）", max)
	}
}

// mustJSON 以 protojson 编码消息并返回字符串（契约断言辅助）。
func mustJSON(t *testing.T, msg proto.Message) string {
	t.Helper()
	data, err := protojson.Marshal(msg)
	if err != nil {
		t.Fatalf("protojson.Marshal 失败: %v", err)
	}
	return string(data)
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
		// 地图编辑器与发布契约（冻结稿 §6.1 追加字段编号）。
		{&rcsv1.Issue{}, "severity", 4},
		{&rcsv1.Issue{}, "documentId", 5},
		{&rcsv1.Issue{}, "objectId", 6},
		{&rcsv1.Issue{}, "fieldPath", 7},
		{&rcsv1.MapNode{}, "purpose", 6},
		{&rcsv1.MapNode{}, "allowedHeadingRad", 7},
		{&rcsv1.MapNode{}, "turnConstraint", 8},
		{&rcsv1.MapEdge{}, "segmentId", 10},
		{&rcsv1.MapEdge{}, "geometryPoints", 11},
		{&rcsv1.MapEdge{}, "leftWidthM", 12},
		{&rcsv1.MapEdge{}, "rightWidthM", 13},
		{&rcsv1.MapEdge{}, "speedLimitMps", 14},
		{&rcsv1.MapEdge{}, "travelDirection", 15},
		{&rcsv1.MapConnection{}, "capacity", 15},
		{&rcsv1.MapDocument{}, "regions", 11},
		{&rcsv1.MapDocument{}, "scenes", 12},
		{&rcsv1.MapDocument{}, "schemaVersion", 13},
		{&rcsv1.DraftDocument{}, "compatibility", 6},
		{&rcsv1.DraftView{}, "supportedSchemaVersion", 5},
		{&rcsv1.ActivateReleaseRequest{}, "formatVersion", 7},
		{&rcsv1.ApplyDraftChangesRequest{}, "writerSchemaVersion", 7},
		{&rcsv1.ApplyImportRequest{}, "writerSchemaVersion", 9},
		{&rcsv1.ImportPreview{}, "expiresAt", 11},
		{&rcsv1.ReleaseManifest{}, "formatVersion", 3},
		{&rcsv1.PreviewRouteReply{}, "headingRad", 10},
		{&rcsv1.ReleaseSummary{}, "draftRevision", 9},
		{&rcsv1.DraftDiffReply{}, "nextPageToken", 9},
		// 20 提案：策略配置字段编号（冻结，不复用既有消息字段）。
		{&rcsv1.SetPolicyConfigRequest{}, "operationId", 3},
		{&rcsv1.SetPolicyConfigRequest{}, "kind", 4},
		{&rcsv1.SetPolicyConfigRequest{}, "expectedRevision", 13},
		{&rcsv1.SetPolicyConfigRequest{}, "remove", 14},
		{&rcsv1.SetPolicyConfigReply{}, "policyRevision", 1},
		{&rcsv1.SetPolicyConfigReply{}, "disposition", 2},
		{&rcsv1.PolicyConfigView{}, "latestRevision", 2},
		{&rcsv1.PolicyKindConfig{}, "inherited", 10},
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
		// 本期新增 7 个地图编辑器 RPC（冻结稿 §5 路由表）。
		{rcsv1.MapRelease_ApplyDraftChanges_FullMethodName, "/rcs.v1.MapRelease/ApplyDraftChanges"},
		{rcsv1.MapRelease_PreviewRoute_FullMethodName, "/rcs.v1.MapRelease/PreviewRoute"},
		{rcsv1.MapRelease_PreviewImport_FullMethodName, "/rcs.v1.MapRelease/PreviewImport"},
		{rcsv1.MapRelease_ApplyImport_FullMethodName, "/rcs.v1.MapRelease/ApplyImport"},
		{rcsv1.MapRelease_ExportDraft_FullMethodName, "/rcs.v1.MapRelease/ExportDraft"},
		{rcsv1.MapRelease_GetDraftDiff_FullMethodName, "/rcs.v1.MapRelease/GetDraftDiff"},
		{rcsv1.MapRelease_ListReleases_FullMethodName, "/rcs.v1.MapRelease/ListReleases"},
		{rcsv1.LuaRuntime_EvaluateNextStep_FullMethodName, "/rcs.v1.LuaRuntime/EvaluateNextStep"},
		// 20 提案：策略配置生产入口独立服务（写方法与会话只读运维身份分离）。
		{rcsv1.PolicyAdmin_SetPolicyConfig_FullMethodName, "/rcs.v1.PolicyAdmin/SetPolicyConfig"},
		{rcsv1.PolicyAdmin_GetPolicyConfig_FullMethodName, "/rcs.v1.PolicyAdmin/GetPolicyConfig"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("方法名 %q，期望 %q", c.got, c.want)
		}
	}
}
