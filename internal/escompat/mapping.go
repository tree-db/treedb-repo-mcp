package escompat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"sort"
	"strings"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"
	"github.com/zeebo/xxh3"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func (h *Handler) handleCreateIndex(w http.ResponseWriter, r *http.Request, indexName string) {
	if r.Method != http.MethodPut {
		writeESError(w, http.StatusMethodNotAllowed, "method_not_allowed_exception", "only PUT is allowed for index creation")
		return
	}
	if !h.cfg.EnableESWrite {
		writeESError(w, http.StatusForbidden, "security_exception", "index write operations are disabled; enable with --enable-es-compat --enable-es-write")
		return
	}
	if code, errType, err := validateESWriteIndex(indexName); err != nil {
		writeESError(w, code, errType, err.Error())
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSearchBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeESError(w, http.StatusRequestEntityTooLarge, "content_too_large_exception", "index creation request body exceeds limit")
			return
		}
		writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("read create index body: %v", err))
		return
	}

	defs, err := parseCreateIndexMappings(rawBody)
	if err != nil {
		writeESError(w, http.StatusBadRequest, "mapper_parsing_exception", err.Error())
		return
	}

	writeFn := h.resolveWriteFn()
	if writeFn == nil {
		writeESError(w, http.StatusServiceUnavailable, "unavailable_shards_exception", "store is unavailable")
		return
	}

	alreadyExists := false
	execErr := writeFn(r.Context(), func(st *store.Store) error {
		if st == nil || st.ReadOnly() {
			return errors.New("store is read-only or unavailable")
		}
		_, existed, err := createESCollectionWithIndexes(st, indexName, defs)
		if err != nil {
			return err
		}
		alreadyExists = existed
		return nil
	})
	if execErr != nil {
		writeESError(w, http.StatusInternalServerError, "internal_server_error", fmt.Sprintf("create index failed: %v", execErr))
		return
	}
	if alreadyExists {
		writeESError(w, http.StatusBadRequest, "resource_already_exists_exception", fmt.Sprintf("index [%s] already exists", indexName))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"acknowledged":        true,
		"shards_acknowledged": true,
		"index":               indexName,
	})
}

func (h *Handler) handlePutMapping(w http.ResponseWriter, r *http.Request, indexName string) {
	if r.Method != http.MethodPut {
		writeESError(w, http.StatusMethodNotAllowed, "method_not_allowed_exception", "only PUT is allowed on /_mapping")
		return
	}
	if !h.cfg.EnableESWrite {
		writeESError(w, http.StatusForbidden, "security_exception", "index write operations are disabled; enable with --enable-es-compat --enable-es-write")
		return
	}
	if code, errType, err := validateESWriteIndex(indexName); err != nil {
		writeESError(w, code, errType, err.Error())
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSearchBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeESError(w, http.StatusRequestEntityTooLarge, "content_too_large_exception", "mapping request body exceeds limit")
			return
		}
		writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("read mapping body: %v", err))
		return
	}

	mappedFields, err := parsePutMappingBody(rawBody)
	if err != nil {
		writeESError(w, http.StatusBadRequest, "mapper_parsing_exception", err.Error())
		return
	}

	writeFn := h.resolveWriteFn()
	if writeFn == nil {
		writeESError(w, http.StatusServiceUnavailable, "unavailable_shards_exception", "store is unavailable")
		return
	}

	notFound := false
	execErr := writeFn(r.Context(), func(st *store.Store) error {
		if st == nil || st.ReadOnly() {
			return errors.New("store is read-only or unavailable")
		}
		mgr := st.Manager()
		if mgr == nil {
			return errors.New("collection manager is unavailable")
		}
		col, err := mgr.OpenCollection(indexName)
		if err != nil || col == nil {
			notFound = true
			return nil
		}
		meta := col.Meta()
		existingFields := make(map[string]struct{}, len(meta.Indexes))
		existingNames := make(map[string]struct{}, len(meta.Indexes))
		for _, idx := range meta.Indexes {
			existingFields[idx.Field] = struct{}{}
			existingNames[idx.Name] = struct{}{}
		}
		newFields := make(map[string]collections.IndexValueType, len(mappedFields))
		for field, vt := range mappedFields {
			if _, ok := existingFields[field]; !ok {
				newFields[field] = vt
			}
		}
		if len(newFields) == 0 {
			return nil
		}
		defs, err := buildIndexDefinitionsFromMap(newFields, existingNames)
		if err != nil {
			return err
		}
		for _, def := range defs {
			if _, err := col.CreateIndex(def); err != nil {
				return fmt.Errorf("create index %q on field %q: %w", def.Name, def.Field, err)
			}
		}
		return nil
	})
	if execErr != nil {
		writeESError(w, http.StatusInternalServerError, "internal_server_error", fmt.Sprintf("update mapping failed: %v", execErr))
		return
	}
	if notFound {
		writeESError(w, http.StatusNotFound, "index_not_found_exception", fmt.Sprintf("no such index [%s]", indexName))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"acknowledged": true,
	})
}

