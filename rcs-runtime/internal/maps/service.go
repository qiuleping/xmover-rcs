package maps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
)

// defaultImportTTL 是导入候选的默认有效期（R5：TTL 30 分钟，站点可配）。
const defaultImportTTL = 30 * time.Minute

// defaultExportFormatVersion 是草稿导出的默认格式版本（R12：空=服务端默认）。
const defaultExportFormatVersion = "v1"

// ServiceOptions 是 rcs-map 服务的可选行为配置（均由站点配置注入，零值取默认）。
type ServiceOptions struct {
	ImportTTL             time.Duration // 导入候选有效期，0=30 分钟
	ExportFormatVersion   string        // 导出默认格式版本，空=v1
	ManifestFormatVersion string        // 发布清单格式版本，空=v1；v2 时清单 versions 四项必填
	SnapshotCacheEntries  int           // 编译快照缓存条数，0=2；单条含整站解码文档
	CompileCacheEntries   int           // 单图编译制品缓存条数，0=24；按内容摘要复用
	DiffBaselineEntries   int           // 差异基线发布对象集缓存条数，0=2
	PreviewSameLimit      int           // 同图预览并发上限，0=8（MAP-009 S3 准入）
	PreviewCrossLimit     int           // 跨图/跨层预览并发上限，0=4
	PreviewBudget         time.Duration // 单请求试算预算，0=200ms；负值=不限
	Prewarm               bool          // 编译快照后是否异步预热邻接表
	PrewarmMaps           int           // 预热图数（按节点数倒序），0=全部
	Now                   func() time.Time
}

// Service 是 rcs-map 的 MapRelease gRPC 实现（D08 草稿与修订比较更新，D09 发布闭环：
// RequestRelease 冻结草稿并提交核心激活，FetchReleaseArtifact 校验摘要与短期读取授权）。
// 站点隔离与授权在 D17/Q04 落实；grantSecret 为制品短期读取授权签名密钥（Q06）。
type Service struct {
	rcsv1.UnimplementedMapReleaseServer
	store       *Store
	siteID      string
	core        rcsv1.ReleaseActivationClient
	grantSecret string
	opts        ServiceOptions
	// cache 按 (draftId, draftRevision) 复用解码与编译结果（MAP-009）。
	cache *compiledCache
	// compile 按文档内容摘要复用未变更图的解码结果与邻接表（MAP-009 S2 增量编译）。
	compile *compileCache
	// diff 按 releaseId 缓存基线发布的对象集（MAP-009 S2 差异基线缓存）。
	diff *releaseDiffCache
	// admission 是路线预览准入闸门，previewBudget 是单请求试算预算（MAP-009 S3）。
	admission     *previewAdmission
	previewBudget time.Duration
}

// NewService 构造 MapRelease 服务；core 为 rcs-core 激活客户端（可为空，发布时校验），
// grantSecret 为空时制品读取授权走未签名兼容模式（生产应配置 RCS_MAP_GRANT_SECRET）。
func NewService(store *Store, siteID string, core rcsv1.ReleaseActivationClient,
	grantSecret string) *Service {
	return NewServiceWithOptions(store, siteID, core, grantSecret, ServiceOptions{})
}

