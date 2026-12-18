package maps

// 导入预览与提交（D08 地图编辑器导入，PreviewImport/ApplyImport）。
//
// PreviewImport 是客户端流：首帧必须是 header（且仅一次），后续 data 块累积为源报文；
// 服务端按格式解析出候选文档、源 ID 映射与待补项，签发 importId 并持久化候选
// （TTL 默认 30 分钟，站点可配）。ApplyImport 校验 importId + 预期修订 + 已确认映射，
// 复用批量变更事务一次写入（全成或全败），过期候选返回 409 IMPORT_EXPIRED。
//
// 三类导入映射（18 §5.1）：仿真器几何、编辑器导出（{mapId}-edit.json）、RCS 地图配置包；
// 布局结果沿用布局接收报文语义。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// maxImportBody 限制单次导入源报文大小（R11：单包 ≤ 64 MiB）。
const maxImportBody = 64 << 20

// importCandidate 是解析得到的一个候选文档（文档 ID、来源地图 ID 与文档本体）。
type importCandidate struct {
	DocumentID  string
	SourceMapID string
	Doc         *rcsv1.DraftDocument
	Unmapped    []string
}

// PreviewImport 接收客户端流导入源，解析候选并签发 importId（首帧 header，仅一次）。
func (s *Service) PreviewImport(stream rcsv1.MapRelease_PreviewImportServer) error {
	var header *rcsv1.ImportUploadHeader
	var buf []byte
	chunks := 0
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		chunks++
		if h := chunk.GetHeader(); h != nil {
			if header != nil {
				return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 首帧后不允许再次发送 header")
			}
			if chunks != 1 {
				return status.Error(codes.InvalidArgument, "INVALID_REQUEST: header 必须为流首帧")
			}
			header = h
			continue
		}
		if header == nil {
			return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 首帧必须是 header")
		}
		buf = append(buf, chunk.GetData()...)
		if len(buf) > maxImportBody {
			return status.Error(codes.ResourceExhausted, "BACKPRESSURE: 导入报文超过 64 MiB 上限")
		}
	}
	if header == nil {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少首帧 header")
	}
	if err := s.checkSite(stream.Context(), header.GetContext()); err != nil {
		return err
	}
	if header.GetFormat() == rcsv1.ImportFormat_IMPORT_FORMAT_UNSPECIFIED {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少导入格式")
	}
	if header.GetDraftId() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 draftId")
	}
	if header.GetTotalSizeBytes() != 0 && uint64(len(buf)) != header.GetTotalSizeBytes() {
		return status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 源字节数 %d 与声明 %d 不符", len(buf), header.GetTotalSizeBytes())
	}
	sum := sha256.Sum256(buf)
	if len(header.GetSha256()) > 0 && hex.EncodeToString(header.GetSha256()) != hex.EncodeToString(sum[:]) {
		return status.Error(codes.InvalidArgument, "ARTIFACT_DIGEST_MISMATCH: 源摘要与声明不符")
	}
	snap, err := s.store.LoadSnapshot(stream.Context(), header.GetDraftId(), header.GetDraftRevision())
	if err != nil {
		return err
	}

	candidates, issues, pending, err := parseImport(header.GetFormat(), buf)
	if err != nil {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error())
	}
	if len(candidates) == 0 {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 源报文未解析出任何地图文档")
	}

	formatVersion := header.GetFormatVersion()
	if formatVersion == "" {
		formatVersion = defaultImportFormatVersion(header.GetFormat())
	}
	now := s.opts.Now()
	preview := &rcsv1.ImportPreview{
		ImportId: newImportID(), DraftId: header.GetDraftId(), DraftRevision: uint64(snap.Revision),
		Format: header.GetFormat(), FormatVersion: formatVersion, SourceSha256: sum[:],
		Issues: issues, PendingItems: pending, SourceRef: header.GetSourceRef(),
		ExpiresAt: timestamppb.New(now.Add(s.opts.ImportTTL)),
	}
	docsJSON := make([]storedImportDocument, 0, len(candidates))
	for _, c := range candidates {
		raw, err := protojson.Marshal(c.Doc)
		if err != nil {
			return status.Error(codes.Internal, "INTERNAL_ERROR: 候选文档编码失败")
		}
		docSum := sha256.Sum256(raw)
		md := c.Doc.GetMapDocument()
		preview.Documents = append(preview.Documents, &rcsv1.ImportDocument{
			DocumentId: c.DocumentID, SourceMapId: c.SourceMapID,
			SuggestedTargetMapId: c.SourceMapID, SuggestedCreateNewMap: true,
			NodeCount: uint32(len(md.GetNodes())), EdgeCount: uint32(len(md.GetEdges())),
			RegionCount: uint32(len(md.GetRegions())), ConnectionCount: uint32(len(md.GetConnections())),
			Sha256: docSum[:], UnmappedFields: c.Unmapped,
		})
		preview.IdMappings = append(preview.IdMappings, importMappings(c, md)...)
		docsJSON = append(docsJSON, storedImportDocument{
			DocumentID: c.DocumentID, SourceMapID: c.SourceMapID, Content: raw,
		})
	}
	if err := s.store.saveImportPreview(stream.Context(), s.siteID, preview, docsJSON,
		now.Add(s.opts.ImportTTL)); err != nil {
		return err
	}
	return stream.SendAndClose(preview)
}

