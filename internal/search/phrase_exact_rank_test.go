package search

import (
	"context"
	"encoding/json"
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

func openPhraseTestEngine(t *testing.T, repoDir string) *Engine {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	return NewEngine(st)
}

func TestPhraseSearchExactLiteralRanksFirstAndFixesMatchLine_527(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	// Create 6 loose identifier files with repeated terms so they get higher BM25
	// than the exact literal files.
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("src/loose_%d.ts", i)
		full := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(
			"export const widgets_map_%d = WidgetMapPoint;\n"+
				"export const widget_map_points_%d = widgets_map_%d;\n"+
				"// .widgets-map-popup widgets map widgets map\n",
			i, i, i,
		)
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// File 1 with exact literal: enclosing function signature on line 1 has loose
	// identifier getWidgetMapPoints, while exact literal widgets/map is on line 13.
	exact1Lines := []string{
		"export function getWidgetMapPoints(qs: string) {",
		"  const a = 1;",
		"  const b = 2;",
		"  const c = 3;",
		"  const d = 4;",
		"  const e = 5;",
		"  const f = 6;",
		"  const g = 7;",
		"  const h = 8;",
		"  const i = 9;",
		"  const j = 10;",
		"  const k = 11;",
		"  return fetch(`widgets/map${qs}`);",
		"}",
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src/z_exact_fetch.ts"), []byte(strings.Join(exact1Lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src/z_exact_route.ts"), []byte("export const route = \"/api/widgets/map\";\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := openPhraseTestEngine(t, repoDir)

	// TopK=4 is smaller than the 6 loose identifier files: exact literals MUST still rank first.
	resp, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrase:       "widgets/map",
		TopK:         4,
		ResponseMode: ResponseModeLocations,
	})
	if err != nil {
		t.Fatalf("PhraseSearch failed: %v", err)
	}
	if len(resp.Hits) < 2 {
		t.Fatalf("expected at least 2 hits, got %d", len(resp.Hits))
	}
	topPaths := map[string]bool{resp.Hits[0].Path: true, resp.Hits[1].Path: true}
	if !topPaths["src/z_exact_fetch.ts"] || !topPaths["src/z_exact_route.ts"] {
		t.Fatalf("expected exact literal files at ranks 1-2, got %q and %q", resp.Hits[0].Path, resp.Hits[1].Path)
	}
	for _, h := range resp.Hits[:2] {
		if !h.ExactLiteralMatch() {
			t.Fatalf("expected ExactLiteralMatch()=true for %s", h.Path)
		}
		if h.Path == "src/z_exact_fetch.ts" && h.MatchLine != 13 {
			t.Fatalf("expected match_line=13 for exact literal in %s, got %d (excerpt=%q)", h.Path, h.MatchLine, h.MatchExcerpt)
		}
	}
	if resp.Stats == nil || resp.Stats.UniqueParents != len(resp.Hits) {
		t.Fatalf("expected Stats.UniqueParents=%d, got %+v", len(resp.Hits), resp.Stats)
	}
}

