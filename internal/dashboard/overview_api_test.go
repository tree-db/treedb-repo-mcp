package dashboard

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func initOverviewTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}
	run("init", "-q")
	run("add", "README.md")
	run("commit", "-q", "-m", "init")
}

func newOverviewTestMultiHandler(t *testing.T) (*Handler, *daemon.MultiDaemon, func()) {
	t.Helper()
	tmp := t.TempDir()
	noGH := true
	noWatch := true

	repoDir := filepath.Join(tmp, "repo-a")
	initOverviewTestGitRepo(t, repoDir)

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    "tree-db/treedb-repo-mcp",
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{
			{
				Name:    "tree-db/treedb-repo-mcp",
				Aliases: []string{"snissn/treedb-repo-mcp"},
				Path:    repoDir,
				DataDir: filepath.Join(tmp, "data", "repo-a-db"),
				Pinned:  true,
				// Not the name, as for a project that has a short one.
				GitHubRepo: "example/full-name",
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := New(md)
	return h, md, func() { _ = md.Close() }
}

func TestParseWindowParam_30d(t *testing.T) {
	label, dur := parseWindowParam("30d")
	if label != "30d" || dur != 30*24*time.Hour {
		t.Fatalf("parseWindowParam(30d) = (%q, %v), want (\"30d\", %v)", label, dur, 30*24*time.Hour)
	}
	label, dur = parseWindowParam(" 30D ")
	if label != "30d" || dur != 30*24*time.Hour {
		t.Fatalf("parseWindowParam( 30D ) = (%q, %v), want (\"30d\", %v)", label, dur, 30*24*time.Hour)
	}
}

func TestOverviewAPI_MultiRepoAndStandalone(t *testing.T) {
	t.Run("multi-repo", func(t *testing.T) {
		h, md, cleanup := newOverviewTestMultiHandler(t)
		defer cleanup()

		ctx := context.Background()
		cs := md.ControlStore()
		coordSvc := cs.Coord()

		// Seed presence, turn, event, and message.
		if _, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
			AgentID:          "agy-ov-1",
			SessionID:        "sess-ov-1",
			Repo:             "tree-db/treedb-repo-mcp",
			Status:           "working",
			TokenInputTotal:  1000,
			TokenCacheRead:   900,
			TokenOutputTotal: 100,
		}); err != nil {
			t.Fatalf("TouchPresence: %v", err)
		}
		if _, err := cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID:   "agy-ov-1",
			SessionID: "sess-ov-1",
			Repo:      "tree-db/treedb-repo-mcp",
			Status:    "working",
			Summary:   "Overview test turn",
		}); err != nil {
			t.Fatalf("RecordTurn: %v", err)
		}
		_ = cs.RecordEvent(telemetry.EventInput{
			Tool:      "search_code",
			Repo:      "tree-db/treedb-repo-mcp",
			AgentID:   "agy-ov-1",
			SessionID: "sess-ov-1",
			LatencyMs: 25,
			Hits:      3,
		})
		if _, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   "agy-ov-1",
			Repo:        "tree-db/treedb-repo-mcp",
			Priority:    "urgent",
			Body:        "Check overview",
		}); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}

		// Method not allowed on POST.
		postRec := httptest.NewRecorder()
		h.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/api/overview", nil))
		if postRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /api/overview status=%d, want 405", postRec.Code)
		}

		// GET with alias repo + 30d window.
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?repo=snissn/treedb-repo-mcp&window=30d", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control=%q, want no-store", cc)
		}
		// Must NOT spawn any hygiene scan when hygieneCache is cold!
		if got := h.hygieneRefreshCount.Load(); got != 0 {
			t.Fatalf("expected hygieneRefreshCount==0 on /api/overview, got %d", got)
		}

		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode /api/overview: %v", err)
		}
		for _, k := range []string{
			"generated_at", "mode", "active_repo", "active_window", "default_repo",
			"allow_repo_admin", "overall_health", "repo_count", "total_disk_mib",
			"repos_list", "agents", "compute", "leases", "messages", "activity",
			"storage_alerts", "auto_review",
		} {
			if _, ok := raw[k]; !ok {
				t.Fatalf("missing required key %q in /api/overview: %s", k, rec.Body.String())
			}
		}
		if raw["mode"] != "multi-repo" {
			t.Fatalf("mode=%v, want multi-repo", raw["mode"])
		}
		if raw["active_repo"] != "tree-db/treedb-repo-mcp" {
			t.Fatalf("active_repo=%v, want canonical tree-db/treedb-repo-mcp", raw["active_repo"])
		}
		if raw["active_window"] != "30d" {
			t.Fatalf("active_window=%v, want 30d", raw["active_window"])
		}
		if raw["allow_repo_admin"] != true {
			t.Fatalf("allow_repo_admin=%v, want true", raw["allow_repo_admin"])
		}
		if raw["repo_count"] != float64(1) {
			t.Fatalf("repo_count=%v, want 1", raw["repo_count"])
		}
		// Verify slices are [] not null.
		list, ok := raw["repos_list"].([]any)
		if !ok || len(list) != 1 {
			t.Fatalf("repos_list=%#v, want a JSON array with one project", raw["repos_list"])
		}
		// The dashboard asks for reviews by the GitHub name.
		if item, _ := list[0].(map[string]any); item["name"] != "tree-db/treedb-repo-mcp" || item["github_repo"] != "example/full-name" {
			t.Fatalf("repos_list[0]=%#v, want the name and the GitHub name", list[0])
		}
		if _, ok := raw["storage_alerts"].([]any); !ok {
			t.Fatalf("storage_alerts must be JSON array, got %T", raw["storage_alerts"])
		}

		// Warm cache hit returns identical generated_at; ?fresh=1 recomputes.
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/overview?repo=snissn/treedb-repo-mcp&window=30d", nil))
		if rec2.Code != http.StatusOK || rec2.Body.String() != rec.Body.String() {
			t.Fatalf("expected warm SWR cache hit to return identical payload")
		}

		// Bounded cache: insert > 16 distinct keys and confirm cache never exceeds 16 entries.
		for i := 0; i < 20; i++ {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/overview?repo=other/repo-%d&window=24h", i), nil))
			if r.Code != http.StatusOK {
				t.Fatalf("overview key %d status=%d", i, r.Code)
			}
		}
		if n := h.overviewCacheLen(); n > maxOverviewCacheEntries {
			t.Fatalf("overview cache len=%d exceeds cap %d", n, maxOverviewCacheEntries)
		}
	})

	t.Run("standalone", func(t *testing.T) {
		h, cleanup := newTestBatchHandler(t)
		defer cleanup()

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("standalone GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := h.hygieneRefreshCount.Load(); got != 0 {
			t.Fatalf("expected hygieneRefreshCount==0 in standalone /api/overview, got %d", got)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode standalone /api/overview: %v", err)
		}
		if raw["mode"] != "memory-serve" {
			t.Fatalf("mode=%v, want memory-serve", raw["mode"])
		}
		if raw["repo_count"] != float64(0) {
			t.Fatalf("repo_count=%v, want 0", raw["repo_count"])
		}
		reposList, ok := raw["repos_list"].([]any)
		if !ok || len(reposList) != 0 {
			t.Fatalf("standalone repos_list=%#v, want []", raw["repos_list"])
		}
		alerts, ok := raw["storage_alerts"].([]any)
		if !ok || len(alerts) != 0 {
			t.Fatalf("standalone storage_alerts=%#v, want []", raw["storage_alerts"])
		}
	})
}