// storedImportDocument 是候选文档的持久化形态（documentId + 源地图 + protojson 内容）。
type storedImportDocument struct {
	DocumentID  string `json:"documentId"`
	SourceMapID string `json:"sourceMapId"`
	Content     []byte `json:"content"`
}

// saveImportPreview 持久化导入候选：绑定站点/草稿/修订/格式/源摘要与映射建议，
// 过期后必须重新预览（R5）。
func (s *Store) saveImportPreview(ctx context.Context, siteID string, preview *rcsv1.ImportPreview,
	docs []storedImportDocument, expiresAt time.Time) error {
	raw, err := protojson.Marshal(preview)
	if err != nil {
		return status.Error(codes.Internal, "INTERNAL_ERROR: 导入候选编码失败")
	}
	docsRaw, err := json.Marshal(docs)
	if err != nil {
		return status.Error(codes.Internal, "INTERNAL_ERROR: 候选文档编码失败")
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO rcs_map.import_previews
		 (import_id, site_id, draft_id, draft_revision, format, format_version,
		  source_sha256, source_ref, documents, preview, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		preview.GetImportId(), siteID, preview.GetDraftId(), preview.GetDraftRevision(),
		int32(preview.GetFormat()), preview.GetFormatVersion(),
		hex.EncodeToString(preview.GetSourceSha256()), preview.GetSourceRef(),
		docsRaw, raw, expiresAt); err != nil {
		return err
	}
	return nil
}

// loadImportPreview 读取导入候选、候选文档与有效期：不存在返回 IMPORT_NOT_FOUND。
// 有效期以数据库列 expires_at 为权威（运维可提前回收候选）。
func (s *Store) loadImportPreview(ctx context.Context, importID string) (*rcsv1.ImportPreview,
	[]storedImportDocument, time.Time, error) {
	var previewRaw, docsRaw []byte
	var expiresAt time.Time
	err := s.db.QueryRow(ctx,
		`SELECT preview, documents, expires_at FROM rcs_map.import_previews WHERE import_id=$1`, importID).
		Scan(&previewRaw, &docsRaw, &expiresAt)
	if errors.Is(err, store.ErrNoRows) {
		return nil, nil, time.Time{}, status.Error(codes.NotFound, "IMPORT_NOT_FOUND: 导入候选不存在或已被回收")
	}
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	preview := &rcsv1.ImportPreview{}
	if err := protojson.Unmarshal(previewRaw, preview); err != nil {
		return nil, nil, time.Time{}, status.Error(codes.DataLoss, "IMPORT_CORRUPTED: 导入候选损坏")
	}
	var docs []storedImportDocument
	if err := json.Unmarshal(docsRaw, &docs); err != nil {
		return nil, nil, time.Time{}, status.Error(codes.DataLoss, "IMPORT_CORRUPTED: 导入候选文档损坏")
	}
	return preview, docs, expiresAt, nil
}

// ApplyImport 提交导入：校验候选有效期与预期修订，应用已确认映射与文档决策后
// 复用批量变更事务写入草稿（全成或全败）。
func (s *Service) ApplyImport(ctx context.Context, req *rcsv1.ApplyImportRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if req.GetImportId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 importId")
	}
	preview, docs, expiresAt, err := s.store.loadImportPreview(ctx, req.GetImportId())
	if err != nil {
		return nil, err
	}
	if preview.GetDraftId() != req.GetDraftId() {
		return nil, status.Error(codes.FailedPrecondition, "IMPORT_DRAFT_MISMATCH: 导入候选属于其他草稿")
	}
	if !expiresAt.IsZero() && expiresAt.Before(s.opts.Now()) {
		return nil, status.Error(codes.FailedPrecondition, "IMPORT_EXPIRED: 导入候选已过期，请重新预览")
	}
	if preview.GetDraftRevision() != req.GetExpectedDraftRevision() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"IMPORT_REVISION_CONFLICT: 候选基于修订 %d，提交声明 %d",
			preview.GetDraftRevision(), req.GetExpectedDraftRevision())
	}
	if err := checkConfirmedMappings(preview, req.GetConfirmedMappings()); err != nil {
		return nil, err
	}
	decisions := make(map[string]*rcsv1.ImportDocumentDecision, len(req.GetDecisions()))
	for _, d := range req.GetDecisions() {
		decisions[d.GetDocumentId()] = d
	}

	changes := make([]DraftChange, 0, len(docs))
	payload := make([]*rcsv1.DraftDocument, 0, len(docs))
	mappings := mergedMappings(preview.GetIdMappings(), req.GetConfirmedMappings())
	for _, d := range docs {
		doc := &rcsv1.DraftDocument{}
		if err := protojson.Unmarshal(d.Content, doc); err != nil {
			return nil, status.Errorf(codes.DataLoss, "IMPORT_CORRUPTED: 候选文档 %s 无法解析", d.DocumentID)
		}
		targetID := d.DocumentID
		if dec, ok := decisions[d.DocumentID]; ok {
			if dec.GetTargetMapId() != "" {
				targetID = dec.GetTargetMapId()
			}
			if dec.GetCreateNewMap() && dec.GetTargetMapId() != "" {
				targetID = dec.GetTargetMapId()
			}
		}
		if md := doc.GetMapDocument(); md != nil {
			applyIDMappings(md, mappings)
			if targetID != d.DocumentID {
				md.MapId = targetID
			}
		}
		doc.DocumentId = targetID
		content, err := encodeDraftDocument(doc)
		if err != nil {
			return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 文档编码失败")
		}
		changes = append(changes, DraftChange{
			Put:                 &DraftDocument{DocumentId: targetID, Content: content},
			SchemaVersion:       draftDocumentSchemaVersion(doc),
			WriterSchemaVersion: req.GetWriterSchemaVersion(),
		})
		payload = append(payload, doc)
	}
	if err := validateWriteRequest(req, req.GetWriterSchemaVersion(), payload); err != nil {
		return nil, err
	}
	return s.store.ApplyDraftChanges(ctx, ApplyChangesInput{
		DraftID:          req.GetDraftId(),
		ExpectedRevision: req.GetExpectedDraftRevision(),
		OperationID:      req.GetOperationId(),
		RequestDigest: requestDigest(req.GetDraftId(), req.GetExpectedDraftRevision(),
			req.GetWriterSchemaVersion(), changes),
		WriterSchemaVersion: req.GetWriterSchemaVersion(),
		Changes:             changes,
	})
}

