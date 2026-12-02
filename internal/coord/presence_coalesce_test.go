package coord

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestPresenceCoalescingSubagentsAndDeadRowExpiry(t *testing.T) {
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

	baseNow := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.nowFn = func() time.Time { return curNow }

	ctx := context.Background()

	// 1. Manual register_turn row + harness hook row sharing canonical session_id.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-gomap-wave-b",
		SessionID: "90dbc0c1-ad90-4444-8888-111111111111",
		Repo:      "snissn/gomap",
		Branch:    "main",
		TaskRef:   "PR#6053",
		Status:    "working",
		Summary:   "Running wave B benchmarks",
		IncTurns:  true,
	}); err != nil {
		t.Fatalf("TouchPresence manual: %v", err)
	}
	curNow = baseNow.Add(15 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "agy-90dbc0c1",
		SessionID:        "90dbc0c1-ad90-4444-8888-111111111111",
		Client:           "antigravity",
		Model:            "gemini-4-neon-high",
		Status:           "idle",
		LastTool:         "run_command",
		TokenInputTotal:  100000,
		TokenCacheRead:   90000,
		TokenOutputTotal: 2000,
		TokenTotal:       102000,
		LLMCalls:         12,
		SubagentChildren: []SubagentLink{{
			SessionID: "697ef6a9-0f59-4786-bf65-829c7cbdcffd",
			Role:      "Benchmark Numeric Auditor",
		}},
	}); err != nil {
		t.Fatalf("TouchPresence hook: %v", err)
	}

	// 2. Child subagent (currently active working!) whose parent declared it via SubagentChildren.
	curNow = baseNow.Add(20 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "agy-697ef6a9",
		SessionID:        "697ef6a9-0f59-4786-bf65-829c7cbdcffd",
		Client:           "antigravity",
		Model:            "gemini-4-neon-medium",
		Repo:             "snissn/gomap",
		Status:           "working",
		TokenInputTotal:  20000,
		TokenCacheRead:   10000,
		TokenOutputTotal: 500,
		TokenTotal:       20500,
		LLMCalls:         3,
	}); err != nil {
		t.Fatalf("TouchPresence child: %v", err)
	}

	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{Limit: 20})
	if len(agents) != 2 {
		t.Fatalf("expected 2 coalesced agents (parent + child), got %d: %+v", len(agents), agents)
	}
	var parent, child *AgentSummary
	for i := range agents {
		switch agents[i].AgentID {
		case "agy-gomap-wave-b":
			parent = &agents[i]
		case "agy-697ef6a9":
			child = &agents[i]
		}
	}
	if parent == nil || child == nil {
		t.Fatalf("expected friendly parent agy-gomap-wave-b and child agy-697ef6a9, got %+v", agents)
	}
	// Parent inherits repo/summary from register_turn, model/tokens from hook,
	// stays IsActive=true because child is active, and counts 1 active subagent.
	if parent.Repo != "snissn/gomap" || parent.Model != "gemini-4-neon-high" || parent.TokenTotal != 102000 {
		t.Fatalf("unexpected merged parent metadata: %+v", parent)
	}
	if !parent.IsActive || parent.SubagentCount != 1 || parent.ActiveSubagentCount != 1 {
		t.Fatalf("expected parent active with 1 active subagent, got %+v", parent)
	}
	if child.ParentAgentID != "agy-gomap-wave-b" || child.SubagentRole != "Benchmark Numeric Auditor" {
		t.Fatalf("expected child linked to parent with role, got %+v", child)
	}
	// Fleet token total must equal parent (102000) + child (20500) with zero double counting.
	if sum.TokenTotal != 122500 || sum.TotalCount != 2 {
		t.Fatalf("expected exact coalesced fleet totals (122500 / 2 agents), got %+v", sum)
	}

	// 3. When child finishes (idle), BOTH parent (already idle) and child become inactive immediately.
	curNow = baseNow.Add(30 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-697ef6a9",
		SessionID: "697ef6a9-0f59-4786-bf65-829c7cbdcffd",
		Client:    "antigravity",
		Status:    "idle",
	}); err != nil {
		t.Fatalf("TouchPresence child idle: %v", err)
	}
	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{Limit: 20})
	if sum.ActiveTotalCount != 0 || sum.InactiveCount != 2 {
		t.Fatalf("expected both parent and child inactive once child stops, got sum=%+v agents=%+v", sum, agents)
	}

	// 4. Advance clock past 7-day expiry -> automatic dead-row pruning cleans expired rows.
	curNow = baseNow.Add(8 * 24 * time.Hour)
	pruned, err := svc.PruneStalePresence(ctx, presenceExpirySec, true)
	if err != nil {
		t.Fatalf("PruneStalePresence: %v", err)
	}
	if pruned != 3 { // 2 split parent rows + 1 child row
		t.Fatalf("expected 3 expired presence rows pruned, got %d", pruned)
	}
	agents, _ = svc.ListActiveAgents(ctx, ActiveAgentsOptions{Limit: 20})
	if len(agents) != 0 {
		t.Fatalf("expected 0 remaining agents after dead-row expiry, got %+v", agents)
	}
}
