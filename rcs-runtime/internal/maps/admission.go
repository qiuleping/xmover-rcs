package maps

// 路线预览准入与请求预算（MAP-009 S3）。
//
// 大图预览的单请求 CPU 与内存开销远高于普通查询：冷路径要并行构建沿路多图的
// 邻接表（10 万节点/20 万边时单请求峰值可达数十 MiB），并发叠加会拖垮进程。
// 这里在服务入口做两层保护：
//   - 准入：同图与跨图/跨层分别限额（默认 8 / 4），超限立即返回可重试的
//     ResourceExhausted（HTTP 侧 429 + Retry-After），不产生任何响应体；
//   - 预算：单请求搜索/构建超时即中止，调用方把结果降级为不带预览的响应
//     （reachable=false + ROUTE_PREVIEW_BUDGET_EXCEEDED），不返回半成品分段。

import (
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// defaultPreviewSameLimit 是同图预览默认并发上限。
	defaultPreviewSameLimit = 8
	// defaultPreviewCrossLimit 是跨图/跨层预览默认并发上限（单请求建表更多）。
	defaultPreviewCrossLimit = 4
	// defaultPreviewBudget 是单请求默认试算预算；0 表示不限。
	defaultPreviewBudget = 200 * time.Millisecond
)

// previewAdmission 是路线预览的准入闸门（按同图 / 跨图分层限额）。
type previewAdmission struct {
	same  chan struct{}
	cross chan struct{}
}

// newPreviewAdmission 创建准入闸门；非正数取默认值（同图 8、跨图 4）。
func newPreviewAdmission(same, cross int) *previewAdmission {
	if same <= 0 {
		same = defaultPreviewSameLimit
	}
	if cross <= 0 {
		cross = defaultPreviewCrossLimit
	}
	return &previewAdmission{same: make(chan struct{}, same), cross: make(chan struct{}, cross)}
}

// enter 尝试取得一个预览名额：成功返回释放函数；超限返回可重试的
// ResourceExhausted，调用方据此返回空响应（不产生半成品结果）。
func (a *previewAdmission) enter(cross bool) (func(), error) {
	if a == nil {
		return func() {}, nil
	}
	ch, kind := a.same, "同图"
	if cross {
		ch, kind = a.cross, "跨图/跨层"
	}
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
		return nil, status.Errorf(codes.ResourceExhausted,
			"ROUTE_PREVIEW_BUSY: %s预览并发已达上限，请稍后按同一 draftRevision 重试（不要改用新修订）", kind)
	}
}
