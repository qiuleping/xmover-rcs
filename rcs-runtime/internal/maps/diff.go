package maps

// 草稿差异（D08/D09 地图侧，GetDraftDiff）。
//
// 以同一修订的草稿快照与基线发布制品比较：对象级列出新增/删除/修改及其字段路径，
// 并给出引用影响（被删对象仍被引用）、受影响域与物理资源，供发布前复核。
// baseReleaseId 为空时取草稿的基线发布，仍为空则取本草稿最近一次发布。

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 差异分页默认与上限（pageSize）。
const (
	defaultDiffPageSize = 50
	maxDiffPageSize     = 200
)

// diffObject 是可比较的对象（节点/边/区域/连接/工位/冲突组/文档）。
type diffObject struct {
	kind  rcsv1.MapObjectKind
	id    string
	docID string
	msg   proto.Message
}

// GetDraftDiff 计算草稿与基线发布的差异（对象级 + 引用影响，游标分页）。
func (s *Service) GetDraftDiff(ctx context.Context, req *rcsv1.GetDraftDiffRequest) (*rcsv1.DraftDiffReply, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	snap, err := s.store.LoadSnapshot(ctx, req.GetDraftId(), req.GetDraftRevision())
	if err != nil {
		return nil, err
	}
	baseReleaseID := req.GetBaseReleaseId()
	if baseReleaseID == "" {
		baseReleaseID = snap.BaseReleaseID
	}
	if baseReleaseID == "" {
		baseReleaseID, err = s.store.LatestReleaseForDraft(ctx, req.GetDraftId())
		if err != nil {
			return nil, err
		}
	}
	reply := &rcsv1.DraftDiffReply{
		DraftId: req.GetDraftId(), DraftRevision: uint64(snap.Revision), BaseReleaseId: baseReleaseID,
	}
	baseDocs, err := s.store.LoadReleaseDocuments(ctx, baseReleaseID)
	if err != nil {
		return nil, err
	}
	currentDocs, err := snapshotMapDocuments(snap)
	if err != nil {
		return nil, err
	}
	baseMaps, err := decodeMapDocuments(baseDocs)
	if err != nil {
		return nil, err
	}

	// 对象级比较：以 (kind, id) 为键，文档内对象与文档本体都参与。
	current := collectAllObjects(currentDocs)
	base := collectAllObjects(baseMaps)
	objects := diffObjectSets(current, base)

	// 引用影响：被删除对象仍被当前对象引用（跨图删除后目标端反向引用会暴露）。
	reply.ReferenceImpacts = referenceImpacts(current, objects)
	changedDocs := make(map[string]bool)
	for _, o := range objects {
		changedDocs[o.GetDocumentId()] = true
	}
	reply.AffectedDomains = affectedDomains(currentDocs, changedDocs)
	reply.PhysicalResourceIds = affectedPhysicalResources(currentDocs, changedDocs)
	if len(objects) == 0 {
		reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
			"DIFF_EMPTY", "", "", "", "草稿与该发布版本没有对象级差异"))
	}

	// 游标分页：pageToken 为对象列表偏移量的 base64 编码。
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultDiffPageSize
	}
	if pageSize > maxDiffPageSize {
		pageSize = maxDiffPageSize
	}
	offset := 0
	if req.GetPageToken() != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.GetPageToken())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
		}
		offset, err = strconv.Atoi(string(raw))
		if err != nil || offset < 0 {
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
		}
	}
	if offset > len(objects) {
		offset = len(objects)
	}
	end := offset + pageSize
	if end > len(objects) {
		end = len(objects)
	}
	reply.Objects = objects[offset:end]
	if end < len(objects) {
		reply.NextPageToken = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return reply, nil
}

