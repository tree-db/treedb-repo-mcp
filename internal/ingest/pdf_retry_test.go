package ingest_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// pdfFolder is a folder of PDFs whose reads are scripted: read maps the content
// of a file to the result of the next extraction.
type pdfFolder struct {
	t   *testing.T
	dir string
	st  *store.Store
	ext *mockPDFExtractor
	now time.Time

	read map[string]func() (*extract.ExtractedDoc, error)
}

func newPDFFolder(t *testing.T, change func(*config.Config)) *pdfFolder {
	t.Helper()
	f := &pdfFolder{t: t, dir: t.TempDir(), now: time.Unix(1_800_000_000, 0), read: map[string]func() (*extract.ExtractedDoc, error){}}
	cfg, err := config.DefaultConfig(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	if change != nil {
		change(&cfg)
	}
	if f.st, err = store.Open(cfg, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.st.Close() })
	f.ext = &mockPDFExtractor{version: "v1", extractFn: func(path string) (*extract.ExtractedDoc, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		_, content, _ := strings.Cut(string(raw), "\n")
		return f.read[content]()
	}}
	return f
}

func (f *pdfFolder) write(name, content string, read func() (*extract.ExtractedDoc, error)) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte("%PDF-1.7\n"+content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.read[content] = read
}

func (f *pdfFolder) opts() ingest.RepoSyncOptions {
	return ingest.RepoSyncOptions{PDFExtractor: f.ext, Logf: f.t.Logf, Now: func() time.Time { return f.now }}
}

// sync runs one full sync and checks how many files were extracted.
func (f *pdfFolder) sync(step string, wantReads int64) ingest.RepoSyncStats {
	f.t.Helper()
	before := f.ext.calls.Load()
	stats, err := ingest.SyncRepo(context.Background(), f.st, f.opts())
	if err != nil {
		f.t.Fatalf("%s: %v", step, err)
	}
	if got := f.ext.calls.Load() - before; got != wantReads {
		f.t.Fatalf("%s: %d files extracted, want %d (%+v)", step, got, wantReads, stats)
	}
	if next, err := ingest.NextPDFRetry(f.st, f.now); err != nil || next != stats.NextRetryAt {
		f.t.Fatalf("%s: stored retry %d, %v; reported %d", step, next, err, stats.NextRetryAt)
	}
	return stats
}

func (f *pdfFolder) wantRetryIn(step string, stats ingest.RepoSyncStats, d time.Duration) {
	f.t.Helper()
	want := int64(0)
	if d > 0 {
		want = f.now.Add(d).Unix()
	}
	if stats.NextRetryAt != want {
		f.t.Fatalf("%s: next retry in %ds, want %s", step, stats.NextRetryAt-f.now.Unix(), d)
	}
}

func (f *pdfFolder) wantFound(step, word string, want bool) {
	f.t.Helper()
	res, err := search.NewEngine(f.st).SearchCode(context.Background(), search.CodeOptions{Query: word, Mode: "lexical", TopK: 3})
	if err != nil {
		f.t.Fatalf("%s: search %s: %v", step, word, err)
	}
	found := false
	for _, h := range res.Hits {
		found = found || strings.Contains(fmt.Sprintf("%+v", h), word)
	}
	if found != want {
		f.t.Fatalf("%s: %s found = %v, want %v", step, word, found, want)
	}
}

// pdfText is a read with text: good pages read by OCR, bad ones not.
func pdfText(word string, good, bad int, change ...func(*extract.ExtractedDoc)) func() (*extract.ExtractedDoc, error) {
	return func() (*extract.ExtractedDoc, error) {
		doc := &extract.ExtractedDoc{
			Title: "Scripted", PageCount: 1, ExtractionQuality: "liteparse_ocr",
			Pages:        []extract.ExtractedPage{{PageNum: 1, PageLabel: "1", Text: "# Part\n\nThe text says " + word + "."}},
			OCRReadPages: good, OCRFailedPages: bad, OCRRetryablePages: bad,
		}
		if bad > 0 {
			doc.OCRError = "page 7: scripted failure"
		}
		for _, c := range change {
			c(doc)
		}
		return doc, nil
	}
}

