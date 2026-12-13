package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
)

func initGuardrailsGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func TestMCPRegisterRepo_SyncGitHubSchemaAndDefaults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	seedDir := filepath.Join(tmp, "seed")
	initGuardrailsGitRepo(t, seedDir)
	unpinnedDir := filepath.Join(tmp, "unpinned")
	initGuardrailsGitRepo(t, unpinnedDir)
	pinnedDir := filepath.Join(tmp, "pinned")
	initGuardrailsGitRepo(t, pinnedDir)
	overrideDir := filepath.Join(tmp, "override")
	initGuardrailsGitRepo(t, overrideDir)

	t.Setenv("GITHUB_TOKEN", "test-token")
	stubGH, err := ingest.NewGitHubClient("http://127.0.0.1:1/graphql")
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	noWatch := true
	noGH := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		DefaultRepo:       "org/seed",
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "data"),
		ControlDBDir:      filepath.Join(tmp, "control-db"),
		DisableTracesDB:   true,
		AllowRepoAdmin:    true,
		Defaults: config.RepoSettings{
			DisableWatch:       &noWatch,
			GitHubPollInterval: "0s",
		},
		Repos: []config.RepoEntry{
			{
				Name:       "org/seed",
				Path:       seedDir,
				GitHubRepo: "org/seed",
				DataDir:    filepath.Join(tmp, "data", "seed-db"),
				Pinned:     true,
				RepoSettings: config.RepoSettings{
					DisableGitHub: &noGH,
				},
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{
		GitHubClient:    stubGH,
		DisableTracesDB: true,
	})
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

	// Verify register_repo schema documents sync_github.
	foundSyncGH := false
	for _, td := range toolDefinitions(false, false, "", true) {
		if td.Name != "register_repo" {
			continue
		}
		props, _ := td.InputSchema["properties"].(map[string]any)
		syncProp, ok := props["sync_github"].(map[string]any)
		if !ok {
			t.Fatalf("register_repo schema missing sync_github property")
		}
		desc, _ := syncProp["description"].(string)
		if !strings.Contains(desc, "pinned=true") || !strings.Contains(desc, "pinned=false") {
			t.Fatalf("register_repo sync_github description should document pinned defaults, got %q", desc)
		}
		foundSyncGH = true
	}
	if !foundSyncGH {
		t.Fatalf("register_repo tool definition not found")
	}

	// 1. pinned=false -> sync_github defaults to false
	raw1, isErr := callToolJSON(t, srv, "register_repo", map[string]any{
		"name":               "ext/unpinned",
		"github_repo":        "ext/unpinned",
		"path":               unpinnedDir,
		"pinned":             false,
		"skip_snapshot_pull": true,
		"wait_lexical_sec":   5,
	})
	if isErr {
		t.Fatalf("register_repo ext/unpinned error: %s", raw1)
	}
	var res1 daemon.RegisterRepoResult
	if err := json.Unmarshal([]byte(raw1), &res1); err != nil {
		t.Fatalf("unmarshal res1: %v", err)
	}
	if res1.SyncGitHub {
		t.Fatalf("expected pinned=false default sync_github=false, got true")
	}

	// 2. pinned=true -> sync_github defaults to true
	raw2, isErr := callToolJSON(t, srv, "register_repo", map[string]any{
		"name":               "org/pinned",
		"github_repo":        "org/pinned",
		"path":               pinnedDir,
		"pinned":             true,
		"skip_snapshot_pull": true,
		"wait_lexical_sec":   5,
	})
	if isErr {
		t.Fatalf("register_repo org/pinned error: %s", raw2)
	}
	var res2 daemon.RegisterRepoResult
	if err := json.Unmarshal([]byte(raw2), &res2); err != nil {
		t.Fatalf("unmarshal res2: %v", err)
	}
	if !res2.SyncGitHub {
		t.Fatalf("expected pinned=true default sync_github=true, got false")
	}

	// 3. pinned=false with explicit sync_github=true -> overrides to true
	raw3, isErr := callToolJSON(t, srv, "register_repo", map[string]any{
		"name":               "ext/override",
		"github_repo":        "ext/override",
		"path":               overrideDir,
		"pinned":             false,
		"sync_github":        true,
		"skip_snapshot_pull": true,
		"wait_lexical_sec":   5,
	})
	if isErr {
		t.Fatalf("register_repo ext/override error: %s", raw3)
	}
	var res3 daemon.RegisterRepoResult
	if err := json.Unmarshal([]byte(raw3), &res3); err != nil {
		t.Fatalf("unmarshal res3: %v", err)
	}
	if !res3.SyncGitHub {
		t.Fatalf("expected explicit sync_github=true on pinned=false -> SyncGitHub=true, got false")
	}
}
