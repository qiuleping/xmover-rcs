// D08/D09 地图编辑器服务端集成测试（真 PostgreSQL + bufconn gRPC）：
// 草稿追加修订与删除墓碑、历史修订可读、批量变更幂等与冲突、schema 版本与降级检测、
// 只读文档禁发布、路线预览、导入预览/提交/过期、导出回读、差异与发布列表分页。
// 未设置 RCS_TEST_PG_URL（无 Docker 环境）时整组用例跳过，由交付说明注明。
package integration

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
)

// startEditorService 启动 rcs-map（无核心客户端）并返回客户端与存储，用于地图侧用例。
func startEditorService(t *testing.T, importTTL time.Duration) (rcsv1.MapReleaseClient, *maps.Store, string) {
	t.Helper()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := maps.NewStore(context.Background(), testURL)
	if err != nil {
		t.Fatalf("创建地图存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterMapReleaseServer(gs, maps.NewServiceWithOptions(store, "site-a", nil, "",
		maps.ServiceOptions{ImportTTL: importTTL, ManifestFormatVersion: "v2"}))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接 rcs-map 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewMapReleaseClient(conn), store, testURL
}

// editorCtx 构造站点请求上下文。
func editorCtx() *rcsv1.RequestContext {
	return &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-EDIT"}
}

// editorDoc 构造 v1 地图文档（两节点一条主干边）。
func editorDoc(docID string) *rcsv1.DraftDocument {
	return &rcsv1.DraftDocument{
		DocumentId: docID,
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: docID, FloorId: "F1", DomainId: "dom-a",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", Pose: &rcsv1.Pose{XM: 0, YM: 0}},
				{NodeId: "N2", Pose: &rcsv1.Pose{XM: 10, YM: 0}},
			},
			Edges: []*rcsv1.MapEdge{{
				EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", LengthM: 10,
				RoadClass: rcsv1.MapEdge_MAIN,
			}},
		}},
	}
}

// createEditorDraft 建草稿并返回初始修订（1）。
func createEditorDraft(t *testing.T, client rcsv1.MapReleaseClient, draftID string) {
	t.Helper()
	if _, err := client.CreateDraft(context.Background(), &rcsv1.CreateDraftRequest{
		Context: editorCtx(), OperationId: draftID,
	}); err != nil {
		t.Fatalf("创建草稿失败: %v", err)
	}
}

// applyDocs 批量写入文档（v1 写入方），返回新视图。
func applyDocs(t *testing.T, client rcsv1.MapReleaseClient, draftID, opID string,
	expected uint64, docs ...*rcsv1.DraftDocument) *rcsv1.DraftView {
	t.Helper()
	changes := make([]*rcsv1.DraftDocumentChange, 0, len(docs))
	for _, d := range docs {
		changes = append(changes, &rcsv1.DraftDocumentChange{
			DocumentId: d.GetDocumentId(),
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: d},
		})
	}
	view, err := client.ApplyDraftChanges(context.Background(), &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), Actor: &rcsv1.BusinessActor{PrincipalId: "editor"},
		OperationId: opID, DraftId: draftID, ExpectedDraftRevision: expected, Changes: changes,
	})
	if err != nil {
		t.Fatalf("批量写入失败: %v", err)
	}
	return view
}