func TestBatchAPI_OverviewAllowed(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	body := `{"requests":[{"id":"ov","path":"/api/overview?window=24h"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/batch", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/batch with /api/overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp testBatchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode batch response: %v", err)
	}
	sub, ok := resp.Results["ov"]
	if !ok || sub.Status != http.StatusOK {
		t.Fatalf("unexpected batch sub-result: %+v", sub)
	}
	var ov map[string]any
	if err := json.Unmarshal(sub.Body, &ov); err != nil || ov["mode"] != "memory-serve" {
		t.Fatalf("unexpected embedded overview body: err=%v ov=%+v", err, ov)
	}
}

func TestCollectMemories_StaleOnlyPreservesOlderStaleMemory(t *testing.T) {
	h, md, cleanup := newOverviewTestMultiHandler(t)
	defer cleanup()

	ctx := context.Background()
	mr, err := md.GetRepo("tree-db/treedb-repo-mcp")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	memSvc := mr.ActiveMemory()
	if memSvc == nil {
		t.Fatalf("expected ActiveMemory on mounted repo")
	}

	// Retain an older memory linked to README.md (captures current HEAD SHA),
	// then modify and commit README.md so git drift marks it StaleCodeWarning=true.
	staleMem, err := memSvc.Retain(ctx, memory.RetainInput{
		Namespace:   "repo",
		Kind:        "fact",
		Title:       "Older stale invariant",
		Body:        "This older memory links to README.md before it changed.",
		LinkedPaths: []string{"README.md"},
	})
	if err != nil {
		t.Fatalf("Retain(stale): %v", err)
	}
	repoDir := mr.ActiveConfig().RepoDir
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Test Repo\nUpdated content causing drift\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(README.md): %v", err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-q", "-m", "update readme"}} {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}
	time.Sleep(15 * time.Millisecond)

	// Retain 3 newer non-stale memories so a naive TopK=limit=1 would miss staleMem.
	for i := 0; i < 3; i++ {
		if _, err := memSvc.Retain(ctx, memory.RetainInput{
			Namespace: "repo",
			Kind:      "fact",
			Title:     fmt.Sprintf("Newer fresh fact %d", i),
			Body:      fmt.Sprintf("Fresh body %d", i),
		}); err != nil {
			t.Fatalf("Retain(fresh %d): %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memories?repo=tree-db/treedb-repo-mcp&stale_only=true&limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memories?stale_only=true&limit=1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Memories []memory.MemoryView `json:"memories"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/memories: %v", err)
	}
	if len(payload.Memories) != 1 || payload.Memories[0].ID != staleMem.ID || !payload.Memories[0].StaleCodeWarning {
		t.Fatalf("expected older stale memory %q to be returned with stale_only=true&limit=1, got %+v", staleMem.ID, payload.Memories)
	}
}

func TestOverviewAPI_StandaloneTurnsExceeds100(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()
	const totalTurns = 105
	for i := 0; i < totalTurns; i++ {
		if _, err := svc.RecordTurn(ctx, coord.TurnInput{
			AgentID:   fmt.Sprintf("sa-agent-%d", i%5),
			SessionID: fmt.Sprintf("sa-sess-%d", i%5),
			Status:    "working",
			Summary:   fmt.Sprintf("turn %d", i),
		}); err != nil {
			t.Fatalf("RecordTurn(%d): %v", i, err)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h&fresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload overviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/overview: %v", err)
	}
	if payload.Activity.TurnsWindow != totalTurns {
		t.Fatalf("standalone activity.turns_window=%d, want %d", payload.Activity.TurnsWindow, totalTurns)
	}
	if payload.Activity.SessionsCount != 5 {
		t.Fatalf("standalone activity.sessions_count=%d, want 5", payload.Activity.SessionsCount)
	}
}

func TestOverviewAPI_ExactMessageCountsPast100(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()

	// Send 1 older unacked urgent message first (will sit past row 100 in newest-first order).
	if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "worker-1",
		Repo:        "tree-db/treedb-repo-mcp",
		Priority:    "urgent",
		Body:        "Older unacked urgent alert",
	}); err != nil {
		t.Fatalf("SendMessage(urgent): %v", err)
	}

	// Send 104 newer normal messages and ack all 104 of them.
	const newerCount = 104
	ackIDs := make([]string, 0, newerCount)
	for i := 0; i < newerCount; i++ {
		msg, err := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   "worker-1",
			Repo:        "tree-db/treedb-repo-mcp",
			Priority:    "normal",
			Body:        fmt.Sprintf("msg %d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage(%d): %v", i, err)
		}
		ackIDs = append(ackIDs, msg.ID)
	}
	if _, err := svc.AckMessages(ctx, coord.AckInput{
		AgentID:    "worker-1",
		MessageIDs: ackIDs,
	}); err != nil {
		t.Fatalf("AckMessages: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?repo=tree-db/treedb-repo-mcp&window=24h&fresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload overviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/overview: %v", err)
	}
	if payload.Messages.TotalCount != 105 || payload.Messages.UnackedCount != 1 || payload.Messages.UrgentCount != 1 {
		t.Fatalf("messages summary=%+v, want total=105 unacked=1 urgent=1", payload.Messages)
	}
}

