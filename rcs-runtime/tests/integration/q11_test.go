package integration

// Q11 仿真回调去重键与状态统计分离回归（嵌入式 broker 无关，直接驱动接收端）：
// 同回调流水（ClientId+ReqId）重投保持一次入账；同状态不同流水分别入账，
// 状态统计按任务+状态独立计数（09WMS对接架构 §4 去重约定：唯一键为流水而非状态）。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"rcs.local/runtime/internal/simulator"
)

// TestQ11CallbackDedupByFlow 验证回调去重以流水为键、状态统计分别计数。
func TestQ11CallbackDedupByFlow(t *testing.T) {
	rcv := simulator.NewCallbackReceiver(simulator.NewRecorder(0), 0, true)
	srv := httptest.NewServer(rcv.Handler())
	defer srv.Close()

	post := func(clientID, reqID, taskID, status string) int {
		body := `{"ReqId":"` + reqID + `","ClientId":"` + clientID + `","ReqTime":"2026-12-17 10:00:00",
			"Data":{"Id":"` + taskID + `","Status":"` + status + `","VehicleId":"V-1","Station":"P-01","OpTime":"2026-12-17 10:00:00"}}`
		resp, err := http.Post(srv.URL+"/external/v2.0/task/status", "application/json",
			bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("回传调用失败: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// 同流水（ClientId+ReqId 相同）重投：只入账一次。
	if code := post("RCS-01", "R-1", "T-1", "load"); code != http.StatusOK {
		t.Fatalf("首次回传状态 %d", code)
	}
	if code := post("RCS-01", "R-1", "T-1", "load"); code != http.StatusOK {
		t.Fatalf("重投回传状态 %d", code)
	}
	// 同状态不同流水：分别入账。
	if code := post("RCS-01", "R-2", "T-1", "load"); code != http.StatusOK {
		t.Fatalf("新流水回传状态 %d", code)
	}
	// 不同任务同状态：分别入账。
	if code := post("RCS-01", "R-3", "T-2", "load"); code != http.StatusOK {
		t.Fatalf("新任务回传状态 %d", code)
	}

	stats := rcv.Stats()
	if stats["bookings"] != 3 || stats["deduped"] != 1 {
		t.Fatalf("入账/去重统计异常: bookings=%d deduped=%d（期望 3/1）",
			stats["bookings"], stats["deduped"])
	}
	counts := rcv.StatusCounts()
	if counts["status:T-1|load"] != 2 || counts["status:T-2|load"] != 1 {
		t.Fatalf("状态统计异常: %+v（期望 T-1 两次、T-2 一次）", counts)
	}
	// 同任务不同状态（dispatch → load）也应分别计数（真实回调流水）。
	if code := post("RCS-01", "R-4", "T-1", "dispatch"); code != http.StatusOK {
		t.Fatalf("新状态回传状态 %d", code)
	}
	counts = rcv.StatusCounts()
	if counts["status:T-1|dispatch"] != 1 {
		t.Fatalf("状态统计缺少 dispatch: %+v", counts)
	}
}
