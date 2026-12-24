package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// Retries of a PDF that could not be read completely. The state is stored with
// the file, so it survives a restart and holds no matter how often a sync runs.
const pdfReadAttempts = 4

var pdfRetryWaits = [...]time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}

// pdfOutageWait applies when the OCR backend was down. That is no attempt.
const pdfOutageWait = time.Hour

const (
	pdfDeferredReason = "extract_deferred"   // waiting for a retry, no usable content yet
	pdfNoTextQuality  = "ocr_failed_no_text" // gave up: no text without OCR
	pdfFailedQuality  = "extract_failed"     // gave up: the extractor failed
	pdfNoRetry        = 0                    // RepoFileMeta.RetryAt: no further attempt
)

// pdfRetryKey identifies what is being tried. A different key starts over.
func pdfRetryKey(contentSHA, extractorVersion, extractConfig string, ocrTimeout time.Duration) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%d", contentSHA, extractorVersion, extractConfig, ocrTimeout))
	return hex.EncodeToString(sum[:8])
}

// pdfRetryDue reports whether a file must be read again although its content and
// settings match the stored record.
func pdfRetryDue(prev RepoFileMeta, key string, now time.Time) bool {
	if prev.RetryKey != key {
		return prev.RetryAttempts > 0 || prev.RetryAt > 0 // for example a longer OCR timeout
	}
	return prev.RetryAt > 0 && now.Unix() >= prev.RetryAt
}

// pdfRetryWaiting reports whether key was tried and is not due yet, or never
// again.
func pdfRetryWaiting(prev RepoFileMeta, key string, now time.Time) bool {
	return prev.RetryKey == key && !pdfRetryDue(prev, key, now)
}

// pdfRead describes one incomplete read of a PDF.
type pdfRead struct {
	readPages   int // pages read by OCR
	failedPages int
	retryable   bool // trying again later may help
	outage      bool // the OCR backend was down
	noResult    bool // nothing to store: no text, or the extractor failed
}

type pdfDecision int

const (
	pdfStore  pdfDecision = iota // store the new result, including its gaps
	pdfKeep                      // the stored chunks are as good or better; only note the attempt
	pdfDefer                     // the new result cannot be stored yet; leave everything as it is
	pdfGiveUp                    // record that this file has no usable content
)

// pdfStored says how far the stored record still applies.
type pdfStored struct {
	current bool // its chunks have the wanted chunking and vectors
	matches bool // current, and also content, extractor and settings agree
	// readPages is how many pages OCR read for it. Results are compared by this
	// number: a file indexed without OCR has no failed pages, but is not better.
	readPages int
}

// storedOCRReadPages estimates the number for records from before it was stored.
func storedOCRReadPages(prev RepoFileMeta, maxPages int) int {
	if prev.OCRReadPages > 0 || prev.ExtractionQuality != "liteparse_ocr" {
		return prev.OCRReadPages
	}
	if strings.Contains(prev.ExtractorVersion, "+ocr:all:") {
		return min(prev.PageCount, maxPages) // read every page, not only complex ones
	}
	return min(prev.ComplexPageCount, maxPages)
}

