package store

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
)

func TestBuildRWTreeDBOptionsBackgroundIndexVacuumInterval(t *testing.T) {
	for _, profile := range []treedb.Profile{treedb.ProfileCommandWALDurable, treedb.ProfileNoWALFast} {
		dbDir := t.TempDir()
		defaults := treedb.OptionsForSemantic(profile, dbDir)
		daemonOpts := buildRWTreeDBOptions(profile, dbDir, false, true, false)
		if daemonOpts.BackgroundCheckpointInterval != defaults.BackgroundCheckpointInterval {
			t.Fatalf("%s daemon BackgroundCheckpointInterval = %v, want profile default %v", profile, daemonOpts.BackgroundCheckpointInterval, defaults.BackgroundCheckpointInterval)
		}
		if daemonOpts.BackgroundCheckpointInterval == -1 {
			t.Fatalf("%s daemon BackgroundCheckpointInterval = -1 (disabled), want profile default", profile)
		}
		if daemonOpts.BackgroundCheckpointIdleDuration != defaults.BackgroundCheckpointIdleDuration {
			t.Fatalf("%s daemon BackgroundCheckpointIdleDuration = %v, want profile default %v", profile, daemonOpts.BackgroundCheckpointIdleDuration, defaults.BackgroundCheckpointIdleDuration)
		}
		if daemonOpts.BackgroundCheckpointIdleDuration == -1 {
			t.Fatalf("%s daemon BackgroundCheckpointIdleDuration = -1 (disabled), want profile default", profile)
		}
		if daemonOpts.BackgroundIndexVacuumInterval != defaults.BackgroundIndexVacuumInterval {
			t.Fatalf("%s daemon BackgroundIndexVacuumInterval = %v, want profile default %v", profile, daemonOpts.BackgroundIndexVacuumInterval, defaults.BackgroundIndexVacuumInterval)
		}
		if daemonOpts.BackgroundIndexVacuumInterval == 5*time.Minute {
			t.Fatalf("%s daemon BackgroundIndexVacuumInterval = 5m (legacy override), want profile default", profile)
		}
		if daemonOpts.BackgroundStorageCompactionInterval != defaults.BackgroundStorageCompactionInterval {
			t.Fatalf("%s daemon BackgroundStorageCompactionInterval = %v, want profile default %v", profile, daemonOpts.BackgroundStorageCompactionInterval, defaults.BackgroundStorageCompactionInterval)
		}
		if daemonOpts.ValueLog.Generational.Policy != defaults.ValueLog.Generational.Policy {
			t.Fatalf("%s daemon ValueLog.Generational.Policy = %v, want profile default %v", profile, daemonOpts.ValueLog.Generational.Policy, defaults.ValueLog.Generational.Policy)
		}
		if daemonOpts.ValueLog.Generational.Policy == treedb.ValueLogGenerationOff {
			t.Fatalf("%s daemon ValueLog.Generational.Policy = ValueLogGenerationOff, want profile default", profile)
		}
	}

	oneShotOpts := buildRWTreeDBOptions(treedb.ProfileCommandWALDurable, t.TempDir(), false, false, false)
	if oneShotOpts.BackgroundIndexVacuumInterval != -1 {
		t.Fatalf("one-shot RW BackgroundIndexVacuumInterval = %v, want -1", oneShotOpts.BackgroundIndexVacuumInterval)
	}

	bulkOpts := buildRWTreeDBOptions(treedb.ProfileCommandWALDurable, t.TempDir(), true, true, false)
	if bulkOpts.BackgroundIndexVacuumInterval != -1 {
		t.Fatalf("bulkSync BackgroundIndexVacuumInterval = %v, want -1", bulkOpts.BackgroundIndexVacuumInterval)
	}
	if bulkOpts.BackgroundStorageCompactionInterval != -1 {
		t.Fatalf("bulkSync BackgroundStorageCompactionInterval = %v, want -1", bulkOpts.BackgroundStorageCompactionInterval)
	}

	lowMemDir := t.TempDir()
	lowMemDefaults := treedb.OptionsForSemantic(treedb.ProfileCommandWALDurable, lowMemDir)
	lowMemOpts := buildRWTreeDBOptions(treedb.ProfileCommandWALDurable, lowMemDir, false, true, true)
	if lowMemOpts.BackgroundIndexVacuumInterval != lowMemDefaults.BackgroundIndexVacuumInterval {
		t.Fatalf("lowMemoryCache daemon BackgroundIndexVacuumInterval = %v, want profile default %v", lowMemOpts.BackgroundIndexVacuumInterval, lowMemDefaults.BackgroundIndexVacuumInterval)
	}
	if lowMemOpts.BackgroundStorageCompactionInterval != lowMemDefaults.BackgroundStorageCompactionInterval {
		t.Fatalf("lowMemoryCache daemon BackgroundStorageCompactionInterval = %v, want profile default %v", lowMemOpts.BackgroundStorageCompactionInterval, lowMemDefaults.BackgroundStorageCompactionInterval)
	}
	if lowMemOpts.LeafPageReadCacheEntries != 8192 ||
		lowMemOpts.ValueLog.GroupedFrameCacheEntries != 1024 ||
		lowMemOpts.ValueLog.GroupedFrameCacheMaxBytes != 16<<20 {
		t.Fatalf("lowMemoryCache options = (leaf=%d, frameEntries=%d, frameMaxBytes=%d), want (8192, 1024, %d)",
			lowMemOpts.LeafPageReadCacheEntries,
			lowMemOpts.ValueLog.GroupedFrameCacheEntries,
			lowMemOpts.ValueLog.GroupedFrameCacheMaxBytes,
			16<<20)
	}
}

