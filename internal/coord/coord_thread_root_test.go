package coord

import (
	"context"
	"strings"
	"testing"
)

func TestListMessagesThreadIDIncludesStandaloneRoot(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	root, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "worker-a",
		Subject:     "Standalone root",
		Body:        "No thread_id field and body does not mention message ID",
	})
	if err != nil {
		t.Fatalf("SendMessage root: %v", err)
	}
	if root.ThreadID != "" {
		t.Fatalf("expected empty ThreadID on root, got %q", root.ThreadID)
	}

	got := svc.ListMessages(ctx, MessageListOptions{ThreadID: root.ID, IncludeExpired: true, Limit: 20})
	if len(got) != 1 || got[0].ID != root.ID {
		t.Fatalf("ThreadID=%q expected [%s], got %+v", root.ID, root.ID, got)
	}

	// Case-insensitive lookup should also return the standalone root.
	gotUpper := svc.ListMessages(ctx, MessageListOptions{ThreadID: strings.ToUpper(root.ID), IncludeExpired: true, Limit: 20})
	if len(gotUpper) != 1 || gotUpper[0].ID != root.ID {
		t.Fatalf("upper ThreadID expected [%s], got %+v", root.ID, gotUpper)
	}

	// Reply with explicit thread_id=root.ID returns both reply and root.
	reply, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "worker-a",
		ToAgentID:   "owner",
		ThreadID:    root.ID,
		Body:        "Ack",
	})
	if err != nil {
		t.Fatalf("SendMessage reply: %v", err)
	}
	both := svc.ListMessages(ctx, MessageListOptions{ThreadID: root.ID, IncludeExpired: true, Limit: 20})
	if len(both) != 2 {
		t.Fatalf("expected 2 messages (root+reply), got %d: %+v", len(both), both)
	}
	ids := map[string]bool{both[0].ID: true, both[1].ID: true}
	if !ids[root.ID] || !ids[reply.ID] {
		t.Fatalf("missing expected IDs root=%s reply=%s got=%v", root.ID, reply.ID, ids)
	}
}

func TestListMessagesThreadIDPreservesRootWhenCapped(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	root, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "worker-a",
		Subject:     "Old root subject",
		Body:        "Original root message older than 200 newer replies",
	})
	if err != nil {
		t.Fatalf("SendMessage root: %v", err)
	}
	for i := 0; i < 205; i++ {
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "worker-a",
			ToAgentID:   "owner",
			ThreadID:    root.ID,
			Body:        "Reply",
		}); err != nil {
			t.Fatalf("SendMessage reply %d: %v", i, err)
		}
	}
	got := svc.ListMessages(ctx, MessageListOptions{ThreadID: root.ID, IncludeExpired: true, Limit: 200})
	if len(got) != 200 {
		t.Fatalf("expected capped len 200, got %d", len(got))
	}
	foundRoot := false
	for _, m := range got {
		if m.ID == root.ID {
			foundRoot = true
			if m.Subject != "Old root subject" {
				t.Fatalf("unexpected root subject: %q", m.Subject)
			}
			break
		}
	}
	if !foundRoot {
		t.Fatalf("expected root %s to be preserved in capped thread response", root.ID)
	}
}
