package ingest_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestExtractDocCitationsSelfIDsDedupTraversalAndCap(t *testing.T) {
	// 1. Self-IDs from filename + page 1 header, excluding RFC Obsoletes/Updates and prose citations.
	pages := []ingest.DocCitationPage{
		{
			PageNum: 1,
			Text: strings.Join([]string{
				"Request for Comments: 9110",
				"Obsoletes: 7230",
				"arXiv:2401.12345v3 [cs.NI]",
				"DOI: 10.17487/RFC9110.",
				"",
				"Abstract",
				"This specification extends arXiv:1706.03762v7 and replaces RFC 7230.",
				"Self-references to arXiv:2401.12345v1, DOI: 10.17487/rfc9110, and RFC 9110 must be excluded.",
			}, "\n"),
		},
		{
			PageNum: 2,
			Text: strings.Join([]string{
				"Repeat citation to arXiv:1706.03762v2 should keep earliest page (page 1).",
				"Also cite https://doi.org/10.1103/PhysRevD.99.012345, and [local doc](./companion.pdf#page=2).",
				"Reject traversal [escape](../../../etc/passwd) and external URL [web](https://example.com/guide.pdf).",
			}, "\n"),
		},
	}

	selfIDs, edges := ingest.ExtractDocCitations("specs/rfc9110.pdf", "RFC 9110: HTTP Semantics", pages)
	wantSelf := map[string]bool{
		"arxiv:2401.12345":     true,
		"doi:10.17487/rfc9110": true,
		"rfc:9110":             true,
	}
	if len(selfIDs) != len(wantSelf) {
		t.Fatalf("selfIDs = %v, want keys %v", selfIDs, wantSelf)
	}
	for _, id := range selfIDs {
		if !wantSelf[id] {
			t.Fatalf("unexpected selfID %q (got %v)", id, selfIDs)
		}
	}

	byKey := make(map[string]ingest.DocEdgeRecord, len(edges))
	for _, e := range edges {
		if utf8.RuneCountInString(e.Excerpt) > ingest.MaxDocEdgeExcerptRunes {
			t.Fatalf("excerpt exceeds %d runes (%d): %q", ingest.MaxDocEdgeExcerptRunes, utf8.RuneCountInString(e.Excerpt), e.Excerpt)
		}
		if wantSelf[e.TargetKey] {
			t.Fatalf("self-citation leaked into outgoing edges: %+v", e)
		}
		if strings.Contains(e.TargetKey, "passwd") || strings.Contains(e.TargetKey, "guide.pdf") {
			t.Fatalf("traversal or external URL leaked into cites_path: %+v", e)
		}
		byKey[e.Kind+"|"+e.TargetKey] = e
	}
	if got, ok := byKey["cites_arxiv|arxiv:1706.03762"]; !ok || got.Page != 1 {
		t.Fatalf("expected arxiv:1706.03762 earliest page=1, got ok=%v %+v", ok, got)
	}
	if got, ok := byKey["cites_rfc|rfc:7230"]; !ok || got.Page != 1 {
		t.Fatalf("expected rfc:7230 page=1, got ok=%v %+v", ok, got)
	}
	if got, ok := byKey["cites_doi|doi:10.1103/physrevd.99.012345"]; !ok || got.Page != 2 {
		t.Fatalf("expected lowercase doi page=2, got ok=%v %+v", ok, got)
	}
	if got, ok := byKey["cites_path|specs/companion.pdf"]; !ok || got.Page != 2 {
		t.Fatalf("expected normalized cites_path specs/companion.pdf page=2, got ok=%v %+v", ok, got)
	}

	// 2. Cap at 512 edges per document + long line excerpt clamp <= 160 runes.
	var sb strings.Builder
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&sb, "%s arXiv:2301.%05d %s\n", strings.Repeat("x", 120), i, strings.Repeat("y", 120))
	}
	_, capped := ingest.ExtractDocCitations("papers/dense.pdf", "Dense Citations", []ingest.DocCitationPage{
		{PageNum: 1, Text: sb.String()},
	})
	if len(capped) != ingest.MaxDocEdgesPerDocument {
		t.Fatalf("len(capped) = %d, want %d", len(capped), ingest.MaxDocEdgesPerDocument)
	}
	for _, e := range capped {
		if n := utf8.RuneCountInString(e.Excerpt); n > ingest.MaxDocEdgeExcerptRunes {
			t.Fatalf("clamped excerpt exceeded %d runes: got %d (%q)", ingest.MaxDocEdgeExcerptRunes, n, e.Excerpt)
		}
	}
}

