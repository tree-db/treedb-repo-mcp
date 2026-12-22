package traces

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

const (
	// piHeartbeatFreshWindow bounds how recent a Pi session file's mtime or last
	// event timestamp must be to emit a live presence heartbeat on /api/agents/heartbeat.
	// Older archived sessions still ship OTLP spans without appearing actively working.
	piHeartbeatFreshWindow = 15 * time.Minute

	// DefaultPiMaxOTLPRequestBytes caps the encoded OTLP JSON request body size
	// (8 MiB, safely under DefaultOTLPMaxBodyBytes = 16 MiB even with JSON escaping).
	DefaultPiMaxOTLPRequestBytes = 8 << 20

	// piRacyMtimeGuardWindow avoids skipping full-content SHA-256 verification on
	// files modified within the last 2 seconds, preventing coarse filesystem mtime
	// granularity from masking sub-tick same-inode equal-size rewrites.
	piRacyMtimeGuardWindow = 2 * time.Second
)

// DefaultPiSessionsDir returns the default Pi v3 sessions directory (~/.pi/agent/sessions).
func DefaultPiSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "~/.pi/agent/sessions"
	}
	return filepath.Join(home, ".pi", "agent", "sessions")
}

// PiTailerOptions configures the incremental Pi v3 session JSONL tailer.
type PiTailerOptions struct {
	SessionsDir       string
	Endpoint          string
	CursorFile        string
	Host              string
	BatchSize         int
	MaxLineBytes      int
	MaxPayloadBytes   int
	MaxRequestBytes   int
	HTTPClient        *http.Client
	Logf              func(format string, args ...any)
	PresenceWarnEvery time.Duration
}

// piCursor persists incremental byte-offset/inode progress and session metadata
// for a single Pi v3 session JSONL file. Field names are a strict superset of
// FileCursor so CursorStore.Load remains forward-compatible with Pi cursor files.
type piCursor struct {
	Generation          uint64 `json:"generation,omitempty"`
	Offset              int64  `json:"offset"`
	Inode               uint64 `json:"inode,omitempty"`
	ModTimeNs           int64  `json:"mod_time_ns,omitempty"`
	Size                int64  `json:"size,omitempty"`
	ContentSHA256       string `json:"content_sha256,omitempty"`
	PartialLineOffset   int64  `json:"partial_line_offset,omitempty"`
	PartialLineSHA256   string `json:"partial_line_sha256,omitempty"`
	PartialSpansSent    int    `json:"partial_spans_sent,omitempty"`
	LastStepNs          int64  `json:"last_step_ns,omitempty"`
	LastObservedEventNs int64  `json:"last_observed_event_ns,omitempty"`
	SessionID           string `json:"session_id,omitempty"`
	CWD                 string `json:"cwd,omitempty"`
	Model               string `json:"model,omitempty"`
	Provider            string `json:"provider,omitempty"`
	DisplayName         string `json:"display_name,omitempty"`
	LatestPromptPreview string `json:"latest_prompt_preview,omitempty"`
	PendingUserPrompt   string `json:"pending_user_prompt,omitempty"`
	ActiveRepo          string `json:"active_repo,omitempty"`
	TokenInputTotal     int64  `json:"token_input_total,omitempty"`
	TokenOutputTotal    int64  `json:"token_output_total,omitempty"`
	TokenCacheRead      int64  `json:"token_cache_read,omitempty"`
	TokenCacheWrite     int64  `json:"token_cache_write,omitempty"`
	HeartbeatPending    bool   `json:"heartbeat_pending,omitempty"`
	PendingStatus       string `json:"pending_status,omitempty"`
	PendingLastTool     string `json:"pending_last_tool,omitempty"`
}

func (c piCursor) toFileCursor() FileCursor {
	return FileCursor{
		Generation:          c.Generation,
		Offset:              c.Offset,
		Inode:               c.Inode,
		ModTimeNs:           c.ModTimeNs,
		Size:                c.Size,
		LastStepNs:          c.LastStepNs,
		DisplayName:         c.DisplayName,
		LatestPromptPreview: c.LatestPromptPreview,
		ActiveRepo:          c.ActiveRepo,
		TokenInputTotal:     c.TokenInputTotal,
		TokenOutputTotal:    c.TokenOutputTotal,
		TokenCacheRead:      c.TokenCacheRead,
	}
}

func (c *piCursor) applyFileCursor(fc FileCursor) {
	c.Generation = fc.Generation
	c.Offset = fc.Offset
	c.Inode = fc.Inode
	c.ModTimeNs = fc.ModTimeNs
	c.Size = fc.Size
	c.LastStepNs = fc.LastStepNs
	c.DisplayName = fc.DisplayName
	c.LatestPromptPreview = fc.LatestPromptPreview
	c.ActiveRepo = fc.ActiveRepo
	c.TokenInputTotal = fc.TokenInputTotal
	c.TokenOutputTotal = fc.TokenOutputTotal
	c.TokenCacheRead = fc.TokenCacheRead
}

type piCursorStore struct {
	path    string
	mu      sync.RWMutex
	cursors map[string]piCursor
}

func newPiCursorStore(path string) *piCursorStore {
	return &piCursorStore{
		path:    strings.TrimSpace(path),
		cursors: make(map[string]piCursor),
	}
}

func (cs *piCursorStore) Load() error {
	if cs == nil || cs.path == "" {
		return nil
	}
	raw, err := os.ReadFile(cs.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("traces: read pi cursor file %s: %w", cs.path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	loaded := make(map[string]piCursor)
	var scratch []byte
	err = jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var pc piCursor
		if err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
			var fErr error
			switch string(fk) {
			case "generation":
				pc.Generation, fErr = jsoncodec.Uint64(fv, fdt)
			case "offset":
				pc.Offset, fErr = jsoncodec.Int64(fv, fdt)
			case "inode":
				v, iErr := jsoncodec.Int64(fv, fdt)
				if iErr == nil && v >= 0 {
					pc.Inode = uint64(v)
				}
				fErr = iErr
			case "mod_time_ns":
				pc.ModTimeNs, fErr = jsoncodec.Int64(fv, fdt)
			case "size":
				pc.Size, fErr = jsoncodec.Int64(fv, fdt)
			case "content_sha256":
				pc.ContentSHA256, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "partial_line_offset":
				pc.PartialLineOffset, fErr = jsoncodec.Int64(fv, fdt)
			case "partial_line_sha256":
				pc.PartialLineSHA256, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "partial_spans_sent":
				pc.PartialSpansSent, fErr = jsoncodec.Int(fv, fdt)
			case "last_step_ns":
				pc.LastStepNs, fErr = jsoncodec.Int64(fv, fdt)
			case "last_observed_event_ns":
				pc.LastObservedEventNs, fErr = jsoncodec.Int64(fv, fdt)
			case "session_id":
				pc.SessionID, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "cwd":
				pc.CWD, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "model":
				pc.Model, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "provider":
				pc.Provider, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "display_name":
				pc.DisplayName, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "latest_prompt_preview":
				pc.LatestPromptPreview, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "pending_user_prompt":
				pc.PendingUserPrompt, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "active_repo":
				pc.ActiveRepo, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "token_input_total":
				pc.TokenInputTotal, fErr = jsoncodec.Int64(fv, fdt)
			case "token_output_total":
				pc.TokenOutputTotal, fErr = jsoncodec.Int64(fv, fdt)
			case "token_cache_read":
				pc.TokenCacheRead, fErr = jsoncodec.Int64(fv, fdt)
			case "token_cache_write":
				pc.TokenCacheWrite, fErr = jsoncodec.Int64(fv, fdt)
			case "heartbeat_pending":
				pc.HeartbeatPending, fErr = jsoncodec.Bool(fv, fdt)
			case "pending_status":
				pc.PendingStatus, fErr = jsoncodec.String(fv, fdt, &scratch)
			case "pending_last_tool":
				pc.PendingLastTool, fErr = jsoncodec.String(fv, fdt, &scratch)
			}
			return fErr
		}); err != nil {
			return err
		}
		loaded[string(key)] = pc
		return nil
	})
	if err != nil {
		return fmt.Errorf("traces: decode pi cursor file %s: %w", cs.path, err)
	}
	cs.mu.Lock()
	cs.cursors = loaded
	cs.mu.Unlock()
	return nil
}

