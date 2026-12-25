package traces

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

func TestTraceStore_PruneStripsEvenWhenPreExistingRecordMarkedStripped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC()
	rec := SpanRecord{
		TraceID:         "t-corrupt-flag",
		SpanID:          "s-1",
		StartNs:         now.Add(-20 * 24 * time.Hour).UnixNano(),
		PayloadStripped: true,
		InputText:       "must be stripped despite flag",
		ErrorMessage:    "verbose error",
	}
	raw, err := marshalSpanForStorage(&rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := doccodec.InsertBatchJSON(ts.spansCollection(), [][]byte{SpanKey(rec.TraceID, rec.SpanID)}, [][]byte{raw}); err != nil {
		t.Fatalf("InsertBatchJSON: %v", err)
	}

	pr, err := ts.Prune(context.Background(), now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pr.StrippedPayloads != 1 {
		t.Fatalf("StrippedPayloads = %d, want 1", pr.StrippedPayloads)
	}
	got, ok, err := ts.GetSpan(context.Background(), rec.TraceID, rec.SpanID)
	if err != nil || !ok {
		t.Fatalf("GetSpan: ok=%v err=%v", ok, err)
	}
	if got.InputText != "" || got.ErrorMessage != "" || !got.PayloadStripped {
		t.Fatalf("expected payload stripped, got %+v", got)
	}
}

func TestTraceStore_PruneRetriesFailedDurabilitySync(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	_, err = ts.WriteSpans(ctx, []SpanRecord{{
		TraceID:   "t-retry-sync",
		SpanID:    "s-old",
		StartNs:   now.Add(-100 * 24 * time.Hour).UnixNano(),
		InputText: "to be deleted",
	}})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	injectedErr := errors.New("injected sync failure")
	var failNext atomic.Bool
	failNext.Store(true)
	var syncCalls atomic.Int32
	ts.syncDurableHook = func() error {
		syncCalls.Add(1)
		if failNext.Load() {
			return injectedErr
		}
		return nil
	}

	// First Prune deletes the expired span, then fails durability sync.
	pr1, err := ts.Prune(ctx, now)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("first Prune err = %v, want injected sync error", err)
	}
	if pr1.DeletedSpans != 1 {
		t.Fatalf("first Prune DeletedSpans = %d, want 1", pr1.DeletedSpans)
	}
	if syncCalls.Load() != 1 {
		t.Fatalf("syncCalls after first Prune = %d, want 1", syncCalls.Load())
	}

	// Second Prune finds 0 rows to mutate, but must still retry syncDurable.
	failNext.Store(false)
	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("second Prune err = %v, want nil", err)
	}
	if pr2.DeletedSpans != 0 || pr2.StrippedPayloads != 0 {
		t.Fatalf("second Prune mutated rows unexpectedly: %+v", pr2)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("syncCalls after second Prune = %d, want 2 (retry)", syncCalls.Load())
	}

	// Third Prune has no pending sync and 0 mutations: should NOT call syncDurable again.
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatalf("third Prune err = %v", err)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("syncCalls after third Prune = %d, want 2 (no-op)", syncCalls.Load())
	}
}

func TestTraceStore_SettleRetiringLeafGenerationsNoDebtQuiet(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	var storage backenddb.CompactStorageStats
	recheck, err := ts.settleRetiringLeafGenerations(context.Background(), &storage)
	if err != nil || recheck {
		t.Fatalf("no-debt settleRetiringLeafGenerations = (%v, %v), want (false, nil)", recheck, err)
	}
}

func TestTraceStore_PruneMultiBatchStripsAllAndReleasesSnapshots(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	const totalSpans = 600 // > 2 x updChunk (256) to exercise multi-batch reader scoping
	batch := make([]SpanRecord, totalSpans)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID:    fmt.Sprintf("trace-%04d", i),
			SpanID:     fmt.Sprintf("span-%04d", i),
			StartNs:    oldTs + int64(i),
			InputText:  fmt.Sprintf("payload input %d", i),
			OutputText: fmt.Sprintf("payload output %d", i),
		}
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pr.StrippedPayloads != totalSpans {
		t.Fatalf("StrippedPayloads = %d, want %d", pr.StrippedPayloads, totalSpans)
	}
	for _, idx := range []int{0, 255, 256, 511, 512, totalSpans - 1} {
		got, ok, err := ts.GetSpan(ctx, batch[idx].TraceID, batch[idx].SpanID)
		if err != nil || !ok {
			t.Fatalf("GetSpan(%d): ok=%v err=%v", idx, ok, err)
		}
		if !got.PayloadStripped || got.InputText != "" || got.OutputText != "" {
			t.Fatalf("span %d not stripped: %+v", idx, got)
		}
	}
	// Second prune should be a clean no-op.
	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune #2: %v", err)
	}
	if pr2.StrippedPayloads != 0 || pr2.DeletedSpans != 0 {
		t.Fatalf("Prune #2 mutated unexpectedly: %+v", pr2)
	}
}

func TestTraceStore_PruneChunksYieldsAndDoesNotBlockConcurrentOps(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	delCount := pruneDeleteChunk*2 + 25       // 3 delete chunks
	stripCount := pruneStripUpdateChunk*3 + 8 // 4 strip chunks

	batch := make([]SpanRecord, 0, delCount+stripCount)
	oldDelTs := now.Add(-100 * 24 * time.Hour).UnixNano()
	for i := 0; i < delCount; i++ {
		batch = append(batch, SpanRecord{
			TraceID:   fmt.Sprintf("del-tr-%04d", i),
			SpanID:    fmt.Sprintf("del-sp-%04d", i),
			StartNs:   oldDelTs + int64(i),
			InputText: "expired metadata",
		})
	}
	oldStripTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	for i := 0; i < stripCount; i++ {
		batch = append(batch, SpanRecord{
			TraceID:    fmt.Sprintf("strip-tr-%04d", i),
			SpanID:     fmt.Sprintf("strip-sp-%04d", i),
			StartNs:    oldStripTs + int64(i),
			InputText:  fmt.Sprintf("old input %d", i),
			OutputText: fmt.Sprintf("old output %d", i),
		})
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}

	var deleteChunks, stripChunks atomic.Int32
	var checkedConcurrent sync.Map
	var hookErr atomic.Value
	ts.pruneAfterChunkHook = func(phase string, _ int) {
		var n int32
		switch phase {
		case "delete":
			n = deleteChunks.Add(1)
		case "strip":
			n = stripChunks.Add(1)
		}
		if n != 1 {
			return
		}
		if _, loaded := checkedConcurrent.LoadOrStore(phase, true); loaded {
			return
		}
		// While Prune is paused between chunks, concurrent WriteSpans, GetSpan,
		// and ListTraces must succeed promptly without blocking on writeSem.
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		fresh := SpanRecord{
			TraceID:   "concurrent-" + phase,
			SpanID:    "span-1",
			StartNs:   now.UnixNano(),
			InputText: "live span during prune",
		}
		if _, err := ts.WriteSpans(opCtx, []SpanRecord{fresh}); err != nil {
			hookErr.Store(fmt.Errorf("concurrent WriteSpans during %s chunk: %w", phase, err))
			return
		}
		if got, ok, err := ts.GetSpan(opCtx, fresh.TraceID, fresh.SpanID); err != nil || !ok || got.InputText != fresh.InputText {
			hookErr.Store(fmt.Errorf("concurrent GetSpan during %s chunk: ok=%v err=%v", phase, ok, err))
			return
		}
		if _, err := ts.ListTraces(opCtx, ListTracesQuery{Limit: 5}); err != nil {
			hookErr.Store(fmt.Errorf("concurrent ListTraces during %s chunk: %w", phase, err))
		}
	}

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if v := hookErr.Load(); v != nil {
		t.Fatal(v)
	}
	if pr.DeletedSpans != delCount || pr.StrippedPayloads != stripCount {
		t.Fatalf("Prune = %+v, want deleted=%d stripped=%d", pr, delCount, stripCount)
	}
	if deleteChunks.Load() < 3 {
		t.Fatalf("deleteChunks = %d, want >= 3", deleteChunks.Load())
	}
	if stripChunks.Load() < 4 {
		t.Fatalf("stripChunks = %d, want >= 4", stripChunks.Load())
	}
}

