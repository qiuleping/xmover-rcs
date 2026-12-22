package core

// D09-1 地图落域与执行域投影：激活事务内把不可变发布制品（rcs_map.release_artifacts）
// 物化为执行域调度数据（调度域、调度图、资源授权父行、车辆归属），使“发布 → 激活 →
// 调度”闭环。投影与生效指针切换同事务提交：任一步失败整体回滚，原执行图与生效指针
// 保持不变；回退复用同一实现，按历史 releaseId 重新投影即可恢复上一版本。
//
// 写入归属：执行域数据由 rcs-core 独占写入（07 §4），rcs-map 只持有不可变制品；
// 核心在本事务内只读 rcs_map.release_artifacts 并独立核验摘要与长度（08 §5）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// defaultProjectionDomain 是地图与设备配置都未声明调度域时的兜底域（单域站点）。
const defaultProjectionDomain = "default"

// validateProjectionWaitPoints 校验“段末等待点”的可解析性，而不是要求
// wait_point_id == end_node：走廊边 A→B 的等待点可以指向更远的 B2，订单编译
// 正是靠它在 B 不停、继续走到 B2 收段。激活只拒绝三类不可执行制品：
//  1. 等待点在本次发布中没有节点位姿（p.nodes 缺失；边端点不能代替，否则激活
//     通过、编单取段末位姿才失败，任务卡在该段）；
//  2. 等待点从边终点沿已发布有向边不可达（超过 32 跳上限）。
//
// 只校验等待点，且仅在发布声明了节点位姿时校验存在性：没有节点几何的发布视为
// 纯拓扑发布（历史/观察用地图），其订单几何缺失由编单 fail-closed 拦；普通边端点
// 允许只在拓扑中出现，不承担段末位姿。
//
// 段末的最终判定在订单编译期（hop.EndNode == station 或
// hop.WaitPointID == hop.EndNode 才收段）。
//
// 复杂度：反向图构建 O(E)，每个不同等待点做一次限深 32 的反向 BFS 并缓存，
// 常见发布（等待点远少于边）接近 O(V+E)，避免逐边 BFS 的 O(E·(V+E))。
func validateProjectionWaitPoints(p *releaseProjection) error {
	// 节点位姿按 mapId\x00nodeId 去重存多图，这里按裸 nodeId 聚合存在性：
	// 等待点只要在任一本图节点中有位姿即可解析。
	nodeIDs := make(map[string]bool, len(p.nodes))
	for _, pose := range p.nodes {
		if pose.NodeID != "" {
			nodeIDs[pose.NodeID] = true
		}
	}
	reach := newWaitPointReachability(p.edges)
	for edgeID, e := range p.edges {
		if e.WaitPointID == "" {
			continue
		}
		// 节点存在性只认发布位姿（p.nodes），不能把边端点当作“节点存在”；
		// 纯拓扑发布（无任何节点位姿）跳过存在性校验，方向可达性仍然校验。
		if len(nodeIDs) > 0 && !nodeIDs[e.WaitPointID] {
			return status.Errorf(codes.FailedPrecondition,
				"EDGE_WAIT_POINT_INVALID: 边 %s（%s→%s）的等待点 %q 在本次发布中没有节点位姿",
				edgeID, e.StartNode, e.EndNode, e.WaitPointID)
		}
		if !reach.canReach(e.EndNode, e.WaitPointID) {
			return status.Errorf(codes.FailedPrecondition,
				"EDGE_WAIT_POINT_INVALID: 边 %s（%s→%s）的等待点 %q 从段末节点沿已发布边"+
					"超过 %d 跳不可达", edgeID, e.StartNode, e.EndNode, e.WaitPointID,
				maxWaitPointHops)
		}
	}
	return nil
}

// maxWaitPointHops 是“段末节点→等待点”的解析上限，与订单编译的段内跳数上限一致。
const maxWaitPointHops = 32

// waitPointReachability 缓存“哪些节点能在 32 跳内到达某等待点”：
// 反向图只构建一次，每个等待点做一次限深反向 BFS，结果按等待点复用。
type waitPointReachability struct {
	rev   map[string][]string
	cache map[string]map[string]bool
}

func newWaitPointReachability(edges map[string]projectionEdge) *waitPointReachability {
	rev := make(map[string][]string, len(edges))
	for _, e := range edges {
		rev[e.EndNode] = append(rev[e.EndNode], e.StartNode)
	}
	return &waitPointReachability{rev: rev, cache: make(map[string]map[string]bool)}
}

