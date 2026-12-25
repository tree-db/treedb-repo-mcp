package traces

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
)

func TestTraceStore_LockWriteTimeoutReportsHolderAndPhase(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockWriteOp(context.Background(), "Prune(strip)"); err != nil {
		t.Fatalf("lockWriteOp: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	res, err := ts.WriteSpans(ctx, []SpanRecord{{
		TraceID:   "diag-tr",
		SpanID:    "diag-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "blocked",
	}})
	ts.unlockWrite()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want errors.Is context.DeadlineExceeded", err)
	}
	if res.Accepted != 0 {
		t.Fatalf("Accepted = %d, want 0", res.Accepted)
	}
	msg := err.Error()
	for _, want := range []string{"lock_write", `held_by="Prune(strip)"`, "held_for="} {
		if !strings.Contains(msg, want) {
			t.Fatalf("err = %q, want substring %q", msg, want)
		}
	}

	// Verify holder is cleared after unlockWrite and normal writes succeed.
	if got := ts.writeHolder.Load(); got != nil {
		t.Fatalf("writeHolder after unlockWrite = %+v, want nil", got)
	}
	res2, err := ts.WriteSpans(context.Background(), []SpanRecord{{
		TraceID:   "diag-tr",
		SpanID:    "diag-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "ok",
	}})
	if err != nil || res2.Accepted != 1 {
		t.Fatalf("post-release WriteSpans = (%+v, %v), want Accepted=1 err=nil", res2, err)
	}
}

func TestTraceStore_EncryptedBM25Sets64MiBFlushThreshold(t *testing.T) {
	cipher := &countingStallCipher{}
	tdbOpts := buildTraceStoreTreeDBOptions(treedb.ProfileNoWALFast, filepath.Join(t.TempDir(), "db"), TraceStoreOptions{
		EnableBM25:    true,
		PayloadCipher: cipher,
	})
	if tdbOpts.FlushThreshold != 64<<20 {
		t.Fatalf("FlushThreshold = %d, want %d", tdbOpts.FlushThreshold, 64<<20)
	}
}

func TestTraceStore_EnqueueAsyncDefaults(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if _, _, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "def-tr",
		SpanID:    "def-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "ok",
	}}); err != nil {
		t.Fatalf("EnqueueAsync: %v", err)
	}
	ts.asyncQueueMu.Lock()
	q := ts.asyncQueue
	ts.asyncQueueMu.Unlock()
	if q == nil {
		t.Fatal("expected lazy asyncQueue to be created")
	}
	if q.opts.FlushTimeout != 2*time.Second {
		t.Fatalf("FlushTimeout = %v, want %v", q.opts.FlushTimeout, 2*time.Second)
	}
	if q.opts.MaxRetries != 20 {
		t.Fatalf("MaxRetries = %d, want 20", q.opts.MaxRetries)
	}
	if q.opts.FlushTimeout >= 5*time.Second {
		t.Fatalf("FlushTimeout %v must be < default asyncShutdownTimeout (5s)", q.opts.FlushTimeout)
	}
}

func TestTraceStore_CloseDrainsHealthyBatchAfterStalledBatchTimeout(t *testing.T) {
	cipher := &countingStallCipher{stalled: make(chan struct{})}
	cipher.failCount.Store(1)
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}

	now := time.Now().UTC().UnixNano()
	if enq, drop, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "drain-stall-1",
		SpanID:    "s-1",
		StartNs:   now,
		InputText: "stalls in encrypt",
	}}); err != nil || enq != 1 || drop != 0 {
		_ = ts.Close()
		t.Fatalf("EnqueueAsync #1 = (%d, %d, %v), want (1, 0, nil)", enq, drop, err)
	}
	select {
	case <-cipher.stalled:
	case <-time.After(2 * time.Second):
		_ = ts.Close()
		t.Fatal("first batch did not enter Encrypt")
	}
	if enq, drop, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "drain-ok-2",
		SpanID:    "s-2",
		StartNs:   now,
		InputText: "persisted during close",
	}}); err != nil || enq != 1 || drop != 0 {
		_ = ts.Close()
		t.Fatalf("EnqueueAsync #2 = (%d, %d, %v), want (1, 0, nil)", enq, drop, err)
	}

	closeErr := ts.Close()
	if closeErr == nil || !strings.Contains(closeErr.Error(), "failed 1 span(s) during drain") {
		t.Fatalf("Close err = %v, want drain failure for 1 stalled span", closeErr)
	}
	st := ts.AsyncQueueStats()
	if st.FailedSpans != 1 || st.FlushedSpans != 1 {
		t.Fatalf("AsyncQueueStats = %+v, want FailedSpans=1 FlushedSpans=1", st)
	}

	ts2, err := OpenTraceStore(dir, TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("reopen OpenTraceStore: %v", err)
	}
	defer ts2.Close()
	if got, ok, err := ts2.GetSpan(context.Background(), "drain-ok-2", "s-2"); err != nil || !ok || got.InputText != "persisted during close" {
		t.Fatalf("reopened GetSpan = (ok=%v, err=%v, input=%q), want persisted healthy batch", ok, err, got.InputText)
	}
}

func TestTraceStore_WriteSpansEncryptTimeoutReportsPhase(t *testing.T) {
	cipher := &countingStallCipher{stalled: make(chan struct{})}
	cipher.failCount.Store(-1)
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = ts.WriteSpans(ctx, []SpanRecord{{
		TraceID:   "enc-tr",
		SpanID:    "enc-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "secret",
	}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want errors.Is context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "encrypt_payloads") {
		t.Fatalf("err = %q, want encrypt_payloads phase", err.Error())
	}
}