func (h *Handler) resolveWriteFn() func(ctx context.Context, fn func(*store.Store) error) error {
	if h.writeFn != nil {
		return h.writeFn
	}
	st := h.getStore()
	if st == nil {
		return nil
	}
	return func(_ context.Context, fn func(*store.Store) error) error {
		return fn(st)
	}
}

func parseCreateIndexMappings(body []byte) ([]collections.IndexDefinition, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) {
		return nil, nil
	}
	if !jsoncodec.Valid(trimmed) {
		return nil, fmt.Errorf("malformed JSON in create index request")
	}
	fields := make(map[string]collections.IndexValueType)
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "mappings":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Object {
				return fmt.Errorf("mappings must be a JSON object")
			}
			return parseMappingsObject(val, fields)
		case "settings", "aliases":
			// Accepted harmlessly for ES/OpenSearch client compatibility.
			return nil
		default:
			return nil
		}
	})
	if err != nil {
		return nil, err
	}
	return buildIndexDefinitionsFromMap(fields, nil)
}

func parsePutMappingBody(body []byte) (map[string]collections.IndexValueType, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty mapping request body")
	}
	if !jsoncodec.Valid(trimmed) {
		return nil, fmt.Errorf("malformed JSON in mapping request")
	}
	fields := make(map[string]collections.IndexValueType)
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "properties":
			if dt == jsonparser.Null {
				return nil
			}
			return parseMappingProperties(val, dt, "", fields)
		case "mappings":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Object {
				return fmt.Errorf("mappings must be a JSON object")
			}
			return parseMappingsObject(val, fields)
		default:
			return nil
		}
	})
	if err != nil {
		return nil, err
	}
	return fields, nil
}

func parseMappingsObject(raw []byte, out map[string]collections.IndexValueType) error {
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "properties" {
			if dt == jsonparser.Null {
				return nil
			}
			return parseMappingProperties(val, dt, "", out)
		}
		return nil
	})
}

func parseMappingProperties(val []byte, dt jsonparser.ValueType, prefix string, out map[string]collections.IndexValueType) error {
	if dt != jsonparser.Object {
		return fmt.Errorf("mappings.properties must be a JSON object")
	}
	var scratch []byte
	return jsoncodec.DecodeObject(val, func(propKey, propVal []byte, propDT jsonparser.ValueType) error {
		fieldName := string(propKey)
		if fieldName == "" {
			return fmt.Errorf("mapping property name cannot be empty")
		}
		fullPath := fieldName
		if prefix != "" {
			fullPath = prefix + "." + fieldName
		}
		if propDT != jsonparser.Object {
			return fmt.Errorf("mapping for field %q must be a JSON object", fullPath)
		}
		return jsoncodec.DecodeObject(propVal, func(k, v []byte, vdt jsonparser.ValueType) error {
			switch string(k) {
			case "type":
				if vdt != jsonparser.String {
					return fmt.Errorf("mapping type for field %q must be a string", fullPath)
				}
				typeName, err := jsoncodec.String(v, vdt, &scratch)
				if err != nil {
					return err
				}
				if vt, ok := mapESFieldType(typeName); ok {
					out[fullPath] = vt
				}
			case "properties":
				if vdt == jsonparser.Null {
					return nil
				}
				return parseMappingProperties(v, vdt, fullPath, out)
			}
			return nil
		})
	})
}

func mapESFieldType(esType string) (collections.IndexValueType, bool) {
	switch strings.ToLower(strings.TrimSpace(esType)) {
	case "long", "integer", "short", "byte", "date_nanos":
		return collections.IndexValueInt64, true
	case "double", "float", "half_float", "scaled_float":
		return collections.IndexValueDouble, true
	case "keyword":
		return collections.IndexValueString, true
	case "boolean":
		return collections.IndexValueBool, true
	default:
		return "", false
	}
}

