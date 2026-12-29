package doccodec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"

	"treedb.dev/collections"
	"treedb.dev/collections/chunking"
)

// IsTemplateV1 reports whether col stores documents in DocumentFormatTemplateV1.
// It uses MetaView to avoid deep-copying slice metadata on hot paths.
func IsTemplateV1(col *collections.Collection) bool {
	return col != nil && col.MetaView().Options.DocumentFormat == collections.DocumentFormatTemplateV1
}

// IsJSON reports whether col stores raw JSON documents (DocumentFormatJSON or unset).
func IsJSON(col *collections.Collection) bool {
	if col == nil {
		return true
	}
	f := col.MetaView().Options.DocumentFormat
	return f == "" || f == collections.DocumentFormatJSON
}

// DocumentFetchOptionsExcludingEmbedding returns DocumentFetchOptions that
// exclude the "embedding" path on JSON and TemplateV1 collections (avoiding
// float32 ColumnStore embedding reconstruction during reads). For
// DocumentFormatBSON collections, ExcludePaths is omitted.
func DocumentFetchOptionsExcludingEmbedding(ctx context.Context, col *collections.Collection) collections.DocumentFetchOptions {
	if IsJSON(col) || IsTemplateV1(col) {
		return collections.DocumentFetchOptions{
			Context:      ctx,
			ExcludePaths: []string{"embedding"},
		}
	}
	return collections.DocumentFetchOptions{
		Context: ctx,
	}
}

// HybridScalarFilterStrategy returns the optimal TreeDB hybrid scalar filter
// strategy supported by col's document format. Both DocumentFormatJSON and
// DocumentFormatTemplateV1 support native IndexStatePostfilter.
func HybridScalarFilterStrategy(col *collections.Collection) collections.HybridScalarFilterStrategy {
	if IsJSON(col) || IsTemplateV1(col) {
		return collections.HybridScalarFilterStrategyIndexStatePostfilter
	}
	return collections.HybridScalarFilterStrategyPrefilter
}

// isTemplateV1StoredBytes reports whether raw begins with TreeDB's stored
// TemplateV1 binary magic header ("TD1D"). Projected fetches (ExcludePaths)
// and ColumnStore reconstructions already return materialized JSON bytes, so
// callers can skip redundant materializer snapshot setup and decoding.
func isTemplateV1StoredBytes(raw []byte) bool {
	return len(raw) >= 4 && raw[0] == 'T' && raw[1] == 'D' && raw[2] == '1' && raw[3] == 'D'
}

func hasScalarIndex(col *collections.Collection, name string) bool {
	if col == nil || name == "" {
		return false
	}
	for _, idx := range col.MetaView().Indexes {
		if idx.Name == name {
			return true
		}
	}
	return false
}

// ChunkChildren returns ordered child chunk IDs for parentID.
// For DocumentFormatJSON collections, delegates to col.ChunkChildren.
// For DocumentFormatTemplateV1 collections, uses the chunk_parent secondary
// index (with prefix-scan fallback when the index is not defined) and sorts by
// chunk ordinal, because gomap's ChunkChildren parses raw stored bytes as JSON.
func ChunkChildren(col *collections.Collection, parentID []byte) ([][]byte, error) {
	if col == nil || len(parentID) == 0 {
		return nil, nil
	}
	if !IsTemplateV1(col) {
		return col.ChunkChildren(parentID)
	}
	parentStr := string(parentID)
	if err := chunking.ValidateParentID(parentStr); err != nil {
		return nil, err
	}
	var (
		ids [][]byte
		err error
	)
	if hasScalarIndex(col, "chunk_parent") {
		ids, err = col.FindByIndexValue("chunk_parent", parentStr)
	} else {
		ids, err = scanChunkChildIDsByPrefix(col, parentID)
	}
	if err != nil {
		return nil, err
	}
	type childOrd struct {
		id  []byte
		ord int
	}
	children := make([]childOrd, 0, len(ids))
	for _, id := range ids {
		p, ord, ok := chunking.ParseChildID(string(id))
		if !ok || p != parentStr {
			continue
		}
		children = append(children, childOrd{id: bytes.Clone(id), ord: ord})
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].ord < children[j].ord
	})
	out := make([][]byte, len(children))
	for i, c := range children {
		out[i] = c.id
	}
	return out, nil
}

