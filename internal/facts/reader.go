package facts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultMaxFactFileBytes caps a single facts input file size (128 MiB).
	DefaultMaxFactFileBytes int64 = 128 << 20
	// DefaultNamespace is used when SyncOptions.Namespace is empty.
	DefaultNamespace = "default"
)

var (
	// ErrUnsupportedFormat is returned when a facts file extension is not recognized.
	ErrUnsupportedFormat = errors.New("facts: unsupported file format")
	// ErrFileTooLarge is returned when an input file exceeds MaxBytes.
	ErrFileTooLarge = errors.New("facts: file exceeds maximum size limit")
	// ErrUnsafeSQL is returned when a .sql dump contains disallowed statements.
	ErrUnsafeSQL = errors.New("facts: unsafe SQL statement blocked")
)

// Format identifies a supported structured facts input format.
type Format string

const (
	FormatCSV    Format = "csv"
	FormatTSV    Format = "tsv"
	FormatJSONL  Format = "jsonl"
	FormatXLSX   Format = "xlsx"
	FormatSQL    Format = "sql"
	FormatSQLite Format = "sqlite"
)

// Field represents one attribute-value pair within a structured row.
type Field struct {
	Attr  string
	Value string
}

// Row represents one structured input record yielded by a format reader.
type Row struct {
	RowNum    int
	SubjectID string
	Fields    []Field
}

// FactDoc is one EAV (Entity-Attribute-Value) document persisted in TreeDB's
// ColFacts collection.
type FactDoc struct {
	ID        string   `json:"id"`
	RowKey    string   `json:"row_key"`
	Namespace string   `json:"namespace"`
	Source    string   `json:"source"`
	SubjectID string   `json:"subject_id"`
	Attr      string   `json:"attr"`
	Value     string   `json:"value"`
	ValueNum  *float64 `json:"value_num,omitempty"`
	RowNum    int      `json:"row_num,omitempty"`
	UpdatedAt int64    `json:"updated_at,omitempty"`
}

// DetectFormat determines the facts format from a file path extension.
func DetectFormat(path string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(filepath.Ext(path))) {
	case ".csv":
		return FormatCSV, nil
	case ".tsv":
		return FormatTSV, nil
	case ".jsonl", ".ndjson":
		return FormatJSONL, nil
	case ".xlsx":
		return FormatXLSX, nil
	case ".sql":
		return FormatSQL, nil
	case ".sqlite", ".sqlite3", ".db":
		return FormatSQLite, nil
	default:
		return "", fmt.Errorf("%w: %q (supported: .csv, .tsv, .jsonl, .ndjson, .xlsx, .sql)", ErrUnsupportedFormat, filepath.Ext(path))
	}
}

// openAndHashFile opens path once as a regular file, enforces maxBytes, and
// returns its SHA-256 hex digest along with the raw bytes for text formats
// (or nil bytes when readBody is false, e.g. for .xlsx where the bounded ZIP
// reader reads the file directly).
func openAndHashFile(ctx context.Context, path string, maxBytes int64, readBody bool) (shaHex string, body []byte, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFactFileBytes
	}

	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("facts: %q is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return "", nil, fmt.Errorf("%w: %q is %d bytes (limit %d)", ErrFileTooLarge, path, info.Size(), maxBytes)
	}

	h := sha256.New()
	lr := io.LimitReader(f, maxBytes+1)
	if readBody {
		var buf bytes.Buffer
		if info.Size() > 0 && info.Size() <= maxBytes {
			buf.Grow(int(info.Size()))
		}
		n, copyErr := io.Copy(io.MultiWriter(&buf, h), lr)
		if copyErr != nil {
			return "", nil, copyErr
		}
		if n > maxBytes {
			return "", nil, fmt.Errorf("%w: %q exceeded %d bytes while reading", ErrFileTooLarge, path, maxBytes)
		}
		return hex.EncodeToString(h.Sum(nil)), buf.Bytes(), nil
	}

	n, copyErr := io.Copy(h, lr)
	if copyErr != nil {
		return "", nil, copyErr
	}
	if n > maxBytes {
		return "", nil, fmt.Errorf("%w: %q exceeded %d bytes while hashing", ErrFileTooLarge, path, maxBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), nil, nil
}

// resolveSubjectID picks the row's subject_id from keyColumn (exact then
// case-insensitive match) or falls back to "row_<rowNum>".
func resolveSubjectID(fields []Field, keyColumn string, rowNum int) string {
	key := strings.TrimSpace(keyColumn)
	if key != "" {
		for _, f := range fields {
			if f.Attr == key && f.Value != "" {
				return f.Value
			}
		}
		for _, f := range fields {
			if strings.EqualFold(f.Attr, key) && f.Value != "" {
				return f.Value
			}
		}
	}
	return fmt.Sprintf("row_%d", rowNum)
}

// parseOptionalFloat64 parses a finite base-10/scientific float64 from raw,
// returning nil for non-numeric, empty, NaN, or Inf strings so non-numeric
// facts omit value_num and never pollute the TreeDB double index with 0.0.
func parseOptionalFloat64(raw string) *float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func stripUTF8BOM(s string) string {
	return strings.TrimPrefix(s, "\xef\xbb\xbf")
}

func normalizeHeaderName(raw string, colIdx int) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return fmt.Sprintf("col_%d", colIdx+1)
	}
	return h
}
