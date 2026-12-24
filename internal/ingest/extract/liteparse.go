package extract

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultLiteParseWindowPages caps pages parsed per `lit parse` invocation
	// so peak RSS remains bounded (~450 MB vs 2.6 GB unwindowed on 200p PDFs).
	DefaultLiteParseWindowPages      = 32
	defaultLiteParseWorkers          = 2
	defaultLiteParseTimeout          = 120 * time.Second
	defaultIsComplexTimeout          = 30 * time.Second
	defaultScreenshotTimeout         = 30 * time.Second
	defaultScreenshotDPI             = 150
	defaultLiteParseFallbackCooldown = 5 * time.Minute
	maxLiteParseIsComplexStdout      = 16 << 20  // 16 MiB cap on `lit is-complex` JSON array
	minLiteParseWindowStdout         = 32 << 20  // 32 MiB floor for one 32-page `lit parse` window JSON
	maxLiteParseWindowStdout         = 128 << 20 // 128 MiB hard cap per `lit parse` window JSON
	pdfMetaScanWindowBytes           = 64 << 10  // 64 KiB bounded head/tail window for /Info scan
	maxPDFMetaDecodedBytes           = 1024      // cap decoded /Title and /Author raw byte length
)

// errStdoutLimitExceeded indicates a `lit` invocation exceeded its stdout byte
// cap. It intentionally does NOT wrap ErrCorruptPDF so multi-page windows can
// recursively split and 1-page limit errors preserve previously indexed chunks.
var errStdoutLimitExceeded = errors.New("lit parse stdout exceeded limit")

// LiteParseExtractor extracts PDFs using the pinned run-llama/liteparse `lit`
// CLI (`crates-*` tarball with bundled libpdfium) in bounded 32-page windows
// with `--no-ocr --num-workers 2 --format json` and `lit is-complex` triage.
type LiteParseExtractor struct {
	Mode                    string        // "auto" or "liteparse"
	BinPath                 string        // optional explicit `lit` binary path
	CacheDir                string        // optional tools cache dir override
	BaseURL                 string        // optional release base URL override (tests)
	DisableAutoDownload     bool          // when true, skip network provisioning
	AllowAutoDownloadInTest bool          // when true, allow auto-download inside `go test`
	SkipPATH                bool          // when true, skip $PATH lookup (tests)
	WindowPages             int           // pages per `lit parse` window (default 32)
	NumWorkers              int           // `--num-workers` value (default 2)
	Fallback                PDFExtractor  // fallback when `lit` is unavailable/offline
	FallbackRetryCooldown   time.Duration // cooldown after falling back before retrying provisioning (default 5m; <0 disables)
	MaxWindowStdoutBytes    int64         // optional per-window stdout cap override (tests)

	resolveMu      sync.Mutex
	resolvedBin    string
	resolvedVer    string
	fallbackActive bool
	fallbackUntil  time.Time
}

func (e *LiteParseExtractor) windowSize() int {
	if e != nil && e.WindowPages > 0 {
		return e.WindowPages
	}
	return DefaultLiteParseWindowPages
}

func (e *LiteParseExtractor) numWorkers() int {
	if e != nil && e.NumWorkers > 0 {
		return e.NumWorkers
	}
	return defaultLiteParseWorkers
}

func (e *LiteParseExtractor) fallbackCooldown() time.Duration {
	if e == nil {
		return 0
	}
	if e.FallbackRetryCooldown < 0 {
		return 0
	}
	if e.FallbackRetryCooldown == 0 {
		return defaultLiteParseFallbackCooldown
	}
	return e.FallbackRetryCooldown
}

// ResetFallbackState clears any active provisioning-retry cooldown so the next
// Extract call retries LiteParse resolution immediately.
func (e *LiteParseExtractor) ResetFallbackState() {
	if e == nil {
		return
	}
	e.resolveMu.Lock()
	e.fallbackActive = false
	e.fallbackUntil = time.Time{}
	e.resolveMu.Unlock()
}

func (e *LiteParseExtractor) isFallbackActive() bool {
	if e == nil {
		return false
	}
	now := time.Now()
	e.resolveMu.Lock()
	active := e.fallbackActive && now.Before(e.fallbackUntil)
	if e.fallbackActive && !active {
		e.fallbackActive = false
		e.fallbackUntil = time.Time{}
	}
	e.resolveMu.Unlock()
	return active
}

func (e *LiteParseExtractor) recordFallback() {
	if e == nil || e.Fallback == nil {
		return
	}
	cd := e.fallbackCooldown()
	e.resolveMu.Lock()
	if cd <= 0 {
		e.fallbackActive = false
		e.fallbackUntil = time.Time{}
	} else {
		e.fallbackActive = true
		e.fallbackUntil = time.Now().Add(cd)
	}
	e.resolveMu.Unlock()
}

func (e *LiteParseExtractor) resolveFast() (bin, ver string, ok bool) {
	if e == nil {
		return "", "", false
	}
	e.resolveMu.Lock()
	if e.resolvedBin != "" {
		b, v := e.resolvedBin, e.resolvedVer
		e.resolveMu.Unlock()
		return b, v, true
	}
	e.resolveMu.Unlock()

	bin, err := ResolveLiteParseBinary(context.Background(), LiteParseResolveOptions{
		ExplicitBin:         e.BinPath,
		CacheDir:            e.CacheDir,
		DisableAutoDownload: true,
		SkipPATH:            e.SkipPATH,
	})
	if err != nil || bin == "" {
		return "", "", false
	}
	ver, _ = VerifyLiteParseBinary(context.Background(), bin)
	e.resolveMu.Lock()
	e.resolvedBin = bin
	e.resolvedVer = ver
	e.fallbackActive = false
	e.fallbackUntil = time.Time{}
	e.resolveMu.Unlock()
	return bin, ver, true
}

func (e *LiteParseExtractor) resolveForExtract(ctx context.Context) (string, string, error) {
	if e == nil {
		return "", "", ErrExtractorUnavailable
	}
	now := time.Now()
	e.resolveMu.Lock()
	if e.resolvedBin != "" {
		b, v := e.resolvedBin, e.resolvedVer
		e.resolveMu.Unlock()
		return b, v, nil
	}
	if e.Fallback != nil && e.fallbackActive && now.Before(e.fallbackUntil) {
		e.resolveMu.Unlock()
		return "", "", ErrExtractorUnavailable
	}
	if e.fallbackActive && !now.Before(e.fallbackUntil) {
		e.fallbackActive = false
		e.fallbackUntil = time.Time{}
	}
	e.resolveMu.Unlock()

	bin, err := ResolveLiteParseBinary(ctx, LiteParseResolveOptions{
		ExplicitBin:             e.BinPath,
		CacheDir:                e.CacheDir,
		BaseURL:                 e.BaseURL,
		DisableAutoDownload:     e.DisableAutoDownload,
		AllowAutoDownloadInTest: e.AllowAutoDownloadInTest,
		SkipPATH:                e.SkipPATH,
	})
	if err != nil {
		if ctx.Err() == nil && e.Fallback != nil {
			e.recordFallback()
		}
		return "", "", err
	}
	ver, _ := VerifyLiteParseBinary(ctx, bin)
	e.resolveMu.Lock()
	e.resolvedBin = bin
	e.resolvedVer = ver
	e.fallbackActive = false
	e.fallbackUntil = time.Time{}
	e.resolveMu.Unlock()
	return bin, ver, nil
}

// Name returns the active extractor backend name.
func (e *LiteParseExtractor) Name() string {
	if _, _, ok := e.resolveFast(); ok {
		return "liteparse"
	}
	if e != nil && e.Fallback != nil &&
		(e.DisableAutoDownload || isLiteParseAutoDownloadDisabled(e.AllowAutoDownloadInTest) || e.isFallbackActive()) {
		return e.Fallback.Name()
	}
	return "liteparse"
}

