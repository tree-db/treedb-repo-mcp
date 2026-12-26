package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/compress/gzip"
	"github.com/tree-db/compress/zstd"
	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func effectiveFormatOverrides(targetFormat collections.DocumentFormat, userOverrides map[string]collections.DocumentFormat) map[string]collections.DocumentFormat {
	if len(userOverrides) == 0 {
		return nil
	}
	out := make(map[string]collections.DocumentFormat, len(userOverrides))
	for k, v := range userOverrides {
		out[k] = v
	}
	return out
}

type jsonlRewriteTracker struct {
	mu              sync.Mutex
	rewritten       bool
	originalSHA256  string
	rewrittenSHA256 string
	done            chan struct{}
}

func (t *jsonlRewriteTracker) snapshot() (rewritten bool, origSHA, outSHA string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.rewritten, t.originalSHA256, t.rewrittenSHA256
}

func detectStreamCompression(br *bufio.Reader, explicit collections.JSONLCompression) (collections.JSONLCompression, error) {
	if explicit != "" {
		return explicit, nil
	}
	hdr, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return "", err
	}
	if len(hdr) >= 4 && hdr[0] == 0x28 && hdr[1] == 0xB5 && hdr[2] == 0x2F && hdr[3] == 0xFD {
		return collections.JSONLCompressionZstd, nil
	}
	if len(hdr) >= 2 && hdr[0] == 0x1F && hdr[1] == 0x8B {
		return collections.JSONLCompressionGzip, nil
	}
	return collections.JSONLCompressionNone, nil
}

func readFullLineInto(br *bufio.Reader, scratch []byte) ([]byte, []byte, bool, error) {
	scratch = scratch[:0]
	for {
		frag, err := br.ReadSlice('\n')
		scratch = append(scratch, frag...)
		if err == nil {
			n := len(scratch)
			if n > 0 && scratch[n-1] == '\n' {
				n--
			}
			if n > 0 && scratch[n-1] == '\r' {
				n--
			}
			return scratch[:n], scratch, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(scratch) == 0 {
				return nil, scratch, true, nil
			}
			n := len(scratch)
			if n > 0 && scratch[n-1] == '\r' {
				n--
			}
			return scratch[:n], scratch, false, nil
		}
		return nil, scratch, false, err
	}
}

func rewriteCollectionLineForTypedStorage(
	line []byte,
	targetFmt collections.DocumentFormat,
	overrides map[string]collections.DocumentFormat,
	preserveBSON bool,
	preserveTypedStorage bool,
) ([]byte, bool, error) {
	colName, err := jsonparser.GetString(line, "name")
	if err != nil || colName == "" {
		colName, _ = jsonparser.GetString(line, "meta", "name")
	}
	if colName == "" {
		return line, false, nil
	}
	enabled, err := jsonparser.GetBoolean(line, "meta", "options", "column_store", "enabled")
	if err != nil || !enabled {
		return line, false, nil
	}
	retainedPolicy, err := jsonparser.GetString(line, "meta", "options", "column_store", "retained_payload")
	if err != nil || retainedPolicy != string(collections.ColumnRetainedPayloadNonColumn) {
		return line, false, nil
	}

	srcFmtStr, _ := jsonparser.GetString(line, "meta", "options", "document_format")
	srcFmt := collections.DocumentFormat(srcFmtStr)
	if srcFmt == "" {
		srcFmt = collections.DocumentFormatJSON
	}
	effectiveFmt := expectedMigratedFormat(colName, srcFmt, true, targetFmt, overrides, preserveBSON, preserveTypedStorage)
	var wantEncoding string
	switch effectiveFmt {
	case collections.DocumentFormatTemplateV1:
		wantEncoding = string(collections.ColumnRetainedPayloadEncodingTemplateV1)
	case collections.DocumentFormatJSON:
		wantEncoding = string(collections.ColumnRetainedPayloadEncodingJSON)
	default:
		return line, false, nil
	}

	out := line
	changed := false
	curEncoding, _ := jsonparser.GetString(out, "meta", "options", "column_store", "retained_payload_encoding")
	if curEncoding != wantEncoding {
		updated, setErr := jsonparser.Set(out, []byte(strconv.Quote(wantEncoding)), "meta", "options", "column_store", "retained_payload_encoding")
		if setErr != nil {
			return nil, false, fmt.Errorf("update retained_payload_encoding for %q: %w", colName, setErr)
		}
		out = updated
		changed = true
	}

	// When migrating vector-enabled collections to TemplateV1, also upgrade
	// legacy OnlineDeltaMaxVectors=0 definitions so migrated DBs benefit from
	// online_delta incremental HNSW serving without manual schema recreation.
	if effectiveFmt == collections.DocumentFormatTemplateV1 {
		var idxOffsets []int
		idx := 0
		_, arrErr := jsonparser.ArrayEach(out, func(value []byte, _ jsonparser.ValueType, _ int, _ error) {
			strat, _ := jsonparser.GetString(value, "strategy")
			maxVecs, mvErr := jsonparser.GetInt(value, "online_delta_max_vectors")
			if strat == string(collections.VectorIndexStrategyColumnGraph) && (mvErr != nil || maxVecs <= 0) {
				idxOffsets = append(idxOffsets, idx)
			}
			idx++
		}, "meta", "vector_indexes")
		if arrErr == nil && len(idxOffsets) > 0 {
			maxVecBytes := []byte(strconv.Itoa(store.DefaultOnlineDeltaMaxVectors))
			for _, i := range idxOffsets {
				idxKey := fmt.Sprintf("[%d]", i)
				updated, setErr := jsonparser.Set(out, maxVecBytes, "meta", "vector_indexes", idxKey, "online_delta_max_vectors")
				if setErr != nil {
					return nil, false, fmt.Errorf("update online_delta_max_vectors for %q[%d]: %w", colName, i, setErr)
				}
				out = updated
				changed = true
			}
		}
	}

	return out, changed, nil
}

// wrapJSONLImportStreamForTypedStorage streams a JSONL export into an
// uncompressed reader for ImportManagerJSONL, updating ColumnStore non-column
// RetainedPayloadEncoding (and upgrading legacy OnlineDeltaMaxVectors=0 on
// TemplateV1 migrations) while verifying the source trailer SHA-256 and
// recomputing the output trailer SHA-256 whenever collection metadata changes.
func wrapJSONLImportStreamForTypedStorage(
	src io.Reader,
	compression collections.JSONLCompression,
	targetFmt collections.DocumentFormat,
	overrides map[string]collections.DocumentFormat,
	preserveBSON bool,
	preserveTypedStorage bool,
) (io.ReadCloser, *jsonlRewriteTracker) {
	pr, pw := io.Pipe()
	tracker := &jsonlRewriteTracker{done: make(chan struct{})}

	go func() {
		var closeErr error
		defer func() {
			_ = pw.CloseWithError(closeErr)
			close(tracker.done)
		}()

		peekBR := bufio.NewReaderSize(src, 256*1024)
		comp, err := detectStreamCompression(peekBR, compression)
		if err != nil {
			closeErr = err
			return
		}

		var lineBR *bufio.Reader
		switch comp {
		case collections.JSONLCompressionNone:
			lineBR = peekBR
		case collections.JSONLCompressionZstd:
			zr, zErr := zstd.NewReader(peekBR)
			if zErr != nil {
				closeErr = fmt.Errorf("open zstd stream: %w", zErr)
				return
			}
			defer zr.Close()
			lineBR = bufio.NewReaderSize(zr, 256*1024)
		case collections.JSONLCompressionGzip:
			gr, gErr := gzip.NewReader(peekBR)
			if gErr != nil {
				closeErr = fmt.Errorf("open gzip stream: %w", gErr)
				return
			}
			defer func() { _ = gr.Close() }()
			lineBR = bufio.NewReaderSize(gr, 256*1024)
		default:
			closeErr = fmt.Errorf("unsupported jsonl compression %q", comp)
			return
		}

		origHasher := sha256.New()
		outHasher := sha256.New()
		rewritten := false
		var scratch []byte
		nl := []byte{'\n'}

		for {
			line, nextScratch, eof, rErr := readFullLineInto(lineBR, scratch)
			scratch = nextScratch
			if rErr != nil {
				closeErr = rErr
				return
			}
			if eof {
				return
			}
			trimmed := bytes.TrimSpace(line)
			recType, typeErr := jsonparser.GetString(trimmed, "type")
			emit := line
			if typeErr == nil {
				switch recType {
				case "doc":
					_, _ = origHasher.Write(line)
					_, _ = origHasher.Write(nl)
					_, _ = outHasher.Write(line)
					_, _ = outHasher.Write(nl)
				case "collection":
					_, _ = origHasher.Write(line)
					_, _ = origHasher.Write(nl)
					nextLine, changed, rwErr := rewriteCollectionLineForTypedStorage(trimmed, targetFmt, overrides, preserveBSON, preserveTypedStorage)
					if rwErr != nil {
						closeErr = rwErr
						return
					}
					if changed {
						rewritten = true
						emit = nextLine
					}
					_, _ = outHasher.Write(emit)
					_, _ = outHasher.Write(nl)
				case "trailer":
					origHex := hex.EncodeToString(origHasher.Sum(nil))
					outHex := hex.EncodeToString(outHasher.Sum(nil))
					if trailerSHA, sErr := jsonparser.GetString(trimmed, "sha256"); sErr == nil {
						if !strings.EqualFold(origHex, trailerSHA) {
							closeErr = fmt.Errorf("source jsonl trailer sha256 mismatch (got %s, want %s)", origHex, trailerSHA)
							return
						}
					}
					tracker.mu.Lock()
					tracker.rewritten = rewritten
					tracker.originalSHA256 = origHex
					tracker.rewrittenSHA256 = outHex
					tracker.mu.Unlock()
					if rewritten {
						updated, sErr := jsonparser.Set(trimmed, []byte(strconv.Quote(outHex)), "sha256")
						if sErr != nil {
							closeErr = fmt.Errorf("update trailer sha256: %w", sErr)
							return
						}
						emit = updated
					}
				}
			}
			if _, wErr := pw.Write(emit); wErr != nil {
				closeErr = wErr
				return
			}
			if _, wErr := pw.Write(nl); wErr != nil {
				closeErr = wErr
				return
			}
		}
	}()

	return pr, tracker
}

