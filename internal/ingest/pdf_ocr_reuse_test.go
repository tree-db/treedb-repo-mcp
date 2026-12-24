package ingest_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type fakePageOCR struct {
	name    string
	version string
}

func (o *fakePageOCR) Name() string                                         { return o.name }
func (o *fakePageOCR) Version() string                                      { return o.version }
func (o *fakePageOCR) OCRPage(context.Context, string, int) (string, error) { return "", nil }

type reusingPDFExtractor struct {
	version string
	mu      sync.Mutex
	calls   []reusingCall
	failFn  func(content string, page int) error
}

type reusingCall struct {
	content   string
	knownKeys []int
	asked     []int
}

func (e *reusingPDFExtractor) Name() string    { return "liteparse" }
func (e *reusingPDFExtractor) Version() string { return e.version }
func (e *reusingPDFExtractor) Extract(_ context.Context, pdfPath string, opts extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	raw, err := os.ReadFile(pdfPath)
	if err != nil {
		return nil, err
	}
	_, content, _ := strings.Cut(string(raw), "\n")
	pageTexts := make(map[int]string, 3)
	var knownKeys, asked []int
	var failed int
	var retryable int
	var firstErr string
	for pn := 1; pn <= 3; pn++ {
		if txt, ok := opts.KnownOCRPages[pn]; ok {
			knownKeys = append(knownKeys, pn)
			pageTexts[pn] = txt
			continue
		}
		asked = append(asked, pn)
		var pErr error
		if e.failFn != nil {
			pErr = e.failFn(content, pn)
		}
		if pErr != nil {
			failed++
			if !errors.Is(pErr, extract.ErrOCRPageFailed) {
				retryable++
			}
			if firstErr == "" {
				firstErr = pErr.Error()
			}
			continue
		}
		pageTexts[pn] = fmt.Sprintf("word%s_p%d", content, pn)
	}
	e.mu.Lock()
	e.calls = append(e.calls, reusingCall{content: content, knownKeys: knownKeys, asked: asked})
	e.mu.Unlock()

	pages := make([]extract.ExtractedPage, 3)
	for pn := 1; pn <= 3; pn++ {
		txt, ok := pageTexts[pn]
		pages[pn-1] = extract.ExtractedPage{
			PageNum:   pn,
			PageLabel: fmt.Sprintf("%d", pn),
			Text:      txt,
			Complex:   true,
			OCRUsed:   ok,
			OCRFailed: !ok,
		}
	}
	doc := &extract.ExtractedDoc{
		Title:             "Reuse",
		PageCount:         3,
		ComplexPageCount:  3,
		OCRReadPages:      len(pageTexts),
		OCRFailedPages:    failed,
		OCRRetryablePages: retryable,
		OCRError:          firstErr,
		ExtractorVersion:  extract.FormatExtractorVersionWithOCR(e.version, opts.OCRMode, opts.OCR),
		Pages:             pages,
	}
	if failed > 0 {
		doc.ExtractionQuality = "liteparse_ocr_partial"
		if len(pageTexts) > 0 {
			doc.OCRPageTexts = maps.Clone(pageTexts)
		}
	} else {
		doc.ExtractionQuality = "liteparse_ocr"
	}
	return doc, nil
}

func hasRawOCRPagesKey(t *testing.T, st *store.Store, relPath string) bool {
	t.Helper()
	raw, err := doccodec.GetJSON(st.SyncState, []byte(store.PDFOCRPagesKey(relPath)))
	if err != nil {
		t.Fatalf("check raw ocr pages key %q: %v", relPath, err)
	}
	return len(raw) > 0
}

func shaOfPDF(content string) string {
	sum := sha256.Sum256([]byte("%PDF-1.7\n" + content))
	return hex.EncodeToString(sum[:])
}

