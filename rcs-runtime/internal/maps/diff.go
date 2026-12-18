package maps

// 草稿差异（D08/D09 地图侧，GetDraftDiff）。
//
// 以同一修订的草稿快照与基线发布制品比较：对象级列出新增/删除/修改及其字段路径，
// 并给出引用影响（被删对象仍被引用）、受影响域与物理资源，供发布前复核。
// baseReleaseId 为空时取草稿的基线发布，仍为空则取本草稿最近一次发布。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"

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
// digest 是确定性内容摘要，用于快速判定相等（只在摘要不同才展开字段路径）。
type diffObject struct {
	kind   rcsv1.MapObjectKind
	id     string
	docID  string
	digest uint64
	msg    proto.Message
}

// diffBaseline 是基线发布的对象集缓存（按 releaseId 复用）：内容摘要用于快速
// 判定文档未变更，逐文档对象集只在文档变更时参与比较。
type diffBaseline struct {
	shas  map[string]string                // documentId → 内容摘要
	byDoc map[string]map[string]diffObject // documentId → 对象集
	docs  map[string]*rcsv1.MapDocument    // documentId → 解码地图
}

// releaseDiffCache 是按 releaseId 的有限容量 LRU（默认 2 个基线发布）。
// 单条缓存保存整站对象集与解码文档，10 万节点/20 万边约 30–40 MiB。
type releaseDiffCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]*diffBaseline
	order   []string
}

// newReleaseDiffCache 创建基线缓存；max<=0 时取默认 2。
func newReleaseDiffCache(max int) *releaseDiffCache {
	if max <= 0 {
		max = 2
	}
	return &releaseDiffCache{max: max, entries: make(map[string]*diffBaseline, max)}
}

// get 取基线并刷新最近使用顺序。
func (c *releaseDiffCache) get(releaseID string) *diffBaseline {
	if c == nil || releaseID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.entries[releaseID]
	if !ok {
		return nil
	}
	for i, k := range c.order {
		if k == releaseID {
			c.order = append(append(c.order[:i], c.order[i+1:]...), releaseID)
			break
		}
	}
	return b
}

// put 写入基线并按 LRU 淘汰。
func (c *releaseDiffCache) put(releaseID string, b *diffBaseline) {
	if c == nil || b == nil || releaseID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[releaseID]; !ok {
		c.order = append(c.order, releaseID)
	}
	c.entries[releaseID] = b
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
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
	baseline, err := s.loadDiffBaseline(ctx, baseReleaseID)
	if err != nil {
		return nil, err
	}
	reply := &rcsv1.DraftDiffReply{
		DraftId: req.GetDraftId(), DraftRevision: uint64(snap.Revision), BaseReleaseId: baseReleaseID,
	}
	diff, err := diffSnapshotObjects(snap, baseline)
	if err != nil {
		return nil, err
	}
	reply.ReferenceImpacts = diff.impacts
	reply.AffectedDomains = diff.domains
	reply.PhysicalResourceIds = diff.resources
	if len(diff.objects) == 0 {
		reply.Issues = append(reply.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
			"DIFF_EMPTY", "", "", "", "草稿与该发布版本没有对象级差异"))
	}

	// 游标分页：pageToken 为对象列表偏移量的 base64 编码。
	objects := diff.objects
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

// loadDiffBaseline 读取基线发布并命中对象集缓存。
func (s *Service) loadDiffBaseline(ctx context.Context, releaseID string) (*diffBaseline, error) {
	if b := s.diff.get(releaseID); b != nil {
		return b, nil
	}
	baseDocs, baseSHAs, err := s.store.LoadReleaseDocuments(ctx, releaseID)
	if err != nil {
		return nil, err
	}
	b, err := buildDiffBaseline(baseDocs, baseSHAs)
	if err != nil {
		return nil, err
	}
	s.diff.put(releaseID, b)
	return b, nil
}

