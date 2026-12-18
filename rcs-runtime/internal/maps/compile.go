package maps

// 地图快照编译器（MAP-009 规模优化）。
//
// 同一草稿修订的文档内容不可变（store 按修订追加），因此解码结果、节点索引、
// 按图路网与区域空间索引都可以按 (draftId, draftRevision) 复用。本文件提供：
//   - compileSnapshot：按文档内容摘要复用未变更图的编译制品（incremental）；
//   - compiledSnapshot：只读编译快照，含全局节点分块、按图懒构建的邻接表、
//     跨图连接索引与限速区域网格索引；
//   - compiledCache：按修订的有限容量 LRU，避免无限增长。
//
// S2 起文档以 protobuf 二进制保存：快照编译只做轻量元数据扫描，节点/边在首次
// 访问该图时解码（详见 lazydoc.go），校验与发布才做全量解析。
// 约束：不改变 proto 契约与 HTTP/gRPC 行为；只读快照可被并发请求复用，懒构建
// 通过互斥锁串行一次，构建完成后只读。

import (
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// decodedDoc 是单文档解码结果：保留解析错误与兼容性标记，供校验/预览复用。
type decodedDoc struct {
	documentID string
	doc        *rcsv1.DraftDocument
	content    []byte // 原始存储字节（发布制品摘要与版本摘要使用）
	binary     bool   // true=protobuf 二进制，false=存量 JSON
	compat     rcsv1.DraftDocument_Compatibility
	err        error
}

// decodeSnapshotDocs 按快照顺序解码全部文档（校验/发布/差异共享，只解析一次）。
// 解析失败不在此处返回错误，由调用方按语义处理：校验记为阻断问题，
// 路线预览按 DATA_LOSS 拒绝。
func decodeSnapshotDocs(snap *DraftSnapshot) []decodedDoc {
	out := make([]decodedDoc, 0, len(snap.Documents))
	for _, d := range snap.Documents {
		doc, decodedCompat, err := decodeStoredDocument(d.Content, d.DocumentID)
		dd := decodedDoc{
			documentID: d.DocumentID, content: d.Content, binary: !isJSONDocument(d.Content), err: err,
		}
		if err == nil {
			dd.doc = doc
			dd.compat = mergeCompatibility(int32(d.Compatibility), decodedCompat)
		} else {
			dd.compat = rcsv1.DraftDocument_Compatibility(d.Compatibility)
		}
		out = append(out, dd)
	}
	return out
}

// compiledNode 是编译后的节点（全局下标 + 所属图局部下标）。
type compiledNode struct {
	mapID         string
	nodeID        string
	local         int32
	purpose       rcsv1.MapNode_NodePurpose
	headings      []float64
	turn          rcsv1.MapNode_TurnConstraint
	x, y          float64
	hasPose       bool
	headingRad    float64
	hasHeadingRad bool
}

// compiledArc 是编译后的有向弧（图内边），to 为目标节点在图内的局部下标；
// 试算时按所属图的全局起点换算，保证跨修订复用邻接表。
type compiledArc struct {
	to                  int32
	kind                rcsv1.RouteSegment_Kind
	mapID               string
	toMapID             string
	objectID            string
	fromNodeID          string
	toNodeID            string
	distanceM           float64
	travelMs            uint64
	physicalResourceIDs []string
	headingRad          float64
	hasHeading          bool
	allowedVehicles     []string
	maxLoadKg           *float64
}

// compiledMap 是单张图的编译结果：邻接表来自跨修订复用的文档制品。
// 邻接表按 CSR 布局（arcOffsets 前缀和 + arcData 连续数组），避免逐节点切片扩容。
// once 保证同图只构建一次，使预热与请求、并发请求共享同一构建结果。
type compiledMap struct {
	mapID      string
	artifact   *docArtifact
	base       int32 // 全局节点分块起点
	count      int32
	once       sync.Once
	built      atomic.Bool
	arcOffsets []int32
	arcData    []compiledArc
	regions    *regionIndex
}

// filterEdgeRef 记录带通行约束的边，通行预览只扫描这些边生成问题项。
type filterEdgeRef struct {
	mapID string
	edge  *rcsv1.MapEdge
}

// filterConnectionRef 记录带通行约束的连接（即使端点缺失也保留，用于生成排除
// 原因，与旧实现的问题项口径一致）。
type filterConnectionRef struct {
	mapID string
	msg   *rcsv1.MapConnection
}

// compiledSnapshot 是某草稿修订的只读编译快照。
type compiledSnapshot struct {
	draftID  string
	revision int64
	reuse    *compileCache
	arts     []*docArtifact // 与快照文档同序，供校验/发布全量解析

	mapOrder []string
	maps     map[string]*compiledMap
	mapList  []*compiledMap // 与 mapOrder 同序，按 base 二分定位全局下标
	total    int            // 全站节点总数（下标空间大小）

	connsByMap            map[string][]connRecord
	filterableConnections []filterConnectionRef
	scenes                map[string]*rcsv1.MapScene

	// 地图级连接索引（按需构建）：用于按连通性裁剪候选图集与后台预热范围。
	mapLinksOnce sync.Once
	mapLinks     map[string][]string // 源图 → 目标图
	mapLinksRev  map[string][]string // 目标图 → 源图

	// 后台预热：异步构建整站邻接表，失败只留下未构建的图（请求侧仍按需懒构建）。
	prewarmOnce sync.Once
	prewarmDone chan struct{}

	// 搜索缓冲池：复用距离/前驱/队列数组，避免大图每次预览分配数 MiB。
	searchPool sync.Pool

	filterOnce sync.Once
	// filterableEdges 在首次通行预览时装配（需要解码边属性）。
	filterableEdges []filterEdgeRef

	decodedOnce     sync.Once
	decoded         []decodedDoc
	nodeIDOnce      sync.Once
	nodeIDIndex     map[string]string
	validationOnce  sync.Once
	validationCache *rcsv1.ValidationReport
}

// compileSnapshot 编译指定草稿修订的快照：未变更图按内容摘要复用制品。
func compileSnapshot(snap *DraftSnapshot, cache *compileCache) *compiledSnapshot {
	inputs := make([]docInput, len(snap.Documents))
	for i, d := range snap.Documents {
		inputs[i] = newDocInput(d.DocumentID, d.Content, d.ContentSHA256, d.Compatibility)
	}
	return compileInputs(snap.DraftID, snap.Revision, inputs, cache)
}

// compileDocuments 直接从已解码的地图文档编译（单元测试与基准使用，不启用复用）。
func compileDocuments(docs map[string]*rcsv1.MapDocument) *compiledSnapshot {
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	inputs := make([]docInput, 0, len(ids))
	for _, id := range ids {
		raw, err := encodeDraftDocument(&rcsv1.DraftDocument{
			DocumentId: id,
			Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: docs[id]},
		})
		if err != nil {
			continue
		}
		inputs = append(inputs, newDocInput(id, raw, "", rcsv1.DraftDocument_COMPATIBILITY_CURRENT))
	}
	return compileInputs("", 0, inputs, nil)
}

