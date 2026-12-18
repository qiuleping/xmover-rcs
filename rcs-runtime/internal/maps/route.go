package maps

// 路线预览（D08/D09 地图侧，PreviewRoute）。
//
// 在固定 draftRevision 的快照上试算：图内有向边与跨图连接都是弧，节点是弧的
// 端点。TOPOLOGY 只按有向路网与长度试算；TRAVERSABLE 额外应用车型、载荷、
// 车头方向、场景与设施容量条件。试算成功但不可达时 RPC 仍返回 OK 且
// reachable=false，非法引用/参数返回 INVALID_ARGUMENT（§5 错误映射）。
//
// MAP-009 规模优化：文档解码、全局节点索引与跨图连接在 compiledSnapshot 中按
// 修订复用；单图邻接表按需构建（同图预览只构建热点图），区域限速走空间网格，
// 最短路用全局下标数组与自定义最小堆，避免全量建图与大 map 抖动。

import (
	"context"
	"math"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// defaultMainSpeedMps / defaultBranchSpeedMps 是 roadClass 缺省速度（R8：显式限速 >
// 车型能力 > roadClass；本期地图侧没有车型速度表，按 roadClass 与显式限速取值）。
const (
	defaultMainSpeedMps   = 1.5
	defaultBranchSpeedMps = 1.0
)

// headingToleranceRad 是允许车头方向与进入方向的比较容差（30 度）。
const headingToleranceRad = math.Pi / 6

// routeNode 是试算图节点（键为 mapId + "/" + nodeId），保留给兼容调用方与单测。
type routeNode struct {
	mapID    string
	nodeID   string
	purpose  rcsv1.MapNode_NodePurpose
	headings []float64
	turn     rcsv1.MapNode_TurnConstraint
	x, y     float64
	hasPose  bool
}

// routeArc 是返回给调用方的弧（图内有向边或跨图连接）。
type routeArc struct {
	kind                rcsv1.RouteSegment_Kind
	mapID               string
	toMapID             string
	objectID            string
	fromNodeID          string
	toNodeID            string
	toKey               string
	distanceM           float64
	travelMs            uint64
	physicalResourceIDs []string
	headingRad          float64 // 通过该弧的车头方向（倒车即反向）
	hasHeading          bool
}

// routeGraph 是编译快照上的试算视图：节点索引与邻接表来自 compiledSnapshot。
type routeGraph struct {
	cs          *compiledSnapshot
	nodes       map[string]*routeNode // 兼容旧调用方（buildRouteGraph）时填充
	traversable bool
	vehicleType string
	load        *rcsv1.RouteLoad
	reply       *rcsv1.PreviewRouteReply
}

// PreviewRoute 试算起止节点之间的路线（拓扑或按车型通行），返回分段与估计耗时。
func (s *Service) PreviewRoute(ctx context.Context, req *rcsv1.PreviewRouteRequest) (*rcsv1.PreviewRouteReply, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetMode() == rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: mode 必须为 TOPOLOGY 或 TRAVERSABLE")
	}
	if req.GetFrom() == nil || req.GetTo() == nil ||
		req.GetFrom().GetNodeId() == "" || req.GetTo().GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少起止节点")
	}
	cs, err := s.compiledSnapshotFor(ctx, req.GetDraftId(), req.GetDraftRevision())
	if err != nil {
		return nil, err
	}
	// 只读/损坏文档无法参与试算（与旧快照解析口径一致）。
	if err := cs.routeDocumentsError(); err != nil {
		return nil, err
	}
	reply := &rcsv1.PreviewRouteReply{
		DraftId: req.GetDraftId(), DraftRevision: uint64(cs.revision),
		SceneId: req.GetSceneId(), VehicleTypeId: req.GetVehicleTypeId(),
	}
	fromKey := cs.mapIDOf(req.GetFrom()) + "/" + req.GetFrom().GetNodeId()
	toKey := cs.mapIDOf(req.GetTo()) + "/" + req.GetTo().GetNodeId()

	// 场景约束（R10）：场景必须存在，起止地图必须属于场景范围。
	if sceneID := req.GetSceneId(); sceneID != "" {
		scene, ok := cs.scene(sceneID)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 场景不存在: %s", sceneID)
		}
		if !contains(scene.GetMapIds(), cs.mapIDOf(req.GetFrom())) ||
			!contains(scene.GetMapIds(), cs.mapIDOf(req.GetTo())) {
			return nil, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: 场景 %s 不包含起止地图", sceneID)
		}
	}

	// 车头方向：请求优先，其次起点位姿；都缺失时按待补条件提示（不拒绝请求）。
	if req.HeadingRad != nil {
		h := req.GetHeadingRad()
		reply.HeadingRad = &h
	} else if p := cs.nodePose(req.GetFrom()); p != nil && p.HeadingRad != nil {
		h := p.GetHeadingRad()
		reply.HeadingRad = &h
	}

	g := newRouteGraph(cs, req.GetMode(), req.GetVehicleTypeId(), req.GetLoad(), reply)
	fromMapID, fromNodeID := cs.mapIDOf(req.GetFrom()), req.GetFrom().GetNodeId()
	toMapID, toNodeID := cs.mapIDOf(req.GetTo()), req.GetTo().GetNodeId()
	if !cs.hasNode(fromMapID, fromNodeID) {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 起点节点不存在: %s",
			fromMapID+"/"+fromNodeID)
	}
	if !cs.hasNode(toMapID, toNodeID) {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 终点节点不存在: %s",
			toMapID+"/"+toNodeID)
	}

	// TRAVERSABLE 需要车型；缺失时按待补条件返回不可达（不静默按拓扑放行）。
	if req.GetMode() == rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE && req.GetVehicleTypeId() == "" {
		reply.Reachable = false
		reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
			"ROUTE_VEHICLE_TYPE_REQUIRED", "", "", "vehicleTypeId", "通行预览需要车型参数"))
		return reply, nil
	}

	pathArcs, ok := shortestPathArcs(g, fromKey, toKey)
	if !ok {
		reply.Reachable = false
		reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_WARNING,
			"ROUTE_UNREACHABLE", "", req.GetTo().GetNodeId(), "", "按当前约束没有可用路径"))
		return reply, nil
	}
	reply.Reachable = true
	appendRouteSegments(reply, pathArcs)
	return reply, nil
}

