package core

import (
	"strings"
	"testing"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestCheckManifestFormat A1 格式判定单测（无数据库）：支持集 {"", "v1", "v2"}，
// 空值按 v1 放行并记 Issue，支持集外格式拒绝。
func TestCheckManifestFormat(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantFormat string
		wantReject string
		wantIssue  string
	}{
		{name: "空值按 v1 放行", raw: "", wantFormat: manifestFormatV1,
			wantIssue: "MANIFEST_FORMAT_ASSUMED_V1"},
		{name: "空白按 v1 放行", raw: "  ", wantFormat: manifestFormatV1,
			wantIssue: "MANIFEST_FORMAT_ASSUMED_V1"},
		{name: "v1", raw: "v1", wantFormat: manifestFormatV1},
		{name: "v2", raw: "v2", wantFormat: manifestFormatV2},
		{name: "不支持", raw: "v3", wantReject: "UNSUPPORTED_MANIFEST_FORMAT"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := checkManifestFormat(c.raw)
			if got.format != c.wantFormat {
				t.Errorf("format=%q，期望 %q", got.format, c.wantFormat)
			}
			if c.wantReject == "" {
				if got.reject != nil {
					t.Errorf("不应拒绝，got %+v", got.reject)
				}
			} else if got.reject == nil || got.reject.GetCode() != c.wantReject {
				t.Errorf("拒绝码错误，期望 %q，got %+v", c.wantReject, got.reject)
			}
			if c.wantIssue == "" {
				if got.issue != nil {
					t.Errorf("不应产生 Issue，got %+v", got.issue)
				}
			} else if got.issue == nil || got.issue.GetCode() != c.wantIssue {
				t.Errorf("Issue 码错误，期望 %q，got %+v", c.wantIssue, got.issue)
			}
			if got.reject != nil && got.reject.GetSeverity() != rcsv1.Issue_SEVERITY_BLOCKING {
				t.Errorf("拒绝 Issue 应为 BLOCKING，got %v", got.reject.GetSeverity())
			}
			if got.issue != nil && strings.TrimSpace(got.issue.GetMessage()) == "" {
				t.Errorf("Issue 应带可读说明")
			}
		})
	}
}
