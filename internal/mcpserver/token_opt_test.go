package mcpserver_test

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
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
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

	// 9. Compact full 33-tool schema (<30000 B) and SetCodeOnly(true) (6 tools, <6000 B).
	listReq := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	fullResp, err := srv.HandleMessage(ctx, []byte(listReq))
	if err != nil {
		t.Fatalf("tools/list full: %v", err)
	}
	t.Logf("wire tools/list full (33 tools): %d B", len(fullResp))
	if len(fullResp) >= 30000 {
		t.Fatalf("expected compact full tools/list <30000 B, got %d B", len(fullResp))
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
	if _, isErr = callMCPToolRaw(t, srv, "memory_recall", map[string]any{}); !isErr {
		t.Fatalf("expected memory_recall to be rejected in code-only mode")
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
	for _, banned := range []string{"find_symbol", "code_graph", "search_github", "memory_recall"} {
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
	if got, wire := doList("", ""); got != 33 || wire >= 30000 {
		t.Fatalf("expected full server to remain at 33 tools (<30000 B) for normal clients, got count=%d wire=%d B", got, wire)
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
