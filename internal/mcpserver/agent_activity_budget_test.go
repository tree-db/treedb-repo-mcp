package mcpserver_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type activityResponse struct {
	ActiveAgents []struct {
		AgentID  string `json:"agent_id"`
		IsActive bool   `json:"is_active"`
	} `json:"active_agents"`
	AgentSummary struct {
		ActiveTotalCount int `json:"active_total_count"`
		InactiveCount    int `json:"inactive_count"`
	} `json:"agent_summary"`
	Sessions       []json.RawMessage `json:"sessions"`
	RecentTurns    []json.RawMessage `json:"recent_turns"`
	UnreadMessages []map[string]any  `json:"unread_messages"`
	Omitted        map[string]int    `json:"omitted"`
}

func newActivityServer(t *testing.T) *mcpserver.Server {
	t.Helper()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(t.TempDir(), "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return mcpserver.NewMemoryOnly(st, memory.NewService(st))
}

func mustCall(t *testing.T, srv *mcpserver.Server, name string, args map[string]any) string {
	t.Helper()
	txt, isErr := callMCPTool(t, srv, name, args)
	if isErr {
		t.Fatalf("%s failed: %s", name, txt)
	}
	return txt
}

func registerFleet(t *testing.T, srv *mcpserver.Server, prefix, status string, n int) {
	t.Helper()
	for i := range n {
		mustCall(t, srv, "register_turn", map[string]any{
			"agent_id":   fmt.Sprintf("%s-%03d", prefix, i),
			"session_id": fmt.Sprintf("sess-%s-%03d", prefix, i),
			"status":     status,
			"summary":    strings.Repeat("long summary text ", 40),
		})
	}
}

func activity(t *testing.T, srv *mcpserver.Server, args map[string]any) (activityResponse, int) {
	t.Helper()
	txt := mustCall(t, srv, "agent_activity", args)
	var resp activityResponse
	if err := json.Unmarshal([]byte(txt), &resp); err != nil {
		t.Fatalf("unmarshal agent_activity: %v", err)
	}
	return resp, len(txt)
}

func TestAgentActivityLimitKeepsActiveAgentsFirst(t *testing.T) {
	srv := newActivityServer(t)
	registerFleet(t, srv, "working", "working", 5)
	registerFleet(t, srv, "finished", "done", 60)

	resp, size := activity(t, srv, map[string]any{"limit": 15})
	if len(resp.ActiveAgents) > 15 || len(resp.Sessions) > 15 || len(resp.RecentTurns) > 15 {
		t.Fatalf("limit=15 returned %d agents, %d sessions, %d turns", len(resp.ActiveAgents), len(resp.Sessions), len(resp.RecentTurns))
	}
	for i := range 5 {
		if !resp.ActiveAgents[i].IsActive {
			t.Fatalf("row %d (%s) is inactive, want the 5 active agents first", i, resp.ActiveAgents[i].AgentID)
		}
	}
	if got := len(resp.ActiveAgents) + resp.Omitted["active_agents"]; got != 65 {
		t.Fatalf("returned plus omitted agents = %d, want 65 (omitted=%v)", got, resp.Omitted)
	}
	if resp.Omitted["active_agents_working"] != 0 {
		t.Fatalf("no active agent was hidden, got omitted=%v", resp.Omitted)
	}
	if resp.AgentSummary.ActiveTotalCount != 5 || resp.AgentSummary.InactiveCount != 60 {
		t.Fatalf("agent_summary must cover the whole fleet, got %+v", resp.AgentSummary)
	}
	if size > 40000 {
		t.Fatalf("response is %d bytes, want at most 40000", size)
	}
}

func TestAgentActivityDefaultStaysUnderSizeBudget(t *testing.T) {
	srv := newActivityServer(t)
	registerFleet(t, srv, "working", "working", 5)
	registerFleet(t, srv, "finished", "done", 60)

	resp, size := activity(t, srv, map[string]any{})
	if size > 40000 {
		t.Fatalf("response is %d bytes, want at most 40000", size)
	}
	active := 0
	for _, a := range resp.ActiveAgents {
		if a.IsActive {
			active++
		}
	}
	if active != 5 {
		t.Fatalf("size budget removed active agents: got %d, want 5", active)
	}
}

func TestAgentActivityReportsHiddenActiveAgents(t *testing.T) {
	srv := newActivityServer(t)
	registerFleet(t, srv, "working", "working", 8)

	resp, _ := activity(t, srv, map[string]any{"limit": 3})
	if len(resp.ActiveAgents) != 3 || resp.Omitted["active_agents_working"] != 5 {
		t.Fatalf("got %d agents, omitted=%v, want 3 and 5 hidden active", len(resp.ActiveAgents), resp.Omitted)
	}

	resp, _ = activity(t, srv, map[string]any{"limit": 100})
	if len(resp.ActiveAgents) != 8 || resp.Omitted["active_agents"] != 0 {
		t.Fatalf("got %d agents, omitted=%v, want all 8", len(resp.ActiveAgents), resp.Omitted)
	}
}

func TestMessagesOmitPerRecipientMaps(t *testing.T) {
	srv := newActivityServer(t)
	mustCall(t, srv, "agent_message", map[string]any{
		"action": "send", "agent_id": "sender", "session_id": "sess-sender-0001",
		"to_agent_id": "*", "subject": "hello", "body": strings.Repeat("x", 3000),
	})
	for i := range 5 {
		id := fmt.Sprintf("reader-%d", i)
		sess := fmt.Sprintf("sess-reader-000%d", i)
		mustCall(t, srv, "agent_message", map[string]any{"action": "inbox", "agent_id": id, "session_id": sess})
	}

	check := func(source string, messages []map[string]any) {
		t.Helper()
		if len(messages) != 1 {
			t.Fatalf("%s returned %d messages, want 1", source, len(messages))
		}
		m := messages[0]
		for _, key := range []string{"delivered_by", "delivered_by_session", "ack_by", "ack_by_session", "recipient_id_keys", "pushed_live_to"} {
			if _, ok := m[key]; ok {
				t.Errorf("%s message still has %q", source, key)
			}
		}
		if _, ok := m["ack_count"]; !ok {
			t.Errorf("%s message lost ack_count", source)
		}
		if body, _ := m["body"].(string); len(body) != 3000 {
			t.Errorf("%s body is %d bytes, want the full 3000", source, len(body))
		}
	}

	var inbox struct {
		Messages []map[string]any `json:"messages"`
	}
	txt := mustCall(t, srv, "agent_message", map[string]any{"action": "inbox", "agent_id": "reader-9", "session_id": "sess-reader-0009"})
	if err := json.Unmarshal([]byte(txt), &inbox); err != nil {
		t.Fatal(err)
	}
	check("inbox", inbox.Messages)

	resp, _ := activity(t, srv, map[string]any{"agent_id": "reader-8", "session_id": "sess-reader-0008"})
	check("agent_activity", resp.UnreadMessages)
}

func TestAgentActivityShortensTextWhenOnlyProtectedRowsRemain(t *testing.T) {
	srv := newActivityServer(t)
	registerFleet(t, srv, "working", "working", 20)
	for i := range 20 {
		mustCall(t, srv, "agent_message", map[string]any{
			"action": "send", "agent_id": "sender", "session_id": "sess-sender-0001",
			"to_agent_id": "reader", "subject": fmt.Sprintf("m%d", i), "body": strings.Repeat("é", 4000),
		})
	}

	resp, size := activity(t, srv, map[string]any{"agent_id": "reader", "session_id": "sess-reader-0001"})
	if size > 40000 {
		t.Fatalf("response is %d bytes, want at most 40000", size)
	}
	if len(resp.UnreadMessages) != 20 {
		t.Fatalf("got %d unread messages, want all 20", len(resp.UnreadMessages))
	}
	m := resp.UnreadMessages[0]
	if m["truncated"] != true || m["original_runes"] != float64(4000) {
		t.Fatalf("shortened message must say so, got truncated=%v original_runes=%v", m["truncated"], m["original_runes"])
	}
}