func pdfForGood(d *extract.ExtractedDoc) { d.OCRRetryablePages = 0 }
func pdfOutage(d *extract.ExtractedDoc)  { d.OCRUnavailable = true }

func pdfNothingRead(change ...func(*extract.ExtractedDoc)) func() (*extract.ExtractedDoc, error) {
	return func() (*extract.ExtractedDoc, error) {
		doc := &extract.ExtractedDoc{PageCount: 1, OCRFailedPages: 1, OCRRetryablePages: 1, OCRError: "page 1: scripted failure"}
		for _, c := range change {
			c(doc)
		}
		return doc, fmt.Errorf("%w: no text", extract.ErrOCRTransient)
	}
}

func pdfBroken() (*extract.ExtractedDoc, error) { return nil, errors.New("scripted extractor failure") }

func TestPDFRetryReadsMissingPageLater(t *testing.T) {
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordpartial", 4, 1))
	s := f.sync("first", 1)
	if s.FilesIndexed != 1 || s.OCRPagesFailed != 1 || s.FilesDeferred != 0 || s.IncompleteError() != nil {
		t.Fatalf("first: %+v", s)
	}
	f.wantRetryIn("first", s, 10*time.Minute)
	f.wantFound("first", "wordpartial", true)
	for i := range 3 {
		f.sync(fmt.Sprintf("not due %d", i), 0)
	}

	f.now = f.now.Add(10 * time.Minute)
	s = f.sync("due, no better", 1)
	f.wantRetryIn("due, no better", s, time.Hour)
	if s.FilesUnchanged != 1 {
		t.Fatalf("due, no better: %+v", s)
	}

	f.read["a"] = pdfText("wordcomplete", 5, 0)
	f.sync("not due again", 0)
	f.now = f.now.Add(time.Hour)
	s = f.sync("due, read", 1)
	f.wantRetryIn("due, read", s, 0)
	f.wantFound("due, read", "wordcomplete", true)
	f.wantFound("due, read", "wordpartial", false)
	f.sync("finished", 0)
}

func TestPDFRetryStops(t *testing.T) {
	for _, tc := range []struct {
		name  string
		read  func() (*extract.ExtractedDoc, error)
		waits []time.Duration // after every read; the last one is final
	}{
		{"after four attempts", pdfText("wordpartial", 4, 1), []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 0}},
		{"at once if the page cannot be read", pdfText("wordpartial", 4, 1, pdfForGood), []time.Duration{0}},
		{"no text, after four attempts", pdfNothingRead(), []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 0}},
		{"no text for good", pdfNothingRead(pdfForGood), []time.Duration{0}},
		{"broken file", pdfBroken, []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPDFFolder(t, nil)
			f.write("a.pdf", "a", tc.read)
			for i, wait := range tc.waits {
				step := fmt.Sprintf("attempt %d", i+1)
				f.wantRetryIn(step, f.sync(step, 1), wait)
				f.now = f.now.Add(wait)
			}
			f.now = f.now.Add(30 * 24 * time.Hour)
			if s := f.sync("a month later", 0); s.FilesDeferred != 0 {
				t.Fatalf("still waiting: %+v", s)
			}
			// Other content starts over.
			f.write("a.pdf", "b", tc.read)
			f.wantRetryIn("changed", f.sync("changed", 1), tc.waits[0])
		})
	}

	// While the backend is down nothing is used up.
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordpartial", 0, 5, pdfOutage))
	for i := range 8 {
		step := fmt.Sprintf("outage %d", i)
		f.wantRetryIn(step, f.sync(step, 1), time.Hour)
		f.now = f.now.Add(time.Hour)
	}
	f.read["a"] = pdfText("wordpartial", 4, 1)
	f.wantRetryIn("backend is back", f.sync("backend is back", 1), 10*time.Minute)
}