func buildIndexDefinitionsFromMap(fields map[string]collections.IndexValueType, existingNames map[string]struct{}) ([]collections.IndexDefinition, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	used := make(map[string]struct{}, len(existingNames)+len(keys))
	for name := range existingNames {
		used[name] = struct{}{}
	}

	defs := make([]collections.IndexDefinition, 0, len(keys))
	for _, field := range keys {
		if err := collections.ValidateIndexPath(field); err != nil {
			return nil, fmt.Errorf("invalid mapped field path %q: %w", field, err)
		}
		idxName := sanitizeESIndexName(field, used)
		used[idxName] = struct{}{}
		defs = append(defs, collections.IndexDefinition{
			Name:      idxName,
			Field:     field,
			ValueType: fields[field],
			MultiKey:  true,
		})
	}
	return defs, nil
}

func sanitizeESIndexName(field string, used map[string]struct{}) string {
	var b strings.Builder
	b.WriteString("es_idx_")
	for i := 0; i < len(field); i++ {
		c := field[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	base := b.String()
	const maxLen = 128
	if len(base) > maxLen-18 {
		base = base[:maxLen-18]
	}
	if _, dup := used[base]; !dup && collections.ValidateIndexName(base) == nil {
		return base
	}
	sum := xxh3.HashString(field)
	cand := fmt.Sprintf("%s_%016x", base, sum)
	if len(cand) > maxLen {
		cand = cand[:maxLen]
	}
	if _, dup := used[cand]; !dup {
		return cand
	}
	for suffix := 1; ; suffix++ {
		alt := fmt.Sprintf("%s_%d", base, suffix)
		if len(alt) > maxLen {
			alt = alt[:maxLen]
		}
		if _, dup := used[alt]; !dup {
			return alt
		}
	}
}

func createESCollectionWithIndexes(st *store.Store, name string, indexes []collections.IndexDefinition) (*collections.Collection, bool, error) {
	mgr := st.Manager()
	if mgr == nil {
		return nil, false, errors.New("collection manager is unavailable")
	}
	if col, err := mgr.OpenCollection(name); err == nil && col != nil {
		return col, true, nil
	}
	meta := &collections.CollectionMeta{
		Name: name,
		Options: collections.CollectionOptions{
			AllowArrayValuesInIndex: true,
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		Indexes: indexes,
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
		if col, openErr := mgr.OpenCollection(name); openErr == nil && col != nil {
			return col, true, nil
		}
		return nil, false, fmt.Errorf("create es collection %q: %w", name, err)
	}
	col, err := mgr.OpenCollection(name)
	if err != nil {
		return nil, false, fmt.Errorf("open es collection %q: %w", name, err)
	}
	return col, false, nil
}

type indexScanPlan struct {
	indexName    string
	opts         collections.IndexRangeOptions
	empty        bool
	exactCovered bool
	priority     int // higher is preferred: 3 = exact term, 2 = bounded range, 1 = half-bounded range
}

const (
	indexedFetchChunkSize        = 256
	maxExactCoveredIndexCountCap = 5_000_000
)

var (
	minInt64Rat = new(big.Rat).SetInt64(math.MinInt64)
	maxInt64Rat = new(big.Rat).SetInt64(math.MaxInt64)
)

func siftUpMaxBytesHeap(h [][]byte, i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if bytes.Compare(h[i], h[parent]) <= 0 {
			break
		}
		h[i], h[parent] = h[parent], h[i]
		i = parent
	}
}

func siftDownMaxBytesHeap(h [][]byte, i int) {
	n := len(h)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		largest := left
		if right := left + 1; right < n && bytes.Compare(h[right], h[left]) > 0 {
			largest = right
		}
		if bytes.Compare(h[i], h[largest]) >= 0 {
			break
		}
		h[i], h[largest] = h[largest], h[i]
		i = largest
	}
}

// tryIndexedESCustomQuery executes filter-only queries on custom ES collections
// using native TreeDB collection secondary indexes whenever a required clause
// matches an indexed field. Returns handled=false when no compatible index plan
// exists (e.g., unmapped field or >int64 big.Rat bound), so the caller falls
// back cleanly to the exact full scan path.
//
// When plan.exactCovered && maxDecodeHits > 0, it maintains only a fixed-size
// max-heap of the lexicographically smallest maxDecodeHits document IDs so
// large range/term scans avoid allocating or sorting all matching hits, and
// returns totalOverride > 0 with the exact matched count.
func tryIndexedESCustomQuery(
	col *collections.Collection,
	indexName string,
	maxDecodeHits int,
	exactCountCap int,
	clause *QueryClause,
) ([]internalHit, int, bool, bool, error) {
	if col == nil || clause == nil || clause.Kind == QueryMatchAll {
		return nil, 0, false, false, nil
	}
	plan, ok := buildIndexScanPlan(col, clause)
	if !ok {
		return nil, 0, false, false, nil
	}
	if plan.empty {
		return nil, 0, false, true, nil
	}

	if plan.exactCovered && maxDecodeHits > 0 {
		countCap := exactCountCap
		if countCap <= 0 || countCap > maxExactCoveredIndexCountCap {
			countCap = maxExactCoveredIndexCountCap
		}
		if countCap < maxDecodeHits {
			countCap = maxDecodeHits
		}
		// When track_total_hits is false or bounded by an integer cap, preserve
		// deterministic secondary-index scan order so early termination never
		// duplicates or omits hits across from/size pages when index order
		// differs from primary-key ID order.
		preserveScanOrder := countCap < maxExactCoveredIndexCountCap

		// ScanIndexRange already deduplicates document IDs for multi-key /
		// AllowArrayValuesInIndex collections. When scanning exhaustively
		// (preserveScanOrder == false), maintain a fixed-K max-heap of the
		// lexicographically smallest IDs so topHeap[0] is the largest ID in
		// the current top-K window; all larger IDs only increment totalCount
		// with zero allocations.
		selectedIDs := make([][]byte, 0, min(maxDecodeHits, 64))
		totalCount := 0
		truncated := false

		scanOpts := plan.opts
		scanOpts.BorrowIDs = true
		_, err := col.ScanIndexRange(plan.indexName, scanOpts, func(id []byte) (bool, error) {
			if totalCount >= countCap {
				truncated = true
				return false, nil
			}
			totalCount++
			if preserveScanOrder {
				if len(selectedIDs) < maxDecodeHits {
					selectedIDs = append(selectedIDs, bytes.Clone(id))
				}
				return true, nil
			}
			if len(selectedIDs) < maxDecodeHits {
				selectedIDs = append(selectedIDs, bytes.Clone(id))
				siftUpMaxBytesHeap(selectedIDs, len(selectedIDs)-1)
				return true, nil
			}
			if bytes.Compare(id, selectedIDs[0]) < 0 {
				selectedIDs[0] = append(selectedIDs[0][:0], id...)
				siftDownMaxBytesHeap(selectedIDs, 0)
			}
			return true, nil
		})
		if err != nil {
			return nil, 0, false, false, err
		}
		if totalCount == 0 {
			return nil, 0, truncated, true, nil
		}

		if !preserveScanOrder {
			sort.Slice(selectedIDs, func(i, j int) bool {
				return bytes.Compare(selectedIDs[i], selectedIDs[j]) < 0
			})
		}

		view, err := col.OpenCollectionReadView()
		if err != nil {
			return nil, 0, false, false, err
		}
		defer view.Close()

		out := make([]internalHit, 0, len(selectedIDs))
		for start := 0; start < len(selectedIDs); start += indexedFetchChunkSize {
			end := start + indexedFetchChunkSize
			if end > len(selectedIDs) {
				end = len(selectedIDs)
			}
			fetched, fErr := view.FetchDocumentsByID(selectedIDs[start:end], collections.DocumentFetchOptions{})
			if fErr != nil {
				return nil, 0, false, false, fErr
			}
			if mErr := doccodec.MaterializeFetchResults(col, fetched.Results); mErr != nil {
				return nil, 0, false, false, mErr
			}
			for _, fr := range fetched.Results {
				if !fr.Found || len(fr.Document) == 0 {
					continue
				}
				decoded, dErr := decodeLosslessSourceMap(fr.Document)
				if dErr != nil {
					continue
				}
				scanOrd := 0
				if preserveScanOrder {
					scanOrd = len(out) + 1
				}
				out = append(out, internalHit{
					Index:     indexName,
					ID:        string(fr.ID),
					Score:     1.0,
					ScanOrder: scanOrd,
					Source:    decoded,
				})
			}
		}
		return out, totalCount, truncated, true, nil
	}

	candidateIDs := make([][]byte, 0, 64)
	truncated := false

	_, err := col.ScanIndexRange(plan.indexName, plan.opts, func(id []byte) (bool, error) {
		if len(candidateIDs) >= maxScanDocsCap {
			truncated = true
			return false, nil
		}
		candidateIDs = append(candidateIDs, bytes.Clone(id))
		return true, nil
	})
	if err != nil {
		return nil, 0, false, false, err
	}
	if len(candidateIDs) == 0 {
		return nil, 0, truncated, true, nil
	}

	// Sort candidate IDs in ascending primary-key order so the first
	// maxDecodeHits matching documents match handleSearch's deterministic tie
	// breaking (Score desc, Index asc, ID asc) and we only decode Sources for
	// hits that can appear on the requested page.
	sort.Slice(candidateIDs, func(i, j int) bool {
		return bytes.Compare(candidateIDs[i], candidateIDs[j]) < 0
	})

	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, 0, false, false, err
	}
	defer view.Close()

	if plan.exactCovered {
		out := make([]internalHit, 0, len(candidateIDs))
		for start := 0; start < len(candidateIDs); start += indexedFetchChunkSize {
			end := start + indexedFetchChunkSize
			if end > len(candidateIDs) {
				end = len(candidateIDs)
			}
			fetched, fErr := view.FetchDocumentsByID(candidateIDs[start:end], collections.DocumentFetchOptions{})
			if fErr != nil {
				return nil, 0, false, false, fErr
			}
			if mErr := doccodec.MaterializeFetchResults(col, fetched.Results); mErr != nil {
				return nil, 0, false, false, mErr
			}
			for _, fr := range fetched.Results {
				if !fr.Found || len(fr.Document) == 0 {
					continue
				}
				decoded, dErr := decodeLosslessSourceMap(fr.Document)
				if dErr != nil {
					continue
				}
				out = append(out, internalHit{
					Index:  indexName,
					ID:     string(fr.ID),
					Score:  1.0,
					Source: decoded,
				})
			}
		}
		return out, 0, truncated, true, nil
	}

	out := make([]internalHit, 0, min(len(candidateIDs), 64))
	for start := 0; start < len(candidateIDs); start += indexedFetchChunkSize {
		end := start + indexedFetchChunkSize
		if end > len(candidateIDs) {
			end = len(candidateIDs)
		}
		fetched, fErr := view.FetchDocumentsByID(candidateIDs[start:end], collections.DocumentFetchOptions{})
		if fErr != nil {
			return nil, 0, false, false, fErr
		}
		if mErr := doccodec.MaterializeFetchResults(col, fetched.Results); mErr != nil {
			return nil, 0, false, false, mErr
		}
		for _, fr := range fetched.Results {
			if !fr.Found || len(fr.Document) == 0 {
				continue
			}
			raw := fr.Document
			if matched, handled := rawJSONMatchesFilterClause(raw, clause); handled {
				if !matched {
					continue
				}
				var m map[string]any
				if maxDecodeHits <= 0 || len(out) < maxDecodeHits {
					decoded, dErr := decodeLosslessSourceMap(raw)
					if dErr != nil {
						continue
					}
					m = decoded
				}
				out = append(out, internalHit{
					Index:  indexName,
					ID:     string(fr.ID),
					Score:  1.0,
					Source: m,
				})
				continue
			}
			if !rawJSONMatchesBoolPreFilters(raw, clause) {
				continue
			}
			m, dErr := decodeLosslessSourceMap(raw)
			if dErr != nil {
				continue
			}
			if !matchesFilterClause(m, clause) {
				continue
			}
			if maxDecodeHits > 0 && len(out) >= maxDecodeHits {
				m = nil
			}
			out = append(out, internalHit{
				Index:  indexName,
				ID:     string(fr.ID),
				Score:  1.0,
				Source: m,
			})
		}
	}
	return out, 0, truncated, true, nil
}

