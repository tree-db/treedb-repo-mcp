package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestMultiDaemon_SampleStorageTrend_HourlyThrottlingAndRestartResume(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Trend Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoA,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	ctx := context.Background()
	t0 := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)

	// 1. First call records immediately.
	recorded, err := md.sampleStorageTrendIfDue(ctx, t0)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue(t0): %v", err)
	}
	if !recorded {
		t.Fatalf("expected first sampleStorageTrendIfDue to record")
	}

	// 2. Second call within 1h is throttled (skipped).
	recorded, err = md.sampleStorageTrendIfDue(ctx, t0.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue(t0+30m): %v", err)
	}
	if recorded {
		t.Fatalf("expected call within 1h to be throttled")
	}

	// 3. Call at >= 1h records again.
	t1 := t0.Add(time.Hour)
	recorded, err = md.sampleStorageTrendIfDue(ctx, t1)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue(t0+1h): %v", err)
	}
	if !recorded {
		t.Fatalf("expected call after 1h to record")
	}

	// 4. Simulate daemon restart by clearing in-memory lastStorageTrend:
	//    it must initialize from ControlStore and throttle within 1h of t1.
	md.storageTrendMu.Lock()
	md.lastStorageTrend = time.Time{}
	md.storageTrendMu.Unlock()

	recorded, err = md.sampleStorageTrendIfDue(ctx, t1.Add(20*time.Minute))
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue after restart (<1h): %v", err)
	}
	if recorded {
		t.Fatalf("expected restart within 1h of persisted sample to be throttled")
	}

	// 5. After >= 1h since t1, it records a third sample.
	t2 := t1.Add(time.Hour)
	recorded, err = md.sampleStorageTrendIfDue(ctx, t2)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue after restart (>=1h): %v", err)
	}
	if !recorded {
		t.Fatalf("expected sample after 1h post-restart to record")
	}

	// Verify StorageHistory returns all 3 samples in ascending order with repo count populated.
	hist := md.StorageHistory(30)
	if len(hist) != 3 {
		t.Fatalf("expected 3 storage history samples, got %d", len(hist))
	}
	if hist[0].TimestampUnixMs != t0.UnixMilli() || hist[1].TimestampUnixMs != t1.UnixMilli() || hist[2].TimestampUnixMs != t2.UnixMilli() {
		t.Fatalf("unexpected sample timestamps: %+v", hist)
	}
	if hist[2].RepoCount != 1 {
		t.Fatalf("expected RepoCount=1, got %d", hist[2].RepoCount)
	}
	if hist[2].TotalDiskBytes <= 0 {
		t.Fatalf("expected TotalDiskBytes > 0, got %d", hist[2].TotalDiskBytes)
	}
}

func newTestMultiDaemonForStorageTrends(t *testing.T) *MultiDaemon {
	t.Helper()
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Trend Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoA,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	t.Cleanup(func() { _ = md.Close() })
	return md
}