// canReach 判断 from 能否在 maxWaitPointHops 跳内沿有向边到达 waitPoint（含 0 跳）。
func (r *waitPointReachability) canReach(from, waitPoint string) bool {
	set, ok := r.cache[waitPoint]
	if !ok {
		set = make(map[string]bool)
		type item struct {
			node string
			hops int
		}
		queue := []item{{waitPoint, 0}}
		set[waitPoint] = true
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if cur.hops >= maxWaitPointHops {
				continue
			}
			for _, prev := range r.rev[cur.node] {
				if set[prev] {
					continue
				}
				set[prev] = true
				queue = append(queue, item{prev, cur.hops + 1})
			}
		}
		r.cache[waitPoint] = set
	}
	return set[from]
}

// manifestArtifactID 是清单制品的固定 artifactId（与 rcs-map 冻结约定一致）。
const manifestArtifactID = "manifest"

// projectionCounts 是一次执行域投影的规模统计（写入 release_projections 与审计）。
type projectionCounts struct {
	Domains   int
	Edges     int
	Resources int
	Vehicles  int
}

// projectionEdge 是调度图边（scheduling_graph 一行）。
type projectionEdge struct {
	EdgeID          string
	StartNode       string
	EndNode         string
	CostSeconds     float64
	ResourceID      string
	ConflictGroupID string
	WaitPointID     string
	WaitCapacity    int32
	MachineType     string
}

// projectionResource 是资源授权父行的静态属性（容量、所属域与冲突组）。
type projectionResource struct {
	ResourceID      string
	ConflictGroupID string
	OwnerDomainID   string
	Capacity        int64
}

// projectionVehicle 是设备配置文档声明的车辆（车辆归属的生产登记来源）。
type projectionVehicle struct {
	VehicleID   string
	DomainID    string
	MachineType string
}

// projectionNodePose 是地图节点位姿的执行域投影（订单 targetPose 的唯一几何来源，
// 迁移 0026 的 map_node_poses）：几何缺失时订单编译 fail-closed。
// MapRevision 与位姿同源（激活清单 versions.mapRevision），订单声明它、车端
// maps[] 声明版本，三方一致才构成 R02 完成证据。
type projectionNodePose struct {
	MapID       string
	MapRevision string
	NodeID      string
	FrameID     string
	XM          float64
	YM          float64
	HeadingRad  float64
}

// releaseProjection 汇总一次发布制品中的执行域数据，按稳定 ID 去重后统一落库。
type releaseProjection struct {
	hasMap      bool // 发布是否包含地图文档（决定是否整体替换调度图）
	mapRevision string
	domains     map[string]bool
	edges       map[string]projectionEdge
	resources   map[string]*projectionResource
	vehicles    map[string]*projectionVehicle
	nodes       map[string]projectionNodePose
}

// newReleaseProjection 构造空投影汇总。
func newReleaseProjection() *releaseProjection {
	return &releaseProjection{
		domains:   make(map[string]bool),
		edges:     make(map[string]projectionEdge),
		resources: make(map[string]*projectionResource),
		vehicles:  make(map[string]*projectionVehicle),
		nodes:     make(map[string]projectionNodePose),
	}
}

