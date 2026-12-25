package traces

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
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

func TestBuildTraceStoreTreeDBOptions_PreservesProfileMaintenanceDefaults(t *testing.T) {
	profiles := []treedb.Profile{
		treedb.ProfileCommandWALDurable,
		treedb.ProfileNoWALFast,
	}
	for _, profile := range profiles {
		t.Run(string(profile), func(t *testing.T) {
			dbDir := t.TempDir()
			defaults := treedb.OptionsForSemantic(profile, dbDir)
			got := buildTraceStoreTreeDBOptions(profile, dbDir, TraceStoreOptions{EnableBM25: true})

			if got.BackgroundCheckpointInterval != defaults.BackgroundCheckpointInterval {
				t.Fatalf("BackgroundCheckpointInterval = %v, want profile default %v", got.BackgroundCheckpointInterval, defaults.BackgroundCheckpointInterval)
			}
			if got.BackgroundCheckpointInterval == -1 {
				t.Fatalf("BackgroundCheckpointInterval = -1 (disabled), want profile default")
			}
			if got.BackgroundCheckpointIdleDuration != defaults.BackgroundCheckpointIdleDuration {
				t.Fatalf("BackgroundCheckpointIdleDuration = %v, want profile default %v", got.BackgroundCheckpointIdleDuration, defaults.BackgroundCheckpointIdleDuration)
			}
			if got.BackgroundCheckpointIdleDuration == -1 {
				t.Fatalf("BackgroundCheckpointIdleDuration = -1 (disabled), want profile default")
			}
			if got.BackgroundIndexVacuumInterval != defaults.BackgroundIndexVacuumInterval {
				t.Fatalf("BackgroundIndexVacuumInterval = %v, want profile default %v", got.BackgroundIndexVacuumInterval, defaults.BackgroundIndexVacuumInterval)
			}
			if got.BackgroundIndexVacuumInterval == 5*time.Minute {
				t.Fatalf("BackgroundIndexVacuumInterval = 5m (legacy override), want profile default")
			}
			if got.ValueLog.Generational.Policy != defaults.ValueLog.Generational.Policy {
				t.Fatalf("ValueLog.Generational.Policy = %v, want profile default %v", got.ValueLog.Generational.Policy, defaults.ValueLog.Generational.Policy)
			}
			if got.ValueLog.Generational.Policy == treedb.ValueLogGenerationOff {
				t.Fatalf("ValueLog.Generational.Policy = ValueLogGenerationOff, want profile default")
			}
			if !got.IndexOuterLeavesInValueLog {
				t.Fatalf("IndexOuterLeavesInValueLog = false, want true")
			}
			if got.ValueLog.PointerThreshold != 512 {
				t.Fatalf("ValueLog.PointerThreshold = %d, want 512", got.ValueLog.PointerThreshold)
			}
			if got.FlushThreshold != 64<<20 {
				t.Fatalf("FlushThreshold = %d, want %d (64 MiB)", got.FlushThreshold, 64<<20)
			}
		})
	}
}