func (cs *piCursorStore) Save() error {
	if cs == nil || cs.path == "" {
		return nil
	}
	cs.mu.RLock()
	snap := make(map[string]piCursor, len(cs.cursors))
	for k, v := range cs.cursors {
		snap[k] = v
	}
	cs.mu.RUnlock()

	raw, err := jsoncodec.Marshal(snap)
	if err != nil {
		return fmt.Errorf("traces: marshal pi cursors: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(cs.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("traces: mkdir pi cursor dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".trace-tail-pi-cursors-*.tmp")
	if err != nil {
		return fmt.Errorf("traces: create temp pi cursor file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("traces: write temp pi cursor file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("traces: close temp pi cursor file: %w", err)
	}
	if err := os.Rename(tmpPath, cs.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("traces: rename pi cursor file: %w", err)
	}
	return nil
}

func (cs *piCursorStore) Get(key string) (piCursor, bool) {
	if cs == nil {
		return piCursor{}, false
	}
	cs.mu.RLock()
	pc, ok := cs.cursors[key]
	cs.mu.RUnlock()
	return pc, ok
}

func (cs *piCursorStore) Set(key string, pc piCursor) {
	if cs == nil {
		return
	}
	cs.mu.Lock()
	cs.cursors[key] = pc
	cs.mu.Unlock()
}

// PiTailer incrementally tails Pi v3 session JSONL files under SessionsDir,
// converts assistant turns and tool calls into redacted OTLP JSON spans posted
// to POST <endpoint>/v1/traces, and syncs non-fatal presence heartbeats to
// POST <endpoint>/api/agents/heartbeat.
type PiTailer struct {
	sessionsDir          string
	endpoint             string
	host                 string
	batchSize            int
	maxLineBytes         int
	maxPayloadBytes      int
	maxRequestBytes      int
	client               *http.Client
	cursors              *piCursorStore
	logf                 func(format string, args ...any)
	presenceWarnEvery    time.Duration
	heartbeatFreshWindow time.Duration
	nowFn                func() time.Time

	warnMu           sync.Mutex
	lastPresenceWarn time.Time

	dirtyCursors atomic.Bool

	repoCacheMu sync.RWMutex
	repoCache   map[string]string
}

// NewPiTailer constructs a PiTailer and loads any persisted Pi cursors.
func NewPiTailer(opts PiTailerOptions) (*PiTailer, error) {
	sessionsDir := strings.TrimSpace(opts.SessionsDir)
	if sessionsDir == "" {
		return nil, errors.New("traces: pi sessions dir is required")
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
	maxRequest := opts.MaxRequestBytes
	if maxRequest <= 0 {
		maxRequest = DefaultPiMaxOTLPRequestBytes
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: DefaultTailerHTTPTimeout}
	}
	warnEvery := opts.PresenceWarnEvery
	if warnEvery <= 0 {
		warnEvery = DefaultTailerPresenceWarnInterval
	}
	cs := newPiCursorStore(opts.CursorFile)
	if err := cs.Load(); err != nil {
		return nil, err
	}
	return &PiTailer{
		sessionsDir:          sessionsDir,
		endpoint:             endpoint,
		host:                 host,
		batchSize:            batchSize,
		maxLineBytes:         maxLine,
		maxPayloadBytes:      maxPayload,
		maxRequestBytes:      maxRequest,
		client:               hc,
		cursors:              cs,
		logf:                 opts.Logf,
		presenceWarnEvery:    warnEvery,
		heartbeatFreshWindow: piHeartbeatFreshWindow,
		nowFn:                time.Now,
		repoCache:            make(map[string]string, 16),
	}, nil
}

// Run polls sessionsDir every pollInterval until ctx is canceled.
func (t *PiTailer) Run(ctx context.Context, pollInterval time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	if _, err := t.ScanOnce(ctx); err != nil && ctx.Err() == nil {
		t.logWarn("pi tailer initial scan error: %v", err)
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := t.ScanOnce(ctx); err != nil && ctx.Err() == nil {
				t.logWarn("pi tailer scan error: %v", err)
			}
		}
	}
}

// ScanOnce recursively discovers and incrementally processes all *.jsonl files under sessionsDir.
func (t *PiTailer) ScanOnce(ctx context.Context) (TailerScanStats, error) {
	var total TailerScanStats
	fi, err := os.Stat(t.sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return total, nil
		}
		return total, fmt.Errorf("traces: stat pi sessions dir %s: %w", t.sessionsDir, err)
	}
	if !fi.IsDir() {
		return total, nil
	}

	walkRoot := t.sessionsDir
	if resolved, evalErr := filepath.EvalSymlinks(t.sessionsDir); evalErr == nil && resolved != "" {
		walkRoot = resolved
	}

	var paths []string
	var firstWalkErr error
	walkErr := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			if firstWalkErr == nil {
				firstWalkErr = fmt.Errorf("traces: walk pi sessions path %s: %w", path, err)
			}
			t.logWarn("pi tailer walk error (%s): %v", path, err)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if path != walkRoot && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".jsonl") {
			return nil
		}
		info, statErr := os.Lstat(path)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				return nil
			}
			if firstWalkErr == nil {
				firstWalkErr = fmt.Errorf("traces: stat pi session file %s: %w", path, statErr)
			}
			t.logWarn("pi tailer stat error (%s): %v", path, statErr)
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) {
		return total, fmt.Errorf("traces: walk pi sessions dir %s: %w", t.sessionsDir, walkErr)
	}

	sort.Strings(paths)

	firstErr := firstWalkErr
	for _, sessionPath := range paths {
		if ctx.Err() != nil {
			break
		}
		rel, relErr := filepath.Rel(walkRoot, sessionPath)
		cursorKey := sessionPath
		if relErr == nil && rel != "" {
			cursorKey = filepath.ToSlash(rel)
		}
		total.FilesScanned++

		cur, _ := t.cursors.Get(cursorKey)
		fileStats, newCur, changed, err := t.tailOneFile(ctx, sessionPath, cur)
		total.LinesRead += fileStats.LinesRead
		total.BytesRead += fileStats.BytesRead
		total.SpansShipped += fileStats.SpansShipped
		total.PresenceSent += fileStats.PresenceSent
		if changed {
			t.cursors.Set(cursorKey, newCur)
			t.dirtyCursors.Store(true)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if t.dirtyCursors.Load() {
		if saveErr := t.cursors.Save(); saveErr != nil {
			if firstErr == nil {
				return total, saveErr
			}
		} else {
			t.dirtyCursors.Store(false)
		}
	}
	return total, firstErr
}

type piToolCall struct {
	ID       string
	Name     string
	ArgsJSON string
}

type piSessionLine struct {
	Type             string
	ID               string
	Timestamp        string
	CWD              string
	Provider         string
	ModelID          string
	Role             string
	MessageTimestamp int64
	Model            string
	StopReason       string
	ErrorMessage     string
	DurationMs       int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	CostUSD          float64
	HasCost          bool // zero can be reported too
	TextContent      string
	ToolCalls        []piToolCall
	ToolResultName   string
}

type piPresenceState struct {
	SessionID           string
	CWD                 string
	DisplayName         string
	LatestPromptPreview string
	ActiveRepo          string
	Model               string
	Provider            string
	LastTool            string
	Status              string
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheWriteTokens    int64
}

func (t *PiTailer) tailOneFile(ctx context.Context, sessionPath string, cur piCursor) (TailerScanStats, piCursor, bool, error) {
	var stats TailerScanStats
	lfi, err := os.Lstat(sessionPath)
	if err != nil {
		if os.IsNotExist(err) {
			return stats, cur, false, nil
		}
		return stats, cur, false, fmt.Errorf("traces: stat pi session %s: %w", sessionPath, err)
	}
	if !lfi.Mode().IsRegular() {
		return stats, cur, false, nil
	}

	fallbackSessionID := piFallbackSessionID(sessionPath)
	sessionID := cur.SessionID
	if sessionID == "" {
		sessionID = fallbackSessionID
	}

	initStatus := "working"
	initLastTool := ""
	if cur.HeartbeatPending {
		if cur.PendingStatus != "" {
			initStatus = cur.PendingStatus
		}
		initLastTool = cur.PendingLastTool
	}
	pres := piPresenceState{
		SessionID:           sessionID,
		CWD:                 cur.CWD,
		DisplayName:         cur.DisplayName,
		LatestPromptPreview: cur.LatestPromptPreview,
		ActiveRepo:          cur.ActiveRepo,
		Model:               cur.Model,
		Provider:            cur.Provider,
		LastTool:            initLastTool,
		Status:              initStatus,
	}
	var (
		deltaInput         int64
		deltaOutput        int64
		deltaCacheRead     int64
		deltaCacheWrite    int64
		sawSessionID       bool
		sawCWD             bool
		sawDisplayName     bool
		sawPromptPreview   bool
		sawActiveRepo      bool
		sawModel           bool
		sawProvider        bool
		recognizedActivity bool
		resetForRotation   bool
		pendingUserPrompt  = cur.PendingUserPrompt
	)

	batch := make([]piOTLPJSONSpan, 0, t.batchSize)
	prevStepNs := cur.LastStepNs
	lastObservedEventNs := cur.LastObservedEventNs
	generation := cur.Generation
	var scratch []byte

	type piCursorSnapshot struct {
		generation          uint64
		deltaInput          int64
		deltaOutput         int64
		deltaCacheRead      int64
		deltaCacheWrite     int64
		prevStepNs          int64
		lastObservedEventNs int64
		pres                piPresenceState
		pendingUserPrompt   string
		rotated             bool
		sawSessionID        bool
		sawCWD              bool
		sawDisplayName      bool
		sawPrompt           bool
		sawActiveRepo       bool
		sawModel            bool
		sawProvider         bool
		recognizedActivity  bool
	}
	captureSnap := func() piCursorSnapshot {
		return piCursorSnapshot{
			generation:          generation,
			deltaInput:          deltaInput,
			deltaOutput:         deltaOutput,
			deltaCacheRead:      deltaCacheRead,
			deltaCacheWrite:     deltaCacheWrite,
			prevStepNs:          prevStepNs,
			lastObservedEventNs: lastObservedEventNs,
			pres:                pres,
			pendingUserPrompt:   pendingUserPrompt,
			rotated:             resetForRotation,
			sawSessionID:        sawSessionID,
			sawCWD:              sawCWD,
			sawDisplayName:      sawDisplayName,
			sawPrompt:           sawPromptPreview,
			sawActiveRepo:       sawActiveRepo,
			sawModel:            sawModel,
			sawProvider:         sawProvider,
			recognizedActivity:  recognizedActivity,
		}
	}

	buildCursorFromSnap := func(base piCursor, offset int64, snap piCursorSnapshot, preserveHeartbeat bool) piCursor {
		next := base
		next.Generation = snap.generation
		next.Offset = offset
		next.PartialLineOffset = 0
		next.PartialLineSHA256 = ""
		next.PartialSpansSent = 0
		next.LastStepNs = snap.prevStepNs
		next.LastObservedEventNs = snap.lastObservedEventNs
		next.PendingUserPrompt = snap.pendingUserPrompt
		if snap.rotated {
			next.TokenInputTotal = snap.deltaInput
			next.TokenOutputTotal = snap.deltaOutput
			next.TokenCacheRead = snap.deltaCacheRead
			next.TokenCacheWrite = snap.deltaCacheWrite
			if snap.sawSessionID {
				next.SessionID = snap.pres.SessionID
			} else {
				next.SessionID = fallbackSessionID
			}
			if snap.sawCWD {
				next.CWD = snap.pres.CWD
			} else {
				next.CWD = ""
			}
			if snap.sawDisplayName {
				next.DisplayName = snap.pres.DisplayName
			} else {
				next.DisplayName = ""
			}
			if snap.sawPrompt {
				next.LatestPromptPreview = snap.pres.LatestPromptPreview
			} else {
				next.LatestPromptPreview = ""
			}
			if snap.sawActiveRepo {
				next.ActiveRepo = snap.pres.ActiveRepo
			} else {
				next.ActiveRepo = ""
			}
			if snap.sawModel {
				next.Model = snap.pres.Model
			} else {
				next.Model = ""
			}
			if snap.sawProvider {
				next.Provider = snap.pres.Provider
			} else {
				next.Provider = ""
			}
		} else {
			next.TokenInputTotal = cur.TokenInputTotal + snap.deltaInput
			next.TokenOutputTotal = cur.TokenOutputTotal + snap.deltaOutput
			next.TokenCacheRead = cur.TokenCacheRead + snap.deltaCacheRead
			next.TokenCacheWrite = cur.TokenCacheWrite + snap.deltaCacheWrite
			next.SessionID = snap.pres.SessionID
			next.CWD = snap.pres.CWD
			next.DisplayName = snap.pres.DisplayName
			next.LatestPromptPreview = snap.pres.LatestPromptPreview
			next.ActiveRepo = snap.pres.ActiveRepo
			next.Model = snap.pres.Model
			next.Provider = snap.pres.Provider
		}
		// Never carry pending heartbeat metadata across a session rotation / generation boundary.
		if snap.rotated || snap.generation != cur.Generation {
			next.HeartbeatPending = false
			next.PendingStatus = ""
			next.PendingLastTool = ""
		} else {
			next.HeartbeatPending = cur.HeartbeatPending
			next.PendingStatus = cur.PendingStatus
			next.PendingLastTool = cur.PendingLastTool
		}
		if preserveHeartbeat && snap.recognizedActivity && next.SessionID != "" {
			next.HeartbeatPending = true
			next.PendingStatus = snap.pres.Status
			next.PendingLastTool = snap.pres.LastTool
		}
		return next
	}

	type piBufferedSpanOrigin struct {
		lineStartOffset   int64
		lineEndOffset     int64
		preContentSHA256  string
		postContentSHA256 string
		lineSHA256        string
		spanIndexInLine   int
		totalSpansInLine  int
		preLineSnap       piCursorSnapshot
		postLineSnap      piCursorSnapshot
	}
	batchOrigins := make([]piBufferedSpanOrigin, 0, t.batchSize)

	ackedCur := cur
	ackedChanged := false
	ackedHasCompletedLine := false
	ackedCompHeartbeat := false
	ackedCompStatus := ""
	ackedCompLastTool := ""

	postBatchSlice := func(spans []piOTLPJSONSpan) (int, error) {
		if len(spans) == 0 {
			return 0, nil
		}
		sid := pres.SessionID
		if sid == "" {
			sid = fallbackSessionID
		}
		sent, err := t.postOTLPTraces(ctx, sid, piAgentID(sid), pres.ActiveRepo, spans)
		stats.SpansShipped += sent
		return sent, err
	}

	// flushBufferedBatch ships all buffered spans and checkpoints exact per-line /
	// mid-line progress even when an internal size/413 split partially succeeds before
	// returning an error (both during mid-scan flushes and the final EOF flush).
	flushBufferedBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		sent, err := postBatchSlice(batch)
		if sent > 0 {
			if sent > len(batchOrigins) {
				sent = len(batchOrigins)
			}
			lastOrigin := batchOrigins[sent-1]
			if lastOrigin.spanIndexInLine+1 >= lastOrigin.totalSpansInLine {
				// Last accepted span completed its line.
				ackedCur = buildCursorFromSnap(ackedCur, lastOrigin.lineEndOffset, lastOrigin.postLineSnap, true)
				ackedCur.ContentSHA256 = lastOrigin.postContentSHA256
				ackedChanged = true
				ackedHasCompletedLine = true
				ackedCompHeartbeat = ackedCur.HeartbeatPending
				ackedCompStatus = ackedCur.PendingStatus
				ackedCompLastTool = ackedCur.PendingLastTool
			} else {
				// Last accepted span was mid-line; check whether any earlier line in this
				// batch completed before this line started.
				completedEarlierInBatch := batchOrigins[0].lineStartOffset < lastOrigin.lineStartOffset
				preserveHB := completedEarlierInBatch
				ackedCur = buildCursorFromSnap(ackedCur, lastOrigin.lineStartOffset, lastOrigin.preLineSnap, preserveHB)
				ackedCur.ContentSHA256 = lastOrigin.preContentSHA256
				if !completedEarlierInBatch && ackedHasCompletedLine && ackedCompHeartbeat && !lastOrigin.preLineSnap.rotated && lastOrigin.preLineSnap.generation == ackedCur.Generation {
					ackedCur.HeartbeatPending = true
					ackedCur.PendingStatus = ackedCompStatus
					ackedCur.PendingLastTool = ackedCompLastTool
				} else if completedEarlierInBatch {
					ackedHasCompletedLine = true
					ackedCompHeartbeat = ackedCur.HeartbeatPending
					ackedCompStatus = ackedCur.PendingStatus
					ackedCompLastTool = ackedCur.PendingLastTool
				}
				ackedCur.PartialLineOffset = lastOrigin.lineStartOffset
				ackedCur.PartialLineSHA256 = lastOrigin.lineSHA256
				ackedCur.PartialSpansSent = lastOrigin.spanIndexInLine + 1
				ackedChanged = true
			}
		}
		if err != nil {
			return err
		}
		batch = batch[:0]
		batchOrigins = batchOrigins[:0]
		return nil
	}

	resumePartialOffset := cur.PartialLineOffset
	resumePartialSHA256 := cur.PartialLineSHA256
	resumePartialSent := cur.PartialSpansSent
	scanRes, err := scanPiCompleteLines(sessionPath, cur.toFileCursor(), cur.ContentSHA256, cur.HeartbeatPending, t.maxLineBytes, func(nextGeneration uint64) {
		generation = nextGeneration
		resetForRotation = true
		resumePartialOffset = 0
		resumePartialSHA256 = ""
		resumePartialSent = 0
		ackedHasCompletedLine = false
		ackedCompHeartbeat = false
		ackedCompStatus = ""
		ackedCompLastTool = ""
		prevStepNs = 0
		lastObservedEventNs = 0
		pendingUserPrompt = ""
		pres.SessionID = fallbackSessionID
		pres.CWD = ""
		pres.DisplayName = ""
		pres.LatestPromptPreview = ""
		pres.ActiveRepo = ""
		pres.Model = ""
		pres.Provider = ""
		pres.LastTool = ""
		pres.Status = "working"
	}, func(lineEndOffset int64) {
		// Invalidate any buffered user prompt when a complete oversized line is skipped
		// so an earlier user prompt can never attach to a later unrelated assistant turn.
		pendingUserPrompt = ""
		if resumePartialSent > 0 && lineEndOffset > resumePartialOffset {
			resumePartialOffset = 0
			resumePartialSHA256 = ""
			resumePartialSent = 0
		}
	}, func(lineMeta piScannedLineMeta, line []byte) error {
		lineOffset := lineMeta.StartOffset
		lineEndOffset := lineMeta.EndOffset
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return nil
		}
		parsed, ok := parsePiSessionLine(trimmed, &scratch)
		if !ok {
			return nil
		}

		lineTsNs := parseAGYTimestampNs(parsed.Timestamp)

		switch parsed.Type {
		case "session":
			recognizedActivity = true
			if id := strings.TrimSpace(parsed.ID); id != "" {
				pres.SessionID = id
				sawSessionID = true
			}
			if cwd := strings.TrimSpace(parsed.CWD); cwd != "" {
				pres.CWD = cwd
				sawCWD = true
				if repo := t.deriveActiveRepo(cwd); repo != "" {
					pres.ActiveRepo = repo
					sawActiveRepo = true
				}
			}
			if lineTsNs > 0 {
				prevStepNs = lineTsNs
			}
			recordObservedEventNs(&lastObservedEventNs, lineTsNs, parsed.MessageTimestamp, 0)
			return nil

		case "model_change":
			recognizedActivity = true
			if m := strings.TrimSpace(parsed.ModelID); m != "" {
				pres.Model = m
				sawModel = true
			}
			if p := strings.TrimSpace(parsed.Provider); p != "" {
				pres.Provider = p
				sawProvider = true
			}
			if lineTsNs > 0 {
				prevStepNs = lineTsNs
			}
			recordObservedEventNs(&lastObservedEventNs, lineTsNs, parsed.MessageTimestamp, 0)
			return nil

		case "message":
			switch strings.ToLower(strings.TrimSpace(parsed.Role)) {
			case "system":
				recognizedActivity = true
				if lineTsNs > 0 {
					prevStepNs = lineTsNs
				}
				recordObservedEventNs(&lastObservedEventNs, lineTsNs, parsed.MessageTimestamp, 0)
				return nil

			case "user":
				recognizedActivity = true
				pres.Status = "working"
				if text := strings.TrimSpace(parsed.TextContent); text != "" {
					preview := redactAndClip(text, 160)
					pres.LatestPromptPreview = preview
					sawPromptPreview = true
					if pres.DisplayName == "" {
						pres.DisplayName = redactAndClip(text, 60)
						sawDisplayName = true
					}
					pendingUserPrompt = t.redactPayload(text)
				}
				if lineTsNs > 0 {
					prevStepNs = lineTsNs
				}
				recordObservedEventNs(&lastObservedEventNs, lineTsNs, parsed.MessageTimestamp, 0)
				return nil

			case "toolresult":
				recognizedActivity = true
				if parsed.ToolResultName != "" {
					pres.LastTool = parsed.ToolResultName
				}
				if lineTsNs > 0 {
					prevStepNs = lineTsNs
				}
				recordObservedEventNs(&lastObservedEventNs, lineTsNs, parsed.MessageTimestamp, parsed.DurationMs)
				return nil

			case "assistant":
				lineSHA256 := sha256Hex(trimmed)
				alreadySent := 0
				if resumePartialSent > 0 && lineOffset == resumePartialOffset {
					if resumePartialSHA256 != "" && lineSHA256 == resumePartialSHA256 {
						alreadySent = resumePartialSent
					} else {
						// The line at PartialLineOffset was replaced in-place with different content;
						// bump generation so replacement spans get fresh distinct IDs and start from span 0.
						generation++
						resumePartialOffset = 0
						resumePartialSHA256 = ""
						resumePartialSent = 0
					}
				}

				// Snapshot pre-line state BEFORE mutating state for this turn so partial-line
				// checkpoints never double-count this turn's tokens or leak its presence state.
				preLineSnap := captureSnap()

				recognizedActivity = true

				sid := pres.SessionID
				if sid == "" {
					sid = fallbackSessionID
					pres.SessionID = sid
				}

				model := strings.TrimSpace(parsed.Model)
				if model != "" {
					pres.Model = model
					sawModel = true
				} else {
					model = pres.Model
				}
				provider := strings.TrimSpace(parsed.Provider)
				if provider != "" {
					pres.Provider = provider
					sawProvider = true
				} else {
					provider = pres.Provider
				}

				if isPiAssistantError(parsed.StopReason, parsed.ErrorMessage) {
					pres.Status = "failed"
				} else {
					pres.Status = "working"
				}

				deltaInput += parsed.InputTokens
				deltaOutput += parsed.OutputTokens
				deltaCacheRead += parsed.CacheReadTokens
				deltaCacheWrite += parsed.CacheWriteTokens

				startNs, durMs := computePiSpanTiming(parsed.MessageTimestamp, lineTsNs, parsed.DurationMs, prevStepNs)
				if startNs <= 0 {
					startNs = t.now().UTC().UnixNano()
				}
				endNs := startNs + durMs*int64(time.Millisecond)
				if endNs > prevStepNs {
					prevStepNs = endNs
				} else if startNs > prevStepNs {
					prevStepNs = startNs
				}
				if lineTsNs > prevStepNs {
					prevStepNs = lineTsNs
				}
				recordObservedEventNs(&lastObservedEventNs, lineTsNs, parsed.MessageTimestamp, parsed.DurationMs)

				allSpans := t.buildSpansFromAssistant(sid, deriveTraceID(sid), generation, lineOffset, startNs, durMs, model, provider, pendingUserPrompt, parsed)
				pendingUserPrompt = ""
				for _, tc := range parsed.ToolCalls {
					if tc.Name != "" {
						pres.LastTool = tc.Name
					}
				}
				postLineSnap := captureSnap()

				totalInLine := len(allSpans)
				if alreadySent > totalInLine {
					alreadySent = totalInLine
				}
				for idx := alreadySent; idx < totalInLine; idx++ {
					batch = append(batch, allSpans[idx])
					batchOrigins = append(batchOrigins, piBufferedSpanOrigin{
						lineStartOffset:   lineOffset,
						lineEndOffset:     lineEndOffset,
						preContentSHA256:  lineMeta.PreContentSHA256,
						postContentSHA256: lineMeta.PostContentSHA256,
						lineSHA256:        lineSHA256,
						spanIndexInLine:   idx,
						totalSpansInLine:  totalInLine,
						preLineSnap:       preLineSnap,
						postLineSnap:      postLineSnap,
					})
					if len(batch) >= t.batchSize {
						if err := flushBufferedBatch(); err != nil {
							return err
						}
					}
				}
				resumePartialOffset = 0
				resumePartialSHA256 = ""
				resumePartialSent = 0
				return nil
			}
		}
		return nil
	})

	finalizeAckedCursor := func(ac piCursor) piCursor {
		if ac.Generation < generation {
			ac.Generation = generation
		}
		ac.Inode = scanRes.Cursor.Inode
		ac.ModTimeNs = scanRes.Cursor.ModTimeNs
		ac.Size = scanRes.Cursor.Size
		if ac.HeartbeatPending && !t.isRecentActivity(ac.ModTimeNs, ac.LastObservedEventNs) {
			ac.HeartbeatPending = false
			ac.PendingStatus = ""
			ac.PendingLastTool = ""
		}
		return ac
	}

	if err != nil {
		if ackedChanged {
			return stats, finalizeAckedCursor(ackedCur), true, err
		}
		return stats, cur, false, err
	}
	if err := flushBufferedBatch(); err != nil {
		if ackedChanged {
			return stats, finalizeAckedCursor(ackedCur), true, err
		}
		return stats, cur, false, err
	}

	if scanRes.Rotated {
		pres.InputTokens = deltaInput
		pres.OutputTokens = deltaOutput
		pres.CacheReadTokens = deltaCacheRead
		pres.CacheWriteTokens = deltaCacheWrite
		if !sawSessionID {
			pres.SessionID = fallbackSessionID
		}
		if !sawCWD {
			pres.CWD = ""
		}
		if !sawDisplayName {
			pres.DisplayName = ""
		}
		if !sawPromptPreview {
			pres.LatestPromptPreview = ""
		}
		if !sawActiveRepo {
			pres.ActiveRepo = ""
		}
		if !sawModel {
			pres.Model = ""
		}
		if !sawProvider {
			pres.Provider = ""
		}
	} else {
		pres.InputTokens = cur.TokenInputTotal + deltaInput
		pres.OutputTokens = cur.TokenOutputTotal + deltaOutput
		pres.CacheReadTokens = cur.TokenCacheRead + deltaCacheRead
		pres.CacheWriteTokens = cur.TokenCacheWrite + deltaCacheWrite
	}

	stats.LinesRead = scanRes.LinesRead
	stats.BytesRead = scanRes.BytesRead
	var newCur piCursor
	newCur.applyFileCursor(scanRes.Cursor)
	newCur.Generation = generation
	newCur.ContentSHA256 = scanRes.ContentSHA256
	// Preserve a partial-line checkpoint until the file rotates or the cursor advances
	// strictly past that checkpointed line (e.g. if the line is currently unterminated or
	// truncated back to exact PartialLineOffset).
	if !scanRes.Rotated && newCur.Offset == cur.PartialLineOffset && cur.PartialSpansSent > 0 {
		newCur.PartialLineOffset = cur.PartialLineOffset
		newCur.PartialLineSHA256 = cur.PartialLineSHA256
		newCur.PartialSpansSent = cur.PartialSpansSent
	} else {
		newCur.PartialLineOffset = 0
		newCur.PartialLineSHA256 = ""
		newCur.PartialSpansSent = 0
	}
	newCur.LastStepNs = prevStepNs
	newCur.LastObservedEventNs = lastObservedEventNs
	newCur.SessionID = pres.SessionID
	newCur.CWD = pres.CWD
	newCur.Model = pres.Model
	newCur.Provider = pres.Provider
	newCur.DisplayName = pres.DisplayName
	newCur.LatestPromptPreview = pres.LatestPromptPreview
	newCur.PendingUserPrompt = pendingUserPrompt
	newCur.ActiveRepo = pres.ActiveRepo
	newCur.TokenInputTotal = pres.InputTokens
	newCur.TokenOutputTotal = pres.OutputTokens
	newCur.TokenCacheRead = pres.CacheReadTokens
	newCur.TokenCacheWrite = pres.CacheWriteTokens
	newCur.HeartbeatPending = cur.HeartbeatPending && !scanRes.Rotated && generation == cur.Generation
	if newCur.HeartbeatPending {
		newCur.PendingStatus = cur.PendingStatus
		newCur.PendingLastTool = cur.PendingLastTool
	}

	needHeartbeat := recognizedActivity || newCur.HeartbeatPending
	if needHeartbeat && pres.SessionID != "" {
		if !t.isRecentActivity(scanRes.Cursor.ModTimeNs, lastObservedEventNs) {
			newCur.HeartbeatPending = false
			newCur.PendingStatus = ""
			newCur.PendingLastTool = ""
		} else {
			agentID := piAgentID(pres.SessionID)
			if pres.DisplayName == "" {
				pres.DisplayName = agentID
			}
			if err := t.postPresenceHeartbeat(ctx, pres.SessionID, agentID, pres); err != nil {
				newCur.HeartbeatPending = true
				newCur.PendingStatus = pres.Status
				newCur.PendingLastTool = pres.LastTool
				t.logPresenceWarn("non-fatal pi presence heartbeat error (%s): %v", pres.SessionID, err)
			} else {
				newCur.HeartbeatPending = false
				newCur.PendingStatus = ""
				newCur.PendingLastTool = ""
				stats.PresenceSent++
			}
		}
	}
	changed := scanRes.LinesRead > 0 || scanRes.BytesRead > 0 || scanRes.Rotated ||
		newCur.Generation != cur.Generation ||
		newCur.Offset != cur.Offset || newCur.Inode != cur.Inode ||
		newCur.ModTimeNs != cur.ModTimeNs ||
		newCur.ContentSHA256 != cur.ContentSHA256 ||
		newCur.PendingUserPrompt != cur.PendingUserPrompt ||
		newCur.PartialLineOffset != cur.PartialLineOffset ||
		newCur.PartialLineSHA256 != cur.PartialLineSHA256 ||
		newCur.PartialSpansSent != cur.PartialSpansSent ||
		newCur.HeartbeatPending != cur.HeartbeatPending ||
		newCur.PendingStatus != cur.PendingStatus ||
		newCur.PendingLastTool != cur.PendingLastTool
	return stats, newCur, changed, nil
}