// Version returns the extractor version fingerprint used for incremental re-indexing.
func (e *LiteParseExtractor) Version() string {
	if _, ver, ok := e.resolveFast(); ok {
		return formatLiteParseVersion(ver)
	}
	if e != nil && e.Fallback != nil &&
		(e.DisableAutoDownload || isLiteParseAutoDownloadDisabled(e.AllowAutoDownloadInTest) || e.isFallbackActive()) {
		return e.Fallback.Version()
	}
	return "liteparse-" + DefaultLiteParseTag
}

func formatLiteParseVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "liteparse-" + DefaultLiteParseTag
	}
	fields := strings.Fields(s)
	if len(fields) >= 2 && strings.EqualFold(fields[0], "lit") {
		return "liteparse-v" + strings.TrimPrefix(fields[1], "v")
	}
	if strings.HasPrefix(strings.ToLower(s), "liteparse") {
		return strings.ReplaceAll(s, " ", "-")
	}
	return "liteparse-" + strings.ReplaceAll(s, " ", "-")
}

// Extract parses pdfPath using LiteParse (`lit is-complex` + windowed
// `lit parse --no-ocr --num-workers 2 --format json`) with automatic fallback
// to e.Fallback when `lit` is unavailable or offline.
func (e *LiteParseExtractor) Extract(ctx context.Context, pdfPath string, opts ExtractOptions) (doc *ExtractedDoc, err error) {
	defer func() {
		if r := recover(); r != nil {
			doc = nil
			err = fmt.Errorf("%w: panic during liteparse extraction: %v", ErrCorruptPDF, r)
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

	litBin, litVer, err := e.resolveForExtract(ctx)
	if err != nil {
		if e != nil && e.Fallback != nil {
			return e.Fallback.Extract(ctx, pdfPath, opts)
		}
		return nil, ErrExtractorUnavailable
	}

	maxPages := opts.EffectiveMaxPages()
	maxBytes := opts.EffectiveMaxExtractedBytes()
	winSize := e.windowSize()
	workers := e.numWorkers()

	// Step 1: Run `lit is-complex --compact -q --max-pages <maxPages> <pdf>`.
	// Unix grep-style exit codes: rc==0 (0 complex pages) and rc==1 (>=1 complex page)
	// are BOTH valid successes when stdout is a valid JSON array.
	complexMap, probedPages, err := runLiteParseIsComplex(ctx, litBin, pdfPath, maxPages)
	if err != nil {
		return nil, err
	}

	// Step 2: Run windowed `lit parse --no-ocr --num-workers <N> --format json`.
	doc = &ExtractedDoc{
		ExtractorVersion: formatLiteParseVersion(litVer),
	}
	pagesByNum := make(map[int]ExtractedPage)
	var totalBytes int64
	knownTotalPages := probedPages
	useWindows := probedPages == 0 || probedPages > winSize

	windowStdoutCap := liteParseWindowStdoutCap(maxBytes)
	if e != nil && e.MaxWindowStdoutBytes > 0 {
		windowStdoutCap = e.MaxWindowStdoutBytes
	}
	if !useWindows {
		parsed, pErr := runLiteParseWindow(ctx, litBin, pdfPath, maxPages, workers, "", windowStdoutCap)
		if pErr != nil {
			if !errors.Is(pErr, errStdoutLimitExceeded) {
				return nil, pErr
			}
			endPage := probedPages
			if maxPages > 0 && endPage > maxPages {
				endPage = maxPages
			}
			if endPage <= 1 {
				return nil, fmt.Errorf("page 1: %w", pErr)
			}
			if _, splitErr := extractLiteParseSubRanges(ctx, litBin, pdfPath, maxPages, workers, 1, endPage, windowStdoutCap, maxBytes, doc, pagesByNum, &totalBytes, &knownTotalPages); splitErr != nil {
				return nil, splitErr
			}
		} else {
			mergeParsedWindow(doc, parsed, pagesByNum, &totalBytes)
			if parsed.totalPages > knownTotalPages {
				knownTotalPages = parsed.totalPages
			}
		}
	} else {
		for startPage := 1; startPage <= maxPages; startPage += winSize {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			endPage := startPage + winSize - 1
			if endPage > maxPages {
				endPage = maxPages
			}
			if knownTotalPages > 0 && endPage > knownTotalPages {
				endPage = knownTotalPages
			}
			if startPage > endPage {
				break
			}
			nPages, pErr := extractLiteParseRange(ctx, litBin, pdfPath, maxPages, workers, startPage, endPage, windowStdoutCap, maxBytes, doc, pagesByNum, &totalBytes, &knownTotalPages)
			if pErr != nil {
				return nil, pErr
			}

			if totalBytes > maxBytes {
				doc.Truncated = true
				break
			}
			if knownTotalPages > 0 && endPage >= knownTotalPages {
				break
			}
			if knownTotalPages == 0 && nPages < winSize {
				break
			}
		}
	}

	if doc.Title == "" || doc.Author == "" {
		enrichPDFMetadataFromFile(pdfPath, doc)
	}

	if knownTotalPages > maxPages {
		doc.Truncated = true
	}

	// Assemble pages in deterministic ascending page-number order.
	pageNums := make([]int, 0, len(pagesByNum))
	for pn := range pagesByNum {
		pageNums = append(pageNums, pn)
	}
	sort.Ints(pageNums)

	pages := make([]ExtractedPage, 0, len(pageNums))
	for _, pn := range pageNums {
		p := pagesByNum[pn]
		if comp, ok := complexMap[pn]; ok && comp.complex {
			p.Complex = true
			if p.ComplexityReason == "" {
				p.ComplexityReason = comp.reason
			}
		}
		pages = append(pages, p)
	}

	pages = NormalizeDocPages(pages)

	// Step 3: Selective per-page OCR (only when OCRMode != "off" and opts.OCR != nil).
	ocrMode := opts.EffectiveOCRMode()
	doc.ExtractorVersion = FormatExtractorVersionWithOCR(formatLiteParseVersion(litVer), ocrMode, opts.OCR)
	if opts.OCR != nil && ocrMode != "off" {
		targetIdx, targetPages := selectOCRPages(pages, ocrMode, opts.EffectiveOCRMaxPages())
		if len(targetPages) > 0 {
			pageErrs, readTexts, ocrErr := runSelectiveOCR(ctx, litBin, pdfPath, pages, targetIdx, targetPages, opts)
			if ocrErr != nil {
				return nil, ocrErr
			}
			for _, pageErr := range pageErrs {
				if pageErr == nil {
					continue
				}
				if doc.OCRFailedPages++; doc.OCRError == "" {
					doc.OCRError = pageErr.Error()
				}
				if !errors.Is(pageErr, ErrOCRPageFailed) {
					doc.OCRRetryablePages++
				}
				if errors.Is(pageErr, ErrOCRUnavailable) {
					doc.OCRUnavailable = true
				}
			}
			if doc.OCRFailedPages > 0 && len(readTexts) > 0 {
				doc.OCRPageTexts = readTexts
			}
		}
	}

	doc.Pages = pages
	if knownTotalPages > doc.PageCount {
		doc.PageCount = knownTotalPages
	}
	if len(pages) > doc.PageCount {
		doc.PageCount = len(pages)
	}

	EnforceExtractCaps(doc, opts)

	complexCount := 0
	ocrUsedCount := 0
	hasText := false
	for _, p := range doc.Pages {
		if p.Complex {
			complexCount++
		}
		if p.OCRUsed {
			ocrUsedCount++
		}
		if strings.TrimSpace(p.Text) != "" {
			hasText = true
		}
	}
	doc.ComplexPageCount = complexCount
	doc.OCRReadPages = ocrUsedCount

	if !hasText {
		if doc.OCRFailedPages > 0 {
			// Not "scanned without text": the text may be there, it was not read.
			doc.ExtractionQuality = "ocr_failed_no_text"
			return doc, fmt.Errorf("%w: no text, %d pages not read: %s", ErrOCRTransient, doc.OCRFailedPages, doc.OCRError)
		}
		if doc.Truncated {
			doc.ExtractionQuality = "truncated_no_text"
			return doc, ErrTruncatedNoText
		}
		doc.ExtractionQuality = "scanned_no_text"
		return doc, ErrScannedNoText
	}
	switch {
	case doc.Truncated:
		doc.ExtractionQuality = "partial_truncated"
	case doc.OCRFailedPages > 0:
		doc.ExtractionQuality = "liteparse_ocr_partial"
	case ocrUsedCount > 0:
		doc.ExtractionQuality = "liteparse_ocr"
	default:
		doc.ExtractionQuality = "liteparse"
	}
	return doc, nil
}

func selectOCRPages(pages []ExtractedPage, ocrMode string, maxPages int) (indices []int, pageNums []int) {
	if maxPages <= 0 {
		maxPages = DefaultOCRMaxPages
	}
	switch ocrMode {
	case "off":
		return nil, nil
	case "all":
		for i, p := range pages {
			if len(pageNums) >= maxPages {
				break
			}
			if p.PageNum > 0 {
				indices = append(indices, i)
				pageNums = append(pageNums, p.PageNum)
			}
		}
	case "auto", "cmd":
		for i, p := range pages {
			if len(pageNums) >= maxPages {
				break
			}
			if p.Complex && p.PageNum > 0 {
				indices = append(indices, i)
				pageNums = append(pageNums, p.PageNum)
			}
		}
	}
	return indices, pageNums
}

// runSelectiveOCR reads the target pages and writes their text into pages. A
// page present in opts.KnownOCRPages is reused without rendering or calling the
// OCR backend. A page that cannot be read keeps its extracted text and is
// marked OCRFailed; its error is returned in pageErrs, in the order of reading.
// readTexts holds the normalized text of every successfully read (or reused)
// target page. The third error ends the whole extraction: cancellation or the
// harness recursion guard.
func runSelectiveOCR(
	ctx context.Context,
	litBin, pdfPath string,
	pages []ExtractedPage,
	targetIndices []int,
	targetPageNums []int,
	opts ExtractOptions,
) (pageErrs []error, readTexts map[int]string, err error) {
	if len(targetPageNums) == 0 || opts.OCR == nil {
		return nil, nil, nil
	}

	readTexts = make(map[int]string, len(targetPageNums))
	var missingIndices []int
	var missingPageNums []int
	if len(opts.KnownOCRPages) > 0 {
		for i, pageNum := range targetPageNums {
			sliceIdx := targetIndices[i]
			if knownText, ok := opts.KnownOCRPages[pageNum]; ok {
				normText := NormalizePageText(knownText)
				if normText != "" {
					pages[sliceIdx].Text = normText
				}
				pages[sliceIdx].OCRUsed = true
				readTexts[pageNum] = normText
				continue
			}
			missingIndices = append(missingIndices, sliceIdx)
			missingPageNums = append(missingPageNums, pageNum)
		}
	} else {
		missingIndices = targetIndices
		missingPageNums = targetPageNums
	}
	if len(missingPageNums) == 0 {
		return nil, readTexts, nil
	}

	n := len(missingPageNums)
	first := ocrFirstPage(n, opts.OCRAttempt)
	missingIndices = slices.Concat(missingIndices[first:], missingIndices[:first])
	missingPageNums = slices.Concat(missingPageNums[first:], missingPageNums[:first])

	ocr := LimitOCROutage(opts.OCR)
	results := make([]string, len(missingPageNums))
	pageErrs = make([]error, len(missingPageNums))
	perPageTimeout := opts.EffectiveOCRTimeout()
	maxWorkers := opts.EffectiveOCRConcurrency()
	limit := &ocrDocumentLimit{}

	// Process in 32-page windows so at most one window of rendered PNGs resides
	// on disk at a time instead of materializing up to 200 PNGs up front.
	for start := 0; start < len(missingPageNums); start += DefaultLiteParseWindowPages {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		end := min(start+DefaultLiteParseWindowPages, len(missingPageNums))
		if err := runSelectiveOCRBatch(
			ctx,
			litBin,
			pdfPath,
			missingPageNums[start:end],
			results[start:end],
			pageErrs[start:end],
			ocr,
			limit,
			maxWorkers,
			perPageTimeout,
		); err != nil {
			return nil, nil, err
		}
	}

	for i, sliceIdx := range missingIndices {
		if pageErrs[i] != nil {
			pages[sliceIdx].OCRFailed = true
			continue
		}
		normText := NormalizePageText(results[i])
		if normText != "" {
			pages[sliceIdx].Text = normText
		}
		pages[sliceIdx].OCRUsed = true
		readTexts[missingPageNums[i]] = normText
	}
	return pageErrs, readTexts, nil
}

// ocrRenderIdle ends the rendering of a batch in which no page has succeeded for
// this long. Pages that render do not count, however many others fail. A variable
// for tests, like ocrRenderTimeout, the limit of one call.
var (
	ocrRenderIdle    = 2 * time.Minute
	ocrRenderTimeout = defaultScreenshotTimeout
)

// ocrRenderStep is how far apart single pages are rendered after a timeout.
const ocrRenderStep = 8

// ocrFirstPage returns where an attempt starts among n pages. A quarter of the
// document that is a multiple of ocrRenderStep would make every attempt begin
// with the same pages.
func ocrFirstPage(n, attempt int) int {
	first := attempt * n / 4
	if n/4%ocrRenderStep == 0 {
		first += attempt
	}
	return first % n
}

// renderPagesForOCR renders a batch of pages. If pages are missing afterwards,
// one of them may be the reason, so the missing ones are rendered again in two
// halves, and so on, wider ranges first. After a timeout, which also hits many
// slow pages together, they are rendered one by one, not in page order, so that
// a few neighboring pages that hang do not use up ocrRenderIdle.
func renderPagesForOCR(ctx context.Context, litBin, pdfPath string, batchPages []int, outDir string) (map[int]string, error) {
	rendered := make(map[int]string, len(batchPages))
	var firstErr error
	queue := [][]int{batchPages}
	for last := time.Now(); len(queue) > 0 && time.Since(last) < ocrRenderIdle; {
		pages := queue[0]
		queue = queue[1:]
		callCtx, cancel := context.WithTimeout(ctx, ocrRenderTimeout)
		got, err := RenderPagesPNG(callCtx, litBin, pdfPath, pages, DefaultOCRDPI, outDir)
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if firstErr == nil {
			firstErr = err
		}
		var missing []int
		for _, pn := range pages {
			if path := strings.TrimSpace(got[pn]); path != "" {
				rendered[pn] = path
				last = time.Now()
			} else {
				missing = append(missing, pn)
			}
		}
		if len(missing) == 0 || len(pages) < 2 {
			continue
		}
		if errors.Is(err, context.DeadlineExceeded) {
			for first := range min(ocrRenderStep, len(missing)) {
				for i := first; i < len(missing); i += ocrRenderStep {
					queue = append(queue, missing[i:i+1])
				}
			}
			continue
		}
		for part := range slices.Chunk(missing, (len(missing)+1)/2) {
			queue = append(queue, part)
		}
	}
	return rendered, firstErr
}

func runSelectiveOCRBatch(
	ctx context.Context,
	litBin, pdfPath string,
	batchPages []int,
	batchResults []string,
	batchErrs []error,
	ocr PageOCR,
	limit *ocrDocumentLimit,
	maxWorkers int,
	perPageTimeout time.Duration,
) error {
	batchDir, err := os.MkdirTemp("", "treedb-pdf-ocr-*")
	if err != nil {
		for i, pageNum := range batchPages {
			batchErrs[i] = fmt.Errorf("%w: page %d: create ocr render temp dir: %v", ErrOCRTransient, pageNum, err)
		}
		return ctx.Err()
	}
	defer os.RemoveAll(batchDir)

	rendered, renderErr := renderPagesForOCR(ctx, litBin, pdfPath, batchPages, batchDir)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	workers := max(1, min(maxWorkers, len(batchPages)))

	// Only the recursion guard stops the other pages: it is a wrong setup.
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()

	jobs := make(chan int, len(batchPages))
	for i := range batchPages {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if workCtx.Err() != nil {
					return
				}
				pageNum := batchPages[i]
				if batchErrs[i] = limit.skip(pageNum); batchErrs[i] != nil {
					continue
				}
				pngPath := strings.TrimSpace(rendered[pageNum])
				if pngPath == "" {
					cause := renderErr
					if cause == nil {
						cause = errors.New("missing rendered PNG")
					}
					batchErrs[i] = fmt.Errorf("%w: page %d: render page for ocr: %v", ErrOCRTransient, pageNum, cause)
					continue
				}
				started := time.Now()
				text, pageErr := invokePageOCRSafe(workCtx, ocr, pngPath, pageNum, perPageTimeout)
				limit.note(pageErr, time.Since(started))
				if pageErr != nil {
					if !errors.Is(pageErr, ErrOCRTransient) {
						pageErr = fmt.Errorf("%w: page %d: %w", ErrOCRTransient, pageNum, pageErr)
					}
					batchErrs[i] = pageErr
					if errors.Is(pageErr, ErrOCRRecursionGuard) {
						cancelWork()
					}
					continue
				}
				batchResults[i] = text
			}
		}()
	}
	wg.Wait()

	for _, pageErr := range batchErrs {
		if errors.Is(pageErr, ErrOCRRecursionGuard) {
			return pageErr
		}
	}
	return ctx.Err()
}

