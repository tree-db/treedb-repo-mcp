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

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type multiPDFMockExtractor struct {
	docs map[string]*extract.ExtractedDoc
}

func (m multiPDFMockExtractor) Name() string    { return "mock-liteparse" }
func (m multiPDFMockExtractor) Version() string { return "liteparse-mock-v1" }
func (m multiPDFMockExtractor) Extract(_ context.Context, pdfPath string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	if doc, ok := m.docs[filepath.Base(pdfPath)]; ok {
		return doc, nil
	}
	if raw, err := os.ReadFile(pdfPath); err == nil {
		s := string(raw)
		for name, doc := range m.docs {
			if strings.Contains(s, "%"+name) {
				return doc, nil
			}
		}
	}
	return nil, extract.ErrCorruptPDF
}

func buildTestMultiPagePDFDoc(title, author string, pageCount int, complexPages map[int]string) *extract.ExtractedDoc {
	pages := make([]extract.ExtractedPage, pageCount)
	outline := []extract.OutlineNode{
		{Title: "Introduction", Level: 1, Page: 1},
	}
	if pageCount >= 4 {
		outline = append(outline, extract.OutlineNode{Title: "Architecture", Level: 1, Page: 4})
	}
	if pageCount >= 10 {
		outline = append(outline, extract.OutlineNode{Title: "Benchmarks", Level: 1, Page: 10})
	}
	if pageCount >= 15 {
		outline = append(outline, extract.OutlineNode{Title: "References", Level: 1, Page: pageCount})
	}
	for i := 0; i < pageCount; i++ {
		p := i + 1
		heading := ""
		switch p {
		case 1:
			heading = "# Introduction\n\n"
		case 4:
			heading = "# Architecture\n\n"
		case 6:
			heading = "## Details\n\n"
		case 10:
			heading = "# Benchmarks\n\n"
		case pageCount:
			if pageCount >= 15 {
				heading = "# References\n\n"
			}
		}
		reason, isComplex := complexPages[p]
		pages[i] = extract.ExtractedPage{
			PageNum:          p,
			PageLabel:        fmt.Sprintf("%d", p),
			Text:             fmt.Sprintf("%sUnique content for %s on physical page %d with marker_page_%03d and shared_pdf_term. %s", heading, title, p, p, strings.Repeat(fmt.Sprintf("detail_p%03d ", p), 28)),
			Complex:          isComplex,
			ComplexityReason: reason,
			BBoxes: []extract.BBox{
				{Page: p, X0: 0.1, Y0: 0.1, X1: 0.9, Y1: 0.85, Kind: "text"},
			},
		}
	}
	return &extract.ExtractedDoc{
		Title:             title,
		Author:            author,
		PageCount:         pageCount,
		ExtractorVersion:  "liteparse-mock-v1",
		ExtractionQuality: "liteparse",
		ComplexPageCount:  len(complexPages),
		Outline:           outline,
		Pages:             pages,
	}
}

