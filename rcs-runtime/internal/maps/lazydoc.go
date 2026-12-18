package maps

// 文档级懒解析与跨修订复用（MAP-009 S2）。
//
// 草稿与发布快照的文档以 protobuf 二进制保存（存量 JSON 兼容读取）。路线预览只需
// 涉及图的节点/边与连接索引，因此编译快照先做轻量元数据扫描（mapId、节点数、
// 连接、场景），节点与边在首次访问该图时完整解码；未被访问的图不付出解码成本。
// 文档内容摘要相同的图跨修订复用解码结果、节点表、邻接表与限速区域索引。
//
// 内存口径：制品只长期保留原始内容（二进制字节）、编译节点表、节点索引与邻接表；
// 解码后的 protobuf 文档在完成节点/邻接表构建后释放，校验/差异需要时按需重新
// 解码，避免整站 protobuf 对象常驻。制品内的下标一律是图内局部下标，全局起点由
// 每个修订的快照分配，因此同一制品可被多个修订同时引用。

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// MapDocument / DraftDocument 的字段号（与 proto/rcs/v1/release.proto 一致）：
// 扫描只按字段号跳读，不依赖生成代码的结构布局。
const (
	draftDocumentMapDocumentField = 2
	mapDocumentIDField            = 1
	mapDocumentNodesField         = 6
	mapDocumentConnectionsField   = 9
	mapDocumentScenesField        = 12
	mapDocumentSchemaField        = 13
)

// docInput 是待编译的文档输入（快照读取结果）。
type docInput struct {
	documentID          string
	content             []byte
	sha256              string
	storedCompatibility rcsv1.DraftDocument_Compatibility
}

// newDocInput 归一化文档输入：缺失摘要时按内容计算（存量行未记录摘要）。
func newDocInput(documentID string, content []byte, sha string,
	compat rcsv1.DraftDocument_Compatibility) docInput {
	if sha == "" {
		sum := sha256.Sum256(content)
		sha = hex.EncodeToString(sum[:])
	}
	return docInput{documentID: documentID, content: content, sha256: sha,
		storedCompatibility: compat}
}

// connRecord 是扫描阶段保留的连接声明：节点下标在访问时按所属图懒解析，
// 因此连接索引不依赖整站节点解码。
type connRecord struct {
	fromMapID  string
	fromNodeID string
	toMapID    string
	toNodeID   string
	msg        *rcsv1.MapConnection
}

// docArtifact 是单文档编译制品：按内容摘要跨修订复用节点表、邻接表与限速区域索引。
// scanErr/compat 在构造期确定后只读；解码与建表由 mu 串行一次。
type docArtifact struct {
	documentID          string
	content             []byte
	sha256              string
	binary              bool
	storedCompatibility rcsv1.DraftDocument_Compatibility

	scanErr   error                             // 构造期扫描/解码错误（不可变）
	compat    rcsv1.DraftDocument_Compatibility // 构造期兼容性判定（不可变）
	mapID     string                            // 所属地图（空=非地图文档）
	nodeCount int                               // 节点数（扫描计数，用于全局分块）
	edgeCount int                               // 边数（扫描计数，用于邻接表预分配）
	conns     []connRecord                      // 文档声明的连接
	scenes    []*rcsv1.MapScene                 // 文档声明的场景

	mu          sync.Mutex
	nodesReady  bool
	nodes       []compiledNode   // 图内局部下标
	index       map[string]int32 // nodeId → 局部下标
	filterReady bool
	filterEdges []filterEdgeRef // 带通行约束的边（TRAVERSABLE 问题项来源）

	built      atomic.Bool
	arcOffsets []int32       // CSR 前缀和（len(nodes)+1）
	arcData    []compiledArc // 连续弧数组（局部目标下标）
	regions    *regionIndex
	mdRaw      []byte // 二进制 MapDocument 原始字节（线格式直读用，空=不可用）
}

// arcPart 是待归位的弧：源节点局部下标 + 弧本体（并行分片的中间结果）。
type arcPart struct {
	from int32
	arc  compiledArc
}

// arcSource 是线格式单次扫描的结果：边消息字节视图与区域消息。
// 一次扫描同时取出边与区域，避免为建邻接表和限速索引各遍历一遍整站文档。
type arcSource struct {
	edges   [][]byte
	regions []*rcsv1.MapRegion
}

