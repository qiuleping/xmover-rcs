package contract

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 以下接口断言在编译期校验生成物：客户端/服务端方法集与流式形态必须与冻结契约一致。
// 任一方法缺失或签名不符，编译即失败。

// mapReleaseV2Client 断言 MapRelease 客户端新增的 7 个方法及流式签名。
type mapReleaseV2Client interface {
	ApplyDraftChanges(ctx context.Context, in *rcsv1.ApplyDraftChangesRequest, opts ...grpc.CallOption) (*rcsv1.DraftView, error)
	PreviewRoute(ctx context.Context, in *rcsv1.PreviewRouteRequest, opts ...grpc.CallOption) (*rcsv1.PreviewRouteReply, error)
	// PreviewImport 为客户端流：返回流对象，入参不含单条消息。
	PreviewImport(ctx context.Context, opts ...grpc.CallOption) (rcsv1.MapRelease_PreviewImportClient, error)
	ApplyImport(ctx context.Context, in *rcsv1.ApplyImportRequest, opts ...grpc.CallOption) (*rcsv1.DraftView, error)
	// ExportDraft 为服务端流：入参单条请求，返回流对象。
	ExportDraft(ctx context.Context, in *rcsv1.ExportDraftRequest, opts ...grpc.CallOption) (rcsv1.MapRelease_ExportDraftClient, error)
	GetDraftDiff(ctx context.Context, in *rcsv1.GetDraftDiffRequest, opts ...grpc.CallOption) (*rcsv1.DraftDiffReply, error)
	ListReleases(ctx context.Context, in *rcsv1.ListReleasesRequest, opts ...grpc.CallOption) (*rcsv1.ListReleasesReply, error)
}

var _ mapReleaseV2Client = rcsv1.MapReleaseClient(nil)

// mapReleaseV2Server 断言 MapRelease 服务端新增的 7 个方法及流式签名。
type mapReleaseV2Server interface {
	ApplyDraftChanges(context.Context, *rcsv1.ApplyDraftChangesRequest) (*rcsv1.DraftView, error)
	PreviewRoute(context.Context, *rcsv1.PreviewRouteRequest) (*rcsv1.PreviewRouteReply, error)
	// PreviewImport 客户端流：服务端只接收流。
	PreviewImport(rcsv1.MapRelease_PreviewImportServer) error
	ApplyImport(context.Context, *rcsv1.ApplyImportRequest) (*rcsv1.DraftView, error)
	// ExportDraft 服务端流：服务端按请求写入流。
	ExportDraft(*rcsv1.ExportDraftRequest, rcsv1.MapRelease_ExportDraftServer) error
	GetDraftDiff(context.Context, *rcsv1.GetDraftDiffRequest) (*rcsv1.DraftDiffReply, error)
	ListReleases(context.Context, *rcsv1.ListReleasesRequest) (*rcsv1.ListReleasesReply, error)
}

var _ mapReleaseV2Server = rcsv1.MapReleaseServer(nil)

// releaseActivationCapabilityClient 断言 ReleaseActivation 客户端具备能力探测方法。
type releaseActivationCapabilityClient interface {
	GetActivationCapabilities(ctx context.Context, in *rcsv1.GetActivationCapabilitiesRequest, opts ...grpc.CallOption) (*rcsv1.ActivationCapabilities, error)
}

var _ releaseActivationCapabilityClient = rcsv1.ReleaseActivationClient(nil)

// releaseActivationCapabilityServer 断言服务端同样具备能力探测方法（P4 注册点）。
type releaseActivationCapabilityServer interface {
	GetActivationCapabilities(context.Context, *rcsv1.GetActivationCapabilitiesRequest) (*rcsv1.ActivationCapabilities, error)
}

var _ releaseActivationCapabilityServer = rcsv1.ReleaseActivationServer(nil)

