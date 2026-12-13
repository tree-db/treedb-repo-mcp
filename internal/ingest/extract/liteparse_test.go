package extract_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/compress/gzip"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
)

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return p
}

func writeDummyPDF(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write dummy pdf: %v", err)
	}
	return p
}

func TestVerifyLiteParseBinaryRejectsLLVMLitAndAcceptsLiteParse(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. LLVM lit on Linux servers prints `lit 18.1.8` on --version and `LLVM Integrated Tester` on --help.
	llvmLit := writeExecutableScript(t, tmp, "llvm-lit", `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 18.1.8"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "usage: lit [options] tests..."
  echo "LLVM Integrated Tester for running test suites."
  exit 0
fi
exit 1
`)
	if ver, ok := extract.VerifyLiteParseBinary(ctx, llvmLit); ok {
		t.Fatalf("expected LLVM lit to be rejected, got ok=true ver=%q", ver)
	}

	// 2. Real crates-v2.21.5 LiteParse prints `lit 2.21.5` on --version and lists parse/screenshot/is-complex on --help.
	realLit := writeExecutableScript(t, tmp, "real-lit", `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "OSS document parsing tool (supports PDF, DOCX, XLSX, images, and more)"
  echo "Commands: parse, screenshot, is-complex"
  exit 0
fi
exit 1
`)
	ver, ok := extract.VerifyLiteParseBinary(ctx, realLit)
	if !ok || ver != "lit 2.21.5" {
		t.Fatalf("expected LiteParse binary accepted, got ok=%v ver=%q", ok, ver)
	}

	// 3. Explicit TREEDB_LIT_BIN pointing to LLVM lit fails closed.
	t.Setenv("TREEDB_LIT_BIN", llvmLit)
	if _, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		CacheDir:            filepath.Join(tmp, "cache"),
		DisableAutoDownload: true,
		SkipPATH:            true,
	}); err == nil {
		t.Fatalf("expected ResolveLiteParseBinary to reject LLVM lit in TREEDB_LIT_BIN")
	}

	// 4. PATH containing LLVM lit must be skipped and NOT returned.
	t.Setenv("TREEDB_LIT_BIN", "")
	llvmBinDir := filepath.Join(tmp, "llvm-path")
	if err := os.MkdirAll(llvmBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = writeExecutableScript(t, llvmBinDir, "lit", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "lit 18.1.8"; exit 0; fi
if [ "$1" = "--help" ]; then echo "LLVM Integrated Tester"; exit 0; fi
exit 1
`)
	t.Setenv("PATH", llvmBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		CacheDir:            filepath.Join(tmp, "empty-cache"),
		DisableAutoDownload: true,
	}); !errors.Is(err, extract.ErrExtractorUnavailable) {
		t.Fatalf("expected ErrExtractorUnavailable when PATH only has LLVM lit, got %v", err)
	}

	// 5. PATH containing verified LiteParse `lit` is accepted.
	lpBinDir := filepath.Join(tmp, "lp-path")
	if err := os.MkdirAll(lpBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lpPathBin := writeExecutableScript(t, lpBinDir, "lit", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "lit 2.21.5 (liteparse)"; exit 0; fi
exit 0
`)
	t.Setenv("PATH", lpBinDir+string(os.PathListSeparator)+llvmBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	gotBin, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		CacheDir:            filepath.Join(tmp, "empty-cache-2"),
		DisableAutoDownload: true,
	})
	if err != nil {
		t.Fatalf("ResolveLiteParseBinary from PATH: %v", err)
	}
	if gotBin != lpPathBin {
		t.Fatalf("got bin %q, want %q", gotBin, lpPathBin)
	}
}

