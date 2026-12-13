package traces

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"github.com/zeebo/xxh3"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

const (
	// DefaultTailerScanBufBytes is the bounded bufio.Reader size for streaming JSONL files.
	DefaultTailerScanBufBytes = 64 << 10
	// DefaultTailerMaxLineBytes caps any single JSONL line to bound RAM usage.
	DefaultTailerMaxLineBytes = 4 << 20
	// DefaultTailerBatchSize is the max OTLP spans sent per POST /v1/traces request.
	DefaultTailerBatchSize = 64
	// DefaultTailerPayloadCap is the client-side per-field payload cap before shipping.
	DefaultTailerPayloadCap = 64 << 10
	// DefaultTailerHTTPTimeout is the HTTP client timeout for OTLP and presence posts.
	DefaultTailerHTTPTimeout = 15 * time.Second
	// DefaultTailerPresenceWarnInterval throttles repeated non-fatal presence sync warnings.
	DefaultTailerPresenceWarnInterval = 60 * time.Second
)

// FileCursor tracks incremental streaming progress for a single append-only log file.
// It is kept modular and self-contained for reuse by future session-ingest tailers (#83).
type FileCursor struct {
	// Generation distinguishes reused byte offsets after an observed rotation.
	Generation          uint64 `json:"generation,omitempty"`
	Offset              int64  `json:"offset"`
	Inode               uint64 `json:"inode,omitempty"`
	ModTimeNs           int64  `json:"mod_time_ns,omitempty"`
	Size                int64  `json:"size,omitempty"`
	LastStepNs          int64  `json:"last_step_ns,omitempty"`
	DisplayName         string `json:"display_name,omitempty"`
	LatestPromptPreview string `json:"latest_prompt_preview,omitempty"`
	ActiveRepo          string `json:"active_repo,omitempty"`
	TokenInputTotal     int64  `json:"token_input_total,omitempty"`
	TokenOutputTotal    int64  `json:"token_output_total,omitempty"`
	TokenCacheRead      int64  `json:"token_cache_read,omitempty"`
}

// CursorStore persists a map of session/file cursors atomically as compact JSON.
type CursorStore struct {
	path    string
	mu      sync.RWMutex
	cursors map[string]FileCursor
}

// NewCursorStore creates a CursorStore backed by path.
func NewCursorStore(path string) *CursorStore {
	return &CursorStore{
		path:    strings.TrimSpace(path),
		cursors: make(map[string]FileCursor),
	}
}

// Load reads persisted cursors from disk. Missing files are treated as empty.
func (cs *CursorStore) Load() error {
	if cs == nil || cs.path == "" {
		return nil
	}
	raw, err := os.ReadFile(cs.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("traces: read cursor file %s: %w", cs.path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	loaded := make(map[string]FileCursor)
	var scratch []byte
	err = jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var fc FileCursor
		if err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
			var fErr error
			switch string(fk) {
			case "generation":
				fc.Generation, fErr = jsoncodec.Uint64(fv, fdt)
			case "offset":
				fc.Offset, fErr = jsoncodec.Int64(fv, fdt)
			case "inode":
				v, iErr := jsoncodec.Int64(fv, fdt)
				if iErr == nil && v >= 0 {
					fc.Inode = uint64(v)
				}
				fErr = iErr
			case "mod_time_ns":
				fc.ModTimeNs, fErr = jsoncodec.Int64(fv, fdt)
			case "size":
				fc.Size, fErr = jsoncodec.Int64(fv, fdt)
			case "last_step_ns":
				fc.LastStepNs, fErr = jsoncodec.Int64(fv, fdt)
			case "display_name":
				fc.DisplayName, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "latest_prompt_preview":
				fc.LatestPromptPreview, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "active_repo":
				fc.ActiveRepo, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "token_input_total":
				fc.TokenInputTotal, fErr = jsoncodec.Int64(fv, fdt)
			case "token_output_total":
				fc.TokenOutputTotal, fErr = jsoncodec.Int64(fv, fdt)
			case "token_cache_read":
				fc.TokenCacheRead, fErr = jsoncodec.Int64(fv, fdt)
			}
			return fErr
		}); err != nil {
			return err
		}
		loaded[string(key)] = fc
		return nil
	})
	if err != nil {
		return fmt.Errorf("traces: decode cursor file %s: %w", cs.path, err)
	}
	cs.mu.Lock()
	cs.cursors = loaded
	cs.mu.Unlock()
	return nil
}

