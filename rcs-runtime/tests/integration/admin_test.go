package integration

// D16 地图编辑界面与授权管理路由集成测试（真 PG + bufconn 互联 rcs-map/rcs-core）：
// 经 rcs-api 站点授权路由完成首次建图、保存文档（版本比较冲突 409）、校验定位、
// 发布受理与状态查询、回退、越权拒绝，以及刷新后从持久化文档恢复（08契约 §5）。

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"rcs.local/runtime/internal/api"
)

// startAdminGateway 启动真 core + 真 map（bufconn 互联）并挂载 rcs-api 管理路由。
func startAdminGateway(t *testing.T) *httptest.Server {
	t.Helper()
	_, _, coreRelease, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRelease, testURL, "site-a")
	cfg := api.Config{
		SiteID:      "site-a",
		WMSClientID: "wms-test",
		CoreAddr:    "unused",
		AdminTokens: map[string]string{"token-admin": "site-a", "token-other": "site-b"},
	}
	handler := api.NewAdminHandler(cfg, mapClient, nil, nil, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// adminReq 发送管理路由请求并返回响应。
func adminReq(t *testing.T, srv *httptest.Server, method, path, token string, body any) *http.Response {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("请求体编码失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// mapDoc 构造一个 MapDocument JSON（编辑器保存格式，D16）。
func mapDoc(mapID, floor string, nodes [][2]float64, edges [][2]string) map[string]any {
	doc := map[string]any{
		"mapId": mapID, "floorId": floor, "domainId": "dom-a", "frameId": "F" + floor,
		"nodes": []any{}, "edges": []any{},
		"conflictGroups": []any{}, "connections": []any{}, "externalStations": []any{},
	}
	for i, p := range nodes {
		doc["nodes"] = append(doc["nodes"].([]any), map[string]any{
			"nodeId": "N" + string(rune('1'+i)), "pose": map[string]any{"xM": p[0], "yM": p[1]},
		})
	}
	for i, e := range edges {
		doc["edges"] = append(doc["edges"].([]any), map[string]any{
			"edgeId": "E" + string(rune('1'+i)), "fromNodeId": e[0], "toNodeId": e[1],
			"roadClass": "MAIN", "conflictGroupIds": []any{},
		})
	}
	return doc
}

// TestAdminFirstMappingAndSave 首次建图 + 保存文档 + 版本冲突 409 + 刷新持久化。
func TestAdminFirstMappingAndSave(t *testing.T) {
	srv := startAdminGateway(t)

	// 首次建图：创建草稿。
	resp := adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts", "token-admin",
		map[string]any{"operationId": "draft-1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建草稿应 201，实际 %d", resp.StatusCode)
	}
	var draft struct {
		DraftId       string   `json:"draftId"`
		DraftRevision string   `json:"draftRevision"` // protojson 把 uint64 编码为字符串
		BaseReleaseId string   `json:"baseReleaseId"`
		DocumentIds   []string `json:"documentIds"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&draft); err != nil || draft.DraftId == "" {
		t.Fatalf("草稿响应解析失败: %v %+v", err, draft)
	}
	if draft.DraftRevision != "1" {
		t.Fatalf("新草稿版本应为 1，实际 %s", draft.DraftRevision)
	}

	// 保存文档（建图内容：两个节点一条主干边）。
	resp = adminReq(t, srv, "PUT",
		"/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/documents/map-1", "token-admin",
		map[string]any{
			"operationId": "put-1", "expectedDraftRevision": 1,
			"document": mapDoc("map-1", "1", [][2]float64{{100, 100}, {300, 100}}, [][2]string{{"N1", "N2"}}),
		})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存文档应 200，实际 %d", resp.StatusCode)
	}
	var saved struct {
		DraftRevision string `json:"draftRevision"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&saved)
	if saved.DraftRevision != "2" {
		t.Fatalf("保存后版本应 2，实际 %s", saved.DraftRevision)
	}

	// 保存冲突：用旧版本再保存 → 409 REVISION_CONFLICT。
	resp = adminReq(t, srv, "PUT",
		"/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/documents/map-1", "token-admin",
		map[string]any{
			"operationId": "put-2", "expectedDraftRevision": 1,
			"document": mapDoc("map-1", "1", [][2]float64{{100, 100}, {300, 100}}, [][2]string{{"N1", "N2"}}),
		})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("版本冲突应 409，实际 %d", resp.StatusCode)
	}
	var conflict struct {
		Code string `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&conflict)
	if !strings.Contains(conflict.Msg, "REVISION_CONFLICT") {
		t.Fatalf("冲突原因应含 REVISION_CONFLICT: %+v", conflict)
	}

	// 刷新持久化：重新加载草稿与文档（真 PG 持久化，刷新界面后仍显示）。
	resp = adminReq(t, srv, "GET", "/api/v1/sites/site-a/map-drafts/"+draft.DraftId, "token-admin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("刷新加载草稿应 200，实际 %d", resp.StatusCode)
	}
	var reloaded struct {
		DraftRevision string   `json:"draftRevision"`
		DocumentIds   []string `json:"documentIds"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&reloaded)
	if reloaded.DraftRevision != "2" || len(reloaded.DocumentIds) != 1 {
		t.Fatalf("刷新后版本与文档清单不符: %+v", reloaded)
	}
	resp = adminReq(t, srv, "GET",
		"/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/documents/map-1?revision=2", "token-admin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("刷新加载文档应 200，实际 %d", resp.StatusCode)
	}
	var docResp struct {
		DocumentId  string         `json:"documentId"`
		MapDocument map[string]any `json:"mapDocument"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&docResp)
	if docResp.DocumentId != "map-1" {
		t.Fatalf("刷新加载文档 ID 不符: %+v", docResp)
	}
	nodes, _ := docResp.MapDocument["nodes"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("刷新后节点数应为 2（持久化恢复）: %+v %+v", docResp.MapDocument, docResp)
	}
}

// TestAdminValidatePublishRollback 校验定位 + 发布受理与状态查询 + 回退。
func TestAdminValidatePublishRollback(t *testing.T) {
	srv := startAdminGatewayFor(t)

	// 建图并保存合法文档（两节点一主干边）。
	resp := adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts", "token-admin",
		map[string]any{"operationId": "draft-2"})
	var draft struct {
		DraftId       string `json:"draftId"`
		DraftRevision string `json:"draftRevision"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&draft)
	adminReq(t, srv, "PUT",
		"/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/documents/map-1", "token-admin",
		map[string]any{
			"operationId": "put-1", "expectedDraftRevision": 1,
			"document": mapDoc("map-1", "1", [][2]float64{{100, 100}, {300, 100}}, [][2]string{{"N1", "N2"}}),
		})

	// 校验定位：合法路网校验通过。
	resp = adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/validate",
		"token-admin", map[string]any{"draftRevision": 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合法文档校验应 200，实际 %d", resp.StatusCode)
	}
	var report struct {
		Passed bool `json:"passed"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&report)
	if !report.Passed {
		t.Fatalf("合法路网校验应通过")
	}

	// 坏文档（边端点引用不存在的节点）→ 校验未通过（422 + 定位问题）。
	badPut := adminReq(t, srv, "PUT",
		"/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/documents/map-bad", "token-admin",
		map[string]any{
			"operationId": "put-2", "expectedDraftRevision": 2,
			"document": mapDoc("map-bad", "1", [][2]float64{{100, 100}}, [][2]string{{"N1", "N9"}}),
		})
	if badPut.StatusCode != http.StatusOK {
		var eb bytes.Buffer
		_, _ = eb.ReadFrom(badPut.Body)
		t.Fatalf("保存坏文档应 200，实际 %d: %s", badPut.StatusCode, eb.String())
	}
	resp = adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/validate",
		"token-admin", map[string]any{"draftRevision": 3})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("坏文档校验应 422，实际 %d", resp.StatusCode)
	}
	var badReport struct {
		Passed bool `json:"passed"`
		Issues []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"issues"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&badReport)
	if badReport.Passed || len(badReport.Issues) == 0 {
		t.Fatalf("坏文档应返回定位问题: %+v", badReport)
	}

	// 删除坏文档恢复合法版本 4。
	adminReq(t, srv, "DELETE",
		"/api/v1/sites/site-a/map-drafts/"+draft.DraftId+"/documents/map-bad?operationId=del-1&expectedDraftRevision=3",
		"token-admin", nil)

	// 发布：受理 202，查询最终状态 ACTIVE。
	resp = adminReq(t, srv, "POST", "/api/v1/sites/site-a/releases", "token-admin",
		map[string]any{"operationId": "rel-1", "draftId": draft.DraftId, "draftRevision": 4})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("发布受理应 202，实际 %d", resp.StatusCode)
	}
	var released struct {
		ActivationId string `json:"activationId"`
		ReleaseId    string `json:"releaseId"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&released)
	if released.ActivationId == "" || released.ReleaseId == "" {
		t.Fatalf("发布响应缺少激活/发布标识: %+v", released)
	}
	resp = adminReq(t, srv, "GET", "/api/v1/sites/site-a/releases/"+released.ActivationId, "token-admin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("查询发布状态应 200，实际 %d", resp.StatusCode)
	}
	var statusView struct {
		State            string `json:"state"`
		ActiveActivation string `json:"activeActivationId"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&statusView)
	if statusView.State != "ACTIVE" || statusView.ActiveActivation != released.ActivationId {
		t.Fatalf("发布应生效: %+v", statusView)
	}

	// 回退：引用已发布 releaseId，重新受理并生效。
	resp = adminReq(t, srv, "POST", "/api/v1/sites/site-a/releases", "token-admin",
		map[string]any{"operationId": "rel-2", "rollbackReleaseId": released.ReleaseId})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("回退受理应 202，实际 %d", resp.StatusCode)
	}
	var rolled struct {
		ActivationId string `json:"activationId"`
		ReleaseId    string `json:"releaseId"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&rolled)
	if rolled.ReleaseId != released.ReleaseId {
		t.Fatalf("回退应保持原 releaseId: %+v", rolled)
	}
	resp = adminReq(t, srv, "GET", "/api/v1/sites/site-a/releases/"+rolled.ActivationId, "token-admin", nil)
	var rolledView struct {
		State string `json:"state"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&rolledView)
	if rolledView.State != "ACTIVE" {
		t.Fatalf("回退后应生效: %+v", rolledView)
	}
}

// startAdminGatewayFor 复用互联启动（独立站点实例，避免跨测试共享）。
func startAdminGatewayFor(t *testing.T) *httptest.Server {
	t.Helper()
	_, _, coreRelease, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRelease, testURL, "site-a")
	cfg := api.Config{
		SiteID:      "site-a",
		WMSClientID: "wms-test",
		CoreAddr:    "unused",
		AdminTokens: map[string]string{"token-admin": "site-a", "token-other": "site-b"},
	}
	handler := api.NewAdminHandler(cfg, mapClient, nil, nil, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// TestAdminAuthorizationAndUI 越权拒绝（无令牌/未登记令牌/令牌站点不符/路径站点不符）
// 与地图编辑器静态界面可访问。
func TestAdminAuthorizationAndUI(t *testing.T) {
	srv := startAdminGatewayFor(t)

	// 无令牌 → 401。
	if resp := adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts", "", map[string]any{"operationId": "x"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，实际 %d", resp.StatusCode)
	}
	// 未登记令牌 → 401。
	if resp := adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts", "token-unknown",
		map[string]any{"operationId": "x"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登记令牌应 401，实际 %d", resp.StatusCode)
	}
	// 令牌站点与路径站点不符 → 403。
	if resp := adminReq(t, srv, "POST", "/api/v1/sites/site-a/map-drafts", "token-other",
		map[string]any{"operationId": "x"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("令牌站点不符应 403，实际 %d", resp.StatusCode)
	}
	// 路径站点与网关站点不符 → 403（跨站点探测拒绝）。
	if resp := adminReq(t, srv, "GET", "/api/v1/sites/site-b/map-drafts/x", "token-admin", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("路径站点不符应 403，实际 %d", resp.StatusCode)
	}

	// 地图编辑器静态界面可访问（前端单页）。
	resp := adminReq(t, srv, "GET", "/ui/", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("地图编辑器应 200，实际 %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	if !strings.Contains(buf.String(), "RCS 地图编辑器") {
		t.Fatalf("界面应包含地图编辑器标题")
	}
}

// TestQ12EditorZeroCapacityAndSafeText 地图编辑器零容量保持与安全 DOM 文本（Q12）：
// 页面脚本保留显式 0 容量（不再用 || 1 覆盖），下拉选项统一文本转义。
func TestQ12EditorZeroCapacityAndSafeText(t *testing.T) {
	srv := startAdminGatewayFor(t)
	resp := adminReq(t, srv, "GET", "/ui/", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("地图编辑器应 200，实际 %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	html := buf.String()

	// 收集与读取两侧都保留显式 0（numOr 缺省仅 undefined/null/空串）。
	if !strings.Contains(html, "numOr(nodes[id].waitingCapacity, 1)") {
		t.Errorf("collectDocument 缺少零容量保持：waitingCapacity 应经 numOr 保留 0")
	}
	if !strings.Contains(html, "numOr(n.waitingCapacity, 1)") {
		t.Errorf("applyDocument 缺少零容量保持：读取持久化文档应保留 0")
	}
	if !strings.Contains(html, "numOr(g.capacity, 1)") {
		t.Errorf("冲突组容量缺少零容量保持")
	}
	// 旧 bug：|| 1 把显式 0 改成一，必须消除。
	if strings.Contains(html, "waitingCapacity || 1") || strings.Contains(html, "capacity || 1") ||
		strings.Contains(html, "g.capacity || 1") {
		t.Errorf("页面仍存在 || 1 覆盖显式 0 的旧逻辑")
	}
	// 安全 DOM 文本：下拉选项统一 txt 转义。
	if !strings.Contains(html, "\"<option>\" + txt(n) + \"</option>\"") {
		t.Errorf("路网点下拉选项未使用 txt 安全转义")
	}
	if !strings.Contains(html, "function txt(s)") {
		t.Errorf("页面缺少 txt 安全文本转义函数")
	}
}