// compileInputs 构建快照：按内容摘要取/建文档制品，划分全局节点分块，
// 建立连接与场景索引（都不依赖节点解码，连接节点在访问时解析）。
func compileInputs(draftID string, revision int64, inputs []docInput, cache *compileCache) *compiledSnapshot {
	cs := &compiledSnapshot{
		draftID: draftID, revision: revision, reuse: cache,
		maps:       make(map[string]*compiledMap, len(inputs)),
		connsByMap: make(map[string][]connRecord, len(inputs)),
		scenes:     make(map[string]*rcsv1.MapScene, 8),
		arts:       make([]*docArtifact, len(inputs)),
	}
	for i, in := range inputs {
		art := cache.get(in.sha256)
		if art == nil {
			art = newDocArtifact(in)
			cache.put(in.sha256, art)
		}
		cs.arts[i] = art
	}

	// 文档以 documentId 顺序折叠：同 mapId 多文档时后者覆盖，保持旧行为。
	byID := make(map[string]*docArtifact, len(cs.arts))
	for _, a := range cs.arts {
		if a.mapID != "" {
			byID[a.mapID] = a
		}
	}
	cs.mapOrder = make([]string, 0, len(byID))
	for id := range byID {
		cs.mapOrder = append(cs.mapOrder, id)
	}
	sort.Strings(cs.mapOrder)

	// 全局节点分块：按地图 ID 稳定排序，分块起点只在本修订内有效。
	// 不复制节点表：全局下标 = base + 图内局部下标，访问时直接读制品节点表。
	base := int32(0)
	for _, id := range cs.mapOrder {
		a := byID[id]
		cm := &compiledMap{mapID: id, artifact: a, base: base, count: int32(a.nodeCount)}
		cs.maps[id] = cm
		cs.mapList = append(cs.mapList, cm)
		base += int32(a.nodeCount)
	}
	cs.total = int(base)

	// 连接与场景索引：来自元数据扫描，端点下标在试算时按图解析。
	for _, id := range cs.mapOrder {
		a := byID[id]
		for _, sc := range a.scenes {
			if _, ok := cs.scenes[sc.GetSceneId()]; !ok {
				cs.scenes[sc.GetSceneId()] = sc
			}
		}
		for _, rec := range a.conns {
			if rec.msg.Capacity != nil && rec.msg.GetCapacity() == 0 {
				continue // 容量 0 表示禁止通行（R9）
			}
			// 带通行约束的连接先登记问题项来源，端点缺失也保留（与旧实现一致）。
			if len(rec.msg.GetAllowedVehicleTypes()) > 0 || len(rec.msg.GetVehicleTypeLimits()) > 0 {
				cs.filterableConnections = append(cs.filterableConnections,
					filterConnectionRef{mapID: rec.fromMapID, msg: rec.msg})
			}
			cs.connsByMap[rec.fromMapID] = append(cs.connsByMap[rec.fromMapID], rec)
		}
	}
	return cs
}

