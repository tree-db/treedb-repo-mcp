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

func TestPiPresenceCoalescingAndGeneratedAgentIDs(t *testing.T) {
	// 1. Unit checks for isHarnessHookClient and isGeneratedHookAgentID.
	for _, c := range []string{"pi", "Pi", " pi ", "antigravity", "codex", "claude-code", "agent-hook"} {
		if !isHarnessHookClient(c) {
			t.Fatalf("isHarnessHookClient(%q) = false, want true", c)
		}
	}
	for _, c := range []string{"", "node", "cursor", "vscode"} {
		if isHarnessHookClient(c) {
			t.Fatalf("isHarnessHookClient(%q) = true, want false", c)
		}
	}

	const sessA = "90dbc0c1-ad90-4444-8888-111111111111"
	const sessB = "e5f6a7b8-1234-4567-89ab-222222222222"
	const sessV7A = "019504a1-2b3c-7def-8000-111111111111"
	const sessV7B = "019504a1-2b3c-7def-8000-222222222222"
	genCases := []struct {
		agentID   string
		sessionID string
		want      bool
	}{
		{agentID: "pi-90dbc0c1", sessionID: sessA, want: true},
		{agentID: "pi-treedb-90dbc0c1", sessionID: sessA, want: true},
		{agentID: "PI-TREEDB-90DBC0C1", sessionID: sessA, want: true},
		{agentID: "pi-" + sessV7A, sessionID: sessV7A, want: true},
		{agentID: "pi-" + sessV7A, sessionID: sessV7B, want: false},
		{agentID: "pi", sessionID: sessA, want: true},
		{agentID: "pi", sessionID: "", want: true},
		// Descriptive pi-* names MUST NOT be misclassified as generated hook IDs.
		{agentID: "pi-treedb-opt", sessionID: sessA, want: false},
		{agentID: "pi-treedb-opt", sessionID: "opt-----", want: false},
		{agentID: "pi-opt-----", sessionID: "opt-----", want: true},
		{agentID: "pi", sessionID: "opt-----", want: true},
		{agentID: "pi-server-worker", sessionID: sessA, want: false},
		// Session suffix must actually match shortSID.
		{agentID: "pi-90dbc0c1", sessionID: sessB, want: false},
		{agentID: "pi-90dbc0c1", sessionID: "", want: false},
		{agentID: "pi-treedb-90dbc0c1", sessionID: sessB, want: false},
	}
	for _, tc := range genCases {
		if got := isGeneratedHookAgentID(tc.agentID, tc.sessionID); got != tc.want {
			t.Fatalf("isGeneratedHookAgentID(%q, %q) = %v, want %v", tc.agentID, tc.sessionID, got, tc.want)
		}
	}

	// 2. End-to-end presence coalescing for pi-<sid8>, pi-<repo>-<sid8>, bare "pi",
	//    and preservation of descriptive pi-treedb-opt.
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "coord-pi-db"),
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

	baseNow := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.nowFn = func() time.Time { return curNow }
	ctx := context.Background()

	// Session A: descriptive pi-treedb-opt + generated pi-<sid8> hook row.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "pi-treedb-opt",
		SessionID: sessA,
		Repo:      "tree-db/treedb-repo-mcp",
		Branch:    "feat/pi-494-server-compat",
		TaskRef:   "#494",
		Status:    "working",
		Summary:   "Optimizing Pi server compatibility",
		IncTurns:  true,
	}); err != nil {
		t.Fatalf("TouchPresence pi-treedb-opt: %v", err)
	}
	curNow = baseNow.Add(10 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "pi-90dbc0c1",
		SessionID:        sessA,
		Client:           "pi",
		Model:            "claude-sonnet-4-5",
		Status:           "idle",
		TokenInputTotal:  40000,
		TokenCacheRead:   30000,
		TokenOutputTotal: 1500,
		TokenTotal:       41500,
		LLMCalls:         6,
	}); err != nil {
		t.Fatalf("TouchPresence pi-90dbc0c1: %v", err)
	}

	// Session B: descriptive custom-worker + generated pi-<repo>-<sid8> hook row.
	curNow = baseNow.Add(15 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "custom-worker",
		SessionID: sessB,
		Repo:      "tree-db/treedb-repo-mcp",
		Status:    "working",
		Summary:   "Testing repo-prefixed Pi hook coalescing",
		IncTurns:  true,
	}); err != nil {
		t.Fatalf("TouchPresence custom-worker: %v", err)
	}
	curNow = baseNow.Add(20 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:    "pi-treedb-e5f6a7b8",
		SessionID:  sessB,
		Client:     "pi",
		Model:      "claude-opus-4-6",
		Status:     "working",
		TokenTotal: 12000,
	}); err != nil {
		t.Fatalf("TouchPresence pi-treedb-e5f6a7b8: %v", err)
	}

	// Session C: descriptive pi-treedb-opt-2 + bare "pi" hook row.
	const sessC = "1234abcd-5678-4999-8aaa-333333333333"
	curNow = baseNow.Add(25 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "pi-treedb-opt-2",
		SessionID: sessC,
		Status:    "working",
		IncTurns:  true,
	}); err != nil {
		t.Fatalf("TouchPresence pi-treedb-opt-2: %v", err)
	}
	curNow = baseNow.Add(30 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "pi",
		SessionID: sessC,
		Client:    "pi",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence bare pi: %v", err)
	}

	// Session D: older friendly ID + newer descriptive pi-treedb-opt -> pi-treedb-opt wins as freshest friendly ID.
	const sessD = "fedcba98-7654-4321-8bbb-444444444444"
	curNow = baseNow.Add(35 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "older-worker",
		SessionID: sessD,
		Status:    "working",
		IncTurns:  true,
	}); err != nil {
		t.Fatalf("TouchPresence older-worker: %v", err)
	}
	curNow = baseNow.Add(40 * time.Second)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "pi-treedb-opt-fresh",
		SessionID: sessD,
		Client:    "pi",
		Status:    "working",
		IncTurns:  true,
	}); err != nil {
		t.Fatalf("TouchPresence pi-treedb-opt-fresh: %v", err)
	}

	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{Limit: 20})
	if len(agents) != 4 {
		t.Fatalf("expected 4 coalesced agents, got %d: %+v", len(agents), agents)
	}
	byID := make(map[string]AgentSummary, len(agents))
	for _, a := range agents {
		byID[a.AgentID] = a
	}

	aRow, ok := byID["pi-treedb-opt"]
	if !ok {
		t.Fatalf("expected pi-treedb-opt preserved as primary AgentID, got %+v", agents)
	}
	if aRow.Client != "pi" || aRow.Status != "idle" || aRow.Model != "claude-sonnet-4-5" || aRow.TokenTotal != 41500 || aRow.Repo != "tree-db/treedb-repo-mcp" {
		t.Fatalf("unexpected merged Session A row: %+v", aRow)
	}
	if len(aRow.AliasIDs) != 1 || aRow.AliasIDs[0] != "pi-90dbc0c1" {
		t.Fatalf("expected AliasIDs=[pi-90dbc0c1], got %+v", aRow.AliasIDs)
	}

	bRow, ok := byID["custom-worker"]
	if !ok {
		t.Fatalf("expected custom-worker preserved as primary AgentID, got %+v", agents)
	}
	if bRow.Client != "pi" || bRow.Model != "claude-opus-4-6" || bRow.TokenTotal != 12000 {
		t.Fatalf("unexpected merged Session B row: %+v", bRow)
	}
	if len(bRow.AliasIDs) != 1 || bRow.AliasIDs[0] != "pi-treedb-e5f6a7b8" {
		t.Fatalf("expected AliasIDs=[pi-treedb-e5f6a7b8], got %+v", bRow.AliasIDs)
	}

	cRow, ok := byID["pi-treedb-opt-2"]
	if !ok {
		t.Fatalf("expected pi-treedb-opt-2 preserved over bare pi, got %+v", agents)
	}
	if cRow.Client != "pi" || len(cRow.AliasIDs) != 1 || cRow.AliasIDs[0] != "pi" {
		t.Fatalf("unexpected merged Session C row: %+v", cRow)
	}

	dRow, ok := byID["pi-treedb-opt-fresh"]
	if !ok {
		t.Fatalf("expected descriptive pi-treedb-opt-fresh to win over older-worker, got %+v", agents)
	}
	if len(dRow.AliasIDs) != 1 || dRow.AliasIDs[0] != "older-worker" {
		t.Fatalf("expected AliasIDs=[older-worker], got %+v", dRow.AliasIDs)
	}

	if sum.TokenTotal != 53500 || sum.TotalCount != 4 {
		t.Fatalf("expected exact coalesced fleet totals (53500 / 4 agents), got %+v", sum)
	}
}