func TestPDFOCRRetryReusesPagesAndCleansUp(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.PDFOCR = "auto"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Unix(1_800_000_000, 0)
	ocr := &fakePageOCR{name: "fake-ocr", version: "v1"}
	failP3 := true
	ext := &reusingPDFExtractor{
		version: "liteparse-v1",
		failFn: func(content string, page int) error {
			if content == "docA" && failP3 && page == 3 {
				return fmt.Errorf("%w: transient", extract.ErrOCRTransient)
			}
			return nil
		},
	}
	opts := ingest.RepoSyncOptions{
		PDFExtractor: ext,
		PageOCR:      ocr,
		Logf:         t.Logf,
		Now:          func() time.Time { return now },
	}

	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte("%PDF-1.7\n"+content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Clean file without failed pages: must NOT write any pdf_ocr_pages entry.
	write("clean.pdf", "docClean")
	write("a.pdf", "docA")
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if hasRawOCRPagesKey(t, st, "clean.pdf") {
		t.Fatal("clean.pdf without failed pages unexpectedly wrote pdf_ocr_pages entry")
	}
	if !hasRawOCRPagesKey(t, st, "a.pdf") {
		t.Fatal("a.pdf with failed page 3 should have stored pdf_ocr_pages entry")
	}

	// Verify attempt 1 asked for [1, 2, 3].
	var aCall1 reusingCall
	for _, c := range ext.calls {
		if c.content == "docA" {
			aCall1 = c
		}
	}
	if !slices.Equal(aCall1.asked, []int{1, 2, 3}) {
		t.Fatalf("attempt 1 asked %v, want [1 2 3]", aCall1.asked)
	}

	// Attempt 2: page 3 succeeds. Should reuse pages 1-2 and ask ONLY for page 3.
	failP3 = false
	now = now.Add(10 * time.Minute)
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	var aCalls []reusingCall
	for _, c := range ext.calls {
		if c.content == "docA" {
			aCalls = append(aCalls, c)
		}
	}
	if len(aCalls) != 2 {
		t.Fatalf("expected 2 extract calls for docA, got %d", len(aCalls))
	}
	if !slices.Equal(aCalls[1].knownKeys, []int{1, 2}) || !slices.Equal(aCalls[1].asked, []int{3}) {
		t.Fatalf("attempt 2: known=%v asked=%v, want known=[1 2] asked=[3]", aCalls[1].knownKeys, aCalls[1].asked)
	}
	if hasRawOCRPagesKey(t, st, "a.pdf") {
		t.Fatal("a.pdf should have removed pdf_ocr_pages entry after completion")
	}
	// Verify all three pages' text is indexed and searchable.
	eng := search.NewEngine(st)
	for _, word := range []string{"worddocA_p1", "worddocA_p2", "worddocA_p3"} {
		res, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: word, Mode: "lexical", TopK: 3})
		if err != nil || len(res.Hits) == 0 {
			t.Fatalf("expected search hit for %q after retry merge, err=%v hits=%d", word, err, len(res.Hits))
		}
	}

	// Changed content: nothing reused from old content.
	failP3 = true
	write("b.pdf", "docB1")
	ext.failFn = func(content string, page int) error {
		if (content == "docB1" || content == "docB2") && page == 3 {
			return fmt.Errorf("%w: transient", extract.ErrOCRTransient)
		}
		return nil
	}
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync b1: %v", err)
	}
	if !hasRawOCRPagesKey(t, st, "b.pdf") {
		t.Fatal("b.pdf should have stored pdf_ocr_pages entry")
	}
	ext.calls = nil
	write("b.pdf", "docB2")
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync b2 (changed content): %v", err)
	}
	if len(ext.calls) != 1 || len(ext.calls[0].knownKeys) != 0 || !slices.Equal(ext.calls[0].asked, []int{1, 2, 3}) {
		t.Fatalf("changed content should reuse nothing, got %+v", ext.calls)
	}
	// Verify cached record now reflects docB2 SHA only.
	fp := extract.OCRFingerprint(ext.version, "auto", ocr)
	if _, ok, _ := st.GetPDFOCRPages("b.pdf", shaOfPDF("docB1"), fp); ok {
		t.Fatal("old content SHA pages should not remain after content change")
	}
	if _, ok, _ := st.GetPDFOCRPages("b.pdf", shaOfPDF("docB2"), fp); !ok {
		t.Fatal("new content SHA pages should be stored")
	}

	// Changed OCR settings (engine version): nothing reused for b.pdf.
	ext.calls = nil
	opts.PageOCR = &fakePageOCR{name: "fake-ocr", version: "v2"}
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync b2 (changed ocr version): %v", err)
	}
	var b2Calls []reusingCall
	for _, c := range ext.calls {
		if c.content == "docB2" {
			b2Calls = append(b2Calls, c)
		}
	}
	if len(b2Calls) != 1 || len(b2Calls[0].knownKeys) != 0 || !slices.Equal(b2Calls[0].asked, []int{1, 2, 3}) {
		t.Fatalf("changed OCR settings should reuse nothing for docB2, got %+v", b2Calls)
	}

	// Changed renderer/extractor version (same OCR engine version): nothing reused for b.pdf.
	ext.calls = nil
	ext.version = "liteparse-v2"
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync b2 (changed renderer version): %v", err)
	}
	b2Calls = nil
	for _, c := range ext.calls {
		if c.content == "docB2" {
			b2Calls = append(b2Calls, c)
		}
	}
	if len(b2Calls) != 1 || len(b2Calls[0].knownKeys) != 0 || !slices.Equal(b2Calls[0].asked, []int{1, 2, 3}) {
		t.Fatalf("changed renderer version should reuse nothing for docB2, got %+v", b2Calls)
	}

	// File deletion removes stored pages.
	if !hasRawOCRPagesKey(t, st, "b.pdf") {
		t.Fatal("b.pdf should have stored pdf_ocr_pages entry before delete")
	}
	if err := os.Remove(filepath.Join(repoDir, "b.pdf")); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync delete b: %v", err)
	}
	if hasRawOCRPagesKey(t, st, "b.pdf") {
		t.Fatal("b.pdf should have removed pdf_ocr_pages entry after deletion")
	}

	// Giving up (non-retryable page failure) leaves no stored pages.
	write("giveup.pdf", "docGiveUp")
	ext.failFn = func(content string, page int) error {
		if content == "docGiveUp" && page == 3 {
			return fmt.Errorf("%w: %w", extract.ErrOCRTransient, extract.ErrOCRPageFailed)
		}
		return nil
	}
	if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
		t.Fatalf("sync giveup: %v", err)
	}
	if hasRawOCRPagesKey(t, st, "giveup.pdf") {
		t.Fatal("giveup.pdf should not leave stored pdf_ocr_pages entry after giving up")
	}
}

