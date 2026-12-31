package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMultiDaemonEffectiveGitHubPollInterval_TieredCadence(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	makeRepo := func(name string, poll time.Duration, pinned, explicit bool, addedAt time.Time) config.NamedRepoConfig {
		repoDir := filepath.Join(tmp, "repo-"+name)
		initTestGitRepo(t, repoDir, map[string]string{"main.go": "package main\n"})
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", name, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-"+name)
		cfg.GitHubRepo = "acme/" + name
		cfg.DisableGitHub = false
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		cfg.GitHubPollInterval = poll
		return config.NamedRepoConfig{
			Name:                       "acme/" + name,
			Config:                     cfg,
			Pinned:                     pinned,
			AutoManaged:                !pinned,
			GitHubPollIntervalExplicit: explicit,
			AddedAt:                    addedAt,
		}
	}

	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
	}
	items := []config.NamedRepoConfig{
		makeRepo("pinned", 60*time.Second, true, false, now.Add(-48*time.Hour)),
		makeRepo("unpinned-active", 60*time.Second, false, false, now.Add(-10*time.Minute)),
		makeRepo("unpinned-idle", 60*time.Second, false, false, now.Add(-3*time.Hour)),
		makeRepo("unpinned-explicit", 45*time.Second, false, true, now.Add(-5*time.Hour)),
		makeRepo("unpinned-slow-base", 20*time.Minute, false, false, now.Add(-5*time.Hour)),
		makeRepo("disabled", 0, false, false, now.Add(-5*time.Hour)),
	}
	sockPath := config.DefaultSocketPath(tmp, "cadence.sock", "cadence")
	md, err := NewMultiWithRegistry("", reg, items, sockPath, "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	now = time.Now().UTC().Truncate(time.Second)
	var clockUnix atomic.Int64
	clockUnix.Store(now.Unix())
	md.nowFn = func() time.Time { return time.Unix(clockUnix.Load(), 0).UTC() }

	mustInterval := func(name string, want time.Duration) {
		t.Helper()
		mr, err := md.resolveRepoHTTP(name)
		if err != nil {
			t.Fatalf("resolve %s: %v", name, err)
		}
		if got := mr.Daemon.effectiveGitHubPollInterval(); got != want {
			t.Fatalf("%s effectiveGitHubPollInterval = %v, want %v", name, got, want)
		}
	}

	mustInterval("acme/pinned", 60*time.Second)
	mustInterval("acme/unpinned-active", 5*time.Minute)
	mustInterval("acme/unpinned-idle", 15*time.Minute)
	mustInterval("acme/unpinned-explicit", 45*time.Second)
	mustInterval("acme/unpinned-slow-base", 20*time.Minute)
	mustInterval("acme/disabled", 0)

	// Touching an idle unpinned repo via ControlStore brings it back to active unpinned (5m).
	// ControlStore.TouchRepo records wall-clock time.Now().UTC(), so sync the
	// synthetic clock afterward to stay within repoLastActivityAt's +5s
	// future-clock guard even when fixture setup is slow under -race.
	md.ControlStore().TouchRepo("acme/unpinned-idle", "agent-1", "search_code")
	now = time.Now().UTC().Truncate(time.Second)
	clockUnix.Store(now.Unix())
	mustInterval("acme/unpinned-idle", 5*time.Minute)

	// Advancing clock by 2 hours makes both active unpinned repos idle (15m),
	// while pinned and explicit repos remain unchanged.
	clockUnix.Store(now.Add(2 * time.Hour).Unix())
	mustInterval("acme/unpinned-active", 15*time.Minute)
	mustInterval("acme/unpinned-idle", 15*time.Minute)
	mustInterval("acme/pinned", 60*time.Second)
	mustInterval("acme/unpinned-explicit", 45*time.Second)

	// Live SetRepoPinned flips idle unpinned (15m) -> pinned (60s) and back.
	if err := md.SetRepoPinned("acme/unpinned-idle", true); err != nil {
		t.Fatalf("SetRepoPinned(true): %v", err)
	}
	mustInterval("acme/unpinned-idle", 60*time.Second)

	if err := md.SetRepoPinned("acme/unpinned-idle", false); err != nil {
		t.Fatalf("SetRepoPinned(false): %v", err)
	}
	mustInterval("acme/unpinned-idle", 15*time.Minute)
}

