package ingest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type corruptPDFExtractor struct{}

func (corruptPDFExtractor) Name() string    { return "corrupt-test" }
func (corruptPDFExtractor) Version() string { return "1" }
func (corruptPDFExtractor) Extract(context.Context, string, extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	return &extract.ExtractedDoc{ExtractionQuality: "corrupt_pdf"}, extract.ErrCorruptPDF
}

func runGitCleanTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(scrubbedGitEnv(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestSyncRepoPathsCleanTreeAndInvalidationSemantics(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package demo\nfunc A() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "b.go"), []byte("package demo\nfunc B() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", ".")
	runGitCleanTest(t, repoDir, "commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Clean full sync sets WorkingTreeClean=true and BaseInvalidated=false.
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected clean non-invalidated state after SyncRepo, got ok=%v err=%v rec=%+v", ok, err, rec)
	}
	baseSHA := rec.HeadSHA

	// 2. Clean SyncRepoPaths that mutates/re-indexes a tracked file at the SAME HEAD
	// must NOT self-clobber WorkingTreeClean to false via invalidateRepoBaseClean.
	if _, err := st.RepoFilesMeta.DeleteBatch([][]byte{[]byte(store.EncodeParentID("a.go"))}); err != nil {
		t.Fatalf("delete repo_files_meta a.go: %v", err)
	}
	stats, err := SyncRepoPaths(ctx, st, []string{"a.go"}, RepoSyncOptions{SkipEmbeddings: true})
	if err != nil {
		t.Fatalf("SyncRepoPaths clean reindex: %v", err)
	}
	if stats.FilesIndexed != 1 {
		t.Fatalf("expected FilesIndexed=1 for clean reindex, got %+v", stats)
	}
	rec, ok, err = st.GetSyncState("repo")
	if err != nil || !ok || rec.HeadSHA != baseSHA || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected clean SyncRepoPaths at same HEAD to preserve WorkingTreeClean=true BaseInvalidated=false, got ok=%v err=%v rec=%+v", ok, err, rec)
	}

	// 3. invalidateRepoBaseClean sets WorkingTreeClean=false and BaseInvalidated=true even if already false.
	dirty := false
	rec.WorkingTreeClean = &dirty
	rec.BaseInvalidated = false
	if err := st.PutSyncState("repo", rec); err != nil {
		t.Fatalf("PutSyncState dirty: %v", err)
	}
	if err := invalidateRepoBaseClean(st); err != nil {
		t.Fatalf("invalidateRepoBaseClean: %v", err)
	}
	rec, _, err = st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean || !rec.BaseInvalidated {
		t.Fatalf("expected WorkingTreeClean=false BaseInvalidated=true after invalidateRepoBaseClean, got err=%v rec=%+v", err, rec)
	}

	// 4. SyncRepoPaths MUST preserve BaseInvalidated=true when prior full sync was invalidated.
	if _, err := st.RepoFilesMeta.DeleteBatch([][]byte{[]byte(store.EncodeParentID("a.go"))}); err != nil {
		t.Fatalf("delete repo_files_meta a.go: %v", err)
	}
	if _, err := SyncRepoPaths(ctx, st, []string{"a.go"}, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepoPaths after invalidation: %v", err)
	}
	rec, _, err = st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean || !rec.BaseInvalidated {
		t.Fatalf("expected SyncRepoPaths to stay invalidated until full SyncRepo, got err=%v rec=%+v", err, rec)
	}

	// 5. Full SyncRepo clears BaseInvalidated and restores WorkingTreeClean=true.
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo restore: %v", err)
	}
	rec, _, err = st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected SyncRepo to clear BaseInvalidated, got err=%v rec=%+v", err, rec)
	}

	// 6. Truly dirty working tree synced via SyncRepoPaths sets WorkingTreeClean=false and BaseInvalidated=false.
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package demo\nfunc A() int { return 99 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncRepoPaths(ctx, st, []string{"a.go"}, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepoPaths dirty: %v", err)
	}
	rec, _, err = st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected dirty SyncRepoPaths to record WorkingTreeClean=false BaseInvalidated=false, got err=%v rec=%+v", err, rec)
	}

	// 7. New clean commit synced ONLY via SyncRepoPaths fails closed (HEAD changed).
	runGitCleanTest(t, repoDir, "add", "a.go")
	runGitCleanTest(t, repoDir, "commit", "-m", "update a")
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo clean commit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "b.go"), []byte("package demo\nfunc B() int { return 3 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", "b.go")
	runGitCleanTest(t, repoDir, "commit", "-m", "update b")
	if _, err := SyncRepoPaths(ctx, st, []string{"b.go"}, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepoPaths new HEAD: %v", err)
	}
	rec, _, err = st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected SyncRepoPaths across HEAD change to fail closed with WorkingTreeClean=false BaseInvalidated=false, got err=%v rec=%+v", err, rec)
	}

	// 8. gitWorkingTreeClean ignores poisoned GIT_DIR/GIT_WORK_TREE and respects context cancellation.
	t.Setenv("GIT_DIR", filepath.Join(tmp, "nonexistent.git"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(tmp, "nonexistent-wt"))
	if !gitWorkingTreeClean(ctx, repoDir, nil) {
		t.Fatal("expected gitWorkingTreeClean to ignore poisoned GIT_DIR/GIT_WORK_TREE on clean repo")
	}
	canceledCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if gitWorkingTreeClean(canceledCtx, repoDir, nil) {
		t.Fatal("expected gitWorkingTreeClean to fail closed on expired context")
	}
}