func TestTraceStore_PruneDoesNotStripConcurrentlyRefreshedSpan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	total := pruneStripUpdateChunk + 16
	batch := make([]SpanRecord, total)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID:   fmt.Sprintf("toctou-tr-%03d", i),
			SpanID:    fmt.Sprintf("toctou-sp-%03d", i),
			StartNs:   oldTs + int64(i),
			InputText: fmt.Sprintf("old payload %d", i),
		}
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	var refreshedTraceID, refreshedSpanID string
	var once sync.Once
	var hookErr atomic.Value
	ts.pruneAfterChunkHook = func(phase string, _ int) {
		if phase != "strip" {
			return
		}
		once.Do(func() {
			// Find a candidate span not yet processed in chunk 1 and refresh it
			// with a newer timestamp and payload before chunk 2 runs.
			for i := range batch {
				got, ok, err := ts.GetSpan(ctx, batch[i].TraceID, batch[i].SpanID)
				if err != nil {
					hookErr.Store(err)
					return
				}
				if ok && !got.PayloadStripped {
					refreshedTraceID = batch[i].TraceID
					refreshedSpanID = batch[i].SpanID
					refreshedRec := SpanRecord{
						TraceID:     refreshedTraceID,
						SpanID:      refreshedSpanID,
						StartNs:     now.Add(-time.Hour).UnixNano(),
						StartNsDesc: startNsDesc(now.Add(-time.Hour).UnixNano()),
						InputText:   "freshly-refreshed-payload",
					}
					raw, mErr := marshalSpanForStorage(&refreshedRec)
					if mErr != nil {
						hookErr.Store(mErr)
						return
					}
					if lErr := ts.lockWrite(ctx); lErr != nil {
						hookErr.Store(lErr)
						return
					}
					uErr := doccodec.UpdateBatchJSONContext(ctx, ts.spansCollection(), [][]byte{SpanKey(refreshedTraceID, refreshedSpanID)}, [][]byte{raw})
					ts.unlockWrite()
					if uErr != nil {
						hookErr.Store(uErr)
					}
					return
				}
			}
			hookErr.Store(errors.New("expected at least one unstripped span after chunk 1"))
		})
	}

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if v := hookErr.Load(); v != nil {
		t.Fatal(v)
	}
	if pr.StrippedPayloads != total-1 {
		t.Fatalf("StrippedPayloads = %d, want %d (refreshed span skipped)", pr.StrippedPayloads, total-1)
	}
	got, ok, err := ts.GetSpan(ctx, refreshedTraceID, refreshedSpanID)
	if err != nil || !ok {
		t.Fatalf("GetSpan refreshed: ok=%v err=%v", ok, err)
	}
	if got.PayloadStripped || got.InputText != "freshly-refreshed-payload" {
		t.Fatalf("refreshed span was erroneously stripped: %+v", got)
	}
}

func TestTraceStore_WriteSpansHonorsContextCancelWhileWriteLocked(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer ts.unlockWrite()

	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = ts.WriteSpans(shortCtx, []SpanRecord{{
		TraceID:   "cancel-tr",
		SpanID:    "cancel-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "blocked",
	}})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WriteSpans err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("WriteSpans took %v to honor 50ms deadline", elapsed)
	}
}

func TestTraceStore_EnqueueAsyncNonBlockingWhileWriteLocked(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}

	start := time.Now()
	enq, drop, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "async-tr",
		SpanID:    "async-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "queued while write locked",
	}})
	elapsed := time.Since(start)
	if err != nil || enq != 1 || drop != 0 {
		ts.unlockWrite()
		t.Fatalf("EnqueueAsync = (%d, %d, %v), want (1, 0, nil)", enq, drop, err)
	}
	if elapsed > 50*time.Millisecond {
		ts.unlockWrite()
		t.Fatalf("EnqueueAsync blocked for %v while writeSem was held", elapsed)
	}

	ts.unlockWrite()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, ok, gErr := ts.GetSpan(context.Background(), "async-tr", "async-sp")
		if gErr != nil {
			t.Fatalf("GetSpan: %v", gErr)
		}
		if ok && got.InputText == "queued while write locked" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for async span flush; stats=%+v", ts.AsyncQueueStats())
}

