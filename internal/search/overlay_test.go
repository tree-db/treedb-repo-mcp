package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runGitCommit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestCommitPinnedOverlaySearchEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Base commit on main
	writeFile("core.go", "package demo\n\nfunc OldHelper() string {\n\treturn \"legacy_token_alpha\"\n}\n")
	writeFile("deprecated.go", "package demo\n\nfunc ObsoleteHandler() string {\n\treturn \"obsolete phrase marker\"\n}\n")
	writeFile("oldname.go", "package demo\n\nfunc RenamedTarget() int {\n\treturn 11\n}\n")
	writeFile("unchanged.go", "package demo\n\nfunc StableBaseSymbol() string {\n\treturn \"base_stable_marker\"\n}\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Index TreeDB at baseSHA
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

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Create 3 commits on a feature branch WITHOUT re-syncing TreeDB!
	runGitCommit(t, repoDir, "checkout", "-b", "feat/overlay")
	// Commit 1: add new file
	writeFile("feature/cache.go", "package feature\n\n// atomic overlay barrier protects reads\nfunc CommitExactLookup() string {\n\treturn \"atomic overlay barrier\"\n}\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "add feature/cache.go")

	// Commit 2: modify core.go
	writeFile("core.go", "package demo\n\nfunc NewHelper() string {\n\treturn \"upgraded_token_beta\"\n}\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "modify core.go")

	// Commit 3: delete deprecated.go and rename oldname.go -> renamed.go
	if err := os.Remove(filepath.Join(repoDir, "deprecated.go")); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "mv", "oldname.go", "renamed.go")
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "delete deprecated and rename oldname")
	featSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Switch working tree back to main to prove overlay reads git objects without checkout!
	runGitCommit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Fast path: ref == baseSHA
	fastRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "legacy_token_alpha",
		Ref:   baseSHA,
	})
	if err != nil {
		t.Fatalf("fast-path SearchCode: %v", err)
	}
	if fastRes.Snapshot == nil || fastRes.Snapshot.VerifiedCommit != baseSHA || fastRes.Snapshot.OverlayFiles != 0 || fastRes.Snapshot.Drift == nil || *fastRes.Snapshot.Drift {
		t.Fatalf("unexpected fast-path snapshot: %+v", fastRes.Snapshot)
	}
	if len(fastRes.Hits) != 1 || fastRes.Hits[0].Path != "core.go" {
		t.Fatalf("expected legacy_token_alpha at baseSHA, got %+v", fastRes.Hits)
	}

	// 2. Delta path at featSHA: modified file reflects new content, masks old content
	newRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:        "upgraded_token_beta",
		Ref:          featSHA,
		ResponseMode: "passage",
	})
	if err != nil {
		t.Fatalf("overlay SearchCode new content: %v", err)
	}
	if newRes.Snapshot == nil || newRes.Snapshot.VerifiedCommit != featSHA || newRes.Snapshot.BaseCommit != baseSHA || newRes.Snapshot.OverlayFiles < 4 || newRes.Snapshot.Drift == nil || *newRes.Snapshot.Drift {
		t.Fatalf("unexpected overlay snapshot: %+v", newRes.Snapshot)
	}
	if len(newRes.Hits) != 1 || newRes.Hits[0].Path != "core.go" || !strings.Contains(newRes.Hits[0].Passage, "upgraded_token_beta") {
		t.Fatalf("expected upgraded_token_beta passage in core.go, got %+v", newRes.Hits)
	}

	// Stale content in modified file MUST NOT appear at featSHA
	staleRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "legacy_token_alpha",
		Ref:   featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchCode stale: %v", err)
	}
	if len(staleRes.Hits) != 0 {
		t.Fatalf("expected 0 hits for replaced token at featSHA, got %+v", staleRes.Hits)
	}

	// Deleted file MUST NOT appear at featSHA
	delRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "ObsoleteHandler",
		Ref:   featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchCode deleted: %v", err)
	}
	if len(delRes.Hits) != 0 {
		t.Fatalf("expected 0 hits for deleted file at featSHA, got %+v", delRes.Hits)
	}

	// Renamed file MUST appear at renamed.go and NOT at oldname.go
	renRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "RenamedTarget",
		Ref:   featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchCode renamed: %v", err)
	}
	if len(renRes.Hits) != 1 || renRes.Hits[0].Path != "renamed.go" {
		t.Fatalf("expected hit only at renamed.go, got %+v", renRes.Hits)
	}

	// Unchanged base file MUST still be found at featSHA
	baseStableRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "base_stable_marker",
		Ref:   featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchCode unchanged: %v", err)
	}
	if len(baseStableRes.Hits) != 1 || baseStableRes.Hits[0].Path != "unchanged.go" {
		t.Fatalf("expected unchanged.go at featSHA, got %+v", baseStableRes.Hits)
	}

	// 3. PhraseSearch at featSHA (added phrase found, deleted phrase masked)
	phRes, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase: "atomic overlay barrier",
		Ref:    featSHA,
	})
	if err != nil {
		t.Fatalf("overlay PhraseSearch added: %v", err)
	}
	if len(phRes.Hits) != 1 || phRes.Hits[0].Path != "feature/cache.go" || phRes.Snapshot.VerifiedCommit != featSHA {
		t.Fatalf("unexpected overlay phrase hits: %+v", phRes.Hits)
	}
	phDel, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase: "obsolete phrase marker",
		Ref:    featSHA,
	})
	if err != nil {
		t.Fatalf("overlay PhraseSearch deleted: %v", err)
	}
	if len(phDel.Hits) != 0 {
		t.Fatalf("expected deleted phrase masked at featSHA, got %+v", phDel.Hits)
	}

	// 4. SearchSymbols (find_symbol) at featSHA
	symNew, err := eng.SearchSymbols(ctx, search.SymbolOptions{
		Name: "CommitExactLookup",
		Ref:  featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchSymbols new: %v", err)
	}
	if len(symNew.Hits) != 1 || symNew.Hits[0].Path != "feature/cache.go" || symNew.Snapshot.VerifiedCommit != featSHA {
		t.Fatalf("unexpected overlay symbol hits: %+v", symNew.Hits)
	}
	symOld, err := eng.SearchSymbols(ctx, search.SymbolOptions{
		Name: "OldHelper",
		Ref:  featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchSymbols masked: %v", err)
	}
	if len(symOld.Hits) != 0 {
		t.Fatalf("expected OldHelper masked at featSHA, got %+v", symOld.Hits)
	}
	// Analyzed lexical fallback (snake_case -> CamelCase) on overlay symbols
	symLex, err := eng.SearchSymbols(ctx, search.SymbolOptions{
		Name: "commit_exact_lookup",
		Ref:  featSHA,
	})
	if err != nil {
		t.Fatalf("overlay SearchSymbols analyzed lexical: %v", err)
	}
	if len(symLex.Hits) != 1 || symLex.Hits[0].Name != "CommitExactLookup" {
		t.Fatalf("expected analyzed lexical fallback to find CommitExactLookup, got %+v", symLex.Hits)
	}

	// 5. GetFileContextAtRef (modified, deleted, unchanged)
	ctxMod, err := eng.GetFileContextAtRef(ctx, "core.go", featSHA, -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextAtRef modified: %v", err)
	}
	if ctxMod.Status != "indexed" || len(ctxMod.Chunks) == 0 || !strings.Contains(ctxMod.Chunks[0].Body, "upgraded_token_beta") {
		t.Fatalf("unexpected modified file context: %+v", ctxMod)
	}
	ctxDel, err := eng.GetFileContextAtRef(ctx, "deprecated.go", featSHA, -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextAtRef deleted: %v", err)
	}
	if ctxDel.Status != "not_found" || len(ctxDel.Chunks) != 0 {
		t.Fatalf("expected deleted file not_found at featSHA, got %+v", ctxDel)
	}
	ctxBase, err := eng.GetFileContextAtRef(ctx, "unchanged.go", featSHA, -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextAtRef unchanged: %v", err)
	}
	if ctxBase.Status != "indexed" || ctxBase.Snapshot.VerifiedCommit != featSHA {
		t.Fatalf("unexpected unchanged file context: %+v", ctxBase)
	}

	// 6. SearchUnified with ref
	uniRes, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "CommitExactLookup",
		Ref:     featSHA,
		Sources: []string{"repo"},
	})
	if err != nil {
		t.Fatalf("SearchUnified ref: %v", err)
	}
	if len(uniRes.Hits) != 1 || uniRes.Snapshot == nil || uniRes.Snapshot.VerifiedCommit != featSHA {
		t.Fatalf("unexpected SearchUnified ref response: %+v", uniRes)
	}

	// 7. Fail-closed checks: unknown ref and flag-injection ref
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "test", Ref: "deadbeefdeadbeefdeadbeef"}); err == nil {
		t.Fatal("expected fail-closed error for unknown ref")
	}
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "test", Ref: "--all"}); err == nil {
		t.Fatal("expected fail-closed error for leading-dash ref")
	}
	if _, err := eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "test", Collection: "gh_items", Ref: featSHA}); err == nil {
		t.Fatal("expected fail-closed error for ref on gh_items collection")
	}

	// 8. Concurrent LRU cache safety under -race
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ref := featSHA
			q := "CommitExactLookup"
			if idx%2 == 0 {
				ref = baseSHA
				q = "legacy_token_alpha"
			}
			r, err := eng.SearchCode(ctx, search.CodeOptions{Query: q, Ref: ref})
			if err != nil {
				t.Errorf("concurrent SearchCode(%s): %v", ref, err)
				return
			}
			if len(r.Hits) != 1 || r.Snapshot.VerifiedCommit != ref {
				t.Errorf("concurrent mismatch ref=%s hits=%d snap=%+v", ref, len(r.Hits), r.Snapshot)
			}
		}(i)
	}
	wg.Wait()

	// 9. Passage projection strips matched_terms & chunk_count on overlay hits
	if len(newRes.Hits[0].MatchedTerms) != 0 || newRes.Hits[0].ChunkCount != 0 {
		t.Fatalf("expected passage projection to strip matched_terms/chunk_count, got %+v", newRes.Hits[0])
	}

	// 10. Boolean AND / NOT semantics in overlay
	boolHit, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:     `atomic AND overlay`,
		Operator:  "and",
		QueryMode: "boolean",
		Ref:       featSHA,
	})
	if err != nil {
		t.Fatalf("boolean AND match: %v", err)
	}
	if len(boolHit.Hits) != 1 || boolHit.Hits[0].Path != "feature/cache.go" {
		t.Fatalf("expected boolean AND match in feature/cache.go, got %+v", boolHit.Hits)
	}
	boolMiss, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:     `atomic NOT overlay`,
		QueryMode: "boolean",
		Ref:       featSHA,
	})
	if err != nil {
		t.Fatalf("boolean NOT miss: %v", err)
	}
	if len(boolMiss.Hits) != 0 {
		t.Fatalf("expected 0 hits for excluded NOT term in boolean mode, got %+v", boolMiss.Hits)
	}

	// 11. Fuzzy typo query matches overlay chunk when fuzzy=auto (and misses when fuzzy=off)
	fuzzyRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "CommitExactLookp", // 1-char deletion typo of CommitExactLookup
		Ref:   featSHA,
		Fuzzy: "auto",
	})
	if err != nil {
		t.Fatalf("fuzzy overlay search: %v", err)
	}
	if len(fuzzyRes.Hits) != 1 || fuzzyRes.Hits[0].Path != "feature/cache.go" {
		t.Fatalf("expected fuzzy overlay hit for 1-edit typo, got %+v", fuzzyRes.Hits)
	}
	fuzzyOffRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "CommitExactLookp",
		Ref:   featSHA,
		Fuzzy: "off",
	})
	if err != nil {
		t.Fatalf("fuzzy=off overlay search: %v", err)
	}
	if len(fuzzyOffRes.Hits) != 0 {
		t.Fatalf("expected 0 hits when fuzzy=off for typo, got %+v", fuzzyOffRes.Hits)
	}

	// 12. Querying a commit OLDER than the indexed commit (sync at featSHA, query older baseSHA)
	runGitCommit(t, repoDir, "checkout", "feat/overlay")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo at featSHA: %v", err)
	}
	olderRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "legacy_token_alpha",
		Ref:   baseSHA,
	})
	if err != nil {
		t.Fatalf("older commit SearchCode: %v", err)
	}
	if len(olderRes.Hits) != 1 || olderRes.Hits[0].Path != "core.go" || olderRes.Snapshot.VerifiedCommit != baseSHA || olderRes.Snapshot.BaseCommit != featSHA {
		t.Fatalf("expected legacy_token_alpha at older baseSHA, got hits=%+v snap=%+v", olderRes.Hits, olderRes.Snapshot)
	}
	olderNewMiss, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "CommitExactLookup",
		Ref:   baseSHA,
	})
	if err != nil {
		t.Fatalf("older commit masked new file: %v", err)
	}
	if len(olderNewMiss.Hits) != 0 {
		t.Fatalf("expected 0 hits for future file at older baseSHA, got %+v", olderNewMiss.Hits)
	}
	// Restore base sync at main for remaining tests
	runGitCommit(t, repoDir, "checkout", "main")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo back at main: %v", err)
	}

	// 13. Untracked file in live working tree must NOT leak into GetFileContextAtRef
	writeFile("live_only_untracked.go", "package demo\nfunc LiveOnly() {}\n")
	ctxLive, err := eng.GetFileContextAtRef(ctx, "live_only_untracked.go", baseSHA, -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextAtRef untracked: %v", err)
	}
	if ctxLive.Status != "not_found" || ctxLive.SkipReason != "not_found" {
		t.Fatalf("expected not_found for untracked live file at baseSHA, got %+v", ctxLive)
	}

	// 12. Dirty working tree synced into base index MUST fail closed for commit-pinned ref
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("dirty SyncRepo: %v", err)
	}
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "legacy_token_alpha", Ref: baseSHA}); err == nil {
		t.Fatal("expected fail-closed error when base index was synced from a dirty working tree")
	}
}

