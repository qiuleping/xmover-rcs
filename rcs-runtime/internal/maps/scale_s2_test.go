package maps

// MAP-009 S2 回归测试：制品格式兼容、跨修订增量编译正确性与差异结果一致性。
// 使用缩小规模的固定种子夹具，常规 go test 即可运行（真规模见 scale_bench_test.go）。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// s2Fixture 生成缩小规模夹具（10 图 / 1 万节点 / 2 万边）。
func s2Fixture(t *testing.T) *scaleFixture {
	t.Helper()
	return buildScaleFixture(t, scaleParams{Seed: scaleSeed, Nodes: 10000, Edges: 20000})
}

// cloneScaleDocs 复制夹具文档（生成修订差异用，不修改原夹具）。
func cloneScaleDocs(fx *scaleFixture) map[string]*rcsv1.MapDocument {
	out := make(map[string]*rcsv1.MapDocument, len(fx.Docs))
	for id, md := range fx.Docs {
		out[id] = proto.Clone(md).(*rcsv1.MapDocument)
	}
	return out
}

// snapshotFromDocs 把文档集合编码为快照（protobuf 二进制，字段顺序确定）。
func snapshotFromDocs(tb testing.TB, docs map[string]*rcsv1.MapDocument, revision int64) *DraftSnapshot {
	tb.Helper()
	ids := sortedMapIDs(docs)
	ordered := make([]*rcsv1.MapDocument, 0, len(ids))
	for _, id := range ids {
		ordered = append(ordered, docs[id])
	}
	return scaleSnapshot(tb, ordered, "draft-s2", revision, false)
}

// TestBinaryJSONDocumentCompatibility 验证 protobuf 二进制与存量 JSON 双向兼容：
// 两种格式解码结果一致，存量 JSON 可转换回二进制写回，导出仍输出 JSON。
func TestBinaryJSONDocumentCompatibility(t *testing.T) {
	doc := &rcsv1.DraftDocument{
		DocumentId: "M1",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "M1", FloorId: "F1", SchemaVersion: "v2",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", Pose: &rcsv1.Pose{XM: 0, YM: 0}, Purpose: rcsv1.MapNode_NODE_PURPOSE_STATION},
				{NodeId: "N2", Pose: &rcsv1.Pose{XM: 5, YM: 0}},
			},
			Edges: []*rcsv1.MapEdge{{
				EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", LengthM: 5,
				SpeedLimitMps: proto.Float64(1.2), RoadClass: rcsv1.MapEdge_MAIN,
			}},
			Connections: []*rcsv1.MapConnection{{
				ConnectionId: "C1", FromMapId: "M1", FromNodeId: "N1",
				ToMapId: "M1", ToNodeId: "N2", Capacity: proto.Uint32(1),
			}},
			Scenes: []*rcsv1.MapScene{{SceneId: "S1", MapIds: []string{"M1"}}},
		}},
	}
	binary, err := encodeDraftDocument(doc)
	if err != nil {
		t.Fatalf("二进制编码失败: %v", err)
	}
	if isJSONDocument(binary) {
		t.Fatal("protobuf 二进制不应被识别为 JSON")
	}
	decoded, compat, err := decodeStoredDocument(binary, "M1")
	if err != nil || compat != rcsv1.DraftDocument_COMPATIBILITY_CURRENT {
		t.Fatalf("二进制解码失败: %v %v", err, compat)
	}
	if !proto.Equal(doc, decoded) {
		t.Fatal("二进制往返结果不一致")
	}

	// 存量 JSON：读取后重新编码为二进制，语义保持一致（可写回）。
	legacy, err := protojson.Marshal(doc)
	if err != nil {
		t.Fatalf("JSON 编码失败: %v", err)
	}
	if !isJSONDocument(legacy) {
		t.Fatal("存量 JSON 应被识别为 JSON 制品")
	}
	legacyDoc, _, err := decodeStoredDocument(legacy, "M1")
	if err != nil || !proto.Equal(doc, legacyDoc) {
		t.Fatalf("存量 JSON 解码不一致: %v", err)
	}
	upgraded, err := encodeDraftDocument(legacyDoc)
	if err != nil {
		t.Fatalf("存量 JSON 回写编码失败: %v", err)
	}
	upgradedDoc, _, err := decodeStoredDocument(upgraded, "M1")
	if err != nil || !proto.Equal(doc, upgradedDoc) {
		t.Fatalf("存量 JSON 回写后语义变化: %v", err)
	}

	// 导出仍是 JSON 表示，导入侧可按 JSON 解析。
	exported, err := exportDocumentJSON(DraftDocSnapshot{
		DocumentID: "M1", Content: upgraded, ContentSHA256: "",
	})
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	var exportedDoc rcsv1.DraftDocument
	if err := protojson.Unmarshal(exported, &exportedDoc); err != nil {
		t.Fatalf("导出内容不是合法 JSON 文档: %v", err)
	}
	if !proto.Equal(doc, &exportedDoc) {
		t.Fatal("导出 JSON 与原文不一致")
	}

	// 存储侧标记只读（含未知字段）的二进制制品同样拒绝试算。
	readOnlySnap := &DraftSnapshot{DraftID: "draft-ro", Revision: 1, Documents: []DraftDocSnapshot{{
		DocumentID: "M1", Content: binary, ContentSHA256: sha256Sum(binary),
		Compatibility: rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY,
	}}}
	if err := compileSnapshot(readOnlySnap, nil).routeDocumentsError(); err == nil {
		t.Fatal("只读二进制文档应拒绝参与试算")
	}
}

