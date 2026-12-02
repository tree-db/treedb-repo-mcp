package mcpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestMCPPiggybackPushAndSSENotifications(t *testing.T) {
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
	ts := httptest.NewServer(srv)
	defer ts.Close()

	postMCP := func(headers map[string]string, name string, args map[string]any) (content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		}
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp %s: %v", name, err)
		}
		defer resp.Body.Close()
		var env struct {
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		if env.Result.IsError {
			t.Fatalf("tool %s returned error: %+v", name, env.Result.Content)
		}
		return env.Result.Content
	}

	// 1. Agent announces presence via agent_activity(heartbeat=true) and binds Mcp-Session-Id.
	actContent := postMCP(
		map[string]string{"Mcp-Session-Id": "sess-piggy", "X-Agent-Id": "codex-piggy"},
		"agent_activity",
		map[string]any{
			"agent_id":  "codex-piggy",
			"heartbeat": true,
			"repo":      "snissn/gomap",
			"status":    "working",
			"summary":   "Auditing indexes",
		},
	)
	var actResp map[string]any
	if err := json.Unmarshal([]byte(actContent[0].Text), &actResp); err != nil {
		t.Fatalf("decode agent_activity: %v", err)
	}
	if agents, ok := actResp["active_agents"].([]any); !ok || len(agents) != 1 {
		t.Fatalf("expected 1 active agent in agent_activity, got %+v", actResp["active_agents"])
	}

	// 2. Owner sends a direct message to codex-piggy.
	postMCP(nil, "agent_message", map[string]any{
		"action":        "send",
		"from_agent_id": "owner",
		"to_agent_id":   "codex-piggy",
		"priority":      "urgent",
		"subject":       "Stop and check",
		"body":          "Hold off on pushing until benchmarks finish.",
	})

	// 3. Next MCP tool call using ONLY Mcp-Session-Id (no agent_id in args) automatically
	//    receives piggyback push as Content[1] while Content[0] remains valid JSON!
	recallContent := postMCP(
		map[string]string{"Mcp-Session-Id": "sess-piggy"},
		"memory_recall",
		map[string]any{"query": "benchmarks"},
	)
	if len(recallContent) != 2 {
		t.Fatalf("expected 2 content items (JSON + piggyback push), got %d: %+v", len(recallContent), recallContent)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(recallContent[0].Text), &parsed); err != nil {
		t.Fatalf("Content[0] must remain valid JSON, err=%v", err)
	}
	if !strings.Contains(recallContent[1].Text, "[TREEDB PUSH:") || !strings.Contains(recallContent[1].Text, "Hold off on pushing") {
		t.Fatalf("expected piggyback push in Content[1], got: %s", recallContent[1].Text)
	}

	// 4. Subsequent tool call does NOT duplicate already-pushed message.
	recallAgain := postMCP(
		map[string]string{"Mcp-Session-Id": "sess-piggy"},
		"memory_recall",
		map[string]any{"query": "benchmarks"},
	)
	if len(recallAgain) != 1 {
		t.Fatalf("expected no duplicate piggyback push, got %d items: %+v", len(recallAgain), recallAgain)
	}

	// 5. Open GET /mcp?agent_id=agent-sse SSE push stream and verify real-time JSON-RPC notification.
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?agent_id=agent-sse&repo=snissn/gomap", nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	gotDataCh := make(chan string, 2)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				gotDataCh <- strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	// Send message from owner -> should arrive live over GET /mcp SSE.
	sendRes := postMCP(nil, "agent_message", map[string]any{
		"action":        "send",
		"from_agent_id": "owner",
		"to_agent_id":   "agent-sse",
		"repo":          "snissn/gomap",
		"priority":      "high",
		"body":          "Live SSE push works!",
	})
	var sendPayload struct {
		DeliveryMode string `json:"delivery_mode"`
	}
	if err := json.Unmarshal([]byte(sendRes[0].Text), &sendPayload); err != nil || sendPayload.DeliveryMode != "live_push" {
		t.Fatalf("expected delivery_mode=live_push for SSE-connected agent, got: %s", sendRes[0].Text)
	}

	select {
	case raw := <-gotDataCh:
		if !strings.Contains(raw, `"method":"notifications/message"`) || !strings.Contains(raw, "Live SSE push works!") {
			t.Fatalf("unexpected SSE JSON-RPC frame: %s", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for GET /mcp SSE push notification")
	}
}