func TestLiteParseExtractorIsComplexRC0AndRC1AndJSONMapping(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "paper.pdf")
	argsLog := filepath.Join(tmp, "args.log")

	// Script with rc=1 on is-complex (page 2 flagged as complex) and rich parse JSON (BBox + nested Outline).
	fakeLit := writeExecutableScript(t, tmp, "lit", fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  echo '[{"page_number":1,"text_length":420,"image_coverage":0.05,"needs_ocr":false,"reasons":[]},{"page_number":2,"text_length":12,"image_coverage":0.92,"needs_ocr":true,"reasons":["scanned","dense_diagram"]}]'
  exit 1
fi
if [ "$1" = "parse" ]; then
  cat <<'EOF'
{
  "total_pages": 2,
  "title": "Unified Field Notes",
  "author": "Ada Lovelace",
  "outline": [
    {"title": "Introduction", "page": 1, "children": [{"title": "Setup", "page": 1}]},
    {"title": "Experiments", "page": 2}
  ],
  "pages": [
    {
      "page": 1,
      "page_label": "i",
      "width": 600.0,
      "height": 800.0,
      "text": "# Introduction\n\nE\uFB03cient spatial parsing.",
      "textItems": [
        {"text": "Introduction", "x": 60.0, "y": 80.0, "width": 120.0, "height": 20.0},
        {"text": "Efficient", "x": 60.0, "y": 160.0, "width": 240.0, "height": 40.0}
      ]
    },
    {
      "page": 2,
      "page_label": "2",
      "width": 600.0,
      "height": 800.0,
      "text": "# Experiments\n\nMeasured latency 4.2ms.",
      "content_bounds": {"x": 30.0, "y": 40.0, "width": 540.0, "height": 720.0}
    }
  ]
}
EOF
  exit 0
fi
exit 2
`, argsLog))

	ext := &extract.LiteParseExtractor{
		BinPath:             fakeLit,
		DisableAutoDownload: true,
		SkipPATH:            true,
	}
	doc, err := ext.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract with rc=1 is-complex: %v", err)
	}
	if doc.Title != "Unified Field Notes" || doc.Author != "Ada Lovelace" {
		t.Fatalf("unexpected doc metadata: title=%q author=%q", doc.Title, doc.Author)
	}
	if doc.PageCount != 2 || len(doc.Pages) != 2 {
		t.Fatalf("unexpected page count: pageCount=%d len=%d", doc.PageCount, len(doc.Pages))
	}
	if doc.ComplexPageCount != 1 {
		t.Fatalf("ComplexPageCount = %d, want 1", doc.ComplexPageCount)
	}
	if doc.Pages[0].Complex || !doc.Pages[1].Complex || !strings.Contains(doc.Pages[1].ComplexityReason, "scanned") {
		t.Fatalf("unexpected complex flags: p1=%+v p2=%+v", doc.Pages[0], doc.Pages[1])
	}
	if !strings.Contains(doc.Pages[0].Text, "Efficient spatial parsing.") {
		t.Fatalf("expected ligature normalization on page 1, got %q", doc.Pages[0].Text)
	}
	// Verify union BBox on page 1: x=[60..300]/600=[0.1..0.5], y=[80..200]/800=[0.1..0.25].
	if len(doc.Pages[0].BBoxes) != 1 {
		t.Fatalf("expected 1 union bbox on page 1, got %+v", doc.Pages[0].BBoxes)
	}
	bb1 := doc.Pages[0].BBoxes[0]
	if bb1.Page != 1 || bb1.X0 != 0.1 || bb1.Y0 != 0.1 || bb1.X1 != 0.5 || bb1.Y1 != 0.25 {
		t.Fatalf("page 1 union bbox = %+v, want {Page:1 X0:0.1 Y0:0.1 X1:0.5 Y1:0.25}", bb1)
	}
	// Verify content_bounds fallback BBox on page 2.
	if len(doc.Pages[1].BBoxes) != 1 || doc.Pages[1].BBoxes[0].X0 != 0.05 || doc.Pages[1].BBoxes[0].X1 != 0.95 {
		t.Fatalf("page 2 content_bounds bbox = %+v", doc.Pages[1].BBoxes)
	}
	// Verify nested outline flattened with levels 1, 2, 1.
	if len(doc.Outline) != 3 || doc.Outline[0].Level != 1 || doc.Outline[1].Title != "Setup" || doc.Outline[1].Level != 2 || doc.Outline[2].Page != 2 {
		t.Fatalf("unexpected outline: %+v", doc.Outline)
	}
	// Verify `--no-ocr` and `--num-workers 2` and `--format json` were passed.
	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logged)
	if !strings.Contains(logStr, "parse --no-ocr --num-workers 2 --format json") {
		t.Fatalf("expected --no-ocr --num-workers 2 --format json in lit invocation, got:\n%s", logStr)
	}

	// Also verify rc=0 on is-complex (0 complex pages).
	fakeLitRC0 := writeExecutableScript(t, tmp, "lit-rc0", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "lit 2.21.5 (liteparse)"; exit 0; fi
if [ "$1" = "is-complex" ]; then
  echo '[{"page_number":1,"text_length":200,"needs_ocr":false,"reasons":[]}]'
  exit 0
fi
if [ "$1" = "parse" ]; then
  echo '{"total_pages":1,"pages":[{"page":1,"text":"Clean born-digital page."}]}'
  exit 0
fi
exit 2
`)
	ext0 := &extract.LiteParseExtractor{BinPath: fakeLitRC0, DisableAutoDownload: true, SkipPATH: true}
	doc0, err := ext0.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract with rc=0 is-complex: %v", err)
	}
	if doc0.ComplexPageCount != 0 || doc0.Pages[0].Complex {
		t.Fatalf("expected 0 complex pages on rc=0, got %+v", doc0)
	}
}

