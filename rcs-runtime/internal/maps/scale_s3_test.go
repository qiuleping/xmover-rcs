package maps

// MAP-009 S3 回归测试：并行建表、A* 与 Dijkstra 等价、后台预热一致性、
// 准入拒绝与预算降级（使用缩小规模的固定种子夹具，常规 go test 即可运行）。

import (
	"context"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// s3Fixture 生成缩小规模夹具（10 图 / 1 万节点 / 2 万边）。
func s3Fixture(t *testing.T) *scaleFixture {
	t.Helper()
	return buildScaleFixture(t, scaleParams{Seed: scaleSeed, Nodes: 10000, Edges: 20000})
}

// TestArcBuildParallelMatchesSerial 验证分片并行建表与串行建表逐字节一致：
// 分片只影响耗时，不改变 CSR 布局与同源边顺序。
func TestArcBuildParallelMatchesSerial(t *testing.T) {
	fx := s3Fixture(t)
	var content []byte
	var sha string
	for _, d := range fx.Snap.Documents {
		if d.DocumentID == "M1-HOT" {
			content, sha = d.Content, d.ContentSHA256
		}
	}
	if content == nil {
		t.Fatal("夹具缺少热点图文档")
	}
	build := func() *docArtifact {
		a := newDocArtifact(newDocInput("M1-HOT", content, sha,
			rcsv1.DraftDocument_COMPATIBILITY_CURRENT))
		a.ensureArcs()
		if !a.built.Load() {
			t.Fatal("邻接表未构建")
		}
		return a
	}

	prev := runtime.GOMAXPROCS(1)
	serial := build()
	runtime.GOMAXPROCS(prev)
	parallel := build()
	if arcShardCount(len(parallel.arcData)) <= 1 && runtime.GOMAXPROCS(0) > 1 {
		t.Logf("边数较少，未触发分片（仍验证串行路径一致）")
	}

	if len(serial.arcOffsets) != len(parallel.arcOffsets) ||
		len(serial.arcData) != len(parallel.arcData) {
		t.Fatalf("邻接表规模不一致: offsets %d/%d，arcs %d/%d",
			len(serial.arcOffsets), len(parallel.arcOffsets),
			len(serial.arcData), len(parallel.arcData))
	}
	for i := range serial.arcOffsets {
		if serial.arcOffsets[i] != parallel.arcOffsets[i] {
			t.Fatalf("偏移 %d 不一致: %d/%d", i, serial.arcOffsets[i], parallel.arcOffsets[i])
		}
	}
	for i := range serial.arcData {
		a, b := serial.arcData[i], parallel.arcData[i]
		if a.to != b.to || a.objectID != b.objectID || a.travelMs != b.travelMs ||
			a.distanceM != b.distanceM || a.headingRad != b.headingRad ||
			a.hasHeading != b.hasHeading || len(a.allowedVehicles) != len(b.allowedVehicles) {
			t.Fatalf("第 %d 条弧不一致: %+v / %+v", i, a, b)
		}
	}
}

// TestArcBuildParallelSameAsSequentialReference 验证并行建表结果与逐边串行参考实现一致。
func TestArcBuildParallelSameAsSequentialReference(t *testing.T) {
	fx := s3Fixture(t)
	var content []byte
	var sha string
	for _, d := range fx.Snap.Documents {
		if d.DocumentID == "M1-HOT" {
			content, sha = d.Content, d.ContentSHA256
		}
	}
	art := newDocArtifact(newDocInput("M1-HOT", content, sha,
		rcsv1.DraftDocument_COMPATIBILITY_CURRENT))
	art.ensureNodes()
	src, err := scanArcSource(art.mdRaw)
	if err != nil {
		t.Fatalf("扫描线格式失败: %v", err)
	}
	var ri *regionIndex
	if len(src.regions) > 0 {
		ri = buildRegionIndex(&rcsv1.MapDocument{Regions: src.regions}, art.nodes)
	}
	// 参考实现：单分片（串行）构建。
	ref, err := buildArcsParallel(src.edges, art.index, art.nodes, art.mapID, ri, true)
	if err != nil {
		t.Fatalf("串行构建失败: %v", err)
	}
	// 并行：按核数分片。
	art.ensureArcs()
	if len(ref.data) != len(art.arcData) {
		t.Fatalf("弧数不一致: 参考 %d，并行 %d", len(ref.data), len(art.arcData))
	}
	for i := range ref.data {
		if ref.data[i].to != art.arcData[i].to ||
			ref.data[i].objectID != art.arcData[i].objectID ||
			ref.data[i].travelMs != art.arcData[i].travelMs {
			t.Fatalf("第 %d 条弧与串行参考不一致", i)
		}
	}
	if len(ref.filter) != len(art.filterEdges) {
		t.Fatalf("约束边数不一致: 参考 %d，并行 %d", len(ref.filter), len(art.filterEdges))
	}
}

// previewCost 返回一次试算的可达性与总代价（用于算法等价性比较）。
func previewCost(cs *compiledSnapshot, from, to *rcsv1.MapNodeRef,
	mode rcsv1.RoutePreviewMode, vehicleType string, load *rcsv1.RouteLoad) (bool, uint64, float64) {
	reply := &rcsv1.PreviewRouteReply{}
	g := newRouteGraph(cs, mode, vehicleType, load, reply)
	arcs, ok := shortestPathArcs(g, cs.mapIDOf(from)+"/"+from.GetNodeId(),
		cs.mapIDOf(to)+"/"+to.GetNodeId())
	if !ok {
		return false, 0, 0
	}
	var travel uint64
	var dist float64
	for _, arc := range arcs {
		travel += arc.travelMs
		dist += arc.distanceM
	}
	return true, travel, dist
}

// TestAStarMatchesDijkstra 验证 A*（启用启发式下界）与 Dijkstra（h=0）的路径代价与
// 可达性一致：同图、跨图、跨层三种场景逐一对照。
func TestAStarMatchesDijkstra(t *testing.T) {
	fx := s3Fixture(t)
	cs := compileSnapshot(fx.Snap, newCompileCache(0))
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
		disableRouteHeuristic = false
		okStar, travelStar, distStar := previewCost(cs, c.from, c.to, c.mode, "FRONT-FORK", load)
		disableRouteHeuristic = true
		okDij, travelDij, distDij := previewCost(cs, c.from, c.to, c.mode, "FRONT-FORK", load)
		disableRouteHeuristic = false
		if okStar != okDij {
			t.Errorf("%s 可达性不一致: A*=%v Dijkstra=%v", c.name, okStar, okDij)
			continue
		}
		if travelStar != travelDij || distStar != distDij {
			t.Errorf("%s 路径代价不一致: A* travel=%d dist=%.3f，Dijkstra travel=%d dist=%.3f",
				c.name, travelStar, distStar, travelDij, distDij)
		}
	}
}

