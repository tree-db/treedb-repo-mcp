package extract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	pdfMagicHeader          = "%PDF-"
	pdfHeaderScanLimitBytes = 1024
	defaultExtractTimeout   = 60 * time.Second
	maxPDFToTextStderrBytes = 8192
)

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	rem := w.max - w.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *limitedBuffer) String() string {
	return w.buf.String()
}

// FallbackExtractor is the safe, zero-CGO offline PDF extractor used when no
// specialized backend (such as lit) is configured. It validates PDF magic
// headers, invokes pdftotext from PATH when available (with strict page/byte
// caps and context timeouts), and otherwise returns ErrExtractorUnavailable
// (lit_required) transparently without panicking.
type FallbackExtractor struct {
	Mode             string // "auto", "pdftotext", "off"
	PDFToTextPath    string // optional explicit binary path for testing or overrides
	DisablePDFToText bool   // if true, skip PATH lookup and fail transparently with ErrExtractorUnavailable

	resolveOnce sync.Once
	resolvedBin string
}

// NewDefaultExtractor creates the default PDF extractor for mode:
//   - "", "auto": LiteParseExtractor with FallbackExtractor fallback when lit is unavailable/offline
//   - "liteparse", "lit": explicit LiteParseExtractor (no silent pdftotext fallback)
//   - "pdftotext": FallbackExtractor using pdftotext only
//   - "off": FallbackExtractor disabled (returns ErrExtractorUnavailable)
func NewDefaultExtractor(mode string) PDFExtractor {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "off", "pdftotext":
		return &FallbackExtractor{Mode: m}
	case "", "auto":
		return &LiteParseExtractor{
			Mode:     "auto",
			Fallback: &FallbackExtractor{Mode: "auto"},
		}
	case "liteparse", "lit":
		return &LiteParseExtractor{
			Mode: "liteparse",
		}
	default:
		return &FallbackExtractor{Mode: m}
	}
}

func (e *FallbackExtractor) resolvePDFToText() string {
	if e == nil {
		return ""
	}
	e.resolveOnce.Do(func() {
		if e.DisablePDFToText {
			return
		}
		mode := strings.ToLower(strings.TrimSpace(e.Mode))
		if mode == "off" {
			return
		}
		if strings.TrimSpace(e.PDFToTextPath) != "" {
			e.resolvedBin = strings.TrimSpace(e.PDFToTextPath)
			return
		}
		if mode != "" && mode != "auto" && mode != "pdftotext" {
			return
		}
		if p, err := exec.LookPath("pdftotext"); err == nil {
			e.resolvedBin = p
		}
	})
	return e.resolvedBin
}

func (e *FallbackExtractor) Name() string {
	if e.resolvePDFToText() != "" {
		return "pdftotext"
	}
	return "fallback"
}

func (e *FallbackExtractor) Version() string {
	if e.resolvePDFToText() != "" {
		return "fallback-pdftotext-v1"
	}
	return "fallback-unavailable-v1"
}

// Extract validates pdfPath and extracts normalized pages using pdftotext when
// available, or returns ErrExtractorUnavailable (lit_required).
func (e *FallbackExtractor) Extract(ctx context.Context, pdfPath string, opts ExtractOptions) (doc *ExtractedDoc, err error) {
	defer func() {
		if r := recover(); r != nil {
			doc = nil
			err = fmt.Errorf("%w: panic during extraction: %v", ErrCorruptPDF, r)
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validatePDFFileHeader(pdfPath); err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(e.Mode))
	if mode == "off" {
		return nil, ErrExtractorUnavailable
	}
	bin := e.resolvePDFToText()
	if bin == "" {
		return nil, ErrExtractorUnavailable
	}

	maxPages := opts.EffectiveMaxPages()
	maxBytes := opts.EffectiveMaxExtractedBytes()

	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, defaultExtractTimeout)
		defer cancel()
	}

	// Request up to maxPages+1 pages so we can detect whether the PDF exceeded MaxPages.
	args := []string{"-enc", "UTF-8", "-f", "1", "-l", strconv.Itoa(maxPages + 1), pdfPath, "-"}
	cmd := exec.CommandContext(runCtx, bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pdftotext stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{max: maxPDFToTextStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start pdftotext: %w", err)
	}

	readDone := make(chan struct{})
	cancelWatchDone := make(chan struct{})
	go func() {
		defer close(cancelWatchDone)
		select {
		case <-runCtx.Done():
			_ = stdout.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-readDone:
		}
	}()

	limit := maxBytes + 1
	if maxBytes >= math.MaxInt64-1 {
		limit = math.MaxInt64
	}
	limited := io.LimitReader(stdout, limit)
	rawOut, readErr := io.ReadAll(limited)
	close(readDone)
	<-cancelWatchDone

	byteTruncated := int64(len(rawOut)) > maxBytes
	if byteTruncated {
		rawOut = truncateValidUTF8(rawOut[:maxBytes])
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return nil, runCtx.Err()
	}
	if readErr != nil && !byteTruncated {
		return nil, fmt.Errorf("read pdftotext output: %w", readErr)
	}
	if waitErr != nil && !byteTruncated {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: pdftotext: %s", ErrCorruptPDF, msg)
		}
		return nil, fmt.Errorf("%w: pdftotext: %v", ErrCorruptPDF, waitErr)
	}

	rawPages := strings.Split(string(rawOut), "\f")
	// pdftotext appends a trailing form-feed after the final page.
	if len(rawPages) > 1 && strings.TrimSpace(rawPages[len(rawPages)-1]) == "" {
		rawPages = rawPages[:len(rawPages)-1]
	}

	pageTruncated := false
	if len(rawPages) > maxPages {
		rawPages = rawPages[:maxPages]
		pageTruncated = true
	}

	pages := make([]ExtractedPage, len(rawPages))
	for i, text := range rawPages {
		pages[i] = ExtractedPage{
			PageNum: i + 1,
			Text:    text,
		}
	}
	pages = NormalizeDocPages(pages)

	hasText := false
	for _, p := range pages {
		if strings.TrimSpace(p.Text) != "" {
			hasText = true
			break
		}
	}

	res := &ExtractedDoc{
		PageCount:        len(pages),
		ExtractorVersion: e.Version(),
		Pages:            pages,
		Truncated:        byteTruncated || pageTruncated,
	}
	if !hasText {
		if res.Truncated {
			res.ExtractionQuality = "truncated_no_text"
			return res, ErrTruncatedNoText
		}
		res.ExtractionQuality = "scanned_no_text"
		return res, ErrScannedNoText
	}
	if res.Truncated {
		res.ExtractionQuality = "partial_truncated"
	} else {
		res.ExtractionQuality = "fallback_pdftotext"
	}
	return res, nil
}

