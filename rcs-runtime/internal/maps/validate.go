package maps

// 草稿组合校验（D08 地图编辑器校验定位）。
//
// 校验以同一修订的快照为输入：先建 ID 与引用索引，再检查结构、几何、通行约束、
// 物理资源与场景声明。每个问题都带 severity/documentId/objectId/fieldPath，
// 供编辑器定位到具体文档与画布要素；只有 BLOCKING 问题使 passed=false，
// 发布（RequestRelease/FreezeRelease）要求 passed=true 且不含只读文档。

import (
	"fmt"
	"math"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// geometryEndpointToleranceM 是几何首末端点与节点位姿的比对容差（米）。
// 超限说明控制点与节点不匹配，规划会按错误几何计算代价与扫掠包络。
const geometryEndpointToleranceM = 0.05

// validationResult 是单文档校验的中间结果（同时收集文档内的引用索引）。
type validationResult struct {
	issues []*rcsv1.Issue
	nodes  map[string]bool
}

// validateSnapshot 校验整份草稿快照，返回校验报告（含编译器版本与校验时间）。
func validateSnapshot(snap *DraftSnapshot) *rcsv1.ValidationReport {
	return validateDecodedDocs(snap.DraftID, snap.Revision, decodeSnapshotDocs(snap))
}

// validateDecodedDocs 校验已解码文档：从编译快照复用时不再重复 protojson 解析。
func validateDecodedDocs(draftID string, revision int64, decoded []decodedDoc) *rcsv1.ValidationReport {
	report := &rcsv1.ValidationReport{
		DraftId:         draftID,
		DraftRevision:   uint64(revision),
		Passed:          true,
		CompilerVersion: compilerVersion,
		ValidatedAt:     timestamppb.Now(),
	}
	// 文档级：只读文档、解析失败与单文档结构校验。
	docs := make(map[string]*rcsv1.MapDocument, len(decoded))
	nodeIndex := make(map[string]map[string]bool, len(decoded)) // mapId → nodeId 集合
	for _, d := range decoded {
		if d.err != nil {
			report.Issues = append(report.Issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
				"DOCUMENT_CORRUPTED", d.documentID, "", "", "文档无法解析，结构可能损坏"))
			continue
		}
		// 只读文档（含未知字段或声明版本过新）只能查看，发布前必须在新区块中重建（N4）。
		if d.compat == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
			report.Issues = append(report.Issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
				"DOCUMENT_READ_ONLY", d.documentID, "", "",
				"文档含未知字段（只读），只能在新区块中重建后才能发布"))
			continue
		}
		md := d.doc.GetMapDocument()
		if md == nil {
			continue // 外设配置/流程/策略文档本期不做地图引用校验
		}
		if md.GetMapId() == "" {
			md.MapId = d.documentID
		}
		docs[d.documentID] = md
		res := validateMapDocumentStrict(d.documentID, md)
		report.Issues = append(report.Issues, res.issues...)
		nodeIndex[md.GetMapId()] = res.nodes
	}
	// 跨文档：场景声明一致性与跨图连接引用（R10/R4）。
	report.Issues = append(report.Issues, validateCrossDocument(docs, nodeIndex)...)

	for _, is := range report.Issues {
		if is.GetSeverity() == rcsv1.Issue_SEVERITY_BLOCKING ||
			is.GetSeverity() == rcsv1.Issue_SEVERITY_UNSPECIFIED {
			report.Passed = false
			break
		}
	}
	return report
}

// issue 构造带定位信息的问题项（severity/documentId/objectId/fieldPath）。
func issue(sev rcsv1.Issue_Severity, code, documentID, objectID, fieldPath, msg string) *rcsv1.Issue {
	return &rcsv1.Issue{
		Code: code, Message: msg, Severity: sev,
		DocumentId: documentID, ObjectId: objectID, FieldPath: fieldPath,
	}
}

