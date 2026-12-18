package maps

// MAP-009 规模基准（仅测试使用）。
//
// 场景与 ME-16 对齐：整站 ValidateDraft、发布编译与冻结（CPU 段）、路线预览
// （同图 / 跨图 / 跨层 / 含贝塞尔与限速 / 通行过滤）、草稿差异计算。
// 基准不连数据库：快照内容由 scale_fixture_test.go 固定种子生成，测量口径为
// rcs-map 进程内的 CPU、分配与常驻内存；数据库读取耗时另行标注。
//
// 运行：
//   RCS_SCALE_BENCH=1 go test ./internal/maps -run TestScaleBenchmarkReport -v
//   go test ./internal/maps -run '^$' -bench BenchmarkScale -benchtime 3x

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// scaleBenchFixture 缓存规模夹具，避免每个基准重复生成（生成约数秒）。
var (
	scaleBenchOnce sync.Once
	scaleBenchData *scaleFixture
	scaleBenchBase map[string]*rcsv1.MapDocument
)

// loadScaleFixtures 返回规模夹具与用于差异计算的基线文档（约 1% 对象变更）。
func loadScaleFixtures(tb testing.TB) (*scaleFixture, map[string]*rcsv1.MapDocument) {
	tb.Helper()
	scaleBenchOnce.Do(func() {
		scaleBenchData = buildScaleFixture(tb, defaultScaleParams())
		scaleBenchBase = buildScaleBaseDocuments(scaleBenchData)
	})
	if scaleBenchData == nil {
		tb.Fatal("规模夹具生成失败")
	}
	return scaleBenchData, scaleBenchBase
}

// buildScaleBaseDocuments 克隆当前文档并制造确定性的增删改，作为差异基线。
func buildScaleBaseDocuments(fx *scaleFixture) map[string]*rcsv1.MapDocument {
	base := make(map[string]*rcsv1.MapDocument, len(fx.Docs))
	ids := make([]string, 0, len(fx.Docs))
	for id := range fx.Docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		md := proto.Clone(fx.Docs[id]).(*rcsv1.MapDocument)
		kept := md.Edges[:0]
		for i, e := range md.Edges {
			if i%1000 == 999 { // 0.1% 删除
				continue
			}
			if i%500 == 499 { // 0.2% 修改
				e.LengthM += 0.5
			}
			kept = append(kept, e)
		}
		md.Edges = kept
		if len(md.Nodes) > 0 {
			md.Nodes[len(md.Nodes)/2].WaitingCapacity++ // 每图 1 个节点修改
		}
		base[id] = md
	}
	return base
}

// previewRouteOnce 走当前生产实现的一次路线预览（不含数据库读取）。
func previewRouteOnce(fx *scaleFixture, from, to *rcsv1.MapNodeRef,
	mode rcsv1.RoutePreviewMode, vehicleType string, load *rcsv1.RouteLoad) (*rcsv1.PreviewRouteReply, bool, error) {
	docs, err := snapshotMapDocuments(fx.Snap)
	if err != nil {
		return nil, false, err
	}
	reply := &rcsv1.PreviewRouteReply{}
	g := buildRouteGraph(docs, mode, vehicleType, load, reply)
	fromKey := from.GetMapId() + "/" + from.GetNodeId()
	toKey := to.GetMapId() + "/" + to.GetNodeId()
	if _, ok := g.nodes[fromKey]; !ok {
		return reply, false, fmt.Errorf("起点节点不存在: %s", fromKey)
	}
	if _, ok := g.nodes[toKey]; !ok {
		return reply, false, fmt.Errorf("终点节点不存在: %s", toKey)
	}
	arcs, ok := shortestPath(g, fromKey, toKey)
	reply.Reachable = ok
	for _, arc := range arcs {
		reply.Segments = append(reply.Segments, &rcsv1.RouteSegment{
			Kind: arc.kind, MapId: arc.mapID, ToMapId: arc.toMapID, ObjectId: arc.objectID,
			FromNodeId: arc.fromNodeID, ToNodeId: arc.toNodeID,
			DistanceM: arc.distanceM, EstimatedTravelMs: arc.travelMs,
		})
	}
	return reply, ok, nil
}

// validateSnapshotOnce 走当前生产的整站校验（包含文档解码）。
func validateSnapshotOnce(fx *scaleFixture) *rcsv1.ValidationReport {
	return validateSnapshot(fx.Snap)
}

// releaseCompileOnce 走当前生产的发布冻结 CPU 段（一次性解码 + 摘要 + 清单编码）。
func releaseCompileOnce(fx *scaleFixture) (int, error) {
	compiled, err := compileReleaseArtifacts("rel-bench", fx.Snap, schemaVersionV1)
	if err != nil {
		return 0, err
	}
	return len(compiled.manifestJSON), nil
}

