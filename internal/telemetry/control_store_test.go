package telemetry

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
)

func TestControlStoreTurnsEventsSecretGateAndPrune(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	// Secret gate must reject credentials in turn summaries.
	if _, err := cs.RecordTurn(context.Background(), TurnInput{
		AgentID:   "codex-1",
		SessionID: "sess-1",
		Repo:      "snissn/gomap",
		Summary:   "leaked token ghp_1234567890abcdefghij1234567890",
	}); err == nil || !strings.Contains(err.Error(), "secret-scanning") {
		t.Fatalf("expected secret-scanning error, got %v", err)
	}

	// Valid turn persists and updates repo_usage.
	rec, err := cs.RecordTurn(context.Background(), TurnInput{
		AgentID:      "codex-1",
		SessionID:    "sess-1",
		Host:         "host185",
		Repo:         "snissn/gomap",
		TaskRef:      "PR#42",
		Status:       "working",
		Summary:      "Implemented two-stage lexical-first indexing",
		FilesTouched: []string{"internal/store/store.go"},
		NextAction:   "Run race tests",
	})
	if err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if rec.ID == "" || rec.Status != "working" {
		t.Fatalf("unexpected turn record: %+v", rec)
	}

	if err := cs.RecordEvent(EventInput{
		Tool:      "search_code",
		Repo:      "snissn/gomap",
		AgentID:   "codex-1",
		SessionID: "sess-1",
		Mode:      "hybrid",
		LatencyMs: 18,
		Hits:      5,
	}); err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	usage := cs.RepoUsageMap()
	if u, ok := usage["snissn/gomap"]; !ok || u.TotalQueries != 1 || u.LastTool != "search_code" {
		t.Fatalf("unexpected repo_usage: %+v", usage)
	}

	turns, err := cs.ListTurns(TurnFilter{Repo: "snissn/gomap", Query: "lexical-first"})
	if err != nil || len(turns) != 1 || turns[0].ID != rec.ID {
		t.Fatalf("ListTurns = %+v, %v", turns, err)
	}

	ov, rq24, sessions, recentTurns, recentEvents := cs.DashboardSnapshot(time.Now().UTC(), 10, 10)
	if ov.ActiveAgents15m != 1 || ov.Turns24h != 1 || ov.Queries24h != 1 || rq24["snissn/gomap"] != 1 {
		t.Fatalf("unexpected snapshot: ov=%+v rq24=%+v", ov, rq24)
	}
	if len(sessions) != 1 || len(recentTurns) != 1 || len(recentEvents) != 1 {
		t.Fatalf("unexpected lengths: sessions=%d turns=%d events=%d", len(sessions), len(recentTurns), len(recentEvents))
	}

	// Reopen durability check.
	if err := cs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cs2, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("reopen OpenControlStore: %v", err)
	}
	defer cs2.Close()
	turns2, err := cs2.ListTurns(TurnFilter{Limit: 10})
	if err != nil || len(turns2) != 1 {
		t.Fatalf("after reopen ListTurns = %+v, %v", turns2, err)
	}

	// Prune with future timestamp removes old records.
	delE, delT, err := cs2.Prune(time.Now().UTC().Add(100*24*time.Hour), 30*24*time.Hour, 90*24*time.Hour)
	if err != nil || delE != 1 || delT != 1 {
		t.Fatalf("Prune = (%d, %d, %v), want (1, 1, nil)", delE, delT, err)
	}
}