type optionalBoolFlag struct {
	set bool
	val bool
}

func (f *optionalBoolFlag) String() string {
	if !f.set {
		return "auto"
	}
	return strconv.FormatBool(f.val)
}

func (f *optionalBoolFlag) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	f.val = v
	f.set = true
	return nil
}

func (f *optionalBoolFlag) IsBoolFlag() bool { return true }

func (f *optionalBoolFlag) ptr() *bool {
	if !f.set {
		return nil
	}
	v := f.val
	return &v
}

type formatOverrideFlag struct {
	overrides map[string]collections.DocumentFormat
}

func (f *formatOverrideFlag) String() string {
	if len(f.overrides) == 0 {
		return ""
	}
	keys := make([]string, 0, len(f.overrides))
	for k := range f.overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", k, f.overrides[k]))
	}
	return strings.Join(parts, ",")
}

func (f *formatOverrideFlag) Set(raw string) error {
	if f.overrides == nil {
		f.overrides = make(map[string]collections.DocumentFormat)
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		col, fmtStr, ok := strings.Cut(item, "=")
		col = strings.TrimSpace(col)
		fmtStr = strings.TrimSpace(fmtStr)
		if !ok || col == "" || fmtStr == "" {
			return fmt.Errorf("expected col=format, got %q", item)
		}
		f.overrides[col] = collections.DocumentFormat(fmtStr)
	}
	return nil
}

type dbExportSummary struct {
	DBDir            string           `json:"db_dir"`
	Out              string           `json:"out"`
	Compression      string           `json:"compression"`
	Collections      int              `json:"collections"`
	Documents        int64            `json:"documents"`
	BytesWritten     int64            `json:"bytes_written"`
	SHA256           string           `json:"sha256"`
	DurationMs       float64          `json:"duration_ms"`
	CollectionCounts map[string]int64 `json:"collection_counts,omitempty"`
}

type dbImportSummary struct {
	DBDir             string            `json:"db_dir"`
	In                string            `json:"in"`
	DurabilityProfile string            `json:"durability_profile"`
	Collections       int               `json:"collections"`
	Documents         int64             `json:"documents"`
	BytesRead         int64             `json:"bytes_read"`
	SHA256            string            `json:"sha256"`
	DurationMs        float64           `json:"duration_ms"`
	CollectionCounts  map[string]int64  `json:"collection_counts,omitempty"`
	CollectionFormats map[string]string `json:"collection_formats,omitempty"`
}

type dbMigrateSummary struct {
	DBDir                   string            `json:"db_dir"`
	BackupDir               string            `json:"backup_dir"`
	KeptJSONL               string            `json:"kept_jsonl,omitempty"`
	TargetFormat            string            `json:"target_format"`
	DurabilityProfile       string            `json:"durability_profile"`
	Collections             int               `json:"collections"`
	Documents               int64             `json:"documents"`
	SHA256                  string            `json:"sha256"`
	BeforeBytes             int64             `json:"before_bytes"`
	AfterBytes              int64             `json:"after_bytes"`
	SavedBytes              int64             `json:"saved_bytes"`
	SavedPct                float64           `json:"saved_pct"`
	ExportDurationMs        float64           `json:"export_duration_ms"`
	ImportDurationMs        float64           `json:"import_duration_ms"`
	TotalDurationMs         float64           `json:"total_duration_ms"`
	CollectionCounts        map[string]int64  `json:"collection_counts,omitempty"`
	CollectionFormatsBefore map[string]string `json:"collection_formats_before,omitempty"`
	CollectionFormatsAfter  map[string]string `json:"collection_formats_after,omitempty"`
}

type dbDiskBreakdown struct {
	TotalBytes        int64 `json:"total_bytes"`
	WALExcludedBytes  int64 `json:"wal_excluded_bytes"`
	IndexDBBytes      int64 `json:"index_db_bytes"`
	LeafVlogBytes     int64 `json:"leaf_vlog_bytes"`
	ValueVlogBytes    int64 `json:"value_vlog_bytes"`
	WALBytes          int64 `json:"wal_bytes"`
	ColumnAssetsBytes int64 `json:"column_assets_bytes"`
	OtherBytes        int64 `json:"other_bytes"`
}

type dbCompactSummary struct {
	DBDir      string          `json:"db_dir"`
	Mode       string          `json:"mode"`
	Before     dbDiskBreakdown `json:"before"`
	After      dbDiskBreakdown `json:"after"`
	SavedBytes int64           `json:"saved_bytes"`
	SavedPct   float64         `json:"saved_pct"`
	ElapsedMs  float64         `json:"elapsed_ms"`
}

func runDBCommand(args []string) error {
	if len(args) == 0 {
		dbUsage(os.Stderr)
		return errors.New("db subcommand required (compact, export-jsonl, import-jsonl, migrate-format)")
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "compact":
		return execDBCompact(subArgs, os.Stdout, os.Stderr)
	case "export-jsonl":
		return execDBExportJSONL(subArgs, os.Stdout, os.Stderr)
	case "import-jsonl":
		return execDBImportJSONL(subArgs, os.Stdin, os.Stdout, os.Stderr)
	case "migrate-format":
		return execDBMigrateFormat(subArgs, os.Stdout, os.Stderr)
	case "-h", "--help", "help":
		dbUsage(os.Stderr)
		return nil
	default:
		dbUsage(os.Stderr)
		return fmt.Errorf("unknown db subcommand %q (want compact, export-jsonl, import-jsonl, or migrate-format)", sub)
	}
}

func dbUsage(w io.Writer) {
	fmt.Fprintf(w, `Usage:
  treedb-repo-mcp db <subcommand> [flags]

Subcommands:
  compact         Compact TreeDB storage (or full text+storage maintain) and report disk breakdown
  export-jsonl    Export TreeDB collections to a checksummed JSONL stream (.zst/.gz/.jsonl)
  import-jsonl    Import a JSONL stream into a TreeDB database (optionally converting document format)
  migrate-format  Safely export, stage-import, verify, and atomically swap a TreeDB database in place

Examples:
  treedb-repo-mcp db compact --db /path/to/data-dir --json
  treedb-repo-mcp db compact --db /path/to/data-dir --maintain
  treedb-repo-mcp db export-jsonl --db /path/to/control.db --out /tmp/control.jsonl.zst --compression zstd
  treedb-repo-mcp db import-jsonl --db /path/to/new.db --in /tmp/control.jsonl.zst --target-format template-v1
  treedb-repo-mcp db migrate-format --db /path/to/control.db --target-format template-v1
`)
}

func looksLikeTreeDBDir(dir string) bool {
	for _, marker := range []string{"maindb", "index.db", "durability_profile.json", "value_vlog", "leaf_vlog"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

// resolvePathWithSymlinks resolves symlinks for path, walking up to the nearest
// existing ancestor when path itself does not yet exist.
func resolvePathWithSymlinks(path string) (string, error) {
	cleaned := filepath.Clean(config.ExpandHomePath(path))
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	// Walk up to nearest existing ancestor so symlinked parent directories
	// resolve to the real filesystem before staging/cutover calculations.
	var suffix []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
			return real, nil
		}
	}
}

