package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestDashboardActiveAgentsAndSSEPush(t *testing.T) {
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

	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Verify unified app includes Active Agents & Quick Push UI with zero CSS motion.
	resp, err := http.Get(ts.URL + "/dashboard")
	if err != nil {
		t.Fatalf("GET /dashboard: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard status=%d", resp.StatusCode)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{
		"Quick Push",
		"Inactive / Recent",
		"push_connected",
		"agentsSection",
		"reposSection",
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") {
		t.Fatalf("expected zero CSS motion in unified dashboard assets")
	}

	// 2. Heartbeat a presence-only agent via POST /api/agents/heartbeat.
	hbResp, err := http.Post(ts.URL+"/api/agents/heartbeat", "application/json", strings.NewReader(`{
		"agent_id":"agy-laptop",
		"host":"macbook",
		"client":"antigravity",
		"repo":"snissn/gomap",
		"branch":"main",
		"task_ref":"PR#6053",
		"status":"working",
		"summary":"Implementing active agent push"
	}`))
	if err != nil || hbResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/agents/heartbeat err=%v status=%v", err, hbResp)
	}
	hbResp.Body.Close()

	// 3. Connect a second agent via GET /api/messages/stream SSE.
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/messages/stream?agent_id=codex-185&repo=snissn/gomap&host=host185", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/messages/stream: %v", err)
	}
	defer sseResp.Body.Close()
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	connectedCh := make(chan struct{}, 1)
	msgCh := make(chan coord.MessageRecord, 2)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var eventType string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				eventType = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				if eventType == "connected" {
					select {
					case connectedCh <- struct{}{}:
					default:
					}
				} else if eventType == "message" {
					var m coord.MessageRecord
					if json.Unmarshal([]byte(data), &m) == nil {
						msgCh <- m
					}
				}
			}
		}
	}()

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE connected event")
	}

	// 4. GET /api/agents should list both agents, with codex-185 push_connected=true first.
	agResp, err := http.Get(ts.URL + "/api/agents?repo=snissn/gomap")
	if err != nil {
		t.Fatalf("GET /api/agents: %v", err)
	}
	var agPayload struct {
		Agents  []coord.AgentSummary   `json:"agents"`
		Summary coord.AgentListSummary `json:"summary"`
	}
	if err := json.NewDecoder(agResp.Body).Decode(&agPayload); err != nil {
		t.Fatalf("decode /api/agents: %v", err)
	}
	agResp.Body.Close()
	if len(agPayload.Agents) != 2 || agPayload.Summary.PushConnectedCount != 1 || agPayload.Summary.OnlineCount != 2 {
		t.Fatalf("unexpected /api/agents payload: sum=%+v agents=%+v", agPayload.Summary, agPayload.Agents)
	}
	if agPayload.Agents[0].AgentID != "codex-185" || !agPayload.Agents[0].PushConnected {
		t.Fatalf("expected push-connected agent first, got %+v", agPayload.Agents[0])
	}

	// 5. User pushes a message via POST /api/messages -> delivered instantly over SSE!
	sendResp, err := http.Post(ts.URL+"/api/messages", "application/json", strings.NewReader(`{
		"from_agent_id":"owner",
		"to_agent_id":"codex-185",
		"repo":"snissn/gomap",
		"priority":"urgent",
		"subject":"Website push",
		"body":"Switch focus to PR #6055 now."
	}`))
	if err != nil || sendResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/messages err=%v status=%v", err, sendResp)
	}
	var sent coord.MessageRecord
	_ = json.NewDecoder(sendResp.Body).Decode(&sent)
	sendResp.Body.Close()
	if sent.DeliveryMode != "live_push" || sent.PushedLiveCount != 1 {
		t.Fatalf("expected live_push delivery receipt, got %+v", sent)
	}

	select {
	case pushed := <-msgCh:
		if pushed.ID != sent.ID || pushed.Body != "Switch focus to PR #6055 now." {
			t.Fatalf("unexpected SSE pushed message: %+v", pushed)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE push message")
	}

	// 6. Test HTTP long-poll GET /api/messages/wait waking immediately on POST /api/messages.
	waitDone := make(chan coord.WaitMessagesResult, 1)
	go func() {
		wResp, wErr := http.Get(ts.URL + "/api/messages/wait?agent_id=waiter-1&timeout_sec=5")
		if wErr != nil {
			t.Errorf("GET /api/messages/wait: %v", wErr)
			return
		}
		defer wResp.Body.Close()
		var wr coord.WaitMessagesResult
		_ = json.NewDecoder(wResp.Body).Decode(&wr)
		waitDone <- wr
	}()

	time.Sleep(80 * time.Millisecond)
	pResp, err := http.Post(ts.URL+"/api/messages", "application/json", strings.NewReader(`{
		"from_agent_id":"owner",
		"to_agent_id":"waiter-1",
		"body":"Wake up waiter!"
	}`))
	if err != nil {
		t.Fatalf("POST /api/messages waiter: %v", err)
	}
	pResp.Body.Close()

	select {
	case wr := <-waitDone:
		if !wr.Pushed || len(wr.Messages) != 1 || wr.Messages[0].Body != "Wake up waiter!" {
			t.Fatalf("unexpected long-poll result: %+v", wr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for long-poll push")
	}
}

func TestDashboardStructuredAgentCardsAndPeerSyncBadges(t *testing.T) {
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

	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Verify unified dashboard assets include structured agent tree / non-truncating CSS
	// without introducing CSS motion.
	resp, err := http.Get(ts.URL + "/dashboard")
	if err != nil {
		t.Fatalf("GET /dashboard: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard status=%d", resp.StatusCode)
	}
	assets := readAllEmbeddedAppAssets(t)

	for _, marker := range []string{
		"subagent_children",
		"parent_agent_id",
		"current_work",
		"work_summary",
		"next_steps",
		"has_follow_ups",
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "-webkit-line-clamp") {
		t.Fatalf("expected agent summary cards not to truncate via -webkit-line-clamp")
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") {
		t.Fatalf("expected zero CSS motion in unified dashboard assets")
	}

	// 2. Verify full structured summary survives /api/agents/heartbeat -> /api/agents intact.
	structuredSummary := "Goal: Add IDE rule templates & structured dashboard cards (#259) | Repos: snissn/treedb-repo-mcp | Owned Paths: skills/treedb-agent-memory/, cmd/treedb-repo-mcp/setup_cmd*, internal/dashboard/ | Non-Overlap: Avoids internal/escompat/ and internal/memory/"
	hbBody, _ := json.Marshal(map[string]any{
		"agent_id": "agy-wave5-peer-handshake",
		"repo":     "snissn/treedb-repo-mcp",
		"branch":   "work/w5-peer-handshake-dashboard",
		"task_ref": "#259",
		"status":   "working",
		"summary":  structuredSummary,
	})
	hbResp, err := http.Post(ts.URL+"/api/agents/heartbeat", "application/json", bytes.NewReader(hbBody))
	if err != nil || hbResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/agents/heartbeat err=%v status=%v", err, hbResp)
	}
	hbResp.Body.Close()

	agResp, err := http.Get(ts.URL + "/api/agents?repo=snissn/treedb-repo-mcp")
	if err != nil {
		t.Fatalf("GET /api/agents: %v", err)
	}
	var agPayload struct {
		Agents []coord.AgentSummary `json:"agents"`
	}
	if err := json.NewDecoder(agResp.Body).Decode(&agPayload); err != nil {
		t.Fatalf("decode /api/agents: %v", err)
	}
	agResp.Body.Close()
	if len(agPayload.Agents) != 1 || agPayload.Agents[0].Summary != structuredSummary {
		t.Fatalf("expected intact structured summary in /api/agents, got %+v", agPayload.Agents)
	}
}

func TestDashboardAgentLanesAndFollowUps(t *testing.T) {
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

	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Verify unified dashboard assets include lane/current_work/work_summary/next_steps rendering and zero motion.
	resp, err := http.Get(ts.URL + "/dashboard")
	if err != nil {
		t.Fatalf("GET /dashboard: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard status=%d", resp.StatusCode)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{
		"lane",
		"current_work",
		"work_summary",
		"next_steps",
		"has_follow_ups",
		"Inactive / Recent",
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") || strings.Contains(assets, "-webkit-line-clamp") {
		t.Fatalf("expected zero CSS motion and zero -webkit-line-clamp in unified dashboard assets")
	}

	// 2. Record working + done turns and verify /api/dashboard exposes lane, current_work, work_summary, next_steps, has_follow_ups, activity_state.
	ctx := context.Background()
	if _, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
		AgentID:     "agy-working-1",
		SessionID:   "sess-working-0001",
		Repo:        "snissn/gomap",
		Status:      "working",
		Lane:        "gomap: adaptive bg compaction",
		CurrentWork: "Running race tests on host111",
	}); err != nil {
		t.Fatalf("RecordTurn(working): %v", err)
	}
	if _, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
		AgentID:     "agy-done-1",
		SessionID:   "sess-done-0001",
		Repo:        "snissn/treedb-repo-mcp",
		Status:      "working",
		Lane:        "treedb-repo-mcp: dashboard lanes",
		CurrentWork: "Editing app/shell.js",
	}); err != nil {
		t.Fatalf("RecordTurn(done-start): %v", err)
	}
	if _, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
		AgentID:     "agy-done-1",
		SessionID:   "sess-done-0001",
		Repo:        "snissn/treedb-repo-mcp",
		Status:      "done",
		WorkSummary: "Shipped lane cards and quick filters",
		NextSteps:   []string{"Deploy to host185", "Ping active agents"},
	}); err != nil {
		t.Fatalf("RecordTurn(done-end): %v", err)
	}

	dashResp, err := http.Get(ts.URL + "/api/dashboard")
	if err != nil {
		t.Fatalf("GET /api/dashboard: %v", err)
	}
	defer dashResp.Body.Close()
	var payload struct {
		ActiveAgents []coord.AgentSummary `json:"active_agents"`
	}
	if err := json.NewDecoder(dashResp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode /api/dashboard: %v", err)
	}
	byID := map[string]coord.AgentSummary{}
	for _, a := range payload.ActiveAgents {
		byID[a.AgentID] = a
	}
	w, ok := byID["agy-working-1"]
	if !ok || w.Lane != "gomap: adaptive bg compaction" || w.CurrentWork != "Running race tests on host111" || w.ActivityState != "working" || w.HasFollowUps {
		t.Fatalf("unexpected working agent in /api/dashboard: %+v", w)
	}
	d, ok := byID["agy-done-1"]
	if !ok || d.Lane != "treedb-repo-mcp: dashboard lanes" || d.CurrentWork != "" || d.WorkSummary != "Shipped lane cards and quick filters" || !d.HasFollowUps || len(d.NextSteps) != 2 || d.ActivityState != "done" {
		t.Fatalf("unexpected done agent in /api/dashboard: %+v", d)
	}
}

