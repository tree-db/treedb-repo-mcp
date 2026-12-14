package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMultiDaemonAddRepoAliasesPropagatesToStoreAndSync(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "data")
	initTestGitRepo(t, repoDir, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	})

	t0 := time.Date(2026, 11, 5, 14, 0, 0, 0, time.UTC)

	// Seed existing data dir indexed under "acme/old".
	seedCfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	seedCfg.DataDir = dataDir
	seedCfg.GitHubRepo = "acme/old"
	seedCfg.DisableGitHub = false
	seedCfg.DisableWatch = true
	seedStore, err := store.Open(seedCfg, false)
	if err != nil {
		t.Fatalf("store.Open seed: %v", err)
	}
	if err := seedStore.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:             "acme/old",
		IssuesCount:            2,
		PRsCount:               1,
		CommentsCount:          3,
		LastIssueAt:            t0,
		LastPRAt:               t0,
		SyncedAt:               time.Now().UTC(),
		BotConfigFingerprint:   seedCfg.BotConfigFingerprint(),
		ChunkConfigFingerprint: seedCfg.ChunkConfigFingerprint(),
	}); err != nil {
		_ = seedStore.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("close seedStore: %v", err)
	}

	// Mount MultiDaemon under renamed "acme/new" WITHOUT "acme/old" in aliases yet.
	mountCfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig mount: %v", err)
	}
	mountCfg.DataDir = dataDir
	mountCfg.GitHubRepo = "acme/new"
	mountCfg.DisableGitHub = false
	mountCfg.DisableWatch = true
	mountCfg.GitPollInterval = 0

	sockPath := config.DefaultSocketPath(tmp, "multi-alias.sock", "multi-alias")
	md, err := NewMulti([]config.NamedRepoConfig{
		{Name: "acme/new", Config: mountCfg},
	}, sockPath, "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	defer func() { _ = md.Close() }()

	mr, err := md.resolveRepoHTTP("acme/new")
	if err != nil || mr == nil {
		t.Fatalf("mounted repo acme/new not found: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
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

	client := &ingest.GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
	}

	// Before AddRepoAliases, GitHub sync must fail closed with mismatch.
	if _, err := ingest.SyncGitHubWithOptions(ctx, mr.ActiveStore(), client, false, ingest.GitHubSyncOptions{}); err == nil || !strings.Contains(err.Error(), "github repo mismatch") {
		t.Fatalf("expected github repo mismatch before AddRepoAliases, got %v", err)
	}

	// Add alias after mounting: must propagate to both Daemon and Store configs.
	if err := md.AddRepoAliases("acme/new", []string{"acme/old"}); err != nil {
		t.Fatalf("AddRepoAliases: %v", err)
	}
	if got := mr.ActiveConfig().Aliases; len(got) != 1 || got[0] != "acme/old" {
		t.Fatalf("ActiveConfig().Aliases = %v, want [acme/old]", got)
	}
	if got := mr.ActiveStore().Config().Aliases; len(got) != 1 || got[0] != "acme/old" {
		t.Fatalf("ActiveStore().Config().Aliases = %v, want [acme/old]", got)
	}

	// Subsequent GitHub sync must now succeed and migrate SyncState.GitHubRepo to "acme/new".
	if _, err := ingest.SyncGitHubWithOptions(ctx, mr.ActiveStore(), client, false, ingest.GitHubSyncOptions{}); err != nil {
		t.Fatalf("SyncGitHubWithOptions after AddRepoAliases failed: %v", err)
	}
	rec, ok, err := mr.ActiveStore().GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	if rec.GitHubRepo != "acme/new" {
		t.Fatalf("SyncState.GitHubRepo = %q, want %q", rec.GitHubRepo, "acme/new")
	}
	if rec.IssuesCount != 2 || rec.PRsCount != 1 || rec.CommentsCount != 3 {
		t.Fatalf("counts not preserved after post-mount alias migration: %+v", rec)
	}
}