// previewCompiledOnce 走编译快照上的路线预览（缓存命中：不含文档解码）。
func previewCompiledOnce(cs *compiledSnapshot, from, to *rcsv1.MapNodeRef,
	mode rcsv1.RoutePreviewMode, vehicleType string, load *rcsv1.RouteLoad) (*rcsv1.PreviewRouteReply, bool, error) {
	reply := &rcsv1.PreviewRouteReply{}
	g := newRouteGraph(cs, mode, vehicleType, load, reply)
	fromKey := from.GetMapId() + "/" + from.GetNodeId()
	toKey := to.GetMapId() + "/" + to.GetNodeId()
	if _, ok := cs.nodeIndex[fromKey]; !ok {
		return reply, false, fmt.Errorf("起点节点不存在: %s", fromKey)
	}
	if _, ok := cs.nodeIndex[toKey]; !ok {
		return reply, false, fmt.Errorf("终点节点不存在: %s", toKey)
	}
	arcs, ok := shortestPathArcs(g, fromKey, toKey)
	reply.Reachable = ok
	reply.DraftRevision = uint64(cs.revision)
	appendRouteSegments(reply, arcs)
	return reply, ok, nil
}

// diffOnce 走当前生产差异比较（解码当前与基线文档 + 对象级差异）。
func diffOnce(fx *scaleFixture, base map[string]*rcsv1.MapDocument) (int, error) {
	currentDocs, err := snapshotMapDocuments(fx.Snap)
	if err != nil {
		return 0, err
	}
	current := collectAllObjects(currentDocs)
	old := collectAllObjects(base)
	objects := diffObjectSets(current, old)
	impacts := referenceImpacts(current, objects)
	return len(objects) + len(impacts), nil
}

// scaleSink 防止编译器消除基准结果。
var scaleSink any

// scaleStats 是单场景时延分位与分配统计。
type scaleStats struct {
	Name     string
	Iters    int
	P50      time.Duration
	P95      time.Duration
	P99      time.Duration
	Mean     time.Duration
	AllocMB  float64 // 每次迭代平均分配字节
	AllocNum float64 // 每次迭代平均分配次数
	HeapMB   float64 // 场景执行后保留堆（含结果对象）
	Note     string
}

