package traces

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestPiTailer_EndToEndTraceStorePresencePartialLineAndRedaction(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-b594-7272-a909-c6f94f00269c"

	// Create a synthetic local git repo directory so derivePiActiveRepo resolves remote.origin.url.
	fakeRepoDir := filepath.Join(t.TempDir(), "treedb-repo-mcp")
	if err := os.MkdirAll(filepath.Join(fakeRepoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitCfg := "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = git@github.com:tree-db/treedb-repo-mcp.git\n"
	if err := os.WriteFile(filepath.Join(fakeRepoDir, ".git", "config"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	nestedDir := filepath.Join(sessionsDir, "--Users-alice-dev-tree-db-treedb-repo-mcp--")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(nestedDir, "2026-12-15T19-33-05-046Z_"+sessionID+".jsonl")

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

	secret := "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	cwdJSON, err := json.Marshal(fakeRepoDir)
	if err != nil {
		t.Fatal(err)
	}
	lineSession := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T19:33:05.046Z","cwd":` + string(cwdJSON) + `}` + "\n"
	lineModelChange := `{"type":"model_change","id":"mc1","parentId":null,"timestamp":"2026-12-15T19:33:05.100Z","provider":"openai-codex","modelId":"gpt-5.6-sol"}` + "\n"
	lineUser1 := `{"type":"message","id":"u1","parentId":"mc1","timestamp":"2026-12-15T19:33:10.000Z","message":{"role":"user","content":[{"type":"text","text":"Audit token ` + secret + ` in pi tailer"}],"timestamp":1797363190000}}` + "\n"
	lineAssist1 := `{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-15T19:33:14.250Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-5.6-sol","stopReason":"toolUse","timestamp":1797363190000,"durationMs":4250,"usage":{"input":1200,"output":150,"cacheRead":5400,"cacheWrite":200,"reasoning":45,"totalTokens":6750,"cost":{"input":0.01,"output":0.015,"cacheRead":0.0065,"cacheWrite":0,"total":0.0315}},"content":[{"type":"thinking","thinking":"Inspecting code"},{"type":"text","text":"Checking secret ` + secret + ` now"},{"type":"toolCall","id":"call_1","name":"search_code","arguments":{"query":"` + secret + `"}}]}}` + "\n"
	lineUser2 := `{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-12-15T19:33:20.000Z","message":{"role":"user","content":[{"type":"text","text":"Second follow-up prompt"}],"timestamp":1797363200000}}` + "\n"
	partialLine := `{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-12-15T19:33:22.000Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-5.6-sol","stopReason":"error","errorMessage":"upstream rate`

	initialContent := lineSession + lineModelChange + lineUser1 + lineAssist1 + lineUser2 + partialLine
	if err := os.WriteFile(sessionPath, []byte(initialContent), 0o644); err != nil {
		t.Fatal(err)
	}

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
		Host:        "test-host",
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}

	ctx := context.Background()
	stats1, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}
	if stats1.FilesScanned != 1 {
		t.Fatalf("ScanOnce(1) FilesScanned = %d, want 1", stats1.FilesScanned)
	}
	if stats1.LinesRead != 5 {
		t.Fatalf("ScanOnce(1) LinesRead = %d, want 5 (partial line must not be consumed)", stats1.LinesRead)
	}
	if stats1.SpansShipped != 2 {
		t.Fatalf("ScanOnce(1) SpansShipped = %d, want 2 (1 chat + 1 execute_tool)", stats1.SpansShipped)
	}

	// Verify persisted cursor stopped right before partialLine.
	wantOffset1 := int64(len(lineSession) + len(lineModelChange) + len(lineUser1) + len(lineAssist1) + len(lineUser2))
	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("piCursorStore.Load: %v", err)
	}
	relKey := filepath.ToSlash(filepath.Join("--Users-alice-dev-tree-db-treedb-repo-mcp--", "2026-12-15T19-33-05-046Z_"+sessionID+".jsonl"))
	cur, ok := cs.Get(relKey)
	if !ok {
		t.Fatalf("expected persisted cursor for %q", relKey)
	}
	if cur.Offset != wantOffset1 {
		t.Fatalf("persisted offset = %d, want %d", cur.Offset, wantOffset1)
	}
	if cur.SessionID != sessionID {
		t.Fatalf("persisted session_id = %q, want %q", cur.SessionID, sessionID)
	}
	if cur.ActiveRepo != "tree-db/treedb-repo-mcp" {
		t.Fatalf("persisted active_repo = %q, want tree-db/treedb-repo-mcp", cur.ActiveRepo)
	}

	// Verify presence heartbeat fields.
	mu.Lock()
	if len(heartbeats) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 heartbeat, got %d", len(heartbeats))
	}
	hb1 := heartbeats[0]
	mu.Unlock()

	if got := hb1["client"]; got != "pi" {
		t.Fatalf("heartbeat client = %v, want pi", got)
	}
	if got := hb1["session_id"]; got != sessionID {
		t.Fatalf("heartbeat session_id = %v, want %q", got, sessionID)
	}
	if got := hb1["agent_id"]; got != "pi-"+sessionID {
		t.Fatalf("heartbeat agent_id = %v, want %q", got, "pi-"+sessionID)
	}
	if got := hb1["model"]; got != "gpt-5.6-sol" {
		t.Fatalf("heartbeat model = %v, want gpt-5.6-sol", got)
	}
	if got := hb1["active_repo"]; got != "tree-db/treedb-repo-mcp" {
		t.Fatalf("heartbeat active_repo = %v, want tree-db/treedb-repo-mcp", got)
	}
	if got := hb1["resume_command"]; got != "pi --session "+sessionID {
		t.Fatalf("heartbeat resume_command = %v, want %q", got, "pi --session "+sessionID)
	}
	if got := hb1["token_input_total"]; got != float64(1200+5400+200) {
		t.Fatalf("heartbeat token_input_total = %v, want 6800 (1200 input + 5400 cacheRead + 200 cacheWrite)", got)
	}
	if got := hb1["token_cache_read"]; got != float64(5400) {
		t.Fatalf("heartbeat token_cache_read = %v, want 5400", got)
	}
	if got := hb1["token_cache_write"]; got != float64(200) {
		t.Fatalf("heartbeat token_cache_write = %v, want 200", got)
	}
	if got := hb1["token_output_total"]; got != float64(150) {
		t.Fatalf("heartbeat token_output_total = %v, want 150", got)
	}
	displayName, _ := hb1["display_name"].(string)
	if !strings.Contains(displayName, "Audit token") || strings.Contains(displayName, secret) {
		t.Fatalf("display_name should preserve redacted first prompt, got %q", displayName)
	}
	latestPrompt, _ := hb1["latest_prompt_preview"].(string)
	if latestPrompt != "Second follow-up prompt" {
		t.Fatalf("latest_prompt_preview = %q, want %q", latestPrompt, "Second follow-up prompt")
	}

	// Complete the partial line, enable heartbeat 404 (non-fatal!), and restart from persisted cursor.
	heartbeat404.Store(true)
	restOfPartial := ` limit exceeded","timestamp":1797363201000,"durationMs":1000,"usage":{"input":100,"output":20,"cacheRead":300,"cost":{"total":0.002}},"content":[]}}` + "\n"
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(restOfPartial); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tailer2, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
		Host:        "test-host",
	})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	stats2, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2) with heartbeat 404 must be non-fatal, got err: %v", err)
	}
	if stats2.LinesRead != 1 {
		t.Fatalf("ScanOnce(2) LinesRead = %d, want 1", stats2.LinesRead)
	}
	if stats2.BytesRead != int64(len(partialLine)+len(restOfPartial)) {
		t.Fatalf("ScanOnce(2) BytesRead = %d, want %d", stats2.BytesRead, len(partialLine)+len(restOfPartial))
	}
	if stats2.SpansShipped != 1 {
		t.Fatalf("ScanOnce(2) SpansShipped = %d, want 1", stats2.SpansShipped)
	}

	// Verify cumulative tokens across restart by re-enabling heartbeat and appending one more turn.
	heartbeat404.Store(false)
	lineAssist3 := `{"type":"message","id":"a3","parentId":"a2","timestamp":"2026-12-15T19:33:25.000Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-5.6-sol","stopReason":"stop","timestamp":1797363204000,"durationMs":900,"usage":{"input":50,"output":10,"cacheRead":200,"cost":{"total":0.001}},"content":[{"type":"text","text":"All done"}]}}` + "\n"
	f, err = os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(lineAssist3); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if _, err := tailer2.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(3): %v", err)
	}
	mu.Lock()
	hb2 := heartbeats[len(heartbeats)-1]
	mu.Unlock()
	if got := hb2["token_input_total"]; got != float64(1350+5900+200) {
		t.Fatalf("hb2 cumulative token_input_total = %v, want 7450", got)
	}
	if got := hb2["token_cache_read"]; got != float64(5900) {
		t.Fatalf("hb2 cumulative token_cache_read = %v, want 5900", got)
	}
	if got := hb2["token_cache_write"]; got != float64(200) {
		t.Fatalf("hb2 cumulative token_cache_write = %v, want 200", got)
	}
	if got := hb2["token_output_total"]; got != float64(180) {
		t.Fatalf("hb2 cumulative token_output_total = %v, want 180", got)
	}
	if got := hb2["resume_command"]; got != "pi --session "+sessionID {
		t.Fatalf("hb2 resume_command across restart = %v, want %q", got, "pi --session "+sessionID)
	}

	// No-op scan reads 0 bytes/lines.
	statsNoop, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(noop): %v", err)
	}
	if statsNoop.BytesRead != 0 || statsNoop.LinesRead != 0 {
		t.Fatalf("ScanOnce(noop) expected 0 bytes/lines, got %+v", statsNoop)
	}

	// Flush OTLP queue and verify normalized spans in TraceStore.
	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}

	traceID := deriveTraceID(sessionID)
	spans, err := ts.ListByTraceID(ctx, traceID)
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 4 {
		t.Fatalf("expected 4 spans in TraceStore (3 chat + 1 execute_tool), got %d", len(spans))
	}

	var chatSpan, errSpan, toolSpan *SpanRecord
	for i := range spans {
		sp := &spans[i]
		if sp.Client != "pi" {
			t.Fatalf("span %s Client = %q, want pi", sp.SpanID, sp.Client)
		}
		if sp.AgentID != "pi-"+sessionID {
			t.Fatalf("span %s AgentID = %q, want %q", sp.SpanID, sp.AgentID, "pi-"+sessionID)
		}
		if sp.SessionID != sessionID {
			t.Fatalf("span %s SessionID = %q, want %q", sp.SpanID, sp.SessionID, sessionID)
		}
		if sp.Repo != "tree-db/treedb-repo-mcp" {
			t.Fatalf("span %s Repo = %q, want tree-db/treedb-repo-mcp", sp.SpanID, sp.Repo)
		}
		if strings.Contains(sp.InputText, secret) ||
			strings.Contains(sp.OutputText, secret) ||
			strings.Contains(sp.ToolArgsJSON, secret) {
			t.Fatalf("secret leaked into persisted span %s", sp.SpanID)
		}
		switch {
		case sp.OpName == "chat" && sp.InputTokens == 1200:
			chatSpan = sp
		case sp.OpName == "chat" && sp.Status == "error":
			errSpan = sp
		case sp.OpName == "execute_tool" && sp.ToolName == "search_code":
			toolSpan = sp
		}
	}

	if chatSpan == nil {
		t.Fatalf("missing primary chat span in TraceStore: %+v", spans)
	}
	if chatSpan.Model != "gpt-5.6-sol" || chatSpan.Provider != "openai-codex" {
		t.Fatalf("chat span model/provider = %q/%q, want gpt-5.6-sol/openai-codex", chatSpan.Model, chatSpan.Provider)
	}
	if chatSpan.InputTokens != 1200 || chatSpan.OutputTokens != 150 ||
		chatSpan.CacheReadTokens != 5400 || chatSpan.CacheCreateTokens != 200 || chatSpan.ReasoningTokens != 45 {
		t.Fatalf("unexpected chat span tokens: in=%d out=%d cacheRead=%d cacheCreate=%d reasoning=%d",
			chatSpan.InputTokens, chatSpan.OutputTokens, chatSpan.CacheReadTokens, chatSpan.CacheCreateTokens, chatSpan.ReasoningTokens)
	}
	if math.Abs(chatSpan.CostUSD-0.0315) > 1e-9 {
		t.Fatalf("chat span CostUSD = %v, want 0.0315", chatSpan.CostUSD)
	}
	if chatSpan.DurationMs != 4250 {
		t.Fatalf("chat span DurationMs = %d, want 4250", chatSpan.DurationMs)
	}

	if toolSpan == nil {
		t.Fatalf("missing execute_tool child span for search_code")
	}
	if toolSpan.ParentSpanID != chatSpan.SpanID {
		t.Fatalf("tool span ParentSpanID = %q, want %q", toolSpan.ParentSpanID, chatSpan.SpanID)
	}

	if errSpan == nil {
		t.Fatalf("missing error chat span from completed partial line")
	}
	if !strings.Contains(errSpan.ErrorMessage, "upstream rate limit exceeded") {
		t.Fatalf("error span ErrorMessage = %q, want substring 'upstream rate limit exceeded'", errSpan.ErrorMessage)
	}
}

