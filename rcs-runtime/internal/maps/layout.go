package maps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// 布局接收错误类别（对应 HTTP 400/409/500，00布局结果接收接口.md §2）。
var (
	errLayoutInvalid  = errors.New("布局结果不可用") // 400
	errLayoutConflict = errors.New("地图组内容冲突") // 409
	errLayoutInternal = errors.New("内部错误")    // 500
)

// LayoutReceiver 处理布局结果接收：校验原始 data、判定幂等/冲突并整组写入草稿。
// requestId、mapGroupId 与原 hash 原样保存，接收方不按裁剪后的字段重算 hash。
type LayoutReceiver struct {
	store *Store
}

// NewLayoutReceiver 构造布局接收处理器。
func NewLayoutReceiver(store *Store) *LayoutReceiver {
	return &LayoutReceiver{store: store}
}

// LayoutResult 是接收处理结果（HTTP 状态码与 code/msg 信封字段）。
type LayoutResult struct {
	HTTPStatus int    // 200/400/409/500
	Code       int    // 0 或 -1
	Msg        string // 中文说明
}

// layoutTop 是布局请求体顶层（保留原始 JSON 片段用于整组原样保存）。
type layoutTop struct {
	RequestId  string
	Hash       string
	MapGroupId string
	GroupName  string
	WhsId      string
	WhsAreaId  string
	Maps       []json.RawMessage // 每张地图的原始 JSON
}

// Receive 解析并处理布局结果请求体。
func (r *LayoutReceiver) Receive(ctx context.Context, body []byte) LayoutResult {
	top, err := parseLayout(body)
	if err != nil {
		return LayoutResult{HTTPStatus: 400, Code: -1, Msg: err.Error()}
	}
	docs := make([]DraftDocument, 0, len(top.Maps))
	for _, m := range top.Maps {
		var mapID struct {
			Id string `json:"id"`
		}
		_ = json.Unmarshal(m, &mapID)
		if strings.TrimSpace(mapID.Id) == "" {
			return LayoutResult{HTTPStatus: 400, Code: -1, Msg: "地图缺少 id"}
		}
		docs = append(docs, DraftDocument{DocumentId: mapID.Id, Content: m})
	}
	disp, err := r.store.ReceiveLayout(ctx, LayoutReceipt{
		RequestId: top.RequestId, MapGroupId: top.MapGroupId, Hash: top.Hash,
		MapGroupName: top.GroupName, WhsId: top.WhsId, WhsAreaId: top.WhsAreaId,
		RawPayload: body, // 原报文留存：布局结果可按 requestId 重新预览（08 §8.2）
	}, docs)
	if err != nil {
		return LayoutResult{HTTPStatus: 500, Code: -1, Msg: errLayoutInternal.Error()}
	}
	switch disp {
	case LayoutCreated, LayoutReplayed:
		return LayoutResult{HTTPStatus: 200, Code: 0, Msg: "success"}
	default:
		return LayoutResult{HTTPStatus: 409, Code: -1, Msg: errLayoutConflict.Error()}
	}
}

// parseLayout 校验请求体并按 00接口 §2/§3 判定可接收性。
func parseLayout(body []byte) (*layoutTop, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, fmt.Errorf("%w: JSON 无法解析", errLayoutInvalid)
	}
	out := &layoutTop{}

	// requestId / mapGroupId / hash 必填且原样保存。
	if s, ok := top["requestId"]; !ok || strings.TrimSpace(string(s)) == "" {
		return nil, fmt.Errorf("%w: 缺少 requestId", errLayoutInvalid)
	} else {
		_ = json.Unmarshal(s, &out.RequestId)
	}
	if s, ok := top["mapGroupId"]; !ok || strings.TrimSpace(string(s)) == "" {
		return nil, fmt.Errorf("%w: 缺少 mapGroupId", errLayoutInvalid)
	} else {
		_ = json.Unmarshal(s, &out.MapGroupId)
	}
	if s, ok := top["hash"]; !ok || strings.TrimSpace(string(s)) == "" {
		return nil, fmt.Errorf("%w: 缺少 hash", errLayoutInvalid)
	} else {
		_ = json.Unmarshal(s, &out.Hash)
	}

	// status.type 必须为 SUCCESS（FAILED/PARTIAL_SUCCESS 不接收，局部成功不能当整组可用）。
	var status struct {
		Type string `json:"type"`
	}
	if s, ok := top["status"]; !ok || json.Unmarshal(s, &status) != nil || status.Type != "SUCCESS" {
		return nil, fmt.Errorf("%w: status.type 不是 SUCCESS（局部成功不接收）", errLayoutInvalid)
	}

	// maps 非空且每张路网点至少 1 个（坏路网不接收）。
	var mapsRaw []json.RawMessage
	if s, ok := top["maps"]; !ok || json.Unmarshal(s, &mapsRaw) != nil || len(mapsRaw) == 0 {
		return nil, fmt.Errorf("%w: 缺少地图", errLayoutInvalid)
	}
	for _, m := range mapsRaw {
		var content struct {
			Content struct {
				Points []json.RawMessage `json:"points"`
			} `json:"content"`
		}
		if json.Unmarshal(m, &content) != nil || len(content.Content.Points) == 0 {
			return nil, fmt.Errorf("%w: 路网点为空（坏路网）", errLayoutInvalid)
		}
	}
	out.Maps = mapsRaw

	// mapGroupName / warehouseContext 可选字段解析。
	if s, ok := top["mapGroupName"]; ok {
		_ = json.Unmarshal(s, &out.GroupName)
	}
	if s, ok := top["warehouseContext"]; ok {
		var whs struct {
			WhsId     string `json:"whsId"`
			WhsAreaId string `json:"whsAreaId"`
		}
		if json.Unmarshal(s, &whs) == nil {
			out.WhsId, out.WhsAreaId = whs.WhsId, whs.WhsAreaId
		}
	}
	return out, nil
}

// MarshalLayoutError 生成 code/msg 信封 JSON（响应只有 code 和 msg）。
func MarshalLayoutError(code int, msg string) []byte {
	buf, _ := json.Marshal(map[string]any{"code": code, "msg": msg})
	return buf
}