// DeleteChunkedDocuments deletes all child chunk documents belonging to
// parentIDs. For DocumentFormatJSON collections, delegates to
// col.DeleteChunkedDocuments. For DocumentFormatTemplateV1 collections, resolves
// child IDs via the chunk_parent secondary index (with prefix-scan fallback
// when the index is not defined) and deletes them via DeleteBatch.
func DeleteChunkedDocuments(col *collections.Collection, parentIDs [][]byte) (int, error) {
	if col == nil || len(parentIDs) == 0 {
		return 0, nil
	}
	if !IsTemplateV1(col) {
		return col.DeleteChunkedDocuments(parentIDs)
	}
	useIndex := hasScalarIndex(col, "chunk_parent")
	seen := make(map[string]struct{}, len(parentIDs)*2)
	idsToDelete := make([][]byte, 0, len(parentIDs)*2)
	for _, parentID := range parentIDs {
		if len(parentID) == 0 {
			continue
		}
		var (
			childIDs [][]byte
			err      error
		)
		if useIndex {
			childIDs, err = col.FindByIndexValue("chunk_parent", string(parentID))
		} else {
			childIDs, err = scanChunkChildIDsByPrefix(col, parentID)
		}
		if err != nil {
			return 0, err
		}
		for _, cid := range childIDs {
			key := string(cid)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			idsToDelete = append(idsToDelete, bytes.Clone(cid))
		}
	}
	if len(idsToDelete) == 0 {
		return 0, nil
	}
	return col.DeleteBatch(idsToDelete)
}

func scanChunkChildIDsByPrefix(col *collections.Collection, parentID []byte) ([][]byte, error) {
	prefix := make([]byte, len(parentID)+1)
	copy(prefix, parentID)
	prefix[len(parentID)] = '#'

	afterID := make([]byte, len(parentID)+1)
	copy(afterID, parentID)
	afterID[len(parentID)] = '#' - 1

	var out [][]byte
	const pageSize = 1024
	for {
		var lastID []byte
		stop := false
		more, err := col.ScanDocumentsAfterFunc(afterID, pageSize, func(rec collections.DocumentRecord) (bool, error) {
			lastID = append(lastID[:0], rec.ID...)
			if bytes.Compare(rec.ID, prefix) < 0 {
				return true, nil
			}
			if !bytes.HasPrefix(rec.ID, prefix) {
				stop = true
				return false, nil
			}
			out = append(out, bytes.Clone(rec.ID))
			return true, nil
		})
		if err != nil {
			return nil, err
		}
		if stop || !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}
	return out, nil
}

// EncodeJSON encodes a raw JSON document for insertion/update into col.
// For DocumentFormatJSON collections, rawJSON is returned unchanged.
// For DocumentFormatTemplateV1 collections, rawJSON is encoded into the
// TemplateV1 wire envelope.
func EncodeJSON(col *collections.Collection, rawJSON []byte) ([]byte, error) {
	if !IsTemplateV1(col) {
		return rawJSON, nil
	}
	return collections.EncodeTemplateV1DocumentJSON(rawJSON)
}

// InsertJSON inserts a single JSON document into col, encoding for TemplateV1
// when col uses DocumentFormatTemplateV1.
func InsertJSON(col *collections.Collection, id, rawJSON []byte) ([]byte, error) {
	doc, err := EncodeJSON(col, rawJSON)
	if err != nil {
		return nil, err
	}
	return col.Insert(id, doc)
}

// UpdateJSON replaces an existing document in col with rawJSON, encoding for
// TemplateV1 when col uses DocumentFormatTemplateV1.
func UpdateJSON(col *collections.Collection, id, rawJSON []byte) (bool, bool, error) {
	doc, err := EncodeJSON(col, rawJSON)
	if err != nil {
		return false, false, err
	}
	return col.Update(id, func([]byte) ([]byte, bool, error) {
		return doc, true, nil
	})
}

