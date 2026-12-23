package extract_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
)

// scriptedOCR answers with what fn returns for a page.
type scriptedOCR struct {
	calls atomic.Int32
	fn    func(ctx context.Context, page int) (string, error)
}

func (*scriptedOCR) Name() string    { return "scripted" }
func (*scriptedOCR) Version() string { return "s1" }
func (o *scriptedOCR) OCRPage(ctx context.Context, _ string, page int) (string, error) {
	o.calls.Add(1)
	return o.fn(ctx, page)
}

func TestOCROutageStopsAsking(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "ten.pdf")
	ext := &extract.LiteParseExtractor{BinPath: writeFakeTenPageLit(t, tmp, []int{1, 2, 3, 4, 5, 6}, filepath.Join(tmp, "shots")), DisableAutoDownload: true, SkipPATH: true}
	down := &scriptedOCR{fn: func(context.Context, int) (string, error) {
		return "", fmt.Errorf("%w: %w: refused", extract.ErrOCRTransient, extract.ErrOCRUnavailable)
	}}
	run := extract.LimitOCROutage(down) // shared by all documents of a sync
	for i := range 2 {
		doc, err := ext.Extract(context.Background(), pdf, extract.ExtractOptions{OCRMode: "auto", OCR: run, OCRConcurrency: 1})
		if err != nil || doc.OCRFailedPages != 6 || doc.OCRRetryablePages != 6 || !doc.OCRUnavailable || doc.OCRReadPages != 0 {
			t.Fatalf("document %d: %+v, %v", i, doc, err)
		}
	}
	if n := down.calls.Load(); n != 2 {
		t.Fatalf("a backend that is down was asked %d times, want 2", n)
	}
}

func TestOCRTimeoutsEndOnlyTheirDocument(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "ten.pdf")
	ext := &extract.LiteParseExtractor{BinPath: writeFakeTenPageLit(t, tmp, []int{1, 2, 3, 4, 5, 6}, filepath.Join(tmp, "shots")), DisableAutoDownload: true, SkipPATH: true}
	var fine atomic.Bool
	ocr := &scriptedOCR{fn: func(_ context.Context, page int) (string, error) {
		if fine.Load() {
			return fmt.Sprintf("read %d", page), nil
		}
		return "", fmt.Errorf("%w: %w", extract.ErrOCRTransient, context.DeadlineExceeded)
	}}
	run := extract.LimitOCROutage(ocr)
	opts := extract.ExtractOptions{OCRMode: "auto", OCR: run, OCRConcurrency: 1}
	doc, err := ext.Extract(context.Background(), pdf, opts)
	if err != nil || doc.OCRFailedPages != 6 || doc.OCRUnavailable || ocr.calls.Load() != 3 {
		t.Fatalf("slow document: %+v, %v after %d requests, want 3", doc, err, ocr.calls.Load())
	}
	fine.Store(true)
	if doc, err = ext.Extract(context.Background(), pdf, opts); err != nil || doc.OCRReadPages != 6 || doc.OCRFailedPages != 0 {
		t.Fatalf("next document: %+v, %v", doc, err)
	}

	// Pages that cannot be read do not count as "in a row".
	unreadable := &scriptedOCR{fn: func(context.Context, int) (string, error) {
		return "", fmt.Errorf("%w: %w", extract.ErrOCRTransient, extract.ErrOCRPageFailed)
	}}
	opts.OCR = unreadable
	if doc, err = ext.Extract(context.Background(), pdf, opts); err != nil || doc.OCRFailedPages != 6 || doc.OCRRetryablePages != 0 || unreadable.calls.Load() != 6 {
		t.Fatalf("unreadable pages: %+v, %v after %d requests", doc, err, unreadable.calls.Load())
	}
}

func TestOCRCancelIsNoPageFailure(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "ten.pdf")
	ext := &extract.LiteParseExtractor{BinPath: writeFakeTenPageLit(t, tmp, []int{1, 2, 3}, filepath.Join(tmp, "shots")), DisableAutoDownload: true, SkipPATH: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ocr := &scriptedOCR{fn: func(ctx context.Context, _ int) (string, error) {
		cancel()
		<-ctx.Done()
		return "", ctx.Err()
	}}
	if _, err := ext.Extract(ctx, pdf, extract.ExtractOptions{OCRMode: "auto", OCR: ocr}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Extract = %v, want the cancellation", err)
	}
}