func TestPDFSearchFormattingFiltersOutlinesAndZeroClonePack(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()

	// Write a code file + two PDFs into the same directory.
	if err := os.WriteFile(filepath.Join(corpusDir, "helper.go"), []byte("package demo\n\nfunc CodeHelper() string { return \"code_parity_token shared_pdf_term\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha.pdf", "beta.pdf"} {
		if err := os.WriteFile(filepath.Join(corpusDir, name), []byte("%PDF-1.7\n%"+name+"\n%%EOF\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "pdf-search-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	// Use smaller chunk size so each page maps to distinct chunks for crisp page testing.
	cfg.PDFChunkSizeRunes = 350
	cfg.PDFChunkOverlapRunes = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"alpha.pdf": buildTestMultiPagePDFDoc("Alpha Systems Paper", "Donald Knuth", 16, map[int]string{
				3:  "dense_diagram",
				12: "scanned",
			}),
			"beta.pdf": buildTestMultiPagePDFDoc("Beta Storage Paper", "Barbara Liskov", 6, nil),
		},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Code-hit parity: searching a code token emits ZERO PDF fields on Hit JSON.
	codeResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:        "code_parity_token",
		ResponseMode: search.ResponseModeLocations,
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("SearchCode code parity: %v", err)
	}
	if len(codeResp.Hits) != 1 || codeResp.Hits[0].Path != "helper.go" {
		t.Fatalf("expected 1 helper.go hit, got %+v", codeResp.Hits)
	}
	codeHitJSON, err := json.Marshal(codeResp.Hits[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, pdfKey := range []string{"start_page", "end_page", "page_label", "bbox", "doc_title", "media_kind", "is_references", "author"} {
		if strings.Contains(string(codeHitJSON), `"`+pdfKey+`"`) {
			t.Fatalf("code hit must omit PDF key %q, got: %s", pdfKey, string(codeHitJSON))
		}
	}

	// 2. PDF hit formatting in locations and passage modes includes page citations & TOC breadcrumbs.
	for _, mode := range []string{search.ResponseModeLocations, search.ResponseModePassage} {
		pdfResp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:        "marker_page_004",
			ResponseMode: mode,
			TopK:         5,
		})
		if err != nil {
			t.Fatalf("SearchCode mode=%s: %v", mode, err)
		}
		if len(pdfResp.Hits) == 0 {
			t.Fatalf("expected hits for marker_page_004 in mode=%s", mode)
		}
		var alphaHit *search.Hit
		for i := range pdfResp.Hits {
			if pdfResp.Hits[i].Path == "alpha.pdf" {
				alphaHit = &pdfResp.Hits[i]
				break
			}
		}
		if alphaHit == nil {
			t.Fatalf("expected alpha.pdf hit in mode=%s, got %+v", mode, pdfResp.Hits)
		}
		if alphaHit.StartPage != 4 || alphaHit.MediaKind != "pdf" || alphaHit.DocTitle != "Alpha Systems Paper" || alphaHit.Author != "Donald Knuth" {
			t.Fatalf("mode=%s unexpected PDF hit metadata: %+v", mode, alphaHit)
		}
		if alphaHit.BBox == nil || alphaHit.BBox.Page != 4 {
			t.Fatalf("mode=%s expected BBox on page 4, got %+v", mode, alphaHit.BBox)
		}
		textField := alphaHit.MatchExcerpt
		if mode == search.ResponseModePassage {
			textField = alphaHit.Passage
		}
		if !strings.Contains(textField, "p.4") || !strings.Contains(textField, "Architecture") {
			t.Fatalf("mode=%s expected page citation and TOC heading in %q", mode, textField)
		}
	}

	// 3. Author, PageMin, PageMax filters in SearchCode and SearchUnified.
	knuthResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:  "shared_pdf_term",
		Author: "knuth",
		TopK:   10,
	})
	if err != nil {
		t.Fatalf("SearchCode author filter: %v", err)
	}
	if len(knuthResp.Hits) == 0 {
		t.Fatalf("expected hits for author=knuth")
	}
	for _, h := range knuthResp.Hits {
		if h.Path != "alpha.pdf" {
			t.Fatalf("author=knuth leaked non-matching hit: %+v", h)
		}
	}

	pageResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:            "shared_pdf_term",
		Author:           "knuth",
		PageMin:          10,
		PageMax:          12,
		MaxChunksPerFile: 10,
		TopK:             10,
	})
	if err != nil {
		t.Fatalf("SearchCode page range filter: %v", err)
	}
	if len(pageResp.Hits) == 0 {
		t.Fatalf("expected hits in pages 10..12")
	}
	for _, h := range pageResp.Hits {
		if h.StartPage > 12 || max(h.EndPage, h.StartPage) < 10 {
			t.Fatalf("hit outside [10,12]: %+v", h)
		}
	}

	uniResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "shared_pdf_term",
		Author:  "liskov",
		PageMin: 2,
		PageMax: 3,
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchUnified author+page filter: %v", err)
	}
	if len(uniResp.Hits) == 0 {
		t.Fatalf("expected unified hits for liskov pages 2..3")
	}
	for _, h := range uniResp.Hits {
		if h.Path != "beta.pdf" || h.StartPage > 3 || max(h.EndPage, h.StartPage) < 2 {
			t.Fatalf("unexpected unified filtered hit: %+v", h)
		}
	}

	// 3b. Query-less file-list searches honor Author, PageMin, and PageMax filters.
	noAuthorList, err := eng.SearchCode(ctx, search.CodeOptions{
		Ext:    "pdf",
		Author: "nonexistent-author",
		TopK:   10,
	})
	if err != nil {
		t.Fatalf("SearchCode file-list nonexistent author: %v", err)
	}
	if len(noAuthorList.Hits) != 0 {
		t.Fatalf("expected 0 hits for query-less ext=pdf author=nonexistent-author, got %+v", noAuthorList.Hits)
	}

	knuthList, err := eng.SearchCode(ctx, search.CodeOptions{
		Ext:    "pdf",
		Author: "knuth",
		TopK:   10,
	})
	if err != nil {
		t.Fatalf("SearchCode file-list author=knuth: %v", err)
	}
	if len(knuthList.Hits) != 1 || knuthList.Hits[0].Path != "alpha.pdf" {
		t.Fatalf("expected only alpha.pdf for query-less ext=pdf author=knuth, got %+v", knuthList.Hits)
	}

	tooHighPageList, err := eng.SearchCode(ctx, search.CodeOptions{
		Ext:     "pdf",
		PageMin: 20,
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchCode file-list page_min=20: %v", err)
	}
	if len(tooHighPageList.Hits) != 0 {
		t.Fatalf("expected 0 hits for query-less page_min=20 (>16), got %+v", tooHighPageList.Hits)
	}

	// Without ext filter, page_min/page_max still excludes non-PDF code files and shorter PDFs.
	inRangeList, err := eng.SearchCode(ctx, search.CodeOptions{
		PageMin: 10,
		PageMax: 12,
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchCode file-list page_min=10 page_max=12: %v", err)
	}
	if len(inRangeList.Hits) != 1 || inRangeList.Hits[0].Path != "alpha.pdf" {
		t.Fatalf("expected only alpha.pdf (16p) for query-less page_min=10..12 (excluding 6p beta.pdf and code.go), got %+v", inRangeList.Hits)
	}

	// Invalid page bounds fail cleanly on file-list path too.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{
		Ext:     "pdf",
		PageMin: 10,
		PageMax: 5,
	}); err == nil {
		t.Fatalf("expected validation error for query-less page_max < page_min")
	}

	// 4. Outline-only read: O(1) doc_outlines lookup returns Outline, PageCount, ComplexPages, 0 chunks.
	outResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "alpha.pdf",
		Outline: true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions outline: %v", err)
	}
	if outResp.Status != "indexed" || outResp.Outline == nil || outResp.PageCount != 16 || len(outResp.Chunks) != 0 {
		t.Fatalf("unexpected outline-only response: %+v", outResp)
	}
	if len(outResp.ComplexPages) != 2 || outResp.ComplexPages[0] != 3 || outResp.ComplexPages[1] != 12 {
		t.Fatalf("ComplexPages = %v, want [3 12]", outResp.ComplexPages)
	}
	if len(outResp.Outline.Outline) < 3 || len(outResp.Outline.Pages) != 16 {
		t.Fatalf("unexpected outline payload: %+v", outResp.Outline)
	}

	// 5. Smart PDF default: no explicit line/page/chunk/full -> returns Outline + pages 1..2.
	defResp, err := eng.GetFileContextDetailed("alpha.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed smart default: %v", err)
	}
	if defResp.Status != "indexed" || defResp.Outline == nil || defResp.StartPage != 1 || defResp.EndPage != 2 || len(defResp.Chunks) == 0 {
		t.Fatalf("unexpected smart PDF default response: status=%q outline=%v pages=%d..%d chunks=%d", defResp.Status, defResp.Outline != nil, defResp.StartPage, defResp.EndPage, len(defResp.Chunks))
	}
	for _, ch := range defResp.Chunks {
		if ch.StartPage > 2 {
			t.Fatalf("smart PDF default returned page > 2: %+v", ch)
		}
	}

	// 5b. Legacy GetFileContext(path, -1, 0, 0) preserves full-chunk retrieval without smart-default truncation.
	legacyChunks, err := eng.GetFileContext("alpha.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("legacy GetFileContext full PDF: %v", err)
	}
	maxLegacyPage := 0
	for _, ch := range legacyChunks {
		if ch.EndPage > maxLegacyPage {
			maxLegacyPage = ch.EndPage
		}
		if ch.StartPage > maxLegacyPage {
			maxLegacyPage = ch.StartPage
		}
	}
	if maxLegacyPage < 16 || len(legacyChunks) <= len(defResp.Chunks) {
		t.Fatalf("expected legacy GetFileContext to return full 16-page PDF chunks, got count=%d (smartDefault=%d) maxPage=%d", len(legacyChunks), len(defResp.Chunks), maxLegacyPage)
	}

	// 6. O(1) page-slice read + 10-page default cap + full=true bypass.
	sliceResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "alpha.pdf",
		StartPage: 4,
		EndPage:   5,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions pages 4..5: %v", err)
	}
	if sliceResp.StartPage != 4 || sliceResp.EndPage != 5 || len(sliceResp.Chunks) == 0 {
		t.Fatalf("unexpected page slice 4..5: %+v", sliceResp)
	}
	joined := ""
	for _, ch := range sliceResp.Chunks {
		joined += ch.Body + "\n"
	}
	if !strings.Contains(joined, "marker_page_004") || !strings.Contains(joined, "marker_page_005") || strings.Contains(joined, "marker_page_006") {
		t.Fatalf("unexpected page slice content:\n%s", joined)
	}

	clampedResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "alpha.pdf",
		StartPage: 1,
		EndPage:   16,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions clamped: %v", err)
	}
	if clampedResp.EndPage != 10 || len(clampedResp.Notes) == 0 {
		t.Fatalf("expected 1..16 clamped to 1..10 with note, got end=%d notes=%v", clampedResp.EndPage, clampedResp.Notes)
	}

	fullPageResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "alpha.pdf",
		StartPage: 1,
		EndPage:   16,
		Full:      true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions full: %v", err)
	}
	if fullPageResp.EndPage != 16 {
		t.Fatalf("expected full=true to return through page 16, got end=%d", fullPageResp.EndPage)
	}

	// 7. Regression tests for review findings:
	// (a) Single-identifier query with PageMin/Author must NOT boost Go symbol defs.
	symFilterResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:   "CodeHelper",
		PageMin: 1,
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("SearchCode single-ident with PageMin: %v", err)
	}
	if len(symFilterResp.Hits) != 0 {
		t.Fatalf("expected 0 hits for Go symbol CodeHelper when PageMin=1, got %+v", symFilterResp.Hits)
	}
	symAuthorResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:  "CodeHelper",
		Author: "knuth",
		TopK:   5,
	})
	if err != nil {
		t.Fatalf("SearchCode single-ident with Author: %v", err)
	}
	if len(symAuthorResp.Hits) != 0 {
		t.Fatalf("expected 0 hits for Go symbol CodeHelper when Author=knuth, got %+v", symAuthorResp.Hits)
	}

	// (b) Outline=true combined with Full=true or StartLine/EndLine preserves Outline, PageCount, ComplexPages.
	outFullResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "alpha.pdf",
		Outline: true,
		Full:    true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions outline+full: %v", err)
	}
	if outFullResp.Outline == nil || outFullResp.PageCount != 16 || len(outFullResp.ComplexPages) != 2 || len(outFullResp.Chunks) == 0 {
		t.Fatalf("outline+full dropped metadata or chunks: outline=%v pages=%d complex=%v chunks=%d", outFullResp.Outline != nil, outFullResp.PageCount, outFullResp.ComplexPages, len(outFullResp.Chunks))
	}
	outLineResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "alpha.pdf",
		Outline:   true,
		StartLine: 1,
		EndLine:   5,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions outline+lines: %v", err)
	}
	if outLineResp.Outline == nil || outLineResp.PageCount != 16 || len(outLineResp.Chunks) == 0 {
		t.Fatalf("outline+lines dropped metadata or chunks: outline=%v pages=%d chunks=%d", outLineResp.Outline != nil, outLineResp.PageCount, len(outLineResp.Chunks))
	}

	// (c) Requesting end_page > PageCount on a 6-page PDF clamps cleanly without spurious 10-page cap note.
	shortRangeResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "beta.pdf",
		StartPage: 1,
		EndPage:   50,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions beta 1..50: %v", err)
	}
	if shortRangeResp.EndPage != 6 || len(shortRangeResp.Notes) != 0 {
		t.Fatalf("expected beta 1..50 clamped to 6 without spurious 10-page cap note, got end=%d notes=%v", shortRangeResp.EndPage, shortRangeResp.Notes)
	}

	// (d) PhraseSearch locations mode prefixes PDF page citation & TOC heading.
	phraseResp, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:       "marker_page_004",
		ResponseMode: search.ResponseModeLocations,
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("PhraseSearch locations PDF: %v", err)
	}
	if len(phraseResp.Hits) == 0 || !strings.Contains(phraseResp.Hits[0].MatchExcerpt, "p.4") || !strings.Contains(phraseResp.Hits[0].MatchExcerpt, "Architecture") {
		t.Fatalf("expected PhraseSearch locations excerpt with p.4 and Architecture, got %+v", phraseResp.Hits)
	}

	// (e) Invalid ref on PDF outline/page query fails closed instead of silently ignoring ref.
	if _, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "alpha.pdf",
		Ref:     "nonexistent-ref-xyz",
		Outline: true,
	}); err == nil {
		t.Fatalf("expected invalid ref error on PDF outline query")
	}

	// 8. Zero-clone --pack read: delete raw PDFs from disk AND open store in repo-less ReadOnlyPackConfig!
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(corpusDir, "alpha.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(corpusDir, "beta.pdf")); err != nil {
		t.Fatal(err)
	}

	packCfg := config.ReadOnlyPackConfig(cfg.DataDir, "demo/corpus", "pack-v1")
	packStore, err := store.Open(packCfg, true)
	if err != nil {
		t.Fatalf("store.Open ReadOnlyPackConfig: %v", err)
	}
	defer packStore.Close()
	packEng := search.NewEngine(packStore)

	packOut, err := packEng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "alpha.pdf",
		Outline: true,
	})
	if err != nil || packOut.Status != "indexed" || packOut.Outline == nil || packOut.PageCount != 16 {
		t.Fatalf("zero-clone --pack outline failed: resp=%+v err=%v", packOut, err)
	}
	packSlice, err := packEng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "alpha.pdf",
		StartPage: 10,
		EndPage:   11,
	})
	if err != nil || packSlice.Status != "indexed" || len(packSlice.Chunks) == 0 {
		t.Fatalf("zero-clone --pack page slice failed: resp=%+v err=%v", packSlice, err)
	}
	packBody := ""
	for _, ch := range packSlice.Chunks {
		packBody += ch.Body + "\n"
	}
	if !strings.Contains(packBody, "marker_page_010") || !strings.Contains(packBody, "marker_page_011") {
		t.Fatalf("zero-clone --pack page slice missing expected text:\n%s", packBody)
	}
}

