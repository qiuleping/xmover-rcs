package platform

// 22 契约：预览 ReqTime 必须与回传工作者实际投递格式一致。

import (
	"strings"
	"testing"
	"time"
)

func TestFormatWMSReqTime(t *testing.T) {
	cases := []struct {
		name string
		in   time.Time
		want string
	}{
		{"纳秒截断到 7 位且无 Z", time.Date(2026, 12, 19, 10, 20, 30, 123456789, time.UTC),
			"2026-12-19T10:20:30.1234567"},
		{"整秒去小数", time.Date(2026, 12, 19, 10, 20, 30, 0, time.UTC),
			"2026-12-19T10:20:30"},
		{"带偏移转 UTC", time.Date(2026, 12, 19, 18, 20, 30, 0, time.FixedZone("CST", 8*3600)),
			"2026-12-19T10:20:30"},
	}
	for _, tc := range cases {
		got := FormatWMSReqTime(tc.in)
		if got != tc.want {
			t.Fatalf("%s: 期望 %q，实际 %q", tc.name, tc.want, got)
		}
		if strings.ContainsAny(got, "Zz+") {
			t.Fatalf("%s: ReqTime 不应带时区后缀: %q", tc.name, got)
		}
	}
}
