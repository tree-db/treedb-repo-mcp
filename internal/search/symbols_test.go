package search

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestSymbols_KernelFixtureMRR_DefBoost_PassageAST_Reopen_EditDelete_Backfill(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Headers with forward prototypes (is_def=false) and heavy repetition in comments.
	writeFixtureFile(t, repoDir, "include/linux/vmscan.h", `/* vmscan.h: shrink_folio_list balance_pgdat try_to_free_pages */
#ifndef _LINUX_VMSCAN_H
#define _LINUX_VMSCAN_H

struct scan_control {
	unsigned long nr_to_reclaim;
	int priority;
};

extern unsigned long shrink_folio_list(struct list_head *folio_list, struct scan_control *sc);
extern int balance_pgdat(int node, int order);
extern unsigned long try_to_free_pages(int order);
extern int compact_zone_order(int order);
#endif
`)

	// Heavy caller files mentioning every symbol many times to defeat plain BM25.
	writeFixtureFile(t, repoDir, "mm/callers_a.c", `/* Caller hub A for shrink_folio_list balance_pgdat try_to_free_pages compact_zone_order */
#include <linux/vmscan.h>

void dispatch_reclaim_a(void) {
	shrink_folio_list(0, 0);
	shrink_folio_list(0, 0);
	shrink_folio_list(0, 0);
	balance_pgdat(0, 1);
	balance_pgdat(0, 2);
	try_to_free_pages(0);
	try_to_free_pages(1);
	compact_zone_order(2);
	compact_zone_order(3);
}
`)
	writeFixtureFile(t, repoDir, "mm/callers_b.c", `/* Caller hub B for shrink_folio_list balance_pgdat try_to_free_pages compact_zone_order */
#include <linux/vmscan.h>

void dispatch_reclaim_b(void) {
	shrink_folio_list(0, 0);
	shrink_folio_list(0, 0);
	balance_pgdat(1, 0);
	balance_pgdat(2, 0);
	try_to_free_pages(2);
	compact_zone_order(1);
}
`)

	// Test file defining a mock of shrink_folio_list (should rank below mm/vmscan.c impl).
	writeFixtureFile(t, repoDir, "mm/vmscan_test.c", `static unsigned long shrink_folio_list(struct list_head *folio_list, struct scan_control *sc)
{
	return 0;
}
`)

	// True C implementations.
	writeFixtureFile(t, repoDir, "mm/vmscan.c", `#include <linux/vmscan.h>

/* Reclaim cold folios from the inactive LRU list under memory pressure. */
static unsigned long
shrink_folio_list(struct list_head *folio_list,
		  struct scan_control *sc)
{
	unsigned long nr_reclaimed = 0;
	if (!folio_list || !sc)
		return 0;
	return nr_reclaimed + sc->nr_to_reclaim;
}

int balance_pgdat(int node, int order)
{
	return node + order;
}

unsigned long try_to_free_pages(int order)
{
	return (unsigned long)order * 16;
}
`)
	writeFixtureFile(t, repoDir, "mm/compaction.c", `#include <linux/vmscan.h>

int compact_zone_order(int order)
{
	return order > 0 ? 1 : 0;
}
`)

	// Go file for method/qualified name tests.
	writeFixtureFile(t, repoDir, "pkg/store/store.go", `package store

type IndexStore struct{}

func (s *IndexStore) FlushPending() error {
	return nil
}
`)

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	syncStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if syncStats.SymbolsWritten == 0 {
		t.Fatalf("expected SymbolsWritten > 0, got 0")
	}

	eng := NewEngine(st)

	// 1. Symbol-definition MRR@10 across all 5 kernel symbols (both SearchSymbols and SearchCode def-boost).
	cases := []struct {
		sym      string
		wantPath string
	}{
		{"shrink_folio_list", "mm/vmscan.c"},
		{"balance_pgdat", "mm/vmscan.c"},
		{"try_to_free_pages", "mm/vmscan.c"},
		{"compact_zone_order", "mm/compaction.c"},
		{"scan_control", "include/linux/vmscan.h"},
	}

	var symRR, codeRR float64
	for _, tc := range cases {
		sResp, err := eng.SearchSymbols(ctx, SymbolOptions{Name: tc.sym, TopK: 10})
		if err != nil || len(sResp.Hits) == 0 {
			t.Fatalf("SearchSymbols(%q) failed: hits=%d err=%v", tc.sym, len(sResp.Hits), err)
		}
		for i, h := range sResp.Hits {
			if h.Path == tc.wantPath && h.IsDef {
				symRR += 1.0 / float64(i+1)
				break
			}
		}
		if sResp.Hits[0].Path != tc.wantPath || !sResp.Hits[0].IsDef {
			t.Fatalf("SearchSymbols(%q) top-1 want %s (is_def=true), got %s (is_def=%v)", tc.sym, tc.wantPath, sResp.Hits[0].Path, sResp.Hits[0].IsDef)
		}

		cResp, err := eng.SearchCode(ctx, CodeOptions{Query: tc.sym, TopK: 10})
		if err != nil || len(cResp.Hits) == 0 {
			t.Fatalf("SearchCode(%q) failed: hits=%d err=%v", tc.sym, len(cResp.Hits), err)
		}
		for i, h := range cResp.Hits {
			if h.Path == tc.wantPath {
				codeRR += 1.0 / float64(i+1)
				break
			}
		}
	}
	symMRR := symRR / float64(len(cases))
	codeMRR := codeRR / float64(len(cases))
	if symMRR < 0.95 {
		t.Fatalf("expected SearchSymbols symbol_def MRR@10 >= 0.95, got %.4f", symMRR)
	}
	if codeMRR < 0.95 {
		t.Fatalf("expected SearchCode single-identifier def-boost MRR@10 >= 0.95, got %.4f", codeMRR)
	}

	// 2. DefsOnly, case-insensitive, qualified name, kind/lang/top_dir filters, and lexical fallback.
	defsOnly, err := eng.SearchSymbols(ctx, SymbolOptions{Name: "shrink_folio_list", DefsOnly: true, TopK: 10})
	if err != nil || len(defsOnly.Hits) == 0 {
		t.Fatalf("SearchSymbols defs_only failed: %v", err)
	}
	for _, h := range defsOnly.Hits {
		if !h.IsDef {
			t.Fatalf("defs_only returned prototype: %+v", h)
		}
	}
	ciResp, err := eng.SearchSymbols(ctx, SymbolOptions{Name: "SHRINK_FOLIO_LIST", TopK: 5})
	if err != nil || len(ciResp.Hits) == 0 || ciResp.Hits[0].Path != "mm/vmscan.c" {
		t.Fatalf("expected case-insensitive exact_ci hit in mm/vmscan.c, got %+v err=%v", ciResp.Hits, err)
	}
	qualResp, err := eng.SearchSymbols(ctx, SymbolOptions{Name: "IndexStore.FlushPending", Lang: "go", Kind: "method", TopDir: "pkg", TopK: 5})
	if err != nil || len(qualResp.Hits) != 1 || qualResp.Hits[0].QualifiedName != "IndexStore.FlushPending" {
		t.Fatalf("expected qualified Go method hit, got %+v err=%v", qualResp.Hits, err)
	}
	lexResp, err := eng.SearchSymbols(ctx, SymbolOptions{Name: "reclaim", TopK: 5})
	if err != nil || len(lexResp.Hits) == 0 {
		t.Fatalf("expected lexical fallback symbol hits for 'reclaim', got %+v err=%v", lexResp.Hits, err)
	}

	// 3. Multi-word natural-language query must NOT trigger single-identifier def-boost.
	nlResp, err := eng.SearchCode(ctx, CodeOptions{Query: "reclaim cold folios inactive LRU", TopK: 5})
	if err != nil || len(nlResp.Hits) == 0 {
		t.Fatalf("multi-word SearchCode failed: hits=%d err=%v", len(nlResp.Hits), err)
	}
	for _, h := range nlResp.Hits {
		if h.ScoreKind == "symbol_def_boost" {
			t.Fatalf("multi-word query must not trigger symbol_def_boost: %+v", h)
		}
	}

	// 4. AST-clamped response_mode="passage" automatically uses repo_symbols EnclosingSpanFunc.
	passResp, err := eng.SearchCode(ctx, CodeOptions{
		Query:           "nr_reclaimed",
		Path:            "mm/vmscan.c",
		ResponseMode:    ResponseModePassage,
		MaxPassageRunes: 500,
		TopK:            3,
	})
	if err != nil || len(passResp.Hits) == 0 {
		t.Fatalf("passage SearchCode failed: hits=%d err=%v", len(passResp.Hits), err)
	}
	ph := passResp.Hits[0]
	if ph.Symbol != "shrink_folio_list" || ph.PassageStartLine != 4 || ph.PassageEndLine != 12 {
		t.Fatalf("expected AST-clamped passage (shrink_folio_list 4..12), got (%q %d..%d)\n%s", ph.Symbol, ph.PassageStartLine, ph.PassageEndLine, ph.Passage)
	}

	// 5. Reopen read-only persistence check.
	if err := st.Close(); err != nil {
		t.Fatalf("close rw store: %v", err)
	}
	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen ro store: %v", err)
	}
	roEng := NewEngine(ro)
	roSym, err := roEng.SearchSymbols(ctx, SymbolOptions{Name: "compact_zone_order", DefsOnly: true, TopK: 5})
	if err != nil || len(roSym.Hits) != 1 || roSym.Hits[0].Path != "mm/compaction.c" {
		t.Fatalf("reopened RO SearchSymbols mismatch: %+v err=%v", roSym.Hits, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close ro store: %v", err)
	}

	// 6. File edit & file delete atomic symbol replacement/cleanup.
	rw, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen rw store: %v", err)
	}
	defer rw.Close()
	writeFixtureFile(t, repoDir, "mm/compaction.c", `#include <linux/vmscan.h>

int compact_zone_v2(int order)
{
	return order;
}
`)
	if err := os.Remove(filepath.Join(repoDir, "pkg/store/store.go")); err != nil {
		t.Fatalf("remove store.go: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, rw, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after edit/delete: %v", err)
	}
	rwEng := NewEngine(rw)
	oldSym, err := rwEng.SearchSymbols(ctx, SymbolOptions{Name: "compact_zone_order", DefsOnly: true, TopK: 5})
	if err != nil {
		t.Fatalf("SearchSymbols old: %v", err)
	}
	for _, h := range oldSym.Hits {
		if h.Path == "mm/compaction.c" && h.Name == "compact_zone_order" {
			t.Fatalf("stale symbol compact_zone_order survived file edit: %+v", h)
		}
	}
	newSym, err := rwEng.SearchSymbols(ctx, SymbolOptions{Name: "compact_zone_v2", DefsOnly: true, TopK: 5})
	if err != nil || len(newSym.Hits) != 1 || newSym.Hits[0].Path != "mm/compaction.c" {
		t.Fatalf("expected updated symbol compact_zone_v2, got %+v err=%v", newSym.Hits, err)
	}
	delSym, err := rwEng.SearchSymbols(ctx, SymbolOptions{Name: "FlushPending", TopK: 5})
	if err != nil || len(delSym.Hits) != 0 {
		t.Fatalf("expected deleted file symbols removed, got %+v err=%v", delSym.Hits, err)
	}

	// 7. Automatic SymbolsVersion backfill without rewriting unchanged repo_chunks.
	parentID := []byte(store.EncodeParentID("mm/compaction.c"))
	if _, err := doccodec.DeleteChunkedDocuments(rw.RepoSymbols, [][]byte{parentID}); err != nil {
		t.Fatalf("clear compaction symbols: %v", err)
	}
	rawMeta, err := doccodec.GetJSON(rw.RepoFilesMeta, parentID)
	if err != nil || len(rawMeta) == 0 {
		t.Fatalf("get compaction meta: %v", err)
	}
	var m ingest.RepoFileMeta
	if err := json.Unmarshal(rawMeta, &m); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	m.SymbolsVersion = ""
	m.SymbolCount = 0
	patched, _ := json.Marshal(m)
	if _, _, err := doccodec.UpdateJSON(rw.RepoFilesMeta, parentID, patched); err != nil {
		t.Fatalf("patch legacy meta: %v", err)
	}
	backfillStats, err := ingest.SyncRepo(ctx, rw, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("backfill SyncRepo: %v", err)
	}
	if backfillStats.SymbolsWritten == 0 || backfillStats.ChunksWritten != 0 {
		t.Fatalf("expected symbols-only backfill (SymbolsWritten>0, ChunksWritten==0), got %+v", backfillStats)
	}
	bfSym, err := rwEng.SearchSymbols(ctx, SymbolOptions{Name: "compact_zone_v2", DefsOnly: true, TopK: 5})
	if err != nil || len(bfSym.Hits) != 1 {
		t.Fatalf("expected backfilled symbol compact_zone_v2, got %+v err=%v", bfSym.Hits, err)
	}
}

