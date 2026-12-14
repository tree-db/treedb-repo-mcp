package coord

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func TestPushBrokerLiveDeliveryAndWait(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()

	// Subscribe agent-live via SSE transport.
	sub, unsub, err := svc.SubscribeMessages("Agent-Live", "sse", "sess-live", "host185", "snissn/gomap")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	// Verify agent-live appears as online + push_connected in ListActiveAgents.
	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if sum.OnlineCount != 1 || sum.PushConnectedCount != 1 || len(agents) != 1 {
		t.Fatalf("expected 1 online push-connected agent, got sum=%+v agents=%+v", sum, agents)
	}
	if !agents[0].PushConnected || agents[0].DeliveryChannel != "live_push" || agents[0].State != "online" {
		t.Fatalf("unexpected agent summary: %+v", agents[0])
	}

	// Owner sends a direct message to mixed-case agent-live -> should push immediately.
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-live",
		Repo:        "snissn/gomap",
		Priority:    "urgent",
		Subject:     "Pause rebase",
		Body:        "Wait for PR #6053 to finish CI first.",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if msg.DeliveryMode != "live_push" || msg.PushedLiveCount != 1 {
		t.Fatalf("expected live_push delivery_mode & count=1, got mode=%q count=%d to=%v", msg.DeliveryMode, msg.PushedLiveCount, msg.PushedLiveTo)
	}

	select {
	case got := <-sub.Ch:
		if got.ID != msg.ID || got.Body != msg.Body {
			t.Fatalf("unexpected pushed message: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for live pushed message")
	}

	// Test WaitForMessages blocking long-poll for a second agent.
	waitDone := make(chan WaitMessagesResult, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:       "agent-waiter",
			Repo:          "snissn/gomap",
			Timeout:       5 * time.Second,
			MarkDelivered: true,
		})
		if wErr != nil {
			t.Errorf("WaitForMessages: %v", wErr)
		}
		waitDone <- res
	}()

	// Wait briefly until waiter registers its subscription.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(svc.broker.LiveTargetsFor("agent-waiter", "owner", "snissn/gomap", false)) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Broadcast from owner should wake agent-waiter immediately.
	bcast, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "*",
		Repo:        "snissn/gomap",
		Body:        "All hands: deploy complete.",
	})
	if err != nil {
		t.Fatalf("SendMessage broadcast: %v", err)
	}

	select {
	case res := <-waitDone:
		if !res.Pushed || len(res.Messages) != 1 || res.Messages[0].ID != bcast.ID {
			t.Fatalf("unexpected wait result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for long-poll push")
	}
}

func TestPiggybackPushFastPathAndDedup(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()

	// No messages yet -> empty piggyback.
	if got := svc.PopPiggybackMessages(ctx, "agent-mcp", 5); len(got) != 0 {
		t.Fatalf("expected 0 piggyback messages initially, got %d", len(got))
	}

	// Second call hits O(1) sequence fast path (zero additional TreeDB index lookups).
	before := svc.IndexStats().IndexedQueries
	if got := svc.PopPiggybackMessages(ctx, "agent-mcp", 5); len(got) != 0 {
		t.Fatalf("expected 0 piggyback messages on fast path, got %d", len(got))
	}
	after := svc.IndexStats().IndexedQueries
	if after != before {
		t.Fatalf("expected O(1) fast path without TreeDB queries (before=%d after=%d)", before, after)
	}

	// Owner sends a message while agent-mcp is not SSE-connected -> queued.
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "Agent-MCP",
		Body:        "Please verify benchmark numbers before merging.",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if msg.DeliveryMode != "queued" {
		t.Fatalf("expected queued delivery mode, got %q", msg.DeliveryMode)
	}

	// Next MCP tool call pops piggyback message once and marks delivered.
	got := svc.PopPiggybackMessages(ctx, "agent-mcp", 5)
	if len(got) != 1 || got[0].ID != msg.ID {
		t.Fatalf("expected 1 piggyback message %s, got %+v", msg.ID, got)
	}

	// Subsequent call should NOT re-deliver the same message.
	if again := svc.PopPiggybackMessages(ctx, "agent-mcp", 5); len(again) != 0 {
		t.Fatalf("expected 0 duplicate piggyback messages, got %+v", again)
	}

	// Message remains unread in inbox until acked, and reflects piggyback delivery.
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-mcp"})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if inbox.UnreadCount != 1 || len(inbox.Messages) != 1 {
		t.Fatalf("expected 1 unread message after piggyback, got %+v", inbox)
	}
	if inbox.Messages[0].DeliveryMode != "piggyback" || inbox.Messages[0].DeliveredCount != 1 {
		t.Fatalf("expected delivery_mode=piggyback & delivered_count=1, got %+v", inbox.Messages[0])
	}
}

func TestActiveAgentsUnifiedPresenceIndexed(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID: "codex-185",
		Host:    "host185",
		Repo:    "snissn/gomap",
		Branch:  "feat/schema",
		TaskRef: "PR#6053",
		Status:  "working",
		Summary: "Running schema advisor",
		Client:  "codex",
	}); err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}

	// Filter by repo via TreeDB repo_lower index.
	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{
		Repo:      "snissn/gomap",
		SinceUnix: now.Add(-1 * time.Hour).Unix(),
	})
	if len(agents) != 1 || agents[0].AgentID != "codex-185" || sum.OnlineCount != 1 {
		t.Fatalf("unexpected active agents: sum=%+v agents=%+v", sum, agents)
	}
	if stats := svc.IndexStats(); stats.PerIndexHits["agent_presence.repo_lower"] == 0 || stats.PerIndexHits["agent_presence.last_seen_at"] == 0 {
		t.Fatalf("expected agent_presence secondary/range index hits, got %+v", stats.PerIndexHits)
	}
}