// routeDocumentsError 复刻路线预览的文档门禁：只读文档与损坏文档拒绝试算。
// 只读构造期扫描/解码结果，不触发节点/边载荷解码。
func (cs *compiledSnapshot) routeDocumentsError() error {
	for _, a := range cs.arts {
		err, compat := a.gate()
		if err != nil {
			return status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: %v", err)
		}
		if compat == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
			return status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_READ_ONLY: 文档 %s 为只读，无法参与试算", a.documentID)
		}
	}
	return nil
}

// mapIDOf 解析节点引用所属地图：未声明时按快照内唯一命中补齐。
func (cs *compiledSnapshot) mapIDOf(ref *rcsv1.MapNodeRef) string {
	if ref.GetMapId() != "" {
		return ref.GetMapId()
	}
	if mapID := cs.uniqueMapOfNodeID(ref.GetNodeId()); mapID != "" {
		return mapID
	}
	// 多图命中或不存在：返回 nodeId 复刻旧实现的不可达判定。
	return ref.GetNodeId()
}

// uniqueMapOfNodeID 建立 nodeId → 唯一所属地图索引（按需构建，仅当引用未带
// mapId 时触发；多图命中置空，复刻旧实现语义）。
func (cs *compiledSnapshot) uniqueMapOfNodeID(nodeID string) string {
	cs.nodeIDOnce.Do(func() {
		index := make(map[string]string, 64)
		for _, mapID := range cs.mapOrder {
			a := cs.maps[mapID].artifact
			a.ensureNodes()
			for id := range a.index {
				if prev, ok := index[id]; ok {
					if prev != "" {
						index[id] = ""
					}
					continue
				}
				index[id] = mapID
			}
		}
		cs.nodeIDIndex = index
	})
	return cs.nodeIDIndex[nodeID]
}

