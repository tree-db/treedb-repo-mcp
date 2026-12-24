package extract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DefaultMaxPages          = 2500
	DefaultMaxExtractedBytes = 16 << 20 // 16 MiB
	DefaultOCRConcurrency    = 2
	DefaultOCRMaxPages       = 200
	// DefaultOCRTimeout is per request: 4,096 tokens at about 41 tokens/s, the
	// measured speed with four pages at once, plus reading the image.
	DefaultOCRTimeout = 120 * time.Second
	DefaultOCRDPI     = 150
)

var (
	// ErrExtractorUnavailable indicates no active PDF extraction backend is
	// configured or installed (for example when lit is required and pdftotext
	// is absent on PATH).
	ErrExtractorUnavailable = errors.New("pdf extractor unavailable: lit_required")

	// ErrCorruptPDF indicates the input file is not a valid PDF or failed
	// parsing due to corruption/truncation.
	ErrCorruptPDF = errors.New("corrupt or invalid pdf")

	// ErrScannedNoText indicates the PDF parsed completely but yielded zero
	// extractable text (typically a scanned image-only document requiring OCR).
	ErrScannedNoText = errors.New("scanned pdf contains no extractable text")

	// ErrTruncatedNoText indicates extraction was truncated by page or byte caps
	// before any extractable text was encountered.
	ErrTruncatedNoText = errors.New("pdf truncated before any extractable text was found")

	// ErrOCRTransient indicates a transient OCR backend failure (unreachable
	// server, timeout, empty response, or non-zero harness exit) so callers can
	// retain prior indexed chunks and retry on the next sync.
	ErrOCRTransient = errors.New("pdf ocr transient error")

	// ErrOCRPageFailed indicates that this one page cannot be read and that
	// asking again later would not help. Always reported together with
	// ErrOCRTransient; an error with only ErrOCRTransient may work later.
	ErrOCRPageFailed = errors.New("page not readable")

	// ErrOCRUnavailable indicates that the OCR backend could not be reached or
	// started, so other pages would fail as well. Always reported together with
	// ErrOCRTransient.
	ErrOCRUnavailable = errors.New("ocr backend unavailable")

	// errOCRCrash: the backend works, but stopped answering during this page even
	// when no other page ran.
	errOCRCrash = errors.New("ocr backend crashed on the page")

	// ErrOCRRecursionGuard indicates the CLI OCR harness refused execution
	// because TREEDB_PDF_OCR_CHILD=1 is already set in the environment.
	ErrOCRRecursionGuard = errors.New("pdf ocr harness recursion guard: TREEDB_PDF_OCR_CHILD=1 is already set")

	// ErrCorruptRichDoc indicates a non-PDF rich document (.docx, .xlsx, .pptx,
	// .html/.htm, .epub) failed parsing due to invalid archive/XML/markup data.
	ErrCorruptRichDoc = errors.New("corrupt or invalid rich document")

	// ErrEncryptedRichDoc indicates a password-protected or DRM-encrypted rich
	// document that cannot be extracted without decryption keys.
	ErrEncryptedRichDoc = errors.New("encrypted or password-protected rich document")

	// ErrEmptyRichDoc indicates a rich document parsed cleanly but yielded zero
	// extractable text.
	ErrEmptyRichDoc = errors.New("rich document contains no extractable text")

	// ErrRichDocLimitExceeded indicates a rich document exceeded configured
	// input size, ZIP entry count, or decompressed byte safety limits.
	ErrRichDocLimitExceeded = errors.New("rich document resource limit exceeded")
)

// PDFExtractor is the backend-agnostic extraction seam implemented by built-in
// fallbacks, external engines (such as lit in Phase 2), and test doubles.
type PDFExtractor interface {
	Name() string
	Version() string
	Extract(ctx context.Context, pdfPath string, opts ExtractOptions) (*ExtractedDoc, error)
}

// PageOCR is the backend-agnostic per-page OCR seam for scanned or complex
// document pages (wired to LightOnOCR-3-0.8B or CLI harness in Phase 3).
type PageOCR interface {
	Name() string
	Version() string
	OCRPage(ctx context.Context, imagePath string, pageNum int) (string, error)
}