func TestOpenTraceStore_EnablesTreeDBSelfMaintenance(t *testing.T) {
	opts := buildTraceStoreTreeDBOptions(treedb.ProfileCommandWALDurable, t.TempDir(), TraceStoreOptions{EnableBM25: true})
	if opts.BackgroundIndexVacuumInterval < 0 {
		t.Fatalf("traces BackgroundIndexVacuumInterval = %v, want >= 0 (enabled)", opts.BackgroundIndexVacuumInterval)
	}
	if opts.BackgroundStorageCompactionInterval < 0 {
		t.Fatalf("traces BackgroundStorageCompactionInterval = %v, want >= 0 (enabled)", opts.BackgroundStorageCompactionInterval)
	}

	_, closeDB, statsSnap, err := treedb.OpenBackendWithCachedLeafLogStats(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLogStats: %v", err)
	}
	defer func() {
		if err := closeDB(); err != nil {
			t.Errorf("closeDB: %v", err)
		}
	}()

	snap := statsSnap()
	// Since treedb#1396 (E3), default BackgroundIndexVacuumInterval == 0
	// coalesces index vacuum into unified bgStorageMaintainWorker instead of
	// spawning a standalone 30s bgIndexVacuumWorker ticker goroutine.
	if runtime.GOOS != "windows" && snap["treedb.bg_vacuum.enabled"] != "false" {
		t.Fatalf("treedb.bg_vacuum.enabled = %q, want %q (coalesced into bg_storage_compact)", snap["treedb.bg_vacuum.enabled"], "false")
	}
	if snap["treedb.bg_storage_compact.enabled"] != "true" {
		t.Fatalf("treedb.bg_storage_compact.enabled = %q, want %q", snap["treedb.bg_storage_compact.enabled"], "true")
	}

	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{EnableBM25: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer func() { _ = ts.Close() }()

	bgStats := store.ExtractBGCompactStats(ts.backend)
	if bgStats["treedb.bg_storage_compact.enabled"] != "true" {
		t.Fatalf("OpenTraceStore bg_storage_compact.enabled = %q, want %q", bgStats["treedb.bg_storage_compact.enabled"], "true")
	}
}

func TestOpenTraceStore_PreservesPersistedNoWALFast(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "legacy-nowal-traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore DisableColumnar: %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ts2, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("expected reopening persisted no_wal_fast traces-db to preserve profile, got: %v", err)
	}
	_ = ts2.Close()
}