func TestSearchSymbols_NilRepoSymbolsLegacyGraceful(t *testing.T) {
	eng := NewEngine(&store.Store{})
	res, err := eng.SearchSymbols(context.Background(), SymbolOptions{Name: "shrink_folio_list"})
	if err != nil {
		t.Fatalf("expected graceful nil-RepoSymbols response, got err: %v", err)
	}
	if len(res.Hits) != 0 || len(res.Notes) == 0 || !strings.Contains(res.Notes[0], "repo_symbols") {
		t.Fatalf("unexpected legacy nil-RepoSymbols response: %+v", res)
	}
	if _, err := eng.SearchSymbols(context.Background(), SymbolOptions{Name: "   "}); err == nil {
		t.Fatalf("expected error for empty symbol name")
	}
}

func TestSearchSymbols_Over256MatchesRanksDefAbovePrototypes(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Insert 270 header prototypes sorting lexicographically before "zz/impl.c" so
	// the single true definition sits past the 256-doc batch boundary.
	ids := make([][]byte, 0, 271)
	docs := make([][]byte, 0, 271)
	for i := 0; i < 270; i++ {
		path := fmt.Sprintf("include/hdr_%03d.h", i)
		parent := store.EncodeParentID(path)
		id := parent + "#0"
		raw, _ := json.Marshal(map[string]any{
			"id":             id,
			"name":           "common_hook",
			"qualified_name": "common_hook",
			"kind":           "func",
			"lang":           "c",
			"path":           path,
			"top_dir":        "include",
			"start_line":     1,
			"end_line":       1,
			"sig":            "extern int common_hook(void)",
			"is_def":         false,
			"is_exported":    true,
			"chunk_parent":   parent,
			"chunk_ordinal":  0,
			"chunk_kind":     "chunk",
		})
		ids = append(ids, []byte(id))
		docs = append(docs, raw)
	}
	defParent := store.EncodeParentID("zz/impl.c")
	defID := defParent + "#0"
	defRaw, _ := json.Marshal(map[string]any{
		"id":             defID,
		"name":           "common_hook",
		"qualified_name": "common_hook",
		"kind":           "func",
		"lang":           "c",
		"path":           "zz/impl.c",
		"top_dir":        "zz",
		"start_line":     10,
		"end_line":       20,
		"sig":            "int common_hook(void)",
		"is_def":         true,
		"is_exported":    true,
		"chunk_parent":   defParent,
		"chunk_ordinal":  0,
		"chunk_kind":     "chunk",
	})
	ids = append(ids, []byte(defID))
	docs = append(docs, defRaw)
	if _, err := doccodec.InsertBatchJSON(st.RepoSymbols, ids, docs); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	eng := NewEngine(st)
	res, err := eng.SearchSymbols(ctx, SymbolOptions{Name: "common_hook", TopK: 5})
	if err != nil {
		t.Fatalf("SearchSymbols: %v", err)
	}
	if len(res.Hits) == 0 || res.Hits[0].Path != "zz/impl.c" || !res.Hits[0].IsDef {
		t.Fatalf("expected zz/impl.c definition ranked #1 across >256 candidates, got %+v", res.Hits)
	}
	defsOnly, err := eng.SearchSymbols(ctx, SymbolOptions{Name: "common_hook", DefsOnly: true, TopK: 5})
	if err != nil || len(defsOnly.Hits) != 1 || defsOnly.Hits[0].Path != "zz/impl.c" {
		t.Fatalf("expected defs_only to return zz/impl.c across >256 candidates, got %+v err=%v", defsOnly.Hits, err)
	}
}

