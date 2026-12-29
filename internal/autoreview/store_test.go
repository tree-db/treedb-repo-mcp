package autoreview_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestNormalizeRepoPatternAndMatchAllowlist(t *testing.T) {
	normCases := []struct {
		in   string
		want string
	}{
		{"github.com/tree-db/*", "tree-db/*"},
		{"https://github.com/tree-db/*", "tree-db/*"},
		{"http://github.com/Tree-DB/*/", "tree-db/*"},
		{"HTTPS://GitHub.com/Tree-DB/TreeDB.git", "tree-db/treedb"},
		{"tree-db/treedb-repo-mcp.git/", "tree-db/treedb-repo-mcp"},
		{"git@github.com:tree-db/treedb.git", "tree-db/treedb"},
		{"   ", ""},
	}
	for _, tc := range normCases {
		if got := autoreview.NormalizeRepoPattern(tc.in); got != tc.want {
			t.Fatalf("NormalizeRepoPattern(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, pat := range []string{
		"github.com/tree-db/*",
		"https://github.com/tree-db/*",
		"tree-db/*",
	} {
		allow := []string{pat}
		for _, repo := range []string{
			"tree-db/treedb",
			"Tree-DB/treedb-repo-mcp",
			"https://github.com/tree-db/treedb-site.git",
		} {
			if !autoreview.MatchAllowlist(repo, allow, nil) {
				t.Fatalf("MatchAllowlist(%q, %v, nil) = false, want true", repo, allow)
			}
		}
		for _, repo := range []string{
			"other-org/treedb",
			"tree-db-other/treedb",
			"tree-db/nested/extra",
			"",
		} {
			if autoreview.MatchAllowlist(repo, allow, nil) {
				t.Fatalf("MatchAllowlist(%q, %v, nil) = true, want false", repo, allow)
			}
		}
	}

	// Denylist always overrides allowlist.
	allow := []string{"github.com/tree-db/*"}
	deny := []string{"https://github.com/tree-db/treedb-private", "tree-db/scratch-*"}
	if autoreview.MatchAllowlist("tree-db/treedb-private", allow, deny) {
		t.Fatalf("denylist exact match must override allowlist")
	}
	if autoreview.MatchAllowlist("tree-db/scratch-123", allow, deny) {
		t.Fatalf("denylist glob match must override allowlist")
	}
	if !autoreview.MatchAllowlist("tree-db/treedb-repo-mcp", allow, deny) {
		t.Fatalf("non-denied allowlisted repo should match")
	}
	// Empty allowlist never matches.
	if autoreview.MatchAllowlist("tree-db/treedb", nil, nil) {
		t.Fatalf("empty allowlist must return false")
	}
	// Malformed denylist fails closed.
	if autoreview.MatchAllowlist("tree-db/treedb", allow, []string{"tree-db/[bad"}) {
		t.Fatalf("malformed denylist must fail closed")
	}
	// Nonblank denylist entry normalizing to empty fails closed.
	if autoreview.MatchAllowlist("tree-db/treedb", allow, []string{"https://github.com/"}) {
		t.Fatalf("nonblank empty-normalized denylist must fail closed")
	}
	// Nonblank denylist entry lacking "owner/repo" shape fails closed.
	if autoreview.MatchAllowlist("tree-db/acb", allow, []string{"tree-db"}) {
		t.Fatalf("nonblank single-segment denylist must fail closed")
	}
	// Multi-segment target must be rejected even if character class could match '/'.
	if autoreview.MatchAllowlist("tree-db/a/b", []string{"tree-db/a[^x]b"}, nil) {
		t.Fatalf("3-segment target must be rejected before path.Match")
	}
	if !autoreview.MatchAllowlist("tree-db/acb", []string{"tree-db/a[^x]b"}, nil) {
		t.Fatalf("valid 2-segment target must still match character-class pattern")
	}
}

func TestExtractAllowlistOrgs(t *testing.T) {
	allow := []string{
		"github.com/tree-db/*",
		"https://github.com/Tree-DB/treedb-*",
		`tree\-db/*`,
		"snissn/gomap",
		"other-org/app-?",
		"*/*",
		"invalid",
	}
	got := autoreview.ExtractAllowlistOrgs(allow)
	want := []string{"tree-db", "other-org"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractAllowlistOrgs() = %#v, want %#v", got, want)
	}
}

func TestResolveRepoPriority(t *testing.T) {
	cases := []struct {
		name string
		repo string
		high []string
		low  []string
		want autoreview.ReviewPriority
	}{
		{
			name: "default normal when lists empty",
			repo: "tree-db/treedb",
			want: autoreview.ReviewPriorityNormal,
		},
		{
			name: "exact high with URL/case/git normalization",
			repo: "https://github.com/Tree-DB/TreeDB.git/",
			high: []string{"github.com/tree-db/treedb"},
			want: autoreview.ReviewPriorityHigh,
		},
		{
			name: "exact low with SSH normalization",
			repo: "git@github.com:Tree-DB/Rusty-Gopher.git",
			low:  []string{"https://github.com/tree-db/rusty-gopher"},
			want: autoreview.ReviewPriorityLow,
		},
		{
			name: "exact low overrides glob high",
			repo: "tree-db/rusty-gopher",
			high: []string{"github.com/tree-db/*"},
			low:  []string{"github.com/tree-db/rusty-gopher"},
			want: autoreview.ReviewPriorityLow,
		},
		{
			name: "exact high overrides glob low",
			repo: "tree-db/treedb",
			high: []string{"tree-db/treedb"},
			low:  []string{"tree-db/*"},
			want: autoreview.ReviewPriorityHigh,
		},
		{
			name: "glob low matches other org repo when high is exact",
			repo: "tree-db/rusty-gopher",
			high: []string{"tree-db/treedb"},
			low:  []string{"tree-db/*"},
			want: autoreview.ReviewPriorityLow,
		},
		{
			name: "exact tie breaks to low",
			repo: "tree-db/treedb",
			high: []string{"tree-db/treedb"},
			low:  []string{"https://github.com/tree-db/treedb.git"},
			want: autoreview.ReviewPriorityLow,
		},
		{
			name: "glob tie breaks to low",
			repo: "tree-db/treedb",
			high: []string{"tree-db/*"},
			low:  []string{"github.com/tree-db/*"},
			want: autoreview.ReviewPriorityLow,
		},
		{
			name: "invalid target defaults to normal",
			repo: "tree-db/a/b",
			high: []string{"tree-db/*"},
			low:  []string{"tree-db/*"},
			want: autoreview.ReviewPriorityNormal,
		},
		{
			name: "empty target defaults to normal",
			repo: "   ",
			high: []string{"*/*"},
			want: autoreview.ReviewPriorityNormal,
		},
		{
			name: "malformed patterns in high and low safely ignored",
			repo: "tree-db/treedb",
			high: []string{"tree-db/[unclosed", "tree-db", "https://github.com/", "tree-db/a/b"},
			low:  []string{"tree-db/[unclosed", "tree-db", "https://github.com/", "tree-db/a/b"},
			want: autoreview.ReviewPriorityNormal,
		},
		{
			name: "valid pattern alongside malformed pattern still matches",
			repo: "tree-db/treedb",
			high: []string{"tree-db/[unclosed", "tree-db/treedb"},
			low:  []string{"tree-db/[bad"},
			want: autoreview.ReviewPriorityHigh,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := autoreview.ResolveRepoPriority(tc.repo, tc.high, tc.low); got != tc.want {
				t.Fatalf("ResolveRepoPriority(%q, %v, %v) = %q, want %q", tc.repo, tc.high, tc.low, got, tc.want)
			}
		})
	}
}

func TestStore_TryClaimConcurrentSingleWinnerAndStaleReclaim(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("autoreview.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseTime := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	const workers = 32
	var winners atomic.Int64
	var claimedIDs sync.Map
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := st.TryClaim("https://github.com/Tree-DB/treedb-repo-mcp.git", 436, "ABCDEF0123456789abcdef0123456789abcdef01", autoreview.ClaimOptions{
				Mode:    "shadow",
				Runner:  "agy",
				Timeout: 5 * time.Minute,
				Now:     baseTime,
			})
			if err != nil {
				t.Errorf("TryClaim: %v", err)
				return
			}
			if out.Claimed {
				winners.Add(1)
				claimedIDs.Store(out.Record.ID, true)
			}
		}()
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 {
		t.Fatalf("concurrent TryClaim winners = %d, want exactly 1", winners.Load())
	}

	wantID := "tree-db/treedb-repo-mcp#436@abcdef0123456789abcdef0123456789abcdef01"
	if _, ok := claimedIDs.Load(wantID); !ok {
		t.Fatalf("expected deterministic record ID %q", wantID)
	}

	// Retry before 2*timeout (at +9m, threshold 10m): stays running, NOT reclaimed.
	outBefore, err := st.TryClaim("tree-db/treedb-repo-mcp", 436, "abcdef0123456789abcdef0123456789abcdef01", autoreview.ClaimOptions{
		Timeout: 5 * time.Minute,
		Now:     baseTime.Add(9 * time.Minute),
	})
	if err != nil {
		t.Fatalf("TryClaim before stale threshold: %v", err)
	}
	if outBefore.Claimed || outBefore.StaleReclaimed || outBefore.Record.Status != autoreview.StatusRunning {
		t.Fatalf("expected running non-stale record, got %+v", outBefore)
	}

	// Retry after 2*timeout (at +10m1s): transitions running -> failed (stale_reclaimed: true)
	// and does NOT blindly claim/re-run.
	outStale, err := st.TryClaim("tree-db/treedb-repo-mcp", 436, "abcdef0123456789abcdef0123456789abcdef01", autoreview.ClaimOptions{
		Timeout: 5 * time.Minute,
		Now:     baseTime.Add(10*time.Minute + time.Second),
	})
	if err != nil {
		t.Fatalf("TryClaim after stale threshold: %v", err)
	}
	if outStale.Claimed {
		t.Fatalf("stale reclamation must NOT blindly claim for re-run: %+v", outStale)
	}
	if !outStale.StaleReclaimed || !outStale.Record.StaleReclaimed || outStale.Record.Status != autoreview.StatusFailed {
		t.Fatalf("expected failed + stale_reclaimed=true, got %+v", outStale)
	}

	// Subsequent TryClaim observes the failed record without re-claiming.
	outAfter, err := st.TryClaim("tree-db/treedb-repo-mcp", 436, "abcdef0123456789abcdef0123456789abcdef01", autoreview.ClaimOptions{
		Timeout: 5 * time.Minute,
		Now:     baseTime.Add(12 * time.Minute),
	})
	if err != nil {
		t.Fatalf("TryClaim after reclaim: %v", err)
	}
	if outAfter.Claimed || outAfter.StaleReclaimed || outAfter.Record.Status != autoreview.StatusFailed || !outAfter.Record.StaleReclaimed {
		t.Fatalf("unexpected post-reclaim state: %+v", outAfter)
	}
}

func TestStore_OpenOnManagerControlStorePersistenceAndList(t *testing.T) {
	controlDir := t.TempDir()
	cs, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	st, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		_ = cs.Close()
		t.Fatalf("OpenOnManager: %v", err)
	}

	t0 := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	wm1, err := st.EnsureSkipBefore(t0)
	if err != nil {
		t.Fatalf("EnsureSkipBefore(t0): %v", err)
	}
	if !wm1.Equal(t0) {
		t.Fatalf("first EnsureSkipBefore = %v, want %v", wm1, t0)
	}

	// Claim & complete two reviews across repos.
	claim1, err := st.TryClaim("tree-db/treedb", 12, "1111111111111111111111111111111111111111", autoreview.ClaimOptions{
		BaseSHA:  "0000000000000000000000000000000000000000",
		PRTitle:  "Fix compaction",
		PRAuthor: "alice",
		Mode:     "comment",
		Runner:   "agy",
		Model:    "gemini-2.5-pro",
		Now:      t0.Add(1 * time.Minute),
	})
	if err != nil || !claim1.Claimed {
		t.Fatalf("TryClaim #1: claimed=%v err=%v", claim1.Claimed, err)
	}
	rec1, err := st.MarkResult(claim1.Record.ID, autoreview.ResultUpdate{
		Status:        autoreview.StatusCompleted,
		FindingsCount: 1,
		InlineCount:   1,
		Findings: []autoreview.ReviewFinding{{
			Path:       "internal/store/store.go",
			Line:       42,
			Severity:   "high",
			Title:      "Nil deref",
			Body:       "Guard nil pointer",
			InDiffHunk: true,
		}},
		Summary:        "Found 1 high-severity issue",
		ReportMarkdown: "<!-- treedb-code-review:v1 -->\nFindings...",
		PostedURL:      "https://github.com/tree-db/treedb/pull/12#pullrequestreview-99",
		GitHubReviewID: 99,
		InputTokens:    4200,
		OutputTokens:   350,
		DurationMs:     3200,
		Now:            t0.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("MarkResult #1: %v", err)
	}
	if rec1.Status != autoreview.StatusCompleted || rec1.FindingsCount != 1 || len(rec1.Findings) != 1 || rec1.GitHubReviewID != 99 {
		t.Fatalf("unexpected updated record #1: %+v", rec1)
	}

	claim2, err := st.TryClaim("tree-db/treedb-repo-mcp", 436, "2222222222222222222222222222222222222222", autoreview.ClaimOptions{
		Mode:   "shadow",
		Runner: "claude",
		Now:    t0.Add(3 * time.Minute),
	})
	if err != nil || !claim2.Claimed {
		t.Fatalf("TryClaim #2: claimed=%v err=%v", claim2.Claimed, err)
	}
	if _, err := st.MarkResult(claim2.Record.ID, autoreview.ResultUpdate{
		Status:  autoreview.StatusShadow,
		Summary: "Clean PR",
		Now:     t0.Add(4 * time.Minute),
	}); err != nil {
		t.Fatalf("MarkResult #2: %v", err)
	}

	// Exercise ControlStore.CompactIfNeeded concurrently with auto-review writes
	// to prove shared writeMu fence prevents data races or TreeDB lock conflicts.
	var fenceWG sync.WaitGroup
	fenceWG.Add(2)
	go func() {
		defer fenceWG.Done()
		for i := 0; i < 4; i++ {
			if _, cErr := cs.CompactIfNeeded(context.Background()); cErr != nil {
				t.Errorf("CompactIfNeeded(%d): %v", i, cErr)
			}
		}
	}()
	go func() {
		defer fenceWG.Done()
		for i := 0; i < 6; i++ {
			out, cErr := st.TryClaim("tree-db/treedb", 100+i, "3333333333333333333333333333333333333333", autoreview.ClaimOptions{
				Mode:   "shadow",
				Runner: "agy",
				Now:    t0.Add(time.Duration(5+i) * time.Minute),
			})
			if cErr != nil {
				t.Errorf("concurrent TryClaim(%d): %v", i, cErr)
				continue
			}
			if out.Claimed {
				if _, mErr := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
					Status: autoreview.StatusDryRun,
					Now:    t0.Add(time.Duration(5+i)*time.Minute + time.Second),
				}); mErr != nil {
					t.Errorf("concurrent MarkResult(%d): %v", i, mErr)
				}
			}
		}
	}()
	fenceWG.Wait()

	// Close auto-review handle (must NOT close shared ControlStore), then close ControlStore.
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("cs.Close: %v", err)
	}

	// Reopen ControlStore + auto-review store and verify full durability!
	cs2, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("reopen ControlStore: %v", err)
	}
	defer func() { _ = cs2.Close() }()

	st2, err := autoreview.OpenOnManager(cs2.CollectionManager(), cs2.SyncDurable, cs2.WriteMutex())
	if err != nil {
		t.Fatalf("reopen OpenOnManager: %v", err)
	}
	defer func() { _ = st2.Close() }()

	// Second boot EnsureSkipBefore must preserve t0, NOT advance to t0+1h!
	wm2, err := st2.EnsureSkipBefore(t0.Add(1 * time.Hour))
	if err != nil {
		t.Fatalf("EnsureSkipBefore on reopen: %v", err)
	}
	if !wm2.Equal(t0) {
		t.Fatalf("reopened EnsureSkipBefore = %v, want preserved %v", wm2, t0)
	}

	// Verify persisted ReviewRecord + findings round-trip cleanly.
	gotRec1, found, err := st2.Get(claim1.Record.ID)
	if err != nil || !found {
		t.Fatalf("Get(%q) found=%v err=%v", claim1.Record.ID, found, err)
	}
	if gotRec1.Status != autoreview.StatusCompleted || gotRec1.PostedURL != rec1.PostedURL ||
		len(gotRec1.Findings) != 1 || gotRec1.Findings[0].Path != "internal/store/store.go" ||
		gotRec1.Findings[0].Line != 42 || !gotRec1.Findings[0].InDiffHunk ||
		gotRec1.InputTokens != 4200 || gotRec1.OutputTokens != 350 {
		t.Fatalf("reopened record mismatch: %+v", gotRec1)
	}

	// Verify idempotency after restart: cannot double-claim completed PR+SHA.
	dup, err := st2.TryClaim("tree-db/treedb", 12, "1111111111111111111111111111111111111111", autoreview.ClaimOptions{
		Now: t0.Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("TryClaim duplicate after reopen: %v", err)
	}
	if dup.Claimed || dup.Record.Status != autoreview.StatusCompleted {
		t.Fatalf("expected idempotent non-claim after reopen, got %+v", dup)
	}

	// Verify indexed List filters (2 initial + 6 concurrent dry_run records).
	all, err := st2.List(autoreview.ListFilter{})
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 8 {
		t.Fatalf("List all count = %d, want 8", len(all))
	}
	top2, err := st2.List(autoreview.ListFilter{Limit: 2})
	if err != nil {
		t.Fatalf("List limit 2: %v", err)
	}
	if len(top2) != 2 {
		t.Fatalf("List limit 2 count = %d, want 2", len(top2))
	}

	byRepo, err := st2.List(autoreview.ListFilter{Repo: "github.com/Tree-DB/treedb", Status: autoreview.StatusCompleted})
	if err != nil {
		t.Fatalf("List by repo+status: %v", err)
	}
	if len(byRepo) != 1 || byRepo[0].ID != claim1.Record.ID {
		t.Fatalf("List by repo+status = %+v", byRepo)
	}

	byStatus, err := st2.List(autoreview.ListFilter{Status: autoreview.StatusShadow})
	if err != nil {
		t.Fatalf("List by status: %v", err)
	}
	if len(byStatus) != 1 || byStatus[0].ID != claim2.Record.ID {
		t.Fatalf("List by status = %+v", byStatus)
	}

	bySince, err := st2.List(autoreview.ListFilter{SinceUnix: t0.Add(2 * time.Minute).Unix(), Status: autoreview.StatusShadow})
	if err != nil {
		t.Fatalf("List by since+status: %v", err)
	}
	if len(bySince) != 1 || bySince[0].ID != claim2.Record.ID {
		t.Fatalf("List by since+status = %+v", bySince)
	}

	// Nonblank repo filter normalizing to empty must error instead of returning all repos.
	if _, err := st2.List(autoreview.ListFilter{Repo: "https://github.com/"}); err == nil {
		t.Fatalf("List with invalid nonblank repo filter must return error")
	}
}