// TestOCRRenderAndTextFailures uses a renderer that refuses page 2, alone or in a
// batch, and a document that has no text without OCR.
func TestOCRRenderAndTextFailures(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "three.pdf")
	script := `#!/bin/sh
case "$1" in
--version) echo "lit 2.21.5 (liteparse)" ;;
is-complex) echo '[{"page_number":1,"needs_ocr":true,"reasons":["scanned"]},{"page_number":2,"needs_ocr":true,"reasons":["scanned"]},{"page_number":3,"needs_ocr":true,"reasons":["scanned"]}]'; exit 1 ;;
parse) echo '{"total_pages":3,"pages":[{"page":1,"text":""},{"page":2,"text":""},{"page":3,"text":""}]}' ;;
screenshot)
  while [ $# -gt 0 ]; do
    [ "$1" = "-o" ] && out=$2
    [ "$1" = "--target-pages" ] && pages=$2
    shift
  done
  mkdir -p "$out"
  for p in $(echo "$pages" | tr , ' '); do
    [ "$p" = 2 ] && { echo "cannot render page 2" >&2; exit 1; }
    printf '\211PNG\r\n\032\npage' > "$out/page_$p.png"
  done ;;
esac
`
	ext := &extract.LiteParseExtractor{BinPath: writeExecutableScript(t, tmp, "lit-render", script), DisableAutoDownload: true, SkipPATH: true}
	ocr := &scriptedOCR{fn: func(_ context.Context, page int) (string, error) { return fmt.Sprintf("read %d", page), nil }}
	doc, err := ext.Extract(context.Background(), pdf, extract.ExtractOptions{OCRMode: "auto", OCR: ocr})
	if err != nil || doc.OCRReadPages != 2 || doc.OCRFailedPages != 1 || doc.OCRRetryablePages != 1 ||
		doc.Pages[0].Text != "read 1" || !doc.Pages[1].OCRFailed || doc.Pages[2].Text != "read 3" {
		t.Fatalf("one page cannot be rendered: %+v, %v", doc, err)
	}

	bad := &scriptedOCR{fn: func(context.Context, int) (string, error) {
		return "", fmt.Errorf("%w: %w", extract.ErrOCRTransient, extract.ErrOCRPageFailed)
	}}
	doc, err = ext.Extract(context.Background(), pdf, extract.ExtractOptions{OCRMode: "auto", OCR: bad})
	if !errors.Is(err, extract.ErrOCRTransient) || errors.Is(err, extract.ErrScannedNoText) || doc == nil || doc.OCRFailedPages != 3 {
		t.Fatalf("no text and no page read: %+v, %v; must not count as an empty scan", doc, err)
	}
}

