package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

func callToolJSON(t *testing.T, srv *Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	respBytes, err := srv.HandleMessage(context.Background(), raw)
	if err != nil {
		t.Fatalf("HandleMessage %s: %v", name, err)
	}
	var resp struct {
		Result toolCallResult `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &resp); err != nil {
		t.Fatalf("unmarshal response %s: %v", name, err)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected rpc error for %s: %+v", name, resp.Error)
	}
	if len(resp.Result.Content) == 0 {
		t.Fatalf("empty content for %s", name)
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestMultiRepoMCPRoutingAndFanOut(t *testing.T) {
	tmp := t.TempDir()
	repoGomap := filepath.Join(tmp, "gomap")
	repoPhysics := filepath.Join(tmp, "physics")
	if err := os.MkdirAll(repoGomap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoPhysics, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoGomap, "treedb.go"), []byte("package treedb\n\nfunc AtomicFenceFlush() int {\n\treturn 7\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoPhysics, "holonomy.go"), []byte("package physics\n\nfunc GaugeCurvatureTrace() float64 {\n\t// uses AtomicFenceFlush conceptually\n\treturn 3.14\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgA, err := config.DefaultConfig(repoGomap)
	if err != nil {
		t.Fatal(err)
	}
	cfgA.DataDir = filepath.Join(tmp, "data-gomap")
	cfgA.DisableGitHub = true
	cfgA.DisableWatch = true
	cfgA.GitPollInterval = 0

	cfgB, err := config.DefaultConfig(repoPhysics)
	if err != nil {
		t.Fatal(err)
	}
	cfgB.DataDir = filepath.Join(tmp, "data-physics")
	cfgB.DisableGitHub = true
	cfgB.DisableWatch = true
	cfgB.GitPollInterval = 0

	md, err := daemon.NewMulti([]config.NamedRepoConfig{
		{Name: "snissn/gomap", Config: cfgA},
		{Name: "snissn/physics", Config: cfgB},
	}, filepath.Join(tmp, "multi.sock"), "", daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	defer md.Close()

	if _, err := md.TriggerSyncAll(context.Background(), true, false, false); err != nil {
		t.Fatalf("TriggerSyncAll: %v", err)
	}

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	// 1. list_repos
	txt, isErr := callToolJSON(t, srv, "list_repos", nil)
	if isErr {
		t.Fatalf("list_repos error: %s", txt)
	}
	var listResp struct {
		MultiRepo bool                 `json:"multi_repo"`
		RepoCount int                  `json:"repo_count"`
		Repos     []daemon.RepoSummary `json:"repos"`
	}
	if err := json.Unmarshal([]byte(txt), &listResp); err != nil {
		t.Fatal(err)
	}
	if !listResp.MultiRepo || listResp.RepoCount != 2 {
		t.Fatalf("unexpected list_repos: %+v", listResp)
	}

	// 2. Scoped search_code with full name & unambiguous suffix
	txt, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "snissn/gomap",
		"query": "AtomicFenceFlush",
	})
	if isErr {
		t.Fatalf("search_code scoped error: %s", txt)
	}
	var codeRes search.Response
	if err := json.Unmarshal([]byte(txt), &codeRes); err != nil {
		t.Fatal(err)
	}
	if len(codeRes.Hits) != 1 || codeRes.Hits[0].Repo != "snissn/gomap" || codeRes.Hits[0].Path != "treedb.go" {
		t.Fatalf("unexpected scoped hits: %+v", codeRes.Hits)
	}

	// Unambiguous suffix "physics"
	txt, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "physics",
		"query": "GaugeCurvatureTrace",
	})
	if isErr {
		t.Fatalf("search_code suffix error: %s", txt)
	}
	codeRes = search.Response{}
	if err := json.Unmarshal([]byte(txt), &codeRes); err != nil {
		t.Fatal(err)
	}
	if len(codeRes.Hits) != 1 || codeRes.Hits[0].Repo != "snissn/physics" {
		t.Fatalf("unexpected suffix hits: %+v", codeRes.Hits)
	}

	// 3. Cross-repo fan-out when repo is omitted
	txt, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"query": "AtomicFenceFlush",
	})
	if isErr {
		t.Fatalf("search_code fanout error: %s", txt)
	}
	codeRes = search.Response{}
	if err := json.Unmarshal([]byte(txt), &codeRes); err != nil {
		t.Fatal(err)
	}
	if len(codeRes.Hits) != 2 || len(codeRes.Snapshots) != 2 {
		t.Fatalf("expected 2 fanout hits and 2 snapshots, got hits=%d snapshots=%d", len(codeRes.Hits), len(codeRes.Snapshots))
	}

	// 4. Cross-repo find_symbol
	txt, isErr = callToolJSON(t, srv, "find_symbol", map[string]any{
		"name": "GaugeCurvatureTrace",
	})
	if isErr {
		t.Fatalf("find_symbol error: %s", txt)
	}
	var symRes search.SymbolResponse
	if err := json.Unmarshal([]byte(txt), &symRes); err != nil {
		t.Fatal(err)
	}
	if len(symRes.Hits) != 1 || symRes.Hits[0].Repo != "snissn/physics" {
		t.Fatalf("unexpected symbol hits: %+v", symRes.Hits)
	}

	// 5. get_file_context requires repo in multi-repo mode
	txt, isErr = callToolJSON(t, srv, "get_file_context", map[string]any{
		"path": "treedb.go",
	})
	if !isErr || !strings.Contains(txt, "repo is required") {
		t.Fatalf("expected repo required error, got isErr=%v txt=%q", isErr, txt)
	}
	txt, isErr = callToolJSON(t, srv, "get_file_context", map[string]any{
		"repo": "snissn/gomap",
		"path": "treedb.go",
	})
	if isErr {
		t.Fatalf("get_file_context scoped error: %s", txt)
	}

	// 6. status (unified vs scoped)
	txt, isErr = callToolJSON(t, srv, "status", nil)
	if isErr {
		t.Fatalf("status multi error: %s", txt)
	}
	var mStatus daemon.MultiStatusReport
	if err := json.Unmarshal([]byte(txt), &mStatus); err != nil {
		t.Fatal(err)
	}
	if !mStatus.MultiRepo || mStatus.RepoCount != 2 {
		t.Fatalf("unexpected multi status: %+v", mStatus)
	}

	// 7. sync_now targeted vs all
	txt, isErr = callToolJSON(t, srv, "sync_now", map[string]any{
		"target_repo": "snissn/gomap",
		"github":      false,
	})
	if isErr {
		t.Fatalf("sync_now targeted error: %s", txt)
	}
	txt, isErr = callToolJSON(t, srv, "sync_now", map[string]any{
		"github": false,
	})
	if isErr {
		t.Fatalf("sync_now all error: %s", txt)
	}
}

func TestMultiRepoCommitPinnedMCPQuery(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "gomap")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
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
	git("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "wal.go"), []byte("package wal\nfunc MainBase() string { return \"main_only_token\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "main base")
	mainSHA := git("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0

	md, err := daemon.NewMulti([]config.NamedRepoConfig{
		{Name: "snissn/gomap", Config: cfg},
	}, config.DefaultSocketPath(tmp, "m.sock", "m"), "", daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()
	if _, err := md.TriggerSyncAll(context.Background(), true, false, false); err != nil {
		t.Fatal(err)
	}

	// Commit 2 commits ahead on a feature branch without syncing
	git("checkout", "-b", "feat/atomic")
	if err := os.WriteFile(filepath.Join(repoDir, "wal.go"), []byte("package wal\nfunc AtomicFence() string { return \"atomic_branch_marker\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "branch commit")
	featSHA := git("rev-parse", "HEAD")
	git("checkout", "main")

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatal(err)
	}

	txt, isErr := callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "snissn/gomap",
		"ref":   featSHA,
		"query": "atomic_branch_marker|nonexistent_baz",
	})
	if isErr {
		t.Fatalf("search_code commit-pinned error: %s", txt)
	}
	var res search.Response
	if err := json.Unmarshal([]byte(txt), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Repo != "snissn/gomap" || res.Snapshot == nil || res.Snapshot.VerifiedCommit != featSHA || res.Snapshot.BaseCommit != mainSHA {
		t.Fatalf("unexpected commit-pinned multi-repo response: %+v", res)
	}

	txt, isErr = callToolJSON(t, srv, "get_file_context", map[string]any{
		"repo": "snissn/gomap",
		"ref":  featSHA,
		"path": "wal.go",
	})
	if isErr {
		t.Fatalf("get_file_context commit-pinned error: %s", txt)
	}
	if !strings.Contains(txt, "atomic_branch_marker") || !strings.Contains(txt, featSHA) {
		t.Fatalf("unexpected get_file_context output: %s", txt)
	}

	// Retain a code-linked memory at mainSHA and verify drift warning when recalled at featSHA
	txt, isErr = callToolJSON(t, srv, "memory_retain", map[string]any{
		"repo":              "snissn/gomap",
		"kind":              "decision",
		"title":             "WAL fence invariant",
		"body":              "MainBase protects WAL durability boundaries.",
		"linked_paths":      []string{"wal.go"},
		"linked_commit_sha": mainSHA,
	})
	if isErr {
		t.Fatalf("memory_retain error: %s", txt)
	}
	var retained struct {
		ID   string `json:"id"`
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal([]byte(txt), &retained); err != nil {
		t.Fatal(err)
	}
	if retained.ID == "" || retained.Repo != "snissn/gomap" {
		t.Fatalf("unexpected retained memory: %+v", retained)
	}

	txt, isErr = callToolJSON(t, srv, "memory_recall", map[string]any{
		"repo":  "snissn/gomap",
		"query": "WAL durability",
		"ref":   featSHA,
	})
	if isErr {
		t.Fatalf("memory_recall error: %s", txt)
	}
	if (!strings.Contains(txt, `"stale_code_warning":true`) && !strings.Contains(txt, `"stale_code_warning": true`)) || !strings.Contains(txt, `"wal.go"`) {
		t.Fatalf("expected stale_code_warning on wal.go at featSHA, got: %s", txt)
	}

	txt, isErr = callToolJSON(t, srv, "memory_invalidate", map[string]any{
		"repo":   "snissn/gomap",
		"id":     retained.ID,
		"reason": "superseded by AtomicFence",
	})
	if isErr {
		t.Fatalf("memory_invalidate error: %s", txt)
	}
	if !strings.Contains(txt, `"active":false`) && !strings.Contains(txt, `"active": false`) {
		t.Fatalf("expected active: false after invalidate, got: %s", txt)
	}
}

func TestMultiRepoMCPAliasesAndListRepos(t *testing.T) {
	tmp := t.TempDir()
	repoAstra := filepath.Join(tmp, "astra-work")
	repoOther := filepath.Join(tmp, "other")
	if err := os.MkdirAll(repoAstra, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoOther, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoAstra, "planner.go"), []byte("package astra\n\nfunc AstraKernelPlan() string { return \"kpx_alias_token\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoOther, "other.go"), []byte("package other\n\nfunc OtherHelper() string { return \"other_token\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgAstra, err := config.DefaultConfig(repoAstra)
	if err != nil {
		t.Fatal(err)
	}
	cfgAstra.DataDir = filepath.Join(tmp, "data-astra")
	cfgAstra.DisableGitHub = true
	cfgAstra.DisableWatch = true
	cfgAstra.GitPollInterval = 0

	cfgOther, err := config.DefaultConfig(repoOther)
	if err != nil {
		t.Fatal(err)
	}
	cfgOther.DataDir = filepath.Join(tmp, "data-other")
	cfgOther.DisableGitHub = true
	cfgOther.DisableWatch = true
	cfgOther.GitPollInterval = 0

	md, err := daemon.NewMulti([]config.NamedRepoConfig{
		{Name: "snissn/astra-work", Aliases: []string{"snissn/kpx-work", "snissn/shared-alias"}, Config: cfgAstra},
		{Name: "snissn/other", Aliases: []string{"snissn/shared-alias"}, Config: cfgOther},
	}, config.DefaultSocketPath(tmp, "mcp-alias.sock", "mcp-alias"), "", daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	defer md.Close()

	if _, err := md.TriggerSyncAll(context.Background(), true, false, false); err != nil {
		t.Fatalf("TriggerSyncAll: %v", err)
	}

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	// 1. list_repos exposes aliases on snissn/astra-work
	txt, isErr := callToolJSON(t, srv, "list_repos", nil)
	if isErr {
		t.Fatalf("list_repos error: %s", txt)
	}
	var listResp struct {
		Repos []daemon.RepoSummary `json:"repos"`
	}
	if err := json.Unmarshal([]byte(txt), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Repos) != 2 {
		t.Fatalf("expected 2 repos, got %d", len(listResp.Repos))
	}
	wantAliases := []string{"snissn/kpx-work", "snissn/shared-alias"}
	if !reflect.DeepEqual(listResp.Repos[0].Aliases, wantAliases) {
		t.Fatalf("list_repos aliases = %v, want %v", listResp.Repos[0].Aliases, wantAliases)
	}

	// 2. search_code(repo="snissn/kpx-work") resolves via exact alias
	txt, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "snissn/kpx-work",
		"query": "AstraKernelPlan",
	})
	if isErr {
		t.Fatalf("search_code exact alias error: %s", txt)
	}
	var codeRes search.Response
	if err := json.Unmarshal([]byte(txt), &codeRes); err != nil {
		t.Fatal(err)
	}
	if len(codeRes.Hits) != 1 || codeRes.Hits[0].Repo != "snissn/astra-work" {
		t.Fatalf("unexpected exact alias hits: %+v", codeRes.Hits)
	}

	// 3. search_code(repo="kpx-work") resolves via alias suffix
	txt, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "kpx-work",
		"query": "AstraKernelPlan",
	})
	if isErr {
		t.Fatalf("search_code alias suffix error: %s", txt)
	}
	codeRes = search.Response{}
	if err := json.Unmarshal([]byte(txt), &codeRes); err != nil {
		t.Fatal(err)
	}
	if len(codeRes.Hits) != 1 || codeRes.Hits[0].Repo != "snissn/astra-work" {
		t.Fatalf("unexpected alias suffix hits: %+v", codeRes.Hits)
	}

	// 4. Ambiguous alias returns an error
	txt, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "snissn/shared-alias",
		"query": "AstraKernelPlan",
	})
	if !isErr || !strings.Contains(txt, "ambiguous repo") {
		t.Fatalf("expected ambiguous repo error, got isErr=%v txt=%q", isErr, txt)
	}

	// 5. Non-multiCtrl fallback Server.buildMultiStatusReport also exposes aliases in list_repos
	mounted := md.Repos()
	fallbackSrv, err := NewMulti([]RepoTarget{
		{Name: mounted[0].Name, Aliases: mounted[0].Aliases, Store: mounted[0].Store, Engine: mounted[0].Engine, Memory: mounted[0].Memory, Ctrl: mounted[0].Daemon},
		{Name: mounted[1].Name, Aliases: mounted[1].Aliases, Store: mounted[1].Store, Engine: mounted[1].Engine, Memory: mounted[1].Memory, Ctrl: mounted[1].Daemon},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti fallback: %v", err)
	}
	txt, isErr = callToolJSON(t, fallbackSrv, "list_repos", nil)
	if isErr {
		t.Fatalf("fallback list_repos error: %s", txt)
	}
	listResp.Repos = nil
	if err := json.Unmarshal([]byte(txt), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Repos) != 2 || !reflect.DeepEqual(listResp.Repos[0].Aliases, wantAliases) {
		t.Fatalf("fallback list_repos aliases = %+v, want %v", listResp.Repos, wantAliases)
	}
	if tgt, err := fallbackSrv.resolveOneTarget("kpx-work"); err != nil || tgt.Name != "snissn/astra-work" {
		t.Fatalf("fallback resolveOneTarget(kpx-work) = (%+v, %v), want snissn/astra-work", tgt, err)
	}
}

func TestMultiRepoMCPRegisterAliasesIncludeExtBatchContextAndRace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "alpha")
	repoB := filepath.Join(tmp, "beta")
	for _, dir := range []string{repoA, filepath.Join(repoB, "pkg")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoA, "alpha.go"), []byte("package alpha\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "pkg", "one.go"), []byte("package pkg\nfunc One() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "pkg", "two.json"), []byte("{\n  \"marker\": \"json_ext_mcp_token\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "data"),
		AllowRepoAdmin:    true,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "org/alpha",
				Path:    repoA,
				DataDir: filepath.Join(tmp, "data", "alpha-db"),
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
	defer md.Close()

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	rawReg, isErr := callToolJSON(t, srv, "register_repo", map[string]any{
		"name":               "org/beta",
		"path":               repoB,
		"aliases":            []string{"beta-short", "BETA-ALT"},
		"include_extensions": []string{".json"},
		"wait_lexical_sec":   15,
	})
	if isErr {
		t.Fatalf("register_repo org/beta error: %s", rawReg)
	}
	var regResp daemon.RegisterRepoResult
	if err := json.Unmarshal([]byte(rawReg), &regResp); err != nil {
		t.Fatalf("unmarshal register_repo: %v\nraw=%s", err, rawReg)
	}
	wantAliases := []string{"beta-short", "BETA-ALT"}
	if regResp.Name != "org/beta" || !reflect.DeepEqual(regResp.Aliases, wantAliases) {
		t.Fatalf("register_repo resp = %+v, want name=org/beta aliases=%v", regResp, wantAliases)
	}
	if !reflect.DeepEqual(regResp.IncludeExtensions, []string{"json"}) {
		t.Fatalf("register_repo include_extensions = %v, want [json]", regResp.IncludeExtensions)
	}

	// Conflicting include_extensions on already-mounted repo must fail closed.
	rawConflict, isErr := callToolJSON(t, srv, "register_repo", map[string]any{
		"path":               repoB,
		"include_extensions": []string{".yaml"},
	})
	if !isErr || !strings.Contains(strings.ToLower(rawConflict), "include_extensions") {
		t.Fatalf("expected fail-closed include_extensions mismatch, isErr=%v raw=%s", isErr, rawConflict)
	}

	// Re-registering with extra alias merges cleanly without losing initial aliases.
	rawMerge, isErr := callToolJSON(t, srv, "register_repo", map[string]any{
		"name":    "org/beta",
		"path":    repoB,
		"aliases": []string{"beta-merged"},
	})
	if isErr {
		t.Fatalf("register_repo alias merge error: %s", rawMerge)
	}
	var mergeResp struct {
		Aliases []string `json:"aliases"`
	}
	if err := json.Unmarshal([]byte(rawMerge), &mergeResp); err != nil {
		t.Fatalf("unmarshal merge resp: %v", err)
	}
	wantMerged := []string{"beta-short", "BETA-ALT", "beta-merged"}
	if !reflect.DeepEqual(mergeResp.Aliases, wantMerged) {
		t.Fatalf("merged aliases = %v, want %v", mergeResp.Aliases, wantMerged)
	}

	// Search by newly registered alias to verify both alias resolution and include_extensions indexing.
	rawSearch, isErr := callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "beta-short",
		"query": "json_ext_mcp_token",
	})
	if isErr || !strings.Contains(rawSearch, "pkg/two.json") {
		t.Fatalf("search_code via alias failed: isErr=%v raw=%s", isErr, rawSearch)
	}

	// Batch get_file_context via merged alias against multi-repo server.
	rawBatch, isErr := callToolJSON(t, srv, "get_file_context", map[string]any{
		"repo": "beta-merged",
		"paths": []map[string]any{
			{"path": "pkg/one.go", "start_line": 1, "end_line": 2},
			{"path": "pkg/two.json", "start_line": 1, "end_line": 3},
			{"path": "pkg/missing.go"},
		},
	})
	if isErr {
		t.Fatalf("batch get_file_context error: %s", rawBatch)
	}
	var batchResp struct {
		Repo  string `json:"repo"`
		Files []struct {
			Path    string `json:"path"`
			Content string `json:"content"`
			Error   string `json:"error"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(rawBatch), &batchResp); err != nil {
		t.Fatalf("unmarshal batch get_file_context: %v\nraw=%s", err, rawBatch)
	}
	if batchResp.Repo != "org/beta" || len(batchResp.Files) != 3 {
		t.Fatalf("unexpected batch response: %+v", batchResp)
	}
	if !strings.Contains(batchResp.Files[0].Content, "func One()") {
		t.Fatalf("unexpected first file content: %+v", batchResp.Files[0])
	}
	if !strings.Contains(batchResp.Files[1].Content, "json_ext_mcp_token") {
		t.Fatalf("unexpected second file content: %+v", batchResp.Files[1])
	}
	if batchResp.Files[2].Error == "" {
		t.Fatalf("expected per-item error for missing.go, got %+v", batchResp.Files[2])
	}

	// Concurrent allTargets() reads and AddRepoAliases mutations under -race.
	doneA := make(chan string, 1)
	doneB := make(chan string, 1)
	go func() {
		for i := 0; i < 40; i++ {
			targets := srv.allTargets()
			if len(targets) < 2 {
				doneA <- "expected >= 2 targets"
				return
			}
		}
		doneA <- ""
	}()
	go func() {
		for i := 0; i < 40; i++ {
			if err := md.AddRepoAliases("org/beta", []string{"race-alias"}); err != nil {
				doneB <- err.Error()
				return
			}
		}
		doneB <- ""
	}()
	if msg := <-doneA; msg != "" {
		t.Fatal(msg)
	}
	if msg := <-doneB; msg != "" {
		t.Fatal(msg)
	}
}

