package ingest_test

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/ingest/extract"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func buildIngestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

type countingRichDocExtractor struct {
	inner extract.PDFExtractor
	calls atomic.Int64
}

func (c *countingRichDocExtractor) Name() string    { return c.inner.Name() }
func (c *countingRichDocExtractor) Version() string { return c.inner.Version() }
func (c *countingRichDocExtractor) Extract(ctx context.Context, p string, opts extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	c.calls.Add(1)
	return c.inner.Extract(ctx, p, opts)
}

func writeAllRichDocFixtures(t *testing.T, dir string) {
	t.Helper()
	// 1. .docx
	docxBytes := buildIngestZip(t, map[string]string{
		"docProps/core.xml": `<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Storage Spec</dc:title><dc:creator>Ada</dc:creator></cp:coreProperties>`,
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
			<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Design Goals</w:t></w:r></w:p>
			<w:p><w:r><w:t>Unique token docx_cow_snapshot_7711 on page one.</w:t></w:r></w:p>
			<w:p><w:r><w:br w:type="page"/></w:r></w:p>
			<w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Benchmarks</w:t></w:r></w:p>
			<w:p><w:r><w:t>Page two docx_page_two_marker_8822.</w:t></w:r></w:p>
		</w:body></w:document>`,
	})
	if err := os.WriteFile(filepath.Join(dir, "spec.docx"), docxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. .xlsx
	xlsxBytes := buildIngestZip(t, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Summary" sheetId="1" r:id="rId1"/><sheet name="Costs" sheetId="2" r:id="rId2"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Target="worksheets/sheet2.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>Metric</t></si><si><t>xlsx_summary_token_3319</t></si><si><t>xlsx_costs_token_4421</t></si></sst>`,
		"xl/worksheets/sheet1.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>2</v></c></row></sheetData></worksheet>`,
	})
	if err := os.WriteFile(filepath.Join(dir, "metrics.xlsx"), xlsxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. .pptx
	pptxBytes := buildIngestZip(t, map[string]string{
		"ppt/presentation.xml":            `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst></p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="slides/slide1.xml"/></Relationships>`,
		"ppt/slides/slide1.xml":           `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:nvSpPr><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>Roadmap Overview</a:t></a:r></a:p></p:txBody></p:sp><p:sp><p:nvSpPr><p:nvPr/></p:nvSpPr><p:txBody><a:p><a:r><a:t>Slide body pptx_roadmap_token_5590.</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})
	if err := os.WriteFile(filepath.Join(dir, "roadmap.pptx"), pptxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. .html
	htmlBytes := []byte(`<!DOCTYPE html><html><head><title>Web Guide</title><meta name="author" content="Liskov"><script>html_hidden_script_9999()</script></head><body><h1>Web Reference</h1><table><caption>Web latency matrix</caption><tr><th>Op</th><th>Time</th></tr><tr><td>html_table_token_6612</td><td>1ms</td></tr></table><figure><figcaption>Architecture diagram</figcaption></figure></body></html>`)
	if err := os.WriteFile(filepath.Join(dir, "guide.html"), htmlBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. .epub
	epubBytes := buildIngestZip(t, map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`,
		"OEBPS/content.opf":      `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Storage Book</dc:title><dc:creator>Lamport</dc:creator></metadata><manifest><item id="c1" href="c1.xhtml"/></manifest><spine><itemref idref="c1"/></spine></package>`,
		"OEBPS/c1.xhtml":         `<html><body><h1>Chapter One</h1><p>Unique token epub_chapter_token_7744.</p></body></html>`,
	})
	if err := os.WriteFile(filepath.Join(dir, "book.epub"), epubBytes, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRichDocIngestCorpusAllFormatsAndIncrementalSkip(t *testing.T) {
	// Non-git directory -> auto-detects source_kind=corpus and EffectiveIndexRichDocs()=true.
	corpusDir := t.TempDir()
	writeAllRichDocFixtures(t, corpusDir)
	if err := os.WriteFile(filepath.Join(corpusDir, "helper.go"), []byte("package helper\n\nfunc HelperCode() string { return \"code_token_1100\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "corrupt.docx"), []byte("not-a-zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "empty.html"), []byte("<html><head><script>onlyScript()</script></head><body>  </body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsCorpus() || !cfg.EffectiveIndexRichDocs() {
		t.Fatalf("expected corpus auto-enabling EffectiveIndexRichDocs, got corpus=%v rich=%v", cfg.IsCorpus(), cfg.EffectiveIndexRichDocs())
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	counter := &countingRichDocExtractor{inner: extract.NewRichDocExtractor()}
	stats1, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{
		RichDocExtractor: counter,
	})
	if err != nil {
		t.Fatalf("SyncRepo 1: %v", err)
	}
	// 5 valid rich docs + 1 .go file = 6 indexed; corrupt.docx + empty.html = 2 skipped.
	if stats1.FilesIndexed != 6 || stats1.FilesSkipped != 2 {
		t.Fatalf("sync 1 unexpected stats: %+v", stats1)
	}
	if counter.calls.Load() != 7 {
		t.Fatalf("sync 1 expected 7 rich-doc extractor calls (5 valid + 2 bad), got %d", counter.calls.Load())
	}

	// Verify MediaKind and doc_outlines persisted for all 5 rich formats.
	wantMedia := map[string]string{
		"spec.docx":    "docx",
		"metrics.xlsx": "xlsx",
		"roadmap.pptx": "pptx",
		"guide.html":   "html",
		"book.epub":    "epub",
	}
	for rel, media := range wantMedia {
		rawChunk, err := doccodec.GetJSON(st.RepoChunks, []byte(chunking.ChildDocumentID(store.EncodeParentID(rel), 0)))
		if err != nil || len(rawChunk) == 0 {
			t.Fatalf("missing chunk 0 for %s: err=%v", rel, err)
		}
		if !strings.Contains(string(rawChunk), `"media_kind":"`+media+`"`) {
			t.Fatalf("chunk for %s missing media_kind=%q: %s", rel, media, string(rawChunk))
		}
		rawOutline, err := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID(rel)))
		if err != nil || len(rawOutline) == 0 {
			t.Fatalf("missing doc_outlines for %s: err=%v", rel, err)
		}
	}

	// Verify deterministic ExtractionQuality & SkippedReason on corrupt/empty files.
	for rel, wantQuality := range map[string]string{
		"corrupt.docx": "richdoc_corrupt",
		"empty.html":   "richdoc_empty",
	} {
		rawMeta, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID(rel)))
		if err != nil || len(rawMeta) == 0 {
			t.Fatalf("missing RepoFilesMeta for %s: err=%v", rel, err)
		}
		if !strings.Contains(string(rawMeta), `"extraction_quality":"`+wantQuality+`"`) ||
			!strings.Contains(string(rawMeta), `"skipped_reason":"`+wantQuality+`"`) {
			t.Fatalf("unexpected meta for %s: %s", rel, string(rawMeta))
		}
	}

	// Verify searchable tokens across all 5 formats + script stripped from HTML.
	eng := search.NewEngine(st)
	for _, token := range []string{
		"docx_cow_snapshot_7711",
		"xlsx_costs_token_4421",
		"pptx_roadmap_token_5590",
		"html_table_token_6612",
		"epub_chapter_token_7744",
	} {
		res, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: token, TopK: 5})
		if err != nil || len(res.Hits) == 0 {
			t.Fatalf("SearchCode(%q) expected hit, got hits=%d err=%v", token, len(res.Hits), err)
		}
	}
	scriptRes, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "html_hidden_script_9999", TopK: 5})
	if err != nil || len(scriptRes.Hits) != 0 {
		t.Fatalf("expected stripped HTML script to yield 0 hits, got %+v err=%v", scriptRes.Hits, err)
	}

	// Verify doc_outlines-driven get_file_context (outline=true, start_page..end_page, and smart default).
	outResp, err := eng.GetFileContextWithOptions(context.Background(), search.FileContextOptions{
		Path:    "spec.docx",
		Outline: true,
	})
	if err != nil || outResp.Outline == nil || outResp.PageCount != 2 || len(outResp.Chunks) != 0 {
		t.Fatalf("spec.docx outline=true unexpected: resp=%+v err=%v", outResp, err)
	}
	sheetResp, err := eng.GetFileContextWithOptions(context.Background(), search.FileContextOptions{
		Path:      "metrics.xlsx",
		StartPage: 2,
		EndPage:   2,
	})
	if err != nil || len(sheetResp.Chunks) == 0 || !strings.Contains(sheetResp.Chunks[0].Body, "xlsx_costs_token_4421") {
		t.Fatalf("metrics.xlsx page 2 slice unexpected: resp=%+v err=%v", sheetResp, err)
	}
	smartResp, err := eng.GetFileContextWithOptions(context.Background(), search.FileContextOptions{
		Path: "guide.html",
	})
	if err != nil || smartResp.Outline == nil || len(smartResp.Chunks) == 0 {
		t.Fatalf("guide.html smart default expected outline+chunks, got resp=%+v err=%v", smartResp, err)
	}

	// Sync 2: unchanged resync MUST skip all 8 files with ZERO extractor calls!
	callsBefore := counter.calls.Load()
	stats2, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{
		RichDocExtractor: counter,
	})
	if err != nil {
		t.Fatalf("SyncRepo 2: %v", err)
	}
	if stats2.FilesIndexed != 0 || stats2.FilesUnchanged != 8 || counter.calls.Load() != callsBefore {
		t.Fatalf("unchanged resync expected 0 indexed, 8 unchanged, 0 new extractor calls; got stats=%+v newCalls=%d",
			stats2, counter.calls.Load()-callsBefore)
	}
}

