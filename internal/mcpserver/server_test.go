package mcpserver_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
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
	if len(tools) != 34 {
		t.Fatalf("expected 34 MCP tools, got %d", len(tools))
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

type swappingRuntimeController struct {
	mu  sync.RWMutex
	st  *store.Store
	eng *search.Engine
	mem *memory.Service
}

func (c *swappingRuntimeController) Status() daemon.StatusReport {
	c.mu.RLock()
	st := c.st
	c.mu.RUnlock()
	return daemon.BuildStatusReport(st, nil)
}

func (c *swappingRuntimeController) TriggerSync(context.Context, bool, bool, bool) (daemon.SyncResult, error) {
	return daemon.SyncResult{}, nil
}

func (c *swappingRuntimeController) Store() *store.Store {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.st
}

func (c *swappingRuntimeController) Engine() *search.Engine {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.eng
}

func (c *swappingRuntimeController) Memory() *memory.Service {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mem
}

func (c *swappingRuntimeController) Swap(st *store.Store) {
	c.mu.Lock()
	c.st = st
	c.eng = search.NewEngine(st)
	c.mem = memory.NewService(st)
	c.mu.Unlock()
}

func TestMCPServerTracksSwappedControllerRuntime(t *testing.T) {
	ctx := context.Background()
	makeSyncedStore := func(fileName, body string) *store.Store {
		t.Helper()
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, fileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		return st
	}

	st1 := makeSyncedStore("one.go", "package one\nfunc FirstRuntimeToken() {}\n")
	defer st1.Close()
	st2 := makeSyncedStore("two.go", "package two\nfunc SwappedRuntimeToken() {}\n")
	defer st2.Close()

	ctrl := &swappingRuntimeController{
		st:  st1,
		eng: search.NewEngine(st1),
		mem: memory.NewService(st1),
	}
	srv := mcpserver.New(st1, ctrl)

	ctrl.Swap(st2)
	if srv.Engine() != ctrl.Engine() {
		t.Fatalf("expected Server.Engine() to dynamically return swapped engine")
	}
	rawCall, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"SwappedRuntimeToken"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCall), "two.go") {
		t.Fatalf("expected search_code on swapped runtime to hit two.go, got %s", string(rawCall))
	}
}