func TestMessageStreamSessionIDOnlyAndAliasDelivery(t *testing.T) {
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

	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Omitting both agent_id and session_id returns 400.
	badResp, err := http.Get(ts.URL + "/api/messages/stream")
	if err != nil {
		t.Fatalf("GET /api/messages/stream (no identity): %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 without agent_id or session_id, got %d", badResp.StatusCode)
	}

	// 2. Connect with session_id only (omitting agent_id) and transport=watch.
	const sessID = "bbbbbbbb-1111-2222-3333-444444444444"
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/messages/stream?session_id="+sessID+"&transport=watch", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/messages/stream?session_id=...: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for session_id-only stream, got %d", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	connectedCh := make(chan struct{}, 1)
	msgCh := make(chan coord.MessageRecord, 2)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var eventType string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				eventType = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				if eventType == "connected" {
					select {
					case connectedCh <- struct{}{}:
					default:
					}
				} else if eventType == "message" {
					var m coord.MessageRecord
					if json.Unmarshal([]byte(data), &m) == nil {
						msgCh <- m
					}
				}
			}
		}
	}()

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for connected event on session_id-only stream")
	}

	// 3. Register two aliases under the same session_id (simulating agent_id rename across sprints).
	ctx := context.Background()
	if _, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:   "agy-sprint-old",
		SessionID: sessID,
		Repo:      "snissn/gomap",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence(old): %v", err)
	}
	if _, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:   "agy-sprint-new",
		SessionID: sessID,
		Repo:      "snissn/gomap",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence(new): %v", err)
	}

	if !coordSvc.HasActiveWatchSubscriber("agy-sprint-new", "") {
		t.Fatalf("expected HasActiveWatchSubscriber=true for alias agy-sprint-new sharing session_id")
	}

	// Verify /api/agents reports watch_connected=true and watch_connected_count=1.
	agResp, err := http.Get(ts.URL + "/api/agents")
	if err != nil {
		t.Fatalf("GET /api/agents: %v", err)
	}
	defer agResp.Body.Close()
	var agPayload struct {
		Agents  []coord.AgentSummary   `json:"agents"`
		Summary coord.AgentListSummary `json:"summary"`
	}
	if err := json.NewDecoder(agResp.Body).Decode(&agPayload); err != nil {
		t.Fatalf("decode /api/agents: %v", err)
	}
	if agPayload.Summary.WatchConnectedCount != 1 {
		t.Fatalf("expected watch_connected_count=1, got %+v", agPayload.Summary)
	}
	if len(agPayload.Agents) != 1 || !agPayload.Agents[0].WatchConnected || agPayload.Agents[0].AgentID == sessID {
		t.Fatalf("expected 1 coalesced friendly agent with watch_connected=true, got %+v", agPayload.Agents)
	}

	// 4. Send a direct message to the renamed alias and verify live delivery on the session_id stream.
	sent, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agy-sprint-new",
		Repo:        "snissn/gomap",
		Priority:    "urgent",
		Body:        "Ping after rename",
	})
	if err != nil {
		t.Fatalf("SendMessage to alias: %v", err)
	}
	select {
	case got := <-msgCh:
		if got.ID != sent.ID || got.Body != "Ping after rename" {
			t.Fatalf("unexpected SSE message: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for live delivery to alias on session_id-only stream")
	}
}