// TestMapReleaseNewMethodNames 验证 MapRelease 7 个新增方法的全名常量。
func TestMapReleaseNewMethodNames(t *testing.T) {
	cases := []struct{ got, want string }{
		{rcsv1.MapRelease_ApplyDraftChanges_FullMethodName, "/rcs.v1.MapRelease/ApplyDraftChanges"},
		{rcsv1.MapRelease_PreviewRoute_FullMethodName, "/rcs.v1.MapRelease/PreviewRoute"},
		{rcsv1.MapRelease_PreviewImport_FullMethodName, "/rcs.v1.MapRelease/PreviewImport"},
		{rcsv1.MapRelease_ApplyImport_FullMethodName, "/rcs.v1.MapRelease/ApplyImport"},
		{rcsv1.MapRelease_ExportDraft_FullMethodName, "/rcs.v1.MapRelease/ExportDraft"},
		{rcsv1.MapRelease_GetDraftDiff_FullMethodName, "/rcs.v1.MapRelease/GetDraftDiff"},
		{rcsv1.MapRelease_ListReleases_FullMethodName, "/rcs.v1.MapRelease/ListReleases"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("方法名 %q，期望 %q", c.got, c.want)
		}
	}
}

// TestReleaseActivationCapabilitiesMethod 验证能力探测方法名常量。
func TestReleaseActivationCapabilitiesMethod(t *testing.T) {
	const want = "/rcs.v1.ReleaseActivation/GetActivationCapabilities"
	if got := rcsv1.ReleaseActivation_GetActivationCapabilities_FullMethodName; got != want {
		t.Errorf("方法名 %q，期望 %q", got, want)
	}
}

// TestMapReleaseStreamingSemantics 用描述符验证 15 个方法的流式语义：
// PreviewImport 仅客户端流，ExportDraft 仅服务端流，其余为一元调用。
func TestMapReleaseStreamingSemantics(t *testing.T) {
	svc := rcsv1.File_rcs_v1_release_proto.Services().ByName("MapRelease")
	if svc == nil {
		t.Fatal("release.proto 缺少 MapRelease 服务")
	}
	if got := svc.Methods().Len(); got != 15 {
		t.Fatalf("MapRelease 方法数 %d，契约应为 8 个既有 + 7 个新增 = 15", got)
	}

	cases := []struct {
		method        protoreflect.Name
		input, output protoreflect.Name
		clientStream  bool
		serverStream  bool
	}{
		// 既有 8 个：流式形态不变。
		{"CreateDraft", "CreateDraftRequest", "DraftView", false, false},
		{"GetDraft", "GetDraftRequest", "DraftView", false, false},
		{"GetDraftDocument", "GetDraftDocumentRequest", "DraftDocument", false, false},
		{"UpdateDraftDocument", "UpdateDraftDocumentRequest", "DraftView", false, false},
		{"ValidateDraft", "ValidateDraftRequest", "ValidationReport", false, false},
		{"RequestRelease", "RequestReleaseRequest", "ReleaseView", false, false},
		{"GetRelease", "GetReleaseRequest", "ReleaseView", false, false},
		{"FetchReleaseArtifact", "FetchReleaseArtifactRequest", "ArtifactChunk", false, true},
		// 新增 7 个。
		{"ApplyDraftChanges", "ApplyDraftChangesRequest", "DraftView", false, false},
		{"PreviewRoute", "PreviewRouteRequest", "PreviewRouteReply", false, false},
		{"PreviewImport", "ImportUploadChunk", "ImportPreview", true, false},
		{"ApplyImport", "ApplyImportRequest", "DraftView", false, false},
		{"ExportDraft", "ExportDraftRequest", "DraftExportChunk", false, true},
		{"GetDraftDiff", "GetDraftDiffRequest", "DraftDiffReply", false, false},
		{"ListReleases", "ListReleasesRequest", "ListReleasesReply", false, false},
	}
	for _, c := range cases {
		m := svc.Methods().ByName(c.method)
		if m == nil {
			t.Errorf("MapRelease 缺少方法 %s", c.method)
			continue
		}
		if got := m.Input().Name(); got != c.input {
			t.Errorf("%s 入参 %s，期望 %s", c.method, got, c.input)
		}
		if got := m.Output().Name(); got != c.output {
			t.Errorf("%s 出参 %s，期望 %s", c.method, got, c.output)
		}
		if got := m.IsStreamingClient(); got != c.clientStream {
			t.Errorf("%s 客户端流 %v，期望 %v", c.method, got, c.clientStream)
		}
		if got := m.IsStreamingServer(); got != c.serverStream {
			t.Errorf("%s 服务端流 %v，期望 %v", c.method, got, c.serverStream)
		}
	}
}

