package search_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPullRequestsSince(t *testing.T) {
	ctx := context.Background()
	st := openGHListTestStore(t, false)
	engine := search.NewEngine(st)
	base := time.Date(2030, 1, 10, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return base.Add(time.Duration(n) * 24 * time.Hour) }
	pr := func(number int, state string, updated int, body string) ingest.GitHubItem {
		it := ingest.GitHubItem{
			Kind: "pr", Number: number, State: state, Title: "Example", Body: body, HeadRefName: fmt.Sprint("topic/", number), HeadSHA: "abc",
			URL: fmt.Sprint("https://github.com/acme/demo/pull/", number), CreatedAt: day(0), UpdatedAt: day(updated),
		}
		if state == "merged" {
			merged := day(updated - 1)
			it.MergedAt = &merged
		}
		return it
	}
	long := strings.Repeat("A long text about the change. ", 60) + "\n\nReverts acme/demo#4\nReverts #5"
	if _, _, err := ingest.IndexGitHubItems(ctx, st, []ingest.GitHubItem{
		pr(1, "open", 1, "x"), pr(2, "closed", 2, "x"), pr(3, "merged", 9, long), pr(4, "merged", 7, "Reverts nothing. This reverts #1."), pr(5, "closed", 8, "x"),
		{Kind: "issue", Number: 6, State: "open", Title: "Issue", Body: "Reverts #1", CreatedAt: day(0), UpdatedAt: day(9)},
	}); err != nil {
		t.Fatal(err)
	}

	list, err := engine.PullRequestsSince(ctx, day(5).Unix(), 100)
	if err != nil || list.Synced || len(list.Items) != 0 {
		t.Fatalf("a repo that was never synced: %+v %v", list, err)
	}
	if err := st.PutSyncState("github", store.SyncStateRecord{GitHubRepo: "acme/demo", SyncedAt: base}); err != nil {
		t.Fatal(err)
	}
	numbers := func(l search.PullRequestList) (s string) {
		for _, pr := range l.Items {
			s += fmt.Sprint(pr.Number, " ")
		}
		return s
	}
	list, err = engine.PullRequestsSince(ctx, day(5).Unix(), 100)
	if err != nil || !list.Synced || numbers(list) != "1 3 5 4 " || list.CompleteSince != day(5).Unix() {
		t.Fatalf("open ones, then the newest: %s %+v %v", numbers(list), list, err)
	}
	merged := list.Items[1]
	if merged.State != "merged" || merged.MergedAt != day(8).Unix() || merged.CreatedAt != day(0).Unix() || merged.HeadRefName != "topic/3" || merged.HeadSHA != "abc" || merged.URL == "" {
		t.Errorf("%+v", merged)
	}
	if fmt.Sprint(merged.Reverts) != "[{acme/demo 4} { 5}]" || len(list.Items[3].Reverts) != 0 {
		t.Errorf("reverts of a long text: %v %v", merged.Reverts, list.Items[3].Reverts)
	}

	list, err = engine.PullRequestsSince(ctx, day(5).Unix(), 2)
	if err != nil || numbers(list) != "1 3 " || list.CompleteSince != day(9).Unix()+1 {
		t.Errorf("limit: %s %d %v", numbers(list), list.CompleteSince, err)
	}
	list, err = engine.PullRequestsSince(ctx, 0, 3)
	if err != nil || numbers(list) != "1 3 5 " || list.CompleteSince != day(8).Unix()+1 {
		t.Errorf("the oldest are left out: %s %d %v", numbers(list), list.CompleteSince, err)
	}
	list, err = engine.PullRequestsSince(ctx, 0, 1)
	if err != nil || numbers(list) != "1 " || list.CompleteSince != math.MaxInt64 {
		t.Errorf("only room for the open one: %s %d %v", numbers(list), list.CompleteSince, err)
	}
	list, err = engine.PullRequestsSince(ctx, 0, 5)
	if err != nil || numbers(list) != "1 3 5 4 2 " || list.CompleteSince != 0 {
		t.Errorf("all fit exactly: %s %d %v", numbers(list), list.CompleteSince, err)
	}
	for _, limit := range []int{0, -1} {
		if list, err = engine.PullRequestsSince(ctx, 0, limit); err != nil || len(list.Items) != 0 || list.CompleteSince != math.MaxInt64 {
			t.Errorf("no room at all: %+v %v", list, err)
		}
	}
}
