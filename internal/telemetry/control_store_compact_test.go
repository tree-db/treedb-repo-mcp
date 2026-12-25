package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func syntheticIncompressibleText(seed int, targetLen int) string {
	var b strings.Builder
	b.Grow(targetLen + 64)
	for block := 0; b.Len() < targetLen; block++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("churn-%d-%d", seed, block)))
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	s := b.String()
	if len(s) > targetLen {
		return s[:targetLen]
	}
	return s
}

func dirTotalBytesForTest(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("Walk(%s): %v", dir, err)
	}
	return total
}

func TestControlStore_CompactIfNeeded_5000WriteChurn(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() {
		if cs != nil {
			_ = cs.Close()
		}
	}()

	ctx := context.Background()

	// Record 4,000 events/turns (80% of 5,000) in periodic durable flushes so
	// COW leaf_vlog, value_vlog, and index.db pages accumulate realistic churn.
	const oldEvents = 3980
	const oldTurns = 20
	const keepEvents = 980
	const keepTurns = 20

	for i := 0; i < oldEvents; i++ {
		argsPad := syntheticIncompressibleText(i, 640)
		respPad := syntheticIncompressibleText(i+100000, 440)
		if err := cs.RecordEvent(EventInput{
			Tool:            "search_code",
			Repo:            fmt.Sprintf("snissn/repo-%d", i%4),
			AgentID:         fmt.Sprintf("agent-%02d", i%10),
			SessionID:       fmt.Sprintf("sess-%02d", i%10),
			QueryPreview:    fmt.Sprintf("old query %d", i),
			ArgsSanitized:   fmt.Sprintf(`{"q":"old-%d","p":"%s"}`, i, argsPad),
			ResponsePreview: fmt.Sprintf(`{"hits":3,"p":"%s"}`, respPad),
			LatencyMs:       int64(2 + i%20),
			Hits:            3,
		}); err != nil {
			t.Fatalf("RecordEvent old %d: %v", i, err)
		}
		if (i+1)%400 == 0 {
			if err := cs.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable old batch %d: %v", i, err)
			}
		}
	}
	for i := 0; i < oldTurns; i++ {
		if _, err := cs.RecordTurn(ctx, TurnInput{
			AgentID:   fmt.Sprintf("agent-%02d", i%10),
			SessionID: fmt.Sprintf("sess-%02d", i%10),
			Repo:      fmt.Sprintf("snissn/repo-%d", i%4),
			Status:    "working",
			Summary:   fmt.Sprintf("old turn %d %s", i, syntheticIncompressibleText(i+200000, 180)),
		}); err != nil {
			t.Fatalf("RecordTurn old %d: %v", i, err)
		}
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable after old batch: %v", err)
	}

	written, err := cs.ListTurns(TurnFilter{Limit: oldTurns + 1})
	if err != nil {
		t.Fatal(err)
	}
	distinct := make(map[string]bool, oldTurns)
	for _, turn := range written {
		distinct[turn.ID] = true
	}
	if len(written) != oldTurns || len(distinct) != oldTurns {
		t.Fatalf("before close: got %d turns (%d distinct), want %d", len(written), len(distinct), oldTurns)
	}

	// Seal the old cohort before appending retained records. On a cold open
	// the cached writer cannot resume the old segment. Prune then leaves a
	// wholly dead source for GC instead of a mixed segment whose rewrite may
	// still be protected by the alternate durable root on a no-WAL checkpoint.
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	cs = nil
	dbDir := filepath.Join(dir, "db")
	// A clean reopen can reuse the prior writer via its RID watermark
	// token. Drop only the closed fixture's advisory cache so Open scans
	// segment headers and starts a new writer without that token.
	if err := os.Remove(filepath.Join(dbDir, "vlog_rid_watermark.json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	cs, err = OpenControlStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Advance past the Unix second boundary so Prune cleanly separates the old
	// 80% from the retained 20% using the real created_at secondary index.
	cutUnix := time.Now().UTC().Unix() + 1
	for time.Now().UTC().Unix() < cutUnix {
		time.Sleep(25 * time.Millisecond)
	}

	keptTurnSummaries := make(map[string]bool, keepTurns)
	for i := 0; i < keepEvents; i++ {
		argsPad := syntheticIncompressibleText(i+300000, 640)
		respPad := syntheticIncompressibleText(i+400000, 440)
		if err := cs.RecordEvent(EventInput{
			Tool:            "find_symbol",
			Repo:            fmt.Sprintf("snissn/repo-%d", i%4),
			AgentID:         fmt.Sprintf("keep-agent-%02d", i%10),
			SessionID:       fmt.Sprintf("keep-sess-%02d", i%10),
			QueryPreview:    fmt.Sprintf("keep query %d", i),
			ArgsSanitized:   fmt.Sprintf(`{"q":"keep-%d","p":"%s"}`, i, argsPad),
			ResponsePreview: fmt.Sprintf(`{"hits":1,"p":"%s"}`, respPad),
			LatencyMs:       5,
			Hits:            1,
		}); err != nil {
			t.Fatalf("RecordEvent keep %d: %v", i, err)
		}
		if (i+1)%400 == 0 {
			if err := cs.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable keep batch %d: %v", i, err)
			}
		}
	}
	for i := 0; i < keepTurns; i++ {
		summary := fmt.Sprintf("keep turn %d retained after compaction", i)
		rec, err := cs.RecordTurn(ctx, TurnInput{
			AgentID:   fmt.Sprintf("keep-agent-%02d", i%10),
			SessionID: fmt.Sprintf("keep-sess-%02d", i%10),
			Repo:      fmt.Sprintf("snissn/repo-%d", i%4),
			Status:    "done",
			Summary:   summary,
		})
		if err != nil {
			t.Fatalf("RecordTurn keep %d: %v", i, err)
		}
		keptTurnSummaries[rec.ID] = true
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable after keep batch: %v", err)
	}

	// Snapshot storage usage before Prune: deleting 4,000 records individually
	// takes long enough under -race that TreeDB background maintenance can
	// already reclaim sealed old-cohort value-log and leaf-log segments before
	// preUsage below.
	prePruneUsage := store.ScanDBDirStorageUsage(dbDir)
	prePruneBytes := dirTotalBytesForTest(t, dbDir)

	// Prune exactly the old 80% (4,000 records).
	pruneNow := time.Unix(cutUnix, 0).UTC().Add(time.Hour)
	delEvents, delTurns, err := cs.Prune(pruneNow, time.Hour, time.Hour)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if delEvents != oldEvents || delTurns != oldTurns {
		t.Fatalf("Prune deleted (%d events, %d turns), want (%d, %d)", delEvents, delTurns, oldEvents, oldTurns)
	}

	preUsage := store.ScanDBDirStorageUsage(dbDir)
	preBytes := dirTotalBytesForTest(t, dbDir)
	if preBytes <= 0 {
		t.Fatalf("expected non-zero pre-compact disk usage, got %d", preBytes)
	}

	// CompactIfNeeded must clear actionable debt and shrink reclaimable storage
	// (index.db + leaf_vlog + value_vlog) >= 40%, as well as total directory
	// bytes >= 40% from the pre-prune/pre-compact peak (ProfileCommandWALDurable
	// keeps a fixed ~8–12 MiB ring of preallocated wal/commit-l0-*.log segments
	// that can exceed remaining idx+leaf+vlog once background maintenance runs
	// during the slow -race Prune loop).
	stats, err := cs.CompactIfNeeded(ctx)
	if err != nil {
		t.Fatalf("CompactIfNeeded(1): %v", err)
	}
	if stats.Deferred || !stats.Compacted {
		t.Fatalf("expected first CompactIfNeeded to compact bloated control-db, got %+v", stats)
	}
	postUsage := store.ScanDBDirStorageUsage(dbDir)
	postBytes := dirTotalBytesForTest(t, dbDir)
	peakBytes := max(prePruneBytes, preBytes)
	reductionPct := float64(preBytes-postBytes) * 100.0 / float64(preBytes)
	peakReductionPct := float64(peakBytes-postBytes) * 100.0 / float64(max(peakBytes, 1))
	storagePreBytes := preUsage.IndexDBBytes + preUsage.LeafLogBytes + preUsage.ValueLogBytes
	storagePostBytes := postUsage.IndexDBBytes + postUsage.LeafLogBytes + postUsage.ValueLogBytes
	storageReductionPct := float64(storagePreBytes-storagePostBytes) * 100.0 / float64(max(storagePreBytes, 1))
	t.Logf("control-db 5000-churn compaction: prePrune=%d B pre=%d B (idx=%d leaf=%d prePruneVlog=%d preCompactVlog=%d) post=%d B (idx=%d leaf=%d vlog=%d) reduction=%.1f%% peakReduction=%.1f%% storageReduction=%.1f%% leafPackUnsupported=%v beforeDebt=%+v remainingDebt=%+v",
		prePruneBytes, preBytes, preUsage.IndexDBBytes, preUsage.LeafLogBytes, prePruneUsage.ValueLogBytes, preUsage.ValueLogBytes,
		postBytes, postUsage.IndexDBBytes, postUsage.LeafLogBytes, postUsage.ValueLogBytes,
		reductionPct, peakReductionPct, storageReductionPct, stats.LeafPackUnsupported, stats.BeforeDebt, stats.RemainingDebt)
	if runtime.GOOS == "linux" && stats.LeafPackUnsupported {
		t.Fatalf("expected leaf-generation-pack to be supported on Linux, got LeafPackUnsupported=true")
	}
	if !stats.LeafPackUnsupported {
		// The post-apply audit may find residual GC. A follow-up pass
		// must demonstrate physical progress before we accept it.
		d := stats.RemainingDebt
		onlyPendingVlogGC := d.ValueLogGCSegments > 0 &&
			d.ValueLogRewriteSegments == 0 && d.ValueLogCodecUpgradeSegments == 0 &&
			d.LeafPackGenerations == 0 && d.LeafGCGenerations == 0 &&
			d.ZeroByteValueLogFiles == 0 && !d.IndexVacuumRequired
		if !d.Empty() && !onlyPendingVlogGC {
			t.Fatalf("expected RemainingDebt.Empty() after compaction, got %+v", stats.RemainingDebt)
		}
		if peakReductionPct < 40.0 || storageReductionPct < 40.0 {
			t.Fatalf("expected >= 40%% peak total and reclaimable storage reduction, got peak=%.1f%% (peak=%d B, post=%d B) storage=%.1f%% (pre=%d B, post=%d B) rawPre=%.1f%%",
				peakReductionPct, peakBytes, postBytes, storageReductionPct, storagePreBytes, storagePostBytes, reductionPct)
		}
	} else {
		// On non-Linux platforms (e.g. darwin), gomap marks cross-parent no-replace
		// leaf-generation-pack as unsupported; verify zero remaining actionable debt
		// and >= 40% reduction across the reclaimable non-leaf-pack storage footprint.
		if hasActionableCompactDebt(stats.RemainingDebt, true) {
			t.Fatalf("expected zero actionable debt after compaction on platform without leaf-pack, got %+v", stats.RemainingDebt)
		}
		preNonLeaf := preBytes - preUsage.LeafLogBytes
		postNonLeaf := postBytes - postUsage.LeafLogBytes
		nonLeafReductionPct := float64(preNonLeaf-postNonLeaf) * 100.0 / float64(max(preNonLeaf, 1))
		idxReductionPct := float64(preUsage.IndexDBBytes-postUsage.IndexDBBytes) * 100.0 / float64(max(preUsage.IndexDBBytes, 1))
		t.Logf("non-linux compaction verification: index.db reduction=%.1f%% non-leaf reduction=%.1f%%", idxReductionPct, nonLeafReductionPct)
		if nonLeafReductionPct < 40.0 {
			t.Fatalf("expected >= 40%% non-leaf disk reduction on platform without leaf-pack, got %.1f%% (pre=%d B, post=%d B)", nonLeafReductionPct, preNonLeaf, postNonLeaf)
		}
	}

	// Require convergence to a non-deferred no-op. Compacted alone
	// does not imply the planner's candidate was actually reclaimed.
	stats2, err := cs.CompactIfNeeded(ctx)
	if err != nil {
		t.Fatalf("CompactIfNeeded(2): %v", err)
	}
	if stats2.Deferred {
		t.Fatalf("expected second CompactIfNeeded not to defer, got %+v", stats2)
	}
	if stats2.Compacted {
		if (stats2.BeforeDebt.ValueLogRewriteSegments == 0 && stats2.BeforeDebt.ValueLogGCSegments == 0) || stats2.AfterBytes >= stats2.BeforeBytes {
			t.Fatalf("expected second CompactIfNeeded to be a no-op (Compacted=false, Deferred=false), got %+v", stats2)
		}
		t.Logf("second CompactIfNeeded reclaimed newly sealed value-log segment: before=%d B after=%d B reclaimed=%d B",
			stats2.BeforeBytes, stats2.AfterBytes, stats2.ReclaimedBytes)
		if hasActionableCompactDebt(stats2.RemainingDebt, stats2.LeafPackUnsupported) {
			t.Fatalf("expected RemainingDebt.Empty() after second call reclamation, got %+v", stats2.RemainingDebt)
		}
		stats3, err := cs.CompactIfNeeded(ctx)
		if err != nil {
			t.Fatalf("CompactIfNeeded(3): %v", err)
		}
		if stats3.Compacted || stats3.Deferred {
			t.Fatalf("expected third CompactIfNeeded to be a no-op (Compacted=false, Deferred=false), got %+v", stats3)
		}
		if hasActionableCompactDebt(stats3.RemainingDebt, stats3.LeafPackUnsupported) {
			t.Fatalf("expected RemainingDebt.Empty() on third call, got %+v", stats3.RemainingDebt)
		}
	} else if hasActionableCompactDebt(stats2.RemainingDebt, stats2.LeafPackUnsupported) {
		t.Fatalf("expected RemainingDebt.Empty() on second call, got %+v", stats2.RemainingDebt)
	}

	finalUsage := store.ScanDBDirStorageUsage(dbDir)
	if finalUsage.ValueLogBytes >= prePruneUsage.ValueLogBytes {
		t.Fatalf("expected value-log reclamation after pruning the sealed cohort: prePrune=%d preCompact=%d after=%d", prePruneUsage.ValueLogBytes, preUsage.ValueLogBytes, finalUsage.ValueLogBytes)
	}
	// Verify all remaining records are readable.
	turns, err := cs.ListTurns(TurnFilter{Limit: keepTurns + 50})
	if err != nil {
		t.Fatalf("ListTurns after compact: %v", err)
	}
	if len(turns) != keepTurns {
		t.Fatalf("ListTurns len=%d, want %d", len(turns), keepTurns)
	}
	for _, tr := range turns {
		if !keptTurnSummaries[tr.ID] {
			t.Fatalf("unexpected turn ID after compact: %s", tr.ID)
		}
	}
	events, err := cs.ListEvents(EventFilter{Limit: keepEvents + 50})
	if err != nil {
		t.Fatalf("ListEvents after compact: %v", err)
	}
	if len(events) != keepEvents {
		t.Fatalf("ListEvents len=%d, want %d", len(events), keepEvents)
	}

	// Reopen durability check after compaction.
	if err := cs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cs = nil

	cs2, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("reopen OpenControlStore: %v", err)
	}
	defer cs2.Close()

	reopenedTurns, err := cs2.ListTurns(TurnFilter{Limit: keepTurns + 50})
	if err != nil || len(reopenedTurns) != keepTurns {
		t.Fatalf("after reopen ListTurns len=%d err=%v, want %d", len(reopenedTurns), err, keepTurns)
	}
	for _, tr := range reopenedTurns {
		if !keptTurnSummaries[tr.ID] {
			t.Fatalf("unexpected turn ID after reopen: %s", tr.ID)
		}
	}
	reopenedEvents, err := cs2.ListEvents(EventFilter{Limit: keepEvents + 50})
	if err != nil || len(reopenedEvents) != keepEvents {
		t.Fatalf("after reopen ListEvents len=%d err=%v, want %d", len(reopenedEvents), err, keepEvents)
	}
}