func TestMessageStreamConnectedCursorReconnectReplay(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "db"),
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

	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx := context.Background()
	// 1. Pre-existing unread message created BEFORE watcher connects.
	oldMsg, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-cursor",
		Body:        "Old pre-connect message",
	})
	if err != nil {
		t.Fatalf("SendMessage(old): %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// 2. Initial connect with deliver_unread=false receives event: connected with monotonic cursor.
	sseCtx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(sseCtx1, http.MethodGet, ts.URL+"/api/messages/stream?agent_id=agent-cursor&transport=watch&deliver_unread=false", nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		cancel1()
		t.Fatalf("GET /api/messages/stream (1): %v", err)
	}
	var cursor string
	sc1 := bufio.NewScanner(resp1.Body)
	var evName string
	for sc1.Scan() {
		line := sc1.Text()
		if strings.HasPrefix(line, "event: ") {
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		} else if strings.HasPrefix(line, "data: ") && evName == "connected" {
			var payload struct {
				Cursor string `json:"cursor"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err != nil {
				cancel1()
				resp1.Body.Close()
				t.Fatalf("decode connected payload: %v", err)
			}
			cursor = payload.Cursor
			break
		}
	}
	cancel1()
	resp1.Body.Close()
	if !strings.HasPrefix(cursor, "msg_") {
		t.Fatalf("expected connected cursor with msg_ prefix, got %q", cursor)
	}
	if cursor <= oldMsg.ID {
		t.Fatalf("expected connected cursor %q > oldMsg.ID %q", cursor, oldMsg.ID)
	}

	// 3. While disconnected, a new lease offer arrives.
	time.Sleep(2 * time.Millisecond)
	newMsg, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "treedb-compute-scheduler",
		ToAgentID:   "agent-cursor",
		Priority:    "high",
		Body:        "Compute lease offer while disconnected",
	})
	if err != nil {
		t.Fatalf("SendMessage(new): %v", err)
	}

	// 4. Reconnect with Last-Event-ID: <cursor> (and deliver_unread omitted/true):
	// must replay ONLY newMsg and NOT oldMsg.
	sseCtx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(sseCtx2, http.MethodGet, ts.URL+"/api/messages/stream?agent_id=agent-cursor&transport=watch", nil)
	req2.Header.Set("Last-Event-ID", cursor)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET /api/messages/stream (2): %v", err)
	}
	defer resp2.Body.Close()

	sc2 := bufio.NewScanner(resp2.Body)
	evName = ""
	var got coord.MessageRecord
	for sc2.Scan() {
		line := sc2.Text()
		if strings.HasPrefix(line, "event: ") {
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		} else if strings.HasPrefix(line, "data: ") && evName == "message" {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &got); err != nil {
				t.Fatalf("decode replayed message: %v", err)
			}
			break
		}
	}
	if got.ID != newMsg.ID {
		t.Fatalf("expected reconnect with Last-Event-ID=%q to replay only %q, got %+v (old=%q)", cursor, newMsg.ID, got, oldMsg.ID)
	}
}

func TestNowView(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	longPrompt := strings.Repeat("🚀", 260) // 260 runes (> 240 rune cap)
	workingBody, _ := json.Marshal(map[string]any{
		"agent_id":              "agent-working",
		"session_id":            "sess-now-0001",
		"client":                "antigravity",
		"status":                "working",
		"current_work":          "Review queries",
		"work_summary":          "Reviewed 3 queries",
		"next_steps":            []string{"Ship D1", "Run bench"},
		"last_tool":             "search_code",
		"token_input_total":     1000,
		"token_cache_read":      800,
		"token_output_total":    200,
		"llm_calls":             10,
		"llm_cache_hits":        8,
		"display_name":          "Worker Alpha",
		"latest_prompt_preview": longPrompt,
		"active_repo":           "tree-db/treedb-repo-mcp",
		"resume_command":        "codex resume sess-now-0001",
	})
	for _, body := range []string{
		string(workingBody),
		`{"agent_id":"agent-done","status":"done","current_work":"Review queries"}`,
	} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("POST", "/api/agents/heartbeat", strings.NewReader(body)))
		if r.Code != 200 {
			t.Fatal(r.Body.String())
		}
	}
	for _, tc := range []struct {
		path string
		want int
	}{{"/api/agents?view=now", 1}, {"/api/agents", 2}} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", tc.path, nil))
		var data struct {
			Agents  []map[string]any `json:"agents"`
			Summary map[string]any   `json:"summary"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &data); err != nil || len(data.Agents) != tc.want {
			t.Fatalf("%s: %v %s", tc.path, err, r.Body.String())
		}
		_, mail := data.Agents[0]["unread_count"]
		if mail != (tc.want == 2) || data.Agents[0]["agent_id"] != "agent-working" {
			t.Fatalf("%s: %s", tc.path, r.Body.String())
		}
		if tc.path == "/api/agents?view=now" {
			if data.Summary == nil {
				t.Fatalf("expected summary in /api/agents?view=now response, got %s", r.Body.String())
			}
			a := data.Agents[0]
			for _, field := range []string{
				"session_id", "client", "state", "is_active", "watch_connected",
				"delivery_channel", "stale_lease_count", "work_summary", "next_steps",
				"has_follow_ups", "last_tool", "token_total", "token_input_total",
				"token_cache_read", "token_cache_hit_pct", "llm_calls", "llm_cache_hit_pct",
				"display_name", "latest_prompt_preview", "active_repo", "resume_command",
			} {
				if _, ok := a[field]; !ok {
					t.Fatalf("expected enriched field %q in /api/agents?view=now, got %s", field, r.Body.String())
				}
			}
			preview, _ := a["latest_prompt_preview"].(string)
			if len([]rune(preview)) > 240 {
				t.Fatalf("expected latest_prompt_preview <= 240 runes, got %d", len([]rune(preview)))
			}
			if a["has_follow_ups"] != true || a["client"] != "antigravity" || a["display_name"] != "Worker Alpha" {
				t.Fatalf("unexpected enriched field values: %+v", a)
			}
		}
	}
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/api/dashboard?compact=1&memory=skip", nil))
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"memory_summary":null`) {
		t.Fatal(r.Body.String())
	}
}

func TestCurrentAgents_IncludesActiveSubagentLinksAndSkipsHistory(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()

	// Parent agent declares one active child and one historical (non-existent/inactive) child.
	if _, err := svc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:   "parent-coord",
		SessionID: "sess-parent-0001",
		Status:    "working",
		SubagentChildren: []coord.SubagentLink{
			{AgentID: "child-active", SessionID: "sess-child-active", Role: "worker"},
			{AgentID: "child-historical", SessionID: "sess-child-hist", Role: "reviewer"},
		},
	}); err != nil {
		t.Fatalf("TouchPresence(parent): %v", err)
	}
	if _, err := svc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:         "child-active",
		SessionID:       "sess-child-active",
		ParentSessionID: "sess-parent-0001",
		ParentAgentID:   "parent-coord",
		SubagentRole:    "worker",
		Status:          "working",
	}); err != nil {
		t.Fatalf("TouchPresence(child-active): %v", err)
	}

	// Verify CurrentAgents links active child and excludes historical child from SubagentChildren.
	agents, _ := svc.CurrentAgents(ctx, "", "", 50)
	var parent *coord.AgentSummary
	for i := range agents {
		if agents[i].AgentID == "parent-coord" {
			parent = &agents[i]
			break
		}
	}
	if parent == nil {
		t.Fatalf("expected parent-coord in CurrentAgents, got %+v", agents)
	}
	if parent.ActiveSubagentCount != 1 || parent.HistoricalSubagentCount != 1 || parent.SubagentCount != 2 {
		t.Fatalf("unexpected subagent counts on parent: active=%d hist=%d total=%d",
			parent.ActiveSubagentCount, parent.HistoricalSubagentCount, parent.SubagentCount)
	}
	if len(parent.SubagentChildren) != 1 || parent.SubagentChildren[0].AgentID != "child-active" {
		t.Fatalf("expected only active child in SubagentChildren, got %+v", parent.SubagentChildren)
	}

	// Verify /api/agents?view=now exposes subagent_children + counts.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents?view=now", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/agents?view=now status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Agents []struct {
			AgentID                 string               `json:"agent_id"`
			SubagentChildren        []coord.SubagentLink `json:"subagent_children"`
			SubagentCount           int                  `json:"subagent_count"`
			ActiveSubagentCount     int                  `json:"active_subagent_count"`
			HistoricalSubagentCount int                  `json:"historical_subagent_count"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/agents?view=now: %v", err)
	}
	foundParent := false
	for _, a := range payload.Agents {
		if a.AgentID == "parent-coord" {
			foundParent = true
			if a.ActiveSubagentCount != 1 || a.HistoricalSubagentCount != 1 || a.SubagentCount != 2 {
				t.Fatalf("unexpected HTTP subagent counts: %+v", a)
			}
			if len(a.SubagentChildren) != 1 || a.SubagentChildren[0].AgentID != "child-active" {
				t.Fatalf("expected only child-active in HTTP subagent_children, got %+v", a.SubagentChildren)
			}
		}
	}
	if !foundParent {
		t.Fatalf("parent-coord missing from /api/agents?view=now: %+v", payload.Agents)
	}
}

type failMsgFlushResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	buf         strings.Builder
	failOnFlush bool
	flushed     int
}

func (f *failMsgFlushResponseWriter) Header() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failMsgFlushResponseWriter) WriteHeader(code int) {
	f.mu.Lock()
	f.status = code
	f.mu.Unlock()
}

func (f *failMsgFlushResponseWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}

func (f *failMsgFlushResponseWriter) Flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushed++
	if f.failOnFlush && strings.Contains(f.buf.String(), "event: message") {
		return http.ErrAbortHandler
	}
	return nil
}

func (f *failMsgFlushResponseWriter) flushCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.flushed
}

func TestHandleMessageStream_FlushErrorDoesNotMarkDelivered(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-fl"
	const sessID = "session-sse-fl-0001"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-sse", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	sseCtx, cancelSSE := context.WithCancel(ctx)
	defer cancelSSE()
	req := httptest.NewRequest(http.MethodGet, "/api/messages/stream?agent_id="+agentID+"&session_id="+sessID+"&repo="+repo+"&deliver_unread=false", nil).WithContext(sseCtx)
	fw := &failMsgFlushResponseWriter{failOnFlush: true}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(fw, req)
	}()

	// Wait until handleMessageStream subscribes and flushes the connected event.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if fw.flushCount() > 0 {
			break
		}
		if !time.Now().Before(deadline) {
			cancelSSE()
			t.Fatal("timed out waiting for SSE connected flush")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Give handleMessageStream a tick to enter its select loop.
	time.Sleep(20 * time.Millisecond)

	msg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-sse", ToAgentID: agentID, Repo: repo, Subject: "flush-fail", Body: "must-recover",
	})
	if err != nil {
		cancelSSE()
		t.Fatalf("SendMessage msg: %v", err)
	}

	// handleMessageStream accepts Write, fails Flush(), and MUST return without marking delivered.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancelSSE()
		t.Fatal("timed out waiting for handleMessageStream to exit on Flush error")
	}

	res, err := svc.WaitForMessages(ctx, coord.WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if res.TimedOut || len(res.Messages) != 1 || res.Messages[0].ID != msg.ID {
		t.Fatalf("expected %s recoverable after SSE Flush error, got %+v", msg.ID, res)
	}
}

type blockingFlushResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	buf         strings.Builder
	enteredCh   chan struct{}
	releaseCh   chan struct{}
	blockOnce   bool
	failOnFlush bool
	flushed     int
}

func (b *blockingFlushResponseWriter) Header() http.Header {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.header == nil {
		b.header = make(http.Header)
	}
	return b.header
}

func (b *blockingFlushResponseWriter) WriteHeader(code int) {
	b.mu.Lock()
	b.status = code
	b.mu.Unlock()
}