// LoadReleaseDocuments 读取发布制品中的草稿文档内容（排除清单制品）。
func (s *Store) LoadReleaseDocuments(ctx context.Context, releaseID string) (map[string][]byte, error) {
	rows, err := s.db.Query(ctx,
		`SELECT artifact_id, content FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id<>$2 ORDER BY artifact_id`, releaseID, manifestArtifactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	docs := make(map[string][]byte)
	for rows.Next() {
		var id string
		var content []byte
		if err := rows.Scan(&id, &content); err != nil {
			return nil, err
		}
		docs[id] = content
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, status.Errorf(codes.NotFound, "RELEASE_NOT_FOUND: 发布 %s 不存在或无文档制品", releaseID)
	}
	return docs, nil
}

// LatestReleaseForDraft 返回本草稿最近一次发布的 releaseId（差异基线兜底）。
func (s *Store) LatestReleaseForDraft(ctx context.Context, draftID string) (string, error) {
	var releaseID string
	err := s.db.QueryRow(ctx,
		`SELECT release_id FROM rcs_map.release_requests WHERE draft_id=$1
		 ORDER BY created_at DESC, release_id DESC LIMIT 1`, draftID).Scan(&releaseID)
	if err != nil {
		if errors.Is(err, store.ErrNoRows) {
			return "", status.Error(codes.NotFound, "BASE_RELEASE_NOT_FOUND: 草稿没有可比对的已发布版本")
		}
		return "", err
	}
	return releaseID, nil
}

// decodeMapDocuments 把发布制品内容解析为地图文档（非地图文档跳过）。
func decodeMapDocuments(docs map[string][]byte) (map[string]*rcsv1.MapDocument, error) {
	out := make(map[string]*rcsv1.MapDocument, len(docs))
	for id, content := range docs {
		doc, _, err := decodeStoredDocument(content, id)
		if err != nil {
			return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 发布文档 %s 无法解析", id)
		}
		if md := doc.GetMapDocument(); md != nil {
			if md.GetMapId() == "" {
				md.MapId = id
			}
			out[md.GetMapId()] = md
		}
	}
	return out, nil
}

// collectAllObjects 汇总快照内全部可比对象（文档本体 + 各类地图对象）。
func collectAllObjects(docs map[string]*rcsv1.MapDocument) map[string]diffObject {
	out := make(map[string]diffObject)
	for _, mapID := range sortedMapIDs(docs) {
		md := docs[mapID]
		add := func(kind rcsv1.MapObjectKind, id string, msg proto.Message) {
			if id == "" {
				id = mapID + ":anonymous"
			}
			out[fmt.Sprintf("%d|%s|%s", kind, mapID, id)] = diffObject{kind: kind, id: id, docID: mapID, msg: msg}
		}
		for _, n := range md.GetNodes() {
			add(rcsv1.MapObjectKind_MAP_OBJECT_KIND_NODE, n.GetNodeId(), n)
		}
		for _, e := range md.GetEdges() {
			add(rcsv1.MapObjectKind_MAP_OBJECT_KIND_EDGE, e.GetEdgeId(), e)
		}
		for _, r := range md.GetRegions() {
			add(rcsv1.MapObjectKind_MAP_OBJECT_KIND_REGION, r.GetRegionId(), r)
		}
		for _, c := range md.GetConnections() {
			add(rcsv1.MapObjectKind_MAP_OBJECT_KIND_CONNECTION, c.GetConnectionId(), c)
		}
		for _, s := range md.GetExternalStations() {
			add(rcsv1.MapObjectKind_MAP_OBJECT_KIND_EXTERNAL_STATION, s.GetExternalStationCode(), s)
		}
		for _, cg := range md.GetConflictGroups() {
			add(rcsv1.MapObjectKind_MAP_OBJECT_KIND_CONFLICT_GROUP, cg.GetConflictGroupId(), cg)
		}
		// 文档本体差异（mapId/floorId/domainId/场景等）。
		out[fmt.Sprintf("%d|%s|%s", rcsv1.MapObjectKind_MAP_OBJECT_KIND_DOCUMENT, mapID, mapID)] =
			diffObject{kind: rcsv1.MapObjectKind_MAP_OBJECT_KIND_DOCUMENT, id: mapID, docID: mapID, msg: md}
	}
	return out
}

// diffObjectSets 比较当前与基线对象集合，返回按稳定键排序的对象级差异。
// 提取为纯函数：差异 RPC、基准与复用缓存共用同一比较语义。
func diffObjectSets(current, base map[string]diffObject) []*rcsv1.ObjectDiff {
	keys := make([]string, 0, len(current)+len(base))
	seen := make(map[string]bool, len(current)+len(base))
	for k := range current {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range base {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var objects []*rcsv1.ObjectDiff
	for _, k := range keys {
		cur, okCur := current[k]
		old, okOld := base[k]
		switch {
		case okCur && okOld:
			if proto.Equal(cur.msg, old.msg) {
				continue
			}
			objects = append(objects, &rcsv1.ObjectDiff{
				DocumentId: documentOf(cur), Kind: cur.kind, ObjectId: cur.id,
				Change: rcsv1.DiffChange_DIFF_CHANGE_MODIFIED, FieldPaths: diffFields(old.msg, cur.msg),
			})
		case okCur:
			objects = append(objects, &rcsv1.ObjectDiff{
				DocumentId: documentOf(cur), Kind: cur.kind, ObjectId: cur.id,
				Change: rcsv1.DiffChange_DIFF_CHANGE_ADDED,
			})
		default:
			objects = append(objects, &rcsv1.ObjectDiff{
				DocumentId: documentOf(old), Kind: old.kind, ObjectId: old.id,
				Change: rcsv1.DiffChange_DIFF_CHANGE_REMOVED,
			})
		}
	}
	return objects
}

// documentOf 返回对象所属文档 ID（对象所在地图的文档 ID）。
func documentOf(o diffObject) string {
	return o.docID
}

// diffFields 比较两个同类型消息的顶层字段，返回发生变化的字段路径（含嵌套一层）。
func diffFields(a, b proto.Message) []string {
	if a == nil || b == nil {
		return []string{"*"}
	}
	am, bm := a.ProtoReflect(), b.ProtoReflect()
	var paths []string
	fields := am.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		av, bv := am.Get(fd), bm.Get(fd)
		if fieldEqual(fd, av, bv) {
			continue
		}
		paths = append(paths, fieldPath(fd, av, bv))
	}
	if len(paths) == 0 {
		paths = append(paths, "*")
	}
	if len(paths) > 8 {
		paths = paths[:8]
	}
	return paths
}

// fieldEqual 判断同一字段的取值是否相等：集合按元素比较，消息按 proto.Equal 深比较。
func fieldEqual(fd protoreflect.FieldDescriptor, av, bv protoreflect.Value) bool {
	if fd.IsList() || fd.IsMap() {
		return equalCollections(fd, av, bv)
	}
	if fd.Kind() == protoreflect.MessageKind {
		return proto.Equal(av.Message().Interface(), bv.Message().Interface())
	}
	return av.Interface() == bv.Interface()
}

// equalCollections 比较列表/映射集合元素（长度与逐元素相等）。
func equalCollections(fd protoreflect.FieldDescriptor, av, bv protoreflect.Value) bool {
	if fd.IsList() {
		al, bl := av.List(), bv.List()
		if al.Len() != bl.Len() {
			return false
		}
		for i := 0; i < al.Len(); i++ {
			if !elementEqual(fd.Kind(), al.Get(i), bl.Get(i)) {
				return false
			}
		}
		return true
	}
	if fd.IsMap() {
		am, bm := av.Map(), bv.Map()
		if am.Len() != bm.Len() {
			return false
		}
		equal := true
		am.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
			if !bm.Has(k) || !elementEqual(fd.MapValue().Kind(), v, bm.Get(k)) {
				equal = false
				return false
			}
			return true
		})
		return equal
	}
	return false
}