func TestControlStore_CompactIfNeeded_ConcurrentDashboardLatency(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	ctx := context.Background()

	// Seed churn + prune so CompactIfNeeded performs real compaction work while
	// keeping the retained working set realistic so even under -race instrumentation
	// DashboardSnapshotFiltered reflects lock-free latency rather than -race scan overhead.
	for i := 0; i < 1600; i++ {
		if err := cs.RecordEvent(EventInput{
			Tool:          "search_code",
			Repo:          "snissn/treedb-repo-mcp",
			AgentID:       fmt.Sprintf("seed-%02d", i%8),
			SessionID:     fmt.Sprintf("sess-%02d", i%8),
			ArgsSanitized: fmt.Sprintf(`{"i":%d,"pad":"%s"}`, i, syntheticIncompressibleText(i, 480)),
			LatencyMs:     4,
			Hits:          2,
		}); err != nil {
			t.Fatalf("seed RecordEvent %d: %v", i, err)
		}
		if (i+1)%400 == 0 {
			if err := cs.SyncDurable(); err != nil {
				t.Fatalf("seed SyncDurable: %v", err)
			}
		}
	}
	cutUnix := time.Now().UTC().Unix() + 1
	for time.Now().UTC().Unix() < cutUnix {
		time.Sleep(25 * time.Millisecond)
	}
	for i := 0; i < 20; i++ {
		if err := cs.RecordEvent(EventInput{
			Tool:      "find_symbol",
			Repo:      "snissn/treedb-repo-mcp",
			AgentID:   "keep-agent",
			SessionID: "keep-sess",
			LatencyMs: 3,
			Hits:      1,
		}); err != nil {
			t.Fatalf("seed keep RecordEvent %d: %v", i, err)
		}
	}
	if _, err := cs.RecordTurn(ctx, TurnInput{
		AgentID:   "keep-agent",
		SessionID: "keep-sess",
		Repo:      "snissn/treedb-repo-mcp",
		Status:    "working",
		Summary:   "baseline turn for concurrent latency test",
	}); err != nil {
		t.Fatalf("seed RecordTurn: %v", err)
	}
	if _, _, err := cs.Prune(time.Unix(cutUnix, 0).UTC().Add(time.Hour), time.Hour, 0); err != nil {
		t.Fatalf("Prune: %v", err)
	}

	stopReaders := make(chan struct{})
	stopWriter := make(chan struct{})
	var compactionActive atomic.Bool
	var latMu sync.Mutex
	latencies := make([]time.Duration, 0, 512)
	overlapLatencies := make([]time.Duration, 0, 512)
	var coordReadOps atomic.Int64
	var errCount atomic.Int64
	var errMu sync.Mutex
	var firstErrs []string
	recordErr := func(tag string, err error) {
		errCount.Add(1)
		errMu.Lock()
		if len(firstErrs) < 8 {
			firstErrs = append(firstErrs, fmt.Sprintf("%s: %v", tag, err))
		}
		errMu.Unlock()
	}

	var readerWG sync.WaitGroup
	// Continuous dashboard readers measuring per-call latency across both
	// write-contended and settling compaction phases.
	for r := 0; r < 2; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				wasActive := compactionActive.Load()
				start := time.Now()
				_, _, _, _, _ = cs.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "", 20, 20)
				d := time.Since(start)
				isActive := compactionActive.Load()
				latMu.Lock()
				latencies = append(latencies, d)
				if wasActive || isActive {
					overlapLatencies = append(overlapLatencies, d)
				}
				latMu.Unlock()
				time.Sleep(200 * time.Microsecond)
			}
		}()
	}

	// Continuous coordination reader verifying ListLeases/ListMessages/InspectCollections
	// stay unblocked even while coord writers wait on writeFence.
	if cs.Coord() != nil {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				_ = cs.Coord().ListLeases(ctx, coord.LeaseFilter{Limit: 20})
				_ = cs.Coord().ListMessages(ctx, coord.MessageListOptions{Limit: 20})
				_ = cs.Coord().InspectCollections()
				coordReadOps.Add(1)
				time.Sleep(500 * time.Microsecond)
			}
		}()
	}

	// Continuous passive event + coord writer during overlapping compaction attempts.
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopWriter:
				return
			default:
			}
			if err := cs.RecordEvent(EventInput{
				Tool:      "search_code",
				Repo:      "snissn/treedb-repo-mcp",
				AgentID:   "concurrent-writer",
				SessionID: "concurrent-sess",
				LatencyMs: 2,
				Hits:      1,
			}); err != nil {
				recordErr("RecordEvent", err)
			}
			if i%2 == 0 && cs.Coord() != nil {
				if _, err := cs.Coord().SendMessage(ctx, coord.SendMessageInput{
					FromAgentID: "concurrent-writer",
					ToAgentID:   "keep-agent",
					Repo:        "snissn/treedb-repo-mcp",
					Subject:     "compact-overlap",
					Body:        fmt.Sprintf("msg %d", i),
				}); err != nil {
					recordErr("Coord.SendMessage", err)
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	// Phase 1: Two overlapping CompactIfNeeded goroutines under continuous
	// RecordEvent + coord writes must serialize cleanly and either compact or defer
	// without surfacing transient root-publish errors.
	var compactWG sync.WaitGroup
	var compactedAny atomic.Bool
	var deferredAny atomic.Bool
	compactionActive.Store(true)
	for c := 0; c < 2; c++ {
		compactWG.Add(1)
		go func() {
			defer compactWG.Done()
			st, err := cs.CompactIfNeeded(ctx)
			if err != nil {
				recordErr("CompactIfNeeded", err)
				return
			}
			if st.Compacted {
				compactedAny.Store(true)
			}
			if st.Deferred {
				deferredAny.Store(true)
			}
		}()
	}
	compactWG.Wait()
	compactionActive.Store(false)

	// Stop the write burst while keeping dashboard + coord readers active so a
	// deferred pass completes compaction with concurrent readers still active.
	close(stopWriter)
	writerWG.Wait()

	if !compactedAny.Load() {
		compactionActive.Store(true)
		st, err := cs.CompactIfNeeded(ctx)
		compactionActive.Store(false)
		if err != nil {
			recordErr("CompactIfNeeded(post-burst)", err)
		} else if st.Compacted {
			compactedAny.Store(true)
		}
	}

	close(stopReaders)
	readerWG.Wait()

	if errCount.Load() > 0 {
		t.Fatalf("unexpected concurrent errors (%d): %v", errCount.Load(), firstErrs)
	}
	if !compactedAny.Load() {
		t.Fatalf("expected CompactIfNeeded to compact control-db (deferredAny=%v)", deferredAny.Load())
	}
	if cs.Coord() != nil && coordReadOps.Load() == 0 {
		t.Fatalf("expected concurrent coord read samples during compaction")
	}
	if len(overlapLatencies) < 10 {
		t.Fatalf("expected >= 10 overlapping dashboard read samples during active compaction, got %d (total=%d)", len(overlapLatencies), len(latencies))
	}
	sort.Slice(overlapLatencies, func(i, j int) bool { return overlapLatencies[i] < overlapLatencies[j] })
	p99Idx := int(float64(len(overlapLatencies)-1) * 0.99)
	p99 := overlapLatencies[p99Idx]
	maxP99 := 15 * time.Millisecond
	if testRaceEnabled {
		// Go's race detector adds 5-10x instrumentation and GC overhead while
		// live writers now run concurrently with CompactIfNeeded without a
		// writeMu stall (and CI runs all packages in parallel on 2 vCPUs);
		// keep a strict non-blocking bound while enforcing < 15ms on non-race builds.
		maxP99 = 500 * time.Millisecond
	}
	t.Logf("concurrent dashboard reads overlapping CompactIfNeeded: overlap_samples=%d total_samples=%d coord_reads=%d p50=%s p99=%s max=%s deferredDuringBurst=%v (race=%v, limit=%s)",
		len(overlapLatencies), len(latencies), coordReadOps.Load(), overlapLatencies[len(overlapLatencies)/2], p99, overlapLatencies[len(overlapLatencies)-1], deferredAny.Load(), testRaceEnabled, maxP99)
	if p99 >= maxP99 {
		t.Fatalf("overlapping dashboard p99 read latency during CompactIfNeeded = %s, want < %s", p99, maxP99)
	}

	// Deterministic non-blocking verification: hold compactMu + writeMu + syncMu
	// AND start a blocked coord.SendMessage writer waiting on writeMu.RLock().
	// Verify BOTH DashboardSnapshotFiltered AND coord readers (ListLeases,
	// ListMessages, InspectCollections) complete promptly without stalling!
	cs.compactMu.Lock()
	cs.writeMu.Lock()
	cs.syncMu.Lock()

	blockedCoordWriteDone := make(chan error, 1)
	if cs.Coord() != nil {
		go func() {
			_, err := cs.Coord().SendMessage(ctx, coord.SendMessageInput{
				FromAgentID: "fenced-writer",
				ToAgentID:   "keep-agent",
				Repo:        "snissn/treedb-repo-mcp",
				Subject:     "fence-order-test",
				Body:        "must wait on writeFence before acquiring coord.mu.Lock()",
			})
			blockedCoordWriteDone <- err
		}()
		// Give SendMessage time to block on writeMu.RLock() before coord readers run.
		time.Sleep(15 * time.Millisecond)
	}

	readDone := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		_, _, _, _, _ = cs.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "", 20, 20)
		if cs.Coord() != nil {
			_ = cs.Coord().ListLeases(ctx, coord.LeaseFilter{Limit: 20})
			_ = cs.Coord().ListMessages(ctx, coord.MessageListOptions{Limit: 20})
			_ = cs.Coord().InspectCollections()
		}
		readDone <- time.Since(start)
	}()
	select {
	case d := <-readDone:
		cs.syncMu.Unlock()
		cs.writeMu.Unlock()
		cs.compactMu.Unlock()
		if d >= maxP99 {
			t.Fatalf("dashboard+coord read latency while compactMu+writeMu+syncMu held & coord writer blocked = %s, want < %s", d, maxP99)
		}
	case <-time.After(250 * time.Millisecond):
		cs.syncMu.Unlock()
		cs.writeMu.Unlock()
		cs.compactMu.Unlock()
		t.Fatal("dashboard or coord readers stalled while compactMu+writeMu+syncMu were held and a coord writer was queued")
	}
	if cs.Coord() != nil {
		select {
		case err := <-blockedCoordWriteDone:
			if err != nil {
				t.Fatalf("blocked coord.SendMessage failed after releasing fence: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked coord.SendMessage did not complete after releasing writeMu")
		}
	}
}