// SafeExtract invokes ext.Extract guarded by panic recovery and enforces
// ExtractOptions.MaxPages and ExtractOptions.MaxExtractedBytes on the returned
// document so any extractor backend stays bounded and panic-free.
func SafeExtract(ctx context.Context, ext PDFExtractor, pdfPath string, opts ExtractOptions) (doc *ExtractedDoc, err error) {
	if ext == nil {
		return nil, ErrExtractorUnavailable
	}
	extType := fmt.Sprintf("%T", ext)
	defer func() {
		if r := recover(); r != nil {
			doc = nil
			err = fmt.Errorf("%w: extractor %s panicked: %v", ErrCorruptPDF, extType, r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	doc, err = ext.Extract(ctx, pdfPath, opts)
	if doc == nil {
		return nil, err
	}
	EnforceExtractCaps(doc, opts)
	if err == nil {
		hasText := false
		for _, p := range doc.Pages {
			if strings.TrimSpace(p.Text) != "" {
				hasText = true
				break
			}
		}
		if !hasText {
			if doc.Truncated {
				doc.ExtractionQuality = "truncated_no_text"
				return doc, ErrTruncatedNoText
			}
			if doc.ExtractionQuality == "" {
				doc.ExtractionQuality = "scanned_no_text"
			}
			return doc, ErrScannedNoText
		}
	}
	return doc, err
}

// EnforceExtractCaps clamps doc.Pages in place to opts.EffectiveMaxPages() and
// opts.EffectiveMaxExtractedBytes(), setting doc.Truncated when trimmed.
func EnforceExtractCaps(doc *ExtractedDoc, opts ExtractOptions) {
	if doc == nil {
		return
	}
	maxPages := opts.EffectiveMaxPages()
	if len(doc.Pages) > maxPages {
		doc.Pages = doc.Pages[:maxPages]
		doc.Truncated = true
	}
	maxBytes := opts.EffectiveMaxExtractedBytes()
	var total int64
	for i := range doc.Pages {
		n := int64(len(doc.Pages[i].Text))
		if total+n <= maxBytes {
			total += n
			continue
		}
		rem := maxBytes - total
		if rem <= 0 {
			doc.Pages = doc.Pages[:i]
		} else {
			doc.Pages[i].Text = string(truncateValidUTF8([]byte(doc.Pages[i].Text[:rem])))
			doc.Pages = doc.Pages[:i+1]
		}
		doc.Truncated = true
		break
	}
	if doc.PageCount < len(doc.Pages) {
		doc.PageCount = len(doc.Pages)
	}
}

func validatePDFFileHeader(pdfPath string) error {
	f, err := os.Open(pdfPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var buf [pdfHeaderScanLimitBytes]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	header := buf[:n]
	if len(header) < len(pdfMagicHeader) || !bytes.Contains(header, []byte(pdfMagicHeader)) {
		return fmt.Errorf("%w: missing %s header", ErrCorruptPDF, pdfMagicHeader)
	}
	return nil
}

// truncateValidUTF8 trims an incomplete trailing UTF-8 sequence (at most 3
// bytes) in O(1) time after slicing a UTF-8 buffer at an arbitrary byte cap.
func truncateValidUTF8(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	i := len(b) - 1
	for steps := 0; i > 0 && steps < 3 && (b[i]&0xC0) == 0x80; steps++ {
		i--
	}
	if !utf8.FullRune(b[i:]) {
		return b[:i]
	}
	return b
}