func TestPiAliasDuplicatePruningSkipsUsageBearingRows(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "coord-pi-prune-usage-db"),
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

	baseNow := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.nowFn = func() time.Time { return curNow }
	ctx := context.Background()

	const sessZero = "90dbc0c1-ad90-4444-8888-111111111111"
	const sessTokens = "e5f6a7b8-1234-4567-89ab-222222222222"
	const sessLLMOnly = "1234abcd-5678-4999-8aaa-333333333333"

	// 1. Session with zero-usage older generated alias -> SHOULD be early-pruned after >1h.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "pi-90dbc0c1",
		SessionID: sessZero,
		Client:    "pi",
		Status:    "idle",
	}); err != nil {
		t.Fatalf("TouchPresence zero-usage old alias: %v", err)
	}
	// 2. Session with token-bearing older generated alias -> MUST NOT be early-pruned after >1h.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "pi-e5f6a7b8",
		SessionID:        sessTokens,
		Client:           "pi",
		Status:           "idle",
		TokenInputTotal:  40000,
		TokenCacheRead:   30000,
		TokenCacheWrite:  2000,
		TokenOutputTotal: 1500,
		TokenTotal:       41500,
		LLMCalls:         6,
		LLMCacheHits:     5,
	}); err != nil {
		t.Fatalf("TouchPresence token-bearing old alias: %v", err)
	}
	// 3. Session with LLM-call-only bare "pi" alias -> MUST NOT be early-pruned after >1h.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:      "pi",
		SessionID:    sessLLMOnly,
		Client:       "pi",
		Status:       "idle",
		LLMCalls:     4,
		LLMCacheHits: 2,
	}); err != nil {
		t.Fatalf("TouchPresence LLM-only bare pi alias: %v", err)
	}

	curNow = baseNow.Add(10 * time.Second)
	for _, tc := range []struct {
		aid string
		sid string
	}{
		{aid: "pi-treedb-90dbc0c1", sid: sessZero},
		{aid: "pi-treedb-e5f6a7b8", sid: sessTokens},
		{aid: "pi-1234abcd", sid: sessLLMOnly},
	} {
		if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
			AgentID:   tc.aid,
			SessionID: tc.sid,
			Client:    "pi",
			Status:    "idle",
		}); err != nil {
			t.Fatalf("TouchPresence newer alias %s: %v", tc.aid, err)
		}
	}

	// Advance past the 1h duplicate hook pruning threshold (>3600s), still well under 24h TTL.
	curNow = baseNow.Add(3700 * time.Second)
	pruned, err := svc.PruneStalePresence(ctx, presenceExpirySec, true)
	if err != nil {
		t.Fatalf("PruneStalePresence: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("expected only the 1 zero-usage duplicate alias pruned, got %d", pruned)
	}

	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{Limit: 20})
	if len(agents) != 3 {
		t.Fatalf("expected 3 coalesced sessions, got %d: %+v", len(agents), agents)
	}
	byID := make(map[string]AgentSummary, len(agents))
	for _, a := range agents {
		byID[a.AgentID] = a
	}

	zeroRow, ok := byID["pi-treedb-90dbc0c1"]
	if !ok {
		t.Fatalf("expected surviving pi-treedb-90dbc0c1, got %+v", agents)
	}
	if len(zeroRow.AliasIDs) != 0 {
		t.Fatalf("expected zero-usage stale alias pi-90dbc0c1 pruned, got AliasIDs=%+v", zeroRow.AliasIDs)
	}

	tokRow, ok := byID["pi-treedb-e5f6a7b8"]
	if !ok {
		t.Fatalf("expected coalesced pi-treedb-e5f6a7b8, got %+v", agents)
	}
	if tokRow.TokenTotal != 41500 || tokRow.TokenInputTotal != 40000 || tokRow.TokenCacheRead != 30000 || tokRow.TokenCacheWrite != 2000 || tokRow.TokenOutputTotal != 1500 || tokRow.LLMCalls != 6 || tokRow.LLMCacheHits != 5 {
		t.Fatalf("expected coalesced session to preserve full token/LLM usage, got %+v", tokRow)
	}
	if len(tokRow.AliasIDs) != 1 || tokRow.AliasIDs[0] != "pi-e5f6a7b8" {
		t.Fatalf("expected usage-bearing pi-e5f6a7b8 retained until normal TTL, got AliasIDs=%+v", tokRow.AliasIDs)
	}

	llmRow, ok := byID["pi-1234abcd"]
	if !ok {
		t.Fatalf("expected coalesced pi-1234abcd, got %+v", agents)
	}
	if llmRow.LLMCalls != 4 || llmRow.LLMCacheHits != 2 {
		t.Fatalf("expected coalesced session to preserve LLM usage from bare pi, got %+v", llmRow)
	}
	if len(llmRow.AliasIDs) != 1 || llmRow.AliasIDs[0] != "pi" {
		t.Fatalf("expected usage-bearing bare pi retained until normal TTL, got AliasIDs=%+v", llmRow.AliasIDs)
	}

	if sum.TokenTotal != 41500 || sum.LLMCalls != 10 {
		t.Fatalf("expected exact coalesced fleet totals (41500 tokens, 10 LLM calls), got %+v", sum)
	}

	// Normal 24h zero-turn TTL expiry still cleans up all rows once expired.
	curNow = baseNow.Add(25 * time.Hour)
	expired, err := svc.PruneStalePresence(ctx, presenceExpirySec, true)
	if err != nil {
		t.Fatalf("PruneStalePresence 25h: %v", err)
	}
	if expired != 5 {
		t.Fatalf("expected all 5 remaining zero-turn rows expired at 25h, got %d", expired)
	}
}