// checkConfirmedMappings 校验已确认映射必须是预览建议的子集（sourceId 与目标地图一致），
// 防止调用方在确认阶段引入预览未覆盖的改名。
func checkConfirmedMappings(preview *rcsv1.ImportPreview, confirmed []*rcsv1.ImportIdMapping) error {
	if len(confirmed) == 0 {
		return nil
	}
	suggested := make(map[string]*rcsv1.ImportIdMapping, len(preview.GetIdMappings()))
	for _, m := range preview.GetIdMappings() {
		suggested[m.GetSourceId()] = m
	}
	for _, m := range confirmed {
		origin, ok := suggested[m.GetSourceId()]
		if !ok {
			return status.Errorf(codes.FailedPrecondition,
				"IMPORT_MAPPING_CONFLICT: 源对象 %s 不在预览映射中", m.GetSourceId())
		}
		if m.GetTargetMapId() != "" && m.GetTargetMapId() != origin.GetTargetMapId() {
			return status.Errorf(codes.FailedPrecondition,
				"IMPORT_MAPPING_CONFLICT: 源对象 %s 的目标地图与预览不一致", m.GetSourceId())
		}
	}
	return nil
}

// mergedMappings 合并预览建议与已确认映射（确认值优先），用于提交时改名。
func mergedMappings(suggested, confirmed []*rcsv1.ImportIdMapping) map[string]string {
	out := make(map[string]string, len(suggested))
	for _, m := range suggested {
		out[m.GetSourceId()] = m.GetTargetId()
	}
	for _, m := range confirmed {
		if m.GetTargetId() != "" {
			out[m.GetSourceId()] = m.GetTargetId()
		}
	}
	return out
}

