package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPRGateMCPTool_LifecycleAndSharedQuotaGovernor(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "tree-db/treedb-repo-mcp",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "tree-db/treedb-repo-mcp",
				Path:    repoDir,
				DataDir: filepath.Join(tmp, "data", "demo"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	gov := md.GitHubQuotaGovernor()
	if gov == nil {
		t.Fatal("expected MultiDaemon.GitHubQuotaGovernor() to be non-nil")
	}
	// Seed REST core quota in shared #647 governor so we can verify GraphQL 200
	// responses do NOT overwrite REST core bucket numbers.
	coreHdr := http.Header{}
	coreHdr.Set("X-RateLimit-Resource", "core")
	coreHdr.Set("X-RateLimit-Limit", "5000")
	coreHdr.Set("X-RateLimit-Remaining", "4200")
	coreHdr.Set("X-RateLimit-Reset", "2000000000")
	gov.Observe(http.StatusOK, coreHdr, "")

	var hits atomic.Int32
	var force403 atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if force403.Load() {
			w.Header().Set("Retry-After", "90")
			w.Header().Set("X-RateLimit-Resource", "graphql")
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"secondary rate limit"}`))
			return
		}
		w.Header().Set("X-RateLimit-Resource", "graphql")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "1234")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"rateLimit":{"limit":5000,"remaining":1234,"resetAt":"` + time.Now().UTC().Add(30*time.Minute).Format(time.RFC3339) + `"},"r0":{"p0":{"number":649,"state":"OPEN","headRefOid":"1111111111111111111111111111111111111111","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}}}}`))
	}))
	defer ts.Close()

	w := coord.NewPRGateWatcher(md.ControlStore().Coord(), coord.PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "test-token",
		HTTPClient:    ts.Client(),
		QuotaObserver: gov,
	})
	srv.SetPRGateWatcher(w)

	ctx := context.Background()
	callTool := func(args map[string]any) (string, bool) {
		t.Helper()
		req, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "pr_gate",
				"arguments": args,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := srv.HandleMessage(ctx, req)
		if err != nil {
			t.Fatalf("HandleMessage: %v", err)
		}
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal response: %v (%s)", err, string(raw))
		}
		if len(resp.Result.Content) == 0 {
			return "", resp.Result.IsError
		}
		return resp.Result.Content[0].Text, resp.Result.IsError
	}

	txt, isErr := callTool(map[string]any{
		"action":     "watch",
		"repo":       "tree-db/treedb-repo-mcp",
		"pr":         649,
		"agent_id":   "w-mcp-649",
		"session_id": "session-pr-gate-0001",
	})
	if isErr {
		t.Fatalf("pr_gate watch failed: %s", txt)
	}
	var watchRes coord.PRGateWatchResult
	if err := json.Unmarshal([]byte(txt), &watchRes); err != nil {
		t.Fatalf("unmarshal watch result: %v (%s)", err, txt)
	}
	if !watchRes.Created || watchRes.WatchAfterID == "" || watchRes.Watch.SubscriberCount != 1 {
		t.Fatalf("unexpected watch result: %+v", watchRes)
	}

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	// Verify shared REST core bucket was NOT overwritten by GraphQL remaining=1234.
	snap, ok := gov.Snapshot()
	if !ok || snap.CoreRemaining != 4200 {
		t.Fatalf("expected shared governor REST core remaining=4200 untouched by GraphQL 200, got ok=%v snap=%+v", ok, snap)
	}

	// Status must not trigger any HTTP call.
	hitsBeforeStatus := hits.Load()
	txt, isErr = callTool(map[string]any{
		"action": "status",
		"repo":   "tree-db/treedb-repo-mcp",
		"pr":     649,
	})
	if isErr {
		t.Fatalf("pr_gate status failed: %s", txt)
	}
	if hits.Load() != hitsBeforeStatus {
		t.Fatalf("pr_gate status triggered unexpected HTTP request")
	}
	var statusRes coord.PRGateStatusResult
	if err := json.Unmarshal([]byte(txt), &statusRes); err != nil {
		t.Fatalf("unmarshal status result: %v", err)
	}
	if statusRes.Watch == nil || statusRes.Watch.LastState == nil || statusRes.Watch.LastState.MergeStateStatus != "CLEAN" {
		t.Fatalf("unexpected status result: %+v", statusRes)
	}

	// List filtered by agent_id.
	txt, isErr = callTool(map[string]any{"action": "list", "agent_id": "w-mcp-649"})
	if isErr {
		t.Fatalf("pr_gate list failed: %s", txt)
	}
	var listRes coord.PRGateStatusResult
	if err := json.Unmarshal([]byte(txt), &listRes); err != nil || listRes.Count != 1 {
		t.Fatalf("unexpected list result: err=%v res=%+v", err, listRes)
	}

	// Secondary 403 propagates hard backoff into the shared #647 GitHubQuotaGovernor.
	force403.Store(true)
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error on secondary 403")
	}
	if _, limited := gov.BackoffUntil(); !limited {
		t.Fatal("expected shared #647 GitHubQuotaGovernor.BackoffUntil() to be active after secondary 403")
	}
	if snap2, ok := gov.Snapshot(); !ok || snap2.ThrottleState != "rate_limited" || snap2.CoreRemaining != 4200 {
		t.Fatalf("expected governor rate_limited with core remaining preserved, got ok=%v snap=%+v", ok, snap2)
	}

	// Unwatch cleans up.
	txt, isErr = callTool(map[string]any{
		"action":     "unwatch",
		"repo":       "tree-db/treedb-repo-mcp",
		"pr":         649,
		"agent_id":   "w-mcp-649",
		"session_id": "session-pr-gate-0001",
	})
	if isErr {
		t.Fatalf("pr_gate unwatch failed: %s", txt)
	}
	var unwatchRes coord.PRGateUnwatchResult
	if err := json.Unmarshal([]byte(txt), &unwatchRes); err != nil || !unwatchRes.Removed || !unwatchRes.WatchExpired {
		t.Fatalf("unexpected unwatch result: err=%v res=%+v", err, unwatchRes)
	}

	// Verify effective session scoping on unwatch prevents one bound MCP session
	// from cancelling a sibling session sharing the same agent_id.
	callToolWithHeaders := func(hdrs map[string]string, args map[string]any) (string, bool) {
		t.Helper()
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "pr_gate", "arguments": args},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		for k, v := range hdrs {
			httpReq.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v (%s)", err, rec.Body.String())
		}
		if len(resp.Result.Content) == 0 {
			return "", resp.Result.IsError
		}
		return resp.Result.Content[0].Text, resp.Result.IsError
	}
	h1 := map[string]string{"X-Agent-Id": "shared-mcp-agent", "X-Session-Id": "session-mcp-sib-0001"}
	h2 := map[string]string{"X-Agent-Id": "shared-mcp-agent", "X-Session-Id": "session-mcp-sib-0002"}
	if out, isErr := callToolWithHeaders(h1, map[string]any{"action": "watch", "repo": "tree-db/treedb-repo-mcp", "pr": 650}); isErr {
		t.Fatalf("watch h1 failed: %s", out)
	}
	if out, isErr := callToolWithHeaders(h2, map[string]any{"action": "watch", "repo": "tree-db/treedb-repo-mcp", "pr": 650}); isErr {
		t.Fatalf("watch h2 failed: %s", out)
	}
	if out, isErr := callToolWithHeaders(h1, map[string]any{"action": "unwatch", "repo": "tree-db/treedb-repo-mcp", "pr": 650}); isErr {
		t.Fatalf("unwatch h1 failed: %s", out)
	} else {
		var u coord.PRGateUnwatchResult
		if err := json.Unmarshal([]byte(out), &u); err != nil || !u.Removed || u.Remaining != 1 || u.WatchExpired {
			t.Fatalf("expected unwatch h1 to remove only session 1 (remaining=1), got err=%v res=%+v", err, u)
		}
	}
	_ = autoreview.QuotaReservePercent
}