func TestHarnessPageOCRErrorKinds(t *testing.T) {
	tmp := t.TempDir()
	png := writeFakePNG(t, tmp, "p.png", "x")
	hang := writeExecutableScript(t, tmp, "hang", "#!/bin/sh\nexec sleep 30\n")
	fail := writeExecutableScript(t, tmp, "fail", "#!/bin/sh\nexit 3\n")
	if _, err := os.Stat(hang); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, cmd         string
		down, late, usual bool
	}{
		{"missing command", filepath.Join(tmp, "none") + " {image}", true, false, false},
		{"hanging command", hang + " {image}", false, true, false},
		{"failing command", fail + " {image}", false, false, true},
	} {
		h := &extract.HarnessPageOCR{Command: tc.cmd, Timeout: 400 * time.Millisecond}
		_, err := h.OCRPage(context.Background(), png, 1)
		if !errors.Is(err, extract.ErrOCRTransient) || errors.Is(err, extract.ErrOCRUnavailable) != tc.down ||
			errors.Is(err, context.DeadlineExceeded) != tc.late || errors.Is(err, extract.ErrOCRPageFailed) ||
			tc.usual && !strings.Contains(err.Error(), "harness failed") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// checkedOCR is a backend that can be asked whether it works.
type checkedOCR struct {
	scriptedOCR
	down atomic.Bool
}

func (o *checkedOCR) CheckBackend(context.Context) error {
	if o.down.Load() {
		return errors.New("still down")
	}
	return nil
}

// TestOCRPageThatCrashesTheBackend: page 3 always takes the server down, and with
// it the pages that run at the same time.
func TestOCRPageThatCrashesTheBackend(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "ten.pdf")
	ext := &extract.LiteParseExtractor{BinPath: writeFakeTenPageLit(t, tmp, []int{1, 2, 3, 4, 5, 6}, filepath.Join(tmp, "shots")), DisableAutoDownload: true, SkipPATH: true}
	lost := fmt.Errorf("%w: %w: connection reset", extract.ErrOCRTransient, extract.ErrOCRUnavailable)
	var mu sync.Mutex
	asked := map[int]int{}
	ocr := &checkedOCR{}
	ocr.fn = func(_ context.Context, page int) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if asked[page]++; page == 3 || page <= 4 && asked[page] == 1 {
			return "", lost
		}
		return fmt.Sprintf("read %d", page), nil
	}
	run := extract.LimitOCROutage(ocr)
	opts := extract.ExtractOptions{OCRMode: "auto", OCR: run, OCRConcurrency: 4}
	for i := range 2 { // the second document finds a backend that is not given up
		doc, err := ext.Extract(context.Background(), pdf, opts)
		if err != nil || doc.OCRReadPages != 5 || doc.OCRFailedPages != 1 || doc.OCRRetryablePages != 1 || doc.OCRUnavailable || !doc.Pages[2].OCRFailed {
			t.Fatalf("document %d: %+v, %v; want only page 3 lost and no outage", i, doc, err)
		}
	}

	// Every page crashes it: the document ends early, the run does not.
	ocr.fn = func(context.Context, int) (string, error) { return "", lost }
	opts.OCRConcurrency = 1
	before := ocr.calls.Load()
	doc, err := ext.Extract(context.Background(), pdf, opts)
	if n := ocr.calls.Load() - before; err != nil || doc.OCRFailedPages != 6 || doc.OCRUnavailable || n != 2 {
		t.Fatalf("all pages crash: %+v, %v after %d requests, want 2", doc, err, n)
	}

	// The same errors from a backend that stays down are an outage.
	ocr.down.Store(true)
	if doc, err = ext.Extract(context.Background(), pdf, opts); err != nil || !doc.OCRUnavailable || doc.OCRFailedPages != 6 {
		t.Fatalf("backend down: %+v, %v", doc, err)
	}
}

func TestLlamaPageOCRCheckBackend(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()
	for _, url := range []string{srv.URL, srv.URL + "/v1/chat/completions"} {
		ocr := &extract.LlamaPageOCR{EndpointURL: url}
		for code, up := range map[int32]bool{200: true, 404: true, 502: false, 503: false} {
			status.Store(code)
			if err := ocr.CheckBackend(context.Background()); (err == nil) != up {
				t.Errorf("%s, HTTP %d: %v", url, code, err)
			}
		}
	}
	srv.Close()
	if err := (&extract.LlamaPageOCR{EndpointURL: srv.URL}).CheckBackend(context.Background()); err == nil {
		t.Error("a closed server counts as working")
	}
}

func TestOCRWithoutTempDirKeepsText(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "ten.pdf")
	ext := &extract.LiteParseExtractor{BinPath: writeFakeTenPageLit(t, tmp, []int{2}, filepath.Join(tmp, "shots")), DisableAutoDownload: true, SkipPATH: true}
	ocr := &scriptedOCR{fn: func(context.Context, int) (string, error) { return "read", nil }}
	t.Setenv("TMPDIR", filepath.Join(tmp, "missing"))
	doc, err := ext.Extract(context.Background(), pdf, extract.ExtractOptions{OCRMode: "auto", OCR: ocr})
	if err != nil || doc.OCRFailedPages != 1 || doc.OCRRetryablePages != 1 || strings.TrimSpace(doc.Pages[0].Text) == "" {
		t.Fatalf("Extract = %+v, %v; want the text of the other pages", doc, err)
	}
}