func TestTraceStore_PruneTier2DoesNotDeleteConcurrentlyRefreshedSpan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-100 * 24 * time.Hour).UnixNano()
	total := pruneDeleteChunk + 16
	batch := make([]SpanRecord, total)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID:   fmt.Sprintf("tier2-toctou-tr-%03d", i),
			SpanID:    fmt.Sprintf("tier2-toctou-sp-%03d", i),
			StartNs:   oldTs + int64(i),
			InputText: fmt.Sprintf("expired %d", i),
		}
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	var refreshedTraceID, refreshedSpanID string
	var once sync.Once
	var hookErr atomic.Value
	ts.pruneAfterChunkHook = func(phase string, _ int) {
		if phase != "delete" {
			return
		}
		once.Do(func() {
			for i := range batch {
				_, ok, gErr := ts.GetSpan(ctx, batch[i].TraceID, batch[i].SpanID)
				if gErr != nil {
					hookErr.Store(gErr)
					return
				}
				if ok {
					refreshedTraceID = batch[i].TraceID
					refreshedSpanID = batch[i].SpanID
					freshTs := now.Add(-time.Hour).UnixNano()
					refreshedRec := SpanRecord{
						TraceID:     refreshedTraceID,
						SpanID:      refreshedSpanID,
						StartNs:     freshTs,
						StartNsDesc: startNsDesc(freshTs),
						InputText:   "reinserted-fresh-span",
					}
					raw, mErr := marshalSpanForStorage(&refreshedRec)
					if mErr != nil {
						hookErr.Store(mErr)
						return
					}
					if lErr := ts.lockWrite(ctx); lErr != nil {
						hookErr.Store(lErr)
						return
					}
					uErr := doccodec.UpdateBatchJSONContext(ctx, ts.spansCollection(), [][]byte{SpanKey(refreshedTraceID, refreshedSpanID)}, [][]byte{raw})
					ts.unlockWrite()
					if uErr != nil {
						hookErr.Store(uErr)
					}
					return
				}
			}
			hookErr.Store(errors.New("expected at least one remaining span after delete chunk 1"))
		})
	}

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if v := hookErr.Load(); v != nil {
		t.Fatal(v)
	}
	if pr.DeletedSpans != total-1 {
		t.Fatalf("DeletedSpans = %d, want %d (refreshed span preserved)", pr.DeletedSpans, total-1)
	}
	got, ok, err := ts.GetSpan(ctx, refreshedTraceID, refreshedSpanID)
	if err != nil || !ok {
		t.Fatalf("GetSpan refreshed: ok=%v err=%v", ok, err)
	}
	if got.InputText != "reinserted-fresh-span" {
		t.Fatalf("refreshed span payload = %q, want reinserted-fresh-span", got.InputText)
	}
}

func TestTraceStore_CloseSerializesQueueDrainAndReportsTimeout(t *testing.T) {
	// 1. Concurrent Close calls must serialize across async queue drain so the
	//    second caller cannot close the DB before queued spans finish flushing.
	ts1, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db-serial"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore(serial): %v", err)
	}
	if err := ts1.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	if enq, drop, err := ts1.EnqueueAsync([]SpanRecord{{
		TraceID:   "close-serial-tr",
		SpanID:    "close-serial-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "drain before db close",
	}}); err != nil || enq != 1 || drop != 0 {
		ts1.unlockWrite()
		t.Fatalf("EnqueueAsync = (%d, %d, %v), want (1, 0, nil)", enq, drop, err)
	}
	errCh := make(chan error, 2)
	go func() { errCh <- ts1.Close() }()
	go func() { errCh <- ts1.Close() }()
	time.Sleep(80 * time.Millisecond)
	ts1.unlockWrite()
	for i := 0; i < 2; i++ {
		if cErr := <-errCh; cErr != nil {
			t.Fatalf("concurrent Close #%d failed: %v", i, cErr)
		}
	}
	reopened, err := OpenTraceStore(ts1.Dir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("reopen serial dir: %v", err)
	}
	defer reopened.Close()
	if got, ok, err := reopened.GetSpan(context.Background(), "close-serial-tr", "close-serial-sp"); err != nil || !ok || got.InputText != "drain before db close" {
		t.Fatalf("reopened GetSpan = (ok=%v, err=%v, input=%q), want persisted span", ok, err, got.InputText)
	}

	// 2. When async queue shutdown times out, Close must return an error wrapping
	//    context.DeadlineExceeded while still completing DB teardown.
	ts2, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db-timeout"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore(timeout): %v", err)
	}
	ts2.asyncShutdownTimeout = 50 * time.Millisecond
	if err := ts2.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite(2): %v", err)
	}
	if _, _, err := ts2.EnqueueAsync([]SpanRecord{{
		TraceID:   "close-timeout-tr",
		SpanID:    "close-timeout-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "stalled during close",
	}}); err != nil {
		ts2.unlockWrite()
		t.Fatalf("EnqueueAsync(2): %v", err)
	}
	closeErr := ts2.Close()
	ts2.unlockWrite()
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want context.DeadlineExceeded", closeErr)
	}
	if !ts2.closed {
		t.Fatal("expected DB teardown to complete despite async queue shutdown timeout")
	}
}

type selectiveFailCipher struct {
	failOn string
}

func (c selectiveFailCipher) Encrypt(_ context.Context, _, plaintext []byte) ([]byte, error) {
	if string(plaintext) == c.failOn {
		return nil, errors.New("injected single-span cipher failure")
	}
	return append([]byte(nil), plaintext...), nil
}

func (c selectiveFailCipher) Decrypt(_ context.Context, _, ciphertext []byte) ([]byte, error) {
	return append([]byte(nil), ciphertext...), nil
}