func TestPRGateMCPTool_ResolvesAliasToGitHubRepoSlug(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "local-alias",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{
			{
				Name:       "local-alias",
				GitHubRepo: "tree-db/treedb-repo-mcp",
				Aliases:    []string{"my-mcp"},
				Path:       repoDir,
				DataDir:    filepath.Join(tmp, "data", "alias"),
				Pinned:     true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":     "watch",
				"repo":       "my-mcp",
				"pr":         649,
				"agent_id":   "agent-alias",
				"session_id": "session-alias-0001",
			},
		},
	})
	raw, err := srv.HandleMessage(context.Background(), req)
	if err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Result.IsError || len(resp.Result.Content) == 0 {
		t.Fatalf("watch alias failed: err=%v raw=%s", err, string(raw))
	}
	var watchRes coord.PRGateWatchResult
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &watchRes); err != nil {
		t.Fatalf("unmarshal watch result: %v", err)
	}
	if watchRes.Watch.Repo != "tree-db/treedb-repo-mcp" {
		t.Fatalf("expected alias resolved to GitHubRepo slug tree-db/treedb-repo-mcp, got %q", watchRes.Watch.Repo)
	}

	// Reject PR > math.MaxInt32 at MCP decoder layer.
	badReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "pr_gate",
			"arguments": map[string]any{"action": "watch", "repo": "tree-db/treedb-repo-mcp", "pr": int64(1) << 31, "agent_id": "agent-alias"},
		},
	})
	badRaw, err := srv.HandleMessage(context.Background(), badReq)
	if err != nil {
		t.Fatalf("HandleMessage bad pr: %v", err)
	}
	var badResp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(badRaw, &badResp); err != nil || !badResp.Result.IsError {
		t.Fatalf("expected MCP error for pr > MaxInt32, got err=%v raw=%s", err, string(badRaw))
	}
}