func isPathWithinDir(baseDir, candidate string) bool {
	rel, err := filepath.Rel(baseDir, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveTreeDBDir(raw string, mustExist bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("--db directory is required")
	}
	resolved, err := resolvePathWithSymlinks(trimmed)
	if err != nil {
		return "", fmt.Errorf("resolve db dir %q: %w", trimmed, err)
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		if mustExist {
			return "", fmt.Errorf("stat db dir %q: %w", resolved, statErr)
		}
		return resolved, nil
	}
	if !info.IsDir() {
		return "", fmt.Errorf("db path %q is not a directory", resolved)
	}
	if looksLikeTreeDBDir(resolved) {
		return resolved, nil
	}
	for _, sub := range []string{"treedb", "db"} {
		nested := filepath.Join(resolved, sub)
		if nestedInfo, err := os.Stat(nested); err == nil && nestedInfo.IsDir() {
			realNested, rErr := resolvePathWithSymlinks(nested)
			if rErr == nil {
				nested = realNested
			}
			if looksLikeTreeDBDir(nested) {
				return nested, nil
			}
		}
	}
	return resolved, nil
}

func createOwnerOnlyFile(path string, exclusive bool) (*os.File, error) {
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if exclusive {
		flags = os.O_CREATE | os.O_WRONLY | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	if !exclusive {
		// Enforce 0600 even when truncating a pre-existing file with wider mode.
		if chErr := f.Chmod(0o600); chErr != nil {
			_ = f.Close()
			return nil, chErr
		}
	}
	return f, nil
}

func syncDirBestEffort(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

func buildMigrationRWOptions(profile treedb.Profile, dbDir string) treedb.Options {
	opts := treedb.OptionsForSemantic(profile, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.BackgroundStorageCompactionInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff
	opts.LeafPageReadCacheEntries = 8192
	opts.ValueLog.GroupedFrameCacheEntries = 512
	opts.ValueLog.GroupedFrameCacheMaxBytes = 16 << 20
	return opts
}

func openTreeDBRO(dbDir string) (*backenddb.DB, func() error, error) {
	opts := treedb.Options{
		Dir:                      dbDir,
		ReadOnly:                 true,
		DisableBackgroundPrune:   true,
		LeafPageReadCacheEntries: 8192,
	}
	opts.ValueLog.GroupedFrameCacheEntries = 512
	opts.ValueLog.GroupedFrameCacheMaxBytes = 16 << 20
	return treedb.OpenBackendWithCachedLeafLog(opts)
}

func openTreeDBRW(dbDir string, profile treedb.Profile) (*backenddb.DB, func() error, error) {
	return openTreeDBRWWithKeyRing(dbDir, profile, nil)
}

func openTreeDBRWWithKeyRing(dbDir string, profile treedb.Profile, keyRing treedb.EncryptionKeyRing) (*backenddb.DB, func() error, error) {
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("create db dir %q: %w", dbDir, err)
	}
	opts := buildMigrationRWOptions(profile, dbDir)
	if keyRing != nil {
		opts.EncryptionKeyRing = keyRing
	}
	return treedb.OpenBackendWithCachedLeafLog(opts)
}

func parseDurabilityProfile(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", config.DurabilityProfileAuto:
		return config.DurabilityProfileAuto, nil
	case config.DurabilityProfileCommandWALDurable:
		return config.DurabilityProfileCommandWALDurable, nil
	case config.DurabilityProfileNoWALFast:
		return config.DurabilityProfileNoWALFast, nil
	default:
		return "", fmt.Errorf("unsupported --durability-profile %q (want auto, command_wal_durable, or no_wal_fast)", raw)
	}
}

func inferExportCompression(explicit, outPath string) collections.JSONLCompression {
	c := strings.ToLower(strings.TrimSpace(explicit))
	if c != "" {
		return collections.JSONLCompression(c)
	}
	low := strings.ToLower(strings.TrimSpace(outPath))
	switch {
	case strings.HasSuffix(low, ".zst"), strings.HasSuffix(low, ".zstd"):
		return collections.JSONLCompressionZstd
	case strings.HasSuffix(low, ".gz"):
		return collections.JSONLCompressionGzip
	default:
		return collections.JSONLCompressionNone
	}
}

func execDBExportJSONL(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("db export-jsonl", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "TreeDB directory (or parent store/control dir containing treedb/ or db/)")
	var outPath string
	fs.StringVar(&outPath, "out", "-", "Output JSONL path ('-' for stdout)")
	fs.StringVar(&outPath, "output", "-", "Alias for --out")
	compression := fs.String("compression", "", "Stream compression: zstd|gzip|none (default: inferred from --out extension, else none)")
	collectionsCSV := fs.String("collections", "", "Comma-separated collection names to export (empty = all)")
	bufferSize := fs.Int("buffer-size", 256*1024, "Buffered output size in bytes")
	rw := fs.Bool("rw", false, "Open source DB read-write (needed only if WAL replay/recovery is required)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	srcDir, err := resolveTreeDBDir(*dbPath, true)
	if err != nil {
		return err
	}

	var selectedCols []string
	if strings.TrimSpace(*collectionsCSV) != "" {
		for _, part := range strings.Split(*collectionsCSV, ",") {
			if name := strings.TrimSpace(part); name != "" {
				selectedCols = append(selectedCols, name)
			}
		}
	}

	var backend *backenddb.DB
	var cleanup func() error
	if *rw {
		profile := detectPersistedProfile(srcDir)
		backend, cleanup, err = openTreeDBRW(srcDir, profile)
	} else {
		backend, cleanup, err = openTreeDBRO(srcDir)
	}
	if err != nil {
		return wrapDBOpenError("open db", srcDir, err)
	}
	defer func() { _ = cleanup() }()

	mgr := collections.NewCollectionManager(backend)
	defer func() { _ = mgr.Close() }()

	comp := inferExportCompression(*compression, outPath)
	var writer io.Writer = stdout
	var outFile *os.File
	if outPath != "-" {
		cleanOut := config.ExpandHomePath(outPath)
		if parent := filepath.Dir(cleanOut); parent != "" && parent != "." {
			if mkErr := os.MkdirAll(parent, 0o755); mkErr != nil {
				return fmt.Errorf("create output dir %q: %w", parent, mkErr)
			}
		}
		f, err := createOwnerOnlyFile(cleanOut, false)
		if err != nil {
			return fmt.Errorf("create output %q: %w", cleanOut, err)
		}
		outFile = f
		writer = f
	}

	stats, exportErr := collections.ExportManagerJSONL(mgr, writer, collections.ExportJSONLOptions{
		Collections: selectedCols,
		Compression: comp,
		BufferSize:  *bufferSize,
	})
	if outFile != nil {
		if closeErr := outFile.Close(); closeErr != nil && exportErr == nil {
			exportErr = closeErr
		}
	}
	if exportErr != nil {
		return exportErr
	}

	summary := dbExportSummary{
		DBDir:            srcDir,
		Out:              outPath,
		Compression:      string(comp),
		Collections:      stats.Collections,
		Documents:        stats.Documents,
		BytesWritten:     stats.BytesWritten,
		SHA256:           stats.SHA256,
		DurationMs:       float64(stats.Duration.Microseconds()) / 1000.0,
		CollectionCounts: stats.CollectionCounts,
	}
	if outPath == "-" {
		fmt.Fprintf(stderr, "exported collections=%d documents=%d bytes=%d sha256=%s duration=%s\n",
			stats.Collections, stats.Documents, stats.BytesWritten, stats.SHA256, stats.Duration)
		return nil
	}
	b, err := jsoncodec.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

func detectPersistedProfile(dbDir string) treedb.Profile {
	persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(dbDir)
	if err == nil && hasPersisted && string(persisted) == string(treedb.ProfileCommandWALDurable) {
		return treedb.ProfileCommandWALDurable
	}
	return treedb.ProfileNoWALFast
}

func isStableResourceConflictErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "stable resource conflict")
}

func wrapDBOpenError(op, dbDir string, err error) error {
	if err == nil {
		return nil
	}
	if isStableResourceConflictErr(err) {
		return fmt.Errorf(
			"%s %q: %w\nhint: stable resource conflict can occur on pre-v0.23.10 macOS DBs after a reboot changes volume device numbers or when opening them with v0.23.10+ (APFS volume UUID identity, #441). Preserve or move the original directory aside first (repo DBs can also contain non-rebuildable agent_memories/memory_edges). If the prior treedb-repo-mcp binary can still open the store, migrate it via `db export-jsonl` (prior binary) and `db import-jsonl` into a fresh directory (this binary); only rebuild with `treedb-repo-mcp sync` after backing up or confirming no irreplaceable data is stored there.",
			op, dbDir, err,
		)
	}
	return fmt.Errorf("%s %q: %w", op, dbDir, err)
}

func isCommandWALRequiredErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "command wal") ||
		strings.Contains(msg, "commandwal") ||
		strings.Contains(msg, "command_wal") ||
		strings.Contains(msg, "requires durable backend") ||
		strings.Contains(msg, "require durable db") ||
		strings.Contains(msg, "unsupported backend durability mode") ||
		(strings.Contains(msg, "column_store profile support") && strings.Contains(msg, "durable")) ||
		(strings.Contains(msg, "durable-only") && (strings.Contains(msg, "durability") || strings.Contains(msg, "backend")))
}

