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
