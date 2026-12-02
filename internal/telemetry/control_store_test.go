package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"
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
