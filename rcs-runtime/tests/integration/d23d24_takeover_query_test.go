package integration

// D23/D24 接管工单只读查询：按任务查工单（N04 第一、二段现状）。
//
// 用例覆盖「同一任务两人接力」：
//   1. 第三人查询空态（读服务端事实，不依赖任何本机记录）；
//   2. A 发起强制接管缺令牌 → 409 DUAL_CONFIRMATION_REQUIRED；
//   3. B（第二操作者）签发 takeover.create 令牌；
//   4. A 带令牌提交 → PENDING/FORCED；
//   5. 第三人按任务查询：可见工单号、kind、状态、创建人、签发人、有效期、未确认；
//   6. 现场确认后再次查询：状态流转 ACKNOWLEDGED 并带确认人/确认时间；
//   7. 权限：无 task.read 的操作者查询 → 403；不存在任务 → 404。

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store/postgres"
)

// takeoverQueryItem 是只读接口返回的单张工单字段（与 HTTP JSON 对应）。
type takeoverQueryItem struct {
	TakeoverID   string     `json:"takeoverId"`
	TaskID       string     `json:"taskId"`
	Kind         string     `json:"kind"`
	State        string     `json:"state"`
	Forced       bool       `json:"forced"`
	CreatedBy    string     `json:"createdBy"`
	IssuedBy     *string    `json:"issuedBy"`
	IssuedAt     *time.Time `json:"issuedAt"`
	ExpiresAt    *time.Time `json:"expiresAt"`
	ConfirmedBy  *string    `json:"confirmedBy"`
	ConfirmedAt  *time.Time `json:"confirmedAt"`
	PositionNode string     `json:"positionNode"`
	CargoID      string     `json:"cargoId"`
}

