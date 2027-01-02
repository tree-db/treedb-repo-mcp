package autoreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		"restart a view at 0 only if merge-base verification changes base_ref or its continuation is rejected for the same SHAs",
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

func TestCLIRunnerPi_InjectsDossierAndBatchGuidance_EvenWithPiTreeDBExtension(t *testing.T) {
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
	envDump := filepath.Join(tmp, "env.txt")
	fakePi := filepath.Join(tmp, "fake-pi")
	script := fmt.Sprintf(`#!/bin/sh
cat > %q
echo "TREEDB_REVIEW_PREGATHER=${TREEDB_REVIEW_PREGATHER:-<unset>}" > %q
echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}'
`, stdinDump, envDump)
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
		`base_ref="<base_sha>"`,
		`ref="<head_sha>"`,
		"PR-Caused Attribution & Minimal-Boundary Guidance",
		"untouched pre-existing subsystem debt",
		"minimal fail-closed boundary",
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

	// 2. When pi-treedb extension is attached, Go still pre-gathers the turn-0
	//    dossier (so stale or default-off pi-treedb builds never lose it) and sets
	//    TREEDB_REVIEW_PREGATHER=0 so pi-treedb never duplicates it.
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
	if atomic.LoadInt32(&mcpCalls) == 0 {
		t.Fatal("expected Go pre-gather MCP calls even when pi-treedb extension is attached")
	}
	rawExtStdin, _ := os.ReadFile(stdinDump)
	if !strings.Contains(string(rawExtStdin), "<treedb-review-dossier ") {
		t.Fatalf("expected Go turn-0 dossier injection when pi-treedb extension is attached:\n%s", rawExtStdin)
	}
	if !strings.Contains(string(rawExtStdin), "Execution Efficiency (Parallel & Batched Tool Calls)") {
		t.Fatal("expected parallel/batch guidance even when pi-treedb extension is attached")
	}
	rawExtEnv, _ := os.ReadFile(envDump)
	if !strings.Contains(string(rawExtEnv), "TREEDB_REVIEW_PREGATHER=0") {
		t.Fatalf("expected TREEDB_REVIEW_PREGATHER=0 when Go supplies dossier with pi-treedb attached, got:\n%s", rawExtEnv)
	}

	// 3. When Go obtains no usable dossier (e.g. MCP unavailable/empty) or when
	//    BuildCommand is called directly (raw launcher path), do NOT force
	//    TREEDB_REVIEW_PREGATHER=0 so an attached extension is not suppressed.
	rNoDossier := &CLIRunner{
		Runner:    config.AutoReviewRunnerPi,
		Bin:       fakePi,
		Extension: "/opt/packages/pi-treedb/dist/index.js",
		RealHome:  realHome,
		Timeout:   5 * time.Second,
	}
	if _, err := rNoDossier.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 722, BaseSHA: baseSHA, HeadSHA: headSHA}); err != nil {
		t.Fatalf("empty-dossier pi-treedb Review failed: %v", err)
	}
	rawNoDossierEnv, _ := os.ReadFile(envDump)
	if !strings.Contains(string(rawNoDossierEnv), "TREEDB_REVIEW_PREGATHER=<unset>") {
		t.Fatalf("did not expect TREEDB_REVIEW_PREGATHER=0 when Go supplies no dossier, got:\n%s", rawNoDossierEnv)
	}
	h, ok := LookupHarness(config.AutoReviewRunnerPi)
	if !ok {
		t.Fatal("pi harness missing")
	}
	rawCmd, err := h.BuildCommand(rExt, ReviewRequest{Repo: "tree-db/demo", PRNumber: 723, BaseSHA: baseSHA, HeadSHA: headSHA}, "raw prompt", mcpSrv.URL)
	if err != nil {
		t.Fatalf("BuildCommand failed: %v", err)
	}
	if rawCmd.CleanupDir != "" {
		defer os.RemoveAll(rawCmd.CleanupDir)
	}
	if _, forced := rawCmd.ExtraEnv["TREEDB_REVIEW_PREGATHER"]; forced {
		t.Fatalf("did not expect raw BuildCommand ExtraEnv to force TREEDB_REVIEW_PREGATHER, got %+v", rawCmd.ExtraEnv)
	}
}

