package ingest

import (
	"testing"
	"time"
)

func TestDecidePDFRead(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	in := func(d time.Duration) int64 { return now.Add(d).Unix() }
	const key, sha = "key", "sha"
	stored := func(attempts int, at int64) RepoFileMeta {
		return RepoFileMeta{SHA256: sha, ChunkCount: 3, OCRFailedPages: 1, RetryKey: key, RetryAttempts: attempts, RetryAt: at}
	}
	same := pdfStored{current: true, matches: true, readPages: 5}
	onlyContent := pdfStored{current: true, readPages: 5} // for example a new extractor version
	noVectors := pdfStored{readPages: 5}
	for _, tc := range []struct {
		name     string
		prev     RepoFileMeta
		stored   pdfStored
		read     pdfRead
		want     pdfDecision
		attempts int
		at       int64
		deferred bool
	}{
		{"new file, one page missing", RepoFileMeta{}, pdfStored{}, pdfRead{readPages: 5, failedPages: 1, retryable: true}, pdfStore, 1, in(10 * time.Minute), false},
		{"new file, page fails for good", RepoFileMeta{}, pdfStored{}, pdfRead{readPages: 5, failedPages: 1}, pdfStore, 0, 0, false},
		{"new file, no result", RepoFileMeta{}, pdfStored{}, pdfRead{noResult: true, retryable: true}, pdfDefer, 1, in(10 * time.Minute), true},
		{"new file, no result for good", RepoFileMeta{}, pdfStored{}, pdfRead{noResult: true}, pdfGiveUp, 0, 0, false},
		{"no result, last attempt", RepoFileMeta{RetryKey: key, RetryAttempts: 3, RetryAt: in(0)}, pdfStored{}, pdfRead{noResult: true, retryable: true}, pdfGiveUp, 4, 0, false},
		{"no result, last attempt, stored text of the same content", stored(3, in(0)), same, pdfRead{noResult: true, retryable: true}, pdfKeep, 4, 0, false},
		{"no result for good, stored text of the same content", stored(0, 0), onlyContent, pdfRead{noResult: true}, pdfKeep, 0, 0, false},
		{"no result, stored text of the same content", stored(1, in(0)), same, pdfRead{noResult: true, retryable: true}, pdfKeep, 2, in(time.Hour), false},
		{"no result, last attempt, vectors needed", stored(3, in(0)), noVectors, pdfRead{noResult: true, retryable: true}, pdfDefer, 4, in(6 * time.Hour), true},
		{"second attempt no better", stored(1, in(0)), same, pdfRead{readPages: 5, failedPages: 1, retryable: true}, pdfKeep, 2, in(time.Hour), false},
		{"third attempt no better", stored(2, in(0)), same, pdfRead{readPages: 5, failedPages: 1, retryable: true}, pdfKeep, 3, in(6 * time.Hour), false},
		{"fourth attempt no better", stored(3, in(0)), same, pdfRead{readPages: 5, failedPages: 1, retryable: true}, pdfKeep, 4, 0, false},
		{"better", stored(1, in(0)), same, pdfRead{readPages: 6, failedPages: 1, retryable: true}, pdfStore, 2, in(time.Hour), false},
		{"worse", stored(1, in(0)), same, pdfRead{readPages: 2, failedPages: 4, retryable: true}, pdfKeep, 2, in(time.Hour), false},
		{"worse, last attempt", stored(3, in(0)), same, pdfRead{readPages: 2, failedPages: 4, retryable: true}, pdfKeep, 4, 0, false},
		{"worse for good, new extractor", stored(0, 0), onlyContent, pdfRead{readPages: 2, failedPages: 4}, pdfKeep, 0, 0, false},
		{"equal, new extractor", stored(0, 0), onlyContent, pdfRead{readPages: 5, failedPages: 1}, pdfStore, 0, 0, false},
		{"indexed without OCR, now with", RepoFileMeta{SHA256: sha, ChunkCount: 3}, pdfStored{current: true}, pdfRead{readPages: 50, failedPages: 1}, pdfStore, 0, 0, false},
		{"other content, worse", RepoFileMeta{SHA256: "old", ChunkCount: 3}, same, pdfRead{readPages: 1, failedPages: 4, retryable: true}, pdfStore, 1, in(10 * time.Minute), false},
		{"outage is no attempt", stored(2, in(0)), same, pdfRead{failedPages: 6, retryable: true, outage: true}, pdfKeep, 2, in(time.Hour), false},
		{"outage, no better", stored(2, in(0)), same, pdfRead{readPages: 5, failedPages: 1, retryable: true, outage: true}, pdfKeep, 2, in(time.Hour), false},
		{"read early for vectors", stored(1, in(5*time.Minute)), noVectors, pdfRead{readPages: 5, failedPages: 1, retryable: true}, pdfStore, 1, in(5 * time.Minute), false},
		{"worse, but vectors are needed", stored(1, in(5*time.Minute)), noVectors, pdfRead{readPages: 2, failedPages: 4, retryable: true}, pdfStore, 1, in(5 * time.Minute), false},
		{"worse, vectors needed, no attempt left", stored(4, 0), noVectors, pdfRead{readPages: 2, failedPages: 4, retryable: true}, pdfStore, 1, in(10 * time.Minute), false},
		{"other key starts over", RepoFileMeta{SHA256: "old", ChunkCount: 3, RetryKey: "other", RetryAttempts: 4}, pdfStored{}, pdfRead{readPages: 1, failedPages: 1, retryable: true}, pdfStore, 1, in(10 * time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, rec := decidePDFRead(tc.prev, key, sha, tc.stored, tc.read, now)
			if got != tc.want || rec.RetryAttempts != tc.attempts || rec.RetryAt != tc.at || rec.RetryDeferred != tc.deferred || rec.RetryKey != key {
				t.Fatalf("decision %d, attempts %d, at %d, deferred %v, key %q; want %d, %d, %d, %v", got, rec.RetryAttempts, rec.RetryAt-now.Unix(), rec.RetryDeferred, rec.RetryKey, tc.want, tc.attempts, tc.at-now.Unix(), tc.deferred)
			}
			if want := tc.prev.OCRFailedPages; got == pdfStore {
				if rec.OCRFailedPages != tc.read.failedPages {
					t.Fatalf("stored %d failed pages, want %d", rec.OCRFailedPages, tc.read.failedPages)
				}
			} else if rec.OCRFailedPages != want || rec.SHA256 != tc.prev.SHA256 || rec.ChunkCount != tc.prev.ChunkCount {
				t.Fatalf("the stored text is described wrongly: %+v", rec)
			}
		})
	}

	old := RepoFileMeta{ExtractionQuality: "liteparse_ocr", ComplexPageCount: 300}
	if n := storedOCRReadPages(old, 200); n != 200 {
		t.Errorf("record from before the field: %d pages, want the limit", n)
	}
	all := RepoFileMeta{ExtractionQuality: "liteparse_ocr", ExtractorVersion: "liteparse-v2+ocr:all:s1", PageCount: 50}
	if n := storedOCRReadPages(all, 200); n != 50 {
		t.Errorf("older record with OCR of all pages: %d pages, want 50", n)
	}
	if n := storedOCRReadPages(RepoFileMeta{ExtractionQuality: "liteparse", ComplexPageCount: 300}, 200); n != 0 {
		t.Errorf("record without OCR: %d pages, want 0", n)
	}
}
