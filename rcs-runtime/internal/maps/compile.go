package maps

// 地图快照编译器（MAP-009 规模优化）。
//
// 同一草稿修订的文档内容不可变（store 按修订追加），因此解码结果、节点索引、
// 按图路网与区域空间索引都可以按 (draftId, draftRevision) 复用。本文件提供：
//   - decodeSnapshotDocs：一次性解码整站文档（替代每次 RPC 重复 protojson 解析）；
//   - compiledSnapshot：只读编译快照，含全局节点表、按图懒构建的邻接表、
//     跨图连接索引与限速区域网格索引；
//   - compiledCache：按修订的有限容量 LRU，避免无限增长。
//
// 约束：不改变 proto 契约与 HTTP/gRPC 行为；只读快照可被并发请求复用，懒构建
// 通过互斥锁串行一次，构建完成后只读。

import (
	"math"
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
	compat     rcsv1.DraftDocument_Compatibility
	err        error
}

// decodeSnapshotDocs 按快照顺序解码全部文档（只解析一次，供校验、预览、
// 发布与差异共享）。解析失败不在此处返回错误，由调用方按语义处理：
// 校验记为阻断问题，路线预览按 DATA_LOSS 拒绝。
func decodeSnapshotDocs(snap *DraftSnapshot) []decodedDoc {
	out := make([]decodedDoc, 0, len(snap.Documents))
	for _, d := range snap.Documents {
		doc, decodedCompat, err := decodeStoredDocument(d.Content, d.DocumentID)
		dd := decodedDoc{documentID: d.DocumentID, content: d.Content, err: err}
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
	key      string
	mapID    string
	nodeID   string
	global   int32
	local    int32
	purpose  rcsv1.MapNode_NodePurpose
	headings []float64
	turn     rcsv1.MapNode_TurnConstraint
	x, y     float64
	hasPose  bool
}

// compiledArc 是编译后的有向弧（图内边或跨图连接），含通行过滤属性。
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

// compiledConnection 是跨图连接弧：保留原消息以复用车型/载荷判定。
type compiledConnection struct {
	from int32
	to   int32
	arc  compiledArc
	msg  *rcsv1.MapConnection
}

// compiledMap 是单张图的编译结果：邻接表在首次访问时构建（按图分区）。
type compiledMap struct {
	mapID   string
	doc     *rcsv1.MapDocument
	start   int32 // 全局节点范围起点
	count   int32
	built   atomic.Bool
	arcs    [][]compiledArc
	regions *regionIndex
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
	decoded  []decodedDoc

	docs     map[string]*rcsv1.MapDocument
	mapOrder []string
	nodes    []compiledNode
	// nodeIndex：mapId/nodeId → 全局下标；nodeIDIndex：nodeId → 唯一所属 mapId
	// （多图命中时置空，复刻旧实现「无法唯一确定则按不存在处理」的语义）。
	nodeIndex   map[string]int32
	nodeIDIndex map[string]string
	maps        map[string]*compiledMap

	connectionsByFrom     map[int32][]*compiledConnection
	connections           []*compiledConnection
	filterableEdges       []filterEdgeRef
	filterableConnections []filterConnectionRef
	scenes                map[string]*rcsv1.MapScene

	mapMu sync.Mutex // 保护按图懒构建（构建完成后只读）

	validationOnce  sync.Once
	validationCache *rcsv1.ValidationReport
}

// compileSnapshot 解码并编译整站快照（首次请求/修订变更时执行）。
func compileSnapshot(snap *DraftSnapshot) *compiledSnapshot {
	return compileDecoded(snap.DraftID, snap.Revision, decodeSnapshotDocs(snap))
}

// compileDocuments 直接从已解码的地图文档编译（单元测试与基准使用）。
func compileDocuments(docs map[string]*rcsv1.MapDocument) *compiledSnapshot {
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	decoded := make([]decodedDoc, 0, len(ids))
	for _, id := range ids {
		decoded = append(decoded, decodedDoc{
			documentID: id, compat: rcsv1.DraftDocument_COMPATIBILITY_CURRENT,
			doc: &rcsv1.DraftDocument{DocumentId: id,
				Content: &rcsv1.DraftDocument_MapDocument{MapDocument: docs[id]}},
		})
	}
	return compileDecoded("", 0, decoded)
}

// compileDecoded 从解码结果构建编译快照：节点表、连接索引与过滤边清单。
func compileDecoded(draftID string, revision int64, decoded []decodedDoc) *compiledSnapshot {
	cs := &compiledSnapshot{
		draftID: draftID, revision: revision, decoded: decoded,
		docs:              make(map[string]*rcsv1.MapDocument, len(decoded)),
		nodeIndex:         make(map[string]int32, 64),
		nodeIDIndex:       make(map[string]string, 64),
		maps:              make(map[string]*compiledMap, len(decoded)),
		connectionsByFrom: make(map[int32][]*compiledConnection, 16),
		scenes:            make(map[string]*rcsv1.MapScene, 8),
	}
	// 文档以 documentId 顺序折叠：同 mapId 多文档时后者覆盖，保持旧行为。
	for _, d := range decoded {
		if d.err != nil || d.doc == nil {
			continue
		}
		md := d.doc.GetMapDocument()
		if md == nil {
			continue
		}
		if md.GetMapId() == "" {
			md.MapId = d.documentID
		}
		cs.docs[md.GetMapId()] = md
	}
	cs.mapOrder = make([]string, 0, len(cs.docs))
	for id := range cs.docs {
		cs.mapOrder = append(cs.mapOrder, id)
	}
	sort.Strings(cs.mapOrder)

	// 全局节点表：按地图 ID 稳定排序，保证跨请求下标一致。
	for _, mapID := range cs.mapOrder {
		md := cs.docs[mapID]
		cm := &compiledMap{mapID: mapID, doc: md, start: int32(len(cs.nodes))}
		for _, n := range md.GetNodes() {
			idx := int32(len(cs.nodes))
			key := mapID + "/" + n.GetNodeId()
			cn := compiledNode{
				key: key, mapID: mapID, nodeID: n.GetNodeId(),
				global: idx, local: idx - cm.start,
				purpose: n.GetPurpose(), headings: n.GetAllowedHeadingRad(),
				turn: n.GetTurnConstraint(),
			}
			if p := n.GetPose(); p != nil {
				cn.x, cn.y, cn.hasPose = p.GetXM(), p.GetYM(), true
			}
			cs.nodes = append(cs.nodes, cn)
			cs.nodeIndex[key] = idx
			if prev, ok := cs.nodeIDIndex[n.GetNodeId()]; ok {
				if prev != "" {
					cs.nodeIDIndex[n.GetNodeId()] = "" // 多图命中：无法唯一确定
				}
			} else {
				cs.nodeIDIndex[n.GetNodeId()] = mapID
			}
		}
		cm.count = int32(len(cs.nodes)) - cm.start
		cs.maps[mapID] = cm

		for _, sc := range md.GetScenes() {
			if _, ok := cs.scenes[sc.GetSceneId()]; !ok {
				cs.scenes[sc.GetSceneId()] = sc
			}
		}
	}

	// 连接与过滤边清单：连接按源节点分组，跨图搜索时直接按全局下标取用。
	for _, mapID := range cs.mapOrder {
		md := cs.docs[mapID]
		for _, c := range md.GetConnections() {
			if c.Capacity != nil && c.GetCapacity() == 0 {
				continue // 容量 0 表示禁止通行（R9）
			}
			// 带通行约束的连接先登记问题项来源，端点缺失也保留（与旧实现一致）。
			if len(c.GetAllowedVehicleTypes()) > 0 || len(c.GetVehicleTypeLimits()) > 0 {
				cs.filterableConnections = append(cs.filterableConnections,
					filterConnectionRef{mapID: md.GetMapId(), msg: c})
			}
			fromMap := c.GetFromMapId()
			if fromMap == "" {
				fromMap = md.GetMapId()
			}
			from, okFrom := cs.nodeIndex[fromMap+"/"+c.GetFromNodeId()]
			to, okTo := cs.nodeIndex[c.GetToMapId()+"/"+c.GetToNodeId()]
			if !okFrom || !okTo {
				continue
			}
			conn := &compiledConnection{
				from: from, to: to, msg: c,
				arc: compiledArc{
					to: to, kind: rcsv1.RouteSegment_KIND_CONNECTION, mapID: fromMap,
					toMapID: c.GetToMapId(), objectID: c.GetConnectionId(),
					fromNodeID: c.GetFromNodeId(), toNodeID: c.GetToNodeId(),
					physicalResourceIDs: c.GetPhysicalResourceIds(),
				},
			}
			cs.connections = append(cs.connections, conn)
			cs.connectionsByFrom[from] = append(cs.connectionsByFrom[from], conn)
		}
		for _, e := range md.GetEdges() {
			if len(e.GetAllowedVehicleTypes()) > 0 || e.MaxLoadKg != nil {
				cs.filterableEdges = append(cs.filterableEdges, filterEdgeRef{mapID: mapID, edge: e})
			}
		}
	}
	return cs
}

// routeDocumentsError 复刻路线预览的文档门禁：只读文档与损坏文档拒绝试算。
func (cs *compiledSnapshot) routeDocumentsError() error {
	for _, d := range cs.decoded {
		if d.err != nil {
			return status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: %v", d.err)
		}
		if d.compat == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
			return status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_READ_ONLY: 文档 %s 为只读，无法参与试算", d.documentID)
		}
	}
	return nil
}