// selfTimedPageOCR is an optional internal marker implemented by OCR backends
// (such as LlamaPageOCR) that separate one-time model provisioning from
// per-page inference timeouts internally.
type selfTimedPageOCR interface {
	managesOwnTimeout() bool
}

// checkedPageOCR is implemented by backends that a page can crash. CheckBackend
// starts the backend if necessary and returns nil if it can read a page at all;
// cause is the error that raised the question.
type checkedPageOCR interface {
	CheckBackend(ctx context.Context, cause error) error
}

// ExtractOptions bounds PDF extraction cost and configures optional OCR.
type ExtractOptions struct {
	MaxPages          int
	MaxExtractedBytes int64
	OCRMode           string
	OCR               PageOCR
	OCRConcurrency    int
	OCRMaxPages       int
	OCRTimeout        time.Duration
	OCRCmd            string
	// OCRAttempt counts the earlier attempts at this document. Each starts at
	// another page, so that the same bad pages do not always come first and end
	// the document before the others were tried.
	OCRAttempt int
	// KnownOCRPages carries already-read OCR text keyed by 1-based page number
	// from earlier incomplete attempts with matching content SHA-256 and OCR
	// fingerprint. Selective OCR skips rendering and reading these pages.
	KnownOCRPages map[int]string
}

// EffectiveMaxPages returns a positive page cap.
func (o ExtractOptions) EffectiveMaxPages() int {
	if o.MaxPages > 0 {
		return o.MaxPages
	}
	return DefaultMaxPages
}

// EffectiveMaxExtractedBytes returns a positive extracted-text byte cap.
func (o ExtractOptions) EffectiveMaxExtractedBytes() int64 {
	if o.MaxExtractedBytes > 0 {
		return o.MaxExtractedBytes
	}
	return DefaultMaxExtractedBytes
}

// EffectiveOCRMode returns the normalized OCR mode ("auto", "all", "off", or "cmd").
func (o ExtractOptions) EffectiveOCRMode() string {
	v := strings.ToLower(strings.TrimSpace(o.OCRMode))
	if v == "" {
		if strings.TrimSpace(o.OCRCmd) != "" {
			return "cmd"
		}
		return "auto"
	}
	return v
}

// EffectiveOCRConcurrency returns a positive per-document OCR worker cap.
func (o ExtractOptions) EffectiveOCRConcurrency() int {
	if o.OCRConcurrency > 0 {
		return o.OCRConcurrency
	}
	return DefaultOCRConcurrency
}

// EffectiveOCRMaxPages returns a positive per-document OCR page cap.
func (o ExtractOptions) EffectiveOCRMaxPages() int {
	if o.OCRMaxPages > 0 {
		return o.OCRMaxPages
	}
	return DefaultOCRMaxPages
}

// EffectiveOCRTimeout returns a positive per-page OCR timeout.
func (o ExtractOptions) EffectiveOCRTimeout() time.Duration {
	if o.OCRTimeout > 0 {
		return o.OCRTimeout
	}
	return DefaultOCRTimeout
}

// FormatExtractorVersionWithOCR appends the active OCR mode and backend version
// to baseVersion so toggling OCR modes or backends triggers incremental PDF
// re-extraction while unchanged OCR-indexed PDFs skip re-extraction. Fallback
// extractors (e.g. pdftotext / unavailable) do not run selective OCR and keep
// baseVersion unchanged so offline incremental skips remain intact.
func FormatExtractorVersionWithOCR(baseVersion, ocrMode string, ocr PageOCR) string {
	mode := strings.ToLower(strings.TrimSpace(ocrMode))
	if mode == "" {
		mode = "auto"
	}
	if mode == "off" || ocr == nil {
		return baseVersion
	}
	lowerBase := strings.ToLower(strings.TrimSpace(baseVersion))
	if lowerBase == "" || strings.HasPrefix(lowerBase, "fallback-") {
		return baseVersion
	}
	ver := strings.TrimSpace(ocr.Version())
	if ver == "" {
		ver = strings.TrimSpace(ocr.Name())
	}
	if ver == "" {
		return baseVersion
	}
	return fmt.Sprintf("%s+ocr:%s:%s", baseVersion, mode, ver)
}