func TestStore_ListChronologicalSubSecondOrderAndLimit(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Variable-width RFC3339Nano strings within the same second:
	//   t0 = 15:00:00Z       (0ms)
	//   t1 = 15:00:00.1Z     (100ms)
	//   t2 = 15:00:00.11Z    (110ms)
	// Lexicographically, "15:00:00Z" > "15:00:00.1Z" > "15:00:00.11Z" in reverse
	// because 'Z' > '.' and 'Z' > '1', so string sort breaks newest-first order.
	base := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(100 * time.Millisecond)
	t2 := base.Add(110 * time.Millisecond)

	c0, err := st.TryClaim("tree-db/treedb", 1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", autoreview.ClaimOptions{Now: t0})
	if err != nil || !c0.Claimed {
		t.Fatalf("claim c0: %v %v", c0.Claimed, err)
	}
	c1, err := st.TryClaim("tree-db/treedb", 2, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", autoreview.ClaimOptions{Now: t1})
	if err != nil || !c1.Claimed {
		t.Fatalf("claim c1: %v %v", c1.Claimed, err)
	}
	c2, err := st.TryClaim("tree-db/treedb", 3, "cccccccccccccccccccccccccccccccccccccccc", autoreview.ClaimOptions{Now: t2})
	if err != nil || !c2.Claimed {
		t.Fatalf("claim c2: %v %v", c2.Claimed, err)
	}

	all, err := st.List(autoreview.ListFilter{})
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 3 || all[0].ID != c2.Record.ID || all[1].ID != c1.Record.ID || all[2].ID != c0.Record.ID {
		t.Fatalf("List order = [%s, %s, %s], want [%s, %s, %s]",
			all[0].ID, all[1].ID, all[2].ID, c2.Record.ID, c1.Record.ID, c0.Record.ID)
	}

	top1, err := st.List(autoreview.ListFilter{Limit: 1})
	if err != nil {
		t.Fatalf("List limit 1: %v", err)
	}
	if len(top1) != 1 || top1[0].ID != c2.Record.ID {
		t.Fatalf("List(Limit=1) = %+v, want newest %s", top1, c2.Record.ID)
	}
}

func TestStore_StaleThresholdOverflowAndStrictBoundary(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	c1, err := st.TryClaim("tree-db/treedb", 55, "5555555555555555555555555555555555555555", autoreview.ClaimOptions{
		Timeout: time.Duration(1 << 62),
		Now:     t0,
	})
	if err != nil || !c1.Claimed {
		t.Fatalf("initial claim failed: %v %v", c1.Claimed, err)
	}
	// Huge timeout must NOT overflow 2*timeout negative and falsely reclaim at age 0.
	cDup, err := st.TryClaim("tree-db/treedb", 55, "5555555555555555555555555555555555555555", autoreview.ClaimOptions{
		Timeout: time.Duration(1 << 62),
		Now:     t0,
	})
	if err != nil {
		t.Fatalf("duplicate claim with huge timeout: %v", err)
	}
	if cDup.Claimed || cDup.StaleReclaimed || cDup.Record.Status != autoreview.StatusRunning {
		t.Fatalf("huge timeout falsely reclaimed running record: %+v", cDup)
	}

	// Strict boundary check: age == 2*timeout is NOT stale; age == 2*timeout + 1ns IS stale.
	cExact, err := st.TryClaim("tree-db/treedb", 55, "5555555555555555555555555555555555555555", autoreview.ClaimOptions{
		Timeout: 5 * time.Minute,
		Now:     t0.Add(10 * time.Minute),
	})
	if err != nil || cExact.StaleReclaimed || cExact.Record.Status != autoreview.StatusRunning {
		t.Fatalf("exact 2*timeout boundary must not be stale: %+v err=%v", cExact, err)
	}
	cOver, err := st.TryClaim("tree-db/treedb", 55, "5555555555555555555555555555555555555555", autoreview.ClaimOptions{
		Timeout: 5 * time.Minute,
		Now:     t0.Add(10*time.Minute + time.Nanosecond),
	})
	if err != nil || cOver.Claimed || !cOver.StaleReclaimed || cOver.Record.Status != autoreview.StatusFailed {
		t.Fatalf("expected stale reclaim just past 2*timeout: %+v err=%v", cOver, err)
	}
}

func TestStore_OpenOnManagerValidationMultiHandleAndSyncFailureRecovery(t *testing.T) {
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	// Nil syncDurable must be rejected fail-closed.
	if _, err := autoreview.OpenOnManager(cs.CollectionManager(), nil, cs.WriteMutex()); err == nil {
		t.Fatalf("OpenOnManager with nil syncDurable succeeded; want error")
	}

	// Two independent Store handles attached to the same CollectionManager:
	// insert-if-absent ensures at most 1 claim winner and preserves first watermark.
	stA, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager A: %v", err)
	}
	defer func() { _ = stA.Close() }()
	stB, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager B: %v", err)
	}
	defer func() { _ = stB.Close() }()

	t0 := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)
	var claimWinners atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		st := stA
		if i%2 == 1 {
			st = stB
		}
		go func(store *autoreview.Store) {
			defer wg.Done()
			<-start
			out, cErr := store.TryClaim("tree-db/treedb", 77, "7777777777777777777777777777777777777777", autoreview.ClaimOptions{Now: t0})
			if cErr != nil {
				t.Errorf("multi-handle TryClaim: %v", cErr)
				return
			}
			if out.Claimed {
				claimWinners.Add(1)
			}
		}(st)
	}
	close(start)
	wg.Wait()
	if claimWinners.Load() != 1 {
		t.Fatalf("multi-handle TryClaim winners = %d, want 1", claimWinners.Load())
	}

	// Concurrent EnsureSkipBefore across two handles with distinct timestamps must
	// converge on one single winning watermark (never overwrite the winner).
	wmCh := make(chan time.Time, 2)
	var wmWG sync.WaitGroup
	wmStart := make(chan struct{})
	for idx, ts := range []time.Time{t0, t0.Add(30 * time.Minute)} {
		wmWG.Add(1)
		st := stA
		if idx == 1 {
			st = stB
		}
		go func(store *autoreview.Store, now time.Time) {
			defer wmWG.Done()
			<-wmStart
			wm, wErr := store.EnsureSkipBefore(now)
			if wErr != nil {
				t.Errorf("multi-handle EnsureSkipBefore: %v", wErr)
				return
			}
			wmCh <- wm
		}(st, ts)
	}
	close(wmStart)
	wmWG.Wait()
	close(wmCh)
	var gotWMs []time.Time
	for wm := range wmCh {
		gotWMs = append(gotWMs, wm)
	}
	if len(gotWMs) != 2 || !gotWMs[0].Equal(gotWMs[1]) {
		t.Fatalf("multi-handle EnsureSkipBefore diverged: %v", gotWMs)
	}

	// Sync-failure recovery for TryClaim and EnsureSkipBefore on a fresh ControlStore.
	cs2, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore 2: %v", err)
	}
	defer func() { _ = cs2.Close() }()

	var failSync atomic.Bool
	failSync.Store(true)
	syncErr := errors.New("injected disk checkpoint failure")
	flakySync := func() error {
		if failSync.Load() {
			return syncErr
		}
		return cs2.SyncDurable()
	}
	stFlaky, err := autoreview.OpenOnManager(cs2.CollectionManager(), flakySync, cs2.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager flaky: %v", err)
	}
	defer func() { _ = stFlaky.Close() }()

	// 1. TryClaim sync failure rolls back unconfirmed claim so retry wins.
	if out, err := stFlaky.TryClaim("tree-db/treedb", 88, "8888888888888888888888888888888888888888", autoreview.ClaimOptions{Now: t0}); err == nil || out.Claimed {
		t.Fatalf("expected error and Claimed=false on sync failure, got out=%+v err=%v", out, err)
	}
	failSync.Store(false)
	retryOut, err := stFlaky.TryClaim("tree-db/treedb", 88, "8888888888888888888888888888888888888888", autoreview.ClaimOptions{Now: t0.Add(time.Second)})
	if err != nil || !retryOut.Claimed {
		t.Fatalf("retry TryClaim after sync recovery failed: out=%+v err=%v", retryOut, err)
	}

	// 2. MarkResult back to StatusRunning clears CompletedAt/CompletedAtISO.
	doneRec, err := stFlaky.MarkResult(retryOut.Record.ID, autoreview.ResultUpdate{
		Status: autoreview.StatusCompleted,
		Now:    t0.Add(2 * time.Second),
	})
	if err != nil || doneRec.CompletedAt == 0 || doneRec.CompletedAtISO == "" {
		t.Fatalf("MarkResult completed: rec=%+v err=%v", doneRec, err)
	}
	reopenedRec, err := stFlaky.MarkResult(retryOut.Record.ID, autoreview.ResultUpdate{
		Status: autoreview.StatusRunning,
		Now:    t0.Add(3 * time.Second),
	})
	if err != nil || reopenedRec.CompletedAt != 0 || reopenedRec.CompletedAtISO != "" {
		t.Fatalf("MarkResult back to running must clear completion timestamps: rec=%+v err=%v", reopenedRec, err)
	}

	// 3. EnsureSkipBefore sync failure retries durability on next call while preserving T0.
	failSync.Store(true)
	if _, err := stFlaky.EnsureSkipBefore(t0); err == nil {
		t.Fatalf("expected EnsureSkipBefore error when sync fails")
	}
	// Still failing sync: second call MUST still error rather than returning nil without syncing.
	if _, err := stFlaky.EnsureSkipBefore(t0.Add(5 * time.Minute)); err == nil {
		t.Fatalf("expected EnsureSkipBefore retry error while sync is still failing")
	}
	failSync.Store(false)
	gotWM, err := stFlaky.EnsureSkipBefore(t0.Add(10 * time.Minute))
	if err != nil {
		t.Fatalf("EnsureSkipBefore after sync recovery: %v", err)
	}
	if !gotWM.Equal(t0) {
		t.Fatalf("EnsureSkipBefore after sync recovery = %v, want preserved T0 %v", gotWM, t0)
	}

	// 4. Stale-reclaim sync failure rolls back to running so the next poll retries
	// durability and preserves the StaleReclaimed signal.
	staleClaim, err := stFlaky.TryClaim("tree-db/treedb", 89, "8989898989898989898989898989898989898989", autoreview.ClaimOptions{
		Timeout: time.Minute,
		Now:     t0,
	})
	if err != nil || !staleClaim.Claimed {
		t.Fatalf("seed stale claim: claimed=%v err=%v", staleClaim.Claimed, err)
	}
	failSync.Store(true)
	if out, err := stFlaky.TryClaim("tree-db/treedb", 89, "8989898989898989898989898989898989898989", autoreview.ClaimOptions{
		Timeout: time.Minute,
		Now:     t0.Add(3 * time.Minute),
	}); err == nil || out.StaleReclaimed {
		t.Fatalf("expected error on stale-reclaim sync failure, got out=%+v err=%v", out, err)
	}
	failSync.Store(false)
	reclaimedOut, err := stFlaky.TryClaim("tree-db/treedb", 89, "8989898989898989898989898989898989898989", autoreview.ClaimOptions{
		Timeout: time.Minute,
		Now:     t0.Add(3*time.Minute + time.Second),
	})
	if err != nil || reclaimedOut.Claimed || !reclaimedOut.StaleReclaimed || reclaimedOut.Record.Status != autoreview.StatusFailed {
		t.Fatalf("retry stale reclaim after sync recovery failed: out=%+v err=%v", reclaimedOut, err)
	}
}

