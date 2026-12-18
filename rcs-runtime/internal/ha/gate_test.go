package ha

// D18 门禁文件与 boot_id 复核单测：覆盖 JSON/纯文本格式、未批准、boot_id 不符、
// 门禁代次不符与代次读取。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// writeGate 写入门禁文件（测试固定目录）。
func writeGate(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".approved"), []byte(content), 0o600); err != nil {
		t.Fatalf("写门禁文件失败: %v", err)
	}
}

// TestGateCheckJSON D18-HA-01：JSON 门禁按 boot_id 与代次复核。
func TestGateCheckJSON(t *testing.T) {
	dir := t.TempDir()
	writeGate(t, dir, GateIngress,
		`{"bootId":"boot-a","dispatchEpoch":3,"reason":"接管批准"}`)
	checker := NewChecker(dir)
	checker.SetBootIDFunc(func() (string, error) { return "boot-a", nil })

	reading, err := checker.Check(GateIngress, 3)
	if err != nil {
		t.Fatalf("门禁应通过: %v", err)
	}
	if !reading.Approved || reading.Epoch == nil || *reading.Epoch != 3 {
		t.Fatalf("门禁读取结果不符: %+v", reading)
	}
	if epoch := checker.EpochOf(GateIngress); epoch == nil || *epoch != 3 {
		t.Fatalf("EpochOf 应返回 3，实际 %v", epoch)
	}

	// 代次不符：拒绝并给出稳定业务码。
	if _, err := checker.Check(GateIngress, 4); err == nil {
		t.Fatal("门禁代次不符应拒绝")
	} else if code := denialCode(t, err); code != CodeGateEpochMismatch {
		t.Fatalf("代次不符码应为 %s，实际 %s", CodeGateEpochMismatch, code)
	}

	// boot_id 不符：旧主复电后不得继续写入。
	checker.SetBootIDFunc(func() (string, error) { return "boot-b", nil })
	if _, err := checker.Check(GateIngress, 3); err == nil {
		t.Fatal("boot_id 不符应拒绝")
	} else if code := denialCode(t, err); code != CodeGateBootMismatch {
		t.Fatalf("boot 不符码应为 %s，实际 %s", CodeGateBootMismatch, code)
	}
}

// TestGatePlainTextAndMissing D18-HA-02：纯文本门禁与文件缺失按未批准处理。
func TestGatePlainTextAndMissing(t *testing.T) {
	dir := t.TempDir()
	checker := NewChecker(dir)
	checker.SetBootIDFunc(func() (string, error) { return "boot-a", nil })

	if _, err := checker.Check(GateDispatch, 0); err == nil {
		t.Fatal("缺失门禁应拒绝")
	} else if code := denialCode(t, err); code != CodeGateDenied {
		t.Fatalf("缺失门禁码应为 %s，实际 %s", CodeGateDenied, code)
	}
	if epoch := checker.EpochOf(GateDispatch); epoch != nil {
		t.Fatalf("缺失门禁不应返回代次: %v", *epoch)
	}

	writeGate(t, dir, GateDispatch, "boot-a\n")
	reading, err := checker.Check(GateDispatch, 1)
	if err != nil {
		t.Fatalf("纯文本门禁应通过: %v", err)
	}
	if reading.Epoch != nil {
		t.Fatal("纯文本门禁不应声明代次")
	}

	writeGate(t, dir, GateDispatch, `{"approved":false,"bootId":"boot-a"}`)
	if _, err := checker.Check(GateDispatch, 0); err == nil {
		t.Fatal("显式未批准应拒绝")
	}
}

// TestCurrentBootIDEnv D18-HA-03：环境变量优先于内核 boot_id。
func TestCurrentBootIDEnv(t *testing.T) {
	t.Setenv(BootIDEnv, "boot-env")
	got, err := CurrentBootID()
	if err != nil {
		t.Fatalf("读取 boot_id 失败: %v", err)
	}
	if got != "boot-env" {
		t.Fatalf("boot_id 应为 boot-env，实际 %s", got)
	}
}

// denialCode 提取门禁拒绝业务码。
func denialCode(t *testing.T, err error) string {
	t.Helper()
	var denial *Denial
	if !errors.As(err, &denial) {
		t.Fatalf("错误类型应为 *Denial: %v", err)
	}
	return denial.Code
}
