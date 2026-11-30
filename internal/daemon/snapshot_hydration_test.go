package daemon_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/snapshot"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestRegisterRepoAutoHydratesFromSnapshot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Build a real vector-enabled TreeDB index + portable logical snapshot.
	repoDir := filepath.Join(tmp, "demo-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// SnapshotHydrationSentinel proves cross-inode portable vector hydration.\nfunc SnapshotHydrationSentinel() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Model:      "hashing-test",
		Dimensions: 64,
	}
	srcData := filepath.Join(tmp, "src-db")
	st, err := store.Open(config.Config{
		RepoDir:       repoDir,
		GitHubRepo:    "snissn/snapdemo",
		DataDir:       srcData,
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding:     embedCfg,
	}, false)
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		_ = st.Close()
		t.Fatalf("Maintain: %v", err)
	}

	snapOut := filepath.Join(tmp, "snap-out")
	m, err := snapshot.ExportStore(ctx, st, snapOut, snapshot.Manifest{
		GitHubRepo:       "snissn/snapdemo",
		IndexedSHA:       "deadbeef",
		EmbedProvider:    embedCfg.Provider,
		EmbedModel:       embedCfg.Model,
		EmbedDims:        embedCfg.Dimensions,
		EmbedFingerprint: embedCfg.Fingerprint(),
	})
	_ = st.Close()
	if err != nil {
		t.Fatalf("snapshot.ExportStore: %v", err)
	}
	manifestBytes, _ := os.ReadFile(filepath.Join(snapOut, snapshot.ManifestFileName))
	archiveBytes, _ := os.ReadFile(filepath.Join(snapOut, m.ArchiveName))

	// 2. Serve the snapshot via a mock GitHub Release API.
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/snissn/snapdemo/releases/tags/treedb-index-latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "treedb-index-latest",
				"assets": []map[string]any{
					{"name": snapshot.ManifestFileName, "browser_download_url": srv.URL + "/manifest"},
					{"name": m.ArchiveName, "browser_download_url": srv.URL + "/archive"},
				},
			})
		case "/manifest":
			_, _ = w.Write(manifestBytes)
		case "/archive":
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("TREEDB_MCP_SNAPSHOT_API_BASE", srv.URL)

	// 3. Start a MultiDaemon with one initial repo and dynamically register snissn/snapdemo.
	seedRepo := filepath.Join(tmp, "seed-repo")
	if err := os.MkdirAll(seedRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	reg := config.RegistryConfig{
		AllowRepoAdmin: true,
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		ManagedDataDir: filepath.Join(tmp, "managed-data"),
		Defaults: config.RepoSettings{
			Embedding: &embedCfg,
		},
	}
	md, err := daemon.NewMultiWithRegistry(
		filepath.Join(tmp, "repos.toml"),
		reg,
		[]config.NamedRepoConfig{{
			Name:   "snissn/seed",
			Pinned: true,
			Config: config.Config{
				RepoDir:       seedRepo,
				DataDir:       filepath.Join(tmp, "seed-db"),
				DisableGitHub: true,
				DisableWatch:  true,
				Embedding:     embedCfg,
			},
		}},
		"", "", daemon.Options{},
	)
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	noGH := true
	res, err := md.RegisterRepo(ctx, daemon.RegisterRepoRequest{
		GitHubRepo:     "snissn/snapdemo",
		Path:           repoDir,
		DisableGitHub:  &noGH,
		WaitLexicalSec: 15,
	})
	if err != nil {
		t.Fatalf("RegisterRepo: %v", err)
	}
	if !res.HydratedFromSnapshot {
		t.Fatalf("expected HydratedFromSnapshot=true, got %+v", res)
	}

	mr, err := md.GetRepo("snissn/snapdemo")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	symRes, err := mr.Engine.SearchSymbols(ctx, search.SymbolOptions{Name: "SnapshotHydrationSentinel", TopK: 5})
	if err != nil || len(symRes.Hits) == 0 {
		t.Fatalf("expected SnapshotHydrationSentinel symbol after hydration, got %+v err=%v", symRes.Hits, err)
	}
	codeRes, err := mr.Engine.SearchCode(ctx, search.CodeOptions{
		Query: "SnapshotHydrationSentinel portable vector hydration",
		Mode:  "hybrid",
		TopK:  5,
	})
	if err != nil || codeRes.Mode != "hybrid" || len(codeRes.Hits) == 0 {
		t.Fatalf("expected hybrid hit after snapshot hydration, got mode=%q hits=%+v err=%v", codeRes.Mode, codeRes.Hits, err)
	}
}