func TestPregatherPiReviewDossierWithWait_MidSyncRecoveryTimeoutAndCancel(t *testing.T) {
	t.Parallel()

	const pollBase = 5 * time.Millisecond
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	const syncMsg = "commit-pinned ref failed closed: base index at aaaaaaaaaaaa is invalidated by an in-progress or interrupted sync (wait for sync to finish or run sync again)"

	writeSyncErr := func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": syncMsg}}},
		})
	}
	writeOK := func(w http.ResponseWriter, view string) {
		snap := map[string]any{"drift": false, "base_commit": baseSHA, "verified_commit": headSHA}
		body := map[string]any{"snapshot": snap, "view": view}
		if view == "evidence" {
			body["files"] = []map[string]any{{"path": "caller.go", "status": "indexed", "start_line": 1, "end_line": 5, "content": "A()"}}
			body["relations"] = []map[string]any{{"symbol": "Caller", "file_index": 0}}
		}
		inner, _ := json.Marshal(body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": false, "content": []map[string]any{{"type": "text", "text": string(inner)}}},
		})
	}

	// 1. Initial mid-sync responses clear on second outline poll -> returns full coherent dossier.
	var outlineCalls int32
	var hunksAfterClear int32
	var evidenceAfterClear int32
	var syncCleared atomic.Bool
	recoverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Arguments struct {
					View string `json:"view"`
				} `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		if !syncCleared.Load() {
			if rpc.Params.Arguments.View == "outline" {
				if atomic.AddInt32(&outlineCalls, 1) >= 3 {
					syncCleared.Store(true)
					writeOK(w, "outline")
					return
				}
			}
			writeSyncErr(w)
			return
		}
		switch rpc.Params.Arguments.View {
		case "hunks":
			atomic.AddInt32(&hunksAfterClear, 1)
		case "evidence":
			atomic.AddInt32(&evidenceAfterClear, 1)
		}
		writeOK(w, rpc.Params.Arguments.View)
	}))
	defer recoverSrv.Close()

	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	dossier, err := pregatherPiReviewDossierWithOpts(
		context.Background(), recoverSrv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		2*time.Second, pollBase, piDossierTimeout, logf,
	)
	if err != nil {
		t.Fatalf("expected recovery without error, got: %v", err)
	}
	for _, want := range []string{"<outline>", "<hunks-page-1>", "<evidence-page-1>"} {
		if !strings.Contains(dossier, want) {
			t.Fatalf("expected recovered dossier to contain %s, got:\n%s", want, dossier)
		}
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "mid-sync") {
		t.Fatalf("expected 1 mid-sync wait log, got: %v", logs)
	}
	if atomic.LoadInt32(&hunksAfterClear) == 0 || atomic.LoadInt32(&evidenceAfterClear) == 0 {
		t.Fatalf("expected post-sync hunks and evidence fetches, got hunks=%d evidence=%d", hunksAfterClear, evidenceAfterClear)
	}

	// 2. Always invalidated -> fails closed with ErrRetryableRunner after syncWaitMax.
	alwaysSyncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSyncErr(w)
	}))
	defer alwaysSyncSrv.Close()

	if d, err := pregatherPiReviewDossierWithOpts(
		context.Background(), alwaysSyncSrv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		40*time.Millisecond, pollBase, piDossierTimeout, nil,
	); d != "" || !errors.Is(err, ErrRetryableRunner) || !strings.Contains(err.Error(), "invalidated by an in-progress") {
		t.Fatalf("expected retryable mid-sync error on timeout, got dossier=%q err=%v", d, err)
	}

	// 3. Context cancellation while waiting returns context.Canceled cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := pregatherPiReviewDossierWithOpts(
		ctx, alwaysSyncSrv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		2*time.Second, pollBase, piDossierTimeout, func(string, ...any) { cancel() }, // logs when the wait begins
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during mid-sync wait, got: %v", err)
	}

	// 4. Mid-sync followed by an inconclusive non-sync HTTP 500 keeps polling within
	//    the wait budget and fails closed with ErrRetryableRunner on expiry.
	var switched atomic.Bool
	nonSyncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if switched.CompareAndSwap(false, true) {
			writeSyncErr(w)
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer nonSyncSrv.Close()
	if d, err := pregatherPiReviewDossierWithOpts(
		context.Background(), nonSyncSrv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		60*time.Millisecond, pollBase, piDossierTimeout, nil,
	); d != "" || !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner on inconclusive HTTP 500 after invalidation, got dossier=%q err=%v", d, err)
	}

	// 5. Probe timeout during wait MUST NOT abandon a known invalidation: returns ErrRetryableRunner on budget expiry.
	// The probe is cut off by the short wait budget. The call timeout stays long, because the
	// first answer must arrive within it, also on a busy machine.
	var probePhase atomic.Bool
	timeoutProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !probePhase.Load() {
			probePhase.Store(true)
			writeSyncErr(w)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body) // else the server does not notice that the client is gone
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer timeoutProbeSrv.Close()
	if d, err := pregatherPiReviewDossierWithOpts(
		context.Background(), timeoutProbeSrv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		60*time.Millisecond, pollBase, time.Second, nil,
	); d != "" || !errors.Is(err, ErrRetryableRunner) || !strings.Contains(err.Error(), "invalidated by an in-progress") {
		t.Fatalf("expected ErrRetryableRunner when outline probe times out during known invalidation, got dossier=%q err=%v", d, err)
	}

	// 6. Follow-up hunks invalidation after matching outline probe re-enters wait loop and recovers.
	var followUpHit atomic.Bool
	var followUpOutline int32
	followUpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Arguments struct {
					View string `json:"view"`
				} `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		if rpc.Params.Arguments.View == "outline" {
			n := atomic.AddInt32(&followUpOutline, 1)
			if n == 1 {
				writeSyncErr(w)
				return
			}
			writeOK(w, "outline")
			return
		}
		if rpc.Params.Arguments.View == "hunks" && followUpHit.CompareAndSwap(false, true) {
			writeSyncErr(w)
			return
		}
		writeOK(w, rpc.Params.Arguments.View)
	}))
	defer followUpSrv.Close()
	if d, err := pregatherPiReviewDossierWithOpts(
		context.Background(), followUpSrv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		2*time.Second, pollBase, piDossierTimeout, nil,
	); err != nil || !strings.Contains(d, "<hunks-page-1>") || !strings.Contains(d, "<evidence-page-1>") {
		t.Fatalf("expected follow-up hunks invalidation to re-wait and recover, got dossier=%q err=%v", d, err)
	}

	// 7. Initial-success path hitting invalidation on hunks page 2 enters wait loop and recovers.
	var page2Hit atomic.Bool
	page2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Arguments struct {
					View   string `json:"view"`
					Offset int    `json:"offset"`
				} `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		if rpc.Params.Arguments.View == "hunks" && rpc.Params.Arguments.Offset == 0 {
			snap := map[string]any{"drift": false, "base_commit": baseSHA, "verified_commit": headSHA}
			inner, _ := json.Marshal(map[string]any{"snapshot": snap, "view": "hunks", "next_offset": 1, "page_token": "tok"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  map[string]any{"isError": false, "content": []map[string]any{{"type": "text", "text": string(inner)}}},
			})
			return
		}
		if rpc.Params.Arguments.View == "hunks" && rpc.Params.Arguments.Offset > 0 && page2Hit.CompareAndSwap(false, true) {
			writeSyncErr(w)
			return
		}
		writeOK(w, rpc.Params.Arguments.View)
	}))
	defer page2Srv.Close()
	if d, err := pregatherPiReviewDossierWithOpts(
		context.Background(), page2Srv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 827, BaseSHA: baseSHA, HeadSHA: headSHA},
		2*time.Second, pollBase, piDossierTimeout, nil,
	); err != nil || !strings.Contains(d, "<hunks-page-2>") {
		t.Fatalf("expected hunks-page-2 invalidation to wait and recover, got dossier=%q err=%v", d, err)
	}
}

func TestPiDossier_ScopeAttributionAndFollowUpBaseRefGuidance(t *testing.T) {
	t.Parallel()

	augmented := augmentPiPrompt("# Review Prompt", `<treedb-review-dossier repo="o/r" base_ref="aaaa" head_ref="bbbb"></treedb-review-dossier>`)
	for _, want := range []string{
		`base_ref="<merge_base_sha>"`,
		`base_ref="<base_sha>"`,
		`ref="<head_sha>"`,
		"distinct from PR merge-base ancestry",
		"base_verified: true",
		"continuation token for that view is rejected",
		"snapshot.merge_base_resolved",
		"snapshot.indexed_commit",
		"trusted PR target SHA",
		"match the verified commit pair identically",
		"## PR-Caused Attribution & Minimal-Boundary Guidance",
		"inspect base_sha to verify whether the behavior or debt already existed unchanged before the PR",
		"Do NOT report untouched pre-existing subsystem debt or target-branch-only commits as actionable PR findings.",
		"prefer minimal fail-closed boundary suggestions at the changed seam over broad subsystem rewrites.",
		"State dual invariants on loop/cursor/validation suggestions",
		"PR merge-base ancestry could not be verified fail-closed from available MCP metadata",
	} {
		if !strings.Contains(augmented, want) {
			t.Fatalf("augmentPiPrompt missing %q:\n%s", want, augmented)
		}
	}
}

func TestBuildReviewPrompt_EmitsTargetSHAAndBaseVerifiedMetadata(t *testing.T) {
	t.Parallel()

	targetSHA := strings.Repeat("a", 40)
	baseSHA := strings.Repeat("b", 40)
	headSHA := strings.Repeat("c", 40)

	verified := BuildReviewPrompt("", ReviewRequest{
		Repo:         "tree-db/demo",
		PRNumber:     42,
		TargetSHA:    strings.ToUpper(targetSHA),
		BaseSHA:      baseSHA,
		BaseVerified: true,
		HeadSHA:      headSHA,
		Diff:         "diff --git a/x.go b/x.go\n",
	})
	for _, want := range []string{
		"- target_sha: " + targetSHA + "\n",
		"- base_sha: " + baseSHA + "\n",
		"- base_verified: true\n",
		"- head_sha: " + headSHA + "\n",
	} {
		if !strings.Contains(verified, want) {
			t.Fatalf("verified prompt missing %q:\n%s", want, verified)
		}
	}

	unverified := BuildReviewPrompt("", ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 42,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
		Diff:     "diff --git a/x.go b/x.go\n",
	})
	if strings.Contains(unverified, "- base_verified:") {
		t.Fatalf("unverified prompt must omit base_verified:\n%s", unverified)
	}
	if strings.Contains(unverified, "- target_sha:") {
		t.Fatalf("prompt without TargetSHA must omit target_sha:\n%s", unverified)
	}
}

func TestGitEnvNonInteractive_ScrubsShallowGraftAndReplaceOverrides(t *testing.T) {
	t.Setenv("GIT_SHALLOW_FILE", "/tmp/poison.shallow")
	t.Setenv("GIT_GRAFT_FILE", "/tmp/poison.grafts")
	t.Setenv("GIT_REPLACE_REF_BASE", "refs/poison/")

	env := gitEnvNonInteractive()
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE", "GIT_REPLACE_REF_BASE":
			t.Fatalf("gitEnvNonInteractive failed to scrub %q", kv)
		}
	}
}

func TestSupportsTurn0Dossier(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{
		config.AutoReviewRunnerPi,
		config.AutoReviewRunnerCodex,
		config.AutoReviewRunnerCodexAlpha,
		" PI ",
		" CODEX ",
		" Codex-Alpha ",
	} {
		if !supportsTurn0Dossier(kind) {
			t.Errorf("supportsTurn0Dossier(%q) = false, want true", kind)
		}
	}
	for _, kind := range []string{
		config.AutoReviewRunnerAgy,
		config.AutoReviewRunnerClaude,
		config.AutoReviewRunnerGemini,
		config.AutoReviewRunnerOpenCode,
		config.AutoReviewRunnerCommand,
		"",
		"unknown",
	} {
		if supportsTurn0Dossier(kind) {
			t.Errorf("supportsTurn0Dossier(%q) = true, want false", kind)
		}
	}
}

func TestCLIRunnerCodex_InjectsTurn0DossierAndEfficiencyGuidance(t *testing.T) {
	t.Parallel()

	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("d", 40)

	for _, runnerKind := range []string{config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha} {
		t.Run(runnerKind, func(t *testing.T) {
			t.Parallel()

			var (
				mu         sync.Mutex
				viewsSeen  []string
				gotAuth    string
				gotTraceID string
				gotTP      string
			)
			mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rpc struct {
					Params struct {
						Name      string `json:"name"`
						Arguments struct {
							View string `json:"view"`
						} `json:"arguments"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
					t.Errorf("decode rpc: %v", err)
					http.Error(w, "bad", http.StatusBadRequest)
					return
				}
				mu.Lock()
				viewsSeen = append(viewsSeen, rpc.Params.Arguments.View)
				gotAuth = r.Header.Get("Authorization")
				gotTraceID = r.Header.Get("X-TreeDB-Trace-ID")
				gotTP = r.Header.Get("traceparent")
				mu.Unlock()

				snap := map[string]any{"drift": false, "base_commit": baseSHA, "verified_commit": headSHA}
				var body map[string]any
				switch rpc.Params.Arguments.View {
				case "outline":
					body = map[string]any{
						"snapshot":      snap,
						"changed_files": []map[string]any{{"path": "x.go", "status": "M"}},
					}
				case "hunks":
					body = map[string]any{
						"snapshot": snap,
						"files": []map[string]any{{
							"path":       "x.go",
							"status":     "indexed",
							"start_line": 1,
							"end_line":   10,
							"content":    "func X() {}",
						}},
					}
				case "evidence":
					body = map[string]any{
						"snapshot": snap,
						"files": []map[string]any{{
							"path":       "caller.go",
							"status":     "indexed",
							"start_line": 1,
							"end_line":   5,
							"content":    "X()",
						}},
						"relations": []map[string]any{{"symbol": "Caller", "file_index": 0}},
					}
				default:
					body = map[string]any{"snapshot": snap}
				}
				inner, _ := json.Marshal(body)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  map[string]any{"isError": false, "content": []map[string]any{{"type": "text", "text": string(inner)}}},
				})
			}))
			defer mcpSrv.Close()

			tmp := t.TempDir()
			ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			t.Cleanup(func() { _ = ts.Close() })

			stdinDump := filepath.Join(tmp, "stdin.txt")
			envDump := filepath.Join(tmp, "env.txt")
			fakeCodex := filepath.Join(tmp, "fake-codex")
			script := fmt.Sprintf(`#!/bin/sh
cat > %q
echo "TREEDB_REVIEW_PREGATHER=${TREEDB_REVIEW_PREGATHER:-<unset>}" > %q
cat <<'EOF'
{"type":"thread.started","thread_id":"th_codex_dossier"}
{"type":"item.completed","item":{"id":"it_1","type":"agent_message","text":"{\"summary\":\"Codex clean.\",\"findings\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":40}}
EOF
`, stdinDump, envDump)
			if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			var logs []string
			r := &CLIRunner{
				Runner:        runnerKind,
				Bin:           fakeCodex,
				MCPBaseURL:    mcpSrv.URL,
				MCPAuthHeader: "Bearer codex-tok",
				SkillPrompt:   "# Custom codex skill",
				TraceStore:    ts,
				Timeout:       5 * time.Second,
				Logf:          func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
			}
			out, err := r.Review(context.Background(), ReviewRequest{
				Repo:     "tree-db/demo",
				PRNumber: 1120,
				BaseSHA:  baseSHA,
				HeadSHA:  headSHA,
			})
			if err != nil {
				t.Fatalf("%s Review failed: %v", runnerKind, err)
			}
			if out.Summary != "Codex clean." {
				t.Fatalf("unexpected summary: %+v", out)
			}
			if out.TraceID != "" {
				t.Fatalf("expected out.TraceID == \"\" for non-Pi runner %s, got %q", runnerKind, out.TraceID)
			}

			rawStdin, err := os.ReadFile(stdinDump)
			if err != nil {
				t.Fatal(err)
			}
			stdinText := string(rawStdin)
			for _, want := range []string{
				"# Custom codex skill",
				"## Execution Efficiency (Parallel & Batched Tool Calls)",
				"<treedb-review-dossier ",
				"<outline>",
				"<hunks-page-1>",
				"<evidence-page-1>",
				"caller.go",
			} {
				if !strings.Contains(stdinText, want) {
					t.Fatalf("%s stdin missing %q:\n%s", runnerKind, want, stdinText)
				}
			}

			rawEnv, err := os.ReadFile(envDump)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(rawEnv), "TREEDB_REVIEW_PREGATHER=<unset>") {
				t.Fatalf("expected TREEDB_REVIEW_PREGATHER unset for %s (pi-only guard), got:\n%s", runnerKind, rawEnv)
			}

			mu.Lock()
			gotViews := append([]string(nil), viewsSeen...)
			auth := gotAuth
			tid := gotTraceID
			tp := gotTP
			mu.Unlock()
			if len(gotViews) != 3 {
				t.Fatalf("expected 3 pre-gather review_context calls (outline,hunks,evidence), got %v", gotViews)
			}
			wantTraceID := traces.DeriveTraceID(fmt.Sprintf("autoreview:tree-db/demo#1120@%s", headSHA))
			if auth != "Bearer codex-tok" || tid != wantTraceID || !strings.HasPrefix(tp, "00-"+wantTraceID+"-") {
				t.Fatalf("unexpected MCP headers: auth=%q traceID=%q traceparent=%q", auth, tid, tp)
			}
			wantLog := fmt.Sprintf("autoreview: injected %s turn-0 dossier", runnerKind)
			foundLog := false
			for _, l := range logs {
				if strings.Contains(l, wantLog) {
					foundLog = true
					break
				}
			}
			if !foundLog {
				t.Fatalf("expected log containing %q, got %v", wantLog, logs)
			}
		})
	}
}