func TestPhraseSearchMultiMatchCountAndLines_580(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	multiFile := strings.Join([]string{
		"func fetchWidget(id int) int {",
		"    return id",
		"}",
		"var a = fetchWidget(1)",
		"var x = 0",
		"var y = 0",
		"var b = fetchWidget(2)",
		"var z = 0",
		"var w = 0",
		"var c = fetchWidget(3)",
	}, "\n") + "\n"
	singleFile := "var onlyOnce = fetchWidget(99)\n"

	var manyLines []string
	for i := 1; i <= 12; i++ {
		manyLines = append(manyLines, fmt.Sprintf("var m%d = manyMatchTarget(%d)", i, i))
	}

	if err := os.WriteFile(filepath.Join(repoDir, "multi.go"), []byte("package p\n"+multiFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "single.go"), []byte("package p\n"+singleFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "many.go"), []byte("package p\n"+strings.Join(manyLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := openPhraseTestEngine(t, repoDir)

	for _, exact := range []bool{true, false} {
		resp, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrase:       "fetchWidget",
			ExactLiteral: exact,
			TopK:         10,
			ResponseMode: ResponseModeLocations,
		})
		if err != nil {
			t.Fatalf("PhraseSearch(exact=%v) failed: %v", exact, err)
		}
		byPath := make(map[string]Hit, len(resp.Hits))
		for _, h := range resp.Hits {
			byPath[h.Path] = h
		}
		mh, ok := byPath["multi.go"]
		if !ok {
			t.Fatalf("exact=%v: missing multi.go hit", exact)
		}
		if mh.MatchCount != 4 {
			t.Fatalf("exact=%v: expected multi.go MatchCount=4, got %d", exact, mh.MatchCount)
		}
		wantLines := []int{2, 5, 8, 11}
		if len(mh.MatchLines) != len(wantLines) {
			t.Fatalf("exact=%v: expected MatchLines=%v, got %v", exact, wantLines, mh.MatchLines)
		}
		for i := range wantLines {
			if mh.MatchLines[i] != wantLines[i] {
				t.Fatalf("exact=%v: expected MatchLines=%v, got %v", exact, wantLines, mh.MatchLines)
			}
		}

		sh, ok := byPath["single.go"]
		if !ok {
			t.Fatalf("exact=%v: missing single.go hit", exact)
		}
		if sh.MatchCount != 0 || len(sh.MatchLines) != 0 {
			t.Fatalf("exact=%v: expected single-match hit to omit MatchCount/MatchLines, got count=%d lines=%v", exact, sh.MatchCount, sh.MatchLines)
		}
	}

	// Verify MatchLines cap (8) when a chunk has 12 matching lines.
	manyResp, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrase:       "manyMatchTarget",
		ExactLiteral: true,
		TopK:         5,
		ResponseMode: ResponseModeLocations,
	})
	if err != nil {
		t.Fatalf("manyMatchTarget PhraseSearch failed: %v", err)
	}
	if len(manyResp.Hits) != 1 {
		t.Fatalf("expected 1 hit for many.go, got %d", len(manyResp.Hits))
	}
	if manyResp.Hits[0].MatchCount != 12 {
		t.Fatalf("expected MatchCount=12, got %d", manyResp.Hits[0].MatchCount)
	}
	if len(manyResp.Hits[0].MatchLines) != maxPhraseMatchLines {
		t.Fatalf("expected MatchLines capped at %d, got %d (%v)", maxPhraseMatchLines, len(manyResp.Hits[0].MatchLines), manyResp.Hits[0].MatchLines)
	}
}

func makeMultiChunkPadding(prefix string, funcs int) string {
	var sb strings.Builder
	for i := 0; i < funcs; i++ {
		fmt.Fprintf(&sb, "func %sPad%03d(v int) int {\n\t// padding line to separate chunks cleanly beyond overlap %s_%03d\n\treturn v + %d\n}\n\n", prefix, i, prefix, i, i)
	}
	return sb.String()
}

