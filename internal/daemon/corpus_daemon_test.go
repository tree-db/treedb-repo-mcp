package daemon_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestCorpusDaemonDisablesGitAndGitHubPollingWithoutErrors(t *testing.T) {
	corpusDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corpusDir, "notes.md"), []byte("# Notes\n\nCorpus marker_token_7741.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "paper.pdf"), []byte("%PDF-1.7\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "corpus-db")
	// Leave GitPollInterval and GitHubPollInterval positive, explicitly mark source_kind="corpus",
	// and even set a dummy GitHubRepo to prove corpus mode auto-disables git and GitHub polling
	// cleanly with zero error spam.
	cfg.SourceKind = config.SourceKindCorpus
	cfg.GitPollInterval = 50 * time.Millisecond
	cfg.GitHubPollInterval = 50 * time.Millisecond
	cfg.GitHubRepo = "snissn/should-not-poll"
	cfg.DisableGitHub = false
	cfg.DisableWatch = false
	cfg.MaintainInterval = 0

	if !cfg.IsCorpus() {
		t.Fatalf("expected non-git dir to resolve as corpus")
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Close()

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := d.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// Trigger a full sync (requesting both repo and github) — must succeed with zero git/GitHub errors.
	res, err := d.TriggerSync(ctx, true, true, false)
	if err != nil {
		t.Fatalf("TriggerSync on corpus returned error: %v (res=%+v)", err, res)
	}
	if res.GitPull != nil || res.GitHub != nil {
		t.Fatalf("expected nil GitPull and GitHub on corpus TriggerSync, got pull=%+v gh=%+v", res.GitPull, res.GitHub)
	}

	// Give background loop a brief moment and verify zero git/GitHub polling or error spam.
	time.Sleep(150 * time.Millisecond)
	status := d.Status()
	if status.Daemon == nil {
		t.Fatalf("expected non-nil Daemon status")
	}
	if status.Daemon.GitPolling || status.Daemon.GitHubPolling {
		t.Fatalf("expected GitPolling=false and GitHubPolling=false on corpus, got %+v", status.Daemon)
	}
	if status.Daemon.LastGitError != "" || status.Daemon.LastGitHubError != "" || status.Daemon.LastRepoError != "" {
		t.Fatalf("expected zero errors in corpus daemon status, got %+v", status.Daemon)
	}
	if status.CurrentHeadSHA != "" {
		t.Fatalf("expected empty CurrentHeadSHA on corpus, got %q", status.CurrentHeadSHA)
	}

	summary := daemon.ComputeRepoSummary("my-corpus", status)
	if summary.Health != "green" {
		t.Fatalf("expected corpus ComputeRepoSummary health=green, got %q (reason=%q)", summary.Health, summary.HealthReason)
	}

	// Also verify auto-detected corpus (SourceKind == "", no .git, no GitHubRepo).
	autoCfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatalf("DefaultConfig auto: %v", err)
	}
	autoCfg.DataDir = filepath.Join(t.TempDir(), "corpus-db-auto")
	autoCfg.GitPollInterval = 50 * time.Millisecond
	autoCfg.GitHubPollInterval = 50 * time.Millisecond
	autoCfg.MaintainInterval = 0
	stAuto, err := store.Open(autoCfg, false)
	if err != nil {
		t.Fatalf("store.Open auto: %v", err)
	}
	defer stAuto.Close()
	dAuto, err := daemon.New(stAuto, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New auto: %v", err)
	}
	defer dAuto.Close()
	ctx2, cancel2 := context.WithCancel(context.Background())
	wait2 := dAuto.StartBackgroundSync(ctx2)
	defer func() {
		cancel2()
		wait2()
	}()
	if _, err := dAuto.TriggerSync(ctx2, true, true, false); err != nil {
		t.Fatalf("TriggerSync auto corpus: %v", err)
	}
	st2 := dAuto.Status()
	if st2.Daemon.GitPolling || st2.Daemon.GitHubPolling || st2.Daemon.LastGitError != "" || st2.Daemon.LastGitHubError != "" {
		t.Fatalf("auto corpus unexpected daemon status: %+v", st2.Daemon)
	}
}