func recordObservedEventNs(dst *int64, lineTsNs, msgTs, durationMs int64) {
	if lineTsNs > *dst {
		*dst = lineTsNs
	}
	if msgTs > 0 {
		var msgNs int64
		if msgTs >= 1_000_000_000_000 {
			msgNs = msgTs * int64(time.Millisecond)
		} else {
			msgNs = msgTs * int64(time.Second)
		}
		if durationMs > 0 {
			msgNs += durationMs * int64(time.Millisecond)
		}
		if msgNs > *dst {
			*dst = msgNs
		}
	}
}

func (t *PiTailer) now() time.Time {
	if t != nil && t.nowFn != nil {
		return t.nowFn()
	}
	return time.Now()
}

func (t *PiTailer) isRecentActivity(modTimeNs, lastEventNs int64) bool {
	window := piHeartbeatFreshWindow
	if t != nil && t.heartbeatFreshWindow > 0 {
		window = t.heartbeatFreshWindow
	}
	cutoffNs := t.now().Add(-window).UnixNano()
	return modTimeNs >= cutoffNs || lastEventNs >= cutoffNs
}

type piScannedLineMeta struct {
	StartOffset       int64
	EndOffset         int64
	PreContentSHA256  string
	PostContentSHA256 string
}

type piScanResult struct {
	ScanCompleteLinesResult
	ContentSHA256 string
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func clonePiContentHasher(src hash.Hash) hash.Hash {
	dst := sha256.New()
	if src == nil {
		return dst
	}
	raw, err := src.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return dst
	}
	if err := dst.(encoding.BinaryUnmarshaler).UnmarshalBinary(raw); err != nil {
		return sha256.New()
	}
	return dst
}

