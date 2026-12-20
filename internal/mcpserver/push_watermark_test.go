package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestHandleMCPStream_AgentWideWatermarkSurvivesWrittenIDsWraparound(t *testing.T) {
	origCap := mcpSSEMaxWrittenIDs
	mcpSSEMaxWrittenIDs = 2
	defer func() { mcpSSEMaxWrittenIDs = origCap }()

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

	srv := NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-wm-wrap"
	const canonSess = "sess-wm-wrap-01"
	const mcpSess = "mcp_wm_wrap_01"

	// Older session-pinned message (must still be delivered after refinement).
	pinned, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "pinned-old", Body: "deliver-after-refine",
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
	pinned.RecipientIDKeys = append(pinned.RecipientIDKeys, "s:"+fmt.Sprintf("%x", []byte(canonSess))+":"+pinned.ID)
	pinRaw, err := jsoncodec.Marshal(pinned)
	if err != nil {
		t.Fatalf("marshal pinned: %v", err)
	}
	if _, err := doccodec.UpsertJSON(msgCol, []byte(pinned.ID), pinRaw); err != nil {
		t.Fatalf("UpsertJSON pinned: %v", err)
	}

	// Send 4 agent-wide messages (> mcpSSEMaxWrittenIDs=2) so writtenIDs wraps around.
	agentWideIDs := make(map[string]struct{}, 4)
	var agentWideOrder []string
	for i := 0; i < 4; i++ {
		time.Sleep(2 * time.Millisecond)
		m, sErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: fmt.Sprintf("aw-%d", i), Body: "once",
		})
		if sErr != nil {
			t.Fatalf("SendMessage aw-%d: %v", i, sErr)
		}
		agentWideIDs[m.ID] = struct{}{}
		agentWideOrder = append(agentWideOrder, m.ID)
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
		payload, _ := jsoncodec.Marshal(map[string]any{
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

	gotCh := make(chan string, 16)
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

	// Receive all 4 agent-wide messages (clearing writtenIDs on wraparound).
	for i := 0; i < 4; i++ {
		select {
		case id := <-gotCh:
			if id != agentWideOrder[i] {
				t.Fatalf("agent-wide[%d]: got %s want %s", i, id, agentWideOrder[i])
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for agent-wide[%d]", i)
		}
	}

	// Refine mcp_ transport session to canonical session:
	// - older session-pinned message MUST arrive
	// - none of the 4 already-emitted agent-wide messages may be replayed!
	postBind(canonSess)
	select {
	case id := <-gotCh:
		if _, dup := agentWideIDs[id]; dup {
			t.Fatalf("agent-wide message %s was replayed after writtenIDs wraparound during refinement", id)
		}
		if id != pinned.ID {
			t.Fatalf("expected older session-pinned msg %s after refinement, got %s", pinned.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for older session-pinned msg %s after refinement", pinned.ID)
	}
	select {
	case extra := <-gotCh:
		t.Fatalf("unexpected duplicate/extra message after refinement: %s", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestHandleMCPStream_RecipientWatermarkPreservesCanonicalSessionTargetOnRefine(t *testing.T) {
	origCap := mcpSSEMaxWrittenIDs
	mcpSSEMaxWrittenIDs = 2
	defer func() { mcpSSEMaxWrittenIDs = origCap }()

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

	srv := NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-rwm-wrap"
	const canonSess = "sess-rwm-wrap-01"
	const mcpSess = "mcp_rwm_wrap_01"

	// Older unpinned message addressed directly to canonSess (becomes eligible
	// only after mcpSess refines to canonSess; must NOT be suppressed by
	// agentID's watermark even after writtenIDs wraps around).
	sessTarget, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: canonSess, Repo: repo, Subject: "to-canon-sess", Body: "deliver-after-refine",
	})
	if err != nil {
		t.Fatalf("SendMessage sessTarget: %v", err)
	}

	// Send 4 newer unpinned messages addressed to agentID (> mcpSSEMaxWrittenIDs=2).
	agentWideIDs := make(map[string]struct{}, 4)
	var agentWideOrder []string
	for i := 0; i < 4; i++ {
		time.Sleep(2 * time.Millisecond)
		m, sErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: fmt.Sprintf("aw-%d", i), Body: "once",
		})
		if sErr != nil {
			t.Fatalf("SendMessage aw-%d: %v", i, sErr)
		}
		agentWideIDs[m.ID] = struct{}{}
		agentWideOrder = append(agentWideOrder, m.ID)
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
		payload, _ := jsoncodec.Marshal(map[string]any{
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

	gotCh := make(chan string, 16)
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

	for i := 0; i < 4; i++ {
		select {
		case id := <-gotCh:
			if id != agentWideOrder[i] {
				t.Fatalf("agent-wide[%d]: got %s want %s", i, id, agentWideOrder[i])
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for agent-wide[%d]", i)
		}
	}

	postBind(canonSess)
	select {
	case id := <-gotCh:
		if _, dup := agentWideIDs[id]; dup {
			t.Fatalf("agent-wide message %s was replayed after writtenIDs wraparound during refinement", id)
		}
		if id != sessTarget.ID {
			t.Fatalf("expected older canonSess-addressed msg %s after refinement, got %s", sessTarget.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for older canonSess-addressed msg %s after refinement", sessTarget.ID)
	}
	select {
	case extra := <-gotCh:
		t.Fatalf("unexpected duplicate/extra message after refinement: %s", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestHandleMCPStream_LiveOnlyDrainsPostCursorBeforeSubscribe(t *testing.T) {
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

	srv := NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-live-gap"

	// Historical message before connect cursor (must NOT be replayed).
	preMsg, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "pre", Body: "skip-me",
	})
	if err != nil {
		t.Fatalf("SendMessage pre: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	var once sync.Once
	var gapMsg coord.MessageRecord
	var gapErr error
	origHook := mcpSSEBeforeSubscribeFn
	mcpSSEBeforeSubscribeFn = func(cursor string) {
		once.Do(func() {
			if cursor < preMsg.ID {
				gapErr = fmt.Errorf("expected connect cursor %q >= preMsg %q", cursor, preMsg.ID)
				return
			}
			time.Sleep(2 * time.Millisecond)
			gapMsg, gapErr = coordSvc.SendMessage(ctx, coord.SendMessageInput{
				FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "gap", Body: "must-arrive",
			})
		})
	}
	defer func() { mcpSSEBeforeSubscribeFn = origHook }()

	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?deliver_unread=false&agent_id="+agentID+"&repo="+repo, nil)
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

	select {
	case id := <-gotCh:
		if gapErr != nil {
			t.Fatalf("before-subscribe hook failed: %v", gapErr)
		}
		if id == preMsg.ID {
			t.Fatalf("historical pre-connect msg %s was replayed on live-only stream", preMsg.ID)
		}
		if id != gapMsg.ID {
			t.Fatalf("got %s, want gap msg %s", id, gapMsg.ID)
		}
	case <-time.After(3 * time.Second):
		if gapErr != nil {
			t.Fatalf("before-subscribe hook failed: %v", gapErr)
		}
		t.Fatalf("timed out waiting for post-cursor gap msg %s on live-only stream", gapMsg.ID)
	}
	select {
	case extra := <-gotCh:
		t.Fatalf("unexpected extra message on live-only stream: %s", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestHandleMCPStream_DrainBacklogFiltersSupersededAgentOnSameSession(t *testing.T) {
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

	srv := NewMemoryOnlyWithCoord(memStore, memory.NewService(memStore), coordSvc)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentA = "agent-sup-a"
	const agentB = "agent-sup-b"
	const canonSess = "sess-sup-same-01"
	const mcpSess = "mcp_sup_same_01"

	postBind := func(aid string) {
		t.Helper()
		payload, _ := jsoncodec.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "agent_activity",
				"arguments": map[string]any{
					"agent_id":   aid,
					"session_id": canonSess,
					"heartbeat":  true,
					"repo":       repo,
					"status":     "working",
					"summary":    "Bind " + aid,
				},
			},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", mcpSess)
		req.Header.Set("X-Agent-Id", aid)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST bind %s: %v", aid, err)
		}
		_ = resp.Body.Close()
	}

	// Start connected as agentA on canonSess with no prior messages.
	postBind(agentA)
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp?deliver_unread=false&repo="+repo, nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", mcpSess)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	gotCh := make(chan string, 64)
	connCh := make(chan struct{}, 1)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, ": connected") {
				select {
				case connCh <- struct{}{}:
				default:
				}
			}
			if strings.HasPrefix(line, "id: ") {
				gotCh <- strings.TrimPrefix(line, "id: ")
			}
		}
		close(gotCh)
	}()
	select {
	case <-connCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE connected")
	}

	// Rebind the same canonical session from agentA -> agentB, then persist
	// 52 superseded messages addressed to agentA (more than 1 pageLimit=50 page)
	// followed by 1 message addressed to agentB.
	superseded := make(map[string]struct{}, 52)
	postBind(agentB)
	for i := 0; i < 52; i++ {
		m, sErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentA, Repo: repo, Subject: fmt.Sprintf("sup-%d", i), Body: "skip",
		})
		if sErr != nil {
			t.Fatalf("SendMessage sup-%d: %v", i, sErr)
		}
		superseded[m.ID] = struct{}{}
	}
	wantB, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentB, Repo: repo, Subject: "for-b", Body: "deliver",
	})
	if err != nil {
		t.Fatalf("SendMessage wantB: %v", err)
	}

	select {
	case id := <-gotCh:
		if _, isSup := superseded[id]; isSup {
			t.Fatalf("superseded agentA message %s leaked during same-session rebind to agentB", id)
		}
		if id != wantB.ID {
			t.Fatalf("got %s, want agentB message %s", id, wantB.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for agentB message %s past 52 superseded messages", wantB.ID)
	}
	select {
	case extra := <-gotCh:
		t.Fatalf("unexpected extra/superseded message %s", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestLiveOnlyRebindWakesBacklogAfterDiscardingBufferedMessage(t *testing.T) {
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

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-lo-rebind"
	const mcpSess = "mcp_lo_rebind_01"
	const canonSess = "sess-lo-rebind-01"

	deliverUnread := false
	sub, unsub, err := coordSvc.SubscribeSessionWithOptions(coord.SubscribeSessionOptions{
		MCPSessionID:  mcpSess,
		AgentID:       agentID,
		Transport:     "mcp-sse",
		SessionID:     mcpSess,
		Repo:          repo,
		DeliverUnread: &deliverUnread,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}
	defer unsub()

	postMsg, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "post", Body: "must-recover",
	})
	if err != nil {
		t.Fatalf("SendMessage post: %v", err)
	}
	// Refine mcpSess -> canonSess BEFORE the consumer reads postMsg from sub.Ch.
	coordSvc.RebindSessionPushVersioned(ctx, mcpSess, agentID, canonSess, "", repo, 1)

	// sub.Ch was drained on session change, so BacklogWakeCh + backlogPending MUST be set.
	select {
	case <-sub.BacklogWakeCh():
	case <-time.After(1 * time.Second):
		t.Fatalf("expected BacklogWakeCh signalled on live-only session refinement for %s", postMsg.ID)
	}
	if !sub.TakeBacklogPending() {
		t.Fatalf("expected backlogPending=true on live-only session refinement for %s", postMsg.ID)
	}
}
