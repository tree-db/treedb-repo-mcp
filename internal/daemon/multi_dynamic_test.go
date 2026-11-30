package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

func TestMultiDaemonDynamicRegisterBackfillAndRemove(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.MkdirAll(repoB, 0o755)
	_ = os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc AlphaFunc() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "b.go"), []byte("package b\nfunc BetaDynamicFunc() {}\n"), 0o644)

	noGH := true
	noWatch := true
	lexFirst := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:           filepath.Join(tmp, "multi.sock"),
		DefaultRepo:          "org/alpha",
		ManagedMirrorsDir:    filepath.Join(tmp, "mirrors"),
		ManagedDataDir:       filepath.Join(tmp, "data"),
		ControlDBDir:         filepath.Join(tmp, "control-db"),
		AllowRepoAdmin:       true,
		RepoIdleTTL:          "14d",
		LexicalFirstBackfill: &lexFirst,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
			Embedding: &config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 64,
				Normalize:  true,
			},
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

	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// Dynamically register repoB
	res, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:           "org/beta",
		Path:           repoB,
		Pinned:         false,
		AddedBy:        "test-agent",
		WaitLexicalSec: 15,
	})
	if err != nil {
		t.Fatalf("RegisterRepo: %v", err)
	}
	if res.Name != "org/beta" || !res.LexicalReady {
		t.Fatalf("unexpected RegisterRepo result: %+v", res)
	}

	// Wait briefly for background hashing backfill to complete
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mr, err := md.GetRepo("org/beta")
		if err == nil {
			state, _, _, _, _ := mr.EmbedStatus.Snapshot()
			if state == "ready" {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	mrB, err := md.GetRepo("org/beta")
	if err != nil {
		t.Fatalf("GetRepo beta: %v", err)
	}
	if state, _, _, _, lastErr := mrB.EmbedStatus.Snapshot(); state != "ready" {
		t.Fatalf("expected beta embedding_state=ready, got %q (err=%q)", state, lastErr)
	}

	// Pinned repo cannot be removed without force
	if err := md.RemoveRepo(ctx, "org/alpha", false, false); err == nil {
		t.Fatal("expected pinned repo removal to fail without force")
	}

	// Unpinned repoB can be removed and its managed data dir deleted
	if err := md.RemoveRepo(ctx, "org/beta", false, true); err != nil {
		t.Fatalf("RemoveRepo beta: %v", err)
	}
	if _, err := md.GetRepo("org/beta"); err == nil {
		t.Fatal("expected org/beta to be unmounted after RemoveRepo")
	}
	if _, err := os.Stat(res.DataDir); !os.IsNotExist(err) {
		t.Fatalf("expected managed data dir %q to be deleted, stat err=%v", res.DataDir, err)
	}
}