// validateMapDocumentStrict 校验单个地图文档：结构与几何、通行与车型约束、
// 工位与场景入口、区域与冲突组。返回问题项与节点索引（供跨文档引用检查）。
func validateMapDocumentStrict(docID string, md *rcsv1.MapDocument) validationResult {
	res := validationResult{nodes: make(map[string]bool, len(md.GetNodes()))}
	add := func(sev rcsv1.Issue_Severity, code, objectID, fieldPath, msg string) {
		res.issues = append(res.issues, issue(sev, code, docID, objectID, fieldPath, msg))
	}
	if len(md.GetNodes()) == 0 {
		add(rcsv1.Issue_SEVERITY_BLOCKING, "ROAD_NETWORK_EMPTY", "", "nodes", "路网点为空")
	}

	// 节点：ID 唯一、用途与等待容量一致、允许车头方向与转向约束取值有效。
	for i, n := range md.GetNodes() {
		path := fmt.Sprintf("nodes[%d]", i)
		if strings.TrimSpace(n.GetNodeId()) == "" {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "NODE_ID_MISSING", "", path+".nodeId", "节点缺少 nodeId")
			continue
		}
		if res.nodes[n.GetNodeId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "DUPLICATE_NODE_ID", n.GetNodeId(), path+".nodeId",
				"节点 ID 重复: "+n.GetNodeId())
		}
		res.nodes[n.GetNodeId()] = true
		// PASS_THROUGH 表示仅可通过，要求 waitingCapacity=0（03 §3 节点业务语义）。
		if n.GetPurpose() == rcsv1.MapNode_NODE_PURPOSE_PASS_THROUGH && n.GetWaitingCapacity() != 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "NODE_PASS_THROUGH_CAPACITY", n.GetNodeId(),
				path+".waitingCapacity", "仅通过点要求 waitingCapacity=0")
		}
		if n.GetPose() == nil {
			add(rcsv1.Issue_SEVERITY_WARNING, "NODE_POSE_MISSING", n.GetNodeId(), path+".pose",
				"节点缺少位姿，几何与长度只能按边声明估计")
		}
	}

	// 边：端点引用、自环、几何控制点、宽度与限速取值。
	edgeIDs := make(map[string]bool, len(md.GetEdges()))
	nodePose := make(map[string]*rcsv1.Pose, len(md.GetNodes()))
	for _, n := range md.GetNodes() {
		nodePose[n.GetNodeId()] = n.GetPose()
	}
	for i, e := range md.GetEdges() {
		path := fmt.Sprintf("edges[%d]", i)
		if strings.TrimSpace(e.GetEdgeId()) == "" {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_ID_MISSING", "", path+".edgeId", "边缺少 edgeId")
			continue
		}
		if edgeIDs[e.GetEdgeId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "DUPLICATE_EDGE_ID", e.GetEdgeId(), path+".edgeId",
				"边 ID 重复: "+e.GetEdgeId())
		}
		edgeIDs[e.GetEdgeId()] = true
		if !res.nodes[e.GetFromNodeId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_NODE_MISSING", e.GetEdgeId(), path+".fromNodeId",
				"边起点引用不存在的节点: "+e.GetFromNodeId())
		}
		if !res.nodes[e.GetToNodeId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_NODE_MISSING", e.GetEdgeId(), path+".toNodeId",
				"边终点引用不存在的节点: "+e.GetToNodeId())
		}
		if e.GetFromNodeId() == e.GetToNodeId() {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_SELF_LOOP", e.GetEdgeId(), path,
				"边起点终点相同（自环）: "+e.GetEdgeId())
		}
		// 几何固定 4 点三次贝塞尔（含首末端点）；点数不符或端点超容差阻断（R6）。
		if pts := e.GetGeometryPoints(); len(pts) != 0 {
			if len(pts) != 4 {
				add(rcsv1.Issue_SEVERITY_BLOCKING, "GEOMETRY_POINT_COUNT", e.GetEdgeId(), path+".geometryPoints",
					fmt.Sprintf("曲线控制点必须为 4 个，实际 %d 个", len(pts)))
			} else if mismatch := geometryEndpointMismatch(pts, nodePose[e.GetFromNodeId()], nodePose[e.GetToNodeId()]); mismatch != "" {
				add(rcsv1.Issue_SEVERITY_BLOCKING, "GEOMETRY_ENDPOINT_MISMATCH", e.GetEdgeId(),
					path+".geometryPoints", mismatch)
			}
		}
		if e.LeftWidthM != nil && e.GetLeftWidthM() < 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_WIDTH_NEGATIVE", e.GetEdgeId(), path+".leftWidthM",
				"左侧可行宽度不能为负")
		}
		if e.RightWidthM != nil && e.GetRightWidthM() < 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_WIDTH_NEGATIVE", e.GetEdgeId(), path+".rightWidthM",
				"右侧可行宽度不能为负")
		}
		if e.LeftWidthM != nil && e.RightWidthM != nil && e.GetLeftWidthM() == 0 && e.GetRightWidthM() == 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_WIDTH_ZERO", e.GetEdgeId(), path,
				"两侧可行宽度均为 0，边不可通行")
		}
		if e.SpeedLimitMps != nil && e.GetSpeedLimitMps() <= 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_SPEED_LIMIT_INVALID", e.GetEdgeId(), path+".speedLimitMps",
				"边限速必须大于 0")
		}
		if e.MaxLoadKg != nil && e.GetMaxLoadKg() < 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "EDGE_LOAD_LIMIT_INVALID", e.GetEdgeId(), path+".maxLoadKg",
				"边载重上限不能为负")
		}
	}

	// 连接：源/目标节点、落点、跨层设施成对声明与容量语义（R4/R9）。
	for i, c := range md.GetConnections() {
		path := fmt.Sprintf("connections[%d]", i)
		if !res.nodes[c.GetFromNodeId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "CONNECTION_NODE_MISSING", c.GetConnectionId(), path+".fromNodeId",
				"连接源节点引用不存在: "+c.GetFromNodeId())
		}
		if c.GetFromDockNodeId() != "" && !res.nodes[c.GetFromDockNodeId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "CONNECTION_DOCK_NODE_MISSING", c.GetConnectionId(),
				path+".fromDockNodeId", "连接源落点引用不存在: "+c.GetFromDockNodeId())
		}
		if c.Capacity != nil && c.GetCapacity() == 0 {
			add(rcsv1.Issue_SEVERITY_WARNING, "CONNECTION_CAPACITY_ZERO", c.GetConnectionId(), path+".capacity",
				"连接容量为 0，表示禁止通行")
		}
		if c.GetConnectionType() == rcsv1.MapConnection_CONNECTION_TYPE_CROSS_FLOOR && c.GetFacility() == nil {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "FACILITY_PAIR_MISSING", c.GetConnectionId(), path+".facility",
				"跨层连接必须声明设施（电梯等）并成对配置进出方向")
		}
	}

	// 工位：节点引用与 (sourceId, externalStationCode, layer) 唯一（03 §3 外部工位）。
	stationKeys := make(map[string]bool, len(md.GetExternalStations()))
	for i, s := range md.GetExternalStations() {
		path := fmt.Sprintf("externalStations[%d]", i)
		if !res.nodes[s.GetStationPointId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "STATION_POINT_MISSING", s.GetExternalStationCode(),
				path+".stationPointId", "工位 stationPointId 引用不存在的节点: "+s.GetStationPointId())
		}
		key := fmt.Sprintf("%s|%s|%d", s.GetSourceId(), s.GetExternalStationCode(), s.GetLayer())
		if stationKeys[key] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "STATION_KEY_DUPLICATE", s.GetExternalStationCode(), path,
				"工位映射键重复（sourceId+externalStationCode+layer）")
		}
		stationKeys[key] = true
	}

	// 区域：几何与限速取值。
	regionIDs := make(map[string]bool, len(md.GetRegions()))
	for i, r := range md.GetRegions() {
		path := fmt.Sprintf("regions[%d]", i)
		if regionIDs[r.GetRegionId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "DUPLICATE_REGION_ID", r.GetRegionId(), path+".regionId",
				"区域 ID 重复: "+r.GetRegionId())
		}
		regionIDs[r.GetRegionId()] = true
		if len(r.GetPolygon()) != 0 && len(r.GetPolygon()) < 3 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "REGION_POLYGON_INVALID", r.GetRegionId(), path+".polygon",
				"区域多边形至少需要 3 个顶点")
		}
		if r.SpeedLimitMps != nil && r.GetSpeedLimitMps() <= 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "REGION_SPEED_LIMIT_INVALID", r.GetRegionId(),
				path+".speedLimitMps", "区域限速必须大于 0")
		}
	}

	// 场景：入口引用与地图范围。
	seenScene := make(map[string]bool, len(md.GetScenes()))
	for i, sc := range md.GetScenes() {
		path := fmt.Sprintf("scenes[%d]", i)
		if seenScene[sc.GetSceneId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "DUPLICATE_SCENE_ID", sc.GetSceneId(), path+".sceneId",
				"同一文档内场景 ID 重复: "+sc.GetSceneId())
		}
		seenScene[sc.GetSceneId()] = true
		if len(sc.GetMapIds()) == 0 {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "SCENE_MAP_IDS_EMPTY", sc.GetSceneId(), path+".mapIds",
				"场景必须声明地图范围")
		}
		for j, p := range sc.GetEntryPoints() {
			if p.GetMapId() != "" && p.GetMapId() != md.GetMapId() {
				continue // 跨图入口由目标文档校验
			}
			if !res.nodes[p.GetNodeId()] {
				add(rcsv1.Issue_SEVERITY_BLOCKING, "SCENE_ENTRY_POINT_MISSING", sc.GetSceneId(),
					fmt.Sprintf("%s.entryPoints[%d].nodeId", path, j),
					"场景入口引用不存在的节点: "+p.GetNodeId())
			}
		}
	}

	// 冲突组：ID 唯一与容量语义。
	cgIDs := make(map[string]bool, len(md.GetConflictGroups()))
	for i, cg := range md.GetConflictGroups() {
		path := fmt.Sprintf("conflictGroups[%d]", i)
		if cgIDs[cg.GetConflictGroupId()] {
			add(rcsv1.Issue_SEVERITY_BLOCKING, "DUPLICATE_CONFLICT_GROUP", cg.GetConflictGroupId(),
				path+".conflictGroupId", "冲突组 ID 重复: "+cg.GetConflictGroupId())
		}
		cgIDs[cg.GetConflictGroupId()] = true
		if cg.GetCapacity() == 0 {
			add(rcsv1.Issue_SEVERITY_WARNING, "CONFLICT_GROUP_CAPACITY_ZERO", cg.GetConflictGroupId(),
				path+".capacity", "冲突组容量为 0，物理资源将无法被调度使用")
		}
	}
	return res
}