func TestCLIRunnerCodex_MidSyncErrorFailsClosedWithoutLaunchingCodex(t *testing.T) {
	t.Parallel()

	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	const syncMsg = "commit-pinned ref failed closed: base index at aaaaaaaaaaaa is invalidated by an in-progress or interrupted sync (wait for sync to finish or run sync again)"

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": syncMsg}}},
		})
	}))
	t.Cleanup(mcpSrv.Close)

	for _, runnerKind := range []string{config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha} {
		t.Run(runnerKind, func(t *testing.T) {
			t.Parallel()

			tmp := t.TempDir()
			launchedMarker := filepath.Join(tmp, "launched.txt")
			fakeCodex := filepath.Join(tmp, "fake-codex")
			script := fmt.Sprintf(`#!/bin/sh
echo launched > %q
printf '%%s\n' '{"summary":"should not run","findings":[]}'
`, launchedMarker)
			if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			r := &CLIRunner{
				Runner:             runnerKind,
				Bin:                fakeCodex,
				Model:              "gpt-5-codex",
				Effort:             "medium",
				MCPBaseURL:         mcpSrv.URL,
				Timeout:            5 * time.Second,
				dossierSyncWaitMax: 25 * time.Millisecond,
			}
			out, err := r.Review(context.Background(), ReviewRequest{
				Repo:     "tree-db/demo",
				PRNumber: 1120,
				BaseSHA:  baseSHA,
				HeadSHA:  headSHA,
			})
			if !errors.Is(err, ErrRetryableRunner) || !strings.Contains(err.Error(), "invalidated by an in-progress") {
				t.Fatalf("expected fail-closed mid-sync ErrRetryableRunner for %s, got out=%+v err=%v", runnerKind, out, err)
			}
			if out.Runner != runnerKind || out.Model != "gpt-5-codex" || out.Effort != "medium" || out.TraceID != "" {
				t.Fatalf("unexpected fail-closed metadata for %s: %+v", runnerKind, out)
			}
			if _, statErr := os.Stat(launchedMarker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected %s subprocess NOT to launch on mid-sync error (statErr=%v)", runnerKind, statErr)
			}
		})
	}
}