// appendRouteSegments 把编译弧直接写为响应的分段与汇总，避免先生成 routeArc
// 中转对象（长路径下可省去数万次分配）。
func appendRouteSegments(reply *rcsv1.PreviewRouteReply, pathArcs []*compiledArc) {
	var totalDistance float64
	var totalMs uint64
	// 长路径一次分配足够容量，避免分段切片多次扩容复制。
	reply.Segments = make([]*rcsv1.RouteSegment, 0, len(pathArcs))
	for _, arc := range pathArcs {
		reply.Segments = append(reply.Segments, &rcsv1.RouteSegment{
			Kind: arc.kind, MapId: arc.mapID, ToMapId: arc.toMapID, ObjectId: arc.objectID,
			FromNodeId: arc.fromNodeID, ToNodeId: arc.toNodeID,
			DistanceM: arc.distanceM, EstimatedTravelMs: arc.travelMs,
			PhysicalResourceIds: arc.physicalResourceIDs,
		})
		totalDistance += arc.distanceM
		totalMs += arc.travelMs
	}
	reply.DistanceM = totalDistance
	reply.EstimatedTravelMs = totalMs
}

// snapshotMapDocuments 解析快照内的地图文档（保留给差异/导出等非预览路径）。
// 路线预览改走 compiledSnapshot，不再每次重复解析。
func snapshotMapDocuments(snap *DraftSnapshot) (map[string]*rcsv1.MapDocument, error) {
	docs := make(map[string]*rcsv1.MapDocument, len(snap.Documents))
	for _, d := range snap.Documents {
		if d.Compatibility == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
			return nil, status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_READ_ONLY: 文档 %s 为只读，无法参与试算", d.DocumentID)
		}
		doc, _, err := decodeStoredDocument(d.Content, d.DocumentID)
		if err != nil {
			return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: %v", err)
		}
		if md := doc.GetMapDocument(); md != nil {
			if md.GetMapId() == "" {
				md.MapId = d.DocumentID
			}
			docs[md.GetMapId()] = md
		}
	}
	return docs, nil
}