func isDirEmptyOrMissing(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return os.IsNotExist(err)
	}
	return len(entries) == 0
}

// probeJSONLRequiresCommandWAL scans only header/collection metadata lines from
// a seekable regular JSONL file (skipping doc payloads) and tests collection
// creation against a throwaway ProfileNoWALFast TreeDB in the OS temp dir,
// always rewinding inFile to offset 0 before returning.
func probeJSONLRequiresCommandWAL(
	inFile *os.File,
	inComp collections.JSONLCompression,
	targetFormat collections.DocumentFormat,
	overrides map[string]collections.DocumentFormat,
	preserveBSON bool,
	preserveTypedStorage bool,
) (requiresCommandWAL bool, probeErr error, retErr error) {
	defer func() {
		if _, seekErr := inFile.Seek(0, io.SeekStart); seekErr != nil && retErr == nil {
			retErr = fmt.Errorf("rewind input after durability probe: %w", seekErr)
		}
	}()

	peekBR := bufio.NewReaderSize(inFile, 256*1024)
	comp, err := detectStreamCompression(peekBR, inComp)
	if err != nil {
		return false, nil, err
	}
	var lineBR *bufio.Reader
	switch comp {
	case collections.JSONLCompressionNone:
		lineBR = peekBR
	case collections.JSONLCompressionZstd:
		zr, zErr := zstd.NewReader(peekBR)
		if zErr != nil {
			return false, nil, nil
		}
		defer zr.Close()
		lineBR = bufio.NewReaderSize(zr, 256*1024)
	case collections.JSONLCompressionGzip:
		gr, gErr := gzip.NewReader(peekBR)
		if gErr != nil {
			return false, nil, nil
		}
		defer func() { _ = gr.Close() }()
		lineBR = bufio.NewReaderSize(gr, 256*1024)
	default:
		return false, nil, nil
	}

	probeSchemaLines := func(header []byte, cols [][]byte) (bool, error, error) {
		if len(header) == 0 || len(cols) == 0 {
			return false, nil, nil
		}
		probeDir, mkErr := os.MkdirTemp("", "treedb-import-probe-*")
		if mkErr != nil {
			return false, nil, fmt.Errorf("create durability probe dir: %w", mkErr)
		}
		defer func() { _ = os.RemoveAll(probeDir) }()

		var buf bytes.Buffer
		h := sha256.New()
		nl := []byte{'\n'}
		buf.Write(header)
		buf.Write(nl)
		for _, colLine := range cols {
			buf.Write(colLine)
			buf.Write(nl)
			_, _ = h.Write(colLine)
			_, _ = h.Write(nl)
		}
		fmt.Fprintf(&buf, `{"type":"trailer","collections":%d,"documents":0,"sha256":"%s"}`+"\n",
			len(cols), hex.EncodeToString(h.Sum(nil)))

		backend, cleanup, openErr := openTreeDBRW(probeDir, treedb.ProfileNoWALFast)
		if openErr != nil {
			return false, nil, wrapDBOpenError("open durability probe db", probeDir, openErr)
		}
		mgr := collections.NewCollectionManager(backend)
		falseVal := false
		_, impErr := collections.ImportManagerJSONL(mgr, &buf, collections.ImportJSONLOptions{
			TargetDocumentFormat:      targetFormat,
			CollectionFormatOverrides: overrides,
			PreserveBSON:              &preserveBSON,
			PreserveTypedStorage:      &preserveTypedStorage,
			Compression:               collections.JSONLCompressionNone,
			BatchSize:                 1,
			RebuildVectorIndexes:      &falseVal,
			FlushAndCheckpoint:        &falseVal,
		})
		_ = errors.Join(mgr.Close(), cleanup())
		if impErr != nil && isCommandWALRequiredErr(impErr) {
			return true, impErr, nil
		}
		return false, nil, nil
	}

	var headerLine []byte
	var colLines [][]byte
	var scratch []byte
	for {
		line, nextScratch, eof, rErr := readFullLineInto(lineBR, scratch)
		scratch = nextScratch
		if rErr != nil {
			return false, nil, nil
		}
		if eof {
			break
		}
		trimmed := bytes.TrimSpace(line)
		recType, typeErr := jsonparser.GetString(trimmed, "type")
		if typeErr != nil {
			continue
		}
		switch recType {
		case "header":
			if len(headerLine) == 0 {
				headerLine = append([]byte(nil), trimmed...)
			}
		case "collection":
			nextLine, _, rwErr := rewriteCollectionLineForTypedStorage(trimmed, targetFormat, overrides, preserveBSON, preserveTypedStorage)
			if rwErr != nil {
				return false, nil, nil
			}
			lineCopy := append([]byte(nil), nextLine...)
			colLines = append(colLines, lineCopy)
			if enabled, bErr := jsonparser.GetBoolean(lineCopy, "meta", "options", "column_store", "enabled"); bErr == nil && enabled {
				need, pErr, fatalErr := probeSchemaLines(headerLine, [][]byte{lineCopy})
				if fatalErr != nil || need {
					return need, pErr, fatalErr
				}
			}
		}
	}
	return probeSchemaLines(headerLine, colLines)
}