// applyIDMappings 按确认映射改写文档内对象 ID 与引用（节点/边/区域/连接/工位）。
// 只做恒等改名：未被映射覆盖的 ID 保持不变。
func applyIDMappings(md *rcsv1.MapDocument, mappings map[string]string) {
	rename := func(id string) string {
		if v, ok := mappings[id]; ok && v != "" {
			return v
		}
		return id
	}
	for _, n := range md.GetNodes() {
		n.NodeId = rename(n.GetNodeId())
	}
	for _, e := range md.GetEdges() {
		e.EdgeId = rename(e.GetEdgeId())
		e.FromNodeId = rename(e.GetFromNodeId())
		e.ToNodeId = rename(e.GetToNodeId())
	}
	for _, r := range md.GetRegions() {
		r.RegionId = rename(r.GetRegionId())
	}
	for _, c := range md.GetConnections() {
		c.ConnectionId = rename(c.GetConnectionId())
		c.FromNodeId = rename(c.GetFromNodeId())
		c.ToNodeId = rename(c.GetToNodeId())
		c.FromDockNodeId = rename(c.GetFromDockNodeId())
		c.ToDockNodeId = rename(c.GetToDockNodeId())
	}
	for _, s := range md.GetExternalStations() {
		s.StationPointId = rename(s.GetStationPointId())
	}
	for _, sc := range md.GetScenes() {
		for _, p := range sc.GetEntryPoints() {
			p.NodeId = rename(p.GetNodeId())
		}
	}
}

// importMappings 生成候选文档的对象 ID 映射建议（源 ID = 目标 ID，目标地图为源地图）。
func importMappings(c importCandidate, md *rcsv1.MapDocument) []*rcsv1.ImportIdMapping {
	var out []*rcsv1.ImportIdMapping
	add := func(id string, kind rcsv1.MapObjectKind) {
		if id == "" {
			return
		}
		out = append(out, &rcsv1.ImportIdMapping{
			SourceId: id, TargetId: id, TargetMapId: c.SourceMapID, Kind: kind,
		})
	}
	for _, n := range md.GetNodes() {
		add(n.GetNodeId(), rcsv1.MapObjectKind_MAP_OBJECT_KIND_NODE)
	}
	for _, e := range md.GetEdges() {
		add(e.GetEdgeId(), rcsv1.MapObjectKind_MAP_OBJECT_KIND_EDGE)
	}
	for _, r := range md.GetRegions() {
		add(r.GetRegionId(), rcsv1.MapObjectKind_MAP_OBJECT_KIND_REGION)
	}
	for _, cn := range md.GetConnections() {
		add(cn.GetConnectionId(), rcsv1.MapObjectKind_MAP_OBJECT_KIND_CONNECTION)
	}
	for _, s := range md.GetExternalStations() {
		add(s.GetExternalStationCode(), rcsv1.MapObjectKind_MAP_OBJECT_KIND_EXTERNAL_STATION)
	}
	return out
}

