package extract_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
)

func TestNormalizePageTextLigaturesAndDehyphenation(t *testing.T) {
	raw := "E\uFB03cient \uFB01ltering and \uFB02ow control for o\uFB00line\u00A0pro-\r\ncessing with a\uFB04uent multi-\nthreaded algo-\nrithms.\n\n\n\nKeep --\ndash and self-\n-contained intact.\n```\ncode-\nwrap\n```\n\\[\nmath-\nwrap\n\\]\n"
	got := extract.NormalizePageText(raw)

	for _, want := range []string{
		"Efficient filtering and flow control for offline processing",
		"affluent multithreaded algorithms.",
		"Keep --\ndash",
		"self-\n-contained",
		"code-\nwrap",
		"math-\nwrap",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("NormalizePageText missing %q\ngot:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\r") || strings.Contains(got, "\n\n\n") {
		t.Fatalf("expected normalized line endings and collapsed blank lines, got:\n%q", got)
	}
}

func TestNormalizeDocPagesStripsRunningHeaderFooterOnFivePlusPages(t *testing.T) {
	pages := make([]extract.ExtractedPage, 6)
	for i := range pages {
		pages[i] = extract.ExtractedPage{
			PageNum:   i + 1,
			PageLabel: fmt.Sprintf("p-%d", i+1),
			Text: fmt.Sprintf(
				"Journal of Distributed Systems  %d\n\nBody paragraph unique to page %d with \uFB01ndings.\n\nCopyright 2026 ACME Research  Page %d",
				i+1, i+1, i+1,
			),
		}
	}
	norm := extract.NormalizeDocPages(pages)
	if len(norm) != 6 {
		t.Fatalf("got %d pages, want 6", len(norm))
	}
	for i, p := range norm {
		if p.PageNum != i+1 || p.PageLabel != fmt.Sprintf("p-%d", i+1) {
			t.Fatalf("page %d metadata mutated: num=%d label=%q", i, p.PageNum, p.PageLabel)
		}
		if strings.Contains(p.Text, "Journal of Distributed Systems") {
			t.Fatalf("page %d still contains repeating header:\n%s", i+1, p.Text)
		}
		if strings.Contains(p.Text, "Copyright 2026 ACME Research") {
			t.Fatalf("page %d still contains repeating footer:\n%s", i+1, p.Text)
		}
		if !strings.Contains(p.Text, fmt.Sprintf("Body paragraph unique to page %d with findings.", i+1)) {
			t.Fatalf("page %d missing body content:\n%s", i+1, p.Text)
		}
	}

	// Fewer than 5 pages must NOT strip headers/footers.
	short := extract.NormalizeDocPages(pages[:4])
	if !strings.Contains(short[0].Text, "Journal of Distributed Systems") {
		t.Fatalf("expected 4-page doc to retain header, got:\n%s", short[0].Text)
	}

	// Sole-line 5-page document ("Experiment 101".."Experiment 105") must NEVER lose its sole line.
	soleLinePages := make([]extract.ExtractedPage, 5)
	for i := range soleLinePages {
		soleLinePages[i] = extract.ExtractedPage{
			PageNum: i + 1,
			Text:    fmt.Sprintf("Experiment %d", 101+i),
		}
	}
	normSole := extract.NormalizeDocPages(soleLinePages)
	for i, p := range normSole {
		want := fmt.Sprintf("Experiment %d", 101+i)
		if p.Text != want {
			t.Fatalf("sole-line page %d = %q, want %q", i+1, p.Text, want)
		}
	}
}

func TestFallbackExtractorCorruptAndUnavailable(t *testing.T) {
	dir := t.TempDir()
	corruptPath := filepath.Join(dir, "corrupt.pdf")
	if err := os.WriteFile(corruptPath, []byte("not a real pdf payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	validHeaderPath := filepath.Join(dir, "valid.pdf")
	if err := os.WriteFile(validHeaderPath, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ext := &extract.FallbackExtractor{Mode: "auto", DisablePDFToText: true}
	if ext.Name() != "fallback" {
		t.Fatalf("Name() = %q, want fallback", ext.Name())
	}

	// Corrupt/non-PDF must return ErrCorruptPDF without panicking.
	if _, err := ext.Extract(context.Background(), corruptPath, extract.ExtractOptions{}); !errors.Is(err, extract.ErrCorruptPDF) {
		t.Fatalf("corrupt pdf error = %v, want ErrCorruptPDF", err)
	}

	// Valid PDF with no backend returns ErrExtractorUnavailable (lit_required).
	if _, err := ext.Extract(context.Background(), validHeaderPath, extract.ExtractOptions{}); !errors.Is(err, extract.ErrExtractorUnavailable) {
		t.Fatalf("unavailable backend error = %v, want ErrExtractorUnavailable", err)
	}

	// Mode "off" returns ErrExtractorUnavailable even if PDFToTextPath is set.
	offExt := &extract.FallbackExtractor{Mode: "off", PDFToTextPath: "/bin/echo"}
	if _, err := offExt.Extract(context.Background(), validHeaderPath, extract.ExtractOptions{}); !errors.Is(err, extract.ErrExtractorUnavailable) {
		t.Fatalf("mode=off error = %v, want ErrExtractorUnavailable", err)
	}
}

type panicMockExtractor struct{}

func (panicMockExtractor) Name() string    { panic("Name() also panics") }
func (panicMockExtractor) Version() string { return "panic-v1" }
func (panicMockExtractor) Extract(context.Context, string, extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	panic("simulated parser crash on malformed xref")
}

type customPagesMockExtractor struct {
	pages []extract.ExtractedPage
}

func (m customPagesMockExtractor) Name() string    { return "custom-mock" }
func (m customPagesMockExtractor) Version() string { return "custom-v1" }
func (m customPagesMockExtractor) Extract(context.Context, string, extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	return &extract.ExtractedDoc{PageCount: len(m.pages), Pages: m.pages}, nil
}

type oversizedMockExtractor struct {
	pages int
	text  string
}

func (m oversizedMockExtractor) Name() string    { return "oversized-mock" }
func (m oversizedMockExtractor) Version() string { return "oversized-v1" }
func (m oversizedMockExtractor) Extract(context.Context, string, extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	ps := make([]extract.ExtractedPage, m.pages)
	for i := range ps {
		ps[i] = extract.ExtractedPage{PageNum: i + 1, Text: m.text}
	}
	return &extract.ExtractedDoc{PageCount: m.pages, Pages: ps}, nil
}

func TestSafeExtractPanicRecoveryAndCaps(t *testing.T) {
	// 1. Panic recovery wraps panic as ErrCorruptPDF.
	if _, err := extract.SafeExtract(context.Background(), panicMockExtractor{}, "dummy.pdf", extract.ExtractOptions{}); !errors.Is(err, extract.ErrCorruptPDF) {
		t.Fatalf("expected ErrCorruptPDF on panic, got %v", err)
	}

	// 2. MaxPages cap truncates pages cleanly.
	doc, err := extract.SafeExtract(context.Background(), oversizedMockExtractor{pages: 10, text: "hello world"}, "dummy.pdf", extract.ExtractOptions{
		MaxPages:          3,
		MaxExtractedBytes: 1024,
	})
	if err != nil {
		t.Fatalf("SafeExtract MaxPages: %v", err)
	}
	if len(doc.Pages) != 3 || !doc.Truncated {
		t.Fatalf("expected 3 truncated pages, got len=%d truncated=%v", len(doc.Pages), doc.Truncated)
	}

	// 3. MaxExtractedBytes cap truncates bytes on UTF-8 boundary.
	doc2, err := extract.SafeExtract(context.Background(), oversizedMockExtractor{pages: 5, text: strings.Repeat("α", 20)}, "dummy.pdf", extract.ExtractOptions{
		MaxPages:          10,
		MaxExtractedBytes: 55,
	})
	if err != nil {
		t.Fatalf("SafeExtract MaxExtractedBytes: %v", err)
	}
	totalBytes := 0
	for _, p := range doc2.Pages {
		if !utf8.ValidString(p.Text) {
			t.Fatalf("truncated page %d contains invalid UTF-8: %q", p.PageNum, p.Text)
		}
		totalBytes += len(p.Text)
	}
	if totalBytes > 55 || !doc2.Truncated {
		t.Fatalf("expected totalBytes <= 55 and Truncated=true, got bytes=%d truncated=%v", totalBytes, doc2.Truncated)
	}

	// 4. Complete extraction with zero text classifies as ErrScannedNoText.
	doc3, err := extract.SafeExtract(context.Background(), oversizedMockExtractor{pages: 2, text: "   \n  "}, "dummy.pdf", extract.ExtractOptions{})
	if !errors.Is(err, extract.ErrScannedNoText) || doc3 == nil || doc3.ExtractionQuality != "scanned_no_text" {
		t.Fatalf("expected ErrScannedNoText, got doc=%+v err=%v", doc3, err)
	}

	// 5. Truncated extraction yielding zero text (e.g. MaxPages=1 cut before text on page 2)
	// must return ErrTruncatedNoText (NOT ErrScannedNoText!).
	doc4, err := extract.SafeExtract(context.Background(), customPagesMockExtractor{
		pages: []extract.ExtractedPage{
			{PageNum: 1, Text: "   "},
			{PageNum: 2, Text: "Real text on page 2"},
		},
	}, "dummy.pdf", extract.ExtractOptions{MaxPages: 1})
	if !errors.Is(err, extract.ErrTruncatedNoText) || doc4 == nil || doc4.ExtractionQuality != "truncated_no_text" || !doc4.Truncated {
		t.Fatalf("expected ErrTruncatedNoText, got doc=%+v err=%v", doc4, err)
	}
}
