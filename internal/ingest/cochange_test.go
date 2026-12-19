package ingest_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func cochangeRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func cochangeWriteFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func cochangeOpenStore(t *testing.T, repoDir, dataDir string, readOnly bool) *store.Store {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestStore_CoChangeRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := cochangeOpenStore(t, repoDir, dataDir, false)

	pairAB, ok := store.NewCoChangePair("b.go", "a.go")
	if !ok || pairAB.A != "a.go" || pairAB.B != "b.go" {
		t.Fatalf("expected canonical pair (a.go, b.go), got (%+v, %v)", pairAB, ok)
	}
	pairAC, _ := store.NewCoChangePair("a.go", "c.go")
	pairAD, _ := store.NewCoChangePair("a.go", "d.go")

	fileCounts := map[string]int{
		"a.go": 5,
		"b.go": 4,
		"c.go": 2,
		"d.go": 5,
	}
	pairCounts := map[store.CoChangePair]int{
		pairAB: 4, // P(b|a)=0.80, P(a|b)=1.00 -> qualifies
		pairAC: 2, // count < 3 -> filtered out
		pairAD: 3, // P(d|a)=0.60, P(a|d)=0.60 -> boundary qualifies
	}
	const wantSHA = "0123456789abcdef0123456789abcdef01234567"
	if err := st.MergeCoChangeDeltas(fileCounts, pairCounts, wantSHA, 5); err != nil {
		t.Fatalf("MergeCoChangeDeltas: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close rw store: %v", err)
	}

	// Reopen read-only and verify durability across close/reopen.
	stRO := cochangeOpenStore(t, repoDir, dataDir, true)
	defer stRO.Close()

	meta, found, err := stRO.GetCoChangeMeta()
	if err != nil || !found {
		t.Fatalf("GetCoChangeMeta after reopen: found=%v err=%v", found, err)
	}
	if meta.LastCommitSHA != wantSHA || meta.CommitsMined != 5 {
		t.Fatalf("unexpected meta after reopen: %+v", meta)
	}

	if got, ok, err := stRO.GetCoChangeFileCount("a.go"); err != nil || !ok || got != 5 {
		t.Fatalf("GetCoChangeFileCount(a.go) = (%d, %v, %v), want (5, true, nil)", got, ok, err)
	}
	if got, ok, err := stRO.GetCoChangePairCount("b.go", "a.go"); err != nil || !ok || got != 4 {
		t.Fatalf("GetCoChangePairCount(b.go, a.go) = (%d, %v, %v), want (4, true, nil)", got, ok, err)
	}

	hints, err := stRO.QueryMissingCoChanges([]string{"a.go"}, 3, 0.60, 10)
	if err != nil {
		t.Fatalf("QueryMissingCoChanges: %v", err)
	}
	if len(hints) != 2 {
		t.Fatalf("expected 2 hints (b.go, d.go), got %+v", hints)
	}
	if hints[0].File != "b.go" || hints[0].TriggeredBy != "a.go" || hints[0].CoChangeCount != 4 || hints[0].FileCount != 5 {
		t.Fatalf("unexpected hints[0]: %+v", hints[0])
	}
	if hints[1].File != "d.go" || hints[1].TriggeredBy != "a.go" || hints[1].CoChangeCount != 3 || hints[1].FileCount != 5 {
		t.Fatalf("unexpected hints[1]: %+v", hints[1])
	}

	// If b.go is already changed, only d.go should be returned.
	hints2, err := stRO.QueryMissingCoChanges([]string{"a.go", "b.go"}, 3, 0.60, 10)
	if err != nil {
		t.Fatalf("QueryMissingCoChanges with b.go: %v", err)
	}
	if len(hints2) != 1 || hints2[0].File != "d.go" {
		t.Fatalf("expected only [d.go], got %+v", hints2)
	}

	// Read-only writes must fail closed.
	if err := stRO.MergeCoChangeDeltas(map[string]int{"x.go": 1}, nil, wantSHA, 1); err == nil {
		t.Fatalf("expected error writing co-change deltas to read-only store")
	}

	// Reopen writable and verify QueryMissingCoChanges cap at 10.
	if err := stRO.Close(); err != nil {
		t.Fatalf("close ro store: %v", err)
	}
	stRW := cochangeOpenStore(t, repoDir, dataDir, false)
	defer stRW.Close()

	capFiles := map[string]int{"hub.go": 10}
	capPairs := make(map[store.CoChangePair]int)
	for i := 0; i < 15; i++ {
		sib := fmt.Sprintf("sib_%02d.go", i)
		capFiles[sib] = 10
		p, _ := store.NewCoChangePair("hub.go", sib)
		capPairs[p] = 8
	}
	capSHA := strings.Repeat("b", 40)
	if err := stRW.MergeCoChangeDeltas(capFiles, capPairs, capSHA, 10); err != nil {
		t.Fatalf("MergeCoChangeDeltas cap: %v", err)
	}
	capped, err := stRW.QueryMissingCoChanges([]string{"hub.go"}, 3, 0.60, 50)
	if err != nil {
		t.Fatalf("QueryMissingCoChanges cap: %v", err)
	}
	if len(capped) != 10 {
		t.Fatalf("expected hard cap of 10 hints, got %d: %+v", len(capped), capped)
	}
}

