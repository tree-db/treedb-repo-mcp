package traces

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAGYTailer_IncrementalSeekPartialLineRotationAndPresence(t *testing.T) {
	t.Parallel()

	brainDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "cursors.json")
	convID := "007a9a2b-66e0-4419-a72e-08fd760096dc"
	logDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(logDir, "transcript.jsonl")

	// Set up a mock HTTP receiver backed by a real TraceStore + OTLPHandler and a controllable /api/agents/heartbeat endpoint.
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := NewOTLPHandler(ts, OTLPOptions{
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	var (
		mu           sync.Mutex
		heartbeats   []map[string]any
		tracesPosts  int32
		heartbeat404 atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			atomic.AddInt32(&tracesPosts, 1)
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			if heartbeat404.Load() {
				http.NotFound(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				mu.Lock()
				heartbeats = append(heartbeats, m)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Write 2 complete lines (including a secret that must be redacted client-side) + 1 PARTIAL unterminated trailing line.
	line1 := `{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","created_at":"2026-12-04T14:15:29Z","repo":"snissn/treedb-repo-mcp","content":"Fix token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 in tailer"}` + "\n"
	line2 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T14:15:31Z","model":"gemini-4-neon-high","input_tokens":1200,"cache_read_tokens":800,"output_tokens":150,"tool_calls":[{"name":"search_code","args":{"query":"ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"}}],"content":"Checking code"}` + "\n"
	partialLine3 := `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"ERROR","error":"file does not exist","created_at":"2026-12-04T14:15:35Z","content":"partial`

	if err := os.WriteFile(transcriptPath, []byte(line1+line2+partialLine3), 0o644); err != nil {
		t.Fatal(err)
	}

	tailer, err := NewAGYTailer(AGYTailerOptions{
		BrainDir:   brainDir,
		Endpoint:   srv.URL,
		CursorFile: cursorFile,
	})
	if err != nil {
		t.Fatalf("NewAGYTailer: %v", err)
	}

	ctx := context.Background()
	stats1, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}
	if stats1.LinesRead != 2 {
		t.Fatalf("ScanOnce(1) LinesRead = %d, want 2 (partial line must not be consumed)", stats1.LinesRead)
	}
	if stats1.SpansShipped < 3 {
		t.Fatalf("ScanOnce(1) SpansShipped = %d, want >= 3 (user + planner + tool call)", stats1.SpansShipped)
	}

	// Verify persisted cursor stopped right before partialLine3.
	cs := NewCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("CursorStore.Load: %v", err)
	}
	cur, ok := cs.Get(convID)
	if !ok {
		t.Fatalf("expected cursor for convID %q", convID)
	}
	wantOffset1 := int64(len(line1) + len(line2))
	if cur.Offset != wantOffset1 {
		t.Fatalf("persisted cursor offset = %d, want %d (must not advance past partial line)", cur.Offset, wantOffset1)
	}

	// Verify presence heartbeat was synced with redacted preview, active_repo, and resume_command.
	mu.Lock()
	hbCount := len(heartbeats)
	var lastHB map[string]any
	if hbCount > 0 {
		lastHB = heartbeats[hbCount-1]
	}
	mu.Unlock()
	if hbCount == 0 {
		t.Fatalf("expected at least 1 presence heartbeat")
	}
	if got := lastHB["resume_command"]; got != "agy --resume "+convID {
		t.Fatalf("resume_command = %v, want %q", got, "agy --resume "+convID)
	}
	if got := lastHB["active_repo"]; got != "snissn/treedb-repo-mcp" {
		t.Fatalf("active_repo = %v, want snissn/treedb-repo-mcp", got)
	}
	if preview, _ := lastHB["latest_prompt_preview"].(string); strings.Contains(preview, "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") {
		t.Fatalf("latest_prompt_preview leaked unredacted secret: %q", preview)
	}

	// 2. Restart a fresh tailer instance from the persisted cursor and finish line 3.
	// Also turn on heartbeat 404 to verify presence failures are non-fatal!
	heartbeat404.Store(true)
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	restOfLine3 := ` line completed"}` + "\n"
	if _, err := f.WriteString(restOfLine3); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tailer2, err := NewAGYTailer(AGYTailerOptions{
		BrainDir:   brainDir,
		Endpoint:   srv.URL,
		CursorFile: cursorFile,
	})
	if err != nil {
		t.Fatalf("NewAGYTailer(2): %v", err)
	}
	stats2, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2) with heartbeat 404 must be non-fatal, got err: %v", err)
	}
	if stats2.LinesRead != 1 {
		t.Fatalf("ScanOnce(2) LinesRead = %d, want 1 (only completed line 3)", stats2.LinesRead)
	}
	if stats2.BytesRead != int64(len(partialLine3)+len(restOfLine3)) {
		t.Fatalf("ScanOnce(2) BytesRead = %d, want %d (seek delta only)", stats2.BytesRead, len(partialLine3)+len(restOfLine3))
	}

	// 3. No-op scan when file hasn't grown reads 0 bytes.
	stats3, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(3): %v", err)
	}
	if stats3.BytesRead != 0 || stats3.LinesRead != 0 {
		t.Fatalf("ScanOnce(3) expected 0 bytes/lines read, got %+v", stats3)
	}

	// 4. Truncation / rotation resets offset to 0 and ingests the new content.
	rotatedLine := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T14:20:00Z","model":"gemini-4-neon-high","input_tokens":50,"output_tokens":20,"content":"rotated transcript"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(rotatedLine), 0o644); err != nil {
		t.Fatal(err)
	}
	stats4, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(4) after truncation: %v", err)
	}
	if stats4.LinesRead != 1 {
		t.Fatalf("ScanOnce(4) after truncation LinesRead = %d, want 1", stats4.LinesRead)
	}

	// Flush OTLP queue and verify spans landed in TraceStore with secrets redacted.
	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}
	traceID := deriveTraceID(convID)
	spans, err := ts.ListByTraceID(ctx, traceID)
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 5 {
		t.Fatalf("expected all five distinct spans (including both step-zero records), got %d: %+v", len(spans), otlpHandler.QueueStats())
	}
	foundError := false
	foundTool := false
	for _, sp := range spans {
		if strings.Contains(sp.InputText, "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") ||
			strings.Contains(sp.ToolArgsJSON, "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") {
			t.Fatalf("secret leaked into persisted span %s", sp.SpanID)
		}
		if sp.Status == "error" && strings.Contains(sp.ErrorMessage, "file does not exist") {
			foundError = true
		}
		if sp.ToolName == "search_code" {
			foundTool = true
		}
	}
	if !foundError {
		t.Fatalf("expected error span from completed partial line 3")
	}
	if !foundTool {
		t.Fatalf("expected tool span for search_code")
	}
}

