package core

// 策略配置生产入口无数据库单测（20 提案 R1–R4）：入参归一化、校验顺序、幂等
// 请求哈希、审计作用域与 ErrorDetail 载体；不连接 PostgreSQL。

import (
	"context"
	"math"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core/policy/contract"
)

// TestPolicyNormalizeDefaults 验证默认值归一：interfaceVersion 空 → v1，
// fallback 版本空 → 1.0，参数 nil → 空 map。
func TestPolicyNormalizeDefaults(t *testing.T) {
	got, err := normalizePolicyInput(PolicyConfigInput{
		OperationID: "op-1", Kind: contract.KindAssignment, PolicyID: "batch.mincost",
		ImplementationVersion: "1.0", FallbackPolicyID: "baseline.greedy",
	})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if got.InterfaceVersion != "v1" {
		t.Errorf("interfaceVersion 应为 v1，实际 %q", got.InterfaceVersion)
	}
	if got.FallbackImplementationVersion != "1.0" {
		t.Errorf("fallback 版本应为 1.0，实际 %q", got.FallbackImplementationVersion)
	}
	if got.Parameters == nil {
		t.Error("参数应归一为空 map")
	}
	if got.PrincipalID == "" {
		t.Error("principalId 缺省应填充")
	}
}

// TestPolicyNormalizeRejects 验证入参拒绝：kind 白名单、operationId/domainId 字符集、
// expectedRevision 上限、remove 冲突、基线版本无来源。
func TestPolicyNormalizeRejects(t *testing.T) {
	maxPlus := uint64(math.MaxInt64) + 1
	cases := []struct {
		name string
		in   PolicyConfigInput
		code codes.Code
		why  string
	}{
		{"空 operationId", PolicyConfigInput{Kind: contract.KindAssignment,
			PolicyID: "p", ImplementationVersion: "1.0"}, codes.InvalidArgument, "operationId"},
		{"operationId 超长", PolicyConfigInput{OperationID: strings.Repeat("a", 129),
			Kind: contract.KindAssignment, PolicyID: "p", ImplementationVersion: "1.0"},
			codes.InvalidArgument, "operationId"},
		{"operationId 非法字符", PolicyConfigInput{OperationID: "op 1/2",
			Kind: contract.KindAssignment, PolicyID: "p", ImplementationVersion: "1.0"},
			codes.InvalidArgument, "operationId"},
		{"非法 kind", PolicyConfigInput{OperationID: "op-1", Kind: "bogus",
			PolicyID: "p", ImplementationVersion: "1.0"}, codes.InvalidArgument, "kind"},
		{"domainId 非法字符", PolicyConfigInput{OperationID: "op-1",
			Kind: contract.KindAssignment, DomainID: "dom a", PolicyID: "p",
			ImplementationVersion: "1.0"}, codes.InvalidArgument, "domainId"},
		{"expectedRevision 溢出", PolicyConfigInput{OperationID: "op-1",
			Kind: contract.KindAssignment, PolicyID: "p", ImplementationVersion: "1.0",
			ExpectedRevision: &maxPlus}, codes.InvalidArgument, "expectedRevision"},
		{"remove 携带策略字段", PolicyConfigInput{OperationID: "op-1",
			Kind: contract.KindAssignment, Remove: true, PolicyID: "p"},
			codes.InvalidArgument, "remove"},
		{"基线版本无基线", PolicyConfigInput{OperationID: "op-1",
			Kind: contract.KindAssignment, PolicyID: "p", ImplementationVersion: "1.0",
			FallbackImplementationVersion: "2.0"}, codes.InvalidArgument, "fallbackPolicyId"},
	}
	for _, c := range cases {
		_, err := normalizePolicyInput(c.in)
		if err == nil {
			t.Errorf("%s 应拒绝", c.name)
			continue
		}
		st, ok := status.FromError(err)
		if !ok || st.Code() != c.code {
			t.Errorf("%s 应返回 %v，实际 %v", c.name, c.code, err)
			continue
		}
		if !strings.Contains(st.Message(), c.why) {
			t.Errorf("%s 错误信息应包含 %q，实际 %q", c.name, c.why, st.Message())
		}
	}
}