func TestIndexedQueriesRepoFilteringAndSchemaHealth(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	// Record events across two repos (including multi-repo fanout & zero-hit & error).
	_ = cs.RecordEvent(EventInput{Tool: "search_code", Repo: "snissn/gomap", AgentID: "a1", LatencyMs: 12, Hits: 5})
	_ = cs.RecordEvent(EventInput{Tool: "find_symbol", Repos: []string{"snissn/gomap", "snissn/physics"}, AgentID: "a1", LatencyMs: 8, ZeroHits: true})
	_ = cs.RecordEvent(EventInput{Tool: "search_code", Repo: "snissn/physics", AgentID: "a2", LatencyMs: 45, IsError: true, ErrorMsg: "timeout"})
	_, _ = cs.RecordTurn(context.Background(), TurnInput{AgentID: "a1", SessionID: "s1", Repo: "snissn/gomap", Status: "working", Summary: "Optimizing TreeDB indexes"})
	_, _ = cs.RecordTurn(context.Background(), TurnInput{AgentID: "a2", SessionID: "s2", Repo: "snissn/physics", Status: "done", Summary: "Finished check"})

	// Repo-filtered events must hit both single-repo and multi-repo fanout events via repo + repos multi-key index.
	gomapEvs, err := cs.ListEvents(EventFilter{Repo: "snissn/gomap", Limit: 20})
	if err != nil || len(gomapEvs) != 2 {
		t.Fatalf("ListEvents(repo=snissn/gomap) got %d err=%v", len(gomapEvs), err)
	}
	zhEvs, err := cs.ListEvents(EventFilter{ZeroHitsOnly: true, Limit: 20})
	if err != nil || len(zhEvs) != 1 || zhEvs[0].Tool != "find_symbol" {
		t.Fatalf("ListEvents(zero_hits=true) got %+v err=%v", zhEvs, err)
	}
	errEvs, err := cs.ListEvents(EventFilter{Repo: "snissn/physics", ErrorsOnly: true, Limit: 20})
	if err != nil || len(errEvs) != 1 || !errEvs[0].IsError {
		t.Fatalf("ListEvents(repo=snissn/physics, errors=true) got %+v err=%v", errEvs, err)
	}

	// Repo-scoped DashboardSnapshotFiltered returns scoped KPIs, turns, events, and tool breakdown.
	ov, _, sess, turns, evs := cs.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "snissn/gomap", 20, 20)
	if ov.Turns24h != 1 || ov.Queries24h != 2 || ov.ZeroHitQueries24h != 1 || len(ov.ToolBreakdown) != 2 {
		t.Fatalf("unexpected repo-filtered overview: %+v", ov)
	}
	if len(sess) != 1 || len(turns) != 1 || len(evs) != 2 {
		t.Fatalf("unexpected filtered counts: sess=%d turns=%d evs=%d", len(sess), len(turns), len(evs))
	}

	health := cs.SchemaHealth()
	if health.IndexedQueries == 0 || health.FullScanQueries != 0 {
		t.Fatalf("expected 100%% indexed queries, got indexed=%d full_scans=%d", health.IndexedQueries, health.FullScanQueries)
	}
	if len(health.Collections) < 5 {
		t.Fatalf("expected at least 5 collections in SchemaHealth, got %d", len(health.Collections))
	}
}

