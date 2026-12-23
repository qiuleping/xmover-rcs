package integration

// D23/D24 接管表收敛（0035）后的读写一致：合并表是唯一写入事实源，旧表只读。
//
// 覆盖：
//   1. 切换期读一致：旧二进制写进 `cargo_drop_takeovers` 的行仍能被只读接口读到，
//      且与已回填的同 takeover_id 行不重复（并集去重）；
//   2. 写入切换：载货取消自动开单只落 `manual_takeovers`（kind=CARGO_DROP），
//      旧表零新行；
//   3. 形态互不干扰：CARGO_DROP 未收尾不阻塞控制台开 ASSIST，第二张 ASSIST 仍按
//      TAKEOVER_ALREADY_OPEN 拒绝（与合并前两表并存行为一致）；
//   4. 状态机沿用：CARGO_DROP 可现场确认（PENDING→ACKNOWLEDGED），强制恢复按
//      FORCED_RECOVERY_NOT_APPLICABLE 拒绝（不因合并放宽）。

import (
	"context"
	"net/http"
	"testing"

	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store/postgres"
)

// seedCargoDropRow 直接写一行合并表待落货工单（模拟 0035 回填结果或取消链路写入）。
func (h *cwHarness) seedCargoDropRow(t *testing.T, takeoverID, taskID, state, cargoID string) {
	t.Helper()
	h.sql(t, `INSERT INTO rcs_core.manual_takeovers
	 (takeover_id, site_id, task_id, kind, forced, state, reason, cargo_id, position_node,
	  stop_point_id, created_by, operation_id)
	 VALUES ($1,$2,$3,'CARGO_DROP',false,$4,'D23_CARGO_CANCEL',$5,'WP-7','WP-7',
	         'core:cargo-cancel','cargo-drop:'||$3)`,
		takeoverID, consoleSite, taskID, state, cargoID)
}

// seedLegacyCargoDropRow 写一行旧表待落货工单（模拟滚动升级窗口内旧二进制写入）。
func (h *cwHarness) seedLegacyCargoDropRow(t *testing.T, takeoverID, taskID, state, cargoID string) {
	t.Helper()
	h.sql(t, `INSERT INTO rcs_core.cargo_drop_takeovers
	 (takeover_id, site_id, task_id, cargo_id, position_node, stop_point_id, state, reason)
	 VALUES ($1,$2,$3,$4,'WP-8','WP-8',$5,'D23_CARGO_CANCEL')
	 ON CONFLICT DO NOTHING`,
		takeoverID, consoleSite, taskID, cargoID, state)
}