// assembleArcs 把弧按源节点归位为 CSR 布局。parts 按文档内边序号分片
// （串行构建时为单分片），按分片顺序合并即保持同源边的文档顺序，结果与串行一致；
// 弧数组按有效弧数一次预分配，不做扩容拷贝。
func assembleArcs(nodeCount int, parts [][]arcPart) ([]int32, []compiledArc) {
	offsets := make([]int32, nodeCount+1)
	for _, part := range parts {
		for i := range part {
			offsets[part[i].from+1]++
		}
	}
	for i := 1; i < len(offsets); i++ {
		offsets[i] += offsets[i-1]
	}
	data := make([]compiledArc, offsets[nodeCount])
	cursor := make([]int32, nodeCount)
	copy(cursor, offsets[:nodeCount])
	for _, part := range parts {
		for i := range part {
			p := &part[i]
			data[cursor[p.from]] = p.arc
			cursor[p.from]++
		}
	}
	return offsets, data
}

// disableWireDecode 仅供测试：置 true 时强制走 protobuf 解码路径，
// 用于验证线格式直读与解码结果一致（生产恒为 false）。
var disableWireDecode bool

// newDocArtifact 构造文档制品：二进制走元数据扫描（不解析节点/边），存量 JSON
// 解析一次以取得元数据（不长期保留解码文档）。
func newDocArtifact(in docInput) *docArtifact {
	a := &docArtifact{documentID: in.documentID, content: in.content, sha256: in.sha256,
		binary: !isJSONDocument(in.content), storedCompatibility: in.storedCompatibility,
		compat: rcsv1.DraftDocument_COMPATIBILITY_CURRENT}
	if a.binary {
		if err := a.scanBinary(); err != nil {
			a.scanErr = err
		}
		return a
	}
	if err := a.metadataFromJSON(); err != nil {
		a.scanErr = err
	}
	return a
}

// metadataFromJSON 解析存量 JSON 制品取得元数据（mapId/节点数/连接/场景）。
func (a *docArtifact) metadataFromJSON() error {
	doc, compat, err := decodeStoredDocument(a.content, a.documentID)
	if err != nil {
		return err
	}
	a.compat = mergeCompatibility(int32(a.storedCompatibility), compat)
	a.applyMetadata(doc)
	return nil
}

// applyMetadata 从解码文档提取编译元数据（mapId 缺省为 documentId）。
func (a *docArtifact) applyMetadata(doc *rcsv1.DraftDocument) {
	md := doc.GetMapDocument()
	if md == nil {
		return
	}
	if md.GetMapId() == "" {
		md.MapId = a.documentID
	}
	a.mapID = md.GetMapId()
	a.nodeCount = len(md.GetNodes())
	a.edgeCount = len(md.GetEdges())
	a.conns = a.conns[:0]
	for _, c := range md.GetConnections() {
		a.conns = append(a.conns, connRecord{msg: c})
	}
	normalizeConnRecords(a.conns, a.mapID)
	a.scenes = md.GetScenes()
}

