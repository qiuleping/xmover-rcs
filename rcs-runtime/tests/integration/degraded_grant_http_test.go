package integration

// L-01 降级授权 HTTP 入口端到端验证（V1.1 CLOSE 缺口）。
//
// 验收主线：授予 → 生效 → 撤销 → 失效，全部经 rcs-api 的真实 HTTP 路由发起，
// 核心走 bufconn 上的真实 gRPC 服务，数据库为一次性真实 PostgreSQL。
// 覆盖：双签/自批/TTL/范围负例、权限不足 403、站点隔离 403/404、幂等重放与冲突、
// WRITE_PAUSED 下的恢复授予、撤销后 ACTIVE_DEGRADED 自动转 WRITE_PAUSED，以及
// audit_log 与 ha_gate_events 的审计落地。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	"rcs.local/runtime/internal/ha"
)

// degradedGrantCollectionPath 是授予入口路径（撤销在其下追加 /{grantId}/revoke）。
func degradedGrantCollectionPath() string {
	return "/api/v1/sites/" + consoleSite + "/console/degraded-grants"
}

// degradedGrantBody 构造一份合法的授予请求体；调用方按用例覆盖字段。
func degradedGrantBody(grantID string) map[string]any {
	return map[string]any{
		"grantId": grantID,
		"scope": map[string]any{
			"inFlightOnly":   true,
			"domains":        []string{"dom-1"},
			"allowedActions": []string{"dispatch"},
		},
		"reason":     "同步副本丢失，限域降级",
		"approvedBy": []string{"ops-lead", "site-owner"},
		"ticket":     "CHG-L01-1",
		"ttlSeconds": 600,
		"evidence":   map[string]string{"incidentId": "INC-L01"},
	}
}

// degradedErrorEnvelope 解析非 200 响应信封（code/msg/reason）。
func degradedErrorEnvelope(t *testing.T, status int, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("错误响应不是合法 JSON（status=%d）: %v (%s)", status, err, string(raw))
	}
	return out
}

// refreshConsoleLease 在同一 boot_id 上续租，避免长用例跨过首次租约的 1 分钟有效期。
func refreshConsoleLease(t *testing.T, h *consoleE2E) {
	t.Helper()
	if h.guard == nil {
		return
	}
	ctx := context.Background()
	state, err := h.store.GetProductionState(ctx, consoleSite)
	if err != nil {
		t.Fatalf("读取生产状态失败: %v", err)
	}
	if _, err := h.store.AcquireProductionLease(ctx, core.LeaseAcquireInput{
		SiteID: consoleSite, BootID: h.guard.BootID(),
		NodeID: "node-" + h.guard.BootID(), TTL: 5 * time.Minute,
		ProtectionTier: ha.ProtectionAsyncWAL, Token: state.LeaseToken,
	}); err != nil {
		t.Fatalf("续租失败: %v", err)
	}
}