func TestTraceStore_CompactIfNeeded_DoesNotBlockConcurrentWriteSpans(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{EnableBM25: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer func() { _ = ts.Close() }()

	now := time.Now().UTC()
	payload := strings.Repeat("trace-compaction-payload-", 48)
	for b := 0; b < 8; b++ {
		batch := make([]SpanRecord, 0, 32)
		for i := 0; i < 32; i++ {
			idx := b*32 + i
			age := 100 * 24 * time.Hour
			if idx%4 == 0 {
				age = time.Hour
			}
			batch = append(batch, SpanRecord{
				TraceID:    fmt.Sprintf("tr-%02d", b),
				SpanID:     fmt.Sprintf("sp-%03d", idx),
				StartNs:    now.Add(-age).UnixNano(),
				DurationMs: 12,
				Status:     "ok",
				InputText:  fmt.Sprintf("in-%d %s", idx, payload),
				OutputText: fmt.Sprintf("out-%d %s", idx, payload),
			})
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("WriteSpans batch %d: %v", b, err)
		}
		if err := ts.SyncDurable(); err != nil {
			t.Fatalf("SyncDurable batch %d: %v", b, err)
		}
	}
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatalf("Prune: %v", err)
	}

	// Deterministic proof: holding ts.writeMu.Lock() (simulating an active
	// WriteSpans/Prune writer) MUST NOT block CompactIfNeeded.
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	compactDone := make(chan error, 1)
	go func() {
		_, cErr := ts.CompactIfNeeded(ctx)
		compactDone <- cErr
	}()
	select {
	case cErr := <-compactDone:
		ts.unlockWrite()
		if cErr != nil {
			t.Fatalf("CompactIfNeeded while writeSem held failed: %v", cErr)
		}
	case <-time.After(10 * time.Second):
		ts.unlockWrite()
		t.Fatal("CompactIfNeeded deadlocked/blocked waiting on writeSem")
	}

	// Concurrent live WriteSpans + CompactIfNeeded under -race must complete
	// cleanly with zero errors or data races.
	stopWrite := make(chan struct{})
	var writeWG sync.WaitGroup
	var writeErr error
	writeWG.Add(1)
	go func() {
		defer writeWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopWrite:
				return
			default:
			}
			_, err := ts.WriteSpans(ctx, []SpanRecord{{
				TraceID:    "tr-concurrent",
				SpanID:     fmt.Sprintf("sp-live-%d", i),
				StartNs:    now.UnixNano(),
				DurationMs: 5,
				Status:     "ok",
				InputText:  "concurrent live span",
			}})
			if err != nil {
				writeErr = err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	for i := 0; i < 2; i++ {
		if _, err := ts.CompactIfNeeded(ctx); err != nil {
			close(stopWrite)
			writeWG.Wait()
			t.Fatalf("concurrent CompactIfNeeded #%d failed: %v", i, err)
		}
	}
	close(stopWrite)
	writeWG.Wait()
	if writeErr != nil {
		t.Fatalf("concurrent WriteSpans failed during CompactIfNeeded: %v", writeErr)
	}
}

func TestTraceStore_TreeDBAutoMaintenanceHookCompactsColumnPartsAndReducesDebt(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{
		EnableBM25:      true,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer func() { _ = ts.Close() }()

	base := time.Now().UTC().Add(-2 * time.Hour)
	// Exceed collections.DefaultTypedStorageCompactPartThreshold (16) so the
	// TreeDB StorageMaintenanceCoordinatorHook sees real insert-only part
	// compaction debt and merges parts automatically without daemon loops.
	for b := 0; b < 18; b++ {
		batch := make([]SpanRecord, 0, 4)
		for i := 0; i < 4; i++ {
			idx := b*4 + i
			batch = append(batch, SpanRecord{
				TraceID:      fmt.Sprintf("auto-trace-%02d", b),
				SpanID:       fmt.Sprintf("auto-span-%03d", idx),
				TenantID:     fmt.Sprintf("tenant-%d", idx%2),
				SessionID:    "sess-auto",
				AgentID:      "agent-auto",
				Client:       "codex",
				Repo:         "tree-db/treedb-repo-mcp",
				Model:        "gpt-5",
				Status:       "ok",
				StartNs:      base.Add(time.Duration(idx) * time.Second).UnixNano(),
				DurationMs:   15,
				InputTokens:  80,
				OutputTokens: 40,
				InputText:    fmt.Sprintf("auto hook input %d", idx),
				OutputText:   fmt.Sprintf("auto hook output %d", idx),
			})
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("WriteSpans batch %d: %v", b, err)
		}
		if err := ts.SyncDurable(); err != nil {
			t.Fatalf("SyncDurable batch %d: %v", b, err)
		}
	}

	planOpts := collections.CompactStorageOptions{
		Mode:                    backenddb.CompactStorageFull,
		AllowStaleAuditSnapshot: true,
	}
	planBefore, err := ts.manager.CompactStoragePlan(ctx, planOpts)
	if err != nil {
		t.Fatalf("CompactStoragePlan(before): %v", err)
	}
	if !planBefore.TypedStorage[ColSpans].RemainingPartCompactionDebt {
		t.Fatalf("expected typed-column part compaction debt before TreeDB auto-maintenance hook, got %+v", planBefore.TypedStorage[ColSpans])
	}

	coordPlan, err := ts.backend.PlanStorageMaintenanceCoordinatorHooks(ctx)
	if err != nil {
		t.Fatalf("PlanStorageMaintenanceCoordinatorHooks: %v", err)
	}
	if !coordPlan.StructuralDebt {
		t.Fatalf("expected TreeDB coordinator hook to detect trace typed-column StructuralDebt, got %+v", coordPlan)
	}

	didWork, err := ts.backend.RunStorageMaintenanceCoordinatorHooks(ctx)
	if err != nil {
		t.Fatalf("RunStorageMaintenanceCoordinatorHooks: %v", err)
	}
	if !didWork {
		t.Fatalf("expected TreeDB coordinator hook to compact trace column parts (didWork=false)")
	}

	planAfter, err := ts.manager.CompactStoragePlan(ctx, planOpts)
	if err != nil {
		t.Fatalf("CompactStoragePlan(after): %v", err)
	}
	if planAfter.TypedStorage[ColSpans].RemainingPartCompactionDebt {
		t.Fatalf("expected typed-column part compaction debt cleared by TreeDB auto-maintenance hook, got %+v", planAfter.TypedStorage[ColSpans])
	}

	rollups, err := ts.ComputeRollups(ctx, RollupQuery{
		Scope:         &SecurityContext{TenantID: "tenant-0"},
		ForceColumnar: true,
	})
	if err != nil {
		t.Fatalf("ComputeRollups after TreeDB auto-maintenance hook: %v", err)
	}
	if rollups.TotalSpans != 36 {
		t.Fatalf("expected 36 spans for tenant-0 after TreeDB auto-maintenance hook, got %d", rollups.TotalSpans)
	}
}
