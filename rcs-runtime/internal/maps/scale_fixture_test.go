package maps

// MAP-009 规模基准夹具生成器（仅测试使用，不入库产物）。
//
// 目标规模：4 层、10 张图、100,000 节点、200,000 有向边，其中单张热点图
// 20,000 节点 / 40,000 有向边（18 §ME-16）。生成过程只依赖固定种子与显式的
// 取模规则，不使用 map 迭代顺序，保证同一 Go 版本下逐字节可复现。
//
// 用法：
//   - 基准/压测直接调用 buildScaleFixture，不落盘；
//   - 需要落盘复核时设置 RCS_SCALE_FIXTURE_DIR=<目录> 运行
//     TestWriteScaleFixture，按 repo 测试夹具约定写在仓库外或 tests/testdata 下，
//     不提交产物。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 规模目标常量（18 §ME-16）。
const (
	scaleFloors    = 4
	scaleMapCount  = 10
	scaleNodeCount = 100000
	scaleEdgeCount = 200000
	scaleHotNodes  = 20000
	scaleHotEdges  = 40000
	// scaleSeed 是夹具默认种子；修改种子会改变属性分布但规模不变。
	scaleSeed int64 = 20261217
)

// scaleParams 是生成参数：默认取 MAP-009 目标规模，单元测试可缩小规模快跑。
type scaleParams struct {
	Seed  int64
	Nodes int
	Edges int
}

// defaultScaleParams 返回 MAP-009 目标规模参数。
func defaultScaleParams() scaleParams {
	return scaleParams{Seed: scaleSeed, Nodes: scaleNodeCount, Edges: scaleEdgeCount}
}

// scaleMapSpec 是单张图的规模与楼层归属。
type scaleMapSpec struct {
	MapID string
	Floor int
	Nodes int
	Edges int
}

// scaleFixture 是生成结果：快照（protobuf 二进制制品，与生产存储一致）与场景用的起止节点引用。
type scaleFixture struct {
	Snap   *DraftSnapshot
	Legacy *DraftSnapshot                // 同内容的存量 JSON 制品（兼容/迁移基准）
	Docs   map[string]*rcsv1.MapDocument // 生成时的原始文档（未序列化），便于断言
	Specs  []scaleMapSpec
	Scenes map[string]string // 场景名 → sceneId
	// 路线场景：同图、跨图、跨层、跨图到顶层。
	SameFrom, SameTo   *rcsv1.MapNodeRef
	CrossFrom, CrossTo *rcsv1.MapNodeRef
	FloorFrom, FloorTo *rcsv1.MapNodeRef
}

// scaleSpecs 返回 10 张图的规模分配：热点图 2 万点 / 4 万边，其余 9 张均分。
func scaleSpecs(nodes, edges int) []scaleMapSpec {
	hot := scaleMapSpec{MapID: "M1-HOT", Floor: 1, Nodes: scaleHotNodes, Edges: scaleHotEdges}
	if nodes != scaleNodeCount || edges != scaleEdgeCount {
		// 小规模自测：热点图取 20%，其余均分。
		hot.Nodes = nodes / 5
		hot.Edges = edges / 5
	}
	others := []struct {
		id    string
		floor int
	}{
		{"M1-A", 1}, {"M1-B", 1},
		{"M2-A", 2}, {"M2-B", 2}, {"M2-C", 2},
		{"M3-A", 3}, {"M3-B", 3},
		{"M4-A", 4}, {"M4-B", 4},
	}
	remainN := nodes - hot.Nodes
	remainE := edges - hot.Edges
	specs := []scaleMapSpec{hot}
	for i := range others {
		left := len(others) - i
		n := remainN / left
		e := remainE / left
		remainN -= n
		remainE -= e
		specs = append(specs, scaleMapSpec{MapID: others[i].id, Floor: others[i].floor, Nodes: n, Edges: e})
	}
	return specs
}

