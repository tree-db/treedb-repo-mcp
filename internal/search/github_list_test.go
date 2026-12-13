package search_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openGHListTestStore(t testing.TB, withEmbedder bool) *store.Store {
	t.Helper()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "acme/demo"
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	// Force multi-chunking on moderate-length issue bodies.
	cfg.ChunkSizeRunes = 300
	cfg.ChunkOverlapRunes = 40
	if withEmbedder {
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		}
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestListGitHubOpenFiltersDedupAndSort(t *testing.T) {
	ctx := context.Background()
	st := openGHListTestStore(t, false)

	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	longBody := "Lead chunk zero description for multi-chunk issue #101. " +
		strings.Repeat("Detailed technical discussion sentence for chunk splitting verification. ", 25)

	items := []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "I_101",
			Number:    101,
			Title:     "Multi-chunk open bug",
			Body:      longBody,
			State:     "open",
			Author:    "Alice",
			URL:       "https://github.com/acme/demo/issues/101",
			Labels:    []string{"Bug", "P1"},
			CreatedAt: base.Add(-48 * time.Hour),
			UpdatedAt: base.Add(-2 * time.Hour),
		},
		{
			Kind:      "pr",
			NodeID:    "PR_102",
			Number:    102,
			Title:     "Open PR with tied timestamp (lower number)",
			Body:      "PR 102 body text.",
			State:     "open",
			Author:    "Bob",
			URL:       "https://github.com/acme/demo/pull/102",
			Labels:    []string{"enhancement"},
			CreatedAt: base.Add(-24 * time.Hour),
			UpdatedAt: base, // ties with #105
		},
		{
			Kind:      "pr",
			NodeID:    "PR_105",
			Number:    105,
			Title:     "Open PR with tied timestamp (higher number)",
			Body:      "PR 105 body text.",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/acme/demo/pull/105",
			Labels:    []string{"bug", "perf"},
			CreatedAt: base.Add(-12 * time.Hour),
			UpdatedAt: base, // ties with #102; #105 must sort before #102
		},
		{
			Kind:        "issue",
			NodeID:      "I_103",
			Number:      103,
			Title:       "Bot-opened dependency bump",
			Body:        "Automated bump body.",
			State:       "open",
			Author:      "dependabot[bot]",
			AuthorIsBot: true,
			URL:         "https://github.com/acme/demo/issues/103",
			Labels:      []string{"dependencies"},
			CreatedAt:   base.Add(-6 * time.Hour),
			UpdatedAt:   base.Add(-1 * time.Hour),
		},
		{
			Kind:      "issue",
			NodeID:    "I_90",
			Number:    90,
			Title:     "Closed historical issue",
			Body:      "Already resolved.",
			State:     "closed",
			Author:    "alice",
			URL:       "https://github.com/acme/demo/issues/90",
			Labels:    []string{"bug"},
			CreatedAt: base.Add(-100 * time.Hour),
			UpdatedAt: base.Add(-90 * time.Hour),
		},
		{
			Kind:      "pr",
			NodeID:    "PR_91",
			Number:    91,
			Title:     "Merged historical PR",
			Body:      "Merged change.",
			State:     "merged",
			Author:    "bob",
			URL:       "https://github.com/acme/demo/pull/91",
			Labels:    []string{"perf"},
			CreatedAt: base.Add(-80 * time.Hour),
			UpdatedAt: base.Add(-70 * time.Hour),
		},
	}

	written, _, err := ingest.IndexGitHubItems(ctx, st, items)
	if err != nil {
		t.Fatalf("IndexGitHubItems: %v", err)
	}
	if written <= len(items) {
		t.Fatalf("expected multi-chunk indexing (> %d chunks), got %d", len(items), written)
	}

	syncedAt := time.Now().UTC().Add(-95 * time.Second).Truncate(time.Second)
	if err := st.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "acme/demo",
		IssuesCount:   3,
		PRsCount:      3,
		SyncedAt:      syncedAt,
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Default options: state="open", scope="all", deduplicated, sorted UpdatedAt DESC, Number DESC.
	resp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{})
	if err != nil {
		t.Fatalf("ListGitHubOpen default: %v", err)
	}
	if resp.State != "open" || resp.Scope != "all" {
		t.Fatalf("expected state=open scope=all, got state=%q scope=%q", resp.State, resp.Scope)
	}
	if resp.Repo != "acme/demo" {
		t.Fatalf("expected repo=acme/demo, got %q", resp.Repo)
	}
	if resp.GitHubSyncedAt != syncedAt.Format(time.RFC3339) {
		t.Fatalf("expected github_synced_at=%q, got %q", syncedAt.Format(time.RFC3339), resp.GitHubSyncedAt)
	}
	if resp.CacheAgeSec < 90 || resp.CacheAgeSec > 130 {
		t.Fatalf("expected cache_age_sec around 95s, got %d", resp.CacheAgeSec)
	}
	if resp.TotalMatching != 4 || resp.Truncated || len(resp.Items) != 4 {
		t.Fatalf("expected 4 deduplicated open items, got total=%d truncated=%v len=%d items=%+v", resp.TotalMatching, resp.Truncated, len(resp.Items), resp.Items)
	}
	wantOrder := []int{105, 102, 103, 101}
	for i, wantNum := range wantOrder {
		if resp.Items[i].Number != wantNum {
			t.Fatalf("item[%d]: want #%d, got #%d (all=%+v)", i, wantNum, resp.Items[i].Number, resp.Items)
		}
		if resp.Items[i].BodyPreview != "" {
			t.Fatalf("expected empty body_preview when include_body_preview=false, got %q", resp.Items[i].BodyPreview)
		}
	}

	// 2. IncludeBodyPreview caps at <= 240 runes and uses chunk #0 for multi-chunk #101.
	withPreview, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		NumberMin:          101,
		NumberMax:          101,
		IncludeBodyPreview: true,
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen preview: %v", err)
	}
	if len(withPreview.Items) != 1 || withPreview.Items[0].Number != 101 {
		t.Fatalf("expected only #101, got %+v", withPreview.Items)
	}
	preview := withPreview.Items[0].BodyPreview
	if !strings.HasPrefix(preview, "Lead chunk zero description") {
		t.Fatalf("expected chunk 0 preview, got %q", preview)
	}
	if n := utf8.RuneCountInString(preview); n == 0 || n > 240 {
		t.Fatalf("expected 1..240 rune body_preview, got %d runes: %q", n, preview)
	}

	// 3. Scope="prs" and ExcludeBots=true with State="open" (post-filter path).
	openPRs, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		Scope:       "prs",
		ExcludeBots: true,
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen open prs: %v", err)
	}
	if openPRs.Scope != "prs" || len(openPRs.Items) != 2 || openPRs.Items[0].Number != 105 || openPRs.Items[1].Number != 102 {
		t.Fatalf("unexpected open PRs: %+v", openPRs.Items)
	}

	// 4. ExcludeBots=true with State="all" and no other filter (is_bot=false index path).
	allHumans, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		State:       "all",
		ExcludeBots: true,
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen all humans: %v", err)
	}
	if len(allHumans.Items) != 5 {
		t.Fatalf("expected 5 non-bot items across all states, got %d: %+v", len(allHumans.Items), allHumans.Items)
	}
	for _, it := range allHumans.Items {
		if it.IsBot || it.Number == 103 {
			t.Fatalf("bot item leaked through exclude_bots: %+v", it)
		}
	}

	// 5. Case-insensitive Label + Author intersection.
	aliceBugs, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		State:  "all",
		Label:  "BUG",
		Author: "ALICE",
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen label+author: %v", err)
	}
	if len(aliceBugs.Items) != 3 || aliceBugs.Items[0].Number != 105 || aliceBugs.Items[1].Number != 101 || aliceBugs.Items[2].Number != 90 {
		t.Fatalf("unexpected alice+bug items: %+v", aliceBugs.Items)
	}

	// 6. State="closed", State="merged", and unfiltered State="all".
	closedResp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{State: "closed"})
	if err != nil || len(closedResp.Items) != 1 || closedResp.Items[0].Number != 90 {
		t.Fatalf("unexpected closed resp: err=%v items=%+v", err, closedResp.Items)
	}
	mergedResp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{State: "merged"})
	if err != nil || len(mergedResp.Items) != 1 || mergedResp.Items[0].Number != 91 {
		t.Fatalf("unexpected merged resp: err=%v items=%+v", err, mergedResp.Items)
	}
	allResp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{State: "all"})
	if err != nil || allResp.TotalMatching != 6 || len(allResp.Items) != 6 {
		t.Fatalf("unexpected unfiltered state=all resp: err=%v total=%d items=%+v", err, allResp.TotalMatching, allResp.Items)
	}
	wantAllOrder := []int{105, 102, 103, 101, 91, 90}
	for i, wantNum := range wantAllOrder {
		if allResp.Items[i].Number != wantNum {
			t.Fatalf("state=all item[%d]: want #%d, got #%d (all=%+v)", i, wantNum, allResp.Items[i].Number, allResp.Items)
		}
	}

	// 7. NumberMin/NumberMax range and UpdatedAfter/UpdatedBefore range.
	numRange, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		State:     "all",
		NumberMin: 91,
		NumberMax: 102,
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen number range: %v", err)
	}
	if len(numRange.Items) != 3 || numRange.Items[0].Number != 102 || numRange.Items[1].Number != 101 || numRange.Items[2].Number != 91 {
		t.Fatalf("unexpected number range items: %+v", numRange.Items)
	}

	timeRange, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		State:         "all",
		UpdatedAfter:  base.Add(-90 * time.Minute).Format(time.RFC3339),
		UpdatedBefore: base.Add(-30 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen time range: %v", err)
	}
	if len(timeRange.Items) != 1 || timeRange.Items[0].Number != 103 {
		t.Fatalf("unexpected time range items: %+v", timeRange.Items)
	}

	// 8. Limit + Truncated + TotalMatching.
	limited, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		State: "open",
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListGitHubOpen limit: %v", err)
	}
	if limited.TotalMatching != 4 || !limited.Truncated || len(limited.Items) != 2 {
		t.Fatalf("expected total=4 truncated=true len=2, got total=%d truncated=%v len=%d", limited.TotalMatching, limited.Truncated, len(limited.Items))
	}
	if limited.Items[0].Number != 105 || limited.Items[1].Number != 102 {
		t.Fatalf("unexpected limited items: %+v", limited.Items)
	}

	// 9. Validation errors.
	if _, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{Scope: "comments"}); err == nil {
		t.Fatalf("expected error for scope=comments")
	}
	if _, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{State: "invalid"}); err == nil {
		t.Fatalf("expected error for invalid state")
	}
	if _, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{UpdatedAfter: "not-a-date"}); err == nil {
		t.Fatalf("expected error for invalid updated_after")
	}
}

