package coord

import (
	"context"
	"testing"
	"time"
)

func TestWorkUpdatedAt(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	const session = "11111111-aaaa-bbbb-cccc-000000000001"
	start := time.Now().Unix()
	touch := func(in TouchPresenceInput) int64 {
		t.Helper()
		in.AgentID, in.SessionID = "worker-a", session
		rec, err := svc.TouchPresence(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		list, _ := svc.ListActiveAgents(context.Background(), ActiveAgentsOptions{Unlimited: true})
		if len(list) != 1 || list[0].WorkUpdatedAt != rec.WorkUpdatedAt {
			t.Fatalf("listed %+v, stored %d", list, rec.WorkUpdatedAt)
		}
		return rec.WorkUpdatedAt
	}
	if got := touch(TouchPresenceInput{Status: "working"}); got != 0 {
		t.Errorf("without a text: %d", got)
	}
	first := touch(TouchPresenceInput{Status: "working", CurrentWork: "Writing tests"})
	if first < start {
		t.Errorf("reported at %d, want %d or later", first, start)
	}
	if got := touch(TouchPresenceInput{LastTool: "search_code"}); got != first {
		t.Errorf("a tool call changed the time from %d to %d", first, got)
	}
	if got := touch(TouchPresenceInput{Status: "done"}); got != 0 {
		t.Errorf("the text is gone, but its time is %d", got)
	}

	rec := AgentPresenceRecord{}
	if err := DecodeAgentPresenceRecord([]byte(`{"agent_id":"a","work_updated_at":12,"session_since_at":7}`), &rec); err != nil || rec.WorkUpdatedAt != 12 || rec.SessionSinceAt != 7 {
		t.Errorf("decoded %+v, %v", rec, err)
	}
}