func snapshotPiContentSHA256(h hash.Hash, offset int64) string {
	if h == nil || offset <= 0 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashFilePrefixExact(f *os.File, n int64) (hash.Hash, int64, error) {
	h := sha256.New()
	if n <= 0 {
		return h, 0, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	copied, err := io.CopyN(h, f, n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, copied, err
	}
	return h, copied, nil
}

// scanPiCompleteLines mirrors scanCompleteLines while strictly enforcing maxLineBytes
// on every line (including final newline-terminated fragments), verifying a full
// acknowledged-content SHA-256 digest captured strictly from bytes actually scanned
// before any callback/POST (never reopening or rereading the file after a POST and
// never persisting raw SHA-256 internal buffer state), notifying onOversizedLine when
// complete oversized lines are discarded, and bounding reads to initial fi.Size() so
// fi.ModTime() covers all consumed bytes.
func scanPiCompleteLines(path string, cur FileCursor, prevContentSHA256 string, forceVerify bool, maxLineBytes int, onRotation func(uint64), onOversizedLine func(int64), fn func(meta piScannedLineMeta, line []byte) error) (piScanResult, error) {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultTailerMaxLineBytes
	}
	res := piScanResult{
		ScanCompleteLinesResult: ScanCompleteLinesResult{Cursor: cur},
		ContentSHA256:           prevContentSHA256,
	}
	lfi, err := os.Lstat(path)
	if err != nil {
		return res, err
	}
	if !lfi.Mode().IsRegular() {
		return res, nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return res, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return res, err
	}
	if !fi.Mode().IsRegular() {
		return res, nil
	}
	size := fi.Size()
	inode := statInode(fi)
	modNs := fi.ModTime().UnixNano()

	rotated := (cur.Inode != 0 && inode != 0 && cur.Inode != inode) || size < cur.Offset

	// Fast path: when inode, size, and mtime are unchanged, we already have a verified
	// content digest, no heartbeat retry is pending, and mtime is outside the coarse-tick
	// racy window, skip re-hashing the unchanged file.
	if !rotated && cur.Offset > 0 && size == cur.Offset && modNs == cur.ModTimeNs &&
		prevContentSHA256 != "" && !forceVerify && time.Since(fi.ModTime()) > piRacyMtimeGuardWindow {
		res.Cursor.Inode = inode
		res.Cursor.ModTimeNs = modNs
		res.Cursor.Size = size
		return res, nil
	}

	contentHasher := sha256.New()
	if !rotated && cur.Offset > 0 {
		// Stream-hash [0, cur.Offset) directly from the open descriptor BEFORE any
		// callback/POST so any same-inode in-place rewrite anywhere in the file
		// (beginning, middle, or end) is detected deterministically.
		h, hashedN, hErr := hashFilePrefixExact(f, cur.Offset)
		if hErr != nil {
			return res, hErr
		}
		if hashedN < cur.Offset {
			rotated = true
		} else {
			actualSHA := hex.EncodeToString(h.Sum(nil))
			if prevContentSHA256 != "" && actualSHA != prevContentSHA256 {
				rotated = true
			} else {
				contentHasher = h
			}
		}
	}
	if rotated {
		res.Cursor.Offset = 0
		res.Cursor.LastStepNs = 0
		res.Cursor.DisplayName = ""
		res.Cursor.LatestPromptPreview = ""
		res.Cursor.ActiveRepo = ""
		res.Cursor.TokenInputTotal = 0
		res.Cursor.TokenOutputTotal = 0
		res.Cursor.TokenCacheRead = 0
		res.ContentSHA256 = ""
		contentHasher = sha256.New()
		res.Rotated = true
		res.Cursor.Generation++
		if onRotation != nil {
			onRotation(res.Cursor.Generation)
		}
	}
	res.Cursor.Inode = inode
	res.Cursor.ModTimeNs = modNs
	res.Cursor.Size = size

	finalizeDigest := func() {
		res.ContentSHA256 = snapshotPiContentSHA256(contentHasher, res.Cursor.Offset)
	}

	if size <= res.Cursor.Offset {
		finalizeDigest()
		return res, nil
	}
	if _, err := f.Seek(res.Cursor.Offset, io.SeekStart); err != nil {
		return res, err
	}

	bufSize := DefaultTailerScanBufBytes
	if maxLineBytes < bufSize {
		bufSize = maxLineBytes
	}
	// Bound reads to initial fi.Size() so fi.ModTime() covers every byte consumed
	// in this pass; any concurrent appends beyond size are picked up on the next scan.
	limited := io.LimitReader(f, size-res.Cursor.Offset)
	reader := bufio.NewReaderSize(limited, bufSize)
	offset := res.Cursor.Offset
	var lineBuf []byte

	for {
		frag, readErr := reader.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			if len(lineBuf)+len(frag) <= maxLineBytes {
				lineBuf = append(lineBuf, frag...)
			} else {
				dropHasher := clonePiContentHasher(contentHasher)
				_, _ = dropHasher.Write(lineBuf)
				_, _ = dropHasher.Write(frag)
				dropped := int64(len(lineBuf) + len(frag))
				lineBuf = lineBuf[:0]
				for errors.Is(readErr, bufio.ErrBufferFull) {
					frag, readErr = reader.ReadSlice('\n')
					_, _ = dropHasher.Write(frag)
					dropped += int64(len(frag))
				}
				if readErr == nil {
					contentHasher = dropHasher
					offset += dropped
					res.BytesRead += dropped
					res.Cursor.Offset = offset
					if onOversizedLine != nil {
						onOversizedLine(offset)
					}
					continue
				}
				if errors.Is(readErr, io.EOF) {
					finalizeDigest()
					return res, nil
				}
				finalizeDigest()
				return res, readErr
			}
			continue
		}

		if readErr != nil && !errors.Is(readErr, io.EOF) {
			finalizeDigest()
			return res, readErr
		}

		totalLen := len(lineBuf) + len(frag)
		if totalLen == 0 {
			if errors.Is(readErr, io.EOF) {
				finalizeDigest()
				return res, nil
			}
			continue
		}

		// Partial-line safety: never consume or advance past an unterminated trailing line.
		endsWithNL := (len(frag) > 0 && frag[len(frag)-1] == '\n') ||
			(len(frag) == 0 && len(lineBuf) > 0 && lineBuf[len(lineBuf)-1] == '\n')
		if !endsWithNL {
			finalizeDigest()
			return res, nil
		}

		// Strictly enforce maxLineBytes on the final newline-terminated fragment too.
		if totalLen > maxLineBytes {
			_, _ = contentHasher.Write(lineBuf)
			_, _ = contentHasher.Write(frag)
			dropped := int64(totalLen)
			lineBuf = lineBuf[:0]
			offset += dropped
			res.BytesRead += dropped
			res.Cursor.Offset = offset
			if onOversizedLine != nil {
				onOversizedLine(offset)
			}
			if errors.Is(readErr, io.EOF) {
				finalizeDigest()
				return res, nil
			}
			continue
		}

		var complete []byte
		if len(lineBuf) > 0 {
			lineBuf = append(lineBuf, frag...)
			complete = lineBuf
		} else {
			complete = frag
		}

		lineStart := offset
		lineLen := int64(len(complete))
		lineEnd := lineStart + lineLen
		// Capture pre-line and post-line full content digests strictly from the
		// actually-scanned bytes BEFORE invoking callback/POST.
		preSHA := snapshotPiContentSHA256(contentHasher, lineStart)
		postHasher := clonePiContentHasher(contentHasher)
		_, _ = postHasher.Write(complete)
		postSHA := snapshotPiContentSHA256(postHasher, lineEnd)

		trimmed := bytes.TrimRight(complete, "\r\n")
		meta := piScannedLineMeta{
			StartOffset:       lineStart,
			EndOffset:         lineEnd,
			PreContentSHA256:  preSHA,
			PostContentSHA256: postSHA,
		}
		if err := fn(meta, trimmed); err != nil {
			finalizeDigest()
			return res, err
		}
		contentHasher = postHasher
		offset = lineEnd
		res.BytesRead += lineLen
		res.LinesRead++
		res.Cursor.Offset = offset
		lineBuf = lineBuf[:0]

		if errors.Is(readErr, io.EOF) {
			finalizeDigest()
			return res, nil
		}
	}
}