// buildRouteGraph 兼容入口：从已解码文档构建试算图（单元测试与基准使用）。
// 生产路径使用 Service.compiledSnapshotFor 复用编译结果。
func buildRouteGraph(docs map[string]*rcsv1.MapDocument, mode rcsv1.RoutePreviewMode,
	vehicleType string, load *rcsv1.RouteLoad, reply *rcsv1.PreviewRouteReply) *routeGraph {
	return newRouteGraph(compileDocuments(docs), mode, vehicleType, load, reply)
}

// newRouteGraph 在编译快照上建立试算视图；通行模式先按约束生成排除项。
func newRouteGraph(cs *compiledSnapshot, mode rcsv1.RoutePreviewMode,
	vehicleType string, load *rcsv1.RouteLoad, reply *rcsv1.PreviewRouteReply) *routeGraph {
	g := &routeGraph{
		cs: cs, traversable: mode == rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE,
		vehicleType: vehicleType, load: load, reply: reply,
	}
	if g.traversable {
		cs.ensureFilterable()
		g.emitTraversalIssues()
	}
	return g
}

// emitTraversalIssues 只扫描带车型/载荷约束的边与连接，生成与旧实现一致的
// 排除原因（不阻断其他路线）。无约束对象不可能被排除，无需全量扫描。
func (g *routeGraph) emitTraversalIssues() {
	for _, ref := range g.cs.filterableEdges {
		e := ref.edge
		if reason := vehicleAllowed(e.GetAllowedVehicleTypes(), g.vehicleType); reason != "" {
			g.reply.Issues = append(g.reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
				"ROUTE_EDGE_VEHICLE_EXCLUDED", ref.mapID, e.GetEdgeId(), "edges.allowedVehicleTypes", reason))
			continue
		}
		if e.MaxLoadKg != nil && g.load.GetMassKg() > e.GetMaxLoadKg() {
			g.reply.Issues = append(g.reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
				"ROUTE_EDGE_LOAD_EXCEEDED", ref.mapID, e.GetEdgeId(), "edges.maxLoadKg",
				"载荷超过边允许上限"))
		}
	}
	for _, ref := range g.cs.filterableConnections {
		if !connectionAllows(ref.msg, g.vehicleType, g.load) {
			g.reply.Issues = append(g.reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
				"ROUTE_CONNECTION_EXCLUDED", ref.mapID, ref.msg.GetConnectionId(), "connections",
				"车型或载荷不满足连接通行条件"))
		}
	}
}

// arcAllowed 判断图内边在通行模式下是否允许当前车型与载荷。
func (g *routeGraph) arcAllowed(arc *compiledArc) bool {
	if vehicleAllowed(arc.allowedVehicles, g.vehicleType) != "" {
		return false
	}
	if arc.maxLoadKg != nil && g.load.GetMassKg() > *arc.maxLoadKg {
		return false
	}
	return true
}

// vehicleAllowed 判断车型是否可用该边；返回空串表示允许，否则返回原因。
func vehicleAllowed(allowed []string, vehicleType string) string {
	if len(allowed) == 0 || vehicleType == "" {
		return ""
	}
	for _, v := range allowed {
		if v == vehicleType {
			return ""
		}
	}
	return "边不允许车型 " + vehicleType
}