func TestPDFOCRRetryReusesDeferredPages(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.PDFOCR = "auto"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Unix(1_800_000_000, 0)
	ocr := &fakePageOCR{name: "fake-ocr", version: "v1"}
	failP3 := true
	var mu sync.Mutex
	var calls []reusingCall
	// Custom extractor returning blank OCR'd pages 1-2 + failed page 3 (no text, ErrOCRTransient -> pdfDefer).
	deferredExt := &deferredReuseExtractor{
		version: "liteparse-v1",
		onCall: func(c reusingCall) {
			mu.Lock()
			calls = append(calls, c)
			mu.Unlock()
		},
		failP3: func() bool { return failP3 },
	}
	opts := ingest.RepoSyncOptions{
		PDFExtractor: deferredExt,
		PageOCR:      ocr,
		Logf:         t.Logf,
		Now:          func() time.Time { return now },
	}

	pdfPath := filepath.Join(repoDir, "deferred.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\ndocDef"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Attempt 1: pages 1-2 are read as blank text, page 3 fails -> pdfDefer (no text, RepoFileMeta.SHA256 stays empty).
	stats1, err := ingest.SyncRepo(context.Background(), st, opts)
	if err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if stats1.FilesDeferred != 1 {
		t.Fatalf("sync 1: expected 1 deferred file, got %+v", stats1)
	}
	if !hasRawOCRPagesKey(t, st, "deferred.pdf") {
		t.Fatal("deferred.pdf should have saved OCRPageTexts on pdfDefer")
	}
	mu.Lock()
	if len(calls) != 1 || len(calls[0].knownKeys) != 0 || !slices.Equal(calls[0].asked, []int{1, 2, 3}) {
		mu.Unlock()
		t.Fatalf("attempt 1 calls = %+v, want known=[] asked=[1 2 3]", calls)
	}
	calls = nil
	mu.Unlock()

	// Attempt 2: page 3 succeeds. Even though RepoFileMeta.SHA256 is still empty (deferred),
	// pages 1-2 MUST be loaded from cache and only page 3 requested from OCR.
	failP3 = false
	now = now.Add(10 * time.Minute)
	stats2, err := ingest.SyncRepo(context.Background(), st, opts)
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if stats2.FilesDeferred != 0 {
		t.Fatalf("sync 2: expected 0 deferred files, got %+v", stats2)
	}
	mu.Lock()
	gotCalls := slices.Clone(calls)
	mu.Unlock()
	if len(gotCalls) != 1 || !slices.Equal(gotCalls[0].knownKeys, []int{1, 2}) || !slices.Equal(gotCalls[0].asked, []int{3}) {
		t.Fatalf("attempt 2 calls = %+v, want known=[1 2] asked=[3]", gotCalls)
	}
	if hasRawOCRPagesKey(t, st, "deferred.pdf") {
		t.Fatal("deferred.pdf should remove pdf_ocr_pages entry after completion")
	}
}

func TestPDFOCRRetryDeletesCacheOnKeepSettled(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.PDFOCR = "auto"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Unix(1_800_000_000, 0)
	ocr := &fakePageOCR{name: "fake-ocr", version: "v1"}
	ext := &reusingPDFExtractor{
		version: "liteparse-v1",
		failFn: func(_ string, page int) error {
			if page == 3 {
				return fmt.Errorf("%w: transient", extract.ErrOCRTransient)
			}
			return nil
		},
	}
	opts := ingest.RepoSyncOptions{
		PDFExtractor: ext,
		PageOCR:      ocr,
		Logf:         t.Logf,
		Now:          func() time.Time { return now },
	}

	if err := os.WriteFile(filepath.Join(repoDir, "stuck.pdf"), []byte("%PDF-1.7\ndocStuck"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Attempts 1-3 keep retrying with cached pages 1-2; attempt 4 settles via pdfKeep
	// with RetryAt == 0 and must delete the cached entry.
	waits := []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 0}
	for i, wait := range waits {
		if _, err := ingest.SyncRepo(context.Background(), st, opts); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
		got := hasRawOCRPagesKey(t, st, "stuck.pdf")
		want := wait > 0
		if got != want {
			t.Fatalf("attempt %d: hasRawOCRPagesKey=%v, want %v", i+1, got, want)
		}
		now = now.Add(wait)
	}
}

type deferredReuseExtractor struct {
	version string
	onCall  func(reusingCall)
	failP3  func() bool
}

func (e *deferredReuseExtractor) Name() string    { return "liteparse" }
func (e *deferredReuseExtractor) Version() string { return e.version }
func (e *deferredReuseExtractor) Extract(_ context.Context, pdfPath string, opts extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	raw, err := os.ReadFile(pdfPath)
	if err != nil {
		return nil, err
	}
	_, content, _ := strings.Cut(string(raw), "\n")
	pageTexts := make(map[int]string, 3)
	var knownKeys, asked []int
	failed := 0
	for pn := 1; pn <= 3; pn++ {
		if txt, ok := opts.KnownOCRPages[pn]; ok {
			knownKeys = append(knownKeys, pn)
			pageTexts[pn] = txt
			continue
		}
		asked = append(asked, pn)
		if pn == 3 && e.failP3() {
			failed++
			continue
		}
		if pn <= 2 {
			pageTexts[pn] = "" // blank page successfully read by OCR
		} else {
			pageTexts[pn] = "worddeferred_p3"
		}
	}
	if e.onCall != nil {
		e.onCall(reusingCall{content: content, knownKeys: knownKeys, asked: asked})
	}
	pages := make([]extract.ExtractedPage, 3)
	for pn := 1; pn <= 3; pn++ {
		txt, ok := pageTexts[pn]
		pages[pn-1] = extract.ExtractedPage{
			PageNum:   pn,
			PageLabel: fmt.Sprintf("%d", pn),
			Text:      txt,
			Complex:   true,
			OCRUsed:   ok,
			OCRFailed: !ok,
		}
	}
	doc := &extract.ExtractedDoc{
		Title:             "Deferred",
		PageCount:         3,
		ComplexPageCount:  3,
		OCRReadPages:      len(pageTexts),
		OCRFailedPages:    failed,
		OCRRetryablePages: failed,
		ExtractorVersion:  extract.FormatExtractorVersionWithOCR(e.version, opts.OCRMode, opts.OCR),
		Pages:             pages,
	}
	if failed > 0 {
		doc.ExtractionQuality = "ocr_failed_no_text"
		doc.OCRError = "page 3: transient"
		doc.OCRPageTexts = maps.Clone(pageTexts)
		return doc, fmt.Errorf("%w: no text, %d pages not read: %s", extract.ErrOCRTransient, failed, doc.OCRError)
	}
	doc.ExtractionQuality = "liteparse_ocr"
	return doc, nil
}
