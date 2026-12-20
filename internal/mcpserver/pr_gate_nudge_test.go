package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPRGateMCPTool_OfflineNudgeChecksExactSession(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)

	coordSvc, err := srv.activeCoord()
	if err != nil {
		t.Fatalf("srv.activeCoord: %v", err)
	}
	_, unsub, err := coordSvc.SubscribeMessages("agent-sibn", "watch", "session-sib-a-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	callWatch := func(sessID string) string {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "pr_gate",
				"arguments": map[string]any{
					"action":     "watch",
					"repo":       "tree-db/treedb-repo-mcp",
					"pr":         659,
					"agent_id":   "agent-sibn",
					"session_id": sessID,
				},
			},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		return rec.Body.String()
	}

	// Session A has an active watcher -> no offline nudge.
	respA := callWatch("session-sib-a-0001")
	if strings.Contains(respA, "WATCHER OFFLINE") {
		t.Fatalf("expected session A with active watcher to suppress offline nudge, got: %s", respA)
	}
	// Session B shares agent_id but has NO watcher -> must still receive offline nudge.
	respB := callWatch("session-sib-b-0001")
	if !strings.Contains(respB, "WATCHER OFFLINE") || !strings.Contains(respB, "--session-id session-sib-b-0001") {
		t.Fatalf("expected session B without active watcher to receive offline nudge, got: %s", respB)
	}
}

func TestPRGateMCPTool_OfflineNudgeChecksWatcherRepoFilter(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/repo-a",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)

	coordSvc, err := srv.activeCoord()
	if err != nil {
		t.Fatalf("srv.activeCoord: %v", err)
	}
	// Subscribe same session strictly to repo A.
	_, unsub, err := coordSvc.SubscribeMessages("agent-rf", "watch", "session-rf-00001", "", "tree-db/repo-a")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	callWatch := func(repo string) string {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "pr_gate",
				"arguments": map[string]any{
					"action":     "watch",
					"repo":       repo,
					"pr":         661,
					"agent_id":   "agent-rf",
					"session_id": "session-rf-00001",
				},
			},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		return rec.Body.String()
	}

	// Repo A matches watcher filter -> no offline nudge.
	respA := callWatch("tree-db/repo-a")
	if strings.Contains(respA, "WATCHER OFFLINE") {
		t.Fatalf("expected repo A watcher to suppress offline nudge on repo A, got: %s", respA)
	}
	// Repo B does NOT match repo A watcher filter -> must still receive offline nudge.
	respB := callWatch("tree-db/repo-b")
	if !strings.Contains(respB, "WATCHER OFFLINE") || !strings.Contains(respB, "--session-id session-rf-00001") {
		t.Fatalf("expected repo A watcher to NOT suppress offline nudge on repo B, got: %s", respB)
	}

	// Also verify sessionless watcher repo filter check.
	_, unsubSL, err := coordSvc.SubscribeMessages("agent-rf-sl", "watch", "", "", "tree-db/repo-a")
	if err != nil {
		t.Fatalf("SubscribeMessages sessionless: %v", err)
	}
	defer unsubSL()
	callWatchSL := func(repo string) string {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "pr_gate",
				"arguments": map[string]any{
					"action":   "watch",
					"repo":     repo,
					"pr":       662,
					"agent_id": "agent-rf-sl",
				},
			},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		return rec.Body.String()
	}
	if respSLA := callWatchSL("tree-db/repo-a"); strings.Contains(respSLA, "WATCHER OFFLINE") {
		t.Fatalf("expected sessionless repo A watcher to suppress offline nudge on repo A, got: %s", respSLA)
	}
	if respSLB := callWatchSL("tree-db/repo-b"); !strings.Contains(respSLB, "WATCHER OFFLINE") {
		t.Fatalf("expected sessionless repo A watcher to NOT suppress offline nudge on repo B, got: %s", respSLB)
	}

	// Sibling session B having a watcher on the same agent_id must NOT suppress
	// session A's offline nudge when agent-rf-sib resolves to session A.
	_, unsubSib, err := coordSvc.SubscribeMessages("agent-rf-sib", "watch", "session-rf-sib-b", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages sibling: %v", err)
	}
	defer unsubSib()
	if _, err := coordSvc.TouchPresence(context.Background(), coord.TouchPresenceInput{
		AgentID:   "agent-rf-sib",
		SessionID: "session-rf-sib-a",
		Status:    "working",
		Summary:   "session A active",
	}); err != nil {
		t.Fatalf("TouchPresence session A: %v", err)
	}
	reqSib, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":   "watch",
				"repo":     "tree-db/repo-a",
				"pr":       663,
				"agent_id": "agent-rf-sib",
			},
		},
	})
	httpReqSib := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqSib))
	httpReqSib.Header.Set("Content-Type", "application/json")
	recSib := httptest.NewRecorder()
	srv.ServeHTTP(recSib, httpReqSib)
	if !strings.Contains(recSib.Body.String(), "WATCHER OFFLINE") {
		t.Fatalf("expected sibling session watcher to NOT suppress unpinned watch offline nudge, got: %s", recSib.Body.String())
	}
}

