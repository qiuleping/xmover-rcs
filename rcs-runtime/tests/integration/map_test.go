// D08 地图草稿与布局接收集成测试：真 PostgreSQL 验证布局接收的 200/400/409/500
// 与 code/msg 信封，覆盖重复（幂等）、坏路网、局部成功、内容冲突，整组写入且仅生成草稿；
// 以及草稿修订比较更新（乐观锁版本冲突返回 409 语义）。布局样例由 fixture 驱动。
package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
)

// startMapEnv 建临时库、应用迁移并启动 rcs-map 存储与 HTTP handler，
// 返回存储、handler 与测试库连接串。
func startMapEnv(t *testing.T) (*maps.Store, http.Handler, string) {
	t.Helper()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := maps.NewStore(context.Background(), testURL)
	if err != nil {
		t.Fatalf("创建地图存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	handler := maps.NewHandler(maps.NewLayoutReceiver(store), slog.New(slog.NewTextHandler(io.Discard, nil)), "")
	return store, handler, testURL
}

// startMapService 启动 rcs-map 的 MapRelease gRPC 服务（bufconn）。
func startMapService(t *testing.T, store *maps.Store, siteID string) rcsv1.MapReleaseClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterMapReleaseServer(gs, maps.NewService(store, siteID, nil, ""))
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
	return rcsv1.NewMapReleaseClient(conn)
}

// layoutFixture 读取布局生成请求样例（api/testdata/v213/layout_generate_req.json）。
func layoutFixture(t *testing.T) map[string]any {
	t.Helper()
	root := migrateRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "api", "testdata", "v213", "layout_generate_req.json"))
	if err != nil {
		t.Fatalf("读取布局样例失败: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("解析布局样例失败: %v", err)
	}
	return payload
}

// fillRoadNetwork 为布局载荷注入有效路网（points 与 lines）。
func fillRoadNetwork(payload map[string]any) map[string]any {
	mapsArr := payload["maps"].([]any)
	m := mapsArr[0].(map[string]any)
	content := m["content"].(map[string]any)
	content["points"] = []any{
		map[string]any{"id": "100001", "x": 1.2, "y": 3.4, "z": 0.0},
		map[string]any{"id": "100003", "x": 5.6, "y": 3.4, "z": 0.0},
	}
	content["lines"] = []any{
		map[string]any{"id": "100001_100003", "startPointId": "100001", "endPointId": "100003"},
	}
	return payload
}

// postLayout 发送布局接收请求并返回状态码与信封。
func postLayout(t *testing.T, handler http.Handler, payload any) (int, map[string]any) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	raw, _ := json.Marshal(payload)
	resp, err := http.Post(server.URL+"/api/v1/warehouse/layouts/generate", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("发送布局请求失败: %v", err)
	}
	defer resp.Body.Close()
	var envelope map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&envelope)
	return resp.StatusCode, envelope
}