func TestControlStore_CompactIfNeeded_ConcurrentCloseSafety(t *testing.T) {
	for iter := 0; iter < 3; iter++ {
		dir := t.TempDir()
		cs, err := OpenControlStore(dir)
		if err != nil {
			t.Fatalf("iter %d OpenControlStore: %v", iter, err)
		}
		for i := 0; i < 400; i++ {
			_ = cs.RecordEvent(EventInput{
				Tool:      "search_code",
				Repo:      "snissn/treedb-repo-mcp",
				LatencyMs: 2,
			})
			if (i+1)%100 == 0 {
				_ = cs.SyncDurable()
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				_, _ = cs.CompactIfNeeded(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _, _, _, _ = cs.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "", 10, 10)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_ = cs.RecordEvent(EventInput{Tool: "find_symbol", Repo: "snissn/treedb-repo-mcp"})
			}
		}()

		time.Sleep(5 * time.Millisecond)
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- cs.Close()
		}()
		cancel()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("iter %d Close failed: %v", iter, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("iter %d Close deadlocked during concurrent CompactIfNeeded", iter)
		}
		wg.Wait()

		// Post-Close CompactIfNeeded must be a safe no-op.
		st, err := cs.CompactIfNeeded(context.Background())
		if err != nil || st.Compacted {
			t.Fatalf("iter %d post-Close CompactIfNeeded = (%+v, %v), want no-op nil error", iter, st, err)
		}
	}
}

