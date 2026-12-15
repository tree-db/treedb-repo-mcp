package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestTraceTailCLI_OnceE2E(t *testing.T) {
	// Isolate HOME so default --pi-sessions-dir (~/.pi/agent/sessions) points to a
	// non-existent directory and must gracefully no-op without failing AGY tailing.
	t.Setenv("HOME", t.TempDir())

	brainDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "cursors.json")
	convID := "22222222-3333-4444-5555-666666666666"
	logDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(logDir, "transcript.jsonl")
	lines := `{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","created_at":"2026-12-04T16:00:00Z","repo":"snissn/treedb-repo-mcp","content":"Check OTLP pipeline"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-04T16:00:02Z","model":"gemini-4-neon-high","input_tokens":500,"cache_read_tokens":200,"output_tokens":75,"tool_calls":[{"name":"find_symbol","args":{"name":"TraceStore"}}],"content":"Done"}` + "\n"
	if err := os.WriteFile(transcript, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := traces.NewOTLPHandler(ts, traces.OTLPOptions{
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := runTraceTail([]string{
		"--brain-dir", brainDir,
		"--endpoint", srv.URL,
		"--cursor-file", cursorFile,
		"--once",
	}); err != nil {
		t.Fatalf("runTraceTail --once: %v", err)
	}

	if err := otlpHandler.Shutdown(context.Background()); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}

	res, err := ts.ListTraces(context.Background(), traces.ListTracesQuery{Client: "agy", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if len(res.Traces) != 1 {
		t.Fatalf("expected 1 AGY trace in TraceStore, got %d", len(res.Traces))
	}
	if res.Traces[0].SpanCount != 3 {
		t.Fatalf("expected 3 spans (user + planner + tool), got %d", res.Traces[0].SpanCount)
	}
	if _, err := os.Stat(cursorFile); err != nil {
		t.Fatalf("expected cursor file persisted at %s: %v", cursorFile, err)
	}
}

func TestTraceTailCLI_OnceBothAGYAndPiWithDerivedSiblingCursor(t *testing.T) {
	brainDir := t.TempDir()
	piSessionsDir := t.TempDir()
	cursorDir := t.TempDir()
	cursorFile := filepath.Join(cursorDir, "custom-cursors.json")
	derivedPiCursor := cursorFile + ".pi.json"

	// Populate AGY transcript.
	convID := "aaaaaaaa-1111-2222-3333-444444444444"
	agyLogDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(agyLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyLines := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T18:00:00Z","repo":"tree-db/treedb-repo-mcp","model":"gemini-4-neon-high","input_tokens":300,"cache_read_tokens":100,"output_tokens":50,"content":"AGY turn"}` + "\n"
	if err := os.WriteFile(filepath.Join(agyLogDir, "transcript.jsonl"), []byte(agyLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// Populate nested Pi v3 session JSONL.
	piSessionID := "01a27b31-b594-7272-a909-c6f94f00269c"
	piSubDir := filepath.Join(piSessionsDir, "--Users-alice-dev-tree-db-treedb-repo-mcp--")
	if err := os.MkdirAll(piSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	piLines := `{"type":"session","version":3,"id":"` + piSessionID + `","timestamp":"2026-12-15T19:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb-repo-mcp"}` + "\n" +
		`{"type":"message","id":"u1","timestamp":"2026-12-15T19:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Implement PiTailer"}],"timestamp":1797361201000}}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T19:00:04Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-5.6-sol","stopReason":"toolUse","timestamp":1797361201000,"durationMs":3000,"usage":{"input":900,"output":120,"cacheRead":4500,"cacheWrite":50,"reasoning":30,"cost":{"total":0.025}},"content":[{"type":"text","text":"Inspecting traces"},{"type":"toolCall","id":"tc_1","name":"find_symbol","arguments":{"name":"AGYTailer"}}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(piSubDir, "2026-12-15T19-00-00-000Z_"+piSessionID+".jsonl"), []byte(piLines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := traces.NewOTLPHandler(ts, traces.OTLPOptions{
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	var (
		mu         sync.Mutex
		heartbeats = make(map[string]map[string]any)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			body, _ := io.ReadAll(r.Body)
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				if client, _ := m["client"].(string); client != "" {
					mu.Lock()
					heartbeats[client] = m
					mu.Unlock()
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Omit --pi-cursor-file while customizing --cursor-file: must derive <cursor-file>.pi.json.
	if err := runTraceTail([]string{
		"--brain-dir", brainDir,
		"--pi-sessions-dir", piSessionsDir,
		"--endpoint", srv.URL,
		"--cursor-file", cursorFile,
		"--once",
	}); err != nil {
		t.Fatalf("runTraceTail --once (1): %v", err)
	}

	// Second pass must be an incremental no-op (cursors persisted in separate files).
	if err := runTraceTail([]string{
		"--brain-dir", brainDir,
		"--pi-sessions-dir", piSessionsDir,
		"--endpoint", srv.URL,
		"--cursor-file", cursorFile,
		"--once",
	}); err != nil {
		t.Fatalf("runTraceTail --once (2): %v", err)
	}

	if err := otlpHandler.Shutdown(context.Background()); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}

	// Both cursor files must exist separately and never overwrite each other.
	if _, err := os.Stat(cursorFile); err != nil {
		t.Fatalf("expected AGY cursor file at %s: %v", cursorFile, err)
	}
	if _, err := os.Stat(derivedPiCursor); err != nil {
		t.Fatalf("expected derived sibling Pi cursor file at %s: %v", derivedPiCursor, err)
	}

	agyCS := traces.NewCursorStore(cursorFile)
	if err := agyCS.Load(); err != nil {
		t.Fatalf("load AGY cursor file: %v", err)
	}
	if _, ok := agyCS.Get(convID); !ok {
		t.Fatalf("AGY cursor file missing convID %q (possible overwrite by PiTailer)", convID)
	}

	piCS := traces.NewCursorStore(derivedPiCursor)
	if err := piCS.Load(); err != nil {
		t.Fatalf("load Pi cursor file: %v", err)
	}
	piKey := filepath.ToSlash(filepath.Join("--Users-alice-dev-tree-db-treedb-repo-mcp--", "2026-12-15T19-00-00-000Z_"+piSessionID+".jsonl"))
	if cur, ok := piCS.Get(piKey); !ok || cur.Offset <= 0 {
		t.Fatalf("Pi cursor file missing or zero offset for %q: ok=%v cur=%+v", piKey, ok, cur)
	}

	// Verify both AGY and Pi traces landed in TraceStore.
	ctx := context.Background()
	agyRes, err := ts.ListTraces(ctx, traces.ListTracesQuery{Client: "agy", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces(agy): %v", err)
	}
	if len(agyRes.Traces) != 1 {
		t.Fatalf("expected 1 AGY trace, got %d", len(agyRes.Traces))
	}

	piRes, err := ts.ListTraces(ctx, traces.ListTracesQuery{Client: "pi", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces(pi): %v", err)
	}
	if len(piRes.Traces) != 1 {
		t.Fatalf("expected 1 Pi trace, got %d", len(piRes.Traces))
	}
	if piRes.Traces[0].SpanCount != 2 {
		t.Fatalf("expected 2 Pi spans (chat + execute_tool), got %d", piRes.Traces[0].SpanCount)
	}
	piSpans, err := ts.ListByTraceID(ctx, piRes.Traces[0].TraceID)
	if err != nil {
		t.Fatalf("ListByTraceID(pi): %v", err)
	}
	foundChat := false
	for _, sp := range piSpans {
		if sp.Client != "pi" {
			t.Fatalf("Pi span Client = %q, want pi", sp.Client)
		}
		if sp.OpName == "chat" {
			foundChat = true
			if sp.CacheReadTokens != 4500 {
				t.Fatalf("Pi chat span CacheReadTokens = %d, want 4500", sp.CacheReadTokens)
			}
		}
	}
	if !foundChat {
		t.Fatalf("expected OpName == 'chat' span in Pi trace")
	}

	mu.Lock()
	piHB := heartbeats["pi"]
	agyHB := heartbeats["agy"]
	mu.Unlock()
	if agyHB == nil || agyHB["resume_command"] != "agy --resume "+convID {
		t.Fatalf("unexpected AGY heartbeat: %+v", agyHB)
	}
	if piHB == nil || piHB["resume_command"] != "pi --session "+piSessionID {
		t.Fatalf("unexpected Pi heartbeat: %+v", piHB)
	}
}

func TestTraceTailCLI_MissingAGYDirWithPiOnlyAndExplicitCursorFile(t *testing.T) {
	missingBrainDir := filepath.Join(t.TempDir(), "no-such-brain-dir")
	piSessionsDir := t.TempDir()
	explicitPiCursor := filepath.Join(t.TempDir(), "explicit-pi-cursors.json")

	piSessionID := "99999999-8888-7777-6666-555555555555"
	piLines := `{"type":"session","version":3,"id":"` + piSessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":800,"usage":{"input":100,"output":25,"cacheRead":600},"content":[{"type":"text","text":"Ready"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(piSessionsDir, "session.jsonl"), []byte(piLines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := traces.NewOTLPHandler(ts, traces.OTLPOptions{
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := runTraceTail([]string{
		"--brain-dir", missingBrainDir,
		"--pi-sessions-dir", piSessionsDir,
		"--cursor-file", filepath.Join(t.TempDir(), "agy-cursors.json"),
		"--pi-cursor-file", explicitPiCursor,
		"--endpoint", srv.URL,
		"--once",
	}); err != nil {
		t.Fatalf("runTraceTail with missing brain dir failed: %v", err)
	}

	if err := otlpHandler.Shutdown(context.Background()); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}

	piRes, err := ts.ListTraces(context.Background(), traces.ListTracesQuery{Client: "pi", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces(pi): %v", err)
	}
	if len(piRes.Traces) != 1 {
		t.Fatalf("expected 1 Pi trace when AGY brain dir is missing, got %d", len(piRes.Traces))
	}
	if _, err := os.Stat(explicitPiCursor); err != nil {
		t.Fatalf("expected explicit Pi cursor file at %s: %v", explicitPiCursor, err)
	}
}

func TestTraceTailCLI_DisablePiAndRejectCollidingCursorFiles(t *testing.T) {
	sharedCursor := filepath.Join(t.TempDir(), "same.json")
	err := runTraceTail([]string{
		"--brain-dir", t.TempDir(),
		"--pi-sessions-dir", t.TempDir(),
		"--cursor-file", sharedCursor,
		"--pi-cursor-file", sharedCursor,
		"--once",
	})
	if err == nil {
		t.Fatalf("expected error when --cursor-file and --pi-cursor-file point to the same path")
	}

	// Relative vs absolute path to the exact same cursor file must also be rejected.
	workDir := t.TempDir()
	t.Chdir(workDir)
	absCursor := filepath.Join(workDir, "cursors.json")
	if err := runTraceTail([]string{
		"--brain-dir", t.TempDir(),
		"--pi-sessions-dir", t.TempDir(),
		"--cursor-file", "cursors.json",
		"--pi-cursor-file", absCursor,
		"--once",
	}); err == nil {
		t.Fatalf("expected error when relative --cursor-file and absolute --pi-cursor-file resolve to the same path")
	}

	// Symlinked directory pointing to the same cursor file must also be rejected.
	realDir := filepath.Join(workDir, "real-dir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(workDir, "sym-dir")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	if err := runTraceTail([]string{
		"--brain-dir", t.TempDir(),
		"--pi-sessions-dir", t.TempDir(),
		"--cursor-file", filepath.Join(realDir, "sub", "cursors.json"),
		"--pi-cursor-file", filepath.Join(symDir, "sub", "cursors.json"),
		"--once",
	}); err == nil {
		t.Fatalf("expected error when symlinked --cursor-file and --pi-cursor-file resolve to the same path")
	}

	// Passing empty --cursor-file "" with omitted --pi-cursor-file must keep the default Pi cursor path.
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	piOnlyDir := t.TempDir()
	piSession := `{"type":"session","version":3,"id":"01a27b31-0000-7000-8000-000000000003","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"ok"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(piOnlyDir, "s.jsonl"), []byte(piSession), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	if err := runTraceTail([]string{
		"--brain-dir", filepath.Join(t.TempDir(), "missing-brain"),
		"--pi-sessions-dir", piOnlyDir,
		"--cursor-file", "",
		"--endpoint", srv.URL,
		"--once",
	}); err != nil {
		t.Fatalf("runTraceTail with --cursor-file '' failed: %v", err)
	}
	defaultPiCursor := filepath.Join(homeDir, ".local", "share", "treedb-repo-mcp", "trace-tail-pi-cursors.json")
	if _, err := os.Stat(defaultPiCursor); err != nil {
		t.Fatalf("expected default Pi cursor persisted at %s when --cursor-file='' and --pi-cursor-file omitted: %v", defaultPiCursor, err)
	}

	// Passing empty string for --pi-sessions-dir disables Pi tailing cleanly.
	err = runTraceTail([]string{
		"--brain-dir", filepath.Join(t.TempDir(), "missing-brain"),
		"--pi-sessions-dir", "",
		"--cursor-file", filepath.Join(t.TempDir(), "agy.json"),
		"--once",
	})
	if err != nil {
		t.Fatalf("runTraceTail with --pi-sessions-dir '' failed: %v", err)
	}
}

func TestTraceTailCLI_PiOptInFlagAndDefaultDisabled(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	// Populate a valid Pi session under default $HOME/.pi/agent/sessions.
	defaultPiDir := traces.DefaultPiSessionsDir()
	if err := os.MkdirAll(defaultPiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	piSessionID := "01a27b31-9001-7000-8000-000000000001"
	piLines := `{"type":"session","version":3,"id":"` + piSessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb-repo-mcp"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":300,"usage":{"input":120,"output":30,"cacheRead":400},"content":[{"type":"text","text":"Opt-in check"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(defaultPiDir, "2026-12-15_"+piSessionID+".jsonl"), []byte(piLines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := traces.NewOTLPHandler(ts, traces.OTLPOptions{
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	brainDir := filepath.Join(t.TempDir(), "empty-brain")
	agyCursor := filepath.Join(t.TempDir(), "agy-cursors.json")

	// 1. Default invocation without --pi or --pi-sessions-dir MUST NOT ingest Pi sessions.
	if err := runTraceTail([]string{
		"--brain-dir", brainDir,
		"--cursor-file", agyCursor,
		"--endpoint", srv.URL,
		"--once",
	}); err != nil {
		t.Fatalf("default runTraceTail --once failed: %v", err)
	}

	// Wait briefly for any async OTLP flush (should be none).
	time.Sleep(40 * time.Millisecond)
	piResBefore, err := ts.ListTraces(context.Background(), traces.ListTracesQuery{Client: "pi", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces(pi before --pi): %v", err)
	}
	if len(piResBefore.Traces) != 0 {
		t.Fatalf("expected 0 Pi traces when neither --pi nor --pi-sessions-dir is set, got %d", len(piResBefore.Traces))
	}
	if _, err := os.Stat(agyCursor + ".pi.json"); !os.IsNotExist(err) {
		t.Fatalf("expected no Pi cursor file created when Pi is disabled by default, stat err=%v", err)
	}

	// 2. Explicit --pi opt-in enables tailing on traces.DefaultPiSessionsDir() and persists derived cursor.
	if err := runTraceTail([]string{
		"--brain-dir", brainDir,
		"--pi",
		"--cursor-file", agyCursor,
		"--endpoint", srv.URL,
		"--once",
	}); err != nil {
		t.Fatalf("runTraceTail --pi --once failed: %v", err)
	}

	if err := otlpHandler.Shutdown(context.Background()); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}

	piResAfter, err := ts.ListTraces(context.Background(), traces.ListTracesQuery{Client: "pi", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces(pi after --pi): %v", err)
	}
	if len(piResAfter.Traces) != 1 {
		t.Fatalf("expected 1 Pi trace after explicit --pi opt-in, got %d", len(piResAfter.Traces))
	}
	if _, err := os.Stat(agyCursor + ".pi.json"); err != nil {
		t.Fatalf("expected derived Pi cursor file at %s after --pi opt-in: %v", agyCursor+".pi.json", err)
	}
}

func TestTraceTailCLI_ContinuousRunCancelsCleanly(t *testing.T) {
	brainDir := filepath.Join(t.TempDir(), "missing-brain")
	piSessionsDir := t.TempDir()
	piCursor := filepath.Join(t.TempDir(), "pi-cursors.json")

	piSessionID := "77777777-6666-5555-4444-333333333333"
	piLines := `{"type":"session","version":3,"id":"` + piSessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb-repo-mcp"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:01Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":400,"usage":{"input":80,"output":20,"cacheRead":200},"content":[{"type":"text","text":"Continuous"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(piSessionsDir, "session.jsonl"), []byte(piLines), 0o644); err != nil {
		t.Fatal(err)
	}

	gotTrace := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/traces" {
			select {
			case gotTrace <- struct{}{}:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runTraceTailWithContext(ctx, []string{
			"--brain-dir", brainDir,
			"--pi-sessions-dir", piSessionsDir,
			"--cursor-file", filepath.Join(t.TempDir(), "agy-cursors.json"),
			"--pi-cursor-file", piCursor,
			"--endpoint", srv.URL,
			"--poll-interval", "20ms",
		})
	}()

	select {
	case <-gotTrace:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for continuous trace-tail to ship Pi trace")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("continuous trace-tail returned error on cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for continuous trace-tail to exit after cancel")
	}
}