func TestCommitPinnedOverlayExcludesSymlinks(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "real.go"), []byte("package demo\nfunc Real() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")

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
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Commit a symlink whose target string contains a unique token
	runGitCommit(t, repoDir, "checkout", "-b", "feat/symlink")
	if err := os.Symlink("unique_symlink_target_token.go", filepath.Join(repoDir, "link.go")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "add symlink")
	symSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
	runGitCommit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	res, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "unique_symlink_target_token",
		Ref:   symSHA,
	})
	if err != nil {
		t.Fatalf("SearchCode symlink commit: %v", err)
	}
	if len(res.Hits) != 0 {
		t.Fatalf("symlink target path must not be indexed as file content, got %+v", res.Hits)
	}
}

func TestCommitPinnedOverlaySubdirRepoDir(t *testing.T) {
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "monorepo")
	subDir := filepath.Join(rootDir, "pkg", "svc")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, rootDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(rootDir, "outside.go"), []byte("package root\nfunc OutsideToken() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "service.go"), []byte("package svc\nfunc SubdirBase() string { return \"sub_base_tok\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "ignored.bin"), []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, rootDir, "add", ".")
	runGitCommit(t, rootDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, rootDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(subDir)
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
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Commit modifying both outside.go and pkg/svc/service.go
	runGitCommit(t, rootDir, "checkout", "-b", "feat/sub")
	if err := os.WriteFile(filepath.Join(rootDir, "outside.go"), []byte("package root\nfunc OutsideBranchToken() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "service.go"), []byte("package svc\nfunc SubdirNew() string { return \"sub_feat_tok\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, rootDir, "add", ".")
	runGitCommit(t, rootDir, "commit", "-m", "subdir change")
	featSHA := runGitCommit(t, rootDir, "rev-parse", "HEAD")
	runGitCommit(t, rootDir, "checkout", "main")

	eng := search.NewEngine(st)
	ctx := context.Background()

	// Must find updated subdir file normalized to "service.go" and mask old token
	resNew, err := eng.SearchCode(ctx, search.CodeOptions{Query: "sub_feat_tok", Ref: featSHA})
	if err != nil {
		t.Fatalf("subdir SearchCode new: %v", err)
	}
	if len(resNew.Hits) != 1 || resNew.Hits[0].Path != "service.go" {
		t.Fatalf("expected service.go hit, got %+v", resNew.Hits)
	}
	resOld, err := eng.SearchCode(ctx, search.CodeOptions{Query: "sub_base_tok", Ref: featSHA})
	if err != nil {
		t.Fatalf("subdir SearchCode old: %v", err)
	}
	if len(resOld.Hits) != 0 {
		t.Fatalf("expected old subdir token masked, got %+v", resOld.Hits)
	}
	// Must NOT leak outside.go into subdir overlay
	resOut, err := eng.SearchCode(ctx, search.CodeOptions{Query: "OutsideBranchToken", Ref: featSHA})
	if err != nil {
		t.Fatalf("subdir SearchCode outside: %v", err)
	}
	if len(resOut.Hits) != 0 {
		t.Fatalf("expected outside.go excluded from subdir overlay, got %+v", resOut.Hits)
	}
	// classifyCommitPath via GetFileContextAtRef must find excluded file at subdir path (no double-prefix)
	ctxIgn, err := eng.GetFileContextAtRef(ctx, "ignored.bin", baseSHA, -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextAtRef excluded subdir file: %v", err)
	}
	if ctxIgn.Status != "excluded" || ctxIgn.SkipReason != "excluded_extension" {
		t.Fatalf("expected excluded_extension for ignored.bin in subdir RepoDir, got %+v", ctxIgn)
	}
}

func TestGetFilesContextAtRef_ConcurrentChunkReplacementSnapshotConsistency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	repoDir := t.TempDir()
	siblingNames := []string{"sib0.md", "sib1.md", "sib2.md", "sib3.md"}
	for _, name := range siblingNames {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte("# "+name+"\nSibling line.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "grow.md"), []byte("# grow\ninitial\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	buildChunkGen := func(prefix string, chunkCount int) ([][]byte, [][]byte, string) {
		parentID := store.EncodeParentID("grow.md")
		ids := make([][]byte, 0, chunkCount)
		docs := make([][]byte, 0, chunkCount)
		var full strings.Builder
		for ord := 0; ord < chunkCount; ord++ {
			id := fmt.Sprintf("%s#%d", parentID, ord)
			line1 := fmt.Sprintf("%s_line_%02d_a", prefix, ord*2+1)
			line2 := fmt.Sprintf("%s_line_%02d_b", prefix, ord*2+2)
			body := line1 + "\n" + line2 + "\n"
			full.WriteString(body)
			doc := map[string]any{
				"id":            id,
				"path":          "grow.md",
				"title":         "grow.md",
				"chunk_parent":  parentID,
				"chunk_ordinal": ord,
				"chunk_kind":    "chunk",
				"body":          body,
				"meta": map[string]any{
					"top_dir":     "(root)",
					"sub_dir":     "(root)",
					"ext":         "md",
					"lang":        "markdown",
					"start_line":  ord*2 + 1,
					"end_line":    ord*2 + 2,
					"chunk_count": chunkCount,
					"updated_at":  int64(1700000000),
				},
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal chunk: %v", err)
			}
			ids = append(ids, []byte(id))
			docs = append(docs, raw)
		}
		return ids, docs, full.String()
	}

	// Start with 12-chunk generation so ordinal > 9 sorting (#0..#11, not #0,#1,#10,#11,#2) is verified too.
	genSmallIDs, genSmallDocs, genSmallFull := buildChunkGen("GENA", 2)
	genLargeIDs, genLargeDocs, genLargeFull := buildChunkGen("GENB", 12)
	parentID := [][]byte{[]byte(store.EncodeParentID("grow.md"))}

	replaceChunks := func(ids, docs [][]byte) error {
		if _, err := doccodec.DeleteChunkedDocuments(st.RepoChunks, parentID); err != nil {
			return err
		}
		return st.InsertBatchWithVectors(st.RepoChunks, ids, docs, nil)
	}
	if err := replaceChunks(genLargeIDs, genLargeDocs); err != nil {
		t.Fatalf("seed 12-chunk generation: %v", err)
	}

	eng := search.NewEngine(st)
	reqs := []search.FileContextRequest{
		{Path: "sib0.md"},
		{Path: "sib1.md"},
		{Path: "grow.md"},
		{Path: "sib2.md"},
		{Path: "sib3.md"},
	}

	// Verify >10 chunk ordinal ordering deterministically before starting concurrent writer.
	initialBatch, err := eng.GetFilesContextAtRef(ctx, reqs, "")
	if err != nil {
		t.Fatalf("initial GetFilesContextAtRef: %v", err)
	}
	if len(initialBatch.Files) != 5 || initialBatch.Files[2].Status != "indexed" || initialBatch.Files[2].Content != genLargeFull {
		t.Fatalf("initial 12-chunk batch item mismatch:\ngot status=%q content=%q\nwant=%q",
			initialBatch.Files[2].Status, initialBatch.Files[2].Content, genLargeFull)
	}

	var stopWriter atomic.Bool
	writerErr := make(chan error, 1)
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		useSmall := true
		for !stopWriter.Load() {
			var rErr error
			if useSmall {
				rErr = replaceChunks(genSmallIDs, genSmallDocs)
			} else {
				rErr = replaceChunks(genLargeIDs, genLargeDocs)
			}
			if rErr != nil {
				writerErr <- rErr
				return
			}
			useSmall = !useSmall
		}
		writerErr <- nil
	}()

	var sawIndexed atomic.Int32
	deadline := time.Now().Add(4 * time.Second)
	for i := 0; i < 200 && time.Now().Before(deadline); i++ {
		resp, err := eng.GetFilesContextAtRef(ctx, reqs, "")
		if err != nil {
			stopWriter.Store(true)
			writerWG.Wait()
			t.Fatalf("GetFilesContextAtRef iter %d: %v", i, err)
		}
		if len(resp.Files) != 5 {
			stopWriter.Store(true)
			writerWG.Wait()
			t.Fatalf("expected 5 files, got %d", len(resp.Files))
		}
		grow := resp.Files[2]
		if grow.Status == "indexed" {
			sawIndexed.Add(1)
			switch grow.Content {
			case genSmallFull:
				if grow.EndLine != 4 || grow.TotalLines != 4 {
					stopWriter.Store(true)
					writerWG.Wait()
					t.Fatalf("iter %d: GenA line bounds=(%d,%d), want (4,4)", i, grow.EndLine, grow.TotalLines)
				}
			case genLargeFull:
				if grow.EndLine != 24 || grow.TotalLines != 24 {
					stopWriter.Store(true)
					writerWG.Wait()
					t.Fatalf("iter %d: GenB line bounds=(%d,%d), want (24,24)", i, grow.EndLine, grow.TotalLines)
				}
			default:
				stopWriter.Store(true)
				writerWG.Wait()
				t.Fatalf("iter %d: torn/truncated indexed snapshot for grow.md! status=%q end=%d total=%d content=%q",
					i, grow.Status, grow.EndLine, grow.TotalLines, grow.Content)
			}
		} else if grow.Status != "unindexed" {
			stopWriter.Store(true)
			writerWG.Wait()
			t.Fatalf("iter %d: unexpected status %q (%s)", i, grow.Status, grow.Error)
		}
	}

	stopWriter.Store(true)
	writerWG.Wait()
	if err := <-writerErr; err != nil {
		t.Fatalf("writer failed: %v", err)
	}
	if sawIndexed.Load() == 0 {
		t.Fatal("expected to observe at least one indexed response during concurrent replacements")
	}
}