func TestStore_ListPropagatesCorruptRecordError(t *testing.T) {
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	st, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Inject a record whose pr_number field has the wrong JSON type (string instead of int)
	// so TreeDB TemplateV1 stores/indexes repo & status while decodeReviewRecordJSON fails.
	col, err := cs.CollectionManager().OpenCollection(autoreview.ColAutoReviews)
	if err != nil {
		t.Fatalf("OpenCollection: %v", err)
	}
	corruptPayload := []byte(`{"id":"tree-db/treedb#9@bad","repo":"tree-db/treedb","pr_number":"not-an-int","head_sha":"bad","status":"running","created_at":1700000000,"created_at_iso":"2026-12-14T15:00:00Z"}`)
	if _, err := doccodec.InsertJSON(col, []byte("tree-db/treedb#9@bad"), corruptPayload); err != nil {
		t.Fatalf("seed corrupt doc: %v", err)
	}
	// Indexed path must propagate decode error.
	if _, err := st.List(autoreview.ListFilter{Repo: "tree-db/treedb"}); err == nil {
		t.Fatalf("indexed List must return error on corrupt record")
	}
	// Full scan path must propagate decode error.
	if _, err := st.List(autoreview.ListFilter{}); err == nil {
		t.Fatalf("scan List must return error on corrupt record")
	}
}