func TestDocCitationsSkippedInGitCodeRepos(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// arXiv:1706.03762 RFC 9110\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Code Repo\nSee arXiv:1706.03762 and RFC 9110.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "git-repo-db")
	cfg.DisableGitHub = true
	if cfg.IsCorpus() {
		t.Fatalf("expected git repo to have IsCorpus=false")
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	edgeCount := 0
	if err := doccodec.ForEachJSON(st.DocEdges, 1024, func(_, _ []byte) error {
		edgeCount++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if edgeCount != 0 {
		t.Fatalf("expected 0 doc_edges in git code repo, got %d", edgeCount)
	}
}

type backfillMockPDFExtractor struct{}

func (backfillMockPDFExtractor) Name() string    { return "mock-bf" }
func (backfillMockPDFExtractor) Version() string { return "mock-bf-v1" }
func (backfillMockPDFExtractor) Extract(_ context.Context, _ string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	return &extract.ExtractedDoc{
		Title:            "Backfill Paper",
		PageCount:        2,
		ExtractorVersion: "mock-bf-v1",
		Pages: []extract.ExtractedPage{
			{PageNum: 1, Text: "arXiv:2305.00001v2 [cs.DB]\nBackfill Paper\n\nAbstract\nTest paper."},
			{PageNum: 2, Text: "References\n[1] Vaswani et al. arXiv:1706.03762v7."},
		},
	}, nil
}

func TestDocCitationsIncrementalBackfillWithoutReEmbeddingAndSyncRepoPathsCleanup(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()
	pdfPath := filepath.Join(corpusDir, "paper.pdf")
	mdPath := filepath.Join(corpusDir, "note.md")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n%backfill\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mdPath, []byte("# Note\nDOI: 10.1000/note.1\n\nCites arXiv:2305.00001 and RFC 9110.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "backfill-db")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Initial sync.
	st1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: backfillMockPDFExtractor{}})
	if err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if st1.ChunksWritten == 0 {
		t.Fatalf("expected chunks written on initial sync")
	}

	// Simulate an existing pre-B4 store: wipe doc_edges, clear DocIDs on doc_outlines, and clear DocCitationsVersion on RepoFileMeta.
	for _, rel := range []string{"paper.pdf", "note.md"} {
		pid := []byte(store.EncodeParentID(rel))
		if _, err := doccodec.DeleteChunkedDocuments(st.DocEdges, [][]byte{pid}); err != nil {
			t.Fatal(err)
		}
		rawMeta, err := doccodec.GetJSON(st.RepoFilesMeta, pid)
		if err != nil || len(rawMeta) == 0 {
			t.Fatalf("missing meta for %s", rel)
		}
		var m ingest.RepoFileMeta
		if err := ingest.DecodeRepoFileMeta(rawMeta, &m); err != nil {
			t.Fatal(err)
		}
		m.DocCitationsVersion = ""
		m.DocEdgeCount = 0
		enc, err := jsoncodec.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doccodec.UpsertJSON(st.RepoFilesMeta, pid, enc); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DocOutlines.Delete([]byte(store.EncodeParentID("note.md"))); err != nil {
		t.Fatal(err)
	}
	rawOutline, err := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID("paper.pdf")))
	if err != nil || len(rawOutline) == 0 {
		t.Fatal("missing paper.pdf outline")
	}
	var rec ingest.DocOutlineRecord
	if err := ingest.DecodeDocOutlineRecord(rawOutline, &rec); err != nil {
		t.Fatal(err)
	}
	rec.DocIDs = nil
	encOutline, err := jsoncodec.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doccodec.UpsertJSON(st.DocOutlines, []byte(store.EncodeParentID("paper.pdf")), encOutline); err != nil {
		t.Fatal(err)
	}

	// Backfill sync: MUST populate doc_edges + DocIDs with ZERO ChunksWritten (no re-embedding)!
	st2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: backfillMockPDFExtractor{}})
	if err != nil {
		t.Fatalf("backfill SyncRepo: %v", err)
	}
	if st2.ChunksWritten != 0 {
		t.Fatalf("backfill re-wrote %d chunks (want 0; must not re-embed unchanged chunks)", st2.ChunksWritten)
	}
	ids, err := st.DocEdges.FindByIndexValue("source_path", "paper.pdf")
	if err != nil || len(ids) != 1 {
		t.Fatalf("expected 1 backfilled edge for paper.pdf, got %d, %v", len(ids), err)
	}
	noteIDs, err := st.DocEdges.FindByIndexValue("source_path", "note.md")
	if err != nil || len(noteIDs) != 2 {
		t.Fatalf("expected 2 backfilled edges for note.md, got %d, %v", len(noteIDs), err)
	}
	rawOutline2, err := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID("paper.pdf")))
	if err != nil || len(rawOutline2) == 0 {
		t.Fatal("missing paper.pdf outline after backfill")
	}
	var rec2 ingest.DocOutlineRecord
	if err := ingest.DecodeDocOutlineRecord(rawOutline2, &rec2); err != nil {
		t.Fatal(err)
	}
	if len(rec2.DocIDs) != 1 || rec2.DocIDs[0] != "arxiv:2305.00001" {
		t.Fatalf("expected backfilled DocIDs=[arxiv:2305.00001], got %v", rec2.DocIDs)
	}

	// Third sync is fully unchanged.
	st3, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: backfillMockPDFExtractor{}})
	if err != nil {
		t.Fatalf("noop SyncRepo: %v", err)
	}
	if st3.FilesUnchanged != 2 || st3.FilesIndexed != 0 {
		t.Fatalf("expected 2 unchanged files after backfill, got %+v", st3)
	}

	// SyncRepoPaths update & delete cleanly replace/delete doc_edges.
	if err := os.WriteFile(mdPath, []byte("# Note Updated\nNow only cites RFC 8446.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"note.md"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepoPaths update: %v", err)
	}
	oldRFC, err := st.DocEdges.FindByIndexValue("target_key", "rfc:9110")
	if err != nil || len(oldRFC) != 0 {
		t.Fatalf("stale rfc:9110 edge survived SyncRepoPaths update: %d, %v", len(oldRFC), err)
	}
	newRFC, err := st.DocEdges.FindByIndexValue("target_key", "rfc:8446")
	if err != nil || len(newRFC) != 1 {
		t.Fatalf("expected rfc:8446 edge after SyncRepoPaths update, got %d, %v", len(newRFC), err)
	}

	if err := os.Remove(mdPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"note.md"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepoPaths delete: %v", err)
	}
	afterDel, err := st.DocEdges.FindByIndexValue("source_path", "note.md")
	if err != nil || len(afterDel) != 0 {
		t.Fatalf("stale doc_edges survived SyncRepoPaths delete: %d, %v", len(afterDel), err)
	}
}

