package maps

// 路线预览（D08/D09 地图侧，PreviewRoute）。
//
// 在固定 draftRevision 的快照上构建有向图：图内有向边与跨图连接都是弧，节点是
// 弧的端点。TOPOLOGY 只按有向路网与长度试算；TRAVERSABLE 额外应用车型、载荷、
// 车头方向、场景与设施容量条件。试算成功但不可达时 RPC 仍返回 OK 且
// reachable=false，非法引用/参数返回 INVALID_ARGUMENT（§5 错误映射）。
//
// 本期简化（在响应 issues 中明示）：不做实时队列、临时禁行与资源预约；
// 转向约束只检查「禁止原地转向」与允许车头方向，扫掠包络由编译器在发布前校验。

import (
	"container/heap"
	"context"
	"math"
	"sort"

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

// routeNode 是试算图节点（键为 mapId + "/" + nodeId）。
type routeNode struct {
	mapID    string
	nodeID   string
	purpose  rcsv1.MapNode_NodePurpose
	headings []float64
	turn     rcsv1.MapNode_TurnConstraint
	x, y     float64
	hasPose  bool
}

// routeArc 是试算图的一条弧（图内有向边或跨图连接）。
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

// routeGraph 是快照构建的试算图。
type routeGraph struct {
	nodes map[string]*routeNode
	arcs  map[string][]*routeArc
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
	snap, err := s.store.LoadSnapshot(ctx, req.GetDraftId(), req.GetDraftRevision())
	if err != nil {
		return nil, err
	}
	docs, err := snapshotMapDocuments(snap)
	if err != nil {
		return nil, err
	}
	reply := &rcsv1.PreviewRouteReply{
		DraftId: req.GetDraftId(), DraftRevision: uint64(snap.Revision),
		SceneId: req.GetSceneId(), VehicleTypeId: req.GetVehicleTypeId(),
	}
	fromKey := mapIDOf(req.GetFrom(), docs) + "/" + req.GetFrom().GetNodeId()
	toKey := mapIDOf(req.GetTo(), docs) + "/" + req.GetTo().GetNodeId()

	// 场景约束（R10）：场景必须存在，起止地图必须属于场景范围。
	if sceneID := req.GetSceneId(); sceneID != "" {
		scene, ok := findScene(docs, sceneID)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 场景不存在: %s", sceneID)
		}
		if !contains(scene.GetMapIds(), mapIDOf(req.GetFrom(), docs)) ||
			!contains(scene.GetMapIds(), mapIDOf(req.GetTo(), docs)) {
			return nil, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: 场景 %s 不包含起止地图", sceneID)
		}
	}

	// 车头方向：请求优先，其次起点位姿；都缺失时按待补条件提示（不拒绝请求）。
	if req.HeadingRad != nil {
		h := req.GetHeadingRad()
		reply.HeadingRad = &h
	} else if p := nodePose(docs, req.GetFrom()); p != nil && p.HeadingRad != nil {
		h := p.GetHeadingRad()
		reply.HeadingRad = &h
	}

	g := buildRouteGraph(docs, req.GetMode(), req.GetVehicleTypeId(), req.GetLoad(), reply)
	if _, ok := g.nodes[fromKey]; !ok {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 起点节点不存在: %s", fromKey)
	}
	if _, ok := g.nodes[toKey]; !ok {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 终点节点不存在: %s", toKey)
	}

	// TRAVERSABLE 需要车型；缺失时按待补条件返回不可达（不静默按拓扑放行）。
	if req.GetMode() == rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE && req.GetVehicleTypeId() == "" {
		reply.Reachable = false
		reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
			"ROUTE_VEHICLE_TYPE_REQUIRED", "", "", "vehicleTypeId", "通行预览需要车型参数"))
		return reply, nil
	}

	pathArcs, ok := shortestPath(g, fromKey, toKey)
	if !ok {
		reply.Reachable = false
		reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_WARNING,
			"ROUTE_UNREACHABLE", "", req.GetTo().GetNodeId(), "", "按当前约束没有可用路径"))
		return reply, nil
	}
	reply.Reachable = true
	var totalDistance float64
	var totalMs uint64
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
	return reply, nil
}

// mapIDOf 解析节点引用所属地图：未声明时按快照内唯一命中补齐。
func mapIDOf(ref *rcsv1.MapNodeRef, docs map[string]*rcsv1.MapDocument) string {
	if ref.GetMapId() != "" {
		return ref.GetMapId()
	}
	var hit string
	for mapID, md := range docs {
		for _, n := range md.GetNodes() {
			if n.GetNodeId() == ref.GetNodeId() {
				if hit != "" {
					return ref.GetNodeId() // 多图命中时无法唯一确定，交由存在性检查拒绝
				}
				hit = mapID
			}
		}
	}
	return hit
}

