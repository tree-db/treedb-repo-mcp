package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openSearchUXFixture(t *testing.T) (*store.Store, *search.Engine, string) {
	t.Helper()
	repoDir := t.TempDir()
	dataDir := t.TempDir()
	outsideDir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// 1. Exact literal, slash-separated, line-wrapped, path-only, and mirror cases.
	writeFile("docs/exact.md", "# Exact Notes\n\nLine three talks about orientation holonomy in plain prose.\n")
	writeFile("docs/slash.md", "# Atlas\n\nLine three assigns terminal X an orientation/holonomy interpretation.\n")
	writeFile("docs/wrap.md", "# Wrap\n\nLine three ends with orientation\nholonomy on the next line.\n")
	writeFile("docs/orientation-holonomy/path-only.md", "# Unrelated\n\nThis body discusses unrelated physics parameters only.\n")
	writeFile("docs/mirror/exact-copy.md", "# Exact Notes\n\nLine three talks about orientation holonomy in plain prose.\n")

	// 2. TreeDB TextAnalyzerCode parity cases: camelCase/snake_case splitting, stopwords, cumulative slop.
	writeFile("docs/ident.md", "# Ident\n\nMixed FooBar baz and alpha my_long_var beta and end of line.\n")
	writeFile("docs/no-stop-gap.md", "# Gap\n\nDirect end line without stopword and a x b y c cumulative slop.\n")

	// 3. Excluded JSON, binary, oversized, and .git files.
	writeFile("data/br_medium.json", `{"slot": 1, "value": 42}`)
	writeFile("data/blob.txt", "abc\x00def")
	writeFile("data/big.md", strings.Repeat("a", 4096))
	writeFile(".git/hooks/pre-commit.sh", "#!/bin/sh\necho ok\n")

	// 4. Symlinked parent directory pointing outside repoDir (must not escape!).
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.md"), []byte("outside secret"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "escape-link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "snissn/physics"
	cfg.MaxFileBytes = 2048 // makes data/big.md too_large

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	// Seed one GitHub comment for comment-only telemetry verification.
	commentDoc, err := json.Marshal(map[string]any{
		"review_path":   "docs/exact.md",
		"parent_title":  "Orientation discussion",
		"body":          "Unique comment about graviton holonomy resonance.",
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"parent_kind":   "issue",
			"parent_number": 4156,
			"comment_id":    "c-1",
			"comment_kind":  "issue_comment",
			"author":        "alice",
			"is_bot":        false,
			"url":           "https://github.com/snissn/physics/issues/4156#issuecomment-1",
			"chunk_count":   1,
			"created_at":    time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC).Unix(),
			"updated_at":    time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC).Unix(),
		},
	})
	if err != nil {
		t.Fatalf("marshal comment: %v", err)
	}
	if _, err := doccodec.InsertJSON(st.GHComments, []byte("c-1#0"), commentDoc); err != nil {
		t.Fatalf("insert comment: %v", err)
	}

	if err := st.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo: "snissn/physics",
		HeadSHA:    "aa4af67ddf264cdf32cddfbae1849f821b852eb1",
		SyncedAt:   time.Date(2026, 11, 27, 6, 14, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutSyncState(repo): %v", err)
	}
	if err := st.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo: "snissn/physics",
		SyncedAt:   time.Date(2026, 11, 27, 6, 34, 54, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutSyncState(github): %v", err)
	}

	// Add a non-git excluded dir file (node_modules) and an eligible file AFTER SyncRepo.
	writeFile("node_modules/pkg/readme.md", "# Ignored dep\n")
	writeFile("docs/unindexed-new.md", "# Fresh File\n\nCreated after snapshot sync.\n")

	return st, search.NewEngine(st), repoDir
}