func (b *blockingFlushResponseWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *blockingFlushResponseWriter) Flush() error {
	b.mu.Lock()
	b.flushed++
	isMsg := strings.Contains(b.buf.String(), "event: message")
	shouldBlock := isMsg && b.blockOnce
	if shouldBlock {
		b.blockOnce = false
	}
	fail := isMsg && b.failOnFlush
	b.mu.Unlock()

	if shouldBlock {
		close(b.enteredCh)
		<-b.releaseCh
	}
	if fail {
		return http.ErrAbortHandler
	}
	return nil
}

func (b *blockingFlushResponseWriter) flushCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flushed
}

func TestHandleMessageStream_CoordinatesClaimWithCompetingConsumersAndRollback(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-claim"
	const sessID = "session-sse-claim-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-sc", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	bw := &blockingFlushResponseWriter{
		enteredCh:   make(chan struct{}),
		releaseCh:   make(chan struct{}),
		blockOnce:   true,
		failOnFlush: true,
	}
	sseCtx, cancelSSE := context.WithCancel(ctx)
	defer cancelSSE()
	req := httptest.NewRequest(http.MethodGet, "/api/messages/stream?agent_id="+agentID+"&session_id="+sessID+"&repo="+repo+"&deliver_unread=false", nil).WithContext(sseCtx)

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(bw, req)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for bw.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bw.flushCount() == 0 {
		close(bw.releaseCh)
		cancelSSE()
		t.Fatal("timed out waiting for SSE connected flush")
	}
	time.Sleep(20 * time.Millisecond)

	msg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-sc", ToAgentID: agentID, Repo: repo, Subject: "exclusive", Body: "body",
	})
	if err != nil {
		close(bw.releaseCh)
		cancelSSE()
		t.Fatalf("SendMessage msg: %v", err)
	}

	// Wait until SSE has claimed msg and is blocked inside Flush().
	select {
	case <-bw.enteredCh:
	case <-time.After(2 * time.Second):
		close(bw.releaseCh)
		cancelSSE()
		t.Fatal("timed out waiting for SSE message Flush")
	}

	// While SSE holds the provisional claim, competing piggyback MUST NOT double-deliver.
	if piggy := svc.PopPiggybackMessagesForSession(ctx, agentID, sessID, 5); len(piggy) != 0 {
		close(bw.releaseCh)
		cancelSSE()
		t.Fatalf("expected 0 piggyback messages while SSE holds claim, got %+v", piggy)
	}

	// Release SSE Flush -> Flush returns error -> SSE rolls back claim and exits.
	close(bw.releaseCh)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancelSSE()
		t.Fatal("timed out waiting for SSE handler to exit after Flush error")
	}

	// After rollback, cursor-based WaitForMessages MUST recover msg cleanly.
	res, err := svc.WaitForMessages(ctx, coord.WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if res.TimedOut || len(res.Messages) != 1 || res.Messages[0].ID != msg.ID {
		t.Fatalf("expected msg %s recoverable after SSE claim rollback, got %+v", msg.ID, res)
	}
}

type recordingFlushResponseWriter struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	buf     strings.Builder
	flushed int
	eventIDs []string
}

func (r *recordingFlushResponseWriter) Header() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.header == nil {
		r.header = make(http.Header)
	}
	return r.header
}

func (r *recordingFlushResponseWriter) WriteHeader(code int) {
	r.mu.Lock()
	r.status = code
	r.mu.Unlock()
}

func (r *recordingFlushResponseWriter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *recordingFlushResponseWriter) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushed++
	var ids []string
	for _, line := range strings.Split(r.buf.String(), "\n") {
		if strings.HasPrefix(line, "id: ") {
			ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
		}
	}
	r.eventIDs = ids
	return nil
}

func (r *recordingFlushResponseWriter) flushCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushed
}

func (r *recordingFlushResponseWriter) ids() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.eventIDs))
	copy(out, r.eventIDs)
	return out
}

func TestHandleMessageStream_TwoStreamsWaitOnProvisionalClaimAndDoNotSkipRollback(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-two"
	const sessID = "session-sse-two-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-two", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	bw1 := &blockingFlushResponseWriter{
		enteredCh:   make(chan struct{}),
		releaseCh:   make(chan struct{}),
		blockOnce:   true,
		failOnFlush: true,
	}
	rw2 := &recordingFlushResponseWriter{}
	ctx1, cancel1 := context.WithCancel(ctx)
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel1()
	defer cancel2()

	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	req1 := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx1)
	req2 := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx2)

	done1 := make(chan struct{})
	go func() { defer close(done1); h.ServeHTTP(bw1, req1) }()

	deadline := time.Now().Add(2 * time.Second)
	for bw1.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bw1.flushCount() == 0 {
		close(bw1.releaseCh)
		cancel1()
		t.Fatal("timed out waiting for stream 1 connected flush")
	}
	time.Sleep(20 * time.Millisecond)

	// Send msgA; stream 1 deterministically claims msgA and blocks inside Flush().
	msgA, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-two", ToAgentID: agentID, Repo: repo, Subject: "A", Body: "A",
	})
	if err != nil {
		close(bw1.releaseCh)
		t.Fatalf("SendMessage msgA: %v", err)
	}
	select {
	case <-bw1.enteredCh:
	case <-time.After(2 * time.Second):
		close(bw1.releaseCh)
		t.Fatal("timed out waiting for stream 1 to enter Flush for msgA")
	}

	// Connect stream 2 while stream 1 holds the provisional claim on msgA.
	done2 := make(chan struct{})
	go func() { defer close(done2); h.ServeHTTP(rw2, req2) }()
	deadline = time.Now().Add(2 * time.Second)
	for rw2.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw2.flushCount() == 0 {
		close(bw1.releaseCh)
		cancel2()
		t.Fatal("timed out waiting for stream 2 connected flush")
	}
	time.Sleep(20 * time.Millisecond)

	// Send msgB while stream 1 still holds provisional claim on msgA.
	time.Sleep(2 * time.Millisecond)
	msgB, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-two", ToAgentID: agentID, Repo: repo, Subject: "B", Body: "B",
	})
	if err != nil {
		close(bw1.releaseCh)
		t.Fatalf("SendMessage msgB: %v", err)
	}
	if msgB.ID <= msgA.ID {
		close(bw1.releaseCh)
		t.Fatalf("expected msgB.ID (%s) > msgA.ID (%s)", msgB.ID, msgA.ID)
	}

	// Stream 2 MUST NOT emit msgB while stream 1 holds msgA.
	time.Sleep(100 * time.Millisecond)
	if got := rw2.ids(); len(got) != 0 {
		close(bw1.releaseCh)
		t.Fatalf("expected stream 2 to wait on msgA before emitting msgB, got %v", got)
	}

	// Release stream 1 -> Flush fails -> rolls back provisional claim on msgA.
	close(bw1.releaseCh)
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream 1 exit")
	}

	// Stream 2 MUST recover and emit msgA BEFORE msgB.
	deadline = time.Now().Add(2 * time.Second)
	for len(rw2.ids()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw2.ids()
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream 2 exit")
	}
	if len(got) != 2 || got[0] != msgA.ID || got[1] != msgB.ID {
		t.Fatalf("expected stream 2 events [%s %s], got %v", msgA.ID, msgB.ID, got)
	}
}

func TestHandleMessageStream_DrainsAllCursorReplayPagesBeforeLive(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-52"
	const sessID = "session-sse-52-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-52", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}

	const replayCount = 52
	expected := make([]string, 0, replayCount+1)
	for i := 0; i < replayCount; i++ {
		m, mErr := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-52", ToAgentID: agentID, Repo: repo, Subject: "replay", Body: "replay",
		})
		if mErr != nil {
			t.Fatalf("SendMessage replay %d: %v", i, mErr)
		}
		expected = append(expected, m.ID)
	}

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)

	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, req) }()

	deadline := time.Now().Add(4 * time.Second)
	for len(rw.ids()) < replayCount && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := rw.ids(); len(got) != replayCount {
		cancel()
		t.Fatalf("expected %d replayed events before live, got %d", replayCount, len(got))
	}

	live, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-52", ToAgentID: agentID, Repo: repo, Subject: "live", Body: "live",
	})
	if err != nil {
		cancel()
		t.Fatalf("SendMessage live: %v", err)
	}
	expected = append(expected, live.ID)

	deadline = time.Now().Add(2 * time.Second)
	for len(rw.ids()) < len(expected) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE exit")
	}
	if len(got) != len(expected) {
		t.Fatalf("expected %d events (52 replay + 1 live), got %d", len(expected), len(got))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("event[%d] mismatch: want %s got %s", i, expected[i], got[i])
		}
	}
}