func TestPhraseSearchMoreChunksInFile_930(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	// 1. long.go: 3 distinct chunks matching WIDGET_CLOSED (chunk 1 also has 2 lines).
	longBody := "package p\n\n" +
		"const firstState = \"WIDGET_CLOSED\"\n\n" +
		makeMultiChunkPadding("longA", 35) +
		"const midStateA = \"WIDGET_CLOSED\"\n" +
		"const midStateB = \"WIDGET_CLOSED\"\n\n" +
		makeMultiChunkPadding("longB", 35) +
		"const lastState = \"WIDGET_CLOSED\"\n" +
		"const batchAnchor = \"WIDGET_BATCH_OTHER\"\n"

	// 2. two_chunks.go: 2 distinct chunks matching WIDGET_CLOSED.
	twoBody := "package p\n\n" +
		"const twoFirst = \"WIDGET_CLOSED\"\n\n" +
		makeMultiChunkPadding("twoA", 35) +
		"const twoSecond = \"WIDGET_CLOSED\"\n"

	// 3. exact_plus_loose.go: chunk 0 has exact literal "WIDGET_CLOSED",
	// chunk 1 only has tokenized match "widget closed" (space, no underscore).
	exactPlusLooseBody := "package p\n\n" +
		"const exactOnly = \"WIDGET_CLOSED\"\n\n" +
		makeMultiChunkPadding("looseA", 35) +
		"// comment mentions widget closed without underscore\n"

	// 4. single_chunk.go: 1 chunk with 3 lines matching WIDGET_CLOSED.
	singleBody := "package p\n\n" +
		"const s1 = \"WIDGET_CLOSED\"\n" +
		"const s2 = \"WIDGET_CLOSED\"\n" +
		"const s3 = \"WIDGET_CLOSED\"\n"

	for name, body := range map[string]string{
		"long.go":             longBody,
		"two_chunks.go":       twoBody,
		"exact_plus_loose.go": exactPlusLooseBody,
		"single_chunk.go":     singleBody,
	} {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	eng := openPhraseTestEngine(t, repoDir)

	// Confirm fixture chunk counts so the test genuinely exercises multi-chunk files.
	longCtx, err := eng.GetFileContext("long.go", -1, 0, 0)
	if err != nil || len(longCtx) < 3 {
		t.Fatalf("expected long.go to split into >=3 chunks, got %d (err=%v)", len(longCtx), err)
	}
	twoCtx, err := eng.GetFileContext("two_chunks.go", -1, 0, 0)
	if err != nil || len(twoCtx) < 2 {
		t.Fatalf("expected two_chunks.go to split into >=2 chunks, got %d (err=%v)", len(twoCtx), err)
	}
	singleCtx, err := eng.GetFileContext("single_chunk.go", -1, 0, 0)
	if err != nil || len(singleCtx) != 1 {
		t.Fatalf("expected single_chunk.go to have 1 chunk, got %d (err=%v)", len(singleCtx), err)
	}

	// Test both exact_literal=true (needsPostFilter=true) and exact_literal=false (needsPostFilter=false)
	// across all 4 response modes, plus explain=true (SearchText fast path).
	modes := []string{ResponseModeLocations, ResponseModeCompact, ResponseModePassage, ResponseModeChunk}
	for _, exact := range []bool{true, false} {
		for _, mode := range modes {
			resp, err := eng.PhraseSearch(ctx, PhraseOptions{
				Phrase:       "WIDGET_CLOSED",
				ExactLiteral: exact,
				MaxPerParent: 1,
				TopK:         20,
				ResponseMode: mode,
			})
			if err != nil {
				t.Fatalf("PhraseSearch(exact=%v, mode=%s) failed: %v", exact, mode, err)
			}
			byPath := make(map[string][]Hit, len(resp.Hits))
			for _, h := range resp.Hits {
				byPath[h.Path] = append(byPath[h.Path], h)
			}
			if len(byPath["long.go"]) != 1 || byPath["long.go"][0].MoreChunksInFile != 2 {
				t.Fatalf("exact=%v mode=%s: long.go expected 1 hit with MoreChunksInFile=2, got %+v", exact, mode, byPath["long.go"])
			}
			if len(byPath["two_chunks.go"]) != 1 || byPath["two_chunks.go"][0].MoreChunksInFile != 1 {
				t.Fatalf("exact=%v mode=%s: two_chunks.go expected 1 hit with MoreChunksInFile=1, got %+v", exact, mode, byPath["two_chunks.go"])
			}
			wantLooseMore := 1
			if exact {
				wantLooseMore = 0
			}
			if len(byPath["exact_plus_loose.go"]) != 1 || byPath["exact_plus_loose.go"][0].MoreChunksInFile != wantLooseMore {
				t.Fatalf("exact=%v mode=%s: exact_plus_loose.go expected 1 hit with MoreChunksInFile=%d, got %+v", exact, mode, wantLooseMore, byPath["exact_plus_loose.go"])
			}
			if len(byPath["single_chunk.go"]) != 1 || byPath["single_chunk.go"][0].MoreChunksInFile != 0 || byPath["single_chunk.go"][0].MatchCount != 3 {
				t.Fatalf("exact=%v mode=%s: single_chunk.go expected 1 hit with MatchCount=3 and MoreChunksInFile=0, got %+v", exact, mode, byPath["single_chunk.go"])
			}
			// Verify JSON omitempty when MoreChunksInFile == 0 and presence when > 0.
			singleJSON, err := json.Marshal(byPath["single_chunk.go"][0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(singleJSON), "more_chunks_in_file") {
				t.Fatalf("exact=%v mode=%s: expected single_chunk.go JSON to omit more_chunks_in_file, got %s", exact, mode, singleJSON)
			}
			twoJSON, err := json.Marshal(byPath["two_chunks.go"][0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(twoJSON), `"more_chunks_in_file":1`) {
				t.Fatalf("exact=%v mode=%s: expected two_chunks.go JSON to include more_chunks_in_file:1, got %s", exact, mode, twoJSON)
			}
		}

		// MaxPerParent=2 -> long.go returns 2 hits each with MoreChunksInFile=1;
		// two_chunks.go returns 2 hits each with MoreChunksInFile=0.
		resp2, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrase:       "WIDGET_CLOSED",
			ExactLiteral: exact,
			MaxPerParent: 2,
			TopK:         20,
			ResponseMode: ResponseModeLocations,
		})
		if err != nil {
			t.Fatalf("PhraseSearch(exact=%v, maxPerParent=2) failed: %v", exact, err)
		}
		byPath2 := make(map[string][]Hit)
		for _, h := range resp2.Hits {
			byPath2[h.Path] = append(byPath2[h.Path], h)
		}
		if len(byPath2["long.go"]) != 2 {
			t.Fatalf("exact=%v maxPerParent=2: expected 2 hits for long.go, got %d", exact, len(byPath2["long.go"]))
		}
		for _, h := range byPath2["long.go"] {
			if h.MoreChunksInFile != 1 {
				t.Fatalf("exact=%v maxPerParent=2: expected each long.go hit to report MoreChunksInFile=1, got %+v", exact, h)
			}
		}
		if len(byPath2["two_chunks.go"]) != 2 {
			t.Fatalf("exact=%v maxPerParent=2: expected 2 hits for two_chunks.go, got %d", exact, len(byPath2["two_chunks.go"]))
		}
		for _, h := range byPath2["two_chunks.go"] {
			if h.MoreChunksInFile != 0 {
				t.Fatalf("exact=%v maxPerParent=2: expected two_chunks.go hit to omit MoreChunksInFile, got %+v", exact, h)
			}
		}

		// MaxPerParent=5 -> all matching chunks returned, MoreChunksInFile omitted (0) everywhere.
		resp5, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrase:       "WIDGET_CLOSED",
			ExactLiteral: exact,
			MaxPerParent: 5,
			TopK:         20,
			ResponseMode: ResponseModeLocations,
		})
		if err != nil {
			t.Fatalf("PhraseSearch(exact=%v, maxPerParent=5) failed: %v", exact, err)
		}
		longCount := 0
		twoCount := 0
		for _, h := range resp5.Hits {
			if h.MoreChunksInFile != 0 {
				t.Fatalf("exact=%v maxPerParent=5: expected MoreChunksInFile=0 for %s, got %d", exact, h.Path, h.MoreChunksInFile)
			}
			switch h.Path {
			case "long.go":
				longCount++
			case "two_chunks.go":
				twoCount++
			}
		}
		if longCount != 3 || twoCount != 2 {
			t.Fatalf("exact=%v maxPerParent=5: expected 3 hits for long.go and 2 for two_chunks.go, got %d and %d", exact, longCount, twoCount)
		}

		// Explain=true exercises the direct SearchText fast path.
		expResp, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrase:       "WIDGET_CLOSED",
			ExactLiteral: exact,
			MaxPerParent: 1,
			TopK:         20,
			Explain:      true,
		})
		if err != nil {
			t.Fatalf("PhraseSearch(exact=%v, explain=true) failed: %v", exact, err)
		}
		expByPath := make(map[string]Hit)
		for _, h := range expResp.Hits {
			expByPath[h.Path] = h
		}
		if expByPath["long.go"].MoreChunksInFile != 2 {
			t.Fatalf("exact=%v explain=true: expected long.go MoreChunksInFile=2, got %+v", exact, expByPath["long.go"])
		}
		if expByPath["two_chunks.go"].MoreChunksInFile != 1 {
			t.Fatalf("exact=%v explain=true: expected two_chunks.go MoreChunksInFile=1, got %+v", exact, expByPath["two_chunks.go"])
		}
		if expByPath["single_chunk.go"].MoreChunksInFile != 0 {
			t.Fatalf("exact=%v explain=true: expected single_chunk.go MoreChunksInFile=0, got %+v", exact, expByPath["single_chunk.go"])
		}
	}

	// Scalar filter (ext=go) with exact_literal=false exercises populatePhraseMoreChunksInFile with leaves != nil.
	extResp, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrase:       "WIDGET_CLOSED",
		Ext:          "go",
		MaxPerParent: 1,
		TopK:         20,
		ResponseMode: ResponseModeLocations,
	})
	if err != nil {
		t.Fatalf("PhraseSearch(ext=go) failed: %v", err)
	}
	extByPath := make(map[string]Hit)
	for _, h := range extResp.Hits {
		extByPath[h.Path] = h
	}
	if extByPath["long.go"].MoreChunksInFile != 2 || extByPath["two_chunks.go"].MoreChunksInFile != 1 || extByPath["single_chunk.go"].MoreChunksInFile != 0 {
		t.Fatalf("ext=go: unexpected MoreChunksInFile counts: long=%d two=%d single=%d",
			extByPath["long.go"].MoreChunksInFile, extByPath["two_chunks.go"].MoreChunksInFile, extByPath["single_chunk.go"].MoreChunksInFile)
	}

	// Batch phrases preserve MoreChunksInFile.
	batchResp, err := eng.PhraseSearch(ctx, PhraseOptions{
		Phrases:      []string{"WIDGET_CLOSED", "WIDGET_BATCH_OTHER"},
		ExactLiteral: true,
		MaxPerParent: 1,
		TopK:         20,
		ResponseMode: ResponseModeLocations,
	})
	if err != nil {
		t.Fatalf("PhraseSearch(batch) failed: %v", err)
	}
	batchByPath := make(map[string]Hit)
	for _, h := range batchResp.Hits {
		batchByPath[h.Path] = h
	}
	if batchByPath["long.go"].MoreChunksInFile != 2 {
		t.Fatalf("batch: expected long.go MoreChunksInFile=2, got %+v", batchByPath["long.go"])
	}
	if batchByPath["two_chunks.go"].MoreChunksInFile != 1 {
		t.Fatalf("batch: expected two_chunks.go MoreChunksInFile=1, got %+v", batchByPath["two_chunks.go"])
	}
	if batchByPath["single_chunk.go"].MoreChunksInFile != 0 {
		t.Fatalf("batch: expected single_chunk.go MoreChunksInFile=0, got %+v", batchByPath["single_chunk.go"])
	}
}

func runPhraseGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPhraseSearchMoreChunksInFile_CommitOverlay_930(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	runPhraseGit(t, repoDir, "init")
	runPhraseGit(t, repoDir, "config", "user.email", "test@example.com")
	runPhraseGit(t, repoDir, "config", "user.name", "Test")

	if err := os.WriteFile(filepath.Join(repoDir, "base.go"), []byte("package p\nconst baseInit = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPhraseGit(t, repoDir, "add", ".")
	runPhraseGit(t, repoDir, "commit", "-m", "base commit")

	// Index commit 1 into TreeDB.
	eng := openPhraseTestEngine(t, repoDir)

	// Commit 2 (unindexed): add a multi-chunk file and a single-chunk multi-line file.
	overlayLong := "package p\n\n" +
		"const ovFirst = \"OVERLAY_WIDGET_CLOSED\"\n\n" +
		makeMultiChunkPadding("ovA", 35) +
		"const ovMid = \"OVERLAY_WIDGET_CLOSED\"\n\n" +
		makeMultiChunkPadding("ovB", 35) +
		"const ovLast = \"OVERLAY_WIDGET_CLOSED\"\n"
	overlaySingle := "package p\n\n" +
		"const ovS1 = \"OVERLAY_WIDGET_CLOSED\"\n" +
		"const ovS2 = \"OVERLAY_WIDGET_CLOSED\"\n"
	if err := os.WriteFile(filepath.Join(repoDir, "overlay_long.go"), []byte(overlayLong), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "overlay_single.go"), []byte(overlaySingle), 0o644); err != nil {
		t.Fatal(err)
	}
	runPhraseGit(t, repoDir, "add", ".")
	runPhraseGit(t, repoDir, "commit", "-m", "add overlay files")
	commit2 := runPhraseGit(t, repoDir, "rev-parse", "HEAD")

	for _, exact := range []bool{true, false} {
		resp, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrase:       "OVERLAY_WIDGET_CLOSED",
			Ref:          commit2,
			ExactLiteral: exact,
			MaxPerParent: 1,
			TopK:         20,
			ResponseMode: ResponseModeLocations,
		})
		if err != nil {
			t.Fatalf("overlay PhraseSearch(exact=%v, maxPerParent=1) failed: %v", exact, err)
		}
		byPath := make(map[string][]Hit)
		for _, h := range resp.Hits {
			byPath[h.Path] = append(byPath[h.Path], h)
		}
		if len(byPath["overlay_long.go"]) != 1 || byPath["overlay_long.go"][0].MoreChunksInFile != 2 {
			t.Fatalf("overlay exact=%v maxPerParent=1: expected overlay_long.go MoreChunksInFile=2, got %+v", exact, byPath["overlay_long.go"])
		}
		if len(byPath["overlay_single.go"]) != 1 || byPath["overlay_single.go"][0].MoreChunksInFile != 0 || byPath["overlay_single.go"][0].MatchCount != 2 {
			t.Fatalf("overlay exact=%v maxPerParent=1: expected overlay_single.go MatchCount=2 MoreChunksInFile=0, got %+v", exact, byPath["overlay_single.go"])
		}
		if resp.Stats == nil || resp.Stats.OmittedByParentCap < 2 {
			t.Fatalf("overlay exact=%v maxPerParent=1: expected Stats.OmittedByParentCap>=2, got %+v", exact, resp.Stats)
		}

		// With MaxPerParent=5, all 3 chunks of overlay_long.go are returned and MoreChunksInFile is omitted (0).
		resp5, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrase:       "OVERLAY_WIDGET_CLOSED",
			Ref:          commit2,
			ExactLiteral: exact,
			MaxPerParent: 5,
			TopK:         20,
			ResponseMode: ResponseModeLocations,
		})
		if err != nil {
			t.Fatalf("overlay PhraseSearch(exact=%v, maxPerParent=5) failed: %v", exact, err)
		}
		longCount := 0
		for _, h := range resp5.Hits {
			if h.MoreChunksInFile != 0 {
				t.Fatalf("overlay exact=%v maxPerParent=5: expected MoreChunksInFile=0 for %s, got %d", exact, h.Path, h.MoreChunksInFile)
			}
			if h.Path == "overlay_long.go" {
				longCount++
			}
		}
		if longCount != 3 {
			t.Fatalf("overlay exact=%v maxPerParent=5: expected 3 hits for overlay_long.go, got %d", exact, longCount)
		}
	}

	// Commit 3 (unindexed): add batch union (3 alpha + 3 beta chunks) and same-chunk two-line files.
	overlayDisjointSix := "package p\n\n" +
		"const ovA1 = \"OV_PHRASE_ALPHA_930\"\n\n" +
		makeMultiChunkPadding("ovDisjA", 35) +
		"const ovA2 = \"OV_PHRASE_ALPHA_930\"\n\n" +
		makeMultiChunkPadding("ovDisjB", 35) +
		"const ovA3 = \"OV_PHRASE_ALPHA_930\"\n\n" +
		makeMultiChunkPadding("ovDisjC", 35) +
		"const ovB1 = \"OV_PHRASE_BETA_930\"\n\n" +
		makeMultiChunkPadding("ovDisjD", 35) +
		"const ovB2 = \"OV_PHRASE_BETA_930\"\n\n" +
		makeMultiChunkPadding("ovDisjE", 35) +
		"const ovB3 = \"OV_PHRASE_BETA_930\"\n"
	overlaySameChunk := "package p\n\n" +
		"const ovSameAlpha = \"OV_PHRASE_ALPHA_930\"\n" +
		"const pad1 = 1\n" +
		"const pad2 = 2\n" +
		"const pad3 = 3\n" +
		"const pad4 = 4\n" +
		"const pad5 = 5\n" +
		"const pad6 = 6\n" +
		"const pad7 = 7\n" +
		"const ovSameBeta = \"OV_PHRASE_BETA_930\"\n"
	if err := os.WriteFile(filepath.Join(repoDir, "overlay_disjoint_six.go"), []byte(overlayDisjointSix), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "overlay_same_chunk.go"), []byte(overlaySameChunk), 0o644); err != nil {
		t.Fatal(err)
	}
	runPhraseGit(t, repoDir, "add", ".")
	runPhraseGit(t, repoDir, "commit", "-m", "add overlay batch union and same-chunk files")
	commit3 := runPhraseGit(t, repoDir, "rev-parse", "HEAD")

	for _, exact := range []bool{true, false} {
		for _, mode := range []string{ResponseModeLocations, ResponseModeCompact, ResponseModePassage, ResponseModeChunk} {
			resp, err := eng.PhraseSearch(ctx, PhraseOptions{
				Phrases:      []string{"OV_PHRASE_ALPHA_930", "OV_PHRASE_BETA_930"},
				Ref:          commit3,
				ExactLiteral: exact,
				MaxPerParent: 1,
				TopK:         20,
				ResponseMode: mode,
			})
			if err != nil {
				t.Fatalf("overlay batch exact=%v mode=%s failed: %v", exact, mode, err)
			}
			byPath := make(map[string][]Hit)
			for _, h := range resp.Hits {
				byPath[h.Path] = append(byPath[h.Path], h)
			}
			if len(byPath["overlay_disjoint_six.go"]) != 1 || byPath["overlay_disjoint_six.go"][0].MoreChunksInFile != 5 {
				t.Fatalf("overlay batch exact=%v mode=%s: expected overlay_disjoint_six.go MoreChunksInFile=5, got %+v", exact, mode, byPath["overlay_disjoint_six.go"])
			}
			if len(byPath["overlay_same_chunk.go"]) != 1 || byPath["overlay_same_chunk.go"][0].MoreChunksInFile != 0 {
				t.Fatalf("overlay batch exact=%v mode=%s: expected overlay_same_chunk.go MoreChunksInFile=0, got %+v", exact, mode, byPath["overlay_same_chunk.go"])
			}
		}
	}
}

