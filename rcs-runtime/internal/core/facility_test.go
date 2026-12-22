package core

// D13/D14 设施联动闭环的开关与判定单元用例（不需要数据库）：
// 容量互斥灰度取值、零值默认、可诊断原因文本、未登记联锁动作。

import (
	"context"
	"strings"
	"testing"
)

// TestParseCapacityMutexMode 灰度取值：空值默认 observe；off/observe 可用；
// enforce 明确拒绝（本版没有边级共享资源绑定，放行 enforce 会让运维误判）。
func TestParseCapacityMutexMode(t *testing.T) {
	cases := []struct {
		raw     string
		want    CapacityMutexMode
		wantErr bool
	}{
		{"", CapacityMutexObserve, false},
		{"observe", CapacityMutexObserve, false},
		{" OBSERVE ", CapacityMutexObserve, false},
		{"off", CapacityMutexOff, false},
		{"enforce", "", true},
		{"bogus", "", true},
	}
	for _, c := range cases {
		got, err := ParseCapacityMutexMode(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("RCS_CAPACITY_MUTEX_MODE=%q 应被拒绝", c.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("RCS_CAPACITY_MUTEX_MODE=%q 解析失败: %v", c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("RCS_CAPACITY_MUTEX_MODE=%q 解析为 %q，期望 %q", c.raw, got, c.want)
		}
	}
}

// TestCapacityMutexModeZeroValueObserve 零值 Store 按 observe 处理（未配置即观测）。
func TestCapacityMutexModeZeroValueObserve(t *testing.T) {
	if got := (&Store{}).CapacityMutexMode(); got != CapacityMutexObserve {
		t.Fatalf("零值容量互斥模式应为 observe，实际 %q", got)
	}
}

// TestFacilityCapacityErrorText 争用原因必须可诊断：资源、容量、持有者与灰度模式齐全。
func TestFacilityCapacityErrorText(t *testing.T) {
	err := (&FacilityCapacityError{
		ResourceID: "lift-1", Capacity: 1, Used: 1,
		Holder: Holder{TaskID: "T-1", ReservationID: "res-1", HandoffID: "HO-1"},
		Mode:   CapacityMutexObserve,
	}).Error()
	for _, want := range []string{"CAPACITY_CONFLICT", "lift-1", "capacityMutexMode=observe", "HO-1", "res-1"} {
		if !strings.Contains(err, want) {
			t.Errorf("争用原因缺少 %q: %s", want, err)
		}
	}
}

// TestEvaluateFacilityInterlockUnknownAction 未登记联锁动作返回稳定判定码，
// 且不因缺资源 ID 触发数据库访问。
func TestEvaluateFacilityInterlockUnknownAction(t *testing.T) {
	v, err := (&Store{}).EvaluateFacilityInterlock(context.Background(), FacilityInterlockInput{
		SiteID: "site-a", Action: "bogus_action",
	})
	if err != nil {
		t.Fatalf("未登记动作不应返回错误: %v", err)
	}
	if v.Allowed || v.Code != FacilityActionUnknown {
		t.Fatalf("未登记动作应拒绝并给出 %s，实际 %+v", FacilityActionUnknown, v)
	}
}
