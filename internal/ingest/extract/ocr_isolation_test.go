package extract_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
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

	// If the first pages always end the document, a retry starts at other ones.
	opts.OCR = &scriptedOCR{fn: func(_ context.Context, page int) (string, error) {
		if page <= 3 {
			return "", fmt.Errorf("%w: %w", extract.ErrOCRTransient, context.DeadlineExceeded)
		}
		return fmt.Sprintf("read %d", page), nil
	}}
	for attempt, want := range []int{0, 3, 3, 2} {
		opts.OCRAttempt = attempt
		if doc, err = ext.Extract(context.Background(), pdf, opts); err != nil || doc.OCRReadPages != want {
			t.Fatalf("attempt %d: %+v, %v, want %d pages", attempt, doc, err, want)
		}
		for i, p := range doc.Pages[:6] {
			if p.OCRUsed && p.Text != fmt.Sprintf("read %d", i+1) {
				t.Fatalf("attempt %d: page %d has %q", attempt, i+1, p.Text)
			}
		}
	}
	opts.OCRAttempt = 0

	// Quick failures of single pages do not end the document.
	opts.OCR = &scriptedOCR{fn: func(_ context.Context, page int) (string, error) {
		if page <= 4 {
			return "", fmt.Errorf("%w: exit status 1", extract.ErrOCRTransient)
		}
		return fmt.Sprintf("read %d", page), nil
	}}
	if doc, err = ext.Extract(context.Background(), pdf, opts); err != nil || doc.OCRReadPages != 2 || doc.OCRRetryablePages != 4 {
		t.Fatalf("quick failures: %+v, %v", doc, err)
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

// TestOCRRenderFailuresDoNotStarveLaterPages: a full window whose first pages
// cannot be rendered, bad pages spread over it, and one page that is left out of a
// batch without an error.
func TestOCRRenderFailuresDoNotStarveLaterPages(t *testing.T) {
	tmp := t.TempDir()
	const pages = 32
	var complexPages, textPages []string
	for p := 1; p <= pages; p++ {
		complexPages = append(complexPages, fmt.Sprintf(`{"page_number":%d,"needs_ocr":true,"reasons":["scanned"]}`, p))
		textPages = append(textPages, fmt.Sprintf(`{"page":%d,"text":""}`, p))
	}
	run := func(name, refuse string) (*extract.ExtractedDoc, error) {
		t.Helper()
		script := `#!/bin/sh
case "$1" in
--version) echo "lit 2.21.5 (liteparse)" ;;
is-complex) echo '[` + strings.Join(complexPages, ",") + `]'; exit 1 ;;
parse) echo '{"total_pages":32,"pages":[` + strings.Join(textPages, ",") + `]}' ;;
screenshot)
  while [ $# -gt 0 ]; do
    [ "$1" = "-o" ] && out=$2
    [ "$1" = "--target-pages" ] && pages=$2
    shift
  done
  mkdir -p "$out"
  for p in $(echo "$pages" | tr , ' '); do
    case " ` + refuse + ` " in *" $p "*) echo "cannot render page $p" >&2; exit 1 ;; esac
    [ "$p" = 20 ] && [ "$pages" != 20 ] && continue
    printf '\211PNG\r\n\032\npage' > "$out/page_$p.png"
  done ;;
esac
`
		ext := &extract.LiteParseExtractor{BinPath: writeExecutableScript(t, tmp, name, script), DisableAutoDownload: true, SkipPATH: true}
		ocr := &scriptedOCR{fn: func(_ context.Context, page int) (string, error) { return fmt.Sprintf("read %d", page), nil }}
		doc, err := ext.Extract(context.Background(), writeDummyPDF(t, tmp, name+".pdf"), extract.ExtractOptions{OCRMode: "auto", OCR: ocr})
		return doc, err
	}

	for name, refuse := range map[string]string{"first": "1 2 3", "spread": "1 7 13 19 25", "every-fourth": "4 8 12 16 24 28 32"} {
		doc, err := run("lit-"+name, refuse)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		bad := " " + refuse + " "
		for i, p := range doc.Pages {
			if want := strings.Contains(bad, fmt.Sprintf(" %d ", i+1)); p.OCRFailed != want {
				t.Errorf("%s: page %d failed = %v, want %v", name, i+1, p.OCRFailed, want)
			}
		}
	}

	all := make([]string, pages)
	for i := range all {
		all[i] = fmt.Sprint(i + 1)
	}
	if doc, err := run("lit-none", strings.Join(all, " ")); !errors.Is(err, extract.ErrOCRTransient) || doc.OCRFailedPages != pages {
		t.Fatalf("no page can be rendered: %+v, %v", doc, err)
	}
}

func TestHarnessPageOCRErrorKinds(t *testing.T) {
	tmp := t.TempDir()
	png := writeFakePNG(t, tmp, "p.png", "x")
	empty := filepath.Join(tmp, "empty.png")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (&extract.HarnessPageOCR{Command: "cat {image}"}).OCRPage(context.Background(), empty, 1); !errors.Is(err, extract.ErrOCRPageFailed) {
		t.Errorf("an empty image: %v", err)
	}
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

func (o *checkedOCR) CheckBackend(context.Context, error) error {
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
	if n := ocr.calls.Load() - before; err != nil || doc.OCRFailedPages != 6 || doc.OCRUnavailable || n != 6 {
		t.Fatalf("all pages crash: %+v, %v after %d requests, want two for each of three pages", doc, err, n)
	}

	// The same errors from a backend that stays down are an outage.
	ocr.down.Store(true)
	if doc, err = ext.Extract(context.Background(), pdf, opts); err != nil || !doc.OCRUnavailable || doc.OCRFailedPages != 6 {
		t.Fatalf("backend down: %+v, %v", doc, err)
	}
}

func TestLlamaPageOCRCheckBackend(t *testing.T) {
	const read = `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`
	var status atomic.Int32
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	ocr := &extract.LlamaPageOCR{EndpointURL: srv.URL, RetryDelays: []time.Duration{time.Millisecond}}
	for _, tc := range []struct {
		status int32
		body   string
		works  bool
	}{
		{200, read, true},
		{200, strings.Replace(read, "stop", "length", 1), true},
		{200, strings.Replace(read, `"x"`, `""`, 1), true},
		{400, "", true},
		{500, "", false},
		{503, "", false},
	} {
		status.Store(tc.status)
		body.Store(tc.body)
		if err := ocr.CheckBackend(context.Background(), nil); (err == nil) != tc.works {
			t.Errorf("HTTP %d %s: %v", tc.status, tc.body, err)
		}
	}
	srv.Close()
	if err := ocr.CheckBackend(context.Background(), nil); err == nil {
		t.Error("a closed server counts as working")
	}
}

// TestFakeLlamaServer is no test: TestOCRManagedServerCrash runs this binary again
// as the managed server. It dies during any page whose image contains "crash".
func TestFakeLlamaServer(t *testing.T) {
	if os.Getenv("TREEDB_TEST_FAKE_LLAMA") == "" {
		t.Skip("helper process")
	}
	port := ""
	for i, a := range os.Args {
		if a == "--port" {
			port = os.Args[i+1]
		}
	}
	err := http.ListenAndServe("127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if _, rest, ok := strings.Cut(string(raw), "base64,"); ok {
			data, _, _ := strings.Cut(rest, `"`)
			if img, _ := base64.StdEncoding.DecodeString(data); strings.Contains(string(img), "crash") {
				os.Exit(3)
			}
			time.Sleep(20 * time.Millisecond) // so that pages run beside each other
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"read"},"finish_reason":"stop"}]}`))
	}))
	t.Fatal(err)
}

func TestOCRManagedServerCrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "six.pdf")
	t.Setenv("TREEDB_LLAMA_SERVER_BIN", writeExecutableScript(t, tmp, "llama-server",
		"#!/bin/sh\nTREEDB_TEST_FAKE_LLAMA=1 exec '"+os.Args[0]+"' -test.run='^TestFakeLlamaServer$' -- \"$@\"\n"))
	// Six scanned pages; the named ones crash the server.
	lit := func(name string, pages int, crash ...int) *extract.LiteParseExtractor {
		var complexity, text []string
		for p := 1; p <= pages; p++ {
			complexity = append(complexity, fmt.Sprintf(`{"page_number":%d,"needs_ocr":true,"reasons":["scanned"]}`, p))
			text = append(text, fmt.Sprintf(`{"page":%d,"text":"own %d"}`, p, p))
		}
		script := `#!/bin/sh
