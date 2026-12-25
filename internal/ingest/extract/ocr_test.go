package extract_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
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
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
)

func writeFakePNG(t *testing.T, dir, name string, payload string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	raw := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte(payload)...)
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatalf("write fake png: %v", err)
	}
	return p
}

func TestLlamaPageOCRRequestPayloadDecodeTimeoutAndLazyZeroWake(t *testing.T) {
	tmp := t.TempDir()
	pngPath := writeFakePNG(t, tmp, "page_3.png", "sample_image_bytes_for_page_3")
	rawPNG, err := os.ReadFile(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(rawPNG)

	// 1. Construction must NOT wake llama-server.
	mgr := localembed.NewManager()
	defer mgr.Shutdown()
	lazyOCR := &extract.LlamaPageOCR{Manager: mgr}
	if st := mgr.Status(); len(st) != 0 {
		t.Fatalf("expected 0 manager instances on LlamaPageOCR construction, got %+v", st)
	}
	if lazyOCR.Name() != "lightonocr-llama" || lazyOCR.Version() != localembed.LightOnOCR3Version {
		t.Fatalf("unexpected LlamaPageOCR identity: name=%q ver=%q", lazyOCR.Name(), lazyOCR.Version())
	}
	customPromptOCR := &extract.LlamaPageOCR{Prompt: "Custom OCR prompt"}
	if customPromptOCR.Version() == lazyOCR.Version() {
		t.Fatalf("expected custom Prompt to change LlamaPageOCR.Version(), both=%q", customPromptOCR.Version())
	}

	// 2. Mock loopback /v1/chat/completions verifying payload, temperature=0, verbatim prompt, finish_reason, and decode.
	var gotBody []byte
	var gotPath string
	var mode atomic.Int32 // 0=ok string, 1=ok array content, 2=empty, 3=slow timeout, 4=finish_reason length
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch mode.Load() {
		case 0:
			gotPath, gotBody = r.URL.Path, body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"# Theorem 1\n\n$$E = mc^2$$\n\n| A | B |\n|---|---|\n| 1 | 2 |"}}]}`))
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":[{"type":"text","text":"Line one"},{"type":"text","text":"Line two"}]}}]}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"   "}}]}`))
		case 3:
			time.Sleep(350 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"late"}}]}`))
		case 4:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"truncated partial transcription"}}]}`))
		}
	}))
	defer srv.Close()

	ocr := &extract.LlamaPageOCR{
		EndpointURL: srv.URL,
		Timeout:     5 * time.Second,
	}
	got, err := ocr.OCRPage(context.Background(), pngPath, 3)
	if err != nil {
		t.Fatalf("LlamaPageOCR.OCRPage: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("request path = %q, want /v1/chat/completions", gotPath)
	}
	if !strings.Contains(got, "$$E = mc^2$$") || !strings.Contains(got, "| A | B |") {
		t.Fatalf("unexpected decoded OCR output: %q", got)
	}

	// Validate request JSON structure using stdlib encoding/json (allowed in *_test.go as oracle).
	var reqMap map[string]any
	if err := json.Unmarshal(gotBody, &reqMap); err != nil {
		t.Fatalf("unmarshal request payload: %v", err)
	}
	if temp, ok := reqMap["temperature"].(float64); !ok || temp != 0 {
		t.Fatalf("expected temperature=0, got %#v", reqMap["temperature"])
	}
	if n, ok := reqMap["max_tokens"].(float64); !ok || n != 4096 {
		t.Fatalf("expected max_tokens=4096, got %#v", reqMap["max_tokens"])
	}
	if _, ok := reqMap["repeat_penalty"]; ok {
		t.Fatalf("first request must not change sampling, got %#v", reqMap["repeat_penalty"])
	}
	msgs, ok := reqMap["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("expected 1 user message, got %#v", reqMap["messages"])
	}
	parts := msgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("expected 2 content parts (image_url + text), got %#v", parts)
	}
	imgPart := parts[0].(map[string]any)
	if imgPart["type"] != "image_url" || imgPart["image_url"].(map[string]any)["url"] != wantDataURL {
		t.Fatalf("image_url mismatch: got %#v", imgPart)
	}
	txtPart := parts[1].(map[string]any)
	if txtPart["type"] != "text" || txtPart["text"] != extract.LightOnOCRVerbatimPrompt {
		t.Fatalf("prompt mismatch: got %#v want %q", txtPart["text"], extract.LightOnOCRVerbatimPrompt)
	}

	// 3. Array content parts decode cleanly.
	mode.Store(1)
	gotArr, err := ocr.OCRPage(context.Background(), pngPath, 3)
	if err != nil || gotArr != "Line one\nLine two" {
		t.Fatalf("array content decode = %q, err=%v", gotArr, err)
	}

	// 4. No text is no error if the page is blank. Otherwise the page was not read.
	mode.Store(2)
	for name, page := range map[string]struct {
		ink   int
		alpha uint8
		blank bool
	}{
		"white":           {0, 255, true},
		"specks":          {15, 255, true},
		"one small digit": {30, 255, false},
		"transparent":     {0, 0, false},
	} {
		img := image.NewNRGBA(image.Rect(0, 0, 1240, 1753))
		for i := range img.Pix {
			img.Pix[i] = 250
			if i%4 == 3 {
				img.Pix[i] = page.alpha
			}
		}
		for x := range page.ink {
			img.Set(100+x, 100, color.Black)
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(tmp, "blank.png")
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := ocr.OCRPage(context.Background(), path, 3); got != "" || (err == nil) != page.blank || (err != nil && !errors.Is(err, extract.ErrOCRPageFailed)) {
			t.Errorf("%s: %q, %v; blank = %v", name, got, err, page.blank)
		}
	}

	// 5. Truncated completion (finish_reason=length) fails closed with ErrOCRTransient.
	mode.Store(4)
	if _, err := ocr.OCRPage(context.Background(), pngPath, 3); !errors.Is(err, extract.ErrOCRTransient) {
		t.Fatalf("expected ErrOCRTransient on finish_reason=length, got %v", err)
	}

	// 6. Timeout fails closed with ErrOCRTransient.
	mode.Store(3)
	shortOCR := &extract.LlamaPageOCR{
		EndpointURL: srv.URL,
		Timeout:     80 * time.Millisecond,
	}
	if _, err := shortOCR.OCRPage(context.Background(), pngPath, 3); !errors.Is(err, extract.ErrOCRTransient) {
		t.Fatalf("expected ErrOCRTransient on timeout, got %v", err)
	}
}

