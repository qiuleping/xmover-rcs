package maps

// MAP-009 规模基准（仅测试使用）。
//
// 场景与 ME-16 对齐：整站 ValidateDraft、发布编译与冻结（CPU 段）、路线预览
// （同图 / 跨图 / 跨层 / 含贝塞尔与限速 / 通行过滤）、草稿差异计算，以及 8 并发
// 同图与跨层预览。基准不连数据库：快照内容由 scale_fixture_test.go 固定种子生成，
// 测量口径为 rcs-map 进程内的 CPU、分配与常驻内存；数据库读取耗时另行标注。
//
// 「冷路径」指新修订首次预览：编译缓存已预热上一个修订，只有变更图需要解码/建表。
// 「首次整站」指编译缓存为空（进程刚启动或全新站点），用于对照。
//
// 运行：
//   RCS_SCALE_BENCH=1 go test ./internal/maps -run TestScaleBenchmarkReport -v
//   go test ./internal/maps -run '^$' -bench BenchmarkScale -benchtime 3x

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// scaleBenchFixture 缓存规模夹具，避免每个基准重复生成（生成约数秒）。
var (
	scaleBenchOnce  sync.Once
	scaleBenchData  *scaleFixture
	scaleBenchCases *scaleRevisions
)

// scaleRevisions 是冷路径使用的两个修订：
//   - PrevSnap：上一个修订（M1-HOT 首条边长差 1 m），用于预热编译缓存；
//   - CurSnap：当前修订（仅 M1-HOT 与上一修订不同）。
//
// 差异基线在差异场景内按需构建（避免基准进程常驻多份文档副本）。
type scaleRevisions struct {
	PrevSnap *DraftSnapshot
	CurSnap  *DraftSnapshot
}

// loadScaleFixtures 返回规模夹具与基准用的修订/基线。
func loadScaleFixtures(tb testing.TB) (*scaleFixture, *scaleRevisions) {
	tb.Helper()
	scaleBenchOnce.Do(func() {
		scaleBenchData = buildScaleFixture(tb, defaultScaleParams())
		scaleBenchCases = buildScaleRevisions(tb, scaleBenchData)
	})
	if scaleBenchData == nil {
		tb.Fatal("规模夹具生成失败")
	}
	return scaleBenchData, scaleBenchCases
}