func TestStore_CloseWaitsForInFlightSync(t *testing.T) {
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	inSync := make(chan struct{})
	releaseSync := make(chan struct{})
	var syncDone atomic.Bool
	blockingSync := func() error {
		close(inSync)
		<-releaseSync
		err := cs.SyncDurable()
		syncDone.Store(true)
		return err
	}

	st, err := autoreview.OpenOnManager(cs.CollectionManager(), blockingSync, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}

	claimErrCh := make(chan error, 1)
	go func() {
		_, cErr := st.TryClaim("tree-db/treedb", 91, "9191919191919191919191919191919191919191", autoreview.ClaimOptions{
			Now: time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC),
		})
		claimErrCh <- cErr
	}()

	<-inSync
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- st.Close()
	}()

	// Close must block until the in-flight sync finishes rather than returning early.
	select {
	case cErr := <-closeDone:
		t.Fatalf("Close returned while in-flight sync was still running (err=%v, syncDone=%v)", cErr, syncDone.Load())
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseSync)
	if err := <-claimErrCh; err != nil {
		t.Fatalf("in-flight TryClaim failed: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !syncDone.Load() {
		t.Fatalf("expected in-flight sync to complete before Close returned")
	}
}

func TestStore_MultiHandleStaleReclaimVsMarkResultSerialization(t *testing.T) {
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer func() { _ = cs.Close() }()

	stA, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager A: %v", err)
	}
	defer func() { _ = stA.Close() }()
	stB, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager B: %v", err)
	}
	defer func() { _ = stB.Close() }()

	t0 := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	for i := 0; i < 25; i++ {
		sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + string(rune('a'+(i/10))) + string(rune('0'+(i%10)))
		claim, err := stA.TryClaim("tree-db/treedb", 200+i, sha, autoreview.ClaimOptions{
			Mode:    "comment",
			Runner:  "agy",
			Timeout: time.Minute,
			Now:     t0,
		})
		if err != nil || !claim.Claimed {
			t.Fatalf("iter %d initial claim: claimed=%v err=%v", i, claim.Claimed, err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			// Handle A attempts stale reclamation past 2*timeout.
			if _, rErr := stA.TryClaim("tree-db/treedb", 200+i, sha, autoreview.ClaimOptions{
				Timeout: time.Minute,
				Now:     t0.Add(3 * time.Minute),
			}); rErr != nil {
				t.Errorf("iter %d stale TryClaim: %v", i, rErr)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			// Handle B concurrently completes the review with findings + GitHub review ID.
			if _, mErr := stB.MarkResult(claim.Record.ID, autoreview.ResultUpdate{
				Status:         autoreview.StatusCompleted,
				FindingsCount:  1,
				GitHubReviewID: int64(500 + i),
				PostedURL:      "https://github.com/tree-db/treedb/pull/200#pullrequestreview-500",
				Now:            t0.Add(3*time.Minute + time.Millisecond),
			}); mErr != nil {
				t.Errorf("iter %d MarkResult: %v", i, mErr)
			}
		}()
		close(start)
		wg.Wait()

		// Because manager-wide serialization orders the two RMWs strictly, a completed
		// review can NEVER be overwritten by a stale failed snapshot:
		// - If MarkResult ran first, TryClaim observes StatusCompleted and does NOT reclaim.
		// - If TryClaim reclaimed first, MarkResult runs strictly after and persists StatusCompleted.
		got, found, err := stA.Get(claim.Record.ID)
		if err != nil || !found {
			t.Fatalf("iter %d Get: found=%v err=%v", i, found, err)
		}
		if got.Status != autoreview.StatusCompleted || got.GitHubReviewID != int64(500+i) || got.StaleReclaimed {
			t.Fatalf("iter %d completed record was clobbered by stale reclaim: %+v", i, got)
		}
	}
}

func TestStore_TryClaim_ForceRetryFailed(t *testing.T) {
	t.Parallel()

	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	baseSHA := strings.Repeat("a", 40)

	// 1. Exhausted terminal failed record (RetryCount=3, RetryAfter=0).
	head1 := strings.Repeat("1", 40)
	c1, err := st.TryClaim("tree-db/demo", 1, head1, autoreview.ClaimOptions{BaseSHA: baseSHA, Mode: "shadow", Now: t0})
	if err != nil || !c1.Claimed {
		t.Fatalf("seed c1: claimed=%v err=%v", c1.Claimed, err)
	}
	if _, err := st.MarkResult(c1.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       "shadow",
		Error:      "exhausted",
		RetryCount: 3,
		RetryAfter: 0,
		Now:        t0,
	}); err != nil {
		t.Fatalf("MarkResult c1: %v", err)
	}
	if out, err := st.TryClaim("tree-db/demo", 1, head1, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "shadow",
		AllowRetryFailed: true,
		ForceRetryFailed: false,
		Now:              t0.Add(time.Hour),
	}); err != nil || out.Claimed {
		t.Fatalf("expected non-forced retry on exhausted failure to stay blocked, claimed=%v err=%v", out.Claimed, err)
	}
	if out, err := st.TryClaim("tree-db/demo", 1, head1, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "shadow",
		AllowRetryFailed: true,
		ForceRetryFailed: true,
		Now:              t0.Add(time.Hour),
	}); err != nil || !out.Claimed || out.Record.Status != autoreview.StatusRunning || out.Record.RetryCount != 3 || out.PreviousFailed == nil {
		t.Fatalf("expected ForceRetryFailed to reclaim exhausted failure preserving RetryCount=3, out=%+v err=%v", out, err)
	} else if out.Record.ClaimToken == "" || out.Record.ClaimToken == c1.Record.ClaimToken {
		t.Fatalf("expected fresh ClaimToken on ForceRetryFailed reclaim: old=%q new=%q", c1.Record.ClaimToken, out.Record.ClaimToken)
	}

	// 2. StaleReclaimed failed record stays blocked when ForceRetryFailed=false,
	//    and is safely reclaimed with a fresh ClaimToken when ForceRetryFailed=true.
	head2 := strings.Repeat("2", 40)
	c2, err := st.TryClaim("tree-db/demo", 2, head2, autoreview.ClaimOptions{BaseSHA: baseSHA, Mode: "comment", Now: t0})
	if err != nil || !c2.Claimed || c2.Record.ClaimToken == "" {
		t.Fatalf("seed c2: claimed=%v token=%q err=%v", c2.Claimed, c2.Record.ClaimToken, err)
	}
	if _, err := st.MarkResult(c2.Record.ID, autoreview.ResultUpdate{
		Status:         autoreview.StatusFailed,
		Mode:           "comment",
		StaleReclaimed: true,
		Error:          "stale",
		RetryCount:     1,
		RetryAfter:     t0.Unix(),
		Now:            t0,
	}); err != nil {
		t.Fatalf("MarkResult c2: %v", err)
	}
	if out, err := st.TryClaim("tree-db/demo", 2, head2, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "comment",
		AllowRetryFailed: true,
		ForceRetryFailed: false,
		Now:              t0.Add(time.Minute),
	}); err != nil || out.Claimed || !out.Record.StaleReclaimed {
		t.Fatalf("expected non-forced retry to remain blocked on StaleReclaimed failure, out=%+v err=%v", out, err)
	}
	// Preserve ForceRetryFailed: true, AllowRetryFailed: false behavior on StaleReclaimed records.
	if out, err := st.TryClaim("tree-db/demo", 2, head2, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "comment",
		AllowRetryFailed: false,
		ForceRetryFailed: true,
		Now:              t0, // identical timestamp must still mint a distinct ClaimToken
	}); err != nil || !out.Claimed || out.Record.Status != autoreview.StatusRunning || out.Record.StaleReclaimed || out.PreviousFailed == nil || !out.PreviousFailed.StaleReclaimed {
		t.Fatalf("expected ForceRetryFailed=true to reclaim StaleReclaimed failure, out=%+v err=%v", out, err)
	} else if out.Record.ClaimToken == "" || out.Record.ClaimToken == c2.Record.ClaimToken {
		t.Fatalf("expected distinct ClaimToken on StaleReclaimed force-retry: old=%q new=%q", c2.Record.ClaimToken, out.Record.ClaimToken)
	}

	// 3. StatusSkipped can be force-reclaimed, but non-forced stays blocked.
	head3 := strings.Repeat("3", 40)
	c3, err := st.TryClaim("tree-db/demo", 3, head3, autoreview.ClaimOptions{BaseSHA: baseSHA, Mode: "shadow", Now: t0})
	if err != nil || !c3.Claimed {
		t.Fatalf("seed c3: claimed=%v err=%v", c3.Claimed, err)
	}
	if _, err := st.MarkResult(c3.Record.ID, autoreview.ResultUpdate{
		Status: autoreview.StatusSkipped,
		Mode:   "shadow",
		Error:  "superseded",
		Now:    t0,
	}); err != nil {
		t.Fatalf("MarkResult c3: %v", err)
	}
	if out, err := st.TryClaim("tree-db/demo", 3, head3, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "shadow",
		AllowRetryFailed: true,
		ForceRetryFailed: false,
		Now:              t0.Add(time.Minute),
	}); err != nil || out.Claimed {
		t.Fatalf("expected non-forced retry on skipped to stay blocked, claimed=%v err=%v", out.Claimed, err)
	}
	if out, err := st.TryClaim("tree-db/demo", 3, head3, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "shadow",
		ForceRetryFailed: true,
		Now:              t0.Add(time.Minute),
	}); err != nil || !out.Claimed || out.Record.Status != autoreview.StatusRunning {
		t.Fatalf("expected ForceRetryFailed to reclaim skipped record, out=%+v err=%v", out, err)
	}

	// 4. Active non-stale StatusRunning is NEVER stolen.
	if out, err := st.TryClaim("tree-db/demo", 3, head3, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "shadow",
		Timeout:          8 * time.Minute,
		ForceRetryFailed: true,
		Now:              t0.Add(2 * time.Minute),
	}); err != nil || out.Claimed {
		t.Fatalf("expected active running record not to be stolen, out=%+v err=%v", out, err)
	}

	// 5. Terminal non-failed/non-skipped statuses are NEVER overwritten.
	for i, status := range []string{
		autoreview.StatusCompleted,
		autoreview.StatusShadow,
		autoreview.StatusDryRun,
		autoreview.StatusSkippedAlreadyPosted,
	} {
		head := fmt.Sprintf("%040x", 0x10+i)
		c, err := st.TryClaim("tree-db/demo", 10+i, head, autoreview.ClaimOptions{BaseSHA: baseSHA, Mode: "shadow", Now: t0})
		if err != nil || !c.Claimed {
			t.Fatalf("seed %s: claimed=%v err=%v", status, c.Claimed, err)
		}
		if _, err := st.MarkResult(c.Record.ID, autoreview.ResultUpdate{Status: status, Mode: "shadow", Now: t0}); err != nil {
			t.Fatalf("MarkResult %s: %v", status, err)
		}
		if out, err := st.TryClaim("tree-db/demo", 10+i, head, autoreview.ClaimOptions{
			BaseSHA:          baseSHA,
			Mode:             "shadow",
			ForceRetryFailed: true,
			Now:              t0.Add(time.Hour),
		}); err != nil || out.Claimed || out.Record.Status != status {
			t.Fatalf("expected ForceRetryFailed not to overwrite %s, out=%+v err=%v", status, out, err)
		}
	}
}