// TestApplyDraftChangesAppendAndHistory 验证批量变更追加修订、删除写墓碑且历史修订可读。
func TestApplyDraftChangesAppendAndHistory(t *testing.T) {
	ctx := context.Background()
	client, _, testURL := startEditorService(t, 30*time.Minute)
	conn := pgxMustConn(t, testURL)
	createEditorDraft(t, client, "draft-h")

	// 一次写入两个文档：修订 1 → 2，文档清单含两个。
	view := applyDocs(t, client, "draft-h", "op-1", 1, editorDoc("map-a"), editorDoc("map-b"))
	if view.GetDraftRevision() != 2 || len(view.GetDocumentIds()) != 2 {
		t.Fatalf("批量写入后版本/清单不符: %+v", view)
	}
	if view.GetSupportedSchemaVersion() != "v2" {
		t.Errorf("DraftView 应回显服务端支持的最高 schema 版本: %+v", view)
	}

	// 再改 map-a：修订 3；历史修订 2 仍可精确读取（旧内容节点仍为 N1/N2）。
	modified := editorDoc("map-a")
	modified.GetMapDocument().Nodes[0].NodeId = "N1-NEW"
	modified.GetMapDocument().Edges[0].FromNodeId = "N1-NEW"
	applyDocs(t, client, "draft-h", "op-2", 2, modified)
	old, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
		Context: editorCtx(), DraftId: "draft-h", DraftRevision: 2, DocumentId: "map-a",
	})
	if err != nil || old.GetMapDocument().GetNodes()[0].GetNodeId() != "N1" {
		t.Fatalf("历史修订应可读且内容为旧值: %v %+v", err, old)
	}
	latest, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
		Context: editorCtx(), DraftId: "draft-h", DraftRevision: 3, DocumentId: "map-a",
	})
	if err != nil || latest.GetMapDocument().GetNodes()[0].GetNodeId() != "N1-NEW" {
		t.Fatalf("当前修订应读到新内容: %v %+v", err, latest)
	}

	// 删除 map-b：修订 4 写墓碑，不物理删行；该修订下文档不存在，旧修订仍可读。
	removed, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-3", DraftId: "draft-h", ExpectedDraftRevision: 3,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-b", Change: &rcsv1.DraftDocumentChange_Remove{Remove: &rcsv1.RemoveDraftDocument{}},
		}},
	})
	if err != nil || removed.GetDraftRevision() != 4 || len(removed.GetDocumentIds()) != 1 {
		t.Fatalf("删除文档失败: %v %+v", err, removed)
	}
	if _, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
		Context: editorCtx(), DraftId: "draft-h", DraftRevision: 4, DocumentId: "map-b",
	}); status.Code(err) != codes.NotFound {
		t.Errorf("墓碑修订下文档应 NotFound，实际 %v", err)
	}
	if _, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
		Context: editorCtx(), DraftId: "draft-h", DraftRevision: 2, DocumentId: "map-b",
	}); err != nil {
		t.Errorf("删除前的历史修订仍应可读: %v", err)
	}
	var historyRows, tombstoneRows int
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM rcs_map.draft_documents
		WHERE draft_id='draft-h' AND document_id='map-b'`).Scan(&historyRows)
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM rcs_map.draft_documents
		WHERE draft_id='draft-h' AND document_id='map-b' AND deleted`).Scan(&tombstoneRows)
	if historyRows < 2 || tombstoneRows != 1 {
		t.Errorf("应保留历史行与 1 条墓碑: 行=%d 墓碑=%d", historyRows, tombstoneRows)
	}

	// 读取超出当前头版本 → 版本不存在。
	if _, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
		Context: editorCtx(), DraftId: "draft-h", DraftRevision: 99, DocumentId: "map-a",
	}); status.Code(err) != codes.NotFound {
		t.Errorf("超出头版本应 NotFound，实际 %v", err)
	}
}

// TestApplyDraftChangesIdempotency 验证同键同参重放返回原结果，异参返回 ALREADY_EXISTS。
func TestApplyDraftChangesIdempotency(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startEditorService(t, 30*time.Minute)
	createEditorDraft(t, client, "draft-i")
	first := applyDocs(t, client, "draft-i", "op-same", 1, editorDoc("map-a"))

	// 同键同参（仍声明收到时的旧修订 1）：必须返回原结果而不是版本冲突。
	replayed, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-same", DraftId: "draft-i", ExpectedDraftRevision: 1,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a",
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: editorDoc("map-a")},
		}},
	})
	if err != nil || replayed.GetDraftRevision() != first.GetDraftRevision() {
		t.Fatalf("同键同参重放应返回原结果: %v %+v", err, replayed)
	}

	// 同键异参 → IDEMPOTENCY_CONFLICT（409）。
	_, err = client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-same", DraftId: "draft-i", ExpectedDraftRevision: 1,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-other",
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: editorDoc("map-other")},
		}},
	})
	if status.Code(err) != codes.AlreadyExists || !strings.Contains(err.Error(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("同键异参应 ALREADY_EXISTS/IDEMPOTENCY_CONFLICT，实际 %v", err)
	}

	// 空 changes 与 documentId 重复 → INVALID_ARGUMENT（400）。
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-empty", DraftId: "draft-i", ExpectedDraftRevision: 2,
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("空 changes 应 INVALID_ARGUMENT，实际 %v", err)
	}
	doc := editorDoc("map-dup")
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-dup", DraftId: "draft-i", ExpectedDraftRevision: 2,
		Changes: []*rcsv1.DraftDocumentChange{
			{DocumentId: "map-dup", Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: doc}},
			{DocumentId: "map-dup", Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: doc}},
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("documentId 重复应 INVALID_ARGUMENT，实际 %v", err)
	}
}

