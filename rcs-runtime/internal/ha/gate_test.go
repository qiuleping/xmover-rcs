package ha

// D18 门禁文件与 boot_id 复核单测：覆盖 JSON/纯文本格式、未批准、boot_id 不符、
// 站点不符、授权到期与门禁代次不符（20 §4.3/§14.3）。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeGate 写入门禁文件（测试固定目录）。
func writeGate(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".approved"), []byte(content), 0o600); err != nil {
		t.Fatalf("写门禁文件失败: %v", err)
	}
}

// uint64Ptr 返回 uint64 指针（门禁代次参数）。
func uint64Ptr(v uint64) *uint64 { return &v }

// TestGateCheckJSON D18-HA-01：JSON 门禁按站点、boot_id 与代次复核。
func TestGateCheckJSON(t *testing.T) {
	dir := t.TempDir()
	writeGate(t, dir, GateIngress,
		`{"siteId":"site-a","bootId":"boot-a","dispatchEpoch":3,"operator":"ops-1","ticket":"CHG-1"}`)
	checker := NewChecker(dir)
	checker.SetBootIDFunc(func() (string, error) { return "boot-a", nil })

	reading, err := checker.Check(GateIngress, "site-a", uint64Ptr(3))
	if err != nil {
		t.Fatalf("门禁应通过: %v", err)
	}
	if !reading.Approved || reading.Epoch == nil || *reading.Epoch != 3 {
		t.Fatalf("门禁读取结果不符: %+v", reading)
	}
	if reading.Actor != "ops-1" || reading.Ticket != "CHG-1" {
		t.Fatalf("门禁审批信息应可读: %+v", reading)
	}
	if epoch := checker.EpochOf(GateIngress); epoch == nil || *epoch != 3 {
		t.Fatalf("EpochOf 应返回 3，实际 %v", epoch)
	}

	// 代次不符：拒绝并给出稳定业务码。
	if _, err := checker.Check(GateIngress, "site-a", uint64Ptr(4)); err == nil {
		t.Fatal("门禁代次不符应拒绝")
	} else if code := denialCode(t, err); code != CodeGateEpochMismatch {
		t.Fatalf("代次不符码应为 %s，实际 %s", CodeGateEpochMismatch, code)
	}

	// 站点不符：拒绝（防止别站门禁被复用）。
	if _, err := checker.Check(GateIngress, "site-b", uint64Ptr(3)); err == nil {
		t.Fatal("门禁站点不符应拒绝")
	} else if code := denialCode(t, err); code != CodeGateSiteMismatch {
		t.Fatalf("站点不符码应为 %s，实际 %s", CodeGateSiteMismatch, code)
	}

	// boot_id 不符：旧主复电后不得继续写入。
	checker.SetBootIDFunc(func() (string, error) { return "boot-b", nil })
	if _, err := checker.Check(GateIngress, "site-a", uint64Ptr(3)); err == nil {
		t.Fatal("boot_id 不符应拒绝")
	} else if code := denialCode(t, err); code != CodeGateBootMismatch {
		t.Fatalf("boot 不符码应为 %s，实际 %s", CodeGateBootMismatch, code)
	}
}

// TestGatePlainTextAndMissing D18-HA-02：纯文本门禁、文件缺失与授权到期。
func TestGatePlainTextAndMissing(t *testing.T) {
	dir := t.TempDir()
	checker := NewChecker(dir)
	checker.SetBootIDFunc(func() (string, error) { return "boot-a", nil })

	if _, err := checker.Check(GateDispatch, "site-a", nil); err == nil {
		t.Fatal("缺失门禁应拒绝")
	} else if code := denialCode(t, err); code != CodeGateDenied {
		t.Fatalf("缺失门禁码应为 %s，实际 %s", CodeGateDenied, code)
	}
	if epoch := checker.EpochOf(GateDispatch); epoch != nil {
		t.Fatalf("缺失门禁不应返回代次: %v", *epoch)
	}

	writeGate(t, dir, GateDispatch, "boot-a\n")
	reading, err := checker.Check(GateDispatch, "site-a", uint64Ptr(1))
	if err != nil {
		t.Fatalf("纯文本门禁应通过: %v", err)
	}
	if reading.Epoch != nil {
		t.Fatal("纯文本门禁不应声明代次")
	}

	writeGate(t, dir, GateDispatch, `{"approved":false,"bootId":"boot-a"}`)
	if _, err := checker.Check(GateDispatch, "site-a", nil); err == nil {
		t.Fatal("显式未批准应拒绝")
	}

	expired := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	writeGate(t, dir, GateDispatch,
		`{"bootId":"boot-a","expiresAt":"`+expired+`"}`)
	if _, err := checker.Check(GateDispatch, "site-a", nil); err == nil {
		t.Fatal("已到期门禁应拒绝")
	} else if code := denialCode(t, err); code != CodeGateExpired {
		t.Fatalf("到期码应为 %s，实际 %s", CodeGateExpired, code)
	}
}

// TestGateReadErrorNotApproved D18-HA-04：空文件与非法 JSON 读失败时不得同时报告已批准。
// 架构探针复现过“已批准 + error”组合，会让只读状态查询把坏门禁显示成可用门禁。
func TestGateReadErrorNotApproved(t *testing.T) {
	dir := t.TempDir()
	checker := NewChecker(dir)
	cases := []struct {
		name    string
		content string
	}{
		{"空文件", "  \n"},
		{"非法 JSON", `{"siteId":"site-a",`},
	}
	for _, tc := range cases {
		writeGate(t, dir, GateIngress, tc.content)
		reading := checker.Read(GateIngress)
		if reading.Err == nil {
			t.Fatalf("%s 应返回读取错误: %+v", tc.name, reading)
		}
		if reading.Approved {
			t.Fatalf("%s 读取失败时 Approved 必须为 false: %+v", tc.name, reading)
		}
		if reading.Name != GateIngress {
			t.Fatalf("%s 应保留门禁名 %s: %+v", tc.name, GateIngress, reading)
		}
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