// assertFieldNumber 断言消息字段存在且编号等于契约值。
func assertFieldNumber(t *testing.T, msg proto.Message, field string, want protoreflect.FieldNumber) {
	t.Helper()
	fd := msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(field))
	if fd == nil {
		t.Errorf("消息 %T 缺少字段 %s", msg, field)
		return
	}
	if fd.Number() != want {
		t.Errorf("字段 %T.%s 编号 %d，契约定义应为 %d", msg, field, fd.Number(), want)
	}
}

// assertOptional 断言字段使用 proto3 optional，保证“未声明 ≠ 零值”的语义。
func assertOptional(t *testing.T, msg proto.Message, field string) {
	t.Helper()
	fd := msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(field))
	if fd == nil {
		t.Errorf("消息 %T 缺少字段 %s", msg, field)
		return
	}
	if !fd.HasOptionalKeyword() {
		t.Errorf("字段 %T.%s 应为 optional，当前未声明 optional", msg, field)
	}
}

// TestKeyFieldNumbers 断言本轮契约的关键字段编号。
func TestKeyFieldNumbers(t *testing.T) {
	// MapNode 6/7/8。
	assertFieldNumber(t, &rcsv1.MapNode{}, "purpose", 6)
	assertFieldNumber(t, &rcsv1.MapNode{}, "allowedHeadingRad", 7)
	assertFieldNumber(t, &rcsv1.MapNode{}, "turnConstraint", 8)

	// MapEdge 10–15。
	assertFieldNumber(t, &rcsv1.MapEdge{}, "segmentId", 10)
	assertFieldNumber(t, &rcsv1.MapEdge{}, "geometryPoints", 11)
	assertFieldNumber(t, &rcsv1.MapEdge{}, "leftWidthM", 12)
	assertFieldNumber(t, &rcsv1.MapEdge{}, "rightWidthM", 13)
	assertFieldNumber(t, &rcsv1.MapEdge{}, "speedLimitMps", 14)
	assertFieldNumber(t, &rcsv1.MapEdge{}, "travelDirection", 15)

	// MapConnection 10–15。
	assertFieldNumber(t, &rcsv1.MapConnection{}, "connectionType", 10)
	assertFieldNumber(t, &rcsv1.MapConnection{}, "fromDockNodeId", 11)
	assertFieldNumber(t, &rcsv1.MapConnection{}, "toDockNodeId", 12)
	assertFieldNumber(t, &rcsv1.MapConnection{}, "facility", 13)
	assertFieldNumber(t, &rcsv1.MapConnection{}, "vehicleTypeLimits", 14)
	assertFieldNumber(t, &rcsv1.MapConnection{}, "capacity", 15)

	// MapDocument 11–13。
	assertFieldNumber(t, &rcsv1.MapDocument{}, "regions", 11)
	assertFieldNumber(t, &rcsv1.MapDocument{}, "scenes", 12)
	assertFieldNumber(t, &rcsv1.MapDocument{}, "schemaVersion", 13)

	// RobotOrder 5/6/7。
	assertFieldNumber(t, &rcsv1.RobotOrder{}, "startSequence", 5)
	assertFieldNumber(t, &rcsv1.RobotOrder{}, "releasedThroughSequence", 6)
	assertFieldNumber(t, &rcsv1.RobotOrder{}, "businessPhase", 7)

	// DeviceCapabilities 6/7。
	assertFieldNumber(t, &rcsv1.DeviceCapabilities{}, "supportsTypedOrder", 6)
	assertFieldNumber(t, &rcsv1.DeviceCapabilities{}, "typedOrderFeatures", 7)

	// CheckCommandPermitRequest.protocolRef=6、Reply.lastConfirmedSequence=2。
	assertFieldNumber(t, &rcsv1.CheckCommandPermitRequest{}, "protocolRef", 6)
	assertFieldNumber(t, &rcsv1.CheckCommandPermitReply{}, "lastConfirmedSequence", 2)
	assertFieldNumber(t, &rcsv1.ProtocolCommandRef{}, "lastSequenceId", 6)

	// 激活格式与能力探测（M1/P4）。
	assertFieldNumber(t, &rcsv1.ActivateReleaseRequest{}, "formatVersion", 7)
	assertFieldNumber(t, &rcsv1.GetActivationCapabilitiesRequest{}, "context", 1)
	assertFieldNumber(t, &rcsv1.ActivationCapabilities{}, "manifestFormats", 1)
	assertFieldNumber(t, &rcsv1.ActivationCapabilities{}, "maxDocumentSchemaVersion", 2)

	// ReleaseManifest.formatVersion=3。
	assertFieldNumber(t, &rcsv1.ReleaseManifest{}, "formatVersion", 3)
}