func TestPRGateMCPTool_ExplicitXSessionHeaderWithMCPPrefixPreserved(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)

	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":   "watch",
				"repo":     "tree-db/treedb-repo-mcp",
				"pr":       664,
				"agent_id": "agent-xhdr",
			},
		},
	})
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Agent-Id", "agent-xhdr")
	httpReq.Header.Set("X-Session-Id", "mcp_session_alpha")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httpReq)

	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Result.IsError || len(resp.Result.Content) == 0 {
		t.Fatalf("watch with explicit X-Session-Id failed: err=%v raw=%s", err, rec.Body.String())
	}
	var watchRes coord.PRGateWatchResult
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &watchRes); err != nil {
		t.Fatalf("unmarshal watch result: %v", err)
	}
	if len(watchRes.Watch.Subscribers) != 1 || watchRes.Watch.Subscribers[0].SessionID != "mcp_session_alpha" {
		t.Fatalf("expected explicit X-Session-Id mcp_session_alpha preserved, got %+v", watchRes.Watch.Subscribers)
	}
	if !strings.Contains(rec.Body.String(), "--session-id mcp_session_alpha") {
		t.Fatalf("expected offline nudge to include --session-id mcp_session_alpha, got: %s", rec.Body.String())
	}
}

func TestPRGateMCPTool_ListDoesNotAdoptFilterAgentAsCaller(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)

	coordSvc, err := srv.activeCoord()
	if err != nil {
		t.Fatalf("srv.activeCoord: %v", err)
	}
	if _, err := coordSvc.SendMessage(context.Background(), coord.SendMessageInput{
		FromAgentID: "sender-x",
		ToAgentID:   "other-agent",
		Repo:        "tree-db/treedb-repo-mcp",
		Subject:     "private-for-other",
		Body:        "do not pop on pr_gate list",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pr_gate",
			"arguments": map[string]any{
				"action":   "list",
				"agent_id": "other-agent",
			},
		},
	})
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Mcp-Session-Id", "mcp_anonymous_list_001")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httpReq)

	if strings.Contains(rec.Body.String(), "private-for-other") {
		t.Fatalf("pr_gate(list, agent_id=other-agent) must NOT pop other-agent's messages, got: %s", rec.Body.String())
	}
	if bound := srv.lookupSessionAgent("mcp_anonymous_list_001"); bound.AgentID != "" {
		t.Fatalf("pr_gate(list, agent_id=other-agent) must NOT bind transport to other-agent, got %+v", bound)
	}
	inbox, err := coordSvc.Inbox(context.Background(), coord.InboxOptions{AgentID: "other-agent"})
	if err != nil || inbox.UnreadCount != 1 {
		t.Fatalf("expected other-agent unread message intact, err=%v inbox=%+v", err, inbox)
	}
}

func TestPRGateMCPTool_UnwatchExplicitEmptySessionRemovesSessionlessWatch(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)

	post := func(headers map[string]string, args map[string]any) string {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "pr_gate",
				"arguments": args,
			},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			httpReq.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		return rec.Body.String()
	}

	// 1. Register a sessionless watch.
	post(map[string]string{"Mcp-Session-Id": "mcp_unw_0001"}, map[string]any{
		"action":   "watch",
		"repo":     "tree-db/treedb-repo-mcp",
		"pr":       665,
		"agent_id": "agent-unw",
	})
	// 2. Bind the transport to a canonical session via a subsequent watch on the same PR.
	post(map[string]string{"Mcp-Session-Id": "mcp_unw_0001", "X-Session-Id": "session-unw-canon"}, map[string]any{
		"action":   "watch",
		"repo":     "tree-db/treedb-repo-mcp",
		"pr":       665,
		"agent_id": "agent-unw",
	})
	// 3. Unwatch with explicit session_id: "" MUST remove ONLY the sessionless watch.
	post(map[string]string{"Mcp-Session-Id": "mcp_unw_0001", "X-Session-Id": "session-unw-canon"}, map[string]any{
		"action":     "unwatch",
		"repo":       "tree-db/treedb-repo-mcp",
		"pr":         665,
		"agent_id":   "agent-unw",
		"session_id": "",
	})

	w, err := srv.PRGateWatcher()
	if err != nil {
		t.Fatalf("PRGateWatcher: %v", err)
	}
	stRes, err := w.Status("tree-db/treedb-repo-mcp", 665)
	if err != nil || stRes.Watch == nil {
		t.Fatalf("Status after explicit empty unwatch: err=%v res=%+v", err, stRes)
	}
	if len(stRes.Watch.Subscribers) != 1 || stRes.Watch.Subscribers[0].SessionID != "session-unw-canon" {
		t.Fatalf("expected only canonical session watch remaining, got %+v", stRes.Watch.Subscribers)
	}
}

