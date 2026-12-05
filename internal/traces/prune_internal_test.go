package traces

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	backenddb "github.com/snissn/gomap/TreeDB/db"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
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
	raw, err := jsoncodec.Marshal(&rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := doccodec.InsertBatchJSON(ts.spansCol, [][]byte{SpanKey(rec.TraceID, rec.SpanID)}, [][]byte{raw}); err != nil {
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
	recheck, err := ts.settleRetiringLeafGenerationsLocked(context.Background(), &storage)
	if err != nil || recheck {
		t.Fatalf("no-debt settleRetiringLeafGenerationsLocked = (%v, %v), want (false, nil)", recheck, err)
	}
}