// The old producer keyed a span by (conversation, step, offset, tool index).
// A replacement transcript can start at exactly the same step and offset.
func TestAGYTailer_RotationGenerationSurvivesRetryAndRestart(t *testing.T) {
	brain := t.TempDir()
	cursorPath := filepath.Join(t.TempDir(), "cursors.json")
	const conv = "same-session"
	dir := filepath.Join(brain, conv, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "transcript.jsonl")
	line := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","content":"same","tool_calls":[{"name":"read"}]}` + "\n"
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(path, line)

	type ids struct{ parent, child, link string }
	posts := make(chan ids, 6)
	var posted, rejectAt atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req otlpJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				http.Error(w, "bad packet", 400)
				return
			}
			if len(req.ResourceSpans) != 1 || len(req.ResourceSpans[0].ScopeSpans) != 1 {
				t.Error("expected one resource and scope")
				http.Error(w, "bad resources", 400)
				return
			}
			sp := req.ResourceSpans[0].ScopeSpans[0].Spans
			if len(sp) != 2 {
				t.Errorf("expected parent and tool, got %d", len(sp))
				http.Error(w, "bad spans", 400)
				return
			}
			posts <- ids{sp[0].SpanID, sp[1].SpanID, sp[1].ParentSpanID}
			if posted.Add(1) == rejectAt.Load() {
				http.Error(w, "retry", 429)
				return
			}
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	scan := func(wantErr bool, wantPosts int) []ids {
		t.Helper()
		tailer, err := NewAGYTailer(AGYTailerOptions{BrainDir: brain, Endpoint: srv.URL, CursorFile: cursorPath, BatchSize: 2})
		if err != nil {
			t.Fatal(err)
		}
		stats, err := tailer.ScanOnce(context.Background())
		if (err != nil) != wantErr {
			t.Fatalf("scan: stats=%+v err=%v wantErr=%v", stats, err, wantErr)
		}
		if len(posts) != wantPosts {
			t.Fatalf("got %d trace posts, want %d", len(posts), wantPosts)
		}
		got := make([]ids, wantPosts)
		for i := range got {
			got[i] = <-posts
			v := got[i]
			if v.parent == "" || v.child == "" || v.parent == v.child || v.link != v.parent {
				t.Fatalf("bad span links: %+v", v)
			}
		}
		return got
	}
	first := scan(false, 1)[0]
	// Keep the old inode alive and rename an identical replacement over it.
	// No timestamp, contents, step, or offset can distinguish these generations.
	write(path+".new", line)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	rejectAt.Store(posted.Load() + 1)
	failed := scan(true, 1)[0]
	retried := scan(false, 1)[0]
	if failed != retried || first.parent == retried.parent || first.child == retried.child {
		t.Fatalf("old=%+v refused=%+v retried=%+v", first, failed, retried)
	}
	// A second replacement and a new tailer must load the persisted generation.
	write(path+".next", line+line)
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
	// On this rotation, the receiver accepts the first complete line but
	// refuses the second. The restart must send only the refused line again.
	rejectAt.Store(posted.Load() + 2)
	partial := scan(true, 2)
	next := partial[0]
	suffix := scan(false, 1)[0]
	if partial[0] == partial[1] || suffix != partial[1] {
		t.Fatalf("acknowledged=%+v refused=%+v retried=%+v", partial[0], partial[1], suffix)
	}
	if next.parent == retried.parent || next.parent == first.parent || next.child == retried.child || next.child == first.child {
		t.Fatalf("span IDs reused: first=%+v second=%+v third=%+v", first, retried, next)
	}
}

