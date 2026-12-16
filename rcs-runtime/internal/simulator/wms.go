package simulator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// V213Envelope 与 rcs-api 的 V2.13 响应信封对齐（PascalCase）。
type V213Envelope struct {
	IsSuccess bool            `json:"IsSuccess"`
	ReqId     string          `json:"ReqId"`
	ErrorCode int32           `json:"ErrorCode"`
	Message   string          `json:"Message"`
	Data      json.RawMessage `json:"Data"`
}

// WMSResult 是 WMS 驱动收到的一次响应。
type WMSResult struct {
	HTTPStatus int
	Envelope   V213Envelope
}

// WMSDriver 仿真 WMS 客户端：按 V2.13 协议向 rcs-api 发送发布/取消/查询/优先级/清除。
// ReqId 由固定种子派生，同一种子下请求序列可重放；报文与响应均记录。
type WMSDriver struct {
	baseURL  string
	clientID string
	rec      *Recorder
	client   *http.Client

	mu     sync.Mutex
	reqSeq uint64
}

// NewWMSDriver 构造 WMS 驱动，目标地址指向测试环境 rcs-api。
func NewWMSDriver(baseURL, clientID string, rec *Recorder) *WMSDriver {
	return &WMSDriver{
		baseURL:  baseURL,
		clientID: clientID,
		rec:      rec,
		client:   &http.Client{Timeout: 5 * time.Second},
	}
}

// Publish 发布任务：Data.Tasks 按原序映射为动作列表。
func (d *WMSDriver) Publish(ctx context.Context, id, priority string, tasks []V213Task) (WMSResult, error) {
	return d.call(ctx, "/ep/rcs/v2.0/task", map[string]any{
		"Id": id, "Priority": priority, "Tasks": tasks,
	})
}

// Cancel 取消等待态任务。
func (d *WMSDriver) Cancel(ctx context.Context, id string) (WMSResult, error) {
	return d.call(ctx, "/ep/rcs/v2.0/task/cancel", map[string]any{"Id": id})
}

// Status 查询任务状态。
func (d *WMSDriver) Status(ctx context.Context, id string) (WMSResult, error) {
	return d.call(ctx, "/ep/rcs/v2.0/task/status", map[string]any{"Id": id})
}

// SetPriority 调整优先级。
func (d *WMSDriver) SetPriority(ctx context.Context, id, priority string) (WMSResult, error) {
	return d.call(ctx, "/ep/rcs/v2.0/task/priority", map[string]any{"Id": id, "Priority": priority})
}

// Clear 清除终态任务。
func (d *WMSDriver) Clear(ctx context.Context, id string) (WMSResult, error) {
	return d.call(ctx, "/ep/rcs/v2.0/task/clear", map[string]any{"Id": id})
}

// V213Task 是发布路由中的有序动作（与 V2.13 Data.Tasks 对齐）。
type V213Task struct {
	Type    string `json:"Type"`
	Station string `json:"Station"`
	Layer   uint32 `json:"Layer"`
}

// call 构造 PascalCase 信封并发送；请求与响应均记录到固定种子记录器。
func (d *WMSDriver) call(ctx context.Context, route string, data map[string]any) (WMSResult, error) {
	reqID := d.nextReqID()
	body := map[string]any{
		"ReqId":    reqID,
		"ClientId": d.clientID,
		"ReqTime":  time.Now().UTC().Format("2006-01-02T15:04:05.9999999"),
		"Data":     data,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return WMSResult{}, err
	}
	d.rec.Record("req", "api:"+route, fmt.Sprintf("reqId=%s", reqID))
	resp, err := d.client.Post(d.baseURL+route, "application/json", bytes.NewReader(raw))
	if err != nil {
		d.rec.Record("req_fail", "api:"+route, err.Error())
		return WMSResult{}, fmt.Errorf("发送 %s 失败: %w", route, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return WMSResult{}, err
	}
	result := WMSResult{HTTPStatus: resp.StatusCode}
	if err := json.Unmarshal(respBody, &result.Envelope); err != nil {
		return result, fmt.Errorf("解析响应失败: %w", err)
	}
	d.rec.Record("resp", "api:"+route,
		fmt.Sprintf("http=%d success=%v code=%d msg=%s", resp.StatusCode,
			result.Envelope.IsSuccess, result.Envelope.ErrorCode, result.Envelope.Message))
	return result, nil
}

// nextReqID 生成稳定 ReqId：固定种子随机源派生后缀，同种子同顺序可重放。
func (d *WMSDriver) nextReqID() string {
	d.mu.Lock()
	d.reqSeq++
	seq := d.reqSeq
	d.mu.Unlock()
	return fmt.Sprintf("SIM-%05d-%08x", seq, d.rec.RandIntn(0xffffffff))
}