func TestCLIRunnerCodex_EmptyMCPBaseURL_ZeroHTTPCallsAndDegradesCleanly(t *testing.T) {
	t.Parallel()

	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("c", 40)
	tmp := t.TempDir()

	stdinDump := filepath.Join(tmp, "stdin.txt")
	fakeCodex := filepath.Join(tmp, "fake-codex")
	script := fmt.Sprintf(`#!/bin/sh
cat > %q
cat <<'EOF'
{"type":"thread.started","thread_id":"th_empty_mcp"}
{"type":"item.completed","item":{"id":"it_1","type":"agent_message","text":"{\"summary\":\"Codex clean without MCP.\",\"findings\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":20}}
EOF
`, stdinDump)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var logs []string
	r := &CLIRunner{
		Runner:     config.AutoReviewRunnerCodex,
		Bin:        fakeCodex,
		MCPBaseURL: "",
		Timeout:    5 * time.Second,
		Logf:       func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 1120,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
	})
	if err != nil {
		t.Fatalf("codex Review with empty MCPBaseURL failed: %v", err)
	}
	if out.Summary != "Codex clean without MCP." || out.TraceID != "" {
		t.Fatalf("unexpected output: %+v", out)
	}
	rawStdin, err := os.ReadFile(stdinDump)
	if err != nil {
		t.Fatal(err)
	}
	stdinText := string(rawStdin)
	if !strings.Contains(stdinText, "## Execution Efficiency (Parallel & Batched Tool Calls)") {
		t.Fatalf("expected execution-efficiency guidance even with empty MCPBaseURL:\n%s", stdinText)
	}
	if strings.Contains(stdinText, "<treedb-review-dossier ") || strings.Contains(stdinText, "</treedb-review-dossier>") {
		t.Fatalf("did not expect injected <treedb-review-dossier> when MCPBaseURL is empty:\n%s", stdinText)
	}
	if len(logs) != 0 {
		t.Fatalf("expected zero dossier logs when MCPBaseURL is empty, got %v", logs)
	}

	// Non-dossier runner (command) must never make pre-gather HTTP calls even when MCPBaseURL is set.
	var nonDossierCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&nonDossierCalls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cmdStdinDump := filepath.Join(tmp, "cmd-stdin.txt")
	fakeCmd := filepath.Join(tmp, "fake-cmd")
	cmdScript := fmt.Sprintf("#!/bin/sh\ncat > %q\nprintf '%%s\\n' '{\"summary\":\"Command clean.\",\"findings\":[]}'\n", cmdStdinDump)
	if err := os.WriteFile(fakeCmd, []byte(cmdScript), 0o755); err != nil {
		t.Fatal(err)
	}
	rCmd := &CLIRunner{
		Runner:     config.AutoReviewRunnerCommand,
		Bin:        fakeCmd,
		MCPBaseURL: srv.URL,
		Timeout:    5 * time.Second,
	}
	if _, err := rCmd.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 1120,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
	}); err != nil {
		t.Fatalf("command Review failed: %v", err)
	}
	if got := atomic.LoadInt32(&nonDossierCalls); got != 0 {
		t.Fatalf("expected zero pre-gather HTTP calls for non-dossier runner, got %d", got)
	}
	rawCmdStdin, _ := os.ReadFile(cmdStdinDump)
	if strings.Contains(string(rawCmdStdin), "<treedb-review-dossier ") || strings.Contains(string(rawCmdStdin), "</treedb-review-dossier>") || strings.Contains(string(rawCmdStdin), "## Execution Efficiency") {
		t.Fatalf("non-dossier runner stdin must not be augmented with Turn-0 dossier or efficiency prompt:\n%s", rawCmdStdin)
	}
}