func invokePageOCRSafe(ctx context.Context, ocr PageOCR, pngPath string, pageNum int, timeout time.Duration) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text = ""
			err = fmt.Errorf("%w: page %d: ocr backend %q panicked: %v", ErrOCRTransient, pageNum, ocr.Name(), r)
		}
	}()
	// Backends implementing selfTimedPageOCR (e.g. LlamaPageOCR) enforce
	// per-page inference timeout internally after lazy model provisioning.
	if st, ok := ocr.(selfTimedPageOCR); ok && st.managesOwnTimeout() {
		return ocr.OCRPage(ctx, pngPath, pageNum)
	}
	pageCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		pageCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return ocr.OCRPage(pageCtx, pngPath, pageNum)
}

type isComplexPageEntry struct {
	pageNum       int
	complex       bool
	reason        string
	imageCoverage float64
	textChars     int
}

func liteParseWindowStdoutCap(maxExtractedBytes int64) int64 {
	capBytes := int64(minLiteParseWindowStdout)
	if maxExtractedBytes > 0 {
		if maxExtractedBytes > maxLiteParseWindowStdout/4 {
			capBytes = maxLiteParseWindowStdout
		} else if scaled := maxExtractedBytes * 4; scaled > capBytes {
			capBytes = scaled
		}
	}
	if capBytes > maxLiteParseWindowStdout {
		capBytes = maxLiteParseWindowStdout
	}
	return capBytes
}