func TestOverviewAPI_ExactLeaseCountsPast200(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	})

	// Acquire 1 short-lived lease that will become stale after advancing clock.
	if _, err := svc.AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource: "res-stale-0",
		Repo:     "tree-db/treedb-repo-mcp",
		AgentID:  "agent-stale",
		TTLSec:   15,
	}); err != nil {
		t.Fatalf("AcquireLease(stale): %v", err)
	}

	// Advance clock by 60s so res-stale-0 is stale, then acquire 205 active leases.
	clockMu.Lock()
	curTime = curTime.Add(60 * time.Second)
	clockMu.Unlock()

	const activeLeases = 205
	for i := 0; i < activeLeases; i++ {
		if _, err := svc.AcquireLease(ctx, coord.AcquireLeaseInput{
			Resource: fmt.Sprintf("res-active-%03d", i),
			Repo:     "tree-db/treedb-repo-mcp",
			AgentID:  fmt.Sprintf("agent-%03d", i),
			TTLSec:   600,
		}); err != nil {
			t.Fatalf("AcquireLease(%d): %v", i, err)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?repo=tree-db/treedb-repo-mcp&window=24h&fresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload overviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/overview: %v", err)
	}
	if payload.Leases.ActiveCount != activeLeases || payload.Leases.StaleCount != 1 {
		t.Fatalf("leases summary=%+v, want active=%d stale=1", payload.Leases, activeLeases)
	}
}

func TestOverviewAPI_TrueStaleWhileRevalidate(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	h.overviewCache.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	var bgCount atomic.Int32
	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 4)
	h.overviewCache.bgRefreshFn = func() {
		bgCount.Add(1)
		startedCh <- struct{}{}
		<-blockCh
	}

	// 1. Cold miss at T0 populates cache synchronously.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold miss status=%d", rec1.Code)
	}
	var p1 overviewResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &p1); err != nil {
		t.Fatalf("decode p1: %v", err)
	}
	if p1.GeneratedAt != curTime.Format(time.RFC3339) {
		t.Fatalf("p1.GeneratedAt=%q, want %q", p1.GeneratedAt, curTime.Format(time.RFC3339))
	}

	// 2. Advance clock by 5s (> 3s TTL, < 30s maxStale). Two stale hits must both
	//    return the stale T0 payload immediately while spawning at most 1 background refresh.
	clockMu.Lock()
	curTime = curTime.Add(5 * time.Second)
	tStale := curTime
	clockMu.Unlock()

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if rec2.Code != http.StatusOK || rec2.Body.String() != rec1.Body.String() {
		t.Fatalf("first stale hit should immediately return stale T0 payload")
	}

	// Wait until background refresh goroutine has started and is blocked.
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for background SWR refresh to start")
	}

	// Second stale hit while refresh is in-flight must also return stale payload immediately
	// and MUST NOT spawn a second background refresh.
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if rec3.Code != http.StatusOK || rec3.Body.String() != rec1.Body.String() {
		t.Fatalf("second stale hit should immediately return stale T0 payload")
	}

	// Unblock background refresh and wait for completion.
	close(blockCh)
	h.overviewCache.wg.Wait()

	if got := bgCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 background SWR refresh, got %d", got)
	}

	// 3. Subsequent hit now serves the refreshed T0+5s payload.
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if rec4.Code != http.StatusOK {
		t.Fatalf("post-refresh hit status=%d", rec4.Code)
	}
	var p4 overviewResponse
	if err := json.Unmarshal(rec4.Body.Bytes(), &p4); err != nil {
		t.Fatalf("decode p4: %v", err)
	}
	if p4.GeneratedAt != tStale.Format(time.RFC3339) {
		t.Fatalf("expected refreshed GeneratedAt=%q, got %q", tStale.Format(time.RFC3339), p4.GeneratedAt)
	}
}

func TestOverviewAPI_SWRBackgroundDoesNotClobberFresh(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	h.overviewCache.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 2)
	h.overviewCache.bgRefreshFn = func() {
		startedCh <- struct{}{}
		<-blockCh
	}

	// 1. Cold miss at T0.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold miss status=%d", rec1.Code)
	}

	// 2. Advance to T0+5s and trigger stale hit -> spawns background refresh (blocked on blockCh).
	clockMu.Lock()
	curTime = curTime.Add(5 * time.Second)
	clockMu.Unlock()

	recStale := httptest.NewRecorder()
	h.ServeHTTP(recStale, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if recStale.Code != http.StatusOK {
		t.Fatalf("stale hit status=%d", recStale.Code)
	}
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for background refresh to start")
	}

	// 3. While background refresh is in-flight, advance to T0+10s and serve ?fresh=1,
	//    which publishes a newer generation.
	clockMu.Lock()
	curTime = curTime.Add(5 * time.Second)
	tFresh := curTime
	clockMu.Unlock()

	recFresh := httptest.NewRecorder()
	h.ServeHTTP(recFresh, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h&fresh=1", nil))
	if recFresh.Code != http.StatusOK {
		t.Fatalf("fresh=1 status=%d", recFresh.Code)
	}

	// 4. Advance clock back to T0+6s (so if bg refresh overwrote, GeneratedAt would regress),
	//    then unblock background refresh and wait for it to finish.
	clockMu.Lock()
	curTime = tFresh.Add(-4 * time.Second)
	clockMu.Unlock()

	close(blockCh)
	h.overviewCache.wg.Wait()

	// 5. Reset clock to T0+10s (within TTL of tFresh) and verify cache STILL holds tFresh!
	clockMu.Lock()
	curTime = tFresh
	clockMu.Unlock()

	recAfter := httptest.NewRecorder()
	h.ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, "/api/overview?window=24h", nil))
	if recAfter.Code != http.StatusOK {
		t.Fatalf("post-bg hit status=%d", recAfter.Code)
	}
	var pAfter overviewResponse
	if err := json.Unmarshal(recAfter.Body.Bytes(), &pAfter); err != nil {
		t.Fatalf("decode pAfter: %v", err)
	}
	if pAfter.GeneratedAt != tFresh.Format(time.RFC3339) {
		t.Fatalf("older background refresh clobbered newer fresh=1 entry: got %q, want %q", pAfter.GeneratedAt, tFresh.Format(time.RFC3339))
	}
}