// TestDegradedGrantHTTPGrantRevokeLifecycle 覆盖授予→生效→撤销→失效主链路。
func TestDegradedGrantHTTPGrantRevokeLifecycle(t *testing.T) {
	h := newConsoleE2E(t, true)
	h.seedGrant(t, consoleE2EPrincipal, "ha.degrade.grant", "ha.degrade.revoke")
	ctx := context.Background()
	collection := degradedGrantCollectionPath()

	// 1) 授予：双签 + 范围 + TTL，服务端绑定当前代次与 timeline。
	status, _, raw := h.request(http.MethodPost, collection, "console-ok", "req-l01-grant",
		degradedGrantBody("grant-l01-1"))
	grant := readJSON(t, status, raw)
	if !jsonBool(grant, "found") || jsonStr(grant, "state") != "active" ||
		jsonStr(grant, "protectionLevel") != ha.ProtectionDegraded {
		t.Fatalf("授予响应应为 active/DEGRADED: %s", string(raw))
	}
	if !jsonBool(grant, "validNow") || jsonStr(grant, "invalidReason") != "" {
		t.Fatalf("新授予应 validNow=true: %s", string(raw))
	}
	if jsonStr(grant, "requestedBy") != consoleE2EPrincipal || jsonStr(grant, "ticket") != "CHG-L01-1" {
		t.Fatalf("申请人应取认证身份、工单原样返回: %s", string(raw))
	}
	if got := jsonStrings(grant, "approvedBy"); len(got) != 2 {
		t.Fatalf("应返回两名审批人，实际 %v: %s", got, string(raw))
	}
	if scopeJSON := jsonStr(grant, "scopeJson"); !strings.Contains(scopeJSON, `"dispatch"`) {
		t.Fatalf("scopeJson 应包含 dispatch: %q", scopeJSON)
	}
	if jsonStr(grant, "grantedAt") == "" || jsonStr(grant, "expiresAt") == "" {
		t.Fatalf("授予/到期时间不得为空: %s", string(raw))
	}

	// 库内断言：代次与 timeline 绑定正确、证据落库。
	var epoch, timeline int64
	var evidence string
	if err := h.conn.QueryRow(ctx,
		`SELECT epoch, timeline_id, coalesce(evidence->>'incidentId','')
		 FROM rcs_core.degradation_grants WHERE site_id=$1 AND grant_id=$2`,
		consoleSite, "grant-l01-1").Scan(&epoch, &timeline, &evidence); err != nil {
		t.Fatalf("读取授权行失败: %v", err)
	}
	var currentEpoch int64
	if err := h.conn.QueryRow(ctx,
		`SELECT MAX(epoch) FROM rcs_core.site_epoch WHERE site_id=$1`, consoleSite).
		Scan(&currentEpoch); err != nil {
		t.Fatalf("读取当前代次失败: %v", err)
	}
	if epoch != currentEpoch || timeline != 1 || evidence != "INC-L01" {
		t.Fatalf("授权应绑定当前代次/timeline 且落证据，实际 epoch=%d timeline=%d evidence=%q",
			epoch, timeline, evidence)
	}

	// 2) 生效：授权可被核心读为当前有效授权，进入 ACTIVE_DEGRADED 后发令放行。
	active, found, err := h.store.GetActiveDegradedGrant(ctx, consoleSite)
	if err != nil || !found || active.GrantID != "grant-l01-1" {
		t.Fatalf("核心应读到当前有效授权: found=%v err=%v", found, err)
	}
	refreshConsoleLease(t, h)
	state, err := h.store.GetProductionState(ctx, consoleSite)
	if err != nil {
		t.Fatalf("读取生产状态失败: %v", err)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: consoleSite, Mode: ha.ModeActiveDegraded,
		ProtectionLevel: ha.ProtectionDegraded, Reason: "L-01 生效验证",
		Actor: "ops-lead", LeaseToken: state.LeaseToken, DegradedGrantID: "grant-l01-1",
	}); err != nil {
		t.Fatalf("进入 ACTIVE_DEGRADED 失败: %v", err)
	}
	if err := h.guard.Authorize(ctx, ha.OpDispatch, consoleE2EPrincipal); err != nil {
		t.Fatalf("授权范围内发令应放行: %v", err)
	}

	// 3) 幂等：同 grantId 同参重放返回原授权，不产生第二行。
	status, _, raw = h.request(http.MethodPost, collection, "console-ok", "req-l01-replay",
		degradedGrantBody("grant-l01-1"))
	replay := readJSON(t, status, raw)
	if jsonStr(replay, "grantId") != "grant-l01-1" || jsonStr(replay, "state") != "active" {
		t.Fatalf("同参重放应返回原授权: %s", string(raw))
	}
	var rows int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.degradation_grants
		 WHERE site_id=$1 AND grant_id=$2`, consoleSite, "grant-l01-1").Scan(&rows); err != nil {
		t.Fatalf("统计授权行失败: %v", err)
	}
	if rows != 1 {
		t.Fatalf("幂等重放不得新增授权行，实际 %d", rows)
	}

	// 同 grantId 异参：幂等冲突 409。
	conflict := degradedGrantBody("grant-l01-1")
	conflict["scope"] = map[string]any{"inFlightOnly": true, "domains": []string{"dom-2"}}
	status, _, raw = h.request(http.MethodPost, collection, "console-ok", "req-l01-conflict", conflict)
	if status != http.StatusConflict {
		t.Fatalf("同 grantId 异参应 409，实际 %d: %s", status, string(raw))
	}

	// 4) 撤销：立即生效，ACTIVE_DEGRADED 转 WRITE_PAUSED。
	status, _, raw = h.request(http.MethodPost, collection+"/grant-l01-1/revoke",
		"console-ok", "req-l01-revoke", map[string]any{"reason": "同步副本恢复，撤销降级"})
	revoked := readJSON(t, status, raw)
	if jsonStr(revoked, "state") != "revoked" || jsonBool(revoked, "validNow") ||
		jsonStr(revoked, "revokedAt") == "" {
		t.Fatalf("撤销响应应为 revoked/validNow=false: %s", string(raw))
	}

	// 5) 失效：核心不再读到有效授权；发令被拒；生产状态回到停写。
	if _, found, err := h.store.GetActiveDegradedGrant(ctx, consoleSite); err != nil || found {
		t.Fatalf("撤销后不应再有有效授权: found=%v err=%v", found, err)
	}
	if err := h.guard.Authorize(ctx, ha.OpDispatch, consoleE2EPrincipal); err == nil {
		t.Fatal("撤销后发令应被拒绝")
	}
	after, err := h.store.GetProductionState(ctx, consoleSite)
	if err != nil {
		t.Fatalf("读取生产状态失败: %v", err)
	}
	if after.Mode != ha.ModeWritePaused {
		t.Fatalf("撤销后应转 WRITE_PAUSED，实际 %s", after.Mode)
	}

	// 重复撤销：站点内已无 active 授权，返回 404。
	status, _, raw = h.request(http.MethodPost, collection+"/grant-l01-1/revoke",
		"console-ok", "req-l01-revoke-again", map[string]any{"reason": "重复撤销"})
	if status != http.StatusNotFound {
		t.Fatalf("重复撤销应 404，实际 %d: %s", status, string(raw))
	}

	// 6) L-01 恢复入口：WRITE_PAUSED 下仍允许重新授予（换新 grantId 重新审批）。
	status, _, raw = h.request(http.MethodPost, collection, "console-ok", "req-l01-regrant",
		degradedGrantBody("grant-l01-2"))
	regrant := readJSON(t, status, raw)
	if jsonStr(regrant, "grantId") != "grant-l01-2" || !jsonBool(regrant, "validNow") {
		t.Fatalf("WRITE_PAUSED 下应允许重新授予: %s", string(raw))
	}

	// 7) 审计：授予/撤销各落 audit_log 与 ha_gate_events。
	for _, action := range []string{"ha.degrade.grant", "ha.degrade.revoke"} {
		var auditCount int
		if err := h.conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.audit_log
			 WHERE site_id=$1 AND action=$2 AND result='ok'`, consoleSite, action).
			Scan(&auditCount); err != nil {
			t.Fatalf("统计审计失败: %v", err)
		}
		if auditCount == 0 {
			t.Fatalf("动作 %s 未落审计", action)
		}
		var gateCount int
		if err := h.conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.ha_gate_events
			 WHERE site_id=$1 AND operation=$2`, consoleSite, action).
			Scan(&gateCount); err != nil {
			t.Fatalf("统计门禁台账失败: %v", err)
		}
		if gateCount == 0 {
			t.Fatalf("动作 %s 未落门禁台账", action)
		}
	}
}

// TestDegradedGrantHTTPPermissionAndSiteIsolation 覆盖权限不足、站点隔离与负例校验。
func TestDegradedGrantHTTPPermissionAndSiteIsolation(t *testing.T) {
	h := newConsoleE2E(t, true)
	ctx := context.Background()
	collection := degradedGrantCollectionPath()

	// 无动作码：403，且不落授权行。
	status, _, raw := h.request(http.MethodPost, collection, "console-ok", "req-l01-nogrant",
		degradedGrantBody("grant-denied"))
	if status != http.StatusForbidden {
		t.Fatalf("缺少 ha.degrade.grant 应 403，实际 %d: %s", status, string(raw))
	}
	if env := degradedErrorEnvelope(t, status, raw); jsonStr(env, "reason") != "ACTION_ACCESS_DENIED" {
		t.Fatalf("403 应带 ACTION_ACCESS_DENIED: %s", string(raw))
	}
	var count int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.degradation_grants WHERE grant_id=$1`, "grant-denied").
		Scan(&count); err != nil {
		t.Fatalf("统计授权行失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("权限不足不得落授权行，实际 %d", count)
	}

	// 站点隔离：路径站点与令牌站点不符，403，且不触达核心。
	status, _, raw = h.request(http.MethodPost,
		"/api/v1/sites/site-other/console/degraded-grants", "console-ok", "req-l01-site",
		degradedGrantBody("grant-other-site"))
	if status != http.StatusForbidden {
		t.Fatalf("跨站点应 403，实际 %d: %s", status, string(raw))
	}
	if env := degradedErrorEnvelope(t, status, raw); jsonStr(env, "reason") != "SITE_ACCESS_DENIED" {
		t.Fatalf("跨站点 403 应带 SITE_ACCESS_DENIED: %s", string(raw))
	}

	// 请求体不得声明服务端字段（申请人/状态/代次/有效期）。
	forbidden := degradedGrantBody("grant-forbidden")
	forbidden["requestedBy"] = "mallory"
	status, _, raw = h.request(http.MethodPost, collection, "console-ok", "req-l01-forbidden", forbidden)
	if status != http.StatusBadRequest {
		t.Fatalf("请求体声明 requestedBy 应 400，实际 %d: %s", status, string(raw))
	}
	if env := degradedErrorEnvelope(t, status, raw); jsonStr(env, "reason") != "PAYLOAD_OVERRIDE_FORBIDDEN" {
		t.Fatalf("应返回 PAYLOAD_OVERRIDE_FORBIDDEN: %s", string(raw))
	}

	// 授权后的负例：单签、自批、超 TTL、未登记动作、缺 grantId。
	h.seedGrant(t, consoleE2EPrincipal, "ha.degrade.grant", "ha.degrade.revoke")
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"单签", func(b map[string]any) { b["approvedBy"] = []string{"ops-lead"} }},
		{"自批", func(b map[string]any) { b["approvedBy"] = []string{consoleE2EPrincipal, "ops-lead"} }},
		{"超 TTL", func(b map[string]any) { b["ttlSeconds"] = 3601 }},
		{"未登记动作", func(b map[string]any) {
			b["scope"] = map[string]any{"inFlightOnly": true, "allowedActions": []string{"delete.everything"}}
		}},
		{"缺 grantId", func(b map[string]any) { delete(b, "grantId") }},
	}
	for i, tc := range cases {
		suffix := fmt.Sprintf("%c", 'a'+i)
		body := degradedGrantBody("grant-neg-" + suffix)
		tc.mutate(body)
		status, _, raw := h.request(http.MethodPost, collection, "console-ok",
			"req-l01-neg-"+suffix, body)
		if status != http.StatusBadRequest {
			t.Fatalf("%s 应 400，实际 %d: %s", tc.name, status, string(raw))
		}
	}

	// 撤销权限独立判定：只有授予码的主体不能撤销已有授权。
	if _, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-for-bob", SiteID: consoleSite,
		Scope:           ha.DegradedScope{InFlightOnly: true, AllowedActions: []string{ha.ActionDispatch}},
		ProtectionLevel: ha.ProtectionDegraded, Reason: "权限隔离用例",
		RequestedBy: consoleE2EPrincipal, ApprovedBy: []string{"ops-lead", "site-owner"},
		TTL: 10 * time.Minute,
	}); err != nil {
		t.Fatalf("准备授权失败: %v", err)
	}
	status, _, raw = h.request(http.MethodPost, collection+"/grant-for-bob/revoke",
		"console-nogrant", "req-l01-bob-revoke", map[string]any{"reason": "无撤销权限"})
	if status != http.StatusForbidden {
		t.Fatalf("缺少 ha.degrade.revoke 应 403，实际 %d: %s", status, string(raw))
	}

	// 跨站点 grantId：站点过滤后按不存在处理（404，不泄露它站数据）。
	status, _, raw = h.request(http.MethodPost, collection+"/grant-other-site/revoke",
		"console-ok", "req-l01-other-revoke", map[string]any{"reason": "跨站点撤销"})
	if status != http.StatusNotFound {
		t.Fatalf("跨站点 grantId 应 404，实际 %d: %s", status, string(raw))
	}
}
