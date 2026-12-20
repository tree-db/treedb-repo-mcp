package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestMultiRepoCLIFlow(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "gomap")
	repoB := filepath.Join(tmp, "physics")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "b.md"), []byte("# Beta\nnotes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "repos.toml")
	// Test operand-first flag ordering matching documented usage.
	if err := runRepoAdd([]string{repoA, "--config", cfgPath, "--name", "snissn/gomap", "--no-github", "--no-watch", "--data-dir", filepath.Join(tmp, "d-a")}); err != nil {
		t.Fatalf("repo add A (operand-first): %v", err)
	}
	if err := runRepoAdd([]string{"--config", cfgPath, "--name", "snissn/physics", "--no-github", "--no-watch", "--data-dir", filepath.Join(tmp, "d-b"), repoB}); err != nil {
		t.Fatalf("repo add B (flags-first): %v", err)
	}

	if err := runMultiSync(context.Background(), cfgPath, false, false, true); err != nil {
		t.Fatalf("runMultiSync: %v", err)
	}

	if err := runReposStatus([]string{"--config", cfgPath, "--json"}); err != nil {
		t.Fatalf("repos status --json: %v", err)
	}
	if err := runReposStatus([]string{"--config", cfgPath}); err != nil {
		t.Fatalf("repos status table: %v", err)
	}

	if err := runRepoRemove([]string{"snissn/gomap", "--config", cfgPath}); err != nil {
		t.Fatalf("repo remove (operand-first): %v", err)
	}
	reg, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Repos) != 1 || reg.Repos[0].Name != "snissn/physics" {
		t.Fatalf("unexpected repos after remove: %+v", reg.Repos)
	}
}

func TestRepoAdd_AppleSiliconDefaultManagedEmbedding(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "repos.toml")
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "")
	if err := runRepoAdd([]string{repoDir, "--config", cfgPath, "--no-github"}); err != nil {
		t.Fatalf("runRepoAdd: %v", err)
	}
	reg, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if reg.Defaults.Embedding == nil || !reg.Defaults.Embedding.Managed || reg.Defaults.Embedding.Provider != "managed_llama" || reg.Defaults.Embedding.Preset != config.DefaultEmbedPreset {
			t.Fatalf("expected Apple Silicon auto-default managed embedding, got %+v", reg.Defaults.Embedding)
		}
	}

	// Verify --lexical-only disables auto-embedding cleanly.
	cfgLex := filepath.Join(tmp, "repos-lex.toml")
	if err := runRepoAdd([]string{repoDir, "--config", cfgLex, "--no-github", "--lexical-only"}); err != nil {
		t.Fatalf("runRepoAdd --lexical-only: %v", err)
	}
	regLex, err := config.LoadRegistry(cfgLex)
	if err != nil {
		t.Fatalf("LoadRegistry lex: %v", err)
	}
	if regLex.Defaults.Embedding != nil {
		t.Fatalf("expected nil embedding with --lexical-only, got %+v", regLex.Defaults.Embedding)
	}
}

func TestRepoAdd_OptInDashboardHTTP(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Default new registry stays private 0600 Unix-socket-only (http_addr empty).
	cfgDef := filepath.Join(tmp, "repos-default.toml")
	if err := runRepoAdd([]string{repoDir, "--config", cfgDef, "--no-github"}); err != nil {
		t.Fatalf("runRepoAdd default: %v", err)
	}
	regDef, err := config.LoadRegistry(cfgDef)
	if err != nil {
		t.Fatalf("LoadRegistry default: %v", err)
	}
	if regDef.HTTPAddr != "" {
		t.Fatalf("expected empty default http_addr for Unix-socket-only isolation, got %q", regDef.HTTPAddr)
	}

	// --http opts in and persists http_addr in repos.toml.
	if err := runRepoAdd([]string{repoDir, "--config", cfgDef, "--no-github", "--http", "127.0.0.1:7337"}); err != nil {
		t.Fatalf("runRepoAdd --http: %v", err)
	}
	regHTTP, err := config.LoadRegistry(cfgDef)
	if err != nil {
		t.Fatalf("LoadRegistry --http: %v", err)
	}
	if regHTTP.HTTPAddr != "127.0.0.1:7337" {
		t.Fatalf("expected http_addr=127.0.0.1:7337, got %q", regHTTP.HTTPAddr)
	}

	// --no-http clears http_addr cleanly.
	if err := runRepoAdd([]string{repoDir, "--config", cfgDef, "--no-github", "--no-http"}); err != nil {
		t.Fatalf("runRepoAdd --no-http: %v", err)
	}
	regCleared, err := config.LoadRegistry(cfgDef)
	if err != nil {
		t.Fatalf("LoadRegistry --no-http: %v", err)
	}
	if regCleared.HTTPAddr != "" {
		t.Fatalf("expected cleared http_addr with --no-http, got %q", regCleared.HTTPAddr)
	}
}

