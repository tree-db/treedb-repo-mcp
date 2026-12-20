package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMCPWireCompactionAndAliases(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	var longLines []string
	longLines = append(longLines, "package sample", "")
	for i := 3; i <= 160; i++ {
		longLines = append(longLines, fmt.Sprintf("// line_%03d: check a < b && c > d &ptr", i))
	}
	longLines = append(longLines,
		"func TargetFn(a, b int) bool {",
		"\treturn a < b && b > 0 // unique_wire_phrase",
		"}",
		"func CallerFn() bool {",
		"\treturn TargetFn(1, 2)",
		"}",
	)
	if err := os.WriteFile(filepath.Join(repoDir, "sample.go"), []byte(strings.Join(longLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "caller.go"), []byte("package sample\n\nfunc ExternalCaller() bool { return TargetFn(3, 4) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	srv := mcpserver.New(st, nil)

	t.Run("review search scope", func(t *testing.T) {
		const hint = "supply a query or scope"
		if txt, failed := callMCPToolRaw(t, srv, "search_code", map[string]any{"top_k": 40}); failed || strings.Contains(txt, hint) {
			t.Fatalf("full profile changed: %s", txt)
		}
		for _, tc := range []struct {
			name, tool, args, want string
			fail                   bool
		}{
			{"empty", "search_code", `{"top_k":40}`, hint, true},
			{"blank", "search_code", `{"repo":"a/b","ref":"HEAD","query":" ","queries":["","  "],"path_prefix":" ","response_mode":"locations"}`, hint, true},
			{"multi", "search_code", `{"repos":["a/b"],"page_min":-1}`, hint, true},
			{"normalized away", "search_code", `{"path":"/","path_prefix":" / ","top_dir":"/","sub_dir":"//","ext":"."}`, hint, true},
			{"extension", "search_code", `{"path_prefix":"/","ext":".go"}`, "sample.go", false},
			{"prefix", "search_code", `{"path_prefix":"sample"}`, "sample.go", false},
			{"listing", "search_code", `{"path_glob":"sample.go"}`, "sample.go", false},
			{"terms", "search_code", `{"queries":[" ","TargetFn"]}`, "sample.go", false},
			{"batch", "batch_query", `{"ref":"HEAD","queries":[{"tool":"search_code","arguments":{}}]}`, hint, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.tool, tc.args)
				req := httptest.NewRequest(http.MethodPost, "/mcp?profile=review", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				var env struct {
					Result struct {
						IsError bool `json:"isError"`
					}
				}
				t.Logf("response bytes: %d", rec.Body.Len())
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &env) != nil || env.Result.IsError != tc.fail || !strings.Contains(rec.Body.String(), tc.want) {
					t.Errorf("want %q, isError=%v, got %.350s", tc.want, tc.fail, rec.Body.String())
				}
			})
		}
	})

	// 1. Compact single-line JSON without HTML escaping of <, >, & and without redundant snapshot when ref="".
	txt, isErr := callMCPToolRaw(t, srv, "phrase_search", map[string]any{
		"phrase": "unique_wire_phrase",
	})
	if isErr {
		t.Fatalf("phrase_search error: %s", txt)
	}
	if strings.Contains(txt, "\n") {
		t.Fatalf("expected compact single-line JSON, got multiline: %s", txt)
	}
	if strings.Contains(txt, `\u003c`) || strings.Contains(txt, `\u003e`) || strings.Contains(txt, `\u0026`) {
		t.Fatalf("expected unescaped <, >, & in MCP JSON output, got: %s", txt)
	}
	if strings.Contains(txt, `"snapshot"`) {
		t.Fatalf("expected snapshot omitted when ref is empty and explain=false, got: %s", txt)
	}
	if !strings.Contains(txt, `"match_excerpt"`) || !strings.Contains(txt, "a < b && b > 0") {
		t.Fatalf("expected default locations mode with full source line, got: %s", txt)
	}

	// 2. find_symbol accepts query alias and strips duplicate qualified_name and top_dir.
	txt, isErr = callMCPToolRaw(t, srv, "find_symbol", map[string]any{
		"query":     "TargetFn",
		"defs_only": true,
	})
	if isErr {
		t.Fatalf("find_symbol query alias error: %s", txt)
	}
	if strings.Contains(txt, `"qualified_name"`) || strings.Contains(txt, `"top_dir"`) || strings.Contains(txt, `"snapshot"`) {
		t.Fatalf("expected duplicate qualified_name, top_dir, snapshot stripped on MCP wire, got: %s", txt)
	}
	if !strings.Contains(txt, `"caller_files":["caller.go"]`) {
		t.Fatalf("expected caller_files with caller.go on find_symbol hit, got: %s", txt)
	}

	// 3. code_graph accepts name alias and strips duplicate caller_qualified_name / default kind="calls" / hop=1.
	txt, isErr = callMCPToolRaw(t, srv, "code_graph", map[string]any{
		"name": "TargetFn",
		"mode": "callers",
	})
	if isErr {
		t.Fatalf("code_graph name alias error: %s", txt)
	}
	if strings.Contains(txt, `"caller_qualified_name"`) || strings.Contains(txt, `"kind":"calls"`) || strings.Contains(txt, `"hop":1`) {
		t.Fatalf("expected compact code_graph edges on MCP wire, got: %s", txt)
	}
	if !strings.Contains(txt, `"CallerFn"`) {
		t.Fatalf("expected CallerFn in code_graph output, got: %s", txt)
	}

	// 3b. code_graph blast_radius with summary_only=true returns compact by_depth_counts and omits node lists.
	txt, isErr = callMCPToolRaw(t, srv, "code_graph", map[string]any{
		"symbol":       "TargetFn",
		"mode":         "blast_radius",
		"depth":        2,
		"summary_only": true,
	})
	if isErr {
		t.Fatalf("code_graph summary_only error: %s", txt)
	}
	if !strings.Contains(txt, `"by_depth_counts"`) || !strings.Contains(txt, `"total":2`) {
		t.Fatalf("expected by_depth_counts and total:2 in summary_only output, got: %s", txt)
	}
	if strings.Contains(txt, `"blast_radius":`) || strings.Contains(txt, `"impacted_files":`) {
		t.Fatalf("expected blast_radius and impacted_files omitted in summary_only output, got: %s", txt)
	}

	// 4. Single-path get_file_context defaults to lines 1..120 unless full=true.
	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"path": "sample.go",
	})
	if isErr {
		t.Fatalf("get_file_context error: %s", txt)
	}
	var fctx search.FileContextResponse
	if err := json.Unmarshal([]byte(txt), &fctx); err != nil {
		t.Fatal(err)
	}
	if len(fctx.Chunks) != 1 || fctx.Chunks[0].StartLine != 1 || fctx.Chunks[0].EndLine != 120 {
		t.Fatalf("expected single-path default clamp 1..120, got %+v", fctx.Chunks)
	}
	if strings.Contains(txt, `\u003c`) || strings.Contains(txt, `\u0026`) {
		t.Fatalf("expected unescaped code operators in get_file_context, got: %s", txt[:200])
	}

	// 5. full=true bypasses 1..120 clamp.
	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"path": "sample.go",
		"full": true,
	})
	if isErr {
		t.Fatalf("get_file_context full=true error: %s", txt)
	}
	if !strings.Contains(txt, "CallerFn") {
		t.Fatalf("expected full=true to include end of file (CallerFn)")
	}

	// 6. find_symbol file-outline mode via paths=[...] returns compact symbol outline without name/query.
	txt, isErr = callMCPToolRaw(t, srv, "find_symbol", map[string]any{
		"paths": []string{"sample.go"},
	})
	if isErr {
		t.Fatalf("find_symbol outline error: %s", txt)
	}
	if !strings.Contains(txt, `"TargetFn"`) || !strings.Contains(txt, `"CallerFn"`) {
		t.Fatalf("expected TargetFn and CallerFn in outline output, got: %s", txt)
	}
	if strings.Contains(txt, `"match_kind"`) {
		t.Fatalf("expected match_kind omitted in outline mode, got: %s", txt)
	}

	// 7. code_graph call_tree via batch symbols=[...].
	txt, isErr = callMCPToolRaw(t, srv, "code_graph", map[string]any{
		"symbols": []string{"CallerFn"},
		"mode":    "call_tree",
	})
	if isErr {
		t.Fatalf("code_graph call_tree error: %s", txt)
	}
	if !strings.Contains(txt, `"call_tree"`) || !strings.Contains(txt, `"TargetFn"`) {
		t.Fatalf("expected call_tree with TargetFn, got: %s", txt)
	}

	// 8. Batch find_symbol(names=[...]) and batch phrase_search(phrases=[...]).
	txt, isErr = callMCPToolRaw(t, srv, "find_symbol", map[string]any{
		"names":     []string{"TargetFn", "ExternalCaller"},
		"defs_only": true,
	})
	if isErr {
		t.Fatalf("find_symbol batch names error: %s", txt)
	}
	if !strings.Contains(txt, `"TargetFn"`) || !strings.Contains(txt, `"ExternalCaller"`) {
		t.Fatalf("expected both TargetFn and ExternalCaller in batch find_symbol, got: %s", txt)
	}

	txt, isErr = callMCPToolRaw(t, srv, "phrase_search", map[string]any{
		"phrases": []string{"unique_wire_phrase", "ExternalCaller"},
	})
	if isErr {
		t.Fatalf("phrase_search batch phrases error: %s", txt)
	}
	if !strings.Contains(txt, `"sample.go"`) || !strings.Contains(txt, `"caller.go"`) {
		t.Fatalf("expected sample.go and caller.go in batch phrase_search, got: %s", txt)
	}

	// 9. Compact full 35-tool schema (<31000 B) and SetCodeOnly(true) (6 tools, <6000 B).
	listReq := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	fullResp, err := srv.HandleMessage(ctx, []byte(listReq))
	if err != nil {
		t.Fatalf("tools/list full: %v", err)
	}
	t.Logf("wire tools/list full (35 tools): %d B", len(fullResp))
	if len(fullResp) >= 31000 {
		t.Fatalf("expected compact full tools/list <31000 B, got %d B", len(fullResp))
	}

	srv.SetCodeOnly(true)
	codeResp, err := srv.HandleMessage(ctx, []byte(listReq))
	if err != nil {
		t.Fatalf("tools/list codeOnly: %v", err)
	}
	t.Logf("wire tools/list code (6 tools): %d B", len(codeResp))
	if len(codeResp) >= 6000 {
		t.Fatalf("expected code-only tools/list <6000 B, got %d B", len(codeResp))
	}
	var parsed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(codeResp, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Result.Tools) != 6 {
		t.Fatalf("expected 6 code-only tools, got %d: %+v", len(parsed.Result.Tools), parsed.Result.Tools)
	}
	for _, td := range parsed.Result.Tools {
		if td.Name == "review_context" {
			t.Fatalf("review_context must be excluded from ProfileCode")
		}
	}
	if _, isErr = callMCPToolRaw(t, srv, "memory_recall", map[string]any{}); !isErr {
		t.Fatalf("expected memory_recall to be rejected in code-only mode")
	}
	if _, isErr = callMCPToolRaw(t, srv, "review_context", map[string]any{"ref": "HEAD"}); !isErr {
		t.Fatalf("expected review_context to be rejected in code-only mode")
	}

	// 9b. SetProfile("docs") exposes lean 6-tool doc surface (<6000 B) omitting AST/GitHub/memory tools.
	if err := srv.SetProfile(mcpserver.ProfileDocs); err != nil {
		t.Fatalf("SetProfile(docs): %v", err)
	}
	docsResp, err := srv.HandleMessage(ctx, []byte(listReq))
	if err != nil {
		t.Fatalf("tools/list docs: %v", err)
	}
	t.Logf("wire tools/list docs single-repo (6 tools): %d B", len(docsResp))
	if len(docsResp) >= 6000 {
		t.Fatalf("expected docs profile tools/list <6000 B, got %d B", len(docsResp))
	}
	var parsedDocs struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(docsResp, &parsedDocs); err != nil {
		t.Fatal(err)
	}
	if len(parsedDocs.Result.Tools) != 6 {
		t.Fatalf("expected 6 docs-profile tools in single-repo mode, got %d: %+v", len(parsedDocs.Result.Tools), parsedDocs.Result.Tools)
	}
	for _, td := range parsedDocs.Result.Tools {
		if td.Name == "review_context" {
			t.Fatalf("review_context must be excluded from ProfileDocs")
		}
	}
	for _, banned := range []string{"find_symbol", "code_graph", "review_context", "search_github", "memory_recall"} {
		if _, isErr = callMCPToolRaw(t, srv, banned, map[string]any{}); !isErr {
			t.Fatalf("expected %s to be rejected in docs profile", banned)
		}
	}
	if err := srv.SetProfile(mcpserver.ProfileFull); err != nil {
		t.Fatalf("SetProfile(full): %v", err)
	}

	// 10. Multi-file outline skips include_body with a note; batch get_file_context clamps default lines to 1..150 and strips chunk path.
	txt, isErr = callMCPToolRaw(t, srv, "find_symbol", map[string]any{
		"paths":        []string{"sample.go", "caller.go"},
		"include_body": true,
	})
	if isErr {
		t.Fatalf("find_symbol multi-file outline error: %s", txt)
	}
	if strings.Contains(txt, `"body":`) {
		t.Fatalf("expected body omitted in multi-file outline mode, got: %s", txt)
	}
	if !strings.Contains(txt, "include_body skipped") {
		t.Fatalf("expected skip note in multi-file outline mode, got: %s", txt)
	}

	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"paths": []string{"sample.go"},
	})
	if isErr {
		t.Fatalf("batch get_file_context error: %s", txt)
	}
	var bfctx search.BatchFileContextResponse
	if err := json.Unmarshal([]byte(txt), &bfctx); err != nil {
		t.Fatal(err)
	}
	if len(bfctx.Files) != 1 || bfctx.Files[0].StartLine != 1 || bfctx.Files[0].EndLine != 150 {
		t.Fatalf("expected batch get_file_context default clamp 1..150, got %+v", bfctx.Files)
	}

	// 11. Zero-query search_code file-listing / path_glob mode returns compact sorted paths.
	txt, isErr = callMCPToolRaw(t, srv, "search_code", map[string]any{
		"path_glob": "*caller*|*sample*",
	})
	if isErr {
		t.Fatalf("search_code path_glob error: %s", txt)
	}
	if !strings.Contains(txt, `"mode":"files"`) || !strings.Contains(txt, `"caller.go"`) || !strings.Contains(txt, `"sample.go"`) {
		t.Fatalf("expected files mode with caller.go and sample.go, got: %s", txt)
	}

	// 12. Per-client X-TreeDB-Code-Only and X-TreeDB-Profile HTTP headers scope tool exposure without mutating the shared 27-tool server.
	fullSrv := mcpserver.New(st, nil)
	doList := func(headerKey, headerVal string) (int, int) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(listReq)))
		req.Header.Set("Content-Type", "application/json")
		if headerKey != "" {
			req.Header.Set(headerKey, headerVal)
		}
		rec := httptest.NewRecorder()
		fullSrv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("ServeHTTP %s=%s status=%d body=%s", headerKey, headerVal, rec.Code, rec.Body.String())
		}
		var out struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return len(out.Result.Tools), rec.Body.Len()
	}
	if got, wire := doList("X-TreeDB-Code-Only", "1"); got != 6 || wire >= 6000 {
		t.Fatalf("expected 6 tools (<6000 B) with X-TreeDB-Code-Only: 1, got count=%d wire=%d B", got, wire)
	}
	if got, wire := doList("X-TreeDB-Profile", "code"); got != 6 || wire >= 6000 {
		t.Fatalf("expected 6 tools (<6000 B) with X-TreeDB-Profile: code, got count=%d wire=%d B", got, wire)
	}
	if got, wire := doList("X-TreeDB-Profile", "docs"); got != 6 || wire >= 6000 {
		t.Fatalf("expected 6 tools (<6000 B) with X-TreeDB-Profile: docs, got count=%d wire=%d B", got, wire)
	}
	if got, wire := doList("X-TreeDB-Profile", "review"); got != 10 || wire >= 8500 {
		t.Fatalf("expected 10 tools (<8500 B) with X-TreeDB-Profile: review, got count=%d wire=%d B", got, wire)
	}
	if got, wire := doList("", ""); got != 35 || wire >= 31000 {
		t.Fatalf("expected full server to remain at 35 tools (<31000 B) for normal clients, got count=%d wire=%d B", got, wire)
	}

	// Verify ?profile=review query param, multi-repo review wire budget (<9000 B),
	// non-widening guard, and dispatchToolInner rejection of disallowed tools.
	reqQ := httptest.NewRequest(http.MethodPost, "/mcp?profile=review", strings.NewReader(listReq))
	reqQ.Header.Set("Content-Type", "application/json")
	recQ := httptest.NewRecorder()
	srv.ServeHTTP(recQ, reqQ)
	if recQ.Code != http.StatusOK {
		t.Fatalf("HTTP ?profile=review returned %d: %s", recQ.Code, recQ.Body.String())
	}
	var envQ struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recQ.Body.Bytes(), &envQ); err != nil {
		t.Fatalf("unmarshal ?profile=review: %v", err)
	}
	if !strings.Contains(recQ.Body.String(), "locations 1, passage 2") {
		t.Error("missing phrase_search per-file caps in review tools/list")
	}
	if len(envQ.Result.Tools) != 10 || recQ.Body.Len() >= 8500 {
		t.Fatalf("expected 10 tools (<8500 B) with ?profile=review, got count=%d wire=%d B", len(envQ.Result.Tools), recQ.Body.Len())
	}

	reviewSrv := mcpserver.New(nil, nil)
	if err := reviewSrv.SetProfile(mcpserver.ProfileReview); err != nil {
		t.Fatalf("SetProfile(review): %v", err)
	}
	// Non-widening guard: ?profile=full cannot widen a ProfileReview server.
	reqWiden := httptest.NewRequest(http.MethodPost, "/mcp?profile=full", strings.NewReader(listReq))
	reqWiden.Header.Set("Content-Type", "application/json")
	recWiden := httptest.NewRecorder()
	reviewSrv.ServeHTTP(recWiden, reqWiden)
	var envWiden struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recWiden.Body.Bytes(), &envWiden); err != nil {
		t.Fatalf("unmarshal widen: %v", err)
	}
	if len(envWiden.Result.Tools) != 10 {
		t.Fatalf("expected non-widening guard to keep 10 review tools, got %d", len(envWiden.Result.Tools))
	}

	// Disallowed tools MUST be rejected by dispatchToolInner under ProfileReview.
	for _, blocked := range []string{"memory_retain", "compute_lease", "remove_repo"} {
		callReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, blocked)
		raw, err := reviewSrv.HandleMessage(context.Background(), []byte(callReq))
		if err != nil {
			t.Fatalf("HandleMessage(%s): %v", blocked, err)
		}
		if !strings.Contains(string(raw), "unavailable in review profile") {
			t.Fatalf("expected %s to be rejected under review profile, got: %s", blocked, string(raw))
		}
	}

	// Multi-repo ProfileReview wire budget (<9000 B, 11 tools including list_repos).
	multiReviewSrv, err := mcpserver.NewMulti([]mcpserver.RepoTarget{{Name: "demo", Store: st}}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	if err := multiReviewSrv.SetProfile(mcpserver.ProfileReview); err != nil {
		t.Fatalf("SetProfile(review) multi: %v", err)
	}
	rawMulti, err := multiReviewSrv.HandleMessage(context.Background(), []byte(listReq))
	if err != nil {
		t.Fatalf("multi HandleMessage: %v", err)
	}
	var envMulti struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawMulti, &envMulti); err != nil {
		t.Fatalf("unmarshal multi: %v", err)
	}
	for _, key := range []string{"view", "offset", "page_token", "max_bytes"} {
		if !strings.Contains(string(rawMulti), `"`+key+`"`) {
			t.Fatalf("review profile missing %s", key)
		}
	}
	t.Logf("multi review tools/list: %d B", len(rawMulti))
	if len(envMulti.Result.Tools) != 11 || len(rawMulti) >= 9000 {
		t.Fatalf("expected 11 multi-repo review tools (<9000 B), got count=%d wire=%d B", len(envMulti.Result.Tools), len(rawMulti))
	}
}

func runReviewGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var env []string
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		switch strings.ToUpper(kv[:eq]) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_NAMESPACE",
			"GIT_CONFIG",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT",
			"GIT_TERMINAL_PROMPT":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestMCPReviewContextAndBatchQueryRoundTrip(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runReviewGit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("engine.go", `package app

func ComputeTotal(a int) int {
	return helperOne(a)
}

func helperOne(a int) int { return a + 1 }
func helperTwo(a int) int { return a * 3 }
`)
	writeFile("caller.go", `package app

func HandleRequest(v int) int {
	return ComputeTotal(v)
}
`)
	writeFile("engine_test.go", `package app

import "testing"

func TestComputeTotal(t *testing.T) {
	if ComputeTotal(2) == 0 {
		t.Fatal("zero")
	}
}
`)
	runReviewGit(t, repoDir, "add", ".")
	runReviewGit(t, repoDir, "commit", "-m", "base")
	baseSHA := runReviewGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Retain two memories at baseSHA: one linked to changed file engine.go (will drift at headSHA)
	// and one linked to untouched caller.go (no drift at headSHA).
	memSvc := memory.NewService(st)
	if _, err := memSvc.Retain(ctx, memory.RetainInput{
		Kind:            "invariant",
		Title:           "ComputeTotal monotonicity invariant",
		Body:            "ComputeTotal must never return negative values for positive inputs.",
		LinkedPaths:     []string{"engine.go"},
		LinkedCommitSHA: baseSHA,
	}); err != nil {
		t.Fatalf("Retain engine.go memory: %v", err)
	}
	if _, err := memSvc.Retain(ctx, memory.RetainInput{
		Kind:            "gotcha",
		Title:           "HandleRequest caller assumption",
		Body:            "HandleRequest assumes ComputeTotal takes a single argument.",
		LinkedPaths:     []string{"caller.go"},
		LinkedCommitSHA: baseSHA,
	}); err != nil {
		t.Fatalf("Retain caller.go memory: %v", err)
	}

	// Create PR head commit changing ComputeTotal signature and callee without syncing TreeDB.
	runReviewGit(t, repoDir, "checkout", "-b", "feat/sig-change")
	writeFile("engine.go", `package app

func ComputeTotal(a int, factor int) int {
	return helperTwo(a) * factor
}

func helperOne(a int) int { return a + 1 }
func helperTwo(a int) int { return a * 3 }
`)
	runReviewGit(t, repoDir, "add", ".")
	runReviewGit(t, repoDir, "commit", "-m", "change ComputeTotal signature and callee")
	headSHA := runReviewGit(t, repoDir, "rev-parse", "HEAD")
	runReviewGit(t, repoDir, "checkout", "main")

	srv := mcpserver.New(st, nil)

	// 1. Direct MCP review_context call
	txt, isErr := callMCPToolRaw(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context error: %s", txt)
	}
	if strings.Contains(txt, "\n") {
		t.Fatalf("expected compact single-line JSON, got: %s", txt)
	}
	if !strings.Contains(txt, `"drift":false`) {
		t.Fatalf("expected drift:false in review_context output, got: %s", txt)
	}
	var rc search.ReviewContextResponse
	if err := json.Unmarshal([]byte(txt), &rc); err != nil {
		t.Fatalf("unmarshal review_context: %v\nraw=%s", err, txt)
	}
	if rc.Snapshot == nil || rc.Snapshot.VerifiedCommit != headSHA || rc.Snapshot.BaseCommit != baseSHA || rc.Snapshot.Drift {
		t.Fatalf("unexpected snapshot: %+v", rc.Snapshot)
	}
	if len(rc.ChangedFiles) != 1 || rc.ChangedFiles[0].Path != "engine.go" || rc.ChangedFiles[0].Status != "M" {
		t.Fatalf("unexpected changed_files: %+v", rc.ChangedFiles)
	}
	if len(rc.ChangedSymbols) != 1 || rc.ChangedSymbols[0].Name != "ComputeTotal" || !rc.ChangedSymbols[0].SignatureChanged {
		t.Fatalf("unexpected changed_symbols: %+v", rc.ChangedSymbols)
	}
	if rc.Impact == nil || len(rc.Impact.UntouchedCallers) != 1 || rc.Impact.UntouchedCallers[0].Path != "caller.go" {
		t.Fatalf("unexpected impact untouched_callers: %+v", rc.Impact)
	}
	if len(rc.Impact.UntouchedTestFiles) != 1 || rc.Impact.UntouchedTestFiles[0] != "engine_test.go" {
		t.Fatalf("unexpected impact untouched_test_files: %+v", rc.Impact)
	}
	if len(rc.Memories) != 2 {
		t.Fatalf("expected 2 enriched memories (changed engine.go + untouched caller.go), got %d: %+v", len(rc.Memories), rc.Memories)
	}
	// Paged calls share the same real overlay, memory enrichment and JSON decoder.
	for view, marker := range map[string]string{
		"outline": `"stale_memories":1`, "symbols": `"head_sig"`, "tests": "engine_test.go",
		"callers": "caller.go", "memories": "ComputeTotal monotonicity invariant",
	} {
		raw, failed := callMCPToolRaw(t, srv, "review_context", map[string]any{"base_ref": baseSHA, "ref": headSHA, "view": view})
		if failed || len(raw) > 16384 || !strings.Contains(raw, marker) || !strings.Contains(raw, headSHA) || !strings.Contains(raw, baseSHA) {
			t.Fatalf("view %s: %s", view, raw)
		}
		if view == "outline" && (strings.Contains(raw, `"head_sig"`) || strings.Contains(raw, `"untouched_callers"`)) {
			t.Fatalf("outline leaked detail: %s", raw)
		}
	}
	for _, bad := range []map[string]any{{"ref": "HEAD", "base_ref": baseSHA, "view": "outline"}, {"ref": headSHA, "base_ref": baseSHA, "view": "unknown"}, {"ref": headSHA, "base_ref": baseSHA, "view": "symbols", "offset": 1}, {"ref": headSHA, "base_ref": baseSHA, "view": "symbols", "offset": -1}, {"ref": headSHA, "base_ref": baseSHA, "page_token": "abc"}} {
		if raw, failed := callMCPToolRaw(t, srv, "review_context", bad); !failed {
			t.Fatalf("accepted %v: %s", bad, raw)
		}
	}
	var sawDriftedEngineMem, sawCallerMem bool
	for _, m := range rc.Memories {
		if m.Title == "ComputeTotal monotonicity invariant" {
			sawDriftedEngineMem = true
			if !m.StaleCodeWarning || len(m.ChangedPaths) != 1 || m.ChangedPaths[0] != "engine.go" || m.CheckedCommitSHA != headSHA {
				t.Fatalf("expected stale_code_warning+changed_paths=[engine.go] checked against %s, got %+v", headSHA, m)
			}
		}
		if m.Title == "HandleRequest caller assumption" {
			sawCallerMem = true
			if m.StaleCodeWarning || m.CheckedCommitSHA != headSHA {
				t.Fatalf("expected non-drifted caller.go memory checked against %s, got %+v", headSHA, m)
			}
		}
	}
	if !sawDriftedEngineMem || !sawCallerMem {
		t.Fatalf("missing expected memories (engine=%v caller=%v): %+v", sawDriftedEngineMem, sawCallerMem, rc.Memories)
	}

	// 2. include_memory=false omits memories
	txtNoMem, isErr := callMCPToolRaw(t, srv, "review_context", map[string]any{
		"ref":            headSHA,
		"include_memory": false,
	})
	if isErr {
		t.Fatalf("review_context(include_memory=false) error: %s", txtNoMem)
	}
	if strings.Contains(txtNoMem, `"memories"`) {
		t.Fatalf("expected memories omitted when include_memory=false, got: %s", txtNoMem)
	}

	// 3. Fail-closed on missing ref
	if _, isErr = callMCPToolRaw(t, srv, "review_context", map[string]any{}); !isErr {
		t.Fatalf("expected fail-closed error when ref is omitted")
	}

	// 4. batch_query round-trip inheriting shared top-level ref
	batchTxt, isErr := callMCPToolRaw(t, srv, "batch_query", map[string]any{
		"ref": headSHA,
		"queries": []map[string]any{
			{
				"id":        "rc",
				"tool":      "review_context",
				"arguments": map[string]any{"base_ref": baseSHA},
			},
		},
	})
	if isErr {
		t.Fatalf("batch_query(review_context) error: %s", batchTxt)
	}
	var batchResp struct {
		Count   int `json:"count"`
		OKCount int `json:"ok_count"`
		Results []struct {
			ID     string                       `json:"id"`
			Tool   string                       `json:"tool"`
			OK     bool                         `json:"ok"`
			Error  string                       `json:"error"`
			Result search.ReviewContextResponse `json:"result"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(batchTxt), &batchResp); err != nil {
		t.Fatalf("unmarshal batch_query: %v\nraw=%s", err, batchTxt)
	}
	if batchResp.Count != 1 || batchResp.OKCount != 1 || len(batchResp.Results) != 1 || !batchResp.Results[0].OK {
		t.Fatalf("unexpected batch_query result: %+v", batchResp)
	}
	if batchResp.Results[0].Result.Snapshot == nil || batchResp.Results[0].Result.Snapshot.VerifiedCommit != headSHA {
		t.Fatalf("expected batch_query review_context verified_commit=%s, got %+v", headSHA, batchResp.Results[0].Result.Snapshot)
	}
	if len(batchResp.Results[0].Result.Memories) != 2 {
		t.Fatalf("expected 2 memories in batch_query review_context, got %+v", batchResp.Results[0].Result.Memories)
	}

	// 5. Reject `repos` directly in review_context and in batch_query subquery arguments.
	if errTxt, isErr := callMCPToolRaw(t, srv, "review_context", map[string]any{
		"repos": []string{"org/repo"},
		"ref":   headSHA,
	}); !isErr || !strings.Contains(errTxt, "singular 'repo'") {
		t.Fatalf("expected review_context to reject 'repos', got isErr=%v txt=%s", isErr, errTxt)
	}

	// 6. Reject multi-repo batch_query default `repos` for single-repo review_context without explicit subquery `repo`.
	if errTxt, isErr := callMCPToolRaw(t, srv, "batch_query", map[string]any{
		"repos": []string{"org/repoA", "org/repoB"},
		"ref":   headSHA,
		"queries": []map[string]any{
			{
				"id":        "rc_ambig",
				"tool":      "review_context",
				"arguments": map[string]any{},
			},
		},
	}); !isErr || !strings.Contains(errTxt, "arguments.repo") {
		t.Fatalf("expected batch_query to reject multi-repo default for review_context without explicit repo, got isErr=%v txt=%s", isErr, errTxt)
	}

	// 7. Subquery `arguments.repos` inside batch_query must fail the subquery rather than silently falling back to default repo.
	subReposTxt, isErr := callMCPToolRaw(t, srv, "batch_query", map[string]any{
		"ref": headSHA,
		"queries": []map[string]any{
			{
				"id":   "rc_sub_repos",
				"tool": "review_context",
				"arguments": map[string]any{
					"repos": []string{"org/repoB"},
				},
			},
		},
	})
	if isErr {
		t.Fatalf("expected batch_query wrapper to return per-subquery error, got top-level error: %s", subReposTxt)
	}
	if !strings.Contains(subReposTxt, "singular 'repo'") {
		t.Fatalf("expected subquery error rejecting 'repos', got: %s", subReposTxt)
	}
}

func BenchmarkMCPToolsListAndWireCompaction(b *testing.B) {
	ctx := context.Background()
	listReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)

	b.Run("tools_list_full_27", func(b *testing.B) {
		srv := mcpserver.New(nil, nil)
		var nBytes int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			raw, err := srv.HandleMessage(ctx, listReq)
			if err != nil {
				b.Fatal(err)
			}
			nBytes = len(raw)
		}
		b.ReportMetric(float64(nBytes), "wire_bytes")
	})

	b.Run("tools_list_code_only_6", func(b *testing.B) {
		srv := mcpserver.New(nil, nil)
		srv.SetCodeOnly(true)
		var nBytes int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			raw, err := srv.HandleMessage(ctx, listReq)
			if err != nil {
				b.Fatal(err)
			}
			nBytes = len(raw)
		}
		b.ReportMetric(float64(nBytes), "wire_bytes")
	})

	b.Run("tools_list_docs_5", func(b *testing.B) {
		srv := mcpserver.New(nil, nil)
		_ = srv.SetProfile(mcpserver.ProfileDocs)
		var nBytes int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			raw, err := srv.HandleMessage(ctx, listReq)
			if err != nil {
				b.Fatal(err)
			}
			nBytes = len(raw)
		}
		b.ReportMetric(float64(nBytes), "wire_bytes")
	})

	b.Run("initialize_code_only", func(b *testing.B) {
		srv := mcpserver.New(nil, nil)
		srv.SetCodeOnly(true)
		initReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
		var nBytes int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			raw, err := srv.HandleMessage(ctx, initReq)
			if err != nil {
				b.Fatal(err)
			}
			nBytes = len(raw)
		}
		b.ReportMetric(float64(nBytes), "wire_bytes")
	})
}