func TestDecodeGitHubOpenOptions(t *testing.T) {
	raw := []byte(`{
		"repo": "acme/demo",
		"max_age_sec": 30,
		"scope": "prs",
		"state": "open",
		"label": "perf",
		"author": "alice",
		"exclude_bots": true,
		"number_min": 10,
		"number_max": 200,
		"updated_after": "2026-10-01",
		"updated_before": "2026-10-31T00:00:00Z",
		"limit": 25,
		"include_body_preview": true
	}`)
	var opts search.GitHubOpenOptions
	if err := search.DecodeGitHubOpenOptions(raw, &opts); err != nil {
		t.Fatalf("DecodeGitHubOpenOptions: %v", err)
	}
	if opts.Scope != "prs" || opts.State != "open" || opts.Label != "perf" || opts.Author != "alice" ||
		!opts.ExcludeBots || opts.NumberMin != 10 || opts.NumberMax != 200 ||
		opts.UpdatedAfter != "2026-10-01" || opts.UpdatedBefore != "2026-10-31T00:00:00Z" ||
		opts.Limit != 25 || !opts.IncludeBodyPreview {
		t.Fatalf("unexpected decoded options: %+v", opts)
	}
	if err := search.DecodeGitHubOpenOptions([]byte(`{"limit":"not-an-int"}`), &opts); err == nil {
		t.Fatalf("expected error for non-integer limit")
	}
	if err := search.DecodeGitHubOpenOptions([]byte(`{invalid`), &opts); err == nil {
		t.Fatalf("expected error for invalid json")
	}
}