func TestAGYTailer_MultiMBIncrementalMemoryAndSeek(t *testing.T) {
	brainDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "cursors.json")
	convID := "11111111-2222-3333-4444-555555555555"
	logDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(logDir, "transcript.jsonl")

	// Build a ~4 MiB synthetic transcript.jsonl.
	f, err := os.Create(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("x", 1800)
	const initialLines = 2200
	for i := 0; i < initialLines; i++ {
		line := `{"step_index":` + itoa(i) + `,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T15:00:00Z","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"content":"` + pad + `"}` + "\n"
		if _, err := f.WriteString(line); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	initialBytes := st.Size()
	_ = f.Close()
	if initialBytes < 4<<20 {
		t.Fatalf("expected >= 4 MiB transcript, got %d B", initialBytes)
	}

	var totalSpans int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/traces" {
			atomic.AddInt64(&totalSpans, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tailer, err := NewAGYTailer(AGYTailerOptions{
		BrainDir:   brainDir,
		Endpoint:   srv.URL,
		CursorFile: cursorFile,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	statsInit, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("initial ScanOnce: %v", err)
	}
	if statsInit.LinesRead != initialLines {
		t.Fatalf("initial LinesRead = %d, want %d", statsInit.LinesRead, initialLines)
	}

	// Now append 1 small line (~220 bytes) and measure incremental seek delta + heap allocation.
	appendLine := `{"step_index":2200,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T15:05:00Z","model":"gemini-4-neon-high","input_tokens":50,"output_tokens":10,"content":"tiny incremental append"}` + "\n"
	af, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := af.WriteString(appendLine); err != nil {
		_ = af.Close()
		t.Fatal(err)
	}
	_ = af.Close()

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	statsInc, err := tailer.ScanOnce(ctx)
	dur := time.Since(t0)
	runtime.ReadMemStats(&mAfter)
	if err != nil {
		t.Fatalf("incremental ScanOnce: %v", err)
	}

	if statsInc.BytesRead != int64(len(appendLine)) {
		t.Fatalf("incremental BytesRead = %d, want %d (must seek past %d prior bytes)", statsInc.BytesRead, len(appendLine), initialBytes)
	}
	if statsInc.LinesRead != 1 {
		t.Fatalf("incremental LinesRead = %d, want 1", statsInc.LinesRead)
	}
	allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc
	curInfo, err := os.Stat(cursorFile)
	if err != nil {
		t.Fatalf("stat cursor file: %v", err)
	}
	t.Logf("Multi-MB tailer evidence: transcript=%d B (%.2f MiB), inc_bytes_read=%d B, inc_dur=%v, inc_total_alloc=%d B, cursor_file=%d B/session",
		initialBytes, float64(initialBytes)/(1<<20), statsInc.BytesRead, dur, allocDelta, curInfo.Size())

	// Incremental append must NOT allocate anything proportional to the 4 MiB file.
	if allocDelta > 2<<20 {
		t.Fatalf("incremental append allocated too much memory: %d B (> 2 MiB for a %d B append)", allocDelta, len(appendLine))
	}
}

func TestAGYTailer_CumulativePresenceTokensAcrossScansAndRestart(t *testing.T) {
	t.Parallel()

	brainDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "cursors.json")
	convID := "22222222-3333-4444-5555-666666666666"
	logDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(logDir, "transcript.jsonl")

	var (
		mu         sync.Mutex
		heartbeats []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/agents/heartbeat" {
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				mu.Lock()
				heartbeats = append(heartbeats, m)
				mu.Unlock()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// 1. First scan: 1000 input tokens, 200 output tokens, 400 cache read tokens.
	line1 := `{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","created_at":"2026-12-04T16:00:00Z","repo":"snissn/treedb-repo-mcp","content":"Investigate cumulative tokens"}` + "\n"
	line2 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T16:00:02Z","model":"gemini-4-neon-high","input_tokens":1000,"output_tokens":200,"cache_read_tokens":400,"content":"First reply"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(line1+line2), 0o644); err != nil {
		t.Fatal(err)
	}

	tailer1, err := NewAGYTailer(AGYTailerOptions{
		BrainDir:   brainDir,
		Endpoint:   srv.URL,
		CursorFile: cursorFile,
	})
	if err != nil {
		t.Fatalf("NewAGYTailer(1): %v", err)
	}
	ctx := context.Background()
	if _, err := tailer1.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}

	mu.Lock()
	if len(heartbeats) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 heartbeat after scan 1, got %d", len(heartbeats))
	}
	hb1 := heartbeats[0]
	mu.Unlock()
	if got := hb1["token_input_total"]; got != float64(1400) {
		t.Fatalf("hb1 token_input_total = %v, want 1400 (1000 uncached + 400 cache_read)", got)
	}
	if got := hb1["token_output_total"]; got != float64(200) {
		t.Fatalf("hb1 token_output_total = %v, want 200", got)
	}
	if got := hb1["token_cache_read"]; got != float64(400) {
		t.Fatalf("hb1 token_cache_read = %v, want 400", got)
	}

	// 2. Append 100 input tokens, 50 output tokens, 25 cache read tokens and restart tailer from persisted cursor.
	line3 := `{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T16:00:05Z","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":50,"cache_read_tokens":25,"content":"Second reply"}` + "\n"
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line3); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tailer2, err := NewAGYTailer(AGYTailerOptions{
		BrainDir:   brainDir,
		Endpoint:   srv.URL,
		CursorFile: cursorFile,
	})
	if err != nil {
		t.Fatalf("NewAGYTailer(2): %v", err)
	}
	if _, err := tailer2.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}

	mu.Lock()
	if len(heartbeats) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 heartbeats after scan 2, got %d", len(heartbeats))
	}
	hb2 := heartbeats[1]
	mu.Unlock()
	if got := hb2["token_input_total"]; got != float64(1525) {
		t.Fatalf("hb2 token_input_total = %v, want cumulative 1525 (1100 uncached + 425 cache_read)", got)
	}
	if got := hb2["token_output_total"]; got != float64(250) {
		t.Fatalf("hb2 token_output_total = %v, want cumulative 250", got)
	}
	if got := hb2["token_cache_read"]; got != float64(425) {
		t.Fatalf("hb2 token_cache_read = %v, want cumulative 425", got)
	}
	if got := hb2["active_repo"]; got != "snissn/treedb-repo-mcp" {
		t.Fatalf("hb2 active_repo = %v, want snissn/treedb-repo-mcp preserved across restart", got)
	}
	if got := hb2["latest_prompt_preview"]; got != "Investigate cumulative tokens" {
		t.Fatalf("hb2 latest_prompt_preview = %v, want preserved across restart", got)
	}

	// 3. File truncation/rotation resets offset and cumulative totals to 0 before adding new deltas.
	rotatedLine := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T16:05:00Z","model":"gemini-4-neon-high","input_tokens":40,"output_tokens":10,"cache_read_tokens":5,"content":"Fresh after rotation"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(rotatedLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tailer2.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(3) after truncation: %v", err)
	}

	mu.Lock()
	if len(heartbeats) != 3 {
		mu.Unlock()
		t.Fatalf("expected 3 heartbeats after rotation, got %d", len(heartbeats))
	}
	hb3 := heartbeats[2]
	mu.Unlock()
	if got := hb3["token_input_total"]; got != float64(45) {
		t.Fatalf("hb3 token_input_total after rotation = %v, want reset 45 (40 uncached + 5 cache_read)", got)
	}
	if got := hb3["token_output_total"]; got != float64(10) {
		t.Fatalf("hb3 token_output_total after rotation = %v, want reset 10", got)
	}
	if got := hb3["token_cache_read"]; got != float64(5) {
		t.Fatalf("hb3 token_cache_read after rotation = %v, want reset 5", got)
	}
}