func TestPRGateMCPTool_ConcurrentSwapStoreNoRace(t *testing.T) {
	openStore := func(name string) *store.Store {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		cfg := config.Config{
			RepoDir:    t.TempDir(),
			DataDir:    dir,
			GitHubRepo: "tree-db/treedb-repo-mcp",
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", name, err)
		}
		return st
	}

	st1 := openStore("st1")
	srv := mcpserver.New(st1, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"r0":{"p0":{"number":649,"state":"MERGED","headRefOid":"1111111111111111111111111111111111111111"}}}}`))
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	wait := srv.StartPRGatePoller(ctx, coord.PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		Interval:   5 * time.Millisecond,
	})
	defer func() {
		cancel()
		wait()
	}()

	w, err := srv.PRGateWatcher()
	if err != nil {
		t.Fatalf("PRGateWatcher: %v", err)
	}
	for i := 0; i < 4; i++ {
		_, _ = w.Watch(ctx, coord.PRGateWatchInput{
			Repo:      "tree-db/treedb-repo-mcp",
			PR:        649 + i,
			AgentID:   "agent-swap-race",
			SessionID: "session-swap-race-0001",
		})
		_ = w.PollOnce(ctx)
		next := openStore("next")
		if err := srv.SwapStore(next); err != nil {
			t.Fatalf("SwapStore(%d): %v", i, err)
		}
	}
}

func TestPRGateMCPTool_HandleMessageConcurrentSwapStoreNoDeadlock(t *testing.T) {
	openStore := func(name string) *store.Store {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		cfg := config.Config{
			RepoDir:    t.TempDir(),
			DataDir:    dir,
			GitHubRepo: "tree-db/treedb-repo-mcp",
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", name, err)
		}
		return st
	}

	srv := mcpserver.New(openStore("init"), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 15; i++ {
			req, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      i + 1,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "pr_gate",
					"arguments": map[string]any{
						"action":     "watch",
						"repo":       "tree-db/treedb-repo-mcp",
						"pr":         900 + i,
						"agent_id":   "agent-deadlock",
						"session_id": "session-deadlock-0001",
					},
				},
			})
			if _, err := srv.HandleMessage(ctx, req); err != nil {
				t.Errorf("HandleMessage(%d): %v", i, err)
				return
			}
		}
	}()

	for i := 0; i < 5; i++ {
		if err := srv.SwapStore(openStore("swap")); err != nil {
			t.Fatalf("SwapStore(%d): %v", i, err)
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("deadlock detected between HandleMessage(pr_gate) and SwapStore")
	}
}

func TestPRGateTool_RejectsWatchOnReadOnlyServer(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	rw, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open(rw): %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("rw.Close: %v", err)
	}
	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("store.Open(ro): %v", err)
	}
	defer ro.Close()

	srv := mcpserver.New(ro, nil)
	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":     "watch",
				"repo":       "tree-db/treedb-repo-mcp",
				"pr":         654,
				"agent_id":   "agent-ro",
				"session_id": "session-ro-0001",
			},
		},
	})
	respBytes, err := srv.HandleMessage(context.Background(), req)
	if err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	respStr := string(respBytes)
	if !strings.Contains(respStr, `"isError":true`) || !strings.Contains(strings.ToLower(respStr), "daemon mode") {
		t.Fatalf("expected watch rejected on read-only server with daemon mode guidance, got: %s", respStr)
	}
}

func TestPRGateTool_AliasPrecedenceAndConcurrentAddRepoAliases(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "org/repo-a",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{
			{
				Name:       "org/repo-a",
				GitHubRepo: "gh-a/repo-a",
				Aliases:    []string{"org/repo-b", "shared-alias"},
				Path:       repoA,
				DataDir:    filepath.Join(tmp, "data", "a"),
				Pinned:     true,
			},
			{
				Name:       "org/repo-b",
				GitHubRepo: "gh-b/repo-b",
				Aliases:    []string{"shared-alias"},
				Path:       repoB,
				DataDir:    filepath.Join(tmp, "data", "b"),
				Pinned:     true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	callWatch := func(repo string, pr int) (coord.PRGateWatchResult, bool, string) {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      pr,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "pr_gate",
				"arguments": map[string]any{
					"action":     "watch",
					"repo":       repo,
					"pr":         pr,
					"agent_id":   "agent-prec",
					"session_id": "session-prec-0001",
				},
			},
		})
		raw, err := srv.HandleMessage(context.Background(), req)
		if err != nil {
			return coord.PRGateWatchResult{}, true, err.Error()
		}
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		_ = json.Unmarshal(raw, &resp)
		if resp.Result.IsError || len(resp.Result.Content) == 0 {
			return coord.PRGateWatchResult{}, true, string(raw)
		}
		var res coord.PRGateWatchResult
		_ = json.Unmarshal([]byte(resp.Result.Content[0].Text), &res)
		return res, false, ""
	}

	// 1. Primary name "org/repo-b" beats repo-a's alias "org/repo-b".
	res, isErr, msg := callWatch("org/repo-b", 10)
	if isErr || res.Watch.Repo != "gh-b/repo-b" {
		t.Fatalf("expected primary name org/repo-b -> gh-b/repo-b, got isErr=%v repo=%q msg=%s", isErr, res.Watch.Repo, msg)
	}

	// 2. Ambiguous alias "shared-alias" must NOT resolve to either repo.
	if res, isErr, _ := callWatch("shared-alias", 11); !isErr {
		t.Fatalf("expected ambiguous alias rejected, got %+v", res)
	}

	// 3. Concurrent AddRepoAliases + pr_gate watch under -race.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			_ = md.AddRepoAliases("org/repo-a", []string{"race-alias-a"})
		}
	}()
	for i := 0; i < 20; i++ {
		_, _, _ = callWatch("race-alias-a", 100+i)
	}
	<-done
}

func TestPRGateMCPTool_OmitsEphemeralMCPSessionID(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := mcpserver.New(st, nil)

	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":   "watch",
				"repo":     "tree-db/treedb-repo-mcp",
				"pr":       655,
				"agent_id": "agent-ephem",
			},
		},
	})
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Agent-Id", "agent-ephem")
	httpReq.Header.Set("Mcp-Session-Id", "mcp_deadbeef12345678")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httpReq)

	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Result.IsError || len(resp.Result.Content) == 0 {
		t.Fatalf("watch with Mcp-Session-Id failed: err=%v raw=%s", err, rec.Body.String())
	}
	var watchRes coord.PRGateWatchResult
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &watchRes); err != nil {
		t.Fatalf("unmarshal watch result: %v", err)
	}
	if len(watchRes.Watch.Subscribers) != 1 || watchRes.Watch.Subscribers[0].SessionID != "" {
		t.Fatalf("expected ephemeral mcp_ session omitted from subscription, got %+v", watchRes.Watch.Subscribers)
	}
	if strings.Contains(rec.Body.String(), "--session-id mcp_") {
		t.Fatalf("expected offline watcher nudge to omit mcp_ session id, got: %s", rec.Body.String())
	}

	// Explicitly supplied args.session_id must be preserved verbatim.
	reqExplicit, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":     "watch",
				"repo":       "tree-db/treedb-repo-mcp",
				"pr":         656,
				"agent_id":   "agent-ephem",
				"session_id": "mcp_explicit12345678",
			},
		},
	})
	httpReqExp := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqExplicit))
	httpReqExp.Header.Set("Content-Type", "application/json")
	httpReqExp.Header.Set("X-Agent-Id", "agent-ephem")
	recExp := httptest.NewRecorder()
	srv.ServeHTTP(recExp, httpReqExp)

	var respExp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recExp.Body.Bytes(), &respExp); err != nil || respExp.Result.IsError || len(respExp.Result.Content) == 0 {
		t.Fatalf("watch with explicit mcp_ session_id failed: err=%v raw=%s", err, recExp.Body.String())
	}
	var watchExp coord.PRGateWatchResult
	if err := json.Unmarshal([]byte(respExp.Result.Content[0].Text), &watchExp); err != nil {
		t.Fatalf("unmarshal explicit watch result: %v", err)
	}
	if len(watchExp.Watch.Subscribers) != 1 || watchExp.Watch.Subscribers[0].SessionID != "mcp_explicit12345678" {
		t.Fatalf("expected explicit session_id preserved, got %+v", watchExp.Watch.Subscribers)
	}
	if !strings.Contains(recExp.Body.String(), "--session-id mcp_explicit12345678") {
		t.Fatalf("expected offline watcher nudge to include explicitly supplied mcp_ session_id, got: %s", recExp.Body.String())
	}
}

func TestPRGatePoller_StartsWhenCoordInitiallyUnavailableAndRecovers(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var ready atomic.Bool
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 657, "state": "MERGED", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	// Create a Server with nil store/coord initially to simulate unavailable coord at startup.
	var closedSrv mcpserver.Server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Resolve coord via provider that fails until ready=true.
	var recoveredCoord *coord.Service
	coordProvider := func() (*coord.Service, error) {
		if !ready.Load() {
			return nil, os.ErrNotExist
		}
		return recoveredCoord, nil
	}

	wait := closedSrv.StartPRGatePoller(ctx, coord.PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "test-token",
		HTTPClient:    ts.Client(),
		Interval:      20 * time.Millisecond,
		CoordProvider: coordProvider,
	})
	defer func() {
		cancel()
		wait()
	}()

	w, err := closedSrv.PRGateWatcher()
	if err != nil || w == nil {
		t.Fatalf("expected PRGateWatcher initialized even when coord unavailable at startup, err=%v w=%v", err, w)
	}
	status, err := w.Status("", 0)
	if err != nil || !status.PollerRunning {
		t.Fatalf("expected poller running despite initial coord unavailability, err=%v status=%+v", err, status)
	}

	// Recover coord service and register a watch; poller must poll and deliver cleanly.
	svc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	recoveredCoord = svc
	ready.Store(true)

	if _, err := w.Watch(ctx, coord.PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        657,
		AgentID:   "agent-rec",
		SessionID: "session-rec-0001",
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		inbox, err := svc.Inbox(ctx, coord.InboxOptions{AgentID: "agent-rec", SessionID: "session-rec-0001"})
		if err == nil && inbox.UnreadCount == 1 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected recovered poller to deliver MERGED notification (hits=%d)", hits.Load())
}

func TestAgentActivity_AnonymousExcludesSessionPinnedMessages(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.New(st, nil)
	ctx := context.Background()

	// Send one unpinned normal message.
	sendReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_message",
			"arguments": map[string]any{
				"action":        "send",
				"from_agent_id": "sender-pub",
				"to_agent_id":   "target-pub",
				"repo":          "tree-db/treedb-repo-mcp",
				"subject":       "public-note",
				"body":          "visible to anonymous activity",
			},
		},
	})
	if raw, _ := srv.HandleMessage(ctx, sendReq); strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("agent_message send failed: %s", string(raw))
	}

	// Deliver one session-pinned pr_gate notification via PRGateWatcher.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 658, "state": "MERGED", "headRefOid": "2222222222222222222222222222222222222222"},
				},
			},
		})
	}))
	defer ts.Close()

	watcher, err := srv.PRGateWatcher()
	if err != nil {
		t.Fatalf("PRGateWatcher: %v", err)
	}
	watcher.Configure(coord.PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	if _, err := watcher.Watch(ctx, coord.PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        658,
		AgentID:   "target-priv",
		SessionID: "session-priv-0001",
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if err := watcher.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	// Anonymous agent_activity (no agent_id, no session_id) must exclude the session-pinned notification.
	actReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "agent_activity",
			"arguments": map[string]any{"repo": "tree-db/treedb-repo-mcp"},
		},
	})
	actRaw, _ := srv.HandleMessage(ctx, actReq)
	var actRPC struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(actRaw, &actRPC); err != nil || actRPC.Result.IsError || len(actRPC.Result.Content) == 0 {
		t.Fatalf("agent_activity failed: err=%v raw=%s", err, string(actRaw))
	}
	var actPayload struct {
		RecentMessages []coord.MessageRecord `json:"recent_messages"`
	}
	if err := json.Unmarshal([]byte(actRPC.Result.Content[0].Text), &actPayload); err != nil {
		t.Fatalf("unmarshal agent_activity: %v", err)
	}
	if len(actPayload.RecentMessages) != 1 || actPayload.RecentMessages[0].Subject != "public-note" {
		t.Fatalf("expected only unpinned public-note in anonymous agent_activity, got %+v", actPayload.RecentMessages)
	}

	// Dashboard ListMessages (ExcludeSessionPinned=false) must still retain both.
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	all := coordSvc.ListMessages(ctx, coord.MessageListOptions{Repo: "tree-db/treedb-repo-mcp", Limit: 15})
	if len(all) != 2 {
		t.Fatalf("expected dashboard ListMessages to still return 2 messages, got %d (%+v)", len(all), all)
	}
}

func TestPRGateMCPTool_Primary403And429DoNotPauseGovernorAnd403AbuseDoes(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}

	for _, tc := range []struct {
		name      string
		status    int
		headers   map[string]string
		body      string
		wantPause bool
	}{
		{
			name:      "primary_403_remaining_zero",
			status:    http.StatusForbidden,
			headers:   map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1893456000"},
			body:      `{"message":"API rate limit exceeded"}`,
			wantPause: false,
		},
		{
			name:      "primary_429_remaining_zero",
			status:    http.StatusTooManyRequests,
			headers:   map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1893456000"},
			body:      `{"message":"API rate limit exceeded"}`,
			wantPause: false,
		},
		{
			name:      "secondary_403_abuse_detection",
			status:    http.StatusForbidden,
			headers:   nil,
			body:      `{"message":"You have triggered an abuse detection mechanism"}`,
			wantPause: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gov := autoreview.NewGitHubQuotaGovernor()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()

			watcher := coord.NewPRGateWatcher(coordSvc, coord.PRGateConfig{
				Endpoint:      ts.URL + "/graphql",
				Token:         "test-token",
				HTTPClient:    ts.Client(),
				QuotaObserver: gov,
			})
			ctx := context.Background()
			_, _ = watcher.Watch(ctx, coord.PRGateWatchInput{
				Repo:      "tree-db/treedb-repo-mcp",
				PR:        660,
				AgentID:   "agent-gov",
				SessionID: "session-gov-0001",
			})
			if err := watcher.PollOnce(ctx); err == nil {
				t.Fatalf("expected rate-limit error for %s", tc.name)
			}
			_, paused := gov.BackoffUntil()
			if paused != tc.wantPause {
				t.Fatalf("%s: gov.BackoffUntil() paused=%v, want %v", tc.name, paused, tc.wantPause)
			}
		})
	}
}

type failingMCPHTTPWriter struct {
	header     http.Header
	status     int
	failWrite  bool
	failFlush  bool
	onFlush    func()
	buf        bytes.Buffer
}

func (f *failingMCPHTTPWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}
func (f *failingMCPHTTPWriter) WriteHeader(code int) { f.status = code }
func (f *failingMCPHTTPWriter) Write(p []byte) (int, error) {
	if f.failWrite {
		return 0, http.ErrAbortHandler
	}
	return f.buf.Write(p)
}
func (f *failingMCPHTTPWriter) Flush() {}
func (f *failingMCPHTTPWriter) FlushError() error {
	if f.failFlush {
		return http.ErrAbortHandler
	}
	if f.onFlush != nil {
		f.onFlush()
	}
	return nil
}

type failingStdioWriter struct{}

func (failingStdioWriter) Write([]byte) (int, error) { return 0, http.ErrAbortHandler }

func TestServeHTTP_AndServeStdio_WaitWriteFailureRollsBackClaim(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		RepoDir:       tmp,
		DataDir:       filepath.Join(tmp, "db"),
		GitHubRepo:    "tree-db/treedb-repo-mcp",
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.New(st, nil)

	ctx := context.Background()
	const agentID = "agent-mcp-wf"
	const sessID = "session-mcp-wf-01"
	const repo = "tree-db/treedb-repo-mcp"

	sendViaMCP := func(subject, body string) string {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "agent_message",
				"arguments": map[string]any{
					"action":        "send",
					"from_agent_id": "sender-mwf",
					"to_agent_id":   agentID,
					"repo":          repo,
					"subject":       subject,
					"body":          body,
				},
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("sendViaMCP status=%d body=%s", rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Result.Content) == 0 {
			t.Fatalf("decode sendViaMCP envelope: err=%v body=%s", err, rec.Body.String())
		}
		var sent coord.MessageRecord
		if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &sent); err != nil {
			t.Fatalf("decode sent message: err=%v text=%s", err, env.Result.Content[0].Text)
		}
		return sent.ID
	}

	seedID := sendViaMCP("seed", "seed")
	time.Sleep(2 * time.Millisecond)
	msgID := sendViaMCP("m1", "m1")

	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_message",
			"arguments": map[string]any{
				"action":      "wait",
				"agent_id":    agentID,
				"session_id":  sessID,
				"repo":        repo,
				"after_id":    seedID,
				"timeout_sec": 1,
				"limit":       1,
			},
		},
	})

	// 1. HTTP Write failure rolls back claim.
	fwWrite := &failingMCPHTTPWriter{failWrite: true}
	req1 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqBody))
	req1.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(fwWrite, req1)

	// 2. HTTP FlushError failure rolls back claim.
	fwFlush := &failingMCPHTTPWriter{failFlush: true}
	req2 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(fwFlush, req2)

	// 3. Stdio write failure rolls back claim.
	if err := srv.ServeStdio(ctx, bytes.NewReader(append(append([]byte{}, reqBody...), '\n')), failingStdioWriter{}); err == nil {
		t.Fatal("expected ServeStdio write error")
	}

	// 4. Subsequent successful HTTP wait with the exact same cursor MUST receive msg.
	rec := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqBody))
	req4.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rec, req4)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on retry MCP wait, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), msgID) {
		t.Fatalf("expected retry MCP wait response to contain %s, got %s", msgID, rec.Body.String())
	}

	// 5. After successful HTTP wait, the durable delivery marker MUST suppress redelivery.
	recDup := httptest.NewRecorder()
	req5 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqBody))
	req5.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(recDup, req5)
	if recDup.Code != http.StatusOK {
		t.Fatalf("expected 200 on duplicate-check HTTP wait, got %d body=%s", recDup.Code, recDup.Body.String())
	}
	if strings.Contains(recDup.Body.String(), msgID) || !strings.Contains(recDup.Body.String(), `\"timed_out\":true`) {
		t.Fatalf("expected msg %s durably committed and NOT redelivered after HTTP wait, got %s", msgID, recDup.Body.String())
	}

	// 6. Verify successful ServeStdio wait also persists the durable marker and suppresses redelivery.
	time.Sleep(2 * time.Millisecond)
	msg2ID := sendViaMCP("m2", "m2")
	reqBody2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_message",
			"arguments": map[string]any{
				"action":      "wait",
				"agent_id":    agentID,
				"session_id":  sessID,
				"repo":        repo,
				"after_id":    msgID,
				"timeout_sec": 1,
				"limit":       1,
			},
		},
	})
	var stdioOut bytes.Buffer
	if err := srv.ServeStdio(ctx, bytes.NewReader(append(append([]byte{}, reqBody2...), '\n')), &stdioOut); err != nil {
		t.Fatalf("ServeStdio wait msg2: %v", err)
	}
	if !strings.Contains(stdioOut.String(), msg2ID) {
		t.Fatalf("expected ServeStdio wait to deliver %s, got %s", msg2ID, stdioOut.String())
	}
	var stdioDup bytes.Buffer
	if err := srv.ServeStdio(ctx, bytes.NewReader(append(append([]byte{}, reqBody2...), '\n')), &stdioDup); err != nil {
		t.Fatalf("ServeStdio dup-check msg2: %v", err)
	}
	if strings.Contains(stdioDup.String(), msg2ID) || !strings.Contains(stdioDup.String(), `\"timed_out\":true`) {
		t.Fatalf("expected msg %s durably committed and NOT redelivered after ServeStdio wait, got %s", msg2ID, stdioDup.String())
	}
}