func TestPDFGetFileContextHonorsCommitRef(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, "doc.pdf"), []byte("%PDF-1.7\n%doc.pdf v1\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "code.go"), []byte("package p\nfunc Unchanged() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "v1")
	sha1 := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "doc.pdf"), []byte("%PDF-1.7\n%doc.pdf v2\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "doc.pdf")
	runGit("commit", "-m", "v2")
	sha2 := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "git-pdf-ref-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"doc.pdf": buildTestMultiPagePDFDoc("Versioned Doc", "Author", 4, nil),
		},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatal(err)
	}
	eng := search.NewEngine(st)

	// 1. Exact indexed HEAD ref succeeds and stamps VerifiedCommit == sha2.
	headResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "doc.pdf",
		Ref:     sha2,
		Outline: true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions at indexed HEAD: %v", err)
	}
	if headResp.Outline == nil || headResp.Snapshot == nil || headResp.Snapshot.VerifiedCommit != sha2 {
		t.Fatalf("expected verified HEAD outline snapshot, got %+v", headResp)
	}

	// 2. Historical ref where doc.pdf differs fails closed instead of silently serving HEAD outline/pages!
	if _, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "doc.pdf",
		Ref:       sha1,
		StartPage: 1,
		EndPage:   2,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") {
		t.Fatalf("expected fail-closed error for modified PDF at historical ref %s, got %v", sha1, err)
	}

	// 3. Retained/mismatched PDF SHA-256 in RepoFilesMeta fails closed even when ref == indexed HEAD!
	metaKey := []byte(store.EncodeParentID("doc.pdf"))
	rawMeta, err := doccodec.GetJSON(st.RepoFilesMeta, metaKey)
	if err != nil || len(rawMeta) == 0 {
		t.Fatalf("read RepoFilesMeta for doc.pdf: len=%d err=%v", len(rawMeta), err)
	}
	var metaObj map[string]any
	if err := json.Unmarshal(rawMeta, &metaObj); err != nil {
		t.Fatalf("unmarshal RepoFilesMeta: %v", err)
	}
	metaObj["sha256"] = strings.Repeat("a", 64)
	patchedMeta, err := json.Marshal(metaObj)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := doccodec.UpdateJSON(st.RepoFilesMeta, metaKey, patchedMeta); err != nil {
		t.Fatalf("update RepoFilesMeta sha256: %v", err)
	}
	if _, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "doc.pdf",
		Ref:     sha2,
		Outline: true,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") || !strings.Contains(err.Error(), "does not match commit") {
		t.Fatalf("expected fail-closed SHA-256 mismatch error at HEAD ref %s, got %v", sha2, err)
	}
	if _, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "doc.pdf",
		Ref:       sha2,
		StartPage: 1,
		EndPage:   2,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") {
		t.Fatalf("expected fail-closed SHA-256 mismatch error on page slice at HEAD ref %s, got %v", sha2, err)
	}

	// 4. Missing RepoFilesMeta entry also fails closed when verifying commit-pinned PDF.
	if err := st.RepoFilesMeta.Delete(metaKey); err != nil {
		t.Fatalf("delete RepoFilesMeta: %v", err)
	}
	if _, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "doc.pdf",
		Ref:     sha2,
		Outline: true,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") {
		t.Fatalf("expected fail-closed error when RepoFilesMeta is missing at ref %s, got %v", sha2, err)
	}
}

