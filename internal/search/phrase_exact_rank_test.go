package search

import (
	"context"
	"fmt"
	"os"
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