func buildIndexScanPlan(col *collections.Collection, clause *QueryClause) (indexScanPlan, bool) {
	indexes := col.MetaView().Indexes
	if len(indexes) == 0 {
		return indexScanPlan{}, false
	}
	byField := make(map[string]collections.IndexDefinition, len(indexes))
	for _, idx := range indexes {
		if idx.Field != "" {
			if _, exists := byField[idx.Field]; !exists {
				byField[idx.Field] = idx
			}
		}
	}

	drivers := collectIndexableDriverClauses(clause)
	var best indexScanPlan
	found := false

	for _, drv := range drivers {
		switch drv.Kind {
		case QueryTerm:
			idx, ok := byField[drv.Field]
			if !ok {
				continue
			}
			opts, ok := termIndexOptions(drv.Value, idx.ValueType)
			if !ok {
				continue
			}
			cand := indexScanPlan{
				indexName:    idx.Name,
				opts:         opts,
				exactCovered: idx.ValueType != collections.IndexValueDouble && isSingleDrivingClause(clause, drv),
				priority:     3,
			}
			if !found || cand.priority > best.priority {
				best = cand
				found = true
			}

		case QueryRange:
			if drv.Range == nil {
				continue
			}
			idx, ok := byField[drv.Range.Field]
			if !ok {
				continue
			}
			var (
				opts  collections.IndexRangeOptions
				empty bool
				exact bool
			)
			switch idx.ValueType {
			case collections.IndexValueInt64:
				opts, empty, ok = int64RangeOptions(drv.Range)
				exact = ok
			case collections.IndexValueDouble:
				opts, empty, ok = doubleRangeOptions(drv.Range)
				// Stored JSON decimals round to float64 in double indexes (e.g.
				// 0.99999999999999999 rounds to 1.0), so double ranges must stay
				// on the verified path for exact big.Rat comparison.
				exact = false
			case collections.IndexValueString:
				opts, empty, ok = stringRangeOptions(drv.Range)
				exact = ok
			default:
				ok = false
			}
			if !ok {
				continue
			}
			prio := 1
			if !opts.Lower.Unbounded && !opts.Upper.Unbounded {
				prio = 2
			}
			if empty {
				return indexScanPlan{indexName: idx.Name, empty: true, priority: 4}, true
			}
			cand := indexScanPlan{
				indexName:    idx.Name,
				opts:         opts,
				exactCovered: exact && isSingleDrivingClause(clause, drv),
				priority:     prio,
			}
			if !found || cand.priority > best.priority {
				best = cand
				found = true
			}
		}
	}
	return best, found
}