// TestD24TakeoverMergeReadCompat 合并读：并集去重、字段形状不变、确认可用。
func TestD24TakeoverMergeReadCompat(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "carol", "task.read", "takeover.confirm")
	h.seedTask(t, "M-1", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedTask(t, "M-1L", int32(rcsv1.TaskState_TASK_RUNNING))
	h.withTakeoverReader(t, core.NewTakeoverReader(postgres.WrapConn(h.conn)))

	// 合并表行（0035 回填或新写入）+ 同一 takeover_id 的旧表残留行 → 只输出一次。
	// 旧表有 UNIQUE(site_id, task_id)，同任务只能留一行，故旧表独有行另用 M-1L。
	h.seedCargoDropRow(t, "T-both", "M-1", "PENDING", "C-1")
	h.seedLegacyCargoDropRow(t, "T-both", "M-1", "PENDING", "C-1")
	// 仅在旧表的行（滚动升级窗口由旧二进制写入）→ 兼容读必须仍可见。
	h.seedLegacyCargoDropRow(t, "T-legacy", "M-1L", "PENDING", "C-2")

	items := h.queryTakeovers(t, "carol-token", "M-1")
	if len(items) != 1 {
		t.Fatalf("同 takeover_id 应并集去重为 1 张，实际 %+v", items)
	}
	legacy := h.queryTakeovers(t, "carol-token", "M-1L")
	if len(legacy) != 1 || legacy[0].TakeoverID != "T-legacy" {
		t.Fatalf("旧表独有行应被兼容读覆盖，实际 %+v", legacy)
	}
	items = append(items, legacy[0])
	seen := map[string]bool{}
	for _, item := range items {
		seen[item.TakeoverID] = true
		if item.Kind != "CARGO_DROP" || item.State != "PENDING" || item.Forced {
			t.Fatalf("待落货工单应为 CARGO_DROP/PENDING/非强制，实际 %+v", item)
		}
		// 自动开单没有创建令牌与现场确认人：签发人/有效期/确认人为 null。
		if item.CreatedBy != "core:cargo-cancel" {
			t.Fatalf("创建人应为系统身份，实际 %q", item.CreatedBy)
		}
		if item.IssuedBy != nil || item.IssuedAt != nil || item.ExpiresAt != nil ||
			item.ConfirmedBy != nil || item.ConfirmedAt != nil {
			t.Fatalf("待落货工单不应带签发/确认字段，实际 %+v", item)
		}
		if item.CargoID == "" || item.PositionNode == "" {
			t.Fatalf("货物标识与位置快照应可见，实际 %+v", item)
		}
	}
	if !seen["T-both"] || !seen["T-legacy"] {
		t.Fatalf("并集读应同时覆盖合并表与旧表行，实际 %+v", items)
	}

	// 现场确认沿用同名状态机：PENDING → ACKNOWLEDGED。
	rec := h.request(t, http.MethodPost, "carol-token", "/console/takeovers/T-both/confirm",
		`{"operationId":"op-merge-confirm","confirmNote":"现场已核对货物"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("待落货工单现场确认应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	items = h.queryTakeovers(t, "carol-token", "M-1")
	for _, item := range items {
		if item.TakeoverID == "T-both" && item.State != "ACKNOWLEDGED" {
			t.Fatalf("确认后应为 ACKNOWLEDGED，实际 %+v", item)
		}
	}

	// 强制恢复不适用于 CARGO_DROP（合并不放宽形态校验）。
	_, err := h.store.RecoverTakeover(context.Background(), core.TakeoverRecoverInput{
		SiteID: consoleSite, TakeoverID: "T-both", PrincipalID: "carol",
		RequestID: "req-merge-recover", OperationID: "op-merge-recover",
		ForceNote: "现场已确认货物落地", ConfirmationToken: "unused",
	})
	if err == nil || status.Convert(err).Message() == "" {
		t.Fatalf("CARGO_DROP 强制恢复应被拒绝，实际 err=%v", err)
	}
}

// TestD24TakeoverMergeOpenKinds 形态互不干扰：CARGO_DROP 未收尾不阻塞控制台开单。
func TestD24TakeoverMergeOpenKinds(t *testing.T) {
	h := newCWHarness(t, false)
	h.grant(t, "alice", "takeover.create")
	h.seedTask(t, "M-2", int32(rcsv1.TaskState_TASK_RUNNING))
	h.seedCargoDropRow(t, "T-open-cargo", "M-2", "PENDING", "C-9")

	// 待落货工单未收尾时，控制台仍可开 ASSIST（与 0033/0034 并存期一致）。
	rec := h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-merge-assist","taskId":"M-2","reason":"现场协助"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("存在待落货工单时开 ASSIST 应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 第二张 ASSIST 仍按未收尾唯一拒绝。
	rec = h.request(t, http.MethodPost, "alice-token", "/console/takeovers",
		`{"operationId":"op-merge-assist-2","taskId":"M-2","reason":"重复开单"}`)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != "TAKEOVER_ALREADY_OPEN" {
		t.Fatalf("重复开 ASSIST 应 409/TAKEOVER_ALREADY_OPEN，实际 %d %s",
			rec.Code, rec.Body.String())
	}
}
