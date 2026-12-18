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

// TestIssuePersistenceRoundTrip 验证 activations.issues 的编码/还原（无数据库）：
// 业务字段、严重级别与对象定位完整保留，空列表写为 [] 且可还原为空。
func TestIssuePersistenceRoundTrip(t *testing.T) {
	in := []*rcsv1.Issue{
		{
			Code: "WAITING_DRAIN", Subject: "D1", ObjectId: "D1",
			Severity: rcsv1.Issue_SEVERITY_WARNING, Message: "调度域 D1 待排空",
		},
		{
			Code: "DRAIN_TASK_ACTIVE", Subject: "T-1", ObjectId: "T-1",
			Severity: rcsv1.Issue_SEVERITY_BLOCKING, DocumentId: "map-1",
			FieldPath: "edges[0]", Message: "任务 T-1 仍在途",
		},
	}
	got := decodeIssues(issueJSON(in))
	if len(got) != len(in) {
		t.Fatalf("Issue 数量=%d，期望 %d", len(got), len(in))
	}
	for i := range in {
		if got[i].GetCode() != in[i].GetCode() ||
			got[i].GetSubject() != in[i].GetSubject() ||
			got[i].GetObjectId() != in[i].GetObjectId() ||
			got[i].GetSeverity() != in[i].GetSeverity() ||
			got[i].GetDocumentId() != in[i].GetDocumentId() ||
			got[i].GetFieldPath() != in[i].GetFieldPath() ||
			got[i].GetMessage() != in[i].GetMessage() {
			t.Errorf("第 %d 条 Issue 还原不一致: got %+v want %+v", i, got[i], in[i])
		}
	}
	if empty := decodeIssues(issueJSON(nil)); len(empty) != 0 {
		t.Errorf("空列表应还原为空，got %+v", empty)
	}
	if raw := string(issueJSON(nil)); strings.TrimSpace(raw) != "[]" {
		t.Errorf("空列表应编码为 []，got %q", raw)
	}
}
