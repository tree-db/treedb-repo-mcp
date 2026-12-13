package daemon_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/snapshot"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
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

func TestRegisterRepoAutoHydratesPhysicalReleasePack(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Build a real vector-enabled TreeDB store and pack it physically with releasepack.PackPhysicalStore.
	repoDir := filepath.Join(tmp, "phys-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// PhysicalPackHydrationSentinel proves zero-rebuild physical hydration.\nfunc PhysicalPackHydrationSentinel() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Model:      "hashing-test",
		Dimensions: 64,
	}
	srcData := filepath.Join(tmp, "src-phys-db")
	st, err := store.Open(config.Config{
		RepoDir:           repoDir,
		GitHubRepo:        "snissn/physdemo",
		DataDir:           srcData,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
		Embedding:         embedCfg,
	}, false)
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	rec, _, _ := st.GetSyncState("repo")
	if err := st.Close(); err != nil {
		t.Fatalf("Close src: %v", err)
	}

	packOut := filepath.Join(tmp, "pack-out")
	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          srcData,
		OutDir:           packOut,
		Repo:             "snissn/physdemo",
		Tag:              releasepack.DefaultReleaseTag,
		IndexedSHA:       "deadbeef0123456789abcdef0123456789abcdef",
		FilesIndexed:     rec.FilesIndexed,
		ChunksIndexed:    rec.ChunksIndexed,
		SymbolsIndexed:   rec.SymbolsIndexed,
		EmbedProvider:    embedCfg.Provider,
		EmbedModel:       embedCfg.Model,
		EmbedDims:        embedCfg.Dimensions,
		EmbedFingerprint: embedCfg.Fingerprint(),
		BuiltAt:          time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	manifestBytes, _ := os.ReadFile(packRes.ManifestPath)
	archiveBytes, _ := os.ReadFile(packRes.ArchivePath)
	checksumBytes, _ := os.ReadFile(packRes.ChecksumPath)

	var legacyHits atomic.Int64
	var physHits atomic.Int64

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/snissn/physdemo/releases/tags/treedb-index-latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "treedb-index-latest",
				"assets": []map[string]any{
					{"name": releasepack.ManifestFileName, "browser_download_url": srv.URL + "/phys-manifest"},
					{"name": packRes.Manifest.ArchiveName, "browser_download_url": srv.URL + "/phys-archive"},
					{"name": releasepack.ChecksumFileName, "browser_download_url": srv.URL + "/phys-checksum"},
					// Also advertise legacy snapshot assets to prove physical hydration does not touch them.
					{"name": snapshot.ManifestFileName, "browser_download_url": srv.URL + "/legacy-manifest"},
				},
			})
		case "/phys-manifest":
			_, _ = w.Write(manifestBytes)
		case "/phys-checksum":
			_, _ = w.Write(checksumBytes)
		case "/phys-archive":
			physHits.Add(1)
			_, _ = w.Write(archiveBytes)
		case "/legacy-manifest":
			legacyHits.Add(1)
			http.Error(w, "should not request legacy manifest", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("TREEDB_MCP_RELEASEPACK_API_BASE", srv.URL)
	t.Setenv("TREEDB_MCP_SNAPSHOT_API_BASE", srv.URL)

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
		GitHubRepo:     "snissn/physdemo",
		Path:           repoDir,
		DisableGitHub:  &noGH,
		WaitLexicalSec: 15,
	})
	if err != nil {
		t.Fatalf("RegisterRepo: %v", err)
	}
	if !res.HydratedFromSnapshot {
		t.Fatalf("expected HydratedFromSnapshot=true for physical release pack, got %+v", res)
	}
	if physHits.Load() != 1 {
		t.Fatalf("expected 1 physical archive download, got %d", physHits.Load())
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("expected 0 legacy snapshot requests when physical pack succeeded, got %d", legacyHits.Load())
	}

	mr, err := md.GetRepo("snissn/physdemo")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	symRes, err := mr.Engine.SearchSymbols(ctx, search.SymbolOptions{Name: "PhysicalPackHydrationSentinel", TopK: 5})
	if err != nil || len(symRes.Hits) == 0 {
		t.Fatalf("expected PhysicalPackHydrationSentinel symbol after physical hydration, got %+v err=%v", symRes.Hits, err)
	}
	codeRes, err := mr.Engine.SearchCode(ctx, search.CodeOptions{
		Query: "PhysicalPackHydrationSentinel zero-rebuild physical hydration",
		Mode:  "hybrid",
		TopK:  5,
	})
	if err != nil || codeRes.Mode != "hybrid" || len(codeRes.Hits) == 0 {
		t.Fatalf("expected hybrid hit after physical hydration, got mode=%q hits=%+v err=%v", codeRes.Mode, codeRes.Hits, err)
	}
}

func TestRegisterRepoPhysicalHydrationDoesNotFallbackOnFingerprintMismatch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Build a lexical-only physical pack (empty embed_fingerprint) while fleet expects hashing|64.
	repoDir := filepath.Join(tmp, "fp-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc FingerprintMismatchLocalFallback() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcData := filepath.Join(tmp, "src-lex-db")
	st, err := store.Open(config.Config{
		RepoDir:           repoDir,
		GitHubRepo:        "snissn/fpdemo",
		DataDir:           srcData,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}, false)
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	_ = st.Close()

	packOut := filepath.Join(tmp, "pack-out")
	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    srcData,
		OutDir:     packOut,
		Repo:       "snissn/fpdemo",
		Tag:        releasepack.DefaultReleaseTag,
		IndexedSHA: "abcdef0123456789abcdef0123456789abcdef01",
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	manifestBytes, _ := os.ReadFile(packRes.ManifestPath)

	var legacyHits atomic.Int64
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/snissn/fpdemo/releases/tags/treedb-index-latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "treedb-index-latest",
				"assets": []map[string]any{
					{"name": releasepack.ManifestFileName, "browser_download_url": srv.URL + "/phys-manifest"},
					{"name": packRes.Manifest.ArchiveName, "browser_download_url": srv.URL + "/phys-archive"},
					{"name": snapshot.ManifestFileName, "browser_download_url": srv.URL + "/legacy-manifest"},
				},
			})
		case "/phys-manifest":
			_, _ = w.Write(manifestBytes)
		case "/legacy-manifest":
			legacyHits.Add(1)
			http.Error(w, "must not fallback on ErrFingerprintMismatch", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("TREEDB_MCP_RELEASEPACK_API_BASE", srv.URL)
	t.Setenv("TREEDB_MCP_SNAPSHOT_API_BASE", srv.URL)

	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Model:      "hashing-test",
		Dimensions: 64,
	}
	seedRepo := filepath.Join(tmp, "seed-repo")
	if err := os.MkdirAll(seedRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(
		filepath.Join(tmp, "repos.toml"),
		config.RegistryConfig{
			AllowRepoAdmin: true,
			ControlDBDir:   filepath.Join(tmp, "control-db"),
			ManagedDataDir: filepath.Join(tmp, "managed-data"),
			Defaults:       config.RepoSettings{Embedding: &embedCfg},
		},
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
		GitHubRepo:     "snissn/fpdemo",
		Path:           repoDir,
		DisableGitHub:  &noGH,
		WaitLexicalSec: 15,
	})
	if err != nil {
		t.Fatalf("RegisterRepo: %v", err)
	}
	if res.HydratedFromSnapshot {
		t.Fatalf("expected HydratedFromSnapshot=false on fingerprint mismatch, got %+v", res)
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("expected 0 legacy snapshot fallback calls on ErrFingerprintMismatch, got %d", legacyHits.Load())
	}
}