func callMCPToolRaw(t *testing.T, srv *mcpserver.Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := srv.HandleMessage(context.Background(), payload)
	if err != nil {
		t.Fatalf("HandleMessage(%s): %v", name, err)
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode %s response: %v\nraw=%s", name, err, string(raw))
	}
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error for %s: %+v", name, resp.Error)
	}
	if len(resp.Result.Content) == 0 {
		t.Fatalf("empty content for %s", name)
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestMCPBatchGetFileContextSchemasValidationAndOverlay(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")

	if err := os.WriteFile(filepath.Join(repoDir, "alpha.go"), []byte("package demo\n\nfunc Alpha() int {\n\treturn 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "remove_me.go"), []byte("package demo\n\nfunc RemoveMe() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var multiBuf strings.Builder
	for i := 1; i <= 140; i++ {
		fmt.Fprintf(&multiBuf, "line_%03d: detailed content payload padding line for multi-chunk stitching verification\n", i)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "multi.md"), []byte(multiBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.ChunkSizeRunes = 900
	cfg.ChunkOverlapRunes = 150
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Create a branch commit modifying/adding/deleting files without syncing base DB.
	runGit("checkout", "-b", "feat/batch")
	if err := os.WriteFile(filepath.Join(repoDir, "branch_only.go"), []byte("package demo\n\nfunc BranchOnly() string { return \"feat_batch_marker\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("rm", "-q", "remove_me.go")
	runGit("add", ".")
	runGit("commit", "-m", "feat")
	featSHA := runGit("rev-parse", "HEAD")
	runGit("checkout", "main")

	srv := mcpserver.New(st, nil)

	// 1. Verify register_repo & get_file_context schemas in tools/list.
	rawList, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	var listResp map[string]any
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		t.Fatal(err)
	}
	foundReg, foundCtx := false, false
	for _, rawTool := range listResp["result"].(map[string]any)["tools"].([]any) {
		tool := rawTool.(map[string]any)
		schema := tool["inputSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		switch tool["name"].(string) {
		case "register_repo":
			foundReg = true
			if _, ok := props["aliases"]; !ok {
				t.Fatal("register_repo schema missing aliases")
			}
			if _, ok := props["include_extensions"]; !ok {
				t.Fatal("register_repo schema missing include_extensions")
			}
		case "get_file_context":
			foundCtx = true
			if req, hasReq := schema["required"]; hasReq && len(req.([]any)) > 0 {
				t.Fatalf("get_file_context schema must not require path, got required=%v", req)
			}
			pathsProp, ok := props["paths"].(map[string]any)
			if !ok {
				t.Fatal("get_file_context schema missing paths")
			}
			if maxItems, _ := pathsProp["maxItems"].(float64); int(maxItems) != 16 {
				t.Fatalf("expected paths maxItems=16, got %v", pathsProp["maxItems"])
			}
			itemsProp, ok := pathsProp["items"].(map[string]any)
			if !ok {
				t.Fatal("get_file_context schema missing paths.items")
			}
			oneOf, ok := itemsProp["oneOf"].([]any)
			if !ok || len(oneOf) != 2 {
				t.Fatalf("expected paths.items.oneOf with 2 variants, got %+v", itemsProp["oneOf"])
			}
			sawString, sawObject := false, false
			for _, rawOpt := range oneOf {
				opt, _ := rawOpt.(map[string]any)
				switch opt["type"] {
				case "string":
					sawString = true
				case "object":
					sawObject = true
				}
			}
			if !sawString || !sawObject {
				t.Fatalf("expected paths.items.oneOf to include string and object, got %+v", oneOf)
			}
		}
	}
	if !foundReg || !foundCtx {
		t.Fatalf("missing tools in tools/list: reg=%v ctx=%v", foundReg, foundCtx)
	}

	// 2. Single-path backward compatibility.
	txt, isErr := callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"path": "alpha.go",
	})
	if isErr {
		t.Fatalf("single-path get_file_context error: %s", txt)
	}
	var singleResp search.FileContextResponse
	if err := json.Unmarshal([]byte(txt), &singleResp); err != nil {
		t.Fatal(err)
	}
	if singleResp.Status != "indexed" || len(singleResp.Chunks) != 1 || !strings.Contains(singleResp.Chunks[0].Body, "func Alpha") {
		t.Fatalf("unexpected single-path FileContextResponse: %+v", singleResp)
	}

	// 3. Batch paths validation errors (fail closed).
	for _, tc := range []struct {
		name    string
		args    map[string]any
		wantSub string
	}{
		{
			name:    "mutually_exclusive",
			args:    map[string]any{"path": "alpha.go", "paths": []map[string]any{{"path": "multi.md"}}},
			wantSub: "mutually exclusive",
		},
		{
			name:    "neither_provided",
			args:    map[string]any{},
			wantSub: "required",
		},
		{
			name:    "empty_paths_slice",
			args:    map[string]any{"paths": []map[string]any{}},
			wantSub: "required",
		},
		{
			name:    "empty_item_path_with_index",
			args:    map[string]any{"paths": []map[string]any{{"path": "alpha.go"}, {"path": "   "}}},
			wantSub: "paths[1].path",
		},
		{
			name:    "empty_string_item_with_index",
			args:    map[string]any{"paths": []string{"alpha.go", ""}},
			wantSub: "paths[1].path is required",
		},
		{
			name:    "whitespace_string_item",
			args:    map[string]any{"paths": []string{"   "}},
			wantSub: "paths[0].path is required",
		},
		{
			name:    "null_item",
			args:    map[string]any{"paths": []any{"alpha.go", nil}},
			wantSub: "null",
		},
		{
			name:    "invalid_type_number",
			args:    map[string]any{"paths": []any{123}},
			wantSub: "string or object",
		},
		{
			name:    "invalid_type_bool",
			args:    map[string]any{"paths": []any{true}},
			wantSub: "string or object",
		},
		{
			name:    "invalid_type_array",
			args:    map[string]any{"paths": []any{[]string{"alpha.go"}}},
			wantSub: "string or object",
		},
		{
			name: "exceeds_16",
			args: func() map[string]any {
				items := make([]map[string]any, 17)
				for i := range items {
					items[i] = map[string]any{"path": "alpha.go"}
				}
				return map[string]any{"paths": items}
			}(),
			wantSub: "16",
		},
		{
			name:    "bad_ref_upfront",
			args:    map[string]any{"ref": "nonexistent_ref_xyz", "paths": []map[string]any{{"path": "alpha.go"}}},
			wantSub: "commit-pinned ref failed closed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, isErr := callMCPToolRaw(t, srv, "get_file_context", tc.args)
			if !isErr || !strings.Contains(out, tc.wantSub) {
				t.Fatalf("%s: expected isError=true containing %q, got isErr=%v out=%q", tc.name, tc.wantSub, isErr, out)
			}
		})
	}

	// 4. Batch paths without ref: valid files + missing sibling + multi-chunk overlap stitching.
	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"paths": []map[string]any{
			{"path": "alpha.go", "chunk_ordinal": 0},
			{"path": "multi.md"},
			{"path": "does_not_exist.go"},
		},
	})
	if isErr {
		t.Fatalf("batch get_file_context failed: %s", txt)
	}
	var batchResp search.BatchFileContextResponse
	if err := json.Unmarshal([]byte(txt), &batchResp); err != nil {
		t.Fatal(err)
	}
	if len(batchResp.Files) != 3 {
		t.Fatalf("expected 3 files, got %d", len(batchResp.Files))
	}
	f0 := batchResp.Files[0]
	if f0.Error != "" || f0.StartLine != 1 || f0.TotalLines < 5 || f0.ChunkOrdinal == nil || *f0.ChunkOrdinal != 0 || !strings.Contains(f0.Content, "func Alpha") {
		t.Fatalf("unexpected files[0]: %+v", f0)
	}
	f1 := batchResp.Files[1]
	if f1.Error != "" || f1.StartLine != 1 || f1.TotalLines != 140 || f1.EndLine != 140 {
		t.Fatalf("unexpected multi.md batch item: start=%d end=%d total=%d err=%q", f1.StartLine, f1.EndLine, f1.TotalLines, f1.Error)
	}
	if strings.Count(f1.Content, "line_020:") != 1 || strings.Count(f1.Content, "line_140:") != 1 {
		t.Fatalf("expected overlap-deduplicated multi.md content, got count(line_020)=%d count(line_140)=%d",
			strings.Count(f1.Content, "line_020:"), strings.Count(f1.Content, "line_140:"))
	}
	f2 := batchResp.Files[2]
	if f2.Error == "" || f2.Content != "" {
		t.Fatalf("expected per-item error for missing sibling file, got %+v", f2)
	}

	// 5. Commit-pinned batch paths under single overlay ref=featSHA.
	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"ref": featSHA,
		"paths": []map[string]any{
			{"path": "alpha.go"},
			{"path": "branch_only.go"},
			{"path": "remove_me.go"},
		},
	})
	if isErr {
		t.Fatalf("commit-pinned batch get_file_context failed: %s", txt)
	}
	var refBatch search.BatchFileContextResponse
	if err := json.Unmarshal([]byte(txt), &refBatch); err != nil {
		t.Fatal(err)
	}
	if refBatch.Ref != featSHA || refBatch.Snapshot == nil || refBatch.Snapshot.VerifiedCommit != featSHA || refBatch.Snapshot.BaseCommit != baseSHA {
		t.Fatalf("unexpected commit-pinned batch snapshot: %+v", refBatch.Snapshot)
	}
	if len(refBatch.Files) != 3 {
		t.Fatalf("expected 3 files, got %d", len(refBatch.Files))
	}
	if refBatch.Files[0].Error != "" || !strings.Contains(refBatch.Files[0].Content, "func Alpha") {
		t.Fatalf("unexpected ref alpha.go: %+v", refBatch.Files[0])
	}
	if refBatch.Files[1].Error != "" || !strings.Contains(refBatch.Files[1].Content, "feat_batch_marker") {
		t.Fatalf("unexpected ref branch_only.go: %+v", refBatch.Files[1])
	}
	if refBatch.Files[2].Error == "" {
		t.Fatalf("expected per-item error for deleted remove_me.go at featSHA, got %+v", refBatch.Files[2])
	}

	// 6. Bare string array shorthand in batch get_file_context.
	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"paths": []string{"alpha.go", "multi.md", "does_not_exist.go"},
	})
	if isErr {
		t.Fatalf("string-array batch get_file_context failed: %s", txt)
	}
	var strBatch search.BatchFileContextResponse
	if err := json.Unmarshal([]byte(txt), &strBatch); err != nil {
		t.Fatal(err)
	}
	if len(strBatch.Files) != 3 {
		t.Fatalf("expected 3 files from string array, got %d", len(strBatch.Files))
	}
	if strBatch.Files[0].Error != "" || !strings.Contains(strBatch.Files[0].Content, "func Alpha") {
		t.Fatalf("unexpected string-array files[0]: %+v", strBatch.Files[0])
	}
	if strBatch.Files[1].Error != "" || strBatch.Files[1].StartLine != 1 || strBatch.Files[1].TotalLines != 140 {
		t.Fatalf("unexpected string-array files[1]: %+v", strBatch.Files[1])
	}
	if strBatch.Files[2].Error == "" || strBatch.Files[2].Content != "" {
		t.Fatalf("expected per-item error for missing sibling in string array, got %+v", strBatch.Files[2])
	}

	// 7. Mixed string + object array in batch get_file_context.
	txt, isErr = callMCPToolRaw(t, srv, "get_file_context", map[string]any{
		"ref": featSHA,
		"paths": []any{
			"alpha.go",
			map[string]any{"path": "multi.md", "start_line": 1, "end_line": 3},
			"branch_only.go",
		},
	})
	if isErr {
		t.Fatalf("mixed string+object batch get_file_context failed: %s", txt)
	}
	var mixedBatch search.BatchFileContextResponse
	if err := json.Unmarshal([]byte(txt), &mixedBatch); err != nil {
		t.Fatal(err)
	}
	if len(mixedBatch.Files) != 3 {
		t.Fatalf("expected 3 files from mixed array, got %d", len(mixedBatch.Files))
	}
	if mixedBatch.Files[0].Error != "" || !strings.Contains(mixedBatch.Files[0].Content, "func Alpha") {
		t.Fatalf("unexpected mixed files[0]: %+v", mixedBatch.Files[0])
	}
	if mixedBatch.Files[1].Error != "" || !strings.Contains(mixedBatch.Files[1].Content, "line_001:") || mixedBatch.Files[1].StartLine != 1 {
		t.Fatalf("unexpected mixed files[1]: %+v", mixedBatch.Files[1])
	}
	if mixedBatch.Files[2].Error != "" || !strings.Contains(mixedBatch.Files[2].Content, "feat_batch_marker") {
		t.Fatalf("unexpected mixed files[2]: %+v", mixedBatch.Files[2])
	}
}