func TestDashboardReadsDoNotBlockDuringSyncDurableOrRecordEvent(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = cs.Close()
		}
	}()

	ctx := context.Background()

	// Seed baseline turns and events.
	for i := 0; i < 5; i++ {
		if _, err := cs.RecordTurn(ctx, TurnInput{
			AgentID:   fmt.Sprintf("seed-agent-%d", i),
			SessionID: fmt.Sprintf("seed-sess-%d", i),
			Repo:      "snissn/treedb-repo-mcp",
			Status:    "working",
			Summary:   fmt.Sprintf("seed turn %d", i),
		}); err != nil {
			t.Fatalf("seed RecordTurn %d: %v", i, err)
		}
		if err := cs.RecordEvent(EventInput{
			Tool:      "search_code",
			Repo:      "snissn/treedb-repo-mcp",
			AgentID:   fmt.Sprintf("seed-agent-%d", i),
			SessionID: fmt.Sprintf("seed-sess-%d", i),
			LatencyMs: 5,
			Hits:      3,
		}); err != nil {
			t.Fatalf("seed RecordEvent %d: %v", i, err)
		}
	}

	// Phase 1: Deterministic non-blocking check while syncMu is held (simulating
	// an in-progress disk FlushAll()+Checkpoint() inside SyncDurable()/RecordTurn()).
	cs.syncMu.Lock()
	syncDone := make(chan error, 1)
	go func() {
		syncDone <- cs.SyncDurable()
	}()
	// Give SyncDurable a moment to acquire c.mu.RLock() and block on c.syncMu.
	time.Sleep(15 * time.Millisecond)

	readDuringSync := make(chan error, 1)
	go func() {
		ov, _, _, turns, evs := cs.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "", 20, 20)
		if ov.Queries24h < 5 || len(turns) < 5 || len(evs) < 5 {
			readDuringSync <- fmt.Errorf("unexpected snapshot during blocked SyncDurable: queries=%d turns=%d evs=%d", ov.Queries24h, len(turns), len(evs))
			return
		}
		recent, err := cs.RecentEvents(20)
		if err != nil || len(recent) < 5 {
			readDuringSync <- fmt.Errorf("RecentEvents during blocked SyncDurable: len=%d err=%v", len(recent), err)
			return
		}
		// RecordEvent must also proceed without stalling behind SyncDurable's syncMu.
		if err := cs.RecordEvent(EventInput{
			Tool:      "find_symbol",
			Repo:      "snissn/treedb-repo-mcp",
			AgentID:   "writer-during-sync",
			SessionID: "sess-during-sync",
			LatencyMs: 4,
			Hits:      2,
		}); err != nil {
			readDuringSync <- fmt.Errorf("RecordEvent during blocked SyncDurable: %w", err)
			return
		}
		readDuringSync <- nil
	}()

	select {
	case err := <-readDuringSync:
		if err != nil {
			cs.syncMu.Unlock()
			t.Fatalf("operations blocked or failed during SyncDurable: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		cs.syncMu.Unlock()
		t.Fatal("DashboardSnapshotFiltered / RecentEvents / RecordEvent stalled behind SyncDurable")
	}

	cs.syncMu.Unlock()
	select {
	case err := <-syncDone:
		if err != nil {
			t.Fatalf("SyncDurable failed after releasing syncMu: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SyncDurable did not finish after releasing syncMu")
	}

	// Phase 2: Concurrency hammer under -race: concurrent dashboard/event readers
	// vs continuous RecordEvent, RecordTurn, SyncDurable, and coord writes.
	stopCh := make(chan struct{})
	var readOps atomic.Int64
	var writeOps atomic.Int64
	var errCount atomic.Int64
	var errMu sync.Mutex
	var firstErrs []string
	recordErr := func(tag string, err error) {
		errCount.Add(1)
		errMu.Lock()
		if len(firstErrs) < 10 {
			firstErrs = append(firstErrs, fmt.Sprintf("%s: %v", tag, err))
		}
		errMu.Unlock()
	}
	var wg sync.WaitGroup

	// 3 concurrent dashboard + recent-event readers.
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				now := time.Now().UTC()
				_, _, _, _, _ = cs.DashboardSnapshotFiltered(now, 24*time.Hour, "", 20, 20)
				if _, err := cs.RecentEvents(20); err != nil {
					recordErr("RecentEvents", err)
				}
				_ = cs.RepoUsageMap()
				readOps.Add(1)
			}
		}(r)
	}

	// 2 continuous RecordEvent + TouchRepo writers.
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopCh:
					return
				default:
				}
				if err := cs.RecordEvent(EventInput{
					Tool:      "search_code",
					Repo:      "snissn/treedb-repo-mcp",
					AgentID:   fmt.Sprintf("ev-writer-%d", id),
					SessionID: fmt.Sprintf("ev-sess-%d", id),
					LatencyMs: int64(1 + (i % 10)),
					Hits:      1,
				}); err != nil {
					recordErr("RecordEvent", err)
				}
				if i%4 == 0 {
					cs.TouchRepo("snissn/treedb-repo-mcp", fmt.Sprintf("ev-writer-%d", id), "search_code")
				}
				writeOps.Add(1)
			}
		}(w)
	}

	// 1 continuous RecordTurn + SyncDurable + coord writer.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stopCh:
				return
			default:
			}
			if _, err := cs.RecordTurn(ctx, TurnInput{
				AgentID:   "turn-writer",
				SessionID: "turn-sess",
				Repo:      "snissn/treedb-repo-mcp",
				Status:    "working",
				Summary:   fmt.Sprintf("concurrent turn %d", i),
			}); err != nil {
				recordErr("RecordTurn", err)
			}
			if err := cs.SyncDurable(); err != nil {
				recordErr("SyncDurable", err)
			}
			if cs.Coord() != nil {
				if _, err := cs.Coord().SendMessage(ctx, coord.SendMessageInput{
					FromAgentID: "turn-writer",
					ToAgentID:   "seed-agent-0",
					Repo:        "snissn/treedb-repo-mcp",
					Subject:     "ping",
					Body:        fmt.Sprintf("msg %d", i),
				}); err != nil {
					recordErr("SendMessage", err)
				}
			}
			writeOps.Add(1)
		}
	}()

	time.Sleep(350 * time.Millisecond)
	close(stopCh)
	wg.Wait()

	if errCount.Load() != 0 {
		t.Fatalf("unexpected errors during concurrent read/write hammer (%d): %v", errCount.Load(), firstErrs)
	}
	if readOps.Load() == 0 || writeOps.Load() == 0 {
		t.Fatalf("expected non-zero progress: readOps=%d writeOps=%d", readOps.Load(), writeOps.Load())
	}

	// Verify clean Close() with zero races or deadlocks.
	if err := cs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
}

