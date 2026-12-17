package api

// D08/D09 地图编辑器扩展管理路由：批量草稿变更、路线预览、导入预览/提交、
// 导出、差异与发布列表（08契约 §5 / 18 §5 的 HTTP 映射）。
//
// 请求/响应统一使用 protojson（lowerCamelCase）；错误按 §5 错误映射经 writeErr
// 转 HTTP（400/409/429/501/503），校验报告未通过仍为 422。

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// importPreviewChunkSize 是导入预览转发块大小（R11 建议 1 MiB）。
const importPreviewChunkSize = 1 << 20

// applyDraftChanges 批量草稿变更（PATCH /map-drafts/{draftId}/documents）：
// 请求体 {operationId, expectedDraftRevision, writerSchemaVersion?, changes[]}，
// 变更项含 documentId 与 putDocument 或 remove；全成或全败，返回新的 DraftView。
func (h *AdminHandler) applyDraftChanges(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	req := &rcsv1.ApplyDraftChangesRequest{
		Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId"),
	}
	if err := protojson.Unmarshal(body, req); err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 批量变更解析失败: "+err.Error()))
		return
	}
	req.Context, req.Actor = reqCtx, actor
	req.DraftId = r.PathValue("draftId")
	view, err := h.mapClient.ApplyDraftChanges(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin draft changes applied", "siteId", siteID, "draftId", req.GetDraftId(),
		"revision", view.GetDraftRevision(), "changes", len(req.GetChanges()))
	h.writeJSON(w, http.StatusOK, view)
}

// previewRoute 路线预览（POST /map-drafts/{draftId}/route-preview）：
// 不可达返回 200 + reachable=false，非法引用/参数返回 400。
func (h *AdminHandler) previewRoute(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	req := &rcsv1.PreviewRouteRequest{Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId")}
	if err := protojson.Unmarshal(body, req); err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 路线预览请求解析失败: "+err.Error()))
		return
	}
	req.Context, req.Actor = reqCtx, actor
	req.DraftId = r.PathValue("draftId")
	reply, err := h.mapClient.PreviewRoute(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, reply)
}

// previewImport 导入预览（POST /map-drafts/{draftId}/imports/preview）：
// 支持 multipart（文件字段 file/data 与元数据字段）与原始字节（元数据取查询参数），
// 以客户端流转发给 rcs-map，返回候选文档、ID 映射、问题与待补项。
func (h *AdminHandler) previewImport(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	meta, body, err := readImportUpload(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	format, err := parseImportFormat(meta["format"])
	if err != nil {
		h.writeErr(w, err)
		return
	}
	header := &rcsv1.ImportUploadHeader{
		Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId"),
		Format: format, FormatVersion: meta["formatVersion"], SourceRef: meta["sourceRef"],
	}
	header.DraftRevision, _ = strconv.ParseUint(meta["draftRevision"], 10, 64)
	header.TotalSizeBytes, _ = strconv.ParseUint(meta["totalSizeBytes"], 10, 64)
	if raw := strings.TrimSpace(meta["sha256"]); raw != "" {
		sum, err := hex.DecodeString(raw)
		if err != nil {
			h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: sha256 必须为十六进制"))
			return
		}
		header.Sha256 = sum
	}
	stream, err := h.mapClient.PreviewImport(r.Context())
	if err != nil {
		h.writeErr(w, err)
		return
	}
	if err := stream.Send(&rcsv1.ImportUploadChunk{
		Content: &rcsv1.ImportUploadChunk_Header{Header: header},
	}); err != nil {
		h.writeErr(w, err)
		return
	}
	for offset := 0; offset < len(body); offset += importPreviewChunkSize {
		end := offset + importPreviewChunkSize
		if end > len(body) {
			end = len(body)
		}
		if err := stream.Send(&rcsv1.ImportUploadChunk{
			Content: &rcsv1.ImportUploadChunk_Data{Data: body[offset:end]},
		}); err != nil {
			h.writeErr(w, err)
			return
		}
	}
	preview, err := stream.CloseAndRecv()
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin import previewed", "siteId", siteID, "draftId", header.GetDraftId(),
		"importId", preview.GetImportId(), "documents", len(preview.GetDocuments()))
	h.writeJSON(w, http.StatusOK, preview)
}

// readImportUpload 解析导入上传：multipart 取文件内容与表单元数据，其余按原始字节
// 读取并从查询参数取元数据；请求体上限沿用管理路由上限。
func readImportUpload(w http.ResponseWriter, r *http.Request) (map[string]string, []byte, error) {
	meta := map[string]string{}
	for _, key := range []string{"format", "formatVersion", "sourceRef", "draftRevision", "totalSizeBytes", "sha256"} {
		if v := r.URL.Query().Get(key); v != "" {
			meta[key] = v
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBody)
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if !strings.HasPrefix(mediaType, "multipart/") {
		body, err := io.ReadAll(r.Body)
		return meta, body, err
	}
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, nil, err
	}
	var body []byte
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if part.FormName() != "" && part.FileName() == "" {
			value, err := io.ReadAll(io.LimitReader(part, 4096))
			if err != nil {
				return nil, nil, err
			}
			meta[part.FormName()] = strings.TrimSpace(string(value))
			continue
		}
		// 文件字段：导入源报文本身。
		if body, err = io.ReadAll(part); err != nil {
			return nil, nil, err
		}
	}
	if len(body) == 0 {
		return nil, nil, errors.New("缺少导入源报文")
	}
	return meta, body, nil
}