func computePiSpanTiming(msgTs, lineTsNs, durationMs, prevStepNs int64) (startNs, durMs int64) {
	durMs = durationMs
	var msgStartNs int64
	if msgTs > 0 {
		if msgTs >= 1_000_000_000_000 {
			msgStartNs = msgTs * int64(time.Millisecond)
		} else {
			msgStartNs = msgTs * int64(time.Second)
		}
	}
	switch {
	case msgStartNs > 0:
		startNs = msgStartNs
		if durMs <= 0 && lineTsNs > msgStartNs {
			deltaMs := (lineTsNs - msgStartNs) / int64(time.Millisecond)
			if deltaMs > 0 && deltaMs < int64((30*time.Minute)/time.Millisecond) {
				durMs = deltaMs
			}
		}
	case lineTsNs > 0:
		startNs = lineTsNs
		if durMs > 0 {
			// lineTsNs is logged when the assistant message completes; back-date start by durMs
			// while keeping durationMs exact.
			if candidate := lineTsNs - durMs*int64(time.Millisecond); candidate > 0 {
				startNs = candidate
			}
		} else if prevStepNs > 0 && lineTsNs > prevStepNs {
			deltaMs := (lineTsNs - prevStepNs) / int64(time.Millisecond)
			if deltaMs > 0 && deltaMs < int64((30*time.Minute)/time.Millisecond) {
				startNs = prevStepNs
				durMs = deltaMs
			}
		}
	default:
		startNs = time.Now().UTC().UnixNano()
	}
	if durMs < 0 {
		durMs = 0
	}
	return startNs, durMs
}

func (t *PiTailer) buildSpansFromAssistant(
	sessionID, traceID string,
	generation uint64,
	lineOffset, startNs, durMs int64,
	model, provider, userPrompt string,
	line piSessionLine,
) []piOTLPJSONSpan {
	endNs := startNs + durMs*int64(time.Millisecond)
	if endNs < startNs {
		endNs = startNs
	}

	parentSpanID := deriveSpanID(sessionID, generation, 0, lineOffset, -1)

	attrs := make([]piOTLPJSONKV, 0, 14)
	attrs = append(attrs,
		piOTLPStrAttr("gen_ai.operation.name", "chat"),
		piOTLPStrAttr("gen_ai.conversation.id", sessionID),
	)
	if line.ID != "" {
		attrs = append(attrs, piOTLPStrAttr("pi.entry_id", line.ID))
	}
	if line.StopReason != "" {
		attrs = append(attrs, piOTLPStrAttr("pi.stop_reason", line.StopReason))
	}
	if provider != "" {
		attrs = append(attrs, piOTLPStrAttr("gen_ai.provider.name", provider))
	}
	if model != "" {
		attrs = append(attrs, piOTLPStrAttr("gen_ai.request.model", model))
	}
	if line.InputTokens > 0 {
		attrs = append(attrs, piOTLPIntAttr("gen_ai.usage.input_tokens", line.InputTokens))
	}
	if line.OutputTokens > 0 {
		attrs = append(attrs, piOTLPIntAttr("gen_ai.usage.output_tokens", line.OutputTokens))
	}
	if line.CacheReadTokens > 0 {
		attrs = append(attrs, piOTLPIntAttr("gen_ai.usage.cache_read.input_tokens", line.CacheReadTokens))
	}
	if line.CacheWriteTokens > 0 {
		attrs = append(attrs, piOTLPIntAttr("gen_ai.usage.cache_creation.input_tokens", line.CacheWriteTokens))
	}
	if line.ReasoningTokens > 0 {
		attrs = append(attrs, piOTLPIntAttr("gen_ai.usage.reasoning_tokens", line.ReasoningTokens))
	}
	if line.HasCost && line.CostUSD >= 0 && !math.IsNaN(line.CostUSD) && !math.IsInf(line.CostUSD, 0) {
		attrs = append(attrs, piOTLPFloatAttr("gen_ai.cost.usd", line.CostUSD))
	}
	if promptRedacted := t.redactPayload(userPrompt); promptRedacted != "" {
		attrs = append(attrs, piOTLPStrAttr("gen_ai.prompt", promptRedacted))
	}
	if completionRedacted := t.redactPayload(line.TextContent); completionRedacted != "" {
		attrs = append(attrs, piOTLPStrAttr("gen_ai.completion", completionRedacted))
	}

	status := otlpJSONStatus{Code: 1}
	if isPiAssistantError(line.StopReason, line.ErrorMessage) {
		status.Code = 2
		status.Message = t.redactPayload(line.ErrorMessage)
		if status.Message == "" {
			if line.StopReason != "" {
				status.Message = line.StopReason
			} else {
				status.Message = "assistant error"
			}
		}
	}

	spans := make([]piOTLPJSONSpan, 0, 1+len(line.ToolCalls))
	spans = append(spans, piOTLPJSONSpan{
		TraceID:           traceID,
		SpanID:            parentSpanID,
		Name:              "chat",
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
		toolSpanID := deriveSpanID(sessionID, generation, 0, lineOffset, idx)
		tAttrs := []piOTLPJSONKV{
			piOTLPStrAttr("gen_ai.operation.name", "execute_tool"),
			piOTLPStrAttr("gen_ai.tool.name", toolName),
			piOTLPStrAttr("gen_ai.conversation.id", sessionID),
		}
		if tc.ID != "" {
			tAttrs = append(tAttrs, piOTLPStrAttr("pi.tool_call_id", tc.ID))
		}
		if tc.ArgsJSON != "" {
			tAttrs = append(tAttrs, piOTLPStrAttr("gen_ai.tool.call.arguments", t.redactToolArgsJSON(tc.ArgsJSON)))
		}
		spans = append(spans, piOTLPJSONSpan{
			TraceID:           traceID,
			SpanID:            toolSpanID,
			ParentSpanID:      parentSpanID,
			Name:              "execute_tool " + toolName,
			StartTimeUnixNano: strconv.FormatInt(startNs, 10),
			EndTimeUnixNano:   strconv.FormatInt(startNs, 10),
			Attributes:        tAttrs,
			Status:            otlpJSONStatus{Code: 0},
		})
	}
	return spans
}

func (t *PiTailer) redactPayload(s string) string {
	if s == "" {
		return ""
	}
	cleaned, _ := memory.RedactSecrets(s)
	if len(cleaned) > t.maxPayloadBytes {
		cleaned = truncateUTF8Bytes(cleaned, t.maxPayloadBytes)
	}
	return cleaned
}

const piToolArgsRedactionFailClosedMarker = `"[REDACTED: structured tool arguments exceeded redaction safety limits]"`

// redactToolArgsJSON decodes JSON tool arguments via buger/jsonparser (internal/jsoncodec),
// runs memory.RedactSecrets on every decoded string value and object key so escaped quotes
// inside serialized JSON strings cannot evade secret regexes, re-encodes via jsoncodec, and
// applies redactPayload as defense-in-depth and payload-size enforcement.
// Structured JSON arguments fail closed if decoding/walking/re-encoding fails so escaped
// secrets can never bypass redaction.
func (t *PiTailer) redactToolArgsJSON(rawArgs string) string {
	if rawArgs == "" {
		return ""
	}
	trimmed := bytes.TrimSpace([]byte(rawArgs))
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"' {
		var scratch []byte
		if val, ok := redactPiJSONDocument(trimmed, &scratch, 0); ok {
			if encoded, err := jsoncodec.Marshal(val); err == nil {
				return t.redactPayload(string(encoded))
			}
		}
		return piToolArgsRedactionFailClosedMarker
	}
	return t.redactPayload(rawArgs)
}