func TestTraceStore_EnqueueAsyncIsolatesSingleSpanCipherFailure(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: selectiveFailCipher{failOn: "poison-payload"},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	if enq, drop, err := ts.EnqueueAsync([]SpanRecord{
		{TraceID: "iso-tr-1", SpanID: "ok-1", StartNs: now, InputText: "valid-1"},
		{TraceID: "iso-tr-2", SpanID: "bad", StartNs: now, InputText: "poison-payload"},
		{TraceID: "iso-tr-3", SpanID: "ok-2", StartNs: now, InputText: "valid-2"},
	}); err != nil || enq != 3 || drop != 0 {
		t.Fatalf("EnqueueAsync = (%d, %d, %v), want (3, 0, nil)", enq, drop, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := ts.AsyncQueueStats()
		if st.FlushedSpans == 2 && st.FailedSpans == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	st := ts.AsyncQueueStats()
	if st.FlushedSpans != 2 || st.FailedSpans != 1 {
		t.Fatalf("AsyncQueueStats = %+v, want FlushedSpans=2 FailedSpans=1", st)
	}
	for _, id := range [][2]string{{"iso-tr-1", "ok-1"}, {"iso-tr-3", "ok-2"}} {
		if _, ok, err := ts.GetSpan(context.Background(), id[0], id[1]); err != nil || !ok {
			t.Fatalf("expected valid sibling span %s/%s persisted: ok=%v err=%v", id[0], id[1], ok, err)
		}
	}
	if _, ok, err := ts.GetSpan(context.Background(), "iso-tr-2", "bad"); err != nil || ok {
		t.Fatalf("expected poisoned span omitted: ok=%v err=%v", ok, err)
	}
}

func TestIngestQueue_ShutdownTimeoutKeepsWorkerRunningUntilAbort(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      16,
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	if enq, _, err := q.Enqueue([]SpanRecord{{
		TraceID:   "otlp-drain-tr",
		SpanID:    "otlp-drain-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "must survive first timeout",
	}}); err != nil || enq != 1 {
		ts.unlockWrite()
		t.Fatalf("Enqueue = (%d, %v)", enq, err)
	}

	// First Shutdown times out without canceling the drain worker.
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := q.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		ts.unlockWrite()
		t.Fatalf("first Shutdown err = %v, want context.DeadlineExceeded", err)
	}
	// Release the write lock and confirm a second Shutdown with a fresh
	// deadline finishes draining the span cleanly.
	ts.unlockWrite()
	freshCtx, freshCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer freshCancel()
	if err := q.Shutdown(freshCtx); err != nil {
		t.Fatalf("second Shutdown err = %v, want nil", err)
	}
	if got, ok, err := ts.GetSpan(context.Background(), "otlp-drain-tr", "otlp-drain-sp"); err != nil || !ok || got.InputText != "must survive first timeout" {
		t.Fatalf("GetSpan after resumed drain: ok=%v err=%v input=%q", ok, err, got.InputText)
	}
}

type stallOnceCipher struct {
	failOnce atomic.Bool
	stalled  chan struct{}
}

func (c *stallOnceCipher) Encrypt(ctx context.Context, _, plaintext []byte) ([]byte, error) {
	if c.failOnce.CompareAndSwap(true, false) {
		close(c.stalled)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return append([]byte(nil), plaintext...), nil
}

func (c *stallOnceCipher) Decrypt(_ context.Context, _, ciphertext []byte) ([]byte, error) {
	return append([]byte(nil), ciphertext...), nil
}

func TestIngestQueue_FlushTimeoutUnblocksNextBatch(t *testing.T) {
	cipher := &stallOnceCipher{stalled: make(chan struct{})}
	cipher.failOnce.Store(true)

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      16,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		FlushTimeout:  50 * time.Millisecond,
	})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
	}()

	now := time.Now().UTC().UnixNano()
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "ft-1", SpanID: "s-1", StartNs: now, InputText: "stalls"}}); err != nil {
		t.Fatalf("Enqueue #1: %v", err)
	}
	select {
	case <-cipher.stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("first batch did not enter Encrypt")
	}
	if _, _, err := q.Enqueue([]SpanRecord{{TraceID: "ft-2", SpanID: "s-2", StartNs: now, InputText: "succeeds"}}); err != nil {
		t.Fatalf("Enqueue #2: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok, err := ts.GetSpan(context.Background(), "ft-2", "s-2"); err == nil && ok && got.InputText == "succeeds" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("second batch never flushed after first batch FlushTimeout; stats=%+v", q.Stats())
}

func TestTraceStore_CloseReportsDrainFlushTimeoutFailures(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	ts.asyncFlushTimeout = 50 * time.Millisecond
	ts.asyncShutdownTimeout = 2 * time.Second

	if err := ts.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	if enq, drop, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "drain-ft-tr",
		SpanID:    "drain-ft-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: "hits flush timeout during drain",
	}}); err != nil || enq != 1 || drop != 0 {
		ts.unlockWrite()
		t.Fatalf("EnqueueAsync = (%d, %d, %v), want (1, 0, nil)", enq, drop, err)
	}

	closeErr := ts.Close()
	ts.unlockWrite()
	if closeErr == nil || !strings.Contains(closeErr.Error(), "failed 1 span(s) during drain") {
		t.Fatalf("Close err = %v, want drain failure error for 1 span", closeErr)
	}
	stats := ts.AsyncQueueStats()
	if stats.FailedSpans != 1 || stats.EnqueuedSpans != 1 {
		t.Fatalf("AsyncQueueStats after Close = %+v, want EnqueuedSpans=1 FailedSpans=1", stats)
	}
	if _, drop, err := ts.EnqueueAsync([]SpanRecord{{TraceID: "after-close", SpanID: "s-1"}}); !errors.Is(err, ErrQueueClosed) || drop != 1 {
		t.Fatalf("post-Close EnqueueAsync = (drop=%d, err=%v), want (1, ErrQueueClosed)", drop, err)
	}
	if got := ts.AsyncQueueStats().ClosedRejectedSpans; got != 1 {
		t.Fatalf("ClosedRejectedSpans = %d, want 1", got)
	}
}

func TestTraceStore_AutoFlushDuringPausedSyncDoesNotBlockWriteSem(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		AutoFlushBytes: 128,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	// Hold syncSem to simulate an in-flight Prune syncDurable checkpoint.
	if err := ts.lockSync(context.Background()); err != nil {
		t.Fatalf("lockSync: %v", err)
	}
	defer ts.unlockSync()

	// Start a WriteSpans that crosses AutoFlushBytes and therefore blocks on
	// syncSem after releasing writeSem.
	autoFlushDone := make(chan error, 1)
	go func() {
		wCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, wErr := ts.WriteSpans(wCtx, []SpanRecord{{
			TraceID:   "autoflush-tr",
			SpanID:    "autoflush-sp",
			StartNs:   time.Now().UTC().UnixNano(),
			InputText: strings.Repeat("a", 256),
		}})
		autoFlushDone <- wErr
	}()

	time.Sleep(40 * time.Millisecond)

	// A concurrent writer must still acquire writeSem long before the autoflush
	// gives up waiting on syncSem (2s). The first write itself can take some
	// hundred milliseconds with the race detector on a busy machine.
	smallCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := ts.lockWrite(smallCtx); err != nil {
		t.Fatalf("writeSem remained blocked while autoflush waited on syncSem: %v", err)
	}
	ts.unlockWrite()

	// Verify the autoflush writer honors its context deadline on syncSem.
	if err := <-autoFlushDone; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("autoflush WriteSpans err = %v, want context.DeadlineExceeded", err)
	}
	if ts.unflushedBytes.Load() == 0 {
		t.Fatal("expected unflushedBytes preserved when autoflush timed out")
	}
}

func TestTraceStore_CloseAbortsWorkerBlockedOnAutoFlushSync(t *testing.T) {
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		AutoFlushBytes: 64,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	ts.asyncShutdownTimeout = 80 * time.Millisecond
	ts.asyncFlushTimeout = 5 * time.Second

	if err := ts.lockSync(context.Background()); err != nil {
		t.Fatalf("lockSync: %v", err)
	}
	if _, _, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "af-close-tr",
		SpanID:    "af-close-sp",
		StartNs:   time.Now().UTC().UnixNano(),
		InputText: strings.Repeat("b", 128),
	}}); err != nil {
		ts.unlockSync()
		t.Fatalf("EnqueueAsync: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	// Release syncSem shortly after Close begins so Close can serialize teardown
	// with the aborted autoflush worker and finish cleanly well under 2s.
	go func() {
		time.Sleep(150 * time.Millisecond)
		ts.unlockSync()
	}()

	start := time.Now()
	closeErr := ts.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close blocked for %v while worker waited on autoflush syncSem", elapsed)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want context.DeadlineExceeded", closeErr)
	}
}