func TestSearchGitHubEmptyQueryDelegation(t *testing.T) {
	ctx := context.Background()
	// Enable embedder WITHOUT embedding the GitHub items to prove empty-query
	// SearchGitHub runs BEFORE VerifyEmbeddingForScope / embedQuery!
	st := openGHListTestStore(t, true)

	base := time.Date(2026, 10, 15, 10, 0, 0, 0, time.UTC)
	longPR12Body := "PR 12 lead overview: " + strings.Repeat("detailed change description for passage truncation test. ", 12)
	items := []ingest.GitHubItem{
		{
			Kind:      "pr",
			NodeID:    "PR_10",
			Number:    10,
			Title:     "Older open PR",
			Body:      "Body for PR 10.",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/acme/demo/pull/10",
			Labels:    []string{"perf"},
			CreatedAt: base.Add(-4 * time.Hour),
			UpdatedAt: base.Add(-2 * time.Hour),
		},
		{
			Kind:      "pr",
			NodeID:    "PR_12",
			Number:    12,
			Title:     "Newer open PR",
			Body:      longPR12Body,
			State:     "open",
			Author:    "bob",
			URL:       "https://github.com/acme/demo/pull/12",
			Labels:    []string{"perf"},
			CreatedAt: base.Add(-3 * time.Hour),
			UpdatedAt: base,
		},
		{
			Kind:      "issue",
			NodeID:    "I_11",
			Number:    11,
			Title:     "Open issue",
			Body:      "Body for issue 11.",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/acme/demo/issues/11",
			CreatedAt: base.Add(-3 * time.Hour),
			UpdatedAt: base.Add(-1 * time.Hour),
		},
		{
			Kind:      "pr",
			NodeID:    "PR_9",
			Number:    9,
			Title:     "Merged PR",
			Body:      "Body for merged PR 9.",
			State:     "merged",
			Author:    "alice",
			URL:       "https://github.com/acme/demo/pull/9",
			CreatedAt: base.Add(-10 * time.Hour),
			UpdatedAt: base.Add(-5 * time.Hour),
		},
		{
			Kind:        "issue",
			NodeID:      "I_13",
			Number:      13,
			Title:       "Bot automated issue",
			Body:        "Generated by bot.",
			State:       "open",
			Author:      "dependabot[bot]",
			AuthorIsBot: true,
			URL:         "https://github.com/acme/demo/issues/13",
			CreatedAt:   base.Add(-90 * time.Minute),
			UpdatedAt:   base.Add(-30 * time.Minute),
		},
	}
	// Index via SyncGitHub-like lexical-only sync state (EmbedProvider="" -> pending backfill).
	if _, _, err := ingest.IndexGitHubItems(ctx, st, items); err != nil {
		t.Fatalf("IndexGitHubItems: %v", err)
	}
	if err := st.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "acme/demo",
		IssuesCount:   2,
		PRsCount:      3,
		SyncedAt:      time.Now().UTC(),
		// Intentionally omit EmbedProvider/EmbedFingerprint so VerifyEmbeddingForScope would return ErrEmbeddingBackfillPending!
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Empty query + state="open" + scope="prs" returns open PRs sorted by updated_at DESC with monotonic Score.
	resp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
		State: "open",
		Scope: "prs",
		Mode:  "vector", // Must NOT fail with ErrEmbeddingBackfillPending!
	})
	if err != nil {
		t.Fatalf("SearchGitHub empty query open prs: %v", err)
	}
	if resp.Mode != "indexed_list" {
		t.Fatalf("expected mode=indexed_list, got %q", resp.Mode)
	}
	if len(resp.Hits) != 2 {
		t.Fatalf("expected 2 open PR hits, got %d: %+v", len(resp.Hits), resp.Hits)
	}
	if resp.Hits[0].Number != 12 || resp.Hits[1].Number != 10 {
		t.Fatalf("unexpected hit order: %+v", resp.Hits)
	}
	if resp.Hits[0].Score != float64(base.Unix()) || resp.Hits[1].Score != float64(base.Add(-2*time.Hour).Unix()) {
		t.Fatalf("expected Score=float64(UpdatedAtUnix), got %v and %v", resp.Hits[0].Score, resp.Hits[1].Score)
	}
	if resp.Hits[0].Score <= resp.Hits[1].Score {
		t.Fatalf("expected monotonic descending score, got %v <= %v", resp.Hits[0].Score, resp.Hits[1].Score)
	}

	// 2. Empty query + author filter with unset State includes all states for that author.
	byAuthor, err := eng.SearchGitHub(ctx, search.GitHubOptions{Author: "alice"})
	if err != nil {
		t.Fatalf("SearchGitHub empty query by author: %v", err)
	}
	if byAuthor.Mode != "indexed_list" || len(byAuthor.Hits) != 3 {
		t.Fatalf("expected 3 items for alice across all states, got mode=%q len=%d hits=%+v", byAuthor.Mode, len(byAuthor.Hits), byAuthor.Hits)
	}

	// 3. Reject Scope="comments" with empty Query.
	if _, err := eng.SearchGitHub(ctx, search.GitHubOptions{Scope: "comments", Author: "alice"}); err == nil || !strings.Contains(err.Error(), "not comments") {
		t.Fatalf("expected comments rejection error, got %v", err)
	}

	// 4. Reject CommentKind!="" with empty Query.
	if _, err := eng.SearchGitHub(ctx, search.GitHubOptions{CommentKind: "review", Author: "alice"}); err == nil || !strings.Contains(err.Error(), "not comments") {
		t.Fatalf("expected comment_kind rejection error, got %v", err)
	}

	// 5. Reject completely empty GitHubOptions{} and bare state="all" without another filter.
	if _, err := eng.SearchGitHub(ctx, search.GitHubOptions{}); err == nil {
		t.Fatalf("expected error for completely empty SearchGitHub options")
	}
	if _, err := eng.SearchGitHub(ctx, search.GitHubOptions{State: "all"}); err == nil {
		t.Fatalf("expected error for bare state=all with empty query and no other filter")
	}

	// 6. Accept state="all" when combined with another qualifying filter (e.g. author).
	allAlice, err := eng.SearchGitHub(ctx, search.GitHubOptions{State: "all", Author: "alice"})
	if err != nil {
		t.Fatalf("SearchGitHub state=all + author: %v", err)
	}
	if allAlice.Mode != "indexed_list" || len(allAlice.Hits) != 3 {
		t.Fatalf("expected 3 items for state=all + author=alice, got mode=%q len=%d", allAlice.Mode, len(allAlice.Hits))
	}

	// 7. Accept exclude_bots=true as a valid empty-query metadata filter.
	noBots, err := eng.SearchGitHub(ctx, search.GitHubOptions{ExcludeBots: true})
	if err != nil {
		t.Fatalf("SearchGitHub empty query exclude_bots=true: %v", err)
	}
	if noBots.Mode != "indexed_list" || len(noBots.Hits) != 4 {
		t.Fatalf("expected 4 human items for exclude_bots=true, got mode=%q len=%d hits=%+v", noBots.Mode, len(noBots.Hits), noBots.Hits)
	}
	for _, h := range noBots.Hits {
		if h.IsBot || h.Number == 13 {
			t.Fatalf("bot item leaked through empty-query exclude_bots=true: %+v", h)
		}
	}

	// 8. Apply df.maxPassageRunes on response_mode="passage" without altering ListGitHubOpen's 240-rune BodyPreview.
	passageResp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
		State:           "open",
		Scope:           "prs",
		ResponseMode:    search.ResponseModePassage,
		MaxPassageRunes: 80, // clamped by makeDecodeFormatForTopK to minMaxPassageRunes (120)
	})
	if err != nil {
		t.Fatalf("SearchGitHub empty query passage mode: %v", err)
	}
	if len(passageResp.Hits) != 2 || passageResp.Hits[0].Number != 12 {
		t.Fatalf("unexpected passage hits: %+v", passageResp.Hits)
	}
	pRunes := utf8.RuneCountInString(passageResp.Hits[0].Passage)
	if pRunes == 0 || pRunes > 120 {
		t.Fatalf("expected passage truncated to df.maxPassageRunes (<=120 runes for max_passage_runes=80), got %d runes: %q", pRunes, passageResp.Hits[0].Passage)
	}
	listPR12, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{
		NumberMin:          12,
		NumberMax:          12,
		IncludeBodyPreview: true,
	})
	if err != nil || len(listPR12.Items) != 1 {
		t.Fatalf("ListGitHubOpen PR #12 preview: err=%v items=%+v", err, listPR12.Items)
	}
	if got := utf8.RuneCountInString(listPR12.Items[0].BodyPreview); got <= 120 || got > 240 {
		t.Fatalf("expected ListGitHubOpen BodyPreview to preserve 240-rune cap (>120 and <=240), got %d runes", got)
	}
}