// TestLayoutFromFixture 验证布局样例由 fixture 驱动：样例原样（路网点为空）返回 400 坏路网；
// 注入有效路网后 200，requestId/mapGroupId/原 hash 原样保存，整组写入草稿且不发布。
func TestLayoutFromFixture(t *testing.T) {
	ctx := context.Background()
	_, handler, testURL := startMapEnv(t)
	conn := pgxMustConn(t, testURL)

	// 样例原样（路网点为空）→ 坏路网 400。
	statusCode, envelope := postLayout(t, handler, layoutFixture(t))
	if statusCode != http.StatusBadRequest {
		t.Errorf("坏路网样例应 400，实际 %d", statusCode)
	}
	if envelope["code"] != float64(-1) || envelope["msg"] == "" {
		t.Errorf("400 信封不符: %+v", envelope)
	}

	// 注入有效路网 → 200 code=0。
	fixture := fillRoadNetwork(layoutFixture(t))
	statusCode, envelope = postLayout(t, handler, fixture)
	if statusCode != http.StatusOK || envelope["code"] != float64(0) {
		t.Fatalf("有效布局应 200 code=0，实际 %d %+v", statusCode, envelope)
	}
	// 信封仅 code/msg 两字段。
	if len(envelope) != 2 {
		t.Errorf("响应信封应只有 code/msg，实际 %+v", envelope)
	}

	// requestId/mapGroupId/原 hash 原样保存（hash 不重算）。
	var reqID, groupID, hash string
	_ = conn.QueryRow(ctx,
		`SELECT request_id, map_group_id, group_hash FROM rcs_map.layout_receipts
		 WHERE map_group_id=$1`, fixture["mapGroupId"]).Scan(&reqID, &groupID, &hash)
	if reqID != fixture["requestId"] || groupID != fixture["mapGroupId"] || hash != fixture["hash"] {
		t.Errorf("收据未原样保存: req=%s(%s) group=%s(%s) hash=%s(%s)",
			reqID, fixture["requestId"], groupID, fixture["mapGroupId"], hash, fixture["hash"])
	}

	// 整组写入草稿：map_drafts 1 条、draft_documents 1 张地图、内容含注入的路网点。
	var draftCount, docCount int
	_ = conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_map.map_drafts WHERE draft_id=$1`, fixture["mapGroupId"]).Scan(&draftCount)
	_ = conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_map.draft_documents WHERE draft_id=$1`, fixture["mapGroupId"]).Scan(&docCount)
	if draftCount != 1 || docCount != 1 {
		t.Errorf("草稿整组写入不符: 草稿=%d 文档=%d", draftCount, docCount)
	}
	var content []byte
	_ = conn.QueryRow(ctx,
		`SELECT content FROM rcs_map.draft_documents WHERE draft_id=$1 AND document_id='map'`,
		fixture["mapGroupId"]).Scan(&content)
	if !strings.Contains(string(content), `"100001"`) {
		t.Error("草稿文档未包含注入的路网点（整组原样保存失败）")
	}

	// 接收仅生成草稿：releases 表无记录。
	var releaseCount int
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM rcs_map.releases`).Scan(&releaseCount)
	if releaseCount != 0 {
		t.Errorf("布局接收不应产生发布制品: releases=%d", releaseCount)
	}

	// 校验 store 引用避免编译告警（store 供 gRPC 测试复用）。
}

// TestLayoutIdempotentReplay 验证同一 requestId+mapGroupId+hash 重复推送按成功处理。
func TestLayoutIdempotentReplay(t *testing.T) {
	ctx := context.Background()
	_, handler, testURL := startMapEnv(t)
	conn := pgxMustConn(t, testURL)

	fixture := fillRoadNetwork(layoutFixture(t))
	for i := 0; i < 2; i++ {
		statusCode, envelope := postLayout(t, handler, fixture)
		if statusCode != http.StatusOK || envelope["code"] != float64(0) {
			t.Fatalf("第 %d 次推送应 200 code=0，实际 %d %+v", i+1, statusCode, envelope)
		}
	}
	// 幂等重推不重复写草稿。
	var draftCount int
	_ = conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_map.map_drafts WHERE draft_id=$1`, fixture["mapGroupId"]).Scan(&draftCount)
	if draftCount != 1 {
		t.Errorf("幂等重推后草稿数 %d，期望 1", draftCount)
	}
}

// TestLayoutConflict 验证同一 mapGroupId 内容冲突（hash 不同）返回 409。
func TestLayoutConflict(t *testing.T) {
	_, handler, _ := startMapEnv(t)
	first := fillRoadNetwork(layoutFixture(t))
	if _, envelope := postLayout(t, handler, first); envelope["code"] != float64(0) {
		t.Fatalf("首次推送应成功: %+v", envelope)
	}
	// 修改内容并改 hash：同一 mapGroupId 内容冲突。
	conflict := fillRoadNetwork(layoutFixture(t))
	conflict["hash"] = "conflict-hash-different"
	statusCode, envelope := postLayout(t, handler, conflict)
	if statusCode != http.StatusConflict {
		t.Errorf("内容冲突应 409，实际 %d", statusCode)
	}
	if envelope["code"] != float64(-1) {
		t.Errorf("409 信封 code 应 -1: %+v", envelope)
	}
}