// connectionAllows 判断连接是否允许该车型与载荷（allowedVehicleTypes 与车型限值）。
func connectionAllows(c *rcsv1.MapConnection, vehicleType string, load *rcsv1.RouteLoad) bool {
	if vehicleAllowed(c.GetAllowedVehicleTypes(), vehicleType) != "" {
		return false
	}
	for _, limit := range c.GetVehicleTypeLimits() {
		if limit.GetVehicleTypeId() != vehicleType {
			continue
		}
		if limit.MaxLoadKg != nil && load.GetMassKg() > limit.GetMaxLoadKg() {
			return false
		}
		if limit.MaxWidthM != nil && load.GetWidthM() > limit.GetMaxWidthM() {
			return false
		}
		if limit.MaxLengthM != nil && load.GetLengthM() > limit.GetMaxLengthM() {
			return false
		}
		if limit.MaxHeightM != nil && load.GetHeightM() > limit.GetMaxHeightM() {
			return false
		}
	}
	return true
}

// edgeDistance 计算边的平面长度：优先声明长度，其次几何/位姿直线距离。
func edgeDistance(e *rcsv1.MapEdge, from, to *routeNode) float64 {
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

// speedForEdge 按 R8 取边可行速度：显式边限速 > 区域限速 > roadClass 缺省。
// 保留线性区域扫描版本供单测对照；生产走 compiledSpeedForEdge 的网格索引。
func speedForEdge(e *rcsv1.MapEdge, docs map[string]*rcsv1.MapDocument, from, to *routeNode) float64 {
	if e.SpeedLimitMps != nil && e.GetSpeedLimitMps() > 0 {
		return e.GetSpeedLimitMps()
	}
	if md := docs[from.mapID]; md != nil {
		if region := regionSpeedLimit(md, from, to); region > 0 {
			return region
		}
	}
	if e.GetRoadClass() == rcsv1.MapEdge_BRANCH {
		return defaultBranchSpeedMps
	}
	return defaultMainSpeedMps
}

// regionSpeedLimit 返回覆盖边中点的限速区域的最小限速（无覆盖返回 0）。
func regionSpeedLimit(md *rcsv1.MapDocument, from, to *routeNode) float64 {
	if md == nil || !from.hasPose || !to.hasPose {
		return 0
	}
	mx, my := (from.x+to.x)/2, (from.y+to.y)/2
	limit := 0.0
	for _, r := range md.GetRegions() {
		if r.GetKind() != rcsv1.MapRegion_REGION_KIND_SPEED_LIMIT || r.SpeedLimitMps == nil {
			continue
		}
		if !pointInPolygon(mx, my, r.GetPolygon()) {
			continue
		}
		if limit == 0 || r.GetSpeedLimitMps() < limit {
			limit = r.GetSpeedLimitMps()
		}
	}
	return limit
}

// pointInPolygon 判断点是否在多边形内（射线法，边界按命中处理）。
func pointInPolygon(x, y float64, poly []*rcsv1.MapPoint) bool {
	if len(poly) < 3 {
		return false
	}
	inside := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		xi, yi := poly[i].GetXM(), poly[i].GetYM()
		xj, yj := poly[j].GetXM(), poly[j].GetYM()
		if (yi > y) != (yj > y) && x < (xj-xi)*(y-yi)/(yj-yi)+xi {
			inside = !inside
		}
	}
	return inside
}

// edgeTravelMs 估算通行耗时：显式 nominalTravelMs 只作估计回退，否则按距离/速度。
func edgeTravelMs(e *rcsv1.MapEdge, distanceM, speedMps float64) uint64 {
	if e.GetNominalTravelMs() > 0 {
		return uint64(e.GetNominalTravelMs())
	}
	if speedMps <= 0 {
		return 0
	}
	return uint64(distanceM / speedMps * 1000)
}

// routeQueue 是 Dijkstra 的最小堆（按累计耗时），使用值元素与手工下沉，
// 避免 container/heap 的接口装箱与逐元素指针分配。
type routeQueueItem struct {
	idx  int32
	cost float64
}