func TestSearchUX_SnapshotHeaderAndStats(t *testing.T) {
	_, eng, _ := openSearchUXFixture(t)

	resp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query:            "orientation holonomy",
		TopK:             2,
		MaxChunksPerFile: 1,
	})
	if err != nil {
		t.Fatalf("SearchCode: %v", err)
	}
	if resp.Snapshot == nil || resp.Snapshot.Repo != "snissn/physics" || resp.Snapshot.IndexedHeadSHA != "aa4af67ddf264cdf32cddfbae1849f821b852eb1" {
		t.Fatalf("unexpected Snapshot=%+v", resp.Snapshot)
	}
	if resp.Snapshot.RepoSyncedAt == "" || resp.Snapshot.GitHubSyncedAt == "" {
		t.Fatalf("expected non-empty sync timestamps in Snapshot=%+v", resp.Snapshot)
	}
	if resp.Stats == nil || resp.Stats.ReturnedHits != 2 || resp.Stats.UniqueParents != 2 || !resp.Stats.Truncated || resp.Stats.CandidateBudgetExhausted {
		t.Fatalf("unexpected Stats=%+v for %d hits", resp.Stats, len(resp.Hits))
	}

	// Exhaustive 0-hit and 1-hit queries with default TopK=10, MaxChunksPerFile=2
	// must NOT falsely set Truncated or CandidateBudgetExhausted.
	zeroResp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query:            "nonexistent_quantum_token_xyz",
		TopK:             10,
		MaxChunksPerFile: 2,
	})
	if err != nil {
		t.Fatalf("SearchCode zero hits: %v", err)
	}
	if zeroResp.Stats == nil || zeroResp.Stats.Truncated || zeroResp.Stats.CandidateBudgetExhausted {
		t.Fatalf("exhaustive 0-hit SearchCode falsely reported truncation/budget exhaustion: %+v", zeroResp.Stats)
	}

	// Scalar-filtered IndexStatePostfilter query with MaxChunksPerFile == TopK (non-binding collapse)
	// must still report Truncated=true when more filtered docs exist, without CandidateBudgetExhausted.
	filtResp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query:            "orientation",
		Ext:              "md",
		TopK:             2,
		MaxChunksPerFile: 2,
	})
	if err != nil {
		t.Fatalf("SearchCode filtered TopK=2: %v", err)
	}
	if filtResp.Stats == nil || !filtResp.Stats.Truncated || filtResp.Stats.CandidateBudgetExhausted {
		t.Fatalf("filtered TopK=2 SearchCode expected Truncated=true CandidateBudgetExhausted=false, got %+v", filtResp.Stats)
	}

	// Comment-only SearchGitHub must not double-count commentStats or falsely set Truncated=true.
	ghResp, err := eng.SearchGitHub(context.Background(), search.GitHubOptions{
		Query: "graviton",
		Scope: "comments",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchGitHub(comments): %v", err)
	}
	if len(ghResp.Hits) != 1 || ghResp.Stats == nil {
		t.Fatalf("expected 1 comment hit + stats, got hits=%d stats=%+v", len(ghResp.Hits), ghResp.Stats)
	}
	if ghResp.Stats.CandidatesEvaluated != 1 || ghResp.Stats.Truncated || ghResp.Stats.CandidateBudgetExhausted {
		t.Fatalf("comment-only search double-counted stats or falsely truncated: %+v", ghResp.Stats)
	}

	uResp, err := eng.SearchUnified(context.Background(), search.UnifiedOptions{
		Query: "orientation",
		TopK:  3,
	})
	if err != nil {
		t.Fatalf("SearchUnified: %v", err)
	}
	if uResp.Snapshot == nil || uResp.Snapshot.Repo != "snissn/physics" || uResp.Stats == nil {
		t.Fatalf("expected Snapshot and Stats on SearchUnified, got snap=%+v stats=%+v", uResp.Snapshot, uResp.Stats)
	}
}