// TestPrewarmMatchesLazyBuild 验证后台预热与请求侧懒构建结果一致：
// 预热后全部图已发布可用，且试算结果与懒构建快照完全相同。
func TestPrewarmMatchesLazyBuild(t *testing.T) {
	fx := s3Fixture(t)
	warmed := compileSnapshot(fx.Snap, newCompileCache(0))
	warmed.startPrewarm(0)
	warmed.waitPrewarm()
	for _, id := range warmed.mapOrder {
		if !warmed.maps[id].built.Load() {
			t.Fatalf("预热后图 %s 仍未构建", id)
		}
	}

	lazy := compileSnapshot(fx.Snap, newCompileCache(0))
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
		got, ok1, err1 := previewCompiledOnce(warmed, c.from, c.to, c.mode, "FRONT-FORK", load)
		want, ok2, err2 := previewCompiledOnce(lazy, c.from, c.to, c.mode, "FRONT-FORK", load)
		if err1 != nil || err2 != nil || ok1 != ok2 || !proto.Equal(got, want) {
			t.Errorf("%s 预热与懒构建结果不一致: err=%v/%v ok=%v/%v", c.name, err1, err2, ok1, ok2)
		}
	}
}

// TestPreviewAdmissionRejectsWithoutReply 验证准入超限返回可重试错误且不产生响应体
// （不返回任何半成品分段），名额释放后可再次进入。
func TestPreviewAdmissionRejectsWithoutReply(t *testing.T) {
	svc := NewServiceWithOptions(nil, "site-adm", nil, "", ServiceOptions{
		PreviewSameLimit: 1, PreviewCrossLimit: 1,
	})
	hold, err := svc.admission.enter(false)
	if err != nil {
		t.Fatalf("首个请求应取得名额: %v", err)
	}
	req := &rcsv1.PreviewRouteRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-adm"},
		Mode:    rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY,
		From:    &rcsv1.MapNodeRef{MapId: "M1", NodeId: "N1"},
		To:      &rcsv1.MapNodeRef{MapId: "M1", NodeId: "N2"},
	}
	reply, err := svc.PreviewRoute(context.Background(), req)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("准入超限应返回 ResourceExhausted，实际 %v", err)
	}
	if reply != nil {
		t.Fatalf("准入拒绝不应返回响应体，实际 %+v", reply)
	}
	hold()
	release, err := svc.admission.enter(false)
	if err != nil {
		t.Fatalf("名额释放后应可再次进入: %v", err)
	}
	release()
}

