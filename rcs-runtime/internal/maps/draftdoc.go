package maps

// 文档 schema 版本与两段式读取（D08/M2/N2）。
//
// 版本口径：服务端支持集为 {"", "v1", "v2"}，其中空串等价 v1；当前服务端最高支持
// v2。读取侧先严格解析，失败后仅对同一响应二次以 DiscardUnknown 重试并标记
// READ_ONLY（禁止回写）；写入侧按文档级做降级检测，避免「新 map + 旧 api」把 v2
// 静默降级成 v1。机械判定见 R14/U7：声明 schemaVersion=v2 或出现任一新增字段即为 v2。

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 文档 schema 版本常量：schemaVersionV1 为缺省版本，schemaVersionV2 为本期编辑器版本。
const (
	schemaVersionV1 = "v1"
	schemaVersionV2 = "v2"
)

// supportedSchemaVersion 是服务端支持的最高文档 schema 版本（DraftView 回显，
// 供新版本 rcs-api 写前预检；空=v1）。
const supportedSchemaVersion = schemaVersionV2

// compilerVersion 是校验编译器版本（ValidationReport.compilerVersion）。
// 校验与试算缓存按 (siteId, draftId, draftRevision, compilerVersion) 隔离。
const compilerVersion = "rcs-map-compiler-v2"

// normalizeSchemaVersion 把写入方声明归一化为支持集内的版本号：空串等价 v1。
func normalizeSchemaVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return schemaVersionV1
	}
	return v
}

// isSupportedSchemaVersion 判断版本是否在服务端支持集 {"", "v1", "v2"} 内。
func isSupportedSchemaVersion(v string) bool {
	switch strings.TrimSpace(v) {
	case "", schemaVersionV1, schemaVersionV2:
		return true
	default:
		return false
	}
}

// mapDocumentSchemaVersion 按 R14/U7 机械判定地图文档 schema 版本：显式声明 v2，
// 或出现任一新增字段（节点 6–8、边 10–15、连接 10–15、文档 11–12）即为 v2；否则 v1。
// 该判定是写入侧降级检测与 READ_ONLY 判定的共同依据，不得按字符串前缀宽松匹配。
func mapDocumentSchemaVersion(md *rcsv1.MapDocument) string {
	if md == nil {
		return schemaVersionV1
	}
	if strings.EqualFold(strings.TrimSpace(md.GetSchemaVersion()), schemaVersionV2) {
		return schemaVersionV2
	}
	for _, n := range md.GetNodes() {
		if n.GetPurpose() != rcsv1.MapNode_NODE_PURPOSE_UNSPECIFIED ||
			len(n.GetAllowedHeadingRad()) > 0 ||
			n.GetTurnConstraint() != rcsv1.MapNode_TURN_CONSTRAINT_UNSPECIFIED {
			return schemaVersionV2
		}
	}
	for _, e := range md.GetEdges() {
		if e.GetSegmentId() != "" || len(e.GetGeometryPoints()) > 0 ||
			e.LeftWidthM != nil || e.RightWidthM != nil || e.SpeedLimitMps != nil ||
			e.GetTravelDirection() != rcsv1.MapEdge_TRAVEL_DIRECTION_UNSPECIFIED {
			return schemaVersionV2
		}
	}
	for _, c := range md.GetConnections() {
		if c.GetConnectionType() != rcsv1.MapConnection_CONNECTION_TYPE_UNSPECIFIED ||
			c.GetFromDockNodeId() != "" || c.GetToDockNodeId() != "" ||
			c.GetFacility() != nil || len(c.GetVehicleTypeLimits()) > 0 || c.Capacity != nil {
			return schemaVersionV2
		}
	}
	if len(md.GetRegions()) > 0 || len(md.GetScenes()) > 0 {
		return schemaVersionV2
	}
	return schemaVersionV1
}

// draftDocumentSchemaVersion 返回草稿文档的 schema 版本：地图文档按机械判定，
// 其它文档类型（外设配置/流程/策略）本期只有 v1 形态，统一按 v1。
func draftDocumentSchemaVersion(doc *rcsv1.DraftDocument) string {
	if md := doc.GetMapDocument(); md != nil {
		return mapDocumentSchemaVersion(md)
	}
	return schemaVersionV1
}