// buildScaleRevisions 构造上一修订与当前修订（就地临时改动一条边，避免克隆整站文档）。
func buildScaleRevisions(tb testing.TB, fx *scaleFixture) *scaleRevisions {
	tb.Helper()
	orderedIDs := make([]string, 0, len(fx.Specs))
	for _, sp := range fx.Specs {
		orderedIDs = append(orderedIDs, sp.MapID)
	}
	docs := make([]*rcsv1.MapDocument, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		docs = append(docs, fx.Docs[id])
	}
	hot := fx.Docs["M1-HOT"]
	prevSnap := scaleSnapshot(tb, docs, "scale-draft", 1, false)
	if hot != nil && len(hot.GetEdges()) > 0 {
		original := hot.Edges[0].LengthM
		hot.Edges[0].LengthM = original + 1.0 // 当前修订与该边相差 1 m
		prevSnap = scaleSnapshot(tb, docs, "scale-draft", 1, false)
		hot.Edges[0].LengthM = original
	}
	curSnap := scaleSnapshot(tb, docs, "scale-draft", 2, false)
	return &scaleRevisions{PrevSnap: prevSnap, CurSnap: curSnap}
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

// newDiffBaselineFromDocuments 从已解码文档构造基线对象集（基准用，口径与
// buildDiffBaseline 一致：摘要取确定性二进制编码）。
func newDiffBaselineFromDocuments(docs map[string]*rcsv1.MapDocument) *diffBaseline {
	b := &diffBaseline{
		shas:  make(map[string]string, len(docs)),
		byDoc: make(map[string]map[string]diffObject, len(docs)),
		docs:  make(map[string]*rcsv1.MapDocument, len(docs)),
	}
	for _, id := range sortedMapIDs(docs) {
		md := docs[id]
		raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(&rcsv1.DraftDocument{
			DocumentId: id, Content: &rcsv1.DraftDocument_MapDocument{MapDocument: md},
		})
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		b.shas[id] = hex.EncodeToString(sum[:])
		b.docs[id] = md
		set := collectAllObjects(map[string]*rcsv1.MapDocument{id: md})
		fillObjectDigests(set)
		b.byDoc[id] = set
	}
	return b
}

// previewCompiledOnce 走编译快照上的路线预览（缓存命中：不含文档解码）。
// 与生产 PreviewRoute 同序：先按起止图预构建候选图集，再生成问题项与试算。
func previewCompiledOnce(cs *compiledSnapshot, from, to *rcsv1.MapNodeRef,
	mode rcsv1.RoutePreviewMode, vehicleType string, load *rcsv1.RouteLoad) (*rcsv1.PreviewRouteReply, bool, error) {
	reply := &rcsv1.PreviewRouteReply{}
	fromMapID, toMapID := cs.mapIDOf(from), cs.mapIDOf(to)
	cs.prepareRoute(fromMapID, toMapID)
	g := newRouteGraph(cs, mode, vehicleType, load, reply)
	if !cs.hasNode(fromMapID, from.GetNodeId()) {
		return reply, false, fmt.Errorf("起点节点不存在: %s/%s", fromMapID, from.GetNodeId())
	}
	if !cs.hasNode(toMapID, to.GetNodeId()) {
		return reply, false, fmt.Errorf("终点节点不存在: %s/%s", toMapID, to.GetNodeId())
	}
	arcs, ok := shortestPathArcs(g, fromMapID+"/"+from.GetNodeId(), toMapID+"/"+to.GetNodeId())
	reply.Reachable = ok
	reply.DraftRevision = uint64(cs.revision)
	appendRouteSegments(reply, arcs)
	return reply, ok, nil
}

// coldPreviewOnce 模拟新修订首次预览：用给定编译缓存编译快照后立即试算。
func coldPreviewOnce(snap *DraftSnapshot, cache *compileCache, from, to *rcsv1.MapNodeRef,
	mode rcsv1.RoutePreviewMode, vehicleType string, load *rcsv1.RouteLoad) (bool, error) {
	cs := compileSnapshot(snap, cache)
	_, ok, err := previewCompiledOnce(cs, from, to, mode, vehicleType, load)
	return ok, err
}

// prewarmOnce 统计「编译快照 + 后台预热全部图」的端到端成本。
func prewarmOnce(snap *DraftSnapshot, cache *compileCache) error {
	cs := compileSnapshot(snap, cache)
	cs.startPrewarm(0)
	cs.waitPrewarm()
	return nil
}

// prepareRouteOnce 统计候选图集并行建表成本（不预热时跨层首次预览的主要开销）。
func prepareRouteOnce(snap *DraftSnapshot, cache *compileCache, fromMap, toMap string) error {
	cs := compileSnapshot(snap, cache)
	cs.prepareRoute(fromMap, toMap)
	return nil
}

// searchOnlyOnce 在已建表的快照上只做最短路（分项「搜索」口径）。
func searchOnlyOnce(cs *compiledSnapshot, from, to *rcsv1.MapNodeRef,
	mode rcsv1.RoutePreviewMode, vehicleType string, load *rcsv1.RouteLoad) error {
	g := newRouteGraph(cs, mode, vehicleType, load, &rcsv1.PreviewRouteReply{})
	_, ok := shortestPathArcs(g, cs.mapIDOf(from)+"/"+from.GetNodeId(),
		cs.mapIDOf(to)+"/"+to.GetNodeId())
	if !ok {
		return fmt.Errorf("搜索应可达")
	}
	return nil
}

// validateCompiledOnce 走整站校验（复用编译快照与解码结果）。
func validateCompiledOnce(snap *DraftSnapshot, cache *compileCache) *rcsv1.ValidationReport {
	return compileSnapshot(snap, cache).validationReport()
}

// releaseCompileOnce 走当前生产的发布冻结 CPU 段（一次性解码 + 摘要 + 清单编码）。
func releaseCompileOnce(fx *scaleFixture) (int, error) {
	compiled, err := compileReleaseArtifacts("rel-bench", fx.Snap, schemaVersionV1)
	if err != nil {
		return 0, err
	}
	return len(compiled.manifestJSON), nil
}

// diffOnce 走当前生产的差异比较（基线对象集缓存 + 内容摘要快速判等）。
func diffOnce(snap *DraftSnapshot, baseline *diffBaseline) (int, error) {
	summary, err := diffSnapshotObjects(snap, baseline)
	if err != nil {
		return 0, err
	}
	return len(summary.objects) + len(summary.impacts), nil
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
	PeakMB   float64 // 并发场景的堆峰值（单线程场景为保留堆）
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
		PeakMB:   float64(heap.HeapAlloc) / (1 << 20),
	}
}