// mapIDOf 解析节点引用所属地图：未声明时按快照内唯一命中补齐。
func (cs *compiledSnapshot) mapIDOf(ref *rcsv1.MapNodeRef) string {
	if ref.GetMapId() != "" {
		return ref.GetMapId()
	}
	if mapID := cs.nodeIDIndex[ref.GetNodeId()]; mapID != "" {
		return mapID
	}
	// 多图命中或不存在：返回 nodeId 复刻旧实现的不可达判定。
	return ref.GetNodeId()
}

// nodePose 返回节点位姿（全局索引查找，替代逐图线性扫描）。
func (cs *compiledSnapshot) nodePose(ref *rcsv1.MapNodeRef) *rcsv1.Pose {
	key := cs.mapIDOf(ref) + "/" + ref.GetNodeId()
	idx, ok := cs.nodeIndex[key]
	if !ok {
		return nil
	}
	md := cs.docs[cs.nodes[idx].mapID]
	if md == nil {
		return nil
	}
	// 位姿体积小，仍从文档读取以保持指针语义与旧实现一致。
	mdNodes := md.GetNodes()
	local := int(cs.nodes[idx].local)
	if local < 0 || local >= len(mdNodes) {
		return nil
	}
	return mdNodes[local].GetPose()
}

// scene 按 sceneId 返回场景声明（编译期建立索引）。
func (cs *compiledSnapshot) scene(sceneID string) (*rcsv1.MapScene, bool) {
	sc, ok := cs.scenes[sceneID]
	return sc, ok
}