func TestMultiDaemon_CollectFleetStorageHygiene_BoundedConcurrencyAndTrendPersistence(t *testing.T) {
	md := newTestMultiDaemonForStorageTrends(t)

	const extraDBs = 33 // control-db + repo + 33 simulated DBs = 35 DBs (>15s serially at 500ms each)
	const perDBDelay = 500 * time.Millisecond

	var inFlight atomic.Int64
	var maxInFlight atomic.Int64
	recordMax := func(cur int64) {
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				return
			}
		}
	}

	md.storageHygieneTasksHook = func(tasks []fleetHygieneScanTask) []fleetHygieneScanTask {
		out := append([]fleetHygieneScanTask(nil), tasks...)
		for i := 0; i < extraDBs; i++ {
			name := fmt.Sprintf("org/sim-%02d", i)
			dbID := "repo:" + name
			out = append(out, fleetHygieneScanTask{
				target:     name,
				databaseID: dbID,
				run: func(_, dbCtx context.Context) telemetry.DBStorageHygiene {
					cur := inFlight.Add(1)
					recordMax(cur)
					defer inFlight.Add(-1)

					timer := time.NewTimer(perDBDelay)
					defer timer.Stop()
					select {
					case <-timer.C:
						return telemetry.DBStorageHygiene{
							Target:                  name,
							DatabaseID:              dbID,
							TotalBytes:              1024,
							ColumnAssetsBytes:       128,
							ColumnAssetSegmentFiles: 2,
						}
					case <-dbCtx.Done():
						return telemetry.DBStorageHygiene{
							Target:     name,
							DatabaseID: dbID,
							Errors:     []string{"compact_storage_plan: " + dbCtx.Err().Error()},
						}
					}
				},
			})
		}
		return out
	}

	start := time.Now()
	now := time.Now().UTC().Truncate(time.Second)
	recorded, err := md.sampleStorageTrendIfDue(context.Background(), now)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue failed (elapsed=%v): %v", elapsed, err)
	}
	if !recorded {
		t.Fatalf("expected storage trend sample to be recorded")
	}
	if elapsed >= 15*time.Second {
		t.Fatalf("expected parallel scan of %d DBs to finish well under old 15s serial timeout, took %v", extraDBs+2, elapsed)
	}
	peak := maxInFlight.Load()
	if peak < 2 || peak > storageTrendDefaultWorkers {
		t.Fatalf("expected bounded concurrency in [2, %d], got peak=%d", storageTrendDefaultWorkers, peak)
	}

	hist := md.StorageHistory(30)
	if len(hist) != 1 {
		t.Fatalf("expected 1 persisted storage trend sample, got %d", len(hist))
	}
	wantTCABytes := int64(extraDBs * 128)
	wantTCACount := extraDBs * 2
	if hist[0].TotalTCABytes != wantTCABytes || hist[0].TotalTCACount != wantTCACount {
		t.Fatalf("unexpected trend TCA totals: got bytes=%d count=%d, want bytes=%d count=%d",
			hist[0].TotalTCABytes, hist[0].TotalTCACount, wantTCABytes, wantTCACount)
	}
	if hist[0].TotalDiskBytes < int64(extraDBs*1024) {
		t.Fatalf("expected TotalDiskBytes >= %d, got %d", extraDBs*1024, hist[0].TotalDiskBytes)
	}
}

func TestMultiDaemon_CollectFleetStorageHygiene_SingleDBTimeoutIsolation(t *testing.T) {
	md := newTestMultiDaemonForStorageTrends(t)
	md.storageHygienePerDBTimeout = 200 * time.Millisecond
	md.storageHygieneScanTimeout = 5 * time.Second

	const healthyDBs = 10
	md.storageHygieneTasksHook = func(tasks []fleetHygieneScanTask) []fleetHygieneScanTask {
		out := append([]fleetHygieneScanTask(nil), tasks...)
		// Stalled DB that waits for its per-DB deadline and reports a compact_storage_plan error
		// (matching InspectStorageHygieneSnapshot when CompactStoragePlan times out under dbCtx).
		out = append(out, fleetHygieneScanTask{
			target:     "org/stalled",
			databaseID: "repo:org/stalled",
			run: func(_, dbCtx context.Context) telemetry.DBStorageHygiene {
				<-dbCtx.Done()
				return telemetry.DBStorageHygiene{
					Target:     "org/stalled",
					DatabaseID: "repo:org/stalled",
					TotalBytes: 256,
					Errors:     []string{"compact_storage_plan: " + dbCtx.Err().Error()},
				}
			},
		})
		for i := 0; i < healthyDBs; i++ {
			name := fmt.Sprintf("org/healthy-%02d", i)
			dbID := "repo:" + name
			out = append(out, fleetHygieneScanTask{
				target:     name,
				databaseID: dbID,
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					time.Sleep(40 * time.Millisecond)
					return telemetry.DBStorageHygiene{
						Target:     name,
						DatabaseID: dbID,
						TotalBytes: 2048,
					}
				},
			})
		}
		return out
	}

	rep, err := md.CollectFleetStorageHygiene(context.Background())
	if err != nil {
		t.Fatalf("CollectFleetStorageHygiene should isolate single-DB timeout, got err: %v", err)
	}
	var sawStalled bool
	var healthyTargets []string
	var wantHealthy []string
	for i := 0; i < healthyDBs; i++ {
		wantHealthy = append(wantHealthy, fmt.Sprintf("org/healthy-%02d", i))
	}
	for _, db := range rep.Databases {
		switch db.Target {
		case "org/stalled":
			sawStalled = true
			if len(db.Errors) != 1 || db.Errors[0] != "compact_storage_plan: context deadline exceeded" {
				t.Fatalf("expected compact_storage_plan timeout error on stalled DB, got %+v", db.Errors)
			}
		case "control-db", "traces-db", "global-memory", "org/alpha":
			continue
		default:
			healthyTargets = append(healthyTargets, db.Target)
			if len(db.Errors) != 0 {
				t.Fatalf("unexpected error on healthy DB %s: %+v", db.Target, db.Errors)
			}
			if db.TotalBytes != 2048 {
				t.Fatalf("unexpected TotalBytes on %s: got %d want 2048", db.Target, db.TotalBytes)
			}
		}
	}
	if !sawStalled || len(healthyTargets) != healthyDBs {
		t.Fatalf("expected stalled DB + %d healthy DBs, got sawStalled=%v healthyCount=%d", healthyDBs, sawStalled, len(healthyTargets))
	}
	for i, want := range wantHealthy {
		if healthyTargets[i] != want {
			t.Fatalf("expected deterministic DB order at %d: got %s want %s (all=%v)", i, healthyTargets[i], want, healthyTargets)
		}
	}
}