// buildScaleFixture 按固定种子生成完整夹具（确定性）。
func buildScaleFixture(tb testing.TB, p scaleParams) *scaleFixture {
	tb.Helper()
	specs := scaleSpecs(p.Nodes, p.Edges)
	docs := make(map[string]*rcsv1.MapDocument, len(specs))
	ordered := make([]*rcsv1.MapDocument, 0, len(specs))
	for _, sp := range specs {
		md := buildScaleMap(sp, p.Seed)
		docs[sp.MapID] = md
		ordered = append(ordered, md)
	}
	// 跨图 / 跨层连接在全部节点生成后再建立。
	addScaleConnections(ordered, specs)
	// 场景与工位绑定：跨文档场景必须声明完全一致，避免制造校验噪声。
	addScaleScenes(ordered, specs)

	fx := &scaleFixture{Docs: docs, Specs: specs, Scenes: map[string]string{
		"ALL": "SC-ALL", "F1": "SC-F1", "F2": "SC-F2", "F3": "SC-F3", "F4": "SC-F4",
	}}
	for _, md := range ordered {
		if md.GetMapId() == "M1-HOT" {
			ns := md.GetNodes()
			fx.SameFrom = &rcsv1.MapNodeRef{MapId: md.GetMapId(), NodeId: ns[0].GetNodeId()}
			fx.SameTo = &rcsv1.MapNodeRef{MapId: md.GetMapId(), NodeId: ns[len(ns)*9/10].GetNodeId()}
			fx.CrossFrom = fx.SameFrom
			fx.FloorFrom = fx.SameFrom
		}
	}
	for _, md := range ordered {
		switch md.GetMapId() {
		case "M2-B":
			fx.CrossTo = &rcsv1.MapNodeRef{MapId: md.GetMapId(), NodeId: md.GetNodes()[0].GetNodeId()}
		case "M4-B":
			fx.FloorTo = &rcsv1.MapNodeRef{MapId: md.GetMapId(), NodeId: md.GetNodes()[len(md.GetNodes())/2].GetNodeId()}
		}
	}
	if fx.CrossTo == nil || fx.FloorTo == nil {
		tb.Fatalf("夹具缺少跨图/跨层目标节点")
	}

	// 序列化为制品内容：二进制（生产格式）与存量 JSON 两份，按 documentId 排序。
	fx.Snap = scaleSnapshot(tb, ordered, "scale-draft", 1, false)
	fx.Legacy = scaleSnapshot(tb, ordered, "scale-draft", 1, true)
	return fx
}

// scaleSnapshot 把地图文档编码为草稿快照：binary=true 时写 protobuf 二进制
// （MAP-009 S2 生产格式），false 时写存量 protojson 制品。
func scaleSnapshot(tb testing.TB, docs []*rcsv1.MapDocument, draftID string, revision int64,
	legacyJSON bool) *DraftSnapshot {
	tb.Helper()
	var snapDocs []DraftDocSnapshot
	for _, md := range docs {
		doc := &rcsv1.DraftDocument{
			DocumentId: md.GetMapId(),
			Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: md},
		}
		var raw []byte
		var err error
		if legacyJSON {
			raw, err = protojson.Marshal(doc)
		} else {
			raw, err = (proto.MarshalOptions{Deterministic: true}).Marshal(doc)
		}
		if err != nil {
			tb.Fatalf("序列化地图文档 %s 失败: %v", md.GetMapId(), err)
		}
		sum := sha256.Sum256(raw)
		snapDocs = append(snapDocs, DraftDocSnapshot{
			DocumentID: md.GetMapId(), Content: raw, ContentSHA256: hex.EncodeToString(sum[:]),
			SchemaVersion: schemaVersionV2,
			Compatibility: rcsv1.DraftDocument_COMPATIBILITY_CURRENT,
		})
	}
	sort.Slice(snapDocs, func(i, j int) bool { return snapDocs[i].DocumentID < snapDocs[j].DocumentID })
	return &DraftSnapshot{DraftID: draftID, Revision: revision, Documents: snapDocs}
}

