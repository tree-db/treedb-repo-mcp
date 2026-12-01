package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func postMCP(t *testing.T, client *http.Client, url string, payload any) map[string]any {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", url, resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode response %q: %v", string(raw), err)
	}
	return out
}

func TestDaemonRealtimeWatchAndMCPTransports(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "intro.md"), []byte("# Intro\n\nInitial photon waveguide note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", repoDir, "init", "-q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, string(out))
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.SocketPath = config.DefaultSocketPath(t.TempDir(), "mcp.sock", "")
	t.Cleanup(func() { _ = os.Remove(cfg.SocketPath) })
	cfg.DisableGitHub = true
	cfg.WatchDebounce = 150 * time.Millisecond
	cfg.MaintainInterval = 0

	// Pick an ephemeral localhost port for Streamable HTTP test
	tmpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.HTTPAddr = tmpLn.Addr().String()
	_ = tmpLn.Close()

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	waitBG := d.StartBackgroundSync(ctx)
	srv := mcpserver.New(st, d)

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- d.Serve(ctx, srv)
	}()

	// Wait for HTTP /health to become ready
	httpURL := "http://" + cfg.HTTPAddr
	httpClient := &http.Client{Timeout: 5 * time.Second}
	ready := false
	for i := 0; i < 40; i++ {
		if resp, err := httpClient.Get(httpURL + "/health"); err == nil && resp.StatusCode == http.StatusOK {
			_ = resp.Body.Close()
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("daemon HTTP server did not become ready at %s", httpURL)
	}

	// 1. Test Streamable HTTP MCP: initialize, tools/list, status, search_code
	initResp := postMCP(t, httpClient, httpURL+"/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if initResp["error"] != nil {
		t.Fatalf("initialize error: %+v", initResp)
	}
	initResult, _ := initResp["result"].(map[string]any)
	if instr, _ := initResult["instructions"].(string); strings.TrimSpace(instr) == "" {
		t.Fatalf("expected non-empty MCP initialize instructions, got %+v", initResult)
	}

	listResp := postMCP(t, httpClient, httpURL+"/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 22 {
		t.Fatalf("expected 22 MCP tools, got %d", len(tools))
	}
	foundCodeGraph := false
	for _, rawTool := range tools {
		tool := rawTool.(map[string]any)
		name := tool["name"].(string)
		if name == "code_graph" {
			foundCodeGraph = true
		}
		if name == "search" || name == "search_code" || name == "search_github" {
			props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
			vm, ok := props["vector_mode"].(map[string]any)
			if !ok {
				t.Fatalf("tool %q missing vector_mode schema property", name)
			}
			rawEnum, _ := json.Marshal(vm["enum"])
			if string(rawEnum) != `["quantized_rerank","exact"]` {
				t.Fatalf("tool %q unexpected vector_mode enum: %s", name, string(rawEnum))
			}
			fz, ok := props["fuzzy"].(map[string]any)
			if !ok {
				t.Fatalf("tool %q missing fuzzy schema property", name)
			}
			rawFzEnum, _ := json.Marshal(fz["enum"])
			if string(rawFzEnum) != `["auto","off","variants"]` {
				t.Fatalf("tool %q unexpected fuzzy enum: %s", name, string(rawFzEnum))
			}
		}
	}
	if !foundCodeGraph {
		t.Fatalf("expected code_graph tool in tools/list")
	}

	// 2. Test Stdio proxy over Unix socket (initialize + notification + search_code)
	stdioIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":10,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"photon waveguide"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"status","arguments":{}}}`,
	}, "\n") + "\n"
	var stdioOut bytes.Buffer
	if err := mcpserver.RunStdioProxy(ctx, cfg.SocketPath, nil, strings.NewReader(stdioIn), &stdioOut); err != nil {
		t.Fatalf("RunStdioProxy: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdioOut.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses (notification produces none), got %d:\n%s", len(lines), stdioOut.String())
	}
	if !strings.Contains(lines[1], "intro.md") {
		t.Fatalf("expected intro.md hit in stdio proxy search_code response: %s", lines[1])
	}
	if !strings.Contains(lines[2], "stale_postings") || !strings.Contains(lines[2], "root_generation") {
		t.Fatalf("expected O(1) stale_postings and root_generation in MCP status response: %s", lines[2])
	}
	if strings.Contains(lines[2], "encoded_bytes") {
		t.Fatalf("expected full-scan encoded_bytes removed from MCP status response: %s", lines[2])
	}

	// 3. Realtime fsnotify proof: create a brand-new markdown file -> poll MCP search_code
	liveFile := filepath.Join(repoDir, "realtime_note.md")
	if err := os.WriteFile(liveFile, []byte("# Realtime\n\nUnique token zirkonium_quasiparticle_9981 appeared.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	foundLive := false
	for i := 0; i < 40; i++ {
		callResp := postMCP(t, httpClient, httpURL+"/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      20 + i,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "search_code",
				"arguments": map[string]any{"query": "zirkonium_quasiparticle_9981"},
			},
		})
		raw, _ := json.Marshal(callResp)
		if strings.Contains(string(raw), "realtime_note.md") {
			foundLive = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !foundLive {
		t.Fatalf("fsnotify realtime sync did not index realtime_note.md within timeout")
	}

	// Delete the file -> verify fsnotify removes it cleanly
	if err := os.Remove(liveFile); err != nil {
		t.Fatal(err)
	}
	removedLive := false
	for i := 0; i < 40; i++ {
		callResp := postMCP(t, httpClient, httpURL+"/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      100 + i,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "search_code",
				"arguments": map[string]any{"query": "zirkonium_quasiparticle_9981"},
			},
		})
		raw, _ := json.Marshal(callResp)
		if !strings.Contains(string(raw), "realtime_note.md") {
			removedLive = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !removedLive {
		t.Fatalf("fsnotify realtime sync did not remove deleted realtime_note.md within timeout")
	}

	cancel()
	if err := <-serveDone; err != nil {
		t.Fatalf("daemon Serve returned error: %v", err)
	}
	waitBG()
}

func TestDaemonStatusStorageCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "a.md"), []byte("# A\n\nInitial content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	d, err := daemon.New(st, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("first TriggerSync: %v", err)
	}
	s1 := d.Status()
	if len(s1.Collections) == 0 || s1.Collections[0].LiveDocuments != 1 {
		t.Fatalf("expected 1 live repo doc, got %+v", s1.Collections)
	}
	// Mutating returned slice must not corrupt cached snapshot.
	s1.Collections[0].LiveDocuments = 999
	s1Again := d.Status()
	if s1Again.Collections[0].LiveDocuments != 1 {
		t.Fatalf("cached status slice was mutated by caller: %+v", s1Again.Collections)
	}

	// Adding a second file via TriggerSync must invalidate the storage cache.
	if err := os.WriteFile(filepath.Join(repoDir, "b.md"), []byte("# B\n\nSecond file content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("second TriggerSync: %v", err)
	}
	s2 := d.Status()
	if s2.Collections[0].LiveDocuments != 2 {
		t.Fatalf("expected 2 live repo docs after write invalidated cache, got %+v", s2.Collections)
	}

	// A failing sync (e.g. partial writes before error) must also invalidate the cached snapshot.
	// Simulate a partial commit directly in repo_chunks followed by a canceled/failing TriggerSync.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.TriggerSync(canceledCtx, true, false, false); err == nil {
		t.Fatalf("expected canceled TriggerSync to fail")
	}
	if err := os.WriteFile(filepath.Join(repoDir, "c.md"), []byte("# C\n\nThird file.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("third TriggerSync: %v", err)
	}
	s3 := d.Status()
	if s3.Collections[0].LiveDocuments != 3 {
		t.Fatalf("expected 3 live repo docs after recovery, got %+v", s3.Collections)
	}
	if s3.DiskUsageBytes <= 0 {
		t.Fatalf("expected positive cached DiskUsageBytes, got %d", s3.DiskUsageBytes)
	}

	// Delete a file, sync, and verify StalePostings & DeletedDocuments reflect O(1) TextIndexStatus,
	// then maintain and verify StalePostings clears and RootGeneration advances.
	if err := os.Remove(filepath.Join(repoDir, "c.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("delete TriggerSync: %v", err)
	}
	sDel := d.Status()
	if sDel.Collections[0].LiveDocuments != 2 || sDel.Collections[0].DeletedDocuments == 0 || sDel.Collections[0].StalePostings == 0 {
		t.Fatalf("expected O(1) deleted/stale counts after delete, got %+v", sDel.Collections[0])
	}
	genBefore := sDel.Collections[0].RootGeneration
	if _, err := d.TriggerSync(ctx, false, false, true); err != nil {
		t.Fatalf("maintain TriggerSync: %v", err)
	}
	sMaint := d.Status()
	if sMaint.Collections[0].LiveDocuments != 2 || sMaint.Collections[0].DeletedDocuments != 0 || sMaint.Collections[0].MicroPostingBlocks != 0 || sMaint.Collections[0].StalePostings != 0 || sMaint.Collections[0].SealedPostingBlocks == 0 || sMaint.Collections[0].RootGeneration <= genBefore {
		t.Fatalf("expected sealed O(1) counts and advanced root_generation (>%d) after maintain, got %+v", genBefore, sMaint.Collections[0])
	}
}

func TestToolsListModeDefaultMatchesEmbedderState(t *testing.T) {
	ctx := context.Background()

	check := func(t *testing.T, withEmbedder bool, wantSubstr string) {
		t.Helper()
		repoDir := t.TempDir()
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "data")
		cfg.DisableGitHub = true
		if withEmbedder {
			cfg.Embedding = config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 16,
			}
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		srv := mcpserver.New(st, nil)
		raw, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		var resp map[string]any
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatal(err)
		}
		tools := resp["result"].(map[string]any)["tools"].([]any)
		checked := 0
		for _, rawTool := range tools {
			tool := rawTool.(map[string]any)
			name := tool["name"].(string)
			if name != "search" && name != "search_code" && name != "search_github" {
				continue
			}
			checked++
			props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
			modeProp := props["mode"].(map[string]any)
			desc, _ := modeProp["description"].(string)
			if !strings.Contains(desc, wantSubstr) {
				t.Fatalf("withEmbedder=%v tool=%s: mode.description=%q does not contain %q", withEmbedder, name, desc, wantSubstr)
			}
		}
		if checked != 3 {
			t.Fatalf("expected 3 search tools checked, got %d", checked)
		}
	}

	t.Run("lexical_only", func(t *testing.T) {
		check(t, false, "(default: lexical; hybrid/vector require configured embeddings)")
	})
	t.Run("embedder_enabled", func(t *testing.T) {
		check(t, true, "(default: hybrid; lexical/hybrid/vector available)")
	})
}

