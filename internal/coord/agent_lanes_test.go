package coord

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestAgentLaneStickyAndCurrentWorkClearOnDone(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "coord-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	svc, err := OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer svc.Close()

	ctx := context.Background()

	// Turn 1: working with lane + current_work, omitting summary -> synthesized cleanly.
	t1, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:     "agy-compaction",
		SessionID:   "sess-compaction-0001",
		Repo:        "snissn/gomap",
		Branch:      "feat/adaptive-compaction",
		Status:      "working",
		Lane:        "gomap: adaptive bg compaction",
		CurrentWork: "Running race tests on compaction scheduler",
	})
	if err != nil {
		t.Fatalf("RecordTurn(working): %v", err)
	}
	if t1.Summary == "" {
		t.Fatalf("expected synthesized summary when omitted")
	}
	if t1.Lane != "gomap: adaptive bg compaction" || t1.CurrentWork != "Running race tests on compaction scheduler" {
		t.Fatalf("unexpected TurnRecord fields: %+v", t1)
	}

	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{Repo: "snissn/gomap"})
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if agents[0].Lane != "gomap: adaptive bg compaction" ||
		agents[0].CurrentWork != "Running race tests on compaction scheduler" ||
		agents[0].ActivityState != "working" ||
		agents[0].HasFollowUps {
		t.Fatalf("unexpected working AgentSummary: %+v", agents[0])
	}
	if sum.WorkingCount != 1 || sum.FollowUpsCount != 0 {
		t.Fatalf("unexpected AgentListSummary: %+v", sum)
	}

	// Turn 2: done omitting lane and current_work -> lane stays sticky, current_work cleared!
	t2, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:     "agy-compaction",
		SessionID:   "sess-compaction-0001",
		Repo:        "snissn/gomap",
		Status:      "done",
		WorkSummary: "Merged PR #6501 @ abc1234 with full race pass",
		NextSteps:   []string{"Run 10M-key benchmark on host111", "Update strategy ledger"},
	})
	if err != nil {
		t.Fatalf("RecordTurn(done): %v", err)
	}
	if t2.WorkSummary != "Merged PR #6501 @ abc1234 with full race pass" || len(t2.NextSteps) != 2 {
		t.Fatalf("unexpected done TurnRecord: %+v", t2)
	}

	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{Repo: "snissn/gomap"})
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent after done, got %d", len(agents))
	}
	a := agents[0]
	if a.Lane != "gomap: adaptive bg compaction" {
		t.Fatalf("expected sticky lane to be preserved on done, got %q", a.Lane)
	}
	if a.CurrentWork != "" {
		t.Fatalf("expected current_work to clear on done, got %q", a.CurrentWork)
	}
	if a.WorkSummary != "Merged PR #6501 @ abc1234 with full race pass" {
		t.Fatalf("unexpected work_summary: %q", a.WorkSummary)
	}
	if !a.HasFollowUps || len(a.NextSteps) != 2 {
		t.Fatalf("expected has_follow_ups=true with 2 next_steps, got %+v", a)
	}
	if a.ActivityState != "done" {
		t.Fatalf("expected activity_state=done, got %q", a.ActivityState)
	}
	if sum.DoneCount != 1 || sum.FollowUpsCount != 1 {
		t.Fatalf("unexpected AgentListSummary after done: %+v", sum)
	}

	// Turn 3: explicitly clear completed follow-ups via empty next_steps slice.
	if _, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:      "agy-compaction",
		SessionID:    "sess-compaction-0001",
		Repo:         "snissn/gomap",
		Status:       "done",
		WorkSummary:  "All follow-ups completed",
		NextSteps:    []string{},
		NextStepsSet: true,
	}); err != nil {
		t.Fatalf("RecordTurn(clear next_steps): %v", err)
	}
	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{Repo: "snissn/gomap"})
	if len(agents) != 1 || agents[0].HasFollowUps || len(agents[0].NextSteps) != 0 || sum.FollowUpsCount != 0 {
		t.Fatalf("expected next_steps cleared, got agent=%+v sum=%+v", agents, sum)
	}

	// TouchPresence must reject secrets in structured fields (lane/current_work/work_summary/next_steps).
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:     "agy-secret-test",
		Status:      "working",
		CurrentWork: "Using token ghp_1234567890abcdefghijklmnopqrstuvwxyz1234",
	}); err == nil {
		t.Fatalf("expected TouchPresence to reject secret in current_work")
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-secret-test",
		Status:    "done",
		NextSteps: []string{"Rotate ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"},
	}); err == nil {
		t.Fatalf("expected TouchPresence to reject secret in next_steps")
	}
}

func TestDecodeTouchPresenceInputNextStepsCoercion(t *testing.T) {
	var in1 TouchPresenceInput
	if err := DecodeTouchPresenceInput([]byte(`{
		"agent_id":"agy-test",
		"lane":"treedb-repo-mcp: dashboard",
		"work_summary":"Shipped filter bar",
		"next_steps":"- Verify dark mode\n- Deploy to host185"
	}`), &in1); err != nil {
		t.Fatalf("DecodeTouchPresenceInput string next_steps: %v", err)
	}
	if len(in1.NextSteps) != 2 || in1.NextSteps[0] != "Verify dark mode" || in1.NextSteps[1] != "Deploy to host185" {
		t.Fatalf("unexpected coerced next_steps: %#v", in1.NextSteps)
	}

	var in2 TouchPresenceInput
	if err := DecodeTouchPresenceInput([]byte(`{
		"agent_id":"agy-test",
		"next_steps":["Step A", "Step B"]
	}`), &in2); err != nil {
		t.Fatalf("DecodeTouchPresenceInput array next_steps: %v", err)
	}
	if len(in2.NextSteps) != 2 || in2.NextSteps[0] != "Step A" || in2.NextSteps[1] != "Step B" {
		t.Fatalf("unexpected array next_steps: %#v", in2.NextSteps)
	}
}