func execDBImportJSONL(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("db import-jsonl", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Target TreeDB directory")
	var inPath string
	fs.StringVar(&inPath, "in", "-", "Input JSONL path ('-' for stdin)")
	fs.StringVar(&inPath, "input", "-", "Alias for --in")
	compression := fs.String("compression", "", "Input compression override: auto(empty)|zstd|gzip|none")
	targetFormatRaw := fs.String("target-format", "", "Target document format: template-v1|json|bson (empty = preserve source)")
	var formatOverrides formatOverrideFlag
	fs.Var(&formatOverrides, "format-override", "Per-collection format override col=fmt (repeatable or comma-separated)")
	var preserveBSON optionalBoolFlag
	fs.Var(&preserveBSON, "preserve-bson", "Keep BSON collections in BSON format when --target-format is set (default true)")
	var preserveTypedStorage optionalBoolFlag
	fs.Var(&preserveTypedStorage, "preserve-typed-storage", "Keep typed-storage/ColumnStore collections on source format when --target-format=template-v1 (default false)")
	fs.Var(&preserveTypedStorage, "preserve-column-store", "Alias for --preserve-typed-storage")
	batchSize := fs.Int("batch-size", 2048, "Insert batch size per collection")
	allowOverwrite := fs.Bool("allow-overwrite", false, "Allow importing into existing non-empty target collections")
	var rebuildVectorIndexes optionalBoolFlag
	fs.Var(&rebuildVectorIndexes, "rebuild-vector-indexes", "Rebuild declared vector indexes after import (default true)")
	var flushAndCheckpoint optionalBoolFlag
	fs.Var(&flushAndCheckpoint, "flush-and-checkpoint", "Flush all collections and checkpoint storage before returning (default true)")
	durabilityFlag := fs.String("durability-profile", config.DurabilityProfileAuto, "TreeDB durability profile: auto|command_wal_durable|no_wal_fast")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dstDir, err := resolveTreeDBDir(*dbPath, false)
	if err != nil {
		return err
	}
	durMode, err := parseDurabilityProfile(*durabilityFlag)
	if err != nil {
		return err
	}

	targetFormat := collections.DocumentFormat(strings.TrimSpace(*targetFormatRaw))
	overrides := effectiveFormatOverrides(targetFormat, formatOverrides.overrides)

	_, statErr := os.Stat(dstDir)
	dstMissing := os.IsNotExist(statErr)
	dstEmpty := dstMissing || isDirEmptyOrMissing(dstDir)
	// Use sibling staging only when dstDir does not yet exist, publishing via
	// kernel-atomic renameDirNoReplace so concurrent target creation never gets
	// overwritten. When dstDir already exists (empty or non-empty), import
	// directly in place under TreeDB's native INIT.LOCK + LOCK (with a
	// metadata-only durability probe in OS temp dir for empty targets) so we
	// work under read-only parents and preserve dstDir's inode, permissions,
	// ownership, ACLs, and mountpoint.
	useStaging := dstMissing

	profile := treedb.ProfileNoWALFast
	switch durMode {
	case config.DurabilityProfileCommandWALDurable:
		profile = treedb.ProfileCommandWALDurable
	case config.DurabilityProfileNoWALFast:
		profile = treedb.ProfileNoWALFast
	default:
		profile = detectPersistedProfile(dstDir)
	}

	preserveBSONVal := targetFormat != ""
	if p := preserveBSON.ptr(); p != nil {
		preserveBSONVal = *p
	}
	preserveTypedVal := false
	if p := preserveTypedStorage.ptr(); p != nil {
		preserveTypedVal = *p
	}
	inComp := collections.JSONLCompression(strings.ToLower(strings.TrimSpace(*compression)))
	importOpts := collections.ImportJSONLOptions{
		TargetDocumentFormat:      targetFormat,
		CollectionFormatOverrides: overrides,
		PreserveBSON:              &preserveBSONVal,
		PreserveTypedStorage:      &preserveTypedVal,
		Compression:               collections.JSONLCompressionNone,
		BatchSize:                 *batchSize,
		AllowOverwrite:            *allowOverwrite,
		RebuildVectorIndexes:      rebuildVectorIndexes.ptr(),
		FlushAndCheckpoint:        flushAndCheckpoint.ptr(),
	}

	// Open named inputs once so we can verify seekable regular-file replayability
	// before allowing an auto durability-profile retry (avoiding blocking or
	// reading consumed streams on FIFOs, pipes, or /dev/stdin).
	var inFile *os.File
	var inputReplayable bool
	var inputReader io.Reader = stdin
	if inPath != "-" {
		f, err := os.Open(config.ExpandHomePath(inPath))
		if err != nil {
			return fmt.Errorf("open input %q: %w", inPath, err)
		}
		defer func() { _ = f.Close() }()
		inFile = f
		inputReader = f
		if fi, fiErr := f.Stat(); fiErr == nil && fi.Mode().IsRegular() {
			if _, seekErr := f.Seek(0, io.SeekStart); seekErr == nil {
				inputReplayable = true
			}
		}
	}

	runOnce := func(targetDir string, p treedb.Profile) (collections.ImportJSONLStats, string, error) {
		wrappedReader, tracker := wrapJSONLImportStreamForTypedStorage(
			inputReader,
			inComp,
			targetFormat,
			overrides,
			preserveBSONVal,
			preserveTypedVal,
		)
		defer func() {
			_ = wrappedReader.Close()
			if inputReplayable {
				<-tracker.done
			}
		}()

		backend, cleanup, err := openTreeDBRW(targetDir, p)
		if err != nil {
			return collections.ImportJSONLStats{}, "", wrapDBOpenError("open target db", targetDir, err)
		}
		mgr := collections.NewCollectionManager(backend)
		stats, impErr := collections.ImportManagerJSONL(mgr, wrappedReader, importOpts)
		closeErr := errors.Join(mgr.Close(), cleanup())
		if impErr != nil {
			return stats, "", impErr
		}
		if closeErr != nil {
			return stats, "", closeErr
		}
		_, origSHA, _ := tracker.snapshot()
		if origSHA == "" {
			origSHA = stats.SHA256
		}
		return stats, origSHA, nil
	}

	var stats collections.ImportJSONLStats
	var verifiedSHA string
	if useStaging {
		parentDir := filepath.Dir(dstDir)
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			return fmt.Errorf("create target parent dir %q: %w", parentDir, err)
		}
		makeStage := func() (string, error) {
			return os.MkdirTemp(parentDir, ".treedb-import-*")
		}
		stagingDir, mkErr := makeStage()
		if mkErr != nil {
			return fmt.Errorf("create import staging dir: %w", mkErr)
		}
		keepStaging := false
		defer func() {
			if !keepStaging && stagingDir != "" {
				_ = os.RemoveAll(stagingDir)
			}
		}()

		stats, verifiedSHA, err = runOnce(stagingDir, profile)
		if err != nil && durMode == config.DurabilityProfileAuto && profile != treedb.ProfileCommandWALDurable && isCommandWALRequiredErr(err) {
			if !inputReplayable {
				return fmt.Errorf("%w (hint: input %q is not a seekable regular file and cannot be rewound for auto durability-profile retry; pass --durability-profile command_wal_durable or use a regular file with --in <file>)", err, inPath)
			}
			if _, seekErr := inFile.Seek(0, io.SeekStart); seekErr != nil {
				return fmt.Errorf("%w (hint: rewind input %q for auto durability-profile retry failed: %v; pass --durability-profile command_wal_durable)", err, inPath, seekErr)
			}
			if rmErr := os.RemoveAll(stagingDir); rmErr != nil {
				return fmt.Errorf("remove failed import staging dir %q before retry: %w", stagingDir, rmErr)
			}
			stagingDir = ""
			nextStage, mkErr2 := makeStage()
			if mkErr2 != nil {
				return fmt.Errorf("create retry import staging dir: %w", mkErr2)
			}
			stagingDir = nextStage
			profile = treedb.ProfileCommandWALDurable
			stats, verifiedSHA, err = runOnce(stagingDir, profile)
		}
		if err != nil {
			return err
		}
		// Atomically publish verified staging DB to dstDir without replacing any
		// concurrently created file or directory at dstDir.
		if err := renameDirNoReplace(stagingDir, dstDir); err != nil {
			return fmt.Errorf("publish staged import %q -> %q: %w", stagingDir, dstDir, err)
		}
		keepStaging = true
		syncDirBestEffort(parentDir)
	} else {
		if dstEmpty && profile != treedb.ProfileCommandWALDurable && inputReplayable {
			needCommandWAL, probeErr, fatalErr := probeJSONLRequiresCommandWAL(
				inFile,
				inComp,
				targetFormat,
				overrides,
				preserveBSONVal,
				preserveTypedVal,
			)
			if fatalErr != nil {
				return fatalErr
			}
			if needCommandWAL {
				if durMode == config.DurabilityProfileAuto {
					profile = treedb.ProfileCommandWALDurable
				} else {
					return probeErr
				}
			}
		}
		stats, verifiedSHA, err = runOnce(dstDir, profile)
		if err != nil {
			if durMode == config.DurabilityProfileAuto && profile != treedb.ProfileCommandWALDurable && !inputReplayable && isCommandWALRequiredErr(err) {
				return fmt.Errorf("%w (hint: input %q is not a seekable regular file and cannot be rewound for auto durability-profile retry; pass --durability-profile command_wal_durable or use a regular file with --in <file>)", err, inPath)
			}
			return err
		}
		syncDirBestEffort(dstDir)
	}

	formats := make(map[string]string, len(stats.CollectionFormats))
	for k, v := range stats.CollectionFormats {
		formats[k] = string(v)
	}
	summary := dbImportSummary{
		DBDir:             dstDir,
		In:                inPath,
		DurabilityProfile: string(profile),
		Collections:       stats.Collections,
		Documents:         stats.Documents,
		BytesRead:         stats.BytesRead,
		SHA256:            verifiedSHA,
		DurationMs:        float64(stats.Duration.Microseconds()) / 1000.0,
		CollectionCounts:  stats.CollectionCounts,
		CollectionFormats: formats,
	}
	b, err := jsoncodec.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

func execDBMigrateFormat(args []string, stdout, stderr io.Writer) error {
	totalStart := time.Now()

	fs := flag.NewFlagSet("db migrate-format", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "TreeDB directory (or parent store/control dir containing treedb/ or db/)")
	targetFormatRaw := fs.String("target-format", string(collections.DocumentFormatTemplateV1), "Target document format: template-v1|json")
	compressionRaw := fs.String("compression", string(collections.JSONLCompressionZstd), "Intermediate JSONL stream compression: zstd|gzip|none")
	var formatOverrides formatOverrideFlag
	fs.Var(&formatOverrides, "format-override", "Per-collection format override col=fmt (repeatable or comma-separated)")
	var preserveBSON optionalBoolFlag
	fs.Var(&preserveBSON, "preserve-bson", "Keep BSON collections in BSON format (default true)")
	var preserveTypedStorage optionalBoolFlag
	fs.Var(&preserveTypedStorage, "preserve-typed-storage", "Keep typed-storage/ColumnStore collections on source format when --target-format=template-v1 (default false)")
	fs.Var(&preserveTypedStorage, "preserve-column-store", "Alias for --preserve-typed-storage")
	batchSize := fs.Int("batch-size", 2048, "Insert batch size per collection")
	backupDirFlag := fs.String("backup-dir", "", "Optional directory in which to place the timestamped pre-migration backup (default: sibling <db>.bak.<timestamp>)")
	keepJSONLFlag := fs.String("keep-jsonl", "", "Optional path to retain the exported JSONL file after migration")
	durabilityFlag := fs.String("durability-profile", config.DurabilityProfileAuto, "Target TreeDB durability profile: auto|command_wal_durable|no_wal_fast")
	rwSource := fs.Bool("rw-source", false, "Open source DB read-write before export (needed only if WAL replay/recovery is required)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetFormat := collections.DocumentFormat(strings.TrimSpace(*targetFormatRaw))
	switch targetFormat {
	case collections.DocumentFormatTemplateV1, collections.DocumentFormatJSON:
	default:
		return fmt.Errorf("unsupported --target-format %q (want %q or %q)", targetFormat, collections.DocumentFormatTemplateV1, collections.DocumentFormatJSON)
	}
	comp := collections.JSONLCompression(strings.ToLower(strings.TrimSpace(*compressionRaw)))
	switch comp {
	case collections.JSONLCompressionZstd, collections.JSONLCompressionGzip, collections.JSONLCompressionNone:
	default:
		return fmt.Errorf("unsupported --compression %q (want zstd, gzip, or none)", comp)
	}
	durMode, err := parseDurabilityProfile(*durabilityFlag)
	if err != nil {
		return err
	}

	srcDir, err := resolveTreeDBDir(*dbPath, true)
	if err != nil {
		return err
	}
	parentDir := filepath.Dir(srcDir)
	baseName := filepath.Base(srcDir)
	ts := time.Now().UTC().Format("20060102T150405.000000000Z")

	// Validate --backup-dir is not located inside srcDir before touching disk.
	var resolvedBackupRoot string
	if bd := strings.TrimSpace(*backupDirFlag); bd != "" {
		resolvedBackupRoot, err = resolvePathWithSymlinks(bd)
		if err != nil {
			return fmt.Errorf("resolve --backup-dir %q: %w", bd, err)
		}
		if isPathWithinDir(srcDir, resolvedBackupRoot) {
			return fmt.Errorf("--backup-dir %q must not be inside source db directory %q", resolvedBackupRoot, srcDir)
		}
	}

	beforeBytes := dirSizeBytes(srcDir)
	srcProfile := detectPersistedProfile(srcDir)

	// Step 1: Open source DB cleanly, inspect source collection schemas, export
	// to owner-only JSONL, and close source DB before staging.
	jsonlPath := strings.TrimSpace(*keepJSONLFlag)
	deleteJSONLOnReturn := false
	exclusiveJSONL := false
	if jsonlPath == "" {
		ext := ".jsonl"
		switch comp {
		case collections.JSONLCompressionZstd:
			ext = ".jsonl.zst"
		case collections.JSONLCompressionGzip:
			ext = ".jsonl.gz"
		}
		jsonlPath = filepath.Join(parentDir, fmt.Sprintf(".%s.migrate.%s%s", baseName, ts, ext))
		deleteJSONLOnReturn = true
		exclusiveJSONL = true
	} else {
		resolvedKeep, rErr := resolvePathWithSymlinks(jsonlPath)
		if rErr != nil {
			return fmt.Errorf("resolve --keep-jsonl %q: %w", jsonlPath, rErr)
		}
		if isPathWithinDir(srcDir, resolvedKeep) {
			return fmt.Errorf("--keep-jsonl path %q must not be inside source db directory %q", resolvedKeep, srcDir)
		}
		jsonlPath = resolvedKeep
		if dir := filepath.Dir(jsonlPath); dir != "" && dir != "." {
			if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
				return fmt.Errorf("create --keep-jsonl dir %q: %w", dir, mkErr)
			}
		}
	}
	if deleteJSONLOnReturn {
		defer func() { _ = os.Remove(jsonlPath) }()
	}

	srcFormats := make(map[string]collections.DocumentFormat)
	srcHasTypedStorage := make(map[string]bool)
	anyTypedStorage := false

	var expStats collections.ExportJSONLStats
	if err := func() error {
		var backend *backenddb.DB
		var cleanup func() error
		var openErr error
		if *rwSource {
			backend, cleanup, openErr = openTreeDBRW(srcDir, srcProfile)
		} else {
			backend, cleanup, openErr = openTreeDBRO(srcDir)
		}
		if openErr != nil {
			return wrapDBOpenError("open source db", srcDir, openErr)
		}
		mgr := collections.NewCollectionManager(backend)
		defer func() {
			_ = mgr.Close()
			_ = cleanup()
		}()

		metas, lErr := mgr.ListCollections()
		if lErr != nil {
			return fmt.Errorf("list source collections: %w", lErr)
		}
		for _, meta := range metas {
			name := meta.Name
			fmtVal := meta.Options.DocumentFormat
			if fmtVal == "" {
				fmtVal = collections.DocumentFormatJSON
			}
			srcFormats[name] = fmtVal
			if meta.Options.ColumnStore != nil && meta.Options.ColumnStore.Enabled {
				srcHasTypedStorage[name] = true
				anyTypedStorage = true
			}
		}

		outFile, cErr := createOwnerOnlyFile(jsonlPath, exclusiveJSONL)
		if cErr != nil {
			return fmt.Errorf("create migration jsonl %q: %w", jsonlPath, cErr)
		}
		var exportErr error
		expStats, exportErr = collections.ExportManagerJSONL(mgr, outFile, collections.ExportJSONLOptions{
			Compression: comp,
		})
		if closeErr := outFile.Close(); closeErr != nil && exportErr == nil {
			exportErr = closeErr
		}
		if exportErr != nil {
			return fmt.Errorf("export source db: %w", exportErr)
		}
		return nil
	}(); err != nil {
		return err
	}

	// Select staging durability profile (preserving CommandWAL if source used it
	// or if any collection has typed storage / ColumnStore).
	targetProfile := srcProfile
	switch durMode {
	case config.DurabilityProfileCommandWALDurable:
		targetProfile = treedb.ProfileCommandWALDurable
	case config.DurabilityProfileNoWALFast:
		if anyTypedStorage {
			return errors.New("cannot use --durability-profile=no_wal_fast when source contains typed-storage/ColumnStore collections")
		}
		targetProfile = treedb.ProfileNoWALFast
	default:
		if anyTypedStorage {
			targetProfile = treedb.ProfileCommandWALDurable
		}
	}

	// Step 2: Create fresh staging DB dir on the SAME filesystem and import.
	stagingDir := filepath.Join(parentDir, fmt.Sprintf("%s.migrating.%s", baseName, ts))
	keepStaging := false
	defer func() {
		if !keepStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	trueVal := true
	preserveBSONVal := true
	if p := preserveBSON.ptr(); p != nil {
		preserveBSONVal = *p
	}
	// Migrate typed-storage/ColumnStore collections to TemplateV1 +
	// ColumnRetainedPayloadEncodingTemplateV1 by default unless explicitly
	// pinned via --preserve-typed-storage=true.
	preserveTypedVal := false
	if p := preserveTypedStorage.ptr(); p != nil {
		preserveTypedVal = *p
	}
	overrides := effectiveFormatOverrides(targetFormat, formatOverrides.overrides)

	var impStats collections.ImportJSONLStats
	var rwTracker *jsonlRewriteTracker
	if err := func() error {
		inFile, oErr := os.Open(jsonlPath)
		if oErr != nil {
			return fmt.Errorf("open migration jsonl %q: %w", jsonlPath, oErr)
		}
		defer func() { _ = inFile.Close() }()

		wrappedReader, tracker := wrapJSONLImportStreamForTypedStorage(
			inFile,
			comp,
			targetFormat,
			overrides,
			preserveBSONVal,
			preserveTypedVal,
		)
		rwTracker = tracker
		defer func() { _ = wrappedReader.Close() }()

		backend, cleanup, openErr := openTreeDBRW(stagingDir, targetProfile)
		if openErr != nil {
			return wrapDBOpenError("open staging db", stagingDir, openErr)
		}
		mgr := collections.NewCollectionManager(backend)
		var impErr error
		impStats, impErr = collections.ImportManagerJSONL(mgr, wrappedReader, collections.ImportJSONLOptions{
			TargetDocumentFormat:      targetFormat,
			CollectionFormatOverrides: overrides,
			PreserveBSON:              &preserveBSONVal,
			PreserveTypedStorage:      &preserveTypedVal,
			Compression:               collections.JSONLCompressionNone,
			BatchSize:                 *batchSize,
			AllowOverwrite:            false,
			RebuildVectorIndexes:      &trueVal,
			FlushAndCheckpoint:        &trueVal,
		})
		closeErr := errors.Join(mgr.Close(), cleanup())
		if impErr != nil {
			return fmt.Errorf("import into staging db: %w", impErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close staging db: %w", closeErr)
		}
		return nil
	}(); err != nil {
		return err
	}

	rewritten, origSHA, outSHA := rwTracker.snapshot()
	if origSHA != "" && origSHA != expStats.SHA256 {
		return fmt.Errorf("sha256 mismatch between export (%s) and pre-rewrite import (%s)", expStats.SHA256, origSHA)
	}
	if rewritten {
		if impStats.SHA256 != outSHA {
			return fmt.Errorf("sha256 mismatch between rewritten stream (%s) and import (%s)", outSHA, impStats.SHA256)
		}
	} else if impStats.SHA256 != expStats.SHA256 {
		return fmt.Errorf("sha256 mismatch between export (%s) and import (%s)", expStats.SHA256, impStats.SHA256)
	}
	if impStats.Collections != expStats.Collections || impStats.Documents != expStats.Documents {
		return fmt.Errorf("count mismatch between export (cols=%d docs=%d) and import (cols=%d docs=%d)",
			expStats.Collections, expStats.Documents, impStats.Collections, impStats.Documents)
	}

	// Step 3: Reopen staging DB fresh read-only and verify EVERY collection's
	// exact document count, persisted DocumentFormat, and ColumnStore encoding.
	verifiedFormats := make(map[string]string, len(srcFormats))
	if err := func() error {
		backend, cleanup, openErr := openTreeDBRO(stagingDir)
		if openErr != nil {
			return wrapDBOpenError("reopen staging db for verification", stagingDir, openErr)
		}
		mgr := collections.NewCollectionManager(backend)
		defer func() {
			_ = mgr.Close()
			_ = cleanup()
		}()

		reopenedMetas, lErr := mgr.ListCollections()
		if lErr != nil {
			return fmt.Errorf("list staging collections: %w", lErr)
		}
		if len(reopenedMetas) != len(srcFormats) {
			return fmt.Errorf("staging collection count %d != source collection count %d", len(reopenedMetas), len(srcFormats))
		}
		for name, srcFmt := range srcFormats {
			col, oErr := mgr.OpenCollection(name)
			if oErr != nil {
				return fmt.Errorf("verify staging collection %q: %w", name, oErr)
			}
			gotCount, cErr := countCollectionDocsExact(col)
			if cErr != nil {
				return fmt.Errorf("count staging collection %q: %w", name, cErr)
			}
			wantCount := expStats.CollectionCounts[name]
			if gotCount != wantCount {
				return fmt.Errorf("collection %q doc count mismatch after reopen: got %d, want %d", name, gotCount, wantCount)
			}
			meta := col.Meta()
			gotFmt := meta.Options.DocumentFormat
			if gotFmt == "" {
				gotFmt = collections.DocumentFormatJSON
			}
			wantFmt := expectedMigratedFormat(name, srcFmt, srcHasTypedStorage[name], targetFormat, overrides, preserveBSONVal, preserveTypedVal)
			if gotFmt != wantFmt {
				return fmt.Errorf("collection %q format mismatch after reopen: got %q, want %q", name, gotFmt, wantFmt)
			}
			if cs := meta.Options.ColumnStore; cs != nil && cs.Enabled && cs.RetainedPayload == collections.ColumnRetainedPayloadNonColumn {
				var wantEnc collections.ColumnRetainedPayloadEncoding
				switch gotFmt {
				case collections.DocumentFormatTemplateV1:
					wantEnc = collections.ColumnRetainedPayloadEncodingTemplateV1
				case collections.DocumentFormatJSON:
					wantEnc = collections.ColumnRetainedPayloadEncodingJSON
				}
				if wantEnc != "" && cs.RetainedPayloadEncoding != wantEnc {
					return fmt.Errorf("collection %q column_store retained_payload_encoding=%q after reopen, want %q", name, cs.RetainedPayloadEncoding, wantEnc)
				}
			}
			verifiedFormats[name] = string(gotFmt)
		}
		return nil
	}(); err != nil {
		return err
	}

	afterBytes := dirSizeBytes(stagingDir)

	// Step 4: Move original <db> -> timestamped backup and atomically rename
	// staging dir -> <db>, fsyncing parent directories and restoring backup if
	// the second rename fails.
	backupPath := filepath.Join(parentDir, fmt.Sprintf("%s.bak.%s", baseName, ts))
	if resolvedBackupRoot != "" {
		if mkErr := os.MkdirAll(resolvedBackupRoot, 0o755); mkErr != nil {
			return fmt.Errorf("create --backup-dir %q: %w", resolvedBackupRoot, mkErr)
		}
		backupPath = filepath.Join(resolvedBackupRoot, fmt.Sprintf("%s.bak.%s", baseName, ts))
	}

	if err := os.Rename(srcDir, backupPath); err != nil {
		return fmt.Errorf("move original db %q to backup %q: %w", srcDir, backupPath, err)
	}
	syncDirBestEffort(parentDir)
	if backupParent := filepath.Dir(backupPath); backupParent != parentDir {
		syncDirBestEffort(backupParent)
	}
	if err := os.Rename(stagingDir, srcDir); err != nil {
		rollbackErr := os.Rename(backupPath, srcDir)
		syncDirBestEffort(parentDir)
		if rollbackErr != nil {
			// Preserve both backup and staging directories for manual recovery.
			keepStaging = true
			return fmt.Errorf("swap staging db %q -> %q failed (%v) AND rollback %q -> %q failed (%v); both backup (%q) and verified staging (%q) preserved for manual recovery",
				stagingDir, srcDir, err, backupPath, srcDir, rollbackErr, backupPath, stagingDir)
		}
		return fmt.Errorf("swap staging db %q -> %q failed (original db restored from %q): %w", stagingDir, srcDir, backupPath, err)
	}
	keepStaging = true
	syncDirBestEffort(parentDir)

	beforeFormats := make(map[string]string, len(srcFormats))
	for k, v := range srcFormats {
		beforeFormats[k] = string(v)
	}
	savedBytes := beforeBytes - afterBytes
	var savedPct float64
	if beforeBytes > 0 {
		savedPct = float64(savedBytes) * 100.0 / float64(beforeBytes)
	}
	summary := dbMigrateSummary{
		DBDir:                   srcDir,
		BackupDir:               backupPath,
		TargetFormat:            string(targetFormat),
		DurabilityProfile:       string(targetProfile),
		Collections:             impStats.Collections,
		Documents:               impStats.Documents,
		SHA256:                  impStats.SHA256,
		BeforeBytes:             beforeBytes,
		AfterBytes:              afterBytes,
		SavedBytes:              savedBytes,
		SavedPct:                savedPct,
		ExportDurationMs:        float64(expStats.Duration.Microseconds()) / 1000.0,
		ImportDurationMs:        float64(impStats.Duration.Microseconds()) / 1000.0,
		TotalDurationMs:         float64(time.Since(totalStart).Microseconds()) / 1000.0,
		CollectionCounts:        impStats.CollectionCounts,
		CollectionFormatsBefore: beforeFormats,
		CollectionFormatsAfter:  verifiedFormats,
	}
	if !deleteJSONLOnReturn {
		summary.KeptJSONL = jsonlPath
	}

	b, err := jsoncodec.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

// expectedMigratedFormat mirrors gomap's collections.resolveTargetDocumentFormat
// exactly for all target formats.
func expectedMigratedFormat(
	name string,
	srcFmt collections.DocumentFormat,
	hasTypedStorage bool,
	targetFmt collections.DocumentFormat,
	overrides map[string]collections.DocumentFormat,
	preserveBSON bool,
	preserveTypedStorage bool,
) collections.DocumentFormat {
	if ov, ok := overrides[name]; ok && ov != "" {
		return ov
	}
	if targetFmt == "" {
		return srcFmt
	}
	if preserveBSON && srcFmt == collections.DocumentFormatBSON {
		return collections.DocumentFormatBSON
	}
	if preserveTypedStorage && hasTypedStorage {
		return srcFmt
	}
	return targetFmt
}

func countCollectionDocsExact(col *collections.Collection) (int64, error) {
	var total int64
	var afterID []byte
	const pageSize = 4096
	for {
		var lastID []byte
		more, err := col.ScanDocumentsAfterFunc(afterID, pageSize, func(rec collections.DocumentRecord) (bool, error) {
			lastID = append(lastID[:0], rec.ID...)
			total++
			return true, nil
		})
		if err != nil {
			return 0, err
		}
		if !more || len(lastID) == 0 {
			return total, nil
		}
		afterID = append(afterID[:0], lastID...)
	}
}

func dirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func hasDirSegment(parts []string, want string) bool {
	for _, p := range parts {
		if strings.EqualFold(p, want) {
			return true
		}
	}
	return false
}

func measureDBDiskBreakdown(dir string) dbDiskBreakdown {
	var b dbDiskBreakdown
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		sz := info.Size()
		b.TotalBytes += sz
		rel, rErr := filepath.Rel(dir, path)
		if rErr != nil {
			b.OtherBytes += sz
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		dirParts := parts[:len(parts)-1]
		base := info.Name()
		lowBase := strings.ToLower(base)

		switch {
		case hasDirSegment(dirParts, "wal") || strings.Contains(lowBase, "commitlog") || strings.HasPrefix(lowBase, "commit-"):
			b.WALBytes += sz
		case hasDirSegment(dirParts, "leaf_vlog"):
			b.LeafVlogBytes += sz
		case hasDirSegment(dirParts, "value_vlog"):
			b.ValueVlogBytes += sz
		case hasDirSegment(dirParts, "column_assets"):
			b.ColumnAssetsBytes += sz
		case lowBase == "index.db":
			b.IndexDBBytes += sz
		default:
			b.OtherBytes += sz
		}
		return nil
	})
	b.WALExcludedBytes = b.TotalBytes - b.WALBytes
	return b
}

func formatMiB(n int64) string {
	return fmt.Sprintf("%.2f MiB", float64(n)/(1024.0*1024.0))
}

func settleDBCompactLeafGenerations(ctx context.Context, backend *backenddb.DB, storage *backenddb.CompactStorageStats) error {
	if backend == nil || storage == nil {
		return nil
	}
	if storage.RemainingDebt.LeafGCGenerations == 0 &&
		storage.RemainingDebt.LeafGCBytes == 0 &&
		storage.LeafGenerationGC.GenerationsRetiring == 0 {
		return nil
	}
	if _, err := backend.LeafGenerationGC(ctx, backenddb.LeafGenerationGCOptions{
		ConvergeFallback:           true,
		DetachSealedCurrentWriters: true,
	}); err != nil {
		return fmt.Errorf("settle retiring leaf generations: %w", err)
	}
	return nil
}

func execDBCompact(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("db compact", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "TreeDB directory (or parent store/control dir containing treedb/ or db/)")
	maintain := fs.Bool("maintain", false, "Run full text-index maintenance + storage compaction instead of storage-only compaction")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON summary")
	// Use explicit CLI-only flags (do not inherit TREEDB_ENCRYPT_* env vars)
	// so running `db compact` against a plaintext control/repo DB in a daemon's
	// environment can never implicitly enable trace encryption or conflict with
	// inherited key settings.
	encryptAtRest := fs.Bool("encrypt-at-rest", false, "Enable AES-256-GCM encryption-at-rest for an encrypted DB (explicit CLI opt-in)")
	encryptKeyFile := fs.String("encrypt-key-file", "", "Path to key file for --encrypt-at-rest")
	encryptKeyEnv := fs.String("encrypt-key-env", "", "Environment variable name containing key material for --encrypt-at-rest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	keyRing, err := resolveEncryptionKeyRing(*encryptAtRest, *encryptKeyFile, *encryptKeyEnv)
	if err != nil {
		return err
	}

	srcDir, err := resolveTreeDBDir(*dbPath, true)
	if err != nil {
		return err
	}
	if !looksLikeTreeDBDir(srcDir) {
		return fmt.Errorf("directory %q does not look like a TreeDB database", srcDir)
	}

	before := measureDBDiskBreakdown(srcDir)
	mode := "compact-storage"
	if *maintain {
		mode = "maintain"
	}

	start := time.Now()
	if err := func() error {
		ctx, stop := signalContext()
		defer stop()
		profile := detectPersistedProfile(srcDir)
		backend, cleanup, openErr := openTreeDBRWWithKeyRing(srcDir, profile, keyRing)
		if openErr != nil {
			return wrapDBOpenError("open db", srcDir, openErr)
		}
		mgr := collections.NewCollectionManager(backend)

		compactOpts := collections.CompactStorageOptions{
			Mode:                               backenddb.CompactStorageFull,
			LeafPackForce:                      false,
			LeafPackMinExpectedReclaimBytes:    64 << 10,
			LeafPackMinExpectedReclaimRatioPPM: 250_000,
		}

		var opErr error
		if *maintain {
			if flushErr := mgr.FlushAll(); flushErr != nil {
				opErr = flushErr
			} else {
				mStats, mErr := mgr.MaintainTextIndexes(ctx, collections.TextIndexMaintenanceOptions{
					Force:                             true,
					RunStorageCompaction:              true,
					RunStorageCompactionOnStorageDebt: true,
					StorageCompactionOptions:          compactOpts,
				})
				if mErr != nil {
					opErr = mErr
				} else if mStats.StorageCompacted && mStats.StorageCompaction != nil {
					opErr = settleDBCompactLeafGenerations(ctx, backend, &mStats.StorageCompaction.Storage)
				} else {
					res, cErr := mgr.CompactStorage(ctx, compactOpts)
					if cErr != nil {
						opErr = cErr
					} else {
						opErr = settleDBCompactLeafGenerations(ctx, backend, &res.Storage)
					}
				}
			}
		} else {
			if flushErr := mgr.FlushAll(); flushErr != nil {
				opErr = flushErr
			} else {
				res, cErr := mgr.CompactStorage(ctx, compactOpts)
				if cErr != nil {
					opErr = cErr
				} else {
					opErr = settleDBCompactLeafGenerations(ctx, backend, &res.Storage)
				}
			}
		}

		closeErr := errors.Join(mgr.Close(), cleanup())
		if opErr != nil {
			return opErr
		}
		return closeErr
	}(); err != nil {
		return err
	}
	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0

	after := measureDBDiskBreakdown(srcDir)
	savedBytes := before.TotalBytes - after.TotalBytes
	var savedPct float64
	if before.TotalBytes > 0 {
		savedPct = float64(savedBytes) * 100.0 / float64(before.TotalBytes)
	}

	summary := dbCompactSummary{
		DBDir:      srcDir,
		Mode:       mode,
		Before:     before,
		After:      after,
		SavedBytes: savedBytes,
		SavedPct:   savedPct,
		ElapsedMs:  elapsedMs,
	}

	if *asJSON {
		b, err := jsoncodec.MarshalIndent(summary, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(b))
		return err
	}

	fmt.Fprintf(stdout, "TreeDB Compact (%s): %s\n", summary.Mode, summary.DBDir)
	fmt.Fprintf(stdout, "  Elapsed      : %.1f ms\n", summary.ElapsedMs)
	fmt.Fprintf(stdout, "  Total        : %s -> %s (saved %s, %.1f%%)\n",
		formatMiB(summary.Before.TotalBytes), formatMiB(summary.After.TotalBytes), formatMiB(summary.SavedBytes), summary.SavedPct)
	fmt.Fprintf(stdout, "  WAL-Excluded : %s -> %s\n",
		formatMiB(summary.Before.WALExcludedBytes), formatMiB(summary.After.WALExcludedBytes))
	fmt.Fprintf(stdout, "  index.db     : %s -> %s\n",
		formatMiB(summary.Before.IndexDBBytes), formatMiB(summary.After.IndexDBBytes))
	fmt.Fprintf(stdout, "  leaf_vlog    : %s -> %s\n",
		formatMiB(summary.Before.LeafVlogBytes), formatMiB(summary.After.LeafVlogBytes))
	fmt.Fprintf(stdout, "  value_vlog   : %s -> %s\n",
		formatMiB(summary.Before.ValueVlogBytes), formatMiB(summary.After.ValueVlogBytes))
	fmt.Fprintf(stdout, "  wal          : %s -> %s\n",
		formatMiB(summary.Before.WALBytes), formatMiB(summary.After.WALBytes))
	fmt.Fprintf(stdout, "  column_assets: %s -> %s\n",
		formatMiB(summary.Before.ColumnAssetsBytes), formatMiB(summary.After.ColumnAssetsBytes))
	fmt.Fprintf(stdout, "  other        : %s -> %s\n",
		formatMiB(summary.Before.OtherBytes), formatMiB(summary.After.OtherBytes))
	return nil
}