func TestPregatherPiReviewDossierWithOpts_HTTP503AfterInvalidationKeepsPolling(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	const syncMsg = "commit-pinned ref failed closed: base index at aaaaaaaaaaaa is invalidated by an in-progress or interrupted sync"

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n <= 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": syncMsg}}},
			})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("service unavailable"))
	}))
	defer srv.Close()

	_, err := pregatherPiReviewDossierWithOpts(
		context.Background(), srv.URL, "", "",
		ReviewRequest{Repo: "tree-db/demo", PRNumber: 1127, BaseSHA: baseSHA, HeadSHA: headSHA},
		80*time.Millisecond, 10*time.Millisecond, 100*time.Millisecond, nil,
	)
	if !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner when HTTP 503 persists after invalidation, got: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got < 4 {
		t.Fatalf("expected polling to continue past initial invalidation, calls=%d", got)
	}
}

func TestCLIRunner_TightTimeoutReservesReviewBudgetAfterPrefetch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh script")
	}
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	dir := t.TempDir()
	fakeCodex := filepath.Join(dir, "fake-codex")
	script := `#!/bin/sh
cat >/dev/null
echo '{"type":"thread.started","thread_id":"th_budget"}'
echo '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"ok\",\"findings\":[]}"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}'
`
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &CLIRunner{
		Runner:             config.AutoReviewRunnerCodex,
		Bin:                fakeCodex,
		MCPBaseURL:         slowSrv.URL,
		RealHome:           dir,
		Timeout:            4 * time.Second,
		dossierSyncWaitMax: 10 * time.Second,
	}
	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 1127,
		BaseSHA:  strings.Repeat("a", 40),
		HeadSHA:  strings.Repeat("b", 40),
	})
	if err != nil {
		t.Fatalf("expected reviewer to still launch and succeed with tight timeout, got: %v", err)
	}
	if out.Summary != "ok" {
		t.Fatalf("unexpected summary: %q", out.Summary)
	}
}