// TestReleaseArtifactsBinary 验证发布制品为二进制、存量 JSON 在冻结时转换。
func TestReleaseArtifactsBinary(t *testing.T) {
	fx := s2Fixture(t)
	// 存量 JSON 快照：冻结后制品应为二进制且可正常解码。
	compiled, err := compileReleaseArtifacts("rel-legacy", fx.Legacy, schemaVersionV1)
	if err != nil {
		t.Fatalf("冻结存量 JSON 失败: %v", err)
	}
	for i, d := range compiled.docs {
		if compiled.refs[i].GetContentType() != artifactContentType {
			t.Errorf("制品 %s 内容类型 %s，期望 %s",
				d.DocumentId, compiled.refs[i].GetContentType(), artifactContentType)
		}
		if isJSONDocument(d.Content) {
			t.Errorf("制品 %s 仍是 JSON，应转换为二进制", d.DocumentId)
		}
		if _, _, err := decodeStoredDocument(d.Content, d.DocumentId); err != nil {
			t.Errorf("制品 %s 二进制解码失败: %v", d.DocumentId, err)
		}
	}
	// 已是二进制的快照：制品原文透传（摘要稳定）。
	compiled, err = compileReleaseArtifacts("rel-bin", fx.Snap, schemaVersionV1)
	if err != nil {
		t.Fatalf("冻结二进制快照失败: %v", err)
	}
	for i, d := range compiled.docs {
		if !bytes.Equal(d.Content, fx.Snap.Documents[i].Content) {
			t.Errorf("二进制制品 %s 不应重新编码", d.DocumentId)
		}
	}
}

// TestIncrementalCompileReusesUnchangedMaps 验证跨修订增量编译：
// 变更图重建解码与邻接表，未变更图复用同一制品；试算结果与全量编译一致。
func TestIncrementalCompileReusesUnchangedMaps(t *testing.T) {
	fx := s2Fixture(t)
	cache := newCompileCache(0)
	cs1 := compileSnapshot(fx.Snap, cache)
	for _, id := range cs1.mapOrder {
		cs1.ensureMap(id)
	}
	prevHot := cs1.maps["M1-HOT"].artifact
	prevOther := cs1.maps["M1-A"].artifact
	prevOtherOffsets := cs1.maps["M1-A"].arcOffsets
	prevOtherData := cs1.maps["M1-A"].arcData

	// 修订 2：只改热点图的一条边长。
	docs2 := cloneScaleDocs(fx)
	docs2["M1-HOT"].Edges[0].LengthM += 1.5
	snap2 := snapshotFromDocs(t, docs2, 2)
	cs2 := compileSnapshot(snap2, cache)

	if cs2.maps["M1-HOT"].artifact == prevHot {
		t.Fatal("变更图不应复用旧解码制品")
	}
	if cs2.maps["M1-A"].artifact != prevOther {
		t.Fatal("未变更图应复用同一解码/邻接表制品")
	}
	cs2.ensureMap("M1-A")
	if len(cs2.maps["M1-A"].arcData) == 0 || len(prevOtherData) == 0 {
		t.Fatal("邻接表不应为空")
	}
	if &cs2.maps["M1-A"].arcData[0] != &prevOtherData[0] ||
		&cs2.maps["M1-A"].arcOffsets[0] != &prevOtherOffsets[0] {
		t.Fatal("未变更图应复用同一邻接表（局部下标不随修订变化）")
	}

	// 与全量编译（空缓存）对比同图/跨图/跨层试算结果。
	fresh := compileSnapshot(snap2, newCompileCache(0))
	load := &rcsv1.RouteLoad{MassKg: proto.Float64(500)}
	cases := []struct {
		name string
		from *rcsv1.MapNodeRef
		to   *rcsv1.MapNodeRef
		mode rcsv1.RoutePreviewMode
	}{
		{"同图", fx.SameFrom, fx.SameTo, rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY},
		{"跨图", fx.CrossFrom, fx.CrossTo, rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY},
		{"跨层", fx.FloorFrom, fx.FloorTo, rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE},
	}
	for _, c := range cases {
		got, ok1, err1 := previewCompiledOnce(cs2, c.from, c.to, c.mode, "FRONT-FORK", load)
		want, ok2, err2 := previewCompiledOnce(fresh, c.from, c.to, c.mode, "FRONT-FORK", load)
		if err1 != nil || err2 != nil || ok1 != ok2 || !proto.Equal(got, want) {
			t.Errorf("%s 增量编译结果与全量编译不一致: err=%v/%v ok=%v/%v",
				c.name, err1, err2, ok1, ok2)
		}
	}
}