func TestPresenceAndPiggyCachesAreStrictlyBounded(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	for i := 0; i < maxPresenceCacheEntries+40; i++ {
		now = now.Add(time.Second)
		svc.TouchPresencePassive(TouchPresenceInput{
			AgentID: "ephemeral-agent-" + string(rune('a'+i%26)) + "-" + time.Duration(i).String(),
			Repo:    "snissn/gomap",
			Status:  "working",
		})
	}
	svc.presence.cacheMu.Lock()
	cacheLen := len(svc.presence.cache)
	svc.presence.cacheMu.Unlock()
	if cacheLen > maxPresenceCacheEntries {
		t.Fatalf("presence cache exceeded cap: got %d > %d", cacheLen, maxPresenceCacheEntries)
	}

	for i := 0; i < maxPiggySeqEntries+40; i++ {
		svc.PopPiggybackMessages(ctx, "caller-"+time.Duration(i).String(), 5)
	}
	svc.presence.piggyMu.Lock()
	piggyLen := len(svc.presence.piggyLastSeq)
	svc.presence.piggyMu.Unlock()
	if piggyLen > maxPiggySeqEntries {
		t.Fatalf("piggyLastSeq cache exceeded cap: got %d > %d", piggyLen, maxPiggySeqEntries)
	}
}

func TestFullSubscriberChannelAndRepoMismatchDoNotFalselyMarkDelivered(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	sub, unsub, err := svc.SubscribeMessages("agent-slow", "sse", "sess-1", "host1", "snissn/gomap")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	// 1. Message for a DIFFERENT repo must NOT be pushed to snissn/gomap subscriber or marked delivered.
	otherRepoMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-slow",
		Repo:        "snissn/physics",
		Body:        "Other repo notice",
	})
	if err != nil {
		t.Fatalf("SendMessage other repo: %v", err)
	}
	if otherRepoMsg.DeliveryMode != "queued" || otherRepoMsg.PushedLiveCount != 0 {
		t.Fatalf("expected queued/0 for repo mismatch, got mode=%q count=%d", otherRepoMsg.DeliveryMode, otherRepoMsg.PushedLiveCount)
	}

	// 2. Fill the 32-slot subscriber channel without reading it.
	for i := 0; i < cap(sub.Ch); i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   "agent-slow",
			Repo:        "snissn/gomap",
			Body:        "fill message",
		})
		if err != nil {
			t.Fatalf("fill send %d: %v", i, err)
		}
		if m.DeliveryMode != "live_push" {
			t.Fatalf("expected live_push while buffer has room (i=%d), got %q", i, m.DeliveryMode)
		}
	}

	// 3. The 33rd message cannot fit in sub.Ch -> must stay queued and be recovered by piggyback.
	overflowMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-slow",
		Repo:        "snissn/gomap",
		Body:        "overflow message must not be lost",
	})
	if err != nil {
		t.Fatalf("overflow send: %v", err)
	}
	if overflowMsg.DeliveryMode != "queued" || overflowMsg.PushedLiveCount != 0 {
		t.Fatalf("expected queued/0 when subscriber channel full, got mode=%q count=%d", overflowMsg.DeliveryMode, overflowMsg.PushedLiveCount)
	}

	got := svc.PopPiggybackMessages(ctx, "agent-slow", 10)
	foundOverflow, foundOtherRepo := false, false
	for _, m := range got {
		if m.ID == overflowMsg.ID {
			foundOverflow = true
		}
		if m.ID == otherRepoMsg.ID {
			foundOtherRepo = true
		}
	}
	if !foundOverflow || !foundOtherRepo {
		t.Fatalf("expected piggyback to recover overflow (%v) and other-repo (%v) messages, got %d msgs", foundOverflow, foundOtherRepo, len(got))
	}
}

func TestPiggybackDoesNotStrandOlderUndeliveredBeyond25(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	const total = 35
	sentIDs := make(map[string]bool, total)
	for i := 0; i < total; i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   "agent-burst",
			Body:        "burst message",
		})
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		sentIDs[m.ID] = true
	}

	seen := make(map[string]bool, total)
	for round := 0; round < 12; round++ {
		batch := svc.PopPiggybackMessages(ctx, "agent-burst", 5)
		if len(batch) == 0 {
			break
		}
		for _, m := range batch {
			if seen[m.ID] {
				t.Fatalf("duplicate piggyback delivery for %s", m.ID)
			}
			seen[m.ID] = true
		}
	}
	if len(seen) != total {
		t.Fatalf("expected all %d undelivered unread messages to be delivered across piggyback batches without stranding, got %d", total, len(seen))
	}
}