// Save atomically writes all cursors to disk using a temp file + rename.
func (cs *CursorStore) Save() error {
	if cs == nil || cs.path == "" {
		return nil
	}
	cs.mu.RLock()
	snap := make(map[string]FileCursor, len(cs.cursors))
	for k, v := range cs.cursors {
		snap[k] = v
	}
	cs.mu.RUnlock()

	raw, err := jsoncodec.Marshal(snap)
	if err != nil {
		return fmt.Errorf("traces: marshal cursors: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(cs.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("traces: mkdir cursor dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".trace-tail-cursors-*.tmp")
	if err != nil {
		return fmt.Errorf("traces: create temp cursor file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("traces: write temp cursor file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("traces: close temp cursor file: %w", err)
	}
	if err := os.Rename(tmpPath, cs.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("traces: rename cursor file: %w", err)
	}
	return nil
}

// Get returns a copy of the cursor for key.
func (cs *CursorStore) Get(key string) (FileCursor, bool) {
	if cs == nil {
		return FileCursor{}, false
	}
	cs.mu.RLock()
	fc, ok := cs.cursors[key]
	cs.mu.RUnlock()
	return fc, ok
}

// Set updates the cursor for key in memory.
func (cs *CursorStore) Set(key string, fc FileCursor) {
	if cs == nil {
		return
	}
	cs.mu.Lock()
	cs.cursors[key] = fc
	cs.mu.Unlock()
}

// ScanCompleteLinesResult reports bytes/lines processed and the updated cursor.
type ScanCompleteLinesResult struct {
	Cursor    FileCursor
	BytesRead int64
	LinesRead int
	Rotated   bool
}

// ScanCompleteLines incrementally streams only complete newline-terminated lines
// from path starting at cur.Offset using a bounded reader buffer.
//
// Invariants:
//   - Never advances Cursor.Offset past an unterminated trailing line (missing '\n').
//   - Resets offset to 0 if the file inode changed or size shrank (truncation/rotation).
//   - Never loads the whole file into memory.
func ScanCompleteLines(path string, cur FileCursor, maxLineBytes int, fn func(lineOffset int64, line []byte) error) (ScanCompleteLinesResult, error) {
	return scanCompleteLines(path, cur, maxLineBytes, nil, fn)
}

func scanCompleteLines(path string, cur FileCursor, maxLineBytes int, onRotation func(uint64), fn func(lineOffset int64, line []byte) error) (ScanCompleteLinesResult, error) {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultTailerMaxLineBytes
	}
	res := ScanCompleteLinesResult{Cursor: cur}
	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return res, err
	}
	size := fi.Size()
	inode := statInode(fi)
	modNs := fi.ModTime().UnixNano()

	if (cur.Inode != 0 && inode != 0 && cur.Inode != inode) || size < cur.Offset {
		res.Cursor.Offset = 0
		res.Cursor.LastStepNs = 0
		res.Cursor.DisplayName = ""
		res.Cursor.LatestPromptPreview = ""
		res.Cursor.ActiveRepo = ""
		res.Cursor.TokenInputTotal = 0
		res.Cursor.TokenOutputTotal = 0
		res.Cursor.TokenCacheRead = 0
		res.Rotated = true
		res.Cursor.Generation++
		if onRotation != nil {
			onRotation(res.Cursor.Generation)
		}
	}
	res.Cursor.Inode = inode
	res.Cursor.ModTimeNs = modNs
	res.Cursor.Size = size

	if size <= res.Cursor.Offset {
		return res, nil
	}
	if _, err := f.Seek(res.Cursor.Offset, io.SeekStart); err != nil {
		return res, err
	}

	reader := bufio.NewReaderSize(f, DefaultTailerScanBufBytes)
	offset := res.Cursor.Offset
	var lineBuf []byte

	for {
		frag, readErr := reader.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			if len(lineBuf)+len(frag) <= maxLineBytes {
				lineBuf = append(lineBuf, frag...)
			} else {
				// Line exceeds maxLineBytes; drain until '\n' or EOF so RAM stays bounded.
				dropped := int64(len(lineBuf) + len(frag))
				lineBuf = lineBuf[:0]
				for errors.Is(readErr, bufio.ErrBufferFull) {
					frag, readErr = reader.ReadSlice('\n')
					dropped += int64(len(frag))
				}
				if readErr == nil {
					// Complete oversized line terminated by '\n'; advance past it.
					offset += dropped
					res.BytesRead += dropped
					res.Cursor.Offset = offset
					continue
				}
				// Unterminated oversized trailing line at EOF: do NOT advance offset.
				if errors.Is(readErr, io.EOF) {
					return res, nil
				}
				return res, readErr
			}
			continue
		}

		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return res, readErr
		}

		var complete []byte
		if len(lineBuf) > 0 {
			lineBuf = append(lineBuf, frag...)
			complete = lineBuf
		} else {
			complete = frag
		}

		if len(complete) == 0 {
			if errors.Is(readErr, io.EOF) {
				return res, nil
			}
			continue
		}

		// Partial-line safety: if EOF was reached without a trailing '\n',
		// do NOT process this partial line and do NOT advance res.Cursor.Offset.
		if complete[len(complete)-1] != '\n' {
			return res, nil
		}

		lineStart := offset
		lineLen := int64(len(complete))
		trimmed := bytes.TrimRight(complete, "\r\n")
		if err := fn(lineStart, trimmed); err != nil {
			return res, err
		}
		offset += lineLen
		res.BytesRead += lineLen
		res.LinesRead++
		res.Cursor.Offset = offset
		lineBuf = lineBuf[:0]

		if errors.Is(readErr, io.EOF) {
			return res, nil
		}
	}
}

func statInode(fi os.FileInfo) uint64 {
	if fi == nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino
	}
	return 0
}