// routeQueue 是二叉最小堆。
type routeQueue struct {
	items []routeQueueItem
}

// push 入堆并上浮。
func (q *routeQueue) push(idx int32, cost float64) {
	q.items = append(q.items, routeQueueItem{idx: idx, cost: cost})
	i := len(q.items) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if q.items[parent].cost <= q.items[i].cost {
			break
		}
		q.items[parent], q.items[i] = q.items[i], q.items[parent]
		i = parent
	}
}

// pop 弹出最小元素并下沉。
func (q *routeQueue) pop() (int32, float64) {
	root := q.items[0]
	last := len(q.items) - 1
	q.items[0] = q.items[last]
	q.items = q.items[:last]
	i := 0
	for {
		left, right := 2*i+1, 2*i+2
		small := i
		if left < last && q.items[left].cost < q.items[small].cost {
			small = left
		}
		if right < last && q.items[right].cost < q.items[small].cost {
			small = right
		}
		if small == i {
			break
		}
		q.items[small], q.items[i] = q.items[i], q.items[small]
		i = small
	}
	return root.idx, root.cost
}

// shortestPath 用 Dijkstra 求最小累计耗时路径，返回按顺序排列的弧（兼容入口：
// 单测与外部调用方使用）。生产预览走 shortestPathArcs 以避免中转对象。
func shortestPath(g *routeGraph, fromKey, toKey string) ([]*routeArc, bool) {
	compiled, ok := shortestPathArcs(g, fromKey, toKey)
	if !ok {
		return nil, false
	}
	arcs := make([]*routeArc, len(compiled))
	for i, pa := range compiled {
		arcs[i] = &routeArc{
			kind: pa.kind, mapID: pa.mapID, toMapID: pa.toMapID, objectID: pa.objectID,
			fromNodeID: pa.fromNodeID, toNodeID: pa.toNodeID, distanceM: pa.distanceM,
			travelMs: pa.travelMs, physicalResourceIDs: pa.physicalResourceIDs,
			headingRad: pa.headingRad, hasHeading: pa.hasHeading,
		}
	}
	return arcs, true
}

