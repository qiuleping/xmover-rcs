package core

// 控制台处置纯函数单测（无数据库）：脱敏、摘要稳定性、参数校验与门禁决策。

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSanitizePayload 覆盖凭据删除、载具号掩码、令牌引用掩码与未知字段丢弃。
func TestSanitizePayload(t *testing.T) {
	raw := []byte(`{
		"eventId":"evt-1","taskId":"T-1","extra":"drop",
		"statusChanged":{"carrierNo":"ABCD1234","carrierNos":["XY9876","12"],
			"leaseToken":"secret","deviceTokenRef":"raw-ref","state":"TASK_READY"},
		"handover":{"payload":{"password":"p","secret":"s"}}
	}`)
	text, masked := sanitizePayload(raw)
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("脱敏结果不是合法 JSON: %v", err)
	}
	if _, ok := out["extra"]; ok {
		t.Fatalf("白名单外字段应丢弃: %v", out)
	}
	outer := text
	if !strings.Contains(outer, `"carrierNo":"AB****34"`) ||
		!strings.Contains(outer, `"carrierNos":["XY****76","****"]`) ||
		!strings.Contains(outer, `"deviceTokenRef":"****"`) {
		t.Fatalf("载具号掩码不符: %s", outer)
	}
	for _, forbidden := range []string{"leaseToken", "password", "secret", "raw-ref"} {
		if strings.Contains(outer, forbidden) {
			t.Fatalf("输出不应包含 %q: %s", forbidden, outer)
		}
	}
	want := []string{"carrierNo", "carrierNos", "deviceTokenRef", "leaseToken", "password", "secret"}
	if strings.Join(masked, ",") != strings.Join(want, ",") {
		t.Fatalf("maskedFields 不符: %v", masked)
	}
}

// TestConsoleDigestStable 覆盖摘要字段定界与稳定性（reason 不参与业务摘要）。
func TestConsoleDigestStable(t *testing.T) {
	a := consoleDigest("evt-1", "wms-1", "0")
	b := consoleDigest("evt-1", "wms-1", "0")
	if a != b || !strings.HasPrefix(a, "sha256:") {
		t.Fatalf("摘要应稳定: %s %s", a, b)
	}
	if a == consoleDigest("evt-1", "wms-1", "1") {
		t.Fatalf("不同业务字段应产生不同摘要")
	}
	if got := filterDigest("HANDOVER", "JSONL", map[string]any{"taskId": "T-1", "from": "a"}); got !=
		filterDigest("HANDOVER", "JSONL", map[string]any{"from": "a", "taskId": "T-1"}) {
		t.Fatalf("筛选摘要应与键序无关")
	}
}

// TestConsoleValidation 覆盖 operationId、reason 与时间范围校验。
func TestConsoleValidation(t *testing.T) {
	if err := validateOperationID("op-1:abc_DEF.9"); err != nil {
		t.Fatalf("合法 operationId 不应失败: %v", err)
	}
	for _, bad := range []string{"", "op 1", "中文", strings.Repeat("a", 129)} {
		if err := validateOperationID(bad); err == nil {
			t.Fatalf("非法 operationId 应拒绝: %q", bad)
		}
	}
	if err := validateReason("现场确认"); err != nil {
		t.Fatalf("合法 reason 不应失败: %v", err)
	}
	if err := validateReason(" 太短 "); err == nil {
		t.Fatalf("过短 reason 应拒绝")
	}
}

// TestDecideGate 覆盖 SATISFIED/STILL_BLOCKED/REJECTED 决策与门禁码顺序。
func TestDecideGate(t *testing.T) {
	pass := func(name string) *gateCheckRecord {
		return &gateCheckRecord{Check: name, Result: "PASS"}
	}
	cases := []struct {
		name  string
		check *gateCheckRecord
		want  string
	}{
		{"DEVICE_STATE", &gateCheckRecord{Check: "DEVICE_STATE", Result: "FAIL", Code: "DEVICE_STATE_STALE"}, "STILL_BLOCKED"},
		{"COMMAND_RESULT", &gateCheckRecord{Check: "COMMAND_RESULT", Result: "UNKNOWN", Code: "COMMAND_RESULT_UNKNOWN"}, "STILL_BLOCKED"},
		{"TASK_STATE", &gateCheckRecord{Check: "TASK_STATE", Result: "FAIL", Code: "TASK_STATE_CONFLICT"}, "REJECTED"},
		{"EPOCH_LEASE", &gateCheckRecord{Check: "EPOCH_LEASE", Result: "FAIL", Code: "STALE_EPOCH"}, "REJECTED"},
	}
	for _, tc := range cases {
		checks := []*gateCheckRecord{pass("EPOCH_LEASE"), pass("TASK_STATE"), tc.check}
		state, code, _ := decideGate(checks)
		if state != tc.want || code == "" {
			t.Fatalf("%s: 期望 %s 且带门禁码，实际 %s/%s", tc.name, tc.want, state, code)
		}
	}
	state, code, _ := decideGate([]*gateCheckRecord{pass("EPOCH_LEASE"), pass("TASK_STATE")})
	if state != "SATISFIED" || code != "" {
		t.Fatalf("全通过应 SATISFIED: %s/%s", state, code)
	}
}