func TestPDFOneBadFileDoesNotStopTheFolder(t *testing.T) {
	f := newPDFFolder(t, nil)
	for i := range 18 {
		f.write(fmt.Sprintf("good%02d.pdf", i), fmt.Sprintf("good%02d", i), pdfText(fmt.Sprintf("wordgood%02d", i), 1, 0))
	}
	f.write("broken.pdf", "broken", pdfBroken)
	f.write("scan.pdf", "scan", pdfNothingRead())
	s := f.sync("first", 20)
	if s.FilesIndexed != 18 || s.FilesDeferred != 2 || s.IncompleteError() == nil {
		t.Fatalf("first: %+v", s)
	}
	f.wantFound("first", "wordgood17", true)
	for i := range 3 {
		if s = f.sync("waiting", 0); s.FilesDeferred != 2 || s.IncompleteError() == nil {
			t.Fatalf("waiting %d: files that only wait are not reported: %+v", i, s)
		}
	}
	// A sync of another file knows nothing about them and must not lose them.
	f.write("extra.pdf", "extra", pdfText("wordextra", 1, 0))
	if _, err := ingest.SyncRepoPaths(context.Background(), f.st, []string{"extra.pdf"}, f.opts()); err != nil {
		t.Fatal(err)
	}
	f.wantFound("other file", "wordextra", true)
	f.read["broken"], f.read["scan"] = pdfText("wordrepaired", 1, 0), pdfText("wordscanned", 1, 0)
	f.now = f.now.Add(10 * time.Minute)
	if s = f.sync("due", 2); s.FilesDeferred != 0 || s.NextRetryAt != 0 || s.IncompleteError() != nil {
		t.Fatalf("due: %+v", s)
	}
	f.wantFound("due", "wordrepaired", true)
	f.wantFound("due", "wordscanned", true)
}

func TestPDFWorseReadKeepsStoredText(t *testing.T) {
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordgood", 5, 0))
	f.sync("first", 1)

	// The file is replaced by a scan that cannot be read now.
	f.write("a.pdf", "b", pdfNothingRead(pdfOutage))
	if s := f.sync("new content unreadable", 1); s.FilesDeferred != 1 {
		t.Fatalf("new content unreadable: %+v", s)
	}
	f.wantFound("new content unreadable", "wordgood", true)

	// Back to the first content, but a new extractor version reads less of it.
	f.write("a.pdf", "a", pdfText("wordworse", 2, 3))
	f.ext.version = "v2"
	for i, wait := range []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 0} {
		step := fmt.Sprintf("worse %d", i+1)
		s := f.sync(step, 1)
		f.wantRetryIn(step, s, wait)
		// The stored text is complete, so the store may be published.
		if s.FilesDeferred != 0 || s.IncompleteError() != nil || ingest.IncompletePDFs(f.st) != nil {
			t.Fatalf("%s: %+v", step, s)
		}
		if wait > 0 {
			f.sync(step+", not due", 0)
		}
		f.wantFound(step, "wordgood", true)
		f.wantFound(step, "wordworse", false)
		f.now = f.now.Add(wait)
	}
	for i := range 3 {
		f.sync(fmt.Sprintf("settled %d", i), 0)
	}

	// A retry that reads as much with the new version replaces the older text.
	f.read["a"] = pdfText("wordworse", 2, 3)
	f.ext.version = "v3"
	f.sync("v3, worse", 1)
	f.read["a"] = pdfText("wordequal", 5, 1)
	f.now = f.now.Add(10 * time.Minute)
	f.sync("v3, as much", 1)
	f.wantFound("v3, as much", "wordequal", true)

	// Reads without a result end too.
	f.read["a"] = pdfBroken
	f.ext.version = "v4"
	for i, wait := range []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 0} {
		step := fmt.Sprintf("broken %d", i+1)
		s := f.sync(step, 1)
		f.wantRetryIn(step, s, wait)
		if s.IncompleteError() != nil {
			t.Fatalf("%s: %+v", step, s)
		}
		f.now = f.now.Add(wait)
	}
	f.now = f.now.Add(30 * 24 * time.Hour)
	f.sync("a month later", 0)
	f.wantFound("a month later", "wordequal", true)
}