// projectRelease 读取并核验发布清单与全部文档制品，物化为执行域数据并记录投影结果。
// 调用方必须在激活事务的切换点（排空检查通过后、生效指针切换前）调用，保证
// 执行图替换与版本指针切换原子生效。
func (s *Store) projectRelease(ctx context.Context, tx store.Tx, siteID, activationID,
	releaseID string, manifest *rcsv1.ArtifactRef) (*projectionCounts, error) {
	manifestJSON, err := loadVerifiedArtifact(ctx, tx, releaseID, manifest)
	if err != nil {
		return nil, err
	}
	var manifestDoc rcsv1.ReleaseManifest
	if err := protojson.Unmarshal(manifestJSON, &manifestDoc); err != nil {
		return nil, status.Error(codes.FailedPrecondition,
			"INVALID_ARTIFACT: 发布清单制品无法解析")
	}
	artifacts := manifestDoc.GetArtifacts()
	if len(artifacts) == 0 {
		return nil, status.Error(codes.FailedPrecondition,
			"INVALID_ARTIFACT: 发布清单没有文档制品")
	}
	p := newReleaseProjection()
	// R02：清单声明的地图版本随位姿一起投影，订单的 mapRevision 只从这里来。
	p.mapRevision = manifestDoc.GetVersions().GetMapRevision()
	for _, ref := range artifacts {
		if ref.GetArtifactId() == "" {
			return nil, status.Error(codes.FailedPrecondition,
				"INVALID_ARTIFACT: 发布清单包含缺少 artifactId 的制品")
		}
		content, err := loadVerifiedArtifact(ctx, tx, releaseID, ref)
		if err != nil {
			return nil, err
		}
		if err := p.addDocument(ref.GetArtifactId(), content); err != nil {
			return nil, err
		}
	}
	// 地图文档没有任何可用边时拒绝切换：避免以空执行图覆盖现网调度能力。
	if p.hasMap && len(p.edges) == 0 {
		return nil, status.Error(codes.FailedPrecondition,
			"INVALID_ARTIFACT: 发布地图没有可用调度边")
	}
	return s.applyReleaseProjection(ctx, tx, siteID, activationID, releaseID, p)
}

// loadVerifiedArtifact 读取发布制品并核验长度与 SHA-256：内容须同时与制品存储摘要、
// 清单引用一致（核心独立核验，不依赖 rcs-map 的预检结果）。
func loadVerifiedArtifact(ctx context.Context, tx store.Tx, releaseID string,
	ref *rcsv1.ArtifactRef) ([]byte, error) {
	var shaHex string
	var sizeBytes int64
	var content []byte
	err := tx.QueryRow(ctx,
		`SELECT sha256, size_bytes, content FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id=$2`, releaseID, ref.GetArtifactId()).
		Scan(&shaHex, &sizeBytes, &content)
	if err == store.ErrNoRows {
		return nil, status.Errorf(codes.FailedPrecondition,
			"ARTIFACT_NOT_FOUND: 发布制品 %s 缺失，拒绝激活", ref.GetArtifactId())
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(content)
	sumHex := hex.EncodeToString(sum[:])
	if int64(len(content)) != int64(ref.GetSizeBytes()) || int64(len(content)) != sizeBytes ||
		sumHex != shaHex || sumHex != hex.EncodeToString(ref.GetSha256()) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"ARTIFACT_DIGEST_MISMATCH: 制品 %s 与清单摘要或长度不符", ref.GetArtifactId())
	}
	return content, nil
}

// addDocument 把单个文档制品归入投影：支持编辑器 DraftDocument 包装（地图/设备配置/
// 流程/策略）、裸 MapDocument 与布局接收的原始 JSON（points/lines）。
// 制品格式按首字节区分：'{' 为存量 JSON，其余为 MAP-009 S2 的 protobuf 二进制。
// 流程与策略文档不属于执行域调度表，本阶段不投影。
func (p *releaseProjection) addDocument(documentID string, content []byte) error {
	if !isJSONArtifact(content) {
		var wrapped rcsv1.DraftDocument
		if err := proto.Unmarshal(content, &wrapped); err != nil {
			return status.Errorf(codes.FailedPrecondition,
				"INVALID_ARTIFACT: 文档 %s 无法解析", documentID)
		}
		return p.addWrappedDocument(&wrapped)
	}
	var wrapped rcsv1.DraftDocument
	if err := protojson.Unmarshal(content, &wrapped); err == nil {
		return p.addWrappedDocument(&wrapped)
	}
	var md rcsv1.MapDocument
	if err := protojson.Unmarshal(content, &md); err == nil && md.GetMapId() != "" {
		p.addMapDocument(&md)
		return nil
	}
	if layout, ok := parseLayoutDocument(content); ok {
		p.addLayoutDocument(layout)
		return nil
	}
	return status.Errorf(codes.FailedPrecondition,
		"INVALID_ARTIFACT: 文档 %s 无法解析为地图或设备配置", documentID)
}