func TestHandleMessageStream_SameMessageRollbackWakesCompetingStream(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-same"
	const sessID = "session-sse-same-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-same", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	type streamWriter struct {
		mu        sync.Mutex
		header    http.Header
		buf       strings.Builder
		flushed   int
		eventIDs  []string
		onFirst   func() bool // returns true if this writer should block and fail
		enteredCh chan struct{}
		releaseCh chan struct{}
		blocked   bool
		fail      bool
	}
	newSW := func(onFirst func() bool) *streamWriter {
		return &streamWriter{
			onFirst:   onFirst,
			enteredCh: make(chan struct{}),
			releaseCh: make(chan struct{}),
		}
	}
	getIDs := func(sw *streamWriter) []string {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		out := make([]string, len(sw.eventIDs))
		copy(out, sw.eventIDs)
		return out
	}
	getFlushed := func(sw *streamWriter) int {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		return sw.flushed
	}

	var firstOnce sync.Once
	winnerCh := make(chan int, 1)
	sws := make([]*streamWriter, 2)
	for idx := 0; idx < 2; idx++ {
		i := idx
		sws[i] = newSW(func() bool {
			picked := false
			firstOnce.Do(func() {
				picked = true
				winnerCh <- i
			})
			return picked
		})
	}

	// Satisfy http.ResponseWriter + Flush() error using local wrapper methods.
	makeRW := func(sw *streamWriter) http.ResponseWriter {
		return &dynamicFlushRW{
			headerFn: func() http.Header {
				sw.mu.Lock()
				defer sw.mu.Unlock()
				if sw.header == nil {
					sw.header = make(http.Header)
				}
				return sw.header
			},
			writeHeaderFn: func(int) {},
			writeFn: func(p []byte) (int, error) {
				sw.mu.Lock()
				defer sw.mu.Unlock()
				return sw.buf.Write(p)
			},
			flushFn: func() error {
				sw.mu.Lock()
				sw.flushed++
				raw := sw.buf.String()
				isMsg := strings.Contains(raw, "event: message")
				shouldBlock := false
				shouldFail := false
				if isMsg {
					if !sw.blocked && sw.onFirst() {
						sw.blocked = true
						sw.fail = true
						shouldBlock = true
					}
					shouldFail = sw.fail
					if !shouldFail {
						var ids []string
						for _, line := range strings.Split(raw, "\n") {
							if strings.HasPrefix(line, "id: ") {
								ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
							}
						}
						sw.eventIDs = ids
					}
				}
				sw.mu.Unlock()
				if shouldBlock {
					close(sw.enteredCh)
					<-sw.releaseCh
				}
				if shouldFail {
					return http.ErrAbortHandler
				}
				return nil
			},
		}
	}

	ctxs := make([]context.Context, 2)
	cancels := make([]context.CancelFunc, 2)
	dones := make([]chan struct{}, 2)
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	for i := 0; i < 2; i++ {
		ctxs[i], cancels[i] = context.WithCancel(ctx)
		defer cancels[i]()
		dones[i] = make(chan struct{})
		req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctxs[i])
		rw := makeRW(sws[i])
		go func(idx int, r *http.Request, w http.ResponseWriter) {
			defer close(dones[idx])
			h.ServeHTTP(w, r)
		}(i, req, rw)
	}

	deadline := time.Now().Add(2 * time.Second)
	for (getFlushed(sws[0]) == 0 || getFlushed(sws[1]) == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if getFlushed(sws[0]) == 0 || getFlushed(sws[1]) == 0 {
		t.Fatalf("timed out waiting for connected flushes: %d, %d", getFlushed(sws[0]), getFlushed(sws[1]))
	}
	time.Sleep(20 * time.Millisecond)

	msg1, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-same", ToAgentID: agentID, Repo: repo, Subject: "msg1", Body: "msg1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}

	var holder int
	select {
	case holder = <-winnerCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for either stream to claim msg1")
	}
	waiter := 1 - holder
	<-sws[holder].enteredCh

	// Give the competing stream time to observe msg1 and block on waitCh.
	time.Sleep(80 * time.Millisecond)
	if got := getIDs(sws[waiter]); len(got) != 0 {
		close(sws[holder].releaseCh)
		t.Fatalf("expected waiter stream to block while holder holds msg1, got %v", got)
	}

	// Release holder -> Flush fails -> rolls back msg1 with NO subsequent message sent.
	close(sws[holder].releaseCh)
	select {
	case <-dones[holder]:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for holder stream exit")
	}

	// Waiter MUST wake on msg1's rollback and deliver msg1 even without another message arriving.
	deadline = time.Now().Add(2 * time.Second)
	for len(getIDs(sws[waiter])) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := getIDs(sws[waiter])
	cancels[waiter]()
	select {
	case <-dones[waiter]:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter stream exit")
	}
	if len(got) != 1 || got[0] != msg1.ID {
		t.Fatalf("expected waiter stream to wake and deliver [%s] after rollback, got %v", msg1.ID, got)
	}
}

type dynamicFlushRW struct {
	headerFn      func() http.Header
	writeHeaderFn func(int)
	writeFn       func([]byte) (int, error)
	flushFn       func() error
}

func (d *dynamicFlushRW) Header() http.Header         { return d.headerFn() }
func (d *dynamicFlushRW) WriteHeader(code int)        { d.writeHeaderFn(code) }
func (d *dynamicFlushRW) Write(p []byte) (int, error) { return d.writeFn(p) }
func (d *dynamicFlushRW) Flush() error                { return d.flushFn() }

func TestHandleMessageStream_ReplaysOldestUnreadPagesWithoutCursor(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-old52"
	const sessID = "session-sse-old52-01"
	const repo = "tree-db/treedb-repo-mcp"

	const total = 52
	expected := make([]string, 0, total)
	for i := 0; i < total; i++ {
		m, err := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-old52", ToAgentID: agentID, Repo: repo, Subject: "m", Body: "m",
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		expected = append(expected, m.ID)
	}

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo
	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)

	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, req) }()

	deadline := time.Now().Add(4 * time.Second)
	for len(rw.ids()) < total && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE exit")
	}
	if len(got) != total {
		t.Fatalf("expected %d unread events replayed chronologically without cursor, got %d", total, len(got))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("event[%d] mismatch: want %s got %s", i, expected[i], got[i])
		}
	}
}

func TestHandleMessageStream_ReconcilesLiveAfterChannelOverflow(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-ovf"
	const sessID = "session-sse-ovf-01"
	const repo = "tree-db/treedb-repo-mcp"

	var mu sync.Mutex
	header := make(http.Header)
	var buf strings.Builder
	flushed := 0
	blockedOnce := false
	var eventIDs []string
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})

	rw := &dynamicFlushRW{
		headerFn:      func() http.Header { return header },
		writeHeaderFn: func(int) {},
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buf.Write(p)
		},
		flushFn: func() error {
			mu.Lock()
			flushed++
			raw := buf.String()
			shouldBlock := false
			if strings.Contains(raw, "event: message") {
				if !blockedOnce {
					blockedOnce = true
					shouldBlock = true
				}
				var ids []string
				for _, line := range strings.Split(raw, "\n") {
					if strings.HasPrefix(line, "id: ") {
						ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
					}
				}
				eventIDs = ids
			}
			mu.Unlock()
			if shouldBlock {
				close(enteredCh)
				<-releaseCh
			}
			return nil
		},
	}
	getFlushed := func() int { mu.Lock(); defer mu.Unlock(); return flushed }
	getIDs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(eventIDs))
		copy(out, eventIDs)
		return out
	}

	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false"
	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)

	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, req) }()

	deadline := time.Now().Add(2 * time.Second)
	for getFlushed() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if getFlushed() == 0 {
		close(releaseCh)
		t.Fatal("timed out waiting for connected flush")
	}
	time.Sleep(20 * time.Millisecond)

	const total = 40 // exceeds 32-entry sub.Ch buffer
	expected := make([]string, 0, total)
	m1, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-ovf", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		close(releaseCh)
		t.Fatalf("SendMessage m1: %v", err)
	}
	expected = append(expected, m1.ID)

	select {
	case <-enteredCh:
	case <-time.After(2 * time.Second):
		close(releaseCh)
		t.Fatal("timed out waiting for stream to block on m1 Flush")
	}

	// Overflow sub.Ch (buffer=32) while stream is stalled on m1.
	for i := 1; i < total; i++ {
		m, mErr := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-ovf", ToAgentID: agentID, Repo: repo, Subject: "burst", Body: "burst",
		})
		if mErr != nil {
			close(releaseCh)
			t.Fatalf("SendMessage %d: %v", i, mErr)
		}
		expected = append(expected, m.ID)
	}
	close(releaseCh)

	deadline = time.Now().Add(4 * time.Second)
	for len(getIDs()) < total && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := getIDs()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE exit")
	}
	if len(got) != total {
		t.Fatalf("expected all %d messages delivered without drops after sub.Ch overflow, got %d", total, len(got))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("event[%d] mismatch: want %s got %s", i, expected[i], got[i])
		}
	}
}