// withTakeoverReader 在写路由夹具上挂载接管工单只读查询端口（其余路由不变）。
func (h *cwHarness) withTakeoverReader(t *testing.T, reader api.TakeoverReader) {
	t.Helper()
	h.handler = api.NewAdminHandlerWithConsoleAndTakeoverRead(api.Config{
		SiteID: consoleSite, ConsoleTokens: cwTokens(),
	}, nil, h.ops, nil, nil, h.console, reader,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// queryTakeovers 以指定令牌查询任务接管工单并断言 HTTP 200。
func (h *cwHarness) queryTakeovers(t *testing.T, token, taskID string) []takeoverQueryItem {
	t.Helper()
	rec := h.request(t, http.MethodGet, token, "/console/tasks/"+taskID+"/takeovers", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("接管工单查询应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var reply struct {
		TaskID string              `json:"taskId"`
		Items  []takeoverQueryItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("接管工单响应解析失败: %v", err)
	}
	if reply.TaskID != taskID {
		t.Fatalf("响应任务号不符: %s != %s", reply.TaskID, taskID)
	}
	return reply.Items
}

// TestD24TaskTakeoverQuery 两人接力：A 发起、B 签发令牌、A 带令牌提交，第三人查询可见。
func TestD24TaskTakeoverQuery(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "alice", "takeover.create")
	h.grant(t, "bob", "takeover.create")
	h.grant(t, "carol", "task.read", "takeover.confirm")
	h.seedTask(t, "Q-1", int32(rcsv1.TaskState_TASK_RUNNING))
	// 只读端口由核心的 SQL 读模型实现，与工单写入共用同一真库。
	h.withTakeoverReader(t, core.NewTakeoverReader(postgres.WrapConn(h.conn)))

	// 1. 查询空态：读的是服务端事实，创建前无任何工单。
	if items := h.queryTakeovers(t, "carol-token", "Q-1"); len(items) != 0 {
		t.Fatalf("创建前不应有工单，实际 %+v", items)
	}

	// 2. A 发起强制接管但未带令牌：服务端判定需要第二操作者，零写入。
	rec := h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-q1-1","taskId":"Q-1","forced":true,"reason":"现场需越过自动流程"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "DUAL_CONFIRMATION_REQUIRED" {
		t.Fatalf("强制接管缺令牌应 409/DUAL_CONFIRMATION_REQUIRED，实际 %d %s",
			rec.Code, rec.Body.String())
	}

	// 3. B 签发 takeover.create 令牌（目标为任务本身）。
	token := h.issueToken(t, "bob-token", "takeover.create", "TASK", "Q-1")

	// 4. A 带令牌提交：强制接管创建成功，状态 PENDING。
	rec = h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-q1-2","taskId":"Q-1","forced":true,"reason":"现场需越过自动流程",
		  "confirmationToken":"`+token+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("带令牌创建强制接管应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var created rcsv1.TaskActionReply
	if err := protojson.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("创建响应解析失败: %v", err)
	}
	takeoverID := created.GetTakeover().GetTakeoverId()
	if takeoverID == "" {
		t.Fatalf("创建响应缺少工单号: %s", rec.Body.String())
	}

	// 5. 第三人按任务查询：工单号、kind、状态、创建人、签发人、有效期可见，
	//    尚未现场确认（confirm 字段为 null）。
	items := h.queryTakeovers(t, "carol-token", "Q-1")
	if len(items) != 1 {
		t.Fatalf("应查到 1 张工单，实际 %+v", items)
	}
	item := items[0]
	if item.TakeoverID != takeoverID || item.TaskID != "Q-1" {
		t.Fatalf("工单号/任务号不符: %+v", item)
	}
	if item.Kind != "FORCED" || item.State != "PENDING" || !item.Forced {
		t.Fatalf("强制接管应为 FORCED/PENDING，实际 %+v", item)
	}
	if item.CreatedBy != "alice" {
		t.Fatalf("创建人应为 alice，实际 %q", item.CreatedBy)
	}
	if item.IssuedBy == nil || *item.IssuedBy != "bob" {
		t.Fatalf("签发人应为 bob，实际 %+v", item.IssuedBy)
	}
	if item.IssuedAt == nil || item.ExpiresAt == nil {
		t.Fatalf("签发时刻与有效期应可见: %+v", item)
	}
	if !item.ExpiresAt.After(time.Now()) {
		t.Fatalf("令牌有效期应尚未过期: %v", item.ExpiresAt)
	}
	if item.ConfirmedBy != nil || item.ConfirmedAt != nil {
		t.Fatalf("未确认时确认人与时间应为 null: %+v", item)
	}

	// 6. 现场确认（第二段）：第三人 carol 实名确认。
	rec = h.request(t, http.MethodPost, "carol-token",
		"/console/takeovers/"+takeoverID+"/confirm",
		`{"operationId":"op-q1-confirm","confirmNote":"现场已核对货物与模式"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("现场确认应 200，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 7. 再次查询：状态流转为 ACKNOWLEDGED，并带确认人与确认时间。
	items = h.queryTakeovers(t, "carol-token", "Q-1")
	if len(items) != 1 || items[0].State != "ACKNOWLEDGED" {
		t.Fatalf("确认后应查到 ACKNOWLEDGED 工单，实际 %+v", items)
	}
	if items[0].ConfirmedBy == nil || *items[0].ConfirmedBy != "carol" ||
		items[0].ConfirmedAt == nil {
		t.Fatalf("确认后应记录确认人与时间: %+v", items[0])
	}

	// 8. 权限沿用 task.read：只有 takeover.create 的 bob 查询被拒 403。
	rec = h.request(t, http.MethodGet, "bob-token", "/console/tasks/Q-1/takeovers", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("无 task.read 查询应 403，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 9. 不存在的任务由核心详情判定为 404，不返回伪造空列表。
	rec = h.request(t, http.MethodGet, "carol-token", "/console/tasks/Q-missing/takeovers", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在任务应 404，实际 %d %s", rec.Code, rec.Body.String())
	}
}