func TestMultiSyncContinuesAfterRepoError(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	repoC := filepath.Join(tmp, "repo-c")
	for _, dir := range []string{repoA, repoB, repoC} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "b.go"), []byte("package b\nfunc Beta() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoC, "c.go"), []byte("package c\nfunc Gamma() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "repos.toml")
	for _, tc := range []struct {
		name string
		dir  string
		data string
	}{
		{"org/repo-a", repoA, filepath.Join(tmp, "d-a")},
		{"org/repo-b", repoB, filepath.Join(tmp, "d-b")},
		{"org/repo-c", repoC, filepath.Join(tmp, "d-c")},
	} {
		if err := runRepoAdd([]string{tc.dir, "--config", cfgPath, "--name", tc.name, "--no-github", "--no-watch", "--data-dir", tc.data}); err != nil {
			t.Fatalf("repo add %s: %v", tc.name, err)
		}
	}

	// Remove repo-b's directory so syncing repo-b fails, while repo-a and repo-c are valid.
	if err := os.RemoveAll(repoB); err != nil {
		t.Fatal(err)
	}

	err := runMultiSync(context.Background(), cfgPath, false, false, true)
	if err == nil {
		t.Fatalf("expected runMultiSync to report error for missing repo-b")
	}
	if !strings.Contains(err.Error(), "org/repo-b") {
		t.Fatalf("expected error to mention org/repo-b, got: %v", err)
	}

	// Verify repo-a AND repo-c were both synced despite repo-b failing in the middle.
	reg, loadErr := config.LoadRegistry(cfgPath)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	resolved, sockPath, httpAddr, resErr := config.ResolveRepoConfigs(reg, cfgPath)
	if resErr != nil {
		t.Fatal(resErr)
	}
	rep := buildOfflineMultiStatus(resolved, sockPath, httpAddr)
	indexedByName := make(map[string]int, len(rep.Summaries))
	for _, s := range rep.Summaries {
		indexedByName[s.Name] = s.FilesIndexed
	}
	if indexedByName["org/repo-a"] != 1 {
		t.Fatalf("expected org/repo-a FilesIndexed=1, got %d", indexedByName["org/repo-a"])
	}
	if indexedByName["org/repo-c"] != 1 {
		t.Fatalf("expected org/repo-c FilesIndexed=1 (sync must continue past repo-b error), got %d", indexedByName["org/repo-c"])
	}
}