// AGYTailerOptions configures the incremental AGY transcript.jsonl tailer.
type AGYTailerOptions struct {
	BrainDir          string
	Endpoint          string
	CursorFile        string
	Host              string
	BatchSize         int
	MaxLineBytes      int
	MaxPayloadBytes   int
	HTTPClient        *http.Client
	Logf              func(format string, args ...any)
	PresenceWarnEvery time.Duration
}

// TailerScanStats summarizes one ScanOnce pass across brainDir.
type TailerScanStats struct {
	FilesScanned int
	LinesRead    int
	BytesRead    int64
	SpansShipped int
	PresenceSent int
}

// AGYTailer incrementally tails AGY transcript.jsonl files, converts turns and
// tool calls into redacted OTLP JSON spans posted to POST <endpoint>/v1/traces,
// and syncs non-fatal presence heartbeats to POST <endpoint>/api/agents/heartbeat.
type AGYTailer struct {
	brainDir          string
	endpoint          string
	host              string
	batchSize         int
	maxLineBytes      int
	maxPayloadBytes   int
	client            *http.Client
	cursors           *CursorStore
	logf              func(format string, args ...any)
	presenceWarnEvery time.Duration

	warnMu           sync.Mutex
	lastPresenceWarn time.Time
}

// NewAGYTailer constructs an AGYTailer and loads any persisted cursors.
func NewAGYTailer(opts AGYTailerOptions) (*AGYTailer, error) {
	brainDir := strings.TrimSpace(opts.BrainDir)
	if brainDir == "" {
		return nil, errors.New("traces: brain dir is required")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(opts.Endpoint), "/")
	if endpoint == "" {
		endpoint = "http://127.0.0.1:7337"
	}
	endpoint = strings.TrimSuffix(endpoint, "/mcp")
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host, _ = os.Hostname()
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultTailerBatchSize
	}
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultTailerMaxLineBytes
	}
	maxPayload := opts.MaxPayloadBytes
	if maxPayload <= 0 {
		maxPayload = DefaultTailerPayloadCap
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: DefaultTailerHTTPTimeout}
	}
	warnEvery := opts.PresenceWarnEvery
	if warnEvery <= 0 {
		warnEvery = DefaultTailerPresenceWarnInterval
	}
	cs := NewCursorStore(opts.CursorFile)
	if err := cs.Load(); err != nil {
		return nil, err
	}
	return &AGYTailer{
		brainDir:          brainDir,
		endpoint:          endpoint,
		host:              host,
		batchSize:         batchSize,
		maxLineBytes:      maxLine,
		maxPayloadBytes:   maxPayload,
		client:            hc,
		cursors:           cs,
		logf:              opts.Logf,
		presenceWarnEvery: warnEvery,
	}, nil
}

// Run polls brainDir every pollInterval until ctx is canceled.
func (t *AGYTailer) Run(ctx context.Context, pollInterval time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	if _, err := t.ScanOnce(ctx); err != nil && ctx.Err() == nil {
		t.logWarn("initial scan error: %v", err)
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := t.ScanOnce(ctx); err != nil && ctx.Err() == nil {
				t.logWarn("scan error: %v", err)
			}
		}
	}
}