func TestMCPResponseModeSchemaAndPassageDispatch(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("package demo\n\n")
	for i := 0; i < 8; i++ {
		sb.WriteString("// unrelated block comment padding lines for passage testing.\nfunc pad() {}\n\n")
	}
	sb.WriteString("func targetPassageMarker() string {\n\treturn \"focused\"\n}\n")
	if err := os.WriteFile(filepath.Join(repoDir, "demo.go"), []byte(sb.String()), 0o644); err != nil {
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
	// Verify schema exposes response_mode + max_passage_runes on search, search_code, search_github.
	rawList, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	var listResp map[string]any
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, rawTool := range listResp["result"].(map[string]any)["tools"].([]any) {
		tool := rawTool.(map[string]any)
		name := tool["name"].(string)
		if name != "search" && name != "search_code" && name != "search_github" {
			continue
		}
		found++
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if _, ok := props["response_mode"]; !ok {
			t.Fatalf("tool %s missing response_mode schema property", name)
		}
		if _, ok := props["max_passage_runes"]; !ok {
			t.Fatalf("tool %s missing max_passage_runes schema property", name)
		}
		if name == "search" || name == "search_code" {
			if _, ok := props["dedupe_content"]; !ok {
				t.Fatalf("tool %s missing dedupe_content schema property", name)
			}
		}
	}
	if found != 3 {
		t.Fatalf("expected 3 tools checked, got %d", found)
	}

	// Verify dispatch with response_mode="passage" returns passage & passage_start_line without snippet/body.
	rawCall, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"targetPassageMarker","response_mode":"passage","max_passage_runes":220}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var callResp map[string]any
	if err := json.Unmarshal(rawCall, &callResp); err != nil {
		t.Fatal(err)
	}
	text := callResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, `"passage"`) || !strings.Contains(text, `"passage_start_line"`) {
		t.Fatalf("expected passage fields in MCP output: %s", text)
	}
	if strings.Contains(text, `"snippet"`) || strings.Contains(text, `"body"`) {
		t.Fatalf("expected snippet/body omitted in MCP passage output: %s", text)
	}

	// Verify invalid response_mode surfaces MCP isError=true cleanly.
	rawErrCall, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"targetPassageMarker","response_mode":"invalid_mode"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var errResp map[string]any
	if err := json.Unmarshal(rawErrCall, &errResp); err != nil {
		t.Fatal(err)
	}
	if isErr, _ := errResp["result"].(map[string]any)["isError"].(bool); !isErr {
		t.Fatalf("expected isError=true for invalid response_mode, got %s", string(rawErrCall))
	}
}