case "$1" in
--version) echo "lit 2.21.5 (liteparse)" ;;
is-complex) echo '[` + strings.Join(complexity, ",") + `]'; exit 1 ;;
parse) echo '{"total_pages":` + fmt.Sprint(pages) + `,"pages":[` + strings.Join(text, ",") + `]}' ;;
screenshot)
  while [ $# -gt 0 ]; do
    [ "$1" = "-o" ] && out=$2
    [ "$1" = "--target-pages" ] && pages=$2
    shift
  done
  mkdir -p "$out"
  for p in $(echo "$pages" | tr , ' '); do
    word=fine
    case " ` + strings.Trim(fmt.Sprint(crash), "[]") + ` " in *" $p "*) word=crash ;; esac
    printf '\211PNG\r\n\032\n%s' "$word" > "$out/page_$p.png"
  done ;;
esac
`
		return &extract.LiteParseExtractor{BinPath: writeExecutableScript(t, tmp, name, script), DisableAutoDownload: true, SkipPATH: true}
	}
	mgr := localembed.NewManager()
	defer mgr.Shutdown()
	model := filepath.Join(tmp, "model.gguf")
	if err := os.WriteFile(model, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := extract.LimitOCROutage(&extract.LlamaPageOCR{
		Manager: mgr, RetryDelays: []time.Duration{50 * time.Millisecond, 200 * time.Millisecond},
		Spec: localembed.Spec{Model: "fake", ArtifactFile: model, ParallelSlots: 4},
	})
	opts := extract.ExtractOptions{OCRMode: "auto", OCR: run, OCRConcurrency: 2}

	// While one document crashes the server again and again, another one with a
	// single page is read beside it.
	bad, small := lit("lit-bad", 6, 3, 5), lit("lit-small", 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			if doc, err := small.Extract(context.Background(), pdf, opts); err != nil || doc.OCRReadPages != 1 {
				t.Errorf("the document beside it: %+v, %v", doc, err)
				return
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	doc, err := bad.Extract(context.Background(), pdf, opts)
	close(stop)
	<-done
	if err != nil || doc.OCRReadPages != 4 || doc.OCRFailedPages != 2 || doc.OCRRetryablePages != 2 || doc.OCRUnavailable ||
		!doc.Pages[2].OCRFailed || !doc.Pages[4].OCRFailed || doc.Pages[5].Text != "read" {
		t.Fatalf("Extract = %+v, %v; want only pages 3 and 5 lost", doc, err)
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
