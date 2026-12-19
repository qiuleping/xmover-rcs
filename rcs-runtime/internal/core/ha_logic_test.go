package core

// D18 站点代次与降级授权纯逻辑单测：WAL 时间线解析、授权有效期/代次/时间线判定、
// 范围集合比较（不需要数据库）。

import (
	"testing"
	"time"

	"rcs.local/runtime/internal/ha"
)

// TestTimelineFromWALName D18-HA-10：从 WAL 文件名前 8 位解析时间线号。
func TestTimelineFromWALName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want uint64
	}{
		{"初始时间线", "000000010000000000000001", 1},
		{"晋升后时间线", "0000000A0000000000000002", 10},
		{"非法短名", "0001", 0},
		{"非法十六进制", "zzzzzzzz0000000000000001", 0},
	}
	for _, c := range cases {
		if got := timelineFromWALName(c.in); got != c.want {
			t.Fatalf("%s: 期望 %d，实际 %d", c.name, c.want, got)
		}
	}
}

// TestDegradedGrantValidAt D18-HA-11：授权按有效期、站点代次与时间线判定。
func TestDegradedGrantValidAt(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	grant := &DegradedGrant{
		GrantID: "grant-1", SiteID: "S1",
		Scope:      ha.DegradedScope{InFlightOnly: true},
		TimelineID: 2, SiteEpoch: 3, ProtectionLevel: "DEGRADED",
		GrantedAt: now.Add(-time.Minute), ExpiresAt: now.Add(10 * time.Minute),
		State: degradedStateActive,
	}
	if ok, reason := grant.ValidAt(now, 3, 2); !ok {
		t.Fatalf("有效授权应通过，原因 %s", reason)
	}
	if ok, reason := grant.ValidAt(now, 4, 2); ok || reason != "epoch-mismatch" {
		t.Fatalf("代次不符应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	if ok, reason := grant.ValidAt(now, 3, 9); ok || reason != "timeline-mismatch" {
		t.Fatalf("时间线不符应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	expired := *grant
	expired.ExpiresAt = now.Add(-time.Second)
	if ok, reason := expired.ValidAt(now, 3, 2); ok || reason != "expired" {
		t.Fatalf("过期授权应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	revoked := *grant
	revoked.State = degradedStateRevoked
	if ok, reason := revoked.ValidAt(now, 3, 2); ok || reason != "state:revoked" {
		t.Fatalf("撤销授权应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	if ok, reason := (*DegradedGrant)(nil).ValidAt(now, 3, 2); ok || reason != "none" {
		t.Fatalf("无授权应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
}

// TestSameStringSet D18-HA-12：降级授权审批人/范围比较与顺序无关。
func TestSameStringSet(t *testing.T) {
	if !sameStringSet([]string{"ops-lead", "site-owner"}, []string{"site-owner", "ops-lead"}) {
		t.Fatal("同集合应判等")
	}
	if sameStringSet([]string{"ops-lead"}, []string{"ops-lead", "site-owner"}) {
		t.Fatal("不同集合不应判等")
	}
	if sameStringSet([]string{"ops-lead", "site-owner"}, []string{"ops-lead", "safety"}) {
		t.Fatal("元素不同不应判等")
	}
}

// TestSameScope D18-HA-13：降级范围（域/设施组/区域/动作/在途）整体比较。
func TestSameScope(t *testing.T) {
	a := ha.DegradedScope{
		Domains: []string{"D1", "D2"}, InFlightOnly: true,
		AllowedActions: []string{"dispatch", "outbox"},
	}
	b := ha.DegradedScope{
		Domains: []string{"D2", "D1"}, InFlightOnly: true,
		AllowedActions: []string{"outbox", "dispatch"},
	}
	if !sameScope(a, b) {
		t.Fatal("同范围（顺序不同）应判等")
	}
	b.InFlightOnly = false
	if sameScope(a, b) {
		t.Fatal("在途标志不同不应判等")
	}
}
