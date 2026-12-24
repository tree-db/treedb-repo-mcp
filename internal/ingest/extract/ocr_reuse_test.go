package extract_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
)

func TestOCRFingerprintTracksModeAndEngine(t *testing.T) {
	ocr1 := &scriptedOCR{fn: func(context.Context, int) (string, error) { return "", nil }}
	fpAuto := extract.OCRFingerprint("liteparse-v1", "auto", ocr1)
	fpAll := extract.OCRFingerprint("liteparse-v1", "all", ocr1)
	if fpAuto == "" || fpAll == "" || fpAuto == fpAll {
		t.Fatalf("expected distinct non-empty fingerprints for auto vs all: %q vs %q", fpAuto, fpAll)
	}
	fpRenderer := extract.OCRFingerprint("liteparse-v2", "auto", ocr1)
	if fpRenderer == "" || fpRenderer == fpAuto {
		t.Fatalf("expected distinct fingerprint when renderer version changes: %q vs %q", fpRenderer, fpAuto)
	}
	if fpOff := extract.OCRFingerprint("liteparse-v1", "off", ocr1); fpOff != "" {
		t.Fatalf("expected empty fingerprint for off mode, got %q", fpOff)
	}
	if fpNil := extract.OCRFingerprint("liteparse-v1", "auto", nil); fpNil != "" {
		t.Fatalf("expected empty fingerprint for nil ocr, got %q", fpNil)
	}
}

func TestSelectiveOCRReusesKnownPages(t *testing.T) {
	tmp := t.TempDir()
	pdf := writeDummyPDF(t, tmp, "three.pdf")
	ext := &extract.LiteParseExtractor{
		BinPath:             writeFakeTenPageLit(t, tmp, []int{1, 2, 3}, filepath.Join(tmp, "shots")),
		DisableAutoDownload: true,
		SkipPATH:            true,
	}

	var mu sync.Mutex
	var asked []int
	failPage3 := true
	ocr := &scriptedOCR{fn: func(_ context.Context, page int) (string, error) {
		mu.Lock()
		asked = append(asked, page)
		fail := failPage3 && page == 3
		mu.Unlock()
		if fail {
			return "", fmt.Errorf("%w: scripted transient failure on page 3", extract.ErrOCRTransient)
		}
		return fmt.Sprintf("ocr text page %d", page), nil
	}}

	// Attempt 1: pages 1 and 2 succeed, page 3 fails.
	doc1, err := ext.Extract(context.Background(), pdf, extract.ExtractOptions{
		OCRMode:        "auto",
		OCR:            ocr,
		OCRConcurrency: 1,
	})
	if err != nil {
		t.Fatalf("attempt 1 extract: %v", err)
	}
	if doc1.OCRReadPages != 2 || doc1.OCRFailedPages != 1 || doc1.OCRRetryablePages != 1 {
		t.Fatalf("attempt 1 counts: read=%d failed=%d retryable=%d", doc1.OCRReadPages, doc1.OCRFailedPages, doc1.OCRRetryablePages)
	}
	asked1 := slices.Clone(asked)
	slices.Sort(asked1)
	if !slices.Equal(asked1, []int{1, 2, 3}) {
		t.Fatalf("attempt 1 asked pages %v, want [1 2 3]", asked1)
	}
	if len(doc1.OCRPageTexts) != 2 || doc1.OCRPageTexts[1] != "ocr text page 1" || doc1.OCRPageTexts[2] != "ocr text page 2" {
		t.Fatalf("attempt 1 OCRPageTexts = %+v, want pages 1 and 2", doc1.OCRPageTexts)
	}

	// Attempt 2: reuse pages 1 and 2; only page 3 should be requested from OCR.
	mu.Lock()
	asked = nil
	failPage3 = false
	mu.Unlock()

	doc2, err := ext.Extract(context.Background(), pdf, extract.ExtractOptions{
		OCRMode:        "auto",
		OCR:            ocr,
		OCRConcurrency: 1,
		OCRAttempt:     1,
		KnownOCRPages:  doc1.OCRPageTexts,
	})
	if err != nil {
		t.Fatalf("attempt 2 extract: %v", err)
	}
	if doc2.OCRReadPages != 3 || doc2.OCRFailedPages != 0 || doc2.OCRRetryablePages != 0 {
		t.Fatalf("attempt 2 counts: read=%d failed=%d retryable=%d", doc2.OCRReadPages, doc2.OCRFailedPages, doc2.OCRRetryablePages)
	}
	if doc2.OCRPageTexts != nil {
		t.Fatalf("complete doc should not populate OCRPageTexts, got %+v", doc2.OCRPageTexts)
	}
	mu.Lock()
	asked2 := slices.Clone(asked)
	mu.Unlock()
	if !slices.Equal(asked2, []int{3}) {
		t.Fatalf("attempt 2 asked pages %v, want [3] (only missing page)", asked2)
	}
	for _, pn := range []int{1, 2, 3} {
		want := fmt.Sprintf("ocr text page %d", pn)
		if got := doc2.Pages[pn-1].Text; got != want {
			t.Fatalf("attempt 2 page %d text = %q, want %q", pn, got, want)
		}
		if !doc2.Pages[pn-1].OCRUsed {
			t.Fatalf("attempt 2 page %d OCRUsed = false, want true", pn)
		}
	}
	t.Logf("OCR requests: attempt1=%d (%v), attempt2=%d (%v)", len(asked1), asked1, len(asked2), asked2)
}