func TestStore_MarkResult_ClaimTokenFence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st, err := autoreview.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	t0 := time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC)
	baseSHA := strings.Repeat("b", 40)
	headSHA := strings.Repeat("c", 40)

	// 1. Initial claim mints a non-empty ClaimToken and VerifyActiveClaim succeeds.
	c1, err := st.TryClaim("tree-db/demo", 845, headSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    "comment",
		Timeout: time.Minute,
		Now:     t0,
	})
	if err != nil || !c1.Claimed || c1.Record.ClaimToken == "" {
		t.Fatalf("initial TryClaim: claimed=%v token=%q err=%v", c1.Claimed, c1.Record.ClaimToken, err)
	}
	tok1 := c1.Record.ClaimToken
	recID := c1.Record.ID

	if err := st.VerifyActiveClaim(recID, tok1); err != nil {
		t.Fatalf("VerifyActiveClaim(tok1) = %v, want nil", err)
	}
	if err := st.VerifyActiveClaim(recID, "wrong-token"); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("VerifyActiveClaim(wrong) = %v, want ErrClaimSuperseded", err)
	}
	if err := st.VerifyActiveClaim(recID, ""); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("VerifyActiveClaim(empty) = %v, want ErrClaimSuperseded", err)
	}
	if err := st.VerifyActiveClaim("tree-db/demo#999@"+headSHA, tok1); !errors.Is(err, autoreview.ErrReviewNotFound) {
		t.Fatalf("VerifyActiveClaim(missing) = %v, want ErrReviewNotFound", err)
	}

	// Mismatched ExpectedClaimToken must abort without mutating the record.
	if _, err := st.MarkResult(recID, autoreview.ResultUpdate{
		ExpectedClaimToken: "wrong-token",
		Status:             autoreview.StatusCompleted,
		Summary:            "should not apply",
		Now:                t0.Add(time.Second),
	}); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("MarkResult(wrong-token) = %v, want ErrClaimSuperseded", err)
	}
	got, found, err := st.Get(recID)
	if err != nil || !found || got.Status != autoreview.StatusRunning || got.ClaimToken != tok1 || got.Summary != "" {
		t.Fatalf("record mutated after ErrClaimSuperseded: found=%v rec=%+v err=%v", found, got, err)
	}

	// 2. Stale reclaim transitions running -> failed (StaleReclaimed=true) and mints a fresh ClaimToken.
	staleTime := t0.Add(3 * time.Minute)
	staleOut, err := st.TryClaim("tree-db/demo", 845, headSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    "comment",
		Timeout: time.Minute,
		Now:     staleTime,
	})
	if err != nil || staleOut.Claimed || !staleOut.StaleReclaimed {
		t.Fatalf("stale TryClaim: out=%+v err=%v", staleOut, err)
	}
	tok2 := staleOut.Record.ClaimToken
	if tok2 == "" || tok2 == tok1 {
		t.Fatalf("expected fresh ClaimToken on stale reclaim: tok1=%q tok2=%q", tok1, tok2)
	}
	if err := st.VerifyActiveClaim(recID, tok1); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("VerifyActiveClaim(tok1) after stale reclaim = %v, want ErrClaimSuperseded", err)
	}
	if err := st.VerifyActiveClaim(recID, tok2); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("VerifyActiveClaim(tok2) on StatusFailed = %v, want ErrClaimSuperseded", err)
	}
	if _, err := st.MarkResult(recID, autoreview.ResultUpdate{
		ExpectedClaimToken: tok1,
		Status:             autoreview.StatusCompleted,
		Summary:            "zombie after stale reclaim",
		Now:                staleTime,
	}); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("zombie MarkResult(tok1) after stale reclaim = %v, want ErrClaimSuperseded", err)
	}

	// 3. ForceRetryFailed reclaims StaleReclaimed with identical Now and mints a third distinct ClaimToken.
	c3, err := st.TryClaim("tree-db/demo", 845, headSHA, autoreview.ClaimOptions{
		BaseSHA:          baseSHA,
		Mode:             "comment",
		Timeout:          time.Minute,
		ForceRetryFailed: true,
		Now:              staleTime,
	})
	if err != nil || !c3.Claimed || c3.Record.Status != autoreview.StatusRunning || c3.Record.StaleReclaimed {
		t.Fatalf("ForceRetryFailed TryClaim: out=%+v err=%v", c3, err)
	}
	tok3 := c3.Record.ClaimToken
	if tok3 == "" || tok3 == tok1 || tok3 == tok2 {
		t.Fatalf("expected distinct ClaimToken on force reclaim: tok1=%q tok2=%q tok3=%q", tok1, tok2, tok3)
	}
	if err := st.VerifyActiveClaim(recID, tok3); err != nil {
		t.Fatalf("VerifyActiveClaim(tok3) = %v, want nil", err)
	}

	// Superseded tokens (tok1, tok2) cannot overwrite attempt 3.
	for _, oldTok := range []string{tok1, tok2} {
		if _, err := st.MarkResult(recID, autoreview.ResultUpdate{
			ExpectedClaimToken: oldTok,
			Status:             autoreview.StatusFailed,
			Summary:            "zombie overwrite",
			Error:              "stale error",
			Now:                staleTime.Add(time.Second),
		}); !errors.Is(err, autoreview.ErrClaimSuperseded) {
			t.Fatalf("MarkResult(oldTok=%q) = %v, want ErrClaimSuperseded", oldTok, err)
		}
	}

	// Active token tok3 succeeds and preserves ClaimToken across MarkResult + reopen.
	doneRec, err := st.MarkResult(recID, autoreview.ResultUpdate{
		ExpectedClaimToken: tok3,
		Status:             autoreview.StatusCompleted,
		Summary:            "attempt 3 completed",
		GitHubReviewID:     84501,
		Now:                staleTime.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("MarkResult(tok3): %v", err)
	}
	if doneRec.Status != autoreview.StatusCompleted || doneRec.ClaimToken != tok3 || doneRec.Summary != "attempt 3 completed" {
		t.Fatalf("unexpected completed record: %+v", doneRec)
	}
	if err := st.VerifyActiveClaim(recID, tok3); !errors.Is(err, autoreview.ErrClaimSuperseded) {
		t.Fatalf("VerifyActiveClaim(tok3) after completion = %v, want ErrClaimSuperseded", err)
	}

	// Legacy unfenced MarkResult (ExpectedClaimToken == "") remains backward-compatible and preserves ClaimToken.
	legacyRec, err := st.MarkResult(recID, autoreview.ResultUpdate{
		Status:         autoreview.StatusCompleted,
		Summary:        "legacy unfenced update",
		GitHubReviewID: 84502,
		Now:            staleTime.Add(3 * time.Second),
	})
	if err != nil {
		t.Fatalf("legacy unfenced MarkResult: %v", err)
	}
	if legacyRec.ClaimToken != tok3 || legacyRec.Summary != "legacy unfenced update" || legacyRec.GitHubReviewID != 84502 {
		t.Fatalf("legacy unfenced MarkResult mismatch: %+v", legacyRec)
	}

	// Reopen store and verify claim_token persisted cleanly via jsoncodec/jsonparser.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := autoreview.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	reopened, found, err := st2.Get(recID)
	if err != nil || !found {
		t.Fatalf("Get after reopen: found=%v err=%v", found, err)
	}
	if reopened.ClaimToken != tok3 || reopened.Summary != "legacy unfenced update" || reopened.GitHubReviewID != 84502 {
		t.Fatalf("reopened record mismatch: %+v", reopened)
	}
}

