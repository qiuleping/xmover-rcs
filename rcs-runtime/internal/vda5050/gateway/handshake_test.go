package gateway

// 结束握手夹具用例（VG-06/VG-13 相关断言）：finishResponse 只做形状解析与
// 候选证据，target 语义未签收时不得单独推进业务或释放资源。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParseFinishResponseHandshakeEvidence 解析 XQE201CE 夹具并校验证据边界。
func TestParseFinishResponseHandshakeEvidence(t *testing.T) {
	payload, err := os.ReadFile(filepath.Join(fixtureDir(t), "xmover-xqe201ce-finish-response.json"))
	if err != nil {
		t.Fatalf("读取夹具失败: %v", err)
	}
	vehicle := defaultVehicle(t, "XQE201CE")
	device := testDevice(t, "LAB", "DEV-CE", "LAB-XQE201CE-01", "XQE", "EP",
		mustProtocol(t, profileEPSerialNum), vehicle)

	fr, err := ParseFinishResponse(payload, device)
	if err != nil {
		t.Fatalf("解析 finishResponse 失败: %v", err)
	}
	if fr.ActionID != "CE-FINISH-1" || fr.OrderID != "XQE201CE-ORDER-1" ||
		fr.TaskID != "XQE201CE-TASK-1" {
		t.Errorf("握手目标映射错误: %+v", fr)
	}
	if fr.SemanticsConfirmed {
		t.Errorf("target 语义尚未签收，不应标记为已确认")
	}
	if len(fr.Warnings) == 0 ||
		!strings.Contains(strings.Join(fr.Warnings, ","), "SEMANTICS_UNCONFIRMED") {
		t.Errorf("缺少语义未签收告警: %+v", fr.Warnings)
	}
	ev := fr.Evidence(vehicle)
	if !ev.Handshake {
		t.Errorf("车型登记了结束握手，应识别为握手证据: %+v", ev)
	}
	if ev.UsableAsSoleEvidence {
		t.Errorf("finishResponse 不得作为任务完成/资源释放的唯一证据: %+v", ev)
	}
	if ev.OrderID != "XQE201CE-ORDER-1" || ev.Reason == "" {
		t.Errorf("握手证据关联/原因缺失: %+v", ev)
	}

	// 负例：target 不是字符串数组时拒绝（VG-12 形状错误）。
	bad := []byte(`{"headerId":1,"version":"2.0.0","serialNum":"LAB-XQE201CE-01",` +
		`"actions":[{"actionType":"finishResponse","actionId":"X","actionParameters":[{"key":"target","value":"ORDER"}]}]}`)
	if _, err := ParseFinishResponse(bad, device); err == nil {
		t.Errorf("非数组 target 应拒绝")
	}
}