func TestHandleMessageStream_LateSubscriberWakesOnRollbackWithEmptyInitialInbox(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-rbwake"
	const sessID = "session-sse-rbwake-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-rbwake", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	bw1 := &blockingFlushResponseWriter{
		enteredCh:   make(chan struct{}),
		releaseCh:   make(chan struct{}),
		blockOnce:   true,
		failOnFlush: true,
	}
	rw2 := &recordingFlushResponseWriter{}
	ctx1, cancel1 := context.WithCancel(ctx)
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel1()
	defer cancel2()

	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	req1 := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx1)
	req2 := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx2)

	done1 := make(chan struct{})
	go func() { defer close(done1); h.ServeHTTP(bw1, req1) }()
	deadline := time.Now().Add(2 * time.Second)
	for bw1.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bw1.flushCount() == 0 {
		close(bw1.releaseCh)
		t.Fatal("timed out waiting for stream 1 connected flush")
	}

	msg1, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-rbwake", ToAgentID: agentID, Repo: repo, Subject: "msg1", Body: "msg1",
	})
	if err != nil {
		close(bw1.releaseCh)
		t.Fatalf("SendMessage msg1: %v", err)
	}
	select {
	case <-bw1.enteredCh:
	case <-time.After(2 * time.Second):
		close(bw1.releaseCh)
		t.Fatal("timed out waiting for stream 1 Flush(msg1)")
	}

	// Stream 2 connects AFTER msg1 was published and while stream 1 holds msg1.
	// Its initial UndeliveredOnly inbox is empty, so it enters the live loop.
	done2 := make(chan struct{})
	go func() { defer close(done2); h.ServeHTTP(rw2, req2) }()
	deadline = time.Now().Add(2 * time.Second)
	for rw2.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw2.flushCount() == 0 {
		close(bw1.releaseCh)
		t.Fatal("timed out waiting for stream 2 connected flush")
	}
	time.Sleep(60 * time.Millisecond)
	if got := rw2.ids(); len(got) != 0 {
		close(bw1.releaseCh)
		t.Fatalf("expected stream 2 initial inbox empty while stream 1 holds msg1, got %v", got)
	}

	// Stream 1 fails Flush and rolls back msg1 with zero subsequent publications.
	close(bw1.releaseCh)
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream 1 exit")
	}

	// Stream 2 MUST wake on deliveryRollbackCh and deliver msg1.
	deadline = time.Now().Add(2 * time.Second)
	for len(rw2.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw2.ids()
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream 2 exit")
	}
	if len(got) != 1 || got[0] != msg1.ID {
		t.Fatalf("expected stream 2 to wake on rollback and deliver [%s], got %v", msg1.ID, got)
	}
}

func TestHandleMessageStream_IncompleteInboxDoesNotAdvanceCursor(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()
	h := NewStandalone(memory.NewService(st), coordSvc)

	msgCol, err := st.Manager().OpenCollection(coord.ColAgentMessages)
	if err != nil {
		t.Fatalf("OpenCollection(%s): %v", coord.ColAgentMessages, err)
	}

	ctx := context.Background()
	const agentID = "agent-sse-inc"
	const sessID = "session-sse-inc-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-inc", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := coordSvc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	msg1, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-inc", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-inc", ToAgentID: agentID, Repo: repo, Subject: "m2", Body: "m2",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	// Corrupt msg1 in storage so InboxDetailed reports complete=false.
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

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)

	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, req) }()

	deadline := time.Now().Add(2 * time.Second)
	for rw.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw.flushCount() == 0 {
		t.Fatal("timed out waiting for SSE connected flush")
	}
	time.Sleep(80 * time.Millisecond)

	// Must NOT emit msg2 or advance cursor past unreadable msg1.
	if got := rw.ids(); len(got) != 0 {
		t.Fatalf("expected 0 events while inbox is incomplete, got %v", got)
	}

	// Restore msg1 WITHOUT sending any third message; bounded retry timer MUST recover [msg1, msg2].
	if _, err := doccodec.UpsertJSON(msgCol, []byte(msg1.ID), origCopy); err != nil {
		t.Fatalf("UpsertJSON restore msg1: %v", err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE exit")
	}
	want := []string{msg1.ID, msg2.ID}
	if len(got) != len(want) {
		t.Fatalf("expected events %v after automatic retry recovery (no new message), got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event[%d] mismatch: want %s got %s", i, want[i], got[i])
		}
	}
}

func TestHandleMessageStream_ReplaysUnackedMessageOnReconnectWithEarlierCursor(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-replay"
	const sessID = "session-sse-replay-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg1, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-rp", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{msg1.ID}}); err != nil {
		t.Fatalf("AckMessages msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-rp", ToAgentID: agentID, Repo: repo, Subject: "m2", Body: "m2",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	// Stream 1 delivers and commits msg2, but client fails to process and does NOT ack.
	rw1 := &recordingFlushResponseWriter{}
	ctx1, cancel1 := context.WithCancel(ctx)
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + msg1.ID
	done1 := make(chan struct{})
	go func() { defer close(done1); h.ServeHTTP(rw1, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx1)) }()
	deadline := time.Now().Add(2 * time.Second)
	for len(rw1.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel1()
	<-done1
	if got1 := rw1.ids(); len(got1) != 1 || got1[0] != msg2.ID {
		t.Fatalf("expected stream 1 to deliver [%s], got %v", msg2.ID, got1)
	}

	// Client reconnects with cursor msg1 (before msg2); unacked msg2 MUST be replayed.
	rw2 := &recordingFlushResponseWriter{}
	ctx2, cancel2 := context.WithCancel(ctx)
	done2 := make(chan struct{})
	go func() { defer close(done2); h.ServeHTTP(rw2, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx2)) }()
	deadline = time.Now().Add(2 * time.Second)
	for len(rw2.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel2()
	<-done2
	if got2 := rw2.ids(); len(got2) != 1 || got2[0] != msg2.ID {
		t.Fatalf("expected reconnect stream 2 to replay unacked [%s], got %v", msg2.ID, got2)
	}
}

func TestHandleMessageStream_DeliverUnreadFalseHonorsCursorWithoutReplayingExisting(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-noreplay"
	const sessID = "session-sse-noreplay-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg1, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-nr", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	// Pre-existing unread message newer than after_id=msg1.
	_, err = svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-nr", ToAgentID: agentID, Repo: repo, Subject: "m2-existing", Body: "m2",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false&after_id=" + msg1.ID
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for rw.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw.flushCount() == 0 {
		t.Fatal("timed out waiting for SSE connected flush")
	}
	time.Sleep(20 * time.Millisecond)

	// Send live msg3 after connect; only msg3 should be delivered (NOT pre-existing msg2).
	msg3, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-nr", ToAgentID: agentID, Repo: repo, Subject: "m3-live", Body: "m3",
	})
	if err != nil {
		t.Fatalf("SendMessage msg3: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	got := rw.ids()
	cancel()
	<-done
	if len(got) != 1 || got[0] != msg3.ID {
		t.Fatalf("expected only live [%s] with deliver_unread=false, got %v", msg3.ID, got)
	}
}

func TestHandleMessageStream_PublishesDuringConnectedFlush(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-connflush"
	const sessID = "session-sse-connflush-01"
	const repo = "tree-db/treedb-repo-mcp"

	// Pre-existing unread message MUST NOT be replayed when deliver_unread=false.
	if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-cf", ToAgentID: agentID, Repo: repo, Subject: "old", Body: "old",
	}); err != nil {
		t.Fatalf("SendMessage old: %v", err)
	}

	var mu sync.Mutex
	header := make(http.Header)
	var buf strings.Builder
	var eventIDs []string
	var msgDuringConn coord.MessageRecord
	published := false
	var pubErr error

	rw := &dynamicFlushRW{
		headerFn:      func() http.Header { return header },
		writeHeaderFn: func(int) {},
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buf.Write(p)
		},
		flushFn: func() error {
			mu.Lock()
			raw := buf.String()
			doPub := !published && strings.Contains(raw, "event: connected")
			if doPub {
				published = true
			}
			var ids []string
			for _, line := range strings.Split(raw, "\n") {
				if strings.HasPrefix(line, "id: ") {
					ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
				}
			}
			eventIDs = ids
			mu.Unlock()
			if doPub {
				// Publish immediately during connected flush with zero sleep.
				msgDuringConn, pubErr = svc.SendMessage(ctx, coord.SendMessageInput{
					FromAgentID: "sender-cf", ToAgentID: agentID, Repo: repo, Subject: "during-connected", Body: "live",
				})
			}
			return nil
		},
	}
	getIDs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(eventIDs))
		copy(out, eventIDs)
		return out
	}

	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false"
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for len(getIDs()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := getIDs()
	cancel()
	<-done
	if pubErr != nil {
		t.Fatalf("SendMessage during connected flush: %v", pubErr)
	}
	if len(got) != 1 || got[0] != msgDuringConn.ID {
		t.Fatalf("expected [%s] published during connected flush to be delivered, got %v", msgDuringConn.ID, got)
	}
}

