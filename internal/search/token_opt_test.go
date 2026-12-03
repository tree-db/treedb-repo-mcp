package search

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestSliceStitchedChunksToRangeDeduplicatesOverlap(t *testing.T) {
	var c0Lines, c1Lines []string
	for i := 1; i <= 30; i++ {
		c0Lines = append(c0Lines, fmt.Sprintf("line_%03d", i))
	}
	for i := 21; i <= 50; i++ {
		c1Lines = append(c1Lines, fmt.Sprintf("line_%03d", i))
	}
	chunks := []FileChunkView{
		{Path: "a.go", ChunkOrdinal: 0, ChunkCount: 2, StartLine: 1, EndLine: 30, Body: strings.Join(c0Lines, "\n")},
		{Path: "a.go", ChunkOrdinal: 1, ChunkCount: 2, StartLine: 21, EndLine: 50, Body: strings.Join(c1Lines, "\n")},
	}
	body, sl, el := sliceStitchedChunksToRange(chunks, 18, 33)
	if sl != 18 || el != 33 {
		t.Fatalf("expected lines 18..33, got %d..%d", sl, el)
	}
	lines := strings.Split(body, "\n")
	if len(lines) != 16 {
		t.Fatalf("expected 16 lines, got %d: %q", len(lines), body)
	}
	if lines[0] != "line_018" || lines[len(lines)-1] != "line_033" {
		t.Fatalf("unexpected boundary lines: first=%q last=%q", lines[0], lines[len(lines)-1])
	}
	if strings.Count(body, "line_025") != 1 {
		t.Fatalf("expected overlap line_025 once, got %d", strings.Count(body, "line_025"))
	}
}