func TestCoChangeMiner_SkipsSweepsAndDetectsSiblings(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cochangeRunGit(t, repoDir, "init", "-b", "main")

	// 4 commits touching encoder.go + decoder.go together (strong siblings).
	for i := 1; i <= 4; i++ {
		cochangeWriteFile(t, repoDir, "encoder.go", fmt.Sprintf("package p\nvar E = %d\n", i))
		cochangeWriteFile(t, repoDir, "decoder.go", fmt.Sprintf("package p\nvar D = %d\n", i))
		cochangeRunGit(t, repoDir, "add", ".")
		cochangeRunGit(t, repoDir, "commit", "-m", fmt.Sprintf("pair %d", i))
	}

	// 3 giant sweep commits touching 26 files (> 25 limit) including encoder.go + sweep_noise.go.
	for i := 1; i <= 3; i++ {
		cochangeWriteFile(t, repoDir, "encoder.go", fmt.Sprintf("package p\nvar E = %d\n", 100+i))
		for f := 1; f <= 25; f++ {
			name := fmt.Sprintf("sweep_%02d.go", f)
			if f == 1 {
				name = "sweep_noise.go"
			}
			cochangeWriteFile(t, repoDir, name, fmt.Sprintf("package p\nvar S%d = %d\n", f, i))
		}
		cochangeRunGit(t, repoDir, "add", ".")
		cochangeRunGit(t, repoDir, "commit", "-m", fmt.Sprintf("format sweep %d", i))
	}

	// 1 merge commit (must be skipped by --no-merges).
	cochangeRunGit(t, repoDir, "checkout", "-b", "side")
	cochangeWriteFile(t, repoDir, "side.go", "package p\nvar Side = 1\n")
	cochangeRunGit(t, repoDir, "add", ".")
	cochangeRunGit(t, repoDir, "commit", "-m", "side commit")
	cochangeRunGit(t, repoDir, "checkout", "main")
	cochangeWriteFile(t, repoDir, "main_only.go", "package p\nvar Main = 1\n")
	cochangeRunGit(t, repoDir, "add", ".")
	cochangeRunGit(t, repoDir, "commit", "-m", "main commit")
	cochangeRunGit(t, repoDir, "merge", "--no-ff", "side", "-m", "merge side")

	st := cochangeOpenStore(t, repoDir, dataDir, false)
	defer st.Close()

	// Verify SyncRepo wires incremental co-change mining end-to-end.
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	headSHA := cochangeRunGit(t, repoDir, "rev-parse", "HEAD")
	meta, found, err := st.GetCoChangeMeta()
	if err != nil || !found {
		t.Fatalf("GetCoChangeMeta: found=%v err=%v", found, err)
	}
	if meta.LastCommitSHA != headSHA {
		t.Fatalf("meta.LastCommitSHA = %q, want %q", meta.LastCommitSHA, headSHA)
	}
	// 4 pair + 1 side + 1 main_only = 6 non-merge non-sweep commits (3 sweeps + 1 merge skipped).
	if meta.CommitsMined != 6 {
		t.Fatalf("meta.CommitsMined = %d, want 6", meta.CommitsMined)
	}

	hints, err := st.QueryMissingCoChanges([]string{"encoder.go"}, 3, 0.60, 10)
	if err != nil {
		t.Fatalf("QueryMissingCoChanges(encoder.go): %v", err)
	}
	if len(hints) != 1 || hints[0].File != "decoder.go" || hints[0].CoChangeCount != 4 || hints[0].FileCount != 4 {
		t.Fatalf("expected [decoder.go 4/4], got %+v", hints)
	}

	// Sweep partner must NOT be recorded at all.
	if cnt, ok, err := st.GetCoChangePairCount("encoder.go", "sweep_noise.go"); err != nil || ok || cnt != 0 {
		t.Fatalf("expected sweep_noise.go to be ignored, got (%d, %v, %v)", cnt, ok, err)
	}

	// Repeat call at same HEAD must be a no-op (UpToDate=true).
	stStats, err := ingest.MineCoChanges(context.Background(), st, repoDir, ingest.CoChangeMineOptions{})
	if err != nil {
		t.Fatalf("repeat MineCoChanges: %v", err)
	}
	if !stStats.UpToDate || stStats.CommitsScanned != 0 {
		t.Fatalf("expected UpToDate no-op, got %+v", stStats)
	}

	// Incremental new commit updates counts without double-counting prior commits.
	cochangeWriteFile(t, repoDir, "encoder.go", "package p\nvar E = 999\n")
	cochangeWriteFile(t, repoDir, "decoder.go", "package p\nvar D = 999\n")
	cochangeRunGit(t, repoDir, "add", ".")
	cochangeRunGit(t, repoDir, "commit", "-m", "pair 5")
	newHead := cochangeRunGit(t, repoDir, "rev-parse", "HEAD")

	incStats, err := ingest.MineCoChanges(context.Background(), st, repoDir, ingest.CoChangeMineOptions{})
	if err != nil {
		t.Fatalf("incremental MineCoChanges: %v", err)
	}
	if incStats.CommitsScanned != 1 || incStats.LastCommitSHA != newHead {
		t.Fatalf("unexpected incremental stats: %+v (want 1 commit, sha=%s)", incStats, newHead)
	}
	if cnt, ok, err := st.GetCoChangePairCount("encoder.go", "decoder.go"); err != nil || !ok || cnt != 5 {
		t.Fatalf("expected incremented pair count 5, got (%d, %v, %v)", cnt, ok, err)
	}

	// Rewritten history (amend) must reset and rebuild cleanly without double-counting.
	cochangeWriteFile(t, repoDir, "decoder.go", "package p\nvar D = 1000\n")
	cochangeRunGit(t, repoDir, "add", ".")
	cochangeRunGit(t, repoDir, "commit", "--amend", "-m", "pair 5 amended")
	amendedHead := cochangeRunGit(t, repoDir, "rev-parse", "HEAD")

	rwStats, err := ingest.MineCoChanges(context.Background(), st, repoDir, ingest.CoChangeMineOptions{})
	if err != nil {
		t.Fatalf("rewrite MineCoChanges: %v", err)
	}
	if rwStats.LastCommitSHA != amendedHead {
		t.Fatalf("expected LastCommitSHA=%s after amend, got %+v", amendedHead, rwStats)
	}
	if cnt, ok, err := st.GetCoChangePairCount("encoder.go", "decoder.go"); err != nil || !ok || cnt != 5 {
		t.Fatalf("expected rebuilt pair count 5 after amend (no double count), got (%d, %v, %v)", cnt, ok, err)
	}

	// Non-git directory fails open without error.
	nonGit := filepath.Join(tmp, "nongit")
	if err := os.MkdirAll(nonGit, 0o755); err != nil {
		t.Fatal(err)
	}
	ngStats, err := ingest.MineCoChanges(context.Background(), st, nonGit, ingest.CoChangeMineOptions{})
	if err != nil {
		t.Fatalf("non-git MineCoChanges should fail open, got err=%v", err)
	}
	if ngStats.CommitsScanned != 0 {
		t.Fatalf("expected 0 commits for non-git dir, got %+v", ngStats)
	}
}