// runConcurrentScenario 以固定并发执行同一场景，统计分位时延、堆峰值与分配。
func runConcurrentScenario(tb testing.TB, name string, workers, perWorker int, fn func() error) scaleStats {
	tb.Helper()
	if err := fn(); err != nil {
		tb.Fatalf("%s 预热失败: %v", name, err)
	}
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	peak := atomic.Uint64{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peak.Load() {
					peak.Store(ms.HeapAlloc)
				}
			}
		}
	}()

	samples := make([]time.Duration, workers*perWorker)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				start := time.Now()
				if err := fn(); err != nil {
					tb.Errorf("%s 并发执行失败: %v", name, err)
					return
				}
				samples[worker*perWorker+i] = time.Since(start)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	<-done

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	var sum time.Duration
	for _, s := range samples {
		sum += s
	}
	quantile := func(q float64) time.Duration {
		idx := int(float64(len(samples)-1) * q)
		return samples[idx]
	}
	peakBytes := peak.Load()
	if after.HeapAlloc > peakBytes {
		peakBytes = after.HeapAlloc
	}
	return scaleStats{
		Name: name, Iters: len(samples),
		P50: quantile(0.50), P95: quantile(0.95), P99: quantile(0.99),
		Mean:     sum / time.Duration(len(samples)),
		AllocMB:  float64(after.TotalAlloc-before.TotalAlloc) / float64(len(samples)) / (1 << 20),
		AllocNum: float64(after.Mallocs-before.Mallocs) / float64(len(samples)),
		HeapMB:   float64(after.HeapAlloc) / (1 << 20),
		PeakMB:   float64(peakBytes) / (1 << 20),
	}
}

// admissionStats 是准入场景结果：接受请求的分位时延 + 拒绝数/拒绝时延 + 堆峰值。
type admissionStats struct {
	scaleStats
	Rejected  int
	RejectP50 time.Duration
}

