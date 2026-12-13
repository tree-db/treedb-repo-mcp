package facts

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/zeebo/xxh3"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const factWriteBatchSize = 512

// SyncOptions configures structured facts ingestion into TreeDB ColFacts.
type SyncOptions struct {
	Path      string
	Namespace string
	Source    string
	KeyColumn string
	Table     string
	MaxBytes  int64
	Force     bool
	Logf      func(format string, a ...any)
}

// SyncStats reports work done by one SyncFacts invocation.
type SyncStats struct {
	Source        string `json:"source"`
	Namespace     string `json:"namespace"`
	Format        string `json:"format,omitempty"`
	Skipped       bool   `json:"skipped,omitempty"`
	RowsRead      int    `json:"rows_read"`
	RowsChanged   int    `json:"rows_changed"`
	RowsUnchanged int    `json:"rows_unchanged"`
	RowsDeleted   int    `json:"rows_deleted"`
	FactsWritten  int    `json:"facts_written"`
	FactsDeleted  int    `json:"facts_deleted"`
}

type rowHashEntry struct {
	K string `json:"k"`
	H uint64 `json:"h"`
}

type sourceMetaDoc struct {
	ID        string         `json:"id"`
	Namespace string         `json:"namespace"`
	Source    string         `json:"source"`
	FileSHA   string         `json:"file_sha"`
	KeyColumn string         `json:"key_column,omitempty"`
	Table     string         `json:"table,omitempty"`
	Rows      []rowHashEntry `json:"rows,omitempty"`
	UpdatedAt int64          `json:"updated_at"`
}

type loadedSourceMeta struct {
	FileSHA   string
	KeyColumn string
	Table     string
	RowHashes map[string]uint64
}

// RowKey returns the deterministic TreeDB row_key for (namespace, source, subjectID).
func RowKey(namespace, source, subjectID string) string {
	return store.EncodeParentID(namespace + "\x00" + source + "\x00" + subjectID)
}

// FactID returns the deterministic TreeDB document ID for one attribute fact.
func FactID(rowKey, attr string) string {
	return rowKey + ":" + store.EncodeParentID(attr)
}