func TestTurnStartEndAndSSEDisconnectTransitions(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	now := time.Date(2026, 12, 2, 16, 30, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	// 1. Turn start (working) -> immediately active.
	if _, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:   "agy-worker",
		SessionID: "sess-1",
		Repo:      "snissn/gomap",
		Status:    "working",
		Summary:   "Starting PR implementation",
	}); err != nil {
		t.Fatalf("RecordTurn start: %v", err)
	}
	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if len(agents) != 1 || !agents[0].IsActive || sum.ActiveTotalCount != 1 || sum.InactiveCount != 0 {
		t.Fatalf("expected active agent on turn start, got sum=%+v agents=%+v", sum, agents)
	}

	// 2. Turn end (done) 5 seconds later -> immediately inactive (not stuck active for 15m).
	now = now.Add(5 * time.Second)
	if _, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:   "agy-worker",
		SessionID: "sess-1",
		Repo:      "snissn/gomap",
		Status:    "done",
		Summary:   "Merged PR and deployed",
	}); err != nil {
		t.Fatalf("RecordTurn end: %v", err)
	}
	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if len(agents) != 1 || agents[0].IsActive || agents[0].State != "inactive" || sum.ActiveTotalCount != 0 || sum.InactiveCount != 1 {
		t.Fatalf("expected inactive agent immediately on turn end, got sum=%+v agents=%+v", sum, agents)
	}

	// 3. SSE watch connect -> active+push_connected; disconnect -> immediately inactive/offline.
	_, unsub, err := svc.SubscribeMessages("watch-probe", "watch", "", "host185", "snissn/gomap")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{State: "active_only"})
	if len(agents) != 1 || agents[0].AgentID != "watch-probe" || !agents[0].IsActive || sum.ActiveTotalCount != 1 {
		t.Fatalf("expected watch-probe active while connected, got sum=%+v agents=%+v", sum, agents)
	}

	unsub()
	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if sum.ActiveTotalCount != 0 || sum.InactiveCount != 2 {
		t.Fatalf("expected 0 active and 2 inactive immediately after SSE disconnect, got sum=%+v agents=%+v", sum, agents)
	}
}

func TestSessionBoundSubscribeZeroGhostRowsAndDynamicRebind(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	const mcpSess = "mcp_sess_unbound_001"

	// 1. Subscribe unbound GET /mcp stream (agentID == "") -> zero ghost rows.
	sub, unsub, err := svc.SubscribeSessionMessages(mcpSess, "", "mcp-sse", mcpSess, "host185", "snissn/gomap")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages: %v", err)
	}
	if svc.broker.SessionStreamCount(mcpSess) != 1 {
		t.Fatalf("expected SessionStreamCount=1, got %d", svc.broker.SessionStreamCount(mcpSess))
	}
	if snaps := svc.broker.Snapshot(); len(snaps) != 0 {
		t.Fatalf("expected zero broker snapshots for unbound session stream, got %+v", snaps)
	}
	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if len(agents) != 0 || sum.TotalCount != 0 {
		t.Fatalf("expected zero ghost rows in ListActiveAgents while unbound, got sum=%+v agents=%+v", sum, agents)
	}

	// 2. Pre-send message to codex-stream BEFORE rebind -> queued.
	pendingMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "codex-stream",
		Repo:        "snissn/gomap",
		Priority:    "high",
		Body:        "Pending before rebind",
	})
	if err != nil {
		t.Fatalf("SendMessage pending: %v", err)
	}
	if pendingMsg.DeliveryMode != "queued" || pendingMsg.PushedLiveCount != 0 {
		t.Fatalf("expected queued before rebind, got mode=%q count=%d", pendingMsg.DeliveryMode, pendingMsg.PushedLiveCount)
	}

	// 3. Dynamically rebind mcpSess -> codex-stream -> presence online + catch-up replay onto sub.Ch.
	svc.RebindSessionPush(ctx, mcpSess, "codex-stream", mcpSess, "host185", "")
	if svc.broker.StreamCount("codex-stream") != 1 {
		t.Fatalf("expected StreamCount(codex-stream)=1 after rebind, got %d", svc.broker.StreamCount("codex-stream"))
	}
	select {
	case got := <-sub.Ch:
		if got.ID != pendingMsg.ID || got.Body != pendingMsg.Body {
			t.Fatalf("unexpected catch-up message after rebind: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for catch-up replay after RebindSessionPush")
	}

	// Calling RebindSessionPush again with the same identity is idempotent (no duplicate catch-up).
	svc.RebindSessionPush(ctx, mcpSess, "codex-stream", mcpSess, "host185", "")
	select {
	case dup := <-sub.Ch:
		t.Fatalf("unexpected duplicate message on idempotent RebindSessionPush: %+v", dup)
	case <-time.After(40 * time.Millisecond):
	}

	agents, _ = svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if len(agents) != 1 || agents[0].AgentID != "codex-stream" || !agents[0].PushConnected || !agents[0].IsActive {
		t.Fatalf("expected codex-stream push_connected & active after rebind, got %+v", agents)
	}

	// 4. Send a second live message -> arrives live_push on the same stream.
	liveMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "codex-stream",
		Repo:        "snissn/gomap",
		Body:        "Live after rebind",
	})
	if err != nil {
		t.Fatalf("SendMessage live: %v", err)
	}
	if liveMsg.DeliveryMode != "live_push" || liveMsg.PushedLiveCount != 1 {
		t.Fatalf("expected live_push after rebind, got mode=%q count=%d", liveMsg.DeliveryMode, liveMsg.PushedLiveCount)
	}
	select {
	case got := <-sub.Ch:
		if got.ID != liveMsg.ID {
			t.Fatalf("expected live message %s, got %+v", liveMsg.ID, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live message after rebind")
	}

	// 5. Rebinding to a new agent moves the stream cleanly from old byAgent bucket to new bucket.
	svc.RebindSessionPush(ctx, mcpSess, "codex-stream-v2", mcpSess, "host185", "")
	if svc.broker.StreamCount("codex-stream") != 0 || svc.broker.StreamCount("codex-stream-v2") != 1 {
		t.Fatalf("expected stream moved to codex-stream-v2, got old=%d new=%d",
			svc.broker.StreamCount("codex-stream"), svc.broker.StreamCount("codex-stream-v2"))
	}

	// 6. Unsubscribe cleans BOTH byAgent (using final rebound agent) AND bySession, and marks offline.
	unsub()
	if svc.broker.StreamCount("codex-stream-v2") != 0 || svc.broker.SessionStreamCount(mcpSess) != 0 {
		t.Fatalf("expected both byAgent and bySession empty after unsub, got agent=%d session=%d",
			svc.broker.StreamCount("codex-stream-v2"), svc.broker.SessionStreamCount(mcpSess))
	}
	agents, _ = svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	var foundV2 *AgentSummary
	for i := range agents {
		if agents[i].AgentID == "codex-stream-v2" {
			foundV2 = &agents[i]
			break
		}
		for _, al := range agents[i].AliasIDs {
			if al == "codex-stream-v2" {
				foundV2 = &agents[i]
				break
			}
		}
	}
	if foundV2 == nil || foundV2.PushConnected || foundV2.IsActive || foundV2.Status != "offline" {
		t.Fatalf("expected codex-stream-v2 offline and inactive after unsub, got %+v (all=%+v)", foundV2, agents)
	}
}

func TestSessionRebindAndUnsubscribeConcurrentRace(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	const workers = 16
	for i := 0; i < workers; i++ {
		_, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   fmt.Sprintf("race-agent-%d", i),
			Body:        "queued catch-up payload",
		})
		if err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		i := i
		mcpSess := fmt.Sprintf("mcp_race_%02d", i)
		aid := fmt.Sprintf("race-agent-%d", i)
		sub, unsub, err := svc.SubscribeSessionMessages(mcpSess, "", "mcp-sse", mcpSess, "host1", "")
		if err != nil {
			t.Fatalf("SubscribeSessionMessages %d: %v", i, err)
		}
		wg.Add(3)
		go func() {
			defer wg.Done()
			for range sub.Ch {
			}
		}()
		go func() {
			defer wg.Done()
			svc.RebindSessionPush(ctx, mcpSess, aid, mcpSess, "host1", "")
			_, _ = svc.SendMessage(ctx, SendMessageInput{
				FromAgentID: "owner",
				ToAgentID:   aid,
				Body:        "live race msg",
			})
			_ = svc.broker.Snapshot()
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i%5) * time.Millisecond)
			unsub()
		}()
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		mcpSess := fmt.Sprintf("mcp_race_%02d", i)
		aid := fmt.Sprintf("race-agent-%d", i)
		if got := svc.broker.StreamCount(aid); got != 0 {
			t.Fatalf("leaked byAgent subscription for %s: %d", aid, got)
		}
		if got := svc.broker.SessionStreamCount(mcpSess); got != 0 {
			t.Fatalf("leaked bySession subscription for %s: %d", mcpSess, got)
		}
	}
}