func TestServeHTTP_PiggybackWriteFailureRollsBackClaim(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		RepoDir:       tmp,
		DataDir:       filepath.Join(tmp, "db"),
		GitHubRepo:    "tree-db/treedb-repo-mcp",
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := mcpserver.New(st, nil)

	const agentID = "agent-mcp-pgfail"
	const sessID = "session-mcp-pgfail-01"
	const repo = "tree-db/treedb-repo-mcp"

	sendBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_message",
			"arguments": map[string]any{
				"action":        "send",
				"from_agent_id": "sender-pg",
				"to_agent_id":   agentID,
				"repo":          repo,
				"subject":       "pg",
				"body":          "piggyback",
			},
		},
	})
	recSend := httptest.NewRecorder()
	reqSend := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(sendBody))
	reqSend.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(recSend, reqSend)
	if recSend.Code != http.StatusOK {
		t.Fatalf("send failed: status=%d body=%s", recSend.Code, recSend.Body.String())
	}
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recSend.Body.Bytes(), &env); err != nil || len(env.Result.Content) == 0 {
		t.Fatalf("decode send envelope: err=%v body=%s", err, recSend.Body.String())
	}
	var sent coord.MessageRecord
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &sent); err != nil {
		t.Fatalf("decode sent message: err=%v text=%s", err, env.Result.Content[0].Text)
	}

	// Trigger piggyback via list_repos on a failing HTTP response writer.
	pgBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_activity",
			"arguments": map[string]any{
				"agent_id":   agentID,
				"session_id": sessID,
			},
		},
	})
	fw := &failingMCPHTTPWriter{failWrite: true}
	reqPG := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(pgBody))
	reqPG.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(fw, reqPG)

	// Because the HTTP write failed, the piggyback claim AND watermark MUST roll back
	// so a subsequent explicit wait STILL receives the message.
	waitBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_message",
			"arguments": map[string]any{
				"action":      "wait",
				"agent_id":    agentID,
				"session_id":  sessID,
				"repo":        repo,
				"timeout_sec": 1,
				"limit":       1,
			},
		},
	})
	recWait := httptest.NewRecorder()
	reqWait := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(waitBody))
	reqWait.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(recWait, reqWait)
	if recWait.Code != http.StatusOK || !strings.Contains(recWait.Body.String(), sent.ID) {
		t.Fatalf("expected msg %s recoverable in wait after piggyback write failure, status=%d body=%s", sent.ID, recWait.Code, recWait.Body.String())
	}
}