// SyncFacts ingests one structured facts file into st.Facts with file-level
// SHA-256 skip, per-row xxh3 diffing stored in st.FactsMeta, and atomic
// stale-fact withdrawal via FindByIndexValue("row_key", rowKey) + DeleteBatch.
func SyncFacts(ctx context.Context, st *store.Store, opts SyncOptions) (SyncStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SyncStats{}, err
	}
	if st == nil || st.Facts == nil || st.FactsMeta == nil {
		return SyncStats{}, errors.New("facts: store or facts collections unavailable")
	}
	if st.ReadOnly() {
		return SyncStats{}, errors.New("facts: cannot ingest into read-only store")
	}

	rawPath := strings.TrimSpace(opts.Path)
	if rawPath == "" {
		return SyncStats{}, errors.New("facts: path is required")
	}
	format, err := DetectFormat(rawPath)
	if err != nil {
		return SyncStats{}, err
	}
	if format == FormatSQLite {
		return SyncStats{}, readSQLite(ctx, rawPath, opts.Table, opts.KeyColumn, nil)
	}

	ns := strings.TrimSpace(opts.Namespace)
	if ns == "" {
		ns = DefaultNamespace
	}
	source := strings.TrimSpace(opts.Source)
	if source == "" {
		source = filepath.ToSlash(filepath.Clean(rawPath))
	}
	stats := SyncStats{
		Source:    source,
		Namespace: ns,
		Format:    string(format),
	}

	readBody := format != FormatXLSX
	fileSHA, rawData, err := openAndHashFile(ctx, rawPath, opts.MaxBytes, readBody)
	if err != nil {
		return stats, err
	}

	metaID := "source:" + store.EncodeParentID(ns+"\x00"+source)
	prevMeta, hasPrev, err := loadSourceMeta(st, metaID)
	if err != nil {
		return stats, fmt.Errorf("facts: load source meta: %w", err)
	}

	if !opts.Force && hasPrev &&
		prevMeta.FileSHA == fileSHA &&
		prevMeta.KeyColumn == strings.TrimSpace(opts.KeyColumn) &&
		prevMeta.Table == strings.TrimSpace(opts.Table) {
		stats.Skipped = true
		return stats, nil
	}

	nowUnix := time.Now().UTC().Unix()
	newRowHashes := make(map[string]uint64, len(prevMeta.RowHashes))
	seenInSync := make(map[string]struct{})

	pendingIDs := make([][]byte, 0, factWriteBatchSize)
	pendingDocs := make([][]byte, 0, factWriteBatchSize)

	flushInserts := func() error {
		if len(pendingIDs) == 0 {
			return nil
		}
		if _, err := doccodec.InsertBatchJSON(st.Facts, pendingIDs, pendingDocs); err != nil {
			return err
		}
		stats.FactsWritten += len(pendingIDs)
		pendingIDs = pendingIDs[:0]
		pendingDocs = pendingDocs[:0]
		return nil
	}

	withdrawRow := func(rowKey string) error {
		oldIDs, fErr := st.Facts.FindByIndexValue("row_key", rowKey)
		if fErr != nil {
			return fErr
		}
		if len(oldIDs) == 0 {
			return nil
		}
		if _, dErr := st.Facts.DeleteBatch(oldIDs); dErr != nil {
			return dErr
		}
		stats.FactsDeleted += len(oldIDs)
		return nil
	}

	emitRow := func(row Row) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		stats.RowsRead++
		rk := RowKey(ns, source, row.SubjectID)
		rh := hashRow(row.SubjectID, row.Fields)

		_, alreadySeen := seenInSync[rk]
		oldHash, existed := prevMeta.RowHashes[rk]
		newRowHashes[rk] = rh

		if !opts.Force && !alreadySeen && existed && oldHash == rh {
			stats.RowsUnchanged++
			seenInSync[rk] = struct{}{}
			return nil
		}

		// Flush pending inserts before withdrawing if this row_key appeared
		// earlier in the same input file so FindByIndexValue sees prior writes.
		if alreadySeen {
			if err := flushInserts(); err != nil {
				return err
			}
			if err := withdrawRow(rk); err != nil {
				return err
			}
		} else if existed {
			if err := withdrawRow(rk); err != nil {
				return err
			}
		}

		seenInSync[rk] = struct{}{}
		stats.RowsChanged++

		// Deduplicate duplicate attribute names within a single row (last wins)
		// so InsertBatchJSON never receives duplicate document IDs.
		attrOrder := make([]string, 0, len(row.Fields))
		attrVals := make(map[string]string, len(row.Fields))
		for _, f := range row.Fields {
			if _, ok := attrVals[f.Attr]; !ok {
				attrOrder = append(attrOrder, f.Attr)
			}
			attrVals[f.Attr] = f.Value
		}

		for _, attr := range attrOrder {
			val := attrVals[attr]
			docID := FactID(rk, attr)
			doc := FactDoc{
				ID:        docID,
				RowKey:    rk,
				Namespace: ns,
				Source:    source,
				SubjectID: row.SubjectID,
				Attr:      attr,
				Value:     val,
				ValueNum:  parseOptionalFloat64(val),
				RowNum:    row.RowNum,
				UpdatedAt: nowUnix,
			}
			raw, mErr := jsoncodec.Marshal(doc)
			if mErr != nil {
				return fmt.Errorf("facts: marshal fact %q: %w", docID, mErr)
			}
			pendingIDs = append(pendingIDs, []byte(docID))
			pendingDocs = append(pendingDocs, raw)
			if len(pendingIDs) >= factWriteBatchSize {
				if err := flushInserts(); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// Parse and validate the entire input source before performing any
	// destructive withdrawals or inserts so a malformed row or rejected SQL
	// statement mid-file can never leave facts inconsistent with prevMeta.
	var parsedRows []Row
	collectRow := func(row Row) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		parsedRows = append(parsedRows, row)
		return nil
	}

	var readErr error
	switch format {
	case FormatCSV:
		readErr = readDelimited(ctx, rawData, ',', opts.KeyColumn, collectRow)
	case FormatTSV:
		readErr = readDelimited(ctx, rawData, '\t', opts.KeyColumn, collectRow)
	case FormatJSONL:
		readErr = readJSONL(ctx, rawData, opts.KeyColumn, collectRow)
	case FormatXLSX:
		readErr = readXLSX(ctx, rawPath, opts.MaxBytes, opts.Table, opts.KeyColumn, collectRow)
	case FormatSQL:
		readErr = readSQLDump(ctx, rawData, opts.Table, opts.KeyColumn, collectRow)
	default:
		readErr = fmt.Errorf("%w: %s", ErrUnsupportedFormat, format)
	}
	if readErr != nil {
		return stats, readErr
	}

	for _, row := range parsedRows {
		if err := emitRow(row); err != nil {
			return stats, err
		}
	}

	if err := flushInserts(); err != nil {
		return stats, err
	}

	// Withdraw facts for rows that were deleted since the previous sync.
	for oldRK := range prevMeta.RowHashes {
		if _, stillPresent := newRowHashes[oldRK]; stillPresent {
			continue
		}
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.RowsDeleted++
		if err := withdrawRow(oldRK); err != nil {
			return stats, err
		}
	}

	rowEntries := make([]rowHashEntry, 0, len(newRowHashes))
	for rk, rh := range newRowHashes {
		rowEntries = append(rowEntries, rowHashEntry{K: rk, H: rh})
	}
	metaDoc := sourceMetaDoc{
		ID:        metaID,
		Namespace: ns,
		Source:    source,
		FileSHA:   fileSHA,
		KeyColumn: strings.TrimSpace(opts.KeyColumn),
		Table:     strings.TrimSpace(opts.Table),
		Rows:      rowEntries,
		UpdatedAt: nowUnix,
	}
	rawMeta, err := jsoncodec.Marshal(metaDoc)
	if err != nil {
		return stats, fmt.Errorf("facts: marshal source meta: %w", err)
	}
	if _, err := doccodec.UpsertJSON(st.FactsMeta, []byte(metaID), rawMeta); err != nil {
		return stats, fmt.Errorf("facts: upsert source meta: %w", err)
	}
	if err := st.Facts.Flush(); err != nil {
		return stats, fmt.Errorf("facts: flush facts collection: %w", err)
	}
	if err := st.FactsMeta.Flush(); err != nil {
		return stats, fmt.Errorf("facts: flush facts_meta collection: %w", err)
	}
	return stats, nil
}