// TestPreviewBudgetDegradesWithoutSegments 验证预算耗尽时中止试算并降级：
// 结果不可达、无分段、附可重试提示，不返回半成品路径。
func TestPreviewBudgetDegradesWithoutSegments(t *testing.T) {
	fx := s3Fixture(t)
	cs := compileSnapshot(fx.Snap, newCompileCache(0))
	g := newRouteGraph(cs, rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil,
		&rcsv1.PreviewRouteReply{})
	arcs, ok, exceeded := shortestPathArcsBudget(g,
		cs.mapIDOf(fx.SameFrom)+"/"+fx.SameFrom.GetNodeId(),
		cs.mapIDOf(fx.SameTo)+"/"+fx.SameTo.GetNodeId(),
		time.Now().Add(-time.Millisecond))
	if !exceeded || ok || arcs != nil {
		t.Fatalf("预算耗尽应中止且不返回路径: exceeded=%v ok=%v arcs=%d", exceeded, ok, len(arcs))
	}

	reply := &rcsv1.PreviewRouteReply{
		Reachable: true, DistanceM: 12.5, EstimatedTravelMs: 900,
		Segments: []*rcsv1.RouteSegment{{ObjectId: "E1"}},
	}
	got := degradeBudget(reply)
	if got.GetReachable() || len(got.GetSegments()) != 0 ||
		got.GetDistanceM() != 0 || got.GetEstimatedTravelMs() != 0 {
		t.Fatalf("降级结果应清空分段与汇总: %+v", got)
	}
	saw := false
	for _, is := range got.GetIssues() {
		if is.GetCode() == "ROUTE_PREVIEW_BUDGET_EXCEEDED" {
			saw = true
		}
	}
	if !saw {
		t.Errorf("降级结果应附 ROUTE_PREVIEW_BUDGET_EXCEEDED 提示: %+v", got.GetIssues())
	}
}

// TestCandidateMapsPrunesUnreachable 验证候选图集裁剪：同图只含自身，
// 跨层沿电梯链路覆盖中间图，不存在的目标图返回空集（试算按需懒构建兜底）。
func TestCandidateMapsPrunesUnreachable(t *testing.T) {
	fx := s3Fixture(t)
	cs := compileSnapshot(fx.Snap, newCompileCache(0))
	if ids := cs.candidateMaps("M1-HOT", "M1-HOT"); len(ids) != 1 || ids[0] != "M1-HOT" {
		t.Errorf("同图候选集应只含自身: %v", ids)
	}
	ids := cs.candidateMaps("M1-HOT", "M4-B")
	if len(ids) == 0 {
		t.Fatalf("跨层候选集不应为空")
	}
	for _, want := range []string{"M1-HOT", "M2-A", "M3-A", "M4-B"} {
		found := false
		for _, id := range ids {
			if id == want {
				found = true
			}
		}
		if !found {
			t.Errorf("跨层候选集缺少沿路图 %s: %v", want, ids)
		}
	}
	if ids := cs.candidateMaps("M1-HOT", "M-NOT-EXIST"); len(ids) != 0 {
		t.Errorf("目标图不存在时候选集应为空: %v", ids)
	}
}