func TestPRGateMCPTool_FilteredWaiterStillReceivesOfflineNudge(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)
	coordSvc, err := srv.activeCoord()
	if err != nil {
		t.Fatalf("srv.activeCoord: %v", err)
	}

	// Register a filtered long-poll waiter for an unrelated thread/priority.
	_, unsubThread, err := coordSvc.SubscribeSessionWithOptions(coord.SubscribeSessionOptions{
		AgentID:   "agent-fw",
		Transport: "watch",
		SessionID: "session-fw-0001",
		Repo:      "tree-db/treedb-repo-mcp",
		ThreadID:  "unrelated-thread",
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions(thread): %v", err)
	}
	defer unsubThread()

	_, unsubPrio, err := coordSvc.SubscribeSessionWithOptions(coord.SubscribeSessionOptions{
		AgentID:   "agent-fwp",
		Transport: "watch",
		SessionID: "session-fwp-0001",
		Repo:      "tree-db/treedb-repo-mcp",
		Priority:  "urgent",
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions(priority): %v", err)
	}
	defer unsubPrio()

	for _, tc := range []struct {
		agent string
		sess  string
		pr    int
	}{
		{agent: "agent-fw", sess: "session-fw-0001", pr: 666},
		{agent: "agent-fwp", sess: "session-fwp-0001", pr: 667},
	} {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "pr_gate",
				"arguments": map[string]any{
					"action":     "watch",
					"repo":       "tree-db/treedb-repo-mcp",
					"pr":         tc.pr,
					"agent_id":   tc.agent,
					"session_id": tc.sess,
				},
			},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		if !strings.Contains(rec.Body.String(), "WATCHER OFFLINE") {
			t.Fatalf("expected filtered waiter (%s/%s) to still receive offline nudge, got: %s", tc.agent, tc.sess, rec.Body.String())
		}
	}
}

func TestPRGateMCPTool_UsesBoundSessionAgentWhenAgentIDOmitted(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		RepoDir:    tmp,
		DataDir:    filepath.Join(tmp, "db"),
		GitHubRepo: "tree-db/treedb-repo-mcp",
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := New(st, nil)

	callTool := func(headers map[string]string, tool string, args map[string]any) string {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      tool,
				"arguments": args,
			},
		})
		httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(req))
		httpReq.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			httpReq.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httpReq)
		return rec.Body.String()
	}

	const mcpSess = "mcp_bound_agent_001"
	const canonSess = "session-bound-agent-0001"
	// Bind transport session identity via agent_activity.
	bindBody := callTool(map[string]string{
		"Mcp-Session-Id": mcpSess,
	}, "agent_activity", map[string]any{
		"agent_id":   "bound-worker",
		"session_id": canonSess,
	})
	if strings.Contains(bindBody, `"isError":true`) {
		t.Fatalf("agent_activity bind failed: %s", bindBody)
	}

	// Subsequent pr_gate watch/unwatch carry ONLY Mcp-Session-Id (no X-Agent-Id, no agent_id).
	watchBody := callTool(map[string]string{
		"Mcp-Session-Id": mcpSess,
	}, "pr_gate", map[string]any{
		"action": "watch",
		"repo":   "tree-db/treedb-repo-mcp",
		"pr":     1111,
	})
	if strings.Contains(watchBody, `"isError":true`) || !strings.Contains(watchBody, `bound-worker`) {
		t.Fatalf("expected watch to fall back to transport-bound agent_id, got: %s", watchBody)
	}

	unwatchBody := callTool(map[string]string{
		"Mcp-Session-Id": mcpSess,
	}, "pr_gate", map[string]any{
		"action": "unwatch",
		"repo":   "tree-db/treedb-repo-mcp",
		"pr":     1111,
	})
	if strings.Contains(unwatchBody, `"isError":true`) || !strings.Contains(unwatchBody, `\"removed\":true`) {
		t.Fatalf("expected unwatch to fall back to transport-bound agent_id and remove watch, got: %s", unwatchBody)
	}
}