func TestCommandWALMaintainTextIndexesWithActiveBackgroundIndexVacuum(t *testing.T) {
	dir := t.TempDir()
	opts := buildRWTreeDBOptions(treedb.ProfileCommandWALDurable, dir, false, true, false)
	// Use an aggressive interval so BackgroundIndexVacuum actively ticks and
	// overlaps with text_v2 rewrites and compaction under -race.
	opts.BackgroundIndexVacuumInterval = 25 * time.Millisecond

	backend, closeDB, statsSnap, err := treedb.OpenBackendWithCachedLeafLogStats(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLogStats: %v", err)
	}
	defer func() {
		if err := closeDB(); err != nil {
			t.Errorf("closeDB: %v", err)
		}
	}()

	if got := statsSnap()["treedb.bg_vacuum.enabled"]; got != "true" {
		t.Fatalf("treedb.bg_vacuum.enabled = %q, want %q", got, "true")
	}
	if got := statsSnap()["treedb.bg_storage_compact.enabled"]; got != "true" {
		t.Fatalf("treedb.bg_storage_compact.enabled = %q, want %q", got, "true")
	}

	mgr := collections.NewCollectionManager(backend)
	defer func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("mgr.Close: %v", err)
		}
	}()

	meta := &collections.CollectionMeta{
		Name: "docs",
		TextIndexes: []collections.TextIndexDefinition{{
			Name:    "lexical",
			Version: collections.TextIndexVersionV2,
			Fields:  []collections.TextIndexField{{Field: "body"}},
		}},
	}
	if _, err := mgr.CreateCollection(meta); err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err := mgr.OpenCollection("docs")
	if err != nil {
		t.Fatalf("OpenCollection: %v", err)
	}

	const docsN = 64
	ids := make([][]byte, docsN)
	docs := make([][]byte, docsN)
	for i := range ids {
		ids[i] = []byte(fmt.Sprintf("doc-%04d", i))
		docs[i] = []byte(fmt.Sprintf(`{"body":"alpha beta vacuum token%d"}`, i%8))
	}
	if _, err := col.InsertBatch(ids, docs); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	for round := 0; round < 3; round++ {
		for i := 0; i < 8; i++ {
			if _, _, err := col.Update(ids[i], func([]byte) ([]byte, bool, error) {
				return []byte(fmt.Sprintf(`{"body":"updated round %d vacuum safety"}`, round)), true, nil
			}); err != nil {
				t.Fatalf("round %d Update(%d): %v", round, i, err)
			}
		}
		stats, err := col.MaintainTextIndexes(context.Background(), collections.TextIndexMaintenanceOptions{
			Force:                true,
			RunStorageCompaction: true,
		})
		if err != nil {
			t.Fatalf("round %d MaintainTextIndexes failed under active BackgroundIndexVacuum: %v (CheckCommandWALPublishReady=%v)",
				round, err, backend.CheckCommandWALPublishReady())
		}
		if stats.IndexesRewritten != 1 {
			t.Fatalf("round %d IndexesRewritten=%d, want 1", round, stats.IndexesRewritten)
		}
		if err := backend.CheckCommandWALPublishReady(); err != nil {
			t.Fatalf("round %d CheckCommandWALPublishReady poisoned: %v", round, err)
		}
	}

	// Prove the background index vacuum worker actually ticked and executed
	// trigger probes (fails if the worker is disabled or never started).
	deadline := time.Now().Add(2 * time.Second)
	var bgRuns, bgProbes int64
	for time.Now().Before(deadline) {
		st := statsSnap()
		bgRuns, _ = strconv.ParseInt(st["treedb.bg_vacuum.runs"], 10, 64)
		bgProbes, _ = strconv.ParseInt(st["treedb.bg_vacuum.trigger_probes"], 10, 64)
		if bgRuns > 0 && bgProbes > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if bgRuns == 0 || bgProbes == 0 {
		t.Fatalf("expected active background index vacuum worker activity, got runs=%d trigger_probes=%d", bgRuns, bgProbes)
	}

	// Verify subsequent writes succeed on the same live handle.
	if _, err := col.InsertBatch([][]byte{[]byte("doc-after")}, [][]byte{[]byte(`{"body":"post vacuum write ok"}`)}); err != nil {
		t.Fatalf("InsertBatch after maintenance: %v", err)
	}
}
