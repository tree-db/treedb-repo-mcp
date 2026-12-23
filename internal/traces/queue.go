package traces

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultIngestQueueCapacity is the default bounded span queue capacity.
	DefaultIngestQueueCapacity = 4096
	// DefaultIngestBatchSize is the default max spans flushed per TraceStore.WriteSpans call.
	DefaultIngestBatchSize = 256
	// DefaultIngestFlushInterval is the default max time buffered spans wait before flushing.
	DefaultIngestFlushInterval = 250 * time.Millisecond
	// DefaultIngestMaxRetries is the default number of retries after an initial
	// flush failure caused by transient context.DeadlineExceeded.
	DefaultIngestMaxRetries = 3
	// DefaultIngestRetryBackoff is the default initial exponential backoff delay
	// before retrying a timed-out flush batch.
	DefaultIngestRetryBackoff = 100 * time.Millisecond

	maxIngestRetryBackoff = 1 * time.Second
)

var (
	// ErrQueueFull is returned by IngestQueue.Enqueue when the bounded queue is
	// saturated and DropOnFull is false.
	ErrQueueFull = errors.New("traces: ingest queue full")
	// ErrQueueClosed is returned by IngestQueue.Enqueue after Shutdown has started.
	ErrQueueClosed = errors.New("traces: ingest queue closed")
)

// IngestQueueOptions configures the bounded async TraceStore write queue.
type IngestQueueOptions struct {
	Capacity          int
	BatchSize         int
	FlushInterval     time.Duration
	FlushTimeout      time.Duration // optional per-flush WriteSpans deadline (0 = none)
	MaxRetries        int           // retries on transient context.DeadlineExceeded (0 = DefaultIngestMaxRetries; < 0 disables)
	RetryBackoff      time.Duration // initial exponential backoff before retry (0 = DefaultIngestRetryBackoff)
	DropOnFull        bool
	IsolateSpanErrors bool // reject individual failing spans (encrypt/marshal) while inserting valid siblings
	Logf              func(format string, args ...any)
}

func (o IngestQueueOptions) withDefaults() IngestQueueOptions {
	if o.Capacity <= 0 {
		o.Capacity = DefaultIngestQueueCapacity
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultIngestBatchSize
	}
	if o.BatchSize > o.Capacity {
		o.BatchSize = o.Capacity
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = DefaultIngestFlushInterval
	}
	if o.MaxRetries == 0 {
		o.MaxRetries = DefaultIngestMaxRetries
	}
	if o.RetryBackoff <= 0 {
		o.RetryBackoff = DefaultIngestRetryBackoff
	}
	return o
}

// IngestQueueStats is a point-in-time snapshot of IngestQueue counters.
type IngestQueueStats struct {
	EnqueuedSpans       int64 `json:"enqueued_spans"`
	FlushedSpans        int64 `json:"flushed_spans"`
	DroppedSpans        int64 `json:"dropped_spans"`
	FailedSpans         int64 `json:"failed_spans"`
	RetriedSpans        int64 `json:"retried_spans,omitempty"`
	ClosedRejectedSpans int64 `json:"closed_rejected_spans,omitempty"`
	QueueDepth          int64 `json:"queue_depth"`
	Capacity            int   `json:"capacity"`
}

// IngestQueue buffers incoming SpanRecords in a strictly bounded channel and
// flushes them to TraceStore in batches (by size or timer).
type IngestQueue struct {
	store *TraceStore
	opts  IngestQueueOptions

	mu           sync.RWMutex
	closed       bool
	ch           chan SpanRecord
	shuttingDown chan struct{}
	done         chan struct{}

	workerCtx    context.Context
	cancelWorker context.CancelFunc

	// retryBackoffTimer is an optional test hook (must be set before Enqueue)
	// invoked after closed-state checks to obtain the backoff timer channel and
	// optional stop function. When nil, time.NewTimer(delay) is used.
	retryBackoffTimer func(delay time.Duration) (<-chan time.Time, func())

	enqueued atomic.Int64
	flushed  atomic.Int64
	dropped  atomic.Int64
	failed   atomic.Int64
	retried  atomic.Int64
	depth    atomic.Int64
}

// NewIngestQueue starts a bounded async batching writer goroutine for store.
func NewIngestQueue(store *TraceStore, opts IngestQueueOptions) *IngestQueue {
	opts = opts.withDefaults()
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	q := &IngestQueue{
		store:        store,
		opts:         opts,
		ch:           make(chan SpanRecord, opts.Capacity),
		shuttingDown: make(chan struct{}),
		done:         make(chan struct{}),
		workerCtx:    workerCtx,
		cancelWorker: cancelWorker,
	}
	go q.run()
	return q
}