// TestLayoutPartialSuccessAndMissingMaps 验证局部成功不接收、缺少地图不接收。
func TestLayoutPartialSuccessAndMissingMaps(t *testing.T) {
	_, handler, _ := startMapEnv(t)

	// PARTIAL_SUCCESS 不能当成整组可用。
	partial := fillRoadNetwork(layoutFixture(t))
	partial["status"] = map[string]any{"type": "PARTIAL_SUCCESS", "code": 1, "message": "部分区域失败"}
	statusCode, envelope := postLayout(t, handler, partial)
	if statusCode != http.StatusBadRequest || envelope["code"] != float64(-1) {
		t.Errorf("局部成功应 400 code=-1，实际 %d %+v", statusCode, envelope)
	}

	// 缺少 maps 不接收。
	noMaps := fillRoadNetwork(layoutFixture(t))
	delete(noMaps, "maps")
	statusCode, envelope = postLayout(t, handler, noMaps)
	if statusCode != http.StatusBadRequest || envelope["code"] != float64(-1) {
		t.Errorf("缺少地图应 400 code=-1，实际 %d %+v", statusCode, envelope)
	}
}

// TestLayoutMalformed 验证非法 JSON 返回 400。
func TestLayoutMalformed(t *testing.T) {
	_, handler, _ := startMapEnv(t)
	server := httptest.NewServer(handler)
	defer server.Close()
	resp, err := http.Post(server.URL+"/api/v1/warehouse/layouts/generate", "application/json", strings.NewReader(`not-json`))
	if err != nil {
		t.Fatalf("发送请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("非法 JSON 应 400，实际 %d", resp.StatusCode)
	}
}

// TestDraftRevisionCompareUpdate 验证草稿修订比较更新：版本不匹配冲突，匹配递增并应用变更。
func TestDraftRevisionCompareUpdate(t *testing.T) {
	ctx := context.Background()
	store, _, _ := startMapEnv(t)
	client := startMapService(t, store, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"}

	// 创建草稿（operationId 幂等）。
	created, err := client.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: reqCtx, OperationId: "draft-a",
	})
	if err != nil || created.GetDraftRevision() != 1 {
		t.Fatalf("创建草稿失败: %v %v", err, created)
	}
	replayed, err := client.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: reqCtx, OperationId: "draft-a",
	})
	if err != nil || replayed.GetDraftId() != "draft-a" {
		t.Fatalf("重复创建应按 operationId 幂等: %v %v", err, replayed)
	}

	// 版本 1 → put 文档 → 版本 2。
	doc := &rcsv1.DraftDocument{
		DocumentId: "map-1",
		Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{MapId: "map-1"}},
	}
	updated, err := client.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, OperationId: "op-1", DraftId: "draft-a",
		ExpectedDraftRevision: 1,
		Change:                &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: doc},
	})
	if err != nil || updated.GetDraftRevision() != 2 {
		t.Fatalf("更新文档失败: %v %v", err, updated)
	}

	// 旧版本号（期望 1，当前 2）→ 版本冲突（409 语义）。
	_, err = client.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, OperationId: "op-2", DraftId: "draft-a",
		ExpectedDraftRevision: 1,
		Change:                &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: doc},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("旧版本更新应 FailedPrecondition，实际 %v", err)
	}

	// 版本 2 → remove 文档 → 版本 3 且清单为空。
	removed, err := client.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, OperationId: "op-3", DraftId: "draft-a",
		ExpectedDraftRevision: 2,
		Change:                &rcsv1.UpdateDraftDocumentRequest_RemoveDocumentId{RemoveDocumentId: "map-1"},
	})
	if err != nil || removed.GetDraftRevision() != 3 || len(removed.GetDocumentIds()) != 0 {
		t.Fatalf("删除文档失败: %v %v", err, removed)
	}

	// 跨站点访问拒绝。
	_, err = client.GetDraft(ctx, &rcsv1.GetDraftRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-b"}, DraftId: "draft-a",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("跨站点访问应 PermissionDenied，实际 %v", err)
	}
}
