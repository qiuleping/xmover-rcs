package api

// 地图编辑管理路由的解析单元测试：导入格式与发布状态只接受已知取值，
// 非法输入按 INVALID_ARGUMENT 拒绝（§5 错误映射：非法参数 400）。

import (
	"testing"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestParseImportFormat 验证导入格式接受枚举名（含/不含前缀）与数字，拒绝空值与未知值。
func TestParseImportFormat(t *testing.T) {
	cases := []struct {
		raw  string
		want rcsv1.ImportFormat
	}{
		{"SIMULATOR_GEOMETRY", rcsv1.ImportFormat_IMPORT_FORMAT_SIMULATOR_GEOMETRY},
		{"IMPORT_FORMAT_MAP_EDITOR_EXPORT", rcsv1.ImportFormat_IMPORT_FORMAT_MAP_EDITOR_EXPORT},
		{"rcs_map_package", rcsv1.ImportFormat_IMPORT_FORMAT_RCS_MAP_PACKAGE},
		{"4", rcsv1.ImportFormat_IMPORT_FORMAT_WAREHOUSE_LAYOUT_RESULT},
	}
	for _, c := range cases {
		got, err := parseImportFormat(c.raw)
		if err != nil || got != c.want {
			t.Errorf("导入格式 %q 解析为 %v（%v），期望 %v", c.raw, got, err, c.want)
		}
	}
	for _, raw := range []string{"", "UNSPECIFIED", "IMPORT_FORMAT_UNSPECIFIED", "0", "NOT_A_FORMAT"} {
		if _, err := parseImportFormat(raw); err == nil {
			t.Errorf("导入格式 %q 应被拒绝", raw)
		}
	}
}

// TestParseReleaseState 验证发布状态过滤接受枚举名与数字，拒绝未知取值。
func TestParseReleaseState(t *testing.T) {
	for raw, want := range map[string]rcsv1.ReleaseView_State{
		"active":              rcsv1.ReleaseView_ACTIVE,
		"STATE_WAITING_DRAIN": rcsv1.ReleaseView_WAITING_DRAIN,
		"6":                   rcsv1.ReleaseView_SUPERSEDED,
	} {
		got, err := parseReleaseState(raw)
		if err != nil || got != want {
			t.Errorf("发布状态 %q 解析为 %v（%v），期望 %v", raw, got, err, want)
		}
	}
	if _, err := parseReleaseState("UNKNOWN_STATE"); err == nil {
		t.Error("未知发布状态应被拒绝")
	}
}
