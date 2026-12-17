package maps

// 地图编辑器服务端纯逻辑单元测试（不依赖数据库）：
// 文档 schema 机械判定、两段式读取、未知字段定位、校验报告定位、导入解析与路线试算。
// 需要真 PostgreSQL 的用例在 tests/integration/mapeditor_test.go（无数据库时跳过）。

import (
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// v2DocContent 构造声明 v2 的草稿文档内容（protojson）。
func v2DocContent(t *testing.T, docID string) []byte {
	t.Helper()
	raw, err := protojson.Marshal(&rcsv1.DraftDocument{
		DocumentId: docID,
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: docID, SchemaVersion: "v2",
			Nodes: []*rcsv1.MapNode{{
				NodeId: "N1", Pose: &rcsv1.Pose{XM: 0, YM: 0},
				Purpose: rcsv1.MapNode_NODE_PURPOSE_STATION,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("编码 v2 文档失败: %v", err)
	}
	return raw
}

// TestMapDocumentSchemaVersionMechanical 验证 R14/U7 的机械判定：
// 声明 v2 或出现任一新增字段即为 v2，其余为 v1。
func TestMapDocumentSchemaVersionMechanical(t *testing.T) {
	cases := []struct {
		name string
		md   *rcsv1.MapDocument
		want string
	}{
		{"空文档", &rcsv1.MapDocument{}, "v1"},
		{"显式 v2", &rcsv1.MapDocument{SchemaVersion: "v2"}, "v2"},
		{"节点用途", &rcsv1.MapDocument{Nodes: []*rcsv1.MapNode{{
			NodeId: "N1", Purpose: rcsv1.MapNode_NODE_PURPOSE_WAITING,
		}}}, "v2"},
		{"允许车头方向", &rcsv1.MapDocument{Nodes: []*rcsv1.MapNode{{
			NodeId: "N1", AllowedHeadingRad: []float64{0},
		}}}, "v2"},
		{"边几何", &rcsv1.MapDocument{Edges: []*rcsv1.MapEdge{{
			EdgeId: "E1", GeometryPoints: []*rcsv1.MapPoint{{XM: 0, YM: 0}},
		}}}, "v2"},
		{"边限速", &rcsv1.MapDocument{Edges: []*rcsv1.MapEdge{{
			EdgeId: "E1", SpeedLimitMps: proto.Float64(0.8),
		}}}, "v2"},
		{"连接容量", &rcsv1.MapDocument{Connections: []*rcsv1.MapConnection{{
			ConnectionId: "C1", Capacity: proto.Uint32(0),
		}}}, "v2"},
		{"区域", &rcsv1.MapDocument{Regions: []*rcsv1.MapRegion{{RegionId: "R1"}}}, "v2"},
		{"场景", &rcsv1.MapDocument{Scenes: []*rcsv1.MapScene{{SceneId: "S1"}}}, "v2"},
		{"仅 v1 字段", &rcsv1.MapDocument{
			MapId: "M1", Nodes: []*rcsv1.MapNode{{NodeId: "N1"}},
			Edges: []*rcsv1.MapEdge{{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N1", MaxLoadKg: proto.Float64(10)}},
		}, "v1"},
	}
	for _, c := range cases {
		if got := mapDocumentSchemaVersion(c.md); got != c.want {
			t.Errorf("%s: schema 版本 %s，期望 %s", c.name, got, c.want)
		}
	}
}

// TestDecodeStoredDocumentTwoPhase 验证两段式读取：
// 严格成功→CURRENT；含未知字段→READ_ONLY；损坏→错误；裸地图文档与布局报文兼容为 CURRENT。
func TestDecodeStoredDocumentTwoPhase(t *testing.T) {
	current := v2DocContent(t, "map-1")
	doc, compat, err := decodeStoredDocument(current, "map-1")
	if err != nil || compat != rcsv1.DraftDocument_COMPATIBILITY_CURRENT || doc.GetMapDocument() == nil {
		t.Fatalf("严格解析应得 CURRENT: %v %v", compat, err)
	}

	// 未知字段：模拟新版本编辑器写入的字段，旧服务端只读容错。
	unknown := []byte(`{"documentId":"map-1","mapDocument":{"mapId":"map-1"},"futureField":1}`)
	_, compat, err = decodeStoredDocument(unknown, "map-1")
	if err != nil || compat != rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
		t.Fatalf("含未知字段应标 READ_ONLY: %v %v", compat, err)
	}

	// 结构性损坏：两段式都失败 → 返回错误（不得伪装 CURRENT）。
	if _, _, err := decodeStoredDocument([]byte(`{"documentId":`), "map-1"); err == nil {
		t.Fatal("损坏文档应返回解析错误")
	}

	// 裸地图文档（早期编辑器）按 v1 兼容读取。
	bare := []byte(`{"mapId":"map-1","nodes":[{"nodeId":"N1"}]}`)
	doc, compat, err = decodeStoredDocument(bare, "map-1")
	if err != nil || compat != rcsv1.DraftDocument_COMPATIBILITY_CURRENT ||
		doc.GetMapDocument().GetMapId() != "map-1" {
		t.Fatalf("裸地图文档兼容失败: %v %v", compat, err)
	}

	// 布局接收原始报文兼容为地图文档。
	layout := []byte(`{"id":"LG-1","floor":1,"content":{"points":[{"id":"P1","x":1,"y":2}],` +
		`"lines":[{"id":"L1","startPointId":"P1","endPointId":"P1"}]}}`)
	doc, compat, err = decodeStoredDocument(layout, "LG-1")
	if err != nil || compat != rcsv1.DraftDocument_COMPATIBILITY_CURRENT ||
		len(doc.GetMapDocument().GetNodes()) != 1 {
		t.Fatalf("布局报文兼容失败: %v %v", compat, err)
	}
}

// TestUnknownFieldPathsLocatesNested 验证未知字段递归定位包含嵌套路径。
func TestUnknownFieldPathsLocatesNested(t *testing.T) {
	doc := &rcsv1.DraftDocument{}
	// 字段号 2047 的变长整数（tag 0xF8 0x7F），模拟新版本编辑器写入的未知字段。
	doc.ProtoReflect().SetUnknown(protoreflect.RawFields([]byte{0xF8, 0x7F, 0x01}))
	req := &rcsv1.ApplyDraftChangesRequest{
		Changes: []*rcsv1.DraftDocumentChange{{
			DocumentId: "map-1",
			Change:     &rcsv1.DraftDocumentChange_PutDocument{PutDocument: doc},
		}},
	}
	paths := unknownFieldPaths(req)
	if len(paths) == 0 {
		t.Fatal("应检出嵌套未知字段")
	}
	if !strings.Contains(paths[0], "changes") || !strings.Contains(paths[0], "putDocument") {
		t.Errorf("未知字段路径应定位到 changes[].putDocument，实际 %v", paths)
	}
}

// TestValidateSnapshotLocatesIssues 验证校验报告带 severity/documentId/objectId/fieldPath，
// 且只读文档阻断发布、跨文档场景声明冲突被检出。
func TestValidateSnapshotLocatesIssues(t *testing.T) {
	badDoc := &rcsv1.DraftDocument{
		DocumentId: "map-bad",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId:  "map-bad",
			Nodes:  []*rcsv1.MapNode{{NodeId: "N1", Pose: &rcsv1.Pose{XM: 0, YM: 0}}},
			Edges:  []*rcsv1.MapEdge{{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N9"}},
			Scenes: []*rcsv1.MapScene{{SceneId: "INBOUND", MapIds: []string{"map-bad"}}},
		}},
	}
	rawBad, err := protojson.Marshal(badDoc)
	if err != nil {
		t.Fatalf("编码文档失败: %v", err)
	}
	otherDoc := &rcsv1.DraftDocument{
		DocumentId: "map-other",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId:  "map-other",
			Nodes:  []*rcsv1.MapNode{{NodeId: "N2", Pose: &rcsv1.Pose{XM: 1, YM: 1}}},
			Scenes: []*rcsv1.MapScene{{SceneId: "INBOUND", MapIds: []string{"map-other", "map-bad"}}},
		}},
	}
	rawOther, _ := protojson.Marshal(otherDoc)
	snap := &DraftSnapshot{
		DraftID: "draft-1", Revision: 2,
		Documents: []DraftDocSnapshot{
			{DocumentID: "map-bad", Content: rawBad, SchemaVersion: "v1"},
			{DocumentID: "map-other", Content: rawOther, SchemaVersion: "v1"},
			{DocumentID: "map-readonly",
				Content:       []byte(`{"documentId":"map-readonly","mapDocument":{"mapId":"map-readonly"},"futureField":1}`),
				SchemaVersion: "v2", Compatibility: rcsv1.DraftDocument_COMPATIBILITY_CURRENT},
		},
	}
	report := validateSnapshot(snap)
	if report.GetPassed() {
		t.Fatal("含端点缺失与只读文档的草稿不应通过校验")
	}
	var sawEdge, sawReadOnly, sawScene bool
	for _, is := range report.GetIssues() {
		switch is.GetCode() {
		case "EDGE_NODE_MISSING":
			sawEdge = is.GetDocumentId() == "map-bad" && is.GetObjectId() == "E1" &&
				strings.Contains(is.GetFieldPath(), "toNodeId") && is.GetSeverity() == rcsv1.Issue_SEVERITY_BLOCKING
		case "DOCUMENT_READ_ONLY":
			sawReadOnly = is.GetDocumentId() == "map-readonly"
		case "SCENE_DECLARATION_CONFLICT":
			sawScene = true
		}
	}
	if !sawEdge || !sawReadOnly || !sawScene {
		t.Errorf("校验定位不全: edge=%v readonly=%v scene=%v issues=%v",
			sawEdge, sawReadOnly, sawScene, report.GetIssues())
	}
	if report.GetCompilerVersion() != compilerVersion || report.GetValidatedAt() == nil {
		t.Errorf("校验报告缺少编译器版本或校验时间: %v", report)
	}
}

// TestParseImports 验证三类导入映射：仿真器几何、编辑器导出、RCS 配置包。
func TestParseImports(t *testing.T) {
	sim := []byte(`{"id":"SIM-1","floor":2,"content":{` +
		`"points":[{"id":"P1","x":0,"y":0},{"id":"P2","x":3,"y":0}],` +
		`"lines":[{"id":"L1","startPointId":"P1","endPointId":"P2","bidirectional":true}],` +
		`"storageLocations":[{"id":"ST-1","pointId":"P1"}]}}`)
	cands, _, pending, err := parseImport(rcsv1.ImportFormat_IMPORT_FORMAT_SIMULATOR_GEOMETRY, sim)
	if err != nil || len(cands) != 1 {
		t.Fatalf("仿真器几何解析失败: %v %v", err, cands)
	}
	md := cands[0].Doc.GetMapDocument()
	if len(md.GetNodes()) != 2 || len(md.GetEdges()) != 2 {
		t.Errorf("仿真器几何映射不符: 节点 %d 边 %d（双向线应生成两条有向边）",
			len(md.GetNodes()), len(md.GetEdges()))
	}
	if len(md.GetExternalStations()) != 1 || len(pending) == 0 || len(cands[0].Unmapped) == 0 {
		t.Errorf("仿真器导入应保留库位映射、待补项与未映射字段")
	}

	editor := []byte(`{"mapId":"EDIT-1","points":[{"id":"P1","x":0,"y":0},{"id":"P2","x":5,"y":0}],` +
		`"lines":[{"id":"L1","start_id":"P1","end_id":"P2","roadClass":"MAIN",` +
		`"control":[{"x":0,"y":0},{"x":1,"y":0},{"x":4,"y":0},{"x":5,"y":0}]}]}`)
	cands, _, _, err = parseImport(rcsv1.ImportFormat_IMPORT_FORMAT_MAP_EDITOR_EXPORT, editor)
	if err != nil || len(cands) != 1 {
		t.Fatalf("编辑器导出解析失败: %v %v", err, cands)
	}
	if pts := cands[0].Doc.GetMapDocument().GetEdges()[0].GetGeometryPoints(); len(pts) != 4 {
		t.Errorf("编辑器导出应保留 4 点控制点，实际 %d", len(pts))
	}

	pkg := []byte(`{"documents":[{"documentId":"PKG-1","mapDocument":{"mapId":"PKG-1",` +
		`"nodes":[{"nodeId":"N1"},{"nodeId":"N2"}],"edges":[{"edgeId":"E1","fromNodeId":"N1","toNodeId":"N2"}]}}]}`)
	cands, _, _, err = parseImport(rcsv1.ImportFormat_IMPORT_FORMAT_RCS_MAP_PACKAGE, pkg)
	if err != nil || len(cands) != 1 || cands[0].DocumentID != "PKG-1" {
		t.Fatalf("配置包解析失败: %v %v", err, cands)
	}

	// 未知格式与缺字段必须报错而不是静默生成空候选。
	if _, _, _, err := parseImport(rcsv1.ImportFormat_IMPORT_FORMAT_UNSPECIFIED, pkg); err == nil {
		t.Error("未声明格式应报错")
	}
}

// TestRouteGraphTopologyAndTraversable 验证路线试算：拓扑可达、车型排除与不可达结果。
func TestRouteGraphTopologyAndTraversable(t *testing.T) {
	md := &rcsv1.MapDocument{
		MapId: "M1",
		Nodes: []*rcsv1.MapNode{
			{NodeId: "A", Pose: &rcsv1.Pose{XM: 0, YM: 0}},
			{NodeId: "B", Pose: &rcsv1.Pose{XM: 10, YM: 0}},
			{NodeId: "C", Pose: &rcsv1.Pose{XM: 20, YM: 0}},
		},
		Edges: []*rcsv1.MapEdge{
			{EdgeId: "E1", FromNodeId: "A", ToNodeId: "B", LengthM: 10, RoadClass: rcsv1.MapEdge_MAIN,
				AllowedVehicleTypes: []string{"FRONT-FORK"}},
			{EdgeId: "E2", FromNodeId: "B", ToNodeId: "C", LengthM: 10, RoadClass: rcsv1.MapEdge_MAIN},
		},
	}
	docs := map[string]*rcsv1.MapDocument{"M1": md}

	reply := &rcsv1.PreviewRouteReply{}
	g := buildRouteGraph(docs, rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil, reply)
	arcs, ok := shortestPath(g, "M1/A", "M1/C")
	if !ok || len(arcs) != 2 {
		t.Fatalf("拓扑最短路应经 E1/E2，实际 ok=%v arcs=%d", ok, len(arcs))
	}
	if _, ok := shortestPath(g, "M1/C", "M1/A"); ok {
		t.Error("有向边不应支持反向通行")
	}

	// 通行预览：车型被排除后应不可达，并留下排除原因。
	reply = &rcsv1.PreviewRouteReply{}
	g = buildRouteGraph(docs, rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, "SIDE-FORK", nil, reply)
	if _, ok := shortestPath(g, "M1/A", "M1/C"); ok {
		t.Error("车型不在允许列表时不应可达")
	}
	if len(reply.GetIssues()) == 0 {
		t.Error("车型排除应留下问题项")
	}
}

// TestRegionAndEdgeSpeedPrecedence 验证 R8 限速优先级：显式边限速优先于区域与 roadClass。
func TestRegionAndEdgeSpeedPrecedence(t *testing.T) {
	md := &rcsv1.MapDocument{
		MapId: "M1",
		Regions: []*rcsv1.MapRegion{{
			RegionId: "R1", Kind: rcsv1.MapRegion_REGION_KIND_SPEED_LIMIT,
			SpeedLimitMps: proto.Float64(0.5),
			Polygon:       []*rcsv1.MapPoint{{XM: -1, YM: -1}, {XM: 11, YM: -1}, {XM: 11, YM: 1}, {XM: -1, YM: 1}},
		}},
	}
	docs := map[string]*rcsv1.MapDocument{"M1": md}
	from := &routeNode{mapID: "M1", x: 0, y: 0, hasPose: true}
	to := &routeNode{mapID: "M1", x: 10, y: 0, hasPose: true}
	edge := &rcsv1.MapEdge{EdgeId: "E1", RoadClass: rcsv1.MapEdge_MAIN}
	if got := speedForEdge(edge, docs, from, to); got != 0.5 {
		t.Errorf("区域限速应覆盖 roadClass 缺省，实际 %v", got)
	}
	edge.SpeedLimitMps = proto.Float64(1.2)
	if got := speedForEdge(edge, docs, from, to); got != 1.2 {
		t.Errorf("显式边限速优先，实际 %v", got)
	}
}

// TestImportPreviewMappingsShape 验证 preview 持久化文档结构与映射建议可编码。
func TestImportPreviewMappingsShape(t *testing.T) {
	cand := importCandidate{
		DocumentID: "M1", SourceMapID: "M1",
		Doc: &rcsv1.DraftDocument{DocumentId: "M1", Content: &rcsv1.DraftDocument_MapDocument{
			MapDocument: &rcsv1.MapDocument{MapId: "M1", Nodes: []*rcsv1.MapNode{{NodeId: "N1"}}},
		}},
	}
	mappings := importMappings(cand, cand.Doc.GetMapDocument())
	if len(mappings) != 1 || mappings[0].GetTargetId() != "N1" ||
		mappings[0].GetKind() != rcsv1.MapObjectKind_MAP_OBJECT_KIND_NODE {
		t.Fatalf("映射建议不符: %v", mappings)
	}
	raw, err := json.Marshal([]storedImportDocument{{
		DocumentID: cand.DocumentID, SourceMapID: cand.SourceMapID, Content: []byte(`{}`),
	}})
	if err != nil || !strings.Contains(string(raw), "sourceMapId") {
		t.Errorf("候选文档持久化结构不符: %s %v", raw, err)
	}
}
