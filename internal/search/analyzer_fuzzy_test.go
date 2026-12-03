package search_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestAnalyzerCodeStemmingFuzzyAndCompoundIdentifierOperator(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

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

	writeFile("pkg/bell.go", "package pkg\n\nfunc ComputeBellCHSH() int { return 2 }\n")
	writeFile("pkg/compute_only.go", "package pkg\n\nfunc ComputeMetric() int { return 1 }\n")
	writeFile("docs/colors.md", "# Palette\n\nBritish colour rendering and ablating surfaces in experiments.\n")
	writeFile("docs/american.md", "# Palette\n\nAmerican color profile notes.\n")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	// Seed one GitHub issue so SearchGitHub and SearchUnified fuzzy paths are covered.
	ghDoc, err := json.Marshal(map[string]any{
		"title":         "Colour calibration notes",
		"body":          "Evaluating British colour and ablating surface fidelity.",
		"chunk_parent":  "issue:1",
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"kind":        "issue",
			"number":      1,
			"state":       "open",
			"author":      "alice",
			"is_bot":      false,
			"chunk_count": 1,
		},
	})
	if err != nil {
		t.Fatalf("marshal gh item: %v", err)
	}
	if _, err := doccodec.InsertBatchJSON(st.GHItems, [][]byte{[]byte("issue:1#0")}, [][]byte{ghDoc}); err != nil {
		t.Fatalf("insert gh item: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Single compound camelCase identifier defaults to AND (does not match compute_only.go).
	resp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "ComputeBellCHSH",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchCode ComputeBellCHSH: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Path != "pkg/bell.go" {
		t.Fatalf("expected only pkg/bell.go for ComputeBellCHSH default AND, got %+v", resp.Hits)
	}

	// Explicit operator="or" overrides the compound-identifier AND default.
	orResp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query:    "ComputeBellCHSH",
		Operator: "or",
		TopK:     10,
	})
	if err != nil {
		t.Fatalf("SearchCode ComputeBellCHSH OR: %v", err)
	}
	if len(orResp.Hits) < 2 {
		t.Fatalf("expected >=2 hits when operator=or overrides compound AND, got %+v", orResp.Hits)
	}

	// Duplicate-stem compound token ("colouro_colouro" -> 1 distinct term) must stay OR
	// so fuzzy=auto still recovers the typo instead of triggering AND+1-term fuzzy skip.
	dupResp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "colouro_colouro",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchCode duplicate-stem colouro_colouro: %v", err)
	}
	if len(dupResp.Hits) == 0 {
		t.Fatalf("expected duplicate-stem query colouro_colouro to keep OR and recover via fuzzy=auto")
	}

	// 2. Porter2 English stemming matches "ablation" -> "ablating" ("ablat").
	stemResp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "ablation",
		Fuzzy: "off",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchCode ablation: %v", err)
	}
	if len(stemResp.Hits) != 1 || stemResp.Hits[0].Path != "docs/colors.md" {
		t.Fatalf("expected stemmed hit docs/colors.md for ablation, got %+v", stemResp.Hits)
	}

	// 3. Fuzzy modes on SearchCode, SearchGitHub, and SearchUnified.
	typoDefault, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "colouro",
		TopK:  10,
	})
	if err != nil || len(typoDefault.Hits) == 0 {
		t.Fatalf("expected default fuzzy=auto on SearchCode to recover typo colouro: err=%v hits=%+v", err, typoDefault.Hits)
	}
	typoOff, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "colouro",
		Fuzzy: "off",
		TopK:  10,
	})
	if err != nil || len(typoOff.Hits) != 0 {
		t.Fatalf("expected fuzzy=off on SearchCode to return 0 hits for OOV typo colouro: err=%v hits=%+v", err, typoOff.Hits)
	}
	variantResp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "color",
		Fuzzy: "variants",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchCode fuzzy variants: %v", err)
	}
	var foundUK, foundUS bool
	for _, h := range variantResp.Hits {
		if h.Path == "docs/colors.md" {
			foundUK = true
		}
		if h.Path == "docs/american.md" {
			foundUS = true
		}
	}
	if !foundUK || !foundUS {
		t.Fatalf("expected fuzzy=variants for 'color' to match both docs/colors.md and docs/american.md, got %+v", variantResp.Hits)
	}

	ghAuto, err := eng.SearchGitHub(context.Background(), search.GitHubOptions{
		Query: "colouro",
		TopK:  10,
	})
	if err != nil || len(ghAuto.Hits) != 1 {
		t.Fatalf("expected SearchGitHub default fuzzy=auto to recover typo colouro: err=%v hits=%+v", err, ghAuto.Hits)
	}
	ghOff, err := eng.SearchGitHub(context.Background(), search.GitHubOptions{
		Query: "colouro",
		Fuzzy: "off",
		TopK:  10,
	})
	if err != nil || len(ghOff.Hits) != 0 {
		t.Fatalf("expected SearchGitHub fuzzy=off to return 0 hits for colouro: err=%v hits=%+v", err, ghOff.Hits)
	}

	uniAuto, err := eng.SearchUnified(context.Background(), search.UnifiedOptions{
		Query: "colouro",
		TopK:  10,
	})
	if err != nil || len(uniAuto.Hits) < 2 {
		t.Fatalf("expected SearchUnified default fuzzy=auto to match repo + github: err=%v hits=%+v", err, uniAuto.Hits)
	}
	uniOff, err := eng.SearchUnified(context.Background(), search.UnifiedOptions{
		Query: "colouro",
		Fuzzy: "off",
		TopK:  10,
	})
	if err != nil || len(uniOff.Hits) != 0 {
		t.Fatalf("expected SearchUnified fuzzy=off to return 0 hits for colouro: err=%v hits=%+v", err, uniOff.Hits)
	}

	// 4. Invalid fuzzy mode fails closed across all entrypoints.
	if _, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "color", Fuzzy: "bogus"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "fuzzy") {
		t.Fatalf("expected invalid fuzzy error on SearchCode, got %v", err)
	}
	if _, err := eng.SearchGitHub(context.Background(), search.GitHubOptions{Query: "color", Fuzzy: "bogus"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "fuzzy") {
		t.Fatalf("expected invalid fuzzy error on SearchGitHub, got %v", err)
	}
	if _, err := eng.SearchUnified(context.Background(), search.UnifiedOptions{Query: "color", Fuzzy: "bogus"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "fuzzy") {
		t.Fatalf("expected invalid fuzzy error on SearchUnified, got %v", err)
	}
}

func TestLegacyTextAnalyzerSimpleStoreReopenParity(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a legacy TextAnalyzerSimple (unstemmed) store directly via TreeDB collections.
	legacyOpts := treedb.OptionsFor(treedb.ProfileNoWALFast, dbDir)
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(legacyOpts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	legacyAnalyzerOpts := &collections.TextAnalyzerOptions{StopWords: store.ConservativeStopWords}
	createLegacy := func(meta *collections.CollectionMeta) *collections.Collection {
		t.Helper()
		if _, err := mgr.CreateCollection(meta); err != nil {
			t.Fatalf("create %s: %v", meta.Name, err)
		}
		col, err := mgr.OpenCollection(meta.Name)
		if err != nil {
			t.Fatalf("open %s: %v", meta.Name, err)
		}
		return col
	}
	repoCol := createLegacy(&collections.CollectionMeta{
		Name: store.ColRepoChunks,
		Options: collections.CollectionOptions{
			DocumentFormat: collections.DocumentFormatJSON,
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: legacyAnalyzerOpts,
			StorePositions:  true,
			Fields: []collections.TextIndexField{
				{Field: "title", Weight: 3.0},
				{Field: "heading", Weight: 2.5},
				{Field: "path", Weight: 2.0},
				{Field: "body", Weight: 1.0},
			},
		}},
	})
	_ = createLegacy(&collections.CollectionMeta{Name: store.ColRepoFilesMeta, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON}})
	_ = createLegacy(&collections.CollectionMeta{
		Name:    store.ColGHItems,
		Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: legacyAnalyzerOpts,
			StorePositions:  true,
			Fields:          []collections.TextIndexField{{Field: "title", Weight: 3.5}, {Field: "body", Weight: 1.0}},
		}},
	})
	_ = createLegacy(&collections.CollectionMeta{
		Name:    store.ColGHComments,
		Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: legacyAnalyzerOpts,
			StorePositions:  true,
			Fields:          []collections.TextIndexField{{Field: "body", Weight: 1.0}},
		}},
	})
	_ = createLegacy(&collections.CollectionMeta{Name: store.ColSyncState, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON}})

	doc, err := json.Marshal(map[string]any{
		"path":          "docs/legacy.md",
		"title":         "Legacy",
		"heading":       "Legacy",
		"body":          "Mixed FooBar baz and alpha my_long_var beta.",
		"chunk_parent":  "docs/legacy.md",
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"top_dir":     "docs",
			"ext":         "md",
			"lang":        "markdown",
			"start_line":  1,
			"end_line":    1,
			"chunk_count": 1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repoCol.InsertBatch([][]byte{[]byte("docs/legacy.md#0")}, [][]byte{doc}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}

	// Reopen via store.Open and verify PhraseSearch + SearchCode snippet honor the persisted TextAnalyzerSimple!
	st, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen legacy store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := search.NewEngine(st)

	p1, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "foobar baz",
		Collection: "repo",
		BodyOnly:   true,
		TopK:       5,
	})
	if err != nil || len(p1.Hits) != 1 || p1.Hits[0].MatchExcerpt != "FooBar baz" {
		t.Fatalf("legacy simple phrase parity failed: err=%v hits=%+v", err, p1.Hits)
	}
	p2, err := eng.PhraseSearch(context.Background(), search.PhraseOptions{
		Phrase:     "alpha beta",
		Slop:       1,
		Collection: "repo",
		BodyOnly:   true,
		TopK:       5,
	})
	if err != nil || len(p2.Hits) != 1 || p2.Hits[0].MatchExcerpt != "alpha my_long_var beta" {
		t.Fatalf("legacy simple snake_case slop=1 parity failed: err=%v hits=%+v", err, p2.Hits)
	}
	s1, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "foobar",
		TopK:  5,
	})
	if err != nil || len(s1.Hits) != 1 || !strings.Contains(s1.Hits[0].Snippet, "**FooBar**") {
		t.Fatalf("legacy simple snippet highlighting failed: err=%v hits=%+v", err, s1.Hits)
	}
}
