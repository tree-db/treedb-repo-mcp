package escompat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// MaxBulkBodyBytes caps NDJSON /_bulk request bodies at 32 MiB.
const MaxBulkBodyBytes int64 = 32 << 20

// maxBulkWriteBatch bounds the number of contiguous same-index actions flushed
// in a single TreeDB collection batch commit.
const maxBulkWriteBatch = 16384

var bulkAutoIDSeq atomic.Uint64

type bulkAction struct {
	Op         string // "index", "create", "update", "delete"
	Index      string
	ID         string
	SourceJSON []byte
}

type bulkResponse struct {
	Took   int64                       `json:"took"`
	Errors bool                        `json:"errors"`
	Items  []map[string]bulkItemResult `json:"items"`
}

type bulkItemResult struct {
	Index  string        `json:"_index"`
	ID     string        `json:"_id"`
	Result string        `json:"result,omitempty"`
	Status int           `json:"status"`
	Error  *esErrorCause `json:"error,omitempty"`
}

// isProtectedIndex reports whether name is a built-in/managed collection that
// /_bulk must strictly reject.
func isProtectedIndex(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" || n == "_all" {
		return true
	}
	switch n {
	case "repo",
		store.ColRepoChunks,
		store.ColRepoFilesMeta,
		store.ColRepoSymbols,
		store.ColRepoEdges,
		store.ColCodeGraphAdj,
		store.ColFacts,
		store.ColFactsMeta,
		store.ColAgentMemories,
		store.ColMemoryEdges,
		store.ColSyncState:
		return true
	}
	if strings.HasPrefix(n, "gh_") || strings.HasPrefix(n, "doc_") {
		return true
	}
	return false
}

// validateESWriteIndex checks whether indexName is a valid user-managed es_*
// collection. Returns (statusCode, errType, err) when rejected.
func validateESWriteIndex(indexName string) (int, string, error) {
	name := strings.TrimSpace(indexName)
	if name == "" {
		return http.StatusBadRequest, "parsing_exception", fmt.Errorf("missing target index for bulk operation")
	}
	if isProtectedIndex(name) || !strings.HasPrefix(name, "es_") {
		return http.StatusForbidden, "security_exception", fmt.Errorf("bulk writes are only permitted on user-managed es_* indices, not %q", name)
	}
	if len(name) <= 3 || len(name) > 128 {
		return http.StatusBadRequest, "parsing_exception", fmt.Errorf("invalid es_* index name %q", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return http.StatusBadRequest, "parsing_exception", fmt.Errorf("invalid character %q in es_* index name %q", c, name)
		}
	}
	return 0, "", nil
}

// isValidESCollectionName reports whether name is a syntactically valid es_* index.
func isValidESCollectionName(name string) bool {
	code, _, _ := validateESWriteIndex(name)
	return code == 0
}