// newImportID 生成导入候选标识（随机 hex，不承载业务信息）。
func newImportID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand 失败属运行环境异常
	}
	return "imp-" + hex.EncodeToString(b)
}

// defaultImportFormatVersion 返回各导入格式的默认版本标识（header 未声明时使用）。
func defaultImportFormatVersion(format rcsv1.ImportFormat) string {
	switch format {
	case rcsv1.ImportFormat_IMPORT_FORMAT_SIMULATOR_GEOMETRY:
		return "simulator-geometry-v1"
	case rcsv1.ImportFormat_IMPORT_FORMAT_MAP_EDITOR_EXPORT:
		return "map-editor-export-v1"
	case rcsv1.ImportFormat_IMPORT_FORMAT_RCS_MAP_PACKAGE:
		return "rcs-map-package-v1"
	case rcsv1.ImportFormat_IMPORT_FORMAT_WAREHOUSE_LAYOUT_RESULT:
		return "warehouse-layout-v1"
	default:
		return ""
	}
}

// parseImport 按格式解析源报文，返回候选文档、问题项与待补项。
func parseImport(format rcsv1.ImportFormat, body []byte) (
	[]importCandidate, []*rcsv1.Issue, []*rcsv1.ImportPendingItem, error) {
	switch format {
	case rcsv1.ImportFormat_IMPORT_FORMAT_SIMULATOR_GEOMETRY:
		return parseSimulatorGeometry(body)
	case rcsv1.ImportFormat_IMPORT_FORMAT_MAP_EDITOR_EXPORT:
		return parseMapEditorExport(body)
	case rcsv1.ImportFormat_IMPORT_FORMAT_RCS_MAP_PACKAGE:
		return parseRCSMapPackage(body)
	case rcsv1.ImportFormat_IMPORT_FORMAT_WAREHOUSE_LAYOUT_RESULT:
		return parseWarehouseLayout(body)
	default:
		return nil, nil, nil, fmt.Errorf("不支持的导入格式 %s", format)
	}
}

// simulatorLayout 是仿真器 MapGeometry 与布局结果共用的几何报文结构。
type simulatorLayout struct {
	Id      string `json:"id"`
	MapId   string `json:"mapId"`
	Floor   int    `json:"floor"`
	Content struct {
		Points []struct {
			Id string  `json:"id"`
			X  float64 `json:"x"`
			Y  float64 `json:"y"`
		} `json:"points"`
		Lines []struct {
			Id            string `json:"id"`
			StartPointId  string `json:"startPointId"`
			EndPointId    string `json:"endPointId"`
			Bidirectional bool   `json:"bidirectional"`
			StartId       string `json:"start_id"`
			EndId         string `json:"end_id"`
		} `json:"lines"`
		StorageLocations []struct {
			Id      string `json:"id"`
			PointId string `json:"pointId"`
		} `json:"storageLocations"`
		Locations []struct {
			Id      string `json:"id"`
			PointId string `json:"pointId"`
		} `json:"locations"`
	} `json:"content"`
	Maps []json.RawMessage `json:"maps"`
}