func TestCommitPinnedRefSearchWithPDFFiltersFailsClosedOnChangedPDF(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, "alpha.pdf"), []byte("%PDF-1.7\n%alpha.pdf v1\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "code.go"), []byte("package p\n// shared_pdf_term\nfunc V1() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "c1")
	sha1 := runGit("rev-parse", "HEAD")

	// Commit 2 modifies alpha.pdf.
	if err := os.WriteFile(filepath.Join(repoDir, "alpha.pdf"), []byte("%PDF-1.7\n%alpha.pdf v2\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "alpha.pdf")
	runGit("commit", "-m", "c2-pdf-change")
	sha2 := runGit("rev-parse", "HEAD")

	// Commit 3 modifies only code.go (alpha.pdf unchanged between sha2 and sha3).
	if err := os.WriteFile(filepath.Join(repoDir, "code.go"), []byte("package p\n// shared_pdf_term\nfunc V2() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "code.go")
	runGit("commit", "-m", "c3-code-only-change")
	sha3 := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "git-pdf-filter-ref-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"alpha.pdf": buildTestMultiPagePDFDoc("Alpha Paper", "Donald Knuth", 4, nil),
		},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatal(err)
	}
	eng := search.NewEngine(st)

	// 1. Querying ref=sha1 (where alpha.pdf changed relative to indexed sha3) with Author or PageMin MUST fail closed.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:  "shared_pdf_term",
		Ref:    sha1,
		Author: "knuth",
		TopK:   10,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") || !strings.Contains(err.Error(), "alpha.pdf") {
		t.Fatalf("expected fail-closed error in SearchCode when PDF changed at ref %s, got %v", sha1, err)
	}
	if _, err := eng.SearchCode(ctx, search.CodeOptions{
		Ext:    "pdf",
		Ref:    sha1,
		Author: "knuth",
		TopK:   10,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") || !strings.Contains(err.Error(), "alpha.pdf") {
		t.Fatalf("expected fail-closed error in query-less SearchCode file-list when PDF changed at ref %s, got %v", sha1, err)
	}
	if _, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "shared_pdf_term",
		Ref:     sha1,
		PageMin: 2,
		TopK:    10,
	}); err == nil || !strings.Contains(err.Error(), "failed closed") || !strings.Contains(err.Error(), "alpha.pdf") {
		t.Fatalf("expected fail-closed error in SearchUnified when PDF changed at ref %s, got %v", sha1, err)
	}

	// 2. Querying ref=sha2 (where ONLY code.go changed, NO PDF changed) with Author/PageMin succeeds cleanly!
	codeRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:   "shared_pdf_term",
		Ref:     sha2,
		Author:  "knuth",
		PageMin: 2,
		PageMax: 3,
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchCode at ref %s with unchanged PDFs failed: %v", sha2, err)
	}
	if len(codeRes.Hits) == 0 || codeRes.Snapshot == nil || codeRes.Snapshot.VerifiedCommit != sha2 {
		t.Fatalf("expected verified hits for alpha.pdf at sha2 (base=%s), got hits=%d snap=%+v", sha3, len(codeRes.Hits), codeRes.Snapshot)
	}
	for _, h := range codeRes.Hits {
		if h.Path != "alpha.pdf" || h.StartPage > 3 || max(h.EndPage, h.StartPage) < 2 {
			t.Fatalf("unexpected hit in code-only-diff ref search: %+v", h)
		}
	}

	uniRes, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "shared_pdf_term",
		Ref:     sha2,
		Author:  "knuth",
		PageMin: 2,
		PageMax: 3,
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchUnified at ref %s with unchanged PDFs failed: %v", sha2, err)
	}
	if len(uniRes.Hits) == 0 || uniRes.Snapshot == nil || uniRes.Snapshot.VerifiedCommit != sha2 {
		t.Fatalf("expected verified unified hits at sha2, got hits=%d snap=%+v", len(uniRes.Hits), uniRes.Snapshot)
	}
}