// TestPolicyApplyValidatesBeforeDB 验证校验先于数据库访问：nil 连接的 Store 对非法
// 输入返回业务错误而不是 panic/连接错误。
func TestPolicyApplyValidatesBeforeDB(t *testing.T) {
	st := &Store{}
	_, err := st.ApplyPolicyConfig(context.Background(), "site-a", PolicyConfigInput{
		OperationID: "op-1", Kind: "bogus", PolicyID: "p", ImplementationVersion: "1.0",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("非法 kind 应返回 InvalidArgument，实际 %v", err)
	}
}

// TestPolicyRequestHashStable 验证规范请求哈希：键序无关、归一化等价请求同哈希，
// expectedRevision presence 与 remove 参与哈希。
func TestPolicyRequestHashStable(t *testing.T) {
	base := PolicyConfigInput{
		OperationID: "op-1", Kind: contract.KindAssignment, DomainID: "dom-a",
		PolicyID: "batch.mincost", ImplementationVersion: "1.0",
		Parameters: map[string]any{"b": 2.0, "a": 1.0}, Enabled: true,
	}
	first, err := normalizePolicyInput(base)
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	// 参数键序不同、显式写入归一默认值的请求应得到同一哈希。
	second, err := normalizePolicyInput(PolicyConfigInput{
		OperationID: "op-1", Kind: contract.KindAssignment, DomainID: "dom-a",
		PolicyID: "batch.mincost", ImplementationVersion: "1.0",
		InterfaceVersion: "v1", Parameters: map[string]any{"a": 1.0, "b": 2.0},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if policyRequestHash(first) != policyRequestHash(second) {
		t.Error("等价请求应得到同一请求哈希")
	}
	// expectedRevision 出现（含 0）与缺省必须区分。
	zero := uint64(0)
	withCas, err := normalizePolicyInput(PolicyConfigInput{
		OperationID: "op-1", Kind: contract.KindAssignment, DomainID: "dom-a",
		PolicyID: "batch.mincost", ImplementationVersion: "1.0",
		Parameters: map[string]any{"a": 1.0, "b": 2.0}, Enabled: true,
		ExpectedRevision: &zero,
	})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if policyRequestHash(first) == policyRequestHash(withCas) {
		t.Error("expectedRevision presence 应参与请求哈希")
	}
	// remove 参与哈希。
	remove, err := normalizePolicyInput(PolicyConfigInput{
		OperationID: "op-1", Kind: contract.KindAssignment, DomainID: "dom-a", Remove: true,
	})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if policyRequestHash(first) == policyRequestHash(remove) {
		t.Error("remove 应参与请求哈希")
	}
}

// TestPolicyScopeAndDigest 验证审计作用域、参数键与摘要：不落原始参数值。
func TestPolicyScopeAndDigest(t *testing.T) {
	if got := policyScope(contract.KindAssignment, ""); got != "assignment" {
		t.Errorf("站点默认作用域应为 assignment，实际 %q", got)
	}
	if got := policyScope(contract.KindTraffic, "dom-a"); got != "traffic:dom-a" {
		t.Errorf("域作用域应为 traffic:dom-a，实际 %q", got)
	}
	keys := policyParamKeys(map[string]any{"b": 1, "a": 2})
	if len(keys) != 2 || keys[0] != "a" || keys[1] != "b" {
		t.Errorf("参数键应排序输出，实际 %v", keys)
	}
	digest := policyParamsDigest(map[string]any{"secret": "token-abc"})
	if strings.Contains(digest, "token-abc") || !strings.HasPrefix(digest, "sha256:") {
		t.Errorf("参数摘要不得包含原始值: %q", digest)
	}
	if policyParamsDigest(nil) != "sha256:-" {
		t.Error("空参数摘要应为固定值")
	}
}

// TestPolicyErrorCarriesDetail 验证所有策略错误都携带 ErrorDetail（R3）。
func TestPolicyErrorCarriesDetail(t *testing.T) {
	err := policyError("req-1", codes.InvalidArgument, policyReasonInvalid, "kind 非法")
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.InvalidArgument {
		t.Fatalf("错误码不符: %v", err)
	}
	if !strings.HasPrefix(st.Message(), policyReasonInvalid) {
		t.Errorf("错误信息应以稳定原因码开头，实际 %q", st.Message())
	}
	if len(st.Details()) != 1 {
		t.Fatalf("应携带 1 条 ErrorDetail，实际 %d", len(st.Details()))
	}
	detail, ok := st.Details()[0].(interface {
		GetReason() string
		GetRequestId() string
	})
	if !ok || detail.GetReason() != policyReasonInvalid || detail.GetRequestId() != "req-1" {
		t.Errorf("ErrorDetail 内容不符: %v", st.Details()[0])
	}
	if reason := policyReasonOf(err); reason != policyReasonInvalid {
		t.Errorf("原因码提取应为 %q，实际 %q", policyReasonInvalid, reason)
	}
}