func (h *Handler) handleBulk(w http.ResponseWriter, r *http.Request, defaultIndex string) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeESError(w, http.StatusMethodNotAllowed, "method_not_allowed_exception", "only POST or PUT is allowed on /_bulk")
		return
	}
	if !h.cfg.EnableESWrite {
		writeESError(w, http.StatusForbidden, "security_exception", "bulk write operations are disabled; enable with --enable-es-compat --enable-es-write")
		return
	}
	if defaultIndex != "" {
		if code, errType, err := validateESWriteIndex(defaultIndex); err != nil {
			writeESError(w, code, errType, err.Error())
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxBulkBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeESError(w, http.StatusRequestEntityTooLarge, "content_too_large_exception", fmt.Sprintf("bulk request body exceeds %d byte limit", MaxBulkBodyBytes))
			return
		}
		writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("read bulk body: %v", err))
		return
	}

	actions, errCode, errType, parseErr := parseBulkNDJSON(rawBody, defaultIndex)
	if parseErr != nil {
		writeESError(w, errCode, errType, parseErr.Error())
		return
	}

	start := time.Now()
	resp := bulkResponse{
		Items: make([]map[string]bulkItemResult, 0, len(actions)),
	}

	writeFn := h.writeFn
	if writeFn == nil {
		st := h.getStore()
		if st == nil {
			writeESError(w, http.StatusServiceUnavailable, "unavailable_shards_exception", "store is unavailable")
			return
		}
		writeFn = func(_ context.Context, fn func(*store.Store) error) error {
			return fn(st)
		}
	}

	nextActionIdx := 0
	actionDone := make([]bool, len(actions))
	actionResults := make([]bulkItemResult, len(actions))
	execErr := writeFn(r.Context(), func(st *store.Store) error {
		if st == nil || st.ReadOnly() {
			return errors.New("store is read-only or unavailable")
		}
		cols := make(map[string]*collections.Collection)
		getCol := func(name string) (*collections.Collection, error) {
			if c, ok := cols[name]; ok {
				return c, nil
			}
			c, err := ensureESCollection(st, name)
			if err != nil {
				return nil, err
			}
			cols[name] = c
			return c, nil
		}

		for nextActionIdx < len(actions) {
			first := actions[nextActionIdx]
			col, cErr := getCol(first.Index)
			if cErr != nil {
				return cErr
			}

			switch first.Op {
			case "index", "create":
				batchEnd := nextActionIdx + 1
				seenIDs := make(map[string]struct{}, 16)
				seenIDs[first.ID] = struct{}{}
				for batchEnd < len(actions) && (batchEnd-nextActionIdx) < maxBulkWriteBatch {
					cand := actions[batchEnd]
					if cand.Index != first.Index || (cand.Op != "index" && cand.Op != "create") {
						break
					}
					if _, dup := seenIDs[cand.ID]; dup {
						// Flush the pending batch before processing a duplicate _id
						// so last-write-wins ordering, 201 vs 200 results, and 409
						// create conflicts remain 100% exact.
						break
					}
					seenIDs[cand.ID] = struct{}{}
					batchEnd++
				}
				batch := actions[nextActionIdx:batchEnd]
				batchDone := actionDone[nextActionIdx:batchEnd]
				batchResults := actionResults[nextActionIdx:batchEnd]
				if fatalErr := executeBulkWriteBatch(r.Context(), col, batch, batchDone, batchResults); fatalErr != nil {
					return fatalErr
				}
				for i, item := range batchResults {
					if item.Error != nil {
						resp.Errors = true
					}
					resp.Items = append(resp.Items, map[string]bulkItemResult{
						batch[i].Op: item,
					})
				}
				nextActionIdx = batchEnd

			case "delete":
				batchEnd := nextActionIdx + 1
				seenIDs := make(map[string]struct{}, 16)
				seenIDs[first.ID] = struct{}{}
				for batchEnd < len(actions) && (batchEnd-nextActionIdx) < maxBulkWriteBatch {
					cand := actions[batchEnd]
					if cand.Index != first.Index || cand.Op != "delete" {
						break
					}
					if _, dup := seenIDs[cand.ID]; dup {
						break
					}
					seenIDs[cand.ID] = struct{}{}
					batchEnd++
				}
				batch := actions[nextActionIdx:batchEnd]
				items, fatalErr := executeBulkDeleteBatch(r.Context(), col, batch)
				if fatalErr != nil {
					return fatalErr
				}
				for i, item := range items {
					if item.Error != nil {
						resp.Errors = true
					}
					resp.Items = append(resp.Items, map[string]bulkItemResult{
						batch[i].Op: item,
					})
				}
				nextActionIdx = batchEnd

			default:
				item, fatalErr := executeBulkAction(col, first)
				if fatalErr != nil {
					return fatalErr
				}
				if item.Error != nil {
					resp.Errors = true
				}
				resp.Items = append(resp.Items, map[string]bulkItemResult{
					first.Op: item,
				})
				nextActionIdx++
			}
		}
		return nil
	})
	if execErr != nil {
		writeESError(w, http.StatusInternalServerError, "internal_server_error", fmt.Sprintf("bulk execution failed: %v", execErr))
		return
	}

	resp.Took = time.Since(start).Milliseconds()
	writeJSON(w, http.StatusOK, resp)
}