func TestRichDocToggleZeroBlastRadiusOnGitRepo(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "main.go"), []byte("package main\n\nfunc StableCode() string { return \"untouched_code_token\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	htmlBody := []byte(`<!DOCTYPE html><html><head><title>Docs</title><script>raw_script_sentinel()</script></head><body><h1>API</h1><p>Hello world</p></body></html>`)
	if err := os.WriteFile(filepath.Join(gitDir, "guide.html"), htmlBody, 0o644); err != nil {
		t.Fatal(err)
	}
	docxBytes := buildIngestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>git_docx_token_9944</w:t></w:r></w:p></w:body></w:document>`,
	})
	if err := os.WriteFile(filepath.Join(gitDir, "spec.docx"), docxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "db")

	// Phase 1: default git_repo (EffectiveIndexRichDocs() == false).
	cfgOff, err := config.DefaultConfig(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgOff.DataDir = dataDir
	cfgOff.DisableGitHub = true
	fpOff := cfgOff.ChunkConfigFingerprint()

	stOff, err := store.Open(cfgOff, false)
	if err != nil {
		t.Fatal(err)
	}
	statsOff, err := ingest.SyncRepo(context.Background(), stOff, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync off: %v", err)
	}
	// main.go + guide.html (raw code) indexed; spec.docx skipped.
	if statsOff.FilesIndexed != 2 || statsOff.FilesSkipped != 1 {
		t.Fatalf("phase 1 stats = %+v, want 2 indexed + 1 skipped", statsOff)
	}
	if rawOut, _ := doccodec.GetJSON(stOff.DocOutlines, []byte(store.EncodeParentID("guide.html"))); len(rawOut) != 0 {
		t.Fatalf("expected no doc_outlines for raw guide.html when index_rich_docs=false")
	}
	stOff.Close()

	// Phase 2: enable IndexRichDocs=true on the SAME database!
	cfgOn := cfgOff
	cfgOn.SetIndexRichDocs(true)
	if got := cfgOn.ChunkConfigFingerprint(); got != fpOff {
		t.Fatalf("ChunkConfigFingerprint MUST NOT change when toggling IndexRichDocs: off=%q on=%q", fpOff, got)
	}
	stOn, err := store.Open(cfgOn, false)
	if err != nil {
		t.Fatal(err)
	}
	statsOn, err := ingest.SyncRepo(context.Background(), stOn, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync on: %v", err)
	}
	// CRITICAL: main.go MUST be unchanged (1 unchanged); ONLY guide.html + spec.docx re-indexed (2 indexed)!
	if statsOn.FilesUnchanged != 1 || statsOn.FilesIndexed != 2 {
		t.Fatalf("phase 2 toggle ON expected 1 unchanged (main.go) + 2 indexed (guide.html, spec.docx), got %+v", statsOn)
	}
	if rawOut, _ := doccodec.GetJSON(stOn.DocOutlines, []byte(store.EncodeParentID("guide.html"))); len(rawOut) == 0 {
		t.Fatalf("expected doc_outlines for guide.html after enabling index_rich_docs=true")
	}
	stOn.Close()

	// Phase 3: toggle IndexRichDocs=false back off!
	cfgBackOff := cfgOff
	cfgBackOff.SetIndexRichDocs(false)
	stBackOff, err := store.Open(cfgBackOff, false)
	if err != nil {
		t.Fatal(err)
	}
	defer stBackOff.Close()
	statsBackOff, err := ingest.SyncRepo(context.Background(), stBackOff, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync back off: %v", err)
	}
	// main.go STILL unchanged; guide.html re-indexed back to raw code; spec.docx deleted!
	if statsBackOff.FilesUnchanged != 1 || statsBackOff.FilesIndexed != 1 || statsBackOff.FilesDeleted != 1 {
		t.Fatalf("phase 3 toggle OFF expected 1 unchanged (main.go) + 1 indexed (guide.html) + 1 deleted (spec.docx), got %+v", statsBackOff)
	}
	if rawOut, _ := doccodec.GetJSON(stBackOff.DocOutlines, []byte(store.EncodeParentID("guide.html"))); len(rawOut) != 0 {
		t.Fatalf("expected doc_outlines removed for guide.html after toggling index_rich_docs=false")
	}
}

func TestRichDocExtractConfigFingerprintReindexesOnlyRichDocs(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "main.go"), []byte("package main\n\nfunc Untouched() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docxBytes := buildIngestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
			<w:p><w:r><w:t>Page one content alpha_cap_test.</w:t></w:r></w:p>
			<w:p><w:r><w:br w:type="page"/></w:r></w:p>
			<w:p><w:r><w:t>Page two content beta_cap_test.</w:t></w:r></w:p>
		</w:body></w:document>`,
	})
	if err := os.WriteFile(filepath.Join(gitDir, "spec.docx"), docxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "db")
	cfg1, err := config.DefaultConfig(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg1.DataDir = dataDir
	cfg1.DisableGitHub = true
	cfg1.SetIndexRichDocs(true)
	cfg1.PDFMaxPages = 1

	st1, err := store.Open(cfg1, false)
	if err != nil {
		t.Fatal(err)
	}
	stats1, err := ingest.SyncRepo(context.Background(), st1, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if stats1.FilesIndexed != 2 {
		t.Fatalf("sync 1 expected 2 indexed, got %+v", stats1)
	}
	st1.Close()

	// Raise PDFMaxPages from 1 -> 10: MUST re-index ONLY spec.docx (leaving main.go unchanged)
	// and keep ChunkConfigFingerprint identical for code files!
	cfg2 := cfg1
	cfg2.PDFMaxPages = 10
	if cfg2.ChunkConfigFingerprint() != cfg1.ChunkConfigFingerprint() {
		t.Fatalf("ChunkConfigFingerprint must stay unchanged: %q vs %q", cfg1.ChunkConfigFingerprint(), cfg2.ChunkConfigFingerprint())
	}
	if cfg2.RichDocExtractConfigFingerprint() == cfg1.RichDocExtractConfigFingerprint() {
		t.Fatalf("RichDocExtractConfigFingerprint must change when PDFMaxPages changes")
	}
	st2, err := store.Open(cfg2, false)
	if err != nil {
		t.Fatal(err)
	}
	stats2, err := ingest.SyncRepo(context.Background(), st2, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if stats2.FilesUnchanged != 1 || stats2.FilesIndexed != 1 {
		t.Fatalf("sync 2 expected 1 unchanged (main.go) + 1 re-indexed (spec.docx), got %+v", stats2)
	}
	eng := search.NewEngine(st2)
	res, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "beta_cap_test", TopK: 5})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("expected page 2 token indexed after raising PDFMaxPages, got hits=%d err=%v", len(res.Hits), err)
	}
	st2.Close()

	// Change PDFChunkSizeRunes: MUST also re-index ONLY spec.docx without touching main.go!
	cfg3 := cfg2
	cfg3.PDFChunkSizeRunes = 800
	st3, err := store.Open(cfg3, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	stats3, err := ingest.SyncRepo(context.Background(), st3, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync 3: %v", err)
	}
	if stats3.FilesUnchanged != 1 || stats3.FilesIndexed != 1 {
		t.Fatalf("sync 3 expected 1 unchanged (main.go) + 1 re-indexed (spec.docx), got %+v", stats3)
	}
}