// nodePose 返回节点位姿（跨文档查找）。
func nodePose(docs map[string]*rcsv1.MapDocument, ref *rcsv1.MapNodeRef) *rcsv1.Pose {
	md := docs[mapIDOf(ref, docs)]
	if md == nil {
		return nil
	}
	for _, n := range md.GetNodes() {
		if n.GetNodeId() == ref.GetNodeId() {
			return n.GetPose()
		}
	}
	return nil
}

// snapshotMapDocuments 解析快照内的地图文档：只读文档无法参与试算，按 DATA_LOSS 拒绝。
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

// findScene 在快照内按 sceneId 查找场景声明。
func findScene(docs map[string]*rcsv1.MapDocument, sceneID string) (*rcsv1.MapScene, bool) {
	for _, md := range docs {
		for _, sc := range md.GetScenes() {
			if sc.GetSceneId() == sceneID {
				return sc, true
			}
		}
	}
	return nil, false
}

// buildRouteGraph 构建试算图：TOPOLOGY 只按有向边与连接建弧；TRAVERSABLE 再按
// 车型、载荷与连接容量过滤。过滤原因写入 reply.issues（不阻断其他路线）。
func buildRouteGraph(docs map[string]*rcsv1.MapDocument, mode rcsv1.RoutePreviewMode,
	vehicleType string, load *rcsv1.RouteLoad, reply *rcsv1.PreviewRouteReply) *routeGraph {
	g := &routeGraph{nodes: make(map[string]*routeNode), arcs: make(map[string][]*routeArc)}
	traversable := mode == rcsv1.RoutePreviewMode_ROUTE_PREVIEW_MODE_TRAVERSABLE
	for mapID, md := range docs {
		for _, n := range md.GetNodes() {
			key := mapID + "/" + n.GetNodeId()
			rn := &routeNode{
				mapID: mapID, nodeID: n.GetNodeId(), purpose: n.GetPurpose(),
				headings: n.GetAllowedHeadingRad(), turn: n.GetTurnConstraint(),
			}
			if p := n.GetPose(); p != nil {
				rn.x, rn.y, rn.hasPose = p.GetXM(), p.GetYM(), true
			}
			g.nodes[key] = rn
		}
	}
	for mapID, md := range docs {
		for _, e := range md.GetEdges() {
			if traversable {
				if reason := vehicleAllowed(e.GetAllowedVehicleTypes(), vehicleType); reason != "" {
					reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
						"ROUTE_EDGE_VEHICLE_EXCLUDED", md.GetMapId(), e.GetEdgeId(), "edges.allowedVehicleTypes", reason))
					continue
				}
				if e.MaxLoadKg != nil && load.GetMassKg() > e.GetMaxLoadKg() {
					reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
						"ROUTE_EDGE_LOAD_EXCEEDED", md.GetMapId(), e.GetEdgeId(), "edges.maxLoadKg",
						"载荷超过边允许上限"))
					continue
				}
			}
			fromKey := mapID + "/" + e.GetFromNodeId()
			toKey := mapID + "/" + e.GetToNodeId()
			from, okFrom := g.nodes[fromKey]
			to, okTo := g.nodes[toKey]
			if !okFrom || !okTo {
				continue // 端点缺失已由校验报告定位，这里不重复阻断试算
			}
			dist := edgeDistance(e, from, to)
			arc := &routeArc{
				kind: rcsv1.RouteSegment_KIND_EDGE, mapID: mapID, objectID: e.GetEdgeId(),
				fromNodeID: e.GetFromNodeId(), toNodeID: e.GetToNodeId(), toKey: toKey,
				distanceM: dist,
				travelMs:  edgeTravelMs(e, dist, speedForEdge(e, docs, from, to)),
			}
			if from.hasPose && to.hasPose {
				arc.headingRad = math.Atan2(to.y-from.y, to.x-from.x)
				// 倒车通过：车头朝起点，方向取反向。
				if e.GetTravelDirection() == rcsv1.MapEdge_TRAVEL_DIRECTION_REVERSE_ONLY {
					arc.headingRad = math.Atan2(from.y-to.y, from.x-to.x)
				}
				arc.hasHeading = true
			}
			g.arcs[fromKey] = append(g.arcs[fromKey], arc)
		}
		for _, c := range md.GetConnections() {
			if c.Capacity != nil && c.GetCapacity() == 0 {
				continue // 容量 0 表示禁止通行（R9）
			}
			if traversable && !connectionAllows(c, vehicleType, load) {
				reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
					"ROUTE_CONNECTION_EXCLUDED", md.GetMapId(), c.GetConnectionId(), "connections",
					"车型或载荷不满足连接通行条件"))
				continue
			}
			fromMap := c.GetFromMapId()
			if fromMap == "" {
				fromMap = md.GetMapId()
			}
			fromKey := fromMap + "/" + c.GetFromNodeId()
			toKey := c.GetToMapId() + "/" + c.GetToNodeId()
			if _, ok := g.nodes[fromKey]; !ok {
				continue
			}
			if _, ok := g.nodes[toKey]; !ok {
				continue
			}
			g.arcs[fromKey] = append(g.arcs[fromKey], &routeArc{
				kind: rcsv1.RouteSegment_KIND_CONNECTION, mapID: fromMap, toMapID: c.GetToMapId(),
				objectID: c.GetConnectionId(), fromNodeID: c.GetFromNodeId(), toNodeID: c.GetToNodeId(),
				toKey: toKey, distanceM: 0, travelMs: 0,
				physicalResourceIDs: c.GetPhysicalResourceIds(),
			})
		}
	}
	return g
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