func BenchmarkGetFileContext(b *testing.B) {
	ctx := context.Background()
	repoDir := b.TempDir()
	cmd := exec.Command("git", "-C", repoDir, "init", "-b", "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git init: %v\n%s", err, string(out))
	}
	for i := 0; i < 16; i++ {
		content := fmt.Sprintf("package bench\n\n// File %02d\nfunc BenchFn%02d() int {\n\treturn %d\n}\n", i, i, i)
		if err := os.WriteFile(filepath.Join(repoDir, fmt.Sprintf("file_%02d.go", i)), []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	addCmd := exec.Command("git", "-C", repoDir, "add", ".")
	if out, err := addCmd.CombinedOutput(); err != nil {
		b.Fatalf("git add: %v\n%s", err, string(out))
	}
	commitCmd := exec.Command("git", "-C", repoDir, "commit", "-m", "bench")
	commitCmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := commitCmd.CombinedOutput(); err != nil {
		b.Fatalf("git commit: %v\n%s", err, string(out))
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = filepath.Join(b.TempDir(), "bench-db")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		b.Fatal(err)
	}

	srv := mcpserver.New(st, nil)
	singlePayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_file_context",
			"arguments": map[string]any{"path": "file_00.go"},
		},
	})
	batchItems := make([]map[string]any, 16)
	for i := 0; i < 16; i++ {
		batchItems[i] = map[string]any{"path": fmt.Sprintf("file_%02d.go", i)}
	}
	batch16Payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_file_context",
			"arguments": map[string]any{"paths": batchItems},
		},
	})
	batch16RefPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_file_context",
			"arguments": map[string]any{"ref": "HEAD", "paths": batchItems},
		},
	})

	b.Run("single_path", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := srv.HandleMessage(ctx, singlePayload); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("batch_16_paths", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := srv.HandleMessage(ctx, batch16Payload); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("batch_16_paths_ref_HEAD", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := srv.HandleMessage(ctx, batch16RefPayload); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestMCPToolAnnotationsAll27Tools(t *testing.T) {
	ctx := context.Background()
	srv := mcpserver.New(nil, nil)
	rawList, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(rawList) >= 30000 {
		t.Fatalf("expected full 33-tool tools/list < 30000 B, got %d B", len(rawList))
	}

	type ann struct {
		ReadOnlyHint    *bool `json:"readOnlyHint"`
		DestructiveHint *bool `json:"destructiveHint"`
		IdempotentHint  *bool `json:"idempotentHint"`
		OpenWorldHint   *bool `json:"openWorldHint"`
	}
	var parsed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Annotations *ann   `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawList, &parsed); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(parsed.Result.Tools) != 34 {
		t.Fatalf("expected 34 tools, got %d", len(parsed.Result.Tools))
	}

	readOnlyTools := map[string]bool{
		"list_repos":        true,
		"batch_query":       true,
		"search":            true,
		"search_code":       true,
		"search_github":     true,
		"list_github_open":  true,
		"phrase_search":     true,
		"find_symbol":       true,
		"code_graph":        true,
		"review_context":    true,
		"doc_graph":         true,
		"query_facts":       true,
		"get_file_context":  true,
		"get_github_thread": true,
		"memory_recall":     true,
		"memory_graph":      true,
		"memory_pack":       true,
		"search_traces":     true,
		"get_trace":         true,
		"status":            true,
	}
	localWriteTools := map[string]bool{
		"register_turn":      true,
		"agent_message":      true,
		"agent_lease":        true,
		"compute_host":       true,
		"compute_lease":      true,
		"memory_retain":      true,
		"memory_link":        true,
		"memory_handoff":     true,
		"memory_consolidate": true,
		"memory_invalidate":  true,
	}
	networkAdminTools := map[string]bool{
		"sync_now":      true,
		"register_repo": true,
	}

	readOnlyCount := 0
	for _, tool := range parsed.Result.Tools {
		a := tool.Annotations
		if a == nil {
			t.Fatalf("tool %q missing annotations", tool.Name)
		}
		switch {
		case readOnlyTools[tool.Name]:
			readOnlyCount++
			if a.ReadOnlyHint == nil || !*a.ReadOnlyHint ||
				a.DestructiveHint == nil || *a.DestructiveHint ||
				a.IdempotentHint == nil || !*a.IdempotentHint ||
				a.OpenWorldHint == nil || *a.OpenWorldHint {
				t.Fatalf("read-only tool %q has unexpected annotations: %+v", tool.Name, a)
			}
		case tool.Name == "agent_activity":
			if a.ReadOnlyHint == nil || *a.ReadOnlyHint ||
				a.DestructiveHint == nil || *a.DestructiveHint ||
				a.IdempotentHint == nil || !*a.IdempotentHint ||
				a.OpenWorldHint == nil || *a.OpenWorldHint {
				t.Fatalf("agent_activity has unexpected annotations: %+v", a)
			}
		case localWriteTools[tool.Name]:
			if a.ReadOnlyHint == nil || *a.ReadOnlyHint ||
				a.DestructiveHint == nil || *a.DestructiveHint ||
				a.OpenWorldHint == nil || *a.OpenWorldHint {
				t.Fatalf("local write tool %q has unexpected annotations: %+v", tool.Name, a)
			}
		case networkAdminTools[tool.Name]:
			if a.ReadOnlyHint == nil || *a.ReadOnlyHint ||
				a.DestructiveHint == nil || *a.DestructiveHint ||
				a.IdempotentHint == nil || !*a.IdempotentHint ||
				a.OpenWorldHint == nil || !*a.OpenWorldHint {
				t.Fatalf("network admin tool %q has unexpected annotations: %+v", tool.Name, a)
			}
		case tool.Name == "remove_repo":
			if a.ReadOnlyHint == nil || *a.ReadOnlyHint ||
				a.DestructiveHint == nil || !*a.DestructiveHint ||
				a.IdempotentHint == nil || !*a.IdempotentHint ||
				a.OpenWorldHint == nil || *a.OpenWorldHint {
				t.Fatalf("remove_repo has unexpected annotations: %+v", a)
			}
		default:
			t.Fatalf("unexpected/unclassified tool %q in tools/list", tool.Name)
		}
	}
	if readOnlyCount != 20 {
		t.Fatalf("expected 20 pure read-only tools, got %d", readOnlyCount)
	}

	// Verify code-only mode (6 tools) stays < 6000 B and all 6 tools carry readOnly annotations.
	srv.SetCodeOnly(true)
	codeList, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list codeOnly: %v", err)
	}
	if len(codeList) >= 6000 {
		t.Fatalf("expected code-only tools/list < 6000 B, got %d B", len(codeList))
	}
	parsed.Result.Tools = nil
	if err := json.Unmarshal(codeList, &parsed); err != nil {
		t.Fatalf("unmarshal codeOnly tools/list: %v", err)
	}
	if len(parsed.Result.Tools) != 6 {
		t.Fatalf("expected 6 code-only tools, got %d", len(parsed.Result.Tools))
	}
	for _, tool := range parsed.Result.Tools {
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint == nil || !*tool.Annotations.ReadOnlyHint {
			t.Fatalf("code-only tool %q missing readOnlyHint=true: %+v", tool.Name, tool.Annotations)
		}
	}

	// Verify memory-only mode exposes 12 tools, all with non-nil annotations.
	memSrv := mcpserver.NewMemoryOnly(nil, nil)
	memList, err := memSrv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list memoryOnly: %v", err)
	}
	parsed.Result.Tools = nil
	if err := json.Unmarshal(memList, &parsed); err != nil {
		t.Fatalf("unmarshal memoryOnly tools/list: %v", err)
	}
	if len(parsed.Result.Tools) != 12 {
		t.Fatalf("expected 12 memory-only tools, got %d", len(parsed.Result.Tools))
	}
	for _, tool := range parsed.Result.Tools {
		if tool.Annotations == nil {
			t.Fatalf("memory-only tool %q missing annotations", tool.Name)
		}
	}
}

func TestAutoStartDaemonHelper(t *testing.T) {
	switch os.Getenv("TREEDB_MCP_442_HELPER") {
	case "exit3":
		msg := os.Getenv("TREEDB_MCP_442_HELPER_MSG")
		if msg == "" {
			msg = "boom: index corrupt"
		}
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(3)
	case "timeout":
		if pidFile := os.Getenv("TREEDB_MCP_442_HELPER_PIDFILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		fmt.Fprintln(os.Stderr, "still booting daemon")
		time.Sleep(5 * time.Second)
		os.Exit(0)
	case "sentinel":
		if p := os.Getenv("TREEDB_MCP_442_HELPER_SENTINEL"); p != "" {
			_ = os.WriteFile(p, []byte("spawned"), 0o600)
		}
		os.Exit(0)
	case "concurrent":
		spawnDir := os.Getenv("TREEDB_MCP_442_HELPER_SPAWNDIR")
		sockPath := os.Getenv("TREEDB_MCP_442_HELPER_SOCK")
		pidFile := os.Getenv("TREEDB_MCP_442_HELPER_PIDFILE")
		if spawnDir != "" {
			_ = os.WriteFile(filepath.Join(spawnDir, fmt.Sprintf("spawn-%d.txt", os.Getpid())), []byte("1"), 0o600)
		}
		lockFile := filepath.Join(spawnDir, "store.lock")
		lf, err := os.OpenFile(lockFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintf(os.Stderr, "store lock busy: %v\n", err)
			os.Exit(1)
		}
		_ = lf.Close()
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		// Simulate opening the store before binding the Unix socket.
		time.Sleep(300 * time.Millisecond)
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen unix: %v\n", err)
			os.Exit(2)
		}
		daemon.DetachAutoStartStartupLog()
		go func() {
			for {
				c, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				_ = c.Close()
			}
		}()
		time.Sleep(2 * time.Second)
		_ = ln.Close()
		os.Exit(0)
	case "slow_ready":
		spawnDir := os.Getenv("TREEDB_MCP_442_HELPER_SPAWNDIR")
		sockPath := os.Getenv("TREEDB_MCP_442_HELPER_SOCK")
		pidFile := os.Getenv("TREEDB_MCP_442_HELPER_PIDFILE")
		if spawnDir != "" {
			_ = os.WriteFile(filepath.Join(spawnDir, fmt.Sprintf("spawn-%d.txt", os.Getpid())), []byte("1"), 0o600)
		}
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		fmt.Fprintln(os.Stderr, "still booting slow daemon")
		// Stay unready longer than the first caller's timeout.
		time.Sleep(650 * time.Millisecond)
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen unix: %v\n", err)
			os.Exit(2)
		}
		daemon.DetachAutoStartStartupLog()
		go func() {
			for {
				c, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				_ = c.Close()
			}
		}()
		time.Sleep(2 * time.Second)
		_ = ln.Close()
		os.Exit(0)
	case "bind_then_fail":
		sockPath := os.Getenv("TREEDB_MCP_442_HELPER_SOCK")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen unix: %v\n", err)
			os.Exit(2)
		}
		defer ln.Close()
		// Keep the startup flock held while socket is dialable (simulating
		// MultiDaemon binding unix before TLS setup fails), then exit without unlocking.
		time.Sleep(300 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "tls config invalid")
		os.Exit(4)
	case "fail_counter":
		spawnDir := os.Getenv("TREEDB_MCP_442_HELPER_SPAWNDIR")
		seq := 0
		for i := 1; i <= 10; i++ {
			f, err := os.OpenFile(filepath.Join(spawnDir, fmt.Sprintf("seq-%d.txt", i)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err == nil {
				_ = f.Close()
				seq = i
				break
			}
		}
		if seq == 1 {
			time.Sleep(200 * time.Millisecond)
		} else {
			time.Sleep(50 * time.Millisecond)
		}
		fmt.Fprintf(os.Stderr, "diagnostic-from-daemon-%d\n", seq)
		os.Exit(5)
	case "sleep_then_fail":
		time.Sleep(300 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "exited after independent listener appeared")
		os.Exit(1)
	default:
		return
	}
}

func findAutoStartLogs(t *testing.T, dir, sockBase string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, sockBase+"-*.autostart.log"))
	if err != nil {
		t.Fatalf("glob logs for %s: %v", sockBase, err)
	}
	return matches
}

func TestRunStdioProxy_AutoStartFailsFastWithLogTail(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	t.Setenv("TREEDB_MCP_442_HELPER", "exit3")

	start := time.Now()
	err = mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when auto-started daemon exits immediately")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected fast failure (<2s), took %v (err: %v)", elapsed, err)
	}
	logs := findAutoStartLogs(t, dir, "daemon.sock")
	if len(logs) != 1 {
		t.Fatalf("expected 1 autostart log for daemon.sock, got %v", logs)
	}
	msg := err.Error()
	for _, want := range []string{"boom: index corrupt", "exit status 3", logs[0]} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected error to contain %q, got: %s", want, msg)
		}
	}
	logBytes, readErr := os.ReadFile(logs[0])
	if readErr != nil {
		t.Fatalf("expected log file %s to exist: %v", logs[0], readErr)
	}
	if !strings.Contains(string(logBytes), "boom: index corrupt") {
		t.Fatalf("expected log file to contain daemon stderr, got: %q", string(logBytes))
	}
}

func TestRunStdioProxy_AutoStartDistinctLogsForSameStem(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockA := filepath.Join(dir, "daemon.alpha")
	sockB := filepath.Join(dir, "daemon.beta")
	t.Setenv("TREEDB_MCP_442_HELPER", "exit3")

	t.Setenv("TREEDB_MCP_442_HELPER_MSG", "alpha-only-error")
	errA := mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockA,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if errA == nil {
		t.Fatal("expected error for daemon.alpha")
	}

	t.Setenv("TREEDB_MCP_442_HELPER_MSG", "beta-only-error")
	errB := mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockB,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if errB == nil {
		t.Fatal("expected error for daemon.beta")
	}

	logsA := findAutoStartLogs(t, dir, "daemon.alpha")
	logsB := findAutoStartLogs(t, dir, "daemon.beta")
	if len(logsA) != 1 || len(logsB) != 1 {
		t.Fatalf("expected 1 log each, got alpha=%v beta=%v", logsA, logsB)
	}
	if logsA[0] == logsB[0] {
		t.Fatalf("expected distinct log paths for daemon.alpha and daemon.beta, both got %s", logsA[0])
	}
	if !strings.Contains(errA.Error(), logsA[0]) || !strings.Contains(errB.Error(), logsB[0]) {
		t.Fatalf("errors did not reference respective logs: errA=%v errB=%v", errA, errB)
	}
	contentA, err := os.ReadFile(logsA[0])
	if err != nil {
		t.Fatal(err)
	}
	contentB, err := os.ReadFile(logsB[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contentA), "alpha-only-error") || strings.Contains(string(contentA), "beta-only-error") {
		t.Fatalf("daemon.alpha log corrupted/truncated: %q", string(contentA))
	}
	if !strings.Contains(string(contentB), "beta-only-error") || strings.Contains(string(contentB), "alpha-only-error") {
		t.Fatalf("daemon.beta log corrupted/truncated: %q", string(contentB))
	}
}

func TestRunStdioProxy_ConcurrentAutoStartSerializesAndRechecks(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	spawnDir := filepath.Join(dir, "spawns")
	if err := os.MkdirAll(spawnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "daemon.sock")
	pidFile := filepath.Join(dir, "helper.pid")

	t.Setenv("TREEDB_MCP_442_HELPER", "concurrent")
	t.Setenv("TREEDB_MCP_442_HELPER_SPAWNDIR", spawnDir)
	t.Setenv("TREEDB_MCP_442_HELPER_SOCK", sockPath)
	t.Setenv("TREEDB_MCP_442_HELPER_PIDFILE", pidFile)
	t.Cleanup(func() {
		b, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
		}
	})

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				sockPath,
				[]string{"-test.run=^TestAutoStartDaemonHelper$"},
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}()
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		if callErr != nil {
			t.Fatalf("concurrent RunStdioProxyWithProfile failed: %v", callErr)
		}
	}

	spawns, err := filepath.Glob(filepath.Join(spawnDir, "spawn-*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(spawns) != 1 {
		t.Fatalf("expected exactly 1 daemon spawn under concurrent startup, got %d (%v)", len(spawns), spawns)
	}
}

func TestRunStdioProxy_AutoStartTimeoutThenSecondCallerReusesSingleDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	spawnDir := filepath.Join(dir, "spawns")
	if err := os.MkdirAll(spawnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "daemon.sock")
	pidFile := filepath.Join(dir, "helper.pid")

	t.Setenv("TREEDB_MCP_442_HELPER", "slow_ready")
	t.Setenv("TREEDB_MCP_442_HELPER_SPAWNDIR", spawnDir)
	t.Setenv("TREEDB_MCP_442_HELPER_SOCK", sockPath)
	t.Setenv("TREEDB_MCP_442_HELPER_PIDFILE", pidFile)
	t.Cleanup(func() {
		b, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
		}
	})

	// First caller times out while the slow daemon is still booting.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel1()
	err1 := mcpserver.RunStdioProxyWithProfile(
		ctx1,
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("expected first caller DeadlineExceeded, got: %v", err1)
	}
	if !strings.Contains(err1.Error(), "still booting slow daemon") {
		t.Fatalf("expected first caller error to include startup log tail, got: %v", err1)
	}

	// Second caller connects immediately before readiness and must wait on the
	// inherited startup flock rather than truncating the log or spawning daemon #2.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	err2 := mcpserver.RunStdioProxyWithProfile(
		ctx2,
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if err2 != nil {
		t.Fatalf("expected second caller to reuse booting daemon, got: %v", err2)
	}

	spawns, err := filepath.Glob(filepath.Join(spawnDir, "spawn-*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(spawns) != 1 {
		t.Fatalf("expected exactly 1 daemon spawn across timeout + follow-up caller, got %d (%v)", len(spawns), spawns)
	}
	logs := findAutoStartLogs(t, dir, "daemon.sock")
	if len(logs) != 1 {
		t.Fatalf("expected 1 autostart log, got %v", logs)
	}
	logBytes, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBytes), "still booting slow daemon") {
		t.Fatalf("expected startup log to remain intact (not truncated by caller 2), got: %q", string(logBytes))
	}
}

func TestRunStdioProxy_BindsSocketThenFailsBeforeUnlock(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	t.Setenv("TREEDB_MCP_442_HELPER", "bind_then_fail")
	t.Setenv("TREEDB_MCP_442_HELPER_SOCK", sockPath)

	err = mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if err == nil {
		t.Fatal("expected failure when daemon binds socket while holding startup lock and exits before unlock")
	}
	msg := err.Error()
	for _, want := range []string{"exit status 4", "tls config invalid"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected error to contain %q, got: %s", want, msg)
		}
	}
}

func TestRunStdioProxy_ConcurrentFailingStartsPreserveEachDiagnostic(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	spawnDir := filepath.Join(dir, "spawns")
	if err := os.MkdirAll(spawnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "daemon.sock")
	t.Setenv("TREEDB_MCP_442_HELPER", "fail_counter")
	t.Setenv("TREEDB_MCP_442_HELPER_SPAWNDIR", spawnDir)

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				sockPath,
				[]string{"-test.run=^TestAutoStartDaemonHelper$"},
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}()
	}
	wg.Wait()
	close(errs)

	var seen1, seen2 bool
	for callErr := range errs {
		if callErr == nil {
			t.Fatal("expected both concurrent failing starts to return errors")
		}
		msg := callErr.Error()
		if !strings.Contains(msg, "exit status 5") {
			t.Fatalf("expected exit status 5, got: %s", msg)
		}
		has1 := strings.Contains(msg, "diagnostic-from-daemon-1")
		has2 := strings.Contains(msg, "diagnostic-from-daemon-2")
		if has1 == has2 {
			t.Fatalf("expected error to contain exactly one daemon's diagnostic, got: %s", msg)
		}
		if has1 {
			seen1 = true
		}
		if has2 {
			seen2 = true
		}
	}
	if !seen1 || !seen2 {
		t.Fatalf("expected both diagnostics to be preserved distinctly (seen1=%v seen2=%v)", seen1, seen2)
	}
}

func TestRunStdioProxy_ConcurrentAutoStartSymlinkAlias(t *testing.T) {
	baseDir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(baseDir) })

	realDir := filepath.Join(baseDir, "real")
	aliasDir := filepath.Join(baseDir, "alias")
	spawnDir := filepath.Join(baseDir, "spawns")
	for _, d := range []string{realDir, spawnDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	sockReal := filepath.Join(realDir, "daemon.sock")
	sockAlias := filepath.Join(aliasDir, "daemon.sock")
	pidFile := filepath.Join(baseDir, "helper.pid")

	t.Setenv("TREEDB_MCP_442_HELPER", "concurrent")
	t.Setenv("TREEDB_MCP_442_HELPER_SPAWNDIR", spawnDir)
	t.Setenv("TREEDB_MCP_442_HELPER_SOCK", sockReal)
	t.Setenv("TREEDB_MCP_442_HELPER_PIDFILE", pidFile)
	t.Cleanup(func() {
		b, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
		}
	})

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, sock := range []string{sockReal, sockAlias} {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			errs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				s,
				[]string{"-test.run=^TestAutoStartDaemonHelper$"},
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}(sock)
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		if callErr != nil {
			t.Fatalf("concurrent symlink alias RunStdioProxyWithProfile failed: %v", callErr)
		}
	}

	spawns, err := filepath.Glob(filepath.Join(spawnDir, "spawn-*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(spawns) != 1 {
		t.Fatalf("expected exactly 1 daemon spawn across real/symlink paths, got %d (%v)", len(spawns), spawns)
	}
	locks, err := filepath.Glob(filepath.Join(realDir, "daemon.sock-*.autostart.lock"))
	if err != nil {
		t.Fatal(err)
	}
	logs := findAutoStartLogs(t, realDir, "daemon.sock")
	if len(locks) != 1 || len(logs) != 1 {
		t.Fatalf("expected exactly 1 shared lock and 1 shared log, got locks=%v logs=%v", locks, logs)
	}
}

func TestRunStdioProxy_ConcurrentNoAutoStartProbesReadyDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.Close()
		}
	}()

	// Create the exact sibling lock file for sockPath (initially unlocked).
	canon := config.CanonicalPath(sockPath)
	base := filepath.Base(canon)
	sum := sha256.Sum256([]byte(base))
	lockPath := filepath.Join(filepath.Dir(canon), base+"-"+hex.EncodeToString(sum[:6])+".autostart.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lf.Close() })

	// 16 concurrent --no-autostart probes must succeed using shared LOCK_SH.
	const n = 16
	errs := make(chan error, n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				sockPath,
				nil,
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}()
	}
	wg.Wait()
	close(errs)
	if time.Since(start) >= 2*time.Second {
		t.Fatalf("concurrent --no-autostart probes took too long: %v", time.Since(start))
	}
	for callErr := range errs {
		if callErr != nil {
			t.Fatalf("concurrent --no-autostart probe failed: %v", callErr)
		}
	}

	// While an exclusive startup lock is held, --no-autostart must NOT treat
	// the socket as ready.
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock exclusive: %v", err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()

	err = mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockPath,
		nil,
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if err == nil || !strings.Contains(err.Error(), "not listening") {
		t.Fatalf("expected --no-autostart probe to reject socket while LOCK_EX held, got: %v", err)
	}
}

func TestRunStdioProxy_ExitWithIndependentListenerReturnsNil(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	t.Setenv("TREEDB_MCP_442_HELPER", "sleep_then_fail")

	// Start an independent listener while the spawned helper still holds LOCK_EX
	// and before it exits.
	stopListen := make(chan struct{})
	listenDone := make(chan struct{})
	go func() {
		defer close(listenDone)
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-stopListen:
			return
		case <-timer.C:
		}
		ln, listenErr := net.Listen("unix", sockPath)
		if listenErr != nil {
			return
		}
		go func() {
			<-stopListen
			_ = ln.Close()
		}()
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		close(stopListen)
		<-listenDone
	})

	err = mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if err != nil {
		t.Fatalf("expected nil when independent listener is dialable on child exit, got: %v", err)
	}
}

func TestRunStdioProxy_ConcurrentAutoStartSymlinkAncestorMissingDir(t *testing.T) {
	baseDir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(baseDir) })

	realDir := filepath.Join(baseDir, "real")
	aliasDir := filepath.Join(baseDir, "alias")
	spawnDir := filepath.Join(baseDir, "spawns")
	for _, d := range []string{realDir, spawnDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Neither "missing" nor "missing/sub" exists yet.
	sockReal := filepath.Join(realDir, "missing", "sub", "daemon.sock")
	sockAlias := filepath.Join(aliasDir, "missing", "sub", "daemon.sock")
	pidFile := filepath.Join(baseDir, "helper.pid")

	t.Setenv("TREEDB_MCP_442_HELPER", "concurrent")
	t.Setenv("TREEDB_MCP_442_HELPER_SPAWNDIR", spawnDir)
	t.Setenv("TREEDB_MCP_442_HELPER_SOCK", sockReal)
	t.Setenv("TREEDB_MCP_442_HELPER_PIDFILE", pidFile)
	t.Cleanup(func() {
		b, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
		}
	})

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, sock := range []string{sockReal, sockAlias} {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			errs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				s,
				[]string{"-test.run=^TestAutoStartDaemonHelper$"},
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}(sock)
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		if callErr != nil {
			t.Fatalf("concurrent symlink ancestor RunStdioProxyWithProfile failed: %v", callErr)
		}
	}

	spawns, err := filepath.Glob(filepath.Join(spawnDir, "spawn-*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(spawns) != 1 {
		t.Fatalf("expected exactly 1 daemon spawn across symlink ancestor with missing dirs, got %d (%v)", len(spawns), spawns)
	}
	leafDir := filepath.Join(realDir, "missing", "sub")
	locks, err := filepath.Glob(filepath.Join(leafDir, "daemon.sock-*.autostart.lock"))
	if err != nil {
		t.Fatal(err)
	}
	logs := findAutoStartLogs(t, leafDir, "daemon.sock")
	if len(locks) != 1 || len(logs) != 1 {
		t.Fatalf("expected exactly 1 shared lock and 1 shared log in %s, got locks=%v logs=%v", leafDir, locks, logs)
	}
}

func TestRunStdioProxy_LockOpenFailureFailsClosed(t *testing.T) {
	runCase := func(t *testing.T, setup func(lockPath string)) {
		t.Helper()
		dir, err := os.MkdirTemp("", "tmcp442-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		sockPath := filepath.Join(dir, "daemon.sock")
		canon := config.CanonicalPath(sockPath)
		base := filepath.Base(canon)
		sum := sha256.Sum256([]byte(base))
		lockPath := filepath.Join(filepath.Dir(canon), base+"-"+hex.EncodeToString(sum[:6])+".autostart.lock")
		setup(lockPath)

		sentinel := filepath.Join(dir, "spawned.txt")
		t.Setenv("TREEDB_MCP_442_HELPER", "sentinel")
		t.Setenv("TREEDB_MCP_442_HELPER_SENTINEL", sentinel)

		err = mcpserver.RunStdioProxyWithProfile(
			context.Background(),
			sockPath,
			[]string{"-test.run=^TestAutoStartDaemonHelper$"},
			bytes.NewReader(nil),
			&bytes.Buffer{},
			mcpserver.ProfileFull,
		)
		if err == nil {
			t.Fatalf("expected lock open failure for %s, got nil", lockPath)
		}
		if !strings.Contains(err.Error(), lockPath) {
			t.Fatalf("expected error to mention lock path %q, got: %v", lockPath, err)
		}
		if _, statErr := os.Stat(sentinel); !os.IsNotExist(statErr) {
			t.Fatalf("expected daemon not to be spawned when lock open fails, stat err=%v", statErr)
		}
	}

	t.Run("directory_at_lock_path", func(t *testing.T) {
		runCase(t, func(lockPath string) {
			if err := os.Mkdir(lockPath, 0o700); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("read_only_lock_file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores 0400 write permission check")
		}
		runCase(t, func(lockPath string) {
			if err := os.WriteFile(lockPath, nil, 0o400); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func TestRunStdioProxy_QueuedAutoStartWaitersDoNotBlockNoAutoStartProbes(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	spawnDir := filepath.Join(dir, "spawns")
	if err := os.MkdirAll(spawnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "daemon.sock")
	pidFile := filepath.Join(dir, "helper.pid")

	t.Setenv("TREEDB_MCP_442_HELPER", "concurrent")
	t.Setenv("TREEDB_MCP_442_HELPER_SPAWNDIR", spawnDir)
	t.Setenv("TREEDB_MCP_442_HELPER_SOCK", sockPath)
	t.Setenv("TREEDB_MCP_442_HELPER_PIDFILE", pidFile)
	t.Cleanup(func() {
		b, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
		}
	})

	// Launch 1 starter + 4 queued auto-start callers concurrently.
	const autoStartCallers = 5
	autoErrs := make(chan error, autoStartCallers)
	var wg sync.WaitGroup
	for i := 0; i < autoStartCallers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			autoErrs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				sockPath,
				[]string{"-test.run=^TestAutoStartDaemonHelper$"},
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}()
	}

	// Wait until the daemon becomes ready (first --no-autostart probe succeeds),
	// then fire concurrent --no-autostart probes while queued waiters drain.
	probeDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(probeDeadline) {
		probeErr := mcpserver.RunStdioProxyWithProfile(
			context.Background(),
			sockPath,
			nil,
			bytes.NewReader(nil),
			&bytes.Buffer{},
			mcpserver.ProfileFull,
		)
		if probeErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	const probeCallers = 8
	probeErrs := make(chan error, probeCallers)
	for i := 0; i < probeCallers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			probeErrs <- mcpserver.RunStdioProxyWithProfile(
				context.Background(),
				sockPath,
				nil,
				bytes.NewReader(nil),
				&bytes.Buffer{},
				mcpserver.ProfileFull,
			)
		}()
	}

	wg.Wait()
	close(autoErrs)
	close(probeErrs)

	for callErr := range autoErrs {
		if callErr != nil {
			t.Fatalf("queued auto-start caller failed: %v", callErr)
		}
	}
	for probeErr := range probeErrs {
		if probeErr != nil {
			t.Fatalf("concurrent --no-autostart probe blocked by queued waiter: %v", probeErr)
		}
	}

	spawns, err := filepath.Glob(filepath.Join(spawnDir, "spawn-*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(spawns) != 1 {
		t.Fatalf("expected exactly 1 daemon spawn, got %d (%v)", len(spawns), spawns)
	}
}

func TestRunStdioProxy_CanceledBeforeLockSkipsStaleLogTail(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	canon := config.CanonicalPath(sockPath)
	base := filepath.Base(canon)
	sum := sha256.Sum256([]byte(base))
	logPath := filepath.Join(filepath.Dir(canon), base+"-"+hex.EncodeToString(sum[:6])+".autostart.log")
	const stale = "stale boom from earlier run\n"
	if err := os.WriteFile(logPath, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = mcpserver.RunStdioProxyWithProfile(
		ctx,
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if strings.Contains(err.Error(), "stale boom") {
		t.Fatalf("expected pre-launch cancellation not to include stale log output, got: %v", err)
	}
	gotLog, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(gotLog) != stale {
		t.Fatalf("expected stale log untouched on pre-launch cancellation, got: %q", string(gotLog))
	}
}

func TestRunStdioProxy_AutoStartTimeoutIncludesLogPathAndOutput(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	pidFile := filepath.Join(dir, "helper.pid")
	t.Setenv("TREEDB_MCP_442_HELPER", "timeout")
	t.Setenv("TREEDB_MCP_442_HELPER_PIDFILE", pidFile)
	t.Cleanup(func() {
		b, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	err = mcpserver.RunStdioProxyWithProfile(
		ctx,
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if err == nil {
		t.Fatal("expected timeout error when auto-started daemon never listens")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded error, got: %v", err)
	}
	logs := findAutoStartLogs(t, dir, "daemon.sock")
	if len(logs) != 1 {
		t.Fatalf("expected 1 autostart log for daemon.sock, got %v", logs)
	}
	msg := err.Error()
	for _, want := range []string{logs[0], "still booting daemon"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected timeout error to contain %q, got: %s", want, msg)
		}
	}
}

func TestRunStdioProxy_AlreadyListeningSkipsSpawnAndLog(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	sentinel := filepath.Join(dir, "spawned.txt")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	t.Setenv("TREEDB_MCP_442_HELPER", "sentinel")
	t.Setenv("TREEDB_MCP_442_HELPER_SENTINEL", sentinel)

	err = mcpserver.RunStdioProxyWithProfile(
		context.Background(),
		sockPath,
		[]string{"-test.run=^TestAutoStartDaemonHelper$"},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		mcpserver.ProfileFull,
	)
	if err != nil {
		t.Fatalf("expected nil error when daemon socket is already listening, got: %v", err)
	}
	if _, statErr := os.Stat(sentinel); !os.IsNotExist(statErr) {
		t.Fatalf("expected helper not to be spawned, stat err=%v", statErr)
	}
	if logs := findAutoStartLogs(t, dir, "daemon.sock"); len(logs) != 0 {
		t.Fatalf("expected no log file to be created when daemon already listening, got %v", logs)
	}
}
