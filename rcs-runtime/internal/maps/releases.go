package maps

// 发布列表（D09 地图侧，ListReleases）。
//
// 分页读取站点发布历史，按 createdAt 倒序游标（keyset）翻页；发布状态由 rcs-map
// 向 rcs-core 逐条查询激活状态得到（map 只持有发布与制品，激活指针归核心）。
// 核心不可达时状态记为未声明并附问题项，不阻断历史查询（配置服务对账仍可用）。
// 指定 state 过滤时不做总数统计（totalCount=0 表示未统计）。

import (
	"context"
	"encoding/base64"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 发布列表分页默认值与上限。
const (
	defaultReleasePageSize = 20
	maxReleasePageSize     = 100
	// releaseStateScanFactor 是状态过滤时的扫描放大倍数：过滤后可能不足一页，
	// 允许在不命中时多看几批，避免频繁空页。
	releaseStateScanFactor = 4
)

// releaseRow 是发布记录行（本地持久字段，状态另向核心查询）。
type releaseRow struct {
	ReleaseID     string
	ActivationID  string
	DraftID       string
	DraftRevision int64
	RequestedBy   string
	BaseReleaseID string
	FormatVersion string
	CreatedAt     time.Time
}

// releaseCursor 是发布列表游标（createdAt + activationId 保证稳定翻页）。
type releaseCursor struct {
	CreatedAt    time.Time
	ActivationID string
}

// encodeReleaseCursor 把游标编码为不透明 pageToken。
func encodeReleaseCursor(c releaseCursor) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(c.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + c.ActivationID))
}

// decodeReleaseCursor 解析 pageToken（空=首屏）；格式非法返回 INVALID_ARGUMENT。
func decodeReleaseCursor(token string) (*releaseCursor, error) {
	if token == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	return &releaseCursor{CreatedAt: ts, ActivationID: parts[1]}, nil
}

// ListReleaseRows 按 createdAt 倒序读取一页发布记录；cursor 为空表示首屏。
func (s *Store) ListReleaseRows(ctx context.Context, cursor *releaseCursor, limit int) ([]releaseRow, error) {
	query := `SELECT release_id, activation_id, draft_id, draft_revision,
	                 requested_by, COALESCE(base_release_id,''), format_version, created_at
	          FROM rcs_map.release_requests`
	args := []any{}
	if cursor != nil {
		query += ` WHERE (created_at, activation_id) < ($1, $2)`
		args = append(args, cursor.CreatedAt, cursor.ActivationID)
	}
	query += ` ORDER BY created_at DESC, activation_id DESC LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []releaseRow
	for rows.Next() {
		var r releaseRow
		if err := rows.Scan(&r.ReleaseID, &r.ActivationID, &r.DraftID, &r.DraftRevision,
			&r.RequestedBy, &r.BaseReleaseID, &r.FormatVersion, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountReleaseRows 统计发布记录总数（未按状态过滤时用于 totalCount）。
func (s *Store) CountReleaseRows(ctx context.Context) (uint64, error) {
	var count int64
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM rcs_map.release_requests`).Scan(&count); err != nil {
		return 0, err
	}
	return uint64(count), nil
}

// ListReleases 分页返回发布历史：状态逐条向核心查询，按 createdAt 倒序游标翻页。
func (s *Service) ListReleases(ctx context.Context, req *rcsv1.ListReleasesRequest) (*rcsv1.ListReleasesReply, error) {
	if err := s.checkSite(ctx, req.GetContext()); err != nil {
		return nil, err
	}
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultReleasePageSize
	}
	if pageSize > maxReleasePageSize {
		pageSize = maxReleasePageSize
	}
	cursor, err := decodeReleaseCursor(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	stateFilter := req.GetState()
	filterByState := stateFilter != rcsv1.ReleaseView_STATE_UNSPECIFIED

	reply := &rcsv1.ListReleasesReply{}
	scanned := 0
	scanLimit := pageSize
	for len(reply.Releases) < pageSize {
		rows, err := s.store.ListReleaseRows(ctx, cursor, scanLimit)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return reply, nil
		}
		for _, row := range rows {
			summary, err := s.releaseSummary(ctx, req.GetContext(), row)
			if err != nil {
				return nil, err
			}
			cursor = &releaseCursor{CreatedAt: row.CreatedAt, ActivationID: row.ActivationID}
			scanned++
			if filterByState && summary.GetState() != stateFilter {
				continue
			}
			reply.Releases = append(reply.Releases, summary)
			if len(reply.Releases) >= pageSize {
				break
			}
		}
		// 本批已用尽说明没有更多历史；否则继续按新游标扫描。
		if len(rows) < scanLimit || len(reply.Releases) >= pageSize {
			break
		}
		if filterByState {
			if scanned > pageSize*releaseStateScanFactor {
				break
			}
		}
	}
	if len(reply.Releases) > 0 && len(reply.Releases) >= pageSize {
		reply.NextPageToken = encodeReleaseCursor(*cursor)
	}
	if !filterByState {
		total, err := s.store.CountReleaseRows(ctx)
		if err != nil {
			return nil, err
		}
		reply.TotalCount = total
	}
	return reply, nil
}

// releaseSummary 组装单条发布摘要：本地记录 + 向核心查询的激活状态。
func (s *Service) releaseSummary(ctx context.Context, reqCtx *rcsv1.RequestContext,
	row releaseRow) (*rcsv1.ReleaseSummary, error) {
	summary := &rcsv1.ReleaseSummary{
		ActivationId: row.ActivationID, ReleaseId: row.ReleaseID,
		CreatedAt: timestamppb.New(row.CreatedAt), RequestedBy: row.RequestedBy,
		BaseReleaseId: row.BaseReleaseID, DraftId: row.DraftID,
		DraftRevision: uint64(row.DraftRevision),
	}
	if s.core == nil {
		summary.State = rcsv1.ReleaseView_STATE_UNSPECIFIED
		summary.Issues = append(summary.Issues, issue(rcsv1.Issue_SEVERITY_INFO,
			"RELEASE_STATE_UNAVAILABLE", "", row.ActivationID, "", "未配置 rcs-core，激活状态未知"))
		return summary, nil
	}
	// 逐条查询激活状态：单次调用独立超时，核心不可达时降级为未声明而不阻断列表。
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	view, err := s.core.GetActivationStatus(callCtx, &rcsv1.GetActivationStatusRequest{
		Context: reqCtx, ActivationId: row.ActivationID,
	})
	if err != nil {
		summary.State = rcsv1.ReleaseView_STATE_UNSPECIFIED
		summary.Issues = append(summary.Issues, issue(rcsv1.Issue_SEVERITY_WARNING,
			"RELEASE_STATE_UNAVAILABLE", "", row.ActivationID, "", "激活状态查询失败: "+err.Error()))
		return summary, nil
	}
	summary.State = view.GetState()
	summary.Issues = view.GetIssues()
	return summary, nil
}
