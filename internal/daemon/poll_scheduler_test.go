package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func m3InitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	m3RunGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=M3Test",
			"GIT_AUTHOR_EMAIL=m3@example.com",
			"GIT_COMMITTER_NAME=M3Test",
			"GIT_COMMITTER_EMAIL=m3@example.com",
			"GIT_TERMINAL_PROMPT=0",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
	}
	m3RunGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	m3RunGit("add", "main.go")
	m3RunGit("commit", "-q", "-m", "init")
}

func m3RecordMaxAtomically(maxPtr *atomic.Int32, cur int32) {
	for {
		prev := maxPtr.Load()
		if cur <= prev || maxPtr.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func m3WaitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestPollScheduler_BoundedGitFetchConcurrencyJitterAndMultiDaemonIdleBackoff(t *testing.T) {
	t.Run("bounded_git_and_github_poll_concurrency", func(t *testing.T) {
		if got := cap(defaultProcessGitPollSem); got != 2 {
			t.Fatalf("cap(defaultProcessGitPollSem) = %d, want 2", got)
		}
		if got := cap(defaultProcessGitHubPollSem); got != 2 {
			t.Fatalf("cap(defaultProcessGitHubPollSem) = %d, want 2", got)
		}

		tmp := t.TempDir()
		const repoCount = 8
		items := make([]config.NamedRepoConfig, 0, repoCount)
		for i := 0; i < repoCount; i++ {
			name := fmt.Sprintf("acme/repo-%02d", i)
			slug := fmt.Sprintf("repo-%02d", i)
			repoDir := filepath.Join(tmp, "mirrors", slug)
			m3InitGitRepo(t, repoDir)
			cfg, err := config.DefaultConfig(repoDir)
			if err != nil {
				t.Fatalf("DefaultConfig(%s): %v", name, err)
			}
			cfg.DataDir = filepath.Join(tmp, "data", slug+"-db")
			cfg.GitHubRepo = name
			cfg.DisableGitHub = false
			cfg.DisableWatch = true
			cfg.MaintainInterval = 0
			cfg.GitPollInterval = 35 * time.Millisecond
			cfg.GitHubPollInterval = 35 * time.Millisecond
			items = append(items, config.NamedRepoConfig{
				Name:   name,
				Config: cfg,
				Pinned: true,
			})
		}

		gitSem := make(chan struct{}, 2)
		ghSem := make(chan struct{}, 2)
		reg := config.RegistryConfig{
			ControlDBDir:    filepath.Join(tmp, "control-db"),
			DisableTracesDB: true,
		}
		sockPath := config.DefaultSocketPath(tmp, "m3-sem.sock", "m3-sem")
		md, err := NewMultiWithRegistry("", reg, items, sockPath, "", Options{
			GitHubClient:             &ingest.GitHubClient{Token: "test-token"},
			Logf:                     func(string, ...any) {},
			GitPollSem:               gitSem,
			GitHubPollSem:            ghSem,
			DisablePollStartupJitter: true,
		})
		if err != nil {
			t.Fatalf("NewMultiWithRegistry: %v", err)
		}
		defer func() { _ = md.Close() }()

		var (
			gitInFlight    atomic.Int32
			gitMaxInFlight atomic.Int32
			ghInFlight     atomic.Int32
			ghMaxInFlight  atomic.Int32
			ghTotalPolls   atomic.Int32
		)
		perRepoGitPolls := make([]atomic.Int32, repoCount)

		for idx, mr := range md.Repos() {
			repoIdx := idx
			mr.Daemon.pollGitFn = func(ctx context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
				cur := gitInFlight.Add(1)
				m3RecordMaxAtomically(&gitMaxInFlight, cur)
				defer gitInFlight.Add(-1)

				timer := time.NewTimer(25 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, nil, ctx.Err(), nil
				case <-timer.C:
				}
				perRepoGitPolls[repoIdx].Add(1)
				return &ingest.GitPullResult{}, nil, nil, nil
			}
			mr.Daemon.syncGitHubFn = func(ctx context.Context, _ *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
				cur := ghInFlight.Add(1)
				m3RecordMaxAtomically(&ghMaxInFlight, cur)
				defer ghInFlight.Add(-1)

				timer := time.NewTimer(25 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ingest.GitHubSyncStats{}, ctx.Err()
				case <-timer.C:
				}
				ghTotalPolls.Add(1)
				return ingest.GitHubSyncStats{}, nil
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		waitBG := md.StartBackgroundSync(ctx)
		defer func() {
			cancel()
			waitBG()
		}()

		// Wait until every mounted repo completes BOTH its initial startup poll
		// AND at least one periodic poll tick, plus multiple GitHub poll ticks.
		m3WaitUntil(t, 5*time.Second, "all 8 repos complete startup + periodic git polls and github polls", func() bool {
			for i := 0; i < repoCount; i++ {
				if perRepoGitPolls[i].Load() < 2 {
					return false
				}
			}
			return ghTotalPolls.Load() >= repoCount
		})

		if got := gitMaxInFlight.Load(); got < 2 || got > 2 {
			t.Fatalf("gitMaxInFlight = %d across %d repos (startup + periodic), want exactly 2", got, repoCount)
		}
		if got := ghMaxInFlight.Load(); got < 2 || got > 2 {
			t.Fatalf("ghMaxInFlight = %d across %d repos, want exactly 2", got, repoCount)
		}
	})

	t.Run("deterministic_fnv1a_startup_jitter_and_first_tick_stagger", func(t *testing.T) {
		if got := pollStartupJitter("acme/zero", 0); got != 0 {
			t.Fatalf("pollStartupJitter(interval=0) = %v, want 0", got)
		}
		if got := pollStartupJitter("acme/neg", -5*time.Second); got != 0 {
			t.Fatalf("pollStartupJitter(interval<0) = %v, want 0", got)
		}

		j1 := pollStartupJitter("snissn/gomap|/mnt/fast4tb/treedb-mcp/mirrors/snissn__gomap", 60*time.Second)
		j2 := pollStartupJitter("snissn/gomap|/mnt/fast4tb/treedb-mcp/mirrors/snissn__gomap", 60*time.Second)
		if j1 != j2 {
			t.Fatalf("pollStartupJitter not deterministic: %v != %v", j1, j2)
		}
		if j1 < 0 || j1 >= 30*time.Second {
			t.Fatalf("pollStartupJitter(60s) = %v, want in [0, 30s)", j1)
		}

		// When interval < 30s, jitter must stay strictly within [0, interval).
		for i := 0; i < 64; i++ {
			key := fmt.Sprintf("acme/short-%d", i)
			got := pollStartupJitter(key, 120*time.Millisecond)
			if got < 0 || got >= 120*time.Millisecond {
				t.Fatalf("pollStartupJitter(%q, 120ms) = %v, want in [0, 120ms)", key, got)
			}
		}

		// Across 34 fleet-style keys at 60s interval, deterministic jitter must
		// spread repos across many distinct sub-second buckets rather than 0s.
		buckets := make(map[time.Duration]struct{})
		for i := 0; i < 34; i++ {
			key := fmt.Sprintf("org/repo-%02d|/mnt/fast4tb/treedb-mcp/mirrors/org__repo-%02d", i, i)
			j := pollStartupJitter(key, 60*time.Second)
			if j < 0 || j >= 30*time.Second {
				t.Fatalf("fleet jitter[%d] = %v out of [0, 30s)", i, j)
			}
			buckets[j.Truncate(100*time.Millisecond)] = struct{}{}
		}
		if len(buckets) < 12 {
			t.Fatalf("expected >= 12 distinct 100ms jitter buckets across 34 repos, got %d", len(buckets))
		}

		// Verify live runGitPoller applies deterministic startup jitter before
		// the first periodic tick after the startup poll completes.
		tmp := t.TempDir()
		const testInterval = 180 * time.Millisecond
		var lowDir, lowGH, highDir, highGH string
		for i := 0; i < 500; i++ {
			candGH := fmt.Sprintf("acme/jitter-%03d", i)
			candDir := filepath.Clean(filepath.Join(tmp, fmt.Sprintf("repo-%03d", i)))
			key := strings.ToLower(candGH) + "|" + candDir
			j := pollStartupJitter(key, testInterval)
			if lowGH == "" && j <= 20*time.Millisecond {
				lowGH, lowDir = candGH, candDir
			}
			if highGH == "" && j >= 140*time.Millisecond {
				highGH, highDir = candGH, candDir
			}
			if lowGH != "" && highGH != "" {
				break
			}
		}
		if lowGH == "" || highGH == "" {
			t.Fatalf("failed to pick deterministic low/high jitter repo keys")
		}

		m3OpenJitterDaemon := func(gh, repoDir, dataName string) (*Daemon, *atomic.Int32, *sync.Mutex, *time.Time) {
			m3InitGitRepo(t, repoDir)
			cfg, err := config.DefaultConfig(repoDir)
			if err != nil {
				t.Fatalf("DefaultConfig: %v", err)
			}
			cfg.DataDir = filepath.Join(tmp, dataName)
			cfg.GitHubRepo = gh
			cfg.DisableGitHub = true
			cfg.DisableWatch = true
			cfg.MaintainInterval = 0
			cfg.GitPollInterval = testInterval

			st, err := store.Open(cfg, false)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			d, err := New(st, Options{
				Logf:       func(string, ...any) {},
				GitPollSem: make(chan struct{}, 2),
			})
			if err != nil {
				t.Fatalf("daemon.New: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })

			var count atomic.Int32
			var tsMu sync.Mutex
			var firstPeriodicAt time.Time
			d.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
				n := count.Add(1)
				if n == 2 {
					tsMu.Lock()
					firstPeriodicAt = time.Now()
					tsMu.Unlock()
				}
				return &ingest.GitPullResult{}, nil, nil, nil
			}
			return d, &count, &tsMu, &firstPeriodicAt
		}

		dLow, cLow, muLow, atLow := m3OpenJitterDaemon(lowGH, lowDir, "data-low")
		dHigh, cHigh, muHigh, atHigh := m3OpenJitterDaemon(highGH, highDir, "data-high")

		ctx, cancel := context.WithCancel(context.Background())
		waitLow := dLow.StartBackgroundSync(ctx)
		waitHigh := dHigh.StartBackgroundSync(ctx)
		defer func() {
			cancel()
			waitLow()
			waitHigh()
		}()

		m3WaitUntil(t, 3*time.Second, "first periodic tick on both low- and high-jitter daemons", func() bool {
			return cLow.Load() >= 2 && cHigh.Load() >= 2
		})

		muLow.Lock()
		tLow := *atLow
		muLow.Unlock()
		muHigh.Lock()
		tHigh := *atHigh
		muHigh.Unlock()

		if delta := tHigh.Sub(tLow); delta < 60*time.Millisecond {
			t.Fatalf("expected high-jitter repo first periodic tick at least 60ms after low-jitter repo, got delta=%v", delta)
		}

		// MultiDaemon openMountedRepo calls SetGitHubPollIntervalFn before
		// StartBackgroundSync; verify pre-buffered ghPollWakeCh does NOT wipe out
		// runGitHubPoller startup jitter when DisablePollStartupJitter is false.
		ghLowDir := filepath.Clean(filepath.Join(tmp, "gh-"+filepath.Base(lowDir)))
		ghHighDir := filepath.Clean(filepath.Join(tmp, "gh-"+filepath.Base(highDir)))
		var ghLowName, ghHighName string
		for i := 0; i < 500; i++ {
			candGH := fmt.Sprintf("acme/gh-jitter-%03d", i)
			jLowDir := pollStartupJitter(strings.ToLower(candGH)+"|"+ghLowDir, testInterval)
			if ghLowName == "" && jLowDir <= 20*time.Millisecond {
				ghLowName = candGH
			}
			jHighDir := pollStartupJitter(strings.ToLower(candGH)+"|"+ghHighDir, testInterval)
			if ghHighName == "" && candGH != ghLowName && jHighDir >= 140*time.Millisecond {
				ghHighName = candGH
			}
			if ghLowName != "" && ghHighName != "" {
				break
			}
		}
		if ghLowName == "" || ghHighName == "" {
			t.Fatalf("failed to pick deterministic MultiDaemon GitHub jitter keys")
		}
		m3InitGitRepo(t, ghLowDir)
		m3InitGitRepo(t, ghHighDir)
		cfgGHLow, err := config.DefaultConfig(ghLowDir)
		if err != nil {
			t.Fatalf("DefaultConfig(ghLow): %v", err)
		}
		cfgGHLow.DataDir = filepath.Join(tmp, "data-gh-low")
		cfgGHLow.GitHubRepo = ghLowName
		cfgGHLow.DisableGitHub = false
		cfgGHLow.DisableWatch = true
		cfgGHLow.MaintainInterval = 0
		cfgGHLow.GitPollInterval = 0
		cfgGHLow.GitHubPollInterval = testInterval

		cfgGHHigh, err := config.DefaultConfig(ghHighDir)
		if err != nil {
			t.Fatalf("DefaultConfig(ghHigh): %v", err)
		}
		cfgGHHigh.DataDir = filepath.Join(tmp, "data-gh-high")
		cfgGHHigh.GitHubRepo = ghHighName
		cfgGHHigh.DisableGitHub = false
		cfgGHHigh.DisableWatch = true
		cfgGHHigh.MaintainInterval = 0
		cfgGHHigh.GitPollInterval = 0
		cfgGHHigh.GitHubPollInterval = testInterval

		mdGH, err := NewMultiWithRegistry("", config.RegistryConfig{
			ControlDBDir:    filepath.Join(tmp, "gh-jitter-control-db"),
			DisableTracesDB: true,
		}, []config.NamedRepoConfig{
			{Name: ghLowName, Config: cfgGHLow, Pinned: true},
			{Name: ghHighName, Config: cfgGHHigh, Pinned: true},
		}, config.DefaultSocketPath(tmp, "m3-gh-jitter.sock", "m3-gh-jitter"), "", Options{
			GitHubClient:             &ingest.GitHubClient{Token: "test-token"},
			Logf:                     func(string, ...any) {},
			GitHubPollSem:            make(chan struct{}, 2),
			DisablePollStartupJitter: false,
		})
		if err != nil {
			t.Fatalf("NewMultiWithRegistry(mdGH): %v", err)
		}
		defer func() { _ = mdGH.Close() }()

		var (
			ghTicksLow, ghTicksHigh atomic.Int32
			ghFirstMu               sync.Mutex
			ghFirstLow, ghFirstHigh time.Time
		)
		for _, mr := range mdGH.Repos() {
			repoName := mr.Name
			mr.Daemon.syncGitHubFn = func(_ context.Context, _ *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
				if repoName == ghLowName {
					if ghTicksLow.Add(1) == 1 {
						ghFirstMu.Lock()
						ghFirstLow = time.Now()
						ghFirstMu.Unlock()
					}
				} else {
					if ghTicksHigh.Add(1) == 1 {
						ghFirstMu.Lock()
						ghFirstHigh = time.Now()
						ghFirstMu.Unlock()
					}
				}
				return ingest.GitHubSyncStats{}, nil
			}
		}

		ghCtx, ghCancel := context.WithCancel(context.Background())
		waitMDGH := mdGH.StartBackgroundSync(ghCtx)
		defer func() {
			ghCancel()
			waitMDGH()
		}()

		m3WaitUntil(t, 3*time.Second, "first GitHub poll tick on both MultiDaemon repos", func() bool {
			return ghTicksLow.Load() >= 1 && ghTicksHigh.Load() >= 1
		})
		ghFirstMu.Lock()
		gotGHDelta := ghFirstHigh.Sub(ghFirstLow)
		ghFirstMu.Unlock()
		if gotGHDelta < 60*time.Millisecond {
			t.Fatalf("expected MultiDaemon high-jitter GitHub first tick >= 60ms after low-jitter repo, got delta=%v", gotGHDelta)
		}
	})

	t.Run("multidaemon_idle_git_backoff_and_instant_wake_on_touch_or_pin", func(t *testing.T) {
		tmp := t.TempDir()
		now := time.Now().UTC().Truncate(time.Second)

		m3MakeNamedRepo := func(short string, poll time.Duration, pinned, explicit bool, addedAt time.Time) config.NamedRepoConfig {
			repoDir := filepath.Join(tmp, "repo-"+short)
			m3InitGitRepo(t, repoDir)
			cfg, err := config.DefaultConfig(repoDir)
			if err != nil {
				t.Fatalf("DefaultConfig(%s): %v", short, err)
			}
			cfg.DataDir = filepath.Join(tmp, "data-"+short)
			cfg.GitHubRepo = "acme/" + short
			cfg.DisableGitHub = true
			cfg.DisableWatch = true
			cfg.MaintainInterval = 0
			cfg.GitPollInterval = poll
			cfg.GitHubPollInterval = 0
			return config.NamedRepoConfig{
				Name:                    "acme/" + short,
				Config:                  cfg,
				Pinned:                  pinned,
				AutoManaged:             !pinned,
				GitPollIntervalExplicit: explicit,
				AddedAt:                 addedAt,
			}
		}

		regPath := filepath.Join(tmp, "repos.toml")
		reg := config.RegistryConfig{
			ControlDBDir:    filepath.Join(tmp, "control-db"),
			DisableTracesDB: true,
			AllowRepoAdmin:  true,
		}
		items := []config.NamedRepoConfig{
			m3MakeNamedRepo("pinned", 60*time.Second, true, false, now.Add(-72*time.Hour)),
			m3MakeNamedRepo("unpinned-explicit", 45*time.Second, false, true, now.Add(-72*time.Hour)),
			m3MakeNamedRepo("unpinned-fresh", 60*time.Second, false, false, now.Add(-15*time.Minute)),
			m3MakeNamedRepo("unpinned-warm", 60*time.Second, false, false, now.Add(-4*time.Hour)),
			m3MakeNamedRepo("unpinned-cold", 60*time.Second, false, false, now.Add(-30*time.Hour)),
			m3MakeNamedRepo("unpinned-slow-base", 45*time.Minute, false, false, now.Add(-4*time.Hour)),
			m3MakeNamedRepo("disabled", 0, false, false, now.Add(-4*time.Hour)),
		}
		sockPath := config.DefaultSocketPath(tmp, "m3-backoff.sock", "m3-backoff")
		md, err := NewMultiWithRegistry(regPath, reg, items, sockPath, "", Options{
			Logf:                     func(string, ...any) {},
			GitPollSem:               make(chan struct{}, 2),
			DisablePollStartupJitter: true,
		})
		if err != nil {
			t.Fatalf("NewMultiWithRegistry: %v", err)
		}
		defer func() { _ = md.Close() }()

		var clockUnix atomic.Int64
		clockUnix.Store(now.Unix())
		md.nowFn = func() time.Time { return time.Unix(clockUnix.Load(), 0).UTC() }

		m3MustGitInterval := func(name string, want time.Duration) {
			t.Helper()
			mr, err := md.resolveRepoHTTP(name)
			if err != nil {
				t.Fatalf("resolve %s: %v", name, err)
			}
			if got := mr.Daemon.effectiveGitPollInterval(); got != want {
				t.Fatalf("%s effectiveGitPollInterval = %v, want %v", name, got, want)
			}
		}

		m3MustGitInterval("acme/pinned", 60*time.Second)
		m3MustGitInterval("acme/unpinned-explicit", 45*time.Second)
		m3MustGitInterval("acme/unpinned-fresh", 2*time.Minute)
		m3MustGitInterval("acme/unpinned-warm", 10*time.Minute)
		m3MustGitInterval("acme/unpinned-cold", 30*time.Minute)
		m3MustGitInterval("acme/unpinned-slow-base", 45*time.Minute)
		m3MustGitInterval("acme/disabled", 0)

		// Advancing clock by 2h moves fresh (2h15m) into warm (10m); advancing by 25h moves both into cold (30m).
		clockUnix.Store(now.Add(2 * time.Hour).Unix())
		m3MustGitInterval("acme/unpinned-fresh", 10*time.Minute)
		m3MustGitInterval("acme/pinned", 60*time.Second)
		m3MustGitInterval("acme/unpinned-explicit", 45*time.Second)

		clockUnix.Store(now.Add(25 * time.Hour).Unix())
		m3MustGitInterval("acme/unpinned-fresh", 30*time.Minute)
		m3MustGitInterval("acme/unpinned-warm", 30*time.Minute)
		m3MustGitInterval("acme/unpinned-cold", 30*time.Minute)
		clockUnix.Store(now.Unix())

		// Instrument poll counts and start background pollers to verify instant wake on TouchRepo and SetRepoPinned.
		pollCounts := make(map[string]*atomic.Int32)
		for _, mr := range md.Repos() {
			cnt := &atomic.Int32{}
			pollCounts[mr.Name] = cnt
			mr.Daemon.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
				cnt.Add(1)
				return &ingest.GitPullResult{}, nil, nil, nil
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		waitBG := md.StartBackgroundSync(ctx)
		defer func() {
			cancel()
			waitBG()
		}()

		// Wait for initial boot poll on pinned, fresh, warm, and cold repos.
		m3WaitUntil(t, 3*time.Second, "initial startup git poll on repos", func() bool {
			return pollCounts["acme/pinned"].Load() == 1 &&
				pollCounts["acme/unpinned-fresh"].Load() == 1 &&
				pollCounts["acme/unpinned-cold"].Load() == 1 &&
				pollCounts["acme/unpinned-warm"].Load() == 1
		})

		time.Sleep(60 * time.Millisecond)
		if got := pollCounts["acme/unpinned-cold"].Load(); got != 1 {
			t.Fatalf("idle cold repo polled unexpectedly while parked on 30m backoff: count=%d", got)
		}

		// 0. Touching / NoteRepoActivity on an ALREADY-active 2m repo (unpinned-fresh)
		// or a pinned 60s repo MUST NOT trigger WakeGitPoller() fork storms.
		md.NoteRepoActivity("acme/unpinned-fresh")
		md.TouchRepo("acme/unpinned-fresh", "agent-m3", "search_code")
		md.NoteRepoActivity("acme/pinned")
		md.TouchRepo("acme/pinned", "agent-m3", "search_code")
		time.Sleep(60 * time.Millisecond)
		if got := pollCounts["acme/unpinned-fresh"].Load(); got != 1 {
			t.Fatalf("touching already-active 2m repo triggered spurious WakeGitPoller: count=%d, want 1", got)
		}
		if got := pollCounts["acme/pinned"].Load(); got != 1 {
			t.Fatalf("touching pinned 60s repo triggered spurious WakeGitPoller: count=%d, want 1", got)
		}

		// 1. NoteRepoActivity on 30m-idle unpinned-cold must flip 30m -> 2m AND wake
		// its git poller once; subsequent touches at 2m must NOT re-wake immediately.
		md.NoteRepoActivity("acme/unpinned-cold")
		m3MustGitInterval("acme/unpinned-cold", 2*time.Minute)
		m3WaitUntil(t, 1*time.Second, "instant git poll wake after NoteRepoActivity on 30m-idle repo", func() bool {
			return pollCounts["acme/unpinned-cold"].Load() == 2
		})
		md.NoteRepoActivity("acme/unpinned-cold")
		md.TouchRepo("acme/unpinned-cold", "agent-m3", "search_code")
		time.Sleep(60 * time.Millisecond)
		if got := pollCounts["acme/unpinned-cold"].Load(); got != 2 {
			t.Fatalf("repeated activity on now-active 2m repo triggered spurious WakeGitPoller: count=%d, want 2", got)
		}

		// 2. SetRepoPinned(true) on unpinned-warm (10m backoff) must flip to 60s AND wake its git poller immediately.
		if err := md.SetRepoPinned("acme/unpinned-warm", true); err != nil {
			t.Fatalf("SetRepoPinned(true): %v", err)
		}
		m3MustGitInterval("acme/unpinned-warm", 60*time.Second)
		m3WaitUntil(t, 1*time.Second, "instant git poll wake after SetRepoPinned(true)", func() bool {
			return pollCounts["acme/unpinned-warm"].Load() == 2
		})

		// 3. SetRepoPinned(false) must restore 10m backoff without firing a spurious immediate poll on unpin.
		if err := md.SetRepoPinned("acme/unpinned-warm", false); err != nil {
			t.Fatalf("SetRepoPinned(false): %v", err)
		}
		m3MustGitInterval("acme/unpinned-warm", 10*time.Minute)
		time.Sleep(60 * time.Millisecond)
		if got := pollCounts["acme/unpinned-warm"].Load(); got != 2 {
			t.Fatalf("unexpected extra git poll on unpin: count=%d, want 2", got)
		}

		// 4. Live RegisterRepo with a checkout inside <registry_dir>/mirrors/* and
		// ManagedMirrorsDir == "" must auto-default DisableWatch = true via ResolveSingleRepoEntryAt.
		liveMirrorDir := filepath.Join(tmp, "mirrors", "acme__live-mirror")
		m3InitGitRepo(t, liveMirrorDir)
		if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{
			Name:             "acme/live-mirror",
			Path:             liveMirrorDir,
			Pinned:           true,
			SkipSnapshotPull: true,
			WaitLexicalSec:   5,
		}); err != nil {
			t.Fatalf("RegisterRepo(live-mirror): %v", err)
		}
		mrLive, err := md.GetRepo("acme/live-mirror")
		if err != nil {
			t.Fatalf("GetRepo(acme/live-mirror): %v", err)
		}
		if !mrLive.ActiveConfig().DisableWatch {
			t.Fatalf("live RegisterRepo under <registry_dir>/mirrors/* got DisableWatch=false, want true")
		}
	})
}