func TestPhraseSearchBatchMoreChunksUnionAndSameChunkDedup_930(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	// 1. disjoint_six.go: 3 chunks matching ONLY PHRASE_ALPHA_930 and 3 OTHER chunks matching ONLY PHRASE_BETA_930.
	// Place each const well away from 300-rune chunk overlap boundaries so exactly 3 chunks match alpha
	// and 3 completely separate chunks match beta (union = 6 chunks).
	disjointSix := "package p\n\n" +
		makeMultiChunkPadding("disjA0", 12) +
		"const a1 = \"PHRASE_ALPHA_930\"\n\n" +
		makeMultiChunkPadding("disjA1", 28) +
		"const a2 = \"PHRASE_ALPHA_930\"\n\n" +
		makeMultiChunkPadding("disjA2", 28) +
		"const a3 = \"PHRASE_ALPHA_930\"\n\n" +
		makeMultiChunkPadding("disjB1", 28) +
		"const b1 = \"PHRASE_BETA_930\"\n\n" +
		makeMultiChunkPadding("disjB2", 28) +
		"const b2 = \"PHRASE_BETA_930\"\n\n" +
		makeMultiChunkPadding("disjB3", 28) +
		"const b3 = \"PHRASE_BETA_930\"\n\n" +
		makeMultiChunkPadding("disjTail", 12)

	// 2. same_chunk_two_lines.go: single chunk containing PHRASE_ALPHA_930 on line 3
	// and PHRASE_BETA_930 on line 11.
	sameChunk := "package p\n\n" +
		"const sameAlpha = \"PHRASE_ALPHA_930\"\n" +
		"const filler1 = 1\n" +
		"const filler2 = 2\n" +
		"const filler3 = 3\n" +
		"const filler4 = 4\n" +
		"const filler5 = 5\n" +
		"const filler6 = 6\n" +
		"const filler7 = 7\n" +
		"const sameBeta = \"PHRASE_BETA_930\"\n"

	if err := os.WriteFile(filepath.Join(repoDir, "disjoint_six.go"), []byte(disjointSix), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "same_chunk_two_lines.go"), []byte(sameChunk), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := openPhraseTestEngine(t, repoDir)

	disjCtx, err := eng.GetFileContext("disjoint_six.go", -1, 0, 0)
	if err != nil || len(disjCtx) < 6 {
		t.Fatalf("expected disjoint_six.go to split into >=6 chunks, got %d (err=%v)", len(disjCtx), err)
	}
	alphaChunks, betaChunks, unionChunks := 0, 0, 0
	for _, ch := range disjCtx {
		hasA := strings.Contains(ch.Body, "PHRASE_ALPHA_930")
		hasB := strings.Contains(ch.Body, "PHRASE_BETA_930")
		if hasA && hasB {
			t.Fatalf("fixture chunk %d matched both alpha and beta; expected disjoint chunks", ch.ChunkOrdinal)
		}
		if hasA {
			alphaChunks++
		}
		if hasB {
			betaChunks++
		}
		if hasA || hasB {
			unionChunks++
		}
	}
	if alphaChunks < 3 || betaChunks < 3 || unionChunks != alphaChunks+betaChunks {
		t.Fatalf("unexpected fixture chunk distribution: alpha=%d beta=%d union=%d", alphaChunks, betaChunks, unionChunks)
	}
	wantMoreAtCap1 := unionChunks - 1
	wantMoreAtCap2 := unionChunks - 2
	sameCtx, err := eng.GetFileContext("same_chunk_two_lines.go", -1, 0, 0)
	if err != nil || len(sameCtx) != 1 {
		t.Fatalf("expected same_chunk_two_lines.go to have 1 chunk, got %d (err=%v)", len(sameCtx), err)
	}

	modes := []string{ResponseModeLocations, ResponseModeCompact, ResponseModePassage, ResponseModeChunk}
	for _, exact := range []bool{true, false} {
		for _, mode := range modes {
			resp, err := eng.PhraseSearch(ctx, PhraseOptions{
				Phrases:      []string{"PHRASE_ALPHA_930", "PHRASE_BETA_930"},
				ExactLiteral: exact,
				MaxPerParent: 1,
				TopK:         20,
				ResponseMode: mode,
			})
			if err != nil {
				t.Fatalf("batch PhraseSearch(exact=%v, mode=%s) failed: %v", exact, mode, err)
			}
			byPath := make(map[string][]Hit)
			for _, h := range resp.Hits {
				byPath[h.Path] = append(byPath[h.Path], h)
			}
			if len(byPath["disjoint_six.go"]) != 1 || byPath["disjoint_six.go"][0].MoreChunksInFile != wantMoreAtCap1 {
				t.Fatalf("exact=%v mode=%s: disjoint_six.go expected 1 hit with MoreChunksInFile=%d (alpha=%d beta=%d union=%d), got %+v",
					exact, mode, wantMoreAtCap1, alphaChunks, betaChunks, unionChunks, byPath["disjoint_six.go"])
			}
			if len(byPath["same_chunk_two_lines.go"]) != 1 || byPath["same_chunk_two_lines.go"][0].MoreChunksInFile != 0 {
				t.Fatalf("exact=%v mode=%s: same_chunk_two_lines.go expected 1 hit with MoreChunksInFile=0, got %+v", exact, mode, byPath["same_chunk_two_lines.go"])
			}
			sameJSON, err := json.Marshal(byPath["same_chunk_two_lines.go"][0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(sameJSON), "more_chunks_in_file") {
				t.Fatalf("exact=%v mode=%s: expected same_chunk_two_lines.go JSON to omit more_chunks_in_file, got %s", exact, mode, sameJSON)
			}
		}

		// MaxPerParent=2 -> 2 distinct chunks returned for disjoint_six.go, unionChunks-2 omitted.
		resp2, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrases:      []string{"PHRASE_ALPHA_930", "PHRASE_BETA_930"},
			ExactLiteral: exact,
			MaxPerParent: 2,
			TopK:         20,
			ResponseMode: ResponseModeCompact,
		})
		if err != nil {
			t.Fatalf("batch PhraseSearch(exact=%v, maxPerParent=2) failed: %v", exact, err)
		}
		disjHits := 0
		for _, h := range resp2.Hits {
			if h.Path == "disjoint_six.go" {
				disjHits++
				if h.MoreChunksInFile != wantMoreAtCap2 {
					t.Fatalf("exact=%v maxPerParent=2: expected disjoint_six.go MoreChunksInFile=%d, got %+v", exact, wantMoreAtCap2, h)
				}
			}
			if h.Path == "same_chunk_two_lines.go" && h.MoreChunksInFile != 0 {
				t.Fatalf("exact=%v maxPerParent=2: expected same_chunk_two_lines.go MoreChunksInFile=0, got %+v", exact, h)
			}
		}
		if disjHits != 2 {
			t.Fatalf("exact=%v maxPerParent=2: expected 2 disjoint_six.go hits, got %d", exact, disjHits)
		}

		// Explain=true batch (SearchText fast path).
		expResp, err := eng.PhraseSearch(ctx, PhraseOptions{
			Phrases:      []string{"PHRASE_ALPHA_930", "PHRASE_BETA_930"},
			ExactLiteral: exact,
			MaxPerParent: 1,
			TopK:         20,
			Explain:      true,
		})
		if err != nil {
			t.Fatalf("batch PhraseSearch(exact=%v, explain=true) failed: %v", exact, err)
		}
		expByPath := make(map[string]Hit)
		for _, h := range expResp.Hits {
			expByPath[h.Path] = h
		}
		if expByPath["disjoint_six.go"].MoreChunksInFile != wantMoreAtCap1 {
			t.Fatalf("exact=%v explain=true: expected disjoint_six.go MoreChunksInFile=%d, got %+v", exact, wantMoreAtCap1, expByPath["disjoint_six.go"])
		}
		if expByPath["same_chunk_two_lines.go"].MoreChunksInFile != 0 {
			t.Fatalf("exact=%v explain=true: expected same_chunk_two_lines.go MoreChunksInFile=0, got %+v", exact, expByPath["same_chunk_two_lines.go"])
		}
	}
}