// scanBinary 只读 protobuf 线格式：拆 DraftDocument 信封取 mapDocument 字节，
// 再按字段号收集 mapId、节点计数、连接与场景；节点/边载荷整段跳过。
func (a *docArtifact) scanBinary() error {
	var mdRaw []byte
	envelope := false
	if err := walkWireFields(a.content, func(num protowire.Number, typ protowire.Type, val []byte) error {
		if num == draftDocumentMapDocumentField && typ == protowire.BytesType {
			mdRaw = val
			envelope = true
		}
		return nil
	}); err != nil {
		return err
	}
	if !envelope {
		// 无地图文档（外设配置/流程/策略）或非本服务写入的裸文档：不参与路网编译。
		return nil
	}
	a.mdRaw = mdRaw
	schemaVersion := ""
	err := walkWireFields(mdRaw, func(num protowire.Number, typ protowire.Type, val []byte) error {
		switch num {
		case mapDocumentIDField:
			if typ == protowire.BytesType {
				a.mapID = string(val)
			}
		case mapDocumentNodesField:
			a.nodeCount++
		case mapDocumentEdgesField:
			a.edgeCount++
		case mapDocumentConnectionsField:
			var c rcsv1.MapConnection
			if err := proto.Unmarshal(val, &c); err != nil {
				return err
			}
			a.conns = append(a.conns, connRecord{msg: &c})
		case mapDocumentScenesField:
			var s rcsv1.MapScene
			if err := proto.Unmarshal(val, &s); err != nil {
				return err
			}
			a.scenes = append(a.scenes, &s)
		case mapDocumentSchemaField:
			if typ == protowire.BytesType {
				schemaVersion = string(val)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if a.mapID == "" {
		a.mapID = a.documentID
	}
	normalizeConnRecords(a.conns, a.mapID)
	if schemaVersion > supportedSchemaVersion {
		a.compat = rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY
	}
	a.compat = mergeCompatibility(int32(a.storedCompatibility), a.compat)
	return nil
}

// walkWireFields 顺序遍历 protobuf 字段：visit 收到字段号、类型与字节型取值
// （非字节型为空），其余载荷按线格式长度跳过。
func walkWireFields(b []byte, visit func(num protowire.Number, typ protowire.Type, val []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var val []byte
		if typ == protowire.BytesType {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			val = v
			b = b[n:]
		} else {
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			b = b[n:]
		}
		if err := visit(num, typ, val); err != nil {
			return err
		}
	}
	return nil
}

// normalizeConnRecords 归一化连接声明：未声明源图时归到所属文档地图，
// 目标/源节点引用保持原样（节点下标在访问时解析）。
func normalizeConnRecords(conns []connRecord, mapID string) {
	for i := range conns {
		c := conns[i].msg
		fromMap := c.GetFromMapId()
		if fromMap == "" {
			fromMap = mapID
		}
		conns[i].fromMapID = fromMap
		conns[i].fromNodeID = c.GetFromNodeId()
		conns[i].toMapID = c.GetToMapId()
		conns[i].toNodeID = c.GetToNodeId()
	}
}

// gate 返回路线预览的文档门禁信息：结构/解码错误与兼容性标记（只读拒绝试算）。
func (a *docArtifact) gate() (error, rcsv1.DraftDocument_Compatibility) {
	return a.scanErr, a.compat
}

// decodeForRead 返回完整解码结果（校验/发布/差异使用）：二进制每次按内容解码，
// 不长期保留 protobuf 文档；存量 JSON 构造期已解析，可直接复用元数据。
func (a *docArtifact) decodeForRead() (*rcsv1.DraftDocument, rcsv1.DraftDocument_Compatibility, error) {
	if a.scanErr != nil {
		return nil, a.compat, a.scanErr
	}
	doc, _, err := decodeStoredDocument(a.content, a.documentID)
	if err != nil {
		return nil, a.compat, err
	}
	if md := doc.GetMapDocument(); md != nil && md.GetMapId() == "" {
		md.MapId = a.documentID
	}
	return doc, a.compat, nil
}

// decodedDoc 把制品转为校验/发布使用的解码结果（每次按内容解码）。
func (a *docArtifact) decodedDoc() decodedDoc {
	doc, compat, err := a.decodeForRead()
	return decodedDoc{
		documentID: a.documentID, doc: doc, content: a.content,
		compat: compat, err: err, binary: a.binary,
	}
}

// ensureNodes 构建节点表与节点索引（含带约束边清单），只执行一次。
func (a *docArtifact) ensureNodes() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prepareLocked(false)
}

// ensureArcs 构建节点表、邻接表与限速区域索引：按图执行一次，跨修订直接复用。
func (a *docArtifact) ensureArcs() {
	if a.built.Load() {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prepareLocked(true)
}

// prepareLocked 在持有 mu 时完成节点表（可选邻接表）构建。
// 二进制制品优先按线格式直读，避免为 10 万节点/20 万边创建 protobuf 对象；
// 直读失败或存量 JSON 时回退到完整解码。
func (a *docArtifact) prepareLocked(withArcs bool) {
	needNodes := !a.nodesReady
	needArcs := withArcs && !a.built.Load()
	if !needNodes && !needArcs {
		return
	}
	if a.scanErr != nil {
		a.nodesReady = true
		a.built.Store(true)
		return
	}
	if a.binary && !disableWireDecode && a.mdRaw != nil {
		if err := a.buildFromWireLocked(needNodes, needArcs); err == nil {
			return
		}
		// 线格式直读失败：回退到解码路径（节点表可能已建好，只补缺失部分）。
	}
	doc, _, err := decodeStoredDocument(a.content, a.documentID)
	if err != nil {
		a.scanErr = err
		a.nodesReady = true
		a.built.Store(true)
		return
	}
	md := doc.GetMapDocument()
	if md == nil {
		a.nodesReady = true
		a.built.Store(true)
		return
	}
	if md.GetMapId() == "" {
		md.MapId = a.documentID
	}
	if !a.nodesReady {
		a.buildNodesLocked(md)
	}
	if withArcs && !a.built.Load() {
		a.buildArcsLocked(md)
	}
}

// ensureFilterEdges 收集带车型/载荷约束的边（通行预览问题项来源，按图一次）。
// 线格式只读取约束字段（edgeId/allowedVehicleTypes/maxLoadKg），不为整条边建消息。
func (a *docArtifact) ensureFilterEdges() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.filterReady {
		return
	}
	if a.scanErr != nil {
		a.filterReady = true
		return
	}
	if a.binary && !disableWireDecode && a.mdRaw != nil {
		var edges []filterEdgeRef
		err := walkWireValues(a.mdRaw, func(num protowire.Number, typ protowire.Type,
			varint uint64, fixed64 uint64, bytesVal []byte) error {
			if num != mapDocumentEdgesField || typ != protowire.BytesType {
				return nil
			}
			edge, err := parseWireFilterEdge(bytesVal)
			if err != nil || edge == nil {
				return err
			}
			edges = append(edges, filterEdgeRef{mapID: a.mapID, edge: edge})
			return nil
		})
		if err == nil {
			a.filterEdges, a.filterReady = edges, true
			return
		}
	}
	// 回退：解码路径逐边收集（存量 JSON 或线格式异常）。
	doc, _, err := decodeStoredDocument(a.content, a.documentID)
	if err != nil {
		a.filterReady = true
		return
	}
	md := doc.GetMapDocument()
	if md == nil {
		a.filterReady = true
		return
	}
	edges := make([]filterEdgeRef, 0, 8)
	for _, e := range md.GetEdges() {
		if len(e.GetAllowedVehicleTypes()) > 0 || e.MaxLoadKg != nil {
			edges = append(edges, filterEdgeRef{mapID: a.mapID, edge: e})
		}
	}
	a.filterEdges, a.filterReady = edges, true
}

// parseWireFilterEdge 只读取通行判定字段：edgeId(1)、allowedVehicleTypes(7)、
// maxLoadKg(9)；无约束时返回 nil（不需要登记问题项）。
func parseWireFilterEdge(val []byte) (*rcsv1.MapEdge, error) {
	edge := &rcsv1.MapEdge{}
	err := walkWireValues(val, func(num protowire.Number, typ protowire.Type,
		varint uint64, fixed64 uint64, bytesVal []byte) error {
		switch num {
		case 1:
			edge.EdgeId = unsafeString(bytesVal)
		case 7:
			edge.AllowedVehicleTypes = append(edge.AllowedVehicleTypes, unsafeString(bytesVal))
		case 9:
			v := math.Float64frombits(fixed64)
			edge.MaxLoadKg = &v
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(edge.AllowedVehicleTypes) == 0 && edge.MaxLoadKg == nil {
		return nil, nil
	}
	return edge, nil
}

// buildNodesLocked 构建编译节点表、节点索引与带约束边清单。
func (a *docArtifact) buildNodesLocked(md *rcsv1.MapDocument) {
	nodes := md.GetNodes()
	a.index = make(map[string]int32, len(nodes))
	a.nodes = make([]compiledNode, 0, len(nodes))
	for i, n := range nodes {
		cn := compiledNode{
			mapID: a.mapID, nodeID: n.GetNodeId(),
			local: int32(i), purpose: n.GetPurpose(),
			headings: n.GetAllowedHeadingRad(), turn: n.GetTurnConstraint(),
		}
		if p := n.GetPose(); p != nil {
			cn.x, cn.y, cn.hasPose = p.GetXM(), p.GetYM(), true
			if p.HeadingRad != nil {
				cn.headingRad, cn.hasHeadingRad = p.GetHeadingRad(), true
			}
		}
		a.nodes = append(a.nodes, cn)
		a.index[n.GetNodeId()] = int32(i)
	}
	for _, e := range md.GetEdges() {
		if len(e.GetAllowedVehicleTypes()) > 0 || e.MaxLoadKg != nil {
			a.filterEdges = append(a.filterEdges, filterEdgeRef{mapID: a.mapID, edge: e})
		}
	}
	a.filterReady = true
	a.nodesReady = true
}

// buildArcsLocked 构建邻接表与限速区域索引（局部目标下标，跨修订复用）。
func (a *docArtifact) buildArcsLocked(md *rcsv1.MapDocument) {
	a.regions = buildRegionIndex(md, a.nodes)
	coded := make([]arcPart, 0, len(md.GetEdges()))
	for _, e := range md.GetEdges() {
		from, okFrom := a.index[e.GetFromNodeId()]
		to, okTo := a.index[e.GetToNodeId()]
		if !okFrom || !okTo {
			continue // 端点缺失已由校验报告定位
		}
		fromNode, toNode := &a.nodes[from], &a.nodes[to]
		dist := compiledEdgeDistance(e, fromNode, toNode)
		arc := compiledArc{
			to: to, kind: rcsv1.RouteSegment_KIND_EDGE, mapID: a.mapID, objectID: e.GetEdgeId(),
			fromNodeID: e.GetFromNodeId(), toNodeID: e.GetToNodeId(),
			distanceM: dist,
			travelMs:  edgeTravelMs(e, dist, compiledSpeedForEdge(e, md, a.regions, fromNode, toNode)),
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
		coded = append(coded, arcPart{from: from, arc: arc})
	}
	a.arcOffsets, a.arcData = assembleArcs(len(a.nodes), [][]arcPart{coded})
	a.built.Store(true)
}

// ---- 线格式直读（MAP-009 S2） ----
//
// 大图节点/边数量级为 10 万/20 万，完整 protobuf 解码会为每条对象分配消息与字符串，
// 单热点图即产生数十 MiB 临时对象。这里按字段号直接读取编译所需字段，跳过其余
// 载荷，节点表与邻接表一次成型；字段号与 proto/rcs/v1/release.proto 保持一致。

// MapDocument 的边/区域字段号（节点/连接/场景见文件头常量）。
const (
	mapDocumentEdgesField   = 7
	mapDocumentRegionsField = 11
)

// wireEdge 是线格式解析出的边字段（仅编译与通行判定所需）。
type wireEdge struct {
	id        string
	fromNode  string
	toNode    string
	roadClass rcsv1.MapEdge_RoadClass
	lengthM   float64
	nominalMs uint64
	allowed   []string
	maxLoad   *float64
	geometry  []float64 // x,y 交替（最多 4 点）
	speed     *float64
	direction rcsv1.MapEdge_TravelDirection
}

// filterMessage 构造通行问题项所需的精简边消息（只含车型与载荷约束字段）。
func (e *wireEdge) filterMessage() *rcsv1.MapEdge {
	return &rcsv1.MapEdge{
		EdgeId: e.id, AllowedVehicleTypes: e.allowed, MaxLoadKg: e.maxLoad,
	}
}

// walkWireValues 遍历 protobuf 字段并按类型取出标量/字节值。
func walkWireValues(b []byte, visit func(num protowire.Number, typ protowire.Type,
	varint uint64, fixed64 uint64, bytesVal []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var (
			varintVal uint64
			fixedVal  uint64
			bytesVal  []byte
		)
		switch typ {
		case protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			varintVal, b = v, b[n:]
		case protowire.Fixed32Type:
			v, n := protowire.ConsumeFixed32(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			fixedVal, b = uint64(v), b[n:]
		case protowire.Fixed64Type:
			v, n := protowire.ConsumeFixed64(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			fixedVal, b = v, b[n:]
		case protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			bytesVal, b = v, b[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			b = b[n:]
		}
		if err := visit(num, typ, varintVal, fixedVal, bytesVal); err != nil {
			return err
		}
	}
	return nil
}

// buildFromWireLocked 按线格式直读构建节点表与邻接表；失败时由调用方回退解码。
func (a *docArtifact) buildFromWireLocked(needNodes, needArcs bool) error {
	if needNodes {
		if err := a.buildNodesFromWireLocked(); err != nil {
			return err
		}
	}
	if !needArcs {
		return nil
	}
	if len(a.nodes) != a.nodeCount {
		return fmt.Errorf("节点表未就绪: %d/%d", len(a.nodes), a.nodeCount)
	}
	// 单次扫描同时取出边与区域：邻接表与限速索引共用同一趟遍历。
	src, err := scanArcSource(a.mdRaw)
	if err != nil {
		return err
	}
	if len(src.edges) != a.edgeCount {
		return fmt.Errorf("边计数不一致: 扫描 %d，线格式 %d", a.edgeCount, len(src.edges))
	}
	var ri *regionIndex
	if len(src.regions) > 0 {
		ri = buildRegionIndex(&rcsv1.MapDocument{Regions: src.regions}, a.nodes)
	}
	res, err := buildArcsParallel(src.edges, a.index, a.nodes, a.mapID, ri, !a.filterReady)
	if err != nil {
		return err
	}
	a.arcOffsets, a.arcData, a.regions = res.offsets, res.data, ri
	if !a.filterReady {
		a.filterEdges, a.filterReady = res.filter, true
	}
	a.built.Store(true)
	return nil
}

// buildNodesFromWireLocked 按线格式构建节点表与节点索引。
func (a *docArtifact) buildNodesFromWireLocked() error {
	nodes := make([]compiledNode, 0, a.nodeCount)
	index := make(map[string]int32, a.nodeCount)
	err := walkWireValues(a.mdRaw, func(num protowire.Number, typ protowire.Type,
		varint uint64, fixed64 uint64, bytesVal []byte) error {
		if num != mapDocumentNodesField || typ != protowire.BytesType {
			return nil
		}
		cn := compiledNode{mapID: a.mapID, local: int32(len(nodes))}
		if err := parseWireNode(bytesVal, &cn); err != nil {
			return err
		}
		nodes = append(nodes, cn)
		index[cn.nodeID] = cn.local
		return nil
	})
	if err != nil {
		return err
	}
	if len(nodes) != a.nodeCount {
		return fmt.Errorf("节点计数不一致: 扫描 %d，线格式 %d", a.nodeCount, len(nodes))
	}
	a.nodes, a.index = nodes, index
	a.nodesReady = true
	return nil
}

// scanArcSource 顺序跳过非边字段，收集边消息字节视图与区域消息（各一次遍历）。
func scanArcSource(mdRaw []byte) (arcSource, error) {
	var src arcSource
	for len(mdRaw) > 0 {
		num, typ, n := protowire.ConsumeTag(mdRaw)
		if n < 0 {
			return src, protowire.ParseError(n)
		}
		mdRaw = mdRaw[n:]
		if typ != protowire.BytesType {
			n = protowire.ConsumeFieldValue(num, typ, mdRaw)
			if n < 0 {
				return src, protowire.ParseError(n)
			}
			mdRaw = mdRaw[n:]
			continue
		}
		val, n := protowire.ConsumeBytes(mdRaw)
		if n < 0 {
			return src, protowire.ParseError(n)
		}
		mdRaw = mdRaw[n:]
		switch num {
		case mapDocumentEdgesField:
			src.edges = append(src.edges, val)
		case mapDocumentRegionsField:
			var r rcsv1.MapRegion
			if err := proto.Unmarshal(val, &r); err != nil {
				return src, err
			}
			src.regions = append(src.regions, &r)
		}
	}
	return src, nil
}

// arcBuildResult 是邻接表构建结果（CSR 布局 + 带约束边清单）。
type arcBuildResult struct {
	offsets []int32
	data    []compiledArc
	filter  []filterEdgeRef
}

// buildArcsParallel 按边序号分片解析并归位为 CSR 邻接表：分片只影响耗时，
// 归位顺序仍按分片序号合并，结果与串行构建逐字节一致。
func buildArcsParallel(edges [][]byte, index map[string]int32, nodes []compiledNode,
	mapID string, ri *regionIndex, wantFilter bool) (arcBuildResult, error) {
	shards := arcShardCount(len(edges))
	parts := make([][]arcPart, shards)
	filters := make([][]filterEdgeRef, shards)
	errs := make([]error, shards)
	chunk := (len(edges) + shards - 1) / shards
	parallelFor(shards, func(s int) {
		lo, hi := s*chunk, s*chunk+chunk
		if hi > len(edges) {
			hi = len(edges)
		}
		if lo >= hi {
			return
		}
		part := make([]arcPart, 0, hi-lo)
		var flt []filterEdgeRef
		for _, raw := range edges[lo:hi] {
			from, arc, filter, ok, err := buildWireArc(raw, index, nodes, mapID, ri, wantFilter)
			if err != nil {
				errs[s] = err
				return
			}
			if filter != nil {
				flt = append(flt, filterEdgeRef{mapID: mapID, edge: filter})
			}
			if !ok {
				continue
			}
			part = append(part, arcPart{from: from, arc: arc})
		}
		parts[s], filters[s] = part, flt
	})
	for _, err := range errs {
		if err != nil {
			return arcBuildResult{}, err
		}
	}
	var filter []filterEdgeRef
	for s := range filters {
		filter = append(filter, filters[s]...)
	}
	offsets, data := assembleArcs(len(nodes), parts)
	return arcBuildResult{offsets: offsets, data: data, filter: filter}, nil
}

// buildWireArc 由线格式边消息生成一条编译弧：端点缺失时 ok=false（校验报告定位），
// wantFilter 为真且边带车型/载荷约束时同时返回问题项所需的精简边消息。
func buildWireArc(raw []byte, index map[string]int32, nodes []compiledNode, mapID string,
	ri *regionIndex, wantFilter bool) (int32, compiledArc, *rcsv1.MapEdge, bool, error) {
	var e wireEdge
	if err := parseWireEdge(raw, &e); err != nil {
		return 0, compiledArc{}, nil, false, err
	}
	var filter *rcsv1.MapEdge
	if wantFilter && (len(e.allowed) > 0 || e.maxLoad != nil) {
		filter = e.filterMessage()
	}
	from, okFrom := index[e.fromNode]
	to, okTo := index[e.toNode]
	if !okFrom || !okTo {
		return 0, compiledArc{}, filter, false, nil
	}
	fromNode, toNode := &nodes[from], &nodes[to]
	dist := e.lengthM
	if dist <= 0 {
		if len(e.geometry) == 8 {
			d := 0.0
			for i := 2; i < len(e.geometry); i += 2 {
				d += math.Hypot(e.geometry[i]-e.geometry[i-2], e.geometry[i+1]-e.geometry[i-1])
			}
			dist = d
		} else if fromNode.hasPose && toNode.hasPose {
			dist = math.Hypot(toNode.x-fromNode.x, toNode.y-fromNode.y)
		}
	}
	speed := 0.0
	switch {
	case e.speed != nil && *e.speed > 0:
		speed = *e.speed
	case ri != nil && fromNode.hasPose && toNode.hasPose:
		speed = ri.speedLimitAt((fromNode.x+toNode.x)/2, (fromNode.y+toNode.y)/2)
	}
	if speed <= 0 {
		if e.roadClass == rcsv1.MapEdge_BRANCH {
			speed = defaultBranchSpeedMps
		} else {
			speed = defaultMainSpeedMps
		}
	}
	travel := e.nominalMs
	if travel == 0 {
		travel = uint64(dist / speed * 1000)
	}
	arc := compiledArc{
		to: to, kind: rcsv1.RouteSegment_KIND_EDGE, mapID: mapID, objectID: e.id,
		fromNodeID: fromNode.nodeID, toNodeID: toNode.nodeID,
		distanceM: dist, travelMs: travel,
		allowedVehicles: e.allowed, maxLoadKg: e.maxLoad,
	}
	if fromNode.hasPose && toNode.hasPose {
		arc.headingRad = math.Atan2(toNode.y-fromNode.y, toNode.x-fromNode.x)
		if e.direction == rcsv1.MapEdge_TRAVEL_DIRECTION_REVERSE_ONLY {
			arc.headingRad = math.Atan2(fromNode.y-toNode.y, fromNode.x-toNode.x)
		}
		arc.hasHeading = true
	}
	return from, arc, filter, true, nil
}

// unsafeString 把线格式字节视图零拷贝转为字符串。视图指向制品持有的只读内容字节，
// 制品与缓存生命周期覆盖字符串使用期，因此无需逐条复制大图的节点/边 ID。
func unsafeString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// parseWireNode 读取节点字段：nodeId(1)、pose(2)、purpose(6)、allowedHeadingRad(7)、
// turnConstraint(8)；其余字段跳过。
func parseWireNode(val []byte, n *compiledNode) error {
	return walkWireValues(val, func(num protowire.Number, typ protowire.Type,
		varint uint64, fixed64 uint64, bytesVal []byte) error {
		switch num {
		case 1:
			n.nodeID = unsafeString(bytesVal)
		case 2:
			n.hasPose = true
			return parseWirePose(bytesVal, n)
		case 6:
			n.purpose = rcsv1.MapNode_NodePurpose(varint)
		case 7:
			n.headings = appendWireDoubles(n.headings, typ, fixed64, bytesVal)
		case 8:
			n.turn = rcsv1.MapNode_TurnConstraint(varint)
		}
		return nil
	})
}

// parseWirePose 读取位姿：xM(4)、yM(5)、headingRad(6)。
func parseWirePose(val []byte, n *compiledNode) error {
	return walkWireValues(val, func(num protowire.Number, typ protowire.Type,
		varint uint64, fixed64 uint64, bytesVal []byte) error {
		switch num {
		case 4:
			n.x = math.Float64frombits(fixed64)
		case 5:
			n.y = math.Float64frombits(fixed64)
		case 6:
			n.headingRad, n.hasHeadingRad = math.Float64frombits(fixed64), true
		}
		return nil
	})
}

// parseWireEdge 读取边字段（见 wireEdge）。
func parseWireEdge(val []byte, e *wireEdge) error {
	return walkWireValues(val, func(num protowire.Number, typ protowire.Type,
		varint uint64, fixed64 uint64, bytesVal []byte) error {
		switch num {
		case 1:
			e.id = unsafeString(bytesVal)
		case 2:
			e.fromNode = unsafeString(bytesVal)
		case 3:
			e.toNode = unsafeString(bytesVal)
		case 4:
			e.roadClass = rcsv1.MapEdge_RoadClass(varint)
		case 5:
			e.lengthM = math.Float64frombits(fixed64)
		case 6:
			e.nominalMs = varint
		case 7:
			e.allowed = append(e.allowed, unsafeString(bytesVal))
		case 9:
			v := math.Float64frombits(fixed64)
			e.maxLoad = &v
		case 11:
			x, y, ok := parseWirePoint(bytesVal)
			if ok {
				e.geometry = append(e.geometry, x, y)
			}
		case 14:
			v := math.Float64frombits(fixed64)
			e.speed = &v
		case 15:
			e.direction = rcsv1.MapEdge_TravelDirection(varint)
		}
		return nil
	})
}

// parseWirePoint 读取 MapPoint：xM(1)、yM(2)。
func parseWirePoint(val []byte) (float64, float64, bool) {
	var x, y float64
	var hasX, hasY bool
	_ = walkWireValues(val, func(num protowire.Number, typ protowire.Type,
		varint uint64, fixed64 uint64, bytesVal []byte) error {
		switch num {
		case 1:
			x, hasX = math.Float64frombits(fixed64), true
		case 2:
			y, hasY = math.Float64frombits(fixed64), true
		}
		return nil
	})
	return x, y, hasX && hasY
}

// appendWireDoubles 追加 repeated double：兼容 packed（字节串）与逐元素 fixed64。
func appendWireDoubles(dst []float64, typ protowire.Type, fixed64 uint64, bytesVal []byte) []float64 {
	if typ == protowire.Fixed64Type {
		return append(dst, math.Float64frombits(fixed64))
	}
	for len(bytesVal) >= 8 {
		dst = append(dst, math.Float64frombits(binary.LittleEndian.Uint64(bytesVal)))
		bytesVal = bytesVal[8:]
	}
	return dst
}