// TestDiffMatchesFullComputation 验证差异快速路径（内容摘要 + 基线对象集缓存）
// 与全量对象比较结果一致（对象、字段路径与引用影响）。
func TestDiffMatchesFullComputation(t *testing.T) {
	fx := s2Fixture(t)
	cases := []struct {
		name string
		base map[string]*rcsv1.MapDocument
	}{
		{"全站约 1% 变更", buildScaleBaseDocuments(fx)},
		{"仅一图变更", func() map[string]*rcsv1.MapDocument {
			docs := cloneScaleDocs(fx)
			docs["M2-A"].Edges[3].LengthM += 2.0
			docs["M2-A"].Nodes[10].WaitingCapacity = 3
			return docs
		}()},
	}
	for _, c := range cases {
		contents := make(map[string][]byte, len(c.base))
		shas := make(map[string]string, len(c.base))
		for id, md := range c.base {
			raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(&rcsv1.DraftDocument{
				DocumentId: id, Content: &rcsv1.DraftDocument_MapDocument{MapDocument: md},
			})
			if err != nil {
				t.Fatalf("%s 编码基线失败: %v", c.name, err)
			}
			contents[id] = raw
			sum := sha256Sum(raw)
			shas[id] = sum
		}
		baseline, err := buildDiffBaseline(contents, shas)
		if err != nil {
			t.Fatalf("%s 构建基线失败: %v", c.name, err)
		}
		summary, err := diffSnapshotObjects(fx.Snap, baseline)
		if err != nil {
			t.Fatalf("%s 差异计算失败: %v", c.name, err)
		}

		// 全量口径：解码当前与基线全部文档后逐对象比较。
		curDocs, err := snapshotMapDocuments(fx.Snap)
		if err != nil {
			t.Fatalf("%s 解码当前快照失败: %v", c.name, err)
		}
		baseMaps, err := decodeMapDocuments(contents)
		if err != nil {
			t.Fatalf("%s 解码基线失败: %v", c.name, err)
		}
		curObjects := collectAllObjects(curDocs)
		baseObjects := collectAllObjects(baseMaps)
		wantObjects := diffObjectSets(curObjects, baseObjects)
		if len(summary.objects) != len(wantObjects) {
			t.Fatalf("%s 差异对象数 %d，期望 %d", c.name, len(summary.objects), len(wantObjects))
		}
		for i := range wantObjects {
			if !proto.Equal(summary.objects[i], wantObjects[i]) {
				t.Fatalf("%s 第 %d 个差异对象不一致: got=%v want=%v",
					c.name, i, summary.objects[i], wantObjects[i])
			}
		}
		wantImpacts := referenceImpacts([]map[string]diffObject{curObjects}, wantObjects)
		if len(summary.impacts) != len(wantImpacts) {
			t.Fatalf("%s 引用影响 %d 条，期望 %d", c.name, len(summary.impacts), len(wantImpacts))
		}
		for i := range wantImpacts {
			if !proto.Equal(summary.impacts[i], wantImpacts[i]) {
				t.Fatalf("%s 第 %d 条引用影响不一致", c.name, i)
			}
		}
	}
}

