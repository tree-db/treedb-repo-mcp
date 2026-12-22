package telemetry

import (
	"context"
	"testing"
)

func TestListSessionWork(t *testing.T) {
	ctx := context.Background()
	cs, err := OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	const one, two = "11111111-aaaa-bbbb-cccc-000000000001", "11111111-aaaa-bbbb-cccc-000000000002"
	for _, in := range []TurnInput{
		{SessionID: one, Repo: "example/one", Branch: "topic/a", TaskRef: "#5"},
		{SessionID: one, Repo: "Example/One", Branch: "topic/a", TaskRef: "#5"},
		{SessionID: one, Repo: "example/two", Branch: "topic/a"},
		{SessionID: one, Repo: "example/one"},
		{SessionID: one, Branch: "no-repo"},
		{SessionID: two, Repo: "example/one", Branch: "topic/b"},
	} {
		in.AgentID, in.Summary = "agent", "Example"
		if _, err := cs.RecordTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	// The same agent goes on in another session. Its presence still names topic/b.
	const later = "11111111-aaaa-bbbb-cccc-000000000003"
	if _, err := cs.RecordTurn(ctx, TurnInput{AgentID: "agent", SessionID: later, Repo: "example/one", Summary: "Other work"}); err != nil {
		t.Fatal(err)
	}

	res, err := cs.ListSessionWork(ctx, []string{one, two, later, "unknown-session"}, 100)
	if err != nil || len(res.Unread) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := res.BySession[one]; len(got) != 2 || got[0].FirstAt == 0 || got[0].LastAt < got[0].FirstAt {
		t.Errorf("same branch and task once per repo: %+v", got)
	}
	if got := res.BySession[two]; len(got) != 1 || got[0].Branch != "topic/b" {
		t.Errorf("%+v", got)
	}
	if got := res.BySession[later]; len(got) != 0 {
		t.Errorf("a branch of an earlier session: %+v", got)
	}

	res, err = cs.ListSessionWork(ctx, []string{two, one}, 2)
	if err != nil || !res.Unread[one] || res.Unread[two] || len(res.BySession[two]) != 1 {
		t.Errorf("limit: %+v %v", res, err)
	}
	res, err = cs.ListSessionWork(ctx, []string{one, two}, 1)
	if err != nil || !res.Unread[one] || !res.Unread[two] || len(res.BySession) != 0 {
		t.Errorf("only the newest turn, which names no repo, and then nothing: %+v %v", res, err)
	}
	res, err = cs.ListSessionWork(ctx, []string{one}, 3)
	if got := res.BySession[one]; err != nil || !res.Unread[one] || len(got) != 1 || got[0].Repo != "example/two" {
		t.Errorf("the newest three: %+v %v", res, err)
	}
}