func TestRepoAdd_PreservesChunkSizeRunesWhenEnablingHTTP(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "repos.toml")

	// 1. Register repo and persist custom chunk_size_runes = 2000.
	if err := runRepoAdd([]string{repoDir, "--config", cfgPath, "--name", "org/demo", "--no-watch"}); err != nil {
		t.Fatalf("initial runRepoAdd: %v", err)
	}
	reg, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	reg.Repos[0].ChunkSizeRunes = 2000
	reg.Repos[0].ChunkOverlapRunes = 200
	if err := config.SaveRegistry(cfgPath, reg); err != nil {
		t.Fatal(err)
	}

	// 2. Re-run repo add to enable --http and set --no-github + --git-poll 0s (issue #378 repro).
	if err := runRepoAdd([]string{repoDir, "--config", cfgPath, "--no-github", "--git-poll", "0s", "--http", "127.0.0.1:7337"}); err != nil {
		t.Fatalf("second runRepoAdd: %v", err)
	}
	reg2, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reg2.HTTPAddr != "127.0.0.1:7337" {
		t.Fatalf("HTTPAddr = %q, want 127.0.0.1:7337", reg2.HTTPAddr)
	}
	if len(reg2.Repos) != 1 {
		t.Fatalf("len(Repos) = %d, want 1", len(reg2.Repos))
	}
	got := reg2.Repos[0]
	if got.Name != "org/demo" {
		t.Fatalf("Name = %q, want org/demo (existing custom name must be preserved)", got.Name)
	}
	if got.ChunkSizeRunes != 2000 || got.ChunkOverlapRunes != 200 {
		t.Fatalf("chunk settings lost: chunk_size_runes=%d chunk_overlap_runes=%d", got.ChunkSizeRunes, got.ChunkOverlapRunes)
	}
	if got.GitPollInterval != "0s" {
		t.Fatalf("GitPollInterval = %q, want 0s", got.GitPollInterval)
	}
	if got.DisableGitHub == nil || !*got.DisableGitHub {
		t.Fatalf("DisableGitHub = %v, want true", got.DisableGitHub)
	}
	if got.DisableWatch == nil || !*got.DisableWatch {
		t.Fatalf("DisableWatch = %v, want true (preserved from initial add)", got.DisableWatch)
	}

	// 3. Explicitly passing --no-github=false toggles DisableGitHub without losing chunk_size_runes.
	if err := runRepoAdd([]string{repoDir, "--config", cfgPath, "--no-github=false"}); err != nil {
		t.Fatalf("toggle --no-github=false: %v", err)
	}
	reg3, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reg3.Repos[0].DisableGitHub == nil || *reg3.Repos[0].DisableGitHub {
		t.Fatalf("expected DisableGitHub=false after explicit --no-github=false, got %v", reg3.Repos[0].DisableGitHub)
	}
	if reg3.Repos[0].ChunkSizeRunes != 2000 || reg3.Repos[0].GitPollInterval != "0s" {
		t.Fatalf("existing settings lost on --no-github=false: %+v", reg3.Repos[0])
	}

	// 4. Invalid --http fails before creating or modifying the registry.
	freshCfg := filepath.Join(tmp, "fresh-invalid-http.toml")
	if err := runRepoAdd([]string{repoDir, "--config", freshCfg, "--no-github", "--http", "localhost"}); err == nil {
		t.Fatalf("expected invalid --http to fail")
	}
	if _, statErr := os.Stat(freshCfg); !os.IsNotExist(statErr) {
		t.Fatalf("expected invalid --http not to create registry %s, statErr=%v", freshCfg, statErr)
	}
}

func TestDashboardCommandOnOffStatus(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "repos.toml")
	if err := runRepoAdd([]string{repoDir, "--config", cfgPath, "--no-github"}); err != nil {
		t.Fatal(err)
	}
	reg, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	reg.Repos[0].ChunkSizeRunes = 2000
	if err := config.SaveRegistry(cfgPath, reg); err != nil {
		t.Fatal(err)
	}

	// dashboard on (default addr)
	if err := runDashboardCommand([]string{"on", "--config", cfgPath}); err != nil {
		t.Fatalf("dashboard on: %v", err)
	}
	reg, err = config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reg.HTTPAddr != "127.0.0.1:7337" {
		t.Fatalf("HTTPAddr = %q, want 127.0.0.1:7337", reg.HTTPAddr)
	}
	if reg.Repos[0].ChunkSizeRunes != 2000 {
		t.Fatalf("dashboard on modified repo chunk_size_runes: %d", reg.Repos[0].ChunkSizeRunes)
	}

	// dashboard on with --http alias
	if err := runDashboardCommand([]string{"on", "--http", "127.0.0.1:8444", "--config", cfgPath}); err != nil {
		t.Fatalf("dashboard on --http: %v", err)
	}
	reg, err = config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reg.HTTPAddr != "127.0.0.1:8444" {
		t.Fatalf("HTTPAddr = %q, want 127.0.0.1:8444", reg.HTTPAddr)
	}

	// dashboard status
	if err := runDashboardCommand([]string{"status", "--config", cfgPath}); err != nil {
		t.Fatalf("dashboard status: %v", err)
	}

	// invalid bind address rejected without modifying repos.toml
	if err := runDashboardCommand([]string{"on", "--addr", "not-a-host-port", "--config", cfgPath}); err == nil {
		t.Fatalf("expected invalid bind address to fail")
	}
	reg, err = config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reg.HTTPAddr != "127.0.0.1:8444" {
		t.Fatalf("HTTPAddr changed on invalid addr: %q", reg.HTTPAddr)
	}

	// dashboard off
	if err := runDashboardCommand([]string{"off", "--config", cfgPath}); err != nil {
		t.Fatalf("dashboard off: %v", err)
	}
	reg, err = config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reg.HTTPAddr != "" {
		t.Fatalf("HTTPAddr = %q, want empty after dashboard off", reg.HTTPAddr)
	}
	if reg.Repos[0].ChunkSizeRunes != 2000 {
		t.Fatalf("dashboard off modified repo chunk_size_runes: %d", reg.Repos[0].ChunkSizeRunes)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()
	_ = w.Close()
	out, readErr := io.ReadAll(r)
	_ = r.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(out)
}