func TestPDFTurningOCROnStoresNewText(t *testing.T) {
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordwithout", 0, 0))
	f.sync("without OCR", 1)
	f.ext.version = "v1+ocr"
	f.read["a"] = pdfText("wordwith", 50, 1, pdfForGood)
	f.wantRetryIn("with OCR", f.sync("with OCR", 1), 0)
	f.wantFound("with OCR", "wordwith", true)
	f.wantFound("with OCR", "wordwithout", false)
	f.sync("settled", 0)
}

func TestPDFRetryWithEmbeddingBackfill(t *testing.T) {
	f := newPDFFolder(t, func(cfg *config.Config) {
		cfg.Embedding = config.EmbeddingConfig{Provider: "hashing", Dimensions: 64, Normalize: true}
	})
	f.write("a.pdf", "a", pdfText("wordlexical", 4, 1))
	lexical := f.opts()
	lexical.SkipEmbeddings = true
	if _, err := ingest.SyncRepo(context.Background(), f.st, lexical); err != nil {
		t.Fatal(err)
	}
	// The backfill comes before the retry is due and happens to read less.
	f.read["a"] = pdfText("wordbackfill", 2, 3)
	s := f.sync("backfill", 1)
	f.wantRetryIn("backfill", s, 10*time.Minute)
	if f.st.EmbeddingPending("repo") {
		t.Fatal("vectors are still missing after the backfill")
	}
	res, err := search.NewEngine(f.st).SearchCode(context.Background(), search.CodeOptions{Query: "wordbackfill", Mode: "vector", TopK: 1})
	if err != nil || len(res.Hits) != 1 {
		t.Fatalf("vector search: %v, %+v", err, res)
	}
	f.sync("not due", 0)
	f.read["a"] = pdfText("wordcomplete", 5, 0)
	f.now = f.now.Add(10 * time.Minute)
	f.wantRetryIn("due", f.sync("due", 1), 0)
	f.wantFound("due", "wordcomplete", true)
}