func TestSearchUnifiedPageFilterExcludesGitHubEvenWithExplicitSources(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corpusDir, "paper.pdf"), []byte("%PDF-1.7\n%paper.pdf\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "unified-page-filter-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.PDFChunkSizeRunes = 350
	cfg.PDFChunkOverlapRunes = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"paper.pdf": buildTestMultiPagePDFDoc("Page Filter Paper", "Ada", 4, nil),
		},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatal(err)
	}
	// Seed a GitHub issue containing the same search token ("shared_pdf_term").
	issueDoc := []byte(`{"id":"issue:42#0","title":"Issue discussing shared_pdf_term","body":"GitHub issue body with shared_pdf_term","chunk_parent":"issue:42","chunk_ordinal":0,"chunk_kind":"chunk","meta":{"kind":"issue","number":42,"state":"open","author":"octocat","is_bot":false,"url":"https://github.com/demo/repo/issues/42","chunk_count":1,"updated_at":1700000000}}`)
	if _, err := doccodec.UpsertJSON(st.GHItems, []byte("issue:42#0"), issueDoc); err != nil {
		t.Fatalf("seed gh_items: %v", err)
	}

	eng := search.NewEngine(st)

	// Without page_min, explicit sources=["repo","issues"] returns the GitHub issue hit.
	unfiltered, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "shared_pdf_term",
		Sources: []string{"repo", "issues"},
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchUnified unfiltered: %v", err)
	}
	sawIssue := false
	for _, h := range unfiltered.Hits {
		if h.Source == "issue" {
			sawIssue = true
		}
	}
	if !sawIssue {
		t.Fatalf("expected unfiltered unified search to include seeded GitHub issue, got %+v", unfiltered.Hits)
	}

	// With PageMin=2 and explicit sources=["repo","issues"], GitHub issue hits MUST be excluded.
	filtered, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "shared_pdf_term",
		Sources: []string{"repo", "issues"},
		PageMin: 2,
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchUnified page_min with explicit sources: %v", err)
	}
	if len(filtered.Hits) == 0 {
		t.Fatalf("expected matching PDF hits for PageMin=2")
	}
	for _, h := range filtered.Hits {
		if h.Source != "repo" || h.Path != "paper.pdf" || max(h.EndPage, h.StartPage) < 2 {
			t.Fatalf("non-PDF or out-of-range hit leaked into PageMin=2 unified search: %+v", h)
		}
	}
}

func TestPDFSearchIsReferencesDownWeightingAndExplicitBypass(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(corpusDir, "paper.pdf"), []byte("%PDF-1.7\n%paper.pdf\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "solver.go"), []byte("package solver\n\nfunc SolveCodeOnlyToken() string { return \"code_only_regression_guard\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Construct a realistic bibliography-collision PDF:
	// - Page 2 (main body) discusses "kontsevich genus expansion" once with surrounding prose.
	// - Pages 8 & 9 (# References) repeat "kontsevich genus expansion" heavily across two distinct chunks,
	//   so raw BM25F scores BOTH bibliography chunks higher than the main-body chunk.
	doc := &extract.ExtractedDoc{
		Title:            "Matrix Models and Genus Expansion",
		Author:           "C. Itzykson and J.-B. Zuber",
		PageCount:        9,
		ExtractorVersion: "liteparse-mock-v1",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text:    "Abstract\n\nWe study algebraic aspects of matrix integrals and moduli space curves.",
			},
			{
				PageNum: 2,
				Text:    "1. Genus Expansion\n\nIn this section we derive the kontsevich genus expansion and preference schedule for intersection numbers over moduli space.",
			},
			{
				PageNum: 8,
				Text:    "References\n\n[1] Kontsevich genus expansion: kontsevich genus expansion in 2D gravity, preference notes, 1991.\n[2] Kazakov, kontsevich genus expansion and kontsevich genus expansion matrix models, 1990.\n[3] Witten, kontsevich genus expansion over moduli space, 1991.",
			},
			{
				PageNum: 9,
				Text:    "[4] Brezin, kontsevich genus expansion and kontsevich genus expansion scaling, preference review, 1990.\n[5] Gross and Migdal, kontsevich genus expansion in non-perturbative gravity, 1990.\n[6] Douglas and Shenker, kontsevich genus expansion strings, 1990.",
			},
		},
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "pdf-refs-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.PDFChunkSizeRunes = 320
	cfg.PDFChunkOverlapRunes = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{"paper.pdf": doc},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Default query without "references": main-body prose (page 2, IsReferences=false)
	// must rank #1 above BOTH higher-TF bibliography chunks under MaxChunksPerFile=2.
	for _, explain := range []bool{false, true} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:            "kontsevich genus expansion",
			TopK:             5,
			MaxChunksPerFile: 2,
			Explain:          explain,
		})
		if err != nil {
			t.Fatalf("SearchCode(explain=%v): %v", explain, err)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("SearchCode(explain=%v): expected hits", explain)
		}
		if resp.Hits[0].StartPage != 2 || resp.Hits[0].IsReferences {
			t.Fatalf("SearchCode(explain=%v): expected main-body page 2 at rank 1, got page=%d is_refs=%v score=%f hits=%+v",
				explain, resp.Hits[0].StartPage, resp.Hits[0].IsReferences, resp.Hits[0].Score, resp.Hits)
		}
	}

	// 2. SearchUnified delegates to SearchCode and must also rank main-body page 2 at rank 1.
	uniResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query: "kontsevich genus expansion",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchUnified: %v", err)
	}
	if len(uniResp.Hits) == 0 || uniResp.Hits[0].StartPage != 2 || uniResp.Hits[0].IsReferences {
		t.Fatalf("SearchUnified: expected main-body page 2 at rank 1, got %+v", uniResp.Hits)
	}

	// 3. Whole-word boundary check: "preference" contains substring "reference" but MUST NOT bypass penalty!
	prefResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:            "preference kontsevich genus expansion",
		TopK:             5,
		MaxChunksPerFile: 2,
	})
	if err != nil {
		t.Fatalf("SearchCode(preference): %v", err)
	}
	if len(prefResp.Hits) == 0 || prefResp.Hits[0].StartPage != 2 || prefResp.Hits[0].IsReferences {
		t.Fatalf("SearchCode(preference): substring 'reference' in 'preference' must not bypass penalty, got %+v", prefResp.Hits)
	}

	// 4. Explicit bibliography/references/citation queries MUST bypass the penalty.
	for _, q := range []string{
		"references kontsevich genus expansion",
		"bibliography kontsevich genus expansion",
		"citation kontsevich genus expansion",
	} {
		refResp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:            q,
			TopK:             5,
			MaxChunksPerFile: 2,
		})
		if err != nil {
			t.Fatalf("SearchCode(%q): %v", q, err)
		}
		if len(refResp.Hits) == 0 || !refResp.Hits[0].IsReferences {
			t.Fatalf("SearchCode(%q): explicit reference query should NOT penalize bibliography hits, got top=%+v", q, refResp.Hits)
		}
	}

	// 5. Code search parity check: solver.go still ranks #1 cleanly with zero PDF fields.
	codeResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "code_only_regression_guard",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode(code parity): %v", err)
	}
	if len(codeResp.Hits) != 1 || codeResp.Hits[0].Path != "solver.go" || codeResp.Hits[0].IsReferences {
		t.Fatalf("unexpected code parity hit: %+v", codeResp.Hits)
	}

	// 6. Zero-clone --pack (ReadOnlyPackConfig) preserves is_references down-weighting via persisted sync state.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	packCfg := config.ReadOnlyPackConfig(cfg.DataDir, "demo/refs-corpus", "pack-v1")
	packStore, err := store.Open(packCfg, true)
	if err != nil {
		t.Fatalf("store.Open ReadOnlyPackConfig: %v", err)
	}
	defer packStore.Close()
	packEng := search.NewEngine(packStore)
	packResp, err := packEng.SearchCode(ctx, search.CodeOptions{
		Query:            "kontsevich genus expansion",
		TopK:             5,
		MaxChunksPerFile: 2,
	})
	if err != nil {
		t.Fatalf("pack SearchCode: %v", err)
	}
	if len(packResp.Hits) == 0 || packResp.Hits[0].StartPage != 2 || packResp.Hits[0].IsReferences {
		t.Fatalf("pack SearchCode: expected main-body page 2 at rank 1, got %+v", packResp.Hits)
	}
}

