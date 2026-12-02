package coord

import (
	"context"
	"testing"
	"time"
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


