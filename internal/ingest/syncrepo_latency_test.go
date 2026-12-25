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

func TestSyncRepo_CommitsSyncStateBeforeReachRebuildAndSelfHeals(t *testing.T) {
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

	if err := os.WriteFile(filepath.Join(repoDir, "core.go"), []byte("package core\n\nfunc Target() {}\nfunc CallerA() { Target() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "tree-db/syncrepo-reach-latency-test"
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if !st.HasNativeCodeGraph() || !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected native graph and reach index after initial SyncRepo")
	}

	if err := os.WriteFile(filepath.Join(repoDir, "core.go"), []byte("package core\n\nfunc Target() {}\nfunc CallerA() { Target() }\nfunc CallerB() { CallerA() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "add callerB")
	newHead := runGit("rev-parse", "HEAD")

	cCtx, cancel := context.WithCancel(ctx)
	var observedBeforeReach bool
	testBeforeRepoReachRebuild = func() {
		rec, ok, getErr := st.GetSyncState("repo")
		if getErr != nil || !ok {
			t.Errorf("GetSyncState(repo) before reach rebuild: ok=%v err=%v", ok, getErr)
			return
		}
		if rec.HeadSHA != newHead || rec.BaseInvalidated || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
			t.Errorf("expected coherent committed sync_state before reach rebuild (head=%s), got %+v", newHead, rec)
			return
		}
		if st.HasCodeGraphReachIndex() {
			t.Errorf("expected reach index invalidated before RebuildCodeGraphReachIndexContext runs")
			return
		}
		observedBeforeReach = true
		cancel()
	}
	defer func() { testBeforeRepoReachRebuild = nil }()

	_, err = SyncRepo(cCtx, st, RepoSyncOptions{SkipEmbeddings: true})
	testBeforeRepoReachRebuild = nil
	cancel()
	if !observedBeforeReach {
		t.Fatalf("testBeforeRepoReachRebuild hook never fired")
	}
	if err == nil || !strings.Contains(err.Error(), "rebuild native code graph reach index") {
		t.Fatalf("expected rebuild native code graph reach index cancel error, got %v", err)
	}

	rec, ok, getErr := st.GetSyncState("repo")
	if getErr != nil || !ok {
		t.Fatalf("GetSyncState(repo): ok=%v err=%v", ok, getErr)
	}
	if rec.HeadSHA != newHead || rec.BaseInvalidated || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
		t.Fatalf("expected coherent sync_state after canceled reach rebuild, got %+v", rec)
	}

	// Follow-up clean SyncRepo must rebuild the reach index and reflect CallerB.
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("follow-up SyncRepo: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=true after follow-up SyncRepo")
	}
	nv, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	reach, found, err := nv.GetCodeGraphReach("target")
	_ = nv.Close()
	if err != nil || !found || len(reach.D1) != 1 || len(reach.D2) != 1 || reach.D2[0].CallerName != "CallerB" {
		t.Fatalf("unexpected reach record after self-heal: found=%v err=%v rec=%+v", found, err, reach)
	}
}

