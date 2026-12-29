package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestMultiDaemonCanonicalRepoNameAndControlStoreWiring(t *testing.T) {
	tmp := t.TempDir()
	makeRepo := func(name string) string {
		dir := filepath.Join(tmp, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc Main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	astraDir := makeRepo("astra")
	physDir := makeRepo("physics")
	shared1Dir := makeRepo("shared1")
	shared2Dir := makeRepo("shared2")

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:     filepath.Join(tmp, "multi.sock"),
		DefaultRepo:    "snissn/physics",
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: false,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "snissn/astra-work",
				Aliases: []string{"kpx-work", "snissn/kpx-work"},
				Path:    astraDir,
				DataDir: filepath.Join(tmp, "data", "astra"),
				Pinned:  true,
			},
			{
				Name:    "snissn/physics",
				Path:    physDir,
				DataDir: filepath.Join(tmp, "data", "physics"),
				Pinned:  true,
			},
			{
				Name:    "org1/shared",
				Path:    shared1Dir,
				DataDir: filepath.Join(tmp, "data", "shared1"),
				Pinned:  true,
			},
			{
				Name:    "org2/shared",
				Path:    shared2Dir,
				DataDir: filepath.Join(tmp, "data", "shared2"),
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

	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	// 1. CanonicalRepoName cases: exact, case-insensitive, alias, suffix, ambiguous, unmounted, empty, global.
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"global", "global"},
		{"GLOBAL", "global"},
		{"snissn/astra-work", "snissn/astra-work"},
		{"SNISSN/ASTRA-WORK", "snissn/astra-work"},
		{"kpx-work", "snissn/astra-work"},
		{"snissn/kpx-work", "snissn/astra-work"},
		{"SNISSN/KPX-WORK", "snissn/astra-work"},
		{"astra-work", "snissn/astra-work"},
		{"physics", "snissn/physics"},
		{"shared", "shared"},                 // ambiguous suffix across org1/shared & org2/shared -> preserved
		{"unmounted/repo", "unmounted/repo"}, // unmounted -> preserved
	}
	for _, tc := range cases {
		if got := md.CanonicalRepoName(tc.in); got != tc.want {
			t.Errorf("CanonicalRepoName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 2. RepoAliasesFor returns canonical + aliases + unambiguous suffix.
	aliases := md.RepoAliasesFor("kpx-work")
	for _, want := range []string{"snissn/astra-work", "kpx-work", "snissn/kpx-work", "astra-work"} {
		if !slices.Contains(aliases, want) {
			t.Fatalf("RepoAliasesFor(kpx-work) = %v, missing %q", aliases, want)
		}
	}
	if got := md.RepoAliasesFor(""); got != nil {
		t.Fatalf("RepoAliasesFor(\"\") = %v, want nil", got)
	}
	if got := md.RepoAliasesFor("global"); !slices.Equal(got, []string{"global"}) {
		t.Fatalf("RepoAliasesFor(\"global\") = %v, want [global]", got)
	}

	// 3. ControlStore is automatically wired with canonicalizer & aliases resolver;
	//    MultiStatusWithQueries24h aggregates alias + canonical events into snissn/astra-work.
	cs := md.ControlStore()
	if cs == nil {
		t.Fatal("expected ControlStore to be initialized")
	}
	if _, err := cs.RecordTurn(context.Background(), telemetry.TurnInput{
		AgentID:   "agy-1",
		SessionID: "414b3b4d-e378-4651-8f1d-b31ba2f5380d",
		Repo:      "snissn/kpx-work",
		Status:    "working",
		Summary:   "test alias turn",
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if err := cs.RecordEvent(telemetry.EventInput{Tool: "search_code", Repo: "snissn/kpx-work", AgentID: "agy-1"}); err != nil {
		t.Fatalf("RecordEvent 1: %v", err)
	}
	if err := cs.RecordEvent(telemetry.EventInput{Tool: "find_symbol", Repo: "kpx-work", AgentID: "agy-1"}); err != nil {
		t.Fatalf("RecordEvent 2: %v", err)
	}
	if err := cs.RecordEvent(telemetry.EventInput{Tool: "search_code", Repo: "snissn/astra-work", AgentID: "agy-1"}); err != nil {
		t.Fatalf("RecordEvent 3: %v", err)
	}

	status := md.MultiStatus()
	foundAstra := false
	for _, s := range status.Summaries {
		if s.Name == "snissn/astra-work" {
			foundAstra = true
			if s.TotalQueries != 3 || s.Queries24h != 3 {
				t.Fatalf("expected snissn/astra-work TotalQueries=3 Queries24h=3, got %+v", s)
			}
		}
	}
	if !foundAstra {
		t.Fatalf("snissn/astra-work missing from MultiStatus summaries: %+v", status.Summaries)
	}
}

func TestRepoAliasesForExcludesCollidingAndAmbiguousAliases(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	makeRepo := func(name string) string {
		dir := filepath.Join(tmp, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc Main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "org/repo-a",
				Aliases: []string{"org/repo-b", "org/legacy-a", "legacy/team/widget-a", "legacy-a/shared/sub", "shared-alias", "unique-a"},
				Path:    makeRepo("repo-a"),
				DataDir: filepath.Join(tmp, "data", "repo-a"),
				Pinned:  true,
			},
			{
				Name:    "org/repo-b",
				Aliases: []string{"legacy-b/shared/sub", "shared-alias", "unique-b"},
				Path:    makeRepo("repo-b"),
				DataDir: filepath.Join(tmp, "data", "repo-b"),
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

	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	// 1. RepoAliasesFor("org/repo-a") must include unique aliases AND all unambiguous
	//    slash-delimited suffixes ("legacy-a", "team/widget-a", "widget-a"), and MUST NOT
	//    include "org/repo-b" (collides with B's primary name), "repo-b", "shared-alias",
	//    or ambiguous intermediate suffix "shared/sub" / "sub".
	aliasesA := md.RepoAliasesFor("org/repo-a")
	for _, want := range []string{"org/repo-a", "unique-a", "repo-a", "org/legacy-a", "legacy-a", "legacy/team/widget-a", "team/widget-a", "widget-a"} {
		if !slices.Contains(aliasesA, want) {
			t.Fatalf("RepoAliasesFor(org/repo-a) = %v, missing expected unique alias/suffix %q", aliasesA, want)
		}
	}
	for _, forbidden := range []string{"org/repo-b", "repo-b", "shared-alias", "shared/sub", "sub"} {
		if slices.Contains(aliasesA, forbidden) {
			t.Fatalf("RepoAliasesFor(org/repo-a) = %v, must NOT contain colliding/ambiguous %q", aliasesA, forbidden)
		}
	}
	if got := md.CanonicalRepoName("team/widget-a"); got != "org/repo-a" {
		t.Fatalf("CanonicalRepoName(team/widget-a) = %q, want org/repo-a", got)
	}
	if got := md.CanonicalRepoName("legacy-a"); got != "org/repo-a" {
		t.Fatalf("CanonicalRepoName(legacy-a) = %q, want org/repo-a", got)
	}

	aliasesB := md.RepoAliasesFor("org/repo-b")
	if !slices.Contains(aliasesB, "org/repo-b") || !slices.Contains(aliasesB, "unique-b") {
		t.Fatalf("RepoAliasesFor(org/repo-b) = %v, missing expected unique aliases", aliasesB)
	}
	if slices.Contains(aliasesB, "shared-alias") {
		t.Fatalf("RepoAliasesFor(org/repo-b) = %v, must NOT contain ambiguous shared-alias", aliasesB)
	}
	if slices.Contains(aliasesB, "repo-b") {
		t.Fatalf("RepoAliasesFor(org/repo-b) = %v, must NOT contain suffix repo-b made ambiguous by org/repo-a alias org/repo-b", aliasesB)
	}
	if got := md.CanonicalRepoName("org/repo-b"); got != "org/repo-b" {
		t.Fatalf("CanonicalRepoName(org/repo-b) = %q, want org/repo-b", got)
	}
	if got := md.CanonicalRepoName("shared-alias"); got != "shared-alias" {
		t.Fatalf("CanonicalRepoName(shared-alias) = %q, want shared-alias (ambiguous)", got)
	}

	// 2. Seed telemetry and an active path lease owned by org/repo-b.
	cs := md.ControlStore()
	if cs == nil || cs.Coord() == nil {
		t.Fatal("expected ControlStore and Coord to be initialized")
	}
	if err := cs.RecordEvent(telemetry.EventInput{
		Tool:    "search_code",
		Repo:    "org/repo-b",
		AgentID: "agent-b",
	}); err != nil {
		t.Fatalf("RecordEvent B: %v", err)
	}
	if _, err := cs.RecordTurn(ctx, telemetry.TurnInput{
		AgentID:   "agent-b",
		SessionID: "bbbbbbbb-1111-4222-8333-bbbbbbbbbbbb",
		Repo:      "org/repo-b",
		Status:    "working",
		Summary:   "working in repo B",
	}); err != nil {
		t.Fatalf("RecordTurn B: %v", err)
	}
	leaseB, err := cs.Coord().AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource:   "org/repo-b#PR-1",
		Repo:       "org/repo-b",
		AgentID:    "agent-b",
		SessionID:  "bbbbbbbb-1111-4222-8333-bbbbbbbbbbbb",
		OwnedPaths: []string{"internal/shared"},
		TTLSec:     600,
	})
	if err != nil || !leaseB.OK {
		t.Fatalf("AcquireLease B: err=%v res=%+v", err, leaseB)
	}

	// 3. Filtering telemetry and leases for org/repo-a MUST NOT pull in org/repo-b records.
	evA, err := cs.ListEvents(telemetry.EventFilter{Repo: "org/repo-a", Limit: 20})
	if err != nil {
		t.Fatalf("ListEvents A: %v", err)
	}
	if len(evA) != 0 {
		t.Fatalf("ListEvents(org/repo-a) leaked %d event(s) from org/repo-b: %+v", len(evA), evA)
	}
	turnsA, err := cs.ListTurns(telemetry.TurnFilter{Repo: "org/repo-a", Limit: 20})
	if err != nil {
		t.Fatalf("ListTurns A: %v", err)
	}
	if len(turnsA) != 0 {
		t.Fatalf("ListTurns(org/repo-a) leaked %d turn(s) from org/repo-b: %+v", len(turnsA), turnsA)
	}
	leasesA := cs.Coord().ListLeases(ctx, coord.LeaseFilter{Repo: "org/repo-a", Status: "active", Limit: 20})
	if len(leasesA) != 0 {
		t.Fatalf("ListLeases(org/repo-a) leaked %d lease(s) from org/repo-b: %+v", len(leasesA), leasesA)
	}

	// 4. Path lease in org/repo-b MUST NOT block acquiring an overlapping path in org/repo-a.
	leaseA, err := cs.Coord().AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource:   "org/repo-a#PR-1",
		Repo:       "org/repo-a",
		AgentID:    "agent-a",
		SessionID:  "aaaaaaaa-1111-4222-8333-aaaaaaaaaaaa",
		OwnedPaths: []string{"internal/shared/file.go"},
		TTLSec:     600,
	})
	if err != nil || !leaseA.OK {
		t.Fatalf("AcquireLease A was erroneously blocked by org/repo-b path lease: err=%v res=%+v", err, leaseA)
	}
}

func TestGlobalReservedNamespaceExcludedAndPrimarySuffixBeatsGitHubSuffix(t *testing.T) {
	tmp := t.TempDir()
	makeNamedCfg := func(name, dirName, ghRepo string) config.NamedRepoConfig {
		dir := filepath.Join(tmp, dirName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc Main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.DefaultConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", dirName)
		cfg.GitHubRepo = ghRepo
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		return config.NamedRepoConfig{
			Name:   name,
			Config: cfg,
			Pinned: true,
		}
	}

	md, err := NewMulti([]config.NamedRepoConfig{
		makeNamedCfg("team/global", "team-global", ""),
		makeNamedCfg("team/project", "team-project", ""),
		makeNamedCfg("workspace/a", "workspace-a", "org/project"),
	}, filepath.Join(tmp, "multi.sock"), "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	defer md.Close()

	// 1. team/global must NEVER absorb reserved "global" into its alias set,
	//    while RepoAliasesFor("global") still returns ["global"].
	globalMountAliases := md.RepoAliasesFor("team/global")
	if slices.Contains(globalMountAliases, "global") {
		t.Fatalf("RepoAliasesFor(team/global) = %v, must NOT contain reserved \"global\"", globalMountAliases)
	}
	if got := md.RepoAliasesFor("global"); !slices.Equal(got, []string{"global"}) {
		t.Fatalf("RepoAliasesFor(global) = %v, want [global]", got)
	}

	// 2. Primary suffix team/project takes precedence over workspace/a's github_repo="org/project",
	//    matching GetRepo / resolveOneTarget routing precedence.
	mr, err := md.GetRepo("project")
	if err != nil || mr.Name != "team/project" {
		t.Fatalf("GetRepo(project) = (%v, %v), want team/project", mr, err)
	}
	if got := md.CanonicalRepoName("project"); got != "team/project" {
		t.Fatalf("CanonicalRepoName(project) = %q, want team/project", got)
	}
}
