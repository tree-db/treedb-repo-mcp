package autoreview_test

import (
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
)

func TestStore_NewestResults(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2030, 1, 10, 0, 0, 0, 0, time.UTC)
	const older, newer = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	review := func(repo string, number int, sha, status string, findings, minute int) {
		t.Helper()
		at := base.Add(time.Duration(minute) * time.Minute)
		out, err := st.TryClaim(repo, number, sha, autoreview.ClaimOptions{Mode: "shadow", Runner: "pi", Timeout: time.Hour, Now: at})
		if err != nil || !out.Claimed {
			t.Fatalf("claim: %+v %v", out, err)
		}
		if status == autoreview.StatusRunning {
			return
		}
		if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{Status: status, FindingsCount: findings, Now: at}); err != nil {
			t.Fatal(err)
		}
	}
	review("example/one", 1, newer, autoreview.StatusCompleted, 0, 20)
	review("example/one", 1, older, autoreview.StatusCompleted, 4, 10)
	review("example/one", 2, older, autoreview.StatusCompleted, 3, 10)
	review("example/one", 2, newer, autoreview.StatusFailed, 0, 20)
	review("example/one", 3, older, autoreview.StatusRunning, 0, 10)
	review("example/one", 12, older, autoreview.StatusCompleted, 7, 10)
	review("example/two", 3, older, autoreview.StatusCompleted, 9, 10)

	got, err := st.NewestResults("https://github.com/Example/One.git", []int{1, 2, 3, 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].HeadSHA != newer || got[1].Findings != 0 || got[2].HeadSHA != older || got[2].Findings != 3 {
		t.Errorf("%+v", got)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.NewestResults("example/one", []int{1}); err == nil {
		t.Error("a closed store must return an error")
	}
}