// buildDiffBaseline 解码基线发布文档并建立对象集（每个发布只执行一次）。
func buildDiffBaseline(docs map[string][]byte, shas map[string]string) (*diffBaseline, error) {
	b := &diffBaseline{
		shas:  make(map[string]string, len(docs)),
		byDoc: make(map[string]map[string]diffObject, len(docs)),
		docs:  make(map[string]*rcsv1.MapDocument, len(docs)),
	}
	for id, content := range docs {
		doc, _, err := decodeStoredDocument(content, id)
		if err != nil {
			return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 发布文档 %s 无法解析", id)
		}
		sha := shas[id]
		if sha == "" {
			sum := sha256.Sum256(content)
			sha = hex.EncodeToString(sum[:])
		}
		b.shas[id] = sha
		md := doc.GetMapDocument()
		if md == nil {
			continue
		}
		mapID := md.GetMapId()
		if mapID == "" {
			mapID = id
			md.MapId = mapID
		}
		b.docs[id] = md
		set := collectAllObjects(map[string]*rcsv1.MapDocument{mapID: md})
		fillObjectDigests(set)
		b.byDoc[id] = set
	}
	return b, nil
}

// diffSummary 是一次差异计算的完整结果（RPC 与基准共用同一比较口径）。
type diffSummary struct {
	objects   []*rcsv1.ObjectDiff
	impacts   []*rcsv1.ReferenceImpact
	domains   []string
	resources []string
}

// diffSnapshotObjects 按内容摘要快速判断文档是否变更：未变更文档直接复用基线
// 对象集（不重复解码/收集），只对变更文档按图收集对象并展开字段路径比较。
func diffSnapshotObjects(snap *DraftSnapshot, baseline *diffBaseline) (*diffSummary, error) {
	changed := make(map[string]bool)
	curSHAs := make(map[string]string, len(snap.Documents))
	for _, d := range snap.Documents {
		sha := d.ContentSHA256
		if sha == "" {
			sum := sha256.Sum256(d.Content)
			sha = hex.EncodeToString(sum[:])
		}
		curSHAs[d.DocumentID] = sha
		if baseline.shas[d.DocumentID] != sha {
			changed[d.DocumentID] = true
		}
	}
	for id := range baseline.shas {
		if _, ok := curSHAs[id]; !ok {
			changed[id] = true // 基线存在、当前已删除的文档
		}
	}

	// 变更文档：解码当前内容并按图收集对象（未变更文档不解码）。
	curDocs := make(map[string]*rcsv1.MapDocument)
	curSets := make(map[string]map[string]diffObject, len(changed))
	for _, d := range snap.Documents {
		if !changed[d.DocumentID] {
			continue
		}
		doc, _, err := decodeStoredDocument(d.Content, d.DocumentID)
		if err != nil {
			return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 文档 %s 无法解析", d.DocumentID)
		}
		md := doc.GetMapDocument()
		if md == nil {
			continue
		}
		mapID := md.GetMapId()
		if mapID == "" {
			mapID = d.DocumentID
			md.MapId = mapID
		}
		curDocs[mapID] = md
		curSets[d.DocumentID] = collectAllObjects(map[string]*rcsv1.MapDocument{mapID: md})
	}

	// 逐文档比较后按稳定键归并排序（与全量比较同一顺序）。
	var objects []*rcsv1.ObjectDiff
	for id := range changed {
		objects = append(objects, diffObjectSets(curSets[id], baseline.byDoc[id])...)
	}
	sort.Slice(objects, func(i, j int) bool {
		return objectDiffSortKey(objects[i]) < objectDiffSortKey(objects[j])
	})

	// 引用影响：当前对象 = 变更文档对象 + 未变更文档的基线对象（内容相同）。
	sets := make([]map[string]diffObject, 0, len(snap.Documents))
	for _, d := range snap.Documents {
		if changed[d.DocumentID] {
			if set := curSets[d.DocumentID]; set != nil {
				sets = append(sets, set)
			}
			continue
		}
		if set := baseline.byDoc[d.DocumentID]; set != nil {
			sets = append(sets, set)
		}
	}
	impacts := referenceImpacts(sets, objects)
	changedMaps := make(map[string]bool)
	for _, o := range objects {
		changedMaps[o.GetDocumentId()] = true
	}
	return &diffSummary{
		objects:   objects,
		impacts:   impacts,
		domains:   affectedDomains(curDocs, changedMaps),
		resources: affectedPhysicalResources(curDocs, changedMaps),
	}, nil
}