const maxPiRedactJSONDepth = 64

func redactPiJSONDocument(data []byte, scratch *[]byte, depth int) (any, bool) {
	if depth > maxPiRedactJSONDepth {
		return nil, false
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, false
	}
	switch trimmed[0] {
	case '{':
		m := make(map[string]any)
		err := jsoncodec.DecodeObject(trimmed, func(k, v []byte, dt jsonparser.ValueType) error {
			redactedKey, _ := memory.RedactSecrets(string(k))
			rv, ok := redactPiJSONField(v, dt, scratch, depth+1)
			if !ok {
				return errors.New("fallback")
			}
			m[redactedKey] = rv
			return nil
		})
		if err != nil {
			return nil, false
		}
		return m, true
	case '[':
		arr := make([]any, 0)
		err := jsoncodec.DecodeArray(trimmed, func(elem []byte, edt jsonparser.ValueType) error {
			rv, ok := redactPiJSONField(elem, edt, scratch, depth+1)
			if !ok {
				return errors.New("fallback")
			}
			arr = append(arr, rv)
			return nil
		})
		if err != nil {
			return nil, false
		}
		return arr, true
	case '"':
		if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '"' {
			return nil, false
		}
		s, err := jsoncodec.String(trimmed[1:len(trimmed)-1], jsonparser.String, scratch)
		if err != nil {
			return nil, false
		}
		cleaned, _ := memory.RedactSecrets(s)
		return cleaned, true
	default:
		return nil, false
	}
}

func redactPiJSONField(val []byte, dt jsonparser.ValueType, scratch *[]byte, depth int) (any, bool) {
	switch dt {
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, scratch)
		if err != nil {
			return nil, false
		}
		cleaned, _ := memory.RedactSecrets(s)
		return cleaned, true
	case jsonparser.Object, jsonparser.Array:
		return redactPiJSONDocument(val, scratch, depth)
	case jsonparser.Number, jsonparser.Boolean, jsonparser.Null:
		return jsoncodec.RawValue(val, dt), true
	default:
		return nil, false
	}
}

type piOTLPJSONExportRequest struct {
	ResourceSpans []piOTLPJSONResourceSpans `json:"resourceSpans"`
}

type piOTLPJSONResourceSpans struct {
	Resource   piOTLPJSONResource     `json:"resource"`
	ScopeSpans []piOTLPJSONScopeSpans `json:"scopeSpans"`
}

type piOTLPJSONResource struct {
	Attributes []piOTLPJSONKV `json:"attributes"`
}

type piOTLPJSONScopeSpans struct {
	Spans []piOTLPJSONSpan `json:"spans"`
}

type piOTLPJSONSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []piOTLPJSONKV `json:"attributes,omitempty"`
	Status            otlpJSONStatus `json:"status"`
}

type piOTLPJSONKV struct {
	Key   string         `json:"key"`
	Value piOTLPJSONAttr `json:"value"`
}

type piOTLPJSONAttr struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

func piOTLPStrAttr(k, v string) piOTLPJSONKV {
	val := v
	return piOTLPJSONKV{Key: k, Value: piOTLPJSONAttr{StringValue: &val}}
}

func piOTLPIntAttr(k string, v int64) piOTLPJSONKV {
	s := strconv.FormatInt(v, 10)
	return piOTLPJSONKV{Key: k, Value: piOTLPJSONAttr{IntValue: &s}}
}

func piOTLPFloatAttr(k string, v float64) piOTLPJSONKV {
	val := v
	return piOTLPJSONKV{Key: k, Value: piOTLPJSONAttr{DoubleValue: &val}}
}

type piOTLPHTTPStatusError struct {
	endpoint   string
	statusCode int
}

func (e piOTLPHTTPStatusError) Error() string {
	return fmt.Sprintf("traces: POST %s/v1/traces returned HTTP %d", e.endpoint, e.statusCode)
}

func (t *PiTailer) postOTLPTraces(ctx context.Context, sessionID, agentID, activeRepo string, spans []piOTLPJSONSpan) (int, error) {
	if len(spans) == 0 {
		return 0, nil
	}
	resAttrs := []piOTLPJSONKV{
		piOTLPStrAttr("service.name", "pi"),
		piOTLPStrAttr("treedb.client", "pi"),
		piOTLPStrAttr("treedb.session_id", sessionID),
		piOTLPStrAttr("treedb.agent_id", agentID),
	}
	if t.host != "" {
		resAttrs = append(resAttrs, piOTLPStrAttr("host.name", t.host))
	}
	if activeRepo != "" {
		resAttrs = append(resAttrs, piOTLPStrAttr("treedb.repo", activeRepo))
	}
	return t.postOTLPBatchBounded(ctx, resAttrs, spans)
}

func (t *PiTailer) postOTLPBatchBounded(ctx context.Context, resAttrs []piOTLPJSONKV, spans []piOTLPJSONSpan) (int, error) {
	if len(spans) == 0 {
		return 0, nil
	}
	maxReq := t.maxRequestBytes
	if maxReq <= 0 {
		maxReq = DefaultPiMaxOTLPRequestBytes
	}
	raw, err := marshalPiOTLPPayload(resAttrs, spans)
	if err != nil {
		return 0, err
	}
	if len(raw) > maxReq {
		if len(spans) > 1 {
			return t.splitAndPostOTLPBatch(ctx, resAttrs, spans)
		}
		return t.postShrunkSingleSpan(ctx, resAttrs, spans[0], maxReq, maxReq)
	}
	if err := t.sendRawOTLP(ctx, raw); err != nil {
		var statusErr piOTLPHTTPStatusError
		if errors.As(err, &statusErr) && statusErr.statusCode == http.StatusRequestEntityTooLarge {
			if len(spans) > 1 {
				return t.splitAndPostOTLPBatch(ctx, resAttrs, spans)
			}
			nextTarget := len(raw) / 2
			if nextTarget < 1 {
				nextTarget = 1
			}
			if nextTarget > maxReq {
				nextTarget = maxReq
			}
			return t.postShrunkSingleSpan(ctx, resAttrs, spans[0], maxReq, nextTarget)
		}
		return 0, err
	}
	return len(spans), nil
}

func (t *PiTailer) splitAndPostOTLPBatch(ctx context.Context, resAttrs []piOTLPJSONKV, spans []piOTLPJSONSpan) (int, error) {
	mid := len(spans) / 2
	sentLeft, err := t.postOTLPBatchBounded(ctx, resAttrs, spans[:mid])
	if err != nil {
		return sentLeft, err
	}
	sentRight, err := t.postOTLPBatchBounded(ctx, resAttrs, spans[mid:])
	return sentLeft + sentRight, err
}

func (t *PiTailer) postShrunkSingleSpan(ctx context.Context, resAttrs []piOTLPJSONKV, sp piOTLPJSONSpan, hardLimit, targetBytes int) (int, error) {
	if hardLimit <= 0 {
		hardLimit = DefaultPiMaxOTLPRequestBytes
	}
	if targetBytes <= 0 || targetBytes > hardLimit {
		targetBytes = hardLimit
	}
	curSpan := clonePiSpanForShrink(sp)

	// Stage 1: progressively shrink heavy payload attributes while preserving normal metadata.
	payloadCap := targetBytes / 4
	if payloadCap < len(TruncationMarker) {
		payloadCap = len(TruncationMarker)
	}
	metaCap := 256
	if metaCap > targetBytes/2 {
		metaCap = targetBytes / 2
	}
	if metaCap < 32 {
		metaCap = 32
	}

	var lastRaw []byte
	for attempt := 0; attempt < 12; attempt++ {
		if attempt < 6 {
			shrinkPiSpanStrings(&curSpan, payloadCap, false, 0)
		} else {
			shrinkPiSpanStrings(&curSpan, payloadCap, true, metaCap)
		}
		raw, err := marshalPiOTLPPayload(resAttrs, []piOTLPJSONSpan{curSpan})
		if err != nil {
			return 0, err
		}
		lastRaw = raw
		if len(raw) > targetBytes {
			if payloadCap > len(TruncationMarker) {
				payloadCap /= 2
				if payloadCap < len(TruncationMarker) {
					payloadCap = len(TruncationMarker)
				}
			}
			if attempt >= 5 && metaCap > 16 {
				metaCap /= 2
				if metaCap < 16 {
					metaCap = 16
				}
			}
			continue
		}
		if len(raw) > hardLimit {
			break
		}
		err = t.sendRawOTLP(ctx, raw)
		if err == nil {
			return 1, nil
		}
		var statusErr piOTLPHTTPStatusError
		if errors.As(err, &statusErr) && statusErr.statusCode == http.StatusRequestEntityTooLarge {
			targetBytes = len(raw) / 2
			if targetBytes > hardLimit {
				targetBytes = hardLimit
			}
			if payloadCap > len(TruncationMarker) {
				payloadCap /= 2
			}
			if metaCap > 16 {
				metaCap /= 2
			}
			continue
		}
		return 0, err
	}

	// Stage 2: final minimal valid span envelope (strip optional payload/metadata attributes).
	stripPiSpanOptionalAttrs(&curSpan, 16)
	raw, err := marshalPiOTLPPayload(resAttrs, []piOTLPJSONSpan{curSpan})
	if err != nil {
		return 0, err
	}
	lastRaw = raw
	if len(lastRaw) > hardLimit {
		return 0, fmt.Errorf("traces: single OTLP span (%d bytes) exceeds MaxRequestBytes (%d)", len(lastRaw), hardLimit)
	}
	if err := t.sendRawOTLP(ctx, lastRaw); err != nil {
		return 0, err
	}
	return 1, nil
}