// runBoundedLiteParseCmd executes litBin with bounded stdout and stderr buffers,
// killing the child process if stdout exceeds maxStdoutBytes or runCtx cancels.
func runBoundedLiteParseCmd(runCtx context.Context, litBin string, args []string, maxStdoutBytes int64) (stdoutBytes []byte, stderrText string, exitCode int, overflowed bool, runErr error) {
	cmd := exec.CommandContext(runCtx, litBin, args...)
	cmd.Env = liteParseCmdEnv(litBin)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", 0, false, err
	}
	stderr := &limitedBuffer{max: maxPDFToTextStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, "", 0, false, err
	}

	readDone := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-runCtx.Done():
			_ = stdout.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-readDone:
		}
	}()

	rawOut, readErr := io.ReadAll(io.LimitReader(stdout, maxStdoutBytes+1))
	close(readDone)
	<-cancelDone

	if int64(len(rawOut)) > maxStdoutBytes {
		overflowed = true
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return nil, strings.TrimSpace(stderr.String()), 0, overflowed, runCtx.Err()
	}
	if overflowed {
		return nil, strings.TrimSpace(stderr.String()), 0, true, nil
	}
	if readErr != nil {
		return nil, strings.TrimSpace(stderr.String()), 0, false, readErr
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return rawOut, strings.TrimSpace(stderr.String()), exitErr.ExitCode(), false, waitErr
		}
		return rawOut, strings.TrimSpace(stderr.String()), 0, false, waitErr
	}
	return rawOut, strings.TrimSpace(stderr.String()), 0, false, nil
}

func runLiteParseIsComplex(ctx context.Context, litBin, pdfPath string, maxPages int) (map[int]isComplexPageEntry, int, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, defaultIsComplexTimeout)
		defer cancel()
	}

	args := []string{"is-complex", "--compact", "-q"}
	if maxPages > 0 {
		args = append(args, "--max-pages", strconv.Itoa(maxPages))
	}
	args = append(args, pdfPath)

	rawOut, stderrMsg, exitCode, overflowed, err := runBoundedLiteParseCmd(runCtx, litBin, args, maxLiteParseIsComplexStdout)
	if runCtx.Err() != nil {
		return nil, 0, runCtx.Err()
	}
	if overflowed {
		return nil, 0, fmt.Errorf("%w: lit is-complex stdout exceeded %d bytes", errStdoutLimitExceeded, maxLiteParseIsComplexStdout)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, 0, fmt.Errorf("run lit is-complex: %w", err)
		}
	}

	raw := bytes.TrimSpace(rawOut)
	// CRITICAL: `lit is-complex` exits rc=0 (0 pages flagged) OR rc=1 (>=1 page flagged),
	// emitting a JSON array to stdout in both cases.
	if (exitCode == 0 || exitCode == 1) && isJSONArrayBytes(raw) {
		byPage, maxPage, parseErr := parseLiteParseIsComplexJSON(raw)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("%w: parse lit is-complex json: %v", ErrCorruptPDF, parseErr)
		}
		return byPage, maxPage, nil
	}

	msg := stderrMsg
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", exitCode)
	}
	return nil, 0, fmt.Errorf("%w: lit is-complex: %s", ErrCorruptPDF, msg)
}

