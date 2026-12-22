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
			"leaseToken":"secret","deviceTokenRef":"raw-ref","state":"TASK_READY",
			"reason":{"code":"OK","message":"ok","unknownDeep":{"secret":"x"}},
			"unknownNested":{"password":"p"},
			"blockedByTaskIds":["T-1",{"unknownArray":true}]},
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
	for _, forbidden := range []string{"leaseToken", "password", "secret", "raw-ref",
		"unknownNested", "unknownDeep", "unknownArray", "payload"} {
		if strings.Contains(outer, forbidden) {
			t.Fatalf("输出不应包含 %q: %s", forbidden, outer)
		}
	}
	for _, required := range []string{`"code":"OK"`, `"message":"ok"`, `"blockedByTaskIds":["T-1"]`} {
		if !strings.Contains(outer, required) {
			t.Fatalf("白名单不应漏掉契约字段 %q: %s", required, outer)
		}
	}
	want := []string{"carrierNo", "carrierNos", "deviceTokenRef", "leaseToken"}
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

// TestWhitelistRecordDropsUnknown 覆盖交接/命令/回传导出记录的递归白名单：
// 已知字段保留，未知嵌套字段与数组内未知对象丢弃。
func TestWhitelistRecordDropsUnknown(t *testing.T) {
	handover := map[string]any{
		"handoverId": "ho-1", "taskId": "T-1", "outcome": "CONFIRMED",
		"reason": "ok", "unknownNested": map[string]any{"deepUnknown": 1},
	}
	got := whitelistRecord(handover, handoverExportSchema)
	if len(got) != 4 || got["handoverId"] != "ho-1" || got["outcome"] != "CONFIRMED" {
		t.Fatalf("交接白名单应保留契约字段并丢弃未知字段: %+v", got)
	}

	command := map[string]any{
		"commandId": "cmd-1", "orderId": "O-1", "orderUpdateId": 2,
		"unknownNested": map[string]any{"a": 1},
	}
	got = whitelistRecord(command, commandExportSchema)
	if len(got) != 3 || got["commandId"] != "cmd-1" {
		t.Fatalf("命令白名单应保留契约字段并丢弃未知字段: %+v", got)
	}

	callback := map[string]any{
		"eventId": "evt-1", "payload": map[string]any{
			"taskId": "T-1",
			"statusChanged": map[string]any{
				"taskId":           "T-1",
				"state":            "TASK_READY",
				"blockedByTaskIds": []any{"T-2", map[string]any{"unknownArray": true}},
				"unknownNested":    map[string]any{"deepUnknown": 1},
			},
		},
	}
	got = whitelistRecord(callback, callbackExportSchema)
	payload, _ := got["payload"].(map[string]any)
	status, _ := payload["statusChanged"].(map[string]any)
	if _, ok := status["unknownNested"]; ok {
		t.Fatalf("深层未知字段应丢弃: %+v", status)
	}
	blocked, _ := status["blockedByTaskIds"].([]any)
	if len(blocked) != 1 || blocked[0] != "T-2" {
		t.Fatalf("数组内未知对象应丢弃: %+v", blocked)
	}
}

// TestFacilityKindOf 校验设施 kind 只读投影：三种电梯/提升机前缀映射到正确类别，
// 未知前缀回落 RESOURCE，充电桩主数据优先。
func TestFacilityKindOf(t *testing.T) {
	cases := []struct {
		name       string
		chargerID  string
		actionType string
		want       string
	}{
		{name: "lift 归到 ELEVATOR", actionType: "lift.request_floor", want: "ELEVATOR"},
		{name: "elevator 归到 ELEVATOR", actionType: "elevator.request_floor", want: "ELEVATOR"},
		{name: "cargoLift 归到 CARGO_LIFT", actionType: "cargoLift.request_dropoff", want: "CARGO_LIFT"},
		{name: "门归到 GATE", actionType: "gate.open", want: "GATE"},
		{name: "未知前缀不误判", actionType: "unknown.do", want: "RESOURCE"},
		{name: "无动作回落 RESOURCE", actionType: "", want: "RESOURCE"},
		{name: "充电桩主数据优先", chargerID: "charger-1", actionType: "lift.request_floor", want: "CHARGER"},
	}
	for _, c := range cases {
		if got := facilityKindOf(c.chargerID, c.actionType); got != c.want {
			t.Fatalf("%s: facilityKindOf(%q,%q)=%q，期望 %q",
				c.name, c.chargerID, c.actionType, got, c.want)
		}
	}
}