// parseImportFormat 解析导入格式：接受枚举名（含/不含前缀）或数字。
func parseImportFormat(raw string) (rcsv1.ImportFormat, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少导入格式 format")
	}
	name := strings.ToUpper(raw)
	if !strings.HasPrefix(name, "IMPORT_FORMAT_") {
		name = "IMPORT_FORMAT_" + name
	}
	if v, ok := rcsv1.ImportFormat_value[name]; ok {
		format := rcsv1.ImportFormat(v)
		if format == rcsv1.ImportFormat_IMPORT_FORMAT_UNSPECIFIED {
			return 0, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 导入格式不能为未声明")
		}
		return format, nil
	}
	if v, err := strconv.Atoi(raw); err == nil {
		if _, ok := rcsv1.ImportFormat_name[int32(v)]; ok && v != 0 {
			return rcsv1.ImportFormat(v), nil
		}
	}
	return 0, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 不支持的导入格式 %s", raw)
}

// applyImport 提交导入（POST /map-drafts/{draftId}/imports/{importId}/apply）。
func (h *AdminHandler) applyImport(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	req := &rcsv1.ApplyImportRequest{
		Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId"), ImportId: r.PathValue("importId"),
	}
	if err := protojson.Unmarshal(body, req); err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 导入提交解析失败: "+err.Error()))
		return
	}
	req.Context, req.Actor = reqCtx, actor
	req.DraftId = r.PathValue("draftId")
	req.ImportId = r.PathValue("importId")
	view, err := h.mapClient.ApplyImport(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin import applied", "siteId", siteID, "draftId", req.GetDraftId(),
		"importId", req.GetImportId(), "revision", view.GetDraftRevision())
	h.writeJSON(w, http.StatusOK, view)
}

// exportDraft 导出草稿（GET /map-drafts/{draftId}/export?draftRevision=）：
// 以 application/x-ndjson 流式返回，首行为 {"manifest":…}，后续行为
// {"offset":N,"data":"<base64>"} 数据块。
func (h *AdminHandler) exportDraft(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	revision, _ := strconv.ParseUint(r.URL.Query().Get("draftRevision"), 10, 64)
	stream, err := h.mapClient.ExportDraft(r.Context(), &rcsv1.ExportDraftRequest{
		Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId"), DraftRevision: revision,
		FormatVersion: r.URL.Query().Get("formatVersion"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	// 先取首帧，失败时仍可返回错误状态而不是已提交的流式响应头。
	first, err := stream.Recv()
	if err != nil {
		h.writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	encoder := json.NewEncoder(w)
	writeChunk := func(chunk *rcsv1.DraftExportChunk) bool {
		if manifest := chunk.GetManifest(); manifest != nil {
			raw, err := protojson.Marshal(manifest)
			if err != nil {
				h.logger.Warn("export manifest encode failed", "error", err)
				return false
			}
			return encoder.Encode(map[string]json.RawMessage{"manifest": raw}) == nil
		}
		data := chunk.GetData()
		if data == nil {
			return true
		}
		return encoder.Encode(map[string]any{
			"offset": data.GetOffset(),
			"data":   base64.StdEncoding.EncodeToString(data.GetData()),
		}) == nil
	}
	if !writeChunk(first) {
		return
	}
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			h.logger.Warn("export stream interrupted", "error", err)
			return
		}
		if !writeChunk(chunk) {
			return
		}
	}
}

// draftDiff 草稿差异（GET /map-drafts/{draftId}/diff?draftRevision=&baseReleaseId=）。
func (h *AdminHandler) draftDiff(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	revision, _ := strconv.ParseUint(r.URL.Query().Get("draftRevision"), 10, 64)
	pageSize, _ := strconv.ParseUint(r.URL.Query().Get("pageSize"), 10, 32)
	reply, err := h.mapClient.GetDraftDiff(r.Context(), &rcsv1.GetDraftDiffRequest{
		Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId"), DraftRevision: revision,
		BaseReleaseId: r.URL.Query().Get("baseReleaseId"), PageSize: uint32(pageSize),
		PageToken: r.URL.Query().Get("pageToken"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, reply)
}

// listReleases 发布列表（GET /releases?pageSize=&pageToken=&state=）：
// createdAt 倒序游标；state 接受枚举名（含/不含前缀）或数字，空=全部。
func (h *AdminHandler) listReleases(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	req := &rcsv1.ListReleasesRequest{
		Context: reqCtx, Actor: actor,
		PageToken: r.URL.Query().Get("pageToken"),
	}
	pageSize, _ := strconv.ParseUint(r.URL.Query().Get("pageSize"), 10, 32)
	req.PageSize = uint32(pageSize)
	if raw := strings.TrimSpace(r.URL.Query().Get("state")); raw != "" {
		state, err := parseReleaseState(raw)
		if err != nil {
			h.writeErr(w, err)
			return
		}
		req.State = &state
	}
	reply, err := h.mapClient.ListReleases(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, reply)
}

// parseReleaseState 解析发布状态过滤值（枚举名、含 STATE_ 前缀的写法或数字）。
func parseReleaseState(raw string) (rcsv1.ReleaseView_State, error) {
	name := strings.ToUpper(strings.TrimSpace(raw))
	candidates := []string{name}
	if trimmed := strings.TrimPrefix(name, "STATE_"); trimmed != name {
		candidates = append(candidates, trimmed)
	} else {
		candidates = append(candidates, "STATE_"+name)
	}
	for _, candidate := range candidates {
		if v, ok := rcsv1.ReleaseView_State_value[candidate]; ok {
			return rcsv1.ReleaseView_State(v), nil
		}
	}
	if v, err := strconv.Atoi(raw); err == nil {
		if _, ok := rcsv1.ReleaseView_State_name[int32(v)]; ok {
			return rcsv1.ReleaseView_State(v), nil
		}
	}
	return 0, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 不支持的发布状态 %s", raw)
}