// TestSchemaVersionGuards 验证未知字段拒绝、schema 过新拒绝与文档级降级检测。
func TestSchemaVersionGuards(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startEditorService(t, 30*time.Minute)
	createEditorDraft(t, client, "draft-s")

	// 1) 未知字段：请求内嵌套未知字段 → 409 DOCUMENT_UNKNOWN_FIELDS。
	doc := editorDoc("map-a")
	doc.ProtoReflect().SetUnknown(protoreflect.RawFields([]byte{0xF8, 0x7F, 0x01}))
	_, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-unknown", DraftId: "draft-s", ExpectedDraftRevision: 1,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a", Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: doc},
		}},
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "DOCUMENT_UNKNOWN_FIELDS") {
		t.Fatalf("未知字段应 409 DOCUMENT_UNKNOWN_FIELDS，实际 %v", err)
	}

	// 2) 写入方 schema 高于支持集 → 409 DOCUMENT_SCHEMA_TOO_NEW。
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-newer", DraftId: "draft-s", ExpectedDraftRevision: 1,
		WriterSchemaVersion: "v3",
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a",
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: editorDoc("map-a")},
		}},
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "DOCUMENT_SCHEMA_TOO_NEW") {
		t.Fatalf("schema 过新应 409，实际 %v", err)
	}

	// 3) v2 文档必须由声明 v2 的写入方提交。
	v2doc := editorDoc("map-a")
	v2doc.GetMapDocument().SchemaVersion = "v2"
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-v2-mismatch", DraftId: "draft-s", ExpectedDraftRevision: 1,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a", Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: v2doc},
		}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("v2 文档配 v1 写入方应 409，实际 %v", err)
	}

	// 4) 正常 v2 写入：map-a 存为 v2。
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-v2", DraftId: "draft-s", ExpectedDraftRevision: 1,
		WriterSchemaVersion: "v2",
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a", Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: v2doc},
		}},
	}); err != nil {
		t.Fatalf("v2 文档写入失败: %v", err)
	}

	// 5) 文档级降级检测：对已存为 v2 的 map-a 用 v1 写入 → 409；
	//    同草稿其他 v1 文档不受影响（map-b 可写）。
	_, err = client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-downgrade", DraftId: "draft-s", ExpectedDraftRevision: 2,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a",
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: editorDoc("map-a")},
		}},
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "DOCUMENT_SCHEMA_TOO_NEW") {
		t.Fatalf("降级回写应 409，实际 %v", err)
	}
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-v1-other", DraftId: "draft-s", ExpectedDraftRevision: 2,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-b",
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: editorDoc("map-b")},
		}},
	}); err != nil {
		t.Fatalf("同草稿其他 v1 文档不应受降级检测影响: %v", err)
	}
}