// buildScaleMap 生成单张图：蛇形网格布点，主干路径保证连通，再补网格边到目标边数。
func buildScaleMap(sp scaleMapSpec, seed int64) *rcsv1.MapDocument {
	md := &rcsv1.MapDocument{
		MapId: sp.MapID, FloorId: fmt.Sprintf("F%d", sp.Floor), SchemaVersion: schemaVersionV2,
		AreaId: fmt.Sprintf("AREA-F%d", sp.Floor), DomainId: fmt.Sprintf("DOM-F%d", sp.Floor),
	}
	width := int(math.Ceil(math.Sqrt(float64(sp.Nodes))))
	if width < 2 {
		width = 2
	}
	// 节点：50 cm 网格步长，蛇形编号，位姿确定。
	for i := 0; i < sp.Nodes; i++ {
		row, col := i/width, i%width
		if row%2 == 1 {
			col = width - 1 - col
		}
		node := &rcsv1.MapNode{
			NodeId: fmt.Sprintf("%s-N%06d", sp.MapID, i),
			Pose:   &rcsv1.Pose{XM: float64(col) * 2.5, YM: float64(row) * 2.5},
		}
		switch {
		case i%500 == 0 && i > 0:
			node.Purpose = rcsv1.MapNode_NODE_PURPOSE_STATION
			node.WaitingCapacity = 1
		case i%251 == 0:
			node.Purpose = rcsv1.MapNode_NODE_PURPOSE_PASS_THROUGH
		case i%97 == 0:
			node.Purpose = rcsv1.MapNode_NODE_PURPOSE_WAITING
			node.WaitingCapacity = 2
		default:
			node.Purpose = rcsv1.MapNode_NODE_PURPOSE_WAYPOINT
		}
		if i%401 == 0 {
			// 允许四个正交方向：覆盖车头方向约束分支且不人为切断蛇形主干路径。
			node.AllowedHeadingRad = []float64{0, math.Pi / 2, math.Pi, -math.Pi / 2}
		}
		if i%53 == 0 {
			node.TurnConstraint = rcsv1.MapNode_TURN_CONSTRAINT_NO_IN_PLACE_TURN
		}
		md.Nodes = append(md.Nodes, node)
	}

	// 无向边候选：先主干路径（保证连通），再横向网格边，直到有向边达到目标。
	// 目标边数可能为奇数，按 ceil(edges/2) 准备无向边，最后一条方向由截断决定。
	pairTarget := (sp.Edges + 1) / 2
	pairs := make([][2]int, 0, pairTarget)
	for i := 0; i+1 < sp.Nodes && len(pairs) < pairTarget; i++ {
		pairs = append(pairs, [2]int{i, i + 1})
	}
	for i := 0; i+width < sp.Nodes && len(pairs) < pairTarget; i++ {
		if i%width == width-1 {
			continue
		}
		pairs = append(pairs, [2]int{i, i + width})
	}
	seq := 0
	for _, pr := range pairs {
		for _, dir := range [][2]int{{pr[0], pr[1]}, {pr[1], pr[0]}} {
			if seq >= sp.Edges {
				break
			}
			md.Edges = append(md.Edges, buildScaleEdge(md, sp.MapID, seq, dir[0], dir[1]))
			seq++
		}
	}
	if seq != sp.Edges {
		panic(fmt.Sprintf("地图 %s 生成边数 %d，期望 %d（网格规模不足）", sp.MapID, seq, sp.Edges))
	}

	// 限速区域：矩形均匀覆盖整张网格，区域数量按图规模等比（热点图 40 个）。
	regions := 40
	if sp.Nodes < scaleHotNodes {
		regions = 8
	}
	height := int(math.Ceil(float64(sp.Nodes) / float64(width)))
	regionRows := int(math.Ceil(float64(regions) / 8))
	stepX := float64(width) * 2.5 / 8
	stepY := float64(height) * 2.5 / math.Max(float64(regionRows), 1)
	for i := 0; i < regions; i++ {
		cx := (float64(i%8) + 0.5) * stepX
		cy := (float64(i/8) + 0.5) * stepY
		md.Regions = append(md.Regions, &rcsv1.MapRegion{
			RegionId:      fmt.Sprintf("%s-R%02d", sp.MapID, i),
			Kind:          rcsv1.MapRegion_REGION_KIND_SPEED_LIMIT,
			SpeedLimitMps: proto.Float64(0.5 + float64(i%5)*0.2),
			Polygon: []*rcsv1.MapPoint{
				{XM: cx - stepX/3, YM: cy - stepY/3},
				{XM: cx + stepX/3, YM: cy - stepY/3},
				{XM: cx + stepX/3, YM: cy + stepY/3},
				{XM: cx - stepX/3, YM: cy + stepY/3},
			},
		})
	}

	// 冲突组与工位：数量固定，ID 含地图前缀保证唯一。
	for i := 0; i < 10; i++ {
		md.ConflictGroups = append(md.ConflictGroups, &rcsv1.ConflictGroup{
			ConflictGroupId:    fmt.Sprintf("%s-CG-%02d", sp.MapID, i),
			PhysicalResourceId: fmt.Sprintf("%s-RES-%02d", sp.MapID, i),
			OwnerDomainId:      md.GetDomainId(),
			Capacity:           1,
		})
	}
	stations := 20
	if sp.Nodes < scaleHotNodes {
		stations = 4
	}
	for i := 0; i < stations; i++ {
		idx := (i*500 + 500) % sp.Nodes
		md.ExternalStations = append(md.ExternalStations, &rcsv1.ExternalStationBinding{
			SourceId:            "WMS",
			ExternalStationCode: fmt.Sprintf("ST-%s-%03d", sp.MapID, i),
			Layer:               uint32(sp.Floor),
			StationPointId:      md.GetNodes()[idx].GetNodeId(),
		})
	}
	// 场景由 addScaleScenes 统一写入，避免同一 sceneId 在多文档声明不一致。
	_ = seed // 属性规则不依赖随机数，保留参数以固定签名
	return md
}