// UpsertJSON inserts or updates a single JSON document in col and reports
// whether a new document was inserted.
func UpsertJSON(col *collections.Collection, id, rawJSON []byte) (inserted bool, err error) {
	doc, err := EncodeJSON(col, rawJSON)
	if err != nil {
		return false, err
	}
	existing, err := col.Get(id)
	if err != nil {
		return false, err
	}
	if len(existing) == 0 {
		_, err = col.Insert(id, doc)
		return err == nil, err
	}
	_, _, err = col.Update(id, func([]byte) ([]byte, bool, error) {
		return doc, true, nil
	})
	return false, err
}

// InsertBatchJSON inserts a batch of JSON documents into col. When col uses
// DocumentFormatTemplateV1, it encodes the batch with a TemplateV1Encoder and
// writes via InsertBatchWithTemplateV1Encoder so learned template IDs are
// shared across the batch.
func InsertBatchJSON(col *collections.Collection, ids, rawJSONDocs [][]byte) ([][]byte, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) != len(rawJSONDocs) {
		return nil, fmt.Errorf("doccodec: InsertBatchJSON id/doc count mismatch (%d vs %d)", len(ids), len(rawJSONDocs))
	}
	if !IsTemplateV1(col) {
		return col.InsertBatch(ids, rawJSONDocs)
	}
	var enc collections.TemplateV1Encoder
	encoded := make([][]byte, len(rawJSONDocs))
	for i, raw := range rawJSONDocs {
		doc, err := enc.EncodeDocumentJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("doccodec: encode template-v1 doc %d: %w", i, err)
		}
		encoded[i] = doc
	}
	return col.InsertBatchWithTemplateV1Encoder(ids, encoded, &enc)
}

func buildUpdateBatchItems(ctx context.Context, col *collections.Collection, ids, rawJSONDocs [][]byte) ([]collections.UpdateBatchItem, error) {
	templateV1 := IsTemplateV1(col)
	items := make([]collections.UpdateBatchItem, len(ids))
	for i := range ids {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		doc := rawJSONDocs[i]
		if templateV1 {
			var err error
			// Encode each replacement independently (TD1I) so a skipped missing
			// or RLS-hidden row earlier in the batch cannot drop a template
			// definition referenced by a later row.
			doc, err = collections.EncodeTemplateV1DocumentJSON(doc)
			if err != nil {
				return nil, fmt.Errorf("doccodec: encode template-v1 update %d: %w", i, err)
			}
		}
		replacement := doc
		items[i] = collections.UpdateBatchItem{
			DocumentID: ids[i],
			Update: func([]byte) ([]byte, bool, error) {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
				}
				return replacement, true, nil
			},
		}
	}
	return items, nil
}

// UpdateBatchJSON replaces a batch of documents in col with rawJSONDocs,
// encoding each replacement for TemplateV1 when col uses DocumentFormatTemplateV1.
func UpdateBatchJSON(col *collections.Collection, ids, rawJSONDocs [][]byte) ([]collections.UpdateBatchResult, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) != len(rawJSONDocs) {
		return nil, fmt.Errorf("doccodec: UpdateBatchJSON id/doc count mismatch (%d vs %d)", len(ids), len(rawJSONDocs))
	}
	items, err := buildUpdateBatchItems(nil, col, ids, rawJSONDocs)
	if err != nil {
		return nil, err
	}
	return col.UpdateBatch(items)
}

