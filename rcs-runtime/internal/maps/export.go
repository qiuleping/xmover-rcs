package maps

// 草稿导出（D08/D09 地图侧，ExportDraft）。
//
// 只导出草稿文档（R12）：首帧返回 DraftExportManifest（artifactId=documentId，
// 逐文档摘要与总摘要），随后按 256 KiB 块流式交付文档字节。bundle 为各文档原始
// 内容的顺序拼接（documentId 升序），可由导入格式 RCS_MAP_PACKAGE 回读。

import (
	"crypto/sha256"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// exportDocumentJSON 返回文档的 JSON 表示：存量 JSON 制品原样返回，二进制制品
// 解码后按 protojson 输出，保证导出/导入（RCS_MAP_PACKAGE）往返不变。
func exportDocumentJSON(d DraftDocSnapshot) ([]byte, error) {
	if isJSONDocument(d.Content) {
		return d.Content, nil
	}
	doc, _, err := decodeStoredDocument(d.Content, d.DocumentID)
	if err != nil {
		return nil, status.Errorf(codes.DataLoss, "DOCUMENT_CORRUPTED: 文档 %s 无法解析", d.DocumentID)
	}
	raw, err := protojson.Marshal(doc)
	if err != nil {
		return nil, status.Error(codes.Internal, "INTERNAL_ERROR: 文档编码失败")
	}
	return raw, nil
}

// exportChunkSize 是导出数据块大小（08契约 §2：块上限 256 KiB）。
const exportChunkSize = 256 << 10

// ExportDraft 流式导出草稿：首帧 manifest，后续按偏移连续交付文档数据块。
func (s *Service) ExportDraft(req *rcsv1.ExportDraftRequest, stream rcsv1.MapRelease_ExportDraftServer) error {
	if err := s.checkSite(stream.Context(), req.GetContext()); err != nil {
		return err
	}
	snap, err := s.store.LoadSnapshot(stream.Context(), req.GetDraftId(), req.GetDraftRevision())
	if err != nil {
		return err
	}
	if len(snap.Documents) == 0 {
		return status.Error(codes.FailedPrecondition, "INVALID_REQUEST: 草稿没有可导出的文档")
	}
	formatVersion := req.GetFormatVersion()
	if formatVersion == "" {
		formatVersion = s.opts.ExportFormatVersion
	}

	// bundle 为各文档原始内容的顺序拼接；清单逐文档登记摘要与长度（artifactId=documentId）。
	// 导出是面向编辑器/人工复核的 JSON 表示：存量 JSON 制品原样输出，二进制制品在此
	// 转回 protojson（MAP-009 S2 存储格式变化不改变导出契约）。
	var bundle []byte
	manifest := &rcsv1.DraftExportManifest{
		DraftId: snap.DraftID, DraftRevision: uint64(snap.Revision), FormatVersion: formatVersion,
		GeneratedAt: timestamppb.New(s.opts.Now()),
	}
	for _, d := range snap.Documents {
		content, err := exportDocumentJSON(d)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		manifest.Artifacts = append(manifest.Artifacts, &rcsv1.ArtifactRef{
			ArtifactId: d.DocumentID, Sha256: sum[:], SizeBytes: uint64(len(content)),
			ContentType: "application/json",
		})
		bundle = append(bundle, content...)
	}
	bundleSum := sha256.Sum256(bundle)
	manifest.BundleSha256 = bundleSum[:]
	manifest.BundleSizeBytes = uint64(len(bundle))
	if err := stream.Send(&rcsv1.DraftExportChunk{
		Content: &rcsv1.DraftExportChunk_Manifest{Manifest: manifest},
	}); err != nil {
		return err
	}
	for offset := uint64(0); offset < uint64(len(bundle)); offset += exportChunkSize {
		end := offset + exportChunkSize
		if end > uint64(len(bundle)) {
			end = uint64(len(bundle))
		}
		if err := stream.Send(&rcsv1.DraftExportChunk{
			Content: &rcsv1.DraftExportChunk_Data{Data: &rcsv1.ArtifactChunk{Offset: offset, Data: bundle[offset:end]}},
		}); err != nil {
			return err
		}
	}
	return nil
}
