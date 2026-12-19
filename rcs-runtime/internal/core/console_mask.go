package core

// 控制台证据脱敏与白名单（22 契约 §5.3）：凭据/令牌永不返回，令牌引用只留
// 掩码，载具号保留前 2 后 2；对外结构按已知字段递归白名单序列化，未知嵌套
// 字段（含数组元素内）直接丢弃。在线查询与导出共用同一实现，避免规则漂移。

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

// 以下 schema 表示对外结构的已知字段：nil=标量，map=对象，[]any{child}=数组。
// 未登记字段一律丢弃；数组按 child 逐元素处理。

var issueSchema = map[string]any{
	"code":       nil,
	"subject":    nil,
	"message":    nil,
	"severity":   nil,
	"documentId": nil,
	"objectId":   nil,
	"fieldPath":  nil,
}

var versionSetSchema = map[string]any{
	"releaseId":             nil,
	"mapRevision":           nil,
	"domainRevision":        nil,
	"deviceProfileRevision": nil,
	"workflowRevision":      nil,
	"policyRevision":        nil,
}

var taskViewSchema = map[string]any{
	"taskId":                   nil,
	"externalTaskId":           nil,
	"taskVersion":              nil,
	"state":                    nil,
	"versions":                 versionSetSchema,
	"currentStepId":            nil,
	"reason":                   issueSchema,
	"updatedAt":                nil,
	"lastConfirmedLoadPointId": nil,
	"blockedByTaskIds":         []any{nil},
	"wmsStatus":                nil,
	// 契约要求保留的敏感扩展字段：识别后掩码，不原样透传。
	"carrierNo":       nil,
	"carrierNos":      []any{nil},
	"vehicleTokenRef": nil,
	"deviceTokenRef":  nil,
}

var handoverResultSchema = map[string]any{
	"handoverId":           nil,
	"stepId":               nil,
	"loadId":               nil,
	"fromPointId":          nil,
	"toPointId":            nil,
	"outcome":              nil,
	"occurredAt":           nil,
	"reason":               issueSchema,
	"confirmedLoadPointId": nil,
	"carrierNo":            nil,
	"carrierNos":           []any{nil},
	"vehicleTokenRef":      nil,
	"deviceTokenRef":       nil,
}

var resourceCommandSchema = map[string]any{
	"operator":           nil,
	"resourceType":       nil,
	"externalResourceId": nil,
	"action":             nil,
	"handoverId":         nil,
}

// callbackEventSchema 对应 Outbox 快照中的 CallbackEvent。
var callbackEventSchema = map[string]any{
	"eventId":         nil,
	"siteId":          nil,
	"taskId":          nil,
	"externalTaskId":  nil,
	"taskVersion":     nil,
	"occurredAt":      nil,
	"statusChanged":   taskViewSchema,
	"handover":        handoverResultSchema,
	"resourceControl": resourceCommandSchema,
}

// 导出记录 schema：固定表头之外只允许已知字段，嵌套 payload 同样白名单。
var handoverExportSchema = map[string]any{
	"handoverId":           nil,
	"taskId":               nil,
	"stepId":               nil,
	"loadId":               nil,
	"fromPointId":          nil,
	"toPointId":            nil,
	"outcome":              nil,
	"occurredAt":           nil,
	"confirmedLoadPointId": nil,
	"carrierNosMasked":     []any{nil},
	"reason":               nil,
}

var commandExportSchema = map[string]any{
	"commandId":         nil,
	"taskId":            nil,
	"stepId":            nil,
	"deviceId":          nil,
	"attemptNo":         nil,
	"state":             nil,
	"sessionGeneration": nil,
	"orderId":           nil,
	"orderUpdateId":     nil,
	"actionId":          nil,
	"sentAt":            nil,
	"lastEvidenceAt":    nil,
}

var callbackExportSchema = map[string]any{
	"eventId":           nil,
	"destinationId":     nil,
	"taskId":            nil,
	"externalTaskId":    nil,
	"eventType":         nil,
	"status":            nil,
	"deliveryAttempt":   nil,
	"manualResendCount": nil,
	"lastHttpStatus":    nil,
	"lastErrorCode":     nil,
	"occurredAt":        nil,
	"payloadDigest":     nil,
	"payload":           callbackEventSchema,
}

// sanitizePayload 解析并按已知结构递归白名单脱敏回传事件快照，返回 JSON 文本
// 与命中的脱敏字段名。解析失败返回空对象与空列表（证据查询不因单条坏负载失败）。
func sanitizePayload(raw []byte) (string, []string) {
	return sanitizeWithSchema(raw, callbackEventSchema)
}

// sanitizeWithSchema 按 schema 递归白名单序列化 JSON。
func sanitizeWithSchema(raw []byte, schema map[string]any) (string, []string) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "{}", nil
	}
	masked := make(map[string]bool)
	sanitized, ok := sanitizeSchemaValue(value, schema, masked)
	if !ok {
		return "{}", sortedMaskedKeys(masked)
	}
	encoded, err := json.Marshal(sanitized)
	if err != nil {
		return "{}", sortedMaskedKeys(masked)
	}
	return string(encoded), sortedMaskedKeys(masked)
}

// whitelistRecord 按 schema 过滤导出记录（嵌套对象/数组同样处理）。
func whitelistRecord(record map[string]any, schema map[string]any) map[string]any {
	masked := make(map[string]bool)
	value, ok := sanitizeSchemaValue(record, schema, masked)
	if !ok {
		return map[string]any{}
	}
	return value.(map[string]any)
}

// sanitizeSchemaValue 按 schema 处理一个值；类型不匹配时返回 false 表示丢弃该字段。
func sanitizeSchemaValue(value any, schema any, masked map[string]bool) (any, bool) {
	switch node := schema.(type) {
	case map[string]any:
		object, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		out := make(map[string]any, len(node))
		for key, item := range object {
			// 凭据字段即使未登记也删除并标记，保证 Token 永不返回。
			if credentialFields[key] {
				masked[key] = true
				continue
			}
			child, known := node[key]
			if !known {
				continue // 未知嵌套字段直接丢弃
			}
			if carrierFields[key] {
				masked[key] = true
				out[key] = maskCarrierValue(item)
				continue
			}
			if tokenRefFields[key] {
				masked[key] = true
				out[key] = "****"
				continue
			}
			sanitized, ok := sanitizeSchemaValue(item, child, masked)
			if !ok {
				continue
			}
			out[key] = sanitized
		}
		return out, true
	case []any:
		array, ok := value.([]any)
		if !ok {
			return nil, false
		}
		var child any
		if len(node) > 0 {
			child = node[0]
		}
		out := make([]any, 0, len(array))
		for _, item := range array {
			if child == nil {
				// 标量数组：数组元素内的对象/嵌套字段直接丢弃。
				if isJSONScalar(item) {
					out = append(out, item)
				}
				continue
			}
			sanitized, ok := sanitizeSchemaValue(item, child, masked)
			if ok {
				out = append(out, sanitized)
			}
		}
		return out, true
	default:
		if isJSONScalar(value) {
			return value, true
		}
		return nil, false
	}
}

// isJSONScalar 判断 JSON 标量（对象/数组不在此列）。
func isJSONScalar(value any) bool {
	switch value.(type) {
	case nil, string, bool, float64, float32,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64:
		return true
	default:
		return false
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

// sortedMaskedKeys 返回排序后的键集合（响应稳定）。
func sortedMaskedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
