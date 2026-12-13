package coord

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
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

func TestSubagentChildrenCompactionAndExactCounts(t *testing.T) {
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

	baseNow := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return baseNow }
	ctx := context.Background()

	const parentSess = "aaaaaaaa-1111-4222-8333-000000000000"
	histLinks := make([]SubagentLink, 0, 64)
	for i := 0; i < 64; i++ {
		if i%2 == 0 {
			// Session-only hook link (empty AgentID, matching scripts/treedb-agent-hook.sh).
			histLinks = append(histLinks, SubagentLink{
				SessionID: fmt.Sprintf("bbbbbbbb-0000-4000-8000-%012d", i),
				Role:      fmt.Sprintf("Historical Worker %02d", i),
			})
		} else {
			histLinks = append(histLinks, SubagentLink{
				SessionID: fmt.Sprintf("bbbbbbbb-0000-4000-8000-%012d", i),
				AgentID:   fmt.Sprintf("agy-hist-%02d", i),
				Role:      fmt.Sprintf("Historical Reviewer %02d", i),
			})
		}
	}

	// Seed idle parent with 64 historical SubagentChildren links.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "agy-parent-wave",
		SessionID:        parentSess,
		Client:           "antigravity",
		Repo:             "snissn/treedb-repo-mcp",
		Status:           "idle",
		SubagentChildren: histLinks,
	}); err != nil {
		t.Fatalf("TouchPresence parent: %v", err)
	}

	// Also seed 2 of those 64 historical children as explicit inactive rows to verify
	// deduplicated union does NOT double-count matched inactive rows.
	for i := 0; i < 2; i++ {
		if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
			AgentID:   fmt.Sprintf("agy-hist-row-%02d", i),
			SessionID: histLinks[i].SessionID,
			Client:    "antigravity",
			Repo:      "snissn/treedb-repo-mcp",
			Status:    "done",
		}); err != nil {
			t.Fatalf("TouchPresence inactive hist %d: %v", i, err)
		}
	}

	// Seed a 65th active child linked ONLY via ParentSessionID (beyond the 64-entry SubagentChildren cap).
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:         "agy-active-child-65",
		SessionID:       "cccccccc-6565-4565-8565-000000000065",
		ParentSessionID: parentSess,
		Client:          "antigravity",
		Repo:            "snissn/treedb-repo-mcp",
		Status:          "working",
	}); err != nil {
		t.Fatalf("TouchPresence active child: %v", err)
	}

	findParent := func(agents []AgentSummary) *AgentSummary {
		for i := range agents {
			if agents[i].AgentID == "agy-parent-wave" {
				return &agents[i]
			}
		}
		return nil
	}

	// 1. Default ("") and "all" keep full 64 links (dashboard backwards compatibility) with exact 65/1/64 counts.
	for _, mode := range []string{"", "all"} {
		agents, _ := svc.ListActiveAgents(ctx, ActiveAgentsOptions{
			Limit:                   20,
			IncludeSubagentChildren: mode,
		})
		p := findParent(agents)
		if p == nil {
			t.Fatalf("mode=%q: missing parent", mode)
		}
		if p.SubagentCount != 65 || p.ActiveSubagentCount != 1 || p.HistoricalSubagentCount != 64 {
			t.Fatalf("mode=%q: want counts 65/1/64, got %d/%d/%d", mode, p.SubagentCount, p.ActiveSubagentCount, p.HistoricalSubagentCount)
		}
		if !p.IsActive {
			t.Fatalf("mode=%q: expected parent IsActive=true because child 65 is active", mode)
		}
		if len(p.SubagentChildren) != 64 {
			t.Fatalf("mode=%q: expected all 64 SubagentChildren preserved, got %d", mode, len(p.SubagentChildren))
		}
	}

	// 2. "active_only" prunes all 64 historical links while keeping counts 65/1/64 and parent IsActive=true.
	agents, _ := svc.ListActiveAgents(ctx, ActiveAgentsOptions{
		Limit:                   20,
		IncludeSubagentChildren: "active_only",
	})
	p := findParent(agents)
	if p == nil {
		t.Fatal("active_only: missing parent")
	}
	if p.SubagentCount != 65 || p.ActiveSubagentCount != 1 || p.HistoricalSubagentCount != 64 || !p.IsActive {
		t.Fatalf("active_only: unexpected counts/active: count=%d active=%d hist=%d isActive=%v",
			p.SubagentCount, p.ActiveSubagentCount, p.HistoricalSubagentCount, p.IsActive)
	}
	if len(p.SubagentChildren) != 0 {
		t.Fatalf("active_only: expected 0 historical SubagentChildren retained, got %d", len(p.SubagentChildren))
	}

	// 3. "none" omits SubagentChildren while keeping exact counts and parent IsActive=true.
	agents, _ = svc.ListActiveAgents(ctx, ActiveAgentsOptions{
		Limit:                   20,
		IncludeSubagentChildren: "none",
	})
	p = findParent(agents)
	if p == nil || p.SubagentCount != 65 || p.ActiveSubagentCount != 1 || p.HistoricalSubagentCount != 64 || !p.IsActive || len(p.SubagentChildren) != 0 {
		t.Fatalf("none: unexpected parent summary: %+v", p)
	}

	// 4. When one of the 64 stored SubagentChildren links IS active (matched by session_id with empty AgentID),
	//    "active_only" retains ONLY that 1 active link while counts update to 65/2/63!
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-hist-row-00",
		SessionID: histLinks[0].SessionID,
		Client:    "antigravity",
		Repo:      "snissn/treedb-repo-mcp",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence reactivate hist 0: %v", err)
	}
	agents, _ = svc.ListActiveAgents(ctx, ActiveAgentsOptions{
		Limit:                   20,
		IncludeSubagentChildren: "active_only",
	})
	p = findParent(agents)
	if p == nil {
		t.Fatal("active_only (reactivated): missing parent")
	}
	if p.SubagentCount != 65 || p.ActiveSubagentCount != 2 || p.HistoricalSubagentCount != 63 {
		t.Fatalf("active_only (reactivated): want 65/2/63, got %d/%d/%d", p.SubagentCount, p.ActiveSubagentCount, p.HistoricalSubagentCount)
	}
	if len(p.SubagentChildren) != 1 || p.SubagentChildren[0].SessionID != histLinks[0].SessionID {
		t.Fatalf("active_only (reactivated): expected only active link %s, got %+v", histLinks[0].SessionID, p.SubagentChildren)
	}
}