// runAdmissionScenario 以固定并发压测准入闸门：拒绝请求立即返回（不计入接受样本），
// 报告接受请求的分位时延、拒绝数与堆峰值，验证超限不会排队拖慢进程。
func runAdmissionScenario(tb testing.TB, name string, gate *previewAdmission, cross bool,
	workers, perWorker int, fn func() error) admissionStats {
	tb.Helper()
	if err := fn(); err != nil {
		tb.Fatalf("%s 预热失败: %v", name, err)
	}
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	peak := atomic.Uint64{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peak.Load() {
					peak.Store(ms.HeapAlloc)
				}
			}
		}
	}()

	var mu sync.Mutex
	accepted := make([]time.Duration, 0, workers*perWorker)
	rejectedLatency := make([]time.Duration, 0, workers*perWorker)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				start := time.Now()
				release, err := gate.enter(cross)
				if err != nil {
					mu.Lock()
					rejectedLatency = append(rejectedLatency, time.Since(start))
					mu.Unlock()
					continue
				}
				if err := fn(); err != nil {
					tb.Errorf("%s 并发执行失败: %v", name, err)
				}
				elapsed := time.Since(start)
				mu.Lock()
				accepted = append(accepted, elapsed)
				mu.Unlock()
				release()
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-done

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	sort.Slice(accepted, func(i, j int) bool { return accepted[i] < accepted[j] })
	sort.Slice(rejectedLatency, func(i, j int) bool { return rejectedLatency[i] < rejectedLatency[j] })
	var sum time.Duration
	for _, s := range accepted {
		sum += s
	}
	quantile := func(q float64) time.Duration {
		if len(accepted) == 0 {
			return 0
		}
		return accepted[int(float64(len(accepted)-1)*q)]
	}
	peakBytes := peak.Load()
	if after.HeapAlloc > peakBytes {
		peakBytes = after.HeapAlloc
	}
	rejectP50 := time.Duration(0)
	if len(rejectedLatency) > 0 {
		rejectP50 = rejectedLatency[len(rejectedLatency)/2]
	}
	return admissionStats{
		scaleStats: scaleStats{
			Name: name, Iters: len(accepted),
			P50: quantile(0.50), P95: quantile(0.95), P99: quantile(0.99),
			Mean:    sum / time.Duration(max(len(accepted), 1)),
			AllocMB: float64(after.TotalAlloc-before.TotalAlloc) / float64(max(len(accepted), 1)) / (1 << 20),
			HeapMB:  float64(after.HeapAlloc) / (1 << 20),
			PeakMB:  float64(peakBytes) / (1 << 20),
		},
		Rejected:  len(rejectedLatency),
		RejectP50: rejectP50,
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

// measureAvg 重复执行场景并返回平均耗时（分项耗时拆解用）。
func measureAvg(tb testing.TB, iters int, fn func() error) time.Duration {
	tb.Helper()
	if err := fn(); err != nil {
		tb.Fatalf("预热失败: %v", err)
	}
	start := time.Now()
	for i := 0; i < iters; i++ {
		if err := fn(); err != nil {
			tb.Fatalf("第 %d 次执行失败: %v", i, err)
		}
	}
	return time.Since(start) / time.Duration(iters)
}

// estimateFootprint 估算已装载快照的常驻内存：编译制品（原始内容、节点表、
// 邻接表、节点索引、约束边）与快照全局节点分块（按 unsafe.Sizeof 结构体大小）。
func estimateFootprint(cs *compiledSnapshot) (artifactMB, snapshotMB float64) {
	seen := make(map[*docArtifact]bool, len(cs.mapOrder))
	artBytes := 0
	for _, id := range cs.mapOrder {
		a := cs.maps[id].artifact
		if a == nil || seen[a] {
			continue
		}
		seen[a] = true
		artBytes += len(a.content)
		artBytes += len(a.nodes) * int(unsafe.Sizeof(compiledNode{}))
		for i := range a.nodes {
			artBytes += len(a.nodes[i].nodeID) + len(a.nodes[i].mapID) + len(a.nodes[i].headings)*8
		}
		arcCap := cap(a.arcData)
		artBytes += arcCap * int(unsafe.Sizeof(compiledArc{}))
		artBytes += len(a.filterEdges) * 120
		artBytes += len(a.index) * 64 // map 桶 + 键字符串头 + int32 的估算
		artBytes += len(a.nodes) * 12 // nodeId 字符串内容估算
	}
	snapBytes := len(cs.mapList) * 64 // 快照仅保留每图编译指针与连接索引，不再复制节点表
	return float64(artBytes) / (1 << 20), float64(snapBytes) / (1 << 20)
}

// TestScaleBenchmarkReport 输出 MAP-009 规模基准表（需 RCS_SCALE_BENCH=1）。
func TestScaleBenchmarkReport(t *testing.T) {
	if os.Getenv("RCS_SCALE_BENCH") != "1" {
		t.Skip("未设置 RCS_SCALE_BENCH=1，跳过规模基准")
	}
	fx, cases := loadScaleFixtures(t)
	var binBytes, jsonBytes int
	for i, d := range fx.Snap.Documents {
		binBytes += len(d.Content)
		jsonBytes += len(fx.Legacy.Documents[i].Content)
	}
	vehicle := "FRONT-FORK"
	load := &rcsv1.RouteLoad{MassKg: proto.Float64(500), WidthM: proto.Float64(1.2),
		LengthM: proto.Float64(2.4), HeightM: proto.Float64(1.8)}

	// 预热编译缓存：上一个修订的全部图已编译，模拟「新修订首次请求」。
	warm := newCompileCache(0)
	prevCS := compileSnapshot(cases.PrevSnap, warm)
	if _, _, err := previewCompiledOnce(prevCS, fx.SameFrom, fx.SameTo,
		rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil); err != nil {
		t.Fatalf("预热同图预览失败: %v", err)
	}
	// 当前修订的常驻快照（热路径：缓存命中）。
	hotCS := compileSnapshot(cases.CurSnap, newCompileCache(0))
	// 已预热快照：编译完成且全部图邻接表由后台预热建好，
	// 新修订首请求只做搜索（预热成本在分项里单独统计）。
	warmedCS := compileSnapshot(cases.CurSnap, newCompileCache(0))
	warmedCS.startPrewarm(0)
	warmedCS.waitPrewarm()

	// 差异基线按需构建（只用于差异场景，避免基准进程长期持有整站副本）。
	var worstBase, prevBase *diffBaseline
	worstBaseOnce, prevBaseOnce := &sync.Once{}, &sync.Once{}
	runs := []struct {
		name  string
		iters int
		fn    func() error
	}{
		{"ValidateDraft（新修订，1 图变更）", 5, func() error {
			scaleSink = validateCompiledOnce(cases.CurSnap, warm.clone())
			return nil
		}},
		{"ValidateDraft（首次整站，空缓存）", 3, func() error {
			scaleSink = validateCompiledOnce(cases.CurSnap, newCompileCache(0))
			return nil
		}},
		{"路线预览-同图-拓扑（新修订首次，不预热）", 40, func() error {
			ok, err := coldPreviewOnce(cases.CurSnap, warm.clone(), fx.SameFrom, fx.SameTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("同图应可达")
			}
			return err
		}},
		{"路线预览-跨图-拓扑（新修订首次，不预热）", 30, func() error {
			ok, err := coldPreviewOnce(cases.CurSnap, warm.clone(), fx.CrossFrom, fx.CrossTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("跨图应可达")
			}
			return err
		}},
		{"路线预览-跨层-通行（新修订首次，不预热）", 30, func() error {
			ok, err := coldPreviewOnce(cases.CurSnap, warm.clone(), fx.FloorFrom, fx.FloorTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
			if err == nil && !ok {
				err = fmt.Errorf("跨层通行应可达")
			}
			return err
		}},
		{"路线预览-同图-拓扑（新修订首次，已预热）", 40, func() error {
			r, ok, err := previewCompiledOnce(warmedCS, fx.SameFrom, fx.SameTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("同图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨图-拓扑（新修订首次，已预热）", 30, func() error {
			r, ok, err := previewCompiledOnce(warmedCS, fx.CrossFrom, fx.CrossTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("跨图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨层-通行（新修订首次，已预热）", 30, func() error {
			r, ok, err := previewCompiledOnce(warmedCS, fx.FloorFrom, fx.FloorTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
			if err == nil && !ok {
				err = fmt.Errorf("跨层通行应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-同图-拓扑（编译缓存命中）", 50, func() error {
			r, ok, err := previewCompiledOnce(hotCS, fx.SameFrom, fx.SameTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("同图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨图-拓扑（编译缓存命中）", 30, func() error {
			r, ok, err := previewCompiledOnce(hotCS, fx.CrossFrom, fx.CrossTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
			if err == nil && !ok {
				err = fmt.Errorf("跨图应可达")
			}
			scaleSink = r
			return err
		}},
		{"路线预览-跨层-通行（编译缓存命中）", 30, func() error {
			r, ok, err := previewCompiledOnce(hotCS, fx.FloorFrom, fx.FloorTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
			if err == nil && !ok {
				err = fmt.Errorf("跨层通行应可达")
			}
			scaleSink = r
			return err
		}},
		{"发布编译与冻结（CPU 段，二进制制品）", 10, func() error {
			n, err := releaseCompileOnce(fx)
			scaleSink = n
			return err
		}},
		{"差异计算（10 图各 1% 变更）", 5, func() error {
			worstBaseOnce.Do(func() { worstBase = newDiffBaselineFromDocuments(buildScaleBaseDocuments(fx)) })
			n, err := diffOnce(cases.CurSnap, worstBase)
			scaleSink = n
			return err
		}},
		{"差异计算（基线=上一修订，1 图变更）", 10, func() error {
			prevBaseOnce.Do(func() {
				docs := make(map[string][]byte, len(cases.PrevSnap.Documents))
				shas := make(map[string]string, len(cases.PrevSnap.Documents))
				for _, d := range cases.PrevSnap.Documents {
					docs[d.DocumentID], shas[d.DocumentID] = d.Content, d.ContentSHA256
				}
				prevBase, _ = buildDiffBaseline(docs, shas)
			})
			n, err := diffOnce(cases.CurSnap, prevBase)
			scaleSink = n
			return err
		}},
	}
	stats := make([]scaleStats, 0, len(runs))
	for _, r := range runs {
		stats = append(stats, runScaleScenario(t, r.name, r.iters, r.fn))
	}
	// 释放差异基线、夹具文档与存量 JSON 副本，避免基准进程常驻多份整站副本
	// 影响后续冷路径与并发场景的 GC 观测（生产进程只保留编译快照与制品缓存）。
	diffObjCount := 0
	if worstBase != nil {
		for _, set := range worstBase.byDoc {
			diffObjCount += len(set)
		}
	}
	worstBase, prevBase = nil, nil
	fx.Docs = nil
	fx.Legacy = nil
	runtime.GC()

	// 分项耗时拆解：新修订同图首次预览 = 快照编译 + 变更图解码建表 + 最短路。
	compileOnly := measureAvg(t, 10, func() error {
		scaleSink = compileSnapshot(cases.CurSnap, warm.clone())
		return nil
	})
	withAdj := measureAvg(t, 10, func() error {
		cs := compileSnapshot(cases.CurSnap, warm.clone())
		cs.ensureMap("M1-HOT")
		scaleSink = cs
		return nil
	})
	// 变更图构建分项：节点表（线格式直读）与邻接表（含限速区域索引）。
	var hotContent []byte
	var hotSHA string
	for _, d := range cases.CurSnap.Documents {
		if d.DocumentID == "M1-HOT" {
			hotContent, hotSHA = d.Content, d.ContentSHA256
		}
	}
	newHot := func() *docArtifact {
		return newDocArtifact(newDocInput("M1-HOT", hotContent, hotSHA,
			rcsv1.DraftDocument_COMPATIBILITY_CURRENT))
	}
	hotNodes := measureAvg(t, 10, func() error {
		a := newHot()
		a.ensureNodes()
		scaleSink = a
		return nil
	})
	hotArcs := measureAvg(t, 10, func() error {
		a := newHot()
		a.ensureArcs()
		scaleSink = a
		return nil
	})
	coldSame := measureAvg(t, 10, func() error {
		if _, err := coldPreviewOnce(cases.CurSnap, warm.clone(), fx.SameFrom, fx.SameTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil); err != nil {
			return err
		}
		return nil
	})
	emptyCompile := measureAvg(t, 3, func() error {
		scaleSink = compileSnapshot(cases.CurSnap, newCompileCache(0))
		return nil
	})
	// 不预热：跨层首次预览在请求内并行构建沿路 10 图邻接表。
	prepareCross := measureAvg(t, 10, func() error {
		return prepareRouteOnce(cases.CurSnap, warm.clone(), "M1-HOT", "M4-B")
	})
	// 预热：编译 + 后台把 10 图全部建好（与请求路径并行，可被下一次修订复用）。
	prewarmCost := measureAvg(t, 10, func() error {
		return prewarmOnce(cases.CurSnap, warm.clone())
	})
	// 已建表快照上的纯搜索成本（区分「建表」与「搜索」两块瓶颈）。
	searchCS := compileSnapshot(cases.CurSnap, newCompileCache(0))
	searchCS.prepareRoute("M1-HOT", "M4-B")
	searchSame := measureAvg(t, 20, func() error {
		return searchOnlyOnce(searchCS, fx.SameFrom, fx.SameTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
	})
	searchCross := measureAvg(t, 20, func() error {
		return searchOnlyOnce(searchCS, fx.FloorFrom, fx.FloorTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
	})

	fmt.Printf("\n## MAP-009 规模基准（种子 %d）\n", scaleSeed)
	fmt.Printf("规模：%d 层 / %d 图 / %d 节点 / %d 有向边；制品 %d bytes（%.1f MiB），存量 JSON %.1f MiB\n\n",
		scaleFloors, scaleMapCount, scaleNodeCount, scaleEdgeCount,
		binBytes, float64(binBytes)/(1<<20), float64(jsonBytes)/(1<<20))
	fmt.Println("| 场景 | 样本 | P50(ms) | P95(ms) | P99(ms) | 平均分配 | 分配次数 | 保留堆(MiB) |")
	fmt.Println("| --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, s := range stats {
		fmt.Printf("| %s | %d | %s | %s | %s | %.1f MiB | %.0f | %.1f |\n",
			s.Name, s.Iters, ms(s.P50), ms(s.P95), ms(s.P99), s.AllocMB, s.AllocNum, s.HeapMB)
	}
	fmt.Println()
	fmt.Println("### 冷路径分项（新修订首次预览）")
	fmt.Printf("- 快照编译（9 图复用 + 1 图元数据扫描）：%s ms\n", ms(compileOnly))
	fmt.Printf("- 变更图节点表（线格式直读 20k 节点）：%s ms\n", ms(hotNodes))
	fmt.Printf("- 变更图邻接表（40k 边并行分片 + 限速索引）：%s ms\n", ms(hotArcs-hotNodes))
	fmt.Printf("- 快照编译 + 变更图解码建表（同图准备）：%s ms\n", ms(withAdj))
	fmt.Printf("- 跨层候选图集并行建表（10 图 / 20 万边，请求内）：%s ms\n", ms(prepareCross))
	fmt.Printf("- 后台预热（编译 + 10 图并行建表，异步）：%s ms\n", ms(prewarmCost))
	fmt.Printf("- 纯搜索（已建表）同图：%s ms；跨层通行：%s ms\n", ms(searchSame), ms(searchCross))
	fmt.Printf("- 完整冷路径（不预热）同图：%s ms（其中搜索 %s ms）\n",
		ms(coldSame), ms(coldSame-withAdj))
	fmt.Printf("- 首次整站快照编译（空缓存，10 图扫描）：%s ms\n", ms(emptyCompile))
	fmt.Println()

	// 服务端缓存内存估算：单修订制品（内容 + 节点表 + 邻接表 + 索引）与快照分块。
	footCS := compileSnapshot(cases.CurSnap, newCompileCache(0))
	for _, id := range footCS.mapOrder {
		footCS.ensureMap(id)
	}
	artifactMB, snapshotMB := estimateFootprint(footCS)

	fmt.Println("### 缓存内存口径（10 万节点/20 万边，实测估算）")
	fmt.Printf("- 单修订编译制品（10 图内容 + 节点表 + 邻接表 + 节点索引）：%.1f MiB\n", artifactMB)
	fmt.Printf("- 单修订快照附加开销：%.2f MiB（只保留每图编译指针与连接索引，不复制节点表）\n", snapshotMB)
	fmt.Printf("- 快照缓存默认 2 修订 ≈ %.0f MiB；上限 8 修订（RCS_MAP_SNAPSHOT_CACHE_ENTRIES=1–8）\n",
		2*(artifactMB+snapshotMB))
	fmt.Printf("- 编译制品缓存默认 24 条 ≈ 2 个修订的 10 图 ≈ %.0f MiB；上限 64 条（RCS_MAP_COMPILE_CACHE_ENTRIES=8–64）\n",
		2*artifactMB)
	fmt.Printf("- 差异基线缓存默认 2 个发布，单条约 %.1f MiB（%d 个对象摘要与对象集，另含解码文档）\n",
		float64(diffObjCount)*120/(1<<20), diffObjCount)
	fmt.Println()

	// 并发场景：8/16 并发同图与跨层，共享同一编译快照（只读），报告时延与堆峰值。
	samePreview := func() error {
		_, ok, err := previewCompiledOnce(hotCS, fx.SameFrom, fx.SameTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
		if err == nil && !ok {
			err = fmt.Errorf("同图应可达")
		}
		return err
	}
	crossPreview := func() error {
		_, ok, err := previewCompiledOnce(hotCS, fx.FloorFrom, fx.FloorTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, vehicle, load)
		if err == nil && !ok {
			err = fmt.Errorf("跨层通行应可达")
		}
		return err
	}
	concurrent := []scaleStats{
		runConcurrentScenario(t, "路线预览-同图（8 并发）", 8, 40, samePreview),
		runConcurrentScenario(t, "路线预览-跨层通行（8 并发）", 8, 20, crossPreview),
		runConcurrentScenario(t, "路线预览-同图（16 并发）", 16, 20, samePreview),
		runConcurrentScenario(t, "路线预览-跨层通行（16 并发）", 16, 10, crossPreview),
	}
	fmt.Println("### 8 / 16 并发基准（共享只读编译快照，无准入）")
	fmt.Println("| 场景 | 样本 | P50(ms) | P95(ms) | P99(ms) | 平均分配 | 堆峰值(MiB) |")
	fmt.Println("| --- | --- | --- | --- | --- | --- | --- |")
	for _, s := range concurrent {
		fmt.Printf("| %s | %d | %s | %s | %s | %.1f MiB | %.1f |\n",
			s.Name, s.Iters, ms(s.P50), ms(s.P95), ms(s.P99), s.AllocMB, s.PeakMB)
	}
	fmt.Println()

	// 准入生效：16 并发下同图上限 8、跨层上限 4，超限请求立即拒绝（不计入接受样本）。
	adm := []admissionStats{
		runAdmissionScenario(t, "同图 16 并发（准入 8）", newPreviewAdmission(8, 4), false, 16, 20, samePreview),
		runAdmissionScenario(t, "跨层 16 并发（准入 4）", newPreviewAdmission(8, 4), true, 16, 10, crossPreview),
	}
	fmt.Println("### 准入生效（16 并发，超限立即拒绝，不产生响应体）")
	fmt.Println("| 场景 | 接受/拒绝 | P50(ms) | P95(ms) | P99(ms) | 拒绝 P50(µs) | 堆峰值(MiB) |")
	fmt.Println("| --- | --- | --- | --- | --- | --- | --- |")
	for _, s := range adm {
		fmt.Printf("| %s | %d/%d | %s | %s | %s | %.0f | %.1f |\n",
			s.Name, s.Iters, s.Rejected, ms(s.P50), ms(s.P95), ms(s.P99),
			float64(s.RejectP50)/float64(time.Microsecond), s.PeakMB)
	}
	fmt.Println()
}

// BenchmarkScaleValidateDraft 整站校验基准（新修订，编译缓存预热）。
func BenchmarkScaleValidateDraft(b *testing.B) {
	_, cases := loadScaleFixtures(b)
	warm := newCompileCache(0)
	scaleSink = compileSnapshot(cases.PrevSnap, warm)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scaleSink = validateCompiledOnce(cases.CurSnap, warm.clone())
	}
}

// BenchmarkScalePreviewSameMap 同图拓扑预览基准（新修订首次，含懒编译）。
func BenchmarkScalePreviewSameMap(b *testing.B) {
	fx, cases := loadScaleFixtures(b)
	warm := newCompileCache(0)
	scaleSink = compileSnapshot(cases.PrevSnap, warm)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = coldPreviewOnce(cases.CurSnap, warm.clone(), fx.SameFrom, fx.SameTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
	}
}

// BenchmarkScalePreviewCrossFloor 跨层通行预览基准（含车型/载荷过滤）。
func BenchmarkScalePreviewCrossFloor(b *testing.B) {
	fx, cases := loadScaleFixtures(b)
	load := &rcsv1.RouteLoad{MassKg: proto.Float64(500)}
	cs := compileSnapshot(cases.CurSnap, newCompileCache(0))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, _, _ := previewCompiledOnce(cs, fx.FloorFrom, fx.FloorTo,
			rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE, "FRONT-FORK", load)
		scaleSink = r
	}
}

// BenchmarkScaleDiff 草稿差异基准（10 图各 1% 变更，基线对象集缓存）。
func BenchmarkScaleDiff(b *testing.B) {
	fx, cases := loadScaleFixtures(b)
	base := newDiffBaselineFromDocuments(buildScaleBaseDocuments(fx))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n, _ := diffOnce(cases.CurSnap, base)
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

// BenchmarkScalePreviewConcurrentSameMap 8 并发同图预览基准。
func BenchmarkScalePreviewConcurrentSameMap(b *testing.B) {
	fx, cases := loadScaleFixtures(b)
	cs := compileSnapshot(cases.CurSnap, newCompileCache(0))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _, _ = previewCompiledOnce(cs, fx.SameFrom, fx.SameTo,
				rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TOPOLOGY, "", nil)
		}
	})
}