// TestReadOnlyDocumentBlocksRelease 验证含未知字段的文档按只读处理：
// 校验返回阻断问题，发布拒绝且不生成制品。
func TestReadOnlyDocumentBlocksRelease(t *testing.T) {
	ctx := context.Background()
	client, _, testURL := startEditorService(t, 30*time.Minute)
	conn := pgxMustConn(t, testURL)
	createEditorDraft(t, client, "draft-ro")
	// 直接注入含未知字段的文档（模拟新版本编辑器写入，旧服务端只能只读展示）。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_map.draft_documents
		 (draft_id, document_id, draft_revision, content, content_sha256, deleted,
		  schema_version, writer_schema_version, compatibility)
		 VALUES ('draft-ro','map-ro',2,$1,$2,false,'v2','v3',0)`,
		[]byte(`{"documentId":"map-ro","mapDocument":{"mapId":"map-ro"},"futureField":1}`), "sha"); err != nil {
		t.Fatalf("注入只读文档失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_map.map_drafts SET draft_revision=2, document_ids='["map-ro"]' WHERE draft_id='draft-ro'`); err != nil {
		t.Fatalf("更新草稿头失败: %v", err)
	}

	// 读取标注 READ_ONLY（两段式读取）。
	doc, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
		Context: editorCtx(), DraftId: "draft-ro", DraftRevision: 2, DocumentId: "map-ro",
	})
	if err != nil || doc.GetCompatibility() != rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
		t.Fatalf("只读文档读取应标记 READ_ONLY: %v %+v", err, doc)
	}

	// 校验：阻断问题 DOCUMENT_READ_ONLY。
	report, err := client.ValidateDraft(ctx, &rcsv1.ValidateDraftRequest{
		Context: editorCtx(), DraftId: "draft-ro", DraftRevision: 2,
	})
	if err != nil || report.GetPassed() {
		t.Fatalf("只读文档应使校验不通过: %v %+v", err, report)
	}
	saw := false
	for _, is := range report.GetIssues() {
		if is.GetCode() == "DOCUMENT_READ_ONLY" && is.GetDocumentId() == "map-ro" {
			saw = true
		}
	}
	if !saw {
		t.Errorf("校验应返回 DOCUMENT_READ_ONLY 阻断问题: %+v", report.GetIssues())
	}

	// 发布拒绝（409 语义），且不生成发布记录/制品。
	_, err = client.RequestRelease(ctx, &rcsv1.RequestReleaseRequest{
		Context: editorCtx(), OperationId: "rel-ro",
		Target: &rcsv1.RequestReleaseRequest_Draft{
			Draft: &rcsv1.DraftRevision{DraftId: "draft-ro", DraftRevision: 2},
		},
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "DOCUMENT_READ_ONLY") {
		t.Fatalf("只读文档发布应 409 DOCUMENT_READ_ONLY，实际 %v", err)
	}
	var releases int
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM rcs_map.release_requests`).Scan(&releases)
	if releases != 0 {
		t.Errorf("拒绝发布不应生成发布记录: %d", releases)
	}

	// 写入只读文档 → 拒绝回写。
	if _, err := client.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
		Context: editorCtx(), OperationId: "op-ro", DraftId: "draft-ro", ExpectedDraftRevision: 2,
		Change: &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: editorDoc("map-ro")},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("只读文档禁止回写，实际 %v", err)
	}
}

// TestPreviewRoute 验证路线预览：拓扑可达、不可达仍 OK、非法引用 400。
func TestPreviewRoute(t *testing.T) {
	ctx := context.Background()
	client, _, _ := startEditorService(t, 30*time.Minute)
	createEditorDraft(t, client, "draft-r")
	applyDocs(t, client, "draft-r", "op-r", 1, editorDoc("map-a"))

	reply, err := client.PreviewRoute(ctx, &rcsv1.PreviewRouteRequest{
		Context: editorCtx(), DraftId: "draft-r", DraftRevision: 2,
		Mode: rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY,
		From: &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N1"},
		To:   &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N2"},
	})
	if err != nil || !reply.GetReachable() || len(reply.GetSegments()) != 1 {
		t.Fatalf("拓扑预览应可达且一段: %v %+v", err, reply)
	}
	if reply.GetSegments()[0].GetObjectId() != "E1" || reply.GetDistanceM() != 10 {
		t.Errorf("分段与距离不符: %+v", reply.GetSegments())
	}

	// 反向不可达：RPC 仍 OK 且 reachable=false。
	reverse, err := client.PreviewRoute(ctx, &rcsv1.PreviewRouteRequest{
		Context: editorCtx(), DraftId: "draft-r", DraftRevision: 2,
		Mode: rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY,
		From: &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N2"},
		To:   &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N1"},
	})
	if err != nil || reverse.GetReachable() {
		t.Fatalf("反向应不可达但仍 OK: %v %+v", err, reverse)
	}

	// 非法引用 → 400；未声明模式 → 400。
	if _, err := client.PreviewRoute(ctx, &rcsv1.PreviewRouteRequest{
		Context: editorCtx(), DraftId: "draft-r", DraftRevision: 2,
		Mode: rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY,
		From: &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N404"},
		To:   &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N2"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("非法节点引用应 INVALID_ARGUMENT，实际 %v", err)
	}
	if _, err := client.PreviewRoute(ctx, &rcsv1.PreviewRouteRequest{
		Context: editorCtx(), DraftId: "draft-r", DraftRevision: 2,
		From: &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N1"},
		To:   &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N2"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("未声明模式应 INVALID_ARGUMENT，实际 %v", err)
	}

	// 通行预览缺车型 → 待补条件（OK + reachable=false + 阻断问题）。
	needsVehicle, err := client.PreviewRoute(ctx, &rcsv1.PreviewRouteRequest{
		Context: editorCtx(), DraftId: "draft-r", DraftRevision: 2,
		Mode: rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE,
		From: &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N1"},
		To:   &rcsv1.MapNodeRef{MapId: "map-a", NodeId: "N2"},
	})
	if err != nil || needsVehicle.GetReachable() || len(needsVehicle.GetIssues()) == 0 {
		t.Errorf("缺车型应返回待补条件: %v %+v", err, needsVehicle)
	}
}

// previewImportStream 发送导入预览流并返回候选。
func previewImportStream(t *testing.T, client rcsv1.MapReleaseClient, draftID string,
	format rcsv1.ImportFormat, body []byte, sourceRef string) (*rcsv1.ImportPreview, error) {
	t.Helper()
	stream, err := client.PreviewImport(context.Background())
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&rcsv1.ImportUploadChunk{
		Content: &rcsv1.ImportUploadChunk_Header{Header: &rcsv1.ImportUploadHeader{
			Context: editorCtx(), DraftId: draftID, DraftRevision: 2,
			Format: format, SourceRef: sourceRef,
		}},
	}); err != nil {
		return nil, err
	}
	if err := stream.Send(&rcsv1.ImportUploadChunk{
		Content: &rcsv1.ImportUploadChunk_Data{Data: body},
	}); err != nil {
		return nil, err
	}
	return stream.CloseAndRecv()
}

// TestImportPreviewAndApply 验证导入预览签发候选、提交写入草稿，以及过期与修订冲突。
func TestImportPreviewAndApply(t *testing.T) {
	ctx := context.Background()
	client, _, testURL := startEditorService(t, 30*time.Minute)
	conn := pgxMustConn(t, testURL)
	createEditorDraft(t, client, "draft-im")
	applyDocs(t, client, "draft-im", "op-im", 1, editorDoc("map-a"))

	source := []byte(`{"id":"SIM-1","floor":1,"content":{"points":[{"id":"P1","x":0,"y":0},` +
		`{"id":"P2","x":4,"y":0}],"lines":[{"id":"L1","startPointId":"P1","endPointId":"P2"}]}}`)
	preview, err := previewImportStream(t, client, "draft-im",
		rcsv1.ImportFormat_IMPORT_FORMAT_SIMULATOR_GEOMETRY, source, "LAYOUT-REQ-1")
	if err != nil {
		t.Fatalf("导入预览失败: %v", err)
	}
	if preview.GetImportId() == "" || preview.GetExpiresAt() == nil || preview.GetSourceRef() != "LAYOUT-REQ-1" {
		t.Fatalf("候选缺少 importId/过期时间/来源: %+v", preview)
	}
	if len(preview.GetDocuments()) != 1 || len(preview.GetIdMappings()) != 3 {
		t.Errorf("候选文档与 ID 映射数量不符: %+v", preview)
	}
	if len(preview.GetPendingItems()) == 0 {
		t.Error("仿真器导入应列出待补项")
	}

	// 提交导入：复用批量事务写入，版本递增。
	view, err := client.ApplyImport(ctx, &rcsv1.ApplyImportRequest{
		Context: editorCtx(), OperationId: "op-apply-import", DraftId: "draft-im",
		ImportId: preview.GetImportId(), ExpectedDraftRevision: 2,
	})
	if err != nil || view.GetDraftRevision() != 3 {
		t.Fatalf("导入提交失败: %v %+v", err, view)
	}
	if len(view.GetDocumentIds()) != 2 {
		t.Errorf("导入后文档清单应含两个文档: %+v", view.GetDocumentIds())
	}

	// 重复提交（同 operationId 同参）返回原结果；过期后再次提交 → IMPORT_EXPIRED。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_map.import_previews SET expires_at = now() - interval '1 minute'`); err != nil {
		t.Fatalf("设置候选过期失败: %v", err)
	}
	_, err = client.ApplyImport(ctx, &rcsv1.ApplyImportRequest{
		Context: editorCtx(), OperationId: "op-apply-import", DraftId: "draft-im",
		ImportId: preview.GetImportId(), ExpectedDraftRevision: 2,
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "IMPORT_EXPIRED") {
		t.Fatalf("过期候选应 409 IMPORT_EXPIRED，实际 %v", err)
	}

	// 再次预览后用过旧修订提交 → IMPORT_REVISION_CONFLICT。
	preview2, err := previewImportStream(t, client, "draft-im",
		rcsv1.ImportFormat_IMPORT_FORMAT_SIMULATOR_GEOMETRY, source, "")
	if err != nil {
		t.Fatalf("重新预览失败: %v", err)
	}
	_, err = client.ApplyImport(ctx, &rcsv1.ApplyImportRequest{
		Context: editorCtx(), OperationId: "op-apply-stale", DraftId: "draft-im",
		ImportId: preview2.GetImportId(), ExpectedDraftRevision: 1,
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "IMPORT_REVISION_CONFLICT") {
		t.Fatalf("旧修订提交应 409，实际 %v", err)
	}

	// 首帧必须是 header。
	stream, err := client.PreviewImport(ctx)
	if err != nil {
		t.Fatalf("打开导入流失败: %v", err)
	}
	_ = stream.Send(&rcsv1.ImportUploadChunk{
		Content: &rcsv1.ImportUploadChunk_Data{Data: []byte("x")},
	})
	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.InvalidArgument {
		t.Errorf("缺 header 应 INVALID_ARGUMENT，实际 %v", err)
	}
}

// TestExportAndDiff 验证导出清单/摘要/回读与草稿差异（对象级 + 引用影响）。
func TestExportAndDiff(t *testing.T) {
	ctx := context.Background()
	client, store, _ := startEditorService(t, 30*time.Minute)
	createEditorDraft(t, client, "draft-x")
	applyDocs(t, client, "draft-x", "op-x", 1, editorDoc("map-a"), editorDoc("map-b"))

	// 导出：首帧 manifest，后续数据块拼出 bundle，摘要与清单一致。
	stream, err := client.ExportDraft(ctx, &rcsv1.ExportDraftRequest{
		Context: editorCtx(), DraftId: "draft-x", DraftRevision: 2,
	})
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	var manifest *rcsv1.DraftExportManifest
	var bundle []byte
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("导出流中断: %v", err)
		}
		if m := chunk.GetManifest(); m != nil {
			manifest = m
			continue
		}
		bundle = append(bundle, chunk.GetData().GetData()...)
	}
	if manifest == nil || len(manifest.GetArtifacts()) != 2 {
		t.Fatalf("导出清单不符: %+v", manifest)
	}
	if uint64(len(bundle)) != manifest.GetBundleSizeBytes() {
		t.Errorf("bundle 长度 %d 与清单 %d 不符", len(bundle), manifest.GetBundleSizeBytes())
	}
	sum := sha256Of(bundle)
	if hex.EncodeToString(sum) != hex.EncodeToString(manifest.GetBundleSha256()) {
		t.Error("bundle 摘要与清单不符")
	}
	if manifest.GetFormatVersion() != "v1" {
		t.Errorf("导出格式版本默认应为 v1，实际 %s", manifest.GetFormatVersion())
	}

	// 基线发布：直接冻结（不依赖核心），再修改草稿做差异。
	frozen, err := store.FreezeRelease(ctx, "draft-x", 2, "op-freeze", "operator", "", "v2")
	if err != nil {
		t.Fatalf("冻结发布失败: %v", err)
	}
	modified := editorDoc("map-a")
	modified.GetMapDocument().Nodes[0].NodeId = "N1-NEW"
	modified.GetMapDocument().Edges[0].FromNodeId = "N1-NEW"
	removed := &rcsv1.DraftDocumentChange{
		DocumentId: "map-b", Change: &rcsv1.DraftDocumentChange_Remove{Remove: &rcsv1.RemoveDraftDocument{}},
	}
	if _, err := client.ApplyDraftChanges(ctx, &rcsv1.ApplyDraftChangesRequest{
		Context: editorCtx(), OperationId: "op-diff", DraftId: "draft-x", ExpectedDraftRevision: 2,
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-a", Change: &rcsv1.DraftDocumentChange_PutDocument{PutDocument: modified},
		}, removed},
	}); err != nil {
		t.Fatalf("差异前修改草稿失败: %v", err)
	}
	diff, err := client.GetDraftDiff(ctx, &rcsv1.GetDraftDiffRequest{
		Context: editorCtx(), DraftId: "draft-x", DraftRevision: 3,
		BaseReleaseId: frozen.ReleaseId, PageSize: 100,
	})
	if err != nil {
		t.Fatalf("差异查询失败: %v", err)
	}
	if diff.GetBaseReleaseId() != frozen.ReleaseId {
		t.Errorf("差异基线回显不符: %+v", diff)
	}
	var addedNode, removedDoc bool
	for _, o := range diff.GetObjects() {
		switch {
		case o.GetKind() == rcsv1.MapObjectKind_MAP_OBJECT_KIND_NODE &&
			o.GetObjectId() == "N1-NEW" && o.GetChange() == rcsv1.DiffChange_DIFF_CHANGE_ADDED:
			addedNode = true
		case o.GetKind() == rcsv1.MapObjectKind_MAP_OBJECT_KIND_DOCUMENT &&
			o.GetObjectId() == "map-b" && o.GetChange() == rcsv1.DiffChange_DIFF_CHANGE_REMOVED:
			removedDoc = true
		}
	}
	if !addedNode || !removedDoc {
		t.Errorf("差异应含新增节点与删除文档: %+v", diff.GetObjects())
	}
	if len(diff.GetAffectedDomains()) == 0 {
		t.Error("差异应列出受影响域")
	}
	if diff.GetNextPageToken() != "" {
		t.Errorf("对象未超一页不应返回 nextPageToken: %s", diff.GetNextPageToken())
	}

	// 分页：pageSize=1 时返回游标，第二页拿到剩余对象。
	page1, err := client.GetDraftDiff(ctx, &rcsv1.GetDraftDiffRequest{
		Context: editorCtx(), DraftId: "draft-x", DraftRevision: 3,
		BaseReleaseId: frozen.ReleaseId, PageSize: 1,
	})
	if err != nil || len(page1.GetObjects()) != 1 || page1.GetNextPageToken() == "" {
		t.Fatalf("差异分页首页不符: %v %+v", err, page1)
	}
	if _, err := base64.RawURLEncoding.DecodeString(page1.GetNextPageToken()); err != nil {
		t.Errorf("pageToken 应为不透明游标: %v", err)
	}
	page2, err := client.GetDraftDiff(ctx, &rcsv1.GetDraftDiffRequest{
		Context: editorCtx(), DraftId: "draft-x", DraftRevision: 3,
		BaseReleaseId: frozen.ReleaseId, PageSize: 1, PageToken: page1.GetNextPageToken(),
	})
	if err != nil || len(page2.GetObjects()) != 1 ||
		page2.GetObjects()[0].GetObjectId() == page1.GetObjects()[0].GetObjectId() {
		t.Fatalf("差异分页次页不符: %v %+v", err, page2)
	}
}

