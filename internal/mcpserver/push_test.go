package mcpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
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

func TestMCPStreamableHTTPGetSessionSSEAndDynamicRebind(t *testing.T) {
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

	postMCP := func(headers map[string]string, name string, args map[string]any) (string, http.Header) {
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
		if env.Result.IsError || len(env.Result.Content) == 0 {
			t.Fatalf("tool %s failed: %+v", name, env.Result)
		}
		return env.Result.Content[0].Text, resp.Header
	}

	// 0a. GET /mcp with NONE of agent_id / X-Agent-Id / Mcp-Session-Id / X-Session-Id still returns 400.
	badResp, err := http.Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp bare: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for bare GET /mcp, got %d", badResp.StatusCode)
	}

	// 0b. GET /mcp with ONLY X-Session-Id returns 200 text/event-stream and creates zero ghost rows.
	xSessCtx, cancelXSess := context.WithTimeout(context.Background(), 3*time.Second)
	xReq, _ := http.NewRequestWithContext(xSessCtx, http.MethodGet, ts.URL+"/mcp", nil)
	xReq.Header.Set("X-Session-Id", "x-sess-only-1234")
	xReq.Header.Set("Accept", "text/event-stream")
	xResp, err := http.DefaultClient.Do(xReq)
	if err != nil {
		cancelXSess()
		t.Fatalf("GET /mcp X-Session-Id: %v", err)
	}
	if xResp.StatusCode != http.StatusOK || !strings.Contains(xResp.Header.Get("Content-Type"), "text/event-stream") {
		_ = xResp.Body.Close()
		cancelXSess()
		t.Fatalf("expected 200 text/event-stream for X-Session-Id, got status=%d ct=%q", xResp.StatusCode, xResp.Header.Get("Content-Type"))
	}
	cancelXSess()
	_ = xResp.Body.Close()

	// 1. Standard MCP Streamable HTTP handshake: POST /mcp initialize (NO X-Agent-Id) -> extract Mcp-Session-Id.
	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"codex-rmcp","version":"1.0"}}}`)
	initReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(initBody))
	initReq.Header.Set("Content-Type", "application/json")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("POST /mcp initialize: %v", err)
	}
	_ = initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status=%d", initResp.StatusCode)
	}
	mcpSess := strings.TrimSpace(initResp.Header.Get("Mcp-Session-Id"))
	if mcpSess == "" {
		t.Fatal("expected non-empty Mcp-Session-Id header from initialize")
	}

	// 2. Open GET /mcp with ONLY Mcp-Session-Id + Accept: text/event-stream -> MUST return 200 OK SSE!
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp", nil)
	sseReq.Header.Set("Mcp-Session-Id", mcpSess)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp with Mcp-Session-Id: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for GET /mcp with Mcp-Session-Id, got %d", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	connectedCh := make(chan string, 1)
	dataCh := make(chan string, 8)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, ": connected ") {
				select {
				case connectedCh <- line:
				default:
				}
			} else if strings.HasPrefix(line, "data: ") {
				dataCh <- strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	select {
	case connLine := <-connectedCh:
		want := ": connected session_id=" + mcpSess + " transport=mcp-sse"
		if connLine != want {
			t.Fatalf("unexpected connected SSE comment: got %q, want %q", connLine, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial SSE connected line")
	}

	// 3. Verify ZERO ghost "session:..." rows appear in agent_activity while unbound.
	obsTxt, _ := postMCP(nil, "agent_activity", map[string]any{})
	var obsResp struct {
		ActiveAgents []coord.AgentSummary `json:"active_agents"`
	}
	if err := json.Unmarshal([]byte(obsTxt), &obsResp); err != nil {
		t.Fatalf("decode observer agent_activity: %v", err)
	}
	if len(obsResp.ActiveAgents) != 0 {
		t.Fatalf("expected zero ghost agent rows while GET /mcp is unbound, got %+v", obsResp.ActiveAgents)
	}

	// 4. Pre-send message to codex-stream BEFORE rebind -> queued.
	preTxt, _ := postMCP(nil, "agent_message", map[string]any{
		"action":        "send",
		"from_agent_id": "owner",
		"to_agent_id":   "codex-stream",
		"priority":      "high",
		"body":          "Catch-up message sent before rebind",
	})
	var preSend struct {
		DeliveryMode string `json:"delivery_mode"`
	}
	if err := json.Unmarshal([]byte(preTxt), &preSend); err != nil || preSend.DeliveryMode != "queued" {
		t.Fatalf("expected queued before rebind, got: %s", preTxt)
	}

	// 5. Send POST /mcp agent_activity(heartbeat=true, agent_id="codex-stream") with SAME Mcp-Session-Id ->
	//    triggers dynamic rebind + immediate catch-up delivery onto the ALREADY-OPEN GET /mcp SSE stream!
	bindTxt, _ := postMCP(
		map[string]string{"Mcp-Session-Id": mcpSess},
		"agent_activity",
		map[string]any{
			"heartbeat": true,
			"agent_id":  "codex-stream",
		},
	)
	var bindResp struct {
		ActiveAgents []coord.AgentSummary `json:"active_agents"`
	}
	if err := json.Unmarshal([]byte(bindTxt), &bindResp); err != nil {
		t.Fatalf("decode rebind agent_activity: %v", err)
	}
	var boundCodex *coord.AgentSummary
	for i := range bindResp.ActiveAgents {
		if strings.HasPrefix(strings.ToLower(bindResp.ActiveAgents[i].AgentID), "session:") {
			t.Fatalf("unexpected ghost session row after rebind: %+v", bindResp.ActiveAgents[i])
		}
		if bindResp.ActiveAgents[i].AgentID == "codex-stream" {
			a := bindResp.ActiveAgents[i]
			boundCodex = &a
		}
	}
	if boundCodex == nil || !boundCodex.PushConnected || boundCodex.PushStreams != 1 || boundCodex.DeliveryChannel != "live_push" {
		t.Fatalf("expected codex-stream push_connected immediately on rebind agent_activity, got %+v (all=%+v)", boundCodex, bindResp.ActiveAgents)
	}

	select {
	case raw := <-dataCh:
		if !strings.Contains(raw, `"method":"notifications/message"`) || !strings.Contains(raw, "Catch-up message sent before rebind") {
			t.Fatalf("unexpected catch-up SSE frame: %s", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for catch-up message on already-open GET /mcp SSE stream")
	}

	// 6. Send a second live message to codex-stream -> delivery_mode == "live_push" and arrives on same SSE stream!
	liveTxt, _ := postMCP(nil, "agent_message", map[string]any{
		"action":        "send",
		"from_agent_id": "owner",
		"to_agent_id":   "codex-stream",
		"priority":      "urgent",
		"body":          "Real-time live message after rebind",
	})
	var liveSend struct {
		DeliveryMode string `json:"delivery_mode"`
	}
	if err := json.Unmarshal([]byte(liveTxt), &liveSend); err != nil || liveSend.DeliveryMode != "live_push" {
		t.Fatalf("expected delivery_mode=live_push after rebind, got: %s", liveTxt)
	}

	select {
	case raw := <-dataCh:
		if !strings.Contains(raw, `"method":"notifications/message"`) || !strings.Contains(raw, "Real-time live message after rebind") {
			t.Fatalf("unexpected live SSE frame: %s", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live message on rebound GET /mcp SSE stream")
	}

	// 7. Cancel SSE context -> server runs unsub(), removes rebound sub from both maps, marks codex-stream offline!
	cancelSSE()
	_ = sseResp.Body.Close()
	select {
	case <-readerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE reader goroutine did not exit after cancel")
	}

	deadline := time.Now().Add(3 * time.Second)
	var afterAgent *coord.AgentSummary
	for time.Now().Before(deadline) {
		afterTxt, _ := postMCP(nil, "agent_activity", map[string]any{})
		var afterResp struct {
			ActiveAgents []coord.AgentSummary `json:"active_agents"`
		}
		if err := json.Unmarshal([]byte(afterTxt), &afterResp); err == nil {
			for i := range afterResp.ActiveAgents {
				if afterResp.ActiveAgents[i].AgentID == "codex-stream" {
					a := afterResp.ActiveAgents[i]
					afterAgent = &a
				}
			}
		}
		if afterAgent != nil && !afterAgent.PushConnected && afterAgent.PushStreams == 0 && afterAgent.Status == "offline" && !afterAgent.IsActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if afterAgent == nil || afterAgent.PushConnected || afterAgent.PushStreams != 0 || afterAgent.Status != "offline" || afterAgent.IsActive {
		t.Fatalf("expected codex-stream cleanly offline with 0 streams after SSE disconnect, got %+v", afterAgent)
	}
}

func TestMCPStreamableHTTPDeferredBindPreservesReplayControls(t *testing.T) {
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

	initSession := func() string {
		t.Helper()
		initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"codex-rmcp","version":"1.0"}}}`)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(initBody))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp initialize: %v", err)
		}
		_ = resp.Body.Close()
		sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id"))
		if resp.StatusCode != http.StatusOK || sid == "" {
			t.Fatalf("initialize failed: status=%d sid=%q", resp.StatusCode, sid)
		}
		return sid
	}

	postMCP := func(headers map[string]string, name string, args map[string]any) string {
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
		if env.Result.IsError || len(env.Result.Content) == 0 {
			t.Fatalf("tool %s failed: %+v", name, env.Result)
		}
		return env.Result.Content[0].Text
	}

	openSSE := func(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, <-chan string, <-chan struct{}) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		req.Header.Set("Accept", "text/event-stream")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", rawURL, err)
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			_ = resp.Body.Close()
			t.Fatalf("GET %s unexpected status=%d ct=%q", rawURL, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		connectedCh := make(chan string, 1)
		dataCh := make(chan string, 8)
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, ": connected ") {
					select {
					case connectedCh <- line:
					default:
					}
				} else if strings.HasPrefix(line, "data: ") {
					dataCh <- strings.TrimPrefix(line, "data: ")
				}
			}
		}()
		select {
		case <-connectedCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for SSE connected line on %s", rawURL)
		}
		return resp, dataCh, doneCh
	}

	// 1. deliver_unread=false skips historical catch-up on deferred bind, does NOT mark
	//    historical mail delivered, and still delivers subsequent live messages.
	t.Run("deliver_unread_false", func(t *testing.T) {
		const agentID = "codex-noreplay"
		preTxt := postMCP(nil, "agent_message", map[string]any{
			"action":        "send",
			"from_agent_id": "owner",
			"to_agent_id":   agentID,
			"body":          "Historical unread must NOT replay when deliver_unread=false",
		})
		var preMsg coord.MessageRecord
		if err := json.Unmarshal([]byte(preTxt), &preMsg); err != nil {
			t.Fatalf("decode preMsg: %v", err)
		}

		mcpSess := initSession()
		sseCtx, cancelSSE := context.WithTimeout(context.Background(), 10*time.Second)
		sseResp, dataCh, doneCh := openSSE(sseCtx, ts.URL+"/mcp?deliver_unread=false", map[string]string{
			"Mcp-Session-Id": mcpSess,
		})
		defer func() {
			cancelSSE()
			_ = sseResp.Body.Close()
			<-doneCh
		}()

		// Deferred identity bind via POST /mcp agent_activity.
		postMCP(map[string]string{"Mcp-Session-Id": mcpSess}, "agent_activity", map[string]any{
			"heartbeat": true,
			"agent_id":  agentID,
		})

		// Historical message MUST NOT be replayed onto SSE.
		select {
		case unexpected := <-dataCh:
			t.Fatalf("deliver_unread=false replayed historical message on deferred bind: %s", unexpected)
		case <-time.After(150 * time.Millisecond):
		}

		// Historical message MUST NOT be falsely marked delivered in inbox.
		inboxTxt := postMCP(nil, "agent_message", map[string]any{
			"action":   "inbox",
			"agent_id": agentID,
		})
		var inbox struct {
			Messages []coord.MessageRecord `json:"messages"`
		}
		if err := json.Unmarshal([]byte(inboxTxt), &inbox); err != nil {
			t.Fatalf("decode inbox: %v", err)
		}
		foundPre := false
		for _, m := range inbox.Messages {
			if m.ID == preMsg.ID {
				foundPre = true
				if m.DeliveredCount != 0 {
					t.Fatalf("expected historical message DeliveredCount=0 with deliver_unread=false, got %d", m.DeliveredCount)
				}
			}
		}
		if !foundPre {
			t.Fatalf("expected historical message %s in inbox", preMsg.ID)
		}

		// Subsequent live message MUST still arrive in real time!
		liveTxt := postMCP(nil, "agent_message", map[string]any{
			"action":        "send",
			"from_agent_id": "owner",
			"to_agent_id":   agentID,
			"body":          "Fresh live push after deliver_unread=false bind",
		})
		var liveMsg coord.MessageRecord
		if err := json.Unmarshal([]byte(liveTxt), &liveMsg); err != nil || liveMsg.DeliveryMode != "live_push" {
			t.Fatalf("expected live_push after bind, got: %s", liveTxt)
		}
		select {
		case raw := <-dataCh:
			if !strings.Contains(raw, "Fresh live push after deliver_unread=false bind") {
				t.Fatalf("unexpected SSE live frame: %s", raw)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for live message after deliver_unread=false bind")
		}
	})

	// 2. Last-Event-ID header and ?after_id= query param both replay ONLY messages
	//    strictly newer than the cursor across deferred identity binding.
	for _, tc := range []struct {
		name      string
		agentID   string
		useHeader bool
	}{
		{name: "last_event_id_header", agentID: "codex-cursor-hdr", useHeader: true},
		{name: "after_id_query", agentID: "codex-cursor-qry", useHeader: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m1Txt := postMCP(nil, "agent_message", map[string]any{
				"action":        "send",
				"from_agent_id": "owner",
				"to_agent_id":   tc.agentID,
				"body":          "Older message at cursor M1",
			})
			var m1 coord.MessageRecord
			if err := json.Unmarshal([]byte(m1Txt), &m1); err != nil {
				t.Fatalf("decode m1: %v", err)
			}
			time.Sleep(2 * time.Millisecond)
			m2Txt := postMCP(nil, "agent_message", map[string]any{
				"action":        "send",
				"from_agent_id": "owner",
				"to_agent_id":   tc.agentID,
				"body":          "Newer message strictly after cursor M2",
			})
			var m2 coord.MessageRecord
			if err := json.Unmarshal([]byte(m2Txt), &m2); err != nil {
				t.Fatalf("decode m2: %v", err)
			}
			if m2.ID <= m1.ID {
				t.Fatalf("expected m2.ID (%s) > m1.ID (%s)", m2.ID, m1.ID)
			}

			mcpSess := initSession()
			sseCtx, cancelSSE := context.WithTimeout(context.Background(), 10*time.Second)
			url := ts.URL + "/mcp"
			hdrs := map[string]string{"Mcp-Session-Id": mcpSess}
			if tc.useHeader {
				hdrs["Last-Event-ID"] = m1.ID
			} else {
				url += "?after_id=" + m1.ID
			}
			sseResp, dataCh, doneCh := openSSE(sseCtx, url, hdrs)
			defer func() {
				cancelSSE()
				_ = sseResp.Body.Close()
				<-doneCh
			}()

			// Deferred bind -> replays ONLY M2, skips M1.
			postMCP(map[string]string{"Mcp-Session-Id": mcpSess}, "agent_activity", map[string]any{
				"heartbeat": true,
				"agent_id":  tc.agentID,
			})

			select {
			case raw := <-dataCh:
				if !strings.Contains(raw, m2.ID) || strings.Contains(raw, m1.ID) {
					t.Fatalf("expected ONLY m2 (%s) replayed, got: %s", m2.ID, raw)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for m2 replay after cursor")
			}

			select {
			case extra := <-dataCh:
				t.Fatalf("unexpected extra SSE frame (m1 must not replay): %s", extra)
			case <-time.After(150 * time.Millisecond):
			}

			// Verify M1 remains undelivered (DeliveredCount==0) while M2 is marked delivered (DeliveredCount==1).
			inboxTxt := postMCP(nil, "agent_message", map[string]any{
				"action":   "inbox",
				"agent_id": tc.agentID,
			})
			var inbox struct {
				Messages []coord.MessageRecord `json:"messages"`
			}
			if err := json.Unmarshal([]byte(inboxTxt), &inbox); err != nil {
				t.Fatalf("decode inbox: %v", err)
			}
			var gotM1, gotM2 *coord.MessageRecord
			for i := range inbox.Messages {
				switch inbox.Messages[i].ID {
				case m1.ID:
					m := inbox.Messages[i]
					gotM1 = &m
				case m2.ID:
					m := inbox.Messages[i]
					gotM2 = &m
				}
			}
			if gotM1 == nil || gotM1.DeliveredCount != 0 {
				t.Fatalf("expected skipped M1 DeliveredCount=0, got %+v", gotM1)
			}
			// Passive mcp-sse notifications/message replay must NOT stamp
			// DeliveredCount so the unread message still piggybacks onto the
			// agent's next MCP tool call.
			if gotM2 == nil || gotM2.DeliveredCount != 0 {
				t.Fatalf("expected mcp-sse replayed M2 DeliveredCount=0 (preserves piggyback), got %+v", gotM2)
			}
		})
	}
}

