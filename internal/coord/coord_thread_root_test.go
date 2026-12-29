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

	containsRoot := func(msgs []MessageRecord) (MessageRecord, bool) {
		for _, m := range msgs {
			if m.ID == root.ID {
				return m, true
			}
		}
		return MessageRecord{}, false
	}

	// Default PreserveRoot=false preserves strict newest-first slicing (root displaced past 200).
	defaultPage := svc.ListMessagesPage(ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		Limit:          200,
	})
	if len(defaultPage.Messages) != 200 || defaultPage.Total != 206 || defaultPage.Offset != 0 || defaultPage.Limit != 200 || !defaultPage.HasMore {
		t.Fatalf("unexpected default capped page: len=%d total=%d offset=%d limit=%d hasMore=%v",
			len(defaultPage.Messages), defaultPage.Total, defaultPage.Offset, defaultPage.Limit, defaultPage.HasMore)
	}
	if _, found := containsRoot(defaultPage.Messages); found {
		t.Fatalf("expected root %s to be displaced when PreserveRoot=false", root.ID)
	}
	// ListMessages wrapper mirrors PreserveRoot=false default.
	if got := svc.ListMessages(ctx, MessageListOptions{ThreadID: root.ID, IncludeExpired: true, Limit: 200}); len(got) != 200 {
		t.Fatalf("expected ListMessages len 200, got %d", len(got))
	} else if _, found := containsRoot(got); found {
		t.Fatalf("expected ListMessages default PreserveRoot=false to displace root %s", root.ID)
	}
	// Page 2 naturally returns the remaining 6 messages including the root at the end.
	page2 := svc.ListMessagesPage(ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		Offset:         200,
		Limit:          200,
	})
	if len(page2.Messages) != 6 || page2.Total != 206 || page2.Offset != 200 || page2.Limit != 200 || page2.HasMore {
		t.Fatalf("unexpected page2: len=%d total=%d offset=%d limit=%d hasMore=%v",
			len(page2.Messages), page2.Total, page2.Offset, page2.Limit, page2.HasMore)
	}
	if m, found := containsRoot(page2.Messages); !found || m.Subject != "Old root subject" {
		t.Fatalf("expected root %s on page 2, found=%v subject=%q", root.ID, found, m.Subject)
	}

	// Opt-in PreserveRoot=true with Offset=0 keeps the root inside the capped first page.
	preserved := svc.ListMessagesPage(ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		PreserveRoot:   true,
		Limit:          200,
	})
	if len(preserved.Messages) != 200 || preserved.Total != 206 || preserved.Offset != 0 || preserved.Limit != 200 || !preserved.HasMore {
		t.Fatalf("unexpected preserved page: len=%d total=%d offset=%d limit=%d hasMore=%v",
			len(preserved.Messages), preserved.Total, preserved.Offset, preserved.Limit, preserved.HasMore)
	}
	if m, found := containsRoot(preserved.Messages); !found {
		t.Fatalf("expected root %s to be preserved when PreserveRoot=true and Offset=0", root.ID)
	} else if m.Subject != "Old root subject" {
		t.Fatalf("unexpected root subject: %q", m.Subject)
	}

	// PreserveRoot=true with Offset>0 must NOT swap the root into the offset slice.
	offsetPage := svc.ListMessagesPage(ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		PreserveRoot:   true,
		Offset:         5,
		Limit:          50,
	})
	if len(offsetPage.Messages) != 50 || offsetPage.Total != 206 || offsetPage.Offset != 5 || offsetPage.Limit != 50 || !offsetPage.HasMore {
		t.Fatalf("unexpected offset page: len=%d total=%d offset=%d limit=%d hasMore=%v",
			len(offsetPage.Messages), offsetPage.Total, offsetPage.Offset, offsetPage.Limit, offsetPage.HasMore)
	}
	if _, found := containsRoot(offsetPage.Messages); found {
		t.Fatalf("expected root %s NOT to be swapped when Offset>0", root.ID)
	}
}