func TestLiteParseExtractor32PageWindowSplitting(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "rfc70.pdf")
	windowsLog := filepath.Join(tmp, "windows.log")

	// Simulate a 70-page PDF: is-complex emits 70 page entries, and parse emits pages for --target-pages "A-B".
	script70 := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  printf '['
  i=1
  while [ $i -le 70 ]; do
    if [ $i -gt 1 ]; then printf ','; fi
    printf '{"page_number":%d,"text_length":100,"needs_ocr":false,"reasons":[]}' $i
    i=$((i+1))
  done
  printf ']\n'
  exit 0
fi
if [ "$1" = "parse" ]; then
  target=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "--target-pages" ]; then
      target="$arg"
    fi
    prev="$arg"
  done
  echo "$target" >> __WINDOWS_LOG__
  start=${target%%-*}
  end=${target##*-}
  printf '{"total_pages":70,"pages":['
  i=$start
  first=1
  while [ $i -le $end ]; do
    if [ $first -eq 0 ]; then printf ','; fi
    first=0
    printf '{"page":%d,"text":"# Section %d\\n\\nDetailed analysis for page %d token_%d.\\n\\nDraft RFC Footer %d"}' $i $i $i $i $i
    i=$((i+1))
  done
  printf ']}\n'
  exit 0
fi
exit 2
`
	fakeLit := writeExecutableScript(t, tmp, "lit-70", strings.ReplaceAll(script70, "__WINDOWS_LOG__", fmt.Sprintf("%q", windowsLog)))

	ext := &extract.LiteParseExtractor{
		BinPath:             fakeLit,
		DisableAutoDownload: true,
		SkipPATH:            true,
	}
	doc, err := ext.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract 70-page PDF: %v", err)
	}
	if doc.PageCount != 70 || len(doc.Pages) != 70 {
		t.Fatalf("got PageCount=%d len(Pages)=%d, want 70", doc.PageCount, len(doc.Pages))
	}
	if doc.Pages[0].PageNum != 1 || doc.Pages[69].PageNum != 70 || !strings.Contains(doc.Pages[69].Text, "token_70") {
		t.Fatalf("unexpected boundary pages: first=%+v last=%+v", doc.Pages[0], doc.Pages[69])
	}

	rawWin, err := os.ReadFile(windowsLog)
	if err != nil {
		t.Fatal(err)
	}
	gotWindows := strings.Split(strings.TrimSpace(string(rawWin)), "\n")
	wantWindows := []string{"1-32", "33-64", "65-70"}
	if strings.Join(gotWindows, ",") != strings.Join(wantWindows, ",") {
		t.Fatalf("window ranges = %v, want %v", gotWindows, wantWindows)
	}
}

func TestRenderPagesPNG(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "slides.pdf")
	outDir := filepath.Join(tmp, "renders")
	cmdLog := filepath.Join(tmp, "screenshot.log")

	shotScript := `#!/bin/sh
echo "$@" >> __CMD_LOG__
if [ "$1" = "--version" ]; then echo "lit 2.21.5 (liteparse)"; exit 0; fi
if [ "$1" = "screenshot" ]; then
  out=""
  pages=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-o" ]; then out="$arg"; fi
    if [ "$prev" = "--target-pages" ]; then pages="$arg"; fi
    prev="$arg"
  done
  mkdir -p "$out"
  OLDIFS="$IFS"
  IFS=","
  for p in $pages; do
    printf '\211PNG\r\n\032\nfake_png_page_%s' "$p" > "$out/page_${p}.png"
  done
  IFS="$OLDIFS"
  exit 0
fi
exit 2
`
	fakeLit := writeExecutableScript(t, tmp, "lit-shot", strings.ReplaceAll(shotScript, "__CMD_LOG__", fmt.Sprintf("%q", cmdLog)))

	got, err := extract.RenderPagesPNG(ctx, fakeLit, pdfPath, []int{5, 2, 5}, 150, outDir)
	if err != nil {
		t.Fatalf("RenderPagesPNG: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 rendered PNGs, got %+v", got)
	}
	for _, pn := range []int{2, 5} {
		p, ok := got[pn]
		if !ok {
			t.Fatalf("missing rendered PNG for page %d", pn)
		}
		raw, err := os.ReadFile(p)
		if err != nil || !bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G'}) {
			t.Fatalf("page %d PNG invalid: err=%v len=%d", pn, err, len(raw))
		}
	}
	logged, _ := os.ReadFile(cmdLog)
	if !strings.Contains(string(logged), "screenshot --target-pages 2,5 --dpi 150 -o") {
		t.Fatalf("unexpected screenshot invocation: %s", string(logged))
	}
}

func TestLiteParseAutoDownloadSHA256AndNodeTagRejection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Reject node-* tags and unsafe path-traversal tags explicitly.
	t.Setenv("TREEDB_LIT_BIN", "")
	if _, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		Tag:                 "node-v2.21.5",
		CacheDir:            filepath.Join(tmp, "cache"),
		DisableAutoDownload: true,
		SkipPATH:            true,
	}); err == nil || !strings.Contains(err.Error(), "node-*") {
		t.Fatalf("expected node-* rejection error, got %v", err)
	}
	for _, badTag := range []string{"crates-../evil", "crates-v2/evil", "v2.21.5"} {
		if _, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
			Tag:                 badTag,
			CacheDir:            filepath.Join(tmp, "cache"),
			DisableAutoDownload: true,
			SkipPATH:            true,
		}); err == nil || !strings.Contains(err.Error(), "invalid LiteParse tag") {
			t.Fatalf("expected invalid tag rejection for %q, got %v", badTag, err)
		}
	}
	// Refuse unverified auto-download for an unpinned override tag without TREEDB_LIT_SHA256.
	t.Setenv("TREEDB_LIT_SHA256", "")
	if _, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		Tag:                     "crates-v9.9.9",
		CacheDir:                filepath.Join(tmp, "unverified-cache"),
		AllowAutoDownloadInTest: true,
		SkipPATH:                true,
	}); err == nil || !strings.Contains(err.Error(), "no pinned SHA-256 digest") {
		t.Fatalf("expected unverified auto-download refusal, got %v", err)
	}

	// Build an in-memory crates-* tar.gz with lit-<os>-<arch>/lit + libpdfium sibling.
	var platArch string
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/arm64":
		platArch = "lit-darwin-arm64"
	case "darwin/amd64":
		platArch = "lit-darwin-x64"
	case "linux/arm64":
		platArch = "lit-linux-arm64"
	case "linux/amd64":
		platArch = "lit-linux-x64"
	default:
		t.Skipf("unsupported test platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	var tarBuf bytes.Buffer
	gzw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gzw)
	litScript := []byte("#!/bin/sh\necho 'lit 2.21.5 (liteparse)'\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: platArch + "/lit",
		Mode: 0o755,
		Size: int64(len(litScript)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(litScript); err != nil {
		t.Fatal(err)
	}
	libName := "libpdfium.so"
	if runtime.GOOS == "darwin" {
		libName = "libpdfium.dylib"
	}
	libBody := []byte("fake-pdfium-shared-lib")
	if err := tw.WriteHeader(&tar.Header{
		Name: platArch + "/" + libName,
		Mode: 0o644,
		Size: int64(len(libBody)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(libBody); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	archiveBytes := tarBuf.Bytes()
	sum := sha256.Sum256(archiveBytes)
	wantSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/crates-v2.21.5/"+platArch+".tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archiveBytes)
	}))
	defer srv.Close()

	// Bad SHA-256 must fail closed.
	if _, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		CacheDir:                filepath.Join(tmp, "bad-sha-cache"),
		BaseURL:                 srv.URL,
		ExpectedSHA256:          strings.Repeat("0", 64),
		AllowAutoDownloadInTest: true,
		SkipPATH:                true,
	}); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}

	// Matching SHA-256 extracts both lit and bundled libpdfium into <cache>/lit-crates-v2.21.5/.
	cacheDir := filepath.Join(tmp, "good-cache")
	binPath, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		CacheDir:                cacheDir,
		BaseURL:                 srv.URL,
		ExpectedSHA256:          wantSHA,
		AllowAutoDownloadInTest: true,
		SkipPATH:                true,
	})
	if err != nil {
		t.Fatalf("ResolveLiteParseBinary auto-download: %v", err)
	}
	wantBin := filepath.Join(cacheDir, "lit-"+extract.DefaultLiteParseTag, "lit")
	if binPath != wantBin {
		t.Fatalf("binPath = %q, want %q", binPath, wantBin)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(binPath), libName)); err != nil {
		t.Fatalf("expected bundled %s extracted next to lit: %v", libName, err)
	}

	// Corrupt pre-existing cache dir must be replaced cleanly on rename conflict instead of returning a broken binary.
	corruptCache := filepath.Join(tmp, "corrupt-cache")
	corruptDest := filepath.Join(corruptCache, "lit-"+extract.DefaultLiteParseTag)
	if err := os.MkdirAll(corruptDest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDest, "lit"), []byte("#!/bin/sh\necho 'lit 18.1.8'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	healedBin, err := extract.ResolveLiteParseBinary(ctx, extract.LiteParseResolveOptions{
		CacheDir:                corruptCache,
		BaseURL:                 srv.URL,
		ExpectedSHA256:          wantSHA,
		AllowAutoDownloadInTest: true,
		SkipPATH:                true,
	})
	if err != nil {
		t.Fatalf("expected corrupt cache dir to self-heal, got %v", err)
	}
	if _, ok := extract.VerifyLiteParseBinary(ctx, healedBin); !ok {
		t.Fatalf("healed binary %q failed LiteParse verification", healedBin)
	}
}

func TestLiteParseOfflineFallbackToFallbackExtractor(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "offline.pdf")

	t.Setenv("TREEDB_LIT_BIN", "")
	t.Setenv("TREEDB_LIT_OFFLINE", "1")

	// Fallback with mocked pdftotext succeeds cleanly when lit is unavailable/offline.
	fakePDFToText := writeExecutableScript(t, tmp, "fake-pdftotext", `#!/bin/sh
printf 'Fallback extracted page 1\fFallback extracted page 2\f'
`)
	ext := &extract.LiteParseExtractor{
		CacheDir:            filepath.Join(tmp, "empty-cache"),
		DisableAutoDownload: true,
		SkipPATH:            true,
		Fallback: &extract.FallbackExtractor{
			Mode:          "pdftotext",
			PDFToTextPath: fakePDFToText,
		},
	}
	doc, err := ext.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("expected offline fallback to succeed, got %v", err)
	}
	if len(doc.Pages) != 2 || !strings.Contains(doc.Pages[0].Text, "Fallback extracted page 1") {
		t.Fatalf("unexpected fallback doc: %+v", doc)
	}

	// NewDefaultExtractor wires LiteParseExtractor for "", "auto", and "liteparse".
	// Explicit "liteparse" has no silent FallbackExtractor; "auto"/"" keep fallback.
	for _, mode := range []string{"", "auto", "liteparse"} {
		defExt := extract.NewDefaultExtractor(mode)
		lp, ok := defExt.(*extract.LiteParseExtractor)
		if !ok {
			t.Fatalf("NewDefaultExtractor(%q) = %T, want *extract.LiteParseExtractor", mode, defExt)
		}
		if mode == "liteparse" && lp.Fallback != nil {
			t.Fatalf("NewDefaultExtractor(liteparse) must not attach silent FallbackExtractor")
		}
		if mode != "liteparse" && lp.Fallback == nil {
			t.Fatalf("NewDefaultExtractor(%q) expected FallbackExtractor attached", mode)
		}
	}
	if _, ok := extract.NewDefaultExtractor("off").(*extract.FallbackExtractor); !ok {
		t.Fatalf("NewDefaultExtractor(off) should return *extract.FallbackExtractor")
	}
}

func TestDefaultToolsCacheDirNeverFallsBackToTmp(t *testing.T) {
	t.Setenv("TREEDB_TOOLS_CACHE_DIR", "")
	t.Setenv("TREEDB_LIT_CACHE_DIR", "")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")

	dir, err := extract.DefaultToolsCacheDir()
	if err == nil {
		t.Fatalf("expected error when no private cache dir env/home is available, got dir=%q", dir)
	}
	if strings.Contains(dir, os.TempDir()) && dir != "" {
		t.Fatalf("DefaultToolsCacheDir must never fall back to shared temp dir, got %q", dir)
	}

	// ResolveLiteParseBinary must also fail cleanly (not write into /tmp) when auto-downloading without a cache dir.
	t.Setenv("TREEDB_LIT_BIN", "")
	t.Setenv("TREEDB_LIT_OFFLINE", "")
	t.Setenv("TREEDB_LIT_AUTO_DOWNLOAD", "")
	if _, rErr := extract.ResolveLiteParseBinary(context.Background(), extract.LiteParseResolveOptions{
		AllowAutoDownloadInTest: true,
		SkipPATH:                true,
	}); rErr == nil || !strings.Contains(rErr.Error(), "cache dir") {
		t.Fatalf("expected private cache dir error on auto-download without HOME/cache env, got %v", rErr)
	}

	// Explicit TREEDB_LIT_CACHE_DIR is honored.
	customDir := filepath.Join(t.TempDir(), "custom-lit-cache")
	t.Setenv("TREEDB_LIT_CACHE_DIR", customDir)
	gotDir, err := extract.DefaultToolsCacheDir()
	if err != nil || gotDir != customDir {
		t.Fatalf("DefaultToolsCacheDir with TREEDB_LIT_CACHE_DIR = (%q, %v), want (%q, nil)", gotDir, err, customDir)
	}
}

func TestVerifyLiteParseBinaryCanceledOrTimedOutProbeDoesNotPoisonCache(t *testing.T) {
	tmp := t.TempDir()

	// 1. Pre-canceled context fails without poisoning subsequent live probe.
	liveLit := writeExecutableScript(t, tmp, "live-lit", `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
exit 1
`)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := extract.VerifyLiteParseBinary(canceledCtx, liveLit); ok {
		t.Fatalf("expected canceled probe to return ok=false")
	}
	if ver, ok := extract.VerifyLiteParseBinary(context.Background(), liveLit); !ok || ver != "lit 2.21.5 (liteparse)" {
		t.Fatalf("canceled probe poisoned cache: subsequent live probe got ok=%v ver=%q", ok, ver)
	}

	// 2. Mid-probe timeout fails without poisoning subsequent live probe on the same file.
	marker := filepath.Join(tmp, "slow-once.marker")
	slowOnceLit := writeExecutableScript(t, tmp, "slow-once-lit", fmt.Sprintf(`#!/bin/sh
if [ ! -f %q ]; then
  touch %q
  sleep 2
fi
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
exit 1
`, marker, marker))
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer shortCancel()
	if _, ok := extract.VerifyLiteParseBinary(shortCtx, slowOnceLit); ok {
		t.Fatalf("expected timed-out probe to return ok=false")
	}
	if ver, ok := extract.VerifyLiteParseBinary(context.Background(), slowOnceLit); !ok || ver != "lit 2.21.5 (liteparse)" {
		t.Fatalf("timed-out probe poisoned cache: subsequent live probe got ok=%v ver=%q", ok, ver)
	}
}

func TestLiteParseAutoFallbackCooldownStabilizesVersion(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "cooldown.pdf")

	t.Setenv("TREEDB_LIT_BIN", "")
	t.Setenv("TREEDB_LIT_OFFLINE", "")
	t.Setenv("TREEDB_LIT_AUTO_DOWNLOAD", "")

	var downloadHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloadHits.Add(1)
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	fakePDFToText := writeExecutableScript(t, tmp, "fake-pdftotext-cd", `#!/bin/sh
printf 'Cooldown page 1\fCooldown page 2\f'
`)
	fb := &extract.FallbackExtractor{
		Mode:          "pdftotext",
		PDFToTextPath: fakePDFToText,
	}
	ext := &extract.LiteParseExtractor{
		Mode:                    "auto",
		CacheDir:                filepath.Join(tmp, "empty-cache"),
		BaseURL:                 srv.URL,
		AllowAutoDownloadInTest: true,
		SkipPATH:                true,
		FallbackRetryCooldown:   2 * time.Second,
		Fallback:                fb,
	}

	// Before first failed provisioning attempt, auto mode advertises LiteParse version.
	if got := ext.Version(); got != "liteparse-"+extract.DefaultLiteParseTag {
		t.Fatalf("pre-fallback Version() = %q, want %q", got, "liteparse-"+extract.DefaultLiteParseTag)
	}

	// First Extract attempts provisioning (1 HTTP hit), fails, and falls back to pdftotext.
	doc1, err := ext.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("first Extract fallback: %v", err)
	}
	if len(doc1.Pages) != 2 {
		t.Fatalf("first Extract pages = %d, want 2", len(doc1.Pages))
	}
	if got := downloadHits.Load(); got != 1 {
		t.Fatalf("downloadHits after first Extract = %d, want 1", got)
	}

	// During fallback cooldown, Name() and Version() MUST report the effective fallback backend
	// so incremental sync SHA-256 skip does not bust on every sync!
	if got := ext.Name(); got != fb.Name() {
		t.Fatalf("fallback Name() = %q, want %q", got, fb.Name())
	}
	if got := ext.Version(); got != fb.Version() {
		t.Fatalf("fallback Version() = %q, want %q", got, fb.Version())
	}

	// Second Extract within cooldown reuses fallback immediately without hammering the download endpoint.
	doc2, err := ext.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil || len(doc2.Pages) != 2 {
		t.Fatalf("second Extract during cooldown failed: doc=%+v err=%v", doc2, err)
	}
	if got := downloadHits.Load(); got != 1 {
		t.Fatalf("downloadHits during cooldown = %d, want 1 (should skip retries during cooldown)", got)
	}

	// Resetting fallback state restores LiteParse provisioning attempts.
	ext.ResetFallbackState()
	if got := ext.Version(); got != "liteparse-"+extract.DefaultLiteParseTag {
		t.Fatalf("post-reset Version() = %q, want %q", got, "liteparse-"+extract.DefaultLiteParseTag)
	}
}

func TestLiteParseWindowStdoutOverflowSplitsAndPreservesNonCorruptError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "dense.pdf")
	rangesLog := filepath.Join(tmp, "ranges.log")

	// Mock lit emits ~200 bytes per page so 10-page and 8-page windows exceed MaxWindowStdoutBytes=450,
	// forcing recursive splitting down to 1-page windows (which each fit under 450 bytes).
	splitLit := writeExecutableScript(t, tmp, "split-lit", fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  printf '['
  i=1
  while [ "$i" -le 10 ]; do
    if [ "$i" -gt 1 ]; then printf ','; fi
    printf '{"page_number":%%d,"needs_ocr":false,"reasons":[]}' "$i"
    i=$((i+1))
  done
  printf ']\n'
  exit 0
fi
if [ "$1" = "parse" ]; then
  range="1-10"
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "--target-pages" ]; then
      range="$arg"
    fi
    prev="$arg"
  done
  echo "$range" >> %q
  start=${range%%-*}
  end=${range##*-}
  printf '{"total_pages":10,"pages":['
  i="$start"
  first=1
  while [ "$i" -le "$end" ]; do
    if [ "$first" -eq 0 ]; then printf ','; fi
    first=0
    printf '{"page":%%d,"text":"Dense page %%d content padding 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}' "$i" "$i"
    i=$((i+1))
  done
  printf ']}\n'
  exit 0
fi
exit 1
`, rangesLog))

	ext := &extract.LiteParseExtractor{
		BinPath:              splitLit,
		WindowPages:          10,
		MaxWindowStdoutBytes: 260,
		DisableAutoDownload:  true,
		SkipPATH:             true,
	}
	doc, err := ext.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("expected recursive window splitting to succeed, got %v", err)
	}
	if len(doc.Pages) != 10 {
		t.Fatalf("got %d pages after recursive split, want 10", len(doc.Pages))
	}
	logged, _ := os.ReadFile(rangesLog)
	logStr := string(logged)
	if !strings.Contains(logStr, "1-8") || !strings.Contains(logStr, "1-1") || !strings.Contains(logStr, "10-10") {
		t.Fatalf("expected recursive 10->8->1 split ranges in log, got:\n%s", logStr)
	}

	// Single-page overflow MUST NOT wrap ErrCorruptPDF (so ingest preserves previously indexed chunks).
	tinyExt := &extract.LiteParseExtractor{
		BinPath:              splitLit,
		WindowPages:          10,
		MaxWindowStdoutBytes: 80, // even 1 page exceeds 80 bytes
		DisableAutoDownload:  true,
		SkipPATH:             true,
	}
	_, err = tinyExt.Extract(ctx, pdfPath, extract.ExtractOptions{})
	if err == nil {
		t.Fatalf("expected error when 1-page stdout exceeds cap")
	}
	if errors.Is(err, extract.ErrCorruptPDF) {
		t.Fatalf("1-page stdout limit overflow must NOT wrap ErrCorruptPDF, got %v", err)
	}
	if !strings.Contains(err.Error(), "stdout exceeded limit") {
		t.Fatalf("unexpected 1-page stdout limit error: %v", err)
	}
}

