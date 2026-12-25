package telemetry

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestProcessLimits_ReadProcFilesAndParsing(t *testing.T) {
	tmp := t.TempDir()

	// 1. Synthetic /proc files including a >64 KiB line and no trailing newline.
	mapsPath := filepath.Join(tmp, "maps")
	longLine := "7f0000000000-7f0000001000 r-xp 00000000 08:01 1234 " + strings.Repeat("a", 70*1024)
	mapsContent := "00400000-00401000 r--p 00000000 08:01 1 /bin/app\n" +
		longLine + "\n" +
		"7fff00000000-7fff00021000 rw-p 00000000 00:00 0 [stack]"
	if err := os.WriteFile(mapsPath, []byte(mapsContent), 0o600); err != nil {
		t.Fatal(err)
	}

	maxMapPath := filepath.Join(tmp, "max_map_count")
	if err := os.WriteFile(maxMapPath, []byte("65530\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fdDir := filepath.Join(tmp, "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := os.WriteFile(filepath.Join(fdDir, fmt.Sprintf("%d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	limitsPath := filepath.Join(tmp, "limits")
	limitsContent := strings.Join([]string{
		"Limit                     Soft Limit           Hard Limit           Units     ",
		"Max cpu time              unlimited            unlimited            seconds   ",
		"Max open files            1024                 4096                 files     ",
		"Max locked memory         65536                65536                bytes     ",
	}, "\n") + "\n"
	if err := os.WriteFile(limitsPath, []byte(limitsContent), 0o600); err != nil {
		t.Fatal(err)
	}

	got := readProcResourceLimits(mapsPath, maxMapPath, fdDir, limitsPath, false)
	if !got.Supported {
		t.Fatalf("expected Supported=true, got %+v", got)
	}
	if got.VMAMapCount != 3 || got.VMAMaxMapCount != 65530 {
		t.Fatalf("unexpected VMA counts: %+v", got)
	}
	if got.OpenFDCount != 12 || got.SoftFDLimit != 1024 {
		t.Fatalf("unexpected FD counts: %+v", got)
	}
	wantFDRatio := roundRatio4(12.0 / 1024.0)
	if got.OpenFDRatio != wantFDRatio {
		t.Fatalf("OpenFDRatio = %v, want %v", got.OpenFDRatio, wantFDRatio)
	}

	// 1b. Linux excludeCensusFD=true subtracts the directory FD opened by ReadDir
	//     without changing synthetic directory counts when false.
	gotLinuxAdjusted := readProcResourceLimits(mapsPath, maxMapPath, fdDir, limitsPath, true)
	if gotLinuxAdjusted.OpenFDCount != 11 {
		t.Fatalf("OpenFDCount with excludeCensusFD=true = %d, want 11", gotLinuxAdjusted.OpenFDCount)
	}
	emptyFDDir := filepath.Join(tmp, "empty-fd")
	if err := os.MkdirAll(emptyFDDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gotEmptyAdjusted := readProcResourceLimits(mapsPath, maxMapPath, emptyFDDir, limitsPath, true)
	if gotEmptyAdjusted.OpenFDCount != 0 {
		t.Fatalf("OpenFDCount on empty dir with excludeCensusFD=true = %d, want 0", gotEmptyAdjusted.OpenFDCount)
	}

	// 2. Unlimited Max open files should leave SoftFDLimit=0 and OpenFDRatio=0.
	unlimitedPath := filepath.Join(tmp, "limits_unlimited")
	if err := os.WriteFile(unlimitedPath, []byte("Max open files            unlimited            unlimited            files\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotUnlimited := readProcResourceLimits(mapsPath, maxMapPath, fdDir, unlimitedPath, false)
	if !gotUnlimited.Supported || gotUnlimited.SoftFDLimit != 0 || gotUnlimited.OpenFDRatio != 0 {
		t.Fatalf("unexpected unlimited limits result: %+v", gotUnlimited)
	}

	// 3. Unreadable/missing paths degrade cleanly to Supported=false.
	missing := readProcResourceLimits(
		filepath.Join(tmp, "missing-maps"),
		filepath.Join(tmp, "missing-max"),
		filepath.Join(tmp, "missing-fd"),
		filepath.Join(tmp, "missing-limits"),
		true,
	)
	if missing.Supported || missing.VMAMapCount != 0 || missing.OpenFDCount != 0 {
		t.Fatalf("expected Supported=false for missing /proc files, got %+v", missing)
	}

	// 4. Injectable package-level process limits reader hook & restore.
	injected := ProcessResourceHealth{
		Supported:      true,
		VMAMapCount:    1234,
		VMAMaxMapCount: 65530,
		VMAMapRatio:    roundRatio4(1234.0 / 65530.0),
		OpenFDCount:    42,
		SoftFDLimit:    4096,
		OpenFDRatio:    roundRatio4(42.0 / 4096.0),
	}
	restore := SetProcessLimitsReader(func() ProcessResourceHealth { return injected })
	defer restore()
	if cur := CurrentProcessResourceLimits(); cur != injected {
		t.Fatalf("CurrentProcessResourceLimits() = %+v, want %+v", cur, injected)
	}
	restore()
}

func TestWatchdog_VMAMapAndOpenFDPressureThresholds(t *testing.T) {
	const obs = "2026-12-16T03:00:00Z"

	tests := []struct {
		name     string
		health   ProcessResourceHealth
		wantKind map[string]string // kind -> severity
	}{
		{
			name: "unsupported_emits_nothing",
			health: ProcessResourceHealth{
				Supported:      false,
				VMAMapCount:    60000,
				VMAMaxMapCount: 65530,
				OpenFDCount:    950,
				SoftFDLimit:    1000,
			},
			wantKind: map[string]string{},
		},
		{
			name: "healthy_below_thresholds",
			health: ProcessResourceHealth{
				Supported:      true,
				VMAMapCount:    5000,
				VMAMaxMapCount: 65530,
				OpenFDCount:    200,
				SoftFDLimit:    1024,
			},
			wantKind: map[string]string{},
		},
		{
			name: "vma_warning_by_count",
			health: ProcessResourceHealth{
				Supported:      true,
				VMAMapCount:    StorageWarnVMACount,
				VMAMaxMapCount: 100000,
			},
			wantKind: map[string]string{"vma_map_pressure": "warning"},
		},
		{
			name: "vma_warning_by_ratio",
			health: ProcessResourceHealth{
				Supported:      true,
				VMAMapCount:    10000,
				VMAMaxMapCount: 20000,
			},
			wantKind: map[string]string{"vma_map_pressure": "warning"},
		},
		{
			name: "vma_critical_by_count",
			health: ProcessResourceHealth{
				Supported:      true,
				VMAMapCount:    StorageCritVMACount,
				VMAMaxMapCount: 100000,
			},
			wantKind: map[string]string{"vma_map_pressure": "critical"},
		},
		{
			name: "vma_critical_by_ratio",
			health: ProcessResourceHealth{
				Supported:      true,
				VMAMapCount:    15000,
				VMAMaxMapCount: 20000,
			},
			wantKind: map[string]string{"vma_map_pressure": "critical"},
		},
		{
			name: "open_fd_warning",
			health: ProcessResourceHealth{
				Supported:   true,
				OpenFDCount: 650,
				SoftFDLimit: 1000,
			},
			wantKind: map[string]string{"open_fd_pressure": "warning"},
		},
		{
			name: "open_fd_critical",
			health: ProcessResourceHealth{
				Supported:   true,
				OpenFDCount: 850,
				SoftFDLimit: 1000,
			},
			wantKind: map[string]string{"open_fd_pressure": "critical"},
		},
		{
			name: "both_vma_and_fd_critical",
			health: ProcessResourceHealth{
				Supported:      true,
				VMAMapCount:    50000,
				VMAMaxMapCount: 65530,
				OpenFDCount:    900,
				SoftFDLimit:    1000,
			},
			wantKind: map[string]string{
				"vma_map_pressure": "critical",
				"open_fd_pressure": "critical",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateProcessResourceWarnings(tc.health, obs)
			if len(got) != len(tc.wantKind) {
				t.Fatalf("got %d warnings (%+v), want %d (%+v)", len(got), got, len(tc.wantKind), tc.wantKind)
			}
			for _, w := range got {
				wantSev, ok := tc.wantKind[w.Kind]
				if !ok {
					t.Fatalf("unexpected warning kind %q: %+v", w.Kind, w)
				}
				if w.Severity != wantSev {
					t.Fatalf("warning %q severity=%q, want %q", w.Kind, w.Severity, wantSev)
				}
				if w.Target != "process" || w.ObservedAt != obs {
					t.Fatalf("unexpected warning metadata: %+v", w)
				}
			}
		})
	}

	// Verify ApplyProcessResourceHealth attaches ProcessHealth and is idempotent.
	rep := AggregateStorageHygiene(DBStorageHygiene{
		Target:     "traces-db",
		DBDir:      "/tmp/traces-db",
		TotalBytes: 10 << 20,
	})
	crit := ProcessResourceHealth{
		Supported:      true,
		VMAMapCount:    40000,
		VMAMaxMapCount: 65530,
		OpenFDCount:    900,
		SoftFDLimit:    1000,
	}
	ApplyProcessResourceHealth(rep, crit, obs)
	ApplyProcessResourceHealth(rep, crit, obs)
	if rep.ProcessHealth == nil || rep.ProcessHealth.VMAMapCount != 40000 {
		t.Fatalf("expected ProcessHealth attached, got %+v", rep.ProcessHealth)
	}
	if rep.WarningCount != 2 || len(rep.Warnings) != 2 {
		t.Fatalf("expected exactly 2 process warnings after idempotent apply, got count=%d warnings=%+v", rep.WarningCount, rep.Warnings)
	}
}

func TestStorageHygiene_SealedLeafLogFilesAndThresholds(t *testing.T) {
	tmp := t.TempDir()

	// 1. Flat layout: 39 .log files + non-log noise -> below threshold.
	flatRoot := filepath.Join(tmp, "flat-db")
	flatLeafDir := filepath.Join(flatRoot, "leaf_vlog")
	if err := os.MkdirAll(flatLeafDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flatRoot, "index.db"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flatLeafDir, "manifest.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(flatLeafDir, "nested.log"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < StorageWarnSealedLeafLogFiles-1; i++ {
		name := filepath.Join(flatLeafDir, fmt.Sprintf("value-l0-%06d.log", i))
		if err := os.WriteFile(name, make([]byte, 1024), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	below := InspectDirStorageHygiene("traces-db", flatRoot, flatRoot)
	if below.SealedLeafLogFiles != StorageWarnSealedLeafLogFiles-1 {
		t.Fatalf("SealedLeafLogFiles = %d, want %d", below.SealedLeafLogFiles, StorageWarnSealedLeafLogFiles-1)
	}
	for _, w := range below.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			t.Fatalf("unexpected sealed_leaf_generations warning below threshold: %+v", w)
		}
	}

	// 2. Add 1 more file -> reaches StorageWarnSealedLeafLogFiles (40) -> warning.
	if err := os.WriteFile(filepath.Join(flatLeafDir, "value-l0-000039.log"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	warnRep := InspectDirStorageHygiene("traces-db", flatRoot, flatRoot)
	if warnRep.SealedLeafLogFiles != StorageWarnSealedLeafLogFiles {
		t.Fatalf("SealedLeafLogFiles = %d, want %d", warnRep.SealedLeafLogFiles, StorageWarnSealedLeafLogFiles)
	}
	var gotWarn bool
	for _, w := range warnRep.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			gotWarn = true
			if w.Severity != "warning" || w.Count != StorageWarnSealedLeafLogFiles || w.Path != flatLeafDir {
				t.Fatalf("unexpected sealed_leaf_generations warning: %+v", w)
			}
		}
	}
	if !gotWarn {
		t.Fatalf("expected sealed_leaf_generations warning at %d files, got %+v", StorageWarnSealedLeafLogFiles, warnRep.Warnings)
	}

	// 3. Add up to StorageCritSealedLeafLogFiles (80) -> critical.
	for i := StorageWarnSealedLeafLogFiles; i < StorageCritSealedLeafLogFiles; i++ {
		name := filepath.Join(flatLeafDir, fmt.Sprintf("value-l0-%06d.log", i))
		if err := os.WriteFile(name, make([]byte, 1024), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	critRep := InspectDirStorageHygiene("traces-db", flatRoot, flatRoot)
	if critRep.SealedLeafLogFiles != StorageCritSealedLeafLogFiles {
		t.Fatalf("SealedLeafLogFiles = %d, want %d", critRep.SealedLeafLogFiles, StorageCritSealedLeafLogFiles)
	}
	var gotCrit bool
	for _, w := range critRep.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			gotCrit = true
			if w.Severity != "critical" || w.Count != StorageCritSealedLeafLogFiles {
				t.Fatalf("unexpected sealed_leaf_generations critical warning: %+v", w)
			}
		}
	}
	if !gotCrit {
		t.Fatalf("expected critical sealed_leaf_generations warning at %d files, got %+v", StorageCritSealedLeafLogFiles, critRep.Warnings)
	}

	// 4. Nested treedb/leaf_vlog layout detected when dbDir points at store parent dir.
	nestedRoot := filepath.Join(tmp, "repo-parent")
	nestedLeafDir := filepath.Join(nestedRoot, "treedb", "leaf_vlog")
	if err := os.MkdirAll(nestedLeafDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < StorageWarnSealedLeafLogFiles; i++ {
		name := filepath.Join(nestedLeafDir, fmt.Sprintf("leaf-%04d.log", i))
		if err := os.WriteFile(name, make([]byte, 512), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapRep := InspectStorageHygieneSnapshot(context.Background(), "org/nested", store.StorageHygieneSnapshot{
		DataDir:      nestedRoot,
		DBDir:        nestedRoot,
		TotalBytes:   int64(StorageWarnSealedLeafLogFiles * 512),
		LeafLogBytes: int64(StorageWarnSealedLeafLogFiles * 512),
	})
	if snapRep.SealedLeafLogFiles != StorageWarnSealedLeafLogFiles {
		t.Fatalf("nested treedb/leaf_vlog SealedLeafLogFiles = %d, want %d", snapRep.SealedLeafLogFiles, StorageWarnSealedLeafLogFiles)
	}
	var gotNestedWarn bool
	for _, w := range snapRep.Warnings {
		if w.Kind == "sealed_leaf_generations" && w.Severity == "warning" && w.Path == nestedLeafDir {
			gotNestedWarn = true
		}
	}
	if !gotNestedWarn {
		t.Fatalf("expected sealed_leaf_generations warning for nested treedb/leaf_vlog, got %+v", snapRep.Warnings)
	}
}

func TestStorageHygiene_SealedLeafLogFilesByteAwareThresholds(t *testing.T) {
	// 1. Small/zero LeafLogBytes preserve the exact static 40/80 floor.
	for _, bytes := range []int64{0, -1, 10 << 20, 1 << 30, 2 << 30} {
		warnT, critT := EffectiveSealedLeafLogThresholds(bytes)
		if warnT != StorageWarnSealedLeafLogFiles || critT != StorageCritSealedLeafLogFiles {
			t.Fatalf("EffectiveSealedLeafLogThresholds(%d) = (%d, %d), want (%d, %d)",
				bytes, warnT, critT, StorageWarnSealedLeafLogFiles, StorageCritSealedLeafLogFiles)
		}
	}

	// 2. Healthy 11 GiB DB with 85 x 128 MiB packed leaf generation files must
	// NOT emit a false-positive sealed_leaf_generations warning.
	const elevenGiB int64 = 11 << 30
	healthy := DBStorageHygiene{
		Target:             "traces-db",
		DBDir:              "/tmp/traces-db",
		TotalBytes:         elevenGiB,
		LeafLogBytes:       elevenGiB,
		HasLeafVlogCount:   true,
		SealedLeafLogFiles: 85,
	}
	evaluateDBStorageWarnings(&healthy)
	for _, w := range healthy.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			t.Fatalf("unexpected sealed_leaf_generations warning on healthy 11 GiB DB (85 files): %+v", w)
		}
	}

	// 3. Fragmented 11 GiB DB with 200 small leaf files MUST emit a warning.
	fragWarn := DBStorageHygiene{
		Target:             "traces-db",
		DBDir:              "/tmp/traces-db",
		TotalBytes:         elevenGiB,
		LeafLogBytes:       elevenGiB,
		HasLeafVlogCount:   true,
		SealedLeafLogFiles: 200,
	}
	evaluateDBStorageWarnings(&fragWarn)
	var gotWarn bool
	for _, w := range fragWarn.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			gotWarn = true
			if w.Severity != "warning" || w.Count != 200 {
				t.Fatalf("expected warning severity for 200 files at 11 GiB, got %+v", w)
			}
		}
	}
	if !gotWarn {
		t.Fatalf("expected sealed_leaf_generations warning on fragmented 11 GiB DB (200 files), got %+v", fragWarn.Warnings)
	}

	// 4. Severely fragmented 11 GiB DB above the scaled critical threshold MUST
	// escalate to critical.
	_, critT := EffectiveSealedLeafLogThresholds(elevenGiB)
	fragCrit := DBStorageHygiene{
		Target:             "traces-db",
		DBDir:              "/tmp/traces-db",
		TotalBytes:         elevenGiB,
		LeafLogBytes:       elevenGiB,
		HasLeafVlogCount:   true,
		SealedLeafLogFiles: critT,
	}
	evaluateDBStorageWarnings(&fragCrit)
	var gotCrit bool
	for _, w := range fragCrit.Warnings {
		if w.Kind == "sealed_leaf_generations" && w.Severity == "critical" && w.Count == critT {
			gotCrit = true
		}
	}
	if !gotCrit {
		t.Fatalf("expected critical sealed_leaf_generations at %d files for 11 GiB DB, got %+v", critT, fragCrit.Warnings)
	}
}

func TestWatchdog_ConsecutivePlanErrorStreakEscalationResetAndNonZeroing(t *testing.T) {
	tmp := t.TempDir()
	tracesDir := filepath.Join(tmp, "traces-db")
	leafDir := filepath.Join(tracesDir, "leaf_vlog")
	if err := os.MkdirAll(leafDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 45; i++ {
		if err := os.WriteFile(filepath.Join(leafDir, fmt.Sprintf("leaf-%04d.log", i)), make([]byte, 256), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const preservedBytes int64 = 250 << 30
	failingSnap := store.StorageHygieneSnapshot{
		DataDir:          tracesDir,
		DBDir:            tracesDir,
		TotalBytes:       preservedBytes,
		IndexDBBytes:     150 << 30,
		LeafLogBytes:     98 << 30,
		ValueLogBytes:    2 << 30,
		CompactPlanError: context.DeadlineExceeded.Error(),
	}
	cleanCtrl := DBStorageHygiene{
		Target:     "control-db",
		DBDir:      filepath.Join(tmp, "control-db"),
		TotalBytes: 8 << 20,
	}

	var streaks map[string]int
	const obs = "2026-12-16T03:05:00Z"
	tracesKey := StorageHygieneStreakKey(DBStorageHygiene{Target: "traces-db", DBDir: tracesDir})

	// Cycles 1..2: streak increments, TotalBytes preserved (non-zeroed), no stale_compaction_plan_streak yet.
	for cycle := 1; cycle < StorageWarnConsecutivePlanErrors; cycle++ {
		tracesDB := InspectStorageHygieneSnapshot(context.Background(), "traces-db", failingSnap)
		if tracesDB.TotalBytes != preservedBytes {
			t.Fatalf("cycle %d: expected TotalBytes=%d preserved on plan timeout, got %d", cycle, preservedBytes, tracesDB.TotalBytes)
		}
		if tracesDB.SealedLeafLogFiles != 45 {
			t.Fatalf("cycle %d: SealedLeafLogFiles=%d, want 45", cycle, tracesDB.SealedLeafLogFiles)
		}
		rep := AggregateStorageHygiene(cleanCtrl, tracesDB)
		streaks = UpdateConsecutivePlanErrorStreaks(streaks, rep.Databases)
		ApplyConsecutivePlanErrorWarnings(rep, streaks, obs)

		if streaks[tracesKey] != cycle {
			t.Fatalf("cycle %d: streak=%d, want %d", cycle, streaks[tracesKey], cycle)
		}
		for _, w := range rep.Warnings {
			if w.Kind == "stale_compaction_plan_streak" {
				t.Fatalf("cycle %d: unexpected stale_compaction_plan_streak before threshold: %+v", cycle, w)
			}
		}
	}

	// Cycle 3: reaches threshold -> emits stale_compaction_plan_streak warning.
	tracesDB3 := InspectStorageHygieneSnapshot(context.Background(), "traces-db", failingSnap)
	rep3 := AggregateStorageHygiene(cleanCtrl, tracesDB3)
	streaks = UpdateConsecutivePlanErrorStreaks(streaks, rep3.Databases)
	ApplyConsecutivePlanErrorWarnings(rep3, streaks, obs)
	// Verify idempotency when applied twice.
	ApplyConsecutivePlanErrorWarnings(rep3, streaks, obs)

	if streaks[tracesKey] != StorageWarnConsecutivePlanErrors {
		t.Fatalf("cycle 3: streak=%d, want %d", streaks[tracesKey], StorageWarnConsecutivePlanErrors)
	}
	var streakWarnings []StorageWarning
	for _, w := range rep3.Warnings {
		if w.Kind == "stale_compaction_plan_streak" {
			streakWarnings = append(streakWarnings, w)
		}
	}
	if len(streakWarnings) != 1 {
		t.Fatalf("expected exactly 1 stale_compaction_plan_streak warning, got %+v", streakWarnings)
	}
	if streakWarnings[0].Severity != "warning" || streakWarnings[0].Count != StorageWarnConsecutivePlanErrors || streakWarnings[0].Bytes != preservedBytes {
		t.Fatalf("unexpected stale_compaction_plan_streak warning: %+v", streakWarnings[0])
	}
	if rep3.WarningCount != len(rep3.Warnings) {
		t.Fatalf("WarningCount=%d != len(Warnings)=%d", rep3.WarningCount, len(rep3.Warnings))
	}

	// Escalate to 2x threshold -> critical.
	for cycle := StorageWarnConsecutivePlanErrors + 1; cycle <= StorageWarnConsecutivePlanErrors*2; cycle++ {
		db := InspectStorageHygieneSnapshot(context.Background(), "traces-db", failingSnap)
		rep := AggregateStorageHygiene(cleanCtrl, db)
		streaks = UpdateConsecutivePlanErrorStreaks(streaks, rep.Databases)
		ApplyConsecutivePlanErrorWarnings(rep, streaks, obs)
		if cycle == StorageWarnConsecutivePlanErrors*2 {
			var foundCrit bool
			for _, w := range rep.Warnings {
				if w.Kind == "stale_compaction_plan_streak" && w.Severity == "critical" && w.Count == cycle {
					foundCrit = true
				}
			}
			if !foundCrit {
				t.Fatalf("expected critical stale_compaction_plan_streak at streak=%d, got %+v", cycle, rep.Warnings)
			}
		}
	}

	// Clean plan (HasCompactPlan=true) resets streak to 0 and clears stale_compaction_plan_streak.
	recoveredSnap := failingSnap
	recoveredSnap.CompactPlanError = ""
	recoveredSnap.HasCompactPlan = true
	recoveredDB := InspectStorageHygieneSnapshot(context.Background(), "traces-db", recoveredSnap)
	repRecovered := AggregateStorageHygiene(cleanCtrl, recoveredDB)
	streaks = UpdateConsecutivePlanErrorStreaks(streaks, repRecovered.Databases)
	ApplyConsecutivePlanErrorWarnings(repRecovered, streaks, obs)

	if streaks[tracesKey] != 0 {
		t.Fatalf("expected streak reset to 0 after clean plan, got %d", streaks[tracesKey])
	}
	for _, db := range repRecovered.Databases {
		if db.Target == "traces-db" && db.ConsecutivePlanErrors != 0 {
			t.Fatalf("expected DB ConsecutivePlanErrors=0 after recovery, got %d", db.ConsecutivePlanErrors)
		}
	}
	for _, w := range repRecovered.Warnings {
		if w.Kind == "stale_compaction_plan_streak" {
			t.Fatalf("expected stale_compaction_plan_streak cleared after recovery, got %+v", w)
		}
	}
}

func TestWatchdog_PartialScanStreaksPreserveUnobservedTargets(t *testing.T) {
	prev := map[string]int{
		"aux:traces-db":       1,
		"repo:org/unobserved": 2,
		"repo:org/aborted":    2,
		"repo:org/skipped":    2,
		"repo:org/recovered":  1,
	}

	observed := []DBStorageHygiene{
		{
			Target:     "traces-db",
			DatabaseID: "aux:traces-db",
			TotalBytes: 200 << 30,
			Errors:     []string{"compact_storage_plan: context deadline exceeded"},
		},
		{
			Target:         "org/recovered",
			DatabaseID:     "repo:org/recovered",
			TotalBytes:     20 << 20,
			HasCompactPlan: true,
		},
		{
			Target:     "org/aborted",
			DatabaseID: "repo:org/aborted",
			Errors:     []string{"dir_scan: context deadline exceeded"},
		},
		{
			Target:         "org/skipped",
			DatabaseID:     "repo:org/skipped",
			TotalBytes:     50 << 20,
			HasCompactPlan: false, // e.g. budget expired during ColumnAssetGC before CompactStoragePlan ran
		},
	}

	next := UpdateConsecutivePlanErrorStreaksPartial(prev, observed)
	if next["aux:traces-db"] != 2 {
		t.Fatalf("aux:traces-db streak = %d, want 2", next["aux:traces-db"])
	}
	if next["repo:org/unobserved"] != 2 {
		t.Fatalf("repo:org/unobserved streak = %d, want preserved 2", next["repo:org/unobserved"])
	}
	if next["repo:org/aborted"] != 2 {
		t.Fatalf("repo:org/aborted streak = %d, want preserved 2 after dir_scan abort", next["repo:org/aborted"])
	}
	if next["repo:org/skipped"] != 2 {
		t.Fatalf("repo:org/skipped streak = %d, want preserved 2 when HasCompactPlan=false", next["repo:org/skipped"])
	}
	if next["repo:org/recovered"] != 0 {
		t.Fatalf("repo:org/recovered streak = %d, want reset to 0", next["repo:org/recovered"])
	}

	// Complete scan preserves skipped-plan target, resets successful plan, and prunes removed targets.
	completeNext := UpdateConsecutivePlanErrorStreaks(next, []DBStorageHygiene{
		{Target: "traces-db", DatabaseID: "aux:traces-db", TotalBytes: 200 << 30, HasCompactPlan: true},
		{Target: "org/skipped", DatabaseID: "repo:org/skipped", TotalBytes: 50 << 20, HasCompactPlan: false},
	})
	if completeNext["aux:traces-db"] != 0 {
		t.Fatalf("expected aux:traces-db reset on HasCompactPlan=true, got %+v", completeNext)
	}
	if completeNext["repo:org/skipped"] != 2 {
		t.Fatalf("expected repo:org/skipped preserved on HasCompactPlan=false, got %+v", completeNext)
	}
	if _, exists := completeNext["repo:org/unobserved"]; exists {
		t.Fatalf("expected removed repo:org/unobserved pruned on complete scan, got %+v", completeNext)
	}
}

func TestProcessLimits_EMFILEEmitsCriticalOpenFDPressure(t *testing.T) {
	emfileFS := procFSReader{
		countLines: func(string) (int, error) {
			return 0, &os.PathError{Op: "open", Path: "/proc/self/maps", Err: syscall.EMFILE}
		},
		readFile: func(string) ([]byte, error) {
			return nil, &os.PathError{Op: "open", Path: "/proc/self/limits", Err: syscall.EMFILE}
		},
		readDir: func(string) ([]os.DirEntry, error) {
			return nil, &os.PathError{Op: "open", Path: "/proc/self/fd", Err: syscall.EMFILE}
		},
	}
	h := readProcResourceLimitsWithFS("/proc/self/maps", "/proc/sys/vm/max_map_count", "/proc/self/fd", "/proc/self/limits", true, emfileFS)
	if !h.Supported || !h.OpenFDExhausted || h.OpenFDRatio < 1.0 {
		t.Fatalf("expected Supported=true, OpenFDExhausted=true, OpenFDRatio=1.0 on EMFILE, got %+v", h)
	}
	warnings := EvaluateProcessResourceWarnings(h, "2026-12-16T03:30:00Z")
	var gotCrit bool
	for _, w := range warnings {
		if w.Kind == "open_fd_pressure" && w.Severity == "critical" && w.Target == "process" {
			gotCrit = true
		}
	}
	if !gotCrit {
		t.Fatalf("expected critical open_fd_pressure warning on EMFILE, got %+v", warnings)
	}
}

func TestStorageHygiene_BlankDBDirUsesCountedLeafPathAndReportsUnreadableLeafDir(t *testing.T) {
	tmp := t.TempDir()

	// 1. Blank snap.DBDir falls back to snap.DataDir and warning Path must match the counted directory.
	parentDir := filepath.Join(tmp, "blank-dbdir")
	leafDir := filepath.Join(parentDir, "treedb", "leaf_vlog")
	if err := os.MkdirAll(leafDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < StorageWarnSealedLeafLogFiles; i++ {
		if err := os.WriteFile(filepath.Join(leafDir, fmt.Sprintf("leaf-%04d.log", i)), make([]byte, 128), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rep := InspectStorageHygieneSnapshot(context.Background(), "org/blank", store.StorageHygieneSnapshot{
		DataDir:      parentDir,
		DBDir:        "",
		TotalBytes:   int64(StorageWarnSealedLeafLogFiles * 128),
		LeafLogBytes: int64(StorageWarnSealedLeafLogFiles * 128),
	})
	var gotPath string
	for _, w := range rep.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			gotPath = w.Path
		}
	}
	if gotPath != leafDir {
		t.Fatalf("sealed_leaf_generations Path = %q, want %q", gotPath, leafDir)
	}

	// 2. Unreadable leaf_vlog directory records leaf_vlog_scan error + warning instead of silent 0.
	if os.Geteuid() != 0 {
		unreadableRoot := filepath.Join(tmp, "unreadable-db")
		unreadableLeaf := filepath.Join(unreadableRoot, "leaf_vlog")
		if err := os.MkdirAll(unreadableLeaf, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadableLeaf, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableLeaf, 0o755) })

		unreadableRep := InspectDirStorageHygiene("org/unreadable", unreadableRoot, unreadableRoot)
		var sawErr, sawWarn bool
		for _, e := range unreadableRep.Errors {
			if strings.HasPrefix(e, "leaf_vlog_scan:") {
				sawErr = true
			}
		}
		for _, w := range unreadableRep.Warnings {
			if w.Kind == "leaf_vlog_scan_error" && w.Path == unreadableLeaf {
				sawWarn = true
			}
		}
		if !sawErr || !sawWarn {
			t.Fatalf("expected leaf_vlog_scan error and warning for unreadable leaf_vlog, errors=%+v warnings=%+v", unreadableRep.Errors, unreadableRep.Warnings)
		}
	}

	// 3. Regular file named leaf_vlog reports leaf_vlog_scan error (HasLeafVlogCount=false).
	badTypeRoot := filepath.Join(tmp, "bad-leaf-type")
	if err := os.MkdirAll(badTypeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	badLeafFile := filepath.Join(badTypeRoot, "leaf_vlog")
	if err := os.WriteFile(badLeafFile, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	badTypeRep := InspectDirStorageHygiene("org/bad-leaf", badTypeRoot, badTypeRoot)
	if badTypeRep.HasLeafVlogCount {
		t.Fatalf("expected HasLeafVlogCount=false when leaf_vlog is a regular file")
	}
	var sawTypeErr bool
	for _, e := range badTypeRep.Errors {
		if strings.HasPrefix(e, "leaf_vlog_scan:") {
			sawTypeErr = true
		}
	}
	if !sawTypeErr {
		t.Fatalf("expected leaf_vlog_scan error when leaf_vlog is a regular file, got errors=%+v", badTypeRep.Errors)
	}
}

func TestWatchdog_DatabaseIdentityPreventsTargetNameCollision(t *testing.T) {
	auxTraces := DBStorageHygiene{
		Target:     "traces-db",
		DatabaseID: "aux:traces-db",
		DBDir:      "/var/lib/treedb/traces/db",
		TotalBytes: 200 << 30,
		Errors:     []string{"compact_storage_plan: context deadline exceeded"},
	}
	repoTraces := DBStorageHygiene{
		Target:         "traces-db",
		DatabaseID:     "repo:traces-db",
		DBDir:          "/var/lib/treedb/repos/traces-db/treedb",
		TotalBytes:     50 << 20,
		HasCompactPlan: true,
	}

	var streaks map[string]int
	var rep *StorageHygieneReport
	for i := 0; i < StorageWarnConsecutivePlanErrors; i++ {
		rep = AggregateStorageHygiene(auxTraces, repoTraces)
		streaks = UpdateConsecutivePlanErrorStreaks(streaks, rep.Databases)
		ApplyConsecutivePlanErrorWarnings(rep, streaks, "2026-12-16T03:35:00Z")
	}

	var auxDB, repoDB *DBStorageHygiene
	for i := range rep.Databases {
		switch rep.Databases[i].DatabaseID {
		case "aux:traces-db":
			auxDB = &rep.Databases[i]
		case "repo:traces-db":
			repoDB = &rep.Databases[i]
		}
	}
	if auxDB == nil || repoDB == nil {
		t.Fatalf("expected both aux:traces-db and repo:traces-db in report, got %+v", rep.Databases)
	}
	if auxDB.ConsecutivePlanErrors != StorageWarnConsecutivePlanErrors || len(auxDB.Warnings) != 1 {
		t.Fatalf("expected aux:traces-db to escalate to streak=%d with 1 warning, got streak=%d warnings=%+v",
			StorageWarnConsecutivePlanErrors, auxDB.ConsecutivePlanErrors, auxDB.Warnings)
	}
	if repoDB.ConsecutivePlanErrors != 0 || len(repoDB.Warnings) != 0 {
		t.Fatalf("expected clean repo:traces-db not to inherit aux:traces-db warning, got streak=%d warnings=%+v",
			repoDB.ConsecutivePlanErrors, repoDB.Warnings)
	}

	// Verify enriching a reused DB slice (as on dashboard partial timeout) does
	// NOT mutate the previously published report's Warnings backing array.
	origLen := len(auxDB.Warnings)
	origCount := auxDB.Warnings[0].Count
	reused := AggregateStorageHygiene(*auxDB)
	ApplyConsecutivePlanErrorWarnings(reused, map[string]int{"aux:traces-db": StorageWarnConsecutivePlanErrors * 2}, "2026-12-16T03:40:00Z")
	if len(auxDB.Warnings) != origLen || auxDB.Warnings[0].Count != origCount {
		t.Fatalf("ApplyConsecutivePlanErrorWarnings mutated original cached DB warning slice in place: got %+v", auxDB.Warnings)
	}
}