func TestTraceStore_CompactStorageOptionsAllowsCoalesceAndSmallLaneConsolidation(t *testing.T) {
	opts := traceStoreCompactStorageOptions()
	if opts.Mode != backenddb.CompactStorageFull {
		t.Fatalf("Mode = %v, want CompactStorageFull", opts.Mode)
	}
	if opts.ValueLogRewriteMinSegmentStaleRatio != 0 {
		t.Fatalf("ValueLogRewriteMinSegmentStaleRatio = %v, want 0 (keep TreeDB coalesce/consolidation defaults)", opts.ValueLogRewriteMinSegmentStaleRatio)
	}
	if opts.ValueLogRewriteMinSegmentStaleBytes != 0 {
		t.Fatalf("ValueLogRewriteMinSegmentStaleBytes = %d, want 0 (keep TreeDB coalesce/consolidation defaults)", opts.ValueLogRewriteMinSegmentStaleBytes)
	}
	if opts.ValueLogRewriteMaxSegmentBytes != 0 {
		t.Fatalf("ValueLogRewriteMaxSegmentBytes = %d, want 0 (keep TreeDB lane-0 consolidation default)", opts.ValueLogRewriteMaxSegmentBytes)
	}
}

func TestTraceStore_PruneStripRLSChunksBatchesAndYields(t *testing.T) {
	prevBudget := pruneStripPrepBudget
	pruneStripPrepBudget = 30 * time.Second
	defer func() { pruneStripPrepBudget = prevBudget }()

	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL:   14 * 24 * time.Hour,
		MetadataTTL:     90 * 24 * time.Hour,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	if !ts.EngineRLSEnabled() {
		t.Fatal("expected EngineRLSEnabled() == true")
	}

	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	const total = pruneStripRLSUpdateChunk + 4
	batch := make([]SpanRecord, total)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID:    fmt.Sprintf("rls-strip-tr-%d", i),
			SpanID:     fmt.Sprintf("rls-strip-sp-%d", i),
			TenantID:   "tenant-a",
			StartNs:    oldTs + int64(i),
			InputText:  fmt.Sprintf("old rls input %d", i),
			OutputText: fmt.Sprintf("old rls output %d", i),
		}
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}

	var stripCursors []int
	var mu sync.Mutex
	var hookErr atomic.Value
	ts.pruneAfterChunkHook = func(phase string, cursor int) {
		if phase != "strip" {
			return
		}
		mu.Lock()
		stripCursors = append(stripCursors, cursor)
		n := len(stripCursors)
		mu.Unlock()

		// Concurrent write while Prune yields between single-doc RLS updates.
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := ts.WriteSpans(opCtx, []SpanRecord{{
			TraceID:   fmt.Sprintf("rls-live-tr-%d", n),
			SpanID:    "sp-live",
			TenantID:  "tenant-a",
			StartNs:   now.UnixNano() + int64(n),
			InputText: "live during rls strip",
		}}); err != nil {
			hookErr.Store(fmt.Errorf("concurrent WriteSpans at chunk %d: %w", n, err))
		}
	}

	// Also launch an overlapping writer goroutine while Prune(strip) runs so
	// its deadline covers any writeSem hold during the RLS strip chunks (not
	// only the unlocked between-chunk hook window).
	overlapStarted := make(chan struct{})
	overlapErr := make(chan error, 1)
	go func() {
		close(overlapStarted)
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := ts.WriteSpans(opCtx, []SpanRecord{{
			TraceID:   "rls-overlap-tr",
			SpanID:    "sp-overlap",
			TenantID:  "tenant-a",
			StartNs:   now.UnixNano(),
			InputText: "live overlapping rls strip",
		}}); err != nil {
			overlapErr <- fmt.Errorf("overlapping WriteSpans: %w", err)
			return
		}
		overlapErr <- nil
	}()
	<-overlapStarted

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if wErr := <-overlapErr; wErr != nil {
		t.Fatal(wErr)
	}
	if v := hookErr.Load(); v != nil {
		t.Fatal(v)
	}
	overlap, ok, err := ts.GetSpan(ctx, "rls-overlap-tr", "sp-overlap")
	if err != nil || !ok || overlap.InputText != "live overlapping rls strip" {
		t.Fatalf("overlapping live span lost: ok=%v err=%v got=%+v", ok, err, overlap)
	}
	if pr.StrippedPayloads != total {
		t.Fatalf("StrippedPayloads = %d, want %d", pr.StrippedPayloads, total)
	}
	mu.Lock()
	gotCursors := append([]int(nil), stripCursors...)
	mu.Unlock()
	wantCursors := []int{pruneStripRLSUpdateChunk, total}
	if len(gotCursors) != len(wantCursors) || gotCursors[0] != wantCursors[0] || gotCursors[1] != wantCursors[1] {
		t.Fatalf("strip chunks = %v, want %v (batched UpdateBatchContext chunks under RLS)", gotCursors, wantCursors)
	}
	for i := 0; i < total; i++ {
		got, ok, err := ts.GetSpan(ctx, batch[i].TraceID, batch[i].SpanID)
		if err != nil || !ok {
			t.Fatalf("GetSpan(%d): ok=%v err=%v", i, ok, err)
		}
		if !got.PayloadStripped || got.InputText != "" || got.OutputText != "" {
			t.Fatalf("span %d not stripped: %+v", i, got)
		}
	}
	for i := range wantCursors {
		live, ok, err := ts.GetSpan(ctx, fmt.Sprintf("rls-live-tr-%d", i+1), "sp-live")
		if err != nil || !ok || live.InputText != "live during rls strip" {
			t.Fatalf("concurrent live span %d lost: ok=%v err=%v got=%+v", i+1, ok, err, live)
		}
	}
}

func TestTraceStore_PruneStripSkipsMutationGenAndRetriesSyncGen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{{
		TraceID:    "t-strip-gen",
		SpanID:     "s-1",
		StartNs:    now.Add(-20 * 24 * time.Hour).UnixNano(),
		InputText:  "to strip",
		OutputText: "also strip",
	}}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	mutBefore := ts.pruneMutationGen.Load()
	stripBefore := ts.pruneStripGen.Load()
	injectedErr := errors.New("injected strip sync failure")
	var failNext atomic.Bool
	failNext.Store(true)
	var syncCalls atomic.Int32
	ts.syncDurableHook = func() error {
		syncCalls.Add(1)
		if failNext.Load() {
			return injectedErr
		}
		return nil
	}

	// First Prune strips payload, does not bump pruneMutationGen, bumps
	// pruneStripGen, and fails durability sync.
	pr1, err := ts.Prune(ctx, now)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("first Prune err = %v, want injected sync error", err)
	}
	if pr1.StrippedPayloads != 1 {
		t.Fatalf("first Prune StrippedPayloads = %d, want 1", pr1.StrippedPayloads)
	}
	if got := ts.pruneMutationGen.Load(); got != mutBefore {
		t.Fatalf("pruneMutationGen = %d, want unchanged %d (ordinary strip must not trigger summary rebuild)", got, mutBefore)
	}
	if ts.pruneStripGen.Load() <= stripBefore {
		t.Fatalf("pruneStripGen did not advance: before=%d after=%d", stripBefore, ts.pruneStripGen.Load())
	}
	if ts.pruneStripSyncedGen.Load() >= ts.pruneStripGen.Load() {
		t.Fatalf("pruneStripSyncedGen advanced despite failed sync: synced=%d strip=%d", ts.pruneStripSyncedGen.Load(), ts.pruneStripGen.Load())
	}

	// Second Prune finds 0 rows to strip but must still retry syncDurable via pruneStripGen.
	failNext.Store(false)
	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("second Prune err = %v, want nil", err)
	}
	if pr2.StrippedPayloads != 0 || pr2.DeletedSpans != 0 {
		t.Fatalf("second Prune mutated rows unexpectedly: %+v", pr2)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("syncCalls after second Prune = %d, want 2 (retry)", syncCalls.Load())
	}
	if ts.pruneStripSyncedGen.Load() != ts.pruneStripGen.Load() {
		t.Fatalf("pruneStripSyncedGen = %d, want %d", ts.pruneStripSyncedGen.Load(), ts.pruneStripGen.Load())
	}

	// Third Prune is a clean no-op and must not call syncDurable again.
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatalf("third Prune err = %v", err)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("syncCalls after third Prune = %d, want 2 (no-op)", syncCalls.Load())
	}
}

