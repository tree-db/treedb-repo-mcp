package mcpserver_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestRegisterTurnStructuredLanesAndNextStepsCoercion(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.NewMemoryOnly(st, memory.NewService(st))

	// 1. Verify initialize instructions mention lane, current_work, work_summary, next_steps.
	rawInit, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var initEnv struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawInit, &initEnv); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	for _, want := range []string{"lane=", "current_work=", "work_summary=", "next_steps="} {
		if !strings.Contains(initEnv.Result.Instructions, want) {
			t.Fatalf("expected %q in initialize instructions", want)
		}
	}

	// 2. Call register_turn(working) with lane + current_work and NO summary.
	txt, isErr := callMCPTool(t, srv, "register_turn", map[string]any{
		"agent_id":     "agy-lane-worker",
		"session_id":   "sess-lane-worker-01",
		"repo":         "snissn/treedb-repo-mcp",
		"status":       "working",
		"lane":         "treedb-repo-mcp: owner dashboard lanes",
		"current_work": "Implementing quick filters and structured agent cards",
	})
	if isErr {
		t.Fatalf("register_turn(working) failed: %s", txt)
	}
	var turn1 coord.TurnRecord
	if err := json.Unmarshal([]byte(txt), &turn1); err != nil {
		t.Fatalf("unmarshal turn1: %v", err)
	}
	if turn1.Lane != "treedb-repo-mcp: owner dashboard lanes" ||
		turn1.CurrentWork != "Implementing quick filters and structured agent cards" ||
		turn1.Summary == "" {
		t.Fatalf("unexpected turn1: %+v", turn1)
	}

	// 3. Call register_turn(done) omitting lane and passing next_steps as a single newline-delimited string.
	txt, isErr = callMCPTool(t, srv, "register_turn", map[string]any{
		"agent_id":     "agy-lane-worker",
		"session_id":   "sess-lane-worker-01",
		"repo":         "snissn/treedb-repo-mcp",
		"status":       "done",
		"work_summary": "Merged dashboard upgrade PR #375",
		"next_steps":   "- Deploy linux/amd64 binary to host185\n- Ping active agents to populate lanes",
	})
	if isErr {
		t.Fatalf("register_turn(done) failed: %s", txt)
	}
	var turn2 coord.TurnRecord
	if err := json.Unmarshal([]byte(txt), &turn2); err != nil {
		t.Fatalf("unmarshal turn2: %v", err)
	}
	if len(turn2.NextSteps) != 2 || turn2.NextSteps[0] != "Deploy linux/amd64 binary to host185" {
		t.Fatalf("expected coerced next_steps, got %#v", turn2.NextSteps)
	}

	// 4. Verify agent_activity returns sticky lane, cleared current_work, work_summary, next_steps, has_follow_ups, activity_state.
	actTxt, isErr := callMCPTool(t, srv, "agent_activity", map[string]any{
		"repo": "snissn/treedb-repo-mcp",
	})
	if isErr {
		t.Fatalf("agent_activity failed: %s", actTxt)
	}
	var actResp struct {
		ActiveAgents []coord.AgentSummary `json:"active_agents"`
	}
	if err := json.Unmarshal([]byte(actTxt), &actResp); err != nil {
		t.Fatalf("unmarshal agent_activity: %v", err)
	}
	if len(actResp.ActiveAgents) != 1 {
		t.Fatalf("expected 1 agent in agent_activity, got %d", len(actResp.ActiveAgents))
	}
	a := actResp.ActiveAgents[0]
	if a.Lane != "treedb-repo-mcp: owner dashboard lanes" {
		t.Fatalf("expected sticky lane, got %q", a.Lane)
	}
	if a.CurrentWork != "" {
		t.Fatalf("expected current_work cleared on done, got %q", a.CurrentWork)
	}
	if a.WorkSummary != "Merged dashboard upgrade PR #375" || !a.HasFollowUps || len(a.NextSteps) != 2 || a.ActivityState != "done" {
		t.Fatalf("unexpected AgentSummary in agent_activity: %+v", a)
	}
}