// decodeStoredDocument 解析存储的文档内容，按首字节区分两种制品格式（MAP-009 S2）：
//   - JSON 对象（'{' 开头）：两段式 protojson 兼容读取（存量制品）；
//   - 其它：protobuf 二进制（新制品格式），proto.Unmarshal 直读，未知字段保留在
//     消息内不降级（写入侧已在请求层拒绝未知字段）。
//
// 二进制解析失败时回退裸 MapDocument（早期二进制工具），再失败按结构性损坏返回。
func decodeStoredDocument(content []byte, documentID string) (*rcsv1.DraftDocument, rcsv1.DraftDocument_Compatibility, error) {
	if !isJSONDocument(content) {
		return decodeBinaryDocument(content, documentID)
	}
	return decodeJSONDocument(content, documentID)
}

// isJSONDocument 判断制品内容是否为 JSON 对象：跳过前导空白后首字节为 '{'。
// 二进制制品的首字节是 protobuf tag（字段 1 为 0x0A），不会与 '{' 冲突。
func isJSONDocument(content []byte) bool {
	for _, b := range content {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// encodeDraftDocument 把草稿文档编码为 protobuf 二进制（草稿与发布制品的存储格式）。
func encodeDraftDocument(doc *rcsv1.DraftDocument) ([]byte, error) {
	return proto.Marshal(doc)
}

// decodeBinaryDocument 解析 protobuf 二进制文档：优先按 DraftDocument 包装解析，
// 无包装内容时回退裸 MapDocument。声明版本高于支持集时标记 READ_ONLY。
func decodeBinaryDocument(content []byte, documentID string) (*rcsv1.DraftDocument, rcsv1.DraftDocument_Compatibility, error) {
	if len(content) == 0 {
		return nil, rcsv1.DraftDocument_COMPATIBILITY_UNSPECIFIED,
			fmt.Errorf("文档 %s 内容为空", documentID)
	}
	var doc rcsv1.DraftDocument
	if err := proto.Unmarshal(content, &doc); err == nil {
		if doc.GetMapDocument() != nil || doc.GetDocumentId() != "" ||
			doc.GetDeviceProfile() != nil || doc.GetWorkflow() != nil || doc.GetStrategy() != nil {
			if doc.GetDocumentId() == "" {
				doc.DocumentId = documentID
			}
			compat := rcsv1.DraftDocument_COMPATIBILITY_CURRENT
			if draftDocumentSchemaVersion(&doc) > supportedSchemaVersion {
				compat = rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY
			}
			return &doc, compat, nil
		}
	}
	var bare rcsv1.MapDocument
	if err := proto.Unmarshal(content, &bare); err == nil && bare.GetMapId() != "" {
		return &rcsv1.DraftDocument{
			DocumentId: documentID,
			Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: &bare},
		}, rcsv1.DraftDocument_COMPATIBILITY_CURRENT, nil
	}
	return nil, rcsv1.DraftDocument_COMPATIBILITY_UNSPECIFIED,
		fmt.Errorf("文档 %s 无法解析为草稿文档", documentID)
}

// decodeJSONDocument 两段式解析存量 JSON 制品（N2/N4）：
//   - 先严格 protojson 解析，成功且声明版本不高于支持集 → CURRENT；
//   - 严格失败时仅对本响应二次以 DiscardUnknown 重试，成功 → READ_ONLY；
//   - 仍失败 → 结构性损坏，返回 error（调用方按 DATA_LOSS/DOCUMENT_CORRUPTED 处理）。
//
// 禁止始终 DiscardUnknown：否则结构性损坏会被误标成 CURRENT。
func decodeJSONDocument(content []byte, documentID string) (*rcsv1.DraftDocument, rcsv1.DraftDocument_Compatibility, error) {
	var strict rcsv1.DraftDocument
	if err := protojson.Unmarshal(content, &strict); err == nil {
		compat := rcsv1.DraftDocument_COMPATIBILITY_CURRENT
		// 文档声明版本高于服务端支持集：只读可看，禁止回写。
		if draftDocumentSchemaVersion(&strict) > supportedSchemaVersion {
			compat = rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY
		}
		if strict.GetDocumentId() == "" {
			strict.DocumentId = documentID
		}
		return &strict, compat, nil
	}
	// 兼容存量：早期编辑器直接保存裸 MapDocument（无 DraftDocument 包装）。
	var bare rcsv1.MapDocument
	if err := protojson.Unmarshal(content, &bare); err == nil && bare.GetMapId() != "" {
		return &rcsv1.DraftDocument{
			DocumentId: documentID,
			Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: &bare},
		}, rcsv1.DraftDocument_COMPATIBILITY_CURRENT, nil
	}
	// 兼容存量：布局接收的原始报文（content.points/lines）按 v1 语义转换。
	if isLayoutDocument(content) {
		if md, err := convertMapDocument(content); err == nil {
			return &rcsv1.DraftDocument{
				DocumentId: documentID,
				Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: md},
			}, rcsv1.DraftDocument_COMPATIBILITY_CURRENT, nil
		}
	}
	var lenient rcsv1.DraftDocument
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(content, &lenient); err == nil {
		if lenient.GetDocumentId() == "" {
			lenient.DocumentId = documentID
		}
		return &lenient, rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY, nil
	}
	return nil, rcsv1.DraftDocument_COMPATIBILITY_UNSPECIFIED,
		fmt.Errorf("文档 %s 无法解析为草稿文档", documentID)
}