// IsClosed reports whether Shutdown has been initiated.
func (q *IngestQueue) IsClosed() bool {
	if q == nil {
		return true
	}
	q.mu.RLock()
	c := q.closed
	q.mu.RUnlock()
	return c
}

// Stats returns a snapshot of atomic queue counters.
func (q *IngestQueue) Stats() IngestQueueStats {
	if q == nil {
		return IngestQueueStats{}
	}
	return IngestQueueStats{
		EnqueuedSpans: q.enqueued.Load(),
		FlushedSpans:  q.flushed.Load(),
		DroppedSpans:  q.dropped.Load(),
		FailedSpans:   q.failed.Load(),
		RetriedSpans:  q.retried.Load(),
		QueueDepth:    q.depth.Load(),
		Capacity:      q.opts.Capacity,
	}
}

// Enqueue attempts to buffer spans into the bounded queue without blocking.
// In default mode (DropOnFull=false), if the queue lacks capacity for the batch,
// it increments dropped_spans and returns ErrQueueFull so callers can respond
// with HTTP 429 Too Many Requests. In DropOnFull=true mode, it enqueues what
// fits, counts dropped spans, and returns nil.
func (q *IngestQueue) Enqueue(spans []SpanRecord) (enqueued int, dropped int, err error) {
	if q == nil {
		return 0, len(spans), ErrQueueClosed
	}
	if len(spans) == 0 {
		return 0, 0, nil
	}

	// Serialize producers across the capacity check and non-blocking send loop
	// so default-mode (DropOnFull=false) batch acceptance is strictly all-or-nothing.
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, len(spans), ErrQueueClosed
	}

	// Enforce Capacity against total pending depth (channel buffer + spans
	// already drained into the worker's uncommitted batch) so QueueDepth and
	// resident memory never exceed Capacity even when BatchSize == Capacity.
	avail := int(int64(q.opts.Capacity) - q.depth.Load())
	if avail < 0 {
		avail = 0
	}
	if !q.opts.DropOnFull {
		if avail < len(spans) {
			q.dropped.Add(int64(len(spans)))
			return 0, len(spans), ErrQueueFull
		}
	}

	limit := len(spans)
	if limit > avail {
		limit = avail
	}
	for i := 0; i < limit; i++ {
		select {
		case q.ch <- spans[i]:
			q.enqueued.Add(1)
			q.depth.Add(1)
			enqueued++
		default:
			if !q.opts.DropOnFull {
				rem := len(spans) - i
				q.dropped.Add(int64(rem))
				return enqueued, rem, ErrQueueFull
			}
			rem := len(spans) - i
			q.dropped.Add(int64(rem))
			dropped += rem
			return enqueued, dropped, nil
		}
	}
	if limit < len(spans) {
		rem := len(spans) - limit
		q.dropped.Add(int64(rem))
		dropped += rem
	}
	return enqueued, dropped, nil
}

// Abort cancels the background worker context so any in-flight WriteSpans
// blocked on a context-aware lock or cipher exits promptly. Unlike Shutdown,
// which stops accepting new writes and waits up to ctx without aborting the
// worker, Abort is intended for final teardown after a drain timeout.
func (q *IngestQueue) Abort() {
	if q == nil {
		return
	}
	q.cancelWorker()
}