// parseSimulatorGeometry 解析仿真器 MapGeometry：节点对应路网点，线路生成有向边，
// 库位/工位映射转换为 externalStations 并标注待补（WMS 映射与物理资源）。
func parseSimulatorGeometry(body []byte) ([]importCandidate, []*rcsv1.Issue, []*rcsv1.ImportPendingItem, error) {
	var top simulatorLayout
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, nil, nil, fmt.Errorf("仿真器几何报文无法解析: %v", err)
	}
	if len(top.Maps) > 0 {
		// 兼容布局结果信封（maps[]）：逐张图解析。
		var candidates []importCandidate
		var issues []*rcsv1.Issue
		var pending []*rcsv1.ImportPendingItem
		for _, raw := range top.Maps {
			c, is, p, err := parseSimulatorGeometry(raw)
			if err != nil {
				return nil, nil, nil, err
			}
			candidates = append(candidates, c...)
			issues = append(issues, is...)
			pending = append(pending, p...)
		}
		return candidates, issues, pending, nil
	}
	mapID := firstNonEmpty(top.MapId, top.Id)
	if mapID == "" {
		return nil, nil, nil, fmt.Errorf("仿真器几何缺少 mapId/id")
	}
	md := &rcsv1.MapDocument{MapId: mapID, FloorId: fmt.Sprintf("F%d", top.Floor)}
	stationPoints := make(map[string]string)
	for _, loc := range append(top.Content.StorageLocations, top.Content.Locations...) {
		stationPoints[loc.PointId] = loc.Id
	}
	for _, p := range top.Content.Points {
		node := &rcsv1.MapNode{NodeId: p.Id, Pose: &rcsv1.Pose{XM: p.X, YM: p.Y}}
		if stationCode, ok := stationPoints[p.Id]; ok {
			node.Purpose = rcsv1.MapNode_NODE_PURPOSE_STORAGE
			node.StationPointId = stationCode
			md.ExternalStations = append(md.ExternalStations, &rcsv1.ExternalStationBinding{
				SourceId: "simulator", ExternalStationCode: stationCode,
				Layer: 1, StationPointId: p.Id,
			})
		}
		md.Nodes = append(md.Nodes, node)
	}
	for _, l := range top.Content.Lines {
		start, end := firstNonEmpty(l.StartPointId, l.StartId), firstNonEmpty(l.EndPointId, l.EndId)
		md.Edges = append(md.Edges, &rcsv1.MapEdge{
			EdgeId: l.Id, FromNodeId: start, ToNodeId: end, RoadClass: rcsv1.MapEdge_BRANCH,
		})
		if l.Bidirectional {
			// 双向线生成两条有向边，反向边 ID 加后缀，几何由编译器按反向重算。
			md.Edges = append(md.Edges, &rcsv1.MapEdge{
				EdgeId: l.Id + "_rev", FromNodeId: end, ToNodeId: start,
				RoadClass: rcsv1.MapEdge_BRANCH,
			})
		}
	}
	cand := importCandidate{
		DocumentID: mapID, SourceMapID: mapID,
		Doc:      &rcsv1.DraftDocument{DocumentId: mapID, Content: &rcsv1.DraftDocument_MapDocument{MapDocument: md}},
		Unmapped: []string{"content.texts", "content.vehicles"},
	}
	pending := []*rcsv1.ImportPendingItem{
		{Code: "IMPORT_UNIT_UNDECLARED", FieldPath: "frameId", Message: "未声明坐标单位与基准，需在确认页补齐"},
		{Code: "IMPORT_VEHICLE_TYPE_UNDECLARED", FieldPath: "edges.allowedVehicleTypes", Message: "未声明适用车型"},
		{Code: "IMPORT_SCENE_UNDECLARED", FieldPath: "scenes", Message: "未声明作业场景与入口"},
		{Code: "IMPORT_PHYSICAL_RESOURCE_UNDECLARED", FieldPath: "edges.conflictGroupIds", Message: "未声明冲突组与物理资源"},
	}
	return []importCandidate{cand}, nil, pending, nil
}

// editorExport 是编辑器导出 {mapId}-edit.json 的报文结构（18 §5.1 冻结样例字段名）。
type editorExport struct {
	MapId   string `json:"mapId"`
	MapID   string `json:"map_id"`
	FloorId string `json:"floorId"`
	Points  []struct {
		Id         string   `json:"id"`
		X          float64  `json:"x"`
		Y          float64  `json:"y"`
		HeadingRad *float64 `json:"headingRad"`
	} `json:"points"`
	Lines []struct {
		Id            string `json:"id"`
		StartId       string `json:"start_id"`
		EndId         string `json:"end_id"`
		StartPointId  string `json:"startPointId"`
		EndPointId    string `json:"endPointId"`
		Bidirectional bool   `json:"bidirectional"`
		RoadClass     string `json:"roadClass"`
		Control       []struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		} `json:"control"`
	} `json:"lines"`
	Locations []struct {
		Id      string `json:"id"`
		PointId string `json:"point_id"`
	} `json:"locations"`
	Regions []struct {
		Id      string `json:"id"`
		Kind    string `json:"kind"`
		Polygon []struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		} `json:"polygon"`
	} `json:"regions"`
	Texts []json.RawMessage `json:"texts"`
}