func parseLiteParseIsComplexJSON(raw []byte) (map[int]isComplexPageEntry, int, error) {
	byPage := make(map[int]isComplexPageEntry)
	maxPage := 0
	count := 0
	var scratch []byte
	err := jsoncodec.DecodeArray(raw, func(elem []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return fmt.Errorf("expected complexity object, got %s", dt)
		}
		count++
		var entry isComplexPageEntry
		var reasons []string
		if objErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "page_number", "page", "page_num":
				entry.pageNum, fErr = jsoncodec.Int(v, vdt)
			case "needs_ocr", "complex", "is_complex":
				var b bool
				b, fErr = jsoncodec.Bool(v, vdt)
				if b {
					entry.complex = true
				}
			case "reason":
				var s string
				s, fErr = jsoncodec.String(v, vdt, &scratch)
				if s != "" {
					reasons = append(reasons, s)
				}
			case "reasons":
				if vdt == jsonparser.Array {
					var rs []string
					rs, fErr = jsoncodec.StringSlice(v, vdt, &scratch)
					reasons = append(reasons, rs...)
				} else if vdt == jsonparser.String {
					var s string
					s, fErr = jsoncodec.String(v, vdt, &scratch)
					if s != "" {
						reasons = append(reasons, s)
					}
				}
			case "image_coverage":
				entry.imageCoverage, fErr = jsoncodec.Float64(v, vdt)
			case "text_length", "text_chars":
				entry.textChars, fErr = jsoncodec.Int(v, vdt)
			}
			return fErr
		}); objErr != nil {
			return objErr
		}
		if entry.pageNum <= 0 {
			entry.pageNum = count
		}
		if len(reasons) > 0 {
			entry.reason = strings.Join(reasons, ",")
			entry.complex = true
		}
		byPage[entry.pageNum] = entry
		if entry.pageNum > maxPage {
			maxPage = entry.pageNum
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if count > maxPage {
		maxPage = count
	}
	return byPage, maxPage, nil
}

type liteParseWindowResult struct {
	totalPages int
	title      string
	author     string
	outline    []OutlineNode
	pages      []ExtractedPage
}

func runLiteParseWindow(ctx context.Context, litBin, pdfPath string, maxPages, numWorkers int, targetPages string, maxStdoutBytes int64) (*liteParseWindowResult, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, defaultLiteParseTimeout)
		defer cancel()
	}

	args := []string{
		"parse",
		"--no-ocr",
		"--num-workers", strconv.Itoa(numWorkers),
		"--format", "json",
		"-q",
	}
	if maxPages > 0 {
		args = append(args, "--max-pages", strconv.Itoa(maxPages))
	}
	if strings.TrimSpace(targetPages) != "" {
		args = append(args, "--target-pages", strings.TrimSpace(targetPages))
	}
	args = append(args, pdfPath)

	rawOut, stderrMsg, _, overflowed, err := runBoundedLiteParseCmd(runCtx, litBin, args, maxStdoutBytes)
	if runCtx.Err() != nil {
		return nil, runCtx.Err()
	}
	if overflowed {
		return nil, fmt.Errorf("%w (%d bytes)", errStdoutLimitExceeded, maxStdoutBytes)
	}
	if err != nil {
		if stderrMsg != "" {
			return nil, fmt.Errorf("%w: lit parse: %s", ErrCorruptPDF, stderrMsg)
		}
		return nil, fmt.Errorf("%w: lit parse: %v", ErrCorruptPDF, err)
	}

	raw := bytes.TrimSpace(rawOut)
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: lit parse produced empty output", ErrCorruptPDF)
	}
	res, err := parseLiteParseJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: decode lit parse json: %v", ErrCorruptPDF, err)
	}
	return res, nil
}

func mergeParsedWindow(doc *ExtractedDoc, win *liteParseWindowResult, pagesByNum map[int]ExtractedPage, totalBytes *int64) {
	if win == nil {
		return
	}
	if doc.Title == "" && win.title != "" {
		doc.Title = win.title
	}
	if doc.Author == "" && win.author != "" {
		doc.Author = win.author
	}
	if len(doc.Outline) == 0 && len(win.outline) > 0 {
		doc.Outline = append(doc.Outline, win.outline...)
	}
	if win.totalPages > doc.PageCount {
		doc.PageCount = win.totalPages
	}
	for _, p := range win.pages {
		if prev, exists := pagesByNum[p.PageNum]; exists {
			*totalBytes -= int64(len(prev.Text))
		}
		pagesByNum[p.PageNum] = p
		*totalBytes += int64(len(p.Text))
	}
}

func extractLiteParseRange(
	ctx context.Context,
	litBin, pdfPath string,
	maxPages, workers int,
	startPage, endPage int,
	windowStdoutCap, maxBytes int64,
	doc *ExtractedDoc,
	pagesByNum map[int]ExtractedPage,
	totalBytes *int64,
	knownTotalPages *int,
) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	targetRange := fmt.Sprintf("%d-%d", startPage, endPage)
	parsed, pErr := runLiteParseWindow(ctx, litBin, pdfPath, maxPages, workers, targetRange, windowStdoutCap)
	if pErr == nil {
		if parsed.totalPages > *knownTotalPages {
			*knownTotalPages = parsed.totalPages
		}
		mergeParsedWindow(doc, parsed, pagesByNum, totalBytes)
		return len(parsed.pages), nil
	}
	if !errors.Is(pErr, errStdoutLimitExceeded) {
		return 0, pErr
	}
	if endPage <= startPage {
		return 0, fmt.Errorf("page %d: %w", startPage, pErr)
	}
	return extractLiteParseSubRanges(ctx, litBin, pdfPath, maxPages, workers, startPage, endPage, windowStdoutCap, maxBytes, doc, pagesByNum, totalBytes, knownTotalPages)
}

func extractLiteParseSubRanges(
	ctx context.Context,
	litBin, pdfPath string,
	maxPages, workers int,
	startPage, endPage int,
	windowStdoutCap, maxBytes int64,
	doc *ExtractedDoc,
	pagesByNum map[int]ExtractedPage,
	totalBytes *int64,
	knownTotalPages *int,
) (int, error) {
	span := endPage - startPage + 1
	step := 1
	if span > 8 {
		step = 8
	}
	totalReturned := 0
	for s := startPage; s <= endPage; s += step {
		if err := ctx.Err(); err != nil {
			return totalReturned, err
		}
		e := s + step - 1
		if e > endPage {
			e = endPage
		}
		if *knownTotalPages > 0 && e > *knownTotalPages {
			e = *knownTotalPages
		}
		if s > e {
			break
		}
		n, err := extractLiteParseRange(ctx, litBin, pdfPath, maxPages, workers, s, e, windowStdoutCap, maxBytes, doc, pagesByNum, totalBytes, knownTotalPages)
		if err != nil {
			return totalReturned, err
		}
		totalReturned += n
		if *totalBytes > maxBytes {
			doc.Truncated = true
			break
		}
		if *knownTotalPages > 0 && e >= *knownTotalPages {
			break
		}
	}
	return totalReturned, nil
}

// enrichPDFMetadataFromFile populates missing doc.Title / doc.Author fields
// from the PDF's `/Info` dictionary using a strictly bounded (first + last 64 KiB)
// pure-Go scan. Panic-safe and best-effort so real PDFs whose `lit parse` JSON
// omits document-level metadata still support `author=...` filters.
func enrichPDFMetadataFromFile(pdfPath string, doc *ExtractedDoc) {
	defer func() { _ = recover() }()
	if doc == nil || (doc.Title != "" && doc.Author != "") || strings.TrimSpace(pdfPath) == "" {
		return
	}
	f, err := os.Open(pdfPath)
	if err != nil {
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return
	}
	size := info.Size()

	headLen := size
	if headLen > pdfMetaScanWindowBytes {
		headLen = pdfMetaScanWindowBytes
	}
	headBuf := make([]byte, headLen)
	n, _ := io.ReadFull(f, headBuf)
	headBuf = headBuf[:n]

	var tailBuf []byte
	if size > pdfMetaScanWindowBytes {
		tailOffset := size - pdfMetaScanWindowBytes
		if _, sErr := f.Seek(tailOffset, io.SeekStart); sErr == nil {
			tailBuf = make([]byte, pdfMetaScanWindowBytes)
			tn, _ := io.ReadFull(f, tailBuf)
			tailBuf = tailBuf[:tn]
		}
	}

	title, author := extractPDFInfoMetadata(headBuf, tailBuf)
	if doc.Title == "" && title != "" {
		doc.Title = title
	}
	if doc.Author == "" && author != "" {
		doc.Author = author
	}
}