func TestControlStore_CompactIfNeeded_IdempotentAfterPruningAllEvents(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	ctx := context.Background()
	pad := strings.Repeat("fallback-retire-", 32)
	for i := 0; i < 600; i++ {
		if err := cs.RecordEvent(EventInput{
			Tool:            "search_code",
			Repo:            "org/demo",
			AgentID:         fmt.Sprintf("agent-%03d", i%64),
			SessionID:       fmt.Sprintf("sess-%03d", i%64),
			ClientName:      fmt.Sprintf("client-%02d", i%8),
			Model:           fmt.Sprintf("model-%02d", i%8),
			ErrorType:       fmt.Sprintf("err-%02d", i%8),
			QueryPreview:    fmt.Sprintf("query-%04d-%s", i, pad[:64]),
			ArgsSanitized:   fmt.Sprintf(`{"i":%d,"p":"%s"}`, i, pad),
			ResponsePreview: fmt.Sprintf(`{"i":%d,"r":"%s"}`, i, pad[:256]),
			LatencyMs:       3,
			IsError:         i%2 == 0,
			ZeroHits:        i%3 == 0,
		}); err != nil {
			t.Fatalf("RecordEvent %d: %v", i, err)
		}
		if (i+1)%150 == 0 {
			if err := cs.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable: %v", err)
			}
		}
	}

	// Exercise application-level pruning and compaction without assuming which
	// of TreeDB's two durable root slots the buffered deletes leave populated.
	delEvents, _, err := cs.Prune(time.Now().UTC().Add(100*24*time.Hour), 30*24*time.Hour, 90*24*time.Hour)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if delEvents != 600 {
		t.Fatalf("Prune deleted %d events, want 600", delEvents)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable after prune: %v", err)
	}

	// Full CompactIfNeeded followed immediately by a second CompactIfNeeded must
	// compact once and then be a strict idempotent no-op.
	st1, err := cs.CompactIfNeeded(ctx)
	if err != nil {
		t.Fatalf("CompactIfNeeded(1): %v", err)
	}
	if !st1.Compacted {
		t.Fatalf("expected first CompactIfNeeded to compact remaining index debt, got %+v", st1)
	}
	st2, err := cs.CompactIfNeeded(ctx)
	if err != nil {
		t.Fatalf("CompactIfNeeded(2): %v", err)
	}
	if st2.Compacted || st2.Deferred {
		t.Fatalf("expected second CompactIfNeeded to be an idempotent no-op, got %+v", st2)
	}
}