func parseBulkNDJSON(body []byte, defaultIndex string) ([]bulkAction, int, string, error) {
	lines := splitNDJSONLines(body)
	if len(lines) == 0 {
		return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("empty bulk request body")
	}

	var actions []bulkAction
	var scratch []byte
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if len(line) == 0 {
			continue
		}
		if !jsoncodec.Valid(line) {
			return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("malformed JSON on bulk line %d", i+1)
		}
		var act bulkAction
		opCount := 0
		err := jsoncodec.DecodeObjectStrict(line, func(key, val []byte, dt jsonparser.ValueType) error {
			opCount++
			if opCount > 1 {
				return fmt.Errorf("bulk action metadata line must contain exactly one operation")
			}
			op := string(key)
			switch op {
			case "index", "create", "update", "delete":
				act.Op = op
			default:
				return fmt.Errorf("unsupported bulk action %q", op)
			}
			if dt != jsonparser.Object {
				return fmt.Errorf("bulk action %q metadata must be an object", op)
			}
			return jsoncodec.DecodeObject(val, func(mk, mv []byte, mdt jsonparser.ValueType) error {
				switch string(mk) {
				case "_index":
					s, sErr := jsoncodec.String(mv, mdt, &scratch)
					if sErr != nil {
						return sErr
					}
					act.Index = strings.TrimSpace(s)
				case "_id":
					s, sErr := jsoncodec.String(mv, mdt, &scratch)
					if sErr != nil {
						return sErr
					}
					act.ID = strings.TrimSpace(s)
				default:
					return fmt.Errorf("unsupported bulk action metadata field %q", string(mk))
				}
				return nil
			})
		})
		if err != nil {
			return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("bulk action line %d: %w", i+1, err)
		}
		if act.Index == "" {
			act.Index = defaultIndex
		}
		if code, errType, vErr := validateESWriteIndex(act.Index); vErr != nil {
			return nil, code, errType, vErr
		}

		if act.Op == "index" || act.Op == "create" || act.Op == "update" {
			i++
			for i < len(lines) && len(lines[i]) == 0 {
				i++
			}
			if i >= len(lines) {
				return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("bulk action %q missing source document line", act.Op)
			}
			srcLine := lines[i]
			if !jsoncodec.Valid(srcLine) || srcLine[0] != '{' {
				return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("bulk source line %d must be a valid JSON object", i+1)
			}
			act.SourceJSON = srcLine
		}
		if act.ID == "" {
			if act.Op == "delete" || act.Op == "update" {
				return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("bulk %q action requires _id", act.Op)
			}
			seq := bulkAutoIDSeq.Add(1)
			act.ID = fmt.Sprintf("es_%d_%d", time.Now().UnixNano(), seq)
		}
		actions = append(actions, act)
	}
	if len(actions) == 0 {
		return nil, http.StatusBadRequest, "parsing_exception", fmt.Errorf("no bulk actions found")
	}
	return actions, 0, "", nil
}

func splitNDJSONLines(body []byte) [][]byte {
	rawLines := bytes.Split(body, []byte("\n"))
	out := make([][]byte, 0, len(rawLines))
	for _, l := range rawLines {
		l = bytes.TrimSpace(l)
		if len(l) == 0 {
			continue
		}
		out = append(out, l)
	}
	return out
}

