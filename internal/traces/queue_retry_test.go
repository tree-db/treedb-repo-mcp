package traces

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingStallCipher struct {
	failCount atomic.Int32 // < 0 means always stall
	calls     atomic.Int32
	stalled   chan struct{}
	once      sync.Once
}

func (c *countingStallCipher) Encrypt(ctx context.Context, _, plaintext []byte) ([]byte, error) {
	n := c.calls.Add(1)
	limit := c.failCount.Load()
	if limit < 0 || n <= limit {
		c.once.Do(func() {
			if c.stalled != nil {
				close(c.stalled)
			}
		})
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return append([]byte(nil), plaintext...), nil
}

func (c *countingStallCipher) Decrypt(_ context.Context, _, ciphertext []byte) ([]byte, error) {
	return append([]byte(nil), ciphertext...), nil
}

type immediateErrCipher struct {
	err   error
	calls atomic.Int32
}

func (c *immediateErrCipher) Encrypt(_ context.Context, _, plaintext []byte) ([]byte, error) {
	c.calls.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	return append([]byte(nil), plaintext...), nil
}

func (c *immediateErrCipher) Decrypt(_ context.Context, _, ciphertext []byte) ([]byte, error) {
	return append([]byte(nil), ciphertext...), nil
}

func waitForQueueDepthZero(t *testing.T, q *IngestQueue, timeout time.Duration) IngestQueueStats {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		st := q.Stats()
		if st.QueueDepth == 0 {
			// Stats loads outcome counters before QueueDepth; re-read once
			// zero depth is observed so final counters published before the
			// depth decrement are guaranteed visible.
			return q.Stats()
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for QueueDepth == 0; stats=%+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIngestQueue_RetriesTransientDeadlineExceeded(t *testing.T) {
	cipher := &countingStallCipher{stalled: make(chan struct{})}
	cipher.failCount.Store(2)

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	var logCalls atomic.Int32
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      16,
		BatchSize:     2,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  40 * time.Millisecond,
		MaxRetries:    3,
		RetryBackoff:  10 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logCalls.Add(1)
		},
	})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()

	now := time.Now().UTC().UnixNano()
	if _, _, err := q.Enqueue([]SpanRecord{
		{TraceID: "rt-1", SpanID: "s-1", StartNs: now, InputText: "first"},
		{TraceID: "rt-1", SpanID: "s-2", StartNs: now, InputText: "second"},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	st := waitForQueueDepthZero(t, q, 2*time.Second)
	if st.FlushedSpans != 2 || st.FailedSpans != 0 || st.RetriedSpans != 4 || st.QueueDepth != 0 {
		t.Fatalf("Stats = %+v, want Flushed=2 Failed=0 Retried=4 Depth=0", st)
	}
	if got := logCalls.Load(); got != 0 {
		t.Fatalf("Logf called %d times on recovered transient timeouts, want 0", got)
	}
	for _, sid := range []string{"s-1", "s-2"} {
		if got, ok, err := ts.GetSpan(context.Background(), "rt-1", sid); err != nil || !ok || got.InputText == "" {
			t.Fatalf("GetSpan(%s): ok=%v err=%v rec=%+v", sid, ok, err, got)
		}
	}
}

func TestIngestQueue_RetriesTransientWriteSemContention(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	var releaseOnce sync.Once
	releaseWrite := func() {
		releaseOnce.Do(ts.unlockWrite)
	}
	retryEntered := make(chan struct{})
	var retryOnce sync.Once

	var logCalls atomic.Int32
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      16,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  40 * time.Millisecond,
		MaxRetries:    3,
		RetryBackoff:  15 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logCalls.Add(1)
		},
	})
	q.retryBackoffTimer = func(time.Duration) (<-chan time.Time, func()) {
		releaseWrite()
		retryOnce.Do(func() {
			close(retryEntered)
		})
		ch := make(chan time.Time)
		close(ch)
		return ch, nil
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()
	// Release writeSem before q.Shutdown runs on any early failure exit.
	defer releaseWrite()

	now := time.Now().UTC().UnixNano()
	if _, _, err := q.Enqueue([]SpanRecord{
		{TraceID: "ws-1", SpanID: "s-1", StartNs: now, InputText: "survives writeSem contention"},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Keep writeSem held until the first attempt times out and enters retry backoff.
	select {
	case <-retryEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first attempt did not enter retry backoff while writeSem was held")
	}

	st := waitForQueueDepthZero(t, q, 2*time.Second)
	if st.FlushedSpans != 1 || st.FailedSpans != 0 || st.RetriedSpans < 1 || st.QueueDepth != 0 {
		t.Fatalf("Stats = %+v, want Flushed=1 Failed=0 Retried>=1 Depth=0", st)
	}
	if logCalls.Load() != 0 {
		t.Fatalf("expected 0 error logs after transient recovery, got %d", logCalls.Load())
	}
	if got, ok, err := ts.GetSpan(context.Background(), "ws-1", "s-1"); err != nil || !ok || got.InputText != "survives writeSem contention" {
		t.Fatalf("GetSpan: ok=%v err=%v input=%q", ok, err, got.InputText)
	}
}

func TestIngestQueue_PersistentDeadlineExceededExhaustsRetriesAndUnblocksNext(t *testing.T) {
	cipher := &countingStallCipher{stalled: make(chan struct{})}
	cipher.failCount.Store(-1) // stall forever until test switches it off for batch 2

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	var logMu sync.Mutex
	var logs []string
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      2,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  30 * time.Millisecond,
		MaxRetries:    2,
		RetryBackoff:  10 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, format)
			logMu.Unlock()
		},
	})
	enteredBackoff := make(chan struct{})
	releaseBackoff := make(chan time.Time)
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	unlockBackoff := func() {
		releaseOnce.Do(func() {
			close(releaseBackoff)
		})
	}
	q.retryBackoffTimer = func(delay time.Duration) (<-chan time.Time, func()) {
		first := false
		enteredOnce.Do(func() {
			first = true
			close(enteredBackoff)
		})
		if first {
			// Hold the first retry in backoff until after QueueDepth is checked.
			return releaseBackoff, nil
		}
		rt := time.NewTimer(delay)
		stop := func() {
			if !rt.Stop() {
				select {
				case <-rt.C:
				default:
				}
			}
		}
		return rt.C, stop
	}
	defer func() {
		unlockBackoff()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()

	now := time.Now().UTC().UnixNano()
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "pe-1", SpanID: "s-1", StartNs: now, InputText: "stalls"}}); err != nil {
		t.Fatalf("Enqueue #1: %v", err)
	}
	select {
	case <-enteredBackoff:
	case <-time.After(2 * time.Second):
		t.Fatal("first batch did not enter retry backoff")
	}

	// QueueDepth must remain bounded while batch 1 is held for retry.
	if st := q.Stats(); st.QueueDepth != 1 {
		t.Fatalf("QueueDepth while retrying = %d, want 1", st.QueueDepth)
	}
	unlockBackoff()

	st := waitForQueueDepthZero(t, q, 2*time.Second)
	if st.FailedSpans != 1 || st.RetriedSpans != 2 || st.FlushedSpans != 0 || st.QueueDepth != 0 {
		t.Fatalf("Stats after exhaustion = %+v, want Failed=1 Retried=2 Flushed=0 Depth=0", st)
	}
	if calls := cipher.calls.Load(); calls != 3 {
		t.Fatalf("Encrypt calls = %d, want 3 (1 initial + 2 retries)", calls)
	}
	logMu.Lock()
	logCount := len(logs)
	logMsg := ""
	if logCount > 0 {
		logMsg = logs[0]
	}
	logMu.Unlock()
	if logCount != 1 || !strings.Contains(logMsg, "after %d attempts") {
		t.Fatalf("logs = %v, want single final error log mentioning attempt count", logs)
	}

	// Allow batch 2 to succeed and confirm worker is unblocked.
	cipher.failCount.Store(0)
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "pe-2", SpanID: "s-2", StartNs: now, InputText: "ok"}}); err != nil {
		t.Fatalf("Enqueue #2: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok, err := ts.GetSpan(context.Background(), "pe-2", "s-2"); err == nil && ok && got.InputText == "ok" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("second batch never flushed after first batch exhausted retries; stats=%+v", q.Stats())
}

func TestIngestQueue_ShutdownAndAbortWakeFromRetryBackoff(t *testing.T) {
	for _, mode := range []string{"shutdown", "abort"} {
		t.Run(mode, func(t *testing.T) {
			cipher := &countingStallCipher{stalled: make(chan struct{})}
			cipher.failCount.Store(-1)

			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
				PayloadCipher: cipher,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			q := NewIngestQueue(ts, IngestQueueOptions{
				Capacity:      8,
				BatchSize:     1,
				FlushInterval: 10 * time.Millisecond,
				FlushTimeout:  500 * time.Millisecond,
				MaxRetries:    5,
				RetryBackoff:  500 * time.Millisecond,
			})

			now := time.Now().UTC().UnixNano()
			if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "cancel-1", SpanID: "s-1", StartNs: now, InputText: "x"}}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			select {
			case <-cipher.stalled:
			case <-time.After(2 * time.Second):
				t.Fatal("batch did not enter Encrypt")
			}

			// Wait until attempt 0 finishes its FlushTimeout OR abort while in flight.
			start := time.Now()
			if mode == "abort" {
				q.Abort()
				shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := q.Shutdown(shutCtx); err != nil {
					t.Fatalf("Shutdown after Abort: %v", err)
				}
			} else {
				shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := q.Shutdown(shutCtx); err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			}
			if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
				t.Fatalf("%s took %v; expected prompt exit without retry backoff", mode, elapsed)
			}
			st := q.Stats()
			if st.RetriedSpans != 0 || st.FailedSpans != 1 || st.QueueDepth != 0 {
				t.Fatalf("Stats after %s = %+v, want Retried=0 Failed=1 Depth=0", mode, st)
			}
		})
	}
}