// Shutdown stops accepting new writes, flushes all buffered spans to TraceStore,
// and waits for the background worker goroutine to exit (or ctx cancellation).
// A caller timeout stops waiting without aborting the worker so a subsequent
// teardown call can still finish draining already-acknowledged spans.
// Shutdown is safe to call multiple times.
func (q *IngestQueue) Shutdown(ctx context.Context) error {
	if q == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.shuttingDown)
		close(q.ch)
	}
	q.mu.Unlock()

	select {
	case <-q.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type spanBatchKey struct {
	traceID string
	spanID  string
}

func dedupeBatchInPlace(batch []SpanRecord, seen map[spanBatchKey]int) []SpanRecord {
	if len(batch) <= 1 {
		return batch
	}
	clear(seen)
	out := batch[:0]
	for i := range batch {
		k := spanBatchKey{traceID: batch[i].TraceID, spanID: batch[i].SpanID}
		if idx, dup := seen[k]; dup {
			out[idx] = batch[i]
			continue
		}
		seen[k] = len(out)
		out = append(out, batch[i])
	}
	return out
}

func (q *IngestQueue) retryBackoff(attempt int) time.Duration {
	delay := q.opts.RetryBackoff
	if delay <= 0 {
		delay = DefaultIngestRetryBackoff
	}
	for i := 0; i < attempt && delay < maxIngestRetryBackoff; i++ {
		if delay > maxIngestRetryBackoff/2 {
			delay = maxIngestRetryBackoff
			break
		}
		delay *= 2
	}
	if delay > maxIngestRetryBackoff {
		delay = maxIngestRetryBackoff
	}
	if q.opts.FlushTimeout > 0 && delay > q.opts.FlushTimeout {
		delay = q.opts.FlushTimeout
	}
	return delay
}

func (q *IngestQueue) waitRetryBackoff(delay time.Duration) bool {
	if q.workerCtx.Err() != nil || q.IsClosed() {
		return false
	}
	if delay <= 0 {
		return true
	}
	var (
		timerCh <-chan time.Time
		stop    func()
	)
	if q.retryBackoffTimer != nil {
		timerCh, stop = q.retryBackoffTimer(delay)
	} else {
		rt := time.NewTimer(delay)
		timerCh = rt.C
		stop = func() {
			if !rt.Stop() {
				select {
				case <-rt.C:
				default:
				}
			}
		}
	}
	if stop != nil {
		defer stop()
	}
	select {
	case <-timerCh:
		return q.workerCtx.Err() == nil && !q.IsClosed()
	case <-q.workerCtx.Done():
		return false
	case <-q.shuttingDown:
		return false
	}
}

func (q *IngestQueue) run() {
	defer close(q.done)
	defer q.cancelWorker()

	batch := make([]SpanRecord, 0, q.opts.BatchSize)
	seen := make(map[spanBatchKey]int, q.opts.BatchSize)
	timer := time.NewTimer(q.opts.FlushInterval)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timerRunning := false

	stopTimer := func() {
		if timerRunning {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerRunning = false
		}
	}

	flush := func() {
		if len(batch) == 0 {
			return
		}
		rawLen := len(batch)
		deduped := dedupeBatchInPlace(batch, seen)
		if q.store != nil {
			maxRetries := q.opts.MaxRetries
			if maxRetries < 0 {
				maxRetries = 0
			}
			var (
				res      WriteResult
				err      error
				attempts int
			)
			for attempt := 0; ; attempt++ {
				attempts = attempt + 1
				flushCtx := q.workerCtx
				var cancelFlush context.CancelFunc
				if q.opts.FlushTimeout > 0 {
					flushCtx, cancelFlush = context.WithTimeout(q.workerCtx, q.opts.FlushTimeout)
				}
				res, err = q.store.writeSpans(flushCtx, deduped, q.opts.IsolateSpanErrors)
				if cancelFlush != nil {
					cancelFlush()
				}
				if err == nil || attempt >= maxRetries || !isRetriableQueueFlushErr(err) || res.Accepted > 0 || q.workerCtx.Err() != nil || q.IsClosed() {
					break
				}
				if !q.waitRetryBackoff(q.retryBackoff(attempt)) {
					break
				}
				q.retried.Add(int64(len(deduped)))
			}
			if err != nil {
				if failedCount := len(deduped) - res.Accepted; failedCount > 0 {
					q.failed.Add(int64(failedCount))
				}
				if q.opts.Logf != nil {
					if res.Accepted > 0 {
						q.opts.Logf("[traces/queue] WriteSpans batch (%d) post-insert error (accepted=%d): %v", len(deduped), res.Accepted, err)
					} else if attempts > 1 {
						q.opts.Logf("[traces/queue] WriteSpans batch (%d) error after %d attempts: %v", len(deduped), attempts, err)
					} else {
						q.opts.Logf("[traces/queue] WriteSpans batch (%d) error: %v", len(deduped), err)
					}
				}
			} else if res.Rejected > 0 {
				q.failed.Add(int64(res.Rejected))
			}
			if res.Accepted > 0 {
				q.flushed.Add(int64(res.Accepted))
			}
		}
		q.depth.Add(-int64(rawLen))
		// Clear references to help GC reclaim string payloads
		clear(batch[:rawLen])
		batch = batch[:0]
		stopTimer()
	}

	for {
		if len(batch) == 0 {
			sp, ok := <-q.ch
			if !ok {
				return
			}
			batch = append(batch, sp)
			if len(batch) >= q.opts.BatchSize {
				flush()
				continue
			}
			timer.Reset(q.opts.FlushInterval)
			timerRunning = true
			continue
		}

		select {
		case sp, ok := <-q.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, sp)
			if len(batch) >= q.opts.BatchSize {
				flush()
			}
		case <-timer.C:
			timerRunning = false
			flush()
		}
	}
}