func ensureESCollection(st *store.Store, name string) (*collections.Collection, error) {
	mgr := st.Manager()
	if mgr == nil {
		return nil, errors.New("collection manager is unavailable")
	}
	if col, err := mgr.OpenCollection(name); err == nil && col != nil {
		return col, nil
	}
	meta := &collections.CollectionMeta{
		Name: name,
		Options: collections.CollectionOptions{
			AllowArrayValuesInIndex: true,
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        store.TextAnalyzer,
			AnalyzerOptions: store.TextAnalyzerOptions(),
			StorePositions:  true,
			Fields: []collections.TextIndexField{
				{Field: "_all_text", Weight: 1.0},
			},
		}},
	}
	if _, err := mgr.CreateCollection(meta); err != nil {
		// Handle benign race if created concurrently.
		if col, openErr := mgr.OpenCollection(name); openErr == nil && col != nil {
			return col, nil
		}
		return nil, fmt.Errorf("create es collection %q: %w", name, err)
	}
	col, err := mgr.OpenCollection(name)
	if err != nil {
		return nil, fmt.Errorf("open es collection %q: %w", name, err)
	}
	return col, nil
}

func lookupExistingIDs(col *collections.Collection, ids [][]byte) ([]bool, error) {
	exists := make([]bool, len(ids))
	if len(ids) == 0 {
		return exists, nil
	}
	var scratch []byte
	for i, id := range ids {
		raw, found, err := col.GetInto(id, scratch[:0])
		if err != nil {
			return nil, err
		}
		if found && len(raw) > 0 {
			exists[i] = true
			scratch = raw
		}
	}
	return exists, nil
}

func executeBulkWriteBatch(ctx context.Context, col *collections.Collection, batch []bulkAction, done []bool, results []bulkItemResult) error {
	pendingIdx := make([]int, 0, len(batch))
	pendingIDs := make([][]byte, 0, len(batch))
	for i, act := range batch {
		if done[i] {
			continue
		}
		pendingIdx = append(pendingIdx, i)
		pendingIDs = append(pendingIDs, []byte(act.ID))
	}
	if len(pendingIdx) == 0 {
		return nil
	}

	exists, err := lookupExistingIDs(col, pendingIDs)
	if err != nil {
		if store.IsReopenRequiredError(err) {
			return err
		}
		for _, idx := range pendingIdx {
			act := batch[idx]
			results[idx] = bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}
			done[idx] = true
		}
		return nil
	}

	var (
		insertIdx  []int
		insertIDs  [][]byte
		insertDocs [][]byte
		updateIdx  []int
		updateIDs  [][]byte
		updateDocs [][]byte
	)

	for pos, idx := range pendingIdx {
		act := batch[idx]
		if act.Op == "create" && exists[pos] {
			results[idx] = bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusConflict,
				Error:  &esErrorCause{Type: "version_conflict_engine_exception", Reason: fmt.Sprintf("[%s]: document already exists", act.ID)},
			}
			done[idx] = true
			continue
		}
		prepared, pErr := prepareESStoredDoc(act.SourceJSON)
		if pErr != nil {
			results[idx] = bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusBadRequest,
				Error:  &esErrorCause{Type: "mapper_parsing_exception", Reason: pErr.Error()},
			}
			done[idx] = true
			continue
		}
		if exists[pos] {
			updateIdx = append(updateIdx, idx)
			updateIDs = append(updateIDs, pendingIDs[pos])
			updateDocs = append(updateDocs, prepared)
		} else {
			insertIdx = append(insertIdx, idx)
			insertIDs = append(insertIDs, pendingIDs[pos])
			insertDocs = append(insertDocs, prepared)
		}
	}

	if len(insertIDs) > 0 {
		if _, err := doccodec.InsertBatchJSON(col, insertIDs, insertDocs); err != nil {
			if store.IsReopenRequiredError(err) {
				return err
			}
			for _, idx := range insertIdx {
				act := batch[idx]
				results[idx] = bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Status: http.StatusInternalServerError,
					Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
				}
				done[idx] = true
			}
		} else {
			for _, idx := range insertIdx {
				act := batch[idx]
				results[idx] = bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Result: "created",
					Status: http.StatusCreated,
				}
				done[idx] = true
			}
		}
	}

	if len(updateIDs) > 0 {
		if _, err := doccodec.UpdateBatchJSON(col, updateIDs, updateDocs); err != nil {
			if store.IsReopenRequiredError(err) {
				return err
			}
			for _, idx := range updateIdx {
				act := batch[idx]
				results[idx] = bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Status: http.StatusInternalServerError,
					Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
				}
				done[idx] = true
			}
		} else {
			for _, idx := range updateIdx {
				act := batch[idx]
				results[idx] = bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Result: "updated",
					Status: http.StatusOK,
				}
				done[idx] = true
			}
		}
	}

	return nil
}