func TestSyncRepoRespectsGitignoreUnderPoisonedGitEnv(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.go"), []byte("package demo\nfunc Tracked() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", ".")
	runGitCleanTest(t, repoDir, "commit", "-m", "initial")

	// Write a git-ignored Go file containing code that must never be indexed.
	if err := os.WriteFile(filepath.Join(repoDir, "ignored.go"), []byte("package demo\nfunc IgnoredSecret() int { return 999 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Poison GIT_DIR/GIT_WORK_TREE so any unscrubbed git helper fails or falls back to WalkDir.
	t.Setenv("GIT_DIR", filepath.Join(tmp, "nonexistent.git"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(tmp, "nonexistent-wt"))

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
		t.Fatalf("expected clean state with only ignored.go untracked, got ok=%v err=%v rec=%+v", ok, err, rec)
	}
	meta, err := loadAllRepoFileMeta(st)
	if err != nil {
		t.Fatalf("loadAllRepoFileMeta: %v", err)
	}
	if _, leaked := meta["ignored.go"]; leaked {
		t.Fatalf("git-ignored ignored.go must not be indexed under poisoned GIT_DIR/GIT_WORK_TREE")
	}
	if _, found := meta["tracked.go"]; !found {
		t.Fatalf("expected tracked.go to be indexed, got keys=%v", meta)
	}

	// Incremental SyncRepoPaths must also scrub env for git check-ignore.
	stats, err := SyncRepoPaths(ctx, st, []string{"ignored.go"}, RepoSyncOptions{SkipEmbeddings: true})
	if err != nil {
		t.Fatalf("SyncRepoPaths ignored.go: %v", err)
	}
	if stats.FilesIndexed != 0 {
		t.Fatalf("expected FilesIndexed=0 for ignored.go under poisoned env, got %+v", stats)
	}
}

func TestSyncRepoPathsDetectsUntrackedWhenShowUntrackedFilesNo(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	runGitCleanTest(t, repoDir, "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.go"), []byte("package demo\nfunc Tracked() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", ".")
	runGitCleanTest(t, repoDir, "commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	rec, _, err := st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
		t.Fatalf("expected clean state before untracked file, got err=%v rec=%+v", err, rec)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "untracked.go"), []byte("package demo\nfunc UntrackedLeak() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gitWorkingTreeClean(ctx, repoDir, nil) {
		t.Fatal("expected gitWorkingTreeClean=false with untracked.go even when status.showUntrackedFiles=no")
	}
	stats, err := SyncRepoPaths(ctx, st, []string{"untracked.go"}, RepoSyncOptions{SkipEmbeddings: true})
	if err != nil {
		t.Fatalf("SyncRepoPaths untracked.go: %v", err)
	}
	if stats.FilesIndexed != 1 {
		t.Fatalf("expected untracked.go to be indexed, got %+v", stats)
	}
	rec, _, err = st.GetSyncState("repo")
	if err != nil || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected WorkingTreeClean=false BaseInvalidated=false after indexing untracked file, got err=%v rec=%+v", err, rec)
	}
}

func TestSyncRepoPathsRejectsAssumeUnchangedModification(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.go"), []byte("package demo\nfunc Tracked() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", ".")
	runGitCleanTest(t, repoDir, "commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	runGitCleanTest(t, repoDir, "update-index", "--assume-unchanged", "tracked.go")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.go"), []byte("package demo\nfunc Tracked() int { return 777 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err := SyncRepoPaths(ctx, st, []string{"tracked.go"}, RepoSyncOptions{SkipEmbeddings: true})
	if err != nil {
		t.Fatalf("SyncRepoPaths assume-unchanged: %v", err)
	}
	if stats.FilesIndexed != 1 {
		t.Fatalf("expected FilesIndexed=1, got %+v", stats)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean || rec.BaseInvalidated {
		t.Fatalf("expected WorkingTreeClean=false BaseInvalidated=false for assume-unchanged edit, got ok=%v err=%v rec=%+v", ok, err, rec)
	}
}

func TestSyncRepoPathsFinalizesMetadataOnlyInvalidation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package demo\nfunc Main() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", ".")
	runGitCleanTest(t, repoDir, "commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.IndexPDFs = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Add a brand-new corrupt PDF: submitBatch invalidates the base to write
	// its zero-chunk metadata record, with FilesIndexed=0 and FilesDeleted=0.
	if err := os.WriteFile(filepath.Join(repoDir, "bad.pdf"), []byte("not a valid pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err := SyncRepoPaths(ctx, st, []string{"bad.pdf"}, RepoSyncOptions{
		SkipEmbeddings: true,
		PDFExtractor:   corruptPDFExtractor{},
	})
	if err != nil {
		t.Fatalf("SyncRepoPaths corrupt pdf: %v", err)
	}
	if stats.FilesIndexed != 0 || stats.FilesDeleted != 0 {
		t.Fatalf("expected zero searchable-file delta for new corrupt pdf, got %+v", stats)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || rec.BaseInvalidated {
		t.Fatalf("expected BaseInvalidated=false after successful metadata-only SyncRepoPaths, got ok=%v err=%v rec=%+v", ok, err, rec)
	}
	if rec.WorkingTreeClean == nil || *rec.WorkingTreeClean {
		t.Fatalf("expected WorkingTreeClean=false for untracked corrupt pdf, got rec=%+v", rec)
	}
}

func TestSyncRepoPathsRejectsReplaceObjectMismatch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.go"), []byte("package demo\nfunc Tracked() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", ".")
	runGitCleanTest(t, repoDir, "commit", "-m", "original")
	origSHA := gitHeadSHA(repoDir)

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Create a replacement commit with different content for tracked.go and pin it via git replace.
	runGitCleanTest(t, repoDir, "checkout", "-b", "alt")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.go"), []byte("package demo\nfunc Tracked() int { return 888 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "add", "tracked.go")
	runGitCleanTest(t, repoDir, "commit", "-m", "replacement")
	replSHA := gitHeadSHA(repoDir)
	runGitCleanTest(t, repoDir, "checkout", "main")
	runGitCleanTest(t, repoDir, "replace", origSHA, replSHA)
	// Refresh index and working tree from HEAD via git replace so status is clean
	// while disk bytes match replSHA (888) instead of unreplaced origSHA (1).
	runGitCleanTest(t, repoDir, "read-tree", "--reset", "-u", "HEAD")

	if _, err := SyncRepoPaths(ctx, st, []string{"tracked.go"}, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepoPaths with replace object: %v", err)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean {
		t.Fatalf("expected WorkingTreeClean=false when tracked.go matches a replace object instead of HEAD, got ok=%v err=%v rec=%+v", ok, err, rec)
	}
}

func TestSyncRepoPathsRejectsAssumeUnchangedColonFilenameDelete(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "init", "-b", "main")
	colonName := ":colon.go"
	if err := os.WriteFile(filepath.Join(repoDir, colonName), []byte("package demo\nfunc Colon() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCleanTest(t, repoDir, "--literal-pathspecs", "add", "--", colonName)
	runGitCleanTest(t, repoDir, "commit", "-m", "add colon file")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	runGitCleanTest(t, repoDir, "update-index", "--assume-unchanged", "--", colonName)
	if err := os.Remove(filepath.Join(repoDir, colonName)); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncRepoPaths(ctx, st, []string{colonName}, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepoPaths colon delete: %v", err)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || rec.WorkingTreeClean == nil || *rec.WorkingTreeClean {
		t.Fatalf("expected WorkingTreeClean=false after assume-unchanged delete of %s, got ok=%v err=%v rec=%+v", colonName, ok, err, rec)
	}
}