func TestSyncRepo_DocDeleteAndTrailingCommentEditSkipReachRebuild(t *testing.T) {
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

	corePath := filepath.Join(repoDir, "core.go")
	docPath := filepath.Join(repoDir, "notes.md")
	if err := os.WriteFile(corePath, []byte("package core\n\nfunc Target() {}\nfunc CallerA() { Target() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("# Notes\n\nDocs only.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "tree-db/syncrepo-reach-skip-test"
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	rebuilt := 0
	testBeforeRepoReachRebuild = func() {
		rebuilt++
	}
	defer func() { testBeforeRepoReachRebuild = nil }()

	// 1. Delete markdown doc: zero code-graph edges touched -> must skip rebuild.
	if err := os.Remove(docPath); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "delete doc")
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("doc-delete SyncRepo: %v", err)
	}
	if rebuilt != 0 {
		t.Fatalf("expected 0 reach rebuilds on doc-only delete, got %d", rebuilt)
	}

	// 2. Append trailing comment to core.go: edges byte-identical -> must skip rebuild.
	if err := os.WriteFile(corePath, []byte("package core\n\nfunc Target() {}\nfunc CallerA() { Target() }\n// trailing comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "trailing comment")
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("comment-edit SyncRepo: %v", err)
	}
	if rebuilt != 0 {
		t.Fatalf("expected 0 reach rebuilds on trailing comment edit, got %d", rebuilt)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected reach index still valid after doc delete + comment edit")
	}
}

func TestSyncRepo_ZeroDeltaNoOpVectorPolicyCacheInvalidation(t *testing.T) {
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
	cfg.GitHubRepo = "tree-db/syncrepo-vec-cache-test"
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

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	live1, empty := store.CollectionLiveDocsForVectorPolicy(st.RepoChunks)
	if empty || live1 == 0 {
		t.Fatalf("expected non-empty RepoChunks after initial sync, got live=%d empty=%v", live1, empty)
	}
	if !st.IsRepoVectorPolicyHealthy(live1) {
		t.Fatalf("expected RepoVectorPolicyHealthy=true after initial sync (live=%d)", live1)
	}

	// Zero-delta no-op sync keeps healthy cache valid.
	if st2, err := SyncRepo(ctx, st, RepoSyncOptions{}); err != nil || st2.FilesIndexed != 0 || st2.FilesDeleted != 0 {
		t.Fatalf("no-op SyncRepo: stats=%+v err=%v", st2, err)
	}
	if !st.IsRepoVectorPolicyHealthy(live1) {
		t.Fatalf("expected RepoVectorPolicyHealthy=true after no-op sync")
	}

	// Direct InsertBatchWithVectors must immediately invalidate the cache.
	vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte("direct insert invalidation test")})
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	rawDoc := []byte(`{"id":"extra.md#0","path":"extra.md","title":"Extra","heading":"","body":"direct insert invalidation test","chunk_parent":"extra.md","chunk_ordinal":0,"meta":{"updated_at":1}}`)
	if err := st.InsertBatchWithVectors(st.RepoChunks, [][]byte{[]byte("extra.md#0")}, [][]byte{rawDoc}, vecs); err != nil {
		t.Fatalf("InsertBatchWithVectors: %v", err)
	}
	if st.IsRepoVectorPolicyHealthy(live1) {
		t.Fatalf("expected RepoVectorPolicyHealthy=false immediately after InsertBatchWithVectors")
	}

	// Zero-delta SyncRepo re-evaluates policy and restores healthy stamp at new liveDocs.
	if _, err := SyncRepo(ctx, st, RepoSyncOptions{}); err != nil {
		t.Fatalf("post-insert SyncRepo: %v", err)
	}
	live2, empty2 := store.CollectionLiveDocsForVectorPolicy(st.RepoChunks)
	if empty2 || live2 != live1+1 {
		t.Fatalf("expected liveDocs=%d after direct insert, got %d (empty=%v)", live1+1, live2, empty2)
	}
	if !st.IsRepoVectorPolicyHealthy(live2) {
		t.Fatalf("expected RepoVectorPolicyHealthy=true after post-insert SyncRepo (live=%d)", live2)
	}

	// Direct collection DeleteBatch bypassing Store must miss the stamp because liveDocs changed.
	if _, err := st.RepoChunks.DeleteBatch([][]byte{[]byte("extra.md#0")}); err != nil {
		t.Fatalf("DeleteBatch: %v", err)
	}
	live3, _ := store.CollectionLiveDocsForVectorPolicy(st.RepoChunks)
	if live3 != live1 {
		t.Fatalf("expected liveDocs=%d after direct delete, got %d", live1, live3)
	}
	if st.IsRepoVectorPolicyHealthy(live3) {
		t.Fatalf("expected RepoVectorPolicyHealthy=false after direct DeleteBatch changed liveDocs (%d -> %d)", live2, live3)
	}
}