// parseMapEditorExport 解析编辑器导出：识别 mapId/map_id 与 start_id/end_id 源字段，
// 双向线生成两条有向边，控制点转换为 4 点几何，库位转换为工位映射。
func parseMapEditorExport(body []byte) ([]importCandidate, []*rcsv1.Issue, []*rcsv1.ImportPendingItem, error) {
	var top editorExport
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, nil, nil, fmt.Errorf("编辑器导出报文无法解析: %v", err)
	}
	mapID := firstNonEmpty(top.MapId, top.MapID)
	if mapID == "" {
		return nil, nil, nil, fmt.Errorf("编辑器导出缺少 mapId")
	}
	md := &rcsv1.MapDocument{MapId: mapID, FloorId: firstNonEmpty(top.FloorId, "F1")}
	for _, p := range top.Points {
		node := &rcsv1.MapNode{NodeId: p.Id, Pose: &rcsv1.Pose{XM: p.X, YM: p.Y}}
		if p.HeadingRad != nil {
			node.Pose.HeadingRad = p.HeadingRad
		}
		md.Nodes = append(md.Nodes, node)
	}
	for _, l := range top.Lines {
		start, end := firstNonEmpty(l.StartId, l.StartPointId), firstNonEmpty(l.EndId, l.EndPointId)
		road := rcsv1.MapEdge_MAIN
		if strings.EqualFold(l.RoadClass, "BRANCH") {
			road = rcsv1.MapEdge_BRANCH
		}
		edge := &rcsv1.MapEdge{EdgeId: l.Id, FromNodeId: start, ToNodeId: end, RoadClass: road}
		if len(l.Control) == 4 {
			for _, c := range l.Control {
				edge.GeometryPoints = append(edge.GeometryPoints, &rcsv1.MapPoint{XM: c.X, YM: c.Y})
			}
		}
		md.Edges = append(md.Edges, edge)
		if l.Bidirectional {
			reverse := &rcsv1.MapEdge{
				EdgeId: l.Id + "_rev", FromNodeId: end, ToNodeId: start, RoadClass: road,
			}
			// 反向边逆序控制点（R6），左右宽度互换由编译器按反向重算。
			for i := len(edge.GeometryPoints) - 1; i >= 0; i-- {
				reverse.GeometryPoints = append(reverse.GeometryPoints, edge.GeometryPoints[i])
			}
			md.Edges = append(md.Edges, reverse)
		}
	}
	for _, loc := range top.Locations {
		md.ExternalStations = append(md.ExternalStations, &rcsv1.ExternalStationBinding{
			SourceId: "map-editor", ExternalStationCode: loc.Id, Layer: 1, StationPointId: loc.PointId,
		})
	}
	for _, r := range top.Regions {
		region := &rcsv1.MapRegion{RegionId: r.Id, Kind: regionKindOf(r.Kind)}
		for _, p := range r.Polygon {
			region.Polygon = append(region.Polygon, &rcsv1.MapPoint{XM: p.X, YM: p.Y})
		}
		md.Regions = append(md.Regions, region)
	}
	unmapped := []string{"texts"}
	cand := importCandidate{
		DocumentID: mapID, SourceMapID: mapID,
		Doc:      &rcsv1.DraftDocument{DocumentId: mapID, Content: &rcsv1.DraftDocument_MapDocument{MapDocument: md}},
		Unmapped: unmapped,
	}
	var pending []*rcsv1.ImportPendingItem
	if len(top.Texts) > 0 {
		pending = append(pending, &rcsv1.ImportPendingItem{
			Code: "IMPORT_TEXT_UNSUPPORTED", FieldPath: "texts", Message: "文字标注仅作展示，不进入调度模型",
		})
	}
	return []importCandidate{cand}, nil, pending, nil
}