// UpdateBatchJSONContext replaces a batch of documents in col with rawJSONDocs
// in a single atomic Collection.UpdateBatchContext commit using ctx for
// engine-level RLS authorization when RLS is enabled on col.
func UpdateBatchJSONContext(ctx context.Context, col *collections.Collection, ids, rawJSONDocs [][]byte) error {
	if len(ids) == 0 {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if len(ids) != len(rawJSONDocs) {
		return fmt.Errorf("doccodec: UpdateBatchJSONContext id/doc count mismatch (%d vs %d)", len(ids), len(rawJSONDocs))
	}
	items, err := buildUpdateBatchItems(ctx, col, ids, rawJSONDocs)
	if err != nil {
		return err
	}
	if !col.RLSEnabled() {
		_, err = col.UpdateBatch(items)
		return err
	}
	_, err = col.UpdateBatchContext(ctx, items)
	return err
}

// GetJSON reads a single document from col and materializes it to JSON when
// col uses DocumentFormatTemplateV1 and returns stored TD1D bytes.
func GetJSON(col *collections.Collection, id []byte) ([]byte, error) {
	if col == nil {
		return nil, nil
	}
	raw, err := col.Get(id)
	if err != nil || len(raw) == 0 {
		return raw, err
	}
	if !IsTemplateV1(col) || !isTemplateV1StoredBytes(raw) {
		return raw, nil
	}
	return col.StoredDocumentJSON(raw)
}

// GetJSONContext reads a single document from col with ctx (enforcing engine
// RLS when enabled) and materializes it to JSON when col uses TemplateV1.
// Missing or RLS-denied documents return (nil, nil), matching GetJSON.
func GetJSONContext(ctx context.Context, col *collections.Collection, id []byte) ([]byte, error) {
	if col == nil {
		return nil, nil
	}
	if !col.RLSEnabled() {
		return GetJSON(col, id)
	}
	raw, err := col.GetContext(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, nil
	}
	if err != nil || len(raw) == 0 {
		return raw, err
	}
	if !IsTemplateV1(col) || !isTemplateV1StoredBytes(raw) {
		return raw, nil
	}
	return col.StoredDocumentJSON(raw)
}

// Reader reuses a single StoredDocumentJSONMaterializer and scratch buffer
// across scans, index lookups, and batch reads on one collection.
// For DocumentFormatJSON collections, Reader performs zero snapshot acquisition
// and returns raw stored bytes directly with zero copy.
type Reader struct {
	col        *collections.Collection
	templateV1 bool
	mat        *collections.StoredDocumentJSONMaterializer
	buf        []byte
}

// NewReader opens a format-aware document reader for col. Callers must call
// Close when done.
func NewReader(col *collections.Collection) (*Reader, error) {
	r := &Reader{
		col:        col,
		templateV1: IsTemplateV1(col),
	}
	if r.templateV1 {
		mat, err := col.NewStoredDocumentJSONMaterializer()
		if err != nil {
			return nil, err
		}
		r.mat = mat
	}
	return r, nil
}

// Close releases any underlying TreeDB snapshot held by the materializer.
func (r *Reader) Close() error {
	if r == nil || r.mat == nil {
		return nil
	}
	err := r.mat.Close()
	r.mat = nil
	return err
}

// JSON returns materialized JSON bytes for raw stored bytes.
// For DocumentFormatJSON collections, raw is returned directly.
// For DocumentFormatTemplateV1 collections, the returned slice aliases r's
// internal scratch buffer and is valid until the next call to JSON or GetIntoJSON.
func (r *Reader) JSON(raw []byte) ([]byte, error) {
	if len(raw) == 0 || r == nil || !r.templateV1 || !isTemplateV1StoredBytes(raw) {
		return raw, nil
	}
	out, err := r.mat.MaterializeJSONInto(r.buf[:0], raw)
	if err != nil {
		// Refresh the materializer once in case a concurrent writer introduced
		// a new template ID after this Reader was opened.
		if refreshed, rErr := r.col.NewStoredDocumentJSONMaterializer(); rErr == nil {
			_ = r.mat.Close()
			r.mat = refreshed
			out, err = r.mat.MaterializeJSONInto(r.buf[:0], raw)
		}
	}
	if err != nil {
		return nil, err
	}
	r.buf = out
	return out, nil
}

// GetIntoJSON loads id via GetInto using rawBuf and returns materialized JSON
// bytes along with the updated rawBuf for reuse.
func (r *Reader) GetIntoJSON(id, rawBuf []byte) (jsonDoc []byte, nextRawBuf []byte, found bool, err error) {
	if r == nil || r.col == nil {
		return nil, rawBuf, false, nil
	}
	raw, ok, err := r.col.GetInto(id, rawBuf[:0])
	if err != nil || !ok || len(raw) == 0 {
		return nil, rawBuf, false, err
	}
	nextRawBuf = raw
	if !r.templateV1 {
		return raw, nextRawBuf, true, nil
	}
	jsonDoc, err = r.JSON(raw)
	if err != nil {
		return nil, nextRawBuf, false, err
	}
	return jsonDoc, nextRawBuf, true, nil
}

// GetIntoJSONContext loads id via GetIntoWithFormatContext using ctx (enforcing
// engine RLS when enabled) and returns materialized JSON bytes along with the
// updated rawBuf for reuse.
func (r *Reader) GetIntoJSONContext(ctx context.Context, id, rawBuf []byte) (jsonDoc []byte, nextRawBuf []byte, found bool, err error) {
	if r == nil || r.col == nil {
		return nil, rawBuf, false, nil
	}
	if !r.col.RLSEnabled() {
		return r.GetIntoJSON(id, rawBuf)
	}
	raw, _, ok, err := r.col.GetIntoWithFormatContext(ctx, id, rawBuf[:0])
	if err != nil || !ok || len(raw) == 0 {
		return nil, rawBuf, false, err
	}
	nextRawBuf = raw
	if !r.templateV1 {
		return raw, nextRawBuf, true, nil
	}
	jsonDoc, err = r.JSON(raw)
	if err != nil {
		return nil, nextRawBuf, false, err
	}
	return jsonDoc, nextRawBuf, true, nil
}

// ForEachJSON scans all documents in col in primary key order, invoking fn with
// materialized JSON bytes. The jsonDoc slice is reused across iterations.
func ForEachJSON(col *collections.Collection, pageSize int, fn func(id, jsonDoc []byte) error) error {
	return ForEachJSONWithMaterializeError(col, pageSize, nil, fn)
}

var testForEachRawTransform atomic.Pointer[func(id, raw []byte) []byte]

// SetForEachRawTransformForTest installs a test-only transform applied to raw
// stored document bytes immediately before TemplateV1 materialization inside
// ForEachJSONWithMaterializeError. Pass nil to clear.
func SetForEachRawTransformForTest(fn func(id, raw []byte) []byte) {
	if fn == nil {
		testForEachRawTransform.Store(nil)
		return
	}
	testForEachRawTransform.Store(&fn)
}

var errStopBoundedScan = errors.New("doccodec: bounded scan cap reached")

// ForEachJSONWithMaterializeError scans all documents in col in primary key
// order, invoking fn with materialized JSON bytes. When TemplateV1
// materialization fails for a single document, onMaterializeErr (if non-nil)
// decides whether to abort scanning (non-nil error) or skip that corrupt
// document and continue (nil). Store scan errors and callback errors from fn
// always propagate.
func ForEachJSONWithMaterializeError(
	col *collections.Collection,
	pageSize int,
	onMaterializeErr func(id []byte, err error) error,
	fn func(id, jsonDoc []byte) error,
) error {
	_, err := ForEachJSONBounded(col, pageSize, 0, onMaterializeErr, fn)
	return err
}

// ForEachJSONBounded scans up to maxRows raw documents in col in primary key
// order (unlimited when maxRows <= 0), charging every raw row — including
// corrupt and non-matching rows — against maxRows BEFORE TemplateV1
// materialization. It returns truncated=true when col contains more than
// maxRows documents. Store scan errors and callback errors from fn propagate.
func ForEachJSONBounded(
	col *collections.Collection,
	pageSize, maxRows int,
	onMaterializeErr func(id []byte, err error) error,
	fn func(id, jsonDoc []byte) error,
) (bool, error) {
	if col == nil {
		return false, nil
	}
	if pageSize <= 0 {
		pageSize = 4096
	}
	if maxRows > 0 && pageSize > maxRows+1 {
		pageSize = maxRows + 1
	}
	reader, err := NewReader(col)
	if err != nil {
		return false, err
	}
	defer reader.Close()

	var (
		afterID   []byte
		seen      int
		truncated bool
	)
	for {
		var lastID []byte
		more, err := col.ScanDocumentsAfterFunc(afterID, pageSize, func(rec collections.DocumentRecord) (bool, error) {
			if maxRows > 0 && seen >= maxRows {
				truncated = true
				return false, errStopBoundedScan
			}
			seen++
			lastID = append(lastID[:0], rec.ID...)
			rawDoc := rec.Document
			if hook := testForEachRawTransform.Load(); hook != nil && *hook != nil {
				rawDoc = (*hook)(rec.ID, rawDoc)
			}
			doc, mErr := reader.JSON(rawDoc)
			if mErr != nil {
				if onMaterializeErr != nil {
					if handleErr := onMaterializeErr(rec.ID, mErr); handleErr != nil {
						return false, handleErr
					}
					return true, nil
				}
				return false, mErr
			}
			if err := fn(rec.ID, doc); err != nil {
				return false, err
			}
			return true, nil
		})
		if errors.Is(err, errStopBoundedScan) {
			return true, nil
		}
		if err != nil {
			return truncated, err
		}
		if !more || len(lastID) == 0 {
			return truncated, nil
		}
		afterID = append(afterID[:0], lastID...)
	}
}

// MaterializeFetchResults converts DocumentFetchResult payloads in-place to
// JSON when col uses DocumentFormatTemplateV1 and any result contains stored
// TD1D bytes. Already-materialized JSON payloads (e.g., from ExcludePaths
// projection or ColumnStore reconstruction) are returned without overhead.
func MaterializeFetchResults(col *collections.Collection, results []collections.DocumentFetchResult) error {
	if len(results) == 0 || !IsTemplateV1(col) {
		return nil
	}
	totalRaw := 0
	for i := range results {
		if results[i].Found && isTemplateV1StoredBytes(results[i].Document) {
			totalRaw += len(results[i].Document)
		}
	}
	if totalRaw == 0 {
		return nil
	}
	mat, err := col.NewStoredDocumentJSONMaterializer()
	if err != nil {
		return err
	}
	defer mat.Close()

	arena := make([]byte, 0, totalRaw*2+len(results)*32)
	var scratch []byte
	for i := range results {
		if !results[i].Found || !isTemplateV1StoredBytes(results[i].Document) {
			continue
		}
		doc, err := mat.MaterializeJSONInto(scratch[:0], results[i].Document)
		if err != nil {
			return err
		}
		scratch = doc
		start := len(arena)
		arena = append(arena, doc...)
		results[i].Document = arena[start:len(arena):len(arena)]
	}
	return nil
}

// MaterializeTextResults converts TextSearchResult payloads in-place to JSON
// when col uses DocumentFormatTemplateV1 and any result contains stored TD1D
// bytes. Already-materialized JSON payloads are returned without overhead.
func MaterializeTextResults(col *collections.Collection, results []collections.TextSearchResult) error {
	if len(results) == 0 || !IsTemplateV1(col) {
		return nil
	}
	totalRaw := 0
	for i := range results {
		if isTemplateV1StoredBytes(results[i].Document) {
			totalRaw += len(results[i].Document)
		}
	}
	if totalRaw == 0 {
		return nil
	}
	mat, err := col.NewStoredDocumentJSONMaterializer()
	if err != nil {
		return err
	}
	defer mat.Close()

	arena := make([]byte, 0, totalRaw*2+len(results)*32)
	var scratch []byte
	for i := range results {
		if !isTemplateV1StoredBytes(results[i].Document) {
			continue
		}
		doc, err := mat.MaterializeJSONInto(scratch[:0], results[i].Document)
		if err != nil {
			return err
		}
		scratch = doc
		start := len(arena)
		arena = append(arena, doc...)
		results[i].Document = arena[start:len(arena):len(arena)]
	}
	return nil
}

// MaterializeHybridResults converts HybridSearchResult payloads in-place to
// JSON when col uses DocumentFormatTemplateV1 and any result contains stored
// TD1D bytes. Already-materialized JSON payloads are returned without overhead.
func MaterializeHybridResults(col *collections.Collection, results []collections.HybridSearchResult) error {
	if len(results) == 0 || !IsTemplateV1(col) {
		return nil
	}
	totalRaw := 0
	for i := range results {
		if results[i].DocumentFound && isTemplateV1StoredBytes(results[i].Document) {
			totalRaw += len(results[i].Document)
		}
	}
	if totalRaw == 0 {
		return nil
	}
	mat, err := col.NewStoredDocumentJSONMaterializer()
	if err != nil {
		return err
	}
	defer mat.Close()

	arena := make([]byte, 0, totalRaw*2+len(results)*32)
	var scratch []byte
	for i := range results {
		if !results[i].DocumentFound || !isTemplateV1StoredBytes(results[i].Document) {
			continue
		}
		doc, err := mat.MaterializeJSONInto(scratch[:0], results[i].Document)
		if err != nil {
			return err
		}
		scratch = doc
		start := len(arena)
		arena = append(arena, doc...)
		results[i].Document = arena[start:len(arena):len(arena)]
	}
	return nil
}
