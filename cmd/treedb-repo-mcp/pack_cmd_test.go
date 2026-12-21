package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"treedb.dev/objstore"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func initGitFixtureRepo(t *testing.T, remoteURL string) (repoDir string, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()

	files := map[string]string{
		"pkg/core.go": `package pkg

// CLISentinelFunction verifies end-to-end physical release-pack CLI packing and read-only search.
func CLISentinelFunction(a, b int) int {
	return a + b
}
`,
		"README.md": "# CLI Pack Demo\n\nPhysical TreeDB release pack fixture.\n",
	}
	for rel, body := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test Author",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test Author",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init")
	runGit("remote", "add", "origin", remoteURL)
	runGit("add", ".")
	runGit("commit", "-m", "initial fixture")
	headSHA = runGit("rev-parse", "HEAD")
	return repoDir, headSHA
}

func TestCLIPackAndVerifyPackEndToEnd(t *testing.T) {
	ctx := context.Background()
	repoDir, headSHA := initGitFixtureRepo(t, "https://github.com/snissn/cli-pack-demo.git")
	dataDir := filepath.Join(t.TempDir(), "data")
	outDir := filepath.Join(t.TempDir(), "out")

	var packOut, packErr bytes.Buffer
	err := runPackWithWriters(ctx, []string{
		"--sync",
		"--repo", repoDir,
		"--data-dir", dataDir,
		"--out", outDir,
		"--durability-profile", config.DurabilityProfileCommandWALDurable,
		"--git-ref", "refs/heads/main",
		"--tag", "treedb-index-latest",
	}, &packOut, &packErr)
	if err != nil {
		t.Fatalf("runPack --sync failed: %v\nstderr:\n%s", err, packErr.String())
	}

	var manifest releasepack.Manifest
	if err := json.Unmarshal(packOut.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal pack stdout JSON: %v\nraw:\n%s", err, packOut.String())
	}
	wantArchive := "treedb-index-" + headSHA[:12] + ".tar.zst"
	if manifest.ArchiveName != wantArchive {
		t.Fatalf("ArchiveName = %q, want %q", manifest.ArchiveName, wantArchive)
	}
	if manifest.Repo != "snissn/cli-pack-demo" {
		t.Fatalf("Repo = %q, want snissn/cli-pack-demo", manifest.Repo)
	}
	if manifest.IndexedSHA != headSHA {
		t.Fatalf("IndexedSHA = %q, want %q", manifest.IndexedSHA, headSHA)
	}
	if manifest.GitRef != "refs/heads/main" || manifest.Tag != "treedb-index-latest" {
		t.Fatalf("GitRef=%q Tag=%q, want refs/heads/main / treedb-index-latest", manifest.GitRef, manifest.Tag)
	}
	if manifest.DurabilityProfile != config.DurabilityProfileCommandWALDurable {
		t.Fatalf("DurabilityProfile = %q, want %q", manifest.DurabilityProfile, config.DurabilityProfileCommandWALDurable)
	}
	if !manifest.WALExcluded {
		t.Fatalf("expected WALExcluded=true")
	}

	// Verify via --dir
	var verifyOut, verifyErr bytes.Buffer
	err = runVerifyPackWithWriters(ctx, []string{
		"--dir", outDir,
		"--smoke-query", "CLISentinelFunction",
	}, &verifyOut, &verifyErr)
	if err != nil {
		t.Fatalf("runVerifyPack --dir failed: %v\nstderr:\n%s", err, verifyErr.String())
	}
	var vres releasepack.VerifyResult
	if err := json.Unmarshal(verifyOut.Bytes(), &vres); err != nil {
		t.Fatalf("unmarshal verify-pack stdout JSON: %v\nraw:\n%s", err, verifyOut.String())
	}
	if !vres.OK || !vres.ChecksumVerified || !vres.SyncStateFound || vres.SyncStateHeadSHA != headSHA || vres.SmokeHits == 0 {
		t.Fatalf("unexpected verify result: %+v", vres)
	}

	// Verify via --manifest
	var verifyOut2, verifyErr2 bytes.Buffer
	err = runVerifyPackWithWriters(ctx, []string{
		"--manifest", filepath.Join(outDir, releasepack.ManifestFileName),
		"--smoke-query", "CLISentinelFunction",
	}, &verifyOut2, &verifyErr2)
	if err != nil {
		t.Fatalf("runVerifyPack --manifest failed: %v\nstderr:\n%s", err, verifyErr2.String())
	}

	// Tamper with archive and verify verify-pack fails closed.
	archPath := filepath.Join(outDir, manifest.ArchiveName)
	rawArch, err := os.ReadFile(archPath)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	rawArch[len(rawArch)/2] ^= 0x55
	if err := os.WriteFile(archPath, rawArch, 0o644); err != nil {
		t.Fatalf("write tampered archive: %v", err)
	}
	var failOut, failErr bytes.Buffer
	if err := runVerifyPackWithWriters(ctx, []string{"--dir", outDir}, &failOut, &failErr); err == nil {
		t.Fatalf("expected verify-pack to fail on tampered archive")
	}
}