func TestLocationsPassagePhraseAndQueryAliases(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	src := strings.Join([]string{
		"package demo",
		"",
		"func HelperTarget(x int) int {",
		"\t// exact phrase alpha_beta_marker inside HelperTarget",
		"\tif x > 0 && x < 10 {",
		"\t\treturn x + 1",
		"\t}",
		"\treturn 0",
		"}",
		"",
		"func CallerOne(v int) int {",
		"\treturn HelperTarget(v)",
		"}",
		"",
		"type ServiceRunner struct{}",
		"",
		"func (s *ServiceRunner) Execute(items []int) int {",
		"\tn := len(items) + len(items) + len(items) + len(items) + len(items)",
		"\tn += len(items) + len(items) + len(items) + len(items) + len(items)",
		"\tn += len(items) + len(items) + len(items) + len(items) + len(items)",
		"\tn += len(items) + len(items) + len(items) + len(items) + len(items)",
		"\tn += len(items) + len(items) + len(items) + len(items) + len(items)",
		"\treturn HelperTarget(n)",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(repoDir, "demo.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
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
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := NewEngine(st)

	// 1. SearchCode response_mode="locations"
	locRes, err := eng.SearchCode(ctx, CodeOptions{
		Query:        "alpha_beta_marker",
		ResponseMode: ResponseModeLocations,
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("SearchCode locations: %v", err)
	}
	if len(locRes.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(locRes.Hits))
	}
	h := locRes.Hits[0]
	if h.MatchLine == 0 || !strings.Contains(h.MatchExcerpt, "alpha_beta_marker") {
		t.Fatalf("expected match_line and match_excerpt in locations mode, got %+v", h)
	}
	if h.Snippet != "" || h.Passage != "" || h.Body != "" || h.ID != "" {
		t.Fatalf("expected verbose fields stripped in locations mode, got %+v", h)
	}

	// 2. PhraseSearch response_mode="locations" returns full source line + enclosing symbol
	pLoc, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrase:       "alpha_beta_marker",
		ResponseMode: ResponseModeLocations,
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("PhraseSearch locations: %v", err)
	}
	if len(pLoc.Hits) != 1 {
		t.Fatalf("expected 1 phrase hit, got %d", len(pLoc.Hits))
	}
	ph := pLoc.Hits[0]
	if ph.MatchLine != 4 || !strings.Contains(ph.MatchExcerpt, "exact phrase alpha_beta_marker") {
		t.Fatalf("expected full source line at line 4, got line=%d excerpt=%q", ph.MatchLine, ph.MatchExcerpt)
	}
	if ph.Symbol != "HelperTarget" {
		t.Fatalf("expected enclosing symbol HelperTarget, got %q", ph.Symbol)
	}

	// 3. PhraseSearch response_mode="passage" populates passage
	pPas, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrase:       "alpha_beta_marker",
		ResponseMode: ResponseModePassage,
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("PhraseSearch passage: %v", err)
	}
	if len(pPas.Hits) != 1 || pPas.Hits[0].Passage == "" || pPas.Hits[0].PassageStartLine == 0 {
		t.Fatalf("expected populated passage in phrase passage mode, got %+v", pPas.Hits)
	}

	// 4. SearchSymbols Query alias & CodeGraph Name/Query aliases
	symRes, err := eng.SearchSymbols(ctx, SymbolOptions{Query: "HelperTarget", DefsOnly: true})
	if err != nil || len(symRes.Hits) != 1 || symRes.Hits[0].Name != "HelperTarget" {
		t.Fatalf("expected SearchSymbols Query alias to find HelperTarget, got hits=%+v err=%v", symRes.Hits, err)
	}
	cgRes, err := eng.CodeGraph(ctx, CodeGraphOptions{Query: "HelperTarget", Mode: "callers"})
	if err != nil || len(cgRes.Callers) < 1 || cgRes.Callers[0].CallerName != "CallerOne" {
		t.Fatalf("expected CodeGraph Query alias to find CallerOne, got callers=%+v err=%v", cgRes.Callers, err)
	}

	// 5. File-Symbol Outline mode: find_symbol(paths=["demo.go"]) without name/query
	outRes, err := eng.SearchSymbols(ctx, SymbolOptions{Paths: []string{"demo.go"}})
	if err != nil || len(outRes.Hits) < 2 {
		t.Fatalf("expected outline symbols for demo.go, got hits=%+v err=%v", outRes.Hits, err)
	}

	// 6. CodeGraph call_tree mode with batch symbols resolves downstream TargetPath and TargetDefSymbol
	treeRes, err := eng.CodeGraph(ctx, CodeGraphOptions{Symbols: []string{"CallerOne"}, Mode: "call_tree"})
	if err != nil || len(treeRes.CallTree) == 0 {
		t.Fatalf("expected non-empty CallTree for CallerOne, got %+v err=%v", treeRes, err)
	}
	if treeRes.CallTree[0].To != "HelperTarget" || treeRes.CallTree[0].TargetPath != "demo.go" {
		t.Fatalf("expected CallTree hop to HelperTarget in demo.go, got %+v", treeRes.CallTree[0])
	}

	// 7. CodeGraph call_tree expands struct root (ServiceRunner -> ServiceRunner.Execute -> HelperTarget) despite 25 len() calls.
	structTree, err := eng.CodeGraph(ctx, CodeGraphOptions{Symbols: []string{"ServiceRunner"}, Mode: "call_tree"})
	if err != nil || len(structTree.CallTree) == 0 {
		t.Fatalf("expected non-empty CallTree for struct root ServiceRunner, got %+v err=%v", structTree, err)
	}
	foundHelper := false
	for _, st := range structTree.CallTree {
		if st.From == "ServiceRunner.Execute" && st.To == "HelperTarget" && st.TargetPath == "demo.go" {
			foundHelper = true
			break
		}
	}
	if !foundHelper {
		t.Fatalf("expected ServiceRunner.Execute -> HelperTarget in CallTree, got %+v", structTree.CallTree)
	}

	// 8. Zero-query file listing handles root-directory filters top_dir="." and top_dir="(root)".
	for _, td := range []string{".", "(root)"} {
		rootFiles, err := eng.SearchCode(ctx, CodeOptions{TopDir: td})
		if err != nil {
			t.Fatalf("SearchCode zero-query TopDir=%q: %v", td, err)
		}
		if rootFiles.Mode != "files" || len(rootFiles.Hits) == 0 || rootFiles.Hits[0].Path != "demo.go" {
			t.Fatalf("expected root file demo.go for TopDir=%q, got %+v", td, rootFiles.Hits)
		}
	}

	// 9. exclude_tests=true excludes test definitions even for single-identifier queries and explain=true.
	testFilePath := filepath.Join(repoDir, "demo_test.go")
	if err := os.WriteFile(testFilePath, []byte("package demo\n\nfunc TestOnlyHelperSymbol() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, explain := range []bool{false, true} {
		exRes, err := eng.SearchCode(ctx, CodeOptions{Query: "TestOnlyHelperSymbol", ExcludeTests: true, Explain: explain})
		if err != nil {
			t.Fatalf("SearchCode ExcludeTests explain=%v: %v", explain, err)
		}
		if len(exRes.Hits) != 0 {
			t.Fatalf("expected 0 hits for test-only symbol with exclude_tests=true (explain=%v), got %+v", explain, exRes.Hits)
		}
	}

	// 10. Batch phrase_search on gh_comments preserves distinct GitHub document/parent identities in locations mode.
	for _, cdoc := range []struct {
		id  string
		doc map[string]any
	}{
		{
			id: "comment:issue:101:IC_1#0",
			doc: map[string]any{
				"source":        "comment",
				"parent_number": 101,
				"body":          "alpha regression needle first comment",
				"meta": map[string]any{
					"parent_number": 101,
					"author":        "alice",
					"url":           "https://github.com/o/r/issues/101#issuecomment-1",
				},
			},
		},
		{
			id: "comment:issue:101:IC_2#0",
			doc: map[string]any{
				"source":        "comment",
				"parent_number": 101,
				"body":          "beta regression needle second comment",
				"meta": map[string]any{
					"parent_number": 101,
					"author":        "bob",
					"url":           "https://github.com/o/r/issues/101#issuecomment-2",
				},
			},
		},
		{
			id: "comment:issue:102:IC_3#0",
			doc: map[string]any{
				"source":        "comment",
				"parent_number": 102,
				"body":          "alpha regression needle on another issue",
				"meta": map[string]any{
					"parent_number": 102,
					"author":        "carol",
					"url":           "https://github.com/o/r/issues/102#issuecomment-3",
				},
			},
		},
	} {
		raw, err := json.Marshal(cdoc.doc)
		if err != nil {
			t.Fatalf("marshal gh_comment %s: %v", cdoc.id, err)
		}
		if _, err := doccodec.InsertJSON(st.GHComments, []byte(cdoc.id), raw); err != nil {
			t.Fatalf("insert gh_comment %s: %v", cdoc.id, err)
		}
	}
	ghBatchOnePerIssue, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrases:      []string{"alpha regression needle", "beta regression needle"},
		Collection:   "gh_comments",
		ResponseMode: ResponseModeLocations,
		MaxPerParent: 1,
	})
	if err != nil {
		t.Fatalf("PhraseSearch gh_comments batch (max_per_parent=1): %v", err)
	}
	if len(ghBatchOnePerIssue.Hits) != 2 {
		t.Fatalf("expected 2 distinct issues (101, 102) in gh_comments batch with max_per_parent=1, got %d: %+v", len(ghBatchOnePerIssue.Hits), ghBatchOnePerIssue.Hits)
	}
	ghBatchAll, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrases:      []string{"alpha regression needle", "beta regression needle"},
		Collection:   "gh_comments",
		ResponseMode: ResponseModeLocations,
		MaxPerParent: 5,
	})
	if err != nil {
		t.Fatalf("PhraseSearch gh_comments batch (max_per_parent=5): %v", err)
	}
	if len(ghBatchAll.Hits) != 3 {
		t.Fatalf("expected 3 distinct gh_comments in batch with max_per_parent=5, got %d: %+v", len(ghBatchAll.Hits), ghBatchAll.Hits)
	}

	// 11. Regression tests for path_prefix in code_graph, Go exported List() builtin preservation,
	//     locations match-anchor line/excerpt, and path_glob applied before content dedup.
	if err := os.MkdirAll(filepath.Join(repoDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	subSrc := `package sub

func List() int {
	return 7
}

func SubEntry() int {
	a := 1
	b := 2
	c := 3
	return List() + a + b + c + uniqueDeepLineAnchorToken
}

const uniqueDeepLineAnchorToken = 99
`
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "svc.go"), []byte(subSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	dupSrc := "package dup\n\nfunc SharedIdenticalDupBody() string { return \"identical_glob_dedup_needle\" }\n"
	if err := os.WriteFile(filepath.Join(repoDir, "docs", "dup.go"), []byte(dupSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "dup.go"), []byte(dupSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// 11a. code_graph with directory path_prefix="sub/" finds SubEntry -> List() (Go exported List not dropped as builtin).
	subGraph, err := eng.CodeGraph(ctx, CodeGraphOptions{
		Symbols:    []string{"SubEntry"},
		Mode:       "call_tree",
		PathPrefix: "sub/",
	})
	if err != nil {
		t.Fatalf("CodeGraph path_prefix=sub/: %v", err)
	}
	if len(subGraph.Definitions) == 0 || subGraph.Definitions[0].Path != "sub/svc.go" {
		t.Fatalf("expected SubEntry definition in sub/svc.go with path_prefix=sub/, got %+v", subGraph.Definitions)
	}
	foundList := false
	for _, ct := range subGraph.CallTree {
		if ct.To == "List" && ct.TargetPath == "sub/svc.go" {
			foundList = true
			break
		}
	}
	if !foundList {
		t.Fatalf("expected SubEntry -> List in sub/svc.go (Go exported List must not be dropped as builtin), got %+v", subGraph.CallTree)
	}

	// 11b. locations mode reports the actual match line (line 11) and preserves uniqueDeepLineAnchorToken in match_excerpt.
	locAnchor, err := eng.SearchCode(ctx, CodeOptions{
		Query:        "uniqueDeepLineAnchorToken",
		PathPrefix:   "sub/",
		ResponseMode: ResponseModeLocations,
	})
	if err != nil || len(locAnchor.Hits) == 0 {
		t.Fatalf("SearchCode locations anchor: hits=%+v err=%v", locAnchor.Hits, err)
	}
	if !strings.Contains(locAnchor.Hits[0].MatchExcerpt, "uniqueDeepLineAnchorToken") || locAnchor.Hits[0].MatchLine < 11 {
		t.Fatalf("expected locations match_excerpt to contain uniqueDeepLineAnchorToken at line >=11, got line=%d excerpt=%q", locAnchor.Hits[0].MatchLine, locAnchor.Hits[0].MatchExcerpt)
	}

	// 11c. path_glob="sub/*" survives content deduplication even when docs/dup.go has identical content.
	globDedup, err := eng.SearchCode(ctx, CodeOptions{
		Query:    "identical_glob_dedup_needle",
		PathGlob: "sub/*",
	})
	if err != nil {
		t.Fatalf("SearchCode path_glob dedup: %v", err)
	}
	if len(globDedup.Hits) != 1 || globDedup.Hits[0].Path != "sub/dup.go" {
		t.Fatalf("expected sub/dup.go to survive dedup under path_glob=sub/*, got %+v", globDedup.Hits)
	}

	// 12. Cross-file type-root method expansion & long-line match-anchor excerpt preservation.
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "types.go"), []byte("package sub\n\ntype CrossFileService struct{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	longLine := "package sub\n\nfunc (CrossFileService) CrossFileMethod() int { return List() }\n// " + strings.Repeat("padding ", 30) + "veryLateLineAnchorToken tail\n"
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "methods.go"), []byte(longLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	cfGraph, err := eng.CodeGraph(ctx, CodeGraphOptions{
		Symbols: []string{"CrossFileService"},
		Mode:    "call_tree",
	})
	if err != nil {
		t.Fatalf("CodeGraph CrossFileService: %v", err)
	}
	foundCrossFile := false
	for _, ct := range cfGraph.CallTree {
		if ct.From == "CrossFileService.CrossFileMethod" && ct.Path == "sub/methods.go" && ct.To == "List" {
			foundCrossFile = true
			break
		}
	}
	if !foundCrossFile {
		t.Fatalf("expected CrossFileService.CrossFileMethod (sub/methods.go) -> List, got %+v", cfGraph.CallTree)
	}
	lateCode, err := eng.SearchCode(ctx, CodeOptions{Query: "veryLateLineAnchorToken", ResponseMode: ResponseModeLocations})
	if err != nil || len(lateCode.Hits) == 0 || !strings.Contains(lateCode.Hits[0].MatchExcerpt, "veryLateLineAnchorToken") {
		t.Fatalf("expected long-line SearchCode locations excerpt to retain veryLateLineAnchorToken, got %+v err=%v", lateCode.Hits, err)
	}
	latePhrase, err := eng.PhraseSearch(ctx, PhraseOptions{Phrase: "veryLateLineAnchorToken", ResponseMode: ResponseModeLocations})
	if err != nil || len(latePhrase.Hits) == 0 || !strings.Contains(latePhrase.Hits[0].MatchExcerpt, "veryLateLineAnchorToken") {
		t.Fatalf("expected long-line PhraseSearch locations excerpt to retain veryLateLineAnchorToken, got %+v err=%v", latePhrase.Hits, err)
	}
}