func TestTryDeliverToSubscriptionRejectsStaleBindGen(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	const mcpSess = "mcp_bindgen_001"
	sub, unsub, err := svc.SubscribeSessionMessages(mcpSess, "", "mcp-sse", mcpSess, "host1", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages: %v", err)
	}
	defer unsub()

	// Rebind 1: unbound -> agent-a (BindGen becomes 1).
	r1 := svc.broker.RebindSession(mcpSess, "agent-a", mcpSess, "host1", "")
	if len(r1) != 1 || r1[0].BindGen != 1 || r1[0].AgentLower != "agent-a" {
		t.Fatalf("expected BindGen=1 for agent-a, got %+v", r1)
	}

	// Rebind 2 (concurrent rebind): agent-a -> agent-b (BindGen becomes 2).
	r2 := svc.broker.RebindSession(mcpSess, "agent-b", mcpSess, "host1", "")
	if len(r2) != 1 || r2[0].BindGen != 2 || r2[0].AgentLower != "agent-b" {
		t.Fatalf("expected BindGen=2 for agent-b, got %+v", r2)
	}

	// Stale catch-up from Rebind 1 (expectedBindGen=1) MUST be rejected and NOT enqueued.
	if ok := svc.broker.TryDeliverToSubscription(
		r1[0].MCPSessionLower,
		r1[0].AgentLower,
		r1[0].ID,
		r1[0].BindGen,
		MessageRecord{ID: "msg_stale_a", Body: "for agent-a only"},
	); ok {
		t.Fatal("expected TryDeliverToSubscription to reject stale BindGen=1 after rebind to BindGen=2")
	}
	// Mismatched agentLower with current BindGen MUST also be rejected.
	if ok := svc.broker.TryDeliverToSubscription(
		r2[0].MCPSessionLower,
		"agent-a",
		r2[0].ID,
		r2[0].BindGen,
		MessageRecord{ID: "msg_wrong_agent", Body: "wrong agent"},
	); ok {
		t.Fatal("expected TryDeliverToSubscription to reject mismatched agentLower")
	}
	select {
	case leaked := <-sub.Ch:
		t.Fatalf("stale/mismatched message leaked onto rebound sub.Ch: %+v", leaked)
	default:
	}

	// Current BindGen=2 + agent-b succeeds and delivers onto sub.Ch.
	if ok := svc.broker.TryDeliverToSubscription(
		r2[0].MCPSessionLower,
		r2[0].AgentLower,
		r2[0].ID,
		r2[0].BindGen,
		MessageRecord{ID: "msg_fresh_b", Body: "for agent-b"},
	); !ok {
		t.Fatal("expected TryDeliverToSubscription with matching BindGen=2 to succeed")
	}
	select {
	case got := <-sub.Ch:
		if got.ID != "msg_fresh_b" {
			t.Fatalf("expected msg_fresh_b, got %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out reading msg_fresh_b from sub.Ch")
	}
}

func TestRebindSessionPushVersionedRejectsOutOfOrderBindSeq(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	const mcpSess = "mcp_order_001"

	// Seed an unread message for agent-older before rebind.
	olderMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-older",
		Body:        "stale mail for agent-older",
	})
	if err != nil {
		t.Fatalf("SendMessage older: %v", err)
	}

	sub, unsub, err := svc.SubscribeSessionMessages(mcpSess, "", "mcp-sse", mcpSess, "host1", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages: %v", err)
	}
	defer unsub()

	// Newer binding (bindSeq=2 -> agent-newer) arrives at broker first.
	svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-newer", mcpSess, "host1", "", 2)
	if svc.broker.StreamCount("agent-newer") != 1 || svc.broker.StreamCount("agent-older") != 0 {
		t.Fatalf("expected stream bound to agent-newer at bindSeq=2, got newer=%d older=%d",
			svc.broker.StreamCount("agent-newer"), svc.broker.StreamCount("agent-older"))
	}

	// Out-of-order older binding (bindSeq=1 -> agent-older) arrives late -> MUST be rejected!
	svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-older", mcpSess, "host1", "", 1)
	if svc.broker.StreamCount("agent-newer") != 1 || svc.broker.StreamCount("agent-older") != 0 {
		t.Fatalf("stale bindSeq=1 clobbered bindSeq=2: newer=%d older=%d",
			svc.broker.StreamCount("agent-newer"), svc.broker.StreamCount("agent-older"))
	}
	select {
	case leaked := <-sub.Ch:
		t.Fatalf("stale bindSeq=1 replayed agent-older mail onto agent-newer stream: %+v", leaked)
	case <-time.After(50 * time.Millisecond):
	}
	olderInbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-older"})
	if err != nil || len(olderInbox.Messages) != 1 || olderInbox.Messages[0].ID != olderMsg.ID || olderInbox.Messages[0].DeliveredCount != 0 {
		t.Fatalf("stale bindSeq=1 should leave olderMsg undelivered, got err=%v inbox=%+v", err, olderInbox)
	}

	// Live message to agent-newer still pushes onto sub.Ch.
	newerLive, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-newer",
		Body:        "live for agent-newer",
	})
	if err != nil {
		t.Fatalf("SendMessage newer: %v", err)
	}
	select {
	case got := <-sub.Ch:
		if got.ID != newerLive.ID {
			t.Fatalf("expected %s, got %+v", newerLive.ID, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live message to agent-newer")
	}

	// Strictly newer bindSeq=3 -> agent-newest IS accepted.
	svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-newest", mcpSess, "host1", "", 3)
	if svc.broker.StreamCount("agent-newest") != 1 || svc.broker.StreamCount("agent-newer") != 0 {
		t.Fatalf("expected bindSeq=3 to rebind to agent-newest, got newest=%d newer=%d",
			svc.broker.StreamCount("agent-newest"), svc.broker.StreamCount("agent-newer"))
	}
}

func TestSubscriptionMatchesBindGen(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	const mcpSess = "mcp_matchgen_001"
	sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		MCPSessionID:  mcpSess,
		AgentID:       "agent-init",
		Transport:     "mcp-sse",
		SessionID:     mcpSess,
		Host:          "host1",
		ServerBindSeq: 1,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}

	// Initially matches BindGen=0 for agent-init, rejects wrong agent or BindGen=1.
	if !svc.SubscriptionMatchesBindGen(mcpSess, "agent-init", sub.ID, 0) {
		t.Fatal("expected SubscriptionMatchesBindGen=true for agent-init at BindGen=0 before rebind")
	}
	if svc.SubscriptionMatchesBindGen(mcpSess, "agent-other", sub.ID, 0) {
		t.Fatal("expected SubscriptionMatchesBindGen=false for mismatched agent")
	}
	if svc.SubscriptionMatchesBindGen(mcpSess, "agent-init", sub.ID, 1) {
		t.Fatal("expected SubscriptionMatchesBindGen=false for future BindGen=1")
	}

	// Immediately after RebindSessionVersioned -> BindGen increments to 1, so BindGen=0 returns false!
	rebound := svc.broker.RebindSessionVersioned(mcpSess, "agent-rebound", mcpSess, "host1", "", 2)
	if len(rebound) != 1 || rebound[0].BindGen != 1 {
		t.Fatalf("expected rebound BindGen=1, got %+v", rebound)
	}
	if svc.SubscriptionMatchesBindGen(mcpSess, "agent-init", sub.ID, 0) {
		t.Fatal("expected SubscriptionMatchesBindGen=false for old agent-init at BindGen=0 after rebind")
	}
	if !svc.SubscriptionMatchesBindGen(mcpSess, "agent-rebound", sub.ID, 1) {
		t.Fatal("expected SubscriptionMatchesBindGen=true for agent-rebound at BindGen=1")
	}

	// After unsub(), SubscriptionMatchesBindGen returns false.
	unsub()
	if svc.SubscriptionMatchesBindGen(mcpSess, "agent-rebound", sub.ID, 1) {
		t.Fatal("expected SubscriptionMatchesBindGen=false after unsub")
	}
}