func TestOverviewAPI_CanceledContextSkipsCounts(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	_, _ = svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner", ToAgentID: "w1", Repo: "tree-db/treedb", Priority: "urgent", Body: "hi",
	})
	_, _ = svc.AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource: "r1", Repo: "tree-db/treedb", AgentID: "w1", TTLSec: 600,
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := svc.CountMessagesSummary(canceledCtx, "tree-db/treedb", 0); got != (coord.MessageCountSummary{}) {
		t.Fatalf("expected zero MessageCountSummary on canceled ctx, got %+v", got)
	}
	if got := svc.CountLeaseSummary(canceledCtx, "tree-db/treedb"); got != (coord.LeaseCountSummary{}) {
		t.Fatalf("expected zero LeaseCountSummary on canceled ctx, got %+v", got)
	}
}

func TestOverviewAPI_CanceledFreshDoesNotPoisonCache(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	ctx := context.Background()
	_, _ = svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner", ToAgentID: "w1", Repo: "tree-db/treedb", Priority: "urgent", Body: "hi",
	})
	_, _ = svc.AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource: "r1", Repo: "tree-db/treedb", AgentID: "w1", TTLSec: 600,
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/overview?repo=tree-db/treedb&window=24h&fresh=1", nil).WithContext(canceledCtx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if h.overviewCacheLen() != 0 {
		t.Fatalf("expected canceled fresh=1 request NOT to populate cache, got len=%d", h.overviewCacheLen())
	}

	// Subsequent healthy request must compute real non-zero counts (not cached zeros).
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/overview?repo=tree-db/treedb&window=24h", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("healthy GET /api/overview status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var payload overviewResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/overview: %v", err)
	}
	if payload.Messages.TotalCount != 1 || payload.Leases.ActiveCount != 1 {
		t.Fatalf("expected non-zero counts after canceled request, got messages=%+v leases=%+v", payload.Messages, payload.Leases)
	}
}

func TestHandleTurns_RepoFilterMatchesFallbackAttribution(t *testing.T) {
	t.Run("multi-repo", func(t *testing.T) {
		h, md, cleanup := newOverviewTestMultiHandler(t)
		defer cleanup()

		ctx := context.Background()
		cs := md.ControlStore()
		// Turn stored with empty Repo, attributable via TaskRef.
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "w1", SessionID: "s1", TaskRef: "tree-db/treedb-repo-mcp#123", Status: "done", Summary: "fallback-match",
		})
		// Turn for a different repo.
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "w2", SessionID: "s2", Repo: "tree-db/other", Status: "done", Summary: "other-repo",
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=snissn/treedb-repo-mcp", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/turns status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Turns []telemetry.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /api/turns: %v", err)
		}
		if len(payload.Turns) != 1 || payload.Turns[0].Summary != "fallback-match" || payload.Turns[0].Repo != "tree-db/treedb-repo-mcp" {
			t.Fatalf("expected only fallback-attributed turn for tree-db/treedb-repo-mcp, got %+v", payload.Turns)
		}
	})

	t.Run("standalone", func(t *testing.T) {
		h, cleanup := newTestBatchHandler(t)
		defer cleanup()

		ctx := context.Background()
		svc := h.coordService()
		_, _ = svc.RecordTurn(ctx, coord.TurnInput{
			AgentID: "w1", SessionID: "s1", TaskRef: "tree-db/treedb-repo-mcp#123", Status: "done", Summary: "sa-fallback-match",
		})
		_, _ = svc.RecordTurn(ctx, coord.TurnInput{
			AgentID: "w2", SessionID: "s2", Repo: "tree-db/other", Status: "done", Summary: "sa-other-repo",
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=tree-db/treedb-repo-mcp", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("standalone GET /api/turns status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Turns []coord.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode standalone /api/turns: %v", err)
		}
		if len(payload.Turns) != 1 || payload.Turns[0].Summary != "sa-fallback-match" || payload.Turns[0].Repo != "tree-db/treedb-repo-mcp" {
			t.Fatalf("expected only fallback-attributed standalone turn, got %+v", payload.Turns)
		}
	})
}

