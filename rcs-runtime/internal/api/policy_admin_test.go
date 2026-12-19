package api

// 策略配置生产入口网关单测（20 提案 R4）：策略写令牌解析、只读令牌不得写入、
// 令牌站点校验与响应形状；使用替身 PolicyAdmin 客户端，不依赖核心。

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// fakePolicyAdmin 是策略管理客户端替身（固定返回版本 7 与 created）。
type fakePolicyAdmin struct {
	lastSet *rcsv1.SetPolicyConfigRequest
}

func (f *fakePolicyAdmin) SetPolicyConfig(_ context.Context, in *rcsv1.SetPolicyConfigRequest,
	_ ...grpc.CallOption) (*rcsv1.SetPolicyConfigReply, error) {
	f.lastSet = in
	return &rcsv1.SetPolicyConfigReply{
		PolicyRevision: 7,
		Disposition:    rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
	}, nil
}

func (f *fakePolicyAdmin) GetPolicyConfig(_ context.Context, _ *rcsv1.GetPolicyConfigRequest,
	_ ...grpc.CallOption) (*rcsv1.PolicyConfigView, error) {
	return &rcsv1.PolicyConfigView{PolicyRevision: 3, LatestRevision: 5}, nil
}

// newPolicyTestServer 构造策略路由测试服务（策略令牌与只读运维令牌分属不同集合）。
func newPolicyTestServer(t *testing.T) (*fakePolicyAdmin, *httptest.Server) {
	t.Helper()
	fake := &fakePolicyAdmin{}
	cfg := Config{
		SiteID:            "site-a",
		AdminTokens:       map[string]string{"token-ops": "site-a"},
		PolicyAdminTokens: map[string]string{"token-policy": "site-a", "token-other": "site-b"},
	}
	handler := NewAdminHandler(cfg, nil, nil, nil, fake,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return fake, srv
}

// doPolicyRequest 发起策略路由请求并返回状态码与响应体。
func doPolicyRequest(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// TestPolicyWriteRequiresPolicyToken 只读运维令牌不得写入策略（403），缺令牌 401，
// 策略令牌写入成功且 disposition 输出 created、版本号为十进制数字。
func TestPolicyWriteRequiresPolicyToken(t *testing.T) {
	fake, srv := newPolicyTestServer(t)
	url := srv.URL + "/api/v1/sites/site-a/policy-configs/assignment"
	body := `{"operationId":"op-1","policyId":"batch.mincost","implementationVersion":"1.0","enabled":true}`

	if code, _ := doPolicyRequest(t, http.MethodPut, url, "", body); code != http.StatusUnauthorized {
		t.Errorf("缺令牌应 401，实际 %d", code)
	}
	if code, _ := doPolicyRequest(t, http.MethodPut, url, "token-ops", body); code != http.StatusForbidden {
		t.Errorf("只读运维令牌写策略应 403，实际 %d", code)
	}
	if code, resp := doPolicyRequest(t, http.MethodPut, url, "token-other", body); code != http.StatusForbidden {
		t.Errorf("异站点令牌应 403，实际 %d %s", code, resp)
	}
	code, resp := doPolicyRequest(t, http.MethodPut, url, "token-policy", body)
	if code != http.StatusOK {
		t.Fatalf("策略令牌写入应 200，实际 %d %s", code, resp)
	}
	if !strings.Contains(resp, `"disposition":"created"`) {
		t.Errorf("disposition 应输出 created: %s", resp)
	}
	if !strings.Contains(resp, `"policyRevision":7`) {
		t.Errorf("policyRevision 应为十进制数字: %s", resp)
	}
	if fake.lastSet == nil || fake.lastSet.GetKind() != "assignment" {
		t.Errorf("kind 应只取路径值: %+v", fake.lastSet)
	}
}

// TestPolicyWriteRequiresEnabled enabled 缺省不得按 false 落库（返回 400）。
func TestPolicyWriteRequiresEnabled(t *testing.T) {
	_, srv := newPolicyTestServer(t)
	url := srv.URL + "/api/v1/sites/site-a/policy-configs/route"
	code, resp := doPolicyRequest(t, http.MethodPut, url, "token-policy",
		`{"operationId":"op-1","policyId":"x","implementationVersion":"1.0"}`)
	if code != http.StatusBadRequest {
		t.Errorf("缺少 enabled 应 400，实际 %d %s", code, resp)
	}
}

// TestPolicyReadAllowsOpsToken 读路由允许只读运维令牌与策略令牌，版本为十进制数字。
func TestPolicyReadAllowsOpsToken(t *testing.T) {
	_, srv := newPolicyTestServer(t)
	url := srv.URL + "/api/v1/sites/site-a/policy-config?revision=3"
	for _, token := range []string{"token-ops", "token-policy"} {
		code, resp := doPolicyRequest(t, http.MethodGet, url, token, "")
		if code != http.StatusOK {
			t.Fatalf("令牌 %s 读策略应 200，实际 %d %s", token, code, resp)
		}
		if !strings.Contains(resp, `"policyRevision":3`) || !strings.Contains(resp, `"latestRevision":5`) {
			t.Errorf("读响应版本应为十进制数字: %s", resp)
		}
	}
	if code, _ := doPolicyRequest(t, http.MethodGet, url, "token-unknown", ""); code != http.StatusUnauthorized {
		t.Errorf("未登记令牌应 401，实际 %d", code)
	}
}

// TestPolicyRoutesDisabledWithoutTokens 未配置策略令牌时写入口整体不可用（503），
// 不得回退到只读运维令牌。
func TestPolicyRoutesDisabledWithoutTokens(t *testing.T) {
	handler := NewAdminHandler(Config{SiteID: "site-a",
		AdminTokens: map[string]string{"token-ops": "site-a"}}, nil, nil, nil,
		&fakePolicyAdmin{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	code, resp := doPolicyRequest(t, http.MethodPut,
		srv.URL+"/api/v1/sites/site-a/policy-configs/assignment", "token-ops",
		`{"operationId":"op-1","enabled":true}`)
	if code != http.StatusServiceUnavailable {
		t.Errorf("未配置策略令牌应 503，实际 %d %s", code, resp)
	}
	if strings.Contains(resp, `"policyRevision"`) {
		t.Errorf("不得回退到只读令牌写入: %s", resp)
	}
}

// TestLoadConfigPolicyTokens 验证 RCS_API_POLICY_ADMIN_TOKENS 解析独立于运维令牌。
func TestLoadConfigPolicyTokens(t *testing.T) {
	env := map[string]string{
		"RCS_SITE_ID":                 "site-a",
		"RCS_WMS_CLIENT_ID":           "wms-a",
		"RCS_CORE_ADDR":               "127.0.0.1:9000",
		"RCS_API_ADMIN_TOKENS":        "token-ops:site-a",
		"RCS_API_POLICY_ADMIN_TOKENS": "token-policy:site-a;token-other:site-b;bad-entry",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	if len(cfg.AdminTokens) != 1 || cfg.AdminTokens["token-ops"] != "site-a" {
		t.Errorf("只读运维令牌解析不符: %v", cfg.AdminTokens)
	}
	if len(cfg.PolicyAdminTokens) != 2 || cfg.PolicyAdminTokens["token-policy"] != "site-a" {
		t.Errorf("策略令牌解析不符: %v", cfg.PolicyAdminTokens)
	}
	if _, ok := cfg.PolicyAdminTokens["token-ops"]; ok {
		t.Error("策略令牌集合不得包含只读运维令牌")
	}
}