// ScanOnce discovers and incrementally processes all transcript.jsonl files under brainDir.
func (t *AGYTailer) ScanOnce(ctx context.Context) (TailerScanStats, error) {
	var total TailerScanStats
	entries, err := os.ReadDir(t.brainDir)
	if err != nil {
		if os.IsNotExist(err) {
			return total, nil
		}
		return total, fmt.Errorf("traces: read brain dir %s: %w", t.brainDir, err)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	dirtyCursors := false
	var firstErr error
	for _, ent := range entries {
		if ctx.Err() != nil {
			break
		}
		if !ent.IsDir() {
			continue
		}
		convID := ent.Name()
		if convID == "" || strings.HasPrefix(convID, ".") {
			continue
		}
		transcriptPath := filepath.Join(t.brainDir, convID, ".system_generated", "logs", "transcript.jsonl")
		fi, err := os.Stat(transcriptPath)
		if err != nil || fi.IsDir() {
			continue
		}
		total.FilesScanned++

		cur, _ := t.cursors.Get(convID)
		fileStats, newCur, changed, err := t.tailOneFile(ctx, convID, transcriptPath, cur)
		total.LinesRead += fileStats.LinesRead
		total.BytesRead += fileStats.BytesRead
		total.SpansShipped += fileStats.SpansShipped
		total.PresenceSent += fileStats.PresenceSent
		if changed {
			t.cursors.Set(convID, newCur)
			dirtyCursors = true
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if dirtyCursors {
		if saveErr := t.cursors.Save(); saveErr != nil && firstErr == nil {
			return total, saveErr
		}
	}
	return total, firstErr
}

type agyToolCall struct {
	Name       string
	ArgsJSON   string
	ResultText string
	Error      string
	DurationMs int64
}

type agyTranscriptLine struct {
	StepIndex         int
	Source            string
	Type              string
	Status            string
	Error             string
	CreatedAt         string
	Model             string
	InputTokens       int64
	OutputTokens      int64
	ReasoningTokens   int64
	CacheReadTokens   int64
	CacheCreateTokens int64
	DurationMs        int64
	Content           string
	Thinking          string
	Prompt            string
	DisplayName       string
	Repo              string
	ToolCalls         []agyToolCall
}

type agyPresenceState struct {
	DisplayName         string
	LatestPromptPreview string
	ActiveRepo          string
	Model               string
	LastTool            string
	Status              string
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
}

func (t *AGYTailer) tailOneFile(ctx context.Context, convID, transcriptPath string, cur FileCursor) (TailerScanStats, FileCursor, bool, error) {
	var stats TailerScanStats
	traceID := deriveTraceID(convID)
	agentID := agyAgentID(convID)

	pres := agyPresenceState{
		DisplayName:         cur.DisplayName,
		LatestPromptPreview: cur.LatestPromptPreview,
		ActiveRepo:          cur.ActiveRepo,
		Status:              "working",
	}
	var (
		deltaInput       int64
		deltaOutput      int64
		deltaCacheRead   int64
		sawDisplayName   bool
		sawPromptPreview bool
		sawActiveRepo    bool
		resetForRotation bool
	)

	batch := make([]otlpJSONSpan, 0, t.batchSize)
	prevStepNs := cur.LastStepNs
	var scratch []byte

	// Checkpoint acknowledged batches so a later transient POST failure (e.g. HTTP 429)
	// never replays already-accepted prefix batches on the next polling pass.
	ackedCur := cur
	ackedChanged := false
	pendingAckOffset := false
	var (
		ackedDeltaInput     int64
		ackedDeltaOutput    int64
		ackedDeltaCacheRead int64
		ackedPrevStepNs     int64
		ackedPres           agyPresenceState
		ackedRotated        bool
		ackedSawDisplayName bool
		ackedSawPrompt      bool
		ackedSawActiveRepo  bool
	)

	commitAckedMeta := func(base FileCursor, offset int64) FileCursor {
		next := base
		next.Offset = offset
		next.LastStepNs = ackedPrevStepNs
		if ackedRotated {
			next.TokenInputTotal = ackedDeltaInput
			next.TokenOutputTotal = ackedDeltaOutput
			next.TokenCacheRead = ackedDeltaCacheRead
			if ackedSawDisplayName {
				next.DisplayName = ackedPres.DisplayName
			} else {
				next.DisplayName = ""
			}
			if ackedSawPrompt {
				next.LatestPromptPreview = ackedPres.LatestPromptPreview
			} else {
				next.LatestPromptPreview = ""
			}
			if ackedSawActiveRepo {
				next.ActiveRepo = ackedPres.ActiveRepo
			} else {
				next.ActiveRepo = ""
			}
		} else {
			next.TokenInputTotal = cur.TokenInputTotal + ackedDeltaInput
			next.TokenOutputTotal = cur.TokenOutputTotal + ackedDeltaOutput
			next.TokenCacheRead = cur.TokenCacheRead + ackedDeltaCacheRead
			next.DisplayName = ackedPres.DisplayName
			next.LatestPromptPreview = ackedPres.LatestPromptPreview
			next.ActiveRepo = ackedPres.ActiveRepo
		}
		return next
	}

	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := t.postOTLPTraces(ctx, convID, agentID, pres.ActiveRepo, batch); err != nil {
			return err
		}
		stats.SpansShipped += len(batch)
		batch = batch[:0]
		ackedDeltaInput = deltaInput
		ackedDeltaOutput = deltaOutput
		ackedDeltaCacheRead = deltaCacheRead
		ackedPrevStepNs = prevStepNs
		ackedPres = pres
		ackedRotated = resetForRotation
		ackedSawDisplayName = sawDisplayName
		ackedSawPrompt = sawPromptPreview
		ackedSawActiveRepo = sawActiveRepo
		pendingAckOffset = true
		return nil
	}

	generation := cur.Generation
	scanRes, err := scanCompleteLines(transcriptPath, cur, t.maxLineBytes, func(nextGeneration uint64) {
		generation = nextGeneration
		resetForRotation = true
		prevStepNs = 0
		pres.DisplayName, pres.LatestPromptPreview, pres.ActiveRepo = "", "", ""
	}, func(lineOffset int64, line []byte) error {
		if pendingAckOffset {
			ackedCur = commitAckedMeta(ackedCur, lineOffset)
			ackedChanged = true
			pendingAckOffset = false
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return nil
		}
		parsed, ok := parseAGYTranscriptLine(trimmed, &scratch)
		if !ok {
			return nil
		}

		startNs := parseAGYTimestampNs(parsed.CreatedAt)
		if startNs <= 0 {
			startNs = time.Now().UTC().UnixNano()
		}
		durMs := parsed.DurationMs
		if durMs <= 0 && prevStepNs > 0 && startNs > prevStepNs {
			deltaMs := (startNs - prevStepNs) / int64(time.Millisecond)
			if deltaMs > 0 && deltaMs < int64((30*time.Minute)/time.Millisecond) {
				durMs = deltaMs
			}
		}
		prevStepNs = startNs

		// Update presence metadata from this line.
		if parsed.Repo != "" {
			pres.ActiveRepo = parsed.Repo
			sawActiveRepo = true
		}
		if parsed.DisplayName != "" {
			pres.DisplayName = redactAndClip(parsed.DisplayName, 80)
			sawDisplayName = true
		}
		if parsed.Model != "" {
			pres.Model = parsed.Model
		}
		if strings.EqualFold(parsed.Status, "ERROR") || parsed.Error != "" {
			pres.Status = "failed"
		} else {
			pres.Status = "working"
		}
		deltaInput += parsed.InputTokens
		deltaOutput += parsed.OutputTokens
		deltaCacheRead += parsed.CacheReadTokens

		promptCandidate := parsed.Prompt
		if promptCandidate == "" && (strings.EqualFold(parsed.Source, "USER") || strings.EqualFold(parsed.Type, "USER_INPUT")) {
			promptCandidate = parsed.Content
		}
		if promptCandidate != "" {
			preview := redactAndClip(promptCandidate, 160)
			pres.LatestPromptPreview = preview
			sawPromptPreview = true
			if pres.DisplayName == "" {
				pres.DisplayName = redactAndClip(promptCandidate, 60)
				sawDisplayName = true
			}
		}

		spans := t.buildSpansFromLine(convID, traceID, generation, lineOffset, startNs, durMs, parsed)
		for _, tc := range parsed.ToolCalls {
			if tc.Name != "" {
				pres.LastTool = tc.Name
			}
		}
		batch = append(batch, spans...)
		if len(batch) >= t.batchSize {
			return flushBatch()
		}
		return nil
	})
	if err != nil {
		if ackedChanged {
			ackedCur.Generation = scanRes.Cursor.Generation
			ackedCur.Inode = scanRes.Cursor.Inode
			ackedCur.ModTimeNs = scanRes.Cursor.ModTimeNs
			ackedCur.Size = scanRes.Cursor.Size
			return stats, ackedCur, true, err
		}
		return stats, cur, false, err
	}
	if err := flushBatch(); err != nil {
		if pendingAckOffset {
			ackedCur = commitAckedMeta(scanRes.Cursor, scanRes.Cursor.Offset)
			ackedChanged = true
		}
		if ackedChanged {
			ackedCur.Generation = scanRes.Cursor.Generation
			ackedCur.Inode = scanRes.Cursor.Inode
			ackedCur.ModTimeNs = scanRes.Cursor.ModTimeNs
			ackedCur.Size = scanRes.Cursor.Size
			return stats, ackedCur, true, err
		}
		return stats, cur, false, err
	}

	if scanRes.Rotated {
		pres.InputTokens = deltaInput
		pres.OutputTokens = deltaOutput
		pres.CacheReadTokens = deltaCacheRead
		if !sawDisplayName {
			pres.DisplayName = ""
		}
		if !sawPromptPreview {
			pres.LatestPromptPreview = ""
		}
		if !sawActiveRepo {
			pres.ActiveRepo = ""
		}
	} else {
		pres.InputTokens = cur.TokenInputTotal + deltaInput
		pres.OutputTokens = cur.TokenOutputTotal + deltaOutput
		pres.CacheReadTokens = cur.TokenCacheRead + deltaCacheRead
	}

	stats.LinesRead = scanRes.LinesRead
	stats.BytesRead = scanRes.BytesRead
	newCur := scanRes.Cursor
	newCur.LastStepNs = prevStepNs
	newCur.DisplayName = pres.DisplayName
	newCur.LatestPromptPreview = pres.LatestPromptPreview
	newCur.ActiveRepo = pres.ActiveRepo
	newCur.TokenInputTotal = pres.InputTokens
	newCur.TokenOutputTotal = pres.OutputTokens
	newCur.TokenCacheRead = pres.CacheReadTokens

	changed := scanRes.LinesRead > 0 || scanRes.BytesRead > 0 || scanRes.Rotated || newCur.Offset != cur.Offset || newCur.Inode != cur.Inode
	if scanRes.LinesRead > 0 {
		if pres.DisplayName == "" {
			pres.DisplayName = agentID
		}
		if err := t.postPresenceHeartbeat(ctx, convID, agentID, pres); err != nil {
			t.logPresenceWarn("non-fatal presence heartbeat error (%s): %v", convID, err)
		} else {
			stats.PresenceSent++
		}
	}
	return stats, newCur, changed, nil
}

func (t *AGYTailer) buildSpansFromLine(convID, traceID string, generation uint64, lineOffset, startNs, durMs int64, line agyTranscriptLine) []otlpJSONSpan {
	endNs := startNs + durMs*int64(time.Millisecond)
	if endNs < startNs {
		endNs = startNs
	}

	parentSpanID := deriveSpanID(convID, generation, line.StepIndex, lineOffset, -1)
	opName := "chat"
	switch {
	case strings.EqualFold(line.Source, "USER") || strings.EqualFold(line.Type, "USER_INPUT"):
		opName = "user_input"
	case strings.EqualFold(line.Source, "SYSTEM") || strings.EqualFold(line.Type, "SYSTEM_MESSAGE"):
		opName = "system_message"
	case strings.EqualFold(line.Type, "PLANNER_RESPONSE"):
		opName = "chat"
	case line.Type != "":
		opName = strings.ToLower(line.Type)
	}

	attrs := make([]otlpJSONKV, 0, 12)
	attrs = append(attrs,
		otlpStrAttr("gen_ai.operation.name", opName),
		otlpStrAttr("gen_ai.conversation.id", convID),
		otlpIntAttr("agy.step_index", int64(line.StepIndex)),
	)
	if line.Source != "" {
		attrs = append(attrs, otlpStrAttr("agy.source", line.Source))
	}
	if line.Type != "" {
		attrs = append(attrs, otlpStrAttr("agy.type", line.Type))
	}
	if line.Model != "" {
		attrs = append(attrs, otlpStrAttr("gen_ai.request.model", line.Model))
	}
	if line.InputTokens > 0 {
		attrs = append(attrs, otlpIntAttr("gen_ai.usage.input_tokens", line.InputTokens))
	}
	if line.OutputTokens > 0 {
		attrs = append(attrs, otlpIntAttr("gen_ai.usage.output_tokens", line.OutputTokens))
	}
	if line.ReasoningTokens > 0 {
		attrs = append(attrs, otlpIntAttr("gen_ai.usage.reasoning_tokens", line.ReasoningTokens))
	}
	if line.CacheReadTokens > 0 {
		attrs = append(attrs, otlpIntAttr("gen_ai.usage.cache_read.input_tokens", line.CacheReadTokens))
	}
	if line.CacheCreateTokens > 0 {
		attrs = append(attrs, otlpIntAttr("gen_ai.usage.cache_creation.input_tokens", line.CacheCreateTokens))
	}

	contentRedacted := t.redactPayload(line.Content)
	promptRedacted := t.redactPayload(line.Prompt)
	if opName == "user_input" || opName == "system_message" {
		if promptRedacted != "" {
			attrs = append(attrs, otlpStrAttr("gen_ai.prompt", promptRedacted))
		} else if contentRedacted != "" {
			attrs = append(attrs, otlpStrAttr("gen_ai.prompt", contentRedacted))
		}
	} else {
		if promptRedacted != "" {
			attrs = append(attrs, otlpStrAttr("gen_ai.prompt", promptRedacted))
		}
		if contentRedacted != "" {
			attrs = append(attrs, otlpStrAttr("gen_ai.completion", contentRedacted))
		}
	}

	status := otlpJSONStatus{Code: 1}
	if strings.EqualFold(line.Status, "ERROR") || line.Error != "" {
		status.Code = 2
		status.Message = t.redactPayload(line.Error)
		if status.Message == "" {
			status.Message = "step error"
		}
	}

	spans := make([]otlpJSONSpan, 0, 1+len(line.ToolCalls))
	spans = append(spans, otlpJSONSpan{
		TraceID:           traceID,
		SpanID:            parentSpanID,
		Name:              opName,
		StartTimeUnixNano: strconv.FormatInt(startNs, 10),
		EndTimeUnixNano:   strconv.FormatInt(endNs, 10),
		Attributes:        attrs,
		Status:            status,
	})

	for idx, tc := range line.ToolCalls {
		toolName := strings.TrimSpace(tc.Name)
		if toolName == "" {
			continue
		}
		toolSpanID := deriveSpanID(convID, generation, line.StepIndex, lineOffset, idx)
		toolEndNs := startNs + tc.DurationMs*int64(time.Millisecond)
		if toolEndNs < startNs {
			toolEndNs = startNs
		}
		tAttrs := []otlpJSONKV{
			otlpStrAttr("gen_ai.operation.name", "execute_tool"),
			otlpStrAttr("gen_ai.tool.name", toolName),
			otlpStrAttr("gen_ai.conversation.id", convID),
		}
		if tc.ArgsJSON != "" {
			tAttrs = append(tAttrs, otlpStrAttr("gen_ai.tool.call.arguments", t.redactPayload(tc.ArgsJSON)))
		}
		if tc.ResultText != "" {
			tAttrs = append(tAttrs, otlpStrAttr("gen_ai.tool.call.result", t.redactPayload(tc.ResultText)))
		}
		tStatus := otlpJSONStatus{Code: 1}
		if tc.Error != "" {
			tStatus.Code = 2
			tStatus.Message = t.redactPayload(tc.Error)
		}
		spans = append(spans, otlpJSONSpan{
			TraceID:           traceID,
			SpanID:            toolSpanID,
			ParentSpanID:      parentSpanID,
			Name:              "execute_tool " + toolName,
			StartTimeUnixNano: strconv.FormatInt(startNs, 10),
			EndTimeUnixNano:   strconv.FormatInt(toolEndNs, 10),
			Attributes:        tAttrs,
			Status:            tStatus,
		})
	}
	return spans
}

func (t *AGYTailer) redactPayload(s string) string {
	if s == "" {
		return ""
	}
	cleaned, _ := memory.RedactSecrets(s)
	if len(cleaned) > t.maxPayloadBytes {
		cleaned = truncateUTF8Bytes(cleaned, t.maxPayloadBytes)
	}
	return cleaned
}

func redactAndClip(s string, maxRunes int) string {
	cleaned, _ := memory.RedactSecrets(s)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}
	var b strings.Builder
	b.Grow(maxRunes + 3)
	n := 0
	for _, r := range cleaned {
		if n >= maxRunes-3 {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

type otlpJSONExportRequest struct {
	ResourceSpans []otlpJSONResourceSpans `json:"resourceSpans"`
}

type otlpJSONResourceSpans struct {
	Resource   otlpJSONResource     `json:"resource"`
	ScopeSpans []otlpJSONScopeSpans `json:"scopeSpans"`
}

type otlpJSONResource struct {
	Attributes []otlpJSONKV `json:"attributes"`
}

type otlpJSONScopeSpans struct {
	Spans []otlpJSONSpan `json:"spans"`
}

type otlpJSONSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpJSONKV   `json:"attributes,omitempty"`
	Status            otlpJSONStatus `json:"status"`
}

type otlpJSONStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type otlpJSONKV struct {
	Key   string       `json:"key"`
	Value otlpJSONAttr `json:"value"`
}

type otlpJSONAttr struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"`
}

func otlpStrAttr(k, v string) otlpJSONKV {
	val := v
	return otlpJSONKV{Key: k, Value: otlpJSONAttr{StringValue: &val}}
}

func otlpIntAttr(k string, v int64) otlpJSONKV {
	s := strconv.FormatInt(v, 10)
	return otlpJSONKV{Key: k, Value: otlpJSONAttr{IntValue: &s}}
}

func (t *AGYTailer) postOTLPTraces(ctx context.Context, convID, agentID, activeRepo string, spans []otlpJSONSpan) error {
	resAttrs := []otlpJSONKV{
		otlpStrAttr("service.name", "agy"),
		otlpStrAttr("treedb.client", "agy"),
		otlpStrAttr("treedb.session_id", convID),
		otlpStrAttr("treedb.agent_id", agentID),
	}
	if t.host != "" {
		resAttrs = append(resAttrs, otlpStrAttr("host.name", t.host))
	}
	if activeRepo != "" {
		resAttrs = append(resAttrs, otlpStrAttr("treedb.repo", activeRepo))
	}

	payload := otlpJSONExportRequest{
		ResourceSpans: []otlpJSONResourceSpans{
			{
				Resource:   otlpJSONResource{Attributes: resAttrs},
				ScopeSpans: []otlpJSONScopeSpans{{Spans: spans}},
			},
		},
	}
	raw, err := jsoncodec.Marshal(payload)
	if err != nil {
		return fmt.Errorf("traces: marshal OTLP payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint+"/v1/traces", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("traces: POST %s/v1/traces: %w", t.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("traces: POST %s/v1/traces returned HTTP %d", t.endpoint, resp.StatusCode)
	}
	return nil
}

// agyPresenceHeartbeatPayload matches coord.TouchPresenceInput JSON fields.
type agyPresenceHeartbeatPayload struct {
	AgentID             string `json:"agent_id"`
	SessionID           string `json:"session_id,omitempty"`
	Host                string `json:"host,omitempty"`
	Client              string `json:"client,omitempty"`
	Model               string `json:"model,omitempty"`
	Repo                string `json:"repo,omitempty"`
	Status              string `json:"status,omitempty"`
	LastTool            string `json:"last_tool,omitempty"`
	TokenInputTotal     int64  `json:"token_input_total,omitempty"`
	TokenCacheRead      int64  `json:"token_cache_read,omitempty"`
	TokenOutputTotal    int64  `json:"token_output_total,omitempty"`
	DisplayName         string `json:"display_name,omitempty"`
	LatestPromptPreview string `json:"latest_prompt_preview,omitempty"`
	ActiveRepo          string `json:"active_repo,omitempty"`
	ResumeCommand       string `json:"resume_command,omitempty"`
}

func (t *AGYTailer) postPresenceHeartbeat(ctx context.Context, convID, agentID string, pres agyPresenceState) error {
	payload := agyPresenceHeartbeatPayload{
		AgentID:             agentID,
		SessionID:           convID,
		Host:                t.host,
		Client:              "agy",
		Model:               pres.Model,
		Repo:                pres.ActiveRepo,
		Status:              pres.Status,
		LastTool:            pres.LastTool,
		TokenInputTotal:     pres.InputTokens + pres.CacheReadTokens,
		TokenCacheRead:      pres.CacheReadTokens,
		TokenOutputTotal:    pres.OutputTokens,
		DisplayName:         pres.DisplayName,
		LatestPromptPreview: pres.LatestPromptPreview,
		ActiveRepo:          pres.ActiveRepo,
		ResumeCommand:       "agy --resume " + convID,
	}
	raw, err := jsoncodec.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint+"/api/agents/heartbeat", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (t *AGYTailer) logWarn(format string, args ...any) {
	if t.logf != nil {
		t.logf(format, args...)
	}
}

func (t *AGYTailer) logPresenceWarn(format string, args ...any) {
	if t.logf == nil {
		return
	}
	now := time.Now()
	t.warnMu.Lock()
	shouldLog := t.lastPresenceWarn.IsZero() || now.Sub(t.lastPresenceWarn) >= t.presenceWarnEvery
	if shouldLog {
		t.lastPresenceWarn = now
	}
	t.warnMu.Unlock()
	if shouldLog {
		t.logf(format, args...)
	}
}

func parseAGYTranscriptLine(raw []byte, scratch *[]byte) (agyTranscriptLine, bool) {
	var out agyTranscriptLine
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "step_index":
			out.StepIndex, err = jsoncodec.Int(val, dt)
		case "source":
			out.Source, err = jsoncodec.String(val, dt, scratch)
		case "type":
			out.Type, err = jsoncodec.String(val, dt, scratch)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, scratch)
		case "error":
			out.Error, err = jsoncodec.String(val, dt, scratch)
		case "created_at", "timestamp":
			out.CreatedAt, err = jsoncodec.String(val, dt, scratch)
		case "model":
			out.Model, err = jsoncodec.String(val, dt, scratch)
		case "input_tokens":
			out.InputTokens, err = jsoncodec.Int64(val, dt)
		case "output_tokens":
			out.OutputTokens, err = jsoncodec.Int64(val, dt)
		case "reasoning_tokens":
			out.ReasoningTokens, err = jsoncodec.Int64(val, dt)
		case "cache_read_tokens":
			out.CacheReadTokens, err = jsoncodec.Int64(val, dt)
		case "cache_create_tokens", "cache_creation_tokens":
			out.CacheCreateTokens, err = jsoncodec.Int64(val, dt)
		case "duration_ms":
			out.DurationMs, err = jsoncodec.Int64(val, dt)
		case "content":
			out.Content, err = jsoncodec.String(val, dt, scratch)
		case "thinking":
			out.Thinking, err = jsoncodec.String(val, dt, scratch)
		case "prompt":
			out.Prompt, err = jsoncodec.String(val, dt, scratch)
		case "display_name", "title":
			out.DisplayName, err = jsoncodec.String(val, dt, scratch)
		case "repo", "active_repo":
			out.Repo, err = jsoncodec.String(val, dt, scratch)
		case "tool_calls":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return nil
					}
					var tc agyToolCall
					if tErr := jsoncodec.DecodeObject(elem, func(tk, tv []byte, tdt jsonparser.ValueType) error {
						var fErr error
						switch string(tk) {
						case "name", "tool_name":
							tc.Name, fErr = jsoncodec.String(tv, tdt, scratch)
						case "args", "arguments":
							if tdt == jsonparser.String {
								tc.ArgsJSON, fErr = jsoncodec.String(tv, tdt, scratch)
							} else {
								tc.ArgsJSON = string(jsoncodec.RawValue(tv, tdt))
							}
						case "result", "output":
							if tdt == jsonparser.String {
								tc.ResultText, fErr = jsoncodec.String(tv, tdt, scratch)
							} else {
								tc.ResultText = string(jsoncodec.RawValue(tv, tdt))
							}
						case "error":
							tc.Error, fErr = jsoncodec.String(tv, tdt, scratch)
						case "duration_ms":
							tc.DurationMs, fErr = jsoncodec.Int64(tv, tdt)
						}
						return fErr
					}); tErr != nil {
						return tErr
					}
					out.ToolCalls = append(out.ToolCalls, tc)
					return nil
				})
			}
		}
		return err
	})
	if err != nil {
		return agyTranscriptLine{}, false
	}
	if out.Type == "" && out.Source == "" && out.Content == "" && len(out.ToolCalls) == 0 && out.Error == "" {
		return agyTranscriptLine{}, false
	}
	return out, true
}

