package extract

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

const (
	// ocrOutageAfter is how many backend errors in a row end OCR for a sync run.
	ocrOutageAfter = 2
	// ocrDocumentFailuresInRow is how many failures in a row, final ones not
	// counted, end OCR for one document. A document full of pages that time out
	// must not take hours, and must not affect other documents.
	ocrDocumentFailuresInRow = 3
	// ocrDocumentLostRounds is how many rounds of parallel pages in a row may
	// lose their connection before OCR ends for the document.
	ocrDocumentLostRounds = 2
)

// ocrOutageLimit stops asking a backend that is down. Without it every remaining
// page of every document would wait for its own failure.
type ocrOutageLimit struct {
	PageOCR

	mu    sync.Mutex
	inRow int
	cause error // set once the backend counts as down
}

// LimitOCROutage wraps ocr for one sync run. After repeated ErrOCRUnavailable in
// a row, every further page fails at once with ErrOCRUnavailable. Any answer
// from the backend, also a failed page, resets the count. A backend that can be
// checked counts as unavailable only if the check fails too: otherwise a page
// that crashes it would look like an outage.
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
	l.mu.Lock()
	cause := l.cause
	l.mu.Unlock()
	if cause != nil {
		return "", fmt.Errorf("%w: page %d: %w: not asked again in this run after: %v", ErrOCRTransient, pageNum, ErrOCRUnavailable, cause)
	}

	text, err := l.PageOCR.OCRPage(ctx, imagePath, pageNum)
	if errors.Is(err, ErrOCRUnavailable) {
		if b, ok := l.PageOCR.(checkedPageOCR); ok {
			if checkErr := b.CheckBackend(ctx); checkErr == nil {
				err = fmt.Errorf("%w: page %d: %w: %v", ErrOCRTransient, pageNum, errOCRConnectionLost, err)
			} else if ctx.Err() != nil {
				return "", ctx.Err()
			}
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

// ocrDocumentLimit counts failures in a row within one document.
type ocrDocumentLimit struct {
	workers int // pages that can lose their connection to one crash

	mu     sync.Mutex
	inRow  int
	lost   int // connections lost in a row
	closed bool
	last   error
}

// skip returns the error for a page that is no longer asked for, or nil.
func (l *ocrDocumentLimit) skip(pageNum int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		return nil
	}
	return fmt.Errorf("%w: page %d: not asked after %d failures in a row: %w", ErrOCRTransient, pageNum, l.inRow+l.lost, l.last)
}

func (l *ocrDocumentLimit) note(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.closed:
		// A page that was still running does not reopen it.
	case err == nil || errors.Is(err, ErrOCRPageFailed):
		l.inRow, l.lost = 0, 0
	case errors.Is(err, errOCRConnectionLost):
		l.lost++
		l.last = err
		l.closed = l.lost >= ocrDocumentLostRounds*l.workers
	default:
		l.inRow++
		l.last = err
		l.closed = l.inRow >= ocrDocumentFailuresInRow
	}
}
