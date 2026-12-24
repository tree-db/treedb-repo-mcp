package telemetry

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestStorageHygiene_DetectsOrphanedDirsAndSegmentBloat(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Open control-db and a mounted repo Store.
	controlDir := filepath.Join(tmp, "control-db")
	cs, err := OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	repoDataDir := filepath.Join(tmp, "repo-alpha-data")
	repoStore, err := store.Open(config.Config{
		DataDir:       repoDataDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer repoStore.Close()

	// Clean DBs should emit zero storage warnings.
	cleanCtrl := cs.InspectStorageHygiene(ctx)
	cleanRepo := InspectStoreStorageHygiene(ctx, "org/alpha", repoStore)
	cleanAgg := AggregateStorageHygiene(cleanCtrl, cleanRepo)
	if cleanAgg.WarningCount != 0 || len(cleanAgg.Warnings) != 0 {
		t.Fatalf("expected 0 warnings on clean DBs, got %+v", cleanAgg.Warnings)
	}

	// 2. Inject synthetic orphaned legacy/backup dirs and > 64 dummy .tca files.
	ctrlOrphan := filepath.Join(controlDir, "db", "maindb")
	if err := os.MkdirAll(ctrlOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	ctrlOrphanPayload := make([]byte, 4096)
	if err := os.WriteFile(filepath.Join(ctrlOrphan, "index.db"), ctrlOrphanPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	repoBackupOrphan := filepath.Join(repoDataDir, "treedb.bak.20261202")
	if err := os.MkdirAll(repoBackupOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	repoBackupPayload := make([]byte, 8192)
	if err := os.WriteFile(filepath.Join(repoBackupOrphan, "stale.bin"), repoBackupPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	repoDictOrphan := filepath.Join(repoStore.Config().DBDir(), "dictdb")
	if err := os.MkdirAll(repoDictOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDictOrphan, "dict.bin"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	segDir := filepath.Join(repoStore.Config().DBDir(), "column_assets", "repo_chunks", "column-assets", "assets", "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantSegs := StorageWarnColumnAssetSegmentFiles + 6
	for i := 0; i < wantSegs; i++ {
		name := filepath.Join(segDir, fmt.Sprintf("seg_%04d.tca", i))
		if err := os.WriteFile(name, []byte("dummy-tca-segment"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Re-inspect and assert structured warnings and exact paths/byte sizes.
	ctrlRep := cs.InspectStorageHygiene(ctx)
	repoRep := InspectStoreStorageHygiene(ctx, "org/alpha", repoStore)
	agg := AggregateStorageHygiene(ctrlRep, repoRep)

	if len(ctrlRep.OrphanedDirs) != 1 || ctrlRep.OrphanedDirs[0].Path != ctrlOrphan || ctrlRep.OrphanedDirs[0].SizeBytes != 4096 {
		t.Fatalf("unexpected control-db orphaned dirs: %+v", ctrlRep.OrphanedDirs)
	}
	if repoRep.ColumnAssetSegmentFiles != wantSegs {
		t.Fatalf("expected %d column_assets segment files, got %d", wantSegs, repoRep.ColumnAssetSegmentFiles)
	}
	if len(repoRep.OrphanedDirs) != 2 {
		t.Fatalf("expected 2 orphaned dirs in repo DB (treedb.bak.20261202 + dictdb), got %+v", repoRep.OrphanedDirs)
	}

	foundCtrlOrphan := false
	foundRepoBackup := false
	foundRepoDict := false
	foundSegWarn := false
	for _, w := range agg.Warnings {
		switch {
		case w.Target == "control-db" && w.Kind == "orphaned_dir" && w.Path == ctrlOrphan && w.Bytes == 4096:
			foundCtrlOrphan = true
		case w.Target == "org/alpha" && w.Kind == "orphaned_dir" && w.Path == repoBackupOrphan && w.Bytes == 8192:
			foundRepoBackup = true
		case w.Target == "org/alpha" && w.Kind == "orphaned_dir" && w.Path == repoDictOrphan && w.Bytes == 2048:
			foundRepoDict = true
		case w.Target == "org/alpha" && w.Kind == "column_asset_segments" && w.Count == wantSegs:
			foundSegWarn = true
		}
	}
	if !foundCtrlOrphan || !foundRepoBackup || !foundRepoDict || !foundSegWarn {
		t.Fatalf("missing expected storage warnings (ctrlOrphan=%v repoBackup=%v repoDict=%v segWarn=%v); warnings=%+v",
			foundCtrlOrphan, foundRepoBackup, foundRepoDict, foundSegWarn, agg.Warnings)
	}
	if agg.TotalOrphanedBytes != 4096+8192+2048 {
		t.Fatalf("TotalOrphanedBytes = %d, want %d", agg.TotalOrphanedBytes, 4096+8192+2048)
	}
}

func TestStorageHygiene_ThresholdsForHNSWPinningAndCompactDebt(t *testing.T) {
	db := DBStorageHygiene{
		Target:                    "snissn/large-repo",
		DBDir:                     "/tmp/large-repo/treedb",
		IndexDBBytes:              10 << 20,
		LeafLogBytes:              40 << 20,
		ValueLogBytes:             2 << 20,
		ColumnAssetsBytes:         200 << 20,
		ColumnAssetSegmentFiles:   12,
		ReclaimableColumnSegments: 4,
		ReclaimableColumnBytes:    80 << 20, // >= 64 MiB -> warn
		CompactReclaimableBytes:   40 << 20, // >= 32 MiB and ratio 52/12 = 4.33x > 3x -> warn
	}
	evaluateDBStorageWarnings(&db)

	var gotColGC, gotCompact bool
	for _, w := range db.Warnings {
		if w.Kind == "column_asset_gc_reclaimable" && w.Bytes == 80<<20 && w.Count == 4 {
			gotColGC = true
		}
		if w.Kind == "compact_storage_debt" && w.Bytes == 40<<20 && w.Ratio > 3.0 {
			gotCompact = true
		}
	}
	if !gotColGC || !gotCompact {
		t.Fatalf("expected both column_asset_gc_reclaimable and compact_storage_debt warnings, got %+v", db.Warnings)
	}

	// Test ratio-only trigger (< 32 MiB debt, but > 3x bloat ratio on >= 1 MiB dead).
	ratioDB := DBStorageHygiene{
		Target:                  "control-db",
		DBDir:                   "/tmp/control-db/db",
		IndexDBBytes:            2 << 20,
		LeafLogBytes:            18 << 20,
		ValueLogBytes:           0,
		CompactReclaimableBytes: 15 << 20, // live=5 MiB, total=20 MiB -> 4.0x > 3x
	}
	evaluateDBStorageWarnings(&ratioDB)
	if len(ratioDB.Warnings) != 1 || ratioDB.Warnings[0].Kind != "compact_storage_debt" || ratioDB.CompactBloatRatio < 3.9 {
		t.Fatalf("expected compact_storage_debt warning from >3x bloat ratio, got warnings=%+v ratio=%.2f", ratioDB.Warnings, ratioDB.CompactBloatRatio)
	}
	if ratioDB.Warnings[0].ObservedAt == "" {
		t.Fatalf("expected ObservedAt timestamp to be populated on storage warning")
	}

	// Healthy multi-GB DB with low proportional bloat (1.18x) and < 512 MiB debt
	// should NOT emit a chatty compact_storage_debt warning.
	healthyLargeDB := DBStorageHygiene{
		Target:                  "snissn/physics",
		DBDir:                   "/tmp/physics/treedb",
		IndexDBBytes:            100 << 20,
		LeafLogBytes:            900 << 20,
		ValueLogBytes:           50 << 20,
		CompactReclaimableBytes: 158 << 20, // 1050/(1050-158) = 1.18x < 1.35x and < 512 MiB
	}
	evaluateDBStorageWarnings(&healthyLargeDB)
	if len(healthyLargeDB.Warnings) != 0 {
		t.Fatalf("expected 0 warnings for healthy 1.18x multi-GB DB, got %+v", healthyLargeDB.Warnings)
	}

	// Absolute >= 512 MiB debt still warns even if proportional bloat is low.
	absDebtDB := DBStorageHygiene{
		Target:                  "snissn/huge",
		DBDir:                   "/tmp/huge/treedb",
		IndexDBBytes:            400 << 20,
		LeafLogBytes:            4000 << 20,
		CompactReclaimableBytes: 600 << 20, // >= 512 MiB
	}
	evaluateDBStorageWarnings(&absDebtDB)
	if len(absDebtDB.Warnings) != 1 || absDebtDB.Warnings[0].Kind != "compact_storage_debt" {
		t.Fatalf("expected compact_storage_debt warning for >=512 MiB debt, got %+v", absDebtDB.Warnings)
	}
}

func TestStorageHygiene_TypedStoragePartThresholdMatchesTreeDBDefault(t *testing.T) {
	def := collections.DefaultTypedStorageCompactPartThreshold
	if def <= 0 {
		t.Fatalf("DefaultTypedStorageCompactPartThreshold = %d, want > 0", def)
	}

	atThreshold := DBStorageHygiene{
		Target: "tree-db/treedb",
		DBDir:  "/tmp/treedb",
		TypedStorageDebt: map[string]collections.TypedStorageCompactionStats{
			"gh_comments": {
				Enabled:                     true,
				LivePartsBefore:             def,
				MutationPartsBefore:         def,
				RemainingPartCompactionDebt: true,
			},
		},
	}
	evaluateDBStorageWarnings(&atThreshold)
	if len(atThreshold.Warnings) != 0 {
		t.Fatalf("expected 0 warnings at TreeDB threshold %d, got %+v", def, atThreshold.Warnings)
	}

	aboveLive := DBStorageHygiene{
		Target: "tree-db/treedb",
		DBDir:  "/tmp/treedb",
		TypedStorageDebt: map[string]collections.TypedStorageCompactionStats{
			"gh_comments": {
				Enabled:                     true,
				LivePartsBefore:             def + 1,
				MutationPartsBefore:         3,
				RemainingPartCompactionDebt: true,
			},
		},
	}
	evaluateDBStorageWarnings(&aboveLive)
	if len(aboveLive.Warnings) != 1 || aboveLive.Warnings[0].Kind != "typed_storage_part_fragmentation" {
		t.Fatalf("expected typed_storage_part_fragmentation warning above live threshold %d, got %+v", def, aboveLive.Warnings)
	}

	aboveMut := DBStorageHygiene{
		Target: "tree-db/treedb",
		DBDir:  "/tmp/treedb",
		TypedStorageDebt: map[string]collections.TypedStorageCompactionStats{
			"gh_items": {
				Enabled:                     true,
				LivePartsBefore:             def,
				MutationPartsBefore:         def + 1,
				RemainingPartCompactionDebt: true,
			},
		},
	}
	evaluateDBStorageWarnings(&aboveMut)
	if len(aboveMut.Warnings) != 1 || aboveMut.Warnings[0].Kind != "typed_storage_part_fragmentation" {
		t.Fatalf("expected typed_storage_part_fragmentation warning above mutation threshold %d, got %+v", def, aboveMut.Warnings)
	}
}

func TestStorageHygiene_LiveNestedMainDBLayout(t *testing.T) {
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "legacy-repo")
	dbDir := filepath.Join(rootDir, "treedb")
	mainDB := filepath.Join(dbDir, "maindb")
	dictDB := filepath.Join(dbDir, "dictdb")

	for _, d := range []string{
		filepath.Join(mainDB, "leaf_vlog"),
		filepath.Join(mainDB, "value_vlog"),
		dictDB,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mainDB, "index.db"), make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDB, "leaf_vlog", "0001.log"), make([]byte, 16384), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDB, "value_vlog", "0001.log"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dictDB, "index.db"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}

	// Backup dir inside live nested layout must still be detected as orphaned.
	bakDir := filepath.Join(rootDir, "treedb.bak.1")
	if err := os.MkdirAll(bakDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, "old.bin"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	nested := InspectDirStorageHygiene("org/legacy", rootDir, dbDir)
	if nested.IndexDBBytes != 8192+1024 || nested.LeafLogBytes != 16384 || nested.ValueLogBytes != 4096 {
		t.Fatalf("expected live nested layout byte breakdown (idx=9216 leaf=16384 vlog=4096), got idx=%d leaf=%d vlog=%d",
			nested.IndexDBBytes, nested.LeafLogBytes, nested.ValueLogBytes)
	}
	if len(nested.OrphanedDirs) != 1 || nested.OrphanedDirs[0].Path != bakDir {
		t.Fatalf("expected only treedb.bak.1 to be orphaned in live nested layout (not live maindb/dictdb), got %+v", nested.OrphanedDirs)
	}

	// Once a flat root index.db exists, maindb/ and dictdb/ become orphaned legacy dirs.
	if err := os.WriteFile(filepath.Join(dbDir, "index.db"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	flat := InspectDirStorageHygiene("org/legacy", rootDir, dbDir)
	if flat.IndexDBBytes != 4096 || flat.LeafLogBytes != 0 || flat.ValueLogBytes != 0 {
		t.Fatalf("expected flat layout to report only root index.db (4096) and not count orphaned maindb, got idx=%d leaf=%d vlog=%d",
			flat.IndexDBBytes, flat.LeafLogBytes, flat.ValueLogBytes)
	}
	if len(flat.OrphanedDirs) != 3 {
		t.Fatalf("expected 3 orphaned dirs (treedb.bak.1, maindb, dictdb) once flat index.db exists, got %+v", flat.OrphanedDirs)
	}
}

func TestStorageHygiene_ContextCancellationAbortsWalk(t *testing.T) {
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "cancel-repo")
	dbDir := filepath.Join(rootDir, "treedb")
	if err := os.MkdirAll(filepath.Join(dbDir, "leaf_vlog"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "index.db"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(rootDir, "treedb.bak.1")
	if err := os.MkdirAll(bakDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, "stale.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := store.ScanDBDirStorageUsageContext(canceledCtx, dbDir); err == nil {
		t.Fatalf("expected ScanDBDirStorageUsageContext to return context error on canceled ctx")
	}
	if _, err := scanOrphanedDirsForDB(canceledCtx, rootDir, dbDir); err == nil {
		t.Fatalf("expected scanOrphanedDirsForDB to return context error on canceled ctx")
	}
	rep := InspectDirStorageHygieneContext(canceledCtx, "org/cancel", rootDir, dbDir)
	if len(rep.Errors) == 0 {
		t.Fatalf("expected InspectDirStorageHygieneContext to record cancellation error, got %+v", rep)
	}
}

func TestControlStore_InspectStorageHygienePropagatesLeafPackUnsupported(t *testing.T) {
	ctx := context.Background()
	cs, err := OpenControlStore(filepath.Join(t.TempDir(), "control"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	cs.leafPackUnsupported.Store(true)
	rep := cs.InspectStorageHygiene(ctx)
	if !rep.LeafPackUnsupported {
		t.Fatalf("expected ControlStore.InspectStorageHygiene to propagate LeafPackUnsupported=true")
	}
	wantReclaimable := store.CompactStorageDebtBytes(rep.CompactDebt)
	if rep.CompactDebt.LeafPackBytes > 0 {
		wantReclaimable -= rep.CompactDebt.LeafPackBytes
		if wantReclaimable < 0 {
			wantReclaimable = 0
		}
	}
	if rep.CompactReclaimableBytes != wantReclaimable {
		t.Fatalf("CompactReclaimableBytes=%d, want %d (debt=%+v)", rep.CompactReclaimableBytes, wantReclaimable, rep.CompactDebt)
	}
}

func TestEvaluateDBStorageWarnings_CriticalOnIncompleteColumnReachability(t *testing.T) {
	db := DBStorageHygiene{
		Target:                       "snissn/gomap",
		DBDir:                        "/tmp/gomap/treedb",
		UnknownColumnSegments:        1,
		IncompleteColumnReachability: 1,
	}
	evaluateDBStorageWarnings(&db)
	found := false
	for _, w := range db.Warnings {
		if w.Kind == "column_reachability_incomplete" {
			found = true
			if w.Severity != "critical" {
				t.Fatalf("expected severity=critical, got %q", w.Severity)
			}
			if w.Count != 1 {
				t.Fatalf("expected count=1, got %d", w.Count)
			}
		}
	}
	if !found {
		t.Fatalf("expected column_reachability_incomplete warning, got %+v", db.Warnings)
	}
}

func TestEvaluateDBStorageWarnings_ColumnReachabilityIncludesCollectionAndSegmentDetails(t *testing.T) {
	// Case 1: unknown segment with full path and FileID-only fallback, sorted by collection.
	db := DBStorageHygiene{
		Target:                       "tree-db/treedb",
		DBDir:                        "/tmp/treedb/treedb",
		UnknownColumnSegments:        2,
		IncompleteColumnReachability: 2,
		IncompleteColumnDetails: []store.IncompleteColumnReachabilityDetail{
			{
				Collection:      "gh_items",
				UnknownSegments: 1,
				Segments: []store.UnknownColumnSegmentInfo{
					{FileID: 7, UnknownBytes: 128},
				},
			},
			{
				Collection:      "agent_memories",
				UnknownSegments: 1,
				Segments: []store.UnknownColumnSegmentInfo{
					{FileID: 1, Path: "/tmp/treedb/treedb/column_assets/segment-000001.tca", UnknownBytes: 64},
				},
			},
		},
	}
	evaluateDBStorageWarnings(&db)
	var msg string
	for _, w := range db.Warnings {
		if w.Kind == "column_reachability_incomplete" {
			msg = w.Message
		}
	}
	wantSub := "[agent_memories: /tmp/treedb/treedb/column_assets/segment-000001.tca; gh_items: id=7]"
	if !strings.Contains(msg, wantSub) {
		t.Fatalf("warning message %q missing expected detail %q", msg, wantSub)
	}

	// Case 2: truncation when > 8 unknown segments exist in one collection.
	segs := make([]store.UnknownColumnSegmentInfo, 10)
	for i := range segs {
		segs[i] = store.UnknownColumnSegmentInfo{FileID: uint32(i + 1)}
	}
	dbMany := DBStorageHygiene{
		Target:                       "tree-db/many",
		DBDir:                        "/tmp/many/treedb",
		UnknownColumnSegments:        10,
		IncompleteColumnReachability: 1,
		IncompleteColumnDetails: []store.IncompleteColumnReachabilityDetail{
			{Collection: "repo_chunks", UnknownSegments: 10, Segments: segs},
		},
	}
	evaluateDBStorageWarnings(&dbMany)
	msg = ""
	for _, w := range dbMany.Warnings {
		if w.Kind == "column_reachability_incomplete" {
			msg = w.Message
		}
	}
	if !strings.Contains(msg, "repo_chunks:") || !strings.Contains(msg, "+2 more") {
		t.Fatalf("expected truncated detail for 10 segments, got %q", msg)
	}

	// Case 3: incomplete reachability without unknown segments still names collection.
	snap := store.StorageHygieneSnapshot{
		DataDir:                      t.TempDir(),
		DBDir:                        filepath.Join(t.TempDir(), "db"),
		IncompleteColumnReachability: 1,
		IncompleteColumnDetails: []store.IncompleteColumnReachabilityDetail{
			{Collection: "gh_comments"},
		},
	}
	rep := InspectStorageHygieneSnapshot(context.Background(), "org/repo", snap)
	msg = ""
	for _, w := range rep.Warnings {
		if w.Kind == "column_reachability_incomplete" {
			msg = w.Message
		}
	}
	if !strings.Contains(msg, "[gh_comments]") {
		t.Fatalf("expected collection name propagated via InspectStorageHygieneSnapshot, got %q", msg)
	}
}

func TestInspectStorageHygieneSnapshot_PreservesScanErrorAndPartialSizes(t *testing.T) {
	tmp := t.TempDir()
	snap := store.StorageHygieneSnapshot{
		DataDir:       tmp,
		DBDir:         filepath.Join(tmp, "db"),
		TotalBytes:    12345,
		IndexDBBytes:  4096,
		ValueLogBytes: 8249,
		ScanError:     "permission denied reading subdir",
	}
	rep := InspectStorageHygieneSnapshot(context.Background(), "traces-db", snap)
	if rep.TotalBytes != 12345 || rep.IndexDBBytes != 4096 || rep.ValueLogBytes != 8249 {
		t.Fatalf("partial sizes not preserved: %+v", rep)
	}
	found := false
	for _, e := range rep.Errors {
		if strings.Contains(e, "dir_scan:") && strings.Contains(e, "permission denied reading subdir") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected ScanError propagated into DBStorageHygiene.Errors, got %+v", rep.Errors)
	}
}

func TestParseBackgroundCompactionStats(t *testing.T) {
	// 1. Absent / nil stats map -> nil
	if got := ParseBackgroundCompactionStats(nil); got != nil {
		t.Fatalf("expected nil for nil stats map, got %+v", got)
	}
	if got := ParseBackgroundCompactionStats(map[string]string{"unrelated.key": "1"}); got != nil {
		t.Fatalf("expected nil when enabled key is absent, got %+v", got)
	}

	// 2. Enabled with runs, compactions, and timestamps
	enabled := ParseBackgroundCompactionStats(map[string]string{
		"treedb.bg_storage_compact.enabled":           "true",
		"treedb.bg_storage_compact.interval_ms":       "900000",
		"treedb.bg_storage_compact.runs":              "12",
		"treedb.bg_storage_compact.compactions":       "3",
		"treedb.bg_storage_compact.last_run_unix":     "1765000000",
		"treedb.bg_storage_compact.last_compact_unix": "1764999100",
	})
	if enabled == nil {
		t.Fatalf("expected non-nil BackgroundCompactionStats")
	}
	if !enabled.Enabled || enabled.IntervalMS != 900000 || enabled.Runs != 12 || enabled.Compactions != 3 ||
		enabled.LastRunUnix != 1765000000 || enabled.LastCompactUnix != 1764999100 || enabled.LastErr != "" {
		t.Fatalf("unexpected enabled stats: %+v", enabled)
	}

	// 3. Disabled (e.g. read-only / opt-out)
	disabled := ParseBackgroundCompactionStats(map[string]string{
		"treedb.bg_storage_compact.enabled":     "false",
		"treedb.bg_storage_compact.interval_ms": "0",
		"treedb.bg_storage_compact.runs":        "0",
		"treedb.bg_storage_compact.compactions": "0",
	})
	if disabled == nil || disabled.Enabled || disabled.IntervalMS != 0 || disabled.LastErr != "" {
		t.Fatalf("unexpected disabled stats: %+v", disabled)
	}

	// 4. With last_err
	withErr := ParseBackgroundCompactionStats(map[string]string{
		"treedb.bg_storage_compact.enabled":     "true",
		"treedb.bg_storage_compact.interval_ms": "60000",
		"treedb.bg_storage_compact.runs":        "4",
		"treedb.bg_storage_compact.compactions": "1",
		"treedb.bg_storage_compact.last_err":    "disk full during compact",
	})
	if withErr == nil || !withErr.Enabled || withErr.LastErr != "disk full during compact" {
		t.Fatalf("unexpected error stats: %+v", withErr)
	}
}

func TestStorageHygiene_LiveBackgroundCompactionStats(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	cs, err := OpenControlStore(filepath.Join(tmp, "control-db"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	ctrlRep := cs.InspectStorageHygiene(ctx)
	if ctrlRep.BackgroundCompaction == nil {
		t.Fatalf("expected ControlStore.InspectStorageHygiene to populate BackgroundCompaction")
	}
	if !ctrlRep.BackgroundCompaction.Enabled {
		t.Fatalf("expected ControlStore BackgroundCompaction.Enabled=true, got %+v", ctrlRep.BackgroundCompaction)
	}
	if ctrlRep.BackgroundCompaction.IntervalMS <= 0 {
		t.Fatalf("expected ControlStore BackgroundCompaction.IntervalMS > 0, got %+v", ctrlRep.BackgroundCompaction)
	}

	repoStore, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "repo-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer repoStore.Close()

	repoRep := InspectStoreStorageHygiene(ctx, "org/live", repoStore)
	if repoRep.BackgroundCompaction == nil {
		t.Fatalf("expected InspectStoreStorageHygiene to populate BackgroundCompaction")
	}
	if !repoRep.BackgroundCompaction.Enabled {
		t.Fatalf("expected repoStore BackgroundCompaction.Enabled=true, got %+v", repoRep.BackgroundCompaction)
	}
	if repoRep.BackgroundCompaction.IntervalMS <= 0 {
		t.Fatalf("expected repoStore BackgroundCompaction.IntervalMS > 0, got %+v", repoRep.BackgroundCompaction)
	}
}

func TestInspectStorageHygieneSnapshot_PreservesDiskUsageAndWarnsOnPlanTimeout(t *testing.T) {
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	tmp := t.TempDir()
	snap := store.StorageHygieneSnapshot{
		DataDir:          tmp,
		DBDir:            filepath.Join(tmp, "db"),
		TotalBytes:       305 << 30,
		IndexDBBytes:     206 << 30,
		LeafLogBytes:     97 << 30,
		ValueLogBytes:    2 << 30,
		CompactPlanError: context.DeadlineExceeded.Error(),
		BGCompactStats: map[string]string{
			"treedb.bg_storage_compact.enabled":     "true",
			"treedb.bg_storage_compact.interval_ms": "600000",
		},
	}

	// When the snapshot itself had a CompactStoragePlan timeout but the caller's
	// orphan-scan context is still live, disk usage is preserved, orphan scanning
	// completes cleanly without an orphan_scan error, and compact_plan_error fires.
	gotLive := InspectStorageHygieneSnapshot(context.Background(), "traces-db", snap)
	if gotLive.TotalBytes != snap.TotalBytes || gotLive.IndexDBBytes != snap.IndexDBBytes || gotLive.LeafLogBytes != snap.LeafLogBytes || gotLive.ValueLogBytes != snap.ValueLogBytes {
		t.Fatalf("expected disk sizes preserved on plan timeout, got %+v", gotLive)
	}
	if gotLive.BackgroundCompaction == nil || !gotLive.BackgroundCompaction.Enabled {
		t.Fatalf("expected BackgroundCompaction preserved on plan timeout, got %+v", gotLive.BackgroundCompaction)
	}
	for _, errMsg := range gotLive.Errors {
		if strings.HasPrefix(errMsg, "orphan_scan:") {
			t.Fatalf("unexpected orphan_scan error with live context: %+v", gotLive.Errors)
		}
	}
	foundWarn := false
	for _, w := range gotLive.Warnings {
		if w.Kind == "compact_plan_error" && w.Bytes == snap.TotalBytes {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("expected compact_plan_error warning for large DB with plan timeout, got warnings=%+v errors=%+v", gotLive.Warnings, gotLive.Errors)
	}

	// If the caller's context is already expired, InspectStorageHygieneSnapshot
	// must record an orphan_scan error rather than silently omitting orphan dirs,
	// and must NOT emit compact_plan_error when CompactPlanError is empty.
	cleanPlanSnap := snap
	cleanPlanSnap.CompactPlanError = ""
	gotClean := InspectStorageHygieneSnapshot(expiredCtx, "traces-db", cleanPlanSnap)
	foundOrphanErr := false
	for _, errMsg := range gotClean.Errors {
		if strings.HasPrefix(errMsg, "orphan_scan:") {
			foundOrphanErr = true
			break
		}
	}
	if !foundOrphanErr {
		t.Fatalf("expected orphan_scan error when context is already expired, got %+v", gotClean.Errors)
	}
	for _, w := range gotClean.Warnings {
		if w.Kind == "compact_plan_error" {
			t.Fatalf("unexpected compact_plan_error when only non-plan error occurred: %+v", gotClean.Warnings)
		}
	}
}

func TestControlStore_InspectStorageHygiene_MetadataOnlyOnLargeDB(t *testing.T) {
	ctx := context.Background()
	cs, err := OpenControlStore(filepath.Join(t.TempDir(), "control-db"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	smallRep := cs.InspectStorageHygiene(ctx)
	if !smallRep.HasCompactPlan || len(smallRep.Errors) != 0 {
		t.Fatalf("small ControlStore.InspectStorageHygiene failed: %+v", smallRep)
	}
	if smallRep.CompactPlanMetadataFastPath {
		t.Fatalf("expected small control-db (< 64 MiB) to use exact plan, got MetadataFastPath=true: %+v", smallRep)
	}

	padPath := filepath.Join(smallRep.DBDir, ".test_hygiene_size_pad")
	f, err := os.Create(padPath)
	if err != nil {
		t.Fatalf("create sparse pad file: %v", err)
	}
	if err := f.Truncate(store.HygieneMetadataOnlyThresholdBytes); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse pad file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close sparse pad file: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(padPath) })

	largeRep := cs.InspectStorageHygiene(ctx)
	if largeRep.TotalBytes < store.HygieneMetadataOnlyThresholdBytes {
		t.Fatalf("expected TotalBytes >= %d, got %d", store.HygieneMetadataOnlyThresholdBytes, largeRep.TotalBytes)
	}
	if !largeRep.HasCompactPlan || len(largeRep.Errors) != 0 {
		t.Fatalf("large ControlStore.InspectStorageHygiene failed: %+v", largeRep)
	}
	if !largeRep.CompactPlanMetadataFastPath {
		t.Fatalf("expected large control-db (>= 64 MiB) to use MetadataFastPath, got %+v", largeRep)
	}

	// Verify InspectStorageHygieneSnapshot propagates CompactPlanMetadataFastPath.
	fromSnap := InspectStorageHygieneSnapshot(ctx, "traces-db", store.StorageHygieneSnapshot{
		DataDir:                     largeRep.RootDir,
		DBDir:                       largeRep.DBDir,
		TotalBytes:                  largeRep.TotalBytes,
		HasCompactPlan:              true,
		CompactPlanMetadataFastPath: true,
	})
	if !fromSnap.CompactPlanMetadataFastPath {
		t.Fatalf("expected InspectStorageHygieneSnapshot to preserve CompactPlanMetadataFastPath, got %+v", fromSnap)
	}
}
