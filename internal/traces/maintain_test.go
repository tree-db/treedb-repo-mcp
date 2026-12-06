package traces

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestTraceStore_MaintainTextIndexes_And_CompactColumnParts_WithEngineRLS(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{
		EnableBM25:      true,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer func() { _ = ts.Close() }()

	if !ts.ColumnarEnabled() {
		t.Fatal("expected columnar sidecars enabled")
	}
	if !ts.BM25Enabled() {
		t.Fatal("expected BM25 enabled")
	}
	if !ts.EngineRLSEnabled() {
		t.Fatal("expected engine RLS enabled")
	}

	// Write several small insert-only batches to create multiple typed_column_part
	// generations that CompactColumnParts can coalesce.
	base := time.Now().UTC().Add(-2 * time.Hour)
	for b := 0; b < 6; b++ {
		batch := make([]SpanRecord, 0, 8)
		for i := 0; i < 8; i++ {
			idx := b*8 + i
			start := base.Add(time.Duration(idx) * time.Second).UnixNano()
			batch = append(batch, SpanRecord{
				TraceID:      fmt.Sprintf("trace-%02d", b),
				SpanID:       fmt.Sprintf("span-%03d", idx),
				TenantID:     fmt.Sprintf("tenant-%d", idx%2),
				SessionID:    "sess-1",
				AgentID:      "agent-1",
				Client:       "codex",
				Repo:         "snissn/treedb-repo-mcp",
				Model:        "gpt-5",
				Status:       "ok",
				StartNs:      start,
				DurationMs:   25,
				InputTokens:  100,
				OutputTokens: 50,
				InputText:    fmt.Sprintf("needle query batch %d item %d", b, i),
				OutputText:   fmt.Sprintf("response payload %d", idx),
			})
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("WriteSpans batch %d: %v", b, err)
		}
	}

	// First CompactColumnParts must merge the 6 small insert-only parts.
	cStats, err := ts.CompactColumnParts(ctx)
	if err != nil {
		t.Fatalf("CompactColumnParts #1: %v", err)
	}
	if !cStats.Compacted || cStats.RowsCompacted != 48 {
		t.Fatalf("expected CompactColumnParts to compact 48 rows, got %+v", cStats)
	}

	// Second CompactColumnParts must be an idempotent no-op.
	cStats2, err := ts.CompactColumnParts(ctx)
	if err != nil {
		t.Fatalf("CompactColumnParts #2: %v", err)
	}
	if cStats2.Compacted {
		t.Fatalf("expected second CompactColumnParts to be a no-op, got %+v", cStats2)
	}

	// MaintainTextIndexes must succeed cleanly under engine RLS without error.
	if _, err := ts.MaintainTextIndexes(ctx); err != nil {
		t.Fatalf("MaintainTextIndexes: %v", err)
	}

	// Verify reads still return exact counts after compaction + text maintenance.
	rollups, err := ts.ComputeRollups(ctx, RollupQuery{
		Scope:         &SecurityContext{TenantID: "tenant-0"},
		ForceColumnar: true,
	})
	if err != nil {
		t.Fatalf("ComputeRollups after maintenance: %v", err)
	}
	if rollups.TotalSpans != 24 {
		t.Fatalf("expected 24 spans for tenant-0 after maintenance, got %d", rollups.TotalSpans)
	}
}

func TestTraceStore_MaintainTextIndexes_NoOpWhenBM25Disabled(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{
		EnableBM25: false,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer func() { _ = ts.Close() }()

	stats, err := ts.MaintainTextIndexes(ctx)
	if err != nil {
		t.Fatalf("MaintainTextIndexes with BM25 disabled: %v", err)
	}
	if stats.CollectionsScanned != 0 || stats.IndexesRewritten != 0 {
		t.Fatalf("expected zero stats when BM25 disabled, got %+v", stats)
	}
}