func executeBulkDeleteBatch(ctx context.Context, col *collections.Collection, batch []bulkAction) ([]bulkItemResult, error) {
	results := make([]bulkItemResult, len(batch))
	ids := make([][]byte, len(batch))
	for i, act := range batch {
		ids[i] = []byte(act.ID)
	}

	exists, err := lookupExistingIDs(col, ids)
	if err != nil {
		if store.IsReopenRequiredError(err) {
			return nil, err
		}
		for i, act := range batch {
			results[i] = bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}
		}
		return results, nil
	}

	var (
		deleteIdx []int
		deleteIDs [][]byte
	)
	for i, act := range batch {
		if !exists[i] {
			results[i] = bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Result: "not_found",
				Status: http.StatusNotFound,
			}
			continue
		}
		deleteIdx = append(deleteIdx, i)
		deleteIDs = append(deleteIDs, ids[i])
	}

	if len(deleteIDs) > 0 {
		if _, err := col.DeleteBatch(deleteIDs); err != nil {
			if store.IsReopenRequiredError(err) {
				return nil, err
			}
			for _, idx := range deleteIdx {
				act := batch[idx]
				results[idx] = bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Status: http.StatusInternalServerError,
					Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
				}
			}
		} else {
			for _, idx := range deleteIdx {
				act := batch[idx]
				results[idx] = bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Result: "deleted",
					Status: http.StatusOK,
				}
			}
		}
	}

	return results, nil
}