// elementEqual 比较集合元素的单值或消息值。
func elementEqual(kind protoreflect.Kind, a, b protoreflect.Value) bool {
	if kind == protoreflect.MessageKind {
		return proto.Equal(a.Message().Interface(), b.Message().Interface())
	}
	return a.Interface() == b.Interface()
}

// fieldPath 生成字段变化路径：消息按子字段展开一层，其余按字段名。
func fieldPath(fd protoreflect.FieldDescriptor, av, bv protoreflect.Value) string {
	name := string(fd.Name())
	if fd.Kind() == protoreflect.MessageKind && !fd.IsList() && !fd.IsMap() {
		am, bm := av.Message(), bv.Message()
		if am.IsValid() && bm.IsValid() {
			subs := diffFields(am.Interface(), bm.Interface())
			if len(subs) == 1 && subs[0] != "*" {
				return name + "." + subs[0]
			}
		}
	}
	return name
}

// referenceImpacts 计算被删除对象仍被引用的影响清单（引用方 → 被引用对象）。
func referenceImpacts(current map[string]diffObject, objects []*rcsv1.ObjectDiff) []*rcsv1.ReferenceImpact {
	removed := make(map[string]bool)
	for _, o := range objects {
		if o.GetChange() == rcsv1.DiffChange_DIFF_CHANGE_REMOVED &&
			o.GetKind() != rcsv1.MapObjectKind_MAP_OBJECT_KIND_DOCUMENT {
			removed[o.GetObjectId()] = true
		}
	}
	if len(removed) == 0 {
		return nil
	}
	var impacts []*rcsv1.ReferenceImpact
	keys := make([]string, 0, len(current))
	for k := range current {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	add := func(obj diffObject, kind, referencedID, referencedMapID string) {
		if referencedID == "" || !removed[referencedID] {
			return
		}
		impacts = append(impacts, &rcsv1.ReferenceImpact{
			ObjectId: obj.id, ReferenceKind: kind, ReferencedId: referencedID,
			ReferencedMapId: referencedMapID,
		})
	}
	for _, k := range keys {
		obj := current[k]
		switch msg := obj.msg.(type) {
		case *rcsv1.MapEdge:
			add(obj, "NODE", msg.GetFromNodeId(), "")
			add(obj, "NODE", msg.GetToNodeId(), "")
		case *rcsv1.MapConnection:
			add(obj, "NODE", msg.GetFromNodeId(), msg.GetFromMapId())
			add(obj, "NODE", msg.GetToNodeId(), msg.GetToMapId())
			add(obj, "NODE", msg.GetFromDockNodeId(), msg.GetFromMapId())
			add(obj, "NODE", msg.GetToDockNodeId(), msg.GetToMapId())
		case *rcsv1.ExternalStationBinding:
			add(obj, "NODE", msg.GetStationPointId(), "")
		case *rcsv1.MapScene:
			for _, p := range msg.GetEntryPoints() {
				add(obj, "NODE", p.GetNodeId(), p.GetMapId())
			}
		}
	}
	return impacts
}

// affectedDomains 汇总发生变化的文档所属域（稳定排序）。
func affectedDomains(docs map[string]*rcsv1.MapDocument, changed map[string]bool) []string {
	seen := make(map[string]bool)
	var out []string
	for _, mapID := range sortedMapIDs(docs) {
		if !changed[mapID] {
			continue
		}
		if d := docs[mapID].GetDomainId(); d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// affectedPhysicalResources 汇总变化文档涉及的物理资源（冲突组与连接资源，稳定排序）。
func affectedPhysicalResources(docs map[string]*rcsv1.MapDocument, changed map[string]bool) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, mapID := range sortedMapIDs(docs) {
		if !changed[mapID] {
			continue
		}
		md := docs[mapID]
		for _, cg := range md.GetConflictGroups() {
			add(cg.GetPhysicalResourceId())
		}
		for _, c := range md.GetConnections() {
			for _, r := range c.GetPhysicalResourceIds() {
				add(r)
			}
		}
	}
	sort.Strings(out)
	return out
}