func TestTraceStore_PruneStripLegacyPromptBumpsMutationGen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	rec := SpanRecord{
		TraceID:        "t-legacy-prompt",
		SpanID:         "s-1",
		OpName:         "log_event",
		Status:         "ok",
		StartNs:        oldTs,
		StartNsDesc:    startNsDesc(oldTs),
		AttributesJSON: `{"event.name":"codex.USER_PROMPT"}`,
	}
	raw, err := marshalSpanForStorage(&rec)
	if err != nil {
		t.Fatalf("marshalSpanForStorage: %v", err)
	}
	col := ts.spansCollection()
	if _, err := doccodec.InsertBatchJSON(col, [][]byte{SpanKey(rec.TraceID, rec.SpanID)}, [][]byte{raw}); err != nil {
		t.Fatalf("InsertBatchJSON legacy span: %v", err)
	}
	mutBefore := ts.pruneMutationGen.Load()

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pr.StrippedPayloads != 1 {
		t.Fatalf("StrippedPayloads = %d, want 1", pr.StrippedPayloads)
	}
	if got := ts.pruneMutationGen.Load(); got <= mutBefore {
		t.Fatalf("pruneMutationGen = %d, want > %d when stripping rewrites log_event -> user_input", got, mutBefore)
	}
	got, ok, err := ts.GetSpan(ctx, rec.TraceID, rec.SpanID)
	if err != nil || !ok || !got.PayloadStripped || got.OpName != "user_input" {
		t.Fatalf("after Prune: ok=%v err=%v got=%+v", ok, err, got)
	}
	listed, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || len(listed.Traces) != 1 || listed.Traces[0].RootOpName != "user_input" {
		t.Fatalf("expected RootOpName=user_input after prune, got %+v err=%v", listed.Traces, err)
	}
}

func TestTraceStore_PruneStripSkipsWriteSemWhenAlreadyStripped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL:   14 * 24 * time.Hour,
		MetadataTTL:     90 * 24 * time.Hour,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{{
		TraceID:         "already-stripped-tr",
		SpanID:          "already-stripped-sp",
		TenantID:        "tenant-a",
		StartNs:         oldTs,
		PayloadStripped: true,
	}}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// Hold writeSem exclusively: scanning already-stripped spans must complete
	// without acquiring writeSem at all.
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer ts.unlockWrite()

	pruneCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	pr, err := ts.Prune(pruneCtx, now)
	if err != nil {
		t.Fatalf("Prune while writeSem held: %v", err)
	}
	if pr.StrippedPayloads != 0 {
		t.Fatalf("StrippedPayloads = %d, want 0", pr.StrippedPayloads)
	}
}

func TestTraceStore_PruneStripWindowedWatermarkAndLateBackfillRollback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL:   14 * 24 * time.Hour,
		MetadataTTL:     90 * 24 * time.Hour,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	// Two spans in distinct 6-hour windows (20d ago and 15d ago).
	t1 := now.Add(-20 * 24 * time.Hour).UnixNano()
	t2 := now.Add(-15 * 24 * time.Hour).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "wm-tr-1", SpanID: "sp1", TenantID: "tenant-a", StartNs: t1, InputText: "payload-1"},
		{TraceID: "wm-tr-2", SpanID: "sp2", TenantID: "tenant-a", StartNs: t2, InputText: "payload-2"},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	pr1, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(1): %v", err)
	}
	if pr1.StrippedPayloads != 2 {
		t.Fatalf("Prune(1) StrippedPayloads=%d, want 2", pr1.StrippedPayloads)
	}
	wantWM := now.Add(-14 * 24 * time.Hour).UnixNano()
	if got, ok := ts.pruneStripWatermark(); !ok || got != wantWM {
		t.Fatalf("pruneStrippedUntilNs=(%d,%t), want (%d,true)", got, ok, wantWM)
	}

	// Tier-2-only backfill older than metaCutoff must NOT rewind Tier-1 progress.
	tier2OnlyTs := now.Add(-100 * 24 * time.Hour).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "wm-tr-tier2", SpanID: "sp-tier2", TenantID: "tenant-a", StartNs: tier2OnlyTs, InputText: "expired-payload"},
	}); err != nil {
		t.Fatalf("WriteSpans(tier2): %v", err)
	}
	if got, ok := ts.pruneStripWatermark(); !ok || got != wantWM {
		t.Fatalf("Tier-2-only backfill unexpectedly rewound watermark: got=(%d,%t) want (%d,true)", got, ok, wantWM)
	}

	// Late-arriving strippable span older than the watermark must roll it back
	// so the next Prune strips it instead of skipping it.
	lateTs := now.Add(-18 * 24 * time.Hour).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "wm-tr-late", SpanID: "sp-late", TenantID: "tenant-a", StartNs: lateTs, InputText: "late-payload"},
	}); err != nil {
		t.Fatalf("WriteSpans(late): %v", err)
	}
	if got, ok := ts.pruneStripWatermark(); !ok || got > lateTs {
		t.Fatalf("expected watermark rolled back <= %d, got (%d,%t)", lateTs, got, ok)
	}
	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(2): %v", err)
	}
	if pr2.StrippedPayloads != 1 {
		t.Fatalf("Prune(2) StrippedPayloads=%d, want 1", pr2.StrippedPayloads)
	}
	gotLate, ok, err := ts.GetSpan(ctx, "wm-tr-late", "sp-late")
	if err != nil || !ok || !gotLate.PayloadStripped || gotLate.InputText != "" {
		t.Fatalf("late span not stripped: ok=%v err=%v got=%+v", ok, err, gotLate)
	}
}