func TestPDFSearchDeferredRefCollapseNoStarvationAndOverlayParity(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()

	// Create 8 PDFs: 3 PDFs each have 6 high-TF bibliography chunks + 1 main-body chunk,
	// and 5 PDFs each have 1 main-body chunk. With TopK=6, MaxChunksPerFile=1, DedupeContent=false,
	// proportional overfetch must prevent the 3x6=18 bibliography hits from starving surviving files.
	docs := make(map[string]*extract.ExtractedDoc, 8)
	for i := 1; i <= 8; i++ {
		name := fmt.Sprintf("doc%d.pdf", i)
		if err := os.WriteFile(filepath.Join(corpusDir, name), []byte("%PDF-1.7\n%"+name+"\n%%EOF\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pages := []extract.ExtractedPage{
			{
				PageNum: 1,
				Text:    fmt.Sprintf("1. Main Result\n\nDocument %d establishes starvation_guard_token for distributed consensus.", i),
			},
		}
		if i <= 3 {
			// 5 distinct bibliography chunks per PDF (each <= PDFChunkSizeRunes) that all score
			// higher raw BM25F than page 1, leaving room in expanded hybridMaxPerParent=6 for page 1.
			for r := 1; r <= 5; r++ {
				hdr := ""
				if r == 1 {
					hdr = "References\n\n"
				}
				pages = append(pages, extract.ExtractedPage{
					PageNum: r + 1,
					Text: fmt.Sprintf("%s[%d] A. Author et al., starvation_guard_token starvation_guard_token, Proc. %d.\n[%d] B. Author et al., starvation_guard_token starvation_guard_token, 202%d.\n[%d] C. Author et al., starvation_guard_token, 202%d.",
						hdr, r*3-2, 2010+r, r*3-1, r%5, r*3, r%5),
				})
			}
		}
		docs[name] = &extract.ExtractedDoc{
			Title:            fmt.Sprintf("Consensus Paper %d", i),
			PageCount:        len(pages),
			ExtractorVersion: "liteparse-mock-v1",
			Pages:            pages,
		}
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "pdf-starvation-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.PDFChunkSizeRunes = 300
	cfg.PDFChunkOverlapRunes = 1

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: multiPDFMockExtractor{docs: docs}}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)
	noDedupe := false

	// 1. TopK=6, MaxChunksPerFile=1, DedupeContent=false must return 6 distinct non-reference PDFs.
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:            "starvation_guard_token",
		TopK:             6,
		MaxChunksPerFile: 1,
		DedupeContent:    &noDedupe,
	})
	if err != nil {
		t.Fatalf("SearchCode(TopK=6, MaxChunksPerFile=1): %v", err)
	}
	if len(resp.Hits) != 6 {
		t.Fatalf("expected 6 distinct PDFs without starvation, got %d: %+v", len(resp.Hits), resp.Hits)
	}
	seenPaths := make(map[string]bool, 6)
	for _, h := range resp.Hits {
		if h.IsReferences {
			t.Fatalf("expected non-reference main-body hit, got bibliography hit: %+v", h)
		}
		if seenPaths[h.Path] {
			t.Fatalf("duplicate path %q under MaxChunksPerFile=1: %+v", h.Path, resp.Hits)
		}
		seenPaths[h.Path] = true
	}

	// 2. Tiny TopK=1, MaxChunksPerFile=1, DedupeContent=false must still rank main-body prose #1.
	resp1, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:            "starvation_guard_token",
		TopK:             1,
		MaxChunksPerFile: 1,
		DedupeContent:    &noDedupe,
	})
	if err != nil {
		t.Fatalf("SearchCode(TopK=1, MaxChunksPerFile=1): %v", err)
	}
	if len(resp1.Hits) != 1 || resp1.Hits[0].IsReferences || resp1.Hits[0].StartPage != 1 {
		t.Fatalf("expected non-reference page 1 at rank 1 for TopK=1, got %+v", resp1.Hits)
	}

	// 3. Non-fast-path commit-overlay search (dirty non-PDF file on HEAD) preserves
	// is_references down-weighting & deferred parent collapse for indexed PDFs.
	gitDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", gitDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(gitDir, "doc1.pdf"), []byte("%PDF-1.7\n%doc1.pdf\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "notes.txt"), []byte("baseline note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	gitCfg, err := config.DefaultConfig(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	gitCfg.DataDir = filepath.Join(t.TempDir(), "pdf-overlay-refs-db")
	gitCfg.DisableGitHub = true
	gitCfg.SetIndexPDFs(true)
	gitCfg.PDFChunkSizeRunes = 300
	gitCfg.PDFChunkOverlapRunes = 1
	gitSt, err := store.Open(gitCfg, false)
	if err != nil {
		t.Fatalf("store.Open git: %v", err)
	}
	defer gitSt.Close()
	if _, err := ingest.SyncRepo(ctx, gitSt, ingest.RepoSyncOptions{PDFExtractor: multiPDFMockExtractor{docs: map[string]*extract.ExtractedDoc{"doc1.pdf": docs["doc1.pdf"]}}}); err != nil {
		t.Fatalf("SyncRepo git: %v", err)
	}
	// Make a second commit modifying only notes.txt so Ref="HEAD" triggers non-fast-path overlay search.
	if err := os.WriteFile(filepath.Join(gitDir, "notes.txt"), []byte("updated unrelated note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "notes.txt")
	runGit("commit", "-m", "update notes")

	gitEng := search.NewEngine(gitSt)
	for _, explain := range []bool{false, true} {
		ovResp, err := gitEng.SearchCode(ctx, search.CodeOptions{
			Query:            "starvation_guard_token",
			Ref:              "HEAD",
			TopK:             3,
			MaxChunksPerFile: 1,
			DedupeContent:    &noDedupe,
			Explain:          explain,
		})
		if err != nil {
			t.Fatalf("overlay SearchCode(Ref=HEAD, explain=%v): %v", explain, err)
		}
		if len(ovResp.Hits) == 0 || ovResp.Hits[0].IsReferences || ovResp.Hits[0].StartPage != 1 {
			t.Fatalf("overlay SearchCode(Ref=HEAD, explain=%v): expected main-body page 1 at rank 1, got %+v", explain, ovResp.Hits)
		}
	}
}

func TestPDFOverlayMaskedPathsOverfetchAccountsForExpandedCap(t *testing.T) {
	ctx := context.Background()
	gitDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", gitDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")

	// Create 10 markdown files each producing 6 high-TF chunks matching our query token,
	// plus 1 unchanged PDF with a single lower-TF match.
	var maskedFiles []string
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("masked_%02d.md", i)
		maskedFiles = append(maskedFiles, name)
		var b strings.Builder
		for c := 1; c <= 6; c++ {
			fmt.Fprintf(&b, "# Section %d.%d\n\n", i, c)
			b.WriteString(strings.Repeat("overlay_mask_budget_token ", 25))
			b.WriteString("\n\n")
		}
		if err := os.WriteFile(filepath.Join(gitDir, name), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "survivor.pdf"), []byte("%PDF-1.7\n%survivor.pdf\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial with 10 masked files and 1 survivor pdf")

	cfg, err := config.DefaultConfig(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "pdf-overlay-mask-budget-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.ChunkSizeRunes = 400
	cfg.ChunkOverlapRunes = 1
	cfg.PDFChunkSizeRunes = 400
	cfg.PDFChunkOverlapRunes = 1

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"survivor.pdf": {
				Title:            "Survivor Paper",
				PageCount:        1,
				ExtractorVersion: "liteparse-v2.21.5",
				Pages: []extract.ExtractedPage{
					{
						PageNum: 1,
						Text:    "1 Introduction\n\nThis unchanged PDF mentions overlay_mask_budget_token once in main prose.",
					},
				},
			},
		},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Delete all 10 markdown files in commit 2 so they become ov.MaskedPaths at Ref="HEAD".
	for _, name := range maskedFiles {
		if err := os.Remove(filepath.Join(gitDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-m", "delete 10 masked files")

	eng := search.NewEngine(st)
	noDedupe := false
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:            "overlay_mask_budget_token",
		Ref:              "HEAD",
		TopK:             1,
		MaxChunksPerFile: 1,
		DedupeContent:    &noDedupe,
	})
	if err != nil {
		t.Fatalf("overlay SearchCode: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Path != "survivor.pdf" {
		t.Fatalf("expected unchanged survivor.pdf at rank 1 without starvation by 10x6 masked chunks, got %+v", resp.Hits)
	}
}

func TestExtractCaptionAnchorsAndOutlineSurfacing(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()

	for _, name := range []string{"captions.pdf", "plain.pdf"} {
		if err := os.WriteFile(filepath.Join(corpusDir, name), []byte("%PDF-1.7\n%"+name+"\n%%EOF\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	htmlBody := `<!doctype html>
<html>
<head><title>Storage Engine HTML Guide</title><meta name="author" content="Grace Hopper"></head>
<body>
<h1>Overview</h1>
<p>As shown in Figure 1, copy-on-write avoids in-place mutation.</p>
<figure><img src="cow.png"><figcaption>Copy-on-write page allocation pipeline</figcaption></figure>
<table><caption>Throughput comparison across engines</caption>
<tr><th>Engine</th><th>Ops/sec</th></tr>
<tr><td>TreeDB</td><td>240000</td></tr>
</table>
</body>
</html>`
	if err := os.WriteFile(filepath.Join(corpusDir, "guide.html"), []byte(htmlBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "captions-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.SetIndexRichDocs(true)

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"captions.pdf": {
				Title:            "Distributed Storage Diagrams",
				Author:           "Barbara Liskov",
				PageCount:        3,
				ExtractorVersion: "mock-liteparse-v1",
				Outline: []extract.OutlineNode{
					{Title: "Introduction", Level: 1, Page: 1},
					{Title: "Experiments", Level: 1, Page: 2},
				},
				Pages: []extract.ExtractedPage{
					{
						PageNum: 1,
						Text: "# Introduction\n" +
							"As shown in Figure 2, we evaluate multi-threaded ingestion.\n" +
							"See Table 1 for details on hardware.\n" +
							"Figure 1: System architecture of the TreeDB storage engine\n",
					},
					{
						PageNum: 2,
						Text: "# Experiments\n" +
							"Fig. 2a. Tail latency comparison across write workloads\n" +
							"Table S2: Supplementary ablation metrics\n",
					},
					{
						PageNum: 3,
						Text:    "Figure A.1 — Appendix proof tree for crash recovery\n",
					},
				},
			},
			"plain.pdf": {
				Title:            "Plain Text Memo",
				Author:           "Alan Turing",
				PageCount:        1,
				ExtractorVersion: "mock-liteparse-v1",
				Pages: []extract.ExtractedPage{
					{
						PageNum: 1,
						Text:    "# Summary\nAs shown in Figure 2, no actual captions exist on this page.",
					},
				},
			},
		},
	}

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. PDF with captions: O(1) outline surfaces Captions and emits PDF-only include_image hint.
	pdfOut, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "captions.pdf",
		Outline: true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions captions.pdf outline: %v", err)
	}
	if pdfOut.Status != "indexed" || len(pdfOut.Chunks) != 0 || pdfOut.Outline == nil {
		t.Fatalf("expected O(1) outline-only response for captions.pdf, got %+v", pdfOut)
	}
	if len(pdfOut.Outline.Captions) != 4 {
		t.Fatalf("captions.pdf outline Captions len=%d, want 4: %+v", len(pdfOut.Outline.Captions), pdfOut.Outline.Captions)
	}
	if pdfOut.Outline.Captions[0].Kind != "figure" || pdfOut.Outline.Captions[0].Label != "Figure 1" || pdfOut.Outline.Captions[0].Page != 1 {
		t.Fatalf("unexpected caption[0]: %+v", pdfOut.Outline.Captions[0])
	}
	if pdfOut.Outline.Captions[1].Label != "Figure 2a" || pdfOut.Outline.Captions[1].Page != 2 {
		t.Fatalf("unexpected caption[1]: %+v", pdfOut.Outline.Captions[1])
	}
	if pdfOut.Outline.Captions[2].Kind != "table" || pdfOut.Outline.Captions[2].Label != "Table S2" || pdfOut.Outline.Captions[2].Page != 2 {
		t.Fatalf("unexpected caption[2]: %+v", pdfOut.Outline.Captions[2])
	}
	if pdfOut.Outline.Captions[3].Label != "Figure A.1" || pdfOut.Outline.Captions[3].Page != 3 {
		t.Fatalf("unexpected caption[3]: %+v", pdfOut.Outline.Captions[3])
	}
	pdfNotes := strings.Join(pdfOut.Notes, "\n")
	if !strings.Contains(pdfNotes, "include_image=true") || !strings.Contains(pdfNotes, "start_page=") || !strings.Contains(pdfNotes, "end_page=") {
		t.Fatalf("expected PDF outline response with captions to emit include_image hint in Notes, got %v", pdfOut.Notes)
	}

	// 2. PDF without captions: Captions empty and NO include_image hint emitted.
	plainOut, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "plain.pdf",
		Outline: true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions plain.pdf outline: %v", err)
	}
	if plainOut.Outline == nil || len(plainOut.Outline.Captions) != 0 {
		t.Fatalf("expected 0 captions for plain.pdf, got %+v", plainOut.Outline)
	}
	if strings.Contains(strings.Join(plainOut.Notes, "\n"), "include_image") {
		t.Fatalf("plain.pdf without captions must NOT emit include_image hint, got %v", plainOut.Notes)
	}

	// 3. Non-PDF rich doc (guide.html): Captions surfaced in O(1) outline, NEVER emits include_image hint!
	htmlOut, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "guide.html",
		Outline: true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions guide.html outline: %v", err)
	}
	if htmlOut.Status != "indexed" || len(htmlOut.Chunks) != 0 || htmlOut.Outline == nil {
		t.Fatalf("expected O(1) outline-only response for guide.html, got %+v", htmlOut)
	}
	if len(htmlOut.Outline.Captions) != 2 {
		t.Fatalf("guide.html outline Captions len=%d, want 2: %+v", len(htmlOut.Outline.Captions), htmlOut.Outline.Captions)
	}
	if htmlOut.Outline.Captions[0].Kind != "figure" || !strings.Contains(htmlOut.Outline.Captions[0].Text, "Copy-on-write page allocation pipeline") {
		t.Fatalf("unexpected guide.html caption[0]: %+v", htmlOut.Outline.Captions[0])
	}
	if htmlOut.Outline.Captions[1].Kind != "table" || !strings.Contains(htmlOut.Outline.Captions[1].Text, "Throughput comparison across engines") {
		t.Fatalf("unexpected guide.html caption[1]: %+v", htmlOut.Outline.Captions[1])
	}
	if strings.Contains(strings.Join(htmlOut.Notes, "\n"), "include_image") {
		t.Fatalf("non-PDF rich doc guide.html must NEVER emit include_image hint, got %v", htmlOut.Notes)
	}

	// 4. Raw chunk Body fetched via page slice never contains injected Captions: header.
	sliceResp, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:      "captions.pdf",
		StartPage: 1,
		EndPage:   2,
	})
	if err != nil || len(sliceResp.Chunks) == 0 {
		t.Fatalf("GetFileContextWithOptions captions.pdf pages 1..2: err=%v chunks=%d", err, len(sliceResp.Chunks))
	}
	for _, ch := range sliceResp.Chunks {
		if strings.Contains(ch.Body, "Captions: ") {
			t.Fatalf("stored chunk Body must never contain injected Captions header:\n%s", ch.Body)
		}
	}

	// 5. Verify synced fingerprint uses |pdf:v3: and preserves |pdf: for hasIndexedPDFs().
	syncRec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState(repo): ok=%v err=%v", ok, err)
	}
	if !strings.Contains(syncRec.ChunkConfigFingerprint, "|pdf:v3:") {
		t.Fatalf("expected ChunkConfigFingerprint to contain |pdf:v3:, got %q", syncRec.ChunkConfigFingerprint)
	}

	// 6. Legacy doc_outlines JSON without "captions" decodes cleanly with zero hints.
	legacyRaw := []byte(`{"path":"legacy.pdf","doc_title":"Legacy Paper","page_count":1,"pages":[{"page_num":1,"chunk_ids":["c0"]}]}`)
	if _, err := doccodec.UpsertJSON(st.DocOutlines, []byte(store.EncodeParentID("legacy.pdf")), legacyRaw); err != nil {
		t.Fatalf("UpsertJSON legacy doc_outline: %v", err)
	}
	legacyOut, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
		Path:    "legacy.pdf",
		Outline: true,
	})
	if err != nil {
		t.Fatalf("GetFileContextWithOptions legacy.pdf outline: %v", err)
	}
	if legacyOut.Outline == nil || legacyOut.Outline.DocTitle != "Legacy Paper" || len(legacyOut.Outline.Captions) != 0 {
		t.Fatalf("unexpected legacy outline response: %+v", legacyOut)
	}
	if strings.Contains(strings.Join(legacyOut.Notes, "\n"), "include_image") {
		t.Fatalf("legacy.pdf without captions must NOT emit include_image hint, got %v", legacyOut.Notes)
	}
}

func BenchmarkPDFGetFileContextPageSliceVsFull(b *testing.B) {
	ctx := context.Background()
	corpusDir := b.TempDir()
	if err := os.WriteFile(filepath.Join(corpusDir, "spec200.pdf"), []byte("%PDF-1.7\n%spec200.pdf\n%%EOF\n"), 0o644); err != nil {
		b.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = filepath.Join(b.TempDir(), "bench-pdf-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.PDFChunkSizeRunes = 400
	cfg.PDFChunkOverlapRunes = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	ext := multiPDFMockExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"spec200.pdf": buildTestMultiPagePDFDoc("200-Page RFC Spec", "IETF", 200, map[int]string{15: "table"}),
		},
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		b.Fatal(err)
	}
	eng := search.NewEngine(st)

	b.Run("o1_doc_outlines_pages_100_102", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
				Path:      "spec200.pdf",
				StartPage: 100,
				EndPage:   102,
			})
			if err != nil || len(res.Chunks) == 0 {
				b.Fatalf("page slice failed: len=%d err=%v", len(res.Chunks), err)
			}
		}
	})

	b.Run("o1_doc_outlines_only", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
				Path:    "spec200.pdf",
				Outline: true,
			})
			if err != nil || res.Outline == nil {
				b.Fatalf("outline failed: err=%v", err)
			}
		}
	})

	b.Run("full_doc_scan_200p", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.GetFileContextWithOptions(ctx, search.FileContextOptions{
				Path: "spec200.pdf",
				Full: true,
			})
			if err != nil || len(res.Chunks) == 0 {
				b.Fatalf("full scan failed: len=%d err=%v", len(res.Chunks), err)
			}
		}
	})
}