func TestSearchCode_DefBoostPromotesDeclarationStartChunkOverRecursiveBodyChunk(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Create a long C function spanning multiple chunks where the declaration is
	// on line 1 and heavy recursive calls appear in a later chunk.
	var sb strings.Builder
	sb.WriteString("int walk_reclaim_tree(int depth)\n{\n\tint acc = 0;\n")
	for i := 0; i < 120; i++ {
		sb.WriteString("\tacc += 1; /* padding filler lines to push recursive tail into a later chunk */\n")
	}
	for i := 0; i < 20; i++ {
		sb.WriteString("\tacc += walk_reclaim_tree(depth - 1);\n")
	}
	sb.WriteString("\treturn acc;\n}\n")
	writeFixtureFile(t, repoDir, "mm/walk.c", sb.String())

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.ChunkSizeRunes = 1500
	cfg.ChunkOverlapRunes = 100

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := NewEngine(st)
	res, err := eng.SearchCode(ctx, CodeOptions{Query: "walk_reclaim_tree", TopK: 3, MaxChunksPerFile: 1})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("SearchCode failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res.Hits[0].StartLine != 1 {
		t.Fatalf("expected def-boost to promote declaration-start chunk (StartLine=1), got StartLine=%d..%d", res.Hits[0].StartLine, res.Hits[0].EndLine)
	}
}
