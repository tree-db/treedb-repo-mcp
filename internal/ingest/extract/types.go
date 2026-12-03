package extract

import (
	"context"
	"errors"
)

const (
	DefaultMaxPages          = 2500
	DefaultMaxExtractedBytes = 16 << 20 // 16 MiB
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
)

// PDFExtractor is the backend-agnostic extraction seam implemented by built-in
// fallbacks, external engines (such as lit in Phase 2), and test doubles.
type PDFExtractor interface {
	Name() string
	Version() string
	Extract(ctx context.Context, pdfPath string, opts ExtractOptions) (*ExtractedDoc, error)
}

// PageOCR is the backend-agnostic per-page OCR seam for scanned or complex
// document pages (wired to LightOnOCR in Phase 3).
type PageOCR interface {
	Name() string
	Version() string
	OCRPage(ctx context.Context, imagePath string, pageNum int) (string, error)
}

// ExtractOptions bounds PDF extraction cost and configures optional OCR.
type ExtractOptions struct {
	MaxPages          int
	MaxExtractedBytes int64
	OCRMode           string
	OCR               PageOCR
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

// ExtractedDoc is the normalized document representation emitted by a PDFExtractor.
type ExtractedDoc struct {
	Title             string          `json:"title,omitempty"`
	Author            string          `json:"author,omitempty"`
	PageCount         int             `json:"page_count"`
	ExtractorVersion  string          `json:"extractor_version,omitempty"`
	ExtractionQuality string          `json:"extraction_quality,omitempty"`
	ComplexPageCount  int             `json:"complex_page_count,omitempty"`
	Pages             []ExtractedPage `json:"pages,omitempty"`
	Outline           []OutlineNode   `json:"outline,omitempty"`
	Truncated         bool            `json:"truncated,omitempty"`
}

// ExtractedPage holds normalized text and layout metadata for one 1-based PDF page.
type ExtractedPage struct {
	PageNum          int    `json:"page_num"`
	PageLabel        string `json:"page_label,omitempty"`
	Text             string `json:"text"`
	Complex          bool   `json:"complex,omitempty"`
	ComplexityReason string `json:"complexity_reason,omitempty"`
	OCRUsed          bool   `json:"ocr_used,omitempty"`
	BBoxes           []BBox `json:"bboxes,omitempty"`
}

// OutlineNode represents one PDF table-of-contents bookmark entry.
type OutlineNode struct {
	Title string `json:"title"`
	Level int    `json:"level"` // 1-based depth
	Page  int    `json:"page"`  // 1-based physical page number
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