func hashRow(subjectID string, fields []Field) uint64 {
	var sb strings.Builder
	sb.WriteString(subjectID)
	sb.WriteByte('\x00')
	for _, f := range fields {
		sb.WriteString(f.Attr)
		sb.WriteByte('=')
		sb.WriteString(f.Value)
		sb.WriteByte('\x1f')
	}
	return xxh3.HashString(sb.String())
}

func loadSourceMeta(st *store.Store, metaID string) (loadedSourceMeta, bool, error) {
	raw, err := doccodec.GetJSON(st.FactsMeta, []byte(metaID))
	if err != nil {
		return loadedSourceMeta{}, false, err
	}
	if len(raw) == 0 {
		return loadedSourceMeta{}, false, nil
	}
	var out loadedSourceMeta
	var scratch []byte
	err = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "file_sha":
			out.FileSHA, fErr = jsoncodec.String(val, dt, &scratch)
		case "key_column":
			out.KeyColumn, fErr = jsoncodec.String(val, dt, &scratch)
		case "table":
			out.Table, fErr = jsoncodec.String(val, dt, &scratch)
		case "rows":
			if dt == jsonparser.Array {
				m := make(map[string]uint64)
				fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return nil
					}
					var k string
					var h uint64
					eErr := jsoncodec.DecodeObject(elem, func(ek, ev []byte, evdt jsonparser.ValueType) error {
						var pErr error
						switch string(ek) {
						case "k":
							k, pErr = jsoncodec.String(ev, evdt, &scratch)
						case "h":
							h, pErr = jsoncodec.Uint64(ev, evdt)
						}
						return pErr
					})
					if eErr != nil {
						return eErr
					}
					if k != "" {
						m[k] = h
					}
					return nil
				})
				if fErr == nil {
					out.RowHashes = m
				}
			}
		}
		return fErr
	})
	if err != nil {
		return loadedSourceMeta{}, false, err
	}
	return out, true, nil
}