// NewServiceWithOptions 构造带站点选项的 MapRelease 服务：
// 导入 TTL、导出格式版本、发布清单格式版本与时间源均在构造时归一化。
func NewServiceWithOptions(store *Store, siteID string, core rcsv1.ReleaseActivationClient,
	grantSecret string, opts ServiceOptions) *Service {
	if opts.ImportTTL <= 0 {
		opts.ImportTTL = defaultImportTTL
	}
	if opts.ExportFormatVersion == "" {
		opts.ExportFormatVersion = defaultExportFormatVersion
	}
	if opts.ManifestFormatVersion == "" {
		opts.ManifestFormatVersion = schemaVersionV1
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.PreviewBudget == 0 {
		opts.PreviewBudget = defaultPreviewBudget
	}
	return &Service{store: store, siteID: siteID, core: core, grantSecret: grantSecret, opts: opts,
		cache:         newCompiledCache(opts.SnapshotCacheEntries),
		compile:       newCompileCache(opts.CompileCacheEntries),
		diff:          newReleaseDiffCache(opts.DiffBaselineEntries),
		admission:     newPreviewAdmission(opts.PreviewSameLimit, opts.PreviewCrossLimit),
		previewBudget: opts.PreviewBudget}
}

// previewDeadline 返回本次试算的预算截止时间（零值表示不限）。
func (s *Service) previewDeadline() time.Time {
	if s == nil || s.previewBudget <= 0 {
		return time.Time{}
	}
	return time.Now().Add(s.previewBudget)
}

// checkSite 校验请求站点归属与调用方角色（Q04 方法级角色矩阵 + Q06 车端制品
// 读取：MapRelease 允许 wms 运维/管理路由与 robot/periph 车端适配器制品读取；
// 明文无证书放行兼容既有部署）。
func (s *Service) checkSite(ctx context.Context, reqCtx *rcsv1.RequestContext) error {
	if reqCtx == nil || reqCtx.GetSiteId() != s.siteID {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return platform.CheckPeerRole(ctx, "wms", "robot", "periph")
}

// CreateDraft 创建空草稿；以 operationId 为草稿 ID，重复操作按 operationId 幂等（08契约 §5）。
func (s *Service) CreateDraft(ctx context.Context, req *rcsv1.CreateDraftRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	return s.store.CreateDraft(ctx, req.GetOperationId(), req.GetBaseReleaseId())
}

// GetDraft 返回草稿视图（含服务端支持的最高 schema 版本，供写入方预检）。
func (s *Service) GetDraft(ctx context.Context, req *rcsv1.GetDraftRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.GetDraft(ctx, req.GetDraftId())
}

// GetDraftDocument 按草稿版本返回文档内容：两段式读取并标注兼容性，
// 含未知字段的文档标记 READ_ONLY（只能查看）；布局原始报文按旧格式转换继续可读。
func (s *Service) GetDraftDocument(ctx context.Context, req *rcsv1.GetDraftDocumentRequest) (*rcsv1.DraftDocument, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	content, err := s.store.GetDraftDocument(ctx, req.GetDraftId(), req.GetDraftRevision(), req.GetDocumentId())
	if err != nil {
		return nil, err
	}
	// 布局接收的原始报文（content.points/lines）按 v1 语义转换为地图文档返回；
	// 二进制制品不做文本探测（转换只在存量 JSON 报文上发生）。
	if isJSONDocument(content) && isLayoutDocument(content) && !looksLikeDraftDocument(content) {
		md, err := convertMapDocument(content)
		if err != nil {
			return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 文档 %s 无法解析", req.GetDocumentId())
		}
		return &rcsv1.DraftDocument{
			DocumentId:    req.GetDocumentId(),
			Content:       &rcsv1.DraftDocument_MapDocument{MapDocument: md},
			Compatibility: rcsv1.DraftDocument_COMPATIBILITY_CURRENT,
		}, nil
	}
	doc, compat, err := decodeStoredDocument(content, req.GetDocumentId())
	if err != nil {
		return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: %v", err)
	}
	doc.Compatibility = compat
	return doc, nil
}

// looksLikeDraftDocument 判断内容是否为草稿文档包装（含 mapDocument 等 oneof 字段）。
func looksLikeDraftDocument(content []byte) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(content, &probe); err != nil {
		return false
	}
	for _, key := range []string{"mapDocument", "deviceProfile", "workflow", "strategy", "documentId"} {
		if _, ok := probe[key]; ok {
			return true
		}
	}
	return false
}

// convertMapDocument 把布局原始报文转换为内部 MapDocument：布局原始 JSON（路网点/路线）
// 映射为节点与边；库位/工位映射由编辑器以 externalStations 维护（03 §5、08契约 §5）。
func convertMapDocument(content []byte) (*rcsv1.MapDocument, error) {
	var raw struct {
		Id      string `json:"id"`
		Floor   int    `json:"floor"`
		Content struct {
			Points []struct {
				Id string  `json:"id"`
				X  float64 `json:"x"`
				Y  float64 `json:"y"`
			} `json:"points"`
			Lines []struct {
				Id           string `json:"id"`
				StartPointId string `json:"startPointId"`
				EndPointId   string `json:"endPointId"`
			} `json:"lines"`
		} `json:"content"`
	}
	if err := json.Unmarshal(content, &raw); err != nil {
		return nil, err
	}
	md := &rcsv1.MapDocument{
		MapId:   raw.Id,
		FloorId: fmt.Sprintf("F%d", raw.Floor),
	}
	for _, p := range raw.Content.Points {
		md.Nodes = append(md.Nodes, &rcsv1.MapNode{
			NodeId: p.Id,
			Pose:   &rcsv1.Pose{XM: p.X, YM: p.Y},
		})
	}
	for _, l := range raw.Content.Lines {
		md.Edges = append(md.Edges, &rcsv1.MapEdge{
			EdgeId:     l.Id,
			FromNodeId: l.StartPointId,
			ToNodeId:   l.EndPointId,
			RoadClass:  rcsv1.MapEdge_BRANCH,
		})
	}
	return md, nil
}

// UpdateDraftDocument 修订比较更新（单文档）：走与批量变更同一事务与幂等回执，
// 版本不匹配返回冲突，匹配时追加修订并递增版本（08契约 §5 并发修改 409）。
func (s *Service) UpdateDraftDocument(ctx context.Context, req *rcsv1.UpdateDraftDocumentRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	var change DraftChange
	var docs []*rcsv1.DraftDocument
	switch c := req.GetChange().(type) {
	case *rcsv1.UpdateDraftDocumentRequest_PutDocument:
		if c.PutDocument.GetDocumentId() == "" {
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: putDocument.documentId 不能为空")
		}
		content, err := encodeDraftDocument(c.PutDocument)
		if err != nil {
			return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 文档编码失败")
		}
		change = DraftChange{
			Put:           &DraftDocument{DocumentId: c.PutDocument.GetDocumentId(), Content: content},
			SchemaVersion: draftDocumentSchemaVersion(c.PutDocument),
		}
		docs = append(docs, c.PutDocument)
	case *rcsv1.UpdateDraftDocumentRequest_RemoveDocumentId:
		if c.RemoveDocumentId == "" {
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: removeDocumentId 不能为空")
		}
		change = DraftChange{RemoveId: c.RemoveDocumentId}
	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少变更")
	}
	if err := validateWriteRequest(req, req.GetWriterSchemaVersion(), docs); err != nil {
		return nil, err
	}
	change.WriterSchemaVersion = req.GetWriterSchemaVersion()
	return s.store.ApplyDraftChanges(ctx, ApplyChangesInput{
		DraftID:          req.GetDraftId(),
		ExpectedRevision: req.GetExpectedDraftRevision(),
		OperationID:      req.GetOperationId(),
		RequestDigest: requestDigest(req.GetDraftId(), req.GetExpectedDraftRevision(),
			req.GetWriterSchemaVersion(), []DraftChange{change}),
		WriterSchemaVersion: req.GetWriterSchemaVersion(),
		Changes:             []DraftChange{change},
	})
}

// ApplyDraftChanges 批量草稿变更（PATCH /map-drafts/{draftId}/documents）：
// 校验 documentId 唯一与非空、未知字段与写入方版本，再在单事务内全成或全败地
// 追加修订/墓碑；相同 operationId 与请求摘要重放返回原结果，异参返回 409。
func (s *Service) ApplyDraftChanges(ctx context.Context, req *rcsv1.ApplyDraftChangesRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if len(req.GetChanges()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: changes 不能为空")
	}
	changes := make([]DraftChange, 0, len(req.GetChanges()))
	docs := make([]*rcsv1.DraftDocument, 0, len(req.GetChanges()))
	seen := make(map[string]bool, len(req.GetChanges()))
	for i, ch := range req.GetChanges() {
		docID := ch.GetDocumentId()
		if docID == "" {
			return nil, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: changes[%d].documentId 不能为空", i)
		}
		if seen[docID] {
			return nil, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: changes 中 documentId 重复: %s", docID)
		}
		seen[docID] = true
		switch c := ch.GetChange().(type) {
		case *rcsv1.DraftDocumentChange_PutDocument:
			put := c.PutDocument
			// documentId 为权威值：putDocument.documentId 必须为空或相同。
			if put.GetDocumentId() != "" && put.GetDocumentId() != docID {
				return nil, status.Errorf(codes.InvalidArgument,
					"INVALID_REQUEST: changes[%d] 的 documentId 与 putDocument.documentId 不一致", i)
			}
			put.DocumentId = docID
			content, err := encodeDraftDocument(put)
			if err != nil {
				return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 文档编码失败")
			}
			changes = append(changes, DraftChange{
				Put:                 &DraftDocument{DocumentId: docID, Content: content},
				SchemaVersion:       draftDocumentSchemaVersion(put),
				WriterSchemaVersion: req.GetWriterSchemaVersion(),
			})
			docs = append(docs, put)
		case *rcsv1.DraftDocumentChange_Remove:
			changes = append(changes, DraftChange{
				RemoveId: docID, WriterSchemaVersion: req.GetWriterSchemaVersion(),
			})
		default:
			return nil, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: changes[%d] 缺少 putDocument 或 remove", i)
		}
	}
	if err := validateWriteRequest(req, req.GetWriterSchemaVersion(), docs); err != nil {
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

// validateWriteRequest 执行写入侧纵深防御（R14）：
//  1. 请求（含嵌套文档）出现未知字段 → 409 DOCUMENT_UNKNOWN_FIELDS，附对象与字段路径；
//  2. 写入方声明或文档声明 schema 高于服务端支持集 → 409 DOCUMENT_SCHEMA_TOO_NEW；
//  3. 写入方声明 v1 却提交机械判定为 v2 的文档 → 409 DOCUMENT_SCHEMA_TOO_NEW，
//     避免旧调用方把 v2 内容当作 v1 落库造成降级。
func validateWriteRequest(req proto.Message, writerSchemaVersion string, docs []*rcsv1.DraftDocument) error {
	if paths := unknownFieldPaths(req); len(paths) > 0 {
		return status.Errorf(codes.FailedPrecondition,
			"DOCUMENT_UNKNOWN_FIELDS: 请求包含服务端不认识的字段（%s），请升级调用方或移除字段",
			joinPaths(paths))
	}
	if !isSupportedSchemaVersion(writerSchemaVersion) {
		return status.Errorf(codes.FailedPrecondition,
			"DOCUMENT_SCHEMA_TOO_NEW: 写入方 schema 版本 %s 高于服务端支持集（%s）",
			writerSchemaVersion, supportedSchemaVersion)
	}
	writer := normalizeSchemaVersion(writerSchemaVersion)
	for _, doc := range docs {
		docSchema := draftDocumentSchemaVersion(doc)
		if docSchema > supportedSchemaVersion {
			return status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_SCHEMA_TOO_NEW: 文档 %s 声明 schema %s 高于服务端支持集",
				doc.GetDocumentId(), docSchema)
		}
		if docSchema == schemaVersionV2 && writer != schemaVersionV2 {
			return status.Errorf(codes.FailedPrecondition,
				"DOCUMENT_SCHEMA_TOO_NEW: 文档 %s 为 v2 内容，写入方须声明 writerSchemaVersion=v2",
				doc.GetDocumentId())
		}
	}
	return nil
}

// joinPaths 拼接未知字段路径（最多展示 5 条，避免错误信息过长）。
func joinPaths(paths []string) string {
	if len(paths) > 5 {
		paths = paths[:5]
	}
	return strings.Join(paths, ",")
}

// requestDigest 计算幂等请求摘要：绑定草稿、预期版本、写入方版本与变更内容，
// 同键同参返回原结果、异参返回 IDEMPOTENCY_CONFLICT。
func requestDigest(draftID string, expectedRevision uint64, writerVersion string, changes []DraftChange) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%s|", draftID, expectedRevision, writerVersion)
	for _, ch := range changes {
		if ch.Put != nil {
			fmt.Fprintf(h, "put:%s:%x|", ch.Put.DocumentId, sha256.Sum256(ch.Put.Content))
		} else {
			fmt.Fprintf(h, "remove:%s|", ch.RemoveId)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ValidateDraft 校验草稿：优先复用该修订的编译快照（解码与结构索引只做一次），
// 只读（含未知字段）文档返回阻断问题，未通过时由 rcs-api 映射 422。
func (s *Service) ValidateDraft(ctx context.Context, req *rcsv1.ValidateDraftRequest) (*rcsv1.ValidationReport, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	cs, err := s.compiledSnapshotFor(ctx, req.GetDraftId(), req.GetDraftRevision())
	if err != nil {
		return nil, err
	}
	return cs.validationReport(), nil
}

// compiledSnapshotFor 返回指定修订的编译快照：命中缓存时跳过整站文档读取与
// protojson 解析，未命中时加载快照并编译后写入有限容量缓存。
func (s *Service) compiledSnapshotFor(ctx context.Context, draftID string, revision uint64) (*compiledSnapshot, error) {
	if s.cache != nil {
		rev := revision
		if rev == 0 {
			// 头版本请求：先解析当前修订再查缓存；解析失败按 LoadSnapshot 的
			// 错误语义返回（此处不提前暴露，避免改变错误码）。
			if view, err := s.store.GetDraft(ctx, draftID); err == nil {
				rev = view.GetDraftRevision()
			}
		}
		if rev != 0 {
			if cs := s.cache.get(cacheKey(draftID, rev)); cs != nil {
				return cs, nil
			}
		}
	}
	snap, err := s.store.LoadSnapshot(ctx, draftID, revision)
	if err != nil {
		return nil, err
	}
	cs := compileSnapshot(snap, s.compile)
	if s.cache != nil {
		s.cache.put(cacheKey(draftID, uint64(snap.Revision)), cs)
	}
	// 异步预热：把新修订首请求的邻接表建表成本挪出请求路径（失败由懒构建兜底）。
	if s.opts.Prewarm {
		cs.startPrewarm(s.opts.PrewarmMaps)
	}
	return cs, nil
}
