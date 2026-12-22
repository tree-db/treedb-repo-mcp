package coord

import (
	"context"
	"testing"
)

func TestSessionAgents_BatchLookup(t *testing.T) {
	svc, done := openTestCoord(t)
	defer done()
	const one, two = "33333333-aaaa-bbbb-cccc-000000000001", "33333333-aaaa-bbbb-cccc-000000000002"
	for _, in := range []TouchPresenceInput{
		{AgentID: "a1", SessionID: one, DisplayName: "Named"},
		{AgentID: "a2", SessionID: two, Lane: "Lane two"},
		{AgentID: "a3", SessionID: "default", Lane: "placeholder"},
	} {
		if _, err := svc.TouchPresence(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string) {
		t.Helper()
		got := svc.SessionAgents([]string{one, two, two, "default", "", "33333333-aaaa-bbbb-cccc-00000000000f"})
		if len(got) != 2 || len(got[one]) != 1 || got[one][0].Title() != "Named" || got[two][0].Title() != "Lane two" {
			t.Fatalf("%s: %+v", when, got)
		}
	}
	check("cached")
	svc.presence.cacheMu.Lock()
	clear(svc.presence.cache)
	svc.presence.cacheMu.Unlock()
	check("stored only")

	if got := (*Service)(nil).SessionAgents([]string{one}); got != nil {
		t.Fatalf("nil service: %+v", got)
	}
}