func TestMCPAgentActivityCompactSubagentChildrenDefault(t *testing.T) {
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

	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	ctx := context.Background()
	const parentSess = "11111111-aaaa-4bbb-8ccc-000000000000"
	histLinks := make([]coord.SubagentLink, 0, 64)
	for i := 0; i < 64; i++ {
		if i%2 == 0 {
			// Session-only hook format (empty AgentID, long role description matching real sessions).
			histLinks = append(histLinks, coord.SubagentLink{
				SessionID: fmt.Sprintf("22222222-bbbb-4ccc-8ddd-%012d", i),
				Role:      fmt.Sprintf("Completed Historical Wave Subagent Worker Role Number %02d — benchmark verification", i),
			})
		} else {
			histLinks = append(histLinks, coord.SubagentLink{
				SessionID: fmt.Sprintf("22222222-bbbb-4ccc-8ddd-%012d", i),
				AgentID:   fmt.Sprintf("agy-historical-subagent-worker-%02d", i),
				Role:      fmt.Sprintf("Completed Historical Wave Subagent Auditor Role Number %02d — contract check", i),
			})
		}
	}
	if _, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:          "agy-coordinator-parent",
		SessionID:        parentSess,
		Client:           "antigravity",
		Repo:             "snissn/treedb-repo-mcp",
		Status:           "idle",
		SubagentChildren: histLinks,
	}); err != nil {
		t.Fatalf("TouchPresence parent: %v", err)
	}
	if _, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:         "agy-active-child-65",
		SessionID:       "33333333-cccc-4ddd-8eee-000000000065",
		ParentSessionID: parentSess,
		Client:          "antigravity",
		Repo:            "snissn/treedb-repo-mcp",
		Status:          "working",
	}); err != nil {
		t.Fatalf("TouchPresence active child: %v", err)
	}

	srv := mcpserver.NewMemoryOnlyWithCoord(st, memory.NewService(st), coordSvc)

	callActivity := func(args map[string]any) (string, bool) {
		t.Helper()
		return callMCPToolRaw(t, srv, "agent_activity", args)
	}
	parseParent := func(raw string) coord.AgentSummary {
		t.Helper()
		var out struct {
			ActiveAgents []coord.AgentSummary `json:"active_agents"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal agent_activity: %v", err)
		}
		for _, a := range out.ActiveAgents {
			if a.AgentID == "agy-coordinator-parent" {
				return a
			}
		}
		t.Fatalf("parent agent missing from agent_activity: %s", raw)
		return coord.AgentSummary{}
	}

	// 1. Default agent_activity: compact (< 4 KB), exact counts 65/1/64, is_active=true, <=1 subagent_children.
	defTxt, isErr := callActivity(map[string]any{})
	if isErr {
		t.Fatalf("default agent_activity error: %s", defTxt)
	}
	if len(defTxt) >= 4096 {
		t.Fatalf("expected default agent_activity < 4096 B, got %d B", len(defTxt))
	}
	pDef := parseParent(defTxt)
	if pDef.SubagentCount != 65 || pDef.ActiveSubagentCount != 1 || pDef.HistoricalSubagentCount != 64 || !pDef.IsActive {
		t.Fatalf("default agent_activity unexpected parent: %+v", pDef)
	}
	if len(pDef.SubagentChildren) > 1 {
		t.Fatalf("default agent_activity expected <=1 subagent_children, got %d", len(pDef.SubagentChildren))
	}

	// 2. include_subagent_children="none" and boolean false omit subagent_children while keeping exact counts.
	for _, val := range []any{"none", false} {
		noneTxt, isErr := callActivity(map[string]any{"include_subagent_children": val})
		if isErr {
			t.Fatalf("include_subagent_children=%v error: %s", val, noneTxt)
		}
		if strings.Contains(noneTxt, `"subagent_children"`) {
			t.Fatalf("include_subagent_children=%v should omit subagent_children key: %s", val, noneTxt)
		}
		pNone := parseParent(noneTxt)
		if pNone.SubagentCount != 65 || pNone.ActiveSubagentCount != 1 || pNone.HistoricalSubagentCount != 64 || !pNone.IsActive {
			t.Fatalf("include_subagent_children=%v unexpected parent: %+v", val, pNone)
		}
	}

	// 3. include_subagent_children="all" and boolean true return all 64 stored links (> 8 KB).
	for _, val := range []any{"all", true} {
		allTxt, isErr := callActivity(map[string]any{"include_subagent_children": val})
		if isErr {
			t.Fatalf("include_subagent_children=%v error: %s", val, allTxt)
		}
		if len(allTxt) <= 8192 {
			t.Fatalf("include_subagent_children=%v expected > 8192 B with all 64 links, got %d B", val, len(allTxt))
		}
		pAll := parseParent(allTxt)
		if len(pAll.SubagentChildren) != 64 || pAll.SubagentCount != 65 || pAll.ActiveSubagentCount != 1 || pAll.HistoricalSubagentCount != 64 {
			t.Fatalf("include_subagent_children=%v unexpected parent: len=%d counts=%d/%d/%d",
				val, len(pAll.SubagentChildren), pAll.SubagentCount, pAll.ActiveSubagentCount, pAll.HistoricalSubagentCount)
		}
	}

	// 4. Invalid string value returns clean MCP tool error.
	if errTxt, isErr := callActivity(map[string]any{"include_subagent_children": "invalid"}); !isErr {
		t.Fatalf("expected error for invalid include_subagent_children, got: %s", errTxt)
	}
}

func TestWatcherOfflineNudge(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "snissn/demo",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "snissn/demo",
				Path:    repoDir,
				DataDir: filepath.Join(tmp, "data", "demo"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	coordSvc := md.ControlStore().Coord()
	if coordSvc == nil {
		t.Fatal("expected non-nil ControlStore.Coord()")
	}

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	type contentBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	postMCP := func(headers map[string]string, name string, args map[string]any) []contentBlock {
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
				Content []contentBlock `json:"content"`
				IsError bool           `json:"isError"`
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
	findWatcherNudge := func(blocks []contentBlock) string {
		for _, blk := range blocks {
			if strings.Contains(blk.Text, "[WATCHER OFFLINE:") {
				return blk.Text
			}
		}
		return ""
	}

	const canonSess = "cccccccc-1111-2222-3333-444444444444"

	// 1. register_turn(status="working") without watcher emits nudge including --session-id.
	workBlocks := postMCP(nil, "register_turn", map[string]any{
		"agent_id":   "agent-nudge",
		"session_id": canonSess,
		"status":     "working",
		"summary":    "Starting work without watcher",
	})
	wantNudge := fmt.Sprintf("[WATCHER OFFLINE: arm watch_messages.py --agent-id agent-nudge --session-id %s --once --no-replay with IsDaemon=true]", canonSess)
	if got := findWatcherNudge(workBlocks); got != wantNudge {
		t.Fatalf("register_turn(working) nudge = %q, want %q (blocks=%+v)", got, wantNudge, workBlocks)
	}

	// 2. register_turn(status="working") with mcp_-prefixed session_id omits --session-id.
	mcpSessBlocks := postMCP(nil, "register_turn", map[string]any{
		"agent_id":   "agent-mcp-sess",
		"session_id": "mcp_ephemeral123",
		"status":     "working",
		"summary":    "Working with mcp session",
	})
	wantNoSessNudge := "[WATCHER OFFLINE: arm watch_messages.py --agent-id agent-mcp-sess --once --no-replay with IsDaemon=true]"
	if got := findWatcherNudge(mcpSessBlocks); got != wantNoSessNudge {
		t.Fatalf("register_turn(mcp_ session) nudge = %q, want %q", got, wantNoSessNudge)
	}

	// 3. register_turn(status="done") and status="idle" do NOT emit nudge.
	for _, stVal := range []string{"done", "idle"} {
		blocks := postMCP(nil, "register_turn", map[string]any{
			"agent_id":   "agent-nudge",
			"session_id": canonSess,
			"status":     stVal,
			"summary":    "Finished work",
		})
		if got := findWatcherNudge(blocks); got != "" {
			t.Fatalf("register_turn(status=%q) unexpectedly emitted watcher nudge: %q", stVal, got)
		}
	}

	// 4. Passive mcp-sse connection alone STILL emits [WATCHER OFFLINE:] nudge.
	_, unsubPassive, err := coordSvc.SubscribeSessionMessages("mcp-passive-1", "agent-nudge", "mcp-sse", canonSess, "macbook", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages(mcp-sse): %v", err)
	}
	defer unsubPassive()
	passiveBlocks := postMCP(nil, "register_turn", map[string]any{
		"agent_id":   "agent-nudge",
		"session_id": canonSess,
		"status":     "working",
		"summary":    "Only passive mcp-sse connected",
	})
	if got := findWatcherNudge(passiveBlocks); got != wantNudge {
		t.Fatalf("expected watcher nudge with passive mcp-sse only, got %q", got)
	}

	// 5. compute_lease(action="acquire", queued=true) without watcher emits nudge.
	postMCP(nil, "compute_host", map[string]any{
		"action":       "register",
		"host_id":      "host-busy",
		"cores":        8,
		"mem_total_gb": 32,
		"max_slots":    1,
	})
	postMCP(nil, "compute_lease", map[string]any{
		"action":   "acquire",
		"host_id":  "host-busy",
		"agent_id": "agent-holder",
		"workload": "go-build",
	})
	queuedBlocks := postMCP(nil, "compute_lease", map[string]any{
		"action":       "acquire",
		"host_id":      "host-busy",
		"agent_id":     "agent-nudge",
		"session_id":   canonSess,
		"workload":     "go-build",
		"wait_if_busy": true,
	})
	var queuedRes coord.ComputeLeaseResult
	if err := json.Unmarshal([]byte(queuedBlocks[0].Text), &queuedRes); err != nil {
		t.Fatalf("decode compute_lease queued result: %v", err)
	}
	if !queuedRes.Queued {
		t.Fatalf("expected queued=true on busy host, got %+v", queuedRes)
	}
	if !strings.HasPrefix(queuedRes.WatchAfterID, "msg_") {
		t.Fatalf("expected queued compute_lease to return monotonic watch_after_id cursor, got %q", queuedRes.WatchAfterID)
	}
	wantQueuedNudge := fmt.Sprintf("[WATCHER OFFLINE: arm watch_messages.py --agent-id agent-nudge --session-id %s --once --no-replay --after-id %s with IsDaemon=true]", canonSess, queuedRes.WatchAfterID)
	if got := findWatcherNudge(queuedBlocks); got != wantQueuedNudge {
		t.Fatalf("compute_lease(queued=true) nudge = %q, want %q (blocks=%+v)", got, wantQueuedNudge, queuedBlocks)
	}

	// 6. Connecting an active transport=watch subscriber suppresses nudge on both register_turn and queued compute_lease.
	_, unsubWatch, err := coordSvc.SubscribeMessages("agent-nudge", "watch", canonSess, "macbook", "")
	if err != nil {
		t.Fatalf("SubscribeMessages(watch): %v", err)
	}
	defer unsubWatch()

	watchedTurnBlocks := postMCP(nil, "register_turn", map[string]any{
		"agent_id":   "agent-nudge",
		"session_id": canonSess,
		"status":     "working",
		"summary":    "Watcher is now connected",
	})
	if got := findWatcherNudge(watchedTurnBlocks); got != "" {
		t.Fatalf("register_turn(working) with active watch subscriber unexpectedly emitted nudge: %q", got)
	}

	watchedQueueBlocks := postMCP(nil, "compute_lease", map[string]any{
		"action":       "acquire",
		"host_id":      "host-busy",
		"agent_id":     "agent-nudge",
		"session_id":   canonSess,
		"workload":     "go-build",
		"wait_if_busy": true,
	})
	if got := findWatcherNudge(watchedQueueBlocks); got != "" {
		t.Fatalf("compute_lease(queued=true) with active watch subscriber unexpectedly emitted nudge: %q", got)
	}
}

func TestPiHarnessClassificationAndWatcherOfflineNudge(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "snissn/demo",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "snissn/demo",
				Path:    repoDir,
				DataDir: filepath.Join(tmp, "data", "demo"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	type contentBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	initClient := func(baseURL, clientName, userAgent string) string {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"clientInfo": map[string]any{
					"name":    clientName,
					"version": "1.9.0",
				},
			},
		}
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp initialize(%s): %v", clientName, err)
		}
		_ = resp.Body.Close()
		sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id"))
		if resp.StatusCode != http.StatusOK || sid == "" {
			t.Fatalf("initialize(%s) failed: status=%d sid=%q", clientName, resp.StatusCode, sid)
		}
		return sid
	}
	postMCP := func(baseURL string, headers map[string]string, name string, args map[string]any) []contentBlock {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		}
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", bytes.NewReader(b))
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
				Content []contentBlock `json:"content"`
				IsError bool           `json:"isError"`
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
	findWatcherNudge := func(blocks []contentBlock) string {
		for _, blk := range blocks {
			if strings.Contains(blk.Text, "[WATCHER OFFLINE:") {
				return blk.Text
			}
		}
		return ""
	}
	assertLatestEventHarness := func(agentID, wantHarness string) {
		t.Helper()
		evs, err := md.ControlStore().ListEvents(telemetry.EventFilter{
			AgentID: agentID,
			Limit:   10,
		})
		if err != nil {
			t.Fatalf("ListEvents(agent=%s): %v", agentID, err)
		}
		if len(evs) == 0 {
			t.Fatalf("expected telemetry event for agent %s", agentID)
		}
		if evs[0].Harness != wantHarness {
			t.Fatalf("agent %s telemetry harness = %q, want %q (client=%q ua=%q)", agentID, evs[0].Harness, wantHarness, evs[0].ClientName, evs[0].UserAgent)
		}
	}

	const piSess = "dddddddd-1111-2222-3333-444444444444"

	// 1. Pi 1.9.0 native initialize (clientInfo.name="pi", User-Agent="undici") classifies as "pi" (NOT "node")
	//    and receives the Pi-specific [WATCHER OFFLINE] nudge without IsDaemon=true on register_turn (ControlStore path).
	piMCPSess := initClient(ts.URL, "pi", "undici")
	piTurnBlocks := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": piMCPSess,
		"User-Agent":     "undici",
	}, "register_turn", map[string]any{
		"agent_id":   "custom-agent",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Working from Pi native MCP client",
	})
	wantPiNudge := fmt.Sprintf("[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id custom-agent --session-id %s --once --no-replay]", piSess)
	if got := findWatcherNudge(piTurnBlocks); got != wantPiNudge {
		t.Fatalf("Pi register_turn nudge = %q, want %q", got, wantPiNudge)
	}
	if strings.Contains(findWatcherNudge(piTurnBlocks), "IsDaemon=true") {
		t.Fatalf("Pi nudge must not mention IsDaemon=true: %q", findWatcherNudge(piTurnBlocks))
	}
	assertLatestEventHarness("custom-agent", "pi")

	// 2. Pi nudge with mcp_-prefixed session_id omits --session-id.
	piMCPEphemeral := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": piMCPSess,
		"User-Agent":     "undici",
	}, "register_turn", map[string]any{
		"agent_id":   "custom-agent-mcp",
		"session_id": "mcp_ephemeral999",
		"status":     "working",
		"summary":    "Working with mcp_ session",
	})
	wantPiNoSess := "[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id custom-agent-mcp --once --no-replay]"
	if got := findWatcherNudge(piMCPEphemeral); got != wantPiNoSess {
		t.Fatalf("Pi register_turn(mcp_ session) nudge = %q, want %q", got, wantPiNoSess)
	}

	// 3. Queued compute_lease from the same Pi session receives Pi-specific nudge with --after-id and no IsDaemon=true.
	postMCP(ts.URL, nil, "compute_host", map[string]any{
		"action":       "register",
		"host_id":      "host-pi-busy",
		"cores":        8,
		"mem_total_gb": 32,
		"max_slots":    1,
	})
	postMCP(ts.URL, nil, "compute_lease", map[string]any{
		"action":   "acquire",
		"host_id":  "host-pi-busy",
		"agent_id": "agent-holder",
		"workload": "go-build",
	})
	piQueuedBlocks := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": piMCPSess,
		"User-Agent":     "undici",
	}, "compute_lease", map[string]any{
		"action":       "acquire",
		"host_id":      "host-pi-busy",
		"agent_id":     "custom-agent",
		"session_id":   piSess,
		"workload":     "go-build",
		"wait_if_busy": true,
	})
	var queuedRes coord.ComputeLeaseResult
	if err := json.Unmarshal([]byte(piQueuedBlocks[0].Text), &queuedRes); err != nil {
		t.Fatalf("decode Pi compute_lease queued result: %v", err)
	}
	if !queuedRes.Queued || !strings.HasPrefix(queuedRes.WatchAfterID, "msg_") {
		t.Fatalf("expected queued=true with watch_after_id, got %+v", queuedRes)
	}
	wantPiQueuedNudge := fmt.Sprintf("[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id custom-agent --session-id %s --once --no-replay --after-id %s]", piSess, queuedRes.WatchAfterID)
	if got := findWatcherNudge(piQueuedBlocks); got != wantPiQueuedNudge {
		t.Fatalf("Pi compute_lease(queued=true) nudge = %q, want %q", got, wantPiQueuedNudge)
	}

	// 4. Stateless Pi signals (X-Client-Name=pi, User-Agent containing pi-coding-agent / pi-treedb, agent_id pi-*, X-Harness=pi)
	//    all resolve to "pi" over generic undici/node User-Agents.
	piCases := []struct {
		name    string
		headers map[string]string
		agentID string
	}{
		{
			name:    "x-client-name-pi-over-undici",
			headers: map[string]string{"X-Client-Name": "pi", "User-Agent": "undici"},
			agentID: "stateless-pi-client",
		},
		{
			name:    "generic-x-harness-node-refined-by-x-client-name-pi",
			headers: map[string]string{"X-Harness": "node", "X-Client-Name": "pi", "User-Agent": "undici"},
			agentID: "stateless-pi-over-generic-harness",
		},
		{
			name:    "ua-pi-coding-agent-over-undici",
			headers: map[string]string{"User-Agent": "pi-coding-agent/1.9.0 undici"},
			agentID: "stateless-pi-ua",
		},
		{
			name:    "ua-pi-treedb-over-node",
			headers: map[string]string{"User-Agent": "pi-treedb/0.3.0 node/22"},
			agentID: "stateless-pi-ext",
		},
		{
			name:    "agent-id-pi-prefix-over-undici",
			headers: map[string]string{"User-Agent": "undici"},
			agentID: "pi-worker-stateless",
		},
		{
			name:    "explicit-x-harness-pi-overrides-antigravity-session",
			headers: map[string]string{"Mcp-Session-Id": initClient(ts.URL, "antigravity", "Go-http-client/1.1"), "X-Harness": "pi"},
			agentID: "override-to-pi",
		},
	}
	for _, tc := range piCases {
		t.Run(tc.name, func(t *testing.T) {
			blocks := postMCP(ts.URL, tc.headers, "register_turn", map[string]any{
				"agent_id":   tc.agentID,
				"session_id": piSess,
				"status":     "working",
				"summary":    "Testing Pi signal " + tc.name,
			})
			want := fmt.Sprintf("[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id %s --session-id %s --once --no-replay]", tc.agentID, piSess)
			if got := findWatcherNudge(blocks); got != want {
				t.Fatalf("%s: nudge = %q, want %q", tc.name, got, want)
			}
			assertLatestEventHarness(tc.agentID, "pi")
		})
	}

	// 5. Non-Pi clients (including "api-client" over undici and "antigravity") MUST keep the exact default nudge with IsDaemon=true
	//    and MUST NOT be misclassified as "pi".
	apiMCPSess := initClient(ts.URL, "api-client", "undici")
	apiBlocks := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": apiMCPSess,
		"User-Agent":     "undici",
	}, "register_turn", map[string]any{
		"agent_id":   "custom-api-client",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Non-Pi client containing substring pi",
	})
	wantAPINudge := fmt.Sprintf("[WATCHER OFFLINE: arm watch_messages.py --agent-id custom-api-client --session-id %s --once --no-replay with IsDaemon=true]", piSess)
	if got := findWatcherNudge(apiBlocks); got != wantAPINudge {
		t.Fatalf("api-client nudge = %q, want %q", got, wantAPINudge)
	}
	assertLatestEventHarness("custom-api-client", "node")

	// Bound generic session ("node" from clientInfo.name="api-client" + User-Agent="undici")
	// followed by a Pi-prefixed agent_id MUST refine to "pi" consistently in BOTH
	// the watcher offline nudge AND recorded telemetry!
	genericPiMCPSess := initClient(ts.URL, "api-client", "undici")
	genericBoundPiBlocks := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": genericPiMCPSess,
		"User-Agent":     "undici",
	}, "register_turn", map[string]any{
		"agent_id":   "pi-worker-bound",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Bound generic node session refined by pi- agent_id",
	})
	wantBoundPiNudge := fmt.Sprintf("[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id pi-worker-bound --session-id %s --once --no-replay]", piSess)
	if got := findWatcherNudge(genericBoundPiBlocks); got != wantBoundPiNudge {
		t.Fatalf("generic-bound pi- agent nudge = %q, want %q", got, wantBoundPiNudge)
	}
	assertLatestEventHarness("pi-worker-bound", "pi")

	agyMCPSess := initClient(ts.URL, "antigravity", "Go-http-client/1.1")
	agyBlocks := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": agyMCPSess,
	}, "register_turn", map[string]any{
		"agent_id":   "agy-worker-default",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Antigravity client preserves default nudge",
	})
	wantAgyNudge := fmt.Sprintf("[WATCHER OFFLINE: arm watch_messages.py --agent-id agy-worker-default --session-id %s --once --no-replay with IsDaemon=true]", piSess)
	if got := findWatcherNudge(agyBlocks); got != wantAgyNudge {
		t.Fatalf("antigravity nudge = %q, want %q", got, wantAgyNudge)
	}
	assertLatestEventHarness("agy-worker-default", "antigravity")

	// Explicit X-Harness=antigravity overrides bound Pi session harness.
	overrideAgyBlocks := postMCP(ts.URL, map[string]string{
		"Mcp-Session-Id": piMCPSess,
		"X-Harness":      "antigravity",
	}, "register_turn", map[string]any{
		"agent_id":   "override-to-agy",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Explicit X-Harness precedence check",
	})
	wantOverrideAgy := fmt.Sprintf("[WATCHER OFFLINE: arm watch_messages.py --agent-id override-to-agy --session-id %s --once --no-replay with IsDaemon=true]", piSess)
	if got := findWatcherNudge(overrideAgyBlocks); got != wantOverrideAgy {
		t.Fatalf("X-Harness override nudge = %q, want %q", got, wantOverrideAgy)
	}

	// 6. activeCoord fallback path (dynCtrl == nil, NewMemoryOnlyWithCoord) also applies Pi-specific vs default nudges.
	memStore, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem-fallback-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open fallback: %v", err)
	}
	defer memStore.Close()
	memCoord, err := coord.OpenOnManager(memStore.Manager(), memStore.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager fallback: %v", err)
	}
	defer memCoord.Close()
	fallbackSrv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), memCoord)
	fallbackTS := httptest.NewServer(fallbackSrv)
	defer fallbackTS.Close()

	fbPiSess := initClient(fallbackTS.URL, "pi", "undici")
	fbPiBlocks := postMCP(fallbackTS.URL, map[string]string{
		"Mcp-Session-Id": fbPiSess,
		"User-Agent":     "undici",
	}, "register_turn", map[string]any{
		"agent_id":   "fallback-pi-agent",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Testing activeCoord fallback path for Pi",
	})
	wantFBPi := fmt.Sprintf("[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id fallback-pi-agent --session-id %s --once --no-replay]", piSess)
	if got := findWatcherNudge(fbPiBlocks); got != wantFBPi {
		t.Fatalf("fallback Pi register_turn nudge = %q, want %q", got, wantFBPi)
	}

	fbDefaultBlocks := postMCP(fallbackTS.URL, nil, "register_turn", map[string]any{
		"agent_id":   "fallback-default-agent",
		"session_id": piSess,
		"status":     "working",
		"summary":    "Testing activeCoord fallback path for default client",
	})
	wantFBDefault := fmt.Sprintf("[WATCHER OFFLINE: arm watch_messages.py --agent-id fallback-default-agent --session-id %s --once --no-replay with IsDaemon=true]", piSess)
	if got := findWatcherNudge(fbDefaultBlocks); got != wantFBDefault {
		t.Fatalf("fallback default register_turn nudge = %q, want %q", got, wantFBDefault)
	}
}

func TestHandleMCPStream_DeferredRebindResumesBeyond32BufferedWithoutOvertake(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-mcp-rebind55"
	const canonSess = "sess-mcp-rebind55"
	const mcpSess = "mcp_deferred_rebind55"

	seed, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// Open deferred-bind GET /mcp SSE stream BEFORE binding agent identity.
	sseCtx, cancelSSE := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?repo="+repo+"&after_id="+seed.ID, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", mcpSess)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	sc := bufio.NewScanner(sseResp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	// Wait for ": connected" comment frame so subscription is registered before bind.
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), ": connected ") {
			break
		}
	}

	var want []string
	for i := 0; i < 55; i++ {
		m, sErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo,
			Subject: fmt.Sprintf("msg-%02d", i), Body: "backlog",
		})
		if sErr != nil {
			t.Fatalf("SendMessage %d: %v", i, sErr)
		}
		want = append(want, m.ID)
	}

	// Bind session via POST /mcp -> triggers RebindSessionPushVersioned (buffers 32 of 55 + sets backlogPending).
	bindPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_activity",
			"arguments": map[string]any{
				"agent_id":   agentID,
				"session_id": canonSess,
				"heartbeat":  true,
				"repo":       repo,
				"status":     "working",
				"summary":    "Bind deferred stream",
			},
		},
	})
	bindReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(bindPayload))
	bindReq.Header.Set("Content-Type", "application/json")
	bindReq.Header.Set("Mcp-Session-Id", mcpSess)
	bindReq.Header.Set("X-Agent-Id", agentID)
	bindResp, err := http.DefaultClient.Do(bindReq)
	if err != nil {
		t.Fatalf("POST /mcp bind: %v", err)
	}
	_ = bindResp.Body.Close()

	// Send 56th live message right after rebind; it must NOT overtake #33..#55.
	live56, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "msg-55", Body: "live",
	})
	if err != nil {
		t.Fatalf("SendMessage live56: %v", err)
	}
	want = append(want, live56.ID)

	gotCh := make(chan string, len(want)+8)
	go func() {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	var got []string
	deadline := time.After(6 * time.Second)
	for len(got) < len(want) {
		select {
		case id, ok := <-gotCh:
			if !ok {
				t.Fatalf("SSE stream closed early after %d/%d messages", len(got), len(want))
			}
			got = append(got, id)
		case <-deadline:
			t.Fatalf("timed out after %d/%d messages", len(got), len(want))
		}
	}
	cancelSSE()
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("message[%d]: got %s want %s", i, got[i], want[i])
		}
	}
}

func TestHandleMCPStream_RebindResetsWatermarkForNewIdentity(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const mcpSess = "mcp_rebind_wm_reset"

	// Older unread message for identity B.
	msgB, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: "agent-wm-b", Repo: repo, Subject: "for-b", Body: "older",
	})
	if err != nil {
		t.Fatalf("SendMessage msgB: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	// Newer message for identity A.
	msgA, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: "agent-wm-a", Repo: repo, Subject: "for-a", Body: "newer",
	})
	if err != nil {
		t.Fatalf("SendMessage msgA: %v", err)
	}

	postBind := func(agentID, sessID string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "agent_activity",
				"arguments": map[string]any{
					"agent_id":   agentID,
					"session_id": sessID,
					"heartbeat":  true,
					"repo":       repo,
					"status":     "working",
					"summary":    "Bind " + agentID,
				},
			},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", mcpSess)
		req.Header.Set("X-Agent-Id", agentID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST bind %s: %v", agentID, err)
		}
		_ = resp.Body.Close()
	}

	postBind("agent-wm-a", "sess-wm-a")
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?repo="+repo, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", mcpSess)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	gotCh := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	// First receive msgA (setting lastWrittenID = msgA.ID > msgB.ID).
	select {
	case id := <-gotCh:
		if id != msgA.ID {
			t.Fatalf("expected msgA (%s) first, got %s", msgA.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for msgA")
	}

	// Rebind same stream to identity B -> MUST still deliver older msgB!
	postBind("agent-wm-b", "sess-wm-b")
	select {
	case id := <-gotCh:
		if id != msgB.ID {
			t.Fatalf("expected older msgB (%s) after rebind to B, got %s", msgB.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for older msgB (%s) after rebind from A (%s)", msgB.ID, msgA.ID)
	}
}

func TestHandleMCPStream_NoReplayFloorPreservedOnFullBufferBacklog(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-nr-floor"
	const sessID = "sess-nr-floor"

	oldMsg, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "historical", Body: "skip",
	})
	if err != nil {
		t.Fatalf("SendMessage oldMsg: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?agent_id="+agentID+"&session_id="+sessID+"&repo="+repo+"&deliver_unread=false", nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	sc := bufio.NewScanner(sseResp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), ": connected ") {
			break
		}
	}

	// Burst 40 new messages (>32 buffer) to trigger full-buffer backlogPending recovery.
	var wantNew []string
	for i := 0; i < 40; i++ {
		m, sErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: fmt.Sprintf("new-%02d", i), Body: "keep",
		})
		if sErr != nil {
			t.Fatalf("SendMessage new %d: %v", i, sErr)
		}
		wantNew = append(wantNew, m.ID)
	}

	gotCh := make(chan string, 64)
	go func() {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	var got []string
	deadline := time.After(4 * time.Second)
	for len(got) < len(wantNew) {
		select {
		case id, ok := <-gotCh:
			if !ok {
				t.Fatalf("SSE stream closed early after %d/%d messages", len(got), len(wantNew))
			}
			if id == oldMsg.ID {
				t.Fatalf("deliver_unread=false MUST NOT replay historical unread message %s during backlog recovery", oldMsg.ID)
			}
			got = append(got, id)
		case <-deadline:
			t.Fatalf("timed out after %d/%d new messages", len(got), len(wantNew))
		}
	}
	cancelSSE()
	for i := range wantNew {
		if got[i] != wantNew[i] {
			t.Fatalf("new message[%d]: got %s want %s", i, got[i], wantNew[i])
		}
	}
}

func TestHandleMCPStream_NoReplayFloorPreservedWithExplicitOldCursor(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-nr-cursor"
	const sessID = "sess-nr-cursor"

	seed, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	between, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "between", Body: "must-skip",
	})
	if err != nil {
		t.Fatalf("SendMessage between: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	url := ts.URL + "/mcp?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false&after_id=" + seed.ID
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, url, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	sc := bufio.NewScanner(sseResp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), ": connected ") {
			break
		}
	}

	// Burst 40 new messages (>32 buffer) triggering backlogPending recovery with old explicit cursor.
	var wantNew []string
	for i := 0; i < 40; i++ {
		m, sErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: fmt.Sprintf("new-%02d", i), Body: "keep",
		})
		if sErr != nil {
			t.Fatalf("SendMessage new %d: %v", i, sErr)
		}
		wantNew = append(wantNew, m.ID)
	}

	gotCh := make(chan string, 64)
	go func() {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	var got []string
	deadline := time.After(4 * time.Second)
	for len(got) < len(wantNew) {
		select {
		case id, ok := <-gotCh:
			if !ok {
				t.Fatalf("SSE stream closed early after %d/%d messages", len(got), len(wantNew))
			}
			if id == between.ID {
				t.Fatalf("deliver_unread=false with older explicit cursor MUST NOT replay pre-connect message %s", between.ID)
			}
			got = append(got, id)
		case <-deadline:
			t.Fatalf("timed out after %d/%d new messages", len(got), len(wantNew))
		}
	}
	cancelSSE()
	for i := range wantNew {
		if got[i] != wantNew[i] {
			t.Fatalf("new message[%d]: got %s want %s", i, got[i], wantNew[i])
		}
	}
}

func TestHandleMCPStream_IncompleteBacklogRetriesWithoutLiveOvertake(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-inc-mcp-sse"
	const sessID = "sess-inc-mcp-sse"

	msg1, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "first",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	msgCol, err := memStore.Manager().OpenCollection(coord.ColAgentMessages)
	if err != nil {
		t.Fatalf("OpenCollection: %v", err)
	}
	origRaw, err := doccodec.GetJSON(msgCol, []byte(msg1.ID))
	if err != nil || len(origRaw) == 0 {
		t.Fatalf("GetJSON msg1: len=%d err=%v", len(origRaw), err)
	}
	origCopy := append([]byte(nil), origRaw...)
	corruptRaw := []byte(strings.Replace(string(origRaw), `"subject":"m1"`, `"subject":12345`, 1))
	if string(corruptRaw) == string(origRaw) {
		t.Fatalf("failed to corrupt msg1 subject in %s", string(origRaw))
	}
	if _, err := doccodec.UpsertJSON(msgCol, []byte(msg1.ID), corruptRaw); err != nil {
		t.Fatalf("UpsertJSON corrupt msg1: %v", err)
	}

	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?agent_id="+agentID+"&session_id="+sessID+"&repo="+repo, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	gotCh := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	// Send live msg2 while msg1 is unreadable; msg2 MUST NOT overtake msg1.
	time.Sleep(30 * time.Millisecond)
	msg2, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m2", Body: "second",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	select {
	case id := <-gotCh:
		t.Fatalf("live msg (%s) must NOT overtake incomplete backlog msg1 (%s)", id, msg1.ID)
	case <-time.After(100 * time.Millisecond):
	}

	// Restore msg1 -> bounded retry timer recovers [msg1, msg2] strictly in order.
	if _, err := doccodec.UpsertJSON(msgCol, []byte(msg1.ID), origCopy); err != nil {
		t.Fatalf("UpsertJSON restore msg1: %v", err)
	}
	var got []string
	deadline := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case id, ok := <-gotCh:
			if !ok {
				t.Fatalf("SSE stream closed early after %v", got)
			}
			got = append(got, id)
		case <-deadline:
			t.Fatalf("timed out waiting for recovered [msg1, msg2], got %v", got)
		}
	}
	cancelSSE()
	if got[0] != msg1.ID || got[1] != msg2.ID {
		t.Fatalf("expected [%s %s], got %v", msg1.ID, msg2.ID, got)
	}
}

func TestHandleMCPStream_RefiningSessionDeliversOlderSessionPinnedMessage(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-refine-pin"
	const canonSess = "sess-refine-pin-01"
	const mcpSess = "mcp_refine_pin_01"

	// Create an older session-pinned message (by sending a normal message, then pinning ToSessionID/ToSessionLower + updating recipient_id_keys).
	pinned, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "pinned-old", Body: "for-canon-sess",
	})
	if err != nil {
		t.Fatalf("SendMessage pinned: %v", err)
	}
	msgCol, err := memStore.Manager().OpenCollection(coord.ColAgentMessages)
	if err != nil {
		t.Fatalf("OpenCollection: %v", err)
	}
	pinned.ToSessionID = canonSess
	pinned.ToSessionLower = canonSess
	// Also append the session key so recipient_id_keys index finds it under canonSess.
	pinned.RecipientIDKeys = append(pinned.RecipientIDKeys, "s:"+fmt.Sprintf("%x", []byte(canonSess))+":"+pinned.ID)
	pinRaw, err := json.Marshal(pinned)
	if err != nil {
		t.Fatalf("marshal pinned: %v", err)
	}
	if _, err := doccodec.UpsertJSON(msgCol, []byte(pinned.ID), pinRaw); err != nil {
		t.Fatalf("UpsertJSON pinned: %v", err)
	}

	time.Sleep(2 * time.Millisecond)
	// Newer agent-wide message delivered BEFORE session refinement.
	newer, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "agent-wide-new", Body: "newer",
	})
	if err != nil {
		t.Fatalf("SendMessage newer: %v", err)
	}

	postBind := func(sessID string) {
		t.Helper()
		args := map[string]any{
			"agent_id":  agentID,
			"heartbeat": true,
			"repo":      repo,
			"status":    "working",
			"summary":   "Bind " + sessID,
		}
		if sessID != "" {
			args["session_id"] = sessID
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "agent_activity", "arguments": args},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", mcpSess)
		req.Header.Set("X-Agent-Id", agentID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST bind %s: %v", sessID, err)
		}
		_ = resp.Body.Close()
	}

	// Bind with transport-only mcp_ session first, connect SSE, receive newer agent-wide message.
	postBind("")
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?repo="+repo, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", mcpSess)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	gotCh := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	select {
	case id := <-gotCh:
		if id != newer.ID {
			t.Fatalf("expected newer agent-wide msg %s before refine, got %s", newer.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for newer agent-wide msg")
	}

	// Now refine to canonical session -> MUST receive older pinned message without duplicating newer.
	postBind(canonSess)
	select {
	case id := <-gotCh:
		if id != pinned.ID {
			t.Fatalf("expected older session-pinned msg %s after refine (no duplicate of %s), got %s", pinned.ID, newer.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for older session-pinned msg %s after refinement", pinned.ID)
	}
}

func TestHandleMCPStream_DeferredRebindWakesOnQuietAlreadyDeliveredStream(t *testing.T) {
	memStore, err := store.Open(config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer memStore.Close()
	coordSvc, err := coord.OpenOnManager(memStore.Manager(), nil, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	srv := mcpserver.NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-quiet-wake"
	const canonSess = "sess-quiet-wake-01"
	const mcpSess = "mcp_quiet_wake_01"

	// Send an unread message and mark it delivered via piggyback so
	// RebindSessionPushVersioned's UndeliveredOnly read enqueues NOTHING on sub.Ch.
	msg, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "quiet-unread", Body: "wake-me",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	coordSvc.MarkDeliveredForSession(ctx, agentID, canonSess, []string{msg.ID}, "piggyback")

	// Open deferred-bind GET /mcp SSE stream BEFORE binding agent identity.
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?repo="+repo, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", mcpSess)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	sc := bufio.NewScanner(sseResp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), ": connected ") {
			break
		}
	}

	gotCh := make(chan string, 4)
	go func() {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()

	// Bind session via POST /mcp with NO subsequent live publication ->
	// BacklogWakeCh MUST wake serveMCPSSE and drain the unread message.
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "agent_activity",
			"arguments": map[string]any{
				"agent_id":   agentID,
				"session_id": canonSess,
				"heartbeat":  true,
				"repo":       repo,
				"status":     "working",
				"summary":    "Bind quiet stream",
			},
		},
	})
	bindReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(payload))
	bindReq.Header.Set("Content-Type", "application/json")
	bindReq.Header.Set("Mcp-Session-Id", mcpSess)
	bindReq.Header.Set("X-Agent-Id", agentID)
	bindResp, err := http.DefaultClient.Do(bindReq)
	if err != nil {
		t.Fatalf("POST /mcp bind: %v", err)
	}
	_ = bindResp.Body.Close()

	select {
	case id := <-gotCh:
		if id != msg.ID {
			t.Fatalf("expected %s on quiet deferred rebind wake, got %s", msg.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for BacklogWakeCh to wake quiet stream for %s", msg.ID)
	}
}
