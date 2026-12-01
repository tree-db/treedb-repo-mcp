package search

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func runGitForTextCacheTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeTextCacheFixtureFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hitIDSet(hits []Hit) []string {
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	sort.Strings(ids)
	return ids
}

func TestIntersectScoredPostings_TwoPointerAndGalloping(t *testing.T) {
	docs := make([]textHotDoc, 1005)
	for i := range docs {
		docs[i].docLen = 100
	}

	// Two-pointer path (similar lengths).
	cur := []scoredDoc{
		{docID: 1, score: 1, fieldMask: fieldBitBody},
		{docID: 3, score: 1, fieldMask: fieldBitBody},
		{docID: 5, score: 1, fieldMask: fieldBitPath},
		{docID: 7, score: 1, fieldMask: fieldBitBody},
		{docID: 11, score: 1, fieldMask: fieldBitBody},
	}
	next := []hotPosting{
		{docID: 2, tf: 1, fieldMask: fieldBitBody},
		{docID: 3, tf: 2, fieldMask: fieldBitBody},
		{docID: 5, tf: 1, fieldMask: fieldBitPath},
		{docID: 7, tf: 1, fieldMask: fieldBitPath},
		{docID: 11, tf: 3, fieldMask: fieldBitBody},
	}
	got := intersectScoredPostings(append([]scoredDoc(nil), cur...), next, docs, 100, 1.5, false)
	if len(got) != 4 || got[0].docID != 3 || got[1].docID != 5 || got[2].docID != 7 || got[3].docID != 11 {
		t.Fatalf("two-pointer mismatch: got %+v", got)
	}
	if got[0].score <= 1.0 || got[3].score <= got[0].score {
		t.Fatalf("expected BM25 accumulation proportional to tf, got %+v", got)
	}
	// BodyOnly filters out docs whose combined fieldMask lacks fieldBitBody (5 and 7).
	gotBody := intersectScoredPostings(append([]scoredDoc(nil), cur...), next, docs, 100, 1.5, true)
	if len(gotBody) != 2 || gotBody[0].docID != 3 || gotBody[1].docID != 11 {
		t.Fatalf("two-pointer bodyOnly mismatch: got %+v", gotBody)
	}

	// Galloping path (len(big) > 8 * len(small)).
	small := []scoredDoc{
		{docID: 0, score: 1, fieldMask: fieldBitBody},
		{docID: 17, score: 1, fieldMask: fieldBitBody},
		{docID: 100, score: 1, fieldMask: fieldBitBody},
		{docID: 999, score: 1, fieldMask: fieldBitBody},
		{docID: 1000, score: 1, fieldMask: fieldBitBody},
	}
	big := make([]hotPosting, 1000)
	for i := range big {
		big[i] = hotPosting{docID: uint32(i), tf: 1, fieldMask: fieldBitBody}
	}
	gotGallop := intersectScoredPostings(append([]scoredDoc(nil), small...), big, docs, 100, 1.0, false)
	if len(gotGallop) != 4 || gotGallop[0].docID != 0 || gotGallop[1].docID != 17 || gotGallop[2].docID != 100 || gotGallop[3].docID != 999 {
		t.Fatalf("galloping mismatch: got %+v", gotGallop)
	}
	// Empty intersection.
	empty := intersectScoredPostings([]scoredDoc{{docID: 5000, fieldMask: fieldBitBody}}, big, docs, 100, 1.0, false)
	if len(empty) != 0 {
		t.Fatalf("expected empty intersection, got %+v", empty)
	}
}