func TestTraceStore_PruneStripWatermarkInvalidatesActiveWindowAndLaterWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL:   14 * 24 * time.Hour,
		MetadataTTL:     90 * 24 * time.Hour,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	// Seed two spans in separate 6h windows on initial prune (watermark == 0).
	t1 := now.Add(-20 * 24 * time.Hour).UnixNano()
	t2 := now.Add(-15 * 24 * time.Hour).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "aw-tr-1", SpanID: "sp1", TenantID: "tenant-a", StartNs: t1, InputText: "p1"},
		{TraceID: "aw-tr-2", SpanID: "sp2", TenantID: "tenant-a", StartNs: t2, InputText: "p2"},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// During the first prune (cur == 0), inject a late span inside an already-scanned
	// window (t1 + 1s) right after window 1's strip chunk completes. Neither window 1
	// nor window 2 may advance the watermark past it, so Prune(2) must strip it.
	inWindowTs := t1 + int64(time.Second)
	var injected atomic.Bool
	ts.pruneAfterChunkHook = func(phase string, _ int) {
		if phase == "strip" && injected.CompareAndSwap(false, true) {
			if _, wErr := ts.WriteSpans(ctx, []SpanRecord{
				{TraceID: "aw-tr-late", SpanID: "sp-late", TenantID: "tenant-a", StartNs: inWindowTs, InputText: "concurrent-late"},
			}); wErr != nil {
				t.Errorf("concurrent WriteSpans: %v", wErr)
			}
		}
	}
	pr1, err := ts.Prune(ctx, now)
	ts.pruneAfterChunkHook = nil
	if err != nil {
		t.Fatalf("Prune(1): %v", err)
	}
	if pr1.StrippedPayloads != 2 {
		t.Fatalf("Prune(1) StrippedPayloads=%d, want 2", pr1.StrippedPayloads)
	}
	if got, ok := ts.pruneStripWatermark(); ok && got > inWindowTs {
		t.Fatalf("watermark advanced past concurrent active-window write: got=%d > inWindowTs=%d", got, inWindowTs)
	}

	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(2): %v", err)
	}
	if pr2.StrippedPayloads != 1 {
		t.Fatalf("Prune(2) StrippedPayloads=%d, want 1", pr2.StrippedPayloads)
	}
	gotLate, ok, err := ts.GetSpan(ctx, "aw-tr-late", "sp-late")
	if err != nil || !ok || !gotLate.PayloadStripped || gotLate.InputText != "" {
		t.Fatalf("concurrent active-window span not stripped: ok=%v err=%v got=%+v", ok, err, gotLate)
	}
}

func TestTraceStore_PruneStripWatermarkCrossesEpochAndRewindsOnZeroTimestamp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL:   14 * 24 * time.Hour,
		MetadataTTL:     90 * 24 * time.Hour,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	// Retention window crosses Unix epoch: metaCutoff < 0 < payloadCutoff.
	now := time.Unix(20*24*3600, 0).UTC()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "ep-tr-neg", SpanID: "sp-neg", TenantID: "tenant-a", StartNs: -1000, InputText: "pre-epoch"},
	}); err != nil {
		t.Fatalf("WriteSpans(neg): %v", err)
	}

	pr1, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(1): %v", err)
	}
	if pr1.StrippedPayloads != 1 {
		t.Fatalf("Prune(1) StrippedPayloads=%d, want 1 (pre-epoch span must not be skipped)", pr1.StrippedPayloads)
	}

	// Now write an epoch (StartNs == 0) span after a positive watermark is established.
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "ep-tr-zero", SpanID: "sp-zero", TenantID: "tenant-a", StartNs: 0, InputText: "epoch-zero"},
	}); err != nil {
		t.Fatalf("WriteSpans(zero): %v", err)
	}
	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(2): %v", err)
	}
	if pr2.StrippedPayloads != 1 {
		t.Fatalf("Prune(2) StrippedPayloads=%d, want 1 (epoch-zero backfill must rewind watermark)", pr2.StrippedPayloads)
	}
}