// buildScaleEdge 生成一条有向边：属性按序号取模分布，覆盖贝塞尔几何、限速、
// 车型允许列表、载重上限、倒车与名义耗时等分支。
func buildScaleEdge(md *rcsv1.MapDocument, mapID string, seq, fromIdx, toIdx int) *rcsv1.MapEdge {
	from, to := md.GetNodes()[fromIdx], md.GetNodes()[toIdx]
	dx := to.GetPose().GetXM() - from.GetPose().GetXM()
	dy := to.GetPose().GetYM() - from.GetPose().GetYM()
	length := math.Hypot(dx, dy)
	e := &rcsv1.MapEdge{
		EdgeId:     fmt.Sprintf("%s-E%06d", mapID, seq),
		FromNodeId: from.GetNodeId(),
		ToNodeId:   to.GetNodeId(),
		RoadClass:  rcsv1.MapEdge_MAIN,
		LengthM:    length,
	}
	if seq%5 == 0 {
		e.RoadClass = rcsv1.MapEdge_BRANCH
	}
	// 10% 边带固定 4 点三次贝塞尔几何，首末端点与节点位姿完全一致。
	if seq%10 == 0 {
		px, py := -dy*0.06, dx*0.06
		e.GeometryPoints = []*rcsv1.MapPoint{
			{XM: from.GetPose().GetXM(), YM: from.GetPose().GetYM()},
			{XM: from.GetPose().GetXM() + dx/3 + px, YM: from.GetPose().GetYM() + dy/3 + py},
			{XM: from.GetPose().GetXM() + dx*2/3 - px, YM: from.GetPose().GetYM() + dy*2/3 - py},
			{XM: to.GetPose().GetXM(), YM: to.GetPose().GetYM()},
		}
	}
	if seq%13 == 0 {
		e.SpeedLimitMps = proto.Float64(0.8)
	}
	if seq%29 == 0 {
		e.SpeedLimitMps = proto.Float64(1.2)
	}
	// 车型/载重约束只落在反向边上，避免人为切断正向主干路径；
	// 抽样频率取 1/211，控制通行预览的问题项数量与真实站点量级一致。
	if seq%2 == 1 && seq%211 == 0 {
		e.AllowedVehicleTypes = []string{"SIDE-FORK"}
	}
	if seq%2 == 1 && seq%307 == 0 {
		e.MaxLoadKg = proto.Float64(800)
	}
	if seq%2 == 1 && seq%37 == 0 {
		e.TravelDirection = rcsv1.MapEdge_TRAVEL_DIRECTION_REVERSE_ONLY
	}
	if seq%41 == 0 {
		e.NominalTravelMs = 1200 + uint32(seq%600)
	}
	return e
}