// TestReleaseManifestAndListReleases 验证清单 formatVersion/versions 写入与发布列表分页。
func TestReleaseManifestAndListReleases(t *testing.T) {
	ctx := context.Background()
	client, store, testURL := startEditorService(t, 30*time.Minute)
	conn := pgxMustConn(t, testURL)
	createEditorDraft(t, client, "draft-l")
	applyDocs(t, client, "draft-l", "op-l", 1, editorDoc("map-a"))

	frozen, err := store.FreezeRelease(ctx, "draft-l", 2, "op-f1", "operator", "", "v2")
	if err != nil {
		t.Fatalf("冻结发布失败: %v", err)
	}
	// 清单制品：formatVersion=v2 且版本四项非空。
	var manifestJSON []byte
	if err := conn.QueryRow(ctx,
		`SELECT content FROM rcs_map.release_artifacts WHERE release_id=$1 AND artifact_id='manifest'`,
		frozen.ReleaseId).Scan(&manifestJSON); err != nil {
		t.Fatalf("读取清单制品失败: %v", err)
	}
	var manifest rcsv1.ReleaseManifest
	if err := protojson.Unmarshal(manifestJSON, &manifest); err != nil {
		t.Fatalf("清单解析失败: %v", err)
	}
	if manifest.GetFormatVersion() != "v2" {
		t.Errorf("清单 formatVersion 应为 v2，实际 %s", manifest.GetFormatVersion())
	}
	versions := manifest.GetVersions()
	if versions.GetReleaseId() != frozen.ReleaseId || versions.GetMapRevision() == "" ||
		versions.GetDomainRevision() == "" || versions.GetDeviceProfileRevision() == "" {
		t.Errorf("v2 清单版本四项必须非空: %+v", versions)
	}

	// 再冻结两次，形成三条发布记录（列表分页验证）。
	for i := 0; i < 2; i++ {
		if _, err := store.FreezeRelease(ctx, "draft-l", 2, "op-fx", "operator", "", "v1"); err != nil {
			t.Fatalf("追加冻结失败: %v", err)
		}
	}
	page1, err := client.ListReleases(ctx, &rcsv1.ListReleasesRequest{
		Context: editorCtx(), PageSize: 2,
	})
	if err != nil {
		t.Fatalf("发布列表失败: %v", err)
	}
	if len(page1.GetReleases()) != 2 || page1.GetNextPageToken() == "" || page1.GetTotalCount() != 3 {
		t.Fatalf("发布列表首页不符: %+v", page1)
	}
	if page1.GetReleases()[0].GetDraftId() != "draft-l" || page1.GetReleases()[0].GetDraftRevision() != 2 {
		t.Errorf("发布摘要应回溯草稿与修订: %+v", page1.GetReleases()[0])
	}
	page2, err := client.ListReleases(ctx, &rcsv1.ListReleasesRequest{
		Context: editorCtx(), PageSize: 2, PageToken: page1.GetNextPageToken(),
	})
	if err != nil || len(page2.GetReleases()) != 1 {
		t.Fatalf("发布列表次页不符: %v %+v", err, page2)
	}
	if page2.GetReleases()[0].GetActivationId() == page1.GetReleases()[0].GetActivationId() {
		t.Error("分页不应重复返回同一激活记录")
	}

	// state 过滤：本条实例没有核心客户端，状态未知，过滤后为空且 totalCount 不统计。
	filtered, err := client.ListReleases(ctx, &rcsv1.ListReleasesRequest{
		Context: editorCtx(), PageSize: 10, State: statePtr(rcsv1.ReleaseView_ACTIVE),
	})
	if err != nil || len(filtered.GetReleases()) != 0 || filtered.GetTotalCount() != 0 {
		t.Fatalf("状态过滤结果不符: %v %+v", err, filtered)
	}
}