func TestSearchUX_PhraseProvenanceFiltersAndAnalyzerParity(t *testing.T) {
	_, eng, _ := openSearchUXFixture(t)

	allResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:       "orientation holonomy",
		Collection:   "repo",
		TopK:         20,
		MaxPerParent: 1,
	})
	if err != nil {
		t.Fatalf("PhraseSearch default: %v", err)
	}
	byPath := make(map[string]search.Hit, len(allResp.Hits))
	for _, h := range allResp.Hits {
		byPath[h.Path] = h
	}
	if h, ok := byPath["docs/slash.md"]; !ok || h.MatchLine != 3 || h.MatchEndLine != 3 || h.MatchExcerpt != "orientation/holonomy" || !strings.Contains(h.Snippet, "**orientation/holonomy**") {
		t.Fatalf("unexpected docs/slash.md hit: %+v", h)
	}
	if h, ok := byPath["docs/wrap.md"]; !ok || h.MatchLine != 3 || h.MatchEndLine != 4 {
		t.Fatalf("unexpected docs/wrap.md hit: %+v", h)
	}
	if h, ok := byPath["docs/orientation-holonomy/path-only.md"]; !ok || len(h.MatchFields) != 1 || h.MatchFields[0] != "path" {
		t.Fatalf("unexpected path-only hit: %+v", h)
	}

	// body_only=true excludes path-only match.
	bodyResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:       "orientation holonomy",
		Collection:   "repo",
		BodyOnly:     true,
		TopK:         20,
		MaxPerParent: 1,
	})
	if err != nil {
		t.Fatalf("PhraseSearch body_only: %v", err)
	}
	for _, h := range bodyResp.Hits {
		if h.Path == "docs/orientation-holonomy/path-only.md" {
			t.Fatalf("body_only=true should have excluded path-only hit")
		}
	}
	if bodyResp.Stats.OmittedByPostFilter == 0 {
		t.Fatalf("expected OmittedByPostFilter > 0 for body_only, stats=%+v", bodyResp.Stats)
	}

	// exact_literal=true + body_only=true + dedupe_content=true collapses mirror.
	litResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:        "orientation holonomy",
		Collection:    "repo",
		BodyOnly:      true,
		ExactLiteral:  true,
		DedupeContent: true,
		TopK:          20,
		MaxPerParent:  1,
	})
	if err != nil {
		t.Fatalf("PhraseSearch exact_literal+dedupe: %v", err)
	}
	if len(litResp.Hits) != 1 || len(litResp.Hits[0].DuplicatePaths) != 1 {
		t.Fatalf("expected 1 deduplicated hit with 1 duplicate_path, got %+v", litResp.Hits)
	}

	// TreeDB TextAnalyzerCode parity: camelCase splits FooBar -> ["foo", "bar"] and
	// snake_case splits my_long_var -> ["my", "long", "var"] (3 intervening tokens).
	identResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "foo bar baz",
		Collection: "repo",
		BodyOnly:   true,
		TopK:       10,
	})
	if err != nil || len(identResp.Hits) != 1 || identResp.Hits[0].MatchExcerpt != "FooBar baz" {
		t.Fatalf("camelCase analyzer parity failed: err=%v hits=%+v", err, identResp.Hits)
	}
	identCamelResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "FooBar baz",
		Collection: "repo",
		BodyOnly:   true,
		TopK:       10,
	})
	if err != nil || len(identCamelResp.Hits) != 1 || identCamelResp.Hits[0].MatchExcerpt != "FooBar baz" {
		t.Fatalf("camelCase phrase parity failed: err=%v hits=%+v", err, identCamelResp.Hits)
	}
	slopResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "alpha beta",
		Slop:       3,
		Collection: "repo",
		BodyOnly:   true,
		TopK:       10,
	})
	if err != nil || len(slopResp.Hits) != 1 || slopResp.Hits[0].MatchExcerpt != "alpha my_long_var beta" {
		t.Fatalf("snake_case split-token slop parity failed: err=%v hits=%+v", err, slopResp.Hits)
	}
	snakeResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "my_long_var",
		Slop:       0,
		Collection: "repo",
		BodyOnly:   true,
		TopK:       10,
	})
	if err != nil || len(snakeResp.Hits) != 1 || snakeResp.Hits[0].MatchExcerpt != "my_long_var" {
		t.Fatalf("snake_case phrase parity failed: err=%v hits=%+v", err, snakeResp.Hits)
	}

	// Stopword minimum gap parity: "end of line" (wantGap=2) must NOT match "end line" (gap=1).
	gapResp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "end of line",
		Collection: "repo",
		BodyOnly:   true,
		TopK:       10,
	})
	if err != nil || len(gapResp.Hits) != 1 || gapResp.Hits[0].Path != "docs/ident.md" {
		t.Fatalf("stopword min-gap parity failed: err=%v hits=%+v", err, gapResp.Hits)
	}
}

func TestSearchUX_UnderfilledPhrasePostFilterReportsTruncation(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Create 70 path-only matching files (> reqTopK=64 when topK=1) so post-filtering
	// yields 0 body matches while leaving unexamined native matches beyond reqTopK.
	for i := 0; i < 70; i++ {
		rel := fmt.Sprintf("docs/omega-flux/file-%03d.md", i)
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("# Note\n\nBody text has no matching terms.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	eng := search.NewEngine(st)
	for _, explain := range []bool{false, true} {
		resp, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
			Phrase:     "omega flux",
			Collection: "repo",
			BodyOnly:   true,
			TopK:       1,
			Explain:    explain,
		})
		if err != nil {
			t.Fatalf("explain=%v PhraseSearch: %v", explain, err)
		}
		if len(resp.Hits) != 0 {
			t.Fatalf("explain=%v expected 0 body_only hits, got %d", explain, len(resp.Hits))
		}
		if resp.Stats == nil || !resp.Stats.Truncated {
			t.Fatalf("explain=%v expected Truncated=true when >64 candidates existed beyond post-filter window, stats=%+v", explain, resp.Stats)
		}
	}
}