func executeBulkAction(col *collections.Collection, act bulkAction) (bulkItemResult, error) {
	idBytes := []byte(act.ID)
	switch act.Op {
	case "delete":
		deleted, err := col.DeleteDocument(idBytes)
		if err != nil {
			if store.IsReopenRequiredError(err) {
				return bulkItemResult{}, err
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		if !deleted {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Result: "not_found",
				Status: http.StatusNotFound,
			}, nil
		}
		return bulkItemResult{
			Index:  act.Index,
			ID:     act.ID,
			Result: "deleted",
			Status: http.StatusOK,
		}, nil

	case "create":
		existing, err := col.Get(idBytes)
		if err != nil {
			if store.IsReopenRequiredError(err) {
				return bulkItemResult{}, err
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		if len(existing) > 0 {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusConflict,
				Error:  &esErrorCause{Type: "version_conflict_engine_exception", Reason: fmt.Sprintf("[%s]: document already exists", act.ID)},
			}, nil
		}
		prepared, err := prepareESStoredDoc(act.SourceJSON)
		if err != nil {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusBadRequest,
				Error:  &esErrorCause{Type: "mapper_parsing_exception", Reason: err.Error()},
			}, nil
		}
		if _, err := doccodec.InsertJSON(col, idBytes, prepared); err != nil {
			if store.IsReopenRequiredError(err) {
				return bulkItemResult{}, err
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		return bulkItemResult{
			Index:  act.Index,
			ID:     act.ID,
			Result: "created",
			Status: http.StatusCreated,
		}, nil

	case "index":
		prepared, err := prepareESStoredDoc(act.SourceJSON)
		if err != nil {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusBadRequest,
				Error:  &esErrorCause{Type: "mapper_parsing_exception", Reason: err.Error()},
			}, nil
		}
		inserted, err := doccodec.UpsertJSON(col, idBytes, prepared)
		if err != nil {
			if store.IsReopenRequiredError(err) {
				return bulkItemResult{}, err
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		if inserted {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Result: "created",
				Status: http.StatusCreated,
			}, nil
		}
		return bulkItemResult{
			Index:  act.Index,
			ID:     act.ID,
			Result: "updated",
			Status: http.StatusOK,
		}, nil

	case "update":
		docPatch, docAsUpsert, err := parseBulkUpdateBody(act.SourceJSON)
		if err != nil {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusBadRequest,
				Error:  &esErrorCause{Type: "parsing_exception", Reason: err.Error()},
			}, nil
		}
		existingRaw, err := doccodec.GetJSON(col, idBytes)
		if err != nil {
			if store.IsReopenRequiredError(err) {
				return bulkItemResult{}, err
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		if len(existingRaw) == 0 {
			if !docAsUpsert {
				return bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Status: http.StatusNotFound,
					Error:  &esErrorCause{Type: "document_missing_exception", Reason: fmt.Sprintf("[%s]: document missing", act.ID)},
				}, nil
			}
			prepared, err := prepareESStoredDocFromMap(docPatch)
			if err != nil {
				return bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Status: http.StatusBadRequest,
					Error:  &esErrorCause{Type: "mapper_parsing_exception", Reason: err.Error()},
				}, nil
			}
			if _, err := doccodec.InsertJSON(col, idBytes, prepared); err != nil {
				if store.IsReopenRequiredError(err) {
					return bulkItemResult{}, err
				}
				return bulkItemResult{
					Index:  act.Index,
					ID:     act.ID,
					Status: http.StatusInternalServerError,
					Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
				}, nil
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Result: "created",
				Status: http.StatusCreated,
			}, nil
		}
		existingMap, err := decodeLosslessMap(existingRaw)
		if err != nil {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		deepMergeObject(existingMap, docPatch)
		prepared, err := prepareESStoredDocFromMap(existingMap)
		if err != nil {
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusBadRequest,
				Error:  &esErrorCause{Type: "mapper_parsing_exception", Reason: err.Error()},
			}, nil
		}
		if _, _, err := doccodec.UpdateJSON(col, idBytes, prepared); err != nil {
			if store.IsReopenRequiredError(err) {
				return bulkItemResult{}, err
			}
			return bulkItemResult{
				Index:  act.Index,
				ID:     act.ID,
				Status: http.StatusInternalServerError,
				Error:  &esErrorCause{Type: "internal_server_error", Reason: err.Error()},
			}, nil
		}
		return bulkItemResult{
			Index:  act.Index,
			ID:     act.ID,
			Result: "updated",
			Status: http.StatusOK,
		}, nil
	default:
		return bulkItemResult{
			Index:  act.Index,
			ID:     act.ID,
			Status: http.StatusBadRequest,
			Error:  &esErrorCause{Type: "parsing_exception", Reason: fmt.Sprintf("unsupported bulk op %q", act.Op)},
		}, nil
	}
}

func parseBulkUpdateBody(raw []byte) (map[string]any, bool, error) {
	var docMap map[string]any
	var docAsUpsert bool
	err := jsoncodec.DecodeObject(raw, func(k, v []byte, dt jsonparser.ValueType) error {
		switch string(k) {
		case "doc":
			if dt != jsonparser.Object {
				return fmt.Errorf("bulk update \"doc\" must be a JSON object")
			}
			m, err := decodeLosslessMap(v)
			if err != nil {
				return err
			}
			docMap = m
		case "doc_as_upsert":
			b, err := jsoncodec.Bool(v, dt)
			if err != nil {
				return err
			}
			docAsUpsert = b
		case "script":
			return fmt.Errorf("scripted bulk updates are not supported")
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if docMap == nil {
		return nil, false, fmt.Errorf("bulk update requires \"doc\" object")
	}
	return docMap, docAsUpsert, nil
}

// decodeLosslessMap decodes a JSON object while preserving numeric literals as
// jsoncodec.RawMessage so 64-bit integers above 2^53 never lose precision.
func decodeLosslessMap(raw []byte) (map[string]any, error) {
	out := make(map[string]any)
	err := jsoncodec.DecodeObject(raw, func(k, v []byte, dt jsonparser.ValueType) error {
		val, err := decodeLosslessValue(v, dt)
		if err != nil {
			return err
		}
		out[string(k)] = val
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// decodeLosslessSourceMap decodes a stored document JSON object for /_search
// responses while skipping internal synthetic fields ("_all_text", "embedding")
// before allocating or unescaping their values.
func decodeLosslessSourceMap(raw []byte) (map[string]any, error) {
	out := make(map[string]any, 8)
	err := jsoncodec.DecodeObject(raw, func(k, v []byte, dt jsonparser.ValueType) error {
		if bytes.Equal(k, []byte("_all_text")) || bytes.Equal(k, []byte("embedding")) {
			return nil
		}
		val, err := decodeLosslessValue(v, dt)
		if err != nil {
			return err
		}
		out[string(k)] = val
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func decodeLosslessValue(v []byte, dt jsonparser.ValueType) (any, error) {
	switch dt {
	case jsonparser.String:
		return jsoncodec.String(v, dt, nil)
	case jsonparser.Number:
		cp := make([]byte, len(v))
		copy(cp, v)
		return jsoncodec.RawMessage(cp), nil
	case jsonparser.Boolean:
		return jsoncodec.Bool(v, dt)
	case jsonparser.Null:
		return nil, nil
	case jsonparser.Object:
		return decodeLosslessMap(v)
	case jsonparser.Array:
		var arr []any
		var itemErr error
		_, err := jsonparser.ArrayEach(v, func(elem []byte, edt jsonparser.ValueType, _ int, cbErr error) {
			if itemErr != nil {
				return
			}
			if cbErr != nil {
				itemErr = cbErr
				return
			}
			val, err := decodeLosslessValue(elem, edt)
			if err != nil {
				itemErr = err
				return
			}
			arr = append(arr, val)
		})
		if err != nil {
			return nil, err
		}
		if itemErr != nil {
			return nil, itemErr
		}
		if arr == nil {
			arr = []any{}
		}
		return arr, nil
	default:
		return jsoncodec.RawValue(v, dt), nil
	}
}

// prepareESStoredDoc decodes rawJSON losslessly, attaches synthetic "_all_text"
// containing all string values for BM25F/phrase search, and re-encodes via jsoncodec.
func prepareESStoredDoc(rawJSON []byte) ([]byte, error) {
	m, err := decodeLosslessMap(rawJSON)
	if err != nil {
		return nil, err
	}
	return prepareESStoredDocFromMap(m)
}

func prepareESStoredDocFromMap(m map[string]any) ([]byte, error) {
	if m == nil {
		m = make(map[string]any)
	}
	delete(m, "_all_text")
	m["_all_text"] = collectAllStrings(m)
	return jsoncodec.Marshal(m)
}

// deepMergeObject recursively merges patch into dst, preserving sibling fields
// in nested JSON objects while replacing arrays and scalar values (matching
// Elasticsearch partial document update semantics).
func deepMergeObject(dst, patch map[string]any) {
	if dst == nil || patch == nil {
		return
	}
	for k, v := range patch {
		if patchChild, ok := v.(map[string]any); ok {
			if dstChild, ok := dst[k].(map[string]any); ok && dstChild != nil {
				deepMergeObject(dstChild, patchChild)
				continue
			}
		}
		dst[k] = v
	}
}