func TestTextHotCache_ParityWithUncachedPhraseSearch(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	writeTextCacheFixtureFile(t, repoDir, "TreeDB/options.go", `package treedb

// Options configures IndexOuterLeavesInValueLog and write behavior.
type Options struct {
	IndexOuterLeavesInValueLog bool
}

func FlushMemtableBatch() error {
	// flush memtable batch safely
	return nil
}
`)
	writeTextCacheFixtureFile(t, repoDir, "TreeDB/slop_case.go", `package treedb

// flush active memtable write batch with slop gap
func SlopTarget() {
	_ = "IndexOuterLeavesInValueLog"
}
`)
	// Multi-chunk file to exercise MaxPerParent.
	var bigBuf strings.Builder
	bigBuf.WriteString("package treedb\n\n")
	for i := 0; i < 6; i++ {
		fmt.Fprintf(&bigBuf, "// Chunk %d mentions IndexOuterLeavesInValueLog explicitly.\nfunc Fn%d() string {\n", i, i)
		for j := 0; j < 45; j++ {
			fmt.Fprintf(&bigBuf, "\t_ = %d // filler line for chunking %d\n", j, i)
		}
		bigBuf.WriteString("\treturn \"IndexOuterLeavesInValueLog\"\n}\n\n")
	}
	writeTextCacheFixtureFile(t, repoDir, "TreeDB/multi_chunk.go", bigBuf.String())

	// Path-only match (not in body) to test BodyOnly.
	writeTextCacheFixtureFile(t, repoDir, "docs/unique_path_sentinel.md", `# Documentation

This file body does not contain the filename phrase.
`)

	// Verbatim duplicate files to test DedupeContent.
	dupBody := "package mirror\n\n// verbatim duplicate beacon phrase\nfunc MirrorFn() {}\n"
	writeTextCacheFixtureFile(t, repoDir, "pkg/original.go", dupBody)
	writeTextCacheFixtureFile(t, repoDir, "pkg/copy_mirror.go", dupBody)

	// Cross-line tokens that match tokenized phrase but NOT ExactLiteral.
	writeTextCacheFixtureFile(t, repoDir, "pkg/crossline.go", `package pkg

// alpha
// beta
func CrossLine() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/singleline.go", `package pkg

// alpha beta on one line
func SingleLine() {}
`)

	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "initial fixture")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	uncached := NewEngine(st)
	cached := NewEngine(st)
	cached.EnableTextCache()

	cases := []struct {
		name string
		opts PhraseOptions
	}{
		{
			name: "single_term",
			opts: PhraseOptions{Phrase: "SlopTarget", TopK: 10},
		},
		{
			name: "camelcase_identifier",
			opts: PhraseOptions{Phrase: "IndexOuterLeavesInValueLog", TopK: 20, MaxPerParent: 4},
		},
		{
			name: "multi_word_exact",
			opts: PhraseOptions{Phrase: "flush memtable batch", TopK: 10},
		},
		{
			name: "multi_word_with_slop",
			opts: PhraseOptions{Phrase: "flush memtable batch", Slop: 2, TopK: 10},
		},
		{
			name: "exact_literal_excludes_crossline",
			opts: PhraseOptions{Phrase: "alpha beta", ExactLiteral: true, TopK: 10},
		},
		{
			name: "tokenized_includes_crossline",
			opts: PhraseOptions{Phrase: "alpha beta", ExactLiteral: false, TopK: 10},
		},
		{
			name: "path_match_allowed",
			opts: PhraseOptions{Phrase: "unique path sentinel", BodyOnly: false, TopK: 10},
		},
		{
			name: "body_only_excludes_path_match",
			opts: PhraseOptions{Phrase: "unique path sentinel", BodyOnly: true, TopK: 10},
		},
		{
			name: "top_dir_filter",
			opts: PhraseOptions{Phrase: "IndexOuterLeavesInValueLog", TopDir: "TreeDB", TopK: 10},
		},
		{
			name: "ext_filter",
			opts: PhraseOptions{Phrase: "unique path sentinel", Ext: ".md", TopK: 10},
		},
		{
			name: "ext_filter_excludes_go",
			opts: PhraseOptions{Phrase: "IndexOuterLeavesInValueLog", Ext: "md", TopK: 10},
		},
		{
			name: "max_per_parent_cap",
			opts: PhraseOptions{Phrase: "IndexOuterLeavesInValueLog", MaxPerParent: 1, TopK: 10},
		},
		{
			name: "dedupe_content_enabled",
			opts: PhraseOptions{Phrase: "verbatim duplicate beacon phrase", DedupeContent: true, TopK: 10},
		},
		{
			name: "dedupe_content_disabled",
			opts: PhraseOptions{Phrase: "verbatim duplicate beacon phrase", DedupeContent: false, TopK: 10},
		},
		{
			name: "missing_term_zero_hits",
			opts: PhraseOptions{Phrase: "nonexistent_term_xyz_999", TopK: 10},
		},
		{
			name: "explain_falls_back_to_treedb",
			opts: PhraseOptions{Phrase: "IndexOuterLeavesInValueLog", Explain: true, TopK: 5},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := uncached.PhraseSearch(ctx, tc.opts)
			if err != nil {
				t.Fatalf("uncached PhraseSearch: %v", err)
			}
			got, err := cached.PhraseSearch(ctx, tc.opts)
			if err != nil {
				t.Fatalf("cached PhraseSearch: %v", err)
			}

			// Verify same set of matched document IDs (when not capped below total matches
			// where tie-breaking scores might differ slightly, verify same hit count and
			// exact IDs for non-truncated cases).
			if len(got.Hits) != len(want.Hits) {
				t.Fatalf("hit count mismatch: got %d (%v), want %d (%v)", len(got.Hits), hitIDSet(got.Hits), len(want.Hits), hitIDSet(want.Hits))
			}
			if !tc.opts.DedupeContent && tc.opts.MaxPerParent != 1 {
				if !reflect.DeepEqual(hitIDSet(got.Hits), hitIDSet(want.Hits)) {
					t.Fatalf("hit IDs mismatch:\ngot:  %v\nwant: %v", hitIDSet(got.Hits), hitIDSet(want.Hits))
				}
			}
			if tc.opts.DedupeContent && len(got.Hits) == 1 {
				if len(got.Hits[0].DuplicatePaths) != len(want.Hits[0].DuplicatePaths) {
					t.Fatalf("DuplicatePaths mismatch: got %v want %v", got.Hits[0].DuplicatePaths, want.Hits[0].DuplicatePaths)
				}
			}
			if tc.opts.Explain && got.Explain == nil {
				t.Fatalf("expected Explain payload when Explain=true")
			}
			for i, h := range got.Hits {
				if h.Rank != i+1 {
					t.Fatalf("expected Rank=%d, got %d", i+1, h.Rank)
				}
				if h.Source != "repo" {
					t.Fatalf("expected Source=repo, got %q", h.Source)
				}
				if h.Path == "" {
					t.Fatalf("expected non-empty Path on hit %+v", h)
				}
				if h.Snippet == "" {
					t.Fatalf("expected non-empty Snippet on hit %+v", h)
				}
			}
		})
	}

	// Verify second warm query reuses the built cache and body LRU without rebuilding.
	cached.textCacheMu.RLock()
	idx := cached.textCache
	cached.textCacheMu.RUnlock()
	if idx == nil {
		t.Fatalf("expected textCache to be populated after warm queries")
	}
	if idx.docCount == 0 {
		t.Fatalf("expected docCount > 0")
	}
	resWarm, err := cached.PhraseSearch(ctx, PhraseOptions{Phrase: "IndexOuterLeavesInValueLog", TopK: 10})
	if err != nil {
		t.Fatalf("warm repeat PhraseSearch: %v", err)
	}
	if len(resWarm.Hits) == 0 {
		t.Fatalf("expected hits on warm repeat")
	}
}

func TestTextHotCache_RefOverlayModifiedAndDeleted(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	writeTextCacheFixtureFile(t, repoDir, "pkg/keep.go", `package pkg

// shared phrase anchor in keep
func Keep() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/modify.go", `package pkg

// shared phrase anchor before edit
func Modify() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/delete_me.go", `package pkg

// shared phrase anchor in deleted file
func DeleteMe() {}
`)

	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitForTextCacheTest(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	uncached := NewEngine(st)
	cached := NewEngine(st)
	cached.EnableTextCache()

	// Warm the text cache at baseSHA.
	if _, err := cached.PhraseSearch(ctx, PhraseOptions{Phrase: "shared phrase anchor", TopK: 10}); err != nil {
		t.Fatalf("warm PhraseSearch: %v", err)
	}

	// Create commit C2 modifying pkg/modify.go (removing phrase), deleting
	// pkg/delete_me.go, and adding pkg/added.go (with phrase), WITHOUT syncing DB.
	writeTextCacheFixtureFile(t, repoDir, "pkg/modify.go", `package pkg

// completely different comment
func Modify() {}
`)
	if err := os.Remove(filepath.Join(repoDir, "pkg/delete_me.go")); err != nil {
		t.Fatal(err)
	}
	writeTextCacheFixtureFile(t, repoDir, "pkg/added.go", `package pkg

// shared phrase anchor in newly added file
func Added() {}
`)
	runGitForTextCacheTest(t, repoDir, "add", "-A")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "second commit")
	headSHA := runGitForTextCacheTest(t, repoDir, "rev-parse", "HEAD")

	for _, ref := range []string{baseSHA, headSHA, "HEAD"} {
		t.Run("ref_"+ref[:min(len(ref), 8)], func(t *testing.T) {
			opts := PhraseOptions{Phrase: "shared phrase anchor", Ref: ref, TopK: 10}
			want, err := uncached.PhraseSearch(ctx, opts)
			if err != nil {
				t.Fatalf("uncached ref=%s: %v", ref, err)
			}
			got, err := cached.PhraseSearch(ctx, opts)
			if err != nil {
				t.Fatalf("cached ref=%s: %v", ref, err)
			}
			wantPaths := make([]string, len(want.Hits))
			for i, h := range want.Hits {
				wantPaths[i] = h.Path
			}
			gotPaths := make([]string, len(got.Hits))
			for i, h := range got.Hits {
				gotPaths[i] = h.Path
			}
			sort.Strings(wantPaths)
			sort.Strings(gotPaths)
			if !reflect.DeepEqual(gotPaths, wantPaths) {
				t.Fatalf("ref=%s paths mismatch: got %v want %v", ref, gotPaths, wantPaths)
			}
			if ref == headSHA || ref == "HEAD" {
				expected := []string{"pkg/added.go", "pkg/keep.go"}
				if !reflect.DeepEqual(gotPaths, expected) {
					t.Fatalf("expected %v at HEAD, got %v", expected, gotPaths)
				}
			}
		})
	}
}

func TestTextHotCache_StaleWatermarkFallbackAndNoopRefresh(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	writeTextCacheFixtureFile(t, repoDir, "pkg/state.go", `package pkg

// watermark phrase token
func StateC1() {}
`)
	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "c1")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo c1: %v", err)
	}

	eng := NewEngine(st)
	eng.EnableTextCache()

	res1, err := eng.PhraseSearch(ctx, PhraseOptions{Phrase: "watermark phrase token", Ref: "HEAD", TopK: 10})
	if err != nil {
		t.Fatalf("initial ref=HEAD PhraseSearch: %v", err)
	}
	if len(res1.Hits) != 1 || !strings.Contains(res1.Hits[0].Snippet, "watermark phrase token") {
		t.Fatalf("expected 1 hit at C1, got %+v", res1.Hits)
	}

	eng.textCacheMu.RLock()
	gen1 := eng.textCache.gen
	eng.textCacheMu.RUnlock()

	// 1. No-op SyncRepo (same HeadSHA, newer SyncedAt) + RefreshTextCacheWatermark
	// must keep the cache warm (same generation) and serve ref=HEAD cleanly.
	statsNoop, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("no-op SyncRepo: %v", err)
	}
	if statsNoop.FilesIndexed != 0 || statsNoop.FilesDeleted != 0 {
		t.Fatalf("expected no-op sync, got %+v", statsNoop)
	}
	recNoop, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState after no-op: ok=%v err=%v", ok, err)
	}
	eng.RefreshTextCacheWatermark(recNoop.HeadSHA, recNoop.SyncedAt)

	eng.textCacheMu.RLock()
	if eng.textCache == nil || eng.textCache.gen != gen1 || !eng.textCache.baseSyncedAt.Equal(recNoop.SyncedAt) {
		eng.textCacheMu.RUnlock()
		t.Fatalf("expected warm cache with refreshed SyncedAt and unchanged gen")
	}
	eng.textCacheMu.RUnlock()

	resNoop, err := eng.PhraseSearch(ctx, PhraseOptions{Phrase: "watermark phrase token", Ref: "HEAD", TopK: 10})
	if err != nil {
		t.Fatalf("post-noop ref=HEAD PhraseSearch: %v", err)
	}
	if len(resNoop.Hits) != 1 {
		t.Fatalf("expected 1 hit after no-op refresh, got %+v", resNoop.Hits)
	}

	// 2. Advance repo to C2 and sync DB WITHOUT invalidating eng's text cache.
	// A ref=HEAD query MUST detect watermark mismatch and fall back cleanly to
	// TreeDB, returning C2's result (0 hits for removed phrase, 1 hit for new).
	writeTextCacheFixtureFile(t, repoDir, "pkg/state.go", `package pkg

// replaced c2 phrase token
func StateC2() {}
`)
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "c2")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo c2: %v", err)
	}

	resC2Old, err := eng.PhraseSearch(ctx, PhraseOptions{Phrase: "watermark phrase token", Ref: "HEAD", TopK: 10})
	if err != nil {
		t.Fatalf("stale-cache ref=HEAD old phrase: %v", err)
	}
	if len(resC2Old.Hits) != 0 {
		t.Fatalf("expected 0 hits via fail-closed fallback at C2, got %+v", resC2Old.Hits)
	}
	resC2New, err := eng.PhraseSearch(ctx, PhraseOptions{Phrase: "replaced c2 phrase token", Ref: "HEAD", TopK: 10})
	if err != nil {
		t.Fatalf("stale-cache ref=HEAD new phrase: %v", err)
	}
	if len(resC2New.Hits) != 1 || resC2New.Hits[0].Path != "pkg/state.go" {
		t.Fatalf("expected 1 hit for C2 phrase via fallback, got %+v", resC2New.Hits)
	}
}

func TestTextHotCache_ConcurrentQueriesAndInvalidationRace(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	for i := 0; i < 8; i++ {
		writeTextCacheFixtureFile(t, repoDir, fmt.Sprintf("pkg/file_%d.go", i), fmt.Sprintf(`package pkg

// IndexOuterLeavesInValueLog concurrent race fixture %d
func RaceFn%d() string {
	return "IndexOuterLeavesInValueLog"
}
`, i, i))
	}
	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "race fixture")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	rec, _, err := st.GetSyncState("repo")
	if err != nil {
		t.Fatalf("GetSyncState: %v", err)
	}

	eng := NewEngine(st)
	eng.EnableTextCache()

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				opts := PhraseOptions{
					Phrase:       "IndexOuterLeavesInValueLog",
					TopK:         10,
					ExactLiteral: i%3 == 0,
					BodyOnly:     i%2 == 0,
				}
				if id%2 == 1 {
					opts.Ref = "HEAD"
				}
				res, err := eng.PhraseSearch(ctx, opts)
				if err != nil {
					errCh <- err
					return
				}
				if len(res.Hits) == 0 {
					errCh <- fmt.Errorf("goroutine %d iter %d: expected hits, got 0", id, i)
					return
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			if i%2 == 0 {
				eng.RefreshTextCacheWatermark(rec.HeadSHA, rec.SyncedAt)
			} else {
				eng.InvalidateTextCache()
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent text cache error: %v", err)
	}
}

func TestASCIIFoldHelpers(t *testing.T) {
	if got := indexASCIIFoldBoundary("revalue logging here", "value log"); got != -1 {
		t.Fatalf("expected partial-word match to be rejected, got %d", got)
	}
	if got := indexASCIIFoldBoundary("the Value Log pointer", "value log"); got != 4 {
		t.Fatalf("expected boundary match at 4, got %d", got)
	}
	if got := indexASCIIFoldBoundary("opts.IndexOuterLeavesInValueLog = true", "IndexOuterLeavesInValueLog"); got != 5 {
		t.Fatalf("expected compound ident match at 5, got %d", got)
	}
}

func TestTextHotCache_LazyBatchedFetchStopsEarly(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Create 120 matching files so a TopK=5 query should lazily fetch & verify
	// only the first batch (stopping immediately after collecting 5 + 1 hits).
	for i := 0; i < 120; i++ {
		writeTextCacheFixtureFile(t, repoDir, fmt.Sprintf("pkg/lazy_%03d.go", i), fmt.Sprintf(`package pkg

// value log pointer comment %d
func LazyFn%03d() {}
`, i, i))
	}

	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "lazy batch fixture")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := NewEngine(st)
	eng.EnableTextCache()

	res, err := eng.PhraseSearch(ctx, PhraseOptions{Phrase: "value log pointer", TopK: 5})
	if err != nil {
		t.Fatalf("PhraseSearch: %v", err)
	}
	if len(res.Hits) != 5 {
		t.Fatalf("expected 5 hits, got %d", len(res.Hits))
	}
	if res.Stats == nil || !res.Stats.Truncated {
		t.Fatalf("expected Stats.Truncated=true, got %+v", res.Stats)
	}
	if res.Stats.CandidatesEvaluated > 32 {
		t.Fatalf("expected lazy batch verification to stop early (<= 32), got CandidatesEvaluated=%d", res.Stats.CandidatesEvaluated)
	}

	// Verify pointer-free binary search lookupTerm works for indexed and missing terms.
	eng.textCacheMu.RLock()
	idx := eng.textCache
	eng.textCacheMu.RUnlock()
	if idx == nil {
		t.Fatalf("expected textCache to be built")
	}
	if sp, ok := idx.lookupTerm("pointer"); !ok || sp.len != 120 {
		t.Fatalf("expected lookupTerm(pointer) len=120, got ok=%v span=%+v", ok, sp)
	}
	if _, ok := idx.lookupTerm("definitely_absent_term_xyz"); ok {
		t.Fatalf("expected missing term lookup to return false")
	}
}

func TestTextHotCache_CompoundVariantsAndBlankLineParity(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Compound identifier variants that must all match "FooBar" (exact parity with TreeDB):
	writeTextCacheFixtureFile(t, repoDir, "pkg/exact.go", `package pkg
func FooBar() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/superstring.go", `package pkg
func MyFooBarBaz() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/snake.go", `package pkg
func foo_bar() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/spaced.go", `package pkg
// foo bar spaced comment
func Spaced() {}
`)
	// Multi-line phrases across blank lines (slop=0 and slop=1):
	writeTextCacheFixtureFile(t, repoDir, "pkg/blanklines.go", `package pkg

/*
alpha


beta
*/
func BlankLines() {}
`)
	writeTextCacheFixtureFile(t, repoDir, "pkg/blanklines_slop.go", `package pkg

/*
gamma


middle


delta
*/
func BlankLinesSlop() {}
`)
	// Substring false-positive guard for ExactLiteral ("bobcat dogma" contains "cat dog"
	// as a raw substring, while "cat mouse dog" has gap > 0).
	writeTextCacheFixtureFile(t, repoDir, "pkg/exact_boundary.go", `package pkg

/*
cat mouse dog
bobcat dogma
*/
func ExactBoundary() {}
`)
	// Case-folded camelCase false-positive guard ("foobar" does NOT split into
	// ["foo","bar"], while "foo mouse bar" has gap > 0).
	writeTextCacheFixtureFile(t, repoDir, "pkg/folded_camel.go", `package pkg

/*
quxquux
qux mouse quux
*/
func FoldedCamel() {}
`)

	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "variants and blank lines fixture")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	uncached := NewEngine(st)
	cached := NewEngine(st)
	cached.EnableTextCache()

	for _, tc := range []struct {
		name string
		opts PhraseOptions
		min  int
	}{
		{
			name: "compound_variants_FooBar",
			opts: PhraseOptions{Phrase: "FooBar", TopK: 10},
			min:  4,
		},
		{
			name: "blank_lines_slop0",
			opts: PhraseOptions{Phrase: "alpha beta", Slop: 0, TopK: 10},
			min:  1,
		},
		{
			name: "blank_lines_slop1",
			opts: PhraseOptions{Phrase: "gamma delta", Slop: 1, TopK: 10},
			min:  1,
		},
		{
			name: "blank_lines_slop0_rejects_gap",
			opts: PhraseOptions{Phrase: "gamma delta", Slop: 0, TopK: 10},
			min:  0,
		},
		{
			name: "exact_literal_rejects_partial_word_substring",
			opts: PhraseOptions{Phrase: "cat dog", ExactLiteral: true, TopK: 10},
			min:  0,
		},
		{
			name: "folded_camelcase_rejects_unsplit_lowercase",
			opts: PhraseOptions{Phrase: "QuxQuux", TopK: 10},
			min:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := uncached.PhraseSearch(ctx, tc.opts)
			if err != nil {
				t.Fatalf("uncached: %v", err)
			}
			got, err := cached.PhraseSearch(ctx, tc.opts)
			if err != nil {
				t.Fatalf("cached: %v", err)
			}
			if len(got.Hits) < tc.min {
				t.Fatalf("expected >= %d hits, got %d (%v)", tc.min, len(got.Hits), hitIDSet(got.Hits))
			}
			if !reflect.DeepEqual(hitIDSet(got.Hits), hitIDSet(want.Hits)) {
				t.Fatalf("parity mismatch:\ngot:  %v\nwant: %v", hitIDSet(got.Hits), hitIDSet(want.Hits))
			}
		})
	}
}

func TestTextHotCache_DedupeContentCollectsDuplicatePathsAfterTopK(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Candidate A (highest rank), Candidate B (distinct second hit triggering
	// moreAfterTopK when TopK=1), Candidate C (verbatim duplicate of A sorted
	// after B by path). C must still be recorded in A's DuplicatePaths.
	dupBody := "package pkg\n\n// dedupe sentinel phrase repeated dedupe sentinel phrase\nfunc Dup() {}\n"
	writeTextCacheFixtureFile(t, repoDir, "pkg/a_orig.go", dupBody)
	writeTextCacheFixtureFile(t, repoDir, "pkg/b_other.go", "package pkg\n\n// dedupe sentinel phrase other dedupe sentinel phrase\nfunc Other() {}\n")
	writeTextCacheFixtureFile(t, repoDir, "pkg/z_copy.go", dupBody)

	runGitForTextCacheTest(t, repoDir, "init", "-b", "main")
	runGitForTextCacheTest(t, repoDir, "add", ".")
	runGitForTextCacheTest(t, repoDir, "commit", "-m", "dedupe after topK fixture")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := NewEngine(st)
	eng.EnableTextCache()

	res, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrase:        "dedupe sentinel phrase",
		TopK:          1,
		DedupeContent: true,
	})
	if err != nil {
		t.Fatalf("PhraseSearch: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Path != "pkg/a_orig.go" {
		t.Fatalf("expected 1 hit for pkg/a_orig.go, got %+v", res.Hits)
	}
	if res.Stats == nil || !res.Stats.Truncated {
		t.Fatalf("expected Stats.Truncated=true, got %+v", res.Stats)
	}
	if !reflect.DeepEqual(res.Hits[0].DuplicatePaths, []string{"pkg/z_copy.go"}) {
		t.Fatalf("expected DuplicatePaths=[pkg/z_copy.go], got %+v", res.Hits[0].DuplicatePaths)
	}
}