func TestPiTailer_SendsReportedZeroCost(t *testing.T) {
	for cost, want := range map[string]string{
		`,"cost":{"total":0}`:             costReported,
		`,"cost":{"input":0,"output":0}`:  costReported,
		`,"cost":0`:                       costReported,
		`,"cost":{}`:                      costEstimated,
		`,"cost":-1`:                      costEstimated,
		`,"cost":{"total":-1}`:            costEstimated,
		`,"cost":{"input":-1,"output":0}`: costEstimated,
		``:                                costEstimated,
	} {
		var scratch []byte
		line, ok := parsePiSessionLine([]byte(`{"type":"message","id":"a","message":{"role":"assistant","model":"gpt-6.2-sol","usage":{"input":1000`+cost+`},"content":[]}}`), &scratch)
		if !ok {
			t.Fatalf("%q: line was not parsed", cost)
		}
		spans := (&PiTailer{}).buildSpansFromAssistant("s", "abcdef0123456789abcdef0123456789", 1, 1, time.Now().UnixNano(), 1, "gpt-6.2-sol", "p", "", line)
		raw, err := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{"scopeSpans": []any{map[string]any{"spans": spans}}}}})
		if err != nil {
			t.Fatal(err)
		}
		recs, _, err := DecodeOTLPTracesJSON(raw)
		if err != nil || len(recs) != 1 {
			t.Fatalf("%q: spans=%d err=%v", cost, len(recs), err)
		}
		if setCostSource(&recs[0]); recs[0].CostSource != want || (want == costReported) != (recs[0].CostUSD == 0) {
			t.Errorf("%q: got $%v %q, want %q", cost, recs[0].CostUSD, recs[0].CostSource, want)
		}
	}
}

func TestPiTailer_MissingSessionsDirIsCleanNoOp(t *testing.T) {
	t.Parallel()

	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: missingDir,
		Endpoint:    "http://127.0.0.1:1",
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	stats, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce on missing dir returned error: %v", err)
	}
	if stats != (TailerScanStats{}) {
		t.Fatalf("expected zero stats on missing dir, got %+v", stats)
	}
}

func TestPiTailer_RotationGenerationSurvivesRetryAndRestart(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	const sid = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sid+".jsonl")

	header := `{"type":"session","version":3,"id":"` + sid + `","timestamp":"2026-12-15T10:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	assist := `{"type":"message","id":"m1","timestamp":"2026-12-15T10:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":500,"usage":{"input":10,"output":5,"cacheRead":20},"content":[{"type":"text","text":"hi"},{"type":"toolCall","id":"c1","name":"read","arguments":{"path":"a.go"}}]}}` + "\n"

	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(sessionPath, header+assist)

	type ids struct{ parent, child, link string }
	posts := make(chan ids, 8)
	var posted, rejectAt atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				http.Error(w, "bad", 400)
				return
			}
			sp := req.ResourceSpans[0].ScopeSpans[0].Spans
			if len(sp) != 2 {
				t.Errorf("expected 2 spans (chat + tool), got %d", len(sp))
				http.Error(w, "bad", 400)
				return
			}
			if sp[1].Status.Code != 0 {
				t.Errorf("expected request-only toolCall span status code 0 (UNSET), got %d", sp[1].Status.Code)
			}
			posts <- ids{sp[0].SpanID, sp[1].SpanID, sp[1].ParentSpanID}
			if posted.Add(1) == rejectAt.Load() {
				http.Error(w, "retry", http.StatusTooManyRequests)
				return
			}
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()

	scan := func(wantErr bool, wantPosts int) []ids {
		t.Helper()
		tailer, err := NewPiTailer(PiTailerOptions{
			SessionsDir: sessionsDir,
			Endpoint:    srv.URL,
			CursorFile:  cursorFile,
			BatchSize:   2,
		})
		if err != nil {
			t.Fatal(err)
		}
		stats, err := tailer.ScanOnce(context.Background())
		if (err != nil) != wantErr {
			t.Fatalf("ScanOnce: stats=%+v err=%v wantErr=%v", stats, err, wantErr)
		}
		if len(posts) != wantPosts {
			t.Fatalf("got %d trace posts, want %d", len(posts), wantPosts)
		}
		out := make([]ids, wantPosts)
		for i := range out {
			out[i] = <-posts
			if out[i].parent == "" || out[i].child == "" || out[i].parent == out[i].child || out[i].link != out[i].parent {
				t.Fatalf("invalid span link: %+v", out[i])
			}
		}
		return out
	}

	first := scan(false, 1)[0]

	// Replace inode with identical contents and fail the first attempt with HTTP 429.
	write(sessionPath+".new", header+assist)
	if err := os.Rename(sessionPath+".new", sessionPath); err != nil {
		t.Fatal(err)
	}
	rejectAt.Store(posted.Load() + 1)
	failed := scan(true, 1)[0]
	retried := scan(false, 1)[0]
	if failed != retried {
		t.Fatalf("retry span IDs mismatch: failed=%+v retried=%+v", failed, retried)
	}
	if first.parent == retried.parent || first.child == retried.child {
		t.Fatalf("rotation reused span IDs: first=%+v retried=%+v", first, retried)
	}
}

func TestDerivePiActiveRepo(t *testing.T) {
	t.Parallel()

	// 1. Standard git checkout with HTTPS remote.
	repoDir := filepath.Join(t.TempDir(), "checkout")
	subDir := filepath.Join(repoDir, "internal", "traces")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/tree-db/treedb.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := derivePiActiveRepo(subDir); got != "tree-db/treedb" {
		t.Fatalf("derivePiActiveRepo(subdir) = %q, want tree-db/treedb", got)
	}

	// 2. Git worktree (.git file pointing to worktrees/<name> + commondir -> main .git/config).
	mainGit := filepath.Join(t.TempDir(), "main", ".git")
	wtGit := filepath.Join(mainGit, "worktrees", "wt-496")
	wtDir := filepath.Join(t.TempDir(), "wt-496")
	if err := os.MkdirAll(wtGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainGit, "config"), []byte("[remote \"origin\"]\n\turl = ssh://git@github.com/tree-db/treedb-repo-mcp.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := derivePiActiveRepo(wtDir); got != "tree-db/treedb-repo-mcp" {
		t.Fatalf("derivePiActiveRepo(worktree) = %q, want tree-db/treedb-repo-mcp", got)
	}

	// 3. Quoted url = "..." in .git/config (including inline comment).
	quotedRepo := filepath.Join(t.TempDir(), "quoted-repo")
	if err := os.MkdirAll(filepath.Join(quotedRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quotedRepo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = \"https://github.com/tree-db/treedb-repo-mcp.git\" # comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := derivePiActiveRepo(quotedRepo); got != "tree-db/treedb-repo-mcp" {
		t.Fatalf("derivePiActiveRepo(quoted url) = %q, want tree-db/treedb-repo-mcp", got)
	}

	// 4. Synthetic non-existent paths and bare home dirs.
	if got := derivePiActiveRepo("/Users/alice/dev/tree-db/treedb-repo-mcp"); got != "tree-db/treedb-repo-mcp" {
		t.Fatalf("derivePiActiveRepo(synthetic /dev) = %q, want tree-db/treedb-repo-mcp", got)
	}
	if got := derivePiActiveRepo("/Users/alice"); got != "" {
		t.Fatalf("derivePiActiveRepo(home) = %q, want empty", got)
	}
	if got := derivePiActiveRepo("/"); got != "" {
		t.Fatalf("derivePiActiveRepo(/) = %q, want empty", got)
	}
}

func TestPiTailer_PendingUserPromptPersistsAcrossScans(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "cccccccc-1111-2222-3333-444444444444"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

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

	secret := "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	scan1Lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T10:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb-repo-mcp"}` + "\n" +
		`{"type":"message","id":"u1","timestamp":"2026-12-15T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Explain cache miss with ` + secret + `"}],"timestamp":1797328801000}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(scan1Lines), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	tailer1, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer(1): %v", err)
	}
	if _, err := tailer1.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}

	// Persisted cursor must retain the redacted pending user prompt and never leak raw secrets on disk.
	rawCursor, err := os.ReadFile(cursorFile)
	if err != nil {
		t.Fatalf("read cursor file: %v", err)
	}
	if strings.Contains(string(rawCursor), secret) {
		t.Fatalf("cursor file leaked unredacted secret: %s", string(rawCursor))
	}
	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("piCursorStore.Load: %v", err)
	}
	cur1, ok := cs.Get("2026-12-15_" + sessionID + ".jsonl")
	if !ok || !strings.Contains(cur1.PendingUserPrompt, "Explain cache miss") {
		t.Fatalf("expected persisted PendingUserPrompt after scan 1, got ok=%v cur=%+v", ok, cur1)
	}

	// Append the assistant reply and scan with a fresh PiTailer instance (simulating poll boundary / restart).
	assistLine := `{"type":"message","id":"a1","timestamp":"2026-12-15T10:00:04Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","timestamp":1797328801000,"durationMs":3000,"usage":{"input":200,"output":40,"cacheRead":100},"content":[{"type":"text","text":"Cache miss explained"}]}}` + "\n"
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(assistLine); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tailer2, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	if _, err := tailer2.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}

	// After consumption, PendingUserPrompt must be cleared in persisted cursor.
	cs2 := newPiCursorStore(cursorFile)
	if err := cs2.Load(); err != nil {
		t.Fatalf("piCursorStore.Load(2): %v", err)
	}
	if cur2, _ := cs2.Get("2026-12-15_" + sessionID + ".jsonl"); cur2.PendingUserPrompt != "" {
		t.Fatalf("expected PendingUserPrompt cleared after assistant turn, got %q", cur2.PendingUserPrompt)
	}

	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("otlpHandler.Shutdown: %v", err)
	}

	spans, err := ts.ListByTraceID(ctx, deriveTraceID(sessionID))
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("expected 1 chat span, got %d", len(spans))
	}
	if !strings.Contains(spans[0].InputText, "Explain cache miss") {
		t.Fatalf("expected InputText populated across scan boundary, got %q", spans[0].InputText)
	}
	if strings.Contains(spans[0].InputText, secret) {
		t.Fatalf("secret leaked into persisted InputText: %q", spans[0].InputText)
	}
}

func TestComputePiSpanTiming_BackdatesToPrevStepWhenDurationOmitted(t *testing.T) {
	t.Parallel()

	prevStep := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).UnixNano()
	completion := time.Date(2026, 12, 15, 10, 0, 5, 0, time.UTC).UnixNano()

	startNs, durMs := computePiSpanTiming(0, completion, 0, prevStep)
	if startNs != prevStep {
		t.Fatalf("startNs = %d (%s), want prevStep %d (%s)", startNs, time.Unix(0, startNs).UTC(), prevStep, time.Unix(0, prevStep).UTC())
	}
	if durMs != 5000 {
		t.Fatalf("durMs = %d, want 5000", durMs)
	}
	if endNs := startNs + durMs*int64(time.Millisecond); endNs != completion {
		t.Fatalf("endNs = %d (%s), want completion %d (%s)", endNs, time.Unix(0, endNs).UTC(), completion, time.Unix(0, completion).UTC())
	}

	// Verify end-to-end through PiTailer + TraceStore and cursor LastStepNs.
	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "dddddddd-1111-2222-3333-444444444444"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T09:59:59Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"u1","timestamp":"2026-12-15T10:00:00Z","message":{"role":"user","content":[{"type":"text","text":"ping"}]}}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T10:00:05Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","usage":{"input":10,"output":5},"content":[{"type":"text","text":"pong"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := NewOTLPHandler(ts, OTLPOptions{BatchSize: 8, FlushInterval: 10 * time.Millisecond})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if _, err := tailer.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	spans, err := ts.ListByTraceID(ctx, deriveTraceID(sessionID))
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	if spans[0].StartNs != prevStep || spans[0].DurationMs != 5000 {
		t.Fatalf("span timing = [start=%d, dur=%dms], want [start=%d, dur=5000ms]", spans[0].StartNs, spans[0].DurationMs, prevStep)
	}

	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cur, ok := cs.Get("2026-12-15_" + sessionID + ".jsonl"); !ok || cur.LastStepNs != completion {
		t.Fatalf("persisted LastStepNs = %d, want completion %d", cur.LastStepNs, completion)
	}
}

func TestPiTailer_UUIDv7DistinctAgentIDsSymlinkRootHeartbeatAndSaveRetryAndMaxLineBytes(t *testing.T) {
	t.Parallel()

	// 1. UUIDv7 session IDs sharing an 8-char timestamp prefix must never collide on agent_id.
	idA := piAgentID("01a27b31-1111-7000-8000-000000000001")
	idB := piAgentID("01a27b31-2222-7000-8000-000000000002")
	if idA == idB {
		t.Fatalf("UUIDv7 session IDs collided on piAgentID: %q", idA)
	}
	if idA != "pi-01a27b31-1111-7000-8000-000000000001" {
		t.Fatalf("unexpected piAgentID: %q", idA)
	}

	// 2. Symlinked SessionsDir + MaxLineBytes enforcement on final fragment + HeartbeatPending retry + Save retry.
	realSessions := filepath.Join(t.TempDir(), "real-sessions")
	if err := os.MkdirAll(filepath.Join(realSessions, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	symSessions := filepath.Join(t.TempDir(), "sym-sessions")
	if err := os.Symlink(realSessions, symSessions); err != nil {
		t.Fatal(err)
	}

	sessionID := "01a27b31-aaaa-7000-8000-000000000099"
	sessionPath := filepath.Join(realSessions, "nested", "2026-12-15_"+sessionID+".jsonl")
	header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T10:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	oversized := `{"type":"message","id":"big","timestamp":"2026-12-15T10:00:01Z","message":{"role":"assistant","model":"gpt-5.6-sol","content":[{"type":"text","text":"` + strings.Repeat("A", 400) + `"}]}}` + "\n"
	valid := `{"type":"message","id":"ok1","timestamp":"2026-12-15T10:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"small"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(header+oversized+valid), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failHeartbeat atomic.Bool
		hbCount       atomic.Int32
		tracePosts    atomic.Int32
	)
	failHeartbeat.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			tracePosts.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case "/api/agents/heartbeat":
			if failHeartbeat.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			hbCount.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	cursorPath := filepath.Join(t.TempDir(), "pi-cursors.json")
	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir:  symSessions,
		Endpoint:     srv.URL,
		CursorFile:   cursorPath,
		MaxLineBytes: 300,
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}

	// Block cursorPath with a directory right before ScanOnce(1) so Save() fails transiently,
	// then remove it so ScanOnce(2) retries Save() with 0 new bytes.
	if err := os.MkdirAll(cursorPath, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	stats1, err := tailer.ScanOnce(ctx)
	if err == nil {
		t.Fatalf("expected Save() error when cursor path is a directory")
	}
	if stats1.FilesScanned != 1 {
		t.Fatalf("symlinked SessionsDir FilesScanned = %d, want 1", stats1.FilesScanned)
	}
	// Oversized line (> 300 bytes) must be skipped while header + valid line are processed.
	if stats1.LinesRead != 2 || stats1.SpansShipped != 1 {
		t.Fatalf("expected oversized line skipped (LinesRead=2, SpansShipped=1), got %+v", stats1)
	}
	if hbCount.Load() != 0 {
		t.Fatalf("expected 0 successful heartbeats while 503 active, got %d", hbCount.Load())
	}

	// Unblock both cursor Save() and heartbeat endpoint, then scan again with 0 new file bytes.
	if err := os.Remove(cursorPath); err != nil {
		t.Fatal(err)
	}
	failHeartbeat.Store(false)

	stats2, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2) retry failed: %v", err)
	}
	if stats2.BytesRead != 0 || stats2.LinesRead != 0 {
		t.Fatalf("ScanOnce(2) expected 0 new bytes/lines, got %+v", stats2)
	}
	if hbCount.Load() != 1 {
		t.Fatalf("expected pending heartbeat retried on ScanOnce(2), got hbCount=%d", hbCount.Load())
	}
	if fi, err := os.Stat(cursorPath); err != nil || fi.IsDir() {
		t.Fatalf("expected pending dirty cursor Save() retried and persisted to regular file %s: err=%v", cursorPath, err)
	}
}