// TestOptionalFieldSemantics 断言“未声明 ≠ 零值”的字段确实为 optional。
func TestOptionalFieldSemantics(t *testing.T) {
	assertOptional(t, &rcsv1.MapEdge{}, "leftWidthM")
	assertOptional(t, &rcsv1.MapEdge{}, "rightWidthM")
	assertOptional(t, &rcsv1.MapEdge{}, "speedLimitMps")
	assertOptional(t, &rcsv1.MapConnection{}, "capacity")
	assertOptional(t, &rcsv1.RobotOrder{}, "startSequence")
	assertOptional(t, &rcsv1.RobotOrder{}, "releasedThroughSequence")
	assertOptional(t, &rcsv1.CheckCommandPermitReply{}, "lastConfirmedSequence")
}

// TestMapNodeReservedNine 断言 MapNode 9 号预留给 minTurnRadiusM，未被任何字段占用。
func TestMapNodeReservedNine(t *testing.T) {
	md := (&rcsv1.MapNode{}).ProtoReflect().Descriptor()
	if !md.ReservedRanges().Has(9) {
		t.Fatalf("MapNode 未声明 reserved 9，保留区间: %v", md.ReservedRanges())
	}
	if fd := md.Fields().ByNumber(9); fd != nil {
		t.Errorf("MapNode 9 号已被字段 %s 占用，契约要求 reserved", fd.TextName())
	}
}

// TestUnchangedContractFields 断言本轮明确不动项保持原编号。
func TestUnchangedContractFields(t *testing.T) {
	// RequestContext.dispatchEpoch = 3，类型/编号/语义不变。
	assertFieldNumber(t, &rcsv1.RequestContext{}, "dispatchEpoch", 3)
	assertOptional(t, &rcsv1.RequestContext{}, "dispatchEpoch")

	// WorkflowRef 字段集与编号不变。
	assertFieldNumber(t, &rcsv1.WorkflowRef{}, "workflowId", 1)
	assertFieldNumber(t, &rcsv1.WorkflowRef{}, "workflowRevision", 2)
	assertFieldNumber(t, &rcsv1.WorkflowRef{}, "runtimeAbi", 3)
	assertFieldNumber(t, &rcsv1.WorkflowRef{}, "sourceSha256", 4)
	if got := (&rcsv1.WorkflowRef{}).ProtoReflect().Descriptor().Fields().Len(); got != 4 {
		t.Errorf("WorkflowRef 字段数 %d，契约要求保持 4 个", got)
	}
}
