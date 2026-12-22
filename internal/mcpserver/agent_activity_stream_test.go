package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestAgentActivityListsListenersAfterWorkingAgents(t *testing.T) {
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(t.TempDir(), "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := NewMemoryOnly(st, memory.NewService(st))
	coordSvc, err := srv.activeCoord()
	if err != nil {
		t.Fatal(err)
	}
	// More listeners than ListActiveAgents returns by default.
	const listeners = 301
	for i := range listeners {
		_, unsub, err := coordSvc.SubscribeSessionWithOptions(coord.SubscribeSessionOptions{
			AgentID: fmt.Sprintf("listener-%03d", i), SessionID: fmt.Sprintf("sess-listener-%04d", i), Transport: "claude-monitor",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()
	}
	if _, err := coordSvc.TouchPresence(context.Background(), coord.TouchPresenceInput{
		AgentID: "worker", SessionID: "sess-worker-0001", Status: "working",
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agent_activity","arguments":{"limit":1}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Result.Content) == 0 {
		t.Fatalf("bad response %s: %v", raw, err)
	}
	var resp struct {
		ActiveAgents []coord.AgentSummary `json:"active_agents"`
		Omitted      map[string]int       `json:"omitted"`
	}
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.ActiveAgents) != 1 || resp.ActiveAgents[0].AgentID != "worker" {
		t.Fatalf("limit=1 returned %+v, want the working agent", resp.ActiveAgents)
	}
	if resp.Omitted["active_agents"] != listeners || resp.Omitted["active_agents_working"] != 0 {
		t.Fatalf("omitted = %v, want every listener and no working agent", resp.Omitted)
	}
}