func TestHarnessPageOCRIsolationRecursionGuardTimeoutAndCleanup(t *testing.T) {
	tmp := t.TempDir()
	workspaceDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pngPath := writeFakePNG(t, workspaceDir, "page_7.png", "harness_png_payload")
	reportFile := filepath.Join(tmp, "report.txt")

	// Script records its cwd, TREEDB_PDF_OCR_CHILD, arg1, and directory listing, then prints OCR text.
	scriptPath := writeExecutableScript(t, tmp, "fake-ocr-cmd.sh", fmt.Sprintf(`#!/bin/sh
{
  echo "PWD=$(pwd)"
  echo "CHILD=$TREEDB_PDF_OCR_CHILD"
  echo "ARG1=$1"
  echo "PAGE=$TREEDB_PDF_OCR_PAGE"
  echo "LS=$(ls -1)"
} > %q
echo "Harness transcribed page $TREEDB_PDF_OCR_PAGE"
`, reportFile))

	// 1. Normal execution with {image} placeholder: isolated temp dir, TREEDB_PDF_OCR_CHILD=1, cleanup after return.
	h := &extract.HarnessPageOCR{
		Command: scriptPath + " {image}",
		Timeout: 5 * time.Second,
	}
	got, err := h.OCRPage(context.Background(), pngPath, 7)
	if err != nil {
		t.Fatalf("HarnessPageOCR.OCRPage: %v", err)
	}
	if got != "Harness transcribed page 7" {
		t.Fatalf("unexpected harness output: %q", got)
	}

	rawReport, err := os.ReadFile(reportFile)
	if err != nil {
		t.Fatalf("read harness report: %v", err)
	}
	report := string(rawReport)
	var childPWD, childArg1 string
	for _, line := range strings.Split(strings.TrimSpace(report), "\n") {
		if strings.HasPrefix(line, "PWD=") {
			childPWD = strings.TrimPrefix(line, "PWD=")
		}
		if strings.HasPrefix(line, "ARG1=") {
			childArg1 = strings.TrimPrefix(line, "ARG1=")
		}
	}
	if childPWD == "" || childPWD == workspaceDir || !strings.Contains(filepath.Base(childPWD), "treedb-ocr-harness-") {
		t.Fatalf("expected isolated temp cmd.Dir, got PWD=%q (workspace=%q)", childPWD, workspaceDir)
	}
	if filepath.Base(childArg1) != "page_7.png" || filepath.Base(filepath.Dir(childArg1)) != filepath.Base(childPWD) {
		t.Fatalf("expected ARG1 inside %q as page_7.png, got %q", childPWD, childArg1)
	}
	if !strings.Contains(report, "CHILD=1") {
		t.Fatalf("expected TREEDB_PDF_OCR_CHILD=1 in child env, got:\n%s", report)
	}
	if !strings.Contains(report, "LS=page_7.png") {
		t.Fatalf("expected isolated dir to contain only page_7.png, got:\n%s", report)
	}
	// Verify defer os.RemoveAll cleaned up the temp directory.
	if _, err := os.Stat(childPWD); !os.IsNotExist(err) {
		t.Fatalf("expected isolated temp dir %q to be removed after OCRPage, stat err=%v", childPWD, err)
	}

	// 2. Omitted {image} still passes isolated image as final arg safely, and {{image}}/{{page}} expand cleanly.
	hImplicit := &extract.HarnessPageOCR{
		Command: scriptPath,
		Timeout: 5 * time.Second,
	}
	got2, err := hImplicit.OCRPage(context.Background(), pngPath, 2)
	if err != nil || got2 != "Harness transcribed page 2" {
		t.Fatalf("implicit arg harness failed: got=%q err=%v", got2, err)
	}
	rawReport2, err := os.ReadFile(reportFile)
	if err != nil {
		t.Fatalf("read implicit report: %v", err)
	}
	var pwd2, arg1_2 string
	for _, line := range strings.Split(strings.TrimSpace(string(rawReport2)), "\n") {
		if strings.HasPrefix(line, "PWD=") {
			pwd2 = strings.TrimPrefix(line, "PWD=")
		}
		if strings.HasPrefix(line, "ARG1=") {
			arg1_2 = strings.TrimPrefix(line, "ARG1=")
		}
	}
	if filepath.Base(arg1_2) != "page_2.png" || filepath.Base(filepath.Dir(arg1_2)) != filepath.Base(pwd2) {
		t.Fatalf("implicit ARG1=%q, want inside %q as page_2.png", arg1_2, pwd2)
	}

	doubleBraceScript := writeExecutableScript(t, tmp, "brace-ocr.sh", "#!/bin/sh\necho \"img=$(basename \"$1\") page=$2\"\n")
	hDouble := &extract.HarnessPageOCR{
		Command: doubleBraceScript + " {{image}} {{page}}",
		Timeout: 5 * time.Second,
	}
	gotDouble, err := hDouble.OCRPage(context.Background(), pngPath, 9)
	if err != nil || gotDouble != "img=page_9.png page=9" {
		t.Fatalf("{{image}}/{{page}} harness got=%q err=%v", gotDouble, err)
	}

	// 2b. Exit 0 with empty stdout (pure illustration page) returns ("", nil), NOT ErrOCRTransient.
	emptyScript := writeExecutableScript(t, tmp, "empty-ocr.sh", "#!/bin/sh\nexit 0\n")
	hEmpty := &extract.HarnessPageOCR{
		Command: emptyScript + " {image}",
		Timeout: 5 * time.Second,
	}
	if gotEmpty, err := hEmpty.OCRPage(context.Background(), pngPath, 4); err != nil || gotEmpty != "" {
		t.Fatalf("exit-0 empty stdout expected (\"\", nil), got (%q, %v)", gotEmpty, err)
	}

	// 3. Recursion guard rejects immediately when TREEDB_PDF_OCR_CHILD=1 is already set.
	t.Setenv(extract.OCRChildEnvVar, "1")
	if _, err := h.OCRPage(context.Background(), pngPath, 7); !errors.Is(err, extract.ErrOCRRecursionGuard) {
		t.Fatalf("expected ErrOCRRecursionGuard when TREEDB_PDF_OCR_CHILD=1, got %v", err)
	}
	t.Setenv(extract.OCRChildEnvVar, "")

	// 4. Timeout fails closed with ErrOCRTransient even when a background descendant holds stdout/stderr open.
	slowScript := writeExecutableScript(t, tmp, "slow-ocr.sh", "#!/bin/sh\n(sleep 2) &\nsleep 2\necho late\n")
	hSlow := &extract.HarnessPageOCR{
		Command: slowScript + " {image}",
		Timeout: 100 * time.Millisecond,
	}
	start := time.Now()
	if _, err := hSlow.OCRPage(context.Background(), pngPath, 1); !errors.Is(err, extract.ErrOCRTransient) {
		t.Fatalf("expected ErrOCRTransient on harness timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 800*time.Millisecond {
		t.Fatalf("harness timeout with background descendant took %v, want < 800ms", elapsed)
	}
}

type recordingPageOCR struct {
	version          string
	delay            time.Duration
	failPage         int
	mu               sync.Mutex
	pagesCalled      []int
	inFlight         int
	maxConcurrent    int
	deadlineExceeded int
	maxCallDuration  time.Duration
}

func (r *recordingPageOCR) Name() string    { return "recording-ocr" }
func (r *recordingPageOCR) Version() string { return r.version }
func (r *recordingPageOCR) OCRPage(ctx context.Context, imagePath string, pageNum int) (string, error) {
	start := time.Now()
	if _, err := os.Stat(imagePath); err != nil {
		return "", fmt.Errorf("missing image %s: %w", imagePath, err)
	}
	r.mu.Lock()
	r.inFlight++
	if r.inFlight > r.maxConcurrent {
		r.maxConcurrent = r.inFlight
	}
	r.pagesCalled = append(r.pagesCalled, pageNum)
	r.mu.Unlock()
	defer func() {
		elapsed := time.Since(start)
		r.mu.Lock()
		r.inFlight--
		if elapsed > r.maxCallDuration {
			r.maxCallDuration = elapsed
		}
		r.mu.Unlock()
	}()
	if r.delay > 0 {
		timer := time.NewTimer(r.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				r.mu.Lock()
				r.deadlineExceeded++
				r.mu.Unlock()
			}
			return "", ctx.Err()
		}
	}
	if r.failPage > 0 && pageNum == r.failPage {
		return "", fmt.Errorf("%w: simulated backend error on page %d", extract.ErrOCRTransient, pageNum)
	}
	return fmt.Sprintf("OCR_TRANSCRIPTION_PAGE_%d", pageNum), nil
}