// mergeCompatibility 合并存储标记与本次解析标记：任一为 READ_ONLY 即只读。
func mergeCompatibility(stored int32, decoded rcsv1.DraftDocument_Compatibility) rcsv1.DraftDocument_Compatibility {
	if rcsv1.DraftDocument_Compatibility(stored) == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY ||
		decoded == rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY {
		return rcsv1.DraftDocument_COMPATIBILITY_READ_ONLY
	}
	return rcsv1.DraftDocument_COMPATIBILITY_CURRENT
}

// unknownFieldPaths 递归收集消息（含嵌套消息、列表与 map 值）中的未知字段路径。
// 写入侧据此拒绝携带未知字段的请求（DOCUMENT_UNKNOWN_FIELDS），给出对象与字段定位，
// 避免「服务端把不认识的字段直接丢弃」造成的静默数据丢失。
func unknownFieldPaths(msg proto.Message) []string {
	var paths []string
	collectUnknown(msg.ProtoReflect(), "", &paths)
	return paths
}

// collectUnknown 递归遍历消息反射视图，记录未知字段所在字段路径。
func collectUnknown(m protoreflect.Message, prefix string, paths *[]string) {
	if m == nil || !m.IsValid() {
		return
	}
	if len(m.GetUnknown()) > 0 {
		*paths = append(*paths, prefix)
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		name := prefix
		if name != "" {
			name += "."
		}
		name += string(fd.Name())
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
					collectUnknown(mv.Message(), fmt.Sprintf("%s[%v]", name, k), paths)
					return true
				})
			}
		case fd.IsList():
			if fd.Kind() == protoreflect.MessageKind {
				list := v.List()
				for i := 0; i < list.Len(); i++ {
					collectUnknown(list.Get(i).Message(), fmt.Sprintf("%s[%d]", name, i), paths)
				}
			}
		case fd.Kind() == protoreflect.MessageKind:
			collectUnknown(v.Message(), name, paths)
		}
		return true
	})
}

// schemaVersionOfStoredContent 从已编码内容反推文档 schema 版本（兜底路径使用：
// 调用方未显式声明版本时，按内容机械判定避免把 v2 文档误存为 v1）。
func schemaVersionOfStoredContent(content []byte, documentID string) string {
	doc, _, err := decodeStoredDocument(content, documentID)
	if err != nil {
		return schemaVersionV1
	}
	return draftDocumentSchemaVersion(doc)
}

// isLayoutDocument 判定存储内容是否为布局接收的原始报文格式（content.points/lines）。
// 旧格式在本期继续可读，但按 v1 语义解析，不做 schema 升级。
func isLayoutDocument(content []byte) bool {
	return strings.Contains(string(content), `"points"`) && strings.Contains(string(content), `"lines"`)
}