func TestMultiDaemon_CollectFleetStorageHygiene_CancellationRecordsPartialAndExitsPromptly(t *testing.T) {
	md := newTestMultiDaemonForStorageTrends(t)
	md.storageHygieneWorkers = 2

	blockedStarted := make(chan struct{})
	releaseBlocked := make(chan struct{})
	defer close(releaseBlocked)

	ctx, cancel := context.WithCancel(context.Background())
	md.storageHygieneTasksHook = func(_ []fleetHygieneScanTask) []fleetHygieneScanTask {
		return []fleetHygieneScanTask{
			{
				target:     "org/blocked",
				databaseID: "repo:org/blocked",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					close(blockedStarted)
					// Simulate an uncooperative scan; collectFleetStorageHygiene
					// must return promptly on ctx.Err() without waiting for releaseBlocked.
					<-releaseBlocked
					return telemetry.DBStorageHygiene{
						Target:     "org/blocked",
						DatabaseID: "repo:org/blocked",
					}
				},
			},
			{
				target:     "org/fast",
				databaseID: "repo:org/fast",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					<-blockedStarted
					return telemetry.DBStorageHygiene{
						Target:     "org/fast",
						DatabaseID: "repo:org/fast",
						TotalBytes: 4096,
						Warnings: []telemetry.StorageWarning{{
							Target:   "org/fast",
							Kind:     "compact_storage_debt",
							Severity: "warning",
							Count:    12,
							Message:  "org/fast: compact storage debt (12 segments)",
						}},
					}
				},
			},
			{
				// Runs on the free worker strictly after org/fast has returned
				// and its completed flag has been recorded under resultsMu.
				target:     "org/cancel-trigger",
				databaseID: "repo:org/cancel-trigger",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					cancel()
					<-releaseBlocked
					return telemetry.DBStorageHygiene{
						Target:     "org/cancel-trigger",
						DatabaseID: "repo:org/cancel-trigger",
					}
				},
			},
		}
	}

	start := time.Now()
	rep, err := md.CollectFleetStorageHygiene(ctx)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got rep=%+v err=%v", rep, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected prompt return on cancellation, took %v", elapsed)
	}

	summary := md.CachedStorageWatchdogSummary(telemetry.ProcessResourceHealth{})
	if summary.LastScanAt == "" {
		t.Fatalf("expected partial watchdog observation to be recorded on cancellation")
	}
	if summary.WarningCount != 1 || summary.Warnings[0].Target != "org/fast" {
		t.Fatalf("expected partial warning for org/fast, got %+v", summary)
	}
}