func TestCLIRunner_TightTimeoutFailsClosedOnMidSyncInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh script")
	}
	const syncMsg = "commit-pinned ref failed closed: base index at aaaaaaaaaaaa is invalidated by an in-progress or interrupted sync"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": syncMsg}}},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	launchedMarker := filepath.Join(dir, "launched")
	fakeCodex := filepath.Join(dir, "fake-codex")
	script := fmt.Sprintf("#!/bin/sh\necho launched > %q\nexit 0\n", launchedMarker)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &CLIRunner{
		Runner:             config.AutoReviewRunnerCodex,
		Bin:                fakeCodex,
		MCPBaseURL:         srv.URL,
		RealHome:           dir,
		Timeout:            6 * time.Second, // leaves ~1s for prefetchCtx < dossierSyncWaitMax
		dossierSyncWaitMax: 10 * time.Second,
	}
	_, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 1127,
		BaseSHA:  strings.Repeat("a", 40),
		HeadSHA:  strings.Repeat("b", 40),
	})
	if !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner when prefetchCtx expires mid-sync, got: %v", err)
	}
	if _, statErr := os.Stat(launchedMarker); !os.IsNotExist(statErr) {
		t.Fatalf("reviewer must NOT launch when base index is invalidated and prefetch times out (stat=%v)", statErr)
	}
}