func BenchmarkListGitHubOpen(b *testing.B) {
	ctx := context.Background()
	st := openGHListTestStore(b, false)

	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	items := make([]ingest.GitHubItem, 0, 525)
	for i := 1; i <= 500; i++ {
		kind := "issue"
		state := "closed"
		if i%2 == 0 {
			kind = "pr"
			state = "merged"
		}
		items = append(items, ingest.GitHubItem{
			Kind:      kind,
			NodeID:    fmt.Sprintf("CLOSED_%d", i),
			Number:    i,
			Title:     fmt.Sprintf("Historical closed item #%d", i),
			Body:      fmt.Sprintf("Body of historical closed item #%d.", i),
			State:     state,
			Author:    fmt.Sprintf("user%d", i%10),
			URL:       fmt.Sprintf("https://github.com/acme/demo/issues/%d", i),
			Labels:    []string{"history"},
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
			UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}
	for i := 501; i <= 525; i++ {
		kind := "issue"
		if i%2 == 0 {
			kind = "pr"
		}
		items = append(items, ingest.GitHubItem{
			Kind:      kind,
			NodeID:    fmt.Sprintf("OPEN_%d", i),
			Number:    i,
			Title:     fmt.Sprintf("Active open item #%d", i),
			Body:      fmt.Sprintf("Body of active open item #%d.", i),
			State:     "open",
			Author:    fmt.Sprintf("dev%d", i%5),
			URL:       fmt.Sprintf("https://github.com/acme/demo/issues/%d", i),
			Labels:    []string{"active", "p1"},
			CreatedAt: base.Add(time.Duration(i) * time.Hour),
			UpdatedAt: base.Add(time.Duration(i) * time.Hour),
		})
	}
	if _, _, err := ingest.IndexGitHubItems(ctx, st, items); err != nil {
		b.Fatalf("IndexGitHubItems: %v", err)
	}
	if err := st.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "acme/demo",
		IssuesCount:   263,
		PRsCount:      262,
		SyncedAt:      time.Now().UTC(),
	}); err != nil {
		b.Fatalf("PutSyncState: %v", err)
	}

	eng := search.NewEngine(st)

	b.Run("open_all_25_of_525", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{})
			if err != nil {
				b.Fatal(err)
			}
			if len(resp.Items) != 25 {
				b.Fatalf("expected 25 open items, got %d", len(resp.Items))
			}
		}
	})

	b.Run("open_prs_of_525", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{Scope: "prs"})
			if err != nil {
				b.Fatal(err)
			}
			if len(resp.Items) != 12 {
				b.Fatalf("expected 12 open PRs, got %d", len(resp.Items))
			}
		}
	})
}