func TestHandleTurns_RepoFilterPreservesRepoTurnsBeyondGlobalLimit(t *testing.T) {
	t.Run("standalone-beyond-200", func(t *testing.T) {
		h, cleanup := newTestBatchHandler(t)
		defer cleanup()

		ctx := context.Background()
		svc := h.coordService()
		// Record 1 older turn for target repo first.
		_, err := svc.RecordTurn(ctx, coord.TurnInput{
			AgentID: "target-agent", SessionID: "target-sess", Repo: "tree-db/treedb-repo-mcp", Status: "done", Summary: "older-target-turn",
		})
		if err != nil {
			t.Fatalf("RecordTurn(target): %v", err)
		}
		// Record 210 newer turns in another repo (exceeding the 200 unfiltered limit).
		for i := 0; i < 210; i++ {
			_, _ = svc.RecordTurn(ctx, coord.TurnInput{
				AgentID: "other-agent", SessionID: "other-sess", Repo: "tree-db/other", Status: "done", Summary: fmt.Sprintf("other-%d", i),
			})
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=tree-db/treedb-repo-mcp&limit=50", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/turns status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Turns []coord.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /api/turns: %v", err)
		}
		if len(payload.Turns) != 1 || payload.Turns[0].Summary != "older-target-turn" {
			t.Fatalf("expected older-target-turn preserved despite 210 newer other-repo turns, got %+v", payload.Turns)
		}
	})

	t.Run("multi-repo-beyond-500", func(t *testing.T) {
		h, md, cleanup := newOverviewTestMultiHandler(t)
		defer cleanup()

		ctx := context.Background()
		cs := md.ControlStore()
		_, err := cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "target-agent", SessionID: "target-sess", Repo: "tree-db/treedb-repo-mcp", Status: "done", Summary: "older-multi-target",
		})
		if err != nil {
			t.Fatalf("RecordTurn(target): %v", err)
		}
		for i := 0; i < 510; i++ {
			_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
				AgentID: "other-agent", SessionID: "other-sess", Repo: "tree-db/other", Status: "done", Summary: fmt.Sprintf("other-%d", i),
			})
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=snissn/treedb-repo-mcp&limit=50", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/turns status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Turns []telemetry.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /api/turns: %v", err)
		}
		if len(payload.Turns) != 1 || payload.Turns[0].Summary != "older-multi-target" {
			t.Fatalf("expected older-multi-target preserved despite 510 newer other-repo turns, got %+v", payload.Turns)
		}
	})
}

func TestHandleTurns_RepoFallbackExcludesInactivePresence(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()

	if _, err := svc.RecordTurn(ctx, coord.TurnInput{
		AgentID:   "agent-inactive",
		SessionID: "sess-inactive",
		Status:    "done",
		Summary:   "turn-inactive",
	}); err != nil {
		t.Fatalf("RecordTurn(inactive): %v", err)
	}
	if _, err := svc.RecordTurn(ctx, coord.TurnInput{
		AgentID:   "agent-active",
		SessionID: "sess-active",
		Status:    "done",
		Summary:   "turn-active",
	}); err != nil {
		t.Fatalf("RecordTurn(active): %v", err)
	}

	// Inactive/done agent presence (not active) vs active working agent presence.
	if _, err := svc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:   "agent-inactive",
		SessionID: "sess-inactive",
		Repo:      "tree-db/stale-repo",
		Status:    "done",
	}); err != nil {
		t.Fatalf("TouchPresence(inactive): %v", err)
	}
	if _, err := svc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:   "agent-active",
		SessionID: "sess-active",
		Repo:      "tree-db/live-repo",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence(active): %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?limit=50", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/turns status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Turns []coord.TurnRecord `json:"turns"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/turns: %v", err)
	}
	bySummary := map[string]string{}
	for _, tr := range payload.Turns {
		bySummary[tr.Summary] = tr.Repo
	}
	if bySummary["turn-inactive"] != "" {
		t.Fatalf("expected inactive presence NOT to attribute repo, got %q", bySummary["turn-inactive"])
	}
	if bySummary["turn-active"] != "tree-db/live-repo" {
		t.Fatalf("expected active presence to attribute tree-db/live-repo, got %q", bySummary["turn-active"])
	}
}