func parseAGYTimestampNs(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UnixNano()
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UnixNano()
	}
	return 0
}

func deriveTraceID(convID string) string {
	compact := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(convID), "-", ""))
	if len(compact) == 32 && isHexString(compact) {
		return compact
	}
	h := xxh3.HashString128(convID)
	var buf [16]byte
	binary.BigEndian.PutUint64(buf[:8], h.Hi)
	binary.BigEndian.PutUint64(buf[8:], h.Lo)
	return hex.EncodeToString(buf[:])
}

func deriveSpanID(convID string, generation uint64, stepIndex int, lineOffset int64, toolIdx int) string {
	h := xxh3.New()
	_, _ = h.WriteString(convID)
	_, _ = h.WriteString("|")
	var nums [24]byte
	binary.LittleEndian.PutUint64(nums[0:8], uint64(stepIndex))
	binary.LittleEndian.PutUint64(nums[8:16], uint64(lineOffset))
	binary.LittleEndian.PutUint64(nums[16:24], uint64(toolIdx+1))
	_, _ = h.Write(nums[:])
	// Keep the original IDs for existing cursors and unrotated transcripts.
	if generation != 0 {
		var g [8]byte
		binary.LittleEndian.PutUint64(g[:], generation)
		_, _ = h.Write(g[:])
	}
	var sum [8]byte
	binary.BigEndian.PutUint64(sum[:], h.Sum64())
	return hex.EncodeToString(sum[:])
}

func agyAgentID(convID string) string {
	short := strings.TrimSpace(convID)
	if len(short) > 8 {
		short = short[:8]
	}
	if short == "" {
		return "agy-session"
	}
	return "agy-" + short
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}