func TestRebindDrainsBufferedMessagesAndFiltersPoppedStaleMail(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	const mcpSess = "mcp_drain_001"

	sub, unsub, err := svc.SubscribeSessionMessages(mcpSess, "", "mcp-sse", mcpSess, "host1", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages: %v", err)
	}
	defer unsub()

	// 1. Bind stream to agent-a and send a live message that stays buffered on sub.Ch.
	svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-a", mcpSess, "host1", "", 1)
	msgForA, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-a",
		Body:        "buffered mail for agent-a",
	})
	if err != nil {
		t.Fatalf("SendMessage for agent-a: %v", err)
	}
	if len(sub.Ch) != 1 {
		t.Fatalf("expected 1 buffered message for agent-a on sub.Ch before rebind, got %d", len(sub.Ch))
	}
	if !svc.SubscriptionAcceptsMessage(mcpSess, "", sub.ID, msgForA) {
		t.Fatal("expected SubscriptionAcceptsMessage=true for agent-a while bound to agent-a")
	}

	// 2. Rebind the stream to agent-b -> must drain agent-a's buffered message from sub.Ch!
	rebound := svc.broker.RebindSessionVersioned(mcpSess, "agent-b", mcpSess, "host1", "", 2)
	if len(rebound) != 1 || rebound[0].AgentLower != "agent-b" {
		t.Fatalf("expected rebound to agent-b, got %+v", rebound)
	}
	if got := len(sub.Ch); got != 0 {
		t.Fatalf("expected sub.Ch drained to 0 after rebinding agent-a -> agent-b, got %d", got)
	}

	// 3. Even if msgForA had been popped right before rebind, SubscriptionAcceptsMessage
	//    rejects msgForA and accepts msgForB!
	if svc.SubscriptionAcceptsMessage(mcpSess, "", sub.ID, msgForA) {
		t.Fatal("expected SubscriptionAcceptsMessage=false for superseded agent-a message after rebind to agent-b")
	}
	msgForB := MessageRecord{
		ID:          "msg_for_b",
		FromAgentID: "owner",
		ToAgentID:   "agent-b",
		Body:        "fresh mail for agent-b",
	}
	if !svc.SubscriptionAcceptsMessage(mcpSess, "", sub.ID, msgForB) {
		t.Fatal("expected SubscriptionAcceptsMessage=true for agent-b message after rebind to agent-b")
	}

	// 4. Also verify RebindSessionPushVersioned (which persists presence for agent-b on mcpSess)
	//    still rejects msgForA via superseded tracking and accepts live mail for agent-b.
	svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-b", mcpSess, "host1", "", 3)
	if svc.SubscriptionAcceptsMessage(mcpSess, "", sub.ID, msgForA) {
		t.Fatal("expected SubscriptionAcceptsMessage=false for superseded agent-a even after agent-b presence persisted on same mcpSess")
	}
	liveForB, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-b",
		Body:        "live for agent-b",
	})
	if err != nil {
		t.Fatalf("SendMessage for agent-b: %v", err)
	}
	select {
	case got := <-sub.Ch:
		if got.ID != liveForB.ID || !svc.SubscriptionAcceptsMessage(mcpSess, "", sub.ID, got) {
			t.Fatalf("expected accepted live message for agent-b (%s), got %+v", liveForB.ID, got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for agent-b live message")
	}
}

func TestNormalizePresenceTokens(t *testing.T) {
	tests := []struct {
		name         string
		inInput      int64
		inCacheRead  int64
		inOutput     int64
		inTotal      int64
		wantInput    int64
		wantUncached int64
		wantTotal    int64
		wantPct      float64
	}{
		{
			name:         "disjoint AGY agy-09647585 shape",
			inInput:      23_400_000,
			inCacheRead:  871_400_000,
			inOutput:     2_300_000,
			inTotal:      25_700_000,
			wantInput:    894_800_000,
			wantUncached: 23_400_000,
			wantTotal:    897_100_000,
			wantPct:      97.4,
		},
		{
			name:         "inclusive Codex/Claude hook shape",
			inInput:      50_000,
			inCacheRead:  37_000,
			inOutput:     600,
			inTotal:      0,
			wantInput:    50_000,
			wantUncached: 13_000,
			wantTotal:    50_600,
			wantPct:      74.0,
		},
		{
			name:         "zero uncached (100% cache hit)",
			inInput:      50_000,
			inCacheRead:  50_000,
			inOutput:     200,
			inTotal:      0,
			wantInput:    50_000,
			wantUncached: 0,
			wantTotal:    50_200,
			wantPct:      100.0,
		},
		{
			name:         "zero input tokens",
			inInput:      0,
			inCacheRead:  0,
			inOutput:     150,
			inTotal:      0,
			wantInput:    0,
			wantUncached: 0,
			wantTotal:    150,
			wantPct:      0,
		},
		{
			name:         "negative inputs clamped to zero",
			inInput:      -100,
			inCacheRead:  -50,
			inOutput:     -20,
			inTotal:      -10,
			wantInput:    0,
			wantUncached: 0,
			wantTotal:    0,
			wantPct:      0,
		},
		{
			name:         "preserves explicit higher inTotal",
			inInput:      10_000,
			inCacheRead:  7_500,
			inOutput:     500,
			inTotal:      12_000,
			wantInput:    10_000,
			wantUncached: 2_500,
			wantTotal:    12_000,
			wantPct:      75.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotInput, gotUncached, gotTotal, gotPct := normalizePresenceTokens(tc.inInput, tc.inCacheRead, tc.inOutput, tc.inTotal)
			if gotInput != tc.wantInput || gotUncached != tc.wantUncached || gotTotal != tc.wantTotal || gotPct != tc.wantPct {
				t.Fatalf("normalizePresenceTokens(%d, %d, %d, %d) = (%d, %d, %d, %.1f), want (%d, %d, %d, %.1f)",
					tc.inInput, tc.inCacheRead, tc.inOutput, tc.inTotal,
					gotInput, gotUncached, gotTotal, gotPct,
					tc.wantInput, tc.wantUncached, tc.wantTotal, tc.wantPct)
			}
		})
	}
}