func TestHandleTurns_RepoFallbackDeterministic(t *testing.T) {
	t.Run("multi-repo-json-and-csv", func(t *testing.T) {
		h, md, cleanup := newOverviewTestMultiHandler(t)
		defer cleanup()

		ctx := context.Background()
		cs := md.ControlStore()
		coordSvc := cs.Coord()

		// Record turns with empty Repo:
		// (a1) TaskRef owner/repo#N (alias -> canonicalized)
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "agent-taskref", SessionID: "sess-tr-1", TaskRef: "snissn/treedb-repo-mcp#466", Status: "done", Summary: "t1",
		})
		// (a2) TaskRef GitHub URL
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "agent-url", SessionID: "sess-url-1", TaskRef: "https://github.com/tree-db/treedb/pull/123", Status: "done", Summary: "t2",
		})
		// (b) SessionID match (active working session)
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "agent-other-name", SessionID: "sess-exact-1", Status: "working", Summary: "t3",
		})
		// (c) Unambiguous AgentID match
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "agent-unambig", SessionID: "sess-different", Status: "done", Summary: "t4",
		})
		// (d) Unknown -> remains empty
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "agent-unknown", SessionID: "sess-unknown", Status: "done", Summary: "t5",
		})

		// Seed active presence AFTER recording done turns so presence remains active:
		// 1) exact session match -> snissn/treedb-repo-mcp (alias -> canonical tree-db/treedb-repo-mcp)
		_, _ = coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
			AgentID: "agent-sess", SessionID: "sess-exact-1", Repo: "snissn/treedb-repo-mcp", Status: "working",
		})
		// 2) unambiguous agent match -> tree-db/treedb
		_, _ = coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
			AgentID: "agent-unambig", SessionID: "sess-unambig-other", Repo: "tree-db/treedb", Status: "working",
		})

		// JSON response
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?limit=50", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/turns status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Turns []telemetry.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /api/turns: %v", err)
		}
		bySummary := map[string]string{}
		for _, turn := range payload.Turns {
			bySummary[turn.Summary] = turn.Repo
		}
		want := map[string]string{
			"t1": "tree-db/treedb-repo-mcp",
			"t2": "tree-db/treedb",
			"t3": "tree-db/treedb-repo-mcp",
			"t4": "tree-db/treedb",
			"t5": "",
		}
		for s, w := range want {
			if bySummary[s] != w {
				t.Fatalf("JSON turn %s repo=%q, want %q (all=%+v)", s, bySummary[s], w, bySummary)
			}
		}

		// CSV response must also carry resolved repos!
		csvRec := httptest.NewRecorder()
		h.ServeHTTP(csvRec, httptest.NewRequest(http.MethodGet, "/api/turns?limit=50&format=csv", nil))
		if csvRec.Code != http.StatusOK {
			t.Fatalf("GET /api/turns?format=csv status=%d", csvRec.Code)
		}
		rows, err := csv.NewReader(strings.NewReader(csvRec.Body.String())).ReadAll()
		if err != nil || len(rows) < 6 {
			t.Fatalf("parse CSV: err=%v rows=%d", err, len(rows))
		}
		csvBySummary := map[string]string{}
		for _, row := range rows[1:] {
			// columns: created_at_iso, agent_id, host, session_id, repo, task_ref, status, summary, next_action
			csvBySummary[row[7]] = row[4]
		}
		for s, w := range want {
			if csvBySummary[s] != w {
				t.Fatalf("CSV turn %s repo=%q, want %q", s, csvBySummary[s], w)
			}
		}

		// Verify ?repo= alias canonicalization on /api/turns filter.
		_, _ = cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID: "agent-canon", SessionID: "sess-canon", Repo: "tree-db/treedb-repo-mcp", Status: "working", Summary: "canon-hit",
		})
		fRec := httptest.NewRecorder()
		h.ServeHTTP(fRec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=snissn/treedb-repo-mcp", nil))
		if fRec.Code != http.StatusOK {
			t.Fatalf("filtered /api/turns status=%d", fRec.Code)
		}
		var fPayload struct {
			Turns []telemetry.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(fRec.Body.Bytes(), &fPayload); err != nil {
			t.Fatalf("decode filtered /api/turns: %v", err)
		}
		foundCanon := false
		for _, tr := range fPayload.Turns {
			if tr.Summary == "canon-hit" {
				foundCanon = true
			}
		}
		if !foundCanon {
			t.Fatalf("expected alias ?repo=snissn/treedb-repo-mcp to match canonical turn, got %+v", fPayload.Turns)
		}
	})

	t.Run("standalone", func(t *testing.T) {
		h, cleanup := newTestBatchHandler(t)
		defer cleanup()

		ctx := context.Background()
		svc := h.coordService()
		_, _ = svc.RecordTurn(ctx, coord.TurnInput{
			AgentID: "sa-other", SessionID: "sa-sess-1", Status: "done", Summary: "sa-from-sess",
		})
		_, _ = svc.RecordTurn(ctx, coord.TurnInput{
			AgentID: "sa-tr", SessionID: "sa-sess-2", TaskRef: "tree-db/treedb-repo-mcp#466", Status: "done", Summary: "sa-from-taskref",
		})
		_, _ = svc.TouchPresence(ctx, coord.TouchPresenceInput{
			AgentID: "sa-agent", SessionID: "sa-sess-1", Repo: "tree-db/treedb", Status: "working",
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?limit=50", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("standalone /api/turns status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Turns []coord.TurnRecord `json:"turns"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode standalone /api/turns: %v", err)
		}
		bySummary := map[string]string{}
		for _, tr := range payload.Turns {
			bySummary[tr.Summary] = tr.Repo
		}
		if bySummary["sa-from-sess"] != "tree-db/treedb" || bySummary["sa-from-taskref"] != "tree-db/treedb-repo-mcp" {
			t.Fatalf("unexpected standalone turn repos: %+v", bySummary)
		}
	})
}

func TestOverviewAPI_RepoAliasesUnambiguous(t *testing.T) {
	tmp := t.TempDir()
	noGH := true
	noWatch := true

	makeRepo := func(dirName string) string {
		dir := filepath.Join(tmp, dirName)
		initOverviewTestGitRepo(t, dir)
		return dir
	}

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    "tree-db/alpha",
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{
			{
				Name:       "tree-db/alpha",
				GitHubRepo: "Tree-DB/Alpha-GH",
				Aliases:    []string{"snissn/alpha-legacy", "shared-alias", "global", "tree-db/alpha", "tree-db/alpha-gh"},
				Path:       makeRepo("alpha"),
				DataDir:    filepath.Join(tmp, "data", "alpha"),
				Pinned:     true,
			},
			{
				Name:    "org-a/shared",
				Aliases: []string{"shared-alias", "unique-a"},
				Path:    makeRepo("shared-a"),
				DataDir: filepath.Join(tmp, "data", "shared-a"),
				Pinned:  true,
			},
			{
				Name:    "org-b/shared",
				Aliases: []string{"unique-b"},
				Path:    makeRepo("shared-b"),
				DataDir: filepath.Join(tmp, "data", "shared-b"),
				Pinned:  true,
			},
			{
				Name:    "team/global",
				Path:    makeRepo("team-global"),
				DataDir: filepath.Join(tmp, "data", "team-global"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = md.Close() }()

	h := New(md)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?fresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
	}

	var raw struct {
		ReposList []map[string]any `json:"repos_list"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw /api/overview: %v", err)
	}
	rawByName := make(map[string]map[string]any, len(raw.ReposList))
	for _, item := range raw.ReposList {
		if name, ok := item["name"].(string); ok {
			rawByName[name] = item
		}
	}

	var parsed overviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode overviewResponse: %v", err)
	}
	byName := make(map[string]overviewRepoItem, len(parsed.ReposList))
	for _, item := range parsed.ReposList {
		byName[item.Name] = item
	}

	// tree-db/alpha: Aliases excludes both Name and GitHubRepo (case-insensitively),
	// "global", and colliding "shared-alias", while LookupKeys carries the full
	// daemon-authoritative lookup key set (including Name and owned GitHubRepo).
	alpha, ok := byName["tree-db/alpha"]
	if !ok {
		t.Fatalf("expected tree-db/alpha in overview repos_list, got keys: %#v", byName)
	}
	wantAlphaAliases := []string{"alpha", "snissn/alpha-legacy", "alpha-legacy", "alpha-gh"}
	if strings.Join(alpha.Aliases, ",") != strings.Join(wantAlphaAliases, ",") {
		t.Fatalf("tree-db/alpha aliases = %q, want %q", alpha.Aliases, wantAlphaAliases)
	}
	wantAlphaLookup := []string{"tree-db/alpha", "alpha", "snissn/alpha-legacy", "alpha-legacy", "tree-db/alpha-gh", "alpha-gh"}
	if strings.Join(alpha.LookupKeys, ",") != strings.Join(wantAlphaLookup, ",") {
		t.Fatalf("tree-db/alpha lookup_keys = %q, want %q", alpha.LookupKeys, wantAlphaLookup)
	}

	// org-a/shared and org-b/shared: colliding suffix "shared" and colliding alias "shared-alias" excluded;
	// each keeps only its unambiguous alias in Aliases and adds Name in LookupKeys.
	sharedA, ok := byName["org-a/shared"]
	if !ok {
		t.Fatalf("expected org-a/shared in overview repos_list, got keys: %#v", byName)
	}
	if strings.Join(sharedA.Aliases, ",") != "unique-a" {
		t.Fatalf("org-a/shared aliases = %q, want [unique-a]", sharedA.Aliases)
	}
	if strings.Join(sharedA.LookupKeys, ",") != "org-a/shared,unique-a" {
		t.Fatalf("org-a/shared lookup_keys = %q, want [org-a/shared unique-a]", sharedA.LookupKeys)
	}
	sharedB, ok := byName["org-b/shared"]
	if !ok {
		t.Fatalf("expected org-b/shared in overview repos_list, got keys: %#v", byName)
	}
	if strings.Join(sharedB.Aliases, ",") != "unique-b" {
		t.Fatalf("org-b/shared aliases = %q, want [unique-b]", sharedB.Aliases)
	}
	if strings.Join(sharedB.LookupKeys, ",") != "org-b/shared,unique-b" {
		t.Fatalf("org-b/shared lookup_keys = %q, want [org-b/shared unique-b]", sharedB.LookupKeys)
	}

	// team/global: "global" suffix is excluded so Aliases is omitted via omitempty,
	// while LookupKeys still carries primary Name ["team/global"].
	teamGlobal, ok := byName["team/global"]
	if !ok {
		t.Fatalf("expected team/global in overview repos_list, got keys: %#v", byName)
	}
	if len(teamGlobal.Aliases) != 0 {
		t.Fatalf("team/global aliases = %q, want empty", teamGlobal.Aliases)
	}
	if strings.Join(teamGlobal.LookupKeys, ",") != "team/global" {
		t.Fatalf("team/global lookup_keys = %q, want [team/global]", teamGlobal.LookupKeys)
	}
	rawTeamGlobal, ok := rawByName["team/global"]
	if !ok {
		t.Fatalf("expected team/global in raw overview repos_list, got keys: %#v", rawByName)
	}
	if _, hasAliases := rawTeamGlobal["aliases"]; hasAliases {
		t.Fatalf("expected team/global to omit empty aliases field, got %#v", rawTeamGlobal["aliases"])
	}
	rawLookup, ok := rawTeamGlobal["lookup_keys"].([]any)
	if !ok || len(rawLookup) != 1 || rawLookup[0] != "team/global" {
		t.Fatalf("expected team/global lookup_keys JSON [\"team/global\"], got %#v", rawTeamGlobal["lookup_keys"])
	}
}

func TestOverviewAPI_RepoAliasesDoNotCollideWithOtherRepoIdentities(t *testing.T) {
	for _, tc := range []struct {
		name              string
		aFirst            bool
		clearRepoBAliases bool
	}{
		{name: "alias_beats_github_repo_a_first", aFirst: true, clearRepoBAliases: true},
		{name: "alias_beats_github_repo_b_first", aFirst: false, clearRepoBAliases: true},
		{name: "resolved_config_ambiguous_a_first", aFirst: true, clearRepoBAliases: false},
		{name: "resolved_config_ambiguous_b_first", aFirst: false, clearRepoBAliases: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			noGH := true
			noWatch := true

			makeRepo := func(dirName string) string {
				dir := filepath.Join(tmp, dirName)
				initOverviewTestGitRepo(t, dir)
				return dir
			}

			repoA := config.RepoEntry{
				Name:       "team/repo-a",
				GitHubRepo: "team/repo-a",
				Aliases:    []string{"org/b", "legacy-a"},
				Path:       makeRepo("repo-a"),
				DataDir:    filepath.Join(tmp, "data", "repo-a"),
				Pinned:     true,
			}
			repoB := config.RepoEntry{
				Name:       "team/repo-b",
				GitHubRepo: "org/b",
				Path:       makeRepo("repo-b"),
				DataDir:    filepath.Join(tmp, "data", "repo-b"),
				Pinned:     true,
			}
			repos := []config.RepoEntry{repoA, repoB}
			if !tc.aFirst {
				repos = []config.RepoEntry{repoB, repoA}
			}

			regPath := filepath.Join(tmp, "repos.toml")
			reg := config.RegistryConfig{
				DefaultRepo:    "team/repo-a",
				ControlDBDir:   filepath.Join(tmp, "control-db"),
				AllowRepoAdmin: true,
				RepoIdleTTL:    "14d",
				Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
				Repos:          repos,
			}
			if err := config.SaveRegistry(regPath, reg); err != nil {
				t.Fatal(err)
			}
			resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
			if err != nil {
				t.Fatal(err)
			}
			if tc.clearRepoBAliases {
				// Simulate a mounted repo whose GitHubRepo ("org/b") is not
				// duplicated into its explicit Aliases list so tier-2 alias
				// precedence on team/repo-a beats tier-3 github_repo on team/repo-b.
				for i := range resolved {
					if resolved[i].Name == "team/repo-b" {
						resolved[i].Aliases = nil
					}
				}
			}
			md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = md.Close() }()

			h := New(md)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?fresh=1", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/overview status=%d body=%s", rec.Code, rec.Body.String())
			}

			var parsed overviewResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
				t.Fatalf("decode overviewResponse: %v", err)
			}
			byName := make(map[string]overviewRepoItem, len(parsed.ReposList))
			for _, item := range parsed.ReposList {
				byName[item.Name] = item
			}

			gotA, ok := byName["team/repo-a"]
			if !ok {
				t.Fatalf("missing team/repo-a in repos_list: %#v", byName)
			}
			gotB, ok := byName["team/repo-b"]
			if !ok {
				t.Fatalf("missing team/repo-b in repos_list: %#v", byName)
			}
			if gotB.GitHubRepo != "org/b" {
				t.Fatalf("team/repo-b github_repo=%q, want org/b", gotB.GitHubRepo)
			}
			hasAlias := func(list []string, target string) bool {
				for _, a := range list {
					if strings.EqualFold(a, target) {
						return true
					}
				}
				return false
			}
			if !hasAlias(gotA.Aliases, "legacy-a") || !hasAlias(gotA.LookupKeys, "legacy-a") {
				t.Fatalf("expected team/repo-a to retain non-colliding alias legacy-a in aliases=%q lookup_keys=%q", gotA.Aliases, gotA.LookupKeys)
			}
			if !hasAlias(gotA.LookupKeys, "team/repo-a") {
				t.Fatalf("expected team/repo-a lookup_keys to include primary name, got %q", gotA.LookupKeys)
			}
			if !hasAlias(gotB.LookupKeys, "team/repo-b") {
				t.Fatalf("expected team/repo-b lookup_keys to include primary name, got %q", gotB.LookupKeys)
			}
			if hasAlias(gotB.Aliases, "org/b") || hasAlias(gotB.LookupKeys, "org/b") {
				t.Fatalf("team/repo-b must NOT export org/b in aliases=%q or lookup_keys=%q", gotB.Aliases, gotB.LookupKeys)
			}
			if tc.clearRepoBAliases {
				// Daemon routes explicit alias "org/b" to team/repo-a (tier 2 before tier 3 github_repo),
				// so overview aliases and lookup_keys must match daemon ownership in BOTH row orders.
				if canon := md.CanonicalRepoName("org/b"); canon != "team/repo-a" {
					t.Fatalf("daemon CanonicalRepoName(org/b) = %q, want team/repo-a", canon)
				}
				if !hasAlias(gotA.Aliases, "org/b") || !hasAlias(gotA.LookupKeys, "org/b") {
					t.Fatalf("expected team/repo-a to export daemon-owned alias org/b in aliases=%q lookup_keys=%q", gotA.Aliases, gotA.LookupKeys)
				}
			} else {
				// ResolveRepoConfigs adds repoB's github_repo ("org/b") to repoB's alias list,
				// making "org/b" ambiguous across both repos; neither may export it in aliases or lookup_keys.
				if canon := md.CanonicalRepoName("org/b"); canon != "org/b" {
					t.Fatalf("daemon CanonicalRepoName(org/b) = %q, want org/b (ambiguous)", canon)
				}
				if hasAlias(gotA.Aliases, "org/b") || hasAlias(gotA.LookupKeys, "org/b") {
					t.Fatalf("ambiguous org/b must NOT be exported in team/repo-a aliases=%q lookup_keys=%q", gotA.Aliases, gotA.LookupKeys)
				}
			}
		})
	}
}