// runScaleScenario 采样执行场景，统计 P50/P95/P99 与分配。
func runScaleScenario(tb testing.TB, name string, iters int, fn func() error) scaleStats {
	tb.Helper()
	// 预热一次，排除首次初始化噪声。
	if err := fn(); err != nil {
		tb.Fatalf("%s 预热失败: %v", name, err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	samples := make([]time.Duration, 0, iters)
	for i := 0; i < iters; i++ {
		start := time.Now()
		if err := fn(); err != nil {
			tb.Fatalf("%s 第 %d 次执行失败: %v", name, i, err)
		}
		samples = append(samples, time.Since(start))
	}
	runtime.ReadMemStats(&after)
	runtime.GC()
	var heap runtime.MemStats
	runtime.ReadMemStats(&heap)

	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	var sum time.Duration
	for _, s := range samples {
		sum += s
	}
	quantile := func(q float64) time.Duration {
		idx := int(float64(len(samples)-1) * q)
		return samples[idx]
	}
	return scaleStats{
		Name: name, Iters: iters,
		P50: quantile(0.50), P95: quantile(0.95), P99: quantile(0.99),
		Mean:     sum / time.Duration(len(samples)),
		AllocMB:  float64(after.TotalAlloc-before.TotalAlloc) / float64(iters) / (1 << 20),
		AllocNum: float64(after.Mallocs-before.Mallocs) / float64(iters),
		HeapMB:   float64(heap.HeapAlloc) / (1 << 20),
	}
}

// ms 把纳秒时长格式化为毫秒（小于 10ms 保留三位小数，便于观察缓存命中场景）。
func ms(d time.Duration) string {
	v := float64(d) / float64(time.Millisecond)
	if v < 10 {
		return fmt.Sprintf("%.3f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// TestScaleBenchmarkReport 输出 MAP-009 规模基准表（需 RCS_SCALE_BENCH=1）。
func TestScaleBenchmarkReport(t *testing.T) {
	if os.Getenv("RCS_SCALE_BENCH") != "1" {
		t.Skip("未设置 RCS_SCALE_BENCH=1，跳过规模基准")
	}
	fx, base := loadScaleFixtures(t)
	var jsonBytes int
	for _, d := range fx.Snap.Documents {
		jsonBytes += len(d.Content)
	}
	vehicle := "FRONT-FORK"
	load := &rcsv1.RouteLoad{MassKg: proto.Float64(500), WidthM: proto.Float64(1.2),
		LengthM: proto.Float64(2.4), HeightM: proto.Float64(1.8)}

	// 编译快照：模拟同一修订的第二次及后续请求（缓存命中）。
	cs := compileSnapshot(fx.Snap)
	runs := []struct {
		name  string
		iters int
		fn    func() error
	}{
		{"ValidateDraft（整站，含解码，冷）", 10, func() error {
			scaleSink = validateSnapshotOnce(fx)
			return nil
		}},
		{"ValidateDraft（编译缓存命中）", 20, func() error {
			scaleSink = cs.validationReport()
			return nil
		}},
		{"路线预览-同图-拓扑（冷：含解码建图）", 20, func() error {
			r, ok, err := previewRouteOnce(fx, fx.SameFrom, fx.SameTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("同图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨图-拓扑（冷：含解码建图）", 15, func() error {
			r, ok, err := previewRouteOnce(fx, fx.CrossFrom, fx.CrossTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("跨图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨层-通行（冷：含解码建图）", 15, func() error {
			r, ok, err := previewRouteOnce(fx, fx.FloorFrom, fx.FloorTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
			if err == nil && !ok {
				err = fmt.Errorf("跨层通行应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-同图-拓扑（编译缓存命中）", 50, func() error {
			r, ok, err := previewCompiledOnce(cs, fx.SameFrom, fx.SameTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("同图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨图-拓扑（编译缓存命中）", 30, func() error {
			r, ok, err := previewCompiledOnce(cs, fx.CrossFrom, fx.CrossTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("跨图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨层-通行（编译缓存命中）", 30, func() error {
			r, ok, err := previewCompiledOnce(cs, fx.FloorFrom, fx.FloorTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
			if err == nil && !ok {
				err = fmt.Errorf("跨层通行应可达")
			}
			scaleSink = r
			return err
		}},
		{"发布编译与冻结（CPU 段，冷）", 10, func() error {
			n, err := releaseCompileOnce(fx)
			scaleSink = n
			return err
		}},
		{"差异计算（当前 vs 基线，冷）", 5, func() error {
			n, err := diffOnce(fx, base)
			scaleSink = n
			return err
		}},
	}
	stats := make([]scaleStats, 0, len(runs))
	for _, r := range runs {
		stats = append(stats, runScaleScenario(t, r.name, r.iters, r.fn))
	}
	fmt.Printf("\n## MAP-009 规模基准（种子 %d）\n", scaleSeed)
	fmt.Printf("规模：%d 层 / %d 图 / %d 节点 / %d 有向边；快照 JSON %d bytes（%.1f MiB）\n\n",
		scaleFloors, scaleMapCount, scaleNodeCount, scaleEdgeCount, jsonBytes, float64(jsonBytes)/(1<<20))
	fmt.Println("| 场景 | 样本 | P50(ms) | P95(ms) | P99(ms) | 平均分配 | 分配次数 | 保留堆(MiB) |")
	fmt.Println("| --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, s := range stats {
		fmt.Printf("| %s | %d | %s | %s | %s | %.1f MiB | %.0f | %.1f |\n",
			s.Name, s.Iters, ms(s.P50), ms(s.P95), ms(s.P99), s.AllocMB, s.AllocNum, s.HeapMB)
	}
	fmt.Println()
}

// BenchmarkScaleValidateDraft 整站校验基准（含文档解码）。
func BenchmarkScaleValidateDraft(b *testing.B) {
	fx, _ := loadScaleFixtures(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scaleSink = validateSnapshot(fx.Snap)
	}
}

// BenchmarkScalePreviewSameMap 同图拓扑预览基准。
func BenchmarkScalePreviewSameMap(b *testing.B) {
	fx, _ := loadScaleFixtures(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, _, _ := previewRouteOnce(fx, fx.SameFrom, fx.SameTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
		scaleSink = r
	}
}

// BenchmarkScalePreviewCrossFloor 跨层通行预览基准（含车型/载荷过滤）。
func BenchmarkScalePreviewCrossFloor(b *testing.B) {
	fx, _ := loadScaleFixtures(b)
	load := &rcsv1.RouteLoad{MassKg: proto.Float64(500)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, _, _ := previewRouteOnce(fx, fx.FloorFrom, fx.FloorTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, "FRONT-FORK", load)
		scaleSink = r
	}
}

// BenchmarkScaleDiff 草稿差异基准。
func BenchmarkScaleDiff(b *testing.B) {
	fx, base := loadScaleFixtures(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n, _ := diffOnce(fx, base)
		scaleSink = n
	}
}

// BenchmarkScaleReleaseCompile 发布编译与冻结 CPU 段基准。
func BenchmarkScaleReleaseCompile(b *testing.B) {
	fx, _ := loadScaleFixtures(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n, _ := releaseCompileOnce(fx)
		scaleSink = n
	}
}
