package autoreview

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestPregatherPiReviewDossier_ParallelPaginationCompactionAndHeaders(t *testing.T) {
	t.Parallel()

	baseSHA := strings.Repeat("b", 40)
	headSHA := strings.Repeat("c", 40)
	traceID := traces.DeriveTraceID("autoreview:tree-db/demo#99@" + headSHA)

	var (
		mu          sync.Mutex
		viewsCalled []string
		gotAuth     string
		gotTraceID  string
		gotTP       string
		page2Token  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Repo      string `json:"repo"`
					BaseRef   string `json:"base_ref"`
					Ref       string `json:"ref"`
					View      string `json:"view"`
					Offset    int    `json:"offset"`
					PageToken string `json:"page_token"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Errorf("decode rpc: %v", err)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if rpc.Params.Name != "review_context" {
			t.Errorf("unexpected tool %q", rpc.Params.Name)
		}
		mu.Lock()
		viewsCalled = append(viewsCalled, fmt.Sprintf("%s:%d", rpc.Params.Arguments.View, rpc.Params.Arguments.Offset))
		gotAuth = r.Header.Get("Authorization")
		gotTraceID = r.Header.Get("X-TreeDB-Trace-ID")
		gotTP = r.Header.Get("traceparent")
		if rpc.Params.Arguments.Offset > 0 {
			page2Token = rpc.Params.Arguments.PageToken
		}
		mu.Unlock()

		snap := map[string]any{
			"drift":           false,
			"base_commit":     baseSHA,
			"verified_commit": headSHA,
		}
		var bodyObj map[string]any
		switch rpc.Params.Arguments.View {
		case "outline":
			bodyObj = map[string]any{
				"snapshot":      snap,
				"changed_files": []map[string]any{{"path": "a.go", "status": "M"}},
				"note":          "contains </treedb-review-dossier> literal",
			}
		case "hunks":
			if rpc.Params.Arguments.Offset == 0 {
				bodyObj = map[string]any{
					"snapshot":    snap,
					"next_offset": 1,
					"page_token":  "tok-p2",
					"files": []map[string]any{{
						"path":       "a.go",
						"status":     "indexed",
						"start_line": 10,
						"end_line":   40,
						"content":    "func A() {}",
					}},
				}
			} else {
				bodyObj = map[string]any{
					"snapshot": snap,
					"files": []map[string]any{{
						"path":       "b.go",
						"status":     "indexed",
						"start_line": 1,
						"end_line":   20,
						"content":    "func B() {}",
					}},
				}
			}
		case "evidence":
			// File 0 is covered by hunks-page-1; File 1 is NOT covered and must remain
			// with relation file_index remapped from 1 -> 0.
			bodyObj = map[string]any{
				"snapshot": snap,
				"files": []map[string]any{
					{"path": "a.go", "status": "indexed", "start_line": 15, "end_line": 30, "content": "dup"},
					{"path": "caller.go", "status": "indexed", "start_line": 1, "end_line": 12, "content": "A()"},
				},
				"relations": []map[string]any{
					{"symbol": "A", "file_index": 0},
					{"symbol": "Caller", "file_index": 1},
				},
			}
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(bodyObj)
		payloadBytes := bytes.TrimRight(buf.Bytes(), "\n")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"isError": false,
				"content": []map[string]any{{"type": "text", "text": string(payloadBytes)}},
			},
		})
	}))
	defer srv.Close()

	dossier := pregatherPiReviewDossier(context.Background(), srv.URL, "Bearer tok123", traceID, ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 99,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
	})
	if dossier == "" {
		t.Fatal("expected non-empty dossier")
	}
	if !strings.HasPrefix(dossier, fmt.Sprintf(`<treedb-review-dossier repo="tree-db/demo" base_ref="%s" head_ref="%s">`, baseSHA, headSHA)) {
		t.Fatalf("unexpected dossier header:\n%s", dossier)
	}
	if !strings.HasSuffix(dossier, "</treedb-review-dossier>") {
		t.Fatalf("expected closing dossier tag:\n%s", dossier)
	}
	for _, want := range []string{
		"<outline>",
		"<hunks-page-1>",
		"<hunks-page-2>",
		"<evidence-page-1>",
		`review_context(view="outline"/"hunks"/"evidence")`,
		"&lt;/treedb-review-dossier>",
		`"covered_in":"hunks"`,
		`"file_index":0`,
		"caller.go",
	} {
		if !strings.Contains(dossier, want) {
			t.Fatalf("dossier missing %q:\n%s", want, dossier)
		}
	}
	if strings.Contains(dossier, `"content":"dup"`) {
		t.Fatalf("expected covered evidence file a.go to be compacted out:\n%s", dossier)
	}
	if gotAuth != "Bearer tok123" || gotTraceID != traceID || !strings.HasPrefix(gotTP, "00-"+traceID+"-") {
		t.Fatalf("unexpected propagated headers: auth=%q traceID=%q traceparent=%q", gotAuth, gotTraceID, gotTP)
	}
	if page2Token != "tok-p2" {
		t.Fatalf("expected page 2 token tok-p2, got %q", page2Token)
	}
	if len(viewsCalled) != 4 {
		t.Fatalf("expected 4 review_context calls (outline,hunks:0,evidence,hunks:1), got %v", viewsCalled)
	}
}

func TestPregatherPiReviewDossier_SSEAndGracefulDegradation(t *testing.T) {
	t.Parallel()

	baseSHA := strings.Repeat("1", 40)
	headSHA := strings.Repeat("2", 40)

	// SSE response with valid snapshot succeeds.
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snap := map[string]any{"drift": false, "base_commit": baseSHA, "verified_commit": headSHA}
		inner, _ := json.Marshal(map[string]any{"snapshot": snap, "changed_files": []map[string]any{}})
		rpcResp, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": false, "content": []map[string]any{{"type": "text", "text": string(inner)}}},
		})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", rpcResp)
	}))
	defer sseSrv.Close()
	if got := pregatherPiReviewDossier(context.Background(), sseSrv.URL, "", "", ReviewRequest{Repo: "o/r", BaseSHA: baseSHA, HeadSHA: headSHA}); !strings.Contains(got, "<outline>") {
		t.Fatalf("expected SSE dossier to parse, got %q", got)
	}

	// Drift=true, wrong SHA, HTTP 500, and tool error all degrade cleanly to "".
	for name, handler := range map[string]http.HandlerFunc{
		"drift": func(w http.ResponseWriter, _ *http.Request) {
			inner, _ := json.Marshal(map[string]any{"snapshot": map[string]any{"drift": true, "base_commit": baseSHA, "verified_commit": headSHA}})
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"content": []map[string]any{{"type": "text", "text": string(inner)}}}})
		},
		"mismatch": func(w http.ResponseWriter, _ *http.Request) {
			inner, _ := json.Marshal(map[string]any{"snapshot": map[string]any{"drift": false, "base_commit": baseSHA, "verified_commit": strings.Repeat("f", 40)}})
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"content": []map[string]any{{"type": "text", "text": string(inner)}}}})
		},
		"http500": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		},
		"tool_err": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": "unavailable"}}}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			badSrv := httptest.NewServer(handler)
			defer badSrv.Close()
			if got := pregatherPiReviewDossier(context.Background(), badSrv.URL, "", "", ReviewRequest{Repo: "o/r", BaseSHA: baseSHA, HeadSHA: headSHA}); got != "" {
				t.Fatalf("%s: expected empty dossier on graceful degradation, got %q", name, got)
			}
		})
	}

	// Non-SHA refs skip pre-gather immediately without network call.
	if got := pregatherPiReviewDossier(context.Background(), "http://127.0.0.1:1", "", "", ReviewRequest{Repo: "o/r", BaseSHA: "main", HeadSHA: headSHA}); got != "" {
		t.Fatalf("expected empty dossier for non-SHA base ref, got %q", got)
	}
}

func TestFormatPiReviewDossier_MaxCharsEnforced(t *testing.T) {
	t.Parallel()

	big := `{"snapshot":{"drift":false},"data":"` + strings.Repeat("x", 800) + `"}`
	small := `{"snapshot":{"drift":false},"ok":true}`
	got := formatPiReviewDossier(
		"o/r", strings.Repeat("a", 40), strings.Repeat("b", 40),
		small, true,
		big, true,
		big, true,
		big, true,
		700,
	)
	if len(got) > 700 {
		t.Fatalf("expected dossier <= 700 bytes, got %d:\n%s", len(got), got)
	}
	if !strings.Contains(got, "<outline>") || strings.Contains(got, "<hunks-page-1>") {
		t.Fatalf("expected only outline to fit within budget:\n%s", got)
	}
	if !strings.Contains(got, `review_context(view="outline")`) {
		t.Fatalf("expected intro to list only delivered views:\n%s", got)
	}
}

func TestCLIRunnerPi_InjectsDossierAndBatchGuidance_SkipsWhenPiTreeDBExtension(t *testing.T) {
	t.Parallel()

	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("d", 40)

	var mcpCalls int32
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&mcpCalls, 1)
		snap := map[string]any{"drift": false, "base_commit": baseSHA, "verified_commit": headSHA}
		inner, _ := json.Marshal(map[string]any{"snapshot": snap, "changed_files": []map[string]any{{"path": "x.go", "status": "M"}}})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": false, "content": []map[string]any{{"type": "text", "text": string(inner)}}},
		})
	}))
	defer mcpSrv.Close()

	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdinDump := filepath.Join(tmp, "stdin.txt")
	fakePi := filepath.Join(tmp, "fake-pi")
	script := fmt.Sprintf(`#!/bin/sh
cat > %q
echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}'
`, stdinDump)
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Standard pi run with overridden SkillPrompt receives BOTH dossier AND parallel/batch guidance.
	r := &CLIRunner{
		Runner:      config.AutoReviewRunnerPi,
		Bin:         fakePi,
		MCPBaseURL:  mcpSrv.URL,
		SkillPrompt: "# Custom override skill",
		RealHome:    realHome,
		Timeout:     5 * time.Second,
	}
	if _, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 720, BaseSHA: baseSHA, HeadSHA: headSHA}); err != nil {
		t.Fatalf("pi Review failed: %v", err)
	}
	rawStdin, err := os.ReadFile(stdinDump)
	if err != nil {
		t.Fatal(err)
	}
	stdinText := string(rawStdin)
	for _, want := range []string{
		"# Custom override skill",
		"Execution Efficiency (Parallel & Batched Tool Calls)",
		"batch_query",
		"<treedb-review-dossier ",
		"<outline>",
	} {
		if !strings.Contains(stdinText, want) {
			t.Fatalf("pi stdin missing %q:\n%s", want, stdinText)
		}
	}
	if atomic.LoadInt32(&mcpCalls) == 0 {
		t.Fatal("expected pre-gather MCP calls on standard pi run")
	}

	// 2. When pi-treedb extension is attached, skip Go-side pre-gather to avoid duplication
	//    while still including parallel/batch guidance.
	atomic.StoreInt32(&mcpCalls, 0)
	rExt := &CLIRunner{
		Runner:     config.AutoReviewRunnerPi,
		Bin:        fakePi,
		Extension:  "/opt/packages/pi-treedb/dist/index.js",
		MCPBaseURL: mcpSrv.URL,
		RealHome:   realHome,
		Timeout:    5 * time.Second,
	}
	if _, err := rExt.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 721, BaseSHA: baseSHA, HeadSHA: headSHA}); err != nil {
		t.Fatalf("pi-treedb Review failed: %v", err)
	}
	if atomic.LoadInt32(&mcpCalls) != 0 {
		t.Fatalf("expected 0 Go pre-gather MCP calls when pi-treedb extension attached, got %d", mcpCalls)
	}
	rawExtStdin, _ := os.ReadFile(stdinDump)
	if strings.Contains(string(rawExtStdin), "<treedb-review-dossier ") {
		t.Fatal("did not expect duplicate dossier injection when pi-treedb extension is attached")
	}
	if !strings.Contains(string(rawExtStdin), "Execution Efficiency (Parallel & Batched Tool Calls)") {
		t.Fatal("expected parallel/batch guidance even when pi-treedb extension is attached")
	}
}