// objectDiffSortKey 是差异结果的稳定排序键（与对象键同序）。
func objectDiffSortKey(o *rcsv1.ObjectDiff) string {
	return diffObjectKey(o.GetKind(), o.GetDocumentId(), o.GetObjectId())
}

// LoadReleaseDocuments 读取发布制品中的草稿文档内容与摘要（排除清单制品）。
func (s *Store) LoadReleaseDocuments(ctx context.Context, releaseID string) (map[string][]byte, map[string]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT artifact_id, content, sha256 FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id<>$2 ORDER BY artifact_id`, releaseID, manifestArtifactID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	docs := make(map[string][]byte)
	shas := make(map[string]string)
	for rows.Next() {
		var id string
		var content []byte
		var sha string
		if err := rows.Scan(&id, &content, &sha); err != nil {
			return nil, nil, err
		}
		docs[id] = content
		shas[id] = sha
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(docs) == 0 {
		return nil, nil, status.Errorf(codes.NotFound, "RELEASE_NOT_FOUND: 发布 %s 不存在或无文档制品", releaseID)
	}
	return docs, shas, nil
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

// diffObjectKey 生成对象稳定键（kind|mapId|objectId），避免逐对象 Sprintf 开销。
func diffObjectKey(kind rcsv1.MapObjectKind, mapID, id string) string {
	var b strings.Builder
	b.Grow(len(mapID) + len(id) + 8)
	b.WriteString(strconv.Itoa(int(kind)))
	b.WriteByte('|')
	b.WriteString(mapID)
	b.WriteByte('|')
	b.WriteString(id)
	return b.String()
}

// collectAllObjects 汇总快照内全部可比对象（文档本体 + 各类地图对象）。
// 对象摘要在基线侧预计算（fillObjectDigests），当前侧按需比较，避免重复 marshal。
func collectAllObjects(docs map[string]*rcsv1.MapDocument) map[string]diffObject {
	out := make(map[string]diffObject)
	for _, mapID := range sortedMapIDs(docs) {
		md := docs[mapID]
		add := func(kind rcsv1.MapObjectKind, id string, msg proto.Message) {
			if id == "" {
				id = mapID + ":anonymous"
			}
			out[diffObjectKey(kind, mapID, id)] = diffObject{
				kind: kind, id: id, docID: mapID, msg: msg,
			}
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
		out[diffObjectKey(rcsv1.MapObjectKind_MAP_OBJECT_KIND_DOCUMENT, mapID, mapID)] =
			diffObject{
				kind: rcsv1.MapObjectKind_MAP_OBJECT_KIND_DOCUMENT, id: mapID, docID: mapID,
				msg: md,
			}
	}
	return out
}

// fillObjectDigests 预计算对象内容摘要（只在构建基线缓存时执行一次）。
func fillObjectDigests(set map[string]diffObject) {
	for k, v := range set {
		v.digest = objectDigest(v.msg)
		set[k] = v
	}
}

// objectDigest 计算对象的确定性内容摘要（Deterministic marshal + FNV-1a 64）。
// 摘要只用于快速判等，命中 0 时回退 proto.Equal，不承担安全语义。
func objectDigest(msg proto.Message) uint64 {
	if msg == nil {
		return 0
	}
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(msg)
	if err != nil {
		return 0
	}
	const (
		offset64 = 1469598103934665603
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, b := range raw {
		h ^= uint64(b)
		h *= prime64
	}
	return h
}

// diffObjectSets 比较当前与基线对象集合，返回按稳定键排序的对象级差异。
// 提取为纯函数：差异 RPC、基准与复用缓存共用同一比较语义；内容摘要相同则跳过，
// 只有摘要不同才展开字段路径比较。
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
			if cur.digest != 0 && cur.digest == old.digest {
				continue
			}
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
// 当前对象可能来自多个集合（变更文档 + 未变更文档的基线对象集），按键稳定排序。
func referenceImpacts(currentSets []map[string]diffObject, objects []*rcsv1.ObjectDiff) []*rcsv1.ReferenceImpact {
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
	keys := make([]string, 0)
	for _, set := range currentSets {
		for k := range set {
			keys = append(keys, k)
		}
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
		var obj diffObject
		found := false
		for _, set := range currentSets {
			if v, ok := set[k]; ok {
				obj, found = v, true
				break
			}
		}
		if !found {
			continue
		}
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