func TestDaemonRunGitHubPoller_WakesImmediatelyOnScheduleShorten(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{"main.go": "package main\n"})

	var gqlHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4999},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]},"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.GitHubRepo = "acme/wake-test"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0
	cfg.MaintainInterval = 0
	cfg.GitHubPollInterval = 25 * time.Millisecond

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if err := st.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:             "acme/wake-test",
		LastIssueAt:            t0,
		LastPRAt:               t0,
		SyncedAt:               t0.Add(time.Minute),
		BotConfigFingerprint:   cfg.BotConfigFingerprint(),
		ChunkConfigFingerprint: cfg.ChunkConfigFingerprint(),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}

	var curInterval atomic.Int64
	curInterval.Store(int64(10 * time.Second))

	d, err := New(st, Options{
		GitHubClient: &ingest.GitHubClient{
			Endpoint:   srv.URL,
			Token:      "tok",
			HTTPClient: srv.Client(),
		},
		Logf: func(string, ...any) {},
		GitHubPollIntervalFn: func() time.Duration {
			return time.Duration(curInterval.Load())
		},
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("daemon.New: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := d.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// With effective interval at 10s, no poll should fire in the first 60ms.
	time.Sleep(60 * time.Millisecond)
	if got := gqlHits.Load(); got != 0 {
		t.Fatalf("unexpected early poll while on 10s cadence: hits=%d", got)
	}

	// Shortening effective interval to 20ms (simulating pinning an idle repo) and
	// signaling must wake the poller immediately without waiting 10s.
	curInterval.Store(int64(20 * time.Millisecond))
	d.NotifyGitHubPollScheduleChanged()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if gqlHits.Load() >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("poller did not wake promptly after schedule shortened; hits=%d", gqlHits.Load())
}

func TestDaemonRunGitHubPoller_ReevaluatesLongWaitOnQueryActivity(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{"main.go": "package main\n"})

	var gqlHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4999},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]},"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.GitHubRepo = "acme/query-reactivate"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0
	cfg.MaintainInterval = 0
	cfg.GitHubPollInterval = 25 * time.Millisecond

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if err := st.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:             "acme/query-reactivate",
		LastIssueAt:            t0,
		LastPRAt:               t0,
		LastIssueObservedAt:    t0.Add(time.Minute),
		LastPRObservedAt:       t0.Add(time.Minute),
		SyncedAt:               t0.Add(time.Minute),
		BotConfigFingerprint:   cfg.BotConfigFingerprint(),
		ChunkConfigFingerprint: cfg.ChunkConfigFingerprint(),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}

	// Simulate an idle 10s cadence that transitions to an active 60ms cadence
	// purely via ordinary query telemetry (NO NotifyGitHubPollScheduleChanged call).
	var queryActive atomic.Bool
	d, err := New(st, Options{
		GitHubClient: &ingest.GitHubClient{
			Endpoint:   srv.URL,
			Token:      "tok",
			HTTPClient: srv.Client(),
		},
		Logf: func(string, ...any) {},
		GitHubPollIntervalFn: func() time.Duration {
			if queryActive.Load() {
				return 60 * time.Millisecond
			}
			return 10 * time.Second
		},
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("daemon.New: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := d.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	time.Sleep(60 * time.Millisecond)
	if got := gqlHits.Load(); got != 0 {
		t.Fatalf("unexpected poll while idle on 10s cadence: hits=%d", got)
	}

	// Ordinary query activity updates state without waking ghPollWakeCh; the
	// poller's base-cadence re-evaluation must detect the shortened 60ms interval
	// and poll promptly (well before 10s).
	queryActive.Store(true)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if gqlHits.Load() >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("poller did not re-evaluate long idle wait after ordinary query activity; hits=%d", gqlHits.Load())
}
