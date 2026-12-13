package daemon

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestEmbedTelemetryTracker_IdleZeroOverhead(t *testing.T) {
	var md MultiDaemon
	snap := md.EmbeddingTelemetrySnapshot()
	if snap.Active == nil || snap.Samples == nil || snap.Recent == nil {
		t.Fatalf("expected non-nil empty slices in idle snapshot, got %+v", snap)
	}
	if len(snap.Active) != 0 || len(snap.Samples) != 0 || len(snap.Recent) != 0 {
		t.Fatalf("expected empty idle snapshot, got %+v", snap)
	}
	// Tracker should not even be allocated on idle reads.
	if md.embedTelemetry.Load() != nil {
		t.Fatalf("expected nil embedTelemetry tracker on idle snapshot read")
	}
}

func TestEmbedTelemetryTracker_LifecycleAndRingBuffers(t *testing.T) {
	tr := newEmbedTelemetryTracker()
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	tr.Start("org/alpha", "code", t0)
	tr.Progress("org/alpha", "code", 50, 200, 2, 1200, 24576, t0.Add(2*time.Second))
	tr.Progress("org/alpha", "code", 150, 200, 1, 1400, 24576, t0.Add(4*time.Second))

	snap := tr.Snapshot(t0.Add(5 * time.Second))
	if len(snap.Active) != 1 {
		t.Fatalf("expected 1 active backfill, got %+v", snap.Active)
	}
	act := snap.Active[0]
	if act.Repo != "org/alpha" || act.Stage != "code" || act.ChunksDone != 150 || act.ChunksTotal != 200 {
		t.Fatalf("unexpected active progress: %+v", act)
	}
	if act.ChunksPerSec != 50.0 {
		t.Fatalf("expected 50.0 chunks/sec (100 chunks / 2s), got %v", act.ChunksPerSec)
	}
	if act.ElapsedMs != 5000 {
		t.Fatalf("expected elapsed_ms=5000, got %d", act.ElapsedMs)
	}
	if len(snap.Samples) != 2 {
		t.Fatalf("expected 2 samples, got %d", len(snap.Samples))
	}
	if snap.Samples[0].ChunksPerSec != 25.0 || snap.Samples[1].ChunksPerSec != 50.0 {
		t.Fatalf("unexpected sample rates: %+v", snap.Samples)
	}
	if snap.Samples[1].VRAMUsedMB != 1400 || snap.Samples[1].VRAMTotalMB != 24576 {
		t.Fatalf("unexpected VRAM fields: %+v", snap.Samples[1])
	}

	durMs, resolvedChunks, avgRate := tr.Complete("org/alpha", "code", 200, nil, t0.Add(8*time.Second))
	if durMs != 8000 || resolvedChunks != 200 || avgRate != 25.0 {
		t.Fatalf("expected durMs=8000 resolvedChunks=200 avgRate=25.0, got durMs=%d resolvedChunks=%d avgRate=%v", durMs, resolvedChunks, avgRate)
	}

	snap = tr.Snapshot(t0.Add(9 * time.Second))
	if len(snap.Active) != 0 {
		t.Fatalf("expected 0 active backfills after Complete, got %+v", snap.Active)
	}
	if len(snap.Recent) != 1 {
		t.Fatalf("expected 1 recent run, got %+v", snap.Recent)
	}
	if snap.Recent[0].Repo != "org/alpha" || snap.Recent[0].Chunks != 200 || snap.Recent[0].DurationMs != 8000 || snap.Recent[0].Error != "" {
		t.Fatalf("unexpected recent run: %+v", snap.Recent[0])
	}

	// Verify sample ring buffer caps at 60 and recent ring buffer caps at 20 (newest-first).
	for i := 0; i < 75; i++ {
		tr.Progress("org/ring", "code", i+1, 100, 1, 0, 0, t0.Add(time.Duration(10+i)*time.Second))
	}
	for i := 0; i < 25; i++ {
		repo := fmt.Sprintf("org/run-%02d", i)
		tr.Start(repo, "code", t0.Add(time.Duration(100+i)*time.Second))
		tr.Complete(repo, "code", i+10, nil, t0.Add(time.Duration(101+i)*time.Second))
	}
	snap = tr.Snapshot(t0.Add(200 * time.Second))
	if len(snap.Samples) != embedTelemetryMaxSamples {
		t.Fatalf("expected %d samples after wrap, got %d", embedTelemetryMaxSamples, len(snap.Samples))
	}
	if snap.Samples[len(snap.Samples)-1].ChunksDone != 75 {
		t.Fatalf("expected newest sample chunks_done=75, got %+v", snap.Samples[len(snap.Samples)-1])
	}
	if len(snap.Recent) != embedTelemetryMaxRecent {
		t.Fatalf("expected %d recent runs after wrap, got %d", embedTelemetryMaxRecent, len(snap.Recent))
	}
	if snap.Recent[0].Repo != "org/run-24" || snap.Recent[embedTelemetryMaxRecent-1].Repo != "org/run-05" {
		t.Fatalf("expected newest-first recent order org/run-24..org/run-05, got first=%s last=%s",
			snap.Recent[0].Repo, snap.Recent[embedTelemetryMaxRecent-1].Repo)
	}
}

func TestMultiDaemonEmbedTelemetry_ActivityLogAndConcurrency(t *testing.T) {
	cs, err := telemetry.OpenControlStore(filepath.Join(t.TempDir(), "control-db"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	md := &MultiDaemon{
		control:        cs,
		backfillQueued: make(map[string]bool),
	}

	md.RecordEmbedBackfillStart("org/alpha", "code")
	md.RecordEmbedBackfillProgress("org/alpha", "code", 40, 100)
	md.RecordEmbedBackfillComplete("org/alpha", "code", 0, nil)

	md.RecordEmbedBackfillStart("org/beta", "github")
	md.RecordEmbedBackfillComplete("org/beta", "github", 12, errors.New("gpu oom"))

	startEvs, err := cs.ListEvents(telemetry.EventFilter{Tool: "embed_backfill_start", Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents start: %v", err)
	}
	if len(startEvs) != 2 {
		t.Fatalf("expected 2 embed_backfill_start events, got %d", len(startEvs))
	}
	doneEvs, err := cs.ListEvents(telemetry.EventFilter{Tool: "embed_backfill_complete", Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents complete: %v", err)
	}
	if len(doneEvs) != 2 {
		t.Fatalf("expected 2 embed_backfill_complete events, got %d", len(doneEvs))
	}
	foundResolved := false
	for _, ev := range doneEvs {
		if ev.Repo == "org/alpha" && ev.Hits == 40 {
			foundResolved = true
		}
	}
	if !foundResolved {
		t.Fatalf("expected org/alpha completion event to record resolved chunks=40, got %+v", doneEvs)
	}

	// Concurrent reads + writes must be race-free under -race.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			repo := fmt.Sprintf("org/conc-%d", id)
			for i := 0; i < 15; i++ {
				md.RecordEmbedBackfillStart(repo, "code")
				md.RecordEmbedBackfillProgress(repo, "code", i*10, 150)
				_ = md.EmbeddingTelemetrySnapshot()
				md.RecordEmbedBackfillComplete(repo, "code", 150, nil)
			}
		}(g)
	}
	wg.Wait()
}