func TestMultiDaemon_CollectFleetStorageHygiene_RepeatedCanceledScansBoundAggregateWorkers(t *testing.T) {
	md := newTestMultiDaemonForStorageTrends(t)
	md.storageHygieneWorkers = 2
	md.storageHygieneScanTimeout = 50 * time.Millisecond

	var active atomic.Int64
	var maxActive atomic.Int64
	var enteredTotal atomic.Int64
	recordMax := func(cur int64) {
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				return
			}
		}
	}

	bothBlocked := make(chan struct{})
	releaseBlocked := make(chan struct{})
	var bothOnce atomic.Bool
	allExited := make(chan struct{})
	var exited atomic.Int64

	md.storageHygieneTasksHook = func(_ []fleetHygieneScanTask) []fleetHygieneScanTask {
		return []fleetHygieneScanTask{
			{
				target:     "org/stalled-1",
				databaseID: "repo:org/stalled-1",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					cur := active.Add(1)
					recordMax(cur)
					if enteredTotal.Add(1) == 2 && bothOnce.CompareAndSwap(false, true) {
						close(bothBlocked)
					}
					<-releaseBlocked
					active.Add(-1)
					if exited.Add(1) == 2 {
						close(allExited)
					}
					return telemetry.DBStorageHygiene{Target: "org/stalled-1", DatabaseID: "repo:org/stalled-1"}
				},
			},
			{
				target:     "org/stalled-2",
				databaseID: "repo:org/stalled-2",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					cur := active.Add(1)
					recordMax(cur)
					if enteredTotal.Add(1) == 2 && bothOnce.CompareAndSwap(false, true) {
						close(bothBlocked)
					}
					<-releaseBlocked
					active.Add(-1)
					if exited.Add(1) == 2 {
						close(allExited)
					}
					return telemetry.DBStorageHygiene{Target: "org/stalled-2", DatabaseID: "repo:org/stalled-2"}
				},
			},
		}
	}

	// First scan occupies both daemon-scoped permits and times out promptly.
	ctx1, cancel1 := context.WithCancel(context.Background())
	scan1Done := make(chan error, 1)
	go func() {
		_, err := md.CollectFleetStorageHygiene(ctx1)
		scan1Done <- err
	}()
	select {
	case <-bothBlocked:
	case <-time.After(2 * time.Second):
		close(releaseBlocked)
		cancel1()
		t.Fatal("timed out waiting for initial 2 stalled inspections to occupy permits")
	}
	cancel1()
	if err := <-scan1Done; !errors.Is(err, context.Canceled) {
		close(releaseBlocked)
		t.Fatalf("expected scan 1 context.Canceled, got %v", err)
	}

	// Subsequent scans while the first 2 inspections remain blocked must return
	// promptly without launching additional concurrent inspections.
	for i := 0; i < 4; i++ {
		start := time.Now()
		_, err := md.CollectFleetStorageHygiene(context.Background())
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			close(releaseBlocked)
			t.Fatalf("scan %d: expected context.DeadlineExceeded, got %v", i+2, err)
		}
		if elapsed > time.Second {
			close(releaseBlocked)
			t.Fatalf("scan %d: expected prompt deadline return, took %v", i+2, elapsed)
		}
	}

	if got := maxActive.Load(); got != 2 {
		close(releaseBlocked)
		t.Fatalf("expected aggregate active inspections bounded at 2 across canceled scans, got maxActive=%d", got)
	}
	if got := enteredTotal.Load(); got != 2 {
		close(releaseBlocked)
		t.Fatalf("expected no additional inspections to enter while permits were held, got enteredTotal=%d", got)
	}

	// Release blocked workers and confirm permits are cleanly reclaimed.
	close(releaseBlocked)
	select {
	case <-allExited:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for released stalled inspections to exit")
	}

	md.storageHygieneScanTimeout = 5 * time.Second
	md.storageHygieneTasksHook = func(_ []fleetHygieneScanTask) []fleetHygieneScanTask {
		return []fleetHygieneScanTask{
			{
				target:     "org/recovered-1",
				databaseID: "repo:org/recovered-1",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					return telemetry.DBStorageHygiene{Target: "org/recovered-1", DatabaseID: "repo:org/recovered-1", TotalBytes: 123}
				},
			},
			{
				target:     "org/recovered-2",
				databaseID: "repo:org/recovered-2",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					return telemetry.DBStorageHygiene{Target: "org/recovered-2", DatabaseID: "repo:org/recovered-2", TotalBytes: 456}
				},
			},
		}
	}
	rep, err := md.CollectFleetStorageHygiene(context.Background())
	if err != nil {
		t.Fatalf("expected scan after permit recovery to succeed, got %v", err)
	}
	if len(rep.Databases) != 2 || rep.TotalBytes != 579 {
		t.Fatalf("unexpected recovered report: %+v", rep)
	}
}