// sha256Of 返回字节切片的 SHA-256。
func sha256Of(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// TestCreateDraftFromReleaseSnapshot 验证基于发布版本建草稿时回填完整文档快照（18 §5）：
// 文档清单与内容在修订 1 即可读、重复请求幂等、基线发布不存在时明确拒绝且不留空草稿。
func TestCreateDraftFromReleaseSnapshot(t *testing.T) {
	ctx := context.Background()
	client, store, _ := startEditorService(t, time.Hour)

	// 源草稿写两份地图文档并冻结为发布。
	createEditorDraft(t, client, "draft-src")
	applyDocs(t, client, "draft-src", "op-src", 1, editorDoc("map-a"), editorDoc("map-b"))
	frozen, err := store.FreezeRelease(ctx, "draft-src", 2, "op-freeze", "editor", "", "v2")
	if err != nil {
		t.Fatalf("冻结发布失败: %v", err)
	}

	view, err := client.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: editorCtx(), OperationId: "draft-copy", BaseReleaseId: ptrStr(frozen.ReleaseId),
	})
	if err != nil {
		t.Fatalf("基于发布建草稿失败: %v", err)
	}
	if view.GetBaseReleaseId() != frozen.ReleaseId || view.GetDraftRevision() != 1 {
		t.Fatalf("草稿基线或版本不符: %+v", view)
	}
	if len(view.GetDocumentIds()) != 2 ||
		view.GetDocumentIds()[0] != "map-a" || view.GetDocumentIds()[1] != "map-b" {
		t.Fatalf("草稿应回填发布文档清单，实际 %+v", view.GetDocumentIds())
	}

	// 基线文档在修订 1 可读，内容与发布一致。
	for _, docID := range view.GetDocumentIds() {
		doc, err := client.GetDraftDocument(ctx, &rcsv1.GetDraftDocumentRequest{
			Context: editorCtx(), DraftId: "draft-copy", DocumentId: docID,
		})
		if err != nil {
			t.Fatalf("读取基线文档 %s 失败: %v", docID, err)
		}
		if doc.GetDocumentId() != docID || doc.GetMapDocument().GetMapId() != docID {
			t.Fatalf("基线文档内容不符: %+v", doc)
		}
	}

	// 重复建草稿：幂等返回同一快照，不重复追加文档。
	again, err := client.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: editorCtx(), OperationId: "draft-copy", BaseReleaseId: ptrStr(frozen.ReleaseId),
	})
	if err != nil || again.GetDraftRevision() != 1 || len(again.GetDocumentIds()) != 2 {
		t.Fatalf("重复建草稿应幂等: view=%+v err=%v", again, err)
	}

	// 基线发布不存在：返回 RELEASE_NOT_FOUND，且不留下空草稿。
	if _, err := client.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: editorCtx(), OperationId: "draft-missing", BaseReleaseId: ptrStr("rel-missing"),
	}); status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), "RELEASE_NOT_FOUND") {
		t.Fatalf("不存在的基线发布应 RELEASE_NOT_FOUND: %v", err)
	}
	if _, err := client.GetDraft(ctx, &rcsv1.GetDraftRequest{
		Context: editorCtx(), DraftId: "draft-missing",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("回填失败不应留下空草稿: %v", err)
	}
}

// statePtr 构造 optional 发布状态指针。
func statePtr(state rcsv1.ReleaseView_State) *rcsv1.ReleaseView_State {
	return &state
}