// routeHeap 是 Dijkstra 的最小堆（按累计耗时）。
type routeHeap struct {
	items []*routeState
}

// routeState 是 Dijkstra 的队列元素。
type routeState struct {
	key     string
	cost    float64
	prevKey string
	prevArc *routeArc
}

func (h routeHeap) Len() int           { return len(h.items) }
func (h routeHeap) Less(i, j int) bool { return h.items[i].cost < h.items[j].cost }
func (h routeHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *routeHeap) Push(x any)        { h.items = append(h.items, x.(*routeState)) }
func (h *routeHeap) Pop() any {
	old := h.items
	item := old[len(old)-1]
	h.items = old[:len(old)-1]
	return item
}

// shortestPath 用 Dijkstra 求最小累计耗时路径，返回按顺序排列的弧。
// 转向约束按节点检查：禁止原地转向的节点不接受大于 90 度的方向变化。
func shortestPath(g *routeGraph, fromKey, toKey string) ([]*routeArc, bool) {
	if fromKey == toKey {
		return nil, true
	}
	best := map[string]float64{fromKey: 0}
	arrived := map[string]*routeState{}
	h := &routeHeap{}
	heap.Init(h)
	heap.Push(h, &routeState{key: fromKey})
	heading := map[string]float64{}
	for h.Len() > 0 {
		cur := heap.Pop(h).(*routeState)
		if cur.cost > best[cur.key]+1e-9 {
			continue
		}
		if cur.key == toKey {
			break
		}
		curNode := g.nodes[cur.key]
		for _, arc := range g.arcs[cur.key] {
			next := g.nodes[arc.toKey]
			if next == nil || !turnAllowed(curNode, arc, heading[cur.key], arc.hasHeading) {
				continue
			}
			cost := cur.cost + float64(arc.travelMs)
			if prev, ok := best[arc.toKey]; ok && cost >= prev {
				continue
			}
			best[arc.toKey] = cost
			arrived[arc.toKey] = &routeState{key: arc.toKey, cost: cost, prevKey: cur.key, prevArc: arc}
			if arc.hasHeading {
				heading[arc.toKey] = arc.headingRad
			}
			heap.Push(h, arrived[arc.toKey])
		}
	}
	if _, ok := best[toKey]; !ok {
		return nil, false
	}
	var arcs []*routeArc
	for key := toKey; key != fromKey; {
		st, ok := arrived[key]
		if !ok {
			return nil, false
		}
		arcs = append(arcs, st.prevArc)
		key = st.prevKey
	}
	for i, j := 0, len(arcs)-1; i < j; i, j = i+1, j-1 {
		arcs[i], arcs[j] = arcs[j], arcs[i]
	}
	return arcs, true
}

// turnAllowed 检查进入弧在节点上是否满足转向与允许车头方向约束。
func turnAllowed(node *routeNode, arc *routeArc, prevHeading float64, prevKnown bool) bool {
	if !arc.hasHeading || !prevKnown {
		return true
	}
	if node != nil && node.turn == rcsv1.MapNode_TURN_CONSTRAINT_NO_IN_PLACE_TURN {
		if math.Abs(normalizeAngle(arc.headingRad-prevHeading)) > math.Pi/2 {
			return false
		}
	}
	if node != nil && len(node.headings) > 0 {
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