func TestIngestQueue_AutoFlushTimeoutDoesNotRetryOrCountAcceptedAsFailed(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		AutoFlushBytes: 64,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockSync(context.Background()); err != nil {
		t.Fatalf("lockSync: %v", err)
	}
	defer ts.unlockSync()

	var logMu sync.Mutex
	var logs []string
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      8,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  50 * time.Millisecond,
		MaxRetries:    3,
		RetryBackoff:  10 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, format)
			logMu.Unlock()
		},
	})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()

	now := time.Now().UTC().UnixNano()
	payload := strings.Repeat("p", 128)
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "af-q-1", SpanID: "s-1", StartNs: now, InputText: payload}}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	st := waitForQueueDepthZero(t, q, 2*time.Second)
	if st.FlushedSpans != 1 || st.FailedSpans != 0 || st.RetriedSpans != 0 || st.QueueDepth != 0 {
		t.Fatalf("Stats = %+v, want Flushed=1 Failed=0 Retried=0 Depth=0", st)
	}
	logMu.Lock()
	logCount := len(logs)
	logMsg := ""
	if logCount > 0 {
		logMsg = logs[0]
	}
	logMu.Unlock()
	if logCount != 1 || !strings.Contains(logMsg, "post-insert error") {
		t.Fatalf("logs = %v, want single post-insert error log", logs)
	}
	if got, ok, err := ts.GetSpan(context.Background(), "af-q-1", "s-1"); err != nil || !ok || got.InputText != payload {
		t.Fatalf("GetSpan after autoflush timeout: ok=%v err=%v len=%d", ok, err, len(got.InputText))
	}
}