func extractPDFInfoMetadata(headBuf, tailBuf []byte) (title, author string) {
	// Prefer tail first (standard PDFs place trailer and /Info near EOF), then head (linearized PDFs).
	windows := make([][]byte, 0, 2)
	if len(tailBuf) > 0 {
		windows = append(windows, tailBuf)
	}
	if len(headBuf) > 0 {
		windows = append(windows, headBuf)
	}

	// 1. Follow explicit `/Info N G R` or inline `/Info << ... >>` in trailer/header.
	for _, w := range windows {
		if dict, objNum, gen, ok := findPDFInfoRefOrInline(w); ok {
			if len(dict) > 0 {
				t, a := parsePDFInfoDictTitleAuthor(dict)
				if t != "" || a != "" {
					return t, a
				}
			} else if objNum > 0 {
				for _, searchWin := range windows {
					if objDict, found := findPDFObjectDict(searchWin, objNum, gen); found {
						t, a := parsePDFInfoDictTitleAuthor(objDict)
						if t != "" || a != "" {
							return t, a
						}
					}
				}
			}
		}
	}

	// 2. Fallback: scan `<< ... >>` dictionaries that look like an /Info dict
	// (skipping outline/bookmark items which carry /Parent, /Dest, /First, /Next, /Prev, or /A).
	for _, w := range windows {
		pos := 0
		for pos < len(w) {
			idx := bytes.Index(w[pos:], []byte("<<"))
			if idx < 0 {
				break
			}
			dictStart := pos + idx
			dictEnd := findMatchingPDFDictEnd(w, dictStart)
			if dictEnd < 0 {
				pos = dictStart + 2
				continue
			}
			dict := w[dictStart+2 : dictEnd]
			pos = dictEnd + 2
			if isLikelyPDFOutlineDict(dict) {
				continue
			}
			t, a := parsePDFInfoDictTitleAuthor(dict)
			if title == "" && t != "" {
				title = t
			}
			if author == "" && a != "" {
				author = a
			}
			if title != "" && author != "" {
				return title, author
			}
		}
	}
	return title, author
}

func isPDFDelimiterOrSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', 0, '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	default:
		return false
	}
}

func skipPDFWhitespace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n', '\f', 0:
			i++
		default:
			return i
		}
	}
	return i
}

func findPDFInfoRefOrInline(buf []byte) (inlineDict []byte, objNum int, gen int, ok bool) {
	pos := 0
	for pos < len(buf) {
		idx := bytes.Index(buf[pos:], []byte("/Info"))
		if idx < 0 {
			return nil, 0, 0, false
		}
		after := pos + idx + len("/Info")
		pos = after
		if after >= len(buf) || !isPDFDelimiterOrSpace(buf[after]) {
			continue
		}
		cur := skipPDFWhitespace(buf, after)
		if cur+1 < len(buf) && buf[cur] == '<' && buf[cur+1] == '<' {
			end := findMatchingPDFDictEnd(buf, cur)
			if end > cur+2 {
				return buf[cur+2 : end], 0, 0, true
			}
			continue
		}
		n, nextIdx, nOk := parsePDFUnsignedInt(buf, cur)
		if !nOk || n <= 0 {
			continue
		}
		cur = skipPDFWhitespace(buf, nextIdx)
		g, nextIdx2, gOk := parsePDFUnsignedInt(buf, cur)
		if !gOk {
			continue
		}
		cur = skipPDFWhitespace(buf, nextIdx2)
		if cur < len(buf) && buf[cur] == 'R' && (cur+1 >= len(buf) || isPDFDelimiterOrSpace(buf[cur+1])) {
			return nil, n, g, true
		}
	}
	return nil, 0, 0, false
}

func parsePDFUnsignedInt(b []byte, start int) (val int, next int, ok bool) {
	i := start
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		if i-start > 9 {
			return 0, start, false
		}
		val = val*10 + int(b[i]-'0')
		i++
	}
	if i == start {
		return 0, start, false
	}
	return val, i, true
}

func findPDFObjectDict(buf []byte, objNum, gen int) ([]byte, bool) {
	marker := []byte(fmt.Sprintf("%d %d obj", objNum, gen))
	pos := 0
	for pos < len(buf) {
		idx := bytes.Index(buf[pos:], marker)
		if idx < 0 {
			return nil, false
		}
		abs := pos + idx
		pos = abs + len(marker)
		if abs > 0 && !isPDFDelimiterOrSpace(buf[abs-1]) {
			continue
		}
		after := abs + len(marker)
		if after < len(buf) && !isPDFDelimiterOrSpace(buf[after]) {
			continue
		}
		cur := skipPDFWhitespace(buf, after)
		if cur+1 < len(buf) && buf[cur] == '<' && buf[cur+1] == '<' {
			end := findMatchingPDFDictEnd(buf, cur)
			if end > cur+2 {
				return buf[cur+2 : end], true
			}
		}
	}
	return nil, false
}

func findMatchingPDFDictEnd(buf []byte, start int) int {
	if start+1 >= len(buf) || buf[start] != '<' || buf[start+1] != '<' {
		return -1
	}
	depth := 1
	i := start + 2
	maxEnd := start + 16384
	if maxEnd > len(buf) {
		maxEnd = len(buf)
	}
	for i < maxEnd {
		switch buf[i] {
		case '(':
			_, next := decodePDFLiteralString(buf, i)
			if next <= i {
				i++
			} else {
				i = next
			}
		case '<':
			if i+1 < maxEnd && buf[i+1] == '<' {
				depth++
				i += 2
			} else {
				i++
			}
		case '>':
			if i+1 < maxEnd && buf[i+1] == '>' {
				depth--
				if depth == 0 {
					return i
				}
				i += 2
			} else {
				i++
			}
		default:
			i++
		}
	}
	return -1
}

func isLikelyPDFOutlineDict(dict []byte) bool {
	for _, key := range [][]byte{[]byte("/Parent"), []byte("/Dest"), []byte("/First"), []byte("/Next"), []byte("/Prev")} {
		if hasPDFDictKey(dict, key) {
			return true
		}
	}
	return false
}

func hasPDFDictKey(dict, key []byte) bool {
	pos := 0
	for pos < len(dict) {
		idx := bytes.Index(dict[pos:], key)
		if idx < 0 {
			return false
		}
		after := pos + idx + len(key)
		pos = after
		if after >= len(dict) || isPDFDelimiterOrSpace(dict[after]) {
			return true
		}
	}
	return false
}

func parsePDFInfoDictTitleAuthor(dict []byte) (title, author string) {
	title = extractPDFDictStringValue(dict, []byte("/Title"))
	author = extractPDFDictStringValue(dict, []byte("/Author"))
	return title, author
}

func extractPDFDictStringValue(dict, key []byte) string {
	pos := 0
	for pos < len(dict) {
		idx := bytes.Index(dict[pos:], key)
		if idx < 0 {
			return ""
		}
		after := pos + idx + len(key)
		pos = after
		if after >= len(dict) || !isPDFDelimiterOrSpace(dict[after]) {
			continue
		}
		cur := skipPDFWhitespace(dict, after)
		if cur >= len(dict) {
			return ""
		}
		var raw []byte
		switch dict[cur] {
		case '(':
			raw, _ = decodePDFLiteralString(dict, cur)
		case '<':
			if cur+1 < len(dict) && dict[cur+1] == '<' {
				continue
			}
			raw, _ = decodePDFHexString(dict, cur)
		default:
			continue
		}
		if s := sanitizePDFMetadataString(decodePDFTextBytes(raw)); s != "" {
			return s
		}
	}
	return ""
}