func TestControlStore_CompactIfNeeded_SettlesRetiringFallbackLeafGeneration(t *testing.T) {
	// Create two known durable roots on the same TreeDB backend used by the
	// ControlStore. Each all-key rewrite is one synchronous root publication.
	// Short leaf-log segments ensure whole segments belong to the old root.
	// A collection-level Prune instead makes many publications; it need not
	// leave any sealed generation reachable only from the alternate slot.
	dir := t.TempDir()
	ctx := context.Background()
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.DisableBackgroundPrune = true
	// Enable generational leaf-segment target sizing (with the background loop
	// disabled below) so the 8 KiB LeafSegmentTargetBytes rotates lane 0 into
	// sealed generations even when per-worker leaf-log lanes are byte-gated.
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationHotWarmCold
	// Exercise parallel leaf writers even on single-CPU runners where
	// automatic worker selection leaves just one writable generation.
	if prev := runtime.GOMAXPROCS(0); prev < 2 {
		runtime.GOMAXPROCS(2)
		t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	}
	opts.FlushApplyConcurrency = 2
	opts.ValueLog.Generational.LeafSegmentTargetBytes = 8 << 10
	t.Setenv("TREEDB_DISABLE_VLOG_GENERATION_LOOP", "1") // the test advances maintenance explicitly
	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeDB(); err != nil {
			t.Errorf("close backend: %v", err)
		}
	})
	cs := &ControlStore{backend: backend}
	const n = 512
	write := func(v byte) {
		t.Helper()
		b := backend.NewBatch()
		defer b.Close()
		for i := 0; i < n; i++ {
			key := []byte(fmt.Sprintf("key-%04d", i))
			val := []byte(syntheticIncompressibleText(i+int(v)*n, 192))
			if err := b.Set(key, val); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.WriteSync(); err != nil {
			t.Fatal(err)
		}
	}
	write(0)
	if err := backend.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	write(1)
	// Ordinary LeafGenerationGC (ConvergeFallback: false) leaves those dead
	// sealed generations in state="retiring" behind the fallback slot.
	ordinaryGC, err := cs.backend.LeafGenerationGC(ctx, backenddb.LeafGenerationGCOptions{
		DetachSealedCurrentWriters: true,
	})
	if err != nil {
		t.Fatalf("ordinary LeafGenerationGC: %v", err)
	}
	if ordinaryGC.GenerationsRetiring == 0 {
		t.Fatalf("expected ordinary LeafGenerationGC without ConvergeFallback to leave retiring generations behind fallback slot, got %+v", ordinaryGC)
	}

	// settleRetiringLeafGenerationsLocked must converge the fallback slot and
	// reclaim those retiring generations in one pass.
	storageStats := backenddb.CompactStorageStats{
		LeafGenerationGC: ordinaryGC,
		RemainingDebt: backenddb.CompactStorageDebt{
			LeafGCGenerations: ordinaryGC.GenerationsRetiring,
		},
	}
	cs.compactMu.Lock()
	cs.mu.RLock()
	cs.writeMu.Lock()
	cs.syncMu.Lock()
	settled := cs.settleRetiringLeafGenerationsLocked(ctx, &storageStats)
	cs.syncMu.Unlock()
	cs.writeMu.Unlock()
	cs.mu.RUnlock()
	cs.compactMu.Unlock()

	if !settled {
		t.Fatalf("expected settleRetiringLeafGenerationsLocked to run and settle retiring generations")
	}
	if storageStats.LeafGenerationGC.GenerationsRetiring != 0 {
		t.Fatalf("expected GenerationsRetiring=0 after fallback-converging settle, got %+v", storageStats.LeafGenerationGC)
	}
	if storageStats.LeafGenerationGC.GenerationsDeleted <= ordinaryGC.GenerationsDeleted || storageStats.LeafGenerationGC.BytesDeleted <= ordinaryGC.BytesDeleted {
		t.Fatalf("expected fallback-converging settle to reclaim retiring generations, ordinary=%+v settled=%+v", ordinaryGC, storageStats.LeafGenerationGC)
	}

	// Reclamation must not delete any leaf in the current generation.
	for i := 0; i < n; i++ {
		got, err := backend.Get([]byte(fmt.Sprintf("key-%04d", i)))
		if err != nil || string(got) != syntheticIncompressibleText(i+n, 192) {
			t.Fatalf("bad current value %d: %q, %v", i, got, err)
		}
	}
}

