package ingest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openRenameTestStore(t *testing.T, repoDir, dataDir, ghRepo string, aliases []string) *store.Store {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = ghRepo
	cfg.Aliases = append([]string(nil), aliases...)
	cfg.DisableGitHub = false
	cfg.DisableWatch = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return st
}

func readGHItemSnapshotSHA(t *testing.T, st *store.Store, docID string) string {
	t.Helper()
	view, err := st.GHItems.OpenCollectionReadView()
	if err != nil {
		t.Fatalf("OpenCollectionReadView: %v", err)
	}
	defer view.Close()
	resp, err := view.FetchDocumentsByID([][]byte{[]byte(docID)}, doccodec.DocumentFetchOptionsExcludingEmbedding(context.Background(), st.GHItems))
	if err != nil {
		t.Fatalf("FetchDocumentsByID(%s): %v", docID, err)
	}
	if err := doccodec.MaterializeFetchResults(st.GHItems, resp.Results); err != nil {
		t.Fatalf("MaterializeFetchResults: %v", err)
	}
	if len(resp.Results) != 1 || !resp.Results[0].Found {
		t.Fatalf("document %s not found in gh_items", docID)
	}
	var doc struct {
		Meta struct {
			SnapshotSHA256 string `json:"snapshot_sha256"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(resp.Results[0].Document, &doc); err != nil {
		t.Fatalf("unmarshal %s: %v", docID, err)
	}
	if doc.Meta.SnapshotSHA256 == "" {
		t.Fatalf("document %s missing meta.snapshot_sha256", docID)
	}
	return doc.Meta.SnapshotSHA256
}

func TestSyncGitHub_AliasMigrationZeroDelta(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)

	// Seed an existing store indexed under the old repo slug "snissn/foo"
	// with non-zero counts, watermarks, and a cached JSONL entry.
	stOld := openRenameTestStore(t, repoDir, dataDir, "snissn/foo", nil)
	seedItem := ingest.GitHubItem{
		Kind:      "issue",
		NodeID:    "I_1",
		Number:    1,
		Title:     "Pre-rename issue",
		Body:      "Created before org rename.",
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/snissn/foo/issues/1",
		CreatedAt: t0.Add(-time.Hour),
		UpdatedAt: t0,
	}
	if err := ingest.AppendGitHubCache(stOld.Config().GitHubCacheDir(), []ingest.GitHubItem{seedItem}); err != nil {
		t.Fatalf("AppendGitHubCache: %v", err)
	}
	if err := stOld.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:             "snissn/foo",
		IssuesCount:            3,
		PRsCount:               2,
		CommentsCount:          5,
		LastIssueAt:            t0,
		LastPRAt:               t0,
		SyncedAt:               time.Now().UTC(),
		BotConfigFingerprint:   stOld.Config().BotConfigFingerprint(),
		ChunkConfigFingerprint: stOld.Config().ChunkConfigFingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stOld.Close(); err != nil {
		t.Fatalf("close old store: %v", err)
	}

	// Mock GraphQL returning 0 updated items (empty pages) while asserting
	// requests target the new owner/name ("tree-db"/"foo").
	var gqlHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlHits.Add(1)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Variables["owner"] != "tree-db" || req.Variables["name"] != "foo" {
			http.Error(w, fmt.Sprintf("unexpected repo vars: %v", req.Variables), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "pullRequests(") {
			_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4999},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4998},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
	}))
	defer srv.Close()

	// Reopen store under the renamed repo with "snissn/foo" in Aliases (case/whitespace variant).
	st := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", []string{"  SNISSN/FOO  "})
	var logMu sync.Mutex
	var logs []string
	client := &ingest.GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	}

	stats, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("SyncGitHubWithOptions failed on alias migration: %v", err)
	}
	if stats.IssuesFetched != 0 || stats.PRsFetched != 0 {
		_ = st.Close()
		t.Fatalf("expected 0-delta poll stats, got %+v", stats)
	}
	if gqlHits.Load() < 2 {
		_ = st.Close()
		t.Fatalf("expected issues+prs GraphQL polls, got %d hits", gqlHits.Load())
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close migrated store: %v", err)
	}

	// Verify migration notice was logged.
	logMu.Lock()
	joinedLogs := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(strings.ToLower(joinedLogs), "migrat") {
		t.Fatalf("expected migration notice in logs, got %q", joinedLogs)
	}

	// Reopen store from disk (with NO aliases configured now) to verify
	// SyncState.GitHubRepo was durably persisted as "tree-db/foo" even on a 0-delta poll.
	stReopen := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", nil)
	defer func() { _ = stReopen.Close() }()
	got, ok, err := stReopen.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState after reopen: ok=%v err=%v", ok, err)
	}
	if got.GitHubRepo != "tree-db/foo" {
		t.Fatalf("SyncState.GitHubRepo = %q, want %q", got.GitHubRepo, "tree-db/foo")
	}
	if got.IssuesCount != 3 || got.PRsCount != 2 || got.CommentsCount != 5 {
		t.Fatalf("counts not preserved across migration: %+v", got)
	}
	if !got.LastIssueAt.Equal(t0) || !got.LastPRAt.Equal(t0) {
		t.Fatalf("watermarks not preserved across migration: lastIssue=%v lastPR=%v want=%v", got.LastIssueAt, got.LastPRAt, t0)
	}

	// Verify gh-cache/items.jsonl was preserved.
	cached, err := ingest.LoadGitHubCache(stReopen.Config().GitHubCacheDir())
	if err != nil {
		t.Fatalf("LoadGitHubCache: %v", err)
	}
	if len(cached) != 1 || cached[0].Number != 1 {
		t.Fatalf("gh-cache/items.jsonl not preserved: %+v", cached)
	}
}

func TestSyncGitHub_AliasMigrationFromCacheOnlyEmptyCache(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)

	stOld := openRenameTestStore(t, repoDir, dataDir, "snissn/foo", nil)
	if err := stOld.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:  "snissn/foo",
		LastIssueAt: t0,
		LastPRAt:    t0,
		SyncedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stOld.Close(); err != nil {
		t.Fatalf("close old store: %v", err)
	}

	st := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", []string{"snissn/foo"})
	if _, err := ingest.SyncGitHubWithOptions(ctx, st, nil, true, ingest.GitHubSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("fromCacheOnly alias migration failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	stReopen := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", nil)
	defer func() { _ = stReopen.Close() }()
	got, ok, err := stReopen.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	if got.GitHubRepo != "tree-db/foo" {
		t.Fatalf("SyncState.GitHubRepo = %q, want %q", got.GitHubRepo, "tree-db/foo")
	}
}

func TestSyncGitHub_AliasMigrationFromCacheOnlyNonEmptyPreservesWatermarks(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	tOlder := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	tNewerIssue := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	tNewerPR := time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC)

	// Seed a store indexed under "snissn/foo" whose sync state has higher
	// counts and newer watermarks than a partial gh-cache/items.jsonl.
	stOld := openRenameTestStore(t, repoDir, dataDir, "snissn/foo", nil)
	partialCacheItem := ingest.GitHubItem{
		Kind:      "issue",
		NodeID:    "I_10",
		Number:    10,
		Title:     "Older partial cache issue",
		Body:      "Partial cache entry.",
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/snissn/foo/issues/10",
		CreatedAt: tOlder.Add(-time.Hour),
		UpdatedAt: tOlder,
	}
	if err := ingest.AppendGitHubCache(stOld.Config().GitHubCacheDir(), []ingest.GitHubItem{partialCacheItem}); err != nil {
		t.Fatalf("AppendGitHubCache: %v", err)
	}
	if err := stOld.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:    "snissn/foo",
		IssuesCount:   12,
		PRsCount:      5,
		CommentsCount: 30,
		LastIssueAt:   tNewerIssue,
		LastPRAt:      tNewerPR,
		SyncedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stOld.Close(); err != nil {
		t.Fatalf("close old store: %v", err)
	}

	st := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", []string{"snissn/foo"})
	if _, err := ingest.SyncGitHubWithOptions(ctx, st, nil, true, ingest.GitHubSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("fromCacheOnly nonempty-cache alias migration failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	stReopen := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", nil)
	defer func() { _ = stReopen.Close() }()
	got, ok, err := stReopen.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	if got.GitHubRepo != "tree-db/foo" {
		t.Fatalf("SyncState.GitHubRepo = %q, want %q", got.GitHubRepo, "tree-db/foo")
	}
	if got.IssuesCount != 12 || got.PRsCount != 5 || got.CommentsCount != 30 {
		t.Fatalf("counts downgraded on nonempty-cache migration: %+v", got)
	}
	if !got.LastIssueAt.Equal(tNewerIssue) || !got.LastPRAt.Equal(tNewerPR) {
		t.Fatalf("watermarks downgraded on nonempty-cache migration: lastIssue=%v (want %v) lastPR=%v (want %v)",
			got.LastIssueAt, tNewerIssue, got.LastPRAt, tNewerPR)
	}
}

func TestSyncGitHub_UnrelatedRepoFailsClosed(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")

	stOld := openRenameTestStore(t, repoDir, dataDir, "other/bar", nil)
	if err := stOld.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo: "other/bar",
		SyncedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stOld.Close(); err != nil {
		t.Fatalf("close old store: %v", err)
	}

	var gqlHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlHits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	st := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", []string{"snissn/foo"})
	defer func() { _ = st.Close() }()
	client := &ingest.GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
	}

	_, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{})
	if err == nil {
		t.Fatalf("expected mismatch error for unrelated prev.GitHubRepo=%q, got nil", "other/bar")
	}
	if !strings.Contains(err.Error(), "github repo mismatch") {
		t.Fatalf("expected error containing %q, got %v", "github repo mismatch", err)
	}
	if gqlHits.Load() != 0 {
		t.Fatalf("expected 0 GraphQL requests on mismatch, got %d", gqlHits.Load())
	}
	got, ok, getErr := st.GetSyncState("github")
	if getErr != nil || !ok || got.GitHubRepo != "other/bar" {
		t.Fatalf("sync state should remain unchanged on mismatch: ok=%v err=%v rec=%+v", ok, getErr, got)
	}
}

func TestSyncGitHub_PRMetadataRoundTripAndSnapshotChange(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	t1 := time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)

	var stateMu sync.Mutex
	prIsDraft := true
	prHeadSHA := "1111111111111111111111111111111111111111"
	prBaseSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	prHeadRef := "feat/432-pr-meta"
	prBaseRef := "main"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "pullRequests(") {
			for _, field := range []string{"isDraft", "headRefOid", "baseRefOid", "headRefName", "baseRefName"} {
				if !strings.Contains(req.Query, field) {
					http.Error(w, fmt.Sprintf("prsPageQuery missing field %q", field), http.StatusBadRequest)
					return
				}
			}
			stateMu.Lock()
			isDraft := prIsDraft
			headSHA := prHeadSHA
			baseSHA := prBaseSHA
			headRef := prHeadRef
			baseRef := prBaseRef
			stateMu.Unlock()

			_, _ = fmt.Fprintf(w, `{
				"data": {
					"rateLimit": {"cost": 1, "remaining": 4990},
					"repository": {
						"pullRequests": {
							"pageInfo": {"hasNextPage": false, "endCursor": ""},
							"nodes": [{
								"id": "PR_42",
								"number": 42,
								"title": "Add PR metadata support",
								"body": "Tracks draft state and head/base SHAs.",
								"state": "OPEN",
								"isDraft": %t,
								"headRefOid": %q,
								"baseRefOid": %q,
								"headRefName": %q,
								"baseRefName": %q,
								"url": "https://github.com/tree-db/foo/pull/42",
								"createdAt": %q,
								"updatedAt": %q,
								"mergedAt": null,
								"author": {"__typename": "User", "login": "alice"},
								"labels": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": [{"name": "enhancement"}]},
								"files": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": [{"path": "internal/ingest/github.go"}]},
								"comments": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []},
								"reviews": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []},
								"reviewThreads": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []}
							}]
						}
					}
				}
			}`, isDraft, headSHA, baseSHA, headRef, baseRef, t1.Add(-time.Hour).Format(time.RFC3339), t1.Format(time.RFC3339))
			return
		}
		_, _ = fmt.Fprintf(w, `{
			"data": {
				"rateLimit": {"cost": 1, "remaining": 4991},
				"repository": {
					"issues": {
						"pageInfo": {"hasNextPage": false, "endCursor": ""},
						"nodes": [{
							"id": "I_7",
							"number": 7,
							"title": "Regular issue",
							"body": "Issues do not carry PR commit metadata.",
							"state": "OPEN",
							"url": "https://github.com/tree-db/foo/issues/7",
							"createdAt": %q,
							"updatedAt": %q,
							"author": {"__typename": "User", "login": "bob"},
							"labels": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []},
							"comments": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []}
						}]
					}
				}
			}
		}`, t1.Add(-2*time.Hour).Format(time.RFC3339), t1.Add(-time.Hour).Format(time.RFC3339))
	}))
	defer srv.Close()

	st := openRenameTestStore(t, repoDir, dataDir, "tree-db/foo", nil)
	defer func() { _ = st.Close() }()
	client := &ingest.GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
	}

	// Step 1: Initial sync populates gh-cache/items.jsonl and gh_items.
	stats, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("initial SyncGitHubWithOptions: %v", err)
	}
	if stats.PRsFetched != 1 || stats.IssuesFetched != 1 {
		t.Fatalf("initial stats = %+v, want 1 PR and 1 issue", stats)
	}

	// Verify gh-cache/items.jsonl decodeGitHubItem round-trip.
	cached, err := ingest.LoadGitHubCache(st.Config().GitHubCacheDir())
	if err != nil {
		t.Fatalf("LoadGitHubCache: %v", err)
	}
	var cachedPR *ingest.GitHubItem
	for i := range cached {
		if cached[i].Kind == "pr" && cached[i].Number == 42 {
			cachedPR = &cached[i]
		}
	}
	if cachedPR == nil {
		t.Fatalf("PR #42 not found in gh-cache/items.jsonl: %+v", cached)
	}
	if !cachedPR.IsDraft || cachedPR.HeadSHA != prHeadSHA || cachedPR.BaseSHA != prBaseSHA || cachedPR.HeadRefName != prHeadRef || cachedPR.BaseRefName != prBaseRef {
		t.Fatalf("cached PR metadata mismatch: %+v", *cachedPR)
	}

	// Verify Engine.ListGitHubOpen -> decodeGHItemDoc surfaces all 5 fields on PR #42
	// and omits them on Issue #7.
	eng := search.NewEngine(st)
	listResp, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{Scope: "all", State: "open"})
	if err != nil {
		t.Fatalf("ListGitHubOpen: %v", err)
	}
	var gotPR, gotIssue *search.GitHubOpenItem
	for i := range listResp.Items {
		switch listResp.Items[i].Kind {
		case "pr":
			gotPR = &listResp.Items[i]
		case "issue":
			gotIssue = &listResp.Items[i]
		}
	}
	if gotPR == nil || gotIssue == nil {
		t.Fatalf("expected PR #42 and Issue #7 in ListGitHubOpen, got %+v", listResp.Items)
	}
	if !gotPR.IsDraft || gotPR.HeadSHA != prHeadSHA || gotPR.BaseSHA != prBaseSHA || gotPR.HeadRefName != prHeadRef || gotPR.BaseRefName != prBaseRef {
		t.Fatalf("ListGitHubOpen PR metadata mismatch: %+v", *gotPR)
	}
	issueJSON, err := json.Marshal(gotIssue)
	if err != nil {
		t.Fatalf("marshal issue item: %v", err)
	}
	for _, key := range []string{"is_draft", "head_sha", "base_sha", "head_ref_name", "base_ref_name"} {
		if strings.Contains(string(issueJSON), `"`+key+`"`) {
			t.Fatalf("expected issue JSON to omit %q, got %s", key, string(issueJSON))
		}
	}

	snap1 := readGHItemSnapshotSHA(t, st, "pr:42#0")

	// Step 2: Re-poll identical PR -> no snapshot change, 0 PRs re-indexed.
	stats2, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("idempotent SyncGitHubWithOptions: %v", err)
	}
	if stats2.PRsFetched != 0 {
		t.Fatalf("expected 0 PRs re-indexed when unchanged, got %d", stats2.PRsFetched)
	}

	// Step 3: Change ONLY headRefOid (same updatedAt, same title/body/isDraft) ->
	// gitHubItemSnapshotSHA256 MUST change and re-index gh_items.
	stateMu.Lock()
	prHeadSHA = "2222222222222222222222222222222222222222"
	stateMu.Unlock()

	stats3, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("headRefOid-change SyncGitHubWithOptions: %v", err)
	}
	if stats3.PRsFetched != 1 {
		t.Fatalf("expected 1 PR re-indexed after headRefOid change, got %d", stats3.PRsFetched)
	}
	snap2 := readGHItemSnapshotSHA(t, st, "pr:42#0")
	if snap2 == snap1 {
		t.Fatalf("expected snapshot_sha256 to change after headRefOid update (both %q)", snap1)
	}
	listResp3, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{Scope: "prs", State: "open"})
	if err != nil || len(listResp3.Items) != 1 {
		t.Fatalf("ListGitHubOpen after headRefOid change: err=%v items=%+v", err, listResp3.Items)
	}
	if listResp3.Items[0].HeadSHA != "2222222222222222222222222222222222222222" || !listResp3.Items[0].IsDraft {
		t.Fatalf("expected updated head_sha and is_draft=true, got %+v", listResp3.Items[0])
	}

	// Step 4: Change ONLY isDraft true -> false (same updatedAt, same headRefOid) ->
	// gitHubItemSnapshotSHA256 MUST change and re-index gh_items.
	stateMu.Lock()
	prIsDraft = false
	stateMu.Unlock()

	stats4, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("isDraft-change SyncGitHubWithOptions: %v", err)
	}
	if stats4.PRsFetched != 1 {
		t.Fatalf("expected 1 PR re-indexed after isDraft change, got %d", stats4.PRsFetched)
	}
	snap3 := readGHItemSnapshotSHA(t, st, "pr:42#0")
	if snap3 == snap2 {
		t.Fatalf("expected snapshot_sha256 to change after isDraft update (both %q)", snap2)
	}
	listResp4, err := eng.ListGitHubOpen(ctx, search.GitHubOpenOptions{Scope: "prs", State: "open"})
	if err != nil || len(listResp4.Items) != 1 {
		t.Fatalf("ListGitHubOpen after isDraft change: err=%v items=%+v", err, listResp4.Items)
	}
	if listResp4.Items[0].IsDraft || listResp4.Items[0].HeadSHA != "2222222222222222222222222222222222222222" || listResp4.Items[0].BaseSHA != prBaseSHA || listResp4.Items[0].HeadRefName != prHeadRef || listResp4.Items[0].BaseRefName != prBaseRef {
		t.Fatalf("unexpected PR metadata after isDraft=false: %+v", listResp4.Items[0])
	}

	// Step 5: Replay gh-cache/items.jsonl into a fresh store via fromCacheOnly=true
	// to prove full cache -> decodeGitHubItem -> gh_items -> decodeGHItemDoc round-trip.
	freshDataDir := filepath.Join(t.TempDir(), "fresh-data")
	stFresh := openRenameTestStore(t, repoDir, freshDataDir, "tree-db/foo", nil)
	defer func() { _ = stFresh.Close() }()
	cacheBytes, err := os.ReadFile(filepath.Join(st.Config().GitHubCacheDir(), "items.jsonl"))
	if err != nil {
		t.Fatalf("read items.jsonl: %v", err)
	}
	if err := os.MkdirAll(stFresh.Config().GitHubCacheDir(), 0o700); err != nil {
		t.Fatalf("mkdir fresh cache dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stFresh.Config().GitHubCacheDir(), "items.jsonl"), cacheBytes, 0o600); err != nil {
		t.Fatalf("write fresh items.jsonl: %v", err)
	}
	if _, err := ingest.SyncGitHubWithOptions(ctx, stFresh, nil, true, ingest.GitHubSyncOptions{}); err != nil {
		t.Fatalf("fromCacheOnly replay: %v", err)
	}
	freshList, err := search.NewEngine(stFresh).ListGitHubOpen(ctx, search.GitHubOpenOptions{Scope: "prs", State: "open"})
	if err != nil || len(freshList.Items) != 1 {
		t.Fatalf("ListGitHubOpen on fresh cache replay: err=%v items=%+v", err, freshList.Items)
	}
	gotFresh := freshList.Items[0]
	if gotFresh.IsDraft || gotFresh.HeadSHA != "2222222222222222222222222222222222222222" || gotFresh.BaseSHA != prBaseSHA || gotFresh.HeadRefName != prHeadRef || gotFresh.BaseRefName != prBaseRef {
		t.Fatalf("fresh cache replay PR metadata mismatch: %+v", gotFresh)
	}
}

func TestResolveSingleRepoEntry_PropagatesAliases(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")

	resolved, err := config.ResolveSingleRepoEntry(config.RegistryConfig{}, config.RepoEntry{
		Name:       "tree-db/foo",
		Path:       repoDir,
		DataDir:    dataDir,
		GitHubRepo: "tree-db/foo",
		Aliases:    []string{"  snissn/foo  ", "SNISSN/FOO", "", "tree-db/foo", "legacy/foo"},
	})
	if err != nil {
		t.Fatalf("ResolveSingleRepoEntry: %v", err)
	}
	want := []string{"snissn/foo", "legacy/foo"}
	if !reflect.DeepEqual(resolved.Aliases, want) {
		t.Fatalf("resolved.Aliases = %v, want %v", resolved.Aliases, want)
	}
	if !reflect.DeepEqual(resolved.Config.Aliases, want) {
		t.Fatalf("resolved.Config.Aliases = %v, want %v", resolved.Config.Aliases, want)
	}
	// Mutating resolved.Aliases must not mutate resolved.Config.Aliases.
	resolved.Aliases[0] = "mutated/foo"
	if resolved.Config.Aliases[0] != "snissn/foo" {
		t.Fatalf("resolved.Config.Aliases aliased backing array: %v", resolved.Config.Aliases)
	}
}

func TestResolveSingleRepoEntry_PreservesMigrationAliasEqualToName(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	// Seed existing data dir indexed under "old/foo".
	stOld := openRenameTestStore(t, repoDir, dataDir, "old/foo", nil)
	if err := stOld.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:             "old/foo",
		IssuesCount:            4,
		PRsCount:               1,
		CommentsCount:          2,
		LastIssueAt:            t0,
		LastPRAt:               t0,
		SyncedAt:               time.Now().UTC(),
		BotConfigFingerprint:   stOld.Config().BotConfigFingerprint(),
		ChunkConfigFingerprint: stOld.Config().ChunkConfigFingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stOld.Close(); err != nil {
		t.Fatalf("close old store: %v", err)
	}

	// Keep stable registry name="old/foo" while renaming github_repo="new/foo"
	// with explicit aliases=["old/foo"].
	resolved, err := config.ResolveSingleRepoEntry(config.RegistryConfig{}, config.RepoEntry{
		Name:       "old/foo",
		Path:       repoDir,
		DataDir:    dataDir,
		GitHubRepo: "new/foo",
		Aliases:    []string{"old/foo"},
	})
	if err != nil {
		t.Fatalf("ResolveSingleRepoEntry: %v", err)
	}
	if !reflect.DeepEqual(resolved.Aliases, []string{"new/foo"}) {
		t.Fatalf("resolved.Aliases = %v, want [new/foo]", resolved.Aliases)
	}
	if !reflect.DeepEqual(resolved.Config.Aliases, []string{"old/foo"}) {
		t.Fatalf("resolved.Config.Aliases = %v, want [old/foo]", resolved.Config.Aliases)
	}

	// Also verify stable slug registry name without duplicating it in entry.Aliases.
	resolvedImplicit, err := config.ResolveSingleRepoEntry(config.RegistryConfig{}, config.RepoEntry{
		Name:       "old/foo",
		Path:       repoDir,
		DataDir:    dataDir,
		GitHubRepo: "new/foo",
	})
	if err != nil {
		t.Fatalf("ResolveSingleRepoEntry (implicit name alias): %v", err)
	}
	if !reflect.DeepEqual(resolvedImplicit.Config.Aliases, []string{"old/foo"}) {
		t.Fatalf("resolvedImplicit.Config.Aliases = %v, want [old/foo]", resolvedImplicit.Config.Aliases)
	}

	// End-to-end: open store with resolved.Config and run 0-delta incremental poll.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Variables["owner"] != "new" || req.Variables["name"] != "foo" {
			http.Error(w, fmt.Sprintf("unexpected repo vars: %v", req.Variables), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "pullRequests(") {
			_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4999},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4998},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
	}))
	defer srv.Close()

	cfg := resolved.Config
	cfg.DisableGitHub = false
	cfg.DisableWatch = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	client := &ingest.GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
	}
	if _, err := ingest.SyncGitHubWithOptions(ctx, st, client, false, ingest.GitHubSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncGitHubWithOptions failed when registry name equals migration alias: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close migrated store: %v", err)
	}

	stReopen := openRenameTestStore(t, repoDir, dataDir, "new/foo", nil)
	defer func() { _ = stReopen.Close() }()
	got, ok, err := stReopen.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState after reopen: ok=%v err=%v", ok, err)
	}
	if got.GitHubRepo != "new/foo" {
		t.Fatalf("SyncState.GitHubRepo = %q, want %q", got.GitHubRepo, "new/foo")
	}
	if got.IssuesCount != 4 || got.PRsCount != 1 || got.CommentsCount != 2 {
		t.Fatalf("counts not preserved: %+v", got)
	}
}