// ensureMap 构建指定地图的邻接表（首次访问时执行，之后只读复用）。
func (cs *compiledSnapshot) ensureMap(mapID string) *compiledMap {
	cm := cs.maps[mapID]
	if cm == nil || cm.built.Load() {
		return cm
	}
	cs.mapMu.Lock()
	defer cs.mapMu.Unlock()
	if cm.built.Load() {
		return cm
	}
	// 先完成全部写入，最后以原子置位发布，读者看到 built=true 时数据已就绪。
	n := int(cm.count)
	cm.arcs = make([][]compiledArc, n)
	cm.regions = buildRegionIndex(cm.doc, cs.nodes[cm.start:cm.start+cm.count])
	for _, e := range cm.doc.GetEdges() {
		from, okFrom := cs.nodeIndex[mapID+"/"+e.GetFromNodeId()]
		to, okTo := cs.nodeIndex[mapID+"/"+e.GetToNodeId()]
		if !okFrom || !okTo {
			continue // 端点缺失已由校验报告定位
		}
		fromNode, toNode := &cs.nodes[from], &cs.nodes[to]
		dist := compiledEdgeDistance(e, fromNode, toNode)
		arc := compiledArc{
			to: to, kind: rcsv1.RouteSegment_KIND_EDGE, mapID: mapID, objectID: e.GetEdgeId(),
			fromNodeID: e.GetFromNodeId(), toNodeID: e.GetToNodeId(),
			distanceM: dist,
			travelMs:  edgeTravelMs(e, dist, compiledSpeedForEdge(e, cm.doc, cm.regions, fromNode, toNode)),
			// 通行过滤属性（仅在 TRAVERSABLE 使用）。
			allowedVehicles: e.GetAllowedVehicleTypes(), maxLoadKg: e.MaxLoadKg,
		}
		if fromNode.hasPose && toNode.hasPose {
			arc.headingRad = math.Atan2(toNode.y-fromNode.y, toNode.x-fromNode.x)
			if e.GetTravelDirection() == rcsv1.MapEdge_TRAVEL_DIRECTION_REVERSE_ONLY {
				arc.headingRad = math.Atan2(fromNode.y-toNode.y, fromNode.x-toNode.x)
			}
			arc.hasHeading = true
		}
		cm.arcs[fromNode.local] = append(cm.arcs[fromNode.local], arc)
	}
	cm.built.Store(true)
	return cm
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

// validationReport 返回缓存的整站校验结果；每次调用刷新校验时间，
// 其余字段对同一修订不可变（快照只读）。
func (cs *compiledSnapshot) validationReport() *rcsv1.ValidationReport {
	cs.validationOnce.Do(func() {
		cs.validationCache = validateDecodedDocs(cs.draftID, cs.revision, cs.decoded)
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
// 单条编译快照包含整站解码文档与节点表，容量按条数限制，避免多修订堆积。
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