func TestStore_ListPagePaginationAndFilters(t *testing.T) {
	t.Parallel()

	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	type seed struct {
		repo     string
		pr       int
		headSHA  string
		baseSHA  string
		title    string
		runner   string
		provider string
		model    string
		effort   string
		mode     string
		traceID  string
		status   string
		summary  string
		errMsg   string
		created  time.Time
		findings int
	}
	seeds := []seed{
		{
			repo: "tree-db/alpha", pr: 11,
			headSHA: "aaaa1111" + strings.Repeat("0", 32),
			baseSHA: "bbbb1111" + strings.Repeat("0", 32),
			title:   "Fix compaction race", runner: "agy", model: "gemini-2.5-pro",
			status: autoreview.StatusCompleted, summary: "Clean compaction fix",
			created: t0.Add(1 * time.Minute), findings: 1,
		},
		{
			repo: "tree-db/alpha", pr: 22,
			headSHA: "aaaa2222" + strings.Repeat("0", 32),
			baseSHA: "bbbb2222" + strings.Repeat("0", 32),
			title:   "Add pagination API", runner: "claude", model: "claude-sonnet-4",
			status: autoreview.StatusShadow, summary: "Looks solid",
			created: t0.Add(2 * time.Minute), findings: 0,
		},
		{
			repo: "tree-db/beta", pr: 33,
			headSHA: "cccc3333" + strings.Repeat("0", 32),
			baseSHA: "dddd3333" + strings.Repeat("0", 32),
			title:   "Refactor WAL replay", runner: "agy", model: "gemini-2.5-flash",
			status: autoreview.StatusFailed, errMsg: "upstream quota exhausted",
			created: t0.Add(3 * time.Minute),
		},
		{
			repo: "tree-db/beta", pr: 44,
			headSHA: "cccc4444" + strings.Repeat("0", 32),
			baseSHA: "dddd4444" + strings.Repeat("0", 32),
			title:   "Tune cache threshold", runner: "claude", model: "claude-sonnet-4",
			status: autoreview.StatusCompleted, summary: "Minor doc nit",
			created: t0.Add(4 * time.Minute), findings: 2,
		},
		{
			repo: "tree-db/alpha", pr: 55,
			headSHA: "eeee5555" + strings.Repeat("0", 32),
			baseSHA: "ffff5555" + strings.Repeat("0", 32),
			title:   "Remove legacy slab", runner: "codex", provider: "openai", model: "gpt-5", effort: "high", mode: "comment", traceID: "trace-55-abcdef",
			status: autoreview.StatusDryRun, summary: "Verified removal",
			created: t0.Add(5 * time.Minute),
		},
	}

	ids := make([]string, len(seeds))
	for i, sd := range seeds {
		mode := sd.mode
		if mode == "" {
			mode = "shadow"
		}
		out, err := st.TryClaim(sd.repo, sd.pr, sd.headSHA, autoreview.ClaimOptions{
			BaseSHA:  sd.baseSHA,
			PRTitle:  sd.title,
			Mode:     mode,
			Runner:   sd.runner,
			Provider: sd.provider,
			Model:    sd.model,
			Effort:   sd.effort,
			TraceID:  sd.traceID,
			Now:      sd.created,
		})
		if err != nil || !out.Claimed {
			t.Fatalf("seed %d TryClaim: claimed=%v err=%v", i, out.Claimed, err)
		}
		if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
			Status:        sd.status,
			TraceID:       sd.traceID,
			FindingsCount: sd.findings,
			Summary:       sd.summary,
			Error:         sd.errMsg,
			Now:           sd.created.Add(time.Second),
		}); err != nil {
			t.Fatalf("seed %d MarkResult: %v", i, err)
		}
		ids[i] = out.Record.ID
	}

	// Pagination: newest first is [4, 3, 2, 1, 0].
	p1, tot1, err := st.ListPage(autoreview.ListFilter{Limit: 2, Offset: 0})
	if err != nil || tot1 != 5 || len(p1) != 2 || p1[0].ID != ids[4] || p1[1].ID != ids[3] {
		t.Fatalf("page 1 = len=%d total=%d ids=%v err=%v", len(p1), tot1, []string{p1[0].ID, p1[1].ID}, err)
	}
	p2, tot2, err := st.ListPage(autoreview.ListFilter{Limit: 2, Offset: 2})
	if err != nil || tot2 != 5 || len(p2) != 2 || p2[0].ID != ids[2] || p2[1].ID != ids[1] {
		t.Fatalf("page 2 = len=%d total=%d err=%v", len(p2), tot2, err)
	}
	p3, tot3, err := st.ListPage(autoreview.ListFilter{Limit: 2, Offset: 4})
	if err != nil || tot3 != 5 || len(p3) != 1 || p3[0].ID != ids[0] {
		t.Fatalf("page 3 = len=%d total=%d err=%v", len(p3), tot3, err)
	}
	pEmpty, totEmpty, err := st.ListPage(autoreview.ListFilter{Limit: 2, Offset: 10})
	if err != nil || totEmpty != 5 || len(pEmpty) != 0 {
		t.Fatalf("page past end = len=%d total=%d err=%v", len(pEmpty), totEmpty, err)
	}
	// Negative offset clamps to 0.
	pNeg, totNeg, err := st.ListPage(autoreview.ListFilter{Limit: 1, Offset: -5})
	if err != nil || totNeg != 5 || len(pNeg) != 1 || pNeg[0].ID != ids[4] {
		t.Fatalf("negative offset = len=%d total=%d err=%v", len(pNeg), totNeg, err)
	}
	// List delegates cleanly to ListPage.
	delegated, err := st.List(autoreview.ListFilter{Limit: 2, Offset: 2})
	if err != nil || len(delegated) != 2 || delegated[0].ID != p2[0].ID || delegated[1].ID != p2[1].ID {
		t.Fatalf("List delegation mismatch: %+v vs %+v (err=%v)", delegated, p2, err)
	}

	// HeadSHA prefix vs exact match.
	shaPref, totPref, err := st.ListPage(autoreview.ListFilter{HeadSHA: "AAAA"})
	if err != nil || totPref != 2 || len(shaPref) != 2 || shaPref[0].ID != ids[1] || shaPref[1].ID != ids[0] {
		t.Fatalf("HeadSHA prefix AAAA = len=%d total=%d err=%v", len(shaPref), totPref, err)
	}
	shaExact, totExact, err := st.ListPage(autoreview.ListFilter{HeadSHA: seeds[2].headSHA})
	if err != nil || totExact != 1 || len(shaExact) != 1 || shaExact[0].ID != ids[2] {
		t.Fatalf("HeadSHA exact = len=%d total=%d err=%v", len(shaExact), totExact, err)
	}

	// Runner & Model filters (case-insensitive).
	byRunner, totRunner, err := st.ListPage(autoreview.ListFilter{Runner: "CLAUDE"})
	if err != nil || totRunner != 2 || len(byRunner) != 2 {
		t.Fatalf("Runner=CLAUDE = len=%d total=%d err=%v", len(byRunner), totRunner, err)
	}
	byModel, totModel, err := st.ListPage(autoreview.ListFilter{Model: "Gemini-2.5-Flash"})
	if err != nil || totModel != 1 || byModel[0].ID != ids[2] {
		t.Fatalf("Model=Gemini-2.5-Flash = len=%d total=%d err=%v", len(byModel), totModel, err)
	}

	// PR filter.
	byPR, totPR, err := st.ListPage(autoreview.ListFilter{PRNumber: 33})
	if err != nil || totPR != 1 || byPR[0].ID != ids[2] {
		t.Fatalf("PRNumber=33 = len=%d total=%d err=%v", len(byPR), totPR, err)
	}

	// Query substring matching across fields.
	queryCases := []struct {
		q      string
		wantID string
	}{
		{"tree-db/beta", ""}, // matches 2 records
		{"#33", ids[2]},
		{"44", ids[3]},
		{"compaction race", ids[0]},
		{"dddd4444", ids[3]}, // base SHA
		{"eeee5555", ids[4]}, // head SHA
		{"minor doc nit", ids[3]},
		{"quota exhausted", ids[2]},
		{"codex", ids[4]},
		{"gpt-5", ids[4]},
		{"openai", ids[4]},
		{"high", ids[4]},
		{"comment", ids[4]},
		{"dry_run", ids[4]},
		{"trace-55-abcdef", ids[4]},
	}
	for _, tc := range queryCases {
		got, tot, err := st.ListPage(autoreview.ListFilter{Query: tc.q})
		if err != nil {
			t.Fatalf("ListPage(Query=%q): %v", tc.q, err)
		}
		if tc.wantID == "" {
			if tot != 2 {
				t.Fatalf("Query=%q total=%d, want 2", tc.q, tot)
			}
			continue
		}
		if tot != 1 || len(got) != 1 || got[0].ID != tc.wantID {
			t.Fatalf("Query=%q got total=%d len=%d (want %s)", tc.q, tot, len(got), tc.wantID)
		}
	}

	// SinceUnix filter.
	bySince, totSince, err := st.ListPage(autoreview.ListFilter{SinceUnix: t0.Add(4 * time.Minute).Unix()})
	if err != nil || totSince != 2 || len(bySince) != 2 || bySince[0].ID != ids[4] || bySince[1].ID != ids[3] {
		t.Fatalf("SinceUnix filter = len=%d total=%d err=%v", len(bySince), totSince, err)
	}

	// Summarize respects shared filters and keeps ByRunnerModel non-nil when empty.
	sumFiltered, err := st.Summarize(autoreview.ListFilter{Runner: "agy", Query: "quota"})
	if err != nil {
		t.Fatalf("Summarize filtered: %v", err)
	}
	if sumFiltered.Counts.Total != 1 || sumFiltered.Counts.Failed != 1 || len(sumFiltered.ByRunnerModel) != 1 {
		t.Fatalf("Summarize filtered mismatch: %+v", sumFiltered)
	}
	sumEmpty, err := st.Summarize(autoreview.ListFilter{Query: "does-not-exist-xyz"})
	if err != nil {
		t.Fatalf("Summarize empty: %v", err)
	}
	if sumEmpty.Counts.Total != 0 || sumEmpty.ByRunnerModel == nil || len(sumEmpty.ByRunnerModel) != 0 {
		t.Fatalf("Summarize empty must have non-nil empty ByRunnerModel: %+v", sumEmpty)
	}
}