func TestCLIPackNoSyncDoesNotProbeCWDOrCreateEmptyDB(t *testing.T) {
	ctx := context.Background()

	// Seed an existing store with persisted sync_state metadata.
	const persistedSHA = "0123456789abcdef0123456789abcdef01234567"
	existingDataDir := filepath.Join(t.TempDir(), "existing-data")
	cfg := config.Config{
		DataDir:           existingDataDir,
		GitHubRepo:        "acme/persisted-repo",
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	doc := `{"path":"pkg/existing.go","title":"existing.go","heading":"Existing","body":"func ExistingPersistedSymbol() {}","chunk_parent":"pkg/existing.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":".go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("pkg/existing.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "acme/persisted-repo",
		HeadSHA:       persistedSHA,
		FilesIndexed:  1,
		ChunksIndexed: 1,
		SyncedAt:      time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	const sourceLock = "borrowed-lock-contents\n"
	lockPath := filepath.Join(cfg.DBDir(), "LOCK")
	if err := os.WriteFile(lockPath, []byte(sourceLock), 0o600); err != nil {
		t.Fatal(err)
	}
	borrowed, err := objstore.CaptureSnapshotInventory(ctx, cfg.DBDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		gotLock, err := os.ReadFile(lockPath)
		if err != nil || string(gotLock) != sourceLock {
			t.Errorf("borrowed LOCK contents changed: %q (%v)", gotLock, err)
		}
		current, err := objstore.CaptureSnapshotInventory(ctx, cfg.DBDir())
		if err != nil || !reflect.DeepEqual(current, borrowed) {
			t.Errorf("borrowed database files changed after packing: %v", err)
		}
	})

	// Move process CWD into an empty directory with NO .git folder.
	nonGitDir := t.TempDir()
	t.Chdir(nonGitDir)

	t.Run("missing_db_fails_closed_without_creating_dir", func(t *testing.T) {
		missingDataDir := filepath.Join(t.TempDir(), "never-created")
		outDir := filepath.Join(t.TempDir(), "out-missing")
		var stdout, stderr bytes.Buffer
		err := runPackWithWriters(ctx, []string{
			"--data-dir", missingDataDir,
			"--out", outDir,
		}, &stdout, &stderr)
		if err == nil {
			t.Fatalf("expected pack --sync=false to fail on missing DB")
		}
		if _, statErr := os.Stat(filepath.Join(missingDataDir, "treedb", "index.db")); !os.IsNotExist(statErr) {
			t.Fatalf("expected no index.db created when pack --sync=false fails closed, got statErr=%v", statErr)
		}
	})

	t.Run("existing_db_packs_from_non_git_cwd_with_persisted_metadata", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "out-existing")
		var stdout, stderr bytes.Buffer
		err := runPackWithWriters(ctx, []string{
			"--data-dir", existingDataDir,
			"--out", outDir,
		}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("pack --sync=false failed: %v\nstderr:\n%s", err, stderr.String())
		}
		var m releasepack.Manifest
		if err := json.Unmarshal(stdout.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal manifest: %v", err)
		}
		if m.Repo != "acme/persisted-repo" {
			t.Fatalf("Repo = %q, want acme/persisted-repo", m.Repo)
		}
		if m.IndexedSHA != persistedSHA {
			t.Fatalf("IndexedSHA = %q, want %q", m.IndexedSHA, persistedSHA)
		}
		if m.ArchiveName != "treedb-index-0123456789ab.tar.zst" {
			t.Fatalf("ArchiveName = %q, want treedb-index-0123456789ab.tar.zst", m.ArchiveName)
		}

		vres, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
			Dir:        outDir,
			SmokeQuery: "ExistingPersistedSymbol",
		})
		if err != nil {
			t.Fatalf("VerifyPack: %v", err)
		}
		if vres.SmokeHits == 0 {
			t.Fatalf("expected smoke hits > 0")
		}
	})

	t.Run("explicit_github_repo_override_and_no_checkpoint", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "out-override")
		var stdout, stderr bytes.Buffer
		err := runPackWithWriters(ctx, []string{
			"--data-dir", existingDataDir,
			"--out", outDir,
			"--github-repo", "custom/override-repo",
			"--checkpoint=false",
		}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("pack --checkpoint=false failed: %v\nstderr:\n%s", err, stderr.String())
		}
		var m releasepack.Manifest
		if err := json.Unmarshal(stdout.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal manifest: %v", err)
		}
		if m.Repo != "custom/override-repo" {
			t.Fatalf("Repo = %q, want custom/override-repo", m.Repo)
		}
		if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
			Dir:        outDir,
			SmokeQuery: "ExistingPersistedSymbol",
		}); err != nil {
			t.Fatalf("VerifyPack after --checkpoint=false: %v", err)
		}
	})

	t.Run("explicit_built_at_flag_recorded", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "out-built-at")
		var stdout, stderr bytes.Buffer
		err := runPackWithWriters(ctx, []string{
			"--data-dir", existingDataDir,
			"--out", outDir,
			"--built-at", "2026-04-02T12:34:56Z",
			"--checkpoint=false",
		}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("pack --built-at failed: %v\nstderr:\n%s", err, stderr.String())
		}
		var m releasepack.Manifest
		if err := json.Unmarshal(stdout.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal manifest: %v", err)
		}
		if m.BuiltAt != "2026-04-02T12:34:56Z" {
			t.Fatalf("BuiltAt = %q, want 2026-04-02T12:34:56Z", m.BuiltAt)
		}
	})
}

func TestCLIPackRejectsSyncWithCheckpointFalseAndHelpReturnsErrHelp(t *testing.T) {
	ctx := context.Background()

	t.Run("sync_with_checkpoint_false_rejected", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runPackWithWriters(ctx, []string{
			"--sync",
			"--checkpoint=false",
			"--out", filepath.Join(t.TempDir(), "out"),
		}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "--checkpoint=false cannot be combined with --sync") {
			t.Fatalf("expected --checkpoint=false with --sync error, got: %v", err)
		}
	})

	t.Run("pack_help_returns_flag_ErrHelp", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runPackWithWriters(ctx, []string{"--help"}, &stdout, &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("pack --help err = %v, want flag.ErrHelp", err)
		}
	})

	t.Run("verify_pack_help_returns_flag_ErrHelp", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runVerifyPackWithWriters(ctx, []string{"--help"}, &stdout, &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("verify-pack --help err = %v, want flag.ErrHelp", err)
		}
	})
}