func TestAGYTailer_PresenceHeartbeatDisjointInputLessThanCacheRead(t *testing.T) {
	t.Parallel()

	brainDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "cursors.json")
	convID := "33333333-4444-5555-6666-777777777777"
	logDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(logDir, "transcript.jsonl")

	var (
		mu         sync.Mutex
		heartbeats []map[string]any
		traceReqs  [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/agents/heartbeat":
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				mu.Lock()
				heartbeats = append(heartbeats, m)
				mu.Unlock()
			}
		case "/v1/traces":
			mu.Lock()
			traceReqs = append(traceReqs, append([]byte(nil), body...))
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// Typical AGY turn where uncached input_tokens (2294) << cache_read_tokens (499093).
	line := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T10:00:00Z","model":"gemini-4-neon-high","input_tokens":2294,"output_tokens":687,"cache_read_tokens":499093,"content":"Cached reply"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	tailer, err := NewAGYTailer(AGYTailerOptions{
		BrainDir:   brainDir,
		Endpoint:   srv.URL,
		CursorFile: cursorFile,
	})
	if err != nil {
		t.Fatalf("NewAGYTailer: %v", err)
	}
	if _, err := tailer.ScanOnce(context.Background()); err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(heartbeats) != 1 {
		t.Fatalf("expected 1 heartbeat, got %d", len(heartbeats))
	}
	hb := heartbeats[0]
	if got := hb["token_input_total"]; got != float64(501387) {
		t.Fatalf("token_input_total = %v, want 501387 (2294 + 499093)", got)
	}
	if got := hb["token_cache_read"]; got != float64(499093) {
		t.Fatalf("token_cache_read = %v, want 499093", got)
	}
	if got := hb["token_output_total"]; got != float64(687) {
		t.Fatalf("token_output_total = %v, want 687", got)
	}

	// Verify OTLP span attributes remain disjoint (uncached input_tokens=2294)
	// so internal/traces/rollups.go does not double-count cache_read_tokens.
	if len(traceReqs) != 1 {
		t.Fatalf("expected 1 OTLP trace batch, got %d", len(traceReqs))
	}
	traceJSON := string(traceReqs[0])
	if !strings.Contains(traceJSON, `"gen_ai.usage.input_tokens"`) || !strings.Contains(traceJSON, `"2294"`) {
		t.Fatalf("expected OTLP span to keep uncached gen_ai.usage.input_tokens=2294, got: %s", traceJSON)
	}
	if !strings.Contains(traceJSON, `"gen_ai.usage.cache_read.input_tokens"`) || !strings.Contains(traceJSON, `"499093"`) {
		t.Fatalf("expected OTLP span to keep gen_ai.usage.cache_read.input_tokens=499093, got: %s", traceJSON)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
