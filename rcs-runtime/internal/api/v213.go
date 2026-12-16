// Package api 实现 rcs-api 网关：V2.13 外部报文解析、站点鉴权、
// 到内部 gRPC 契约的映射与回传支撑。对外报文保持 PascalCase。
package api

import (
	"encoding/json"
	"fmt"
	"time"
)

// V213Request 是 V2.13 请求信封。Data 为原始 JSON，按路由解析为对应结构。
type V213Request struct {
	ReqId    string          `json:"ReqId"`
	ClientId string          `json:"ClientId"`
	ReqTime  string          `json:"ReqTime"`
	Data     json.RawMessage `json:"Data"`
}

// PublishData 是发布任务路由的 Data：Id 为外部任务键，Tasks 为有序动作。
type PublishData struct {
	Id          string     `json:"Id"`
	Priority    string     `json:"Priority"`
	VehicleId   string     `json:"VehicleId"`
	Token       string     `json:"Token"`
	MachineType string     `json:"MachineType"`
	CarrierNo   string     `json:"CarrierNo"`
	Tasks       []V213Task `json:"Tasks"`
}

// V213Task 是任务动作；车端扩展字段先按白名单类型校验，未知扩展拒绝透传。
type V213Task struct {
	Type         string          `json:"Type"`
	Station      string          `json:"Station"`
	Layer        uint32          `json:"Layer"`
	Token        string          `json:"Token"`
	IsSave       *bool           `json:"IsSave"`
	StationInfos json.RawMessage `json:"StationInfos"`
	CarrierInfos json.RawMessage `json:"CarrierInfos"`
}

// IDData 是取消/查询/清除路由的 Data（仅外部任务 Id）。
type IDData struct {
	Id string `json:"Id"`
}

// PriorityData 是调优先级路由的 Data（外部任务 Id 与目标优先级）。
type PriorityData struct {
	Id       string `json:"Id"`
	Priority string `json:"Priority"`
}

// V213Response 是 V2.13 响应信封。业务结果用 HTTP 200 加 IsSuccess，
// 入口鉴权与格式错误使用相应 HTTP 状态（09WMS对接架构 §2）。
type V213Response struct {
	IsSuccess bool   `json:"IsSuccess"`
	ReqId     string `json:"ReqId"`
	ErrorCode int32  `json:"ErrorCode"`
	Message   string `json:"Message"`
	Data      any    `json:"Data"`
}

// StatusData 是任务状态查询与回传的 Data（协议 4.2.1 状态表）。
type StatusData struct {
	Id        string  `json:"Id"`
	Status    string  `json:"Status"`
	VehicleId string  `json:"VehicleId"`
	Station   string  `json:"Station"`
	Layer     *uint32 `json:"Layer"`
	OpTime    string  `json:"OpTime"`
}

// parseReqTime 解析协议中的无时区时间：ISO 风格或空格分隔，保留小数秒，
// 无时区时按站点约定（本实现取 UTC），内部统一 UTC。
func parseReqTime(s string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析 ReqTime %q", s)
}

// requireKeys 校验原始 JSON 对象精确包含给定 PascalCase 键。
// 编码时的大小写不敏感匹配会接受小写键，这里先按键名严格校验，
// 保证对外报文字段大小写与协议一致（D04 入口契约验收项）。
func requireKeys(raw json.RawMessage, keys ...string) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("解析 JSON 对象失败: %w", err)
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("缺少字段 %s", k)
		}
	}
	return nil
}