func clonePiSpanForShrink(sp piOTLPJSONSpan) piOTLPJSONSpan {
	out := sp
	if len(sp.Attributes) > 0 {
		out.Attributes = make([]piOTLPJSONKV, len(sp.Attributes))
		for i, kv := range sp.Attributes {
			out.Attributes[i] = kv
			if kv.Value.StringValue != nil {
				s := *kv.Value.StringValue
				out.Attributes[i].Value.StringValue = &s
			}
		}
	}
	return out
}

func shrinkPiSpanStrings(sp *piOTLPJSONSpan, payloadMaxBytes int, shrinkMeta bool, metaMaxBytes int) {
	if payloadMaxBytes < len(TruncationMarker) {
		payloadMaxBytes = len(TruncationMarker)
	}
	if metaMaxBytes < len(TruncationMarker) {
		metaMaxBytes = len(TruncationMarker)
	}
	for i := range sp.Attributes {
		kv := &sp.Attributes[i]
		if kv.Value.StringValue == nil {
			continue
		}
		switch kv.Key {
		case "gen_ai.prompt", "gen_ai.completion", "gen_ai.tool.call.arguments", "gen_ai.tool.call.result":
			if len(*kv.Value.StringValue) > payloadMaxBytes {
				s := truncateUTF8Bytes(*kv.Value.StringValue, payloadMaxBytes)
				kv.Value.StringValue = &s
			}
		case "gen_ai.tool.name", "pi.tool_call_id", "pi.entry_id", "pi.stop_reason", "gen_ai.request.model", "gen_ai.provider.name":
			if shrinkMeta && len(*kv.Value.StringValue) > metaMaxBytes {
				s := truncateUTF8Bytes(*kv.Value.StringValue, metaMaxBytes)
				kv.Value.StringValue = &s
			}
		}
	}
	if len(sp.Status.Message) > payloadMaxBytes {
		sp.Status.Message = truncateUTF8Bytes(sp.Status.Message, payloadMaxBytes)
	}
	if shrinkMeta && len(sp.Name) > metaMaxBytes {
		sp.Name = truncateUTF8Bytes(sp.Name, metaMaxBytes)
	}
}

func stripPiSpanOptionalAttrs(sp *piOTLPJSONSpan, nameCap int) {
	if nameCap < len(TruncationMarker) {
		nameCap = len(TruncationMarker)
	}
	if len(sp.Name) > nameCap {
		sp.Name = truncateUTF8Bytes(sp.Name, nameCap)
	}
	sp.Status.Message = ""
	kept := sp.Attributes[:0]
	for _, kv := range sp.Attributes {
		if kv.Key == "gen_ai.operation.name" {
			kept = append(kept, kv)
		}
	}
	sp.Attributes = kept
}

func marshalPiOTLPPayload(resAttrs []piOTLPJSONKV, spans []piOTLPJSONSpan) ([]byte, error) {
	payload := piOTLPJSONExportRequest{
		ResourceSpans: []piOTLPJSONResourceSpans{
			{
				Resource:   piOTLPJSONResource{Attributes: resAttrs},
				ScopeSpans: []piOTLPJSONScopeSpans{{Spans: spans}},
			},
		},
	}
	raw, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("traces: marshal pi OTLP payload: %w", err)
	}
	return raw, nil
}

func isPiAssistantError(stopReason, errorMessage string) bool {
	return strings.EqualFold(stopReason, "error") ||
		strings.EqualFold(stopReason, "aborted") ||
		errorMessage != ""
}

func (t *PiTailer) sendRawOTLP(ctx context.Context, raw []byte) error {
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
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return piOTLPHTTPStatusError{endpoint: t.endpoint, statusCode: resp.StatusCode}
	}
	if readErr != nil {
		return fmt.Errorf("traces: read OTLP response from %s/v1/traces: %w", t.endpoint, readErr)
	}
	if rejected, errMsg, ok := parseOTLPPartialSuccess(respBody); ok && rejected > 0 {
		if errMsg != "" {
			return fmt.Errorf("traces: otlp partialSuccess rejected %d spans: %s", rejected, errMsg)
		}
		return fmt.Errorf("traces: otlp partialSuccess rejected %d spans", rejected)
	}
	return nil
}

func parseOTLPPartialSuccess(body []byte) (rejected int64, errMsg string, ok bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0, "", false
	}
	var scratch []byte
	_ = jsoncodec.DecodeObject(trimmed, func(k, v []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		if string(k) != "partialSuccess" && string(k) != "partial_success" {
			return nil
		}
		ok = true
		_ = jsoncodec.DecodeObject(v, func(pk, pv []byte, pdt jsonparser.ValueType) error {
			switch string(pk) {
			case "rejectedSpans", "rejected_spans":
				switch pdt {
				case jsonparser.Number:
					if n, err := jsoncodec.Int64(pv, pdt); err == nil {
						rejected = n
					}
				case jsonparser.String:
					if s, err := jsoncodec.String(pv, pdt, &scratch); err == nil {
						if n, pErr := strconv.ParseInt(strings.TrimSpace(s), 10, 64); pErr == nil {
							rejected = n
						}
					}
				}
			case "errorMessage", "error_message":
				if pdt == jsonparser.String {
					if s, err := jsoncodec.String(pv, pdt, &scratch); err == nil {
						errMsg = strings.TrimSpace(s)
					}
				}
			}
			return nil
		})
		return nil
	})
	return rejected, errMsg, ok
}

// piPresenceHeartbeatPayload matches coord.TouchPresenceInput JSON fields.
type piPresenceHeartbeatPayload struct {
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
	TokenCacheWrite     int64  `json:"token_cache_write,omitempty"`
	TokenOutputTotal    int64  `json:"token_output_total,omitempty"`
	DisplayName         string `json:"display_name,omitempty"`
	LatestPromptPreview string `json:"latest_prompt_preview,omitempty"`
	ActiveRepo          string `json:"active_repo,omitempty"`
	ResumeCommand       string `json:"resume_command,omitempty"`
}

func (t *PiTailer) postPresenceHeartbeat(ctx context.Context, sessionID, agentID string, pres piPresenceState) error {
	payload := piPresenceHeartbeatPayload{
		AgentID:             agentID,
		SessionID:           sessionID,
		Host:                t.host,
		Client:              "pi",
		Model:               pres.Model,
		Repo:                pres.ActiveRepo,
		Status:              pres.Status,
		LastTool:            pres.LastTool,
		TokenInputTotal:     pres.InputTokens + pres.CacheReadTokens + pres.CacheWriteTokens,
		TokenCacheRead:      pres.CacheReadTokens,
		TokenCacheWrite:     pres.CacheWriteTokens,
		TokenOutputTotal:    pres.OutputTokens,
		DisplayName:         pres.DisplayName,
		LatestPromptPreview: pres.LatestPromptPreview,
		ActiveRepo:          pres.ActiveRepo,
		ResumeCommand:       piResumeCommand(sessionID),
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

func (t *PiTailer) logWarn(format string, args ...any) {
	if t.logf != nil {
		t.logf(format, args...)
	}
}

func (t *PiTailer) logPresenceWarn(format string, args ...any) {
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

func parsePiSessionLine(raw []byte, scratch *[]byte) (piSessionLine, bool) {
	var out piSessionLine
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "type":
			out.Type, fErr = jsoncodec.String(val, dt, scratch)
		case "id":
			out.ID, fErr = jsoncodec.String(val, dt, scratch)
		case "timestamp":
			switch dt {
			case jsonparser.String:
				out.Timestamp, fErr = jsoncodec.String(val, dt, scratch)
			case jsonparser.Number:
				out.MessageTimestamp, fErr = parsePiInt64Flex(val, dt)
			}
		case "cwd":
			out.CWD, fErr = jsoncodec.String(val, dt, scratch)
		case "provider":
			out.Provider, fErr = jsoncodec.String(val, dt, scratch)
		case "modelId":
			out.ModelID, fErr = jsoncodec.String(val, dt, scratch)
		case "message":
			if dt == jsonparser.Object {
				fErr = parsePiMessageObject(val, &out, scratch)
			}
		}
		return fErr
	})
	if err != nil {
		return piSessionLine{}, false
	}
	switch out.Type {
	case "session":
		if strings.TrimSpace(out.ID) != "" || strings.TrimSpace(out.CWD) != "" {
			return out, true
		}
		return piSessionLine{}, false
	case "model_change":
		if strings.TrimSpace(out.ModelID) != "" || strings.TrimSpace(out.Provider) != "" {
			return out, true
		}
		return piSessionLine{}, false
	case "message":
		switch strings.ToLower(strings.TrimSpace(out.Role)) {
		case "user", "assistant", "toolresult", "system":
			return out, true
		default:
			return piSessionLine{}, false
		}
	default:
		return piSessionLine{}, false
	}
}

func parsePiMessageObject(raw []byte, out *piSessionLine, scratch *[]byte) error {
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "role":
			out.Role, fErr = jsoncodec.String(val, dt, scratch)
		case "model":
			out.Model, fErr = jsoncodec.String(val, dt, scratch)
		case "provider":
			out.Provider, fErr = jsoncodec.String(val, dt, scratch)
		case "stopReason":
			out.StopReason, fErr = jsoncodec.String(val, dt, scratch)
		case "errorMessage":
			out.ErrorMessage, fErr = jsoncodec.String(val, dt, scratch)
		case "error":
			if out.ErrorMessage == "" && dt == jsonparser.String {
				out.ErrorMessage, fErr = jsoncodec.String(val, dt, scratch)
			}
		case "toolName":
			out.ToolResultName, fErr = jsoncodec.String(val, dt, scratch)
		case "durationMs":
			out.DurationMs, fErr = parsePiInt64Flex(val, dt)
		case "timestamp":
			switch dt {
			case jsonparser.Number:
				out.MessageTimestamp, fErr = parsePiInt64Flex(val, dt)
			case jsonparser.String:
				if out.Timestamp == "" {
					out.Timestamp, fErr = jsoncodec.String(val, dt, scratch)
				}
			}
		case "usage":
			if dt == jsonparser.Object {
				fErr = parsePiUsageObject(val, out)
			}
		case "content":
			switch dt {
			case jsonparser.String:
				out.TextContent, fErr = jsoncodec.String(val, dt, scratch)
			case jsonparser.Array:
				fErr = parsePiContentArray(val, out, scratch)
			}
		}
		return fErr
	})
}

func parsePiUsageObject(raw []byte, out *piSessionLine) error {
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "input":
			out.InputTokens, fErr = parsePiInt64Flex(val, dt)
		case "output":
			out.OutputTokens, fErr = parsePiInt64Flex(val, dt)
		case "cacheRead":
			out.CacheReadTokens, fErr = parsePiInt64Flex(val, dt)
		case "cacheWrite":
			out.CacheWriteTokens, fErr = parsePiInt64Flex(val, dt)
		case "reasoning":
			out.ReasoningTokens, fErr = parsePiInt64Flex(val, dt)
		case "cost":
			switch dt {
			case jsonparser.Number:
				out.CostUSD, fErr = jsoncodec.Float64(val, dt)
				out.HasCost = fErr == nil
			case jsonparser.Object:
				out.CostUSD, out.HasCost, fErr = parsePiCostObject(val)
			}
		}
		return fErr
	})
}

