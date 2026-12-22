package ingest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestSyncRepo_CommitsSyncStateBeforeVectorRebuildAndLogsReason(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")

	if err := os.WriteFile(filepath.Join(repoDir, "alpha.md"), []byte("# Alpha\n\nInitial document.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "tree-db/syncrepo-latency-test"
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var mu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{Logf: logf}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "[store] vector index sync: rebuilt=true") || !strings.Contains(joined, "no_base_graph") {
		t.Fatalf("expected initial rebuild log with reason no_base_graph, got:\n%s", joined)
	}

	// Modify file, commit, and cancel context right AFTER sync_state is
	// persisted and right BEFORE RebuildVectorIndexesContextWithLogf runs.
	// SyncRepo MUST still return context.Canceled while commit-pinned overlay
	// queries already see the coherent new HeadSHA and BaseInvalidated=false.
	if err := os.WriteFile(filepath.Join(repoDir, "alpha.md"), []byte("# Alpha v2\n\nUpdated document.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "update alpha")
	newHead := runGit("rev-parse", "HEAD")

	cCtx, cancel := context.WithCancel(ctx)
	var observedDuringRebuild bool
	testBeforeRepoVectorRebuild = func() {
		rec, ok, getErr := st.GetSyncState("repo")
		if getErr != nil || !ok {
			t.Errorf("GetSyncState(repo) before vector rebuild: ok=%v err=%v", ok, getErr)
			return
		}
		if rec.HeadSHA != newHead || rec.BaseInvalidated || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
			t.Errorf("expected coherent committed sync_state before vector rebuild (head=%s), got %+v", newHead, rec)
			return
		}
		observedDuringRebuild = true
		cancel()
	}
	defer func() { testBeforeRepoVectorRebuild = nil }()

	_, err = SyncRepo(cCtx, st, RepoSyncOptions{Logf: logf})
	testBeforeRepoVectorRebuild = nil
	cancel()
	if !observedDuringRebuild {
		t.Fatalf("testBeforeRepoVectorRebuild hook never fired")
	}
	if err == nil || !strings.Contains(err.Error(), "rebuild repo vector index") {
		t.Fatalf("expected rebuild repo vector index cancel error, got %v", err)
	}

	rec, ok, getErr := st.GetSyncState("repo")
	if getErr != nil || !ok {
		t.Fatalf("GetSyncState(repo): ok=%v err=%v", ok, getErr)
	}
	if rec.HeadSHA != newHead {
		t.Fatalf("expected sync_state HeadSHA=%s even when vector rebuild canceled, got %s", newHead, rec.HeadSHA)
	}
	if rec.BaseInvalidated {
		t.Fatalf("expected sync_state BaseInvalidated=false after repo data committed (before vector rebuild), got %+v", rec)
	}
	if rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
		t.Fatalf("expected sync_state WorkingTreeClean=true, got %+v", rec)
	}

	// Follow-up clean SyncRepo must succeed and self-heal without leaving stale state.
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{Logf: logf}); err != nil {
		t.Fatalf("follow-up SyncRepo: %v", err)
	}
}
