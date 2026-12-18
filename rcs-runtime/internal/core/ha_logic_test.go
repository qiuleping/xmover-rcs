package core

// D18 站点代次与降级授权纯逻辑单测：WAL 时间线解析、授权有效期/代次/时间线判定、
// 范围集合比较（不需要数据库）。

import (
	"testing"
	"time"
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

// TestDegradedAuthorizationValidAt D18-HA-11：授权按有效期、代次与时间线判定。
func TestDegradedAuthorizationValidAt(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	auth := &DegradedAuthorization{
		AuthorizationID: "auth-1", SiteID: "S1", Scope: []string{"ingress"},
		TimelineID: 2, DispatchEpoch: 3, ProtectionLevel: "DEGRADED",
		GrantedAt: now.Add(-time.Minute), ExpiresAt: now.Add(10 * time.Minute),
		State: degradedStateActive,
	}
	if ok, reason := auth.ValidAt(now, 3, 2); !ok {
		t.Fatalf("有效授权应通过，原因 %s", reason)
	}
	if ok, reason := auth.ValidAt(now, 4, 2); ok || reason != "epoch-mismatch" {
		t.Fatalf("代次不符应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	if ok, reason := auth.ValidAt(now, 3, 9); ok || reason != "timeline-mismatch" {
		t.Fatalf("时间线不符应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	expired := *auth
	expired.ExpiresAt = now.Add(-time.Second)
	if ok, reason := expired.ValidAt(now, 3, 2); ok || reason != "expired" {
		t.Fatalf("过期授权应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	revoked := *auth
	revoked.State = degradedStateRevoked
	if ok, reason := revoked.ValidAt(now, 3, 2); ok || reason != "state:revoked" {
		t.Fatalf("撤销授权应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
	if ok, reason := (*DegradedAuthorization)(nil).ValidAt(now, 3, 2); ok || reason != "none" {
		t.Fatalf("无授权应拒绝，实际 ok=%v reason=%s", ok, reason)
	}
}

// TestSameStringSet D18-HA-12：降级授权范围比较与顺序无关。
func TestSameStringSet(t *testing.T) {
	if !sameStringSet([]string{"ingress", "dispatch"}, []string{"dispatch", "ingress"}) {
		t.Fatal("同集合应判等")
	}
	if sameStringSet([]string{"ingress"}, []string{"ingress", "dispatch"}) {
		t.Fatal("不同集合不应判等")
	}
	if sameStringSet([]string{"ingress", "dispatch"}, []string{"ingress", "release"}) {
		t.Fatal("元素不同不应判等")
	}
}