func TestPresenceTokenNormalization_LiveAndLegacyPersisted(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()

	// 1. Live heartbeat with disjoint AGY token counts (cache_read > input_total).
	rec, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "agy-live-disjoint",
		SessionID:        "sess-live-disjoint",
		Client:           "agy",
		Status:           "working",
		TokenInputTotal:  23_400_000,
		TokenCacheRead:   871_400_000,
		TokenOutputTotal: 2_300_000,
	})
	if err != nil {
		t.Fatalf("TouchPresence(live): %v", err)
	}
	if rec.TokenInputTotal != 894_800_000 || rec.TokenTotal != 897_100_000 || rec.TokenCacheHitPct != 97.4 {
		t.Fatalf("unexpected normalized live record: input=%d total=%d pct=%.1f", rec.TokenInputTotal, rec.TokenTotal, rec.TokenCacheHitPct)
	}

	// 2. Legacy persisted TreeDB row with disjoint counts and false 100.0% cache hit rate.
	now := time.Now().UTC()
	legacy := AgentPresenceRecord{
		AgentID:          "agy-legacy-persisted",
		AgentLower:       "agy-legacy-persisted",
		SessionID:        "sess-legacy-persisted",
		SessionLower:     "sess-legacy-persisted",
		Client:           "agy",
		Status:           "working",
		FirstSeenAt:      now.Unix(),
		FirstSeenISO:     now.Format(time.RFC3339),
		LastSeenAt:       now.Unix(),
		LastSeenISO:      now.Format(time.RFC3339),
		TokenInputTotal:  23_400_000,
		TokenCacheRead:   871_400_000,
		TokenOutputTotal: 2_300_000,
		TokenTotal:       25_700_000,
		TokenCacheHitPct: 100.0,
	}
	raw, err := jsoncodec.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy record: %v", err)
	}
	svc.mu.Lock()
	_, err = doccodec.UpsertJSON(svc.presenceCol, []byte(legacy.AgentLower), raw)
	svc.mu.Unlock()
	if err != nil {
		t.Fatalf("UpsertJSON(legacy): %v", err)
	}

	// 3. Normal inclusive Codex/Claude heartbeat remains unchanged.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:          "codex-inclusive",
		SessionID:        "sess-codex-inclusive",
		Client:           "codex",
		Status:           "working",
		TokenInputTotal:  50_000,
		TokenCacheRead:   37_000,
		TokenOutputTotal: 600,
	}); err != nil {
		t.Fatalf("TouchPresence(codex): %v", err)
	}

	agents, summary := svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	byID := make(map[string]AgentSummary, len(agents))
	for _, a := range agents {
		byID[a.AgentID] = a
	}

	for _, id := range []string{"agy-live-disjoint", "agy-legacy-persisted"} {
		a, ok := byID[id]
		if !ok {
			t.Fatalf("missing agent %s in ListActiveAgents", id)
		}
		if a.TokenInputTotal != 894_800_000 || a.TokenUncachedInput != 23_400_000 || a.TokenCacheRead != 871_400_000 || a.TokenTotal != 897_100_000 || a.TokenCacheHitPct != 97.4 {
			t.Fatalf("agent %s unexpected tokens: input=%d uncached=%d cache_read=%d total=%d pct=%.1f",
				id, a.TokenInputTotal, a.TokenUncachedInput, a.TokenCacheRead, a.TokenTotal, a.TokenCacheHitPct)
		}
	}

	codex, ok := byID["codex-inclusive"]
	if !ok {
		t.Fatalf("missing codex-inclusive in ListActiveAgents")
	}
	if codex.TokenInputTotal != 50_000 || codex.TokenUncachedInput != 13_000 || codex.TokenCacheRead != 37_000 || codex.TokenTotal != 50_600 || codex.TokenCacheHitPct != 74.0 {
		t.Fatalf("codex-inclusive unexpected tokens: input=%d uncached=%d cache_read=%d total=%d pct=%.1f",
			codex.TokenInputTotal, codex.TokenUncachedInput, codex.TokenCacheRead, codex.TokenTotal, codex.TokenCacheHitPct)
	}

	wantSumUncached := int64(23_400_000 + 23_400_000 + 13_000)
	if summary.TokenUncachedInput != wantSumUncached {
		t.Fatalf("summary.TokenUncachedInput = %d, want %d", summary.TokenUncachedInput, wantSumUncached)
	}
}