func isSingleDrivingClause(root, drv *QueryClause) bool {
	if root == nil || drv == nil {
		return false
	}
	switch root.Kind {
	case QueryRange, QueryTerm:
		return root == drv
	case QueryBool:
		if root.Bool == nil {
			return false
		}
		if len(root.Bool.Must)+len(root.Bool.Filter) != 1 ||
			len(root.Bool.MustNot) != 0 ||
			len(root.Bool.Should) != 0 {
			return false
		}
		if len(root.Bool.Must) == 1 {
			return root.Bool.Must[0] == drv
		}
		return root.Bool.Filter[0] == drv
	default:
		return false
	}
}

func collectIndexableDriverClauses(c *QueryClause) []*QueryClause {
	if c == nil {
		return nil
	}
	switch c.Kind {
	case QueryRange, QueryTerm:
		return []*QueryClause{c}
	case QueryBool:
		if c.Bool == nil {
			return nil
		}
		out := make([]*QueryClause, 0, len(c.Bool.Filter)+len(c.Bool.Must))
		for _, f := range c.Bool.Filter {
			if f != nil && (f.Kind == QueryRange || f.Kind == QueryTerm) {
				out = append(out, f)
			}
		}
		for _, m := range c.Bool.Must {
			if m != nil && (m.Kind == QueryRange || m.Kind == QueryTerm) {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func termIndexOptions(val any, vt collections.IndexValueType) (collections.IndexRangeOptions, bool) {
	var encodedVal any
	switch vt {
	case collections.IndexValueString:
		s, ok := val.(string)
		if !ok {
			return collections.IndexRangeOptions{}, false
		}
		encodedVal = s
	case collections.IndexValueBool:
		b, ok := val.(bool)
		if !ok {
			return collections.IndexRangeOptions{}, false
		}
		encodedVal = b
	case collections.IndexValueInt64:
		if _, isStr := val.(string); isStr {
			return collections.IndexRangeOptions{}, false
		}
		i64, ok := parseInt64Scalar(val)
		if !ok {
			return collections.IndexRangeOptions{}, false
		}
		encodedVal = i64
	case collections.IndexValueDouble:
		if _, isStr := val.(string); isStr {
			return collections.IndexRangeOptions{}, false
		}
		if _, isBool := val.(bool); isBool {
			return collections.IndexRangeOptions{}, false
		}
		r, ok := toBigRat(val)
		if !ok {
			return collections.IndexRangeOptions{}, false
		}
		f, exact := r.Float64()
		if !exact || math.IsNaN(f) || math.IsInf(f, 0) {
			return collections.IndexRangeOptions{}, false
		}
		encodedVal = f
	default:
		return collections.IndexRangeOptions{}, false
	}
	return collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Value: encodedVal, Inclusive: true},
		Upper: collections.IndexRangeBound{Value: encodedVal, Inclusive: true},
	}, true
}

func int64RangeOptions(rb *RangeBound) (collections.IndexRangeOptions, bool, bool) {
	if rb == nil || (!rb.HasGT && !rb.HasGTE && !rb.HasLT && !rb.HasLTE) {
		return collections.IndexRangeOptions{}, false, false
	}
	var (
		hasLower bool
		lowerVal int64
		hasUpper bool
		upperVal int64
	)

	applyLower := func(v int64) {
		if !hasLower || v > lowerVal {
			lowerVal = v
			hasLower = true
		}
	}
	applyUpper := func(v int64) {
		if !hasUpper || v < upperVal {
			upperVal = v
			hasUpper = true
		}
	}

	if rb.HasGTE {
		r, ok := rangeBoundToInt64InRangeRat(rb.GTE, rb.parsedGTE)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		_, ceil, _ := ratFloorCeilInt64(r)
		applyLower(ceil)
	}
	if rb.HasGT {
		r, ok := rangeBoundToInt64InRangeRat(rb.GT, rb.parsedGT)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		_, ceil, exactInt := ratFloorCeilInt64(r)
		if exactInt {
			if ceil == math.MaxInt64 {
				// Avoid int64 overflow; fall back to exact big.Rat scan.
				return collections.IndexRangeOptions{}, false, false
			}
			applyLower(ceil + 1)
		} else {
			applyLower(ceil)
		}
	}
	if rb.HasLTE {
		r, ok := rangeBoundToInt64InRangeRat(rb.LTE, rb.parsedLTE)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		floor, _, _ := ratFloorCeilInt64(r)
		applyUpper(floor)
	}
	if rb.HasLT {
		r, ok := rangeBoundToInt64InRangeRat(rb.LT, rb.parsedLT)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		floor, _, exactInt := ratFloorCeilInt64(r)
		if exactInt {
			if floor == math.MinInt64 {
				// Avoid int64 underflow; fall back to exact big.Rat scan.
				return collections.IndexRangeOptions{}, false, false
			}
			applyUpper(floor - 1)
		} else {
			applyUpper(floor)
		}
	}

	if hasLower && hasUpper && lowerVal > upperVal {
		return collections.IndexRangeOptions{}, true, true
	}

	var opts collections.IndexRangeOptions
	if hasLower {
		opts.Lower = collections.IndexRangeBound{Value: lowerVal, Inclusive: true}
	} else {
		opts.Lower = collections.IndexRangeBound{Unbounded: true}
	}
	if hasUpper {
		opts.Upper = collections.IndexRangeBound{Value: upperVal, Inclusive: true}
	} else {
		opts.Upper = collections.IndexRangeBound{Unbounded: true}
	}
	return opts, false, true
}

func rangeBoundToInt64InRangeRat(raw any, parsed parsedRangeScalar) (*big.Rat, bool) {
	var r *big.Rat
	if parsed.parsed && parsed.rat != nil {
		r = parsed.rat
	} else {
		var ok bool
		r, ok = toBigRatForRange(raw)
		if !ok {
			return nil, false
		}
	}
	if r.Cmp(minInt64Rat) < 0 || r.Cmp(maxInt64Rat) > 0 {
		return nil, false
	}
	return r, true
}

// ratFloorCeilInt64 computes floor(r), ceil(r), and whether r is an exact
// integer for any r in [math.MinInt64, math.MaxInt64].
func ratFloorCeilInt64(r *big.Rat) (floor int64, ceil int64, exactInt bool) {
	q, rem := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	qi := q.Int64()
	sign := rem.Sign()
	switch {
	case sign == 0:
		return qi, qi, true
	case sign > 0:
		return qi, qi + 1, false
	default:
		return qi - 1, qi, false
	}
}

func doubleRangeOptions(rb *RangeBound) (collections.IndexRangeOptions, bool, bool) {
	if rb == nil || (!rb.HasGT && !rb.HasGTE && !rb.HasLT && !rb.HasLTE) {
		return collections.IndexRangeOptions{}, false, false
	}
	var (
		hasLower bool
		lowerVal float64
		lowerInc bool
		hasUpper bool
		upperVal float64
		upperInc bool
	)

	applyLower := func(v float64, inc bool) {
		if !hasLower || v > lowerVal || (v == lowerVal && !inc && lowerInc) {
			lowerVal = v
			lowerInc = inc
			hasLower = true
		}
	}
	applyUpper := func(v float64, inc bool) {
		if !hasUpper || v < upperVal || (v == upperVal && !inc && upperInc) {
			upperVal = v
			upperInc = inc
			hasUpper = true
		}
	}

	toFiniteFloat := func(raw any, parsed parsedRangeScalar) (float64, bool, bool) {
		var r *big.Rat
		if parsed.parsed && parsed.rat != nil {
			r = parsed.rat
		} else {
			var ok bool
			r, ok = toBigRatForRange(raw)
			if !ok {
				return 0, false, false
			}
		}
		f, exact := r.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false, false
		}
		return f, exact, true
	}

	if rb.HasGTE {
		f, exact, ok := toFiniteFloat(rb.GTE, rb.parsedGTE)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		if !exact {
			f = math.Nextafter(f, math.Inf(-1))
		}
		applyLower(f, true)
	}
	if rb.HasGT {
		f, exact, ok := toFiniteFloat(rb.GT, rb.parsedGT)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		if !exact {
			f = math.Nextafter(f, math.Inf(-1))
		}
		// Keep the boundary key inclusive in the index scan because a stored
		// decimal slightly above f (e.g. 1.00000000000000001) rounds to f in
		// float64; the exact big.Rat post-filter enforces strict inequality.
		applyLower(f, true)
	}
	if rb.HasLTE {
		f, exact, ok := toFiniteFloat(rb.LTE, rb.parsedLTE)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		if !exact {
			f = math.Nextafter(f, math.Inf(1))
		}
		applyUpper(f, true)
	}
	if rb.HasLT {
		f, exact, ok := toFiniteFloat(rb.LT, rb.parsedLT)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		if !exact {
			f = math.Nextafter(f, math.Inf(1))
		}
		// Keep the boundary key inclusive in the index scan because a stored
		// decimal slightly below f (e.g. 0.99999999999999999) rounds to f in
		// float64; the exact big.Rat post-filter enforces strict inequality.
		applyUpper(f, true)
	}

	if hasLower && hasUpper && lowerVal > upperVal {
		return collections.IndexRangeOptions{}, true, true
	}

	var opts collections.IndexRangeOptions
	if hasLower {
		opts.Lower = collections.IndexRangeBound{Value: lowerVal, Inclusive: lowerInc}
	} else {
		opts.Lower = collections.IndexRangeBound{Unbounded: true}
	}
	if hasUpper {
		opts.Upper = collections.IndexRangeBound{Value: upperVal, Inclusive: upperInc}
	} else {
		opts.Upper = collections.IndexRangeBound{Unbounded: true}
	}
	return opts, false, true
}

func stringRangeOptions(rb *RangeBound) (collections.IndexRangeOptions, bool, bool) {
	if rb == nil || (!rb.HasGT && !rb.HasGTE && !rb.HasLT && !rb.HasLTE) {
		return collections.IndexRangeOptions{}, false, false
	}
	var (
		hasLower bool
		lowerVal string
		lowerInc bool
		hasUpper bool
		upperVal string
		upperInc bool
	)

	extractPlainString := func(raw any, parsed parsedRangeScalar) (string, bool) {
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		// Avoid lexicographic index scan if the string parses as a timestamp or
		// numeric range bound where semantic ordering may differ from byte order.
		if parsed.parsed && (parsed.hasTime || parsed.rat != nil) {
			return "", false
		}
		if !parsed.parsed {
			if _, ok := toTime(s); ok {
				return "", false
			}
			if _, ok := toBigRatForRange(s); ok {
				return "", false
			}
		}
		return s, true
	}

	applyLower := func(v string, inc bool) {
		if !hasLower || v > lowerVal || (v == lowerVal && !inc && lowerInc) {
			lowerVal = v
			lowerInc = inc
			hasLower = true
		}
	}
	applyUpper := func(v string, inc bool) {
		if !hasUpper || v < upperVal || (v == upperVal && !inc && upperInc) {
			upperVal = v
			upperInc = inc
			hasUpper = true
		}
	}

	if rb.HasGTE {
		s, ok := extractPlainString(rb.GTE, rb.parsedGTE)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		applyLower(s, true)
	}
	if rb.HasGT {
		s, ok := extractPlainString(rb.GT, rb.parsedGT)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		applyLower(s, false)
	}
	if rb.HasLTE {
		s, ok := extractPlainString(rb.LTE, rb.parsedLTE)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		applyUpper(s, true)
	}
	if rb.HasLT {
		s, ok := extractPlainString(rb.LT, rb.parsedLT)
		if !ok {
			return collections.IndexRangeOptions{}, false, false
		}
		applyUpper(s, false)
	}

	if hasLower && hasUpper && (lowerVal > upperVal || (lowerVal == upperVal && (!lowerInc || !upperInc))) {
		return collections.IndexRangeOptions{}, true, true
	}

	var opts collections.IndexRangeOptions
	if hasLower {
		opts.Lower = collections.IndexRangeBound{Value: lowerVal, Inclusive: lowerInc}
	} else {
		opts.Lower = collections.IndexRangeBound{Unbounded: true}
	}
	if hasUpper {
		opts.Upper = collections.IndexRangeBound{Value: upperVal, Inclusive: upperInc}
	} else {
		opts.Upper = collections.IndexRangeBound{Unbounded: true}
	}
	return opts, false, true
}
