package coord

import (
	"context"
	"strings"
	"testing"
	"time"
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

func TestSessionPresences(t *testing.T) {
	svc, done := openTestCoord(t)
	defer done()
	const one = "33333333-AAAA-bbbb-cccc-000000000001"
	for _, in := range []TouchPresenceInput{
		{AgentID: "a1", SessionID: one, Repo: "example/one", Model: "m1"},
		{AgentID: "a2", SessionID: SessionKey(one), Repo: "example/two"},
		{AgentID: "a3", SessionID: "default", Repo: "example/one"},
	} {
		if _, err := svc.TouchPresence(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	count := func(allow func(string) bool) map[string]int {
		out := map[string]int{}
		for _, p := range svc.SessionPresences(context.Background(), allow) {
			if p.Status == "" || p.LastSeenAt == 0 || p.FirstSeenAt == 0 {
				t.Errorf("incomplete: %+v", p)
			}
			out[p.SessionKey] = len(p.Agents)
		}
		return out
	}
	if got := count(nil); len(got) != 2 || got[SessionKey(one)] != 2 || got[""] != 1 {
		t.Errorf("all: %v", got)
	}
	if got := count(func(repo string) bool { return repo == "example/two" }); len(got) != 1 || got[SessionKey(one)] != 1 {
		t.Errorf("one repo: %v", got)
	}
	for _, id := range []string{"", "default", " Default "} {
		if SessionKey(id) != "" {
			t.Errorf("%q names a session", id)
		}
	}
}

// An agent that moves on to another session was not in it before.
func TestSessionPresences_SessionStart(t *testing.T) {
	svc, done := openTestCoord(t)
	defer done()
	const one, two = "33333333-aaaa-bbbb-cccc-000000000001", "33333333-aaaa-bbbb-cccc-000000000002"
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	for i, session := range []string{one, two, strings.ToUpper(two), ""} {
		svc.SetNowFunc(func() time.Time { return start.Add(time.Duration(i) * time.Hour) })
		if _, err := svc.TouchPresence(context.Background(), TouchPresenceInput{AgentID: "a1", SessionID: session, Repo: "example/one", Status: "working"}); err != nil {
			t.Fatal(err)
		}
		want := start.Add(time.Duration(min(i, 1)) * time.Hour).Unix()
		for _, from := range []string{"cache", "store"} {
			if from == "store" {
				svc.presence.cacheMu.Lock()
				clear(svc.presence.cache)
				svc.presence.cacheMu.Unlock()
			}
			if got := svc.SessionPresences(context.Background(), nil); len(got) != 1 || got[0].FirstSeenAt != want {
				t.Fatalf("step %d, %s: %+v, want start %d", i, from, got, want)
			}
		}
	}
}