func TestServeHTTP_PostFlushCancelStillCommitsPiggyback(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		RepoDir:       tmp,
		DataDir:       filepath.Join(tmp, "db"),
		GitHubRepo:    "tree-db/treedb-repo-mcp",
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.New(st, nil)
	const agentID = "agent-postflush-piggy"
	const sessID = "sess-postflush-piggy"
	const repo = "tree-db/treedb-repo-mcp"

	sendBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_message",
			"arguments": map[string]any{
				"action":        "send",
				"from_agent_id": "owner",
				"to_agent_id":   agentID,
				"repo":          repo,
				"subject":       "once",
				"body":          "deliver exactly once",
			},
		},
	})
	recSend := httptest.NewRecorder()
	reqSend := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(sendBody))
	reqSend.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(recSend, reqSend)
	if recSend.Code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", recSend.Code, recSend.Body.String())
	}

	pgBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "memory_recall",
			"arguments": map[string]any{
				"query": "once",
			},
		},
	})
	reqCtx, cancel := context.WithCancel(context.Background())
	fw := &failingMCPHTTPWriter{onFlush: cancel}
	req1 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(pgBody)).WithContext(reqCtx)
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("X-Agent-Id", agentID)
	req1.Header.Set("Mcp-Session-Id", sessID)
	srv.ServeHTTP(fw, req1)
	if !strings.Contains(fw.buf.String(), "[TREEDB PUSH:") {
		t.Fatalf("expected first response to carry piggyback push, got %s", fw.buf.String())
	}

	// Because Write + Flush succeeded before ctx cancellation, the second call MUST NOT duplicate it.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(pgBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Agent-Id", agentID)
	req2.Header.Set("Mcp-Session-Id", sessID)
	srv.ServeHTTP(rec2, req2)
	if strings.Contains(rec2.Body.String(), "[TREEDB PUSH:") {
		t.Fatalf("expected no duplicate piggyback push after post-flush cancel, got %s", rec2.Body.String())
	}
}