// hasNode 判断节点是否存在于指定地图（只建节点索引，不建邻接表）。
func (cs *compiledSnapshot) hasNode(mapID, nodeID string) bool {
	cm := cs.maps[mapID]
	if cm == nil {
		return false
	}
	art := cm.artifact
	art.ensureNodes()
	_, ok := art.index[nodeID]
	return ok
}

// resolveNode 把 mapID/nodeID 解析为全局节点下标（按需装载该图的节点表）。
func (cs *compiledSnapshot) resolveNode(mapID, nodeID string) (int32, bool) {
	cm := cs.ensureMap(mapID)
	if cm == nil {
		return 0, false
	}
	art := cm.artifact
	art.ensureNodes()
	local, ok := art.index[nodeID]
	if !ok || local < 0 || local >= cm.count {
		return 0, false
	}
	return cm.base + local, true
}

// nodePose 返回节点位姿（按编译节点合成，避免为取位姿保留解码文档）。
func (cs *compiledSnapshot) nodePose(ref *rcsv1.MapNodeRef) *rcsv1.Pose {
	cm := cs.maps[cs.mapIDOf(ref)]
	if cm == nil {
		return nil
	}
	art := cm.artifact
	art.ensureNodes()
	local, ok := art.index[ref.GetNodeId()]
	if !ok || int(local) < 0 || int(local) >= len(art.nodes) {
		return nil
	}
	n := &art.nodes[local]
	pose := &rcsv1.Pose{XM: n.x, YM: n.y}
	if n.hasHeadingRad {
		h := n.headingRad
		pose.HeadingRad = &h
	}
	return pose
}

// scene 按 sceneId 返回场景声明（扫描期建立索引）。
func (cs *compiledSnapshot) scene(sceneID string) (*rcsv1.MapScene, bool) {
	sc, ok := cs.scenes[sceneID]
	return sc, ok
}

// ensureFilterable 装配通行预览的问题项来源：只扫描带车型/载荷约束的边与连接，
// 需要边的通行属性，因此首次通行预览时解码全部文档（内容摘要命中时不重复解码）。
// 按图并行扫描：已构建邻接表的图在构建期已顺带收集，不再重复遍历。
func (cs *compiledSnapshot) ensureFilterable() {
	cs.filterOnce.Do(func() {
		parallelFor(len(cs.mapOrder), func(i int) {
			cs.maps[cs.mapOrder[i]].artifact.ensureFilterEdges()
		})
		var edges []filterEdgeRef
		for _, mapID := range cs.mapOrder {
			edges = append(edges, cs.maps[mapID].artifact.filterEdges...)
		}
		cs.filterableEdges = edges
	})
}

// ensureMap 装载指定地图：拷贝节点分块并发布邻接表（首次访问时执行，
// 同图只构建一次；不同图之间可并行构建）。
func (cs *compiledSnapshot) ensureMap(mapID string) *compiledMap {
	cm := cs.maps[mapID]
	if cm == nil || cm.built.Load() {
		return cm
	}
	cm.once.Do(func() {
		if cm.built.Load() {
			return
		}
		art := cm.artifact
		art.ensureArcs()
		cm.arcOffsets = art.arcOffsets
		cm.arcData = art.arcData
		cm.regions = art.regions
		cm.built.Store(true)
	})
	return cm
}

