package core

// 控制台证据脱敏（22 契约 §5.3）：凭据/令牌永不返回，令牌引用只留指纹，
// 载具号保留前 2 后 2，未知字段丢弃。在线查询与导出共用同一实现，
// 避免两侧规则漂移。

import (
	"encoding/json"
	"sort"
	"strings"
)

// 凭据类字段：永不返回（字段直接省略）。
var credentialFields = map[string]bool{
	"leaseToken":        true,
	"confirmationToken": true,
	"authorization":     true,
	"password":          true,
	"secret":            true,
	"accessToken":       true,
	"token":             true,
}

// 令牌引用类字段：只返回掩码，不返回原文与指纹来源。
var tokenRefFields = map[string]bool{
	"vehicleTokenRef": true,
	"deviceTokenRef":  true,
}

// 载具号字段：保留前 2 与后 2 位。
var carrierFields = map[string]bool{
	"carrierNo":  true,
	"carrierNos": true,
}

// callbackPayloadWhitelist 是回传事件快照允许透出的顶层字段；未知字段丢弃，
// 不原样透传内部负载。
var callbackPayloadWhitelist = map[string]bool{
	"eventId":         true,
	"siteId":          true,
	"taskId":          true,
	"externalTaskId":  true,
	"taskVersion":     true,
	"occurredAt":      true,
	"statusChanged":   true,
	"handover":        true,
	"resourceControl": true,
}

// sanitizePayload 解析并脱敏回传事件快照，返回 JSON 文本与命中的脱敏字段名。
// 解析失败返回空对象与空列表（证据查询不因单条坏负载失败）。
func sanitizePayload(raw []byte) (string, []string) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "{}", nil
	}
	masked := make(map[string]bool)
	value = sanitizeValue("", value, masked, true)
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}", nil
	}
	return string(encoded), sortedKeys(masked)
}

// sanitizeValue 递归脱敏：map 删除凭据字段、掩码载具号/令牌引用；
// topLevel=true 时仅保留回传事件白名单字段。
func sanitizeValue(key string, value any, masked map[string]bool, topLevel bool) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if topLevel && !callbackPayloadWhitelist[k] {
				continue
			}
			if credentialFields[k] {
				masked[k] = true
				continue
			}
			if carrierFields[k] {
				masked[k] = true
				out[k] = maskCarrierValue(item)
				continue
			}
			if tokenRefFields[k] {
				masked[k] = true
				out[k] = "****"
				continue
			}
			out[k] = sanitizeValue(k, item, masked, false)
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			out = append(out, sanitizeValue(key, item, masked, false))
		}
		return out
	default:
		return v
	}
}

// maskCarrierValue 掩码载具号（字符串或字符串数组）。
func maskCarrierValue(value any) any {
	switch v := value.(type) {
	case string:
		return maskCarrierNo(v)
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, maskCarrierNo(s))
			} else {
				out = append(out, "****")
			}
		}
		return out
	default:
		return "****"
	}
}

// maskCarrierNo 保留前 2 与后 2 位；长度不足 5 时全掩码。
func maskCarrierNo(value string) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= 4 {
		return "****"
	}
	return string(runes[:2]) + "****" + string(runes[len(runes)-2:])
}

// sortedKeys 返回排序后的键集合（响应稳定）。
func sortedMaskedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
