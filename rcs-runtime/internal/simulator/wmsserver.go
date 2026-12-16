package simulator

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
)

// CallbackReceiver 仿真 WMS 回调接收端：接收 rcs-api 的任务状态/资源控制回传。
//
// 可配置业务失败（前 N 次返回 IsSuccess:false，与 D06 重试配合）与去重
// （同一任务同一状态只入账一次，重复报文仍回成功避免 rcs-api 无限重投）。
type CallbackReceiver struct {
	rec       *Recorder
	failFirst int
	dedup     bool

	mu       sync.Mutex
	failSeen int
	booked   map[string]bool
	received int64
	rejected int64
	bookings int64
	deduped  int64
}

// NewCallbackReceiver 构造回调接收端。
func NewCallbackReceiver(rec *Recorder, failFirst int, dedup bool) *CallbackReceiver {
	return &CallbackReceiver{
		rec:       rec,
		failFirst: failFirst,
		dedup:     dedup,
		booked:    make(map[string]bool),
	}
}

// Handler 返回回调接收端路由（对应 00中力RCS协议 §外部系统接口）。
func (r *CallbackReceiver) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /external/v2.0/task/status", r.status)
	mux.HandleFunc("POST /external/v2.0/resource/ctrl", r.resource)
	return mux
}

// SetPolicy 运行期调整失败次数与去重开关。
func (r *CallbackReceiver) SetPolicy(failFirst int, dedup bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failFirst = failFirst
	r.dedup = dedup
}

// status 处理任务状态回传（协议 4.2.1 状态表）。
func (r *CallbackReceiver) status(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ReqId    string `json:"ReqId"`
		ClientId string `json:"ClientId"`
		ReqTime  string `json:"ReqTime"`
		Data     struct {
			Id        string  `json:"Id"`
			Status    string  `json:"Status"`
			VehicleId string  `json:"VehicleId"`
			Station   string  `json:"Station"`
			Layer     *uint32 `json:"Layer"`
			OpTime    string  `json:"OpTime"`
		} `json:"Data"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		r.respond(w, false, "报文解析失败")
		return
	}
	detail := fmt.Sprintf("status=%s vehicle=%s station=%s", body.Data.Status, body.Data.VehicleId, body.Data.Station)
	r.receive("status:"+body.Data.Id, detail)
	if r.rejectNext() {
		r.respond(w, false, "仿真 WMS 业务拒绝")
		return
	}
	// 去重入账：同一任务同一状态仅入账一次。
	r.book("status:"+body.Data.Id, body.Data.Status)
	r.respond(w, true, "")
}

// resource 处理资源控制回传（协议 §5 资源控制）。
func (r *CallbackReceiver) resource(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ReqId    string `json:"ReqId"`
		ClientId string `json:"ClientId"`
		ReqTime  string `json:"ReqTime"`
		Data     struct {
			Operator string `json:"Operator"`
			ResType  string `json:"ResType"`
			ResId    string `json:"ResId"`
			Params   struct {
				Action string `json:"Action"`
			} `json:"Params"`
		} `json:"Data"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		r.respond(w, false, "报文解析失败")
		return
	}
	detail := fmt.Sprintf("resType=%s resId=%s action=%s operator=%s",
		body.Data.ResType, body.Data.ResId, body.Data.Params.Action, body.Data.Operator)
	r.receive("resource:"+body.Data.ResId, detail)
	if r.rejectNext() {
		r.respond(w, false, "仿真 WMS 业务拒绝")
		return
	}
	r.book("resource:"+body.Data.ResId, body.Data.Params.Action)
	r.respond(w, true, "")
}

// receive 记录一次回传接收并按 subject 计数。
func (r *CallbackReceiver) receive(subject, detail string) {
	r.mu.Lock()
	r.received++
	r.mu.Unlock()
	r.rec.Bump("callback", subject)
	r.rec.Record("callback", subject, detail)
}

// rejectNext 判断是否应业务拒绝（前 failFirst 次失败）。
func (r *CallbackReceiver) rejectNext() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failFirst > 0 && r.failSeen < r.failFirst {
		r.failSeen++
		r.rejected++
		return true
	}
	return false
}

// book 按去重规则入账并计数：同一 subject+status 仅入账一次，重复报文计去重。
func (r *CallbackReceiver) book(subject, status string) {
	key := subject + "|" + status
	r.mu.Lock()
	dup := r.dedup && r.booked[key]
	if !dup {
		r.booked[key] = true
		r.bookings++
	}
	if dup {
		r.deduped++
	}
	r.mu.Unlock()
	if dup {
		r.rec.Bump("dedup", subject)
		r.rec.Record("dedup", subject, status)
		return
	}
	r.rec.Bump("booking", subject)
	r.rec.Record("booking", subject, status)
}

// respond 写 V2.13 响应信封。
func (r *CallbackReceiver) respond(w http.ResponseWriter, success bool, message string) {
	w.Header().Set("Content-Type", "application/json")
	code := int32(0)
	if !success {
		code = 1
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"IsSuccess": success, "ReqId": "", "ErrorCode": code, "Message": message, "Data": nil,
	})
}

// Stats 返回接收端统计。
func (r *CallbackReceiver) Stats() map[string]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string]int64{
		"received": r.received,
		"rejected": r.rejected,
		"bookings": r.bookings,
		"deduped":  r.deduped,
	}
}
