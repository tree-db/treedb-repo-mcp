package coord

import (
	"context"
	"testing"
	"time"
)

func TestMCPSSEPushDoesNotSuppressPiggybackWhileActiveWatchDoes(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	const (
		mcpSess   = "932d3060-13d7-4736-a7e5-0425fb81ac08"
		watchSess = "811c2050-13d7-4736-a7e5-0425fb81ac09"
	)

	// 1. Passive mcp-sse subscriber (like AGY / Codex / Claude GET /mcp SSE).
	mcpSub, unsubMCP, err := svc.SubscribeSessionMessages("mcp-"+mcpSess, "agy-laptop", "mcp-sse", mcpSess, "laptop", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages(mcp-sse): %v", err)
	}
	defer unsubMCP()

	sentMCP, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "peer-agent",
		ToAgentID:   "agy-laptop",
		Subject:     "ping",
		Body:        "hello via mcp-sse + piggyback",
	})
	if err != nil {
		t.Fatalf("SendMessage(mcp-sse target): %v", err)
	}
	// Passive SSE stream still receives the frame for observability.
	select {
	case got := <-mcpSub.Ch:
		if got.ID != sentMCP.ID {
			t.Fatalf("mcp-sse got %s, want %s", got.ID, sentMCP.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for mcp-sse notification")
	}
	if sentMCP.PushedLiveCount != 1 {
		t.Fatalf("expected PushedLiveCount=1 for mcp-sse observability, got %d", sentMCP.PushedLiveCount)
	}
	if len(sentMCP.DeliveredBySession) != 0 || len(sentMCP.DeliveredBy) != 0 || sentMCP.DeliveredCount != 0 {
		t.Fatalf("passive mcp-sse must NOT stamp DeliveredBy/DeliveredBySession: %+v", sentMCP)
	}

	// Next MCP tool call MUST still receive the message via piggyback!
	piggy := svc.PopPiggybackMessagesForSession(ctx, "agy-laptop", mcpSess, 5)
	if len(piggy) != 1 || piggy[0].ID != sentMCP.ID {
		t.Fatalf("expected piggyback to deliver %s after mcp-sse push, got %+v", sentMCP.ID, piggy)
	}
	// Second tool call must not duplicate once piggyback claimed it.
	if dup := svc.PopPiggybackMessagesForSession(ctx, "agy-laptop", mcpSess, 5); len(dup) != 0 {
		t.Fatalf("expected zero duplicate piggyback after claim, got %+v", dup)
	}

	// 2. Active explicit consumer ("watch" / "sse") MUST still stamp
	// DeliveredBySession and suppress duplicate piggyback.
	watchSub, unsubWatch, err := svc.SubscribeSessionMessages("watch-"+watchSess, "watcher-agent", "watch", watchSess, "laptop", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages(watch): %v", err)
	}
	defer unsubWatch()

	sentWatch, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "peer-agent",
		ToAgentID:   "watcher-agent",
		Subject:     "ping",
		Body:        "hello active watcher",
	})
	if err != nil {
		t.Fatalf("SendMessage(watch target): %v", err)
	}
	select {
	case got := <-watchSub.Ch:
		if got.ID != sentWatch.ID {
			t.Fatalf("watch got %s, want %s", got.ID, sentWatch.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for watch delivery")
	}
	if _, ok := sentWatch.DeliveredBySession[watchSess]; !ok || sentWatch.DeliveredCount != 1 {
		t.Fatalf("active watch consumer must stamp DeliveredBySession: %+v", sentWatch)
	}
	if piggyWatch := svc.PopPiggybackMessagesForSession(ctx, "watcher-agent", watchSess, 5); len(piggyWatch) != 0 {
		t.Fatalf("active watch consumer should suppress duplicate piggyback, got %+v", piggyWatch)
	}
}