func writeFakeTenPageLit(t *testing.T, dir string, complexPages []int, screenshotLog string) string {
	t.Helper()
	isComplex := make(map[int]bool, len(complexPages))
	for _, p := range complexPages {
		isComplex[p] = true
	}
	var icParts []string
	var parseParts []string
	for p := 1; p <= 10; p++ {
		if isComplex[p] {
			icParts = append(icParts, fmt.Sprintf(`{"page_number":%d,"text_length":10,"image_coverage":0.9,"needs_ocr":true,"reasons":["scanned_formula"]}`, p))
		} else {
			icParts = append(icParts, fmt.Sprintf(`{"page_number":%d,"text_length":300,"image_coverage":0.02,"needs_ocr":false,"reasons":[]}`, p))
		}
		parseParts = append(parseParts, fmt.Sprintf(`{"page":%d,"text":"# Chapter %c\n\nDigital text for page %d with distinct topic %c."}`, p, 'A'+p-1, p, 'A'+p-1))
	}
	icRC := 0
	if len(complexPages) > 0 {
		icRC = 1
	}
	icJSON := "[" + strings.Join(icParts, ",") + "]"
	parseJSON := fmt.Sprintf(`{"total_pages":10,"title":"Ten Page Paper","pages":[%s]}`, strings.Join(parseParts, ","))

	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  printf '%%s\n' '%s'
  exit %d
fi
if [ "$1" = "parse" ]; then
  printf '%%s\n' '%s'
  exit 0
fi
if [ "$1" = "screenshot" ]; then
  echo "$@" >> %q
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
    printf '\211PNG\r\n\032\npage_%%s' "$p" > "$out/page_${p}.png"
  done
  IFS="$OLDIFS"
  exit 0
fi
exit 2
`, icJSON, icRC, parseJSON, screenshotLog)

	return writeExecutableScript(t, dir, fmt.Sprintf("lit-%d", len(complexPages)), script)
}

func TestSelectiveOCROrchestrationModesConcurrencyAndCaps(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pdfPath := writeDummyPDF(t, tmp, "ten_pages.pdf")

	// (a) Clean digital PDF (0 complex pages): 0 RenderPagesPNG and 0 OCRPage calls!
	shotLogClean := filepath.Join(tmp, "shot_clean.log")
	litClean := writeFakeTenPageLit(t, tmp, nil, shotLogClean)
	ocrClean := &recordingPageOCR{version: "rec-v1"}
	extClean := &extract.LiteParseExtractor{BinPath: litClean, DisableAutoDownload: true, SkipPATH: true}
	docClean, err := extClean.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode: "auto",
		OCR:     ocrClean,
	})
	if err != nil {
		t.Fatalf("Extract clean digital PDF: %v", err)
	}
	if len(ocrClean.pagesCalled) != 0 {
		t.Fatalf("expected 0 OCRPage calls on clean digital PDF, got %v", ocrClean.pagesCalled)
	}
	if _, err := os.Stat(shotLogClean); !os.IsNotExist(err) {
		t.Fatalf("expected 0 RenderPagesPNG (screenshot) calls on clean digital PDF, log exists")
	}
	if docClean.ExtractionQuality != "liteparse" {
		t.Fatalf("clean digital quality = %q, want liteparse", docClean.ExtractionQuality)
	}

	// (b) 10-page PDF with 2 complex pages (pages 3 and 8) in "auto" mode:
	// OCRs ONLY those 2 pages with bounded concurrency <= 2.
	shotLogAuto := filepath.Join(tmp, "shot_auto.log")
	litMixed := writeFakeTenPageLit(t, tmp, []int{3, 8}, shotLogAuto)
	ocrAuto := &recordingPageOCR{version: "rec-v1", delay: 30 * time.Millisecond}
	extMixed := &extract.LiteParseExtractor{BinPath: litMixed, DisableAutoDownload: true, SkipPATH: true}
	docAuto, err := extMixed.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode:        "auto",
		OCR:            ocrAuto,
		OCRConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("Extract mixed auto OCR: %v", err)
	}
	if len(ocrAuto.pagesCalled) != 2 {
		t.Fatalf("expected exactly 2 OCRPage calls in auto mode, got %v", ocrAuto.pagesCalled)
	}
	if ocrAuto.maxConcurrent > 2 {
		t.Fatalf("max OCR concurrency = %d, want <= 2", ocrAuto.maxConcurrent)
	}
	for _, p := range docAuto.Pages {
		if p.PageNum == 3 || p.PageNum == 8 {
			if !p.OCRUsed || p.Text != fmt.Sprintf("OCR_TRANSCRIPTION_PAGE_%d", p.PageNum) {
				t.Fatalf("page %d expected OCRUsed=true with OCR text, got %+v", p.PageNum, p)
			}
		} else {
			if p.OCRUsed || !strings.Contains(p.Text, "Digital text for page") {
				t.Fatalf("page %d expected digital text without OCR, got %+v", p.PageNum, p)
			}
		}
	}
	if docAuto.ExtractionQuality != "liteparse_ocr" {
		t.Fatalf("auto OCR quality = %q, want liteparse_ocr", docAuto.ExtractionQuality)
	}
	if !strings.Contains(docAuto.ExtractorVersion, "+ocr:auto:rec-v1") {
		t.Fatalf("expected OCR version in ExtractorVersion, got %q", docAuto.ExtractorVersion)
	}
	shotRaw, err := os.ReadFile(shotLogAuto)
	if err != nil || !strings.Contains(string(shotRaw), "--target-pages 3,8 --dpi 150") {
		t.Fatalf("expected screenshot for pages 3,8 at 150 DPI, got err=%v log=%q", err, string(shotRaw))
	}

	// (c) "all" mode OCRs all pages up to OCRMaxPages with bounded concurrency <= 2.
	ocrAll := &recordingPageOCR{version: "rec-v1", delay: 15 * time.Millisecond}
	docAll, err := extMixed.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode:        "all",
		OCR:            ocrAll,
		OCRConcurrency: 2,
		OCRMaxPages:    4,
	})
	if err != nil {
		t.Fatalf("Extract all mode OCR: %v", err)
	}
	if len(ocrAll.pagesCalled) != 4 {
		t.Fatalf("expected 4 OCRPage calls (capped by OCRMaxPages=4), got %v", ocrAll.pagesCalled)
	}
	if ocrAll.maxConcurrent > 2 {
		t.Fatalf("max OCR concurrency in all mode = %d, want <= 2", ocrAll.maxConcurrent)
	}
	for i := 0; i < 4; i++ {
		if !docAll.Pages[i].OCRUsed {
			t.Fatalf("page %d expected OCRUsed=true in all mode", i+1)
		}
	}
	for i := 4; i < 10; i++ {
		if docAll.Pages[i].OCRUsed {
			t.Fatalf("page %d beyond OCRMaxPages=4 should not be OCR'd", i+1)
		}
	}

	// (d) "off" mode: 0 OCR calls and 0 screenshots even with complex pages.
	shotLogOff := filepath.Join(tmp, "shot_off.log")
	litOff := writeFakeTenPageLit(t, tmp, []int{3, 8}, shotLogOff)
	ocrOff := &recordingPageOCR{version: "rec-v1"}
	extOff := &extract.LiteParseExtractor{BinPath: litOff, DisableAutoDownload: true, SkipPATH: true}
	docOff, err := extOff.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode: "off",
		OCR:     ocrOff,
	})
	if err != nil {
		t.Fatalf("Extract off mode: %v", err)
	}
	if len(ocrOff.pagesCalled) != 0 {
		t.Fatalf("expected 0 OCR calls in off mode, got %v", ocrOff.pagesCalled)
	}
	if _, err := os.Stat(shotLogOff); !os.IsNotExist(err) {
		t.Fatalf("expected 0 screenshots in off mode")
	}
	if strings.Contains(docOff.ExtractorVersion, "+ocr:") {
		t.Fatalf("off mode ExtractorVersion must not include +ocr:, got %q", docOff.ExtractorVersion)
	}

	// (e) A page that OCR cannot read costs that page: it keeps its own text and is
	// marked, page 3 is read as usual.
	ocrFail := &recordingPageOCR{version: "rec-v1", failPage: 8}
	docFail, err := extMixed.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode: "auto",
		OCR:     ocrFail,
	})
	if err != nil {
		t.Fatalf("Extract with one failing page: %v", err)
	}
	if p3, p8 := docFail.Pages[2], docFail.Pages[7]; !p3.OCRUsed || p3.OCRFailed || p3.Text != "OCR_TRANSCRIPTION_PAGE_3" ||
		p8.OCRUsed || !p8.OCRFailed || !strings.Contains(p8.Text, "Digital text for page 8") {
		t.Fatalf("one failing page: page 3 = %+v, page 8 = %+v", p3, p8)
	}
	if docFail.OCRReadPages != 1 || docFail.OCRFailedPages != 1 || docFail.OCRRetryablePages != 1 || docFail.OCRUnavailable ||
		docFail.ExtractionQuality != "liteparse_ocr_partial" || !strings.Contains(docFail.OCRError, "page 8") {
		t.Fatalf("one failing page is reported as %+v", docFail)
	}

	// (f) Slow injected PageOCR is stopped by ExtractOptions.OCRTimeout.
	// Measure OCRPage cancellation directly instead of wall-clocking the
	// surrounding lit is-complex/parse/screenshot shell subprocesses.
	const slowDelay = 5 * time.Second
	ocrSlow := &recordingPageOCR{version: "rec-slow", delay: slowDelay}
	if docSlow, err := extMixed.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode:    "auto",
		OCR:        ocrSlow,
		OCRTimeout: 50 * time.Millisecond,
	}); err != nil || docSlow.OCRFailedPages != 2 {
		t.Fatalf("slow injected PageOCR = %+v, %v; want 2 failed pages", docSlow, err)
	}
	ocrSlow.mu.Lock()
	gotCanceled := ocrSlow.deadlineExceeded
	gotMaxCall := ocrSlow.maxCallDuration
	ocrSlow.mu.Unlock()
	if gotCanceled != 2 {
		t.Fatalf("expected both slow OCRPage calls to fail with context.DeadlineExceeded, got %d", gotCanceled)
	}
	if gotMaxCall >= 2*time.Second {
		t.Fatalf("expected OCRTimeout=50ms to cancel slow injected PageOCR well before %v, max call took %v", slowDelay, gotMaxCall)
	}

	// (g) Harness exiting 0 with empty stdout preserves existing digital text on complex page and continues indexing.
	emptyHarnessScript := writeExecutableScript(t, tmp, "empty-page-ocr.sh", "#!/bin/sh\nexit 0\n")
	docEmptyHarness, err := extMixed.Extract(ctx, pdfPath, extract.ExtractOptions{
		OCRMode: "cmd",
		OCR:     &extract.HarnessPageOCR{Command: emptyHarnessScript + " {image}", Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("expected empty-stdout exit-0 harness to succeed, got %v", err)
	}
	if !docEmptyHarness.Pages[2].OCRUsed || !strings.Contains(docEmptyHarness.Pages[2].Text, "Digital text for page 3") {
		t.Fatalf("expected page 3 digital text preserved when harness outputs empty text, got %+v", docEmptyHarness.Pages[2])
	}
}

func TestLlamaPageOCRStripsEmptyThinkWrapper(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "page_1.png")
	if err := os.WriteFile(imgPath, []byte("fake-png"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"<think>\n</think>\n\n# Attention Is All You Need\n\nBody text."}}]}`))
	}))
	defer srv.Close()

	ocr := &extract.LlamaPageOCR{EndpointURL: srv.URL}
	got, err := ocr.OCRPage(context.Background(), imgPath, 1)
	if err != nil {
		t.Fatalf("OCRPage: %v", err)
	}
	want := "# Attention Is All You Need\n\nBody text."
	if got != want {
		t.Fatalf("OCRPage = %q, want %q", got, want)
	}

	// Non-empty <think> containing characters whose UTF-8 lowercase expands (Ⱥ -> ⱥ)
	// must be preserved verbatim without any slice-bounds panic.
	nonEmpty := "<think>" + strings.Repeat("Ⱥ", 20) + "</think>\nBody"
	srvUnicode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"` + strings.ReplaceAll(nonEmpty, "\n", `\n`) + `"}}]}`))
	}))
	defer srvUnicode.Close()
	ocr2 := &extract.LlamaPageOCR{EndpointURL: srvUnicode.URL}
	got2, err := ocr2.OCRPage(context.Background(), imgPath, 1)
	if err != nil {
		t.Fatalf("OCRPage unicode non-empty think: %v", err)
	}
	if got2 != nonEmpty {
		t.Fatalf("OCRPage unicode non-empty think = %q, want %q", got2, nonEmpty)
	}
}

// TestLlamaPageOCRRetries pins, for every kind of failure, how often a page is
// requested and how the final error is classified.
func TestLlamaPageOCRRetries(t *testing.T) {
	pngPath := writeFakePNG(t, t.TempDir(), "page_1.png", "x")
	const okBody = `{"choices":[{"finish_reason":"stop","message":{"content":"page text"}}]}`
	const cutBody = `{"choices":[{"finish_reason":"length","message":{"content":"and and and"}}]}`
	const emptyBody = `{"choices":[{"finish_reason":"stop","message":{"content":""}}]}`
	const ctxFull = `{"error":{"code":500,"message":"Context size has been exceeded.","type":"server_error"}}`
	type reply struct {
		status int
		body   string
	}
	drop := reply{status: -1} // close the connection without an answer
	for _, tc := range []struct {
		name     string
		replies  []reply // the last one repeats
		want     string
		wantErr  error
		requests int
		altered  int // requests with changed sampling
	}{
		{"context full, then fine", []reply{{500, ctxFull}, {200, okBody}}, "page text", nil, 2, 0},
		{"context full every time", []reply{{500, ctxFull}}, "", extract.ErrOCRTransient, 3, 0},
		{"too many requests, then fine", []reply{{429, ""}, {429, ""}, {200, okBody}}, "page text", nil, 3, 0},
		{"still loading", []reply{{503, "loading model"}}, "", extract.ErrOCRUnavailable, 3, 0},
		{"connection dropped, then fine", []reply{drop, {200, okBody}}, "page text", nil, 2, 0},
		{"connection always dropped", []reply{drop}, "", extract.ErrOCRUnavailable, 3, 0},
		{"answer breaks off, then fine", []reply{{status: -2}, {200, okBody}}, "page text", nil, 2, 0},
		{"bad request", []reply{{400, "bad image"}}, "", extract.ErrOCRPageFailed, 1, 0},
		{"answer not understood", []reply{{200, `{"choices":[]}`}}, "", extract.ErrOCRPageFailed, 1, 0},
		{"cut off, then fine", []reply{{200, cutBody}, {200, okBody}}, "page text", nil, 2, 1},
		{"cut off twice", []reply{{200, cutBody}}, "", extract.ErrOCRPageFailed, 2, 1},
		{"empty, then text", []reply{{200, emptyBody}, {200, okBody}}, "page text", nil, 2, 1},
		{"empty twice, page not blank", []reply{{200, emptyBody}}, "", extract.ErrOCRPageFailed, 2, 1},
		{"cut off, then empty", []reply{{200, cutBody}, {200, emptyBody}}, "", extract.ErrOCRPageFailed, 2, 1},
		{"cut off, server error, then empty", []reply{{200, cutBody}, {500, ""}, {200, emptyBody}}, "", extract.ErrOCRPageFailed, 3, 2},
		{"every kind at once stays bounded", []reply{{500, ""}, {200, cutBody}, {500, ""}, {500, ""}}, "", extract.ErrOCRTransient, 4, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, altered atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"repeat_penalty"`) {
					altered.Add(1)
				}
				rep := tc.replies[min(int(requests.Add(1)), len(tc.replies))-1]
				if rep.status == -2 {
					w.Header().Set("Content-Length", "100")
					_, _ = io.WriteString(w, "{")
					return
				}
				if rep.status < 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(rep.status)
				_, _ = io.WriteString(w, rep.body)
			}))
			defer srv.Close()
			ocr := &extract.LlamaPageOCR{EndpointURL: srv.URL, Timeout: 5 * time.Second, RetryDelays: []time.Duration{0, 0}}
			got, err := ocr.OCRPage(context.Background(), pngPath, 1)
			if got != tc.want || (tc.wantErr == nil) != (err == nil) {
				t.Fatalf("got %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, extract.ErrOCRTransient) {
					t.Fatalf("not reported as an OCR error: %v", err)
				}
				for _, kind := range []error{extract.ErrOCRPageFailed, extract.ErrOCRUnavailable} {
					if errors.Is(err, kind) != (tc.wantErr == kind) {
						t.Fatalf("wrong kind of error: %v, want %v", err, tc.wantErr)
					}
				}
			}
			if int(requests.Load()) != tc.requests || int(altered.Load()) != tc.altered {
				t.Fatalf("%d requests (%d altered), want %d (%d)", requests.Load(), altered.Load(), tc.requests, tc.altered)
			}
		})
	}
}