func TestBuildOfflineMultiStatus_MissingVsCorruptIndex(t *testing.T) {
	tmp := t.TempDir()
	missingRepo := filepath.Join(tmp, "missing-repo")
	corruptRepo := filepath.Join(tmp, "corrupt-repo")
	if err := os.MkdirAll(missingRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(corruptRepo, 0o755); err != nil {
		t.Fatal(err)
	}

	missingDataDir := filepath.Join(tmp, "missing-data")
	corruptDataDir := filepath.Join(tmp, "corrupt-data")
	corruptDBDir := filepath.Join(corruptDataDir, "treedb")
	if err := os.MkdirAll(corruptDBDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDBDir, "index.db"), []byte("not-a-valid-treedb-index"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Uninitialized repo only -> stale + "store not initialized yet", no Errors section.
	missingOnly := []config.NamedRepoConfig{
		{
			Name: "org/missing",
			Config: config.Config{
				RepoDir: missingRepo,
				DataDir: missingDataDir,
			},
		},
	}
	missingRep := buildOfflineMultiStatus(missingOnly, "", "")
	if missingRep.OverallHealth != "stale" {
		t.Fatalf("missing-only OverallHealth = %q, want stale", missingRep.OverallHealth)
	}
	if len(missingRep.Summaries) != 1 || missingRep.Summaries[0].Health != "stale" {
		t.Fatalf("missing-only summaries = %+v, want single stale summary", missingRep.Summaries)
	}
	if !strings.Contains(missingRep.Summaries[0].HealthReason, "store not initialized yet") {
		t.Fatalf("missing-only HealthReason = %q, want 'store not initialized yet'", missingRep.Summaries[0].HealthReason)
	}
	missingTable := captureStdout(t, func() {
		printMultiStatusTable(missingRep, false)
	})
	if strings.Contains(missingTable, "Errors:") {
		t.Fatalf("expected stale-only table to omit Errors section, got:\n%s", missingTable)
	}

	// Existing corrupted index -> error + OverallHealth=error + no "store not initialized yet".
	mixed := []config.NamedRepoConfig{
		missingOnly[0],
		{
			Name: "org/corrupt",
			Config: config.Config{
				RepoDir: corruptRepo,
				DataDir: corruptDataDir,
			},
		},
	}
	rep := buildOfflineMultiStatus(mixed, "", "")
	if rep.OverallHealth != "error" {
		t.Fatalf("mixed OverallHealth = %q, want error", rep.OverallHealth)
	}
	if len(rep.Summaries) != 2 {
		t.Fatalf("mixed Summaries len = %d, want 2", len(rep.Summaries))
	}
	corruptSm := rep.Summaries[1]
	if corruptSm.Health != "error" {
		t.Fatalf("corrupt Health = %q, want error (reason: %q)", corruptSm.Health, corruptSm.HealthReason)
	}
	if strings.Contains(corruptSm.HealthReason, "store not initialized yet") {
		t.Fatalf("corrupt HealthReason must not say store not initialized yet: %q", corruptSm.HealthReason)
	}
	if !strings.Contains(corruptSm.HealthReason, "failed to open index") {
		t.Fatalf("corrupt HealthReason = %q, want 'failed to open index'", corruptSm.HealthReason)
	}

	tableOut := captureStdout(t, func() {
		printMultiStatusTable(rep, false)
	})
	for _, want := range []string{"overall=error", "org/corrupt", "error", "Errors:", "failed to open index"} {
		if !strings.Contains(tableOut, want) {
			t.Fatalf("expected status table output to contain %q, got:\n%s", want, tableOut)
		}
	}

	// Dangling DataDir/treedb symlink -> error (not stale / "store not initialized yet").
	danglingRepo := filepath.Join(tmp, "dangling-repo")
	if err := os.MkdirAll(danglingRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	danglingDataDir := filepath.Join(tmp, "dangling-data")
	if err := os.MkdirAll(danglingDataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "nonexistent-target"), filepath.Join(danglingDataDir, "treedb")); err != nil {
		t.Fatal(err)
	}
	danglingRep := buildOfflineMultiStatus([]config.NamedRepoConfig{
		{
			Name: "org/dangling",
			Config: config.Config{
				RepoDir: danglingRepo,
				DataDir: danglingDataDir,
			},
		},
	}, "", "")
	if danglingRep.OverallHealth != "error" {
		t.Fatalf("dangling OverallHealth = %q, want error", danglingRep.OverallHealth)
	}
	if len(danglingRep.Summaries) != 1 || danglingRep.Summaries[0].Health != "error" {
		t.Fatalf("dangling summaries = %+v, want single error summary", danglingRep.Summaries)
	}
	if strings.Contains(danglingRep.Summaries[0].HealthReason, "store not initialized yet") {
		t.Fatalf("dangling HealthReason must not say store not initialized yet: %q", danglingRep.Summaries[0].HealthReason)
	}
	if !strings.Contains(danglingRep.Summaries[0].HealthReason, "failed to open index") {
		t.Fatalf("dangling HealthReason = %q, want 'failed to open index'", danglingRep.Summaries[0].HealthReason)
	}
	danglingOut := captureStdout(t, func() {
		printMultiStatusTable(danglingRep, false)
	})
	for _, want := range []string{"overall=error", "org/dangling", "error", "Errors:", "failed to open index"} {
		if !strings.Contains(danglingOut, want) {
			t.Fatalf("expected dangling status table output to contain %q, got:\n%s", want, danglingOut)
		}
	}

	// Dangling DataDir symlink itself -> error (not stale / "store not initialized yet").
	danglingParentLink := filepath.Join(tmp, "dangling-datadir-link")
	if err := os.Symlink(filepath.Join(tmp, "nonexistent-datadir"), danglingParentLink); err != nil {
		t.Fatal(err)
	}
	danglingParentRep := buildOfflineMultiStatus([]config.NamedRepoConfig{
		{
			Name: "org/dangling-parent",
			Config: config.Config{
				RepoDir: danglingRepo,
				DataDir: danglingParentLink,
			},
		},
	}, "", "")
	if danglingParentRep.OverallHealth != "error" {
		t.Fatalf("dangling DataDir OverallHealth = %q, want error", danglingParentRep.OverallHealth)
	}
	if len(danglingParentRep.Summaries) != 1 || danglingParentRep.Summaries[0].Health != "error" {
		t.Fatalf("dangling DataDir summaries = %+v, want single error summary", danglingParentRep.Summaries)
	}
	if strings.Contains(danglingParentRep.Summaries[0].HealthReason, "store not initialized yet") {
		t.Fatalf("dangling DataDir HealthReason must not say store not initialized yet: %q", danglingParentRep.Summaries[0].HealthReason)
	}
	if !strings.Contains(danglingParentRep.Summaries[0].HealthReason, "failed to open index") {
		t.Fatalf("dangling DataDir HealthReason = %q, want 'failed to open index'", danglingParentRep.Summaries[0].HealthReason)
	}

	// Genuinely absent DataDir under a real existing parent -> stale.
	absentRep := buildOfflineMultiStatus([]config.NamedRepoConfig{
		{
			Name: "org/absent",
			Config: config.Config{
				RepoDir: missingRepo,
				DataDir: filepath.Join(tmp, "missing-nested", "data"),
			},
		},
	}, "", "")
	if absentRep.OverallHealth != "stale" || len(absentRep.Summaries) != 1 || absentRep.Summaries[0].Health != "stale" {
		t.Fatalf("absent nested DataDir = %+v, want stale", absentRep.Summaries)
	}
}