// prepareMaps 并行构建给定地图的邻接表；已构建的图直接跳过。
// 供候选图集预构建与后台预热共用，构建结果由 compiledMap.once 原子发布。
func (cs *compiledSnapshot) prepareMaps(ids []string) {
	pending := make([]string, 0, len(ids))
	for _, id := range ids {
		if cm := cs.maps[id]; cm != nil && !cm.built.Load() {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		return
	}
	parallelFor(len(pending), func(i int) {
		cs.ensureMap(pending[i])
	})
}

// prepareRoute 预构建起止图之间可能经过的候选图集（按地图级连接索引裁剪），
// 使跨图/跨层预览不再在 Dijkstra 展开过程中逐图串行建表。
// 候选集只用于加速：试算仍按需装载，裁剪不影响可达性判定。
func (cs *compiledSnapshot) prepareRoute(fromMap, toMap string) {
	if cs == nil {
		return
	}
	ids := cs.candidateMaps(fromMap, toMap)
	if ids == nil {
		ids = cs.mapOrder
	}
	cs.prepareMaps(ids)
}

// ensureMapLinks 由连接索引（已剔除容量 0）建立地图级有向邻接与反向邻接。
func (cs *compiledSnapshot) ensureMapLinks() {
	cs.mapLinksOnce.Do(func() {
		cs.mapLinks = make(map[string][]string, len(cs.mapOrder))
		cs.mapLinksRev = make(map[string][]string, len(cs.mapOrder))
		for from, recs := range cs.connsByMap {
			for _, rec := range recs {
				if rec.toMapID == "" || rec.toMapID == from {
					continue
				}
				cs.mapLinks[from] = append(cs.mapLinks[from], rec.toMapID)
				cs.mapLinksRev[rec.toMapID] = append(cs.mapLinksRev[rec.toMapID], from)
			}
		}
	})
}

// candidateMaps 返回从起点图到终点图可能经过的地图集合：「起点可达」与
// 「可到达终点」的交集。返回 nil 表示无法裁剪（引用未带地图等），调用方按全站处理。
func (cs *compiledSnapshot) candidateMaps(fromMap, toMap string) []string {
	if fromMap == "" || toMap == "" {
		return nil
	}
	if fromMap == toMap {
		if _, ok := cs.maps[fromMap]; ok {
			return []string{fromMap}
		}
		return nil
	}
	cs.ensureMapLinks()
	fwd := reachableMaps(cs.mapLinks, fromMap)
	bwd := reachableMaps(cs.mapLinksRev, toMap)
	if len(fwd) == 0 || len(bwd) == 0 {
		return nil
	}
	ids := make([]string, 0, len(fwd))
	for id := range fwd {
		if bwd[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// reachableMaps 返回从 start 出发可达的地图集合（含 start）。
func reachableMaps(links map[string][]string, start string) map[string]bool {
	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range links[cur] {
			if seen[next] {
				continue
			}
			seen[next] = true
			queue = append(queue, next)
		}
	}
	return seen
}

// startPrewarm 异步预热邻接表：把新修订首请求的建表成本挪出请求路径。
// limit>0 时只预热节点数最多的前 limit 张图；构建失败不影响请求（懒构建兜底）。
func (cs *compiledSnapshot) startPrewarm(limit int) {
	if cs == nil {
		return
	}
	ids := cs.mapOrder
	if limit > 0 && limit < len(ids) {
		ids = cs.largestMaps(limit)
	}
	cs.prewarmOnce.Do(func() {
		cs.prewarmDone = make(chan struct{})
		done := cs.prewarmDone
		go func() {
			defer close(done)
			cs.prepareMaps(ids)
		}()
	})
}

// waitPrewarm 等待后台预热结束（测试与基准使用；请求路径不等待）。
func (cs *compiledSnapshot) waitPrewarm() {
	if cs == nil || cs.prewarmDone == nil {
		return
	}
	<-cs.prewarmDone
}

// largestMaps 按节点数倒序返回前 limit 张图（稳定按地图 ID 兜底排序）。
func (cs *compiledSnapshot) largestMaps(limit int) []string {
	ids := append([]string(nil), cs.mapOrder...)
	sort.SliceStable(ids, func(i, j int) bool {
		return cs.maps[ids[i]].artifact.nodeCount > cs.maps[ids[j]].artifact.nodeCount
	})
	if limit < len(ids) {
		ids = ids[:limit]
	}
	return ids
}

// nodeAt 按全局下标定位所属图与图内局部下标（地图按 ID 排序，可二分）。
func (cs *compiledSnapshot) nodeAt(global int32) (*compiledMap, int32, bool) {
	lo, hi := 0, len(cs.mapList)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		cm := cs.mapList[mid]
		switch {
		case global < cm.base:
			hi = mid
		case global >= cm.base+cm.count:
			lo = mid + 1
		default:
			return cm, global - cm.base, true
		}
	}
	return nil, 0, false
}

// ensureDecoded 返回全部文档的解码结果：校验/发布/差异需要整站视图时才全量
// 解析（并行解码），不走节点表复用；解码结果只在本次调用内使用，不长期保留。
func (cs *compiledSnapshot) ensureDecoded() []decodedDoc {
	cs.decodedOnce.Do(func() {
		out := make([]decodedDoc, len(cs.arts))
		workers := runtime.GOMAXPROCS(0)
		if workers > len(cs.arts) {
			workers = len(cs.arts)
		}
		if workers < 1 {
			workers = 1
		}
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(start int) {
				defer wg.Done()
				for i := start; i < len(out); i += workers {
					out[i] = cs.arts[i].decodedDoc()
				}
			}(w)
		}
		wg.Wait()
		cs.decoded = out
	})
	return cs.decoded
}

// compileCache 是按文档内容摘要索引的有限容量 LRU：复用解码结果、节点表、
// 邻接表与限速区域索引。默认保存 24 条（10 图站点约 2 个修订的余量）。
type compileCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]*docArtifact
	order   []string
}