// shortestPathArcs 用 Dijkstra 求最小累计耗时路径，返回按顺序排列的编译弧。
// 转向约束按节点检查：禁止原地转向的节点不接受大于 90 度的方向变化。
// 单图邻接表按需装载（跨修订复用），跨图通过连接索引继续扩展；邻接表的目标
// 下标是图内局部下标，按所属图的全局分块起点换算。
func shortestPathArcs(g *routeGraph, fromKey, toKey string) ([]*compiledArc, bool) {
	cs := g.cs
	if cs == nil {
		return nil, false
	}
	fromMapID, fromNodeID := splitNodeKey(fromKey)
	toMapID, toNodeID := splitNodeKey(toKey)
	from, okFrom := cs.resolveNode(fromMapID, fromNodeID)
	to, okTo := cs.resolveNode(toMapID, toNodeID)
	if !okFrom || !okTo {
		return nil, false
	}
	if from == to {
		return nil, true
	}
	n := cs.total
	const inf = math.MaxFloat64 / 4
	dist := make([]float64, n)
	for i := range dist {
		dist[i] = inf
	}
	prev := make([]int32, n)
	for i := range prev {
		prev[i] = -1
	}
	prevArc := make([]*compiledArc, n)
	heading := make([]float64, n)
	headingKnown := make([]bool, n)
	visited := make([]bool, n)
	dist[from] = 0
	q := routeQueue{items: make([]routeQueueItem, 0, 64)}
	q.push(from, 0)

	for len(q.items) > 0 {
		cur, cost := q.pop()
		if visited[cur] {
			continue
		}
		visited[cur] = true
		if cur == to {
			break
		}
		cm, local, ok := cs.nodeAt(cur)
		if !ok {
			continue
		}
		cm = cs.ensureMap(cm.mapID)
		if cm == nil || int(local) >= len(cm.artifact.nodes) {
			continue
		}
		node := &cm.artifact.nodes[local]
		if cm != nil {
			start, end := cm.arcOffsets[local], cm.arcOffsets[local+1]
			arcs := cm.arcData[start:end]
			for i := range arcs {
				arc := &arcs[i]
				if !turnAllowedCompiled(node, arc, heading[cur], headingKnown[cur]) {
					continue
				}
				if g.traversable && !g.arcAllowed(arc) {
					continue
				}
				next := cost + float64(arc.travelMs)
				target := cm.base + arc.to
				if next >= dist[target] {
					continue
				}
				dist[target] = next
				prev[target] = cur
				prevArc[target] = arc
				if arc.hasHeading {
					heading[target] = arc.headingRad
					headingKnown[target] = true
				}
				q.push(target, next)
			}
		}
		for _, conn := range cs.connsByMap[node.mapID] {
			if conn.fromNodeID != node.nodeID {
				continue
			}
			if g.traversable && !connectionAllows(conn.msg, g.vehicleType, g.load) {
				continue
			}
			target, ok := cs.resolveNode(conn.toMapID, conn.toNodeID)
			if !ok || cost >= dist[target] {
				continue
			}
			arc := &compiledArc{
				to: target, kind: rcsv1.RouteSegment_KIND_CONNECTION, mapID: node.mapID,
				toMapID: conn.toMapID, objectID: conn.msg.GetConnectionId(),
				fromNodeID: conn.fromNodeID, toNodeID: conn.toNodeID,
				physicalResourceIDs: conn.msg.GetPhysicalResourceIds(),
			}
			dist[target] = cost
			prev[target] = cur
			prevArc[target] = arc
			q.push(target, cost)
		}
	}
	if dist[to] == inf {
		return nil, false
	}
	var arcs []*compiledArc
	for key := to; key != from; {
		pa := prevArc[key]
		if pa == nil {
			return nil, false
		}
		arcs = append(arcs, pa)
		key = prev[key]
		if key < 0 {
			return nil, false
		}
	}
	for i, j := 0, len(arcs)-1; i < j; i, j = i+1, j-1 {
		arcs[i], arcs[j] = arcs[j], arcs[i]
	}
	return arcs, true
}

// splitNodeKey 把 "mapId/nodeId" 拆成地图与节点；无分隔符时地图为空。
func splitNodeKey(key string) (string, string) {
	if i := strings.IndexByte(key, '/'); i >= 0 {
		return key[:i], key[i+1:]
	}
	return "", key
}

// turnAllowedCompiled 检查进入弧在节点上是否满足转向与允许车头方向约束。
func turnAllowedCompiled(node *compiledNode, arc *compiledArc, prevHeading float64, prevKnown bool) bool {
	if !arc.hasHeading || !prevKnown {
		return true
	}
	if node.turn == rcsv1.MapNode_TURN_CONSTRAINT_NO_IN_PLACE_TURN {
		if math.Abs(normalizeAngle(arc.headingRad-prevHeading)) > math.Pi/2 {
			return false
		}
	}
	if len(node.headings) > 0 {
		for _, allowed := range node.headings {
			if math.Abs(normalizeAngle(arc.headingRad-allowed)) <= headingToleranceRad {
				return true
			}
		}
		return false
	}
	return true
}

// normalizeAngle 把角度归一化到 (-π, π]。
func normalizeAngle(a float64) float64 {
	for a > math.Pi {
		a -= 2 * math.Pi
	}
	for a <= -math.Pi {
		a += 2 * math.Pi
	}
	return a
}

// sortedMapIDs 返回快照地图 ID 的稳定排序（差异与诊断输出顺序确定）。
func sortedMapIDs(docs map[string]*rcsv1.MapDocument) []string {
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