func TestExtractDocCitations_NumberedReadingListAndLaTeXImplicitExtensions(t *testing.T) {
	// 1. Numbered/bulleted reading lists and arXiv stamps in body/prose must NOT be promoted to self DocIDs.
	readingList := "# Reading list\n1. Vaswani et al., arXiv:1706.03762 [cs.CL]\n2) Bohm, doi:10.1103/PhysRev.85.166\n- Fielding, RFC 9110\nAbstract\nWe compare arXiv:2305.99999 [cs.AI].\n"
	selfIDs, edges := ingest.ExtractDocCitations("notes/reading.md", "Reading list", []ingest.DocCitationPage{
		{PageNum: 1, Text: readingList},
	})
	if len(selfIDs) != 0 {
		t.Fatalf("expected 0 selfIDs for reading list/body stamp, got %v", selfIDs)
	}
	gotTargets := make(map[string]bool)
	for _, e := range edges {
		gotTargets[e.TargetKey] = true
	}
	for _, want := range []string{"arxiv:1706.03762", "arxiv:2305.99999", "doi:10.1103/physrev.85.166", "rfc:9110"} {
		if !gotTargets[want] {
			t.Fatalf("expected outgoing citation %q from reading list, got edges=%+v", want, edges)
		}
	}

	// 2. LaTeX \input, \include, and \bibliography apply implicit .tex / .bib extensions.
	tex := `\documentclass{article}
\begin{document}
\input{chapter}
\include{sections/methods}
\input{already.tex}
\bibliography{refs,extra.bib}
\end{document}`
	_, texEdges := ingest.ExtractDocCitations("paper/main.tex", "", []ingest.DocCitationPage{
		{PageNum: 1, Text: tex},
	})
	texTargets := make(map[string]bool)
	for _, e := range texEdges {
		if e.Kind == ingest.DocEdgeKindPath {
			texTargets[e.TargetKey] = true
		}
	}
	for _, want := range []string{
		"paper/chapter.tex",
		"paper/sections/methods.tex",
		"paper/already.tex",
		"paper/refs.bib",
		"paper/extra.bib",
	} {
		if !texTargets[want] {
			t.Fatalf("missing LaTeX include edge %q; got %+v", want, texEdges)
		}
	}
}