// OCRFingerprint returns the part of the extractor fingerprint that affects
// OCR results (renderer/extractor version, mode, engine version/name, and
// render resolution). It returns "" when OCR is disabled or unavailable.
func OCRFingerprint(baseVersion, ocrMode string, ocr PageOCR) string {
	mode := strings.ToLower(strings.TrimSpace(ocrMode))
	if mode == "" {
		mode = "auto"
	}
	if mode == "off" || ocr == nil {
		return ""
	}
	ver := strings.TrimSpace(ocr.Version())
	if ver == "" {
		ver = strings.TrimSpace(ocr.Name())
	}
	if ver == "" {
		return ""
	}
	base := strings.TrimSpace(baseVersion)
	return fmt.Sprintf("%s+ocr:%s:%s@%ddpi", base, mode, ver, DefaultOCRDPI)
}

// ExtractedDoc is the normalized document representation emitted by a PDFExtractor.
type ExtractedDoc struct {
	Title             string `json:"title,omitempty"`
	Author            string `json:"author,omitempty"`
	PageCount         int    `json:"page_count"`
	ExtractorVersion  string `json:"extractor_version,omitempty"`
	ExtractionQuality string `json:"extraction_quality,omitempty"`
	ComplexPageCount  int    `json:"complex_page_count,omitempty"`
	// OCRReadPages counts pages read by OCR. OCRFailedPages counts pages that
	// needed OCR and could not be read; they keep their own extracted
	// text. OCRRetryablePages counts those that may work later, OCRUnavailable
	// says that the backend was down for at least one, and OCRError holds the
	// first cause.
	OCRReadPages      int    `json:"ocr_read_pages,omitempty"`
	OCRFailedPages    int    `json:"ocr_failed_pages,omitempty"`
	OCRRetryablePages int    `json:"ocr_retryable_pages,omitempty"`
	OCRUnavailable    bool   `json:"ocr_unavailable,omitempty"`
	OCRError          string `json:"ocr_error,omitempty"`
	// OCRPageTexts holds normalized OCR text per 1-based page number (including
	// reused KnownOCRPages). Populated only when OCRFailedPages > 0 so complete
	// documents incur no extra allocation or persistence cost.
	OCRPageTexts map[int]string  `json:"-"`
	Pages        []ExtractedPage `json:"pages,omitempty"`
	Outline      []OutlineNode   `json:"outline,omitempty"`
	Truncated    bool            `json:"truncated,omitempty"`
}

// ExtractedPage holds normalized text and layout metadata for one 1-based PDF page.
type ExtractedPage struct {
	PageNum          int    `json:"page_num"`
	PageLabel        string `json:"page_label,omitempty"`
	Text             string `json:"text"`
	Complex          bool   `json:"complex,omitempty"`
	ComplexityReason string `json:"complexity_reason,omitempty"`
	OCRUsed          bool   `json:"ocr_used,omitempty"`
	OCRFailed        bool   `json:"ocr_failed,omitempty"`
	BBoxes           []BBox `json:"bboxes,omitempty"`
}

// OutlineNode represents one PDF table-of-contents bookmark entry.
type OutlineNode struct {
	Title string `json:"title"`
	Level int    `json:"level"` // 1-based depth
	Page  int    `json:"page"`  // 1-based physical page number
}

// CaptionAnchor represents a deterministic figure or table caption anchor on a
// 1-based document page for O(1) outline surfacing and contextual embeddings.
type CaptionAnchor struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Text  string `json:"text"`
	Page  int    `json:"page"`
}

// PageComplexity summarizes per-page layout/image complexity heuristics used
// to trigger selective OCR on complex pages.
type PageComplexity struct {
	PageNum       int     `json:"page_num"`
	Reason        string  `json:"reason,omitempty"`
	ImageCoverage float64 `json:"image_coverage,omitempty"`
	TextChars     int     `json:"text_chars"`
}

// BBox describes a normalized bounding box on a 1-based page.
type BBox struct {
	Page int     `json:"page,omitempty"`
	X0   float64 `json:"x0"`
	Y0   float64 `json:"y0"`
	X1   float64 `json:"x1"`
	Y1   float64 `json:"y1"`
	Kind string  `json:"kind,omitempty"`
}