func TestPRGateTool_ExplicitEmptySessionIDConsistentForWatchAndUnwatch(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		RepoDir:       tmp,
		DataDir:       filepath.Join(tmp, "db"),
		GitHubRepo:    "tree-db/treedb-repo-mcp",
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.New(st, nil)
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-empty-sid"
	const mcpSess = "mcp_empty_sid_01"
	const canonSess = "canon-empty-sid-01"

	callTool := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", mcpSess)
		req.Header.Set("X-Agent-Id", agentID)
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d: %s", name, rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Result.Content) == 0 {
			t.Fatalf("decode %s envelope: err=%v body=%s", name, err, rec.Body.String())
		}
		return env.Result.Content[0].Text, env.Result.IsError
	}

	// Bind mcpSess -> canonSess.
	if out, isErr := callTool("agent_activity", map[string]any{
		"agent_id":   agentID,
		"session_id": canonSess,
		"repo":       repo,
		"status":     "working",
		"summary":    "Bind canonical session",
		"heartbeat":  true,
	}); isErr {
		t.Fatalf("agent_activity bind failed: %s", out)
	}

	// 1. Explicit session_id: "" on watch creates a sessionless watch (not canonSess).
	if out, isErr := callTool("pr_gate", map[string]any{
		"action":     "watch",
		"repo":       repo,
		"pr":         901,
		"session_id": "",
	}); isErr {
		t.Fatalf("pr_gate watch(session_id=\"\") failed: %s", out)
	}
	statusOut, isErr := callTool("pr_gate", map[string]any{
		"action": "status",
		"repo":   repo,
		"pr":     901,
	})
	if isErr {
		t.Fatalf("pr_gate status 901 failed: %s", statusOut)
	}
	var st901 coord.PRGateStatusResult
	if err := json.Unmarshal([]byte(statusOut), &st901); err != nil {
		t.Fatalf("decode status 901: %v (%s)", err, statusOut)
	}
	if st901.Watch == nil || len(st901.Watch.Subscribers) != 1 || st901.Watch.Subscribers[0].SessionID != "" {
		t.Fatalf("expected sessionless subscriber for explicit session_id=\"\", got %+v", st901.Watch)
	}

	// 2. Explicit session_id: "" on unwatch removes that exact sessionless watch.
	unwatchOut, isErr := callTool("pr_gate", map[string]any{
		"action":     "unwatch",
		"repo":       repo,
		"pr":         901,
		"session_id": "",
	})
	if isErr {
		t.Fatalf("pr_gate unwatch(session_id=\"\") failed: %s", unwatchOut)
	}
	var unw coord.PRGateUnwatchResult
	if err := json.Unmarshal([]byte(unwatchOut), &unw); err != nil || !unw.Removed || !unw.WatchExpired {
		t.Fatalf("expected explicit empty session_id unwatch to remove sessionless watch, err=%v res=%+v", err, unw)
	}

	// 3. Omitting session_id on watch still infers canonSess from the bound session.
	if out, isErr := callTool("pr_gate", map[string]any{
		"action": "watch",
		"repo":   repo,
		"pr":     902,
	}); isErr {
		t.Fatalf("pr_gate watch(omitted session_id) failed: %s", out)
	}
	statusOut2, isErr := callTool("pr_gate", map[string]any{
		"action": "status",
		"repo":   repo,
		"pr":     902,
	})
	if isErr {
		t.Fatalf("pr_gate status 902 failed: %s", statusOut2)
	}
	var st902 coord.PRGateStatusResult
	if err := json.Unmarshal([]byte(statusOut2), &st902); err != nil {
		t.Fatalf("decode status 902: %v (%s)", err, statusOut2)
	}
	if st902.Watch == nil || len(st902.Watch.Subscribers) != 1 || st902.Watch.Subscribers[0].SessionID != canonSess {
		t.Fatalf("expected inferred canonical session %q when session_id omitted, got %+v", canonSess, st902.Watch)
	}
}