func TestDashboardOverviewAndMessagesIntermediateAliasSuffix(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "widget")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc Main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:      filepath.Join(tmp, "multi.sock"),
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{{
			Name:    "tree-db/widget",
			Aliases: []string{"legacy/team/widget"},
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "widget"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{
		DisableTracesDB: true,
		Logf:            func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	// Seed a legacy message stored directly under the intermediate suffix "team/widget"
	// (simulating pre-canonicalization storage by writing through a raw coord insert or uncanonicalized repo).
	cs := md.ControlStore().Coord()
	if cs == nil {
		t.Fatal("expected Coord service")
	}
	// Bypass canonicalizer briefly so the stored record keeps the legacy intermediate spelling "team/widget".
	cs.SetRepoCanonicalizer(nil)
	sent, err := cs.SendMessage(context.Background(), coord.SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "team/widget",
		Subject:     "Legacy intermediate suffix msg",
		Body:        "stored under team/widget",
	})
	cs.SetRepoCanonicalizer(md.CanonicalRepoName)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if sent.Repo != "team/widget" {
		t.Fatalf("seeded repo = %q, want team/widget", sent.Repo)
	}

	h := New(md)

	// 1. /api/overview lookup_keys must include the intermediate suffix "team/widget".
	recOv := httptest.NewRecorder()
	h.ServeHTTP(recOv, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if recOv.Code != http.StatusOK {
		t.Fatalf("/api/overview status=%d body=%s", recOv.Code, recOv.Body.String())
	}
	var ov overviewResponse
	if err := json.Unmarshal(recOv.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(ov.ReposList) != 1 {
		t.Fatalf("repos_list len=%d, want 1", len(ov.ReposList))
	}
	hasKey := func(list []string, want string) bool {
		for _, v := range list {
			if strings.EqualFold(v, want) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"tree-db/widget", "legacy/team/widget", "team/widget", "widget"} {
		if !hasKey(ov.ReposList[0].LookupKeys, want) {
			t.Fatalf("overview lookup_keys = %q, missing %q", ov.ReposList[0].LookupKeys, want)
		}
	}

	// 2. Indexed /api/messages?repo=tree-db/widget must match the legacy "team/widget" record.
	recMsg := httptest.NewRecorder()
	h.ServeHTTP(recMsg, httptest.NewRequest(http.MethodGet, "/api/messages?repo=tree-db/widget&limit=10&include_total=true", nil))
	if recMsg.Code != http.StatusOK {
		t.Fatalf("/api/messages status=%d body=%s", recMsg.Code, recMsg.Body.String())
	}
	var msgResp struct {
		Total    int                   `json:"total"`
		Messages []coord.MessageRecord `json:"messages"`
	}
	if err := json.Unmarshal(recMsg.Body.Bytes(), &msgResp); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if msgResp.Total != 1 || len(msgResp.Messages) != 1 || msgResp.Messages[0].ID != sent.ID {
		t.Fatalf("/api/messages?repo=tree-db/widget = %+v, want [%s]", msgResp, sent.ID)
	}
}