// parsePiCostObject returns the total, or the sum of the parts. has is false when
// the object names no cost, or a negative one.
func parsePiCostObject(raw []byte) (cost float64, has bool, err error) {
	var total, partsSum float64
	var invalid bool
	err = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Number {
			return nil
		}
		v, err := jsoncodec.Float64(val, dt)
		if err != nil {
			return err
		}
		switch string(key) {
		case "total", "input", "output", "cacheRead", "cacheWrite":
			invalid = invalid || v < 0
		}
		switch string(key) {
		case "total":
			total, has = v, true
		case "input", "output", "cacheRead", "cacheWrite":
			partsSum += v
			has = true
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	if invalid {
		return 0, false, nil
	}
	if total > 0 {
		return total, has, nil
	}
	return partsSum, has, nil
}

func parsePiContentArray(raw []byte, out *piSessionLine, scratch *[]byte) error {
	var textParts []string
	err := jsoncodec.DecodeArray(raw, func(elem []byte, edt jsonparser.ValueType) error {
		if edt == jsonparser.String {
			s, sErr := jsoncodec.String(elem, edt, scratch)
			if sErr != nil {
				return sErr
			}
			if s != "" {
				textParts = append(textParts, s)
			}
			return nil
		}
		if edt != jsonparser.Object {
			return nil
		}
		var (
			itemType string
			text     string
			id       string
			name     string
			argsJSON string
		)
		if err := jsoncodec.DecodeObject(elem, func(k, v []byte, dt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "type":
				itemType, fErr = jsoncodec.String(v, dt, scratch)
			case "text":
				text, fErr = jsoncodec.String(v, dt, scratch)
			case "id":
				id, fErr = jsoncodec.String(v, dt, scratch)
			case "name":
				name, fErr = jsoncodec.String(v, dt, scratch)
			case "arguments", "args":
				if dt == jsonparser.String {
					argsJSON, fErr = jsoncodec.String(v, dt, scratch)
				} else if dt != jsonparser.Null {
					argsJSON = string(jsoncodec.RawValue(v, dt))
				}
			}
			return fErr
		}); err != nil {
			return err
		}
		switch itemType {
		case "toolCall":
			if name != "" {
				out.ToolCalls = append(out.ToolCalls, piToolCall{
					ID:       id,
					Name:     name,
					ArgsJSON: argsJSON,
				})
			}
		case "text", "":
			if text != "" {
				textParts = append(textParts, text)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(textParts) > 0 {
		out.TextContent = strings.Join(textParts, "\n")
	}
	return nil
}

func parsePiInt64Flex(val []byte, dt jsonparser.ValueType) (int64, error) {
	switch dt {
	case jsonparser.Null:
		return 0, nil
	case jsonparser.Number:
		if v, err := jsoncodec.Int64(val, dt); err == nil {
			return v, nil
		}
		f, err := jsoncodec.Float64(val, dt)
		if err != nil {
			return 0, err
		}
		return int64(f), nil
	default:
		return 0, nil
	}
}

func isValidPiSessionID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	if id[0] == '-' {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func piResumeCommand(sessionID string) string {
	if !isValidPiSessionID(sessionID) {
		return ""
	}
	return "pi --session " + sessionID
}

func piAgentID(sessionID string) string {
	clean := strings.TrimSpace(sessionID)
	if clean == "" {
		return "pi-session"
	}
	var b strings.Builder
	b.Grow(len(clean))
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else if c == ' ' || c == '\t' || c == '/' {
			b.WriteByte('-')
		}
	}
	sanitized := strings.Trim(b.String(), "-")
	if sanitized == "" {
		return "pi-session"
	}
	return "pi-" + sanitized
}

func piFallbackSessionID(sessionPath string) string {
	base := filepath.Base(sessionPath)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if idx := strings.LastIndexByte(stem, '_'); idx >= 0 && idx+1 < len(stem) {
		return stem[idx+1:]
	}
	return stem
}

func (t *PiTailer) deriveActiveRepo(cwd string) string {
	clean := filepath.Clean(strings.TrimSpace(cwd))
	if clean == "" || clean == "." || clean == "/" {
		return ""
	}
	t.repoCacheMu.RLock()
	if cached, ok := t.repoCache[clean]; ok {
		t.repoCacheMu.RUnlock()
		return cached
	}
	t.repoCacheMu.RUnlock()

	repo := derivePiActiveRepo(clean)

	t.repoCacheMu.Lock()
	if len(t.repoCache) >= 256 {
		clear(t.repoCache)
	}
	t.repoCache[clean] = repo
	t.repoCacheMu.Unlock()
	return repo
}

// derivePiActiveRepo resolves an "owner/repo" slug (or fallback repo directory
// name) from a Pi session's cwd by checking local git origin config first
// (supporting both regular checkouts and git worktrees) and falling back to
// path heuristics when cwd is not present on disk.
func derivePiActiveRepo(cwd string) string {
	clean := filepath.Clean(strings.TrimSpace(cwd))
	if clean == "" || clean == "." || clean == "/" {
		return ""
	}

	// 1. Walk up looking for .git directory or worktree pointer file.
	dir := clean
	for depth := 0; depth < 16; depth++ {
		gitPath := filepath.Join(dir, ".git")
		if fi, err := os.Lstat(gitPath); err == nil {
			if fi.IsDir() || fi.Mode().IsRegular() {
				if remoteURL := readGitOriginURL(dir, gitPath, fi.IsDir()); remoteURL != "" {
					if slug := parseGitHubSlugFromRemoteURL(remoteURL); slug != "" {
						return slug
					}
				}
			}
			base := filepath.Base(dir)
			if base != "" && base != "." && base != "/" {
				return base
			}
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// 2. Fallback path heuristic when cwd is unavailable on disk or not a git checkout.
	slashed := filepath.ToSlash(clean)
	parts := strings.Split(strings.Trim(slashed, "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	// Bare home directories like /Users/<user>, /home/<user>, /root are not repos.
	if len(parts) == 1 && parts[0] == "root" {
		return ""
	}
	if len(parts) == 2 && (parts[0] == "Users" || parts[0] == "home") {
		return ""
	}
	for i, seg := range parts {
		switch seg {
		case "dev", "repos", "github.com", "gitlab.com":
			rem := len(parts) - (i + 1)
			if rem >= 2 && parts[i+1] != "" && parts[i+2] != "" && !strings.HasPrefix(parts[i+1], ".") {
				return parts[i+1] + "/" + parts[i+2]
			}
			if rem == 1 && parts[i+1] != "" && !strings.HasPrefix(parts[i+1], ".") {
				return parts[i+1]
			}
		}
	}
	last := parts[len(parts)-1]
	if last == "" || strings.HasPrefix(last, ".") {
		return ""
	}
	return last
}

const maxPiGitMetaFileBytes = 512 << 10

// readRegularFileLimited safely reads path only when path is a regular file whose
// complete size does not exceed maxBytes (never following symlinks, blocking on
// FIFOs/devices, or returning truncated metadata).
func readRegularFileLimited(path string, maxBytes int64) ([]byte, bool) {
	if maxBytes <= 0 {
		maxBytes = maxPiGitMetaFileBytes
	}
	lfi, err := os.Lstat(path)
	if err != nil || !lfi.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxBytes {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, false
	}
	return raw, true
}

func readGitOriginURL(repoDir, gitPath string, isDir bool) string {
	var configPaths []string
	if isDir {
		configPaths = append(configPaths, filepath.Join(gitPath, "config"))
	} else {
		raw, ok := readRegularFileLimited(gitPath, maxPiGitMetaFileBytes)
		if !ok {
			return ""
		}
		line := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(line, "gitdir:") {
			return ""
		}
		gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
		if gitDir == "" {
			return ""
		}
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(repoDir, gitDir)
		}
		configPaths = append(configPaths, filepath.Join(gitDir, "config"))
		if commonRaw, ok := readRegularFileLimited(filepath.Join(gitDir, "commondir"), maxPiGitMetaFileBytes); ok {
			common := strings.TrimSpace(string(commonRaw))
			if common != "" {
				if !filepath.IsAbs(common) {
					common = filepath.Join(gitDir, common)
				}
				configPaths = append(configPaths, filepath.Join(common, "config"))
			}
		}
	}
	for _, cfgPath := range configPaths {
		if u := parseOriginURLFromGitConfig(cfgPath); u != "" {
			return u
		}
	}
	return ""
}

func parseOriginURLFromGitConfig(cfgPath string) string {
	raw, ok := readRegularFileLimited(cfgPath, maxPiGitMetaFileBytes)
	if !ok {
		return ""
	}
	inOrigin := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			inOrigin = strings.EqualFold(inner, `remote "origin"`)
			continue
		}
		if !inOrigin {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "url") {
			return unquoteGitConfigValue(v)
		}
	}
	return ""
}

func unquoteGitConfigValue(raw string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return ""
	}
	if len(val) >= 2 && val[0] == '"' {
		// Find matching unescaped closing quote (ignoring any trailing inline comment).
		var b strings.Builder
		b.Grow(len(val))
		escaped := false
		for i := 1; i < len(val); i++ {
			c := val[i]
			if escaped {
				b.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				return strings.TrimSpace(b.String())
			}
			b.WriteByte(c)
		}
	}
	// Strip unquoted trailing inline comment (# or ;).
	if idx := strings.IndexAny(val, "#;"); idx >= 0 {
		val = val[:idx]
	}
	return strings.TrimSpace(val)
}

func parseGitHubSlugFromRemoteURL(remoteURL string) string {
	trimmed := strings.TrimSpace(remoteURL)
	if trimmed == "" {
		return ""
	}
	// SCP-like SSH syntax: git@github.com:owner/repo(.git)
	if !strings.Contains(trimmed, "://") {
		if at := strings.IndexByte(trimmed, '@'); at >= 0 {
			rest := trimmed[at+1:]
			if colon := strings.IndexByte(rest, ':'); colon >= 0 && colon+1 < len(rest) {
				pathPart := strings.Trim(rest[colon+1:], "/")
				pathPart = strings.TrimSuffix(pathPart, ".git")
				segs := strings.Split(pathPart, "/")
				if len(segs) >= 2 && segs[0] != "" && segs[1] != "" {
					return segs[0] + "/" + segs[1]
				}
			}
		}
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ssh", "git":
	default:
		return ""
	}
	pathPart := strings.Trim(u.Path, "/")
	pathPart = strings.TrimSuffix(pathPart, ".git")
	segs := strings.Split(pathPart, "/")
	if len(segs) >= 2 && segs[0] != "" && segs[1] != "" {
		return segs[0] + "/" + segs[1]
	}
	return ""
}
