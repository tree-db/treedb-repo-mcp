package extract

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// ocrOutageAfter is how many backend errors in a row end OCR for a sync run.
	ocrOutageAfter = 2
	// ocrDocumentFailuresInRow is how many costly failures in a row end OCR for
	// one document. A document full of pages that time out must not take hours,
	// and must not affect other documents.
	ocrDocumentFailuresInRow = 3
	// ocrQuickFailure is the time below which a failure is not costly, unless it
	// was a timeout or took the backend down.
	ocrQuickFailure = 10 * time.Second
	// ocrQuickFailuresTotal is how long quick failures in a row may take in all,
	// for a backend that answers every page with an error.
	ocrQuickFailuresTotal = time.Minute
)

// ocrOutageLimit stops asking a backend that is down. Without it every remaining
// page of every document would wait for its own failure.
type ocrOutageLimit struct {
	PageOCR

	// alone is held for reading by every page and for writing by a page that is
	// asked again after the backend stopped answering.
	alone sync.RWMutex

	mu    sync.Mutex
	inRow int
	cause error // set once the backend counts as down
}

// LimitOCROutage wraps ocr for one sync run. After repeated ErrOCRUnavailable in
// a row, every further page fails at once with ErrOCRUnavailable. Any answer
// from the backend, also a failed page, resets the count.
//
// One page that crashes the backend looks like an outage and takes the pages
// beside it down, also those of other documents. If the backend can be checked,
// a page that got no answer therefore waits until it is the only one, and is
// asked once more if the backend works. Only the page at fault then fails.
func LimitOCROutage(ocr PageOCR) PageOCR {
	if ocr == nil {
		return nil
	}
	if _, ok := ocr.(*ocrOutageLimit); ok {
		return ocr
	}
	return &ocrOutageLimit{PageOCR: ocr}
}

func (l *ocrOutageLimit) managesOwnTimeout() bool {
	st, ok := l.PageOCR.(selfTimedPageOCR)
	return ok && st.managesOwnTimeout()
}

func (l *ocrOutageLimit) OCRPage(ctx context.Context, imagePath string, pageNum int) (string, error) {
	if err := l.closed(pageNum); err != nil {
		return "", err
	}
	text, err := l.askBesideOthers(ctx, imagePath, pageNum)
	if errors.Is(err, ErrOCRUnavailable) {
		if b, ok := l.PageOCR.(checkedPageOCR); ok {
			text, err = l.askAlone(ctx, b, imagePath, pageNum, err)
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case errors.Is(err, ErrOCRUnavailable):
		if l.inRow++; l.inRow >= ocrOutageAfter && l.cause == nil {
			l.cause = err
		}
	case err != nil && ctx.Err() != nil:
		// Stopped or timed out: says nothing about the backend.
	default:
		l.inRow = 0
	}
	return text, err
}

// closed returns the error for a page that is no longer asked for, or nil.
func (l *ocrOutageLimit) closed(pageNum int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cause == nil {
		return nil
	}
	return fmt.Errorf("%w: page %d: %w: not asked again in this run after: %v", ErrOCRTransient, pageNum, ErrOCRUnavailable, l.cause)
}

func (l *ocrOutageLimit) askBesideOthers(ctx context.Context, imagePath string, pageNum int) (string, error) {
	l.alone.RLock()
	defer l.alone.RUnlock()
	return l.PageOCR.OCRPage(ctx, imagePath, pageNum)
}

func (l *ocrOutageLimit) askAlone(ctx context.Context, b checkedPageOCR, imagePath string, pageNum int, cause error) (string, error) {
	l.alone.Lock()
	defer l.alone.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := l.closed(pageNum); err != nil {
		return "", err
	}
	if err := b.CheckBackend(ctx, cause); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", cause
	}
	text, err := l.PageOCR.OCRPage(ctx, imagePath, pageNum)
	if errors.Is(err, ErrOCRUnavailable) {
		err = fmt.Errorf("%w: page %d: %w: %v", ErrOCRTransient, pageNum, errOCRCrash, err)
	}
	return text, err
}

// ocrDocumentLimit watches the failures in a row within one document.
type ocrDocumentLimit struct {
	mu     sync.Mutex
	inRow  int           // costly ones
	quick  time.Duration // time spent on the others
	last   error
	closed bool
}

// skip returns the error for a page that is no longer asked for, or nil.
func (l *ocrDocumentLimit) skip(pageNum int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		return nil
	}
	return fmt.Errorf("%w: page %d: not asked after too many failures in a row: %w", ErrOCRTransient, pageNum, l.last)
}

// note takes the result of one page and how long it took.
func (l *ocrDocumentLimit) note(err error, took time.Duration) {
	costly := took >= ocrQuickFailure || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOCRUnavailable) || errors.Is(err, errOCRCrash)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return // a page that was still running does not reopen it
	}
	if err == nil || errors.Is(err, ErrOCRPageFailed) {
		l.inRow, l.quick = 0, 0
		return
	}
	if costly {
		l.inRow++
	} else {
		l.quick += took
	}
	l.last = err
	l.closed = l.inRow >= ocrDocumentFailuresInRow || l.quick >= ocrQuickFailuresTotal
}