func TestSyncRepo_LargeFunctionReachIncrementalAndOverflow(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")

	// Build two Go files each calling 1100 distinct callees (2200 total > 2048
	// seed budget, while staying under the 2000-edge per-file extraction cap).
	const calleesPerFile = 1100
	buildBigGo := func(prefix string, replaceLastCallee string, extraNewlineCall string) string {
		var sb strings.Builder
		sb.WriteString("package big\n\n")
		for i := 0; i < calleesPerFile; i++ {
			fmt.Fprintf(&sb, "func %sCallee%04d() {}\n", prefix, i)
		}
		fmt.Fprintf(&sb, "func %sReplacementCallee() {}\n", prefix)
		fmt.Fprintf(&sb, "func %sExtraLineCallee() {}\n\n", prefix)
		fmt.Fprintf(&sb, "func %sBigDispatcher() {\n", prefix)
		for i := 0; i < calleesPerFile-1; i++ {
			fmt.Fprintf(&sb, "\t%sCallee%04d()\n", prefix, i)
		}
		if replaceLastCallee != "" {
			fmt.Fprintf(&sb, "\t%s()\n", replaceLastCallee)
		} else {
			fmt.Fprintf(&sb, "\t%sCallee%04d()\n", prefix, calleesPerFile-1)
		}
		if extraNewlineCall != "" {
			fmt.Fprintf(&sb, "\t%s()\n", extraNewlineCall)
		}
		sb.WriteString("}\n")
		return sb.String()
	}

	bigAPath := filepath.Join(repoDir, "big_a.go")
	bigBPath := filepath.Join(repoDir, "big_b.go")
	if err := os.WriteFile(bigAPath, []byte(buildBigGo("A", "", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigBPath, []byte(buildBigGo("B", "", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial big functions")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()
	cfg.GitHubRepo = "tree-db/syncrepo-big-func-reach"
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := SyncRepo(ctx, st, RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	// Edit 1: same-line call replacement inside both 1100-callee functions leaves
	// CallerEndLine and the other 2198 call sites byte-identical, so SyncRepo
	// must stay on the incremental reach path!
	if err := os.WriteFile(bigAPath, []byte(buildBigGo("A", "AReplacementCallee", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigBPath, []byte(buildBigGo("B", "BReplacementCallee", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "same-line replacement")

	syncStats1, err := SyncRepo(ctx, st, RepoSyncOptions{
		SkipEmbeddings: true,
	})
	if err != nil {
		t.Fatalf("same-line SyncRepo: %v", err)
	}
	if !syncStats1.ReachIncremental || syncStats1.ReachFallbackReason != "" {
		t.Fatalf("expected same-line replacement across %d callees to stay incremental, got stats=%+v", calleesPerFile*2, syncStats1)
	}
	nv, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot 1: %v", err)
	}
	repRec, repFound, err := nv.GetCodeGraphReach("areplacementcallee")
	oldRec, oldFound, err2 := nv.GetCodeGraphReach(fmt.Sprintf("acallee%04d", calleesPerFile-1))
	_ = nv.Close()
	if err != nil || !repFound || len(repRec.D1) != 1 || repRec.D1[0].CallerName != "ABigDispatcher" {
		t.Fatalf("expected areplacementcallee D1=[ABigDispatcher], got found=%v err=%v rec=%+v", repFound, err, repRec)
	}
	if err2 != nil || (oldFound && len(oldRec.D1) != 0) {
		t.Fatalf("expected last callee removed from reach, got found=%v err=%v rec=%+v", oldFound, err2, oldRec)
	}

	// Edit 2: inserting a call on a new line in both files shifts CallerEndLine
	// on all 2200 edges (>2048 seed budget), so SyncRepo must report
	// ReachFallbackReason="seeds_overflow" and publish accurate reach records.
	if err := os.WriteFile(bigAPath, []byte(buildBigGo("A", "AReplacementCallee", "AExtraLineCallee")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigBPath, []byte(buildBigGo("B", "BReplacementCallee", "BExtraLineCallee")), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "insert call on new line")

	syncStats2, err := SyncRepo(ctx, st, RepoSyncOptions{
		SkipEmbeddings: true,
	})
	if err != nil {
		t.Fatalf("newline-insert SyncRepo: %v", err)
	}
	if syncStats2.ReachIncremental || syncStats2.ReachFallbackReason != "seeds_overflow" {
		t.Fatalf("expected newline insertion across %d callees to report ReachFallbackReason=seeds_overflow, got stats=%+v", calleesPerFile*2, syncStats2)
	}
	nv2, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot 2: %v", err)
	}
	extraRec, extraFound, err := nv2.GetCodeGraphReach("aextralinecallee")
	c0Rec, c0Found, err2 := nv2.GetCodeGraphReach("acallee0000")
	_ = nv2.Close()
	if err != nil || !extraFound || len(extraRec.D1) != 1 || extraRec.D1[0].CallerName != "ABigDispatcher" {
		t.Fatalf("expected aextralinecallee D1=[ABigDispatcher], got found=%v err=%v rec=%+v", extraFound, err, extraRec)
	}
	if err2 != nil || !c0Found || len(c0Rec.D1) != 1 || c0Rec.D1[0].CallerEndLine != extraRec.D1[0].CallerEndLine {
		t.Fatalf("expected acallee0000 CallerEndLine=%d updated after newline insert, got found=%v err=%v rec=%+v",
			extraRec.D1[0].CallerEndLine, c0Found, err2, c0Rec)
	}
}