func TestSearchUX_GetFileContextSkipReasonsAndMCP(t *testing.T) {
	st, eng, _ := openSearchUXFixture(t)

	cases := []struct {
		path           string
		wantStatus     string
		wantSkipReason string
		wantChunks     int
	}{
		{path: "docs/exact.md", wantStatus: "indexed", wantSkipReason: "", wantChunks: 1},
		{path: "./docs/exact.md", wantStatus: "indexed", wantSkipReason: "", wantChunks: 1},
		{path: "data/br_medium.json", wantStatus: "excluded", wantSkipReason: "excluded_extension", wantChunks: 0},
		{path: "data/blob.txt", wantStatus: "excluded", wantSkipReason: "empty_or_binary", wantChunks: 0},
		{path: "data/big.md", wantStatus: "excluded", wantSkipReason: "too_large", wantChunks: 0},
		{path: ".git/hooks/pre-commit.sh", wantStatus: "excluded", wantSkipReason: "excluded_dir", wantChunks: 0},
		{path: "node_modules/pkg/readme.md", wantStatus: "excluded", wantSkipReason: "excluded_dir", wantChunks: 0},
		{path: "escape-link/secret.md", wantStatus: "excluded", wantSkipReason: "symlink_or_non_regular", wantChunks: 0},
		{path: "docs/unindexed-new.md", wantStatus: "unindexed", wantSkipReason: "not_indexed_yet", wantChunks: 0},
		{path: "docs/does-not-exist.md", wantStatus: "not_found", wantSkipReason: "not_found", wantChunks: 0},
		{path: "../outside.md", wantStatus: "excluded", wantSkipReason: "invalid_path", wantChunks: 0},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			res, err := eng.GetFileContextDetailed(tc.path, -1, 0, 0)
			if err != nil {
				t.Fatalf("GetFileContextDetailed(%q): %v", tc.path, err)
			}
			if res.Status != tc.wantStatus || res.SkipReason != tc.wantSkipReason || len(res.Chunks) != tc.wantChunks {
				t.Fatalf("path=%q got status=%q skip=%q chunks=%d (detail=%q); want status=%q skip=%q chunks=%d",
					tc.path, res.Status, res.SkipReason, len(res.Chunks), res.Detail,
					tc.wantStatus, tc.wantSkipReason, tc.wantChunks)
			}
			if res.Snapshot == nil || res.Snapshot.Repo != "snissn/physics" {
				t.Fatalf("expected Snapshot header on GetFileContextDetailed, got %+v", res.Snapshot)
			}
		})
	}

	srv := mcpserver.New(st, nil)
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"data/br_medium.json"}}}`
	rawResp, err := srv.HandleMessage(context.Background(), []byte(req))
	if err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawResp, &rpc); err != nil {
		t.Fatalf("unmarshal rpc: %v", err)
	}
	if rpc.Result.IsError || len(rpc.Result.Content) == 0 {
		t.Fatalf("unexpected MCP error/empty result: %s", string(rawResp))
	}
	var fc search.FileContextResponse
	if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &fc); err != nil {
		t.Fatalf("unmarshal FileContextResponse: %v", err)
	}
	if fc.Status != "excluded" || fc.SkipReason != "excluded_extension" || fc.Snapshot == nil || fc.Snapshot.IndexedHeadSHA == "" {
		t.Fatalf("unexpected MCP get_file_context payload: %+v", fc)
	}
}

func TestSearchUX_PersistedSnapshotRepoAndGitIgnoredFile(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	if out, err := exec.Command("git", "-C", repoDir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, string(out))
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored/\n*.tmp.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ignored", "notes.md"), []byte("# Secret draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "keep.md"), []byte("# Keep\n\nTracked prose.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "snissn/physics"
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo: "snissn/physics",
		HeadSHA:    "1111111111111111111111111111111111111111",
		SyncedAt:   time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen read-only with a DIFFERENT configured GitHubRepo: snapshot.repo
	// must still report the persisted indexed repo ("snissn/physics").
	cfg.GitHubRepo = "snissn/other-repo"
	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	eng := search.NewEngine(ro)

	res, err := eng.GetFileContextDetailed("ignored/notes.md", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed(ignored/notes.md): %v", err)
	}
	if res.Status != "excluded" || res.SkipReason != "gitignored" {
		t.Fatalf("expected excluded/gitignored, got status=%q skip=%q detail=%q", res.Status, res.SkipReason, res.Detail)
	}
	if res.Snapshot == nil || res.Snapshot.Repo != "snissn/physics" {
		t.Fatalf("expected persisted snapshot.repo=snissn/physics, got %+v", res.Snapshot)
	}
}

func TestSearchUX_MultiBlockSealedExplainTruncationAccuracy(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	// Populate >220 files across distinct posting blocks so Maintain seals multiple
	// blocks where disjoint terms exercise Block-Max non-overlapping block skipping.
	for i := 0; i < 240; i++ {
		var body string
		switch {
		case i == 0:
			body = "blockalphaonly sharedcommonterm rarealphaunique\n"
		case i == 239:
			body = "blockomegaonly sharedcommonterm rareomegaunique\n"
		case i == 120:
			body = "exactsinglehit phrasewitness sharedcommonterm\n"
		case i < 120:
			body = fmt.Sprintf("blockalphaonly sharedcommonterm filler_low_%03d\n", i)
		default:
			body = fmt.Sprintf("blockomegaonly sharedcommonterm filler_high_%03d\n", i)
		}
		p := filepath.Join(repoDir, fmt.Sprintf("docs/f_%03d.md", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Maintain(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	eng := search.NewEngine(st)

	// 1. Disjoint multi-block AND + Phrase queries with 0 hits must NOT report Truncated=true.
	for _, explain := range []bool{false, true} {
		andZero, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:    "blockalphaonly blockomegaonly",
			Operator: "and",
			TopK:     10,
			Explain:  explain,
		})
		if err != nil {
			t.Fatalf("SearchCode AND 0-hit explain=%v: %v", explain, err)
		}
		if len(andZero.Hits) != 0 || andZero.Stats == nil || andZero.Stats.Truncated {
			t.Fatalf("SearchCode AND 0-hit explain=%v expected 0 hits & Truncated=false, got hits=%d stats=%+v",
				explain, len(andZero.Hits), andZero.Stats)
		}

		phZero, err := eng.PhraseSearch(ctx, search.PhraseOptions{
			Phrase:  "blockalphaonly blockomegaonly",
			TopK:    10,
			Explain: explain,
		})
		if err != nil {
			t.Fatalf("PhraseSearch 0-hit explain=%v: %v", explain, err)
		}
		if len(phZero.Hits) != 0 || phZero.Stats == nil || phZero.Stats.Truncated {
			t.Fatalf("PhraseSearch 0-hit explain=%v expected 0 hits & Truncated=false, got hits=%d stats=%+v",
				explain, len(phZero.Hits), phZero.Stats)
		}

		// 2. Single-hit AND + Phrase queries with TopK=10 must NOT report Truncated=true.
		andOne, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:    "exactsinglehit sharedcommonterm",
			Operator: "and",
			TopK:     10,
			Explain:  explain,
		})
		if err != nil {
			t.Fatalf("SearchCode AND 1-hit explain=%v: %v", explain, err)
		}
		if len(andOne.Hits) != 1 || andOne.Stats == nil || andOne.Stats.Truncated {
			t.Fatalf("SearchCode AND 1-hit explain=%v expected 1 hit & Truncated=false, got hits=%d stats=%+v",
				explain, len(andOne.Hits), andOne.Stats)
		}

		phOne, err := eng.PhraseSearch(ctx, search.PhraseOptions{
			Phrase:  "exactsinglehit phrasewitness",
			TopK:    10,
			Explain: explain,
		})
		if err != nil {
			t.Fatalf("PhraseSearch 1-hit explain=%v: %v", explain, err)
		}
		if len(phOne.Hits) != 1 || phOne.Stats == nil || phOne.Stats.Truncated {
			t.Fatalf("PhraseSearch 1-hit explain=%v expected 1 hit & Truncated=false, got hits=%d stats=%+v",
				explain, len(phOne.Hits), phOne.Stats)
		}

		// 3. Capped query (TopK=2 across 240 matching docs) MUST report Truncated=true.
		capped, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:   "sharedcommonterm",
			TopK:    2,
			Explain: explain,
		})
		if err != nil {
			t.Fatalf("SearchCode capped explain=%v: %v", explain, err)
		}
		if len(capped.Hits) != 2 || capped.Stats == nil || !capped.Stats.Truncated {
			t.Fatalf("SearchCode capped explain=%v expected 2 hits & Truncated=true, got hits=%d stats=%+v",
				explain, len(capped.Hits), capped.Stats)
		}
	}
}