func TestMultiDaemon_CollectFleetStorageHygiene_OverlappingScanDoesNotStarveCompletedScan(t *testing.T) {
	md := newTestMultiDaemonForStorageTrends(t)
	md.storageHygieneWorkers = 2
	md.storageHygieneScanTimeout = 2 * time.Second

	aStarted := make(chan struct{})
	var aStartedCount atomic.Int64
	allowA1Finish := make(chan struct{})
	b1Entered := make(chan struct{})
	bBothEntered := make(chan struct{})
	var bEnteredCount atomic.Int64
	releaseB := make(chan struct{})
	bAllExited := make(chan struct{})
	var bExitedCount atomic.Int64

	var useScanB atomic.Bool
	md.storageHygieneTasksHook = func(_ []fleetHygieneScanTask) []fleetHygieneScanTask {
		if !useScanB.Load() {
			return []fleetHygieneScanTask{
				{
					target:     "org/a1",
					databaseID: "repo:org/a1",
					run: func(_, _ context.Context) telemetry.DBStorageHygiene {
						if aStartedCount.Add(1) == 2 {
							close(aStarted)
						}
						<-allowA1Finish
						return telemetry.DBStorageHygiene{Target: "org/a1", DatabaseID: "repo:org/a1", TotalBytes: 100}
					},
				},
				{
					target:     "org/a2",
					databaseID: "repo:org/a2",
					run: func(_, _ context.Context) telemetry.DBStorageHygiene {
						if aStartedCount.Add(1) == 2 {
							close(aStarted)
						}
						// Wait until scan B has actually grabbed the permit released by a1
						// before returning and letting B grab the second permit too.
						<-b1Entered
						return telemetry.DBStorageHygiene{Target: "org/a2", DatabaseID: "repo:org/a2", TotalBytes: 200}
					},
				},
			}
		}
		return []fleetHygieneScanTask{
			{
				target:     "org/b1",
				databaseID: "repo:org/b1",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					if n := bEnteredCount.Add(1); n == 1 {
						close(b1Entered)
					} else if n == 2 {
						close(bBothEntered)
					}
					<-releaseB
					if bExitedCount.Add(1) == 2 {
						close(bAllExited)
					}
					return telemetry.DBStorageHygiene{Target: "org/b1", DatabaseID: "repo:org/b1"}
				},
			},
			{
				target:     "org/b2",
				databaseID: "repo:org/b2",
				run: func(_, _ context.Context) telemetry.DBStorageHygiene {
					if n := bEnteredCount.Add(1); n == 1 {
						close(b1Entered)
					} else if n == 2 {
						close(bBothEntered)
					}
					<-releaseB
					if bExitedCount.Add(1) == 2 {
						close(bAllExited)
					}
					return telemetry.DBStorageHygiene{Target: "org/b2", DatabaseID: "repo:org/b2"}
				},
			},
		}
	}

	type scanResult struct {
		rep *telemetry.StorageHygieneReport
		err error
	}
	resA := make(chan scanResult, 1)
	go func() {
		rep, err := md.CollectFleetStorageHygiene(context.Background())
		resA <- scanResult{rep: rep, err: err}
	}()
	select {
	case <-aStarted:
	case <-time.After(2 * time.Second):
		close(allowA1Finish)
		close(releaseB)
		t.Fatal("timed out waiting for scan A tasks to start")
	}

	// Switch hook and launch scan B while scan A still holds both permits.
	useScanB.Store(true)
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	resB := make(chan error, 1)
	go func() {
		_, err := md.CollectFleetStorageHygiene(ctxB)
		resB <- err
	}()
	// Give scan B's workers a moment to queue on the semaphore before releasing a1.
	time.Sleep(25 * time.Millisecond)
	close(allowA1Finish)

	// Scan A must complete promptly with both DBs even though scan B steals both
	// permits as A's inspections finish and stalls inside B1/B2.
	select {
	case <-bBothEntered:
	case <-time.After(2 * time.Second):
		close(releaseB)
		t.Fatal("timed out waiting for scan B to acquire both permits from scan A")
	}
	select {
	case out := <-resA:
		if out.err != nil {
			close(releaseB)
			t.Fatalf("expected scan A to succeed despite scan B holding all permits, got %v", out.err)
		}
		if len(out.rep.Databases) != 2 || out.rep.TotalBytes != 300 {
			close(releaseB)
			t.Fatalf("unexpected scan A report: %+v", out.rep)
		}
	case <-time.After(500 * time.Millisecond):
		close(releaseB)
		t.Fatal("scan A blocked waiting for permits held by scan B after all A tasks were dispatched")
	}

	cancelB()
	if err := <-resB; !errors.Is(err, context.Canceled) {
		close(releaseB)
		t.Fatalf("expected scan B context.Canceled, got %v", err)
	}
	close(releaseB)
	select {
	case <-bAllExited:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scan B workers to exit")
	}
}