func TestIngestQueue_ShutdownWakesDuringRetryBackoffSleep(t *testing.T) {
	cipher := &immediateErrCipher{err: context.DeadlineExceeded}

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	enteredBackoff := make(chan time.Duration, 1)
	timerCh := make(chan time.Time)
	var enteredOnce sync.Once
	var closeTimerOnce sync.Once
	closeTimer := func() {
		closeTimerOnce.Do(func() {
			close(timerCh)
		})
	}
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      8,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  0, // keep effective backoff at maxIngestRetryBackoff
		MaxRetries:    3,
		RetryBackoff:  5 * time.Second,
	})
	q.retryBackoffTimer = func(delay time.Duration) (<-chan time.Time, func()) {
		enteredOnce.Do(func() {
			enteredBackoff <- delay
		})
		// Keep timerCh unreadable until after Shutdown returns so only the
		// shuttingDown select arm can wake the worker.
		return timerCh, nil
	}
	defer func() {
		// Unblock worker before final Shutdown wait if the test exits early.
		closeTimer()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()

	now := time.Now().UTC().UnixNano()
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "backoff-shut-1", SpanID: "s-1", StartNs: now, InputText: "x"}}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	var effectiveBackoff time.Duration
	select {
	case effectiveBackoff = <-enteredBackoff:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not enter retry backoff wait")
	}
	if effectiveBackoff != maxIngestRetryBackoff {
		t.Fatalf("effective backoff = %v, want %v", effectiveBackoff, maxIngestRetryBackoff)
	}

	// Graceful Shutdown (without Abort) must wake the worker via shuttingDown
	// even though timerCh never fires.
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := q.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown did not wake worker from retry backoff: %v", err)
	}
	closeTimer()
	st := q.Stats()
	if st.RetriedSpans != 0 || st.FailedSpans != 1 || st.FlushedSpans != 0 || st.QueueDepth != 0 {
		t.Fatalf("Stats after Shutdown in backoff = %+v, want Retried=0 Failed=1 Flushed=0 Depth=0", st)
	}
	if calls := cipher.calls.Load(); calls != 1 {
		t.Fatalf("Encrypt calls = %d, want 1 (no retry started)", calls)
	}
}

func TestIngestQueue_NegativeMaxRetriesDisablesRetry(t *testing.T) {
	cipher := &countingStallCipher{stalled: make(chan struct{})}
	cipher.failCount.Store(1)

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      8,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  30 * time.Millisecond,
		MaxRetries:    -1,
	})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()

	now := time.Now().UTC().UnixNano()
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "nr-1", SpanID: "s-1", StartNs: now, InputText: "x"}}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if q.Stats().FailedSpans == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := q.Stats()
	if st.FailedSpans != 1 || st.RetriedSpans != 0 || st.FlushedSpans != 0 || cipher.calls.Load() != 1 {
		t.Fatalf("Stats=%+v calls=%d, want Failed=1 Retried=0 Flushed=0 calls=1", st, cipher.calls.Load())
	}
}