func TestMCPFindSymbolSchemaAndDispatch(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "vmscan.h"), []byte("extern int shrink_folio_list(int n);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "vmscan.c"), []byte("int shrink_folio_list(int n) {\n\treturn n + 1;\n}\n"), 0o644); err != nil {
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
	rawList, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	var listResp map[string]any
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rawTool := range listResp["result"].(map[string]any)["tools"].([]any) {
		tool := rawTool.(map[string]any)
		if tool["name"].(string) != "find_symbol" {
			continue
		}
		found = true
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		for _, k := range []string{"name", "kind", "lang", "top_dir", "defs_only", "top_k"} {
			if _, ok := props[k]; !ok {
				t.Fatalf("find_symbol schema missing property %q", k)
			}
		}
	}
	if !found {
		t.Fatalf("find_symbol tool not found in tools/list")
	}

	rawCall, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"find_symbol","arguments":{"name":"shrink_folio_list","defs_only":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var callResp map[string]any
	if err := json.Unmarshal(rawCall, &callResp); err != nil {
		t.Fatal(err)
	}
	text := callResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, `"vmscan.c"`) || strings.Contains(text, `"vmscan.h"`) {
		t.Fatalf("expected only vmscan.c definition in defs_only find_symbol output, got:\n%s", text)
	}

	rawErrCall, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"find_symbol","arguments":{"name":"   "}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var errResp map[string]any
	if err := json.Unmarshal(rawErrCall, &errResp); err != nil {
		t.Fatal(err)
	}
	if isErr, _ := errResp["result"].(map[string]any)["isError"].(bool); !isErr {
		t.Fatalf("expected isError=true for empty find_symbol name, got %s", string(rawErrCall))
	}
}

func TestServerReusesDaemonEngine(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0
	cfg.MaintainInterval = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	srv := mcpserver.New(st, d)
	if srv.Engine() != d.Engine() {
		t.Fatalf("expected mcpserver.New to reuse daemon.Engine() (%p), got %p", d.Engine(), srv.Engine())
	}

	// Read-only / nil-controller server still initializes its own engine.
	roSrv := mcpserver.New(st, nil)
	if roSrv.Engine() == nil || roSrv.Engine() == d.Engine() {
		t.Fatalf("expected standalone engine for nil ctrl, got %p (daemon=%p)", roSrv.Engine(), d.Engine())
	}
}