func TestOpenControlStore_EnablesTreeDBSelfMaintenance(t *testing.T) {
	dbDir := t.TempDir()
	defaults := treedb.OptionsForSemantic(treedb.ProfileCommandWALDurable, dbDir)
	opts := buildControlStoreTreeDBOptions(dbDir)
	if opts.BackgroundCheckpointInterval != defaults.BackgroundCheckpointInterval {
		t.Fatalf("control-db BackgroundCheckpointInterval = %v, want profile default %v", opts.BackgroundCheckpointInterval, defaults.BackgroundCheckpointInterval)
	}
	if opts.BackgroundCheckpointInterval == -1 {
		t.Fatalf("control-db BackgroundCheckpointInterval = -1 (disabled), want profile default")
	}
	if opts.BackgroundCheckpointIdleDuration != defaults.BackgroundCheckpointIdleDuration {
		t.Fatalf("control-db BackgroundCheckpointIdleDuration = %v, want profile default %v", opts.BackgroundCheckpointIdleDuration, defaults.BackgroundCheckpointIdleDuration)
	}
	if opts.BackgroundCheckpointIdleDuration == -1 {
		t.Fatalf("control-db BackgroundCheckpointIdleDuration = -1 (disabled), want profile default")
	}
	if opts.BackgroundIndexVacuumInterval != defaults.BackgroundIndexVacuumInterval {
		t.Fatalf("control-db BackgroundIndexVacuumInterval = %v, want profile default %v", opts.BackgroundIndexVacuumInterval, defaults.BackgroundIndexVacuumInterval)
	}
	if opts.BackgroundIndexVacuumInterval == 5*time.Minute {
		t.Fatalf("control-db BackgroundIndexVacuumInterval = 5m (legacy override), want profile default")
	}
	if opts.ValueLog.Generational.Policy != defaults.ValueLog.Generational.Policy {
		t.Fatalf("control-db ValueLog.Generational.Policy = %v, want profile default %v", opts.ValueLog.Generational.Policy, defaults.ValueLog.Generational.Policy)
	}
	if opts.ValueLog.Generational.Policy == treedb.ValueLogGenerationOff {
		t.Fatalf("control-db ValueLog.Generational.Policy = ValueLogGenerationOff, want profile default")
	}
	if opts.BackgroundIndexVacuumInterval < 0 {
		t.Fatalf("control-db BackgroundIndexVacuumInterval = %v, want >= 0 (enabled)", opts.BackgroundIndexVacuumInterval)
	}
	if opts.BackgroundStorageCompactionInterval < 0 {
		t.Fatalf("control-db BackgroundStorageCompactionInterval = %v, want >= 0 (enabled)", opts.BackgroundStorageCompactionInterval)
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

	csDir := t.TempDir()
	cs, err := OpenControlStore(csDir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(filepath.Join(csDir, "db"))
	if err != nil || !hasPersisted || string(persisted) != string(treedb.ProfileCommandWALDurable) {
		t.Fatalf("control-db persisted profile = %q (ok=%v err=%v), want %q", persisted, hasPersisted, err, treedb.ProfileCommandWALDurable)
	}

	bgStats := store.ExtractBGCompactStats(cs.backend)
	if bgStats["treedb.bg_storage_compact.enabled"] != "true" {
		t.Fatalf("OpenControlStore bg_storage_compact.enabled = %q, want %q", bgStats["treedb.bg_storage_compact.enabled"], "true")
	}
}

func TestControlStore_CompactIfNeeded_DoesNotHoldWriteMuAcrossCompaction(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	ctx := context.Background()
	pad := strings.Repeat("write-mu-free-", 32)
	for i := 0; i < 600; i++ {
		if err := cs.RecordEvent(EventInput{
			Tool:            "search_code",
			Repo:            "org/demo",
			AgentID:         fmt.Sprintf("agent-%03d", i%32),
			SessionID:       fmt.Sprintf("sess-%03d", i%32),
			QueryPreview:    fmt.Sprintf("q-%04d", i),
			ArgsSanitized:   fmt.Sprintf(`{"i":%d,"p":"%s"}`, i, pad),
			ResponsePreview: fmt.Sprintf(`{"i":%d,"r":"%s"}`, i, pad[:128]),
			LatencyMs:       3,
		}); err != nil {
			t.Fatalf("RecordEvent %d: %v", i, err)
		}
		if (i+1)%150 == 0 {
			if err := cs.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable: %v", err)
			}
		}
	}
	if _, _, err := cs.Prune(time.Now().UTC().Add(100*24*time.Hour), 30*24*time.Hour, 90*24*time.Hour); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable after prune: %v", err)
	}

	// Hold writeMu.RLock() (simulating an active concurrent writer). Because
	// CompactIfNeeded never acquires writeMu.Lock() across CompactStoragePlan
	// or CompactStorage, it must complete cleanly without deadlocking.
	cs.writeMu.RLock()
	done := make(chan struct {
		st  ControlStoreCompactStats
		err error
	}, 1)
	go func() {
		st, cErr := cs.CompactIfNeeded(ctx)
		done <- struct {
			st  ControlStoreCompactStats
			err error
		}{st: st, err: cErr}
	}()
	select {
	case res := <-done:
		cs.writeMu.RUnlock()
		if res.err != nil {
			t.Fatalf("CompactIfNeeded while writeMu.RLock held failed: %v", res.err)
		}
		if !res.st.Compacted {
			t.Fatalf("expected CompactIfNeeded to compact post-prune debt, got %+v", res.st)
		}
	case <-time.After(10 * time.Second):
		cs.writeMu.RUnlock()
		t.Fatal("CompactIfNeeded deadlocked waiting for writeMu.Lock() while writeMu.RLock() was held")
	}
}