func TestStore_ListPageAndSummarize_EmptyModel(t *testing.T) {
	t.Parallel()

	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	type seed struct {
		pr     int
		sha    string
		runner string
		model  string
		status string
	}
	seeds := []seed{
		{pr: 1, sha: strings.Repeat("1", 40), runner: "pi", model: "", status: autoreview.StatusCompleted},
		{pr: 2, sha: strings.Repeat("2", 40), runner: "pi", model: "gpt-5", status: autoreview.StatusCompleted},
		{pr: 3, sha: strings.Repeat("3", 40), runner: "", model: "", status: autoreview.StatusFailed},
		{pr: 4, sha: strings.Repeat("4", 40), runner: "codex", model: "o3", status: autoreview.StatusShadow},
	}
	for i, sd := range seeds {
		out, err := st.TryClaim("tree-db/alpha", sd.pr, sd.sha, autoreview.ClaimOptions{
			Mode:   "shadow",
			Runner: sd.runner,
			Model:  sd.model,
			Now:    t0.Add(time.Duration(i+1) * time.Minute),
		})
		if err != nil || !out.Claimed {
			t.Fatalf("seed %d TryClaim: claimed=%v err=%v", i, out.Claimed, err)
		}
		if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
			Status: sd.status,
			Now:    t0.Add(time.Duration(i+1)*time.Minute + time.Second),
		}); err != nil {
			t.Fatalf("seed %d MarkResult: %v", i, err)
		}
	}

	// EmptyModel=true without runner matches ONLY records with blank model (PR #3 and PR #1).
	emptyAll, totEmptyAll, err := st.ListPage(autoreview.ListFilter{EmptyModel: true})
	if err != nil || totEmptyAll != 2 || len(emptyAll) != 2 || emptyAll[0].PRNumber != 3 || emptyAll[1].PRNumber != 1 {
		t.Fatalf("ListPage(EmptyModel=true) = len=%d total=%d items=%+v err=%v", len(emptyAll), totEmptyAll, emptyAll, err)
	}
	sumEmptyAll, err := st.Summarize(autoreview.ListFilter{EmptyModel: true})
	if err != nil || sumEmptyAll.Counts.Total != 2 || sumEmptyAll.Counts.Completed != 1 || sumEmptyAll.Counts.Failed != 1 {
		t.Fatalf("Summarize(EmptyModel=true) = %+v err=%v", sumEmptyAll, err)
	}

	// Runner="pi" + EmptyModel=true matches ONLY (pi, "") (PR #1).
	piEmpty, totPiEmpty, err := st.ListPage(autoreview.ListFilter{Runner: "pi", EmptyModel: true})
	if err != nil || totPiEmpty != 1 || len(piEmpty) != 1 || piEmpty[0].PRNumber != 1 {
		t.Fatalf("ListPage(Runner=pi, EmptyModel=true) = len=%d total=%d items=%+v err=%v", len(piEmpty), totPiEmpty, piEmpty, err)
	}
	sumPiEmpty, err := st.Summarize(autoreview.ListFilter{Runner: "pi", EmptyModel: true})
	if err != nil || sumPiEmpty.Counts.Total != 1 || len(sumPiEmpty.ByRunnerModel) != 1 || sumPiEmpty.ByRunnerModel[0].Model != "" {
		t.Fatalf("Summarize(Runner=pi, EmptyModel=true) = %+v err=%v", sumPiEmpty, err)
	}

	// Runner="pi" with EmptyModel=false and Model="" matches ALL models for pi (PR #2 and PR #1).
	piAll, totPiAll, err := st.ListPage(autoreview.ListFilter{Runner: "pi"})
	if err != nil || totPiAll != 2 || len(piAll) != 2 || piAll[0].PRNumber != 2 || piAll[1].PRNumber != 1 {
		t.Fatalf("ListPage(Runner=pi) = len=%d total=%d items=%+v err=%v", len(piAll), totPiAll, piAll, err)
	}
	sumPiAll, err := st.Summarize(autoreview.ListFilter{Runner: "pi"})
	if err != nil || sumPiAll.Counts.Total != 2 || len(sumPiAll.ByRunnerModel) != 2 {
		t.Fatalf("Summarize(Runner=pi) = %+v err=%v", sumPiAll, err)
	}

	// Combining non-empty Model with EmptyModel=true returns ErrInvalidFilter on both ListPage and Summarize.
	if _, _, err := st.ListPage(autoreview.ListFilter{Model: "gpt-5", EmptyModel: true}); !errors.Is(err, autoreview.ErrInvalidFilter) {
		t.Fatalf("ListPage(Model+EmptyModel) err = %v, want ErrInvalidFilter", err)
	}
	if _, err := st.Summarize(autoreview.ListFilter{Model: "gpt-5", EmptyModel: true}); !errors.Is(err, autoreview.ErrInvalidFilter) {
		t.Fatalf("Summarize(Model+EmptyModel) err = %v, want ErrInvalidFilter", err)
	}

	// Invalid repo filter also wraps ErrInvalidFilter on both ListPage and Summarize.
	if _, _, err := st.ListPage(autoreview.ListFilter{Repo: "https://github.com/"}); !errors.Is(err, autoreview.ErrInvalidFilter) {
		t.Fatalf("ListPage(invalid repo) err = %v, want ErrInvalidFilter", err)
	}
	if _, err := st.Summarize(autoreview.ListFilter{Repo: "https://github.com/"}); !errors.Is(err, autoreview.ErrInvalidFilter) {
		t.Fatalf("Summarize(invalid repo) err = %v, want ErrInvalidFilter", err)
	}
}