// regionKindOf 把编辑器区域类型文本映射为区域枚举；未知值按展示区域处理。
func regionKindOf(kind string) rcsv1.MapRegion_RegionKind {
	switch strings.ToUpper(strings.TrimSpace(kind)) {
	case "SPEED_LIMIT":
		return rcsv1.MapRegion_REGION_KIND_SPEED_LIMIT
	case "NO_ENTRY":
		return rcsv1.MapRegion_REGION_KIND_NO_ENTRY
	case "STORAGE":
		return rcsv1.MapRegion_REGION_KIND_STORAGE
	case "RAIL_ENTRY":
		return rcsv1.MapRegion_REGION_KIND_RAIL_ENTRY
	default:
		return rcsv1.MapRegion_REGION_KIND_DISPLAY
	}
}

// mapPackage 是 RCS 地图配置包：documents 为草稿文档列表（protojson）。
type mapPackage struct {
	Documents     []json.RawMessage `json:"documents"`
	FormatVersion string            `json:"formatVersion"`
}

// parseRCSMapPackage 解析 RCS 地图配置包：支持 documents[] 包装、单个草稿文档或
// 单个地图文档三种形态，统一转换为候选文档。
func parseRCSMapPackage(body []byte) ([]importCandidate, []*rcsv1.Issue, []*rcsv1.ImportPendingItem, error) {
	var pkg mapPackage
	if err := json.Unmarshal(body, &pkg); err == nil && len(pkg.Documents) > 0 {
		var cands []importCandidate
		for _, raw := range pkg.Documents {
			cand, err := candidateFromDocumentJSON(raw)
			if err != nil {
				return nil, nil, nil, err
			}
			cands = append(cands, cand)
		}
		return cands, nil, nil, nil
	}
	cand, err := candidateFromDocumentJSON(body)
	if err != nil {
		return nil, nil, nil, err
	}
	return []importCandidate{cand}, nil, nil, nil
}

// candidateFromDocumentJSON 把单个 JSON 解析为候选文档（草稿文档或地图文档）。
func candidateFromDocumentJSON(raw []byte) (importCandidate, error) {
	var doc rcsv1.DraftDocument
	if err := protojson.Unmarshal(raw, &doc); err == nil && doc.GetMapDocument() != nil {
		md := doc.GetMapDocument()
		if doc.GetDocumentId() == "" {
			doc.DocumentId = md.GetMapId()
		}
		if md.GetMapId() == "" {
			md.MapId = doc.GetDocumentId()
		}
		return importCandidate{DocumentID: doc.GetDocumentId(), SourceMapID: md.GetMapId(), Doc: &doc}, nil
	}
	var md rcsv1.MapDocument
	if err := protojson.Unmarshal(raw, &md); err == nil && len(md.GetNodes()) > 0 {
		return importCandidate{
			DocumentID: md.GetMapId(), SourceMapID: md.GetMapId(),
			Doc: &rcsv1.DraftDocument{
				DocumentId: md.GetMapId(),
				Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: &md},
			},
		}, nil
	}
	return importCandidate{}, fmt.Errorf("配置包内文档既不是草稿文档也不是地图文档")
}

// parseWarehouseLayout 解析已约定的布局结果：沿用布局接收信封（maps[]），
// 每张地图转换为候选文档，原报文与 requestId 由 sourceRef 留存（18 §5.1）。
func parseWarehouseLayout(body []byte) ([]importCandidate, []*rcsv1.Issue, []*rcsv1.ImportPendingItem, error) {
	var top struct {
		RequestId string            `json:"requestId"`
		Maps      []json.RawMessage `json:"maps"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, nil, nil, fmt.Errorf("布局结果报文无法解析: %v", err)
	}
	if len(top.Maps) == 0 {
		return nil, nil, nil, fmt.Errorf("布局结果缺少 maps")
	}
	var cands []importCandidate
	for _, raw := range top.Maps {
		c, _, _, err := parseSimulatorGeometry(raw)
		if err != nil {
			return nil, nil, nil, err
		}
		cands = append(cands, c...)
	}
	return cands, nil, []*rcsv1.ImportPendingItem{{
		Code: "IMPORT_LAYOUT_RECHECK", FieldPath: "requestId",
		Message: "布局结果需在确认页复核工位与外设映射",
	}}, nil
}

// firstNonEmpty 返回第一个非空字符串（兼容同一语义的多种源字段名）。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