// addScaleConnections 建立同层相邻图与跨层电梯连接（双向成对），保证跨图/跨层可达。
func addScaleConnections(docs []*rcsv1.MapDocument, specs []scaleMapSpec) {
	byID := make(map[string]*rcsv1.MapDocument, len(docs))
	for _, md := range docs {
		byID[md.GetMapId()] = md
	}
	connect := func(from, to *rcsv1.MapDocument, kind rcsv1.MapConnection_ConnectionType,
		facility *rcsv1.FacilityBinding, resources []string) *rcsv1.MapConnection {
		fromNodes, toNodes := from.GetNodes(), to.GetNodes()
		return &rcsv1.MapConnection{
			ConnectionId:        fmt.Sprintf("CN-%s-%s", from.GetMapId(), to.GetMapId()),
			FromMapId:           from.GetMapId(),
			FromNodeId:          fromNodes[len(fromNodes)-1].GetNodeId(),
			ToMapId:             to.GetMapId(),
			ToNodeId:            toNodes[0].GetNodeId(),
			FromDomainId:        from.GetDomainId(),
			ToDomainId:          to.GetDomainId(),
			PhysicalResourceIds: resources,
			ConnectionType:      kind,
			Facility:            facility,
			Capacity:            proto.Uint32(1),
		}
	}
	for i := 0; i+1 < len(specs); i++ {
		a, b := specs[i], specs[i+1]
		ma, mb := byID[a.MapID], byID[b.MapID]
		if a.Floor == b.Floor {
			// 同层双向：两条有向连接分别登记在各自源图文档中。
			ma.Connections = append(ma.Connections, connect(ma, mb,
				rcsv1.MapConnection_CONNECTION_TYPE_SAME_FLOOR, nil, nil))
			mb.Connections = append(mb.Connections, connect(mb, ma,
				rcsv1.MapConnection_CONNECTION_TYPE_SAME_FLOOR, nil, nil))
			continue
		}
	}
	for floor := 1; floor < scaleFloors; floor++ {
		var lower, upper *rcsv1.MapDocument
		for _, sp := range specs {
			switch sp.Floor {
			case floor:
				lower = byID[sp.MapID]
			case floor + 1:
				if upper == nil {
					upper = byID[sp.MapID]
				}
			}
		}
		if lower == nil || upper == nil {
			continue
		}
		resource := fmt.Sprintf("ELEV-F%d-F%d", floor, floor+1)
		up := connect(lower, upper, rcsv1.MapConnection_CONNECTION_TYPE_CROSS_FLOOR,
			&rcsv1.FacilityBinding{FacilityId: resource, Type: rcsv1.FacilityBinding_FACILITY_TYPE_ELEVATOR,
				Direction: rcsv1.FacilityBinding_DIRECTION_OUTBOUND},
			[]string{resource})
		up.ConnectionId = "CN-UP-" + resource
		down := connect(upper, lower, rcsv1.MapConnection_CONNECTION_TYPE_CROSS_FLOOR,
			&rcsv1.FacilityBinding{FacilityId: resource, Type: rcsv1.FacilityBinding_FACILITY_TYPE_ELEVATOR,
				Direction: rcsv1.FacilityBinding_DIRECTION_INBOUND},
			[]string{resource})
		down.ConnectionId = "CN-DOWN-" + resource
		lower.Connections = append(lower.Connections, up)
		upper.Connections = append(upper.Connections, down)
	}
}