// defaultCompileCacheEntries 是单图制品缓存默认条数。
const defaultCompileCacheEntries = 24

// newCompileCache 创建按内容摘要的制品缓存；max<=0 时取默认 24。
func newCompileCache(max int) *compileCache {
	if max <= 0 {
		max = defaultCompileCacheEntries
	}
	return &compileCache{max: max, entries: make(map[string]*docArtifact, max)}
}

// get 取制品并刷新最近使用顺序（nil 缓存直接返回未命中）。
func (c *compileCache) get(sha string) *docArtifact {
	if c == nil || sha == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	art, ok := c.entries[sha]
	if !ok {
		return nil
	}
	for i, k := range c.order {
		if k == sha {
			c.order = append(append(c.order[:i], c.order[i+1:]...), sha)
			break
		}
	}
	return art
}

// put 写入制品并按 LRU 淘汰。
func (c *compileCache) put(sha string, art *docArtifact) {
	if c == nil || art == nil || sha == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[sha]; !ok {
		c.order = append(c.order, sha)
	}
	c.entries[sha] = art
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// clone 复制缓存索引（共享只读制品）：用于模拟「上一个修订已预热、本次修订尚未
// 编译」的冷路径，避免基准在同一制品上重复命中。
func (c *compileCache) clone() *compileCache {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clone := &compileCache{
		max:     c.max,
		entries: make(map[string]*docArtifact, len(c.entries)),
		order:   append([]string(nil), c.order...),
	}
	for k, v := range c.entries {
		clone.entries[k] = v
	}
	return clone
}

// regionIndex 是限速区域的空间网格索引：按包围盒分桶，查询边中点所在网格，
// 只对候选区域做多边形测试。区域多边形与限速语义与 pointInPolygon 完全一致。
type regionIndex struct {
	regions []*rcsv1.MapRegion
	boxes   [][4]float64
	minX    float64
	minY    float64
	cellW   float64
	cellH   float64
	cols    int
	rows    int
	cells   [][]int32
}

// regionGridSize 是空间网格每边桶数（32×32=1024 桶，构建与查询均为常数级）。
const regionGridSize = 32

// buildRegionIndex 为单张图构建限速区域索引；无有效区域时返回 nil。
func buildRegionIndex(md *rcsv1.MapDocument, nodes []compiledNode) *regionIndex {
	if md == nil {
		return nil
	}
	ri := &regionIndex{}
	for _, r := range md.GetRegions() {
		if r.GetKind() != rcsv1.MapRegion_REGION_KIND_SPEED_LIMIT || r.SpeedLimitMps == nil {
			continue
		}
		if len(r.GetPolygon()) < 3 {
			continue
		}
		box := [4]float64{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
		for _, p := range r.GetPolygon() {
			box[0] = math.Min(box[0], p.GetXM())
			box[1] = math.Min(box[1], p.GetYM())
			box[2] = math.Max(box[2], p.GetXM())
			box[3] = math.Max(box[3], p.GetYM())
		}
		ri.regions = append(ri.regions, r)
		ri.boxes = append(ri.boxes, box)
	}
	if len(ri.regions) == 0 {
		return nil
	}
	// 地图范围取节点包围盒；无边或退化时退化为区域包围盒。
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, n := range nodes {
		if !n.hasPose {
			continue
		}
		minX, minY = math.Min(minX, n.x), math.Min(minY, n.y)
		maxX, maxY = math.Max(maxX, n.x), math.Max(maxY, n.y)
	}
	if math.IsInf(minX, 1) {
		minX, minY, maxX, maxY = ri.boxes[0][0], ri.boxes[0][1], ri.boxes[0][2], ri.boxes[0][3]
	}
	for _, b := range ri.boxes {
		minX, minY = math.Min(minX, b[0]), math.Min(minY, b[1])
		maxX, maxY = math.Max(maxX, b[2]), math.Max(maxY, b[3])
	}
	width, height := maxX-minX, maxY-minY
	if width <= 0 {
		width = 1
	}
	if height <= 0 {
		height = 1
	}
	ri.minX, ri.minY = minX, minY
	ri.cols, ri.rows = regionGridSize, regionGridSize
	ri.cellW, ri.cellH = width/float64(ri.cols), height/float64(ri.rows)
	ri.cells = make([][]int32, ri.cols*ri.rows)
	for i, b := range ri.boxes {
		c0, c1 := ri.col(b[0]), ri.col(b[2])
		r0, r1 := ri.row(b[1]), ri.row(b[3])
		for rr := r0; rr <= r1; rr++ {
			for cc := c0; cc <= c1; cc++ {
				idx := rr*ri.cols + cc
				ri.cells[idx] = append(ri.cells[idx], int32(i))
			}
		}
	}
	return ri
}

// col/row 把坐标映射到网格下标（超界时钳制）。
func (ri *regionIndex) col(x float64) int {
	c := int((x - ri.minX) / ri.cellW)
	if c < 0 {
		return 0
	}
	if c >= ri.cols {
		return ri.cols - 1
	}
	return c
}

// row 把 Y 坐标映射到网格行下标（超界时钳制）。
func (ri *regionIndex) row(y float64) int {
	r := int((y - ri.minY) / ri.cellH)
	if r < 0 {
		return 0
	}
	if r >= ri.rows {
		return ri.rows - 1
	}
	return r
}

// speedLimitAt 返回覆盖点的限速区域最小限速（无覆盖返回 0）。
func (ri *regionIndex) speedLimitAt(x, y float64) float64 {
	if ri == nil {
		return 0
	}
	idx := ri.row(y)*ri.cols + ri.col(x)
	limit := 0.0
	for _, rid := range ri.cells[idx] {
		b := ri.boxes[rid]
		if x < b[0] || x > b[2] || y < b[1] || y > b[3] {
			continue
		}
		r := ri.regions[rid]
		if !pointInPolygon(x, y, r.GetPolygon()) {
			continue
		}
		if limit == 0 || r.GetSpeedLimitMps() < limit {
			limit = r.GetSpeedLimitMps()
		}
	}
	return limit
}

// compiledEdgeDistance 与 edgeDistance 同口径，直接读编译节点避免临时对象。
func compiledEdgeDistance(e *rcsv1.MapEdge, from, to *compiledNode) float64 {
	if e.GetLengthM() > 0 {
		return e.GetLengthM()
	}
	if pts := e.GetGeometryPoints(); len(pts) == 4 {
		d := 0.0
		for i := 1; i < len(pts); i++ {
			d += math.Hypot(pts[i].GetXM()-pts[i-1].GetXM(), pts[i].GetYM()-pts[i-1].GetYM())
		}
		return d
	}
	if from.hasPose && to.hasPose {
		return math.Hypot(to.x-from.x, to.y-from.y)
	}
	return 0
}

// compiledSpeedForEdge 按 R8 取边可行速度：显式边限速 > 区域限速（网格索引）>
// roadClass 缺省。与 speedForEdge 结果一致，区别只在区域查询复杂度。
func compiledSpeedForEdge(e *rcsv1.MapEdge, md *rcsv1.MapDocument,
	ri *regionIndex, from, to *compiledNode) float64 {
	if e.SpeedLimitMps != nil && e.GetSpeedLimitMps() > 0 {
		return e.GetSpeedLimitMps()
	}
	if md != nil && ri != nil && from.hasPose && to.hasPose {
		if limit := ri.speedLimitAt((from.x+to.x)/2, (from.y+to.y)/2); limit > 0 {
			return limit
		}
	}
	if e.GetRoadClass() == rcsv1.MapEdge_BRANCH {
		return defaultBranchSpeedMps
	}
	return defaultMainSpeedMps
}

// validationReport 返回缓存的整站校验结果；每次调用刷新校验时间，
// 其余字段对同一修订不可变（快照只读）。
func (cs *compiledSnapshot) validationReport() *rcsv1.ValidationReport {
	cs.validationOnce.Do(func() {
		cs.validationCache = validateDecodedDocs(cs.draftID, cs.revision, cs.ensureDecoded())
	})
	cached := cs.validationCache
	// 不复制 protobuf 消息（含内部锁），按字段重建并刷新校验时间。
	return &rcsv1.ValidationReport{
		DraftId:         cached.GetDraftId(),
		DraftRevision:   cached.GetDraftRevision(),
		Passed:          cached.GetPassed(),
		Issues:          cached.GetIssues(),
		CompilerVersion: cached.GetCompilerVersion(),
		ValidatedAt:     timestamppb.Now(),
	}
}

// compiledCache 是按 (draftId, revision) 索引的有限容量 LRU。
// 单条编译快照包含文档引用、节点分块与连接索引，容量按条数限制，避免多修订堆积。
type compiledCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]*compiledSnapshot
	order   []string
}

// newCompiledCache 创建按修订缓存；max<=0 时取默认 2 个修订。
func newCompiledCache(max int) *compiledCache {
	if max <= 0 {
		max = 2
	}
	return &compiledCache{max: max, entries: make(map[string]*compiledSnapshot, max)}
}

// cacheKey 生成缓存键：站点隔离由 Service 单站点保证，键含草稿与修订。
func cacheKey(draftID string, revision uint64) string {
	return draftID + "@" + itoa(revision)
}

// get 取缓存并刷新最近使用顺序。
func (c *compiledCache) get(key string) *compiledSnapshot {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, ok := c.entries[key]
	if !ok {
		return nil
	}
	for i, k := range c.order {
		if k == key {
			c.order = append(append(c.order[:i], c.order[i+1:]...), key)
			break
		}
	}
	return cs
}

// put 写入缓存并按 LRU 淘汰。
func (c *compiledCache) put(key string, cs *compiledSnapshot) {
	if c == nil || cs == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; !ok {
		c.order = append(c.order, key)
	}
	c.entries[key] = cs
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// itoa 是缓存键用的十进制转换（避免为键引入 strconv 依赖路径）。
func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