func TestPiTailer_HeartbeatRetryPreservesFailedStatusAndLastTool(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-eeee-7000-8000-000000000011"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	now := time.Now().UTC()
	ts0 := now.Add(-10 * time.Second).Format(time.RFC3339)
	ts1 := now.Add(-5 * time.Second).Format(time.RFC3339)
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"` + ts0 + `","cwd":"/Users/alice/dev/tree-db/treedb-repo-mcp"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"` + ts1 + `","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"error","errorMessage":"tool crash","durationMs":1200,"usage":{"input":50,"output":10},"content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"cmd":"go test"}}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failHB     atomic.Bool
		mu         sync.Mutex
		heartbeats []map[string]any
	)
	failHB.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/agents/heartbeat" {
			if failHB.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				mu.Lock()
				heartbeats = append(heartbeats, m)
				mu.Unlock()
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer1, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer(1): %v", err)
	}
	if _, err := tailer1.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}

	// Verify pending status & last_tool were persisted on disk.
	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("Load(1): %v", err)
	}
	cur, ok := cs.Get("2026-12-15_" + sessionID + ".jsonl")
	if !ok || !cur.HeartbeatPending || cur.PendingStatus != "failed" || cur.PendingLastTool != "bash" {
		t.Fatalf("expected persisted pending heartbeat state (failed/bash), got ok=%v cur=%+v", ok, cur)
	}

	// Restart tailer from cursor file and allow heartbeat to succeed with 0 new file bytes.
	failHB.Store(false)
	tailer2, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	stats2, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}
	if stats2.LinesRead != 0 || stats2.PresenceSent != 1 {
		t.Fatalf("expected 0 lines read and 1 retried heartbeat, got %+v", stats2)
	}

	mu.Lock()
	if len(heartbeats) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 retried heartbeat, got %d", len(heartbeats))
	}
	hb := heartbeats[0]
	mu.Unlock()
	if got := hb["status"]; got != "failed" {
		t.Fatalf("retried heartbeat status = %v, want failed", got)
	}
	if got := hb["last_tool"]; got != "bash" {
		t.Fatalf("retried heartbeat last_tool = %v, want bash", got)
	}

	// Verify pending fields cleared after successful retry.
	cs2 := newPiCursorStore(cursorFile)
	if err := cs2.Load(); err != nil {
		t.Fatalf("Load(2): %v", err)
	}
	cur2, _ := cs2.Get("2026-12-15_" + sessionID + ".jsonl")
	if cur2.HeartbeatPending || cur2.PendingStatus != "" || cur2.PendingLastTool != "" {
		t.Fatalf("expected pending heartbeat fields cleared after retry, got %+v", cur2)
	}
}

func TestPiTailer_HistoricalArchivedSessionShipsTracesWithoutHeartbeat(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-ffff-7000-8000-000000000022"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	fixedNow := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	twoHoursAgo := fixedNow.Add(-2 * time.Hour)
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"` + twoHoursAgo.Format(time.RFC3339) + `","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"` + twoHoursAgo.Add(2*time.Second).Format(time.RFC3339) + `","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":500,"usage":{"input":100,"output":25,"cacheRead":400},"content":[{"type":"text","text":"archived turn"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sessionPath, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}

	var tracePosts, hbPosts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			tracePosts.Add(1)
		case "/api/agents/heartbeat":
			hbPosts.Add(1)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	tailer.nowFn = func() time.Time { return fixedNow }

	stats, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if stats.SpansShipped != 1 || tracePosts.Load() != 1 {
		t.Fatalf("expected archived session to ship OTLP span, got stats=%+v tracePosts=%d", stats, tracePosts.Load())
	}
	if stats.PresenceSent != 0 || hbPosts.Load() != 0 {
		t.Fatalf("expected 0 heartbeats for 2-hour-old archived session, got stats=%+v hbPosts=%d", stats, hbPosts.Load())
	}
}

func TestPiTailer_SkipsNonRegularFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")

	// Create a named pipe (FIFO) and a symlink pointing to it; opening either would block forever.
	fifoPath := filepath.Join(sessionsDir, "blocking-pipe.jsonl")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Skipf("mkfifo unsupported on this platform: %v", err)
	}
	if err := os.Symlink(fifoPath, filepath.Join(sessionsDir, "link-to-pipe.jsonl")); err != nil {
		t.Fatal(err)
	}

	// Also place one valid regular session file to ensure normal files still process.
	sessionID := "01a27b31-1234-7000-8000-000000000033"
	validPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T19:55:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T19:55:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":200,"usage":{"input":20,"output":5},"content":[{"type":"text","text":"regular file"}]}}` + "\n"
	if err := os.WriteFile(validPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}

	stats, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if stats.FilesScanned != 1 || stats.SpansShipped != 1 {
		t.Fatalf("expected only the 1 regular .jsonl file scanned (FIFOs skipped), got %+v", stats)
	}
}

func TestPiTailer_RedactsEscapedSecretsInsideToolArguments(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-5001-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	const leakedPass = "correct-horse-battery-staple"
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":300,"usage":{"input":50,"output":20},"content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"export PASSWORD=\"` + leakedPass + `\"","nested":["auth_token=\"` + leakedPass + `\""]}}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	otlpHandler := NewOTLPHandler(ts, OTLPOptions{BatchSize: 8, FlushInterval: 10 * time.Millisecond})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if _, err := tailer.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	spans, err := ts.ListByTraceID(ctx, deriveTraceID(sessionID))
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	foundTool := false
	for _, sp := range spans {
		if sp.ToolName == "bash" {
			foundTool = true
			if strings.Contains(sp.ToolArgsJSON, leakedPass) {
				t.Fatalf("escaped secret leaked in ToolArgsJSON: %s", sp.ToolArgsJSON)
			}
			if !strings.Contains(sp.ToolArgsJSON, "[REDACTED]") {
				t.Fatalf("expected [REDACTED] in ToolArgsJSON, got: %s", sp.ToolArgsJSON)
			}
		}
	}
	if !foundTool {
		t.Fatalf("expected bash execute_tool span in TraceStore")
	}
}