func TestMultiDaemon_SealedLeafGenerationsDebounce(t *testing.T) {
	md := newTestMultiDaemonForStorageTrends(t)
	dbWarn := func(files int) telemetry.DBStorageHygiene {
		db := telemetry.DBStorageHygiene{
			Target:             "traces-db",
			DatabaseID:         "aux:traces-db",
			HasLeafVlogCount:   true,
			SealedLeafLogFiles: files,
		}
		if files >= telemetry.StorageCritSealedLeafLogFiles {
			db.Warnings = []telemetry.StorageWarning{{
				Target:   "traces-db",
				Kind:     "sealed_leaf_generations",
				Severity: "critical",
				Count:    files,
				Message:  "traces-db: leaf_vlog critical",
			}}
		}
		return db
	}

	// 1. Single transient spike (e.g. immediately after pruning) is suppressed.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{dbWarn(190)}, true)
	if got := md.CachedStorageWatchdogSummary(telemetry.ProcessResourceHealth{}).WarningCount; got != 0 {
		t.Fatalf("expected transient single-scan sealed_leaf_generations spike to be suppressed, got %d warnings", got)
	}

	// 2. Recovery below threshold resets the streak.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{dbWarn(31)}, true)
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{dbWarn(190)}, true)
	if got := md.CachedStorageWatchdogSummary(telemetry.ProcessResourceHealth{}).WarningCount; got != 0 {
		t.Fatalf("expected streak reset after recovery so next single spike is suppressed, got %d warnings", got)
	}

	// 3. Persistent spike across 2 consecutive scans emits critical warning.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{dbWarn(190)}, true)
	sum := md.CachedStorageWatchdogSummary(telemetry.ProcessResourceHealth{})
	if sum.WarningCount != 1 || sum.Warnings[0].Kind != "sealed_leaf_generations" || sum.Warnings[0].Severity != "critical" {
		t.Fatalf("expected persistent 2-scan sealed_leaf_generations critical warning, got %+v", sum)
	}

	// 4. Subsequent recovery clears immediately.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{dbWarn(31)}, true)
	if got := md.CachedStorageWatchdogSummary(telemetry.ProcessResourceHealth{}).WarningCount; got != 0 {
		t.Fatalf("expected recovery below threshold to clear warning, got %d warnings", got)
	}

	// 5. Two databases sharing a display Target with distinct DatabaseIDs do not
	//    suppress one another's confirmed aggregate warning.
	aux := dbWarn(190)
	repo := telemetry.DBStorageHygiene{
		Target:             "traces-db",
		DatabaseID:         "repo:traces-db",
		HasLeafVlogCount:   true,
		SealedLeafLogFiles: 120,
		Warnings: []telemetry.StorageWarning{{
			Target:   "traces-db",
			Kind:     "sealed_leaf_generations",
			Severity: "critical",
			Count:    120,
			Message:  "repo traces-db: leaf_vlog critical",
		}},
	}
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{aux}, true)
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{aux}, true)
	repCollision := telemetry.AggregateStorageHygiene(aux, repo)
	md.applyWatchdogObservations(repCollision, true, md.BeginWatchdogScan())
	var leafWarnings int
	for _, w := range repCollision.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			leafWarnings++
			if w.Count != 190 {
				t.Fatalf("expected only confirmed aux:traces-db (190) in aggregate warnings, got %+v", repCollision.Warnings)
			}
		}
	}
	if leafWarnings != 1 {
		t.Fatalf("expected exactly 1 confirmed sealed_leaf_generations aggregate warning, got %d: %+v", leafWarnings, repCollision.Warnings)
	}
}