// decidePDFRead settles what an incomplete read does to the stored file. The
// returned record carries the retry fields to store: based on prev for pdfKeep
// and pdfDefer, otherwise to be copied with copyPDFRetry.
//
// A worse result does not replace a better one of the same content while the
// stored chunks are current; the file then counts as indexed. Without current
// vectors the new read is stored in any case; the scheduled retry then repairs
// its pages.
func decidePDFRead(prev RepoFileMeta, key, contentSHA string, stored pdfStored, read pdfRead, now time.Time) (pdfDecision, RepoFileMeta) {
	rec := prev
	rec.RetryKey, rec.RetryDeferred = key, false
	attempts := 0
	if prev.RetryKey == key {
		attempts = prev.RetryAttempts
	}
	switch {
	case read.outage:
		rec.RetryAttempts, rec.RetryAt = attempts, now.Add(pdfOutageWait).Unix()
	case !read.retryable:
		rec.RetryAttempts, rec.RetryAt = 0, pdfNoRetry
	case prev.RetryAt > 0 && pdfRetryWaiting(prev, key, now):
		// Read early for another reason (missing vectors): not an attempt.
	default:
		rec.RetryAttempts, rec.RetryAt = min(attempts+1, pdfReadAttempts), pdfNoRetry
		if rec.RetryAttempts < pdfReadAttempts {
			rec.RetryAt = now.Add(pdfRetryWaits[rec.RetryAttempts-1]).Unix()
		}
	}
	final := rec.RetryAt == pdfNoRetry
	sameContent := prev.SHA256 == contentSHA && prev.ChunkCount > 0
	// With merged pages, a retry with matching content and settings only adds
	// pages and is never worse than the stored read. Only a read with a
	// different extractor or settings can legitimately read fewer pages.
	worse := !stored.matches && read.readPages < stored.readPages

	switch {
	case read.noResult && final && !sameContent:
		return pdfGiveUp, rec
	case read.noResult && !(sameContent && stored.current):
		// Either an attempt is left, or this is the present content without
		// current vectors. Only a read can add those, so it is never given up.
		if final {
			rec.RetryAt = now.Add(pdfRetryWaits[len(pdfRetryWaits)-1]).Unix()
		}
		rec.RetryDeferred = true
		return pdfDefer, rec
	case sameContent && stored.current && (worse || read.noResult),
		sameContent && stored.matches && read.readPages <= stored.readPages:
		return pdfKeep, rec
	default:
		if sameContent && worse && final && read.retryable {
			// Better text is given up only because the vectors are missing, so it
			// must get another chance even if all attempts were used.
			rec.RetryAttempts, rec.RetryAt = 1, now.Add(pdfRetryWaits[0]).Unix()
		}
		rec.OCRFailedPages = read.failedPages
		return pdfStore, rec
	}
}

// mayHavePDFOCRPages reports whether prev could have per-page OCR text stored
// in ColSyncState so complete files skip extra reads and deletes.
func mayHavePDFOCRPages(prev RepoFileMeta) bool {
	return prev.OCRFailedPages > 0 || prev.RetryDeferred || prev.RetryAt > 0
}

// copyPDFRetry moves the retry fields of rec into a newly built record.
func copyPDFRetry(meta *RepoFileMeta, rec RepoFileMeta) {
	meta.OCRFailedPages = rec.OCRFailedPages
	meta.RetryKey, meta.RetryAttempts, meta.RetryAt, meta.RetryDeferred = rec.RetryKey, rec.RetryAttempts, rec.RetryAt, rec.RetryDeferred
}

// nextRetryAt returns the earliest scheduled retry (Unix seconds), or 0. A file
// that is still overdue after a sync at now could not be read for another reason.
// It counts as due later, so that it neither repeats the sync at once nor delays
// the other files.
func nextRetryAt(metas map[string]RepoFileMeta, now time.Time) int64 {
	var next int64
	for _, m := range metas {
		at := m.RetryAt
		if at > 0 && at <= now.Unix() {
			at = now.Add(pdfOutageWait).Unix()
		}
		if at > 0 && (next == 0 || at < next) {
			next = at
		}
	}
	return next
}

// NextPDFRetry reads the earliest scheduled retry of a store (Unix seconds, 0 =
// none). syncedAt is the time of the sync that just ended; if it is zero, overdue
// times are returned as they are.
func NextPDFRetry(st *store.Store, syncedAt time.Time) (int64, error) {
	metas, err := loadAllRepoFileMeta(st)
	if err != nil {
		return 0, err
	}
	return nextRetryAt(metas, syncedAt), nil
}

// IncompletePDFs reports the same as RepoSyncStats.IncompleteError for a store
// that is used without a sync.
func IncompletePDFs(st *store.Store) error {
	metas, err := loadAllRepoFileMeta(st)
	if err != nil {
		return err
	}
	var stats RepoSyncStats
	for _, m := range metas {
		if m.RetryDeferred {
			stats.FilesDeferred++
		}
	}
	return stats.IncompleteError()
}

// IncompleteError reports PDFs whose present content is not indexed, for callers
// whose result must be complete. It is nil if there are none.
func (s RepoSyncStats) IncompleteError() error {
	if s.FilesDeferred == 0 {
		return nil
	}
	return fmt.Errorf("%d PDF files could not be read and are not indexed with their present content; they are tried again later (see the log for the causes)", s.FilesDeferred)
}

func retryTimeText(at int64) string {
	if at <= 0 {
		return "only after a change"
	}
	return "after " + time.Unix(at, 0).UTC().Format(time.RFC3339)
}