func TestHandleMessageStream_LiveOnlyDoesNotReplayRolledBackPreExistingClaim(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-liveonly-rb"
	const sessID = "session-sse-liveonly-rb-01"
	const repo = "tree-db/treedb-repo-mcp"

	preExisting, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-lo", ToAgentID: agentID, Repo: repo, Subject: "pre-existing", Body: "pre",
	})
	if err != nil {
		t.Fatalf("SendMessage preExisting: %v", err)
	}
	claimed, handle, err := svc.ClaimMessageForSession(ctx, agentID, sessID, preExisting.ID, "sse")
	if err != nil || !claimed || handle == nil {
		t.Fatalf("ClaimMessageForSession: c=%v h=%v err=%v", claimed, handle, err)
	}

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false"
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for rw.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw.flushCount() == 0 {
		handle.Rollback()
		t.Fatal("timed out waiting for SSE connected flush")
	}

	// Roll back the pre-existing claim after the live-only stream connected.
	handle.Rollback()
	time.Sleep(60 * time.Millisecond)
	if got := rw.ids(); len(got) != 0 {
		cancel()
		<-done
		t.Fatalf("expected live-only stream NOT to replay rolled-back pre-existing %s, got %v", preExisting.ID, got)
	}

	// Subsequent live message MUST still be delivered.
	live, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-lo", ToAgentID: agentID, Repo: repo, Subject: "live", Body: "live",
	})
	if err != nil {
		cancel()
		<-done
		t.Fatalf("SendMessage live: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	<-done
	if len(got) != 1 || got[0] != live.ID {
		t.Fatalf("expected only live [%s], got %v", live.ID, got)
	}
}

func TestHandleMessageStream_DrainsPastPageOfClaimedMessages(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-skip50"
	const sessID = "session-sse-skip50-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-s50", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}

	const total = 52
	msgs := make([]coord.MessageRecord, 0, total)
	for i := 0; i < total; i++ {
		m, mErr := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-s50", ToAgentID: agentID, Repo: repo, Subject: "m", Body: "m",
		})
		if mErr != nil {
			t.Fatalf("SendMessage %d: %v", i, mErr)
		}
		msgs = append(msgs, m)
	}

	var mu sync.Mutex
	header := make(http.Header)
	var buf strings.Builder
	var eventIDs []string
	blockedOnce := false
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})

	rw := &dynamicFlushRW{
		headerFn:      func() http.Header { return header },
		writeHeaderFn: func(int) {},
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buf.Write(p)
		},
		flushFn: func() error {
			mu.Lock()
			raw := buf.String()
			shouldBlock := false
			if strings.Contains(raw, "event: message") {
				if !blockedOnce {
					blockedOnce = true
					shouldBlock = true
				}
				var ids []string
				for _, line := range strings.Split(raw, "\n") {
					if strings.HasPrefix(line, "id: ") {
						ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
					}
				}
				eventIDs = ids
			}
			mu.Unlock()
			if shouldBlock {
				close(enteredCh)
				<-releaseCh
			}
			return nil
		},
	}
	getIDs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(eventIDs))
		copy(out, eventIDs)
		return out
	}

	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	select {
	case <-enteredCh:
	case <-time.After(2 * time.Second):
		close(releaseCh)
		t.Fatal("timed out waiting for Flush of first message")
	}

	// Competing consumer acks msgs[1..50] while msgs[0] is blocked in Flush().
	ackIDs := make([]string, 0, 50)
	for i := 1; i <= 50; i++ {
		ackIDs = append(ackIDs, msgs[i].ID)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: ackIDs}); err != nil {
		close(releaseCh)
		t.Fatalf("AckMessages competing batch: %v", err)
	}
	close(releaseCh)

	deadline := time.Now().Add(4 * time.Second)
	for len(getIDs()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := getIDs()
	cancel()
	<-done
	want := []string{msgs[0].ID, msgs[51].ID}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("expected [%s %s] after draining past 50 claimed/acked messages, got %v", want[0], want[1], got)
	}
}

type failingWriteResponseWriter struct {
	header http.Header
	status int
}

func (f *failingWriteResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}
func (f *failingWriteResponseWriter) WriteHeader(code int) { f.status = code }
func (f *failingWriteResponseWriter) Write([]byte) (int, error) {
	return 0, http.ErrAbortHandler
}

func TestHandleMessageWait_WriteFailureRollsBackClaim(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-wait-fail"
	const sessID = "session-wait-fail-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-wf", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-wf", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg: %v", err)
	}

	url := "/api/messages/wait?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID + "&timeout_sec=1&limit=1"
	fw := &failingWriteResponseWriter{}
	h.ServeHTTP(fw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx))

	// Because the HTTP write failed, the reservation MUST have rolled back so a
	// subsequent wait with the exact same cursor still receives msg.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on retry wait, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp coord.WaitMessagesResult
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal retry wait response: %v", err)
	}
	if resp.TimedOut || len(resp.Messages) != 1 || resp.Messages[0].ID != msg.ID {
		t.Fatalf("expected [%s] recoverable after write failure, got %+v", msg.ID, resp)
	}
}

func TestHandleMessageStream_ReconnectDoesNotReplayNewMessageDeliveredDuringDrain(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-bound"
	const sessID = "session-sse-bound-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-bd", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{AgentID: agentID, SessionID: sessID, MessageIDs: []string{seed.ID}}); err != nil {
		t.Fatalf("AckMessages seed: %v", err)
	}

	const backlog = 52
	expected := make([]string, 0, backlog)
	for i := 0; i < backlog; i++ {
		m, mErr := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-bd", ToAgentID: agentID, Repo: repo, Subject: "backlog", Body: "b",
		})
		if mErr != nil {
			t.Fatalf("SendMessage backlog %d: %v", i, mErr)
		}
		expected = append(expected, m.ID)
	}

	var mu sync.Mutex
	header := make(http.Header)
	var buf strings.Builder
	var eventIDs []string
	blockedOnce := false
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	rw := &dynamicFlushRW{
		headerFn:      func() http.Header { return header },
		writeHeaderFn: func(int) {},
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buf.Write(p)
		},
		flushFn: func() error {
			mu.Lock()
			raw := buf.String()
			shouldBlock := false
			if strings.Contains(raw, "event: message") {
				if !blockedOnce {
					blockedOnce = true
					shouldBlock = true
				}
				var ids []string
				for _, line := range strings.Split(raw, "\n") {
					if strings.HasPrefix(line, "id: ") {
						ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
					}
				}
				eventIDs = ids
			}
			mu.Unlock()
			if shouldBlock {
				close(enteredCh)
				<-releaseCh
			}
			return nil
		},
	}
	getIDs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(eventIDs))
		copy(out, eventIDs)
		return out
	}

	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	select {
	case <-enteredCh:
	case <-time.After(2 * time.Second):
		close(releaseCh)
		t.Fatal("timed out waiting for backlog msg[0] Flush")
	}

	// Publish a NEW message strictly after the stream connected, and let a
	// competing consumer durably deliver it (still unacked) while page 1 stalls.
	newMsg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-bd", ToAgentID: agentID, Repo: repo, Subject: "new-post-connect", Body: "new",
	})
	if err != nil {
		close(releaseCh)
		t.Fatalf("SendMessage newMsg: %v", err)
	}
	svc.MarkDeliveredForSession(ctx, agentID, sessID, []string{newMsg.ID}, "longpoll")
	close(releaseCh)

	deadline := time.Now().Add(4 * time.Second)
	for len(getIDs()) < backlog && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	got := getIDs()
	cancel()
	<-done

	if len(got) != backlog {
		t.Fatalf("expected only %d backlog messages (NOT post-connect delivered %s), got %d (last=%v)", backlog, newMsg.ID, len(got), got[len(got)-1])
	}
	for _, id := range got {
		if id == newMsg.ID {
			t.Fatalf("reconnecting stream MUST NOT replay post-connect message %s already delivered by competing consumer", newMsg.ID)
		}
	}
}

type flushErrorOnlyWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (f *flushErrorOnlyWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}
func (f *flushErrorOnlyWriter) WriteHeader(code int)        { f.status = code }
func (f *flushErrorOnlyWriter) Write(p []byte) (int, error) { return f.buf.Write(p) }
func (f *flushErrorOnlyWriter) Flush()                      {}
func (f *flushErrorOnlyWriter) FlushError() error           { return http.ErrAbortHandler }

