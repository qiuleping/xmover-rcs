package core

// Q-25/A 授权证据续期语义单测（无数据库）：`grantVersion/expiresAt` 是可续期元数据，
// 不参与“执行语义”比较；段区间、出入口、资源集合等其他字段一律参与（新增字段默认
// 属于执行语义，宁可拒绝也不静默改写已下发证据），坏数据按不等价处理。

import "testing"

// TestOrderAuthSegmentsExecutionEqual 覆盖执行语义比较的口径边界。
func TestOrderAuthSegmentsExecutionEqual(t *testing.T) {
	base := `[{"segmentId":"SEG-E1","fromSequence":0,"toSequence":2,` +
		`"entryNodeId":"A","exitNodeId":"B","grantVersion":2,"resourceIds":["R1"]}]`
	cases := []struct {
		name string
		next string
		want bool
	}{
		{
			name: "仅授权版本不同属执行语义相同",
			next: `[{"segmentId":"SEG-E1","fromSequence":0,"toSequence":2,` +
				`"entryNodeId":"A","exitNodeId":"B","grantVersion":3,"resourceIds":["R1"]}]`,
			want: true,
		},
		{
			name: "仅有效期不同属执行语义相同",
			next: `[{"segmentId":"SEG-E1","fromSequence":0,"toSequence":2,"entryNodeId":"A",` +
				`"exitNodeId":"B","grantVersion":2,"resourceIds":["R1"],` +
				`"expiresAt":"2026-12-23T10:00:00Z"}]`,
			want: true,
		},
		{
			name: "资源集合变化属执行语义变更",
			next: `[{"segmentId":"SEG-E1","fromSequence":0,"toSequence":2,` +
				`"entryNodeId":"A","exitNodeId":"B","grantVersion":3,"resourceIds":["R2"]}]`,
			want: false,
		},
		{
			name: "段区间变化属执行语义变更",
			next: `[{"segmentId":"SEG-E1","fromSequence":0,"toSequence":4,` +
				`"entryNodeId":"A","exitNodeId":"B","grantVersion":3,"resourceIds":["R1"]}]`,
			want: false,
		},
		{
			name: "新增未知字段按执行语义变更处理",
			next: `[{"segmentId":"SEG-E1","fromSequence":0,"toSequence":2,"entryNodeId":"A",` +
				`"exitNodeId":"B","grantVersion":3,"resourceIds":["R1"],"maxSpeed":1.5}]`,
			want: false,
		},
		{
			name: "空授权段集合与有段不等价",
			next: `[]`,
			want: false,
		},
		{
			name: "坏数据按不等价处理",
			next: `not-json`,
			want: false,
		},
	}
	for _, c := range cases {
		if got := orderAuthSegmentsExecutionEqual(base, c.next); got != c.want {
			t.Errorf("%s: orderAuthSegmentsExecutionEqual=%v，期望 %v", c.name, got, c.want)
		}
	}
}

// TestOrderAuthGrantVersion 覆盖续期台账的新旧版本提取。
func TestOrderAuthGrantVersion(t *testing.T) {
	cases := map[string]uint64{
		`[{"grantVersion":2},{"grantVersion":5}]`: 5,
		`[{"segmentId":"SEG-E1"}]`:                0,
		`[]`:                                      0,
		`not-json`:                                0,
		`[{"grantVersion":0}]`:                    0,
	}
	for raw, want := range cases {
		if got := orderAuthGrantVersion(raw); got != want {
			t.Errorf("orderAuthGrantVersion(%q)=%d，期望 %d", raw, got, want)
		}
	}
}