// geometryEndpointMismatch 校验曲线首末端点与起止节点位姿的偏差，返回问题描述（空=通过）。
func geometryEndpointMismatch(pts []*rcsv1.MapPoint, from, to *rcsv1.Pose) string {
	if from != nil {
		if d := math.Hypot(pts[0].GetXM()-from.GetXM(), pts[0].GetYM()-from.GetYM()); d > geometryEndpointToleranceM {
			return fmt.Sprintf("曲线起点与起点节点偏差 %.3f m 超过容差", d)
		}
	}
	if to != nil {
		last := pts[len(pts)-1]
		if d := math.Hypot(last.GetXM()-to.GetXM(), last.GetYM()-to.GetYM()); d > geometryEndpointToleranceM {
			return fmt.Sprintf("曲线终点与终点节点偏差 %.3f m 超过容差", d)
		}
	}
	return ""
}

// validateCrossDocument 校验跨文档约束：同一 sceneId 的声明必须一致（R10），
// 跨图连接的地图与落点必须在本草稿快照中可解析（R4）。
func validateCrossDocument(docs map[string]*rcsv1.MapDocument, nodeIndex map[string]map[string]bool) []*rcsv1.Issue {
	var issues []*rcsv1.Issue
	// 场景按 sceneId 聚合：mapIds/entryPoints/allowedVehicleTypes 必须完全一致。
	sceneOwner := make(map[string]string) // sceneId → 首个声明文档
	sceneSig := make(map[string]string)   // sceneId → 声明签名
	for docID, md := range docs {
		for _, sc := range md.GetScenes() {
			sig := sceneSignature(sc)
			if owner, ok := sceneOwner[sc.GetSceneId()]; ok {
				if sceneSig[sc.GetSceneId()] != sig {
					issues = append(issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
						"SCENE_DECLARATION_CONFLICT", docID, sc.GetSceneId(), "scenes",
						"同一 sceneId 在文档 "+owner+" 与本文档的声明不一致"))
				}
				continue
			}
			sceneOwner[sc.GetSceneId()] = docID
			sceneSig[sc.GetSceneId()] = sig
		}
	}
	for docID, md := range docs {
		for i, c := range md.GetConnections() {
			path := fmt.Sprintf("connections[%d]", i)
			if c.GetFromMapId() != "" && c.GetFromMapId() != md.GetMapId() {
				issues = append(issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
					"CONNECTION_MAP_MISMATCH", docID, c.GetConnectionId(), path+".fromMapId",
					"连接源地图与所属文档地图不一致"))
			}
			if to, ok := nodeIndex[c.GetToMapId()]; ok {
				if !to[c.GetToNodeId()] {
					issues = append(issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
						"CONNECTION_NODE_MISSING", docID, c.GetConnectionId(), path+".toNodeId",
						"连接目标节点在目标地图中不存在: "+c.GetToNodeId()))
				}
				if c.GetToDockNodeId() != "" && !to[c.GetToDockNodeId()] {
					issues = append(issues, issue(rcsv1.Issue_SEVERITY_BLOCKING,
						"CONNECTION_DOCK_NODE_MISSING", docID, c.GetConnectionId(), path+".toDockNodeId",
						"连接目标落点在目标地图中不存在: "+c.GetToDockNodeId()))
				}
			} else if c.GetToMapId() != "" {
				issues = append(issues, issue(rcsv1.Issue_SEVERITY_WARNING,
					"CROSS_MAP_NOT_IN_DRAFT", docID, c.GetConnectionId(), path+".toMapId",
					"连接目标地图不在本草稿中: "+c.GetToMapId()))
			}
		}
	}
	return issues
}

// sceneSignature 生成场景声明签名（地图范围、入口与车型排序后拼接），
// 用于跨图一致性比较；签名相同才视为同一场景声明。
func sceneSignature(sc *rcsv1.MapScene) string {
	parts := append([]string{}, sc.GetMapIds()...)
	sortStrings(parts)
	entries := make([]string, 0, len(sc.GetEntryPoints()))
	for _, p := range sc.GetEntryPoints() {
		entries = append(entries, p.GetMapId()+"/"+p.GetNodeId())
	}
	sortStrings(entries)
	vehicles := append([]string{}, sc.GetAllowedVehicleTypes()...)
	sortStrings(vehicles)
	return strings.Join(parts, ",") + "|" + strings.Join(entries, ",") + "|" + strings.Join(vehicles, ",")
}

// sortStrings 就地排序字符串切片（小规模数据，避免额外依赖开销）。
func sortStrings(items []string) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j] < items[j-1]; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}