func TestRepoAliasesFromEntriesIncludesUnambiguousAliasAndGitHubSuffixes(t *testing.T) {
	entries := []repoCanonicalEntry{
		{
			Name:       "org/new",
			Aliases:    []string{"org/old", "org/other", "shared-alias"},
			GitHubRepo: "org/gh-alias",
		},
		{
			Name:    "org/other",
			Aliases: []string{"shared-alias"},
		},
	}
	got := repoAliasesFromEntries(entries, "org/new")
	has := func(want string) bool {
		for _, v := range got {
			if v == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"org/new", "new", "org/old", "old", "org/gh-alias", "gh-alias"} {
		if !has(want) {
			t.Fatalf("repoAliasesFromEntries(org/new) = %v, missing %q", got, want)
		}
	}
	for _, forbid := range []string{"org/other", "other", "shared-alias"} {
		if has(forbid) {
			t.Fatalf("repoAliasesFromEntries(org/new) = %v, must NOT contain colliding/ambiguous %q", got, forbid)
		}
	}

	// Verify reserved "global" is excluded from mounted repo team/global, and
	// primary suffix team/project beats workspace/a's github_repo="org/project"
	// (matching resolveOneTarget precedence).
	precEntries := []repoCanonicalEntry{
		{Name: "team/global"},
		{Name: "team/project"},
		{Name: "workspace/a", GitHubRepo: "org/project"},
	}
	if canon, _ := canonicalRepoFromEntries(precEntries, "project"); canon != "team/project" {
		t.Fatalf("canonicalRepoFromEntries(project) = %q, want team/project", canon)
	}
	for _, v := range repoAliasesFromEntries(precEntries, "team/global") {
		if strings.EqualFold(v, "global") {
			t.Fatalf("repoAliasesFromEntries(team/global) must NOT include reserved \"global\"")
		}
	}
}
