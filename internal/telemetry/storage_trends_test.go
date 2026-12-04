package telemetry

import (
	"path/filepath"
	"testing"
	"time"
)

func TestControlStore_StorageTrends_LazyCreateRecordListAndPrune(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control-db")
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}

	// Simulate an existing control-db opened without storage_trends:
	// trendsCol is nil until first RecordStorageTrend, and reads/prunes succeed cleanly.
	if cs.trendsCol != nil {
		t.Fatalf("expected trendsCol to be lazily created (nil on fresh open)")
	}
	initial, err := cs.ListStorageTrends(time.Time{}, 100)
	if err != nil {
		t.Fatalf("ListStorageTrends on absent collection: %v", err)
	}
	if len(initial) != 0 {
		t.Fatalf("expected 0 initial samples, got %d", len(initial))
	}
	if pruned, err := cs.PruneStorageTrends(DefaultStorageTrendRetention); err != nil || pruned != 0 {
		t.Fatalf("PruneStorageTrends on absent collection: pruned=%d err=%v", pruned, err)
	}

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Record out-of-order samples (35d old, 10d old, 2h old, 1h old) to verify
	// lazy creation, ordering, windowing, limit, idempotent upsert, and 30d pruning.
	samples := []StorageTrendSample{
		{
			TimestampUnixMs:       base.Add(-2 * time.Hour).UnixMilli(),
			TotalDiskBytes:        200 << 20,
			TotalTCABytes:         40 << 20,
			TotalTCACount:         12,
			UnknownColumnSegments: 0,
			UnlinkedFDs:           0,
			RepoCount:             3,
		},
		{
			TimestampUnixMs:       base.Add(-35 * 24 * time.Hour).UnixMilli(),
			TotalDiskBytes:        100 << 20,
			TotalTCABytes:         10 << 20,
			TotalTCACount:         4,
			UnknownColumnSegments: 1,
			UnlinkedFDs:           2,
			RepoCount:             2,
		},
		{
			TimestampUnixMs:       base.Add(-1 * time.Hour).UnixMilli(),
			TotalDiskBytes:        220 << 20,
			TotalTCABytes:         45 << 20,
			TotalTCACount:         14,
			UnknownColumnSegments: 0,
			UnlinkedFDs:           0,
			RepoCount:             3,
		},
		{
			TimestampUnixMs:       base.Add(-10 * 24 * time.Hour).UnixMilli(),
			TotalDiskBytes:        150 << 20,
			TotalTCABytes:         25 << 20,
			TotalTCACount:         8,
			UnknownColumnSegments: 0,
			UnlinkedFDs:           1,
			RepoCount:             3,
		},
	}
	for _, s := range samples {
		if err := cs.RecordStorageTrend(s); err != nil {
			t.Fatalf("RecordStorageTrend(%d): %v", s.TimestampUnixMs, err)
		}
	}

	// Idempotent upsert on the latest timestamp should update in place, not duplicate.
	updatedLatest := samples[2]
	updatedLatest.TotalDiskBytes = 230 << 20
	if err := cs.RecordStorageTrend(updatedLatest); err != nil {
		t.Fatalf("RecordStorageTrend upsert: %v", err)
	}

	// Verify ascending ordering across all 4 samples.
	all, err := cs.ListStorageTrends(time.Time{}, 100)
	if err != nil {
		t.Fatalf("ListStorageTrends(all): %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("expected 4 samples after upsert, got %d", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].TimestampUnixMs <= all[i-1].TimestampUnixMs {
			t.Fatalf("expected strictly ascending timestamps, got %d <= %d", all[i].TimestampUnixMs, all[i-1].TimestampUnixMs)
		}
	}
	if all[3].TotalDiskBytes != 230<<20 {
		t.Fatalf("expected upserted latest TotalDiskBytes=%d, got %d", int64(230<<20), all[3].TotalDiskBytes)
	}

	// Verify window filtering (last 7d -> only the 2h and 1h samples).
	last7d, err := cs.ListStorageTrends(base.Add(-7*24*time.Hour), 100)
	if err != nil {
		t.Fatalf("ListStorageTrends(7d): %v", err)
	}
	if len(last7d) != 2 {
		t.Fatalf("expected 2 samples in 7d window, got %d", len(last7d))
	}

	// Verify limit returns the most recent N samples in ascending order.
	limited, err := cs.ListStorageTrends(time.Time{}, 2)
	if err != nil {
		t.Fatalf("ListStorageTrends(limit=2): %v", err)
	}
	if len(limited) != 2 || limited[0].TimestampUnixMs != samples[0].TimestampUnixMs || limited[1].TimestampUnixMs != samples[2].TimestampUnixMs {
		t.Fatalf("unexpected limited samples: %+v", limited)
	}

	// Close and reopen ControlStore to verify durable persistence and auto-open of storage_trends.
	if err := cs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cs2, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("reopen OpenControlStore: %v", err)
	}
	defer cs2.Close()

	reopened, err := cs2.ListStorageTrends(time.Time{}, 100)
	if err != nil {
		t.Fatalf("ListStorageTrends after reopen: %v", err)
	}
	if len(reopened) != 4 {
		t.Fatalf("expected 4 samples after reopen, got %d", len(reopened))
	}

	// Verify 30-day retention pruning wired into ControlStore.Prune.
	if _, _, err := cs2.Prune(base, 30*24*time.Hour, 90*24*time.Hour); err != nil {
		t.Fatalf("ControlStore.Prune: %v", err)
	}
	afterPrune, err := cs2.ListStorageTrends(time.Time{}, 100)
	if err != nil {
		t.Fatalf("ListStorageTrends after Prune: %v", err)
	}
	if len(afterPrune) != 3 {
		t.Fatalf("expected 3 samples after 30d prune (35d sample removed), got %d", len(afterPrune))
	}
	if afterPrune[0].TimestampUnixMs != samples[3].TimestampUnixMs {
		t.Fatalf("expected oldest remaining sample to be 10d sample, got %d", afterPrune[0].TimestampUnixMs)
	}

	// Verify explicit PruneStorageTrendsAt removes samples older than custom maxAge.
	deleted, err := cs2.PruneStorageTrendsAt(base, 24*time.Hour)
	if err != nil {
		t.Fatalf("PruneStorageTrendsAt(24h): %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 sample deleted by 24h prune, got %d", deleted)
	}
	remaining, err := cs2.ListStorageTrends(time.Time{}, 100)
	if err != nil {
		t.Fatalf("ListStorageTrends remaining: %v", err)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected 2 remaining samples, got %d", len(remaining))
	}
}