// ciRefreshNotConverged and ciLSNRegression rebuild the two errors CI reported
// for #776 with the wrapping TreeDB applies to them.
func ciRefreshNotConverged(selected, fallback, want uint64) error {
	refresh := errors.New("command WAL checkpoint fallback refresh did not converge")
	return fmt.Errorf("checkpoint-after-index-vacuum-settle: %w",
		fmt.Errorf("%w: selected_lsn=%d fallback_lsn=%d want_lsn=%d selected_roots=3/83 fallback_roots=3/65", refresh, selected, fallback, want))
}

func ciLSNRegression(phase string) error {
	return fmt.Errorf("%s: %w", phase,
		fmt.Errorf("%w: current=4971 next=4970", backenddb.ErrCommandWALAppliedLSNRegression))
}

func TestIsTransientCompactConflict_CheckpointRefreshOvertaken(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"writer published first after leaf GC", ciLSNRegression("checkpoint-after-leaf-generation-gc"), true},
		{"writer published first after settle GC", ciLSNRegression("checkpoint-after-settle-leaf-generation-gc-2"), true},
		{"refresh published first", ciRefreshNotConverged(4891, 4890, 4890), true},
		{"two writers published after the refresh", ciRefreshNotConverged(4892, 4891, 4890), true},
		{"roots differ without a newer write", ciRefreshNotConverged(4890, 4890, 4890), false},
		{"fallback behind the refresh", ciRefreshNotConverged(4891, 4889, 4890), false},
		{"selected root behind the refresh", ciRefreshNotConverged(4889, 4890, 4890), false},
		{"not converged without LSNs", errors.New("command WAL checkpoint fallback refresh did not converge"), false},
		{"regression joined with another failure", errors.Join(ciLSNRegression("checkpoint-after-leaf-generation-gc"), errors.New("close failed")), false},
		{"not converged joined with another failure", errors.Join(ciRefreshNotConverged(4891, 4890, 4890), errors.New("close failed")), false},
		{"regression needing recovery", errors.Join(ciLSNRegression("checkpoint-after-leaf-generation-gc"), backenddb.ErrRecoveryRequired), false},
		{"other error quoting the text", errors.New("disk full: command WAL checkpoint fallback refresh did not converge: selected_lsn=2 fallback_lsn=1 want_lsn=1"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientCompactConflict(tc.err); got != tc.want {
				t.Fatalf("isTransientCompactConflict(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestControlStore_CompactIfNeeded_RefreshOvertaken drives the #776 errors
// through CompactIfNeeded: a pass that is overtaken must finish by itself or
// defer and finish on the next call, and every write must survive a reopen.
func TestControlStore_CompactIfNeeded_RefreshOvertaken(t *testing.T) {
	ctx := context.Background()
	const kept = 20
	setup := func(t *testing.T) (string, *ControlStore) {
		t.Helper()
		dir := t.TempDir()
		cs, err := OpenControlStore(dir)
		if err != nil {
			t.Fatalf("OpenControlStore: %v", err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		for i := 0; i < 200; i++ {
			if err := cs.RecordEvent(EventInput{
				Tool: "search_code", Repo: "tree-db/example", AgentID: "seed", SessionID: "seed",
				ArgsSanitized:   syntheticIncompressibleText(i, 480),
				ResponsePreview: syntheticIncompressibleText(i+10000, 440),
			}); err != nil {
				t.Fatalf("seed RecordEvent %d: %v", i, err)
			}
			if (i+1)%50 == 0 {
				if err := cs.SyncDurable(); err != nil {
					t.Fatalf("seed SyncDurable: %v", err)
				}
			}
		}
		if _, _, err := cs.Prune(time.Now().UTC().Add(2*time.Hour), time.Hour, 0); err != nil {
			t.Fatalf("Prune: %v", err)
		}
		return dir, cs
	}
	record := func(t *testing.T, cs *ControlStore, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if err := cs.RecordEvent(EventInput{Tool: "find_symbol", Repo: "tree-db/example", AgentID: "keep", SessionID: "keep"}); err != nil {
				t.Errorf("RecordEvent: %v", err)
				return
			}
		}
	}
	verifyReopen := func(t *testing.T, dir string, cs *ControlStore) {
		t.Helper()
		if err := cs.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := OpenControlStore(dir)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer reopened.Close()
		events, err := reopened.ListEvents(EventFilter{Limit: kept + 10})
		if err != nil || len(events) != kept {
			t.Fatalf("after reopen: %d events, err=%v, want %d", len(events), err, kept)
		}
	}

	t.Run("finishes in the same call", func(t *testing.T) {
		dir, cs := setup(t)
		calls := 0
		cs.compactStorageFn = func(ctx context.Context, opts collections.CompactStorageOptions) (collections.CompactStorageStats, error) {
			calls++
			res, err := cs.manager.CompactStorage(ctx, opts)
			if calls == 1 && err == nil {
				record(t, cs, kept/2)
				err = ciRefreshNotConverged(4891, 4890, 4890)
			}
			return res, err
		}
		st, err := cs.CompactIfNeeded(ctx)
		if err != nil {
			t.Fatalf("CompactIfNeeded: %v", err)
		}
		if !st.Compacted || !hasActionableCompactDebt(st.BeforeDebt, false) || st.ReclaimedBytes <= 0 {
			t.Fatalf("overtaken pass must still report its compaction: %+v", st)
		}
		record(t, cs, kept/2)
		verifyReopen(t, dir, cs)
	})

	t.Run("defers and finishes on the next call", func(t *testing.T) {
		dir, cs := setup(t)
		cs.compactStorageFn = func(context.Context, collections.CompactStorageOptions) (collections.CompactStorageStats, error) {
			return collections.CompactStorageStats{}, ciLSNRegression("checkpoint-after-leaf-generation-gc")
		}
		st, err := cs.CompactIfNeeded(ctx)
		if err != nil || !st.Deferred || st.Compacted {
			t.Fatalf("CompactIfNeeded = %+v, err=%v, want a deferred pass", st, err)
		}
		record(t, cs, kept)
		cs.compactStorageFn = nil
		if st, err = cs.CompactIfNeeded(ctx); err != nil || !st.Compacted || st.ReclaimedBytes <= 0 {
			t.Fatalf("next CompactIfNeeded = %+v, err=%v, want a completed pass", st, err)
		}
		verifyReopen(t, dir, cs)
	})

	t.Run("still reports other failures", func(t *testing.T) {
		_, cs := setup(t)
		calls := 0
		cs.compactStorageFn = func(context.Context, collections.CompactStorageOptions) (collections.CompactStorageStats, error) {
			calls++
			return collections.CompactStorageStats{}, ciRefreshNotConverged(4890, 4890, 4890)
		}
		if _, err := cs.CompactIfNeeded(ctx); err == nil || calls != 1 {
			t.Fatalf("err=%v after %d attempts, want an error after 1", err, calls)
		}
	})

	t.Run("follow-up transient conflict retries and finishes", func(t *testing.T) {
		dir, cs := setup(t)
		calls := 0
		cs.compactStorageFn = func(ctx context.Context, opts collections.CompactStorageOptions) (collections.CompactStorageStats, error) {
			calls++
			switch calls {
			case 1:
				var res collections.CompactStorageStats
				res.Storage.RemainingDebt.ValueLogRewriteSegments = 1
				return res, nil
			case 2:
				record(t, cs, kept/2)
				return collections.CompactStorageStats{}, ciRefreshNotConverged(4891, 4890, 4890)
			default:
				return cs.manager.CompactStorage(ctx, opts)
			}
		}
		st, err := cs.CompactIfNeeded(ctx)
		if err != nil {
			t.Fatalf("CompactIfNeeded: %v", err)
		}
		if calls < 3 {
			t.Fatalf("compactStorage calls = %d, want >= 3 (initial, failed follow-up, retry)", calls)
		}
		if !st.Compacted || !hasActionableCompactDebt(st.BeforeDebt, false) || st.ReclaimedBytes <= 0 {
			t.Fatalf("retried follow-up pass must report compaction: %+v", st)
		}
		record(t, cs, kept/2)
		verifyReopen(t, dir, cs)
	})

	t.Run("follow-up hard error is returned", func(t *testing.T) {
		_, cs := setup(t)
		calls := 0
		wantErr := ciRefreshNotConverged(4890, 4890, 4890)
		cs.compactStorageFn = func(context.Context, collections.CompactStorageOptions) (collections.CompactStorageStats, error) {
			calls++
			if calls == 1 {
				var res collections.CompactStorageStats
				res.Storage.RemainingDebt.ValueLogRewriteSegments = 1
				return res, nil
			}
			return collections.CompactStorageStats{}, wantErr
		}
		_, err := cs.CompactIfNeeded(ctx)
		if err == nil || calls != 2 || !strings.Contains(err.Error(), wantErr.Error()) {
			t.Fatalf("CompactIfNeeded err=%v after %d calls, want %v after 2", err, calls, wantErr)
		}
	})
}