func TestCoalesceAgentsBySession_PreservesTokenUncachedInput(t *testing.T) {
	sessID := "11111111-2222-3333-4444-555555555555"
	now := time.Now().UTC().Unix()
	agents := map[string]*AgentSummary{
		"agy-11111111": {
			AgentID:            "agy-11111111",
			SessionID:          sessID,
			Status:             "working",
			LastSeenAt:         now - 5,
			TokenInputTotal:    894_800_000,
			TokenUncachedInput: 23_400_000,
			TokenCacheRead:     871_400_000,
			TokenOutputTotal:   2_300_000,
			TokenTotal:         897_100_000,
			TokenCacheHitPct:   97.4,
		},
		"coord-worker": {
			AgentID:            "coord-worker",
			SessionID:          sessID,
			Status:             "working",
			LastSeenAt:         now,
			TokenInputTotal:    100_000,
			TokenUncachedInput: 10_000,
			TokenCacheRead:     90_000,
			TokenOutputTotal:   500,
			TokenTotal:         100_500,
			TokenCacheHitPct:   90.0,
		},
	}

	coalesced := coalesceAgentsBySession(agents)
	if len(coalesced) != 1 {
		t.Fatalf("expected 1 coalesced agent, got %d", len(coalesced))
	}
	got := coalesced[0]
	if got.TokenInputTotal != 894_800_000 || got.TokenUncachedInput != 23_400_000 || got.TokenCacheRead != 871_400_000 || got.TokenTotal != 897_100_000 || got.TokenCacheHitPct != 97.4 {
		t.Fatalf("coalesced agent lost token fields: input=%d uncached=%d cache_read=%d total=%d pct=%.1f",
			got.TokenInputTotal, got.TokenUncachedInput, got.TokenCacheRead, got.TokenTotal, got.TokenCacheHitPct)
	}
}