func TestTraceStore_PruneRLSStripBatches16SpansPerCommit(t *testing.T) {
	prevBudget := pruneStripPrepBudget
	pruneStripPrepBudget = 30 * time.Second
	defer func() { pruneStripPrepBudget = prevBudget }()

	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		RawPayloadTTL:   7 * 24 * time.Hour,
		MetadataTTL:     30 * 24 * time.Hour,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	oldStart := now.Add(-10 * 24 * time.Hour).UnixNano()

	const total = 16
	spans := make([]SpanRecord, total)
	for i := 0; i < total; i++ {
		spans[i] = SpanRecord{
			TraceID:   fmt.Sprintf("rls-batch-tr-%02d", i),
			SpanID:    fmt.Sprintf("sp-%02d", i),
			TenantID:  "tenant-a",
			StartNs:   oldStart + int64(i)*int64(time.Second),
			InputText: fmt.Sprintf("payload-%02d", i),
		}
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	genBefore := ts.pruneStripGen.Load()
	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pr.StrippedPayloads != total {
		t.Fatalf("StrippedPayloads=%d, want %d", pr.StrippedPayloads, total)
	}
	// All 16 spans must commit in a single atomic UpdateBatchContext chunk
	// (pruneStripGen increments once per chunk, not 16 times).
	if gotBatches := ts.pruneStripGen.Load() - genBefore; gotBatches != 1 {
		t.Fatalf("RLS Prune(strip) executed %d update commits for %d spans, want 1 batched commit", gotBatches, total)
	}
	for i := 0; i < total; i++ {
		got, ok, err := ts.GetSpan(ctx, spans[i].TraceID, spans[i].SpanID)
		if err != nil || !ok || !got.PayloadStripped || got.InputText != "" {
			t.Fatalf("span %d not stripped cleanly: ok=%v err=%v stripped=%v input=%q", i, ok, err, got.PayloadStripped, got.InputText)
		}
	}
}

func TestTraceStore_PrunePersistedWatermarkAcrossReopenAndRewind(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	opts := TraceStoreOptions{
		RawPayloadTTL:   14 * 24 * time.Hour,
		MetadataTTL:     90 * 24 * time.Hour,
		EnableEngineRLS: true,
	}
	ts, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "persist-wm-1", SpanID: "sp-1", TenantID: "tenant-a", StartNs: oldTs, InputText: "payload-1"},
	}); err != nil {
		_ = ts.Close()
		t.Fatalf("WriteSpans: %v", err)
	}
	pr1, err := ts.Prune(ctx, now)
	if err != nil {
		_ = ts.Close()
		t.Fatalf("Prune(1): %v", err)
	}
	if pr1.StrippedPayloads != 1 {
		_ = ts.Close()
		t.Fatalf("Prune(1) StrippedPayloads=%d, want 1", pr1.StrippedPayloads)
	}
	wantWM := now.Add(-14 * 24 * time.Hour).UnixNano()
	if err := ts.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}

	// Reopen: watermark must load from disk without rescanning 30d history.
	ts2, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatalf("OpenTraceStore(2): %v", err)
	}
	gotWM, ok := ts2.pruneStripWatermark()
	if !ok || gotWM != wantWM {
		_ = ts2.Close()
		t.Fatalf("reopened pruneStripWatermark=(%d,%v), want (%d,true)", gotWM, ok, wantWM)
	}
	// Late backfill older than persisted watermark must rewind and persist.
	lateTs := now.Add(-18 * 24 * time.Hour).UnixNano()
	if _, err := ts2.WriteSpans(ctx, []SpanRecord{
		{TraceID: "persist-wm-late", SpanID: "sp-late", TenantID: "tenant-a", StartNs: lateTs, InputText: "late-payload"},
	}); err != nil {
		_ = ts2.Close()
		t.Fatalf("WriteSpans(late): %v", err)
	}
	if err := ts2.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}

	// Third reopen: rewound watermark must survive restart and strip late span.
	ts3, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatalf("OpenTraceStore(3): %v", err)
	}
	defer ts3.Close()
	gotWM3, ok3 := ts3.pruneStripWatermark()
	if !ok3 || gotWM3 > lateTs {
		t.Fatalf("reopened rewound watermark=(%d,%v), want <= %d", gotWM3, ok3, lateTs)
	}
	pr3, err := ts3.Prune(WithPruneBackgroundPacing(ctx, time.Millisecond), now)
	if err != nil {
		t.Fatalf("Prune(3): %v", err)
	}
	if pr3.StrippedPayloads != 1 {
		t.Fatalf("Prune(3) StrippedPayloads=%d, want 1", pr3.StrippedPayloads)
	}
	if err := ts3.Close(); err != nil {
		t.Fatalf("Close(3): %v", err)
	}

	// Reopen 4: backfill at exact CoveredFromNs (metaCutoff) must invalidate
	// the saved watermark completely across reopen, and a mixed batch containing
	// both an older-than-CoveredFromNs span and an in-range span must still
	// rewind for the in-range span.
	ts4, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatalf("OpenTraceStore(4): %v", err)
	}
	exactCoveredFrom := now.Add(-90 * 24 * time.Hour).UnixNano()
	if _, err := ts4.WriteSpans(ctx, []SpanRecord{
		{TraceID: "persist-wm-pre-covered", SpanID: "sp-pre", TenantID: "tenant-a", StartNs: exactCoveredFrom - int64(time.Hour), InputText: "too-old"},
		{TraceID: "persist-wm-exact-covered", SpanID: "sp-exact", TenantID: "tenant-a", StartNs: exactCoveredFrom, InputText: "exact-covered"},
	}); err != nil {
		_ = ts4.Close()
		t.Fatalf("WriteSpans(exact covered): %v", err)
	}
	if err := ts4.Close(); err != nil {
		t.Fatalf("Close(4): %v", err)
	}

	ts5, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatalf("OpenTraceStore(5): %v", err)
	}
	defer ts5.Close()
	if _, ok := ts5.pruneStripWatermark(); ok {
		t.Fatalf("expected persisted watermark to be removed after full rewind to CoveredFromNs")
	}
	pr5, err := ts5.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(5): %v", err)
	}
	if pr5.DeletedSpans != 1 || pr5.StrippedPayloads != 1 {
		t.Fatalf("Prune(5) deleted=%d stripped=%d, want deleted=1 stripped=1", pr5.DeletedSpans, pr5.StrippedPayloads)
	}
}

func TestTraceStore_PruneStripBackgroundPacingUsesSmallerChunkLimit(t *testing.T) {
	prevBudget := pruneStripPrepBudget
	pruneStripPrepBudget = 30 * time.Second
	defer func() { pruneStripPrepBudget = prevBudget }()

	runCase := func(t *testing.T, name string, rls bool, paced bool, total int, wantCursors []int) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "traces-db")
			ts, err := OpenTraceStore(dir, TraceStoreOptions{
				RawPayloadTTL:   14 * 24 * time.Hour,
				MetadataTTL:     90 * 24 * time.Hour,
				EnableEngineRLS: rls,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			ctx := context.Background()
			now := time.Now().UTC()
			oldTs := now.Add(-20 * 24 * time.Hour).UnixNano()
			batch := make([]SpanRecord, total)
			for i := range batch {
				batch[i] = SpanRecord{
					TraceID:    fmt.Sprintf("pace-tr-%03d", i),
					SpanID:     fmt.Sprintf("pace-sp-%03d", i),
					TenantID:   "tenant-a",
					StartNs:    oldTs + int64(i),
					InputText:  fmt.Sprintf("old input %d", i),
					OutputText: fmt.Sprintf("old output %d", i),
				}
			}
			if _, err := ts.WriteSpans(ctx, batch); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}

			var stripCursors []int
			var mu sync.Mutex
			ts.pruneAfterChunkHook = func(phase string, cursor int) {
				if phase != "strip" {
					return
				}
				mu.Lock()
				stripCursors = append(stripCursors, cursor)
				mu.Unlock()
			}

			pruneCtx := ctx
			if paced {
				pruneCtx = WithPruneBackgroundPacing(ctx, time.Millisecond)
			}
			pr, err := ts.Prune(pruneCtx, now)
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if pr.StrippedPayloads != total {
				t.Fatalf("StrippedPayloads = %d, want %d", pr.StrippedPayloads, total)
			}
			mu.Lock()
			gotCursors := append([]int(nil), stripCursors...)
			mu.Unlock()
			if len(gotCursors) != len(wantCursors) {
				t.Fatalf("strip chunks = %v, want %v", gotCursors, wantCursors)
			}
			for i := range wantCursors {
				if gotCursors[i] != wantCursors[i] {
					t.Fatalf("strip chunks = %v, want %v", gotCursors, wantCursors)
				}
			}
		})
	}

	const pacedTotal = pruneStripBackgroundUpdateChunk*2 + 5 // 69 spans -> chunks [32, 64, 69]
	const unpacedTotal = pruneStripUpdateChunk + 4           // 132 spans -> chunks [128, 132]
	runCase(t, "paced_non_rls_uses_32", false, true, pacedTotal, []int{
		pruneStripBackgroundUpdateChunk,
		pruneStripBackgroundUpdateChunk * 2,
		pacedTotal,
	})
	runCase(t, "paced_rls_uses_32", true, true, pacedTotal, []int{
		pruneStripBackgroundUpdateChunk,
		pruneStripBackgroundUpdateChunk * 2,
		pacedTotal,
	})
	runCase(t, "unpaced_non_rls_retains_128", false, false, unpacedTotal, []int{
		pruneStripUpdateChunk,
		unpacedTotal,
	})
	runCase(t, "unpaced_rls_retains_128", true, false, unpacedTotal, []int{
		pruneStripRLSUpdateChunk,
		unpacedTotal,
	})
}