// TestPDFDeferredKeepsCallGraph: a new file that waits must not make the store
// look as if its code had not been analysed.
func TestPDFDeferredKeepsCallGraph(t *testing.T) {
	f := newPDFFolder(t, nil)
	if err := os.WriteFile(filepath.Join(f.dir, "a.go"), []byte("package a\n\nfunc Callee() {}\n\nfunc Caller() { Callee() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.write("scan.pdf", "scan", pdfNothingRead(pdfOutage))
	if s := f.sync("first", 1); s.FilesDeferred != 1 {
		t.Fatalf("first: %+v", s)
	}
	if !f.st.HasNativeCodeGraph() {
		t.Fatal("the call graph is not used while a PDF waits")
	}
}

// TestPDFDueButNotReadable: a waiting file whose new content still cannot be read
// for another reason stays reported.
func TestPDFDueButNotReadable(t *testing.T) {
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordgood", 5, 0))
	f.sync("first", 1)
	f.write("a.pdf", "b", pdfNothingRead())
	f.sync("new content unreadable", 1)
	f.now = f.now.Add(10 * time.Minute)
	f.read["b"] = func() (*extract.ExtractedDoc, error) { return nil, extract.ErrExtractorUnavailable }
	if s := f.sync("no extractor", 1); s.FilesDeferred != 1 || s.IncompleteError() == nil || ingest.IncompletePDFs(f.st) == nil {
		t.Fatalf("no extractor: %+v", s)
	}
	f.wantFound("no extractor", "wordgood", true)

	// The same for a file that was never indexed.
	f = newPDFFolder(t, nil)
	f.write("new.pdf", "new", pdfNothingRead())
	f.sync("never read", 1)
	f.now = f.now.Add(10 * time.Minute)
	f.read["new"] = func() (*extract.ExtractedDoc, error) { return nil, extract.ErrExtractorUnavailable }
	if s := f.sync("never read, no extractor", 1); s.FilesDeferred != 1 || s.NextRetryAt == 0 || s.IncompleteError() == nil || ingest.IncompletePDFs(f.st) == nil {
		t.Fatalf("never read, no extractor: %+v", s)
	}
	f.read["new"] = pdfText("wordlate", 1, 0)
	if s := f.sync("extractor is back", 1); s.FilesDeferred != 0 || s.NextRetryAt != 0 || ingest.IncompletePDFs(f.st) != nil {
		t.Fatalf("extractor is back: %+v", s)
	}
	f.wantFound("extractor is back", "wordlate", true)
}

// TestPDFChangedWhileExtractorMissing: the new content of a complete file waits
// until the extractor is back.
func TestPDFChangedWhileExtractorMissing(t *testing.T) {
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordold", 5, 0))
	f.sync("first", 1)
	f.write("a.pdf", "b", func() (*extract.ExtractedDoc, error) { return nil, extract.ErrExtractorUnavailable })
	s := f.sync("changed, no extractor", 1)
	if s.FilesDeferred != 1 || s.IncompleteError() == nil {
		t.Fatalf("changed, no extractor: %+v", s)
	}
	f.wantRetryIn("changed, no extractor", s, time.Hour)
	f.wantFound("changed, no extractor", "wordold", true)
	f.now = f.now.Add(time.Hour)
	f.read["b"] = pdfText("wordnew", 5, 0)
	if s := f.sync("extractor back", 1); s.FilesIndexed != 1 || s.FilesDeferred != 0 || s.NextRetryAt != 0 {
		t.Fatalf("extractor back: %+v", s)
	}
	f.wantFound("extractor back", "wordnew", true)
	f.wantFound("extractor back", "wordold", false)

	// Changed and changed back: the stored text is current, nothing waits.
	f = newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("wordold", 5, 0))
	f.sync("first", 1)
	missing := func() (*extract.ExtractedDoc, error) { return nil, extract.ErrExtractorUnavailable }
	f.write("a.pdf", "b", missing)
	f.sync("changed", 1)
	f.write("a.pdf", "a", missing)
	if s := f.sync("changed back", 1); s.FilesDeferred != 0 || s.NextRetryAt != 0 || s.IncompleteError() != nil || ingest.IncompletePDFs(f.st) != nil {
		t.Fatalf("changed back: %+v", s)
	}
	f.sync("changed back, again", 0)
	f.wantFound("changed back", "wordold", true)
}

// TestPDFOverdueFileDoesNotDelayOthers: a file that stays overdue is tried again
// later, the others at their own time.
func TestPDFOverdueFileDoesNotDelayOthers(t *testing.T) {
	f := newPDFFolder(t, nil)
	f.write("a.pdf", "a", pdfText("worda", 5, 1))
	f.sync("first", 1)
	f.now = f.now.Add(5 * time.Minute)
	f.write("b.pdf", "b", pdfText("wordb", 5, 1))
	f.sync("second file", 1)
	f.now = f.now.Add(5 * time.Minute)
	f.read["a"] = func() (*extract.ExtractedDoc, error) { return nil, extract.ErrExtractorUnavailable }
	f.wantRetryIn("a overdue, b due soon", f.sync("a overdue", 1), 5*time.Minute)
	f.read["b"] = pdfText("wordb", 6, 0)
	f.now = f.now.Add(5 * time.Minute)
	f.wantRetryIn("only a, overdue", f.sync("b complete", 2), time.Hour)
}

// TestPDFReadingSwitchedOff: what waits for a retry does not block the store when
// PDF reading is switched off, and is read when it is switched on again.
func TestPDFReadingSwitchedOff(t *testing.T) {
	f := newPDFFolder(t, nil)
	reopen := func(mode string) {
		t.Helper()
		cfg := f.st.Config()
		cfg.PDFExtractor = mode
		if err := f.st.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		if f.st, err = store.Open(cfg, false); err != nil {
			t.Fatal(err)
		}
	}
	f.write("indexed.pdf", "a", pdfText("wordold", 5, 0))
	f.write("partial.pdf", "p", pdfText("wordpartial", 4, 1))
	f.sync("first", 2)
	f.write("indexed.pdf", "b", pdfNothingRead())
	f.write("scan.pdf", "scan", pdfNothingRead())
	if s := f.sync("two files wait", 2); s.FilesDeferred != 2 {
		t.Fatalf("two files wait: %+v", s)
	}

	reopen("off")
	read := maps.Clone(f.read)
	for content := range f.read {
		f.read[content] = func() (*extract.ExtractedDoc, error) { return nil, extract.ErrExtractorUnavailable }
	}
	if s := f.sync("off", 3); s.FilesDeferred != 0 || s.NextRetryAt != 0 || s.IncompleteError() != nil || ingest.IncompletePDFs(f.st) != nil {
		t.Fatalf("off: %+v", s)
	}
	f.wantFound("off", "wordold", true)
	f.wantFound("off", "wordpartial", true)

	reopen("auto")
	read["b"], read["p"], read["scan"] = pdfText("wordnew", 5, 0), pdfText("wordcomplete", 5, 0), pdfText("wordscan", 1, 0)
	f.read = read
	if s := f.sync("on again", 3); s.FilesIndexed != 3 || s.FilesDeferred != 0 {
		t.Fatalf("on again: %+v", s)
	}
	for _, word := range []string{"wordnew", "wordcomplete", "wordscan"} {
		f.wantFound("on again", word, true)
	}
	f.sync("settled", 0)
}

// TestPDFIncompleteReadKeepsCitations: renewing the citations of a finished file
// needs the whole text.
func TestPDFIncompleteReadKeepsCitations(t *testing.T) {
	f := newPDFFolder(t, nil)
	cited := "wordgood, see arXiv:1706.03762"
	f.write("a.pdf", "a", pdfText(cited, 5, 0))
	f.sync("first", 1)
	id := []byte(store.EncodeParentID("a.pdf"))
	meta := func() ingest.RepoFileMeta {
		t.Helper()
		var m ingest.RepoFileMeta
		raw, err := doccodec.GetJSON(f.st.RepoFilesMeta, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := ingest.DecodeRepoFileMeta(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	wantEdge := func(step string) {
		t.Helper()
		if ids, err := f.st.DocEdges.FindByIndexValue("source_path", "a.pdf"); err != nil || len(ids) != 1 {
			t.Fatalf("%s: %d citations, %v", step, len(ids), err)
		}
	}
	wantEdge("first")
	old := meta()
	old.DocCitationsVersion = "older"
	raw, err := jsoncodec.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doccodec.UpsertJSON(f.st.RepoFilesMeta, id, raw); err != nil {
		t.Fatal(err)
	}

	f.read["a"] = pdfText("wordworse", 3, 2)
	for i, wait := range []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 6 * time.Hour, 6 * time.Hour} {
		step := fmt.Sprintf("incomplete %d", i+1)
		s := f.sync(step, 1)
		f.wantRetryIn(step, s, wait)
		wantEdge(step)
		if s.OCRPagesFailed != 2 || meta().DocCitationsVersion != "older" {
			t.Fatalf("%s: %+v, citations %q", step, s, meta().DocCitationsVersion)
		}
		f.sync(step+", not due", 0)
		f.now = f.now.Add(wait)
	}
	f.read["a"] = pdfText(cited, 5, 0)
	f.wantRetryIn("complete", f.sync("complete", 1), 0)
	wantEdge("complete")
	if v := meta().DocCitationsVersion; v != ingest.DocCitationsVersion {
		t.Fatalf("complete: citations %q", v)
	}
	f.sync("finished", 0)
}