func decodePDFLiteralString(buf []byte, start int) ([]byte, int) {
	if start >= len(buf) || buf[start] != '(' {
		return nil, start
	}
	out := make([]byte, 0, 64)
	depth := 1
	i := start + 1
	for i < len(buf) && depth > 0 {
		b := buf[i]
		if b == '\\' {
			i++
			if i >= len(buf) {
				break
			}
			esc := buf[i]
			switch esc {
			case 'n':
				appendCappedByte(&out, '\n')
				i++
			case 'r':
				appendCappedByte(&out, '\r')
				i++
			case 't':
				appendCappedByte(&out, '\t')
				i++
			case 'b':
				appendCappedByte(&out, '\b')
				i++
			case 'f':
				appendCappedByte(&out, '\f')
				i++
			case '(', ')', '\\':
				appendCappedByte(&out, esc)
				i++
			case '\r':
				i++
				if i < len(buf) && buf[i] == '\n' {
					i++
				}
			case '\n':
				i++
			default:
				if esc >= '0' && esc <= '7' {
					val := int(esc - '0')
					i++
					for digits := 1; digits < 3 && i < len(buf) && buf[i] >= '0' && buf[i] <= '7'; digits++ {
						val = val*8 + int(buf[i]-'0')
						i++
					}
					appendCappedByte(&out, byte(val&0xff))
				} else {
					appendCappedByte(&out, esc)
					i++
				}
			}
			continue
		}
		switch b {
		case '(':
			depth++
			appendCappedByte(&out, b)
		case ')':
			depth--
			if depth > 0 {
				appendCappedByte(&out, b)
			}
		default:
			appendCappedByte(&out, b)
		}
		i++
	}
	return out, i
}

func decodePDFHexString(buf []byte, start int) ([]byte, int) {
	if start >= len(buf) || buf[start] != '<' {
		return nil, start
	}
	out := make([]byte, 0, 64)
	i := start + 1
	haveHi := false
	var hi byte
	for i < len(buf) {
		b := buf[i]
		i++
		if b == '>' {
			break
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' {
			continue
		}
		nib, ok := hexNibble(b)
		if !ok {
			return nil, i
		}
		if !haveHi {
			hi = nib
			haveHi = true
		} else {
			appendCappedByte(&out, (hi<<4)|nib)
			haveHi = false
		}
	}
	if haveHi {
		appendCappedByte(&out, hi<<4)
	}
	return out, i
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func appendCappedByte(out *[]byte, b byte) {
	if len(*out) < maxPDFMetaDecodedBytes {
		*out = append(*out, b)
	}
}

func decodePDFTextBytes(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	// UTF-16BE with BOM (PDF standard Unicode text string).
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		body := raw[2:]
		u16 := make([]uint16, 0, len(body)/2)
		for i := 0; i+1 < len(body); i += 2 {
			u16 = append(u16, binary.BigEndian.Uint16(body[i:i+2]))
		}
		return string(utf16.Decode(u16))
	}
	// UTF-16LE with BOM.
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		body := raw[2:]
		u16 := make([]uint16, 0, len(body)/2)
		for i := 0; i+1 < len(body); i += 2 {
			u16 = append(u16, binary.LittleEndian.Uint16(body[i:i+2]))
		}
		return string(utf16.Decode(u16))
	}
	// UTF-8 with BOM (PDF 2.0).
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		raw = raw[3:]
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	var sb strings.Builder
	sb.Grow(len(raw))
	for _, b := range raw {
		sb.WriteRune(rune(b))
	}
	return sb.String()
}

func sanitizePDFMetadataString(s string) string {
	if s == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(s))
	runes := 0
	for _, r := range s {
		if r == 0 || (r < 0x20 && r != ' ' && r != '\t') || r == 0x7f {
			continue
		}
		if r == '\t' {
			r = ' '
		}
		sb.WriteRune(r)
		runes++
		if runes >= 256 {
			break
		}
	}
	return strings.TrimSpace(sb.String())
}

func parseLiteParseJSON(raw []byte) (*liteParseWindowResult, error) {
	out := &liteParseWindowResult{}
	var scratch []byte
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "total_pages", "totalPages", "page_count":
			out.totalPages, fErr = jsoncodec.Int(val, dt)
		case "title":
			out.title, fErr = jsoncodec.String(val, dt, &scratch)
		case "author":
			out.author, fErr = jsoncodec.String(val, dt, &scratch)
		case "metadata", "doc_meta":
			if dt == jsonparser.Object {
				fErr = jsoncodec.DecodeObject(val, func(mk, mv []byte, mdt jsonparser.ValueType) error {
					switch string(mk) {
					case "title":
						if out.title == "" {
							var err error
							out.title, err = jsoncodec.String(mv, mdt, &scratch)
							return err
						}
					case "author":
						if out.author == "" {
							var err error
							out.author, err = jsoncodec.String(mv, mdt, &scratch)
							return err
						}
					}
					return nil
				})
			}
		case "outline":
			if dt == jsonparser.Array {
				fErr = decodeLiteParseOutlineArray(val, 1, &out.outline, &scratch)
			}
		case "pages":
			if dt == jsonparser.Array {
				idx := 0
				fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return fmt.Errorf("expected page object, got %s", edt)
					}
					idx++
					p, pErr := decodeLiteParsePage(elem, idx, &scratch)
					if pErr != nil {
						return pErr
					}
					out.pages = append(out.pages, p)
					return nil
				})
			}
		}
		return fErr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func decodeLiteParseOutlineArray(raw []byte, defaultLevel int, out *[]OutlineNode, scratch *[]byte) error {
	return jsoncodec.DecodeArray(raw, func(elem []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var node OutlineNode
		node.Level = defaultLevel
		var childrenRaw []byte
		var hasChildren bool
		if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "title", "label", "name":
				node.Title, fErr = jsoncodec.String(v, vdt, scratch)
			case "level", "depth":
				lvl, err := jsoncodec.Int(v, vdt)
				if err != nil {
					return err
				}
				if lvl > 0 {
					node.Level = lvl
				}
			case "page", "page_num", "page_number":
				node.Page, fErr = jsoncodec.Int(v, vdt)
			case "children", "items":
				if vdt == jsonparser.Array {
					childrenRaw = v
					hasChildren = true
				}
			}
			return fErr
		}); err != nil {
			return err
		}
		node.Title = strings.TrimSpace(node.Title)
		if node.Title != "" && node.Page > 0 {
			*out = append(*out, node)
		}
		if hasChildren {
			if err := decodeLiteParseOutlineArray(childrenRaw, node.Level+1, out, scratch); err != nil {
				return err
			}
		}
		return nil
	})
}

type rectBox struct {
	x, y, w, h float64
	valid      bool
}

func decodeRectBox(raw []byte) (rectBox, error) {
	var r rectBox
	var sawX, sawY bool
	err := jsoncodec.DecodeObject(raw, func(k, v []byte, vdt jsonparser.ValueType) error {
		var fErr error
		switch string(k) {
		case "x", "x0", "left":
			r.x, fErr = jsoncodec.Float64(v, vdt)
			sawX = true
		case "y", "y0", "top":
			r.y, fErr = jsoncodec.Float64(v, vdt)
			sawY = true
		case "width", "w":
			r.w, fErr = jsoncodec.Float64(v, vdt)
		case "height", "h":
			r.h, fErr = jsoncodec.Float64(v, vdt)
		}
		return fErr
	})
	if err != nil {
		return rectBox{}, err
	}
	if sawX || sawY || r.w > 0 || r.h > 0 {
		r.valid = true
	}
	return r, nil
}