func TestLiteParseEnrichesMissingTitleAndAuthorFromPDFInfo(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Mock lit omits title and author completely from parse JSON.
	noMetaLit := writeExecutableScript(t, tmp, "nometa-lit", `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  echo '[{"page_number":1,"needs_ocr":false,"reasons":[]}]'
  exit 0
fi
if [ "$1" = "parse" ]; then
  echo '{"total_pages":1,"pages":[{"page":1,"text":"Analytical engine note page body text."}]}'
  exit 0
fi
exit 1
`)

	ext := &extract.LiteParseExtractor{
		BinPath:             noMetaLit,
		DisableAutoDownload: true,
		SkipPATH:            true,
	}

	// 1. Literal strings with escaped parentheses + /Info indirect ref + competing outline /Title dict.
	pdf1 := filepath.Join(tmp, "literal-info.pdf")
	pdf1Body := "%PDF-1.7\n" +
		"1 0 obj\n<< /Title (Chapter 1 Bookmark) /Parent 9 0 R >>\nendobj\n" +
		"2 0 obj\n<< /Title (Notes on the \\(Analytical\\) Engine) /Author (Ada Lovelace) >>\nendobj\n" +
		"trailer\n<< /Info 2 0 R >>\n%%EOF\n"
	if err := os.WriteFile(pdf1, []byte(pdf1Body), 0o644); err != nil {
		t.Fatal(err)
	}
	doc1, err := ext.Extract(ctx, pdf1, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract literal-info.pdf: %v", err)
	}
	if doc1.Title != "Notes on the (Analytical) Engine" {
		t.Fatalf("doc1.Title = %q, want %q", doc1.Title, "Notes on the (Analytical) Engine")
	}
	if doc1.Author != "Ada Lovelace" {
		t.Fatalf("doc1.Author = %q, want %q", doc1.Author, "Ada Lovelace")
	}

	// 2. UTF-16BE hex strings in inline /Info dict.
	pdf2 := filepath.Join(tmp, "hex-info.pdf")
	pdf2Body := "%PDF-1.7\n" +
		"trailer\n<< /Info << /Title <FEFF0053007000650063> /Author <FEFF004100640061> >> >>\n%%EOF\n"
	if err := os.WriteFile(pdf2, []byte(pdf2Body), 0o644); err != nil {
		t.Fatal(err)
	}
	doc2, err := ext.Extract(ctx, pdf2, extract.ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract hex-info.pdf: %v", err)
	}
	if doc2.Title != "Spec" {
		t.Fatalf("doc2.Title = %q, want %q", doc2.Title, "Spec")
	}
	if doc2.Author != "Ada" {
		t.Fatalf("doc2.Author = %q, want %q", doc2.Author, "Ada")
	}
}