// TestConcurrentPreviewOnLazySnapshot 验证并发试算与校验共享同一懒编译快照：
// 懒装载与全量解码只发生一次，不产生竞争（配合 -race 运行）。
func TestConcurrentPreviewOnLazySnapshot(t *testing.T) {
	fx := s2Fixture(t)
	cs := compileSnapshot(fx.Snap, newCompileCache(0))
	load := &rcsv1.RouteLoad{MassKg: proto.Float64(500)}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				var from, to *rcsv1.MapNodeRef
				var mode rcsv1.RoutePreviewMode
				if worker%2 == 0 {
					from, to = fx.SameFrom, fx.SameTo
					mode = rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY
				} else {
					from, to = fx.FloorFrom, fx.FloorTo
					mode = rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE
				}
				_, ok, err := previewCompiledOnce(cs, from, to, mode, "FRONT-FORK", load)
				if err != nil || !ok {
					errCh <- fmt.Errorf("worker %d: ok=%v err=%v", worker, ok, err)
					return
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if report := cs.validationReport(); report == nil || !report.GetPassed() {
			errCh <- fmt.Errorf("并发校验未通过: %v", report)
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// TestWireDecodeMatchesProtobuf 验证线格式直读（不解码 protobuf 对象）与完整
// 解码路径得到相同的节点表、邻接表与通行约束边清单。
func TestWireDecodeMatchesProtobuf(t *testing.T) {
	fx := s2Fixture(t)
	wireCS := compileSnapshot(fx.Snap, newCompileCache(0))
	protoCS := compileSnapshot(fx.Snap, newCompileCache(0))
	for _, id := range wireCS.mapOrder {
		wireCS.ensureMap(id)
		wireCS.maps[id].artifact.ensureFilterEdges()
	}
	disableWireDecode = true
	defer func() { disableWireDecode = false }()
	for _, id := range wireCS.mapOrder {
		protoCS.ensureMap(id)
	}

	for _, id := range wireCS.mapOrder {
		w, p := wireCS.maps[id], protoCS.maps[id]
		if len(w.arcOffsets) != len(p.arcOffsets) || len(w.arcData) != len(p.arcData) {
			t.Fatalf("%s 邻接表规模不一致: offsets %d/%d，arcs %d/%d", id,
				len(w.arcOffsets), len(p.arcOffsets), len(w.arcData), len(p.arcData))
		}
		for i := 0; i+1 < len(w.arcOffsets); i++ {
			ws, we := w.arcOffsets[i], w.arcOffsets[i+1]
			ps, pe := p.arcOffsets[i], p.arcOffsets[i+1]
			if we-ws != pe-ps {
				t.Fatalf("%s 节点 %d 出边数不一致: %d/%d", id, i, we-ws, pe-ps)
			}
			for j := ws; j < we; j++ {
				a, b := w.arcData[j], p.arcData[ps+(j-ws)]
				if a.to != b.to || a.objectID != b.objectID || a.distanceM != b.distanceM ||
					a.travelMs != b.travelMs || a.headingRad != b.headingRad ||
					a.hasHeading != b.hasHeading || a.maxLoadKg == nil != (b.maxLoadKg == nil) ||
					len(a.allowedVehicles) != len(b.allowedVehicles) {
					t.Fatalf("%s 节点 %d 第 %d 条边不一致: %+v / %+v", id, i, j-ws, a, b)
				}
			}
		}
		wn := wireCS.maps[id].artifact.nodes
		pn := protoCS.maps[id].artifact.nodes
		if len(wn) != len(pn) {
			t.Fatalf("%s 节点数不一致: %d/%d", id, len(wn), len(pn))
		}
		for i := range wn {
			a, b := wn[i], pn[i]
			if a.nodeID != b.nodeID || a.x != b.x || a.y != b.y || a.hasPose != b.hasPose ||
				a.purpose != b.purpose || a.turn != b.turn || a.local != b.local ||
				a.headingRad != b.headingRad || a.hasHeadingRad != b.hasHeadingRad ||
				len(a.headings) != len(b.headings) {
				t.Fatalf("%s 节点 %d 不一致: %+v / %+v", id, i, a, b)
			}
		}
		wireCS.maps[id].artifact.ensureFilterEdges()
		protoCS.maps[id].artifact.ensureFilterEdges()
		if len(wireCS.maps[id].artifact.filterEdges) != len(protoCS.maps[id].artifact.filterEdges) {
			t.Fatalf("%s 约束边数不一致: %d/%d", id,
				len(wireCS.maps[id].artifact.filterEdges), len(protoCS.maps[id].artifact.filterEdges))
		}
	}
}

// sha256Sum 返回内容摘要的十六进制表示（测试内构造基线用）。
func sha256Sum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// 保持 encoding/json 引用（导出结构与导入契约的 JSON 表示在其它用例中使用）。
var _ = json.Marshal
