package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestTraceTailCLI_OnceE2E(t *testing.T) {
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