func decodeLiteParsePage(elem []byte, fallbackPageNum int, scratch *[]byte) (ExtractedPage, error) {
	var page ExtractedPage
	var pageWidth, pageHeight float64
	var contentBounds rectBox
	var haveUnion bool
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)

	err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
		var fErr error
		switch string(k) {
		case "page", "page_num", "page_number":
			page.PageNum, fErr = jsoncodec.Int(v, vdt)
		case "page_label", "pageLabel":
			page.PageLabel, fErr = jsoncodec.String(v, vdt, scratch)
		case "width":
			pageWidth, fErr = jsoncodec.Float64(v, vdt)
		case "height":
			pageHeight, fErr = jsoncodec.Float64(v, vdt)
		case "text":
			page.Text, fErr = jsoncodec.String(v, vdt, scratch)
		case "content_bounds", "contentBounds":
			if vdt == jsonparser.Object {
				contentBounds, fErr = decodeRectBox(v)
			}
		case "text_items", "textItems":
			if vdt == jsonparser.Array {
				fErr = jsoncodec.DecodeArray(v, func(item []byte, idt jsonparser.ValueType) error {
					if idt != jsonparser.Object {
						return nil
					}
					r, rErr := decodeRectBox(item)
					if rErr != nil || !r.valid {
						return rErr
					}
					x0, y0 := r.x, r.y
					x1, y1 := r.x+math.Max(0, r.w), r.y+math.Max(0, r.h)
					if x0 < minX {
						minX = x0
					}
					if y0 < minY {
						minY = y0
					}
					if x1 > maxX {
						maxX = x1
					}
					if y1 > maxY {
						maxY = y1
					}
					haveUnion = true
					return nil
				})
			}
		case "complexity":
			if vdt == jsonparser.Object {
				var reasons []string
				fErr = jsoncodec.DecodeObject(v, func(ck, cv []byte, cvdt jsonparser.ValueType) error {
					var cErr error
					switch string(ck) {
					case "needs_ocr", "complex", "is_complex":
						var b bool
						b, cErr = jsoncodec.Bool(cv, cvdt)
						if b {
							page.Complex = true
						}
					case "reason":
						var s string
						s, cErr = jsoncodec.String(cv, cvdt, scratch)
						if s != "" {
							reasons = append(reasons, s)
						}
					case "reasons":
						if cvdt == jsonparser.Array {
							var rs []string
							rs, cErr = jsoncodec.StringSlice(cv, cvdt, scratch)
							reasons = append(reasons, rs...)
						}
					}
					return cErr
				})
				if len(reasons) > 0 {
					page.Complex = true
					page.ComplexityReason = strings.Join(reasons, ",")
				}
			}
		}
		return fErr
	})
	if err != nil {
		return ExtractedPage{}, err
	}
	if page.PageNum <= 0 {
		page.PageNum = fallbackPageNum
	}

	if !haveUnion && contentBounds.valid {
		minX = contentBounds.x
		minY = contentBounds.y
		maxX = contentBounds.x + math.Max(0, contentBounds.w)
		maxY = contentBounds.y + math.Max(0, contentBounds.h)
		haveUnion = true
	}
	if haveUnion && !math.IsInf(minX, 0) && !math.IsInf(maxX, 0) {
		bb := BBox{
			Page: page.PageNum,
			X0:   minX,
			Y0:   minY,
			X1:   maxX,
			Y1:   maxY,
			Kind: "text",
		}
		if pageWidth > 0 && pageHeight > 0 {
			bb.X0 = round4(clamp01(minX / pageWidth))
			bb.Y0 = round4(clamp01(minY / pageHeight))
			bb.X1 = round4(clamp01(maxX / pageWidth))
			bb.Y1 = round4(clamp01(maxY / pageHeight))
		}
		page.BBoxes = []BBox{bb}
	}
	return page, nil
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// RenderPagesPNG renders the requested 1-based PDF pages into outDir using
// `lit screenshot --target-pages "<csv>" --dpi <dpi> -o <outDir> -q <pdfPath>`
// and returns a map of 1-based page number -> absolute PNG path.
// Shared canonical helper used by MCP `get_file_context(include_image=true)`
// and Phase 3 selective page OCR.
func RenderPagesPNG(ctx context.Context, litBin, pdfPath string, pages []int, dpi int, outDir string) (map[int]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pdfPath) == "" {
		return nil, errors.New("pdfPath is required")
	}
	if strings.TrimSpace(outDir) == "" {
		return nil, errors.New("outDir is required")
	}
	uniquePages := normalizeRequestedPages(pages)
	if len(uniquePages) == 0 {
		return nil, errors.New("at least one positive 1-based page number is required")
	}
	if dpi <= 0 {
		dpi = defaultScreenshotDPI
	}

	bin := strings.TrimSpace(litBin)
	if bin == "" {
		resolved, err := ResolveLiteParseBinary(ctx, LiteParseResolveOptions{})
		if err != nil {
			return nil, err
		}
		bin = resolved
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create screenshot output dir: %w", err)
	}

	pageTokens := make([]string, len(uniquePages))
	for i, p := range uniquePages {
		pageTokens[i] = strconv.Itoa(p)
	}
	csv := strings.Join(pageTokens, ",")

	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, defaultScreenshotTimeout)
		defer cancel()
	}

	args := []string{
		"screenshot",
		"--target-pages", csv,
		"--dpi", strconv.Itoa(dpi),
		"-o", outDir,
		"-q",
		pdfPath,
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Env = liteParseCmdEnv(bin)
	stderr := &limitedBuffer{max: maxPDFToTextStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("lit screenshot: %s", msg)
		}
		return nil, fmt.Errorf("lit screenshot: %w", err)
	}

	want := make(map[int]struct{}, len(uniquePages))
	for _, p := range uniquePages {
		want[p] = struct{}{}
	}
	result := make(map[int]string, len(uniquePages))
	for _, p := range uniquePages {
		cand := filepath.Join(outDir, fmt.Sprintf("page_%d.png", p))
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Size() > 0 {
			abs, err := filepath.Abs(cand)
			if err != nil {
				abs = cand
			}
			result[p] = abs
		}
	}
	if len(result) < len(uniquePages) {
		entries, err := os.ReadDir(outDir)
		if err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				if pn, ok := parseScreenshotPageFilename(ent.Name()); ok {
					if _, needed := want[pn]; needed {
						if _, already := result[pn]; !already {
							full := filepath.Join(outDir, ent.Name())
							if info, stErr := ent.Info(); stErr == nil && info.Size() > 0 {
								abs, err := filepath.Abs(full)
								if err != nil {
									abs = full
								}
								result[pn] = abs
							}
						}
					}
				}
			}
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("lit screenshot produced no PNG files for pages %s in %s", csv, outDir)
	}
	return result, nil
}

func normalizeRequestedPages(pages []int) []int {
	if len(pages) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(pages))
	out := make([]int, 0, len(pages))
	for _, p := range pages {
		if p <= 0 {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

func parseScreenshotPageFilename(name string) (int, bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if !strings.HasSuffix(lower, ".png") {
		return 0, false
	}
	stem := strings.TrimSuffix(lower, ".png")
	switch {
	case strings.HasPrefix(stem, "page_"):
		stem = strings.TrimPrefix(stem, "page_")
	case strings.HasPrefix(stem, "page-"):
		stem = strings.TrimPrefix(stem, "page-")
	default:
		return 0, false
	}
	n, err := strconv.Atoi(stem)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
