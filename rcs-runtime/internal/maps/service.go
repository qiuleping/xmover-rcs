package maps

import (
	"context"
	"encoding/json"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// Service 是 rcs-map 的 MapRelease gRPC 实现（D08 草稿与修订比较更新，D09 发布闭环：
// RequestRelease 冻结草稿并提交核心激活，FetchReleaseArtifact 校验摘要与短期读取授权）。
// 站点隔离与授权在 D17 落实。
type Service struct {
	rcsv1.UnimplementedMapReleaseServer
	store  *Store
	siteID string
	core   rcsv1.ReleaseActivationClient
}

// NewService 构造 MapRelease 服务；core 为 rcs-core 激活客户端（可为空，发布时校验）。
func NewService(store *Store, siteID string, core rcsv1.ReleaseActivationClient) *Service {
	return &Service{store: store, siteID: siteID, core: core}
}

// checkSite 校验请求站点归属。
func (s *Service) checkSite(ctx *rcsv1.RequestContext) error {
	if ctx == nil || ctx.GetSiteId() != s.siteID {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return nil
}

// CreateDraft 创建空草稿；以 operationId 为草稿 ID，重复操作按 operationId 幂等（08契约 §5）。
func (s *Service) CreateDraft(ctx context.Context, req *rcsv1.CreateDraftRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	return s.store.CreateDraft(ctx, req.GetOperationId(), req.GetBaseReleaseId())
}

// GetDraft 返回草稿视图。
func (s *Service) GetDraft(ctx context.Context, req *rcsv1.GetDraftRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	return s.store.GetDraft(ctx, req.GetDraftId())
}

// GetDraftDocument 按草稿版本返回文档内容：布局地图文档转换为 MapDocument。
func (s *Service) GetDraftDocument(ctx context.Context, req *rcsv1.GetDraftDocumentRequest) (*rcsv1.DraftDocument, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	content, err := s.store.GetDraftDocument(ctx, req.GetDraftId(), req.GetDraftRevision(), req.GetDocumentId())
	if err != nil {
		return nil, err
	}
	md, err := convertMapDocument(content)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 文档 %s 无法解析为地图文档", req.GetDocumentId())
	}
	return &rcsv1.DraftDocument{
		DocumentId: req.GetDocumentId(),
		Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: md},
	}, nil
}

// convertMapDocument 把布局地图原始 JSON 转换为内部 MapDocument：
// 路网点映射为节点，路线映射为边；库位/工位映射在 D09 落地。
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

// UpdateDraftDocument 修订比较更新：版本不匹配返回冲突，匹配时递增版本并应用变更。
func (s *Service) UpdateDraftDocument(ctx context.Context, req *rcsv1.UpdateDraftDocumentRequest) (*rcsv1.DraftView, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	change := DraftChange{}
	switch c := req.GetChange().(type) {
	case *rcsv1.UpdateDraftDocumentRequest_PutDocument:
		// put：文档内容序列化为 JSON 保存。
		content, err := json.Marshal(c.PutDocument)
		if err != nil {
			return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 文档编码失败")
		}
		change.Put = &DraftDocument{DocumentId: c.PutDocument.GetDocumentId(), Content: content}
	case *rcsv1.UpdateDraftDocumentRequest_RemoveDocumentId:
		change.RemoveId = c.RemoveDocumentId
	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少变更")
	}
	return s.store.UpdateDraftDocument(ctx, req.GetDraftId(), req.GetExpectedDraftRevision(), change)
}

// ValidateDraft 校验草稿：加载全部文档并检查引用闭合（D09 扩展为完整校验）。
func (s *Service) ValidateDraft(ctx context.Context, req *rcsv1.ValidateDraftRequest) (*rcsv1.ValidationReport, error) {
	if err := s.checkSite(req.GetContext()); err != nil {
		return nil, err
	}
	view, err := s.store.GetDraft(ctx, req.GetDraftId())
	if err != nil {
		return nil, err
	}
	if view.GetDraftRevision() != req.GetDraftRevision() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"REVISION_CONFLICT: 当前草稿版本 %d，期望 %d", view.GetDraftRevision(), req.GetDraftRevision())
	}
	report := &rcsv1.ValidationReport{
		DraftId: req.GetDraftId(), DraftRevision: req.GetDraftRevision(), Passed: true,
	}
	// 逐个文档做基础引用检查（点引用、线端点引用）。
	for _, docID := range view.GetDocumentIds() {
		content, err := s.store.GetDraftDocument(ctx, req.GetDraftId(), req.GetDraftRevision(), docID)
		if err != nil {
			return nil, err
		}
		for _, issue := range validateMapDocument(docID, content) {
			report.Passed = false
			report.Issues = append(report.Issues, issue)
		}
	}
	return report, nil
}

// validateMapDocument 检查布局地图文档的路网引用：线端点与库位 pointId 必须引用存在的路网点。
func validateMapDocument(docID string, content []byte) []*rcsv1.Issue {
	var issues []*rcsv1.Issue
	var doc struct {
		Content struct {
			Points []struct {
				Id string `json:"id"`
			} `json:"points"`
			Lines []struct {
				StartPointId string `json:"startPointId"`
				EndPointId   string `json:"endPointId"`
			} `json:"lines"`
			StorageLocations []struct {
				Id      string `json:"id"`
				PointId string `json:"pointId"`
			} `json:"storageLocations"`
		} `json:"content"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		return append(issues, &rcsv1.Issue{Code: "DOCUMENT_PARSE_FAILED", Message: "文档无法解析"})
	}
	pointIDs := make(map[string]bool, len(doc.Content.Points))
	for _, p := range doc.Content.Points {
		pointIDs[p.Id] = true
	}
	if len(doc.Content.Points) == 0 {
		issues = append(issues, &rcsv1.Issue{Code: "ROAD_NETWORK_EMPTY", Message: "路网点为空"})
	}
	for _, l := range doc.Content.Lines {
		if !pointIDs[l.StartPointId] || !pointIDs[l.EndPointId] {
			issues = append(issues, &rcsv1.Issue{
				Code:    "LINE_ENDPOINT_MISSING",
				Message: "线端点引用不存在的路网点: " + l.StartPointId + "->" + l.EndPointId,
			})
		}
	}
	for _, s := range doc.Content.StorageLocations {
		if !pointIDs[s.PointId] {
			issues = append(issues, &rcsv1.Issue{
				Code:    "LOCATION_POINT_MISSING",
				Message: "库位 pointId 引用不存在的路网点: " + s.Id + "@" + s.PointId,
			})
		}
	}
	return issues
}