// isJSONArtifact 判断制品内容是否为 JSON 对象（首字节 '{'）；其余按二进制解析。
func isJSONArtifact(content []byte) bool {
	for _, b := range content {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// addWrappedDocument 按 DraftDocument 内容类型归入投影。
func (p *releaseProjection) addWrappedDocument(wrapped *rcsv1.DraftDocument) error {
	switch c := wrapped.GetContent().(type) {
	case *rcsv1.DraftDocument_MapDocument:
		p.addMapDocument(c.MapDocument)
		return nil
	case *rcsv1.DraftDocument_DeviceProfile:
		p.addDeviceProfile(c.DeviceProfile)
		return nil
	case *rcsv1.DraftDocument_Workflow, *rcsv1.DraftDocument_Strategy:
		return nil
	case nil:
		// 仅含 documentId 的空文档：不产生执行域数据。
		return nil
	}
	return nil
}

// layoutDocument 是布局接收原始 JSON 的投影视图（00布局结果接收接口）。
type layoutDocument struct {
	Id      string `json:"id"`
	Floor   int    `json:"floor"`
	Content *struct {
		Points []struct {
			Id              string  `json:"id"`
			X               float64 `json:"x"`
			Y               float64 `json:"y"`
			WaitingCapacity uint32  `json:"waitingCapacity"`
		} `json:"points"`
		Lines []struct {
			Id           string `json:"id"`
			StartPointId string `json:"startPointId"`
			EndPointId   string `json:"endPointId"`
		} `json:"lines"`
	} `json:"content"`
}

// parseLayoutDocument 识别布局原始 JSON：必须存在 content 对象，避免把任意 JSON
// 误判为地图文档。
func parseLayoutDocument(content []byte) (*layoutDocument, bool) {
	var doc layoutDocument
	if err := json.Unmarshal(content, &doc); err != nil || doc.Content == nil {
		return nil, false
	}
	return &doc, true
}

// addLayoutDocument 把布局原始路网映射为内部地图文档：点 → 节点，线 → 支线边。
func (p *releaseProjection) addLayoutDocument(doc *layoutDocument) {
	md := &rcsv1.MapDocument{MapId: doc.Id, FloorId: fmt.Sprintf("F%d", doc.Floor)}
	for _, pt := range doc.Content.Points {
		md.Nodes = append(md.Nodes, &rcsv1.MapNode{
			NodeId: pt.Id, Pose: &rcsv1.Pose{XM: pt.X, YM: pt.Y},
			WaitingCapacity: pt.WaitingCapacity,
		})
	}
	for _, line := range doc.Content.Lines {
		md.Edges = append(md.Edges, &rcsv1.MapEdge{
			EdgeId: line.Id, FromNodeId: line.StartPointId, ToNodeId: line.EndPointId,
			RoadClass: rcsv1.MapEdge_BRANCH,
		})
	}
	p.addMapDocument(md)
}

// addMapDocument 归入一份地图：登记调度域、冲突组与资源容量，并按边生成调度图行。
func (p *releaseProjection) addMapDocument(md *rcsv1.MapDocument) {
	if md == nil {
		return
	}
	p.hasMap = true
	p.ensureDomain(md.GetDomainId())
	groups := make(map[string]*rcsv1.ConflictGroup, len(md.GetConflictGroups()))
	for _, cg := range md.GetConflictGroups() {
		if cg.GetConflictGroupId() == "" {
			continue
		}
		groups[cg.GetConflictGroupId()] = cg
		p.ensureDomain(cg.GetOwnerDomainId())
		resourceID := cg.GetPhysicalResourceId()
		if resourceID == "" {
			// 冲突组未绑定物理资源 ID：以组 ID 派生稳定资源，保证跨版本同一账本。
			resourceID = "cg:" + cg.GetConflictGroupId()
		}
		capacity := int64(cg.GetCapacity())
		if capacity <= 0 {
			capacity = 1
		}
		p.addResource(resourceID, cg.GetConflictGroupId(), cg.GetOwnerDomainId(), capacity)
	}
	waitCapacity := make(map[string]int32, len(md.GetNodes()))
	for _, n := range md.GetNodes() {
		waitCapacity[n.GetNodeId()] = int32(n.GetWaitingCapacity())
		// D+A：节点位姿随激活投影到执行域，订单 targetPose 只从执行域读取几何。
		nodeID := n.GetNodeId()
		if nodeID == "" {
			continue
		}
		pose := n.GetPose()
		mapID := md.GetMapId()
		if pose.GetMapId() != "" {
			mapID = pose.GetMapId()
		}
		// 0027/§11.10：多地图站点同 node_id 在各图下独立投影，去重键必须带 mapId。
		p.nodes[mapID+"\x00"+nodeID] = projectionNodePose{
			MapID: mapID, MapRevision: p.mapRevision, NodeID: nodeID, FrameID: nodeID,
			XM: pose.GetXM(), YM: pose.GetYM(), HeadingRad: pose.GetHeadingRad(),
		}
	}
	for _, e := range md.GetEdges() {
		p.addEdge(md, e, groups, waitCapacity)
	}
	// 跨图/跨层连接：登记两端调度域，并把连接声明的物理资源（井道/轿厢/通道）
	// 落成共享容量账本（D14）：
	//   - 容量取 connection.capacity（未声明=1；显式 0 表示禁止通行），
	//     不建冲突组——容量互斥只走 resource_authorizations.capacity_unit；
	//   - 已由冲突组/边登记的同 ID 资源不覆盖，避免连接声明改写既有容量与
	//     “冲突组仅表示物理遮挡/未知保护”的语义。
	for _, c := range md.GetConnections() {
		p.ensureDomain(c.GetFromDomainId())
		p.ensureDomain(c.GetToDomainId())
		capacity := int64(1)
		if c.Capacity != nil {
			capacity = int64(c.GetCapacity())
		}
		for _, rid := range c.GetPhysicalResourceIds() {
			if rid == "" {
				continue
			}
			if _, ok := p.resources[rid]; ok {
				continue
			}
			// 跨域共享资源不归属单一域：所有权留空，由站点统一按容量仲裁。
			p.addResource(rid, "", "", capacity)
		}
	}
}

// addEdge 把有向边映射为调度图行：经过的物理资源优先取首个冲突组的物理资源 ID，
// 未声明冲突组时按 mapId/edgeId 派生稳定资源，避免同一物理通道跨版本重复记账。
func (p *releaseProjection) addEdge(md *rcsv1.MapDocument, e *rcsv1.MapEdge,
	groups map[string]*rcsv1.ConflictGroup, waitCapacity map[string]int32) {
	if e == nil || e.GetEdgeId() == "" || e.GetFromNodeId() == "" || e.GetToNodeId() == "" {
		return
	}
	edgeID := e.GetEdgeId()
	if md.GetMapId() != "" {
		// 多图站点内边 ID 可能重复：以 mapId 前缀保证执行域主键唯一。
		edgeID = md.GetMapId() + "/" + edgeID
	}
	resourceID, conflictGroupID := "", ""
	if len(e.GetConflictGroupIds()) > 0 {
		conflictGroupID = e.GetConflictGroupIds()[0]
		if cg, ok := groups[conflictGroupID]; ok && cg.GetPhysicalResourceId() != "" {
			resourceID = cg.GetPhysicalResourceId()
		} else {
			// 边引用未在文档登记的冲突组：按容量 1 兜底登记，保持互斥语义。
			resourceID = "cg:" + conflictGroupID
			p.addResource(resourceID, conflictGroupID, md.GetDomainId(), 1)
		}
	}
	if resourceID == "" {
		// 未声明冲突组：每条边独立成一个容量 1 的资源与冲突组（稳定 ID 跨版本沿用）。
		resourceID = "edge:" + edgeID
		conflictGroupID = "cg:" + edgeID
		p.addResource(resourceID, conflictGroupID, md.GetDomainId(), 1)
	}
	waitPoint := e.GetToNodeId()
	capacity, ok := waitCapacity[waitPoint]
	if !ok {
		capacity = 1
	}
	machineType := ""
	if len(e.GetAllowedVehicleTypes()) > 0 {
		machineType = e.GetAllowedVehicleTypes()[0]
	}
	costSeconds := float64(e.GetNominalTravelMs()) / 1000
	if costSeconds <= 0 {
		// 缺名义耗时的兼容估算：按 1 m/s 折算长度，长度也缺失时按 1 秒。
		if e.GetLengthM() > 0 {
			costSeconds = e.GetLengthM()
		} else {
			costSeconds = 1
		}
	}
	p.edges[edgeID] = projectionEdge{
		EdgeID: edgeID, StartNode: e.GetFromNodeId(), EndNode: e.GetToNodeId(),
		CostSeconds: costSeconds, ResourceID: resourceID, ConflictGroupID: conflictGroupID,
		WaitPointID: waitPoint, WaitCapacity: capacity, MachineType: machineType,
	}
}

// addDeviceProfile 把设备配置文档中的设备登记为车辆归属（vehicles 的生产写入来源）：
// 车型与所属域取参数 machineType/domainId，缺省时由 applyReleaseProjection 兜底。
func (p *releaseProjection) addDeviceProfile(dp *rcsv1.DeviceProfileDocument) {
	if dp == nil {
		return
	}
	fields := dp.GetParameters().GetFields()
	machineType := structString(fields, "machineType")
	domainID := structString(fields, "domainId")
	p.ensureDomain(domainID)
	for _, deviceID := range dp.GetDeviceIds() {
		if deviceID == "" {
			continue
		}
		p.vehicles[deviceID] = &projectionVehicle{
			VehicleID: deviceID, DomainID: domainID, MachineType: machineType,
		}
	}
}

// structString 读取 Struct 参数中的字符串值（缺失或非字符串返回空串）。
func structString(fields map[string]*structpb.Value, key string) string {
	if v, ok := fields[key]; ok {
		return v.GetStringValue()
	}
	return ""
}

// ensureDomain 登记地图或设备配置声明的调度域（空串忽略）。
func (p *releaseProjection) ensureDomain(domainID string) {
	if domainID != "" {
		p.domains[domainID] = true
	}
}

// addResource 登记资源静态属性（后出现的冲突组定义覆盖同 ID 的派生缺省值）。
func (p *releaseProjection) addResource(resourceID, conflictGroupID, ownerDomainID string, capacity int64) {
	if resourceID == "" {
		return
	}
	p.resources[resourceID] = &projectionResource{
		ResourceID: resourceID, ConflictGroupID: conflictGroupID,
		OwnerDomainID: ownerDomainID, Capacity: capacity,
	}
}

// vehicleDomain 返回未声明所属域车辆的兜底域：单域站点沿用唯一域，多域站点用
// default，避免把车辆误挂到其他地图域。
func (p *releaseProjection) vehicleDomain() string {
	if len(p.domains) == 1 {
		for id := range p.domains {
			return id
		}
	}
	return defaultProjectionDomain
}

// applyReleaseProjection 在激活事务内写入执行域：
//  1. 调度图整体替换为本次发布（排空检查保证旧版本活跃任务已终态）；
//  2. 调度域补登记（不覆盖既有冻结状态与派发代次）；
//  3. 资源授权父行 upsert（只更新静态容量/归属/冲突组，保留现场保护状态与授权版本）；
//  4. 车辆归属补登记（已有车辆不覆盖所有权与控制版本）；
//  5. 记录投影结果，供对账、幂等复核与回退证据查询。
func (s *Store) applyReleaseProjection(ctx context.Context, tx store.Tx, siteID, activationID,
	releaseID string, p *releaseProjection) (*projectionCounts, error) {
	counts := &projectionCounts{}

	if p.hasMap {
		if _, err := tx.Exec(ctx,
			`DELETE FROM rcs_core.scheduling_graph WHERE site_id=$1`, siteID); err != nil {
			return nil, err
		}
		// 本次激活的节点位姿整体替换（同一 activationId 重投影幂等）；旧激活版本
		// 的位姿保留但不再被订单编译读取（只 JOIN 生效指针）。
		if _, err := tx.Exec(ctx,
			`DELETE FROM rcs_core.map_node_poses
			 WHERE site_id=$1 AND activation_id=$2`, siteID, activationID); err != nil {
			return nil, err
		}
		for _, nodeID := range sortedKeys(p.nodes) {
			n := p.nodes[nodeID]
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_core.map_node_poses
				 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, heading_rad,
				  map_revision, release_id)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				siteID, activationID, n.MapID, n.NodeID, n.FrameID,
				n.XM, n.YM, n.HeadingRad, n.MapRevision, releaseID); err != nil {
				return nil, err
			}
		}
		// 段末可解析性校验（不是全边 wait_point_id == end_node）：走廊边的等待点
		// 可以指向更远的等待位，订单编译按“段末到达第一个合法续段点”收段。
		// 校验内容：等待点在发布的节点位姿中存在（有节点几何时），且从边终点沿
		// 已发布有向边 ≤32 跳可达；不满足则整体回滚激活，不产生半套执行图。
		//
		// release 路径的边界（重要）：addEdge 恒把 WaitPointID 派生为 ToNodeId
		// （见 addEdge 的 waitPoint := e.GetToNodeId()），发布制品格式本身无法表达
		// “入口侧等待点”，因此本处校验守的是端节点位姿/可达性，而不是“等待点填错
		// 方向”那类制品错误——后者只会在绕过发布、直接写调度图时出现，需靠下面
		// 的审计 SQL 兜底，不要以为它守住了发布侧。
		//
		// 审计 SQL（段末候选边，用于直写库环境巡检）：
		//   SELECT edge_id, start_node, end_node, wait_point_id
		//     FROM rcs_core.scheduling_graph
		//    WHERE site_id=$1 AND wait_point_id <> end_node;
		if err := validateProjectionWaitPoints(p); err != nil {
			return nil, err
		}
		for _, edgeID := range sortedKeys(p.edges) {
			e := p.edges[edgeID]
			if e.WaitPointID == "" {
				// 未显式声明等待点时按段末节点补齐，保持 wait_point_id == end_node。
				e.WaitPointID = e.EndNode
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_core.scheduling_graph
				 (site_id, graph_version, edge_id, start_node, end_node, cost_seconds,
				  resource_id, conflict_group_id, wait_point_id, wait_capacity, machine_type)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
				siteID, releaseID, e.EdgeID, e.StartNode, e.EndNode, e.CostSeconds,
				e.ResourceID, e.ConflictGroupID, e.WaitPointID, e.WaitCapacity,
				nullableString(e.MachineType)); err != nil {
				return nil, err
			}
			counts.Edges++
		}
	}

	// 车辆未声明所属域时使用兜底域，保证域行存在（车辆外发按域校验）。
	fallbackDomain := p.vehicleDomain()
	for _, v := range p.vehicles {
		if v.DomainID == "" {
			p.domains[fallbackDomain] = true
			break
		}
	}
	for _, domainID := range sortedKeys(p.domains) {
		// 已存在的域保持运行状态/派发代次（冻结域不因激活被解冻）。
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state)
			 VALUES ($1,$2,'active') ON CONFLICT (domain_id) DO NOTHING`,
			domainID, siteID); err != nil {
			return nil, err
		}
		counts.Domains++
	}

	for _, resourceID := range sortedKeys(p.resources) {
		r := p.resources[resourceID]
		// 只更新静态属性：state 与 authorization_version 保留现场占用/未知保护，
		// 旧授权令牌不因激活被复活，也不因激活被作废。
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.resource_authorizations
			 (site_id, physical_resource_id, authorization_version, state, capacity_unit,
			  owner_domain_id, conflict_group_id, updated_at)
			 VALUES ($1,$2,1,'RELEASED',$3,$4,$5,now())
			 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
			 SET capacity_unit=EXCLUDED.capacity_unit,
			     owner_domain_id=EXCLUDED.owner_domain_id,
			     conflict_group_id=EXCLUDED.conflict_group_id,
			     updated_at=now()`,
			siteID, r.ResourceID, r.Capacity,
			nullableString(r.OwnerDomainID), nullableString(r.ConflictGroupID)); err != nil {
			return nil, err
		}
		counts.Resources++
	}

	for _, vehicleID := range sortedKeys(p.vehicles) {
		v := p.vehicles[vehicleID]
		domainID := v.DomainID
		if domainID == "" {
			domainID = fallbackDomain
		}
		// 已登记车辆保持当前归属与控制版本（在途任务与交接中的车辆不被激活回滚）。
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id, machine_type)
			 VALUES ($1,$2,$3,$4) ON CONFLICT (vehicle_id) DO NOTHING`,
			vehicleID, siteID, domainID, nullableString(v.MachineType)); err != nil {
			return nil, err
		}
		counts.Vehicles++
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.release_projections
		 (site_id, activation_id, release_id, graph_version,
		  domain_count, edge_count, resource_count, vehicle_count)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		 ON CONFLICT (site_id, activation_id) DO UPDATE
		 SET release_id=EXCLUDED.release_id,
		     graph_version=EXCLUDED.graph_version,
		     domain_count=EXCLUDED.domain_count,
		     edge_count=EXCLUDED.edge_count,
		     resource_count=EXCLUDED.resource_count,
		     vehicle_count=EXCLUDED.vehicle_count,
		     projected_at=now()`,
		siteID, activationID, releaseID, releaseID,
		counts.Domains, counts.Edges, counts.Resources, counts.Vehicles); err != nil {
		return nil, err
	}
	return counts, nil
}

// sortedKeys 返回 map 的稳定排序键，保证投影写入顺序确定（并发激活结果可复现）。
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