func TestLlamaPageOCRTimeoutCancelAndNoStart(t *testing.T) {
	pngPath := writeFakePNG(t, t.TempDir(), "page_1.png", "x")
	var requests, altered atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"repeat_penalty"`) {
			altered.Add(1)
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)

	// A page that takes too long is tried once more with other sampling, because
	// a model that repeats itself runs into the timeout first.
	slow := &extract.LlamaPageOCR{EndpointURL: srv.URL, Timeout: 250 * time.Millisecond}
	_, err := slow.OCRPage(context.Background(), pngPath, 1)
	if !errors.Is(err, extract.ErrOCRTransient) || errors.Is(err, extract.ErrOCRPageFailed) || errors.Is(err, extract.ErrOCRUnavailable) ||
		!errors.Is(err, context.DeadlineExceeded) || requests.Load() != 2 || altered.Load() != 1 {
		t.Fatalf("timeout: %v after %d requests (%d altered)", err, requests.Load(), altered.Load())
	}

	// If the second answer is empty, the page was still not read.
	lateThenEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), `"repeat_penalty"`) {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":""}}]}`)
	}))
	defer lateThenEmpty.Close()
	slow.EndpointURL = lateThenEmpty.URL
	if _, err := slow.OCRPage(context.Background(), pngPath, 1); !errors.Is(err, extract.ErrOCRTransient) ||
		!errors.Is(err, context.DeadlineExceeded) || errors.Is(err, extract.ErrOCRPageFailed) {
		t.Fatalf("timeout, then empty: %v", err)
	}

	// An unusable image is final, a failed read is not.
	empty := filepath.Join(t.TempDir(), "empty.png")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{empty, empty + ".missing"} {
		if _, err := slow.OCRPage(context.Background(), path, 1); !errors.Is(err, extract.ErrOCRTransient) ||
			errors.Is(err, extract.ErrOCRPageFailed) != (path == empty) {
			t.Fatalf("%s: %v", path, err)
		}
	}

	// The caller's own cancellation is not a page failure, also between attempts.
	ctx, cancel := context.WithCancel(context.Background())
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		time.AfterFunc(30*time.Millisecond, cancel)
	}))
	defer bad.Close()
	waiting := &extract.LlamaPageOCR{EndpointURL: bad.URL, RetryDelays: []time.Duration{time.Hour}}
	if _, err := waiting.OCRPage(ctx, pngPath, 1); !errors.Is(err, context.Canceled) || errors.Is(err, extract.ErrOCRTransient) {
		t.Fatalf("cancel between attempts: %v", err)
	}

	// A server that cannot be started is a backend problem, not three starts.
	t.Setenv("TREEDB_LLAMA_SERVER_BIN", filepath.Join(t.TempDir(), "missing"))
	mgr := localembed.NewManager()
	defer mgr.Shutdown()
	noStart := &extract.LlamaPageOCR{Manager: mgr, RetryDelays: []time.Duration{time.Hour}}
	noStart.Spec = localembed.DefaultLightOnOCRSpec(t.TempDir())
	noStart.Spec.ArtifactFile = pngPath
	noStart.Spec.ExpectedSHA256 = ""
	noStart.Spec.MMProjFilename = pngPath
	noStart.Spec.MMProjSHA256 = ""
	if _, err := noStart.OCRPage(context.Background(), pngPath, 1); !errors.Is(err, extract.ErrOCRUnavailable) {
		t.Fatalf("server that does not start: %v", err)
	}
}