func TestControlStore_ConcurrentPresenceAndTurns_ZeroRootBaseMismatch(t *testing.T) {
	dir := t.TempDir()
	cs, err := OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() {
		_ = cs.Close()
	}()

	ctx := context.Background()
	const (
		turnWorkers     = 4
		presenceWorkers = 4
		eventWorkers    = 2
		syncWorkers     = 2
		itersPerWorker  = 30
	)

	var (
		wg             sync.WaitGroup
		errCount       atomic.Int64
		rootMismatchCt atomic.Int64
		turnOps        atomic.Int64
		presenceOps    atomic.Int64
		eventOps       atomic.Int64
		syncOps        atomic.Int64
		errMu          sync.Mutex
		firstErrs      []string
	)
	recordErr := func(tag string, err error) {
		if err == nil {
			return
		}
		errCount.Add(1)
		if strings.Contains(err.Error(), "buffered root base mismatch") {
			rootMismatchCt.Add(1)
		}
		errMu.Lock()
		if len(firstErrs) < 12 {
			firstErrs = append(firstErrs, fmt.Sprintf("%s: %v", tag, err))
		}
		errMu.Unlock()
	}

	// 4 concurrent RecordTurn writers (each triggers turnsCol insert + SyncDurable + TouchPresencePassive).
	for w := 0; w < turnWorkers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			agentID := fmt.Sprintf("turn-agent-%d", w)
			sessID := fmt.Sprintf("turn-sess-%d", w)
			for i := 0; i < itersPerWorker; i++ {
				if _, err := cs.RecordTurn(ctx, TurnInput{
					AgentID:   agentID,
					SessionID: sessID,
					Host:      "host185",
					Repo:      "snissn/treedb-repo-mcp",
					Branch:    "w12/fix-agent-presence-race",
					TaskRef:   fmt.Sprintf("snissn/treedb-repo-mcp#346-%d-%d", w, i),
					Status:    "working",
					Summary:   fmt.Sprintf("Concurrent turn %d from worker %d", i, w),
				}); err != nil {
					recordErr(fmt.Sprintf("RecordTurn[w=%d,i=%d]", w, i), err)
					return
				}
				turnOps.Add(1)
			}
		}()
	}

	// 4 concurrent TouchPresence writers hammering agent_presence + flushUnlocked.
	for w := 0; w < presenceWorkers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			agentID := fmt.Sprintf("presence-agent-%d", w)
			sessID := fmt.Sprintf("presence-sess-%d", w)
			for i := 0; i < itersPerWorker; i++ {
				if _, err := cs.Coord().TouchPresence(ctx, coord.TouchPresenceInput{
					AgentID:   agentID,
					SessionID: sessID,
					Host:      "host185",
					Repo:      "snissn/treedb-repo-mcp",
					Branch:    "w12/fix-agent-presence-race",
					TaskRef:   fmt.Sprintf("presence-%d-%d", w, i),
					Status:    "working",
					Summary:   fmt.Sprintf("Presence heartbeat %d from worker %d", i, w),
					LastTool:  "agent_activity",
					IncCalls:  true,
				}); err != nil {
					recordErr(fmt.Sprintf("TouchPresence[w=%d,i=%d]", w, i), err)
					return
				}
				presenceOps.Add(1)
			}
		}()
	}

	// 2 concurrent RecordEvent writers hammering mcp_events + repo_usage.
	for w := 0; w < eventWorkers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < itersPerWorker; i++ {
				if err := cs.RecordEvent(EventInput{
					Tool:      "search_code",
					Repo:      "snissn/treedb-repo-mcp",
					AgentID:   fmt.Sprintf("event-agent-%d", w),
					SessionID: fmt.Sprintf("event-sess-%d", w),
					LatencyMs: int64(5 + (i % 20)),
					Hits:      3,
				}); err != nil {
					recordErr(fmt.Sprintf("RecordEvent[w=%d,i=%d]", w, i), err)
					return
				}
				eventOps.Add(1)
			}
		}()
	}

	// 2 concurrent SyncDurable + ListActiveAgents workers forcing interleaved FlushAll/Checkpoint + reads.
	for w := 0; w < syncWorkers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < itersPerWorker; i++ {
				if err := cs.SyncDurable(); err != nil {
					recordErr(fmt.Sprintf("SyncDurable[w=%d,i=%d]", w, i), err)
					return
				}
				_, _ = cs.Coord().ListActiveAgents(ctx, coord.ActiveAgentsOptions{
					Repo:  "snissn/treedb-repo-mcp",
					Limit: 50,
				})
				syncOps.Add(1)
			}
		}()
	}

	wg.Wait()

	if rootMismatchCt.Load() != 0 {
		t.Fatalf("expected ZERO buffered root base mismatch errors, got %d (total errs=%d): %v",
			rootMismatchCt.Load(), errCount.Load(), firstErrs)
	}
	if errCount.Load() != 0 {
		t.Fatalf("expected ZERO errors under concurrent presence+turns+events+sync stress, got %d: %v",
			errCount.Load(), firstErrs)
	}
	if want := int64(turnWorkers * itersPerWorker); turnOps.Load() != want {
		t.Fatalf("turnOps=%d want %d", turnOps.Load(), want)
	}
	if want := int64(presenceWorkers * itersPerWorker); presenceOps.Load() != want {
		t.Fatalf("presenceOps=%d want %d", presenceOps.Load(), want)
	}
	if want := int64(eventWorkers * itersPerWorker); eventOps.Load() != want {
		t.Fatalf("eventOps=%d want %d", eventOps.Load(), want)
	}
	if want := int64(syncWorkers * itersPerWorker); syncOps.Load() != want {
		t.Fatalf("syncOps=%d want %d", syncOps.Load(), want)
	}

	turns, err := cs.ListTurns(TurnFilter{Repo: "snissn/treedb-repo-mcp", Limit: 500})
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) != turnWorkers*itersPerWorker {
		t.Fatalf("persisted turns=%d want %d", len(turns), turnWorkers*itersPerWorker)
	}
}

func TestDoneWindowKeepsNewestMatchingTurns(t *testing.T) {
	cs, err := OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	since := time.Now().Add(-time.Minute).Unix()
	for i := 0; i < 22; i++ {
		status := "working"
		if i%3 == 0 {
			status = "done"
		}
		_, err := cs.RecordTurn(context.Background(), TurnInput{AgentID: fmt.Sprintf("worker-%d", i%2), SessionID: "fixture", Repo: "example/project", Status: status, Summary: fmt.Sprintf("Report %d", i)})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The status-only path sorts by timestamp and descending ID for ties.
	want, err := cs.ListTurns(TurnFilter{Status: "done", AgentID: "worker-1", Limit: 3})
	if err != nil || len(want) != 3 {
		t.Fatalf("status-only turns %v: %v", want, err)
	}
	got, err := cs.ListTurns(TurnFilter{Status: "done", AgentID: "worker-1", SinceUnix: since, Limit: 3})
	if err != nil || len(got) != len(want) {
		t.Fatalf("window turns %v: %v", got, err)
	}
	for i := range got {
		if got[i].ID != want[i].ID {
			t.Fatalf("turn %d got %s, want %s", i, got[i].ID, want[i].ID)
		}
	}
}