func TestPiTailer_EnforcesBatchSizeWithinOversizedAssistantTurn(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-5002-7000-8000-000000000002"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	// Build 1 assistant turn with 9 tool calls -> 10 spans total, with BatchSize=4 -> chunks 4, 4, 2.
	var toolCalls []string
	for i := 0; i < 9; i++ {
		toolCalls = append(toolCalls, `{"type":"toolCall","id":"c`+itoa(i)+`","name":"read","arguments":{"idx":`+itoa(i)+`}}`)
	}
	header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	oversizedTurn := `{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":400,"usage":{"input":100,"output":20},"content":[` + strings.Join(toolCalls, ",") + `]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(header+oversizedTurn), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		batchSizes  []int
		spanIDLists [][]string
		postNum     atomic.Int32
		failPostNum atomic.Int32
	)
	failPostNum.Store(2) // Fail chunk 2 on first scan; cursor must NOT advance past oversizedTurn.

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode OTLP: %v", err)
				http.Error(w, "bad", 400)
				return
			}
			spans := req.ResourceSpans[0].ScopeSpans[0].Spans
			ids := make([]string, len(spans))
			for i, s := range spans {
				ids[i] = s.SpanID
			}
			mu.Lock()
			batchSizes = append(batchSizes, len(spans))
			spanIDLists = append(spanIDLists, ids)
			mu.Unlock()
			if postNum.Add(1) == failPostNum.Load() {
				http.Error(w, "too many requests", http.StatusTooManyRequests)
				return
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 4})
	if err != nil {
		t.Fatalf("NewPiTailer(1): %v", err)
	}
	if _, err := tailer1.ScanOnce(ctx); err == nil {
		t.Fatalf("expected ScanOnce(1) to fail on chunk 2 HTTP 429")
	}

	// Cursor must stay at start of oversizedTurn with PartialSpansSent == 4 (chunk 1 accepted).
	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("Load(1): %v", err)
	}
	cur1, ok := cs.Get("2026-12-15_" + sessionID + ".jsonl")
	if !ok {
		t.Fatalf("expected persisted partial cursor after chunk 1 succeeded")
	}
	if cur1.Offset != int64(len(header)) || cur1.PartialLineOffset != int64(len(header)) || cur1.PartialSpansSent != 4 {
		t.Fatalf("unexpected partial cursor after chunk 2 429: %+v (want offset=%d partial_sent=4)", cur1, len(header))
	}

	// Retry: MUST resume strictly at chunk 2 (4, 2) without re-sending already-accepted chunk 1!
	failPostNum.Store(0)
	tailer2, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 4})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	stats2, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2) retry failed: %v", err)
	}
	if stats2.SpansShipped != 6 {
		t.Fatalf("ScanOnce(2) SpansShipped = %d, want 6 (only remaining chunks 2 and 3)", stats2.SpansShipped)
	}

	mu.Lock()
	defer mu.Unlock()
	// Posts: [4(accepted), 4(failed)] from ScanOnce(1), then [4(accepted), 2(accepted)] from ScanOnce(2).
	wantSizes := []int{4, 4, 4, 2}
	if len(batchSizes) != len(wantSizes) {
		t.Fatalf("batchSizes = %v, want %v", batchSizes, wantSizes)
	}
	for i, want := range wantSizes {
		if batchSizes[i] != want {
			t.Fatalf("batchSizes[%d] = %d, want %d (all=%v)", i, batchSizes[i], want, batchSizes)
		}
	}
	// Chunk 2 on retry matches exact deterministic IDs of failed attempt 1, and zero chunk 1 IDs reappear.
	chunk1Set := make(map[string]struct{}, 4)
	for _, id := range spanIDLists[0] {
		chunk1Set[id] = struct{}{}
	}
	for i := 0; i < 4; i++ {
		if spanIDLists[1][i] != spanIDLists[2][i] {
			t.Fatalf("chunk 2 span IDs not deterministic across retry: failed=%v retried=%v", spanIDLists[1], spanIDLists[2])
		}
		if _, dup := chunk1Set[spanIDLists[2][i]]; dup {
			t.Fatalf("retry re-sent already-accepted chunk 1 span ID %q", spanIDLists[2][i])
		}
	}
	for _, id := range spanIDLists[3] {
		if _, dup := chunk1Set[id]; dup {
			t.Fatalf("chunk 3 re-sent already-accepted chunk 1 span ID %q", id)
		}
	}

	cs2 := newPiCursorStore(cursorFile)
	if err := cs2.Load(); err != nil {
		t.Fatalf("Load(2): %v", err)
	}
	if cur, ok := cs2.Get("2026-12-15_" + sessionID + ".jsonl"); !ok || cur.Offset != int64(len(header)+len(oversizedTurn)) || cur.PartialSpansSent != 0 || cur.PartialLineOffset != 0 {
		t.Fatalf("cursor did not advance and clear partial state after all chunks succeeded: ok=%v cur=%+v", ok, cur)
	}
}

func TestPiTailer_NoHeartbeatForMalformedOrUnrelatedJSONL(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	path := filepath.Join(sessionsDir, "2026-12-15_unrelated.jsonl")
	content := "\n{not valid json\n{\"foo\":\"bar\"}\n{\"type\":\"unknown\",\"id\":\"x\"}\n{\"type\":\"message\",\"message\":{\"role\":\"invalid\"}}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	var hbPosts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/api/agents/heartbeat" {
			hbPosts.Add(1)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	stats, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if stats.PresenceSent != 0 || hbPosts.Load() != 0 {
		t.Fatalf("expected 0 heartbeats for malformed/unrelated JSONL, got stats=%+v hbPosts=%d", stats, hbPosts.Load())
	}
}

func TestPiTailer_CumulativeCacheWriteTokensAcrossScansAndRestart(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-5004-7000-8000-000000000004"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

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
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	scan1 := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4","stopReason":"stop","durationMs":300,"usage":{"input":100,"output":40,"cacheRead":200,"cacheWrite":300},"content":[{"type":"text","text":"turn 1"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(scan1), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	tailer1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer(1): %v", err)
	}
	if _, err := tailer1.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}

	// Append turn 2 and scan with a fresh tailer loaded from cursor file.
	turn2 := `{"type":"message","id":"a2","timestamp":"2026-12-15T20:00:05Z","message":{"role":"assistant","model":"claude-sonnet-4","stopReason":"stop","durationMs":200,"usage":{"input":50,"output":20,"cacheRead":100,"cacheWrite":150},"content":[{"type":"text","text":"turn 2"}]}}` + "\n"
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(turn2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tailer2, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	if _, err := tailer2.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(heartbeats) != 2 {
		t.Fatalf("expected 2 heartbeats, got %d", len(heartbeats))
	}
	if got := heartbeats[0]["token_cache_write"]; got != float64(300) {
		t.Fatalf("hb1 token_cache_write = %v, want 300", got)
	}
	if got := heartbeats[0]["token_input_total"]; got != float64(600) {
		t.Fatalf("hb1 token_input_total = %v, want 600 (100+200+300)", got)
	}
	if got := heartbeats[1]["token_cache_write"]; got != float64(450) {
		t.Fatalf("hb2 cumulative token_cache_write = %v, want 450", got)
	}
	if got := heartbeats[1]["token_input_total"]; got != float64(900) {
		t.Fatalf("hb2 cumulative token_input_total = %v, want 900 (150+300+450)", got)
	}
}

func TestPiTailer_NewUserMessageResetsPendingFailedStatusToWorking(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-5005-7000-8000-000000000005"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	scan1 := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"error","errorMessage":"boom","durationMs":100,"usage":{"input":10,"output":5},"content":[]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(scan1), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failHB     atomic.Bool
		mu         sync.Mutex
		heartbeats []map[string]any
	)
	failHB.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/agents/heartbeat" {
			if failHB.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				mu.Lock()
				heartbeats = append(heartbeats, m)
				mu.Unlock()
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer(1): %v", err)
	}
	if _, err := tailer1.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}

	// Append a new user message starting a fresh turn, then allow heartbeat to succeed.
	newUserLine := `{"type":"message","id":"u2","timestamp":"2026-12-15T20:00:10Z","message":{"role":"user","content":[{"type":"text","text":"Try again please"}]}}` + "\n"
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(newUserLine); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	failHB.Store(false)
	tailer2, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	if _, err := tailer2.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(heartbeats) != 1 {
		t.Fatalf("expected 1 heartbeat, got %d", len(heartbeats))
	}
	if got := heartbeats[0]["status"]; got != "working" {
		t.Fatalf("expected new user message to reset status from failed to working, got %v", got)
	}
}

func TestPiTailer_OldMtimeWithTimestamplessAssistantDoesNotSendHeartbeat(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-5006-7000-8000-000000000006"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	fixedNow := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	twoHoursAgo := fixedNow.Add(-2 * time.Hour)

	// Assistant message intentionally omits both top-level timestamp and message.timestamp.
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":300,"usage":{"input":40,"output":10},"content":[{"type":"text","text":"old no-ts reply"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sessionPath, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}

	var tracePosts, hbPosts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			tracePosts.Add(1)
		case "/api/agents/heartbeat":
			hbPosts.Add(1)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	tailer.nowFn = func() time.Time { return fixedNow }

	stats, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if stats.SpansShipped != 1 || tracePosts.Load() != 1 {
		t.Fatalf("expected OTLP span shipped for timestamp-less old file, got stats=%+v tracePosts=%d", stats, tracePosts.Load())
	}
	if stats.PresenceSent != 0 || hbPosts.Load() != 0 {
		t.Fatalf("expected 0 heartbeats for old-mtime file with timestamp-less assistant message, got stats=%+v hbPosts=%d", stats, hbPosts.Load())
	}
}

func TestPiResumeCommand_ValidatesSessionID(t *testing.T) {
	t.Parallel()

	validIDs := []string{
		"01a27b31-b594-7272-a909-c6f94f00269c", // UUIDv7
		"22222222-3333-4444-5555-666666666666", // UUIDv4
		"session_1.2-abcXYZ",
	}
	for _, id := range validIDs {
		if !isValidPiSessionID(id) {
			t.Fatalf("expected valid session ID %q", id)
		}
		if got := piResumeCommand(id); got != "pi --session "+id {
			t.Fatalf("piResumeCommand(%q) = %q, want %q", id, got, "pi --session "+id)
		}
	}

	invalidIDs := []string{
		"",
		"-leading-dash",
		"--exec=sh",
		"abc;id",
		"abc$(whoami)",
		"abc`id`",
		"abc def",
		"abc\nid",
		"../etc/passwd",
		strings.Repeat("a", 129),
	}
	for _, id := range invalidIDs {
		if isValidPiSessionID(id) {
			t.Fatalf("expected invalid session ID %q to be rejected", id)
		}
		if got := piResumeCommand(id); got != "" {
			t.Fatalf("piResumeCommand(%q) = %q, want empty", id, got)
		}
	}

	// End-to-end: crafted session ID in JSONL must omit resume_command in heartbeat.
	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionPath := filepath.Join(sessionsDir, "crafted.jsonl")
	craftedID := "abc;echo pwned"
	lines := `{"type":"session","version":3,"id":"` + craftedID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"hi"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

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
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if _, err := tailer.ScanOnce(context.Background()); err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(heartbeats) != 1 {
		t.Fatalf("expected 1 heartbeat, got %d", len(heartbeats))
	}
	if got, exists := heartbeats[0]["resume_command"]; exists && got != "" {
		t.Fatalf("crafted session ID must omit resume_command, got %v", got)
	}
}

func TestPiTailer_RejectsJSONLSymlinkPointingOutsideSessionsDir(t *testing.T) {
	t.Parallel()

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret-outside.jsonl")
	sessionID := "01a27b31-6001-7000-8000-000000000001"
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"outside secret"}]}}` + "\n"
	if err := os.WriteFile(outsideFile, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	realSessionsDir := filepath.Join(t.TempDir(), "real-sessions")
	if err := os.MkdirAll(realSessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink inside sessionsDir pointing to a valid .jsonl outside sessionsDir must be rejected.
	if err := os.Symlink(outsideFile, filepath.Join(realSessionsDir, "escape.jsonl")); err != nil {
		t.Fatal(err)
	}

	// Symlinked sessionsDir root itself must remain supported.
	symRoot := filepath.Join(t.TempDir(), "sym-sessions-root")
	if err := os.Symlink(realSessionsDir, symRoot); err != nil {
		t.Fatal(err)
	}

	var tracePosts, hbPosts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			tracePosts.Add(1)
		case "/api/agents/heartbeat":
			hbPosts.Add(1)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: symRoot, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}

	stats1, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}
	if stats1.FilesScanned != 0 || stats1.SpansShipped != 0 || stats1.PresenceSent != 0 || tracePosts.Load() != 0 || hbPosts.Load() != 0 {
		t.Fatalf("symlink .jsonl inside sessionsDir must not be scanned/exported, got stats=%+v traces=%d hb=%d", stats1, tracePosts.Load(), hbPosts.Load())
	}

	// Place a real regular .jsonl inside the symlinked sessions root and confirm it still works.
	if err := os.WriteFile(filepath.Join(realSessionsDir, "legit.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	stats2, err := tailer.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}
	if stats2.FilesScanned != 1 || stats2.SpansShipped != 1 || tracePosts.Load() != 1 {
		t.Fatalf("expected regular .jsonl under symlinked sessions root to ship, got stats=%+v traces=%d", stats2, tracePosts.Load())
	}
}

func TestDerivePiActiveRepo_DoesNotBlockOnGitMetadataFIFOs(t *testing.T) {
	t.Parallel()

	// 1. FIFO directly at <repo>/.git must not block derivePiActiveRepo.
	fifoGitDir := filepath.Join(t.TempDir(), "fifo-dotgit-repo")
	if err := os.MkdirAll(fifoGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoGitDir, ".git"), 0o644); err != nil {
		t.Skipf("mkfifo unsupported on this platform: %v", err)
	}
	if got := derivePiActiveRepo(fifoGitDir); got != "fifo-dotgit-repo" {
		t.Fatalf("derivePiActiveRepo(fifo .git) = %q, want fifo-dotgit-repo", got)
	}

	// 2. FIFO at <repo>/.git/config must not block derivePiActiveRepo.
	fifoCfgDir := filepath.Join(t.TempDir(), "fifo-gitconfig-repo")
	if err := os.MkdirAll(filepath.Join(fifoCfgDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoCfgDir, ".git", "config"), 0o644); err != nil {
		t.Skipf("mkfifo unsupported on this platform: %v", err)
	}
	if got := derivePiActiveRepo(fifoCfgDir); got != "fifo-gitconfig-repo" {
		t.Fatalf("derivePiActiveRepo(fifo .git/config) = %q, want fifo-gitconfig-repo", got)
	}
}

func TestPiTailer_FailClosedWhenStructuredToolArgsExceedRedactionDepth(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-7001-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	const secret = "correct-horse-battery-staple"
	// Nest beyond maxPiRedactJSONDepth (64) with an escaped quoted password inside.
	depth := maxPiRedactJSONDepth + 8
	nested := strings.Repeat("[", depth) + `{"command":"export PASSWORD=\"` + secret + `\""}` + strings.Repeat("]", depth)
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":20,"output":5},"content":[{"type":"toolCall","id":"c1","name":"bash","arguments":` + nested + `}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	otlpHandler := NewOTLPHandler(ts, OTLPOptions{BatchSize: 8, FlushInterval: 10 * time.Millisecond})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			otlpHandler.ServeHTTP(w, r)
		case "/api/agents/heartbeat":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if _, err := tailer.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Also directly verify malformed structured JSON fails closed.
	malformed := `{"command":"export PASSWORD=\"` + secret + `\""` // missing closing brace
	if got := tailer.redactToolArgsJSON(malformed); strings.Contains(got, secret) || got != piToolArgsRedactionFailClosedMarker {
		t.Fatalf("malformed structured tool args did not fail closed: got %q", got)
	}

	spans, err := ts.ListByTraceID(ctx, deriveTraceID(sessionID))
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	foundTool := false
	for _, sp := range spans {
		if sp.ToolName == "bash" {
			foundTool = true
			if strings.Contains(sp.ToolArgsJSON, secret) {
				t.Fatalf("secret leaked when nesting exceeded maxPiRedactJSONDepth: %s", sp.ToolArgsJSON)
			}
			if sp.ToolArgsJSON != piToolArgsRedactionFailClosedMarker {
				t.Fatalf("ToolArgsJSON = %q, want fail-closed marker %q", sp.ToolArgsJSON, piToolArgsRedactionFailClosedMarker)
			}
		}
	}
	if !foundTool {
		t.Fatalf("expected bash execute_tool span in TraceStore")
	}
}

func TestPiTailer_DetectsSameInodeRewriteToEqualAndGreaterSize(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionPath := filepath.Join(sessionsDir, "reused-inode.jsonl")

	rewriteInPlace := func(content string) {
		t.Helper()
		f, err := os.OpenFile(sessionPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(content); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	sid1 := "01a27b31-7002-7000-8000-000000000001"
	sid2 := "01a27b31-7002-7000-8000-000000000002"
	sid3 := "01a27b31-7002-7000-8000-000000000003"
	content1 := `{"type":"session","version":3,"id":"` + sid1 + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"session-one"}]}}` + "\n"
	content2 := `{"type":"session","version":3,"id":"` + sid2 + `","timestamp":"2026-12-15T20:01:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:01:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":20,"output":6},"content":[{"type":"text","text":"session-two"}]}}` + "\n"
	if len(content1) != len(content2) {
		t.Fatalf("test setup: expected equal lengths, got %d vs %d", len(content1), len(content2))
	}
	content3 := `{"type":"session","version":3,"id":"` + sid3 + `","timestamp":"2026-12-15T20:02:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T20:02:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":30,"output":7},"content":[{"type":"text","text":"session-three-longer-payload"}]}}` + "\n"

	var (
		mu       sync.Mutex
		traceIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil && len(req.ResourceSpans) > 0 {
				sp := req.ResourceSpans[0].ScopeSpans[0].Spans
				if len(sp) > 0 {
					mu.Lock()
					traceIDs = append(traceIDs, sp[0].TraceID)
					mu.Unlock()
				}
			}
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	rewriteInPlace(content1)
	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if stats, err := tailer.ScanOnce(ctx); err != nil || stats.SpansShipped != 1 {
		t.Fatalf("ScanOnce(1): stats=%+v err=%v", stats, err)
	}

	// Same-inode rewrite to EQUAL size must be detected via prefix SHA-256!
	rewriteInPlace(content2)
	if stats, err := tailer.ScanOnce(ctx); err != nil || stats.SpansShipped != 1 {
		t.Fatalf("ScanOnce(2 equal-size rewrite): stats=%+v err=%v", stats, err)
	}

	// Same-inode rewrite to GREATER size must also be detected via prefix SHA-256!
	rewriteInPlace(content3)
	if stats, err := tailer.ScanOnce(ctx); err != nil || stats.SpansShipped != 1 {
		t.Fatalf("ScanOnce(3 greater-size rewrite): stats=%+v err=%v", stats, err)
	}

	mu.Lock()
	defer mu.Unlock()
	wantTraces := []string{deriveTraceID(sid1), deriveTraceID(sid2), deriveTraceID(sid3)}
	if len(traceIDs) != 3 {
		t.Fatalf("expected 3 traces across in-place rewrites, got %v", traceIDs)
	}
	for i, want := range wantTraces {
		if traceIDs[i] != want {
			t.Fatalf("traceIDs[%d] = %q, want %q", i, traceIDs[i], want)
		}
	}
}

func TestPiTailer_BoundsOTLPRequestSizeAndHandlesHTTP413WithRealHandler(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-7003-7000-8000-000000000003"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	// Use a tight MaxBodyBytes (6 KiB) on the real OTLPHandler while setting MaxRequestBytes
	// higher (12 KiB) so HTML-escaped '<' expansion triggers both client splitting and HTTP 413 fallback!
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	otlpHandler := NewOTLPHandler(ts, OTLPOptions{
		BatchSize:     16,
		FlushInterval: 10 * time.Millisecond,
		MaxBodyBytes:  6 << 10,
	})
	defer func() { _ = otlpHandler.Shutdown(context.Background()) }()

	var tracePosts, got413 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			tracePosts.Add(1)
			rec := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
			otlpHandler.ServeHTTP(rec, r)
			if rec.status == http.StatusRequestEntityTooLarge {
				got413.Add(1)
			}
		case "/api/agents/heartbeat":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Write 3 normal '<'-heavy turns (together exceeding 6 KiB) + 1 single huge '<'-heavy turn (> 6 KiB alone).
	var sb strings.Builder
	sb.WriteString(`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n")
	for i := 0; i < 3; i++ {
		text := strings.Repeat("<", 600) // expands significantly under JSON escaping
		sb.WriteString(`{"type":"message","id":"m` + itoa(i) + `","timestamp":"2026-12-15T20:00:0` + itoa(i+1) + `Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"` + text + `"}]}}` + "\n")
	}
	hugeText := strings.Repeat("<", 3000) // single span alone exceeds 6 KiB once JSON-escaped
	sb.WriteString(`{"type":"message","id":"m_huge","timestamp":"2026-12-15T20:00:09Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"` + hugeText + `"}]}}` + "\n")
	if err := os.WriteFile(sessionPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir:     sessionsDir,
		Endpoint:        srv.URL,
		CursorFile:      cursorFile,
		BatchSize:       16,
		MaxRequestBytes: 12 << 10,
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	stats, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce should succeed via size splitting + HTTP 413 recovery, got err: %v", err)
	}
	if stats.SpansShipped != 4 {
		t.Fatalf("SpansShipped = %d, want 4", stats.SpansShipped)
	}
	if got413.Load() == 0 {
		t.Fatalf("expected test to exercise HTTP 413 recovery path, got 0 413 responses")
	}

	if err := otlpHandler.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	spans, err := ts.ListByTraceID(ctx, deriveTraceID(sessionID))
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 4 {
		t.Fatalf("expected all 4 spans stored in TraceStore without wedging cursor, got %d", len(spans))
	}
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func TestPiTailer_TailOneFileDistinguishesMissingVsStatError(t *testing.T) {
	t.Parallel()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: t.TempDir(),
		Endpoint:    "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}

	// 1. Missing file is skipped cleanly (nil error).
	missingPath := filepath.Join(t.TempDir(), "vanished.jsonl")
	if _, _, changed, err := tailer.tailOneFile(context.Background(), missingPath, piCursor{}); err != nil || changed {
		t.Fatalf("missing file expected (changed=false, err=nil), got changed=%v err=%v", changed, err)
	}

	// 2. Non-ENOENT stat error (ENOTDIR via regular file as parent path) returns an error.
	notDirFile := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(notDirFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(notDirFile, "child.jsonl")
	if _, _, _, err := tailer.tailOneFile(context.Background(), badPath, piCursor{}); err == nil {
		t.Fatalf("expected non-nil error for non-ENOENT os.Lstat failure on %s", badPath)
	}
}

func TestPiTailer_PreservesAcknowledgedPresenceWhenLaterBatchFails(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-7006-7000-8000-000000000006"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T20:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	// Turn 1: failed turn with tool "bash" (2 spans -> fills BatchSize=2).
	turn1 := `{"type":"message","id":"a1","timestamp":"2026-12-15T20:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"error","errorMessage":"turn1 fail","durationMs":100,"usage":{"input":100,"output":20},"content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"cmd":"false"}}]}}` + "\n"
	// Turn 2: working turn with tool "read" (2 spans -> fails HTTP 429 on Scan 1).
	turn2 := `{"type":"message","id":"a2","timestamp":"2026-12-15T20:00:05Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":500,"output":50},"content":[{"type":"toolCall","id":"c2","name":"read","arguments":{"path":"a.go"}}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(header+turn1+turn2), 0o644); err != nil {
		t.Fatal(err)
	}

	var postNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/traces" && postNum.Add(1) == 2 {
			http.Error(w, "rate limit", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
		BatchSize:   2,
	})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if _, err := tailer.ScanOnce(context.Background()); err == nil {
		t.Fatalf("expected ScanOnce to fail on batch 2 HTTP 429")
	}

	// Persisted acked cursor must preserve Turn 1's presence snapshot ONLY (not rejected Turn 2!).
	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cur, ok := cs.Get("2026-12-15_" + sessionID + ".jsonl")
	if !ok {
		t.Fatalf("expected persisted acked cursor")
	}
	if cur.Offset != int64(len(header)+len(turn1)) {
		t.Fatalf("acked Offset = %d, want %d", cur.Offset, len(header)+len(turn1))
	}
	if !cur.HeartbeatPending || cur.PendingStatus != "failed" || cur.PendingLastTool != "bash" {
		t.Fatalf("expected acknowledged Turn 1 presence snapshot (pending=true, failed/bash), got %+v", cur)
	}
	if cur.TokenInputTotal != 100 {
		t.Fatalf("acked TokenInputTotal = %d, want 100 (Turn 1 only, not rejected Turn 2)", cur.TokenInputTotal)
	}
}

func TestScanPiCompleteLines_BoundsReadToInitialStatSize(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "concurrent.jsonl")
	line1 := `{"type":"session","id":"s1"}` + "\n"
	line2 := `{"type":"message","id":"m1"}` + "\n"
	if err := os.WriteFile(p, []byte(line1), 0o644); err != nil {
		t.Fatal(err)
	}

	var seen []string
	res1, err := scanPiCompleteLines(p, FileCursor{}, "", false, DefaultTailerMaxLineBytes, nil, nil, func(_ piScannedLineMeta, line []byte) error {
		seen = append(seen, string(line))
		// Concurrently append line2 AFTER initial f.Stat()!
		f, aErr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
		if aErr != nil {
			return aErr
		}
		_, wErr := f.WriteString(line2)
		_ = f.Close()
		return wErr
	})
	if err != nil {
		t.Fatalf("scanPiCompleteLines(1): %v", err)
	}
	if res1.LinesRead != 1 || len(seen) != 1 || res1.Cursor.Offset != int64(len(line1)) {
		t.Fatalf("expected scan 1 bounded to initial Stat size (1 line), got res=%+v seen=%v", res1, seen)
	}

	// Scan 2 must pick up line2 cleanly with updated Stat metadata.
	res2, err := scanPiCompleteLines(p, res1.Cursor, res1.ContentSHA256, false, DefaultTailerMaxLineBytes, nil, nil, func(_ piScannedLineMeta, line []byte) error {
		seen = append(seen, string(line))
		return nil
	})
	if err != nil {
		t.Fatalf("scanPiCompleteLines(2): %v", err)
	}
	if res2.LinesRead != 1 || len(seen) != 2 || res2.Cursor.Offset != int64(len(line1)+len(line2)) {
		t.Fatalf("expected scan 2 to pick up line2, got res=%+v seen=%v", res2, seen)
	}
}

func TestReadRegularFileLimited_RejectsTruncatedGitConfig(t *testing.T) {
	t.Parallel()

	repoDir := filepath.Join(t.TempDir(), "oversized-gitconfig-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Place [remote "origin"] right across maxPiGitMetaFileBytes (512 KiB) so truncation
	// would chop "https://github.com/tree-db/treedb-repo-mcp.git" into a shortened slug.
	pad := strings.Repeat("# padding line to exceed maxPiGitMetaFileBytes cleanly\n", (maxPiGitMetaFileBytes/55)+1)
	cfg := pad[:maxPiGitMetaFileBytes-35] + "\n[remote \"origin\"]\n\turl = https://github.com/tree-db/treedb-repo-mcp.git\n"
	cfgPath := filepath.Join(repoDir, ".git", "config")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, ok := readRegularFileLimited(cfgPath, maxPiGitMetaFileBytes); ok {
		t.Fatalf("expected readRegularFileLimited to reject oversized file (> %d bytes)", maxPiGitMetaFileBytes)
	}
	if got := derivePiActiveRepo(repoDir); got != "oversized-gitconfig-repo" {
		t.Fatalf("derivePiActiveRepo on oversized .git/config = %q, want fallback basename oversized-gitconfig-repo (never truncated slug)", got)
	}
}

func TestPiTailer_DetectsInPlaceRewriteDuringBlockedOTLPPost(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionPath := filepath.Join(sessionsDir, "inflight.jsonl")

	sidA := "01a27b31-8001-7000-8000-000000000001"
	sidB := "01a27b31-8001-7000-8000-000000000002"
	contentA := `{"type":"session","version":3,"id":"` + sidA + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"session-AAA"}]}}` + "\n"
	contentB := `{"type":"session","version":3,"id":"` + sidB + `","timestamp":"2026-12-15T21:01:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T21:01:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":20,"output":6},"content":[{"type":"text","text":"session-BBB"}]}}` + "\n"
	if len(contentA) != len(contentB) {
		t.Fatalf("expected equal lengths: %d vs %d", len(contentA), len(contentB))
	}
	if err := os.WriteFile(sessionPath, []byte(contentA), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		rewrote  atomic.Bool
		mu       sync.Mutex
		traceIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil && len(req.ResourceSpans) > 0 {
				sp := req.ResourceSpans[0].ScopeSpans[0].Spans
				if len(sp) > 0 {
					mu.Lock()
					traceIDs = append(traceIDs, sp[0].TraceID)
					mu.Unlock()
				}
			}
			// Rewrite the file IN-PLACE (same inode, same size, different session header)
			// DURING the first OTLP POST before it returns!
			if rewrote.CompareAndSwap(false, true) {
				f, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_TRUNC, 0o644)
				if err != nil {
					t.Errorf("open for in-place rewrite: %v", err)
				} else {
					_, _ = f.WriteString(contentB)
					_ = f.Close()
				}
			}
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile})
	if err != nil {
		t.Fatalf("NewPiTailer: %v", err)
	}
	if stats1, err := tailer.ScanOnce(ctx); err != nil || stats1.SpansShipped != 1 {
		t.Fatalf("ScanOnce(1): stats=%+v err=%v", stats1, err)
	}

	// Next scan MUST detect that the file on disk (contentB) differs from the prefix
	// captured from actually-scanned contentA, rotate, and export session B!
	if stats2, err := tailer.ScanOnce(ctx); err != nil || stats2.SpansShipped != 1 {
		t.Fatalf("ScanOnce(2) failed to detect in-place rewrite during POST: stats=%+v err=%v", stats2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(traceIDs) != 2 || traceIDs[0] != deriveTraceID(sidA) || traceIDs[1] != deriveTraceID(sidB) {
		t.Fatalf("expected traces [%s, %s], got %v", deriveTraceID(sidA), deriveTraceID(sidB), traceIDs)
	}
}

func TestPiTailer_CheckpointsPartialSplitOnEOFAndMidScanBatchFailure(t *testing.T) {
	t.Parallel()

	// Case 1: 2 buffered single-span assistant turns flushed at EOF hit HTTP 413 ->
	// split sends Turn 1 (200) and Turn 2 (503). Next scan must send ONLY Turn 2.
	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-8002-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	turn1 := `{"type":"message","id":"t1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"turn1"}]}}` + "\n"
	turn2 := `{"type":"message","id":"t2","timestamp":"2026-12-15T21:00:04Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":20,"output":6},"content":[{"type":"text","text":"turn2"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(header+turn1+turn2), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failSecondSingle atomic.Bool
		singleCalls      atomic.Int32
		mu               sync.Mutex
		acceptedSpanIDs  []string
	)
	failSecondSingle.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad", 400)
				return
			}
			spans := req.ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) > 1 {
				http.Error(w, "too large", http.StatusRequestEntityTooLarge)
				return
			}
			n := singleCalls.Add(1)
			if failSecondSingle.Load() && n == 2 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			mu.Lock()
			acceptedSpanIDs = append(acceptedSpanIDs, spans[0].SpanID)
			mu.Unlock()
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 8})
	if err != nil {
		t.Fatalf("NewPiTailer(1): %v", err)
	}
	if _, err := tailer1.ScanOnce(ctx); err == nil {
		t.Fatalf("expected ScanOnce(1) error when split Turn 2 returned 503")
	}

	// Cursor must have advanced strictly past Turn 1!
	cs := newPiCursorStore(cursorFile)
	if err := cs.Load(); err != nil {
		t.Fatalf("Load(1): %v", err)
	}
	cur1, ok := cs.Get("2026-12-15_" + sessionID + ".jsonl")
	if !ok || cur1.Offset != int64(len(header)+len(turn1)) || cur1.PartialSpansSent != 0 {
		t.Fatalf("expected cursor advanced past Turn 1 (%d), got ok=%v cur=%+v", len(header)+len(turn1), ok, cur1)
	}

	// Retry: must ship ONLY Turn 2 (zero replay of Turn 1).
	failSecondSingle.Store(false)
	tailer2, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 8})
	if err != nil {
		t.Fatalf("NewPiTailer(2): %v", err)
	}
	stats2, err := tailer2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}
	if stats2.SpansShipped != 1 {
		t.Fatalf("ScanOnce(2) SpansShipped = %d, want 1 (only Turn 2)", stats2.SpansShipped)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(acceptedSpanIDs) != 2 || acceptedSpanIDs[0] == acceptedSpanIDs[1] {
		t.Fatalf("expected exactly 2 distinct accepted spans without replay, got %v", acceptedSpanIDs)
	}

	// Case 2: EOF multi-span flush where Turn 1 (1 span) + first span of Turn 2 (3 spans)
	// succeed via split and Turn 2's remaining 2 spans fail with 503 -> must checkpoint
	// PartialLineOffset = Turn 2 start, PartialSpansSent = 1, and retry ONLY remaining 2 spans!
	sessionsDir2 := t.TempDir()
	cursorFile2 := filepath.Join(t.TempDir(), "pi-cursors-2.json")
	sid2 := "01a27b31-8002-7000-8000-000000000002"
	path2 := filepath.Join(sessionsDir2, "2026-12-15_"+sid2+".jsonl")
	hdr2 := `{"type":"session","version":3,"id":"` + sid2 + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	t2Turn1 := `{"type":"message","id":"t1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"one"}]}}` + "\n"
	t2Turn2 := `{"type":"message","id":"t2","timestamp":"2026-12-15T21:00:04Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":20,"output":6},"content":[{"type":"toolCall","id":"c1","name":"read","arguments":{}},{"type":"toolCall","id":"c2","name":"grep","arguments":{}}]}}` + "\n"
	if err := os.WriteFile(path2, []byte(hdr2+t2Turn1+t2Turn2), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failRightHalf atomic.Bool
		twoSpanCalls  atomic.Int32
		mu2           sync.Mutex
		accepted2     []string
	)
	failRightHalf.Store(true)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad", 400)
				return
			}
			spans := req.ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) > 2 {
				http.Error(w, "too large", http.StatusRequestEntityTooLarge)
				return
			}
			if failRightHalf.Load() && twoSpanCalls.Add(1) == 2 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			mu2.Lock()
			for _, sp := range spans {
				accepted2 = append(accepted2, sp.SpanID)
			}
			mu2.Unlock()
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv2.Close()

	pt1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir2, Endpoint: srv2.URL, CursorFile: cursorFile2, BatchSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pt1.ScanOnce(ctx); err == nil {
		t.Fatalf("expected ScanOnce(1) error on right half of 4-span EOF split")
	}

	cs2 := newPiCursorStore(cursorFile2)
	if err := cs2.Load(); err != nil {
		t.Fatal(err)
	}
	c2, ok := cs2.Get("2026-12-15_" + sid2 + ".jsonl")
	wantTurn2Off := int64(len(hdr2) + len(t2Turn1))
	if !ok || c2.Offset != wantTurn2Off || c2.PartialLineOffset != wantTurn2Off || c2.PartialSpansSent != 1 || c2.PartialLineSHA256 == "" {
		t.Fatalf("unexpected mid-line EOF split checkpoint: ok=%v cur=%+v", ok, c2)
	}

	failRightHalf.Store(false)
	pt2, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir2, Endpoint: srv2.URL, CursorFile: cursorFile2, BatchSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := pt2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2) failed: %v", err)
	}
	if s2.SpansShipped != 2 {
		t.Fatalf("ScanOnce(2) SpansShipped = %d, want 2 (only Turn 2's remaining 2 tool spans)", s2.SpansShipped)
	}
	mu2.Lock()
	defer mu2.Unlock()
	if len(accepted2) != 4 {
		t.Fatalf("expected 4 unique accepted spans total, got %d: %v", len(accepted2), accepted2)
	}
	seenIDs := make(map[string]struct{}, 4)
	for _, id := range accepted2 {
		if _, dup := seenIDs[id]; dup {
			t.Fatalf("duplicate span ID %q replayed on EOF split retry: %v", id, accepted2)
		}
		seenIDs[id] = struct{}{}
	}
}

func TestPiTailer_PartialLineInPlaceReplacementBumpsGenerationAndResendsFromZero(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-8003-7000-8000-000000000003"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	buildTurn := func(tag string) string {
		var tcs []string
		for i := 0; i < 5; i++ {
			tcs = append(tcs, `{"type":"toolCall","id":"`+tag+itoa(i)+`","name":"read","arguments":{"k":"`+tag+`"}}`)
		}
		return `{"type":"message","id":"` + tag + `","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":10,"output":5},"content":[` + strings.Join(tcs, ",") + `]}}` + "\n"
	}

	header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	oldTurn := buildTurn("AAA")
	newTurn := buildTurn("BBB")
	if len(oldTurn) != len(newTurn) {
		t.Fatalf("expected equal turn lengths: %d vs %d", len(oldTurn), len(newTurn))
	}
	if err := os.WriteFile(sessionPath, []byte(header+oldTurn), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		postNum    atomic.Int32
		failAtPost atomic.Int32
		mu         sync.Mutex
		batches    [][]piOTLPJSONSpan
	)
	failAtPost.Store(2) // Accept chunk 1 (4 spans), fail chunk 2 (2 spans).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad", 400)
				return
			}
			spans := req.ResourceSpans[0].ScopeSpans[0].Spans
			if postNum.Add(1) == failAtPost.Load() {
				http.Error(w, "retry", http.StatusTooManyRequests)
				return
			}
			mu.Lock()
			batches = append(batches, spans)
			mu.Unlock()
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	t1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t1.ScanOnce(ctx); err == nil {
		t.Fatalf("expected ScanOnce(1) to fail on chunk 2")
	}

	// Replace ONLY the partially-checkpointed line in place (keeping header identical so prefix hash matches!).
	f, err := os.OpenFile(sessionPath, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(newTurn), int64(len(header))); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// Scan 2 must detect PartialLineSHA256 mismatch, bump generation, and ship ALL 6 replacement
	// spans from index 0 with fresh non-colliding span IDs!
	failAtPost.Store(0)
	t2, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	stats2, err := t2.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2): %v", err)
	}
	if stats2.SpansShipped != 6 {
		t.Fatalf("ScanOnce(2) SpansShipped = %d, want all 6 replacement spans starting from index 0", stats2.SpansShipped)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 3 {
		t.Fatalf("expected 3 accepted batches ([old 4], [new 4], [new 2]), got %d", len(batches))
	}
	oldIDs := make(map[string]struct{})
	for _, sp := range batches[0] {
		oldIDs[sp.SpanID] = struct{}{}
	}
	// First span of replacement must be the chat span (no ParentSpanID) and have a fresh ID.
	if batches[1][0].Name != "chat" || batches[1][0].ParentSpanID != "" {
		t.Fatalf("replacement did not start from span 0 (chat): %+v", batches[1][0])
	}
	for _, b := range batches[1:] {
		for _, sp := range b {
			if _, collided := oldIDs[sp.SpanID]; collided {
				t.Fatalf("replacement span ID %q collided with old partial chunk span ID", sp.SpanID)
			}
		}
	}
}

func TestPiTailer_DoesNotCarryPendingHeartbeatAcrossRotation(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionPath := filepath.Join(sessionsDir, "rotating.jsonl")

	sidA := "01a27b31-8004-7000-8000-000000000001"
	sidB := "01a27b31-8004-7000-8000-000000000002"
	sessionA := `{"type":"session","version":3,"id":"` + sidA + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"error","errorMessage":"A failed","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{}}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(sessionA), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failHB      atomic.Bool
		failTraceAt atomic.Int32
		traceCalls  atomic.Int32
	)
	failHB.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			if failTraceAt.Load() > 0 && traceCalls.Add(1) == failTraceAt.Load() {
				http.Error(w, "retry", http.StatusTooManyRequests)
				return
			}
		case "/api/agents/heartbeat":
			if failHB.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	t1, err := NewPiTailer(PiTailerOptions{SessionsDir: sessionsDir, Endpoint: srv.URL, CursorFile: cursorFile, BatchSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t1.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1 session A): %v", err)
	}

	// Confirm session A has HeartbeatPending=true, PendingStatus="failed", PendingLastTool="bash".
	cs1 := newPiCursorStore(cursorFile)
	if err := cs1.Load(); err != nil {
		t.Fatal(err)
	}
	cA, _ := cs1.Get("rotating.jsonl")
	if !cA.HeartbeatPending || cA.PendingStatus != "failed" || cA.PendingLastTool != "bash" {
		t.Fatalf("expected session A pending failed heartbeat, got %+v", cA)
	}

	// Rotate file to Session B with an oversized turn where chunk 1 succeeds and chunk 2 returns 429.
	var tcsB []string
	for i := 0; i < 5; i++ {
		tcsB = append(tcsB, `{"type":"toolCall","id":"b`+itoa(i)+`","name":"read","arguments":{}}`)
	}
	sessionB := `{"type":"session","version":3,"id":"` + sidB + `","timestamp":"2026-12-15T21:05:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"b1","timestamp":"2026-12-15T21:05:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":20,"output":6},"content":[` + strings.Join(tcsB, ",") + `]}}` + "\n"
	if err := os.WriteFile(sessionPath+".new", []byte(sessionB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(sessionPath+".new", sessionPath); err != nil {
		t.Fatal(err)
	}

	traceCalls.Store(0)
	failTraceAt.Store(2) // Chunk 1 (4 spans) accepted, chunk 2 (2 spans) fails.
	if _, err := t1.ScanOnce(ctx); err == nil {
		t.Fatalf("expected ScanOnce(2 session B) to fail on chunk 2")
	}

	// Persisted cursor for Session B MUST NOT carry Session A's pending failed heartbeat!
	cs2 := newPiCursorStore(cursorFile)
	if err := cs2.Load(); err != nil {
		t.Fatal(err)
	}
	cB, _ := cs2.Get("rotating.jsonl")
	if cB.SessionID != sidB {
		t.Fatalf("expected rotated SessionID %q, got %q", sidB, cB.SessionID)
	}
	if cB.HeartbeatPending || cB.PendingStatus != "" || cB.PendingLastTool != "" {
		t.Fatalf("session A's pending heartbeat leaked across rotation into session B: %+v", cB)
	}
}

func TestPiTailer_StrictlyEnforcesMaxRequestBytesOnSingleSpan(t *testing.T) {
	t.Parallel()

	// (a) Oversized 2 KiB tool name with MaxRequestBytes=1024 must shrink cleanly under 1024 bytes.
	t.Run("shrinks_oversized_tool_name_under_1024", func(t *testing.T) {
		sessionsDir := t.TempDir()
		cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
		sessionID := "01a27b31-8005-7000-8000-000000000001"
		sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

		longToolName := "tool_" + strings.Repeat("x", 2048)
		lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
			`{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"toolCall","id":"c1","name":"` + longToolName + `","arguments":{"a":"b"}}]}}` + "\n"
		if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}

		const hardLimit = 1024
		var (
			maxSeen atomic.Int64
			posts   atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path == "/v1/traces" {
				posts.Add(1)
				if int64(len(body)) > maxSeen.Load() {
					maxSeen.Store(int64(len(body)))
				}
				if len(body) > hardLimit {
					t.Errorf("OTLP POST body (%d bytes) exceeded hard MaxRequestBytes (%d)", len(body), hardLimit)
					http.Error(w, "too large", http.StatusRequestEntityTooLarge)
					return
				}
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		tailer, err := NewPiTailer(PiTailerOptions{
			SessionsDir:     sessionsDir,
			Endpoint:        srv.URL,
			CursorFile:      cursorFile,
			MaxRequestBytes: hardLimit,
		})
		if err != nil {
			t.Fatal(err)
		}
		stats, err := tailer.ScanOnce(context.Background())
		if err != nil {
			t.Fatalf("ScanOnce failed: %v", err)
		}
		if stats.SpansShipped != 2 || posts.Load() == 0 {
			t.Fatalf("expected 2 spans shipped within <= %d bytes, got stats=%+v posts=%d", hardLimit, stats, posts.Load())
		}
		if maxSeen.Load() > hardLimit {
			t.Fatalf("max OTLP POST body = %d > %d", maxSeen.Load(), hardLimit)
		}
	})

	// (b) MaxRequestBytes=64 (smaller than minimal valid OTLP envelope) must return a clear
	// size error with 0 HTTP requests sent.
	t.Run("rejects_impossible_64_byte_limit_without_sending", func(t *testing.T) {
		sessionsDir := t.TempDir()
		cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
		sessionID := "01a27b31-8005-7000-8000-000000000002"
		sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

		lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
			`{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"hi"}]}}` + "\n"
		if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}

		var tracePosts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if r.URL.Path == "/v1/traces" {
				tracePosts.Add(1)
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		tailer, err := NewPiTailer(PiTailerOptions{
			SessionsDir:     sessionsDir,
			Endpoint:        srv.URL,
			CursorFile:      cursorFile,
			MaxRequestBytes: 64,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = tailer.ScanOnce(context.Background())
		if err == nil || !strings.Contains(err.Error(), "exceeds MaxRequestBytes") {
			t.Fatalf("expected clear 'exceeds MaxRequestBytes' error, got: %v", err)
		}
		if tracePosts.Load() != 0 {
			t.Fatalf("expected 0 OTLP HTTP requests when minimal span exceeds MaxRequestBytes=64, got %d", tracePosts.Load())
		}
	})
}

func TestPiTailer_RejectsOTLPPartialSuccessAndHoldsCursor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		respBody string
		wantErr  bool
	}{
		{
			name:     "numeric_rejectedSpans_holds_cursor",
			respBody: `{"partialSuccess":{"rejectedSpans":1,"errorMessage":"queue full"}}`,
			wantErr:  true,
		},
		{
			name:     "string_rejectedSpans_holds_cursor",
			respBody: `{"partialSuccess":{"rejectedSpans":"2","errorMessage":"invalid span id"}}`,
			wantErr:  true,
		},
		{
			name:     "zero_rejectedSpans_succeeds",
			respBody: `{"partialSuccess":{"rejectedSpans":0}}`,
			wantErr:  false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sessionsDir := t.TempDir()
			cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
			sessionID := "01a27b31-9002-7000-8000-000000000001"
			sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")
			lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
				`{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"hello"}]}}` + "\n"
			if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
				t.Fatal(err)
			}

			var mode atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/traces" && mode.Load() == 0 {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.respBody))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			tailer, err := NewPiTailer(PiTailerOptions{
				SessionsDir: sessionsDir,
				Endpoint:    srv.URL,
				CursorFile:  cursorFile,
			})
			if err != nil {
				t.Fatal(err)
			}

			stats1, err := tailer.ScanOnce(context.Background())
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "partialSuccess") {
					t.Fatalf("expected partialSuccess error, got: %v", err)
				}
				if stats1.SpansShipped != 0 {
					t.Fatalf("expected 0 spans counted as shipped on partialSuccess rejection, got %d", stats1.SpansShipped)
				}
				// Cursor must NOT have advanced past the rejected turn.
				if cur, ok := tailer.cursors.Get("2026-12-15_" + sessionID + ".jsonl"); ok && cur.Offset > 0 {
					t.Fatalf("cursor advanced despite partialSuccess rejection: %+v", cur)
				}

				// Once server accepts cleanly, next scan ships the turn and advances cursor.
				mode.Store(1)
				stats2, err := tailer.ScanOnce(context.Background())
				if err != nil {
					t.Fatalf("ScanOnce(2) after recovery failed: %v", err)
				}
				if stats2.SpansShipped != 1 {
					t.Fatalf("expected 1 span shipped after recovery, got %d", stats2.SpansShipped)
				}
				if cur, ok := tailer.cursors.Get("2026-12-15_" + sessionID + ".jsonl"); !ok || cur.Offset != int64(len(lines)) {
					t.Fatalf("expected cursor at %d after recovery, got ok=%v cur=%+v", len(lines), ok, cur)
				}
			} else {
				if err != nil {
					t.Fatalf("expected success for %s, got: %v", tc.name, err)
				}
				if stats1.SpansShipped != 1 {
					t.Fatalf("expected 1 span shipped, got %d", stats1.SpansShipped)
				}
			}
		})
	}
}