func TestWatchConnectedLivenessCoalescingAndAliasDelivery(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()

	// 1. Passive mcp-sse stream does NOT count as an active watch subscriber.
	_, unsubPassive, err := svc.SubscribeSessionMessages("mcp-sess-passive", "agent-passive", "mcp-sse", "sess-passive-0001", "host185", "snissn/gomap")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages(mcp-sse): %v", err)
	}
	defer unsubPassive()

	if svc.HasActiveWatchSubscriber("agent-passive", "sess-passive-0001") {
		t.Fatalf("expected HasActiveWatchSubscriber=false for passive mcp-sse only")
	}

	agents, sum := svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if sum.PushConnectedCount != 1 || sum.WatchConnectedCount != 0 {
		t.Fatalf("expected push_connected_count=1 watch_connected_count=0, got %+v", sum)
	}
	if len(agents) != 1 || !agents[0].PushConnected || agents[0].WatchConnected {
		t.Fatalf("expected agent-passive PushConnected=true WatchConnected=false, got %+v", agents)
	}

	// 2. Active watch subscriber on canonical session + renamed alias under same session.
	const canonSess = "aaaaaaaa-1111-2222-3333-444444444444"
	subWatch, unsubWatch, err := svc.SubscribeMessages("agent-watch-v1", "watch", canonSess, "host185", "snissn/gomap")
	if err != nil {
		t.Fatalf("SubscribeMessages(watch): %v", err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agent-watch-v2",
		SessionID: canonSess,
		Host:      "host185",
		Repo:      "snissn/gomap",
		Status:    "working",
		Summary:   "Renamed after compaction",
	}); err != nil {
		t.Fatalf("TouchPresence(alias): %v", err)
	}

	if !svc.HasActiveWatchSubscriber("agent-watch-v1", "") {
		t.Fatalf("expected HasActiveWatchSubscriber=true for agent-watch-v1")
	}
	if !svc.HasActiveWatchSubscriber("agent-watch-v2", "") {
		t.Fatalf("expected HasActiveWatchSubscriber=true for renamed alias agent-watch-v2 via canonical session")
	}
	if !svc.HasActiveWatchSubscriber("agent-watch-v3", canonSess) {
		t.Fatalf("expected HasActiveWatchSubscriber=true when canonical session matches directly")
	}

	agents, sum = svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	if sum.PushConnectedCount != 2 || sum.WatchConnectedCount != 1 {
		t.Fatalf("expected push_connected_count=2 watch_connected_count=1, got %+v", sum)
	}
	var foundWatch *AgentSummary
	for i := range agents {
		if agents[i].SessionID == canonSess {
			foundWatch = &agents[i]
			break
		}
	}
	if foundWatch == nil {
		t.Fatalf("missing coalesced watch agent in ListActiveAgents: %+v", agents)
	}
	if !foundWatch.PushConnected || !foundWatch.WatchConnected {
		t.Fatalf("expected coalesced watch agent PushConnected=true WatchConnected=true, got %+v", *foundWatch)
	}

	// 3. Direct message addressed to renamed alias agent-watch-v2 is delivered live to agent-watch-v1 stream.
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agent-watch-v2",
		Repo:        "snissn/gomap",
		Priority:    "high",
		Body:        "Deliver across agent_id rename",
	})
	if err != nil {
		t.Fatalf("SendMessage to renamed alias: %v", err)
	}
	select {
	case got := <-subWatch.Ch:
		if got.ID != msg.ID || got.Body != msg.Body {
			t.Fatalf("unexpected delivered message: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for alias-routed live delivery across agent_id rename")
	}

	// 4. Disconnecting the watch stream clears HasActiveWatchSubscriber.
	unsubWatch()
	if svc.HasActiveWatchSubscriber("agent-watch-v2", canonSess) {
		t.Fatalf("expected HasActiveWatchSubscriber=false after unsubWatch")
	}
}

func TestCurrentAgentsKeepsQuietSubscriberWork(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()
	now := time.Now()
	svc.nowFn = func() time.Time { return now }
	ctx := context.Background()
	_, unsub, err := svc.SubscribeMessages("Reader", "sse", "session", "host185", "example/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	for _, id := range []string{"Reader", "Disconnected"} {
		_, err = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: id, Repo: "example/repo", Status: "working", CurrentWork: "Reviewing changes"})
		if err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(15 * time.Minute)
	rows, _ := svc.CurrentAgents(ctx, "", "", 10)
	if len(rows) != 1 || !rows[0].PushConnected || rows[0].CurrentWork != "Reviewing changes" {
		t.Fatalf("quiet agent lost its work: %+v", rows)
	}
}

func TestCurrentAgentsSearchesOldCanonicalAlias(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()
	now := time.Now()
	svc.nowFn = func() time.Time { return now }
	ctx := context.Background()
	for _, agent := range []string{"reviewer", "agy-90dbc0c1"} {
		now = now.Add(400 * time.Second)
		_, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: agent, SessionID: "90dbc0c1-abcd", Repo: "example/repo", Status: "working", CurrentWork: "Review code"})
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, _ := svc.CurrentAgents(ctx, "", "reviewer", 10)
	if len(rows) != 1 || rows[0].AgentID != "agy-90dbc0c1" {
		t.Fatalf("missing alias match: %+v", rows)
	}
}