func TestHandleMessageWait_FlushErrorRollsBackClaim(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-wait-ferr"
	const sessID = "session-wait-ferr-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-fe", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-fe", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg: %v", err)
	}

	url := "/api/messages/wait?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&after_id=" + seed.ID + "&timeout_sec=1&limit=1"
	fw := &flushErrorOnlyWriter{}
	h.ServeHTTP(fw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx))

	// Write succeeded, FlushError failed -> claim MUST roll back cleanly.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on retry wait, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp coord.WaitMessagesResult
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal retry wait response: %v", err)
	}
	if resp.TimedOut || len(resp.Messages) != 1 || resp.Messages[0].ID != msg.ID {
		t.Fatalf("expected [%s] recoverable after FlushError failure, got %+v", msg.ID, resp)
	}
}

func TestHandleMessageStream_LiveOnlyUnblockedByPreConnectionClaim(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-preclaim"
	const sessID = "session-sse-preclaim-01"
	const repo = "tree-db/treedb-repo-mcp"

	preExisting, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-pc", ToAgentID: agentID, Repo: repo, Subject: "pre", Body: "pre",
	})
	if err != nil {
		t.Fatalf("SendMessage preExisting: %v", err)
	}
	claimed, handle, err := svc.ClaimMessageForSession(ctx, agentID, sessID, preExisting.ID, "sse")
	if err != nil || !claimed || handle == nil {
		t.Fatalf("ClaimMessageForSession preExisting: c=%v h=%v err=%v", claimed, handle, err)
	}
	defer handle.Rollback()

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false"
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for rw.flushCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw.flushCount() == 0 {
		t.Fatal("timed out waiting for SSE connected flush")
	}

	// Send live message while preExisting claim remains outstanding.
	live, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-pc", ToAgentID: agentID, Repo: repo, Subject: "live", Body: "live",
	})
	if err != nil {
		t.Fatalf("SendMessage live: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	<-done
	if len(got) != 1 || got[0] != live.ID {
		t.Fatalf("expected live-only stream to deliver [%s] despite pre-connection claim, got %v", live.ID, got)
	}
}

func TestHandleMessageStream_LiveOnlyClosesGapBetweenCursorAndSubscribe(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-gap"
	const sessID = "session-sse-gap-01"
	const repo = "tree-db/treedb-repo-mcp"

	// Pre-existing message strictly before cursor MUST NOT be replayed.
	if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-gap", ToAgentID: agentID, Repo: repo, Subject: "old", Body: "old",
	}); err != nil {
		t.Fatalf("SendMessage old: %v", err)
	}

	var gapMsg coord.MessageRecord
	var gapErr error
	h.beforeSSESubscribeFn = func(string) {
		// Persisted & published strictly between cursor capture and broker subscription.
		gapMsg, gapErr = svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-gap", ToAgentID: agentID, Repo: repo, Subject: "gap", Body: "gap",
		})
	}

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&deliver_unread=false"
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	<-done
	if gapErr != nil {
		t.Fatalf("SendMessage gap: %v", gapErr)
	}
	if len(got) != 1 || got[0] != gapMsg.ID {
		t.Fatalf("expected live-only stream to capture gap message [%s] with no subsequent traffic, got %v", gapMsg.ID, got)
	}
}

func TestHandleMessageStream_PassiveMCPSSEDoesNotMarkDelivered(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-passive-sse"
	const sessID = "session-passive-sse-01"
	const repo = "tree-db/treedb-repo-mcp"

	var gapMsg coord.MessageRecord
	var gapErr error
	h.beforeSSESubscribeFn = func(string) {
		gapMsg, gapErr = svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender-gap", ToAgentID: agentID, Repo: repo, Subject: "gap", Body: "gap",
		})
	}

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&transport=mcp-sse&deliver_unread=false"
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if gapErr != nil {
		t.Fatalf("SendMessage gap: %v", gapErr)
	}
	// Even if passive mcp-sse wrote the gap message, it MUST NOT mark it delivered.
	unreadOnly := true
	inbox, err := svc.Inbox(ctx, coord.InboxOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, UnreadOnly: &unreadOnly, UndeliveredOnly: true, Limit: 5,
	})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(inbox.Messages) != 1 || inbox.Messages[0].ID != gapMsg.ID || inbox.Messages[0].DeliveredCount != 0 {
		t.Fatalf("expected passive mcp-sse to leave gap message %s undelivered, got %+v", gapMsg.ID, inbox.Messages)
	}
}

func TestHandleMessageStream_BacklogWakeAfterSnapshotOverflow(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-sse-bwake"
	const sessID = "session-sse-bwake-01"
	const repo = "tree-db/treedb-repo-mcp"

	const chCap = 32
	var mu sync.Mutex
	header := make(http.Header)
	var buf strings.Builder
	sent32 := false
	sent33 := false
	var msg33 coord.MessageRecord
	var sendErr error

	rw := &dynamicFlushRW{
		headerFn:      func() http.Header { return header },
		writeHeaderFn: func(int) {},
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buf.Write(p)
		},
		flushFn: func() error {
			mu.Lock()
			raw := buf.String()
			doSend32 := !sent32 && strings.Contains(raw, "event: connected")
			if doSend32 {
				sent32 = true
			}
			doSend33 := sent32 && !sent33 && strings.Contains(raw, "event: message")
			if doSend33 {
				sent33 = true
			}
			mu.Unlock()
			if doSend32 {
				// Fill sub.Ch (cap=32) before initial runDrain("") snapshots the inbox.
				for i := 0; i < chCap; i++ {
					if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
						FromAgentID: "sender-bwake", ToAgentID: agentID, Repo: repo, Subject: "m", Body: "fill",
					}); err != nil {
						mu.Lock()
						if sendErr == nil {
							sendErr = err
						}
						mu.Unlock()
						return nil
					}
				}
			}
			if doSend33 {
				// Dropped because sub.Ch holds all 32 pre-snapshot messages; sets backlogPending + wakes BacklogWakeCh.
				m, err := svc.SendMessage(ctx, coord.SendMessageInput{
					FromAgentID: "sender-bwake", ToAgentID: agentID, Repo: repo, Subject: "m33", Body: "overflow",
				})
				mu.Lock()
				msg33 = m
				if sendErr == nil {
					sendErr = err
				}
				mu.Unlock()
			}
			return nil
		},
	}

	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	seenMsg33 := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return msg33.ID != "" && strings.Contains(buf.String(), "id: "+msg33.ID)
	}
	// Under -race CI shards running multiple heavy packages concurrently,
	// 32 synchronous SendMessage flushes (doSend32) + draining m1..m32 + m33
	// can exceed 4s even though BacklogWakeCh works (~0.4s idle). Use a 15s
	// bound and report stream progress if the test ever times out.
	start := time.Now()
	deadline := start.Add(15 * time.Second)
	for !seenMsg33() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got33 := seenMsg33()
	cancel()
	progress := func() string {
		mu.Lock()
		raw := buf.String()
		gotSent32, gotSent33, gotMsg33ID := sent32, sent33, msg33.ID
		mu.Unlock()
		return fmt.Sprintf("elapsed=%s connected=%v sent32=%v sent33=%v msg33=%s msgEvents=%d",
			time.Since(start), strings.Contains(raw, "event: connected"), gotSent32, gotSent33, gotMsg33ID, strings.Count(raw, "event: message"))
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for SSE exit (%s)", progress())
	}
	if sendErr != nil {
		t.Fatalf("SendMessage failed: %v", sendErr)
	}
	if !got33 {
		t.Fatalf(
			"expected 33rd overflow message %s to arrive via BacklogWakeCh without further traffic (%s)",
			msg33.ID, progress(),
		)
	}
}

func TestHandleMessageStream_PassiveMCPSSEReplaysAlreadyDeliveredMessage(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	const agentID = "agent-passive-indep"
	const sessID = "session-passive-indep-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender-indep", ToAgentID: agentID, Repo: repo, Subject: "once", Body: "deliver-to-passive-too",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Active consumer claims and commits delivery BEFORE passive mcp-sse drains.
	claimed, handle, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg.ID, "mcp-wait")
	if err != nil || !claimed {
		t.Fatalf("ClaimMessageForSession: claimed=%v err=%v", claimed, err)
	}
	handle.Commit()

	rw := &recordingFlushResponseWriter{}
	sseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	url := "/api/messages/stream?agent_id=" + agentID + "&session_id=" + sessID + "&repo=" + repo + "&transport=mcp-sse"
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, url, nil).WithContext(sseCtx)) }()

	deadline := time.Now().Add(2 * time.Second)
	for len(rw.ids()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rw.ids()
	cancel()
	<-done

	if len(got) != 1 || got[0] != msg.ID {
		t.Fatalf("expected passive mcp-sse to still emit already-delivered message [%s], got %v", msg.ID, got)
	}
}