func TestPiTailer_DetectsSameInodeRewriteBeyondFirst4096Bytes(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-9003-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	// Build a shared prefix strictly > 4096 bytes.
	sharedPrefix := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"u0","timestamp":"2026-12-15T21:00:01Z","message":{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("p", 4500) + `"}]}}` + "\n"
	if len(sharedPrefix) <= 4096 {
		t.Fatalf("test setup bug: sharedPrefix len=%d <= 4096", len(sharedPrefix))
	}

	turnV1 := `{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"ORIGINAL_TRAILING_TURN_AAAA"}]}}` + "\n"
	// Same exact byte length as turnV1!
	turnV2Equal := `{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"REWRITTEN_EQUAL_LENGTH_BBBB"}]}}` + "\n"
	if len(turnV1) != len(turnV2Equal) {
		t.Fatalf("test setup bug: turnV1 (%d) != turnV2Equal (%d)", len(turnV1), len(turnV2Equal))
	}
	// Strictly greater byte length than turnV2Equal!
	turnV3Greater := `{"type":"message","id":"a2","timestamp":"2026-12-15T21:00:05Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":120,"usage":{"input":15,"output":8},"content":[{"type":"text","text":"REWRITTEN_GREATER_LENGTH_CCCC_EXTRA_PAYLOAD"}]}}` + "\n"

	if err := os.WriteFile(sessionPath, []byte(sharedPrefix+turnV1), 0o644); err != nil {
		t.Fatal(err)
	}
	origStat, err := os.Stat(sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	origInode := statInode(origStat)

	var (
		mu          sync.Mutex
		completions []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/traces" {
			var req struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []struct {
							Attributes []struct {
								Key   string `json:"key"`
								Value struct {
									StringValue string `json:"stringValue"`
								} `json:"value"`
							} `json:"attributes"`
						} `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			if err := json.Unmarshal(body, &req); err == nil {
				mu.Lock()
				for _, rs := range req.ResourceSpans {
					for _, ss := range rs.ScopeSpans {
						for _, sp := range ss.Spans {
							for _, attr := range sp.Attributes {
								if attr.Key == "gen_ai.completion" {
									completions = append(completions, attr.Value.StringValue)
								}
							}
						}
					}
				}
				mu.Unlock()
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := tailer.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce(1): %v", err)
	}

	// Verify cursor persisted full acknowledged content SHA-256 digest (and no raw hash state).
	curKey := "2026-12-15_" + sessionID + ".jsonl"
	cur1, ok := tailer.cursors.Get(curKey)
	if !ok || len(cur1.ContentSHA256) != 64 {
		t.Fatalf("expected persisted 64-hex ContentSHA256, got ok=%v cur=%+v", ok, cur1)
	}

	// Case 1: Same-inode in-place rewrite preserving first >4096 bytes with EQUAL total size.
	rewriteInPlace := func(content string) {
		t.Helper()
		f, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(content); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(sessionPath)
		if err != nil {
			t.Fatal(err)
		}
		if origInode != 0 && statInode(st) != origInode {
			t.Fatalf("expected same inode after O_TRUNC rewrite: orig=%d now=%d", origInode, statInode(st))
		}
	}

	rewriteInPlace(sharedPrefix + turnV2Equal)
	stats2, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(2 equal-size rewrite): %v", err)
	}
	if stats2.SpansShipped != 1 {
		t.Fatalf("expected 1 replacement span shipped on equal-size tail rewrite, got %d", stats2.SpansShipped)
	}

	// Case 2: Same-inode in-place rewrite preserving first >4096 bytes with GREATER total size.
	rewriteInPlace(sharedPrefix + turnV3Greater)
	stats3, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(3 greater-size rewrite): %v", err)
	}
	if stats3.SpansShipped != 1 {
		t.Fatalf("expected 1 replacement span shipped on greater-size tail rewrite, got %d", stats3.SpansShipped)
	}

	mu.Lock()
	got := append([]string(nil), completions...)
	mu.Unlock()
	want := []string{
		"ORIGINAL_TRAILING_TURN_AAAA",
		"REWRITTEN_EQUAL_LENGTH_BBBB",
		"REWRITTEN_GREATER_LENGTH_CCCC_EXTRA_PAYLOAD",
	}
	if len(got) != len(want) {
		t.Fatalf("completions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("completions[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestPiTailer_AbortedStopReasonReportsFailedPresence(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-9004-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	now := time.Now().UTC()
	ts0 := now.Add(-2 * time.Second).Format(time.RFC3339)
	ts1 := now.Add(-1 * time.Second).Format(time.RFC3339)

	// Assistant turn with stopReason="aborted" and NO errorMessage.
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"` + ts0 + `","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"a1","timestamp":"` + ts1 + `","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"aborted","durationMs":150,"usage":{"input":40,"output":12},"content":[{"type":"text","text":"Partial before abort"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		gotHB          map[string]any
		gotSpanStatus  int
		gotSpanMessage string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			var req struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []struct {
							Status struct {
								Code    int    `json:"code"`
								Message string `json:"message"`
							} `json:"status"`
						} `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			if err := json.Unmarshal(body, &req); err == nil {
				mu.Lock()
				for _, rs := range req.ResourceSpans {
					for _, ss := range rs.ScopeSpans {
						for _, sp := range ss.Spans {
							gotSpanStatus = sp.Status.Code
							gotSpanMessage = sp.Status.Message
						}
					}
				}
				mu.Unlock()
			}
		case "/api/agents/heartbeat":
			var m map[string]any
			if err := json.Unmarshal(body, &m); err == nil {
				mu.Lock()
				gotHB = m
				mu.Unlock()
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tailer.ScanOnce(context.Background()); err != nil {
		t.Fatalf("ScanOnce failed: %v", err)
	}

	mu.Lock()
	hb := gotHB
	spanCode := gotSpanStatus
	spanMsg := gotSpanMessage
	mu.Unlock()

	if spanCode != 2 || spanMsg != "aborted" {
		t.Fatalf("expected error span status (code=2, msg='aborted'), got code=%d msg=%q", spanCode, spanMsg)
	}
	if hb == nil {
		t.Fatalf("expected presence heartbeat for recent aborted turn")
	}
	if hb["status"] != "failed" {
		t.Fatalf("presence heartbeat status = %v, want 'failed' for stopReason='aborted'", hb["status"])
	}
}

func TestPiTailer_DetectsSameInodeMiddleRewrite(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-9101-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	// Build a > 16 KiB transcript with identical leading > 8 KiB and trailing > 8 KiB
	// regions so any fixed prefix+tail window hash would miss a rewrite in the middle.
	head := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"u_head","timestamp":"2026-12-15T21:00:01Z","message":{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("H", 9000) + `"}]}}` + "\n"
	midV1 := `{"type":"message","id":"a_mid","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"MIDDLE_ORIGINAL_AAAA"}]}}` + "\n"
	midV2 := `{"type":"message","id":"a_mid","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"MIDDLE_REWRITTEN_BBB"}]}}` + "\n"
	if len(midV1) != len(midV2) {
		t.Fatalf("test setup bug: midV1 (%d) != midV2 (%d)", len(midV1), len(midV2))
	}
	tail := `{"type":"message","id":"u_tail","timestamp":"2026-12-15T21:00:03Z","message":{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("T", 9000) + `"}]}}` + "\n" +
		`{"type":"message","id":"a_tail","timestamp":"2026-12-15T21:00:04Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":12,"output":6},"content":[{"type":"text","text":"TAIL_STABLE"}]}}` + "\n"
	contentV1 := head + midV1 + tail
	contentV2 := head + midV2 + tail
	if len(contentV1) <= 16<<10 || len(contentV1) != len(contentV2) {
		t.Fatalf("test setup bug: len(V1)=%d len(V2)=%d", len(contentV1), len(contentV2))
	}

	if err := os.WriteFile(sessionPath, []byte(contentV1), 0o644); err != nil {
		t.Fatal(err)
	}
	// Back-date mtime well outside piRacyMtimeGuardWindow so fast-path vs mtime-change
	// behavior is exercised cleanly.
	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(sessionPath, t0, t0); err != nil {
		t.Fatal(err)
	}
	st0, err := os.Stat(sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	origInode := statInode(st0)

	var (
		mu          sync.Mutex
		completions []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/traces" {
			var req struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []struct {
							Attributes []struct {
								Key   string `json:"key"`
								Value struct {
									StringValue string `json:"stringValue"`
								} `json:"value"`
							} `json:"attributes"`
						} `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			if err := json.Unmarshal(body, &req); err == nil {
				mu.Lock()
				for _, rs := range req.ResourceSpans {
					for _, ss := range rs.ScopeSpans {
						for _, sp := range ss.Spans {
							for _, attr := range sp.Attributes {
								if attr.Key == "gen_ai.completion" {
									completions = append(completions, attr.Value.StringValue)
								}
							}
						}
					}
				}
				mu.Unlock()
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	stats1, err := tailer.ScanOnce(ctx)
	if err != nil || stats1.SpansShipped != 2 {
		t.Fatalf("ScanOnce(1): stats=%+v err=%v", stats1, err)
	}

	// Unchanged scan (same size + same old mtime) takes fast path with 0 spans.
	statsNoop, err := tailer.ScanOnce(ctx)
	if err != nil || statsNoop.SpansShipped != 0 {
		t.Fatalf("ScanOnce(noop): stats=%+v err=%v", statsNoop, err)
	}

	// Same-inode in-place rewrite replacing ONLY the middle turn with equal byte length
	// and a new mtime (still outside racy window to prove mtime change triggers verification!).
	f, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(contentV2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(30 * time.Second)
	if err := os.Chtimes(sessionPath, t1, t1); err != nil {
		t.Fatal(err)
	}
	st1, err := os.Stat(sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	if origInode != 0 && statInode(st1) != origInode {
		t.Fatalf("expected same inode after O_TRUNC middle rewrite: orig=%d now=%d", origInode, statInode(st1))
	}

	stats2, err := tailer.ScanOnce(ctx)
	if err != nil || stats2.SpansShipped != 2 {
		t.Fatalf("ScanOnce(2 middle rewrite): expected 2 re-exported spans, got stats=%+v err=%v", stats2, err)
	}

	mu.Lock()
	got := append([]string(nil), completions...)
	mu.Unlock()
	foundMiddleReplacement := false
	for _, c := range got {
		if c == "MIDDLE_REWRITTEN_BBB" {
			foundMiddleReplacement = true
		}
	}
	if !foundMiddleReplacement {
		t.Fatalf("expected MIDDLE_REWRITTEN_BBB in exported completions, got %v", got)
	}
}

func TestPiTailer_PreservesPartialCheckpointAcrossUnterminatedReplacementLine(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-9102-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
	// 3 spans total (1 chat + 2 toolCall) with BatchSize=2: chunk 1 (2 spans) succeeds, chunk 2 (1 span) fails with 429.
	lineV1 := `{"type":"message","id":"a1","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"orig-turn"},{"type":"toolCall","id":"tc1","name":"read","arguments":{}},{"type":"toolCall","id":"tc2","name":"grep","arguments":{}}]}}` + "\n"
	lineV2 := `{"type":"message","id":"a2","timestamp":"2026-12-15T21:00:03Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"toolUse","durationMs":120,"usage":{"input":20,"output":8},"content":[{"type":"text","text":"repl-turn"},{"type":"toolCall","id":"rc1","name":"edit","arguments":{}},{"type":"toolCall","id":"rc2","name":"bash","arguments":{}}]}}` + "\n"

	if err := os.WriteFile(sessionPath, []byte(header+lineV1), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		failAtCall atomic.Int32
		calls      atomic.Int32
		mu         sync.Mutex
		spanIDsV1  []string
		spanIDsV2  []string
		phase      atomic.Int32
	)
	failAtCall.Store(2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			var req piOTLPJSONExportRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad", 400)
				return
			}
			n := calls.Add(1)
			if failAtCall.Load() > 0 && n == failAtCall.Load() {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			mu.Lock()
			for _, sp := range req.ResourceSpans[0].ScopeSpans[0].Spans {
				if phase.Load() == 0 {
					spanIDsV1 = append(spanIDsV1, sp.SpanID)
				} else {
					spanIDsV2 = append(spanIDsV2, sp.SpanID)
				}
			}
			mu.Unlock()
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
		BatchSize:   2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Scan 1: chunk 1 (2 spans) succeeds, chunk 2 fails -> partial checkpoint at len(header).
	if _, err := tailer.ScanOnce(ctx); err == nil {
		t.Fatalf("expected ScanOnce(1) to fail on chunk 2")
	}
	curKey := "2026-12-15_" + sessionID + ".jsonl"
	c1, ok := tailer.cursors.Get(curKey)
	if !ok || c1.Offset != int64(len(header)) || c1.PartialLineOffset != int64(len(header)) || c1.PartialSpansSent != 2 || c1.PartialLineSHA256 == "" {
		t.Fatalf("expected partial checkpoint after ScanOnce(1), got ok=%v cur=%+v", ok, c1)
	}
	genBefore := c1.Generation

	// Rewrite file keeping [0, len(header)) identical, followed by an UNTERMINATED prefix of lineV2.
	unterminatedV2 := lineV2[:len(lineV2)/2]
	f, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(header + unterminatedV2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Scan 2: succeeds cleanly with 0 lines consumed; MUST preserve partial checkpoint!
	failAtCall.Store(0)
	phase.Store(1)
	if stats2, err := tailer.ScanOnce(ctx); err != nil || stats2.LinesRead != 0 || stats2.SpansShipped != 0 {
		t.Fatalf("ScanOnce(2 unterminated): stats=%+v err=%v", stats2, err)
	}
	c2, ok := tailer.cursors.Get(curKey)
	if !ok || c2.PartialLineOffset != c1.PartialLineOffset || c2.PartialLineSHA256 != c1.PartialLineSHA256 || c2.PartialSpansSent != c1.PartialSpansSent {
		t.Fatalf("ScanOnce(2) prematurely cleared partial checkpoint: before=%+v after=%+v", c1, c2)
	}

	// Now finish writing lineV2 with its terminating newline.
	f2, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.WriteString(lineV2[len(lineV2)/2:]); err != nil {
		_ = f2.Close()
		t.Fatal(err)
	}
	if err := f2.Close(); err != nil {
		t.Fatal(err)
	}

	// Scan 3: MUST detect PartialLineSHA256 mismatch, bump Generation, ship ALL 3 replacement
	// spans from index 0 with fresh distinct span IDs, and then clear partial checkpoint.
	stats3, err := tailer.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce(3 completed replacement): %v", err)
	}
	if stats3.SpansShipped != 3 {
		t.Fatalf("expected all 3 replacement spans shipped from index 0, got %d", stats3.SpansShipped)
	}
	c3, ok := tailer.cursors.Get(curKey)
	if !ok || c3.Generation <= genBefore || c3.PartialSpansSent != 0 || c3.PartialLineSHA256 != "" {
		t.Fatalf("expected generation bump (>%d) and cleared partial checkpoint after ScanOnce(3), got ok=%v cur=%+v", genBefore, ok, c3)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(spanIDsV1) != 2 || len(spanIDsV2) != 3 {
		t.Fatalf("unexpected span counts: v1=%v v2=%v", spanIDsV1, spanIDsV2)
	}
	v1Set := make(map[string]bool, len(spanIDsV1))
	for _, id := range spanIDsV1 {
		v1Set[id] = true
	}
	for _, id := range spanIDsV2 {
		if v1Set[id] {
			t.Fatalf("replacement span ID %q collided with prior partial checkpoint span IDs %v", id, spanIDsV1)
		}
	}
}

func TestPiTailer_InvalidatesPendingUserPromptOnOversizedLineDiscard(t *testing.T) {
	t.Parallel()

	// With MaxLineBytes=512, bufio.NewReaderSize uses bufSize=512:
	// - Path A (bufio.ErrBufferFull): oversized line > 1024 bytes triggers the ErrBufferFull discard loop.
	// - Path B (final newline fragment > maxLineBytes): oversized line in (512, 1024] bytes triggers the totalLen > maxLineBytes path.
	cases := []struct {
		name           string
		padLen         int
		splitAcrossRun bool
	}{
		{name: "pathA_errBufferFull_same_scan", padLen: 1200, splitAcrossRun: false},
		{name: "pathB_finalFragment_same_scan", padLen: 600, splitAcrossRun: false},
		{name: "pathA_errBufferFull_split_scans", padLen: 1200, splitAcrossRun: true},
		{name: "pathB_finalFragment_split_scans", padLen: 600, splitAcrossRun: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sessionsDir := t.TempDir()
			cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
			sessionID := "01a27b31-9103-7000-8000-000000000001"
			sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

			header := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n"
			userLine := `{"type":"message","id":"u1","timestamp":"2026-12-15T21:00:01Z","message":{"role":"user","content":[{"type":"text","text":"STALE_USER_PROMPT_MUST_NOT_LEAK"}]}}` + "\n"
			oversizedAssistant := `{"type":"message","id":"a_big","timestamp":"2026-12-15T21:00:02Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":10,"output":5},"content":[{"type":"text","text":"` + strings.Repeat("Z", tc.padLen) + `"}]}}` + "\n"
			nextAssistant := `{"type":"message","id":"a_next","timestamp":"2026-12-15T21:00:05Z","message":{"role":"assistant","model":"gpt-5.6-sol","stopReason":"stop","durationMs":100,"usage":{"input":15,"output":6},"content":[{"type":"text","text":"SUBSEQUENT_ASSISTANT_REPLY"}]}}` + "\n"

			var (
				mu         sync.Mutex
				gotPrompts []string
				gotReplies []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.URL.Path == "/v1/traces" {
					var req struct {
						ResourceSpans []struct {
							ScopeSpans []struct {
								Spans []struct {
									Attributes []struct {
										Key   string `json:"key"`
										Value struct {
											StringValue string `json:"stringValue"`
										} `json:"value"`
									} `json:"attributes"`
								} `json:"spans"`
							} `json:"scopeSpans"`
						} `json:"resourceSpans"`
					}
					if err := json.Unmarshal(body, &req); err == nil {
						mu.Lock()
						for _, rs := range req.ResourceSpans {
							for _, ss := range rs.ScopeSpans {
								for _, sp := range ss.Spans {
									var p, c string
									for _, attr := range sp.Attributes {
										switch attr.Key {
										case "gen_ai.prompt":
											p = attr.Value.StringValue
										case "gen_ai.completion":
											c = attr.Value.StringValue
										}
									}
									gotPrompts = append(gotPrompts, p)
									gotReplies = append(gotReplies, c)
								}
							}
						}
						mu.Unlock()
					}
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			tailer, err := NewPiTailer(PiTailerOptions{
				SessionsDir:  sessionsDir,
				Endpoint:     srv.URL,
				CursorFile:   cursorFile,
				MaxLineBytes: 512,
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			if tc.splitAcrossRun {
				// Scan 1: header + user prompt persisted into cursor.PendingUserPrompt.
				if err := os.WriteFile(sessionPath, []byte(header+userLine), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := tailer.ScanOnce(ctx); err != nil {
					t.Fatalf("ScanOnce(1 user): %v", err)
				}
				curKey := "2026-12-15_" + sessionID + ".jsonl"
				if c, ok := tailer.cursors.Get(curKey); !ok || c.PendingUserPrompt == "" {
					t.Fatalf("expected persisted PendingUserPrompt after ScanOnce(1), got ok=%v cur=%+v", ok, c)
				}
				// Scan 2: append oversized assistant line -> must discard line AND clear PendingUserPrompt.
				f, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_APPEND, 0o644)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString(oversizedAssistant); err != nil {
					_ = f.Close()
					t.Fatal(err)
				}
				_ = f.Close()
				if _, err := tailer.ScanOnce(ctx); err != nil {
					t.Fatalf("ScanOnce(2 oversized): %v", err)
				}
				if c, ok := tailer.cursors.Get(curKey); !ok || c.PendingUserPrompt != "" {
					t.Fatalf("expected PendingUserPrompt cleared after oversized discard, got ok=%v cur=%+v", ok, c)
				}
				// Scan 3: append subsequent assistant line -> must have empty gen_ai.prompt.
				f2, err := os.OpenFile(sessionPath, os.O_WRONLY|os.O_APPEND, 0o644)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f2.WriteString(nextAssistant); err != nil {
					_ = f2.Close()
					t.Fatal(err)
				}
				_ = f2.Close()
				if _, err := tailer.ScanOnce(ctx); err != nil {
					t.Fatalf("ScanOnce(3 next assistant): %v", err)
				}
			} else {
				if err := os.WriteFile(sessionPath, []byte(header+userLine+oversizedAssistant+nextAssistant), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := tailer.ScanOnce(ctx); err != nil {
					t.Fatalf("ScanOnce: %v", err)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(gotReplies) != 1 || gotReplies[0] != "SUBSEQUENT_ASSISTANT_REPLY" {
				t.Fatalf("expected 1 subsequent assistant span, got replies=%v", gotReplies)
			}
			if gotPrompts[0] != "" {
				t.Fatalf("stale user prompt leaked across discarded oversized line: gen_ai.prompt=%q", gotPrompts[0])
			}
		})
	}
}

func TestPiTailer_CursorFileDoesNotLeakRawSHA256StateOrTrailingSecret(t *testing.T) {
	t.Parallel()

	sessionsDir := t.TempDir()
	cursorFile := filepath.Join(t.TempDir(), "pi-cursors.json")
	sessionID := "01a27b31-9201-7000-8000-000000000001"
	sessionPath := filepath.Join(sessionsDir, "2026-12-15_"+sessionID+".jsonl")

	// Place a secret token right at the very end of the scanned file (inside the final
	// incomplete 64-byte SHA-256 block where MarshalBinary would otherwise copy raw input bytes).
	const secretToken = "ghp_9x8y7z6w5v4u3t2s1r0q9p8o7n6m5l4k3j2i"
	lines := `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-12-15T21:00:00Z","cwd":"/Users/alice/dev/tree-db/treedb"}` + "\n" +
		`{"type":"message","id":"u1","timestamp":"2026-12-15T21:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Use token ` + secretToken + `"}]}}` + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tailer, err := NewPiTailer(PiTailerOptions{
		SessionsDir: sessionsDir,
		Endpoint:    srv.URL,
		CursorFile:  cursorFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tailer.ScanOnce(context.Background()); err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}

	rawCursor, err := os.ReadFile(cursorFile)
	if err != nil {
		t.Fatalf("read cursor file: %v", err)
	}
	cursorText := string(rawCursor)
	if strings.Contains(cursorText, "content_sha256_state") {
		t.Fatalf("cursor file must not persist raw SHA-256 internal state: %s", cursorText)
	}
	if strings.Contains(cursorText, secretToken) {
		t.Fatalf("cursor file leaked raw secret token from trailing scanned line: %s", cursorText)
	}
	if !strings.Contains(cursorText, `"content_sha256"`) {
		t.Fatalf("expected content_sha256 digest persisted in cursor file: %s", cursorText)
	}
}

func TestParsePiCostObject(t *testing.T) {
	for raw, want := range map[string]struct {
		cost float64
		has  bool
	}{
		`{"total":0,"input":0.02}`:    {0, true},
		`{"total":0.03,"input":-1}`:   {0.03, true},
		`{"total":-1,"input":0.02}`:   {0.02, true},
		`{"input":0.25,"output":0.5}`: {0.75, true},
		`{"total":-1,"input":-1}`:     {0, false},
		`{"input":0.02,"output":-1}`:  {0, false},
		`{"currency":"USD"}`:          {0, false},
	} {
		if cost, has, err := parsePiCostObject([]byte(raw)); cost != want.cost || has != want.has || err != nil {
			t.Errorf("%s: got %v %v %v, want %+v", raw, cost, has, err, want)
		}
	}
}