// addScaleScenes 写入全局场景与分层场景；同一 sceneId 只声明一次，保证跨文档一致。
func addScaleScenes(docs []*rcsv1.MapDocument, specs []scaleMapSpec) {
	all := &rcsv1.MapScene{SceneId: "SC-ALL", DisplayName: "全站", MapIds: make([]string, 0, len(specs))}
	floorMaps := make(map[int][]string)
	for _, sp := range specs {
		all.MapIds = append(all.MapIds, sp.MapID)
		floorMaps[sp.Floor] = append(floorMaps[sp.Floor], sp.MapID)
	}
	for _, md := range docs {
		if md.GetMapId() == specs[0].MapID {
			all.EntryPoints = []*rcsv1.MapNodeRef{{
				MapId: md.GetMapId(), NodeId: md.GetNodes()[0].GetNodeId(),
			}}
			md.Scenes = append(md.Scenes, all)
		}
	}
	for floor := 1; floor <= scaleFloors; floor++ {
		ids := floorMaps[floor]
		if len(ids) == 0 {
			continue
		}
		owner := docs[0]
		for _, md := range docs {
			if md.GetMapId() == ids[0] {
				owner = md
				break
			}
		}
		owner.Scenes = append(owner.Scenes, &rcsv1.MapScene{
			SceneId:     fmt.Sprintf("SC-F%d", floor),
			DisplayName: fmt.Sprintf("%d 层", floor),
			MapIds:      ids,
		})
	}
}

// TestScaleFixtureShape 以小规模参数验证夹具形状、规模上限与校验可通过，
// 保证基准夹具不会因生成错误制造阻断问题（真规模只在基准/压测中生成）。
func TestScaleFixtureShape(t *testing.T) {
	fx := buildScaleFixture(t, scaleParams{Seed: scaleSeed, Nodes: 10000, Edges: 20000})
	if len(fx.Specs) != scaleMapCount {
		t.Fatalf("地图数量 %d，期望 %d", len(fx.Specs), scaleMapCount)
	}
	var nodes, edges int
	floors := make(map[int]bool)
	for _, md := range fx.Docs {
		nodes += len(md.GetNodes())
		edges += len(md.GetEdges())
		floors[int(md.GetFloorId()[1]-'0')] = true
	}
	if nodes != 10000 || edges != 20000 {
		t.Fatalf("夹具规模 nodes=%d edges=%d，期望 10000/20000", nodes, edges)
	}
	if len(floors) != scaleFloors {
		t.Fatalf("楼层数量 %d，期望 %d", len(floors), scaleFloors)
	}
	if fx.Docs["M1-HOT"].GetMapId() != "M1-HOT" || len(fx.Docs["M1-HOT"].GetNodes()) != 2000 {
		t.Fatalf("热点图节点数不符: %d", len(fx.Docs["M1-HOT"].GetNodes()))
	}
	report := validateSnapshot(fx.Snap)
	for _, is := range report.GetIssues() {
		if is.GetSeverity() == rcsv1.Issue_SEVERITY_BLOCKING {
			t.Fatalf("夹具含阻断问题 %s/%s: %s", is.GetCode(), is.GetObjectId(), is.GetMessage())
		}
	}
	if !report.GetPassed() {
		t.Fatal("夹具组合校验未通过")
	}
}

// TestWriteScaleFixture 把生成的地图文档写入 RCS_SCALE_FIXTURE_DIR（未设置则跳过）。
// 产物不入库：默认写到临时目录，供人工复核或外部压测工具复用。
func TestWriteScaleFixture(t *testing.T) {
	dir := os.Getenv("RCS_SCALE_FIXTURE_DIR")
	if dir == "" {
		t.Skip("未设置 RCS_SCALE_FIXTURE_DIR，跳过夹具落盘")
	}
	fx := buildScaleFixture(t, defaultScaleParams())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建夹具目录失败: %v", err)
	}
	for id, md := range fx.Docs {
		raw, err := protojson.Marshal(md)
		if err != nil {
			t.Fatalf("序列化夹具 %s 失败: %v", id, err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".json"), raw, 0o644); err != nil {
			t.Fatalf("写入夹具 %s 失败: %v", id, err)
		}
	}
	t.Logf("已写入 %d 份地图文档到 %s", len(fx.Docs), dir)
}
